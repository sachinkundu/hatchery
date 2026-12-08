// Package healthsvc provides HTTP readiness probe handlers.
package healthsvc

import (
	"context"
	"encoding/json"
	"net/http"
)

// Probe checks the health of a single dependency using the request context.
type Probe func(ctx context.Context) error

type statusPayload struct {
	Status string `json:"status"`
}

// ReadinessHandler returns an HTTP handler that reports HTTP 200 when all
// non-nil probes succeed, or HTTP 503 when any probe fails.
func ReadinessHandler(probes ...Probe) http.HandlerFunc {
	snapshot := make([]Probe, 0, len(probes))
	for _, probe := range probes {
		if probe != nil {
			snapshot = append(snapshot, probe)
		}
	}

	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		for _, probe := range snapshot {
			if err := probe(ctx); err != nil {
				writeStatus(w, http.StatusServiceUnavailable, "unavailable")
				return
			}
		}
		writeStatus(w, http.StatusOK, "ok")
	}
}

func writeStatus(w http.ResponseWriter, code int, status string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(statusPayload{Status: status})
}
