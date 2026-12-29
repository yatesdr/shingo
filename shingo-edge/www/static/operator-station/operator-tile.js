// operator-tile.js: what a tile of the node grid says (tileView), a line's and a
// loader window's: its count or its word, its part, its level, one short status
// and whether the tile is filled. operator-render.js draws it. The loader board
// is not a grid of these (operator-board.js).
//
// FILLED MEANS A PERSON: blue ('act') where the operator has a move to make now,
// red ('stop') where nothing goes on until someone puts it right. Every other
// tile is dark, and its level is a bar.
//
// One status, the most important one, in this order; the panel has the rest:
//   1 blue   a robot or a bin waits on the operator
//   2 red    a bin a person must move off the spot; a robot that has faulted
//   3        a RELEASE pressed here, until its robot leaves; a robot on the move
//   4 amber  a loader that has said it has no parts for this line
//   5        a request Core has not taken, or an order in its queue
//   6 blue   a line run out that nothing will bring a bin to by itself
//   7 amber  auto-reorder and keep-staged held: the one pair said together
//   8        what is only good to know
//
// The last LOAD, CLEAR, PUSH or count here is said with that (entry.press): that
// it waits for Core, in place of the status, or under it on a red tile and on a
// line's blue one; or Core's refusal of it, in amber under the status.
// PIN: TestJSUnits/operator-tile.test.js

'use strict';

import { fillColor, formatETA } from './operator-util.js';
import { isActive, isPreDispatch } from './order-status.js';
import { emptyCarrierHeld, clearRunning } from './operator-window-state.js';
import { loaderOf, tileRole, takesBare, isUnloaderWindow, tileCount, tilePart } from './operator-board-model.js';

const act = function (say) { return { kind: 'act', says: [{ text: say }] }; };
const stop = function (say) { return { kind: 'stop', says: [{ text: say }] }; };
const amber = function (words) {
    return { kind: '', says: words.map(function (w) { return { text: w, warn: true }; }) };
};
const quiet = function (say) { return { kind: '', says: say ? [{ text: say }] : [] }; };

// tileView is the tile: {name, kind, count, word, of, parts, says, part, level}.
// word marks a count that is a word (NO BIN); says is its statuses, warn the
// amber ones; level is {pct, color}, null where there is none to show. card is
// the one button its panel offers (operator-modal.js cellCardAction), so the
// tile is blue for a RELEASE exactly when the panel has it; null for a loader.
export function tileView(entry, card) {
    const claim = entry.active_claim;
    const loader = loaderOf(entry);
    const runtime = entry.runtime || {};
    const left = runtime.remaining_uop_cached != null ? runtime.remaining_uop_cached : 0;
    const status = withSaid(withPress(loader ? windowStatus(entry) : lineStatus(entry, card), entry.press, !loader),
        [entry.release_press, entry.request_press, entry.start_refused && { text: 'Changeover not started', refused: true }]);
    const tile = { name: entry.node.name, kind: status.kind, says: status.says, of: '', parts: '', level: null };
    if (loader) {
        tile.count = windowWord(entry, left);
        tile.word = true;
        tile.part = (entry.bin_state && entry.bin_state.bin_label) || '';
        return tile;
    }
    // NO BIN, not 0: a claimed node with no carrier bound has nothing to count,
    // and a bare 0 reads as a slot that has run out, which the operator acts on.
    const none = !!claim && runtime.active_bin_id == null;
    const pack = claim ? claim.uop_capacity : 0;
    const shown = tileCount(claim, left, pack, none, entry.bin_ratio);
    tile.word = !claim || none;
    tile.count = !claim ? '--' : (none ? 'NO BIN' : String(shown.count));
    tile.part = claim ? tilePart(entry) || 'Unassigned' : '';
    if (claim && pack > 0) {
        if (!none) tile.of = '/ ' + shown.capacity;
        const pct = none ? 0 : Math.max(0, Math.min(left / pack, 1));
        tile.level = { pct: Math.round(pct * 100), color: fillColor(pct, none ? 0 : left) };
    }
    tile.parts = shown.parts;
    return tile;
}

// withPress is a tile's status with what it says of the last press there. A
// window's blue is the move that was just made; a line's is another (a RELEASE,
// a request), and stands while a count waits.
function withPress(status, press, onLine) {
    if (!press) return status;
    const line = { text: press.text, warn: !!press.refused };
    if (press.refused || status.kind === 'stop' || (onLine && status.kind === 'act')) return { kind: status.kind, says: status.says.concat([line]) };
    return { kind: '', says: [line] };
}

// withSaid adds what the tile says of the last RELEASE, request and changeover's
// START at it. None is a press on the bin that stands here, which can still be
// loaded, sent or asked for, so the tile's own status stands.
function withSaid(status, said) {
    const lines = said.filter(Boolean).map(function (p) { return { text: p.text, warn: !!p.refused }; });
    return { kind: status.kind, says: status.says.concat(lines) };
}

// windowWord is what stands at a loader window: a home whose clear runs with its
// empty still on it reads CLEARING; no bin read at all (Core could not be asked)
// is COULD NOT LOOK, which is not NO BIN.
export function windowWord(entry, left) {
    const bin = entry.bin_state;
    if (bin && bin.payload_code) return bin.payload_code;
    if (tileRole(entry) === 'produce' && clearRunning(entry)) return 'CLEARING';
    if (left > 0) return 'LOADED';
    if (!bin) return 'COULD NOT LOOK';
    return bin.occupied ? 'EMPTY' : 'NO BIN';
}

function lineStatus(entry, card) {
    if (card && card.tile) return act(card.tile);
    if (entry.spot_blocked) return stop('Move bin off spot');
    const live = (entry.orders || []).filter(function (o) { return isActive(o.status) && !o.departed && !o.elsewhere; });
    if (live.some(hasFaulted)) return stop('Robot fault');
    const moving = moves(live, !!(entry.bin_state && entry.bin_state.occupied), card && card.pair);
    if (moving) return quiet(moving);
    if (entry.supply_refused_for_me && entry.supply_refused_for_me.answered) return amber(['No parts at loader']);
    if (entry.core_wait || live.some(function (o) { return o.awaits_core; })) return quiet('Request sent');
    if (live.some(waitsAtCore)) return quiet('In queue');
    if (card && card.enabled && runOut(entry)) return act('Tap to request');
    const held = [];
    if (entry.auto_reorder_chip) held.push('Auto-reorder ' + entry.auto_reorder_chip);
    if (entry.keep_staged_chip && entry.keep_staged_chip !== 'waiting') held.push('Keep-staged ' + entry.keep_staged_chip);
    if (held.length > 0) return amber(held);
    if (entry.count_waits) return quiet('Parts logged');
    if (entry.containment_flagged) return quiet('Goes to quality hold');
    if (entry.changeover_task) return quiet(entry.changeover_done ? 'Changeover done' : 'Changeover');
    if (entry.keep_staged_chip) return quiet('Keep-staged waiting');
    return quiet('');
}

// runOut reports whether a line's own card is the only thing that will bring it
// a bin: none on it, or a consume line's counted to nothing, and no automatic ask
// to come (a retry comes by itself). A changeover's positions are its own to
// fill, and REQUEST is refused there.
function runOut(entry) {
    const claim = entry.active_claim;
    const runtime = entry.runtime || {};
    if (!claim || entry.changeover_task) return false;
    const asks = claim.auto_reorder && (!entry.auto_reorder_note || entry.auto_reorder_chip === 'paused');
    const out = runtime.active_bin_id == null || (claim.role !== 'produce' && !(runtime.remaining_uop_cached > 0));
    return out && !asks;
}

function windowStatus(entry) {
    const bin = entry.bin_state || {};
    const drains = isUnloaderWindow(entry);
    if (drains && bin.occupied && bin.held_since) return quiet('Partial held');
    if (tileRole(entry) === 'consume' && bin.occupied && bin.payload_code) return act('Tap to clear');
    const here = short(entry.node.core_node_name);
    // An order that takes a bin away and has it is none of this window's.
    const live = (entry.orders || []).filter(function (o) {
        return isActive(o.status) && (bin.occupied || short(o.source_node) !== here || short(o.delivery_node) === here ||
            isPreDispatch(o.status));
    });
    if (!drains && tileRole(entry) === 'produce') {
        const landed = live.some(function (o) { return o.status === 'delivered' && short(o.delivery_node) === here; });
        if (!bin.payload_code && ((bin.occupied && !emptyCarrierHeld(entry)) || (!bin.occupied && landed))) return act('Tap to load');
        // Labelled, counted to nothing and with no move coming: LOAD is refused
        // until it is cleared (operator-modal.js loaderOffersClear).
        const left = entry.runtime && entry.runtime.remaining_uop_cached;
        if (bin.occupied && bin.payload_code && !bin.stocked && !(left > 0)) return act('Tap to clear');
    }
    if (live.some(hasFaulted)) return stop('Robot fault');
    const moving = moves(live, !!bin.occupied, null);
    if (moving) return quiet(moving);
    if (entry.ask_pending || live.some(function (o) { return o.awaits_core; })) return quiet('Request sent');
    // Its word is CLEARING (windowWord), which says it.
    if (tileRole(entry) === 'produce' && clearRunning(entry)) return quiet('');
    if (live.some(waitsAtCore)) return quiet('In queue');
    if (drains && bin.occupied) {
        if (bin.bare) return act(takesBare(entry) ? 'Tap to load' : 'Tap to send on');
        if (loaderOf(entry).pulled_directly) return quiet('Waits for the line');
        if (entry.assignment && entry.assignment.none_short) return quiet('No group is short');
        return act('Tap to push empty');
    }
    if (entry.containment_flagged) return quiet('Goes to quality hold');
    return quiet('');
}

function short(node) { return String(node || '').replace(/^.*\./, ''); }

// hasFaulted: a robot the fleet has given up on, not one it is replanning
// (fault_line, Core's sentence for both).
function hasFaulted(o) {
    return o.status === 'faulted' && String(o.fault_line || 'Replanning').indexOf('Replanning') !== 0;
}

// waitsAtCore: a live order with no robot yet and no bin landed.
function waitsAtCore(o) { return o.status !== 'delivered' && robotWords(o, false) === ''; }

// robotWords is what an order's robot is doing, or '' while it has none.
// binHere: a bin stands at the position, so a robot on its way may be bringing
// one or taking one, and an arrival time would be read as a bin's.
export function robotWords(o, binHere) {
    if (o.cancel_refused) return 'Not cancelled';
    if (o.cancel_sent) return 'Cancel sent';
    switch (o.status) {
        case 'faulted': return hasFaulted(o) ? 'Robot fault' : 'Robot replanning';
        case 'dispatched': return 'Robot coming';
        case 'staged':
            if (o.sent_home) return 'Robot going home';
            return o.release_sent || o.release_unsettled || o.release_waits ? 'Released' : 'Robot waiting';
        case 'in_transit': {
            if (binHere) return 'Robot on its way';
            const eta = formatETA(o.eta);
            if (eta.empty) return 'Bin on its way';
            if (eta.overdue) return 'Running late';
            return eta.mins ? 'Bin in ' + eta.mins + ' min' : 'Bin arriving';
        }
        default: return '';
    }
}

// moves is the one of a tile's robots to name: an order called off first, then a
// robot released here that still stands (Core may not have the release yet, and
// no RELEASE shows meanwhile), then a pair with one of its two robots here (pair:
// cellCardAction's), then the robot that will be here soonest, and last one that
// only waits.
// PIN: TestBoard_AReleaseReadsReleasedUntilItsRobotLeaves
function moves(live, binHere, pair) {
    const words = live.map(function (o) { return { o: o, say: robotWords(o, binHere) }; }).filter(function (w) { return !!w.say; });
    const off = words.find(function (w) { return w.o.cancel_refused; }) || words.find(function (w) { return w.o.cancel_sent; });
    if (off) return off.say;
    if (words.some(function (w) { return w.say === 'Released'; })) return 'Released';
    if (pair && pair.parked === 1 && pair.moving) {
        return pair.moving.awaits_core || !robotWords(pair.moving, binHere) ? '1 robot here, 1 in queue' : '1 robot here, 1 coming';
    }
    const order = { in_transit: 0, dispatched: 1, faulted: 2, staged: 3 };
    words.sort(function (a, b) {
        return order[a.o.status] - order[b.o.status] || (Date.parse(a.o.eta) || Infinity) - (Date.parse(b.o.eta) || Infinity);
    });
    return words.length > 0 ? words[0].say : '';
}
