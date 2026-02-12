package dynaward

import (
	"bufio"
	"bytes"
	"context"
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

// --- Mock infrastructure ---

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

// --- createStreamPair tests ---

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

// --- roundTrip tests ---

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
	resp, err := ph.roundTrip(context.Background(), fc, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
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
			_, err := ph.roundTrip(context.Background(), fc, req)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tt.wantErr)
			}
		})
	}
}

// --- ServeHTTP integration tests ---

// proxyStreamCreateFn returns a createFn for streamingMockConnection that
// provides a no-op error stream and a data stream pre-loaded with respData.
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
		cache:      map[string]*ForwardConnection{hostport: fc},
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
		cache:      map[string]*ForwardConnection{},
		inflight:   map[string]*inflightEntry{},
		ctx:        context.Background(),
		dialFunc: func(_ context.Context, _ string) (*ForwardConnection, error) {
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
			cache:      map[string]*ForwardConnection{},
			inflight:   map[string]*inflightEntry{},
			ctx:        context.Background(),
			dialFunc: func(_ context.Context, _ string) (*ForwardConnection, error) {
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

		// Should go through proxy path, not control path
		if w.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400 (proxy error, not control route)", w.Code)
		}
	})
}

func TestServeHTTP_Counters(t *testing.T) {
	t.Run("successful request", func(t *testing.T) {
		conn := newStreamingMockConnection(proxyStreamCreateFn(httpResponse(200, "ok")))
		ph := newCachedProxyHandler(conn, 8080)

		req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
		w := httptest.NewRecorder()
		ph.ServeHTTP(w, req)

		if got := ph.Pool.Counters.TotalRequests.Load(); got != 1 {
			t.Errorf("TotalRequests = %d, want 1", got)
		}
		if got := ph.Pool.Counters.ActiveRequests.Load(); got != 0 {
			t.Errorf("ActiveRequests = %d, want 0 after request completes", got)
		}
		if got := ph.Pool.Counters.TotalErrors.Load(); got != 0 {
			t.Errorf("TotalErrors = %d, want 0", got)
		}
	})

	t.Run("failed request increments error counter", func(t *testing.T) {
		pool := &ForwardPool{
			Logger:     slog.Default(),
			startTime:  time.Now(),
			listenAddr: "localhost:3128",
			cache:      map[string]*ForwardConnection{},
			inflight:   map[string]*inflightEntry{},
			ctx:        context.Background(),
			dialFunc: func(_ context.Context, _ string) (*ForwardConnection, error) {
				return nil, NewForwardError(http.StatusNotFound, "not found", nil)
			},
		}

		ph := &ProxyHandler{
			Pool:       pool,
			Logger:     slog.Default(),
			ControlMux: http.NewServeMux(),
			ControlAddr: "localhost:3128",
		}

		req := httptest.NewRequest("GET", "http://svc.ns.svc.cluster.local:8080/test", nil)
		w := httptest.NewRecorder()
		ph.ServeHTTP(w, req)

		if got := ph.Pool.Counters.TotalRequests.Load(); got != 1 {
			t.Errorf("TotalRequests = %d, want 1", got)
		}
		if got := ph.Pool.Counters.TotalErrors.Load(); got != 1 {
			t.Errorf("TotalErrors = %d, want 1", got)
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

		req := httptest.NewRequest("GET", "http://localhost:3128/api/v1/status", nil)
		w := httptest.NewRecorder()
		ph.ServeHTTP(w, req)

		if got := ph.Pool.Counters.TotalRequests.Load(); got != 0 {
			t.Errorf("TotalRequests = %d, want 0 for control request", got)
		}
	})
}

// --- CONNECT tunnel tests ---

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

	// Open raw TCP connection to the test server.
	tcpConn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer tcpConn.Close()
	tcpConn.SetDeadline(time.Now().Add(5 * time.Second))

	// Send CONNECT request.
	fmt.Fprintf(tcpConn, "CONNECT svc.ns.svc.cluster.local:8080 HTTP/1.1\r\nHost: svc.ns.svc.cluster.local:8080\r\n\r\n")

	// Read the 200 Connection Established response line-by-line to avoid
	// http.ReadResponse trying to read a body.
	br := bufio.NewReader(tcpConn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status line: %v", err)
	}
	if !strings.HasPrefix(statusLine, "HTTP/1.1 200") {
		t.Fatalf("status = %q, want HTTP/1.1 200", strings.TrimSpace(statusLine))
	}
	// Read the trailing empty line.
	if line, err := br.ReadString('\n'); err != nil {
		t.Fatalf("read header terminator: %v", err)
	} else if strings.TrimSpace(line) != "" {
		t.Fatalf("expected empty line, got %q", line)
	}

	// Test upstream → client: inject data on the upstream side and read it
	// from the TCP connection.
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

	// Close the upstream writer to let the proxy's upstream→client goroutine
	// finish, which allows the handler to return cleanly.
	upstreamW.Close()
}

// --- Timeout test ---

func TestServeHTTP_RequestTimeout(t *testing.T) {
	pool := &ForwardPool{
		Logger:     slog.Default(),
		startTime:  time.Now(),
		listenAddr: "localhost:3128",
		cache:      map[string]*ForwardConnection{},
		inflight:   map[string]*inflightEntry{},
		ctx:        context.Background(),
		dialFunc: func(ctx context.Context, _ string) (*ForwardConnection, error) {
			// Block until the request timeout cancels the context.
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
