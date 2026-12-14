/* Hatchery Factory Cockpit — Self-Contained Issue Inspection Sheet (SAC-429) */
(() => {
  'use strict';

  const SCROLL_LOCK_THRESHOLD_PX = 32;
  const ALLOWED_ARTIFACT_KINDS = new Set(['linear', 'proposal', 'design', 'code', 'pr']);

  const CORNERS_HTML =
    '<div class="corner-tl" aria-hidden="true"></div>' +
    '<div class="corner-tr" aria-hidden="true"></div>' +
    '<div class="corner-bl" aria-hidden="true"></div>' +
    '<div class="corner-br" aria-hidden="true"></div>';

  const ARROW_10_SVG =
    '<svg class="icon-10" width="10" height="10" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" aria-hidden="true" focusable="false">' +
    '<path stroke-linecap="round" stroke-linejoin="round" d="M7 17L17 7M9 7h8v8"/></svg>';

  const CHECK_10_SVG =
    '<svg class="icon-10" width="10" height="10" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" aria-hidden="true" focusable="false">' +
    '<path stroke-linecap="round" stroke-linejoin="round" d="M5 13l4 4L19 7"/></svg>';

  const CROSS_10_SVG =
    '<svg class="icon-10" width="10" height="10" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" aria-hidden="true" focusable="false">' +
    '<path stroke-linecap="round" d="M6 6l12 12M18 6L6 18"/></svg>';

  const CHEVRON_14_SVG =
    '<svg class="disclosure-chevron" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" aria-hidden="true" focusable="false">' +
    '<path stroke-linecap="round" stroke-linejoin="round" d="M9 6l6 6-6 6"/></svg>';

  const MAXIMIZE_12_SVG =
    '<svg class="icon-12" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true" focusable="false">' +
    '<path stroke-linecap="round" stroke-linejoin="round" d="M15 3h6v6M9 21H3v-6M21 3l-7 7M3 21l7-7"/></svg>';

  const RESTORE_12_SVG =
    '<svg class="icon-12" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true" focusable="false">' +
    '<path stroke-linecap="round" stroke-linejoin="round" d="M4 14h6v6M20 10h-6V4M14 10l7-7M10 14l-7 7"/></svg>';

  const sheetState = {
    bodyEl: null,
    env: 'prod',
    runId: '',
    detail: null,
    selectedPhaseKey: '',
    userPickedPhase: false,
    ledgerCollapsed: false,
    liveActivityMaximized: false,
    autoScrollPaused: false,
    unreadCount: 0,
    renderedRunKey: '',
    fetchController: null,
    cache: new Map(),
    boundEl: null,
  };

  function getCockpit() {
    return globalThis.HatcheryCockpit || null;
  }

  function escapeHTML(value) {
    const cockpit = getCockpit();
    if (cockpit && typeof cockpit.escapeHTML === 'function') {
      return cockpit.escapeHTML(value);
    }
    return String(value ?? '')
      .replaceAll('&', '&amp;')
      .replaceAll('<', '&lt;')
      .replaceAll('>', '&gt;')
      .replaceAll('"', '&quot;')
      .replaceAll("'", '&#39;');
  }

  function formatDuration(seconds) {
    const cockpit = getCockpit();
    if (cockpit && typeof cockpit.formatDuration === 'function') {
      return cockpit.formatDuration(seconds);
    }
    const num = Number(seconds);
    if (!Number.isFinite(num) || num < 0) {
      return '—';
    }
    return `${Math.floor(num)}s`;
  }

  function sanitizeProductURL(raw) {
    const cockpit = getCockpit();
    if (cockpit && typeof cockpit.sanitizeExternalURL === 'function') {
      return cockpit.sanitizeExternalURL(raw);
    }
    return '';
  }

  function formatUSD(amount) {
    const num = Number(amount);
    if (!Number.isFinite(num) || num < 0) {
      return '$0.00';
    }
    return `$${num.toFixed(2)}`;
  }

  function formatCompactTokens(tokens, presetLabel) {
    if (typeof presetLabel === 'string' && presetLabel.trim() !== '') {
      return presetLabel.trim();
    }
    const count = Math.max(0, Math.floor(Number(tokens) || 0));
    if (count < 1000) {
      return `${count} TOK`;
    }
    if (count < 1_000_000) {
      if (count < 10_000) {
        const val = (count / 1000).toFixed(1).replace(/\.0$/, '');
        return `${val}K TOK`;
      }
      return `${Math.round(count / 1000)}K TOK`;
    }
    const millions = (count / 1_000_000).toFixed(1).replace(/\.0$/, '');
    return `${millions}M TOK`;
  }

  function formatTimestampHMS(raw) {
    if (!raw) {
      return '--:--:--';
    }
    const date = raw instanceof Date ? raw : new Date(raw);
    if (Number.isNaN(date.getTime()) || date.getUTCFullYear() < 1971) {
      return '--:--:--';
    }
    const hh = String(date.getHours()).padStart(2, '0');
    const mm = String(date.getMinutes()).padStart(2, '0');
    const ss = String(date.getSeconds()).padStart(2, '0');
    return `${hh}:${mm}:${ss}`;
  }

  function formatWorkflowBadge(workflow) {
    const cockpit = getCockpit();
    if (cockpit && typeof cockpit.formatWorkflowBadge === 'function') {
      return cockpit.formatWorkflowBadge(workflow);
    }
    const normalized = String(workflow || '').trim().toLowerCase();
    if (normalized === 'feedback-flow') {
      return 'TRIAGE';
    }
    return normalized ? normalized.toUpperCase() : '';
  }

  function findFloorItem(detail) {
    const cockpit = getCockpit();
    const runId = String((detail && detail.run_id) || sheetState.runId || '');
    if (!runId || !cockpit || typeof cockpit.findFloorItemByRunId !== 'function') {
      return null;
    }
    return cockpit.findFloorItemByRunId(runId);
  }

  function isQueuedFloorItem(floorItem) {
    if (!floorItem || typeof floorItem !== 'object') {
      return false;
    }
    return (
      floorItem.row_state === 'queued' ||
      floorItem.state === 'queued' ||
      floorItem.is_queued === true ||
      Number(floorItem.queue_position) > 0
    );
  }

  function resolveEffectiveRunState(detail) {
    const floorItem = findFloorItem(detail);
    if (isQueuedFloorItem(floorItem)) {
      return 'queued';
    }
    if (floorItem && (floorItem.cta_kind || floorItem.badge)) {
      return 'needs_you';
    }
    const declared = String((detail && detail.run_state) || '').trim().toLowerCase();
    if (declared) {
      return declared;
    }
    const hb = String((detail && detail.heartbeat_state) || '').toLowerCase();
    if (hb === 'live' || hb === 'thinking' || hb === 'stalled') {
      return 'active';
    }
    return 'idle';
  }

  function normalizeNonActiveHeartbeat(effectiveState, floorItem) {
    if (effectiveState === 'queued') {
      const queueLabel = floorItem && floorItem.queue_badge ? String(floorItem.queue_badge) : 'QUEUED';
      return { state: 'queued', dotClass: 'dot-gold', label: queueLabel };
    }
    const stateMap = {
      needs_you: { state: 'idle', dotClass: 'dot-idle', label: 'AWAITING REVIEW' },
      testing: { state: 'idle', dotClass: 'dot-idle', label: 'IN TESTING' },
      done: { state: 'idle', dotClass: 'dot-idle', label: 'COMPLETED' },
      cancelled: { state: 'idle', dotClass: 'dot-idle', label: 'CANCELLED' },
      failed: { state: 'idle', dotClass: 'dot-coral', label: 'FAILED' },
    };
    return stateMap[effectiveState] || { state: 'idle', dotClass: 'dot-idle', label: 'IDLE' };
  }

  function normalizeHeartbeat(detail) {
    const effectiveState = resolveEffectiveRunState(detail);
    if (effectiveState !== 'active') {
      return normalizeNonActiveHeartbeat(effectiveState, findFloorItem(detail));
    }

    const state = String((detail && detail.heartbeat_state) || 'live').toLowerCase();
    const age = Number(detail && detail.heartbeat_age_seconds);
    const hasAge = Number.isFinite(age) && age > 0;
    const ageSuffix = hasAge ? ` · ${formatDuration(age).toUpperCase()} AGO` : '';
    const action = String((detail && detail.current_action) || '').trim();
    const actionAge = Number(detail && detail.action_age_seconds);
    const effectiveActionAge = Number.isFinite(actionAge) && actionAge >= 0 ? actionAge : age;
    const actionSuffix = Number.isFinite(effectiveActionAge) && effectiveActionAge > 0
      ? ` · ${formatDuration(effectiveActionAge).toUpperCase()}`
      : '';

    if (state === 'stalled') {
      return { state: 'stalled', dotClass: 'dot-coral', label: `STALLED${ageSuffix}` };
    }
    if (action) {
      const dotClass = state === 'thinking' ? 'dot-gold' : 'dot-mint';
      const normalizedState = state === 'thinking' ? 'thinking' : 'live';
      return { state: normalizedState, dotClass, label: `${action.toUpperCase()}${actionSuffix}` };
    }
    if (state === 'thinking') {
      return { state: 'thinking', dotClass: 'dot-gold', label: `THINKING${ageSuffix}` };
    }
    return { state: 'live', dotClass: 'dot-mint', label: `LIVE${ageSuffix}` };
  }

  function resolveOverviewElapsedText(detail) {
    const effectiveState = resolveEffectiveRunState(detail);
    if (effectiveState === 'queued') {
      const floorItem = findFloorItem(detail);
      if (floorItem && floorItem.wait_seconds !== undefined && floorItem.wait_seconds !== null) {
        return `Wait: ${formatDuration(floorItem.wait_seconds)}`;
      }
    }
    return formatDuration(detail && detail.elapsed_seconds);
  }

  function resolveDefaultPhaseKey(detail) {
    const phases = Array.isArray(detail && detail.phases) ? detail.phases : [];
    if (phases.length === 0) {
      return '';
    }
    const activeKey = String((detail && detail.active_phase) || '');
    if (activeKey && phases.some((p) => p.key === activeKey)) {
      return activeKey;
    }
    const activeOrFailed = phases.find((p) => p.status === 'active' || p.status === 'failed');
    if (activeOrFailed) {
      return activeOrFailed.key;
    }
    return phases[0].key;
  }

  function resolveSelectedPhase(detail) {
    const phases = Array.isArray(detail && detail.phases) ? detail.phases : [];
    if (phases.length === 0) {
      return null;
    }
    const chosen = phases.find((p) => p.key === sheetState.selectedPhaseKey);
    if (chosen) {
      return chosen;
    }
    const fallbackKey = resolveDefaultPhaseKey(detail);
    sheetState.selectedPhaseKey = fallbackKey;
    return phases.find((p) => p.key === fallbackKey) || phases[0];
  }

  /* Artifact Micro-Links (Strictly Linear & Git PRs, Uniform 22px Height) */
  function renderArtifactChip(artifact) {
    if (!artifact || typeof artifact !== 'object') {
      return '';
    }
    const kind = String(artifact.kind || '').toLowerCase();
    if (kind !== '' && !ALLOWED_ARTIFACT_KINDS.has(kind)) {
      return '';
    }
    const label = String(artifact.label || (kind ? `${kind} —` : '—'));
    const safeURL = artifact.available ? sanitizeProductURL(artifact.url) : '';

    if (artifact.available && safeURL) {
      return (
        `<a href="${escapeHTML(safeURL)}" target="_blank" rel="noopener noreferrer" ` +
        `class="artifact-chip artifact-chip--link" data-artifact-kind="${escapeHTML(kind)}">` +
          `<span>${escapeHTML(label)}</span>` +
          ARROW_10_SVG +
        '</a>'
      );
    }
    return (
      `<span class="artifact-chip artifact-chip--empty" data-artifact-kind="${escapeHTML(kind)}">` +
        `${escapeHTML(label)}` +
      '</span>'
    );
  }

  function renderSheetKickerRow(detail) {
    const issueLabel = String((detail && (detail.issue_id || detail.run_id)) || '');
    const workflow = String((detail && detail.workflow) || '').trim().toLowerCase();
    const badgeLabel = formatWorkflowBadge(workflow);
    const flowBadgeHtml = badgeLabel
      ? `<span class="flow-badge mono-font" data-workflow="${escapeHTML(workflow)}">${escapeHTML(badgeLabel)}</span>`
      : '';
    return (
      '<div class="sheet-kicker-row">' +
        `<span class="sheet-issue-id mono-font">${escapeHTML(issueLabel)}</span>` +
        flowBadgeHtml +
      '</div>'
    );
  }

  function renderArtifactStrip(detail) {
    const artifacts = Array.isArray(detail && detail.artifacts) ? detail.artifacts : [];
    const chips = [];
    for (const artifact of artifacts) {
      const html = renderArtifactChip(artifact);
      if (html) {
        chips.push(html);
      }
    }
    return `<div class="sheet-id-strip">${chips.join('')}</div>`;
  }

  /* Overview Metadata Strip */
  function renderOverviewStrip(detail) {
    const hb = normalizeHeartbeat(detail);
    const elapsed = resolveOverviewElapsedText(detail);
    const cost = formatUSD(detail && detail.total_cost_usd);
    const tokens = formatCompactTokens(detail && detail.total_tokens, detail && detail.total_tokens_label);

    return (
      '<div class="sheet-meta-strip mono-font tabular" data-overview-strip>' +
        `<div class="sheet-heartbeat" data-heartbeat-state="${escapeHTML(hb.state)}">` +
          `<span class="${hb.dotClass}" data-heartbeat-dot aria-hidden="true"></span>` +
          `<span data-heartbeat-label>${escapeHTML(hb.label)}</span>` +
        '</div>' +
        `<span class="sheet-meta-elapsed" data-run-elapsed>${escapeHTML(elapsed)}</span>` +
        '<span aria-hidden="true">·</span>' +
        `<span class="sheet-meta-cost" data-run-cost>${escapeHTML(cost)}</span>` +
        `<span class="sheet-meta-tokens" data-run-tokens>${escapeHTML(tokens)}</span>` +
      '</div>'
    );
  }

  function renderSheetHeader(detail) {
    const title = String((detail && detail.title) || 'Untitled work item');
    return (
      '<div class="sheet-header" data-sheet-header>' +
        '<div class="sheet-header-top">' +
          renderSheetKickerRow(detail) +
          `<h2 class="sheet-title display-font">${escapeHTML(title)}</h2>` +
          renderArtifactStrip(detail) +
        '</div>' +
        renderOverviewStrip(detail) +
      '</div>'
    );
  }

  /* Clickable Multi-Phase Horizontal Index */
  function phaseTabClass(phase, isSelected) {
    const classes = ['phase-tab'];
    if (isSelected) {
      classes.push('phase-tab--selected');
      return classes.join(' ');
    }
    if (phase.status === 'done') {
      classes.push('phase-tab--done');
    } else if (phase.status === 'active') {
      classes.push('phase-tab--active');
    } else if (phase.status === 'failed') {
      classes.push('phase-tab--failed');
    }
    return classes.join(' ');
  }

  function renderPhaseTabs(detail) {
    const phases = Array.isArray(detail && detail.phases) ? detail.phases : [];
    if (phases.length === 0) {
      return '';
    }
    const selectedPhase = resolveSelectedPhase(detail);
    const selectedKey = selectedPhase ? selectedPhase.key : '';
    const tabs = [];

    for (const phase of phases) {
      const isSelected = phase.key === selectedKey;
      const baseLabel = String(phase.label || phase.key || '');
      const displayLabel = phase.status === 'done' ? `${baseLabel} ✓` : baseLabel;
      tabs.push(
        `<button type="button" role="tab" class="${phaseTabClass(phase, isSelected)}" ` +
        `data-phase-key="${escapeHTML(phase.key)}" ` +
        `data-phase-status="${escapeHTML(phase.status || 'pending')}" ` +
        `aria-selected="${isSelected ? 'true' : 'false'}">` +
          `${escapeHTML(displayLabel)}` +
        '</button>'
      );
    }
    return `<div class="phase-tabs mono-font" role="tablist" aria-label="Run phases" data-phase-tabs>${tabs.join('')}</div>`;
  }

  /* Per-Step Ledger & Foldable Adversary Feedback Drawer */
  function renderStepIndicator(stepState) {
    if (stepState === 'done') {
      return `<div class="step-check ledger-step-indicator" data-step-indicator="done">${CHECK_10_SVG}</div>`;
    }
    if (stepState === 'active' || stepState === 'running') {
      return (
        '<div class="step-active ledger-step-indicator" data-step-indicator="active">' +
          '<div class="step-active-inner" data-step-active-inner></div>' +
        '</div>'
      );
    }
    if (stepState === 'failed') {
      return `<div class="step-failed ledger-step-indicator" data-step-indicator="failed">${CROSS_10_SVG}</div>`;
    }
    return '<div class="step-pending ledger-step-indicator" data-step-indicator="pending"></div>';
  }

  function renderStepDiffMarkup(step) {
    const added = Number(step.lines_added) || 0;
    const deleted = Number(step.lines_deleted) || 0;
    if (added <= 0 && deleted <= 0) {
      return '';
    }
    return (
      `<span class="diff-add">+${added}</span> ` +
      `<span class="diff-del">-${deleted}</span> lines`
    );
  }

  function renderStepMetaLine(step) {
    const parts = [];
    const diffHtml = renderStepDiffMarkup(step);
    if (diffHtml) {
      parts.push(diffHtml);
    } else if (step.path) {
      parts.push(escapeHTML(step.path));
    }
    if (step.subtitle && step.subtitle !== step.path) {
      parts.push(escapeHTML(step.subtitle));
    }
    if (step.model) {
      parts.push(escapeHTML(step.model));
    }
    if (Number(step.cost_usd) > 0) {
      parts.push(escapeHTML(formatUSD(step.cost_usd)));
    }
    if (parts.length === 0) {
      return '';
    }
    return `<div class="step-meta mono-font tabular">${parts.join(' · ')}</div>`;
  }

  function renderStepFailureCallout(failureSummary) {
    if (!failureSummary) {
      return '';
    }
    return (
      '<div class="step-failure-callout mono-font">' +
        '<span class="step-failure-tag">FAILURE</span>' +
        `<span class="step-failure-msg">${escapeHTML(failureSummary)}</span>` +
      '</div>'
    );
  }

  function renderFindingLocation(finding) {
    if (!finding.path && !finding.severity) {
      return '';
    }
    const segments = [];
    if (finding.severity) {
      segments.push(String(finding.severity).toUpperCase());
    }
    if (finding.path) {
      const linePart = Number(finding.line) > 0 ? `:${finding.line}` : '';
      segments.push(`${finding.path}${linePart}`);
    }
    return `<span class="adversary-finding-loc mono-font">${escapeHTML(segments.join(' · '))}</span>`;
  }

  function renderAdversaryFindingsList(findings) {
    const rows = [];
    let index = 0;
    for (const finding of findings) {
      index += 1;
      const locHtml = renderFindingLocation(finding);
      rows.push(
        '<div class="adversary-finding">' +
          `<span class="adversary-finding-num mono-font tabular">${index}.</span>` +
          '<div class="adversary-finding-body">' +
            locHtml +
            `<span class="adversary-finding-msg">&ldquo;${escapeHTML(finding.message)}&rdquo;</span>` +
          '</div>' +
        '</div>'
      );
    }
    return rows.join('');
  }

  function renderAdversaryStepBody(step, openDrawerIds) {
    const count = step.findings.length;
    const noun = count === 1 ? 'finding' : 'findings';
    const summaryLabel = step.resolution === 'auto_approved_minor_ignored'
      ? `Adversary Feedback · ${count} minor ${noun} ignored by author`
      : `Adversary Feedback · ${count} ${noun} addressed`;
    const metaParts = [];
    if (step.model) {
      metaParts.push(step.model);
    }
    if (Number(step.cost_usd) > 0) {
      metaParts.push(formatUSD(step.cost_usd));
    }
    const metaText = metaParts.join(' · ');
    const isOpen = openDrawerIds.has(String(step.id || ''));

    return (
      '<div class="step-body">' +
        `<details class="adversary-drawer" data-drawer-step-id="${escapeHTML(step.id || '')}"${isOpen ? ' open' : ''}>` +
          '<summary class="adversary-summary">' +
            '<div class="adversary-summary-left">' +
              CHEVRON_14_SVG +
              `<span class="adversary-summary-title">${escapeHTML(summaryLabel)}</span>` +
            '</div>' +
            (metaText ? `<span class="adversary-summary-meta mono-font tabular">${escapeHTML(metaText)}</span>` : '') +
          '</summary>' +
          '<div class="adversary-well">' +
            renderAdversaryFindingsList(step.findings) +
          '</div>' +
        '</details>' +
        renderStepFailureCallout(step.failure_summary) +
      '</div>'
    );
  }

  function renderStandardStepBody(step) {
    const durationNum = Number(step.duration_seconds);
    const durationHtml =
      Number.isFinite(durationNum) && durationNum > 0
        ? `<span class="step-duration mono-font tabular">${escapeHTML(formatDuration(durationNum))}</span>`
        : '';

    return (
      '<div class="step-body">' +
        '<div class="step-top">' +
          `<span class="step-title">${escapeHTML(step.title || step.id || 'Step')}</span>` +
          durationHtml +
        '</div>' +
        renderStepMetaLine(step) +
        renderStepFailureCallout(step.failure_summary) +
      '</div>'
    );
  }

  function normalizeStepState(raw) {
    const normalized = String(raw || 'pending').toLowerCase();
    if (normalized === 'running') {
      return 'active';
    }
    if (normalized === 'done' || normalized === 'active' || normalized === 'failed') {
      return normalized;
    }
    return 'pending';
  }

  function renderLedgerStep(step, openDrawerIds) {
    const state = normalizeStepState(step.state);
    const hasFindings = Array.isArray(step.findings) && step.findings.length > 0;
    const bodyHtml = hasFindings
      ? renderAdversaryStepBody(step, openDrawerIds)
      : renderStandardStepBody(step);

    return (
      `<div class="ledger-step ledger-step--${state}" data-step-id="${escapeHTML(step.id || '')}" data-step-state="${state}">` +
        renderStepIndicator(state) +
        bodyHtml +
      '</div>'
    );
  }

  function collectOpenDrawerIds(rootEl) {
    const ids = new Set();
    if (!rootEl) {
      return ids;
    }
    const openDrawers = rootEl.querySelectorAll('details.adversary-drawer[open]');
    for (const drawer of openDrawers) {
      if (drawer.dataset.drawerStepId) {
        ids.add(drawer.dataset.drawerStepId);
      }
    }
    return ids;
  }

  function formatLedgerSummary(steps) {
    const total = Array.isArray(steps) ? steps.length : 0;
    if (total === 0) {
      return '0 steps';
    }
    let doneCount = 0;
    let currentStep = null;
    for (const step of steps) {
      const state = normalizeStepState(step && step.state);
      if (state === 'done') {
        doneCount += 1;
      } else if (!currentStep && (state === 'active' || state === 'failed')) {
        currentStep = step;
      }
    }
    const baseCount = `${doneCount}/${total}`;
    if (currentStep) {
      const label = String(currentStep.title || currentStep.id || '').trim();
      if (label) {
        return `${baseCount} · ${label}`;
      }
    }
    return `${baseCount} steps`;
  }

  function renderLedgerHeadingButton(heading, summaryText) {
    const expanded = sheetState.ledgerCollapsed ? 'false' : 'true';
    return (
      '<h3 class="ledger-heading mono-font">' +
        `<button type="button" class="ledger-toggle-btn" data-ledger-toggle aria-expanded="${expanded}">` +
          '<span class="ledger-toggle-left">' +
            CHEVRON_14_SVG +
            `<span class="ledger-heading-title">${escapeHTML(heading)}</span>` +
          '</span>' +
          `<span class="ledger-heading-summary tabular" data-ledger-summary>${escapeHTML(summaryText)}</span>` +
        '</button>' +
      '</h3>'
    );
  }

  function renderPhaseLedgerInner(phase, openDrawerIds) {
    const hiddenAttr = sheetState.ledgerCollapsed ? ' hidden' : '';
    if (!phase) {
      return (
        renderLedgerHeadingButton('Phase Ledger', '0 steps') +
        `<div class="ledger-empty mono-font"${hiddenAttr}>No phase steps recorded yet.</div>`
      );
    }
    const heading = String(phase.title || `${phase.label || phase.key} Phase Ledger`);
    const steps = Array.isArray(phase.steps) ? phase.steps : [];
    if (steps.length === 0) {
      return (
        renderLedgerHeadingButton(heading, '0 steps') +
        `<div class="ledger-empty mono-font"${hiddenAttr}>Waiting for phase steps...</div>`
      );
    }

    const items = [];
    for (const step of steps) {
      items.push(renderLedgerStep(step, openDrawerIds));
    }
    return (
      renderLedgerHeadingButton(heading, formatLedgerSummary(steps)) +
      `<div class="ledger-timeline"${hiddenAttr}>` +
        '<div class="ledger-rail" aria-hidden="true"></div>' +
        items.join('') +
      '</div>'
    );
  }

  function renderPhaseLedgerSection(detail, openDrawerIds) {
    const phase = resolveSelectedPhase(detail);
    const collapsedClass = sheetState.ledgerCollapsed ? ' phase-ledger--collapsed' : '';
    return (
      `<div class="phase-ledger${collapsedClass}" data-phase-ledger ` +
      `data-phase-key="${escapeHTML(phase ? phase.key : '')}" ` +
      `data-ledger-collapsed="${sheetState.ledgerCollapsed ? 'true' : 'false'}">` +
        renderPhaseLedgerInner(phase, openDrawerIds) +
      '</div>'
    );
  }

  /* Semantic-Only LIVE ACTIVITY Inset Panel */
  function resolveActivityKindClass(kind, exitCode) {
    const upper = String(kind || 'FOCUS').toUpperCase();
    if (upper === 'VERIFY') {
      const hasNonZeroExit =
        exitCode !== null && exitCode !== undefined && Number(exitCode) !== 0;
      return hasNonZeroExit ? 'activity-kind--verify-fail' : 'activity-kind--verify';
    }
    if (upper === 'READ') {
      return 'activity-kind--read';
    }
    if (upper === 'EDIT') {
      return 'activity-kind--edit';
    }
    if (upper === 'VERDICT') {
      return 'activity-kind--verdict';
    }
    return 'activity-kind--focus';
  }

  function resolveActivitySummary(entry) {
    const text = String((entry && (entry.summary || entry.command)) || '').trim();
    const upperKind = String((entry && entry.kind) || '').toUpperCase();
    const exitCode = entry ? entry.exit_code : null;
    const isVerifyFail =
      upperKind === 'VERIFY' &&
      exitCode !== null &&
      exitCode !== undefined &&
      Number(exitCode) !== 0;

    if (isVerifyFail && !text.toLowerCase().includes('exit')) {
      return `${text} (exit ${Number(exitCode)})`.trim();
    }
    return text || '—';
  }

  function renderActivityRowHTML(entry, animate) {
    const ts = formatTimestampHMS(entry && entry.timestamp);
    const kind = String((entry && entry.kind) || 'FOCUS').toUpperCase();
    const kindClass = resolveActivityKindClass(kind, entry && entry.exit_code);
    const summary = resolveActivitySummary(entry);
    const rowClass = animate ? 'activity-row stream-entry' : 'activity-row';

    return (
      `<div class="${rowClass}" data-activity-kind="${escapeHTML(kind)}">` +
        `<span class="activity-ts">${escapeHTML(ts)}</span>` +
        `<span class="activity-kind ${kindClass}">${escapeHTML(kind)}</span>` +
        `<span class="activity-text">${escapeHTML(summary)}</span>` +
      '</div>'
    );
  }

  function formatSlotLabel(detail, floorItem) {
    const slot = String((floorItem && floorItem.slot) || (detail && detail.slot) || '').toLowerCase();
    return slot === 'macos_ios' ? 'macOS/iOS' : 'Linux VM';
  }

  function resolveActivityPanelMeta(detail, entriesCount) {
    const effectiveState = resolveEffectiveRunState(detail);
    if (effectiveState === 'active') {
      const hb = normalizeHeartbeat(detail);
      return {
        title: 'LIVE ACTIVITY',
        dotClass: hb.dotClass,
        emptyText: 'Waiting for semantic activity...',
      };
    }
    if (effectiveState === 'queued') {
      const floorItem = findFloorItem(detail);
      const slotLabel = formatSlotLabel(detail, floorItem);
      const queueContext = (floorItem && (floorItem.current_status || floorItem.queue_badge)) || 'Queued';
      return {
        title: entriesCount > 0 ? 'PRIOR PHASE ACTIVITY · QUEUED FOR SLOT' : 'ACTIVITY LOG · QUEUED FOR SLOT',
        dotClass: 'dot-idle',
        emptyText: `Waiting for ${slotLabel} slot (${queueContext}) — live activity begins once execution claims the slot.`,
      };
    }
    if (effectiveState === 'needs_you') {
      return {
        title: 'RECORDED ACTIVITY',
        dotClass: 'dot-idle',
        emptyText: 'Paused awaiting review — live activity resumes when execution continues.',
      };
    }
    return {
      title: 'RECORDED ACTIVITY',
      dotClass: 'dot-idle',
      emptyText: 'No recorded semantic activity for this run.',
    };
  }

  function renderMaximizeButtonHTML(maximized) {
    return (
      '<button type="button" class="live-activity-maximize-btn mono-font" data-live-maximize-toggle ' +
      `aria-pressed="${maximized ? 'true' : 'false'}" ` +
      `aria-label="${maximized ? 'Restore live activity panel' : 'Maximize live activity panel'}" ` +
      `title="${maximized ? 'Restore' : 'Maximize'}">` +
        (maximized ? RESTORE_12_SVG : MAXIMIZE_12_SVG) +
        `<span>${maximized ? 'RESTORE' : 'MAXIMIZE'}</span>` +
      '</button>'
    );
  }

  function renderLiveActivityPanel(detail) {
    const entries = Array.isArray(detail && detail.live_activity) ? detail.live_activity : [];
    const panelMeta = resolveActivityPanelMeta(detail, entries.length);
    const rowsHtml =
      entries.length > 0
        ? entries.map((entry) => renderActivityRowHTML(entry, false)).join('')
        : `<div class="live-activity-empty" data-live-empty>${escapeHTML(panelMeta.emptyText)}</div>`;

    return (
      '<div class="live-activity-panel stream-panel" data-live-activity-panel>' +
        '<div class="live-activity-header stream-border mono-font">' +
          '<span class="live-activity-title">' +
            `<span class="${panelMeta.dotClass}" data-live-activity-dot aria-hidden="true"></span>` +
            `<span data-live-activity-title>${escapeHTML(panelMeta.title)}</span>` +
          '</span>' +
          renderMaximizeButtonHTML(sheetState.liveActivityMaximized) +
        '</div>' +
        '<div class="live-activity-scroll-wrap">' +
          '<div class="live-activity-feed mono-font tabular" data-live-feed role="log" aria-live="polite" aria-relevant="additions">' +
            rowsHtml +
          '</div>' +
          '<button type="button" class="jump-to-live-btn mono-font tabular" data-jump-to-live hidden>' +
            '↓ Jump to live (0 new)' +
          '</button>' +
        '</div>' +
      '</div>'
    );
  }

  /* Smart Scroll-Lock Mechanics */
  function isNearBottom(feedEl) {
    if (!feedEl) {
      return true;
    }
    return feedEl.scrollHeight - feedEl.scrollTop - feedEl.clientHeight <= SCROLL_LOCK_THRESHOLD_PX;
  }

  function updateJumpButton(rootEl) {
    if (!rootEl) {
      return;
    }
    const btn = rootEl.querySelector('[data-jump-to-live]');
    if (!btn) {
      return;
    }
    if (!sheetState.autoScrollPaused) {
      btn.hidden = true;
      return;
    }
    const label =
      sheetState.unreadCount > 0
        ? `↓ Jump to live (${sheetState.unreadCount} new)`
        : '↓ Jump to live (0 new)';
    btn.textContent = label;
    btn.hidden = false;
  }

  function scrollFeedToBottom(rootEl) {
    if (!rootEl) {
      return;
    }
    const feedEl = rootEl.querySelector('[data-live-feed]');
    if (!feedEl) {
      return;
    }
    feedEl.scrollTop = feedEl.scrollHeight;
  }

  function handleLiveFeedScroll() {
    if (!sheetState.bodyEl) {
      return;
    }
    const feedEl = sheetState.bodyEl.querySelector('[data-live-feed]');
    if (!feedEl) {
      return;
    }
    if (isNearBottom(feedEl)) {
      sheetState.autoScrollPaused = false;
      sheetState.unreadCount = 0;
    } else {
      sheetState.autoScrollPaused = true;
    }
    updateJumpButton(sheetState.bodyEl);
  }

  function bindLiveFeedScrollListener(rootEl) {
    if (!rootEl) {
      return;
    }
    const feedEl = rootEl.querySelector('[data-live-feed]');
    if (feedEl && !feedEl.dataset.scrollBound) {
      feedEl.dataset.scrollBound = 'true';
      feedEl.addEventListener('scroll', handleLiveFeedScroll, { passive: true });
    }
  }

  function applySheetViewState(bodyEl) {
    if (!bodyEl) {
      return;
    }
    bodyEl.classList.toggle('is-ledger-collapsed', sheetState.ledgerCollapsed);
    bodyEl.classList.toggle('is-live-activity-maximized', sheetState.liveActivityMaximized);
    bodyEl.dataset.ledgerCollapsed = sheetState.ledgerCollapsed ? 'true' : 'false';
    bodyEl.dataset.liveMaximized = sheetState.liveActivityMaximized ? 'true' : 'false';
  }

  function clearSheetViewState(bodyEl) {
    if (!bodyEl) {
      return;
    }
    bodyEl.classList.remove('is-ledger-collapsed', 'is-live-activity-maximized');
    delete bodyEl.dataset.ledgerCollapsed;
    delete bodyEl.dataset.liveMaximized;
  }

  function syncMaximizeButton(bodyEl) {
    if (!bodyEl) {
      return;
    }
    const btn = bodyEl.querySelector('[data-live-maximize-toggle]');
    if (!btn) {
      return;
    }
    const maximized = sheetState.liveActivityMaximized;
    btn.setAttribute('aria-pressed', maximized ? 'true' : 'false');
    btn.setAttribute('aria-label', maximized ? 'Restore live activity panel' : 'Maximize live activity panel');
    btn.setAttribute('title', maximized ? 'Restore' : 'Maximize');
    btn.innerHTML =
      (maximized ? RESTORE_12_SVG : MAXIMIZE_12_SVG) +
      `<span>${maximized ? 'RESTORE' : 'MAXIMIZE'}</span>`;
  }

  /* Placeholder, Loading & Error States */
  function renderEmptyState(bodyEl) {
    clearSheetViewState(bodyEl);
    sheetState.renderedRunKey = '';
    bodyEl.dataset.runId = '';
    bodyEl.innerHTML =
      CORNERS_HTML +
      '<div class="sheet-placeholder">' +
        '<div class="sheet-placeholder-kicker mono-font">INSPECTION SHEET</div>' +
        '<h2 class="sheet-placeholder-title display-font">No work item selected</h2>' +
        '<p class="sheet-placeholder-copy">' +
          'Select a row from the dispatch floor to inspect its phase ledger, artifact links, and live activity.' +
        '</p>' +
      '</div>';
  }

  function resolvePreviewMetadata(runId) {
    const cockpit = getCockpit();
    const item =
      cockpit && typeof cockpit.findFloorItemByRunId === 'function'
        ? cockpit.findFloorItemByRunId(runId)
        : null;
    return {
      issueLabel: (item && item.issue_id) || runId,
      title: (item && item.title) || 'Loading work item...',
    };
  }

  function renderLoadingState(bodyEl, runId) {
    clearSheetViewState(bodyEl);
    sheetState.renderedRunKey = '';
    bodyEl.dataset.runId = runId;
    const preview = resolvePreviewMetadata(runId);
    bodyEl.innerHTML =
      CORNERS_HTML +
      '<div class="sheet-placeholder">' +
        `<div class="sheet-placeholder-kicker mono-font">${escapeHTML(preview.issueLabel)}</div>` +
        `<h2 class="sheet-placeholder-title display-font">${escapeHTML(preview.title)}</h2>` +
        '<p class="sheet-placeholder-copy">Loading phase ledger, artifacts, and live activity...</p>' +
      '</div>';
  }

  function renderErrorState(bodyEl, runId, message) {
    clearSheetViewState(bodyEl);
    sheetState.renderedRunKey = '';
    bodyEl.dataset.runId = runId;
    const preview = resolvePreviewMetadata(runId);
    bodyEl.innerHTML =
      CORNERS_HTML +
      '<div class="sheet-placeholder">' +
        `<div class="sheet-placeholder-kicker mono-font">${escapeHTML(preview.issueLabel)}</div>` +
        `<h2 class="sheet-placeholder-title display-font">${escapeHTML(preview.title)}</h2>` +
        '<div class="sheet-error-box mono-font" role="alert">' +
          `<span>${escapeHTML(message || 'Unable to load inspection sheet.')}</span>` +
          '<button type="button" class="sheet-retry-btn" data-sheet-retry>RETRY</button>' +
        '</div>' +
      '</div>';
  }

  /* Full Render & In-Place Patch Updates */
  function renderFullSheet(bodyEl, detail) {
    const openDrawerIds = collectOpenDrawerIds(bodyEl);
    const runKey = `${detail.env || sheetState.env}:${detail.run_id || sheetState.runId}`;
    const isNewRun = sheetState.renderedRunKey !== runKey;

    if (isNewRun) {
      sheetState.autoScrollPaused = false;
      sheetState.unreadCount = 0;
    }

    const phase = resolveSelectedPhase(detail);
    bodyEl.dataset.runId = String(detail.run_id || sheetState.runId);
    bodyEl.dataset.env = String(detail.env || sheetState.env);
    bodyEl.dataset.activePhase = String(detail.active_phase || '');
    bodyEl.dataset.selectedPhase = String(phase ? phase.key : '');

    bodyEl.innerHTML =
      CORNERS_HTML +
      renderSheetHeader(detail) +
      renderPhaseTabs(detail) +
      renderPhaseLedgerSection(detail, openDrawerIds) +
      renderLiveActivityPanel(detail);

    sheetState.renderedRunKey = runKey;
    applySheetViewState(bodyEl);
    bindLiveFeedScrollListener(bodyEl);
    if (!sheetState.autoScrollPaused) {
      scrollFeedToBottom(bodyEl);
    }
    updateJumpButton(bodyEl);
  }

  function updateHeartbeatElements(bodyEl, detail) {
    const hb = normalizeHeartbeat(detail);
    const entries = Array.isArray(detail && detail.live_activity) ? detail.live_activity : [];
    const panelMeta = resolveActivityPanelMeta(detail, entries.length);
    const hbWrap = bodyEl.querySelector('[data-heartbeat-state]');
    const hbDot = bodyEl.querySelector('[data-heartbeat-dot]');
    const hbLabel = bodyEl.querySelector('[data-heartbeat-label]');
    const liveDot = bodyEl.querySelector('[data-live-activity-dot]');
    const liveTitle = bodyEl.querySelector('[data-live-activity-title]');
    const liveEmpty = bodyEl.querySelector('[data-live-empty]');

    if (hbWrap) {
      hbWrap.dataset.heartbeatState = hb.state;
    }
    if (hbDot) {
      hbDot.className = hb.dotClass;
    }
    if (hbLabel) {
      hbLabel.textContent = hb.label;
    }
    if (liveDot) {
      liveDot.className = panelMeta.dotClass;
    }
    if (liveTitle) {
      liveTitle.textContent = panelMeta.title;
    }
    if (liveEmpty) {
      liveEmpty.textContent = panelMeta.emptyText;
    }
  }

  function triggerCostWash(costEl) {
    costEl.classList.remove('cost-updated');
    if (typeof globalThis.requestAnimationFrame === 'function') {
      globalThis.requestAnimationFrame(() => {
        costEl.classList.add('cost-updated');
      });
    } else {
      costEl.classList.add('cost-updated');
    }
  }

  function updateMetricElements(bodyEl, detail, prevCost) {
    const elapsedEl = bodyEl.querySelector('[data-run-elapsed]');
    if (elapsedEl) {
      elapsedEl.textContent = resolveOverviewElapsedText(detail);
    }

    const costEl = bodyEl.querySelector('[data-run-cost]');
    if (costEl) {
      const nextCost = Number(detail.total_cost_usd) || 0;
      costEl.textContent = formatUSD(nextCost);
      if (nextCost > prevCost) {
        triggerCostWash(costEl);
      }
    }

    const tokensEl = bodyEl.querySelector('[data-run-tokens]');
    if (tokensEl) {
      tokensEl.textContent = formatCompactTokens(detail.total_tokens, detail.total_tokens_label);
    }
  }

  function updateOverviewElementsInPlace(bodyEl, detail, prevCost) {
    updateHeartbeatElements(bodyEl, detail);
    updateMetricElements(bodyEl, detail, prevCost);
  }

  function syncNewTailActivities(prevEntries, nextEntries) {
    if (!Array.isArray(nextEntries) || nextEntries.length <= prevEntries.length) {
      return;
    }
    const tail = nextEntries.slice(prevEntries.length);
    appendActivityEntriesToDOM(tail, true);
  }

  function patchHeaderElements(headerEl, nextDetail) {
    const kickerEl = headerEl.querySelector('.sheet-kicker-row');
    if (kickerEl) {
      kickerEl.outerHTML = renderSheetKickerRow(nextDetail);
    }
    const titleEl = headerEl.querySelector('.sheet-title');
    if (titleEl && nextDetail.title) {
      titleEl.textContent = nextDetail.title;
    }
    const stripEl = headerEl.querySelector('.sheet-id-strip');
    if (stripEl) {
      stripEl.outerHTML = renderArtifactStrip(nextDetail);
    }
  }

  function patchSheetInPlace(bodyEl, nextDetail, prevDetail) {
    const openDrawerIds = collectOpenDrawerIds(bodyEl);
    const prevCost = Number(prevDetail && prevDetail.total_cost_usd) || 0;

    if (!sheetState.userPickedPhase) {
      sheetState.selectedPhaseKey = resolveDefaultPhaseKey(nextDetail);
    }

    const headerEl = bodyEl.querySelector('[data-sheet-header]');
    const ledgerEl = bodyEl.querySelector('[data-phase-ledger]');
    if (!headerEl || !ledgerEl) {
      renderFullSheet(bodyEl, nextDetail);
      return;
    }

    patchHeaderElements(headerEl, nextDetail);
    updateOverviewElementsInPlace(bodyEl, nextDetail, prevCost);

    const tabsEl = bodyEl.querySelector('[data-phase-tabs]');
    if (tabsEl) {
      tabsEl.outerHTML = renderPhaseTabs(nextDetail);
    }
    const phase = resolveSelectedPhase(nextDetail);
    ledgerEl.dataset.phaseKey = phase ? phase.key : '';
    ledgerEl.dataset.ledgerCollapsed = sheetState.ledgerCollapsed ? 'true' : 'false';
    ledgerEl.classList.toggle('phase-ledger--collapsed', sheetState.ledgerCollapsed);
    ledgerEl.innerHTML = renderPhaseLedgerInner(phase, openDrawerIds);

    bodyEl.dataset.activePhase = String(nextDetail.active_phase || '');
    bodyEl.dataset.selectedPhase = String(phase ? phase.key : '');
    applySheetViewState(bodyEl);
    syncMaximizeButton(bodyEl);

    const prevActivities = Array.isArray(prevDetail && prevDetail.live_activity)
      ? prevDetail.live_activity
      : [];
    syncNewTailActivities(prevActivities, nextDetail.live_activity);
  }

  function switchPhaseView(phaseKey) {
    if (!sheetState.bodyEl || !sheetState.detail) {
      return;
    }
    const phases = Array.isArray(sheetState.detail.phases) ? sheetState.detail.phases : [];
    const target = phases.find((p) => p.key === phaseKey);
    if (!target) {
      return;
    }

    sheetState.selectedPhaseKey = target.key;
    sheetState.userPickedPhase = true;
    sheetState.bodyEl.dataset.selectedPhase = target.key;

    const tabButtons = sheetState.bodyEl.querySelectorAll('[data-phase-tabs] [data-phase-key]');
    for (const btn of tabButtons) {
      const selected = btn.dataset.phaseKey === target.key;
      const status = btn.dataset.phaseStatus || 'pending';
      btn.className = phaseTabClass({ status }, selected);
      btn.setAttribute('aria-selected', selected ? 'true' : 'false');
    }

    const ledgerEl = sheetState.bodyEl.querySelector('[data-phase-ledger]');
    if (ledgerEl) {
      ledgerEl.dataset.phaseKey = target.key;
      ledgerEl.dataset.ledgerCollapsed = sheetState.ledgerCollapsed ? 'true' : 'false';
      ledgerEl.classList.toggle('phase-ledger--collapsed', sheetState.ledgerCollapsed);
      ledgerEl.innerHTML = renderPhaseLedgerInner(target, new Set());
    }
  }

  function togglePhaseLedger() {
    if (!sheetState.bodyEl) {
      return;
    }
    sheetState.ledgerCollapsed = !sheetState.ledgerCollapsed;
    const ledgerEl = sheetState.bodyEl.querySelector('[data-phase-ledger]');
    if (ledgerEl) {
      ledgerEl.classList.toggle('phase-ledger--collapsed', sheetState.ledgerCollapsed);
      ledgerEl.dataset.ledgerCollapsed = sheetState.ledgerCollapsed ? 'true' : 'false';
      const toggleBtn = ledgerEl.querySelector('[data-ledger-toggle]');
      if (toggleBtn) {
        toggleBtn.setAttribute('aria-expanded', sheetState.ledgerCollapsed ? 'false' : 'true');
      }
      const timeline = ledgerEl.querySelector('.ledger-timeline');
      if (timeline) {
        timeline.hidden = sheetState.ledgerCollapsed;
      }
      const emptyEl = ledgerEl.querySelector('.ledger-empty');
      if (emptyEl) {
        emptyEl.hidden = sheetState.ledgerCollapsed;
      }
    }
    applySheetViewState(sheetState.bodyEl);
    if (!sheetState.autoScrollPaused) {
      scrollFeedToBottom(sheetState.bodyEl);
    }
    updateJumpButton(sheetState.bodyEl);
  }

  function toggleLiveActivityMaximize() {
    if (!sheetState.bodyEl) {
      return;
    }
    sheetState.liveActivityMaximized = !sheetState.liveActivityMaximized;
    applySheetViewState(sheetState.bodyEl);
    syncMaximizeButton(sheetState.bodyEl);
    if (!sheetState.autoScrollPaused) {
      scrollFeedToBottom(sheetState.bodyEl);
    }
    updateJumpButton(sheetState.bodyEl);
  }

  /* Live Activity Append Hook (Used by SAC-430 SSE Module) */
  function appendActivityEntriesToDOM(entries, animate) {
    if (!sheetState.bodyEl || !Array.isArray(entries) || entries.length === 0) {
      return false;
    }
    const feedEl = sheetState.bodyEl.querySelector('[data-live-feed]');
    if (!feedEl) {
      return false;
    }
    const emptyEl = feedEl.querySelector('[data-live-empty]');
    if (emptyEl) {
      emptyEl.remove();
    }

    const wasNearBottom = !sheetState.autoScrollPaused && isNearBottom(feedEl);
    const fragment = document.createElement('div');
    fragment.innerHTML = entries.map((e) => renderActivityRowHTML(e, animate)).join('');
    while (fragment.firstChild) {
      feedEl.append(fragment.firstChild);
    }

    if (wasNearBottom) {
      feedEl.scrollTop = feedEl.scrollHeight;
      sheetState.unreadCount = 0;
    } else {
      sheetState.autoScrollPaused = true;
      sheetState.unreadCount += entries.length;
    }
    updateJumpButton(sheetState.bodyEl);
    return true;
  }

  function appendLiveActivity(entryOrList, options) {
    if (!entryOrList) {
      return false;
    }
    if (options && options.runId && String(options.runId) !== sheetState.runId) {
      return false;
    }
    const entries = Array.isArray(entryOrList) ? entryOrList : [entryOrList];
    if (entries.length === 0) {
      return false;
    }
    if (sheetState.detail) {
      if (!Array.isArray(sheetState.detail.live_activity)) {
        sheetState.detail.live_activity = [];
      }
      for (const entry of entries) {
        sheetState.detail.live_activity.push(entry);
      }
    }
    return appendActivityEntriesToDOM(entries, true);
  }

  function updateRunDetail(runDetail) {
    if (!runDetail || typeof runDetail !== 'object' || !sheetState.bodyEl) {
      return false;
    }
    const detailRunId = String(runDetail.run_id || '');
    if (detailRunId && sheetState.runId && detailRunId !== sheetState.runId) {
      return false;
    }
    const env = String(runDetail.env || sheetState.env || 'prod');
    const runId = detailRunId || sheetState.runId;
    const cacheKey = `${env}:${runId}`;
    const prevDetail = sheetState.detail;

    sheetState.detail = runDetail;
    sheetState.cache.set(cacheKey, runDetail);

    if (sheetState.renderedRunKey === cacheKey && prevDetail) {
      patchSheetInPlace(sheetState.bodyEl, runDetail, prevDetail);
    } else {
      sheetState.selectedPhaseKey = resolveDefaultPhaseKey(runDetail);
      renderFullSheet(sheetState.bodyEl, runDetail);
    }
    return true;
  }

  function getActiveRunDetail() {
    return sheetState.detail;
  }

  /* Run Detail Fetching */
  function abortActiveFetch() {
    if (sheetState.fetchController) {
      sheetState.fetchController.abort();
      sheetState.fetchController = null;
    }
  }

  function isCurrentSelection(runId, env) {
    return sheetState.runId === runId && sheetState.env === env;
  }

  function handleRunFetchFailure(err, runId, env) {
    if (err && err.name === 'AbortError') {
      return;
    }
    if (isCurrentSelection(runId, env) && sheetState.bodyEl) {
      const msg = err && err.message ? err.message : 'Unable to load inspection sheet.';
      renderErrorState(sheetState.bodyEl, runId, msg);
    }
  }

  async function fetchRunDetail(runId, env) {
    abortActiveFetch();
    const controller = new AbortController();
    sheetState.fetchController = controller;

    const url = `/api/v1/runs/${encodeURIComponent(runId)}?env=${encodeURIComponent(env)}`;
    try {
      const response = await fetch(url, {
        headers: { Accept: 'application/json' },
        signal: controller.signal,
      });
      if (!response.ok) {
        throw new Error(`Run detail API returned HTTP ${response.status}`);
      }
      const data = await response.json();
      if (sheetState.fetchController === controller && isCurrentSelection(runId, env)) {
        updateRunDetail(data);
      }
      return data;
    } catch (err) {
      handleRunFetchFailure(err, runId, env);
      return null;
    } finally {
      if (sheetState.fetchController === controller) {
        sheetState.fetchController = null;
      }
    }
  }

  function handleRunFetchError() {
    // Errors are handled inside fetchRunDetail; guard prevents unhandled rejections.
  }

  /* Delegated Click Handling */
  function handleSheetClick(event) {
    if (!(event.target instanceof Element)) {
      return;
    }
    const tabBtn = event.target.closest('[data-phase-tabs] [data-phase-key]');
    if (tabBtn && tabBtn.dataset.phaseKey) {
      switchPhaseView(tabBtn.dataset.phaseKey);
      return;
    }

    const ledgerToggleBtn = event.target.closest('[data-ledger-toggle]');
    if (ledgerToggleBtn) {
      togglePhaseLedger();
      return;
    }

    const maximizeBtn = event.target.closest('[data-live-maximize-toggle]');
    if (maximizeBtn) {
      toggleLiveActivityMaximize();
      return;
    }

    const jumpBtn = event.target.closest('[data-jump-to-live]');
    if (jumpBtn && sheetState.bodyEl) {
      sheetState.autoScrollPaused = false;
      sheetState.unreadCount = 0;
      scrollFeedToBottom(sheetState.bodyEl);
      updateJumpButton(sheetState.bodyEl);
      return;
    }

    const retryBtn = event.target.closest('[data-sheet-retry]');
    if (retryBtn && sheetState.runId && sheetState.bodyEl) {
      renderLoadingState(sheetState.bodyEl, sheetState.runId);
      fetchRunDetail(sheetState.runId, sheetState.env).catch(handleRunFetchError);
    }
  }

  function ensureDelegatedEvents(bodyEl) {
    if (!bodyEl || sheetState.boundEl === bodyEl) {
      return;
    }
    sheetState.boundEl = bodyEl;
    bodyEl.addEventListener('click', handleSheetClick);
  }

  function resetEmptySheet(bodyEl) {
    abortActiveFetch();
    sheetState.detail = null;
    sheetState.selectedPhaseKey = '';
    sheetState.userPickedPhase = false;
    sheetState.ledgerCollapsed = false;
    sheetState.liveActivityMaximized = false;
    renderEmptyState(bodyEl);
  }

  function hydrateCachedOrLoading(bodyEl, env, runId) {
    const cached = sheetState.cache.get(`${env}:${runId}`);
    if (!cached) {
      sheetState.detail = null;
      renderLoadingState(bodyEl, runId);
      return;
    }
    sheetState.detail = cached;
    if (!sheetState.userPickedPhase) {
      sheetState.selectedPhaseKey = resolveDefaultPhaseKey(cached);
    }
    renderFullSheet(bodyEl, cached);
  }

  /* Renderer Entrypoint Registered with HatcheryCockpit */
  function render(bodyEl, runId, cockpitState) {
    if (!bodyEl) {
      return;
    }
    ensureDelegatedEvents(bodyEl);
    sheetState.bodyEl = bodyEl;

    const env = String((cockpitState && cockpitState.env) || 'prod');
    const nextRunId = String(runId || '');
    const changedSelection = nextRunId !== sheetState.runId || env !== sheetState.env;

    sheetState.env = env;
    sheetState.runId = nextRunId;

    if (!nextRunId) {
      resetEmptySheet(bodyEl);
      return;
    }
    if (changedSelection) {
      sheetState.userPickedPhase = false;
      sheetState.selectedPhaseKey = '';
      sheetState.ledgerCollapsed = false;
      sheetState.liveActivityMaximized = false;
    }

    hydrateCachedOrLoading(bodyEl, env, nextRunId);
    fetchRunDetail(nextRunId, env).catch(handleRunFetchError);
  }

  const sheetRenderer = {
    name: 'inspection-sheet',
    render,
    appendLiveActivity,
    updateRunDetail,
    getActiveRunDetail,
  };

  const cockpit = getCockpit();
  if (cockpit && typeof cockpit.registerSheetRenderer === 'function') {
    cockpit.registerSheetRenderer(sheetRenderer);
  }
})();
