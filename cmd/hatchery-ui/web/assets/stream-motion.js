/* Hatchery Factory Cockpit — Live SSE Wiring & Technical Instrument Motion (SAC-430) */
(() => {
  'use strict';

  const HEARTBEAT_THINKING_SECONDS = 15;
  const HEARTBEAT_STALLED_SECONDS = 60;
  const BACKOFF_BASE_MS = 500;
  const BACKOFF_MAX_MS = 8000;
  const TICK_INTERVAL_MS = 1000;
  const HANDOFF_DURATION_MS = 320;
  const MAX_SEEN_CURSORS = 256;
  const MAX_BUFFERED_ENVELOPES = 50;

  /* ------------------------------------------------------------------------
   * Pure Helpers (exported for deterministic Node unit tests)
   * ------------------------------------------------------------------------ */

  function classifyHeartbeat(ageSeconds, options) {
    const opts = options && typeof options === 'object' ? options : {};
    if (opts.queued === true) {
      return 'queued';
    }
    if (opts.idle === true) {
      return 'idle';
    }
    const vmHealthy = opts.vmHealthy !== false;
    const sseConnected = opts.sseConnected !== false;
    if (!vmHealthy || !sseConnected) {
      return 'stalled';
    }
    const actionKind = String(opts.actionKind || '').toLowerCase();
    if (actionKind === 'ci_wait') {
      return 'thinking';
    }
    const age = Number(ageSeconds);
    if (!Number.isFinite(age) || age < 0) {
      return opts.preferredState === 'thinking' ? 'thinking' : 'live';
    }
    if (age >= HEARTBEAT_STALLED_SECONDS) {
      return 'stalled';
    }
    if (opts.preferredState === 'thinking') {
      return 'thinking';
    }
    if (opts.preferredState === 'live' && actionKind && actionKind !== 'llm_thinking') {
      return 'live';
    }
    if (age >= HEARTBEAT_THINKING_SECONDS) {
      return 'thinking';
    }
    return 'live';
  }

  function formatAgeToken(ageSeconds) {
    const num = Number(ageSeconds);
    if (!Number.isFinite(num) || num < 0) {
      return '';
    }
    if (num < 10 && Math.abs(num - Math.round(num)) >= 0.05) {
      return `${num.toFixed(1)}S`;
    }
    return `${Math.floor(num)}S`;
  }

  function formatActionAgeToken(ageSeconds) {
    const num = Number(ageSeconds);
    if (!Number.isFinite(num) || num < 0) {
      return '';
    }
    const total = Math.floor(num);
    if (total < 60) {
      return `${total}S`;
    }
    const mins = Math.floor(total / 60);
    const secs = total % 60;
    if (mins < 60) {
      return secs > 0 ? `${mins}M ${secs}S` : `${mins}M`;
    }
    const hrs = Math.floor(mins / 60);
    const remMins = mins % 60;
    return remMins > 0 ? `${hrs}H ${remMins}M` : `${hrs}H`;
  }

  function formatHeartbeatLabel(state, ageSeconds, action, actionSeconds) {
    const normalized = String(state || 'idle').toLowerCase();
    const cleanAction = String(action || '').trim();
    if (cleanAction && (normalized === 'live' || normalized === 'thinking')) {
      const actionToken = formatActionAgeToken(actionSeconds ?? ageSeconds);
      return actionToken ? `${cleanAction.toUpperCase()} · ${actionToken}` : cleanAction.toUpperCase();
    }
    const token = formatAgeToken(ageSeconds);
    if (normalized === 'live') {
      return token ? `LIVE · ${token} AGO` : 'LIVE';
    }
    if (normalized === 'thinking') {
      return token ? `THINKING · ${token}` : 'THINKING';
    }
    if (normalized === 'stalled') {
      return token ? `STALLED · ${token}` : 'STALLED';
    }
    if (normalized === 'queued') {
      return 'QUEUED';
    }
    return 'IDLE';
  }

  function formatFloorHeartbeatLabel(state, ageSeconds, action, actionSeconds) {
    const normalized = String(state || 'live').toLowerCase();
    const cleanAction = String(action || '').trim();
    if (cleanAction && (normalized === 'live' || normalized === 'thinking')) {
      const actionToken = formatActionAgeToken(actionSeconds ?? ageSeconds).toLowerCase();
      return actionToken ? `${cleanAction.toUpperCase()} ${actionToken}` : cleanAction.toUpperCase();
    }
    const token = formatAgeToken(ageSeconds).toLowerCase();
    if (normalized === 'stalled') {
      return token ? `STALLED ${token}` : 'STALLED';
    }
    if (normalized === 'thinking') {
      return token ? `THINKING ${token}` : 'THINKING';
    }
    return token ? `LIVE ${token}` : 'LIVE';
  }

  function heartbeatPresentation(state) {
    const normalized = String(state || 'idle').toLowerCase();
    if (normalized === 'live') {
      return { state: 'live', dotClass: 'dot-mint breathe-live' };
    }
    if (normalized === 'thinking') {
      return { state: 'thinking', dotClass: 'dot-gold breathe-thinking' };
    }
    if (normalized === 'stalled') {
      return { state: 'stalled', dotClass: 'dot-coral pulse-stalled' };
    }
    if (normalized === 'queued') {
      return { state: 'queued', dotClass: 'dot-gold' };
    }
    return { state: 'idle', dotClass: 'dot-idle' };
  }

  function computeBackoffMs(attempt, baseMs, maxMs) {
    const base = Number.isFinite(Number(baseMs)) && Number(baseMs) > 0 ? Number(baseMs) : BACKOFF_BASE_MS;
    const cap = Number.isFinite(Number(maxMs)) && Number(maxMs) > 0 ? Number(maxMs) : BACKOFF_MAX_MS;
    const step = Math.max(0, Math.floor(Number(attempt) || 0));
    const delay = base * Math.pow(2, step);
    return Math.min(cap, delay);
  }

  function parseNumericCursor(raw) {
    const trimmed = String(raw ?? '').trim();
    if (!/^\d+$/.test(trimmed)) {
      return null;
    }
    const parsed = Number(trimmed);
    return Number.isSafeInteger(parsed) ? parsed : null;
  }

  function trimSeenSet(seenSet) {
    if (seenSet.size <= MAX_SEEN_CURSORS) {
      return;
    }
    const oldest = seenSet.values().next().value;
    if (oldest !== undefined) {
      seenSet.delete(oldest);
    }
  }

  function createCursorTracker() {
    const records = new Map();

    function getEntry(key) {
      let entry = records.get(key);
      if (!entry) {
        entry = { latest: '', latestNum: null, seen: new Set() };
        records.set(key, entry);
      }
      return entry;
    }

    function get(key) {
      const entry = records.get(key);
      return entry ? entry.latest : '';
    }

    function isSeen(key, cursor) {
      const trimmed = String(cursor ?? '').trim();
      if (!trimmed) {
        return false;
      }
      const entry = records.get(key);
      if (!entry) {
        return false;
      }
      if (entry.seen.has(trimmed)) {
        return true;
      }
      const incomingNum = parseNumericCursor(trimmed);
      if (incomingNum !== null && entry.latestNum !== null) {
        return incomingNum <= entry.latestNum;
      }
      return false;
    }

    function observe(key, cursor) {
      const trimmed = String(cursor ?? '').trim();
      if (!trimmed) {
        return { advanced: false, cursor: get(key) };
      }
      const entry = getEntry(key);
      if (isSeen(key, trimmed)) {
        return { advanced: false, cursor: entry.latest };
      }
      entry.seen.add(trimmed);
      trimSeenSet(entry.seen);

      const incomingNum = parseNumericCursor(trimmed);
      if (incomingNum !== null) {
        if (entry.latestNum === null || incomingNum > entry.latestNum) {
          entry.latestNum = incomingNum;
          entry.latest = trimmed;
        }
      } else {
        entry.latest = trimmed;
      }
      return { advanced: true, cursor: entry.latest };
    }

    function seedFromDetail(key, detail) {
      if (!detail || typeof detail !== 'object' || !detail.latest_cursor) {
        return get(key);
      }
      observe(key, detail.latest_cursor);
      return get(key);
    }

    function clear(key) {
      if (key === undefined) {
        records.clear();
        return;
      }
      records.delete(key);
    }

    return { get, isSeen, observe, seedFromDetail, clear };
  }

  function resolveItemRunId(item) {
    if (!item || typeof item !== 'object') {
      return '';
    }
    return String(item.run_id || item.id || item.issue_id || '').trim();
  }

  function isQueuedItem(item) {
    if (!item || typeof item !== 'object') {
      return false;
    }
    return (
      item.row_state === 'queued' ||
      item.state === 'queued' ||
      item.is_queued === true ||
      Number(item.queue_position) > 0
    );
  }

  function addBucketStates(map, list, stateResolver) {
    if (!Array.isArray(list)) {
      return;
    }
    for (const item of list) {
      const runId = resolveItemRunId(item);
      if (runId) {
        map.set(runId, stateResolver(item));
      }
    }
  }

  function extractFloorRowStates(floor) {
    const states = new Map();
    if (!floor || typeof floor !== 'object') {
      return states;
    }
    addBucketStates(states, floor.needs_you, () => 'needs_you');
    addBucketStates(states, floor.failed, () => 'failed');
    addBucketStates(states, floor.active_and_queued, (item) => (isQueuedItem(item) ? 'queued' : 'active'));
    addBucketStates(states, floor.in_testing, () => 'testing');
    addBucketStates(states, floor.recently_moved, () => 'recent');
    return states;
  }

  function detectSlotHandoffs(prevStates, nextStates) {
    const handoffs = [];
    if (!(prevStates instanceof Map) || !(nextStates instanceof Map)) {
      return handoffs;
    }
    for (const [runId, nextState] of nextStates.entries()) {
      if (nextState === 'active' && prevStates.get(runId) === 'queued') {
        handoffs.push(runId);
      }
    }
    return handoffs;
  }

  function buildFloorStreamURL(env, project, query) {
    const params = new URLSearchParams();
    params.set('env', env === 'staging' ? 'staging' : 'prod');
    const cleanProject = String(project || '').trim();
    const cleanQuery = String(query || '').trim();
    if (cleanProject) {
      params.set('project', cleanProject);
    }
    if (cleanQuery) {
      params.set('q', cleanQuery);
    }
    return `/api/v1/stream/floor?${params.toString()}`;
  }

  function buildRunStreamURL(runId, env, cursor) {
    const cleanRunId = String(runId || '').trim();
    if (!cleanRunId) {
      return '';
    }
    const params = new URLSearchParams();
    params.set('env', env === 'staging' ? 'staging' : 'prod');
    const cleanCursor = String(cursor || '').trim();
    if (cleanCursor) {
      params.set('cursor', cleanCursor);
    }
    return `/api/v1/stream/runs/${encodeURIComponent(cleanRunId)}?${params.toString()}`;
  }

  function formatCompactTokens(tokens) {
    const count = Math.max(0, Math.floor(Number(tokens) || 0));
    if (count < 1000) {
      return `${count} TOK`;
    }
    if (count < 1_000_000) {
      if (count < 10_000) {
        return `${(count / 1000).toFixed(1).replace(/\.0$/, '')}K TOK`;
      }
      return `${Math.round(count / 1000)}K TOK`;
    }
    return `${(count / 1_000_000).toFixed(1).replace(/\.0$/, '')}M TOK`;
  }

  function normalizeStepState(raw) {
    const value = String(raw || '').trim().toLowerCase();
    if (value === 'running' || value === 'active' || value === 'in_progress') {
      return 'active';
    }
    if (value === 'done' || value === 'completed' || value === 'succeeded') {
      return 'done';
    }
    if (value === 'failed' || value === 'error') {
      return 'failed';
    }
    if (value === 'pending' || value === 'queued') {
      return 'pending';
    }
    return '';
  }

  function roundCents(value) {
    return Math.round(Number(value) * 100) / 100;
  }

  function sumStepsCost(steps) {
    if (!Array.isArray(steps)) {
      return 0;
    }
    let total = 0;
    for (const step of steps) {
      const cost = Number(step?.cost_usd);
      if (Number.isFinite(cost) && cost > 0) {
        total += cost;
      }
    }
    return total;
  }

  function sumPhaseStepCosts(phases) {
    if (!Array.isArray(phases)) {
      return 0;
    }
    let total = 0;
    for (const phase of phases) {
      total += sumStepsCost(phase?.steps);
    }
    return roundCents(total);
  }

  function reconcileRolledCost(nextDetail, prevTotalCost, changed, costIncreased) {
    const rolledCost = sumPhaseStepCosts(nextDetail.phases);
    const currentTotal = Number(nextDetail.total_cost_usd) || 0;
    if (rolledCost > currentTotal) {
      nextDetail.total_cost_usd = rolledCost;
      return {
        changed: true,
        costIncreased: costIncreased || rolledCost > prevTotalCost,
      };
    }
    return { changed, costIncreased };
  }

  function cloneDetail(detail) {
    const phases = Array.isArray(detail.phases)
      ? detail.phases.map((phase) => ({
          ...phase,
          steps: Array.isArray(phase.steps) ? phase.steps.map((step) => ({ ...step })) : [],
        }))
      : [];
    const artifacts = Array.isArray(detail.artifacts)
      ? detail.artifacts.map((art) => ({ ...art }))
      : undefined;
    return {
      ...detail,
      ...(artifacts !== undefined ? { artifacts } : {}),
      phases,
    };
  }

  function findPhaseByKey(phases, rawKey) {
    const target = String(rawKey || '').trim().toLowerCase();
    if (!target || !Array.isArray(phases)) {
      return null;
    }
    for (const phase of phases) {
      const key = String(phase.key || '').trim().toLowerCase();
      const label = String(phase.label || '').trim().toLowerCase();
      if (key === target || label === target) {
        return phase;
      }
    }
    return null;
  }

  function applyCostUpdateToDetail(nextDetail, envelope) {
    const cu = envelope.cost_update;
    if (!cu || typeof cu !== 'object') {
      return { changed: false, costIncreased: false };
    }
    const prevCost = Number(nextDetail.total_cost_usd) || 0;
    let changed = false;
    let costIncreased = false;

    if (Number(cu.total_cost_usd) > prevCost) {
      nextDetail.total_cost_usd = roundCents(cu.total_cost_usd);
      costIncreased = true;
      changed = true;
    }
    if (Number(cu.total_tokens) > (Number(nextDetail.total_tokens) || 0)) {
      nextDetail.total_tokens = Math.floor(Number(cu.total_tokens));
      nextDetail.total_tokens_label = formatCompactTokens(nextDetail.total_tokens);
      changed = true;
    }
    if (updateStepCost(nextDetail, cu, envelope.phase)) {
      changed = true;
    }
    return { changed, costIncreased };
  }

  function updateStepCost(nextDetail, cu, envelopePhase) {
    if (!cu.step_id) {
      return false;
    }
    const phase = findPhaseByKey(nextDetail.phases, cu.phase || envelopePhase || nextDetail.active_phase);
    if (!phase) {
      return false;
    }
    for (const step of phase.steps) {
      if (step.id === cu.step_id) {
        if (Number(cu.step_cost_usd) > 0) {
          step.cost_usd = roundCents(cu.step_cost_usd);
        }
        if (cu.model) {
          step.model = cu.model;
        }
        return true;
      }
    }
    return false;
  }

  function findMatchingStep(steps, stepId, title) {
    const lowerTitle = String(title || '').trim().toLowerCase();
    for (const step of steps) {
      if (stepId && step.id === stepId) {
        return step;
      }
      if (lowerTitle && String(step.title || '').trim().toLowerCase() === lowerTitle) {
        return step;
      }
    }
    return null;
  }

  function patchStepFields(target, ls, stepState) {
    if (ls.title) {
      target.title = ls.title;
    }
    if (ls.subtitle) {
      target.subtitle = ls.subtitle;
    }
    if (stepState) {
      target.state = stepState;
    }
    if (Number(ls.duration_seconds) > 0) {
      target.duration_seconds = Number(ls.duration_seconds);
    }
    if (ls.model) {
      target.model = ls.model;
    }
    if (Number(ls.cost_usd) > 0) {
      target.cost_usd = roundCents(ls.cost_usd);
    }
  }

  const SYNTHESIZED_WRAPPER_TITLES = new Set([
    'Proposal & adversary review',
    'Design & adversary review',
    'Author specs & tasks',
    'Author demo plan',
    'Open WIP Draft PR',
    'Implement changes',
    'Verify CI',
    'Final PR review',
    'Implement bug fix',
    'Open bug fix PR',
    'Auto-merge PR',
  ]);

  // Placeholder titles that also match live streamed step titles: only prune
  // while still pending (never prune an active/done streamed step).
  const SYNTHESIZED_PENDING_TITLES = new Set([
    'Adversary code review',
    'Reproduce bug',
  ]);

  const COMPLETED_WRAPPER_BY_STEP_ID = Object.freeze({
    propose: 'Drafted proposal.md',
    design: 'Drafted design.md',
    'specs-tasks': 'Authored specs & tasks',
    'plan-demo': 'Authored demo-plan.md',
    implement: 'Implemented changes',
    'ci-and-fix': 'Passed CI verification',
    'code-review': 'Completed adversary code review',
    reproduce: 'Reproduced bug with failing test',
    'fix-bug': 'Implemented bug fix',
  });

  function isSynthesizedWrapperStep(step, incomingStepId) {
    if (!step || typeof step !== 'object') {
      return false;
    }
    if (Number(step.cost_usd) > 0) {
      return false;
    }
    if (Array.isArray(step.findings) && step.findings.length > 0) {
      return false;
    }
    if (String(step.failure_summary || '').trim() !== '') {
      return false;
    }
    const title = String(step.title || '').trim();
    if (SYNTHESIZED_WRAPPER_TITLES.has(title)) {
      return true;
    }
    const state = normalizeStepState(step.state);
    if (state === 'pending' && SYNTHESIZED_PENDING_TITLES.has(title)) {
      return true;
    }
    const normalizedId = String(incomingStepId || '').trim().toLowerCase();
    const replacedCompleted = normalizedId ? COMPLETED_WRAPPER_BY_STEP_ID[normalizedId] : '';
    return Boolean(replacedCompleted) && title === replacedCompleted;
  }

  function pruneSynthesizedWrapperSteps(steps, incomingStepId) {
    if (!Array.isArray(steps) || steps.length === 0) {
      return [];
    }
    return steps.filter((step) => !isSynthesizedWrapperStep(step, incomingStepId));
  }

  function promotePriorPhasesDone(phases, activeKey) {
    if (!Array.isArray(phases) || !activeKey) {
      return;
    }
    const target = String(activeKey).trim().toLowerCase();
    for (const p of phases) {
      if (String(p.key || '').trim().toLowerCase() === target) {
        return;
      }
      if (normalizeStepState(p.status) !== 'failed') {
        p.status = 'done';
      }
    }
  }

  function unlatchWaitingGateOnActiveStep(nextDetail, phase, stepState) {
    if (stepState !== 'active') {
      return;
    }
    phase.status = 'active';
    nextDetail.active_phase = phase.key;
    promotePriorPhasesDone(nextDetail.phases, phase.key);
    if (nextDetail.run_state === 'needs_you') {
      nextDetail.run_state = 'active';
    }
    phase.steps = phase.steps.filter((s) => s.id !== `gate-wait-${phase.key}`);
  }

  function applyLedgerStepToDetail(nextDetail, envelope) {
    const ls = envelope.ledger_step;
    if (!ls || typeof ls !== 'object') {
      return { changed: false, completedStepIds: [] };
    }
    const phase = findPhaseByKey(nextDetail.phases, ls.phase || envelope.phase || nextDetail.active_phase);
    if (!phase) {
      return { changed: false, completedStepIds: [] };
    }
    const stepState = normalizeStepState(ls.state);
    const stepId = String(ls.step_id || ls.title || '').trim();
    phase.steps = pruneSynthesizedWrapperSteps(phase.steps, stepId);
    const existing = findMatchingStep(phase.steps, stepId, ls.title);

    if (existing) {
      const prevState = normalizeStepState(existing.state);
      patchStepFields(existing, ls, stepState);
      unlatchWaitingGateOnActiveStep(nextDetail, phase, stepState);
      const completed = prevState === 'active' && stepState === 'done' && existing.id ? [existing.id] : [];
      return { changed: true, completedStepIds: completed };
    }

    phase.steps.push({
      id: stepId,
      title: ls.title || stepId || 'Step',
      subtitle: ls.subtitle || '',
      state: stepState || 'pending',
      duration_seconds: Number(ls.duration_seconds) || 0,
      model: ls.model || '',
      cost_usd: Number(ls.cost_usd) > 0 ? roundCents(ls.cost_usd) : 0,
    });
    unlatchWaitingGateOnActiveStep(nextDetail, phase, stepState);
    return { changed: true, completedStepIds: [] };
  }

  function artifactKindForPhaseKey(phaseKey) {
    const key = String(phaseKey || '').trim().toLowerCase();
    if (key === 'proposal') {
      return { kind: 'proposal', prefix: 'Proposal' };
    }
    if (key === 'design') {
      return { kind: 'design', prefix: 'Design' };
    }
    if (key === 'final_pr' || key === 'ci_merge' || key === 'ci_and_merge' || key === 'build' || key === 'fix') {
      return { kind: 'code', prefix: 'Code' };
    }
    return null;
  }

  function isSafeWebURL(raw) {
    const trimmed = String(raw || '').trim();
    if (!trimmed) {
      return false;
    }
    try {
      const parsed = new URL(trimmed);
      return parsed.protocol === 'https:' || parsed.protocol === 'http:';
    } catch {
      return false;
    }
  }

  function patchDetailArtifactFromTransition(nextDetail, phaseKey, pt) {
    if (!Array.isArray(nextDetail.artifacts)) {
      return;
    }
    const prNum = Number(pt.pr_number) || 0;
    const prURL = isSafeWebURL(pt.pr_url) ? String(pt.pr_url).trim() : '';
    if (prNum <= 0 && !prURL) {
      return;
    }
    const spec = artifactKindForPhaseKey(phaseKey);
    if (!spec) {
      return;
    }
    for (const art of nextDetail.artifacts) {
      if (String(art.kind || '').toLowerCase() !== spec.kind) {
        continue;
      }
      if (prURL) {
        art.url = prURL;
        art.available = true;
      }
      if (prNum > 0 && art.available) {
        art.label = `${spec.prefix} #${prNum}`;
      }
      return;
    }
  }

  function upsertWaitingGateStep(phase, pt) {
    phase.steps = pruneSynthesizedWrapperSteps(phase.steps, '');
    const gateId = `gate-wait-${phase.key}`;
    const title = String(pt.status || 'Awaiting Approval').trim();
    let subtitle = '';
    if (pt.needs_human) {
      subtitle = String(pt.needs_human_reason || pt.message || '').trim();
    } else if (Number(pt.pr_number) > 0) {
      subtitle = `PR #${Number(pt.pr_number)} ready for review`;
    }
    const existing = findMatchingStep(phase.steps, gateId, '');
    if (existing) {
      existing.title = title;
      existing.subtitle = subtitle;
      existing.state = 'pending';
      return;
    }
    phase.steps.push({
      id: gateId,
      title,
      subtitle,
      state: 'pending',
    });
  }

  function applyPhaseTransitionToDetail(nextDetail, envelope) {
    const pt = envelope.phase_transition;
    if (!pt || typeof pt !== 'object') {
      return { changed: false, completedStepIds: [] };
    }
    const phase = findPhaseByKey(nextDetail.phases, pt.phase || envelope.phase);
    if (!phase) {
      return { changed: false, completedStepIds: [] };
    }
    patchDetailArtifactFromTransition(nextDetail, phase.key, pt);

    const rawState = String(pt.state || '').trim().toLowerCase();
    if (rawState === 'waiting') {
      phase.status = 'active';
      nextDetail.active_phase = phase.key;
      promotePriorPhasesDone(nextDetail.phases, phase.key);
      nextDetail.run_state = 'needs_you';
      nextDetail.heartbeat_state = 'idle';
      nextDetail.heartbeat_age_seconds = 0;
      nextDetail.current_action = '';
      nextDetail.current_action_kind = '';
      nextDetail.action_age_seconds = 0;
      upsertWaitingGateStep(phase, pt);
      return { changed: true, completedStepIds: [] };
    }

    const state = normalizeStepState(pt.state);
    if (state) {
      phase.status = state;
    }
    if (state === 'active') {
      nextDetail.active_phase = phase.key;
      promotePriorPhasesDone(nextDetail.phases, phase.key);
      if (nextDetail.run_state === 'needs_you') {
        nextDetail.run_state = 'active';
      }
      nextDetail.current_action = '';
      nextDetail.current_action_kind = '';
      nextDetail.action_age_seconds = 0;
      phase.steps = phase.steps.filter((s) => s.id !== `gate-wait-${phase.key}`);
    }
    if (state === 'done') {
      nextDetail.current_action = '';
      nextDetail.current_action_kind = '';
      nextDetail.action_age_seconds = 0;
      const gateStep = findMatchingStep(phase.steps, `gate-wait-${phase.key}`, '');
      if (gateStep) {
        gateStep.state = 'done';
        if (pt.status) {
          gateStep.title = String(pt.status).trim();
        }
      }
    }
    return { changed: true, completedStepIds: [] };
  }

  function normalizeFindings(rawFindings) {
    if (!Array.isArray(rawFindings)) {
      return [];
    }
    const out = [];
    for (const item of rawFindings) {
      if (!item || !item.message) {
        continue;
      }
      out.push({
        severity: String(item.severity || '').trim().toLowerCase(),
        path: String(item.path || '').trim(),
        line: Number(item.line) || 0,
        message: String(item.message),
      });
    }
    return out;
  }

  function applyAdversaryFindingsToDetail(nextDetail, envelope) {
    const af = envelope.adversary_findings;
    if (!af || typeof af !== 'object') {
      return { changed: false, completedStepIds: [] };
    }
    const phase = findPhaseByKey(nextDetail.phases, af.phase || envelope.phase || nextDetail.active_phase);
    if (!phase) {
      return { changed: false, completedStepIds: [] };
    }
    const views = normalizeFindings(af.findings);
    const stepId = String(af.step_id || '').trim();
    const existing = stepId ? findMatchingStep(phase.steps, stepId, '') : null;

    if (existing) {
      existing.findings = views;
      if (af.model) {
        existing.model = af.model;
      }
      if (Number(af.cost_usd) > 0) {
        existing.cost_usd = roundCents(af.cost_usd);
      }
      if (af.resolution) {
        existing.resolution = af.resolution;
      }
      return { changed: true, completedStepIds: [] };
    }

    let title = String(af.summary || 'Adversary Feedback');
    if (views.length > 0) {
      title = af.resolution === 'auto_approved_minor_ignored'
        ? `Adversary Feedback · ${views.length} minor findings ignored by author`
        : `Adversary Feedback · ${views.length} findings addressed`;
    }
    phase.steps.push({
      id: stepId || 'adversary-feedback',
      title,
      state: 'done',
      model: af.model || '',
      cost_usd: Number(af.cost_usd) > 0 ? roundCents(af.cost_usd) : 0,
      resolution: af.resolution || '',
      findings: views,
    });
    return { changed: true, completedStepIds: [] };
  }

  function applyEnvelopeToDetail(detail, envelope, cursor) {
    if (!detail || typeof detail !== 'object' || !envelope || typeof envelope !== 'object') {
      return { detail, completedStepIds: [], costIncreased: false, changed: false };
    }
    const nextDetail = cloneDetail(detail);
    const prevTotalCost = Number(detail.total_cost_usd) || 0;
    if (cursor) {
      nextDetail.latest_cursor = String(cursor);
    }

    if (envelope.type === 'cost_update') {
      const res = applyCostUpdateToDetail(nextDetail, envelope);
      const rolled = reconcileRolledCost(nextDetail, prevTotalCost, res.changed, res.costIncreased);
      return { detail: nextDetail, completedStepIds: [], costIncreased: rolled.costIncreased, changed: rolled.changed };
    }
    if (envelope.type === 'ledger_step') {
      const res = applyLedgerStepToDetail(nextDetail, envelope);
      const rolled = reconcileRolledCost(nextDetail, prevTotalCost, res.changed, false);
      return { detail: nextDetail, completedStepIds: res.completedStepIds, costIncreased: rolled.costIncreased, changed: rolled.changed };
    }
    if (envelope.type === 'phase_transition') {
      const res = applyPhaseTransitionToDetail(nextDetail, envelope);
      return { detail: nextDetail, completedStepIds: res.completedStepIds, costIncreased: false, changed: res.changed };
    }
    if (envelope.type === 'adversary_findings') {
      const res = applyAdversaryFindingsToDetail(nextDetail, envelope);
      const rolled = reconcileRolledCost(nextDetail, prevTotalCost, res.changed, false);
      return { detail: nextDetail, completedStepIds: res.completedStepIds, costIncreased: rolled.costIncreased, changed: rolled.changed };
    }
    return { detail: nextDetail, completedStepIds: [], costIncreased: false, changed: false };
  }

  /* ------------------------------------------------------------------------
   * SSE Reconnect Channel Factory
   * ------------------------------------------------------------------------ */

  function createSSEChannel(config) {
    const state = {
      es: null,
      timerId: null,
      attempt: 0,
      generation: 0,
      active: false,
      urlBuilder: null,
    };

    function clearTimer() {
      if (state.timerId !== null) {
        globalThis.clearTimeout(state.timerId);
        state.timerId = null;
      }
    }

    function closeSocket() {
      if (state.es) {
        state.es.close();
        state.es = null;
      }
    }

    function close() {
      state.generation += 1;
      state.active = false;
      state.attempt = 0;
      state.urlBuilder = null;
      clearTimer();
      closeSocket();
    }

    function scheduleReconnect(gen) {
      if (!state.active || gen !== state.generation) {
        return;
      }
      closeSocket();
      clearTimer();
      if (typeof config.onDisconnect === 'function') {
        config.onDisconnect();
      }
      const delay = computeBackoffMs(state.attempt);
      state.attempt += 1;
      state.timerId = globalThis.setTimeout(() => {
        state.timerId = null;
        openConnection(gen);
      }, delay);
    }

    function bindEventHandlers(es, gen) {
      es.addEventListener('open', () => {
        if (gen !== state.generation) {
          return;
        }
        state.attempt = 0;
        if (typeof config.onOpen === 'function') {
          config.onOpen();
        }
      });

      const eventMap = config.events || {};
      for (const [eventName, handler] of Object.entries(eventMap)) {
        es.addEventListener(eventName, (ev) => {
          if (gen !== state.generation) {
            return;
          }
          state.attempt = 0;
          handler(ev);
        });
      }

      es.addEventListener('error', () => {
        scheduleReconnect(gen);
      });
    }

    function openConnection(gen) {
      if (!state.active || gen !== state.generation || typeof state.urlBuilder !== 'function') {
        return;
      }
      if (typeof globalThis.EventSource !== 'function') {
        return;
      }
      const url = state.urlBuilder();
      if (!url) {
        return;
      }
      closeSocket();
      const es = new globalThis.EventSource(url);
      state.es = es;
      bindEventHandlers(es, gen);
    }

    function start(urlBuilder) {
      close();
      state.active = true;
      state.urlBuilder = urlBuilder;
      openConnection(state.generation);
    }

    return { start, close };
  }

  /* ------------------------------------------------------------------------
   * Runtime Controller (Browser DOM + HatcheryCockpit Module)
   * ------------------------------------------------------------------------ */

  const cursorTracker = createCursorTracker();
  const floorRowHeartbeats = new Map();
  const handoffDeadlines = new Map();
  const bufferedEnvelopes = new Map();

  let cockpitAPI = null;
  let prevFloorStates = new Map();
  let currentFloorKey = '';
  let currentRunKey = '';
  let currentRunId = '';
  let currentEnv = 'prod';
  let floorSSEConnected = true;
  let runSSEConnected = true;
  let activeRunHeartbeat = null;
  let tickTimerId = null;
  let handoffTimerId = null;
  let unsubscribeState = null;

  function parseJSONSafe(raw) {
    if (typeof raw !== 'string' || raw.trim() === '') {
      return null;
    }
    try {
      return JSON.parse(raw);
    } catch {
      return null;
    }
  }

  function isActiveHeartbeatState(rawState) {
    const state = String(rawState || '').toLowerCase();
    return state === 'live' || state === 'thinking' || state === 'stalled';
  }

  function findRowByRunId(runId) {
    if (typeof document === 'undefined' || !runId) {
      return null;
    }
    const rows = document.querySelectorAll('#floor-pane [data-run-id]');
    for (const row of rows) {
      if (row.dataset.runId === runId) {
        return row;
      }
    }
    return null;
  }

  function isSelectedRunActivelyExecuting() {
    if (!currentRunId) {
      return false;
    }
    if (prevFloorStates.has(currentRunId)) {
      return prevFloorStates.get(currentRunId) === 'active';
    }
    return true;
  }

  function canSyncSheetHeartbeat(hbWrap, pres) {
    if (!isActiveHeartbeatState(pres.state)) {
      return false;
    }
    const currentSheetState = hbWrap ? String(hbWrap.dataset.heartbeatState || '').toLowerCase() : '';
    return !(currentSheetState === 'queued' && pres.state === 'idle');
  }

  function syncSheetHeartbeatDOM(state, ageSeconds, action, actionSeconds) {
    if (typeof document === 'undefined' || !isSelectedRunActivelyExecuting()) {
      return;
    }
    const bodyEl = document.getElementById('inspection-sheet-body');
    if (!bodyEl) {
      return;
    }
    const hbWrap = bodyEl.querySelector('[data-heartbeat-state]');
    const pres = heartbeatPresentation(state);
    if (!canSyncSheetHeartbeat(hbWrap, pres)) {
      return;
    }
    const labelText = formatHeartbeatLabel(pres.state, ageSeconds, action, actionSeconds);

    bodyEl.dataset.heartbeatState = pres.state;

    const stripEl = bodyEl.querySelector('[data-overview-strip]');
    if (stripEl) {
      stripEl.dataset.heartbeatState = pres.state;
    }
    if (hbWrap) {
      hbWrap.dataset.heartbeatState = pres.state;
    }
    const hbDot = bodyEl.querySelector('[data-heartbeat-dot]');
    if (hbDot) {
      hbDot.className = pres.dotClass;
    }
    const hbLabel = bodyEl.querySelector('[data-heartbeat-label]');
    if (hbLabel) {
      hbLabel.textContent = labelText;
    }
    const liveDot = bodyEl.querySelector('[data-live-activity-dot]');
    if (liveDot) {
      liveDot.className = pres.dotClass;
    }
  }

  function syncFloorRowHeartbeatDOM(runId, state, ageSeconds, action, actionSeconds) {
    const row = findRowByRunId(runId);
    if (!row || row.dataset.rowState !== 'active') {
      return;
    }
    const pres = heartbeatPresentation(state);
    row.dataset.heartbeat = pres.state;

    const hbEl = row.querySelector('.heartbeat-live');
    if (!hbEl) {
      return;
    }
    hbEl.dataset.heartbeat = pres.state;

    const dotEl = hbEl.querySelector('span[aria-hidden="true"]');
    if (dotEl) {
      dotEl.className = pres.dotClass;
    }
    const textEl = hbEl.querySelector('span:last-child');
    if (textEl && textEl !== dotEl) {
      textEl.textContent = formatFloorHeartbeatLabel(pres.state, ageSeconds, action, actionSeconds);
    }
  }

  function applySlotHandoffClasses(nowMs) {
    if (typeof document === 'undefined' || handoffDeadlines.size === 0) {
      return;
    }
    let hasActive = false;
    for (const [runId, deadline] of handoffDeadlines.entries()) {
      const row = findRowByRunId(runId);
      if (nowMs >= deadline) {
        handoffDeadlines.delete(runId);
        if (row) {
          row.classList.remove('slot-handoff');
        }
        continue;
      }
      hasActive = true;
      if (row) {
        row.classList.add('slot-handoff');
      }
    }
    if (hasActive && handoffTimerId === null) {
      handoffTimerId = globalThis.setTimeout(() => {
        handoffTimerId = null;
        applySlotHandoffClasses(Date.now());
      }, HANDOFF_DURATION_MS);
    }
  }

  function triggerStepMorph(stepEl) {
    const indicator = stepEl.querySelector('[data-step-indicator="done"]');
    if (!indicator) {
      return;
    }
    indicator.classList.remove('step-completed-morph');
    if (typeof globalThis.requestAnimationFrame === 'function') {
      globalThis.requestAnimationFrame(() => {
        indicator.classList.add('step-completed-morph');
      });
      return;
    }
    indicator.classList.add('step-completed-morph');
  }

  function applyStepMorphAnimations(completedStepIds) {
    if (typeof document === 'undefined' || !Array.isArray(completedStepIds) || completedStepIds.length === 0) {
      return;
    }
    const bodyEl = document.getElementById('inspection-sheet-body');
    if (!bodyEl) {
      return;
    }
    const targets = new Set(completedStepIds);
    const stepEls = bodyEl.querySelectorAll('[data-step-id]');
    for (const el of stepEls) {
      if (targets.has(el.dataset.stepId)) {
        triggerStepMorph(el);
      }
    }
  }

  function seedFloorRowHeartbeats(floor, nowMs) {
    floorRowHeartbeats.clear();
    if (!floor || !Array.isArray(floor.active_and_queued)) {
      return;
    }
    for (const item of floor.active_and_queued) {
      if (isQueuedItem(item)) {
        continue;
      }
      const runId = resolveItemRunId(item);
      if (!runId) {
        continue;
      }
      const rawState = String(item.heartbeat_state || 'live').toLowerCase();
      if (!isActiveHeartbeatState(rawState)) {
        continue;
      }
      const age = Math.max(0, Number(item.heartbeat_age_seconds) || 0);
      let lastEventAtMs = nowMs - age * 1000;
      let vmHealthy = rawState !== 'stalled';
      let preferredState = rawState;
      let action = String(item.current_action || '').trim();
      let actionKind = String(item.current_action_kind || '').trim().toLowerCase();
      const rawActionAge = Number(item.action_age_seconds);
      let actionStartedAtMs = action
        ? nowMs - Math.max(0, Number.isFinite(rawActionAge) ? rawActionAge : age) * 1000
        : 0;
      if (
        runId === currentRunId &&
        activeRunHeartbeat &&
        activeRunHeartbeat.active &&
        activeRunHeartbeat.lastEventAtMs > lastEventAtMs
      ) {
        lastEventAtMs = activeRunHeartbeat.lastEventAtMs;
        vmHealthy = activeRunHeartbeat.vmHealthy;
        preferredState = activeRunHeartbeat.preferredState || preferredState;
        if (activeRunHeartbeat.action) {
          action = activeRunHeartbeat.action;
          actionKind = activeRunHeartbeat.actionKind || '';
          actionStartedAtMs = activeRunHeartbeat.actionStartedAtMs || actionStartedAtMs;
        }
      }
      floorRowHeartbeats.set(runId, {
        lastEventAtMs,
        vmHealthy,
        preferredState,
        action,
        actionKind,
        actionStartedAtMs,
      });
    }
  }

  function shouldStreamRun(runId, detail) {
    const cleanId = String(runId || '').trim();
    if (!cleanId) {
      return false;
    }
    if (prevFloorStates.has(cleanId)) {
      return prevFloorStates.get(cleanId) === 'active';
    }
    if (detail && String(detail.run_id || '') === cleanId && detail.run_state) {
      return String(detail.run_state).toLowerCase() === 'active';
    }
    return true;
  }

  function reconcileSelectedRunStream() {
    const st = cockpitAPI && typeof cockpitAPI.getState === 'function' ? cockpitAPI.getState() : null;
    const selectedRunId = st ? String(st.selectedRunId || '').trim() : '';
    if (selectedRunId && prevFloorStates.get(selectedRunId) === 'active' && currentRunId !== selectedRunId) {
      connectRunStream(selectedRunId, st.env || currentEnv);
      return;
    }
    if (currentRunId && prevFloorStates.has(currentRunId) && prevFloorStates.get(currentRunId) !== 'active') {
      disconnectRunStream();
    }
  }

  function handleFloorSnapshot(floorData, isLiveEvent) {
    if (!floorData || typeof floorData !== 'object') {
      return;
    }
    const nowMs = Date.now();
    const nextStates = extractFloorRowStates(floorData);
    const handoffs = detectSlotHandoffs(prevFloorStates, nextStates);
    prevFloorStates = nextStates;

    for (const runId of handoffs) {
      handoffDeadlines.set(runId, nowMs + HANDOFF_DURATION_MS);
    }

    if (isLiveEvent && cockpitAPI && typeof cockpitAPI.renderFloor === 'function') {
      cockpitAPI.renderFloor(floorData);
    }

    seedFloorRowHeartbeats(floorData, nowMs);
    applySlotHandoffClasses(nowMs);
    syncAllFloorRowHeartbeats(nowMs);
    reconcileSelectedRunStream();
  }

  function syncAllFloorRowHeartbeats(nowMs) {
    for (const [runId, tracker] of floorRowHeartbeats.entries()) {
      const ageSeconds = Math.max(0, (nowMs - tracker.lastEventAtMs) / 1000);
      const actionSeconds = tracker.actionStartedAtMs
        ? Math.max(0, (nowMs - tracker.actionStartedAtMs) / 1000)
        : ageSeconds;
      const state = classifyHeartbeat(ageSeconds, {
        vmHealthy: tracker.vmHealthy,
        sseConnected: floorSSEConnected,
        actionKind: tracker.actionKind,
        preferredState: tracker.preferredState,
      });
      syncFloorRowHeartbeatDOM(runId, state, ageSeconds, tracker.action, actionSeconds);
    }
  }

  function seedActiveRunHeartbeatFromDetail(detail, nowMs) {
    if (!detail || typeof detail !== 'object') {
      return;
    }
    const rawState = String(detail.heartbeat_state || 'idle').toLowerCase();
    if (!isActiveHeartbeatState(rawState)) {
      activeRunHeartbeat = { active: false, lastEventAtMs: nowMs, vmHealthy: true };
      return;
    }
    const age = Math.max(0, Number(detail.heartbeat_age_seconds) || 0);
    const action = String(detail.current_action || '').trim();
    const actionKind = String(detail.current_action_kind || '').trim().toLowerCase();
    const rawActionAge = Number(detail.action_age_seconds);
    const actionStartedAtMs = action
      ? nowMs - Math.max(0, Number.isFinite(rawActionAge) ? rawActionAge : age) * 1000
      : 0;
    activeRunHeartbeat = {
      active: true,
      lastEventAtMs: nowMs - age * 1000,
      vmHealthy: rawState !== 'stalled',
      preferredState: rawState,
      action,
      actionKind,
      actionStartedAtMs,
    };
  }

  function recordRunLivePulse(idleSeconds, vmHealthy, meta) {
    const age = Math.max(0, Number(idleSeconds) || 0);
    const nowMs = Date.now();
    const opts = meta && typeof meta === 'object' ? meta : {};
    const prev = activeRunHeartbeat && activeRunHeartbeat.active ? activeRunHeartbeat : null;
    const action = opts.action !== undefined ? String(opts.action || '').trim() : (prev ? prev.action || '' : '');
    const actionKind = opts.actionKind !== undefined
      ? String(opts.actionKind || '').trim().toLowerCase()
      : (prev ? prev.actionKind || '' : '');
    let actionStartedAtMs = prev ? prev.actionStartedAtMs || 0 : 0;
    if (opts.action !== undefined) {
      if (action) {
        const actionSec = Number(opts.actionSeconds);
        actionStartedAtMs = Number.isFinite(actionSec) && actionSec >= 0 ? nowMs - actionSec * 1000 : nowMs;
      } else {
        actionStartedAtMs = 0;
      }
    }
    const preferredState = opts.preferredState !== undefined
      ? String(opts.preferredState || '').trim().toLowerCase()
      : (prev ? prev.preferredState || '' : '');
    activeRunHeartbeat = {
      active: true,
      lastEventAtMs: nowMs - age * 1000,
      vmHealthy: vmHealthy !== false,
      preferredState,
      action,
      actionKind,
      actionStartedAtMs,
    };
    if (currentRunId && floorRowHeartbeats.has(currentRunId)) {
      floorRowHeartbeats.set(currentRunId, {
        lastEventAtMs: activeRunHeartbeat.lastEventAtMs,
        vmHealthy: activeRunHeartbeat.vmHealthy,
        preferredState: activeRunHeartbeat.preferredState,
        action: activeRunHeartbeat.action,
        actionKind: activeRunHeartbeat.actionKind,
        actionStartedAtMs: activeRunHeartbeat.actionStartedAtMs,
      });
    }
    const actionSeconds = actionStartedAtMs ? Math.max(0, (nowMs - actionStartedAtMs) / 1000) : age;
    const nextState = classifyHeartbeat(age, {
      vmHealthy: activeRunHeartbeat.vmHealthy,
      sseConnected: runSSEConnected,
      actionKind: activeRunHeartbeat.actionKind,
      preferredState: activeRunHeartbeat.preferredState,
    });
    syncSheetHeartbeatDOM(nextState, age, activeRunHeartbeat.action, actionSeconds);
    if (currentRunId) {
      syncFloorRowHeartbeatDOM(currentRunId, nextState, age, activeRunHeartbeat.action, actionSeconds);
    }
  }

  function bufferRunEnvelope(runKey, envelope, cursor) {
    let queue = bufferedEnvelopes.get(runKey);
    if (!queue) {
      queue = [];
      bufferedEnvelopes.set(runKey, queue);
    }
    queue.push({ envelope, cursor });
    if (queue.length > MAX_BUFFERED_ENVELOPES) {
      queue.shift();
    }
  }

  function buildActivityEntry(envelope) {
    const item = envelope.activity;
    if (!item || typeof item !== 'object') {
      return null;
    }
    return {
      timestamp: item.timestamp || envelope.timestamp || new Date().toISOString(),
      kind: item.kind || 'FOCUS',
      summary: item.summary || item.command || '',
      command: item.command || '',
      exit_code: item.exit_code,
    };
  }

  function handleActivityEnvelope(envelope, runKey, cursor) {
    const entry = buildActivityEntry(envelope);
    if (!entry) {
      return;
    }
    const appended = cockpitAPI && typeof cockpitAPI.appendLiveActivity === 'function'
      ? cockpitAPI.appendLiveActivity(entry, { runId: currentRunId })
      : false;
    if (!appended) {
      bufferRunEnvelope(runKey, envelope, cursor);
      return;
    }
    recordRunLivePulse(0, true);
  }

  function handleDetailPatchEnvelope(envelope, runKey, cursor) {
    const detail = cockpitAPI && typeof cockpitAPI.getActiveRunDetail === 'function'
      ? cockpitAPI.getActiveRunDetail()
      : null;
    if (!detail || String(detail.run_id || '') !== currentRunId) {
      bufferRunEnvelope(runKey, envelope, cursor);
      return;
    }
    const patched = applyEnvelopeToDetail(detail, envelope, cursor);
    if (patched.changed && typeof cockpitAPI.updateRunDetail === 'function') {
      cockpitAPI.updateRunDetail(patched.detail);
      applyStepMorphAnimations(patched.completedStepIds);
    }
    recordRunLivePulse(0, true);
  }

  function handleHeartbeatEnvelope(envelope) {
    const hb = envelope.heartbeat;
    if (!hb || typeof hb !== 'object') {
      return;
    }
    const state = String(hb.state || '').trim().toLowerCase();
    const idleSeconds = Math.max(0, Number(hb.idle_seconds) || 0);
    const vmHealthy = hb.vm_healthy !== false && state !== 'stalled';
    const hasAction = typeof hb.action === 'string' && hb.action.trim() !== '';
    const meta = {
      preferredState: state,
    };
    if (hasAction) {
      meta.action = hb.action.trim();
      meta.actionKind = String(hb.action_kind || '').trim().toLowerCase();
      meta.actionSeconds = Math.max(0, Number(hb.action_seconds) || 0);
    } else if (state === 'queued' || !vmHealthy) {
      meta.action = '';
      meta.actionKind = '';
      meta.actionSeconds = 0;
    }
    recordRunLivePulse(idleSeconds, vmHealthy, meta);
  }

  function dispatchCockpitEnvelope(envelope, runKey, cursor) {
    if (!envelope || typeof envelope !== 'object') {
      return;
    }
    if (envelope.type === 'activity') {
      handleActivityEnvelope(envelope, runKey, cursor);
      return;
    }
    if (envelope.type === 'heartbeat') {
      handleHeartbeatEnvelope(envelope);
      return;
    }
    if (
      envelope.type === 'cost_update' ||
      envelope.type === 'ledger_step' ||
      envelope.type === 'phase_transition' ||
      envelope.type === 'adversary_findings'
    ) {
      handleDetailPatchEnvelope(envelope, runKey, cursor);
    }
  }

  function flushBufferedEnvelopes(runKey, detail) {
    const queue = bufferedEnvelopes.get(runKey);
    if (!queue || queue.length === 0) {
      return;
    }
    bufferedEnvelopes.delete(runKey);
    const detailCursor = detail && detail.latest_cursor ? String(detail.latest_cursor) : '';
    const detailNum = parseNumericCursor(detailCursor);

    for (const item of queue) {
      const itemNum = parseNumericCursor(item.cursor);
      if (detailNum !== null && itemNum !== null && itemNum <= detailNum) {
        continue;
      }
      if (detailCursor && item.cursor && item.cursor === detailCursor) {
        continue;
      }
      dispatchCockpitEnvelope(item.envelope, runKey, item.cursor);
    }
  }

  function syncActiveDetailState(nowMs) {
    if (!cockpitAPI || typeof cockpitAPI.getActiveRunDetail !== 'function' || !currentRunId) {
      return null;
    }
    const detail = cockpitAPI.getActiveRunDetail();
    if (!detail || String(detail.run_id || '') !== currentRunId) {
      return null;
    }
    cursorTracker.seedFromDetail(currentRunKey, detail);
    if (!activeRunHeartbeat) {
      seedActiveRunHeartbeatFromDetail(detail, nowMs);
    }
    flushBufferedEnvelopes(currentRunKey, detail);
    return detail;
  }

  function handleCockpitSSEEvent(ev) {
    if (!currentRunId || !currentRunKey) {
      return;
    }
    runSSEConnected = true;
    const nowMs = Date.now();
    syncActiveDetailState(nowMs);

    const envelope = parseJSONSafe(ev.data);
    if (!envelope) {
      return;
    }
    const rawCursor = String(ev.lastEventId || envelope.cursor || '').trim();
    if (rawCursor && cursorTracker.isSeen(currentRunKey, rawCursor)) {
      return;
    }
    if (rawCursor) {
      cursorTracker.observe(currentRunKey, rawCursor);
    }
    dispatchCockpitEnvelope(envelope, currentRunKey, rawCursor);
  }

  function runHeartbeatTick() {
    const nowMs = Date.now();
    const detail = syncActiveDetailState(nowMs);
    syncAllFloorRowHeartbeats(nowMs);

    if (!activeRunHeartbeat || !activeRunHeartbeat.active) {
      return;
    }
    const ageSeconds = Math.max(0, (nowMs - activeRunHeartbeat.lastEventAtMs) / 1000);
    const actionSeconds = activeRunHeartbeat.actionStartedAtMs
      ? Math.max(0, (nowMs - activeRunHeartbeat.actionStartedAtMs) / 1000)
      : ageSeconds;
    const nextState = classifyHeartbeat(ageSeconds, {
      vmHealthy: activeRunHeartbeat.vmHealthy,
      sseConnected: runSSEConnected,
      actionKind: activeRunHeartbeat.actionKind,
      preferredState: activeRunHeartbeat.preferredState,
    });
    syncSheetHeartbeatDOM(nextState, ageSeconds, activeRunHeartbeat.action, actionSeconds);
    if (detail) {
      detail.heartbeat_state = nextState;
      detail.heartbeat_age_seconds = Math.round(ageSeconds * 10) / 10;
      if (activeRunHeartbeat.action) {
        detail.current_action = activeRunHeartbeat.action;
        detail.current_action_kind = activeRunHeartbeat.actionKind || '';
        detail.action_age_seconds = Math.round(actionSeconds * 10) / 10;
      }
    }
  }

  const floorChannel = createSSEChannel({
    onOpen: () => {
      floorSSEConnected = true;
    },
    onDisconnect: () => {
      floorSSEConnected = false;
      syncAllFloorRowHeartbeats(Date.now());
    },
    events: {
      floor: (ev) => {
        floorSSEConnected = true;
        const data = parseJSONSafe(ev.data);
        if (data) {
          handleFloorSnapshot(data, true);
        }
      },
      heartbeat: () => {
        floorSSEConnected = true;
      },
    },
  });

  const runChannel = createSSEChannel({
    onOpen: () => {
      runSSEConnected = true;
    },
    onDisconnect: () => {
      runSSEConnected = false;
      runHeartbeatTick();
    },
    events: {
      cockpit: handleCockpitSSEEvent,
      heartbeat: () => {
        runSSEConnected = true;
      },
    },
  });

  function connectFloorStream(env, project, query) {
    const nextKey = `${env}|${project || ''}|${query || ''}`;
    if (nextKey === currentFloorKey) {
      return;
    }
    currentFloorKey = nextKey;
    floorSSEConnected = true;
    floorChannel.start(() => buildFloorStreamURL(env, project, query));
  }

  function disconnectRunStream() {
    currentRunKey = '';
    currentRunId = '';
    activeRunHeartbeat = null;
    runSSEConnected = true;
    runChannel.close();
  }

  function connectRunStream(runId, env) {
    const cleanRunId = String(runId || '').trim();
    const cleanEnv = env === 'staging' ? 'staging' : 'prod';
    const currentDetail = cockpitAPI && typeof cockpitAPI.getActiveRunDetail === 'function'
      ? cockpitAPI.getActiveRunDetail()
      : null;
    if (!cleanRunId || !shouldStreamRun(cleanRunId, currentDetail)) {
      disconnectRunStream();
      return;
    }
    const nextKey = `${cleanEnv}:${cleanRunId}`;
    if (nextKey === currentRunKey) {
      return;
    }

    disconnectRunStream();
    currentEnv = cleanEnv;
    currentRunId = cleanRunId;
    currentRunKey = nextKey;
    bufferedEnvelopes.delete(nextKey);

    const detail = syncActiveDetailState(Date.now());
    if (detail) {
      cursorTracker.seedFromDetail(nextKey, detail);
    }

    runChannel.start(() => buildRunStreamURL(cleanRunId, cleanEnv, cursorTracker.get(nextKey)));
  }

  function startTicker() {
    if (tickTimerId !== null) {
      return;
    }
    tickTimerId = globalThis.setInterval(runHeartbeatTick, TICK_INTERVAL_MS);
  }

  function teardownAll() {
    floorChannel.close();
    runChannel.close();
    currentFloorKey = '';
    currentRunKey = '';
    currentRunId = '';
    activeRunHeartbeat = null;
    if (tickTimerId !== null) {
      globalThis.clearInterval(tickTimerId);
      tickTimerId = null;
    }
    if (handoffTimerId !== null) {
      globalThis.clearTimeout(handoffTimerId);
      handoffTimerId = null;
    }
    if (typeof unsubscribeState === 'function') {
      unsubscribeState();
      unsubscribeState = null;
    }
  }

  function handleCockpitStateChange(nextState, prevState) {
    if (!nextState || !prevState) {
      return;
    }
    const filterChanged =
      nextState.env !== prevState.env ||
      nextState.project !== prevState.project ||
      nextState.query !== prevState.query;
    if (filterChanged) {
      currentEnv = nextState.env === 'staging' ? 'staging' : 'prod';
      connectFloorStream(currentEnv, nextState.project, nextState.query);
    }
  }

  const streamModule = {
    name: 'stream-motion',
    init(api) {
      cockpitAPI = api;
      const initial = api && typeof api.getState === 'function' ? api.getState() : {};
      currentEnv = initial.env === 'staging' ? 'staging' : 'prod';

      if (initial.floor) {
        handleFloorSnapshot(initial.floor, false);
      }
      connectFloorStream(currentEnv, initial.project, initial.query);
      if (initial.selectedRunId) {
        connectRunStream(initial.selectedRunId, currentEnv);
      }
      if (api && typeof api.onStateChange === 'function') {
        unsubscribeState = api.onStateChange(handleCockpitStateChange);
      }
      startTicker();

      if (typeof globalThis.addEventListener === 'function') {
        globalThis.addEventListener('beforeunload', teardownAll);
      }
    },
    onEnvChange(nextEnv) {
      currentEnv = nextEnv === 'staging' ? 'staging' : 'prod';
      prevFloorStates = new Map();
      floorRowHeartbeats.clear();
      handoffDeadlines.clear();
      disconnectRunStream();
      const st = cockpitAPI && typeof cockpitAPI.getState === 'function' ? cockpitAPI.getState() : {};
      connectFloorStream(currentEnv, st.project, st.query);
    },
    onSelectRun(nextRunId, cockpitState) {
      const env = (cockpitState && cockpitState.env) || currentEnv;
      connectRunStream(nextRunId, env);
    },
    onFloorUpdate(floorData) {
      handleFloorSnapshot(floorData, false);
    },
    teardown: teardownAll,
  };

  const exportedHelpers = {
    HEARTBEAT_THINKING_SECONDS,
    HEARTBEAT_STALLED_SECONDS,
    BACKOFF_BASE_MS,
    BACKOFF_MAX_MS,
    classifyHeartbeat,
    formatAgeToken,
    formatHeartbeatLabel,
    formatFloorHeartbeatLabel,
    heartbeatPresentation,
    computeBackoffMs,
    parseNumericCursor,
    createCursorTracker,
    extractFloorRowStates,
    detectSlotHandoffs,
    buildFloorStreamURL,
    buildRunStreamURL,
    formatCompactTokens,
    normalizeStepState,
    sumPhaseStepCosts,
    applyEnvelopeToDetail,
  };

  globalThis.HatcheryStreamMotion = exportedHelpers;

  if (typeof module !== 'undefined' && module.exports) {
    module.exports = exportedHelpers;
  }

  if (globalThis.HatcheryCockpit && typeof globalThis.HatcheryCockpit.registerStreamModule === 'function') {
    globalThis.HatcheryCockpit.registerStreamModule(streamModule);
  }
})();
