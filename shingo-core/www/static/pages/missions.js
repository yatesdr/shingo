// Mission Telemetry (/missions) — the analytical DRILL page: filter bar, cells,
// parts, breakdowns, Failure Pareto, and the mission table and CSV; the hero
// KPIs, Trends and Live ops are the Overview's (the snapshot page). A global
// filter store (Since/Until, station/robot, state) drives the data sections.

import { toast } from '/static/shared/notice.js';
import { apiGet } from '/static/app.js';
import { debounce, el, escapeHtml } from '/static/shared/dom.js';
import { formatDuration, formatTime, installLiveDurations, timeAgo } from '/static/shared/clock.js';
import { createStore } from '/static/shared/list.js';
import { onSSE } from '/static/shared/bus.js';
import { CellTile, updateCellTile, pulseCellDot } from '/static/components/CellTile.js';
import { openCellDrill } from '/static/components/CellDrill.js';
import { makeChart, chartColors, installChartThemeHook } from '/static/components/charts.js';

const filters = createStore({ since: '', until: '', station: '', robot: '', state: '' });

let offset = 0;
const LIMIT = 50;
let lastMissions = []; // for CSV export

// stationNames maps station uid → operator label, refreshed with each list
// response. The rows keep the opaque station_uid (what the filter sends as
// ?station_id=, what the CSV writes and the drill-down queries by); the drawn
// text alone becomes the label, so a rename shows on the next refresh with
// nothing stored changed. A station with no registry row (core-operator,
// core-direct, core-test, '*') is absent from the map and renders as itself.
let stationNames = {};
function stationLabel(id) {
    if (!id) return '-';
    return stationNames[id] || id;
}
// ─── list ───────────────────────────────────────────────────────────────
function refreshList(state) {
    const qs = filterQS(state, { limit: LIMIT, offset });
    apiGet('/api/missions?' + qs).then((data) => {
        const tbody = document.getElementById('mission-list');
        if (!tbody) return;
        lastMissions = (data && data.missions) || [];
        stationNames = (data && data.station_names) || {};
        tbody.innerHTML = '';
        for (const m of lastMissions) {
            const tr = el('tr', { className: 'mission-row', dataset: { orderId: m.order_id }, title: 'Click to view mission details for order ' + m.order_id });
            // State is the ORDER's status, in the protocol vocabulary the server
            // sends (badge-<status> resolves against shared/status-classes.css).
            // An order still in flight has no completion and no summary
            // duration yet: its duration ticks from creation, and its Completed
            // cell is left empty (not applicable), not dashed.
            tr.innerHTML =
                '<td>' + m.order_id + '</td>' +
                '<td>' + escapeHtml(m.robot_id || '-') + '</td>' +
                '<td>' + escapeHtml(stationLabel(m.station_uid || m.requested_by)) + '</td>' +
                '<td>' + escapeHtml(m.source_node || '—') + ' &rarr; ' + escapeHtml(m.delivery_node || '—') + '</td>' +
                '<td><span class="badge badge-' + escapeHtml(m.status) + '"' +
                    (m.terminal_state ? ' title="fleet reported: ' + escapeHtml(m.terminal_state) + '"' : '') + '>' +
                    escapeHtml(m.status) + '</span></td>' +
                (m.in_flight
                    ? '<td class="tnum" title="in flight since ' + escapeHtml(formatTime(m.core_created)) + '"><span data-since="' + escapeHtml(m.core_created) + '">' + formatDuration(0) + '</span> so far</td>' +
                      '<td title="in flight"></td>'
                    : '<td class="tnum" title="' + (m.duration_ms ? m.duration_ms + 'ms' : '') + '">' + formatDuration(m.duration_ms) + '</td>' +
                      '<td title="' + escapeHtml(formatAbsTime(m.core_completed)) + '">' + timeAgo(m.core_completed) + '</td>');
            tbody.appendChild(tr);
        }
        installLiveDurations(tbody);
        if (!lastMissions.length) tbody.innerHTML = '<tr><td colspan="7" style="text-align:center;color:var(--text-muted)">No missions found</td></tr>';
        renderPagination((data && data.total) || 0, offset, LIMIT);
    });
}

function renderPagination(total, off, limit) {
    const elp = document.getElementById('pagination');
    if (!elp) return;
    if (total <= limit) { elp.innerHTML = ''; return; }
    const page = Math.floor(off / limit) + 1;
    const pages = Math.ceil(total / limit);
    let html = '<span style="color:var(--text-muted)">' + total + ' total</span>';
    if (page > 1) html += ' <button class="btn btn-sm" data-page="' + (off - limit) + '">Prev</button>';
    html += ' <span>Page ' + page + '/' + pages + '</span>';
    if (page < pages) html += ' <button class="btn btn-sm" data-page="' + (off + limit) + '">Next</button>';
    elp.innerHTML = html;
    elp.querySelectorAll('button[data-page]').forEach((b) => b.addEventListener('click', () => { offset = parseInt(b.dataset.page, 10); refreshList(filters.get()); }));
}

function exportCSV() {
    if (!lastMissions.length) { toast('No missions to export', 'info'); return; }
    const cols = ['order_id', 'robot_id', 'station_id', 'source_node', 'delivery_node', 'status', 'terminal_state', 'duration_ms', 'core_completed'];
    const lines = [cols.join(',')];
    // The CSV keeps its station_id header; the value is the row's requester: its
    // station_uid, or the Core actor in requested_by.
    const cell = (m, c) => (c === 'station_id' ? (m.station_uid || m.requested_by) : m[c]);
    for (const m of lastMissions) lines.push(cols.map((c) => csvCell(cell(m, c))).join(','));
    const blob = new Blob([lines.join('\n')], { type: 'text/csv' });
    const url = URL.createObjectURL(blob);
    const a = el('a', { href: url, download: 'missions.csv' });
    document.body.appendChild(a); a.click(); a.remove();
    URL.revokeObjectURL(url);
}

// ─── filter wiring ────────────────────────────────────────────────────────
function setState(s) {
    document.querySelectorAll('.state-btn').forEach((b) => b.classList.toggle('is-active', b.dataset.state === s));
    filters.set({ state: s });
}

// ─── Dwell (per-state, p50/p95) ─────────────────────────────────────────────
// GET /api/missions/dwell says where the time went: one created→terminal
// number cannot tell a mission that spent eight of nine minutes queued behind
// material from one that spent them driving. It reads order_history, not
// mission_telemetry, which many terminal orders have no row in. The count
// shows beside every percentile: a p95 over four samples is noise, and a
// reader needs to see that without going and checking.
const DWELL_LABELS = {
    time_to_dispatch: 'To dispatch',
    transit: 'Transit',
    staged_release: 'Staged → resume',
    staged_delivery: 'Staged → delivered',
    operator_fill: 'Operator fill',
};

// A percentile computed from very few samples is reported, but marked, rather
// than hidden — hiding it would leave a gap a reader fills with a guess.
const DWELL_THIN_SAMPLE = 5;

// The dwell and fault endpoints report seconds; the one duration formatter
// (shared/clock.js formatDuration) takes milliseconds.
function fromSeconds(s) {
    return s === null || s === undefined ? s : s * 1000;
}

function refreshDwell(state) {
    const host = document.getElementById('m-dwell-row');
    if (!host) return;
    apiGet('/api/missions/dwell?' + filterQS(state, {})).then((data) => {
        const rows = (data && data.rows) || [];
        if (!rows.length) {
            host.innerHTML = '<span class="text-muted-sm">No transitions in this window</span>';
            return;
        }
        host.innerHTML = rows.map((r) => {
            const label = DWELL_LABELS[r.key] || r.key;
            // No samples is not zero seconds. Say so rather than printing 0s,
            // which reads as "instant".
            if (!r.count) {
                return '<div class="dwell-cell dwell-empty" title="' + r.from + ' → ' + r.to + '">'
                    + '<span class="dwell-label">' + label + '</span>'
                    + '<span class="dwell-val">no data</span>'
                    + '<span class="dwell-count">0 samples</span>'
                    + '</div>';
            }
            const thin = r.count < DWELL_THIN_SAMPLE ? ' dwell-thin' : '';
            return '<div class="dwell-cell' + thin + '" title="' + r.from + ' → ' + r.to
                + (thin ? ' — only ' + r.count + ' samples, read with care' : '') + '">'
                + '<span class="dwell-label">' + label + '</span>'
                + '<span class="dwell-val">' + formatDuration(fromSeconds(r.p50_seconds))
                + ' <span class="dwell-sep">/</span> ' + formatDuration(fromSeconds(r.p95_seconds)) + '</span>'
                + '<span class="dwell-count">' + r.count + ' sample' + (r.count === 1 ? '' : 's') + '</span>'
                + '</div>';
        }).join('');
    }).catch(() => {
        host.innerHTML = '<span class="text-muted-sm">Dwell unavailable</span>';
    });
}

// ─── Faults ─────────────────────────────────────────────────────────────────
//
// A faulted order is two populations wearing one badge: a 20-second replan and
// a stall that needs somebody. The split by the server's threshold is the point
// of this card: the totals alone hide the few faults that matter. No chart:
// under ten categories the page's rule is a table.

const FAULT_OUTCOME_LABELS = {
    in_transit: 'Recovered',
    cancelled: 'Cancelled',
    failed: 'Gave up',
    delivered: 'Delivered anyway',
    '': 'Still faulted',
};

function refreshFaults(state) {
    const host = document.getElementById('m-faults-row');
    if (!host) return;
    apiGet('/api/missions/faults?' + filterQS(state, {})).then((data) => {
        const s = (data && data.stats) || {};
        const outcomes = s.outcomes || [];
        const perDay = s.per_day || [];

        // The window travels with every per-day figure: a count is exact of a
        // stated window (docs/ui-style-guide/06-data-visualization.md). The rate
        // is the total over per_day's length, every plant day of the window
        // through today, a day without a fault included.
        const note = document.getElementById('m-faults-note');
        if (note) {
            const parts = [];
            if (s.notice_after_seconds) parts.push('a fault under ' + s.notice_after_seconds + 's is a replan');
            if (data && data.since && data.until) parts.push('window ' + formatTime(data.since) + ' – ' + formatTime(data.until));
            note.textContent = parts.join(' · ');
        }

        // An empty window collapses to the one sentence, not three tables each
        // saying "no missions" under it.
        const tables = document.getElementById('m-faults-tables');
        if (tables) tables.style.display = outcomes.length ? '' : 'none'; // .grid's display beats [hidden]
        if (!outcomes.length) {
            host.innerHTML = '<span class="text-muted-sm">No faults in this window</span>';
            return;
        }

        // Replanning vs notice, summed across the days. The distinction the
        // card exists for, so it leads.
        let replan = 0, notice = 0;
        perDay.forEach((d) => { replan += d.replanning; notice += d.notice; });
        const days = perDay.length || 1;
        const over = ' total · ' + days + (days === 1 ? ' day' : ' days');

        const cells = [
            faultCell('Replanning', replan ? perDay1(replan, days) + ' / day' : 'no data',
                replan + over, !replan),
            faultCell('Faults', notice ? perDay1(notice, days) + ' / day' : 'no data',
                notice + over, !notice),
        ].concat(outcomes.map((o) => faultCell(
            FAULT_OUTCOME_LABELS[o.status] || o.status,
            formatDuration(fromSeconds(o.p50_seconds)) + ' / ' + formatDuration(fromSeconds(o.p95_seconds)),
            o.count + (o.count === 1 ? ' order' : ' orders'),
            !o.count)));

        host.innerHTML = cells.join('');
        renderFaultTables(s);
    }).catch(() => {
        host.innerHTML = '<span class="text-muted-sm">Faults unavailable</span>';
    });
}

// One decimal, because a per-day rate under ten is the common case and whole
// numbers would round a 0.8/day stall problem to 1 or to nothing.
function perDay1(total, days) {
    return (total / days).toFixed(1);
}

// Same shape as the dwell cells, including the em-dash rule: no data is said,
// not printed as a zero.
function faultCell(label, value, count, empty) {
    return '<div class="dwell-cell' + (empty ? ' dwell-empty' : '') + '">'
        + '<span class="dwell-label">' + escapeHtml(label) + '</span>'
        + '<span class="dwell-val">' + escapeHtml(empty ? '—' : value) + '</span>'
        + '<span class="dwell-count">' + escapeHtml(count) + '</span>'
        + '</div>';
}

function renderFaultTables(s) {
    const cols = (head) => [
        { head: head, value: (r) => r.label ? r.key + ' — ' + r.label : r.key },
        { head: 'Faults', num: true, value: (r) => r.count },
        { head: 'Over threshold', num: true, title: 'Faults that lasted past the notice threshold',
          value: (r) => r.notice_hits },
        { head: 'p50', num: true, value: (r) => formatDuration(fromSeconds(r.p50_seconds)) },
    ];
    breakdownTable(document.getElementById('m-faults-robot'), s.by_robot, { columns: cols('Robot') });
    breakdownTable(document.getElementById('m-faults-node'), s.by_node, { columns: cols('Node') });
    breakdownTable(document.getElementById('m-faults-reason'), s.by_reason, { columns: cols('Fleet reason') });
}

let paretoChart = null;

function refresh(state) {
    offset = 0;
    refreshDwell(state);
    refreshFaults(state);
    refreshBreakdowns(state);
    refreshFailures(state);
    refreshList(state);
}

// ─── cells (production rhythm) ───────────────────────────────────────────────
// Filter-independent live state: load the catalog cells, paint each tile's
// current state, then pulse on cell-heartbeat SSE. A burst of ticks schedules
// one debounced state refresh per cell (colors/cycle), not one per fire.
const cellTiles = new Map(); // cell_id -> tile node
let cellList = [];
const cellStateTimers = {};

function refreshCells() {
    apiGet('/api/cells').then((list) => {
        cellList = list || [];
        const grid = document.getElementById('m-cells-grid');
        const note = document.getElementById('m-cells-note');
        if (!grid) return;
        grid.innerHTML = '';
        cellTiles.clear();
        if (!cellList.length) {
            grid.innerHTML = '<div class="dash-empty">No cells reported yet. They appear once an edge registers.</div>';
            if (note) note.textContent = '';
            return;
        }
        if (note) note.textContent = cellList.length + (cellList.length === 1 ? ' cell' : ' cells');
        cellList.forEach((c) => {
            const tile = CellTile(c);
            tile.addEventListener('click', () => openCellDrill(c.cell_id));
            tile.addEventListener('keydown', (e) => {
                if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); openCellDrill(c.cell_id); }
            });
            cellTiles.set(c.cell_id, tile);
            grid.appendChild(tile);
            refreshCellState(c.cell_id);
        });
    }).catch(() => {});
}

function refreshCellState(cellID) {
    apiGet('/api/cells/' + encodeURIComponent(cellID) + '/state')
        .then((state) => { const t = cellTiles.get(cellID); if (t) updateCellTile(t, state); })
        .catch(() => {});
}

function scheduleCellState(cellID) {
    if (cellStateTimers[cellID]) return;
    cellStateTimers[cellID] = setTimeout(() => {
        delete cellStateTimers[cellID];
        refreshCellState(cellID);
    }, 2000);
}

function onCellHeartbeat(data) {
    if (!data) return;
    const pid = Number(data.process_id);
    cellList.forEach((c) => {
        if (c.station !== data.station) return;
        const mine = c.primary_process_id === pid || (c.sub_process_ids || []).indexOf(pid) >= 0;
        if (!mine) return;
        const tile = cellTiles.get(c.cell_id);
        if (tile) { pulseCellDot(tile, pid); scheduleCellState(c.cell_id); }
    });
}

// updateSysPills draws the sys-health pills (fleet, messaging, database) on the
// filter bar, from the system-status SSE.
function updateSysPills(data) {
    const el2 = document.getElementById('m-sys-pills');
    if (!el2) return;
    const cur = el2.__sys || (el2.__sys = {});
    if (data && typeof data === 'object') Object.assign(cur, data);
    const dot = (k) => '<span class="health ' + (cur[k] === 'connected' ? 'health-ok' : cur[k] === 'disconnected' ? 'health-fail' : '') + '"></span>' + k;
    el2.innerHTML = dot('fleet') + ' &nbsp; ' + dot('messaging') + ' &nbsp; ' + dot('database');
}

// ─── failure Pareto ─────────────────────────────────────────────────────────
function refreshFailures(state) {
    apiGet('/api/missions/failures?' + filterQS(state, {}))
        .then((d) => renderPareto((d && d.reasons) || []))
        .catch(() => {
            // A dead endpoint says so, worded apart from renderPareto's empty
            // state, so a 500 does not read as "No failures".
            const box = document.querySelector('#m-failures .chart-box');
            if (!box) return;
            if (paretoChart) { try { paretoChart.destroy(); } catch (_) {} paretoChart = null; }
            box.innerHTML = '<div class="dash-empty">Failure data unavailable.</div>';
        });
}

function renderPareto(reasons) {
    const box = document.querySelector('#m-failures .chart-box');
    if (!box) return;
    if (paretoChart) { try { paretoChart.destroy(); } catch (_) {} paretoChart = null; }
    // The empty state collapses to its sentence rather than holding the
    // chart's 240px of blank space.
    if (!reasons.length) { box.style.height = 'auto'; box.innerHTML = '<div class="dash-empty">No failures in this window.</div>'; return; }
    box.style.height = '240px';
    if (!box.querySelector('canvas')) box.innerHTML = '<canvas></canvas>';
    const canvas = box.querySelector('canvas');
    const c = chartColors();
    const labels = reasons.map((r) => r.reason);
    const counts = reasons.map((r) => r.count);
    const total = counts.reduce((a, b) => a + b, 0) || 1;
    let cum = 0;
    const cumPct = counts.map((n) => { cum += n; return Math.round(cum / total * 1000) / 10; });
    // Real robot and hardware faults (the actionable ones, from
    // robot_alarms_json) render in danger red; orchestration noise (the fleet's
    // 60011 "Vendor error", timeouts, manifest) is muted, so a wall of 60011
    // does not hide a battery or motor fault.
    const ROBOT_FAULTS = new Set(['Emergency stop', 'Motor fault', 'Battery', 'Hardware fault', 'Comms', 'Path planning', 'Robot blocked']);
    const barColors = labels.map((l) => (ROBOT_FAULTS.has(l) ? c.danger : c.info));
    paretoChart = makeChart(canvas, {
        type: 'bar',
        data: {
            labels,
            datasets: [
                { type: 'bar', label: 'Count', data: counts, backgroundColor: barColors, yAxisID: 'y', order: 2 },
                { type: 'line', label: 'Cumulative %', data: cumPct, borderColor: c.warning, backgroundColor: c.warning, yAxisID: 'y1', pointRadius: 2, order: 1 },
            ],
        },
        options: {
            scales: {
                y: { min: 0, ticks: { precision: 0 } },
                y1: { position: 'right', min: 0, max: 100, grid: { drawOnChartArea: false }, ticks: { callback: (v) => v + '%' } },
            },
            plugins: {
                legend: { display: true, labels: { color: c.text, boxWidth: 12 } },
                tooltip: { callbacks: { afterBody: (items) => { const r = reasons[items[0].dataIndex]; return (r && r.sample_order_ids && r.sample_order_ids.length) ? 'Orders: ' + r.sample_order_ids.join(', ') : ''; } } },
            },
        },
    });
    // Clicking a bar filters the list to failures.
    canvas.onclick = () => setState('FAILED');
}
// refreshAll reads everything. The cells are filter-independent (live via
// cell-heartbeat), so a filter change does not re-read them; opening the page
// and the refresh button do.
function refreshAll(state) { refresh(state); refreshCells(); }
const onFilterChange = debounce(refresh, 150);

// The breakdowns are TABLES with an INDEXED per-robot figure (fmtIndex): each
// mission's duration over its route's median, a MEDIAN OF RATIOS per robot,
// 1.0x being its routes' normal time. RDS assigns the routes, so a per-robot
// mean would measure which routes the robot drew. A table, because the panel
// holds three numbers (volume, duration, index) and a bar holds one.
//
//   - no route cleared min_route_samples → the Index column is dropped, with
//     a note: an empty column reads as a claim about the robots;
//   - an index over fewer than min_robot_samples missions → greyed AND its
//     sample count printed (greying alone is colour-only signalling);
//   - a robot on no qualifying route → route_index is null and the cell is an
//     em dash with a title, not 0.0x, which reads as infinitely fast.
//
// "Avg mission", not "cycle time": mission_telemetry.duration_ms is a transport
// duration, and a cycle time is a cell's, not a robot's.
function fmtIndex(x) {
    // One decimal (docs/ui-style-guide/06-data-visualization.md). Two would assert a
    // precision a median of a few dozen heavy-tailed ratios cannot support.
    return x.toFixed(1) + '×';
}

function breakdownTable(container, rows, opts) {
    if (!container) return;
    if (!rows || !rows.length) {
        container.innerHTML = '<div class="dash-empty">No missions in this window.</div>';
        return;
    }
    // opts.columns generalises this table for callers whose rows are not
    // missions (the Faults card). Without it the mission-specific columns below
    // apply, unchanged.
    if (opts.columns) {
        const cHead = '<thead><tr>' + opts.columns.map((c) =>
            '<th' + (c.num ? ' class="col-num"' : '') + (c.title ? ' title="' + escapeHtml(c.title) + '"' : '')
            + '>' + escapeHtml(c.head) + '</th>').join('') + '</tr></thead>';
        // The first column is the label, cut to one line (.cell-clip); the
        // whole of it is the cell's title.
        const cBody = rows.map((r) => '<tr>' + opts.columns.map((c, i) => {
            const v = c.value(r);
            return '<td class="' + (c.num ? 'col-num tnum' : '') + '" title="' + escapeHtml(String(v)) + '">'
                + (i === 0 ? '<div class="cell-clip">' + escapeHtml(v) + '</div>' : escapeHtml(v)) + '</td>';
        }).join('') + '</tr>').join('');
        container.innerHTML = (opts.note ? '<p class="u3-note">' + escapeHtml(opts.note) + '</p>' : '')
            + '<table class="u3-tbl">' + cHead + '<tbody>' + cBody + '</tbody></table>';
        return;
    }

    const showIndex = !!opts.showIndex;
    const minRobot = opts.minRobotSamples || 0;

    const head = '<thead><tr>'
        + '<th>' + opts.labelHead + '</th>'
        + '<th class="col-num">Missions</th>'
        + '<th class="col-num" title="Average of mission_telemetry.duration_ms — a TRANSPORT duration, not a cell cycle time">Avg mission</th>'
        + (showIndex ? '<th class="col-num" title="Median over this robot’s missions of (duration ÷ that route’s median duration). 1.0× means the robot runs its routes in the time those routes normally take.">Route index</th>' : '')
        + '</tr></thead>';

    const body = rows.map((r) => {
        const label = String(opts.label(r));
        let idxCell = '';
        if (showIndex) {
            if (r.route_index === null || r.route_index === undefined) {
                idxCell = '<td class="col-num u3-nodata" title="This robot ran no missions on a route with enough samples to be a denominator, so it has no index. Not the same as a fast one.">&mdash;</td>';
            } else {
                const thin = r.index_samples < minRobot;
                idxCell = '<td class="col-num' + (thin ? ' u3-thin' : '') + '"'
                    + (thin ? ' title="Indexed over ' + r.index_samples + ' missions, below the ' + minRobot + ' this surface needs before the figure is stable."' : '')
                    + '>' + fmtIndex(r.route_index)
                    + (thin ? ' <span class="u3-n">n=' + r.index_samples + '</span>' : '')
                    + '</td>';
            }
        }
        return '<tr' + (opts.onClick ? ' class="u3-row" data-label="' + escapeHtml(label) + '"' : '') + '>'
            + '<td title="' + escapeHtml(label) + '"><div class="cell-clip">' + escapeHtml(label) + '</div></td>'
            + '<td class="col-num tnum">' + r.count + '</td>'
            + '<td class="col-num tnum">' + escapeHtml(formatDuration(r.avg_duration_ms)) + '</td>'
            + idxCell
            + '</tr>';
    }).join('');

    container.innerHTML = (opts.note ? '<p class="u3-note">' + escapeHtml(opts.note) + '</p>' : '')
        + '<table class="u3-tbl">' + head + '<tbody>' + body + '</tbody></table>';

    if (opts.onClick) {
        container.querySelectorAll('.u3-row').forEach((tr) => {
            tr.addEventListener('click', () => opts.onClick(tr.dataset.label));
        });
    }
}


// refreshBreakdowns draws the top robots and routes. Robot rows are clickable
// (they add the robot to the global filter); route is not a filter facet, so
// route rows are informational.
function refreshBreakdowns(state) {
    const base = filterQS(state, {});
    apiGet('/api/missions/breakdown?by=robot&' + base).then((d) => {
        const rows = (d && d.rows) || [];
        // index_available is the server's answer to "did ANY route qualify".
        // Defaulting it to true here would drop the distinction the endpoint was
        // extended to carry; defaulting to false would hide a live column on an
        // older server. Read it, and treat a missing field as "no index" — an
        // absent answer is not a positive finding.
        const showIndex = !!(d && d.index_available);
        const minRoute = (d && d.min_route_samples) || 0;
        breakdownTable(document.getElementById('m-bd-robot'), rows, {
            labelHead: 'Robot',
            label: (r) => r.label,
            showIndex,
            minRobotSamples: (d && d.min_robot_samples) || 0,
            note: showIndex
                ? ''
                : 'Route index not shown: no route in this window has the '
                  + minRoute + ' missions needed for its median to be a denominator. '
                  + 'Widen the window rather than reading the durations as a robot comparison — '
                  + 'the routes differ more than the robots do.',
            onClick: (label) => {
                filters.set({ robot: label });
                const sel = document.getElementById('m-robot');
                if (sel) sel.value = label;
            },
        });
    }).catch(() => {});
    apiGet('/api/missions/breakdown?by=route&' + base).then((d) => {
        breakdownTable(document.getElementById('m-bd-route'), (d && d.rows) || [], {
            labelHead: 'Route',
            label: (r) => r.label,
            showIndex: false,
        });
    }).catch(() => {});
}

function initFilterBar() {
    const since = document.getElementById('m-since');
    const until = document.getElementById('m-until');
    if (since) since.addEventListener('change', () => filters.set({ since: since.value }));
    if (until) until.addEventListener('change', () => filters.set({ until: until.value }));
    const station = document.getElementById('m-station');
    if (station) station.addEventListener('change', () => filters.set({ station: station.value }));
    const robot = document.getElementById('m-robot');
    if (robot) robot.addEventListener('change', () => filters.set({ robot: robot.value }));
    const refresh = document.getElementById('m-refresh');
    if (refresh) refresh.addEventListener('click', () => refreshAll(filters.get()));
    document.querySelectorAll('.state-btn').forEach((btn) => btn.addEventListener('click', () => setState(btn.dataset.state)));
    const csv = document.getElementById('m-csv');
    if (csv) csv.addEventListener('click', exportCSV);
    const tbody = document.getElementById('mission-list');
    if (tbody) tbody.addEventListener('click', (e) => {
        const tr = e.target.closest('tr.mission-row');
        if (tr && tr.dataset.orderId) window.location.href = '/missions/' + tr.dataset.orderId;
    });
}

// addOptions fills a <select> by element id: the option's value is the id the
// filter submits, its text what a person reads (for stations they differ).
// overview.js has its own: ES modules share no scope, and a call to a name
// the module does not declare throws (the repolint's js-undeclared rule
// catches one).
function addOptions(selID, list, pick, pickLabel) {
    const sel = document.getElementById(selID);
    if (!sel) return;
    const seen = new Set();
    for (const item of list) {
        const id = pick(item);
        if (!id || seen.has(id)) continue;
        seen.add(id);
        const opt = document.createElement('option');
        opt.value = id;
        opt.textContent = pickLabel ? pickLabel(item) : id;
        sel.appendChild(opt);
    }
}

async function loadFilterOptions() {
    try {
        const stations = await apiGet('/api/stations');
        addOptions('m-station', Array.isArray(stations) ? stations : (stations && stations.stations) || [],
            (s) => (typeof s === 'string' ? s : (s.id || s.station_id || s.name)),
            (s) => (typeof s === 'string' ? s : (s.label || s.id || s.station_id || s.name)));
    } catch (e) { /* non-fatal */ }
    try {
        const robots = await apiGet('/api/robots');
        addOptions('m-robot', Array.isArray(robots) ? robots : (robots && robots.robots) || [], (r) => (typeof r === 'string' ? r : (r.vehicle_id || r.VehicleID || r.id)));
    } catch (e) { /* non-fatal */ }
}

// ─── boot ───────────────────────────────────────────────────────────────
function init() {
    installChartThemeHook(); // for the Failure Pareto chart
    initFilterBar();
    loadFilterOptions();
    updateSysPills(null);
    filters.subscribe(onFilterChange);

    // Drill page: no live KPI or list refresh; the connection pill, the
    // sys-health pills and the cell-heartbeat stay live.
    onSSE('connected', () => { const p = document.getElementById('m-live'); if (p) { p.classList.add('is-live'); p.innerHTML = '&#9679; live'; } });
    onSSE('system-status', (data) => updateSysPills(data));
    onSSE('cell-heartbeat', onCellHeartbeat);

    refreshAll(filters.get());
}
if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', init);
else init();

// ─── helpers ──────────────────────────────────────────────────────────────
function filterQS(state, extra) {
    const p = new URLSearchParams();
    if (state.since) p.set('since', state.since);
    if (state.until) p.set('until', state.until);
    if (state.station) p.set('station_id', state.station);
    if (state.robot) p.set('robot_id', state.robot);
    if (state.state) p.set('state', state.state);
    for (const k in extra) p.set(k, extra[k]);
    return p.toString();
}

function formatAbsTime(ts) { return ts ? formatTime(ts) : ''; }
function csvCell(v) { if (v === null || v === undefined) return ''; const s = String(v); return /[",\n]/.test(s) ? '"' + s.replace(/"/g, '""') + '"' : s; }
