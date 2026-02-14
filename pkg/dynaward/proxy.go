package dynaward

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/apimachinery/pkg/util/uuid"
)

// ProxyHandler implements http.Handler for the dynaward proxy. It dispatches
// incoming requests to either the control mux, the CONNECT tunnel handler,
// or the regular HTTP round-trip proxy path.
type ProxyHandler struct {
	Pool           *ForwardPool
	Logger         *slog.Logger
	RequestTimeout time.Duration
	ControlMux     *http.ServeMux
	ControlAddr    string
	ControlEnabled bool
}

// responseRecorder wraps an http.ResponseWriter to capture the status code
// and total bytes written, so the access log can report them after the handler
// completes.
type responseRecorder struct {
	http.ResponseWriter
	statusCode   int
	bytesWritten int64
	wroteHeader  bool
}

func newResponseRecorder(w http.ResponseWriter) *responseRecorder {
	return &responseRecorder{ResponseWriter: w, statusCode: 200}
}

func (rec *responseRecorder) WriteHeader(code int) {
	if rec.wroteHeader {
		return
	}
	rec.wroteHeader = true
	rec.statusCode = code
	rec.ResponseWriter.WriteHeader(code)
}

func (rec *responseRecorder) Write(b []byte) (int, error) {
	if !rec.wroteHeader {
		rec.WriteHeader(200)
	}
	n, err := rec.ResponseWriter.Write(b)
	rec.bytesWritten += int64(n)
	return n, err
}

// Hijack delegates to the underlying ResponseWriter if it supports hijacking.
func (rec *responseRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := rec.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, fmt.Errorf("underlying ResponseWriter does not implement http.Hijacker")
}

// requestInfo holds per-request metadata populated during handling and read
// by the deferred access log.
type requestInfo struct {
	startTime    time.Time
	podName      string
	podNamespace string
	podPort      int
	connReused   bool
	err          error
	bytesSent   int64 // CONNECT only: upstream → client
	bytesRecv   int64 // CONNECT only: client → upstream
}

// streamPair holds the error and data SPDY streams created for a single
// port-forward request, along with a cleanup function that removes the
// streams from the connection.
type streamPair struct {
	Error     httpstream.Stream
	Data      httpstream.Stream
	RequestID string
	cleanup   func()
}

// Close releases the streams associated with this pair.
func (sp *streamPair) Close() { sp.cleanup() }

// createStreamPair creates a matched error+data SPDY stream pair on the given
// connection. The error stream is closed immediately (matching existing
// behaviour). On partial failure the error stream is cleaned up before
// returning.
func createStreamPair(conn httpstream.Connection, podPort int) (*streamPair, error) {
	requestID := string(uuid.NewUUID())

	hdr := http.Header{}
	hdr.Set(corev1.StreamType, corev1.StreamTypeError)
	hdr.Set(corev1.PortHeader, strconv.Itoa(podPort))
	hdr.Set(corev1.PortForwardRequestIDHeader, requestID)

	estream, err := conn.CreateStream(hdr)
	if err != nil {
		return nil, fmt.Errorf("cannot create error stream: %w", err)
	}
	_ = estream.Close()

	hdr.Set(corev1.StreamType, corev1.StreamTypeData)
	dstream, err := conn.CreateStream(hdr)
	if err != nil {
		conn.RemoveStreams(estream)
		return nil, fmt.Errorf("cannot create data stream: %w", err)
	}

	return &streamPair{
		Error:     estream,
		Data:      dstream,
		RequestID: requestID,
		cleanup: func() {
			conn.RemoveStreams(estream)
			conn.RemoveStreams(dstream)
		},
	}, nil
}

// ServeHTTP satisfies http.Handler. It applies the request timeout, routes
// control requests, increments counters, and dispatches to serveProxy or
// serveCONNECT.
func (ph *ProxyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reqCtx := r.Context()
	if ph.RequestTimeout > 0 {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(reqCtx, ph.RequestTimeout)
		defer cancel()
	}

	rec := newResponseRecorder(w)
	ri := &requestInfo{startTime: time.Now()}
	defer ph.emitAccessLog(r, rec, ri)

	if r.Host == ph.ControlAddr {
		if ph.ControlEnabled {
			ph.Logger.Debug("Received control request", "host", r.Host, "path", r.URL.Path)
			ph.ControlMux.ServeHTTP(rec, r)
		} else {
			ph.Logger.Error("Control endpoint disabled", "host", r.Host)
			http.Error(rec, "Control endpoint disabled", http.StatusForbidden)
		}
		return
	}

	requestsTotal.Inc()
	activeRequests.Inc()
	defer activeRequests.Dec()
	defer func() {
		duration := time.Since(ri.startTime).Seconds()
		requestDuration.Observe(duration)
		responseSize.Observe(float64(rec.bytesWritten + ri.bytesSent))
	}()

	ph.Logger.Debug("Received proxy request", "path", r.URL.Path, "host", r.Host, "method", r.Method, "url", r.URL.String())

	if r.Method == http.MethodConnect {
		ph.serveCONNECT(rec, r, reqCtx, ri)
		return
	}

	ph.serveProxy(rec, r, reqCtx, ri)
}

// serveProxy handles regular (non-CONNECT) HTTP proxy requests. It obtains a
// forwarding connection, performs a round-trip through the SPDY data stream,
// and copies the response back to the client.
func (ph *ProxyHandler) serveProxy(rec *responseRecorder, r *http.Request, ctx context.Context, ri *requestInfo) {
	fc, err := ph.Pool.ConnectionFor(ctx, r.Host)
	if err != nil {
		ri.err = err
		errorsTotal.Inc()
		statusCode := forwardErrorStatusCode(err)
		ph.Logger.Error("Proxy connection failed", "error", err, "path", r.URL.Path, "host", r.Host, "status", statusCode)
		http.Error(rec, err.Error(), statusCode)
		return
	}

	ri.podName = fc.PodName
	ri.podNamespace = fc.Namespace
	ri.podPort = fc.PodPort
	ri.connReused = fc.StartTime.Before(ri.startTime)

	ph.Logger.Debug("Routing", "host", r.Host, "pod_namespace", fc.Namespace, "pod_name", fc.PodName, "pod_port", fc.PodPort)

	resp, cleanup, err := ph.roundTrip(ctx, fc, r)
	if err != nil {
		ri.err = err
		errorsTotal.Inc()
		ph.Logger.Error("Round-trip failed", "error", err, "path", r.URL.Path, "host", r.Host)
		http.Error(rec, err.Error(), http.StatusBadGateway)
		return
	}
	defer cleanup()
	defer resp.Body.Close()

	for key, vals := range resp.Header {
		for _, val := range vals {
			rec.Header().Add(key, val)
		}
	}
	rec.WriteHeader(resp.StatusCode)

	if _, err := io.Copy(rec, resp.Body); err != nil {
		ri.err = err
		ph.Logger.Error("Cannot copy response body", "error", err, "path", r.URL.Path, "host", r.Host)
		return
	}
}

// roundTrip performs a single HTTP round-trip over the SPDY port-forward
// connection. It creates a stream pair, writes the request to the data stream,
// and reads the response headers. The returned *http.Response body reads from
// the underlying stream, so the caller must defer the cleanup function to
// release the stream pair only after the body has been fully consumed.
func (ph *ProxyHandler) roundTrip(ctx context.Context, fc *ForwardConnection, r *http.Request) (*http.Response, func(), error) {
	sp, err := createStreamPair(fc.Conn, fc.PodPort)
	if err != nil {
		return nil, nil, err
	}

	r2 := r.Clone(ctx)
	r2.Host = fmt.Sprintf("localhost:%d", fc.PodPort)
	r2.URL.Host = r2.Host
	r2.RequestURI = r2.URL.RequestURI()

	if err := r2.Write(sp.Data); err != nil {
		sp.Close()
		return nil, nil, fmt.Errorf("cannot write request to data stream: %w", err)
	}
	if err := sp.Data.Close(); err != nil {
		sp.Close()
		return nil, nil, fmt.Errorf("cannot close data stream: %w", err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(sp.Data), r2)
	if err != nil {
		sp.Close()
		return nil, nil, fmt.Errorf("bad gateway: %w", err)
	}

	return resp, sp.Close, nil
}

// serveCONNECT handles HTTP CONNECT requests by creating an SPDY data stream
// to the target pod, hijacking the client connection, and performing
// bidirectional byte copying.
func (ph *ProxyHandler) serveCONNECT(rec *responseRecorder, r *http.Request, ctx context.Context, ri *requestInfo) {
	fc, err := ph.Pool.ConnectionFor(ctx, r.Host)
	if err != nil {
		ri.err = err
		errorsTotal.Inc()
		statusCode := forwardErrorStatusCode(err)
		ph.Logger.Error("CONNECT connection failed", "error", err, "host", r.Host, "status", statusCode)
		http.Error(rec, err.Error(), statusCode)
		return
	}

	ri.podName = fc.PodName
	ri.podNamespace = fc.Namespace
	ri.podPort = fc.PodPort
	ri.connReused = fc.StartTime.Before(ri.startTime)

	ph.Logger.Debug("CONNECT routing", "host", r.Host, "pod_namespace", fc.Namespace, "pod_name", fc.PodName, "pod_port", fc.PodPort)

	sp, err := createStreamPair(fc.Conn, fc.PodPort)
	if err != nil {
		ri.err = err
		errorsTotal.Inc()
		ph.Logger.Error("CONNECT stream pair failed", "error", err, "host", r.Host)
		http.Error(rec, err.Error(), http.StatusBadGateway)
		return
	}
	defer sp.Close()

	hj, ok := rec.ResponseWriter.(http.Hijacker)
	if !ok {
		ri.err = fmt.Errorf("hijack not supported")
		errorsTotal.Inc()
		ph.Logger.Error("CONNECT hijack not supported", "host", r.Host)
		http.Error(rec, "hijack not supported", http.StatusInternalServerError)
		return
	}

	clientConn, clientBuf, err := hj.Hijack()
	if err != nil {
		ri.err = err
		errorsTotal.Inc()
		ph.Logger.Error("CONNECT hijack failed", "error", err, "host", r.Host)
		return
	}
	defer clientConn.Close()

	fmt.Fprint(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")

	done := make(chan struct{}, 2)
	go func() {
		n, _ := io.Copy(sp.Data, clientBuf)
		ri.bytesRecv = n
		sp.Data.Close()
		done <- struct{}{}
	}()
	go func() {
		n, _ := io.Copy(clientConn, sp.Data)
		ri.bytesSent = n
		done <- struct{}{}
	}()

	// Wait for both directions to drain before cleanup runs.
	<-done
	<-done
}

// emitAccessLog writes a single structured access log line per completed request.
// For CONNECT requests, the message key is "tunnel_completed"; for all others
// (proxy and control), it is "request_completed".
func (ph *ProxyHandler) emitAccessLog(r *http.Request, rec *responseRecorder, ri *requestInfo) {
	duration := time.Since(ri.startTime).Seconds()

	attrs := []slog.Attr{
		slog.String("method", r.Method),
		slog.String("host", r.Host),
	}

	if r.Method == http.MethodConnect {
		attrs = append(attrs,
			slog.Float64("duration_seconds", duration),
			slog.Int64("bytes_sent", ri.bytesSent),
			slog.Int64("bytes_recv", ri.bytesRecv),
		)
	} else {
		attrs = append(attrs,
			slog.String("path", r.URL.Path),
			slog.Int("status", rec.statusCode),
			slog.Float64("duration_seconds", duration),
			slog.Int64("response_bytes", rec.bytesWritten),
		)
	}

	// Pod fields are only populated for proxy/CONNECT, not control requests.
	if ri.podName != "" {
		attrs = append(attrs,
			slog.String("pod_name", ri.podName),
			slog.String("pod_namespace", ri.podNamespace),
			slog.Int("pod_port", ri.podPort),
			slog.Bool("conn_reuse", ri.connReused),
		)
	}

	if ri.err != nil {
		attrs = append(attrs, slog.String("error", ri.err.Error()))
	}

	msg := "request_completed"
	if r.Method == http.MethodConnect {
		msg = "tunnel_completed"
	}

	ph.Logger.LogAttrs(r.Context(), slog.LevelInfo, msg, attrs...)
}
