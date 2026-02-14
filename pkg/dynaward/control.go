package dynaward

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/prometheus/client_golang/prometheus/promhttp"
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
	ctrl.Handle("GET /metrics", promhttp.Handler())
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

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
