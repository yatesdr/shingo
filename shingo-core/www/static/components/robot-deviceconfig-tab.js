// The Robots page's Device Config tab: every robot's device configuration
// side by side, the fleet matrix over stored #1500 pulls. GET
// /api/robots/device-config sends each cell's state (ok, differs, calibration,
// missing, absent, absent_differs), the plurality and the counts; this file
// renders the states and recomputes none. A collapsed cell is "-" where the
// fleet agrees and a red box where a subfield differs. A credential shows as
// •••••••• and its fingerprint does not ship. Pull fleet posts one robot at a
// time 200 ms apart (the server keeps the gap too), then reloads once. Styles
// are robots.html's <style> and shared/tokens.css's --dc-* tokens, since
// css_collision_drift_test.go cannot read a JS-built sheet.
// PIN: TestDeviceConfigPull_SanitizesBeforeStore, TestDeviceConfigPull_ServerGap
import { escapeHtml } from '/static/shared/dom.js';
import { send } from '/static/shared/http.js';
import { plantDate } from '/static/components/plantclock.js';

const root = () => document.getElementById('deviceconfig-root');

let matrix = null;
const expandedSections = new Set();
const expandedSubs = new Set(); // "section|subsection"
let filterText = '';
let pulling = false;

// ── data actions (bound in pages/robots.js) ──────────────────────────────

export async function loadDeviceConfig() {
  const out = await send('GET', '/api/robots/device-config', null, { notice: false });
  if (!out.ok) { renderError(out.error); return; }
  matrix = out.body;
  render();
}

export function toggleDeviceConfigSection(arg) {
  const [section, sub] = String(arg || '').split('|');
  if (!section) return;
  if (sub === undefined) {
    expandedSections.has(section) ? expandedSections.delete(section) : expandedSections.add(section);
    if (!expandedSections.has(section)) {
      for (const k of [...expandedSubs]) if (k.startsWith(section + '|')) expandedSubs.delete(k);
    }
  } else {
    const key = section + '|' + sub;
    expandedSubs.has(key) ? expandedSubs.delete(key) : expandedSubs.add(key);
  }
  render();
}

export function filterDeviceConfig(el) {
  filterText = (el.value || '').toLowerCase();
  render();
}

export function toggleAllDeviceConfig(expand) {
  // The colon arg arrives as the STRING "false" (delegateActions dispatch),
  // which !expand would read as true.
  const on = expand === true || expand === 'true';
  if (!on) { expandedSections.clear(); expandedSubs.clear(); render(); return; }
  group().sections.forEach(s => {
    expandedSections.add(s.name);
    s.subs.forEach(x => expandedSubs.add(s.name + '|' + x.name));
  });
  render();
}

export async function pullFleetDeviceConfig() {
  if (!matrix || pulling) return;
  pulling = true;
  const line = (t) => { const el = document.getElementById('dc-pull-status'); if (el) el.textContent = t; };
  try {
    for (let i = 0; i < matrix.robots.length; i++) {
      const r = matrix.robots[i];
      line('Pulling ' + r.vehicle + '… (' + (i + 1) + ' of ' + matrix.robots.length + ')');
      const out = await send('POST', '/api/robots/device-config/pull', { vehicle: r.vehicle },
        { timeout: 60000, notice: false });
      line(out.ok ? (r.vehicle + ': ' + (out.body && out.body.params || '?') + ' params')
                  : (r.vehicle + ': ' + out.error));
      await new Promise(res => setTimeout(res, 200)); // the server keeps this gap too
    }
    line('Reloading matrix…');
    await loadDeviceConfig();
    line('Pull complete');
  } finally { pulling = false; }
}

// ── grouping and rollups ──────────────────────────────────────────────────

function group() {
  const secs = new Map(); // name -> {name, subs: Map(name -> {name, rows: []}), rows: []}
  (matrix.rows || []).forEach(r => {
    if (!secs.has(r.section)) secs.set(r.section, { name: r.section, subs: new Map(), rows: [] });
    const s = secs.get(r.section);
    if (!s.subs.has(r.subsection)) s.subs.set(r.subsection, { name: r.subsection, rows: [] });
    const sub = s.subs.get(r.subsection);
    sub.rows.push(r); s.rows.push(r);
  });
  return { sections: [...secs.values()].map(s => ({ ...s, subs: [...s.subs.values()] })) };
}

// rollup(rows, vehicle): 'red' | 'blue' | 'plain' — red beats blue beats
// plain in a collapsed cell, and the differing subfields ride
// along for the tooltip.
function rollup(rows, vehicle) {
  let red = [], blue = false;
  rows.forEach(r => {
    const c = (r.cells || {})[vehicle];
    if (!c) return;
    if (c.state === 'differs' || c.state === 'absent_differs') red.push(r.path);
    else if (c.state === 'calibration') blue = true;
  });
  return red.length ? { k: 'red', diff: red } : blue ? { k: 'blue', diff: [] } : { k: 'plain', diff: [] };
}

// ── rendering ─────────────────────────────────────────────────────────────

function render() {
  const el = root();
  if (!el || !matrix) return;
  const g = group();
  const robots = matrix.robots || [];
  const canEdit = el.dataset.canEdit === '1';

  // The toolbar and the .dc-scroll box are built once; a render replaces
  // only the table inside, so the filter box keeps its focus and caret and
  // the scroller its position (a rebuild would lose both mid-word).
  if (!document.getElementById('dc-scroll')) {
    // Toolbar order: buttons, legend, pull status, Pull fleet; the legend
    // and the status sit in the bar, not above the table.
    el.innerHTML = '<div class="dc-toolbar flex flex-between mb-1 flex-wrap gap-1">'
      + '<div class="flex gap-1 flex-wrap">'
      + '<input class="set-inp" id="dc-filter" placeholder="Filter params…" value="' + escapeHtml(filterText) + '" data-action-input="filterDeviceConfig" data-action="filterDeviceConfig">'
      + '<button type="button" class="btn btn-sm" data-action="toggleAllDeviceConfig:true">Expand all</button>'
      + '<button type="button" class="btn btn-sm" data-action="toggleAllDeviceConfig:false">Collapse all</button>'
      + '</div>'
      + '<div class="dc-legend">'
      + '<div><span class="dc-cell dc-red">red</span> = differs from fleet</div>'
      + '<div><span class="dc-cell dc-yellow">yellow</span> = no value from pull</div>'
      + '<div><span class="dc-cell dc-blue">light blue</span> = device-specific (calibration) value</div>'
      + '<div><span class="dc-cell">••••••••</span> = credential — compared, never stored or shown</div>'
      + '<div>click a section to expand / collapse</div>'
      + '</div>'
      + '<div class="text-muted text-sm" id="dc-pull-status"></div>'
      + (canEdit && matrix.can_pull
          ? '<button type="button" class="btn btn-sm btn-primary" data-action="pullFleetDeviceConfig">Pull fleet</button>'
          : '')
      + '</div>'
      + '<div class="dc-scroll" id="dc-scroll"></div>';
  }
  const head = '<table class="dc-table"><thead><tr>'
      + '<th class="dc-lead0">Section</th><th class="dc-lead1">Subsection</th><th class="dc-lead2">Parameter</th>'
      + robots.map(r => '<th class="dc-robot">' + escapeHtml(r.vehicle)
          + '<div class="dc-date">' + (r.has_pull ? mmddyy(r.pulled_at) : 'never') + '</div></th>').join('')
      + '</tr></thead><tbody>';

  let h = '';
  for (const s of g.sections) {
    const secOpen = expandedSections.has(s.name);
    const f = filterText ? s.rows.some(matchesFilter) : false;
    // section row (always visible)
    h += '<tr class="dc-sec' + (filterText && !f ? ' dc-hidden' : '') + '">'
      + '<td class="dc-lead0"><button type="button" class="dc-toggle" data-action="toggleDeviceConfigSection:' + escapeHtml(s.name) + '">' + (secOpen ? '▾' : '▸') + ' ' + escapeHtml(s.name) + '</button></td>'
      + '<td class="dc-lead1"></td><td class="dc-lead2">' + s.subs.length + ' subsections · ' + s.rows.length + ' rows</td>'
      + robots.map(r => { const u = rollup(s.rows, r.vehicle); return rollupCell(u); }).join('')
      + '</tr>';
    if (!secOpen && !f) continue;
    for (const sub of s.subs) {
      const key = s.name + '|' + sub.name;
      const subOpen = expandedSubs.has(key) || (filterText && sub.rows.some(matchesFilter));
      h += '<tr class="dc-sub">'
        + '<td class="dc-lead0"></td>'
        + '<td class="dc-lead1"><button type="button" class="dc-toggle" data-action="toggleDeviceConfigSection:' + escapeHtml(s.name + '|' + sub.name) + '">' + (subOpen ? '▾' : '▸') + ' ' + escapeHtml(sub.name) + '</button></td>'
        + '<td class="dc-lead2">' + sub.rows.length + ' rows</td>'
        + robots.map(r => { const u = rollup(sub.rows, r.vehicle); return rollupCell(u); }).join('')
        + '</tr>';
      if (!subOpen) continue;
      for (const row of sub.rows) {
        if (filterText && !matchesFilter(row)) continue;
        h += '<tr class="dc-leaf">'
          + '<td class="dc-lead0"></td><td class="dc-lead1"></td>'
          + '<td class="dc-lead2">' + escapeHtml(row.path) + '</td>'
          + robots.map(r => leafCell(row, r.vehicle)).join('')
          + '</tr>';
      }
    }
  }
  document.getElementById('dc-scroll').innerHTML = head + h + '</tbody></table>';
}

function matchesFilter(row) {
  return (row.section + ' ' + row.subsection + ' ' + row.path).toLowerCase().indexOf(filterText) >= 0;
}

function rollupCell(u) {
  const cls = u.k === 'red' ? 'dc-red' : u.k === 'blue' ? 'dc-blue' : '';
  const tip = u.k === 'red' ? ' title="differs under here: ' + escapeHtml(u.diff.slice(0, 10).join(', ')) + (u.diff.length > 10 ? '…' : '') + '"' : '';
  return '<td class="dc-cell ' + cls + '"' + tip + '>–</td>';
}

function leafCell(row, vehicle) {
  const c = (row.cells || {})[vehicle] || { state: 'missing' };
  let cls = '', text = '–', tip = [];
  switch (c.state) {
    case 'ok': text = c.value; break;
    case 'differs': cls = 'dc-red'; text = c.value; break;
    case 'calibration': cls = 'dc-blue'; text = c.value; break;
    case 'missing': cls = 'dc-yellow'; text = ''; break;
    case 'absent': text = '–'; break;
    case 'absent_differs': cls = 'dc-red'; text = '–'; break;
    default: text = c.value || '';
  }
  // Mask only VALUED credential cells: yellow stays yellow (no pull) and an
  // absent credential stays a dash — masking those would hide the state the
  // colours exist to show.
  if (row.credential && (c.state === 'ok' || c.state === 'differs' || c.state === 'calibration')) {
    text = '••••••••';
  }
  tip.push(row.credential
    ? 'credential — compared, never stored or shown; ' + (c.state === 'differs' ? 'differs from fleet' : c.state === 'ok' ? 'agrees with fleet' : c.state)
    : (c.value === '' && text === '–' ? 'absent' : c.value));
  if (row.type) tip.push(row.type + (row.unit ? ' ' + row.unit : '') + (row.range ? ' (' + row.range + ')' : ''));
  if (row.desc) tip.push(row.desc);
  tip.push(row.tie ? 'fleet is split — no fleet value' : fleetLine(row));
  return '<td class="dc-cell ' + cls + '" title="' + escapeHtml(tip.join(' · ')) + '">' + escapeHtml(text) + '</td>';
}

function fleetLine(row) {
  const parts = Object.entries(row.counts || {})
    .sort((a, b) => b[1] - a[1])
    .map(([v, n]) => v + ' ×' + n);
  return 'fleet: ' + (row.plurality || '(none)') + ' [' + parts.join(', ') + ']';
}

// mmddyy is m/d/yy, date only, on the plant's calendar: plantDate gives the
// bare date and the rest is string arithmetic, with no browser-calendar read.
// PIN: TestNoPageModuleReadsTheBrowserCalendar
function mmddyy(ts) {
  const [y, m, d] = plantDate(ts).split('-');
  if (!y) return '';
  return Number(m) + '/' + Number(d) + '/' + y.slice(2);
}

function renderError(msg) {
  const el = root();
  if (el) el.innerHTML = '<div class="text-muted">Device Config unavailable: ' + escapeHtml(msg || 'no answer') + '</div>';
}
