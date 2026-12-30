// app.js — Core admin's own page verbs, loaded by layout.html on every admin
// page; the kiosk displays (dashboard display, map, node report, heartbeat)
// have their own templates and do not load it. It holds the door verbs
// (apiGet, apiPost, apiPut, apiDelete), a few page verbs (timeAgoHTML,
// setText, openFromQuery, enterSubmits, the submit gates), and what every
// admin page does at load: table sort, the bus subscription and its two
// banners (a new build, a lost connection), the submit gates on
// document.body. A page imports each helper it shares with the Edge from the
// shared/ file that defines it (docs/ui-style-guide/17-javascript-primitives.md);
// this file re-exports none of them.

import { delegateActions, escapeHtml } from '/static/shared/dom.js';
import { formatTime, timeAgo } from '/static/shared/clock.js';
import { installTableSort } from '/static/shared/list.js';
import { onSSE, sseStatus } from '/static/shared/bus.js';
import { confirm as uiConfirm, confirmWithInput as uiConfirmWithInput } from '/static/shared/layer.js';
import {
  clearLostConnectionBanner, showLostConnectionBanner, showNewBuildBanner, toast,
} from '/static/shared/notice.js';
import { send } from '/static/shared/http.js';
document.addEventListener('DOMContentLoaded', function() { installTableSort(); });

// apiRequest is the door verbs' one request: shared/http.js send with its
// notice off, because each page says a refusal in its own words ('Save
// failed: ' + e); a 401 still goes on the notice, which alone carries Sign in.
// It resolves the answer's body (null for a 204 or an empty 2xx) and rejects
// with apiError's Error on anything else: a refusal, a lapsed session
// ("Signed out"), or no answer within the door's deadline.
function apiRequest(method, url, body) {
  return send(method, url, body, { notice: false }).then(function(res) {
    if (res.ok) return res.body;
    throw apiError(res.error);
  });
}
// apiError is the rejection: an Error named 'ApiError' that prints as the
// sentence alone, so 'Save failed: ' + e, e.message || e and toast(e) all
// show the door's words, and a page tells them from its own failures by name.
function apiError(sentence) {
  var err = new Error(sentence);
  err.name = 'ApiError';
  err.toString = function() { return this.message; };
  return err;
}
export function apiGet(url)        { return apiRequest('GET', url); }
export function apiPost(url, body) { return apiRequest('POST', url, body || {}); }
export function apiPut(url, body)  { return apiRequest('PUT',  url, body || {}); }
export function apiDelete(url)     { return apiRequest('DELETE', url); }

// timeAgoHTML is a relative stamp ("1h ago") that carries the absolute plant
// time in its title, so ten rows of "1h ago" can still be told apart. Returns
// HTML; an absent stamp renders the timeAgo dash with no title.
export function timeAgoHTML(ts) {
  if (!ts) return escapeHtml(timeAgo(ts));
  return '<span title="' + escapeHtml(formatTime(ts)) + '">' + escapeHtml(timeAgo(ts)) + '</span>';
}

// setText sets an element's text by id; an absent value renders the guide's
// no-data dash, never an empty cell or the word "null".
export function setText(id, v) {
  var e = document.getElementById(id);
  if (e) e.textContent = (v === null || v === undefined) ? '—' : v;
}

// The bus subscription every admin page has. shared/bus.js holds one
// EventSource per tab and opens it on the first server topic, so this one
// keeps the stream, and the build check on it, running on a page with no
// topic of its own; the handler is empty because the subscription is the
// point. It is a server topic, not 'connected': the bus's own frames open no
// stream (shared/bus.js, "NO SERVER TOPIC, NO STREAM"). Page topics
// (order-update, bin-update, ...) are subscribed by their page modules.
// PIN: TestPinWire_W4_DashboardActiveOrdersLive (system-status is app.js's one topic)
onSSE('system-status', function() {});

// The bus's own frames drive the two banners, riding the stream above:
// build-changed shows the notice's new-build banner (a kiosk sets
// setSSEReloadOnBuild and reloads instead), and disconnected and connected
// show and clear the lost-connection banner with the time Core last answered.
// The words are notice.js's, the same on the Edge.
onSSE('build-changed', showNewBuildBanner);
onSSE('disconnected', function() { showLostConnectionBanner('core', sseStatus().lastFrameAt); });
onSSE('connected', clearLostConnectionBanner);

// openFromQuery is the ?open=<value> deep link: a page reached as
// /orders?open=42, /robots?open=AMR-07, /nodes?open=ALN_003 or /bins?open=17
// opens that thing's pop-up on load. The order pop-up links every robot, node
// and bin it names this way; one reader, so the parameter means the same on
// every page.
export function openFromQuery(open) {
  var v = new URLSearchParams(location.search).get('open');
  if (v) open(v);
}

// enterSubmits is data-action-keydown="enterSubmits:targetFn" on an input
// that submits on Enter and ignores other keys. The page maps enterSubmits in
// its delegateActions map, and targetFn is a verb in the page's click map (the
// one its Create button names). A page module's functions are not on window,
// so the target is looked up in the handler map delegateActions keeps on the
// root (shared/dom.js, '__delegateActionsMap_' + sentinel; the click
// sentinel is 'delegated') and called after preventDefault.
// PIN: TestJSUnits/app.entersubmits.test.js, TestPinWire_W5_EnterSubmitsMappedAndMapResolved
export function enterSubmits(targetFnName, el, evt) {
  if (!evt || evt.key !== 'Enter') return;
  evt.preventDefault();
  var root = evt.currentTarget || document.body;
  var clickMap = root && root.__delegateActionsMap_delegated;
  var fn = clickMap && clickMap[targetFnName];
  if (typeof fn === 'function') fn.call(el, el, evt);
}

// confirmDeleteForm — for `data-action-submit="confirmDeleteForm"
// data-confirm-msg="..."` on a plain HTML <form>. Stops the
// synchronous browser submit, awaits the styled uiConfirm, then
// programmatically resubmits the form when the user confirms.
//
// The form needs a sentinel data attribute we set after confirm so
// the second submit doesn't loop into another uiConfirm.
export async function confirmDeleteForm(el, evt) {
  if (!el || !evt) return;
  if (el.dataset.confirmed === '1') return;       // resubmit path
  evt.preventDefault();
  var msg = el.dataset.confirmMsg || 'Are you sure?';
  if (!await uiConfirm(msg)) return;
  el.dataset.confirmed = '1';
  el.submit();                                    // bypasses the listener
}

// containmentForm — for `data-action-submit="containmentForm"` on the
// payloads screen's quality-containment toggles. Unlike the delete forms'
// native resubmit, this one POSTs via fetch so a REFUSAL — activating
// containment for a payload whose claims declare no containment route —
// surfaces as a red toast on the screen the operator is looking at, instead
// of navigating the browser to a raw JSON error body. Success reloads the
// page, which re-renders the payload's new containment state.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
export async function containmentForm(el, evt) {
  if (!el || !evt) return;
  evt.preventDefault();
  var data = new FormData(el);
  var msg = el.dataset.confirmMsg || 'Are you sure?';
  // The partial-containment warning, if the row carries one: producers of
  // this part whose claims route no containment keep shipping to FG. The
  // floor needs that sentence BEFORE they believe the part is held, not
  // after a bin escapes.
  if (el.dataset.unrouted) {
    msg += ' WARNING: ' + el.dataset.unrouted +
      ' also produce this part with no containment route — their FG deliveries keep flowing until their holds are enabled.';
  }
  // A form declaring data-confirm-input gets the confirm dialog with a text
  // field inside it, and the typed value rides the POST as `reason`, set
  // whatever the form holds: the form carries no reason input of its own.
  if (el.dataset.confirmInput !== undefined) {
    var answer = await uiConfirmWithInput(msg, { placeholder: el.dataset.confirmInput || 'Reason (optional)' });
    if (!answer.ok) return;
    data.set('reason', answer.value);
  } else {
    if (!await uiConfirm(msg)) return;
  }
  try {
    var res = await fetch(el.action, { method: 'POST', body: new URLSearchParams(data) });
    if (!res.ok) {
      var text = await res.text();
      var parsed = null;
      try { parsed = JSON.parse(text); } catch (e) { parsed = null; }
      toast((parsed && parsed.error) || text || ('HTTP ' + res.status), 'error');
      return;
    }
    window.location.reload();
  } catch (e) {
    toast('Request failed: ' + e, 'error');
  }
}

// The submit gates are registered on document.body here, in the module every
// admin page loads, so a data-action-submit="confirmDeleteForm" form is
// guarded on whatever page holds it; delegateActions merges per (root,
// event), so a page module adds its own handlers on top.
// Scar: www-delete-forms-unconfirmed
delegateActions(document.body, { confirmDeleteForm, containmentForm }, { events: ['submit'] });
