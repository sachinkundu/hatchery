package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestValidateListenAndFlags(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		addr    string
		opts    cliOptions
		wantErr bool
	}{
		{
			name: "default ipv4 loopback",
			addr: "127.0.0.1:8110",
		},
		{
			name: "ipv6 loopback",
			addr: "[::1]:8110",
		},
		{
			name: "localhost loopback",
			addr: "localhost:8110",
		},
		{
			name:    "non-loopback rejected by default",
			addr:    "0.0.0.0:8110",
			wantErr: true,
		},
		{
			name:    "wildcard port rejected by default",
			addr:    ":8110",
			wantErr: true,
		},
		{
			name: "non-loopback allowed when flag passed",
			addr: "0.0.0.0:8110",
			opts: cliOptions{allowNonLoopback: true},
		},
		{
			name:    "dev-local strictly rejected on non-loopback even with allow-non-loopback",
			addr:    "0.0.0.0:8110",
			opts:    cliOptions{allowNonLoopback: true, devLocal: true},
			wantErr: true,
		},
		{
			name: "dev-local allowed on ipv4 loopback",
			addr: "127.0.0.1:8110",
			opts: cliOptions{devLocal: true},
		},
		{
			name: "dev-local allowed on ipv6 loopback",
			addr: "[::1]:8110",
			opts: cliOptions{devLocal: true, devLocalReadOnly: true},
		},
		{
			name:    "dev-local-readonly requires dev-local",
			addr:    "127.0.0.1:8110",
			opts:    cliOptions{devLocalReadOnly: true},
			wantErr: true,
		},
		{
			name:    "demo requires dev-local",
			addr:    "127.0.0.1:8110",
			opts:    cliOptions{demo: true},
			wantErr: true,
		},
		{
			name: "demo with dev-local on loopback allowed",
			addr: "127.0.0.1:8110",
			opts: cliOptions{devLocal: true, demo: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateListenAndFlags(tc.addr, tc.opts)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for addr=%q opts=%+v, got nil", tc.addr, tc.opts)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for addr=%q opts=%+v: %v", tc.addr, tc.opts, err)
			}
		})
	}
}

func TestLoadServerConfig_SystemdCredentialsAndProjectSplit(t *testing.T) {
	credDir := t.TempDir()
	writeFile := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(credDir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	writeFile("hatchet-token", "prod-secret-token\n")
	writeFile("hatchet-staging-token", "staging-secret-token\n")
	writeFile("projects.json", `{
		"projects": {
			"polestr": {"repo": "sachinkundu/polestr", "git_remote": "https://forge.example/polestr.git", "code_runner": "macos", "env": "prod"},
			"canary": {"repo": "sachinkundu/canary", "git_remote": "https://forge.example/canary.git", "env": "staging"}
		}
	}`)
	writeFile("projects-staging.json", `{
		"projects": {
			"hatchery-ios-test": {"repo": "sachinkundu/hatchery-ios-test", "git_remote": "https://forge.example/ios.git", "code_runner": "macos", "env": "staging"}
		}
	}`)

	t.Setenv("CREDENTIALS_DIRECTORY", credDir)
	t.Setenv("HATCHET_CLIENT_TOKEN", "")
	t.Setenv("HATCHET_STAGING_CLIENT_TOKEN", "")
	t.Setenv("HATCHERY_PROJECTS_FILE", "")
	t.Setenv("HATCHERY_STAGING_PROJECTS_FILE", "")
	t.Setenv("HATCHERY_UI_ALLOWED_USERS", "Alice@Example.com, Bob@Example.com ")
	t.Setenv("HATCHERY_UI_ADMINS", "Alice@Example.com")

	cfg, err := loadServerConfig(cliOptions{})
	if err != nil {
		t.Fatalf("loadServerConfig: %v", err)
	}
	if cfg.listenAddr != defaultListenAddr {
		t.Errorf("listenAddr = %q, want %q", cfg.listenAddr, defaultListenAddr)
	}
	if cfg.prodHatchetToken != "prod-secret-token" || !cfg.hasStaging || cfg.stagingHatchetToken != "staging-secret-token" {
		t.Errorf("unexpected token config: hasStaging=%v", cfg.hasStaging)
	}
	if len(cfg.prodProjects) != 1 || cfg.prodProjects["polestr"].Repo != "sachinkundu/polestr" {
		t.Errorf("prodProjects = %+v", cfg.prodProjects)
	}
	if len(cfg.stagingProjects) != 2 {
		t.Errorf("stagingProjects len = %d, want 2 (%+v)", len(cfg.stagingProjects), cfg.stagingProjects)
	}
	if len(cfg.allowedUsers) != 2 || len(cfg.adminUsers) != 1 {
		t.Errorf("users = allowed:%v admins:%v", cfg.allowedUsers, cfg.adminUsers)
	}
}

func TestHTTPServerTimeouts(t *testing.T) {
	t.Parallel()

	srv := newHTTPServer("127.0.0.1:8110", http.NewServeMux())
	if srv.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout = %v, want 0 so long-lived SSE streams are never killed", srv.WriteTimeout)
	}
	if srv.ReadHeaderTimeout != 10*time.Second {
		t.Errorf("ReadHeaderTimeout = %v, want 10s", srv.ReadHeaderTimeout)
	}
	if srv.ReadTimeout != 15*time.Second {
		t.Errorf("ReadTimeout = %v, want 15s", srv.ReadTimeout)
	}
	if srv.IdleTimeout != 120*time.Second {
		t.Errorf("IdleTimeout = %v, want 120s", srv.IdleTimeout)
	}
}

func TestAuthMiddleware_FailClosedAndDevLocal(t *testing.T) {
	t.Parallel()

	modelsPath := filepath.Join(t.TempDir(), "models.json")
	baseSrv := newCockpitServer(cockpitServerOptions{
		Store:      newTestCockpitStore(t, true),
		Auth:       newAuthenticator([]string{"alice@example.com", "bob@example.com"}, []string{"alice@example.com"}, false, false),
		ModelsFile: modelsPath,
	})
	h := baseSrv.handler()

	// /healthz is always unauthenticated.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d, want 200", rec.Code)
	}
	var health map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil || health["status"] != "ok" {
		t.Fatalf("GET /healthz body = %q", rec.Body.String())
	}

	// Missing header -> 401 across UI, JSON, and SSE routes.
	for _, path := range []string{"/", "/styles.css", "/api/v1/floor", "/api/v1/models", "/api/v1/stream/floor"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, http.NoBody))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated GET %s = %d, want 401", path, rec.Code)
		}
	}

	// Unlisted user -> 401.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/models", http.NoBody)
	req.Header.Set(headerTailscaleUserLogin, "intruder@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unlisted user GET /api/v1/models = %d, want 401", rec.Code)
	}

	// Allowed non-admin user (case-insensitive) -> 200 on GET, 403 on PUT /api/v1/admin/models.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/models", http.NoBody)
	req.Header.Set(headerTailscaleUserLogin, "BOB@EXAMPLE.COM")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("allowed user GET /api/v1/models = %d, want 200", rec.Code)
	}
	var modelsResp modelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &modelsResp); err != nil {
		t.Fatalf("decode models response: %v", err)
	}
	if modelsResp.IsAdmin {
		t.Errorf("expected IsAdmin=false for Bob, got true")
	}

	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=prod", http.NoBody)
	putReq.Header.Set(headerTailscaleUserLogin, "BOB@EXAMPLE.COM")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, putReq)
	if rec.Code != http.StatusForbidden {
		t.Errorf("non-admin PUT /api/v1/admin/models = %d, want 403", rec.Code)
	}

	// --dev-local defaults missing header to admin dev-admin@localhost, while honoring explicit header.
	devSrv := newCockpitServer(cockpitServerOptions{
		Store:      newTestCockpitStore(t, true),
		Auth:       newAuthenticator(nil, []string{"alice@example.com"}, true, false),
		ModelsFile: modelsPath,
	})
	rec = httptest.NewRecorder()
	devSrv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/models", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("dev-local GET /api/v1/models = %d, want 200", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &modelsResp); err != nil {
		t.Fatalf("decode dev-local models response: %v", err)
	}
	if !modelsResp.IsAdmin || modelsResp.UserLogin != defaultDevLocalUser {
		t.Errorf("dev-local identity = (%q, admin=%v), want (%q, true)", modelsResp.UserLogin, modelsResp.IsAdmin, defaultDevLocalUser)
	}

	// Explicit non-admin header STILL honored under --dev-local.
	explicitReq := httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=prod", http.NoBody)
	explicitReq.Header.Set(headerTailscaleUserLogin, "teammate@example.com")
	rec = httptest.NewRecorder()
	devSrv.handler().ServeHTTP(rec, explicitReq)
	if rec.Code != http.StatusForbidden {
		t.Errorf("explicit non-admin header in dev-local = %d, want 403", rec.Code)
	}

	// --dev-local-readonly defaults missing header to non-admin.
	roSrv := newCockpitServer(cockpitServerOptions{
		Store:      newTestCockpitStore(t, true),
		Auth:       newAuthenticator(nil, nil, true, true),
		ModelsFile: modelsPath,
	})
	rec = httptest.NewRecorder()
	roSrv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=prod", http.NoBody))
	if rec.Code != http.StatusForbidden {
		t.Errorf("dev-local-readonly PUT /api/v1/admin/models = %d, want 403", rec.Code)
	}
}
