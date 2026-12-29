// esc is the one escape for markup built by concatenation, quotes included:
// this modal puts payload codes and node names inside attributes.
import { esc } from '/static/shared/esc.js';
import { UOP_WORD, countReading, countSaid } from '/static/shared/count-words.js';
import { fillColor, postAction, formatETA, distinctQueueCauses, stationID, orderStatusLabel, STATUS_COLORS, queueCauseWords } from './operator-util.js';
import {
    confirmRefuseSupply, confirmUndoSupplyRefusal, confirmSkipChangeoverStep, REFUSE_LABEL, UNDO_LABEL,
} from './operator-supply-refusal.js';
import {
    getView, getSelectedNodeID, setSelectedNodeID,
    findNodeByID, isReplenishing,
} from './operator-state.js';
import { openLoadBin } from './operator-load-bin.js';
import { openReleasePrompt, closeReleasePrompt } from './operator-release.js';
import { isActive, isPreDispatch } from './order-status.js';
import { emptyCarrierHeld, isOwnEmptyOut } from './operator-window-state.js';
import { loaderOf, tileRole, takesBare, partCodes, carriersOf, binsKnown, clearHighlight, replacePartialPart, bringHomeOf, ratioFor, tileCount } from './operator-board-model.js';
import { confirmUnloadSwap, confirmClearLoaderHome } from './operator-render.js';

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
    // A loader tile carries its loader and no claim; every other tile its claim.
    const claim = entry.active_claim;
    const loader = loaderOf(entry);
    const runtime = entry.runtime || {};
    const remaining = runtime.remaining_uop_cached != null ? runtime.remaining_uop_cached : 0;
    const capacity = claim ? claim.uop_capacity : 0;
    const pct = capacity > 0 ? Math.min(remaining / capacity, 1) : 0;
    const task = entry.changeover_task;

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
        const loaded = countSaid(remaining, ratioFor((getView() || {}).load_templates, entry, binPayload), remaining + ' UoP');
        html += '<div class="modal-fill-text" style="font-size:18px;font-weight:600">' + (remaining > 0 ? 'LOADED (' + esc(loaded) + ')' : 'EMPTY') + '</div>';
        html += '</div>';
    } else {
        const binState = entry.bin_state;
        const binLabel = binState && binState.bin_label ? ' - Bin: ' + esc(binState.bin_label) : '';
        html += '<div class="modal-payload">' + esc(claim ? claim.payload_code || 'Unassigned' : 'No claim') + binLabel + '</div>';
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
        // Stranded piles (what active piles had left at a cutover — a count
        // anomaly that never drains or counts) are deliberately NOT rendered
        // here: display-only information with no action, and the managed view
        // (the rows and their Clear) lives on the Production page's Lineside
        // Buckets table. A touch panel's every element should be actionable.
    }

    // A live order on the tile counts as well as the runtime pointer: a loader
    // home's clear is Core's and sets no pointer.
    // PIN: TestJSUnits/operator-modal-clear-running.test.js
    if (isReplenishing(entry) || (entry.orders || []).some(o => isActive(o.status))) {
        const activeOrders = (entry.orders || []).filter(o => isActive(o.status));
        // EVERY non-terminal order is listed, departed ones included — the
        // control goes, the information stays. orderStatusChip renders a
        // departed leg as a greyed TO MARKET so the operator can see the tote
        // leaving without the card pretending the cell is busy.
        const statusText = activeOrders.length > 0
            ? activeOrders.map(orderStatusChip).join(', ')
            : 'Order in progress';
        html += '<div class="modal-status">' + statusText + '</div>';
    } else {
        html += '<div class="modal-status">No active orders</div>';
    }

    if (task) {
        html += '<div class="modal-co-info">[CO] Changeover: ' + esc(task.situation) + ' - ' + esc(task.state) + '</div>';
    }
    html += '</div>'; // close header

    // Release chip: every live leg's release sentence at the node
    // (service.releaseHeld): a hold (a remembered RELEASE, Core's point, the
    // light curtain, a bin still to be lifted), Core's rejection, or Core's
    // hand-back. A hold is not an error, so the label is "Release:"; a
    // rejection says so in its own words. It clears when the leg's release goes.
    if (entry.last_release_error) {
        html += '<div class="os-release-error-chip" style="' +
            'margin:8px 0;padding:10px 14px;border-radius:6px;' +
            'background:#3a1f1a;color:#ffb3a8;border:1px solid #6a3028;' +
            'font-size:13px;line-height:1.4">' +
            '<strong>Release:</strong> ' + esc(entry.last_release_error) +
            '</div>';
    }

    if (entry.count_waits) {
        html += '<div class="os-count-waits-chip" style="' +
            'margin:8px 0;padding:10px 14px;border-radius:6px;' +
            'background:#1f2a36;color:#dbe7f5;border:1px solid #35485e;' +
            'font-size:13px;line-height:1.4">' +
            esc(entry.count_waits) +
            '</div>';
    }

    // The sentences behind the tile's chips (createNodeButton), where a tap
    // shows them: a touch panel has no hover. The held ask's is the decider's
    // (auto_reorder_note); it is here on a person's off too, where the header,
    // not a chip, says the line is off.
    if (entry.auto_reorder_note) html += panelNote('os-reorder-hold-note', AMBER, entry.auto_reorder_note);
    if (entry.keep_staged_note) html += panelNote('os-keep-staged-note', AMBER, entry.keep_staged_note);
    const refused = entry.supply_refused_for_me;
    if (refused && refused.answered) {
        html += panelNote('os-refused-note', AMBER, refused.loader_node + ' cannot supply ' + refused.payload_code +
            (refused.refused_by ? ' — ' + refused.refused_by : ''));
    }
    if (entry.containment_flagged) {
        html += panelNote('os-contained-note', RED,
            'This payload is quality-contained — its finished-goods deliveries divert to the hold spot until released.');
    }

    // Skip-note chip: a linked changeover complex order ended "skipped" (Core's
    // no_source_bin: its source was emptied outside Shingo), and the changeover
    // went past the leg; the chip says so, to recover by hand if the floor does
    // not match. A task in error carries START's reason (failNodeTask) for the
    // desktop's Retry and Skip: not a skip, so no chip here.
    const skipNote = entry.changeover_task && entry.changeover_task.state !== 'error' &&
        entry.changeover_task.skip_note;
    if (skipNote) {
        html += '<div class="os-skip-note-chip" style="' +
            'margin:8px 0;padding:10px 14px;border-radius:6px;' +
            'background:#2a2410;color:#f5d97a;border:1px solid #5a4a1a;' +
            'font-size:13px;line-height:1.4">' +
            '<strong>Auto-skipped:</strong> ' + esc(skipNote) +
            ' — recover manually if needed.' +
            '</div>';
    }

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

            const activeOrders = (entry.orders || []).filter(o => isActive(o.status));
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
                // The from-place is the view's source word (the steps' first
                // pickup, the market group) with the endpoint column behind
                // it; when neither names one the clause drops rather than say
                // "the source", which tells an operator nothing.
                var transitFrom = inTransit.source || inTransit.source_node;
                html += '<span style="color:#ff6;font-weight:600">' + esc((inTransit.payload_code || 'the bin')
                    + (transitFrom ? ' from ' + transitFrom : '')
                    + ' — ' + (inTransit.robot_id || 'robot pending')
                    + (inTransit.eta ? ', ' + formatETA(inTransit.eta).text : '')) + '</span>';
                html += '</div>';
            } else if (acknowledged) {
                html += '<div style="background:#1a2a4a;border:1px solid #3a5a8a;border-radius:6px;padding:10px;margin-bottom:10px;display:flex;align-items:center;gap:8px">';
                html += '<span style="font-size:14px;font-weight:700;color:#8af">[ORDER ACCEPTED]</span>';
                html += '<span style="color:#8af;font-weight:600">Waiting for a robot to be dispatched</span>';
                html += '</div>';
            }
            if (queued.length > 0) {
                // Core's cause sentence, one line per distinct cause, beside the
                // count of orders waiting, so a pair parked for one reason
                // prints it once. "Waiting", not "queued": the set is
                // isPreDispatch, pending and queued both.
                var causes = distinctQueueCauses(queued);
                html += '<div style="color:#999;font-size:12px;margin-bottom:10px">' + queued.length + ' order' + (queued.length > 1 ? 's' : '') + ' waiting</div>';
                causes.forEach(function(c) {
                    html += '<div style="color:#999;font-size:12px;margin-bottom:10px;padding-left:8px;border-left:2px solid #444">' + esc(c) + '</div>';
                });
            }

            // The order descriptions, per the settled demo: one block per
            // live order, the inbound half first (the order delivering here),
            // the outbound half second (the order carrying the window's bin
            // away), each with the Order / AMR / Final destination rows and
            // the carrying line naming the bin's state on its way out.
            // The split is the view's delivers_here with the endpoint
            // comparison behind it: a swap's two legs carry delivery_node
            // blank on the wire and would all read outbound without it. An
            // inbound leg that fetched an empty carrier says so, not "new
            // material"; a destination the wire does not name reads the
            // view's word (the steps' dropoff, the group with its node) and
            // a dash when nothing knows, never "the source".
            var liveOrders = activeOrders.filter(function(o) { return o.id; });
            if (liveOrders.length > 0) {
                var inbound = liveOrders.filter(function(o) { return orderIsHere(o, entry.node.name); });
                var outbound = liveOrders.filter(function(o) { return !orderIsHere(o, entry.node.name); });
                html += '<div class="os-order-desc">';
                inbound.concat(outbound).forEach(function(o) {
                    var here = orderIsHere(o, entry.node.name);
                    html += '<div class="os-od-half">' + esc(orderHalf(o, here)) + '</div>';
                    html += '<div class="os-od-line"><span class="os-od-key">Order</span><span class="os-od-val">' + esc(String(o.id)) + '</span></div>';
                    html += '<div class="os-od-line"><span class="os-od-key">AMR</span><span class="os-od-val">' + esc(o.robot_id || 'not yet assigned') + '</span></div>';
                    html += '<div class="os-od-line"><span class="os-od-key">Final destination</span><span class="os-od-val">' + esc(orderDestination(o)) + '</span></div>';
                    if (!here) {
                        var rem = (entry.runtime && entry.runtime.remaining_uop_cached != null) ? entry.runtime.remaining_uop_cached : null;
                        var carrying = rem != null && rem > 0
                            ? 'your current bin — ' + rem + ' parts · goes back as a partial'
                            : 'your current bin — empty · goes back as an empty';
                        html += '<div class="os-od-line"><span class="os-od-key">Carrying</span><span class="os-od-val">' + esc(carrying) + '</span></div>';
                    }
                });
                html += '</div>';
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
                        html += ' data-action="' + esc(requestUrl) + '"';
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
                html += '<span style="font-size:18px;font-weight:600;color:' + (isActive ? '#fff' : '#666') + '">' + esc(code) + '</span>';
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
                    html += 'ORDER ACCEPTED';
                } else if (payloadQueued) {
                    html += 'QUEUED';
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
                html += '<div style="color:#666;font-style:italic;padding:12px">No payloads configured</div>';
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
            // CLEAR BIN. An unloader's goes through the CLEAR panel the board's
            // tap opens, which names the carrier type; a loader's posts
            // clear-bin itself.
            if (loaderOffersClear(binState, remaining)) {
                html += tileRole(entry) === 'consume'
                    ? actionBtn('CLEAR BIN', 'empty-tools', true, 'unload-panel:' + entry.node.id)
                    : actionBtn('CLEAR BIN', 'empty-tools', true,
                        '/api/process-nodes/' + entry.node.id + '/clear-bin');
            }
        } else {
            const btn = cellCardAction(entry, claim, remaining);
            if (btn) {
                html += actionBtn(btn.label, btn.cls, btn.enabled, btn.action, btn.why);
            }
            // The claim tiles' order descriptions, per the settled demo: the
            // live orders for this window, each with the Order / AMR / Final
            // destination rows, the inbound halves first (the orders delivering
            // here), the outbound halves second (the orders carrying the
            // window's bin to its outbound destination). A queued order's AMR
            // reads "not yet assigned" - Core names the robot at dispatch.
            // The split and the destination are the view's words (delivers_here,
            // destination off the leg's steps), the endpoint comparison behind
            // them: a swap's legs carry delivery_node blank and would all read
            // outbound, and a market drop reads its group, not "the source".
            const liveOrders = (entry.orders || []).filter(function(o) { return o.id && isActive(o.status); });
            if (liveOrders.length > 0) {
                var inbound = liveOrders.filter(function(o) { return orderIsHere(o, entry.node.name); });
                var outbound = liveOrders.filter(function(o) { return !orderIsHere(o, entry.node.name); });
                html += '<div class="os-order-desc">';
                inbound.concat(outbound).forEach(function(o) {
                    html += '<div class="os-od-half">' + esc(orderHalf(o, orderIsHere(o, entry.node.name))) + '</div>';
                    html += '<div class="os-od-line"><span class="os-od-key">Order</span><span class="os-od-val">' + esc(String(o.id)) + '</span></div>';
                    html += '<div class="os-od-line"><span class="os-od-key">AMR</span><span class="os-od-val">' + esc(o.robot_id || 'not yet assigned') + '</span></div>';
                    html += '<div class="os-od-line"><span class="os-od-key">Final destination</span><span class="os-od-val">' + esc(orderDestination(o)) + '</span></div>';
                });
                html += '</div>';
            }
            // SEND BACK, secondary to the card's own action: the server
            // decides the line (send_back, domain.SendBackLine) and this
            // renders it.
            if (entry.send_back) {
                html += sendBackCard(entry.send_back, entry.node.id);
            }

            // Quality containment: a produce node whose claim declares a
            // containment route can park the bin standing here into it, one
            // button on the present bin (the engine refuses when none is
            // there), shown beside the card's own action whenever the route is
            // configured.
            if (claim && claim.role === 'produce' && claim.containment_destination &&
                entry.bin_state && entry.bin_state.occupied) {
                html += actionBtn('SEND TO QUALITY HOLD', 'empty-tools', true,
                    '/api/process-nodes/' + entry.node.id + '/quality-hold');
            }
        }
    } else if (entry.containment_release_target) {
        // A containment position carries no claim (it stays inert to demand
        // and sourcing); the view stamps it because a producing claim names it
        // as a containment destination. Its one verb, Verify Good, walks a
        // checked bin to that claim's outbound; the release verb re-checks the
        // bin still stands here, so a stale screen cannot move a taken bin.
        const binState = entry.bin_state;
        if (binState && binState.occupied && binState.bin_id) {
            html += '<div style="font-size:12px;color:#999;margin-bottom:8px">Contained bin — releases to <strong style="color:#ccc">' +
                esc(entry.containment_release_target) + '</strong></div>';
            html += actionBtn('VERIFY GOOD — RELEASE TO FG', 'request', true,
                'release-containment:' + entry.node.core_node_name + '|' + binState.bin_id);
        } else {
            html += '<div style="padding:12px 16px;border-radius:8px;background:#1a1a1a;border:1px solid #444;color:#aab;font-size:14px;line-height:1.5">' +
                'Quality containment position. No bin here — contained bins arrive by the quality divert or a Recall.</div>';
        }
    }

    // ABANDON - SKIP THIS STEP: the per-node exit from a changeover stuck on
    // material that is not coming. The server decides when (can_skip,
    // domain.AbandonRefusal, the rule the abandon refuses on), so it is not
    // offered with a delivery on its way or a robot moving at the node. Its own
    // verb with a confirm, not the toast exit, which re-sends the REQUEST.
    if (task && entry.can_skip) {
        html += '<div class="modal-divider"></div>';
        html += actionBtn('ABANDON - SKIP THIS STEP', 'empty-tools', true, 'skip-step:' + entry.node.id);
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

// cellCardAction decides the one button a swap cell's card offers, as {label,
// cls, enabled, action[, why]}, or null when the cell has nothing to offer. A
// function and not an if/else inside renderModal, so the decision is pure
// (entry, claim and remaining in, one button out) and a test drives the whole
// ladder. The arm order is the contract: moving an arm moves a fix.
// PIN: TestJSUnits/operator-modal-departed.test.js
function cellCardAction(entry, claim, remaining) {
    const orders = entry.orders || [];
    // A departed leg (a robot carrying a bin away from a filled cell) is still
    // listed on the card as TO MARKET and drives nothing here: staged, inFlight
    // and swapPair take this list, so it cannot hold the cell busy. delivered
    // is the one exception (below).
    // PIN: TestJSUnits/operator-modal-departed.test.js (its story)
    const active = orders.filter(o => isActive(o.status) && !o.departed);
    const staged = active.find(isStationReleasable);
    // delivered is the exception the filter above must not swallow: a
    // single_robot leg departs (step 8) before it is delivered (step 9), and its
    // CONFIRM is the cell's count receipt, so a departed leg can still be signed
    // for. !auto_confirm on both terms: an auto-confirming leg passes delivered
    // for a second and needs no tap. PIN: TestJSUnits/operator-modal-departed.test.js
    const delivered = active.find(o => o.status === 'delivered' && !o.auto_confirm)
        || orders.find(o => o.status === 'delivered' && !o.auto_confirm);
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
        if (curtainHeld) {
            return { label: 'RELEASE (CURTAIN)', cls: 'close', enabled: false, action: '',
                why: 'The FG light curtain is not in its release state - the interlock blocks this release until it is.' };
        }
        return changeoverReleaseAction(entry, coPurpose);
    }
    if (entry.swap_ready) {
        // Two-robot swap: lineside robot has reached its wait point.
        // One click releases both legs unconditionally regardless of
        // Order A's state. swap_ready is the single gate (see
        // store/station_views.go ComputeSwapReady).
        if (curtainHeld) {
            return { label: 'RELEASE (CURTAIN)', cls: 'close', enabled: false, action: '',
                why: 'The FG light curtain is not in its release state - the interlock blocks this release until it is.' };
        }
        return { label: releaseWord, cls: 'request', enabled: true,
            action: 'release-prompt:/api/process-nodes/' + entry.node.id + '/release-staged|pair' };
    }
    if (entry.releases_as_pair && swapPair(active).length >= 2) {
        // A pair released as one, both legs alive and swap_ready false: an
        // explicit wait, not a single leg's RELEASE or a mid-swap REQUEST. Keyed
        // on releases_as_pair (store.ReleasesAsPair) and the pair's own legs
        // (swapPair), not the mode name or every order at the node, so one dead
        // leg drops the count and the survivor's own arm offers a button.
        // PIN: TestJSUnits/operator-modal-swap-pair.test.js, operator-modal-pair-wait.test.js
        const pair = swapPair(active);
        return { label: pairWaitingLabel(pair), cls: 'close', enabled: false, action: '' };
    }
    if (staged) {
        // Sequential / single-robot — single staged, single release.
        if (curtainHeld) {
            return { label: 'RELEASE (CURTAIN)', cls: 'close', enabled: false, action: '',
                why: 'The FG light curtain is not in its release state - the interlock blocks this release until it is.' };
        }
        return { label: releaseWord, cls: 'request', enabled: true,
            action: 'release-prompt:/api/orders/' + staged.id + '/release|' + staged.id };
    }
    if (delivered) {
        // No part count on the label: it would come from uop_remaining by
        // protocol.ManifestItem's count rule, which is Core's to derive.
        const confirmLabel = 'CONFIRM';
        if (Number.isInteger(delivered.id) && delivered.id > 0) {
            return { label: confirmLabel, cls: 'request', enabled: true,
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
        // well). The label is Core's queue_reason (pushed by OrderUpdate onto
        // the Edge row) as the operator reads it — the "Step N:" plan
        // position stripped (queueCauseWords), no "IN QUEUE:" prefix, since
        // the sentence already says the order waits — so a queued order does
        // not pretend a robot is moving. No sentence says WAITING alone.
        if (inFlight.status === 'queued') {
            const words = queueCauseWords(inFlight.queue_reason);
            return { label: words || 'WAITING',
                cls: 'close', enabled: false, action: '' };
        }
        if (inFlight.status === 'staged' && inFlight.release_sent) {
            // Released here, and sent: the robot is still parked until Core says
            // it moves, and then this reads ROBOT IN TRANSIT.
            return { label: RELEASED_SENT_LABEL, cls: 'close', enabled: false, action: '' };
        }
        if (inFlight.status === 'acknowledged') {
            // acknowledged is Core's intake ack, pre-dispatch — not a
            // moving robot. Show its own label instead of pretending a
            // robot is in transit.
            return { label: 'ORDER ACCEPTED', cls: 'close', enabled: false, action: '' };
        }
        // A FAULTED robot is not in transit. Core's own sentence — "Replanning",
        // or "Fault · <RDS reason> (<code>)" once it has lasted — so the press
        // says what the board says (fault_line, built server-side).
        if (inFlight.status === 'faulted') {
            return { label: inFlight.fault_line || 'Replanning', cls: 'close', enabled: false, action: '' };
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
        cls: 'request', enabled: true,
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
// until Core says its robot moves. PIN: TestJSUnits/operator-modal-lane-held.test.js
function isStationReleasable(o) {
    return o.status === 'staged' && !o.lane_held && !o.release_sent;
}

const WAITING_BASE = 'WAITING FOR OTHER ROBOT';
// OUTSIDE_WAIT is a pair Core holds for its on-deck (queue code
// waiting_for_outside): a carrier coming to it, or one a move is taking away.
const OUTSIDE_WAIT = 'WAITING FOR OUTSIDE MATERIAL';

// blockerPhrase is what one leg is doing, without the base label, so
// waitingLabel and pairWaitingLabel say the same thing about a leg.
// PIN: TestJSUnits/operator-modal-waiting.test.js
function blockerPhrase(blocker) {
    if (!blocker) return '';
    if (blocker.queue_reason) return blocker.queue_reason;
    switch (blocker.status) {
        case 'faulted':
            return blocker.fault_line || 'faulted, recovering';
        case 'queued':
            return 'queued';
        case 'acknowledged':
            return 'accepted, waiting for a robot to be dispatched';
        // dispatched reads as in transit.
        case 'dispatched':
        case 'in_transit': {
            const eta = formatETA(blocker.eta);
            return eta.empty ? 'in transit' : eta.text;
        }
        default:
            return '';
    }
}

// waitingLabel says why a pair is not releasable yet, off the leg not yet
// parked (blockerPhrase): this arm sits above the inFlight arm in
// cellCardAction, so without it the operator who cannot act would read a bare
// "WAITING FOR OTHER ROBOT". Core's queue_reason is preferred over the status
// word: a whole sentence, written apart from the status on the Edge row.
// PIN: TestJSUnits/operator-modal-waiting.test.js (its story)
function waitingLabel(blocker) {
    const phrase = blockerPhrase(blocker);
    return phrase ? WAITING_BASE + ' — ' + phrase : WAITING_BASE;
}

// pairWaitingLabel renders a held pair as one wait: the pair is one object at
// the release click and two at rest, and the rest state is what a person reads
// when a cell is stopped. In the order a person needs them:
//   POSITION  how many legs are parked, so "waiting" is not the whole story.
//   RELEASER  the leg the cell waits on, by order id so the two rows can be
//             matched on the orders page; named when there is exactly one.
//   CAUSE     every distinct cause across the pair (distinctQueueCauses).
// It decides nothing: the release, the >=2 guard and every admission gate are
// the same. Anything not a resolvable pair falls through to waitingLabel. A
// pair Core holds for its on-deck says WAITING FOR OUTSIDE MATERIAL first,
// keyed on the queue code (waiting_for_outside), not on Core's sentence.
// PIN: TestJSUnits/operator-modal-swap-pair.test.js, operator-modal-waiting.test.js
function pairWaitingLabel(pair) {
    const legs = (pair || []).filter(Boolean);
    if (legs.length < 2) return waitingLabel(legs[0] || null);

    // A leg released here and sent counts as moving: it read in transit at the
    // tap, and its robot leaves as soon as Core says so.
    const parked = legs.filter(function (o) { return o.status === 'staged' && !o.release_sent; });
    const moving = legs.filter(function (o) { return o.status !== 'staged' || o.release_sent; });
    const outside = legs.some(function (o) { return o.queue_code === 'waiting_for_outside'; });

    let label = (outside ? OUTSIDE_WAIT : WAITING_BASE) + ' — ' + parked.length + ' of ' + legs.length + ' parked';
    if (moving.length === 1) {
        const phrase = blockerPhrase(moving[0]);
        const who = moving[0].id ? 'order ' + moving[0].id : 'the other leg';
        // The releaser's own status word, not its queue sentence: the causes go
        // at the end, together, so the pair reads as one wait rather than two.
        const word = moving[0].queue_reason ? statusWordOf(moving[0]) : phrase;
        label += word ? '; ' + who + ' ' + word : '; ' + who + ' is the one to watch';
    }

    const causes = distinctQueueCauses(legs);
    return causes.length ? label + ' — ' + causes.join('; ') : label;
}

// statusWordOf is blockerPhrase's status half only — used when a leg HAS a queue
// sentence, so the sentence itself can be pooled with its partner's at the end
// of the label instead of appearing twice.
function statusWordOf(o) {
    return blockerPhrase({ status: o && o.status, eta: o && o.eta });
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
// leaves. The label says what happens next — the robot is on its way out —
// which is the operator's actual question after the tap. One short phrase,
// the tile pill's too.
const RELEASED_SENT_LABEL = 'RELEASED — ROBOT LEAVING';

// orderStatusChip renders one order for the modal's status line as escaped
// HTML (its caller does not escape it: a departed chip carries a span). A live
// order reads orderStatusLabel — the type and status in plain words, the
// order's own id inside Core's cause sentence, the place it waits in the
// group-with-node form — in its status's colour, the tile's dot hue, so the
// sentence sits in the colour the board already taught; a departed leg,
// leaving, is the one greyed word for it.
function orderStatusChip(o) {
    if (o.departed) {
        return '<span class="os-order-departed" style="color:#777">' +
            esc(TO_MARKET_LABEL) + '</span>';
    }
    const colour = STATUS_COLORS[o.status];
    const style = colour ? ' style="color:' + esc(colour) + '"' : '';
    return '<span' + style + '>' + esc(orderStatusLabel(o)) + '</span>';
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
}

// sendBackCard renders a tote press's SEND BACK line, as the server decided it
// (entry.send_back: its state, the outside, the cart's name, the outbound,
// whether CANCEL can act, and the pull's own queue reason). It spells no rule:
// enabled and disabled differ only in the button, and waiting shows the pull's
// sentence, Core's, when it has one. Amber, under the green REQUEST SWAP.
function sendBackCard(sb, nodeID) {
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
        html += actionBtn('SEND BACK', 'empty-tools', sb.state === 'enabled', base,
            'A swap or another delivery is on its way to this position or its outside');
    }
    return html + '</div>';
}

// panelNote is one of the tile's sentences in its panel, in a chip's colours.
const AMBER = 'background:#2a2410;color:#ffd98a;border:1px solid #6a5322';
const RED = 'background:#3a1f1a;color:#ffb3a8;border:1px solid #6a3028';
function panelNote(cls, colours, text) {
    return '<div class="' + cls + '" style="margin:8px 0;padding:10px 14px;border-radius:6px;' +
        colours + ';font-size:13px;line-height:1.4">' + esc(text) + '</div>';
}

// actionBtn is one of the panel's buttons. why, given, is the reason a button
// its own state disables cannot be tapped, written under it: a touch panel has
// no hover. A button whose request is in flight (posting) is drawn disabled, so
// a repaint mid-request cannot put it back, and says nothing.
function actionBtn(label, cls, enabled, action, why) {
    const said = why && !enabled ? '<div class="os-action-why">' + esc(why) + '</div>' : '';
    enabled = enabled && !posting.has(action);
    return '<button type="button" class="os-action-btn ' + cls + '"' +
        (!enabled ? ' disabled' : '') +
        ' data-action="' + esc(action) + '">' + esc(label) + '</button>' + said;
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

    // Quality containment: Verify Good on a containment tile. Posts the
    // release body the endpoint wants (node_name + bin_id) — the default
    // POST branch only knows how to send a payload_code, so this verb is
    // its own door. The station id is the actor; the engine stamps it.
    'release-containment': async (arg) => {
        const parts = arg.split('|');
        const nodeName = parts[0];
        const binID = parseInt(parts[1], 10);
        if (!nodeName || !binID) return;
        const from = opening;
        const ok = await postAction('/api/containment/release', {
            node_name: nodeName,
            bin_id: binID,
            actor: 'station-' + stationID,
        }, loadViewRef);
        if (ok) closeModalFrom(from);
    },

    'demand-card': (code) => {
        const sid = getSelectedNodeID();
        const entry = sid !== null ? findNodeByID(sid) : null;
        if (!entry) return;
        closeModal();
        // A loader tile carries no capacity: the load modal takes the part's.
        openLoadBin(entry.node.id, [code], 0);
    },

    // REPLACE PARTIAL: the load modal as a replace, the part filled in.
    'replace-partial': (code) => {
        const sid = getSelectedNodeID();
        const entry = sid !== null ? findNodeByID(sid) : null;
        if (!entry) return;
        closeModal();
        openLoadBin(entry.node.id, [code], 0, { replace: true });
    },

    // BRING PARTIAL HOME: the board card's confirm (operator-render.js
    // confirmClearLoaderHome), naming the home and the buffer spot.
    'bring-home': () => {
        const sid = getSelectedNodeID();
        const entry = sid !== null ? findNodeByID(sid) : null;
        const bring = entry ? bringHomeOf(entry) : null;
        if (!bring) return;
        closeModal();
        confirmClearLoaderHome(entry.node.id, bring.home, bring.spot, bring.partial);
    },

    // An unloader's CLEAR BIN: the CLEAR panel the board's tap opens, with the
    // window's carrier types (operator-render.js confirmUnloadSwap).
    'unload-panel': () => {
        const sid = getSelectedNodeID();
        const entry = sid !== null ? findNodeByID(sid) : null;
        if (!entry) return;
        const loader = loaderOf(entry) || {};
        const view = getView() || {};
        closeModal();
        // Lit as the board's card lights it (clearHighlight).
        confirmUnloadSwap(entry.node.id, carriersOf(entry),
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

    'skip-step': () => {
        const sid = getSelectedNodeID();
        const entry = sid !== null ? findNodeByID(sid) : null;
        if (!entry || !entry.changeover_task) return;
        confirmSkipChangeoverStep(getView().process.id, entry.node.id, entry.node.name,
            entry.changeover_task.situation, () => { closeModal(); if (loadViewRef) loadViewRef(); });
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

    // Default branch: POST to action URL. url|body_json format encodes a
    // payload in the data-action string.
    evt.currentTarget.disabled = true;
    let url = action;
    let body = undefined;
    if (action.includes('|')) {
        const parts = action.split('|');
        url = parts[0];
        body = { payload_code: parts[1] };
    }
    const from = opening;
    const ok = await postAction(url, body, loadViewRef);
    if (ok) closeModalFrom(from);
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
