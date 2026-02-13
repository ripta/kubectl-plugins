package dynaward

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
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
	t0 := time.Now()

	if r.Host == ph.ControlAddr {
		if ph.ControlEnabled {
			ph.Logger.Info("Received control request", "host", r.Host, "path", r.URL.Path)
			ph.ControlMux.ServeHTTP(w, r)
		} else {
			ph.Logger.Error("Received control request, but control endpoint disabled", "host", r.Host)
			http.Error(w, "Control endpoint disabled", http.StatusForbidden)
		}
		return
	}

	ph.Pool.Counters.TotalRequests.Add(1)
	ph.Pool.Counters.ActiveRequests.Add(1)
	defer ph.Pool.Counters.ActiveRequests.Add(-1)

	ph.Logger.Info("Received proxy request", "path", r.URL.Path, "host", r.Host, "method", r.Method, "url", r.URL.String())

	if r.Method == http.MethodConnect {
		ph.serveCONNECT(w, r, reqCtx, t0)
		return
	}

	ph.serveProxy(w, r, reqCtx, t0)
}

// serveProxy handles regular (non-CONNECT) HTTP proxy requests. It obtains a
// forwarding connection, performs a round-trip through the SPDY data stream,
// and copies the response back to the client.
func (ph *ProxyHandler) serveProxy(w http.ResponseWriter, r *http.Request, ctx context.Context, t0 time.Time) {
	fc, err := ph.Pool.ConnectionFor(ctx, r.Host)
	if err != nil {
		ph.Pool.Counters.TotalErrors.Add(1)
		statusCode := forwardErrorStatusCode(err)
		ph.Logger.Error("Error: "+err.Error(), "path", r.URL.Path, "host", r.Host, "status", statusCode)
		http.Error(w, err.Error(), statusCode)
		return
	}

	ph.Logger.Info("Routing", "host", r.Host, "pod_namespace", fc.Namespace, "pod_name", fc.PodName, "pod_port", fc.PodPort)

	resp, cleanup, err := ph.roundTrip(ctx, fc, r)
	if err != nil {
		ph.Pool.Counters.TotalErrors.Add(1)
		ph.Logger.Error(err.Error(), "path", r.URL.Path, "host", r.Host)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer cleanup()
	defer resp.Body.Close()

	for key, vals := range resp.Header {
		for _, val := range vals {
			w.Header().Add(key, val)
		}
	}
	w.WriteHeader(resp.StatusCode)

	n, err := io.Copy(w, resp.Body)
	if err != nil {
		ph.Logger.Error("cannot copy response body: "+err.Error(), "path", r.URL.Path, "host", r.Host)
		return
	}

	ph.Logger.Info("ok", "response_status", resp.StatusCode, "response_length_bytes", n, "request_duration_seconds", time.Since(t0).Seconds())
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
func (ph *ProxyHandler) serveCONNECT(w http.ResponseWriter, r *http.Request, ctx context.Context, t0 time.Time) {
	fc, err := ph.Pool.ConnectionFor(ctx, r.Host)
	if err != nil {
		ph.Pool.Counters.TotalErrors.Add(1)
		statusCode := forwardErrorStatusCode(err)
		ph.Logger.Error("CONNECT error: "+err.Error(), "host", r.Host, "status", statusCode)
		http.Error(w, err.Error(), statusCode)
		return
	}

	ph.Logger.Info("CONNECT routing", "host", r.Host, "pod_namespace", fc.Namespace, "pod_name", fc.PodName, "pod_port", fc.PodPort)

	sp, err := createStreamPair(fc.Conn, fc.PodPort)
	if err != nil {
		ph.Pool.Counters.TotalErrors.Add(1)
		ph.Logger.Error("CONNECT: "+err.Error(), "host", r.Host)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer sp.Close()

	hj, ok := w.(http.Hijacker)
	if !ok {
		ph.Pool.Counters.TotalErrors.Add(1)
		ph.Logger.Error("CONNECT: response writer does not support hijacking", "host", r.Host)
		http.Error(w, "hijack not supported", http.StatusInternalServerError)
		return
	}

	clientConn, clientBuf, err := hj.Hijack()
	if err != nil {
		ph.Pool.Counters.TotalErrors.Add(1)
		ph.Logger.Error("CONNECT: cannot hijack connection: "+err.Error(), "host", r.Host)
		return
	}
	defer clientConn.Close()

	fmt.Fprint(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")

	done := make(chan struct{}, 2)
	go func() {
		io.Copy(sp.Data, clientBuf)
		sp.Data.Close()
		done <- struct{}{}
	}()
	go func() {
		io.Copy(clientConn, sp.Data)
		done <- struct{}{}
	}()

	// XXX(ripta): wait for both directions to drain before cleanup runs.
	<-done
	<-done
	ph.Logger.Info("CONNECT done", "host", r.Host, "request_duration_seconds", time.Since(t0).Seconds())
}
