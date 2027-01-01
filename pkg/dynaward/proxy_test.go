package dynaward

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/util/httpstream"
)

// mockStream implements httpstream.Stream backed by an io.Reader for reads
// and an io.Writer for writes. This allows independent control over both
// directions, which matches how SPDY streams behave.
type mockStream struct {
	io.Reader
	io.Writer
	headers http.Header
	id      uint32
	closeFn func() error
}

var _ httpstream.Stream = (*mockStream)(nil)

func (s *mockStream) Close() error {
	if s.closeFn != nil {
		return s.closeFn()
	}
	return nil
}

func (s *mockStream) Reset() error         { return nil }
func (s *mockStream) Headers() http.Header { return s.headers }
func (s *mockStream) Identifier() uint32   { return s.id }

// newBufferedStream creates a mockStream with readData available for reading
// and a capture buffer for writes. Returns the stream and the write buffer.
func newBufferedStream(readData []byte) (*mockStream, *bytes.Buffer) {
	writeBuf := &bytes.Buffer{}
	return &mockStream{
		Reader:  bytes.NewReader(readData),
		Writer:  writeBuf,
		headers: http.Header{},
	}, writeBuf
}

// newErrorStream creates a minimal mockStream suitable for the error stream
// slot in createStreamPair (immediately closed, never read/written).
func newErrorStream() *mockStream {
	return &mockStream{
		Reader:  &bytes.Buffer{},
		Writer:  io.Discard,
		headers: http.Header{},
	}
}

// errWriter is an io.Writer that always returns an error.
type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, fmt.Errorf("write error") }

// streamingMockConnection implements httpstream.Connection with a configurable
// CreateStream callback, allowing tests to control what streams are returned.
type streamingMockConnection struct {
	closeChan chan bool
	closed    bool
	mu        sync.Mutex
	callCount int
	createFn  func(callIndex int, headers http.Header) (httpstream.Stream, error)
	removed   []httpstream.Stream
}

var _ httpstream.Connection = (*streamingMockConnection)(nil)

func newStreamingMockConnection(createFn func(int, http.Header) (httpstream.Stream, error)) *streamingMockConnection {
	return &streamingMockConnection{
		closeChan: make(chan bool),
		createFn:  createFn,
	}
}

func (m *streamingMockConnection) CreateStream(headers http.Header) (httpstream.Stream, error) {
	m.mu.Lock()
	idx := m.callCount
	m.callCount++
	m.mu.Unlock()
	return m.createFn(idx, headers)
}

func (m *streamingMockConnection) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed {
		m.closed = true
		close(m.closeChan)
	}
	return nil
}

func (m *streamingMockConnection) CloseChan() <-chan bool      { return m.closeChan }
func (m *streamingMockConnection) SetIdleTimeout(time.Duration) {}
func (m *streamingMockConnection) RemoveStreams(streams ...httpstream.Stream) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removed = append(m.removed, streams...)
}

// httpResponse builds a raw HTTP/1.1 response byte slice.
func httpResponse(statusCode int, body string) []byte {
	return []byte(fmt.Sprintf("HTTP/1.1 %d %s\r\nContent-Length: %d\r\n\r\n%s",
		statusCode, http.StatusText(statusCode), len(body), body))
}

func TestCreateStreamPair(t *testing.T) {
	t.Run("happy path", func(t *testing.T) {
		dataStream, _ := newBufferedStream(nil)
		conn := newStreamingMockConnection(func(idx int, _ http.Header) (httpstream.Stream, error) {
			if idx == 0 {
				return newErrorStream(), nil
			}
			return dataStream, nil
		})

		sp, err := createStreamPair(conn, 8080)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer sp.Close()

		if sp.Data != dataStream {
			t.Error("data stream mismatch")
		}
		if sp.RequestID == "" {
			t.Error("RequestID should be set")
		}
	})

	t.Run("error stream creation failure", func(t *testing.T) {
		conn := newStreamingMockConnection(func(_ int, _ http.Header) (httpstream.Stream, error) {
			return nil, fmt.Errorf("boom")
		})

		_, err := createStreamPair(conn, 8080)
		if err == nil {
			t.Fatal("expected error")
		}
		if !strings.Contains(err.Error(), "cannot create error stream") {
			t.Errorf("error = %q, want substring %q", err.Error(), "cannot create error stream")
		}
	})

	t.Run("data stream creation failure cleans up error stream", func(t *testing.T) {
		conn := newStreamingMockConnection(func(idx int, _ http.Header) (httpstream.Stream, error) {
			if idx == 0 {
				return newErrorStream(), nil
			}
			return nil, fmt.Errorf("boom")
		})

		_, err := createStreamPair(conn, 8080)
		if err == nil {
			t.Fatal("expected error")
		}
		if !strings.Contains(err.Error(), "cannot create data stream") {
			t.Errorf("error = %q, want substring %q", err.Error(), "cannot create data stream")
		}
		conn.mu.Lock()
		removed := len(conn.removed)
		conn.mu.Unlock()
		if removed != 1 {
			t.Errorf("RemoveStreams called %d times, want 1 (error stream cleanup)", removed)
		}
	})
}

func TestRoundTrip_HappyPath(t *testing.T) {
	respData := httpResponse(200, "hello")
	dataStream, writeBuf := newBufferedStream(respData)

	conn := newStreamingMockConnection(func(idx int, _ http.Header) (httpstream.Stream, error) {
		if idx == 0 {
			return newErrorStream(), nil
		}
		return dataStream, nil
	})

	fc := &ForwardConnection{Conn: conn, PodPort: 8080}
	ph := &ProxyHandler{Logger: slog.Default()}

	req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
	resp, cleanup, err := ph.roundTrip(context.Background(), fc, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer cleanup()
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}

	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello" {
		t.Errorf("body = %q, want %q", string(body), "hello")
	}

	if writeBuf.Len() == 0 {
		t.Error("expected request data written to stream")
	}
}

type roundTripErrorTest struct {
	name     string
	createFn func(int, http.Header) (httpstream.Stream, error)
	wantErr  string
}

var roundTripErrorTests = []roundTripErrorTest{
	{
		name: "error stream creation failure",
		createFn: func(_ int, _ http.Header) (httpstream.Stream, error) {
			return nil, fmt.Errorf("boom")
		},
		wantErr: "cannot create error stream",
	},
	{
		name: "data stream creation failure",
		createFn: func(idx int, _ http.Header) (httpstream.Stream, error) {
			if idx == 0 {
				return newErrorStream(), nil
			}
			return nil, fmt.Errorf("boom")
		},
		wantErr: "cannot create data stream",
	},
	{
		name: "request write failure",
		createFn: func(idx int, _ http.Header) (httpstream.Stream, error) {
			if idx == 0 {
				return newErrorStream(), nil
			}
			return &mockStream{
				Reader:  &bytes.Buffer{},
				Writer:  errWriter{},
				headers: http.Header{},
			}, nil
		},
		wantErr: "cannot write request to data stream",
	},
	{
		name: "data stream close failure",
		createFn: func(idx int, _ http.Header) (httpstream.Stream, error) {
			if idx == 0 {
				return newErrorStream(), nil
			}
			return &mockStream{
				Reader:  &bytes.Buffer{},
				Writer:  io.Discard,
				headers: http.Header{},
				closeFn: func() error { return fmt.Errorf("close failed") },
			}, nil
		},
		wantErr: "cannot close data stream",
	},
	{
		name: "invalid upstream response",
		createFn: func(idx int, _ http.Header) (httpstream.Stream, error) {
			if idx == 0 {
				return newErrorStream(), nil
			}
			s, _ := newBufferedStream([]byte("not valid http"))
			return s, nil
		},
		wantErr: "bad gateway",
	},
}

func TestRoundTrip_Errors(t *testing.T) {
	for _, tt := range roundTripErrorTests {
		t.Run(tt.name, func(t *testing.T) {
			conn := newStreamingMockConnection(tt.createFn)
			fc := &ForwardConnection{Conn: conn, PodPort: 8080}
			ph := &ProxyHandler{Logger: slog.Default()}

			req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
			_, _, err := ph.roundTrip(context.Background(), fc, req)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestRoundTrip_PostBodyForwarded(t *testing.T) {
	respData := httpResponse(200, "ok")
	dataStream, writeBuf := newBufferedStream(respData)

	conn := newStreamingMockConnection(func(idx int, _ http.Header) (httpstream.Stream, error) {
		if idx == 0 {
			return newErrorStream(), nil
		}
		return dataStream, nil
	})

	fc := &ForwardConnection{Conn: conn, PodPort: 8080}
	ph := &ProxyHandler{Logger: slog.Default()}

	body := "field=value&other=123"
	req := httptest.NewRequest("POST", "http://svc.ns.svc.cluster.local:8080/submit", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, cleanup, err := ph.roundTrip(context.Background(), fc, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer cleanup()
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}

	written := writeBuf.String()
	parsedReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(written)))
	if err != nil {
		t.Fatalf("cannot parse written request: %v", err)
	}
	defer parsedReq.Body.Close()

	gotBody, _ := io.ReadAll(parsedReq.Body)
	if string(gotBody) != body {
		t.Errorf("forwarded body = %q, want %q", string(gotBody), body)
	}

	if parsedReq.Method != "POST" {
		t.Errorf("forwarded method = %q, want POST", parsedReq.Method)
	}
}

// proxyStreamCreateFn returns a createFn for streamingMockConnection that
func proxyStreamCreateFn(respData []byte) func(int, http.Header) (httpstream.Stream, error) {
	return func(idx int, _ http.Header) (httpstream.Stream, error) {
		if idx == 0 {
			return newErrorStream(), nil
		}
		s, _ := newBufferedStream(respData)
		return s, nil
	}
}

// newCachedProxyHandler builds a ProxyHandler backed by a pool with a single
// pre-cached connection using the given mock SPDY connection.
func newCachedProxyHandler(conn httpstream.Connection, podPort int) *ProxyHandler {
	const hostport = "svc.ns.svc.cluster.local:8080"
	fc := &ForwardConnection{
		Conn:        conn,
		StartTime:   time.Now(),
		Namespace:   "ns",
		ServiceName: "svc",
		PodName:     "pod-1",
		PodPort:     podPort,
	}
	fc.Touch()

	pool := &ForwardPool{
		Logger:     slog.Default(),
		startTime:  time.Now(),
		listenAddr: "localhost:3128",
		cache:      map[string]*connectionSet{hostport: {conns: []*ForwardConnection{fc}}},
		inflight:   map[string]*inflightEntry{},
		ctx:        context.Background(),
	}

	ctrl := http.NewServeMux()
	registerControlRoutes(ctrl, pool)

	return &ProxyHandler{
		Pool:           pool,
		Logger:         slog.Default(),
		ControlMux:     ctrl,
		ControlAddr:    "localhost:3128",
		ControlEnabled: true,
	}
}

func TestServeHTTP_ProxyHappyPath(t *testing.T) {
	conn := newStreamingMockConnection(proxyStreamCreateFn(httpResponse(200, "hello world")))
	ph := newCachedProxyHandler(conn, 8080)

	req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
	w := httptest.NewRecorder()
	ph.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Errorf("status = %d, want 200", w.Code)
	}
	if got := w.Body.String(); got != "hello world" {
		t.Errorf("body = %q, want %q", got, "hello world")
	}
}

func TestServeHTTP_ProxyUpstreamHeaders(t *testing.T) {
	respBytes := []byte("HTTP/1.1 200 OK\r\nX-Custom: test-value\r\nContent-Length: 2\r\n\r\nok")
	conn := newStreamingMockConnection(proxyStreamCreateFn(respBytes))
	ph := newCachedProxyHandler(conn, 8080)

	req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/path", nil)
	w := httptest.NewRecorder()
	ph.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Errorf("status = %d, want 200", w.Code)
	}
	if got := w.Header().Get("X-Custom"); got != "test-value" {
		t.Errorf("X-Custom = %q, want %q", got, "test-value")
	}
}

func TestServeHTTP_ConnectionForError(t *testing.T) {
	pool := &ForwardPool{
		Logger:     slog.Default(),
		startTime:  time.Now(),
		listenAddr: "localhost:3128",
		cache:      map[string]*connectionSet{},
		inflight:   map[string]*inflightEntry{},
		ctx:        context.Background(),
		dialFunc: func(_ context.Context, _ string, _ []string) (*ForwardConnection, error) {
			return nil, NewForwardError(http.StatusNotFound, "service not found", nil)
		},
	}

	ph := &ProxyHandler{
		Pool:           pool,
		Logger:         slog.Default(),
		ControlMux:     http.NewServeMux(),
		ControlAddr:    "localhost:3128",
		ControlEnabled: false,
	}

	req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
	w := httptest.NewRecorder()
	ph.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestServeHTTP_ControlRouting(t *testing.T) {
	t.Run("enabled routes to control mux", func(t *testing.T) {
		pool := newTestPool()
		ctrl := http.NewServeMux()
		registerControlRoutes(ctrl, pool)

		ph := &ProxyHandler{
			Pool:           pool,
			Logger:         slog.Default(),
			ControlMux:     ctrl,
			ControlAddr:    "localhost:3128",
			ControlEnabled: true,
		}

		req := httptest.NewRequest("GET", "http://localhost:3128/api/v1/status", nil)
		w := httptest.NewRecorder()
		ph.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want 200", w.Code)
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
	})

	t.Run("disabled returns 403", func(t *testing.T) {
		pool := newTestPool()
		ph := &ProxyHandler{
			Pool:           pool,
			Logger:         slog.Default(),
			ControlMux:     http.NewServeMux(),
			ControlAddr:    "localhost:3128",
			ControlEnabled: false,
		}

		req := httptest.NewRequest("GET", "http://localhost:3128/api/v1/status", nil)
		w := httptest.NewRecorder()
		ph.ServeHTTP(w, req)

		if w.Code != http.StatusForbidden {
			t.Errorf("status = %d, want 403", w.Code)
		}
	})

	t.Run("non-control host is not routed to control mux", func(t *testing.T) {
		pool := &ForwardPool{
			Logger:     slog.Default(),
			startTime:  time.Now(),
			listenAddr: "localhost:3128",
			cache:      map[string]*connectionSet{},
			inflight:   map[string]*inflightEntry{},
			ctx:        context.Background(),
			dialFunc: func(_ context.Context, _ string, _ []string) (*ForwardConnection, error) {
				return nil, NewForwardError(http.StatusBadRequest, "bad host", nil)
			},
		}

		ph := &ProxyHandler{
			Pool:           pool,
			Logger:         slog.Default(),
			ControlMux:     http.NewServeMux(),
			ControlAddr:    "localhost:3128",
			ControlEnabled: true,
		}

		req := httptest.NewRequest("GET", "http://other.host:9999/api/v1/status", nil)
		w := httptest.NewRecorder()
		ph.ServeHTTP(w, req)

		if w.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400 (proxy error, not control route)", w.Code)
		}
	})
}

func TestServeHTTP_Counters(t *testing.T) {
	t.Run("successful request", func(t *testing.T) {
		conn := newStreamingMockConnection(proxyStreamCreateFn(httpResponse(200, "ok")))
		ph := newCachedProxyHandler(conn, 8080)

		baseline := ph.Pool.Metrics()

		req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
		w := httptest.NewRecorder()
		ph.ServeHTTP(w, req)

		after := ph.Pool.Metrics()
		if delta := after.TotalRequests - baseline.TotalRequests; delta != 1 {
			t.Errorf("TotalRequests delta = %d, want 1", delta)
		}
		if after.ActiveRequests != baseline.ActiveRequests {
			t.Errorf("ActiveRequests delta = %d, want 0 after request completes", after.ActiveRequests-baseline.ActiveRequests)
		}
		if delta := after.TotalErrors - baseline.TotalErrors; delta != 0 {
			t.Errorf("TotalErrors delta = %d, want 0", delta)
		}
	})

	t.Run("failed request increments error counter", func(t *testing.T) {
		pool := &ForwardPool{
			Logger:     slog.Default(),
			startTime:  time.Now(),
			listenAddr: "localhost:3128",
			cache:      map[string]*connectionSet{},
			inflight:   map[string]*inflightEntry{},
			ctx:        context.Background(),
			dialFunc: func(_ context.Context, _ string, _ []string) (*ForwardConnection, error) {
				return nil, NewForwardError(http.StatusNotFound, "not found", nil)
			},
		}

		ph := &ProxyHandler{
			Pool:        pool,
			Logger:      slog.Default(),
			ControlMux:  http.NewServeMux(),
			ControlAddr: "localhost:3128",
		}

		baseline := ph.Pool.Metrics()

		req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
		w := httptest.NewRecorder()
		ph.ServeHTTP(w, req)

		after := ph.Pool.Metrics()
		if delta := after.TotalRequests - baseline.TotalRequests; delta != 1 {
			t.Errorf("TotalRequests delta = %d, want 1", delta)
		}
		if delta := after.TotalErrors - baseline.TotalErrors; delta != 1 {
			t.Errorf("TotalErrors delta = %d, want 1", delta)
		}
	})

	t.Run("control requests do not increment proxy counters", func(t *testing.T) {
		pool := newTestPool()
		ctrl := http.NewServeMux()
		registerControlRoutes(ctrl, pool)

		ph := &ProxyHandler{
			Pool:           pool,
			Logger:         slog.Default(),
			ControlMux:     ctrl,
			ControlAddr:    "localhost:3128",
			ControlEnabled: true,
		}

		baseline := ph.Pool.Metrics()

		req := httptest.NewRequest("GET", "http://localhost:3128/api/v1/status", nil)
		w := httptest.NewRecorder()
		ph.ServeHTTP(w, req)

		after := ph.Pool.Metrics()
		if delta := after.TotalRequests - baseline.TotalRequests; delta != 0 {
			t.Errorf("TotalRequests delta = %d, want 0 for control request", delta)
		}
	})
}

// duplexMockStream is a mockStream with explicit Read/Write methods (not
// embedded interfaces) to prevent io.Copy from discovering WriteTo/ReadFrom
// optimizations on the underlying pipe types.
type duplexMockStream struct {
	reader  io.Reader
	writer  io.Writer
	headers http.Header
	id      uint32
	closeFn func() error
}

var _ httpstream.Stream = (*duplexMockStream)(nil)

func (s *duplexMockStream) Read(p []byte) (int, error)  { return s.reader.Read(p) }
func (s *duplexMockStream) Write(p []byte) (int, error) { return s.writer.Write(p) }
func (s *duplexMockStream) Close() error {
	if s.closeFn != nil {
		return s.closeFn()
	}
	return nil
}
func (s *duplexMockStream) Reset() error         { return nil }
func (s *duplexMockStream) Headers() http.Header { return s.headers }
func (s *duplexMockStream) Identifier() uint32   { return s.id }

func TestServeHTTP_CONNECT(t *testing.T) {
	// Pipes for bidirectional data flow through the CONNECT tunnel.
	//
	// upstream → client: test writes to upstreamW, proxy reads from dataStream, writes to TCP
	// client → upstream: test writes to TCP, proxy reads from clientBuf, writes to dataStream (downstreamW)
	upstreamR, upstreamW := io.Pipe()
	downstreamR, downstreamW := io.Pipe()

	dataStream := &duplexMockStream{
		reader:  upstreamR,
		writer:  downstreamW,
		headers: http.Header{},
		closeFn: func() error {
			upstreamR.Close()
			downstreamW.Close()
			return nil
		},
	}

	conn := newStreamingMockConnection(func(idx int, _ http.Header) (httpstream.Stream, error) {
		if idx == 0 {
			return newErrorStream(), nil
		}
		return dataStream, nil
	})

	ph := newCachedProxyHandler(conn, 8080)
	srv := httptest.NewServer(ph)
	defer srv.Close()

	tcpConn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer tcpConn.Close()
	tcpConn.SetDeadline(time.Now().Add(5 * time.Second))

	fmt.Fprintf(tcpConn, "CONNECT svc.ns.svc.cluster.local:8080 HTTP/1.1\r\nHost: svc.ns.svc.cluster.local:8080\r\n\r\n")

	br := bufio.NewReader(tcpConn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status line: %v", err)
	}
	if !strings.HasPrefix(statusLine, "HTTP/1.1 200") {
		t.Fatalf("status = %q, want HTTP/1.1 200", strings.TrimSpace(statusLine))
	}

	if line, err := br.ReadString('\n'); err != nil {
		t.Fatalf("read header terminator: %v", err)
	} else if strings.TrimSpace(line) != "" {
		t.Fatalf("expected empty line, got %q", line)
	}

	upstreamW.Write([]byte("from-upstream"))

	buf := make([]byte, 64)
	n, err := br.Read(buf)
	if err != nil {
		t.Fatalf("read from tunnel: %v", err)
	}
	if got := string(buf[:n]); got != "from-upstream" {
		t.Errorf("client received %q, want %q", got, "from-upstream")
	}

	// Test client → upstream: start the pipe read in a goroutine first
	// (ensuring it's blocking before we write), then write through TCP.
	// Use io.ReadAtLeast because bufio.ReadWriter.WriteTo may flush its
	// empty internal buffer first, causing a zero-byte pipe write that
	// unblocks a plain Read with (0, nil).
	type readResult struct {
		data string
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		rbuf := make([]byte, 64)
		rn, rerr := io.ReadAtLeast(downstreamR, rbuf, 1)
		ch <- readResult{data: string(rbuf[:rn]), err: rerr}
	}()

	tcpConn.Write([]byte("from-client"))

	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("read from downstream: %v", res.err)
		}
		if res.data != "from-client" {
			t.Errorf("upstream received %q, want %q", res.data, "from-client")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for client→upstream data")
	}

	upstreamW.Close()
}

func TestServeHTTP_CONNECT_Cleanup(t *testing.T) {
	upstreamR, upstreamW := io.Pipe()
	downstreamR, downstreamW := io.Pipe()

	dataStream := &duplexMockStream{
		reader:  upstreamR,
		writer:  downstreamW,
		headers: http.Header{},
		closeFn: func() error {
			upstreamR.Close()
			downstreamW.Close()
			return nil
		},
	}

	conn := newStreamingMockConnection(func(idx int, _ http.Header) (httpstream.Stream, error) {
		if idx == 0 {
			return newErrorStream(), nil
		}
		return dataStream, nil
	})

	ph := newCachedProxyHandler(conn, 8080)
	srv := httptest.NewServer(ph)
	defer srv.Close()

	tcpConn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	fmt.Fprintf(tcpConn, "CONNECT svc.ns.svc.cluster.local:8080 HTTP/1.1\r\nHost: svc.ns.svc.cluster.local:8080\r\n\r\n")

	br := bufio.NewReader(tcpConn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.HasPrefix(statusLine, "HTTP/1.1 200") {
		t.Fatalf("status = %q, want 200", strings.TrimSpace(statusLine))
	}
	br.ReadString('\n')

	upstreamW.Close()
	tcpConn.Close()
	io.Copy(io.Discard, downstreamR)

	deadline := time.After(5 * time.Second)
	for {
		conn.mu.Lock()
		removed := len(conn.removed)
		conn.mu.Unlock()
		if removed >= 2 {
			break
		}
		select {
		case <-deadline:
			conn.mu.Lock()
			t.Fatalf("RemoveStreams called %d times, want >= 2 (error + data)", len(conn.removed))
			conn.mu.Unlock()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestServeHTTP_RequestTimeout(t *testing.T) {
	pool := &ForwardPool{
		Logger:     slog.Default(),
		startTime:  time.Now(),
		listenAddr: "localhost:3128",
		cache:      map[string]*connectionSet{},
		inflight:   map[string]*inflightEntry{},
		ctx:        context.Background(),
		dialFunc: func(ctx context.Context, _ string, _ []string) (*ForwardConnection, error) {
			select {
			case <-ctx.Done():
				return nil, NewForwardError(http.StatusBadGateway, "dial timeout", ctx.Err())
			case <-time.After(10 * time.Second):
				return nil, fmt.Errorf("should not reach here")
			}
		},
	}

	ph := &ProxyHandler{
		Pool:           pool,
		Logger:         slog.Default(),
		RequestTimeout: 50 * time.Millisecond,
		ControlMux:     http.NewServeMux(),
		ControlAddr:    "localhost:3128",
	}

	req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
	w := httptest.NewRecorder()

	t0 := time.Now()
	ph.ServeHTTP(w, req)
	elapsed := time.Since(t0)

	if w.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", w.Code)
	}
	if elapsed > 2*time.Second {
		t.Errorf("request took %v, expected to abort within timeout", elapsed)
	}
}

// --- responseRecorder tests ---

// mockHijackableWriter is an http.ResponseWriter that also implements Hijacker.
type mockHijackableWriter struct {
	httptest.ResponseRecorder
	conn    net.Conn
	hijacked bool
}

func (m *mockHijackableWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	m.hijacked = true
	rw := bufio.NewReadWriter(bufio.NewReader(m.conn), bufio.NewWriter(m.conn))
	return m.conn, rw, nil
}

type responseRecorderTest struct {
	name           string
	action         func(rec *responseRecorder)
	wantStatus     int
	wantBytes      int64
	wantWroteHeader bool
}

var responseRecorderTests = []responseRecorderTest{
	{
		name:           "default status without WriteHeader",
		action:         func(rec *responseRecorder) {},
		wantStatus:     200,
		wantBytes:      0,
		wantWroteHeader: false,
	},
	{
		name: "explicit WriteHeader",
		action: func(rec *responseRecorder) {
			rec.WriteHeader(404)
		},
		wantStatus:     404,
		wantBytes:      0,
		wantWroteHeader: true,
	},
	{
		name: "Write without WriteHeader implies 200",
		action: func(rec *responseRecorder) {
			rec.Write([]byte("hello"))
		},
		wantStatus:     200,
		wantBytes:      5,
		wantWroteHeader: true,
	},
	{
		name: "double WriteHeader is no-op",
		action: func(rec *responseRecorder) {
			rec.WriteHeader(201)
			rec.WriteHeader(500)
		},
		wantStatus:     201,
		wantBytes:      0,
		wantWroteHeader: true,
	},
	{
		name: "multiple writes accumulate bytes",
		action: func(rec *responseRecorder) {
			rec.Write([]byte("abc"))
			rec.Write([]byte("de"))
		},
		wantStatus:     200,
		wantBytes:      5,
		wantWroteHeader: true,
	},
}

func TestResponseRecorder(t *testing.T) {
	for _, tt := range responseRecorderTests {
		t.Run(tt.name, func(t *testing.T) {
			inner := httptest.NewRecorder()
			rec := newResponseRecorder(inner)
			tt.action(rec)

			if rec.statusCode != tt.wantStatus {
				t.Errorf("statusCode = %d, want %d", rec.statusCode, tt.wantStatus)
			}
			if rec.bytesWritten != tt.wantBytes {
				t.Errorf("bytesWritten = %d, want %d", rec.bytesWritten, tt.wantBytes)
			}
			if rec.wroteHeader != tt.wantWroteHeader {
				t.Errorf("wroteHeader = %v, want %v", rec.wroteHeader, tt.wantWroteHeader)
			}
		})
	}
}

func TestResponseRecorder_Hijack(t *testing.T) {
	t.Run("delegates to hijackable writer", func(t *testing.T) {
		server, client := net.Pipe()
		defer server.Close()
		defer client.Close()

		inner := &mockHijackableWriter{conn: server}
		rec := newResponseRecorder(inner)

		conn, _, err := rec.Hijack()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if conn != server {
			t.Error("Hijack returned wrong connection")
		}
		if !inner.hijacked {
			t.Error("expected inner writer Hijack to be called")
		}
	})

	t.Run("error on non-hijackable writer", func(t *testing.T) {
		inner := httptest.NewRecorder()
		rec := newResponseRecorder(inner)

		_, _, err := rec.Hijack()
		if err == nil {
			t.Fatal("expected error from non-hijackable writer")
		}
	})
}

// --- Access log test helpers ---

// syncBuffer is a thread-safe wrapper around bytes.Buffer, needed because
// httptest.Server handler goroutines may write to the logger concurrently
// with the test goroutine reading the buffer (especially for CONNECT/hijack).
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (sb *syncBuffer) Write(p []byte) (int, error) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.buf.Write(p)
}

func (sb *syncBuffer) String() string {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.buf.String()
}

// newTestLogger creates a slog.Logger that writes JSON to the provided buffer
// at the specified level.
func newTestLogger(buf *syncBuffer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: level}))
}

// logEntry represents a parsed JSON log line.
type logEntry map[string]any

// parseLogLines parses newline-delimited JSON log lines from buf.
func parseLogLines(buf *syncBuffer) []logEntry {
	var entries []logEntry
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var e logEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}
		entries = append(entries, e)
	}
	return entries
}

// filterByMsg returns entries matching the given message.
func filterByMsg(entries []logEntry, msg string) []logEntry {
	var out []logEntry
	for _, e := range entries {
		if e["msg"] == msg {
			out = append(out, e)
		}
	}
	return out
}

// newLoggedCachedProxyHandler is like newCachedProxyHandler but uses a custom logger.
func newLoggedCachedProxyHandler(conn httpstream.Connection, podPort int, logger *slog.Logger) *ProxyHandler {
	const hostport = "svc.ns.svc.cluster.local:8080"
	fc := &ForwardConnection{
		Conn:        conn,
		StartTime:   time.Now().Add(-time.Second), // started before this request
		Namespace:   "ns",
		ServiceName: "svc",
		PodName:     "pod-1",
		PodPort:     podPort,
	}
	fc.Touch()

	pool := &ForwardPool{
		Logger:     logger,
		startTime:  time.Now(),
		listenAddr: "localhost:3128",
		cache:      map[string]*connectionSet{hostport: {conns: []*ForwardConnection{fc}}},
		inflight:   map[string]*inflightEntry{},
		ctx:        context.Background(),
	}

	ctrl := http.NewServeMux()
	registerControlRoutes(ctrl, pool)

	return &ProxyHandler{
		Pool:           pool,
		Logger:         logger,
		ControlMux:     ctrl,
		ControlAddr:    "localhost:3128",
		ControlEnabled: true,
	}
}

func TestAccessLog_ProxyHappyPath(t *testing.T) {
	var buf syncBuffer
	logger := newTestLogger(&buf,slog.LevelInfo)

	conn := newStreamingMockConnection(proxyStreamCreateFn(httpResponse(200, "hello")))
	ph := newLoggedCachedProxyHandler(conn, 8080, logger)

	req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
	w := httptest.NewRecorder()
	ph.ServeHTTP(w, req)

	entries := parseLogLines(&buf)
	access := filterByMsg(entries, "request_completed")
	if len(access) != 1 {
		t.Fatalf("expected 1 access log, got %d: %v", len(access), entries)
	}

	e := access[0]
	if e["method"] != "GET" {
		t.Errorf("method = %v, want GET", e["method"])
	}
	if e["path"] != "/test" {
		t.Errorf("path = %v, want /test", e["path"])
	}
	if status, ok := e["status"].(float64); !ok || int(status) != 200 {
		t.Errorf("status = %v, want 200", e["status"])
	}
	if e["pod_name"] != "pod-1" {
		t.Errorf("pod_name = %v, want pod-1", e["pod_name"])
	}
	if e["pod_namespace"] != "ns" {
		t.Errorf("pod_namespace = %v, want ns", e["pod_namespace"])
	}
	if _, ok := e["error"]; ok {
		t.Errorf("unexpected error field: %v", e["error"])
	}
	if connReuse, ok := e["conn_reuse"].(bool); !ok || !connReuse {
		t.Errorf("conn_reuse = %v, want true", e["conn_reuse"])
	}
}

func TestAccessLog_ProxyConnectionForError(t *testing.T) {
	var buf syncBuffer
	logger := newTestLogger(&buf,slog.LevelInfo)

	pool := &ForwardPool{
		Logger:     logger,
		startTime:  time.Now(),
		listenAddr: "localhost:3128",
		cache:      map[string]*connectionSet{},
		inflight:   map[string]*inflightEntry{},
		ctx:        context.Background(),
		dialFunc: func(_ context.Context, _ string, _ []string) (*ForwardConnection, error) {
			return nil, NewForwardError(http.StatusNotFound, "service not found", nil)
		},
	}

	ph := &ProxyHandler{
		Pool:           pool,
		Logger:         logger,
		ControlMux:     http.NewServeMux(),
		ControlAddr:    "localhost:3128",
		ControlEnabled: false,
	}

	req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
	w := httptest.NewRecorder()
	ph.ServeHTTP(w, req)

	entries := parseLogLines(&buf)
	access := filterByMsg(entries, "request_completed")
	if len(access) != 1 {
		t.Fatalf("expected 1 access log, got %d: %v", len(access), entries)
	}

	e := access[0]
	if _, ok := e["error"]; !ok {
		t.Error("expected error field in access log")
	}
	if status, ok := e["status"].(float64); !ok || int(status) != http.StatusNotFound {
		t.Errorf("status = %v, want 404", e["status"])
	}
	// No pod fields when ConnectionFor fails
	if _, ok := e["pod_name"]; ok {
		t.Error("unexpected pod_name in access log for connection error")
	}
}

func TestAccessLog_ProxyRoundTripError(t *testing.T) {
	var buf syncBuffer
	logger := newTestLogger(&buf,slog.LevelInfo)

	conn := newStreamingMockConnection(func(_ int, _ http.Header) (httpstream.Stream, error) {
		return nil, fmt.Errorf("boom")
	})
	ph := newLoggedCachedProxyHandler(conn, 8080, logger)

	req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
	w := httptest.NewRecorder()
	ph.ServeHTTP(w, req)

	entries := parseLogLines(&buf)
	access := filterByMsg(entries, "request_completed")
	if len(access) != 1 {
		t.Fatalf("expected 1 access log, got %d: %v", len(access), entries)
	}

	e := access[0]
	if _, ok := e["error"]; !ok {
		t.Error("expected error field in access log")
	}
	if e["pod_name"] != "pod-1" {
		t.Errorf("pod_name = %v, want pod-1", e["pod_name"])
	}
}

func TestAccessLog_ControlEnabled(t *testing.T) {
	var buf syncBuffer
	logger := newTestLogger(&buf,slog.LevelInfo)

	pool := newTestPool()
	ctrl := http.NewServeMux()
	registerControlRoutes(ctrl, pool)

	ph := &ProxyHandler{
		Pool:           pool,
		Logger:         logger,
		ControlMux:     ctrl,
		ControlAddr:    "localhost:3128",
		ControlEnabled: true,
	}

	req := httptest.NewRequest("GET", "http://localhost:3128/api/v1/status", nil)
	w := httptest.NewRecorder()
	ph.ServeHTTP(w, req)

	entries := parseLogLines(&buf)
	access := filterByMsg(entries, "request_completed")
	if len(access) != 1 {
		t.Fatalf("expected 1 access log, got %d: %v", len(access), entries)
	}

	e := access[0]
	if e["path"] != "/api/v1/status" {
		t.Errorf("path = %v, want /api/v1/status", e["path"])
	}
	// Control requests should not have pod fields
	if _, ok := e["pod_name"]; ok {
		t.Error("unexpected pod_name in control request access log")
	}
}

func TestAccessLog_ControlDisabled(t *testing.T) {
	var buf syncBuffer
	logger := newTestLogger(&buf,slog.LevelInfo)

	pool := newTestPool()
	ph := &ProxyHandler{
		Pool:           pool,
		Logger:         logger,
		ControlMux:     http.NewServeMux(),
		ControlAddr:    "localhost:3128",
		ControlEnabled: false,
	}

	req := httptest.NewRequest("GET", "http://localhost:3128/api/v1/status", nil)
	w := httptest.NewRecorder()
	ph.ServeHTTP(w, req)

	entries := parseLogLines(&buf)
	access := filterByMsg(entries, "request_completed")
	if len(access) != 1 {
		t.Fatalf("expected 1 access log, got %d: %v", len(access), entries)
	}

	e := access[0]
	if status, ok := e["status"].(float64); !ok || int(status) != 403 {
		t.Errorf("status = %v, want 403", e["status"])
	}
}

func TestAccessLog_InfoLevelOnlyOneAccessLine(t *testing.T) {
	var buf syncBuffer
	logger := newTestLogger(&buf,slog.LevelInfo)

	conn := newStreamingMockConnection(proxyStreamCreateFn(httpResponse(200, "ok")))
	ph := newLoggedCachedProxyHandler(conn, 8080, logger)

	req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
	w := httptest.NewRecorder()
	ph.ServeHTTP(w, req)

	entries := parseLogLines(&buf)
	// At Info level, there should be exactly 1 log line: the access log.
	// The old "Received proxy request", "Routing", and "ok" logs are now
	// Debug or removed.
	if len(entries) != 1 {
		for i, e := range entries {
			t.Logf("  entry[%d]: msg=%v level=%v", i, e["msg"], e["level"])
		}
		t.Fatalf("expected exactly 1 Info-level log line, got %d", len(entries))
	}
	if entries[0]["msg"] != "request_completed" {
		t.Errorf("msg = %v, want request_completed", entries[0]["msg"])
	}
}

func TestAccessLog_DebugLevelIncludesPhaseLines(t *testing.T) {
	var buf syncBuffer
	logger := newTestLogger(&buf,slog.LevelDebug)

	conn := newStreamingMockConnection(proxyStreamCreateFn(httpResponse(200, "ok")))
	ph := newLoggedCachedProxyHandler(conn, 8080, logger)

	req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
	w := httptest.NewRecorder()
	ph.ServeHTTP(w, req)

	entries := parseLogLines(&buf)
	// At Debug level we should see phase logs plus the access log.
	if len(entries) < 2 {
		t.Fatalf("expected multiple log lines at Debug level, got %d", len(entries))
	}

	access := filterByMsg(entries, "request_completed")
	if len(access) != 1 {
		t.Fatalf("expected 1 access log, got %d", len(access))
	}

	// Should see the demoted "Received proxy request" and "Routing" as Debug
	proxy := filterByMsg(entries, "Received proxy request")
	routing := filterByMsg(entries, "Routing")
	if len(proxy) != 1 {
		t.Errorf("expected 1 'Received proxy request' debug log, got %d", len(proxy))
	}
	if len(routing) != 1 {
		t.Errorf("expected 1 'Routing' debug log, got %d", len(routing))
	}
}

func TestAccessLog_ErrorHasStructuredField(t *testing.T) {
	var buf syncBuffer
	logger := newTestLogger(&buf,slog.LevelError)

	pool := &ForwardPool{
		Logger:     logger,
		startTime:  time.Now(),
		listenAddr: "localhost:3128",
		cache:      map[string]*connectionSet{},
		inflight:   map[string]*inflightEntry{},
		ctx:        context.Background(),
		dialFunc: func(_ context.Context, _ string, _ []string) (*ForwardConnection, error) {
			return nil, NewForwardError(http.StatusNotFound, "service not found", nil)
		},
	}

	ph := &ProxyHandler{
		Pool:           pool,
		Logger:         logger,
		ControlMux:     http.NewServeMux(),
		ControlAddr:    "localhost:3128",
		ControlEnabled: false,
	}

	req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
	w := httptest.NewRecorder()
	ph.ServeHTTP(w, req)

	entries := parseLogLines(&buf)
	errorLogs := filterByMsg(entries, "Proxy connection failed")
	if len(errorLogs) != 1 {
		t.Fatalf("expected 1 error log, got %d", len(errorLogs))
	}

	// The error log should have a structured "error" field, not concatenated into the message
	if _, ok := errorLogs[0]["error"]; !ok {
		t.Error("error log missing structured 'error' field")
	}
}

func TestAccessLog_CONNECTHappyPath(t *testing.T) {
	upstreamR, upstreamW := io.Pipe()
	downstreamR, downstreamW := io.Pipe()

	dataStream := &duplexMockStream{
		reader:  upstreamR,
		writer:  downstreamW,
		headers: http.Header{},
		closeFn: func() error {
			upstreamR.Close()
			downstreamW.Close()
			return nil
		},
	}

	conn := newStreamingMockConnection(func(idx int, _ http.Header) (httpstream.Stream, error) {
		if idx == 0 {
			return newErrorStream(), nil
		}
		return dataStream, nil
	})

	var buf syncBuffer
	logger := newTestLogger(&buf,slog.LevelInfo)
	ph := newLoggedCachedProxyHandler(conn, 8080, logger)
	srv := httptest.NewServer(ph)
	defer srv.Close()

	tcpConn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer tcpConn.Close()
	tcpConn.SetDeadline(time.Now().Add(5 * time.Second))

	fmt.Fprintf(tcpConn, "CONNECT svc.ns.svc.cluster.local:8080 HTTP/1.1\r\nHost: svc.ns.svc.cluster.local:8080\r\n\r\n")

	br := bufio.NewReader(tcpConn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.HasPrefix(statusLine, "HTTP/1.1 200") {
		t.Fatalf("status = %q, want 200", strings.TrimSpace(statusLine))
	}
	br.ReadString('\n')

	// Send some data through the tunnel
	upstreamW.Write([]byte("test-data"))
	readBuf := make([]byte, 64)
	n, err := br.Read(readBuf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(readBuf[:n]) != "test-data" {
		t.Errorf("got %q, want test-data", string(readBuf[:n]))
	}

	// Close to end the tunnel
	upstreamW.Close()
	tcpConn.Close()
	io.Copy(io.Discard, downstreamR)

	// Poll until the deferred access log appears. With hijacked connections,
	// httptest.Server.Close does not wait for handler completion, so we poll
	// the thread-safe buffer instead.
	deadline := time.After(5 * time.Second)
	var tunnel []logEntry
	for {
		entries := parseLogLines(&buf)
		tunnel = filterByMsg(entries, "tunnel_completed")
		if len(tunnel) == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for tunnel_completed log; got entries: %v", parseLogLines(&buf))
		case <-time.After(10 * time.Millisecond):
		}
	}

	e := tunnel[0]
	if e["method"] != "CONNECT" {
		t.Errorf("method = %v, want CONNECT", e["method"])
	}
	if e["pod_name"] != "pod-1" {
		t.Errorf("pod_name = %v, want pod-1", e["pod_name"])
	}
	if _, ok := e["bytes_sent"]; !ok {
		t.Error("missing bytes_sent field")
	}
	if _, ok := e["bytes_recv"]; !ok {
		t.Error("missing bytes_recv field")
	}
	if _, ok := e["error"]; ok {
		t.Errorf("unexpected error field: %v", e["error"])
	}
}
