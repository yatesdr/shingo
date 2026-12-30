// esc is the one escape for markup built by concatenation, quotes included:
// the prompt puts payload codes inside attributes.
import { esc } from '/static/shared/esc.js';
import { countBracketed, countOfSaid, countReading, countSaid, typedNote } from '/static/shared/count-words.js';
import { ratioFor } from './operator-board-model.js';
import { postAction, STATION_TOASTS } from './operator-util.js';
import { toast } from '/static/shared/notice.js';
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

// releaseOfferOf is the offer the server decided for the release a button
// opens (release.OfferFor, through service.ReleaseOffers), by the key the
// button carries: "purpose:<purpose>" for a changeover RELEASE, "pair" for
// the pair released as one, an order ID for a leg's own. null when the view
// carries none.
function releaseOfferOf(entry, key) {
    if (!entry || !key) return null;
    if (key.startsWith('purpose:')) {
        const purpose = key.slice('purpose:'.length);
        const rp = (entry.release_purposes || []).find(p => p.purpose === purpose);
        return (rp && rp.offer) || null;
    }
    return (entry.release_offers || {})[key] || null;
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

// releasedNothingBody is RELEASE EMPTY's body, capture_lineside with nothing
// pulled: the disposition names what was pulled to lineside, and the answer
// is "nothing", so the cart goes back at 0. RELEASE posts releaseBody
// instead.
function releasedNothingBody(calledBy) {
    return {
        disposition: 'capture_lineside',
        qty_by_part: {},
        qty_by_part_suggested: {},
        called_by: calledBy,
    };
}

// releaseBody is RELEASE's body (a produce release's, and a changeover's that
// ships no count): no disposition, which Core reads as "no manifest action",
// so the carrier's contents are left alone. It declares
// nothing either: whether the bin is booked full is the engine's, at the
// finalize (declaredFull, from the claim's pack tolerance), as the tile's
// RELEASE / RELEASE SHORT reads it. An empty capture_lineside here would be
// the RELEASE EMPTY wire shape and clear a full bin at a changeover.
// PIN: TestJSUnits/operator-release-single-outcome.test.js (its story)
function releaseBody(calledBy) {
    return { called_by: calledBy };
}

// releaseButtonBody is the body one of the offer's buttons posts, by its key
// (release.Button): RELEASE PARTIAL the cart's count as the keypad holds it,
// RELEASE EMPTY a count of 0 (releasedNothingBody), RELEASE none
// (releaseBody). BIN EMPTY (UNDER COUNT) confirms first and posts
// release_underpack; RELEASE SHORT's screen posts its own two.
// PIN: TestJSUnits/operator-release-single-outcome.test.js
function releaseButtonBody(button, state, calledBy) {
    if (button === 'release_partial') {
        return {
            disposition: 'send_partial_back',
            partial_count: state.partialCount,
            partial_count_suggested: state.partialCountSuggested,
            called_by: calledBy,
        };
    }
    if (button === 'release_empty') return releasedNothingBody(calledBy);
    if (button === 'release') return releaseBody(calledBy);
    return null;
}

// ── RELEASE SHORT asks: partial or full ─────────────────────────────────
// RELEASE SHORT's screen (the offer's header "short": a produce RELEASE that
// would ship its bin short) is the one produce release with a choice: the
// count is the PLC's, and a cart the person at the line sees is full can count
// short. RELEASE PARTIAL posts releaseBody: the count ships and Core sends the
// cart to its partial home. RELEASE FULL posts releaseFullBody: the finalize
// declares the claim's pack (NodeClaim.ReleaseFullAt). Neither carries a
// disposition, so neither can clear the bin.
// PIN: TestJSUnits/operator-release-single-outcome.test.js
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
    html += '<button type="button" class="os-action-btn release-empty" data-sends="1" data-action="release-short-partial">RELEASE PARTIAL</button>';
    html += '<button type="button" class="os-action-btn request" data-sends="1" data-action="release-short-full">RELEASE FULL</button>';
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

// releasePostsAtPress reports whether that RELEASE has nothing to ask, so its
// button posts at the press (openReleasePrompt).
export function releasePostsAtPress(entry, key) {
    const offer = releaseOfferOf(entry, key);
    return !!offer && offer.header !== 'short' && !offer.asks;
}

// openReleasePrompt opens what the release a button names (key,
// releaseOfferOf) offers, posting to url: RELEASE SHORT's screen, the post of
// its one button when it asks nothing, or the prompt. The offer is the
// server's; nothing here decides any part of it again.
// PIN: TestJSUnits/operator-release-single-outcome.test.js
export async function openReleasePrompt(url, entry, key) {
    const offer = releaseOfferOf(entry, key);
    if (!offer) {
        toast('This RELEASE is not on the board yet: wait for the board to refresh, then press it again',
            'warning', STATION_TOASTS);
        return;
    }
    if (offer.header === 'short') {
        releasePromptState = { url, entry, offer, posting: false, screen: renderReleaseFullPrompt };
        renderReleaseFullPrompt();
        return;
    }

    // Nothing to ask, so no ask: it posts the body its one button would have
    // posted, so the wire shape and the engine's reading are the same.
    // releasePromptState is not set, so the modal does not open and
    // isReleasePromptOpen() stays false for the SSE re-render guard.
    if (!offer.asks) {
        const opening = modalOpening();
        const ok = await postAction(url, releaseButtonBody(offer.buttons[0], {}, calledByFromView()), loadViewRef);
        if (ok) closeModalFrom(opening);
        return;
    }

    // The chips are the offer's parts, there only when it offers PULL PARTS.
    const payloads = offer.pull ? (offer.parts || []) : [];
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
        url, entry, offer, payloads, selected, suggested,
        partialCount: partialCountSuggested,
        partialCountSuggested,
        screen: renderReleasePromptStep1,
        posting: false,
    };
    renderReleasePromptStep1();
}

// renderReleasePromptStep1 draws the release's first screen, the offer's
// (releasePromptStep1HTML). A produce release reaches it only at a
// changeover, whose one RELEASE asks no count: RELEASE SHORT opens its own
// screen (renderReleaseFullPrompt), and every other produce release asks
// nothing and posts at the press (openReleasePrompt).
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

// releaseHeaderWords are the words over the screen for the offer's header
// (release.Header). A changeover's say what the release does to the line,
// true of every release that shows them: returns stands over RELEASE EMPTY
// too, and the Edge does not know where the bin goes; sets_down stands over a
// supply release whose robot carries the bin, where nothing waited.
function releaseHeaderWords(header) {
    switch (header) {
    case 'returns': return 'Changeover: the bin on the line leaves on this release.';
    case 'sets_down': return 'Changeover: the robot sets a bin down on the line. Nothing leaves the line on this release.';
    case 'passes': return 'Changeover: nothing leaves or reaches the line on this release.';
    default: return 'Anything pulled to lineside during the swap?';
    }
}

// releaseButtonHTML is one of the offer's buttons (release.Button): its label,
// and the action that posts it (releaseButtonBody), or for BIN EMPTY (UNDER
// COUNT), that confirms first: it records the missing inventory as a
// forensics signal, and the confirm says what it records.
function releaseButtonHTML(button) {
    const labels = {
        release_partial: 'RELEASE PARTIAL',
        release_empty: 'RELEASE EMPTY',
        bin_empty: 'BIN IS EMPTY — THE COUNT IS WRONG',
        release: 'RELEASE',
    };
    if (!labels[button]) return '';
    const action = button === 'bin_empty' ? 'release-underpack-confirm' : 'release-submit:' + button;
    return '<button type="button" class="os-action-btn release-empty"' + (button === 'bin_empty' ? '' : ' data-sends="1"') +
        ' data-action="' + action + '">' +
        labels[button] + '</button>';
}

const PULL_PARTS_LABEL = 'PULL PARTS LINESIDE, RELEASE';

// chipRatio is the ratio a part's chip reads at. The one chip of a prompt is
// the bin's own part, which may not be the claim's; of several, each part's.
function chipRatio(state, code) {
    return ratioFor(null, state.entry, state.payloads.length === 1 ? '' : code);
}

// releasePromptStep1HTML is the release's first screen, drawn from its offer
// (state.offer, release.Offer) and nothing else of the release: the header's
// words, PULL PARTS and its chips when the offer pulls, the count's keypad
// when it asks one, and its buttons, then CANCEL.
// PIN: TestJSUnits/operator-release-offer.test.js
function releasePromptStep1HTML(state) {
    const offer = state.offer;
    let html = '';
    html += '<div class="modal-header">';
    html += '<div class="modal-node-name">Release</div>';
    html += '<div class="modal-payload">' + esc(releaseHeaderWords(offer.header)) + '</div>';
    html += '</div>';

    if (offer.pull && state.payloads.length === 0) {
        html += '<div class="os-release-prompt"><div style="color:#999;padding:12px 0;font-size:14px">No allowed payloads on this node.</div></div>';
    } else if (offer.pull) {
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
                esc(code) + ' (' + esc(countSaid(qty, chipRatio(state, code), String(qty))) + ')</button>';
        });
        html += '</div>';
        html += '<button type="button" class="os-action-btn request"' + (offer.pull_asks ? '' : ' data-sends="1"') +
            ' data-action="release-submit-parts">' + PULL_PARTS_LABEL + '</button>';
        html += '</div>';
    }

    // RELEASE PARTIAL's count, keypad-edited on a tap: the bin the release
    // takes off the line, wherever it goes.
    if (offer.count) {
        html += '<div class="os-release-partial-count">';
        html += '<div class="os-release-primary-label">Bin leaving the line with:</div>';
        html += '<button type="button" class="os-release-qty-display"' +
            ' data-action="release-partial-edit">' +
            esc(countSaid(state.partialCount, ratioFor(null, state.entry, ''), state.partialCount + ' UoP')) + '</button>';
        html += '</div>';
    }

    html += '<div class="modal-actions">';
(offer.buttons || []).forEach(function(button) { html += releaseButtonHTML(button); });
    html += '<button type="button" class="os-action-btn close" data-action="release-cancel">CANCEL</button>';
    html += '</div>';
    return html;
}

// renderReleaseConfirm is the screen a button opens when it asks first: what
// is confirmed (title, lead), the count the station has of the bin, what the
// answer records (effect, markup), and its yes (button, action). BACK returns
// to the first screen and sends nothing; a refusal draws this one again.
function renderReleaseConfirm(confirm) {
    const state = releasePromptState;
    if (!state) return;
    state.screen = function() { renderReleaseConfirm(confirm); };
    const count = binCount(state);

    let html = '';
    html += '<div class="modal-header">';
    html += '<div class="modal-node-name">' + esc(confirm.title) + '</div>';
    html += '<div class="modal-payload">' + esc(confirm.lead) + '</div>';
    html += '</div>';

    html += '<div class="os-release-prompt">';
    html += '<div class="os-release-primary-label">';
    // Above a ratio of 1, the UoP and the parts it records (count-words.js).
    html += 'System shows <strong>' + esc(countBracketed(count, ratioFor(null, state.entry, ''), count + ' UoP', '')) +
        '</strong> remaining.<br>';
    html += confirm.effect;
    html += '</div>';
    html += '</div>';

    html += '<div class="modal-actions">';
    html += '<button type="button" class="os-action-btn close" data-action="release-back">BACK</button>';
    html += '<button type="button" class="os-action-btn release-empty"' +
        ' data-sends="1" data-action="' + confirm.action + '">' + esc(confirm.button) + '</button>';
    html += '</div>';

    nodeModalContent.innerHTML = html;
    nodeModalContent.querySelectorAll('[data-action]').forEach(function(btn) {
        btn.addEventListener('click', handleReleasePromptAction);
    });
}

// binCount is the station's count of the bin on the line, 0 with none.
function binCount(state) {
    const rt = state.entry && state.entry.runtime;
    return rt && rt.remaining_uop_cached != null ? rt.remaining_uop_cached : 0;
}

// unitsSaid is a number of the bin's parts as a confirm records it.
function unitsSaid(state, n) {
    const shows = countReading(n, ratioFor(null, state.entry, ''));
    return shows.split ? shows.small : n + ' units';
}

// underpackConfirm is BIN EMPTY (UNDER COUNT)'s, a button the offer carries
// only with a count above 0 (release.OfferFor): it says how much is declared
// missing.
function underpackConfirm(state) {
    return {
        title: 'The bin is empty?',
        lead: 'The screen says parts are in it — this declares the bin physically empty.',
        effect: 'This will record <strong>' + esc(unitsSaid(state, binCount(state))) + '</strong> as missing inventory.',
        button: 'DECLARE EMPTY',
        action: 'release-submit-underpack',
    };
}

// pullPartsConfirm is PULL PARTS', on a bin the offer says is not nearly empty
// (release.Offer PullAsks). It says what the chips record: the bin is booked
// empty when they take all of it, and when they take nothing (RELEASE EMPTY's
// body); else the rest stays in it.
function pullPartsConfirm(state) {
    const pulled = Object.keys(state.selected).reduce(function(sum, code) { return sum + state.selected[code]; }, 0);
    const said = '<strong>' + esc(pulled > 0 ? unitsSaid(state, pulled) : 'nothing') + '</strong> at lineside';
    const rest = pulled > 0 && pulled < binCount(state);
    return {
        title: 'Pull the parts lineside?',
        lead: 'Confirm: the parts are at lineside. The bin is not nearly empty.',
        effect: 'This will record ' + said + (rest ? '. The rest stays in the bin.' : ' and the bin as <strong>empty</strong>.'),
        button: PULL_PARTS_LABEL,
        action: 'release-parts-confirmed',
    };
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
    html += '<div class="modal-node-name">' + esc(pileTitle(chipRatio(state, code), code)) + '</div>';
    html += '<div class="modal-payload">Tap the number to change it.</div>';
    html += '</div>';

    html += '<div class="os-release-prompt">';
    html += '<button type="button" class="os-release-qty-display" data-action="release-qty-edit:' +
        esc(code) + '">' + qty + '</button>';
    // The pile is typed in parts; above a ratio of 1, the UoP it makes under it.
    const pileNote = typedNote(qty, chipRatio(state, code), 0);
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

    // The two that ask before they send: BIN EMPTY (UNDER COUNT) always, PULL
    // PARTS where the offer says so.
    if (action === 'release-underpack-confirm') {
        renderReleaseConfirm(underpackConfirm(state));
        return;
    }
    if (action === 'release-submit-parts' && state.offer.pull_asks) {
        renderReleaseConfirm(pullPartsConfirm(state));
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
        const ratio = chipRatio(state, code);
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

    //   release-submit:<button>   one of the offer's buttons (releaseButtonBody).
    //   release-submit-parts,     "PULL PARTS LINESIDE, RELEASE", at the press or
    //   release-parts-confirmed    after its confirm → capture_lineside, picked buckets.
    //   release-submit-underpack  "DECLARE EMPTY" (after confirmation) →
    //                              release_underpack disposition. Same wire
    //                              shape as RELEASE EMPTY (manifest clear);
    //                              distinct audit op so forensics can trend
    //                              missing-inventory patterns separately.
    //   release-short-*           RELEASE SHORT's two answers (renderReleaseFullPrompt).
    if (action === 'release-short-partial' || action === 'release-short-full') {
        const calledBy = calledByFromView();
        const body = action === 'release-short-full' ? releaseFullBody(calledBy) : releaseBody(calledBy);
        await submitRelease(state, state.url, body);
        return;
    }

    if (action.startsWith('release-submit:')) {
        const body = releaseButtonBody(action.slice('release-submit:'.length), state, calledByFromView());
        if (body) await submitRelease(state, state.url, body);
        return;
    }

    if (action === 'release-submit-underpack') {
        await submitRelease(state, state.url, { disposition: 'release_underpack', called_by: calledByFromView() });
        return;
    }

    if (action === 'release-submit-parts' || action === 'release-parts-confirmed') {
        // Zero-qty entries are dropped: every chip starts at 0 so the button
        // is enabled, and a 0 bucket says nothing to the server.
        const qtyByPart = {};
        const qtyByPartSuggested = {};
        Object.keys(state.selected || {}).forEach(function(code) {
            if (state.selected[code] > 0) qtyByPart[code] = state.selected[code];
        });
        // The override audit: the modal-open snapshot ships beside the
        // operator's submit, every part the chip grid showed included (a zero
        // suggested against a positive submit is an override, a part the
        // system did not suggest, and the reverse too), and Core records
        // every divergence.
        Object.keys(state.suggested || {}).forEach(function(code) {
            qtyByPartSuggested[code] = state.suggested[code] || 0;
        });
        await submitRelease(state, state.url, {
            disposition: 'capture_lineside',
            qty_by_part: qtyByPart,
            qty_by_part_suggested: qtyByPartSuggested,
            called_by: calledByFromView(),
        });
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

