import { api } from '/static/js/shingoedge.js';
import { onSSE } from '/static/shared/bus.js';
import { delegateActions } from '/static/shared/dom.js';
import { confirm, layerDepth } from '/static/shared/layer.js';
import { toast } from '/static/shared/notice.js';
import { postAct } from '/static/js/ask-act.js';

// Quality Containment page: Verify Good releases one verified bin from its
// containment node to the claim's outbound; Recall walks a contained
// payload's landed bins into containment. Both are confirm-gated because
// they create robot work.

async function verifyContainmentBin(el) {
    var node = el.dataset.node;
    var binID = parseInt(el.dataset.binId, 10);
    if (!node || !binID) return;
    if (!await confirmHolding('Release bin #' + binID + ' from ' + node + ' to the FG drop zone? Only confirm a bin you have verified good.')) return;
    try {
        await api.post('/api/containment/release', { node_name: node, bin_id: binID, actor: 'containment-screen' });
        toast('Bin #' + binID + ' released — robot dispatched', 'success');
        window.location.reload();
    } catch (e) {
        toast('Error: ' + e.message, 'error');
        applyHeldReload();
    }
}

async function recallContained(el) {
    var payload = el.dataset.payload;
    if (!payload) return;
    if (!await confirmHolding('Walk every bin of ' + payload + ' still sitting at its FG drop nodes into containment?')) return;
    try {
        var resp = await api.post('/api/containment/recall', { payload_code: payload, actor: 'containment-screen' });
        var created = (resp && resp.created) || 0;
        var refusals = (resp && resp.refusals) || [];
        if (refusals.length > 0) {
            toast('Recalled ' + created + ' bin(s); refused: ' + refusals[0], 'warning');
        } else {
            toast('Recalled ' + created + ' bin(s)', created > 0 ? 'success' : 'warning');
        }
        window.location.reload();
    } catch (e) {
        toast('Error: ' + e.message, 'error');
        applyHeldReload();
    }
}

async function unholdHeldBin(el) {
    var binID = parseInt(el.dataset.binId, 10);
    if (!binID) return;
    if (!await confirmHolding('Clear the hold on bin #' + binID + '? It returns to the ordinary flow — use only when the hold is stale or was a mistake.')) return;
    try {
        var answer = await postAct('/api/containment/unhold', { bin_id: binID });
        // A 202 pending answer: sent to Core, not known to be done (ask-act.js).
        // No reload over the notice: the containment feed's push reloads the
        // page when Core's answer lands.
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
