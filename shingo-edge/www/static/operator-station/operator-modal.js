// esc is the one escape for markup built by concatenation, quotes included:
// this modal puts payload codes and node names inside attributes.
import { esc } from '/static/shared/esc.js';
import { UOP_WORD, countReading, countSaid } from '/static/shared/count-words.js';
import { fillColor, postAction, formatETA, withQueueCause, distinctQueueCauses, stationID } from './operator-util.js';
import {
    confirmRefuseSupply, confirmUndoSupplyRefusal, confirmSkipChangeoverStep, REFUSE_LABEL, UNDO_LABEL,
} from './operator-supply-refusal.js';
import {
    getView, getSelectedNodeID, setSelectedNodeID,
    findNodeByID, isReplenishing,
} from './operator-state.js';
import { openLoadBin } from './operator-load-bin.js';
import { openKeypad } from './operator-keypad.js';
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
//
// renderModal ends in `nodeModalContent.innerHTML = html`, which DESTROYS every
// button and builds new ones. If that lands between an operator's pointerdown
// and the click, the element the press started on no longer exists, so the
// browser never generates a click for it — the tap is silently swallowed and
// nothing reaches the server.
//
// The board refreshes on every changed view, and on a live plant the view
// changes constantly: Springfield 2026-07-31 measured ~30 view-changing events
// per minute sustained for a full hour (a consume node's PLC ticks alone
// guarantee it), i.e. a full modal teardown roughly every 2 seconds the whole
// time an operator was trying to press RELEASE.
//
// So: hold repaints for the duration of a press and apply the last one after.
// The narrow window is the fix — the alternative (skip repaints whenever the
// modal is open) leaves the operator looking at stale buttons for as long as
// they leave it open, which is a worse failure. The real end state is a keyed
// render that never replaces unchanged elements at all; see SHINGO_TODO "C3".
//
// Precedent: operator.js already skips the repaint while the release prompt is
// up, for the same underlying reason. This covers the modal itself.
// pressStartedAt is the RELEASE VALVE. pointerup/pointercancel are not
// guaranteed to arrive — a backgrounded tab, a gesture captured by the browser
// or a kiosk shell, a pointer that leaves the window — and without a valve a
// missed one would leave pressInFlight stuck true and freeze the modal forever
// on stale buttons. That is exactly the failure this mechanism exists to avoid,
// so it must not be able to cause it. A press outlives its own window: anything
// older than PRESS_MAX_MS is treated as never having ended.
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
// and another node's opened. Pinned by operator-safe-taps.test.js.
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
    // long enough to fire its click. See the pressInFlight comment above.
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
    // home's clear is Core's and sets no pointer (operator-modal-clear-running.test.js).
    if (isReplenishing(entry) || (entry.orders || []).some(o => isActive(o.status))) {
        const activeOrders = (entry.orders || []).filter(o => isActive(o.status));
        // EVERY non-terminal order is listed, departed ones included — the
        // control goes, the information stays. orderStatusChip renders a
        // departed leg as a greyed TO MARKET so the operator can see the tote
        // leaving without the card pretending the cell is busy.
        const statusText = activeOrders.length > 0
            ? activeOrders.map(orderStatusChip).join(', ')
            : 'Order in progress';
        html += '<div class="modal-status">[REP] ' + statusText + '</div>';
    } else {
        html += '<div class="modal-status">No active orders</div>';
    }

    if (task) {
        html += '<div class="modal-co-info">[CO] Changeover: ' + esc(task.situation) + ' - ' + esc(task.state) + '</div>';
    }
    html += '</div>'; // close header

    // Release-error chip: surfaces a Core-side recoverable failure (currently
    // only manifest_sync_failed) that has rolled the order back to Staged for
    // retry. The retry IS the existing release button below — no separate
    // action needed since the order is back in StatusStaged. Chip clears
    // automatically once the next release succeeds.
    if (entry.last_release_error) {
        html += '<div class="os-release-error-chip" style="' +
            'margin:8px 0;padding:10px 14px;border-radius:6px;' +
            'background:#3a1f1a;color:#ffb3a8;border:1px solid #6a3028;' +
            'font-size:13px;line-height:1.4">' +
            '<strong>Release error:</strong> ' + esc(entry.last_release_error) +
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

    // Skip-note chip: surfaces when a linked changeover complex order
    // reached terminal "skipped" — Core's no_source_bin path (the source
    // node was emptied externally, e.g. operator pulled the bin to quality
    // hold before the evac dispatched). The changeover state machine has
    // already advanced past this leg; the chip exists so the operator
    // knows the auto-skip happened and can recover manually if the
    // physical world doesn't actually match. A task in error carries the
    // reason START gave instead (failNodeTask), for the desktop Changeover
    // row where Retry and Skip are: it is not a skip, so no chip here.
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

    // Actions — state machine: only show the next step in the cycle.
    // Consume:  IDLE → REQUEST MATERIAL → (stage) → RELEASE → (drop) → CONFIRM
    // Produce:  same but REQUEST SWAP (the /finalize route) when node has parts;
    //           the manifest count locks at RELEASE, not here (Fix D).
    html += '<div class="modal-actions">';

    // CHILD TILE — this node is shown here only because the node it extends
    // lives on this station (a press-index position with no station of its own).
    // It owns no changeover task and no orders, so there is NOTHING to release
    // from here. Offering a release button would either no-op or, worse, act on
    // the parent's work from a tile that does not represent it. Render the
    // relationship and stop; the position is visible (which is the point — it used
    // to be invisible and got fork-trucked) but not actionable.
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
            // Keep acknowledged separate from in_transit: a robot actually en
            // route is "IN TRANSIT"; an acknowledged order (fleet accepted,
            // pre-dispatch) is NOT in transit and gets its own summary line.
            // A dispatched order is in transit here: it read so when its waybill
            // wrote the status, and still does now that Core tells `dispatched`.
            const inTransit = activeOrders.find(o => o.status === 'in_transit' || o.status === 'dispatched');
            const acknowledged = activeOrders.find(o => o.status === 'acknowledged');
            // PRE-DISPATCH, not literals. This read `'queued' || 'pending'` and
            // so left a waiting rung out (`sourcing`, while it was one) — an order
            // out hunting for material showed no demand card and no cause here,
            // on the one screen a floor operator actually uses.
            const queued = activeOrders.filter(o => isPreDispatch(o.status));
            // Loader can fill a parked empty bin even without a delivered L1
            // order. Post-2026-05-12, L1 retrieve_empty IS created when demand
            // fires but Core queues it (dropoff-capacity gate) until the
            // parked bin clears — so the demand-card sits in 'queued', not
            // 'delivered', while the bin is right there ready to fill.
            // LoadBin's no-L1 fallback (engine.LoadBin) creates the
            // L2 move-out directly, so any allowed payload is a valid pick.
            // Treat each card as if it were delivered for the purpose of
            // click-handling.
            //
            // Not while an unfinished order holds that empty (a home's clear):
            // Core would refuse the LOAD (emptyCarrierHeld).
            const parkedEmptyAtLoader = tileRole(entry) === 'produce' &&
                hasBin && binState && !binState.payload_code && !emptyCarrierHeld(entry);

            // Symmetric unloader case: full bin parked at unloader, U1 was
            // skipped (unloaderHasUsableFullPresent). No operator click action
            // is needed — the bin drains via PLC counters as parts are pulled
            // downstream — but the matching payload card should signal "this
            // is here, ready" instead of leaving the operator to think the
            // demand is unmet.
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
                // "2 orders waiting" tells the loader operator nothing they can
                // act on. Core's cause sentence does — and it is already on the
                // row. One line per distinct cause so a pair parked for the
                // same reason does not print it twice.
                //
                // WAITING, NOT QUEUED: this set is isPreDispatch — pending and
                // queued — so naming one rung mislabels the other.
                var causes = distinctQueueCauses(queued);
                html += '<div style="color:#999;font-size:12px;margin-bottom:10px">' + queued.length + ' order' + (queued.length > 1 ? 's' : '') + ' waiting</div>';
                causes.forEach(function(c) {
                    html += '<div style="color:#999;font-size:12px;margin-bottom:10px;padding-left:8px;border-left:2px solid #444">' + esc(c) + '</div>';
                });
            }

            // The node's own empty-out (U2) names no part, so it is matched by
            // source_node (isOwnEmptyOut) — but only where the node has ONE
            // row. With several rows a blank U2 belongs to none of them in
            // particular, and lighting all of them would be a false IN TRANSIT
            // on every part (operator-modal-home-transit.test.js).
            //
            // A card is active with a live order of its part; with none, on
            // the empty-bin-parked manual-request phase only (an empty bin and
            // demand, and no active order naming a part).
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
            // order first, a card with no order last, ties in the list's order
            // (a bug fixed: it counted the cards in the list's order).
            // Pinned by operator-safe-taps.test.js.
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
                // Keep acknowledged separate from in_transit: the card renders a
                // real transit order as IN TRANSIT and an acknowledged order as
                // its own ACKNOWLEDGED step, not a moving robot.
                // A dispatched order is in transit here, as above.
                var payloadInTransit = payloadOrders.find(function(o) { return o.status === 'in_transit' || o.status === 'dispatched'; });
                var payloadAcknowledged = payloadOrders.find(function(o) { return o.status === 'acknowledged'; });
                // Same widening as the summary block above, and `submitted` stays
                // beside the predicate rather than inside it: it is an Edge-lifecycle
                // word with no member in Core's pre-dispatch chapter, so folding it
                // into the shared list would put a status in a drift-pinned array
                // that the Go projector does not have.
                var payloadQueued = payloadOrders.find(function(o) { return isPreDispatch(o.status) || o.status === 'submitted'; });

                var parkedFullThisCode = parkedFullPayload === code;
                // BANDAID — pull this manual-request path when proper demand
                // signals land for loaders / unloaders.
                //
                // Idle-state clickability: when there's no bin and no order
                // for this payload, let the operator tap the card to issue a
                // Request Empty (produce loader) or Request Full (consume
                // unloader). Otherwise the loader HMI has no way to
                // create demand from the station — operators get a wall of
                // "no demand" cards with nothing actionable.
                //
                // Long term, loader demand should flow in automatically
                // (auto_push drains unloaders; upstream consume-side
                // reorder feeds loaders), so the operator never has
                // to manually request a bin from this screen. (The threshold
                // / lineside demand-signal route this list used to name was
                // deleted 2026-08, and Auto request part, which had no
                // trigger reader, was dropped by Edge v55.) Once that's
                // wired up, the canRequest branch — and the matching
                // /request-empty / /request-full URLs below — becomes dead
                // code and should be deleted instead of being left as a
                // permanent escape hatch.
                var idleNoDemand = !hasBin && !payloadOrders.length && !hasDemand;
                // NOT WHILE THE BINS ARE NOT KNOWN: "no bin" is then nobody's
                // finding, and a request would be made for a window that may
                // hold one (a bug fixed; operator-refresh.test.js). NOR AT A
                // STAGE 2 (takesBare): stage 1 brings its carts, and nothing is
                // asked into it (a bug fixed: one listing a part offered TAP TO
                // REQUEST FULL; operator-loader-station.test.js section 17).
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
                    html += 'ACKNOWLEDGED';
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
                // Guard delivered.id before building the URL: a half-built
                // complex order (Order B never created) can leave the order
                // record with a missing/zero ID. Posting that to chi yields
                // a default 404 from an unmatched route, which surfaces as
                // a useless "404 page not found" toast. Render the button
                // disabled so the operator refreshes instead of hammering.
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
            // tap opens, which names the carrier type (a bug fixed: it posted
            // clear-bin with no type, around the panel); a loader's posts as it
            // always did.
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
            // SEND BACK, secondary to the card's own action: the server
            // decides the line (send_back, domain.SendBackLine) and this
            // renders it.
            if (entry.send_back) {
                html += sendBackCard(entry.send_back, entry.node.id);
            }

            // Quality containment: a produce node whose claim declares a
            // containment route can park the bin standing here into it. One
            // button, acts on the present bin (the screens show one bin per
            // node); the engine refuses when no bin is there. Shows whenever
            // the route is configured — alongside the card's own action, not
            // instead of it.
            if (claim && claim.role === 'produce' && claim.containment_destination &&
                entry.bin_state && entry.bin_state.occupied) {
                html += actionBtn('SEND TO QUALITY HOLD', 'empty-tools', true,
                    '/api/process-nodes/' + entry.node.id + '/quality-hold');
            }
        }
    } else if (entry.containment_release_target) {
        // CONTAINMENT POSITION: this tile carries no claim by design — it must
        // stay inert to demand and sourcing — and the view stamped it because
        // some producing claim names it as a containment destination. Its one
        // verb is Verify Good: a bin the inspector has checked walks to that
        // claim's outbound (the FG drop). The release verb re-checks the bin
        // is still standing here before it creates anything, so a stale
        // screen cannot move a bin a robot already took.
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

    // 4-step CO ladder (STAGE → EMPTY → RELEASE → SWITCH) only renders for
    // tool-change-style flows where the operator must manually advance each
    // phase. For a regular swap with no tool change, the top-region RELEASE
    // (swap_ready path) does the whole thing in one click; showing the ladder
    // implies a workflow the operator shouldn't be doing and makes EMPTY FOR
    // TOOL CHANGE clickable when no tool change is actually required.
    //
    // Marker logic:
    //   - situation='evacuate': a tool change at this node (the outgoing
    //     claim marks it; domain.ChangeoverSituation). Always show.
    //   - situation='drop' + the from-claim marks this node for a tool change
    //     (the planner keeps the task at empty_requested until pickup).
    //   - Otherwise: hide. The simple top-region RELEASE covers the case.
    const marks = (claim && claim.changeover_evac_nodes) || [];
    const needsToolChangeFlow = task && (
        task.situation === 'evacuate' ||
        (task.situation === 'drop' && marks.indexOf(entry.node.core_node_name) >= 0)
    );
    if (task && needsToolChangeFlow) {
        const view = getView();
        const pid = view.process.id;
        const nid = entry.node.id;
        const hasTarget = !!entry.target_claim;

        html += '<div class="modal-divider"></div>';

        html += actionBtn('STAGE NEXT MATERIAL', 'stage',
            task.state === 'pending' && hasTarget,
            '/api/processes/' + pid + '/changeover/stage-node/' + nid);

        html += actionBtn('EMPTY FOR TOOL CHANGE', 'empty-tools',
            task.state === 'staging_requested',
            '/api/processes/' + pid + '/changeover/evacuate-node/' + nid);

        html += actionBtn('RELEASE INTO PRODUCTION', 'release-production',
            task.state === 'empty_requested',
            '/api/processes/' + pid + '/changeover/deliver-material/' + nid);

        html += actionBtn('SWITCH TO TARGET', 'switch-target',
            task.state === 'release_requested' || task.state === 'released',
            '/api/processes/' + pid + '/changeover/switch-node/' + nid);
    }

    // ABANDON - SKIP THIS STEP: the per-node exit from a changeover stuck on
    // material that is not coming. The server decides when it is offered
    // (can_skip — domain.AbandonRefusal, the rule the abandon itself refuses on),
    // so it is never shown with a delivery on its way or a robot moving at the
    // node. Its own verb with a confirm, not the toast exit: that one re-sends
    // the refused REQUEST, which a skip must not do.
    if (task && entry.can_skip) {
        html += '<div class="modal-divider"></div>';
        html += actionBtn('ABANDON - SKIP THIS STEP', 'empty-tools', true, 'skip-step:' + entry.node.id);
    }

    html += '</div>'; // close actions

    html += '<div class="modal-actions" style="margin-top:12px">';
    html += '<button type="button" class="os-action-btn close" data-action="close">CLOSE</button>';
    html += '</div>';

    // THE SUPPLY REFUSAL, BELOW EVERYTHING ELSE AND BEHIND A RULE.
    //
    // Every other control on this modal acts on the material in front of the
    // operator. This one tells somebody at another node that their parts are not
    // coming, which is a different kind of act, so it does not share a row with
    // them. Last and separated, not hidden: reaching it must never require
    // knowing it is there.
    //
    // Only on loader windows, matching what the server will accept — a node that
    // is not a manual-swap window renders no loader card, so a refusal against it
    // could not have come from a person looking at one.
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
// for a carrier with units, as always, and for one that came back labelled but
// not stocked (Core's count at 0 or below, binState.stocked false). That carrier has no outbound move
// coming; LOAD refuses it and names the clear (row L item 5), so the clear must
// be on the card. Pure, so operator-modal-loader-clear.test.js drives it.
function loaderOffersClear(binState, remaining) {
    if (!binState || !binState.occupied) return false;
    if (remaining > 0) return true;
    return !!binState.payload_code && !binState.stocked;
}

// cellCardAction decides the ONE button a swap cell's card offers, and returns
// it as {label, cls, enabled, action} — or null when the cell has nothing to
// offer at all.
//
// ── WHY IT IS A FUNCTION AND NOT AN IF/ELSE INSIDE renderModal ────────────
//
// The bug this chain shipped was a HIDDEN BUTTON: the operator wanted REQUEST
// SWAP, the backend would have accepted it, and the card rendered a disabled
// ROBOT IN TRANSIT instead. That is a decision, not a rendering, and a decision
// buried in a DOM-writing function is one nothing can test. Pulled out here it
// is pure — entry, claim, remaining in, one button description out — and
// operator-modal-departed.test.js drives the whole ladder through it.
//
// The arm order IS the contract. Each arm below carries the incident that put
// it where it is; moving one moves a fix.
function cellCardAction(entry, claim, remaining) {
    const orders = entry.orders || [];
    // DEPARTED LEGS DRIVE NOTHING HERE, and that is the whole point of this
    // filter. A departed leg is a robot carrying a bin AWAY from a cell whose
    // positions are all filled — it is still a live order, it is still LISTED
    // on the card as TO MARKET, and the operator can still see the tote is on
    // its way out. What it must not do is decide this button.
    //
    // Springfield press trial 2026-09-02: under the flip, R1 clears the press
    // and drives to the supermarket while R2 puts the fresh carrier on.
    // `inFlight` picked up the departed R1 and rendered a disabled ROBOT IN
    // TRANSIT, so the operator watched a balanced cell sit idle for the length
    // of a supermarket round trip with no button to press. The button they
    // wanted existed; the card would not show it.
    //
    // Three consumers take this list whole — staged, inFlight and swapPair.
    // `delivered` is the one exception; see below.
    const active = orders.filter(o => isActive(o.status) && !o.departed);
    const staged = active.find(isStationReleasable);
    // DEPARTED IS NOT UNCONFIRMABLE, and this fallback is the exception the
    // filter above must not swallow. single_robot's one leg places the fresh
    // bin on the press at step 7, departs at step 8 when it lifts the old bin
    // off outbound staging, and reaches `delivered` at step 9 — so its CONFIRM,
    // the cell's only count receipt, would never be offered. A departed leg
    // still cannot hold the cell BUSY (it stays out of staged / inFlight /
    // swapPair); it can still be signed for.
    //
    // !auto_confirm IS ON BOTH TERMS, and it closes a hazard that predates
    // departure entirely. An auto-confirming leg passes through `delivered` for
    // about a second on its way to confirmed, and a card refreshed inside that
    // window armed CONFIRM on it — a receipt for a tote nobody at the press can
    // see, on a leg that was going to close itself. Nothing is lost by refusing:
    // an auto-confirm leg's receipt is automatic, so there was never a tap for
    // this arm to take. Unflipped press-index R1 is the case that needs it on
    // the FIRST term — it auto-confirms and never departs, so the fallback's
    // copy never sees it.
    //
    // Two terms rather than one, and the order is the point: a leg still working
    // the cell outranks one that has left. They differ only in scope.
    const delivered = active.find(o => o.status === 'delivered' && !o.auto_confirm)
        || orders.find(o => o.status === 'delivered' && !o.auto_confirm);
    const inFlight = active.find(o => !staged && !delivered);

    // FG light-curtain interlock (render half): curtain_ok === false greys
    // the release. The real interlock is the gate at the release verbs,
    // which reads WarLink directly at the click; this is the button only
    // promising what the gate will allow. curtain_ok is absent when the
    // node is not gated - the button behaves exactly as before.
    const curtainHeld = entry.curtain_ok === false;
    // A produce RELEASE that will ship the bin short reads RELEASE SHORT: the
    // server's release_short, from the one helper the release's declaration
    // reads (NodeClaim.ReleaseShort), so the word and what Core books cannot
    // disagree. One tap either way; the operator may wait for the pack. The
    // changeover arms below keep their own words: a changeover never declares.
    const releaseWord = entry.release_short ? 'RELEASE SHORT' : 'RELEASE';
    // A changeover tile's RELEASE names the decision it makes (SHAPE 3.8):
    // the purpose of the station wait a leg is parked at, from the server's
    // release_purposes. It posts that purpose, so a "ready" press can never
    // carry a leg through "tooling done".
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
            action: 'release-prompt:/api/process-nodes/' + entry.node.id + '/release-staged' };
    }
    if (entry.releases_as_pair && swapPair(active).length >= 2) {
        // A pair released as one, in progress with BOTH legs still alive but
        // swap_ready false — the gating robot hasn't reached its wait point.
        // Show explicit waiting state instead of the per-order RELEASE
        // branch (would release one leg, bypass disposition prompt) or
        // idle REQUEST SWAP/REQUEST (don't apply mid-swap).
        //
        // THE ORDER GRAPH AND A DECLARED PROPERTY, NEVER THE MODE NAME. This arm
        // tested swap_mode === 'two_robot', so a press-index pair — released as
        // one just the same — fell through to a single leg's button and never
        // read as one wait. Two linked legs alone is not the test either:
        // sequential and single_robot link their legs and release them one at a
        // time, so keyed on the graph alone this arm would take their RELEASE.
        // releases_as_pair is the server's answer to "is this pair released
        // together" (store.ReleasesAsPair) — the gate swap_ready sits behind.
        //
        // COUNT THE PAIR, NOT THE ROOM. This guard is the recovery
        // surface: when one leg dies the count drops to <=1, this arm
        // steps aside, and the survivor's own staged/delivered/inFlight
        // branch offers a working button. Counting every active order at
        // the node instead of the pair's own legs let ANY unrelated
        // order pad the count and hold the disabled button up — and a
        // finished order can linger in that list indefinitely, because
        // `delivered` is not terminal and a Core-side confirm used to
        // never reach the Edge. Springfield ALN_001 carried such a row
        // for 2½ hours. The escape hatch was hostage to a ghost.
        //
        // A DEPARTED leg is out of `active` before the count is taken, so a
        // pair whose evac has left the cell no longer reads as two legs in
        // flight — which is exactly the state the next swap may start from.
        //
        // The label carries the REASON (waitingLabel): this arm sits
        // above the inFlight arm, so without it the operator gets the
        // one label in this chain that explains nothing. The blocker is
        // the leg that is not parked — the robot they are waiting on.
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
            action: 'release-prompt:/api/orders/' + staged.id + '/release' };
    }
    if (delivered) {
        // A part-count label on this button was attempted and never worked: it
        // gated on Array.isArray of a manifest Core has always shipped as an
        // object, and summed a `quantity` field the manifest line no longer
        // carries at all. Deleted rather than annotated — git remembers, and
        // ten lines of prose explaining unreachable code is a thing every
        // future reader has to disprove. If the label is wanted, the count is
        // derived from uop_remaining by protocol.ManifestItem's count rule and
        // Core is where it would come from.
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
        // Disabled button when any non-staged/non-delivered active
        // order exists for this node. Catches the duplicate-order
        // case (operator presses swap, sees nothing happen because
        // it's queued, presses again) without any backend dedup —
        // the HMI just won't let them re-submit while one is in
        // flight. Backend safety-net dedup is a separate Core
        // concern; this is the cheap visible-to-the-operator fix.
        //
        // Status-aware label so a queued order doesn't pretend a
        // robot is moving when capacity gating is actually what's
        // holding it. queue_reason is pushed by Core via OrderUpdate
        // and stored on the edge order row; show it when available.
        if (inFlight.status === 'queued') {
            return { label: inFlight.queue_reason ? 'IN QUEUE: ' + inFlight.queue_reason : 'IN QUEUE',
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
            return { label: 'ACKNOWLEDGED', cls: 'close', enabled: false, action: '' };
        }
        // A FAULTED robot is not in transit. Core's own sentence — "Replanning",
        // or "Fault · <RDS reason> (<code>)" once it has lasted — so the press
        // says what the board says (fault_line, built server-side).
        if (inFlight.status === 'faulted') {
            return { label: inFlight.fault_line || 'Replanning', cls: 'close', enabled: false, action: '' };
        }
        // ROBOT IN TRANSIT is a cell WAITING on a delivery. Its opposite
        // number is TO MARKET — a cell already balanced, with a robot taking
        // the old bin away — and a departed leg can never reach this arm.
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
        // At a manual_swap claim no part is sent (ruling 1): Core chooses the
        // empty from the loader's mix; the first allowed would pick a home.
        const url = '/api/process-nodes/' + entry.node.id + '/request-empty';
        return { label: 'REQUEST EMPTY', cls: 'request', enabled: true,
            action: claim.swap_mode === 'manual_swap' ? url : url + '|' + allowed[0] };
    }
    // RELEASE EMPTY and RELEASE PARTIAL removed from operator HMI;
    // backend endpoints stay for changeover/supervisor use.
    return { label: 'REQUEST MATERIAL', cls: 'request', enabled: true,
        action: '/api/process-nodes/' + entry.node.id + '/request' };
}

// swapPair narrows a node's active orders to the two legs that are actually a
// coordinated pair, following the durable sibling pointer both legs carry
// (LinkOrderSiblings, stamped at creation by every site that creates a pair).
//
// THE NODE'S ACTIVE LIST IS NOT THE PAIR. It is "every non-terminal order whose
// process_node_id is this node", which includes leftovers: `delivered` is not a
// terminal status, so an order Core finished but Edge never heard about stays in
// it forever. Springfield ALN_001, 2026-08-03 — order 3980 sat there from 18:49
// to 22:39. Two consumers read that list positionally and both got the wrong
// answer from it: the blocker label (`find` first non-staged, over a list sorted
// by created_at, so the OLDEST leftover won and the operator was shown a stale
// "Waiting for material: SYN-PART13E.06" naming the style they were changing
// away from) and the >=2 count that decides whether the disabled WAITING button
// appears at all.
//
// Resolution order matters. Anchor on the staged leg first: during a swap that
// is the parked robot, the one fact the operator can see with their own eyes.
// Fall back to any leg carrying a sibling pointer, so a pair with neither leg
// parked still resolves.
//
// Returns [] when no pair can be resolved — a missing sibling pointer is a real
// state (changeover_applier's LinkOrderSiblings is log-and-continue). Empty
// fails the >=2 guard, so the chain falls through to the per-order branches and
// the operator keeps a working button. That is the safe direction: the failure
// mode of guessing is a disabled button with a false explanation, which is
// exactly what this replaces.
function swapPair(active) {
    const anchor = active.find(o => o.status === 'staged' && o.sibling_order_id)
        || active.find(o => o.sibling_order_id);
    if (!anchor) return [];
    const sibling = active.find(o => o.id === anchor.sibling_order_id);
    return sibling ? [anchor, sibling] : [];
}

// waitingLabel explains WHY a two-robot swap is not releasable yet, reading it
// off the leg that is not yet parked.
//
// THE BRANCH THIS SERVES USED TO SAY NOTHING. The two-robot "waiting" arm sits
// ABOVE the inFlight arm in renderModal's if/else chain, and inFlight is the
// only place that renders queue_reason / ACKNOWLEDGED / IN QUEUE / ROBOT IN
// TRANSIT. So for a two-robot swap — the one case where the operator cannot act
// and most needs to know why — the chain terminated on a bare "WAITING FOR
// OTHER ROBOT" and every explanatory label below was unreachable.
//
// Springfield ALN_003, 2026-07-31: 32 minutes of bare "WAITING FOR OTHER ROBOT"
// while the supply leg fought three navigation faults the Edge had already
// recorded, then the abandon sweep took both legs. Measured again the same day
// on the next pair: 38 minutes reading "acknowledged" on the board while Core
// held it queued on `waiting_for_material` with no bin in the pool.
//
// queue_reason is preferred over the status word because it is a whole sentence
// from Core ("Waiting for material: SYN-PART07A.06") and because it survives
// the status-write path independently — SetOrderQueueReason bypasses the
// transition validator, so the reason lands on the Edge row even in the window
// where the status push itself was refused.
// isStationReleasable reports whether a staged order's wait belongs to THIS
// station, and is therefore something the RELEASE button can satisfy.
//
// A LANE-HELD order is staged on a wait CORE owns: the robot is parked at a
// lane's gate point and the precondition is a lane being safe to enter, which
// nobody at a station can observe or bring about. Core refuses such a release
// outright, so a button here would be one whose only correct outcome is an error.
//
// The order still renders — it drops through to the waiting arm, which shows its
// status and, when Core has given one, its reason. The CONTROL goes; the
// information stays. Suppressing the status instead would leave the tile claiming
// a parked robot is still driving.
// changeoverReleasePurpose is the changeover decision a tile's RELEASE makes:
// the first purpose, in the order a cell owes them, that a leg at this node is
// parked at, or null. A node the changeover leaves unchanged keeps its
// production button (L10), and so does a node whose legs carry no stored
// purposes (orders created before Edge v8).
function changeoverReleasePurpose(entry) {
    const task = entry.changeover_task;
    if (!task || task.situation === 'unchanged') return null;
    const p = (entry.release_purposes || []).find(rp => rp.ready && rp.purpose !== 'swap');
    return p ? p.purpose : null;
}

// changeoverReleaseAction is the labelled button for that decision. The
// purpose and node ride the URL: they are which button was pressed, and the
// release prompt's body stays the operator's disposition.
function changeoverReleaseAction(entry, purpose) {
    return {
        label: purpose === 'tooling_done' ? 'RELEASE: TOOLING DONE' : 'RELEASE: READY',
        cls: 'request', enabled: true,
        action: 'release-prompt:/api/processes/' + entry.node.process_id + '/changeover/release?node_id=' +
            entry.node.id + '&purpose=' + purpose,
    };
}

// A leg whose release for its wait has gone out (release_sent) is released,
// still staged until Core says its robot moves: RELEASE goes at the tap.
function isStationReleasable(o) {
    return o.status === 'staged' && !o.lane_held && !o.release_sent;
}

const WAITING_BASE = 'WAITING FOR OTHER ROBOT';
// OUTSIDE_WAIT is a pair Core holds for its on-deck (queue code
// waiting_for_outside): a carrier coming to it, or one a move is taking away.
const OUTSIDE_WAIT = 'WAITING FOR OUTSIDE MATERIAL';

// blockerPhrase is what ONE leg is doing, without the base label.
//
// Split out of waitingLabel so the pair-shaped label below can say the same
// thing about a named leg mid-sentence. Every string it returns is what
// waitingLabel already produced — the pins in operator-modal-waiting.test.js
// assert the composed output and are unchanged.
function blockerPhrase(blocker) {
    if (!blocker) return '';
    if (blocker.queue_reason) return blocker.queue_reason;
    switch (blocker.status) {
        case 'faulted':
            return blocker.fault_line || 'faulted, recovering';
        case 'queued':
            return 'queued';
        case 'acknowledged':
            return 'acknowledged, not yet dispatched';
        // dispatched reads as in transit, as it did when the waybill made it so.
        case 'dispatched':
        case 'in_transit': {
            const eta = formatETA(blocker.eta);
            return eta.empty ? 'in transit' : eta.text;
        }
        default:
            return '';
    }
}

function waitingLabel(blocker) {
    const phrase = blockerPhrase(blocker);
    return phrase ? WAITING_BASE + ' — ' + phrase : WAITING_BASE;
}

// pairWaitingLabel renders a held pair as ONE wait.
//
// THE PAIR IS ONE OBJECT AT THE RELEASE CLICK AND TWO OBJECTS AT REST, and the
// rest state is the one a person is looking at when a cell is stopped. This site
// used to take a single leg — `pair.find(o => o.status !== 'staged')` — and show
// only its cause. So a pair parked for two different reasons told the operator
// about one of them, chosen by list order, and said nothing about where the
// other leg was. Two rows, two causes, one shown.
//
// Three things, in the order a person needs them:
//
//   POSITION  how many legs are parked, so "waiting" is not the whole story.
//   RELEASER  the leg the cell is actually waiting on, named by order id so the
//             two rows can be correlated on the orders page. Only when there is
//             exactly ONE such leg — naming two releasers names none.
//   CAUSE     every DISTINCT cause across the pair. distinctQueueCauses exists
//             for exactly this ("a swap pair parked for the same reason has one
//             reason, not two identical lines") and was not being called here.
//
// IT DECIDES NOTHING. This is a label. The release affordance, the >=2 guard and
// every admission gate are untouched — a pair that could not be released before
// still cannot, and one that could still can.
//
// Anything that is not a resolvable pair falls through to waitingLabel, so every
// single-blocker shape it pins renders exactly as it did.
//
// A PAIR CORE HOLDS FOR ITS ON-DECK says so first: WAITING FOR OUTSIDE MATERIAL
// in place of the other-robot base, keyed on the queue code
// (waiting_for_outside), never on the sentence, which is Core's to reword.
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
// leaves. One short phrase, the tile pill's too.
const RELEASED_SENT_LABEL = 'RELEASED · SENT';

// orderStatusChip renders one order for the modal's status line, returning
// ESCAPED HTML (its caller no longer escapes, because a departed chip carries
// a span).
//
// The status word stays for a live order and the cause is appended to it: an
// operator reading "retrieve: queued" cannot tell a capacity gate from a
// missing bin, and Core already generated the sentence that distinguishes them.
// A departed leg has no cause worth showing and no status the operator can act
// on — it is leaving — so it collapses to the one word for it, greyed.
function orderStatusChip(o) {
    if (o.departed) {
        return '<span class="os-order-departed" style="color:#777">' +
            esc(TO_MARKET_LABEL) + '</span>';
    }
    return esc(withQueueCause(o.order_type + ': ' + o.status, o));
}

// actionBtn is one modal button. A button whose request is in flight is drawn
// disabled, so a repaint mid-request cannot put it back (posting).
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
            'A swap or another delivery is on its way to this press');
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
// no hover. A button greyed only while its own post is in flight says nothing.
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

    'keypad': (arg) => {
        const parts = arg.split(':');
        const nodeID = parseInt(parts[0], 10);
        const remaining = parseInt(parts[1], 10) || 0;
        closeModal();
        openKeypad(nodeID, remaining);
    },

    // Returned, so the action stays in flight (posting) while a release with
    // one outcome posts at once.
    'release-prompt': (url) => {
        const sid = getSelectedNodeID();
        const entry = sid !== null ? findNodeByID(sid) : null;
        return openReleasePrompt(url, entry);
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
// Pinned by operator-safe-taps.test.js.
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
