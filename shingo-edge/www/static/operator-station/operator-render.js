import { el, postAction, postAnswer, sayLostTap, SENDS, STATION_TOASTS, fetchWithTimeout } from './operator-util.js';
import { formatClock } from '/static/shared/clock.js';
import { toast } from '/static/shared/notice.js';
import { countBracketed, typedNote } from '/static/shared/count-words.js';
import { getView, claimedNodes, getLink } from './operator-state.js';
import { tileView } from './operator-tile.js';
import { loaderOf, takesBare, stageTwoOn, carriersOf, isDedicated, isUnloaderWindow, boardLayout, isBoard, staleSign } from './operator-board-model.js';
import { clearChoices, choiceLabel, heightWords, isLit, clearHighlight } from './operator-board-model.js';
import { ratioFor } from './operator-board-model.js';
import { binsActable, binsKnown, CORE_NOT_ANSWERED } from './operator-board-model.js';
import { renderBoard, resetBoard } from './operator-board.js';
import { mountFlowPanel, openFlowPanel, syncFlowPanel } from './operator-flow.js';
import { ensureComposer } from './composer-boot.js';
import { openKeypad } from './operator-keypad.js';

const grid = document.getElementById('os-grid');
const headerInfo = document.getElementById('os-header-info');
const headerActions = document.getElementById('os-header-actions');
const footerStatus = document.getElementById('os-footer-status');
const footerBadge = document.getElementById('os-footer-badge');

let openModalRef = null;
let openLoadBinRef = null;
let loadViewRef = null;
let cardActionRef = null;

export function setRenderRefs(refs) {
    openModalRef = refs.openModal;
    cardActionRef = refs.cardAction;
    openLoadBinRef = refs.openLoadBin;
    loadViewRef = refs.loadView;
}

// ─── Header ───

// stationState is the one reading of what the station is doing, shared by the
// header line, the style chip, the footer badge and the empty grid so they
// cannot disagree. Both of its meanings are already in the poll: a changeover is
// the process's target style differing from its active style (ActiveChangeover
// is present while it runs), and the running part is current_style. The
// Processes page's list column makes the same derivation.
function stationState(view) {
    const process = view.process || {};
    const changing = !!(process.target_style_id &&
        process.target_style_id !== process.active_style_id);
    const current = view.current_style || null;
    const words = changing ? 'Changing over'
        : (current ? 'Running ' + current.name : 'No part running');
    return { changing: changing, current: current, words: words };
}

export function renderHeader() {
    const view = getView();
    const state = stationState(view);
    const styleName = state.current ? state.current.name : 'No part running';
    const targetName = view.target_style ? view.target_style.name : null;
    const fromTo = targetName
        ? (state.current ? state.current.name + ' \u2192 ' : 'to ') + targetName
        : '';
    headerInfo.textContent = view.process.name + ' - ' + state.words +
        (state.changing && fromTo ? ' ' + fromTo : '');

    headerActions.innerHTML = '';

    // The board (a station whose every tile is a loader's) draws its own top
    // line and hides this header: a forklift's screen carries no REFRESH and
    // no cell buttons, and its acts are its cards and its board bar.
    if (isBoard(claimedNodes())) return;

    // The stale sign and the dot derived from it (staleSign), not
    // health_status, which only the station's own stream writes, so it would
    // read online by construction.
    const sign = stationSign();
    headerActions.appendChild(el('span', { className: 'os-health-badge ' + sign.dot }));
    headerActions.appendChild(el('span', { className: 'os-stale-sign os-stale-sign--' + sign.dot, textContent: sign.words.join(' · ') }));

    // The active style chip, beside the changeover button: the running style,
    // or "current → target" during a changeover. It is also the door to the
    // picture of its flow (operator-flow.js): a tap opens the read-only cell
    // picture over the board, and its Board button comes back.
    const styleChip = el('div', { className: 'os-header-style os-header-style--tap' + (targetName ? ' changing' : ''), role: 'button', tabIndex: 0 });
    styleChip.setAttribute('aria-label', 'Show the flow of ' + styleName);
    styleChip.appendChild(el('span', { className: 'os-header-style-label', textContent: 'STYLE' }));
    const styleValue = el('span', { className: 'os-header-style-value' });
    styleValue.textContent = targetName ? styleName + ' \u2192 ' + targetName : styleName;
    styleChip.appendChild(styleValue);
    styleChip.addEventListener('click', openFlowPanel);
    headerActions.appendChild(styleChip);
    mountFlowPanel();
    syncFlowPanel(view);

    // A station mixing loader and press tiles keeps the node grid and this
    // header (boardLayout's header). In a changeover each node tile is the
    // release surface (no changeover-wide RELEASE here), and CUTOVER shows on
    // every active changeover: the operator owns the finish, CATID auto-arm
    // the start, and no PLC-driven cutover hides it.
    const header = boardLayout(claimedNodes()).header;
    if (header === 'pull-full-from-home') {
        // A dedicated home loader beside a press: the header's act is a home's
        // clear (the full pulled, the partial brought home), not a changeover.
        // (On the board its cards say it, in Bring partials home.)
        headerActions.appendChild(headerBtn('FULL BIN OFF HOME', 'pull-full-home', openPullFullFromHomePicker));
    } else if (header === 'changeover') {
        if (view.active_changeover) {
            headerActions.appendChild(headerBtn('CUTOVER', 'cutover', confirmCutover));
            // CANCEL during an active changeover asks Core to act on the
            // changeover's own orders still coming to its positions, another
            // flow's left to run (Engine.CancelChangeover); the changeover is
            // cancelled when Core answers. It confirms first, twice when a
            // robot would be sent home with its bin.
            headerActions.appendChild(headerBtn('CANCEL', 'cancel-changeover', confirmCancelChangeover));
        } else {
            headerActions.appendChild(headerBtn('CHANGEOVER', 'changeover', openComposerPicker));
        }
    }

    // The line's auto-reorder switch, where Processes shows it on the station
    // (view.auto_reorder_switch), named as the line's: a tile's word is its own
    // position's (auto_reorder_chip, "Auto-reorder off"). The server
    // refuses turning it on without a readable counter and says why.
    if (view.auto_reorder_switch) {
        const on = !!view.auto_reorder_switch.on;
        headerActions.appendChild(headerBtn(on ? 'LINE AUTO-REORDER: ON' : 'LINE AUTO-REORDER: OFF',
            'auto-reorder' + (on ? '' : ' off'), () => confirmAutoReorderFlip(!on)));
    }

    headerActions.appendChild(headerBtn('REFRESH', 'refresh', loadViewRef));
}

// confirmAutoReorderFlip asks before switching the line's auto-reorder: off
// stops every automatic ask at the line until someone turns it back on here or
// in Processes; on lets them start again.
function confirmAutoReorderFlip(turnOn) {
    const view = getView();
    const sid = view.station.id;
    const overlay = el('div', { className: 'os-co-picker-overlay' });
    const panel = el('div', { className: 'os-co-picker' });
    panel.appendChild(el('div', { className: 'os-co-picker-title',
        textContent: (turnOn ? 'Turn line auto-reorder on for ' : 'Turn line auto-reorder off for ') + view.process.name + '?' }));
    panel.appendChild(el('div', { className: 'os-co-picker-subtitle',
        textContent: turnOn ? 'Positions ask for material on their own again.'
            : 'No position asks for material on its own until someone turns it back on. REQUEST still asks.' }));
    const confirm = el('button', { className: 'os-co-picker-btn' + (turnOn ? '' : ' danger'),
        textContent: turnOn ? 'TURN ON' : 'TURN OFF', dataset: SENDS });
    confirm.addEventListener('click', async () => {
        overlay.remove();
        const ok = await postAction('/api/operator-stations/' + sid + '/auto-reorder', { on: turnOn }, loadViewRef);
        if (ok) toast('Line auto-reorder ' + (turnOn ? 'on' : 'off'), 'success', STATION_TOASTS);
    });
    panel.appendChild(confirm);
    const cancel = el('button', { className: 'os-co-picker-btn cancel', textContent: 'CANCEL' });
    cancel.addEventListener('click', () => overlay.remove());
    panel.appendChild(cancel);
    overlay.appendChild(panel);
    overlay.addEventListener('click', evt => { if (evt.target === overlay) overlay.remove(); });
    showOverlay(overlay);
}

// openComposerPicker is CHANGEOVER on every station, its only changeover
// entry: the pick-a-part modal (tap the part, one off or two, Start). The
// modal's JS and CSS load on the first tap (composer-boot.js); a load that
// failed says so and the next tap tries again, so a Pi that lost one request
// is not left without a changeover until it is rebooted. Exported for the
// part-change prompt's Start changeover (operator.js).
export function openComposerPicker(targetStyleID) {
    return ensureComposer().then(function (ui) {
        if (ui) ui.openPicker(getView(), targetStyleID || 0);
        else toast('The changeover screen did not load — tap CHANGEOVER again', 'error', STATION_TOASTS);
    });
}


// CANCEL_SAYS is the line under CANCEL's first confirm.
// PIN: TestJSUnits/operator-loader-station.test.js
const CANCEL_SAYS = "Only this changeover's robots are called off. A robot with a bin is sent home with it. " +
    'Other robots keep their jobs.';

async function confirmCancelChangeover() {
    const view = getView();
    const pid = view.process.id;
    const co = view.active_changeover;
    const overlay = el('div', { className: 'os-co-picker-overlay' });
    const panel = el('div', { className: 'os-co-picker' });
    panel.appendChild(el('div', { className: 'os-co-picker-title',
        textContent: 'Cancel changeover to ' + (co.to_style_name || 'target') + '?' }));
    // What CANCEL does: Core's act takes only this changeover's own orders
    // (ChangeoverAsk.OnlyOrigin), and sends home a robot that has a bin.
    panel.appendChild(el('div', { className: 'os-co-picker-subtitle', textContent: CANCEL_SAYS }));

    const confirm = el('button', { className: 'os-co-picker-btn danger', textContent: 'CANCEL CHANGEOVER', dataset: SENDS });
    confirm.addEventListener('click', async () => {
        overlay.remove();
        await cancelChangeoverAt('/api/processes/' + pid + '/changeover/cancel');
    });
    panel.appendChild(confirm);

    const dismiss = el('button', { className: 'os-co-picker-btn cancel', textContent: 'KEEP CHANGEOVER' });
    dismiss.addEventListener('click', () => overlay.remove());
    panel.appendChild(dismiss);

    overlay.appendChild(panel);
    overlay.addEventListener('click', evt => { if (evt.target === overlay) overlay.remove(); });
    showOverlay(overlay);
}

// cancelChangeoverAt is the station's CANCEL at url, from the header or a
// refused request's exit (operator.js takeExitAs): Core's confirm when a robot
// will be sent home with its bin (changeover-start.js cancelChangeover), then
// what came of it, said (cancelOutcome); it resolves true once the changeover
// is cancelled. changeover-start.js loads on the first CANCEL, as for the
// composer, not on the board's cold boot; one that does not load is a lost tap.
// PIN: TestJSUnits/operator-loader-station.test.js
export function cancelChangeoverAt(url) {
    return (async () => {
        const start = await import('/static/js/changeover-start.js').catch((err) => {
            console.error('changeover-start.js', err);
            sayLostTap();
            return null;
        });
        if (!start) return false;
        const { cancelChangeover, cancelOutcome, KEEP } = start;
        const answer = await cancelChangeover((body) => postAnswer(url, body), {},
            (sentence) => confirmCancelSentence(sentence, KEEP));
        if (answer.said) {
            if (loadViewRef) loadViewRef();
            return false;
        }
        const out = cancelOutcome(answer);
        if (out.kind === 'kept') return false;
        toast(out.say, { done: 'success', pending: 'info' }[out.kind] || 'error', STATION_TOASTS);
        if (out.kind !== 'refused' && loadViewRef) await loadViewRef();
        return out.kind === 'done';
    })();
}

// confirmCancelSentence asks the operator Core's sentence for a CANCEL that
// sends a robot home with its bin: CONFIRM resolves true, keep (KEEP
// CHANGEOVER), a tap outside or another overlay put in its place
// (showOverlay) false, so the CANCEL that asked is always answered.
// PIN: TestJSUnits/operator-loader-station.test.js
function confirmCancelSentence(sentence, keep) {
    return new Promise((resolve) => {
        const overlay = el('div', { className: 'os-co-picker-overlay' });
        const panel = el('div', { className: 'os-co-picker os-co-picker--confirm' });
        panel.appendChild(el('div', { className: 'os-co-picker-title', textContent: 'Confirm the cancel' }));
        panel.appendChild(el('div', { className: 'os-co-picker-subtitle os-confirm-sentence', textContent: sentence }));
        const kept = () => answer(false);
        const answer = (yes) => {
            if (keptIfReplaced === kept) keptIfReplaced = null;
            overlay.remove();
            resolve(yes);
        };
        const yes = el('button', { className: 'os-co-picker-btn danger', textContent: 'CONFIRM', dataset: SENDS });
        yes.addEventListener('click', () => answer(true));
        panel.appendChild(yes);
        const no = el('button', { className: 'os-co-picker-btn cancel', textContent: keep });
        no.addEventListener('click', kept);
        panel.appendChild(no);
        overlay.appendChild(panel);
        overlay.addEventListener('click', evt => { if (evt.target === overlay) kept(); });
        showOverlay(overlay);
        keptIfReplaced = kept;
    });
}

async function confirmCutover() {
    const view = getView();
    const pid = view.process.id;
    const overlay = el('div', { className: 'os-co-picker-overlay' });
    const panel = el('div', { className: 'os-co-picker' });
    const co = view.active_changeover;
    panel.appendChild(el('div', { className: 'os-co-picker-title',
        textContent: 'Complete cutover to ' + (co.to_style_name || 'target') + '?' }));

    const confirm = el('button', { className: 'os-co-picker-btn', textContent: 'CONFIRM CUTOVER', dataset: SENDS });
    confirm.addEventListener('click', async () => {
        overlay.remove();
        const ok = await postAction('/api/processes/' + pid + '/changeover/cutover', undefined, loadViewRef);
        if (ok) toast('Cutover complete', 'success', STATION_TOASTS);
    });
    panel.appendChild(confirm);

    const cancel = el('button', { className: 'os-co-picker-btn cancel', textContent: 'CANCEL' });
    cancel.addEventListener('click', () => overlay.remove());
    panel.appendChild(cancel);

    overlay.appendChild(panel);
    overlay.addEventListener('click', evt => { if (evt.target === overlay) overlay.remove(); });
    showOverlay(overlay);
}

// keptIfReplaced answers the open overlay that awaits one, the CANCEL
// confirm's (confirmCancelSentence), as its keep: showOverlay calls it when it
// puts another overlay in that one's place. Null when none awaits.
let keptIfReplaced = null;

// showOverlay puts a confirm or picker on screen in place of any other one
// open, so a second activation of a still-focused card does not stack a second
// confirm for the same request; one it replaces that awaits an answer is
// answered as kept (keptIfReplaced). The supply refusal's question is not a
// confirm and stays. PIN: TestJSUnits/operator-safe-taps.test.js
function showOverlay(overlay) {
    const kept = keptIfReplaced;
    keptIfReplaced = null;
    document.querySelectorAll('.os-co-picker-overlay').forEach(function(o) {
        if (!o.classList.contains('os-refusal-overlay')) o.remove();
    });
    document.body.appendChild(overlay);
    if (kept) kept();
}

function headerBtn(label, cls, onClick) {
    const btn = el('button', { className: 'os-header-btn ' + cls, textContent: label });
    btn.addEventListener('click', onClick);
    return btn;
}

// ─── Grid ───

// boardActs is the board's door to each panel (operator-board.js): an act from
// boardModel opens its panel. The board bar's two requests post once a tap:
// busy(act) is true while one is in flight, and the bar draws its button
// disabled. PIN: TestJSUnits/operator-safe-taps.test.js
const barPosting = new Set();
function barKey(a) { return a.kind + ':' + a.node; }
function postFromBar(a, url, body) {
    const key = barKey(a);
    if (barPosting.has(key)) return;
    barPosting.add(key);
    renderGrid();
    postAction(url, body, loadViewRef).finally(function() {
        barPosting.delete(key);
        renderGrid();
    });
}
const boardActs = {
    act: function (a) {
        switch (a.kind) {
        case 'load': openLoadBinRef(a.node, a.codes, 0); break;
        case 'unload': confirmUnloadSwap(a.node, a.carriers, a.discarding, a.leavesBare, a.lit, a.cart); break;
        case 'unload-held': confirmUnloadHeld(a.node, a.heldFor, a.count, a.stageTwo, a.pack, a.part); break;
        case 'push-empty': confirmPushEmpty(a.node, a.carriers, a.bare, a.lit, a.stageTwo, a.cart); break;
        case 'push': confirmPush(a.node, a.bin, a.payload, a.cart); break;
        case 'clear-home': confirmClearLoaderHome(a.node, a.home, a.spot, a.partial); break;
        case 'modal': openModalRef(a.node); break;
        case 'request-empty': postFromBar(a, '/api/process-nodes/' + a.node + '/request-empty', {}); break;
        case 'request-full': postFromBar(a, '/api/process-nodes/' + a.node + '/request-full', { payload_code: a.payload }); break;
        case 'pull-from-market': showPullFromMarketPicker(a.node); break;
        }
    },
    busy: function (a) { return barPosting.has(barKey(a)); },
    rerender: function () { renderGrid(); },
};

// emptyGridWords says why the grid has no tiles: the screen has no positions
// at all, or it has positions and no part is running on any of them.
function emptyGridWords(view) {
    if (!view || !view.nodes || view.nodes.length === 0) return 'No positions on this screen';
    const state = stationState(view);
    if (!state.changing && !state.current) return 'No part running \u2014 start a changeover to pick one';
    return state.words + ' \u2014 no position on this screen is set up for it';
}

export function renderGrid() {
    const nodes = claimedNodes();

    // Fires on the poll, from server state alone. Guarded internally against
    // asking twice, and it asks nothing once answered.
    maybeShowRefusalModal();

    // A station whose every tile is a loader's draws the board
    // (operator-board.js), which keeps each band it can and replaces only what
    // changed; every other station the node grid, drawn whole.
    if (isBoard(nodes)) {
        document.body.classList.add('os-pc-active');
        grid.classList.add('os-pc-board');
        grid.style.removeProperty('--os-cols');
        grid.style.removeProperty('--os-rows');
        renderBoard(grid, getView(), {
            width: window.innerWidth || 1024,
            height: window.innerHeight || 768,
        }, boardActs, shortTime, stationSign());
        return;
    }
    document.body.classList.remove('os-pc-active');
    grid.classList.remove('os-pc-board', 'os-pc-step-0', 'os-pc-step-1', 'os-pc-step-2', 'os-pc-step-3', 'os-pc-showall', 'os-pc-cellsopen', 'os-pc-zoneopen');
    grid.style.removeProperty('--os-pc-scale');
    resetBoard();
    grid.innerHTML = '';

    if (nodes.length === 0) {
        grid.style.removeProperty('--os-cols');
        grid.style.removeProperty('--os-rows');
        const empty = el('div', { id: 'os-grid-empty', textContent: emptyGridWords(getView()) });
        grid.appendChild(empty);
        return;
    }

    const { cols, rows } = gridDimensions();
    grid.style.setProperty('--os-cols', cols);
    grid.style.setProperty('--os-rows', rows);

    for (const entry of nodes) {
        grid.appendChild(createNodeButton(entry));
    }
    fitTiles();
}

// confirmUnloadHeld is a held partial's tap: no plain CLEAR, because the count
// is what makes it worth finishing. Its one act posts clear-bin {unload:true},
// which Core books as any clear.
//
// stageTwo is the window's takesBare: a stage 2 of a two-stage unloader. There
// the panel has ONE primary button, PARTIAL OFF · EMPTY ON, named for both
// motions the person makes before the tap; the cart is then a dressed empty
// the line may fetch. COUNT is a small secondary beside it, the one correction
// for a lost count. At any other unloader window: COUNT and UNLOAD.
function confirmUnloadHeld(nodeID, line, count, stageTwo, pack, part) {
    var overlay = el('div', { className: 'os-co-picker-overlay' });
    var panel = el('div', { className: 'os-co-picker os-co-picker--one-tap' });
    panel.appendChild(el('div', { className: 'os-co-picker-title', textContent: 'Partial, held for ' + (line || 'its line') }));
    panel.appendChild(el('div', { className: 'os-co-picker-subtitle',
        textContent: stageTwo ? 'Pull the partial bin off and set an empty on, then tap.'
            : 'Take the partial bin off, then UNLOAD. COUNT if it is full.' }));
    // COUNT declares what the carrier holds now (a person counted it, or topped
    // it up): the number goes to Core, which records it as this carrier's count.
    var countBtn = el('button', { className: 'os-co-picker-btn' + (stageTwo ? ' os-co-picker-btn--secondary' : ''),
        textContent: 'COUNT' });
    countBtn.addEventListener('click', function() {
        overlay.remove();
        const ratio = ratioFor((getView() || {}).load_templates, null, part);
        openKeypad(nodeID, count || 0, {
            // Above a ratio of 1 the box takes parts.
            title: ratio > 1 ? 'Count on this carrier (parts)' : 'Count on this carrier',
            sends: true,
            note: function(qty) { return typedNote(qty, ratio, pack); },
            onOk: function(_n, qty) {
                return postAction('/api/process-nodes/' + nodeID + '/record-count', { actual_uop: qty }, loadViewRef);
            },
        });
    });
    var go = el('button', { className: 'os-co-picker-btn', textContent: stageTwo ? 'PARTIAL OFF · EMPTY ON' : 'UNLOAD', dataset: SENDS });
    go.addEventListener('click', function() {
        overlay.remove();
        postAction('/api/process-nodes/' + nodeID + '/clear-bin', { unload: true }, loadViewRef);
    });
    if (stageTwo) {
        panel.appendChild(go);
        panel.appendChild(countBtn);
    } else {
        panel.appendChild(countBtn);
        panel.appendChild(go);
        panel.appendChild(el('div', { className: 'os-co-picker-subtitle',
            textContent: 'Unload clears it and books what it held.' }));
    }
    var cancel = el('button', { className: 'os-co-picker-btn cancel', textContent: 'CANCEL' });
    cancel.addEventListener('click', function() { overlay.remove(); });
    panel.appendChild(cancel);
    overlay.appendChild(panel);
    overlay.addEventListener('click', function(evt) { if (evt.target === overlay) overlay.remove(); });
    document.body.appendChild(overlay);
}

// discardWords is the clear's discard line: the slot's count at its bin's
// part's ratio (the view's load templates; count-words.js countBracketed),
// "This slot still counts 50 UoP (404 parts)." above a ratio of 1, the count
// alone at 1.
function discardWords(nodeID, discarding) {
    const view = getView() || {};
    const tile = (view.nodes || []).find(n => n.node && n.node.id === nodeID);
    const part = tile && tile.bin_state ? tile.bin_state.payload_code || '' : '';
    const said = countBracketed(discarding, ratioFor(view.load_templates, null, part), String(discarding), '');
    return 'This slot still counts ' + said + '. Confirming writes it to zero.';
}

// confirmUnloadSwap confirms the unloader swap (clear-bin) before it fires: it
// confirms the inbound full was received, sends the empty back and pulls the
// next full, and cannot be undone mid-shift. Exported for the node modal's
// CLEAR BIN on an unloader (operator-modal.js).
//   carriers    the tile's carrier list (loader.carriers, service carriersFor):
//               the bin types Core's catalog gives the window's parts, or every
//               type when its parts match none, so no empty menu; empty when
//               Core sent no catalog, and the panel asks no type.
//   discarding  the Edge's remaining_uop_cached for the carrier, which the
//               clear writes to zero and Core records in bin_uop_ledger as
//               clear_for_reuse; the panel says it (discardWords), and the clear
//               does not refuse on it. 0 or null says nothing.
//   leavesBare  loader.leaves_bare, a stage-1 window of a two-stage unloader:
//               one tap, BIN OFF, a blank code that Core stamps from the cart's
//               own type; the panel names no type (confirmFullOff).
//   lit         the choice the board's card says to send back, {bin_type,
//               layers?} (clearHighlight): lit, every button still tappable.
//   cartType    the cart's type: the panel offers its family's types, and lit.
// A type the empties group wants heights of shows the plain type (no layers),
// the type with each wanted height ("TOTE-1 · 3 high") and, with a "Tops &
// bottoms" row, "TOTE-1 · tops & bottoms" (layers 0) (clearChoices).
// PIN: TestJSUnits/operator-render-clear-panels.test.js
export function confirmUnloadSwap(nodeID, carriers, discarding, leavesBare, lit, cartType) {
    if (leavesBare) {
        confirmFullOff(nodeID, discarding);
        return;
    }
    const choices = clearChoices(getView(), carriers, cartType, lit);

    const overlay = el('div', { className: 'os-co-picker-overlay' });
    const panel = el('div', { className: 'os-co-picker' });
    panel.appendChild(el('div', { className: 'os-co-picker-title', textContent: 'Full pulled, empty filled?' }));
    panel.appendChild(el('div', { className: 'os-co-picker-subtitle',
        textContent: 'Confirms the bin is unloaded. The empty returns to the supermarket and the next full is requested.' }));
    if (discarding > 0) {
        panel.appendChild(el('div', { className: 'os-co-picker-subtitle os-co-picker-warn',
            textContent: discardWords(nodeID, discarding) }));
    }

    // Single-type stations with no heights auto-fill: skip the picker and send
    // the code directly on CONFIRM SWAP so the dunnage is still recorded
    // without forcing the operator to tap a one-item menu.
    const autoCode = choices.length === 1 && typeof choices[0].layers !== 'number' ? choices[0].bin_type : null;
    if (choices.length > 0 && !autoCode) {
        // Two or more choices: show the picker so the operator selects one.
        panel.appendChild(el('div', { className: 'os-co-picker-subtitle',
            textContent: 'Select dunnage type for this carrier:' }));
        choices.forEach(function(choice) {
            const btn = el('button', { className: 'os-co-picker-btn' + (isLit(choice, lit) ? ' os-co-picker-btn--lit' : ''),
                textContent: choiceLabel(choice), dataset: SENDS });
            btn.addEventListener('click', function() {
                overlay.remove();
                postAction('/api/process-nodes/' + nodeID + '/clear-bin', clearBody(choice), loadViewRef);
            });
            panel.appendChild(btn);
        });
    } else {
        // No catalog / exactly one type (auto-fill): one button.
        const confirm = el('button', { className: 'os-co-picker-btn', textContent: 'CONFIRM SWAP', dataset: SENDS });
        confirm.addEventListener('click', function() {
            overlay.remove();
            postAction('/api/process-nodes/' + nodeID + '/clear-bin',
                autoCode ? { bin_type_code: autoCode } : undefined, loadViewRef);
        });
        panel.appendChild(confirm);
    }

    const cancel = el('button', { className: 'os-co-picker-btn cancel', textContent: 'CANCEL' });
    cancel.addEventListener('click', () => overlay.remove());
    panel.appendChild(cancel);

    overlay.appendChild(panel);
    overlay.addEventListener('click', evt => { if (evt.target === overlay) overlay.remove(); });
    showOverlay(overlay);
}

// clearBody is the clear-bin body a CLEAR choice posts: its type, and its
// layers where it names a height.
function clearBody(choice) {
    const body = { bin_type_code: choice.bin_type };
    if (typeof choice.layers === 'number') body.layers = choice.layers;
    return body;
}

// oneTapPanel is the two-stage unloader's panel: a title, what to do, one
// button that posts clear-bin with a blank code, the line saying what happens
// next, and CANCEL. It names no type: Core stamps the cart from its own type.
// heights, when given, are the wanted heights beside the one button (stage 2's
// Send on for a type the group wants heights of): the label alone, posting no
// layers, then the label with each height ("Send on · 3 high", "Send on · tops
// & bottoms"), each posting the CLEAR with its layers and still no type.
// extras, when given, are more acts after them, each {label, act}: a stage 2's
// FULL ON and PARTIAL ON (confirmStageTwoOn); each closes the panel and runs act.
function oneTapPanel(nodeID, title, subtitles, label, after, heights, lit, extras) {
    const overlay = el('div', { className: 'os-co-picker-overlay' });
    const panel = el('div', { className: 'os-co-picker os-co-picker--one-tap' });
    panel.appendChild(el('div', { className: 'os-co-picker-title', textContent: title }));
    subtitles.forEach(function(s) { panel.appendChild(s); });
    // label '' is a panel with no CLEAR of its own: only the extras (a consume
    // side's stage 2, where nothing goes on as an empty).
    if (label) {
        const many = heights && heights.length > 0;
        const plainLit = many && !!lit && typeof lit.layers !== 'number';
        const go = el('button', { className: 'os-co-picker-btn' + (plainLit ? ' os-co-picker-btn--lit' : ''), textContent: label, dataset: SENDS });
        go.addEventListener('click', function() {
            overlay.remove();
            postAction('/api/process-nodes/' + nodeID + '/clear-bin', undefined, loadViewRef);
        });
        panel.appendChild(go);
        (heights || []).forEach(function(choice) {
            const btn = el('button', { className: 'os-co-picker-btn' + (isLit(choice, lit) ? ' os-co-picker-btn--lit' : ''),
                textContent: label + ' · ' + heightWords(choice.layers), dataset: SENDS });
            btn.addEventListener('click', function() {
                overlay.remove();
                postAction('/api/process-nodes/' + nodeID + '/clear-bin', { layers: choice.layers }, loadViewRef);
            });
            panel.appendChild(btn);
        });
    }
    (extras || []).forEach(function(extra) {
        const more = el('button', { className: 'os-co-picker-btn', textContent: extra.label });
        more.addEventListener('click', function() {
            overlay.remove();
            extra.act();
        });
        panel.appendChild(more);
    });
    if (after) panel.appendChild(el('div', { className: 'os-co-picker-subtitle', textContent: after }));
    const cancel = el('button', { className: 'os-co-picker-btn cancel', textContent: 'CANCEL' });
    cancel.addEventListener('click', () => overlay.remove());
    panel.appendChild(cancel);
    overlay.appendChild(panel);
    overlay.addEventListener('click', evt => { if (evt.target === overlay) overlay.remove(); });
    showOverlay(overlay);
}

// confirmFullOff is stage 1 of a two-stage unloader: whatever came back from
// the line comes off the cart (a full from a produce line; an empty or a
// partial from a consume line) and the cart goes on to stage 2 bare. BIN OFF
// on either side; the CLEAR books the count. The discard count is still
// stated. It leaves the cart bare, so it offers no height and posts no layers.
function confirmFullOff(nodeID, discarding) {
    const subs = [];
    if (discarding > 0) {
        subs.push(el('div', { className: 'os-co-picker-subtitle os-co-picker-warn',
            textContent: discardWords(nodeID, discarding) }));
    }
    oneTapPanel(nodeID, 'Bin on the cart', subs, 'BIN OFF', 'The cart goes on to Stage 2.');
}

// confirmSendOn is stage 2 with a bare cart in the window (bin_state.bare):
// the operator puts an empty bin on it and sends it on. Plain PUSH EMPTY would
// send the cart on still bare, and a PUSH AS picker asks a question the cart
// already answers, so it is one tap — or, where the group wants heights of the
// window's type, one tap per height beside it (the type stays Core's).
function confirmSendOn(nodeID, carriers, lit) {
    oneTapPanel(nodeID, 'Cart, no bin',
        [el('div', { className: 'os-co-picker-subtitle', textContent: 'Put an empty bin on it, then send it on.' })],
        'Send on', 'Goes to the empties supermarket. No type to pick — it\'s the cart it came in as.', sendOnHeights(carriers), lit);
}

// sendOnHeights is the wanted heights a bare cart's one tap is offered beside:
// each height the group wants of the window's types, once (clearChoices).
function sendOnHeights(carriers) {
    const heights = [];
    clearChoices(getView(), carriers).forEach(function (c) {
        if (typeof c.layers === 'number' && !heights.some(function (h) { return h.layers === c.layers; })) heights.push(c);
    });
    return heights;
}

// confirmStageTwoOn is a bare cart at a stage-2 window (takesBare): one panel,
// what goes on it as stageTwoOn decided (on). EMPTY ON is the Send on above
// (clear-bin with a blank code: Core re-types the cart, count 0), with its
// heights; a consume side has none. FULL ON is the LOAD door (openLoadBin) with
// the consume lines' parts, the count defaulting to the pack. PARTIAL ON is the
// LOAD door with every part the lines take and a count the person types, which
// must be above 0. Core un-bares the cart first on either LOAD.
function confirmStageTwoOn(nodeID, carriers, lit, on) {
    const extras = [];
    if (on.full.length > 0) {
        extras.push({ label: 'FULL ON', act: function () { openLoadBinRef(nodeID, on.full, 0); } });
    }
    if (on.partial.length > 0) {
        extras.push({ label: 'PARTIAL ON', act: function () { openLoadBinRef(nodeID, on.partial, 0, { typedCount: true }); } });
    }
    oneTapPanel(nodeID, 'Cart, no bin', [el('div', { className: 'os-co-picker-subtitle', textContent: on.copy })],
        on.empty ? 'EMPTY ON' : '', on.empty ? 'No type to pick — it\'s the cart it came in as.' : '',
        on.empty ? sendOnHeights(carriers) : [], lit, extras);
}

// openWaitingDoor is the open panel's button that the Edge refuses while the
// bins copy is not actable (binsActable): with its overlay and its label. One
// panel is open at a time (showOverlay).
let openWaitingDoor = null;

// waitingDoor draws btn as label, or, while the doors refuse until Core
// answers, as "label — CORE HAS NOT ANSWERED" and not pressable, and keeps it for
// syncWaitingDoors. Returns btn.
function waitingDoor(overlay, btn, label) {
    openWaitingDoor = { overlay: overlay, btn: btn, label: label };
    drawWaitingDoor(openWaitingDoor);
    return btn;
}

function drawWaitingDoor(door) {
    const waits = !binsActable(getView());
    door.btn.disabled = waits;
    door.btn.textContent = waits ? door.label + ' — ' + CORE_NOT_ANSWERED.toUpperCase() : door.label;
}

// syncWaitingDoors redraws the open panel's waiting door from the view now
// held, so it lights once Core answers with the panel still open (operator.js
// renderAll, on every view). A closed panel's door is let go.
// PIN: TestJSUnits/operator-refresh.test.js
export function syncWaitingDoors() {
    if (!openWaitingDoor) return;
    if (!openWaitingDoor.overlay.parentNode) { openWaitingDoor = null; return; }
    drawWaitingDoor(openWaitingDoor);
}

// confirmPushEmpty shows a confirmation panel for an empty carrier sitting in an
// unloader window. Tapping PUSH EMPTY fires the push-empty endpoint so the carrier is
// sent to the supermarket and the node can request a fresh full bin.
//
// bare is the carrier's bin_state.bare: a stage-2 cart with no bin on it gets
// the one-tap Send on panel instead (confirmSendOn), or, at a takes_bare
// window, what goes on it (confirmStageTwoOn; stageTwo is then the card
// stageTwoOn decided, null anywhere else). lit is the choice the board's card
// says to send it back as: its PUSH AS is lit. cartType is the cart's type: PUSH
// AS offers the types of its family, and lit (clearChoices).
function confirmPushEmpty(nodeID, carriers, bare, lit, stageTwo, cartType) {
    if (bare) {
        if (stageTwo) confirmStageTwoOn(nodeID, carriers, lit, stageTwo);
        else confirmSendOn(nodeID, carriers, lit);
        return;
    }
    const overlay = el('div', { className: 'os-co-picker-overlay' });
    const panel = el('div', { className: 'os-co-picker' });
    panel.appendChild(el('div', { className: 'os-co-picker-title', textContent: 'Empty bin in slot' }));
    panel.appendChild(el('div', { className: 'os-co-picker-subtitle',
        textContent: 'Send the empty carrier to the supermarket so a full bin can be requested.' }));

    // PUSH EMPTY declares nothing: the cart keeps its tote number. It waits on
    // Core with the bins copy (waitingDoor); PUSH AS asks Core, and does not.
    const push = el('button', { className: 'os-co-picker-btn os-co-picker-btn--waits', dataset: SENDS });
    push.addEventListener('click', function() {
        overlay.remove();
        postAction('/api/process-nodes/' + nodeID + '/push-empty', undefined, loadViewRef);
    });
    panel.appendChild(waitingDoor(overlay, push, 'PUSH EMPTY'));

    // RE-CLEAR: say what this carrier is, on the way out. It posts the CLEAR,
    // not push-empty: on an empty carrier a clear discards nothing, writes the
    // declared bin type (and a wanted height), and fires push-empty's move, so
    // a carrier Core typed wrong leaves typed right. The operator asserts, as
    // RecoverTransitAnomaly believes a person, from the cart's family's types.
    const choices = clearChoices(getView(), carriers, cartType, lit);
    if (choices.length > 0) {
        panel.appendChild(el('div', { className: 'os-co-picker-subtitle',
            textContent: 'Or push it out and correct the carrier type:' }));
        choices.forEach(function(choice) {
            const btn = el('button', { className: 'os-co-picker-btn' + (isLit(choice, lit) ? ' os-co-picker-btn--lit' : ''),
                textContent: 'PUSH AS ' + choiceLabel(choice), dataset: SENDS });
            btn.addEventListener('click', function() {
                overlay.remove();
                postAction('/api/process-nodes/' + nodeID + '/clear-bin', clearBody(choice), loadViewRef);
            });
            panel.appendChild(btn);
        });
    }

    const cancel = el('button', { className: 'os-co-picker-btn cancel', textContent: 'CANCEL' });
    cancel.addEventListener('click', () => overlay.remove());
    panel.appendChild(cancel);

    overlay.appendChild(panel);
    overlay.addEventListener('click', evt => { if (evt.target === overlay) overlay.remove(); });
    showOverlay(overlay);
}

// confirmPush shows the bin hold's release: the same picker panel the
// load used, one state later - the cart is loaded and holding, and the
// button sends it on its way. The type rides the button the way EMPTY ON
// carried it, because that is the operator's whole vocabulary: tap, panel,
// button. Core clears the hold and the demand resolver takes it from there.
function confirmPush(nodeID, binID, payload, cartType) {
    const overlay = el('div', { className: 'os-co-picker-overlay' });
    const panel = el('div', { className: 'os-co-picker' });
    panel.appendChild(el('div', { className: 'os-co-picker-title', textContent: 'Release bin' }));
    panel.appendChild(el('div', { className: 'os-co-picker-subtitle',
        textContent: 'Send the loaded bin on its way - the line waiting for it gets the order.' }));
    const push = el('button', { className: 'os-co-picker-btn', textContent: 'PUSH · ' + (cartType || payload || ''), dataset: SENDS });
    push.addEventListener('click', function() {
        overlay.remove();
        postAction('/api/process-nodes/' + nodeID + '/push-bin', { bin_id: binID }, loadViewRef);
    });
    panel.appendChild(push);
    const cancel = el('button', { className: 'os-co-picker-btn cancel', textContent: 'CANCEL' });
    cancel.addEventListener('click', () => overlay.remove());
    panel.appendChild(cancel);
    overlay.appendChild(panel);
    overlay.addEventListener('click', evt => { if (evt.target === overlay) overlay.remove(); });
    showOverlay(overlay);
}

// confirmClearLoaderHome shows the confirm for a home's clear. The driver pulls
// the full first, then taps: one request, and Core records the zero and decides
// what brings the partial home (a waiting pull, an open buffer spot, or not
// yet), saying which in one sentence (apiClearLoaderHome). From the board's
// card it names the home and the spot the partial stands on
// (tile.buffer_partial); the header's picker names no spot. The buttons go at
// the tap, so a tap sends one request. Recorded, it closes and the sentence is
// the board's success toast; refused, it stays and shows the refusal.
export function confirmClearLoaderHome(nodeID, home, spot, partial) {
    const overlay = el('div', { className: 'os-co-picker-overlay' });
    const panel = el('div', { className: 'os-co-picker' });
    // What is on the home: a full bin, or a partial (Core's row flag).
    const held = partial ? 'partial' : 'full';
    panel.appendChild(el('div', { className: 'os-co-picker-title',
        textContent: (partial ? 'Partial' : 'Full') + ' bin off ' + (home || 'this home') + '?' }));
    // The words say the bin comes off by hand first, and that the cart then
    // leaves recorded empty. PIN: TestJSUnits/operator-loader-station.test.js
    panel.appendChild(el('div', { className: 'os-co-picker-subtitle',
        textContent: home && spot
            ? 'Take the ' + held + ' bin off the cart first. CONFIRM marks the cart empty: a robot takes it away and brings the partial from ' + spot + ' here.'
            : 'Take the ' + held + ' bin off the cart first. CONFIRM marks the cart empty.' }));

    const confirm = el('button', { className: 'os-co-picker-btn', textContent: 'BIN IS OFF · CONFIRM', dataset: SENDS });
    confirm.addEventListener('click', async function() {
        confirm.remove();
        cancel.remove();
        let refused = false;
        let said = '';
        const ok = await postAction('/api/process-nodes/' + nodeID + '/clear-loader-home', undefined, loadViewRef, {
            onRefused: function(msg) {
                refused = true;
                panel.appendChild(el('div', { className: 'os-co-picker-subtitle', textContent: msg }));
            },
            onResult: function(result) { said = (result && result.message) || ''; },
        });
        if (refused) return;
        overlay.remove();
        if (ok && said) toast(said, 'success', STATION_TOASTS);
    });
    panel.appendChild(confirm);

    const cancel = el('button', { className: 'os-co-picker-btn cancel', textContent: 'CANCEL' });
    cancel.addEventListener('click', () => overlay.remove());
    panel.appendChild(cancel);

    overlay.appendChild(panel);
    overlay.addEventListener('click', evt => { if (evt.target === overlay) overlay.remove(); });
    showOverlay(overlay);
}

// openPullFullFromHomePicker is the header entry point to a home's clear: it
// lists the homes the board offers the clear on, a loaded home ("full") whose
// loader buffer holds a matching partial (the Clear partials card's gate), and
// a tap opens the clear's confirm. It is the node grid's door on a dedicated
// loader beside a press; the board says the same in Bring partials home.
function openPullFullFromHomePicker() {
    var eligible = claimedNodes().filter(function(n) {
        var bs = (n && n.bin_state) || {};
        return isDedicated(n) && bs.occupied && bs.payload_code && !!n.buffer_partial;
    });

    var overlay = el('div', { className: 'os-co-picker-overlay' });
    var panel = el('div', { className: 'os-co-picker' });
    panel.appendChild(el('div', { className: 'os-co-picker-title', textContent: 'Full bin off a home' }));
    panel.appendChild(el('div', { className: 'os-co-picker-subtitle',
        textContent: 'Pick the home you took the full bin off. Shingo marks its cart empty and brings the partial home when it can.' }));

    if (eligible.length === 0) {
        panel.appendChild(el('div', { className: 'os-co-picker-subtitle',
            textContent: binsKnown(getView()) ? 'No home has a matching buffer partial ready right now.'
                : CORE_NOT_ANSWERED + ', so what stands on the homes is not known.' }));
    }
    eligible.forEach(function(n) {
        var bs = n.bin_state || {};
        var btn = el('button', { className: 'os-co-picker-btn' });
        btn.style.cssText = 'text-align:left;padding:14px 18px;display:block;width:100%;';
        btn.appendChild(el('div', { textContent: n.node.name,
            style: 'font-size:22px;font-weight:700;letter-spacing:0.03em;' }));
        btn.appendChild(el('div', { textContent: bs.payload_code,
            style: 'font-size:17px;font-weight:600;margin-top:5px;' }));
        btn.addEventListener('click', function() {
            overlay.remove();
            confirmClearLoaderHome(n.node.id, n.node.name, '', !!bs.partial);
        });
        panel.appendChild(btn);
    });

    var cancel = el('button', { className: 'os-co-picker-btn cancel', textContent: 'CANCEL' });
    cancel.addEventListener('click', function() { overlay.remove(); });
    panel.appendChild(cancel);

    overlay.appendChild(panel);
    overlay.addEventListener('click', function(evt) { if (evt.target === overlay) overlay.remove(); });
    showOverlay(overlay);
}

// marketBinContents is the pull-back picker's word for what a market bin
// holds, from its row in the bins table (stocked, partial), as the Production
// page's bin modal says it.
function marketBinContents(b) {
    if (!b.stocked) return 'Empty';
    if (b.partial) return 'Partial';
    return b.uop_capacity > 0 ? 'Full' : 'Has parts';
}

// showPullFromMarketPicker fetches the bins sitting in the loader's outbound
// supermarket and offers them, so the operator can pull one back to the loader
// window (a cell launch recovering bins from the market before the normal
// empty-request and load-full flow).
function showPullFromMarketPicker(nodeID) {
    const overlay = el('div', { className: 'os-co-picker-overlay' });
    const panel = el('div', { className: 'os-co-picker' });
    panel.appendChild(el('div', { className: 'os-co-picker-title', textContent: 'Pull bin from market' }));
    panel.appendChild(el('div', { className: 'os-co-picker-subtitle',
        textContent: 'Select a bin in the outbound market to pull back to this loader window.' }));

    const listDiv = el('div', { style: 'margin:8px 0 4px;display:flex;flex-direction:column;gap:10px;' });
    listDiv.textContent = 'Loading…';
    panel.appendChild(listDiv);

    const cancel = el('button', { className: 'os-co-picker-btn cancel', textContent: 'CANCEL' });
    cancel.addEventListener('click', () => overlay.remove());
    panel.appendChild(cancel);

    overlay.appendChild(panel);
    overlay.addEventListener('click', evt => { if (evt.target === overlay) overlay.remove(); });
    showOverlay(overlay);

    // Bounded, so a severed connection trips the .catch below ("Could not load
    // market bins.") rather than leaving the picker on "Loading…". A refusal
    // says its own sentence (Core not having answered for the market among
    // them, engine FetchMarketBins), so "No bins" is a market that was read.
    // PIN: TestJSUnits/operator-safe-taps.test.js
    fetchWithTimeout('/api/process-nodes/' + nodeID + '/market-bins', { credentials: 'same-origin' })
        .then(function(r) { return r.json().then(function(body) { return { ok: r.ok, body: body }; }); })
        .then(function(answer) {
            listDiv.textContent = '';
            if (!answer.ok) {
                listDiv.textContent = (answer.body && answer.body.error) || 'Could not load market bins.';
                return;
            }
            const bins = answer.body;
            if (!bins || bins.length === 0) {
                listDiv.textContent = 'No bins available in the market.';
                return;
            }
            bins.forEach(function(b) {
                // Strip group prefix — "AMR Supermarket.SMN_0010" → "SMN_0010"
                var nodeShort = b.node_name.replace(/^.*\./, '');

                var btn = el('button', { className: 'os-co-picker-btn', dataset: SENDS });
                btn.style.cssText = 'text-align:left;padding:14px 18px;display:block;width:100%;';

                var nodeEl = el('div', { textContent: nodeShort });
                nodeEl.style.cssText = 'font-size:22px;font-weight:700;letter-spacing:0.03em;';

                var payloadEl = el('div', { textContent: b.payload_code });
                payloadEl.style.cssText = 'font-size:17px;font-weight:600;margin-top:5px;';

                // The bins table says whether the bin holds parts and fewer
                // than its part's capacity, not how many (marketBinContents).
                var uopEl = el('div', { textContent: marketBinContents(b) });
                uopEl.style.cssText = 'font-size:13px;margin-top:3px;opacity:0.7;';

                btn.appendChild(nodeEl);
                btn.appendChild(payloadEl);
                btn.appendChild(uopEl);

                btn.addEventListener('click', function() {
                    overlay.remove();
                    postAction('/api/process-nodes/' + nodeID + '/pull-from-market',
                        { source_core_node: b.node_name }, loadViewRef);
                });
                listDiv.appendChild(btn);
            });
        })
        .catch(function() {
            listDiv.textContent = 'Could not load market bins.';
        });
}

function gridDimensions() {
    var w = window.innerWidth;
    // Columns per screen size (7": 2, 10": 3, 15"+: 4) and rows that hold
    // every tile, two at least, so no tile falls into an implicit row the grid
    // gives no height. PIN: TestJSUnits/operator-loader-station.test.js (section 22)
    var cols = w <= 1024 ? 2 : w <= 1400 ? 3 : 4;
    var count = claimedNodes().length || 1;
    return { cols: cols, rows: Math.max(2, Math.ceil(count / cols)) };
}

// createNodeButton draws one tile: what it says is tileView's (operator-tile.js);
// a tap opens its panel, or at an unloader window the panel its bin calls for.
function createNodeButton(entry) {
    const claim = entry.active_claim;
    const loader = loaderOf(entry);
    const left = entry.runtime && entry.runtime.remaining_uop_cached != null ? entry.runtime.remaining_uop_cached : 0;
    // A child tile's panel offers no act, and neither does its tile.
    const card = claim && !loader && !entry.child_of_node ? cardActionRef(entry, claim, left) : null;
    const tile = tileView(entry, card);
    const btn = el('div', { className: 'os-node-btn' + (tile.kind ? ' os-node-btn--' + tile.kind : '') });

    btn.appendChild(el('span', { className: 'os-node-name', textContent: tile.name }));
    const middle = el('div', { className: 'os-node-middle' });
    const count = el('div', { className: 'os-node-count' });
    count.appendChild(el('span', { className: 'os-node-remaining' + (tile.word ? ' os-node-remaining--word' : ''), textContent: tile.count }));
    if (tile.of) count.appendChild(el('span', { className: 'os-node-capacity', textContent: tile.of }));
    if (tile.parts) count.appendChild(el('span', { className: 'os-node-parts', textContent: tile.parts }));
    middle.appendChild(count);
    if (tile.says.length > 0) {
        const status = el('div', { className: 'os-node-status' });
        tile.says.forEach(function (w) {
            status.appendChild(el('span', { className: 'os-node-say' + (w.warn ? ' os-node-say--warn' : ''), textContent: w.text }));
        });
        middle.appendChild(status);
    }
    btn.appendChild(middle);
    btn.appendChild(el('span', { className: 'os-node-payload' + (loader ? ' os-node-payload--bin' : ''), textContent: tile.part }));
    if (tile.level) {
        const bar = el('div', { className: 'os-node-level' });
        bar.style.setProperty('--level', tile.level.pct + '%');
        bar.style.setProperty('--level-color', tile.level.color);
        bar.appendChild(el('div', { className: 'os-node-level-fill' }));
        btn.appendChild(bar);
    }

    if (isUnloaderWindow(entry)) {
        // Unloader window tap logic:
        //   full parked  → confirm-swap panel (with optional carrier picker)
        //   empty parked → push-empty confirmation panel
        //   no bin       → no-op
        btn.addEventListener('click', () => {
            const bs = entry.bin_state;
            const fullPresent = bs && bs.occupied && bs.payload_code;
            const emptyPresent = bs && bs.occupied && !bs.payload_code;
            if (bs && bs.held_since) { confirmUnloadHeld(entry.node.id, bs.held_for, bs.held_uop, takesBare(entry), bs.uop_capacity, bs.payload_code); return; }
            // The panel lights what the window should go back as (clearHighlight),
            // and offers the types of the bin's own family (clearChoices).
            const lit = loader.leaves_bare ? null : clearHighlight(entry, getView().serves);
            if (fullPresent) confirmUnloadSwap(entry.node.id, carriersOf(entry),
                entry.runtime && entry.runtime.remaining_uop_cached, !!loader.leaves_bare, lit, bs.bin_type_code);
            else if (emptyPresent) confirmPushEmpty(entry.node.id, carriersOf(entry), !!bs.bare, lit,
                bs.bare && takesBare(entry) ? stageTwoOn(entry) : null, bs.bin_type_code);
        });
    } else {
        btn.addEventListener('click', () => openModalRef(entry.node.id));
    }
    return btn;
}

// fitTiles keeps what a tile says inside it: a word cut short is one the operator
// cannot read. On a screen whose tiles are too low for their rows the count and
// its status stand side by side (os-grid--short), and then a name, a count or a
// part wider than its tile is stepped down in size until it fits.
// PIN: TestJSUnits/operator-tile.test.js
function fitTiles() {
    grid.classList.remove('os-grid--short');
    const low = Array.from(grid.querySelectorAll('.os-node-middle')).some(function (m) { return m.scrollHeight > m.clientHeight; });
    if (low) grid.classList.add('os-grid--short');
    const wide = [];
    grid.querySelectorAll('.os-node-name, .os-node-count, .os-node-payload').forEach(function (n) {
        if (n.scrollWidth > n.clientWidth) wide.push([n, n.clientWidth / n.scrollWidth]);
    });
    wide.forEach(function (w) { w[0].style.setProperty('--fit', String(Math.floor(w[1] * 100) / 100)); });
}

// ─── Footer ───

export function renderFooter() {
    const view = getView();
    const co = view.active_changeover;

    if (co) {
        const nodes = claimedNodes();
        const coNodes = nodes.filter(n => n.changeover_task);
        // Done is the server's answer (changeover_done: the task's IsTerminal,
        // what the cutover gate reads), not a state list of the footer's own.
        const done = coNodes.filter(n => n.changeover_done).length;
        footerStatus.textContent = co.from_style_name + ' \u2192 ' + co.to_style_name +
            ' [' + done + '/' + coNodes.length + ' nodes]';
    } else {
        // UI text says screen, not station (docs/terminology.md, Operator
        // Station). PIN: TestJSUnits/operator-render-state-words.test.js
        footerStatus.textContent = 'Operator screen ready';
    }

    // THE BADGE IS DERIVED, NOT ANNOUNCED: stationState reads it from fields
    // the poll already carries, the same reading the header makes.
    const state = stationState(view);
    const changing = state.changing;
    const current = state.current;
    footerBadge.textContent = state.words;
    footerBadge.className = 'os-footer-badge';
    if (changing) footerBadge.classList.add('changeover');
    if (!changing && current) footerBadge.classList.add('producing');
}


// ─── The customer's side of a supply refusal ─────────────────────────────
// maybeShowRefusalModal shows a modal, once, on arrival: when the poll first
// returns a node with an unanswered refusal for a part that node has a call out
// for. No timers: its visibility is a function of server state (refused, not
// yet answered), recomputed on the poll the board already runs, with no
// countdown and no local dismissal flag, so a reload mid-question shows it
// again. Two buttons and no third (no close, no ✕, no click-outside): both are
// answers, one must be given, and dismissing would be an invented snooze.
function maybeShowRefusalModal() {
    const view = getView();
    if (!view || !view.nodes) return;
    if (document.querySelector('.os-refusal-overlay')) return; // already asking

    let node = null;
    let refusal = null;
    for (const entry of view.nodes) {
        const r = entry.supply_refused_for_me;
        if (r && !r.answered) { node = entry; refusal = r; break; }
    }
    if (!refusal) return;

    const overlay = el('div', { className: 'os-co-picker-overlay os-refusal-overlay' });
    const panel = el('div', { className: 'os-co-picker' });

    // Attribution does the work: not "there are no parts", which nothing here
    // can claim (Shingo sees only part of the plant), but a person told you,
    // named and timed.
    panel.appendChild(el('div', {
        className: 'os-co-picker-title',
        textContent: refusal.loader_node + ' CANNOT SUPPLY ' + refusal.payload_code,
    }));
    panel.appendChild(el('div', {
        className: 'os-co-picker-verdict',
        textContent: (refusal.refused_by || 'Loader operator') +
            (refusal.refused_at ? ', ' + shortTime(refusal.refused_at) : '') +
            '. Your request is still queued.',
    }));

    // One answer: both buttons are disabled from the first tap.
    let answering = false;
    function answer(choice, then) {
        if (answering) return;
        answering = true;
        wait.disabled = true;
        co.disabled = true;
        return postAction('/api/process-nodes/' + node.node.id + '/supply-refusal/ack', {
            loader_node: refusal.loader_node,
            payload_code: refusal.payload_code,
            choice: choice,
        }, loadViewRef).then(function (ok) {
            // A refused or unanswered ack leaves the question up and live: it
            // has not been answered. PIN: TestJSUnits/operator-safe-taps.test.js
            if (!ok) {
                answering = false;
                wait.disabled = false;
                co.disabled = false;
                return;
            }
            overlay.remove();
            if (then) then();
        });
    }

    const wait = el('button', { className: 'os-co-picker-btn', textContent: 'WAIT', dataset: SENDS });
    wait.addEventListener('click', function () { answer('wait'); });
    panel.appendChild(wait);

    // CHANGE OVER records the decision, then opens the pick-a-part modal — the
    // operator still has to say which part. The ack is the decision; the picker is the
    // destination. The cancel of the outstanding order is NOT special-cased here:
    // StartProcessChangeover cancels pre-dispatch orders as a general property.
    const co = el('button', { className: 'os-co-picker-btn danger', textContent: 'CHANGE OVER', dataset: SENDS });
    co.addEventListener('click', function () { answer('changeover', openComposerPicker); });
    panel.appendChild(co);

    overlay.appendChild(panel);
    document.body.appendChild(overlay);
}

// shortTime renders an ISO timestamp as wall-clock for the operator, at render
// from server state, not held in a timer, in the plant's timezone (formatClock)
// so the station agrees with every other surface's clock.
function shortTime(iso) {
    try {
        return formatClock(iso);
    } catch (err) {
        return '';
    }
}

// stationSign is the station's stale sign for the top line (staleSign): the
// view on screen and whether its server is answering.
export function stationSign() {
    return staleSign(getView(), getLink(), shortTime);
}
