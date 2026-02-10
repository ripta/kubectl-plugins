package dynaward

import (
	"sync/atomic"
	"time"
)

// PoolStatus is the full status snapshot of the ForwardPool, including
// connection details and request metrics.
type PoolStatus struct {
	ListenAddr        string             `json:"listen_addr"`
	Uptime            string             `json:"uptime"`
	UptimeSeconds     float64            `json:"uptime_seconds"`
	ActiveConnections int                `json:"active_connections"`
	Connections       []ConnectionStatus `json:"connections"`
	Metrics           RequestMetrics     `json:"metrics"`
}

// ConnectionStatus describes a single cached SPDY connection.
type ConnectionStatus struct {
	HostPort    string  `json:"hostport"`
	Namespace   string  `json:"namespace"`
	Service     string  `json:"service"`
	ServicePort string  `json:"service_port"`
	Pod         string  `json:"pod"`
	PodPort     int     `json:"pod_port"`
	Age         string  `json:"age"`
	AgeSeconds  float64 `json:"age_seconds"`
	Idle        string  `json:"idle"`
	IdleSeconds float64 `json:"idle_seconds"`
	Healthy     bool    `json:"healthy"`
}

// RequestMetrics holds point-in-time counters for requests and connections.
type RequestMetrics struct {
	TotalRequests      int64 `json:"total_requests"`
	TotalErrors        int64 `json:"total_errors"`
	ActiveRequests     int64 `json:"active_requests"`
	ConnectionsActive  int64 `json:"connections_active"`
	ConnectionsCreated int64 `json:"connections_created"`
	ConnectionsReaped  int64 `json:"connections_reaped"`
	ConnectionsFailed  int64 `json:"connections_failed"`
}

// PoolCounters holds atomic counters incremented throughout the pool and
// handler lifecycle. Use ForwardPool.Metrics() to read a consistent snapshot.
type PoolCounters struct {
	TotalRequests      atomic.Int64
	TotalErrors        atomic.Int64
	ActiveRequests     atomic.Int64
	ConnectionsCreated atomic.Int64
	ConnectionsReaped  atomic.Int64
	ConnectionsFailed  atomic.Int64
}

// Status returns a full snapshot of the pool state.
func (fwd *ForwardPool) Status() PoolStatus {
	now := time.Now()
	fwd.mut.RLock()
	defer fwd.mut.RUnlock()

	conns := make([]ConnectionStatus, 0, len(fwd.cache))
	for hostport, fc := range fwd.cache {
		age := now.Sub(fc.StartTime)
		idle := now.Sub(fc.LastUsedAt())
		conns = append(conns, ConnectionStatus{
			HostPort:    hostport,
			Namespace:   fc.Namespace,
			Service:     fc.ServiceName,
			ServicePort: fc.ServicePort,
			Pod:         fc.PodName,
			PodPort:     fc.PodPort,
			Age:         age.Round(time.Second).String(),
			AgeSeconds:  age.Seconds(),
			Idle:        idle.Round(time.Second).String(),
			IdleSeconds: idle.Seconds(),
			Healthy:     fc.IsHealthy(),
		})
	}

	uptime := now.Sub(fwd.startTime)
	return PoolStatus{
		ListenAddr:        fwd.listenAddr,
		Uptime:            uptime.Round(time.Second).String(),
		UptimeSeconds:     uptime.Seconds(),
		ActiveConnections: len(fwd.cache),
		Connections:       conns,
		Metrics:           fwd.Metrics(),
	}
}

// Metrics returns a snapshot of the request and connection counters.
func (fwd *ForwardPool) Metrics() RequestMetrics {
	fwd.mut.RLock()
	active := int64(len(fwd.cache))
	fwd.mut.RUnlock()

	return RequestMetrics{
		TotalRequests:      fwd.Counters.TotalRequests.Load(),
		TotalErrors:        fwd.Counters.TotalErrors.Load(),
		ActiveRequests:     fwd.Counters.ActiveRequests.Load(),
		ConnectionsActive:  active,
		ConnectionsCreated: fwd.Counters.ConnectionsCreated.Load(),
		ConnectionsReaped:  fwd.Counters.ConnectionsReaped.Load(),
		ConnectionsFailed:  fwd.Counters.ConnectionsFailed.Load(),
	}
}

// EvictConnection removes a cached connection by hostport key, closing the
// underlying SPDY connection. Returns true if found and evicted.
func (fwd *ForwardPool) EvictConnection(hostport string) bool {
	fwd.mut.Lock()
	defer fwd.mut.Unlock()

	fc, ok := fwd.cache[hostport]
	if !ok {
		return false
	}
	fc.Conn.Close()
	delete(fwd.cache, hostport)
	return true
}
