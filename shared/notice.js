// notice.js is the one toast and the one banner. Their rules (the lifetimes,
// one toast per words and level, the cap, the action, the two banners every
// surface shows) are docs/ui-style-guide/11-dialog-ux-confirmation-prompt-toast.md's
// "The notice: one toast, one banner". Both draw into one region at the top of
// the page, made by the first toast or banner: the banners across it, the
// toasts stacked below them on the right, so a toast does not cover a
// banner's button.
// PIN: TestSharedComponentSpecs (testdata/components/notice.test.js)

import { el } from '/static/shared/dom.js';
import { formatClock, formatTime, serverNow, simSpeed } from '/static/shared/clock.js';

const LEVELS = ['info', 'success', 'warning', 'error'];
// LIFETIME_MS is each level's toast lifetime, and no setting changes it;
// {sticky: true} is the one switch past it.
const LIFETIME_MS = { success: 10000, info: 10000, warning: 10000, error: 5 * 60 * 1000 };

let region = null;
const banners = new Map();
const live = new WeakMap();   // toast element -> { text, level, timer, sticky }

function parts() {
    if (!region || !region.isConnected) {
        region = {
            root: el('div', { className: 'notice-root' }),
            banners: el('div', { className: 'notice-banners' }),
            stack: el('div', { className: 'notice-stack', role: 'status', 'aria-live': 'polite' }),
            get isConnected() { return this.root.isConnected; },
        };
        region.root.appendChild(region.banners);
        region.root.appendChild(region.stack);
        document.body.appendChild(region.root);
    }
    return region;
}

// words is the text a message shows: an Error's message, a refusal body's
// error, a string as itself, nothing for null.
function words(m) {
    if (m === null || m === undefined) return '';
    if (typeof m === 'object') {
        if (typeof m.message === 'string') return m.message;
        if (typeof m.error === 'string') return m.error;
    }
    return String(m);
}

// action is a banner's one control: {label, href} is a link, {label, onClick}
// a button. A toast's is toastAction's, below.
function action(a) {
    if (!a || !a.label) return null;
    if (a.href) return el('a', { className: 'notice-action', href: a.href }, a.label);
    return el('button', { className: 'notice-action', type: 'button', onclick: a.onClick || null }, a.label);
}

// toastAction is toast t's one control, action's shape: its click stops at it,
// and an onClick's promise keeps it disabled until it settles, then drops t.
function toastAction(a, t) {
    if (!a || !a.label) return null;
    const stop = (e) => e.stopPropagation();
    if (a.href) return el('a', { className: 'notice-action', href: a.href, onclick: stop }, a.label);
    const b = el('button', {
        className: 'notice-action', type: 'button',
        onclick: (e) => {
            stop(e);
            const run = a.onClick ? a.onClick(e) : null;
            if (!run || typeof run.then !== 'function') return;
            b.disabled = true;
            run.then(() => drop(t), (err) => { drop(t); console.error('toast action', err); });
        },
    }, a.label);
    return b;
}

// toast shows one message and returns its element.
//   level  'info' (default), 'success', 'warning', 'error'
//   opts   sticky (stays until its × or a click on it), action ({label,
//          href} or {label, onClick}; an onClick may return a promise),
//          max (how many may be up; the oldest plain one goes), fold
//          (false: the same words again are a toast of their own)
export function toast(message, level, opts) {
    const o = opts || {};
    const lvl = LEVELS.indexOf(level) >= 0 ? level : 'info';
    const text = words(message);
    const { stack } = parts();
    for (const old of o.fold === false ? [] : Array.prototype.slice.call(stack.children)) {
        const was = live.get(old);
        if (!was || was.text !== text || was.level !== lvl) continue;
        // A sticky one already up says it, and stays with its action (the
        // door's Sign-in link): the same words again add nothing.
        if (was.sticky) return old;
        drop(old);
    }
    if (o.max > 0) makeRoom(stack, o.max);
    const t = el('div', {
        className: 'notice-toast notice-toast--' + lvl + (o.sticky ? ' is-sticky' : ''),
        role: lvl === 'error' ? 'alert' : null,
        title: o.sticky ? 'Click to dismiss' : null,
    }, el('span', { className: 'notice-text' }, text));
    const act = toastAction(o.action, t);
    if (act) t.appendChild(act);
    t.appendChild(el('button', {
        className: 'notice-dismiss', type: 'button', 'aria-label': 'Dismiss',
        onclick: (e) => { e.stopPropagation(); drop(t); },
    }, '×'));
    const note = { text, level: lvl, timer: null, sticky: !!o.sticky };
    live.set(t, note);
    if (o.sticky) t.addEventListener('click', () => drop(t));
    else note.timer = setTimeout(() => drop(t), LIFETIME_MS[lvl]);
    stack.appendChild(t);
    return t;
}

// makeRoom drops the oldest toasts that are not sticky until fewer than max
// are up, and stops when only sticky ones are left.
function makeRoom(stack, max) {
    while (stack.children.length >= max) {
        const plain = Array.prototype.find.call(stack.children, (t) => !(live.get(t) || {}).sticky);
        if (!plain) return;
        drop(plain);
    }
}

function drop(t) {
    const note = live.get(t);
    if (note && note.timer !== null) clearTimeout(note.timer);
    live.delete(t);
    t.remove();
}

// banner shows, or redraws in place, the banner under key, and returns its
// element. opts:
//   text       what it says
//   level      'info' (default), 'warning', 'error'
//   action     {label, onClick} or {label, href}: Refresh, say
//   dismiss    false: no × (a banner that clears itself, like a lost
//              connection's on reconnect); default true
//   onDismiss  after its × removed it
export function banner(key, opts) {
    const o = opts || {};
    let b = banners.get(key);
    if (!b || !b.isConnected) {
        b = el('div', { className: 'notice-banner', role: 'status', 'data-banner': String(key) });
        parts().banners.appendChild(b);
        banners.set(key, b);
    }
    b.className = 'notice-banner notice-banner--' + (LEVELS.indexOf(o.level) >= 0 ? o.level : 'info');
    b.textContent = '';
    b.appendChild(el('span', { className: 'notice-text' }, words(o.text)));
    const act = action(o.action);
    if (act) b.appendChild(act);
    if (o.dismiss !== false) {
        b.appendChild(el('button', {
            className: 'notice-dismiss', type: 'button', 'aria-label': 'Dismiss',
            onclick: () => { clearBanner(key); if (o.onDismiss) o.onDismiss(); },
        }, '×'));
    }
    return b;
}

// clearBanner takes the banner under key down; no banner is no error.
export function clearBanner(key) {
    const b = banners.get(key);
    if (!b) return;
    banners.delete(key);
    b.remove();
}

// ─── the build and the link ─────────────────────────────────────────────────

// showNewBuildBanner says the server runs a new build, with Refresh; the
// admin hubs show it on the bus's build-changed, and a kiosk reloads instead
// (bus.js setSSEReloadOnBuild). The bus dispatches build-changed on every
// frame that carries the new build, so a banner that is up is left as it is:
// redrawing it would take the focus off its Refresh. Dismissed, it comes back
// on the next such frame.
export function showNewBuildBanner() {
    const up = banners.get('build');
    if (up && up.isConnected) return up;
    return banner('build', {
        text: 'A new version is available',
        action: { label: 'Refresh', onClick: () => location.reload() },
    });
}

const SERVER_NAMES = { core: 'Core', edge: 'this Edge' };

// showLostConnectionBanner says the page's stream to server ('core' or
// 'edge') dropped, and when it last answered: lastFrameAt is the browser time
// of the stream's last frame (bus.js sseStatus), null when none came. The bus
// says disconnected again on every reconnect attempt that fails, and each
// redraws the words, so the banner needs no timer. It has no ×: the next
// connect takes it down. said, given, is what the page knows beyond the drop,
// in place of "Lost connection to ..." (the station's Edge restarting).
export function showLostConnectionBanner(server, lastFrameAt, said) {
    let text = said || 'Lost connection to ' + (SERVER_NAMES[server] || 'the server');
    if (typeof lastFrameAt === 'number' && isFinite(lastFrameAt)) text += ' · last answered ' + answeredAt(lastFrameAt);
    return banner('connection', { text, level: 'warning', dismiss: false });
}

// clearLostConnectionBanner takes it down: the stream is back.
export function clearLostConnectionBanner() { clearBanner('connection'); }

// answeredAt is the plant-local time of a browser instant, read on the
// server's clock as the page's other times are (clock.js serverNow): the time
// of day, or the date and time once it is 12 hours or more ago.
function answeredAt(wallMs) {
    const ago = Math.max(0, Date.now() - wallMs);
    const at = serverNow() - ago * simSpeed();
    return ago >= 12 * 3600 * 1000 ? formatTime(at) : formatClock(at);
}
