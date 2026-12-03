// The Robots page's Maintenance tab: the call-over points' setup block, the
// call-over form, a line per robot, and the call-over log.
//
// The setup is a settings block on the .set- names (docs/ui-style-guide/33-settings-pages.md), bound with settingsPage: one
// draft and one Save, because a half-typed point must never be applied (the
// stated exception to save-on-change, 33.10 in docs/ui-style-guide/33-settings-pages.md). It posts to its own door,
// POST /api/robots/maintenance/setup, whose refusal is the config page's
// shape, so a bad point's message lands under that point's row (points.<i>).
//
// A call-over is a person's act: pick a robot and a move point, CALL OVER, and
// the robot is out of service until RELEASE. There is no schedule and no
// frequency — the cleaning loop died with v192.
//
// The point boxes offer the scene's points as the person types: /api/map/marks
// is the picker's slim, server-searched view of the scene. Every point is
// offered, not just LocationMarks: an AP could sit anywhere, and the server
// refuses what is not a scene point or is a lane slot.
import { debounce, escapeHtml } from '/static/shared/dom.js';
import { formatTime } from '/static/shared/clock.js';
import { collectList, settingsPage } from '/static/shared/settings.js';
import { send } from '/static/shared/http.js';
import { toast } from '/static/shared/notice.js';

const root = () => document.getElementById('maintenance-setup');
const pointsBox = () => document.getElementById('maintenance-points');

// A setup never saved starts at the column's 25 % floor.
const NEVER_SAVED = { points: [], min_battery: '25' };

// The kiosk key, as this browser holds it. The Kiosk link carries it once
// (?key=); the wall page stashes it in localStorage and writes with it from
// then on — no session, nothing to expire. Empty on a signed-in page (the
// session speaks) and on a wall that was never handed the key.
export const KIOSK_KEY_STORAGE = 'shingo-maintenance-kiosk-key';
function kioskKey() {
  try { return localStorage.getItem(KIOSK_KEY_STORAGE) || ''; } catch (e) { return ''; }
}

let page = null;

function timeHTML(ts) {
  if (!ts) return '—';
  return '<time data-utc="' + escapeHtml(ts) + '">' + escapeHtml(formatTime(ts)) + '</time>';
}

// ── the points list (33.9 in docs/ui-style-guide/33-settings-pages.md: rows in the value column, Remove on the row,
//    Add after the last; read from the rows on the page, never by index) ──

function pointRow(value) {
  const row = document.createElement('div');
  row.className = 'v';
  row.dataset.row = 'point';
  row.innerHTML = '<span class="set-dim tnum" data-point-no></span>' +
    '<input class="set-inp mid" type="text" list="scene-points" spellcheck="false" autocomplete="off" ' +
    'placeholder="AP102" aria-label="Move point" data-action-input="suggestPoints" value="' + escapeHtml(value || '') + '">' +
    '<button type="button" class="set-btn quiet" data-action="removeMaintenancePoint">Remove</button>';
  return row;
}

function numberRows() {
  let n = 0;
  pointsBox().querySelectorAll('[data-row="point"] [data-point-no]').forEach((s) => { s.textContent = 'Move point ' + (++n); });
}

function readPoints() {
  // The server numbers a bad point by its place among the non-blank ones sent.
  let i = 0;
  return collectList(pointsBox(), '[data-row="point"]', (row) => {
    const inp = row.querySelector('input');
    const v = inp.value.trim();
    if (v) inp.dataset.field = 'points.' + (i++);
    else delete inp.dataset.field;
    return v;
  });
}

function writePoints(points) {
  const box = pointsBox();
  box.querySelectorAll('[data-row="point"]').forEach((r) => r.remove());
  const add = box.lastElementChild;
  (points || []).forEach((p) => box.insertBefore(pointRow(p), add));
  numberRows();
}

export function addMaintenancePoint() {
  const box = pointsBox();
  const row = pointRow('');
  box.insertBefore(row, box.lastElementChild);
  numberRows();
  row.querySelector('input').focus();
}

export function removeMaintenancePoint(btn) {
  const row = btn.closest('[data-row="point"]');
  if (row) row.remove();
  numberRows();
  if (page) page.update();
}

// suggestPoints fills the shared datalist from the scene as a point is typed.
export const suggestPoints = debounce(function (el) {
  const q = (el && el.value ? el.value : '').trim();
  fetch('/api/map/marks?q=' + encodeURIComponent(q))
    .then((r) => r.json())
    .then((d) => {
      const list = document.getElementById('scene-points');
      if (!list) return;
      list.innerHTML = (d.marks || []).map((m) =>
        '<option value="' + escapeHtml(m.name) + '">' + escapeHtml([m.label, m.class].filter(Boolean).join(' · ')) + '</option>').join('');
    })
    .catch(() => {});
}, 200);

// ── the rest of the block ──

function read() {
  return {
    points: readPoints(),
    min_battery: document.getElementById('maintenance-battery').value.trim(),
  };
}

function write(v) {
  writePoints(v.points);
  document.getElementById('maintenance-battery').value = v.min_battery;
}

function validate(d) {
  const e = {};
  if (d.min_battery === '' || !/^\d+$/.test(d.min_battery) || +d.min_battery > 100) e.min_battery = 'A percent, 0 to 100.';
  return Object.keys(e).length ? e : null;
}

// save is the section's own door (settingsPage draws its answer), so the
// HTTP door's notice is off; its sentence (a lapsed session is "Signed out")
// stands when the body names no error.
function save(d) {
  return send('POST', '/api/robots/maintenance/setup', {
    points: d.points, min_battery: parseInt(d.min_battery, 10),
  }, { notice: false }).then((r) => {
    const b = (r.body && typeof r.body === 'object') ? r.body : {};
    if (r.ok && b.ok !== false) loadMaintenance();
    return { ok: r.ok && b.ok !== false, errors: b.errors, error: b.error || r.error };
  });
}

// ── the acts ──
//
// callOver is the CALL OVER act, form and row alike: the robot is the row's
// data-vehicle, or the form's dropdown when the button carries none. It sends
// the robot to the chosen move point and takes it out of service, with no
// confirmation (docs/ui-style-guide/11-dialog-ux-confirmation-prompt-toast.md: nothing is deleted or lost). A refusal goes on the notice
// (the door's own words, the same sentence the disabled button's title
// carries); a success toasts and redraws. release lifts the out-of-service
// flag and closes the call.
export function callOver(btn) {
  const vehicle = btn.dataset.vehicle ||
    (document.getElementById('maintenance-robot') || {}).value || '';
  const pointSel = document.getElementById('maintenance-point');
  btn.disabled = true;
  const body = { vehicle_id: vehicle, point: pointSel ? pointSel.value : '' };
  if (kioskKey()) body.kiosk_key = kioskKey();
  return send('POST', '/api/robots/maintenance/call-over', body)
    .then((r) => {
      btn.disabled = false;
      if (r.ok) {
        toast(vehicle + ' called over — out of service until released', 'success');
        loadMaintenance();
      }
      return r.ok;
    });
}

export function release(btn) {
  const vehicle = btn.dataset.vehicle;
  btn.disabled = true;
  const body = { vehicle_id: vehicle };
  if (kioskKey()) body.kiosk_key = kioskKey();
  return send('POST', '/api/robots/maintenance/release', body)
    .then((r) => {
      btn.disabled = false;
      if (r.ok) {
        toast(vehicle + ' released — dispatchable again', 'success');
        loadMaintenance();
      }
      return r.ok;
    });
}

// ── the kiosk key (signed-in page only) ──
//
// drawKioskKey shows the key and points the Kiosk link at the wall page WITH
// it (?key=), so the monitor is handed its credential in one click. The key
// endpoint is signed-in only: signed out, the fetch 401s and the link stays
// plain — the wall stays read-only, as before.
function drawKioskKey(key) {
  const code = document.getElementById('maintenance-kiosk-key');
  const link = document.getElementById('maintenance-kiosk-link');
  if (link && key) link.href = '/maintenance-kiosk?key=' + encodeURIComponent(key);
  if (code) code.textContent = key || 'none — Regenerate to give the wall a key';
}

export function regenerateKioskKey(btn) {
  btn.disabled = true;
  return send('POST', '/api/robots/maintenance/kiosk-key/regenerate')
    .then((r) => {
      btn.disabled = false;
      if (r.ok) {
        drawKioskKey((r.body && r.body.key) || '');
        toast('New kiosk key — monitors holding the old one are revoked', 'success');
      }
      return r.ok;
    });
}

// ── what the server says ──

// drawCallForm fills the robot and point dropdowns and words the CALL OVER
// button: a robot in maintenance is not offered (it is released from its
// row), and no points saved refuses by name.
function drawCallForm(d) {
  const robotSel = document.getElementById('maintenance-robot');
  const pointSel = document.getElementById('maintenance-point');
  const btn = document.getElementById('maintenance-call');
  const words = document.getElementById('maintenance-call-words');
  if (!robotSel || !pointSel || !btn || !words) return;
  const canEdit = btn.dataset.canEdit === '1';
  const points = (d.setup && d.setup.saved && d.setup.points) || [];
  const robots = (d.robots || []).filter((r) => !r.open);
  const prevRobot = robotSel.value;
  const prevPoint = pointSel.value;
  robotSel.innerHTML = robots.map((r) =>
    '<option value="' + escapeHtml(r.vehicle_id) + '">' + escapeHtml(r.vehicle_id) + '</option>').join('');
  pointSel.innerHTML = points.map((p) =>
    '<option value="' + escapeHtml(p) + '">' + escapeHtml(p) + '</option>').join('');
  if (prevRobot && robots.some((r) => r.vehicle_id === prevRobot)) robotSel.value = prevRobot;
  if (prevPoint && points.indexOf(prevPoint) >= 0) pointSel.value = prevPoint;
  const why = points.length === 0 ? 'no move points are set up'
    : (robots.length === 0 ? 'every robot is in maintenance' : '');
  btn.disabled = !canEdit || why !== '';
  words.textContent = why;
}

// drawRobots draws one line per robot: its state, its battery, its open call
// (IN MAINTENANCE, since when, called by whom) and its controls — RELEASE when
// in maintenance, CALL OVER otherwise, disabled with the server's refusal as
// its title. Signed out both are shown and disabled.
function drawRobots(d) {
  const body = document.getElementById('maintenance-robots');
  if (!body) return;
  const robots = d.robots || [];
  if (!robots.length) {
    body.innerHTML = '<tr><td colspan="5" class="text-muted">No robots known yet.</td></tr>';
    return;
  }
  const canEdit = body.dataset.canEdit === '1';
  body.innerHTML = robots.map((r) => {
    if (r.open) {
      return '<tr><td><strong>' + escapeHtml(r.vehicle_id) + '</strong></td>' +
        '<td>' + escapeHtml(r.state) + '</td>' +
        '<td class="tnum">' + Math.round(r.battery) + '%</td>' +
        '<td><span class="set-cnt warn">IN MAINTENANCE</span> <span class="text-muted text-sm">since ' +
        timeHTML(r.open.called_at) + ' · called by ' + escapeHtml(r.open.called_by || '—') +
        ' · at ' + escapeHtml(r.open.point) + '</span></td>' +
        '<td style="text-align:right"><button type="button" class="btn btn-sm" data-action="maintenanceRelease" data-vehicle="' +
        escapeHtml(r.vehicle_id) + '"' + (canEdit ? '' : ' disabled') + '>Release</button></td></tr>';
    }
    return '<tr><td><strong>' + escapeHtml(r.vehicle_id) + '</strong></td>' +
      '<td>' + escapeHtml(r.state) + '</td>' +
      '<td class="tnum">' + Math.round(r.battery) + '%</td>' +
      '<td></td>' +
      '<td style="text-align:right"><button type="button" class="btn btn-sm" data-action="maintenanceCallOver" data-vehicle="' +
      escapeHtml(r.vehicle_id) + '" title="' + escapeHtml(r.refusal || 'Send ' + r.vehicle_id + ' to the chosen move point and take it out of service') +
      '"' + (canEdit && !r.refusal ? '' : ' disabled') + '>Call over</button>' +
      (r.refusal ? ' <span class="text-muted text-sm">' + escapeHtml(r.refusal) + '</span>' : '') + '</td></tr>';
  }).join('');
}

// drawCalls draws the log: every call with who called, who released, when.
function drawCalls(calls, since) {
  const body = document.getElementById('maintenance-calls');
  const sinceEl = document.getElementById('maintenance-since');
  if (sinceEl) sinceEl.innerHTML = 'since ' + timeHTML(since);
  if (!body) return;
  if (!calls.length) {
    body.innerHTML = '<tr><td colspan="6" class="text-muted">No calls made.</td></tr>';
    return;
  }
  body.innerHTML = calls.map((c) =>
    '<tr><td>' + timeHTML(c.called_at) + '</td>' +
    '<td><strong>' + escapeHtml(c.vehicle_id) + '</strong></td>' +
    '<td>' + escapeHtml(c.point) + '</td>' +
    '<td>' + escapeHtml(c.called_by || '—') + '</td>' +
    '<td>' + escapeHtml(c.released_by || '—') + '</td>' +
    '<td>' + timeHTML(c.released_at) + '</td></tr>').join('');
}

// loadMaintenance reads GET /api/robots/maintenance and draws it. The setup's
// fields are written only on the first load: after that the draft is the
// person's, and settingsPage owns it.
export function loadMaintenance() {
  return fetch('/api/robots/maintenance')
    .then((r) => r.json())
    .then((d) => {
      if (!page && root()) {
        const s = d.setup;
        write(s.saved ? {
          points: s.points, min_battery: String(s.min_battery),
        } : NEVER_SAVED);
        page = settingsPage(root(), { sections: { setup: { label: 'call-over setup', read, write, validate, save } } });
        suggestPoints({ value: '' });
      }
      drawCallForm(d);
      drawRobots(d);
      drawCalls(d.calls || [], d.since);
      // The kiosk key is the signed-in page's extra read; a 401 (signed out)
      // leaves the display and the link as they were.
      fetch('/api/robots/maintenance/kiosk-key')
        .then((r) => (r.ok ? r.json() : null))
        .then((b) => { if (b) drawKioskKey(b.key || ''); })
        .catch(() => {});
      return d;
    });
}
