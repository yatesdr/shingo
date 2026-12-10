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
//   blue    at the robot's own default — showing the DEFAULT (dc-blue
//           reused; in the Device Config tab the SAME colour means
//           device-specific/calibration — this tab's legend says what it
//           means HERE)
//   red     differs from the master (Compare; red beats blue) — including
//           ABSENCE: a robot lacking a param the master has, or holding one
//           the master lacks, reds (deviceconfig's "absence is a compared
//           state" — the AMR-01 firmware presence diffs are the live case)
//   "(Default)" suffix on a red cell: the value IS that robot's own default —
//           firmware-default drift, not a manual tweak
//   yellow  pending (pull in flight, "…") or no value ("—", attempted but
//           the pull failed or the robot was never pulled)
//   grey —  the robot pulled fine and simply lacks the parameter
//
// Rows: one row per parameter modified on ANY robot; after Compare, also
// rows where any robot differs from the master (values or presence). Rows
// appear INCREMENTALLY during a pull — each POST returns that robot's full
// set and the table re-renders as the fleet is walked, columns for robots
// not yet pulled showing pending cells. Mismatch rows are a Compare-mode
// view (Eric's ruling R1): a pull resets the gate and the master to the
// first robot that pulled.
//
// Float equality mirrors the Go rule (globalparams.Equal) and is PINNED
// FROM BOTH SIDES — equal, cellState and rowShows are exported and driven
// by robot-globalparams-tab.test.js under node (the plantclock convention),
// because a silent edit here would change the tab's semantics with no
// failing Go test: the comparison rules live where only the JS guards can
// see them (verification round 1, slate-wolverine F1 / amber-kestrel F8 /
// indigo-kestrel #4).
//
// Pull: the browser loops robots 200 ms apart, one POST each (the server
// enforces the gap too — a server property, not client goodwill). The Pull
// button is doubly gated: the page's data-can-pull (signed in) AND the
// fleet's can_pull capability (the Device Config pattern; a signed-out
// visitor must not drive a loop of 401s that ends "Pull complete").
//
// Styles: the tab reuses robots.html's page-local .dc-cell colours and
// --dc-* tokens (the Phase 6 convention — no JS-built stylesheet:
// css_collision_drift_test.go cannot see one), plus the dc-table's sticky
// thead and frozen first column (the floor rules the Device Config tab
// earned on its first live sitting — verification round 1, slate F5).
import { escapeHtml } from '/static/shared/dom.js';
import { send } from '/static/shared/http.js';
import { plantDate } from '/static/components/plantclock.js';

const FLOAT_TYPES = new Set(['float', 'double']);
const FLOAT_TOLERANCE = 1e-4;
const root = () => document.getElementById('globalparams-root');

// view is the GET payload (or assembled mid-pull): vehicles in column order
// (pulled robots only), fleet (every robot the cache lists — the walk list),
// pulled_at, rows (the FULL union — filtering happens here), can_pull.
let view = null;
// perRobot: vehicle -> Map("plugin\u0001param" -> row) — merged from the GET
// and every pull POST, so incremental renders and Compare see one store.
const perRobot = new Map();
// attempted: robots this pull loop has tried (successful or failed) — they
// keep a column after the pull so the operator sees WHO failed, not just
// who succeeded (round 1, amber F1: a failed robot must not vanish).
const attempted = new Set();
let pulling = false;
let master = '';      // the chosen master vehicle ("" until a pull/GET sets the default)
let compared = false; // whether red formatting is applied (Compare-mode; a pull resets it)
let showAdvanced = false;

// ── the rules (exported for the node-under-Go pin) ───────────────────────

// equal mirrors globalparams.Equal: float/double params compare within 1e-4
// (the MaxSpinRotAcc lesson — exact equality calls 29.99999 ≠
// 29.999999999999996 "modified"); every other type, and any float that
// fails to parse, compares as exact strings.
export function equal(type, a, b) {
  if (FLOAT_TYPES.has(String(type || '').toLowerCase())) {
    const fa = parseFloat(a), fb = parseFloat(b);
    if (!isNaN(fa) && !isNaN(fb)) return Math.abs(fa - fb) <= FLOAT_TOLERANCE;
  }
  return String(a) === String(b);
}

// cellState is ONE cell's state: r is this robot's row for the parameter
// (null = the robot pulled fine but lacks the param), m is the master's row
// (null = the master lacks it), isMaster for the master's own column, and
// pending/noValue for robots whose pull has not answered. Returns the class
// and the text. The precedence is the settled spec: red beats blue beats
// plain; a red value that is the robot's own default carries "(Default)".
export function cellState(r, m, opts) {
  const compared = opts && opts.compared;
  const isMaster = opts && opts.isMaster;
  if (opts && opts.pending) return { cls: 'dc-cell dc-yellow', text: '…' };
  if (opts && opts.noValue) return { cls: 'dc-cell dc-yellow', text: '—' };
  if (!r) {
    // Absence IS a compared state: lacking what a valued master has reds.
    if (compared && !isMaster && m) return { cls: 'dc-cell dc-red', text: '—' };
    return { cls: 'gp-absent', text: '—' };
  }
  // Differing from the master reds — in VALUE, or by PRESENCE: a robot
  // holding a param the master lacks is a difference too (deviceconfig's
  // StateAbsentDiffers lesson; the AMR-01 firmware presence diffs are the
  // live case).
  if (compared && !isMaster && (!m || !equal(r.type, r.value, m.value))) {
    const atDefault = equal(r.type, r.value, r.default);
    return { cls: 'dc-cell dc-red', text: escapeHtml(r.value) + (atDefault ? ' (Default)' : '') };
  }
  if (equal(r.type, r.value, r.default)) {
    return { cls: 'dc-cell dc-blue', text: escapeHtml(r.default) };
  }
  return { cls: '', text: escapeHtml(r.value) };
}

// rowShows decides whether a row renders at all: modified on any robot, OR
// (in Compare mode) differing from the master in VALUE OR PRESENCE. rows is
// the per-robot row map (vehicle -> row-or-null over the row's key), master
// the master's row-or-null — absence-aware on both sides.
export function rowShows(rows, masterRow, compared) {
  let modified = false, mismatch = false;
  for (const [v, r] of rows) {
    if (r && !equal(r.type, r.value, r.default)) modified = true;
    if (compared && v !== masterRow.vehicle) {
      if (r && !masterRow.row) mismatch = true;            // robot has what the master lacks
      else if (!r && masterRow.row) mismatch = true;       // robot lacks what the master has
      else if (r && masterRow.row && !equal(r.type, r.value, masterRow.row.value)) mismatch = true;
    }
  }
  return modified || mismatch;
}

// ── data actions (bound in pages/robots.js) ──────────────────────────────

export async function loadGlobalParams() {
  const out = await send('GET', '/api/robots/global-params', null, { notice: false });
  if (!out.ok) { renderError(out.error); return; }
  view = out.body;
  attempted.clear();
  ingestViewRows();
  if (view.vehicles && view.vehicles.length && master === '') {
    master = view.vehicles[0]; // default: the first robot pulled
  }
  // A master whose column vanished since the last load (a failed re-pull,
  // the corrupt-row skip, a robot removed from the fleet) is stale: reset
  // to the first pulled robot and drop the gate, or every row would
  // mismatch against no-data (round 2, amber F-A scenario 3).
  if (master && view.vehicles && !view.vehicles.includes(master)) {
    master = view.vehicles[0] || '';
    compared = false;
  }
  render();
}

export async function pullFleetGlobalParams() {
  if (!pullAllowed() || pulling) return;
  pulling = true;
  const line = (t) => { const el = document.getElementById('gp-pull-status'); if (el) el.textContent = t; };
  try {
    const vehicles = fleetVehicles();
    let firstPulled = '';
    for (let i = 0; i < vehicles.length; i++) {
      const v = vehicles[i];
      attempted.add(v); // columns appear (pending) before the answer lands
      line('Pulling ' + v + '… (' + (i + 1) + ' of ' + vehicles.length + ')');
      render(); // the pending column shows while the call is in flight
      const out = await send('POST', '/api/robots/global-params/pull', { vehicle: v },
        { timeout: 60000, notice: false });
      if (out.ok) {
        if (!firstPulled) firstPulled = v;
        ingestPullRows(out.body);
        line(v + ': ' + (out.body.params || '?') + ' params, ' + (out.body.modified || 0) + ' modified');
      } else {
        line(v + ': ' + out.error);
      }
      render(); // incremental: rows appear as the fleet is walked
      await new Promise(res => setTimeout(res, 200)); // pacing; the server enforces it too
    }
    // Every pull RESETS the default master to the first robot that pulled
    // and re-latches Compare off (ruling R1: mismatch rows are a
    // Compare-mode view).
    if (firstPulled) { master = firstPulled; compared = false; }
    line('Pull complete');
    render();
  } finally { pulling = false; render(); }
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

// pullAllowed is the double gate: the page says this visitor may drive robot
// traffic (data-can-pull, signed in) AND the fleet backend can pull
// (can_pull). Device Config's pattern — a signed-out visitor must not get a
// button whose loop is twelve 401s ending "Pull complete" (round 1, amber F3).
function pullAllowed() {
  const el = root();
  return !!(view && view.can_pull && el && el.dataset.canPull === '1');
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
  // Natural order holds mid-pull too: AMR-03 pulled after AMR-10 still
  // renders left of it (round 1, slate F4 — the server sorts the GET, the
  // incremental merge used to append).
  view.vehicles.sort(vehicleLess);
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

// visibleColumns: pulled robots, plus — while pulling, the walk list (pending
// columns), and after, the attempted-but-failed (their column stays, cells
// yellow "—", so a failed robot is visible instead of absent).
function visibleColumns() {
  const cols = new Set(view.vehicles || []);
  if (pulling) (fleetVehicles()).forEach(v => cols.add(v));
  attempted.forEach(v => cols.add(v));
  return [...cols].sort(vehicleLess);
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

function visibleRows(columns) {
  return rowList().filter(([k, meta]) => {
    if (meta.advanced && !showAdvanced) return false;
    // Only DATA-BEARING columns enter the row filter (round 2, convergent
    // F-A: a pending or failed robot has no perRobot map, and a null row
    // in rowShows means "pulled and the param is missing" — feeding a
    // no-data column as null made Compare fabricate a mismatch row for
    // every param the master holds). Their CELLS still render (pending/
    // no-value, via cellState); they just cannot vote a row into being.
    const rows = new Map();
    columns.forEach(v => {
      if (perRobot.has(v)) rows.set(v, (perRobot.get(v) || new Map()).get(k) || null);
    });
    const masterRow = { vehicle: master, row: (perRobot.get(master) || new Map()).get(k) || null };
    return rowShows(rows, masterRow, compared);
  });
}

function render() {
  const el = root();
  if (!el || !view) return;
  const columns = visibleColumns();
  if (!columns.length) { el.innerHTML = emptyPanel(); return; }
  const rows = visibleRows(columns);
  const masterOpts = (view.vehicles || []).map(v => '<option value="' + escapeHtml(v) + '"' +
    (v === master ? ' selected' : '') + '>' + escapeHtml(v) + '</option>').join('');
  let html = ''
    + '<div class="gp-toolbar">'
    +   '<div class="gp-row">'
    +     '<button type="button" class="btn" data-action="pullFleetGlobalParams"'
    +       (pullAllowed() && !pulling ? '' : ' disabled') + '>Pull fleet</button>'
    +     '<span id="gp-pull-status" class="gp-status">' + escapeHtml(pullStatus(rows)) + '</span>'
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
    +     '<div><span class="dc-cell dc-yellow">yellow</span> = pull pending or no value from that robot</div>'
    +     '<div>grey — = the robot does not have this parameter</div>'
    +   '</div>'
    + '</div>'
    + '<div class="dc-scroll"><table class="table-compact dc-table gp-table"><thead><tr><th class="gp-param">Parameter</th>'
    + columns.map(v => '<th class="dc-robot">' + escapeHtml(v) + '<div class="gp-pulldate">' +
        escapeHtml(pullDate(v)) + '</div></th>').join('')
    + '</tr></thead><tbody>';
  if (!rows.length) {
    html += '<tr><td class="gp-empty" colspan="' + (columns.length + 1) + '">'
      + 'No modified parameters' + (compared ? ' and no differences from ' + escapeHtml(master) : '')
      + ' — every pulled robot is at its defaults.</td></tr>';
  }
  rows.forEach(([k, meta]) => {
    const title = escapeHtml(meta.desc || '') + (meta.group ? ' — ' + escapeHtml(meta.group) : '');
    html += '<tr><td class="gp-param" title="' + title + '">' + escapeHtml(meta.display) + '</td>'
      + columns.map(v => {
        const r = (perRobot.get(v) || new Map()).get(k) || null;
        const m = (perRobot.get(master) || new Map()).get(k) || null;
        const opts = {
          compared, isMaster: v === master,
          pending: pulling && !perRobot.has(v),
          noValue: !perRobot.has(v) && !pulling,
        };
        const st = cellState(r, m, opts);
        return '<td class="' + st.cls + '">' + st.text + '</td>';
      }).join('')
      + '</tr>';
  });
  html += '</tbody></table></div>';
  el.innerHTML = html;
}

function pullStatus(rows) {
  if (pulling) return 'Pull in progress…';
  const n = (view.vehicles || []).length;
  return rows.length + ' rows · ' + n + ' robot' + (n === 1 ? '' : 's') + ' pulled'
    + (compared ? ' — compared against ' + master : '');
}

function pullDate(v) {
  const t = view.pulled_at && view.pulled_at[v];
  return t ? plantDate(t) : '';
}

function emptyPanel() {
  return '<div class="gp-toolbar"><div class="gp-row">'
    + '<button type="button" class="btn" data-action="pullFleetGlobalParams"'
    + (pullAllowed() ? '' : ' disabled') + '>Pull fleet</button>'
    + '<span class="gp-status">No stored pulls yet — pull the fleet to see its parameters.</span>'
    + '</div></div>';
}

function renderError(err) {
  const el = root();
  if (el) el.innerHTML = '<div class="gp-error">Global Parameters: ' + escapeHtml(err || 'failed to load') + '</div>';
}
