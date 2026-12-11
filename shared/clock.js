// clock.js is the server's clock and what reads it, shared by Core and Edge:
// serverNow and the sim speed, the plant-local formatters (formatTime,
// formatClock, timeAgo), the duration ladder (formatDuration), the live
// durations, and the <time data-utc> rollover shim, with their htmx hooks. It
// imports nothing. At import it copies the server's now from
// window.SHINGO_CLOCK, so the extrapolation's origin is the page load: taken
// on first use instead, every later reading on a sped-up sim clock would lag
// by the wait times the speed. Only the install* helpers touch listeners,
// timers or the DOM.

// ─── Server-owned now ────────────────────────────────────────────────────

// _clock is the server's now at paint and the rate it advances, inlined by the
// clock-globals partial as window.SHINGO_CLOCK (planttime.ServerClockJS). The
// server owns now as it owns the zone: on the sim rig its clock runs at a
// multiplier, weeks ahead of the wall, so an elapsed reading against a server
// stamp should take serverNow, not Date.now(). Without the inline (a page
// without the partial, a test harness) it is the browser clock at 1x.
// PIN: TestJSUnits (utils.livedurations.test.js, "the server owns now")
const _clock = {
    serverMs: null,   // server's now at paint, ms
    wallMs: null,     // browser's now at the same instant, ms
    speed: 1,
    sim: false,
};

// syncServerClock re-pins the origin to a server reading {now, speed, sim},
// and is false, changing nothing, when now is absent or unparseable. The
// import runs it once from the inline; the sim speed can change under a live
// page, and Core's heartbeat page re-pins from each frame's time.
export function syncServerClock(sc) {
    if (!sc || !sc.now) return false;
    const ms = Date.parse(sc.now);
    if (isNaN(ms)) return false;
    _clock.serverMs = ms;
    _clock.wallMs = Date.now();
    _clock.speed = (typeof sc.speed === 'number' && sc.speed > 0) ? sc.speed : 1;
    _clock.sim = !!sc.sim;
    return true;
}

// serverNow is the server's now, ms since the epoch, extrapolated from the
// origin at the server's speed: the Date.now() for any reading compared
// against a server timestamp.
export function serverNow() {
    if (_clock.serverMs === null) return Date.now();
    return _clock.serverMs + (Date.now() - _clock.wallMs) * _clock.speed;
}

// isSimClock reports whether the server's now is simulated — for the marker
// that makes a sim page say so.
export function isSimClock() { return _clock.sim; }

// simSpeed is the multiplier, for the marker's readout. 1 when unknown.
export function simSpeed() { return _clock.speed; }

if (typeof window !== 'undefined' && window.SHINGO_CLOCK) {
    syncServerClock(window.SHINGO_CLOCK);
}

// timeAgo is ts's age on the server's clock: "just now", "5m ago", "3h ago",
// "2d ago"; "-" when ts is empty.
export function timeAgo(ts) {
    if (!ts) return '-';
    // serverNow, not Date.now: the stamp came from the server, so the
    // difference has to be taken in the server's frame. See serverNow.
    const d = serverNow() - new Date(ts).getTime();
    if (d < 60000) return 'just now';
    if (d < 3600000) return Math.floor(d / 60000) + 'm ago';
    if (d < 86400000) return Math.floor(d / 3600000) + 'h ago';
    return Math.floor(d / 86400000) + 'd ago';
}

// plantTZ is the zone every date here renders in: the plant's, which the
// clock-globals partial inlines as window.PLANT_TZ in the page head (a fetch
// would paint wrong text first), not the viewer's. Without the inline (a page
// without the partial, a test harness) it is undefined: the browser's zone.
function plantTZ() {
    return (typeof window !== 'undefined' && window.PLANT_TZ) || undefined;
}

// _fmtCache holds tzFormatter's one Intl.DateTimeFormat per (zone, shape):
// building one costs enough to matter on a board that renders hundreds of rows
// a reconcile.
const _fmtCache = new Map();
function tzFormatter(options) {
    const tz = plantTZ();
    const key = (tz || 'local') + '|' + JSON.stringify(options);
    let f = _fmtCache.get(key);
    if (!f) {
        f = new Intl.DateTimeFormat('en-US', Object.assign({ timeZone: tz }, options));
        _fmtCache.set(key, f);
    }
    return f;
}

// formatTime renders ts plant-local as the server paints it; with
// {precision: 'ms'}, the time of day to the millisecond. "-" for an empty or
// zero time; an unparseable ts comes back as given.
export function formatTime(ts, opts) {
    if (!ts || ts === '0001-01-01T00:00:00Z') return '-';
    const d = new Date(ts);
    if (isNaN(d.getTime())) return ts;
    if (opts && opts.precision === 'ms') {
        return tzFormatter({ hour12: false, hour: '2-digit', minute: '2-digit', second: '2-digit' })
            .format(d) + '.' + String(d.getMilliseconds()).padStart(3, '0');
    }
    // planttime's displayLayout ("Jan 2, 2006 15:04 MST"), byte for byte;
    // change both or neither. Intl's en-US puts a comma after the year and
    // Go's layout has none, so it is stripped.
    return tzFormatter({
        month: 'short', day: 'numeric', year: 'numeric',
        hour12: false, hour: '2-digit', minute: '2-digit',
        timeZoneName: 'short',
    }).format(d).replace(/(\d{4}),\s(\d{2}:)/, '$1 $2');
}

// formatClock renders time-of-day only, plant-local — the JS twin of
// planttime.Clock ("15:04"). Wall-clock displays and log columns whose
// shape is deliberately narrow; do NOT swap these to formatTime, a full
// datetime in a clock slot breaks the layout.
export function formatClock(ts) {
    if (!ts) return '';
    const d = new Date(ts);
    if (isNaN(d.getTime())) return String(ts);
    return tzFormatter({ hour12: false, hour: '2-digit', minute: '2-digit' }).format(d);
}

// formatDuration is protocol.FormatDuration's ladder, byte for byte: the
// server paints a fault line's duration once and installLiveDurations repaints
// it every second, so a disagreement rewrites the row a second after it
// paints. The tiers (protocol/duration.go; change both or neither):
//
//	< 1m    "18 s"     seconds, with the space
//	< 10m   "4m 07s"   zero-padded seconds so a tnum column stays aligned
//	< 1h    "23m"      whole minutes
//	< 24h   "2h 05m"
//	else    "3d 04h"
//
// A negative floors at "0 s", as Go's does. Absent (null, undefined, NaN) is
// the em dash, which Go has no call for: BuildFaultLine leaves the element out.
// PIN: TestJSUnits (utils.livedurations.test.js, the ladder table and "the first live render")
export function formatDuration(ms) {
    if (ms === null || ms === undefined || isNaN(ms)) return '—';
    const total = Math.max(0, Math.floor(ms));
    const s = Math.floor(total / 1000);
    if (s < 60) return s + ' s';
    const m = Math.floor(s / 60);
    if (s < 600) return m + 'm ' + String(s % 60).padStart(2, '0') + 's';
    if (s < 3600) return m + 'm';
    const h = Math.floor(m / 60);
    if (s < 86400) return h + 'h ' + String(m % 60).padStart(2, '0') + 'm';
    return Math.floor(h / 24) + 'd ' + String(h % 24).padStart(2, '0') + 'h';
}

// ─── Live durations ──────────────────────────────────────────────────────

let _liveDurationTimer = null;

// installLiveDurations ticks the elapsed and remaining durations under root
// once a second.
//
//	<span class="tnum" data-since="…"></span>   time since, "3m 12s"
//	<span class="tnum" data-until="…"></span>   time left, "41m"; once past, its data-past text or an em dash
//
// Both render through formatDuration. A data-since may carry data-notice-after
// (seconds) to swap a sibling's wording at the server's threshold
// (applyNoticeWording). The interval runs while such nodes are in the
// document, so a page without them pays nothing. Idempotent: re-run it after a
// DOM change that may insert nodes.
export function installLiveDurations(root) {
    const live = renderLiveDurations(root);
    if (_liveDurationTimer || !live) return;
    _liveDurationTimer = setInterval(() => {
        // Sweep the document, not `root` — a second caller's nodes must keep
        // ticking after the first caller's are gone.
        if (!renderLiveDurations(document)) {
            clearInterval(_liveDurationTimer);
            _liveDurationTimer = null;
        }
    }, 1000);
}

// renderLiveDurations paints one frame under root (default document) and
// reports whether anything is left to tick, without arming the interval. The
// node tests call it.
export function renderLiveDurations(root) {
    const scope = root || document;
    let live = 0;
    scope.querySelectorAll('[data-since]').forEach(elem => {
        const since = Date.parse(elem.getAttribute('data-since'));
        if (isNaN(since)) return;
        live++;
        const elapsed = serverNow() - since;
        elem.textContent = formatDuration(elapsed);
        applyNoticeWording(elem, elapsed);
    });
    scope.querySelectorAll('[data-until]').forEach(elem => {
        const until = Date.parse(elem.getAttribute('data-until'));
        if (isNaN(until)) return;
        const left = until - serverNow();
        if (left <= 0) {
            elem.textContent = elem.getAttribute('data-past') || '—';
            return;
        }
        live++;
        elem.textContent = formatDuration(left);
    });
    return live > 0;
}

// applyNoticeWording swaps a sibling's wording once elapsed crosses the
// server's threshold. The node carries the threshold and both words, so no
// policy lives here.
function applyNoticeWording(elem, elapsedMs) {
    const afterS = parseInt(elem.getAttribute('data-notice-after'), 10);
    if (!afterS) return;
    const target = elem.parentNode && elem.parentNode.querySelector
        ? elem.parentNode.querySelector('[data-notice-word]') : null;
    if (!target) return;
    const over = elapsedMs >= afterS * 1000;
    const word = over
        ? target.getAttribute('data-notice-over')
        : target.getAttribute('data-notice-under');
    if (word !== null && word !== undefined && target.textContent !== word) {
        target.textContent = word;
    }
    // Clauses that belong only to the over-threshold sentence (the grace
    // countdown: noise beside a 14s replan, the point beside a 3m fault).
    const parent = elem.parentNode;
    if (parent && parent.querySelectorAll) {
        parent.querySelectorAll('[data-notice-only-over]').forEach(node => {
            node.hidden = !over;
        });
    }
}

// installHtmxLiveDurations re-runs installLiveDurations on each htmx swap's
// target, as installHtmxTimestampConversion does for <time data-utc>: without
// it a swapped-in row's duration stays empty until the next tick, or for good
// if the interval had stopped. Idempotent.
let _htmxLiveDurInstalled = false;
export function installHtmxLiveDurations() {
    if (_htmxLiveDurInstalled) return;
    _htmxLiveDurInstalled = true;
    const attach = () => {
        document.body.addEventListener('htmx:afterSwap', (evt) => {
            const target = (evt && evt.detail && evt.detail.target) || document;
            installLiveDurations(target);
        });
    };
    if (document.readyState === 'loading') {
        document.addEventListener('DOMContentLoaded', attach);
    } else {
        attach();
    }
}

// convertTimestamps rewrites to plant-local the <time data-utc> nodes under
// root (default document) whose text is the old UTC form, a trailing " UTC",
// and marks every node it reads data-converted, so a re-run skips it and the
// server's plant-local text is left alone. It is a rollover shim: the server
// paints plant-local, and a partial from an older server build that paints UTC
// is what it rewrites, so one rolling deploy shows one clock convention.
// PIN: TestJSUnits (utils.planttime.test.js, the convertTimestamps cases)
export function convertTimestamps(root) {
    const scope = root || document;
    scope.querySelectorAll('time[data-utc]').forEach(elem => {
        if (elem.getAttribute('data-converted')) return;
        const d = new Date(elem.getAttribute('data-utc'));
        if (isNaN(d.getTime())) return;
        // Only convert nodes whose server text is the old UTC convention —
        // recognizable by the trailing " UTC" the old helper emitted.
        const text = elem.textContent || '';
        if (!/ UTC$/.test(text)) { elem.setAttribute('data-converted', '1'); return; }
        elem.textContent = formatTime(elem.getAttribute('data-utc'));
        elem.setAttribute('data-converted', '1');
    });
}

// installHtmxTimestampConversion wires a document.body listener for
// `htmx:afterSwap` that re-runs convertTimestamps() against the swapped-in
// subtree (event.detail.target). The Edge admin hub calls it at load; the
// conversion of the first paint is the hub's own call. Idempotent.
let _htmxTsInstalled = false;
export function installHtmxTimestampConversion() {
    if (_htmxTsInstalled) return;
    _htmxTsInstalled = true;
    const attach = () => {
        document.body.addEventListener('htmx:afterSwap', (evt) => {
            const target = (evt && evt.detail && evt.detail.target) || document;
            convertTimestamps(target);
        });
    };
    if (document.readyState === 'loading') {
        document.addEventListener('DOMContentLoaded', attach);
    } else {
        attach();
    }
}
