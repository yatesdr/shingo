// ask-act.js: a desktop page's action POST to a door that may answer while
// its ask is still out with Core (a LOAD, a REQUEST EMPTY, a hold clear, a
// hand-made order). With Core unanswered within the Edge's wait, the door
// answers 202 {pending: true, notice} (writeAskPending): sent, not known done.
// postAct is the station's rule (operator-util.js postAction) for the desktop
// pages: that answer is returned as {pending, notice} for the caller to show,
// not as done (api.post in shingoedge.js reads every 2xx as done), and the URL
// is held for ASK_HOLD_MS, a second tap answering the notice and sending
// nothing; a press the Edge keeps until Core answers (kept) holds no URL: the
// Edge takes no other there meanwhile, and one it did not take is pending too,
// with what it waits on. Any other 2xx resolves its JSON body; a refusal
// throws its sentence as a string (the server's error, its body's text, or
// "Refused (N)").
// PIN: TestJSUnits/ask-pending.test.js (its postAct and pagesSayPending cases)

// ASK_HOLD_MS is the station's hold, one number for one rule, held equal to
// operator-util.js's (PIN: TestJSUnits/ask-pending.test.js). It should be the
// ask's lifetime at Core (protocol.AskTTL, 25 s) plus the Edge's slack past it
// (engine askForgetSlack, 10 s); no test ties it to those.
export const ASK_HOLD_MS = 35000;

// heldActs holds, by action URL, the acts sent and not yet answered.
const heldActs = new Map();

export async function postAct(url, body) {
    const held = heldActs.get(url);
    if (held && held.until > Date.now()) {
        return { pending: true, notice: held.notice };
    }
    heldActs.delete(url);
    const res = await fetch(url, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body || {})
    });
    if (res.status === 202) {
        let parsed = null;
        try { parsed = await res.clone().json(); } catch (e) { parsed = null; }
        if (parsed && parsed.pending) {
            if (!parsed.kept) heldActs.set(url, { notice: parsed.notice, until: Date.now() + ASK_HOLD_MS });
            return parsed;
        }
    }
    if (!res.ok) {
        const text = await res.text();
        let parsed = null;
        try { parsed = JSON.parse(text); } catch (e) { parsed = null; }
        if (parsed && parsed.kept) return { pending: true, notice: parsed.error };
        // An empty answer (a panic's 500 through Recoverer) still says
        // something: the HTTP door's words (shared/http.js sentence).
        throw (parsed && parsed.error) || text.trim() ||
            (res.status >= 500 ? 'Server error (' + res.status + ')' : 'Refused (' + res.status + ')');
    }
    return res.json();
}

// binSeen is the bin a row's button acts on, as the row drew it (its data-*):
// which bin, which load of it, and, for a bin on hold, when that was put on. A
// press names it, and Core refuses one whose bin has gone or changed since.
export function binSeen(btn) {
    const seen = { bin_id: parseInt(btn.dataset.binId, 10) || 0, epoch: parseInt(btn.dataset.binEpoch, 10) || 0 };
    if (btn.dataset.holdAt) seen.hold_at = btn.dataset.holdAt;
    return seen;
}

// readManualRequests draws what became of the requests made at a loader's window
// from the manual order's form (#mo-requests, the manual-requests partial): that
// one waits for Core, or Core's refusal of it. The Production page carries the
// form too, so both read the section off the manual order page, the light one.
// again: only while the section says anything, as on a frame that redraws the
// station's screens.
// PIN: TestJSUnits/ask-pending.test.js (its manualRequests case)
export async function readManualRequests(again) {
    const box = document.getElementById('mo-requests');
    if (!box || (again && box.children.length === 0)) return;
    const res = await fetch('/manual-order').catch(() => null);
    if (!res || !res.ok) return;
    const now = new DOMParser().parseFromString(await res.text(), 'text/html').getElementById('mo-requests');
    if (now) box.innerHTML = now.innerHTML;
}
