import { api, joinReloads, navigateToProcessOrOrders, refreshOnEvents } from '/static/js/shingoedge.js';
import { onSSE } from '/static/shared/bus.js';
import { delegateActions } from '/static/shared/dom.js';
import { confirm, prompt } from '/static/shared/layer.js';
import { toast } from '/static/shared/notice.js';
import { typedNote } from '/static/shared/count-words.js';
import { uopRatio } from '/static/shared/count.js';

// Order actions that need JSON bodies or confirm dialogs.
// HX-Trigger-based refresh is htmx's; #orders-content's sse: triggers are
// fired from the page's one stream (shared/bus.js), order traffic 3 s from the
// last reload.
refreshOnEvents('orders-content', onSSE);
joinReloads('orders-content', { 'order-update': 3000 });

async function confirmDelivery(orderID, qty) {
    // qty arrives as a string from data-action="confirmDelivery:<id>:<qty>"
    // colon-arg dispatch; the Go handler decodes final_count as int64 and
    // rejects JSON string values with "cannot unmarshal string into ...
    // .final_count of type int64". Coerce before JSON.stringify.
    var n = parseInt(qty, 10) || 0;
    try {
        await api.post('/api/confirm-delivery/' + orderID, { final_count: n });
        toast('Delivery confirmed', 'success');
        htmx.trigger(document.body, 'refreshOrders');
    } catch (e) { toast('Error: ' + e.message, 'error'); }
}

async function submitOrder(orderID) {
    try {
        await api.post('/api/orders/' + orderID + '/submit', {});
        toast('Order submitted', 'success');
        htmx.trigger(document.body, 'refreshOrders');
    } catch (e) { toast('Error: ' + e.message, 'error'); }
}

async function releaseOrder(orderID, el) {
    // The page asks what the station asks (orders-body.html carries the offer):
    // the count only where the offer shows the keypad, or could not be read.
    // Otherwise it confirms and posts the offer's one button as the station
    // does (releaseButtonBody); RELEASE SHORT's screen is the station's alone,
    // and its RELEASE PARTIAL is RELEASE's body. Its OK is the primary button.
    const d = (el && el.dataset) || {};
    if (d.releaseKeypad === 'no') {
        const empty = d.releaseButton === 'release_empty';
        const ok = empty ? 'Release empty' : 'Release';
        if (!await confirm(empty ? 'Release this order empty?' : 'Release this order?', { ok, cancel: 'Keep it staged', danger: false })) return;
        try {
            await api.post('/api/orders/' + orderID + '/release', releaseButtonBody(d.releaseButton));
            toast(empty ? 'Order released — empty (manifest cleared)' : 'Order released', 'success');
            htmx.trigger(document.body, 'refreshOrders');
        } catch (e) { toast('Error: ' + e.message, 'error'); }
        return;
    }
    // The operator declares the bin's remaining count rather than the page
    // assuming it empty: empty or 0 is capture_lineside (manifest cleared), N
    // is send_partial_back with PartialCount N. Parts pulled to lineside are
    // the operator station's to record, per part; this takes the total only.
    // Scar: edge-www-orders-release-assumed-empty
    const input = await prompt(
        'How many parts remain in this bin?\n\n' +
        'Enter 0 (or leave blank) to release as EMPTY (manifest cleared).\n' +
        'Enter a positive number to release as PARTIAL (manifest preserved\n' +
        'with that count).\n\n' +
        'If you pulled parts to lineside during the swap, cancel and use\n' +
        'the operator station to record per-part captures.',
        { type: 'number', min: 0 }
    );
    if (input === null) return; // operator cancelled
    const trimmed = String(input).trim();
    const partial = trimmed === '' ? 0 : Number(trimmed);
    if (!Number.isInteger(partial) || partial < 0) {
        toast('Invalid count: enter 0, blank, or a positive whole number', 'warning');
        return;
    }
    const body = partial > 0
        ? { disposition: 'send_partial_back', partial_count: partial, called_by: 'admin-ui' }
        : { disposition: 'capture_lineside', qty_by_part: {}, called_by: 'admin-ui' };
    try {
        await postRelease(body);
        // The UoP the parts make above a ratio of 1, and the above-pack note.
        const t = partial > 0 ? await templateOf(el && el.dataset ? el.dataset.payloadCode : '') : null;
        const note = t ? typedNote(partial, t.ratio, t.pack) : null;
        toast((partial > 0
            ? 'Order released — partial (' + partial + ' parts preserved)'
            : 'Order released — empty (manifest cleared)') + (note ? ' ' + note.text : ''), note && note.tone ? 'warning' : 'success');
        htmx.trigger(document.body, 'refreshOrders');
    } catch (e) { toast('Error: ' + e.message, 'error'); }

    async function postRelease(b) {
        await api.post('/api/orders/' + orderID + '/release', b);
    }
}

// releaseButtonBody is the body the station posts for an offer's one button
// (operator-release.js releaseButtonBody): RELEASE EMPTY a count of 0, its
// releasedNothingBody; any other, RELEASE's, no count.
// PIN: TestJSUnits/orders.release-confirm.test.js
function releaseButtonBody(button) {
    if (button === 'release_empty') {
        return { disposition: 'capture_lineside', qty_by_part: {}, qty_by_part_suggested: {}, called_by: 'admin-ui' };
    }
    return { called_by: 'admin-ui' };
}

// templateOf is the payload's pack and UOP ratio from the Edge's catalog copy,
// null when the code is blank or the read fails: the toast's notes are said
// when they are known and never stand in the release's way.
async function templateOf(code) {
    if (!code) return null;
    try {
        const data = await api.get('/api/payload/' + encodeURIComponent(code) + '/manifest');
        return { pack: (data && data.uop_capacity) || 0, ratio: uopRatio(data && data.items) };
    } catch (e) {
        return null;
    }
}

// cancelOrder: the operator's word is Cancel (the button, this dialog and its
// toast); the dialog's own buttons name the choice, since a plain Cancel
// beside "Cancel this order?" would read as the order's cancel. The cancel
// asks Core (www apiCancelOrder): cancelled when Core has done it within the
// wait; Core's sentence when it cannot (409), shown as an answer on a warning
// with no "Error:" in front; or pending ("Cancel sent; Core has not answered
// yet"), the row saying "Cancel sent" until Core's word ends it. Every other
// refusal (the Edge's own, a lost answer) keeps "Error:".
async function cancelOrder(orderID) {
    if (!await confirm('Cancel this order?', { ok: 'Cancel order', cancel: 'Keep order' })) return;
    try {
        const res = await api.post('/api/orders/' + orderID + '/cancel', {});
        if (res && res.pending) toast(res.notice, 'info');
        else toast('Order cancelled', 'success');
    } catch (e) {
        if (e.status === 409) toast(e.message, 'warning');
        else toast('Error: ' + e.message, 'error');
    }
    // The rows redraw on every answer: Core's refusal changes the row too (its
    // status Core's, its sentence under it).
    htmx.trigger(document.body, 'refreshOrders');
}

// Staged-expiry and fault clocks tick from shared installLiveDurations
// (installed in shingoedge.js): the staged span carries data-until and
// data-past="Expired".

// ─── Client-side table filter (mirrors Core's orders.js) ───
function applyOrderSearch() {
    var input = document.getElementById('filter-search');
    var countEl = document.getElementById('filter-count');
    var table = document.getElementById('orders-table');
    if (!input || !table) return;
    var rows = table.querySelectorAll('tbody tr');
    var q = input.value.toLowerCase().trim();
    var visible = 0;
    for (var i = 0; i < rows.length; i++) {
        var text = rows[i].textContent.toLowerCase();
        var show = !q || text.indexOf(q) !== -1;
        rows[i].style.display = show ? '' : 'none';
        if (show) visible++;
    }
    if (countEl) countEl.textContent = q ? visible + ' of ' + rows.length : '';
}
applyOrderSearch();
// Re-apply on input, and re-run after htmx swaps the table partial.
var _searchInput = document.getElementById('filter-search');
if (_searchInput) {
    _searchInput.addEventListener('input', applyOrderSearch);
    document.body.addEventListener('htmx:afterSwap', applyOrderSearch);
}

// ─── delegated event handlers ─────────────────────────
// All page-level data-action verbs route through delegateActions
// on document.body. Multiple event types share the same handler
// map — most handlers are click-only but a few (e.g. updatePreview)
// are referenced via data-action-change / data-action-input too,
// so binding the map across every event type keeps the page wiring
// single-source.
delegateActions(document.body, {
    cancelOrder,
    confirmDelivery,
    navigateToProcessOrOrders,
    releaseOrder,
    submitOrder
}, { events: ['click', 'change', 'input', 'blur', 'keydown', 'submit'] });
