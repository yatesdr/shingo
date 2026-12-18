// Safe taps on the operator station: a modal closed or refused leaves nothing
// dead or frozen, a finished request closes only the modal it came from, and
// one tap sends one request. Loads the SHIPPING modules whole (operator-render, operator-board,
// operator-modal, operator-release, operator-load-bin, operator-supply-refusal,
// operator-board-model, operator-window-state, operator-state, operator-util,
// order-status) into one vm with a small fake DOM, as
// operator-loader-station.test.js does, with the network held where a test
// needs a request in flight, failed where it needs a refusal. A case of
// TestJSUnits.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', 'static', 'operator-station');

let passed = 0, failed = 0;
// A tap whose request is held forever leaves nothing on the event loop and
// node exits 0 halfway through; a run that did not reach its end fails.
let finished = false;
process.on('exit', function (code) {
    if (!finished && code === 0) { console.error('FAIL: the test did not reach its end'); process.exitCode = 1; }
});
function eq(got, want, label) {
    const g = JSON.stringify(got), w = JSON.stringify(want);
    if (g === w) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label + '\n   got:  ' + g + '\n   want: ' + w);
}

// ── a small fake DOM ─────────────────────────────────────────────────────────

function escapeText(s) {
    return String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
}
function unescapeAttr(s) {
    return s.replace(/&quot;/g, '"').replace(/&lt;/g, '<').replace(/&gt;/g, '>').replace(/&amp;/g, '&');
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
        this._text = '';
        this._html = null;
        this._style = new FakeStyle();
        const self = this;
        this.classList = {
            add(c) { const l = self.className.split(/\s+/).filter(Boolean); if (l.indexOf(c) < 0) l.push(c); self.className = l.join(' '); },
            remove(c) { self.className = self.className.split(/\s+/).filter(x => x && x !== c).join(' '); },
            contains(c) { return self.className.split(/\s+/).indexOf(c) >= 0; },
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
    set innerHTML(v) { this._html = String(v); this._text = ''; this.children = []; this._wired = null; }
    get firstChild() { return this.children[0] || null; }
    appendChild(c) {
        if (c.parentNode) c.remove();
        c.parentNode = this; this.children.push(c); return c;
    }
    insertBefore(c, ref) {
        if (c.parentNode) c.remove();
        c.parentNode = this;
        const i = this.children.indexOf(ref);
        if (i < 0) this.children.push(c); else this.children.splice(i, 0, c);
        return c;
    }
    remove() {
        if (this.parentNode) {
            const i = this.parentNode.children.indexOf(this);
            if (i >= 0) this.parentNode.children.splice(i, 1);
        }
        this.parentNode = null;
        this.removed = true;
    }
    setAttribute(k, v) { this.attrs[k] = v; }
    addEventListener(ev, fn) { (this.listeners[ev] = this.listeners[ev] || []).push(fn); }
    click(target) {
        const evt = { target: target || this, currentTarget: this, stopPropagation() {}, preventDefault() {} };
        return Promise.all((this.listeners.click || []).map(fn => fn.call(this, evt)));
    }
    descendants() {
        const out = [];
        (function walk(n) { n.children.forEach(c => { out.push(c); walk(c); }); })(this);
        return out;
    }
    querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
    querySelectorAll(sel) {
        // A modal writes an HTML string and wires every [data-action] in it;
        // the fake reads them back out of the string, once per write, so the
        // listeners it wires are the ones a tap reaches.
        if (sel === '[data-action]' && this._html != null) {
            if (!this._wired) this._wired = actionsInHTML(this._html);
            return this._wired;
        }
        if (sel[0] === '.') return this.descendants().filter(n => n.classList.contains(sel.slice(1)));
        return [];
    }
}

// actionsInHTML returns one fake element per tag carrying data-action, with
// the action (as the browser decodes it), whether it is disabled, and (for a
// button) its label.
function actionsInHTML(html) {
    const out = [];
    const re = /<(\w+)\b([^>]*)\bdata-action="([^"]*)"([^>]*)>/g;
    let m;
    while ((m = re.exec(html)) !== null) {
        const n = new FakeEl(m[1]);
        n.dataset.action = unescapeAttr(m[3]);
        n.disabled = /\sdisabled\b/.test(m[2] + m[4]);
        if (m[1] === 'button') {
            const end = html.indexOf('</button>', re.lastIndex);
            n._text = unescapeAttr(html.slice(re.lastIndex, end));
        }
        out.push(n);
    }
    return out;
}

const byID = {};
const body = new FakeEl('body');
body.dataset.stationId = '7';
const document = {
    body: body,
    getElementById(id) { if (!byID[id]) { byID[id] = new FakeEl('div'); byID[id].id = id; } return byID[id]; },
    createElement(tag) { return new FakeEl(tag); },
    createTextNode(t) { const n = new FakeEl('#text'); n._text = String(t); return n; },
    querySelector(sel) { return body.querySelector(sel); },
    querySelectorAll(sel) {
        const m = /^#([\w-]+) (\w+)$/.exec(sel);
        if (m) return document.getElementById(m[1]).descendants().filter(n => n.tagName === m[2].toUpperCase());
        return body.querySelectorAll(sel);
    },
};

// ── the network: every request captured; answered at once, or held ─────────

let requests = [];
// held: while true, a POST waits until release() answers it. fail: the next
// answers are a refusal (409 with an error).
let held = false;
let failNext = 0;
// pendingNext: the next answers are 202 pending (an ask Core has not answered
// within the tap's wait).
let pendingNext = 0;
// refusals: the bodies the next refused answers carry, in order (else
// {"error":"refused"}).
let refusals = [];
let waiting = [];
function pendingAnswer() {
    const body = { status: 'pending', pending: true, notice: 'sent — waiting for Core' };
    const res = { ok: true, status: 202, json: async () => body, text: async () => JSON.stringify(body), clone() { return res; } };
    return res;
}
function answer(ok, refusal) {
    const no = refusal || { error: 'refused' };
    const res = {
        ok: ok, status: ok ? 200 : 409,
        json: async () => (ok ? {} : no),
        text: async () => (ok ? '{}' : JSON.stringify(no)),
        clone() { return res; },
    };
    return res;
}
function fetchStub(url, opts) {
    opts = opts || {};
    const method = opts.method || 'GET';
    requests.push({ method: method, url: url, body: opts.body === undefined ? undefined : JSON.parse(opts.body) });
    if (method === 'GET') return Promise.resolve(answer(true));
    if (pendingNext > 0) { pendingNext--; return Promise.resolve(pendingAnswer()); }
    const ok = failNext > 0 ? (failNext--, false) : true;
    const refusal = ok ? undefined : refusals.shift();
    if (!held) return Promise.resolve(answer(ok, refusal));
    return new Promise(function (resolve, reject) {
        waiting.push(function () { resolve(answer(ok, refusal)); });
        if (opts.signal) {
            opts.signal.addEventListener('abort', function () {
                const e = new Error('aborted'); e.name = 'AbortError'; reject(e);
            });
        }
    });
}
// release answers every held request.
async function release() {
    held = false;
    const w = waiting; waiting = [];
    w.forEach(fn => fn());
    await flush();
}
// answerHeld answers the requests held so far and keeps holding the next.
async function answerHeld() {
    const w = waiting; waiting = [];
    w.forEach(fn => fn());
    await flush();
}
function posts() {
    return requests.filter(r => r.method !== 'GET').map(r => ({ method: r.method, url: r.url, body: r.body }));
}
function flush() {
    return new Promise(r => setImmediate(r)).then(() => new Promise(r => setImmediate(r)))
        .then(() => new Promise(r => setImmediate(r)));
}

// ── load the shipping modules ────────────────────────────────────────────────

let composerOpens = 0;
// fastTimers: a timer of 10 s or more fires at once, so a request timeout is
// reached without the wait.
let fastTimers = false;
const ctx = vm.createContext({
    console, JSON, Math, Date, Number, Array, Object, String, Promise, Error, RegExp, Map, Set,
    parseInt, isNaN, encodeURIComponent, decodeURIComponent, AbortController,
    setTimeout: (fn, ms) => {
        const t = setTimeout(fn, fastTimers && ms >= 10000 ? 0 : ms);
        if (t.unref) t.unref();
        return t;
    },
    clearTimeout,
    document: document,
    window: { innerWidth: 1280, innerHeight: 800, addEventListener() {} },
    fetch: fetchStub,
    serverNow: () => Date.now(),
    formatClock: (iso) => String(iso),
    mountFlowPanel() {}, openFlowPanel() {}, syncFlowPanel() {},
    // The composer's picker, as the header's CHANGEOVER opens it.
    ensureComposer: async () => ({ openPicker() { composerOpens++; } }),
    openKeypad() {},
});
ctx.globalThis = ctx;

// The notice, real, in a scope of its own (lend-notice.js): the station's
// toasts are drawn by it, as on the kiosk. Their lifetimes run on real time,
// not on fastTimers, which is for a request's deadline (a 5 min error toast
// would go at once).
require('./lend-notice.js')(ctx, { timers: {
    setTimeout: (fn, ms) => { const t = setTimeout(fn, ms); if (t.unref) t.unref(); return t; },
    clearTimeout,
} });
// toastsUp is the toasts up, oldest first (none before the first toast makes
// the notice's stack, and none once resetDOM has emptied the page); toastWords
// is a toast's words, without its × or its button.
function toastsUp() {
    const stack = document.querySelector('.notice-stack');
    return stack ? stack.children.filter(t => !t.removed) : [];
}
function toastWords(t) { return t.querySelector('.notice-text').textContent; }

const mods = {};
function loadModule(name) {
    let src = fs.readFileSync(path.join(SRC_DIR, name), 'utf8');
    src = src.replace(/^import\s[\s\S]*?from\s+['"][^'"]+['"];?[ \t]*$/gm, '');
    const exported = [];
    src = src.replace(/^export\s+(async\s+function|function|const|let)\s+(\w+)/gm, function (_, kw, n) {
        exported.push(n);
        return kw + ' ' + n;
    });
    src = src.replace(/^export\s*\{[^}]*\};?/gm, '');
    const fns = [];
    src.replace(/^(?:async\s+)?function\s+(\w+)/gm, function (_, n) { fns.push(n); return _; });
    const wrapped = '(function () {\n' + src + '\nreturn { exported: {' +
        exported.map(n => n + ': ' + n).join(', ') + '}, fns: {' +
        fns.map(n => n + ': ' + n).join(', ') + '} };\n})()';
    const out = vm.runInContext(wrapped, ctx, { filename: name });
    Object.assign(ctx, out.exported);
    mods[name] = out.fns;
}
['../../../../shared/esc.js', '../../../../shared/count.js', '../../../../shared/count-words.js', 'order-status.js', 'operator-util.js', 'operator-state.js', 'operator-window-state.js',
    'operator-board-model.js', 'operator-board.js', 'operator-supply-refusal.js', 'operator-load-bin.js',
    'operator-release.js', 'operator-modal.js', 'operator-render.js',
].forEach(loadModule);

// Wired as operator.js wires them.
let viewLoads = 0;
const loadView = async () => { viewLoads++; };
ctx.setRenderRefs({ openModal: ctx.openModal, openLoadBin: ctx.openLoadBin, loadView: loadView });
ctx.setModalLoadView(loadView);
ctx.setLoadView(loadView);
ctx.setReleaseRefs({ renderModal: ctx.renderModal, modalOpening: ctx.modalOpening, closeModalFrom: ctx.closeModalFrom,
    loadView: loadView });

const REL = mods['operator-release.js'];

// ── views ────────────────────────────────────────────────────────────────────

// pressTile is a press node with its claim: consume (a prompt with a part to
// pick) or produce (RELEASE posts at once).
function pressTile(id, role, o) {
    o = o || {};
    return {
        node: { id: id, process_id: 1, core_node_name: 'PLN_' + id, name: 'PLN_' + id },
        runtime: { remaining_uop_cached: o.uop == null ? 5 : o.uop, active_bin_id: 1 },
        active_claim: { id: 40 + id, core_node_name: 'PLN_' + id, role: role, swap_mode: 'single_robot',
            payload_code: 'PART-A', allowed_payload_codes: ['PART-A'], uop_capacity: 20 },
        orders: o.orders || [], swap_ready: false, releases_as_pair: false,
        release_offers: Object.fromEntries((o.orders || []).map(x => [String(x.id), offerOf(role, ['PART-A'])])),
        bin_state: { occupied: true, payload_code: 'PART-A', stocked: true, bin_label: 'BIN-1' },
    };
}
// offerOf is the offer the server ships for a leg at a press tile
// (release.OfferFor): a consume release with a count asks, with PULL PARTS;
// a produce release posts at the press.
function offerOf(role, parts) {
    return role === 'consume'
        ? { header: 'steady', pull: true, parts: parts, count: true, buttons: ['release_partial', 'bin_empty'], asks: true }
        : { header: '', pull: false, count: false, buttons: ['release'], asks: false };
}
// staged is an order standing at the node's wait, which offers RELEASE.
function staged(id, nodeName) {
    return { id: id, uuid: 'u-' + id, order_type: 'complex', status: 'staged', payload_code: 'PART-A',
        source_node: '', delivery_node: nodeName, created_at: new Date().toISOString() };
}
// loaderTile is a loader tile as BuildView ships it (tile.loader, no claim).
function loaderTile(id, core, o) {
    o = o || {};
    const role = o.role || 'produce';
    const t = {
        node: { id: id, process_id: 1, core_node_name: core, name: core },
        runtime: { remaining_uop_cached: o.uop || 0 },
        loader: { role: role, layout: 'shared_window', replenishment: 'operator', outbound_dest: '',
            parts: (o.parts || ['PART-A']).map(c => ({ code: c })), leaves_bare: false, pulled_directly: false },
        orders: o.orders || [], swap_ready: false, releases_as_pair: false,
    };
    if (role === 'consume') t.loader.carriers = ['TOTE-1', 'TOTE-2'];
    if (o.bin !== undefined) t.bin_state = o.bin;
    return t;
}
function setView(nodes, extra) {
    const view = Object.assign({
        station: { id: 7, name: 'Press station', health_status: 'online' },
        process: { id: 1, name: 'PRESS', active_style_id: 11, target_style_id: 11 },
        current_style: { id: 11, name: 'STYLE-1' },
        available_styles: [{ id: 11, name: 'STYLE-1' }, { id: 12, name: 'STYLE-2' }],
        nodes: nodes,
    }, extra || {});
    ctx.setView(view);
    return view;
}

const modal = document.getElementById('node-modal');
const content = document.getElementById('node-modal-content');

function resetDOM() {
    body.children = [];
    requests = [];
    viewLoads = 0;
    held = false;
    failNext = 0;
    refusals = [];
    waiting = [];
    ctx.closeModal();
    content.innerHTML = '';
}
function actions() { return content.querySelectorAll('[data-action]'); }
function action(match) {
    const a = actions().find(n => n.dataset.action === match || n.dataset.action.indexOf(match) === 0 || n.textContent === match);
    if (!a) throw new Error('no action ' + match + ' in ' + JSON.stringify(actions().map(n => n.dataset.action)));
    return a;
}
// tapModal taps a node modal control the way its listener sees it.
async function tapModal(match) {
    await ctx.handleModalAction({ currentTarget: action(match) });
    await flush();
}
// tapPrompt taps a release prompt control.
async function tapPrompt(match) {
    await REL.handleReleasePromptAction({ currentTarget: action(match) });
    await flush();
}
function overlays() { return body.children.filter(n => !n.removed && n.classList.contains('os-co-picker-overlay')); }
function overlayButton(label) {
    const o = overlays()[overlays().length - 1];
    const b = o && o.descendants().find(n => n.tagName === 'BUTTON' && n.textContent === label);
    if (!b) throw new Error('no overlay button ' + label);
    return b;
}
async function tap(node) { await node.click(); await flush(); }

// ═════════════════════════════════════════════════════════════════════════════
(async function main() {

// ── A release prompt closed or refused leaves nothing dead or frozen ─────────
{
    // The prompt open on a consume node, then the backdrop tapped: the prompt
    // is closed with the modal (a bug fixed: closeModal left the prompt's
    // state set, and the board skipped every later repaint of the modal).
    resetDOM();
    setView([pressTile(1, 'consume', { orders: [staged(501, 'PLN_1')] })]);
    ctx.openModal(1);
    await tapModal('release-prompt:');
    eq(ctx.isReleasePromptOpen(), true, 'RELEASE on a consume node opens the prompt');
    await modal.click(modal);
    eq([modal.classList.contains('active'), ctx.isReleasePromptOpen()], [false, false],
        'the backdrop closes the modal and the prompt with it');

    // A refused release: the prompt stays, live (a bug fixed: its state was
    // dropped before the post, so every button, CANCEL too, did nothing).
    resetDOM();
    ctx.openModal(1);
    await tapModal('release-prompt:');
    failNext = 1;
    await tapPrompt('release-submit-parts');
    eq(posts().length, 1, 'the submit posts once');
    eq([ctx.isReleasePromptOpen(), action('release-submit-parts').disabled], [true, false],
        'refused: the prompt stays open and its buttons are live');
    await tapPrompt('release-cancel');
    eq([ctx.isReleasePromptOpen(), actions().some(a => a.dataset.action === 'close')], [false, true],
        'refused: CANCEL closes the prompt and shows the node modal');
}
{
    // A finished request closes only the modal it came from (a bug fixed: it
    // closed whatever modal was open when the answer came).
    resetDOM();
    setView([pressTile(1, 'produce', { orders: [staged(601, 'PLN_1')] }),
        pressTile(2, 'produce', { orders: [staged(602, 'PLN_2')] })]);
    ctx.openModal(1);
    held = true;
    const pending = ctx.handleModalAction({ currentTarget: action('release-prompt:') });
    await flush();
    eq(posts().length, 1, 'produce RELEASE posts at once');
    ctx.closeModal();
    ctx.openModal(2);
    await release();
    await pending;
    eq([modal.classList.contains('active'), ctx.getSelectedNodeID()], [true, 2],
        'the release answered after another node\'s modal opened: that modal stays');

    // The same through the prompt's submit.
    resetDOM();
    setView([pressTile(1, 'consume', { orders: [staged(603, 'PLN_1')] }),
        pressTile(2, 'produce', { orders: [staged(604, 'PLN_2')] })]);
    ctx.openModal(1);
    await tapModal('release-prompt:');
    held = true;
    const submit = REL.handleReleasePromptAction({ currentTarget: action('release-submit-parts') });
    await flush();
    await modal.click(modal);
    ctx.openModal(2);
    await release();
    await submit;
    eq([modal.classList.contains('active'), ctx.getSelectedNodeID()], [true, 2],
        'the prompt\'s release answered after another modal opened: that modal stays');
}

// ── One request per tap ────────────────────────────────────────────────────
{
    // A node modal button stays disabled across a repaint while its POST is in
    // flight, and a second tap sends nothing (a bug fixed: a changed view
    // rebuilt the modal with the button live, and a second tap posted again).
    resetDOM();
    const delivered = { id: 701, uuid: 'u-701', order_type: 'retrieve', status: 'delivered', payload_code: 'PART-A',
        source_node: '', delivery_node: 'SMN_D1', created_at: new Date().toISOString() };
    setView([loaderTile(1, 'SMN_D1', { bin: { occupied: false }, orders: [delivered] }),
        pressTile(2, 'consume')]);
    ctx.openModal(1);
    held = true;
    const first = ctx.handleModalAction({ currentTarget: action('/api/confirm-delivery/701') });
    await flush();
    ctx.renderModal(ctx.findNodeByID(1));
    eq(action('/api/confirm-delivery/701').disabled, true, 'CONFIRM DELIVERY stays disabled across a repaint while it posts');
    const second = ctx.handleModalAction({ currentTarget: action('/api/confirm-delivery/701') });
    await release();
    await Promise.all([first, second]);
    eq(posts().length, 1, 'CONFIRM DELIVERY: two taps, one request');

    // The modal's request card (a tap target that cannot be disabled).
    resetDOM();
    setView([loaderTile(1, 'SMN_D1', { bin: { occupied: false } })]);
    ctx.openModal(1);
    held = true;
    const card = action('/api/process-nodes/1/request-empty|PART-A');
    const one = ctx.handleModalAction({ currentTarget: card });
    await flush();
    const again = ctx.handleModalAction({ currentTarget: card });
    await release();
    await Promise.all([one, again]);
    eq(posts().length, 1, 'the modal\'s request card: two taps, one request');
}
{
    // RELEASE on a produce node posts at once: two taps, one release.
    resetDOM();
    setView([pressTile(1, 'produce', { orders: [staged(801, 'PLN_1')] })]);
    ctx.openModal(1);
    held = true;
    const rel = action('release-prompt:');
    const one = ctx.handleModalAction({ currentTarget: rel });
    await flush();
    ctx.renderModal(ctx.findNodeByID(1));
    eq(action('release-prompt:').disabled, true, 'RELEASE stays disabled across a repaint while it posts');
    const again = ctx.handleModalAction({ currentTarget: rel });
    await release();
    await Promise.all([one, again]);
    eq(posts().length, 1, 'RELEASE (produce): two taps, one request');

    // Verify Good on a containment position.
    resetDOM();
    setView([{ node: { id: 3, process_id: 1, core_node_name: 'QH_1', name: 'QH_1' }, runtime: {}, orders: [],
        containment_release_target: 'FG-DROP', swap_ready: false, releases_as_pair: false,
        bin_state: { occupied: true, bin_id: 77, payload_code: 'PART-A', stocked: true } }]);
    ctx.openModal(3);
    held = true;
    const vg = action('release-containment:');
    const two = ctx.handleModalAction({ currentTarget: vg });
    await flush();
    const vgAgain = ctx.handleModalAction({ currentTarget: vg });
    await release();
    await Promise.all([two, vgAgain]);
    eq(posts().length, 1, 'Verify Good: two taps, one request');
}
{
    // The board bar's Request empty: disabled while it posts, one request.
    resetDOM();
    setView([loaderTile(1, 'SMN_B1', { bin: { occupied: false } }), loaderTile(2, 'SMN_B2', { bin: { occupied: false } })]);
    ctx.renderHeader();
    ctx.renderGrid();
    const grid = document.getElementById('os-grid');
    const bar = () => grid.descendants().find(n => n.classList.contains('os-pc-bar')).children.filter(n => n.tagName === 'BUTTON');
    held = true;
    const btn = bar()[0];
    eq(btn.textContent, 'Request empty', 'the board bar offers Request empty');
    const one = btn.click();
    await flush();
    eq(bar()[0].disabled, true, 'Request empty is disabled while it posts');
    const again = btn.click();
    await release();
    await Promise.all([one, again]);
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/request-empty', body: {} }], 'Request empty: two taps, one request');
    eq(bar()[0].disabled, false, 'Request empty is live again once it is answered');

    // Request full, on a board whose first window is an unloader's.
    resetDOM();
    setView([loaderTile(1, 'ULN_M1', { role: 'consume', bin: { occupied: false } }), loaderTile(2, 'SMN_M2', { bin: { occupied: false } })]);
    ctx.renderGrid();
    held = true;
    const full = bar()[0];
    eq(full.textContent, 'Request full', 'the board bar offers Request full');
    const two = full.click();
    await flush();
    const twice = full.click();
    await release();
    await Promise.all([two, twice]);
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/request-full', body: { payload_code: 'PART-A' } }],
        'Request full: two taps, one request');
}
{
    // The supply refusal's question: WAIT and CHANGE OVER answer once.
    resetDOM();
    const asked = pressTile(1, 'consume');
    asked.supply_refused_for_me = { loader_node: 'SMN_L1', payload_code: 'PART-A', refused_by: 'Loader', answered: false };
    setView([asked]);
    ctx.renderGrid();
    held = true;
    const wait = overlayButton('WAIT');
    const one = wait.click();
    await flush();
    eq([overlayButton('WAIT').disabled, overlayButton('CHANGE OVER').disabled], [true, true],
        'WAIT tapped: both answers are disabled while it posts');
    const again = [wait.click(), overlayButton('CHANGE OVER').click()];
    await release();
    await Promise.all([one].concat(again));
    eq(posts().length, 1, 'the refusal\'s answer: three taps, one request');
}
{
    // A confirm overlay does not stack: a card tapped twice opens one CLEAR
    // panel (the overlay covers the board, so the second tap is the focused
    // card's key; the test taps it twice).
    resetDOM();
    setView([loaderTile(1, 'ULN_A1', { role: 'consume', bin: { occupied: true, payload_code: 'PART-A', stocked: true, bin_type_code: 'TOTE-1' }, uop: 7 }),
        loaderTile(2, 'ULN_A2', { role: 'consume', bin: { occupied: false } })]);
    ctx.renderGrid();
    const grid = document.getElementById('os-grid');
    const card = grid.descendants().find(n => n.classList.contains('os-pc-card') && !n.classList.contains('os-pc-more'));
    await tap(card);
    await tap(card);
    eq(overlays().length, 1, 'a card tapped twice opens one confirm');
}

// ── The supply refusal's question ──────────────────────────────────────────
{
    // A failed answer leaves the question up, its buttons live (a bug fixed:
    // the overlay was removed whatever the answer, and came back only on the
    // next changed view).
    resetDOM();
    const asked = pressTile(1, 'consume');
    asked.supply_refused_for_me = { loader_node: 'SMN_L1', payload_code: 'PART-A', refused_by: 'Loader', answered: false };
    setView([asked]);
    ctx.renderGrid();
    failNext = 1;
    await tap(overlayButton('WAIT'));
    const q = body.children.filter(n => !n.removed && n.classList.contains('os-refusal-overlay'));
    eq([posts().length, q.length, q.length && overlayButton('WAIT').disabled], [1, 1, false],
        'a refused answer: the question stays, WAIT live again');
    await tap(overlayButton('WAIT'));
    eq([posts().length, body.children.filter(n => !n.removed && n.classList.contains('os-refusal-overlay')).length], [2, 0],
        'answered: the question goes');
}

{
    // CHANGE OVER on the question opens what the header's CHANGEOVER opens,
    // the composer's picker (a bug fixed: it opened the old flat style list,
    // which starts a changeover with no set-up card).
    resetDOM();
    composerOpens = 0;
    const asked = pressTile(1, 'consume');
    asked.supply_refused_for_me = { loader_node: 'SMN_L1', payload_code: 'PART-A', refused_by: 'Loader', answered: false };
    setView([asked]);
    ctx.renderGrid();
    await tap(overlayButton('CHANGE OVER'));
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/supply-refusal/ack',
        body: { loader_node: 'SMN_L1', payload_code: 'PART-A', choice: 'changeover' } }], 'CHANGE OVER posts the ack');
    eq([composerOpens, overlays().length], [1, 0], 'then opens the composer picker, not the flat list');
}

// ── The queue badge ────────────────────────────────────────────────────────
{
    // The node modal's badge on a part is its place in the queue by age: the
    // oldest live order first (a bug fixed: it counted the cards in the order
    // the loader lists its parts).
    resetDOM();
    const at = mins => new Date(Date.now() - mins * 60000).toISOString();
    const queued = (id, part, mins) => ({ id: id, uuid: 'u-' + id, order_type: 'retrieve', status: 'queued',
        payload_code: part, source_node: '', delivery_node: 'SMN_Q1', created_at: at(mins) });
    setView([loaderTile(1, 'SMN_Q1', { parts: ['PART-A', 'PART-B', 'PART-C'], bin: { occupied: false },
        orders: [queued(901, 'PART-A', 2), queued(902, 'PART-C', 20), queued(903, 'PART-B', 9)] })]);
    ctx.openModal(1);
    const badges = [];
    content.innerHTML.replace(/border-radius:50%[^>]*>(\d+)<\/span><span[^>]*>([^<]*)<\/span>/g, function (_, n, code) {
        badges.push(code + ' ' + n);
    });
    eq(badges, ['PART-A 3', 'PART-B 2', 'PART-C 1'], 'the badge is the place by age');
}

// ── Names inside an attribute ──────────────────────────────────────────────
{
    // A name with a quote or an ampersand goes into a data-action attribute
    // whole and comes back out as itself (a bug fixed: the text-only escape
    // left the quote, which closed the attribute, and Verify Good escaped the
    // node's name twice).
    resetDOM();
    setView([{ node: { id: 3, process_id: 1, core_node_name: 'QH"1&2', name: 'QH"1&2' }, runtime: {}, orders: [],
        containment_release_target: 'FG-DROP', swap_ready: false, releases_as_pair: false,
        bin_state: { occupied: true, bin_id: 77, payload_code: 'PART-A', stocked: true } }]);
    ctx.openModal(3);
    await tapModal('VERIFY GOOD — RELEASE TO FG');
    eq(posts().map(p => p.body.node_name), ['QH"1&2'], 'Verify Good posts the node name it holds');

    resetDOM();
    const quoted = pressTile(1, 'consume', { orders: [staged(951, 'PLN_1')] });
    quoted.active_claim.allowed_payload_codes = ['PART"A&B'];
    quoted.release_offers['951'] = offerOf('consume', ['PART"A&B']);
    setView([quoted]);
    ctx.openModal(1);
    await tapModal('release-prompt:');
    await tapPrompt('release-pick:');
    eq(action('release-qty-ok:').dataset.action, 'release-qty-ok:PART"A&B', 'the release prompt carries the part whole');
}

// ── A request with no answer ───────────────────────────────────────────────
{
    // postAction gives up on a request with no answer, as the view fetch does
    // (a bug fixed: a hung POST left the Load Bin modal with its submit and
    // cancel disabled for good).
    resetDOM();
    held = true;
    fastTimers = true;
    const outcome = await Promise.race([
        ctx.postAction('/api/process-nodes/1/load-bin', {}, loadView),
        new Promise(r => setTimeout(() => r('still waiting'), 500)),
    ]);
    fastTimers = false;
    eq(outcome, false, 'a POST with no answer gives up: false');
    eq(toastsUp().map(toastWords), ['No answer — check the board before trying again'],
        'and says so');
    waiting = [];
}

// ── A tap whose ask is still out ─────────────────────────────────────────────
{
    // Core had not answered within the tap's wait: the station says it was
    // sent, not that it failed, and holds that action on that node until Core
    // can no longer act on it; another action is not held.
    resetDOM();
    pendingNext = 1;
    const before = posts().length;
    eq(await ctx.postAction('/api/process-nodes/1/record-count', { actual_uop: 3 }, loadView), true, 'a pending answer: true');
    eq(await ctx.postAction('/api/process-nodes/1/record-count', { actual_uop: 3 }, loadView), false, 'the same action again: held');
    eq(posts().length - before, 1, 'the held tap sent nothing');
    eq(toastsUp().map(toastWords), ['sent — waiting for Core', 'sent — waiting for Core'], 'both say it was sent');
    eq(await ctx.postAction('/api/process-nodes/2/record-count', { actual_uop: 3 }, loadView), true, 'another node is not held');
}

// ── A refusal with a way out: the exit toast ─────────────────────────────────
{
    // A refusal with an exit (writeErrorWithExit) shows its words, the exit's
    // button and a ×, and stays until one is tapped: the button, disabled once
    // tapped, sends the exit and the toast goes when it and the re-sent request
    // are answered (a refused exit re-sends nothing, says why); the × sends
    // nothing. press() fires no click on a disabled button, as a browser does.
    const up = () => toastsUp();
    const words = (t) => (t.children.length ? t.children[0].textContent : t.textContent);
    const sticky = (t) => t.classList.contains('is-sticky');
    const buttonOf = (t) => t.querySelector('.notice-action');
    const closeOf = (t) => t.querySelector('.notice-dismiss');
    const press = (b) => { if (b && !b.disabled) b.click(); return flush(); };
    const REQ = '/api/process-nodes/1/request';
    const EXIT = '/api/processes/1/changeover/cancel';
    const refusedWithExit = () => ({ error: 'A changeover to STYLE-2 is armed on this process',
        exit: { kind: 'cancel_changeover', url: EXIT, label: 'Cancel changeover to STYLE-2' } });
    const sentSince = (n) => posts().slice(n).map(p => p.url + ' ' + JSON.stringify(p.body));
    const onlyUp = (t) => up().length === 1 && up()[0] === t;

    // The exit taken: disable, await the exit and the re-sent request, drop.
    resetDOM();
    failNext = 1;
    refusals = [refusedWithExit()];
    eq(await ctx.postAction(REQ, { quantity: 1 }, loadView), false, 'a refusal with an exit: false');
    eq(up().map(t => [words(t), sticky(t), buttonOf(t) && buttonOf(t).textContent, !!closeOf(t)]),
        [['A changeover to STYLE-2 is armed on this process', true, 'Cancel changeover to STYLE-2', true]],
        'one toast: the refusal\'s words, sticky, with the exit\'s button and a ×');
    const exitToast = up()[0];
    const exitButton = buttonOf(exitToast);
    let n = posts().length;
    held = true;
    await press(exitButton);
    eq([exitButton.disabled, sentSince(n)], [true, [EXIT + ' {}']],
        'one tap: the button disables and the exit is sent, once');
    eq(onlyUp(exitToast), true, 'while the exit is out the toast stays up');
    await press(exitButton);
    eq(sentSince(n), [EXIT + ' {}'], 'a second tap on the dead button sends nothing');
    await answerHeld();
    eq(sentSince(n), [EXIT + ' {}', REQ + ' {"quantity":1}'], 'the exit answered: the request is re-sent as it was');
    eq([onlyUp(exitToast), exitButton.disabled], [true, true], 'while the re-sent request is out the toast stays up, its button dead');
    await release();
    eq(up().length, 0, 'both answered: the toast goes');

    // The exit refused: nothing re-sent, the toast goes, the refusal is said.
    resetDOM();
    failNext = 1;
    refusals = [refusedWithExit()];
    await ctx.postAction(REQ, { quantity: 1 }, loadView);
    n = posts().length;
    failNext = 1;
    refusals = [{ error: 'The changeover could not be cancelled' }];
    await press(buttonOf(up()[0]));
    eq(sentSince(n), [EXIT + ' {}'], 'the exit refused: the request is not re-sent');
    eq(up().map(t => [words(t), sticky(t)]), [['The changeover could not be cancelled', false]],
        'the exit toast goes and the exit\'s refusal is said');

    // The ×: the toast goes and nothing is sent. Sticky, so later refusals do
    // not push it out first.
    resetDOM();
    failNext = 4;
    refusals = [refusedWithExit(), { error: 'refused one' }, { error: 'refused two' }, { error: 'refused three' }];
    await ctx.postAction(REQ, { quantity: 1 }, loadView);
    for (let i = 0; i < 3; i++) await ctx.postAction('/api/process-nodes/2/request', { quantity: 1 }, loadView);
    eq(up().map(words), ['A changeover to STYLE-2 is armed on this process', 'refused two', 'refused three'],
        'the exit toast is sticky: three later refusals evict a plain one, not it');
    n = posts().length;
    await press(closeOf(up()[0]));
    eq([up().map(words), sentSince(n)], [['refused two', 'refused three'], []], 'its × takes it down and sends nothing');

    // An exit whose kind the boot gave a taker (takeExitAs: the station's
    // CANCEL, which may ask Core's confirm) goes to it in place of the plain
    // post; the request is re-sent only once the taker says it is done.
    const took = [];
    let done = false;
    ctx.takeExitAs('cancel_changeover', async (url) => { took.push(url); return done; });
    for (const [answer, resent] of [[false, []], [true, [REQ + ' {"quantity":1}']]]) {
        resetDOM();
        done = answer;
        failNext = 1;
        refusals = [refusedWithExit()];
        await ctx.postAction(REQ, { quantity: 1 }, loadView);
        n = posts().length;
        await press(buttonOf(up()[0]));
        eq([took.pop(), sentSince(n)], [EXIT, resent], 'the exit through its taker, done ' + answer + ': nothing posted ' +
            'for the exit itself, the request re-sent only when done');
    }
    ctx.takeExitAs('cancel_changeover', undefined);
}

if (failed) { console.error(passed + ' passed, ' + failed + ' FAILED'); process.exit(1); }
console.log('operator safe taps: ' + passed + ' passed');
finished = true;
process.exit(0);
})().catch(function (err) { console.error(err && err.stack || err); process.exit(1); });
