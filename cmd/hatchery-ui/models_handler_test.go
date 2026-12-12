package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hatchery/internal/models"
)

func TestModelsAPI_InitialVersionZeroModalityGuardrailAndOptimisticLocking(t *testing.T) {
	t.Parallel()

	modelsPath := filepath.Join(t.TempDir(), "models.json")
	srv := newCockpitServer(cockpitServerOptions{
		Store:      newTestCockpitStore(t, true),
		Auth:       newAuthenticator(nil, []string{"admin@example.com"}, false, false),
		ModelsFile: modelsPath,
	})
	h := srv.handler()

	// 1. Initial GET when models.json does not exist returns version=0, file_exists=false, and all-melious profile.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/models?env=prod", http.NoBody)
	req.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/models = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	var initial modelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &initial); err != nil {
		t.Fatalf("decode GET /api/v1/models: %v", err)
	}
	if initial.Version != 0 || initial.FileExists {
		t.Fatalf("initial version=%d file_exists=%v, want 0 / false", initial.Version, initial.FileExists)
	}
	if !initial.IsAdmin || initial.UserLogin != "admin@example.com" {
		t.Errorf("identity = (%q, %v)", initial.UserLogin, initial.IsAdmin)
	}
	if _, ok := initial.Profiles[profileAllMelious]; !ok {
		t.Fatalf("expected synthesized %q profile in %v", profileAllMelious, initial.Profiles)
	}
	if initial.Profiles[profileAllMelious][models.RoleDemoVerifier] != "melious/glm-5.3-flash" {
		t.Errorf("all-melious demo_verifier = %q, want melious/glm-5.3-flash", initial.Profiles[profileAllMelious][models.RoleDemoVerifier])
	}
	if initial.Profiles[profileAllMelious][models.RoleFeedbackTriager] != "melious/glm-5.3-flash" {
		t.Errorf("all-melious feedback_triager = %q, want melious/glm-5.3-flash", initial.Profiles[profileAllMelious][models.RoleFeedbackTriager])
	}
	if !initial.Catalog["melious/glm-5.3-flash"].SupportsVision || initial.Catalog["melious/glm-5.3"].SupportsVision {
		t.Errorf("catalog vision flags mismatch: flash=%v glm=%v",
			initial.Catalog["melious/glm-5.3-flash"].SupportsVision,
			initial.Catalog["melious/glm-5.3"].SupportsVision,
		)
	}

	// 2. Reject text-only model on demo_verifier with 400 Bad Request before writing to disk.
	badBody := `{"expected_version":0,"active_profile":"melious-reviews","role_overrides":{"demo_verifier":"melious/glm-5.3"},"project_overrides":{}}`
	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=prod", strings.NewReader(badBody))
	putReq.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, putReq)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT text-only demo_verifier = %d (%s), want 400", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "image") {
		t.Errorf("expected modality error message, got %s", rec.Body.String())
	}
	if _, statErr := os.Stat(modelsPath); !os.IsNotExist(statErr) {
		t.Fatalf("models.json should not be created after failed validation")
	}

	// 2b. Reject text-only model on feedback_triager (both global role_overrides and project_overrides) with 400 Bad Request before writing to disk.
	for _, badFeedbackBody := range []string{
		`{"expected_version":0,"active_profile":"melious-reviews","role_overrides":{"feedback_triager":"melious/glm-5.3"},"project_overrides":{}}`,
		`{"expected_version":0,"active_profile":"melious-reviews","role_overrides":{},"project_overrides":{"sachinkundu/polestr":{"feedback_triager":"melious/glm-5.3"}}}`,
	} {
		putReq = httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=prod", strings.NewReader(badFeedbackBody))
		putReq.Header.Set(headerTailscaleUserLogin, "admin@example.com")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, putReq)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("PUT text-only feedback_triager = %d (%s), want 400", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "feedback_triager") || !strings.Contains(rec.Body.String(), "image") {
			t.Errorf("expected feedback_triager image modality error, got %s", rec.Body.String())
		}
	}
	if _, statErr := os.Stat(modelsPath); !os.IsNotExist(statErr) {
		t.Fatalf("models.json should not be created after failed feedback_triager validation")
	}

	// 3. Initial creation with expected_version=0 and all-melious succeeds -> version=1.
	createBody := `{"expected_version":0,"active_profile":"all-melious","role_overrides":{},"project_overrides":{"sachinkundu/polestr":{"demo_verifier":"melious/glm-5.3-flash","feedback_triager":"melious/glm-5.3-flash"}}}`
	putReq = httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=prod", strings.NewReader(createBody))
	putReq.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, putReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT create models.json = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var created modelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode PUT response: %v", err)
	}
	if created.Version != 1 || !created.FileExists || created.ActiveProfile != profileAllMelious {
		t.Fatalf("created = version:%d exists:%v profile:%q", created.Version, created.FileExists, created.ActiveProfile)
	}

	var demoVerifierRole, feedbackTriagerRole modelRoleView
	for _, r := range created.Roles {
		switch r.Role {
		case models.RoleDemoVerifier:
			demoVerifierRole = r
		case models.RoleFeedbackTriager:
			feedbackTriagerRole = r
		}
	}
	if demoVerifierRole.EffectiveModel != "melious/glm-5.3-flash" || !demoVerifierRole.RequiresVision || demoVerifierRole.Runner != models.RunnerOpenCode {
		t.Errorf("demo_verifier role view = %+v", demoVerifierRole)
	}
	if feedbackTriagerRole.Label != "Feedback Triager" || feedbackTriagerRole.EffectiveModel != "melious/glm-5.3-flash" || !feedbackTriagerRole.RequiresVision || feedbackTriagerRole.Runner != models.RunnerOpenCode {
		t.Errorf("feedback_triager role view = %+v", feedbackTriagerRole)
	}

	// 4. Stale expected_version=0 returns 409 Conflict.
	staleBody := `{"expected_version":0,"active_profile":"all-ultra","role_overrides":{},"project_overrides":{}}`
	putReq = httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=prod", strings.NewReader(staleBody))
	putReq.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, putReq)
	if rec.Code != http.StatusConflict {
		t.Fatalf("PUT stale version = %d (%s), want 409", rec.Code, rec.Body.String())
	}

	// 5. Staging env update with expected_version=1 increments version to 2 without overwriting prod.
	stgBody := `{"expected_version":1,"active_profile":"all-ultra","role_overrides":{},"project_overrides":{}}`
	putReq = httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=staging", strings.NewReader(stgBody))
	putReq.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, putReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT staging = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var stgUpdated modelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &stgUpdated); err != nil {
		t.Fatalf("decode staging PUT: %v", err)
	}
	if stgUpdated.Version != 2 || stgUpdated.Env != "staging" || stgUpdated.ActiveProfile != models.ProfileAllUltra {
		t.Fatalf("staging updated = %+v", stgUpdated)
	}

	// Prod profile remains all-melious on disk.
	loaded, exists, err := models.Load(modelsPath)
	if err != nil || !exists {
		t.Fatalf("models.Load after save: exists=%v err=%v", exists, err)
	}
	if loaded.Version != 2 || loaded.Envs["prod"].ActiveProfile != profileAllMelious || loaded.Envs["staging"].ActiveProfile != models.ProfileAllUltra {
		t.Errorf("persisted envs = %+v", loaded.Envs)
	}
}

func TestModelsAPI_AllMeliousSynthesizedForExistingFileWithoutIt(t *testing.T) {
	t.Parallel()

	modelsPath := filepath.Join(t.TempDir(), "models.json")
	baseCfg := models.DefaultConfig()
	delete(baseCfg.Profiles, profileAllMelious)
	if _, err := models.SaveAtomic(modelsPath, baseCfg, 0); err != nil {
		t.Fatalf("seed legacy models.json: %v", err)
	}

	srv := newCockpitServer(cockpitServerOptions{
		Store:      newTestCockpitStore(t, true),
		Auth:       newAuthenticator(nil, []string{"admin@example.com"}, false, false),
		ModelsFile: modelsPath,
	})

	payload, _ := json.Marshal(updateModelsRequest{
		ExpectedVersion: 1,
		ActiveProfile:   profileAllMelious,
	})
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=prod", bytes.NewReader(payload))
	req.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec := httptest.NewRecorder()
	srv.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT all-melious against legacy models.json = %d (%s), want 200", rec.Code, rec.Body.String())
	}
}
