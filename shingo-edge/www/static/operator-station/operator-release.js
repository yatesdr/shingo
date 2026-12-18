// esc is the one escape for markup built by concatenation, quotes included:
// the prompt puts payload codes inside attributes.
import { esc } from '/static/shared/esc.js';
import { countBracketed, countOfSaid, countReading, countSaid, typedNote } from '/static/shared/count-words.js';
import { ratioFor } from './operator-board-model.js';
import { postAction } from './operator-util.js';
import { getView, getSelectedNodeID, findNodeByID } from './operator-state.js';
import { openKeypad } from './operator-keypad.js';

const nodeModal = document.getElementById('node-modal');
const nodeModalContent = document.getElementById('node-modal-content');

// releasePromptState is the prompt on screen, or null. It stays set while its
// release is in flight (posting), so the board does not repaint the modal under
// it and a refusal leaves it live; it is cleared when the answer is a yes, and
// when the modal closes (closeModal calls closeReleasePrompt).
// PIN: TestJSUnits/operator-safe-taps.test.js
let releasePromptState = null;
let renderModalRef = null;
let modalOpeningRef = null;
let closeModalFromRef = null;
let loadViewRef = null;

// refs: renderModal; modalOpening and closeModalFrom, so a release closes only
// the modal it came from (operator-modal.js); loadView.
export function setReleaseRefs(refs) {
    renderModalRef = refs.renderModal;
    modalOpeningRef = refs.modalOpening;
    closeModalFromRef = refs.closeModalFrom;
    loadViewRef = refs.loadView;
}

function modalOpening() {
    return modalOpeningRef ? modalOpeningRef() : 0;
}
function closeModalFrom(opening) {
    if (closeModalFromRef) closeModalFromRef(opening);
}

export function isReleasePromptOpen() {
    return releasePromptState !== null;
}

function allowedPayloadsForEntry(entry) {
    if (!entry) return [];
    const claim = entry.active_claim;
    if (!claim) return [];
    if (claim.allowed_payload_codes && claim.allowed_payload_codes.length > 0) {
        return claim.allowed_payload_codes.slice();
    }
    if (claim.payload_code) return [claim.payload_code];
    return [];
}

// calledBy is the station name, trimmed. A whitespace-only station name (a
// row created with " ") is truthy in JS, would ship as called_by=" ", and the
// backend's TrimSpace check rejects it as "release requires called_by" — so
// it is trimmed before the fallback, and a blank name falls back to "operator".
function calledByFromView() {
    const view = getView();
    const stationName = (view && view.station && view.station.name)
        ? String(view.station.name).trim() : '';
    return stationName || 'operator';
}

// capture_lineside with nothing pulled — the body a consume release at zero
// with no payload chips posts: the disposition names what was pulled to
// lineside, and the answer is "nothing". A produce release posts releaseBody
// instead.
function releasedNothingBody(calledBy) {
    return {
        disposition: 'capture_lineside',
        qty_by_part: {},
        qty_by_part_suggested: {},
        called_by: calledBy,
    };
}

// releaseBody is a produce release's body: no disposition, which Core reads as
// "no manifest action", so the carrier's contents are left alone. It declares
// nothing either: whether the bin is booked full is the engine's, at the
// finalize (declaredFull, from the claim's pack tolerance), as the tile's
// RELEASE / RELEASE SHORT reads it. An empty capture_lineside here would be
// the RELEASE EMPTY wire shape and clear a full bin at a changeover.
// PIN: TestJSUnits/operator-release-single-outcome.test.js (its story)
function releaseBody(calledBy) {
    return { called_by: calledBy };
}

// ── A RELEASE WITH ONE OUTCOME DOES NOT ASK ─────────────────────────────
// singleOutcomeReleaseBody returns the body a prompt with a single actionable
// button would post, so RELEASE does not ask the operator to tap again, or
// null when the modal holds a real choice. The prompt collects a disposition,
// and two shapes have none:
//   produce role           the engine discards the disposition for produce, so
//                          RELEASE posts releaseBody and the prompt (consume
//                          framing throughout) does not open. RELEASE SHORT's
//                          own screen (offersReleaseFull) is checked first.
//   consume, no payloads,  no chip grid, and the PARTIAL and UNDER COUNT arms
//   remaining_uop == 0     need remaining_uop > 0: RELEASE EMPTY + CANCEL.
// remaining_uop > 0 renders the choice between PULL PARTS, RELEASE PARTIAL and
// BIN EMPTY (UNDER COUNT). Consume at zero WITH payload chips also renders:
// a chip is keypad-editable, the one path for "the bin said zero but I took
// parts off it". PIN: TestJSUnits/operator-release-single-outcome.test.js
function singleOutcomeReleaseBody(entry, payloads) {
    const claim = entry && entry.active_claim;
    if (!claim) return null;
    if (claim.role === 'produce') return releaseBody(calledByFromView());
    if (payloads.length > 0) return null;
    // Stricter than the renderer: renderReleasePromptStep1 reads a missing
    // remaining_uop_cached as 0 to choose a label, but here that default would
    // auto-post a manifest-clearing disposition for a bin whose count never
    // loaded. Unknown is not zero: the modal opens and the operator looks.
    const rt = entry && entry.runtime;
    if (!rt || rt.remaining_uop_cached == null) return null;
    if (rt.remaining_uop_cached > 0) return null;
    return releasedNothingBody(calledByFromView());
}

// ── RELEASE SHORT asks: partial or full ─────────────────────────────────
// A produce RELEASE that would ship its bin short (the tile reads RELEASE
// SHORT: a strict claim, a count short of the pack and outside its tolerance)
// is the one produce release with a choice: the count is the PLC's, and a cart
// the person at the line sees is full can count short. RELEASE PARTIAL posts
// releaseBody: the count ships and Core sends the cart to its partial home.
// RELEASE FULL posts releaseFullBody: the finalize declares the claim's pack
// (NodeClaim.ReleaseFullAt). Neither carries a disposition, so neither can
// clear the bin; a changeover's release does not offer it (it ships the real
// count). PIN: TestJSUnits/operator-release-single-outcome.test.js
function offersReleaseFull(entry, url) {
    const claim = entry && entry.active_claim;
    return !!(claim && claim.role === 'produce' && entry.release_short && !isChangeoverRelease(url));
}

function releaseFullBody(calledBy) {
    return { called_by: calledBy, declare_full: true };
}

// releaseFullPromptHTML is RELEASE SHORT's screen: the count against the pack,
// and the two answers.
function releaseFullPromptHTML(entry) {
    const rt = entry && entry.runtime;
    const counted = rt && rt.remaining_uop_cached != null ? rt.remaining_uop_cached : 0;
    const claim = entry && entry.active_claim;
    const pack = claim && claim.uop_capacity ? claim.uop_capacity : 0;
    const ratio = ratioFor(null, entry, '');
    // Above a ratio of 1 the UoP, the parts in brackets (count-words.js).
    const countedWords = countOfSaid(counted, pack, ratio, counted + ' of ' + pack);
    const packWords = countBracketed(pack, ratio, String(pack), '');
    let html = '';
    html += '<div class="modal-header">';
    html += '<div class="modal-node-name">Release</div>';
    html += '<div class="modal-payload">Counted ' + esc(countedWords) + '</div>';
    html += '<div class="modal-payload">RELEASE FULL books it as ' + esc(packWords) + ' and logs the count.</div>';
    html += '</div>';
    html += '<div class="modal-actions">';
    html += '<button type="button" class="os-action-btn release-empty" data-action="release-short-partial">RELEASE PARTIAL</button>';
    html += '<button type="button" class="os-action-btn request" data-action="release-short-full">RELEASE FULL</button>';
    html += '<button type="button" class="os-action-btn close" data-action="release-cancel">CANCEL</button>';
    html += '</div>';
    return html;
}

function renderReleaseFullPrompt() {
    const state = releasePromptState;
    if (!state) return;
    state.screen = renderReleaseFullPrompt;
    nodeModalContent.innerHTML = releaseFullPromptHTML(state.entry);
    nodeModalContent.querySelectorAll('[data-action]').forEach(function(btn) {
        btn.addEventListener('click', handleReleasePromptAction);
    });
    nodeModal.classList.add('active');
}

// Pulled-to-lineside qty is a property of the running style, so read the
// active claim first; fall back to target claim on cold-start.
function linesideSoftThresholdForEntry(entry) {
    if (!entry) return 0;
    const claim = entry.active_claim || entry.target_claim;
    if (!claim) return 0;
    const v = parseInt(claim.lineside_soft_threshold, 10);
    return isNaN(v) || v < 0 ? 0 : v;
}

export async function openReleasePrompt(url, entry) {
    if (offersReleaseFull(entry, url)) {
        releasePromptState = { url, entry, posting: false, screen: renderReleaseFullPrompt };
        renderReleaseFullPrompt();
        return;
    }
    const payloads = allowedPayloadsForEntry(entry);

    // Nothing to ask, so no ask: it posts the body the modal's single button
    // would have posted, so the wire shape and the engine's reading are the
    // same. releasePromptState is not set, so the modal does not open and
    // isReleasePromptOpen() stays false for the SSE re-render guard.
    const direct = singleOutcomeReleaseBody(entry, payloads);
    if (direct) {
        const opening = modalOpening();
        const ok = await postAction(url, direct, loadViewRef);
        if (ok) closeModalFrom(opening);
        return;
    }

    const selected = {};
    // Every allowed-payload chip is prefilled, so the operator sees a qty on
    // each and PULL PARTS is enabled; the common case, the whole bin pulled to
    // lineside, is one tap, and a tap on a chip keypad-edits it. One payload
    // reads runtime.remaining_uop_cached; anything else starts at 0, editable.
    payloads.forEach(function(code) { selected[code] = 0; });
    if (payloads.length === 1) {
        const rt = entry && entry.runtime;
        const remainingUOP = rt && rt.remaining_uop_cached != null ? rt.remaining_uop_cached : 0;
        selected[payloads[0]] = remainingUOP;
    } else if (payloads.length > 1) {
        // A multi-payload bin holds a mix, and remaining_uop_cached does not
        // split across parts: each part's count would come from uop_remaining
        // and the payload template (protocol.ManifestItem's count rule), a
        // Core-side derivation this page does not have. So its chips start at 0.
    }
    // The override audit: the chip grid's prefill, snapshotted at modal-open,
    // ships to Core as qty_by_part_suggested, and an operator edit after it is
    // recorded as an override. A copy, because the keypad mutates `selected`.
    const suggested = Object.assign({}, selected);

    // The RELEASE PARTIAL count's baseline is runtime.remaining_uop_cached, so
    // its keypad has a value and Core can detect an override there too.
    const rtSnapshot = entry && entry.runtime;
    const partialCountSuggested = rtSnapshot && rtSnapshot.remaining_uop_cached != null
        ? rtSnapshot.remaining_uop_cached : 0;

    releasePromptState = {
        url, entry, payloads, selected, suggested,
        partialCount: partialCountSuggested,
        partialCountSuggested,
        changeover: isChangeoverRelease(url),
        screen: renderReleasePromptStep1,
        posting: false,
    };
    renderReleasePromptStep1();
}

// isChangeoverRelease reports whether the prompt answers a changeover's
// release (the tile's RELEASE: READY / TOOLING DONE, changeoverReleaseAction in
// operator-modal.js). Its cart is leaving a node whose style is changing, so
// nothing is pulled to the bench: the cutover freezes every bench pile, and the
// server refuses the pull (release gate G9).
function isChangeoverRelease(url) {
    return /\/changeover\/release(\?|$)/.test(String(url || ''));
}

// renderReleasePromptStep1 draws the consume release's first screen. The
// prompt is consume framing throughout — "anything pulled to lineside?",
// RELEASE PARTIAL / RELEASE EMPTY, "bin returning to supermarket" — and a
// produce release never reaches it: RELEASE SHORT opens its own screen
// (renderReleaseFullPrompt), and singleOutcomeReleaseBody posts releaseBody for
// every other produce release before the prompt opens.
function renderReleasePromptStep1() {
    const state = releasePromptState;
    if (!state) return;
    state.screen = renderReleasePromptStep1;

    nodeModalContent.innerHTML = releasePromptStep1HTML(state);
    nodeModalContent.querySelectorAll('[data-action]').forEach(function(btn) {
        btn.addEventListener('click', handleReleasePromptAction);
    });
    nodeModal.classList.add('active');
}

// releasePromptStep1HTML is the consume release's first screen. A changeover
// release shows no PULL PARTS: the cart goes back with its count (RELEASE
// PARTIAL) or is declared empty (BIN EMPTY / RELEASE EMPTY).
function releasePromptStep1HTML(state) {
    let html = '';
    html += '<div class="modal-header">';
    html += '<div class="modal-node-name">Release</div>';
    html += state.changeover
        ? '<div class="modal-payload">Changeover: the bin goes back to the supermarket with its parts.</div>'
        : '<div class="modal-payload">Anything pulled to lineside during the swap?</div>';
    html += '</div>';

    // A changeover release has no primary pull group: the partial count and
    // the buttons below say what the cart goes back with.
    if (!state.changeover && state.payloads.length === 0) {
        html += '<div class="os-release-prompt"><div style="color:#999;padding:12px 0;font-size:14px">No allowed payloads on this node.</div></div>';
    } else if (!state.changeover) {
        // Primary group: the chip grid and the PULL PARTS button visually
        // belong together — the chips show what's about to be captured and
        // the button submits it. Highlighted so the operator's eye lands
        // here first; the partial/empty escape hatch and CANCEL sit below
        // in a quieter row.
        html += '<div class="os-release-primary">';
        html += '<div class="os-release-primary-label">Anything pulled to lineside? Tap a part to edit qty.</div>';
        html += '<div class="os-release-part-grid">';
        state.payloads.forEach(function(code) {
            const qty = state.selected[code] != null ? state.selected[code] : 0;
            const picked = qty > 0;
            html += '<button type="button" class="os-action-btn os-release-part-btn' +
                (picked ? ' picked' : '') + '" data-action="release-pick:' + esc(code) + '">' +
                esc(code) + ' (' + esc(countSaid(qty, ratioFor(null, state.entry, code), String(qty))) + ')</button>';
        });
        html += '</div>';
        html += '<button type="button" class="os-action-btn request"' +
            ' data-action="release-submit-parts">PULL PARTS LINESIDE, RELEASE</button>';
        html += '</div>';
    }

    // RELEASE PARTIAL shows the operator-overridable count, keypad-edited on a
    // tap. RELEASE EMPTY has no count: the bin is at zero by definition.
    const rt = state.entry && state.entry.runtime;
    const remainingUOP = rt && rt.remaining_uop_cached != null ? rt.remaining_uop_cached : 0;
    const partialCount = state.partialCount != null ? state.partialCount : remainingUOP;
    if (remainingUOP > 0) {
        html += '<div class="os-release-partial-count">';
        html += '<div class="os-release-primary-label">Bin returning to supermarket with:</div>';
        html += '<button type="button" class="os-release-qty-display"' +
            ' data-action="release-partial-edit">' +
            esc(countSaid(partialCount, ratioFor(null, state.entry, ''), partialCount + ' UoP')) + '</button>';
        html += '</div>';
    }

    html += '<div class="modal-actions">';
    // The label is the action: a bin with UoP returns as-is (RELEASE PARTIAL),
    // a bin at zero has its manifest cleared (RELEASE EMPTY). No hover text (a
    // touch panel has none): the count it returns with is the line above.
    const submitLabel = remainingUOP > 0 ? 'RELEASE PARTIAL' : 'RELEASE EMPTY';
    html += '<button type="button" class="os-action-btn release-empty"' +
        ' data-action="release-submit">' +
        submitLabel + '</button>';
    // Underpack release: the bin physically empty while the screen still
    // shows parts (else RELEASE EMPTY is the path). The label names the
    // conflict the operator is looking at — the screen says parts, the bin
    // says empty — not the bookkeeping word for it. It confirms first,
    // because the missing inventory is recorded as a forensics signal, and
    // the confirm says what it records.
    if (remainingUOP > 0) {
        html += '<button type="button" class="os-action-btn release-empty"' +
            ' data-action="release-underpack-confirm">' +
            'BIN IS EMPTY — THE COUNT IS WRONG</button>';
    }
    html += '<button type="button" class="os-action-btn close" data-action="release-cancel">CANCEL</button>';
    html += '</div>';
    return html;
}

// renderReleasePromptUnderpackConfirm shows the destructive-action
// confirmation for the BIN EMPTY (UNDER COUNT) flow. Pre-condition:
// remainingUOP > 0 at modal-open (the button only appears in that
// case). Display the missing amount so the operator knows the
// magnitude of what they're declaring missing.
function renderReleasePromptUnderpackConfirm() {
    const state = releasePromptState;
    if (!state) return;
    state.screen = renderReleasePromptUnderpackConfirm;
    const rt = state.entry && state.entry.runtime;
    const remainingUOP = rt && rt.remaining_uop_cached != null ? rt.remaining_uop_cached : 0;

    let html = '';
    html += '<div class="modal-header">';
    html += '<div class="modal-node-name">The bin is empty?</div>';
    html += '<div class="modal-payload">The screen says parts are in it — this declares the bin physically empty.</div>';
    html += '</div>';

    html += '<div class="os-release-prompt">';
    html += '<div class="os-release-primary-label">';
    const ratio = ratioFor(null, state.entry, '');
    const shows = countReading(remainingUOP, ratio);
    // Above a ratio of 1, the UoP and the parts it records (count-words.js).
    html += 'The screen shows <strong>' + esc(countBracketed(remainingUOP, ratio, remainingUOP + ' UoP', '')) + '</strong>.<br>';
    html += 'Releasing now records <strong>' + esc(shows.split ? shows.small : remainingUOP + ' parts') + '</strong> as missing inventory.';
    html += '</div>';
    html += '</div>';

    html += '<div class="modal-actions">';
    html += '<button type="button" class="os-action-btn close" data-action="release-back">BACK</button>';
    html += '<button type="button" class="os-action-btn release-empty"' +
        ' data-action="release-submit-underpack">DECLARE EMPTY</button>';
    html += '</div>';

    nodeModalContent.innerHTML = html;
    nodeModalContent.querySelectorAll('[data-action]').forEach(function(btn) {
        btn.addEventListener('click', handleReleasePromptAction);
    });
}

// pileTitle is the title over a part's lineside pile as a person types it:
// above a ratio of 1 it says the pile is parts.
function pileTitle(ratio, code) {
    return (ratio > 1 ? 'Lineside parts: ' : 'Lineside qty: ') + code;
}

function renderReleasePromptStep2(code) {
    const state = releasePromptState;
    if (!state) return;

    const qty = state.selected[code] || 0;
    const softCap = linesideSoftThresholdForEntry(state.entry);
    const warnAt = softCap > 0 ? softCap * 2 : 0;
    const showWarn = warnAt > 0 && qty > warnAt;

    let html = '';
    html += '<div class="modal-header">';
    html += '<div class="modal-node-name">' + esc(pileTitle(ratioFor(null, state.entry, code), code)) + '</div>';
    html += '<div class="modal-payload">Tap the number to change it.</div>';
    html += '</div>';

    html += '<div class="os-release-prompt">';
    html += '<button type="button" class="os-release-qty-display" data-action="release-qty-edit:' +
        esc(code) + '">' + qty + '</button>';
    // The pile is typed in parts; above a ratio of 1, the UoP it makes under it.
    const pileNote = typedNote(qty, ratioFor(null, state.entry, code), 0);
    if (pileNote) html += '<div class="os-count-parts">' + esc(pileNote.text) + '</div>';
    if (showWarn) {
        html += '<div class="os-release-softcap-warn">';
        html += 'Typo check: this is more than 2\u00D7 the configured lineside soft cap (' +
            softCap + '). Release anyway if that\u2019s right.';
        html += '</div>';
    }
    html += '</div>';

    html += '<div class="modal-actions">';
    html += '<button type="button" class="os-action-btn close" data-action="release-back">BACK</button>';
    const okDisabled = !(qty > 0);
    html += '<button type="button" class="os-action-btn request"' +
        (okDisabled ? ' disabled' : '') +
        ' data-action="release-qty-ok:' + esc(code) + '">OK</button>';
    html += '</div>';

    nodeModalContent.innerHTML = html;
    nodeModalContent.querySelectorAll('[data-action]').forEach(function(btn) {
        btn.addEventListener('click', handleReleasePromptAction);
    });
}

async function handleReleasePromptAction(evt) {
    const action = evt.currentTarget.dataset.action;
    const state = releasePromptState;
    if (!action || !state || state.posting) return;

    if (action === 'release-cancel') {
        closeReleasePrompt();
        const sid = getSelectedNodeID();
        if (sid !== null) {
            const entry = findNodeByID(sid);
            if (entry && renderModalRef) renderModalRef(entry);
        }
        return;
    }

    if (action === 'release-back') {
        renderReleasePromptStep1();
        return;
    }

    // Underpack confirmation step. Operator clicked "BIN IS EMPTY
    // COUNT)" on step 1; show the missing-inventory amount and require
    // an explicit second tap before shipping. Cancel returns to step 1.
    if (action === 'release-underpack-confirm') {
        renderReleasePromptUnderpackConfirm();
        return;
    }

    if (action.startsWith('release-pick:')) {
        const code = action.slice('release-pick:'.length);
        renderReleasePromptStep2(code);
        return;
    }

    if (action.startsWith('release-qty-edit:')) {
        const code = action.slice('release-qty-edit:'.length);
        const current = state.selected[code] || 0;
        const ratio = ratioFor(null, state.entry, code);
        openKeypad(0, current, {
            title: pileTitle(ratio, code),
            note: function(qty) { return typedNote(qty, ratio, 0); },
            onOk: function(_nodeID, qty) {
                // A numeric qty is stored even at 0: every chip starts at 0
                // and shows its "(N)", and deleting the key would drop it.
                state.selected[code] = qty > 0 ? qty : 0;
                renderReleasePromptStep2(code);
            },
        });
        return;
    }

    // The operator edits the RELEASE PARTIAL count, prefilled from
    // runtime.remaining_uop_cached at modal-open; a change is an override that
    // Core records to bin_uop_audit.
    if (action === 'release-partial-edit') {
        const current = state.partialCount != null ? state.partialCount : 0;
        const claim = state.entry && state.entry.active_claim;
        const pack = claim && claim.uop_capacity ? claim.uop_capacity : 0;
        const ratio = ratioFor(null, state.entry, '');
        openKeypad(0, current, {
            // Above a ratio of 1 the box takes parts.
            title: ratio > 1 ? 'Bin remaining (parts)' : 'Bin remaining (UoP)',
            note: function(qty) { return typedNote(qty, ratio, pack); },
            onOk: function(_nodeID, qty) {
                state.partialCount = qty > 0 ? qty : 0;
                renderReleasePromptStep1();
            },
        });
        return;
    }

    if (action.startsWith('release-qty-ok:')) {
        // qty already lives in state.selected (auto-filled on entry, or
        // overwritten via the keypad). Step 1 handles the picked-state UI.
        renderReleasePromptStep1();
        return;
    }

    //   release-submit            "RELEASE PARTIAL" / "RELEASE EMPTY"
    //                              → send_partial_back when the bin still has UoP
    //                                (preserve manifest); capture_lineside empty
    //                                when the bin is already empty (operator
    //                                confirms zero, manifest cleared). Label is
    //                                chosen at render time from remaining_uop so
    //                                the operator sees what they're submitting.
    //   release-submit-parts      "PULL PARTS LINESIDE, RELEASE" → capture_lineside, picked buckets.
    //   release-submit-underpack  "DECLARE EMPTY" (after confirmation) →
    //                              release_underpack disposition. Same wire
    //                              shape as RELEASE EMPTY (manifest clear);
    //                              distinct audit op so forensics can trend
    //                              missing-inventory patterns separately.
    // A produce release's only arm is RELEASE SHORT's two answers
    // (renderReleaseFullPrompt); every other produce release posts releaseBody
    // without opening the prompt (singleOutcomeReleaseBody).
    if (action === 'release-short-partial' || action === 'release-short-full') {
        const calledBy = calledByFromView();
        const body = action === 'release-short-full' ? releaseFullBody(calledBy) : releaseBody(calledBy);
        await submitRelease(state, state.url, body);
        return;
    }

    if (action === 'release-submit' || action === 'release-submit-parts' || action === 'release-submit-underpack') {
        const url = state.url;
        const calledBy = calledByFromView();
        const rt = state.entry && state.entry.runtime;
        const remainingUOP = rt && rt.remaining_uop_cached != null ? rt.remaining_uop_cached : 0;
        let body;
        if (action === 'release-submit-underpack') {
            // Underpack: same wire shape as RELEASE EMPTY. The
            // disposition string is what flips the audit op at Core
            // to released_underpack so forensics can trend
            // missing-inventory separately.
            body = {
                disposition: 'release_underpack',
                called_by: calledBy,
            };
        } else if (action === 'release-submit' && remainingUOP > 0) {
            // The operator-entered count and the system-suggested baseline,
            // so Core can audit an override.
            body = {
                disposition: 'send_partial_back',
                partial_count: state.partialCount != null ? state.partialCount : remainingUOP,
                partial_count_suggested: state.partialCountSuggested != null
                    ? state.partialCountSuggested : remainingUOP,
                called_by: calledBy,
            };
        } else {
            // Zero-qty entries are dropped: every chip starts at 0 so the
            // button is enabled, and a 0 bucket says nothing to the server.
            const qtyByPart = {};
            const qtyByPartSuggested = {};
            if (action === 'release-submit-parts') {
                Object.keys(state.selected || {}).forEach(function(code) {
                    if (state.selected[code] > 0) qtyByPart[code] = state.selected[code];
                });
                // The override audit: the modal-open snapshot ships beside the
                // operator's submit, every part the chip grid showed included
                // (a zero suggested against a positive submit is an override,
                // a part the system did not suggest, and the reverse too), and
                // Core records every divergence.
                Object.keys(state.suggested || {}).forEach(function(code) {
                    qtyByPartSuggested[code] = state.suggested[code] || 0;
                });
            }
            body = {
                disposition: 'capture_lineside',
                qty_by_part: qtyByPart,
                qty_by_part_suggested: qtyByPartSuggested,
                called_by: calledBy,
            };
        }
        await submitRelease(state, url, body);
        return;
    }
}

// submitRelease posts the prompt's release with every button of the prompt
// disabled. A yes closes the prompt and the modal it came from, not another:
// an answer that lands after the modal closed or another opened closes
// nothing. A refusal leaves the prompt on screen, live, as it was.
async function submitRelease(state, url, body) {
    const opening = modalOpening();
    state.posting = true;
    nodeModalContent.querySelectorAll('[data-action]').forEach(function(btn) { btn.disabled = true; });
    const ok = await postAction(url, body, loadViewRef);
    state.posting = false;
    if (releasePromptState !== state) return;
    if (ok) {
        closeReleasePrompt();
        closeModalFrom(opening);
        return;
    }
    state.screen();
}

// closeReleasePrompt drops the prompt; the modal's close calls it, so a
// prompt closed by its backdrop does not hold the board's repaints.
export function closeReleasePrompt() {
    releasePromptState = null;
}

