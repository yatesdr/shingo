// operator-window-state.js: the one source of a loader or unloader WINDOW's
// state on the operator board. One phase derivation and one per-role word
// table (ROLE_WORDS), so the header badge and the per-payload cards tell the
// same story and the loader/unloader wording lives in one place. Import-free,
// so it unit-tests under plain Node (the test strips `export` and runs it in
// a vm); rendering (the DOM, coverage badges, idle-card hiding) stays in
// operator-render.js, which consumes this. The test holds the incident cases:
// a consume EMPTY bin is a SWAP, not a produce-style LOAD; a produce empty
// with demand is LOAD now, not QUEUED; an agnostic blank-payload empty lights
// every allowed payload and stamps no card QUEUED.
// PIN: TestJSUnits/operator-window-state.test.js

'use strict';

// WINDOW_ACTIVE_STATUSES is the order statuses still in the live lifecycle
// (not terminal), the window cards' active filter. It mirrors order-status.js
// isActive, and a Go test holds it to the protocol's non-terminal set, so an
// order in any live status counts as demand on a card as it does in the modal.
// PIN: TestWindowStateActiveStatusesAgreeWithProtocol
export const WINDOW_ACTIVE_STATUSES = [
    'acknowledged', 'delivered', 'dispatched', 'faulted', 'in_transit',
    'pending', 'queued', 'reshuffling', 'sourcing', 'staged', 'submitted',
];

// isActiveStatus: an order still in the live lifecycle (non-terminal). Mirrors
// order-status.js isActive. Kept as the call site for readability; the const
// above is the drift-pinned source of truth.
export function isActiveStatus(s) {
    return WINDOW_ACTIVE_STATUSES.indexOf(s) !== -1;
}

// ROLE_WORDS centralizes every loader↔unloader wording difference. A loader awaits an
// EMPTY bin to fill; an unloader awaits a FULL bin to pull. This table is the one
// place those words differ — change a label here, both the header and the cards follow.
export const ROLE_WORDS = {
    produce: { awaiting: 'BIN', present: 'LOADED', actVerb: 'load' },
    consume: { awaiting: 'FULL', present: 'FULL', actVerb: 'unload' },
};

function words(role) { return ROLE_WORDS[role] || ROLE_WORDS.produce; }

// windowRole is the role a loader window is worked in, the one read of it on
// the glass: 'consume' at a window of a two-stage unloader's stage 2
// (tile.loader.takes_bare: a produce loader, worked as an unloader all the
// same), else the loader's role; undefined on a tile with no loader. It lives
// here so this file stays import-free: operator-board-model.js's tileRole and
// the modal read it through tileRole, this file directly.
export function windowRole(entry) {
    const loader = (entry && entry.loader) || null;
    if (!loader) return undefined;
    return loader.takes_bare ? 'consume' : loader.role;
}

// nodeFacts derives the role-neutral node-level facts from one station node view
// (a loader tile). The per-card model and the header both build on these, so
// they agree about what is physically at the window. The role is the window's
// (windowRole, from tile.loader): a loader tile carries no claim.
export function nodeFacts(entry) {
    const role = windowRole(entry);
    const bs = entry.bin_state || {};
    const activeOrders = (entry.orders || []).filter(function (o) { return isActiveStatus(o.status); });
    const binPresent = !!bs.occupied;
    const binEmpty = binPresent && !bs.payload_code;
    const binLoaded = binPresent && !!bs.payload_code;
    return {
        role: role,
        binPresent: binPresent,
        binEmpty: binEmpty,
        binLoaded: binLoaded,
        binPayload: bs.payload_code || '',
        activeOrders: activeOrders,
        hasDemand: activeOrders.length > 0,
        // consume-role swap affordances (a loaded full to pull / an empty to return)
        canClearLoaded: role === 'consume' && binLoaded,
        canSwapEmpty: role === 'consume' && binEmpty,
        // produce: an empty bin parked with no order yet is still loadable
        canLoadEmpty: binEmpty && activeOrders.length === 0,
    };
}

// isOwnEmptyOut reports whether order o is this CONSUME node's own empty-out:
// a move whose source_node is this node. The empty-out names no part, so it is
// attributed by where it leaves FROM; matched by payload_code it would drop from
// every card while its carrier leaves. Nothing broader: a blank move arriving at
// a produce home, or from another node, is not this node's carrier leaving.
// PIN: TestJSUnits/operator-window-state.test.js (cases 24 to 27)
export function isOwnEmptyOut(entry, o) {
    const coreNode = (entry.node && entry.node.core_node_name) || '';
    return windowRole(entry) === 'consume' && coreNode !== '' &&
        o.order_type === 'move' && o.source_node === coreNode;
}

// emptyCarrierHeld reports whether the empty carrier standing on this node is
// promised to an order that has not delivered yet: a live row on the node that
// leaves FROM it (a home's clear, its parent and the move of the emptied
// carrier, which Core pushes here) at any status short of delivered, the
// line's demand aside (leavesAsDemand). Core refuses a LOAD onto such a carrier
// (refuseHeldCarrierTx), so the board offers none; that check is the backstop
// for a direct post. A labelled carrier does not ask: the Edge refuses its LOAD
// itself (loadOntoLabelledCarrier). A delivered row has given its hold up.
export function emptyCarrierHeld(entry) {
    const bs = entry.bin_state || {};
    const coreNode = (entry.node && entry.node.core_node_name) || '';
    if (!bs.occupied || bs.payload_code || coreNode === '') return false;
    const short = function (n) { return String(n || '').replace(/^.*\./, ''); };
    return (entry.orders || []).some(function (o) {
        return isActiveStatus(o.status) && o.status !== 'delivered' && short(o.source_node) === short(coreNode) &&
            !leavesAsDemand(entry, o);
    });
}

// leavesAsDemand reports whether a row leaving a home is the line's demand
// riding on it, not the home's clear: a move that names its part and delivers
// to another node. The clear's rows name no part (the emptied carrier's move)
// or come back to the home (its parent). Demand holds no carrier until Core
// issues it holding the loaded one, so it neither holds the empty nor reads as
// a clear in flight. PIN: TestJSUnits/operator-window-state.test.js (case 28)
export function leavesAsDemand(entry, o) {
    const coreNode = (entry.node && entry.node.core_node_name) || '';
    const short = function (n) { return String(n || '').replace(/^.*\./, ''); };
    return !!o.payload_code && short(o.source_node) === short(coreNode) && short(o.delivery_node) !== short(coreNode);
}

// forAnotherWindow reports whether a row on a window's tile has neither end
// here: a request's order is on the tile that asked, and Core sent its bin to
// another window of the loader.
// PIN: TestJSUnits/operator-loader-station.test.js, section 2
export function forAnotherWindow(entry, o) {
    const coreNode = (entry.node && entry.node.core_node_name) || '';
    const short = function (n) { return String(n || '').replace(/^.*\./, ''); };
    return !!o.delivery_node && short(o.delivery_node) !== short(coreNode) && short(o.source_node) !== short(coreNode);
}

// CLEAR_RUNNING is a loader home's words while its clear runs and the emptied
// carrier still stands on it: the job, in place of a LOAD the carrier's order
// would have refused. The board's card and the home's panel both say it.
export const CLEAR_RUNNING = 'Robot on its way for the empty · partial follows';

// clearRunning reports whether a home's clear is running with its empty still
// on it: the empty is held (emptyCarrierHeld) and a live move delivers TO the
// node (Core pushes the clear's parent, home to home, and the partial's move,
// spot to home). A loader's own moves leave a home and do not deliver to it.
export function clearRunning(entry) {
    if (!emptyCarrierHeld(entry)) return false;
    const coreNode = (entry.node && entry.node.core_node_name) || '';
    const short = function (n) { return String(n || '').replace(/^.*\./, ''); };
    return (entry.orders || []).some(function (o) {
        return o.order_type === 'move' && isActiveStatus(o.status) && short(o.delivery_node) === short(coreNode);
    });
}

// cardModel computes the rendered state of one (window × payload) card: the
// status tag, the detail line, the click action and the load-now flag. Its
// precedence encodes the incident cases the file's header names.
export function cardModel(entry, code) {
    const f = nodeFacts(entry);
    const role = f.role;
    const w = words(role);

    const payloadOrders = f.activeOrders.filter(function (o) {
        return o.payload_code === code || isOwnEmptyOut(entry, o);
    });
    // Agnostic blank-payload demand: an empty parked with general (untagged)
    // demand lights every allowed payload so the operator picks the carrier,
    // but not once a bin is loaded or an order carries a specific code (else
    // every tile reads QUEUED).
    const hasPayloadDemand = payloadOrders.length > 0 ||
        (f.binEmpty && f.hasDemand && f.activeOrders.every(function (o) { return !o.payload_code; }));
    const payloadActive = hasPayloadDemand || (f.binEmpty && f.hasDemand);
    const payloadDelivered = payloadOrders.some(function (o) { return o.status === 'delivered'; });
    // acknowledged is Core's intake ack (the fleet accepted the order, before
    // dispatch), not a moving robot, so it renders as its own step. The transit
    // bucket is in_transit and dispatched.
    const payloadInTransit = payloadOrders.some(function (o) { return o.status === 'in_transit' || o.status === 'dispatched'; });
    const payloadAcknowledged = payloadOrders.some(function (o) { return o.status === 'acknowledged'; });
    const loadNow = f.binEmpty && hasPayloadDemand;
    const canClearThisPayload = f.canClearLoaded && f.binPayload === code;

    // waitingOnRobot marks the one card state that is a downtime signal, not an
    // operator cue: a call queued for this payload with nothing delivered, in
    // transit or acknowledged, and no empty parked to load (LOAD is actionable
    // now; ACKNOWLEDGED has the fleet on it). The QUEUED branch below sets it;
    // a held carrier clears it.
    let waitingOnRobot = false;

    // Status tag, in precedence order: the order encodes the incident cases (a
    // consume empty is caught as SWAP before the produce LOAD fallback).
    let statusText;
    if (payloadDelivered) statusText = 'DELIVERED';
    else if (canClearThisPayload) statusText = 'SWAP';
    else if (f.canSwapEmpty) statusText = 'SWAP';
    else if (payloadInTransit) statusText = 'IN TRANSIT';
    else if (payloadAcknowledged) statusText = 'ORDER ACCEPTED';
    else if (loadNow) statusText = 'LOAD';
    else if (hasPayloadDemand) { statusText = 'QUEUED'; waitingOnRobot = true; }
    else if (f.canLoadEmpty) statusText = 'LOAD';
    else statusText = 'NO DEMAND';

    // Detail line. The role-specific verbs come from ROLE_WORDS, not inline ternaries.
    let detail;
    if (payloadDelivered) detail = 'Tap to ' + w.actVerb;
    else if (canClearThisPayload) detail = 'Loaded bin parked — tap to swap';
    else if (f.canSwapEmpty) detail = 'Empty bin parked — tap to swap';
    else if (f.binEmpty && (payloadInTransit || hasPayloadDemand)) detail = 'Empty bin at node — tap to load';
    else if (payloadInTransit) detail = 'Robot en route';
    else if (payloadAcknowledged) detail = 'Waiting for a robot to be dispatched';
    else if (hasPayloadDemand) detail = 'Waiting for robot';
    else if (f.canLoadEmpty) detail = 'Empty bin parked — tap to load';
    else detail = 'No threshold signal';

    // Action (what the tap does), role-gated. A LOADER acts on a delivered empty
    // directly, the tap being the receipt, without bin_state showing the bin yet
    // (that telemetry lags the order), as the unloader acts on a delivered order.
    // An empty an unfinished order holds is not loadable (emptyCarrierHeld): the
    // card says the clear's job or that the empty is held, and offers no act.
    const held = role === 'produce' && emptyCarrierHeld(entry);
    if (held) {
        const running = clearRunning(entry);
        statusText = running ? 'CLEARING' : 'HELD';
        detail = running ? CLEAR_RUNNING : 'Held for an order — load after it leaves';
        waitingOnRobot = false;
    }
    const canLoad = !held && role === 'produce' && (payloadDelivered || (f.binEmpty && payloadActive) || f.canLoadEmpty);
    const canUnload = canClearThisPayload || f.canSwapEmpty || (payloadDelivered && role === 'consume');
    const action = canLoad ? 'load' : (canUnload ? 'unload' : '');

    // badgeOrder is the single order the corner badge describes, picked with the
    // precedence the badge's colour uses (delivered, in transit, first queued),
    // so its colour and its text describe the same order when a payload has
    // more than one in flight.
    const badgeOrder = payloadOrders.find(function (o) { return o.status === 'delivered'; }) ||
        payloadOrders.find(function (o) { return o.status === 'in_transit' || o.status === 'dispatched'; }) ||
        payloadOrders[0];

    // queueReason is Core's own blocking sentence, mirrored onto the Edge order
    // (domain.Order's QueueReason) and drawn by the operator modal too, so the
    // board says why nothing is coming without a tap. Core fills it only while
    // the order is queued, so it is read from whichever order carries one.
    const reasoned = payloadOrders.find(function (o) { return !!o.queue_reason; });
    // waitingSince is the OLDEST order for the payload, not badgeOrder's timestamp:
    // the question a downtime alert answers is "how long has this cell been waiting",
    // which is the first unanswered call, not the most recent one.
    let waitingSince = '';
    for (let i = 0; i < payloadOrders.length; i++) {
        const created = payloadOrders[i].created_at;
        if (!created) continue;
        if (!waitingSince || Date.parse(created) < Date.parse(waitingSince)) waitingSince = created;
    }

    return {
        statusText: statusText, detail: detail, action: action, loadNow: loadNow && !held,
        // Queue-position badge facts (rendered by operator-render): only REAL per-payload
        // orders count — the agnostic blank-payload empty must not stamp a number on every card.
        queueCount: payloadOrders.length, delivered: payloadDelivered, inTransit: payloadInTransit,
        // sourceNode is where badgeOrder is pulling FROM — the supermarket or buffer
        // slot the carrier is coming out of. On a dedicated-positions board this replaces the
        // queue ordinal: each home is its own one-bin slot, so "3rd in the queue" says
        // nothing an operator can act on, while "which supermarket slot is feeding me"
        // does. Empty when no real per-payload order backs the card.
        sourceNode: (badgeOrder && badgeOrder.source_node) || '',
        // Downtime facts (see waitingOnRobot above). queueReason/waitingSince are
        // populated whenever the orders carry them, not only on a waiting card —
        // the flag decides escalation, these two only supply the words for it.
        waitingOnRobot: waitingOnRobot,
        queueReason: (reasoned && reasoned.queue_reason) || '',
        waitingSince: waitingSince,
    };
}

// headerModel computes the window header badge, text and inline colour. It reads
// the same facts the cards do (nodeFacts), so the badge agrees with every card.
// Physical bin first; with no bin yet, the inbound order, worded by role (a
// loader awaits an empty BIN, an unloader a FULL).
export function headerModel(entry) {
    const f = nodeFacts(entry);
    const w = words(f.role);
    if (f.binPresent) {
        if (f.binLoaded) return { text: w.present, color: 'background:#1a3a1a;color:#6f6' };
        return { text: 'EMPTY', color: 'background:#3a1a1a;color:#f88' };
    }
    if (f.activeOrders.some(function (o) { return o.status === 'delivered'; })) {
        return { text: w.awaiting + ' ARRIVED', color: 'background:#2a3a1a;color:#cf6' };
    }
    // A robot en route (in_transit, or dispatched, which reads the same) is
    // ARRIVING; an acknowledged order (the fleet accepted it, nothing moves)
    // falls through to AWAITING rather than say a bin is on its way.
    if (f.activeOrders.some(function (o) { return o.status === 'in_transit' || o.status === 'dispatched'; })) {
        return { text: w.awaiting + ' ARRIVING', color: 'background:#1a2a3a;color:#6cf' };
    }
    return { text: 'AWAITING ' + w.awaiting, color: 'background:#2a2a1a;color:#ff6' };
}
