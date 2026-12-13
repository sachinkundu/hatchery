package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"hatchery/internal/cockpit"
)

func startFakeUICDSocket(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hry-uicd-*")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sock := filepath.Join(dir, "cd.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return sock
}

func TestPromotionBannerAndAdminEndpoints_RBACAndUnixCDBridge(t *testing.T) {
	t.Parallel()

	var (
		mu           sync.Mutex
		promoteState = "idle"
		reason       = ""
		heldCount    = 0
	)
	cdSock := startFakeUICDSocket(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":              "ok",
				"staging_version":     "b6c6382b8ba7f40ee81f1275ab33450ce6958b56 2026-12-12T21:56:06Z",
				"prod_version":        "4dc979a8bd90a4fed79453c99a83fbd9422625d4 2026-12-12T13:01:51Z",
				"staging_ahead":       true,
				"promote_state":       promoteState,
				"promote_reason":      reason,
				"held_triggers_count": heldCount,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/promote-prod":
			promoteState = "draining"
			reason = "Waiting for SAC-350 (apply-change)"
			heldCount = 1
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "state": "draining"})
		case r.Method == http.MethodPost && r.URL.Path == "/cancel-promote":
			promoteState = "idle"
			reason = ""
			heldCount = 0
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "state": "idle"})
		default:
			http.NotFound(w, r)
		}
	})

	store := cockpit.NewStore(cockpit.StoreConfig{
		ProdClient: &fakeTenantClient{},
	})
	auth := newAuthenticator(nil, []string{"admin@example.com"}, false, false)
	srv := newCockpitServer(cockpitServerOptions{
		Store: store,
		CD:    newUnixCDPromotionClient(cdSock),
		Auth:  auth,
	})
	h := srv.handler()

	// 1. Teammate (non-admin) sees read-only promotion indicator (can_manage=false) and gets 403 on POST /api/v1/admin/promote.
	reqViewer := httptest.NewRequest(http.MethodGet, "/api/v1/floor?env=prod", http.NoBody)
	reqViewer.Header.Set(headerTailscaleUserLogin, "teammate@example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, reqViewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer GET /api/v1/floor = %d", rec.Code)
	}
	var floor cockpit.FloorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &floor); err != nil {
		t.Fatalf("decode floor: %v", err)
	}
	if floor.Promotion == nil || !floor.Promotion.StagingAhead || floor.Promotion.CanManage ||
		floor.Promotion.StagingShortSHA != "b6c6382" || floor.Promotion.ProdShortSHA != "4dc979a" {
		t.Fatalf("viewer floor.Promotion = %+v", floor.Promotion)
	}

	reqViewerPost := httptest.NewRequest(http.MethodPost, "/api/v1/admin/promote", http.NoBody)
	reqViewerPost.Header.Set(headerTailscaleUserLogin, "teammate@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqViewerPost)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer POST /api/v1/admin/promote = %d, want 403", rec.Code)
	}

	// 2. Admin sees can_manage=true, arms drain via POST /api/v1/admin/promote, and cancels via DELETE /api/v1/admin/promote.
	reqAdminArm := httptest.NewRequest(http.MethodPost, "/api/v1/admin/promote", http.NoBody)
	reqAdminArm.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqAdminArm)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin POST /api/v1/admin/promote = %d (%s)", rec.Code, rec.Body.String())
	}
	var promo cockpit.PromotionStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &promo); err != nil {
		t.Fatalf("decode promo: %v", err)
	}
	if promo.State != "draining" || !promo.CanManage || promo.HeldTriggersCount != 1 || promo.Reason != "Waiting for SAC-350 (apply-change)" {
		t.Fatalf("armed promo = %+v", promo)
	}

	reqAdminCancel := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/promote", http.NoBody)
	reqAdminCancel.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqAdminCancel)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin DELETE /api/v1/admin/promote = %d (%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &promo); err != nil {
		t.Fatalf("decode cancel promo: %v", err)
	}
	if promo.State != "idle" || promo.HeldTriggersCount != 0 {
		t.Fatalf("cancelled promo = %+v", promo)
	}

	// 3. Missing unix socket fails open cleanly on GET /api/v1/floor (Promotion == nil).
	srvMissing := newCockpitServer(cockpitServerOptions{
		Store: store,
		CD:    newUnixCDPromotionClient(filepath.Join(t.TempDir(), "nonexistent.sock")),
		Auth:  auth,
	})
	reqMissing := httptest.NewRequest(http.MethodGet, "/api/v1/floor?env=prod", http.NoBody)
	reqMissing.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec = httptest.NewRecorder()
	srvMissing.handler().ServeHTTP(rec, reqMissing)
	if rec.Code != http.StatusOK {
		t.Fatalf("missing sock GET /api/v1/floor = %d", rec.Code)
	}

	// 4. Nil CD client returns 503 on POST/DELETE /api/v1/admin/promote, and CD 409 error propagates cleanly.
	srvNoCD := newCockpitServer(cockpitServerOptions{Store: store, Auth: auth})
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		req := httptest.NewRequest(method, "/api/v1/admin/promote", http.NoBody)
		req.Header.Set(headerTailscaleUserLogin, "admin@example.com")
		r := httptest.NewRecorder()
		srvNoCD.handler().ServeHTTP(r, req)
		if r.Code != http.StatusServiceUnavailable {
			t.Fatalf("nil CD %s /api/v1/admin/promote = %d, want 503", method, r.Code)
		}
	}

	errSock := startFakeUICDSocket(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"swap already running"}`))
	})
	srvErrCD := newCockpitServer(cockpitServerOptions{
		Store: store,
		CD:    newUnixCDPromotionClient(errSock),
		Auth:  auth,
	})
	reqCancelConflict := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/promote", http.NoBody)
	reqCancelConflict.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec = httptest.NewRecorder()
	srvErrCD.handler().ServeHTTP(rec, reqCancelConflict)
	if rec.Code != http.StatusConflict {
		t.Fatalf("CD 409 DELETE /api/v1/admin/promote = %d, want 409", rec.Code)
	}
	if got := shortVersionSHA("v1"); got != "v1" {
		t.Fatalf("shortVersionSHA = %q", got)
	}

	// 5. Static HTML/JS assets set Cache-Control: no-cache so UI deployments are never stuck in browser cache.
	reqAsset := httptest.NewRequest(http.MethodGet, "/app.js", http.NoBody)
	reqAsset.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	recAsset := httptest.NewRecorder()
	h.ServeHTTP(recAsset, reqAsset)
	if recAsset.Code != http.StatusOK || recAsset.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("GET /app.js status=%d Cache-Control=%q, want 200 / no-cache", recAsset.Code, recAsset.Header().Get("Cache-Control"))
	}
}
