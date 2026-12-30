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

// census: every request that sends leaves from a button marked for it.
const census = require('./sends-census.js')();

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
        if (evt.target === this) census.tapped(this);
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
        if (/\bdata-sends="1"/.test(m[2] + m[4])) n.dataset.sends = '1';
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
// lostNext: the next answers never come (the fetch rejects).
let lostNext = 0;
// pendingNext: the next answers are 202 pending (an ask Core has not answered
// within the tap's wait).
let pendingNext = 0;
// keptNext: the next answers are 202 pending for a press the Edge keeps until
// Core answers.
let keptNext = 0;
// refusals: the bodies the next refused answers carry, in order (else
// {"error":"refused"}).
let refusals = [];
// done: the bodies the next answers that are not refused carry, in order (else
// {}).
let done = [];
let waiting = [];
function pendingAnswer(kept) {
    const body = kept ? { status: 'pending', pending: true, kept: true, notice: 'COUNT sent, waiting for Core since 10:42' }
        : { status: 'pending', pending: true, notice: 'Request sent' };
    const res = { ok: true, status: 202, json: async () => body, text: async () => JSON.stringify(body), clone() { return res; } };
    return res;
}
function answer(ok, said) {
    const no = said || { error: 'refused' };
    const res = {
        ok: ok, status: ok ? 200 : 409,
        json: async () => (ok ? said || {} : no),
        text: async () => JSON.stringify(ok ? said || {} : no),
        clone() { return res; },
    };
    return res;
}
function fetchStub(url, opts) {
    opts = opts || {};
    const method = opts.method || 'GET';
    requests.push({ method: method, url: url, body: opts.body === undefined ? undefined : JSON.parse(opts.body) });
    census.sent(method, url);
    if (method === 'GET') return Promise.resolve(answer(true));
    if (lostNext > 0) { lostNext--; return Promise.reject(new TypeError('Failed to fetch')); }
    if (pendingNext > 0) { pendingNext--; return Promise.resolve(pendingAnswer()); }
    if (keptNext > 0) { keptNext--; return Promise.resolve(pendingAnswer(true)); }
    const ok = failNext > 0 ? (failNext--, false) : true;
    const said = ok ? done.shift() : refusals.shift();
    if (!held) return Promise.resolve(answer(ok, said));
    return new Promise(function (resolve, reject) {
        waiting.push(function () { resolve(answer(ok, said)); });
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

// The keypad's module wires its key grid as it loads.
const keys = new FakeEl('div');
keys.className = 'os-keypad-grid';
body.appendChild(keys);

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
    'operator-board-model.js', 'operator-board.js', 'operator-supply-refusal.js', 'operator-keypad.js', 'operator-load-bin.js',
    'operator-release.js', 'operator-tile.js', 'operator-modal.js', 'operator-render.js',
].forEach(loadModule);
ctx.openInstructions = function () {};
ctx.wireInstructions = function () {};

// Wired as operator.js wires them.
let viewLoads = 0;
const loadView = async () => { viewLoads++; };
ctx.setRenderRefs({ openModal: ctx.openModal, openLoadBin: ctx.openLoadBin, loadView: loadView, cardAction: ctx.cellCardAction });
ctx.setModalLoadView(loadView);
ctx.setLoadView(loadView);
ctx.setReleaseRefs({ renderModal: ctx.renderModal, modalOpening: ctx.modalOpening, closeModalFrom: ctx.closeModalFrom,
    loadView: loadView });

const REL = mods['operator-release.js'];
// A modal's handler called as its listener would be is a tap too.
for (const [on, name] of [[ctx, 'handleModalAction'], [REL, 'handleReleasePromptAction']]) {
    const real = on[name];
    on[name] = (evt) => { census.tapped(evt.currentTarget); return real(evt); };
}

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
    census.fresh();
    viewLoads = 0;
    held = false;
    failNext = 0;
    lostNext = 0;
    refusals = [];
    done = [];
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

// ── PULL PARTS asks first where the offer says so ────────────────────────────
{
    const SUBMIT = 'release-submit-parts', YES = 'release-parts-confirmed';
    const says = (html, words) => html.replace(/<[^>]*>/g, '').indexOf(words) >= 0;
    // open opens the prompt on a line whose bin counts 300, with the offer's
    // pull_asks as given and the tile's own facts over the plain tile's.
    const open = async (asks, over) => {
        resetDOM();
        const tile = Object.assign(pressTile(1, 'consume', { uop: 300, orders: [staged(501, 'PLN_1')] }), over || {});
        tile.release_offers['501'].pull_asks = asks;
        setView([tile]);
        ctx.openModal(1);
        await tapModal('release-prompt:');
    };
    // pullOf types the chip to n on the station's keypad.
    const pullOf = async (n) => {
        await tapPrompt('release-pick:PART-A');
        await tapPrompt('release-qty-edit:PART-A');
        for (const key of String(n)) await keys.click({ dataset: { key: key } });
        await tap(document.getElementById('keypad-ok'));
        await tapPrompt('release-back');
    };

    await open(false);
    await tapPrompt(SUBMIT);
    eq(posts().map(p => [p.body.disposition, p.body.qty_by_part]), [['capture_lineside', { 'PART-A': 300 }]],
        'an offer that does not ask: PULL PARTS posts at one tap');

    await open(true);
    eq(!!action(SUBMIT).dataset.sends, false, 'an offer that asks: PULL PARTS opens a screen, so the page does not grey it');
    await tapPrompt(SUBMIT);
    eq([posts().length, ctx.isReleasePromptOpen(), actions().map(a => a.textContent)], [0, true, ['BACK', 'PULL PARTS LINESIDE, RELEASE']],
        'an offer that asks: PULL PARTS sends nothing and shows BACK and its own words');
    eq(says(content.innerHTML, 'System shows 300 UoP remaining.'), true, 'with the count the station has of the bin');
    eq([says(content.innerHTML, 'This will record 300 units at lineside and the bin as empty.'), says(content.innerHTML, 'missing')],
        [true, false], 'the whole bin pulled: it says the bin is booked empty, and nothing of missing inventory');
    await tapPrompt('release-back');
    eq([posts().length, action('release-pick:PART-A').textContent], [0, 'PART-A (300)'], 'BACK returns to the parts and sends nothing');

    // Typed down, it asks all the same, and says what that does to the bin.
    await pullOf(20);
    await tapPrompt(SUBMIT);
    eq([posts().length, says(content.innerHTML, 'System shows 300 UoP remaining.'),
        says(content.innerHTML, 'This will record 20 units at lineside. The rest stays in the bin.')], [0, true, true],
        'the chip typed down on a full bin: it asks, on the station\'s count');
    failNext = 1;
    await tapPrompt(YES);
    eq([posts().length, action(YES).disabled], [1, false], 'refused: the same screen stays, live');
    await tapPrompt(YES);
    eq(posts().map(p => [p.body.qty_by_part, p.body.qty_by_part_suggested]).pop(), [{ 'PART-A': 20 }, { 'PART-A': 300 }],
        'the yes posts what the chips say');

    // Nothing left on the chips is RELEASE EMPTY's body: the bin is booked empty.
    await open(true);
    await pullOf(0);
    await tapPrompt(SUBMIT);
    eq(says(content.innerHTML, 'This will record nothing at lineside and the bin as empty.'), true, 'the chip typed to 0: it says so');

    // The bin's part is not the claim's: its count reads at its own ratio.
    const other = { bin_ratio: 2, active_claim: { payload_code: 'PART-B', pieces_per_cycle: 8, role: 'consume', swap_mode: 'single_robot' } };
    await open(true, other);
    eq(action('release-pick:PART-A').textContent, 'PART-A (150 UoP \u00b7 300 parts)', 'the chip of a bin of another part than the claim\'s');
    await tapPrompt(SUBMIT);
    eq([says(content.innerHTML, 'System shows 150 UoP (300 parts) remaining.'), says(content.innerHTML, 'This will record 300 parts at lineside')],
        [true, true], 'and its warning, in UoP and parts');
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
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/request-empty', body: { seen: [] } }], 'Request empty: two taps, one request');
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
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/request-full', body: { payload_code: 'PART-A', seen: [] } }],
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

// ── A request sent that Core has not taken ─────────────────────────────────
{
    const CANCEL = '/api/process-nodes/1/request/cancel';
    const MODES = ['sequential', 'single_robot', 'two_robot', 'two_robot_press_index'];
    const order = (id, status, o) => Object.assign({ id: id, order_type: 'complex', status: status, payload_code: 'PART-A',
        source_node: '', delivery_node: 'PLN_1', created_at: new Date().toISOString() },
        status === 'submitted' ? { awaits_core: true } : {}, o || {});
    // offered is the card's own buttons as [label, live], and the why under
    // the first when it carries one.
    const offered = function () {
        const why = /<div class="os-action-why">([^<]*)<\/div>/.exec(content.innerHTML);
        return actions().filter(a => a.dataset.action !== 'close').map(a => [a.textContent, !a.disabled])
            .concat(why ? [unescapeAttr(why[1])] : []);
    };
    const show = function (role, mode, orders, extra) {
        resetDOM();
        const t = pressTile(1, role, { orders: orders });
        t.active_claim.swap_mode = mode;
        t.releases_as_pair = mode === 'two_robot' || mode === 'two_robot_press_index';
        setView([Object.assign(t, extra || {})]);
        ctx.openModal(1);
        return offered();
    };
    const SENT = 'REQUEST SENT';
    const canCancel = { core_wait: { can_cancel: true } };
    for (const role of ['consume', 'produce']) {
        for (const mode of MODES) {
            const label = role + ' ' + mode + ': ';
            const pair = mode === 'two_robot' || mode === 'two_robot_press_index';
            const legs = pair ? [order(701, 'submitted', { sibling_order_id: 702 }), order(702, 'submitted', { sibling_order_id: 701 })]
                : [order(701, 'submitted')];
            eq(show(role, mode, legs, canCancel), [[SENT, false], ['CANCEL', true]],
                label + 'a swap Core has not taken says so, with CANCEL');
            eq(show(role, mode, [order(703, 'submitted', { order_type: 'retrieve' })], canCancel), [[SENT, false], ['CANCEL', true]],
                label + 'a plain delivery Core has not taken says so, with CANCEL');
            eq(show(role, mode, legs, { core_wait: { can_cancel: false, why: "It is the changeover's" } }),
                [[SENT, false], "It is the changeover's"], label + 'a changeover leg says so with no CANCEL, and why');
            if (!pair) continue;
            eq(show(role, mode, [Object.assign({}, legs[0], { status: 'queued', awaits_core: undefined }), legs[1]], canCancel),
                [[SENT, false], ['CANCEL', true]], label + 'a pair of which Core took one leg reads the same');
            eq(show(role, mode, [Object.assign({}, legs[0], { status: 'staged', awaits_core: undefined }), legs[1]],
                { core_wait: { can_cancel: false, why: 'A robot is already moving' } }),
            [[SENT, false], 'A robot is already moving'], label + 'one leg parked and the other not taken: no RELEASE, no CANCEL');
        }
    }
    // What the operator can do now goes first: a staged leg's RELEASE and a
    // delivered bin's CONFIRM stand over an order still to be taken.
    eq(show('consume', 'sequential', [staged(711, 'PLN_1'), order(712, 'submitted')], canCancel)[0], ['RELEASE', true],
        'a leg parked for its RELEASE keeps its button');
    eq(show('consume', 'sequential', [order(713, 'delivered'), order(714, 'submitted')], canCancel)[0], ['CONFIRM', true],
        'a delivered bin keeps its CONFIRM');
    // An order for another position (a keep-staged spot's refill or take-home)
    // holds no button of the line's, however long it takes.
    for (const status of ['queued', 'in_transit', 'delivered']) {
        eq(show('consume', 'two_robot', [order(715, status, { order_type: 'retrieve', delivery_node: 'SPOT', elsewhere: true })]),
            [['REQUEST MATERIAL', true]], 'a refill for the spot, ' + status + ': the line keeps its REQUEST');
    }
    // After CANCEL, a pair's taken leg stays until Core ends it.
    eq(show('consume', 'two_robot', [order(716, 'queued', { cancel_sent: true, sibling_order_id: 717 })]),
        [['CANCEL SENT', false]], 'the leg whose cancel is out says that');
    // The grid's tile says it too, once, and the panel does not say it again.
    show('consume', 'two_robot', [order(701, 'submitted', { sibling_order_id: 702 }), order(702, 'submitted', { sibling_order_id: 701 })], canCancel);
    eq([content.innerHTML.split('REQUEST SENT').length - 1, /class="modal-status"/.test(content.innerHTML)], [1, false],
        'the panel says it once, on the button (changed: again for each order above it)');
    ctx.renderGrid();
    eq(document.getElementById('os-grid').descendants().filter(n => n.classList.contains('os-node-say')).map(n => n.textContent),
        ['Request sent'], 'the tile says it once for the pair');

    // CANCEL posts once, and the card closes on its answer.
    held = true;
    const tapped = ctx.handleModalAction({ currentTarget: action(CANCEL) });
    await flush();
    await ctx.handleModalAction({ currentTarget: action(CANCEL) });
    eq(posts().map(p => p.url), [CANCEL], 'a double tap on CANCEL sends one cancel');
    await release();
    await tapped;
    eq(modal.classList.contains('active'), false, 'CANCEL answered: the card closes');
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
    eq(toastsUp().map(toastWords), ['That tap may not have gone through. Check the tile.'],
        'and says so');
    waiting = [];
}

// ── A tap the Edge never answered ──────────────────────────────────────────
{
    // Whatever button sent it: one request, one notice that stays, the screen
    // it was on live again, the board read again, and nothing sent twice.
    const LOST = 'That tap may not have gone through. Check the tile.';
    const lost = () => toastsUp().map(t => [toastWords(t), t.classList.contains('is-sticky')]);
    const refused = () => { const t = loaderTile(1, 'SMN_L1', { bin: { occupied: false } });
        t.supply_refusals = { 'PART-A': { refused_by: 'Loader' } }; return t; };
    const cases = [
        ['a REQUEST card', [loaderTile(1, 'SMN_L1', { bin: { occupied: false } })], () => tapModal('/api/process-nodes/1/request-empty')],
        ['a RELEASE prompt', [pressTile(1, 'consume', { orders: [staged(501, 'PLN_1')] })], async () => {
            await tapModal('release-prompt:'); lostNext = 1; await tapPrompt('release-submit-parts'); }],
        ['a refusal withdrawn', [refused()], async () => {
            await tapModal('supply-undo:PART-A'); await tap(overlayButton('YES — I CAN SUPPLY')); }],
    ];
    for (const [what, nodes, send] of cases) {
        resetDOM();
        setView(nodes);
        ctx.openModal(1);
        lostNext = 1;
        await send();
        lostNext = 0;
        eq([posts().length, lost(), modal.classList.contains('active'), actions().some(a => a.disabled)], [1, [[LOST, true]], true, false],
            what + ' not answered: sent once, one notice that stays, its screen live');
        await tap(toastsUp()[0].querySelector('.notice-dismiss'));
        eq([lost(), posts().length], [[], 1], what + ': the notice goes on its ×, and nothing is sent again');
    }
    resetDOM();
    lostNext = 1;
    eq([await ctx.postAnswer('/api/processes/1/changeover/cancel', {}), lost()],
        [{ ok: false, status: 0, said: true, body: {} }, [[LOST, true]]], 'postAnswer: no answer, already said');
    lostNext = 2;
    await ctx.postAction('/api/process-nodes/1/request', {}, loadView);
    await ctx.postAction('/api/process-nodes/2/request', {}, loadView);
    eq([lost(), viewLoads], [[[LOST, true]], 2], 'more of them are still one notice, and each reads the board again');
}

// ── While the Edge is away ─────────────────────────────────────────────────
{
    // Every button that sends is marked, so the page greys it (operator.css);
    // one that opens a panel, moves about or edits a number on this screen is
    // not. sends is the marked labels of a screen, opens the live rest.
    const split = (buttons) => {
        const at = (on) => buttons.filter(b => !b.disabled && !!b.dataset.sends === on).map(b => b.textContent);
        return { sends: at(true), opens: at(false) };
    };
    const css = fs.readFileSync(path.join(SRC_DIR, 'operator.css'), 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
    eq(/body\.os-edge-away \[data-sends\] \{[^}]*grayscale[^}]*pointer-events: none/.test(css), true, 'the page greys a marked button, and it takes no tap');
    const buttonsIn = (n) => n.descendants().filter(x => x.tagName === 'BUTTON');
    const panel = () => split(buttonsIn(overlays()[overlays().length - 1]));
    const modalOf = (nodes, id) => { resetDOM(); setView(nodes); ctx.openModal(id || 1); return split(actions().filter(a => a.tagName === 'BUTTON')); };
    const delivered = { id: 701, uuid: 'u-701', order_type: 'retrieve', status: 'delivered', payload_code: 'PART-A',
        source_node: '', delivery_node: 'PLN_1', created_at: new Date().toISOString() };
    const plain = pressTile(1, 'consume');
    eq(modalOf([plain]), { sends: ['REQUEST MATERIAL'], opens: ['CLOSE'] }, 'REQUEST');
    eq(modalOf([pressTile(1, 'consume', { orders: [delivered] })]), { sends: ['CONFIRM'], opens: ['CLOSE'] }, 'CONFIRM');
    eq(modalOf([pressTile(1, 'produce', { orders: [staged(2, 'PLN_1')] })]).sends, ['RELEASE'], 'a RELEASE that posts at the press');
    eq(modalOf([pressTile(1, 'consume', { orders: [staged(2, 'PLN_1')] })]), { sends: [], opens: ['RELEASE', 'CLOSE'] }, 'a RELEASE that asks');
    await tapModal('release-prompt:');
    eq(split(actions()), { sends: ['PULL PARTS LINESIDE, RELEASE', 'RELEASE PARTIAL'],
        opens: ['PART-A (5)', '5 UoP', 'BIN IS EMPTY — THE COUNT IS WRONG', 'CANCEL'] }, 'the release prompt');
    await tapPrompt('release-underpack-confirm');
    eq(split(actions()), { sends: ['DECLARE EMPTY'], opens: ['BACK'] }, 'its confirm');
    const short = pressTile(1, 'produce', { orders: [staged(3, 'PLN_1')] });
    short.release_offers['3'] = { header: 'short', pull: false, count: false, buttons: [], asks: true };
    eq(modalOf([short]).sends, [], 'RELEASE SHORT opens its screen');
    await tapModal('release-prompt:');
    eq(split(actions()), { sends: ['RELEASE PARTIAL', 'RELEASE FULL'], opens: ['CANCEL'] }, 'RELEASE SHORT\'s answers');
    const loader = loaderTile(1, 'SMN_L1', { bin: { occupied: false } });
    eq(modalOf([loader]), { sends: [], opens: ['CLOSE', 'NO PARTS AVAILABLE'] }, 'a loader\'s panel');
    eq(!!action('/api/process-nodes/1/request-empty').dataset.sends, true, 'its request card, which is not a button');
    await tapModal('supply-refuse:');
    eq(panel(), { sends: ['YES — TELL THEM'], opens: ['CANCEL'] }, 'the refusal\'s confirm');

    // The header opens; its confirms send.
    const headerTap = async (label) => {
        ctx.renderHeader();
        await tap(buttonsIn(document.getElementById('os-header-actions')).find(b => b.textContent === label));
    };
    resetDOM();
    setView([plain], { auto_reorder_switch: { on: true } });
    ctx.renderHeader();
    eq(split(buttonsIn(document.getElementById('os-header-actions'))),
        { sends: [], opens: ['CHANGEOVER', 'LINE AUTO-REORDER: ON', 'Instructions', 'REFRESH'] }, 'the header');
    await headerTap('LINE AUTO-REORDER: ON');
    eq(panel(), { sends: ['TURN OFF'], opens: ['CANCEL'] }, 'the auto-reorder confirm');
    setView([plain], { active_changeover: { id: 5, to_style_name: 'STYLE-2' } });
    await headerTap('CUTOVER');
    eq(panel(), { sends: ['CONFIRM CUTOVER'], opens: ['CANCEL'] }, 'CUTOVER\'s confirm');
    await headerTap('CANCEL');
    eq(panel(), { sends: ['CANCEL CHANGEOVER'], opens: ['KEEP CHANGEOVER'] }, 'CANCEL\'s confirm');

    // The board's bar, and the keypad: OK sends only where the number is the act.
    resetDOM();
    const bar = loaderTile(1, 'SMN_B1', { bin: { occupied: false } });
    setView([bar]);
    ctx.renderGrid();
    eq(split(document.getElementById('os-grid').descendants().find(n => n.classList.contains('os-pc-bar')).children),
        { sends: ['Request empty'], opens: [] }, 'the board\'s bar');
    const ok = document.getElementById('keypad-ok');
    resetDOM();
    mods['operator-render.js'].confirmUnloadHeld(1, { bin_id: 7, epoch: 3 }, 'PRESS', 4, false, 20, 'PART-A');
    eq(panel(), { sends: ['UNLOAD'], opens: ['COUNT', 'CANCEL'] }, 'a held partial\'s panel');
    await tap(overlayButton('COUNT'));
    eq(!!ok.dataset.sends, true, 'COUNT\'s keypad: OK sends');
    ctx.openLoadBin(1, ['PART-A'], { bin_id: 7, epoch: 3 });
    eq(!!document.getElementById('load-bin-submit').dataset.sends, true, 'the load form: CONFIRM LOAD sends');
    ctx.openKeypad(1, 5, { onOk() {} });
    eq(!!ok.dataset.sends, false, 'a count typed for a form or a prompt: OK stays live');
    mods['operator-load-bin.js'].closeLoadBin();

    // Greyed or not, nothing leaves the page: a tap that beat the grey says so.
    resetDOM();
    ctx.setEdgeAway(ctx.RESTARTING);
    eq(body.classList.contains('os-edge-away'), true, 'away: the page is marked');
    eq([await ctx.postAction('/api/process-nodes/1/request', {}, null), await ctx.postAnswer('/api/processes/1/changeover/cancel', {})],
        [false, { ok: false, status: 0, said: true, body: {} }], 'away: neither door answers yes');
    mods['operator-supply-refusal.js'].doUndo(1, 'PART-A', null);
    await flush();
    eq([posts(), toastsUp().map(toastWords)], [[], Array(3).fill('Station restarting, nothing was sent')], 'away: nothing sent, and it says so');
    ctx.setEdgeAway('');
    eq(body.classList.contains('os-edge-away'), false, 'back: the mark goes');
    eq([await ctx.postAction('/api/process-nodes/1/request', {}, null), posts().length], [true, 1], 'back: a tap is sent, the old ones are not');
}

// ── A tap whose ask is still out ─────────────────────────────────────────────
{
    // Core had not answered within the tap's wait: the station says it was
    // sent, not that it failed, and holds that action on that node until Core
    // can no longer act on it; another action is not held.
    resetDOM();
    pendingNext = 1;
    const before = posts().length;
    eq(await ctx.postAction('/api/process-nodes/1/record-count', { actual_uop: 3 }, loadView), 'pending', 'a pending answer: pending');
    eq(await ctx.postAction('/api/process-nodes/1/record-count', { actual_uop: 3 }, loadView), false, 'the same action again: held');
    eq(posts().length - before, 1, 'the held tap sent nothing');
    eq(toastsUp().map(toastWords), ['Request sent', 'Request sent'], 'both say it was sent');
    eq(await ctx.postAction('/api/process-nodes/2/record-count', { actual_uop: 3 }, loadView), true, 'another node is not held');

    // A press the Edge keeps until Core answers is not held by the page: the
    // Edge says whether the window takes the next one.
    resetDOM();
    keptNext = 1;
    const sent = posts().length;
    eq([await ctx.postAction('/api/process-nodes/3/record-count', { actual_uop: 3 }, loadView),
        await ctx.postAction('/api/process-nodes/3/record-count', { actual_uop: 4 }, loadView)], ['pending', true],
        'a kept press: pending, and the next press at the window goes to the Edge');
    eq(posts().length - sent, 2, 'both were sent');
    eq(toastsUp().map(toastWords), ['COUNT sent, waiting for Core since 10:42'], 'and the first said what it waits for');
}

// ── The homes' picker, with the bins not known ───────────────────────────────
{
    // The homes' picker reads the view's bins: not known, it does not say that
    // no home has a partial ready.
    const homes = async (bins) => {
        resetDOM();
        const home = loaderTile(4, 'HOME-1', { bin: { occupied: false } });
        home.loader.layout = 'dedicated_positions';
        setView([home, pressTile(5, 'produce')], { bins: bins });
        ctx.renderHeader();
        const btn = document.getElementById('os-header-actions').descendants().find(n => n.textContent === 'FULL BIN OFF HOME');
        await tap(btn);
        return overlays()[0].descendants().map(n => n.textContent).filter(t => /partial ready|not answered/.test(t) && !/Pick the home/.test(t)).pop();
    };
    eq([await homes({ known: true }), await homes({ known: false })],
        ['No home has a matching buffer partial ready right now.', 'Core has not answered, so what stands on the homes is not known.'],
        'the homes\' picker: none ready, or not known');
    overlays().forEach(n => n.remove());
}

// ── A panel door the Edge would refuse until Core answers ─────────────────────
{
    // While the bins are not known (view.bins) the Edge refuses SEND TO QUALITY
    // HOLD, VERIFY GOOD and SEND BACK (engine pressedRow, containedBin:
    // BinsNotCurrent), and the panel draws each disabled with "Core has not
    // answered" under it; its next draw once they are known lights it. While Core
    // only does not answer, each is pressable on the bin last seen: the order
    // names its load, and Core decides.
    const holding = (bin) => {
        const t = pressTile(1, 'produce');
        t.active_claim.containment_destination = 'QH_1';
        t.bin_state = { occupied: true, bin_id: bin || 76, epoch: 5, payload_code: 'PART-A', stocked: true };
        return t;
    };
    const sendsBack = (bin) => {
        const t = pressTile(2, 'consume');
        t.send_back = { state: 'enabled', outside: 'P7-OUT', bin: 'CART-12', outbound: 'UNLOAD-A', bin_id: bin || 78, epoch: 5 };
        return t;
    };
    const SB = '/api/process-nodes/2/send-back';
    const contained = (bin) => ({ node: { id: 3, process_id: 1, core_node_name: 'QH_1', name: 'QH_1' }, runtime: {}, orders: [],
        containment_release_target: 'FG-DROP', containment_hold_at: '2026-10-29T10:00:00.123456Z', swap_ready: false, releases_as_pair: false,
        bin_state: { occupied: true, bin_id: bin || 77, epoch: 5, payload_code: 'PART-A', stocked: true } });
    const door = (match) => {
        const a = action(match);
        return [a.textContent, a.disabled, content.innerHTML.indexOf('os-action-why">Core has not answered<') >= 0];
    };
    const QH = 'SEND TO QUALITY HOLD', VG = 'VERIFY GOOD — RELEASE TO FG';
    for (const [said, bins, waits] of [['bins not known', { known: false }, true], ['Core not answering', { known: true, waiting: true }, false]]) {
        const drawn = waits ? 'not pressable, "Core has not answered" under it' : 'pressable';
        resetDOM();
        setView([holding()], { bins: bins });
        ctx.openModal(1);
        eq(door(QH), [QH, waits, waits], 'quality hold, ' + said + ': ' + drawn);
        resetDOM();
        setView([contained()], { bins: bins });
        ctx.openModal(3);
        eq(door('release-containment:'), [VG, waits, waits], 'Verify Good, ' + said + ': ' + drawn);
        resetDOM();
        setView([sendsBack()], { bins: bins });
        ctx.openModal(2);
        eq(door(SB), ['SEND BACK', waits, waits], 'SEND BACK, ' + said + ': ' + drawn);
    }
    resetDOM();
    setView([sendsBack()], { bins: { known: true } });
    ctx.openModal(2);
    eq(door(SB), ['SEND BACK', false, false], 'SEND BACK, bins known: pressable');
    resetDOM();
    setView([holding()], { bins: { known: true } });
    ctx.openModal(1);
    eq(door(QH), [QH, false, false], 'quality hold, bins known: pressable');
    await tapModal(QH);
    resetDOM();
    setView([contained()], { bins: { known: false } });
    ctx.openModal(3);
    setView([contained()], { bins: { known: true } });
    ctx.renderModal(ctx.findNodeByID(3));
    eq(door('release-containment:'), [VG, false, false], 'Verify Good: the bins known and the panel\'s next draw lights it');
    // Each names the bin its panel drew, though another stands there by the tap.
    for (const [name, id, tile, press, url, body] of [
        ['quality hold', 1, holding, QH, '/api/process-nodes/1/quality-hold', { bin_id: 76, epoch: 5 }],
        ['Verify Good', 3, contained, 'release-containment:', '/api/containment/release',
            { bin_id: 77, epoch: 5, hold_at: '2026-10-29T10:00:00.123456Z', node_name: 'QH_1', actor: 'station-7' }],
        ['SEND BACK', 2, sendsBack, SB, SB, { bin_id: 78, epoch: 5 }],
    ]) {
        resetDOM();
        setView([tile()], { bins: { known: true } });
        ctx.openModal(id);
        setView([tile(200)], { bins: { known: true } });
        await tapModal(press);
        eq(posts(), [{ method: 'POST', url: url, body: body }], name + ': it names the bin its panel drew');
    }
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
    let stopped = false;
    ctx.takeExitAs('cancel_changeover', async (url) => { took.push(url); return stopped; });
    for (const [answer, resent] of [[false, []], [true, [REQ + ' {"quantity":1}']]]) {
        resetDOM();
        stopped = answer;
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

// ── A tap that stood, and what else the person needs to know (www writeTap) ──
{
    resetDOM();
    const CLEAR = '/api/process-nodes/1/clear-bin';
    const up = () => toastsUp().map(t => [toastWords(t), t.classList.contains('notice-toast--warning')]);
    done = [{ message: 'bin cleared, but nothing takes it away', warn: true }, { message: 'the line takes the bin straight off WIN-1' }, { status: 'ok' }];
    for (let i = 0; i < 3; i++) eq(await ctx.postAction(CLEAR, {}, loadView), true, 'the tap stood: true');
    eq(up(), [['bin cleared, but nothing takes it away', true], ['the line takes the bin straight off WIN-1', false]],
        'an answer\'s message is said, a warning as one; an answer with none says nothing');
}

eq(census.unmarked(), [], 'every button whose tap sent a request is marked data-sends');

if (failed) { console.error(passed + ' passed, ' + failed + ' FAILED'); process.exit(1); }
console.log('operator safe taps: ' + passed + ' passed');
finished = true;
process.exit(0);
})().catch(function (err) { console.error(err && err.stack || err); process.exit(1); });
