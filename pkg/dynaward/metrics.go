package dynaward

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	dto "github.com/prometheus/client_model/go"
)

var (
	requestsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "dynaward_requests_total",
		Help: "Total number of proxy requests.",
	})
	errorsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "dynaward_errors_total",
		Help: "Total number of proxy errors.",
	})
	activeRequests = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "dynaward_active_requests",
		Help: "Number of proxy requests currently in flight.",
	})
	connectionsCreatedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "dynaward_connections_created_total",
		Help: "Total SPDY connections created.",
	})
	connectionsReapedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "dynaward_connections_reaped_total",
		Help: "Total SPDY connections reaped.",
	})
	connectionsFailedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "dynaward_connections_failed_total",
		Help: "Total SPDY connection attempts that failed.",
	})
)

// registerConnectionsActiveGauge registers a GaugeFunc that reads len(cache)
// under RLock on each Prometheus scrape. It uses Unregister+MustRegister so
// tests can safely re-register with different pool instances.
func registerConnectionsActiveGauge(fwd *ForwardPool) {
	// Unregister any previous instance (safe if none exists).
	prometheus.Unregister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "dynaward_connections_active",
	}, nil))

	prometheus.MustRegister(prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Name: "dynaward_connections_active",
			Help: "Number of active SPDY connections.",
		},
		func() float64 {
			fwd.mut.RLock()
			n := len(fwd.cache)
			fwd.mut.RUnlock()
			return float64(n)
		},
	))
}

// counterValue reads the current value from a prometheus.Counter.
func counterValue(c prometheus.Counter) float64 {
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		return 0
	}
	return m.GetCounter().GetValue()
}

// gaugeValue reads the current value from a prometheus.Gauge.
func gaugeValue(g prometheus.Gauge) float64 {
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		return 0
	}
	return m.GetGauge().GetValue()
}
