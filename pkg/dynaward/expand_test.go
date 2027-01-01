package dynaward

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/apimachinery/pkg/util/httpstream/spdy"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
)

const expandHostport = "mysvc.myns.svc.cluster.local:80"

func expandPod(name string, ready corev1.ConditionStatus) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "myns", UID: types.UID("uid-" + name)},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Ports: []corev1.ContainerPort{{ContainerPort: 8080}}}},
		},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}},
		},
	}
}

// newExpandPool returns a pool that talks to a fake API server holding one
// service backed by pods, and a counter of the port-forwards it accepted.
func newExpandPool(t *testing.T, pods []corev1.Pod) (*ForwardPool, *atomic.Int32) {
	t.Helper()

	var dials atomic.Int32
	writeObject := func(w http.ResponseWriter, obj any) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(obj); err != nil {
			t.Errorf("encoding API response: %v", err)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/namespaces/myns/services/mysvc", func(w http.ResponseWriter, _ *http.Request) {
		writeObject(w, corev1.Service{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
			ObjectMeta: metav1.ObjectMeta{Name: "mysvc", Namespace: "myns"},
			Spec: corev1.ServiceSpec{
				Selector: map[string]string{"app": "mysvc"},
				Ports:    []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080)}},
			},
		})
	})
	mux.HandleFunc("GET /api/v1/namespaces/myns/pods", func(w http.ResponseWriter, _ *http.Request) {
		writeObject(w, corev1.PodList{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"},
			Items:    pods,
		})
	})
	mux.HandleFunc("POST /api/v1/namespaces/myns/pods/{name}/portforward", func(w http.ResponseWriter, r *http.Request) {
		if _, err := httpstream.Handshake(r, w, []string{portforward.PortForwardProtocolV1Name}); err != nil {
			t.Errorf("port-forward handshake: %v", err)
			return
		}

		dials.Add(1)
		spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(httpstream.Stream, <-chan struct{}) error { return nil })
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// A negative QPS turns off client-side rate limiting.
	config := &rest.Config{Host: srv.URL, QPS: -1}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatalf("creating client: %v", err)
	}

	fwd := &ForwardPool{
		Client:             client,
		Config:             config,
		Logger:             slog.New(slog.DiscardHandler),
		MaxConnsPerService: 2,
		cache:              map[string]*connectionSet{},
		inflight:           map[string]*inflightEntry{},
		ctx:                context.Background(),
	}
	t.Cleanup(fwd.Close)
	return fwd, &dials
}

func seedConnection(fwd *ForwardPool, podUID string) {
	cs := &connectionSet{}
	cs.add(&ForwardConnection{Conn: newMockConnection(), StartTime: time.Now(), PodUID: podUID})
	fwd.cache[expandHostport] = cs
}

func pooledUIDs(fwd *ForwardPool) []string {
	fwd.mut.RLock()
	defer fwd.mut.RUnlock()

	uids := fwd.cache[expandHostport].podUIDs()
	slices.Sort(uids)
	return uids
}

// Pods are chosen at random, so one round can pass by luck when the pool does
// not skip the pods it already holds. Twenty rounds cannot, in practice.
func TestExpandConnectionSet_SkipsPodsAlreadyHeld(t *testing.T) {
	pods := []corev1.Pod{
		expandPod("a", corev1.ConditionTrue),
		expandPod("b", corev1.ConditionTrue),
	}

	want := []string{"uid-a", "uid-b"}
	for round := range 20 {
		fwd, _ := newExpandPool(t, pods)
		seedConnection(fwd, "uid-a")
		fwd.expandConnectionSet(expandHostport, 2)

		if got := pooledUIDs(fwd); !slices.Equal(got, want) {
			t.Fatalf("round %d: pooled pods = %v, want %v", round, got, want)
		}
	}
}

type expandExhaustedTest struct {
	Name string
	Pods []corev1.Pod
}

var expandExhaustedTests = []expandExhaustedTest{
	{
		Name: "only pod is already held",
		Pods: []corev1.Pod{expandPod("a", corev1.ConditionTrue)},
	},
	{
		Name: "other pod is not ready",
		Pods: []corev1.Pod{expandPod("a", corev1.ConditionTrue), expandPod("b", corev1.ConditionFalse)},
	},
}

// A service with fewer ready pods than the limit is normal. Expansion must
// leave the set alone without dialing, and without reporting a failure.
func TestExpandConnectionSet_StopsWhenPodsExhausted(t *testing.T) {
	for _, tt := range expandExhaustedTests {
		t.Run(tt.Name, func(t *testing.T) {
			fwd, dials := newExpandPool(t, tt.Pods)
			seedConnection(fwd, "uid-a")
			failedBefore := counterValue(connectionsFailedTotal)

			fwd.expandConnectionSet(expandHostport, 2)

			if got, want := pooledUIDs(fwd), []string{"uid-a"}; !slices.Equal(got, want) {
				t.Errorf("pooled pods = %v, want %v", got, want)
			}
			if got := dials.Load(); got != 0 {
				t.Errorf("port-forwards dialed = %d, want 0", got)
			}
			if got := counterValue(connectionsFailedTotal) - failedBefore; got != 0 {
				t.Errorf("failed connections counted = %v, want 0", got)
			}
		})
	}
}
