package dynaward

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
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

var (
	readyPodFixture = corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ready-pod", UID: "uid-ready"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}
	runningPodFixture = corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "running-pod", UID: "uid-running"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionFalse},
			},
		},
	}
	pendingPodFixture = corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pending-pod", UID: "uid-pending"},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}
)

func TestSelectPods(t *testing.T) {
	logger := slog.Default()

	t.Run("prefers ready over running", func(t *testing.T) {
		got := selectPods([]corev1.Pod{runningPodFixture, readyPodFixture}, 1, nil, logger)
		if len(got) != 1 {
			t.Fatalf("selectPods() len = %d, want 1", len(got))
		}
		if got[0].Name != "ready-pod" {
			t.Errorf("selectPods()[0].Name = %q, want %q", got[0].Name, "ready-pod")
		}
	})

	t.Run("falls back to running when no ready", func(t *testing.T) {
		got := selectPods([]corev1.Pod{runningPodFixture}, 1, nil, logger)
		if len(got) != 1 {
			t.Fatalf("selectPods() len = %d, want 1", len(got))
		}
		if got[0].Name != "running-pod" {
			t.Errorf("selectPods()[0].Name = %q, want %q", got[0].Name, "running-pod")
		}
	})

	t.Run("empty list", func(t *testing.T) {
		got := selectPods([]corev1.Pod{}, 1, nil, logger)
		if got != nil {
			t.Errorf("selectPods() = %v, want nil", got)
		}
	})

	t.Run("all pending", func(t *testing.T) {
		got := selectPods([]corev1.Pod{pendingPodFixture}, 1, nil, logger)
		if got != nil {
			t.Errorf("selectPods() = %v, want nil", got)
		}
	})

	t.Run("ready pod among pending", func(t *testing.T) {
		got := selectPods([]corev1.Pod{pendingPodFixture, readyPodFixture, pendingPodFixture}, 1, nil, logger)
		if len(got) != 1 {
			t.Fatalf("selectPods() len = %d, want 1", len(got))
		}
		if got[0].Name != "ready-pod" {
			t.Errorf("selectPods()[0].Name = %q, want %q", got[0].Name, "ready-pod")
		}
	})

	t.Run("returns up to count", func(t *testing.T) {
		readyPod2 := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "ready-pod-2", UID: "uid-ready-2"},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				},
			},
		}
		readyPod3 := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "ready-pod-3", UID: "uid-ready-3"},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				},
			},
		}
		got := selectPods([]corev1.Pod{readyPodFixture, readyPod2, readyPod3}, 2, nil, logger)
		if len(got) != 2 {
			t.Fatalf("selectPods() len = %d, want 2", len(got))
		}
	})

	t.Run("excludes by UID", func(t *testing.T) {
		readyPod2 := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "ready-pod-2", UID: "uid-ready-2"},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				},
			},
		}
		got := selectPods([]corev1.Pod{readyPodFixture, readyPod2}, 2, []string{"uid-ready"}, logger)
		if len(got) != 1 {
			t.Fatalf("selectPods() len = %d, want 1", len(got))
		}
		if got[0].Name != "ready-pod-2" {
			t.Errorf("selectPods()[0].Name = %q, want %q", got[0].Name, "ready-pod-2")
		}
	})

	t.Run("all excluded returns nil", func(t *testing.T) {
		got := selectPods([]corev1.Pod{readyPodFixture}, 1, []string{"uid-ready"}, logger)
		if got != nil {
			t.Errorf("selectPods() = %v, want nil", got)
		}
	})

	t.Run("count exceeds available returns all", func(t *testing.T) {
		got := selectPods([]corev1.Pod{readyPodFixture}, 5, nil, logger)
		if len(got) != 1 {
			t.Fatalf("selectPods() len = %d, want 1", len(got))
		}
	})
}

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

func TestForwardConnection_TouchAndLastUsedAt(t *testing.T) {
	start := time.Now()
	fc := &ForwardConnection{StartTime: start}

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

func TestForwardPool_EvictConnection(t *testing.T) {
	conn := newMockConnection()
	fwd := &ForwardPool{
		Logger: slog.Default(),
		cache: map[string]*connectionSet{
			"svc.ns.svc.cluster.local:80": {
				conns: []*ForwardConnection{
					{
						Conn:        conn,
						Namespace:   "ns",
						ServiceName: "svc",
						PodName:     "pod-1",
						PodPort:     8080,
					},
				},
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

func newTestPoolWithDial(dial func(ctx context.Context, hostport string, exclude []string) (*ForwardConnection, error)) *ForwardPool {
	return &ForwardPool{
		Logger:   slog.Default(),
		cache:    map[string]*connectionSet{},
		inflight: map[string]*inflightEntry{},
		ctx:      context.Background(),
		dialFunc: dial,
	}
}

func TestConnectionFor_SameHostportCoalescing(t *testing.T) {
	var callCount atomic.Int32
	dial := func(ctx context.Context, hostport string, _ []string) (*ForwardConnection, error) {
		callCount.Add(1)
		// simulate slow creation
		time.Sleep(50 * time.Millisecond)

		return &ForwardConnection{
			Conn:      newMockConnection(),
			StartTime: time.Now(),
		}, nil
	}

	fwd := newTestPoolWithDial(dial)
	const N = 10
	var wg sync.WaitGroup
	conns := make([]*ForwardConnection, N)
	errs := make([]error, N)

	wg.Add(N)
	for i := range N {
		go func(idx int) {
			defer wg.Done()
			conns[idx], errs[idx] = fwd.ConnectionFor(context.Background(), "svc.ns.svc.cluster.local:80")
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("goroutine %d got error: %v", i, err)
		}
	}

	if got := callCount.Load(); got != 1 {
		t.Errorf("dial called %d times, want 1", got)
	}

	for i := 1; i < N; i++ {
		if conns[i] != conns[0] {
			t.Errorf("goroutine %d got different connection than goroutine 0", i)
		}
	}
}

func TestConnectionFor_DifferentHostportParallelism(t *testing.T) {
	var muA, muB sync.Mutex
	startedA := make(chan struct{})
	startedB := make(chan struct{})

	dial := func(ctx context.Context, hostport string, _ []string) (*ForwardConnection, error) {
		switch hostport {
		case "a.ns.svc.cluster.local:80":
			close(startedA)

			// Wait until B has also started, proving they run in parallel
			select {
			case <-startedB:
			case <-time.After(2 * time.Second):
				return nil, fmt.Errorf("timed out waiting for hostport-B to start")
			}

			muA.Lock()
			defer muA.Unlock()
		case "b.ns.svc.cluster.local:80":
			close(startedB)

			select {
			case <-startedA:
			case <-time.After(2 * time.Second):
				return nil, fmt.Errorf("timed out waiting for hostport-A to start")
			}

			muB.Lock()
			defer muB.Unlock()
		}
		return &ForwardConnection{
			Conn:      newMockConnection(),
			StartTime: time.Now(),
		}, nil
	}

	fwd := newTestPoolWithDial(dial)

	var wg sync.WaitGroup
	wg.Add(2)

	var errA, errB error
	go func() {
		defer wg.Done()
		_, errA = fwd.ConnectionFor(context.Background(), "a.ns.svc.cluster.local:80")
	}()
	go func() {
		defer wg.Done()
		_, errB = fwd.ConnectionFor(context.Background(), "b.ns.svc.cluster.local:80")
	}()

	wg.Wait()

	if errA != nil {
		t.Errorf("hostport A error: %v", errA)
	}
	if errB != nil {
		t.Errorf("hostport B error: %v", errB)
	}
}

func TestConnectionFor_NonRetryableErrorPropagation(t *testing.T) {
	var callCount atomic.Int32
	dial := func(ctx context.Context, hostport string, _ []string) (*ForwardConnection, error) {
		callCount.Add(1)
		time.Sleep(50 * time.Millisecond)
		return nil, NewForwardError(http.StatusNotFound, "service not found", nil)
	}

	fwd := newTestPoolWithDial(dial)
	const N = 5
	var wg sync.WaitGroup
	errs := make([]error, N)

	wg.Add(N)
	for i := range N {
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = fwd.ConnectionFor(context.Background(), "missing.ns.svc.cluster.local:80")
		}(i)
	}
	wg.Wait()

	if got := callCount.Load(); got != 1 {
		t.Errorf("dial called %d times, want 1", got)
	}

	for i, err := range errs {
		if err == nil {
			t.Errorf("goroutine %d: expected error, got nil", i)
			continue
		}
		code := forwardErrorStatusCode(err)
		if code != http.StatusNotFound {
			t.Errorf("goroutine %d: status = %d, want 404", i, code)
		}
	}
}

func TestConnectionFor_RetryableErrorReCreation(t *testing.T) {
	var callCount atomic.Int32
	dial := func(ctx context.Context, hostport string, _ []string) (*ForwardConnection, error) {
		n := callCount.Add(1)
		if n == 1 {
			time.Sleep(50 * time.Millisecond)
			return nil, NewForwardError(http.StatusBadGateway, "upstream error", nil)
		}

		return &ForwardConnection{
			Conn:      newMockConnection(),
			StartTime: time.Now(),
		}, nil
	}

	fwd := newTestPoolWithDial(dial)

	var wg sync.WaitGroup
	wg.Add(2)

	var conn1, conn2 *ForwardConnection
	var err1, err2 error

	go func() {
		defer wg.Done()
		conn1, err1 = fwd.ConnectionFor(context.Background(), "svc.ns.svc.cluster.local:80")
	}()

	time.Sleep(10 * time.Millisecond)
	go func() {
		defer wg.Done()
		conn2, err2 = fwd.ConnectionFor(context.Background(), "svc.ns.svc.cluster.local:80")
	}()

	wg.Wait()

	if err1 != nil {
		t.Errorf("goroutine 1 error: %v", err1)
	}
	if err2 != nil {
		t.Errorf("goroutine 2 error: %v", err2)
	}
	if conn1 == nil || conn2 == nil {
		t.Fatal("expected non-nil connections")
	}
	if conn1 != conn2 {
		t.Log("goroutines got different connection objects (acceptable if both succeeded)")
	}
}

func TestConnectionFor_ContextCancellation(t *testing.T) {
	dial := func(ctx context.Context, hostport string, _ []string) (*ForwardConnection, error) {
		<-ctx.Done()
		return nil, NewForwardError(http.StatusBadGateway, "context cancelled", ctx.Err())
	}

	fwd := newTestPoolWithDial(dial)

	creatorCtx, creatorCancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		fwd.ConnectionFor(creatorCtx, "svc.ns.svc.cluster.local:80")
	}()

	time.Sleep(20 * time.Millisecond)

	waiterCtx, waiterCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer waiterCancel()

	_, err := fwd.ConnectionFor(waiterCtx, "svc.ns.svc.cluster.local:80")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiter error = %v, want context.DeadlineExceeded", err)
	}

	creatorCancel()
	wg.Wait()
}

func TestConnectionFor_RoundRobin(t *testing.T) {
	// Pre-populate a set with 3 connections and verify round-robin selection.
	conns := make([]*ForwardConnection, 3)
	for i := range conns {
		conns[i] = &ForwardConnection{
			Conn:      newMockConnection(),
			StartTime: time.Now(),
			PodName:   fmt.Sprintf("pod-%d", i),
		}
		conns[i].Touch()
	}

	fwd := &ForwardPool{
		Logger: slog.Default(),
		cache: map[string]*connectionSet{
			"svc.ns.svc.cluster.local:80": {conns: conns},
		},
		inflight: map[string]*inflightEntry{},
		ctx:      context.Background(),
	}

	seen := make([]string, 6)
	for i := range 6 {
		fc, err := fwd.ConnectionFor(context.Background(), "svc.ns.svc.cluster.local:80")
		if err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
		seen[i] = fc.PodName
	}

	// With round-robin, we expect cycling through the 3 pods twice.
	for i := range 3 {
		if seen[i] != seen[i+3] {
			t.Errorf("expected round-robin cycle, but call %d=%q != call %d=%q", i, seen[i], i+3, seen[i+3])
		}
	}

	// All three pods should appear in the first 3 calls.
	unique := map[string]bool{}
	for _, name := range seen[:3] {
		unique[name] = true
	}
	if len(unique) != 3 {
		t.Errorf("expected 3 unique pods in first 3 calls, got %d: %v", len(unique), seen[:3])
	}
}

func TestConnectionFor_BackgroundExpansion(t *testing.T) {
	var callCount atomic.Int32
	dial := func(ctx context.Context, hostport string, _ []string) (*ForwardConnection, error) {
		n := callCount.Add(1)
		return &ForwardConnection{
			Conn:      newMockConnection(),
			StartTime: time.Now(),
			PodUID:    fmt.Sprintf("uid-%d", n),
			PodName:   fmt.Sprintf("pod-%d", n),
		}, nil
	}

	fwd := &ForwardPool{
		Logger:             slog.Default(),
		MaxConnsPerService: 3,
		cache:              map[string]*connectionSet{},
		inflight:           map[string]*inflightEntry{},
		ctx:                context.Background(),
		dialFunc:           dial,
	}

	// First ConnectionFor creates 1 connection and kicks off background expansion.
	fc, err := fwd.ConnectionFor(context.Background(), "svc.ns.svc.cluster.local:80")
	if err != nil {
		t.Fatalf("ConnectionFor error: %v", err)
	}
	if fc == nil {
		t.Fatal("ConnectionFor returned nil")
	}

	// Poll until the set fills to MaxConnsPerService.
	deadline := time.After(5 * time.Second)
	for {
		fwd.mut.RLock()
		cs := fwd.cache["svc.ns.svc.cluster.local:80"]
		n := 0
		if cs != nil {
			n = cs.len()
		}
		fwd.mut.RUnlock()

		if n >= 3 {
			break
		}

		select {
		case <-deadline:
			t.Fatalf("timed out waiting for expansion, got %d connections", n)
		case <-time.After(10 * time.Millisecond):
		}
	}

	if got := callCount.Load(); got != 3 {
		t.Errorf("dial called %d times, want 3", got)
	}
}

func TestReapConnections_PerConnection(t *testing.T) {
	conn1 := newMockConnection()
	conn2 := newMockConnection()

	now := time.Now()
	fc1 := &ForwardConnection{
		Conn:      conn1,
		StartTime: now,
		PodName:   "pod-1",
	}
	fc1.Touch() // recently used

	fc2 := &ForwardConnection{
		Conn:      conn2,
		StartTime: now.Add(-10 * time.Minute),
		PodName:   "pod-2",
	}
	// fc2 has no Touch, so LastUsedAt returns StartTime (10m ago)

	fwd := &ForwardPool{
		Logger:      slog.Default(),
		IdleTimeout: 5 * time.Minute,
		cache: map[string]*connectionSet{
			"svc.ns.svc.cluster.local:80": {conns: []*ForwardConnection{fc1, fc2}},
		},
		inflight: map[string]*inflightEntry{},
		ctx:      context.Background(),
	}

	fwd.reapConnections()

	fwd.mut.RLock()
	cs := fwd.cache["svc.ns.svc.cluster.local:80"]
	fwd.mut.RUnlock()

	if cs == nil {
		t.Fatal("expected set to remain (one connection still active)")
	}
	if cs.len() != 1 {
		t.Errorf("expected 1 connection after reap, got %d", cs.len())
	}
	if cs.conns[0].PodName != "pod-1" {
		t.Errorf("expected pod-1 to survive, got %q", cs.conns[0].PodName)
	}
	if !conn2.closed {
		t.Error("expected conn2 to be closed")
	}
}

func TestEvictConnection_ClosesEntireSet(t *testing.T) {
	mocks := []*mockConnection{newMockConnection(), newMockConnection(), newMockConnection()}
	conns := make([]*ForwardConnection, len(mocks))
	for i, m := range mocks {
		conns[i] = &ForwardConnection{
			Conn:      m,
			StartTime: time.Now(),
			PodName:   fmt.Sprintf("pod-%d", i),
		}
	}

	fwd := &ForwardPool{
		Logger: slog.Default(),
		cache: map[string]*connectionSet{
			"svc.ns.svc.cluster.local:80": {conns: conns},
		},
		inflight: map[string]*inflightEntry{},
		ctx:      context.Background(),
	}

	if !fwd.EvictConnection("svc.ns.svc.cluster.local:80") {
		t.Error("EvictConnection returned false")
	}

	if len(fwd.cache) != 0 {
		t.Errorf("cache should be empty, got %d entries", len(fwd.cache))
	}

	for i, m := range mocks {
		if !m.closed {
			t.Errorf("mock[%d] should be closed", i)
		}
	}
}
