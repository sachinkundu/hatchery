package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"hatchery/cmd/hatchery-ui/web"
	"hatchery/internal/cockpit"
)

func TestMotionCSS_AllSixPrimitivesAndDiscipline(t *testing.T) {
	t.Parallel()

	raw, err := fs.ReadFile(web.Assets(), "motion.css")
	if err != nil {
		t.Fatalf("read embedded motion.css: %v", err)
	}
	css := string(raw)
	lower := strings.ToLower(css)

	requiredSnippets := []string{
		// Primitive 1: Active-only breathing
		"@keyframes instrumentBreathe",
		".breathe-live",
		`.floor-row--active[data-row-state="active"] > .row-status-bar.bar-mint`,
		`.slot-pill[data-slot-state="busy"] .slot-dot`,
		".step-active .step-active-inner",
		"opacity: 0.42;",
		"2.8s cubic-bezier(0.4, 0, 0.2, 1)",
		// Primitive 2: 3-state heartbeat cadence
		"@keyframes instrumentBreatheSlow",
		"@keyframes instrumentStalled",
		".breathe-thinking",
		".pulse-stalled",
		"4.2s ease-in-out",
		"1.2s steps(2, end)",
		`[data-heartbeat="stalled"]`,
		`[data-heartbeat-state="stalled"]`,
		// Primitive 3: Paper-tape stream entry
		"@keyframes tapeSlideIn",
		"@keyframes tapeFlash",
		".stream-entry",
		"translateY(4px)",
		"14%",
		// Primitive 4: Step completion morph & slot handoff
		"@keyframes stepCompleteMorph",
		".step-completed-morph",
		".step-check",
		"@keyframes slotHandoffBar",
		".slot-handoff",
		"240ms ease-out",
		"180ms ease-out",
		// Primitive 5: Disclosure chevron, tabular stability & cost wash
		".disclosure-chevron",
		"rotate(90deg)",
		"tabular-nums",
		"@keyframes costIncrement",
		".cost-updated",
		"--forest-text",
		"--ink",
		// Primitive 6: Accessibility & CPU discipline
		"@media (prefers-reduced-motion: reduce)",
		"animation: none !important;",
		"transition: none !important;",
	}
	for _, snippet := range requiredSnippets {
		if !strings.Contains(css, snippet) {
			t.Errorf("motion.css missing required primitive snippet %q", snippet)
		}
	}

	// Non-executing rows and idle slots must explicitly remain still.
	stillSelectors := []string{
		".needs-row .row-status-bar",
		".floor-row--failed .row-status-bar",
		".floor-row--queued .row-status-bar",
		".floor-row--recent .row-status-bar",
		`.slot-pill[data-slot-state="idle"] .slot-dot`,
	}
	for _, sel := range stillSelectors {
		if !strings.Contains(css, sel) {
			t.Errorf("motion.css should explicitly keep %q non-animated", sel)
		}
	}

	// Zero box-shadow anywhere in motion.css.
	if strings.Contains(lower, "box-shadow") {
		t.Error("motion.css must not use or animate box-shadow")
	}

	// Zero external URLs in motion.css.
	for _, forbidden := range []string{"https://", "http://"} {
		if strings.Contains(lower, forbidden) {
			t.Errorf("motion.css must not reference external URL %q", forbidden)
		}
	}

	// Zero width/height animations inside @keyframes blocks.
	keyframeBlockRe := regexp.MustCompile(`(?s)@keyframes\s+[^{]+\{(?:[^{}]*\{[^{}]*\})*[^{}]*\}`)
	layoutPropRe := regexp.MustCompile(`(?i)\b(width|height)\s*:`)
	for _, block := range keyframeBlockRe.FindAllString(css, -1) {
		if layoutPropRe.MatchString(block) {
			t.Errorf("keyframe block must not animate width or height:\n%s", block)
		}
	}
}

func TestStreamMotionJS_SyntaxAndContracts(t *testing.T) {
	t.Parallel()

	raw, err := fs.ReadFile(web.Assets(), "stream-motion.js")
	if err != nil {
		t.Fatalf("read embedded stream-motion.js: %v", err)
	}
	js := string(raw)
	lower := strings.ToLower(js)

	requiredContracts := []string{
		"registerStreamModule",
		"/api/v1/stream/floor",
		"/api/v1/stream/runs/",
		"appendLiveActivity",
		"updateRunDetail",
		"getActiveRunDetail",
		"beforeunload",
		"EventSource",
		"slot-handoff",
		"step-completed-morph",
		"breathe-live",
		"breathe-thinking",
		"pulse-stalled",
		"classifyHeartbeat",
		"computeBackoffMs",
		"createCursorTracker",
		"detectSlotHandoffs",
	}
	for _, token := range requiredContracts {
		if !strings.Contains(js, token) {
			t.Errorf("stream-motion.js missing required contract %q", token)
		}
	}

	for _, forbidden := range []string{"https://", "http://"} {
		if strings.Contains(lower, forbidden) {
			t.Errorf("stream-motion.js must not reference external URL %q", forbidden)
		}
	}

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed in PATH; skipping JS syntax check")
	}
	jsPath := filepath.Join("web", "assets", "stream-motion.js")
	out, runErr := exec.Command(nodeBin, "--check", jsPath).CombinedOutput()
	if runErr != nil {
		t.Fatalf("node --check %s failed: %v\n%s", jsPath, runErr, string(out))
	}
}

func TestStreamMotionJS_NodeUnitSuite(t *testing.T) {
	t.Parallel()

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed in PATH; skipping stream-motion.js unit tests")
	}

	jsPath, err := filepath.Abs(filepath.Join("web", "assets", "stream-motion.js"))
	if err != nil {
		t.Fatalf("resolve absolute path: %v", err)
	}

	script := `
const assert = require('node:assert/strict');
const modPath = process.argv[1];
const m = require(modPath);

// 1. Heartbeat cadence classifier (<15s live, 15s-60s thinking, >=60s or disconnected stalled)
assert.equal(m.classifyHeartbeat(0), 'live');
assert.equal(m.classifyHeartbeat(1.8), 'live');
assert.equal(m.classifyHeartbeat(14.9), 'live');
assert.equal(m.classifyHeartbeat(15), 'thinking');
assert.equal(m.classifyHeartbeat(34), 'thinking');
assert.equal(m.classifyHeartbeat(59.9), 'thinking');
assert.equal(m.classifyHeartbeat(60), 'stalled');
assert.equal(m.classifyHeartbeat(68), 'stalled');
assert.equal(m.classifyHeartbeat(3, { sseConnected: false }), 'stalled');
assert.equal(m.classifyHeartbeat(3, { vmHealthy: false }), 'stalled');
assert.equal(m.classifyHeartbeat(3, { queued: true }), 'queued');
assert.equal(m.classifyHeartbeat(95, { idle: true }), 'idle');

// 2. Heartbeat labels
assert.equal(m.formatHeartbeatLabel('live', 1.8), 'LIVE · 1.8S AGO');
assert.equal(m.formatHeartbeatLabel('thinking', 34), 'THINKING · 34S');
assert.equal(m.formatHeartbeatLabel('stalled', 68), 'STALLED · 68S');
assert.equal(m.formatHeartbeatLabel('idle', 0), 'IDLE');

// 2b. Action-aware heartbeat classifier & labels
assert.equal(m.classifyHeartbeat(240, { actionKind: 'ci_wait' }), 'thinking');
assert.equal(m.classifyHeartbeat(5, { preferredState: 'thinking', actionKind: 'llm_thinking' }), 'thinking');
assert.equal(m.classifyHeartbeat(25, { preferredState: 'live', actionKind: 'tool_command' }), 'live');
assert.equal(m.classifyHeartbeat(65, { preferredState: 'live', actionKind: 'tool_command' }), 'stalled');
assert.equal(m.formatHeartbeatLabel('live', 4, 'Running demo', 134), 'RUNNING DEMO · 2M 14S');
assert.equal(m.formatHeartbeatLabel('thinking', 5, 'LLM thinking', 45), 'LLM THINKING · 45S');
assert.equal(m.formatHeartbeatLabel('stalled', 68, 'Running demo', 134), 'STALLED · 68S');
assert.equal(m.formatFloorHeartbeatLabel('live', 4, 'Running demo', 134), 'RUNNING DEMO 2m 14s');
assert.equal(m.formatFloorHeartbeatLabel('thinking', 240, 'Waiting on CI', 240), 'WAITING ON CI 4m');

// 3. Exponential backoff (500ms -> 8000ms cap)
assert.deepEqual(
  [0, 1, 2, 3, 4, 5, 6].map((n) => m.computeBackoffMs(n)),
  [500, 1000, 2000, 4000, 8000, 8000, 8000]
);

// 4. Cursor tracking (numeric & opaque)
const tracker = m.createCursorTracker();
assert.equal(tracker.get('prod:run-1'), '');
tracker.seedFromDetail('prod:run-1', { latest_cursor: '3' });
assert.equal(tracker.get('prod:run-1'), '3');
assert.equal(tracker.isSeen('prod:run-1', '2'), true);
assert.equal(tracker.isSeen('prod:run-1', '3'), true);
assert.equal(tracker.isSeen('prod:run-1', '4'), false);
assert.deepEqual(tracker.observe('prod:run-1', '4'), { advanced: true, cursor: '4' });
assert.deepEqual(tracker.observe('prod:run-1', '10'), { advanced: true, cursor: '10' });
assert.deepEqual(tracker.observe('prod:run-1', '9'), { advanced: false, cursor: '10' });
assert.deepEqual(tracker.observe('prod:run-2', 'opaque-a'), { advanced: true, cursor: 'opaque-a' });
assert.deepEqual(tracker.observe('prod:run-2', 'opaque-a'), { advanced: false, cursor: 'opaque-a' });
assert.deepEqual(tracker.observe('prod:run-2', 'opaque-b'), { advanced: true, cursor: 'opaque-b' });

// 5. Slot handoff detection (queued -> active)
const prevFloor = {
  needs_you: [{ run_id: 'r-needs' }],
  active_and_queued: [
    { run_id: 'r-active', row_state: 'active' },
    { run_id: 'r-q1', row_state: 'queued', queue_position: 1 },
    { run_id: 'r-q2', row_state: 'queued', queue_position: 2 },
  ],
  recently_moved: [{ run_id: 'r-done' }],
};
const nextFloor = {
  needs_you: [{ run_id: 'r-needs' }],
  active_and_queued: [
    { run_id: 'r-active', row_state: 'active' },
    { run_id: 'r-q1', row_state: 'active' },
    { run_id: 'r-q2', row_state: 'queued', queue_position: 1 },
  ],
  recently_moved: [{ run_id: 'r-done' }],
};
const handoffs = m.detectSlotHandoffs(
  m.extractFloorRowStates(prevFloor),
  m.extractFloorRowStates(nextFloor)
);
assert.deepEqual(handoffs, ['r-q1']);

// 6. URL builders
assert.equal(m.buildFloorStreamURL('prod', '', ''), '/api/v1/stream/floor?env=prod');
assert.equal(
  m.buildFloorStreamURL('staging', 'polestr', 'SAC-450'),
  '/api/v1/stream/floor?env=staging&project=polestr&q=SAC-450'
);
assert.equal(
  m.buildRunStreamURL('demo-prod-sac-345', 'prod', '7'),
  '/api/v1/stream/runs/demo-prod-sac-345?env=prod&cursor=7'
);

// 7. Envelope patching (immutable cost wash + step completion morph)
const origDetail = {
  run_id: 'demo-prod-sac-345',
  active_phase: 'design',
  total_cost_usd: 0.38,
  total_tokens: 142000,
  total_tokens_label: '142K TOK',
  phases: [
    {
      key: 'design',
      label: 'Design',
      status: 'active',
      steps: [
        { id: 'design-adversary-2', title: 'Adversary Review', state: 'active', cost_usd: 0.03 },
      ],
    },
    { key: 'specs', label: 'Specs', status: 'pending', steps: [] },
  ],
};
const costRes = m.applyEnvelopeToDetail(
  origDetail,
  {
    type: 'cost_update',
    phase: 'design',
    cost_update: { phase: 'design', step_id: 'design-adversary-2', step_cost_usd: 0.05, total_cost_usd: 0.40, total_tokens: 150000 },
  },
  '8'
);
assert.equal(costRes.costIncreased, true);
assert.equal(origDetail.total_cost_usd, 0.38, 'must not mutate original detail in place');
assert.equal(costRes.detail.total_cost_usd, 0.40);
assert.equal(costRes.detail.total_tokens_label, '150K TOK');
assert.equal(costRes.detail.latest_cursor, '8');

const stepRes = m.applyEnvelopeToDetail(
  costRes.detail,
  {
    type: 'ledger_step',
    phase: 'design',
    ledger_step: { phase: 'design', step_id: 'design-adversary-2', title: 'Adversary Review', state: 'done', duration_seconds: 95 },
  },
  '9'
);
assert.deepEqual(stepRes.completedStepIds, ['design-adversary-2']);
assert.equal(stepRes.detail.phases[0].steps[0].state, 'done');

const phaseRes = m.applyEnvelopeToDetail(
  stepRes.detail,
  {
    type: 'phase_transition',
    phase: 'specs',
    phase_transition: { phase: 'specs', state: 'active' },
  },
  '10'
);
assert.equal(phaseRes.detail.active_phase, 'specs');
assert.equal(phaseRes.detail.phases[1].status, 'active');

// 7b. Multi-sandbox step cost rollup when total_cost_usd is 0 or omitted
const multiStepDetail = {
  run_id: 'run-multi-sandbox',
  active_phase: 'proposal',
  total_cost_usd: 0,
  total_tokens: 0,
  total_tokens_label: '0 TOK',
  phases: [
    { key: 'proposal', label: 'Proposal', status: 'done', steps: [] },
    { key: 'design', label: 'Design', status: 'active', steps: [] },
  ],
};
const rollupStep1 = m.applyEnvelopeToDetail(
  multiStepDetail,
  {
    type: 'ledger_step',
    phase: 'proposal',
    ledger_step: { phase: 'proposal', step_id: 'prop-1', title: 'Proposal', state: 'done', cost_usd: 0.14 },
  },
  '20'
);
assert.equal(rollupStep1.changed, true);
assert.equal(rollupStep1.costIncreased, true);
assert.equal(rollupStep1.detail.total_cost_usd, 0.14);

const rollupStep2 = m.applyEnvelopeToDetail(
  rollupStep1.detail,
  {
    type: 'ledger_step',
    phase: 'design',
    ledger_step: { phase: 'design', step_id: 'des-1', title: 'Design', state: 'active', cost_usd: 0 },
  },
  '21'
);
assert.equal(rollupStep2.costIncreased, false);
assert.equal(rollupStep2.detail.total_cost_usd, 0.14);

const rollupCost2 = m.applyEnvelopeToDetail(
  rollupStep2.detail,
  {
    type: 'cost_update',
    phase: 'design',
    cost_update: { phase: 'design', step_id: 'des-1', step_cost_usd: 0.25, total_cost_usd: 0, total_tokens: 48000 },
  },
  '22'
);
assert.equal(rollupCost2.changed, true);
assert.equal(rollupCost2.costIncreased, true);
assert.equal(rollupCost2.detail.total_cost_usd, 0.39);
assert.equal(m.sumPhaseStepCosts(rollupCost2.detail.phases), 0.39);

const rollupAdv = m.applyEnvelopeToDetail(
  rollupCost2.detail,
  {
    type: 'adversary_findings',
    phase: 'design',
    adversary_findings: { phase: 'design', step_id: 'des-adv', model: 'melious/glm-5.3', cost_usd: 0.08, summary: 'Clean' },
  },
  '23'
);
assert.equal(rollupAdv.changed, true);
assert.equal(rollupAdv.costIncreased, true);
assert.equal(rollupAdv.detail.total_cost_usd, 0.47);

// 7c. Waiting PR gate transition updates artifacts, run_state, heartbeat, and gate step
const gateStartDetail = {
  run_id: 'run-prop-gate',
  run_state: 'active',
  heartbeat_state: 'live',
  heartbeat_age_seconds: 3,
  active_phase: 'proposal',
  artifacts: [
    { kind: 'linear', label: 'Linear', available: true },
    { kind: 'proposal', label: 'Proposal —', available: false },
  ],
  phases: [
    { key: 'proposal', label: 'PROPOSAL', status: 'active', steps: [{ id: 'propose', title: 'Draft proposal', state: 'done' }] },
  ],
};
const prLink = 'https:' + '//forgejo.example.com/sachin/polestr/pulls/17';
const waitRes = m.applyEnvelopeToDetail(
  gateStartDetail,
  {
    type: 'phase_transition',
    phase: 'proposal',
    phase_transition: { phase: 'proposal', state: 'waiting', status: 'Awaiting Proposal Approval', pr_number: 17, pr_url: prLink },
  },
  '30'
);
assert.equal(waitRes.detail.run_state, 'needs_you');
assert.equal(waitRes.detail.heartbeat_state, 'idle');
assert.equal(waitRes.detail.artifacts[1].available, true);
assert.equal(waitRes.detail.artifacts[1].label, 'Proposal #17');
assert.equal(waitRes.detail.artifacts[1].url, prLink);
assert.equal(waitRes.detail.phases[0].steps[1].id, 'gate-wait-proposal');
assert.equal(waitRes.detail.phases[0].steps[1].state, 'pending');

const ledgerResumeRes = m.applyEnvelopeToDetail(
  waitRes.detail,
  {
    type: 'ledger_step',
    phase: 'proposal',
    ledger_step: { phase: 'proposal', step_id: 'propose', title: 'Draft proposal', state: 'running' },
  },
  '30b'
);
assert.equal(ledgerResumeRes.detail.run_state, 'active');
assert.equal(ledgerResumeRes.detail.phases[0].steps.length, 1);
assert.equal(ledgerResumeRes.detail.phases[0].steps[0].state, 'active');

const resumeRes = m.applyEnvelopeToDetail(
  waitRes.detail,
  {
    type: 'phase_transition',
    phase: 'proposal',
    phase_transition: { phase: 'proposal', state: 'running', status: 'Revising proposal.md' },
  },
  '31'
);
assert.equal(resumeRes.detail.run_state, 'active');
assert.equal(resumeRes.detail.phases[0].steps.length, 1);

// 7d. Live SSE build phase prunes synthesized placeholders, promotes prior phases, and preserves streamed shared-title steps
const buildPendingDetail = {
  run_id: 'run-build-live',
  run_state: 'active',
  active_phase: 'specs',
  total_cost_usd: 0,
  total_tokens: 0,
  total_tokens_label: '0 TOK',
  phases: [
    { key: 'proposal', label: 'PROPOSAL', status: 'done', steps: [] },
    { key: 'design', label: 'DESIGN', status: 'done', steps: [] },
    { key: 'specs', label: 'SPECS', status: 'active', steps: [] },
    {
      key: 'build',
      label: 'BUILD',
      status: 'pending',
      steps: [
        { id: 'open-wip-pr', title: 'Open WIP Draft PR', state: 'pending' },
        { id: 'apply-change', title: 'Implement changes', state: 'pending' },
        { id: 'ci-and-fix', title: 'Verify CI', state: 'pending' },
        { id: 'code-review', title: 'Adversary code review', state: 'pending' },
      ],
    },
    {
      key: 'final_pr',
      label: 'FINAL PR',
      status: 'pending',
      steps: [{ id: 'pr-review', title: 'Final PR review', state: 'pending' }],
    },
  ],
};

const implStart = m.applyEnvelopeToDetail(
  buildPendingDetail,
  {
    type: 'ledger_step',
    phase: 'build',
    ledger_step: {
      phase: 'build',
      step_id: 'implement',
      title: 'Implement change',
      state: 'running',
      model: 'gemini-4-hydrogen-high',
    },
  },
  '40'
);
assert.equal(implStart.detail.active_phase, 'build');
assert.equal(implStart.detail.phases[2].status, 'done', 'prior specs phase promoted to done');
assert.equal(implStart.detail.phases[3].status, 'active');
assert.deepEqual(
  implStart.detail.phases[3].steps.map((s) => [s.id, s.title, s.state]),
  [['implement', 'Implement change', 'active']]
);

const reviewStart = m.applyEnvelopeToDetail(
  implStart.detail,
  {
    type: 'ledger_step',
    phase: 'build',
    ledger_step: {
      phase: 'build',
      step_id: 'code-review',
      title: 'Adversary code review',
      state: 'running',
      model: 'melious/glm-5.3',
    },
  },
  '41'
);
const demoStart = m.applyEnvelopeToDetail(
  reviewStart.detail,
  {
    type: 'ledger_step',
    phase: 'build',
    ledger_step: {
      phase: 'build',
      step_id: 'demo-run',
      title: 'Replay visual demo',
      state: 'running',
    },
  },
  '42'
);
assert.deepEqual(
  demoStart.detail.phases[3].steps.map((s) => s.title),
  ['Implement change', 'Adversary code review', 'Replay visual demo'],
  'active streamed Adversary code review must not be pruned by later steps'
);

const finalWait = m.applyEnvelopeToDetail(
  demoStart.detail,
  {
    type: 'phase_transition',
    phase: 'final_pr',
    phase_transition: { phase: 'final_pr', state: 'waiting', status: 'Awaiting Final PR Approval', pr_number: 42 },
  },
  '43'
);
assert.equal(finalWait.detail.phases[3].status, 'done');
assert.deepEqual(
  finalWait.detail.phases[4].steps.map((s) => [s.id, s.title, s.state]),
  [['gate-wait-final_pr', 'Awaiting Final PR Approval', 'pending']],
  'waiting transition must prune Final PR review placeholder'
);

// 7e. Opened WIP Draft PR (completed) stays intact while completed Implemented changes wrapper is replaced
const buildReloadDetail = {
  run_id: 'run-build-reload',
  run_state: 'active',
  active_phase: 'build',
  phases: [
    {
      key: 'build',
      label: 'BUILD',
      status: 'active',
      steps: [
        { id: 't-wip', title: 'Opened WIP Draft PR', state: 'done' },
        { id: 't-apply', title: 'Implemented changes', state: 'done' },
      ],
    },
  ],
};
const reloadImpl = m.applyEnvelopeToDetail(
  buildReloadDetail,
  {
    type: 'ledger_step',
    phase: 'build',
    ledger_step: {
      phase: 'build',
      step_id: 'implement',
      title: 'Implement change',
      state: 'done',
      cost_usd: 0.4,
    },
  },
  '50'
);
assert.deepEqual(
  reloadImpl.detail.phases[0].steps.map((s) => s.title),
  ['Opened WIP Draft PR', 'Implement change']
);

// 8. Live SSE wiring, cursor reconnect & clean teardown using mock EventSource
delete require.cache[require.resolve(modPath)];
const openedSockets = [];
class MockEventSource {
  constructor(url) {
    this.url = url;
    this.closed = false;
    this.listeners = new Map();
    openedSockets.push(this);
  }
  addEventListener(name, fn) {
    if (!this.listeners.has(name)) {
      this.listeners.set(name, []);
    }
    this.listeners.get(name).push(fn);
  }
  emit(name, ev) {
    for (const fn of this.listeners.get(name) || []) {
      fn(ev);
    }
  }
  close() {
    this.closed = true;
  }
}

let registeredMod = null;
const appendedEntries = [];
const updatedDetails = [];
let activeDetail = {
  run_id: 'run-live-1',
  env: 'prod',
  active_phase: 'design',
  heartbeat_state: 'live',
  heartbeat_age_seconds: 2,
  total_cost_usd: 0.38,
  total_tokens: 142000,
  latest_cursor: '3',
  phases: [{ key: 'design', label: 'Design', status: 'active', steps: [] }],
  live_activity: [],
};

globalThis.EventSource = MockEventSource;
globalThis.HatcheryCockpit = {
  getState: () => ({ env: 'prod', project: '', query: '', selectedRunId: 'run-live-1', floor: null }),
  onStateChange: () => () => {},
  renderFloor: () => {},
  appendLiveActivity: (entry) => {
    appendedEntries.push(entry);
    return true;
  },
  updateRunDetail: (d) => {
    activeDetail = d;
    updatedDetails.push(d);
    return true;
  },
  getActiveRunDetail: () => activeDetail,
  registerStreamModule: (mod) => {
    registeredMod = mod;
    mod.init(globalThis.HatcheryCockpit);
  },
};

const scheduledTimers = [];
const origSetTimeout = globalThis.setTimeout;
const origClearTimeout = globalThis.clearTimeout;
const origSetInterval = globalThis.setInterval;
const origClearInterval = globalThis.clearInterval;
globalThis.setTimeout = (fn, delay) => {
  const rec = { fn, delay, cleared: false };
  scheduledTimers.push(rec);
  return rec;
};
globalThis.clearTimeout = (rec) => {
  if (rec) rec.cleared = true;
};
globalThis.setInterval = () => ({ id: 'tick' });
globalThis.clearInterval = () => {};

require(modPath);
assert.ok(registeredMod, 'module should register via HatcheryCockpit.registerStreamModule');
assert.equal(openedSockets.length, 2);
assert.equal(openedSockets[0].url, '/api/v1/stream/floor?env=prod');
assert.equal(openedSockets[1].url, '/api/v1/stream/runs/run-live-1?env=prod&cursor=3');

// Duplicate replay cursor <= 3 is ignored; cursor 4 is applied.
openedSockets[1].emit('cockpit', {
  lastEventId: '3',
  data: JSON.stringify({ type: 'activity', activity: { kind: 'FOCUS', summary: 'duplicate' } }),
});
assert.equal(appendedEntries.length, 0);

openedSockets[1].emit('cockpit', {
  lastEventId: '4',
  data: JSON.stringify({ type: 'activity', activity: { kind: 'VERIFY', summary: 'make check', exit_code: 0 } }),
});
assert.equal(appendedEntries.length, 1);
assert.equal(appendedEntries[0].kind, 'VERIFY');

// Error triggers immediate close and backoff reconnect carrying cursor=4.
openedSockets[1].emit('error', {});
assert.equal(openedSockets[1].closed, true);
const reconnectTimer = scheduledTimers.find((t) => !t.cleared && t.delay === 500);
assert.ok(reconnectTimer, 'first reconnect should schedule after 500ms backoff');
reconnectTimer.fn();
assert.equal(openedSockets.length, 3);
assert.equal(openedSockets[2].url, '/api/v1/stream/runs/run-live-1?env=prod&cursor=4');

// Switching run immediately closes previous run EventSource.
registeredMod.onSelectRun('run-live-2', { env: 'prod' });
assert.equal(openedSockets[2].closed, true);
assert.equal(openedSockets[3].url, '/api/v1/stream/runs/run-live-2?env=prod');

// Switching env closes both floor and run EventSources and opens staging floor stream.
registeredMod.onEnvChange('staging');
assert.equal(openedSockets[0].closed, true);
assert.equal(openedSockets[3].closed, true);
assert.equal(openedSockets[4].url, '/api/v1/stream/floor?env=staging');

// Teardown closes all remaining sockets.
registeredMod.teardown();
assert.equal(openedSockets[4].closed, true);

// 9. Queued run does NOT open run SSE until a queued -> active floor snapshot arrives.
const queuedSocketsBefore = openedSockets.length;
let selectedIdForQueueTest = 'run-queued-1';
const queueFloorInitial = {
  needs_you: [],
  active_and_queued: [
    { run_id: 'run-active-0', row_state: 'active', heartbeat_state: 'live', heartbeat_age_seconds: 1 },
    { run_id: 'run-queued-1', row_state: 'queued', queue_position: 1 },
  ],
  recently_moved: [],
};
const queueCockpit = {
  getState: () => ({ env: 'prod', project: '', query: '', selectedRunId: selectedIdForQueueTest, floor: queueFloorInitial }),
  onStateChange: () => () => {},
  renderFloor: () => {},
  appendLiveActivity: () => true,
  updateRunDetail: () => true,
  getActiveRunDetail: () => ({ run_id: selectedIdForQueueTest, run_state: 'queued', latest_cursor: '' }),
};
registeredMod.init(queueCockpit);
// Only the floor stream should be opened; zero run stream for queued run-queued-1.
assert.equal(openedSockets.length, queuedSocketsBefore + 1);
assert.equal(openedSockets[queuedSocketsBefore].url, '/api/v1/stream/floor?env=prod');

// Explicitly selecting the queued run again still opens zero run EventSource.
registeredMod.onSelectRun('run-queued-1', { env: 'prod' });
assert.equal(openedSockets.length, queuedSocketsBefore + 1);

// Once a floor snapshot promotes run-queued-1 from queued -> active, its run SSE opens automatically.
const queueFloorPromoted = {
  needs_you: [],
  active_and_queued: [
    { run_id: 'run-queued-1', row_state: 'active', heartbeat_state: 'live', heartbeat_age_seconds: 0 },
  ],
  recently_moved: [],
};
registeredMod.onFloorUpdate(queueFloorPromoted);
assert.equal(openedSockets.length, queuedSocketsBefore + 2);
assert.equal(openedSockets[queuedSocketsBefore + 1].url, '/api/v1/stream/runs/run-queued-1?env=prod');

registeredMod.teardown();
assert.equal(openedSockets[queuedSocketsBefore].closed, true);
assert.equal(openedSockets[queuedSocketsBefore + 1].closed, true);

globalThis.setTimeout = origSetTimeout;
globalThis.clearTimeout = origClearTimeout;
globalThis.setInterval = origSetInterval;
globalThis.clearInterval = origClearInterval;
console.log('stream-motion unit suite passed');
`

	cmd := exec.Command(nodeBin, "-e", script, jsPath)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("node unit suite failed: %v\n%s", runErr, string(out))
	}
}

func TestDemoSSEIntegration_FloorAndRunCursorReplayAndDisconnect(t *testing.T) {
	t.Parallel()

	demo, err := newDemoBackend("", 40*time.Millisecond)
	if err != nil {
		t.Fatalf("newDemoBackend: %v", err)
	}
	defer demo.cleanup()

	srv := newCockpitServer(cockpitServerOptions{
		Store:             demo.store,
		Streams:           demo.streams,
		Auth:              newAuthenticator(nil, nil, true, false),
		ModelsFile:        demo.modelsFile,
		FloorPollInterval: 50 * time.Millisecond,
		HeartbeatInterval: 80 * time.Millisecond,
	})
	ts := httptest.NewServer(srv.handler())
	defer ts.Close()

	// 1. Verify /api/v1/stream/floor delivers floor snapshots + heartbeats and disconnects cleanly.
	floorCtx, cancelFloor := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelFloor()

	floorReq, err := http.NewRequestWithContext(floorCtx, http.MethodGet, ts.URL+"/api/v1/stream/floor?env=prod", nil)
	if err != nil {
		t.Fatalf("create floor stream request: %v", err)
	}
	floorResp, err := ts.Client().Do(floorReq)
	if err != nil {
		t.Fatalf("connect floor stream: %v", err)
	}
	defer func() { _ = floorResp.Body.Close() }()

	if floorResp.StatusCode != http.StatusOK {
		t.Fatalf("floor stream status = %d, want 200", floorResp.StatusCode)
	}
	if ct := floorResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("floor stream content-type = %q, want text/event-stream", ct)
	}

	floorReader := bufio.NewReader(floorResp.Body)
	var sawFloor, sawFloorHeartbeat bool
	for range 10 {
		frame := readNextSSEFrame(t, floorReader)
		if frame.event == "floor" {
			var snap cockpit.FloorResponse
			if err := json.Unmarshal([]byte(frame.data), &snap); err != nil {
				t.Fatalf("unmarshal floor snapshot: %v", err)
			}
			if snap.Env != cockpit.EnvProd || len(snap.ActiveQueued) == 0 {
				t.Fatalf("unexpected floor snapshot: env=%q active_and_queued=%d", snap.Env, len(snap.ActiveQueued))
			}
			sawFloor = true
		}
		if frame.event == "heartbeat" {
			sawFloorHeartbeat = true
		}
		if sawFloor && sawFloorHeartbeat {
			break
		}
	}
	if !sawFloor || !sawFloorHeartbeat {
		t.Fatalf("floor stream missing events: sawFloor=%v sawHeartbeat=%v", sawFloor, sawFloorHeartbeat)
	}
	cancelFloor()
	_, _ = io.Copy(io.Discard, floorResp.Body)

	// 2. Verify /api/v1/stream/runs/{id}?cursor=2 replays cursor 3 and streams live cursor 4.
	runCtx1, cancelRun1 := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelRun1()

	runURL := ts.URL + "/api/v1/stream/runs/" + demoRunSAC345 + "?env=prod&cursor=2"
	runReq1, err := http.NewRequestWithContext(runCtx1, http.MethodGet, runURL, nil)
	if err != nil {
		t.Fatalf("create run stream request: %v", err)
	}
	runResp1, err := ts.Client().Do(runReq1)
	if err != nil {
		t.Fatalf("connect run stream: %v", err)
	}
	defer func() { _ = runResp1.Body.Close() }()

	if runResp1.StatusCode != http.StatusOK {
		t.Fatalf("run stream status = %d, want 200", runResp1.StatusCode)
	}

	runReader1 := bufio.NewReader(runResp1.Body)
	var gotCursors []int
	for len(gotCursors) < 2 {
		frame := readNextSSEFrame(t, runReader1)
		if frame.event != "cockpit" {
			continue
		}
		var env cockpit.StreamEnvelope
		if err := json.Unmarshal([]byte(frame.data), &env); err != nil {
			t.Fatalf("unmarshal cockpit envelope: %v", err)
		}
		seq, convErr := strconv.Atoi(frame.id)
		if convErr != nil {
			t.Fatalf("non-integer demo cursor id %q: %v", frame.id, convErr)
		}
		gotCursors = append(gotCursors, seq)
	}
	if gotCursors[0] != 3 {
		t.Fatalf("first replayed cursor after ?cursor=2 = %d, want 3", gotCursors[0])
	}
	if gotCursors[1] <= 3 {
		t.Fatalf("second live cursor = %d, want > 3", gotCursors[1])
	}
	lastSeen := gotCursors[1]
	cancelRun1()
	_, _ = io.Copy(io.Discard, runResp1.Body)

	// 3. Verify reconnect with Last-Event-ID header resumes strictly after lastSeen.
	runCtx2, cancelRun2 := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelRun2()

	reconnectURL := ts.URL + "/api/v1/stream/runs/" + demoRunSAC345 + "?env=prod"
	runReq2, err := http.NewRequestWithContext(runCtx2, http.MethodGet, reconnectURL, nil)
	if err != nil {
		t.Fatalf("create reconnect request: %v", err)
	}
	runReq2.Header.Set("Last-Event-ID", strconv.Itoa(lastSeen))

	runResp2, err := ts.Client().Do(runReq2)
	if err != nil {
		t.Fatalf("reconnect run stream: %v", err)
	}
	defer func() { _ = runResp2.Body.Close() }()

	runReader2 := bufio.NewReader(runResp2.Body)
	var resumedSeq int
	for range 10 {
		frame := readNextSSEFrame(t, runReader2)
		if frame.event != "cockpit" {
			continue
		}
		seq, convErr := strconv.Atoi(frame.id)
		if convErr != nil {
			t.Fatalf("parse resumed cursor %q: %v", frame.id, convErr)
		}
		resumedSeq = seq
		break
	}
	if resumedSeq <= lastSeen {
		t.Fatalf("resumed cursor via Last-Event-ID=%d was %d, want > %d", lastSeen, resumedSeq, lastSeen)
	}
	cancelRun2()
	_, _ = io.Copy(io.Discard, runResp2.Body)
}
