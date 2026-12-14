package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSheetLedgerCollapseAndMaximizeCSSContract(t *testing.T) {
	cssPath := filepath.Join("web", "assets", "styles.css")
	raw, err := os.ReadFile(cssPath)
	if err != nil {
		t.Fatalf("read styles.css: %v", err)
	}
	css := string(raw)

	required := []string{
		".phase-ledger--collapsed",
		".ledger-toggle-btn",
		".ledger-heading-summary",
		".live-activity-maximize-btn",
		".sheet-card.is-ledger-collapsed",
		".sheet-card.is-live-activity-maximized",
		"max-height: none;",
	}
	for _, snippet := range required {
		if !strings.Contains(css, snippet) {
			t.Errorf("styles.css missing required SAC-515 selector/rule %q", snippet)
		}
	}

	idx := strings.Index(css, ".sheet-card.is-live-activity-maximized")
	if idx == -1 {
		t.Fatal("missing .sheet-card.is-live-activity-maximized block")
	}
	end := min(idx+600, len(css))
	maxBlock := css[idx:end]
	if strings.Contains(maxBlock, "position: fixed") || strings.Contains(maxBlock, "100vw") {
		t.Errorf("maximized live activity must stay in-pane, not viewport-fullscreen: %s", maxBlock)
	}
}

func TestSheetJSCollapsibleLedgerAndMaximize(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed in PATH; skipping JS sheet UX test")
	}

	sheetJSPath, err := filepath.Abs(filepath.Join("web", "assets", "sheet.js"))
	if err != nil {
		t.Fatalf("resolve sheet.js: %v", err)
	}

	scriptPath := filepath.Join(t.TempDir(), "sheet-ux-test.mjs")
	if err := os.WriteFile(scriptPath, []byte(nodeSheetUXTestScript), 0o600); err != nil {
		t.Fatalf("write node test script: %v", err)
	}

	cmd := exec.Command(nodeBin, scriptPath, sheetJSPath)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("node sheet UX test failed: %v\n%s", runErr, string(out))
	}
}

const nodeSheetUXTestScript = `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const [sheetJsPath] = process.argv.slice(2);
const sheetSource = fs.readFileSync(sheetJsPath, 'utf8');

function toCamel(name) {
  return name.replace(/-([a-z])/g, (_, c) => c.toUpperCase());
}
function toKebab(name) {
  return name.replace(/[A-Z]/g, (m) => '-' + m.toLowerCase());
}

const VOID_TAGS = new Set(['path', 'br', 'hr', 'img', 'input', 'meta', 'link']);

function parseAttrs(raw) {
  const attrs = new Map();
  const re = /([a-zA-Z0-9_:-]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+)))?/g;
  let m;
  while ((m = re.exec(raw)) !== null) {
    const key = m[1];
    const val = m[2] ?? m[3] ?? m[4] ?? '';
    attrs.set(key, val);
  }
  return attrs;
}

class MiniElement {
  constructor(tagName = 'div') {
    this.tagName = tagName.toUpperCase();
    this.children = [];
    this.parentElement = null;
    this._attrs = new Map();
    this._listeners = new Map();
    this._text = '';
    this.scrollTop = 0;
    this.scrollHeight = 600;
    this.clientHeight = 300;
    const self = this;
    this.classList = {
      _set() {
        const raw = self._attrs.get('class') || '';
        return new Set(raw.split(/\s+/).filter(Boolean));
      },
      _save(set) {
        self._attrs.set('class', Array.from(set).join(' '));
      },
      add(...names) {
        const s = this._set();
        for (const n of names) s.add(n);
        this._save(s);
      },
      remove(...names) {
        const s = this._set();
        for (const n of names) s.delete(n);
        this._save(s);
      },
      toggle(name, force) {
        const s = this._set();
        const next = force === undefined ? !s.has(name) : Boolean(force);
        if (next) s.add(name);
        else s.delete(name);
        this._save(s);
        return next;
      },
      contains(name) {
        return this._set().has(name);
      },
    };
    this.dataset = new Proxy({}, {
      get(_, prop) {
        return self._attrs.get('data-' + toKebab(String(prop)));
      },
      set(_, prop, val) {
        self._attrs.set('data-' + toKebab(String(prop)), String(val));
        return true;
      },
      deleteProperty(_, prop) {
        self._attrs.delete('data-' + toKebab(String(prop)));
        return true;
      },
    });
  }

  get id() { return this._attrs.get('id') || ''; }
  set id(v) { this._attrs.set('id', String(v)); }

  get className() { return this._attrs.get('class') || ''; }
  set className(v) { this._attrs.set('class', String(v)); }

  get hidden() { return this._attrs.has('hidden'); }
  set hidden(v) {
    if (v) this._attrs.set('hidden', '');
    else this._attrs.delete('hidden');
  }

  get open() { return this._attrs.has('open'); }
  set open(v) {
    if (v) this._attrs.set('open', '');
    else this._attrs.delete('open');
  }

  get firstChild() { return this.children[0] || null; }

  getAttribute(name) {
    return this._attrs.has(name) ? this._attrs.get(name) : null;
  }
  setAttribute(name, val) {
    this._attrs.set(name, String(val));
  }
  removeAttribute(name) {
    this._attrs.delete(name);
  }
  hasAttribute(name) {
    return this._attrs.has(name);
  }

  append(node) {
    if (node.parentElement) {
      node.parentElement.children = node.parentElement.children.filter((c) => c !== node);
    }
    node.parentElement = this;
    this.children.push(node);
  }

  remove() {
    if (this.parentElement) {
      this.parentElement.children = this.parentElement.children.filter((c) => c !== this);
      this.parentElement = null;
    }
  }

  get textContent() {
    if (this.children.length === 0) return this._text;
    return this._text + this.children.map((c) => c.textContent).join('');
  }
  set textContent(v) {
    this.children = [];
    this._text = String(v ?? '');
  }

  get innerHTML() {
    return this._rawHTML ?? this.children.map((c) => c.outerHTML).join('');
  }
  set innerHTML(html) {
    this._rawHTML = String(html ?? '');
    this.children = parseHTMLIntoNodes(this._rawHTML, this);
    this._text = '';
  }

  get outerHTML() {
    const attrs = Array.from(this._attrs.entries())
      .map(([k, v]) => (v === '' ? k : k + '="' + v + '"'))
      .join(' ');
    const open = '<' + this.tagName.toLowerCase() + (attrs ? ' ' + attrs : '') + '>';
    if (VOID_TAGS.has(this.tagName.toLowerCase())) return open;
    return open + (this._text || this.children.map((c) => c.outerHTML).join('')) + '</' + this.tagName.toLowerCase() + '>';
  }

  set outerHTML(html) {
    if (!this.parentElement) return;
    const nodes = parseHTMLIntoNodes(String(html ?? ''), this.parentElement);
    const idx = this.parentElement.children.indexOf(this);
    if (idx >= 0) {
      this.parentElement.children.splice(idx, 1, ...nodes);
    }
    this.parentElement = null;
  }

  addEventListener(type, fn) {
    if (!this._listeners.has(type)) this._listeners.set(type, []);
    this._listeners.get(type).push(fn);
  }

  dispatchEvent(evt) {
    let cur = this;
    while (cur) {
      const fns = cur._listeners.get(evt.type) || [];
      for (const fn of fns) fn.call(cur, evt);
      cur = cur.parentElement;
    }
  }

  click() {
    this.dispatchEvent({ type: 'click', target: this });
  }

  matchesSingle(sel) {
    let rem = sel.trim();
    if (!rem) return false;
    const tagMatch = rem.match(/^([a-zA-Z0-9_-]+)/);
    if (tagMatch) {
      if (this.tagName.toLowerCase() !== tagMatch[1].toLowerCase()) return false;
      rem = rem.slice(tagMatch[1].length);
    }
    while (rem.length > 0) {
      if (rem.startsWith('#')) {
        const m = rem.match(/^#([a-zA-Z0-9_-]+)/);
        if (!m || this.id !== m[1]) return false;
        rem = rem.slice(m[0].length);
      } else if (rem.startsWith('.')) {
        const m = rem.match(/^\.([a-zA-Z0-9_-]+)/);
        if (!m || !this.classList.contains(m[1])) return false;
        rem = rem.slice(m[0].length);
      } else if (rem.startsWith('[')) {
        const m = rem.match(/^\[([a-zA-Z0-9_-]+)(?:="([^"]*)")?\]/);
        if (!m) return false;
        if (m[2] !== undefined) {
          if (this.getAttribute(m[1]) !== m[2]) return false;
        } else if (!this.hasAttribute(m[1])) {
          return false;
        }
        rem = rem.slice(m[0].length);
      } else {
        return false;
      }
    }
    return true;
  }

  matches(selector) {
    return selector.split(',').some((group) => {
      const parts = group.trim().split(/\s+/);
      if (!this.matchesSingle(parts[parts.length - 1])) return false;
      let cur = this.parentElement;
      for (let i = parts.length - 2; i >= 0; i--) {
        while (cur && !cur.matchesSingle(parts[i])) cur = cur.parentElement;
        if (!cur) return false;
        cur = cur.parentElement;
      }
      return true;
    });
  }

  querySelectorAll(selector) {
    const out = [];
    const walk = (node) => {
      for (const child of node.children) {
        if (child.matches(selector)) out.push(child);
        walk(child);
      }
    };
    walk(this);
    return out;
  }

  querySelector(selector) {
    return this.querySelectorAll(selector)[0] || null;
  }

  closest(selector) {
    let cur = this;
    while (cur) {
      if (cur.matches(selector)) return cur;
      cur = cur.parentElement;
    }
    return null;
  }
}

function parseHTMLIntoNodes(html, parent) {
  const roots = [];
  const stack = [{ children: roots, parent }];
  const tokenRe = /<(\/?)([a-zA-Z0-9_-]+)([^>]*?)(\/?)>|([^<]+)/g;
  let m;
  while ((m = tokenRe.exec(html)) !== null) {
    const top = stack[stack.length - 1];
    if (m[5] !== undefined) {
      if (top.el) top.el._text += m[5];
      continue;
    }
    const isClose = m[1] === '/';
    const tag = m[2].toLowerCase();
    const attrStr = m[3] || '';
    const selfClose = m[4] === '/' || VOID_TAGS.has(tag);
    if (isClose) {
      for (let i = stack.length - 1; i >= 1; i--) {
        if (stack[i].tag === tag) {
          stack.length = i;
          break;
        }
      }
      continue;
    }
    const el = new MiniElement(tag);
    el._attrs = parseAttrs(attrStr);
    el.parentElement = top.el || parent;
    top.children.push(el);
    if (!selfClose) {
      stack.push({ tag, el, children: el.children });
    }
  }
  return roots;
}

let registeredRenderer = null;
const sheetBody = new MiniElement('div');
sheetBody.id = 'inspection-sheet-body';
sheetBody.className = 'sheet-frame sheet-card';

const sandbox = {
  Element: MiniElement,
  document: {
    createElement: (tag) => new MiniElement(tag),
  },
  HatcheryCockpit: {
    registerSheetRenderer(renderer) {
      registeredRenderer = renderer;
    },
    escapeHTML: (v) => String(v ?? '').replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;').replaceAll('"', '&quot;'),
    formatDuration: (s) => Math.floor(Number(s) || 0) + 's',
    sanitizeExternalURL: (u) => u || '',
    findFloorItemByRunId: () => null,
  },
  AbortController,
  fetch: async () => ({ ok: false, status: 500 }),
  Date,
  setTimeout,
  clearTimeout,
};
sandbox.globalThis = sandbox;

vm.runInNewContext(sheetSource, sandbox, { filename: 'sheet.js' });
assert.ok(registeredRenderer, 'sheet.js must register sheetRenderer');

function makeRunDetail(overrides = {}) {
  return {
    run_id: 'run-515',
    env: 'prod',
    issue_id: 'SAC-515',
    title: 'Collapsible Phase Ledger & In-Pane Maximize',
    workflow: 'dev-flow',
    run_state: 'active',
    heartbeat_state: 'live',
    active_phase: 'apply',
    elapsed_seconds: 42,
    total_cost_usd: 0.15,
    total_tokens: 4200,
    phases: [
      {
        key: 'apply',
        label: 'Apply',
        title: 'Apply Phase Ledger',
        status: 'active',
        steps: [
          { id: 'step-1', title: 'Implement sheet toggle', state: 'done', duration_seconds: 12 },
          {
            id: 'step-adv',
            title: 'Adversary review',
            state: 'done',
            findings: [{ severity: 'minor', path: 'sheet.js', line: 10, message: 'Check aria-expanded' }],
          },
          { id: 'step-2', title: 'Run unit tests', state: 'active' },
        ],
      },
    ],
    live_activity: [
      { timestamp: '2026-12-14T10:00:00Z', kind: 'FOCUS', summary: 'Editing sheet.js' },
      { timestamp: '2026-12-14T10:00:05Z', kind: 'EDIT', summary: 'Added collapsible ledger' },
    ],
    ...overrides,
  };
}

// Render initial run
registeredRenderer.render(sheetBody, 'run-515', { env: 'prod' });
registeredRenderer.updateRunDetail(makeRunDetail());

// 1. Open an adversary drawer, then collapse and expand Phase Ledger
const drawer = sheetBody.querySelector('details.adversary-drawer[data-drawer-step-id="step-adv"]');
assert.ok(drawer, 'adversary drawer must exist');
drawer.open = true;

const ledgerToggle = sheetBody.querySelector('[data-ledger-toggle]');
assert.ok(ledgerToggle, 'ledger toggle button must exist inside .ledger-heading');
assert.equal(ledgerToggle.getAttribute('aria-expanded'), 'true');
assert.equal(sheetBody.querySelector('.ledger-heading-summary').textContent, '2/3 · Run unit tests');

ledgerToggle.click();
assert.equal(ledgerToggle.getAttribute('aria-expanded'), 'false');
assert.equal(sheetBody.classList.contains('is-ledger-collapsed'), true);
assert.equal(sheetBody.querySelector('.phase-ledger').classList.contains('phase-ledger--collapsed'), true);
assert.equal(sheetBody.querySelector('.ledger-timeline').hidden, true);
assert.equal(drawer.open, true, 'open step drawer must remain open while collapsed');

// Re-expand and verify drawer is still open
ledgerToggle.click();
assert.equal(ledgerToggle.getAttribute('aria-expanded'), 'true');
assert.equal(sheetBody.classList.contains('is-ledger-collapsed'), false);
assert.equal(sheetBody.querySelector('.ledger-timeline').hidden, false);
assert.equal(sheetBody.querySelector('details.adversary-drawer[data-drawer-step-id="step-adv"]').open, true);

// Collapse again and maximize Live Activity
ledgerToggle.click();
const maxBtn = sheetBody.querySelector('[data-live-maximize-toggle]');
assert.ok(maxBtn, 'maximize toggle button must exist in .live-activity-header');
assert.equal(maxBtn.getAttribute('aria-pressed'), 'false');
assert.match(maxBtn.textContent, /MAXIMIZE/);

maxBtn.click();
assert.equal(maxBtn.getAttribute('aria-pressed'), 'true');
assert.match(maxBtn.textContent, /RESTORE/);
assert.equal(sheetBody.classList.contains('is-live-activity-maximized'), true);
assert.equal(sheetBody.dataset.liveMaximized, 'true');

// 2. Live SSE/poll patch (patchSheetInPlace) must preserve collapse, maximize, and open drawer state
const nextDetail = makeRunDetail({
  elapsed_seconds: 55,
  total_cost_usd: 0.22,
  live_activity: [
    ...makeRunDetail().live_activity,
    { timestamp: '2026-12-14T10:00:10Z', kind: 'VERIFY', summary: 'go test ./cmd/hatchery-ui/...' },
  ],
});
assert.equal(registeredRenderer.updateRunDetail(nextDetail), true);
assert.equal(sheetBody.classList.contains('is-ledger-collapsed'), true, 'patch must preserve ledgerCollapsed');
assert.equal(sheetBody.classList.contains('is-live-activity-maximized'), true, 'patch must preserve liveActivityMaximized');
assert.equal(sheetBody.querySelector('[data-ledger-toggle]').getAttribute('aria-expanded'), 'false');
assert.equal(sheetBody.querySelector('.ledger-timeline').hidden, true);
assert.equal(sheetBody.querySelector('[data-live-maximize-toggle]').getAttribute('aria-pressed'), 'true');
assert.equal(sheetBody.querySelector('details.adversary-drawer[data-drawer-step-id="step-adv"]').open, true, 'patch must preserve open drawer even while ledger is collapsed');
assert.equal(sheetBody.querySelectorAll('.activity-row').length, 3, 'patch must append new activity row');

// 2b. renderFullSheet fallback on the same run also preserves collapse, maximize, and open drawer state
const headerEl = sheetBody.querySelector('[data-sheet-header]');
headerEl.remove();
const fallbackDetail = makeRunDetail({
  elapsed_seconds: 62,
  live_activity: [
    ...nextDetail.live_activity,
    { timestamp: '2026-12-14T10:00:12Z', kind: 'VERDICT', summary: 'All checks green' },
  ],
});
assert.equal(registeredRenderer.updateRunDetail(fallbackDetail), true);
assert.equal(sheetBody.classList.contains('is-ledger-collapsed'), true, 'renderFullSheet fallback must preserve ledgerCollapsed');
assert.equal(sheetBody.classList.contains('is-live-activity-maximized'), true, 'renderFullSheet fallback must preserve liveActivityMaximized');
assert.equal(sheetBody.querySelector('[data-ledger-toggle]').getAttribute('aria-expanded'), 'false');
assert.equal(sheetBody.querySelector('.ledger-timeline').hidden, true);
assert.equal(sheetBody.querySelector('[data-live-maximize-toggle]').getAttribute('aria-pressed'), 'true');
assert.equal(sheetBody.querySelector('details.adversary-drawer[data-drawer-step-id="step-adv"]').open, true);
assert.equal(sheetBody.querySelectorAll('.activity-row').length, 4);

// 3. Smart auto-scroll ("Jump to live") works when paused in maximized mode
const feed = sheetBody.querySelector('[data-live-feed]');
feed.scrollTop = 0;
feed.scrollHeight = 900;
feed.clientHeight = 400;
feed.dispatchEvent({ type: 'scroll', target: feed });
registeredRenderer.appendLiveActivity({ timestamp: '2026-12-14T10:00:15Z', kind: 'FOCUS', summary: 'Paused check' });
const jumpBtn = sheetBody.querySelector('[data-jump-to-live]');
assert.equal(jumpBtn.hidden, false);
assert.match(jumpBtn.textContent, /1 new/);

jumpBtn.click();
assert.equal(jumpBtn.hidden, true);
assert.equal(feed.scrollTop, feed.scrollHeight);

// 4. Restore returns sheet to standard split view
sheetBody.querySelector('[data-live-maximize-toggle]').click();
assert.equal(sheetBody.classList.contains('is-live-activity-maximized'), false);
assert.equal(sheetBody.querySelector('[data-live-maximize-toggle]').getAttribute('aria-pressed'), 'false');

// 5. Switching to a different run resets collapse & maximize state cleanly
registeredRenderer.render(sheetBody, 'run-other', { env: 'prod' });
assert.equal(sheetBody.classList.contains('is-ledger-collapsed'), false);
assert.equal(sheetBody.classList.contains('is-live-activity-maximized'), false);
`
