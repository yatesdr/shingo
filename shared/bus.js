// bus.js is the live bus, shared by Core and Edge: one EventSource per tab,
// each event type fanned out to every subscriber (onSSE). setSSEQuery,
// setSSEWatchdog and setSSEReloadOnBuild set it up, sseStatus reads the link,
// closeSSEBus tears it down. It imports nothing and draws nothing: a build
// change is the 'build-changed' it dispatches, which the hubs (Core's app.js,
// the Edge's shingoedge.js) answer with notice.js's showNewBuildBanner. Nothing
// runs at import: the stream opens on the first subscribe to a server type,
// and the close on tab unload is wired on the first connect.
const _busHandlers = new Map(); // type -> Set<fn>
let _busES = null;
let _busTopics = null;          // topics the live ES was opened with
let _busSeenBuild = null;
let _busReconnectDelay = 1000;
let _busClosed = false;
let _busSyncScheduled = false;
let _busQuery = '';             // extra query parameters (setSSEQuery)
let _busLastSeq = 0;            // highest frame id seen on the live stream
let _busWatchdogMs = 0;         // 0: no watchdog (setSSEWatchdog)
let _busWatchdog = null;
let _busLive = false;           // a connected frame since the last drop
let _busLastFrameAt = null;     // Date.now() of the last frame, null before one

// _busStreamTypes are the frames the stream itself sends or the bus makes
// locally: not requested as a topic, not listened to as a server type.
const _busStreamTypes = { connected: true, disconnected: true, heartbeat: true, 'stream-gap': true, 'build-changed': true };

// _busDesiredTopics is the stream's topic filter, ?topics=: every subscribed
// type but the stream's own frames, sorted and comma-joined. The server (Core's
// EventHub.AddClientFiltered, the Edge's parseTopics) sends only those types;
// "" when no server type is subscribed.
function _busDesiredTopics() {
    const out = [];
    _busHandlers.forEach((_set, type) => {
        if (!_busStreamTypes[type]) out.push(type);
    });
    return out.sort().join(',');
}

// setSSEQuery adds parameters to the stream's URL (the station board names its
// station, so the Edge marks its screen online on connect and heartbeat). Call
// before the first subscribe.
export function setSSEQuery(params) {
    _busQuery = Object.keys(params || {}).sort().map(k => encodeURIComponent(k) + '=' + encodeURIComponent(params[k])).join('&');
}

// setSSEWatchdog arms the no-frame watchdog: ms with no frame of any kind and
// the stream is treated as dead (closed, 'disconnected' dispatched, reopened)
// rather than shown live because no error fired. Pick a few heartbeats' worth.
// 0 disarms it, the timer already running on the live stream included.
// PIN: TestJSUnits (utils.dashboard.test.js, "onSSE: setSSEWatchdog(0) disarms the running timer"),
// TestHelperPins (sse.shared-bus.txt)
export function setSSEWatchdog(ms) {
    _busWatchdogMs = ms > 0 ? ms : 0;
    if (!_busWatchdogMs && _busWatchdog !== null) { clearTimeout(_busWatchdog); _busWatchdog = null; }
}

// _busFrame is a frame on es: the stream answered now, and its watchdog is fed.
function _busFrame(es) {
    _busLastFrameAt = Date.now();
    _busFeedWatchdog(es);
}

// sseStatus is the link as the bus last saw it: {live, lastFrameAt}. live runs
// from a connected frame until the stream drops; lastFrameAt is the browser
// time (ms) of the last frame any stream carried, null before the first. The
// lost-connection banner reads it on each 'disconnected'; nothing polls it.
export function sseStatus() {
    return { live: _busLive, lastFrameAt: _busLastFrameAt };
}

function _busFeedWatchdog(es) {
    if (!_busWatchdogMs) return;
    if (_busWatchdog !== null) clearTimeout(_busWatchdog);
    _busWatchdog = setTimeout(() => {
        _busWatchdog = null;
        if (_busES === es) _busDrop(es);
    }, _busWatchdogMs);
}

// _busNoteSeq keeps the highest frame id seen.
function _busNoteSeq(ev) {
    const id = ev && ev.lastEventId ? Number(ev.lastEventId) : NaN;
    if (isFinite(id) && id > _busLastSeq) _busLastSeq = id;
}

// _busFrameSeq is a connected or heartbeat frame's seq, null when it has none
// (Core sends none). The Edge numbers its frames: each frame's SSE id is its
// hub's sequence number, and seq is the last one queued for this stream. A
// heartbeat whose seq is past the highest id seen means a frame never came,
// and _busConnect dispatches 'stream-gap' so a section refetches.
// PIN: TestJSUnits (utils.dashboard.test.js, the "stream-gap" and "no seq" cases)
function _busFrameSeq(ev) {
    try {
        const seq = (JSON.parse(ev.data) || {}).seq;
        return typeof seq === 'number' && isFinite(seq) ? seq : null;
    } catch (_) { return null; }
}

function _busDispatch(type, ev) {
    const set = _busHandlers.get(type);
    if (!set || set.size === 0) return;
    let parsed = null;
    if (ev && typeof ev.data === 'string' && ev.data.length) {
        try { parsed = JSON.parse(ev.data); }
        catch (err) { console.error('onSSE parse ' + type, err); return; }
    }
    Array.prototype.forEach.call(Array.from(set), (fn) => {
        try { fn(parsed, ev); } catch (err) { console.error('onSSE handler ' + type, err); }
    });
}

let _busReloadOnBuild = false;

// setSSEReloadOnBuild switches the bus's answer to a build-id mismatch from the
// 'build-changed' dispatch (the admin hubs show the new-build banner on it) to
// an immediate location.reload(), for a kiosk with no one to press Refresh. A
// mismatch on a heartbeat counts as on a connected frame, so a kiosk reloads
// even when a proxy holds the stream open through a server restart.
export function setSSEReloadOnBuild(on) { _busReloadOnBuild = !!on; }

function _busCheckBuild(e) {
    let build = '';
    try { build = (JSON.parse(e.data) || {}).build || ''; } catch (_) {}
    if (!build) return;
    if (_busSeenBuild === null) { _busSeenBuild = build; return; }
    if (_busSeenBuild === build) return;
    if (_busReloadOnBuild) {
        if (typeof location !== 'undefined') location.reload();
    } else {
        _busDispatch('build-changed', e);
    }
}

// _busWireUnload closes the live stream when the tab goes. Wired on the first
// connect rather than at import, so importing the bus does nothing; until a
// connect there is no stream for it to close.
let _busUnloadWired = false;
function _busWireUnload() {
    if (_busUnloadWired || typeof window === 'undefined') return;
    _busUnloadWired = true;
    window.addEventListener('beforeunload', () => { if (_busES) _busES.close(); });
}

function _busConnect() {
    _busWireUnload();
    const topics = _busDesiredTopics();
    _busTopics = topics;
    const params = [];
    if (topics) params.push('topics=' + encodeURIComponent(topics));
    if (_busQuery) params.push(_busQuery);
    const url = params.length ? ('/events?' + params.join('&')) : '/events';
    const es = new EventSource(url);
    _busES = es;
    _busFeedWatchdog(es);
    es.addEventListener('connected', (e) => {
        _busReconnectDelay = 1000;
        _busFrame(es);
        _busLive = true;
        const seq = _busFrameSeq(e);
        _busLastSeq = seq === null ? 0 : seq;
        _busCheckBuild(e);
        _busDispatch('connected', e);
    });
    es.addEventListener('heartbeat', (e) => {
        _busFrame(es);
        _busCheckBuild(e);
        const seq = _busFrameSeq(e);
        if (seq !== null && seq > _busLastSeq) {
            _busLastSeq = seq;
            _busDispatch('stream-gap', null);
        }
        _busDispatch('heartbeat', e);
    });
    _busHandlers.forEach((_set, type) => {
        if (_busStreamTypes[type]) return;
        es.addEventListener(type, (ev) => {
            _busFrame(es);
            _busNoteSeq(ev);
            _busDispatch(type, ev);
        });
    });
    es.onerror = () => { if (!_busClosed) _busDrop(es); };
}

// _busDrop closes a dead stream, says so, and reopens after the backoff.
function _busDrop(es) {
    es.close();
    if (_busES === es) _busES = null;
    if (_busWatchdog !== null) { clearTimeout(_busWatchdog); _busWatchdog = null; }
    _busLive = false;
    // Synthetic 'disconnected' so subscribers can show an offline state
    // (the bus auto-reconnects below; a later 'connected' re-fires).
    _busDispatch('disconnected', null);
    const delay = _busReconnectDelay;
    _busReconnectDelay = Math.min(_busReconnectDelay * 2, 10000);
    setTimeout(() => { if (!_busClosed && !_busES && _busDesiredTopics()) _busConnect(); }, delay);
}

// _busSync opens, or reopens with the wider topic set, the stream the
// subscriptions ask for, once per microtask, so a burst of page-load
// subscribes is one open. With no server type subscribed it opens nothing (a
// page holding only the stream's frames), and _busDrop does not reopen: a
// stream with no topics is the unfiltered one (the Edge reads none as all).
function _busSync() {
    if (_busSyncScheduled) return;
    _busSyncScheduled = true;
    Promise.resolve().then(() => {
        _busSyncScheduled = false;
        if (_busClosed) return;
        if (!_busDesiredTopics()) return;             // no server topic yet: nothing to open
        if (_busES && _busDesiredTopics() === _busTopics) return; // already correct
        if (_busES) { _busES.close(); _busES = null; }
        _busConnect();
    });
}

// onSSE subscribes handler to an event type and returns the function that
// unsubscribes it; handler receives (parsed JSON, the raw event). Every
// subscriber to a type fires, over the tab's one stream. Besides the server's
// types it dispatches the stream's own: 'connected' on every (re)connect, so a
// section refetches what it missed; 'disconnected' on every drop and failed
// retry; 'heartbeat'; 'stream-gap' (_busFrameSeq); 'build-changed' on a new
// build id (setSSEReloadOnBuild), with the frame that carried it.
// PIN: TestJSUnits (utils.dashboard.test.js, the "onSSE:" cases)
export function onSSE(type, handler) {
    if (typeof handler !== 'function') return () => {};
    let set = _busHandlers.get(type);
    if (!set) { set = new Set(); _busHandlers.set(type, set); }
    set.add(handler);
    _busSync();
    return function off() {
        const s = _busHandlers.get(type);
        if (!s) return;
        s.delete(handler);
        if (s.size === 0) _busHandlers.delete(type);
        // Intentionally does not narrow topics / reconnect on unsubscribe —
        // a slightly-wider topic set is harmless and avoids teardown churn.
    };
}

// closeSSEBus tears the bus down: the stream closes and nothing reopens it.
// The node tests call it between cases; the tab's unload is _busWireUnload's.
export function closeSSEBus() {
    _busClosed = true;
    _busLive = false;
    if (_busWatchdog !== null) { clearTimeout(_busWatchdog); _busWatchdog = null; }
    if (_busES) { _busES.close(); _busES = null; }
}
