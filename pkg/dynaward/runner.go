package dynaward

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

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

func (o *Options) wrapServe(ctx context.Context, logger *slog.Logger, f cmdutil.Factory) (*ProxyHandler, func(), error) {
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
		ConnectTimeout:     o.ConnectTimeout,
		IdleTimeout:        o.IdleTimeout,
		ConnectionTTL:      o.ConnectionTTL,
		MaxConnsPerService: o.ConnectionsPerService,
		AllowedNamespaces:  o.allowedNamespaces(),
		startTime:         time.Now(),
		listenAddr:        o.Listen,
		cache:             map[string]*connectionSet{},
		inflight:          map[string]*inflightEntry{},
		ctx:               ctx,
	}
	registerConnectionsActiveGauge(fwd)
	go fwd.StartReaper()

	ctrl := http.NewServeMux()
	registerControlRoutes(ctrl, fwd)

	handler := &ProxyHandler{
		Pool:           fwd,
		Logger:         logger,
		RequestTimeout: o.RequestTimeout,
		ControlMux:     ctrl,
		ControlAddr:    o.Listen,
		ControlEnabled: o.Control,
	}

	return handler, fwd.Close, nil
}
