package main

import (
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"hatchery/internal/cockpit"
	"hatchery/internal/linear"
)

func TestFloorUX_FoldRecentURLPersistenceHomeButtonCollapseAndEmptyNeedsYou(t *testing.T) {
	t.Parallel()

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed in PATH; skipping JS floor UX test")
	}

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	started := now.Add(-10 * time.Minute)
	hb := now.Add(-2 * time.Second)

	activeRun := cockpit.RawRun{
		RunID:           "run-active-1",
		Workflow:        "dev-flow",
		Status:          "RUNNING",
		CreatedAt:       started,
		StartedAt:       &started,
		LastHeartbeatAt: &hb,
		Input: map[string]any{
			"issue_id": "SAC-900",
			"repo":     "sachinkundu/polestr",
			"title":    "Active feature work",
		},
		Tasks: []cockpit.RawTaskRun{
			{TaskID: "t-1", TaskName: "apply-change", Status: "RUNNING", CreatedAt: started, StartedAt: &started},
		},
	}

	prodRuns := make([]cockpit.RawRun, 0, 26)
	prodByID := make(map[string]cockpit.RawRun, 26)
	prodRuns = append(prodRuns, activeRun)
	prodByID[activeRun.RunID] = activeRun

	for i := 1; i <= 25; i++ {
		finished := now.Add(-time.Duration(i) * time.Minute)
		created := finished.Add(-5 * time.Minute)
		status := "COMPLETED"
		workflow := "dev-flow"
		if i%5 == 0 {
			status = "FAILED"
		} else if i%4 == 0 {
			workflow = "bug-flow"
		}
		run := cockpit.RawRun{
			RunID:      fmt.Sprintf("run-recent-%02d", i),
			Workflow:   workflow,
			Status:     status,
			CreatedAt:  created,
			StartedAt:  &created,
			FinishedAt: &finished,
			Input: map[string]any{
				"issue_id": fmt.Sprintf("SAC-%03d", 500+i),
				"repo":     "sachinkundu/polestr",
				"title":    fmt.Sprintf("Historical completed item %02d", i),
			},
			Tasks: []cockpit.RawTaskRun{
				{TaskID: fmt.Sprintf("done-%02d", i), TaskName: "conclude", Status: status, CreatedAt: created, FinishedAt: &finished},
			},
		}
		prodRuns = append(prodRuns, run)
		prodByID[run.RunID] = run
	}

	stagingNeedsRun := cockpit.RawRun{
		RunID:           "run-stg-needs-1",
		Workflow:        "dev-flow",
		Status:          "RUNNING",
		CreatedAt:       started,
		StartedAt:       &started,
		LastHeartbeatAt: &hb,
		Input: map[string]any{
			"issue_id": "SAC-950",
			"repo":     "sachinkundu/hatchery-test",
			"title":    "Staging proposal waiting on review",
		},
		Metadata: map[string]any{
			"awaiting_approval":  "proposal",
			"proposal_pr_number": 77,
			"proposal_pr_url":    "https://git.example.com/sachinkundu/hatchery-test/pulls/77",
			"pr_opened_at":       started.Format(time.RFC3339),
		},
		Tasks: []cockpit.RawTaskRun{
			{
				TaskID:    "stg-t-1",
				TaskName:  "propose-and-review",
				Status:    "RUNNING",
				CreatedAt: started,
				StartedAt: &started,
			},
		},
	}

	stagingCompleted := cockpit.RawRun{
		RunID:      "run-stg-done-1",
		Workflow:   "dev-flow",
		Status:     "FAILED",
		CreatedAt:  now.Add(-20 * time.Minute),
		StartedAt:  &started,
		FinishedAt: &hb,
		Input: map[string]any{
			"issue_id": "SAC-951",
			"repo":     "sachinkundu/hatchery-test",
			"title":    "Staging failed run",
		},
		Tasks: []cockpit.RawTaskRun{
			{TaskID: "stg-d-1", TaskName: "apply-change", Status: "FAILED", CreatedAt: started, FinishedAt: &hb},
		},
	}

	store := cockpit.NewStore(cockpit.StoreConfig{
		ProdClient: &fakeTenantClient{
			runs: prodRuns,
			byID: prodByID,
		},
		StagingClient: &fakeTenantClient{
			runs: []cockpit.RawRun{stagingNeedsRun, stagingCompleted},
			byID: map[string]cockpit.RawRun{
				stagingNeedsRun.RunID:  stagingNeedsRun,
				stagingCompleted.RunID: stagingCompleted,
			},
		},
		ProdProjects: map[string]linear.ProjectConfig{
			"polestr": {Repo: "sachinkundu/polestr", CodeRunner: "macos", Env: "prod"},
		},
		StagingProjects: map[string]linear.ProjectConfig{
			"hatchery-test": {Repo: "sachinkundu/hatchery-test", CodeRunner: "linux", Env: "staging"},
		},
		Now: func() time.Time { return now },
	})

	modelsPath := filepath.Join(t.TempDir(), "models.json")
	srv := newCockpitServer(cockpitServerOptions{
		Store:      store,
		Auth:       newAuthenticator(nil, nil, true, false),
		ModelsFile: modelsPath,
		Now:        func() time.Time { return now },
	})
	ts := httptest.NewServer(srv.handler())
	defer ts.Close()

	appJSPath, err := filepath.Abs(filepath.Join("web", "assets", "app.js"))
	if err != nil {
		t.Fatalf("resolve app.js: %v", err)
	}
	modelsJSPath, err := filepath.Abs(filepath.Join("web", "assets", "models-drawer.js"))
	if err != nil {
		t.Fatalf("resolve models-drawer.js: %v", err)
	}

	scriptPath := filepath.Join(t.TempDir(), "floor_ux_test.mjs")
	if err := os.WriteFile(scriptPath, []byte(nodeFloorUXTestScript), 0o600); err != nil {
		t.Fatalf("write node test script: %v", err)
	}

	cmd := exec.Command(nodeBin, scriptPath, ts.URL, appJSPath, modelsJSPath)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("node floor UX test failed: %v\n%s", runErr, string(out))
	}
}

const nodeFloorUXTestScript = `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const [baseUrl, appJsPath, modelsJsPath] = process.argv.slice(2);
const appSource = fs.readFileSync(appJsPath, 'utf8');
const modelsSource = fs.readFileSync(modelsJsPath, 'utf8');

function makeEl(id = '', dataset = {}) {
  let html = '';
  const classes = new Set();
  const attrs = new Map();
  const listeners = new Map();
  return {
    id,
    hidden: false,
    disabled: false,
    value: '',
    dataset: { ...dataset },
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
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    removeAttribute(k) { attrs.delete(k); },
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(fn);
    },
    dispatch(type, evt = {}) {
      for (const fn of listeners.get(type) || []) {
        fn(evt);
      }
    },
    focus() {},
    blur() {},
    querySelector() { return null; },
    querySelectorAll() { return []; },
  };
}

function bootSession(initialSearch = '', initialStorage = {}) {
  const storage = new Map(Object.entries(initialStorage));
  const historyStack = [initialSearch ? '/' + initialSearch : '/'];
  let historyIndex = 0;

  const loc = {
    pathname: '/',
    search: initialSearch,
  };

  function syncLocFromURL(raw) {
    const parsed = new URL(raw, 'http://localhost');
    loc.pathname = parsed.pathname;
    loc.search = parsed.search;
  }

  const elements = new Map();
  const ids = [
    'cockpit-shell', 'brand-home-btn', 'slot-linux-vm', 'slot-macos-ios',
    'admin-models-slot', 'models-drawer-root', 'project-combobox-label',
    'floor-search-input', 'floor-search-clear', 'details-pane-toggle',
    'details-pane-toggle-label', 'sheet-collapse-btn', 'floor-banner',
    'floor-banner-text', 'section-needs-you', 'list-needs-you', 'count-needs-you',
    'section-active-queued', 'list-active-queued', 'count-active-queued',
    'section-recently-moved', 'recent-fold-toggle', 'recent-fold-body',
    'recent-header-all-btn', 'recent-all-footer', 'recent-showing-meta',
    'recent-view-all-btn', 'list-recently-moved', 'count-recently-moved',
    'section-completed-all', 'completed-back-btn', 'count-all-completed',
    'list-all-completed', 'inspection-sheet-root', 'inspection-sheet-body',
    'floor-pane',
  ];
  for (const id of ids) {
    elements.set(id, makeEl(id));
  }
  elements.get('section-needs-you').hidden = true;
  elements.get('recent-fold-body').hidden = true;
  elements.get('section-completed-all').hidden = true;

  const tenantBtns = [
    makeEl('tenant-prod', { env: 'prod' }),
    makeEl('tenant-staging', { env: 'staging' }),
  ];
  const outcomeBtns = [
    makeEl('outcome-all', { outcome: 'all' }),
    makeEl('outcome-done', { outcome: 'done' }),
    makeEl('outcome-testing', { outcome: 'testing' }),
    makeEl('outcome-failed', { outcome: 'failed' }),
  ];

  const windowListeners = new Map();
  const fakeDoc = {
    readyState: 'complete',
    title: 'Hatchery | Factory Floor',
    documentElement: makeEl('html'),
    activeElement: null,
    getElementById(id) {
      if (id === 'models-drawer-trigger') {
        const slotHtml = elements.get('admin-models-slot').innerHTML;
        if (slotHtml.includes('id="models-drawer-trigger"')) {
          return elements.get('models-drawer-trigger-btn') || (() => {
            const b = makeEl('models-drawer-trigger');
            elements.set('models-drawer-trigger-btn', b);
            return b;
          })();
        }
        return null;
      }
      return elements.get(id) || null;
    },
    querySelectorAll(sel) {
      if (sel === '.tenant-btn[data-env]') return tenantBtns;
      if (sel === '.outcome-filter-btn[data-outcome]') return outcomeBtns;
      return [];
    },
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
    location: loc,
    history: {
      pushState(_state, _title, url) {
        syncLocFromURL(url);
        historyStack.splice(historyIndex + 1);
        historyStack.push(loc.pathname + loc.search);
        historyIndex = historyStack.length - 1;
      },
      replaceState(_state, _title, url) {
        syncLocFromURL(url);
        historyStack[historyIndex] = loc.pathname + loc.search;
      },
    },
    addEventListener(type, fn) {
      if (!windowListeners.has(type)) windowListeners.set(type, []);
      windowListeners.get(type).push(fn);
    },
    localStorage: {
      getItem: (k) => (storage.has(k) ? storage.get(k) : null),
      setItem: (k, v) => { storage.set(k, String(v)); },
    },
    fetch: (urlPath, opts = {}) => fetch(baseUrl + urlPath, opts),
  };
  sandbox.globalThis = sandbox;

  vm.runInNewContext(appSource, sandbox, { filename: 'app.js' });
  vm.runInNewContext(modelsSource, sandbox, { filename: 'models-drawer.js' });

  return {
    api: sandbox.HatcheryCockpit,
    elements,
    tenantBtns,
    outcomeBtns,
    loc,
    storage,
    historyStack,
    getHistoryIndex: () => historyIndex,
    goBack() {
      assert.ok(historyIndex > 0, 'cannot goBack from index 0');
      historyIndex -= 1;
      syncLocFromURL(historyStack[historyIndex]);
      for (const fn of windowListeners.get('popstate') || []) {
        fn({});
      }
    },
  };
}

const wait = (ms = 40) => new Promise((r) => setTimeout(r, ms));

// 1. Default PROD floor: empty Needs You is hidden; Recently Completed auto-folded + capped at 20 + footer link.
{
  const s = bootSession('');
  await wait(80);

  assert.equal(s.elements.get('section-needs-you').hidden, true, 'Needs You must be hidden when 0 items waiting');
  assert.equal(s.elements.get('recent-fold-body').hidden, true, 'Recently Completed must be folded by default');
  assert.equal(s.elements.get('recent-fold-toggle').getAttribute('aria-expanded'), 'false');
  assert.equal(s.elements.get('count-recently-moved').textContent, '(25)');

  const recentRows = s.elements.get('list-recently-moved').innerHTML.match(/data-run-id="/g) || [];
  assert.equal(recentRows.length, 20, 'Recently Completed fold must render only top 20 items');
  assert.equal(s.elements.get('recent-showing-meta').textContent, 'Showing top 20 of 25');
  assert.equal(s.elements.get('recent-view-all-btn').textContent, 'VIEW ALL COMPLETED (25) →');
  assert.equal(s.elements.get('recent-header-all-btn').hidden, false);
  assert.equal(s.loc.search, '', 'initial default floor must keep clean URL without forcing auto-selected run');
  assert.equal(s.api.getState().selectedRunId, '', 'detail view must stay empty until a row is explicitly clicked');
  assert.match(s.elements.get('inspection-sheet-body').innerHTML, /No work item selected/);

  // Unfold and re-fold Recently Completed.
  s.elements.get('recent-fold-toggle').dispatch('click');
  assert.equal(s.elements.get('recent-fold-body').hidden, false, 'clicking fold toggle must expand Recently Completed');
  assert.equal(s.elements.get('recent-fold-toggle').getAttribute('aria-expanded'), 'true');
  s.elements.get('recent-fold-toggle').dispatch('click');
  assert.equal(s.elements.get('recent-fold-body').hidden, true, 'clicking fold toggle again must collapse Recently Completed');

  // Open dedicated All Completed view and test outcome filtering + URL persistence.
  s.elements.get('recent-view-all-btn').dispatch('click');
  assert.equal(s.api.getState().view, 'completed');
  assert.equal(s.elements.get('cockpit-shell').classList.contains('is-completed-view'), true);
  assert.equal(s.elements.get('section-completed-all').hidden, false);
  assert.equal(s.loc.search, '?view=completed');

  const allCompletedRows = s.elements.get('list-all-completed').innerHTML.match(/data-run-id="/g) || [];
  assert.equal(allCompletedRows.length, 25, 'All Completed view must show all 25 historical runs');
  assert.equal(s.elements.get('count-all-completed').textContent, '(25)');

  // Filter to FAILED (every 5th run => 5 failed runs).
  const failedBtn = s.outcomeBtns.find((b) => b.dataset.outcome === 'failed');
  failedBtn.dispatch('click');
  assert.equal(s.loc.search, '?view=completed&outcome=failed');
  const failedRows = s.elements.get('list-all-completed').innerHTML.match(/data-run-id="/g) || [];
  assert.equal(failedRows.length, 5, 'FAILED outcome filter must show 5 failed runs');

  // Collapsible right details pane: collapse, persist in storage, and re-expand on explicit row selection.
  s.elements.get('sheet-collapse-btn').dispatch('click');
  assert.equal(s.elements.get('cockpit-shell').classList.contains('is-details-collapsed'), true);
  assert.equal(s.elements.get('details-pane-toggle').getAttribute('aria-expanded'), 'false');
  assert.equal(s.elements.get('details-pane-toggle-label').textContent, 'SHOW DETAILS');
  assert.equal(s.storage.get('hatchery-cockpit-details-collapsed'), 'true');

  // Explicit row selection expands details pane and persists run= in URL.
  s.api.selectRun('run-recent-05');
  assert.equal(s.elements.get('cockpit-shell').classList.contains('is-details-collapsed'), false);
  assert.equal(s.loc.search, '?view=completed&outcome=failed&run=run-recent-05');

  // Switch to STAGING and verify Needs You unhides (staging has 1 pending proposal gate) & URL updates.
  await s.api.setEnv('staging');
  assert.equal(s.loc.search, '?env=staging&view=completed&outcome=failed');
  assert.equal(s.elements.get('section-needs-you').hidden, false, 'Needs You must appear when items wait on user');
  assert.equal(s.elements.get('count-needs-you').textContent, '(1)');

  // Open Settings -> Models while on STAGING: URL captures env=staging&view=settings&tab=models.
  s.api.setView('settings', { tab: 'models' });
  await wait(40);
  assert.equal(s.loc.search, '?env=staging&view=settings&tab=models');
  assert.equal(s.elements.get('cockpit-shell').classList.contains('is-settings-open'), true);
  assert.match(s.elements.get('models-drawer-root').innerHTML, /SAVE STAGING ROUTING/);

  // Click Brand Home button ("H | Hatchery"): closes Settings, clears selection, returns to Floor, keeps STAGING env, cleans URL.
  s.elements.get('brand-home-btn').dispatch('click', { button: 0, preventDefault() {} });
  await wait(40);
  assert.equal(s.api.getState().view, 'floor');
  assert.equal(s.api.getState().env, 'staging');
  assert.equal(s.api.getState().selectedRunId, '', 'clicking Home must clear detail selection');
  assert.match(s.elements.get('inspection-sheet-body').innerHTML, /No work item selected/);
  assert.equal(s.elements.get('cockpit-shell').classList.contains('is-settings-open'), false);
  assert.equal(s.elements.get('cockpit-shell').classList.contains('is-completed-view'), false);
  assert.equal(s.loc.search, '?env=staging');
  assert.equal(s.elements.get('brand-home-btn').getAttribute('href'), './?env=staging');

  // Browser Back (popstate) returns to Staging Settings -> Models.
  s.goBack();
  await wait(40);
  assert.equal(s.api.getState().view, 'settings');
  assert.equal(s.api.getState().env, 'staging');
  assert.equal(s.elements.get('cockpit-shell').classList.contains('is-settings-open'), true);
}

// 2. Simulated Refresh on ?env=staging&view=settings&tab=models restores exact Staging Models view + persisted collapsed details.
{
  const refreshed = bootSession('?env=staging&view=settings&tab=models', {
    'hatchery-cockpit-details-collapsed': 'true',
  });
  await wait(100);

  assert.equal(refreshed.api.getState().env, 'staging');
  assert.equal(refreshed.api.getState().view, 'settings');
  assert.equal(refreshed.elements.get('cockpit-shell').classList.contains('is-settings-open'), true, 'refresh on settings URL must auto-open Settings');
  assert.equal(refreshed.elements.get('cockpit-shell').classList.contains('is-details-collapsed'), true, 'refresh must preserve collapsed details pane');
  assert.match(refreshed.elements.get('models-drawer-root').innerHTML, /SAVE STAGING ROUTING/);
  assert.equal(refreshed.loc.search, '?env=staging&view=settings&tab=models');
}

// 3. Simulated Refresh on ?env=staging&view=completed&outcome=failed restores Completed view + FAILED filter.
{
  const refreshed = bootSession('?env=staging&view=completed&outcome=failed');
  await wait(100);

  assert.equal(refreshed.api.getState().env, 'staging');
  assert.equal(refreshed.api.getState().view, 'completed');
  assert.equal(refreshed.api.getState().completedOutcome, 'failed');
  assert.equal(refreshed.elements.get('cockpit-shell').classList.contains('is-completed-view'), true);
  assert.equal(refreshed.elements.get('section-completed-all').hidden, false);
  assert.match(refreshed.elements.get('list-all-completed').innerHTML, /SAC-951/);
}
`
