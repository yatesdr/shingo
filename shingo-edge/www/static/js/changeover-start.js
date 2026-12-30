// changeover-start.js: START's and CANCEL's confirm, for every surface that
// starts or cancels a changeover. A START or CANCEL that Core's look says would
// send a robot home with its bin is answered 409 {error, confirm, orders},
// having written nothing (engine.StartChangeover, engine.CancelChangeover); the
// surface shows the confirm sentence with CONFIRM and CANCEL (KEEP CHANGEOVER
// for a CANCEL), and CONFIRM posts again with confirm: true. After START's
// CONFIRM the page holds each robot sent home: "awaiting fleet" until Core's
// order update moves its order off the wait ("fleet accepted") or ends it
// ("cancelled"), and it lets go once every robot is one or the other. It reads
// the order events the page's stream already carries: no poll, no timer, no
// extra ask.

import { onSSE } from '/static/shared/bus.js';

export const AWAITING = 'awaiting fleet';
export const ACCEPTED = 'fleet accepted';
export const CANCELLED = 'cancelled';

// needsConfirm reports whether a START's answer asks the operator to confirm.
export function needsConfirm(out) {
    return !!(out && !out.ok && out.status === 409 && out.body && out.body.confirm);
}

// heldRobots is the robots the page holds after CONFIRM: each order Core's look
// sends home with a bin (every verdict but a plain cancel), awaiting the fleet.
export function heldRobots(orders) {
    return (orders || []).filter((o) => o && o.verdict !== 'cancel').map((o) => ({
        uuid: o.order_uuid, robot: o.robot || '', node: o.node || '', faulted: o.verdict === 'faulted', state: AWAITING,
    }));
}

// stateAfter is a robot's state after one event of its order: ended, cancelled;
// moved off the wait it was sent home from, accepted.
export function stateAfter(state, type, data) {
    if (state === CANCELLED) return state;
    if (type === 'order-cancelled' || type === 'order-failed') return CANCELLED;
    const s = data && data.new_status;
    if (s === 'cancelled' || s === 'failed') return CANCELLED;
    if (s && s !== 'staged') return ACCEPTED;
    return state;
}

// settled reports whether every held robot is accepted or cancelled.
export function settled(robots) {
    return robots.every((r) => r.state !== AWAITING);
}

// robotLine is one held robot as the page shows it.
export function robotLine(r) {
    return (r.robot ? 'Robot ' + r.robot : 'A robot') + (r.node ? ' at ' + r.node : '') + ': ' + r.state +
        (r.faulted ? ' (faulted: get the team lead)' : '');
}

// The held page's title and the line under it, on every surface.
export const HELD_TITLE = 'Changeover started';
export const HELD_SUB = 'Sending robots home with their bins. This closes when the fleet has accepted each one ' +
    'or it is cancelled.';

const EVENTS = ['order-update', 'order-cancelled', 'order-failed'];

// startChangeover posts START with post(body), which resolves {ok, status,
// body}, and asks the operator through ui when Core's look says to: ui.confirm
// (sentence) resolves true on CONFIRM; ui.hold(robots) shows the held page and
// returns its redraw; ui.release() lets it go. The robots' events are watched
// from before CONFIRM is posted, so an update that beats the answer counts.
// It resolves the last answer, {cancelled: true} when the operator chose CANCEL.
export async function startChangeover(post, body, ui) {
    let out = await post(body);
    if (!needsConfirm(out)) return out;
    if (!await ui.confirm(out.body.confirm)) return { ok: false, cancelled: true, status: out.status, body: out.body };
    const robots = heldRobots(out.body.orders);
    let draw = null;
    const offs = robots.length === 0 ? [] : EVENTS.map((type) => onSSE(type, (data) => {
        const r = robots.find((x) => data && x.uuid === data.order_uuid);
        const next = r ? stateAfter(r.state, type, data) : null;
        if (!r || next === r.state) return;
        r.state = next;
        if (draw) settle();
    }));
    const stop = () => { offs.splice(0).forEach((off) => off()); };
    const settle = () => {
        draw(robots);
        if (settled(robots)) { stop(); ui.release(); }
    };
    out = await post(Object.assign({}, body, { confirm: true }));
    if (!out.ok || robots.length === 0) { stop(); return out; }
    draw = ui.hold(robots);
    settle();
    return out;
}

// KEEP is the CANCEL confirm's button that leaves the changeover running.
export const KEEP = 'KEEP CHANGEOVER';
// CANCEL_DONE is what a surface says once the changeover is cancelled.
export const CANCEL_DONE = 'Changeover cancelled';

// cancelChangeover posts CANCEL with post(body), which resolves {ok, status,
// body}, and asks the operator ask(sentence), the surface's own confirm, when
// Core's look says a robot will be sent home with its bin; true posts again
// confirmed. It resolves the last answer, {cancelled: true} when the operator
// kept the changeover; cancelOutcome reads it.
export async function cancelChangeover(post, body, ask) {
    const out = await post(body);
    if (!needsConfirm(out)) return out;
    if (!await ask(out.body.confirm)) return { ok: false, cancelled: true, status: out.status, body: out.body };
    return post(Object.assign({}, body, { confirm: true }));
}

// cancelOutcome is what a CANCEL's last answer says on every surface: kept
// (the operator chose KEEP), done, pending (202: the changeover is cancelling,
// and is cancelled once its own robots in process are clear) or refused,
// nothing changed; say is the sentence to show.
export function cancelOutcome(out) {
    if (out.cancelled) return { kind: 'kept', say: '' };
    const body = out.body || {};
    if (out.ok && out.status === 202 && body.pending) return { kind: 'pending', say: body.notice || '' };
    if (out.ok) return { kind: 'done', say: CANCEL_DONE };
    return { kind: 'refused', say: body.error || out.error || 'The cancel was refused (' + out.status + ')' };
}

// layerUI is startChangeover's ui on a desktop page, given the page's own
// layer.js confirm and openSheet: the confirm as a dialog, and the held page
// as a sheet that lets go by itself, or on Hide. The station's composer has a
// ui of its own (composer-render.js startUI), so its boot reaches no layer.js.
export function layerUI(layer) {
    let sheet = null;
    return {
        confirm: (sentence) => layer.confirm(sentence, { ok: 'CONFIRM', cancel: 'CANCEL', danger: false }),
        hold: () => {
            const list = document.createElement('ul');
            list.className = 'co-held';
            sheet = layer.openSheet({ title: HELD_TITLE, sub: HELD_SUB, body: list, ok: 'Hide', cancel: false,
                run: (_, h) => h.close('ok') });
            return (robots) => list.replaceChildren(...robots.map((r) => {
                const li = document.createElement('li');
                li.textContent = robotLine(r);
                return li;
            }));
        },
        release: () => { if (sheet) sheet.close('done'); },
    };
}
