// esc is the one escape for markup built by concatenation, quotes included:
// this modal puts payload codes and node names inside attributes.
import { esc } from '/static/shared/esc.js';
import { UOP_WORD, countReading, countSaid } from '/static/shared/count-words.js';
import { fillColor, formatETA, postAction, distinctQueueCauses, SENDS, stationID } from './operator-util.js';
import {
    confirmRefuseSupply, confirmUndoSupplyRefusal, REFUSE_LABEL, UNDO_LABEL,
} from './operator-supply-refusal.js';
import {
    getView, getSelectedNodeID, setSelectedNodeID,
    findNodeByID, isReplenishing,
} from './operator-state.js';
import { openLoadBin } from './operator-load-bin.js';
import { openReleasePrompt, closeReleasePrompt, releasePostsAtPress } from './operator-release.js';
import { isActive, isPreDispatch } from './order-status.js';
import { emptyCarrierHeld, forAnotherWindow, isOwnEmptyOut, clearRunning, CLEAR_RUNNING } from './operator-window-state.js';
import { loaderOf, tileRole, takesBare, partCodes, carriersOf, binsKnown, binSeen, loaderSeen, clearHighlight, replacePartialPart, bringHomeOf, pushOf, ratioFor, tileCount, tilePart } from './operator-board-model.js';
import { CORE_NOT_ANSWERED } from './operator-board-model.js';
import { robotWords } from './operator-tile.js';
import { boardActs, confirmUnloadSwap, confirmClearLoaderHome } from './operator-render.js';

const nodeModal = document.getElementById('node-modal');
const nodeModalContent = document.getElementById('node-modal-content');

let loadViewRef = null;
export function setModalLoadView(fn) { loadViewRef = fn; }

// ── Don't rebuild the modal out from under a finger ──────────────────────────
// renderModal ends in `nodeModalContent.innerHTML = html`, which replaces every
// button: a repaint between pointerdown and the click removes the element the
// press started on, so the browser sends no click and the tap is lost. The view
// changes many times a minute on a live line, so a repaint during a press is
// held (pendingEntry) and the last one applied after it. A press older than
// PRESS_MAX_MS is treated as ended (pressIsStale): a pointerup can go missing
// (a backgrounded tab, a gesture the kiosk shell takes), and a stuck press
// would freeze the modal on stale buttons.
// Scar: edge-www-modal-repaint-under-a-finger
const PRESS_MAX_MS = 2000;
let pressInFlight = false;
let pressStartedAt = 0;
let pendingEntry = null;

// drawnEntry is the tile the modal last drew, so the one a press on it means: the
// station's view can be newer while a repaint waits (pendingEntry), and a button
// that acts on the bin names the bin drawn (binSeen). drawnLoader is the
// screen's loader tiles as they stood then, which a request names (loaderSeen).
// PIN: TestJSUnits/operator-loader-station.test.js (section 28)
let drawnEntry = null;
let drawnLoader = [];

// NAMES is what a button that posts its url at the tap says of what the panel
// drew, by the last word of the url; one not listed names nothing.
// PIN: TestJSUnits/operator-safe-taps.test.js, operator-loader-station.test.js (section 28)
const NAMES = {
    'clear-bin': () => binSeen(drawnEntry),
    'quality-hold': () => binSeen(drawnEntry),
    // The cart on the outside, which stands at another node than the tile's.
    'send-back': () => ({ bin_id: drawnEntry.send_back.bin_id || 0, epoch: drawnEntry.send_back.epoch || 0 }),
    'request-empty': () => ({ seen: drawnLoader }),
    'request-full': () => ({ seen: drawnLoader }),
};

function pressIsStale() {
    return pressInFlight && (Date.now() - pressStartedAt) > PRESS_MAX_MS;
}

nodeModalContent.addEventListener('pointerdown', () => {
    pressInFlight = true;
    pressStartedAt = Date.now();
});

// Second valve: if the page is hidden or loses focus mid-press, the matching
// pointerup will never be seen here.
for (const evt of ['visibilitychange', 'blur']) {
    window.addEventListener(evt, () => { pressInFlight = false; });
}

// pointerup on window (not the modal) so a press that drags off the button
// still clears. The deferred repaint runs in a later task via setTimeout: click
// is dispatched synchronously after pointerup, so repainting inline here would
// destroy the button before its own click fired — reintroducing the bug at the
// last possible moment.
for (const evt of ['pointerup', 'pointercancel']) {
    window.addEventListener(evt, () => {
        if (!pressInFlight) return;
        pressInFlight = false;
        setTimeout(() => {
            if (!pendingEntry) return;
            const entry = pendingEntry;
            pendingEntry = null;
            renderModal(entry);
        }, 0);
    });
}

// opening numbers each time the modal opens; 0 while it is closed. A request
// sent from the modal remembers the opening it came from and closes only that
// one when it answers (closeModalFrom): the modal can be closed mid-request,
// and another node's opened. PIN: TestJSUnits/operator-safe-taps.test.js
let openings = 0;
let opening = 0;

export function openModal(nodeID) {
    const entry = findNodeByID(nodeID);
    if (!entry) return;
    setSelectedNodeID(nodeID);
    opening = ++openings;
    renderModal(entry);
    nodeModal.classList.add('active');
}

// closeModal closes the modal and any release prompt in it.
export function closeModal() {
    setSelectedNodeID(null);
    nodeModal.classList.remove('active');
    opening = 0;
    closeReleasePrompt();
    // Drop any repaint that was waiting on a press: the modal it targeted is
    // gone, and applying it after a reopen would paint the previous node.
    pendingEntry = null;
}

// modalOpening is the opening on screen, 0 when the modal is closed.
export function modalOpening() {
    return opening;
}

// closeModalFrom closes the modal if it is still the opening a request came
// from.
export function closeModalFrom(from) {
    if (from && from === opening) closeModal();
}

// inWindow is how many parts the panel says are in the bin at a loader's window: the
// seat's count, or for a bin the seat does not have the count of the bins row, which the
// tile draws, with a LOAD that waits there; null where that row has none.
// PIN: TestJSUnits/operator-loader-station.test.js
function inWindow(bin, runtime, remaining) {
    const seats = runtime.active_bin_id;
    if (!bin || !bin.payload_code || seats === bin.bin_id || (seats == null && remaining > 0)) return remaining;
    return typeof bin.display_uop === 'number' ? bin.display_uop : null;
}

export function renderModal(entry) {
    // A press is in flight — defer, so the button under the finger survives
    // long enough to fire its click (the block above PRESS_MAX_MS).
    // A stale press (no pointerup ever arrived) releases the hold rather than
    // freezing the modal.
    if (pressIsStale()) {
        pressInFlight = false;
    }
    if (pressInFlight) {
        pendingEntry = entry;
        return;
    }
    drawnEntry = entry;
    drawnLoader = loaderSeen((getView() || {}).nodes);
    // A loader tile carries its loader and no claim; every other tile its claim.
    const claim = entry.active_claim;
    const loader = loaderOf(entry);
    const runtime = entry.runtime || {};
    const remaining = runtime.remaining_uop_cached != null ? runtime.remaining_uop_cached : 0;
    const capacity = claim ? claim.uop_capacity : 0;
    const pct = capacity > 0 ? Math.min(remaining / capacity, 1) : 0;
    const task = entry.changeover_task;
    const btn = claim && !loader && !entry.child_of_node ? cellCardAction(entry, claim, remaining) : null;

    let html = '';

    html += '<div class="modal-header">';
    html += '<div class="modal-node-name">' + esc(entry.node.name) + '</div>';

    if (loader) {
        const binState = entry.bin_state;
        const binLabel = binState && binState.bin_label ? binState.bin_label : 'No bin';
        const binPayload = binState && binState.payload_code ? binState.payload_code : '';
        const roleLabel = tileRole(entry) === 'produce' ? 'Loader' : 'Unloader';
        html += '<div class="modal-payload">' + roleLabel + ' - Bin: ' + esc(binLabel) + (binPayload ? ' (' + esc(binPayload) + ')' : '') + '</div>';
        html += '<div class="modal-fill-row">';
        const held = inWindow(binState, runtime, remaining);
        if (held !== null) {
            const loaded = countSaid(held, ratioFor((getView() || {}).load_templates, entry, binPayload), held + ' UoP');
            html += '<div class="modal-fill-text" style="font-size:18px;font-weight:600">' + (held > 0 ? 'LOADED (' + esc(loaded) + ')' : 'EMPTY') + '</div>';
        }
        html += '</div>';
    } else {
        const binState = entry.bin_state;
        const binLabel = binState && binState.bin_label ? ' - Bin: ' + esc(binState.bin_label) : '';
        html += '<div class="modal-payload">' + esc(claim ? tilePart(entry) || 'Unassigned' : 'No claim') + binLabel + '</div>';
        html += '<div class="modal-fill-row">';
        html += '<div class="modal-fill-bar"><div class="modal-fill-level" style="width:' + Math.round(pct * 100) + '%;background:' + fillColor(pct, remaining) + '"></div></div>';
        // UoP big, the parts small beside them, above a ratio of 1 (tileCount).
        const shown = tileCount(claim, remaining, capacity, false, entry.bin_ratio);
        html += '<div class="modal-fill-text">' + shown.count + ' / ' + shown.capacity +
            (shown.parts ? ' <span class="os-count-parts">' + esc(shown.parts) + '</span>' : '') + '</div>';
        html += '</div>';

        // Active lineside chips — operator-pulled parts on the current style.
        const activeBuckets = entry.lineside_active || [];
        if (activeBuckets.length > 0) {
            html += '<div class="os-lineside-active-row">';
            html += '<div class="os-lineside-label">Lineside</div>';
            html += '<div class="os-lineside-chips">';
            activeBuckets.forEach(function(b) {
                const pile = countReading(b.qty || 0, ratioFor((getView() || {}).load_templates, entry, b.payload_code));
                html += '<span class="os-lineside-chip active">' +
                    esc(b.payload_code) + ': <strong>' + pile.big + (pile.split ? ' ' + UOP_WORD : '') + '</strong>' +
                    (pile.split ? ' <span class="os-count-parts">' + esc(pile.small) + '</span>' : '') + '</span>';
            });
            html += '</div></div>';
        }

        // Stranded chips — what active piles had left at a cutover. A count
        // anomaly, not parts on the bench: they never drain or count.
        const strandedBuckets = entry.lineside_stranded || [];
        if (strandedBuckets.length > 0) {
            html += '<div class="os-lineside-stranded-row">';
            html += '<div class="os-lineside-label stranded">Count anomaly at cutover</div>';
            html += '<div class="os-lineside-chips">';
            strandedBuckets.forEach(function(b) {
                html += '<span class="os-lineside-chip stranded">' +
                    esc(b.payload_code) + ': ' + esc(countSaid(b.qty || 0, ratioFor((getView() || {}).load_templates, entry, b.payload_code), String(b.qty || 0))) + '</span>';
            });
            html += '</div></div>';
        }
    }

    // A live order on the tile counts as well as the runtime pointer: a loader
    // home's clear is Core's and sets no pointer.
    // PIN: TestJSUnits/operator-modal-clear-running.test.js
    if (isReplenishing(entry) || (entry.orders || []).some(o => isActive(o.status))) {
        const said = ordersSaid(entry, btn ? btn.label : '');
        if (said) html += '<div class="modal-status">' + said + '</div>';
    } else {
        html += '<div class="modal-status">No active orders</div>';
    }

    if (task) {
        html += '<div class="modal-co-info">[CO] Changeover: ' + esc(task.situation) + ' - ' + esc(task.state) + '</div>';
    }
    html += '</div>'; // close header

    html += panelRows(entry).map(function (r) { return panelRow(r, entry.node.id); }).join('');

    // Actions, a state machine showing the next step in the cycle:
    // Consume:  IDLE → REQUEST MATERIAL → (stage) → RELEASE → (drop) → CONFIRM
    // Produce:  the same, but REQUEST SWAP (the /finalize route) when the node
    //           has parts; the manifest count locks at RELEASE, not here.
    html += '<div class="modal-actions">';

    // A child tile is shown only because the node it extends is on this
    // station (a press-index position with no station of its own): it owns no
    // changeover task and no orders, so it offers no release, which would no-op
    // or act on the parent's work. It shows the relationship, not actions.
    if (entry.child_of_node) {
        html += '<div style="padding:12px 16px;border-radius:8px;background:#1a1a1a;border:1px solid #444;color:#aab;font-size:14px;line-height:1.5">' +
            'Indexed-over position of <strong>' + esc(entry.child_of_node) + '</strong>.' +
            '<div style="color:#888;font-size:12px;margin-top:4px">' +
            'The changeover moves a bin through this position. There is nothing to release here — ' +
            'work it from ' + esc(entry.child_of_node) + '.</div></div>';
    } else if (loader || claim) {
        if (loader) {
            const binState = entry.bin_state;
            const hasBin = binState && binState.occupied;
            const allowed = partCodes(entry);

            const activeOrders = (entry.orders || []).filter(o => isActive(o.status) && !forAnotherWindow(entry, o));
            const hasDemand = activeOrders.length > 0;
            const delivered = activeOrders.find(o => o.status === 'delivered');
            // acknowledged apart from in_transit: a robot en route (in_transit,
            // or dispatched) is IN TRANSIT; an acknowledged order (fleet
            // accepted, before dispatch) gets its own summary line.
            const inTransit = activeOrders.find(o => o.status === 'in_transit' || o.status === 'dispatched');
            const acknowledged = activeOrders.find(o => o.status === 'acknowledged');
            // Pre-dispatch by the predicate (isPreDispatch), not by literals,
            // so a waiting status is not left out of the demand card.
            const queued = activeOrders.filter(o => isPreDispatch(o.status));
            // A loader can fill a parked empty bin with no delivered L1: the
            // L1 can sit queued at Core (the dropoff-capacity gate) while the
            // bin is here, and a LOAD with no delivered L1 files the L2 itself
            // (engine afterLoad), so every card is clickable as if delivered.
            // Not while an unfinished order holds that empty (emptyCarrierHeld).
            const parkedEmptyAtLoader = tileRole(entry) === 'produce' &&
                hasBin && binState && !binState.payload_code && !emptyCarrierHeld(entry);

            // A full bin parked at an unloader needs no tap (it drains through
            // the PLC counters as parts are pulled), but its card says it is
            // here and ready rather than leave the demand looking unmet.
            const parkedFullPayload = (tileRole(entry) === 'consume' && hasBin && binState && binState.payload_code)
                ? binState.payload_code : null;

            html += '<div class="os-demand-queue">';
            html += '<div style="font-size:13px;color:#999;margin-bottom:8px;text-transform:uppercase;letter-spacing:1px">';
            html += tileRole(entry) === 'produce' ? 'Load Queue' : 'Unload Queue';
            html += '</div>';

            if (delivered) {
                html += '<div style="background:#1a3a1a;border:1px solid #2a5a2a;border-radius:6px;padding:10px;margin-bottom:10px;display:flex;align-items:center;gap:8px">';
                html += '<span style="font-size:14px;font-weight:700;color:#6f6">[READY]</span>';
                html += '<span style="color:#6f6;font-weight:600">Bin delivered - ready for ' + (tileRole(entry) === 'produce' ? 'loading' : 'unloading') + '</span>';
                html += '</div>';
            } else if (inTransit) {
                html += '<div style="background:#2a2a1a;border:1px solid #5a5a2a;border-radius:6px;padding:10px;margin-bottom:10px;display:flex;align-items:center;gap:8px">';
                html += '<span style="font-size:14px;font-weight:700;color:#ff6">[IN TRANSIT]</span>';
                html += '<span style="color:#ff6;font-weight:600">Robot in transit</span>';
                html += '</div>';
            } else if (acknowledged) {
                html += '<div style="background:#1a2a4a;border:1px solid #3a5a8a;border-radius:6px;padding:10px;margin-bottom:10px;display:flex;align-items:center;gap:8px">';
                html += '<span style="font-size:14px;font-weight:700;color:#8af">[ACKNOWLEDGED]</span>';
                html += '<span style="color:#8af;font-weight:600">Order accepted - awaiting dispatch</span>';
                html += '</div>';
            }
            if (queued.length > 0) {
                // A cause that holds one part alone stands under that part's card;
                // one that holds several is said here once. "Waiting", not
                // "queued": the set is isPreDispatch, pending and queued both.
                html += '<div class="os-demand-why">' + queued.length + ' order' + (queued.length > 1 ? 's' : '') + ' waiting</div>';
                distinctQueueCauses(queued.filter(function(o) { return !partCause(queued, allowed, o.payload_code); })).forEach(function(c) {
                    html += '<div class="os-demand-why">' + esc(c) + '</div>';
                });
            }

            // The node's own empty-out names no part, so it is matched by
            // source_node (isOwnEmptyOut), where the node has one row: with
            // several, lighting all would be a false IN TRANSIT on every part
            // (PIN: TestJSUnits/operator-modal-home-transit.test.js). With no
            // live order, a card is active only on an empty bin with demand.
            var nodeBinIsEmpty = !!(binState && binState.occupied && !binState.payload_code);
            var cards = allowed.map(function(code) {
                var orders = activeOrders.filter(function(o) {
                    return o.payload_code === code || (allowed.length === 1 && isOwnEmptyOut(entry, o));
                });
                var active = orders.length > 0 || (nodeBinIsEmpty && hasDemand && activeOrders.every(function(o) { return !o.payload_code; }));
                var since = Infinity;
                orders.forEach(function(o) {
                    var t = Date.parse(o.created_at);
                    if (!isNaN(t) && t < since) since = t;
                });
                return { code: code, orders: orders, active: active, since: since };
            });
            // The badge is a card's place in the queue by age: its oldest live
            // order first, a card with no order last, ties in the list's order.
            // PIN: TestJSUnits/operator-safe-taps.test.js
            var place = {};
            cards.filter(function(c) { return c.active; })
                .map(function(c, i) { return { c: c, i: i }; })
                .sort(function(a, b) { return (a.c.since - b.c.since) || (a.i - b.i); })
                .forEach(function(x, n) { place[x.c.code] = n + 1; });
            cards.forEach(function(card) {
                var code = card.code;
                var payloadOrders = card.orders;
                var isActive = card.active;
                var payloadDelivered = payloadOrders.find(function(o) { return o.status === 'delivered'; });
                // acknowledged apart from in_transit: a real transit order (or a
                // dispatched one) is IN TRANSIT, an acknowledged one its own
                // ACKNOWLEDGED step, not a moving robot.
                var payloadInTransit = payloadOrders.find(function(o) { return o.status === 'in_transit' || o.status === 'dispatched'; });
                var payloadAcknowledged = payloadOrders.find(function(o) { return o.status === 'acknowledged'; });
                // `submitted` sits beside the predicate, not in it: an
                // Edge-lifecycle word with no member in Core's pre-dispatch
                // chapter, so it has no place in PRE_DISPATCH_STATUSES.
                var payloadQueued = payloadOrders.find(function(o) { return isPreDispatch(o.status) || o.status === 'submitted'; });

                var parkedFullThisCode = parkedFullPayload === code;
                // Idle: with no bin and no order for this payload, a tap asks
                // Request Empty (produce) or Request Full (consume), so the
                // station can make demand where none flows in by itself. The
                // path (with /request-empty and /request-full) should go once
                // loader and unloader demand arrives on its own.
                var idleNoDemand = !hasBin && !payloadOrders.length && !hasDemand;
                // Not while the bins are not known: "no bin" is then nobody's
                // finding (PIN: TestJSUnits/operator-refresh.test.js). Nor at a
                // stage 2 (takesBare), which stage 1 feeds and nothing is asked
                // into (PIN: TestJSUnits/operator-loader-station.test.js, section 17).
                var canRequest = idleNoDemand && binsKnown(getView()) && !takesBare(entry);
                var clickable = !!payloadDelivered || parkedEmptyAtLoader || canRequest;
                var requestUrl = '';
                if (canRequest) {
                    requestUrl = tileRole(entry) === 'produce'
                        ? '/api/process-nodes/' + entry.node.id + '/request-empty|' + code
                        : '/api/process-nodes/' + entry.node.id + '/request-full|' + code;
                }
                var cardBg, cardBorder, cardOpacity, cardCursor;
                if (payloadDelivered) {
                    cardBg = '#1a3a1a'; cardBorder = '#2a5a2a'; cardOpacity = '1'; cardCursor = 'pointer';
                } else if (parkedEmptyAtLoader) {
                    cardBg = '#1a3a1a'; cardBorder = '#2a5a2a'; cardOpacity = '1'; cardCursor = 'pointer';
                } else if (parkedFullThisCode) {
                    cardBg = '#1a3a1a'; cardBorder = '#2a5a2a'; cardOpacity = '1'; cardCursor = 'default';
                } else if (payloadInTransit) {
                    cardBg = '#2a2a1a'; cardBorder = '#5a5a2a'; cardOpacity = '1'; cardCursor = 'default';
                } else if (payloadAcknowledged) {
                    cardBg = '#1a2a4a'; cardBorder = '#3a5a8a'; cardOpacity = '1'; cardCursor = 'default';
                } else if (isActive) {
                    cardBg = '#1a2a4a'; cardBorder = '#3a5a8a'; cardOpacity = '1'; cardCursor = 'default';
                } else if (canRequest) {
                    cardBg = '#1a1a1a'; cardBorder = '#555'; cardOpacity = '1'; cardCursor = 'pointer';
                } else {
                    cardBg = '#1a1a1a'; cardBorder = '#333'; cardOpacity = '0.5'; cardCursor = 'default';
                }
                var cardStyle = 'background:' + cardBg + ';border:1px solid ' + cardBorder + ';opacity:' + cardOpacity + ';cursor:' + cardCursor;
                html += '<div class="os-demand-card" style="border-radius:8px;padding:12px 16px;margin-bottom:8px;display:flex;align-items:center;justify-content:space-between;' + cardStyle + '"';
                if (clickable) {
                    if (canRequest && !payloadDelivered && !parkedEmptyAtLoader) {
                        html += ' data-sends="1" data-action="' + esc(requestUrl) + '"';
                    } else {
                        html += ' data-action="demand-card:' + esc(code) + '"';
                    }
                }
                html += '>';

                html += '<div style="display:flex;align-items:center;gap:12px">';
                if (isActive) {
                    html += '<span style="background:' + (payloadDelivered ? '#2a5a2a' : payloadInTransit ? '#5a5a2a' : '#3a5a8a') + ';color:#fff;border-radius:50%;width:28px;height:28px;display:flex;align-items:center;justify-content:center;font-weight:700;font-size:14px">' + place[code] + '</span>';
                } else {
                    html += '<span style="width:28px"></span>';
                }
                const partWaits = partCause(queued, allowed, code);
                const name = '<span style="font-size:18px;font-weight:600;color:' + (isActive ? '#fff' : '#666') + '">' + esc(code) + '</span>';
                html += partWaits ? '<div>' + name + '<div class="os-demand-why">' + esc(partWaits) + '</div></div>' : name;
                html += '</div>';

                var labelColor = payloadDelivered || parkedEmptyAtLoader || parkedFullThisCode ? '#6f6'
                    : payloadInTransit ? '#ff6'
                    : isActive ? '#8af'
                    : canRequest ? '#aaa'
                    : '#555';
                html += '<div style="font-size:12px;color:' + labelColor + '">';
                if (payloadDelivered) {
                    html += 'DELIVERED';
                } else if (parkedEmptyAtLoader) {
                    html += 'TAP TO LOAD';
                } else if (parkedFullThisCode) {
                    html += 'BIN READY';
                } else if (payloadInTransit) {
                    html += 'IN TRANSIT';
                } else if (payloadAcknowledged) {
                    html += 'ACKNOWLEDGED';
                } else if (payloadQueued) {
                    html += payloadQueued.awaits_core ? SENT_LABEL : 'QUEUED';
                } else if (isActive) {
                    html += 'active demand';
                } else if (canRequest) {
                    html += tileRole(entry) === 'produce' ? 'TAP TO REQUEST EMPTY' : 'TAP TO REQUEST FULL';
                } else {
                    html += 'no demand';
                }
                html += '</div>';
                html += '</div>';
            });

            if (allowed.length === 0) {
                html += '<div style="color:#666;font-style:italic;padding:12px">No parts configured</div>';
            }

            html += '</div>'; // close demand queue

            if (delivered) {
                // A half-built complex order can leave the delivered record
                // with a missing or zero id, and posting it would meet chi's
                // bare 404: the button is drawn disabled, so the operator
                // refreshes instead.
                if (Number.isInteger(delivered.id) && delivered.id > 0) {
                    html += actionBtn('CONFIRM DELIVERY', 'request', true,
                        '/api/confirm-delivery/' + delivered.id);
                } else {
                    html += actionBtn('CONFIRM (refresh)', 'close', false, '');
                }
            }

            // REPLACE PARTIAL: the board's card, the same rule
            // (replacePartialPart); the LOAD screen as a replace.
            const replacing = binsKnown(getView()) ? replacePartialPart(entry) : '';
            if (replacing) {
                html += actionBtn('REPLACE PARTIAL', 'request', true, 'replace-partial:' + replacing);
            }
            // BRING PARTIAL HOME: the board's Bring partials home card, the
            // same rule (bringHomeOf) and the same confirm. Show all's tile of
            // a partial home opens this modal, so it offers both.
            if (binsKnown(getView()) && bringHomeOf(entry)) {
                html += actionBtn('BRING PARTIAL HOME', 'request', true, 'bring-home');
            }
            // PUSH: the board's card, the same rule (pushOf) and the same panel.
            if (binsKnown(getView()) && pushOf(entry, null)) {
                html += actionBtn('PUSH', 'request', true, 'push');
            }
            // CLEAR BIN. An unloader's goes through the CLEAR panel the board's
            // tap opens, which names the carrier type; a loader's posts at the
            // tap (ACTION_HANDLERS clear-bin).
            if (loaderOffersClear(binState, remaining)) {
                html += tileRole(entry) === 'consume'
                    ? actionBtn('CLEAR BIN', 'empty-tools', true, 'unload-panel:' + entry.node.id)
                    : actionBtn('CLEAR BIN', 'empty-tools', true,
                        '/api/process-nodes/' + entry.node.id + '/clear-bin');
            }
        } else {
            if (btn) {
                html += actionBtn(btn.label, btn.cls, btn.enabled, btn.action, btn.why);
                // The CANCEL of a request Core has not taken (coreWaitAction).
                if (btn.cancel) html += actionBtn('CANCEL', 'empty-tools', true, btn.cancel);
            }
            // SEND BACK, secondary to the card's own action: the server
            // decides the line (send_back, domain.SendBackLine) and this
            // renders it.
            if (entry.send_back) {
                html += sendBackCard(entry.send_back, entry.node.id, !binsKnown(getView()));
            }

            // POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
            // Quality containment: a produce node whose claim declares a
            // containment route can park the bin standing here into it, one
            // button on the present bin (the engine refuses when none is
            // there), shown beside the card's own action whenever the route is
            // configured. Pressable on a bin the station last saw, as a LOAD is
            // (operator-load-bin.js drawSubmit): Core decides (engine pressedRow).
            if (claim && claim.role === 'produce' && claim.containment_destination &&
                entry.bin_state && entry.bin_state.occupied) {
                html += actionBtn('SEND TO QUALITY HOLD', 'empty-tools', binsKnown(getView()),
                    '/api/process-nodes/' + entry.node.id + '/quality-hold', CORE_NOT_ANSWERED);
            }
        }
    } else if (entry.containment_release_target) {
        // POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
        // A containment position carries no claim (it stays inert to demand
        // and sourcing); the view stamps it because a producing claim names it
        // as a containment destination. Its one verb, Verify Good, walks a
        // checked bin to that claim's outbound. Pressable on a bin the station
        // last saw: the order names its load and its hold, and Core refuses it
        // for another of either, so a stale screen cannot move a taken bin.
        const binState = entry.bin_state;
        if (binState && binState.occupied && binState.bin_id) {
            html += '<div style="font-size:12px;color:#999;margin-bottom:8px">Contained bin — releases to <strong style="color:#ccc">' +
                esc(entry.containment_release_target) + '</strong></div>';
            html += actionBtn('VERIFY GOOD — RELEASE TO FG', 'request', binsKnown(getView()),
                'release-containment:' + entry.node.core_node_name + '|' + binState.bin_id, CORE_NOT_ANSWERED);
        } else {
            html += '<div style="padding:12px 16px;border-radius:8px;background:#1a1a1a;border:1px solid #444;color:#aab;font-size:14px;line-height:1.5">' +
                'Quality containment position. No bin here — contained bins arrive by the quality divert or a Recall.</div>';
        }
    }

    html += '</div>'; // close actions

    html += '<div class="modal-actions" style="margin-top:12px">';
    html += '<button type="button" class="os-action-btn close" data-action="close">CLOSE</button>';
    html += '</div>';

    // The supply refusal, below everything else and behind a rule: it tells
    // someone at another node their parts are not coming, a different act from
    // the rest, so it is last and separated, not hidden. On loader windows,
    // which is what the server accepts: a node with no loader card cannot be
    // the window a person refused at.
    if (loader) {
        const refusable = partCodes(entry);
        if (refusable.length > 0) {
            const standing = entry.supply_refusals || {};
            html += '<div class="modal-divider"></div>';
            refusable.forEach(function(code) {
                const refused = !!standing[code];
                // The part is named on the button whenever the window carries more
                // than one, because on a shared window "NO PARTS AVAILABLE" alone
                // does not say which part and the operator would be guessing.
                const suffix = refusable.length > 1 ? ' — ' + esc(code) : '';
                html += '<button type="button" class="os-board-refusal-btn"' +
                    (refused ? ' data-refused="1"' : '') +
                    ' data-action="supply-' + (refused ? 'undo' : 'refuse') + ':' + esc(code) + '">' +
                    (refused ? UNDO_LABEL : REFUSE_LABEL) + suffix +
                    '</button>';
            });
        }
    }

    nodeModalContent.innerHTML = html;

    nodeModalContent.querySelectorAll('[data-action]').forEach(btn => {
        btn.addEventListener('click', handleModalAction);
    });
}

// loaderOffersClear decides whether a loader window's modal offers CLEAR BIN:
// for a carrier with units, and for one that came back labelled but not
// stocked (Core's count at 0 or below, binState.stocked false), which has no
// outbound move coming and whose LOAD is refused naming the clear.
// PIN: TestJSUnits/operator-modal-loader-clear.test.js
function loaderOffersClear(binState, remaining) {
    if (!binState || !binState.occupied) return false;
    if (remaining > 0) return true;
    return !!binState.payload_code && !binState.stocked;
}

// SENT_LABEL is a line whose request this Edge has sent and Core has not taken:
// no robot is coming for it yet.
const SENT_LABEL = 'REQUEST SENT';

// coreWaitAction is the card's button while Core has not taken the line's
// request (core_wait, the server's one reading: engine coreWaitAt): the wait,
// and beside it the CANCEL when the station can still call the request off.
// When it cannot, the server's reason stands under the button.
function coreWaitAction(entry) {
    const wait = entry.core_wait;
    const btn = { label: SENT_LABEL, cls: 'close', enabled: false, action: '', why: wait.why };
    if (wait.can_cancel) btn.cancel = '/api/process-nodes/' + entry.node.id + '/request/cancel';
    return btn;
}


// orderIsHere is the board's inbound/outbound split of one live order: the
// view's delivers_here — computed off the leg's own steps, since a swap's two
// legs carry delivery_node blank on the wire and would all read outbound
// without it — with the endpoint comparison behind it for rows that predate
// the field. PIN: TestJSUnits/operator-modal-destination.test.js
function orderIsHere(o, nodeName) {
    return !!(o.delivers_here || o.delivery_node === nodeName);
}

// orderHalf is one live order's description header: INBOUND — NEW MATERIAL
// when the leg ends here, INBOUND — EMPTY CARRIER when what it brings was
// fetched as an empty (a changeover's empty-return leg), OUTBOUND — YOUR
// CURRENT BIN when it takes this position's bin away. here is orderIsHere's
// word. PIN: TestJSUnits/operator-modal-destination.test.js
function orderHalf(o, here) {
    if (!here) return 'OUTBOUND — YOUR CURRENT BIN';
    return o.delivers_empty ? 'INBOUND — EMPTY CARRIER' : 'INBOUND — NEW MATERIAL';
}

// orderDestination is one live order's Final destination word: the view's
// destination — the leg's own steps when the wire names no place, the market
// group with its concrete node in parens — with the endpoint column behind
// it, and a dash when nothing knows. Never "the source", which tells an
// operator nothing. PIN: TestJSUnits/operator-modal-destination.test.js
function orderDestination(o) {
    return o.destination || o.delivery_node || '—';
}// cellCardAction decides the one button a line's card offers, as {label, cls,
// enabled, action[, why][, cancel][, tile][, pair]}, or null when the line has
// nothing to offer; why is what a button that cannot be tapped waits for, under
// it; cancel is the url of a CANCEL drawn beside it (coreWaitAction). tile is
// what the line's tile says while the operator has this button's move to make,
// and pair how far a pair is (pairWaitAction): the tile reads the same decision
// (operator-tile.js tileView). A function and not an if/else inside renderModal,
// so the decision is pure (entry, claim and remaining in, one button out) and a
// test drives the whole ladder. The arm order is the contract: moving an arm
// moves a fix. PIN: TestJSUnits/operator-modal-departed.test.js
export function cellCardAction(entry, claim, remaining) {
    const orders = entry.orders || [];
    // A departed leg (a robot carrying a bin away from a filled cell) is still
    // listed on the card as TO MARKET and drives nothing here: staged, inFlight
    // and swapPair take this list, so it cannot hold the cell busy. delivered
    // is the one exception (below).
    // Nor does an order for another position (elsewhere, the server's word: a
    // keep-staged spot's refill or take-home), which refuses no REQUEST.
    // PIN: TestJSUnits/operator-modal-departed.test.js (its story)
    const active = orders.filter(o => isActive(o.status) && !o.departed && !o.elsewhere);
    const staged = active.find(isStationReleasable);
    // delivered is the exception the filter above must not swallow: a
    // single_robot leg departs (step 8) before it is delivered (step 9), and its
    // CONFIRM is the cell's count receipt, so a departed leg can still be signed
    // for. !auto_confirm on both terms: an auto-confirming leg passes delivered
    // for a second and needs no tap. PIN: TestJSUnits/operator-modal-departed.test.js
    const delivered = active.find(o => o.status === 'delivered' && !o.auto_confirm)
        || orders.find(o => o.status === 'delivered' && !o.auto_confirm && !o.elsewhere);
    const inFlight = active.find(o => !staged && !delivered);

    // FG light-curtain interlock (render half): curtain_ok === false greys the
    // release. The interlock is the gate at the release verbs, which reads
    // WarLink at the click; this button only promises what the gate allows.
    // curtain_ok is absent on a node that is not gated.
    const curtainHeld = entry.curtain_ok === false;
    // A produce RELEASE that will ship the bin short reads RELEASE SHORT: the
    // server's release_short, from the one helper the release's declaration
    // reads (NodeClaim.ReleaseShort), so the word and what Core books agree.
    // One tap either way; the operator may wait for the pack. The changeover
    // arms below keep their own words: a changeover does not declare.
    const releaseWord = entry.release_short ? 'RELEASE SHORT' : 'RELEASE';
    // A changeover tile's RELEASE names the decision it makes: the purpose of
    // the station wait a leg is parked at, from the server's release_purposes.
    // It posts that purpose, so a "ready" press cannot carry a leg through
    // "tooling done". Each release arm names the offer it opens after its
    // url (operator-release.js releaseOfferOf).
    const coPurpose = changeoverReleasePurpose(entry);
    if (coPurpose) {
        if (curtainHeld) return CURTAIN_HELD;
        return changeoverReleaseAction(entry, coPurpose);
    }
    if (entry.release_refused && staged) {
        // The server's refusal of every RELEASE here (the position's changeover
        // is being cancelled, or still clears the robots already here): the
        // staged leg's RELEASE shows greyed in the words its door would answer,
        // never a button it refuses.
        // PIN: TestJSUnits/operator-modal-departed.test.js
        return { label: releaseWord, cls: 'close', enabled: false, action: '', why: entry.release_refused };
    }
    if (entry.swap_ready) {
        // Two-robot swap: lineside robot has reached its wait point.
        // One click releases both legs unconditionally regardless of
        // Order A's state. swap_ready is the single gate (see
        // store/station_views.go ComputeSwapReady).
        if (curtainHeld) return CURTAIN_HELD;
        return { label: releaseWord, cls: 'request', enabled: true, tile: 'Tap to release',
            action: 'release-prompt:/api/process-nodes/' + entry.node.id + '/release-staged|pair' };
    }
    const pairWaits = entry.releases_as_pair && swapPair(active).length >= 2;
    if (entry.core_wait && (pairWaits || !(staged || delivered))) {
        // Core has not taken all of what this line asked for: said before the
        // pair's wait and the robot's, neither of which has begun. A leg parked
        // for a RELEASE of its own, or a bin to CONFIRM, goes first: that the
        // operator can do now.
        // PIN: TestJSUnits/operator-safe-taps.test.js
        return coreWaitAction(entry);
    }
    if (pairWaits) {
        // A pair released as one, both legs alive and swap_ready false: an
        // explicit wait, not a single leg's RELEASE or a mid-swap REQUEST. Keyed
        // on releases_as_pair (store.ReleasesAsPair) and the pair's own legs
        // (swapPair), not the mode name or every order at the node, so one dead
        // leg drops the count and the survivor's own arm offers a button.
        // PIN: TestJSUnits/operator-modal-swap-pair.test.js, operator-modal-pair-wait.test.js
        return pairWaitAction(entry, swapPair(active));
    }
    if (staged) {
        // Sequential / single-robot — single staged, single release.
        if (curtainHeld) return CURTAIN_HELD;
        return { label: releaseWord, cls: 'request', enabled: true, tile: 'Tap to release',
            action: 'release-prompt:/api/orders/' + staged.id + '/release|' + staged.id };
    }
    if (delivered) {
        // No part count on the label: it would come from uop_remaining by
        // protocol.ManifestItem's count rule, which is Core's to derive.
        const confirmLabel = 'CONFIRM';
        if (Number.isInteger(delivered.id) && delivered.id > 0) {
            return { label: confirmLabel, cls: 'request', enabled: true, tile: 'Tap to confirm',
                action: '/api/confirm-delivery/' + delivered.id };
        }
        // Same guard as the loader branch above: a half-built complex
        // order can carry a delivered status with a missing/zero ID. Render
        // disabled so the operator refreshes rather than hits the chi 404 path.
        return { label: 'CONFIRM (refresh)', cls: 'close', enabled: false, action: '' };
    }
    if (inFlight) {
        // Disabled while any non-staged, non-delivered order is live here, so
        // a second press of a queued swap re-submits nothing (Core dedups as
        // well). The label says how far it is, and what holds it, Core's
        // queue_reason (pushed by OrderUpdate onto the Edge row), stands under
        // it, so a queued order does not pretend a robot is moving.
        if (inFlight.cancel_sent) {
            // The leg Core had taken when its request was called off here: it
            // stays until Core says it is ended.
            return { label: 'CANCEL SENT', cls: 'close', enabled: false, action: '' };
        }
        if (active.some(o => o.release_waits && !o.cancel_sent)) return releasedHeld(entry);
        if (inFlight.status !== 'delivered' && !robotWords(inFlight, false)) {
            return { label: 'IN QUEUE', cls: 'close', enabled: false, action: '', why: causesOf(entry, [inFlight]) };
        }
        if (inFlight.status === 'staged' && inFlight.release_sent) {
            // Released here, and sent: the robot is still parked until Core says
            // it moves, and then this reads ROBOT IN TRANSIT.
            return { label: RELEASED_SENT_LABEL, cls: 'close', enabled: false, action: '' };
        }
        // Nor is a FAULTED robot in transit, or one parked on a wait Core owns. A
        // fault's why is Core's own sentence (fault_line), one of the panel's lines
        // (panelRows).
        if (inFlight.status === 'faulted' || inFlight.status === 'staged') {
            return { label: robotWords(inFlight, false).toUpperCase(), cls: 'close', enabled: false, action: '' };
        }
        // ROBOT IN TRANSIT is a cell waiting on a delivery. Its opposite is TO
        // MARKET, a balanced cell with a robot taking the old bin away, and a
        // departed leg does not reach this arm.
        // PIN: TestJSUnits/operator-modal-departed.test.js
        return { label: 'ROBOT IN TRANSIT', cls: 'close', enabled: false, action: '' };
    }
    if (claim.role === 'produce' && remaining > 0) {
        // A finish-later claim offers its held partials first: the operator may
        // pick which one the swap fetches (pick-partial).
        if (claim.partial_destination) {
            return { label: 'REQUEST SWAP', cls: 'finalize', enabled: true,
                action: 'pick-partial:' + entry.node.id + '|' + (claim.payload_code || '') };
        }
        return { label: 'REQUEST SWAP', cls: 'finalize', enabled: true,
            action: '/api/process-nodes/' + entry.node.id + '/finalize' };
    }
    if (claim.role === 'produce') {
        // remaining=0: operator brings an empty bin to the press.
        // /request-empty issues a retrieve order for an empty
        // compatible with one of the allowed payloads. An empty list falls
        // back to the primary part as a null one does.
        const listed = claim.allowed_payload_codes || [];
        const allowed = listed.length ? listed : (claim.payload_code ? [claim.payload_code] : []);
        if (allowed.length === 0) {
            return null; // nothing configured to ask for
        }
            // At a manual_swap claim no part is sent: Core chooses the empty
            // from the loader's mix, where the first allowed would pick a home.
        const url = '/api/process-nodes/' + entry.node.id + '/request-empty';
        return { label: 'REQUEST EMPTY', cls: 'request', enabled: true,
            action: claim.swap_mode === 'manual_swap' ? url : url + '|' + allowed[0] };
    }
    // The cell's card offers no RELEASE EMPTY or RELEASE PARTIAL: those
    // endpoints serve the changeover and a supervisor.
    return { label: 'REQUEST MATERIAL', cls: 'request', enabled: true,
        action: '/api/process-nodes/' + entry.node.id + '/request' };
}

// swapPair narrows a node's active orders to the two legs that are a
// coordinated pair, by the sibling pointer both legs carry (LinkOrderSiblings,
// stamped at creation). The node's active list is not the pair: `delivered` is
// not terminal, so an order Core finished and the Edge never heard about stays
// in it, and read positionally it names the oldest leftover. It anchors on the
// staged leg (the parked robot), else any leg with a sibling pointer. It
// returns [] when no pair resolves (a missing pointer is a real state:
// LinkOrderSiblings is log-and-continue), which fails the >=2 guard so the
// operator keeps a working button. PIN: TestJSUnits/operator-modal-swap-pair.test.js
function swapPair(active) {
    const anchor = active.find(o => o.status === 'staged' && o.sibling_order_id)
        || active.find(o => o.sibling_order_id);
    if (!anchor) return [];
    const sibling = active.find(o => o.id === anchor.sibling_order_id);
    return sibling ? [anchor, sibling] : [];
}

// changeoverReleasePurpose is the changeover decision a tile's RELEASE makes:
// the first purpose, in the order a cell owes them, that a leg at this node is
// parked at and the server offers a changeover RELEASE of (its offer,
// service.ReleaseOffers), or null. The server offers none at a node the
// changeover leaves unchanged, nor of swap, so those keep their production
// button, and so does a node whose legs carry no stored purposes.
function changeoverReleasePurpose(entry) {
    const p = (entry.release_purposes || []).find(rp => rp.ready && rp.offer);
    return p ? p.purpose : null;
}

// changeoverReleaseAction is the labelled button for that decision. The
// purpose and node ride the URL: they are which button was pressed, and the
// release prompt's body stays the operator's disposition. The offer it opens
// is that purpose's.
function changeoverReleaseAction(entry, purpose) {
    return {
        label: purpose === 'tooling_done' ? 'RELEASE: TOOLING DONE' : 'RELEASE: READY',
        cls: 'request', enabled: true, tile: 'Tap to release',
        action: 'release-prompt:/api/processes/' + entry.node.process_id + '/changeover/release?node_id=' +
            entry.node.id + '&purpose=' + purpose + '|purpose:' + purpose,
    };
}

// isStationReleasable reports whether a staged order's wait is this station's,
// so RELEASE can satisfy it. A lane-held order waits on Core (a robot parked at
// a lane's gate point, for the lane to be safe to enter), which Core refuses a
// release on, so it gets no button: it drops to the waiting arm, which shows
// its status and Core's reason (the control goes, the information stays). A
// leg whose release has gone out (release_sent) is released, still staged
// until Core says its robot moves, and so is one whose release waits to go
// (release_waits). One whose cancel has gone out (cancel_sent) may be ending, and
// its door refuses the tap until Core answers.
// PIN: TestJSUnits/operator-modal-lane-held.test.js
function isStationReleasable(o) {
    return o.status === 'staged' && !o.lane_held && !o.release_sent && !o.release_waits && !o.cancel_sent;
}

// CURTAIN_HELD is a RELEASE the FG light curtain holds.
const CURTAIN_HELD = { label: 'RELEASE (CURTAIN)', cls: 'close', enabled: false, action: '',
    why: 'Clear the light curtain, then release.', tile: 'Clear light curtain' };

// releasedHeld is the button of a RELEASE pressed here that waits to go
// (release_waits): dead, since the door answers a second press with the first.
// The panel's own line says what it waits on (release_press). At a light curtain
// clearing it is still the operator's move, so the tile keeps its blue.
// PIN: TestJSUnits/operator-modal-departed.test.js
function releasedHeld(entry) {
    const btn = { label: 'RELEASED · HELD', cls: 'close', enabled: false, action: '' };
    if (entry.curtain_ok === false) {
        btn.why = 'The robot goes by itself when the light curtain is clear.';
        btn.tile = CURTAIN_HELD.tile;
    }
    return btn;
}

// pairWaitAction is a held pair as one wait: the pair is one object at the
// release click and two at rest, and the rest state is what a person reads when
// a line is stopped. The label says how many of its two robots are parked, that
// they were released, or how far they are before any is; every distinct cause
// across the pair stands under it once. It decides nothing: the release, the >=2
// guard and every admission gate are the same. pair is for the line's tile:
// parked, and the one robot still moving when there is one.
// PIN: TestJSUnits/operator-modal-pair-wait.test.js
function pairWaitAction(entry, legs) {
    // A leg released here is parked no more: its robot leaves as soon as Core has
    // the release, and until then the button says it went out, or that it is held.
    const moving = legs.filter(function (o) { return o.status !== 'staged' || o.release_sent || o.release_waits; });
    const parked = legs.length - moving.length;
    let label = parked + ' OF ' + legs.length + ' PARKED';
    if (parked === 0) {
        if (legs.some(function (o) { return o.status === 'staged'; })) label = RELEASED_SENT_LABEL;
        else label = legs.some(function (o) { return robotWords(o, false); }) ? 'ROBOTS COMING' : 'IN QUEUE';
    }
    const held = parked === 0 && legs.some(function (o) { return o.release_waits; }) ? releasedHeld(entry) : {};
    return Object.assign({ label: label, cls: 'close', enabled: false, action: '' }, held, {
        why: [held.why, causesOf(entry, legs)].filter(Boolean).join('\n'),
        pair: { parked: parked, moving: moving.length === 1 ? moving[0] : null } });
}

// causesOf is what holds a set of orders, each of Core's sentences once and on a
// line of its own (distinctQueueCauses), '' for none. A line whose spot a bin
// blocks has said why its swap waits for the spot already (panelRows).
function causesOf(entry, orders) {
    return distinctQueueCauses(orders.filter(function (o) {
        return !(entry.spot_blocked && o.queue_code === 'waiting_for_outside');
    })).join('\n');
}

// TO_MARKET is the label for a DEPARTED leg — one whose last cell step the
// fleet has confirmed, so every position the cell needs is filled and the robot
// is driving the old bin to the supermarket.
//
// It lives here beside ROBOT IN TRANSIT deliberately: those are the two things
// a robot carrying this cell's bin can be doing, and they mean opposite things
// for the button. ROBOT IN TRANSIT is a cell waiting on a delivery and the
// operator can do nothing. TO MARKET is a cell that is already balanced, and
// the operator can order the next swap right now.
const TO_MARKET_LABEL = 'TO MARKET';

// RELEASED_SENT_LABEL is a leg released at this station whose robot has not yet
// moved: the release went out, and Core keeps the leg staged until the robot
// leaves.
const RELEASED_SENT_LABEL = 'RELEASED · SENT';

// ordersSaid is the status line: what each live order's robot is doing, by the
// robot's name when it has one, each once, as escaped HTML. EVERY live order is
// in it, a departed leg too, as the one greyed word for it: its control goes, and
// the operator still sees the bin leaving. Left out is what the panel says
// already: the button's own words (label), a line of its own (panelRows), and at a
// loader an order with no robot, which its part's card shows.
// PIN: TestJSUnits/operator-modal-waiting.test.js
function ordersSaid(entry, label) {
    const binHere = !!(entry.bin_state && entry.bin_state.occupied);
    const live = (entry.orders || []).filter(function (o) { return isActive(o.status); });
    if (live.length === 0) return 'Order in progress';
    const out = [];
    live.forEach(function (o) {
        let say = '';
        if (o.departed) {
            say = '<span class="os-order-departed">' + esc(TO_MARKET_LABEL) + '</span>';
        } else {
            let robot = o.release_unsettled && !o.cancel_sent ? 'Released, waiting on the robot system'
                : robotWords(o, binHere || o.elsewhere);
            // Its time, which the tile leaves out where a bin stands already.
            const eta = robot === 'Robot on its way' ? formatETA(o.eta) : {};
            if (eta.overdue) robot = eta.text;
            else if (eta.mins) robot += ', ' + eta.mins + ' min';
            if (robot === 'Robot fault' || robot === 'Not cancelled' || (!robot && loaderOf(entry))) return;
            say = robot || (o.awaits_core ? 'Request sent' : (o.status === 'delivered' ? 'Bin here' : 'In queue'));
            if (say.toUpperCase() === label) return;
            if (o.robot_id) say = say.indexOf('Robot ') === 0 ? o.robot_id + say.slice(5) : o.robot_id + ': ' + say.charAt(0).toLowerCase() + say.slice(1);
            say = esc(o.elsewhere ? 'Spot: ' + say : say);
        }
        if (out.indexOf(say) === -1) out.push(say);
    });
    return out.join(', ');
}

// partCause is what holds one part's waiting orders at a loader, when that
// sentence is that part's alone; '' when it has none or another part shares it.
function partCause(queued, parts, code) {
    const cause = distinctQueueCauses(queued.filter(function (o) { return o.payload_code === code; })).join('\n');
    const shared = parts.some(function (p) {
        return p !== code && distinctQueueCauses(queued.filter(function (o) { return o.payload_code === p; })).join('\n') === cause;
    });
    return cause && parts.indexOf(code) >= 0 && !shared ? cause : '';
}

// sendBackCard renders a tote press's SEND BACK line, as the server decided it
// (entry.send_back: its state, the outside, the cart's name, the outbound,
// whether CANCEL can act, and the pull's own queue reason). It spells no rule:
// enabled and disabled differ only in the button, and waiting shows the pull's
// sentence, Core's, when it has one. Amber, under the green REQUEST SWAP.
// waitsOnCore (binsKnown false) disables an enabled SEND BACK, saying
// CORE_NOT_ANSWERED: the Edge refuses it then (engine SendBack, BinsNotCurrent).
// On a cart the station last saw it goes, and Core decides (engine pressedRows).
function sendBackCard(sb, nodeID, waitsOnCore) {
    const base = '/api/process-nodes/' + nodeID + '/send-back';
    let html = '<div class="os-send-back" style="margin:10px 0;padding:10px 14px;border-radius:8px;' +
        'background:#2a2410;border:1px solid #6a5322;color:#ffd98a;font-size:13px;line-height:1.5">';
    html += '<div>Outside bin · ' + esc(sb.outside) + (sb.bin ? ' · ' + esc(sb.bin) : '') + '</div>';
    if (sb.state === 'waiting') {
        html += '<div>' + esc(sb.queue_reason || 'SEND BACK in progress') + '</div>';
        if (sb.can_cancel) {
            html += actionBtn('CANCEL SEND BACK', 'empty-tools', true, base + '/cancel');
        }
    } else {
        html += '<div>Sends it to ' + esc(sb.outbound) + ' and brings tops &amp; bottoms</div>';
        const waits = sb.state === 'enabled' && !!waitsOnCore;
        html += actionBtn('SEND BACK', 'empty-tools', sb.state === 'enabled' && !waits, base,
            waits ? CORE_NOT_ANSWERED : 'A swap or another delivery is on its way to this position or its outside');
    }
    return html + '</div>';
}

// panelRows is the position's problems, one line each: {bold, why, then, stop,
// restart}. bold says what is wrong, why the reason and then what to do after, in
// the server's words where the server knows them; stop marks what nothing goes
// on without, red as its tile is. restart is the held keeper a RESTART beside it
// starts again. A reason stands once.
// PIN: TestJSUnits/operator-loader-station.test.js (section 21)
function panelRows(entry) {
    const rows = [];
    const add = function (r) {
        if (r.restart || !rows.some(function (x) { return x.why === r.why && x.then === r.then; })) rows.push(r);
    };
    [entry.press, entry.release_press, entry.request_press].forEach(function (p) { if (p) rows.push({ bold: p.text, why: '' }); });
    const stuck = entry.spot_blocked;
    if (stuck) {
        // Moving it by hand is half of it: Core has the spot empty when the move is
        // recorded on its Bins page.
        add({ stop: true, bold: stuck.bin ? 'Move bin ' + stuck.bin + ' off ' + stuck.spot : 'Move bin off spot',
            why: stuck.why, then: 'Then record the move in Core.' });
    }
    (entry.orders || []).filter(function (o) { return isActive(o.status); }).forEach(function (o) {
        if (robotWords(o, false) === 'Robot fault') {
            add({ stop: true, bold: (o.robot_id || 'Robot') + ' fault', why: o.fault_line.replace(/^Fault( · )?/, '') });
        }
        if (o.cancel_refused) add({ bold: 'Not cancelled', why: o.cancel_refused });
    });
    // The line's switch puts no word on the tile where the header has it, and its
    // reason is here all the same. It stops both keepers, and is said once.
    const both = !!entry.keep_staged_note && !entry.keep_staged_restart && !entry.auto_reorder_restart &&
        (entry.auto_reorder_note || '').indexOf(entry.keep_staged_note) === 0;
    if (entry.auto_reorder_note) {
        add({ bold: both ? 'Auto-reorder and keep-staged are off' : 'Auto-reorder is ' + (entry.auto_reorder_chip || 'off'),
            why: entry.auto_reorder_note, restart: entry.auto_reorder_restart ? 'auto_reorder' : '' });
    }
    if (entry.keep_staged_note && !both) {
        add({ bold: 'Keep-staged is ' + (entry.keep_staged_chip || 'off'),
            why: entry.keep_staged_note, restart: entry.keep_staged_restart ? 'keep_staged' : '' });
    }
    const refused = entry.supply_refused_for_me;
    if (refused && refused.answered) {
        add({ bold: 'No parts at loader', why: refused.payload_code + ' at ' + refused.loader_node +
            (refused.refused_by ? ', said by ' + refused.refused_by : '') });
    }
    if (loaderOf(entry) && clearRunning(entry)) add({ bold: 'Clearing', why: CLEAR_RUNNING });
    if (entry.count_waits) add({ bold: 'Parts are logged', why: entry.count_waits });
    if (entry.containment_flagged) {
        add({ bold: 'Goes to quality hold', why: 'This part goes to the hold spot until it is released.' });
    }
    // A START Core refused, on the positions it would have changed, for some
    // minutes (domain.Changeover.StartRefused): the sentence START answers with.
    if (entry.start_refused) add({ bold: 'Changeover not started', why: entry.start_refused });
    // A position the changeover could not finish waits for a person, who has Retry
    // and Skip on the desktop alone (node-actions.html).
    const task = entry.changeover_task;
    if (task && task.state === 'error') {
        add({ stop: true, bold: 'Changeover stopped here', why: task.skip_note, then: 'Retry or Skip it on the Changeover page.' });
    }
    const skipped = skipNoteOf(task);
    if (skipped) add({ bold: 'Step skipped', why: skipped, then: 'Recover by hand if needed.' });
    return rows;
}

function panelRow(r, nodeID) {
    const action = 'restart:/api/process-nodes/' + nodeID + '/keepers/' + r.restart + '/restart';
    return '<div class="os-panel-row' + (r.stop ? ' os-panel-row--stop' : '') + '">' +
        '<div class="os-panel-say"><div class="os-panel-bold">' + esc(r.bold) + '</div>' +
        (r.why ? '<div class="os-panel-why">' + esc(r.why) + '</div>' : '') +
        (r.then ? '<div class="os-panel-why">' + esc(r.then) + '</div>' : '') + '</div>' +
        (r.restart ? '<button type="button" class="os-panel-restart" data-sends="1"' + (posting.has(action) ? ' disabled' : '') +
            ' data-action="' + esc(action) + '">RESTART</button>' : '') +
        '</div>';
}

// skipNoteOf is a changeover task's skip_note on a leg the changeover went past:
// its order was skipped or cancelled, or its drop had no bin to clear (the note
// says which). A task the desktop offers Retry and Skip for (error,
// swap_required, capacity_blocked), or Skip alone (waiting; node-actions.html),
// carries the reason for them instead, Core's refusal among them, so ''.
// PIN: TestJSUnits/operator-modal-waiting.test.js
function skipNoteOf(task) {
    if (!task || ['error', 'waiting', 'swap_required', 'capacity_blocked'].indexOf(task.state) >= 0) return '';
    return task.skip_note || '';
}

// actionBtn is one of the panel's buttons. why, given, is the reason a button
// its own state disables cannot be tapped, written under it: a touch panel has
// no hover. A button whose request is in flight (posting) is drawn disabled, so
// a repaint mid-request cannot put it back, and says nothing.
// One that posts at the tap is marked (SENDS), for the page to grey while the
// Edge is away.
function actionBtn(label, cls, enabled, action, why) {
    const said = why && !enabled ? '<div class="os-action-why">' + esc(why) + '</div>' : '';
    enabled = enabled && !posting.has(action);
    return '<button type="button" class="os-action-btn ' + cls + '"' +
        (!enabled ? ' disabled' : '') + (sendsAtTap(action) ? ' data-sends="1"' : '') +
        ' data-action="' + esc(action) + '">' + esc(label) + '</button>' + said;
}

// sendsAtTap reports whether a tap on the action posts with nothing asked
// first: a url, Verify Good, a RELEASE with one outcome, and the swap that
// fetches the held partials before it posts or asks which. Every other verb opens
// a panel, whose own buttons are marked.
function sendsAtTap(action) {
    if (action.startsWith('/api/') || /^(release-containment|pick-partial):/.test(action)) return true;
    if (!action.startsWith('release-prompt:')) return false;
    const sid = getSelectedNodeID();
    return releasePostsAtPress(sid !== null ? findNodeByID(sid) : null, action.slice(action.lastIndexOf('|') + 1));
}

// Verb dispatch table. Adding a new prefix-action means one entry here.
// Each handler receives (arg, evt, action) where arg is everything after
// the first colon; action is the full data-action string.
const ACTION_HANDLERS = {
    'close': () => closeModal(),

    // A finish-later claim's REQUEST SWAP: the held partials of its part, oldest
    // held first and pre-selected, for the operator to pick which one the swap
    // fetches to finish. With none held it is the plain request.
    'pick-partial': async (arg) => {
        const bar = arg.indexOf('|');
        const nodeID = bar === -1 ? arg : arg.slice(0, bar);
        const payload = bar === -1 ? '' : arg.slice(bar + 1);
        const url = '/api/process-nodes/' + nodeID + '/finalize';
        let list = [];
        try {
            const resp = await fetch('/api/held-partials?payload=' + encodeURIComponent(payload));
            if (resp.ok) list = (await resp.json()) || [];
        } catch (e) { list = []; }
        if (!list.length) {
            if (await postAction(url, undefined, loadViewRef)) closeModal();
            return;
        }
        pickHeldPartial(list, ratioFor((getView() || {}).load_templates, null, payload), async (binID) => {
            if (await postAction(url, { bin_id: binID }, loadViewRef)) closeModal();
        });
    },

    // A held keeper's RESTART. It sends nothing to the line, which is the point: a
    // REQUEST restarts it too, by starting a swap nobody asked for. The panel
    // stays, and its line goes with the next view.
    'restart': async (url) => { await postAction(url, {}, loadViewRef); },

    // POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
    // Quality containment: Verify Good on a containment tile, for the bin and
    // the hold the panel drew. The station id is the actor.
    'release-containment': async () => {
        const entry = drawnEntry;
        const from = opening;
        const ok = await postAction('/api/containment/release', Object.assign(binSeen(entry), {
            hold_at: entry.containment_hold_at || null,
            node_name: entry.node.core_node_name,
            actor: 'station-' + stationID,
        }), loadViewRef);
        if (ok) closeModalFrom(from);
    },

    'demand-card': (code) => {
        const entry = drawnEntry;
        if (!entry) return;
        closeModal();
        openLoadBin(entry.node.id, [code], binSeen(entry));
    },

    // REPLACE PARTIAL: the load modal as a replace, the part filled in.
    'replace-partial': (code) => {
        const entry = drawnEntry;
        if (!entry) return;
        closeModal();
        openLoadBin(entry.node.id, [code], binSeen(entry), { replace: true });
    },

    // BRING PARTIAL HOME: the board card's confirm (operator-render.js
    // confirmClearLoaderHome), naming the home and the buffer spot.
    'bring-home': () => {
        const entry = drawnEntry;
        const bring = entry ? bringHomeOf(entry) : null;
        if (!bring) return;
        closeModal();
        confirmClearLoaderHome(entry.node.id, binSeen(entry), bring.home, bring.spot, bring.partial);
    },

    // PUSH: the board card's panel (operator-render.js boardActs).
    'push': () => {
        const entry = drawnEntry;
        const push = entry ? pushOf(entry, null) : null;
        if (!push) return;
        closeModal();
        boardActs.act(push);
    },

    // An unloader's CLEAR BIN: the CLEAR panel the board's tap opens, with the
    // window's carrier types (operator-render.js confirmUnloadSwap).
    'unload-panel': () => {
        const entry = drawnEntry;
        if (!entry) return;
        const loader = loaderOf(entry) || {};
        const view = getView() || {};
        closeModal();
        // Lit as the board's card lights it (clearHighlight).
        confirmUnloadSwap(entry.node.id, binSeen(entry), carriersOf(entry),
            entry.runtime && entry.runtime.remaining_uop_cached, !!loader.leaves_bare,
            loader.leaves_bare ? null : clearHighlight(entry, view.serves),
            entry.bin_state && entry.bin_state.bin_type_code);
    },

    // Returned, so the action stays in flight (posting) while a release with
    // one outcome posts at once. The arg is the release's url, then after the
    // last '|' the key of the offer it opens.
    'release-prompt': (arg) => {
        const sid = getSelectedNodeID();
        const entry = sid !== null ? findNodeByID(sid) : null;
        const bar = arg.lastIndexOf('|');
        return openReleasePrompt(arg.slice(0, bar), entry, arg.slice(bar + 1));
    },

    // Both refusal verbs close the modal and reload the board on success: the
    // card behind it is about to change state, and leaving a stale modal over a
    // card that now says something different is how an operator ends up acting
    // twice.
    'supply-refuse': (code) => {
        const sid = getSelectedNodeID();
        const entry = sid !== null ? findNodeByID(sid) : null;
        if (!entry) return;
        const from = opening;
        confirmRefuseSupply(entry.node.id, code, () => { closeModalFrom(from); if (loadViewRef) loadViewRef(); });
    },

    'supply-undo': (code) => {
        const sid = getSelectedNodeID();
        const entry = sid !== null ? findNodeByID(sid) : null;
        if (!entry) return;
        const from = opening;
        confirmUndoSupplyRefusal(entry.node.id, code, () => { closeModalFrom(from); if (loadViewRef) loadViewRef(); });
    },
};

// posting holds the modal's actions whose request is in flight: one tap, one
// request. A second tap on the same action does nothing until the first is
// answered, and actionBtn draws its button disabled across any repaint.
// PIN: TestJSUnits/operator-safe-taps.test.js
const posting = new Set();

export async function handleModalAction(evt) {
    const action = evt.currentTarget.dataset.action;
    if (!action || posting.has(action)) return;
    posting.add(action);
    try {
        await runModalAction(evt, action);
    } finally {
        posting.delete(action);
    }
}

async function runModalAction(evt, action) {

    // Split on first colon — arg may itself contain colons (URLs do).
    const colon = action.indexOf(':');
    const verb = colon === -1 ? action : action.slice(0, colon);
    const arg = colon === -1 ? '' : action.slice(colon + 1);

    const handler = ACTION_HANDLERS[verb];
    if (handler) {
        await handler(arg, evt, action);
        return;
    }

    // Default branch: POST to the action's url, with the part after a '|' and
    // what the panel drew (NAMES).
    const [url, part] = action.split('|');
    const names = NAMES[url.slice(url.lastIndexOf('/') + 1)];
    await postAtTap(evt.currentTarget, url, Object.assign(part ? { payload_code: part } : {}, names && names()));
}

// postAtTap posts the button's request and closes the modal it was tapped in.
async function postAtTap(btn, url, body) {
    btn.disabled = true;
    const from = opening;
    const ok = await postAction(url, body, loadViewRef);
    // Refused or not answered: live again, on a view that may not redraw it.
    if (ok) closeModalFrom(from);
    else btn.disabled = false;
}

nodeModal.addEventListener('click', evt => {
    if (evt.target === nodeModal) closeModal();
});

// pickHeldPartial lists a part's held partials, oldest held first and that one
// pre-selected, and calls go with the chosen bin's id. The count and the time
// it entered its home are shown, as on the home's own board.
function pickHeldPartial(list, ratio, go) {
    let chosen = list[0].bin_id;
    const overlay = document.createElement('div');
    overlay.className = 'os-co-picker-overlay';
    const panel = document.createElement('div');
    panel.className = 'os-co-picker';
    const title = document.createElement('div');
    title.className = 'os-co-picker-title';
    title.textContent = 'Finish a partial';
    panel.appendChild(title);
    const rows = [];
    list.forEach(function(p) {
        const b = document.createElement('button');
        b.className = 'os-co-picker-btn' + (p.bin_id === chosen ? ' on' : '');
        const since = new Date(p.held_since);
        const when = isNaN(since.getTime()) ? p.held_since
            : since.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
        b.textContent = p.bin_label + ' — ' + countSaid(p.uop_remaining, ratio, String(p.uop_remaining)) + ' · held since ' + when + ' · ' + p.node_name;
        b.addEventListener('click', function() {
            chosen = p.bin_id;
            rows.forEach(function(r) { r.classList.toggle('on', r === b); });
        });
        rows.push(b);
        panel.appendChild(b);
    });
    const send = document.createElement('button');
    send.className = 'os-co-picker-btn';
    Object.assign(send.dataset, SENDS);
    send.textContent = 'REQUEST SWAP';
    send.addEventListener('click', function() { overlay.remove(); go(chosen); });
    panel.appendChild(send);
    const cancel = document.createElement('button');
    cancel.className = 'os-co-picker-btn cancel';
    cancel.textContent = 'CANCEL';
    cancel.addEventListener('click', function() { overlay.remove(); });
    panel.appendChild(cancel);
    overlay.appendChild(panel);
    overlay.addEventListener('click', function(evt) { if (evt.target === overlay) overlay.remove(); });
    document.body.appendChild(overlay);
}
