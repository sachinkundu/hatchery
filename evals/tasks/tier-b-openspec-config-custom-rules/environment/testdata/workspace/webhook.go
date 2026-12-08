package webhook

import "net/http"

// Handler handles incoming webhook events.
func Handler(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusAccepted)
}
