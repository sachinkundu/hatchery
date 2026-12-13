/* Hatchery Factory Cockpit — Admin Model Routing Drawer (SAC-445) */
(() => {
  'use strict';

  const DEFAULT_MODELS_FILE = '/var/lib/hatchery-config/models.json';
  const PREFERRED_PROFILES = ['melious-reviews', 'all-ultra', 'all-melious'];
  const READ_ONLY_ROLES = new Set(['code_reviewer', 'bug_reviewer']);

  const CANONICAL_ROLES = [
    { role: 'planner', label: 'Planner', requires_vision: false },
    { role: 'plan_reviewer', label: 'Plan Reviewer', requires_vision: false },
    { role: 'demo_planner', label: 'Demo Planner', requires_vision: false },
    { role: 'implementer', label: 'Implementer', requires_vision: false },
    { role: 'code_reviewer', label: 'Code Reviewer', requires_vision: false },
    { role: 'bug_reviewer', label: 'Bug Reviewer', requires_vision: false },
    { role: 'demo_verifier', label: 'Demo Verifier', requires_vision: true },
    { role: 'ci_fixer', label: 'CI Fixer', requires_vision: false },
    { role: 'exploratory_tester', label: 'Exploratory QA', requires_vision: false },
    { role: 'compounder', label: 'Compounder', requires_vision: false },
    { role: 'feedback_triager', label: 'Feedback Triager', requires_vision: true },
  ];

  const SLIDERS_12_SVG =
    '<svg class="icon-12 models-trigger-icon" width="12" height="12" viewBox="0 0 24 24" fill="none" ' +
    'stroke="currentColor" stroke-width="2" aria-hidden="true" focusable="false">' +
    '<line x1="21" y1="4" x2="14" y2="4"/><line x1="10" y1="4" x2="3" y2="4"/>' +
    '<line x1="21" y1="12" x2="12" y2="12"/><line x1="8" y1="12" x2="3" y2="12"/>' +
    '<line x1="21" y1="20" x2="16" y2="20"/><line x1="12" y1="20" x2="3" y2="20"/>' +
    '<line x1="14" y1="2" x2="14" y2="6"/><line x1="8" y1="10" x2="8" y2="14"/>' +
    '<line x1="16" y1="18" x2="16" y2="22"/></svg>';

  const state = {
    api: null,
    env: 'prod',
    data: null,
    open: false,
    pendingOpen: false,
    saving: false,
    loading: false,
    selectedProject: '',
    draft: {
      activeProfile: '',
      roleOverrides: {},
      projectOverrides: {},
    },
    feedback: null,
    requestSeq: 0,
    fetchController: null,
    boundKeydown: false,
  };

  function byId(id) {
    return document.getElementById(id);
  }

  function escapeHTML(value) {
    if (state.api && typeof state.api.escapeHTML === 'function') {
      return state.api.escapeHTML(value);
    }
    return String(value ?? '')
      .replaceAll('&', '&amp;')
      .replaceAll('<', '&lt;')
      .replaceAll('>', '&gt;')
      .replaceAll('"', '&quot;')
      .replaceAll("'", '&#39;');
  }

  function hasModelsData() {
    return Boolean(state.data && typeof state.data === 'object');
  }

  function isAdminSession() {
    return Boolean(state.data && state.data.is_admin === true);
  }

  function syncShellSettingsClass() {
    const shell = byId('cockpit-shell');
    if (shell && shell.classList && typeof shell.classList.toggle === 'function') {
      shell.classList.toggle('is-settings-open', Boolean(state.open && hasModelsData()));
    }
  }

  function normalizeEnv(env) {
    return String(env || '').toLowerCase() === 'staging' ? 'staging' : 'prod';
  }

  function shortProfileLabel(profileName) {
    const key = String(profileName || '').trim().toLowerCase();
    if (key === 'melious-reviews') {
      return 'MELIOUS';
    }
    if (key === 'all-ultra') {
      return 'ULTRA';
    }
    if (key === 'all-melious') {
      return 'ALL MELIOUS';
    }
    if (!key) {
      return 'DEFAULT';
    }
    return key.replaceAll(/[-_]+/g, ' ').toUpperCase();
  }

  function fullProfileLabel(profileName) {
    const key = String(profileName || '').trim().toLowerCase();
    if (key === 'melious-reviews') {
      return 'MELIOUS REVIEWS';
    }
    if (key === 'all-ultra') {
      return 'ALL ULTRA';
    }
    if (key === 'all-melious') {
      return 'ALL MELIOUS';
    }
    return key.replaceAll(/[-_]+/g, ' ').toUpperCase();
  }

  function formatDollarRate(amount) {
    const num = Number(amount);
    if (!Number.isFinite(num) || num < 0) {
      return '0.00';
    }
    return num.toFixed(2);
  }

  function formatPricePair(pricing) {
    if (!pricing || typeof pricing !== 'object') {
      return '—';
    }
    const input = formatDollarRate(pricing.input);
    const output = formatDollarRate(pricing.output);
    return `$${input}/$${output}`;
  }

  function cloneStringMap(source) {
    const out = {};
    if (!source || typeof source !== 'object') {
      return out;
    }
    for (const [k, v] of Object.entries(source)) {
      const key = String(k).trim();
      const val = String(v || '').trim();
      if (key && val) {
        out[key] = val;
      }
    }
    return out;
  }

  function cloneProjectOverrides(source) {
    const out = {};
    if (!source || typeof source !== 'object') {
      return out;
    }
    for (const [proj, roles] of Object.entries(source)) {
      const p = String(proj).trim();
      const cleaned = cloneStringMap(roles);
      if (p && Object.keys(cleaned).length > 0) {
        out[p] = cleaned;
      }
    }
    return out;
  }

  function hydrateDraft(data) {
    state.draft = {
      activeProfile: String((data && data.active_profile) || ''),
      roleOverrides: cloneStringMap(data && data.role_overrides),
      projectOverrides: cloneProjectOverrides(data && data.project_overrides),
    };
  }

  function orderedProfileNames(profiles) {
    const map = profiles && typeof profiles === 'object' ? profiles : {};
    const names = [];
    for (const preferred of PREFERRED_PROFILES) {
      if (Object.hasOwn(map, preferred)) {
        names.push(preferred);
      }
    }
    const extras = Object.keys(map)
      .filter((name) => !PREFERRED_PROFILES.includes(name))
      .sort((a, b) => a.localeCompare(b));
    return names.concat(extras);
  }

  function sortedCatalogItems(catalog) {
    const map = catalog && typeof catalog === 'object' ? catalog : {};
    return Object.values(map).sort((a, b) => {
      const provCmp = String(b.provider || '').localeCompare(String(a.provider || ''));
      if (provCmp !== 0) {
        return provCmp;
      }
      return String(a.id || '').localeCompare(String(b.id || ''));
    });
  }

  function buildRoleList(data) {
    const fromServer = Array.isArray(data && data.roles) ? data.roles : [];
    const seen = new Set();
    const list = [];

    for (const row of fromServer) {
      if (row && row.role) {
        seen.add(row.role);
        list.push({
          role: String(row.role),
          label: String(row.label || row.role),
          requires_vision: Boolean(row.requires_vision),
          effective_model: String(row.effective_model || ''),
        });
      }
    }
    for (const fallback of CANONICAL_ROLES) {
      if (!seen.has(fallback.role)) {
        list.push({ ...fallback, effective_model: '' });
      }
    }
    return list;
  }

  function resolveProfileModel(data, profileName, roleName) {
    const profiles = data && data.profiles ? data.profiles : {};
    const map = profiles[profileName];
    if (map && typeof map === 'object' && map[roleName]) {
      return String(map[roleName]);
    }
    return '';
  }

  function resolveGlobalModel(data, draft, roleItem) {
    const override = draft.roleOverrides[roleItem.role];
    if (override) {
      return override;
    }
    const fromProfile = resolveProfileModel(data, draft.activeProfile, roleItem.role);
    if (fromProfile) {
      return fromProfile;
    }
    return roleItem.effective_model || '';
  }

  function resolveEffectiveModelForScope(data, draft, roleItem, project) {
    const globalModel = resolveGlobalModel(data, draft, roleItem);
    if (project) {
      const projMap = draft.projectOverrides[project];
      if (projMap && projMap[roleItem.role]) {
        return {
          modelId: projMap[roleItem.role],
          isOverride: true,
          isInherited: false,
        };
      }
      return {
        modelId: globalModel,
        isOverride: false,
        isInherited: true,
      };
    }
    const profileDefault = resolveProfileModel(data, draft.activeProfile, roleItem.role);
    const hasGlobalOverride = Boolean(draft.roleOverrides[roleItem.role]) &&
      draft.roleOverrides[roleItem.role] !== profileDefault;
    return {
      modelId: globalModel,
      isOverride: hasGlobalOverride,
      isInherited: false,
    };
  }

  function getCatalogEntry(data, modelId) {
    if (!data || !data.catalog || !modelId) {
      return null;
    }
    return data.catalog[modelId] || null;
  }

  function isTextOnlyModel(data, modelId) {
    const entry = getCatalogEntry(data, modelId);
    return Boolean(entry && entry.supports_vision === false);
  }

  function buildProviderSubtitle(roleItem, catalogEntry) {
    if (roleItem.requires_vision) {
      return 'Text-only models (glm-5.3) blocked by guardrail';
    }
    const runner = String((catalogEntry && catalogEntry.runner) || 'agy').toLowerCase();
    const provider = String((catalogEntry && catalogEntry.provider) || 'ultra').toLowerCase();
    let base = `${runner.toUpperCase()} · ${provider.toUpperCase()}`;
    if (provider === 'ultra') {
      base = 'AGY · Google AI Ultra';
    } else if (provider === 'melious') {
      base = 'OPENCODE · Melious EU API';
    }
    if (READ_ONLY_ROLES.has(roleItem.role)) {
      return `${base} · Read-Only`;
    }
    return base;
  }

  function validateVisionForRoleMap(data, visionRoles, roleMap, scopeLabel) {
    for (const roleItem of visionRoles) {
      const modelId = roleMap[roleItem.role];
      if (modelId && isTextOnlyModel(data, modelId)) {
        return `${modelId} is text-only and blocked for ${roleItem.label} (${scopeLabel} · vision required).`;
      }
    }
    return '';
  }

  function validateDraftVisionGuardrail(data, draft) {
    const visionRoles = buildRoleList(data).filter((r) => r.requires_vision);
    for (const roleItem of visionRoles) {
      const globalModel = resolveGlobalModel(data, draft, roleItem);
      if (globalModel && isTextOnlyModel(data, globalModel)) {
        return `${globalModel} is text-only and blocked for ${roleItem.label} (vision required).`;
      }
    }
    for (const [proj, roleMap] of Object.entries(draft.projectOverrides)) {
      const err = validateVisionForRoleMap(data, visionRoles, roleMap, proj);
      if (err) {
        return err;
      }
    }
    return '';
  }

  function sortedProjects(data, draft) {
    const set = new Set();
    if (Array.isArray(data && data.projects)) {
      for (const proj of data.projects) {
        const clean = String(proj || '').trim();
        if (clean) {
          set.add(clean);
        }
      }
    }
    for (const proj of Object.keys(draft.projectOverrides)) {
      if (proj) {
        set.add(proj);
      }
    }
    return Array.from(set).sort((a, b) => a.localeCompare(b));
  }

  function renderTrigger() {
    const slot = byId('admin-models-slot');
    if (!slot) {
      return;
    }
    if (!hasModelsData()) {
      slot.textContent = '';
      return;
    }
    slot.innerHTML =
      `<button type="button" id="models-drawer-trigger" class="models-trigger-btn${state.open ? ' is-active' : ''}" ` +
        `aria-label="Toggle Settings" aria-expanded="${state.open ? 'true' : 'false'}" aria-controls="models-drawer">` +
        SLIDERS_12_SVG +
        '<span class="models-trigger-label">SETTINGS</span>' +
      '</button>';

    const btn = byId('models-drawer-trigger');
    if (btn) {
      btn.addEventListener('click', () => {
        if (state.open) {
          closeDrawer(false);
        } else {
          openDrawer();
        }
      });
    }
  }

  function renderProfilePillsHTML(readOnly) {
    const names = orderedProfileNames(state.data && state.data.profiles);
    const parts = [];
    for (const name of names) {
      const active = state.draft.activeProfile === name;
      parts.push(
        `<button type="button" class="models-profile-pill mono-font${active ? ' is-active' : ''}" ` +
          `data-profile="${escapeHTML(name)}" aria-pressed="${active ? 'true' : 'false'}"${readOnly ? ' disabled' : ''}>` +
          `${escapeHTML(fullProfileLabel(name))}` +
        '</button>'
      );
    }
    return parts.join('');
  }

  function renderScopeProjectOptionHTML(proj) {
    const count = Object.keys(state.draft.projectOverrides[proj] || {}).length;
    const noun = count === 1 ? 'override' : 'overrides';
    const suffix = count > 0 ? ` (${count} ${noun})` : '';
    const selected = state.selectedProject === proj ? ' selected' : '';
    return `<option value="${escapeHTML(proj)}"${selected}>${escapeHTML(proj + suffix)}</option>`;
  }

  function renderClearProjectBtnHTML(readOnly) {
    if (readOnly || !state.selectedProject) {
      return '';
    }
    const activeCount = Object.keys(state.draft.projectOverrides[state.selectedProject] || {}).length;
    const disabled = activeCount === 0 ? ' disabled' : '';
    return `<button type="button" id="models-clear-project-btn" class="models-clear-btn mono-font"${disabled}>Clear project overrides</button>`;
  }

  function renderScopeBarHTML(readOnly) {
    const envUpper = state.env.toUpperCase();
    const projects = sortedProjects(state.data, state.draft);
    const defaultSelected = state.selectedProject === '' ? ' selected' : '';
    const options = [
      `<option value=""${defaultSelected}>Global (${escapeHTML(envUpper)} Default)</option>`,
      ...projects.map(renderScopeProjectOptionHTML),
    ];
    const disabledAttr = readOnly ? ' disabled' : '';

    return (
      '<div class="models-scope-bar">' +
        '<label for="models-scope-select" class="models-scope-label mono-font">Scope</label>' +
        `<select id="models-scope-select" class="models-scope-select mono-font" aria-label="Routing override scope"${disabledAttr}>${options.join('')}</select>` +
        renderClearProjectBtnHTML(readOnly) +
      '</div>'
    );
  }

  function renderFeedbackHTML() {
    if (!state.feedback) {
      return '';
    }
    const kind = state.feedback.kind || 'error';
    const roleAttr = kind === 'success' ? 'status' : 'alert';
    const reloadBtn = kind === 'conflict'
      ? '<button type="button" id="models-reload-btn" class="models-reload-btn mono-font">Reload latest v</button>'
      : '';
    return (
      `<div id="models-drawer-feedback" class="models-feedback models-feedback--${escapeHTML(kind)} mono-font" role="${roleAttr}">` +
        `<span class="models-feedback-text">${escapeHTML(state.feedback.message)}</span>` +
        reloadBtn +
      '</div>'
    );
  }

  function renderSelectOptionsHTML(catalogItems, roleItem, selectedModelId) {
    const parts = [];
    for (const item of catalogItems) {
      const blocked = roleItem.requires_vision && item.supports_vision === false;
      const suffix = blocked ? ' (text-only — blocked)' : '';
      const selected = item.id === selectedModelId ? ' selected' : '';
      const disabled = blocked ? ' disabled' : '';
      parts.push(
        `<option value="${escapeHTML(item.id)}"${selected}${disabled}>` +
          `${escapeHTML(`${item.id}${suffix}`)}` +
        '</option>'
      );
    }
    return parts.join('');
  }

  function renderStateChipHTML(resolved) {
    if (resolved.isOverride) {
      return '<span class="models-state-chip models-state-chip--override mono-font">OVERRIDE</span>';
    }
    if (resolved.isInherited) {
      return '<span class="models-state-chip mono-font">INHERITED</span>';
    }
    return '';
  }

  function renderRoleRowHTML(roleItem, catalogItems, readOnly) {
    const resolved = resolveEffectiveModelForScope(
      state.data,
      state.draft,
      roleItem,
      state.selectedProject
    );
    const entry = getCatalogEntry(state.data, resolved.modelId);
    const runner = String((entry && entry.runner) || 'agy').toLowerCase();
    const isOpenCode = runner === 'opencode';
    const runnerClass = isOpenCode ? 'models-runner-badge--opencode' : 'models-runner-badge--agy';
    const priceClass = isOpenCode ? 'models-price--opencode' : '';
    const visionChip = roleItem.requires_vision
      ? '<span class="chip-gold models-vision-chip mono-font">VISION REQUIRED</span>'
      : '';
    const subtitle = buildProviderSubtitle(roleItem, entry);
    const optionsHTML = renderSelectOptionsHTML(catalogItems, roleItem, resolved.modelId);
    const priceText = formatPricePair(entry && entry.pricing_usd_per_1m);

    return (
      `<div class="models-role-row" data-role-row="${escapeHTML(roleItem.role)}">` +
        '<div class="models-role-info">' +
          '<div class="models-role-title-line">' +
            `<span class="models-role-label">${escapeHTML(roleItem.label)}</span>` +
            visionChip +
            renderStateChipHTML(resolved) +
          '</div>' +
          `<div class="models-role-subtitle mono-font">${escapeHTML(subtitle)}</div>` +
        '</div>' +
        '<div class="models-role-controls mono-font tabular">' +
          `<span class="models-runner-badge ${runnerClass}" data-runner-badge="${escapeHTML(roleItem.role)}">${escapeHTML(runner.toUpperCase())}</span>` +
          `<select class="models-role-select mono-font" data-role-select="${escapeHTML(roleItem.role)}" aria-label="${escapeHTML(roleItem.label)} model"${readOnly ? ' disabled' : ''}>${optionsHTML}</select>` +
          `<span class="models-price ${priceClass}" data-role-price="${escapeHTML(roleItem.role)}">${escapeHTML(priceText)}</span>` +
        '</div>' +
      '</div>'
    );
  }

  function resolveFocusSelector(active, root) {
    if (!active || !root.contains(active)) {
      return '';
    }
    if (active.id) {
      return `#${active.id}`;
    }
    const ds = active.dataset;
    if (ds && ds.roleSelect) {
      return `[data-role-select="${ds.roleSelect}"]`;
    }
    if (ds && ds.profile) {
      return `[data-profile="${ds.profile}"]`;
    }
    return '';
  }

  function captureDrawerFocusAndScroll(root) {
    const scrollEl = root.querySelector('.models-matrix-scroll');
    return {
      scrollTop: scrollEl ? scrollEl.scrollTop : 0,
      focusSelector: resolveFocusSelector(document.activeElement, root),
    };
  }

  function restoreDrawerFocusAndScroll(root, saved) {
    const scrollEl = root.querySelector('.models-matrix-scroll');
    if (scrollEl && saved.scrollTop > 0) {
      scrollEl.scrollTop = saved.scrollTop;
    }
    if (saved.focusSelector) {
      const target = root.querySelector(saved.focusSelector);
      if (target && typeof target.focus === 'function') {
        target.focus();
      }
    }
  }

  function renderSettingsSidebarHTML(shortProfile) {
    return (
      '<aside class="settings-sidebar" aria-label="Settings navigation">' +
        '<button type="button" id="models-drawer-close" class="models-close-btn settings-back-btn mono-font">← BACK TO FLOOR · ESC</button>' +
        '<div class="settings-sidebar-kicker mono-font">SETTINGS</div>' +
        '<nav class="settings-nav" aria-label="Settings sections">' +
          '<button type="button" class="settings-nav-item is-active" data-settings-tab="models" aria-current="page">' +
            '<span class="settings-nav-title">Models</span>' +
            `<span class="settings-nav-caption mono-font">Profiles &amp; routing · ${escapeHTML(shortProfile)}</span>` +
          '</button>' +
        '</nav>' +
        '<div class="settings-sidebar-footer mono-font">Additional workspace settings will appear here.</div>' +
      '</aside>'
    );
  }

  function renderDrawerFooterHTML(readOnly, modelsFile, saveText) {
    if (readOnly) {
      return (
        '<div class="models-drawer-footer mono-font">' +
          '<span class="models-footer-path">Read-only · Managed by HATCHERY_UI_ADMINS</span>' +
        '</div>'
      );
    }
    return (
      '<div class="models-drawer-footer mono-font">' +
        `<span class="models-footer-path">Atomic write · ${escapeHTML(modelsFile)}</span>` +
        `<button type="button" id="models-save-btn" class="models-save-btn mono-font"${state.saving ? ' disabled' : ''}>${escapeHTML(saveText)}</button>` +
      '</div>'
    );
  }

  function focusDrawerAfterRender(root, focusInitial, preserved) {
    if (!focusInitial) {
      restoreDrawerFocusAndScroll(root, preserved);
      return;
    }
    const closeBtn = byId('models-drawer-close');
    if (closeBtn && typeof closeBtn.focus === 'function') {
      closeBtn.focus();
    }
  }

  function renderDrawer(focusInitial) {
    const root = byId('models-drawer-root');
    if (!root) {
      return;
    }
    if (!hasModelsData() || !state.open) {
      syncShellSettingsClass();
      root.textContent = '';
      return;
    }

    syncShellSettingsClass();
    const preserved = focusInitial ? { scrollTop: 0, focusSelector: '' } : captureDrawerFocusAndScroll(root);
    const readOnly = !isAdminSession();
    const envUpper = state.env.toUpperCase();
    const version = Number(state.data.version) || 0;
    const modelsFile = state.data.models_file || DEFAULT_MODELS_FILE;
    const catalogItems = sortedCatalogItems(state.data.catalog);
    const roles = buildRoleList(state.data);
    const rowsHTML = roles.map((roleItem) => renderRoleRowHTML(roleItem, catalogItems, readOnly)).join('');
    const saveText = state.saving ? 'SAVING...' : `SAVE ${envUpper} ROUTING`;
    const shortProfile = shortProfileLabel(state.draft.activeProfile || state.data.active_profile);
    const readOnlyBadge = readOnly
      ? '<span class="models-readonly-badge mono-font">READ-ONLY</span>'
      : '';

    root.innerHTML =
      '<div id="models-drawer" class="models-drawer-backdrop settings-workspace">' +
        renderSettingsSidebarHTML(shortProfile) +
        '<section class="settings-main" aria-labelledby="models-drawer-title">' +
          '<div class="models-drawer-panel" tabindex="-1">' +
            '<div class="corner-tl" aria-hidden="true"></div>' +
            '<div class="corner-tr" aria-hidden="true"></div>' +
            '<div class="corner-bl" aria-hidden="true"></div>' +
            '<div class="corner-br" aria-hidden="true"></div>' +
            '<div class="models-drawer-header">' +
              '<div class="models-drawer-header-meta">' +
                `<span class="models-env-pill mono-font" data-models-env="${escapeHTML(state.env)}">${escapeHTML(envUpper)}</span>` +
                '<h2 id="models-drawer-title" class="models-drawer-title display-font">Model Routing</h2>' +
                `<span id="models-version-badge" class="models-version-badge mono-font tabular">models.json · v${escapeHTML(version)}</span>` +
                readOnlyBadge +
              '</div>' +
            '</div>' +
            '<div class="models-profiles-section">' +
              '<div class="models-section-kicker mono-font">Active Routing Profile (Takes Effect Next Run · Zero Restarts)</div>' +
              `<div class="models-profile-pills mono-font">${renderProfilePillsHTML(readOnly)}</div>` +
              renderScopeBarHTML(readOnly) +
            '</div>' +
            renderFeedbackHTML() +
            '<div class="models-matrix-scroll">' +
              '<div class="models-matrix-head mono-font">' +
                '<span>Role &amp; Modality Gate</span>' +
                '<span>Runner · Model · Rate / 1M</span>' +
              '</div>' +
              `<div class="models-role-list">${rowsHTML}</div>` +
            '</div>' +
            renderDrawerFooterHTML(readOnly, modelsFile, saveText) +
          '</div>' +
        '</section>' +
      '</div>';

    bindDrawerEvents(root);
    focusDrawerAfterRender(root, focusInitial, preserved);
  }

  function handlePresetClick(profileName) {
    if (!isAdminSession() || !profileName) {
      return;
    }
    state.draft.activeProfile = profileName;
    state.draft.roleOverrides = {};
    state.feedback = null;
    renderDrawer(false);
  }

  function applyGlobalRoleChange(roleName, modelId) {
    const profileDefault = resolveProfileModel(state.data, state.draft.activeProfile, roleName);
    if (modelId === profileDefault) {
      delete state.draft.roleOverrides[roleName];
    } else {
      state.draft.roleOverrides[roleName] = modelId;
    }
  }

  function applyProjectRoleChange(roleItem, modelId) {
    const proj = state.selectedProject;
    const globalModel = resolveGlobalModel(state.data, state.draft, roleItem);
    const existing = state.draft.projectOverrides[proj] || {};
    if (modelId === globalModel) {
      delete existing[roleItem.role];
      if (Object.keys(existing).length === 0) {
        delete state.draft.projectOverrides[proj];
      } else {
        state.draft.projectOverrides[proj] = existing;
      }
      return;
    }
    existing[roleItem.role] = modelId;
    state.draft.projectOverrides[proj] = existing;
  }

  function handleRoleSelectChange(roleName, modelId) {
    if (!isAdminSession()) {
      return;
    }
    const roleItem = buildRoleList(state.data).find((r) => r.role === roleName);
    if (!roleItem) {
      return;
    }
    if (roleItem.requires_vision && isTextOnlyModel(state.data, modelId)) {
      state.feedback = {
        kind: 'error',
        message: `${modelId} is text-only and blocked for ${roleItem.label} (vision required).`,
      };
      renderDrawer(false);
      return;
    }
    if (state.selectedProject) {
      applyProjectRoleChange(roleItem, modelId);
    } else {
      applyGlobalRoleChange(roleName, modelId);
    }
    state.feedback = null;
    renderDrawer(false);
  }

  function bindProfileAndScopeEvents(root) {
    const profileBtns = root.querySelectorAll('.models-profile-pill[data-profile]');
    for (const btn of profileBtns) {
      btn.addEventListener('click', () => {
        handlePresetClick(btn.dataset.profile);
      });
    }

    const scopeSelect = byId('models-scope-select');
    if (scopeSelect) {
      scopeSelect.addEventListener('change', () => {
        if (!isAdminSession()) {
          return;
        }
        state.selectedProject = scopeSelect.value;
        state.feedback = null;
        renderDrawer(false);
      });
    }

    const clearProjBtn = byId('models-clear-project-btn');
    if (clearProjBtn) {
      clearProjBtn.addEventListener('click', () => {
        if (isAdminSession() && state.selectedProject) {
          delete state.draft.projectOverrides[state.selectedProject];
          state.feedback = null;
          renderDrawer(false);
        }
      });
    }
  }

  function bindDrawerEvents(root) {
    const closeBtn = byId('models-drawer-close');
    if (closeBtn) {
      closeBtn.addEventListener('click', () => {
        closeDrawer(true);
      });
    }

    if (!isAdminSession()) {
      return;
    }

    bindProfileAndScopeEvents(root);

    const roleSelects = root.querySelectorAll('select[data-role-select]');
    for (const selectEl of roleSelects) {
      selectEl.addEventListener('change', () => {
        handleRoleSelectChange(selectEl.dataset.roleSelect, selectEl.value);
      });
    }

    const reloadBtn = byId('models-reload-btn');
    if (reloadBtn) {
      reloadBtn.addEventListener('click', () => {
        reloadModels().catch(handleUnexpectedError);
      });
    }

    const saveBtn = byId('models-save-btn');
    if (saveBtn) {
      saveBtn.addEventListener('click', () => {
        saveModels().catch(handleUnexpectedError);
      });
    }
  }

  function openDrawer(options) {
    const opts = options && typeof options === 'object' ? options : {};
    if (!hasModelsData()) {
      state.pendingOpen = true;
      return;
    }
    state.pendingOpen = false;
    state.open = true;
    state.feedback = null;
    hydrateDraft(state.data);
    syncShellSettingsClass();
    renderTrigger();
    renderDrawer(true);
    if (!opts.skipViewSync && state.api && typeof state.api.setView === 'function') {
      state.api.setView('settings', { tab: 'models', fromModelsModule: true });
    }
  }

  function closeDrawer(restoreFocus, options) {
    const opts = options && typeof options === 'object' ? options : {};
    state.pendingOpen = false;
    if (!state.open) {
      return;
    }
    state.open = false;
    state.feedback = null;
    syncShellSettingsClass();
    renderDrawer(false);
    renderTrigger();
    if (!opts.skipViewSync && state.api && typeof state.api.setView === 'function') {
      state.api.setView('floor', { fromModelsModule: true });
    }
    if (restoreFocus) {
      const trigger = byId('models-drawer-trigger');
      if (trigger && typeof trigger.focus === 'function') {
        trigger.focus();
      }
    }
  }

  function syncFromRoute(view) {
    if (view === 'settings') {
      if (hasModelsData()) {
        if (!state.open) {
          openDrawer({ skipViewSync: true });
        }
      } else {
        state.pendingOpen = true;
      }
      return;
    }
    state.pendingOpen = false;
    if (state.open) {
      closeDrawer(false, { skipViewSync: true });
    }
  }

  function handleDocumentKeydown(event) {
    if (!state.open || event.key !== 'Escape') {
      return;
    }
    event.preventDefault();
    event.stopPropagation();
    closeDrawer(true);
  }

  function handleUnexpectedError(err) {
    state.saving = false;
    state.loading = false;
    if (hasModelsData() && state.open) {
      state.feedback = {
        kind: 'error',
        message: err && err.message ? err.message : 'Unable to reach Model Routing API.',
      };
      renderDrawer(false);
    }
  }

  async function parseErrorBody(response) {
    try {
      const payload = await response.json();
      if (payload && typeof payload.error === 'string' && payload.error.trim() !== '') {
        return payload.error.trim();
      }
    } catch {
      // Fall back to HTTP status message if response is not JSON.
    }
    return `Request failed with HTTP ${response.status}`;
  }

  function applyLoadedModels(data, preserveOpen) {
    state.data = data;
    state.loading = false;
    state.selectedProject = '';
    if (data && typeof data === 'object') {
      hydrateDraft(data);
      if (state.pendingOpen) {
        state.pendingOpen = false;
        state.open = true;
      }
      if (!preserveOpen) {
        state.feedback = null;
      }
    } else {
      state.pendingOpen = false;
      state.open = false;
      state.feedback = null;
    }
    syncShellSettingsClass();
    renderTrigger();
    renderDrawer(false);
  }

  function handleLoadModelsError(err) {
    if (err && err.name === 'AbortError') {
      return;
    }
    state.loading = false;
    if (!hasModelsData()) {
      state.data = null;
      state.open = false;
      syncShellSettingsClass();
      renderTrigger();
      renderDrawer(false);
      return;
    }
    state.feedback = {
      kind: 'error',
      message: (err && err.message) || 'Unable to load model routing.',
    };
    renderDrawer(false);
  }

  async function loadModels(nextEnv, options) {
    const env = normalizeEnv(nextEnv || state.env);
    const preserveOpen = Boolean(options && options.preserveOpen);
    state.env = env;
    state.requestSeq += 1;
    const seq = state.requestSeq;

    if (state.fetchController) {
      state.fetchController.abort();
    }
    const controller = typeof AbortController === 'function' ? new AbortController() : null;
    state.fetchController = controller;
    state.loading = true;

    try {
      const fetchOpts = { headers: { Accept: 'application/json' } };
      if (controller) {
        fetchOpts.signal = controller.signal;
      }
      const response = await fetch(`/api/v1/models?env=${encodeURIComponent(env)}`, fetchOpts);
      if (seq !== state.requestSeq) {
        return null;
      }
      if (!response.ok) {
        throw new Error(await parseErrorBody(response));
      }
      const data = await response.json();
      if (seq !== state.requestSeq) {
        return null;
      }
      applyLoadedModels(data, preserveOpen);
      return data;
    } catch (err) {
      handleLoadModelsError(err);
      return null;
    } finally {
      if (state.fetchController === controller) {
        state.fetchController = null;
      }
    }
  }

  async function reloadModels() {
    const loaded = await loadModels(state.env, { preserveOpen: true });
    if (loaded && loaded.is_admin === true) {
      state.feedback = {
        kind: 'success',
        message: `Reloaded latest models.json · v${loaded.version}`,
      };
      renderDrawer(false);
    }
  }

  async function applySaveResponse(response) {
    if (response.status === 409) {
      const msg = await parseErrorBody(response);
      state.saving = false;
      state.feedback = {
        kind: 'conflict',
        message: `Version conflict (${msg}). Reload latest version before saving.`,
      };
      renderDrawer(false);
      return null;
    }
    if (!response.ok) {
      const msg = await parseErrorBody(response);
      state.saving = false;
      state.feedback = { kind: 'error', message: msg };
      renderDrawer(false);
      return null;
    }
    const saved = await response.json();
    state.data = saved;
    state.saving = false;
    hydrateDraft(saved);
    state.feedback = {
      kind: 'success',
      message: `Saved v${saved.version} · Takes effect next run`,
    };
    renderTrigger();
    renderDrawer(false);
    return saved;
  }

  async function saveModels() {
    if (!isAdminSession() || state.saving) {
      return null;
    }
    const guardrailError = validateDraftVisionGuardrail(state.data, state.draft);
    if (guardrailError) {
      state.feedback = { kind: 'error', message: guardrailError };
      renderDrawer(false);
      return null;
    }

    state.saving = true;
    state.feedback = null;
    renderDrawer(false);

    const payload = {
      expected_version: Number(state.data.version) || 0,
      active_profile: state.draft.activeProfile,
      role_overrides: cloneStringMap(state.draft.roleOverrides),
      project_overrides: cloneProjectOverrides(state.draft.projectOverrides),
    };

    try {
      const response = await fetch(`/api/v1/admin/models?env=${encodeURIComponent(state.env)}`, {
        method: 'PUT',
        headers: {
          Accept: 'application/json',
          'Content-Type': 'application/json',
        },
        body: JSON.stringify(payload),
      });
      return await applySaveResponse(response);
    } catch (err) {
      state.saving = false;
      state.feedback = {
        kind: 'error',
        message: (err && err.message) || 'Network error while saving routing.',
      };
      renderDrawer(false);
      return null;
    }
  }

  function init(api) {
    state.api = api || globalThis.HatcheryCockpit || null;
    if (!state.boundKeydown) {
      document.addEventListener('keydown', handleDocumentKeydown);
      state.boundKeydown = true;
    }
    const cockpitState = state.api && typeof state.api.getState === 'function'
      ? state.api.getState()
      : null;
    const currentEnv = (cockpitState && cockpitState.env) || 'prod';
    const wantOpen = Boolean(cockpitState && cockpitState.view === 'settings');
    state.pendingOpen = wantOpen;
    loadModels(currentEnv, { preserveOpen: wantOpen }).catch(handleUnexpectedError);
  }

  function onEnvChange(nextEnv) {
    const normalized = normalizeEnv(nextEnv);
    state.selectedProject = '';
    loadModels(normalized, { preserveOpen: state.open || state.pendingOpen }).catch(handleUnexpectedError);
  }

  const modelsModule = {
    name: 'admin-models-drawer',
    init,
    onEnvChange,
    syncFromRoute,
    openDrawer,
    closeDrawer,
    loadModels,
    saveModels,
    shortProfileLabel,
    validateDraftVisionGuardrail,
  };

  if (globalThis.HatcheryCockpit && typeof globalThis.HatcheryCockpit.registerModelsModule === 'function') {
    globalThis.HatcheryCockpit.registerModelsModule(modelsModule);
  }
})();
