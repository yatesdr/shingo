// The station's refresh: which events rebuild this station's view, how often,
// and what a build costs the screen.
//
// A case of TestJSUnits. The SHIPPING modules load whole, operator.js last,
// into one vm with a small fake DOM, a fake clock (every timer the station
// arms runs on it) and a fake event stream, as operator-safe-taps.test.js
// loads them. The view fetch is answered from `served`, held for `buildMs`
// of the fake clock when a test needs a build in flight.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', 'static', 'operator-station');

let passed = 0, failed = 0;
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
            remove() {
                const drop = Array.prototype.slice.call(arguments);
                self.className = self.className.split(/\s+/).filter(x => x && drop.indexOf(x) < 0).join(' ');
            },
            contains(c) { return self.className.split(/\s+/).indexOf(c) >= 0; },
            toggle(c, on) { if (on === undefined ? !this.contains(c) : on) this.add(c); else this.remove(c); },
        };
    }
    get style() { return this._style; }
    set style(v) { this._style.cssText = String(v); }
    get textContent() {
        if (this.children.length === 0) return this._text;
        return this._text + this.children.map(c => c.textContent).join('');
    }
    set textContent(v) { this._text = v == null ? '' : String(v); this._html = null; this.children = []; }
    get innerHTML() { return this._html != null ? this._html : this._text; }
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
    getAttribute(k) { return this.attrs[k]; }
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
        if (sel[0] === '.') return this.descendants().filter(n => n.classList.contains(sel.slice(1)));
        if (sel[0] === '#') return this.descendants().filter(n => n.id === sel.slice(1));
        return [];
    }
}

const byID = {};
const body = new FakeEl('body');
body.dataset.stationId = '7';
const document = {
    body: body,
    readyState: 'complete',
    getElementById(id) {
        const live = body.descendants().find(n => n.id === id);
        if (live) return live;
        if (/^os-/.test(id) && id !== 'os-postcutover-flag' && id !== 'os-alerts') {
            if (!byID[id]) { byID[id] = new FakeEl('div'); byID[id].id = id; }
            return byID[id];
        }
        if (id === 'node-modal' || id === 'node-modal-content' || /^load-bin|^keypad/.test(id)) {
            if (!byID[id]) { byID[id] = new FakeEl('div'); byID[id].id = id; }
            return byID[id];
        }
        return null;
    },
    createElement(tag) { return new FakeEl(tag); },
    createTextNode(t) { const n = new FakeEl('#text'); n._text = String(t); return n; },
    querySelector(sel) { return body.querySelector(sel); },
    querySelectorAll(sel) { return body.querySelectorAll(sel); },
    visibilityState: 'visible',
    listeners: {},
    addEventListener(ev, fn) { (this.listeners[ev] = this.listeners[ev] || []).push(fn); },
};
// becomeVisible: the screen comes back into view, as the browser says it.
function becomeVisible() {
    document.visibilityState = 'visible';
    (document.listeners.visibilitychange || []).forEach(fn => fn({}));
}

// ── the fake clock ───────────────────────────────────────────────────────────

let now = Date.UTC(2026, 9, 17, 12, 0, 0);
let timers = [];
let timerSeq = 0;
function fakeSetTimeout(fn, ms) {
    const t = { id: ++timerSeq, at: now + Math.max(0, ms || 0), fn: fn };
    timers.push(t);
    return t.id;
}
function fakeClearTimeout(id) { timers = timers.filter(t => t.id !== id); }
function fakeSetInterval(fn, ms) {
    const again = function () { tagInterval(fakeSetTimeout(again, ms)); fn(); };
    return tagInterval(fakeSetTimeout(again, ms));
}
function tagInterval(id) {
    timers.forEach(t => { if (t.id === id) t.interval = true; });
    return id;
}
// nextTick is when the next interval timer (the station's minute tick) fires.
function nextTick() {
    const t = timers.filter(x => x.interval).sort((a, b) => a.at - b.at)[0];
    return t ? t.at : null;
}
function flush() {
    let p = Promise.resolve();
    for (let i = 0; i < 6; i++) p = p.then(() => new Promise(r => setImmediate(r)));
    return p;
}
// advance runs every timer due in the next ms, in order, letting the promises
// each one starts settle before the next.
async function advance(ms) {
    const end = now + ms;
    await flush();
    for (;;) {
        timers.sort((a, b) => a.at - b.at || a.id - b.id);
        const t = timers[0];
        if (!t || t.at > end) break;
        timers.shift();
        now = t.at;
        t.fn();
        await flush();
    }
    now = end;
    await flush();
}
class FakeDate extends Date {
    constructor() {
        if (arguments.length === 0) super(now);
        else super(...arguments);
    }
    static now() { return now; }
}

// ── the network ──────────────────────────────────────────────────────────────

const VIEW_URL = '/api/operator-stations/7/view';
let served = null;        // the view the station's GET answers with
let buildMs = 0;          // how long a view GET takes, on the fake clock
let viewGets = [];        // the fake-clock time each view GET started
let requests = [];
// conditional: the server sends an ETag and answers a matching If-None-Match
// with 304, as /view does.
let conditional = true;
// cutoverFlag: what GET .../post-cutover-flag answers (null: not flagged);
// flagFails and postFails: the next answers fail.
let cutoverFlag = null;
let flagFails = 0;
let viewFails = 0;
let postFails = 0;
// netDown: while true nothing answers, as while the Edge restarts: every
// request is made and refused by the browser.
let netDown = false;
// refusals: the bodies the next POSTs are refused with (409), in order.
let refusals = [];
let notModified = 0;
function etagOf(text) {
    let h = 0;
    for (let i = 0; i < text.length; i++) h = (h * 31 + text.charCodeAt(i)) >>> 0;
    return 'W/"' + h.toString(16) + '"';
}
function response(status, text, headers) {
    const res = {
        ok: status >= 200 && status < 300, status: status,
        headers: { get(k) { return (headers || {})[String(k).toLowerCase()] || null; } },
        json: async () => JSON.parse(text),
        text: async () => text,
        clone() { return res; },
    };
    return res;
}
function fetchStub(url, opts) {
    opts = opts || {};
    const method = opts.method || 'GET';
    requests.push({ method: method, url: url, at: now, headers: opts.headers || {},
        body: opts.body === undefined ? undefined : JSON.parse(opts.body) });
    if (url === VIEW_URL) viewGets.push(now);
    if (netDown) return Promise.reject(new TypeError('Failed to fetch'));
    if (url === VIEW_URL) {
        if (viewFails > 0) { viewFails--; return Promise.resolve(response(502, 'bad gateway')); }
        const text = JSON.stringify(served);
        const etag = etagOf(text);
        const quoted = opts.headers && opts.headers['If-None-Match'];
        const res = conditional && quoted === etag ? response(304, '', { etag: etag })
            : response(200, text, conditional ? { etag: etag } : {});
        if (res.status === 304) notModified++;
        if (buildMs <= 0) return Promise.resolve(res);
        return new Promise(resolve => fakeSetTimeout(() => resolve(res), buildMs));
    }
    if (/post-cutover-flag$/.test(url)) {
        if (flagFails > 0) { flagFails--; return Promise.resolve(response(500, 'oops')); }
        return Promise.resolve(response(200, JSON.stringify(cutoverFlag ? { flagged: true, flag: cutoverFlag } : { flagged: false })));
    }
    if (method !== 'GET' && postFails > 0) { postFails--; return Promise.resolve(response(409, '{"error":"refused"}')); }
    if (method !== 'GET' && refusals.length) return Promise.resolve(response(409, JSON.stringify(refusals.shift())));
    return Promise.resolve(response(200, '{}'));
}
function posts() { return requests.filter(r => r.method !== 'GET').map(r => r.url); }

// ── the event stream ─────────────────────────────────────────────────────────
//
// A fake EventSource: every stream the station opens is kept; fire() delivers
// an event on the newest open one, as the Edge's /events would.

const streams = [];
class FakeEventSource {
    constructor(url) {
        this.url = url;
        this.listeners = {};
        this.closed = false;
        this.onerror = null;
        streams.push(this);
    }
    addEventListener(type, fn) { (this.listeners[type] = this.listeners[type] || []).push(fn); }
    close() { this.closed = true; }
    emit(type, data, id) {
        (this.listeners[type] || []).forEach(fn => fn({ type: type, data: JSON.stringify(data), lastEventId: id || '' }));
    }
    fail() { if (this.onerror) this.onerror(); }
}
function openStream() { return streams.filter(s => !s.closed).slice(-1)[0] || null; }
function fire(type, data) {
    const s = openStream();
    if (s) s.emit(type, data);
}
let reloads = 0;

// ── load the shipping modules ────────────────────────────────────────────────

// The tab's sessionStorage, and what the page listens for on its window
// (pagehide: leavePage). A page load that lost a tap left LOST_KEY behind.
const LOST_KEY = 'os-lost-tap:7';
const stored = new Map([[LOST_KEY, '1']]);
const winListeners = {};
function leavePage() { (winListeners.pagehide || []).forEach(fn => fn({})); }

let composerOpens = 0;
let composerTarget = null;
const ctx = vm.createContext({
    console, JSON, Math, Number, Array, Object, String, Promise, Error, RegExp, Map, Set,
    parseInt, isNaN, encodeURIComponent, decodeURIComponent, AbortController,
    Date: FakeDate,
    setTimeout: fakeSetTimeout,
    clearTimeout: fakeClearTimeout,
    setInterval: fakeSetInterval,
    document: document,
    window: {
        innerWidth: 1280, innerHeight: 800,
        addEventListener(ev, fn) { (winListeners[ev] = winListeners[ev] || []).push(fn); },
    },
    sessionStorage: {
        getItem: (k) => (stored.has(k) ? stored.get(k) : null),
        setItem: (k, v) => { stored.set(k, String(v)); },
        removeItem: (k) => { stored.delete(k); },
    },
    EventSource: FakeEventSource,
    location: { reload() { reloads++; } },
    fetch: fetchStub,
    serverNow: () => now,
    formatClock: (iso) => String(iso),
    mountFlowPanel() {}, openFlowPanel() {}, syncFlowPanel() {},
    ensureComposer: async () => ({ openPicker(v, target) { composerOpens++; composerTarget = target; } }),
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
    const fns = [];
    src.replace(/^(?:async\s+)?function\s+(\w+)/gm, function (_, n) { fns.push(n); return _; });
    const wrapped = '(function () {\n' + src + '\nreturn { exported: {' +
        exported.map(n => n + ': ' + n).join(', ') + '}, fns: {' +
        fns.map(n => n + ': ' + n).join(', ') + '} };\n})()';
    const out = vm.runInContext(wrapped, ctx, { filename: name });
    Object.assign(ctx, out.exported);
    return out.fns;
}

// ── the station's view ───────────────────────────────────────────────────────

// A press station: process 1, two tiles (process nodes 1 and 2), an order 501
// on tile 1, and a served row of another process (process 2, process node 30).
function pressView() {
    return {
        station: { id: 7, name: 'Press station', health_status: 'online' },
        process: { id: 1, name: 'PRESS-1', active_style_id: 11, target_style_id: 11 },
        current_style: { id: 11, name: 'STYLE-1' },
        nodes: [1, 2].map(id => ({
            node: { id: id, process_id: 1, core_node_name: 'PLN_' + id, name: 'PLN_' + id },
            runtime: { remaining_uop_cached: 5, active_bin_id: 1 },
            active_claim: { id: 40 + id, core_node_name: 'PLN_' + id, role: 'consume', swap_mode: 'single_robot',
                payload_code: 'PART-A', uop_capacity: 20 },
            orders: id === 1 ? [{ id: 501, uuid: 'u-501', order_type: 'retrieve', status: 'in_transit',
                payload_code: 'PART-A', delivery_node: 'PLN_1', created_at: '2026-10-17T11:00:00Z' }] : [],
            bin_state: { occupied: true, payload_code: 'PART-A', stocked: true, bin_label: 'BIN-' + id },
        })),
        serves: [{ cell: 'PRESS-2', part: 'PART-A', role: 'consume', carriers: ['TOTE-1'], rides: ['TOTE-1'], have_uop: 4, capacity_uop: 10,
            incoming: false, node: 'PLN_30', process_id: 2, process_node_id: 30, reorder_uop: 0, waiting: false }],
        bins: { known: true },
    };
}

served = pressView();
// The shared files the station imports (clock.js, bus.js here, esc.js below;
// TestStationBoot_SharedFiles holds the list), first, so a station module's
// own export of a name wins as its import does in the page; the fake clock's
// server time stays the station's clock. Nothing else from shared/ is loaded,
// so a station module that leaned on a name only another shared file defines
// fails here as it would on the kiosk.
['../../../../shared/clock.js', '../../../../shared/bus.js'].forEach(loadModule);
ctx.serverNow = () => now;
ctx.formatClock = (iso) => String(iso);
// The notice, real, in a scope of its own (lend-notice.js): this vm's one
// scope would hand notice.js the station's own el (operator-util.js) in place
// of dom.js's. The station's toasts are drawn by it, on the fake clock. Its two
// lost-connection calls are recorded instead: the banner itself is held by
// shared/testdata/components/notice.test.js.
require('./lend-notice.js')(ctx);
const bannerCalls = [];
ctx.showLostConnectionBanner = (server, lastFrameAt, words) => {
    bannerCalls.push('show ' + server + ' ' + lastFrameAt + (words ? ' ' + words : ''));
};
ctx.clearLostConnectionBanner = () => { bannerCalls.push('clear'); };
// FNS keeps each station module's top-level functions, for a panel a test
// opens directly.
const FNS = {};
['../../../../shared/esc.js', '../../../../shared/count.js', '../../../../shared/count-words.js', 'order-status.js', 'operator-util.js', 'operator-state.js', 'operator-window-state.js',
    'operator-board-model.js', 'operator-board.js', 'operator-supply-refusal.js', 'operator-load-bin.js',
    'operator-release.js', 'operator-tile.js', 'operator-modal.js', 'operator-render.js', 'operator-robot-panel.js',
].forEach(function (name) { FNS[name] = loadModule(name); });
ctx.openInstructions = function () {};
ctx.wireInstructions = function () {};
const OP = loadModule('operator.js');
// The toasts up, oldest first, as the notice's stack holds them (none before
// the first toast makes it), and clearToasts takes the notice's region off the
// page, so the next toast starts a new one.
function toastsUp() {
    const stack = document.querySelector('.notice-stack');
    return stack ? stack.children.filter(t => !t.removed) : [];
}
function toastTexts() { return toastsUp().map(c => c.textContent); }
function clearToasts() {
    const root = document.querySelector('.notice-root');
    if (root) root.remove();
}

// gets counts the view GETs over the next ms of the fake clock.
async function getsOver(ms) {
    const before = viewGets.length;
    await advance(ms);
    return viewGets.length - before;
}
// keepAlive is the server's heartbeat with no seq: it feeds the station's
// stream watchdog and says nothing about lost frames.
function keepAlive() { fire('heartbeat', {}); }
// idle advances ms of a quiet board whose stream is healthy: a heartbeat every
// 30 s, as the Edge sends them.
async function idle(ms) {
    const end = now + ms;
    while (now + 30000 <= end) { await advance(30000); keepAlive(); }
    await advance(end - now);
}
// settle hands the station the view in `served` (the nudge every station takes
// after a write), lets every timer run out, and clears the counters.
async function settle() {
    keepAlive();
    fire('material-refresh', { action: 'nudge' });
    await advance(5000);
    viewGets = []; requests = []; clearToasts();
}

// ═════════════════════════════════════════════════════════════════════════════
(async function main() {

// The page loaded with the last page's lost tap still unread (stored, above).
eq([toastTexts().map(t => t.replace('×', '')), stored.has(LOST_KEY)],
    [['That tap may not have gone through. Check the tile.'], false],
    'a tap lost before the reload is said again after it, and once');
await settle();
eq(streams.length, 1, 'the station opens one event stream');
eq(['order-update', 'bins', 'supply-refusal', 'sourcing', 'containment', 'material-refresh', 'core-nodes']
    .every(t => (openStream().listeners[t] || []).length === 1), true,
    'every type the station takes is on that one stream, Core\'s node list and the nudge included');
{
    const q = openStream().url.split('?')[1] || '';
    const params = {};
    q.split('&').forEach(kv => { const p = kv.split('='); params[p[0]] = decodeURIComponent(p[1] || ''); });
    eq(params.station, '7', 'the stream names its station (the Edge marks the screen online on its connect and heartbeat)');
    eq(params.topics.split(',').indexOf('core-nodes') >= 0 && params.topics.split(',').indexOf('heartbeat') < 0, true,
        'the stream asks for the types it takes, and none of the stream\'s own frames');
    // The first connect fetches too (a bug fixed: only a reconnect did, so what
    // changed between the page's first fetch and the stream's connect was
    // announced to nobody).
    viewGets = [];
    openStream().emit('connected', { build: 'build-A', seq: 0 });
    eq(await getsOver(600), 1, 'the stream\'s first connect fetches the view');
    await settle();
}

// ── which events rebuild this station ────────────────────────────────────────
// Each case: an event, then whether the station fetches its view within the
// debounce (one build) or not at all. It draws process 1, process nodes 1 and
// 2 (PLN_1, PLN_2), order 501 on PLN_1, and a served row of process 2 at
// process node 30.
{
    const cases = [
        ['order-update', { order_id: 9, process_node_id: 1 }, 1, 'an order at one of its tiles'],
        ['order-update', { order_id: 9, process_node_id: 30 }, 1, 'an order at a served row\'s process node'],
        ['order-update', { order_id: 501, process_node_id: 1 }, 1, 'an order on one of its tiles'],
        ['order-update', { order_id: 9, process_node_id: 77 }, 0, 'an order at another station\'s node'],
        ['order-update', { order_id: 9 }, 1, 'an order naming no process node (every station)'],
        ['counter-update', { process_id: 1, delta: 1 }, 1, 'a count of its process'],
        ['counter-update', { process_id: 2, delta: 1 }, 1, 'a count of a served cell\'s process'],
        ['counter-update', { process_id: 9, delta: 1 }, 0, 'a count of another process'],
        ['counter-update', { process_node_id: 2, core_node_name: 'PLN_2' }, 1, 'an adjustment at one of its tiles'],
        ['counter-update', { process_node_id: 88, core_node_name: 'X' }, 0, 'an adjustment at another node'],
        ['changeover-update', { action: 'release', process_id: 1 }, 1, 'its own process\'s changeover'],
        ['changeover-update', { action: 'release', process_id: 2 }, 1, 'a served cell\'s changeover'],
        ['changeover-update', { action: 'release', process_id: 9 }, 0, 'another process\'s changeover'],
        ['changeover-verify-mismatch', { process_id: 1 }, 1, 'a part-id flag on its process'],
        ['changeover-verify-mismatch', { process_id: 9 }, 0, 'a part-id flag on another process'],
        ['order-failed', { order_id: 501, reason: 'x' }, 1, 'a failed order on one of its tiles'],
        ['order-failed', { order_id: 9, reason: 'x' }, 0, 'another station\'s failed order'],
        ['order-cancelled', { order_id: 501, reason: 'x' }, 1, 'a Core-cancelled order on one of its tiles'],
        ['order-cancelled', { order_id: 9, reason: 'x' }, 0, 'another station\'s Core-cancelled order'],
        ['order-faulted', { order_id: 501, reason: 'x' }, 1, 'a faulted order on one of its tiles'],
        ['order-faulted', { order_id: 9, reason: 'x' }, 0, 'another station\'s faulted order'],
        ['bins', { nodes: ['PLN_1'], groups: [] }, 1, 'bins at one of its tiles'],
        ['bins', { nodes: ['OTHER'], groups: [] }, 0, 'bins elsewhere'],
        ['material-refresh', { action: 'nudge' }, 1, 'the nudge after a write (every station)'],
        ['core-nodes', { nodes: [] }, 1, 'Core\'s node list applied (every station)'],
        ['containment', { digest: 'd2' }, 1, 'the containment copy changed (every station)'],
        ['supply-refusal', { loader_node: 'PLN_1', payload_code: 'PART-X' }, 1, 'a refusal at one of its nodes'],
        ['supply-refusal', { loader_node: 'SMN_X', payload_code: 'PART-A' }, 1, 'a refusal of a part an order on its tiles is for'],
        ['supply-refusal', { loader_node: 'SMN_X', payload_code: 'PART-X' }, 0, 'a refusal elsewhere'],
        ['supply-refusal', { loader_node: '', payload_code: '' }, 1, 'the refusal snapshot from Core (every station)'],
        ['sourcing', { processes: ['PRESS-1'] }, 1, 'a sourcing report for its process'],
        ['sourcing', { processes: ['PRESS-2'] }, 1, 'a sourcing report for a served cell'],
        ['sourcing', { processes: ['PRESS-9'] }, 0, 'a sourcing report for another process'],
        ['sourcing', { processes: [] }, 1, 'a sourcing snapshot naming nothing (every station)'],
    ];
    for (const c of cases) {
        await settle();
        fire(c[0], c[1]);
        eq(await getsOver(600), c[2], c[0] + ', ' + c[3] + ': view fetches');
    }
    // A board that does not know its bins (no copy held yet) takes every bins
    // event, naming its nodes or not: the first snapshot is what it waits for.
    served.bins = { known: false };
    await settle();
    fire('material-refresh', { action: 'nudge' });
    eq(await getsOver(600), 1, 'the nudge fetches the view whose bins are not known');
    await settle();
    fire('bins', { nodes: ['OTHER'], groups: [] });
    eq(await getsOver(600), 1, 'bins elsewhere, on a board that does not know its bins: view fetches');
    served.bins = { known: true };
    await settle();
    fire('material-refresh', { action: 'nudge' });
    eq(await getsOver(600), 1, 'the nudge fetches the view whose bins are known again');
    // The toasts follow the same rule.
    await settle();
    fire('order-failed', { order_id: 9, reason: 'no robot' });
    await advance(600);
    eq(toastTexts(), [], 'order-failed for another station\'s order: no toast here');
    await settle();
    fire('order-failed', { order_id: 501, order_type: 'retrieve', reason: 'no robot' });
    await advance(600);
    eq(toastTexts().length, 1, 'order-failed for its own order: the toast');
    // A cancel Core made (RDS stopped the swap) is toasted with Core's reason
    // verbatim, the fleet's code and node name intact.
    await settle();
    fire('order-cancelled', { order_id: 9, order_type: 'complex', reason: 'fleet order stopped' });
    await advance(600);
    eq(toastTexts(), [], 'order-cancelled for another station\'s order: no toast here');
    await settle();
    fire('order-cancelled', { order_id: 501, order_type: 'complex',
        reason: 'fleet order stopped — RDS error 60009: Cannot find path to new block target [PLN_05]' });
    await advance(600);
    eq(toastTexts(), ['Complex cancelled: fleet order stopped — RDS error 60009: Cannot find path to new block target [PLN_05] (#501)×'],
        'order-cancelled for its own order: a sticky toast with Core\'s reason');
    // A failure carrying RDS's raw HTTP envelope keeps the code, which is what
    // RDS is searched by (friendlyOrderError).
    await settle();
    fire('order-failed', { order_id: 501, order_type: 'retrieve',
        reason: 'rds HTTP 400: {"code":60009,"msg":"Cannot find path to [SMN_011]"}' });
    await advance(600);
    eq(toastTexts(), ['retrieve: RDS error 60009: Cannot find path to [SMN_011] (#501)×'],
        'order-failed with an RDS envelope: the code and message, not the raw JSON');
    await settle();
}
{
    // A loader board: a bins event naming a buffer spot it draws, or its
    // empties group; and on a board that draws empties, any bins event (the
    // group's members are not on the glass).
    const loader = pressView();
    loader.nodes[0].loader = { role: 'produce', layout: 'dedicated_positions', replenishment: 'operator',
        outbound_dest: '', parts: [{ code: 'PART-A' }], leaves_bare: false, pulled_directly: false,
        buffer: [{ node: 'LDR.SMN_F1', state: 'partial' }] };
    served = loader;
    await settle();
    fire('bins', { nodes: ['LDR.SMN_F1'], groups: [] });
    eq(await getsOver(600), 1, 'bins at one of its buffer spots: view fetches');
    const unloader = pressView();
    unloader.empties = { group: 'EMPTY-GRP', rows: [] };
    served = unloader;
    await settle();
    fire('bins', { nodes: [], groups: ['EMPTY-GRP'] });
    eq(await getsOver(600), 1, 'bins naming its empties group: view fetches');
    await settle();
    fire('bins', { nodes: ['EMPTY-GRP.SMN_E4'], groups: [] });
    eq(await getsOver(600), 1, 'bins at a node a board with empties may draw: view fetches');
    served = pressView();
    await settle();
}

// ── the debounce is a cap ────────────────────────────────────────────────────
{
    // A build that takes 400 ms, and an event this station draws every 100 ms
    // for three seconds: event-driven builds start at least 500 ms apart (a
    // bug fixed: an event landing mid-build re-armed at 0 ms, back to back).
    await settle();
    buildMs = 400;
    for (let i = 0; i < 30; i++) {
        fire('order-update', { order_id: 9, process_node_id: 1 });
        await advance(100);
    }
    await advance(1000);
    const gaps = [];
    for (let i = 1; i < viewGets.length; i++) gaps.push(viewGets[i] - viewGets[i - 1]);
    eq(gaps.length >= 4, true, 'steady events still rebuild the board (' + viewGets.length + ' builds)');
    eq(gaps.filter(g => g < 500), [], 'event-driven builds start at least 500 ms apart');

    // A tap's own refresh is not delayed: postAction's loadView starts a build
    // at once on a quiet board.
    buildMs = 0;
    await settle();
    await ctx.postAction('/api/process-nodes/1/clear-bin', {}, OP.loadView);
    eq(viewGets.length, 1, 'a tap\'s refresh starts its build at once');
    eq(viewGets[0] - requests[0].at, 0, 'with no wait after the POST answers');
    await settle();
}

// ── an idle board makes no request ───────────────────────────────────────────
{
    // No timer fetches the view: an hour of a quiet board with a healthy
    // stream (a heartbeat every 30 s) is no request at all.
    const grid = document.getElementById('os-grid');
    served = pressView();
    await settle();
    await idle(3600 * 1000);
    eq([viewGets.length, requests.length], [0, 0], 'an idle hour: no view fetch and no request of any kind');
    eq(streams.filter(s => !s.closed).length, 1, 'and the stream stayed up through it (the watchdog fed by heartbeats)');
    const drawn = grid.children[0];

    // A nudge after a write fetches once, quoting the ETag of the view held;
    // the unchanged view answers 304 and the board draws nothing.
    notModified = 0;
    fire('material-refresh', { action: 'nudge' });
    eq(await getsOver(600), 1, 'a nudge fetches the view once');
    const quoted = requests.filter(r => r.url === VIEW_URL).map(r => !!(r.headers && r.headers['If-None-Match']));
    eq([quoted.every(Boolean), notModified], [true, 1], 'quoting its ETag, answered 304');
    eq(grid.children[0] === drawn, true, 'a 304 draws nothing: the tiles on the glass are the same nodes');

    // The time-relative words move on the minute tick, which fetches nothing.
    const eta = pressView();
    eta.nodes[1].bin_state = { occupied: false };
    eta.nodes[1].orders = [{ id: 502, uuid: 'u-502', order_type: 'retrieve', status: 'in_transit', payload_code: 'PART-A',
        delivery_node: 'PLN_2', eta: new Date(now + 5 * 60000 + 20000).toISOString(), created_at: '2026-10-17T11:00:00Z' }];
    served = eta;
    fire('order-update', { order_id: 502, process_node_id: 2 });
    await advance(600);
    const said = () => grid.children[1].descendants().filter(n => n.classList.contains('os-node-say')).map(n => n.textContent);
    eq(said(), ['Bin in 5 min'], 'the arrival on the tile as the view arrives');
    const before = viewGets.length;
    // Past the second minute tick from here: the tile says what it says at
    // that tick.
    const tick = nextTick() + 60000;
    await idle(tick - now + 10);
    const left = Math.round((Date.parse(eta.nodes[1].orders[0].eta) - tick) / 60000);
    eq(said(), ['Bin in ' + left + ' min'], 'two minute ticks on, the tick has redrawn it from the held view');
    eq(viewGets.length - before, 0, 'and fetched nothing in those two minutes');
    served = pressView();
    await settle();
}

// ── a lost frame, a silent stream, a hidden screen ───────────────────────────
{
    served = pressView();
    await settle();
    // The stream's numbers: frames up to 20 seen; a heartbeat at 20 is no gap.
    openStream().emit('order-update', { order_id: 9, process_node_id: 77 }, '20');
    openStream().emit('heartbeat', { seq: 20 });
    eq(await getsOver(600), 0, 'a heartbeat at the last frame seen fetches nothing');
    // A heartbeat ahead of the last frame seen: one frame never arrived.
    openStream().emit('heartbeat', { seq: 22 });
    eq(await getsOver(600), 1, 'a heartbeat ahead of the last frame seen fetches the view');
    openStream().emit('heartbeat', { seq: 22 });
    eq(await getsOver(600), 0, 'once');

    // No frame for 75 s: the stream is dead though no error fired. The sign
    // says so, the bus reopens it, and the connect fetches.
    await settle();
    const header = document.getElementById('os-header-actions');
    const dot = () => {
        const d = header.descendants().find(n => n.classList.contains('os-health-badge'));
        return d ? d.className.replace('os-health-badge', '').trim() : null;
    };
    const silent = openStream();
    keepAlive();
    await advance(74000);
    eq([silent.closed, dot()], [false, 'online'], 'a stream silent for 74 s is still taken as live');
    await advance(1000);
    eq([silent.closed, dot()], [true, 'offline'], 'silent for 75 s: closed, and the dot offline');
    await advance(1000);
    const reopened = openStream();
    eq(!!reopened && reopened !== silent, true, 'the bus reopens it');
    reopened.emit('connected', { build: 'build-A', seq: 30 });
    eq(await getsOver(600), 1, 'and the connect fetches the view');
    eq(dot(), 'online', 'the dot back online');

    // A screen that comes back into view fetches.
    await settle();
    becomeVisible();
    eq(await getsOver(600), 1, 'becoming visible fetches the view');
    await settle();
}

// ── the event stream: reconnect, the connected reset, the reload ─────────────
{
    await settle();
    const first = openStream();
    eq(!!first && /^\/events/.test(first.url), true, 'the stream is /events');
    first.emit('connected', { build: 'build-A' });
    eq(await getsOver(600), 1, 'every connect fetches the view, the first included');
    // A dropped stream reconnects after 1 s, then 2 s, doubling to 10 s.
    const opened = () => streams.length;
    let n = opened();
    first.fail();
    eq(first.closed, true, 'a failed stream is closed');
    await advance(999);
    eq(opened(), n, 'no reconnect before 1 s');
    await advance(1);
    eq(opened(), n + 1, 'reconnected at 1 s');
    n = opened();
    openStream().fail();
    await advance(1999);
    eq(opened(), n, 'the second try waits longer');
    await advance(1);
    eq(opened(), n + 1, 'reconnected at 2 s');
    // The connected reset: once connected, the next drop is back to 1 s.
    openStream().emit('connected', { build: 'build-A' });
    n = opened();
    openStream().fail();
    await advance(1000);
    eq(opened(), n + 1, 'after a connected event the next reconnect is at 1 s again');
    eq(reloads, 0, 'the same build: no reload');
    // A new build: the kiosk reloads.
    openStream().emit('connected', { build: 'build-B' });
    eq(reloads, 1, 'a connected event naming a new build reloads the page');
    reloads = 0;
    // A heartbeat naming a new build reloads too (a proxy can hold the stream
    // open through a restart).
    openStream().emit('heartbeat', { build: 'build-C' });
    eq(reloads, 1, 'a heartbeat naming a new build reloads the page');
    reloads = 0;
    // A reconnect rebuilds the view: what was announced while the stream was
    // down is drawn now.
    await settle();
    openStream().fail();
    await advance(1000);
    openStream().emit('connected', { build: 'build-B' });
    eq(await getsOver(600), 1, 'a reconnect rebuilds the view');
    await settle();
}

// ── the event stream: the backoff's cap, the URL it reopens, the banners ─────
// The station's settings of shared/bus.js (operator.js: setSSEReloadOnBuild,
// setSSEQuery, setSSEWatchdog). It shows notice.js's lost-connection banner
// from a drop to the next connect, with the time of the stream's last frame,
// and no new-build banner: it reloads.
{
    await settle();
    reloads = 0;
    const lastFrameAt = now;
    keepAlive();
    await advance(5000);
    bannerCalls.length = 0;
    const url = openStream().url;
    // A stream that keeps failing with no connect between: the wait doubles
    // from 1 s and stops at 10 s.
    const waits = [];
    for (let i = 0; i < 6; i++) {
        const before = streams.length;
        openStream().fail();
        let waited = 0;
        while (streams.length === before && waited < 20000) { await advance(500); waited += 500; }
        waits.push(waited);
    }
    eq(waits, [1000, 2000, 4000, 8000, 10000, 10000], 'a stream that keeps failing reconnects after 1, 2, 4, 8 s, then every 10 s');
    eq(openStream().url, url, 'every reconnect reopens the same URL: the station and the types it takes');
    eq(streams.filter(s => !s.closed).length, 1, 'and holds one stream open');
    // The view answers all through, so only the stream is broken: from the
    // drop to that first answer the banner has the Edge restarting.
    eq(bannerCalls, ['show edge ' + lastFrameAt + ' Station restarting'].concat(Array(6).fill('show edge ' + lastFrameAt)),
        'every drop, each failed reconnect included, puts up the lost-connection banner with the last frame\'s time');
    // The build the station first saw stays the one it compares against: every
    // frame naming another build reloads again, a frame naming the first does
    // not.
    openStream().emit('connected', { build: 'build-A' });
    eq(reloads, 0, 'a connect naming the first build seen: no reload');
    eq(bannerCalls.slice(7), ['clear'], 'the connect takes the lost-connection banner down');
    openStream().emit('connected', { build: 'build-B' });
    openStream().emit('heartbeat', { build: 'build-B' });
    eq(reloads, 2, 'every frame naming another build reloads, the second as well as the first');
    eq([bannerCalls.filter(c => c !== 'clear').length, /showNewBuildBanner/.test(fs.readFileSync(path.join(SRC_DIR, 'operator.js'), 'utf8'))], [7, false],
        'a new build puts up no banner on the station (it names no new-build banner): it reloads');
    reloads = 0;
    await settle();
}

// ── the Edge away ────────────────────────────────────────────────────────────
// While the Edge restarts nothing answers the stream or the view: the page says
// "Station restarting" and greys what sends (body os-edge-away, operator.css).
// It learns so from the bus's own drops, each looking at the view once.
{
    const header = document.getElementById('os-header-actions');
    const sign = () => header.descendants().find(n => n.classList.contains('os-stale-sign')).textContent;
    const away = () => body.classList.contains('os-edge-away');
    // failedRetry waits out the bus's next reconnect, then fails it.
    const failedRetry = async () => {
        const before = streams.length;
        while (streams.length === before) await advance(500);
        openStream().fail();
        await advance(10);
    };
    served = pressView();
    await settle();
    reloads = 0;
    eq([away(), sign()], [false, 'Live'], 'the Edge answering: nothing greyed');

    netDown = true;
    bannerCalls.length = 0;
    const lastFrameAt = ctx.sseStatus().lastFrameAt;
    openStream().fail();
    eq(away(), true, 'the stream drops: greyed at once, before any answer');
    await advance(10);
    eq([away(), /^Station restarting · data from \d{4}-/.test(sign())], [true, true],
        'and the view does not answer: "Station restarting · data from <time>" (' + sign() + ')');
    for (let i = 0; i < 4; i++) await failedRetry();
    eq([away(), viewGets.length], [true, 5], 'five drops, one look at the view each: nothing else asks');
    await advance(900);
    eq(viewGets.length, 5, 'and no timer of the page\'s own');
    eq(bannerCalls.filter(c => c !== 'show edge ' + lastFrameAt + ' Station restarting'), [], 'the banner says it over every panel');
    eq(toastTexts(), [], 'and no toast');

    netDown = false;
    bannerCalls.length = 0;
    const before = streams.length;
    while (streams.length === before) await advance(500);
    openStream().emit('connected', { build: 'build-A' });
    eq([away(), bannerCalls], [false, ['clear']], 'the Edge back: live at once');
    await advance(600);
    eq(sign(), 'Live', 'and Live once the view answers');
    await settle();

    // The stream alone broken: the view answers, so the Edge is there and its
    // buttons work. An Edge on its way down can answer that look too: the next
    // failed reconnect looks again.
    bannerCalls.length = 0;
    served = Object.assign(pressView(), { catalog: { known: false } });
    openStream().fail();
    await advance(10);
    eq([away(), /^Not answering · data from/.test(sign()), bannerCalls.pop()], [false, true, 'show edge ' + ctx.sseStatus().lastFrameAt],
        'the stream alone down: not greyed, "Not answering", the connection lost');
    await failedRetry();
    eq(away(), false, 'a reconnect that fails while the view answers: still not greyed');
    netDown = true;
    await failedRetry();
    eq([away(), /^Station restarting · data from [^·]*$/.test(sign())], [true, true], 'the view stops answering: greyed, and nothing said of Core\'s side');
    netDown = false;
    await failedRetry();
    eq(away(), false, 'the view answers again with the stream still down: live, with no one touching the screen');
    const n = streams.length;
    while (streams.length === n) await advance(500);
    openStream().emit('connected', { build: 'build-A' });
    await settle();

    // Neither a failed fetch with the stream up nor Core not answering is the
    // Edge away: REQUEST is saved and sent on.
    viewFails = 1;
    fire('material-refresh', { action: 'nudge' });
    await advance(600);
    eq([away(), /^Not answering/.test(sign())], [false, true], 'a failed fetch, the stream up: not greyed');
    keepAlive();
    await advance(600);
    served = Object.assign(pressView(), { bins: { known: true, waiting: true } });
    fire('material-refresh', { action: 'nudge' });
    await advance(600);
    eq([away(), sign()], [false, 'Core has not answered'], 'Core not answering: not greyed');
    served = pressView();
    await settle();

    // A tap with no answer: one notice, nothing re-sent, and it is stored for
    // the next page load until someone takes it down.
    netDown = true;
    eq(await ctx.postAction('/api/process-nodes/1/request', {}, null), false, 'a tap nothing answered: false');
    eq(await ctx.postAction('/api/process-nodes/2/request', {}, null), false, 'and another');
    netDown = false;
    await advance(60000);
    eq([toastTexts().map(t => t.replace('×', '')), posts().length], [['That tap may not have gone through. Check the tile.'], 2],
        'one notice for both, still up a minute on, and nothing sent again');
    leavePage();
    eq(stored.has(LOST_KEY), true, 'the page going with the notice up stores it');
    toastsUp()[0].querySelector('.notice-dismiss').click();
    leavePage();
    eq(stored.has(LOST_KEY), false, 'taken down first: nothing to say again');
    // A tap still out when the page goes was never answered either.
    let answerPost = null;
    const real = ctx.fetch;
    ctx.fetch = () => new Promise(resolve => { answerPost = () => resolve(response(200, '{}')); });
    const out = ctx.postAction('/api/process-nodes/1/request', {}, null);
    await flush();
    leavePage();
    eq(stored.has(LOST_KEY), true, 'the page going with a tap out stores it');
    answerPost();
    await out;
    ctx.fetch = real;
    leavePage();
    eq(stored.has(LOST_KEY), false, 'answered: nothing stored');
    await settle();
}

// ── part-change alerts and the post-cutover banner ───────────────────────────
{
    const alerts = () => body.descendants().filter(n => n.classList.contains('os-alert') && !n.removed);
    const alertTexts = () => alerts().map(a => a.descendants().filter(n => n.classList.contains('os-alert-text'))
        .map(n => n.textContent).join(' '));
    const alertButton = (label) => {
        const b = alerts().map(a => a.descendants().find(n => n.tagName === 'BUTTON' && n.textContent === label)).find(Boolean);
        if (!b) throw new Error('no alert button ' + label + ' in ' + JSON.stringify(alertTexts()));
        return b;
    };
    const tapAlert = async (label) => { await alertButton(label).click(); await advance(10); };
    const boardView = () => {
        const v = pressView();
        v.nodes.forEach(t => {
            delete t.active_claim;
            t.loader = { role: 'produce', layout: 'shared_window', replenishment: 'operator', outbound_dest: '',
                parts: [{ code: 'PART-A' }], leaves_bare: false, pulled_directly: false };
        });
        return v;
    };
    const mismatch = { process_id: 1, process_name: 'PRESS-1', plc_name: 'PLC-1', style_id: 11, style_name: 'STYLE-1',
        live_catid: 'CAT-9', expected_catid: 'CAT-1' };

    served = pressView();
    await settle();
    fire('catid-mismatch', Object.assign({}, mismatch, { process_id: 9, process_name: 'PRESS-9' }));
    await advance(600);
    eq(alerts().length, 0, 'a part-id mismatch on another process: no alert here');
    fire('catid-mismatch', mismatch);
    await advance(600);
    eq(alertTexts(), ['Wrong part on PRESS-1: the process reports CAT-9; STYLE-1 runs CAT-1.'],
        'a part-id mismatch on its process: the process and both part ids');
    await advance(10000);
    eq(alerts().length, 1, 'the alert stays until dismissed');
    await tapAlert('Dismiss');
    eq(alerts().length, 0, 'Dismiss takes it off this screen');
    fire('catid-mismatch', Object.assign({}, mismatch, { live_catid: 'CAT-2', changeover_to_style: 'STYLE-2',
        waiting_on: ['task at node N1 in staging_requested'] }));
    await advance(600);
    eq(alertTexts(), ['PRESS-1 is on STYLE-2, waiting on task at node N1 in staging_requested.'],
        'a part the open changeover\'s target runs: what the cutover waits on, not a wrong part');
    await tapAlert('Dismiss');

    fire('catid-change-prompt', { process_id: 1, process_name: 'PRESS-1', plc_name: 'PLC-1', new_catid: 'CAT-2',
        has_target: true, target_style_id: 12, target_style_name: 'STYLE-2' });
    await advance(600);
    eq(alertTexts(), ['The process\'s part changed.'], 'the change prompt says the part changed');
    composerOpens = 0;
    await tapAlert('Start changeover');
    eq([composerOpens, composerTarget, alerts().length], [1, 12, 0],
        'Start changeover opens the picker on the one style the new part maps to, and the prompt goes');
    fire('catid-change-prompt', { process_id: 1, process_name: 'PRESS-1', new_catid: 'CAT-2' });
    await advance(600);
    await tapAlert('Dismiss');
    eq(alerts().length, 0, 'the prompt\'s Dismiss');

    fire('catid-auto-cutover', { process_id: 1, process_name: 'PRESS-1', changeover_id: 5, new_catid: 'CAT-2' });
    await advance(600);
    eq(alertTexts(), ['Changeover #5 on PRESS-1 was cut over automatically: the process is on CATID CAT-2.'],
        'the auto-cutover notice names the changeover, the process and the part');
    await tapAlert('Dismiss');

    // A board of loader tiles draws none of the three.
    served = boardView();
    await settle();
    fire('catid-mismatch', mismatch);
    fire('catid-change-prompt', { process_id: 1, new_catid: 'CAT-2' });
    fire('catid-auto-cutover', { process_id: 1, new_catid: 'CAT-2' });
    await advance(600);
    eq(alerts().length, 0, 'a board of loader tiles draws no part-change alert');

    // The post-cutover banner, on a running board: shown when its event
    // arrives, though nothing on the view moved (a bug fixed: the check ran
    // only when the changeover state moved).
    served = pressView();
    await settle();
    cutoverFlag = { message: 'PRESS-1 reports CAT-9 after the cutover to STYLE-1', has_mapped: false,
        live_catid: 'CAT-9', expected_style_name: 'STYLE-1' };
    fire('changeover-verify-mismatch', { process_id: 1, process_name: 'PRESS-1', changeover_id: 5, style_id: 11 });
    await advance(600);
    eq(alertTexts(), ['PRESS-1 reports CAT-9 after the cutover to STYLE-1'], 'the post-cutover banner shows on the event');
    // changeover-verify-cleared clears it on every board.
    fire('changeover-verify-cleared', { process_id: 1 });
    await advance(10);
    eq(alerts().length, 0, 'changeover-verify-cleared takes the banner down');

    // A failed flag fetch is tried again on the next view fetch.
    flagFails = 1;
    fire('changeover-verify-mismatch', { process_id: 1 });
    await advance(600);
    eq(alerts().length, 0, 'the flag fetch failed: nothing shown yet');
    fire('material-refresh', { action: 'nudge' });
    await advance(600);
    eq(alertTexts(), ['PRESS-1 reports CAT-9 after the cutover to STYLE-1'],
        'the next view fetch tries the flag again (a bug fixed: a failed fetch was never retried)');
    // A part no other style runs: Changeover, Update CATID and Dismiss, and
    // no desktop link (the kiosk does not open /processes).
    const flagButtons = () => alerts().flatMap(a => a.descendants().filter(n => n.tagName === 'BUTTON').map(n => n.textContent));
    eq(flagButtons(), ['Changeover', 'Dismiss'], 'a part another style runs: no Update CATID');
    cutoverFlag = Object.assign({}, cutoverFlag, { can_update_catid: true });
    fire('changeover-verify-mismatch', { process_id: 1 });
    await advance(600);
    eq(flagButtons(), ['Changeover', 'Update CATID', 'Dismiss'], 'a part no other style runs: Update CATID too');
    // Its buttons come back after a failed POST.
    postFails = 1;
    await tapAlert('Update CATID');
    eq(alertButton('Update CATID').disabled, false, 'a refused Update CATID leaves its button live');
    cutoverFlag = null;
    await tapAlert('Update CATID');
    eq(alerts().length, 0, 'an Update CATID that lands takes the banner down');
    // Changeover opens the picker, on the style the part maps to; it starts nothing.
    cutoverFlag = { message: 'PRESS-1 reports CAT-9 after the cutover to STYLE-1', has_mapped: true,
        mapped_style_id: 14, mapped_style_name: 'STYLE-4', live_catid: 'CAT-9', expected_style_name: 'STYLE-1' };
    fire('changeover-verify-mismatch', { process_id: 1 });
    await advance(600);
    composerOpens = 0;
    await tapAlert('Changeover');
    eq([composerOpens, composerTarget, alerts().length], [1, 14, 1],
        'Changeover opens the picker on the mapped style, and the banner stays until a start clears it');
    // Dismiss takes it down.
    cutoverFlag = null;
    await tapAlert('Dismiss');
    eq(alerts().length, 0, 'Dismiss takes the banner down');

    // No post-cutover banner on a board of loader tiles.
    served = boardView();
    cutoverFlag = { message: 'flagged', has_mapped: false };
    await settle();
    fire('changeover-verify-mismatch', { process_id: 1 });
    await advance(4000);
    eq(alerts().length, 0, 'a board of loader tiles draws no post-cutover banner');
    cutoverFlag = null;
    served = pressView();
    await settle();
}

// ── the stale sign ───────────────────────────────────────────────────────────
{
    const header = document.getElementById('os-header-actions');
    const sign = () => {
        const s = header.descendants().find(n => n.classList.contains('os-stale-sign'));
        const dot = header.descendants().find(n => n.classList.contains('os-health-badge'));
        return [s ? s.textContent : null, dot ? dot.className.replace('os-health-badge', '').trim() : null];
    };
    // refetch: something the station draws changed (the nudge after a write).
    const refetch = async () => { fire('material-refresh', { action: 'nudge' }); await advance(600); };
    served = pressView();
    await settle();
    eq(sign(), ['Live', 'online'], 'a station whose server answers: Live, the dot online');

    // A failed fetch: the sign says the server is not answering, with the time
    // of the data shown, and no toast (a bug fixed: a toast each poll, and a
    // green dot by construction).
    viewFails = 1;
    await refetch();
    const down = sign();
    eq([/^Not answering · data from \d{4}-/.test(down[0]), down[1]], [true, 'offline'],
        'a failed fetch: "Not answering · data from <time>", the dot offline (' + down[0] + ')');
    eq(toastTexts(), [], 'no toast for a failed fetch');
    await advance(20000);
    eq(viewGets.length, 1, 'no timer retries it');
    keepAlive();
    await advance(600);
    eq([viewGets.length, sign()], [2, ['Live', 'online']], 'the next heartbeat retries it, and it answers: Live again');
    keepAlive();
    await advance(600);
    eq(viewGets.length, 2, 'a heartbeat after a fetch that answered fetches nothing');

    // The stream drops: not answering until it is back.
    openStream().fail();
    await advance(10);
    eq(sign()[1], 'offline', 'the event stream dropped: the dot offline');
    await advance(1000);
    openStream().emit('connected', { build: 'build-B' });
    await advance(600);
    eq(sign(), ['Live', 'online'], 'the stream back: Live');

    // What the view says it does not know.
    const unknown = pressView();
    unknown.bins = { known: false };
    unknown.containment = { known: false };
    served = unknown;
    await refetch();
    eq(sign(), ['Bins not known yet · Containment not known yet', 'stale'],
        'bins and containment not known: said, the dot stale');
    const old = pressView();
    old.bins = { known: true, as_of: '2026-10-17T11:58:00Z' };
    served = old;
    await refetch();
    eq(sign(), ['Bins as of 2026-10-17T11:58:00Z', 'stale'], 'bins as of a time');
    // The doors hold (Core's last ack too old, or the copy not confirmed)
    // while the copy is not yet old enough for an "as of".
    const holding = pressView();
    holding.bins = { known: true, waiting: true };
    served = holding;
    await refetch();
    eq(sign(), ['Core has not answered', 'stale'], 'the doors hold, the copy not old: the sign says so, never Live');
    holding.bins = { known: true, waiting: true, as_of: '2026-10-17T11:58:00Z' };
    await refetch();
    eq(sign(), ['Core has not answered · bins as of 2026-10-17T11:58:00Z', 'stale'], 'waiting, and as of a time');
    // A load form open before the bins are known: CONFIRM LOAD waits, and the
    // next view after Core answers lights it, still open (renderAll:
    // syncLoadDoor).
    const unread = pressView();
    unread.bins = { known: false };
    served = unread;
    await refetch();
    ctx.openLoadBin(1, ['PART-A'], { bin_id: 7, epoch: 3 });
    const confirmLoad = document.getElementById('load-bin-submit');
    const waited = [confirmLoad.textContent, confirmLoad.disabled];
    served = pressView();
    await refetch();
    eq([waited, [confirmLoad.textContent, confirmLoad.disabled]], [['CORE HAS NOT ANSWERED', true], ['CONFIRM LOAD', false]],
        'an open load form: CONFIRM LOAD waits on Core, and the next view lights it');
    document.getElementById('load-bin-cancel').click();

    // The payload catalog (each part's manifest lines, read by the load
    // modal): as of a time, or not known.
    const oldCatalog = pressView();
    oldCatalog.catalog = { known: true, as_of: '2026-10-17T11:57:00Z' };
    served = oldCatalog;
    await refetch();
    eq(sign(), ['Catalog as of 2026-10-17T11:57:00Z', 'stale'], 'the catalog as of a time');
    // Core silent, and the catalog past its time a little before the bins: the
    // bins are what a person acts on, so the catalog's time does not stand alone.
    oldCatalog.bins = { known: true, waiting: true };
    await refetch();
    eq(sign(), ['Core has not answered', 'stale'], 'waiting on Core: no time for the catalog without the bins\'');
    oldCatalog.bins = { known: true, waiting: true, as_of: '2026-10-17T11:58:00Z' };
    await refetch();
    eq(sign(), ['Core has not answered · bins as of 2026-10-17T11:58:00Z · Catalog as of 2026-10-17T11:57:00Z', 'stale'], 'both past their time: both said');
    const noCatalog = pressView();
    noCatalog.catalog = { known: false };
    served = noCatalog;
    await refetch();
    eq(sign(), ['Catalog not known yet', 'stale'], 'the catalog not known');
    served = pressView();
    await refetch();
    eq(sign(), ['Live', 'online'], 'the catalog current again: Live');

    // On a board of loader tiles the sign is in its top line; while the bins
    // are not known its bar's request is not offered.
    const bar = pressView();
    bar.nodes.forEach(t => {
        delete t.active_claim;
        delete t.bin_state;
        t.orders = [];
        t.loader = { role: 'produce', layout: 'shared_window', replenishment: 'operator', outbound_dest: '',
            parts: [{ code: 'PART-A' }], leaves_bare: false, pulled_directly: false };
    });
    bar.bins = { known: false };
    served = bar;
    await refetch();
    const grid = document.getElementById('os-grid');
    const top = grid.descendants().find(n => n.classList.contains('os-pc-sign'));
    eq(top ? top.textContent : null, 'Bins not known yet', 'the board says it in its top line');
    const req = grid.descendants().find(n => n.tagName === 'BUTTON' && /^Request empty/.test(n.textContent));
    eq(req ? [req.textContent, req.disabled] : null, ['Request empty — could not look', true],
        'bins not known: the board bar offers no request (a bug fixed: it offered one for windows it could not see)');
    // The node modal offers no request card either.
    ctx.openModal(1);
    const modalHTML = document.getElementById('node-modal-content').innerHTML;
    eq(/request-empty/.test(modalHTML), false, 'bins not known: the node modal offers no request card');
    ctx.closeModal();
    bar.bins = { known: true };
    served = bar;
    await refetch();
    ctx.openModal(1);
    eq(/request-empty/.test(document.getElementById('node-modal-content').innerHTML), true,
        'bins known and no bin: the request card as before');
    ctx.closeModal();
    served = pressView();
    await settle();
}

// ── the station's toasts: three at most, a sticky one not evicted ──────────
// Through the station's own doors: a refused action (postAction, a plain error
// toast in the refusal's words) and the two failures Core sends on the stream
// (order-failed, order-cancelled: sticky toasts). Every message differs, so
// folding repeated words cannot pass or fail this.
{
    // How this block reads the glass, in one place: the toasts up, oldest
    // first; a toast's words; whether it stays until closed; its ×. These four
    // lines are what re-pointed when the notice took over drawing the
    // station's toasts (its stack, .is-sticky, .notice-dismiss).
    const up = () => toastsUp();
    const words = (t) => (t.children.length ? t.children[0].textContent : t.textContent);
    const sticky = (t) => t.classList.contains('is-sticky');
    const closeOf = (t) => t.querySelector('.notice-dismiss');
    const glass = () => up().map(t => (sticky(t) ? 'sticky: ' : 'plain: ') + words(t));
    const refuse = async (said) => {
        refusals.push({ error: said });
        eq(await ctx.postAction('/api/process-nodes/1/request', { quantity: 1 }, null), false, 'refused: ' + said);
        await flush();
    };
    clearToasts();
    refusals = [];

    fire('order-failed', { order_id: 501, order_type: 'retrieve', reason: 'no robot free' });
    await flush();
    await refuse('refused one');
    await refuse('refused two');
    eq(glass(), ['sticky: retrieve: no robot free (#501)', 'plain: refused one', 'plain: refused two'],
        'three up: the sticky failure and two refusals, oldest first');
    await refuse('refused three');
    eq(glass(), ['sticky: retrieve: no robot free (#501)', 'plain: refused two', 'plain: refused three'],
        'a fourth toast evicts the oldest plain one, never the sticky one: still three up');
    await refuse('refused four');
    await refuse('refused five');
    eq(glass(), ['sticky: retrieve: no robot free (#501)', 'plain: refused four', 'plain: refused five'],
        'a sticky toast survives five later toasts (a bug fixed: the container dropped the oldest, sticky or not)');

    // A sticky arrival makes room the same way: the oldest plain one goes.
    fire('order-cancelled', { order_id: 501, order_type: 'complex', reason: 'fleet order stopped' });
    await flush();
    fire('order-failed', { order_id: 501, order_type: 'retrieve', reason: 'lane blocked' });
    await flush();
    eq(glass(), ['sticky: retrieve: no robot free (#501)', 'sticky: Complex cancelled: fleet order stopped (#501)',
        'sticky: retrieve: lane blocked (#501)'],
        'two sticky arrivals evict the two plain toasts, oldest first');

    // Three stickies up: nothing can be evicted, and the next toast is shown
    // anyway, so the glass holds four; the one after evicts only that plain one.
    await refuse('refused six');
    eq(glass().length, 4, 'three stickies up: a fourth toast is still shown, nothing evicted');
    await refuse('refused seven');
    eq(glass(), ['sticky: retrieve: no robot free (#501)', 'sticky: Complex cancelled: fleet order stopped (#501)',
        'sticky: retrieve: lane blocked (#501)', 'plain: refused seven'],
        'with three stickies up, a new toast evicts the plain one, never a sticky one');

    // A sticky toast goes when its × is tapped, and only then.
    const x = closeOf(up()[1]);
    eq(!!x, true, 'a sticky toast carries a ×');
    if (x) await x.click();
    await flush();
    eq(glass(), ['sticky: retrieve: no robot free (#501)', 'sticky: retrieve: lane blocked (#501)', 'plain: refused seven'],
        'the × takes its sticky toast down');
    clearToasts();
    refusals = [];
}

finished = true;
console.log('operator refresh: ' + passed + ' passed' + (failed ? ', ' + failed + ' FAILED' : ''));
process.exitCode = failed ? 1 : 0;
})().catch(function (err) { console.error(err); process.exitCode = 1; });
