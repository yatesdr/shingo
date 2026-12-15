// running-dashboard.js — the Active Running Dashboard's page module. It
// fetches GET /api/running on a timer and redraws the wall: one card per
// line, the windows' counts and their time until the auto reorder fires, and
// the supermarket slots that feed them. The colors are the inventory page's:
// red past the trigger, amber close, green clear.

import { formatClock } from '/static/shared/clock.js';

const body = document.getElementById('rd-body');
const stamp = document.getElementById('rd-stamp');
const clockEl = document.getElementById('rd-clock');

const REFILL_MS = 30000;

function tick() {
  clockEl.textContent = formatClock(new Date().toISOString());
}

// dur renders seconds the way a wall reads it: hours and minutes.
function dur(seconds) {
  if (seconds == null) return '?';
  const m = Math.round(seconds / 60);
  if (m < 60) return m + ' min';
  return Math.floor(m / 60) + ' h ' + (m % 60) + ' min';
}

function stateClass(state, due) {
  if (due) return 'rd-due';
  return state === 'red' ? 'rd-due' : state === 'amber' ? 'rd-soon' : 'rd-ok';
}

// windowRow renders one line window: the count, the reorder point, the time
// until the reorder fires, and what is already on the way.
function windowRow(w) {
  const due = w.until_reorder_seconds != null && w.until_reorder_seconds <= 0;
  const count = w.in_bin != null ? w.in_bin : '—';
  const until = w.until_reorder_seconds == null ? '?'
    : due ? 'REORDER NOW' : dur(w.until_reorder_seconds);
  const cls = due ? 'rd-due' : w.state === 'amber' ? 'rd-soon' : 'rd-ok';
  return '<tr>'
    + '<td class="rd-part">' + w.node + '</td>'
    + '<td>' + w.payload + '</td>'
    + '<td class="rd-num">' + count + '</td>'
    + '<td class="rd-num">' + w.reorder_point + '</td>'
    + '<td class="rd-num ' + cls + '">' + until + '</td>'
    + '<td class="rd-num">' + (w.coming > 0 ? w.coming : '—') + '</td>'
    + '</tr>';
}

// slotRow renders one supermarket pick face: the in-loop count against the
// slot's UOP threshold, and the refill already coming.
function slotRow(s) {
  const count = s.in_loop != null ? s.in_loop : '—';
  const cls = s.state === 'red' ? 'rd-due' : s.state === 'amber' ? 'rd-soon' : 'rd-ok';
  return '<tr>'
    + '<td class="rd-part">' + s.node + '</td>'
    + '<td>' + s.payload + '</td>'
    + '<td class="rd-num ' + cls + '">' + count + '</td>'
    + '<td class="rd-num">' + s.threshold + '</td>'
    + '<td class="rd-num">' + (s.coming > 0 ? s.coming : '—') + '</td>'
    + '</tr>';
}

function render(v) {
  let html = '';
  for (const g of v.groups || []) {
    html += '<div class="rd-line"><h2>' + g.name + '</h2>';
    html += '<div class="rd-card"><table class="rd-table">'
      + '<thead><tr><th>Window</th><th>Part</th><th>Count</th><th>Reorder at</th>'
      + '<th>Until reorder</th><th>On the way</th></tr></thead><tbody>';
    html += (g.windows || []).map(windowRow).join('');
    html += '</tbody></table></div>';
    if ((g.slots || []).length) {
      html += '<div class="rd-card"><table class="rd-table">'
        + '<thead><tr><th>Pick face</th><th>Part</th><th>In loop</th><th>UOP threshold</th>'
        + '<th>Refill coming</th></tr></thead><tbody>';
      html += g.slots.map(slotRow).join('');
      html += '</tbody></table></div>';
    }
    html += '</div>';
  }
  if (!(v.groups || []).length) {
    html = '<p class="rd-empty">No line is running right now.</p>';
  }
  body.innerHTML = html;
  stamp.textContent = 'as of ' + (v.generated_at ? formatClock(v.generated_at) : '');
}

async function load() {
  try {
    // As a wall display instance the page reads its own resolved rows (the
    // instance's config applied - hidden lines dropped, renames in); standalone
    // (the plain /running URL) it reads the unfiltered loop.
    const dashId = document.body.getAttribute('data-dashboard-id');
    const url = dashId ? '/api/dashboards/' + encodeURIComponent(dashId) + '/running' : '/api/running';
    const res = await fetch(url, { signal: AbortSignal.timeout(20000) });
    if (!res.ok) throw new Error(res.status);
    render(await res.json());
  } catch (err) {
    body.innerHTML = '<p class="rd-empty">The dashboard could not be read — retrying.</p>';
  }
}

tick();
setInterval(tick, 1000);
load();
setInterval(load, REFILL_MS);
