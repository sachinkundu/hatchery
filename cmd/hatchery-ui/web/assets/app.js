/* Hatchery Factory Cockpit — Blueprint Dispatch Floor & Extension Registry */
(() => {
  'use strict';

  const THEME_STORAGE_KEY = 'hatchery-cockpit-theme';
  const DETAILS_COLLAPSED_STORAGE_KEY = 'hatchery-cockpit-details-collapsed';
  const TESTING_COLLAPSED_STORAGE_KEY = 'hatchery-cockpit-testing-collapsed';
  const FLOOR_RECENT_LIMIT = 20;
  const SEARCH_DEBOUNCE_MS = 150;
  const VALID_VIEWS = new Set(['floor', 'completed', 'settings']);
  const VALID_OUTCOMES = new Set(['all', 'done', 'testing', 'cancelled']);
  const ARROW_UP_RIGHT_SVG =
    '<svg class="icon-12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true" focusable="false">' +
    '<path stroke-linecap="round" stroke-linejoin="round" d="M7 17L17 7M9 7h8v8"/></svg>';

  const state = {
    env: 'prod',
    hasStaging: true,
    view: 'floor',
    settingsTab: 'models',
    completedOutcome: 'all',
    testingExpanded: true,
    recentExpanded: false,
    detailsCollapsed: false,
    project: '',
    query: '',
    selectedRunId: '',
    urlRunExplicit: false,
    floor: null,
    loading: false,
    error: '',
    theme: 'light',
    mobileSheetOpen: false,
    promoteBusy: false,
  };

  const listeners = new Set();
  const registry = {
    sheetRenderer: null,
    streamModule: null,
    modelsModule: null,
  };

  const combobox = {
    open: false,
    filter: '',
    highlightIndex: 0,
    options: [],
  };

  let activeFetchController = null;
  let searchTimerId = null;

  function byId(id) {
    return document.getElementById(id);
  }

  function escapeHTML(value) {
    return String(value ?? '')
      .replaceAll('&', '&amp;')
      .replaceAll('<', '&lt;')
      .replaceAll('>', '&gt;')
      .replaceAll('"', '&quot;')
      .replaceAll("'", '&#39;');
  }

  function sanitizeExternalURL(raw) {
    if (typeof raw !== 'string') {
      return '';
    }
    const trimmed = raw.trim();
    if (trimmed === '') {
      return '';
    }
    if (trimmed.startsWith('/')) {
      return trimmed;
    }
    try {
      const parsed = new URL(trimmed);
      if (parsed.protocol === 'https:' || parsed.protocol === 'http:') {
        return parsed.href;
      }
    } catch {
      return '';
    }
    return '';
  }

  function formatDuration(seconds) {
    const num = Number(seconds);
    if (!Number.isFinite(num) || num < 0) {
      return '—';
    }
    if (num < 10) {
      return `${num.toFixed(1)}s`;
    }
    const total = Math.floor(num);
    if (total < 60) {
      return `${total}s`;
    }
    const hours = Math.floor(total / 3600);
    const minutes = Math.floor((total % 3600) / 60);
    const remSec = total % 60;
    if (hours > 0) {
      const paddedMin = String(minutes).padStart(2, '0');
      return `${hours}h ${paddedMin}m`;
    }
    const paddedSec = String(remSec).padStart(2, '0');
    return `${minutes}m ${paddedSec}s`;
  }

  function formatAgo(seconds) {
    const num = Number(seconds);
    if (!Number.isFinite(num) || num < 0) {
      return '';
    }
    const total = Math.floor(num);
    if (total < 60) {
      return `${total}s ago`;
    }
    const minutes = Math.floor(total / 60);
    if (minutes < 60) {
      return `${minutes}m ago`;
    }
    const hours = Math.floor(minutes / 60);
    if (hours < 24) {
      return `${hours}h ago`;
    }
    return `${Math.floor(hours / 24)}d ago`;
  }

  function getState() {
    return { ...state };
  }

  function notifyListeners(prevState) {
    const snapshot = getState();
    for (const listener of listeners) {
      try {
        listener(snapshot, prevState);
      } catch {
        // Isolate listener failures so UI updates remain resilient.
      }
    }
  }

  function setState(patch) {
    if (!patch || typeof patch !== 'object') {
      return getState();
    }
    const prevState = getState();
    Object.assign(state, patch);
    notifyListeners(prevState);
    return getState();
  }

  function onStateChange(listener) {
    if (typeof listener !== 'function') {
      return () => {};
    }
    listeners.add(listener);
    return () => {
      listeners.delete(listener);
    };
  }

  /* Theme Management */
  function readCurrentTheme() {
    return document.documentElement.classList.contains('dark') ? 'dark' : 'light';
  }

  function applyTheme(theme, persist) {
    const normalized = theme === 'dark' ? 'dark' : 'light';
    document.documentElement.classList.toggle('dark', normalized === 'dark');
    if (persist) {
      try {
        globalThis.localStorage.setItem(THEME_STORAGE_KEY, normalized);
      } catch {
        // Ignore storage errors in restricted browsing modes.
      }
    }
    syncThemeButtons(normalized);
    if (state.theme !== normalized) {
      setState({ theme: normalized });
    }
  }

  function syncThemeButtons(theme) {
    const buttons = document.querySelectorAll('.theme-btn[data-theme]');
    for (const btn of buttons) {
      const active = btn.dataset.theme === theme;
      btn.setAttribute('aria-pressed', active ? 'true' : 'false');
    }
  }

  /* URL State Persistence & Navigation */
  function normalizeView(rawView) {
    const clean = String(rawView || '').trim().toLowerCase();
    return VALID_VIEWS.has(clean) ? clean : 'floor';
  }

  function normalizeOutcome(rawOutcome) {
    const clean = String(rawOutcome || '').trim().toLowerCase();
    return VALID_OUTCOMES.has(clean) ? clean : 'all';
  }

  function buildBrowserURL() {
    const params = new URLSearchParams();
    if (state.env === 'staging') {
      params.set('env', 'staging');
    }
    if (state.view === 'settings') {
      params.set('view', 'settings');
      params.set('tab', state.settingsTab || 'models');
    } else {
      if (state.view === 'completed') {
        params.set('view', 'completed');
        if (state.completedOutcome !== 'all') {
          params.set('outcome', state.completedOutcome);
        }
      }
      if (state.project) {
        params.set('project', state.project);
      }
      if (state.query) {
        params.set('q', state.query);
      }
      if (state.urlRunExplicit && state.selectedRunId) {
        params.set('run', state.selectedRunId);
      }
    }

    const pathname = (globalThis.location && globalThis.location.pathname) || '/';
    const qs = params.toString();
    return qs ? `${pathname}?${qs}` : pathname;
  }

  function syncDocumentMeta() {
    const homeLink = byId('brand-home-btn');
    if (homeLink && typeof homeLink.setAttribute === 'function') {
      homeLink.setAttribute('href', state.env === 'staging' ? './?env=staging' : './');
    }
    if (typeof document !== 'undefined' && typeof document.title === 'string') {
      if (state.view === 'settings') {
        document.title = 'Hatchery | Settings';
      } else if (state.view === 'completed') {
        document.title = 'Hatchery | Completed Runs';
      } else {
        document.title = 'Hatchery | Factory Floor';
      }
    }
  }

  function syncURL(mode) {
    syncDocumentMeta();
    if (!globalThis.history || !globalThis.location) {
      return;
    }
    const method = mode === 'push' ? 'pushState' : 'replaceState';
    if (typeof globalThis.history[method] !== 'function') {
      return;
    }
    const nextURL = buildBrowserURL();
    const currentURL = `${globalThis.location.pathname || '/'}${globalThis.location.search || ''}`;
    if (nextURL === currentURL) {
      return;
    }
    try {
      globalThis.history[method](null, '', nextURL);
    } catch {
      // Ignore history API restrictions in sandboxed environments.
    }
  }

  function syncOutcomeButtons() {
    const buttons = document.querySelectorAll('.outcome-filter-btn[data-outcome]');
    for (const btn of buttons) {
      const active = btn.dataset.outcome === state.completedOutcome;
      btn.classList.toggle('is-active', active);
      btn.setAttribute('aria-pressed', active ? 'true' : 'false');
    }
  }

  function syncViewState() {
    const shell = byId('cockpit-shell');
    const isCompleted = state.view === 'completed';
    if (shell) {
      shell.classList.toggle('is-completed-view', isCompleted);
    }
    const completedSection = byId('section-completed-all');
    if (completedSection) {
      completedSection.hidden = !isCompleted;
    }
    syncOutcomeButtons();
    syncDocumentMeta();
  }

  function setView(nextView, options) {
    const opts = options && typeof options === 'object' ? options : {};
    const normalized = normalizeView(nextView);
    const nextTab = normalized === 'settings'
      ? String(opts.tab || state.settingsTab || 'models').trim().toLowerCase() || 'models'
      : state.settingsTab;
    const nextOutcome = opts.outcome !== undefined ? normalizeOutcome(opts.outcome) : state.completedOutcome;

    setState({
      view: normalized,
      settingsTab: nextTab,
      completedOutcome: nextOutcome,
    });
    syncViewState();

    if (!opts.fromModelsModule) {
      invokeModuleHook(registry.modelsModule, 'syncFromRoute', normalized);
    }
    if (!opts.skipURLSync) {
      syncURL(opts.replace ? 'replace' : 'push');
    }
  }

  function setCompletedOutcome(nextOutcome, options) {
    const opts = options && typeof options === 'object' ? options : {};
    const normalized = normalizeOutcome(nextOutcome);
    if (state.completedOutcome === normalized) {
      return;
    }
    setState({ completedOutcome: normalized });
    syncOutcomeButtons();
    renderAllCompletedView(allCompletedItems(state.floor));
    if (!opts.skipURLSync) {
      syncURL(opts.replace ? 'replace' : 'push');
    }
  }

  function goHome() {
    setComboboxOpen(false, false);
    const filtersCleared = state.project !== '' || state.query !== '';
    const searchInput = byId('floor-search-input');
    if (searchInput) {
      searchInput.value = '';
    }
    syncSearchClearButton();

    setState({
      view: 'floor',
      project: '',
      query: '',
      completedOutcome: 'all',
      recentExpanded: false,
      selectedRunId: '',
      mobileSheetOpen: false,
      urlRunExplicit: false,
    });
    syncViewState();
    syncMobileSheetState();
    syncSelectedRowStyles();
    updateComboboxTriggerLabel();
    invokeModuleHook(registry.modelsModule, 'syncFromRoute', 'floor');
    syncURL('push');
    renderInspectionSheet();
    invokeModuleHook(registry.streamModule, 'onSelectRun', '', getState());

    if (filtersCleared) {
      refreshFloor();
    } else {
      renderFloor();
    }
  }

  /* Collapsible Right Inspection Sheet */
  function readStoredDetailsCollapsed() {
    try {
      return globalThis.localStorage && globalThis.localStorage.getItem(DETAILS_COLLAPSED_STORAGE_KEY) === 'true';
    } catch {
      return false;
    }
  }

  function syncDetailsCollapsedState() {
    const shell = byId('cockpit-shell');
    if (shell) {
      shell.classList.toggle('is-details-collapsed', Boolean(state.detailsCollapsed));
    }
    const toggleBtn = byId('details-pane-toggle');
    const toggleLabel = byId('details-pane-toggle-label');
    if (toggleBtn) {
      toggleBtn.classList.toggle('is-collapsed', Boolean(state.detailsCollapsed));
      toggleBtn.setAttribute('aria-expanded', state.detailsCollapsed ? 'false' : 'true');
    }
    if (toggleLabel) {
      toggleLabel.textContent = state.detailsCollapsed ? 'SHOW DETAILS' : 'HIDE DETAILS';
    }
  }

  function setDetailsCollapsed(collapsed, persist) {
    const next = Boolean(collapsed);
    setState({ detailsCollapsed: next });
    if (persist !== false) {
      try {
        if (globalThis.localStorage) {
          globalThis.localStorage.setItem(DETAILS_COLLAPSED_STORAGE_KEY, next ? 'true' : 'false');
        }
      } catch {
        // Ignore storage errors in restricted browsing modes.
      }
    }
    syncDetailsCollapsedState();
  }

  /* Tenant Switcher */
  function syncTenantButtons() {
    const buttons = document.querySelectorAll('.tenant-btn[data-env]');
    for (const btn of buttons) {
      const env = btn.dataset.env;
      const isStagingUnavailable = env === 'staging' && !state.hasStaging;
      const active = env === state.env;
      btn.classList.toggle('is-active', active);
      btn.setAttribute('aria-pressed', active ? 'true' : 'false');
      btn.disabled = isStagingUnavailable;
    }
  }

  function setEnv(nextEnv, options) {
    const opts = options && typeof options === 'object' ? options : {};
    const normalized = nextEnv === 'staging' ? 'staging' : 'prod';
    if (normalized === 'staging' && !state.hasStaging) {
      return Promise.resolve(state.floor);
    }
    if (state.env === normalized && state.floor !== null) {
      return Promise.resolve(state.floor);
    }
    setState({
      env: normalized,
      selectedRunId: '',
      urlRunExplicit: false,
      mobileSheetOpen: false,
    });
    syncTenantButtons();
    syncMobileSheetState();
    if (!opts.skipURLSync) {
      syncURL(opts.replace ? 'replace' : 'push');
    } else {
      syncDocumentMeta();
    }
    renderInspectionSheet();
    invokeModuleHook(registry.streamModule, 'onEnvChange', normalized);
    invokeModuleHook(registry.modelsModule, 'onEnvChange', normalized);
    return fetchFloor();
  }

  /* VM Slot Capacity Meters */
  function resolveSlotDisplay(title, slot) {
    const rawIssue = slot ? (slot.active_issue_id || slot.issue_id) : '';
    const activeIssue = rawIssue ? String(rawIssue) : '';
    const isBusy = Boolean(slot && (slot.busy === true || slot.state === 'busy' || activeIssue));
    return {
      isBusy,
      dotClass: isBusy ? 'slot-dot dot-gold' : 'slot-dot dot-idle',
      label: isBusy ? `${title}: BUSY` : `${title}: IDLE`,
      detail: isBusy && activeIssue ? `— ${activeIssue}` : '',
    };
  }

  function renderSlotMeter(elId, title, slot) {
    const el = byId(elId);
    if (!el) {
      return;
    }
    const view = resolveSlotDisplay(title, slot);
    const dotEl = el.querySelector('.slot-dot');
    const labelEl = el.querySelector('.slot-label');
    const detailEl = el.querySelector('.slot-detail');

    el.classList.toggle('is-idle', !view.isBusy);
    el.dataset.slotState = view.isBusy ? 'busy' : 'idle';

    if (dotEl) {
      dotEl.className = view.dotClass;
    }
    if (labelEl) {
      labelEl.textContent = view.label;
    }
    if (detailEl) {
      detailEl.textContent = view.detail;
    }
  }

  function renderSlots(slots) {
    const safeSlots = slots && typeof slots === 'object' ? slots : {};
    renderSlotMeter('slot-linux-vm', 'LINUX VM', safeSlots.linux_vm);
    renderSlotMeter('slot-macos-ios', 'MACOS/IOS', safeSlots.macos_ios);
  }

  /* Scalable 100+ Project Searchable Combobox */
  function normalizeProjects(floor) {
    const raw = Array.isArray(floor && floor.projects) ? floor.projects : [];
    const items = [];
    for (const entry of raw) {
      if (typeof entry === 'string') {
        items.push({ repo: entry, activeCount: 0 });
      } else if (entry && typeof entry === 'object') {
        const repo = String(entry.repo || entry.name || '').trim();
        if (repo) {
          const activeCount = Number(entry.active_count ?? entry.count ?? 0) || 0;
          items.push({ repo, activeCount });
        }
      }
    }
    return items;
  }

  function getTotalProjectCount(floor, items) {
    const declared = Number(floor && floor.total_projects);
    if (Number.isFinite(declared) && declared >= items.length) {
      return declared;
    }
    return items.length;
  }

  function updateComboboxTriggerLabel() {
    const labelEl = byId('project-combobox-label');
    if (!labelEl) {
      return;
    }
    const items = normalizeProjects(state.floor);
    const total = getTotalProjectCount(state.floor, items);
    labelEl.textContent = state.project ? state.project : `All (${total})`;
  }

  function buildComboboxOptions() {
    const items = normalizeProjects(state.floor);
    const total = getTotalProjectCount(state.floor, items);
    const needle = combobox.filter.trim().toLowerCase();
    const list = [];

    if (needle === '' || 'all projects'.includes(needle)) {
      list.push({
        value: '',
        label: 'All Projects',
        badge: String(total),
        hasActive: false,
      });
    }

    for (const item of items) {
      if (needle === '' || item.repo.toLowerCase().includes(needle)) {
        list.push({
          value: item.repo,
          label: item.repo,
          badge: String(item.activeCount),
          hasActive: item.activeCount > 0,
        });
      }
    }

    combobox.options = list;
    if (combobox.highlightIndex >= list.length) {
      combobox.highlightIndex = Math.max(0, list.length - 1);
    }
  }

  function createComboboxOptionElement(opt, idx) {
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.id = `project-opt-${idx}`;
    btn.className = 'combobox-option';
    btn.setAttribute('role', 'option');
    btn.dataset.projectValue = opt.value;
    btn.dataset.optionIndex = String(idx);
    btn.setAttribute('aria-selected', opt.value === state.project ? 'true' : 'false');
    if (idx === combobox.highlightIndex) {
      btn.classList.add('is-highlighted');
    }

    const nameSpan = document.createElement('span');
    nameSpan.className = 'combobox-option-name';
    nameSpan.textContent = opt.label;

    const badgeSpan = document.createElement('span');
    badgeSpan.className = opt.hasActive ? 'combobox-badge has-active' : 'combobox-badge';
    badgeSpan.textContent = opt.badge;

    btn.append(nameSpan, badgeSpan);
    return btn;
  }

  function renderComboboxList() {
    const listEl = byId('project-combobox-list');
    const filterInput = byId('project-filter-input');
    if (!listEl) {
      return;
    }

    buildComboboxOptions();
    listEl.textContent = '';

    if (combobox.options.length === 0) {
      const empty = document.createElement('div');
      empty.className = 'combobox-empty';
      empty.textContent = 'No matching repositories';
      listEl.append(empty);
      if (filterInput) {
        filterInput.removeAttribute('aria-activedescendant');
      }
      return;
    }

    const fragment = document.createDocumentFragment();
    let idx = 0;
    for (const opt of combobox.options) {
      fragment.append(createComboboxOptionElement(opt, idx));
      idx += 1;
    }
    listEl.append(fragment);

    if (filterInput) {
      filterInput.setAttribute('aria-activedescendant', `project-opt-${combobox.highlightIndex}`);
    }
  }

  function setComboboxOpen(isOpen, restoreFocus) {
    const trigger = byId('project-combobox-trigger');
    const popover = byId('project-combobox-popover');
    const filterInput = byId('project-filter-input');
    if (!trigger || !popover) {
      return;
    }

    combobox.open = Boolean(isOpen);
    trigger.setAttribute('aria-expanded', combobox.open ? 'true' : 'false');
    popover.hidden = !combobox.open;

    if (combobox.open) {
      combobox.filter = '';
      combobox.highlightIndex = 0;
      if (filterInput) {
        filterInput.value = '';
      }
      renderComboboxList();
      if (filterInput) {
        filterInput.focus();
      }
    } else if (restoreFocus) {
      trigger.focus();
    }
  }

  function moveComboboxHighlight(delta) {
    if (combobox.options.length === 0) {
      return;
    }
    const len = combobox.options.length;
    combobox.highlightIndex = (combobox.highlightIndex + delta + len) % len;
    const listEl = byId('project-combobox-list');
    const filterInput = byId('project-filter-input');
    if (!listEl) {
      return;
    }
    const items = listEl.querySelectorAll('.combobox-option');
    let idx = 0;
    for (const el of items) {
      const highlighted = idx === combobox.highlightIndex;
      el.classList.toggle('is-highlighted', highlighted);
      if (highlighted) {
        el.scrollIntoView({ block: 'nearest' });
      }
      idx += 1;
    }
    if (filterInput) {
      filterInput.setAttribute('aria-activedescendant', `project-opt-${combobox.highlightIndex}`);
    }
  }

  function handleAsyncError(err) {
    if (err && err.name === 'AbortError') {
      return;
    }
    setState({
      loading: false,
      error: err && err.message ? err.message : 'Unable to load Factory Floor.',
    });
    renderFloor();
  }

  function refreshFloor() {
    fetchFloor().catch(handleAsyncError);
  }

  function selectProject(repoValue) {
    const nextProject = String(repoValue || '');
    setComboboxOpen(false, true);
    if (state.project === nextProject) {
      return;
    }
    setState({ project: nextProject });
    updateComboboxTriggerLabel();
    syncURL('push');
    refreshFloor();
  }

  function handleComboboxKeydown(event) {
    if (!combobox.open) {
      return;
    }
    if (event.key === 'ArrowDown') {
      event.preventDefault();
      moveComboboxHighlight(1);
      return;
    }
    if (event.key === 'ArrowUp') {
      event.preventDefault();
      moveComboboxHighlight(-1);
      return;
    }
    if (event.key === 'Enter') {
      event.preventDefault();
      const chosen = combobox.options[combobox.highlightIndex];
      if (chosen) {
        selectProject(chosen.value);
      }
      return;
    }
    if (event.key === 'Escape') {
      event.preventDefault();
      setComboboxOpen(false, true);
    }
  }

  /* Dispatch Floor Row Rendering */
  function resolveRunId(item) {
    return String((item && (item.run_id || item.id || item.issue_id)) || '');
  }

  function formatWorkflowBadge(workflow) {
    const normalized = String(workflow || '').trim().toLowerCase();
    if (!normalized) {
      return '';
    }
    const labels = {
      'dev-flow': 'DEV-FLOW',
      'bug-flow': 'BUG-FLOW',
      'exploratory-flow': 'EXPLORATORY-FLOW',
      'compound-flow': 'COMPOUND-FLOW',
      'feedback-flow': 'TRIAGE',
    };
    return labels[normalized] || normalized.toUpperCase();
  }

  function renderWorkflowBadgeHTML(workflow) {
    const label = formatWorkflowBadge(workflow);
    if (!label) {
      return '';
    }
    const key = String(workflow || '').trim().toLowerCase();
    return `<span class="flow-badge mono-font" data-workflow="${escapeHTML(key)}">${escapeHTML(label)}</span>`;
  }

  function resolveNeedsCTA(item) {
    const rawUrl = item.cta_url || item.pr_url || item.linear_url || item.url || '';
    const href = sanitizeExternalURL(rawUrl);
    let label = item.cta_label || '';
    if (!label && item.pr_number) {
      label = `Review PR #${item.pr_number}`;
    }
    if (!label) {
      label = 'Open in Linear';
    }
    const isPR = item.cta_kind === 'pr' || Boolean(item.pr_number) || label.toUpperCase().includes('PR');
    return { href, label, btnClass: isPR ? 'btn-forest' : 'btn-ink' };
  }

  function renderNeedsYouRow(item) {
    const runId = resolveRunId(item);
    const isSelected = runId !== '' && runId === state.selectedRunId;
    const badge = item.badge || item.status_label || item.reason || 'Needs You';
    const subtitle = item.subtitle || item.detail || item.status_detail || '';
    const cta = resolveNeedsCTA(item);
    const ctaHtml = cta.href
      ? `<a href="${escapeHTML(cta.href)}" target="_blank" rel="noopener noreferrer" class="cta-link ${cta.btnClass}">${escapeHTML(cta.label)}${ARROW_UP_RIGHT_SVG}</a>`
      : '';

    return (
      `<div class="needs-row${isSelected ? ' is-selected' : ''}" tabindex="0" data-run-id="${escapeHTML(runId)}" data-row-state="needs_you" data-selected="${isSelected ? 'true' : 'false'}">` +
        '<div class="row-status-bar bar-coral" aria-hidden="true"></div>' +
        '<div class="needs-id-col">' +
          `<span class="row-issue-id">${escapeHTML(item.issue_id || runId)}</span>` +
          `<span class="row-repo">${escapeHTML(item.repo || '')}</span>` +
          renderWorkflowBadgeHTML(item.workflow) +
        '</div>' +
        '<div class="needs-body">' +
          `<div class="needs-title">${escapeHTML(item.title || '')}</div>` +
          '<div class="needs-meta">' +
            `<span class="needs-badge chip-coral">${escapeHTML(badge)}</span>` +
            (subtitle ? `<span class="needs-subtitle tabular">${escapeHTML(subtitle)}</span>` : '') +
          '</div>' +
        '</div>' +
        ctaHtml +
      '</div>'
    );
  }

  function isActivePhase(phase) {
    return Boolean(phase && (phase.active === true || phase.state === 'active' || phase.current === true));
  }

  function isDonePhase(phase) {
    return Boolean(phase && (phase.done === true || phase.state === 'done' || phase.completed === true));
  }

  function resolveTargetPhaseLabel(item) {
    const list = Array.isArray(item && item.phase_trail) ? item.phase_trail : item && item.phases;
    if (!Array.isArray(list) || list.length <= 1) {
      return '';
    }
    const target = list.find(isActivePhase) || list.find((phase) => phase && !isDonePhase(phase));
    if (!target) {
      return '';
    }
    return String(target.label || target.name || '').trim();
  }

  function resolveQueueLabel(item) {
    const explicit = item.queue_badge || item.queue_label;
    if (explicit) {
      return String(explicit);
    }
    const pos = Number.parseInt(String(item.queue_position ?? 1), 10) || 1;
    const blocker = item.blocking_issue_id ? ` · BEHIND ${item.blocking_issue_id}` : '';
    return `QUEUED #${pos}${blocker}`;
  }

  function resolveHeartbeatView(item) {
    const hb = item.heartbeat && typeof item.heartbeat === 'object' ? item.heartbeat : {};
    const hbState = String(hb.state || item.heartbeat_state || 'live').toLowerCase();
    const age = hb.age_seconds ?? item.heartbeat_age_seconds ?? item.last_event_age_seconds;
    const ageStr = age !== undefined && age !== null ? formatDuration(age) : '';
    const action = String(hb.action || item.current_action || '').trim();
    const actionAge = hb.action_seconds ?? item.action_age_seconds ?? age;
    const actionAgeStr = actionAge !== undefined && actionAge !== null ? formatDuration(actionAge) : '';

    if (hbState === 'stalled') {
      return {
        state: 'stalled',
        dotClass: 'dot-coral',
        text: hb.label || (ageStr ? `STALLED ${ageStr}` : 'STALLED'),
      };
    }
    if (hbState === 'thinking') {
      const label = action ? action.toUpperCase() : 'THINKING';
      const dur = action ? actionAgeStr : ageStr;
      return {
        state: 'thinking',
        dotClass: 'dot-gold',
        text: hb.label || (dur ? `${label} ${dur}` : label),
      };
    }
    const label = action ? action.toUpperCase() : 'LIVE';
    const dur = action ? actionAgeStr : ageStr;
    return {
      state: 'live',
      dotClass: 'dot-mint',
      text: hb.label || (dur ? `${label} ${dur}` : label),
    };
  }

  function renderQueuedCells(item, elapsedText) {
    const phaseLabel = resolveTargetPhaseLabel(item);
    const phaseHtml = phaseLabel
      ? `<span class="queue-next-phase mono-font">FOR ${escapeHTML(phaseLabel.toUpperCase())}</span>`
      : '';
    const statusHtml =
      `<div class="queue-status-row"><span class="queue-chip chip-gold">${escapeHTML(resolveQueueLabel(item))}</span>${phaseHtml}</div>`;
    let waitText = `Wait: ${elapsedText}`;
    if (item.wait_label) {
      waitText = String(item.wait_label);
    } else if (item.wait_seconds !== undefined) {
      waitText = `Wait: ${formatDuration(item.wait_seconds)}`;
    }
    const heartbeatHtml =
      '<div class="heartbeat-muted">—</div>' +
      `<div class="heartbeat-muted tabular">${escapeHTML(waitText)}</div>`;
    return { statusHtml, heartbeatHtml };
  }

  function statusStartsWithPhase(statusLabel, phaseLabel) {
    if (!phaseLabel) {
      return false;
    }
    const s = String(statusLabel || '').toLowerCase();
    const p = String(phaseLabel || '').toLowerCase();
    if (!s.startsWith(p)) {
      return false;
    }
    const nextChar = s.charAt(p.length);
    return nextChar === '' || nextChar === ' ' || nextChar === '·' || nextChar === ':';
  }

  function renderActiveCells(item, elapsedText) {
    const statusLabel = String(item.status || item.current_status || item.status_label || 'Running');
    const phaseLabel = resolveTargetPhaseLabel(item);
    const hb = resolveHeartbeatView(item);
    const showPhase = Boolean(phaseLabel && !statusStartsWithPhase(statusLabel, phaseLabel));
    const statusHtml = showPhase
      ? `<div class="status-inline"><span class="status-phase mono-font">${escapeHTML(phaseLabel.toUpperCase())}</span><span class="status-sep" aria-hidden="true">·</span><span class="status-text">${escapeHTML(statusLabel)}</span></div>`
      : `<span class="status-text">${escapeHTML(statusLabel)}</span>`;
    const heartbeatHtml =
      `<div class="heartbeat-live tabular" data-heartbeat="${escapeHTML(hb.state)}">` +
        `<span class="${hb.dotClass}" aria-hidden="true"></span>` +
        `<span>${escapeHTML(hb.text)}</span>` +
      '</div>' +
      `<div class="heartbeat-muted tabular">${escapeHTML(elapsedText)}</div>`;
    return { statusHtml, heartbeatHtml };
  }

  function renderActiveOrQueuedRow(item) {
    const runId = resolveRunId(item);
    const isQueued = isQueuedFloorItem(item);
    const rowState = isQueued ? 'queued' : 'active';
    const isSelected = runId !== '' && runId === state.selectedRunId;
    const rowClass = isQueued ? 'floor-row floor-row--queued' : 'floor-row floor-row--active';
    const barClass = isQueued ? 'bar-gold' : 'bar-mint';
    const elapsedText = item.elapsed_label || formatDuration(item.elapsed_seconds ?? item.duration_seconds);
    const cells = isQueued
      ? renderQueuedCells(item, elapsedText)
      : renderActiveCells(item, elapsedText);

    return (
      `<div class="${rowClass}${isSelected ? ' is-selected' : ''}" tabindex="0" data-run-id="${escapeHTML(runId)}" data-row-state="${rowState}" data-selected="${isSelected ? 'true' : 'false'}">` +
        `<div class="row-status-bar ${barClass}" aria-hidden="true"></div>` +
        '<div class="col-id">' +
          `<span class="row-issue-id">${escapeHTML(item.issue_id || runId)}</span>` +
          `<span class="row-repo">${escapeHTML(item.repo || '')}</span>` +
          renderWorkflowBadgeHTML(item.workflow) +
        '</div>' +
        '<div class="col-work">' +
          `<div class="row-title">${escapeHTML(item.title || '')}</div>` +
        '</div>' +
        `<div class="col-status">${cells.statusHtml}</div>` +
        `<div class="col-heartbeat">${cells.heartbeatHtml}</div>` +
      '</div>'
    );
  }

  function resolveRecentTiming(item) {
    if (item.timing_label) {
      return String(item.timing_label);
    }
    const ago = item.moved_ago || formatAgo(item.moved_ago_seconds ?? item.ago_seconds);
    const elapsed = item.elapsed_label || (item.elapsed_seconds !== undefined ? formatDuration(item.elapsed_seconds) : '');
    if (ago && elapsed) {
      return `${ago} · ${elapsed}`;
    }
    return ago || elapsed || '—';
  }

  function resolveRecentOutcome(item) {
    const rowState = String(item.row_state || '').toLowerCase();
    if (rowState === 'testing') {
      return { label: 'IN TESTING', pillClass: 'recent-pill--testing chip-gold' };
    }
    if (rowState === 'cancelled') {
      return { label: 'CANCELLED', pillClass: 'recent-pill--cancelled' };
    }
    if (rowState === 'failed') {
      return { label: 'FAILED', pillClass: 'recent-pill--failed chip-coral' };
    }
    const fallback = item.status_pill || item.status || item.outcome || 'DONE';
    return { label: String(fallback), pillClass: 'recent-pill--done' };
  }

  function renderFailedRow(item) {
    const runId = resolveRunId(item);
    const isSelected = runId !== '' && runId === state.selectedRunId;
    const summary = String(item.current_status || item.summary || item.detail || item.subtitle || 'Run failed').trim();
    const timing = resolveRecentTiming(item);

    return (
      `<div class="floor-row floor-row--failed${isSelected ? ' is-selected' : ''}" tabindex="0" data-run-id="${escapeHTML(runId)}" data-row-state="failed" data-selected="${isSelected ? 'true' : 'false'}">` +
        '<div class="row-status-bar bar-coral" aria-hidden="true"></div>' +
        '<div class="col-id">' +
          `<span class="row-issue-id">${escapeHTML(item.issue_id || runId)}</span>` +
          `<span class="row-repo">${escapeHTML(item.repo || '')}</span>` +
          renderWorkflowBadgeHTML(item.workflow) +
        '</div>' +
        '<div class="col-work">' +
          `<div class="row-title">${escapeHTML(item.title || '')}</div>` +
        '</div>' +
        '<div class="col-status">' +
          `<div class="recent-status-inline"><span class="recent-pill recent-pill--failed chip-coral">FAILED</span><span class="status-text status-text--failed">${escapeHTML(summary)}</span></div>` +
        '</div>' +
        `<div class="col-heartbeat heartbeat-muted tabular">${escapeHTML(timing)}</div>` +
      '</div>'
    );
  }

  function resolveRecentSummary(item) {
    const raw = String(item.current_status || item.summary || item.detail || item.subtitle || '').trim();
    const rowState = String(item.row_state || '').toLowerCase();
    if (rowState === 'testing' && raw) {
      const lower = raw.toLowerCase();
      if (!lower.includes('qa') && !lower.includes('testing')) {
        return `${raw} · Awaiting QA`;
      }
    }
    return raw;
  }

  function renderRecentlyMovedRow(item) {
    const runId = resolveRunId(item);
    const isSelected = runId !== '' && runId === state.selectedRunId;
    const outcome = resolveRecentOutcome(item);
    const summary = resolveRecentSummary(item);
    const timing = resolveRecentTiming(item);
    const summaryHtml = summary
      ? `<span class="status-text status-text--muted">${escapeHTML(summary)}</span>`
      : '';

    return (
      `<div class="floor-row floor-row--recent${isSelected ? ' is-selected' : ''}" tabindex="0" data-run-id="${escapeHTML(runId)}" data-row-state="recent" data-selected="${isSelected ? 'true' : 'false'}">` +
        '<div class="col-id">' +
          `<span class="row-issue-id">${escapeHTML(item.issue_id || runId)}</span>` +
          `<span class="row-repo">${escapeHTML(item.repo || '')}</span>` +
          renderWorkflowBadgeHTML(item.workflow) +
        '</div>' +
        '<div class="col-work">' +
          `<div class="row-title">${escapeHTML(item.title || '')}</div>` +
        '</div>' +
        '<div class="col-status">' +
          `<div class="recent-status-inline"><span class="recent-pill ${outcome.pillClass}">${escapeHTML(outcome.label)}</span>${summaryHtml}</div>` +
        '</div>' +
        `<div class="col-heartbeat heartbeat-muted tabular">${escapeHTML(timing)}</div>` +
      '</div>'
    );
  }

  function renderSectionList(listId, countId, items, rowRenderer, emptyText, totalCount) {
    const listEl = byId(listId);
    const countEl = byId(countId);
    const safeItems = Array.isArray(items) ? items : [];
    const displayCount = Number.isFinite(totalCount) ? totalCount : safeItems.length;

    if (countEl) {
      countEl.textContent = `(${displayCount})`;
    }
    if (!listEl) {
      return;
    }
    if (safeItems.length === 0) {
      listEl.innerHTML = `<div class="section-empty">${escapeHTML(emptyText)}</div>`;
      return;
    }

    const htmlParts = [];
    for (const item of safeItems) {
      htmlParts.push(rowRenderer(item));
    }
    listEl.innerHTML = htmlParts.join('');
  }

  function readStoredTestingCollapsed() {
    try {
      return globalThis.localStorage && globalThis.localStorage.getItem(TESTING_COLLAPSED_STORAGE_KEY) === 'true';
    } catch {
      return false;
    }
  }

  function syncTestingFoldState() {
    const toggleBtn = byId('testing-fold-toggle');
    const foldBody = byId('testing-fold-body');
    if (toggleBtn) {
      toggleBtn.setAttribute('aria-expanded', state.testingExpanded ? 'true' : 'false');
    }
    if (foldBody) {
      foldBody.hidden = !state.testingExpanded;
    }
  }

  function setTestingExpanded(expanded, persist) {
    const next = Boolean(expanded);
    setState({ testingExpanded: next });
    if (persist !== false) {
      try {
        if (globalThis.localStorage) {
          globalThis.localStorage.setItem(TESTING_COLLAPSED_STORAGE_KEY, next ? 'false' : 'true');
        }
      } catch {
        // Ignore storage errors in restricted browsing modes.
      }
    }
    syncTestingFoldState();
  }

  function syncRecentFoldState() {
    const toggleBtn = byId('recent-fold-toggle');
    const foldBody = byId('recent-fold-body');
    if (toggleBtn) {
      toggleBtn.setAttribute('aria-expanded', state.recentExpanded ? 'true' : 'false');
    }
    if (foldBody) {
      foldBody.hidden = !state.recentExpanded;
    }
  }

  function setRecentExpanded(expanded) {
    setState({ recentExpanded: Boolean(expanded) });
    syncRecentFoldState();
  }

  function renderFailedSection(failedItems) {
    const safeItems = Array.isArray(failedItems) ? failedItems : [];
    const failedSection = byId('section-failed');
    if (failedSection) {
      failedSection.hidden = safeItems.length === 0;
    }
    renderSectionList(
      'list-failed',
      'count-failed',
      safeItems,
      renderFailedRow,
      'No failed runs.'
    );
  }

  function renderInTestingSection(testingItems) {
    const safeItems = Array.isArray(testingItems) ? testingItems : [];
    const testingSection = byId('section-in-testing');
    if (testingSection) {
      testingSection.hidden = safeItems.length === 0;
    }
    renderSectionList(
      'list-in-testing',
      'count-in-testing',
      safeItems,
      renderRecentlyMovedRow,
      'No runs in testing.'
    );
    syncTestingFoldState();
  }

  function allCompletedItems(floor) {
    if (!floor || typeof floor !== 'object') {
      return [];
    }
    const testing = Array.isArray(floor.in_testing) ? floor.in_testing : [];
    const recent = Array.isArray(floor.recently_moved) ? floor.recently_moved : [];
    return testing.concat(recent);
  }

  function renderRecentlyMovedSection(recentItems) {
    const safeItems = Array.isArray(recentItems) ? recentItems : [];
    const visibleItems = safeItems.slice(0, FLOOR_RECENT_LIMIT);

    renderSectionList(
      'list-recently-moved',
      'count-recently-moved',
      visibleItems,
      renderRecentlyMovedRow,
      'No recently completed runs.',
      safeItems.length
    );
    syncRecentFoldState();

    const headerAllBtn = byId('recent-header-all-btn');
    if (headerAllBtn) {
      headerAllBtn.hidden = safeItems.length === 0;
    }

    const footerEl = byId('recent-all-footer');
    const metaEl = byId('recent-showing-meta');
    const viewAllBtn = byId('recent-view-all-btn');
    if (footerEl) {
      footerEl.hidden = safeItems.length === 0;
    }
    if (metaEl && safeItems.length > 0) {
      metaEl.textContent = safeItems.length > FLOOR_RECENT_LIMIT
        ? `Showing top ${FLOOR_RECENT_LIMIT} of ${safeItems.length}`
        : `Showing ${safeItems.length} of ${safeItems.length}`;
    }
    if (viewAllBtn && safeItems.length > 0) {
      viewAllBtn.textContent = `VIEW ALL COMPLETED (${safeItems.length}) →`;
    }
  }

  function matchesCompletedOutcome(item, outcome) {
    if (outcome === 'all') {
      return true;
    }
    const rowState = String((item && item.row_state) || '').toLowerCase();
    if (outcome === 'testing') {
      return rowState === 'testing';
    }
    if (outcome === 'cancelled') {
      return rowState === 'cancelled';
    }
    return rowState !== 'testing' && rowState !== 'cancelled' && rowState !== 'failed';
  }

  function renderAllCompletedView(recentItems) {
    const safeItems = Array.isArray(recentItems) ? recentItems : [];
    const filtered = safeItems.filter((item) => matchesCompletedOutcome(item, state.completedOutcome));
    const emptyText = state.loading
      ? 'Loading completed runs...'
      : state.completedOutcome === 'all'
        ? 'No completed runs found.'
        : `No ${state.completedOutcome} runs match the current filter.`;
    renderSectionList(
      'list-all-completed',
      'count-all-completed',
      filtered,
      renderRecentlyMovedRow,
      emptyText
    );
  }

  function renderPromotionBanner(promo) {
    const banner = byId('promotion-banner');
    const dotEl = byId('promotion-dot');
    const badgeEl = byId('promotion-badge');
    const detailEl = byId('promotion-detail');
    const actionsEl = byId('promotion-actions');
    const armBtn = byId('promotion-arm-btn');
    const cancelBtn = byId('promotion-cancel-btn');
    if (!banner || !dotEl || !badgeEl || !detailEl || !actionsEl || !armBtn || !cancelBtn) {
      return;
    }
    if (!promo || typeof promo !== 'object') {
      banner.hidden = true;
      return;
    }
    const pState = String(promo.state || 'idle').toLowerCase();
    const stagingAhead = promo.staging_ahead === true;
    const isActiveState = pState === 'draining' || pState === 'promoting' || pState === 'failed';
    if (!stagingAhead && !isActiveState) {
      banner.hidden = true;
      return;
    }

    banner.hidden = false;
    banner.classList.toggle('promotion-banner--draining', pState === 'draining');
    banner.classList.toggle('promotion-banner--promoting', pState === 'promoting');
    banner.classList.toggle('promotion-banner--failed', pState === 'failed');

    const stgTag = promo.staging_short_sha || 'staging';
    const prodTag = promo.prod_short_sha || 'prod';
    const heldCount = Number(promo.held_triggers_count) || 0;
    const heldSuffix = heldCount > 0 ? ` · ${heldCount} queued` : '';

    if (pState === 'draining') {
      dotEl.className = 'slot-dot dot-gold breathe-thinking';
      badgeEl.textContent = 'DRAINING FOR UPGRADE';
      detailEl.textContent = `— ${promo.reason || 'Waiting for safe point'}${heldSuffix}`;
    } else if (pState === 'promoting') {
      dotEl.className = 'slot-dot dot-mint breathe-live';
      badgeEl.textContent = 'PROMOTING TO PROD';
      detailEl.textContent = `— ${promo.reason || `Swapping ${stgTag} into Production`}`;
    } else if (pState === 'failed') {
      dotEl.className = 'slot-dot dot-coral';
      badgeEl.textContent = 'PROMOTION FAILED';
      detailEl.textContent = `— ${promo.last_error || promo.reason || 'Check server logs'}`;
    } else {
      dotEl.className = 'slot-dot dot-gold';
      badgeEl.textContent = 'STAGING READY';
      detailEl.textContent = `— Staging ${stgTag} ahead of Prod ${prodTag}`;
    }

    if (promo.can_manage !== true || pState === 'promoting') {
      actionsEl.hidden = true;
      return;
    }
    actionsEl.hidden = false;
    const showArm = pState === 'idle' || pState === 'failed';
    const showCancel = pState === 'draining' || pState === 'failed';
    armBtn.hidden = !showArm;
    armBtn.disabled = state.promoteBusy;
    armBtn.textContent = pState === 'failed' ? 'RETRY DRAIN & PROMOTE' : 'DRAIN & PROMOTE';
    cancelBtn.hidden = !showCancel;
    cancelBtn.disabled = state.promoteBusy;
    cancelBtn.textContent = pState === 'failed' ? 'DISMISS' : 'CANCEL DRAIN';
  }

  async function triggerPromotionAction(method) {
    if (state.promoteBusy) {
      return;
    }
    setState({ promoteBusy: true, error: '' });
    renderPromotionBanner(state.floor ? state.floor.promotion : null);
    try {
      const resp = await fetch('/api/v1/admin/promote', {
        method,
        headers: { Accept: 'application/json' },
      });
      if (!resp.ok) {
        let msg = `Promotion request returned HTTP ${resp.status}`;
        try {
          const errBody = await resp.json();
          if (errBody && errBody.error) {
            msg = String(errBody.error);
          }
        } catch {
          // Ignore non-JSON error payload.
        }
        throw new Error(msg);
      }
      const updatedPromo = await resp.json();
      if (state.floor && typeof state.floor === 'object') {
        state.floor = { ...state.floor, promotion: updatedPromo };
      }
    } catch (err) {
      setState({ error: err && err.message ? err.message : 'Promotion request failed.' });
    } finally {
      setState({ promoteBusy: false });
      renderFloor();
      refreshFloor();
    }
  }

  function renderFloorBanner() {
    const banner = byId('floor-banner');
    const textEl = byId('floor-banner-text');
    if (!banner || !textEl) {
      return;
    }
    if (state.error) {
      textEl.textContent = state.error;
      banner.hidden = false;
    } else {
      banner.hidden = true;
    }
  }

  function renderFloor(floorData) {
    if (floorData !== undefined && floorData !== null) {
      const nextHasStaging = floorData.has_staging !== undefined ? Boolean(floorData.has_staging) : state.hasStaging;
      setState({
        floor: floorData,
        hasStaging: nextHasStaging,
      });
    }
    const floor = state.floor || {};
    syncTenantButtons();
    renderSlots(floor.slots);
    updateComboboxTriggerLabel();
    if (combobox.open) {
      renderComboboxList();
    }
    renderPromotionBanner(floor.promotion);
    renderFloorBanner();

    const needsYouItems = Array.isArray(floor.needs_you) ? floor.needs_you : [];
    const needsSection = byId('section-needs-you');
    if (needsSection) {
      needsSection.hidden = needsYouItems.length === 0;
    }
    renderSectionList(
      'list-needs-you',
      'count-needs-you',
      needsYouItems,
      renderNeedsYouRow,
      state.loading ? 'Loading dispatch floor...' : 'No items waiting on you.'
    );
    renderFailedSection(floor.failed);
    renderSectionList(
      'list-active-queued',
      'count-active-queued',
      floor.active_and_queued,
      renderActiveOrQueuedRow,
      state.loading ? 'Loading active runs...' : 'No active or queued runs.'
    );
    renderInTestingSection(floor.in_testing);
    renderRecentlyMovedSection(floor.recently_moved);
    renderAllCompletedView(allCompletedItems(floor));
  }

  /* Inspection Sheet & Selection */
  function findFloorItemByRunId(runId) {
    if (!runId || !state.floor) {
      return null;
    }
    const buckets = [
      state.floor.needs_you,
      state.floor.failed,
      state.floor.active_and_queued,
      state.floor.in_testing,
      state.floor.recently_moved,
    ];
    for (const list of buckets) {
      if (!Array.isArray(list)) {
        continue;
      }
      for (const item of list) {
        if (resolveRunId(item) === runId) {
          return item;
        }
      }
    }
    return null;
  }

  function syncSelectedRowStyles() {
    const rows = document.querySelectorAll('#floor-pane [data-run-id]');
    for (const row of rows) {
      const selected = row.dataset.runId !== '' && row.dataset.runId === state.selectedRunId;
      row.classList.toggle('is-selected', selected);
      row.dataset.selected = selected ? 'true' : 'false';
    }
  }

  function syncMobileSheetState() {
    const shell = byId('cockpit-shell');
    if (shell) {
      shell.classList.toggle('is-sheet-open', Boolean(state.mobileSheetOpen && state.selectedRunId));
    }
  }

  function renderDefaultSheetPlaceholder(bodyEl, runId) {
    const corners =
      '<div class="corner-tl" aria-hidden="true"></div>' +
      '<div class="corner-tr" aria-hidden="true"></div>' +
      '<div class="corner-bl" aria-hidden="true"></div>' +
      '<div class="corner-br" aria-hidden="true"></div>';

    if (!runId) {
      bodyEl.innerHTML =
        corners +
        '<div class="sheet-placeholder">' +
          '<div class="sheet-placeholder-kicker mono-font">INSPECTION SHEET</div>' +
          '<h2 class="sheet-placeholder-title display-font">No work item selected</h2>' +
          '<p class="sheet-placeholder-copy">Select a row from the dispatch floor to inspect its phase ledger, artifact links, and live activity.</p>' +
        '</div>';
      return;
    }

    const item = findFloorItemByRunId(runId);
    const issueLabel = item && item.issue_id ? item.issue_id : runId;
    const title = item && item.title ? item.title : 'Loading work item...';
    bodyEl.innerHTML =
      corners +
      '<div class="sheet-placeholder">' +
        `<div class="sheet-placeholder-kicker mono-font">${escapeHTML(issueLabel)}</div>` +
        `<h2 class="sheet-placeholder-title display-font">${escapeHTML(title)}</h2>` +
        '<p class="sheet-placeholder-copy">Preparing phase ledger and live activity stream...</p>' +
      '</div>';
  }

  function renderInspectionSheet() {
    const bodyEl = byId('inspection-sheet-body');
    if (!bodyEl) {
      return;
    }
    const renderer = registry.sheetRenderer;
    if (typeof renderer === 'function') {
      renderer(bodyEl, state.selectedRunId, getState());
      return;
    }
    if (renderer && typeof renderer.render === 'function') {
      renderer.render(bodyEl, state.selectedRunId, getState());
      return;
    }
    renderDefaultSheetPlaceholder(bodyEl, state.selectedRunId);
  }

  function isQueuedFloorItem(item) {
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

  function selectRun(runId, options) {
    const opts = options && typeof options === 'object' ? options : {};
    const nextRunId = String(runId || '');
    const openMobile = opts.openMobile !== false;
    const expandDetails = opts.expandDetails !== false;
    const explicit = opts.explicit !== false;

    if (nextRunId !== '' && expandDetails && state.detailsCollapsed) {
      setDetailsCollapsed(false, true);
    }

    setState({
      selectedRunId: nextRunId,
      urlRunExplicit: nextRunId !== '' && explicit,
      mobileSheetOpen: nextRunId !== '' && openMobile,
    });
    syncSelectedRowStyles();
    syncMobileSheetState();
    if (!opts.skipURLSync) {
      syncURL(opts.replace ? 'replace' : 'push');
    }
    renderInspectionSheet();
    invokeModuleHook(registry.streamModule, 'onSelectRun', nextRunId, getState());
  }

  /* Floor API Fetching */
  function buildFloorURL() {
    const params = new URLSearchParams();
    params.set('env', state.env);
    if (state.project) {
      params.set('project', state.project);
    }
    if (state.query) {
      params.set('q', state.query);
    }
    return `/api/v1/floor?${params.toString()}`;
  }

  async function fetchFloor() {
    if (activeFetchController) {
      activeFetchController.abort();
    }
    const controller = new AbortController();
    activeFetchController = controller;
    setState({ loading: true, error: '' });

    try {
      const response = await fetch(buildFloorURL(), {
        headers: { Accept: 'application/json' },
        signal: controller.signal,
      });
      if (!response.ok) {
        throw new Error(`Floor API returned HTTP ${response.status}`);
      }
      const data = await response.json();
      if (activeFetchController !== controller) {
        return data;
      }
      const hasStaging = data.has_staging !== undefined ? Boolean(data.has_staging) : state.hasStaging;
      setState({
        floor: data,
        hasStaging,
        loading: false,
        error: '',
      });
      renderFloor();
      invokeModuleHook(registry.streamModule, 'onFloorUpdate', data, getState());
      return data;
    } catch (err) {
      if (err && err.name === 'AbortError') {
        return null;
      }
      setState({
        loading: false,
        error: err && err.message ? err.message : 'Unable to load Factory Floor.',
      });
      renderFloor();
      return null;
    } finally {
      if (activeFetchController === controller) {
        activeFetchController = null;
      }
    }
  }

  /* Extension Module Registry */
  function invokeModuleHook(mod, hookName, ...args) {
    if (!mod || typeof mod[hookName] !== 'function') {
      return;
    }
    try {
      mod[hookName](...args);
    } catch {
      // Keep core floor responsive if an optional extension throws.
    }
  }

  function appendLiveActivity(entry, options) {
    const renderer = registry.sheetRenderer;
    if (renderer && typeof renderer.appendLiveActivity === 'function') {
      return renderer.appendLiveActivity(entry, options);
    }
    return false;
  }

  function updateRunDetail(runDetail) {
    const renderer = registry.sheetRenderer;
    if (renderer && typeof renderer.updateRunDetail === 'function') {
      return renderer.updateRunDetail(runDetail);
    }
    return false;
  }

  function getActiveRunDetail() {
    const renderer = registry.sheetRenderer;
    if (renderer && typeof renderer.getActiveRunDetail === 'function') {
      return renderer.getActiveRunDetail();
    }
    return null;
  }

  function registerSheetRenderer(renderer) {
    registry.sheetRenderer = renderer;
    renderInspectionSheet();
  }

  function registerStreamModule(mod) {
    registry.streamModule = mod;
    invokeModuleHook(mod, 'init', api);
  }

  function registerModelsModule(mod) {
    registry.modelsModule = mod;
    invokeModuleHook(mod, 'init', api);
  }

  /* DOM Event Wiring */
  function isEditableTarget(target) {
    if (!target || !(target instanceof Element)) {
      return false;
    }
    const tag = target.tagName;
    return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || target.isContentEditable;
  }

  function syncSearchClearButton() {
    const input = byId('floor-search-input');
    const clearBtn = byId('floor-search-clear');
    if (input && clearBtn) {
      clearBtn.hidden = input.value.trim() === '';
    }
  }

  function scheduleSearchFetch(nextQuery) {
    if (searchTimerId !== null) {
      globalThis.clearTimeout(searchTimerId);
    }
    searchTimerId = globalThis.setTimeout(() => {
      searchTimerId = null;
      setState({ query: nextQuery });
      syncURL('replace');
      refreshFloor();
    }, SEARCH_DEBOUNCE_MS);
  }

  function bindHeaderEvents() {
    const brandHomeBtn = byId('brand-home-btn');
    if (brandHomeBtn) {
      brandHomeBtn.addEventListener('click', (event) => {
        if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) {
          return;
        }
        event.preventDefault();
        goHome();
      });
    }

    const detailsToggleBtn = byId('details-pane-toggle');
    if (detailsToggleBtn) {
      detailsToggleBtn.addEventListener('click', () => {
        setDetailsCollapsed(!state.detailsCollapsed, true);
      });
    }

    const tenantBtns = document.querySelectorAll('.tenant-btn[data-env]');
    for (const btn of tenantBtns) {
      btn.addEventListener('click', () => {
        setEnv(btn.dataset.env).catch(handleAsyncError);
      });
    }

    const themeBtns = document.querySelectorAll('.theme-btn[data-theme]');
    for (const btn of themeBtns) {
      btn.addEventListener('click', () => {
        applyTheme(btn.dataset.theme, true);
      });
    }

    const retryBtn = byId('floor-retry-btn');
    if (retryBtn) {
      retryBtn.addEventListener('click', () => {
        refreshFloor();
      });
    }

    const armBtn = byId('promotion-arm-btn');
    if (armBtn) {
      armBtn.addEventListener('click', () => {
        triggerPromotionAction('POST').catch(handleAsyncError);
      });
    }

    const cancelBtn = byId('promotion-cancel-btn');
    if (cancelBtn) {
      cancelBtn.addEventListener('click', () => {
        triggerPromotionAction('DELETE').catch(handleAsyncError);
      });
    }
  }

  function handleComboboxOptionClick(event) {
    const option = event.target instanceof Element ? event.target.closest('.combobox-option') : null;
    if (option) {
      selectProject(option.dataset.projectValue);
    }
  }

  function handleDocumentClickForCombobox(event) {
    const comboboxEl = byId('project-combobox');
    if (!combobox.open || !comboboxEl) {
      return;
    }
    if (event.target instanceof Node && !comboboxEl.contains(event.target)) {
      setComboboxOpen(false, false);
    }
  }

  function bindComboboxEvents() {
    const trigger = byId('project-combobox-trigger');
    const filterInput = byId('project-filter-input');
    const listEl = byId('project-combobox-list');

    if (trigger) {
      trigger.addEventListener('click', () => {
        setComboboxOpen(!combobox.open, false);
      });
    }

    if (filterInput) {
      filterInput.addEventListener('input', () => {
        combobox.filter = filterInput.value;
        combobox.highlightIndex = 0;
        renderComboboxList();
      });
      filterInput.addEventListener('keydown', handleComboboxKeydown);
    }

    if (listEl) {
      listEl.addEventListener('click', handleComboboxOptionClick);
    }

    document.addEventListener('click', handleDocumentClickForCombobox);
  }

  function handleSearchKeydown(event) {
    if (event.key !== 'Escape') {
      return;
    }
    const searchInput = byId('floor-search-input');
    if (!searchInput) {
      return;
    }
    event.preventDefault();
    if (searchInput.value !== '') {
      searchInput.value = '';
      syncSearchClearButton();
      setState({ query: '' });
      syncURL('replace');
      refreshFloor();
      return;
    }
    searchInput.blur();
  }

  function handleGlobalSlashShortcut(event) {
    if (event.key !== '/' || event.metaKey || event.ctrlKey || event.altKey) {
      return;
    }
    if (isEditableTarget(event.target)) {
      return;
    }
    const searchInput = byId('floor-search-input');
    if (searchInput) {
      event.preventDefault();
      searchInput.focus();
      searchInput.select();
    }
  }

  function bindSearchEvents() {
    const searchInput = byId('floor-search-input');
    const clearBtn = byId('floor-search-clear');

    if (searchInput) {
      searchInput.addEventListener('input', () => {
        syncSearchClearButton();
        scheduleSearchFetch(searchInput.value.trim());
      });
      searchInput.addEventListener('keydown', handleSearchKeydown);
    }

    if (clearBtn && searchInput) {
      clearBtn.addEventListener('click', () => {
        searchInput.value = '';
        syncSearchClearButton();
        setState({ query: '' });
        syncURL('replace');
        searchInput.focus();
        refreshFloor();
      });
    }

    document.addEventListener('keydown', handleGlobalSlashShortcut);
  }

  function handleFloorRowClick(event) {
    if (!(event.target instanceof Element) || event.target.closest('a')) {
      return;
    }
    const row = event.target.closest('[data-run-id]');
    if (row && row.dataset.runId) {
      selectRun(row.dataset.runId);
    }
  }

  function handleFloorRowKeydown(event) {
    if (event.key !== 'Enter' && event.key !== ' ') {
      return;
    }
    if (!(event.target instanceof Element) || event.target.closest('a')) {
      return;
    }
    const row = event.target.closest('[data-run-id]');
    if (row && row.dataset.runId) {
      event.preventDefault();
      selectRun(row.dataset.runId);
    }
  }

  function bindFloorAndSheetEvents() {
    const floorPane = byId('floor-pane');
    if (floorPane) {
      floorPane.addEventListener('click', handleFloorRowClick);
      floorPane.addEventListener('keydown', handleFloorRowKeydown);
    }

    const testingFoldToggle = byId('testing-fold-toggle');
    if (testingFoldToggle) {
      testingFoldToggle.addEventListener('click', () => {
        setTestingExpanded(!state.testingExpanded);
      });
    }

    const recentFoldToggle = byId('recent-fold-toggle');
    if (recentFoldToggle) {
      recentFoldToggle.addEventListener('click', () => {
        setRecentExpanded(!state.recentExpanded);
      });
    }

    const recentViewAllBtn = byId('recent-view-all-btn');
    if (recentViewAllBtn) {
      recentViewAllBtn.addEventListener('click', () => {
        setView('completed');
      });
    }

    const recentHeaderAllBtn = byId('recent-header-all-btn');
    if (recentHeaderAllBtn) {
      recentHeaderAllBtn.addEventListener('click', () => {
        setView('completed');
      });
    }

    const completedBackBtn = byId('completed-back-btn');
    if (completedBackBtn) {
      completedBackBtn.addEventListener('click', () => {
        setView('floor');
      });
    }

    const outcomeBtns = document.querySelectorAll('.outcome-filter-btn[data-outcome]');
    for (const btn of outcomeBtns) {
      btn.addEventListener('click', () => {
        setCompletedOutcome(btn.dataset.outcome);
      });
    }

    const backBtn = byId('mobile-back-to-floor');
    if (backBtn) {
      backBtn.addEventListener('click', () => {
        setState({ mobileSheetOpen: false });
        syncMobileSheetState();
      });
    }
  }

  function parseRouteFromSearch(search) {
    const params = new URLSearchParams(search || '');
    const rawEnv = params.get('env');
    const env = rawEnv === 'staging' ? 'staging' : 'prod';
    const view = normalizeView(params.get('view'));
    const rawTab = String(params.get('tab') || '').trim().toLowerCase();
    const settingsTab = rawTab || 'models';
    const completedOutcome = normalizeOutcome(params.get('outcome'));
    const project = String(params.get('project') || '');
    const query = String(params.get('q') || '');
    const run = String(params.get('run') || '');
    return { env, view, settingsTab, completedOutcome, project, query, run };
  }

  function applyRouteFromURL(route, isInitial) {
    const prevEnv = state.env;
    const prevProject = state.project;
    const prevQuery = state.query;

    state.env = route.env;
    state.view = route.view;
    state.settingsTab = route.settingsTab;
    state.completedOutcome = route.completedOutcome;
    state.project = route.project;
    state.query = route.query;

    const searchInput = byId('floor-search-input');
    if (searchInput) {
      searchInput.value = route.query;
    }
    syncSearchClearButton();

    if (route.run) {
      state.selectedRunId = route.run;
      state.urlRunExplicit = true;
      state.mobileSheetOpen = true;
    } else if (!isInitial) {
      state.selectedRunId = '';
      state.urlRunExplicit = false;
      state.mobileSheetOpen = false;
    }

    syncTenantButtons();
    syncViewState();
    syncMobileSheetState();
    updateComboboxTriggerLabel();

    if (isInitial) {
      return;
    }

    const envChanged = prevEnv !== state.env;
    const filterChanged = prevProject !== state.project || prevQuery !== state.query;

    invokeModuleHook(registry.modelsModule, 'syncFromRoute', state.view);
    if (envChanged) {
      invokeModuleHook(registry.streamModule, 'onEnvChange', state.env);
      invokeModuleHook(registry.modelsModule, 'onEnvChange', state.env);
    }
    if (envChanged || filterChanged) {
      refreshFloor();
    } else {
      renderFloor();
    }
    syncSelectedRowStyles();
    renderInspectionSheet();
    invokeModuleHook(registry.streamModule, 'onSelectRun', state.selectedRunId, getState());
  }

  function hydrateInitialParams() {
    const search = globalThis.location ? globalThis.location.search : '';
    const route = parseRouteFromSearch(search);
    applyRouteFromURL(route, true);
  }

  function handlePopState() {
    const search = globalThis.location ? globalThis.location.search : '';
    const route = parseRouteFromSearch(search);
    applyRouteFromURL(route, false);
  }

  function boot() {
    state.theme = readCurrentTheme();
    state.detailsCollapsed = readStoredDetailsCollapsed();
    state.testingExpanded = !readStoredTestingCollapsed();
    hydrateInitialParams();
    syncThemeButtons(state.theme);
    syncTenantButtons();
    syncDetailsCollapsedState();
    syncViewState();
    syncTestingFoldState();
    syncRecentFoldState();
    syncSearchClearButton();
    syncMobileSheetState();
    bindHeaderEvents();
    bindComboboxEvents();
    bindSearchEvents();
    bindFloorAndSheetEvents();
    if (typeof globalThis.addEventListener === 'function') {
      globalThis.addEventListener('popstate', handlePopState);
    }
    renderFloor();
    renderInspectionSheet();
    refreshFloor();
  }

  const api = {
    getState,
    setState,
    fetchFloor,
    selectRun,
    setEnv,
    setView,
    setCompletedOutcome,
    setTestingExpanded,
    setRecentExpanded,
    setDetailsCollapsed,
    goHome,
    renderFloor,
    onStateChange,
    registerSheetRenderer,
    registerStreamModule,
    registerModelsModule,
    appendLiveActivity,
    updateRunDetail,
    getActiveRunDetail,
    findFloorItemByRunId,
    formatWorkflowBadge,
    sanitizeExternalURL,
    formatDuration,
    escapeHTML,
  };

  globalThis.HatcheryCockpit = api;

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', boot);
  } else {
    boot();
  }
})();
