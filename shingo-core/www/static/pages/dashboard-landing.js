// dashboard-landing.js — the "/" Dashboard page and the wall-display hub: every
// wall display is seen, made and opened here (/wall-displays and /dashboards
// redirect here). The nav label is "Dashboard": the page is the plant dashboard
// and the place wall displays are managed; the API and the stored entity are
// `dashboard`. It also wires "Re-sync edges" (ask the Edges to re-send their
// catalog). The create/edit modal is a kind picker and station-scope
// checkboxes; Edit and Delete render when signed in, read off the auth-gated
// "+ New" button the template emits.

import { installLiveDurations } from '/static/shared/clock.js';
import { onSSE } from '/static/shared/bus.js';
import { el } from '/static/shared/dom.js';
import { confirm as uiConfirm } from '/static/shared/layer.js';
import { toast } from '/static/shared/notice.js';
import { apiDelete, apiGet, apiPost, apiPut } from '/static/app.js';

// Known kinds. A kind needs a renderer template + dashboard.js branch to display.
const KINDS = [
    { value: 'heartbeat', label: 'Heartbeat' },
    { value: 'task-board', label: 'Flight Board' },
    { value: 'robot-map', label: 'Robot Map' },
    { value: 'node-report', label: 'Node Report' },
    { value: 'active-running', label: 'Active Running Dashboard' },
];
const kindLabel = (k) => (KINDS.find((x) => x.value === k) || {}).label || k;

const canEdit = !!document.getElementById('dash-new');
let dashboards = [];

// ── Re-sync edges button ────────────────────────────────────────────────────
const resync = document.getElementById('resync-edges');
if (resync) {
    resync.addEventListener('click', () => {
        resync.disabled = true;
        apiPost('/api/edges/reregister', {})
            .then(() => toast('Re-sync requested — edges will re-send their catalog', 'success'))
            .catch((e) => toast('Re-sync failed: ' + (e && e.message ? e.message : e), 'error'))
            .finally(() => setTimeout(() => { resync.disabled = false; }, 1500));
    });
}

// Station id -> operator label. Loaded once for the card scope lines; the modal
// picker fetches its own copy because it needs the full option list anyway.
// Purely cosmetic, so a failed load degrades to showing ids.
const stationLabels = {};
function stationLabel(id) { return stationLabels[id] || id; }

function loadStationLabels() {
    return apiGet('/api/stations')
        .then((list) => {
            (list || []).forEach((s) => {
                if (s && typeof s === 'object' && s.id) stationLabels[s.id] = s.label || s.id;
            });
        })
        .catch(() => { /* labels are cosmetic; ids still render */ });
}

// ── Hub: dashboard cards ─────────────────────────────────────────────────────
function load() {
    loadStationLabels()
        .then(() => apiGet('/api/dashboards'))
        .then((list) => { dashboards = list || []; render(); })
        .catch((e) => toast('Load dashboards failed: ' + e, 'error'));
}

function render() {
    const grid = document.getElementById('dash-cards');
    if (!grid) return;
    grid.innerHTML = '';

    // Overview is a built-in analytical view, not a stored dashboard — surface it
    // here so the hub is the one place for "all dashboards".
    grid.appendChild(card({
        name: 'Overview', kindText: 'Built-in', meta: 'Plant-wide mission analytics',
        open: '/overview', fullscreen: null, edit: null,
    }));

    if (!dashboards.length) {
        grid.appendChild(el('div', { className: 'dash-empty' },
            canEdit ? 'No saved dashboards yet — “+ New dashboard” to make one.' : 'No saved dashboards yet.'));
        return;
    }
    dashboards.forEach((d) => {
        // The card prints labels; d.stations itself is untouched and is what
        // gets posted back if this dashboard is edited.
        const scope = (d.stations && d.stations.length)
            ? d.stations.map(stationLabel).join(', ')
            : 'Whole plant';
        grid.appendChild(card({
            name: d.name, kindText: kindLabel(d.kind), meta: scope + (d.enabled ? '' : ' · disabled'),
            open: '/wall-display/' + d.id, fullscreen: '/wall-display/' + d.id + '?kiosk=1',
            edit: canEdit ? d : null,
        }));
    });
}

function card(o) {
    const actions = [el('a', { className: 'btn btn-sm btn-primary', href: o.open }, 'Open')];
    if (o.fullscreen) {
        actions.push(el('a', { className: 'btn btn-sm', href: o.fullscreen, target: '_blank', rel: 'noopener' }, 'Fullscreen'));
    }
    if (o.edit) {
        actions.push(el('button', { className: 'btn btn-sm', onclick: () => openModal(o.edit) }, 'Edit'));
        actions.push(el('button', { className: 'btn btn-sm btn-danger', onclick: () => removeDashboard(o.edit) }, 'Delete'));
    }
    return el('div', { className: 'dash-card' }, [
        el('div', { className: 'dash-card-kind' }, o.kindText),
        el('h3', {}, o.name),
        el('div', { className: 'dash-card-meta' }, o.meta),
        el('div', { className: 'dash-card-actions' }, actions),
    ]);
}

function removeDashboard(d) {
    uiConfirm('Delete dashboard "' + d.name + '"? Its display link will stop working.').then((ok) => {
        if (!ok) return;
        apiDelete('/api/dashboards/' + d.id)
            .then(() => { toast('Deleted', 'success'); load(); })
            .catch((e) => toast('Delete failed: ' + e, 'error'));
    });
}

// ── Create / edit modal ──────────────────────────────────────────────────────
function field(label, control) {
    return el('div', { style: { marginBottom: '0.75rem' } }, [
        el('label', { style: { display: 'block', marginBottom: '0.25rem', fontWeight: '600' } }, label),
        control,
    ]);
}

function openModal(d) {
    const isEdit = !!d;
    const nameInput = el('input', { className: 'form-input', type: 'text', value: d ? d.name : '' });
    const kindSelect = el('select', { className: 'form-input' }, KINDS.map((k) => el('option', { value: k.value }, k.label)));
    if (d) kindSelect.value = d.kind;

    // Station scope: real station IDs as checkboxes (a typo silently scopes to
    // nothing). Already-saved values absent from the live list are shown flagged.
    const selected = new Set((d && d.stations) ? d.stations : []);
    const pickerBox = el('div', { className: 'form-input', style: { maxHeight: '180px', overflowY: 'auto', padding: '0.4rem 0.6rem' } },
        el('span', { className: 'muted' }, 'Loading stations…'));
    apiGet('/api/stations').then((list) => renderPicker(list || [])).catch(() => renderPicker([]));

    // `selected` holds station ids: it is posted as `stations`
    // (dashboards.stations_json), and the board filter matches an order's
    // requester exactly, so a display name here would scope the board to
    // nothing. The label is drawn beside the checkbox and not read back.
    function renderPicker(available) {
        pickerBox.innerHTML = '';
        const labels = {};
        const knownIDs = [];
        (available || []).forEach((s) => {
            const id = typeof s === 'string' ? s : s.id;
            if (!id) return;
            labels[id] = typeof s === 'string' ? s : (s.label || s.id);
            knownIDs.push(id);
        });

        // Ids already saved on this dashboard but absent from the live list stay
        // visible so a stale scope can be unchecked rather than lingering.
        const all = knownIDs.slice();
        selected.forEach((id) => { if (all.indexOf(id) === -1) all.push(id); });
        all.sort((a, b) => (labels[a] || a).localeCompare(labels[b] || b));

        if (!all.length) {
            pickerBox.appendChild(el('span', { className: 'muted' }, 'No stations seen yet — leave empty for whole plant.'));
            return;
        }
        all.forEach((id) => {
            const cb = el('input', { type: 'checkbox' });
            cb.checked = selected.has(id);
            cb.addEventListener('change', () => { if (cb.checked) selected.add(id); else selected.delete(id); });
            const parts = [cb, ' ' + (labels[id] || id)];
            if (knownIDs.indexOf(id) === -1) parts.push(el('span', { className: 'muted' }, ' — not a known station; uncheck to drop'));
            pickerBox.appendChild(el('label', { style: { display: 'flex', alignItems: 'center', gap: '0.4rem', padding: '0.15rem 0', fontWeight: '400' } }, parts));
        });
    }

    // Heartbeat cell setup: which catalog cells show on this board, with an
    // optional rename, stored in the dashboard's config. Heartbeat kind only.
    const cellRows = []; // { label, showCb, nameInput }
    const cellsBox = el('div', { className: 'form-input', style: { maxHeight: '200px', overflowY: 'auto', padding: '0.4rem 0.6rem' } },
        el('span', { className: 'muted' }, 'Loading cells…'));
    const cellsField = field('Cells (uncheck to hide · rename optional)', cellsBox);
    let existingCells = {};
    try {
        const raw = d && d.config ? (typeof d.config === 'string' ? JSON.parse(d.config) : d.config) : {};
        existingCells = (raw && raw.cells) || {};
    } catch (_) { existingCells = {}; }
    // The Heartbeat picks the catalog cells; the Active Running Dashboard
    // picks LINES (the running dashboard's groups, fetched live).
    const pickRunning = d ? d.kind === 'active-running' : kindSelect.value === 'active-running';
    const pickerFetch = pickRunning
        ? fetch('/api/running', { signal: AbortSignal.timeout(20000) })
            .then((r) => r.json())
            .then((v) => (v.groups || []).map((g) => ({ cell_label: g.name })))
        : apiGet('/api/cells/catalog');
    pickerFetch.then((list) => renderCells(list || [])).catch(() => renderCells([]));

    function renderCells(cats) {
        cellsBox.innerHTML = '';
        cellRows.length = 0;
        if (!cats.length) {
            cellsBox.appendChild(el('span', { className: 'muted' }, 'No cells reported yet — they appear once an edge registers.'));
            return;
        }
        cats.forEach((c) => {
            const label = c.cell_label;
            const ov = existingCells[label] || {};
            const showCb = el('input', { type: 'checkbox' });
            showCb.checked = !ov.hide;
            const nameInput = el('input', { className: 'form-input', type: 'text', placeholder: label, value: ov.name || '', style: { flex: '1', minWidth: '0' } });
            cellRows.push({ label, showCb, nameInput });
            cellsBox.appendChild(el('label', { style: { display: 'flex', alignItems: 'center', gap: '0.4rem', padding: '0.15rem 0', fontWeight: '400' } },
                [showCb, el('span', { style: { minWidth: '90px' } }, label), nameInput]));
        });
    }
    function buildConfig() {
        const cells = {};
        cellRows.forEach((row) => {
            const hide = !row.showCb.checked;
            const name = row.nameInput.value.trim();
            if (hide || name) cells[row.label] = Object.assign({}, hide ? { hide: true } : {}, name ? { name } : {});
        });
        return { cells };
    }

    const enabledInput = el('input', { type: 'checkbox' });
    enabledInput.checked = d ? !!d.enabled : true;

    // Loader picker — shown only for node-report kind. The selected loader_id
    // is stored in config_json so the kiosk resolves which homes to display.
    const savedConfig = (d && d.config) ? d.config : {};
    let selectedLoaderID = savedConfig.loader_id || 0;
    const loaderSelect = el('select', { className: 'form-input' },
        [el('option', { value: '' }, 'Loading loaders\u2026')]);
    const loaderField = field('Loader', loaderSelect);
    // Row grain, what each row of the kiosk is: follow the loader's layout (the
    // default; shared_window thinks in parts, dedicated_positions in places),
    // force positions, or force payloads, since the layout is not the
    // operator's choice (a two-stage unloader's stage 1 is shared_window). Stored
    // in config_json.rows; the kiosk draws the shape the server says it built.
    const grainSelect = el('select', { className: 'form-input' }, [
        el('option', { value: '' }, 'Follow the loader\u2019s layout'),
        el('option', { value: 'positions' }, 'One row per position (the spot grid)'),
        el('option', { value: 'payloads' }, 'One row per payload (the part list)'),
    ]);
    grainSelect.value = savedConfig.rows || '';
    const grainField = field('Rows \u2014 what each row is', grainSelect);
    apiGet('/api/loader/list').then((resp) => {
        loaderSelect.innerHTML = '';
        const items = (resp && resp.loaders) ? resp.loaders : [];
        if (!items.length) { loaderSelect.appendChild(el('option', { value: '' }, 'No loaders configured')); return; }
        loaderSelect.appendChild(el('option', { value: '' }, '\u2014 select \u2014'));
        items.forEach((item) => {
            const l = item.loader || {};
            const homes = item.homes || [];
            const label = l.name + ' (' + l.layout + ', ' + homes.length + ' position' + (homes.length !== 1 ? 's' : '') + ')';
            const opt = el('option', { value: String(l.id) }, label);
            if (l.id === selectedLoaderID) opt.selected = true;
            loaderSelect.appendChild(opt);
        });
    }).catch(() => { loaderSelect.innerHTML = ''; loaderSelect.appendChild(el('option', { value: '' }, 'Failed to load')); });

    const overlay = el('div', { className: 'modal-overlay active' }, [
        el('div', { className: 'modal', style: { maxWidth: '480px' } }, [
            el('h2', {}, isEdit ? 'Edit Dashboard' : 'New Dashboard'),
            field('Name', nameInput),
            field('Type', kindSelect),
            field('Area \u2014 stations (none selected = whole plant)', pickerBox),
            loaderField,
            grainField,
            cellsField,
            el('label', { style: { display: 'flex', alignItems: 'center', gap: '0.5rem', marginBottom: '0.75rem' } }, [enabledInput, 'Enabled']),
            el('div', { style: { display: 'flex', gap: '0.5rem', justifyContent: 'flex-end', marginTop: '1rem' } }, [
                el('button', { className: 'btn', onclick: close }, 'Cancel'),
                el('button', { className: 'btn btn-primary', onclick: doSave }, isEdit ? 'Save' : 'Create'),
            ]),
        ]),
    ]);
    document.body.appendChild(overlay);

    function syncKindUI() {
        const isNodeReport = kindSelect.value === 'node-report';
        const noStations = isNodeReport || kindSelect.value === 'active-running';
        cellsField.style.display = kindSelect.value === 'heartbeat' || kindSelect.value === 'active-running' ? '' : 'none';
        pickerBox.parentElement.style.display = noStations ? 'none' : '';
        loaderField.style.display = isNodeReport ? '' : 'none';
        grainField.style.display = isNodeReport ? '' : 'none';
    }
    kindSelect.addEventListener('change', syncKindUI);
    syncKindUI();
    setTimeout(() => nameInput.focus(), 0);

    function close() { overlay.remove(); }

    function doSave() {
        const name = nameInput.value.trim();
        if (!name) { toast('Name is required', 'warning'); return; }
        const kind = kindSelect.value;
        const payload = { name, kind, stations: kind !== 'node-report' && kind !== 'active-running' ? Array.from(selected) : [], enabled: enabledInput.checked };
        if (kind === 'heartbeat' || kind === 'active-running') payload.config = buildConfig();
        if (kind === 'node-report') {
            const lid = parseInt(loaderSelect.value, 10);
            if (!lid) { toast('Select a loader', 'warning'); return; }
            payload.config = { loader_id: lid, rows: grainSelect.value || '' };
        }
        const req = isEdit ? apiPut('/api/dashboards/' + d.id, payload) : apiPost('/api/dashboards', payload);
        req.then(() => { toast(isEdit ? 'Saved' : 'Created', 'success'); close(); load(); })
            .catch((e) => toast('Save failed: ' + e, 'error'));
    }

    function close() { overlay.remove(); }

    function doSave() {
        const name = nameInput.value.trim();
        if (!name) { toast('Name is required', 'warning'); return; }
        const kind = kindSelect.value;
        const payload = { name, kind, stations: kind !== 'node-report' && kind !== 'active-running' ? Array.from(selected) : [], enabled: enabledInput.checked };
        if (kind === 'heartbeat' || kind === 'active-running') payload.config = buildConfig();
        if (kind === 'node-report') {
            const lid = parseInt(loaderSelect.value, 10);
            if (!lid) { toast('Select a loader', 'warning'); return; }
            payload.config = { loader_id: lid, rows: grainSelect.value || '' };
        }
        const req = isEdit ? apiPut('/api/dashboards/' + d.id, payload) : apiPost('/api/dashboards', payload);
        req.then(() => { toast(isEdit ? 'Saved' : 'Created', 'success'); close(); load(); })
            .catch((e) => toast('Save failed: ' + e, 'error'));
    }
}

const newBtn = document.getElementById('dash-new');
if (newBtn) newBtn.addEventListener('click', () => openModal(null));

load();

// ── Core Health strip ───────────────────────────────────────────────────────
//
// The template renders the strip server-side so it is correct on first paint.
// This keeps it live and draws the two things HTML cannot: meter fill width
// and the goroutine sparkline.
//
// Colour rule, and it is deliberate: a meter at 12% is NORMAL, not GOOD.
// Normal fill is --accent (UI chrome), amber only when it approaches its
// limit, red at or over. Green is spent only on the dependency dots and the
// verdict dot — if everything is green always, green stops meaning anything.

const CS_WARN_AT = 0.70; // approaching the limit
const CS_BAD_AT = 0.90;  // at it

// An empty bar is chrome pretending to be information: DB POOL 0/25 with a
// blank track says nothing the "0/25" beside it did not already say, and it
// costs a row's width to say it. Below this the numbers stand alone.
const CS_SHOW_BAR_AT = 0.10;

// setMeter paints one ratio-against-a-limit bar, and hides the track entirely
// when there is nothing worth drawing.
// available=false means we could not READ the value — different from zero, and
// it must not look the same, so the track stays hidden rather than empty.
function setMeter(fillEl, ratio, available = true) {
    if (!fillEl) return;
    const track = fillEl.parentElement;
    const r = available ? Math.max(0, Math.min(1, ratio || 0)) : 0;
    const worthDrawing = available && r >= CS_SHOW_BAR_AT;
    if (track) track.classList.toggle('is-hidden', !worthDrawing);
    if (!worthDrawing) {
        fillEl.style.width = '0%';
        return;
    }
    fillEl.style.width = `${(r * 100).toFixed(1)}%`;
    fillEl.classList.toggle('is-warn', r >= CS_WARN_AT && r < CS_BAD_AT);
    fillEl.classList.toggle('is-bad', r >= CS_BAD_AT);
}

// drawSparkline plots the goroutine window. The value is meaningless; the
// SLOPE is the leak signal, so the path recedes and only the current point
// takes the accent.
function drawSparkline(svg, points) {
    if (!svg) return;
    svg.textContent = '';
    if (!points || points.length < 2) return;

    const min = Math.min(...points);
    const max = Math.max(...points);
    // A flat line sits mid-height rather than pinned to an edge — a flat
    // series is the healthy case and should read as calm, not as zero.
    const span = max - min || 1;
    const x = (i) => (i / (points.length - 1)) * 100;
    const y = (v) => 18 - ((v - min) / span) * 16;

    const d = points.map((v, i) => `${i ? 'L' : 'M'}${x(i).toFixed(2)},${y(v).toFixed(2)}`).join('');
    const path = document.createElementNS('http://www.w3.org/2000/svg', 'path');
    path.setAttribute('d', d);
    svg.appendChild(path);

    const dot = document.createElementNS('http://www.w3.org/2000/svg', 'circle');
    dot.setAttribute('cx', x(points.length - 1).toFixed(2));
    dot.setAttribute('cy', y(points[points.length - 1]).toFixed(2));
    dot.setAttribute('r', '1.6');
    svg.appendChild(dot);
}

// The stations' logs, a line each (stationLogLines), red where the line is a
// reason of the verdict. Text only: a line carries a database's own words.
function renderStationLogs(lines) {
    const list = document.getElementById('cs-logs');
    if (!list) return;
    list.hidden = !lines.length;
    list.replaceChildren(...lines.map((l) => {
        const link = document.createElement('a');
        link.href = '/edges';
        link.textContent = l.text;
        const item = document.createElement('li');
        item.classList.toggle('is-bad', !!l.reason);
        item.append(link);
        return item;
    }));
}

function renderCoreHealth(h) {
    if (!h) return;
    const strip = document.getElementById('core-strip');
    if (strip) strip.dataset.health = h.verdict;

    const verdict = document.getElementById('cs-verdict-text');
    if (verdict) {
        verdict.textContent = h.verdict === 'ok' ? 'Core OK' : 'Core degraded';
        const dot = verdict.previousElementSibling;
        if (dot) {
            dot.classList.toggle('health-ok', h.verdict === 'ok');
            dot.classList.toggle('health-fail', h.verdict !== 'ok');
        }
    }

    // Only the dependencies that are DOWN, and only when some are. All four up
    // is what "Core OK" already means; repeating it as four dots was saying the
    // same thing twice at the cost of a zone.
    const deps = document.getElementById('cs-deps-down');
    if (deps) {
        deps.innerHTML = (h.deps_down || [])
            .map((d) => '<span class="cs-dep-down"><span class="health health-fail"></span>' + d + '</span>')
            .join('');
    }

    // Faulted orders past the threshold. is-bad only when there are some: a
    // replan is not a degraded core.
    const faulted = document.getElementById('cs-faulted-val');
    if (faulted) {
        faulted.textContent = h.faulted_notice;
        faulted.classList.toggle('is-bad', h.faulted_notice > 0);
        faulted.classList.toggle('is-zero', !h.faulted_notice);
        const fig = faulted.closest('.cs-fig');
        if (fig) {
            fig.title = h.faulted_now + ' faulted right now; the tile counts the ones past '
                + h.fault_notice_after_seconds + 's, which is what the verdict reads.';
        }
    }

    // DB pool: in-use against the configured max.
    const poolVal = document.getElementById('cs-pool-val');
    if (poolVal) {
        poolVal.textContent = `${h.db_in_use}/${h.db_max_open}`;
        // Waits are the real signal — a queued request means the POOL is the
        // bottleneck, not the database. RECENT waits: the raw sql.DBStats
        // figure is cumulative for the life of the process, so it never falls
        // back to zero once anything has ever queued.
        poolVal.classList.toggle('is-bad', h.db_waits_recent > 0);
    }
    setMeter(document.getElementById('cs-pool-fill'),
        h.db_max_open > 0 ? h.db_in_use / h.db_max_open : 0,
        h.db_max_open > 0);

    // Load against core count. load1 is 0 where /proc is absent (dev boxes).
    const loadAvailable = h.cores > 0 && h.load1 > 0;
    const loadVal = document.getElementById('cs-load-val');
    if (loadVal) {
        loadVal.textContent = loadAvailable ? `${h.load1.toFixed(2)}/${h.cores}` : `—/${h.cores}`;
        loadVal.classList.toggle('is-bad', loadAvailable && h.load1 > h.cores);
    }
    setMeter(document.getElementById('cs-load-fill'),
        loadAvailable ? h.load1 / h.cores : 0, loadAvailable);

    const build = document.querySelector('.cs-build');
    if (build && h.version) {
        build.textContent = h.version + ' · up ' + h.uptime;
        build.title = h.commit || '';
    }

    const goroVal = document.getElementById('cs-goro-val');
    if (goroVal) goroVal.textContent = h.goroutines;
    drawSparkline(document.getElementById('cs-spark'), h.goroutine_history);

    // One sentence, the first reason. A red dot with no explanation is a
    // puzzle; the rest are in the payload for whoever wants them.
    const note = document.getElementById('cs-note');
    if (note) note.textContent = (h.reasons && h.reasons.length) ? h.reasons[0] : '';
    renderStationLogs(h.station_logs || []);
}

async function refreshCoreHealth() {
    try {
        renderCoreHealth(await apiGet('/api/core/health'));
    } catch {
        // A failed poll leaves the last good render in place. Blanking the
        // strip because one fetch failed would be its own false signal.
    }
}

const coreStrip = document.getElementById('core-strip');
if (coreStrip) {
    // The first render is the server's own reading, carried on the strip: one
    // health check per view, not a second one at load.
    try { renderCoreHealth(JSON.parse(coreStrip.dataset.healthJson)); } catch { refreshCoreHealth(); }
    setInterval(refreshCoreHealth, 15000);
}

// The wait clocks in the order table. Same helper the orders board uses, on the
// same data-since contract — the overview is a wall display, so a duration that
// never ticks is worse here than anywhere else.
installLiveDurations();

// ── Active Orders card: live ─────────────────────────────────────────────────
// The partial "dashboard-active-orders" draws the card; on order-update the
// page swaps it from GET /dashboard-active-orders (the same partial and reads)
// on a 1500 ms debounce with a 10 s max wait. The answer's X-Active-Orders-Count
// header is the strip's "Active orders", counted off the same list. A hidden tab
// fetches nothing and catches up once when shown; a failed fetch keeps the card
// (the server answers a failed read with a 500, not an empty card).
// PIN: TestPinWire_W4_DashboardActiveOrdersLive

// debounceMaxWait is a trailing debounce that also fires at most maxMs after
// the first call of a burst: a plain one does not fire while calls keep coming
// closer than waitMs, so a steady order-update stream would never refresh the
// card. With sparse calls it is the trailing debounce. Local to this page (the
// Overview has its own schedule). PIN: TestJSUnits/dashboard-landing.maxwait.test.js
function debounceMaxWait(fn, waitMs, maxMs) {
    let trailing = null;
    let ceiling = null;
    function fire() {
        clearTimeout(trailing);
        clearTimeout(ceiling);
        trailing = null;
        ceiling = null;
        fn();
    }
    return function () {
        clearTimeout(trailing);
        trailing = setTimeout(fire, waitMs);
        if (ceiling === null) ceiling = setTimeout(fire, maxMs);
    };
}

let ordersInFlight = false;
let ordersAgain = false;
let ordersMissedWhileHidden = false;

function setActiveOrdersCount(n) {
    const v = document.getElementById('cs-orders-val');
    if (!v || n === null || n === '' || isNaN(Number(n))) return;
    v.textContent = String(Number(n));
    v.classList.toggle('is-zero', Number(n) === 0);
}

function refreshActiveOrders() {
    if (document.hidden) { ordersMissedWhileHidden = true; return; }
    if (ordersInFlight) { ordersAgain = true; return; }
    ordersInFlight = true;
    fetch('/dashboard-active-orders', { headers: { 'Accept': 'text/html' } })
        .then((r) => {
            if (!r.ok) throw new Error('active orders ' + r.status);
            const count = r.headers.get('X-Active-Orders-Count');
            return r.text().then((html) => ({ html, count }));
        })
        .then(({ html, count }) => {
            const card = document.getElementById('dash-active-orders');
            const doc = new DOMParser().parseFromString(html, 'text/html');
            const fresh = doc.getElementById('dash-active-orders');
            if (!card || !fresh) return;
            card.replaceWith(document.importNode(fresh, true));
            setActiveOrdersCount(count);
            // Re-arm the wait clocks: the interval stops itself once no
            // [data-since] is left, so a swap from an empty card would freeze
            // the new rows' clocks without this.
            installLiveDurations();
        })
        .catch((e) => { console.error('refreshActiveOrders', e); })
        .then(() => {
            ordersInFlight = false;
            if (ordersAgain) { ordersAgain = false; refreshActiveOrders(); }
        });
}

if (document.getElementById('dash-active-orders')) {
    onSSE('order-update', debounceMaxWait(refreshActiveOrders, 1500, 10000));
    document.addEventListener('visibilitychange', () => {
        if (!document.hidden && ordersMissedWhileHidden) {
            ordersMissedWhileHidden = false;
            refreshActiveOrders();
        }
    });
}
