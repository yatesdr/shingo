// operator-loader-station.test.js, a case of TestJSUnits: the loader and
// unloader station's glass as it is, what the board draws for each layout,
// every act it offers a tile, the state that offers it, and what its tap
// posts (method, route and JSON body as postAction puts them on the wire).
// The acts are chosen in the board's model (boardModel) and opened by the
// render layer, the node modal and the load modal, not by cardModel, so the
// shipping modules load whole into one vm with a small fake DOM; the flow
// picture, the composer, the keypad, the release prompt and the clock
// helpers are stubbed. Tiles are built as BuildView ships them: a loader tile
// carries tile.loader and no claim, and the served cells ride view.serves.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', 'static', 'operator-station');

// The station's LOAD refusal (operator-load-bin.js submitLoadBin). Its count is
// 0 until one is typed, on PARTIAL ON and for a part with no standard pack, so
// it asks for the count; it is not the shared "CLEAR it" sentence, which is
// about a typed 0.
const STATION_LOAD_REFUSAL = 'Type the count first: a LOAD needs 1 or more';

let passed = 0, failed = 0;
// A tap whose promise never settles drains the event loop, and node exits 0
// with nothing said: that is a failure, not a pass.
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
    set innerHTML(v) { this._html = String(v); this._text = ''; this.children = []; }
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
    click() {
        const evt = { target: this, currentTarget: this, stopPropagation() {}, preventDefault() {} };
        census.tapped(this);
        return Promise.all((this.listeners.click || []).map(fn => fn.call(this, evt)));
    }
    descendants() {
        const out = [];
        (function walk(n) { n.children.forEach(c => { out.push(c); walk(c); }); })(this);
        return out;
    }
    querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
    querySelectorAll(sel) {
        // The node modal writes an HTML string and wires every [data-action] in
        // it; the fake reads them back out of the string.
        if (sel === '[data-action]' && this._html != null) return actionsInHTML(this._html);
        if (sel[0] === '.') return this.descendants().filter(n => n.classList.contains(sel.slice(1)));
        return [];
    }
}

// actionsInHTML returns one fake element per tag carrying data-action, with
// the action, whether it is disabled, and (for a button) its label.
function actionsInHTML(html) {
    const out = [];
    const re = /<(\w+)\b([^>]*)\bdata-action="([^"]*)"([^>]*)>/g;
    let m;
    while ((m = re.exec(html)) !== null) {
        const n = new FakeEl(m[1]);
        n.dataset.action = m[3].replace(/&amp;/g, '&');
        n.disabled = /\sdisabled\b/.test(m[2] + m[4]);
        if (/\bdata-sends="1"/.test(m[2] + m[4])) n.dataset.sends = '1';
        if (m[1] === 'button') {
            const end = html.indexOf('</button>', re.lastIndex);
            n._text = html.slice(re.lastIndex, end).replace(/&amp;/g, '&');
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

// ── the network: every request is captured, and answered ─────────────────────

let requests = [];
const manifests = {
    'PART-A': { uop_capacity: 24, items: [{ part_number: 'PN-A1', parts_per_cycle: 2, description: 'left' }] },
    'PART-K': { uop_capacity: 132, items: [{ part_number: 'PN-K1', parts_per_cycle: 1, description: 'right' }] },
};
// A payload here gets a 500 from the Edge's manifest read (its catalog copy
// could not be read).
const manifestBroken = new Set();
const CLEAR_DONE = 'Full recorded · two robots trade the empty and the partial';
// clearRefusal, set, is the error the next home clear is refused with.
let clearRefusal = null;
// scripted answers the next posts in order (section 19): {status, body} as a
// handler writes it, {status, raw} for a body that is not JSON (a panic's
// empty 500), or 'reject' for a fetch that rejects.
let scripted = [];
function fetchStub(url, opts) {
    opts = opts || {};
    const method = opts.method || 'GET';
    let answer = {};
    let status = 200;
    if (method === 'GET') {
        const mm = /^\/api\/payload\/([^/]+)\/manifest$/.exec(url);
        if (mm && manifestBroken.has(decodeURIComponent(mm[1]))) {
            status = 500;
            answer = { error: 'read catalog' };
        } else if (mm) {
            answer = manifests[decodeURIComponent(mm[1])] || { uop_capacity: 0, items: [] };
        }
    }
    requests.push({ method: method, url: url, body: opts.body === undefined ? undefined : JSON.parse(opts.body) });
    census.sent(method, url);
    // The home's clear, as handlers_operator_bins.go answers it: 200 and one
    // sentence (here the none arm's), or Core's fence refusal (409).
    if (method === 'POST' && /\/clear-loader-home$/.test(url)) {
        answer = clearRefusal ? { error: clearRefusal } : { status: 'ok', message: CLEAR_DONE };
        if (clearRefusal) status = 409;
        clearRefusal = null;
    }
    let raw;
    if (method !== 'GET' && scripted.length) {
        const s = scripted.shift();
        if (s === 'reject') return Promise.reject(new TypeError('Failed to fetch'));
        status = s.status; answer = s.body; raw = s.raw;
    }
    const res = {
        ok: status >= 200 && status < 300, status: status,
        json: async () => (raw !== undefined ? JSON.parse(raw) : answer),
        text: async () => (raw !== undefined ? raw : JSON.stringify(answer)),
        clone() { return res; },
    };
    return Promise.resolve(res);
}
// Posts only: the GETs a picker or the load modal makes to fill itself are
// not what a tap posts.
function posts() {
    return requests.filter(r => r.method !== 'GET').map(r => ({ method: r.method, url: r.url, body: r.body }));
}
function flush() { return new Promise(r => setImmediate(r)).then(() => new Promise(r => setImmediate(r))); }

// ── load the shipping modules ────────────────────────────────────────────────

const ctx = vm.createContext({
    console, JSON, Math, Date, Number, Array, Object, String, Promise, Error, RegExp, Map, Set,
    parseInt, isNaN, encodeURIComponent, decodeURIComponent, AbortController,
    setTimeout: (fn, ms) => { const t = setTimeout(fn, ms); if (t.unref) t.unref(); return t; },
    clearTimeout,
    document: document,
    window: { innerWidth: 1280, addEventListener() {} },
    fetch: fetchStub,
    // The shared clock helpers (/static/shared/clock.js).
    serverNow: () => Date.now(),
    formatClock: (iso) => String(iso),
    // Not the loader's: the flow picture, the composer, the keypad, the
    // release prompt.
    mountFlowPanel() {}, openFlowPanel() {}, syncFlowPanel() {},
    // The header's Instructions reader (operator-instructions.js): its act
    // is not what these pins read.
    openInstructions() {},
    ensureComposer: async () => null,
    openKeypad() {},
    openReleasePrompt() {}, closeReleasePrompt() {},
});
ctx.globalThis = ctx;

// The notice, real, in a scope of its own (lend-notice.js): the station's
// toasts are drawn by it, as on the kiosk. toastsUp is the toasts up, oldest
// first, and toastWords a toast's words, without its ×.
require('./lend-notice.js')(ctx);
function toastsUp() {
    const stack = document.querySelector('.notice-stack');
    return stack ? stack.children.filter(t => !t.removed) : [];
}
function toastWords(t) { return t.querySelector('.notice-text').textContent; }

// loadModule runs one ES module as a script: imports dropped (the names they
// bind are this vm's globals), exports published as globals, and every
// top-level function kept on mods[name] for the internal ones a test drives.
const mods = {};
function loadModule(name) {
    let src = fs.readFileSync(path.join(SRC_DIR, name), 'utf8');
    src = src.replace(/^import\s[\s\S]*?from\s+['"][^'"]+['"];?[ \t]*$/gm, '');
    // vm has no module loader: a module the station imports on first use is
    // one loaded here, its exports already this vm's globals, until a case
    // drops the file (startFileLost).
    src = src.replace(/\bimport\((['"])\/static\/js\/changeover-start\.js\1\)/g,
        "(globalThis.startFileLost ? Promise.reject(new TypeError('Failed to fetch dynamically imported module')) : Promise.resolve(globalThis))");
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
    'operator-board-model.js', 'operator-board.js', 'operator-supply-refusal.js', 'operator-load-bin.js', 'operator-tile.js', 'operator-modal.js',
    '../js/changeover-start.js', 'operator-render.js',
].forEach(loadModule);

const R = mods['operator-render.js'];
let viewLoads = 0;
ctx.setRenderRefs({ openModal: ctx.openModal, openLoadBin: ctx.openLoadBin, loadView: async () => { viewLoads++; }, cardAction: ctx.cellCardAction });
ctx.setModalLoadView(async () => { viewLoads++; });

// ── view builders ────────────────────────────────────────────────────────────

const catalog = [
    { payload_code: 'PART-A', bin_type_code: 'TOTE-1' },
    { payload_code: 'PART-B', bin_type_code: 'TOTE-2' },
];

// carriersFor is the server's carrier rule for an unloader tile (service
// carriersFor): the catalog's types for the parts, each once, in catalog order;
// every type when the parts match none.
function carriersFor(parts) {
    const pick = match => catalog.filter(match).map(e => e.bin_type_code)
        .filter((c, i, all) => all.indexOf(c) === i);
    const out = pick(e => parts.indexOf(e.payload_code) >= 0);
    return out.length ? out : pick(() => true);
}

// loaderTile builds one loader tile the way BuildView ships it: the loader as
// the board reads it (tile.loader) and no claim. Options: role, parts, operator
// (Core's replenishment `operator`), all_parts (the board setting, defaulted
// from operator as Core's backfill set it), dedicated
// (dedicated_positions), outbound, leaves_bare, pulled_directly, bin,
// uop, orders, buffer_partial, supply_refusals and buffer (tile.loader.buffer,
// which rides on a loader's first home only).
function loaderTile(id, core, o) {
    o = o || {};
    const role = o.role || 'produce';
    const parts = o.parts || ['PART-A'];
    const t = {
        node: { id: id, process_id: 1, core_node_name: core, name: core },
        runtime: { remaining_uop_cached: o.uop || 0 },
        loader: {
            role: role, layout: o.dedicated ? 'dedicated_positions' : 'shared_window',
            replenishment: o.operator ? 'operator' : 'threshold',
            outbound_dest: o.outbound === undefined ? 'FG-MARKET' : o.outbound,
            parts: parts.map(c => ({ code: c })),
            leaves_bare: !!o.leaves_bare, pulled_directly: !!o.pulled_directly,
            // The setting as Core's v157 backfilled it: an operator station
            // lists every part.
            board_shows_all_parts: o.all_parts === undefined ? !!o.operator : !!o.all_parts,
        },
        orders: o.orders || [],
        swap_ready: false,
        releases_as_pair: false,
    };
    if (role === 'consume') t.loader.carriers = carriersFor(parts);
    if (o.buffer) t.loader.buffer = o.buffer;
    if (o.bin !== undefined) t.bin_state = o.bin;
    ['buffer_partial', 'supply_refusals', 'press', 'request_press'].forEach(k => { if (o[k] !== undefined) t[k] = o[k]; });
    return t;
}

// row builds one served row (view.serves) of a running consume claim, as the
// served pass ships it.
function row(cell, part, have, o) {
    return Object.assign({ cell: cell, part: part, role: 'consume', have_uop: have,
        capacity_uop: 100, incoming: false, node: 'WLN_' + cell, process_id: 2, process_node_id: 2,
        reorder_uop: 0, waiting: false }, o || {});
}

function order(id, status, o) {
    o = o || {};
    return Object.assign({ id: id, uuid: 'u-' + id, order_type: 'retrieve', status: status, payload_code: '',
        source_node: '', delivery_node: '', created_at: new Date(Date.now() - 5 * 60000).toISOString() }, o);
}

const FULL = (part, uop) => ({ bin_id: 71, epoch: 3, occupied: true, payload_code: part, stocked: (uop == null ? 12 : uop) > 0, bin_label: 'BIN-' + part, bin_type_code: 'TOTE-1' });
const EMPTY = { bin_id: 88, epoch: 4, occupied: true, payload_code: '', stocked: false, bin_label: 'BIN-E', bin_type_code: 'TOTE-1' };
const NONE = { occupied: false };
// sawOf is a drawn bin as a press on it names it: which bin, and which load.
const sawOf = b => ({ bin_id: b.bin_id, epoch: b.epoch });
const SAW_FULL = sawOf(FULL('')), SAW_EMPTY = sawOf(EMPTY), SAW_NONE = { bin_id: 0, epoch: 0 };

function setView(nodes, extra) {
    const view = Object.assign({
        station: { id: 7, name: 'Loader station', health_status: 'online' },
        process: { id: 1, name: 'LDR', active_style_id: null, target_style_id: null },
        current_style: null,
        available_styles: [{ id: 11, name: 'STYLE-1' }, { id: 12, name: 'STYLE-2' }],
        nodes: nodes,
        payload_bin_types: catalog,
        // Each part's load template, as BuildView ships it for a loader board
        // (the same shape, and here the same values, as the manifest read).
        load_templates: manifests,
    }, extra || {});
    ctx.setView(view);
    return view;
}

// ── reading the board ────────────────────────────────────────────────────────

const grid = document.getElementById('os-grid');
const header = document.getElementById('os-header-actions');

function resetDOM() {
    body.children = [];
    requests = [];
    census.fresh();
    loadOpens = [];
    viewLoads = 0;
    ctx.closeModal();
    const modal = document.getElementById('node-modal-content');
    modal.innerHTML = '';
}
function render() { resetDOM(); ctx.renderHeader(); ctx.renderGrid(); }
function headerButtons() { return header.children.filter(n => n.tagName === 'BUTTON').map(b => b.textContent); }
function headerButton(label) {
    const b = header.children.find(n => n.tagName === 'BUTTON' && n.textContent === label);
    if (!b) throw new Error('no header button ' + label);
    return b;
}
function part(card, cls) {
    const n = card.descendants().find(k => k.classList.contains(cls));
    return n ? n.textContent : null;
}
function slotTiles() { return grid.children.filter(n => n.classList.contains('os-node-btn')); }
function slotTile(name) {
    return slotTiles().find(t => t.children.some(k => k.classList.contains('os-node-name') && k.textContent === name)) || null;
}
// What a tile of the node grid is filled as, and its statuses, an amber one starred.
function tileFill(name) { return (/os-node-btn--(\w+)/.exec(slotTile(name).className) || ['', ''])[1]; }
function tileSays(name) {
    return slotTile(name).descendants().filter(k => k.classList.contains('os-node-say'))
        .map(k => (k.classList.contains('os-node-say--warn') ? '*' : '') + k.textContent);
}
// The board (operator-board.js): its cards, its zones, its top line and bar.
function pcCards() { return grid.descendants().filter(n => n.classList.contains('os-pc-card') && !n.classList.contains('os-pc-more')); }
const LEAVES = ['os-pc-spot-name', 'os-pc-state-words', 'os-pc-spot-words', 'os-pc-spot-code', 'os-pc-headline', 'os-pc-also', 'os-pc-word',
    'os-pc-why', 'os-pc-instruction', 'os-pc-note'];
function cardText(card) {
    return card.descendants().filter(n => LEAVES.some(c => n.classList.contains(c))).map(n => n.textContent);
}
function pcCard(headline, spot) {
    return pcCards().find(c => part(c, 'os-pc-headline') === headline && (!spot || part(c, 'os-pc-spot-name') === spot)) || null;
}
// winCard is the card of the cart at a window, by its spot (windowCards: the
// headline is what is on the cart).
function winCard(spot) {
    return pcCards().find(c => c.classList.contains('os-pc-card--window') && part(c, 'os-pc-spot-name') === spot) || null;
}
function zoneEls() { return grid.descendants().filter(n => n.classList.contains('os-pc-zone')); }
function zoneTitles() { return zoneEls().map(z => part(z, 'os-pc-zone-title')); }
function zoneEl(title) { return zoneEls().find(z => part(z, 'os-pc-zone-title') === title) || null; }
function zoneButton(title, label) {
    const b = zoneEl(title).descendants().find(n => n.tagName === 'BUTTON' && n.textContent === label);
    if (!b) throw new Error('no ' + label + ' in ' + title);
    return b;
}
function topLine() {
    const top = grid.descendants().find(n => n.classList.contains('os-pc-top'));
    return top ? [part(top, 'os-pc-title'), part(top, 'os-pc-words'), part(top, 'os-pc-showall')] : [];
}
function showAllButton() { return grid.descendants().find(n => n.classList.contains('os-pc-showall')); }
function barButtons() {
    const bar = grid.descendants().find(n => n.classList.contains('os-pc-bar'));
    return bar ? bar.children.filter(n => n.tagName === 'BUTTON') : [];
}
// overlay is the newest sheet on the page. The notice's region (its toasts)
// is on the body too, and is not a sheet.
function overlay() {
    const live = body.children.filter(n => !n.removed && !n.classList.contains('notice-root'));
    return live[live.length - 1] || null;
}
function overlayButtons() {
    const o = overlay();
    return o ? o.descendants().filter(n => n.tagName === 'BUTTON').map(b => b.textContent) : [];
}
function overlayTexts() {
    const o = overlay();
    return o ? o.descendants().filter(n => n.tagName === 'DIV' && n._text).map(n => n._text) : [];
}
async function tapOverlay(label) {
    const o = overlay();
    const b = o && o.descendants().find(n => n.tagName === 'BUTTON' && n.textContent === label);
    if (!b) throw new Error('no overlay button ' + label + ' in ' + JSON.stringify(overlayButtons()));
    await b.click();
    await flush();
}
async function tap(node) { await node.click(); await flush(); }

// The node modal: its [data-action] controls, read back from its HTML.
function modalActions() {
    return document.getElementById('node-modal-content').querySelectorAll('[data-action]');
}
async function tapModal(match) {
    const a = modalActions().find(n => n.dataset.action === match || n.textContent === match);
    if (!a) throw new Error('no modal action ' + match + ' in ' + JSON.stringify(modalActions().map(n => n.dataset.action)));
    census.tapped(a);
    await ctx.handleModalAction({ currentTarget: a });
    await flush();
}
function modalButtons() { return modalActions().filter(n => n.tagName === 'BUTTON').map(n => n.textContent); }

// The load modal: CONFIRM LOAD is its submit button.
async function confirmLoad() {
    await flush();
    await document.getElementById('load-bin-submit').click();
    await flush();
}
let loadOpens = [];
const realOpenLoadBin = ctx.openLoadBin;
function spyLoadBin() {
    loadOpens = [];
    const spy = function (nodeID, codes, saw, opts) {
        const rec = { node: nodeID, codes: codes, saw: saw };
        if (opts) rec.opts = opts;
        loadOpens.push(rec);
        return realOpenLoadBin(nodeID, codes, saw, opts);
    };
    // The board reaches it through setRenderRefs, the node modal through its
    // import (a global here).
    ctx.openLoadBin = spy;
    ctx.setRenderRefs({ openModal: ctx.openModal, openLoadBin: spy, loadView: async () => { viewLoads++; }, cardAction: ctx.cellCardAction });
}
spyLoadBin();

// A LOAD posts the part, the count and the bin its tile drew, and no manifest;
// the Edge builds the bin's lines from its catalog copy (section 14).
const loadBody = saw => Object.assign({ payload_code: 'PART-A', uop_count: 24 }, saw);

// ═════════════════════════════════════════════════════════════════════════════
(async function main() {

// ── 1. A loader of one shared window (the old payload board) ───────────────
{
    // An empty delivered and nothing parked: the Load card, the board bar's
    // Request empty greyed because an order is live.
    setView([loaderTile(1, 'SMN_A1', {
        parts: ['PART-A', 'PART-B'], bin: NONE,
        orders: [order(101, 'delivered', { payload_code: 'PART-A', delivery_node: 'SMN_A1' })],
    })], { serves: [row('CELL-1', 'PART-A', 30)] });
    render();
    // Changed: the board draws its own top line; the station header carries
    // no REFRESH and no cell buttons (a forklift's screen; the loader's acts
    // are its cards and its bar).
    eq(headerButtons(), [], 'board: the header carries no buttons (it was REFRESH)');
    eq(topLine(), ['Loader station', '1 to load', 'Show all 1'], 'board: the top line, its counts and Show all');
    eq(barButtons().map(b => b.textContent), ['Request empty — bin already inbound'],
        'board bar: Request empty alone, greyed while an order is live (sentence case)');
    eq(barButtons()[0].disabled, true, 'board bar: the greyed Request empty is disabled');
    const c = pcCard('PART-A');
    eq(cardText(c), ['SMN_A1', ' · no bin', 'PART-A', '· CELL-1 has 15 UoP left (30 parts)'.slice(2)],
        'Load card: the spot, the part, the cell it serves');
    eq(pcCard('PART-B'), null, 'a part no running style uses on a threshold loader draws no card');
    await tap(c);
    eq(loadOpens, [{ node: 1, codes: ['PART-A'], saw: SAW_NONE }], 'LOAD: the card opens the load modal for that part, on a tile that drew no bin');
    await confirmLoad();
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/load-bin', body: loadBody(SAW_NONE) }],
        'LOAD: CONFIRM LOAD posts load-bin with the part and the UoP count (changed: no manifest)');
}
{
    // Nothing parked, nothing live: Request empty is offered and posts an empty body.
    setView([loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: NONE })], { serves: [row('CELL-1', 'PART-A', 30)] });
    render();
    const req = barButtons()[0];
    eq(req.textContent, 'Request empty', 'REQUEST EMPTY: offered with no bin and no live order');
    await tap(req);
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/request-empty', body: { seen: [] } }],
        'REQUEST EMPTY: posts request-empty with no payload code');

    // A bin parked: Request empty greyed for that reason.
    setView([loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: EMPTY })]);
    render();
    eq(barButtons()[0].textContent, 'Request empty — bin at node', 'REQUEST EMPTY: greyed with a bin parked');
}
{
    // An empty parked with no order: LOAD on every allowed part, one card for
    // the window listing them (changed: a card per part).
    setView([loaderTile(1, 'SMN_A1', { parts: ['PART-A', 'PART-B'], bin: EMPTY })]);
    render();
    const c = pcCard('PART-A');
    eq([pcCards().length, part(c, 'os-pc-also')], [1, 'Also PART-B'],
        'a shared window: one card listing the parts called for (changed: a card per part)');
    await tap(c);
    eq(loadOpens, [{ node: 1, codes: ['PART-A', 'PART-B'], saw: SAW_EMPTY }],
        'a shared window\'s card opens the load modal with the parts called for; the pick posts as before');
    // A window with nothing to do draws no card; Show all draws it, and its
    // tap opens the node modal.
    setView([loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: NONE, operator: true,
        orders: [order(102, 'in_transit', { payload_code: 'PART-A' })] })]);
    render();
    eq(pcCards().length, 0, 'a window with no act draws no card (changed: IN TRANSIT card)');
    await tap(showAllButton());
    eq(pcCards().length, 1, 'Show all: every tile drawn');
    await tap(pcCards()[0]);
    eq(document.getElementById('node-modal').classList.contains('active'), true,
        'Show all: a tile with no act opens the node modal');
    eq(posts(), [], 'opening the node modal posts nothing');
    await tap(showAllButton());
}

// ── 2. A loader of two shared windows ──────────────────────────────────────
{
    const two = [
        loaderTile(1, 'SMN_B1', { parts: ['PART-A'], bin: NONE, operator: true }),
        loaderTile(2, 'SMN_B2', { parts: ['PART-A'], bin: EMPTY, operator: true,
            orders: [order(201, 'delivered', { delivery_node: 'SMN_B2' })] }),
    ];
    const serves = { serves: [row('CELL-2', 'PART-A', 10)] };
    setView(two, serves);
    render();
    eq(headerButtons(), [], 'two windows: no header buttons');
    eq(pcCards().map(c => cardText(c).slice(0, 2)), [['SMN_B2', ' · holds an empty']],
        'two windows: the window with an act draws its card, naming the window and what stands there');
    await tap(pcCard('PART-A', 'SMN_B2'));
    eq(loadOpens, [{ node: 2, codes: ['PART-A'], saw: SAW_EMPTY }], 'two windows: the second window\'s LOAD opens its load modal');
    render();
    eq(barButtons()[0].textContent, 'Request empty', 'two windows: Request empty offered while a window of the loader is free');
    await tap(barButtons()[0]);
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/request-empty', body: { seen: [] } }],
        'two windows: REQUEST EMPTY posts for the first window (the server stages at a free one)');
    setView([loaderTile(1, 'SMN_B1', { parts: ['PART-A'], bin: EMPTY, operator: true }), two[1]], serves);
    render();
    eq(barButtons()[0].textContent, 'Request empty — bin at node', 'two windows: greyed only when no window is free');
    setView([loaderTile(1, 'SMN_B1', { parts: ['PART-A'], bin: NONE, operator: true,
        orders: [order(202, 'in_transit', { delivery_node: 'SMN_B1' })] }), two[1]], serves);
    render();
    eq(barButtons()[0].textContent, 'Request empty — bin already inbound', 'two windows: greyed with an empty on its way to the free one');

    // The first window asks for the board, so its tile holds the order Core sent
    // to the second. That order is the second's: it does not keep the first,
    // free, from being asked at, and it does keep the second.
    const theirs = status => ({ parts: ['PART-A'], operator: true, orders: [order(203, status, { delivery_node: 'SMN_B2' })] });
    setView([loaderTile(1, 'SMN_B1', Object.assign(theirs('delivered'), { bin: NONE })),
        loaderTile(2, 'SMN_B2', { parts: ['PART-A'], bin: EMPTY, operator: true })], serves);
    render();
    eq([barButtons()[0].textContent, barButtons()[0].disabled], ['Request empty', false],
        'two windows: offered at the free one while the bin it asked for stands at the other');
    resetDOM();
    ctx.openModal(1);
    eq(modalActions().map(a => a.dataset.action).filter(a => /request-empty|demand-card/.test(a)), ['/api/process-nodes/1/request-empty|PART-A'],
        'two windows: and the free one\'s panel offers it');
    setView([loaderTile(1, 'SMN_B1', Object.assign(theirs('in_transit'), { bin: EMPTY })),
        loaderTile(2, 'SMN_B2', { parts: ['PART-A'], bin: NONE, operator: true })], serves);
    render();
    eq(barButtons()[0].textContent, 'Request empty — bin already inbound', 'two windows: greyed with the bin the other asked for on its way');
}

// ── 3. Dedicated homes (produce) ───────────────────────────────────────────
{
    const buffer = [{ node: 'LDR.SMN_F1', state: 'partial' }, { node: 'LDR.SMN_F2', state: 'empty' }, { node: 'LDR.SMN_F3', state: 'open' }];
    const homes = [
        loaderTile(1, 'SMN_H1', { parts: ['PART-A'], bin: FULL('PART-A', 12), dedicated: true,
            operator: true, buffer: buffer, buffer_partial: { node: 'LDR.SMN_F1' } }),
        loaderTile(2, 'SMN_H2', { parts: ['PART-B'], bin: EMPTY, dedicated: true, operator: true }),
        loaderTile(3, 'SMN_H3', { parts: ['PART-A'], bin: FULL('PART-A', 5), dedicated: true, operator: true }),
    ];
    const homeServes = { serves: [row('CELL-H', 'PART-A', 12), row('CELL-H', 'PART-B', 4)] };
    setView(homes, homeServes);
    render();
    // Changed: the Clear partials cards replace PULL FULL FROM HOME.
    eq(headerButtons(), [], 'homes: no PULL FULL FROM HOME (the Clear partials cards replace it)');
    eq(pcCards().map(c => cardText(c)), [['SMN_H2', ' · holds an empty', ' TOTE-1', 'PART-B', 'CELL-H has 4 left']],
        'homes: the empty home\'s Load card; stocked homes are hidden');
    eq(zoneTitles(), ['Load', 'Bring partials home'], 'homes: the zones, Bring partials home folded at the bottom');
    eq(part(zoneEl('Bring partials home'), 'os-pc-strip-words'), '1 partial · 1 empty · 1 open',
        'Clear partials, a normal day: folded to its strip and words');
    await tap(zoneButton('Bring partials home', 'Show'));
    const h1 = pcCard('PART-A', 'SMN_H1');
    eq([cardText(h1), part(h1, 'os-pc-num')], [['SMN_H1', ' · full', 'PART-A', 'Take the full bin off · partial on SMN_F1 comes here'], '1'],
        'Clear partials opened by a tap: the numbered card, the home act, where the partial comes from');

    // The card's tap: the confirm, naming the home and the spot, then
    // clear-loader-home of the bin the card drew. The server's one sentence says what
    // brings the partial home (here the none arm), and the confirm closes as a
    // done act does: that sentence as the success toast, the view refreshed.
    //
    // Scar: at Springfield a home's clear confirmed with the bin still on the
    // cart, and 800 parts rode off recorded as an empty; the confirm says to take
    // the bin off first (operator-render.js confirmClearLoaderHome).
    const toasts = () => toastsUp().map(toastWords);
    await tap(h1);
    eq(overlayTexts()[0], 'Full bin off SMN_H1?', 'the clear\'s confirm names the home and the tote');
    eq(overlayTexts()[1], 'Take the full bin off the cart first. CONFIRM marks the cart empty: a robot takes it away and brings the partial from SMN_F1 here.',
        'the clear\'s confirm says the full is pulled first and Shingo brings the partial when it can');
    eq(overlayButtons(), ['BIN IS OFF · CONFIRM', 'CANCEL'], 'the clear\'s confirm offers BIN IS OFF · CONFIRM');
    let confirmBox = overlay();
    const loadsBefore = viewLoads;
    await tapOverlay('BIN IS OFF · CONFIRM');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/clear-loader-home', body: SAW_FULL }],
        'CLEAR: posts clear-loader-home for the card\'s home');
    eq([confirmBox.removed, toasts().slice(-1), viewLoads - loadsBefore], [true, [CLEAR_DONE], 1],
        'CLEAR recorded: the confirm closes, the board says the server\'s one sentence, the view refreshes');
    requests = [];

    // A refused clear (Core's one live clear per home, 409) keeps the confirm up
    // with the refusal in place of its buttons, one request per tap.
    clearRefusal = 'SMN_H1 is already being cleared';
    await tap(h1);
    await tapOverlay('BIN IS OFF · CONFIRM');
    eq(posts().length, 1, 'CLEAR refused: one request');
    eq([overlayButtons(), overlayTexts().slice(-1)], [[], ['SMN_H1 is already being cleared']],
        'CLEAR refused: the confirm stays and shows the refusal in place of its buttons');
    requests = [];
    overlay().remove();
    // Core is silent: the station keeps the press, and one more while it waits is
    // not taken. Either way the confirm closes on what the tile says.
    const WAITS = 'BRING PARTIAL HOME sent, waiting for Core since 10:42';
    for (const [name, answer] of [['kept', { status: 202, body: { status: 'pending', pending: true, kept: true, notice: WAITS } }],
        ['not taken', { status: 400, body: { error: WAITS, notice: true, kept: true } }]]) {
        await tap(h1);
        confirmBox = overlay();
        scripted.push(answer);
        await tapOverlay('BIN IS OFF · CONFIRM');
        eq([posts().length, confirmBox.removed, toasts().slice(-1)], [1, true, [WAITS]], 'CLEAR ' + name + ': the confirm closes on what it waits for');
        requests = [];
    }
    await tap(zoneButton('Bring partials home', 'Hide'));

    // LOAD from an empty home.
    render();
    await tap(pcCard('PART-B', 'SMN_H2'));
    eq(loadOpens, [{ node: 2, codes: ['PART-B'], saw: SAW_EMPTY }], 'homes: LOAD on an empty home opens the load modal for its part');

    // PULL FULL FROM HOME stays on a station that mixes a home with a press
    // (the node grid keeps its header), and ends in the same post.
    const pressTile = { node: { id: 9, process_id: 1, core_node_name: 'PLN_X1', name: 'PLN_X1' },
        runtime: { remaining_uop_cached: 10, active_bin_id: 1 }, orders: [],
        active_claim: { id: 4, core_node_name: 'PLN_X1', role: 'produce', swap_mode: 'single_robot', payload_code: 'PART-A', uop_capacity: 20 } };
    setView([pressTile].concat(homes), homeServes);
    render();
    eq(headerButtons(), ['FULL BIN OFF HOME', 'Instructions', 'REFRESH'], 'a home beside a press: the node grid keeps PULL FULL FROM HOME');
    await tap(headerButton('FULL BIN OFF HOME'));
    eq(overlayButtons(), ['SMN_H1PART-A', 'CANCEL'], 'PULL FULL FROM HOME: only the home with a buffer partial is listed');
    await tapOverlay('SMN_H1PART-A');
    eq(overlayTexts()[1], 'Take the full bin off the cart first. CONFIRM marks the cart empty.',
        'PULL FULL FROM HOME: the confirm names no spot');
    confirmBox = overlay();
    await tapOverlay('BIN IS OFF · CONFIRM');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/clear-loader-home', body: SAW_FULL }],
        'PULL FULL FROM HOME: posts clear-loader-home for the picked home');
    eq([confirmBox.removed, toasts().slice(-1)], [true, [CLEAR_DONE]],
        'PULL FULL FROM HOME recorded: the confirm closes on the same sentence');
}

// ── 4. A home while its clear is in flight (Order A on the home's orders) ──
{
    // A home emptied on Core (its payload blank) with a blank-payload move of
    // its carrier to the buffer spot in flight: what the clear once filed as
    // its Order A, and what the board still reads as a clear in flight.
    // isOwnEmptyOut counts only a CONSUME node's own move, so on a produce
    // home Order A is general (untagged) demand over an empty bin.
    const orderA = order(301, 'queued', { order_type: 'move', source_node: 'SMN_H1', delivery_node: 'SMN_F1' });
    const cleared = loaderTile(1, 'SMN_H1', { parts: ['PART-A'], bin: EMPTY, dedicated: true,
        operator: false, orders: [orderA], buffer: [{ node: 'SMN_F1', state: 'partial' }] });
    let m = ctx.cardModel(cleared, 'PART-A');
    eq([m.statusText, m.action, m.loadNow, m.detail], ['HELD', '', false, 'Held for an order — load after it leaves'],
        'clear in flight: cardModel offers no LOAD on the empty Order A holds (changed: LOAD, the agnostic-demand branch)');
    eq(ctx.isOwnEmptyOut(cleared, orderA), false, 'clear in flight: Order A is not the produce home\'s own empty-out');
    eq(m.queueCount, 0, 'clear in flight: no queue badge (Order A carries no part)');
    setView([cleared]);
    render();
    // Changed: a home whose own move is pending draws no Load card.
    eq(pcCards().length, 0, 'clear in flight: the home draws no Load card (changed: it drew LOAD)');
    eq([...zoneEl('Bring partials home').descendants().filter(n => n.classList.contains('os-pc-spot-box'))].map(n => n.className),
        ['os-pc-spot-box os-pc-spot-box--coming'], 'clear in flight: its spot is drawn as coming');
    // The node modal offers no TAP TO LOAD on the empty Order A holds (Core
    // refuses that LOAD); once Order A has delivered it gives the carrier up
    // and the load returns.
    resetDOM();
    ctx.openModal(1);
    eq(modalActions().map(a => a.dataset.action).filter(a => a.indexOf('demand-card') === 0), [],
        'clear in flight: the node modal offers no load on the held empty (changed: TAP TO LOAD)');
    setView([Object.assign({}, cleared, { orders: [Object.assign({}, orderA, { status: 'delivered' })] })]);
    resetDOM();
    ctx.openModal(1);
    eq(modalActions().map(a => a.dataset.action).filter(a => a.indexOf('demand-card') === 0), ['demand-card:PART-A'],
        'Order A delivered: the node modal offers the load again (TAP TO LOAD)');

    // With the clear's own rows as Core pushes them (its parent, home to home,
    // and the partial's move, spot to home) the home's card reads the job and
    // opens the node modal, not the load modal.
    const parent = order(300, 'reshuffling', { order_type: 'move', source_node: 'SMN_H1', delivery_node: 'SMN_H1', payload_code: 'PART-A' });
    const partialMove = order(302, 'queued', { order_type: 'move', source_node: 'SMN_F1', delivery_node: 'SMN_H1', payload_code: 'PART-A' });
    setView([Object.assign({}, cleared, { orders: [parent, partialMove, orderA] })]);
    resetDOM();
    render();
    eq(pcCards().map(cardText), [['SMN_H1', ' · holds an empty', ' TOTE-1', 'PART-A', 'Robot on its way for the empty · partial follows']],
        'clear running: the home card reads the job (changed: no card)');
    eq(topLine()[1].indexOf('0 to load') === 0, true, 'clear running: the job is not counted as a load');
    loadOpens.length = 0;
    await tap(pcCards()[0]);
    eq([loadOpens, document.getElementById('node-modal').classList.contains('active')], [[], true],
        'clear running: the card opens the node modal, never the load modal');
    eq(modalActions().map(a => a.dataset.action).filter(a => a.indexOf('demand-card') === 0), [],
        'clear running: the node modal offers no load');
    eq(posts(), [], 'clear running: opening the card posts nothing');

    m = ctx.cardModel(Object.assign({}, cleared, { orders: [Object.assign({}, orderA, { status: 'acknowledged' })] }), 'PART-A');
    eq([m.statusText, m.action], ['HELD', ''], 'clear in flight, Order A acknowledged: still held, no LOAD (changed: LOAD)');
    m = ctx.cardModel(Object.assign({}, cleared, { bin_state: FULL('PART-A', 12) }), 'PART-A');
    eq([m.statusText, m.action], ['NO DEMAND', ''], 'clear in flight, bin still labelled: NO DEMAND');
    m = ctx.cardModel(Object.assign({}, cleared, { bin_state: NONE,
        orders: [Object.assign({}, orderA, { status: 'in_transit' })] }), 'PART-A');
    eq([m.statusText, m.action], ['NO DEMAND', ''], 'clear in flight, carrier lifted: NO DEMAND');
}

// ── 5. A shared unloader (the old slot grid) ───────────────────────────────
{
    const slots = [
        // Its row carries Core's count (display_uop), which the card shows.
        loaderTile(1, 'ULN_A1', { role: 'consume', parts: ['PART-A', 'PART-B'], bin: Object.assign(FULL('PART-A', 7), { display_uop: 7 }),
            uop: 7, operator: true, outbound: 'EMPTY-SUPER' }),
        loaderTile(2, 'ULN_A2', { role: 'consume', parts: ['PART-A', 'PART-B'], bin: EMPTY, operator: true }),
        loaderTile(3, 'ULN_A3', { role: 'consume', parts: ['PART-A', 'PART-B'], bin: NONE, operator: true }),
    ];
    setView(slots);
    render();
    // Changed: a shared unloader is a board, one list of carts; its header
    // carries no CHANGEOVER.
    eq(slotTiles().length, 0, 'a shared unloader is a board, not the node grid (changed)');
    eq(headerButtons(), [], 'a shared unloader: no CHANGEOVER (changed: the header kept it)');
    eq(zoneTitles(), ['At the windows'], 'a shared unloader: one list');
    eq(pcCards().map(c => cardText(c)), [
        ['ULN_A1', 'ARRIVED', 'PART-A · 3 UoP (7 parts)', 'Send back TOTE-1'],
        ['ULN_A2', 'TOTE-1 · empty', 'Send it'],
    ], 'At the windows: one card a cart in three lines, the spot and its state, what is on the cart (a full: its part and ' +
        'the count of its row), the instruction; a station of two bin types says what to send back (changed 2026-11-10)');
    eq(winCard('ULN_A1').className, 'os-pc-card os-pc-card--window os-pc-card--green os-pc-card--flash', 'an arrived full: green, pulsing');
    eq(winCard('ULN_A1').descendants().some(n => n.classList.contains('os-pc-mark')), true, 'an arrived full carries its mark');

    // A full: the CLEAR panel. Two types for the window's parts: a picker.
    await tap(winCard('ULN_A1'));
    eq(overlayTexts()[0], 'Full pulled, empty filled?', 'cart full: the CLEAR panel');
    eq(overlayButtons(), ['TOTE-1', 'TOTE-2', 'CANCEL'], 'cart full: a type per part');
    // PART-A runs 2 a cycle here: the count reads its UoP, its parts in brackets.
    eq(overlayTexts().indexOf('This bin still counts 3 UoP (7 parts). Confirming writes it to zero.') >= 0, true, 'cart full: the discard count');
    await tapOverlay('TOTE-2');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/clear-bin', body: Object.assign({ bin_type_code: 'TOTE-2' }, SAW_FULL) }],
        'cart full: a type\'s tap posts clear-bin with it');

    // An empty: PUSH EMPTY and PUSH AS.
    render();
    await tap(winCard('ULN_A2'));
    eq(overlayButtons(), ['PUSH EMPTY', 'PUSH AS TOTE-1', 'PUSH AS TOTE-2', 'CANCEL'], 'cart empty: PUSH EMPTY and PUSH AS');
    await tapOverlay('PUSH EMPTY');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/2/push-bin', body: SAW_EMPTY }], 'PUSH EMPTY posts push-bin with the bin on the card');
    render();
    await tap(winCard('ULN_A2'));
    await tapOverlay('PUSH AS TOTE-1');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/2/clear-bin', body: Object.assign({ bin_type_code: 'TOTE-1' }, SAW_EMPTY) }],
        'PUSH AS posts clear-bin with the type');

    // No bin: no card; Show all draws it and opens the node modal (changed:
    // the slot's tap did nothing).
    render();
    eq(pcCard('PART-A', 'ULN_A3'), null, 'a window with no cart: no card');

    // One type for the parts: auto-filled, one button.
    setView([loaderTile(1, 'ULN_A1', { role: 'consume', parts: ['PART-A'], bin: FULL('PART-A', 0), operator: true })]);
    render();
    await tap(pcCards()[0]);
    eq(overlayButtons(), ['CONFIRM SWAP', 'CANCEL'], 'cart full, one type: CONFIRM SWAP');
    await tapOverlay('CONFIRM SWAP');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/clear-bin', body: Object.assign({ bin_type_code: 'TOTE-1' }, SAW_FULL) }],
        'CONFIRM SWAP posts the one type');

    // A press waiting on another bin type: the note says change, the panel
    // lights it, every button still there.
    setView(slots, { serves: [row('P1', 'PART-A', 40, { role: 'produce', carriers: ['TOTE-2'], rides: ['TOTE-2'], capacity_uop: 40, waiting: true })] });
    render();
    const red = pcCards()[0];
    eq([cardText(red), red.className], [['ULN_A2', 'NOW', 'TOTE-1 · empty', 'Change to TOTE-2'], 'os-pc-card os-pc-card--window os-pc-card--red'],
        'a full press with no empty ready: the first cart that can fix it is red, "Change to"');
    await tap(winCard('ULN_A1'));
    eq(body.children.filter(n => !n.removed).slice(-1)[0].descendants().filter(n => n.classList.contains('os-co-picker-btn--lit')).map(n => n.textContent),
        ['TOTE-2'], 'the CLEAR panel lights the card\'s send-back type');
}
{
    // Core unreachable: the handler stamps no bin_state. The windows hold no
    // cart the board can see: no card; the top line says nothing at the windows.
    setView([loaderTile(1, 'ULN_A1', { role: 'consume', parts: ['PART-A'], operator: true }),
        loaderTile(2, 'ULN_A2', { role: 'consume', parts: ['PART-A'], operator: true })]);
    render();
    eq([pcCards().length, topLine()[1]], [0, 'nothing at the windows'], 'Core unreachable: no card, nothing to tap');
    await tap(showAllButton());
    eq(cardText(pcCards()[0]).slice(0, 2), ['ULN_A1', ' · could not look'], 'Core unreachable: Show all says it could not look');
    await tap(showAllButton());
}

// ── 6. The two-stage unloader ──────────────────────────────────────────────
{
    setView([
        loaderTile(1, 'ST1_A1', { role: 'consume', parts: ['PART-A'], bin: FULL('PART-A', 4), uop: 4, leaves_bare: true, operator: true }),
        loaderTile(2, 'ST2_A1', { role: 'consume', parts: ['PART-A'], bin: Object.assign({}, EMPTY, { bare: true }), pulled_directly: true, operator: true }),
        loaderTile(3, 'ST2_A2', { role: 'consume', parts: ['PART-A'], bin: EMPTY, pulled_directly: true, operator: true }),
    ]);
    render();
    eq(pcCards().length, 3, 'two-stage: a card per cart');
    eq(part(winCard('ST2_A2'), 'os-pc-instruction'), 'The bin waits here for the line',
        'stage 2 pulled directly: the empty cart waits for the line');
    await tap(winCard('ST1_A1'));
    eq(overlayButtons(), ['BIN OFF', 'CANCEL'], 'stage 1 full: one tap, BIN OFF');
    await tapOverlay('BIN OFF');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/clear-bin', body: SAW_FULL }], 'BIN OFF posts clear-bin with no type');
    render();
    await tap(pcCards().find(c => cardText(c)[0] === 'ST2_A1'));
    eq(overlayButtons(), ['Send on', 'CANCEL'], 'stage 2 bare cart: one tap, Send on');
    await tapOverlay('Send on');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/2/clear-bin', body: SAW_EMPTY }], 'Send on posts clear-bin with no type');
    render();
    await tap(winCard('ST2_A2'));
    eq(overlayButtons(), ['PUSH EMPTY', 'PUSH AS TOTE-1', 'CANCEL'], 'stage 2 empty that is not bare: PUSH EMPTY');
}

// ── 7. A station mixing roles, consume first (the old consume payload board) ─
{
    setView([
        loaderTile(1, 'ULN_M1', { role: 'consume', parts: ['PART-B', 'PART-A'], bin: NONE, operator: true }),
        loaderTile(2, 'SMN_M2', { role: 'produce', parts: ['PART-A'], bin: NONE, operator: true }),
    ]);
    render();
    eq(slotTiles().length, 0, 'mixed roles: the board');
    eq(headerButtons(), [], 'mixed roles: no header buttons');
    eq(barButtons().map(b => b.textContent), ['Request full'], 'mixed roles: the first window\'s bar, an unloader: Request full');
    await tap(barButtons()[0]);
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/request-full', body: { payload_code: 'PART-A', seen: [] } }],
        'REQUEST FULL posts request-full with the first part the board lists (sorted on an operator-driven board)');
    // A delivered full on that board: the card's tap is the CLEAR panel.
    setView([
        loaderTile(1, 'ULN_M1', { role: 'consume', parts: ['PART-A'], bin: FULL('PART-A', 3), uop: 3, operator: true }),
        loaderTile(2, 'SMN_M2', { role: 'produce', parts: ['PART-A'], bin: NONE, operator: true }),
    ]);
    render();
    await tap(winCard('ULN_M1'));
    await tapOverlay('CONFIRM SWAP');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/clear-bin', body: Object.assign({ bin_type_code: 'TOTE-1' }, SAW_FULL) }],
        'consume card: the unload tap posts clear-bin through the panel');
    // An empty parked there: the old board's card opened the CLEAR, and still does.
    setView([
        loaderTile(1, 'ULN_M1', { role: 'consume', parts: ['PART-A'], bin: EMPTY, operator: true }),
        loaderTile(2, 'SMN_M2', { role: 'produce', parts: ['PART-A'], bin: NONE, operator: true }),
    ]);
    render();
    await tap(winCard('ULN_M1'));
    eq(overlayButtons(), ['CONFIRM SWAP', 'CANCEL'], 'consume empty on a mixed board: the CLEAR panel, as the old card opened');
}

// ── 8. The node modal on a loader tile ─────────────────────────────────────
{
    // A loader window on a station with a press tile: the node grid, and the
    // loader tile's tap opens the node modal.
    const press = { node: { id: 9, process_id: 1, core_node_name: 'PLN_X1', name: 'PLN_X1' },
        runtime: { remaining_uop_cached: 10, active_bin_id: 1 }, orders: [],
        active_claim: { id: 4, core_node_name: 'PLN_X1', role: 'produce', swap_mode: 'single_robot',
            payload_code: 'PART-A', uop_capacity: 20 } };
    setView([press, loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: NONE })]);
    render();
    eq(slotTiles().length, 2, 'loader beside a press: the node grid');
    await tap(slotTile('SMN_A1'));
    eq([document.getElementById('node-modal').classList.contains('active'), posts()], [true, []],
        'loader beside a press: the loader tile opens the node modal');
    // That station's header keeps CHANGEOVER (the board's does not). The
    // composer is not loaded here, so its tap opens nothing and posts
    // nothing: the screen says it did not load.
    eq(headerButtons(), ['CHANGEOVER', 'Instructions', 'REFRESH'], 'loader beside a press: the header keeps CHANGEOVER');
    render();
    await tap(headerButton('CHANGEOVER'));
    const toasts = toastsUp().map(toastWords);
    eq([posts(), overlayButtons(), toasts.slice(-1)],
        [[], [], ['The changeover screen did not load — tap CHANGEOVER again']],
        'CHANGEOVER with no composer: no picker, nothing posted');
    setView([press, loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: NONE })],
        { active_changeover: { id: 5, to_style_name: 'STYLE-2', from_style_name: 'STYLE-1' },
            process: { id: 1, name: 'LDR', active_style_id: 11, target_style_id: 12 } });
    render();
    eq(headerButtons(), ['CUTOVER', 'CANCEL', 'Instructions', 'REFRESH'], 'during a changeover: CUTOVER and CANCEL');
    const toastsAfter = (seen) => toastsUp().filter(n => seen.indexOf(n) < 0)
        .map(n => [(/notice-toast--(\w+)/.exec(n.className) || [])[1], toastWords(n)]);
    let seen = toastsUp();
    await tap(headerButton('CUTOVER'));
    await tapOverlay('CONFIRM CUTOVER');
    eq(posts(), [{ method: 'POST', url: '/api/processes/1/changeover/cutover', body: {} }], 'CUTOVER posts changeover/cutover');
    eq(toastsAfter(seen), [['success', 'Cutover complete']], 'CUTOVER answered ok: Cutover complete');
    // A refused CUTOVER (the door's 400: nothing open, or the changeover ended
    // before the door reached it) is the error toast with the door's sentence,
    // never Cutover complete.
    render();
    seen = toastsUp();
    scripted = [{ status: 400, body: { error: 'no changeover is open on this process: nothing to cut over' } }];
    await tap(headerButton('CUTOVER'));
    await tapOverlay('CONFIRM CUTOVER');
    eq(toastsAfter(seen), [['error', 'no changeover is open on this process: nothing to cut over']],
        'CUTOVER refused: the error toast with its sentence, not Cutover complete');
    render();
    seen = toastsUp();
    await tap(headerButton('CANCEL'));
    eq([overlayTexts(), overlayButtons()], [['Cancel changeover to STYLE-2?', "Only this changeover's robots are " +
        'called off. A robot with a bin is sent home with it. Other robots keep their jobs.'],
    ['CANCEL CHANGEOVER', 'KEEP CHANGEOVER']], "CANCEL's confirm says what it does: only its own robots, a bin goes home");
    await tapOverlay('CANCEL CHANGEOVER');
    eq(posts(), [{ method: 'POST', url: '/api/processes/1/changeover/cancel', body: {} }], 'CANCEL posts changeover/cancel');
    eq(toastsAfter(seen), [['success', 'Changeover cancelled']], 'CANCEL answered: Changeover cancelled');
    // Core's look sends a robot home with its bin: its sentence, CONFIRM or
    // KEEP CHANGEOVER (changeover-start.js cancelChangeover); KEEP posts
    // nothing more and says nothing.
    const SENT_HOME = '1 robot in process. It will be sent home with its bin.';
    const asks = () => ({ status: 409, body: { error: 'confirm the cancel', confirm: SENT_HOME, orders: [] } });
    // The tap that asks Core's confirm waits on it: pressed, not awaited.
    const pressOverlay = async (label) => {
        overlay().descendants().find(n => n.tagName === 'BUTTON' && n.textContent === label).click();
        await flush();
    };
    render();
    seen = toastsUp();
    scripted = [asks()];
    await tap(headerButton('CANCEL'));
    await pressOverlay('CANCEL CHANGEOVER');
    eq([overlayTexts(), overlayButtons()], [['Confirm the cancel', SENT_HOME], ['CONFIRM', 'KEEP CHANGEOVER']],
        "Core's confirm: its sentence, CONFIRM and KEEP CHANGEOVER");
    await tapOverlay('KEEP CHANGEOVER');
    eq([posts().length, toastsAfter(seen)], [1, []], 'KEEP CHANGEOVER: nothing more posted, nothing said');
    // Another overlay put in the confirm's place (CUTOVER's here) answers it
    // as KEEP CHANGEOVER: the CANCEL that asked (an exit toast's, or the
    // header's) is answered, kept, nothing more posted, nothing said.
    render();
    seen = toastsUp();
    scripted = [asks()];
    const asked = ctx.cancelChangeoverAt('/api/processes/1/changeover/cancel');
    await flush();
    eq(overlayTexts(), ['Confirm the cancel', SENT_HOME], "Core's confirm is up");
    await tap(headerButton('CUTOVER'));
    eq([overlayButtons(), await Promise.race([asked, flush().then(() => 'unanswered')])],
        [['CONFIRM CUTOVER', 'CANCEL'], false], "Core's confirm replaced by CUTOVER's: the CANCEL answered, kept");
    eq([posts().length, toastsAfter(seen)], [1, []], 'replaced: nothing more posted, nothing said');
    // CONFIRM posts confirmed; Core not answered in the tap's wait is the
    // door's notice (202 pending), neither done nor an error.
    const PENDING = 'Cancel sent — the changeover is cancelled once its robots in process are clear';
    render();
    seen = toastsUp();
    scripted = [asks(), { status: 202, body: { status: 'pending', pending: true, notice: PENDING } }];
    await tap(headerButton('CANCEL'));
    await pressOverlay('CANCEL CHANGEOVER');
    await tapOverlay('CONFIRM');
    eq(posts().map(p => p.body), [{}, { confirm: true }], 'CONFIRM: posted again, confirmed');
    eq(toastsAfter(seen), [['info', PENDING]], 'Core not answered yet: its notice');
    // Refused: nothing changed, the door's sentence.
    const REFUSED = 'cannot cancel changeover — Core refused it (Core is busy); nothing was changed';
    render();
    seen = toastsUp();
    scripted = [{ status: 400, body: { error: REFUSED } }];
    await tap(headerButton('CANCEL'));
    await tapOverlay('CANCEL CHANGEOVER');
    eq(toastsAfter(seen), [['error', REFUSED]], 'CANCEL refused: the error toast with its sentence');
    // Its file lost on the way: nothing was posted and the question is already
    // down, so the lost-tap notice is up, and a refused request that offered it
    // is not sent again.
    render();
    seen = toastsUp();
    ctx.startFileLost = true;
    await tap(headerButton('CANCEL'));
    await tapOverlay('CANCEL CHANGEOVER').catch(() => {});
    const LOST = [['warning', 'That tap may not have gone through. Check the tile.']];
    eq([posts().length, toastsAfter(seen)], [0, LOST], 'CANCEL whose file was lost: nothing posted, the lost-tap notice');
    eq(await ctx.cancelChangeoverAt('/api/processes/1/changeover/cancel').catch(() => 'threw'), false, 'its exit: not cancelled');
    ctx.startFileLost = false;
    toastsUp().filter(n => seen.indexOf(n) < 0).forEach(n => n.remove());
    // No answer: the lost-tap notice, and no second sentence calling it refused.
    render();
    seen = toastsUp();
    scripted = ['reject'];
    await tap(headerButton('CANCEL'));
    await tapOverlay('CANCEL CHANGEOVER');
    eq([posts().length, toastsAfter(seen)], [1, LOST],
        'CANCEL not answered: sent once, the lost-tap notice alone');
}
{
    // A loader home beside a press (the node grid, not the board) follows the
    // board's rule: while its clear runs with the empty still on it the tile
    // says CLEARING and the job, cardModel offers no LOAD, and the node modal
    // offers none; once the carrier's order has delivered, LOAD is back.
    const CLEAR_RUNNING_WORDS = 'Robot on its way for the empty · partial follows';
    const press = { node: { id: 9, process_id: 1, core_node_name: 'PLN_X1', name: 'PLN_X1' },
        runtime: { remaining_uop_cached: 10, active_bin_id: 1 }, orders: [],
        active_claim: { id: 4, core_node_name: 'PLN_X1', role: 'produce', swap_mode: 'single_robot',
            payload_code: 'PART-A', uop_capacity: 20 } };
    const parent = order(300, 'reshuffling', { order_type: 'move', source_node: 'SMN_A1', delivery_node: 'SMN_A1', payload_code: 'PART-A' });
    const partialMove = order(302, 'queued', { order_type: 'move', source_node: 'LDR.SMN_B1', delivery_node: 'SMN_A1', payload_code: 'PART-A' });
    const home = loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: EMPTY, orders: [parent, partialMove] });
    const tileWords = (name) => [part(slotTile(name), 'os-node-remaining')].concat(tileSays(name));
    setView([press, home]);
    render();
    eq(slotTiles().length, 2, 'clear on a home beside a press: the node grid');
    eq(tileWords('SMN_A1'), ['CLEARING'], 'clear on a home beside a press: the tile says it');
    let m = ctx.cardModel(home, 'PART-A');
    eq([m.statusText, m.action, m.loadNow, m.detail], ['CLEARING', '', false, CLEAR_RUNNING_WORDS],
        'clear on a home beside a press: cardModel offers no LOAD and says the job (changed: LOAD)');
    resetDOM();
    ctx.openModal(1);
    eq(modalActions().map(a => a.dataset.action).filter(a => a.indexOf('demand-card') === 0), [],
        'clear on a home beside a press: the node modal offers no load on the held empty');
    eq(document.getElementById('node-modal-content').innerHTML.includes('<div class="os-panel-why">' + CLEAR_RUNNING_WORDS + '</div>'), true,
        'and says the job (changed: the tile did)');

    // The empty lifted: nothing held, so no CLEARING; the clear's partial is
    // still to come.
    setView([press, Object.assign({}, home, { bin_state: NONE })]);
    render();
    eq(tileWords('SMN_A1'), ['NO BIN', 'In queue'], 'clear on a home beside a press, empty lifted: its partial waits in the queue (changed: AWAITING BIN)');

    // A delivered empty pull's carrier: no hold, LOAD is back.
    const l1 = order(310, 'delivered', { order_type: 'retrieve_empty', source_node: 'LDR.SUPER', delivery_node: 'SMN_A1', payload_code: 'PART-A' });
    const delivered = loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: EMPTY, orders: [l1] });
    m = ctx.cardModel(delivered, 'PART-A');
    eq([m.statusText, m.action], ['DELIVERED', 'load'], 'a delivered pull beside a press: LOAD is back');
    setView([press, delivered]);
    render();
    eq(tileWords('SMN_A1'), ['EMPTY', 'Tap to load'], 'a delivered pull beside a press: an empty to load (changed: AWAITING BIN)');
    resetDOM();
    ctx.openModal(1);
    eq(modalActions().map(a => a.dataset.action).filter(a => a.indexOf('demand-card') === 0), ['demand-card:PART-A'],
        'a delivered pull beside a press: the node modal offers the load');
}
{
    // Produce window, idle: the demand card asks for an empty with the part.
    setView([loaderTile(1, 'SMN_A1', { parts: ['PART-A', 'PART-B'], bin: NONE,
        supply_refusals: { 'PART-B': { refused_by: 'Loader one', answered: false } } })]);
    resetDOM();
    ctx.openModal(1);
    eq(modalActions().map(a => a.dataset.action), [
        '/api/process-nodes/1/request-empty|PART-A', '/api/process-nodes/1/request-empty|PART-B',
        'close', 'supply-refuse:PART-A', 'supply-undo:PART-B',
    ], 'modal, idle loader: a request card per part, CLOSE, and the refusal controls');
    eq(modalButtons(), ['CLOSE', 'NO PARTS AVAILABLE — PART-A', 'UNDO — I CAN SUPPLY — PART-B'], 'modal: the refusal labels');
    await tapModal('/api/process-nodes/1/request-empty|PART-A');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/request-empty', body: { payload_code: 'PART-A', seen: [] } }],
        'modal request card: posts request-empty WITH the part (the board bar posts none)');

    resetDOM();
    ctx.openModal(1);
    await tapModal('supply-refuse:PART-A');
    eq(overlayButtons(), ['YES — TELL THEM', 'CANCEL'], 'NO PARTS AVAILABLE: the confirm');
    await tapOverlay('YES — TELL THEM');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/supply-refusal', body: { payload_code: 'PART-A' } }],
        'NO PARTS AVAILABLE posts supply-refusal with the part');
    resetDOM();
    ctx.openModal(1);
    await tapModal('supply-undo:PART-B');
    await tapOverlay('YES — I CAN SUPPLY');
    eq(posts(), [{ method: 'DELETE', url: '/api/process-nodes/1/supply-refusal', body: { payload_code: 'PART-B' } }],
        'UNDO deletes supply-refusal with the part');

    // The part's own card says a call Core has not taken in the tile's words.
    setView([loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: NONE,
        orders: [order(400, 'submitted', { payload_code: 'PART-A', awaits_core: true })] })]);
    resetDOM();
    ctx.openModal(1);
    eq(/REQUEST SENT|QUEUED/.exec(document.getElementById('node-modal-content').innerHTML), ['REQUEST SENT'], 'a call Core has not taken: the part card');

    // Delivered empty: the demand card loads, CONFIRM DELIVERY posts its order.
    setView([loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: NONE,
        orders: [order(401, 'delivered', { payload_code: 'PART-A' })] })]);
    resetDOM();
    ctx.openModal(1);
    eq(modalButtons(), ['CONFIRM DELIVERY', 'CLOSE', 'NO PARTS AVAILABLE'], 'modal, delivered: CONFIRM DELIVERY');
    await tapModal('demand-card:PART-A');
    eq(loadOpens, [{ node: 1, codes: ['PART-A'], saw: SAW_NONE }], 'modal demand card: opens the load modal');
    await confirmLoad();
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/load-bin', body: loadBody(SAW_NONE) }], 'modal demand card: LOAD posts load-bin');
    resetDOM();
    ctx.openModal(1);
    await tapModal('CONFIRM DELIVERY');
    eq(posts(), [{ method: 'POST', url: '/api/confirm-delivery/401', body: {} }], 'CONFIRM DELIVERY posts confirm-delivery');

    // The load modal carries the same refusal control for the part picked.
    resetDOM();
    ctx.openLoadBin(1, ['PART-A'], SAW_NONE);
    await flush();
    eq(document.getElementById('load-bin-refuse').textContent, 'NO PARTS AVAILABLE', 'load modal: the refusal control');
    await document.getElementById('load-bin-refuse').click();
    await tapOverlay('YES — TELL THEM');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/supply-refusal', body: { payload_code: 'PART-A' } }],
        'load modal NO PARTS AVAILABLE posts supply-refusal with the part');

    // A loaded carrier: CLEAR BIN.
    setView([loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: FULL('PART-A', 12), uop: 12 })]);
    resetDOM();
    ctx.openModal(1);
    eq(modalButtons(), ['CLEAR BIN', 'CLOSE', 'NO PARTS AVAILABLE'], 'modal, loaded loader: CLEAR BIN');
    await tapModal('CLEAR BIN');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/clear-bin', body: SAW_FULL }], 'modal CLEAR BIN (loader): clear-bin, no type');

    // The unloader: the modal's CLEAR BIN goes through the panel the board's
    // tap opens. Fixed: it posted clear-bin with no carrier type, around it.
    setView([loaderTile(1, 'ULN_A1', { role: 'consume', parts: ['PART-A'], bin: FULL('PART-A', 7), uop: 7 }),
        loaderTile(2, 'ULN_A2', { role: 'consume', parts: ['PART-A'], bin: NONE })]);
    resetDOM();
    ctx.openModal(1);
    eq(modalButtons(), ['CLEAR BIN', 'CLOSE', 'NO PARTS AVAILABLE'], 'modal, unloader full: CLEAR BIN');
    await tapModal('CLEAR BIN');
    eq(overlayButtons(), ['CONFIRM SWAP', 'CANCEL'], 'modal CLEAR BIN (unloader), fixed: the CLEAR panel');
    await tapOverlay('CONFIRM SWAP');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/clear-bin', body: Object.assign({ bin_type_code: 'TOTE-1' }, SAW_FULL) }],
        'modal CLEAR BIN (unloader), fixed: clear-bin with the carrier type');
    // An idle unloader window: the request card asks for a full of the part.
    resetDOM();
    ctx.openModal(2);
    await tapModal('/api/process-nodes/2/request-full|PART-A');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/2/request-full', body: { payload_code: 'PART-A', seen: [] } }],
        'modal request card (unloader): posts request-full with the part');
}

// ── 9. The dedicated unloader and "no part running" ──────────────────────
{
    // A dedicated-position unloader with no cart at any home: the one list
    // says so in one quiet line. (Changed: the ACTIVE / PRELOAD cards are gone;
    // the board draws work only.)
    const unloaderHomes = [
        loaderTile(1, 'SMN_U1', { role: 'consume', parts: ['PART-A'], bin: NONE, dedicated: true, operator: true }),
        loaderTile(2, 'SMN_U2', { role: 'consume', parts: ['PART-B'], bin: NONE, dedicated: true, operator: true }),
    ];
    setView(unloaderHomes, { serves: [row('PRESS-1', 'PART-B', 40, { role: 'produce' })] });
    render();
    eq([pcCards().length, part(zoneEl('At the windows'), 'os-pc-zone-empty'), headerButtons()],
        [0, 'No bin at any window.', []], 'dedicated unloader: no cart, one quiet line, no header buttons');
    // A full delivered to a home with no cart read yet: the old card's Unload,
    // in its own zone.
    setView([loaderTile(1, 'SMN_U1', { role: 'consume', parts: ['PART-A'], bin: NONE, dedicated: true, operator: true,
        orders: [order(502, 'delivered', { payload_code: 'PART-A' })] })], { serves: [] });
    render();
    eq(zoneTitles(), ['At the windows', 'Unload'], 'a delivered full with no cart read: the catch-all zone, titled by its act');
    await tap(pcCard('PART-A'));
    await tapOverlay('CONFIRM SWAP');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/clear-bin', body: Object.assign({ bin_type_code: 'TOTE-1' }, SAW_NONE) }],
        'the catch-all Unload card opens the CLEAR panel, as the old card did');

    // A queued call with nothing coming draws no card (changed: the QUEUED
    // downtime card; the board draws a tile's act, and a queued call has none).
    const queued = [order(501, 'queued', { payload_code: 'PART-A', queue_reason: 'no empty in the market' })];
    setView([loaderTile(1, 'SMN_N1', { parts: ['PART-A'], bin: NONE, orders: queued })], { serves: [] });
    render();
    eq(pcCards().length, 0, 'a queued call with nothing to load draws no card');
}

// ── 10. The changeover banner is gone ──────────────────────────────────────
{
    // The board has no changeover banner: a cell changing over to a part it has
    // none of is a red card where a tile
    // can fill it, and the top line names the cell either way.
    const waiting = { serves: [row('CELL-C', 'PART-A', 0, { incoming: true, waiting: true, carriers: ['TOTE-1'], rides: ['TOTE-1'], node: 'WLN_C1' })] };
    setView([loaderTile(1, 'SMN_C1', { parts: ['PART-A', 'PART-B'], bin: NONE })], waiting);
    render();
    eq(topLine()[1], '0 to load · CELL-C out', 'the cell changing over with none of the part is named in the top line');
    setView([loaderTile(1, 'SMN_C1', { parts: ['PART-A', 'PART-B'], bin: EMPTY })], waiting);
    render();
    const c = pcCard('PART-A');
    eq([c.className, cardText(c).slice(-2)], ['os-pc-card os-pc-card--red', ['NOW', '· CELL-C out']],
        'an empty home that can fill it: the red card, NOW, no word "changeover"');
}

// ── 11. A board that overflows the screen ─────────────────────────────────
{
    // 40 homes to load, four refusals of parts no cell runs (plain, so they may
    // be cut), at 1280 x 768: the zones give way from the last. A cut zone
    // draws the cards that fit and a "+N more" for exactly the rest (never a
    // title with nothing to tap), which opens the zone in place and the board
    // scrolls; "Show less" folds it back.
    const homes = [], serves = [];
    for (let i = 0; i < 40; i++) {
        const p = 'PART-' + (100 + i);
        homes.push(loaderTile(i + 1, 'SMN_' + (100 + i), { parts: [p], bin: EMPTY, dedicated: true }));
        serves.push(row('CELL-' + (i % 5), p, i === 0 ? 0 : 50 + i * 10));
    }
    for (let i = 0; i < 4; i++) {
        const p = 'PART-R' + i;
        homes.push(loaderTile(20 + i, 'SMN_R' + i, { parts: [p], bin: NONE, dedicated: true,
            supply_refusals: { [p]: { refused_at: new Date().toISOString() } } }));
    }
    setView(homes, { serves: serves });
    render();
    const more = z => zoneEl(z).descendants().filter(n => n.classList.contains('os-pc-more')).map(n => n.textContent);
    const drawnIn = z => zoneEl(z).descendants().filter(n => n.classList.contains('os-pc-card')
        && !n.classList.contains('os-pc-more')).length;
    const drawn = drawnIn('No parts available');
    const loads = drawnIn('Load');
    eq([drawn < 4, more('No parts available')], [true, ['+' + (4 - drawn) + ' more']],
        'overflow: a cut zone draws what fits and "+N more" for the rest');
    const step = grid.className.split(/\s+/).find(c => /^os-pc-step-/.test(c));
    await tap(zoneEl('No parts available').descendants().find(n => n.classList.contains('os-pc-more')));
    eq([topLine()[2], drawnIn('No parts available'), more('No parts available'), drawnIn('Load')],
        ['Show all 44', 4, ['Show less'], loads],
        '"+N more" opens its zone in place: every card, then Show less; Show all stays shut, the other zones as fitted');
    eq([grid.classList.contains('os-pc-zoneopen'), grid.className.split(/\s+/).find(c => /^os-pc-step-/.test(c))], [true, step],
        'an opened zone: the board scrolls, the cards at the fit\'s size');
    render();
    eq(drawnIn('No parts available'), 4, 'an opened zone stays open across a poll');
    await tap(zoneButton('No parts available', 'Show less'));
    eq([drawnIn('No parts available'), more('No parts available'), grid.classList.contains('os-pc-zoneopen')],
        [drawn, ['+' + (4 - drawn) + ' more'], false], 'Show less folds the zone back to the fit');
}

// ── 12. A band is replaced only when what it draws changed ────────────────
{
    // The board is drawn in bands (the top line, the status row, a section a
    // zone). A poll that moves one band rebuilds that band and keeps every
    // other one, its nodes and listeners; an unchanged view replaces nothing
    // (a bug fixed: every render rebuilt every card).
    const homes = [
        loaderTile(1, 'SMN_K1', { parts: ['PART-A'], bin: EMPTY, dedicated: true }),
        loaderTile(2, 'SMN_K2', { parts: ['PART-B'], bin: FULL('PART-B'), dedicated: true }),
    ];
    const serves = b => [row('CELL-K', 'PART-A', 40), row('CELL-K', 'PART-B', b)];
    setView(homes, { serves: serves(70) });
    render();
    const before = grid.children.slice();
    eq(before.map(n => n.className.split(' ')[0]), ['os-pc-top', 'os-pc-status', 'os-pc-zone'],
        'bands: the top line, the cells row, the Load section');
    setView(homes, { serves: serves(70) });
    ctx.renderGrid();
    eq(grid.children.map((n, i) => n === before[i]), [true, true, true], 'an unchanged view replaces no band');
    // PART-B is covered (its home holds a stocked bin): its count moves its bar
    // in the cells row and nothing else.
    setView(homes, { serves: serves(55) });
    ctx.renderGrid();
    eq(grid.children.map((n, i) => n === before[i]), [true, false, true], 'a moved count replaces the cells row only');
    await tap(pcCard('PART-A', 'SMN_K1'));
    eq(loadOpens, [{ node: 1, codes: ['PART-A'], saw: SAW_EMPTY }], 'a kept card still opens its act');
    // The board grows with the screen: the scale is the grid's
    // (--os-pc-scale, boardViewport), set beside the step. A screen twice the
    // tablet's draws the same bands at twice the size, so none is replaced;
    // the grid drawn as anything else drops it.
    const scaleNow = () => [grid.style.props['--os-pc-scale'], grid.className.split(' ').filter(c => /^os-pc-step-/.test(c))];
    // The bands kept are the tablet's own: the draw before was at another
    // width, whose cells row may lay out in other columns.
    ctx.window.innerWidth = 1024; ctx.window.innerHeight = 768;
    ctx.renderGrid();
    const kept = grid.children.slice();
    const tablet = scaleNow();
    ctx.window.innerWidth = 2048; ctx.window.innerHeight = 1536;
    ctx.renderGrid();
    eq([tablet[0], scaleNow()[0], scaleNow()[1]], ['1', '2', tablet[1]], 'scale: 1 on the tablet, 2 on a screen twice its size, at the tablet\'s step');
    eq(grid.children.map((n, i) => n === kept[i]), [true, true, true], 'scale: a screen that changes only the scale replaces no band');
    ctx.window.innerWidth = 1280; delete ctx.window.innerHeight;
    setView([]);
    ctx.renderGrid();
    eq(grid.style.props['--os-pc-scale'], undefined, 'scale: the grid drawn as anything but the board drops it');
}

// ── 13. A buffer full of partials no home can take ────────────────────────
{
    // The section's header says NOW and why; "No partial can come home" is one
    // plain line under it, not in the header (a bug fixed: in the header it
    // pushed the strip off a 1024 px screen).
    const red = [1, 2, 3].map(i => ({ node: 'LDR.SMN_P' + i, state: 'partial' }));
    setView([loaderTile(1, 'SMN_H1', { parts: ['PART-A'], bin: FULL('PART-B'), dedicated: true, buffer: red })],
        { serves: [row('CELL-H', 'PART-A', 40)] });
    render();
    const z = zoneEl('Bring partials home');
    const head = z.children.find(n => n.classList.contains('os-pc-zone-head'));
    eq([part(head, 'os-pc-word'), head.textContent.indexOf('No partial can come home'),
        z.children.filter(n => n !== head).map(n => n.textContent)],
    ['NOW', -1, ['No partial can come home']], 'no partial can come home: a plain line under the header');
}

// ── 14. The load modal's template: the view's, the manifest read the fallback ──
{
    // A tap opens from the view's template (view.load_templates) with no
    // request, the count at its capacity, and LOAD posts part and count, no
    // manifest. A part the view does not carry is read; "No manifest template"
    // only for an answer with no lines, and a failed read is not that.
    //
    // Scar: the manifest read before the modal timed out on lossy Wi-Fi.
    const rowsEl = document.getElementById('load-bin-rows');
    const rowsText = () => rowsEl.innerHTML.replace(/<[^>]*>/g, '');
    const shown = () => [rowsEl].concat(rowsEl.descendants()).map(n => n.innerHTML).join('');
    const reads = () => requests.filter(r => /\/manifest$/.test(r.url)).map(r => r.url);
    const tile = loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: NONE });
    const twoLines = { 'PART-A': { uop_capacity: 100, items: [
        { part_number: 'PN-V1', parts_per_cycle: 2, description: 'left' },
        { part_number: 'PN-V2', parts_per_cycle: 1, description: '' }] } };
    let keypad = null;
    const realKeypad = ctx.openKeypad;
    ctx.openKeypad = function (_node, _value, opts) { keypad = opts; };

    setView([tile], { load_templates: twoLines });
    resetDOM();
    ctx.openLoadBin(1, ['PART-A'], SAW_NONE);
    await flush();
    eq([reads(), shown().indexOf('PN-V1') >= 0, shown().indexOf('PN-V2') >= 0, shown().indexOf('>200<') >= 0],
        [[], true, true, true],
        'load modal, the part in the view: no request, its two lines, the count at its capacity (PN-V1 2 x 100)');
    // lineCount is the count a manifest line shows (the row's last cell).
    const lineCount = (part) => {
        const row = rowsEl.children.find(n => n.innerHTML.indexOf(part) >= 0);
        const m = row && />(-?\d+)<\/div>$/.exec(row.innerHTML);
        return m ? Number(m[1]) : null;
    };
    eq([lineCount('PN-V1'), lineCount('PN-V2')], [200, 100],
        'load modal, a kit of two lines: each line is the count times its ratio, as it always was');
    await confirmLoad();
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/load-bin', body: { payload_code: 'PART-A', uop_count: 100, bin_id: 0, epoch: 0 } }],
        'load modal, from the view: LOAD posts the part and the capacity, no manifest');

    resetDOM();
    ctx.openLoadBin(1, ['PART-A'], SAW_NONE);
    await flush();
    await document.getElementById('os-load-uop-display').click();
    await keypad.onOk(0, 90);
    await confirmLoad();
    eq([reads(), posts()], [[], [{ method: 'POST', url: '/api/process-nodes/1/load-bin', body: { payload_code: 'PART-A', uop_count: 90, bin_id: 0, epoch: 0 } }]],
        'load modal, from the view: a count typed below the capacity is the count posted');

    // The fallback: the view carries no template for the part.
    setView([tile], { load_templates: undefined });
    resetDOM();
    ctx.openLoadBin(1, ['PART-A'], SAW_NONE);
    await flush();
    eq([reads(), shown().indexOf('PN-A1') >= 0, shown().indexOf('No manifest template') >= 0],
        [['/api/payload/PART-A/manifest'], true, false],
        'load modal, the part not in the view: the manifest read, and the row\'s template line');
    // PART-A's template is ONE line at 2 pieces per assembly cycle: its bin
    // counts pieces, so the line shows the count, not the count x 2 (it showed
    // 48) — protocol.ManifestItem's count rule.
    eq(lineCount('PN-A1'), 24,
        'load modal, a part of one line at ratio 2: its line shows the count (24), not 24 x 2');
    await confirmLoad();
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/load-bin', body: loadBody(SAW_NONE) }],
        'load modal, from the read: LOAD posts the part and the read\'s capacity, no manifest');
    ctx.openLoadBin(1, ['PART-NONE'], SAW_NONE);
    await flush();
    eq(rowsText(), 'No manifest template for this part',
        'load modal: no row in the copy reads as no template');
    manifestBroken.add('PART-A');
    ctx.openLoadBin(1, ['PART-A'], SAW_NONE);
    await flush();
    eq(rowsText(), 'Failed to load manifest — tap the part again to retry',
        'load modal: a failed read says so, with the retry, not "no template"');
    manifestBroken.delete('PART-A');
    ctx.openKeypad = realKeypad;
}

// ── 15. The cells line, and a refused part a cell runs ─────────────────────
{
    // The cells row is one line by default, each cell with its most urgent
    // row's words; a tap opens the tiles under it and a second folds them, so
    // a 10-inch tablet keeps its screen. A refused part a cell runs is a red
    // card with its mark, in a red "No parts available" section.
    const homes = [
        loaderTile(1, 'SMN_L1', { parts: ['PART-A'], bin: EMPTY, dedicated: true }),
        loaderTile(2, 'SMN_L2', { parts: ['PART-B'], bin: EMPTY, dedicated: true,
            supply_refusals: { 'PART-B': { refused_at: new Date().toISOString() } } }),
    ];
    setView(homes, { serves: [row('CELL-L', 'PART-A', 40, { waiting: true }), row('CELL-M', 'PART-B', 300)] });
    render();
    const cellbar = () => grid.descendants().find(n => n.classList.contains('os-pc-cellbar'));
    const tiles = () => grid.descendants().filter(n => n.classList.contains('os-pc-tile'));
    const barText = () => cellbar().descendants().filter(n => n.classList.contains('os-pc-cellbar-name')
        || n.classList.contains('os-pc-cellbar-words') || n.classList.contains('os-pc-cellbar-toggle')).map(n => n.textContent);
    eq([part(cellbar(), 'os-pc-cellbar-label'), barText(), tiles().length], ['Lines', ['CELL-L', 'waiting', 'CELL-M', '300 left', 'Show'], 0],
        'cells: one line under the word Lines, folded, each cell with its words; no tile drawn');
    await tap(cellbar());
    eq([barText().slice(-1), tiles().length, grid.classList.contains('os-pc-cellsopen')], [['Hide'], 2, true],
        'cells: a tap opens the tiles under the line, and the board may scroll');
    await tap(cellbar());
    eq([tiles().length, grid.classList.contains('os-pc-cellsopen')], [0, false], 'cells: a second tap folds them');
    const c = pcCard('PART-B');
    eq([c.className, cardText(c).slice(-1), c.descendants().some(n => n.classList.contains('os-pc-mark'))],
        ['os-pc-card os-pc-card--red', [part(c, 'os-pc-why')], true], 'a refused part a cell runs: a red card with its mark');
    eq(part(c, 'os-pc-why').indexOf('CELL-M 300 left') === 0, true, 'a refused part a cell runs: the cell and its count');
    eq(zoneEl('No parts available').className, 'os-pc-zone os-pc-zone--red', 'No parts available: the section is red');
}

// ── 16. The presses line, and a cart cleared and on its way ────────────────
{
    // An unloader's status row folds to one line like a loader's cells: the
    // same line, one state. A cart emptied at a window whose move off it is
    // live says it is leaving, not nothing.
    const leaving = order(9010, 'in_transit', { order_type: 'move', source_node: 'ULN_P2', delivery_node: 'ULN_S2' });
    const windows = [
        loaderTile(1, 'ULN_P1', { role: 'consume', parts: ['PART-A'], bin: FULL('PART-A'), uop: 12, operator: true }),
        loaderTile(2, 'ULN_P2', { role: 'consume', parts: ['PART-A'], bin: EMPTY, operator: true, orders: [leaving] }),
    ];
    setView(windows, { serves: [row('PRESS-1', 'PART-A', 120, { role: 'produce', carriers: ['TOTE-1'], rides: ['TOTE-1'], node: 'PLN_1', capacity_uop: 400 })] });
    render();
    const bar = () => grid.descendants().find(n => n.classList.contains('os-pc-cellbar'));
    const presses = () => grid.descendants().filter(n => n.classList.contains('os-pc-press'));
    const label = () => part(bar(), 'os-pc-cellbar-label');
    eq([label(), presses().length], ['Lines', 0], 'presses: one folded line under the word the owner chose, no press tile drawn');
    await tap(bar());
    eq([presses().length, grid.classList.contains('os-pc-cellsopen')], [1, true], 'presses: a tap opens the tiles, and the board may scroll');
    await tap(bar());
    eq(presses().length, 0, 'presses: a second tap folds them');
    eq(cardText(winCard('ULN_P2')), ['ULN_P2', 'CLEARED · ROBOT COMING', 'TOTE-1 · empty'],
        'a cart cleared and on its way out says so in its state, and is owed nothing');
    leaving.status = 'queued';
    render();
    eq(cardText(winCard('ULN_P2')), ['ULN_P2', 'CLEARED · WAITING TO MOVE', 'TOTE-1 · empty'],
        'a cleared cart whose move has no robot says it waits');
    leaving.status = 'in_transit';
    render();
}

// ── 17. A two-stage unloader's stage 2, at every site that reads its role ───
//
// Every stage-2 window here comes from stageTwoTile, so the role these run
// under is set in one place.
{
    // stageTwoTile is a stage-2 window as BuildView ships it: produce and
    // takes_bare, no parts unless given, operator-replenished, the CLEAR
    // panels' carriers on it (the server gives them to any window worked as an
    // unloader's).
    const stageTwoTile = (id, core, o) => {
        const t = loaderTile(id, core, Object.assign({ role: 'produce', parts: [], operator: true,
            outbound: o && o.pulled_directly ? '' : 'S2-OUT' }, o));
        t.loader.takes_bare = true;
        t.loader.carriers = carriersFor(t.loader.parts.map(p => p.code));
        if (o && o.partial_parts) t.loader.partial_parts = o.partial_parts;
        if (o && o.full_parts) t.loader.full_parts = o.full_parts;
        // The server's side for the lines that source from here (produce
        // lines when only partial_parts is given, as SPR's pair).
        if (o && (o.stage_two_side || o.partial_parts)) t.loader.stage_two_side = o.stage_two_side || 'produce';
        return t;
    };
    const BARE = { bin_id: 90, epoch: 6, occupied: true, payload_code: '', stocked: false, bare: true, bin_label: 'CART-1', bin_type_code: 'TOTE-1' };
    const HELD = { bin_id: 91, epoch: 7, occupied: true, payload_code: 'PART-K', stocked: true, bin_label: 'CART-2', bin_type_code: 'TOTE-1',
        held_since: '2026-10-29T10:00:00Z', held_for: 'P400', held_uop: 113, uop_capacity: 132 };
    const stage1 = loaderTile(1, 'ST1_B1', { role: 'consume', parts: ['PART-K'], bin: NONE, leaves_bare: true, operator: true });
    const bare = stageTwoTile(2, 'ST2_B1', { pulled_directly: true, bin: BARE, partial_parts: ['PART-K'] });
    const held = stageTwoTile(3, 'ST2_B2', { pulled_directly: true, bin: HELD });

    // The pair's station is a board of carts, no bar.
    setView([stage1, bare, held]);
    render();
    eq([slotTiles().length, zoneTitles(), barButtons().length, headerButtons()], [0, ['At the windows'], 0, []],
        'stage 2: a board of carts, one list, no bar, no header buttons');
    // A bare cart's card does not say it waits for the line; its tap is EMPTY
    // ON or PARTIAL ON.
    const bareCard = pcCards().find(c => cardText(c)[0] === 'ST2_B1');
    eq(cardText(bareCard), ['ST2_B1', 'TOTE-1 · cart, no bin'], 'stage 2, a bare cart: it names itself and its type, no note (amended 2026-11-24 from the "no bin" word, which denied the cart on the stage-2 screen)');
    await tap(bareCard);
    eq([overlayTexts().slice(0, 2), overlayButtons()],
        [['Cart, no bin', 'Put an empty on, or a partial — type the count.'], ['EMPTY ON', 'PARTIAL ON', 'CANCEL']],
        'stage 2, a bare cart: EMPTY ON or PARTIAL ON');
    await tapOverlay('EMPTY ON');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/2/clear-bin', body: sawOf(BARE) }], 'EMPTY ON posts clear-bin, no type (Send on)');

    // PARTIAL ON: the LOAD door with the parts the lines source from here and
    // a count the person types; 0 (nothing typed) posts nothing.
    render();
    loadOpens = [];
    await tap(pcCards().find(c => cardText(c)[0] === 'ST2_B1'));
    await tapOverlay('PARTIAL ON');
    eq(loadOpens, [{ node: 2, codes: ['PART-K'], saw: sawOf(BARE), opts: { typedCount: true } }],
        'PARTIAL ON opens the load modal for the lines\' parts, the count to be typed');
    await confirmLoad();
    eq([posts(), toastsUp().map(toastWords).slice(-1)], [[], [STATION_LOAD_REFUSAL]],
        'PARTIAL ON with no count typed posts nothing and asks for the count');
    let keypad = null;
    const realKeypad = ctx.openKeypad;
    ctx.openKeypad = function (_node, _value, opts) { keypad = opts; };
    await document.getElementById('os-load-uop-display').click();
    await keypad.onOk(0, 37);
    ctx.openKeypad = realKeypad;
    await confirmLoad();
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/2/load-bin', body: { payload_code: 'PART-K', uop_count: 37, bin_id: 90, epoch: 6 } }],
        'PARTIAL ON posts load-bin with the part and the typed count');

    // No line sources from here: EMPTY ON alone.
    setView([stage1, stageTwoTile(2, 'ST2_B1', { pulled_directly: true, bin: BARE }), held]);
    render();
    await tap(pcCards().find(c => cardText(c)[0] === 'ST2_B1'));
    eq(overlayButtons(), ['EMPTY ON', 'CANCEL'], 'stage 2, a bare cart, no line sources from here: EMPTY ON alone');

    // A consume side: the lines that source from here take
    // fulls, so what goes on a bare cart is a full (FULL ON, the LOAD door with
    // the count at the pack) or a partial; never an empty.
    const consumeSide = stageTwoTile(2, 'ST2_B1', { pulled_directly: true, bin: BARE, stage_two_side: 'consume',
        partial_parts: ['PART-K'], full_parts: ['PART-K'] });
    setView([stage1, consumeSide, held]);
    render();
    await tap(pcCards().find(c => cardText(c)[0] === 'ST2_B1'));
    eq([overlayTexts().slice(0, 2), overlayButtons()],
        [['Cart, no bin', 'Put a full on — count defaults to the pack. Or a partial — type the count.'],
            ['FULL ON', 'PARTIAL ON', 'CANCEL']],
        'stage 2 on a consume side, a bare cart: FULL ON or PARTIAL ON, no EMPTY ON');
    loadOpens = [];
    await tapOverlay('FULL ON');
    eq(loadOpens, [{ node: 2, codes: ['PART-K'], saw: sawOf(BARE) }], 'FULL ON opens the load modal for the cells\' parts');
    await confirmLoad();
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/2/load-bin', body: { payload_code: 'PART-K', uop_count: 132, bin_id: 90, epoch: 6 } }],
        'FULL ON posts load-bin at the pack, nothing typed');

    // Both sides source from here: EMPTY ON, FULL ON and PARTIAL ON.
    setView([stage1, stageTwoTile(2, 'ST2_B1', { pulled_directly: true, bin: BARE, stage_two_side: 'mixed',
        partial_parts: ['PART-K', 'PART-A'], full_parts: ['PART-A'] }), held]);
    render();
    await tap(pcCards().find(c => cardText(c)[0] === 'ST2_B1'));
    eq(overlayButtons(), ['EMPTY ON', 'FULL ON', 'PARTIAL ON', 'CANCEL'], 'stage 2 serving both sides: all three');
    setView([stage1, bare, held]);

    render();
    const heldCard = pcCards().find(c => cardText(c)[0] === 'ST2_B2');
    eq(cardText(heldCard).slice(-1)[0].indexOf('Partial · held for P400 · since ') === 0, true,
        'stage 2, a held partial: held for its line, since its arrival');
    await tap(heldCard);
    // One primary, PARTIAL OFF · EMPTY ON, with COUNT small beside it.
    eq(overlayButtons(), ['PARTIAL OFF · EMPTY ON', 'COUNT', 'CANCEL'], 'stage 2, a held partial: PARTIAL OFF · EMPTY ON, COUNT, CANCEL');
    await tapOverlay('PARTIAL OFF · EMPTY ON');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/3/clear-bin', body: { unload: true, bin_id: 91, epoch: 7 } }],
        'stage 2, a held partial: PARTIAL OFF · EMPTY ON posts clear-bin with unload');

    // A stage 2 that lists a part, first on a board beside a loader: no bar,
    // and no Request full (a full asked into a window stage 1 feeds).
    setView([stageTwoTile(2, 'ST2_C1', { parts: ['PART-K'], bin: NONE }),
        loaderTile(5, 'SMN_C5', { parts: ['PART-K'], bin: NONE, operator: true })]);
    render();
    eq(barButtons().map(b => b.textContent), [], 'stage 2 first on a payload board, fixed: no bar asks for a full');

    // The window's card model reads an unloader's.
    const dressed = stageTwoTile(2, 'ST2_D1', { parts: ['PART-K'], bin: EMPTY });
    const m = ctx.cardModel(dressed, 'PART-K');
    eq([m.statusText, m.action], ['SWAP', 'unload'], 'stage 2, an empty cart: cardModel says SWAP, unload');
    eq(ctx.isOwnEmptyOut(dressed, order(1701, 'in_transit', { order_type: 'move', source_node: 'ST2_D1' })), true,
        'stage 2: a move off the window is its own empty-out');

    // The node modal.
    setView([stage1, bare, held]);
    resetDOM();
    ctx.openModal(2);
    const html = document.getElementById('node-modal-content').innerHTML;
    eq([modalActions().map(a => a.dataset.action), html.indexOf('Unload Queue') >= 0, html.indexOf('TAP TO LOAD') >= 0],
        [['close'], true, false], 'stage 2 modal, a bare cart: an unload queue, no load, and no CLEAR BIN (it holds no units)');
    setView([stageTwoTile(2, 'ST2_C1', { parts: ['PART-K'], bin: NONE })]);
    resetDOM();
    ctx.openModal(2);
    eq(modalActions().map(a => a.dataset.action).filter(a => a.indexOf('request') >= 0),
        [], 'stage 2 modal, idle with a part, fixed: no request (it offered TAP TO REQUEST FULL)');

    // Stage 2 beside a press is the node grid; its slot is an
    // unloader window.
    const press = { node: { id: 9, process_id: 1, core_node_name: 'PLN_X1', name: 'PLN_X1' },
        runtime: { remaining_uop_cached: 10, active_bin_id: 1 }, orders: [],
        active_claim: { id: 4, core_node_name: 'PLN_X1', role: 'produce', swap_mode: 'single_robot',
            payload_code: 'PART-A', uop_capacity: 20 } };
    const idle = stageTwoTile(4, 'ST2_B3', { pulled_directly: true, bin: NONE });
    const coming = stageTwoTile(6, 'ST2_B4', { pulled_directly: true, bin: NONE,
        orders: [order(1702, 'in_transit', { order_type: 'move', source_node: 'ST1_B1', delivery_node: 'ST2_B4' })] });
    setView([press, bare, held, idle, coming]);
    render();
    const words = (name) => [part(slotTile(name), 'os-node-remaining')].concat(tileSays(name));
    eq([tileFill('ST2_B1'), words('ST2_B1'), words('ST2_B3'), words('ST2_B4')], ['act', ['EMPTY', 'Tap to load'], ['NO BIN'], ['NO BIN', 'Bin on its way']],
        'stage 2 beside a press: an unloader slot, its words (changed: AWAITING FULL)');
    await tap(slotTile('ST2_B2'));
    eq(overlayButtons(), ['PARTIAL OFF · EMPTY ON', 'COUNT', 'CANCEL'], 'stage 2 slot, a held partial: PARTIAL OFF · EMPTY ON (changed)');
    render();
    await tap(slotTile('ST2_B1'));
    eq(overlayButtons(), ['EMPTY ON', 'PARTIAL ON', 'CANCEL'], 'stage 2 slot, a bare cart: EMPTY ON or PARTIAL ON (changed: Send on)');
}

// ── 18. The LOAD's count is the one typed ───────────────────────────────────
{
    // The load modal posts the part and the count the person typed on the
    // keypad, and no manifest; a count of 0 posts nothing.
    let keypad = null;
    const realKeypad = ctx.openKeypad;
    ctx.openKeypad = function (_node, _value, opts) { keypad = opts; };
    resetDOM();
    ctx.openLoadBin(1, ['PART-A'], SAW_NONE);
    await flush();
    await document.getElementById('os-load-uop-display').click();
    await keypad.onOk(0, 37);
    await confirmLoad();
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/load-bin', body: { payload_code: 'PART-A', uop_count: 37, bin_id: 0, epoch: 0 } }],
        'LOAD: the typed count');
    resetDOM();
    ctx.openLoadBin(1, ['PART-A'], SAW_NONE);
    await flush();
    await document.getElementById('os-load-uop-display').click();
    await keypad.onOk(0, 0);
    await confirmLoad();
    const toasts = toastsUp().map(toastWords);
    eq([posts(), toasts.slice(-1)], [[], [STATION_LOAD_REFUSAL]], 'LOAD: a count of 0 posts nothing');
    ctx.openKeypad = realKeypad;
}

// ── 19. REQUEST EMPTY's part, and the parts the glass offers ──────────────
// What each REQUEST EMPTY door posts for the part, so a change is made on
// purpose. Three doors, three answers:
//   - the board bar's Request empty posts no part (sections 1 and 2);
//   - the node modal's demand cards on a loader tile post THEIR card's part:
//     one card per allowed part, so a person picks by the card they tap;
//   - a claim tile's REQUEST EMPTY (cellCardAction) posts the claim's FIRST
//     allowed part, allowed_payload_codes[0], with no choice. BuildView ships
//     a loader window as a loader tile with no claim, and a stored claim may
//     not be manual_swap (protocol.ConfigurableSwapModes), so the manual_swap
//     claim tile below is not a shape the server sends today; the swap-mode
//     line is, and RequestEmptyBin's swap-mode arm reads no part.
// Then what the glass shows for each answer apiRequestEmptyBin gives (400,
// 202 pending, a panic's empty 500) and a rejected fetch.
{
    // The toasts shown since seen was taken (the station keeps three up, so a
    // count would miss one that pushed an older one out), each as its level and
    // its words.
    const toastEls = () => toastsUp();
    const toastsSince = (seen) => toastEls().filter(n => seen.indexOf(n) < 0)
        .map(n => [(/notice-toast--(\w+)/.exec(n.className) || [])[1], toastWords(n)]);
    const reqActs = () => modalActions().map(a => a.dataset.action).filter(a => /request-(empty|full)/.test(a));
    const modalHTML = () => document.getElementById('node-modal-content').innerHTML;
    const cardWords = (html) => (html.match(/TAP TO REQUEST (EMPTY|FULL)/g) || []);

    // A loader tile, one allowed part: one card, its part posted.
    setView([loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: NONE })]);
    resetDOM();
    ctx.openModal(1);
    eq([reqActs(), cardWords(modalHTML())], [['/api/process-nodes/1/request-empty|PART-A'], ['TAP TO REQUEST EMPTY']],
        'loader tile, one part: one TAP TO REQUEST EMPTY card');
    await tapModal('/api/process-nodes/1/request-empty|PART-A');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/request-empty', body: { payload_code: 'PART-A', seen: [] } }],
        'loader tile, one part: the card posts its part');

    // Several: a card per part in the loader's order, and the SECOND card posts
    // the second part (the card is the pick; nothing takes the first allowed).
    setView([loaderTile(1, 'SMN_A1', { parts: ['PART-B', 'PART-A', 'PART-C'], bin: NONE })]);
    resetDOM();
    ctx.openModal(1);
    eq(reqActs(), ['/api/process-nodes/1/request-empty|PART-B', '/api/process-nodes/1/request-empty|PART-A',
        '/api/process-nodes/1/request-empty|PART-C'], 'loader tile, three parts: a card per part, in the loader\'s order');
    await tapModal('/api/process-nodes/1/request-empty|PART-A');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/request-empty', body: { payload_code: 'PART-A', seen: [] } }],
        'loader tile, three parts: the second card posts the second part');

    // None: no card, the sentence, and the board bar still asks with no part.
    setView([loaderTile(1, 'SMN_A1', { parts: [], bin: NONE })]);
    resetDOM();
    ctx.openModal(1);
    eq([reqActs(), modalHTML().includes('No parts configured')], [[], true],
        'loader tile, no parts: no request card, "No parts configured"');
    render();
    eq(barButtons().map(b => b.textContent), ['Request empty'], 'loader tile, no parts: the bar still offers Request empty');
    await tap(barButtons()[0]);
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/request-empty', body: { seen: [] } }],
        'loader tile, no parts: the bar posts no part');

    // An unloader's card asks for a full of its part.
    setView([loaderTile(1, 'SMN_U1', { role: 'consume', parts: ['PART-A'], bin: NONE })]);
    resetDOM();
    ctx.openModal(1);
    eq([reqActs(), cardWords(modalHTML())], [['/api/process-nodes/1/request-full|PART-A'], ['TAP TO REQUEST FULL']],
        'unloader tile: the card asks for a full of its part');
    await tapModal('/api/process-nodes/1/request-full|PART-A');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/request-full', body: { payload_code: 'PART-A', seen: [] } }],
        'unloader tile: the card posts request-full with its part');

    // A claim tile at 0 left, nothing live: cellCardAction's REQUEST EMPTY.
    const claimTile = (claim) => ({
        node: { id: 5, process_id: 1, core_node_name: 'PRESS-5', name: 'PRESS-5' },
        runtime: { remaining_uop_cached: 0 }, active_claim: Object.assign({ role: 'produce', uop_capacity: 24 }, claim),
        orders: [], bin_state: NONE, swap_ready: false, releases_as_pair: false,
    });
    // At a manual_swap claim the press names no part: Core chooses
    // from the loader's mix, and the Edge names the member. The first allowed
    // part would pick a dedicated home Core did not choose.
    const claimCases = [
        ['manual_swap claim, one allowed: no part sent', { swap_mode: 'manual_swap', payload_code: 'PART-A', allowed_payload_codes: ['PART-A'] },
            ['/api/process-nodes/5/request-empty'], {}],
        ['manual_swap claim, three allowed: no part sent', { swap_mode: 'manual_swap', payload_code: 'PART-A', allowed_payload_codes: ['PART-B', 'PART-A', 'PART-C'] },
            ['/api/process-nodes/5/request-empty'], {}],
        // The primary part stands in for a null list (a nil slice on the wire)
        // and for an empty one alike: a claim that names a part offers the press.
        ['manual_swap claim, a null list and a primary part', { swap_mode: 'manual_swap', payload_code: 'PART-C', allowed_payload_codes: null },
            ['/api/process-nodes/5/request-empty'], {}],
        ['manual_swap claim, an empty list and a primary part', { swap_mode: 'manual_swap', payload_code: 'PART-C', allowed_payload_codes: [] },
            ['/api/process-nodes/5/request-empty'], {}],
        ['manual_swap claim, no part at all', { swap_mode: 'manual_swap', payload_code: '', allowed_payload_codes: [] }, [], null],
        ['swap-mode line, three allowed (the first is sent; RequestEmptyBin reads none)', { swap_mode: 'two_robot', payload_code: 'PART-A', allowed_payload_codes: ['PART-B', 'PART-A', 'PART-C'] },
            ['/api/process-nodes/5/request-empty|PART-B'], { payload_code: 'PART-B' }],
        ['swap-mode line, an empty list and a primary part (the fallback)', { swap_mode: 'two_robot', payload_code: 'PART-C', allowed_payload_codes: [] },
            ['/api/process-nodes/5/request-empty|PART-C'], { payload_code: 'PART-C' }],
    ];
    for (const [what, claim, acts, body] of claimCases) {
        setView([claimTile(claim)]);
        resetDOM();
        ctx.openModal(5);
        eq(reqActs(), acts, 'claim tile, ' + what + ': the REQUEST EMPTY action');
        if (!acts.length) continue;
        eq(modalButtons().includes('REQUEST EMPTY'), true, 'claim tile, ' + what + ': labelled REQUEST EMPTY');
        await tapModal(acts[0]);
        eq(posts(), [{ method: 'POST', url: '/api/process-nodes/5/request-empty', body: Object.assign({}, body, { seen: [] }) }], 'claim tile, ' + what + ': the body');
    }

    // The answers, on the loader tile's PART-A card.
    const ASK = '/api/process-nodes/1/request-empty|PART-A';
    const answers = [
        ['refused (writeError 400)', { status: 400, body: { error: 'payload "PART-A" not in allowed list for node SMN_A1' } },
            [['error', 'payload "PART-A" not in allowed list for node SMN_A1']], true, 0],
        ['500 from a panic (Recoverer, empty body): a sentence, never an empty toast', { status: 500, raw: '' }, [['error', 'Server error (500)']], true, 0],
        ['fetch rejects: the lost-tap notice, and the board read again', 'reject',
            [['warning', 'That tap may not have gone through. Check the tile.']], true, 1],
        ['pending (writeAskPending 202)', { status: 202, body: { status: 'pending', pending: true, notice: 'Request sent' } },
            [['info', 'Request sent']], false, 1],
    ];
    for (const [what, answer, shown, stillOpen, loads] of answers) {
        setView([loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: NONE })]);
        resetDOM();
        const seen = toastEls();
        ctx.openModal(1);
        scripted = [answer];
        await tapModal(ASK);
        eq([posts().length, toastsSince(seen), document.getElementById('node-modal').classList.contains('active'), viewLoads],
            [1, shown, stillOpen, loads], 'REQUEST EMPTY ' + what + ': one post; what it shows; the modal ' +
            (stillOpen ? 'stays open' : 'closes') + '; ' + loads + ' board reload(s)');
    }
    // Inside the hold the same card posts nothing and says the notice again.
    resetDOM();
    const seen = toastEls();
    ctx.openModal(1);
    await tapModal(ASK);
    eq([posts(), toastsSince(seen)], [[], [['info', 'Request sent']]],
        'REQUEST EMPTY pending: the same card inside the hold posts nothing and says the notice');
    scripted = [];
}

// ── 20. The load modal's part buttons ──────────────────────────────────────
{
    // One part: one button, selected on open (its template drawn). Several: a
    // button per part in the order given, none selected, "Select a part
    // above" until one is tapped.
    const buttons = () => document.getElementById('load-bin-payload').children.map(b => b.textContent);
    const rowsText = () => document.getElementById('load-bin-rows').innerHTML.replace(/<[^>]*>/g, '');
    setView([loaderTile(1, 'SMN_A1', { parts: ['PART-A', 'PART-B'], bin: EMPTY })]);
    resetDOM();
    ctx.openLoadBin(1, ['PART-A'], SAW_NONE);
    await flush();
    eq([buttons(), rowsText().includes('Select a part above')], [['PART-A'], false],
        'load modal, one part: one button, selected on open');
    resetDOM();
    ctx.openLoadBin(1, ['PART-B', 'PART-A'], SAW_NONE);
    await flush();
    eq([buttons(), rowsText()], [['PART-B', 'PART-A'], 'Select a part above'],
        'load modal, two parts: a button each in the order given, none selected');
    resetDOM();
    ctx.openLoadBin(1, [], SAW_NONE);
    await flush();
    eq([buttons(), rowsText()], [[], 'Select a part above'], 'load modal, no parts: no button');
}

// ── 21. A line's tile, its panel and the line's switch ────────────────────
{
    // The node grid's line tiles beside a loader: what holds a line's two
    // keepers on the tile and in the panel its tap opens, each with its RESTART,
    // and the header's switch for the line. The words are the server's
    // (auto_reorder_chip and _note, keep_staged_chip and _note: domain.KeeperChip,
    // domain.KeeperHeld); the board draws them and spells no rule. Which status a
    // tile picks is operator-tile.test.js's.
    const lineTile = (id, core, o) => Object.assign({
        node: { id: id, process_id: 1, core_node_name: core, name: core },
        runtime: { remaining_uop_cached: 10, active_bin_id: 1 }, orders: [],
        active_claim: { id: id, core_node_name: core, role: 'consume', swap_mode: 'single_robot',
            payload_code: 'PART-A', uop_capacity: 20, reorder_point: 6, auto_reorder: true },
    }, o || {});
    const modalHTML = () => document.getElementById('node-modal-content').innerHTML;
    // rows is the panel's lines as drawn: [bold, why, then..., RESTART's url].
    const rows = () => modalHTML().split('<div class="os-panel-row').slice(1).map(r => {
        const said = (r.match(/<div class="os-panel-(?:bold|why)">[^<]*/g) || []).map(x => x.replace(/^[^>]*>/, ''));
        const url = /class="os-panel-restart" data-sends="1" data-action="restart:([^"]*)"/.exec(r);
        return (/^ os-panel-row--stop/.test(r) ? ['STOP'] : []).concat(said, url ? [url[1]] : []);
    });
    const panel = id => { resetDOM(); ctx.openModal(id); return rows(); };
    const LINE_NOTE = 'Switched off for the line by LINE-OPS at 13:24.';

    // The idle rule's hold at one position, the other held only by the line's
    // switch, the header reading off: the server sends the second no word for its
    // tile, since the header says it. Its panel says it all the same.
    const idle = lineTile(21, 'WLN_21', { auto_reorder_chip: 'off', auto_reorder_restart: true,
        auto_reorder_note: 'No parts counted for an hour. Reorder point 6.' });
    const switched = lineTile(22, 'WLN_22', { auto_reorder_note: LINE_NOTE + ' Reorder point 6.', keep_staged_note: LINE_NOTE });
    setView([idle, switched, loaderTile(23, 'SMN_H1')], { auto_reorder_switch: { on: false } });
    render();
    eq(headerButtons(), ['CHANGEOVER', 'LINE AUTO-REORDER: OFF', 'Instructions', 'REFRESH'], 'the line switched off: the header names the line\'s switch');
    eq([tileFill('WLN_21'), tileSays('WLN_21')], ['', ['*Auto-reorder off']], 'an idle off: amber words on a dark tile (changed: a chip over its name)');
    eq(tileSays('WLN_22'), [], 'the line switched off under a header that says off: nothing on the tile');
    eq(panel(21), [['Auto-reorder is off', 'No parts counted for an hour. Reorder point 6.', '/api/process-nodes/21/keepers/auto_reorder/restart']],
        'its panel: what, why, and RESTART beside it (changed: a paragraph, and the restart on the chip)');
    eq(panel(22), [['Auto-reorder and keep-staged are off', LINE_NOTE + ' Reorder point 6.']],
        'one switch stopped both: said once, and with no RESTART, which is the header\'s');
    render();
    await tap(headerButton('LINE AUTO-REORDER: OFF'));
    eq(overlayTexts()[0], 'Turn line auto-reorder on for LDR?', 'the switch\'s confirm names the line\'s');
    await tapOverlay('CANCEL');

    // The switch not on the board: the tile is the board's only word that the
    // line is switched off, so the server sends it one.
    setView([lineTile(22, 'WLN_22', { auto_reorder_chip: 'off', auto_reorder_note: LINE_NOTE })]);
    render();
    eq([headerButtons(), tileSays('WLN_22')], [['CHANGEOVER', 'Instructions', 'REFRESH'], ['*Auto-reorder off']],
        'the line switched off with no switch on the header: the tile says it');
    setView([idle], { auto_reorder_switch: { on: true } });
    render();
    eq(headerButtons(), ['CHANGEOVER', 'LINE AUTO-REORDER: ON', 'Instructions', 'REFRESH'], 'the line on: the header');

    // Both held at one position: the pair on the tile, a line and a RESTART each.
    setView([lineTile(25, 'WLN_25', { keep_staged_note: 'Stopped by Pat at 13:42.', keep_staged_chip: 'off', keep_staged_restart: true,
        auto_reorder_note: 'Until 13:52. An order failed. Reorder point 6.', auto_reorder_chip: 'paused', auto_reorder_restart: true })]);
    render();
    eq(tileSays('WLN_25'), ['*Auto-reorder paused', '*Keep-staged off'], 'both held: both on the tile');
    eq(panel(25), [['Auto-reorder is paused', 'Until 13:52. An order failed. Reorder point 6.', '/api/process-nodes/25/keepers/auto_reorder/restart'],
        ['Keep-staged is off', 'Stopped by Pat at 13:42.', '/api/process-nodes/25/keepers/keep_staged/restart']], 'each with its own RESTART');
    await tapModal('restart:/api/process-nodes/25/keepers/keep_staged/restart');
    eq([posts(), overlayButtons()], [[{ method: 'POST', url: '/api/process-nodes/25/keepers/keep_staged/restart', body: {} }], []],
        'RESTART posts to the keeper\'s restart, with nothing asked first: two taps from the board, as from the chip');

    // A bin only a person can move off the spot: which, where, why, and what to
    // do after, on the one red line. Its order waits for the spot, which is not
    // said again under the button.
    const stuck = 'Bin BIN-9 on SPOT-1 is locked. Move it by hand.';
    setView([lineTile(26, 'WLN_26', { spot_blocked: { bin: 'BIN-9', spot: 'SPOT-1', why: 'It is locked.' },
        orders: [order(601, 'queued', { order_type: 'complex', queue_code: 'waiting_for_outside', queue_reason: stuck })] })]);
    render();
    eq([tileFill('WLN_26'), tileSays('WLN_26')], ['stop', ['Move bin off spot']], 'a blocked spot: a red tile');
    eq(panel(26), [['STOP', 'Move bin BIN-9 off SPOT-1', 'It is locked.', 'Then record the move in Core.']],
        'its panel: which bin, which spot, why, and what to do after');
    eq(modalHTML().includes('os-action-why'), false, 'and the reason once, not under the button too');

    // The last press there, waiting for Core or refused: one line, in the
    // station's words, and no empty one under it.
    const LOAD = 'LOAD sent, waiting for Core since 10:42';
    setView([loaderTile(27, 'SMN_L7', { parts: ['PART-A'], bin: EMPTY, press: { text: LOAD } })]);
    eq([panel(27), modalHTML().includes('<div class="os-panel-why"></div>')], [[[LOAD]], false], 'a press waiting for Core: its panel');
    const ASKED = 'REQUEST EMPTY refused: every window is spoken for';
    setView([loaderTile(27, 'SMN_L7', { parts: ['PART-A'], bin: EMPTY, press: { text: LOAD }, request_press: { text: ASKED, refused: true } })]);
    eq(panel(27), [[LOAD], [ASKED]], 'and a request made there, on a line of its own');

    // Every other reason a line's tile can have, each its own line.
    const busy = lineTile(24, 'WLN_24', {
        supply_refused_for_me: { loader_node: 'SMN_A1', payload_code: 'PART-A', refused_by: 'Loader one', answered: true },
        keep_staged_note: 'Core must be updated.', keep_staged_chip: 'waiting', count_waits: 'The line is on WLN_25 and no bin has landed.',
        containment_flagged: true, release_press: { text: 'RELEASE refused: no', refused: true },
        send_back: { state: 'disabled', outside: 'OUT-1', outbound: 'DOCK' } });
    setView([busy]);
    render();
    eq(tileSays('WLN_24'), ['*No parts at loader', '*RELEASE refused: no'], 'many reasons: the most important on the tile (changed: four chips), and what became of a press');
    eq(panel(24), [['RELEASE refused: no'], ['Keep-staged is waiting', 'Core must be updated.'],
        ['No parts at loader', 'PART-A at SMN_A1, said by Loader one'], ['Parts are logged', 'The line is on WLN_25 and no bin has landed.'],
        ['Goes to quality hold', 'This part goes to the hold spot until it is released.']], 'and every one in the panel');
    eq([modalHTML().includes(' title='),
        modalHTML().includes('<div class="os-action-why">A swap or another delivery is on its way to this position or its outside</div>')],
        [false, true], 'a disabled SEND BACK: its reason under it');
    setView([lineTile(24, 'WLN_24', { send_back: { state: 'enabled', outside: 'OUT-1', outbound: 'DOCK' } })]);
    panel(24);
    eq(modalHTML().includes('os-action-why'), false, 'an enabled SEND BACK: no reason line');
    eq(modalHTML().includes('[REP]'), false, 'no [REP] on the panel');
}

// ── 22. The node grid's rows hold every tile (the HOP 4X2 fifth tile) ─────
{
    // The UX walk's 4X2 board at 1024x768: five tiles on a grid of two rows,
    // so the fifth fell into an implicit row the grid gave no height and drew
    // over itself. Columns follow the screen; rows hold the tiles.
    const tiles = n => Array.from({ length: n }, (_, i) => ({
        node: { id: 30 + i, process_id: 1, core_node_name: 'ALN_0' + (11 + i), name: 'ALN_0' + (11 + i) },
        runtime: { remaining_uop_cached: 10, active_bin_id: 1 }, orders: [],
        active_claim: { id: 40 + i, core_node_name: 'ALN_0' + (11 + i), role: 'consume', swap_mode: 'single_robot',
            payload_code: 'PART-A', uop_capacity: 20 },
    }));
    const shape = (n, w) => {
        ctx.window.innerWidth = w; ctx.window.innerHeight = Math.round(w * 0.75);
        setView(tiles(n));
        render();
        return grid.style.props['--os-cols'] + 'x' + grid.style.props['--os-rows'];
    };
    eq([shape(4, 1024), shape(5, 1024), shape(6, 1024)], ['2x2', '2x3', '2x3'],
        'a tablet: two columns, rows for the tiles (changed: two rows whatever the count)');
    eq([shape(6, 1366), shape(7, 1366)], ['3x2', '3x3'],
        'a 10-inch screen: three columns, rows for the tiles (changed: two rows whatever the count)');
    eq([shape(4, 1920), shape(9, 1920)], ['4x2', '4x3'], 'a large screen: four columns, rows for the tiles');
    ctx.window.innerWidth = 1280; delete ctx.window.innerHeight;
}

// ── 23. REPLACE PARTIAL: a home holding a partial of its own part ──────────
{
    // No card on the board. Show all's tile for the spot opens the node modal,
    // whose REPLACE PARTIAL opens the LOAD screen titled for the replace, the
    // count at the pack; CONFIRM LOAD posts the LOAD as any LOAD (the Edge
    // sends it to Core as a replace).
    const PARTIAL = Object.assign(FULL('PART-A', 12), { partial: true });
    setView([loaderTile(1, 'GRP.SMN_029', { dedicated: true, outbound: '', parts: ['PART-A'], bin: PARTIAL })],
        { serves: [row('CELL-1', 'PART-A', 30)] });
    render();
    const noReplaceCard = () => pcCards().every(k => !/replace/i.test(cardText(k).join(' ')));
    eq(noReplaceCard(), true, 'REPLACE PARTIAL: no card on the work view');
    await tap(showAllButton());
    eq(noReplaceCard(), true, 'REPLACE PARTIAL: no card under Show all');
    await tap(pcCards()[0]);
    eq(modalButtons().indexOf('REPLACE PARTIAL') >= 0, true, 'Show all: the modal of the spot offers REPLACE PARTIAL');
    await tapModal('replace-partial:PART-A');
    eq(loadOpens, [{ node: 1, codes: ['PART-A'], saw: SAW_FULL, opts: { replace: true } }],
        'REPLACE PARTIAL opens the load modal as a replace');
    await flush();
    eq([document.getElementById('load-bin-title').textContent, document.getElementById('load-bin-note').textContent,
        document.getElementById('load-bin-note').style.display],
    ['Replace partial · SMN_029', 'Partial off, full on, then CONFIRM LOAD', ''],
    'REPLACE PARTIAL: the title names the spot (its group dropped), one line says what to do');
    await confirmLoad();
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/load-bin', body: loadBody(SAW_FULL) }],
        'REPLACE PARTIAL: CONFIRM LOAD posts load-bin with the part and the count at the pack (24), as a LOAD');
    const toasts = toastsUp().map(toastWords);
    eq(toasts.slice(-1), ['Partial replaced'], 'REPLACE PARTIAL: the toast says the partial was replaced');
    await tap(showAllButton());

    // A plain LOAD afterwards: the screen is the LOAD's again.
    resetDOM();
    ctx.openLoadBin(1, ['PART-A'], SAW_NONE);
    await flush();
    eq([document.getElementById('load-bin-title').textContent, document.getElementById('load-bin-note').style.display],
        ['Load Bin', 'none'], 'a LOAD after a replace: titled Load Bin, no line');

    // A full of its part: no button.
    setView([loaderTile(1, 'GRP.SMN_029', { dedicated: true, outbound: '', parts: ['PART-A'], bin: FULL('PART-A', 12) })],
        { serves: [row('CELL-1', 'PART-A', 30)] });
    render();
    ctx.openModal(1);
    eq(modalButtons().indexOf('REPLACE PARTIAL'), -1, 'a full: no REPLACE PARTIAL in the node modal');
}

// ── 23b. What the panel of a loader's window says is in its bin ──────────────
{
    // The seat's count, where the bin is the seat's: the server gives it with what
    // the presses there left. A bin the seat does not have, as one the station was
    // not told of, is said as its row has it, which the tile draws: a LOAD that
    // waits is loaded there. Nothing is said where the row has no count.
    const head = (bin, seat) => {
        const t = loaderTile(1, 'GRP.SMN_029', { dedicated: true, outbound: '', parts: ['PART-A'], bin: bin,
            press: { text: 'LOAD sent, waiting for Core since 10:42' } });
        Object.assign(t.runtime, seat);
        setView([t], { serves: [row('CELL-1', 'PART-A', 30)] });
        render();
        ctx.openModal(1);
        const said = /<div class="modal-fill-text"[^>]*>([^<]*)</.exec(document.getElementById('node-modal-content').innerHTML);
        return said && said[1];
    };
    const LOADED = n => Object.assign(FULL('PART-A'), { partial: n < 24, uop_capacity: 24, display_uop: n });
    eq(head(LOADED(24), { active_bin_id: null }), 'LOADED (12 UoP · 24 parts)', 'a bin the seat does not have: its row\'s count');
    eq(head(LOADED(24), { active_bin_id: 60, remaining_uop_cached: 5 }), 'LOADED (12 UoP · 24 parts)', 'a seat that still has the bin before it: the row\'s count');
    eq(head(FULL('PART-A'), { active_bin_id: null }), null, 'a row with no count: nothing said');
    eq(head(EMPTY, { active_bin_id: null }), 'EMPTY', 'a bin with no part');
    eq(head(LOADED(24), { active_bin_id: 71, remaining_uop_cached: 9 }), 'LOADED (4 UoP · 9 parts)', 'the seat\'s bin: the seat\'s count');
    eq(head(LOADED(24), { active_bin_id: 71 }), 'EMPTY', 'the seat\'s bin at 0: EMPTY, whatever the row has');
    // Core does a LOAD behind another in its turn, so a wrong count is put right
    // while the first waits.
    head(LOADED(12), { active_bin_id: 71, remaining_uop_cached: 12 });
    eq(modalButtons().indexOf('REPLACE PARTIAL') >= 0, true, 'a partial whose LOAD waits: REPLACE PARTIAL');
}

// ── 24. Show all: a partial home that can bring a buffer partial home ──────
{
    // Show all draws the home in its Bring partials home card's words and the
    // section's colour, and its tap opens the node modal, which offers REPLACE
    // PARTIAL and BRING PARTIAL HOME. BRING PARTIAL HOME is the board card's
    // confirm, and it posts clear-loader-home.
    //
    // Scar: Show all drew the home as a plain spot, and its modal had no way
    // to bring the partial home.
    const PARTIAL = Object.assign(FULL('PART-A', 12), { partial: true });
    setView([loaderTile(1, 'SMN_029', { dedicated: true, outbound: '', parts: ['PART-A'], bin: PARTIAL,
        buffer: [{ node: 'SMN_B1', state: 'partial' }, { node: 'SMN_B2', state: 'open' }],
        buffer_partial: { node: 'LDR.SMN_B1' } })], { serves: [row('CELL-1', 'PART-A', 30)] });
    render();
    await tap(showAllButton());
    const tile = pcCards()[0];
    eq([tile.className, cardText(tile)],
        ['os-pc-card os-pc-card--amber os-pc-card--numbered', ['SMN_029', ' · partial', 'PART-A', 'Take the partial bin off · partial on SMN_B1 comes here']],
        'Show all: the partial home in its Bring partials home words, amber as its section');
    await tap(tile);
    eq(['REPLACE PARTIAL', 'BRING PARTIAL HOME'].map(b => modalButtons().indexOf(b) >= 0), [true, true],
        'its node modal offers REPLACE PARTIAL and BRING PARTIAL HOME');
    await tapModal('bring-home');
    eq([overlayTexts()[0], overlayButtons()], ['Partial bin off SMN_029?', ['BIN IS OFF · CONFIRM', 'CANCEL']],
        'BRING PARTIAL HOME: the board card\'s confirm, naming the home');
    await tapOverlay('BIN IS OFF · CONFIRM');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/clear-loader-home', body: SAW_FULL }],
        'BRING PARTIAL HOME: posts clear-loader-home for the home');
    requests = [];
    await tap(showAllButton());
}

// ── 25. A door the Edge would refuse until Core answers is drawn waiting ────
{
    // While the bins are not known, or the doors wait on Core (view.bins) and
    // the station has seen no bin at the window, the Edge refuses a LOAD with
    // "Core has not answered…" (engine BinsNotCurrent), so the load form every
    // LOAD card opens (here the No parts available card and the node modal's
    // demand card) draws CONFIRM LOAD as CORE HAS NOT ANSWERED. The next view
    // once Core answers lights it, the form still open (syncLoadDoor, from
    // operator.js renderAll). On a bin the station has seen the LOAD goes, for
    // Core to decide on. The bar's Request empty asks Core and is not gated on
    // it while the bins are known.
    const submit = () => document.getElementById('load-bin-submit');
    const door = () => [submit().textContent, submit().disabled];
    const closeForm = () => document.getElementById('load-bin-cancel').click();
    const bar = () => barButtons().map(b => [b.textContent, b.disabled]);
    const notYet = [
        ['bins not known', { known: false }, [['Request empty — could not look', true]]],
        ['Core not answering', { known: true, waiting: true }, [['Request empty', false]]],
    ];
    const idle = () => [loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: NONE })];
    for (const [said, bins, want] of notYet) {
        setView(idle(), { bins: bins });
        render();
        eq(bar(), want, 'Request empty, ' + said);
    }

    // The No parts available card: a refused part a cell runs.
    const refused = () => [loaderTile(2, 'SMN_L2', { parts: ['PART-A'], bin: EMPTY, dedicated: true,
        supply_refusals: { 'PART-A': { refused_at: new Date().toISOString() } } })];
    const cells = [row('CELL-M', 'PART-A', 300)];
    for (const [said, bins] of notYet) {
        setView(refused(), { serves: cells, bins: bins });
        render();
        const c = pcCard('PART-A');
        eq(c && c.classList.contains('os-pc-card--red'), true, 'No parts available, ' + said + ': the card is drawn');
        if (!c) continue;
        await tap(c);
        eq(loadOpens.slice(-1), [{ node: 2, codes: ['PART-A'], saw: SAW_EMPTY }], 'No parts available, ' + said + ': the card opens the load form');
        eq(door(), bins.known ? ['CONFIRM LOAD', false] : ['CORE HAS NOT ANSWERED', true],
            'No parts available, ' + said + ': CONFIRM LOAD is pressable on the bin last seen there, and says why where none is known');
        closeForm();
    }
    // The node modal's demand card, on a delivered empty.
    const delivered = () => [loaderTile(1, 'SMN_A1', { parts: ['PART-A'], bin: NONE,
        orders: [order(401, 'delivered', { payload_code: 'PART-A' })] })];
    for (const [said, bins] of notYet) {
        setView(delivered(), { bins: bins });
        resetDOM();
        ctx.openModal(1);
        await tapModal('demand-card:PART-A');
        eq(loadOpens.slice(-1), [{ node: 1, codes: ['PART-A'], saw: SAW_NONE }], 'demand card, ' + said + ': the card opens the load form');
        eq(door(), ['CORE HAS NOT ANSWERED', true], 'demand card, ' + said + ': CONFIRM LOAD is not pressable, and why');
        closeForm();
    }
    setView(delivered(), { bins: { known: true } });
    resetDOM();
    ctx.openModal(1);
    await tapModal('demand-card:PART-A');
    eq(door(), ['CONFIRM LOAD', false], 'demand card, bins known: CONFIRM LOAD is pressable');
    await confirmLoad();
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/load-bin', body: loadBody(SAW_NONE) }],
        'demand card, bins known: CONFIRM LOAD posts load-bin');

    // The No parts available card's form, opened before the bins are known:
    // Core answers.
    setView(refused(), { serves: cells, bins: { known: false } });
    render();
    await tap(pcCard('PART-A'));
    const before = door();
    setView(refused(), { serves: cells, bins: { known: true } });
    ctx.syncLoadDoor();
    eq([before, door()], [['CORE HAS NOT ANSWERED', true], ['CONFIRM LOAD', false]],
        'No parts available: Core answers and CONFIRM LOAD lights, the form still open');
    await confirmLoad();
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/2/load-bin', body: loadBody(SAW_EMPTY) }],
        'No parts available, bins known: CONFIRM LOAD posts load-bin');

    // Pressed while Core is silent: the form closes on what the LOAD waits for,
    // and never says the bin was loaded.
    const WAITS = 'LOAD sent, waiting for Core since 10:42';
    setView(refused(), { serves: cells, bins: { known: true, waiting: true } });
    render();
    await tap(pcCard('PART-A'));
    resetDOM();
    const seen = toastsUp();
    scripted = [{ status: 202, body: { status: 'pending', pending: true, kept: true, notice: WAITS } }];
    await confirmLoad();
    eq([posts().length, toastsUp().filter(n => seen.indexOf(n) < 0).map(toastWords), document.getElementById('load-bin-modal').classList.contains('active')],
        [1, [WAITS], false], 'CONFIRM LOAD while Core is silent: sent, and it says what it waits for');
}

// ── 26. PUSH EMPTY asks Core, so it does not wait on the bins copy ─────────
{
    // The Edge reads nothing of its bins copy for PUSH: Core looks at the bin
    // and answers. Changed: while the doors waited on Core the panel drew it
    // "PUSH EMPTY — CORE HAS NOT ANSWERED", not pressable. While the bins are
    // not known the board draws no window card, so no panel opens.
    const windows = (bins) => setView([
        loaderTile(1, 'ULN_A1', { role: 'consume', parts: ['PART-A', 'PART-B'], bin: NONE, operator: true }),
        loaderTile(2, 'ULN_A2', { role: 'consume', parts: ['PART-A', 'PART-B'], bin: EMPTY, operator: true }),
    ], { bins: bins });
    windows({ known: false });
    render();
    eq(winCard('ULN_A2'), null, 'PUSH EMPTY, bins not known: no window card opens its panel (as before)');
    windows({ known: true, waiting: true });
    render();
    await tap(winCard('ULN_A2'));
    await tapOverlay('PUSH EMPTY');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/2/push-bin', body: SAW_EMPTY }],
        'PUSH EMPTY, Core not answering: pressed, and Core is asked');
}

// ── 27. PUSH in the node modal, and on a station with other tiles beside it ──
{
    // A loader's full its window holds, or that nothing takes away, has its
    // PUSH where every node's acts are: the modal, one tap from the panel the
    // board's card opens.
    const full = FULL('PART-A');
    const seat = (bin, owed) => {
        const t = loaderTile(1, 'LDR_A1', { parts: ['PART-A'], bin: bin });
        t.loader.trip_owed = owed;
        return t;
    };
    const pressed = async (t) => {
        setView([t]);
        resetDOM();
        ctx.openModal(1);
        if (modalButtons().indexOf('PUSH') === -1) return null;
        await tapModal('push');
        await tapOverlay('PUSH · TOTE-1');
        return posts();
    };
    const sent = [{ method: 'POST', url: '/api/process-nodes/1/push-bin', body: SAW_FULL }];
    eq(await pressed(seat(full, true)), sent, 'the modal of a full nothing takes away: PUSH, the panel, push-bin with its bin');
    eq(await pressed(seat(Object.assign({ locked_at: new Date().toISOString() }, full), false)), sent, 'the modal of a full its window holds: the same');
    eq(await pressed(seat(full, false)), null, 'the modal of a full whose trip is out: no PUSH');

    // An unloader's window beside a press is a tile of the node grid: its tap
    // is the board card's (windowAct).
    const press = { node: { id: 9, process_id: 1, core_node_name: 'PLN_X1', name: 'PLN_X1' },
        runtime: { remaining_uop_cached: 10, active_bin_id: 1 }, orders: [],
        active_claim: { id: 4, core_node_name: 'PLN_X1', role: 'produce', swap_mode: 'single_robot',
            payload_code: 'PART-A', uop_capacity: 20 } };
    const beside = (bin, owed) => {
        const t = loaderTile(1, 'ULN_A1', { role: 'consume', parts: ['PART-A'], bin: bin });
        t.loader.trip_owed = owed;
        setView([t, press]);
        render();
    };
    beside(Object.assign(FULL('PART-A'), { bin_id: 72 }), false);
    await tap(slotTile('ULN_A1'));
    eq(overlayTexts()[0], 'Full pulled, empty filled?', 'an unloader beside a press, a full: the CLEAR panel');
    beside(EMPTY, true);
    await tap(slotTile('ULN_A1'));
    await tapOverlay('PUSH EMPTY');
    eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/push-bin', body: SAW_EMPTY }], 'an unloader beside a press, an empty: PUSH EMPTY');
    resetDOM();
    beside(NONE, false);
    await tap(slotTile('ULN_A1'));
    eq(document.getElementById('node-modal-content').innerHTML.includes('TAP TO REQUEST FULL'), true, 'an unloader beside a press, no bin: its panel, where a full is asked for');
}

// ── 28. A press names the bin its tile drew, whatever the tile draws by then ──
{
    // Each panel and form is opened on one bin; another bin, or the same bin
    // loaded again, stands there before its button is pressed, and the view and
    // the board have drawn it. The press names the one the person opened it on.
    const swapped = b => Object.assign({}, b, { bin_id: 200, epoch: 1 });
    const loadedAgain = b => Object.assign({}, b, { epoch: b.epoch + 1 });
    const loader = bin => loaderTile(1, 'WIN_1', { parts: ['PART-A'], uop: 12, bin: bin, orders: [order(601, 'delivered', { payload_code: 'PART-A' })] });
    const unloader = bin => loaderTile(1, 'WIN_1', { role: 'consume', parts: ['PART-A'], uop: 12, bin: bin });
    const owed = bin => { const t = loaderTile(1, 'WIN_1', { parts: ['PART-A'], bin: bin }); t.loader.trip_owed = true; return t; };
    const home = bin => loaderTile(1, 'WIN_1', { dedicated: true, outbound: '', parts: ['PART-A'], bin: bin,
        buffer_partial: { node: 'SMN_F1', uop: 3 } });
    const held = Object.assign(FULL('PART-A'), { held_since: '2026-10-29T10:00:00Z', held_for: 'CELL-1', held_uop: 5 });
    const card = async () => { await tap(pcCards()[0]); };
    const modal = action => async () => { ctx.openModal(1); await tapModal(action); };
    const counts = async () => {
        let keypad = null;
        const real = ctx.openKeypad;
        ctx.openKeypad = function (_node, _value, opts) { keypad = opts; };
        await tapOverlay('COUNT');
        ctx.openKeypad = real;
        // The keypad's own OK sends the count, not COUNT.
        return () => { census.fresh(); return keypad.onOk(0, 7); };
    };
    const cases = [
        ['LOAD', loader, EMPTY, card, confirmLoad, 'load-bin', { payload_code: 'PART-A', uop_count: 24 }],
        ['REPLACE PARTIAL', home, Object.assign(FULL('PART-A'), { partial: true }), modal('replace-partial:PART-A'), confirmLoad,
            'load-bin', { payload_code: 'PART-A', uop_count: 24 }],
        ['CLEAR', unloader, FULL('PART-A'), card, () => tapOverlay('CONFIRM SWAP'), 'clear-bin', { bin_type_code: 'TOTE-1' }],
        ['the modal\'s CLEAR BIN at an unloader', unloader, FULL('PART-A'), modal('CLEAR BIN'), () => tapOverlay('CONFIRM SWAP'),
            'clear-bin', { bin_type_code: 'TOTE-1' }],
        ['the modal\'s CLEAR BIN at a loader', loader, FULL('PART-A'), async () => { ctx.openModal(1); }, () => tapModal('CLEAR BIN'),
            'clear-bin', {}],
        ['PUSH EMPTY', unloader, EMPTY, card, () => tapOverlay('PUSH EMPTY'), 'push-bin', {}],
        ['PUSH AS', unloader, EMPTY, card, () => tapOverlay('PUSH AS TOTE-1'), 'clear-bin', { bin_type_code: 'TOTE-1' }],
        ['PUSH', owed, FULL('PART-A'), modal('push'), () => tapOverlay('PUSH · TOTE-1'), 'push-bin', {}],
        ['UNLOAD', unloader, held, card, () => tapOverlay('UNLOAD'), 'clear-bin', { unload: true }],
        ['COUNT', unloader, held, async () => { await card(); cases.ok = await counts(); }, () => cases.ok(), 'record-count', { actual_uop: 7 }],
        ['BRING PARTIAL HOME', home, FULL('PART-A'), modal('bring-home'), () => tapOverlay('BIN IS OFF · CONFIRM'), 'clear-loader-home', {}],
    ];
    for (const [name, tile, bin, open, press, door, body] of cases) {
        for (const [since, next] of [['another bin came', swapped], ['the same bin was loaded again', loadedAgain]]) {
            setView([tile(bin)], { serves: [row('CELL-1', 'PART-A', 4)] });
            render();
            await open();
            setView([tile(next(bin))], { serves: [row('CELL-1', 'PART-A', 4)] });
            ctx.renderGrid();
            await press();
            eq(posts(), [{ method: 'POST', url: '/api/process-nodes/1/' + door, body: Object.assign({}, body, sawOf(bin)) }],
                name + ', ' + since + ' since it was opened: it names the bin it was opened on');
        }
    }

    // A request at a loader names every tile of the loader as the screen drew it
    // when the button was drawn: another window's order counts as much as its own.
    const windows = (role, orders) => [11, 12].map(id => Object.assign(
        loaderTile(id, 'WIN_' + id, { role: id === 11 ? role : 'produce', parts: ['PART-A'], bin: NONE, operator: true }),
        { seen: { node_id: id, node: 'WIN_' + id, bin_id: 0, orders: orders } }));
    for (const [role, door] of [['produce', 'request-empty'], ['consume', 'request-full']]) {
        const url = '/api/process-nodes/11/' + door;
        for (const [name, open, press, extra] of [
            ['on the board\'s bar', async () => {}, btn => btn.click(), role === 'produce' ? {} : { payload_code: 'PART-A' }],
            ['on the panel\'s card', async () => ctx.openModal(11), () => tapModal(url + '|PART-A'), { payload_code: 'PART-A' }],
        ]) {
            setView(windows(role, []), { serves: [row('CELL-1', 'PART-A', 4)] });
            render();
            await open();
            const drew = barButtons()[0];
            setView(windows(role, [901]), { serves: [row('CELL-1', 'PART-A', 4)] });
            await press(drew);
            await flush();
            eq(posts(), [{ method: 'POST', url: url, body: Object.assign({}, extra, { seen: windows(role, []).map(t => t.seen) }) }],
                door + ' ' + name + ', an order came since it was drawn: it names the tiles as drawn');
        }
    }

    // A refused LOAD whose bin has gone: no retry could stand, so the form
    // closes on the tile as it now is. Refused with its bin still there, it
    // stays, to be put right and pressed again.
    const open = () => [document.getElementById('load-bin-modal').classList.contains('active'),
        document.getElementById('load-bin-submit').disabled];
    for (const [name, next, want] of [['its bin gone', swapped, [false]], ['its bin still there', b => b, [true, false]]]) {
        setView([loader(EMPTY)], { serves: [row('CELL-1', 'PART-A', 4)] });
        render();
        await card();
        ctx.setLoadView(async () => { setView([loader(next(EMPTY))]); });
        scripted = [{ status: 400, body: { error: 'load bin: the bin changed since you looked' } }];
        await confirmLoad();
        eq([toastsUp().map(toastWords).slice(-1), open().slice(0, want.length)], [['load bin: the bin changed since you looked'], want],
            'a refused LOAD, ' + name);
    }
    ctx.setLoadView(null);
}

eq(census.unmarked(), [], 'every button whose tap sent a request is marked data-sends');

if (failed) { console.error(passed + ' passed, ' + failed + ' FAILED'); process.exit(1); }
console.log('operator loader station: ' + passed + ' passed');
finished = true;
process.exit(0);
})().catch(function (err) { console.error(err && err.stack || err); process.exit(1); });
