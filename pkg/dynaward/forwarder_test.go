package dynaward

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
)

type mockConnection struct {
	closeChan chan bool
	closed    bool
}

var _ httpstream.Connection = (*mockConnection)(nil)

func newMockConnection() *mockConnection {
	return &mockConnection{closeChan: make(chan bool)}
}

func (m *mockConnection) CreateStream(headers http.Header) (httpstream.Stream, error) {
	return nil, nil
}

func (m *mockConnection) Close() error {
	if !m.closed {
		m.closed = true
		close(m.closeChan)
	}
	return nil
}

func (m *mockConnection) CloseChan() <-chan bool {
	return m.closeChan
}

func (m *mockConnection) SetIdleTimeout(timeout time.Duration) {}

func (m *mockConnection) RemoveStreams(streams ...httpstream.Stream) {}

// --- parseHost tests ---

type parseHostTest struct {
	name      string
	hostport  string
	wantSvc   string
	wantNs    string
	wantPort  string
	wantError bool
}

var parseHostTests = []parseHostTest{
	{
		name:     "valid with port",
		hostport: "mysvc.myns.svc.cluster.local:8080",
		wantSvc:  "mysvc",
		wantNs:   "myns",
		wantPort: "8080",
	},
	{
		name:     "valid without port defaults to 80",
		hostport: "mysvc.myns.svc.cluster.local",
		wantSvc:  "mysvc",
		wantNs:   "myns",
		wantPort: "80",
	},
	{
		name:     "valid with named port",
		hostport: "frontend.prod.svc.cluster.local:http",
		wantSvc:  "frontend",
		wantNs:   "prod",
		wantPort: "http",
	},
	{
		name:      "non cluster.local suffix",
		hostport:  "mysvc.myns.svc.example.com:80",
		wantError: true,
	},
	{
		name:      "too few segments",
		hostport:  "svc.cluster.local:80",
		wantError: true,
	},
	{
		name:      "bare hostname",
		hostport:  "localhost:8080",
		wantError: true,
	},
	{
		name:      "empty string",
		hostport:  "",
		wantError: true,
	},
}

func TestParseHost(t *testing.T) {
	for _, tt := range parseHostTests {
		t.Run(tt.name, func(t *testing.T) {
			svc, ns, port, err := parseHost(tt.hostport)
			if tt.wantError {
				if err == nil {
					t.Fatalf("expected error, got svc=%q ns=%q port=%q", svc, ns, port)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if svc != tt.wantSvc {
				t.Errorf("svc = %q, want %q", svc, tt.wantSvc)
			}
			if ns != tt.wantNs {
				t.Errorf("ns = %q, want %q", ns, tt.wantNs)
			}
			if port != tt.wantPort {
				t.Errorf("port = %q, want %q", port, tt.wantPort)
			}
		})
	}
}

// --- isPodReady tests ---

type isPodReadyTest struct {
	name string
	pod  corev1.Pod
	want bool
}

var isPodReadyTests = []isPodReadyTest{
	{
		name: "running and ready",
		pod: corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				},
			},
		},
		want: true,
	},
	{
		name: "running but not ready",
		pod: corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionFalse},
				},
			},
		},
		want: false,
	},
	{
		name: "running with no conditions",
		pod: corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
			},
		},
		want: false,
	},
	{
		name: "pending",
		pod: corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
			},
		},
		want: false,
	},
	{
		name: "succeeded",
		pod: corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodSucceeded,
			},
		},
		want: false,
	},
}

func TestIsPodReady(t *testing.T) {
	for _, tt := range isPodReadyTests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isPodReady(&tt.pod); got != tt.want {
				t.Errorf("isPodReady() = %v, want %v", got, tt.want)
			}
		})
	}
}

// --- selectPod tests ---

type selectPodTest struct {
	name    string
	pods    []corev1.Pod
	wantNil bool
	wantPod string
}

var (
	readyPodFixture = corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ready-pod"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}
	runningPodFixture = corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "running-pod"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionFalse},
			},
		},
	}
	pendingPodFixture = corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pending-pod"},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}

	selectPodTests = []selectPodTest{
		{
			name:    "prefers ready over running",
			pods:    []corev1.Pod{runningPodFixture, readyPodFixture},
			wantPod: "ready-pod",
		},
		{
			name:    "falls back to running when no ready",
			pods:    []corev1.Pod{runningPodFixture},
			wantPod: "running-pod",
		},
		{
			name:    "empty list",
			pods:    []corev1.Pod{},
			wantNil: true,
		},
		{
			name:    "all pending",
			pods:    []corev1.Pod{pendingPodFixture},
			wantNil: true,
		},
		{
			name:    "ready pod among pending",
			pods:    []corev1.Pod{pendingPodFixture, readyPodFixture, pendingPodFixture},
			wantPod: "ready-pod",
		},
	}
)

func TestSelectPod(t *testing.T) {
	logger := slog.Default()

	for _, tt := range selectPodTests {
		t.Run(tt.name, func(t *testing.T) {
			got := selectPod(tt.pods, logger)
			if tt.wantNil {
				if got != nil {
					t.Errorf("selectPod() = %v, want nil", got.Name)
				}
				return
			}
			if got == nil {
				t.Fatal("selectPod() = nil, want non-nil")
			}
			if got.Name != tt.wantPod {
				t.Errorf("selectPod().Name = %q, want %q", got.Name, tt.wantPod)
			}
		})
	}
}

// --- isNamespaceAllowed tests ---

type isNamespaceAllowedTest struct {
	name    string
	allowed []string
	ns      string
	want    bool
}

var isNamespaceAllowedTests = []isNamespaceAllowedTest{
	{
		name:    "empty list allows all",
		allowed: nil,
		ns:      "anything",
		want:    true,
	},
	{
		name:    "match",
		allowed: []string{"prod", "staging"},
		ns:      "prod",
		want:    true,
	},
	{
		name:    "no match",
		allowed: []string{"prod", "staging"},
		ns:      "dev",
		want:    false,
	},
	{
		name:    "single namespace match",
		allowed: []string{"default"},
		ns:      "default",
		want:    true,
	},
	{
		name:    "single namespace no match",
		allowed: []string{"default"},
		ns:      "kube-system",
		want:    false,
	},
}

func TestIsNamespaceAllowed(t *testing.T) {
	for _, tt := range isNamespaceAllowedTests {
		t.Run(tt.name, func(t *testing.T) {
			fwd := &ForwardPool{
				AllowedNamespaces: tt.allowed,
			}
			if got := fwd.isNamespaceAllowed(tt.ns); got != tt.want {
				t.Errorf("isNamespaceAllowed(%q) = %v, want %v", tt.ns, got, tt.want)
			}
		})
	}
}

// --- ForwardConnection method tests ---

func TestForwardConnection_TouchAndLastUsedAt(t *testing.T) {
	start := time.Now()
	fc := &ForwardConnection{StartTime: start}

	// Before Touch, LastUsedAt returns StartTime
	if got := fc.LastUsedAt(); got != start {
		t.Errorf("LastUsedAt() before Touch = %v, want %v", got, start)
	}

	time.Sleep(time.Millisecond)
	fc.Touch()

	lastUsed := fc.LastUsedAt()
	if !lastUsed.After(start) {
		t.Errorf("LastUsedAt() after Touch should be after StartTime")
	}
}

func TestForwardConnection_IsHealthy(t *testing.T) {
	t.Run("open connection is healthy", func(t *testing.T) {
		conn := newMockConnection()
		fc := &ForwardConnection{Conn: conn}
		if !fc.IsHealthy() {
			t.Error("expected healthy for open connection")
		}
	})

	t.Run("closed connection is not healthy", func(t *testing.T) {
		conn := newMockConnection()
		conn.Close()
		fc := &ForwardConnection{Conn: conn}
		if fc.IsHealthy() {
			t.Error("expected unhealthy for closed connection")
		}
	})
}

// --- allowedNamespaces tests ---

type allowedNamespacesTest struct {
	name string
	opts Options
	want []string
}

var allowedNamespacesTests = []allowedNamespacesTest{
	{
		name: "explicit namespace restricts",
		opts: Options{
			Namespaces:        []string{"prod"},
			ExplicitNamespace: true,
		},
		want: []string{"prod"},
	},
	{
		name: "non-explicit returns nil",
		opts: Options{
			Namespaces:        []string{"default"},
			ExplicitNamespace: false,
		},
		want: nil,
	},
	{
		name: "all-namespaces returns nil",
		opts: Options{
			AllNamespaces:     true,
			ExplicitNamespace: false,
		},
		want: nil,
	},
}

func TestOptions_AllowedNamespaces(t *testing.T) {
	for _, tt := range allowedNamespacesTests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.opts.allowedNamespaces()
			if tt.want == nil {
				if got != nil {
					t.Errorf("allowedNamespaces() = %v, want nil", got)
				}
				return
			}
			if len(got) != len(tt.want) {
				t.Fatalf("allowedNamespaces() len = %d, want %d", len(got), len(tt.want))
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("allowedNamespaces()[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// --- ForwardPool.EvictConnection tests (using mock) ---

func TestForwardPool_EvictConnection(t *testing.T) {
	conn := newMockConnection()
	fwd := &ForwardPool{
		Logger: slog.Default(),
		cache: map[string]*ForwardConnection{
			"svc.ns.svc.cluster.local:80": {
				Conn:        conn,
				Namespace:   "ns",
				ServiceName: "svc",
				PodName:     "pod-1",
				PodPort:     8080,
			},
		},
		ctx: context.Background(),
	}

	t.Run("evict existing", func(t *testing.T) {
		if !fwd.EvictConnection("svc.ns.svc.cluster.local:80") {
			t.Error("expected true for existing connection")
		}
		if len(fwd.cache) != 0 {
			t.Errorf("cache should be empty, got %d entries", len(fwd.cache))
		}
		if !conn.closed {
			t.Error("connection should be closed")
		}
	})

	t.Run("evict non-existing", func(t *testing.T) {
		if fwd.EvictConnection("missing:80") {
			t.Error("expected false for non-existing connection")
		}
	})
}
