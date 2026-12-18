// The station's helpers: pure ones, and postAction, the one POST door, which
// says what it was answered in a toast on the notice (shared/notice.js).

// serverNow, not Date.now: formatETA below differences a SERVER instant, and
// the two clocks are not the same one. See shared/clock.js.
import { serverNow } from '/static/shared/clock.js';
import { toast } from '/static/shared/notice.js';

export const stationID = parseInt(document.body.dataset.stationId, 10);

// el(tag, props, children) is a DOM builder with /static/shared/dom.js's
// signature: a null, undefined or false prop is skipped, dataset and style
// objects are copied key by key, an on* function is added as a listener, and
// any other key is assigned; children are nodes or strings (null/false skipped).
export function el(tag, props, children) {
    const e = document.createElement(tag);
    if (props) {
        for (const key in props) {
            if (!Object.prototype.hasOwnProperty.call(props, key)) continue;
            const val = props[key];
            if (val === null || val === undefined || val === false) continue;
            if (key === 'dataset' && typeof val === 'object') {
                for (const dk in val) e.dataset[dk] = val[dk];
            } else if (key === 'style' && typeof val === 'object') {
                for (const sk in val) e.style[sk] = val[sk];
            } else if (key.length > 2 && key.indexOf('on') === 0 && typeof val === 'function') {
                e.addEventListener(key.substring(2).toLowerCase(), val);
            } else {
                // className, textContent, type, value, title, etc. land here.
                e[key] = val;
            }
        }
    }
    if (children !== undefined && children !== null) {
        const list = Array.isArray(children) ? children : [children];
        for (let i = 0; i < list.length; i++) {
            const c = list[i];
            if (c === null || c === undefined || c === false) continue;
            e.appendChild(c instanceof Node ? c : document.createTextNode(String(c)));
        }
    }
    return e;
}

export function fillColor(pct, remaining) {
    if (remaining <= 0) return 'var(--os-red)';
    if (pct < 0.33) return 'var(--os-red)';
    if (pct < 0.66) return 'var(--os-amber)';
    return 'var(--os-green-bright)';
}

// Extracts the operator-facing message from a raw error detail string.
//   1. "rds HTTP NNN: {json}"  → "RDS error <json.code>: <json.msg>" (code kept:
//      it is what RDS is searched by), or json.msg when there is no code
//   2. "{json}"                → the same, from the bare envelope
//   3. anything else           → returns the raw string
export function friendlyOrderError(detail) {
    if (!detail) return 'Order failed';
    let s = String(detail);
    const jsonStart = s.indexOf(': {');
    if (jsonStart !== -1 && s.slice(0, jsonStart).indexOf('HTTP') !== -1) {
        s = s.slice(jsonStart + 2);
    }
    const trimmed = s.trim();
    if (trimmed.startsWith('{')) {
        try {
            const parsed = JSON.parse(trimmed);
            if (parsed && typeof parsed.msg === 'string' && parsed.msg.length > 0) {
                return parsed.code ? 'RDS error ' + parsed.code + ': ' + parsed.msg : parsed.msg;
            }
        } catch (err) {
            console.error('friendlyOrderError JSON parse', err);
        }
    }
    return s;
}

// STATION_TOASTS are the notice's options (shared/notice.js) every toast on
// the station passes:
//   - three up at most: the oldest plain toast goes to make room, and a
//     sticky one does not (failed polls do not clear an order-failed alert),
//     with a fourth shown when three sticky ones are up.
//     PIN: TestJSUnits/operator-refresh.test.js
//   - the same words twice are two toasts (a tap held while its ask is out
//     says it was sent, beside the first). PIN: TestJSUnits/operator-safe-taps.test.js
// A toast that stays until its × adds {sticky: true} to these.
export const STATION_TOASTS = Object.freeze({ max: 3, fold: false });

// fetchWithTimeout wraps fetch with an AbortController deadline (ms, default
// 8 s), so a severed connection (an Edge restart mid-request, a Wi-Fi blip, a
// half-open TCP) cannot leave the promise pending: a hung view fetch would
// freeze every board update (scheduleRefresh awaits loadView), and a hung
// manifest fetch would leave the loader on "Loading…". On timeout it rejects
// with an AbortError, which callers handle like any fetch failure.
export async function fetchWithTimeout(url, opts, ms) {
    const ctrl = new AbortController();
    const timer = setTimeout(function() { ctrl.abort(); }, ms || 8000);
    try {
        return await fetch(url, Object.assign({}, opts, { signal: ctrl.signal }));
    } finally {
        clearTimeout(timer);
    }
}

// POST_TIMEOUT_MS bounds a station action as the view fetch is bounded
// (operator.js, 30 s): well above the slowest legitimate request, so it ends
// only one with no answer at all. PIN: TestJSUnits/operator-safe-taps.test.js
const POST_TIMEOUT_MS = 30000;

// ASK_HOLD_MS is how long a station holds an action whose ask is still out
// (a 202 pending answer): the ask's lifetime at Core (protocol.AskTTL, 25 s)
// and the Edge's slack past it (engine askForgetSlack, 10 s). Past it Core can
// no longer act on the ask, so the action may be sent again.
const ASK_HOLD_MS = 35000;

// pendingAsks holds, by action URL (the node and the act), the actions sent
// and not yet answered.
const pendingAsks = new Map();

// postAction is the single POST→refresh path: it posts an operator action,
// says the answer in a toast, and refreshes the view with the caller's
// loadView, so this module holds no view state. It returns true on a 2xx. A
// request with no answer by POST_TIMEOUT_MS is given up (false): the modal
// that sent it comes back live, and the toast says to look at the board,
// because the action may have landed.
//   opts.onResult(parsedBody)  called with the decoded success body, for a
//                              caller that reads the outcome of its own click
//                              (the loader home's CLEAR message); a per-click
//                              answer is the reply's, not an event's, which
//                              would reach every station watching the cell.
//   opts.onRefused(msg)        called with a refusal's words in place of the
//                              error toast, for a caller that shows them
//                              where the operator tapped.
export async function postAction(url, body, loadView, opts) {
    // A tap whose ask is still out with Core is held: the same action on the
    // same node is not sent again until Core can no longer act on the first
    // (ASK_HOLD_MS). The answer redraws the tile when it lands.
    const held = pendingAsks.get(url);
    if (held && held.until > Date.now()) {
        toast(held.notice, 'info', STATION_TOASTS);
        return false;
    }
    pendingAsks.delete(url);
    try {
        const res = await fetchWithTimeout(url, {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify(body || {})
        }, POST_TIMEOUT_MS);
        if (!res.ok) {
            const text = await res.text();
            let parsed = null;
            try { parsed = JSON.parse(text); } catch { parsed = null; }
            // An empty answer (a panic's 500 through Recoverer) still says
            // something: the HTTP door's words (shared/http.js sentence).
            let msg = (parsed && parsed.error) || text.trim() ||
                (res.status >= 500 ? 'Server error (' + res.status + ')' : 'Refused (' + res.status + ')');
            // chi's default unmatched-route response is a bare "404 page
            // not found". That happens when the URL was built with a
            // missing/zero param (e.g. confirm-delivery/0 from a half-built
            // complex order). Map it to an actionable message instead.
            if (res.status === 404) {
                msg = 'Order not found — refresh and try again';
            }
            // A refusal may carry an inline exit (an armed changeover blocking a
            // material request): a sticky toast's button runs the exit and then
            // re-issues this request. The button is dead while both are out, the
            // toast goes when they are answered (notice.js awaits the promise),
            // and its × leaves the refusal unanswered.
            const exit = parsed && parsed.exit;
            if (exit && exit.url && exit.label) {
                const takeExit = async () => {
                    const took = await postAction(exit.url, {}, null);
                    if (took) await postAction(url, body, loadView);
                };
                toast(msg, 'error', Object.assign({ sticky: true, action: { label: exit.label, onClick: takeExit } }, STATION_TOASTS));
                return false;
            }
            // An ADVISORY refusal is the system working: the request was
            // declined because what it asked for is already under way. Red
            // says "something is broken and you must act", and the only
            // correct action here is to wait — so a notice, and the view
            // still refreshes because the state it reports did change.
            if (parsed && parsed.notice) {
                toast(msg, 'info', STATION_TOASTS);
                if (loadView) await loadView();
                return false;
            }
            if (opts && typeof opts.onRefused === 'function') {
                opts.onRefused(msg);
                return false;
            }
            toast(msg, 'error', STATION_TOASTS);
            return false;
        }
        // 202 pending: the tap went to Core as an ask and Core had not
        // answered within the tap's wait. Not an error and not a done: a
        // notice, and the action held until Core can no longer act on it.
        if (res.status === 202) {
            let parsed = null;
            try { parsed = await res.clone().json(); } catch { parsed = null; }
            if (parsed && parsed.pending) {
                pendingAsks.set(url, { notice: parsed.notice, until: Date.now() + ASK_HOLD_MS });
                toast(parsed.notice, 'info', STATION_TOASTS);
                if (loadView) await loadView();
                return true;
            }
        }
        if (opts && typeof opts.onResult === 'function') {
            // Read before the refresh so a caller can compare against what it
            // asked for; failures here must not swallow the refresh.
            try {
                opts.onResult(await res.clone().json());
            } catch (e) {
                console.error('postAction onResult', url, e);
            }
        }
        if (loadView) await loadView();
        return true;
    } catch (err) {
        console.error('postAction', url, err);
        toast(err && err.name === 'AbortError' ? 'No answer — check the board before trying again' : 'Network error', 'error', STATION_TOASTS);
        return false;
    }
}

// withQueueCause appends Core's queue-cause sentence to a status label, beside
// whatever the surface already said: the status word stays and is not renamed,
// and no cause returns the label untouched (no dangling dash).
// PIN: TestJSUnits/operator-queue-cause.test.js
// Core's queue-reason formatter builds the sentence once, from the structured
// cause (queue_code and queue_cause carry the analytic signal; this the human
// one), and OrderUpdate pushes it to the Edge order row, which nothing here
// rebuilds. The Edge writes it apart from the status (SetOrderQueueReason), so
// it lands even when the status push itself was refused.
export function withQueueCause(label, order) {
    const cause = order && order.queue_reason;
    return cause ? label + ' — ' + cause : label;
}

// queueCauseWords is Core's queue-cause sentence as the operator reads it:
// the leading "Step N:" plan position stripped. A step number is dispatch
// machinery the operator never acts on — the step context rides in the
// status line's order id — and without it the cause is one clean phrase
// ("Waiting for a slot at SYN_MARKET"). A sentence with no step prefix
// returns whole. PIN: TestJSUnits/order-status-label.test.js
export function queueCauseWords(cause) {
    if (!cause) return '';
    const m = /^Step \d+:\s*(.+)$/.exec(cause);
    return m ? m[1] : cause;
}

// distinctQueueCauses returns the cause sentences across a set of parked
// orders, in first-seen order, with duplicates dropped. A swap pair parked for
// the same reason has one reason, not two identical lines.
//
// Orders with no cause contribute nothing rather than a blank entry: the count
// line already says how many are parked, and an empty line would read as a
// cause nobody can name.
export function distinctQueueCauses(orders) {
    const out = [];
    (orders || []).forEach(function(o) {
        const cause = o && o.queue_reason;
        if (cause && out.indexOf(cause) === -1) out.push(cause);
    });
    return out;
}

// formatETA renders an order's ETA (a server instant, read against serverNow)
// as an operator-facing phrase:
//   < 45s   → "Arriving"
//   45–90s  → "ETA: ~1 min"
//   ≥ 90s   → "ETA: ~N min" rounded to the nearest whole minute
//   overdue by > 60s → "Running late" (overdue: true, the amber pill)
// No sub-minute precision past the first bucket. An order with no ETA yet
// (Core has not stamped one) returns empty: true, and the caller shows
// nothing rather than a placeholder. It lives here because the node grid's
// pill and the modal's waiting label both use it.
export function formatETA(etaStr) {
    if (!etaStr) return { text: '', overdue: false, empty: true };
    const etaMs = Date.parse(etaStr);
    if (isNaN(etaMs)) return { text: '', overdue: false, empty: true };
    const remainingSec = (etaMs - serverNow()) / 1000;
    const graceSec = 60;
    if (remainingSec < -graceSec) {
        return { text: 'Running late', overdue: true };
    }
    if (remainingSec < 45) {
        return { text: 'Arriving', overdue: false };
    }
    if (remainingSec < 90) {
        return { text: 'ETA: ~1 min', overdue: false };
    }
    const mins = Math.round(remainingSec / 60);
    return { text: 'ETA: ~' + mins + ' min', overdue: false };
}

// ── the status line's leg sentence ──────────────────────────────────────────

// typeWords says an order's type the way the operator reads it (the raw
// values are engine-speak: complex, move, retrieve, retrieve_empty).
// PIN: TestJSUnits/order-status-label.test.js
const ORDER_TYPE_WORDS = {
    complex: 'Complex',
    move: 'Move',
    retrieve: 'Retrieve',
    retrieve_empty: 'Retrieve empty',
};

// statusWords says an order's status in plain words, one per live status
// (order-status.js isActive = not terminal). faulted rides the badge ink and
// delivered the green of [READY]; the rest read the tile's own dot hue, so
// the modal's sentence sits in the colour the board already taught.
// PIN: TestJSUnits/order-status-label.test.js
const ORDER_STATUS_WORDS = {
    pending: 'Pending',
    acknowledged: 'Accepted',
    queued: 'Queued',
    dispatched: 'Dispatched',
    in_transit: 'In transit',
    staged: 'Staged',
    reshuffling: 'Reshuffling',
    faulted: 'Faulted',
    delivered: 'Delivered',
};

// STATUS_COLORS is the colour of one order's sentence, the tile's status dot
// for each status (shared/tokens.css's unified order-status palette P13) —
// the words and their pill on the board already teach these hues. Faulted
// reads the badge ink (deep orange, needs a human), not its pale dot.
// PIN: TestJSUnits/order-status-label.test.js
export const STATUS_COLORS = {
    pending: 'var(--status-pending-dot)',
    acknowledged: 'var(--status-queued-dot)',
    queued: 'var(--status-queued-dot)',
    dispatched: 'var(--status-dispatched-dot)',
    in_transit: 'var(--status-in-transit-dot)',
    staged: 'var(--status-staged-dot)',
    reshuffling: 'var(--status-reshuffling-dot)',
    faulted: 'var(--status-faulted-ink)',
    delivered: 'var(--status-delivered-dot)',
};

// orderStatusLabel is one order's sentence for the modal's status line:
//   Complex: Queued — Step 2: Order 13619 Waiting for a slot at SMN_018
// The type and status lead, the operator's own order id rides inside Core's
// cause sentence, and the place the cause names reads the view's destination
// word — the node group with its concrete node in parens when the leg's
// steps carry both — so a parked leg names where it waits, not a bare group.
// A faulted order carries its fault line instead of a cause. An order with
// neither says the type and status alone.
// PIN: TestJSUnits/order-status-label.test.js
export function orderStatusLabel(order) {
    if (!order) return '';
    const type = ORDER_TYPE_WORDS[order.order_type] || order.order_type;
    const status = ORDER_STATUS_WORDS[order.status] || order.status;
    let label = type + ': ' + status;
    if (order.queue_reason) {
        label += ' — ' + causeWithId(order.queue_reason, order.id);
        label = withDestination(label, order);
    } else if (order.fault_line) {
        label += ' — ' + order.fault_line;
    }
    return label;
}

// causeWithId splices the operator's order id into Core's cause sentence,
// after its step prefix when it has one:
//   "Step 2: Waiting for a slot at SYN_MARKET"
//     → Step 2: Order 13619 Waiting for a slot at SYN_MARKET
//   "Waiting for material: ASSY in SYN_MARKET"
//     → Order 13619 Waiting for material: ASSY in SYN_MARKET
// PIN: TestJSUnits/order-status-label.test.js
function causeWithId(cause, id) {
    const m = /^(Step \d+:\s*)(.+)$/.exec(cause);
    if (m) return m[1] + 'Order ' + id + ' ' + m[2];
    return 'Order ' + id + ' ' + cause;
}

// withDestination rewrites the place an order's label waits at — the "at
// <name>" tail of Core's slot-wait sentence — to the view's destination word
// when that is more specific: the group with its concrete node in parens,
// "SYN_MARKET (SMN_003)". A material sentence ("Waiting for material: ASSY in
// SYN_MARKET") names where the material WAITS, the source, and stays as Core
// said it; only a slot wait names the leg's own place. The candidates are the
// order's delivery_node and, off the destination word, its group and node
// names. A label with no destination to add, or where the names agree,
// returns unchanged. PIN: TestJSUnits/order-status-label.test.js
function escapeRegExp(s) {
    return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}
function withDestination(label, order) {
    const dest = order.destination;
    if (!dest || dest === order.delivery_node) return label;
    const m = /^(.+) \((.+)\)$/.exec(dest);
    const names = [order.delivery_node];
    if (m) { names.push(m[1], m[2]); } else { names.push(dest); }
    for (const name of names) {
        if (!name) continue;
        // "at <name>" and the name must end there: the character after it
        // must not continue a word, so "SMN_018" does not match "SMN_0181".
        const hit = new RegExp('at ' + escapeRegExp(name) + '(?![A-Za-z0-9_])').exec(label);
        if (!hit) continue;
        const at = hit.index;
        return label.slice(0, at + 3) + dest + label.slice(at + 3 + name.length);
    }
    return label;
}
