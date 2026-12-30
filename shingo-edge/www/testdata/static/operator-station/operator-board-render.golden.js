// The operator board's render of one view, written out whole: the header, the
// grid and the footer as operator.js's renderAll draws them (drawHeader with
// the robot panel's toggle, renderGrid, renderFooter), over a small fake DOM,
// each element as its tag, id, classes, data, attributes, style and text, one
// per line, indented by depth. Loads the SHIPPING modules whole into one vm,
// as operator-safe-taps.test.js does. Not a case of TestJSUnits: it needs a
// view, so TestBoard_AHealthyLineDrawsAsItDoes runs it as
//
//	node operator-board-render.golden.js <view.json> <out.txt>
//
// and holds what it writes to a golden.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', 'static', 'operator-station');

const [viewPath, outPath] = process.argv.slice(2);
if (!viewPath || !outPath) {
    console.error('usage: node operator-board-render.golden.js <view.json> <out.txt>');
    process.exit(2);
}

// ── a small fake DOM ─────────────────────────────────────────────────────────

function escapeText(s) {
    return String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
}

class FakeStyle {
    constructor() { this.props = {}; this.cssText = ''; }
    setProperty(k, v) { this.props[k] = v; }
    removeProperty(k) { delete this.props[k]; }
}

class FakeEl {
    constructor(tag) {
        this.tagName = String(tag).toUpperCase();
        this.children = [];
        this.parentNode = null;
        this.listeners = {};
        this.dataset = {};
        this.attrs = {};
        this.className = '';
        this.disabled = false;
        this.title = '';
        this._text = '';
        this._html = null;
        this._style = new FakeStyle();
        const self = this;
        this.classList = {
            add(c) { const l = self.className.split(/\s+/).filter(Boolean); if (l.indexOf(c) < 0) l.push(c); self.className = l.join(' '); },
            remove(c) { self.className = self.className.split(/\s+/).filter(x => x && x !== c).join(' '); },
            contains(c) { return self.className.split(/\s+/).indexOf(c) >= 0; },
            toggle(c, on) { if (on === undefined) on = !this.contains(c); if (on) this.add(c); else this.remove(c); return on; },
        };
    }
    get style() { return this._style; }
    set style(v) { this._style.cssText = String(v); }
    get textContent() {
        if (this.children.length === 0) return this._text;
        return this._text + this.children.map(c => c.textContent).join('');
    }
    set textContent(v) { this._text = v == null ? '' : String(v); this._html = null; this.children = []; }
    get innerHTML() { return this._html != null ? this._html : escapeText(this._text); }
    set innerHTML(v) { this._html = String(v); this._text = ''; this.children = []; }
    get firstChild() { return this.children[0] || null; }
    appendChild(c) {
        if (c.parentNode) c.remove();
        c.parentNode = this; this.children.push(c); return c;
    }
    append(...cs) { cs.forEach(c => this.appendChild(typeof c === 'string' ? document.createTextNode(c) : c)); }
    insertBefore(c, ref) {
        if (c.parentNode) c.remove();
        c.parentNode = this;
        const i = this.children.indexOf(ref);
        if (i < 0) this.children.push(c); else this.children.splice(i, 0, c);
        return c;
    }
    replaceChildren(...cs) { this.children = []; this._text = ''; this._html = null; this.append(...cs); }
    remove() {
        if (this.parentNode) {
            const i = this.parentNode.children.indexOf(this);
            if (i >= 0) this.parentNode.children.splice(i, 1);
        }
        this.parentNode = null;
    }
    setAttribute(k, v) { this.attrs[k] = String(v); }
    getAttribute(k) { return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null; }
    removeAttribute(k) { delete this.attrs[k]; }
    addEventListener(ev, fn) { (this.listeners[ev] = this.listeners[ev] || []).push(fn); }
    removeEventListener() {}
    descendants() {
        const out = [];
        (function walk(n) { n.children.forEach(c => { out.push(c); walk(c); }); })(this);
        return out;
    }
    querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
    querySelectorAll(sel) {
        if (sel[0] === '.') return this.descendants().filter(n => n.classList.contains(sel.slice(1)));
        if (sel[0] === '#') return this.descendants().filter(n => n.id === sel.slice(1));
        return [];
    }
    getBoundingClientRect() { return { top: 0, left: 0, width: 0, height: 0, right: 0, bottom: 0 }; }
}

const byID = {};
const body = new FakeEl('body');
body.dataset.stationId = '1';
const document = {
    body: body,
    getElementById(id) { if (!byID[id]) { byID[id] = new FakeEl('div'); byID[id].id = id; } return byID[id]; },
    createElement(tag) { return new FakeEl(tag); },
    createTextNode(t) { const n = new FakeEl('#text'); n._text = String(t); return n; },
    querySelector(sel) { return body.querySelector(sel); },
    querySelectorAll(sel) { return body.querySelectorAll(sel); },
    addEventListener() {},
    visibilityState: 'visible',
};

// ── load the shipping modules ────────────────────────────────────────────────

// The board's clock is pinned: nothing it draws for a view moves with the
// wall clock.
const NOW = Date.parse('2026-01-01T12:00:00Z');
function fetchStub() {
    return Promise.reject(new Error('the render pin makes no request'));
}
const ctx = vm.createContext({
    console, JSON, Math, Date, Number, Array, Object, String, Promise, Error, RegExp, Map, Set,
    parseInt, isNaN, encodeURIComponent, decodeURIComponent, AbortController,
    setTimeout: (fn, ms) => { const t = setTimeout(fn, ms); if (t.unref) t.unref(); return t; },
    clearTimeout, setInterval: () => 0, clearInterval() {},
    document: document,
    window: { innerWidth: 1280, innerHeight: 800, addEventListener() {} },
    fetch: fetchStub,
    serverNow: () => NOW,
    formatClock: (iso) => String(iso),
    toast() {},
    mountFlowPanel() {}, openFlowPanel() {}, syncFlowPanel() {},
    ensureComposer: async () => ({ openPicker() {} }),
    openKeypad() {},
});
ctx.globalThis = ctx;

function loadModule(name) {
    let src = fs.readFileSync(path.join(SRC_DIR, name), 'utf8');
    src = src.replace(/^import\s[\s\S]*?from\s+['"][^'"]+['"];?[ \t]*$/gm, '');
    const exported = [];
    src = src.replace(/^export\s+(async\s+function|function|const|let)\s+(\w+)/gm, function (_, kw, n) {
        exported.push(n);
        return kw + ' ' + n;
    });
    src = src.replace(/^export\s*\{[^}]*\};?/gm, '');
    const wrapped = '(function () {\n' + src + '\nreturn { ' + exported.map(n => n + ': ' + n).join(', ') + ' };\n})()';
    Object.assign(ctx, vm.runInContext(wrapped, ctx, { filename: name }));
}
['../../../../shared/esc.js', '../../../../shared/count.js', '../../../../shared/count-words.js', 'order-status.js',
    'operator-util.js', 'operator-state.js', 'operator-window-state.js', 'operator-board-model.js', 'operator-board.js',
    'operator-supply-refusal.js', 'operator-load-bin.js', 'operator-release.js', 'operator-tile.js', 'operator-modal.js',
    'operator-render.js', 'operator-robot-panel.js',
].forEach(loadModule);
ctx.openInstructions = function () {};
ctx.wireInstructions = function () {};

const loadView = async () => {};
ctx.setRenderRefs({ openModal: ctx.openModal, openLoadBin: ctx.openLoadBin, loadView: loadView, cardAction: ctx.cellCardAction });
ctx.setModalLoadView(loadView);
ctx.setLoadView(loadView);
ctx.setReleaseRefs({ renderModal: ctx.renderModal, modalOpening: ctx.modalOpening, closeModalFrom: ctx.closeModalFrom,
    loadView: loadView });

// ── render the view as renderAll does ───────────────────────────────────────

const view = JSON.parse(fs.readFileSync(viewPath, 'utf8'));
ctx.setView(view);
// The board's link to its Edge: the stream up and the view just fetched.
ctx.setLink({ answering: true, dataAt: new Date(NOW).toISOString() });
ctx.renderHeader();
const toggle = ctx.robotPanelToggle(view);
if (toggle) document.getElementById('os-header-actions').appendChild(toggle);
ctx.renderGrid();
ctx.renderFooter();

// ── write it out ─────────────────────────────────────────────────────────────

function line(n) {
    const parts = [n.tagName === '#TEXT' ? '#text' : n.tagName.toLowerCase()];
    if (n.id) parts.push('#' + n.id);
    if (n.className) parts.push('.' + String(n.className).trim().split(/\s+/).join('.'));
    Object.keys(n.dataset).sort().forEach(k => parts.push('data-' + k + '=' + JSON.stringify(String(n.dataset[k]))));
    Object.keys(n.attrs).sort().forEach(k => parts.push(k + '=' + JSON.stringify(n.attrs[k])));
    if (n.title) parts.push('title=' + JSON.stringify(n.title));
    if (n.disabled) parts.push('disabled');
    if (n._style.cssText) parts.push('style=' + JSON.stringify(n._style.cssText));
    Object.keys(n._style.props).sort().forEach(k => parts.push('style.' + k + '=' + JSON.stringify(n._style.props[k])));
    if (n._html != null) parts.push('html=' + JSON.stringify(n._html));
    else if (n._text) parts.push('text=' + JSON.stringify(n._text));
    return parts.join(' ');
}
const out = [];
function walk(n, depth) {
    out.push('  '.repeat(depth) + line(n));
    n.children.forEach(c => walk(c, depth + 1));
}
['os-header-info', 'os-header-actions', 'os-grid', 'os-footer-badge', 'os-footer-status'].forEach(id => {
    walk(document.getElementById(id), 0);
});
body.children.forEach(c => walk(c, 0));
fs.writeFileSync(outPath, out.join('\n') + '\n');
