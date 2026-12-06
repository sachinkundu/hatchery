package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"hatchery/internal/microvm"
)

func TestHatchetPreview(t *testing.T) {
	const text = "build finished\n"
	if got := hatchetPreview(text); got != text {
		t.Fatalf("text preview = %q, want %q", got, text)
	}
	payload, err := json.Marshal(hatchetPreview("prefix\x00suffix"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), `\u0000`) {
		t.Fatalf("binary preview is invalid for Hatchet JSONB: %s", payload)
	}
}

func TestIsRetryableStatus(t *testing.T) {
	for _, code := range []int{0, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		if !isRetryableStatus(code) {
			t.Errorf("isRetryableStatus(%d) = false, want true", code)
		}
	}
	for _, code := range []int{http.StatusOK, http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError} {
		if isRetryableStatus(code) {
			t.Errorf("isRetryableStatus(%d) = true, want false", code)
		}
	}
}

func TestSandboxRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(microvm.Result{ID: "job-1", State: "completed"})
		case "/busy":
			http.Error(w, "sandbox runner is busy", http.StatusConflict)
		case "/bad-json":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("not-json"))
		}
	}))
	defer srv.Close()

	res, code, err := sandboxRequest(context.Background(), srv.Client(), http.MethodGet, srv.URL+"/ok", nil)
	if err != nil {
		t.Fatalf("ok request error: %v", err)
	}
	if code != http.StatusOK || res.ID != "job-1" || res.State != "completed" {
		t.Fatalf("unexpected result: code=%d res=%+v", code, res)
	}

	_, code, err = sandboxRequest(context.Background(), srv.Client(), http.MethodPut, srv.URL+"/busy", []byte(`{}`))
	if err == nil || code != http.StatusConflict || !strings.Contains(err.Error(), "runner is busy") {
		t.Fatalf("busy request: code=%d err=%v", code, err)
	}

	_, code, err = sandboxRequest(context.Background(), srv.Client(), http.MethodGet, srv.URL+"/bad-json", nil)
	if err == nil || code != 0 {
		t.Fatalf("bad-json request: code=%d err=%v", code, err)
	}
}
