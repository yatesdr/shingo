// The Robots page's Global Parameter tab: every robot's global parameters
// (RoboKit #1400, RoboShop's Parameter Configuration) side by side — the
// modified set over stored pulls, compared against a chosen master.
//
// THE COMPARISON IS CLIENT-SIDE, BY DESIGN (the project's settled spec):
// the master is a dropdown and hitting Compare reformats the table from the
// already-loaded (value, own-default) pairs — no refetch, no re-pull. The
// server ships pairs; this file renders states:
//
//   plain   the robot's value, modified from its own default
//   blue    at the robot's own default (dc-blue reused; in the Device Config
//           tab the SAME colour means device-specific/calibration — this
//           tab's legend says what it means HERE)
//   red     differs from the master (Compare; red beats blue)
//   "(Default)" suffix on a red cell: the value IS that robot's own default —
//           firmware-default drift, not a manual tweak
//
// Rows: one row per parameter modified on ANY robot; after Compare, also
// rows where any robot differs from the master. Rows appear INCREMENTALLY
// during a pull — each POST returns that robot's full set and the table
// re-renders as the fleet is walked, cells for robots not yet pulled showing
// "…" (Device Config reloads once at the end; this tab does not).
//
// Float equality mirrors the Go rule (globalparams.Equal): float/double
// params compare within 1e-4 — exact equality calls 29.99999 ≠
// 29.999999999999996 "modified" (measured, MaxSpinRotAcc) and the tab would
// show permanent noise rows.
//
// Pull: the browser loops robots 200 ms apart, one POST each (the server
// enforces the gap too — a server property, not client goodwill). Every
// pull resets the master dropdown's default to the FIRST robot that pulled.
//
// Styles: the tab reuses robots.html's page-local .dc-cell colours and
// --dc-* tokens (the Phase 6 convention — no JS-built stylesheet:
// css_collision_drift_test.go cannot see one).
import { escapeHtml } from '/static/shared/dom.js';
import { send } from '/static/shared/http.js';
import { plantDate } from '/static/components/plantclock.js';

const FLOAT_TYPES = new Set(['float', 'double']);
const FLOAT_TOLERANCE = 1e-4;
const root = () => document.getElementById('globalparams-root');

// view is the GET payload (or assembled mid-pull): vehicles in column order
// (pulled robots only), pulled_at, rows (the FULL union — filtering happens
// here), can_pull.
let view = null;
// perRobot: vehicle -> Map("plugin\u0001param" -> row) — merged from the GET
// and every pull POST, so incremental renders and Compare see one store.
const perRobot = new Map();
let pulling = false;
let master = '';      // the chosen master vehicle ("" until a pull/GET sets the default)
let compared = false; // whether red formatting is applied
let showAdvanced = false;

// ── data actions (bound in pages/robots.js) ──────────────────────────────

export async function loadGlobalParams() {
  const out = await send('GET', '/api/robots/global-params', null, { notice: false });
  if (!out.ok) { renderError(out.error); return; }
  view = out.body;
  ingestViewRows();
  if (view.vehicles && view.vehicles.length && master === '') {
    master = view.vehicles[0]; // default: the first robot pulled
  }
  render();
}

export async function pullFleetGlobalParams() {
  if (!view || !view.can_pull || pulling) return;
  pulling = true;
  const line = (t) => { const el = document.getElementById('gp-pull-status'); if (el) el.textContent = t; };
  try {
    const vehicles = fleetVehicles();
    let firstPulled = '';
    for (let i = 0; i < vehicles.length; i++) {
      const v = vehicles[i];
      line('Pulling ' + v + '… (' + (i + 1) + ' of ' + vehicles.length + ')');
      const out = await send('POST', '/api/robots/global-params/pull', { vehicle: v },
        { timeout: 60000, notice: false });
      if (out.ok) {
        if (!firstPulled) firstPulled = v;
        ingestPullRows(out.body);
        line(v + ': ' + (out.body.params || '?') + ' params, ' + (out.body.modified || 0) + ' modified');
        render(); // incremental: rows appear as the fleet is walked
      } else {
        line(v + ': ' + out.error);
      }
      await new Promise(res => setTimeout(res, 200)); // pacing; the server enforces it too
    }
    // Every pull RESETS the default master to the first robot that pulled.
    if (firstPulled) { master = firstPulled; compared = false; }
    line('Pull complete');
    render();
  } finally { pulling = false; }
}

export function compareGlobalParams() {
  const sel = document.getElementById('gp-master');
  if (sel && sel.value) { master = sel.value; compared = true; render(); }
}

export function toggleAdvancedGlobalParams(el) {
  const on = el && (el.checked === true || el.checked === 'true' || el.value === 'true');
  showAdvanced = !!on;
  render();
}

// ── ingest ────────────────────────────────────────────────────────────────

function ingestViewRows() {
  perRobot.clear();
  (view.rows || []).forEach(r => {
    Object.keys(r.cells || {}).forEach(v => {
      cellMap(v).set(key(r.plugin, r.param), {
        plugin: r.plugin, param: r.param, display: r.display, group: r.group,
        desc: r.desc, type: r.type, advanced: r.advanced,
        value: r.cells[v].v, default: r.cells[v].d,
      });
    });
  });
}

function ingestPullRows(body) {
  if (!body || !body.vehicle || !body.rows) return;
  const m = new Map();
  perRobot.set(body.vehicle, m);
  body.rows.forEach(r => {
    m.set(key(r.plugin, r.param), {
      plugin: r.plugin, param: r.param, display: r.display, group: r.group,
      desc: r.desc, type: r.type, advanced: r.advanced,
      value: r.value, default: r.default,
    });
  });
  if (!(view.pulled_at instanceof Object)) view.pulled_at = {};
  view.pulled_at[body.vehicle] = body.pulled_at;
  if (!view.vehicles.includes(body.vehicle)) view.vehicles.push(body.vehicle);
}

function cellMap(v) {
  if (!perRobot.has(v)) perRobot.set(v, new Map());
  return perRobot.get(v);
}

function key(plugin, param) { return plugin + '\u0001' + param; }

function fleetVehicles() {
  // The pull loop walks the FLEET (pull candidates incl. never-pulled), so a
  // first-ever pull with nothing stored still knows whom to walk.
  const walk = (view.fleet && view.fleet.length ? view.fleet : view.vehicles) || [];
  const set = new Set([...walk, ...view.vehicles]);
  return [...set].sort(vehicleLess);
}

// vehicleLess: the non-numeric prefix as a string, a trailing number
// numerically — AMR-02 before AMR-10 (the deviceconfig floor lesson).
function vehicleLess(a, b) {
  const pa = splitTrailing(a), pb = splitTrailing(b);
  if (pa[0] !== pb[0]) return pa[0] < pb[0] ? -1 : 1;
  return pa[1] - pb[1];
}
function splitTrailing(s) {
  let i = s.length;
  while (i > 0 && s[i - 1] >= '0' && s[i - 1] <= '9') i--;
  if (i === s.length) return [s, -1];
  return [s.slice(0, i), parseInt(s.slice(i), 10)];
}

// equal mirrors globalparams.Equal: floats tolerate, everything else exact.
function equal(type, a, b) {
  if (FLOAT_TYPES.has(String(type || '').toLowerCase())) {
    const fa = parseFloat(a), fb = parseFloat(b);
    if (!isNaN(fa) && !isNaN(fb)) return Math.abs(fa - fb) <= FLOAT_TOLERANCE;
  }
  return String(a) === String(b);
}

// ── the table ─────────────────────────────────────────────────────────────

function rowList() {
  const out = new Map(); // key -> {plugin, param, display, group, desc, type, advanced}
  perRobot.forEach(m => m.forEach((r, k) => {
    if (!out.has(k)) out.set(k, {
      plugin: r.plugin, param: r.param, display: r.display || r.param,
      group: r.group, desc: r.desc, type: r.type, advanced: r.advanced,
    });
  }));
  return [...out.entries()].sort((a, b) => {
    if (a[1].plugin !== b[1].plugin) return a[1].plugin < b[1].plugin ? -1 : 1;
    return a[1].param < b[1].param ? -1 : 1;
  });
}

function visibleRows() {
  const vehicles = view.vehicles || [];
  return rowList().filter(([k, meta]) => {
    if (meta.advanced && !showAdvanced) return false;
    let modified = false, mismatch = false;
    vehicles.forEach(v => {
      const r = (perRobot.get(v) || new Map()).get(k);
      if (!r) return;
      if (!equal(r.type, r.value, r.default)) modified = true;
      if (compared && master && master !== v) {
        const m = (perRobot.get(master) || new Map()).get(k);
        if (m && !equal(r.type, r.value, m.value)) mismatch = true;
      }
    });
    return modified || mismatch;
  });
}

function cellClass(v, k) {
  const r = (perRobot.get(v) || new Map()).get(k);
  if (!r) return 'gp-absent'; // the robot lacks the param (firmware presence diff)
  if (compared && master && master !== v) {
    const m = (perRobot.get(master) || new Map()).get(k);
    if (m && !equal(r.type, r.value, m.value)) return 'dc-cell dc-red'; // red beats blue
  }
  if (equal(r.type, r.value, r.default)) return 'dc-cell dc-blue'; // at its own default
  return '';
}

function cellText(v, k) {
  const r = (perRobot.get(v) || new Map()).get(k);
  if (!r) return '—';
  const atDefault = equal(r.type, r.value, r.default);
  const isRed = cellClass(v, k).includes('dc-red');
  // A red cell whose value is the robot's own default is firmware drift —
  // marked inline, never by a column (the settled spec).
  if (isRed && atDefault) return escapeHtml(r.value) + ' (Default)';
  return escapeHtml(r.value);
}

function render() {
  const el = root();
  if (!el || !view) return;
  const vehicles = view.vehicles || [];
  if (!vehicles.length) { el.innerHTML = emptyPanel(); return; }
  const rows = visibleRows();
  const masterOpts = vehicles.map(v => '<option value="' + escapeHtml(v) + '"' +
    (v === master ? ' selected' : '') + '>' + escapeHtml(v) + '</option>').join('');
  let html = ''
    + '<div class="gp-toolbar">'
    +   '<div class="gp-row">'
    +     '<button type="button" class="btn" data-action="pullFleetGlobalParams"'
    +       (view.can_pull && !pulling ? '' : ' disabled') + '>Pull fleet</button>'
    +     '<span id="gp-pull-status" class="gp-status">' + escapeHtml(pullStatus()) + '</span>'
    +   '</div>'
    +   '<div class="gp-row">' // the master controls, under Pull fleet
    +     '<select id="gp-master" class="gp-master" aria-label="Master robot">' + masterOpts + '</select>'
    +     '<button type="button" class="btn" data-action="compareGlobalParams">Compare</button>'
    +     '<label class="gp-adv"><input type="checkbox" data-action-change="toggleAdvancedGlobalParams"'
    +       (showAdvanced ? ' checked' : '') + '> Show advanced params</label>'
    +   '</div>'
    +   '<div class="dc-legend">'
    +     '<div><span class="dc-cell dc-red">red</span> = differs from master (Compare)</div>'
    +     '<div><span class="dc-cell dc-blue">light blue</span> = at the robot&rsquo;s default value</div>'
    +     '<div>&ldquo;(Default)&rdquo; on a red cell = the value is that robot&rsquo;s own default — firmware default drift</div>'
    +   '</div>'
    + '</div>'
    + '<div class="table-scroll-y"><table class="table-compact gp-table"><thead><tr><th>Parameter</th>'
    + vehicles.map(v => '<th>' + escapeHtml(v) + '<div class="gp-pulldate">' +
        escapeHtml(pullDate(v)) + '</div></th>').join('')
    + '</tr></thead><tbody>';
  if (!rows.length) {
    html += '<tr><td class="gp-empty" colspan="' + (vehicles.length + 1) + '">'
      + 'No modified parameters' + (compared ? ' and no differences from ' + escapeHtml(master) : '')
      + ' — every pulled robot is at its defaults.</td></tr>';
  }
  rows.forEach(([k, meta]) => {
    const title = escapeHtml(meta.desc || '') + (meta.group ? ' — ' + escapeHtml(meta.group) : '');
    html += '<tr><td class="gp-param" title="' + title + '">' + escapeHtml(meta.display) + '</td>'
      + vehicles.map(v => '<td class="' + cellClass(v, k) + '">' + cellText(v, k) + '</td>').join('')
      + '</tr>';
  });
  html += '</tbody></table></div>';
  el.innerHTML = html;
}

function pullStatus() {
  if (pulling) return 'Pull in progress…';
  const n = (view.vehicles || []).length;
  const rows = visibleRows().length;
  return rows + ' modified parameters across ' + n + ' robot' + (n === 1 ? '' : 's')
    + (compared ? ' — compared against ' + master : '');
}

function pullDate(v) {
  const t = view.pulled_at && view.pulled_at[v];
  return t ? plantDate(t) : '';
}

function emptyPanel() {
  return '<div class="gp-toolbar"><div class="gp-row">'
    + '<button type="button" class="btn" data-action="pullFleetGlobalParams"'
    + (view && view.can_pull ? '' : ' disabled') + '>Pull fleet</button>'
    + '<span class="gp-status">No stored pulls yet — pull the fleet to see its parameters.</span>'
    + '</div></div>';
}

function renderError(err) {
  const el = root();
  if (el) el.innerHTML = '<div class="gp-error">Global Parameters: ' + escapeHtml(err || 'failed to load') + '</div>';
}
