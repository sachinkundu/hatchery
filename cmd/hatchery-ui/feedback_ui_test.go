package main

import (
	"context"
	"io/fs"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hatchery/cmd/hatchery-ui/web"
	"hatchery/internal/cockpit"
	"hatchery/internal/linear"
)

func TestFeedbackFlowCSS_LightAndDarkBlueprintBadgeTokens(t *testing.T) {
	t.Parallel()

	cssRaw, err := fs.ReadFile(web.Assets(), "styles.css")
	if err != nil {
		t.Fatalf("read embedded styles.css: %v", err)
	}
	css := string(cssRaw)

	required := []string{
		"--triage-bg:",
		"--triage-border:",
		"--triage-ink:",
		`.flow-badge[data-workflow="feedback-flow"]`,
		"border-color: var(--triage-border);",
		"background-color: var(--triage-bg);",
		"color: var(--triage-ink);",
	}
	for _, snippet := range required {
		if !strings.Contains(css, snippet) {
			t.Errorf("styles.css missing required feedback-flow badge rule %q", snippet)
		}
	}

	parts := strings.SplitN(css, "html.dark", 2)
	if len(parts) != 2 {
		t.Fatal("styles.css missing html.dark block")
	}
	if !strings.Contains(parts[0], "--triage-bg:") || !strings.Contains(parts[1], "--triage-bg:") {
		t.Error("expected --triage-bg token defined in both :root (Light) and html.dark (Dark)")
	}
}

func TestFeedbackFlowUI_FloorBadgePhasesAndSheetLinksViaNode(t *testing.T) {
	t.Parallel()

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed in PATH; skipping JS feedback-flow UI test")
	}

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-30 * time.Second)
	finished := now.Add(-5 * time.Minute)
	hb := now.Add(-2 * time.Second)

	activeIngest := cockpit.RawRun{
		RunID:           "fb-active-ingest",
		Workflow:        "feedback-flow",
		Status:          "RUNNING",
		CreatedAt:       started,
		StartedAt:       &started,
		LastHeartbeatAt: &hb,
		Input: map[string]any{
			"project":       "polestr",
			"source":        "testflight",
			"submission_id": "f47ac10b-58cc-4372-a567-0e02b2c3d479",
			"kind":          "screenshot",
		},
		Tasks: []cockpit.RawTaskRun{
			{TaskID: "t-ing", TaskName: "ingest-and-persist", Status: "RUNNING", CreatedAt: started, StartedAt: &started},
		},
	}

	completedFiled := cockpit.RawRun{
		RunID:      "fb-done-filed",
		Workflow:   "feedback-flow",
		Status:     "COMPLETED",
		CreatedAt:  finished.Add(-45 * time.Second),
		StartedAt:  &started,
		FinishedAt: &finished,
		Input: map[string]any{
			"project":       "polestr",
			"source":        "testflight",
			"submission_id": "aabbccdd-1122-3344",
			"kind":          "screenshot",
		},
		Output: map[string]any{
			"disposition":    "new_bug",
			"title":          "Elevation chart clips Y-axis labels",
			"issue_id":       "SAC-472",
			"issue_url":      "https://linear.app/sachinkundu/issue/SAC-472",
			"models_by_role": map[string]any{"feedback_triager": "melious/glm-5.3-flash"},
		},
		Tasks: []cockpit.RawTaskRun{
			{TaskID: "d-1", TaskName: "ingest-and-persist", Status: "COMPLETED", CreatedAt: finished.Add(-40 * time.Second), FinishedAt: &finished},
			{TaskID: "d-2", TaskName: "triage-submission", Status: "COMPLETED", CreatedAt: finished.Add(-35 * time.Second), FinishedAt: &finished},
			{TaskID: "d-3", TaskName: "record-triage", Status: "COMPLETED", CreatedAt: finished.Add(-5 * time.Second), FinishedAt: &finished},
		},
	}

	store := cockpit.NewStore(cockpit.StoreConfig{
		ProdClient: &fakeTenantClient{
			runs: []cockpit.RawRun{activeIngest, completedFiled},
			byID: map[string]cockpit.RawRun{
				activeIngest.RunID:   activeIngest,
				completedFiled.RunID: completedFiled,
			},
		},
		ProdProjects: map[string]linear.ProjectConfig{
			"polestr": {Repo: "sachinkundu/polestr", CodeRunner: "macos", Env: "prod"},
		},
		Now: func() time.Time { return now },
	})

	floorSnap, err := store.Floor(context.Background(), cockpit.FloorFilter{Env: cockpit.EnvProd})
	if err != nil {
		t.Fatalf("store.Floor: %v", err)
	}
	if !floorSnap.Slots.LinuxVM.Busy || floorSnap.Slots.MacOSIOS.Busy {
		t.Fatalf("expected active feedback-flow on macOS project to occupy LinuxVM slot: %+v", floorSnap.Slots)
	}

	srv := newCockpitServer(cockpitServerOptions{
		Store: store,
		Auth:  newAuthenticator(nil, nil, true, false),
		Now:   func() time.Time { return now },
	})
	ts := httptest.NewServer(srv.handler())
	defer ts.Close()

	appJSPath, err := filepath.Abs(filepath.Join("web", "assets", "app.js"))
	if err != nil {
		t.Fatalf("resolve app.js: %v", err)
	}
	sheetJSPath, err := filepath.Abs(filepath.Join("web", "assets", "sheet.js"))
	if err != nil {
		t.Fatalf("resolve sheet.js: %v", err)
	}

	scriptPath := filepath.Join(t.TempDir(), "feedback_ui_test.mjs")
	if err := os.WriteFile(scriptPath, []byte(nodeFeedbackUITestScript), 0o600); err != nil {
		t.Fatalf("write node test script: %v", err)
	}

	cmd := exec.Command(nodeBin, scriptPath, ts.URL, appJSPath, sheetJSPath)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("node feedback UI test failed: %v\n%s", runErr, string(out))
	}
}

const nodeFeedbackUITestScript = `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const [baseUrl, appJsPath, sheetJsPath] = process.argv.slice(2);
const appSource = fs.readFileSync(appJsPath, 'utf8');
const sheetSource = fs.readFileSync(sheetJsPath, 'utf8');

function makeEl(id = '') {
  let html = '';
  const classes = new Set();
  return {
    id,
    hidden: false,
    disabled: false,
    value: '',
    dataset: {},
    classList: {
      toggle(c, force) {
        const next = force === undefined ? !classes.has(c) : Boolean(force);
        if (next) classes.add(c); else classes.delete(c);
        return next;
      },
      contains(c) { return classes.has(c); },
      add(c) { classes.add(c); },
      remove(c) { classes.delete(c); },
    },
    get innerHTML() { return html; },
    set innerHTML(v) { html = String(v ?? ''); },
    get textContent() { return html; },
    set textContent(v) { html = String(v ?? ''); },
    setAttribute() {},
    removeAttribute() {},
    addEventListener() {},
    querySelector() { return null; },
    querySelectorAll() { return []; },
  };
}

const elements = new Map();
for (const id of [
  'cockpit-shell', 'slot-linux-vm', 'slot-macos-ios', 'project-combobox-label',
  'floor-banner', 'floor-banner-text', 'list-needs-you', 'count-needs-you',
  'list-active-queued', 'count-active-queued', 'list-recently-moved', 'count-recently-moved',
  'inspection-sheet-body', 'floor-pane',
]) {
  elements.set(id, makeEl(id));
}

const fakeDoc = {
  readyState: 'loading',
  documentElement: makeEl('html'),
  getElementById(id) { return elements.get(id) || null; },
  querySelectorAll() { return []; },
  addEventListener() {},
};

const sandbox = {
  document: fakeDoc,
  Element: class {},
  Node: class {},
  AbortController,
  URLSearchParams,
  URL,
  Date,
  setTimeout,
  clearTimeout,
  location: { search: '' },
  localStorage: { getItem: () => 'light', setItem() {} },
  fetch: (urlPath, opts = {}) => fetch(baseUrl + urlPath, opts),
};
sandbox.globalThis = sandbox;

vm.runInNewContext(appSource, sandbox, { filename: 'app.js' });
vm.runInNewContext(sheetSource, sandbox, { filename: 'sheet.js' });

const api = sandbox.HatcheryCockpit;
assert.ok(api, 'HatcheryCockpit must be initialized');
assert.equal(api.formatWorkflowBadge('feedback-flow'), 'TRIAGE');

await api.fetchFloor();

// 1. Active feedback-flow row renders TRIAGE pill, fallback TESTFLIGHT identifier, and INGEST phase prefix.
const activeHTML = elements.get('list-active-queued').innerHTML;
assert.match(activeHTML, /data-workflow="feedback-flow">TRIAGE<\/span>/);
assert.match(activeHTML, /TESTFLIGHT #F47AC10B/);
assert.match(activeHTML, /status-phase[^>]*>INGEST<\/span>/);
assert.match(activeHTML, /Ingesting feedback/);

// 2. Selecting active unlinked feedback-flow run renders TRIAGE badge, 3 phase tabs, and zero broken links.
api.selectRun('fb-active-ingest');
await new Promise((r) => setTimeout(r, 30));
const activeSheetHTML = elements.get('inspection-sheet-body').innerHTML;
assert.match(activeSheetHTML, /data-workflow="feedback-flow">TRIAGE<\/span>/);
assert.match(activeSheetHTML, /data-phase-key="ingest"/);
assert.match(activeSheetHTML, /data-phase-key="triage"/);
assert.match(activeSheetHTML, /data-phase-key="record"/);
assert.doesNotMatch(activeSheetHTML, /artifact-chip--link/, 'uncreated issue must not render broken link');
assert.doesNotMatch(activeSheetHTML, /href=""/, 'must never emit empty href');

// 3. Completed feedback-flow row renders TRIAGE badge and "Filed to Backlog".
const recentHTML = elements.get('list-recently-moved').innerHTML;
assert.match(recentHTML, /SAC-472/);
assert.match(recentHTML, /data-workflow="feedback-flow">TRIAGE<\/span>/);
assert.match(recentHTML, /Filed to Backlog/);

// 4. Selecting completed feedback-flow run renders uniform 22px Linear micro-link in Inspection Sheet.
api.selectRun('fb-done-filed');
await new Promise((r) => setTimeout(r, 30));
const doneSheetHTML = elements.get('inspection-sheet-body').innerHTML;
assert.match(doneSheetHTML, /SAC-472/);
assert.match(doneSheetHTML, /data-workflow="feedback-flow">TRIAGE<\/span>/);
assert.match(doneSheetHTML, /class="artifact-chip artifact-chip--link" data-artifact-kind="linear"/);
assert.match(doneSheetHTML, /https:\/\/linear\.app\/sachinkundu\/issue\/SAC-472/);
`
