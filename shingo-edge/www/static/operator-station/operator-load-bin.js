import { esc } from '/static/shared/esc.js';
import { countBoxLabel, typedNote } from '/static/shared/count-words.js';
import { linePieces, uopRatio } from '/static/shared/count.js';
import { toast } from '/static/shared/notice.js';
import { postAction, SENDS, STATION_TOASTS, fetchWithTimeout } from './operator-util.js';
import { openKeypad } from './operator-keypad.js';
import { findNodeByID, getView } from './operator-state.js';
import { binSeen, binsActable, binsKnown, CORE_NOT_ANSWERED } from './operator-board-model.js';
import {
    confirmRefuseSupply, confirmUndoSupplyRefusal, standingRefusalFor,
    REFUSE_LABEL, UNDO_LABEL,
} from './operator-supply-refusal.js';

let loadBinState = null;
let loadViewRef = null;

export function setLoadView(fn) { loadViewRef = fn; }

// REPLACE_NOTE is the line under REPLACE PARTIAL's title: what the floor does
// before the tap.
export const REPLACE_NOTE = 'Partial off, full on, then CONFIRM LOAD';

// openLoadBin opens the Load Bin screen on nodeID for allowedCodes (a single
// code is selected at once). saw is the bin the tile it was opened from drew
// (binSeen): the LOAD names it, whatever the tile draws by then.
// opts.typedCount: the count starts at 0, not the part's capacity, so the person
// must type it (a stage 2's PARTIAL ON: a partial is less than a pack, and
// CONFIRM LOAD refuses 0). opts.replace: REPLACE PARTIAL on a home holding a
// partial of its part, the same screen and LOAD titled "Replace partial ·
// <spot>" with one line of what to do (REPLACE_NOTE); the count starts at the
// full pack unless typedCount. The Edge sends the LOAD to Core as a replace: the
// partial leaves the spot and the full is new stock (engine LoadBin).
export function openLoadBin(nodeID, allowedCodes, saw, opts) {
    const replace = !!(opts && opts.replace);
    loadBinState = {
        nodeID: nodeID,
        saw: saw,
        payloadCode: '',
        uopCount: 0,
        manifest: [],
        submitting: false,
        typedCount: !!(opts && opts.typedCount),
        replace: replace,
    };
    drawReplaceTitle(nodeID, replace);
    const payloadEl = document.getElementById('load-bin-payload');
    payloadEl.innerHTML = '';
    const rows = document.getElementById('load-bin-rows');
    rows.innerHTML = '<div style="color:#999;text-align:center;padding:12px">Select a part above</div>';
    (allowedCodes || []).forEach(function(code) {
        const btn = document.createElement('button');
        btn.type = 'button';
        btn.className = 'os-action-btn';
        btn.style.cssText = 'font-size:14px;padding:10px 20px;margin:0 6px 6px 0;background:var(--os-gray)';
        btn.textContent = code;
        btn.dataset.code = code;
        btn.addEventListener('click', function() { selectLoadPayload(code); });
        payloadEl.appendChild(btn);
    });
    setSubmittingUI(false);
    // Hidden until a part is picked. A refusal names a part, and on a
    // multi-part window there is nothing to name yet. selectLoadPayload shows
    // it — including the single-part case below, which selects immediately.
    const refusalWrap = document.getElementById('load-bin-refusal-wrap');
    if (refusalWrap) refusalWrap.style.display = 'none';
    document.getElementById('load-bin-modal').classList.add('active');
    if (allowedCodes.length === 1) {
        selectLoadPayload(allowedCodes[0]);
    }
}

// drawReplaceTitle sets the screen's title and its one line: "Load Bin" and no
// line for a LOAD, "Replace partial · <spot>" and REPLACE_NOTE for a replace.
// The spot is the tile's, its group prefix dropped.
function drawReplaceTitle(nodeID, replace) {
    const title = document.getElementById('load-bin-title');
    const note = document.getElementById('load-bin-note');
    let spot = '';
    if (replace) {
        const entry = findNodeByID(nodeID);
        const node = (entry && entry.node) || {};
        spot = String(node.name || node.core_node_name || '').replace(/^.*\./, '');
    }
    if (title) title.textContent = replace ? 'Replace partial' + (spot ? ' · ' + spot : '') : 'Load Bin';
    if (note) {
        note.textContent = replace ? REPLACE_NOTE : '';
        note.style.display = replace ? '' : 'none';
    }
}

// syncRefusalControl draws the supply-refusal button for the part now selected,
// from the standing refusal in the board data already in memory (not a server
// read), so the modal agrees with the tile behind it. A part with no refusal
// offers to make one; a part already refused offers to take it back.
function syncRefusalControl() {
    const wrap = document.getElementById('load-bin-refusal-wrap');
    const btn = document.getElementById('load-bin-refuse');
    if (!wrap || !btn || !loadBinState) return;
    const code = loadBinState.payloadCode;
    if (!code) { wrap.style.display = 'none'; return; }
    const entry = findNodeByID(loadBinState.nodeID);
    const refusal = standingRefusalFor(entry, code);
    btn.textContent = refusal ? UNDO_LABEL : REFUSE_LABEL;
    btn.dataset.mode = refusal ? 'undo' : 'refuse';
    // Drives the full-weight styling. Set as a presence attribute, matching the
    // node modal, so one CSS rule covers both places the control appears.
    if (refusal) btn.dataset.refused = '1';
    else delete btn.dataset.refused;
    wrap.style.display = '';
}

// viewTemplate is the part's load template from the station view
// (view.load_templates: the catalog's capacity and template lines, in the shape
// the manifest read answers), or null when the view carries none for it.
function viewTemplate(code) {
    const view = getView();
    const templates = view && view.load_templates;
    return (templates && templates[code]) || null;
}

// applyTemplate fills the modal from a load template — the view's or the
// manifest read's answer, the same shape — and draws it.
function applyTemplate(data) {
    const rows = document.getElementById('load-bin-rows');
    const items = data.items || [];
    loadBinState.pack = data.uop_capacity || 0;
    loadBinState.uopCount = loadBinState.typedCount ? 0 : loadBinState.pack;
    // The catalog's template, shown so the operator can check the bin against
    // it, not editable here. Each line's pieces follow the count the operator
    // sets by the count rule (count.js linePieces), derived at render; LOAD
    // sends the part and the count, and the Edge builds the bin's manifest from
    // the same catalog copy by the same rule (engine loadManifest).
    loadBinState.lines = items;
    loadBinState.manifest = items.map(function(item, i) {
        return {
            part_number: item.part_number,
            line: i,
            description: item.description || '',
        };
    });
    // No lines: the Edge's catalog copy has no row for the payload
    // (apiPayloadManifest; the view then carries no template for it).
    if (items.length === 0) {
        rows.innerHTML = '<div style="color:#f66;padding:8px">No manifest template for this part</div>';
        return;
    }
    renderRows();
}

async function selectLoadPayload(code) {
    if (!loadBinState) return;
    loadBinState.payloadCode = code;
    document.querySelectorAll('#load-bin-payload button').forEach(function(btn) {
        btn.className = 'os-action-btn' + (btn.dataset.code === code ? ' request' : '');
    });
    syncRefusalControl();
    // From the view, with no request: the board's view carries each part's
    // template (view.load_templates), so the tap opens at once, where a per-tap
    // read can time out on a lossy Wi-Fi link before LOAD is pressed.
    // PIN: TestJSUnits/operator-loader-station.test.js (section 14, its story)
    const held = viewTemplate(code);
    if (held) {
        applyTemplate(held);
        return;
    }
    // The fallback, for a part the view did not carry: the manifest read.
    const rows = document.getElementById('load-bin-rows');
    rows.innerHTML = '<div style="color:#999;text-align:center;padding:12px">Loading manifest...</div>';
    // Bounded (fetchWithTimeout), so a severed connection fails to a retryable
    // message rather than "Loading manifest…" until a hard refresh: tapping the
    // payload fires selectLoadPayload again.
    try {
        const res = await fetchWithTimeout('/api/payload/' + encodeURIComponent(code) + '/manifest');
        const data = res.ok ? await res.json() : null;
        // The operator may have closed the modal or picked a different payload
        // while this was in flight — don't clobber the current view with a stale
        // response (a newer selectLoadPayload owns the modal now).
        if (!loadBinState || loadBinState.payloadCode !== code) return;
        // The Edge answers from its catalog copy; a failed read is not "no
        // template". PIN: TestJSUnits/operator-loader-station.test.js (section 14)
        if (!data) {
            rows.innerHTML = '<div style="color:#f66;padding:8px">Failed to load manifest — tap the part again to retry</div>';
            return;
        }
        applyTemplate(data);
    } catch (err) {
        console.error('selectLoadPayload manifest fetch', err);
        if (!loadBinState || loadBinState.payloadCode !== code) return;
        const msg = err && err.name === 'AbortError'
            ? 'Manifest timed out — tap the part again to retry'
            : 'Failed to load manifest — tap the part again to retry';
        rows.innerHTML = '<div style="color:#f66;padding:8px">' + msg + '</div>';
    }
}

function renderRows() {
    const state = loadBinState;
    if (!state) return;
    const rows = document.getElementById('load-bin-rows');
    rows.innerHTML = '';

    // UoP Count: a tappable display that opens the numeric keypad, sized for
    // the touchscreen.
    const uopRow = document.createElement('div');
    uopRow.style.cssText = 'display:grid;grid-template-columns:1fr auto;gap:12px;align-items:center;margin-bottom:12px;padding:10px;background:#1a2a1a;border-radius:6px;border:1px solid #2a4a2a';
    uopRow.innerHTML =
        '<div style="font-size:16px;font-weight:600;color:#fff">' + esc(countBoxLabel(uopRatio(state.lines), 'UoP Count')) + '</div>' +
        '<button type="button" id="os-load-uop-display" ' +
            'style="min-width:120px;background:#0f141a;border:1px solid var(--os-border);' +
            'border-radius:8px;padding:10px 16px;color:#fff;font-size:24px;font-weight:700;' +
            'cursor:pointer;touch-action:manipulation">' +
            state.uopCount + '</button>';
    rows.appendChild(uopRow);
    // The line under the count: the UoP it makes above a ratio of 1, and the
    // above-pack note (count-words.js typedNote).
    const note = typedNote(state.uopCount, uopRatio(state.lines), state.pack);
    if (note) {
        const noteRow = document.createElement('div');
        noteRow.className = 'os-keypad-note';
        if (note.tone) noteRow.dataset.tone = note.tone;
        noteRow.textContent = note.text;
        rows.appendChild(noteRow);
    }
    document.getElementById('os-load-uop-display').addEventListener('click', openUopKeypad);

    // Manifest line items — display-only. Operators can see what the payload
    // template expects (part numbers, and the count this UoP figure implies)
    // but can't edit; the lines come from the catalog and sending
    // operator-edited counts here would let a typo silently corrupt the bin's
    // manifest. renderRows re-runs when UoP changes, so the counts follow it.
    state.manifest.forEach(function(item) {
        const row = document.createElement('div');
        row.style.cssText = 'display:grid;grid-template-columns:1fr auto;gap:12px;align-items:center;margin-bottom:8px;padding:10px;background:#1a1a1a;border-radius:6px';
        row.innerHTML =
            '<div>' +
                '<div style="font-size:15px;color:#fff">' + esc(item.part_number) + '</div>' +
                (item.description
                    ? '<div style="font-size:12px;color:#999">' + esc(item.description) + '</div>'
                    : '') +
            '</div>' +
            '<div style="min-width:60px;text-align:right;color:#cfd;font-size:18px;font-weight:600">' +
                linePieces(state.lines, item.line, state.uopCount) + '</div>';
        rows.appendChild(row);
    });
}

function openUopKeypad() {
    const state = loadBinState;
    if (!state || state.submitting) return;
    openKeypad(0, state.uopCount, {
        title: countBoxLabel(uopRatio(state.lines), 'UoP Count'),
        note: function(qty) { return typedNote(qty, uopRatio(state.lines), state.pack); },
        onOk: function(_nodeID, qty) {
            state.uopCount = qty > 0 ? qty : 0;
            renderRows();
        },
    });
}

function closeLoadBin() {
    loadBinState = null;
    document.getElementById('load-bin-modal').classList.remove('active');
}

function setSubmittingUI(submitting) {
    if (loadBinState) loadBinState.submitting = submitting;
    drawSubmit();
    const cancel = document.getElementById('load-bin-cancel');
    if (cancel) cancel.disabled = submitting;
    const display = document.getElementById('os-load-uop-display');
    if (display) display.disabled = submitting;
}

// drawSubmit draws CONFIRM LOAD: LOADING... while it posts. While Core has not
// answered (binsActable) it is pressable on a bin the station last saw at the
// window, which the Edge sends for Core to decide on; with none, it says CORE
// HAS NOT ANSWERED, since the Edge cannot say what the LOAD would be of and
// refuses it (engine pressedRow, BinsNotCurrent). Every LOAD door
// opens this form: a board card, the No parts available card, the demand
// card, REPLACE PARTIAL, FULL ON and PARTIAL ON. The rest of the form stays
// live. PIN: TestJSUnits/operator-loader-station.test.js (section 25)
function drawSubmit() {
    const submit = document.getElementById('load-bin-submit');
    if (!submit) return;
    const submitting = !!(loadBinState && loadBinState.submitting);
    const view = getView();
    const entry = loadBinState && findNodeByID(loadBinState.nodeID);
    const seen = binsKnown(view) && !!(entry && entry.bin_state && entry.bin_state.occupied);
    const waits = !submitting && !seen && !binsActable(view);
    submit.disabled = submitting || waits;
    submit.textContent = submitting ? 'LOADING...' : (waits ? CORE_NOT_ANSWERED.toUpperCase() : 'CONFIRM LOAD');
    submit.style.opacity = submitting ? '0.6' : '';
}

// syncLoadDoor redraws an open form's CONFIRM LOAD from the view now held, so
// it lights once Core answers without the form being opened again (operator.js
// renderAll, on every view). PIN: TestJSUnits/operator-refresh.test.js
export function syncLoadDoor() {
    if (loadBinState) drawSubmit();
}

async function submitLoadBin() {
    const state = loadBinState;
    if (!state || state.submitting) return;
    if (!state.payloadCode) {
        toast('Select a part first', 'warning', STATION_TOASTS);
        return;
    }
    // No template shown (the fallback read failed or is still out): the
    // operator has had nothing to check the bin against.
    if (state.manifest.length === 0) {
        toast('No manifest loaded', 'warning', STATION_TOASTS);
        return;
    }
    // This station declares a count on every LOAD (0 is refused below), so
    // Core's standard-pack arm is not reached from it; the absence case comes
    // from the Production page, whose field is optional.
    if (state.uopCount <= 0) {
        // A LOAD of 0 is refused. The count is 0 until one is typed (PARTIAL
        // ON, and a part with no standard pack: applyTemplate), so the toast
        // asks for it.
        // PIN: TestJSUnits/operator-loader-station.test.js (STATION_LOAD_REFUSAL)
        toast('Type the count first: a LOAD needs 1 or more', 'warning', STATION_TOASTS);
        return;
    }
    // The part and the count, and no manifest: the Edge builds the bin's lines
    // from its catalog copy, each template line's ratio times this count
    // (engine loadManifest), the lines this modal showed.
    const body = Object.assign({ payload_code: state.payloadCode, uop_count: state.uopCount }, state.saw);
    const nodeID = state.nodeID;
    setSubmittingUI(true);
    const ok = await postAction('/api/process-nodes/' + nodeID + '/load-bin', body, loadViewRef);
    if (ok) {
        // Not said of a LOAD Core has not answered: the tile says that it waits.
        if (ok !== 'pending') toast(state.replace ? 'Partial replaced' : 'Bin loaded', 'success', STATION_TOASTS);
        closeLoadBin();
    } else {
        // postAction already toasted the server error — re-enable so the
        // operator can correct UoP and retry without dismissing the modal. But
        // where the bin the form was opened on has gone or changed, every retry
        // would be refused: the form closes on the tile as it now is.
        if (loadViewRef) await loadViewRef();
        if (loadBinState !== state) return;
        const now = binSeen(findNodeByID(nodeID) || {});
        if (now.bin_id !== state.saw.bin_id || now.epoch !== state.saw.epoch) closeLoadBin();
        else setSubmittingUI(false);
    }
}

document.getElementById('load-bin-cancel').addEventListener('click', function() {
    if (loadBinState && loadBinState.submitting) return;
    closeLoadBin();
});
document.getElementById('load-bin-submit').addEventListener('click', submitLoadBin);
Object.assign(document.getElementById('load-bin-submit').dataset, SENDS);

// The refusal control closes the modal on success. Reporting no parts and
// loading a bin are opposite statements about the same card, so leaving the load
// form open behind a refusal would invite the operator to make both.
document.getElementById('load-bin-refuse').addEventListener('click', function() {
    if (!loadBinState || loadBinState.submitting) return;
    const nodeID = loadBinState.nodeID;
    const code = loadBinState.payloadCode;
    const done = function() { closeLoadBin(); if (loadViewRef) loadViewRef(); };
    if (this.dataset.mode === 'undo') {
        confirmUndoSupplyRefusal(nodeID, code, done);
    } else {
        confirmRefuseSupply(nodeID, code, done);
    }
});

// The Load Bin screen has no CLEAR BIN: a wipe would overlap the release
// prompt's RELEASE EMPTY, and would need a label apart from CONFIRM LOAD.

document.getElementById('load-bin-modal').addEventListener('click', function(evt) {
    if (loadBinState && loadBinState.submitting) return;
    if (evt.target === document.getElementById('load-bin-modal')) closeLoadBin();
});
