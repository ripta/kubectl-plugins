package dynaward

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
)

//go:embed control.html
var controlHTMLContent string

// registerControlRoutes adds the JSON API, Prometheus metrics, and HTML
// control page routes to the given ServeMux.
func registerControlRoutes(ctrl *http.ServeMux, fwd *ForwardPool) {
	ctrl.HandleFunc("GET /{$}", handleControlIndex())
	ctrl.HandleFunc("GET /favicon.ico", http.NotFound)
	ctrl.HandleFunc("GET /api/v1/status", handleStatus(fwd))
	ctrl.HandleFunc("GET /api/v1/connections", handleConnections(fwd))
	ctrl.HandleFunc("GET /api/v1/metrics", handleMetrics(fwd))
	ctrl.HandleFunc("DELETE /api/v1/connections/{hostport...}", handleDeleteConnection(fwd))
	ctrl.HandleFunc("GET /metrics", handlePrometheus(fwd))
}

func handleControlIndex() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, controlHTMLContent)
	}
}

func handleStatus(fwd *ForwardPool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, fwd.Status())
	}
}

func handleConnections(fwd *ForwardPool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		status := fwd.Status()
		writeJSON(w, status.Connections)
	}
}

func handleMetrics(fwd *ForwardPool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, fwd.Metrics())
	}
}

func handleDeleteConnection(fwd *ForwardPool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hostport := r.PathValue("hostport")
		if hostport == "" {
			http.Error(w, "hostport required", http.StatusBadRequest)
			return
		}
		if fwd.EvictConnection(hostport) {
			w.WriteHeader(http.StatusNoContent)
		} else {
			http.Error(w, "connection not found", http.StatusNotFound)
		}
	}
}

func handlePrometheus(fwd *ForwardPool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		m := fwd.Metrics()
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")

		fmt.Fprintf(w, "# HELP dynaward_requests_total Total number of proxy requests.\n")
		fmt.Fprintf(w, "# TYPE dynaward_requests_total counter\n")
		fmt.Fprintf(w, "dynaward_requests_total %d\n\n", m.TotalRequests)

		fmt.Fprintf(w, "# HELP dynaward_errors_total Total number of proxy errors.\n")
		fmt.Fprintf(w, "# TYPE dynaward_errors_total counter\n")
		fmt.Fprintf(w, "dynaward_errors_total %d\n\n", m.TotalErrors)

		fmt.Fprintf(w, "# HELP dynaward_active_requests Number of proxy requests currently in flight.\n")
		fmt.Fprintf(w, "# TYPE dynaward_active_requests gauge\n")
		fmt.Fprintf(w, "dynaward_active_requests %d\n\n", m.ActiveRequests)

		fmt.Fprintf(w, "# HELP dynaward_connections_active Number of active SPDY connections.\n")
		fmt.Fprintf(w, "# TYPE dynaward_connections_active gauge\n")
		fmt.Fprintf(w, "dynaward_connections_active %d\n\n", m.ConnectionsActive)

		fmt.Fprintf(w, "# HELP dynaward_connections_created_total Total SPDY connections created.\n")
		fmt.Fprintf(w, "# TYPE dynaward_connections_created_total counter\n")
		fmt.Fprintf(w, "dynaward_connections_created_total %d\n\n", m.ConnectionsCreated)

		fmt.Fprintf(w, "# HELP dynaward_connections_reaped_total Total SPDY connections reaped.\n")
		fmt.Fprintf(w, "# TYPE dynaward_connections_reaped_total counter\n")
		fmt.Fprintf(w, "dynaward_connections_reaped_total %d\n\n", m.ConnectionsReaped)

		fmt.Fprintf(w, "# HELP dynaward_connections_failed_total Total SPDY connection attempts that failed.\n")
		fmt.Fprintf(w, "# TYPE dynaward_connections_failed_total counter\n")
		fmt.Fprintf(w, "dynaward_connections_failed_total %d\n", m.ConnectionsFailed)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
