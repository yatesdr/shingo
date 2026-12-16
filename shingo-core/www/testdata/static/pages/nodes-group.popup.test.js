// nodes-group.popup.test.js — a node group's pop-up on the Nodes page
// (nodes-group.js), its map half (nodes-group-map.js) and the card it draws
// again (nodes-supermarket.js). Run by TestJSUnits (jsunits_test.go); exit 0
// on pass. The modules run unmodified in the helper pins' realm
// (shared/testdata/helper-pins-harness/world.js) with the shared settings
// page, picker and layer they import; the realm's innerHTML is taught to parse
// the markup the pop-up draws, so a click lands on a drawn button.
//
// What it holds:
//   - open reads the group once; an untouched Save sends nothing;
//   - one changed field posts that field alone, to the settings door; the
//     tile's name, type and parent are never posted;
//   - nothing reloads the page;
//   - the layout door posts the whole layout against the version read, and a
//     group changed since is refused with the door's sentence on screen; an
//     order issued while a save ran is said once, on a notice that stays;
//   - the kanban door posts the supports read (was_supports) and never
//     re-derives them; a partly covered process says what is stored;
//   - the takeaways: no ASRS tick, no algorithm codes, no comma box while a
//     map is synced, no kanban note, a one-lane group's two fixed lines;
//   - the waiting spots are ranked by the drive from each to the way in, the
//     straight line said only past the nearest 40, and Core's reasons grey a
//     row; its no-route rows say so, after the rest; a stored spot the map
//     lacks is said in the Lanes title, with lanes or none, and one with no
//     route to the lane there, on its chip and on the card;
//   - the waiting-spot popover stays inside the modal, and a tick in it is a
//     chip in the field, counted by the bar, while it is open;
//   - the spot lists put the way in and the lane's path after the rest, by
//     the kind Core sends with each, never by its words;
//   - Show on map fits the lane and its candidates, leaves out the lane's own
//     path, says a reason only on the way in and on a spot that closes the
//     ways out, and lays no label on a slot tile; its legend says when spots
//     a robot may wait at are left out ("nearest 8 shown");
//   - a plain group's Overflow is a button that opens the pop-up's picker;
//   - a layout save that drops a kanban's source is asked about in the door's
//     words, and posted again forced on yes;
//   - Delete group… asks once, in the door's words, about a refusal force
//     overrides (a lane a kanban takes from, active orders, or both), posts
//     again forced on yes, and sends nothing more on no;
//   - a settings save the door fails (5xx) is read back and shown as Core
//     holds it, said in one line; a refusal (4xx) keeps the draft;
//   - the In use switch says under it what Off does: a kanban with a level
//     stops its refills, any other group refuses Request Move;
//   - Make it a lane writes the layout door; the card is drawn again from a
//     read, with Front and Back, and the map's badge only for an exception;
//   - a lane made is named by its id in the next save, against the version
//     read back; with no read back, a post keeps the version it read, so the
//     door refuses it rather than make the lane twice.

'use strict';

const fs = require('fs');
const path = require('path');

const REPO = path.join(__dirname, '..', '..', '..', '..', '..');
const W = require(path.join(REPO, 'shared', 'testdata', 'helper-pins-harness', 'world.js'));
const { makeRealm, Event, Element } = W;

let failed = 0;
let passed = 0;
function check(name, ok, detail) {
    if (ok) { passed++; console.log('ok  ' + name); }
    else { failed++; console.log('FAIL ' + name + (detail ? '\n     ' + detail : '')); }
}
function same(name, got, want) {
    const g = JSON.stringify(got), w = JSON.stringify(want);
    check(name, g === w, 'got ' + g + ', want ' + w);
}

// ── innerHTML that parses ──────────────────────────────────────────────────
// The pop-up draws its parts as markup; the realm keeps markup as one raw
// node. This parser builds the elements instead: tags, attributes, text and
// the entities the page writes. Nothing else in the realm changes.
const VOID = new Set(['input', 'br', 'img', 'hr', 'meta', 'link']);
const ENT = { amp: '&', lt: '<', gt: '>', quot: '"', times: '×', hellip: '…', middot: '·', minus: '−', nbsp: ' ' };
function decode(s) {
    return s.replace(/&(#x[0-9a-f]+|#\d+|\w+);/gi, (m, e) => {
        if (e[0] === '#') return String.fromCodePoint(e[1] === 'x' || e[1] === 'X' ? parseInt(e.slice(2), 16) : parseInt(e.slice(1), 10));
        return ENT[e] !== undefined ? ENT[e] : m;
    });
}
function parseInto(parent, html) {
    const doc = parent.ownerDocument;
    const stack = [parent];
    const re = /<!--[\s\S]*?-->|<\/([a-zA-Z0-9-]+)\s*>|<([a-zA-Z0-9-]+)((?:\s+[^\s=>/]+(?:\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+))?)*)\s*\/?>|([^<]+)/g;
    let m;
    while ((m = re.exec(html))) {
        const top = stack[stack.length - 1];
        if (m[1]) {
            for (let i = stack.length - 1; i > 0; i--) if (stack[i].tagName === m[1].toUpperCase()) { stack.length = i; break; }
        } else if (m[2]) {
            const e = doc.createElement(m[2]);
            const ar = /([^\s=]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+)))?/g;
            let a;
            while ((a = ar.exec(m[3] || ''))) e.setAttribute(a[1], decode(a[2] !== undefined ? a[2] : a[3] !== undefined ? a[3] : a[4] !== undefined ? a[4] : ''));
            top.appendChild(e);
            if (!VOID.has(m[2].toLowerCase()) && !/\/>$/.test(m[0])) stack.push(e);
        } else if (m[4]) {
            top.appendChild(doc.createTextNode(decode(m[4])));
        }
    }
}
const rawHTML = Object.getOwnPropertyDescriptor(Element.prototype, 'innerHTML');
Object.defineProperty(Element.prototype, 'innerHTML', {
    configurable: true,
    get: rawHTML.get,
    set(v) { this.textContent = ''; parseInto(this, String(v)); },
});

// ── the page ───────────────────────────────────────────────────────────────

const BIN_TYPES = [{ id: 1, code: 'BT-A' }, { id: 2, code: 'BT-B' }];

// The page as nodes.html draws the parts these modules read: #page-data, the
// tiles, the group pop-up with its parked kanban editor, Make it a lane and
// Show on map.
function pageHTML(tiles) {
    return '<div id="page-data" data-authenticated="true" data-edges="[]" data-bin-types=\''
        + JSON.stringify(BIN_TYPES) + '\'></div>'
        + '<div id="nodes-drop-area"><div id="tile-grid" class="tile-grid node-panel">' + tiles + '</div></div>'
        + '<div id="group-modal" class="modal-overlay" data-backdrop-close=""><div class="modal modal-wide set-ui">'
        + '<div id="group-modal-body"></div>'
        + '<div id="group-kanban-home" hidden=""><div id="group-kanban-editor" hidden="">'
        + '<div id="nf-kanban" class="hide"><input type="checkbox" id="nf-kanban-strict"><select id="nf-kanban-station"></select>'
        + '<div id="nf-kanban-levels"></div><div id="nf-kanban-sources"></div>'
        + '<div id="keeper-levels" class="hide"><table><tbody id="keeper-families-body"></tbody></table><div id="keeper-families-note"></div>'
        + '<table><tbody id="keeper-levels-body"></tbody></table><div id="keeper-levels-note"></div></div>'
        + '<div id="nf-kanban-supports"></div></div></div></div></div></div>'
        + '<div id="lane-form-modal" class="modal-overlay"><div class="modal modal-wide set-ui"><div id="lane-form-body"></div></div></div>'
        + '<div id="group-map-modal" class="modal-overlay" data-backdrop-close=""><div class="modal"><h2 id="group-map-title"></h2>'
        + '<div id="group-map-host"></div><div class="grp-map-legend"><span><i class="lg-can"></i>Can be picked'
        + '<span data-grp-map-shown="" hidden=""></span></span></div></div></div>';
}

function tile(id, name, extra) {
    const e = Object.assign({ 'type-code': 'NODE', synthetic: 'false', 'parent-id': '12', count: '0', depth: '' }, extra || {});
    return '<div class="node-tile" data-id="' + id + '" data-name="' + name + '"'
        + Object.keys(e).map((k) => ' data-' + k + '="' + e[k] + '"').join('') + '><div class="tile-text"><span class="tile-loc">' + name + '</span></div></div>';
}
const TILES = tile(12, 'GRP-A', { 'type-code': 'NGRP', synthetic: 'true', 'parent-id': '' })
    + tile(21, 'SPOT-1', { count: '1' }) + tile(22, 'SPOT-2', { count: '2' }) + tile(23, 'SPOT-3')
    + tile(40, 'SPOT-9', { 'parent-id': '' });

const spots = (ids) => ids.map((id) => ({ id, name: 'SPOT-' + (id - 20), display_name: '' }));

// A group of three separate spots the map shows as one row (a lane not yet
// made), every setting at its default.
function flatRead(over) {
    return Object.assign({
        group: { id: 12, name: 'GRP-A', display_name: '', enabled: true, bin_type_mode: 'specific', bin_type_ids: [1, 2],
            station_mode: 'all', stations: [], retrieve_algorithm: '', store_algorithm: '', resolve_around: 'off', overflow: '' },
        direct: spots([21, 22, 23]),
        lanes: [],
        wait_points: [],
        version: 'v1',
        map: { synced: true, line: 'One row of 3, entered from P-IN.', suggest: { way_in: 'P-IN', slots: [21, 22, 23] }, lanes: [], spots_missing: [], mark: 'row' },
        kanban: { state: 'no level set' },
    }, over || {});
}

// A group that is one lane of three, front to back.
function laneRead(over) {
    return flatRead(Object.assign({
        direct: [],
        lanes: [{ id: 30, name: 'LAN-01', slots: spots([21, 22, 23]).map((s, i) => Object.assign({ depth: i + 1 }, s)) }],
        wait_points: ['P-W1'],
        group: Object.assign(flatRead().group, { bin_type_ids: [1] }),
        map: { synced: true, line: 'Entered from P-IN.', suggest: null, lanes: [{ lane_id: 30, way_in: 'P-IN', path: ['P-IN'], differs: false }], spots_missing: [], mark: '' },
    }, over || {}));
}

// The map: a loop of points a robot drives one way, P-IN to P-4 and round by
// P-5 and P-FAR back to P-IN, P-FAR placed beside it; P-OFF on no row. The
// drive to P-IN: P-FAR 1 m, P-3 18, P-2 20, P-1 22 (the long way round).
const EDGES = [
    ['P-IN', 0, 0, 'P-1', 2, 0], ['P-1', 2, 0, 'P-2', 4, 0], ['P-2', 4, 0, 'P-3', 6, 0], ['P-3', 6, 0, 'P-4', 8, 0],
    ['P-4', 8, 0, 'P-5', 8, 6], ['P-5', 8, 6, 'P-FAR', 0, 1], ['P-FAR', 0, 1, 'P-IN', 0, 0],
].map((e) => ({ from_name: e[0], from_x: e[1], from_y: e[2], to_name: e[3], to_x: e[4], to_y: e[5] }));

function page(read, opts) {
    const o = opts || {};
    const r = makeRealm({ surface: 'core' });
    r.doc.createElementNS = (ns, tag) => r.doc.createElement(tag);
    r.doc.body.innerHTML = pageHTML(o.tiles || TILES);
    const gets = Object.assign({
        '/api/nodegroup/layout': () => ({ json: read }),
        '/api/map/edges': () => ({ json: EDGES }),
        '/api/nodes/kanban?id=': () => ({ json: { supports: [{ process_node_id: 1 }, { process_node_id: 2 }], maintenance_station: '', levels: [], layer_wants: [], sources: [] } }),
        '/api/nodes/process-options': () => ({ json: { processes: [{ process_id: 'P1', nodes: [{ id: 1, name: 'POS-1' }, { id: 2, name: 'POS-2' }, { id: 3, name: 'POS-3' }] }] } }),
        '/api/nodes/kanban/levels': () => ({ json: { levels: [] } }),
        '/api/nodes/inventory': () => ({ json: [] }),
    }, o.gets || {});
    const posts = o.posts || {};
    r.answer = (url, init) => {
        const method = (init && init.method) || 'GET';
        const table = method === 'GET' ? gets : posts;
        const key = Object.keys(table).filter((k) => url.indexOf(k) === 0).sort((a, b) => b.length - a.length)[0];
        const a = key ? table[key](url, init && init.body ? JSON.parse(init.body) : null) : { json: { ok: true } };
        return { status: a.status || 200, body: JSON.stringify(a.json === undefined ? {} : a.json), headers: { 'content-type': 'application/json' } };
    };
    const mod = r.load('/static/pages/nodes-group.js');
    const map = r.load('/static/pages/nodes-group-map.js');
    const d = r.doc;
    const ev = (type, extra) => new Event(type, Object.assign({ bubbles: true, cancelable: true }, extra || {}));
    const P = {
        r, d, mod, map,
        sent: () => r.requests.map((q) => ((q.init && q.init.method) || 'GET') + ' ' + q.url),
        posted: (url) => r.requests.filter((q) => q.init && q.init.method === 'POST' && q.url === url).map((q) => JSON.parse(q.init.body)),
        async open() { mod.openGroupModal(d.querySelector('.node-tile[data-id="12"]')); await r.advance(0); },
        root: () => d.querySelector('#group-modal-body'),
        text: () => d.querySelector('#group-modal-body').textContent,
        btn(words, scope) {
            return (scope || d.querySelector('#group-modal-body')).querySelectorAll('button').find((b) => b.textContent.trim() === words) || null;
        },
        async press(el) { el.dispatchEvent(ev('mousedown')); el.dispatchEvent(ev('click')); await r.advance(0); },
        async type(el, v) { el.value = v; el.dispatchEvent(ev('input')); await r.advance(0); },
        async save() { await P.press(d.querySelector('#group-modal-body [data-set="save"]')); await r.advance(0); },
        saveOn: () => !d.querySelector('#group-modal-body [data-set="save"]').disabled,
    };
    return P;
}

// ── boxes, which the realm lays out none of ────────────────────────────────

// boxes gives the realm's elements the boxes a browser would lay them out in,
// in a 1360 × 1500 window: of(el) answers {left, top, width, height}, or null
// for an element with none. It answers the function that takes them away.
function boxes(p, of) {
    Element.prototype.getBoundingClientRect = function () {
        const r = of(this) || { left: 0, top: 0, width: 0, height: 0 };
        return { left: r.left, top: r.top, width: r.width, height: r.height, right: r.left + r.width, bottom: r.top + r.height };
    };
    p.r.window.innerWidth = 1360;
    p.r.window.innerHeight = 1500;
    return () => { delete Element.prototype.getBoundingClientRect; };
}

// popBoxes is the pop-up as a browser lays out a one-lane group: the modal
// from 240 to 1120 across and 370 to 1130 down, the waiting spots' Add… near
// its right edge, addTop down, a popover 420 wide.
function popBoxes(addTop) {
    return (el) => {
        if (el.classList.contains('modal')) return { left: 240, top: 370, width: 880, height: 760 };
        if (el.classList.contains('grp-pop')) return { left: 0, top: 0, width: 420, height: 300 };
        if (el.getAttribute('data-gs') === 'spots') return { left: 735, top: addTop, width: 65, height: 35 };
        return null;
    };
}

const SPOT_ROWS = [{ name: 'P-2', reason: '', kind: 'pickable' }, { name: 'P-1', reason: 'On the lane’s path', kind: 'on-path' },
    { name: 'P-IN', reason: 'The lane’s way in', kind: 'way-in' }];

// KIND_ROWS is one of each kind Core sends with a waiting-spot candidate, over
// EDGES: P-IN the way in, P-1 on the lane's path, P-3 closing the ways out,
// P-2 and P-FAR free to take.
const KIND_ROWS = [
    { name: 'P-3', reason: 'With P-W1, closes both ways out', kind: 'closes-exits' },
    { name: 'P-FAR', reason: '', kind: 'pickable' },
    { name: 'P-1', reason: 'On the lane’s path', kind: 'on-path' },
    { name: 'P-IN', reason: 'The lane’s way in', kind: 'way-in' },
    { name: 'P-2', reason: '', kind: 'pickable' },
];

// LINE_EDGES: Q-1..Q-44 a metre apart in a line, each row running toward Q-0,
// the way in, whose own rows lead only out, to Q-X and Q-N beside it.
const LINE_EDGES = [['Q-0', 0, 0, 'Q-X', 0, 3], ['Q-0', 0, 0, 'Q-N', 0, -1]]
    .concat(Array.from({ length: 44 }, (_, i) => ['Q-' + (i + 1), i + 1, 0, 'Q-' + i, i, 0]))
    .map((e) => ({ from_name: e[0], from_x: e[1], from_y: e[2], to_name: e[3], to_x: e[4], to_y: e[5] }));

function chipsOf(p) {
    return p.root().querySelectorAll('[data-grp="lanes"] .set-chip').map((c) => c.textContent.replace('×', '').trim());
}
function barOf(p) { return p.root().querySelector('.set-savebar .prov').textContent; }
function askCard(p) { return p.d.querySelectorAll('.layer-card').find((c) => /Save anyway\?/.test(c.textContent)) || null; }
async function escape(p) {
    p.d.body.dispatchEvent(new Event('keydown', { bubbles: true, cancelable: true, key: 'Escape' }));
    await p.r.advance(0);
}

// A group of two lanes, LAN-01 (SPOT-1, SPOT-2) and LAN-02 (SPOT-3).
function twoLanes() {
    return laneRead({ lanes: [
        { id: 30, name: 'LAN-01', slots: spots([21, 22]).map((s, i) => Object.assign({ depth: i + 1 }, s)) },
        { id: 31, name: 'LAN-02', slots: spots([23]).map((s) => Object.assign({ depth: 1 }, s)) },
    ] });
}

// The layout door's answer when a save would drop a lane a kanban takes from.
const KANBAN_SOURCE_409 = { status: 409, json: { error: 'Removing LAN-02 drops it as a source of KB-1.', needs_force: true, kanbans: ['KB-1'] } };

// realShape is the answer refusal-shapes.txt holds under key, as a page's
// fetch answer; core_pickers_pins_test.go writes that file from the handlers.
function realShape(key) {
    const lines = fs.readFileSync(path.join(__dirname, '..', '..', 'core-pickers', 'refusal-shapes.txt'), 'utf8').split('\n');
    const at = lines.findIndex((l) => l.split(/\s+/)[0] === key);
    if (at < 0) throw new Error('refusal-shapes.txt has no ' + key);
    return { status: Number(lines[at + 1].trim().split(' ')[0]), json: JSON.parse(JSON.parse(lines[at + 2].trim())) };
}

// The group delete door's 409s: a lane a kanban takes from, active orders
// that take from the group (with needs_force, and by order_ids alone), and
// both in its one line, as the handler writes it.
const DELETE_SOURCES_409 = { status: 409, json: { error: 'Lane LAN-02 is a source of kanban KB-1: removing it drops that source.', needs_force: true, kanbans: ['KB-1'] } };
const DELETE_ORDERS_FORCE_409 = { status: 409, json: { error: '2 orders waiting to take from GRP-A: deleting the group fails them.', needs_force: true, order_ids: [7, 8] } };
const DELETE_ORDERS_409 = { status: 409, json: { error: '2 orders waiting to take from GRP-A: deleting the group fails them.', order_ids: [7, 8] } };
const DELETE_BOTH_409 = realShape('nodegroup.delete.409.needs_force');

// deletePage is the two-lane group, its delete door answering refusal until
// it is posted with force.
function deletePage(refusal) {
    return page(twoLanes(), { posts: { '/api/nodegroup/delete': (u, b) => (b.force ? { json: { ok: true } } : refusal) } });
}

// cardSaying is the open confirm card whose words match re, or null.
function cardSaying(p, re) { return p.d.querySelectorAll('.layer-card').find((c) => re.test(c.textContent)) || null; }

// answerCard presses OK (yes) or Cancel on the card whose words match re.
async function answerCard(p, re, yes) {
    const card = cardSaying(p, re);
    const b = card && (yes ? card.querySelector('[data-layer-ok]') : card.querySelectorAll('button').find((x) => x.textContent.trim() === 'Cancel'));
    if (b) await p.press(b);
    await p.r.advance(0);
}

function toastsOf(p) { return p.d.querySelectorAll('.notice-toast .notice-text').map((t) => t.textContent); }

const GRP_B = tile(50, 'GRP-B', { 'type-code': 'NGRP', synthetic: 'true', 'parent-id': '' });

// ROW_EDGES is a lane as a plant's sits: three slots' points A-1..A-3 a metre
// apart in a line behind the way in W-IN, so a slot tile stands a metre from
// the next; a road rings out of W-IN (R-N, R-E, R-NE, R-SE, R-X), and R-FAR
// lies far down it.
const ROW_EDGES = [
    ['W-IN', 0, 0, 'A-1', 0, -1], ['W-IN', 0, 0, 'A-2', 0, -2], ['W-IN', 0, 0, 'A-3', 0, -3],
    ['W-IN', 0, 0, 'R-N', 0, 2], ['W-IN', 0, 0, 'R-E', 3, 0], ['R-N', 0, 2, 'R-NE', 3, 2], ['R-E', 3, 0, 'R-SE', 6, 0],
    ['R-NE', 3, 2, 'R-X', 6, 2], ['R-SE', 6, 0, 'R-X', 6, 2], ['R-SE', 6, 0, 'R-FAR', 24, 0],
].reduce((out, e) => out.concat([[e[0], e[1], e[2], e[3], e[4], e[5]], [e[3], e[4], e[5], e[0], e[1], e[2]]]), [])
    .map((e) => ({ from_name: e[0], from_x: e[1], from_y: e[2], to_name: e[3], to_x: e[4], to_y: e[5] }));

// MAP_ROWS is Core's answer over ROW_EDGES with R-N picked.
const MAP_ROWS = [
    { name: 'A-1', reason: 'On the lane’s path', kind: 'on-path' }, { name: 'A-2', reason: 'On the lane’s path', kind: 'on-path' },
    { name: 'A-3', reason: 'On the lane’s path', kind: 'on-path' }, { name: 'R-E', reason: 'With R-N, closes both ways out', kind: 'closes-exits' },
    { name: 'R-FAR', reason: '', kind: 'pickable' }, { name: 'R-N', reason: '', kind: 'pickable' }, { name: 'R-NE', reason: '', kind: 'pickable' },
    { name: 'R-SE', reason: '', kind: 'pickable' }, { name: 'R-X', reason: '', kind: 'pickable' }, { name: 'W-IN', reason: 'The lane’s way in', kind: 'way-in' },
];

// mapPage is the one-lane group over ROW_EDGES, its slots standing on A-1..A-3,
// R-N its waiting spot (or those waits); o.edges and o.rows stand in for
// ROW_EDGES and MAP_ROWS.
function mapPage(waits, o) {
    const read = laneRead({ wait_points: waits || ['R-N'], map: { synced: true, line: 'Entered from W-IN.', suggest: null,
        lanes: [{ lane_id: 30, way_in: 'W-IN', path: ['A-1', 'A-2', 'A-3'], differs: false }], spots_missing: [], mark: '' } });
    const p = page(read, { gets: { '/api/map/edges': () => ({ json: (o && o.edges) || ROW_EDGES }) },
        posts: { '/api/nodegroup/wait-spots': () => ({ json: { synced: true, way_in: 'W-IN', rows: (o && o.rows) || MAP_ROWS } }) } });
    [21, 22, 23].forEach((id, i) => { p.d.querySelector('.node-tile[data-id="' + id + '"]').dataset.pointName = 'A-' + (i + 1); });
    return p;
}

// underTiles is the words of every label in the drawing whose box overlaps a
// slot tile's: a character 0.6 of the font size wide, the glyphs from 0.8 of
// it above the baseline to 0.2 below.
function underTiles(g) {
    const n = (el, k) => Number(el.getAttribute(k));
    const tiles = g.querySelectorAll('.grp-map-slot').map((r) => ({ l: n(r, 'x'), t: n(r, 'y'), r: n(r, 'x') + n(r, 'width'), b: n(r, 'y') + n(r, 'height') }));
    return g.querySelectorAll('text').filter((t) => !t.classList.contains('grp-map-slot-name')).filter((t) => {
        const s = n(t, 'font-size'), w = t.textContent.length * s * 0.6, x = n(t, 'x'), y = n(t, 'y');
        const a = t.getAttribute('text-anchor');
        const l = a === 'middle' ? x - w / 2 : a === 'end' ? x - w : x;
        return tiles.some((k) => l < k.r && l + w > k.l && y - 0.8 * s < k.b && y + 0.2 * s > k.t);
    }).map((t) => t.textContent);
}
function labelled(g, words) { return g.querySelectorAll('text').some((t) => t.textContent === words); }

// reasonLines is the reason under (or over) the point name's label: the note
// lines at the name's x and anchor, each a line from the one before, starting
// next to the name, in order down the map.
function reasonLines(g, name) {
    const n = (el, k) => Number(el.getAttribute(k));
    const head = g.querySelectorAll('text').find((t) => t.textContent === name && !t.classList.contains('grp-map-slot-name'));
    if (!head) return [];
    const mine = g.querySelectorAll('text').filter((t) => t === head || (t.classList.contains('grp-map-note')
        && n(t, 'x') === n(head, 'x') && t.getAttribute('text-anchor') === head.getAttribute('text-anchor')));
    mine.sort((a, b) => n(a, 'y') - n(b, 'y'));
    // The run of lines holding the name, each within a line and a half of the next.
    let i = mine.indexOf(head), lo = i, hi = i;
    const near = (a, b) => Math.abs(n(a, 'y') - n(b, 'y')) <= 1.5 * Math.max(n(a, 'font-size'), n(b, 'font-size'));
    while (lo > 0 && near(mine[lo - 1], mine[lo])) lo--;
    while (hi < mine.length - 1 && near(mine[hi], mine[hi + 1])) hi++;
    return mine.slice(lo, hi + 1).filter((t) => t !== head).map((t) => t.textContent);
}

// notBeside is the names of the points whose name sits farther from its own
// point than twice its own size: not beside it (edges' points, at x, -y).
function notBeside(g, edges) {
    const n = (el, k) => Number(el.getAttribute(k));
    const at = {};
    (edges || ROW_EDGES).forEach((e) => { at[e.from_name] = [e.from_x, -e.from_y]; });
    return g.querySelectorAll('text').filter((t) => at[t.textContent] && !t.classList.contains('grp-map-slot-name')).filter((t) => {
        const s = n(t, 'font-size'), w = t.textContent.length * s * 0.6, x = n(t, 'x'), y = n(t, 'y');
        const a = t.getAttribute('text-anchor');
        const l = a === 'middle' ? x - w / 2 : a === 'end' ? x - w : x;
        const p = at[t.textContent];
        return Math.hypot(Math.max(l - p[0], 0, p[0] - l - w), Math.max(y - 0.8 * s - p[1], 0, p[1] - y - 0.2 * s)) > 2 * s;
    }).map((t) => t.textContent);
}

// tilesOverlap is the pairs of slot tiles in the drawing that overlap.
function tilesOverlap(g) {
    const n = (el, k) => Number(el.getAttribute(k));
    const t = g.querySelectorAll('.grp-map-slot').map((r) => ({ l: n(r, 'x'), t: n(r, 'y'), r: n(r, 'x') + n(r, 'width'), b: n(r, 'y') + n(r, 'height') }));
    const out = [];
    t.forEach((a, i) => t.forEach((b, j) => { if (i < j && a.l < b.r && a.r > b.l && a.t < b.b && a.b > b.t) out.push(i + '/' + j); }));
    return out;
}

// onAisles is the words of every label in the drawing that an aisle of
// ROW_EDGES (drawn at x, -y) passes through, sampled along each aisle.
function onAisles(g) {
    const n = (el, k) => Number(el.getAttribute(k));
    return g.querySelectorAll('text').filter((t) => !t.classList.contains('grp-map-slot-name')).filter((t) => {
        const sz = n(t, 'font-size'), w = t.textContent.length * sz * 0.6, x = n(t, 'x'), y = n(t, 'y');
        const a = t.getAttribute('text-anchor');
        const l = a === 'middle' ? x - w / 2 : a === 'end' ? x - w : x;
        return ROW_EDGES.some((e) => {
            for (let k = 0; k <= 40; k++) {
                const px = e.from_x + (e.to_x - e.from_x) * k / 40, py = -(e.from_y + (e.to_y - e.from_y) * k / 40);
                if (px > l && px < l + w && py > y - 0.8 * sz && py < y + 0.2 * sz) return true;
            }
            return false;
        });
    }).map((t) => t.textContent);
}

// misattributed is the names of the points whose label sits nearer another
// point's mark than its own: a reader takes it for that point's. A label's
// box is read as underTiles reads it; the points are edges' (drawn at x, -y).
function misattributed(g, edges) {
    const n = (el, k) => Number(el.getAttribute(k));
    const at = {};
    (edges || ROW_EDGES).forEach((e) => { at[e.from_name] = [e.from_x, -e.from_y]; });
    const marks = g.querySelectorAll('circle').map((c) => [n(c, 'cx'), n(c, 'cy')]);
    return g.querySelectorAll('text').filter((t) => at[t.textContent] && !t.classList.contains('grp-map-slot-name')).filter((t) => {
        const s = n(t, 'font-size'), w = t.textContent.length * s * 0.6, x = n(t, 'x'), y = n(t, 'y');
        const a = t.getAttribute('text-anchor');
        const l = a === 'middle' ? x - w / 2 : a === 'end' ? x - w : x;
        const gap = (p) => Math.hypot(Math.max(l - p[0], 0, p[0] - l - w), Math.max(y - 0.8 * s - p[1], 0, p[1] - y - 0.2 * s));
        const own = gap(at[t.textContent]);
        return marks.some((m) => gap(m) < own - 1e-9);
    }).map((t) => t.textContent);
}

(async () => {
    console.log('open reads the group once, and an untouched Save sends nothing');
    {
        const p = page(flatRead());
        await p.open();
        same('open: one read', p.sent(), ['GET /api/nodegroup/layout?id=12']);
        check('the foot bar says nothing changed', /No unsaved changes/.test(p.text()), p.text());
        check('Save is off', !p.saveOn());
        await p.save();
        same('an untouched Save: no request', p.sent(), ['GET /api/nodegroup/layout?id=12']);
    }

    console.log('one field: the settings door gets that field alone, and nothing reloads');
    {
        const p = page(flatRead());
        await p.open();
        await p.press(p.btn('Oldest it can reach'));
        check('Save is on', p.saveOn());
        check('the foot bar says so', /Unsaved changes/.test(p.text()));
        await p.save();
        same('the post', p.posted('/api/nodegroup/settings'), [{ group_id: 12, retrieve_algorithm: 'COST' }]);
        same('the requests: the post, then one read back', p.sent().slice(1),
            ['POST /api/nodegroup/settings', 'GET /api/nodegroup/layout?id=12']);
        same('no reload', p.r.reloads, 0);
        same('nothing else is posted', p.r.requests.filter((q) => q.init && q.init.method === 'POST').length, 1);
    }

    console.log('the display name alone, never the tile\'s name, type or parent');
    {
        const p = page(flatRead());
        await p.open();
        await p.type(p.root().querySelector('[data-gs-field="display_name"]'), 'Buffer A');
        await p.save();
        same('the post', p.posted('/api/nodegroup/settings'), [{ group_id: 12, display_name: 'Buffer A' }]);
    }

    console.log('what the pop-up no longer draws');
    {
        const p = page(flatRead());
        await p.open();
        const t = p.text();
        check('no ASRS tick', !/ASRS/i.test(t), t);
        check('no algorithm codes', !/\b(FIFO|COST|FAVL|LKND|DPTH)\b/.test(t), t);
        check('no comma box while a map is synced', !p.root().querySelector('[data-gs-field="wait_typed"]'));
        check('no kanban note', !/Inert for empty pulls/.test(t));
        check('the group is deleted as a group', !!p.btn('Delete group…') && !/Delete Node/.test(t));
        check('Empty carts out is the fixed line', /Empty carts outRight height, then easiest to reach\./.test(t), t);
        check('Make it a lane is offered for the row the map shows', !!p.btn('Make it a lane'));
        check('no override rows', !p.root().querySelector('[data-lane-id]'));
    }

    console.log('a one-lane group: one bin type, three fixed lines, no choice of cart order');
    {
        const p = page(laneRead());
        await p.open();
        const t = p.text();
        check('one bin type', /One lane holds one bin type\./.test(t) && !!p.btn('BT-A ▾'), t);
        check('the section word stays front first', /Cart orderfront first/.test(t), t);
        check('full carts out from the front', /Full carts outFrom the front of the lane\./.test(t), t);
        check('empty carts out by height, then reach', /Empty carts outRight height, then easiest to reach\./.test(t), t);
        check('put away to the back', /Putting awayTo the back of the lane\./.test(t), t);
        check('no segments', !p.root().querySelector('.set-seg'));
        check('the rail runs Front to Back', /Front.*SPOT-1.*1.*SPOT-3.*3.*Back/.test(t), t);
        check('the hint under Waiting spots', /One per robot sent at once\./.test(t));
    }

    console.log('the layout door: the whole layout against the version read; a refusal is said and kept');
    {
        const p = page(laneRead(), { posts: { '/api/nodegroup/layout': () => ({ status: 409, json: { error: 'Changed since you opened it.' } }) } });
        await p.open();
        await p.press(p.btn('Reverse'));
        await p.save();
        same('the post', p.posted('/api/nodegroup/layout'),
            [{ group_id: 12, was: 'v1', direct: [], lanes: [{ id: 30, name: 'LAN-01', slots: [23, 22, 21] }], wait_points: ['P-W1'] }]);
        check('the refusal is on screen', /Not saved\. Changed since you opened it\./.test(p.text()), p.text());
        check('the change is kept', p.saveOn() && /SPOT-3.*SPOT-1/.test(p.text()));
        same('no read back after a refusal', p.sent().filter((s) => /^GET \/api\/nodegroup\/layout/.test(s)).length, 1);
    }

    console.log('an order issued while the layout saved: said once, on the one notice, which stays');
    {
        // Every notice is read, not only the ones kept up: the issued line
        // takes the place of "Saved" (or "Lane … made"), it is not beside it.
        const notices = (x) => x.d.querySelectorAll('.notice-toast').map((t) => (t.classList.contains('is-sticky') ? 'kept: ' : '') + t.querySelector('.notice-text').textContent);
        const issued = realShape('layout.200.issued');
        const p = page(laneRead(), { posts: { '/api/nodegroup/layout': () => issued } });
        await p.open();
        await p.press(p.btn('Reverse'));
        await p.save();
        same('the pop-up: the door\'s line, the one notice, kept up', notices(p), ['kept: ' + issued.json.issued]);
        check('saved: nothing left unsaved', !p.saveOn() && /No unsaved changes/.test(p.text()), p.text());

        const q = page(flatRead(), { posts: { '/api/nodegroup/layout': () => issued } });
        await q.open();
        await q.press(q.btn('Make it a lane'));
        const form = q.d.querySelector('#lane-form-body');
        await q.press(q.btn('BT-B ▾', form) || q.btn('Choose ▾', form));
        const row = q.d.querySelectorAll('#lane-form-body .picker-row').find((x) => /BT-B/.test(x.textContent));
        if (row) await q.press(row);
        await q.press(q.btn('Make lane', form));
        await q.r.advance(0);
        same('Make it a lane: the door\'s line, the one notice, kept up', notices(q), ['kept: ' + issued.json.issued]);
        same('a save with no issued line: the plain notice as before', await (async () => {
            const r = page(laneRead());
            await r.open();
            await r.press(r.btn('Reverse'));
            await r.save();
            return notices(r);
        })(), ['Saved']);
    }

    console.log('a waiting spot taken off goes with the layout, against the group');
    {
        const p = page(laneRead());
        await p.open();
        await p.press(p.root().querySelector('[data-gs="unspot"]'));
        await p.save();
        same('the post', p.posted('/api/nodegroup/layout').map((b) => [b.group_id, b.wait_points]), [[12, []]]);
    }

    console.log('the kanban door posts the supports read and never re-derives them');
    {
        const p = page(flatRead());
        await p.open();
        await p.press(p.btn('Set up…'));
        await p.r.advance(0);
        check('the editor is open under Kanban', !p.d.querySelector('#nf-kanban').classList.contains('hide'));
        check('opened untouched: nothing to save', !p.saveOn());
        const strict = p.d.querySelector('#nf-kanban-strict');
        strict.checked = true;
        strict.dispatchEvent(new Event('change', { bubbles: true }));
        await p.r.advance(0);
        await p.save();
        same('one KanbanSave, the supports as read, none re-derived', p.posted('/api/nodes/kanban/save'),
            [{ group_node_id: 12, was_supports: [1, 2], strict_sourcing: true }]);
        same('no per-part kanban post', p.sent().filter((s) => /^POST .*kanban\/(settings|supports|sources|level)/.test(s)), []);
        same('a kanban save is read back once', p.sent().filter((s) => /^GET \/api\/nodegroup\/layout/.test(s)).length, 2);
        p.d.body.dispatchEvent(new Event('keydown', { bubbles: true, cancelable: true, key: 'Escape' }));
        await p.r.advance(0);
        check('Escape after a save closes without asking', !p.d.querySelectorAll('.layer-msg').find((m) => /Discard the changes\?/.test(m.textContent))
            && !p.d.querySelector('#group-modal').classList.contains('active'));
    }

    console.log('the Kanban title: the state words the read answers, again after a kanban save');
    {
        let saved = false;
        const p = page(flatRead(), {
            gets: { '/api/nodegroup/layout': () => ({ json: flatRead({ kanban: { state: saved ? '1 level' : 'no level set' } }) }) },
            posts: { '/api/nodes/kanban/save': () => { saved = true; return { json: { ok: true } }; } },
        });
        await p.open();
        const title = () => p.root().querySelector('.grp-kanban-head').textContent;
        check('the title says no level is set', /Kanban\s*no level set/.test(title()), title());
        await p.press(p.btn('Set up…'));
        await p.r.advance(0);
        const strict = p.d.querySelector('#nf-kanban-strict');
        strict.checked = true;
        strict.dispatchEvent(new Event('change', { bubbles: true }));
        await p.r.advance(0);
        await p.save();
        check('the title reads the levels saved', /Kanban\s*1 level/.test(title()), title());
    }

    console.log('the kanban door: answered no to "Save anyway?", nothing is saved and the change is kept');
    {
        const p = page(flatRead(), { posts: { '/api/nodes/kanban/save': (u, b) => (b.force ? { json: { ok: true } }
            : { status: 409, json: { error: '2 carriers are standing in GRP-A', needs_force: true, drain: [] } }) } });
        await p.open();
        await p.press(p.btn('Set up…'));
        await p.r.advance(0);
        const strict = p.d.querySelector('#nf-kanban-strict');
        strict.checked = true;
        strict.dispatchEvent(new Event('change', { bubbles: true }));
        await p.r.advance(0);
        await p.save();
        const ask = p.d.querySelectorAll('button').find((b) => b.textContent.trim() === 'Cancel' && b.closest('.layer-card'));
        check('the question is asked', !!ask && /2 carriers are standing in GRP-A/.test(ask.closest('.layer-card').textContent));
        if (ask) await p.press(ask);
        await p.r.advance(0);
        same('one post, none forced', p.posted('/api/nodes/kanban/save').map((b) => !!b.force), [false]);
        check('answered no: not saved, said', /Not saved\. You answered no\./.test(p.text()), p.text());
        check('answered no: the change is kept', p.saveOn() && strict.checked);
    }

    console.log('a partly covered process says what is stored');
    {
        const p = page(flatRead());
        await p.open();
        await p.press(p.btn('Set up…'));
        await p.r.advance(0);
        const sup = p.d.querySelector('#nf-kanban-supports').textContent;
        check('two of its three positions are saved, said', /POS-1, POS-2, POS-3 · 2 of 3 saved/.test(sup), sup);
    }

    console.log('ranked by driving distance, from each spot to the way in: a reason greys');
    {
        const p = page(laneRead());
        await p.open();
        const scene = await p.map.loadScene();
        const r = p.map.rankSpots(scene, ['P-IN'], [{ name: 'P-3' }, { name: 'P-FAR' }, { name: 'P-1' }, { name: 'P-OFF' }, { name: 'P-2', reason: 'On the lane’s path' }], []);
        same('order', r.rows.map((x) => x.value), ['P-FAR', 'P-3', 'P-2', 'P-1', 'P-OFF']);
        same('P-FAR drives straight to the way in', r.rows[0].note, '1 m');
        same('P-1 is near by line, far by road (the way round)', r.rows[3].note, '22 m');
        same('a reason greys its row', r.rows[2].reason, 'On the lane’s path');
        same('a spot on no row is not ranked', r.rows[4].note, '');
        const s = p.map.rankSpots(scene, ['P-1'], [{ name: 'P-2' }], []);
        same('from the spot: P-2 drives to P-1 the long way round, nothing by line', [s.straight, s.rows[0].note], [false, '22 m']);
    }

    console.log('the waiting spots are measured as a robot drives, from the spot to the way in; Core\'s no-route rows say so, after the rest');
    {
        const p = page(laneRead(), { gets: { '/api/map/edges': () => ({ json: LINE_EDGES }) } });
        await p.open();
        const scene = await p.map.loadScene();
        const rows = [{ name: 'Q-0', reason: 'The lane’s way in', kind: 'way-in' }, { name: 'Q-N', reason: '', kind: 'no-route' }, { name: 'Q-X', reason: '', kind: 'pickable' }];
        for (let i = 1; i <= 44; i++) rows.push({ name: 'Q-' + i, reason: '', kind: 'pickable' });
        const r = p.map.rankSpots(scene, ['Q-0'], rows, ['Q-N'], 1);
        const note = (n) => (r.rows.find((x) => x.value === n) || {}).note;
        // The nearest 40 by straight line, Core's no-route left out, are
        // searched: Q-0 (itself), Q-X and Q-1..Q-38.
        same('driven from the spot to the way in', [note('Q-1'), note('Q-38')], ['1 m', '38 m']);
        same('past the nearest 40: straight line, said', [note('Q-39'), r.straight], ['39 m, straight line', true]);
        same('searched, no route found: no distance, never straight line', note('Q-X'), '');
        same('Core\'s no-route: said, never straight line (picked)', note('Q-N'), 'no route to the lane');
        same('driven, then the rest by line, then no route, then the way in', r.rows.map((x) => x.value).slice(36),
            ['Q-37', 'Q-38', 'Q-X', 'Q-39', 'Q-40', 'Q-41', 'Q-42', 'Q-43', 'Q-44', 'Q-N', 'Q-0']);
        const searched = Object.keys(p.r.load('/static/shared/scene-net.js').sceneNet(scene).routes).map((k) => k.split('\u0000'));
        same('one search per spot driven, each to the way in, none from Core\'s no-route', [searched.length, searched.every((k) => k[1] === 'Q-0'),
            searched.some((k) => k[0] === 'Q-N')], [38, true, false]);
        same('several lanes: to a lane (not picked)', p.map.rankSpots(scene, ['Q-0'], [{ name: 'Q-N', reason: '', kind: 'no-route' }], [], 2).rows[0].note,
            'no route to a lane');
    }

    console.log('Waiting spots Add…: Core\'s no-route row says so, for the lanes asked about; the head says where the straight line starts');
    {
        const rows = [{ name: 'Q-N', reason: '', kind: 'no-route' }];
        for (let i = 1; i <= 44; i++) rows.push({ name: 'Q-' + i, reason: '', kind: 'pickable' });
        for (const [kind, read, want] of [['one lane', laneRead(), 'no route to the lane'], ['two lanes', twoLanes(), 'no route to a lane']]) {
            const p = page(read, { gets: { '/api/map/edges': () => ({ json: LINE_EDGES }) },
                posts: { '/api/nodegroup/wait-spots': () => ({ json: { synced: true, way_in: 'Q-0', rows } }) } });
            await p.open();
            await p.press(p.root().querySelector('[data-gs="spots"]'));
            await p.r.advance(0);
            const pop = p.root().querySelector('.grp-pop');
            const row = pop.querySelectorAll('.picker-row').find((x) => x.getAttribute('data-value') === 'Q-N');
            same('Core\'s no-route row, in the list (' + kind + ')', row && row.querySelector('.picker-note') && row.querySelector('.picker-note').textContent, want);
            check('the head: straight line past the nearest 40 (' + kind + ')',
                /Nearest the way in, Q-0, first\. Straight line past the nearest 40\. One per robot sent at once\./.test(pop.textContent), pop.textContent.slice(0, 160));
        }
    }

    console.log('Waiting spots Add…: Core is asked with the layout, and the list ranks from its way in');
    {
        const asked = [];
        const p = page(laneRead(), { posts: { '/api/nodegroup/wait-spots': (u, b) => { asked.push(b); return { json: { synced: true, way_in: 'P-IN', rows: [{ name: 'P-2' }, { name: 'P-1' }, { name: 'P-IN', reason: 'The lane’s way in' }] } }; } } });
        await p.open();
        await p.press(p.btn('Add…'));
        await p.r.advance(0);
        same('asked with the picked and the lanes', asked[0], { group_id: 12, picked: ['P-W1'], lanes: [{ id: 30, name: 'LAN-01', slots: [21, 22, 23] }] });
        const pop = p.root().querySelector('.grp-pop');
        check('the head names the way in', /Nearest the way in, P-IN, first\. One per robot sent at once\./.test(pop.textContent), pop.textContent);
    }

    console.log('Show on map: the group drawn over the aisles, its slots, waiting spots and way in');
    {
        const p = page(laneRead({ wait_points: ['P-FAR'] }), { posts: { '/api/nodegroup/wait-spots': () => ({ json: {
            synced: true, way_in: 'P-IN', rows: [{ name: 'P-FAR', reason: '', kind: 'pickable' }, { name: 'P-4', reason: '', kind: 'pickable' },
            { name: 'P-2', reason: 'On the lane\u2019s path', kind: 'on-path' }, { name: 'P-3', reason: 'On the lane\u2019s path', kind: 'on-path' },
            { name: 'P-5', reason: 'With P-FAR, closes the way out', kind: 'closes-exits' }] } }) } });
        // The slots stand on the map's points, as a tile's point name says.
        [21, 22, 23].forEach((id, i) => p.d.querySelector('.node-tile[data-id="' + id + '"]').dataset.pointName = 'P-' + (i + 1));
        await p.open();
        await p.press(p.btn('Show on map'));
        await p.r.advance(0);
        const g = p.d.querySelector('#group-map-host [data-layer="group"]');
        same('the title', p.d.querySelector('#group-map-title').textContent, 'GRP-A on the map');
        check('drawn', !!g, p.d.querySelector('#group-map-host').textContent);
        if (g) {
            same('three slots', g.querySelectorAll('.grp-map-slot').length, 3);
            same('the waiting spot', g.querySelectorAll('.grp-map-wait').length, 1);
            same('a spot Core would take, and one it would refuse', [g.querySelectorAll('.grp-map-can').length, g.querySelectorAll('.grp-map-cannot').length], [1, 1]);
            check('the lane\u2019s path is the slots\u2019, not drawn again', !/On the lane/.test(g.textContent), g.textContent);
            check('the way in, said', /Way in/.test(g.textContent), g.textContent);
        }
    }

    console.log('Make it a lane writes the layout door, and the pop-up reads the group back');
    {
        const p = page(flatRead());
        await p.open();
        await p.press(p.btn('Make it a lane'));
        await p.r.advance(0);
        const form = p.d.querySelector('#lane-form-body');
        check('the form says the slots and the way in', /3 slots · entered from P-IN/.test(form.textContent), form.textContent);
        await p.press(p.btn('BT-B ▾', form) || p.btn('Choose ▾', form));
        const row = p.d.querySelectorAll('#lane-form-body .picker-row').find((x) => /BT-B/.test(x.textContent));
        if (row) await p.press(row);
        await p.press(p.btn('Make lane', form));
        await p.r.advance(0);
        same('the post', p.posted('/api/nodegroup/layout').map((b) => [b.was, b.direct, b.lanes, b.bin_type_id]),
            [['v1', [], [{ id: 0, name: 'LAN-01', slots: [21, 22, 23] }], 2]]);
        same('then the group is read again', p.sent().filter((s) => /^GET \/api\/nodegroup\/layout/.test(s)).length, 2);
    }

    console.log('Make it a lane: the bin type list opens under its button, inside the form');
    {
        // The lane form as the browser lays it out (the re-shoot's boxes):
        // its modal 240 to 1120 across, 362 to 1138 down; Choose at 578, 627.
        const p = page(flatRead());
        await p.open();
        await p.press(p.btn('Make it a lane'));
        await p.r.advance(0);
        const form = p.d.querySelector('#lane-form-body');
        const undo = boxes(p, (el) => {
            if (el.classList.contains('modal')) return { left: 240, top: 362, width: 880, height: 776 };
            if (el.classList.contains('grp-pop')) return { left: 0, top: 0, width: 300, height: 300 };
            if (el.getAttribute('data-lf') === 'bin') return { left: 578, top: 627, width: 89, height: 35 };
            return null;
        });
        await p.press(p.btn('Choose ▾', form));
        const pop = form.querySelector('[data-lf-pop]');
        same('the bin type list opens under its button, inside the form', [pop.hidden, pop.style.left, pop.style.top, pop.style.bottom, pop.style.maxHeight],
            [false, '578px', '666px', 'auto', '360px']);
        undo();
    }

    console.log('the next layout save after a lane is made names the lane by its id, against the new version');
    {
        let made = false;
        const p = page(flatRead(), {
            gets: { '/api/nodegroup/layout': () => ({ json: made ? laneRead({ version: 'v2' }) : flatRead() }) },
            posts: { '/api/nodegroup/layout': () => { const first = !made; made = true;
                return { json: { ok: true, version: first ? 'v2' : 'v3', lanes_made: first ? [30] : [] } }; } },
        });
        await p.open();
        await p.press(p.btn('Make it a lane'));
        await p.r.advance(0);
        const form = p.d.querySelector('#lane-form-body');
        await p.press(p.btn('Choose ▾', form));
        const row = p.d.querySelectorAll('#lane-form-body .picker-row').find((x) => /BT-B/.test(x.textContent));
        if (row) await p.press(row);
        await p.press(p.btn('Make lane', form));
        await p.r.advance(0);
        await p.press(p.btn('Reverse'));
        await p.save();
        const posts = p.posted('/api/nodegroup/layout');
        same('the second post: the made lane by its id, was the new version', posts.slice(1).map((b) => [b.was, b.lanes.map((l) => l.id)]),
            [['v2', [30]]]);
        check('no lane is made twice', posts.slice(1).every((b) => b.lanes.every((l) => l.id !== 0)));
    }

    console.log('a lane made whose read back fails: the next form posts the version read, which the door refuses');
    {
        let reads = 0;
        const p = page(flatRead(), {
            gets: { '/api/nodegroup/layout': () => (reads++ ? { status: 500, json: { error: 'down' } } : { json: flatRead() }) },
            posts: { '/api/nodegroup/layout': () => ({ json: { ok: true, version: 'v2', lanes_made: [30] } }) },
        });
        await p.open();
        for (let i = 0; i < 2; i++) {
            await p.press(p.btn('Make it a lane'));
            await p.r.advance(0);
            const form = p.d.querySelector('#lane-form-body');
            await p.press(p.btn('Choose ▾', form));
            const row = p.d.querySelectorAll('#lane-form-body .picker-row').find((x) => /BT-B/.test(x.textContent));
            if (row) await p.press(row);
            await p.press(p.btn('Make lane', form));
            await p.r.advance(0);
        }
        same('both posts carry the version read (v1): no second lane against v2', p.posted('/api/nodegroup/layout').map((b) => b.was), ['v1', 'v1']);
    }

    console.log('a waiting spot the map lacks is said in the Lanes title, with lanes or none');
    {
        const gone = (m) => Object.assign({}, m, { spots_missing: ['P-GONE'], mark: 'spot-missing' });
        const cases = [
            ['separate spots', flatRead({ wait_points: ['P-GONE'], map: gone({ synced: true, line: '3 spots, each reached on its own.', suggest: null, lanes: [] }) }),
                /Lanesnone · waiting spot not on map/],
            ['a row the map shows', flatRead({ wait_points: ['P-GONE'], map: gone(flatRead().map) }), /Lanesnone · map shows one row · waiting spot not on map/],
            ['one lane', laneRead({ wait_points: ['P-GONE'], map: gone(laneRead().map) }), /Lanes1 lane · 3 slots · waiting spot not on map/],
        ];
        for (const c of cases) {
            const p = page(c[1]);
            await p.open();
            check(c[0] + ': said', c[2].test(p.text()), p.text().slice(0, 240));
        }
    }

    console.log('a waiting spot with no route to the lane (one lane) or to a lane (several): said in the Lanes title, the card\'s one badge (Core\'s kind)');
    {
        // Core's list and mark, as the GET answers SYN-SIDE as it stands (its
        // lane read back to front, LM50 with no route to LM41): the screen
        // reads the list and the kind, no reason's words; the lanes Core read
        // say whether it is the lane or a lane.
        const noRoute = (m, extra) => Object.assign({}, m, { spots_no_route: ['LM50'], mark: 'spot-no-route' }, extra || {});
        const twoRead = () => { const r = twoLanes(); r.map = Object.assign({}, r.map, { lanes: [{ lane_id: 30, way_in: 'P-IN', path: [], differs: false },
            { lane_id: 31, way_in: 'P-IN', path: [], differs: false }] }); return r; };
        const lanesCnt = (p) => [...p.d.querySelectorAll('#group-modal .set-sect')].find((s) => s.querySelector('h2') && s.querySelector('h2').textContent === 'Lanes').querySelector('.set-cnt');
        const chips = (p) => p.d.querySelectorAll('#group-modal .grp-spot-chips .set-chip').map((c) => [c.textContent.replace('×', '').trim(), c.classList.contains('warn')]);
        for (const [kind, read, want] of [
            ['one lane', laneRead({ wait_points: ['LM50', 'P-W1'], map: noRoute(laneRead().map) }), '1 lane · 3 slots · waiting spot has no route to the lane'],
            ['one lane the map reads another way too', laneRead({ wait_points: ['LM50', 'P-W1'],
                map: noRoute(laneRead().map, { lanes: [{ lane_id: 30, way_in: 'W-IN', path: [], differs: true }] }) }),
                '1 lane · 3 slots · map differs · waiting spot has no route to the lane'],
            ['two lanes', Object.assign(twoRead(), { wait_points: ['LM50', 'P-W1'] }, { map: noRoute(twoRead().map) }),
                '2 lanes · 3 slots · waiting spot has no route to a lane'],
        ]) {
            const p = page(read);
            await p.open();
            const c = lanesCnt(p);
            same('the Lanes title (' + kind + ')', c && [c.textContent, c.classList.contains('warn')], [want, true]);
            same('the chip of the spot Core lists warns, no other (' + kind + ')', chips(p), [['LM50', true], ['P-W1', false]]);
        }
        {
            // A tick in the picker draws the chips again: Core's list still
            // says which of them warns, until a save reads it again.
            const p = page(laneRead({ wait_points: ['LM50', 'P-W1'], map: noRoute(laneRead().map) }), { posts: { '/api/nodegroup/wait-spots': () => ({ json: { synced: true, way_in: 'P-IN',
                rows: [{ name: 'P-2', reason: '', kind: 'pickable' }, { name: 'P-W1', reason: '', kind: 'pickable' }, { name: 'LM50', reason: '', kind: 'pickable' }] } }) } });
            await p.open();
            await p.press(p.btn('Add…'));
            await p.r.advance(0);
            const row = p.root().querySelectorAll('.grp-pop .picker-row').find((x) => x.getAttribute('data-value') === 'P-2');
            if (row) await p.press(row);
            same('after a tick: the listed spot still warns, the new one does not', chips(p), [['LM50', true], ['P-W1', false], ['P-2', false]]);
        }
        const css = fs.readFileSync(path.join(REPO, 'shingo-core', 'www', 'static', 'style.css'), 'utf8');
        check('the chip\'s warning has a rule: the warning ink', /\.set-ui \.set-chip\.warn\s*\{[^}]*color:\s*var\(--chip-ink-near\)/.test(css));
        for (const [kind, read, want] of [
            ['one lane', laneRead({ wait_points: ['LM50'] }), 'Waiting spot has no route to the lane'],
            ['two lanes', Object.assign(twoRead(), { wait_points: ['LM50'] }), 'Waiting spot has no route to a lane'],
        ]) {
            const p = page(laneRead());
            p.r.load('/static/pages/nodes-supermarket.js');
            p.d.dispatchEvent(new Event('DOMContentLoaded'));
            await p.r.advance(0);
            read.map = noRoute(read.map);
            p.d.dispatchEvent(new Event('nodegroup:changed', { detail: { id: 12, read } }));
            await p.r.advance(0);
            const card = p.d.querySelector('.smkt-group[data-smkt-id="12"]');
            same('the card: one badge, for Core\'s kind (' + kind + ')', card.querySelectorAll('.badge').map((b) => b.textContent), [want]);
        }
    }

    console.log('Make it a lane with no separate spots (the card\'s + Add lane): said in the form, Make lane off');
    {
        const read = flatRead({ direct: [], map: { synced: false, line: '', suggest: null, lanes: [], spots_missing: [] } });
        const p = page(read);
        await p.open();
        check('the pop-up offers no lane to make', !p.btn('Add a lane') && !p.btn('Make it a lane'));
        check('no map synced: the Map row says to sync it', /MapSync the map to check the layout\./.test(p.text()), p.text());
        check('no map synced: typed spots, said', /Typed names are not checked until a map is synced\./.test(p.text()));
        p.map.openLaneForm(12, read, null);
        await p.r.advance(0);
        const form = p.d.querySelector('#lane-form-body');
        check('said on open', /No separate spots to make a lane of\./.test(form.textContent), form.textContent);
        check('Make lane is off', p.btn('Make lane', form).hasAttribute('disabled'));
        await p.press(p.btn('Make lane', form));
        same('nothing posted', p.posted('/api/nodegroup/layout'), []);
    }

    console.log('the card is drawn again from a read: no reload, Front and Back, the badge only for an exception');
    {
        const p = page(laneRead());
        p.r.load('/static/pages/nodes-supermarket.js');
        p.d.dispatchEvent(new Event('DOMContentLoaded'));
        await p.r.advance(0);
        const card = () => p.d.querySelector('.smkt-group[data-smkt-id="12"]');
        check('the card is drawn', !!card());
        check('no badge for a group the map agrees with', !card().querySelector('.badge'));
        p.d.dispatchEvent(new Event('nodegroup:changed', { detail: { id: 12, read: laneRead() } }));
        await p.r.advance(0);
        const t = card().textContent;
        check('the lane, Front to Back, with depths', /LAN-01 \(3\)FrontSPOT-11SPOT-22SPOT-33Back/.test(t), t);
        check('SPOT-9 stays ungrouped', p.d.querySelector('#tile-grid').contains(p.d.querySelector('.node-tile[data-id="40"]')));
        p.d.dispatchEvent(new Event('nodegroup:changed', { detail: { id: 12, read: flatRead() } }));
        await p.r.advance(0);
        check('a row the map shows: the badge', /Map shows a row/.test(card().textContent), card().textContent);
        // The mark is Core's (the read's map.mark): the card works out none.
        const spotOff = laneRead();
        spotOff.map.mark = 'spot-missing';
        p.d.dispatchEvent(new Event('nodegroup:changed', { detail: { id: 12, read: spotOff } }));
        await p.r.advance(0);
        check('the mark Core reads is the badge', /Waiting spot not on map/.test(card().textContent), card().textContent);
        same('no reload', p.r.reloads, 0);
    }

    console.log('the popover stays inside the modal, and a tick reaches the field as it is ticked');
    {
        const p = page(laneRead(), { posts: { '/api/nodegroup/wait-spots': () => ({ json: { synced: true, way_in: 'P-IN', rows: SPOT_ROWS } }) } });
        let undo = boxes(p, popBoxes(795));
        await p.open();
        await p.press(p.btn('Add…'));
        await p.r.advance(0);
        const pop = p.root().querySelector('.grp-pop');
        const at = () => [pop.style.left, pop.style.top, pop.style.bottom, pop.style.maxHeight];
        // Add… low in the modal: 288 below it, 413 above. The popover is 420
        // wide, the modal's right edge 1120 less 8.
        same('the popover stays inside the modal: moved left of its button, over it where the room is', at(), ['692px', 'auto', '709px', '360px']);
        const row = pop.querySelectorAll('.picker-row').find((x) => x.getAttribute('data-value') === 'P-2');
        await p.press(row);
        same('a tick reaches the field: its chip, while the list is open', chipsOf(p), ['P-W1', 'P-2']);
        same('a tick reaches the field: and the bar counts it', barOf(p), 'Unsaved changes');
        check('a tick reaches the field: the list stays open', !pop.hidden);
        await escape(p);
        same('on the close: the chips as ticked', chipsOf(p), ['P-W1', 'P-2']);
        undo();
        undo = boxes(p, popBoxes(500));
        await p.press(p.btn('Add…'));
        await p.r.advance(0);
        same('the popover stays inside the modal: under Add… where the room is', at(), ['692px', '539px', 'auto', '360px']);
        undo();
    }

    console.log('the spot lists: the way in and the path after the rest, by Core\'s kind');
    {
        const p = page(laneRead(), { posts: { '/api/nodegroup/wait-spots': () => ({ json: { synced: true, way_in: 'P-IN', rows: KIND_ROWS } }) } });
        await p.open();
        const scene = await p.map.loadScene();
        const order = (rows) => p.map.rankSpots(scene, ['P-IN'], rows, []).rows.map((x) => x.value);
        // By drive to P-IN: P-IN 0 m, P-FAR 1, P-3 18, P-2 20, P-1 22.
        same('the way in and the path after the rest: each part by drive', order(KIND_ROWS), ['P-FAR', 'P-3', 'P-2', 'P-IN', 'P-1']);
        same('by kind, never by the words: a path\'s words on a row Core may give', order(KIND_ROWS.map((r) => (r.name === 'P-1' ? Object.assign({}, r, { kind: 'pickable' }) : r))),
            ['P-FAR', 'P-3', 'P-2', 'P-1', 'P-IN']);
        await p.press(p.btn('Add…'));
        await p.r.advance(0);
        same('the way in and the path after the rest: in the pop-up\'s Add…', p.root().querySelectorAll('.grp-pop .picker-row').map((x) => x.getAttribute('data-value')),
            ['P-FAR', 'P-3', 'P-2', 'P-IN', 'P-1']);
        const f = page(flatRead(), { posts: { '/api/nodegroup/wait-spots': () => ({ json: { synced: true, way_in: 'P-IN', rows: KIND_ROWS } }) } });
        await f.open();
        await f.press(f.btn('Make it a lane'));
        await f.r.advance(0);
        same('the way in and the path after the rest: in the lane form', f.d.querySelectorAll('#lane-form-body .picker-row').map((x) => x.getAttribute('data-value')),
            ['P-FAR', 'P-3', 'P-2', 'P-IN', 'P-1']);
    }

    console.log('Show on map over a lane entered from the side of a row: no label sits under a slot tile');
    {
        const p = mapPage();
        await p.open();
        await p.press(p.btn('Show on map'));
        await p.r.advance(0);
        const g = p.d.querySelector('#group-map-host [data-layer="group"]');
        check('drawn', !!g, p.d.querySelector('#group-map-host').textContent);
        if (g) {
            same('the lane\'s own path is not a candidate: one point refused, the one that closes the ways out',
                g.querySelectorAll('.grp-map-cannot').length, 1);
            same('the lane\'s own path is not a candidate: the points Core would take', g.querySelectorAll('.grp-map-can').length, 4);
            check('the lane\'s own path is not labelled', !['A-1', 'A-2', 'A-3'].some((n) => labelled(g, n)) && !/On the lane/.test(g.textContent), g.textContent);
            check('a reason only where it is the point\'s: the way in, and the one that closes the ways out',
                labelled(g, 'Way in') && reasonLines(g, 'R-E').join(' ') === 'With R-N, closes both ways out', g.textContent);
            same('no label sits under a slot tile', underTiles(g), []);
            same('a label keeps off the aisles where it can', onAisles(g), []);
            check('the view fits the lane\'s candidates: R-FAR drawn and named', labelled(g, 'R-FAR'), g.textContent);
            const vb = (p.d.querySelector('#group-map-host svg').getAttribute('viewBox') || '').split(' ').map(Number);
            check('the view fits the lane\'s candidates: R-FAR inside it', vb[0] < 24 && vb[0] + vb[2] > 24, String(vb));
        }
    }

    console.log('Show on map with a waiting spot far off: the slots\' tiles do not overlap');
    {
        // R-FAR, 24 m off, widens the view: at its marks' size a tile is
        // wider than the metre between slots.
        const p = mapPage(['R-FAR']);
        await p.open();
        await p.press(p.btn('Show on map'));
        await p.r.advance(0);
        const g = p.d.querySelector('#group-map-host [data-layer="group"]');
        check('drawn', !!g);
        if (g) {
            same('the slots\' tiles do not overlap', tilesOverlap(g), []);
            same('the slots\' tiles do not overlap: no label under one either', underTiles(g), []);
        }
    }

    console.log('Show on map: each point\'s label is nearer its own mark than any other');
    {
        // Two waiting spots, R-N and R-NE: R-E, a metre's aisle under R-NE,
        // closes the ways out with both, a long label in a crowded place.
        for (const [kind, waits, far] of [['the lane and its spots', ['R-N', 'R-NE'], false], ['with a spot far off', ['R-N', 'R-NE', 'R-FAR'], true]]) {
            const rows = MAP_ROWS.map((r) => (r.name === 'R-E' ? Object.assign({}, r, { reason: 'With R-N and R-NE, closes both ways out' }) : r));
            const p = mapPage(waits, { rows });
            await p.open();
            await p.press(p.btn('Show on map'));
            await p.r.advance(0);
            const g = p.d.querySelector('#group-map-host [data-layer="group"]');
            check('drawn (' + kind + ')', !!g);
            if (g) same('each point\'s label is nearer its own mark than any other (' + kind + ')', misattributed(g), []);
            if (g && far) same('each point\'s label is nearer its own mark (' + kind + '): and none under a slot tile', underTiles(g), []);
        }
    }

    console.log('Show on map: a point\'s name sits beside its own point, its reason wrapped to two lines under or over it');
    {
        const more = ['Q-1', 'Q-2', 'Q-3', 'Q-4', 'Q-5'];
        const nine = ROW_EDGES.concat(more.map((n, i) => ({ from_name: i ? more[i - 1] : 'R-FAR', from_x: 24 + 2 * i, from_y: 0, to_name: n, to_x: 26 + 2 * i, to_y: 0 })));
        const both = MAP_ROWS.map((r) => (r.name === 'R-E' ? Object.assign({}, r, { reason: 'With R-N and R-NE, closes both ways out' }) : r));
        for (const [kind, waits, o, reason] of [
            ['the lane and its spots', ['R-N'], undefined, 'With R-N, closes both ways out'],
            ['two waiting spots, R-E crowded', ['R-N', 'R-NE'], { rows: both }, 'With R-N and R-NE, closes both ways out'],
            ['with a spot far off', ['R-N', 'R-NE', 'R-FAR'], { rows: both }, 'With R-N and R-NE, closes both ways out'],
            ['nine to wait at', ['R-N'], { edges: nine, rows: MAP_ROWS.concat(more.map((n) => ({ name: n, reason: '', kind: 'pickable' }))) }, 'With R-N, closes both ways out'],
        ]) {
            const p = mapPage(waits, o);
            await p.open();
            await p.press(p.btn('Show on map'));
            await p.r.advance(0);
            const g = p.d.querySelector('#group-map-host [data-layer="group"]');
            check('drawn (' + kind + ')', !!g);
            if (!g) continue;
            same('every point\'s name beside its own point (' + kind + ')', notBeside(g, o && o.edges), []);
            const lines = reasonLines(g, 'R-E');
            same('R-E\'s reason: two lines, kept with its name (' + kind + ')', [lines.length, lines.join(' ')], [2, reason]);
            same('and no label under a slot tile (' + kind + ')', underTiles(g), []);
        }
    }

    console.log('Show on map: a spot that cannot be picked is dashed as the way in is, and no aisle ends at nothing');
    {
        // Nine to wait at, eight drawn (Q-5, the farthest, left out); R-E
        // closes the ways out.
        const more = ['Q-1', 'Q-2', 'Q-3', 'Q-4', 'Q-5'];
        const edges = ROW_EDGES.concat(more.map((n, i) => ({ from_name: i ? more[i - 1] : 'R-FAR', from_x: 24 + 2 * i, from_y: 0, to_name: n, to_x: 26 + 2 * i, to_y: 0 })));
        const p = mapPage(['R-N'], { edges, rows: MAP_ROWS.concat(more.map((n) => ({ name: n, reason: '', kind: 'pickable' }))) });
        await p.open();
        await p.press(p.btn('Show on map'));
        await p.r.advance(0);
        const host = p.d.querySelector('#group-map-host');
        const wayIn = host.querySelector('.grp-map-wayin'), cannot = host.querySelectorAll('.grp-map-cannot');
        same('a spot that cannot be picked: dashed as the way in is', cannot.map((c) => c.getAttribute('stroke-dasharray')), [wayIn.getAttribute('stroke-dasharray')]);
        // The page's sheet sets no dash of its own on it: a CSS property
        // outranks the attribute, and a dash in the map's units (metres)
        // is as long as the ring, so it drew solid.
        const css = fs.readFileSync(path.join(REPO, 'shingo-core', 'www', 'static', 'style.css'), 'utf8');
        same('a spot that cannot be picked: no dash in the sheet to outrank it', (css.match(/\.grp-map-cannot\s*\{[^}]*\}/g) || []).filter((r) => /stroke-dasharray/.test(r)), []);
        const n = (el, k) => Number(el.getAttribute(k));
        const drawn = host.querySelectorAll('circle').map((c) => [n(c, 'cx'), n(c, 'cy')])
            .concat(host.querySelectorAll('.grp-map-slot').map((r) => [n(r, 'x') + n(r, 'width') / 2, n(r, 'y') + n(r, 'height') / 2]));
        const on = (x, y) => drawn.some((d) => Math.abs(d[0] - x) < 1e-6 && Math.abs(d[1] - y) < 1e-6);
        const loose = host.querySelectorAll('.map-aisle').filter((l) => !(on(n(l, 'x1'), n(l, 'y1')) && on(n(l, 'x2'), n(l, 'y2'))))
            .map((l) => [n(l, 'x1'), -n(l, 'y1'), n(l, 'x2'), -n(l, 'y2')].join(','));
        same('no aisle ends at a point that is not drawn', loose, []);
        check('the aisles between drawn points are still drawn', host.querySelectorAll('.map-aisle').length > 0);
    }

    console.log('Show on map: an aisle on a route between two drawn points, through points left out, is drawn faintly');
    {
        // A road out of R-X runs through U-1 and U-2 to a second waiting
        // spot, R-W; a stub off U-2 leads to U-3 and on to nothing. U-1..U-3
        // are no spots Core answers for: the map leaves them out.
        const road = [['R-X', 6, 2, 'U-1', 6, 6], ['U-1', 6, 6, 'U-2', 10, 6], ['U-2', 10, 6, 'R-W', 10, 8], ['U-2', 10, 6, 'U-3', 14, 6]]
            .reduce((out, e) => out.concat([e, [e[3], e[4], e[5], e[0], e[1], e[2]]]), [])
            .map((e) => ({ from_name: e[0], from_x: e[1], from_y: e[2], to_name: e[3], to_x: e[4], to_y: e[5] }));
        const n = (el, k) => Number(el.getAttribute(k));
        const seg = (l) => [[n(l, 'x1'), -n(l, 'y1')], [n(l, 'x2'), -n(l, 'y2')]].map(String).sort().join(' ');
        const drawnIn = (host) => {
            const d = host.querySelectorAll('circle').map((c) => [n(c, 'cx'), n(c, 'cy')])
                .concat(host.querySelectorAll('.grp-map-slot').map((r) => [n(r, 'x') + n(r, 'width') / 2, n(r, 'y') + n(r, 'height') / 2]));
            return (x, y) => d.some((q) => Math.abs(q[0] - x) < 1e-6 && Math.abs(q[1] - y) < 1e-6);
        };
        const p = mapPage(['R-N', 'R-W'], { edges: ROW_EDGES.concat(road) });
        await p.open();
        await p.press(p.btn('Show on map'));
        await p.r.advance(0);
        const host = p.d.querySelector('#group-map-host');
        const faint = host.querySelectorAll('.grp-map-faint');
        same('R-W\'s route to the lane, through U-1 and U-2: drawn faintly', faint.map(seg).sort(),
            ['10,6 10,8', '10,6 6,6', '6,2 6,6']);
        same('the stub to U-3, on to nothing drawn: not drawn', host.querySelectorAll('line').filter((l) => /14,6/.test(seg(l))).map(seg), []);
        const on = drawnIn(host);
        check('the points left out along it: no ring and no label', !on(6, -6) && !on(10, -6) && !/U-1|U-2/.test(host.textContent), host.textContent);
        same('the aisles between two drawn points: at full strength, as before',
            host.querySelectorAll('.map-aisle').filter((l) => !(on(n(l, 'x1'), n(l, 'y1')) && on(n(l, 'x2'), n(l, 'y2')))).map(seg), []);
        check('a faint aisle is not drawn as a full one', faint.length > 0 && faint.every((l) => !l.classList.contains('map-aisle')));
        // Fainter than the scene's own aisles (scene-view.css .map-aisle).
        const css = fs.readFileSync(path.join(REPO, 'shingo-core', 'www', 'static', 'style.css'), 'utf8');
        const base = fs.readFileSync(path.join(REPO, 'shared', 'scene-view.css'), 'utf8');
        const opacity = (sheet, cls) => Number(((sheet.match(new RegExp('\\.' + cls + '\\s*\\{[^}]*\\}')) || [''])[0].match(/stroke-opacity:\s*([\d.]+)/) || [])[1]);
        check('drawn faintly: a lower stroke opacity than an aisle\'s', opacity(css, 'grp-map-faint') < opacity(base, 'map-aisle'),
            opacity(css, 'grp-map-faint') + ' vs ' + opacity(base, 'map-aisle'));
        // Where no route runs through a point left out, nothing is faint:
        // the lane and its spots, and the nine to wait at (Q-5's stub).
        const more = ['Q-1', 'Q-2', 'Q-3', 'Q-4', 'Q-5'];
        const nine = ROW_EDGES.concat(more.map((m, i) => ({ from_name: i ? more[i - 1] : 'R-FAR', from_x: 24 + 2 * i, from_y: 0, to_name: m, to_x: 26 + 2 * i, to_y: 0 })));
        for (const [kind, q] of [['the lane and its spots', mapPage()], ['nine to wait at', mapPage(['R-N'], { edges: nine, rows: MAP_ROWS.concat(more.map((m) => ({ name: m, reason: '', kind: 'pickable' }))) })]]) {
            await q.open();
            await q.press(q.btn('Show on map'));
            await q.r.advance(0);
            same('nothing faint (' + kind + ')', q.d.querySelectorAll('#group-map-host .grp-map-faint').map(seg), []);
        }
    }

    console.log('Show on map\'s legend: it says when spots a robot may wait at are left out');
    {
        // MAP_ROWS leaves four a robot may wait at (R-N is picked): all drawn.
        const p = mapPage();
        await p.open();
        await p.press(p.btn('Show on map'));
        await p.r.advance(0);
        const shown = p.d.querySelector('#group-map-modal [data-grp-map-shown]');
        same('four to wait at, all drawn: the legend adds nothing', [shown.hidden, p.d.querySelectorAll('#group-map-host .grp-map-can').length], [true, 4]);
        // Five more down the road past R-FAR: nine, eight drawn.
        const more = ['Q-1', 'Q-2', 'Q-3', 'Q-4', 'Q-5'];
        const edges = ROW_EDGES.concat(more.map((n, i) => ({ from_name: i ? more[i - 1] : 'R-FAR', from_x: 24 + 2 * i, from_y: 0, to_name: n, to_x: 26 + 2 * i, to_y: 0 })));
        const q = mapPage(['R-N'], { edges, rows: MAP_ROWS.concat(more.map((n) => ({ name: n, reason: '', kind: 'pickable' }))) });
        await q.open();
        await q.press(q.btn('Show on map'));
        await q.r.advance(0);
        const legend = q.d.querySelector('#group-map-modal .grp-map-legend');
        const said = q.d.querySelector('#group-map-modal [data-grp-map-shown]');
        same('nine to wait at, eight drawn: the legend says so', [said.hidden, legend.textContent, q.d.querySelectorAll('#group-map-host .grp-map-can').length],
            [false, 'Can be picked: nearest 8 shown', 8]);
    }

    console.log('Show on map: a spot Core finds no route from may still be picked, and is drawn so');
    {
        // R-FAR and R-X as Core would send them with no route to W-IN.
        const rows = MAP_ROWS.map((r) => (r.name === 'R-FAR' || r.name === 'R-X' ? Object.assign({}, r, { kind: 'no-route' }) : r));
        const p = mapPage(['R-N'], { rows });
        await p.open();
        await p.press(p.btn('Show on map'));
        await p.r.advance(0);
        const host = p.d.querySelector('#group-map-host');
        same('four to wait at, all drawn as ones that may be picked; only R-E dashed', [p.d.querySelector('#group-map-modal [data-grp-map-shown]').hidden,
            host.querySelectorAll('.grp-map-can').length, host.querySelectorAll('.grp-map-cannot').length], [true, 4, 1]);
    }

    console.log('Overflow, a plain group\'s: a button that opens the pop-up\'s picker, as Stations and Bin types do');
    {
        const p = page(flatRead({ kanban: { state: 'off' } }), { tiles: TILES + GRP_B });
        await p.open();
        check('a button, not a search box in the field', !!p.btn('No overflow ▾') && !p.root().querySelector('.set-fld .picker-q'));
        await p.press(p.btn('No overflow ▾'));
        await p.r.advance(0);
        const rows = () => p.root().querySelectorAll('.grp-pop .picker-row');
        same('the choices: none, then the page\'s groups', rows().map((x) => x.getAttribute('data-value')), ['*none', 'GRP-A', 'GRP-B']);
        check('this group is greyed with why', /this group/.test(rows()[1].textContent), rows()[1].textContent);
        await p.press(rows().find((x) => x.getAttribute('data-value') === 'GRP-B'));
        await p.r.advance(0);
        check('a pick names the button, and closes the list', !!p.btn('GRP-B ▾') && p.root().querySelector('.grp-pop').hidden);
        same('and the bar counts it', barOf(p), 'Unsaved changes');
        await p.save();
        same('the post: the group named', p.posted('/api/nodegroup/settings'), [{ group_id: 12, overflow: 'GRP-B' }]);

        const q = page(flatRead({ kanban: { state: 'off' }, group: Object.assign(flatRead().group, { overflow: 'GRP-GONE' }) }), { tiles: TILES + GRP_B });
        await q.open();
        check('a stored group no longer on the page still names the button', !!q.btn('GRP-GONE ▾'));
        await q.press(q.btn('GRP-GONE ▾'));
        await q.r.advance(0);
        await q.press(q.root().querySelectorAll('.grp-pop .picker-row').find((x) => x.getAttribute('data-value') === '*none'));
        await q.r.advance(0);
        await q.save();
        same('No overflow clears it', q.posted('/api/nodegroup/settings'), [{ group_id: 12, overflow: '' }]);
    }

    console.log('a layout save that would drop a kanban\'s source: asked, and posted again forced on yes');
    {
        const p = page(twoLanes(), { posts: { '/api/nodegroup/layout': (u, b) => (b.force ? { json: { ok: true, version: 'v2' } } : KANBAN_SOURCE_409) } });
        await p.open();
        await p.press(p.root().querySelector('[data-gs="unlane"][data-lane="1"]'));
        await p.save();
        // yes is the card's OK button, no its Cancel.
        const answer = async (yes) => {
            const card = askCard(p);
            const b = card && (yes ? card.querySelector('[data-layer-ok]') : card.querySelectorAll('button').find((x) => x.textContent.trim() === 'Cancel'));
            if (b) await p.press(b);
            await p.r.advance(0);
        };
        check('asked, in the door\'s words naming the kanban and the lane', !!askCard(p) && /Removing LAN-02 drops it as a source of KB-1\./.test(askCard(p).textContent),
            askCard(p) && askCard(p).textContent);
        await answer(false);
        same('answered no: one post, none forced', p.posted('/api/nodegroup/layout').map((b) => !!b.force), [false]);
        check('answered no: not saved, said', /Not saved\. You answered no\./.test(p.text()), p.text());
        check('answered no: the draft is kept', p.saveOn() && p.root().querySelectorAll('[data-gs="unlane"]').length === 1);
        await p.save();
        await answer(true);
        const posts = p.posted('/api/nodegroup/layout');
        same('answered yes: posted again, forced', posts.map((b) => !!b.force), [false, false, true]);
        const unforced = Object.assign({}, posts[2]);
        delete unforced.force;
        same('answered yes: the same body', unforced, posts[1]);
        check('answered yes: saved, the group read back', !p.saveOn() && p.sent().filter((s) => /^GET \/api\/nodegroup\/layout/.test(s)).length === 2, p.sent().join(', '));
    }

    console.log('Delete group…: a refusal force overrides is asked once, in the door\'s words');
    for (const [kind, refusal] of [['a lane a kanban takes from', DELETE_SOURCES_409], ['active orders', DELETE_ORDERS_FORCE_409],
        ['active orders, by order_ids alone', DELETE_ORDERS_409], ['both', DELETE_BOTH_409]]) {
        for (const yes of [false, true]) {
            const p = deletePage(refusal);
            await p.open();
            await p.press(p.btn('Delete group…'));
            await answerCard(p, /Delete group "GRP-A"\? This cannot be undone\./, true);
            const said = 'Delete group…, ' + kind + (yes ? ', answered yes' : ', answered no');
            const asks = p.d.querySelectorAll('.layer-card').filter((c) => /Delete anyway\?/.test(c.textContent));
            check(said + ': asked once, in the door\'s words', asks.length === 1 && asks[0].textContent.indexOf(refusal.json.error) >= 0,
                asks.map((c) => c.textContent).join(' | '));
            await answerCard(p, /Delete anyway\?/, yes);
            if (!yes) {
                same(said + ': one post, none forced', p.posted('/api/nodegroup/delete'), [{ id: 12 }]);
                check(said + ': nothing changes', p.r.reloads === 0 && toastsOf(p).length === 0 && !!p.btn('Delete group…'),
                    p.r.reloads + ' reloads; ' + toastsOf(p).join(' | '));
                continue;
            }
            const posts = p.posted('/api/nodegroup/delete');
            same(said + ': posted again, forced', posts.map((b) => !!b.force), [false, true]);
            const unforced = Object.assign({}, posts[1]);
            delete unforced.force;
            same(said + ': the same body', [posts[0], unforced], [{ id: 12 }, { id: 12 }]);
            same(said + ': deleted, the page reloaded', p.r.reloads, 1);
        }
    }

    console.log('a settings save the door fails part-way: the group read back and shown as Core holds it');
    {
        // Core wrote the display name and failed on the retrieve algorithm:
        // its answer names only the part not saved, by the pop-up's word for
        // it, in the handler's words (refusal-shapes.txt).
        const after = flatRead({ group: Object.assign(flatRead().group, { display_name: 'Buffer A' }) });
        const partway = realShape('nodegroup.settings.500.partway');
        let failed = false;
        const p = page(flatRead(), {
            gets: { '/api/nodegroup/layout': () => ({ json: failed ? after : flatRead() }) },
            posts: { '/api/nodegroup/settings': () => {
                failed = true;
                return partway;
            } },
        });
        await p.open();
        await p.type(p.root().querySelector('[data-gs-field="display_name"]'), 'Buffer A');
        await p.press(p.btn('Oldest it can reach'));
        await p.save();
        same('read back once', p.sent().filter((s) => /^GET \/api\/nodegroup\/layout/.test(s)).length, 2);
        same('what Core holds is shown: the name it wrote, the algorithm it did not',
            [p.root().querySelector('[data-gs-field="display_name"]').value, p.root().querySelectorAll('[data-gs="retrieve"]').filter((b) => b.classList.contains('on')).map((b) => b.getAttribute('data-v'))], ['Buffer A', ['FIFO']]);
        same('said in one line, the door\'s words with no "Not saved." before them', p.root().querySelector('.set-refusal').textContent,
            'The Full carts out setting of GRP-A was not saved: the write to the database failed (Core\'s log says why); shown as Core holds it now.');
        check('nothing left unsaved', !p.saveOn());
    }
    {
        const p = page(flatRead(), { posts: { '/api/nodegroup/settings': () => ({ status: 400, json: { error: 'No such station.' } }) } });
        await p.open();
        await p.press(p.btn('Oldest it can reach'));
        await p.save();
        same('a refusal (4xx) writes nothing: not read back', p.sent().filter((s) => /^GET \/api\/nodegroup\/layout/.test(s)).length, 1);
        check('a refusal (4xx) writes nothing: the draft is kept', p.saveOn() && /Not saved\. No such station\./.test(p.text()), p.text());
    }

    console.log('the In use switch: one line under it, by the group\'s kind');
    const KANBAN_OFF = 'Off: Core stops kanban refills here. Orders to its slots still run.';
    const OTHER_OFF = 'Off: Request Move to this group is refused. Orders to its slots still run.';
    for (const [kind, read, words] of [
        ['a kanban with a level', flatRead({ kanban: { state: '1 level' } }), KANBAN_OFF],
        ['a kanban with levels, one lane, off', laneRead({ kanban: { state: '2 levels' }, group: Object.assign(laneRead().group, { enabled: false }) }), KANBAN_OFF],
        ['a kanban, no level set', flatRead(), OTHER_OFF],
        ['a plain group', flatRead({ kanban: { state: 'off' } }), OTHER_OFF],
        ['a plain group, one lane', laneRead({ kanban: { state: 'off' } }), OTHER_OFF],
        ['a plain group, off', flatRead({ kanban: { state: 'off' }, group: Object.assign(flatRead().group, { enabled: false }) }), OTHER_OFF]]) {
        const p = page(read);
        await p.open();
        same('the In use switch: one line under it (' + kind + ')', p.root().querySelectorAll('.grp-head small').map((x) => x.textContent), [words]);
    }

    console.log('Add a lane beside a lane: no bin type is asked or sent, as the layout door sets one only for a group that is one lane');
    for (const [kind, ids] of [['the group has one bin type', [1]], ['the group has two bin types', [1, 2]]]) {
        const read = laneRead({
            direct: spots([23]),
            lanes: [{ id: 30, name: 'LAN-01', slots: spots([21, 22]).map((s, i) => Object.assign({ depth: i + 1 }, s)) }],
            group: Object.assign(laneRead().group, { bin_type_ids: ids }),
            map: { synced: false, line: '', suggest: null, lanes: [], spots_missing: [], mark: '' },
        });
        // The layout door's rule (store.validateLayout): a bin type only for a
        // save that leaves the group one lane and nothing else.
        const door = (url, b) => (b.bin_type_id && (b.lanes.length !== 1 || b.direct.length)
            ? { status: 400, json: { error: 'A bin type is set here only for a group that is one lane.' } }
            : { json: { ok: true, version: 'v2', lanes_made: [31] } });
        const p = page(read, { posts: { '/api/nodegroup/layout': door } });
        await p.open();
        await p.press(p.btn('Add a lane'));
        await p.r.advance(0);
        const form = p.d.querySelector('#lane-form-body');
        check('Add a lane: no bin type field (' + kind + ')', !/Bin type/.test(form.textContent), form.textContent);
        await p.press(p.btn('Make lane', form));
        await p.r.advance(0);
        same('Add a lane: the post, with no bin type (' + kind + ')', p.posted('/api/nodegroup/layout').map((b) => [b.direct, b.lanes, 'bin_type_id' in b]),
            [[[], [{ id: 30, name: 'LAN-01', slots: [21, 22] }, { id: 0, name: 'LAN-02', slots: [23] }], false]]);
        same('Add a lane: the lane is made (' + kind + ')', form.querySelector('[data-lf-error]').textContent, '');
    }

    console.log((failed ? 'FAILED: ' + failed + ' of ' : 'PASS: ') + (passed + failed) + ' group pop-up cases');
    process.exit(failed ? 1 : 0);
})().catch((e) => { console.error(e && e.stack || e); process.exit(1); });
