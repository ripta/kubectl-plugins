package dynaward

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
)

func (o *Options) Run(f cmdutil.Factory) error {
	sho := slog.HandlerOptions{}
	switch o.Verbosity {
	case InfoVerbosityLevel:
		sho.Level = slog.LevelInfo
	default:
		sho.Level = slog.LevelDebug
	}

	logger := slog.New(slog.NewJSONHandler(o.ErrOut, &sho))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	handler, closer, err := o.wrapServe(ctx, logger, f)
	if err != nil {
		return err
	}
	defer func() {
		logger.Info("Cleaning up")
		if closer != nil {
			closer()
		}
	}()

	srv := &http.Server{
		Addr:    o.Listen,
		Handler: handler,
	}

	go func() {
		<-ctx.Done()
		logger.Info("Shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Error("Shutdown error", "error", err)
		}
	}()

	logger.Info("Listening", "addr", o.Listen)
	if o.Control {
		logger.Info("Control endpoint enabled at http://" + o.Listen + "/")
	}
	err = srv.ListenAndServe()
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

// allowedNamespaces returns the namespace list to enforce on the pool.
// Only restricts when the user explicitly passed -n; -A or default context
// yields an empty list (allow all).
func (o *Options) allowedNamespaces() []string {
	if o.ExplicitNamespace {
		return o.Namespaces
	}
	return nil
}

func (o *Options) wrapServe(ctx context.Context, logger *slog.Logger, f cmdutil.Factory) (http.HandlerFunc, func(), error) {
	kc, err := f.KubernetesClientSet()
	if err != nil {
		return nil, nil, err
	}

	rc, err := f.ToRESTConfig()
	if err != nil {
		return nil, nil, err
	}

	fwd := &ForwardPool{
		Client:            kc,
		Config:            rc,
		Logger:            logger,
		ConnectTimeout:    o.ConnectTimeout,
		IdleTimeout:       o.IdleTimeout,
		ConnectionTTL:     o.ConnectionTTL,
		AllowedNamespaces: o.allowedNamespaces(),
		startTime:         time.Now(),
		listenAddr:        o.Listen,
		cache:             map[string]*ForwardConnection{},
		inflight:          map[string]*inflightEntry{},
		ctx:               ctx,
	}
	go fwd.StartReaper()

	ctrl := http.NewServeMux()
	registerControlRoutes(ctrl, fwd)

	hnd := func(w http.ResponseWriter, r *http.Request) {
		reqCtx := r.Context()
		if o.RequestTimeout > 0 {
			var cancel context.CancelFunc
			reqCtx, cancel = context.WithTimeout(reqCtx, o.RequestTimeout)
			defer cancel()
		}
		t0 := time.Now()

		if r.Host == o.Listen {
			if o.Control {
				logger.Info("Received control request", "host", r.Host, "path", r.URL.Path)
				ctrl.ServeHTTP(w, r)
			} else {
				logger.Error("Received control request, but control endpoint disabled", "host", r.Host)
				http.Error(w, "Control endpoint disabled", http.StatusForbidden)
			}
			return
		}

		fwd.Counters.TotalRequests.Add(1)
		fwd.Counters.ActiveRequests.Add(1)
		defer fwd.Counters.ActiveRequests.Add(-1)

		logger.Info("Received proxy request", "path", r.URL.Path, "host", r.Host, "method", r.Method, "url", r.URL.String())

		if r.Method == http.MethodConnect {
			fc, err := fwd.ConnectionFor(reqCtx, r.Host)
			if err != nil {
				fwd.Counters.TotalErrors.Add(1)
				statusCode := forwardErrorStatusCode(err)
				logger.Error("CONNECT error: "+err.Error(), "host", r.Host, "status", statusCode)
				http.Error(w, err.Error(), statusCode)
				return
			}

			logger.Info("CONNECT routing", "host", r.Host, "pod_namespace", fc.Namespace, "pod_name", fc.PodName, "pod_port", fc.PodPort)
			if err := handleCONNECT(w, r, fc, logger); err != nil {
				fwd.Counters.TotalErrors.Add(1)
			}
			logger.Info("CONNECT done", "host", r.Host, "request_duration_seconds", time.Since(t0).Seconds())
			return
		}

		fc, err := fwd.ConnectionFor(reqCtx, r.Host)
		if err != nil {
			fwd.Counters.TotalErrors.Add(1)
			statusCode := forwardErrorStatusCode(err)
			logger.Error("Error: "+err.Error(), "path", r.URL.Path, "host", r.Host, "status", statusCode)
			http.Error(w, err.Error(), statusCode)
			return
		}

		logger.Info("Routing", "host", r.Host, "pod_namespace", fc.Namespace, "pod_name", fc.PodName, "pod_port", fc.PodPort)

		hdr := http.Header{}
		hdr.Set(corev1.StreamType, corev1.StreamTypeError)
		hdr.Set(corev1.PortHeader, strconv.Itoa(fc.PodPort))
		hdr.Set(corev1.PortForwardRequestIDHeader, string(uuid.NewUUID()))

		estream, err := fc.Conn.CreateStream(hdr)
		if err != nil {
			fwd.Counters.TotalErrors.Add(1)
			logger.Error("cannot create error stream: "+err.Error(), "path", r.URL.Path, "host", r.Host)
			http.Error(w, "cannot create error stream: "+err.Error(), http.StatusBadGateway)
			return
		}
		_ = estream.Close()
		defer fc.Conn.RemoveStreams(estream)

		hdr.Set(corev1.StreamType, corev1.StreamTypeData)
		dstream, err := fc.Conn.CreateStream(hdr)
		if err != nil {
			fwd.Counters.TotalErrors.Add(1)
			logger.Error("cannot create data stream: "+err.Error(), "path", r.URL.Path, "host", r.Host)
			http.Error(w, "cannot create data stream: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer fc.Conn.RemoveStreams(dstream)

		r2 := r.Clone(reqCtx)
		r2.Host = fmt.Sprintf("localhost:%d", fc.PodPort)
		r2.URL.Host = r2.Host
		r2.RequestURI = r2.URL.RequestURI()

		if err := r2.Write(dstream); err != nil {
			fwd.Counters.TotalErrors.Add(1)
			logger.Error("cannot write request to data stream: "+err.Error(), "path", r.URL.Path, "host", r.Host)
			http.Error(w, "cannot write request to data stream: "+err.Error(), http.StatusBadGateway)
			return
		}
		if err := dstream.Close(); err != nil {
			fwd.Counters.TotalErrors.Add(1)
			logger.Error("cannot close data stream: "+err.Error(), "path", r.URL.Path, "host", r.Host)
			http.Error(w, "cannot close data stream: "+err.Error(), http.StatusBadGateway)
			return
		}

		resp, err := http.ReadResponse(bufio.NewReader(dstream), r2)
		if err != nil {
			fwd.Counters.TotalErrors.Add(1)
			logger.Error("cannot parse upstream response: "+err.Error(), "path", r.URL.Path, "host", r.Host)
			http.Error(w, "bad gateway: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		for key, vals := range resp.Header {
			for _, val := range vals {
				w.Header().Add(key, val)
			}
		}
		w.WriteHeader(resp.StatusCode)

		n, err := io.Copy(w, resp.Body)
		if err != nil {
			logger.Error("cannot copy response body: "+err.Error(), "path", r.URL.Path, "host", r.Host)
			return
		}

		logger.Info("ok", "response_status", resp.StatusCode, "response_length_bytes", n, "request_duration_seconds", time.Since(t0).Seconds())
	}

	return hnd, fwd.Close, nil
}

// handleCONNECT implements the HTTP CONNECT method for tunneling through the
// proxy. It creates an SPDY data stream to the target pod, hijacks the client
// connection, and performs bidirectional byte copying.
func handleCONNECT(w http.ResponseWriter, r *http.Request, fc *ForwardConnection, logger *slog.Logger) error {
	hdr := http.Header{}
	hdr.Set(corev1.StreamType, corev1.StreamTypeError)
	hdr.Set(corev1.PortHeader, strconv.Itoa(fc.PodPort))
	hdr.Set(corev1.PortForwardRequestIDHeader, string(uuid.NewUUID()))

	estream, err := fc.Conn.CreateStream(hdr)
	if err != nil {
		logger.Error("CONNECT: cannot create error stream: "+err.Error(), "host", r.Host)
		http.Error(w, "cannot create error stream: "+err.Error(), http.StatusBadGateway)
		return err
	}
	_ = estream.Close()
	defer fc.Conn.RemoveStreams(estream)

	hdr.Set(corev1.StreamType, corev1.StreamTypeData)
	dstream, err := fc.Conn.CreateStream(hdr)
	if err != nil {
		logger.Error("CONNECT: cannot create data stream: "+err.Error(), "host", r.Host)
		http.Error(w, "cannot create data stream: "+err.Error(), http.StatusBadGateway)
		return err
	}
	defer fc.Conn.RemoveStreams(dstream)

	hj, ok := w.(http.Hijacker)
	if !ok {
		logger.Error("CONNECT: response writer does not support hijacking", "host", r.Host)
		http.Error(w, "hijack not supported", http.StatusInternalServerError)
		return fmt.Errorf("hijack not supported")
	}

	clientConn, clientBuf, err := hj.Hijack()
	if err != nil {
		logger.Error("CONNECT: cannot hijack connection: "+err.Error(), "host", r.Host)
		return err
	}
	defer clientConn.Close()

	fmt.Fprint(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")

	done := make(chan struct{}, 2)
	go func() {
		io.Copy(dstream, clientBuf)
		dstream.Close()
		done <- struct{}{}
	}()
	go func() {
		io.Copy(clientConn, dstream)
		done <- struct{}{}
	}()

	<-done
	return nil
}
