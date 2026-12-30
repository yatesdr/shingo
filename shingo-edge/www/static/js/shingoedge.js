// Shingo Edge: the Edge admin hub, what every admin page does on load, and
// the Edge's own page verbs.
//
// An ES module, every Edge admin page's first entry (an inline import after
// its import map), before the page's own module. A page imports each shared
// helper from the file that defines it (/static/shared/dom.js, layer.js,
// notice.js, bus.js, ...); this module exports only what is the Edge's: api,
// refreshOnEvents, joinReloads and the process selector verbs. On load it:
//   1. localizes <time data-utc=…> after every htmx swap, and once on
//      DOMContentLoaded for the first render (clock.js);
//   2. arms the live elapsed/countdown spans, re-armed after swaps;
//   3. sorts the tables marked for it (list.js);
//   4. puts every failed htmx request on the notice (shared/http.js's
//      hookHtmxErrors), so a partial refresh or an hx-post action that is
//      refused, or never answered, says so instead of keeping the old content;
//   5. shows the new-build banner on the bus's build-changed, and the
//      lost-connection banner from its disconnected to its next connected.
//      Those are the bus's own frames, which open no stream (shared/bus.js):
//      a page that holds a stream for its own topics shows the banners on
//      it, and a page that holds none still holds none.

import {
    clearLostConnectionBanner, showLostConnectionBanner, showNewBuildBanner, toast,
} from '/static/shared/notice.js';
import {
    installHtmxLiveDurations,
    installHtmxTimestampConversion,
    installLiveDurations,
    convertTimestamps,
} from '/static/shared/clock.js';
import { installTableSort } from '/static/shared/list.js';
import { hookHtmxErrors, http } from '/static/shared/http.js';
import { onSSE, sseStatus } from '/static/shared/bus.js';
// Once per page, on the body every htmx event bubbles to. A module runs after
// the document is parsed, so the body is there.
hookHtmxErrors(document.body);
installHtmxTimestampConversion();
// Live elapsed/countdown spans, re-armed after htmx swaps. The interval only
// runs while such nodes exist, so pages without them pay nothing.
installHtmxLiveDurations();
document.addEventListener('DOMContentLoaded', function() {
    convertTimestamps();
    installTableSort();
    installLiveDurations();
});
onSSE('build-changed', showNewBuildBanner);
onSSE('disconnected', function() { showLostConnectionBanner('edge', sseStatus().lastFrameAt); });
onSSE('connected', clearLostConnectionBanner);

// --- the live bus on an Edge admin page ---
// A page that holds a stream subscribes its server topics on shared/bus.js's
// one bus, in its own module. The bus opens its stream on the microtask after
// a burst of subscriptions; this module runs before the page's, so a server
// topic subscribed here would open the stream before the page's topics were
// known, and the page's would reopen it. The bus's own frames open nothing,
// so the banners above are subscribed here, once. Their words are
// notice.js's (the same on Core and the station). An admin page shows the
// new-build banner and the person picks the moment to reload; a kiosk reloads
// by itself (bus.js setSSEReloadOnBuild).

// refreshOnEvents fires an htmx partial's "sse:<type>" triggers from the
// page's one bus stream: each sse: name in the element's hx-trigger becomes a
// subscription, through the page's own onSSE, that calls htmx.trigger(the
// element, 'sse:<type>', data). The hx-trigger keeps its list and from: as the
// template writes them, and the element opens no stream of its own; when it
// reloads for them is joinReloads'. The page calls it, with its onSSE, beside
// its other subscriptions, so the stream opens once with all of the page's
// topics. The element is looked up again on each frame (a page that dropped it
// does nothing). It returns how many types it subscribed.
export function refreshOnEvents(id, onSSE) {
    var el = document.getElementById(id);
    if (!el) return 0;
    var types = sseTriggerTypes(el);
    types.forEach(function(type) {
        onSSE(type, function(data) {
            var target = document.getElementById(id);
            if (target && window.htmx) window.htmx.trigger(target, 'sse:' + type, data);
        });
    });
    return types.length;
}

// sseTriggerTypes is the event types an element's hx-trigger names as
// "sse:<type>", in its order: "sse:order-update" is order-update.
function sseTriggerTypes(el) {
    return (el.getAttribute('hx-trigger') || '').split(',').map(function(spec) {
        return spec.trim().split(/\s+/)[0];
    }).filter(function(name) {
        return name.indexOf('sse:') === 0 && name.length > 4;
    }).map(function(name) {
        return name.slice(4);
    });
}

// joinReloads is when an htmx partial reloads for its triggers, a person's own
// press and the news it causes among them. They arrive together, so each joins
// one pending reload, issued 0.3 s after the first; news named in gaps keeps
// that many ms from the last reload, and nothing else waits for it. No trigger
// is dropped, so the last change always shows: htmx's own throttle: drops every
// trigger of the element while its time runs. The page calls it once per partial.
// PIN: TestProductionRefreshJS (shingoedge.refresh.test.js)
export function joinReloads(id, gaps) {
    var SETTLE_MS = 300;
    var timer = null;
    var pendingAt = 0;
    var lastReload = 0;
    document.body.addEventListener('htmx:confirm', function(evt) {
        if (!evt.detail.elt || evt.detail.elt.id !== id) return;
        evt.preventDefault();
        var now = Date.now();
        var trig = evt.detail.triggeringEvent;
        var gap = trig && trig.type.indexOf('sse:') === 0 ? gaps[trig.type.slice(4)] : 0;
        var due = now + SETTLE_MS;
        if (gap) due = Math.max(due, lastReload + gap);
        if (timer) {
            if (due >= pendingAt) return; // joins the pending reload
            clearTimeout(timer);
        }
        pendingAt = due;
        timer = setTimeout(function() {
            timer = null;
            lastReload = Date.now();
            evt.detail.issueRequest(true);
        }, due - now);
    });
}

// --- api: the HTTP door, for a page that catches a refusal ---
// api.get / post / put / patch / del are shared/http.js's door with its notice
// off (but for a 401, which the door always shows): every caller shows the
// refusal itself, and the door showing it too would say it twice. Each
// resolves the answer's body (null for a 204 or an empty 2xx) and rejects an
// Error whose message is the door's one sentence (the server's own error,
// else http.js's "No answer from the server", "Signed out", "Server error
// (500)" and the rest) and whose status is the HTTP status, 0 when nothing
// answered: the Orders page's cancel shows Core's 409 as an answer, not an
// error. A write given no body sends {}, the door's rule.
const QUIET = { notice: false };
function answered(p) {
    return p.then(function(res) {
        if (res.ok) return res.body;
        const err = new Error(res.error);
        err.status = res.status;
        throw err;
    });
}
export const api = {
    get: function(url) { return answered(http.get(url, QUIET)); },
    post: function(url, body) { return answered(http.post(url, body, QUIET)); },
    put: function(url, body) { return answered(http.put(url, body, QUIET)); },
    patch: function(url, body) { return answered(http.patch(url, body, QUIET)); },
    del: function(url) { return answered(http.del(url, QUIET)); },
};

// --- Process selector navigation handlers ---
// A template's `<select data-action-change="navigateToProcess">`
// (changeover.html, partials/production-body.html) or
// `="navigateToProcessOrOrders"` (orders.html) reaches these only through
// its page's delegateActions map, which imports them from here.

export function navigateToProcess(el) {
    if (el && el.value) {
        window.location = '?process=' + el.value;
    }
}

export function navigateToProcessOrOrders(el) {
    var params = new URLSearchParams(window.location.search);
    var status = params.get('status');
    var qs = el && el.value ? 'process=' + el.value : '';
    if (status) qs = (qs ? qs + '&' : '') + 'status=' + status;
    window.location = '/orders' + (qs ? '?' + qs : '');
}

// --- window.ShingoEdge for the one classic consumer ---
// templates/diagnostics.html's inline script calls window.ShingoEdge.toast;
// it is the notice's toast. When that script moves into diagnostics.js,
// this line goes.
window.ShingoEdge = { toast: toast };
