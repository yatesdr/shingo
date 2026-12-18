// The station's state words in the header, on the footer badge and on an
// empty grid. Badge, header line and style chip say the same thing from the
// same fields: a changeover is the target style differing from the active
// one, the running part is current_style ("Running <style>", "Changing over",
// "No part running"). An empty grid says why: no positions, or none running.
// A staged leg's tile pill says what its release is doing. operator-render.js
// isn't DOM-free, so (as in operator-render-drain.test.js) its ES imports are
// stripped, its imported helpers and element lookups stubbed with tiny fake
// elements, and renderHeader, renderFooter, renderGrid and appendETAPills
// driven against a view. A case of TestJSUnits.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', 'static', 'operator-station');

let passed = 0, failed = 0;
function eq(got, want, label) {
    if (got === want) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label + '\n   got:  ' + JSON.stringify(got) + '\n   want: ' + JSON.stringify(want));
}

function fakeEl(props) {
    const e = {
        textContent: '', innerHTML: '', className: '', children: [],
        style: { removeProperty() {}, setProperty() {} },
        appendChild(c) { this.children.push(c); return c; },
        addEventListener() {}, setAttribute() {},
        querySelector() { return null; },
    };
    e.classList = {
        add(c) { e.className += ' ' + c; }, remove() {}, contains() { return false; },
    };
    Object.assign(e, props || {});
    return e;
}

const els = {};
function elById(id) { if (!els[id]) els[id] = fakeEl({ id: id }); return els[id]; }

let view = null;
const src = fs.readFileSync(path.join(SRC_DIR, 'operator-render.js'), 'utf8')
    .replace(/^import\s.*$/gm, '')
    .replace(/export\s+function\s+/g, 'function ')
    .replace(/export\s+const\s+/g, 'const ')
    .replace(/export\s*\{[^}]*\}\s*;?/g, '');
const ctx = vm.createContext({
    document: {
        getElementById: elById,
        querySelector: () => null,
        body: fakeEl(),
    },
    el: function (tag, props) { return fakeEl(props); },
    getView: function () { return view; },
    // The station's link for the stale sign: answering.
    getLink: function () { return { answering: true, dataAt: '' }; },
    claimedNodes: function () {
        return (view && view.nodes || []).filter(n => n.loader || n.active_claim || n.changeover_task);
    },
    mountFlowPanel() {}, syncFlowPanel() {}, openFlowPanel() {},
    // The board's renderer (operator-board.js): these views are press stations.
    renderBoard() {}, resetBoard() {},
    isActive: function () { return false; },
});
// The board model the header and the grid read the layout from
// (operator-board-model.js): pure, so it runs as it ships.
vm.runInContext(fs.readFileSync(path.join(SRC_DIR, 'operator-board-model.js'), 'utf8')
    .replace(/^import\s[^;]*;/gm, '').replace(/^export\s+/gm, ''), ctx);
vm.runInContext(src + '\nthis.renderHeader = renderHeader; this.renderFooter = renderFooter; this.renderGrid = renderGrid;' +
    ' this.appendETAPills = appendETAPills;', ctx);

function findChip(root) {
    for (const c of root.children) {
        if (String(c.className).indexOf('os-header-style ') === 0) return c;
    }
    return null;
}
function chipValue() {
    const chip = findChip(elById('os-header-actions'));
    if (!chip) return null;
    const v = chip.children.find(c => c.className === 'os-header-style-value');
    return v ? v.textContent : null;
}
function render(v) {
    view = v;
    elById('os-header-actions').children = [];
    ctx.renderHeader();
    ctx.renderFooter();
    return {
        header: elById('os-header-info').textContent,
        chip: chipValue(),
        badge: elById('os-footer-badge').textContent,
        status: elById('os-footer-status').textContent,
    };
}

const base = { station: { health_status: 'online' }, nodes: [] };

// ── Running: a current style and no target change ──
let r = render(Object.assign({}, base, {
    process: { name: 'Press 4', active_style_id: 7, target_style_id: 7 },
    current_style: { name: 'PIA15' },
}));
eq(r.badge, 'Running PIA15', 'running: footer badge');
eq(r.header, 'Press 4 - Running PIA15', 'running: header line says the same words as the badge');
eq(r.chip, 'PIA15', 'running: style chip names the style');
// The footer's status line with no changeover: UI text says screen, never
// station (docs/terminology.md, Operator Station).
eq(r.status, 'Operator screen ready', 'running: the footer says the screen is ready, in the UI\'s word');
eq(/station/i.test(r.status), false, 'running: the footer status says no "station"');

// ── Changing over: target differs from active ──
r = render(Object.assign({}, base, {
    process: { name: 'Press 4', active_style_id: 7, target_style_id: 9 },
    current_style: { name: 'PIA15' },
    target_style: { name: 'PIA16' },
    active_changeover: { from_style_name: 'PIA15', to_style_name: 'PIA16' },
}));
eq(r.badge, 'Changing over', 'changing: footer badge');
eq(r.header, 'Press 4 - Changing over PIA15 → PIA16', 'changing: header line leads with the badge words');
eq(r.chip, 'PIA15 → PIA16', 'changing: style chip shows from and to');

// ── The footer's count: done is the server's changeover_done ──
// A released and an unchanged position are done though neither reads
// switched; a position still ordering is not.
r = render(Object.assign({}, base, {
    process: { name: 'Press 4', active_style_id: 7, target_style_id: 9 },
    current_style: { name: 'PIA15' },
    target_style: { name: 'PIA16' },
    active_changeover: { from_style_name: 'PIA15', to_style_name: 'PIA16' },
    nodes: [
        { node: { id: 1 }, changeover_task: { state: 'released', situation: 'swap' }, changeover_done: true },
        { node: { id: 2 }, changeover_task: { state: 'unchanged', situation: 'unchanged' }, changeover_done: true },
        { node: { id: 3 }, changeover_task: { state: 'staging_requested', situation: 'swap' } },
    ],
}));
eq(r.status, 'PIA15 \u2192 PIA16 [2/3 nodes]', 'changing: the footer counts the positions the server says are done');

// ── No part running: no current style ──
r = render(Object.assign({}, base, {
    process: { name: 'Press 4' },
    current_style: null,
}));
eq(r.badge, 'No part running', 'idle: footer badge');
eq(r.header, 'Press 4 - No part running', 'idle: header line says the same words as the badge');
eq(r.chip, 'No part running', 'idle: style chip says no part running, not a missing style');

// ── Empty grid ──
function gridEmpty(v) {
    view = v;
    const grid = elById('os-grid');
    grid.children = [];
    ctx.renderGrid();
    const e = grid.children.find(c => c.id === 'os-grid-empty');
    return e ? e.textContent : null;
}
eq(gridEmpty(Object.assign({}, base, { process: { name: 'Press 4' }, nodes: [] })),
    'No positions on this screen', 'empty grid with no positions');
eq(gridEmpty(Object.assign({}, base, {
    process: { name: 'Press 4' }, current_style: null,
    nodes: [{ name: 'PLN_01', active_claim: null }],
})), 'No part running — start a changeover to pick one', 'empty grid with positions and no part running');

// ── A staged leg's pill: what its release is doing ──
function pills(o) {
    const btn = fakeEl();
    ctx.appendETAPills(btn, [o], null);
    return btn.children.length ? btn.children[0].children.map(c => c.textContent) : [];
}
eq(JSON.stringify(pills({ status: 'staged' })), '["Arrived"]', 'a staged leg not released: Arrived');
eq(JSON.stringify(pills({ status: 'staged', release_sent: true })), '["Released · sent"]',
    'a staged leg released here: Released · sent');
eq(JSON.stringify(pills({ status: 'staged', release_sent: true, sent_home: true })), '["Going home"]',
    'a staged leg Core\'s changeover act sends home: Going home, not Arrived nor Released');
eq(JSON.stringify(pills({ status: 'staged', release_sent: true, release_unsettled: true })),
    '["Released, waiting on the robot system"]',
    'a release Core holds until the robot system says whether it took it: waiting on the robot system');

if (failed) { console.error(passed + ' passed, ' + failed + ' FAILED'); process.exit(1); }
console.log('operator-render state words: ' + passed + ' passed');
