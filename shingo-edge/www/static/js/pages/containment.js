import { onSSE } from '/static/shared/bus.js';
import { delegateActions } from '/static/shared/dom.js';
import { confirm, layerDepth } from '/static/shared/layer.js';
import { toast } from '/static/shared/notice.js';
import { postAct, binSeen } from '/static/js/ask-act.js';

// Quality Containment page: Verify Good releases one verified bin from its
// containment node to the claim's outbound; Recall walks a contained
// payload's landed bins into containment. Both are confirm-gated because
// they create robot work. Core decides on each move: until it has, and when it
// refuses one, the row the button stands on says so (the server's words), so a
// toast says sent and never done.

// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
async function verifyContainmentBin(el) {
    var node = el.dataset.node;
    var binID = parseInt(el.dataset.binId, 10);
    if (!node || !binID) return;
    if (!await confirmHolding('Release bin #' + binID + ' from ' + node + ' to the FG drop zone? Only confirm a bin you have verified good.')) return;
    try {
        var answer = await postAct('/api/containment/release',
            Object.assign(binSeen(el), { node_name: node, actor: 'containment-screen' }));
        // One is out for the bin already: the answer says what it waits on.
        if (answer && answer.pending) {
            toast(answer.notice, 'info');
            applyHeldReload();
            return;
        }
        toast('VERIFY GOOD sent for bin #' + binID, 'success');
        window.location.reload();
    } catch (e) {
        toast('Error: ' + (e.message || e), 'error');
        applyHeldReload();
    }
}

// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
async function recallContained(el) {
    var payload = el.dataset.payload;
    if (!payload) return;
    if (!await confirmHolding('Walk every bin of ' + payload + ' still sitting at its FG drop nodes into containment?')) return;
    try {
        var resp = await postAct('/api/containment/recall', { payload_code: payload, actor: 'containment-screen' });
        var created = (resp && resp.created) || 0;
        var refusals = (resp && resp.refusals) || [];
        // What was not sent stands nowhere on the page, so it stays up, with the
        // reload that shows what was.
        if (refusals.length > 0) {
            toast('Recall sent for ' + created + ' bin(s). Not sent: ' + refusals.join('; '), 'warning',
                { sticky: true, action: { label: 'Refresh', onClick: function () { window.location.reload(); } } });
            return;
        }
        if (created === 0) {
            toast('No bin of ' + payload + ' stands at its FG drop nodes', 'info');
            applyHeldReload();
            return;
        }
        toast('Recall sent for ' + created + ' bin(s)', 'success');
        window.location.reload();
    } catch (e) {
        toast('Error: ' + (e.message || e), 'error');
        applyHeldReload();
    }
}

async function unholdHeldBin(el) {
    var binID = parseInt(el.dataset.binId, 10);
    if (!binID) return;
    if (!await confirmHolding('Clear the hold on bin #' + binID + '? It returns to the ordinary flow — use only when the hold is stale or was a mistake.')) return;
    try {
        var answer = await postAct('/api/containment/unhold', binSeen(el));
        // A pending answer: sent to Core, not known to be done (ask-act.js). The
        // containment event reloads the page, whose row says so until Core
        // answers.
        if (answer && answer.pending) {
            toast(answer.notice, 'info');
            applyHeldReload();
            return;
        }
        toast('Hold cleared on bin #' + binID, 'success');
        window.location.reload();
    } catch (e) {
        toast('Error: ' + e, 'error');
        applyHeldReload();
    }
}

delegateActions(document.body, {
    verifyContainmentBin,
    recallContained,
    unholdHeldBin,
}, { events: ['click'] });

// ── Refresh on Core's containment changes ────────────────────────────────
// The page renders the Edge's held copy of Core's containment feed and reloads
// on the SSE `containment` event the Edge sends when that copy changes (Core
// pushes every containment write; the heartbeat heals a missed push). No poll.
// A reload is held while a dialog is open, so it cannot kill a verification
// mid-way, and applied when the dialog closes without acting (a confirmed verb
// reloads on success and applies the held reload on failure). The page has no
// inputs, so a reload loses nothing and the server template is the one render.
// PIN: TestJSUnits/containment.feedspin.test.js
var _reloadHeld = false;

// dialogOpen asks the layer (shared/layer.js), which holds every confirm
// and modal open on the page.
function dialogOpen() {
    return layerDepth() > 0;
}

function reloadOnContainment() {
    if (dialogOpen()) {
        _reloadHeld = true;
        return;
    }
    _reloadHeld = false;
    window.location.reload();
}

function applyHeldReload() {
    if (!_reloadHeld) return;
    _reloadHeld = false;
    window.location.reload();
}

// confirmHolding is confirm() for the page's verbs: a cancelled dialog applies
// any reload held while it was open.
async function confirmHolding(message) {
    var ok = await confirm(message);
    if (!ok) applyHeldReload();
    return ok;
}

onSSE('containment', reloadOnContainment);
// While a line says it waits for Core (data-waits), the order's own change is what
// ends the wait, and that is no containment event.
if (document.querySelector('[data-waits]')) onSSE('order-update', reloadOnContainment);
