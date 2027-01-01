package dynaward

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestPool() *ForwardPool {
	return &ForwardPool{
		Logger:     slog.Default(),
		startTime:  time.Now().Add(-5 * time.Minute),
		listenAddr: "localhost:3128",
		cache:      map[string]*connectionSet{},
		inflight:   map[string]*inflightEntry{},
		ctx:        context.Background(),
	}
}

func TestStatus_EmptyPool(t *testing.T) {
	fwd := newTestPool()
	status := fwd.Status()

	if status.ListenAddr != "localhost:3128" {
		t.Errorf("ListenAddr = %q, want %q", status.ListenAddr, "localhost:3128")
	}
	if status.ActiveConnections != 0 {
		t.Errorf("ActiveConnections = %d, want 0", status.ActiveConnections)
	}
	if len(status.Connections) != 0 {
		t.Errorf("Connections length = %d, want 0", len(status.Connections))
	}
	if status.UptimeSeconds < 299 {
		t.Errorf("UptimeSeconds = %f, expected ~300", status.UptimeSeconds)
	}
}

func TestStatus_PopulatedPool(t *testing.T) {
	fwd := newTestPool()
	conn := newMockConnection()
	fc := &ForwardConnection{
		Conn:        conn,
		StartTime:   time.Now().Add(-2 * time.Minute),
		Namespace:   "myns",
		ServiceName: "mysvc",
		ServicePort: "8080",
		PodName:     "pod-abc",
		PodPort:     8080,
	}
	fc.Touch()
	fwd.cache["mysvc.myns.svc.cluster.local:8080"] = &connectionSet{conns: []*ForwardConnection{fc}}

	status := fwd.Status()

	if status.ActiveConnections != 1 {
		t.Fatalf("ActiveConnections = %d, want 1", status.ActiveConnections)
	}

	c := status.Connections[0]
	if c.HostPort != "mysvc.myns.svc.cluster.local:8080" {
		t.Errorf("HostPort = %q", c.HostPort)
	}
	if c.Namespace != "myns" {
		t.Errorf("Namespace = %q", c.Namespace)
	}
	if c.Service != "mysvc" {
		t.Errorf("Service = %q", c.Service)
	}
	if c.Pod != "pod-abc" {
		t.Errorf("Pod = %q", c.Pod)
	}
	if c.PodPort != 8080 {
		t.Errorf("PodPort = %d", c.PodPort)
	}
	if !c.Healthy {
		t.Error("expected Healthy = true for open connection")
	}
	if c.AgeSeconds < 119 {
		t.Errorf("AgeSeconds = %f, expected ~120", c.AgeSeconds)
	}
}

// writerQueuingConnection queues a writer on the pool lock the first time its
// health is checked, which Status does while it holds the read lock.
type writerQueuingConnection struct {
	*mockConnection
	once       sync.Once
	queueWrite func()
}

func (c *writerQueuingConnection) CloseChan() <-chan bool {
	c.once.Do(c.queueWrite)
	return c.mockConnection.CloseChan()
}

// A reader that takes the pool lock twice deadlocks once a writer queues
// between the two. The timeout only bounds a deadlocked run.
func TestStatus_WriterQueuedDuringRead(t *testing.T) {
	fwd := newTestPool()
	conn := &writerQueuingConnection{mockConnection: newMockConnection()}
	conn.queueWrite = func() {
		go fwd.EvictConnection("absent.ns.svc.cluster.local:80")

		// TryRLock fails only once the writer is waiting for the lock.
		for fwd.mut.TryRLock() {
			fwd.mut.RUnlock()
			runtime.Gosched()
		}
	}

	cs := &connectionSet{}
	cs.add(&ForwardConnection{Conn: conn, StartTime: time.Now()})
	fwd.cache["mysvc.myns.svc.cluster.local:80"] = cs

	done := make(chan PoolStatus, 1)
	go func() { done <- fwd.Status() }()

	select {
	case status := <-done:
		if status.Metrics.ConnectionsActive != 1 {
			t.Errorf("ConnectionsActive = %d, want 1", status.Metrics.ConnectionsActive)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Status deadlocked with a queued writer")
	}
}

func TestStatus_UnhealthyConnection(t *testing.T) {
	fwd := newTestPool()
	conn := newMockConnection()
	conn.Close() // mark as closed
	fc := &ForwardConnection{
		Conn:      conn,
		StartTime: time.Now(),
	}
	fwd.cache["dead:80"] = &connectionSet{conns: []*ForwardConnection{fc}}

	status := fwd.Status()
	if status.Connections[0].Healthy {
		t.Error("expected Healthy = false for closed connection")
	}
}

func TestMetrics_EmptyPool(t *testing.T) {
	fwd := newTestPool()
	m := fwd.Metrics()

	// ConnectionsActive is derived from len(cache), so it is always absolute.
	if m.ConnectionsActive != 0 {
		t.Errorf("ConnectionsActive = %d, want 0", m.ConnectionsActive)
	}
	// ActiveRequests gauge should equal zero when no requests are in flight.
	// Other counters accumulate across tests, so we only check the gauge.
	if m.ActiveRequests != 0 {
		t.Errorf("ActiveRequests = %d, want 0", m.ActiveRequests)
	}
}

func TestMetrics_WithCounters(t *testing.T) {
	fwd := newTestPool()

	baseline := fwd.Metrics()

	// Increment each collector by a known amount.
	for range 42 {
		requestsTotal.Inc()
	}
	for range 3 {
		errorsTotal.Inc()
	}
	activeRequests.Add(2)
	defer activeRequests.Add(-2)
	for range 10 {
		connectionsCreatedTotal.Inc()
	}
	for range 5 {
		connectionsReapedTotal.Inc()
	}
	connectionsFailedTotal.Inc()

	conn := newMockConnection()
	fwd.cache["a:80"] = &connectionSet{conns: []*ForwardConnection{{Conn: conn, StartTime: time.Now()}}}
	fwd.cache["b:80"] = &connectionSet{conns: []*ForwardConnection{{Conn: conn, StartTime: time.Now()}}}

	m := fwd.Metrics()
	if delta := m.TotalRequests - baseline.TotalRequests; delta != 42 {
		t.Errorf("TotalRequests delta = %d, want 42", delta)
	}
	if delta := m.TotalErrors - baseline.TotalErrors; delta != 3 {
		t.Errorf("TotalErrors delta = %d, want 3", delta)
	}
	if delta := m.ActiveRequests - baseline.ActiveRequests; delta != 2 {
		t.Errorf("ActiveRequests delta = %d, want 2", delta)
	}
	if m.ConnectionsActive != 2 {
		t.Errorf("ConnectionsActive = %d, want 2", m.ConnectionsActive)
	}
	if delta := m.ConnectionsCreated - baseline.ConnectionsCreated; delta != 10 {
		t.Errorf("ConnectionsCreated delta = %d, want 10", delta)
	}
	if delta := m.ConnectionsReaped - baseline.ConnectionsReaped; delta != 5 {
		t.Errorf("ConnectionsReaped delta = %d, want 5", delta)
	}
	if delta := m.ConnectionsFailed - baseline.ConnectionsFailed; delta != 1 {
		t.Errorf("ConnectionsFailed delta = %d, want 1", delta)
	}
}

// --- Control API endpoint tests ---

func TestControlAPI_Status(t *testing.T) {
	fwd := newTestPool()
	mux := http.NewServeMux()
	registerControlRoutes(mux, fwd)

	req := httptest.NewRequest("GET", "/api/v1/status", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	var status PoolStatus
	if err := json.NewDecoder(w.Body).Decode(&status); err != nil {
		t.Fatalf("JSON decode error: %v", err)
	}
	if status.ListenAddr != "localhost:3128" {
		t.Errorf("ListenAddr = %q", status.ListenAddr)
	}
}

func TestControlAPI_Connections(t *testing.T) {
	fwd := newTestPool()
	mux := http.NewServeMux()
	registerControlRoutes(mux, fwd)

	req := httptest.NewRequest("GET", "/api/v1/connections", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200", w.Code)
	}

	var conns []ConnectionStatus
	if err := json.NewDecoder(w.Body).Decode(&conns); err != nil {
		t.Fatalf("JSON decode error: %v", err)
	}
	if len(conns) != 0 {
		t.Errorf("expected 0 connections, got %d", len(conns))
	}
}

func TestControlAPI_Metrics(t *testing.T) {
	fwd := newTestPool()

	mux := http.NewServeMux()
	registerControlRoutes(mux, fwd)

	// Record baseline, then increment.
	baseline := fwd.Metrics()
	for range 7 {
		requestsTotal.Inc()
	}

	req := httptest.NewRequest("GET", "/api/v1/metrics", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200", w.Code)
	}

	var m RequestMetrics
	if err := json.NewDecoder(w.Body).Decode(&m); err != nil {
		t.Fatalf("JSON decode error: %v", err)
	}
	if delta := m.TotalRequests - baseline.TotalRequests; delta != 7 {
		t.Errorf("TotalRequests delta = %d, want 7", delta)
	}
}

func TestControlAPI_Prometheus(t *testing.T) {
	fwd := newTestPool()
	registerConnectionsActiveGauge(fwd)

	mux := http.NewServeMux()
	registerControlRoutes(mux, fwd)

	req := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200", w.Code)
	}

	body := w.Body.String()
	for _, name := range []string{
		"dynaward_requests_total",
		"dynaward_errors_total",
		"dynaward_active_requests",
		"dynaward_connections_active",
		"dynaward_connections_created_total",
		"dynaward_connections_reaped_total",
		"dynaward_connections_failed_total",
		"dynaward_request_duration_seconds",
		"dynaward_response_size_bytes",
	} {
		if !strings.Contains(body, "# TYPE "+name) {
			t.Errorf("missing TYPE header for %s", name)
		}
	}
}

func TestControlAPI_DeleteConnection(t *testing.T) {
	fwd := newTestPool()
	conn := newMockConnection()
	fwd.cache["svc.ns.svc.cluster.local:80"] = &connectionSet{conns: []*ForwardConnection{
		{
			Conn:      conn,
			StartTime: time.Now(),
		},
	}}

	mux := http.NewServeMux()
	registerControlRoutes(mux, fwd)

	t.Run("delete existing", func(t *testing.T) {
		req := httptest.NewRequest("DELETE", "/api/v1/connections/svc.ns.svc.cluster.local:80", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		if w.Code != http.StatusNoContent {
			t.Errorf("status code = %d, want 204", w.Code)
		}
		if len(fwd.cache) != 0 {
			t.Errorf("cache should be empty after delete")
		}
	})

	t.Run("delete non-existing", func(t *testing.T) {
		req := httptest.NewRequest("DELETE", "/api/v1/connections/missing:80", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		if w.Code != http.StatusNotFound {
			t.Errorf("status code = %d, want 404", w.Code)
		}
	})
}

func TestControlAPI_Index(t *testing.T) {
	fwd := newTestPool()
	mux := http.NewServeMux()
	registerControlRoutes(mux, fwd)

	req := httptest.NewRequest("GET", "/", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if !strings.Contains(w.Body.String(), "kubectl-dynaward") {
		t.Error("HTML body should contain kubectl-dynaward")
	}
}
