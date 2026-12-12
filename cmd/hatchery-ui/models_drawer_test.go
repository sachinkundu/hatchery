package main

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"hatchery/cmd/hatchery-ui/web"
	"hatchery/internal/models"
)

func TestModelsDrawerAssets_EmbeddedSyntaxAndDesignContracts(t *testing.T) {
	t.Parallel()

	assets := web.Assets()
	cssBytes, err := fs.ReadFile(assets, "models-drawer.css")
	if err != nil {
		t.Fatalf("read embedded models-drawer.css: %v", err)
	}
	jsBytes, err := fs.ReadFile(assets, "models-drawer.js")
	if err != nil {
		t.Fatalf("read embedded models-drawer.js: %v", err)
	}

	css := string(cssBytes)
	js := string(jsBytes)

	forbidden := []string{"https://", "http://", "cdn.", "tailwindcss", "iconify", "fonts.googleapis", "fontshare"}
	for _, needle := range forbidden {
		if strings.Contains(strings.ToLower(css), needle) {
			t.Errorf("models-drawer.css contains forbidden external reference %q", needle)
		}
		if strings.Contains(strings.ToLower(js), needle) {
			t.Errorf("models-drawer.js contains forbidden external reference %q", needle)
		}
	}

	if strings.Contains(strings.ToLower(css), "box-shadow") {
		t.Error("models-drawer.css must preserve flat 2D Blueprint design with zero box-shadow")
	}

	requiredCSS := []string{
		".models-trigger-btn",
		".models-drawer-backdrop",
		"html.dark .models-drawer-backdrop",
		".models-drawer-panel",
		"var(--paper)",
		"var(--surface)",
		"var(--hairline)",
		"var(--forest-fill)",
		"var(--forest-text)",
		"var(--coral-bg)",
		"var(--coral-ink)",
		"border-radius: 0;",
		"@media (prefers-reduced-motion: reduce)",
	}
	for _, snippet := range requiredCSS {
		if !strings.Contains(css, snippet) {
			t.Errorf("models-drawer.css missing required token/selector %q", snippet)
		}
	}

	requiredJS := []string{
		"registerModelsModule",
		"/api/v1/models",
		"/api/v1/admin/models",
		"admin-models-slot",
		"models-drawer-root",
		"models-drawer-trigger",
		"SETTINGS",
		`data-settings-tab="models"`,
		"← BACK TO FLOOR · ESC",
		"READ-ONLY",
		"VISION REQUIRED",
		"text-only — blocked",
		"Reload latest v",
		"corner-tl",
		"corner-tr",
		"corner-bl",
		"corner-br",
	}
	for _, snippet := range requiredJS {
		if !strings.Contains(js, snippet) {
			t.Errorf("models-drawer.js missing required contract snippet %q", snippet)
		}
	}

	buttonRe := regexp.MustCompile(`<button\b[^>]*>`)
	for _, tag := range buttonRe.FindAllString(js, -1) {
		if !strings.Contains(tag, `type="button"`) {
			t.Errorf("button tag in models-drawer.js missing type=\"button\": %s", tag)
		}
	}

	if nodeBin, lookErr := exec.LookPath("node"); lookErr == nil {
		out, runErr := exec.Command(nodeBin, "--check", filepath.Join("web", "assets", "models-drawer.js")).CombinedOutput()
		if runErr != nil {
			t.Fatalf("node --check models-drawer.js failed: %v\n%s", runErr, string(out))
		}
	}
}

func TestModelsDrawerAPI_AdminBoundaryGuardrailAndMultiEnvConflict(t *testing.T) {
	t.Parallel()

	modelsPath := filepath.Join(t.TempDir(), "models.json")
	srv := newCockpitServer(cockpitServerOptions{
		Store:      newTestCockpitStore(t, true),
		Auth:       newAuthenticator(nil, []string{"admin@example.com"}, false, false),
		ModelsFile: modelsPath,
	})
	h := srv.handler()

	// Embedded drawer assets are served cleanly to authenticated users.
	for _, assetPath := range []string{"/models-drawer.css", "/models-drawer.js"} {
		req := httptest.NewRequest(http.MethodGet, assetPath, http.NoBody)
		req.Header.Set(headerTailscaleUserLogin, "teammate@example.com")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("GET %s = %d (len=%d), want 200 non-empty", assetPath, rec.Code, rec.Body.Len())
		}
	}

	// Non-admin receives is_admin=false and 403 Forbidden on PUT.
	nonAdminGet := httptest.NewRequest(http.MethodGet, "/api/v1/models?env=prod", http.NoBody)
	nonAdminGet.Header.Set(headerTailscaleUserLogin, "teammate@example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, nonAdminGet)
	if rec.Code != http.StatusOK {
		t.Fatalf("non-admin GET /api/v1/models = %d, want 200", rec.Code)
	}
	var nonAdminResp modelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &nonAdminResp); err != nil {
		t.Fatalf("decode non-admin models response: %v", err)
	}
	if nonAdminResp.IsAdmin {
		t.Fatalf("expected is_admin=false for teammate, got true")
	}

	nonAdminPut := httptest.NewRequest(
		http.MethodPut,
		"/api/v1/admin/models?env=prod",
		strings.NewReader(`{"expected_version":0,"active_profile":"melious-reviews","role_overrides":{},"project_overrides":{}}`),
	)
	nonAdminPut.Header.Set(headerTailscaleUserLogin, "teammate@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, nonAdminPut)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin PUT /api/v1/admin/models = %d (%s), want 403", rec.Code, rec.Body.String())
	}

	// Admin sees all 3 preset profiles and accurate vision capability flags.
	adminGet := httptest.NewRequest(http.MethodGet, "/api/v1/models?env=prod", http.NoBody)
	adminGet.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, adminGet)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin GET /api/v1/models = %d, want 200", rec.Code)
	}
	var adminResp modelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &adminResp); err != nil {
		t.Fatalf("decode admin models response: %v", err)
	}
	if !adminResp.IsAdmin {
		t.Fatalf("expected is_admin=true for admin")
	}
	for _, prof := range []string{models.ProfileMeliousReviews, models.ProfileAllUltra, profileAllMelious} {
		if _, ok := adminResp.Profiles[prof]; !ok {
			t.Errorf("expected profile %q in admin response", prof)
		}
	}
	if adminResp.Catalog["melious/glm-5.3"].SupportsVision {
		t.Error("expected melious/glm-5.3 supports_vision=false")
	}
	if !adminResp.Catalog["melious/glm-5.3-flash"].SupportsVision {
		t.Error("expected melious/glm-5.3-flash supports_vision=true")
	}

	// Guardrail blocks text-only glm-5.3 on demo_verifier, allows vision-capable glm-5.3-flash.
	badPayload := `{"expected_version":0,"active_profile":"melious-reviews","role_overrides":{"demo_verifier":"melious/glm-5.3"},"project_overrides":{}}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=prod", strings.NewReader(badPayload))
	req.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT text-only demo_verifier = %d (%s), want 400", rec.Code, rec.Body.String())
	}

	prodSave := `{"expected_version":0,"active_profile":"melious-reviews","role_overrides":{"demo_verifier":"melious/glm-5.3-flash"},"project_overrides":{}}`
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=prod", strings.NewReader(prodSave))
	req.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT prod melious-reviews = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	// Independent STAGING save increments to version 2 without modifying PROD.
	stgSave := `{"expected_version":1,"active_profile":"all-ultra","role_overrides":{},"project_overrides":{}}`
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=staging", strings.NewReader(stgSave))
	req.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT staging all-ultra = %d (%s), want 200", rec.Code, rec.Body.String())
	}

	// Stale expected_version returns 409 Conflict.
	staleSave := `{"expected_version":1,"active_profile":"all-melious","role_overrides":{},"project_overrides":{}}`
	req = httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=prod", strings.NewReader(staleSave))
	req.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("PUT stale version = %d (%s), want 409", rec.Code, rec.Body.String())
	}

	loaded, exists, err := models.Load(modelsPath)
	if err != nil || !exists {
		t.Fatalf("models.Load after multi-env save: exists=%v err=%v", exists, err)
	}
	if loaded.Version != 2 || loaded.Envs["prod"].ActiveProfile != models.ProfileMeliousReviews || loaded.Envs["staging"].ActiveProfile != models.ProfileAllUltra {
		t.Fatalf("unexpected persisted routing: version=%d envs=%+v", loaded.Version, loaded.Envs)
	}
}

func TestModelsDrawerJS_BehaviorViaNode(t *testing.T) {
	t.Parallel()

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed in PATH; skipping JS behavior test")
	}

	modelsPath := filepath.Join(t.TempDir(), "models.json")
	srv := newCockpitServer(cockpitServerOptions{
		Store:      newTestCockpitStore(t, true),
		Auth:       newAuthenticator(nil, []string{"admin@example.com"}, false, false),
		ModelsFile: modelsPath,
	})
	ts := httptest.NewServer(srv.handler())
	defer ts.Close()

	drawerJSPath, err := filepath.Abs(filepath.Join("web", "assets", "models-drawer.js"))
	if err != nil {
		t.Fatalf("resolve models-drawer.js path: %v", err)
	}

	scriptPath := filepath.Join(t.TempDir(), "drawer_behavior_test.mjs")
	if err := os.WriteFile(scriptPath, []byte(nodeDrawerTestScript), 0o600); err != nil {
		t.Fatalf("write node test script: %v", err)
	}

	cmd := exec.Command(nodeBin, scriptPath, ts.URL, drawerJSPath)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("node drawer behavior test failed: %v\n%s", runErr, string(out))
	}

	// Verify final server state persisted independently for prod (melious-reviews) and staging (all-ultra).
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("healthz check: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	loaded, exists, err := models.Load(modelsPath)
	if err != nil || !exists {
		t.Fatalf("load persisted models.json after node test: exists=%v err=%v", exists, err)
	}
	if loaded.Envs["prod"].ActiveProfile != models.ProfileMeliousReviews {
		t.Errorf("prod active_profile = %q, want %q", loaded.Envs["prod"].ActiveProfile, models.ProfileMeliousReviews)
	}
	if loaded.Envs["staging"].ActiveProfile != models.ProfileAllUltra {
		t.Errorf("staging active_profile = %q, want %q", loaded.Envs["staging"].ActiveProfile, models.ProfileAllUltra)
	}

	// Verify out-of-band concurrent write test left version >= 3.
	if loaded.Version < 3 {
		t.Errorf("expected persisted version >= 3 after concurrent conflict reload flow, got %d", loaded.Version)
	}
}

func TestModelsDrawerAPI_PutInvalidJSONReturnsBadRequest(t *testing.T) {
	t.Parallel()

	srv := newCockpitServer(cockpitServerOptions{
		Store:      newTestCockpitStore(t, true),
		Auth:       newAuthenticator(nil, []string{"admin@example.com"}, false, false),
		ModelsFile: filepath.Join(t.TempDir(), "models.json"),
	})

	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/models?env=prod", bytes.NewBufferString(`{"unknown":true}`))
	req.Header.Set(headerTailscaleUserLogin, "admin@example.com")
	rec := httptest.NewRecorder()
	srv.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT unknown JSON field = %d (%s), want 400", rec.Code, rec.Body.String())
	}
}

const nodeDrawerTestScript = `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const [baseUrl, drawerJsPath] = process.argv.slice(2);
const drawerSource = fs.readFileSync(drawerJsPath, 'utf8');

function createFakeElement(id = '') {
  const listeners = new Map();
  const classes = new Set();
  let html = '';
  return {
    id,
    dataset: {},
    value: '',
    scrollTop: 0,
    focused: false,
    classList: {
      toggle(name, force) {
        if (force === undefined) {
          if (classes.has(name)) {
            classes.delete(name);
            return false;
          }
          classes.add(name);
          return true;
        }
        if (force) {
          classes.add(name);
          return true;
        }
        classes.delete(name);
        return false;
      },
      contains(name) {
        return classes.has(name);
      },
    },
    get innerHTML() {
      return html;
    },
    set innerHTML(next) {
      html = String(next ?? '');
    },
    get textContent() {
      return html;
    },
    set textContent(next) {
      html = String(next ?? '');
    },
    addEventListener(type, fn) {
      if (!listeners.has(type)) {
        listeners.set(type, []);
      }
      listeners.get(type).push(fn);
    },
    dispatch(type, event = {}) {
      for (const fn of listeners.get(type) || []) {
        fn(event);
      }
    },
    focus() {
      this.focused = true;
    },
    contains() {
      return false;
    },
    querySelector() {
      return null;
    },
    querySelectorAll() {
      return [];
    },
  };
}

function createHarness(userLogin) {
  const elements = new Map();
  elements.set('cockpit-shell', createFakeElement('cockpit-shell'));
  elements.set('admin-models-slot', createFakeElement('admin-models-slot'));
  elements.set('models-drawer-root', createFakeElement('models-drawer-root'));

  const docListeners = new Map();
  let registered = null;
  let currentEnv = 'prod';
  const putRequests = [];

  const shell = elements.get('cockpit-shell');
  const root = elements.get('models-drawer-root');
  const slot = elements.get('admin-models-slot');

  const controls = {
    trigger: createFakeElement('models-drawer-trigger'),
    drawer: createFakeElement('models-drawer'),
    close: createFakeElement('models-drawer-close'),
    save: createFakeElement('models-save-btn'),
    reload: createFakeElement('models-reload-btn'),
    scope: createFakeElement('models-scope-select'),
    clearProject: createFakeElement('models-clear-project-btn'),
    profileButtons: [],
    roleSelects: [],
  };

  root.querySelectorAll = (selector) => {
    if (selector.includes('models-profile-pill')) {
      const matches = [...root.innerHTML.matchAll(/data-profile="([^"]+)"/g)];
      controls.profileButtons = matches.map((m) => {
        const btn = createFakeElement();
        btn.dataset.profile = m[1];
        return btn;
      });
      return controls.profileButtons;
    }
    if (selector.includes('data-role-select')) {
      const matches = [...root.innerHTML.matchAll(/data-role-select="([^"]+)"/g)];
      controls.roleSelects = matches.map((m) => {
        const sel = createFakeElement();
        sel.dataset.roleSelect = m[1];
        return sel;
      });
      return controls.roleSelects;
    }
    return [];
  };

  const fakeDocument = {
    activeElement: null,
    getElementById(id) {
      if (elements.has(id)) {
        return elements.get(id);
      }
      if (id === 'models-drawer-trigger' && slot.innerHTML.includes('models-drawer-trigger')) {
        return controls.trigger;
      }
      if (id === 'models-drawer' && root.innerHTML.includes('id="models-drawer"')) {
        return controls.drawer;
      }
      if (id === 'models-drawer-close' && root.innerHTML.includes('id="models-drawer-close"')) {
        return controls.close;
      }
      if (id === 'models-save-btn' && root.innerHTML.includes('id="models-save-btn"')) {
        return controls.save;
      }
      if (id === 'models-reload-btn' && root.innerHTML.includes('id="models-reload-btn"')) {
        return controls.reload;
      }
      if (id === 'models-scope-select' && root.innerHTML.includes('id="models-scope-select"')) {
        return controls.scope;
      }
      if (id === 'models-clear-project-btn' && root.innerHTML.includes('id="models-clear-project-btn"')) {
        return controls.clearProject;
      }
      return null;
    },
    addEventListener(type, fn) {
      if (!docListeners.has(type)) {
        docListeners.set(type, []);
      }
      docListeners.get(type).push(fn);
    },
    dispatch(type, event) {
      for (const fn of docListeners.get(type) || []) {
        fn(event);
      }
    },
  };

  const sandbox = {
    document: fakeDocument,
    AbortController,
    URLSearchParams,
    encodeURIComponent,
    fetch: async (urlPath, opts = {}) => {
      if (opts.method === 'PUT') {
        putRequests.push({ urlPath, body: opts.body });
      }
      const headers = {
        ...(opts.headers || {}),
        'Tailscale-User-Login': userLogin,
      };
      return fetch(baseUrl + urlPath, { ...opts, headers });
    },
    HatcheryCockpit: {
      getState: () => ({ env: currentEnv }),
      escapeHTML: (val) =>
        String(val ?? '')
          .replaceAll('&', '&amp;')
          .replaceAll('<', '&lt;')
          .replaceAll('>', '&gt;')
          .replaceAll('"', '&quot;')
          .replaceAll("'", '&#39;'),
      registerModelsModule: (mod) => {
        registered = mod;
      },
    },
  };
  sandbox.globalThis = sandbox;

  vm.runInNewContext(drawerSource, sandbox, { filename: 'models-drawer.js' });
  assert.ok(registered, 'models-drawer.js must register with HatcheryCockpit');

  return {
    mod: registered,
    shell,
    slot,
    root,
    controls,
    putRequests,
    setEnv(nextEnv) {
      currentEnv = nextEnv;
    },
    pressEscape() {
      fakeDocument.dispatch('keydown', {
        key: 'Escape',
        preventDefault() {},
        stopPropagation() {},
      });
    },
  };
}

// 1. Non-admin sees SETTINGS trigger, can inspect Models in strict READ-ONLY mode, and never triggers PUT.
{
  const h = createHarness('teammate@example.com');
  h.mod.init(null);
  const data = await h.mod.loadModels('prod');
  assert.equal(data.is_admin, false);
  assert.match(h.slot.innerHTML, /id="models-drawer-trigger"/);
  assert.match(h.slot.innerHTML, /SETTINGS/);
  assert.equal(h.root.innerHTML, '', 'settings view remains unmounted before opening');

  h.mod.openDrawer();
  assert.equal(h.shell.classList.contains('is-settings-open'), true);
  assert.match(h.root.innerHTML, /data-settings-tab="models"/);
  assert.match(h.root.innerHTML, /← BACK TO FLOOR · ESC/);
  assert.match(h.root.innerHTML, /READ-ONLY/);
  assert.match(h.root.innerHTML, /Read-only · Managed by HATCHERY_UI_ADMINS/);
  assert.doesNotMatch(h.root.innerHTML, /id="models-save-btn"/, 'non-admin must not see save button');
  assert.match(h.root.innerHTML, /id="models-scope-select"[^>]*disabled/, 'non-admin scope select must be disabled');
  assert.match(h.root.innerHTML, /data-profile="all-ultra"[^>]*disabled/, 'non-admin preset buttons must be disabled');
  assert.match(h.root.innerHTML, /data-role-select="planner"[^>]*disabled/, 'non-admin role selects must be disabled');

  const res = await h.mod.saveModels();
  assert.equal(res, null);
  assert.equal(h.putRequests.length, 0, 'non-admin must never invoke PUT /api/v1/admin/models');

  h.pressEscape();
  assert.equal(h.root.innerHTML, '', 'Escape closes read-only Settings view');
  assert.equal(h.shell.classList.contains('is-settings-open'), false);
}

// 2. Admin workflow: SETTINGS trigger, left nav Models tab, presets, vision guardrail, PROD/STAGING save, 409 conflict reload, Escape close.
{
  const h = createHarness('admin@example.com');
  h.mod.init(null);
  const initial = await h.mod.loadModels('prod');
  assert.equal(initial.is_admin, true);
  assert.match(h.slot.innerHTML, /id="models-drawer-trigger"/);
  assert.match(h.slot.innerHTML, /SETTINGS/);

  // Open Settings and inspect left menu bar, presets, and VISION REQUIRED guardrail.
  h.mod.openDrawer();
  assert.equal(h.shell.classList.contains('is-settings-open'), true);
  assert.match(h.root.innerHTML, /data-settings-tab="models"/);
  assert.match(h.root.innerHTML, /← BACK TO FLOOR · ESC/);
  assert.match(h.root.innerHTML, /Model Routing/);
  assert.match(h.root.innerHTML, /models\.json · v0/);
  assert.doesNotMatch(h.root.innerHTML, /models-readonly-badge/);
  assert.match(h.root.innerHTML, /MELIOUS REVIEWS/);
  assert.match(h.root.innerHTML, /ALL ULTRA/);
  assert.match(h.root.innerHTML, /ALL MELIOUS/);
  assert.match(h.root.innerHTML, /VISION REQUIRED/);
  assert.match(h.root.innerHTML, /Text-only models \(glm-5\.3\) blocked by guardrail/);

  const verifierBlock = h.root.innerHTML.split('data-role-select="demo_verifier"')[1].split('</select>')[0];
  assert.match(verifierBlock, /value="melious\/glm-5\.3"[^>]*disabled/, 'text-only glm-5.3 must be disabled on demo_verifier');
  assert.match(verifierBlock, /\(text-only — blocked\)/);
  assert.match(verifierBlock, /value="melious\/glm-5\.3-flash"(?![^>]*disabled)/, 'vision-capable glm-5.3-flash must remain enabled on demo_verifier');
  assert.doesNotMatch(verifierBlock, /· \$\d+\.\d+\/\$\d+\.\d+/, 'option labels must not duplicate pricing inside select');

  // Verify Feedback Triager row renders human label, VISION REQUIRED chip, and disabled text-only options.
  assert.match(h.root.innerHTML, /data-role-row="feedback_triager"/);
  assert.match(h.root.innerHTML, /Feedback Triager/);
  const triagerRow = h.root.innerHTML.split('data-role-row="feedback_triager"')[1].split('data-role-select="feedback_triager"')[0];
  assert.match(triagerRow, /VISION REQUIRED/, 'feedback_triager row must render VISION REQUIRED badge');
  const triagerSelect = h.root.innerHTML.split('data-role-select="feedback_triager"')[1].split('</select>')[0];
  assert.match(triagerSelect, /value="melious\/glm-5\.3"[^>]*disabled/, 'text-only glm-5.3 must be disabled on feedback_triager');
  assert.match(triagerSelect, /value="melious\/glm-5\.3-flash"(?![^>]*disabled)/, 'vision-capable glm-5.3-flash must remain enabled on feedback_triager');

  // Client-side guardrail rejects text-only demo_verifier & feedback_triager (global + project) and allows vision-capable model.
  const badGuard = h.mod.validateDraftVisionGuardrail(initial, {
    activeProfile: 'melious-reviews',
    roleOverrides: { demo_verifier: 'melious/glm-5.3' },
    projectOverrides: {},
  });
  assert.ok(badGuard.includes('text-only'), 'client-side guardrail must reject melious/glm-5.3 on demo_verifier');

  const badTriagerGlobal = h.mod.validateDraftVisionGuardrail(initial, {
    activeProfile: 'melious-reviews',
    roleOverrides: { feedback_triager: 'melious/glm-5.3' },
    projectOverrides: {},
  });
  assert.ok(badTriagerGlobal.includes('Feedback Triager') && badTriagerGlobal.includes('text-only'), 'client-side guardrail must reject melious/glm-5.3 on feedback_triager');

  const badTriagerProject = h.mod.validateDraftVisionGuardrail(initial, {
    activeProfile: 'melious-reviews',
    roleOverrides: {},
    projectOverrides: { 'sachinkundu/polestr': { feedback_triager: 'melious/glm-5.3' } },
  });
  assert.ok(badTriagerProject.includes('Feedback Triager') && badTriagerProject.includes('sachinkundu/polestr'), 'client-side guardrail must reject per-project text-only feedback_triager');

  const okGuard = h.mod.validateDraftVisionGuardrail(initial, {
    activeProfile: 'melious-reviews',
    roleOverrides: { demo_verifier: 'melious/glm-5.3-flash', feedback_triager: 'melious/glm-5.3-flash' },
    projectOverrides: {},
  });
  assert.equal(okGuard, '', 'client-side guardrail must allow melious/glm-5.3-flash on demo_verifier and feedback_triager');

  // Switch PROD preset to melious-reviews via preset pill click and save -> v1.
  const meliousBtn = h.controls.profileButtons.find((b) => b.dataset.profile === 'melious-reviews');
  assert.ok(meliousBtn, 'MELIOUS REVIEWS preset button must exist');
  meliousBtn.dispatch('click');
  assert.match(h.root.innerHTML, /data-runner-badge="demo_verifier"[^>]*>OPENCODE</);
  assert.match(h.root.innerHTML, /data-runner-badge="feedback_triager"[^>]*>OPENCODE</);

  const savedProd = await h.mod.saveModels();
  assert.equal(savedProd.version, 1);
  assert.equal(savedProd.active_profile, 'melious-reviews');
  assert.match(h.root.innerHTML, /Profiles &amp; routing · MELIOUS/, 'left nav Models caption must reflect MELIOUS');
  assert.match(h.root.innerHTML, /Saved v1 · Takes effect next run/);

  // Switch to STAGING and save all-ultra independently -> v2.
  h.setEnv('staging');
  const stgInitial = await h.mod.loadModels('staging', { preserveOpen: true });
  assert.equal(stgInitial.env, 'staging');
  assert.match(h.root.innerHTML, /SAVE STAGING ROUTING/);

  const ultraBtn = h.controls.profileButtons.find((b) => b.dataset.profile === 'all-ultra');
  assert.ok(ultraBtn, 'ALL ULTRA preset button must exist');
  ultraBtn.dispatch('click');
  const savedStg = await h.mod.saveModels();
  assert.equal(savedStg.version, 2);
  assert.equal(savedStg.active_profile, 'all-ultra');

  // Simulate concurrent out-of-band update to v3 so client's v2 save hits 409 Conflict.
  const oobResp = await fetch(baseUrl + '/api/v1/admin/models?env=staging', {
    method: 'PUT',
    headers: {
      'Content-Type': 'application/json',
      'Tailscale-User-Login': 'admin@example.com',
    },
    body: JSON.stringify({
      expected_version: 2,
      active_profile: 'all-ultra',
      role_overrides: {},
      project_overrides: {},
    }),
  });
  assert.equal(oobResp.status, 200);

  const conflictRes = await h.mod.saveModels();
  assert.equal(conflictRes, null, '409 Conflict must return null and render reload banner');
  assert.match(h.root.innerHTML, /models-feedback--conflict/);
  assert.match(h.root.innerHTML, /Reload latest v/);

  // Clicking reload button refreshes to v3.
  const reloaded = await h.mod.loadModels('staging', { preserveOpen: true });
  assert.equal(reloaded.version, 3);
  assert.match(h.root.innerHTML, /models\.json · v3/);

  // Pressing Escape closes the Settings view cleanly.
  h.pressEscape();
  assert.equal(h.root.innerHTML, '', 'Escape key must close and unmount Settings view');
  assert.equal(h.shell.classList.contains('is-settings-open'), false);
}
`
