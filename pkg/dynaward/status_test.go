package dynaward

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestPool() *ForwardPool {
	return &ForwardPool{
		Logger:     slog.Default(),
		startTime:  time.Now().Add(-5 * time.Minute),
		listenAddr: "localhost:3128",
		cache:      map[string]*ForwardConnection{},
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
	fwd.cache["mysvc.myns.svc.cluster.local:8080"] = fc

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

func TestStatus_UnhealthyConnection(t *testing.T) {
	fwd := newTestPool()
	conn := newMockConnection()
	conn.Close() // mark as closed
	fc := &ForwardConnection{
		Conn:      conn,
		StartTime: time.Now(),
	}
	fwd.cache["dead:80"] = fc

	status := fwd.Status()
	if status.Connections[0].Healthy {
		t.Error("expected Healthy = false for closed connection")
	}
}

func TestMetrics_EmptyPool(t *testing.T) {
	fwd := newTestPool()
	m := fwd.Metrics()

	if m.TotalRequests != 0 || m.TotalErrors != 0 || m.ActiveRequests != 0 {
		t.Errorf("expected all zeros, got %+v", m)
	}
	if m.ConnectionsActive != 0 {
		t.Errorf("ConnectionsActive = %d, want 0", m.ConnectionsActive)
	}
}

func TestMetrics_WithCounters(t *testing.T) {
	fwd := newTestPool()
	fwd.Counters.TotalRequests.Store(42)
	fwd.Counters.TotalErrors.Store(3)
	fwd.Counters.ActiveRequests.Store(2)
	fwd.Counters.ConnectionsCreated.Store(10)
	fwd.Counters.ConnectionsReaped.Store(5)
	fwd.Counters.ConnectionsFailed.Store(1)

	conn := newMockConnection()
	fwd.cache["a:80"] = &ForwardConnection{Conn: conn, StartTime: time.Now()}
	fwd.cache["b:80"] = &ForwardConnection{Conn: conn, StartTime: time.Now()}

	m := fwd.Metrics()
	if m.TotalRequests != 42 {
		t.Errorf("TotalRequests = %d, want 42", m.TotalRequests)
	}
	if m.TotalErrors != 3 {
		t.Errorf("TotalErrors = %d, want 3", m.TotalErrors)
	}
	if m.ActiveRequests != 2 {
		t.Errorf("ActiveRequests = %d, want 2", m.ActiveRequests)
	}
	if m.ConnectionsActive != 2 {
		t.Errorf("ConnectionsActive = %d, want 2", m.ConnectionsActive)
	}
	if m.ConnectionsCreated != 10 {
		t.Errorf("ConnectionsCreated = %d, want 10", m.ConnectionsCreated)
	}
	if m.ConnectionsReaped != 5 {
		t.Errorf("ConnectionsReaped = %d, want 5", m.ConnectionsReaped)
	}
	if m.ConnectionsFailed != 1 {
		t.Errorf("ConnectionsFailed = %d, want 1", m.ConnectionsFailed)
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
	fwd.Counters.TotalRequests.Store(7)

	mux := http.NewServeMux()
	registerControlRoutes(mux, fwd)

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
	if m.TotalRequests != 7 {
		t.Errorf("TotalRequests = %d, want 7", m.TotalRequests)
	}
}

func TestControlAPI_Prometheus(t *testing.T) {
	fwd := newTestPool()
	fwd.Counters.TotalRequests.Store(99)
	fwd.Counters.TotalErrors.Store(5)

	mux := http.NewServeMux()
	registerControlRoutes(mux, fwd)

	req := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200", w.Code)
	}

	body := w.Body.String()
	if !strings.Contains(body, "dynaward_requests_total 99") {
		t.Errorf("missing dynaward_requests_total 99 in body")
	}
	if !strings.Contains(body, "dynaward_errors_total 5") {
		t.Errorf("missing dynaward_errors_total 5 in body")
	}
	if !strings.Contains(body, "# TYPE dynaward_requests_total counter") {
		t.Errorf("missing TYPE header for dynaward_requests_total")
	}
}

func TestControlAPI_DeleteConnection(t *testing.T) {
	fwd := newTestPool()
	conn := newMockConnection()
	fwd.cache["svc.ns.svc.cluster.local:80"] = &ForwardConnection{
		Conn:      conn,
		StartTime: time.Now(),
	}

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
