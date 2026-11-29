// composer-model.test.js — characterization pins for the Flow Composer's pure model.
//
// Run by www/composer_model_characterization_test.go, the same way
// composer-fields.characterization.test.js is run by its own Go harness:
// self-contained, vm.runInContext, no npm, skipped when node is absent.
//
// THE FLOWSPEC IS THE ORACLE, AND IT IS THE DESKTOP'S COPY. The forbidden-field
// pins below walk every (role, mode) row of Steady out of flowspec-data.js —
// the same bytes TestStationFlowspecFileMatchesGo holds to
// flowspec.ExportJSON(). There is
// one flowspec on this tree and this test reads it, rather than a second copy
// that could drift.
//
// The style-7 / style-11 round-trip fixtures are written by the Go harness
// (Collapse() over the plant pull) and handed over as this script's first
// argument, so the expected cells are generated from Go and never hand-written.
// The path is passed rather than fixed beside this file because static/ is
// embedded and served: a generated file dropped in here is one the next build
// ships.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');
const assert = require('assert');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', 'static', 'operator-station');

let failures = 0;
let checks = 0;
function test(name, fn) {
    try {
        fn();
        checks++;
    } catch (err) {
        failures++;
        console.error('FAIL  ' + name + '\n      ' + (err && err.message));
    }
}

// ── load the model under test ────────────────────────────────────────────────
//
// runInThisContext, NOT createContext: a fresh vm context is a fresh realm, so
// every array the model builds gets that realm's Array.prototype and
// deepStrictEqual — which compares prototypes — fails on identity while
// reporting "same structure". Sharing this realm is what lets the round-trip
// pin compare the model's cells to Go's JSON directly.
function loadModel() {
    const src = fs.readFileSync(path.join(SRC_DIR, 'composer-model.js'), 'utf8');
    const factory = vm.runInThisContext(
        '(function(module, exports, console){' + src + '\nreturn module.exports;})',
        { filename: 'composer-model.js' });
    const mod = { exports: {} };
    return factory(mod, mod.exports, console);
}

// ── the flowspec the composer reads, verbatim ────────────────────────────────
//
// window.FLOWSPEC out of the generated file — the same bytes
// TestStationFlowspecFileMatchesGo holds to flowspec.ExportJSON(). There was a
// second copy embedded in the admin page's processes.js; it went with the
// claim editor in U9d, and there is one copy on this tree now.
function loadFlowspec() {
    const src = fs.readFileSync(path.join(SRC_DIR, 'flowspec-data.js'), 'utf8');
    const sandbox = { window: {} };
    vm.runInNewContext(src, sandbox, { filename: 'flowspec-data.js' });
    if (!sandbox.window.FLOWSPEC) throw new Error('flowspec-data.js set no window.FLOWSPEC');
    return sandbox.window.FLOWSPEC;
}

const M = loadModel();
const FLOWSPEC = loadFlowspec();

// THE GRID MODE: `node composer-model.test.js --grid <out.txt>` writes the
// process-setup grid (gridLines, near the end of this file) and stops before
// the fixture-backed pins. The same model and flowspec, loaded the same way;
// TestComposerModelGrid compares the file to its golden. A file rather than
// stdout, so the exit cannot cut a piped write short.
if (process.argv[2] === '--grid') {
    if (!process.argv[3]) {
        console.error('usage: node composer-model.test.js --grid <out.txt>  (written for composer_model_characterization_test.go)');
        process.exit(2);
    }
    fs.writeFileSync(process.argv[3], gridLines(M, FLOWSPEC).join('\n') + '\n');
    process.exit(0);
}

const FIXTURES_PATH = process.argv[2];
if (!FIXTURES_PATH) {
    console.error('usage: node composer-model.test.js <fixtures.json>  (written by composer_model_characterization_test.go)');
    process.exit(2);
}
const FIXTURES = JSON.parse(fs.readFileSync(FIXTURES_PATH, 'utf8'));

// ── the HK press, as the station view carries it ─────────────────────────────
const POSITIONS = [
    { core_node_name: 'PLN_01', kind: 'front', sequence: 1 },
    { core_node_name: 'PLN_02', kind: 'back', sequence: 2 },
    { core_node_name: 'PLN_03', kind: 'front', sequence: 3 },
    { core_node_name: 'PLN_04', kind: 'front', sequence: 4 },
    { core_node_name: 'PLN_05', kind: 'back', sequence: 5 },
    { core_node_name: 'PLN_06', kind: 'front', sequence: 6 },
];
const ROUTING = [
    { core_node_name: 'Supermarket Empty Totes', role: 'source', label: 'Supermarket Empty Totes', enabled: true, sequence: 1 },
    { core_node_name: 'Supermarket Area', role: 'destination', label: 'Supermarket Area', enabled: true, sequence: 2 },
    { core_node_name: 'PLN_02', role: 'staging', label: 'PLN_02', enabled: true, sequence: 3 },
    { core_node_name: 'PLN_05', role: 'staging', label: 'PLN_05', enabled: true, sequence: 4 },
    { core_node_name: 'Retired Lane', role: 'source', label: 'Retired Lane', enabled: false, sequence: 5 },
];

// advancedDefaults is the block a position with no claim opens on: PLN_06 is
// free on style 7, so it has no stored block and reads the INSERT defaults.
function advancedDefaults() {
    const s = M.reduce(initStyle(7), { type: 'addPosition', node: 'PLN_06', mode: 'two_robot' });
    return M.advancedFor(s, 'PLN_06');
}

function initStyle(styleId) {
    const f = FIXTURES.styles[String(styleId)];
    return M.init({
        styleId: styleId,
        styleName: f.name,
        positions: POSITIONS,
        routing: ROUTING,
        claims: f.claims,
        parts: f.parts,
        lastRun: f.last_run || null,
        flowspec: FLOWSPEC,
        groups: GROUPS,
        route: ROUTE,
        binWord: 'totes',
        advanced: f.advanced || {},
    });
}

// A travel network with two routes from the supermarket to the press: a short
// one through LM10/LM11/LM12 (20 m) and a long detour through LM90 (about
// 82 m). The waypoint walk has to pick the short one, and has to offer only LM
// points off it. The D11 scene shape the desktop's ComposerMap carries (lead
// decision D11): points by name, one edge per stored row; the route model
// measures each row from its points, so no edge carries a `len`.
const SCENE = {
    points: {
        SMN_05: { x: 0, y: 0 }, LM10: { x: 5, y: 0 }, LM11: { x: 10, y: 0 }, LM12: { x: 15, y: 0 },
        PLN_02: { x: 20, y: 0 }, PLN_03: { x: 15, y: 5 }, LM90: { x: 10, y: 40 },
    },
    edges: [
        { from: 'SMN_05', to: 'LM10' },
        { from: 'LM10', to: 'LM11' },
        { from: 'LM11', to: 'LM12' },
        { from: 'LM12', to: 'PLN_02' },
        { from: 'SMN_05', to: 'LM90' },
        { from: 'LM90', to: 'PLN_02' },
        { from: 'LM12', to: 'PLN_03' },
    ],
};

// THE ROUTE MODEL IS THE REAL ONE: shared/scene-net.js's sceneRoute, loaded the
// way a browser's module map loads it (shared/testdata/js/shared-modules.js),
// handed to init as the desktop hands it (processes-desktop.js routeOver).
const { sceneRoute } = require(path.join(SRC_DIR, '..', '..', '..', '..', 'shared', 'testdata', 'js',
    'shared-modules.js')).realm()('scene-net.js');
const routeOver = scene => (from, to) => sceneRoute(scene, from, to);
const ROUTE = routeOver(SCENE);

// The routing groups' member nodes, as the station view's cell.groups carries
// them. The dock strip's third line is these, not the press positions.
const GROUPS = {
    'Supermarket Empty Totes': ['SMN_05', 'SMN_06'],
    'Supermarket Area': ['SMN_01', 'SMN_03', 'SMN_04'],
};

const MODES = ['two_robot_press_index', 'two_robot', 'single_robot', 'sequential'];

// ═══ 1. init / round-trip against Go's Collapse ══════════════════════════════

test('init(style 7) puts exactly the claimed positions in the flow', () => {
    const s = initStyle(7);
    const on = Object.keys(s.cells).filter(n => s.cells[n].on).sort();
    assert.deepStrictEqual(on, ['PLN_01', 'PLN_04']);
    assert.strictEqual(s.cells.PLN_01.mode, 'two_robot_press_index');
    assert.strictEqual(s.cells.PLN_01.paired, 'PLN_02');
});

test('toCells(init(style 7)) round-trips to what Go Collapse produced', () => {
    const got = M.toCells(initStyle(7));
    assert.deepStrictEqual(got, FIXTURES.styles['7'].cells);
});

test('toCells(init(style 11)) round-trips to what Go Collapse produced', () => {
    const got = M.toCells(initStyle(11));
    assert.deepStrictEqual(got, FIXTURES.styles['11'].cells);
});

test('toCells emits no back position that is only a partner', () => {
    const cells = M.toCells(initStyle(7));
    const names = cells.map(c => c.core_node_name);
    assert.ok(!names.includes('PLN_02'), 'PLN_02 is a paired back position, not a row');
    assert.ok(!names.includes('PLN_05'), 'PLN_05 is a paired back position, not a row');
});

// ═══ 2. actions ══════════════════════════════════════════════════════════════

test('addPosition on an unused index position adds its structural pair', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'removePosition', node: 'PLN_01' });
    s = M.reduce(s, { type: 'addPosition', node: 'PLN_01' });
    assert.ok(s.cells.PLN_01.on);
    // the pair comes from the prior claim if there is one
    assert.strictEqual(s.cells.PLN_01.paired, 'PLN_02');
});

test('addPosition with no prior claim takes the first free back position in sequence order', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'startBlank' });
    s = M.reduce(s, { type: 'addPosition', node: 'PLN_03' });
    s = M.reduce(s, { type: 'setMode', node: 'PLN_03', mode: 'two_robot_press_index' });
    assert.strictEqual(s.cells.PLN_03.paired, 'PLN_02');
});

// A POSITION ADDED ON A SWAP THAT TAKES NO PARTNER GETS NONE (round 11). Every
// added position was handed the line's first free back position as its
// partner, whatever its swap, and nothing cleared it until a swap CHANGE: a
// 1-Robot Swap row added as such kept paired_core_node, which the save refuses
// on a strict mode ("1-Robot Swap does not use Paired core node; clear it"),
// and First style draws no partner field there to clear. A line whose map has
// back positions could not save its First style on 1-Robot Swap.
test('addPosition on a swap that takes no partner sends none', () => {
    for (const mode of ['single_robot', 'two_robot']) {
        let s = initStyle(7);
        s = M.reduce(s, { type: 'startBlank' });
        s = M.reduce(s, { type: 'addPosition', node: 'PLN_03', mode: mode });
        assert.strictEqual(s.cells.PLN_03.paired, '', mode + ': an added position took back ' + s.cells.PLN_03.paired + ' as its partner');
        const cell = M.toCells(s).find(c => c.core_node_name === 'PLN_03');
        assert.ok(!cell.paired_core_node, mode + ': the save is sent partner ' + cell.paired_core_node);
        // Switching it to a swap that takes one still finds the free back.
        s = M.reduce(s, { type: 'setMode', node: 'PLN_03', mode: 'two_robot_press_index' });
        assert.strictEqual(s.cells.PLN_03.paired, 'PLN_02', mode + ' then Index Swap: no back');
    }
});

// A SEQUENTIAL A/B POSITION IS GIVEN NO PARTNER (final brief 2b). Its partner
// is the engineer's pick; none is a one-node line. It took the line's first
// free back position when added, or when its swap or role changed, which an
// engineer meaning one node had to notice and clear. A pair the style already
// had still wins, and an Index Swap still takes its structural back.
test('a Sequential A/B position is given no partner; a prior pair and Index Swap keep theirs', () => {
    let s = M.reduce(initStyle(7), { type: 'startBlank' });
    s = M.reduce(s, { type: 'addPosition', node: 'PLN_03', mode: 'sequential' });
    assert.strictEqual(s.cells.PLN_03.paired, '', 'added as Sequential A/B, it took ' + s.cells.PLN_03.paired);
    s = M.reduce(s, { type: 'addPosition', node: 'PLN_06' });
    s = M.reduce(s, { type: 'setMode', node: 'PLN_06', mode: 'sequential' });
    assert.strictEqual(s.cells.PLN_06.paired, '', 'set to Sequential A/B, it took ' + s.cells.PLN_06.paired);
    s = M.reduce(s, { type: 'setRole', node: 'PLN_06', role: 'produce' });
    assert.strictEqual(s.cells.PLN_06.paired, '', 'its role changed, it took ' + s.cells.PLN_06.paired);
    assert.ok(!M.toCells(s).some(c => c.paired_core_node), 'the save is sent a partner: ' + JSON.stringify(M.toCells(s)));
    s = M.reduce(s, { type: 'setMode', node: 'PLN_03', mode: 'two_robot_press_index' });
    assert.strictEqual(s.cells.PLN_03.paired, 'PLN_02', 'Index Swap: its back');
    // Style 7's PLN_01 was paired with PLN_02: removed and put back as
    // Sequential A/B, it returns to that pair.
    let t = M.reduce(initStyle(7), { type: 'removePosition', node: 'PLN_01' });
    t = M.reduce(t, { type: 'addPosition', node: 'PLN_01', mode: 'sequential' });
    assert.strictEqual(t.cells.PLN_01.paired, 'PLN_02', 'the prior pair was not kept');
});

// ONE ROBOT CAN RUN A ONE-NODE LINE (final brief 2c, point 5). The composer
// names no robot for either order of a Sequential A/B position: its Advanced
// offers no robot setting (Next carrier, refill_by, is Index Swap's alone and
// Forbidden here), and the cell it sends carries no robot. "Robot 1" and
// "Robot 2" on its card are the two orders, Order A then Order B, each one bin
// and one trip; the fleet gives each to whichever robot is free, so a plant
// with one robot runs them back to back (end to end:
// TestScenario_SequentialLine_OneNodeHoldsOneBinAtEveryStep/steady_state).
test('a one-node Sequential A/B line names no robot for its two orders', () => {
    let s = M.reduce(initStyle(7), { type: 'startBlank' });
    s = M.reduce(s, { type: 'addPosition', node: 'PLN_03', mode: 'sequential' });
    assert.strictEqual(s.cells.PLN_03.paired, '', 'fixture: a one-node line');
    assert.strictEqual(M.advancedShows(s, 'PLN_03', 'refill_by'), false, 'a robot setting is offered');
    assert.strictEqual(FLOWSPEC.steady.consume.sequential.refill_by, 'forbidden');
    assert.deepStrictEqual(M.cardLines(s, 'PLN_03'), ['Robot 1 pulls old', 'Robot 2 brings new']);
    const cell = M.toCells(s).find(c => c.core_node_name === 'PLN_03');
    assert.ok(!/robot/i.test(JSON.stringify(cell)), 'the cell sent names a robot: ' + JSON.stringify(cell));
});

test('removePosition clears the partner role, and the partner is not left in the flow', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'removePosition', node: 'PLN_01' });
    assert.strictEqual(s.cells.PLN_01.on, false);
    assert.ok(!s.cells.PLN_02.on);
    const cells = M.toCells(s);
    assert.deepStrictEqual(cells.map(c => c.core_node_name), ['PLN_04']);
});

test('reduce never mutates the state it is given', () => {
    const s = initStyle(7);
    const before = JSON.stringify(s);
    M.reduce(s, { type: 'setPart', node: 'PLN_01', payloadCode: 'SYN-A-P003' });
    assert.strictEqual(JSON.stringify(s), before);
});

test('a part is on at most one position per cell', () => {
    let s = initStyle(7);
    const part = s.cells.PLN_01.part;
    s = M.reduce(s, { type: 'setPart', node: 'PLN_04', payloadCode: part });
    assert.strictEqual(s.cells.PLN_04.part, part);
    assert.strictEqual(s.cells.PLN_01.part, null, 'the part moved, it did not duplicate');
});

test('addPart adds to this style’s parts and never pre-places', () => {
    let s = initStyle(7);
    const before = Object.keys(s.cells).filter(n => s.cells[n].part).length;
    s = M.reduce(s, { type: 'addPart', payloadCode: 'SYN-PART-NEW' });
    assert.ok(s.parts.includes('SYN-PART-NEW'));
    const after = Object.keys(s.cells).filter(n => s.cells[n].part).length;
    assert.strictEqual(after, before, 'a new part is unplaced');
});

// ── the palette / parts split ────────────────────────────────────────────────
//
// THE SPLIT IS THE WHOLE OF UNIT A's FIRST RULE, and getting it backwards
// blocks every changeover on every cell: `parts` feeds `unplaced_part`, which
// turns the bar `blocked`, which disables Start on the HMI and Save on the
// desktop. A cell with twelve parts in its SET and one on a position would
// read "11 parts need a position" and refuse to run.
test('the palette is an offer list and raises no finding', () => {
    const f = FIXTURES.styles['7'];
    const s = M.init({
        styleId: 7, positions: POSITIONS, routing: ROUTING,
        claims: f.claims, parts: f.parts, flowspec: FLOWSPEC, groups: GROUPS,
        // Twelve parts the cell MAY run, of which this style runs two.
        palette: f.parts.concat(['PAL-A', 'PAL-B', 'PAL-C', 'PAL-D', 'PAL-E',
            'PAL-F', 'PAL-G', 'PAL-H', 'PAL-I', 'PAL-J']),
    });
    assert.strictEqual(s.palette.length, f.parts.length + 10);
    const loose = M.findings(s).filter(x => x.field === 'unplaced_part');
    assert.deepStrictEqual(loose, [],
        'a part in the OFFER list is not a part this flow has failed to place');
    assert.notStrictEqual(M.bar(s).tone, 'blocked',
        'the palette blocked the bar — Start and Save are dead on every cell');
});

test('partOffers marks what this style runs and puts the CATID matches first', () => {
    const s = M.init({
        styleId: 7, positions: POSITIONS, routing: ROUTING,
        claims: [], parts: ['ZZ-RUNNING'], flowspec: FLOWSPEC, groups: GROUPS,
        palette: ['ZZ-RUNNING', 'AA-OTHER', 'MM-CAT77-PART'],
        catid: 'cat77',
    });
    const rows = M.partOffers(s);
    assert.strictEqual(rows.length, 3, 'every part is offered — CATID orders, it does not filter');
    assert.strictEqual(rows[0].code, 'MM-CAT77-PART', 'the CATID match is first');
    assert.ok(rows[0].match);
    assert.deepStrictEqual(rows.slice(1).map(r => r.code), ['AA-OTHER', 'ZZ-RUNNING'],
        'the rest stay in code order');
    assert.ok(rows.find(r => r.code === 'ZZ-RUNNING').onFlow,
        'a part this style already runs is marked, not hidden');
    assert.ok(!rows.find(r => r.code === 'AA-OTHER').onFlow);
});

test('a blank CATID reorders nothing', () => {
    const s = M.init({
        styleId: 7, positions: POSITIONS, routing: ROUTING,
        claims: [], parts: [], flowspec: FLOWSPEC, groups: GROUPS,
        palette: ['ZZ', 'AA'],
    });
    assert.deepStrictEqual(M.partOffers(s).map(r => r.code), ['AA', 'ZZ']);
});

// A LEGACY MODE IS A CARD, NOT A CRASH. style_node_claims carries `simple` and
// `manual_swap` as well as the four MODES names, and CARDLINE[mode](cell) on
// one of those threw — on the BOARD's own read-only flow panel, which draws
// whatever the running style happens to carry. One throw there blanks it.
test('cardLines survives a legacy swap mode', () => {
    for (const mode of ['simple', 'manual_swap']) {
        let s = M.init({
            styleId: 7, positions: POSITIONS, routing: ROUTING,
            claims: [], parts: [], flowspec: FLOWSPEC, groups: GROUPS, palette: [],
        });
        s = M.reduce(s, { type: 'addPosition', node: 'PLN_01', mode: mode });
        const lines = M.cardLines(s, 'PLN_01');
        assert.ok(Array.isArray(lines) && lines.length, mode + ': the card drew nothing');
        assert.strictEqual(lines[0], mode, mode + ': the fallback names the mode it has');
    }
});

test('the dock actions touch every active position and nothing else', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'setDockSource', source: 'Supermarket Area' });
    assert.strictEqual(s.cells.PLN_01.source, 'Supermarket Area');
    assert.strictEqual(s.cells.PLN_04.source, 'Supermarket Area');
    assert.ok(!s.cells.PLN_03.source, 'an inactive position is untouched');
    s = M.reduce(s, { type: 'setDockDest', dest: 'Supermarket Empty Totes' });
    assert.strictEqual(s.cells.PLN_01.dest, 'Supermarket Empty Totes');
    assert.ok(!s.cells.PLN_06.dest);
});

test('every action runs on every mode without throwing', () => {
    for (const mode of MODES) {
        let s = initStyle(7);
        s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: mode });
        const acts = [
            { type: 'setPart', node: 'PLN_01', payloadCode: s.parts[0] },
            { type: 'setPartner', node: 'PLN_01', partner: 'PLN_02' },
            { type: 'setStaging', node: 'PLN_01', staging: 'PLN_02' },
            { type: 'setParkOld', node: 'PLN_01', staging: 'PLN_05' },
            { type: 'setSource', node: 'PLN_01', source: 'Supermarket Empty Totes' },
            { type: 'setVia', node: 'PLN_01', via: 'LM314' },
            { type: 'setDest', node: 'PLN_01', dest: 'Supermarket Area' },
        ];
        for (const a of acts) s = M.reduce(s, a);
        assert.ok(s.cells.PLN_01.mode === mode, mode + ': mode survived its own actions');
    }
});

// KEY ROUTE IS AN ORDERED LIST, NOT A WAYPOINT. `key_route` is
// []string on the wire and SEER drives the points in the order they are given
// — `LM167 › LM9` is a different route from `LM9 › LM167`. setVia used to take
// one string and write `[via]`, which silently truncated any route an engineer
// meant to have two points in it, and made the desktop's picker structurally
// incapable of expressing the field it edits.
test('setVia writes the whole ordered list, and order is preserved', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'setVia', node: 'PLN_01', via: ['LM167', 'LM9'] });
    assert.deepStrictEqual(s.cells.PLN_01.keyRoute, ['LM167', 'LM9'], 'two points, in order');
    s = M.reduce(s, { type: 'setVia', node: 'PLN_01', via: ['LM9', 'LM167'] });
    assert.deepStrictEqual(s.cells.PLN_01.keyRoute, ['LM9', 'LM167'], 'the reverse is a different route');
    assert.deepStrictEqual(M.toCells(s).find(c => c.core_node_name === 'PLN_01').key_route, ['LM9', 'LM167'],
        'and it is what toCells sends');
});

test('setVia still takes one string, and clears on an empty one', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'setVia', node: 'PLN_01', via: 'LM314' });
    assert.deepStrictEqual(s.cells.PLN_01.keyRoute, ['LM314'], 'a bare string is a one-point route');
    s = M.reduce(s, { type: 'setVia', node: 'PLN_01', via: [] });
    assert.deepStrictEqual(s.cells.PLN_01.keyRoute, [], 'an empty list clears it');
    s = M.reduce(s, { type: 'setVia', node: 'PLN_01', via: ['LM1'] });
    s = M.reduce(s, { type: 'setVia', node: 'PLN_01', via: '' });
    assert.deepStrictEqual(s.cells.PLN_01.keyRoute, [], 'so does an empty string');
});

test('the route the model holds is a copy, not the callers array', () => {
    let s = initStyle(7);
    const mine = ['LM167', 'LM9'];
    s = M.reduce(s, { type: 'setVia', node: 'PLN_01', via: mine });
    mine.push('LM216');
    assert.deepStrictEqual(s.cells.PLN_01.keyRoute, ['LM167', 'LM9'], 'the model did not alias the caller');
});

// ── the two mode-dependent columns ──────────────────────────────────────────
//
// FLOWSPEC IS THE ORACLE. The desktop draws Partner and Staging from
// rowColumns; these pin that it invents no field the spec forbids.
test('rowColumns draws exactly the fields flowspec marks used or required', () => {
    for (const mode of MODES) {
        let s = initStyle(7);
        s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: mode });
        const role = s.cells.PLN_01.role;
        const row = FLOWSPEC.steady[role][mode];
        for (const column of ['partner', 'staging']) {
            for (const chip of M.rowColumns(s, 'PLN_01', column)) {
                const need = row[chip.field];
                assert.ok(need === 'used' || need === 'required',
                    mode + '/' + column + ': draws ' + chip.field + ', which flowspec marks ' + need);
                assert.strictEqual(chip.required, need === 'required',
                    mode + '/' + chip.field + ': required flag disagrees with flowspec');
                assert.ok(chip.label, mode + '/' + chip.field + ': a chip with no word in front of it');
            }
        }
    }
});

test('the press index carries its paired position and no staging chip', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'two_robot_press_index' });
    const partner = M.rowColumns(s, 'PLN_01', 'partner').map(c => c.field);
    const staging = M.rowColumns(s, 'PLN_01', 'staging').map(c => c.field);
    assert.deepStrictEqual(partner, ['paired_core_node']);
    // No staging chip (the owner's seventh answers, A1): its swap reads none;
    // its hold picks are the Tool change block's, its outbound staging is
    // picked beside the carry-over.
    assert.deepStrictEqual(staging, []);

    s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'single_robot' });
    assert.deepStrictEqual(M.rowColumns(s, 'PLN_01', 'partner'), [], 'single_robot pairs with nothing');
    assert.deepStrictEqual(M.rowColumns(s, 'PLN_01', 'staging').map(c => c.field),
        ['inbound_staging', 'outbound_staging'], 'and parks twice');

    s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'two_robot' });
    assert.deepStrictEqual(M.rowColumns(s, 'PLN_01', 'partner'), [], 'a two-robot swap stages, it does not pair');
    assert.deepStrictEqual(M.rowColumns(s, 'PLN_01', 'staging').map(c => c.field), ['inbound_staging']);
});

// ── the hold picks (the owner's sixth answers, item 1) ─────────────────────
//
// WHAT READS EACH STAGING IS SAID ONCE, in flowspec's staging_read, and the
// model's copy is that table: the station's picture draws before flowspec
// loads, so it carries one, held here to the generated file.
test('the model reads each staging as flowspec says: its STAGING_READ is the Document\'s', () => {
    const plainOf = v => JSON.parse(JSON.stringify(v || null));   // the two come from two realms
    assert.deepStrictEqual(plainOf(M.STAGING_READ), plainOf(FLOWSPEC.staging_read));
    assert.strictEqual(M.stagingRead('two_robot_press_index', 'inbound_staging'), 'tool_change');
    assert.strictEqual(M.stagingRead('two_robot', 'outbound_staging'), 'carry_over', 'a 2‑Robot Swap\'s outbound staging is the carry-over\'s alone');
    assert.strictEqual(M.stagingRead('sequential', 'outbound_staging'), 'carry_over', 'a Sequential A/B\'s outbound staging is the carry-over\'s alone');
});

// A STAGING SHOWS ON THE STYLES TABLE, FIRST STYLE, THE PICTURE AND THE HMI
// COMPOSER ONLY WHERE THE TYPE'S OWN SWAP READS IT (the owner's seventh
// answers, A1): a 1‑Robot Swap's two, a 2‑Robot Swap's inbound; an Index
// Swap's and a Sequential A/B's none. Their hold picks (the inbound staging,
// an Index Swap's paired position's pick), read by a tool change alone, show
// in the Advanced sheet's Tool change block only (holdPicks). Hide, never
// clear: the cell keeps each and the save sends it.
test('a staging shows on the Styles table and the picture only where the type\'s own swap reads it', () => {
    const want = { single_robot: ['inbound_staging', 'outbound_staging'], two_robot: ['inbound_staging'],
        two_robot_press_index: [], sequential: [] };
    for (const mode of Object.keys(want)) {
        let s = initStyle(7);
        s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: mode });
        if (mode === 'two_robot_press_index') s = M.reduce(s, { type: 'setPartner', node: 'PLN_01', partner: 'PLN_02' });
        s = M.reduce(s, { type: 'setStaging', node: 'PLN_01', staging: 'PLN_05' });
        s = M.reduce(s, { type: 'setParkOld', node: 'PLN_01', staging: 'PLN_06' });
        if (mode === 'two_robot_press_index') s = M.reduce(s, { type: 'setPairedStaging', node: 'PLN_01', staging: 'PLN_07' });
        assert.deepStrictEqual(M.rowColumns(s, 'PLN_01', 'staging').map(c => c.field), want[mode], mode + ': its Staging column');
        const claim = M.pictureCells(s, { positions: POSITIONS }).positions.find(p => p.core_node_name === 'PLN_01').claim;
        const drawn = ['inbound_staging', 'outbound_staging', 'changeover_paired_staging'].filter(f => claim[f]);
        assert.deepStrictEqual(drawn, want[mode], mode + ': the stagings the picture is handed');
        const sent = M.toCells(s).find(c => c.core_node_name === 'PLN_01');
        assert.strictEqual(sent.inbound_staging, 'PLN_05', mode + ': the save sends the inbound staging, shown or not');
        if (mode === 'two_robot_press_index') assert.strictEqual(sent.changeover_paired_staging, 'PLN_07', 'and the paired pick');
    }
});

// THE HOLD PICKS SHOW IN THE TOOL CHANGE BLOCK ONLY WHERE A TOOL CHANGE IS
// TURNED ON (the owner's seventh answers, A1; the orc's reading of "turned
// on": some style on the process marks a position). Then every style of the
// process shows its own: an Index Swap its inbound staging and its paired
// position's pick, a Sequential A/B its inbound staging, each AT_SOURCE until
// picked; a position the cell marks is the mark's own pick (toolChangePicks).
test('the hold picks show where some style on the process marks a position, on every style', () => {
    const other = marks => ({ id: 8, name: 'SYN-OTHER', claims: [{ core_node_name: 'PLN_04', role: 'consume', swap_mode: 'two_robot',
        payload_code: 'SYN-P', inbound_source: 'PLN_09', outbound_destination: 'PLN_09', changeover_evac_nodes: marks }] });
    const at = (styles) => {
        let s = initStyle(7);
        s.processStyles = styles;
        s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'two_robot_press_index' });
        s = M.reduce(s, { type: 'setPartner', node: 'PLN_01', partner: 'PLN_02' });
        s = M.reduce(s, { type: 'setStaging', node: 'PLN_01', staging: '' });
        s = M.reduce(s, { type: 'setMode', node: 'PLN_04', mode: 'sequential' });
        s = M.reduce(s, { type: 'setStaging', node: 'PLN_04', staging: 'PLN_05' });
        return s;
    };
    const picks = (s, n) => M.holdPicks(s, n).map(x => x.position + ':' + x.field + '=' + (x.value || M.AT_SOURCE));
    let s = at([{ id: 7, name: 'SYN-SELF', claims: [] }, other([])]);
    assert.strictEqual(M.toolChangeOn(s), false, 'no style marks a position');
    assert.deepStrictEqual(picks(s, 'PLN_01'), [], 'no tool change: no hold pick shows');
    s = at([{ id: 7, name: 'SYN-SELF', claims: [] }, other(['PLN_04'])]);
    assert.strictEqual(M.toolChangeOn(s), true, 'another style marks a position');
    assert.deepStrictEqual(picks(s, 'PLN_01'), ['PLN_01:inbound_staging=waits at source', 'PLN_02:changeover_paired_staging=waits at source']);
    assert.deepStrictEqual(picks(s, 'PLN_04'), ['PLN_04:inbound_staging=PLN_05'], 'a Sequential A/B its inbound staging');
    s = M.reduce(s, { type: 'setMode', node: 'PLN_04', mode: 'two_robot' });
    assert.deepStrictEqual(picks(s, 'PLN_04'), [], 'a 2‑Robot Swap\'s inbound staging is its swap\'s, on the Styles table');
    s = at([{ id: 7, name: 'SYN-SELF', claims: [] }, other([])]);
    s = M.reduce(s, { type: 'setEvacNodes', node: 'PLN_01', nodes: ['PLN_01'] });
    assert.strictEqual(M.toolChangeOn(s), true, 'the draft marks a position');
    assert.deepStrictEqual(picks(s, 'PLN_01'), ['PLN_02:changeover_paired_staging=waits at source'],
        'the marked own node is the mark\'s pick (toolChangePicks); the back\'s is a hold pick');
    assert.deepStrictEqual(picks(s, 'PLN_04'), ['PLN_04:inbound_staging=PLN_05'], 'and every other style\'s position shows its own');
});

// WHERE STAGING SHOWS, HIDE, NEVER CLEAR (the owner's seventh answers, A1
// and A2). The outbound staging of an Index Swap, a 2‑Robot Swap and a
// Sequential A/B is read by the carry-over Out and back alone: it shows only
// as the "Out and back to" pick beside that setting (carryOverPick), Out and
// back chosen or not never a Staging column chip, never handed to the picture
// or counted as "used by" (stagingShown); all along the cell keeps it, a mode
// change keeps it and the save sends it.
test('an outbound staging the carry-over alone reads shows beside Out and back only, stays on the cell and goes to the save', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'two_robot_press_index' });
    s = M.reduce(s, { type: 'setPartner', node: 'PLN_01', partner: 'PLN_02' });
    s = M.reduce(s, { type: 'setStaging', node: 'PLN_01', staging: 'PLN_05' });
    s = M.reduce(s, { type: 'setParkOld', node: 'PLN_01', staging: 'PLN_06' });
    const chips = () => M.rowColumns(s, 'PLN_01', 'staging').map(c => c.field);
    const pic = () => M.pictureCells(s, { positions: POSITIONS }).positions.find(p => p.core_node_name === 'PLN_01').claim;
    const sent = () => M.toCells(s).find(c => c.core_node_name === 'PLN_01');
    assert.deepStrictEqual(chips(), [], 'no staging chip on an Index Swap');
    assert.strictEqual(M.stagingShown(s, 'PLN_01', 'outbound_staging'), false, 'with no carry-over Out and back nothing reads it');
    assert.strictEqual(pic().outbound_staging, '', 'the picture is not handed it');
    assert.strictEqual(pic().inbound_staging, '', 'nor its hold pick (the Tool change block\'s)');
    assert.strictEqual(sent().outbound_staging, 'PLN_06', 'the save still sends it: hidden, never cleared');

    s = M.reduce(s, { type: 'setEvacNodes', node: 'PLN_01', nodes: ['PLN_01'] });
    s = M.reduce(s, { type: 'setAdvanced', node: 'PLN_01',
        advanced: Object.assign(M.advancedFor(s, 'PLN_01'), { changeover_carryover_disposition: 'outbound_staging' }) });
    assert.strictEqual(M.stagingShown(s, 'PLN_01', 'outbound_staging'), false, 'Out and back reads it, beside the setting alone');
    assert.strictEqual(M.carryOverPick(s, 'PLN_01', 'outbound_staging').value, 'PLN_06', 'its pick beside Out and back is the stored value');
    assert.strictEqual(pic().outbound_staging, '', 'and the picture is still not handed it');
    assert.deepStrictEqual(chips(), [], 'still no Staging column chip: its pick is beside the carry-over');

    for (const mode of ['sequential', 'two_robot']) {
        let q = initStyle(7);
        q = M.reduce(q, { type: 'setParkOld', node: 'PLN_01', staging: 'PLN_06' });
        q = M.reduce(q, { type: 'setMode', node: 'PLN_01', mode: mode });
        q = M.reduce(q, { type: 'setStaging', node: 'PLN_01', staging: 'PLN_05' });
        const claim = () => M.pictureCells(q, { positions: POSITIONS }).positions.find(p => p.core_node_name === 'PLN_01').claim;
        assert.strictEqual(q.cells.PLN_01.parkOld, 'PLN_06', mode + ': a mode change keeps the outbound staging (no longer Forbidden)');
        assert.strictEqual(M.toCells(q).find(c => c.core_node_name === 'PLN_01').outbound_staging, 'PLN_06', mode + ': the save sends it');
        assert.strictEqual(M.stagingShown(q, 'PLN_01', 'outbound_staging'), false, mode + ': with no carry-over Out and back nothing reads it');
        assert.strictEqual(claim().outbound_staging, '', mode + ': the picture is not handed it');
        assert.strictEqual(claim().inbound_staging, mode === 'two_robot' ? 'PLN_05' : '', mode + ': its inbound staging is handed where its swap reads it');
        assert.ok(M.rowColumns(q, 'PLN_01', 'staging').every(c => c.field !== 'outbound_staging'), mode + ': no outbound chip');
        assert.strictEqual(M.carryOverPick(q, 'PLN_01', 'replace'), null, mode + ': no pick beside Fresh bin');
        q = M.reduce(q, { type: 'setEvacNodes', node: 'PLN_01', nodes: ['PLN_01'] });
        q = M.reduce(q, { type: 'setAdvanced', node: 'PLN_01',
            advanced: Object.assign(M.advancedFor(q, 'PLN_01'), { changeover_carryover_disposition: 'outbound_staging' }) });
        assert.strictEqual(M.stagingShown(q, 'PLN_01', 'outbound_staging'), false, mode + ': Out and back reads it, beside the setting alone');
        assert.strictEqual(claim().outbound_staging, '', mode + ': the picture is still not handed it');
        assert.strictEqual(M.carryOverPick(q, 'PLN_01', 'outbound_staging').value, 'PLN_06', mode + ': its pick beside Out and back');
        assert.ok(M.rowColumns(q, 'PLN_01', 'staging').every(c => c.field !== 'outbound_staging'), mode + ': still no outbound chip');
    }
});

// THE PICTURE IS NOT HANDED THE HOLD PICKS, AND THE SHARED-STAGING NOTE
// COUNTS ONLY WHAT SHOWS (the owner's seventh answers A1, fifth answers rule
// 3): an Index Swap's back's pick is the Tool change block's, so its lane
// serves nothing the picture draws; a staging no swap reads (here a 2‑Robot
// Swap's stored outbound staging) is no second user of its node.
test('the picture is not handed an Index Swap\'s back\'s hold pick; the shared-staging note counts only stagings that show', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'two_robot_press_index' });
    s = M.reduce(s, { type: 'setPartner', node: 'PLN_01', partner: 'PLN_02' });
    s = M.reduce(s, { type: 'setPairedStaging', node: 'PLN_01', staging: 'PLN_07' });
    const cell = M.pictureCells(s, { positions: POSITIONS, staging: [{ core_node_name: 'PLN_07' }] });
    assert.strictEqual(cell.positions.find(p => p.core_node_name === 'PLN_01').claim.changeover_paired_staging, '');
    assert.deepStrictEqual(cell.staging.find(x => x.core_node_name === 'PLN_07').serves, [], 'the lane serves nothing drawn');
    assert.strictEqual(s.cells.PLN_01.pairedStaging, 'PLN_07', 'the cell keeps it');

    let q = initStyle(7);
    q = M.reduce(q, { type: 'setMode', node: 'PLN_01', mode: 'single_robot' });
    q = M.reduce(q, { type: 'setStaging', node: 'PLN_01', staging: 'PLN_08' });
    q = M.reduce(q, { type: 'setParkOld', node: 'PLN_01', staging: 'PLN_09' });
    q = M.reduce(q, { type: 'setMode', node: 'PLN_04', mode: 'two_robot' });
    q = M.reduce(q, { type: 'setStaging', node: 'PLN_04', staging: 'PLN_10' });
    q = M.reduce(q, { type: 'setParkOld', node: 'PLN_04', staging: 'PLN_09' });
    const shared = () => M.findings(q).filter(f => f.field === 'shared_staging').map(f => f.parts.join());
    assert.ok(q.cells.PLN_04.on && q.cells.PLN_04.parkOld === 'PLN_09', 'setup: PLN_04 stores an outbound staging');
    assert.deepStrictEqual(shared(), [], 'a 2‑Robot Swap\'s outbound staging is no second user of PLN_09');
    q = M.reduce(q, { type: 'setStaging', node: 'PLN_04', staging: 'PLN_08' });
    assert.deepStrictEqual(shared(), ['PLN_08'], 'two inbound stagings on one node still are');
});

// THE STAGED-AT NOTE NAMES EACH POSITION ONCE (the owner's eighth answers,
// seen not fixed in the sixth): a 1‑Robot Swap whose two stagings are one node
// is one position on it, not "(PLN_01, PLN_01)", and a second position on it
// is two. The two stagings on one node are the save's own refusal
// (StagingsCollide), not a shared staging.
test('the staged-at note lists each position on a node once', () => {
    let q = initStyle(7);
    q = M.reduce(q, { type: 'setMode', node: 'PLN_01', mode: 'single_robot' });
    q = M.reduce(q, { type: 'setStaging', node: 'PLN_01', staging: 'PLN_08' });
    q = M.reduce(q, { type: 'setParkOld', node: 'PLN_01', staging: 'PLN_08' });
    const note = () => M.findings(q).filter(f => f.field === 'shared_staging').map(f => f.message);
    assert.deepStrictEqual(note(), [], 'one position staging and parking on PLN_08 shares it with nobody');
    q = M.reduce(q, { type: 'setMode', node: 'PLN_04', mode: 'two_robot' });
    q = M.reduce(q, { type: 'setStaging', node: 'PLN_04', staging: 'PLN_08' });
    assert.deepStrictEqual(note(), ['PLN_08 is staged at by 2 positions (PLN_01, PLN_04)'], 'two positions, each named once');
});

// THE MARKING STYLE'S ROW ANSWERS AS THE PLAN DOES (the owner's sixth answers,
// item 1): where each marked position's new bin waits when each other style
// comes in, an incoming style's pick first. The engine plans every such tool
// change of one fixture and writes where its legs hold each position
// (TestToolChangeHolds_TheMarkingRowAnswersAsThePlan); the model is asked
// here for every row of the same file.
test('the marking style\'s Tool change row answers where each marked position waits as the planned legs do', () => {
    const file = path.join(__dirname, '..', '..', '..', '..', 'engine', 'testdata', 'tool-change-holds.golden.json');
    const g = JSON.parse(fs.readFileSync(file, 'utf8'));
    const nodes = [...new Set([].concat(...g.styles.map(st => [].concat(...st.claims.map(c =>
        [c.core_node_name, c.paired_core_node].filter(Boolean))))))];
    const positions = nodes.map((n, i) => ({ core_node_name: n, kind: 'front', sequence: i + 1 }));
    const want = {}, got = {};
    for (const h of g.holds) want[h.from + ' → ' + h.to + ' · ' + h.position] = h.at;
    for (const st of g.styles) {
        const s = M.init({ styleId: st.id, styleName: st.name, positions: positions, claims: st.claims,
            advanced: st.advanced, routing: [], parts: [], flowspec: FLOWSPEC, processStyles: g.styles });
        for (const c of st.claims) {
            for (const r of M.markedHolds(s, c.core_node_name)) {
                for (const b of r.by) got[st.name + ' → ' + b.style + ' · ' + r.position] = b.at;
            }
        }
    }
    assert.ok(Object.keys(want).length >= 30, 'setup: the planner wrote its rows');
    assert.deepStrictEqual(got, want);
});

// ── a tool change's picks (the owner's fifth answers, rule 2) ───────────────
//
// THE TOOL CHANGE SETTING SAYS WHERE EACH MARKED POSITION'S NEW BIN WAITS, and
// lets the plant pick it: the own node's pick is its inbound staging, an Index
// Swap's paired position's its changeover_paired_staging; nothing picked is
// AT_SOURCE. The cell carries the pick to the wire, and a swap with no paired
// position drops it with the pair.
test('a tool change picks where each marked position waits, and the cell carries it', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'two_robot_press_index' });
    s = M.reduce(s, { type: 'setPartner', node: 'PLN_01', partner: 'PLN_02' });
    s = M.reduce(s, { type: 'setStaging', node: 'PLN_01', staging: '' });
    assert.deepStrictEqual(M.toolChangePicks(s, 'PLN_01'), [], 'no marks, no picks');
    s = M.reduce(s, { type: 'setEvacNodes', node: 'PLN_01', nodes: ['PLN_01', 'PLN_02'] });
    const picks = () => M.toolChangePicks(s, 'PLN_01').map(x => x.position + ':' + x.field + '=' + (x.value || M.AT_SOURCE));
    assert.deepStrictEqual(picks(), ['PLN_01:inbound_staging=waits at source',
        'PLN_02:changeover_paired_staging=waits at source']);
    s = M.reduce(s, { type: 'setStaging', node: 'PLN_01', staging: 'PLN_05' });
    s = M.reduce(s, { type: 'setPairedStaging', node: 'PLN_01', staging: 'PLN_02' });
    assert.deepStrictEqual(picks(), ['PLN_01:inbound_staging=PLN_05', 'PLN_02:changeover_paired_staging=PLN_02']);
    const cell = M.toCells(s).find(c => c.core_node_name === 'PLN_01');
    assert.strictEqual(cell.changeover_paired_staging, 'PLN_02', 'the wire carries the paired pick');
    assert.strictEqual(cell.inbound_staging, 'PLN_05', "and the own node's, its inbound staging");
    assert.ok(M.TOOL_CHANGE_NOTES.hold.indexOf('Tooling done') >= 0, 'the pick says what it does in a tool change');

    s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'two_robot' });
    s = M.reduce(s, { type: 'setEvacNodes', node: 'PLN_01', nodes: ['PLN_01'] });
    assert.deepStrictEqual(picks(), ['PLN_01:inbound_staging=PLN_05'], 'a 2‑Robot Swap marks its own node');
    assert.strictEqual(M.toCells(s).find(c => c.core_node_name === 'PLN_01').changeover_paired_staging, undefined,
        'a swap with no paired position drops its pick with the pair');
});

test('every swap type but the 1‑Robot Swap picks its carry-over outbound staging beside Out and back', () => {
    for (const mode of ['two_robot_press_index', 'two_robot', 'sequential']) {
        let s = initStyle(7);
        s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: mode });
        s = M.reduce(s, { type: 'setEvacNodes', node: 'PLN_01', nodes: ['PLN_01'] });
        assert.strictEqual(M.carryOverPick(s, 'PLN_01', 'replace'), null, mode + ': only beside Out and back');
        const x = M.carryOverPick(s, 'PLN_01', 'outbound_staging');
        assert.ok(x && x.field === 'outbound_staging', mode + ' picks its outbound staging there');
    }
    assert.ok(M.TOOL_CHANGE_NOTES.out.indexOf('Tooling done') >= 0, 'and says what it does');
    let s = initStyle(7);
    s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'single_robot' });
    s = M.reduce(s, { type: 'setEvacNodes', node: 'PLN_01', nodes: ['PLN_01'] });
    assert.strictEqual(M.carryOverPick(s, 'PLN_01', 'outbound_staging'), null,
        "a 1‑Robot Swap's outbound staging is its Staging column's");
});

// ═══ 3. flowspec: a forbidden field is never present ═════════════════════════

test('changing mode clears every field Steady marks Forbidden — every mode, every field', () => {
    for (const mode of MODES) {
        let s = initStyle(7);
        // fill everything the composer can author, then switch mode
        s = M.reduce(s, { type: 'setPartner', node: 'PLN_01', partner: 'PLN_02' });
        s = M.reduce(s, { type: 'setStaging', node: 'PLN_01', staging: 'PLN_02' });
        s = M.reduce(s, { type: 'setParkOld', node: 'PLN_01', staging: 'PLN_05' });
        s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: mode });
        const cell = M.toCells(s).find(c => c.core_node_name === 'PLN_01');
        const role = cell.role;
        const row = FLOWSPEC.steady[role] && FLOWSPEC.steady[role][mode];
        assert.ok(row, 'flowspec has a Steady row for ' + role + '/' + mode);
        for (const field of Object.keys(row)) {
            if (row[field] !== 'forbidden') continue;
            const v = cell[field];
            const empty = v === '' || v === null || v === undefined ||
                (Array.isArray(v) && v.length === 0);
            assert.ok(empty, mode + ': ' + field + ' is forbidden but the cell carries ' + JSON.stringify(v));
        }
    }
});

// ═══ 4. derived views ════════════════════════════════════════════════════════

test('dockNotes(style 7) reads exactly as the spec S4 sentence', () => {
    const d = M.dockNotes(initStyle(7));
    // F3 (2026-09-12): the note names the FIELD, and the positions it drives.
    // It read `Robot 1 brings new stock here → …`, which is a sentence about
    // `inbound_source` that never says which field it means.
    assert.strictEqual(d.in.note, 'Inbound source · Robot 1 → PLN_02, PLN_05');
    // The full tote leaves on Robot 1, which lifts it off the front; it read
    // Robot 2, against the builders.
    assert.strictEqual(d.out.note, 'Outbound destination · Robot 1 ← PLN_01, PLN_04');
    assert.strictEqual(d.in.group, 'Supermarket Empty Totes');
    assert.strictEqual(d.out.group, 'Supermarket Area');
});

// EACH CELL'S OWN ROBOT. A flow mixing a two_robot cell with a single_robot
// one clears the first on Robot 2 and the second on Robot 1; the out note
// names each robot with its positions, and the flow-level words still say
// the flow uses both.
test('dockNotes and cellRobots in a mixed flow name each cell its own robot', () => {
    const s = initStyle(11);
    s.cells.PLN_06 = Object.assign({}, s.cells.PLN_06, { mode: 'single_robot' });
    assert.deepStrictEqual(M.cellRobots(s, 'PLN_03'), { in: 1, out: 2 });
    assert.deepStrictEqual(M.cellRobots(s, 'PLN_06'), { in: 1, out: 1 });
    const d = M.dockNotes(s);
    assert.strictEqual(d.out.note, 'Outbound destination · Robot 1 ← PLN_06 · Robot 2 ← PLN_03');
    assert.strictEqual(d.out.robot, 0);
    assert.strictEqual(d.in.robot, 1);
    assert.strictEqual(M.robotWords(s), 'Robot 1 and Robot 2');
});

// Two cells staging at one lane bring both bins up through it: the dock note
// names the lane once (a weld line whose neighbours share a lane read
// "SLN_010, SLN_010" before, which is two lanes of one name).
test('dockNotes names a lane two cells share once', () => {
    const s = initStyle(11);
    for (const n of ['PLN_03', 'PLN_06']) s.cells[n] = Object.assign({}, s.cells[n], { staging: 'SLN_SHARED' });
    assert.strictEqual(M.dockNotes(s).in.note, 'Inbound source · Robot 1 → SLN_SHARED');
});

// The third line under the group name is the GROUP'S MEMBER NODES, which is
// what the read-only picture draws (operator-flow.js dockNotes: inMembers =
// groups[srcs[0]]). It used to be the positions — the same names the note
// above it already carries — so the strip said where the bins go twice and
// never said where they come from.
test('dockNotes members are the routing group nodes, not the positions', () => {
    const d = M.dockNotes(initStyle(7));
    // Against the GROUPS map, not against literals: this is the same rule
    // operator-flow.js's dockNotes applies (inMembers = groups[srcs[0]]), and
    // stating it that way is what makes the two drawings agree by construction.
    assert.deepStrictEqual(d.in.members, GROUPS['Supermarket Empty Totes']);
    assert.deepStrictEqual(d.out.members, GROUPS['Supermarket Area']);
    // the positions are still available, under their own name
    assert.deepStrictEqual(d.in.targets, ['PLN_02', 'PLN_05']);
    assert.deepStrictEqual(d.out.targets, ['PLN_01', 'PLN_04']);
});

// THE BIN WORD IS GONE (owner ruling R2, 2026-09-12), and with it the test
// that pinned it — `the bin word is the TARGET style s, and defaults to bins
// when unknown`, which asserted that the composer says the word of the style
// it is changing TO while the picture behind it says the running one's. The
// rule was right; the word it was about is no longer on any surface, and
// state.binWord, M.binWord and M.oneBinWord went with it.
//
// What replaces it is the pin below: no surface the model writes carries one.
// What replaces it is the pin below, stated as the PROPERTY rather than as a
// word hunt: `old bins to` is still a column heading on D1 and in the compare
// table's field words, and a test that banned the substring would be banning
// the headings this round left alone. The thing R2 removed is a word DERIVED
// FROM THE STYLE'S PAYLOAD, so that is what this holds.
test('nothing the model writes is derived from what a part travels in', () => {
    const f = FIXTURES.styles['11'];
    const mk = opts => M.init(Object.assign({
        styleId: 11, styleName: f.name, positions: POSITIONS, routing: ROUTING,
        claims: f.claims, parts: f.parts, flowspec: FLOWSPEC, groups: GROUPS,
    }, opts));
    const written = s => [
        M.dockNotes(s).in.note, M.dockNotes(s).out.note,
        M.bar(s).heading, M.bar(s).detail,
        ...M.cardLines(s, 'PLN_03'),
    ].join(' | ');
    // The option the composer used to be handed is ignored, whatever it says.
    assert.strictEqual(written(mk({ binWord: 'totes' })), written(mk({})));
    assert.strictEqual(written(mk({ binWord: 'racks' })), written(mk({})));
    // And the two functions that answered for it are gone, not renamed.
    assert.strictEqual(typeof M.binWord, 'undefined');
    assert.strictEqual(typeof M.oneBinWord, 'undefined');
    // The one word that could only have come from a payload catalog is absent
    // from the sentences that carried it. Checked over those and not over the
    // bar's detail, which names ROUTING GROUPS — `Supermarket Empty Totes` is
    // a lane's name at Hopkinsville, not a word for what a bin is.
    const t = mk({});
    const carried = [M.dockNotes(t).in.note, M.dockNotes(t).out.note, ...M.cardLines(t, 'PLN_03')].join(' | ');
    assert.ok(carried.toLowerCase().indexOf('tote') < 0, carried);
});

// PRESS WORDS ONLY ON A PRESS-INDEX CELL (R-C). "On deck", "back position"
// and "front position" are a press's words; a sequential A/B pair or any other
// cell gets the generic ones. Which is which comes from the mode's flowspec row
// (a row that allows refill_by is a press index), never its name.
test('the picture says press words only on a press-index cell', () => {
    let s = initStyle(7);
    assert.deepStrictEqual(M.cardLines(s, 'PLN_02'), ['on deck for PLN_01'], 'press index: the back slot is on deck');
    assert.deepStrictEqual(M.cardLines(s, 'PLN_03'), ['front position'], 'press index: a free front keeps its word');
    s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'sequential' });
    s = M.reduce(s, { type: 'setMode', node: 'PLN_04', mode: 'sequential' });
    assert.deepStrictEqual(M.cardLines(s, 'PLN_02'), ['paired with PLN_01'], 'sequential: a partner, not on deck');
    assert.deepStrictEqual(M.cardLines(s, 'PLN_03'), ['position'], 'no press-index cell: no front/back word');
});

// ON THE RELATION PICTURE A POSITION NOTHING NAMES HAS NO CAPTION, press cell
// or not, with flowspec or without: Kind is not the row there. A named one
// keeps its words.
test('cardLines on the relation picture: an idle card has no caption', () => {
    let s = initStyle(7);
    assert.deepStrictEqual(M.cardLines(s, 'PLN_03', true), [], 'press index: no Kind word');
    assert.deepStrictEqual(M.cardLines(s, 'PLN_02', true), ['on deck for PLN_01'], 'a named card keeps its words');
    assert.deepStrictEqual(M.cardLines(Object.assign({}, s, { flowspec: null }), 'PLN_03', true), [], 'without flowspec');
    assert.deepStrictEqual(M.cardLines(Object.assign({}, s, { flowspec: null }), 'PLN_03'), ['front position'],
        'off the relation picture, without flowspec, Kind');
    s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'sequential' });
    s = M.reduce(s, { type: 'setMode', node: 'PLN_04', mode: 'sequential' });
    assert.deepStrictEqual(M.cardLines(s, 'PLN_03', true), [], 'no press-index cell');
});

test('cardLines are the reference CARDLINE, verbatim', () => {
    const s = initStyle(7);
    assert.deepStrictEqual(M.cardLines(s, 'PLN_01'),
        ['Robot 1 supplies PLN_02', 'Robot 2 indexes']);
    const s11 = initStyle(11);
    assert.deepStrictEqual(M.cardLines(s11, 'PLN_03'),
        ['Robot 1 stages at PLN_02', 'Robot 2 pulls old']);
    // ONE ROBOT READS ITS TWO MOVES (owner's pick, the module reference): the
    // staging places' names are on the slots now, so the card says what the
    // robot does — from this table, the one every mode's card reads.
    let one = M.reduce(initStyle(7), { type: 'setMode', node: 'PLN_01', mode: 'single_robot' });
    one = M.reduce(one, { type: 'setStaging', node: 'PLN_01', staging: 'PLN_02' });
    one = M.reduce(one, { type: 'setParkOld', node: 'PLN_01', staging: 'PLN_05' });
    assert.deepStrictEqual(M.cardLines(one, 'PLN_01'), ['Robot 1 moves in', 'Robot 1 clears old']);
});

// THE PRESS INDEX NAMES THE ROBOT THE SWAP SENDS (SPR Press 6, 2026-11-05):
// the line said Robot 1 supplies on a press set to Robot 2. The stored claim's
// flag, then a drafted Advanced over it, then a state built with no Advanced
// at all (the board's read-only picture) reading the minted default.
test('cardLines on a press index say which robot fetches the empty', () => {
    const stored = initStyle(7);
    stored.priorAdvanced = { PLN_01: { refill_by: 'index_robot' } };
    assert.deepStrictEqual(M.cardLines(stored, 'PLN_01'), ['Robot 2 indexes', 'Robot 2 supplies PLN_02'],
        'the stored claim says Robot 2');
    const drafted = M.reduce(stored, { type: 'setAdvanced', node: 'PLN_01',
        advanced: Object.assign(advancedDefaults(), { refill_by: 'clearing_robot' }) });
    assert.deepStrictEqual(M.cardLines(drafted, 'PLN_01'), ['Robot 1 supplies PLN_02', 'Robot 2 indexes'],
        'a drafted Advanced beats the stored claim');
    const bare = Object.assign({}, initStyle(7), { priorAdvanced: undefined });
    assert.deepStrictEqual(M.cardLines(bare, 'PLN_01'), ['Robot 1 supplies PLN_02', 'Robot 2 indexes'],
        'no Advanced anywhere: the minted default');
});

test('legs(style 7) is one Robot 2 index leg per paired position', () => {
    const l = M.legs(initStyle(7));
    assert.strictEqual(l.length, 2);
    assert.ok(l.every(x => x.robot === 2 && x.kind === 'index'));
    assert.deepStrictEqual(l.map(x => x.to).sort(), ['PLN_01', 'PLN_04']);
});

test('legs(style 11) is one Robot 1 move leg per staged position', () => {
    const l = M.legs(initStyle(11));
    assert.strictEqual(l.length, 2);
    assert.ok(l.every(x => x.robot === 1 && x.kind === 'move'));
});

// ═══ 5. the bar ══════════════════════════════════════════════════════════════

test('bar: nothing in the flow', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'startBlank' });
    const b = M.bar(s);
    assert.strictEqual(b.heading, 'Nothing in the flow yet');
    assert.strictEqual(b.detail, 'Tap a position to add it, or pick a flow above');
    assert.strictEqual(b.tone, 'empty');
    assert.strictEqual(b.button.enabled, false);
});

test('bar: preview OK', () => {
    let s = initStyle(7);
    s = M.applyPreview(s, {
        order_count: 4, findings: [], unresolved: [],
        preflight: { state: 'ok', missing: [] }, fingerprint: 'abc', actions: [],
    });
    const b = M.bar(s);
    assert.strictEqual(b.heading, 'Preview OK · 4 orders');
    assert.strictEqual(b.tone, 'ok');
    assert.strictEqual(b.button.label, 'Save and start');
    assert.strictEqual(b.button.enabled, true);
});

// ONE ORDER IS SINGULAR. The heading counts what the preview plans, and
// `1 orders` is the bar getting its own grammar wrong.
test('bar: preview OK with one order says 1 order', () => {
    let s = initStyle(7);
    s = M.applyPreview(s, {
        order_count: 1, findings: [], unresolved: [],
        preflight: { state: 'ok', missing: [] }, fingerprint: 'abc', actions: [],
    });
    assert.strictEqual(M.bar(s).heading, 'Preview OK · 1 order');
});

// A SERVER FINDING SAYS ITS SENTENCE ONCE. The finding's message is the whole
// sentence; carrying it again as the detail made the bar print it twice,
// joined by a dash.
test('bar: one server finding reads 1 to fix and its sentence once', () => {
    let s = initStyle(7);
    const msg = '1‑Robot Swap requires inbound staging';
    s = M.applyPreview(s, {
        order_count: 2, unresolved: [], actions: [], fingerprint: 'abc',
        preflight: { state: 'ok', missing: [] },
        findings: [{ core_node_name: 'PLN_09', field: 'inbound_staging', side: '',
            severity: 'error', message: msg }],
    });
    const b = M.bar(s);
    assert.strictEqual(b.heading, '1 to fix');
    assert.strictEqual(b.detail, msg);
    const f = M.findings(s).find(x => !x.local);
    assert.strictEqual(f.detail, '');
});

// A ONE-NODE LINE'S SAVE WARNING IS A NOTE, NOT A FIX (final brief 2b, point
// 3). The server's warning on a Sequential A/B position with no partner rides
// the bar's ok arm as its note and leaves the flow saveable, and it marks no
// card: cardFindings is the errors only, so a card's red pill is a refusal's.
test('bar: a no-partner warning is a note, the flow saveable, and no card alarm', () => {
    let s = initStyle(7);
    const warn = 'PLN_01 has no partner: one node, empty from each lift until the next bin is set down';
    const warning = { core_node_name: 'PLN_01', field: 'paired_core_node', side: 'to', severity: 'warning', message: warn };
    const preview = findings => ({
        order_count: 2, unresolved: [], actions: [], fingerprint: 'abc',
        preflight: { state: 'ok', missing: [] }, findings: findings,
    });
    s = M.applyPreview(s, preview([warning]));
    const b = M.bar(s);
    assert.strictEqual(b.tone, 'ok');
    assert.strictEqual(b.button.enabled, true);
    assert.ok(b.detail.indexOf('note: ' + warn) >= 0, 'the bar does not carry the warning: ' + b.detail);
    assert.deepStrictEqual(M.cardFindings(s), {});
    s = M.applyPreview(s, preview([warning,
        { core_node_name: 'PLN_01', field: 'payload_code', side: 'to', severity: 'error', message: 'which part?' }]));
    assert.deepStrictEqual(M.cardFindings(s), { PLN_01: 'which part?' });
});

// TWO THINGS, and the second one is the point. Clearing PLN_01's swap mode
// takes it out of the DRAFT — toCells skips a cell with no choreography — so
// the part that was on it has nowhere to go, and the server says so
// (domain.ValidateFlowPartsPlaced reads the draft). The model used to count a
// part on an inactive cell as placed, so the bar read `1 thing to fix` and
// then the preview came back with a finding the bar had not counted.
test('bar: blocked names the findings and disables the button', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: null });
    const b = M.bar(s);
    assert.strictEqual(b.heading, '2 to fix · showing the first');
    assert.strictEqual(b.tone, 'blocked');
    assert.strictEqual(b.button.enabled, false);
    assert.strictEqual(b.button.label, 'Fix the flow to continue');
    const fields = M.findings(s).map(f => f.field).sort();
    assert.deepStrictEqual(fields, ['swap_mode', 'unplaced_part'],
        'a position with no choreography, and the part it was carrying');
});

// F1. The seam answers 400 with the same body when a flow plans nothing, and
// with `error` alone when it refuses outright (Core unavailable for a
// press-index bin type is the one the shots hit). Neither is an OK preview.
test('bar: a preview that fires no orders is blocked, not OK', () => {
    let s = initStyle(7);
    s = M.applyPreview(s, {
        order_count: 0, findings: [], unresolved: [],
        preflight: { state: 'ok', missing: [] }, fingerprint: 'abc', actions: [],
    });
    const b = M.bar(s);
    assert.strictEqual(b.tone, 'blocked');
    assert.strictEqual(b.button.enabled, false);
    assert.strictEqual(b.button.label, 'Fix the flow to continue');
});

test('bar: a 400 with only an error shows the server sentence verbatim', () => {
    let s = initStyle(7);
    const err = 'changeover refused: Core not heard from yet; cannot determine bin types for an Index Swap changeover at PLN_01';
    s = M.applyPreview(s, { error: err });
    const b = M.bar(s);
    assert.strictEqual(b.heading, err);
    assert.strictEqual(b.tone, 'blocked');
    assert.strictEqual(b.button.enabled, false);
});

// "unchecked" is the server's answer both when Core could not be asked and when
// nobody asked (a preview without ?preflight=1 — every edit-loop preview, and
// every desktop preview). Only the client knows which, so applyPreview is told.
test('bar: Core unreachable, when the preview asked, says so in the detail', () => {
    let s = initStyle(7);
    s = M.applyPreview(s, {
        order_count: 4, findings: [], unresolved: [],
        preflight: { state: 'unchecked', missing: [] }, fingerprint: 'abc', actions: [],
    }, { preflight: true });
    assert.strictEqual(M.bar(s).detail, 'Inventory not checked — Core is unreachable');
});

test('bar: a preview that did not ask about inventory says nothing about it', () => {
    let s = initStyle(7);
    s = M.applyPreview(s, {
        order_count: 4, findings: [], unresolved: [],
        preflight: { state: 'unchecked', missing: [] }, fingerprint: 'abc', actions: [],
    });
    assert.strictEqual(s.preview.preflight, null);
    const d = M.bar(s).detail;
    assert.ok(!/Inventory/.test(d), 'unasked preview spoke about inventory: ' + d);
    assert.ok(d.startsWith('Inbound source '), 'detail lost the dock line: ' + d);
});

// ═══ 6. findings ═════════════════════════════════════════════════════════════

test('findingShort covers the four spec short texts', () => {
    assert.strictEqual(M.findingShort({ field: 'swap_mode', message: 'x' }), 'how does it swap?');
    assert.strictEqual(M.findingShort({ field: 'payload_code', message: 'x' }), 'which part?');
    // F3: a pill names its FIELD. `nowhere to send old bin` was a sentence
    // about outbound_destination that never said which field it meant, and a
    // pill an operator cannot map to a control is one they cannot act on.
    assert.strictEqual(M.findingShort({ field: 'inbound_staging', message: 'x' }), 'no inbound staging');
    assert.strictEqual(M.findingShort({ field: 'outbound_destination', message: 'x' }), 'no outbound destination');
});

test('findingShort falls back to the server message, never blank', () => {
    const s = M.findingShort({ field: 'something_new', message: 'the server said this' });
    assert.strictEqual(s, 'the server said this');
    assert.ok(M.findingShort({ field: 'x', message: '' }).length > 0, 'never blank');
});

// THREE LOCAL FINDINGS since owner ruling R8 (2026-09-12): the two positions
// the server cannot raise before a preview, and a part with no position, which
// this draft earns twice over — PLN_01 loses its choreography and PLN_04 loses
// its part, so both of style 7's parts end up on nothing.
test('the client raises the three local findings', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: null });
    s = M.reduce(s, { type: 'setPart', node: 'PLN_04', payloadCode: null });
    const local = M.findings(s).filter(f => f.local);
    assert.deepStrictEqual(local.map(f => f.short).sort(),
        ['how does it swap?', 'needs a position', 'which part?']);
});

// R8: a part with no position, in one finding naming them all, and NO node —
// "which position?" is the question it is asking.
// THE TWO SURFACES HAND applyPreset TWO SHAPES, and it has to take both.
//
// The station's strip card carries ComposerPreset.Cells — a MAP keyed by
// position. The desktop's apply modal carries PresetRow.Shape — the server's
// ARRAY of FlowCells. `built['PLN_01']` on an array is undefined, so under the
// array every cell fell through to blank and the apply wrote an EMPTY flow:
// `Save to 1 part` would have deleted every claim of the part it was applied
// to, under a diff that said `PLN_01 · added to the flow` — because shapeDiff
// normalises through presetCells and the reducer did not.
test('applyPreset takes the array and the map, and lands the same flow', () => {
    const base = initStyle(7);
    const asMap = { cells: { PLN_03: { swap_mode: 'two_robot', inbound_staging: 'PLN_02',
        inbound_source: 'Supermarket Empty Totes', outbound_destination: 'Supermarket Area' } } };
    const asArray = { cells: [{ core_node_name: 'PLN_03', swap_mode: 'two_robot', inbound_staging: 'PLN_02',
        inbound_source: 'Supermarket Empty Totes', outbound_destination: 'Supermarket Area' }] };
    const fromMap = M.reduce(base, { type: 'applyPreset', preset: asMap });
    const fromArray = M.reduce(base, { type: 'applyPreset', preset: asArray });
    assert.deepStrictEqual(M.toCells(fromArray), M.toCells(fromMap));
    // AND IT IS NOT EMPTY. The failure being guarded is "every cell went
    // blank", which two empty flows would compare equal on.
    assert.strictEqual(M.toCells(fromArray).length, 1, 'the applied flow is empty');
    assert.strictEqual(M.toCells(fromArray)[0].core_node_name, 'PLN_03');
    // The diff and the apply read the same cells: the diff says a position
    // arrives, so the applied flow has it.
    for (const d of M.shapeDiff(base, asArray)) {
        if (d.label === 'added to the flow') {
            assert.ok(M.toCells(fromArray).some(c => c.core_node_name === d.node),
                d.node + ' is in the diff and not in the flow the apply built');
        }
    }
});

// F1 (owner ruling, 2026-09-12): the apply modal finishes the job itself, and
// the way it does is `applyPreset` then `setPart` on the row's own model. That
// only works if the pair lands the same cell a hand-built one does — the modal
// would otherwise be writing a flow the composer cannot make.
test('applyPreset then setPart equals a hand-placed cell', () => {
    const shape = [{ core_node_name: 'PLN_03', swap_mode: 'two_robot', inbound_staging: 'PLN_02',
        inbound_source: 'Supermarket Empty Totes', outbound_destination: 'Supermarket Area' }];
    const part = FIXTURES.styles['7'].parts[0];
    const code = part.payload_code || part;

    // the modal's way: apply the shape, then answer its one question
    let viaApply = M.reduce(initStyle(7), { type: 'applyPreset', preset: { cells: shape } });
    assert.ok(M.toCells(viaApply).every(c => !c.payload_code), 'the shape arrived carrying a part');
    viaApply = M.reduce(viaApply, { type: 'setPart', node: 'PLN_03', payloadCode: code });

    // the composer's way: build the same cell by hand from blank
    let byHand = M.reduce(initStyle(7), { type: 'startBlank' });
    byHand = M.reduce(byHand, { type: 'addPosition', node: 'PLN_03' });
    byHand = M.reduce(byHand, { type: 'setMode', node: 'PLN_03', mode: 'two_robot' });
    byHand = M.reduce(byHand, { type: 'setStaging', node: 'PLN_03', staging: 'PLN_02' });
    byHand = M.reduce(byHand, { type: 'setSource', node: 'PLN_03', source: 'Supermarket Empty Totes' });
    byHand = M.reduce(byHand, { type: 'setDest', node: 'PLN_03', dest: 'Supermarket Area' });
    byHand = M.reduce(byHand, { type: 'setPart', node: 'PLN_03', payloadCode: code });

    assert.deepStrictEqual(M.toCells(viaApply), M.toCells(byHand));
    // AND THE PICK IS IN THE WIRE'S OWN FIELD. `payload_code` is what the save
    // sends and what the server validates; a pick that landed anywhere else
    // would preview clean and save refused.
    const cell = M.toCells(viaApply).find(c => c.core_node_name === 'PLN_03');
    assert.strictEqual(cell.payload_code, code);
    // The flow is clean now: nothing left for the modal to ask.
    assert.strictEqual(M.toCells(viaApply).filter(c => !c.payload_code).length, 0);
});

test('a part with no position is one finding, naming every loose part', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'setPart', node: 'PLN_01', payloadCode: null });
    s = M.reduce(s, { type: 'setPart', node: 'PLN_04', payloadCode: null });
    const f = M.findings(s).find(x => x.field === 'unplaced_part');
    assert.ok(f, 'no unplaced-part finding');
    assert.strictEqual(f.node, '');
    assert.strictEqual(f.message, '2 parts need a position');
    assert.strictEqual(f.parts.length, 2);
    // One, and singular.
    let one = M.reduce(initStyle(7), { type: 'setPart', node: 'PLN_01', payloadCode: null });
    assert.strictEqual(M.findings(one).find(x => x.field === 'unplaced_part').message,
        '1 part needs a position');
});

// A BLANK FLOW LEAVES NOTHING UNPLACED. Every part is loose by construction
// before a position is tapped, and `2 parts need a position` over an empty
// stage is the screen scolding an operator for not having started.
test('the blank state raises no unplaced-part finding', () => {
    const s = M.reduce(initStyle(7), { type: 'startBlank' });
    assert.deepStrictEqual(M.findings(s), []);
    assert.strictEqual(M.bar(s).heading, 'Nothing in the flow yet');
});

// R8 again, from the other side: the server raises the same fact from the
// STORED rows, and one problem may only produce one row.
test('the server copy of the unplaced-part finding is not counted twice', () => {
    let s = M.reduce(initStyle(7), { type: 'setPart', node: 'PLN_01', payloadCode: null });
    s = M.applyPreview(s, {
        order_count: 2, unresolved: [], actions: [], fingerprint: 'fp',
        preflight: { state: 'ok', missing: [] },
        findings: [{ core_node_name: '', side: 'to', field: 'payload_code', severity: 'error',
            message: '1 part needs a position: SYN-A-P002' }],
    });
    const loose = M.findings(s).filter(f => f.field === 'unplaced_part' ||
        (!f.node && f.field === 'payload_code'));
    assert.strictEqual(loose.length, 1, 'one problem, two authors, two rows: ' + JSON.stringify(loose));
});

test('applyPreview carries the server findings through unchanged', () => {
    let s = initStyle(7);
    const f = { core_node_name: 'PLN_04', side: 'to', field: 'outbound_destination', severity: 'error', message: 'no destination' };
    s = M.applyPreview(s, {
        order_count: 0, findings: [f], unresolved: [],
        preflight: { state: 'ok', missing: [] }, fingerprint: 'abc', actions: [],
    });
    const got = M.findings(s).find(x => !x.local);
    assert.strictEqual(got.message, 'no destination');
    assert.strictEqual(got.short, 'no outbound destination');
});

// ── the bar's shape, every state ─────────────────────────────────────────────
//
// bar() is the one line both surfaces draw (the HMI's strip and the desktop's
// bar read the same call), so its keys are a contract: heading, detail, tone,
// button{label,enabled}. Pinned over the RETURNED object rather than rendered
// markup, so a renderer change cannot move it and a model change cannot slip
// a key past the two renderers that read it.
test('the bar shape is the same four keys in every state', () => {
    const shape = b => JSON.stringify(Object.keys(b).sort()) + '|' +
        JSON.stringify(Object.keys(b.button).sort());
    const wantShape = JSON.stringify(['button', 'detail', 'heading', 'tone']) + '|' +
        JSON.stringify(['enabled', 'label']);

    // Blocked: a part pulled off its position.
    let s = M.reduce(initStyle(7), { type: 'setPart', node: 'PLN_01', payloadCode: null });
    let b = M.bar(s);
    assert.strictEqual(shape(b), wantShape, 'blocked state keys: ' + shape(b));
    assert.strictEqual(b.tone, 'blocked');
    // TWO rows for ONE pulled part, and that is the old count too: the
    // position asks which part runs there and the part asks which position
    // takes it. One problem, asked from both ends — the dedup below only
    // collapses the pair when the SERVER also raises it.
    assert.strictEqual(b.heading, '2 to fix · showing the first');
    assert.ok(b.detail.indexOf('PLN_01') >= 0, b.detail);
    assert.strictEqual(b.button.enabled, false);

    // Blank: nothing in the flow yet.
    b = M.bar(M.reduce(initStyle(7), { type: 'startBlank' }));
    assert.strictEqual(shape(b), wantShape, 'blank state keys: ' + shape(b));
    assert.strictEqual(b.tone, 'empty');
    assert.strictEqual(b.heading, 'Nothing in the flow yet');
    assert.strictEqual(b.button.enabled, false);

    // Running: saved changes take effect on the next trip.
    let run = initStyle(7);
    run = M.applyPreview(run, {
        order_count: 3, running: true, unresolved: [], actions: [], fingerprint: 'fp',
        preflight: { state: 'ok', missing: [] }, findings: [],
    });
    b = M.bar(run);
    assert.strictEqual(shape(b), wantShape, 'running state keys: ' + shape(b));
    assert.strictEqual(b.tone, 'ok');
    assert.ok(/running — saved changes/.test(b.heading), b.heading);

    // Preview OK.
    let ok = initStyle(7);
    ok = M.applyPreview(ok, {
        order_count: 3, unresolved: [], actions: [], fingerprint: 'fp',
        preflight: { state: 'ok', missing: [] }, findings: [],
    });
    b = M.bar(ok);
    assert.strictEqual(shape(b), wantShape, 'ok state keys: ' + shape(b));
    assert.strictEqual(b.tone, 'ok');
    assert.strictEqual(b.heading, 'Preview OK · 3 orders');
    assert.strictEqual(b.button.enabled, true);
});

// ═══ 7. the vocabulary rule ══════════════════════════════════════════════════

// SPEC §0.7. Asserted over what the model RETURNS rather than over its source:
// the source carries CSS token names (--os-r1) and prose, and a regex over
// literals reports those as violations while missing a string the model builds
// by concatenation. Everything an operator can read comes out of these calls.
test('no operator-visible string says R1 or R2', () => {
    const s7 = initStyle(7), s11 = initStyle(11);
    const said = [];
    for (const s of [s7, s11]) {
        const d = M.dockNotes(s);
        said.push(d.in.note, d.out.note, d.in.group, d.out.group);
        for (const p of POSITIONS) said.push(...M.cardLines(s, p.core_node_name));
        for (const l of M.legs(s)) said.push(l.label);
        const b = M.bar(s);
        said.push(b.heading, b.detail, b.button.label);
        for (const f of M.findings(s)) said.push(f.short, f.message, f.detail);
    }
    said.push(...Object.values(M.modeLabels()));
    for (const lit of said.filter(Boolean)) {
        assert.ok(!/\bR[12]\b/.test(lit), 'operator-visible string says R1/R2: ' + lit);
    }
});

// Owner ruling 2026-09-10 (§9.3). The default is the FLOOR, not the common case:
// a style with no claims reads the press, not a constant.
test('role: a style with no claims of its own reads the process, not consume', () => {
    const seven = FIXTURES.styles['7'].claims;   // produce claims on this press
    const blank = M.init({
        styleId: 999, styleName: 'never run here', positions: POSITIONS, routing: ROUTING,
        claims: [], parts: [], flowspec: FLOWSPEC, groups: GROUPS,
        processClaims: seven,
    });
    assert.strictEqual(blank.cells.PLN_01.role, 'produce',
        'the press produces under every other style; a blank style says so too');
    // The node-scoped source answers first now (pick-a-part U2): PLN_01 is
    // claimed by those styles, so the answer is read off PLN_01's own claims.
    assert.strictEqual(blank.roleSources.PLN_01, "the process's other styles on this position");
    // and with nothing to read anywhere, consume is still the floor
    const nothing = M.init({
        styleId: 998, styleName: 'empty process', positions: POSITIONS, routing: ROUTING,
        claims: [], parts: [], flowspec: FLOWSPEC, groups: GROUPS, processClaims: [],
    });
    assert.strictEqual(nothing.cells.PLN_01.role, 'consume');
    assert.strictEqual(nothing.roleSources.PLN_01, 'default');
});

// A MIXED-ROLE CELL (pick-a-part U2, O-3). Four consume positions and one
// produce: the process majority says consume, and the produce position's own
// claims on other styles say produce. The node answers.
test('role: a mixed cell reads each position off its own claims, not the majority', () => {
    const consume = n => ({ core_node_name: n, role: 'consume', swap_mode: 'two_robot' });
    const processClaims = [consume('PLN_02'), consume('PLN_03'), consume('PLN_05'), consume('PLN_06'),
        { core_node_name: 'PLN_01', role: 'produce', swap_mode: 'two_robot' }];
    const s = M.init({
        styleId: 997, styleName: 'new on a mixed cell', positions: POSITIONS, routing: ROUTING,
        claims: [], parts: [], flowspec: FLOWSPEC, groups: GROUPS, processClaims: processClaims,
    });
    assert.strictEqual(s.cells.PLN_01.role, 'produce');
    assert.strictEqual(s.cells.PLN_02.role, 'consume');
});

// THE PRESET'S ROLE WINS (pick-a-part O-3, named behaviour change): a recipe
// cell that says produce makes the position produce, whatever the target had.
test('applyPreset honours a non-blank preset role and keeps the target\'s when blank', () => {
    const s0 = M.init({
        styleId: 996, styleName: 'x', positions: POSITIONS, routing: ROUTING,
        claims: [], parts: [], flowspec: FLOWSPEC, groups: GROUPS, processClaims: [],
    });
    assert.strictEqual(s0.cells.PLN_01.role, 'consume');
    const s1 = M.reduce(s0, { type: 'applyPreset', preset: { cells: [
        { core_node_name: 'PLN_01', role: 'produce', swap_mode: 'two_robot' },
        { core_node_name: 'PLN_02', role: '', swap_mode: 'two_robot' },
    ] } });
    assert.strictEqual(s1.cells.PLN_01.role, 'produce');
    assert.strictEqual(s1.cells.PLN_02.role, 'consume');
});

// A SHAPE DRAFT ASKS NO PART (pick-a-part U2): a recipe never carries one.
test('a shape draft does not raise "which part runs here?"', () => {
    const draft = M.reduce(M.init({
        styleId: 0, styleName: 'New shape', positions: POSITIONS, routing: ROUTING,
        claims: [], parts: [], flowspec: FLOWSPEC, groups: GROUPS, processClaims: [], shape: true,
    }), { type: 'applyPreset', preset: { cells: [{ core_node_name: 'PLN_01', role: 'produce', swap_mode: 'two_robot' }] } });
    assert.ok(!M.findings(draft).some(f => f.field === 'payload_code'),
        JSON.stringify(M.findings(draft)));
});

test('role: the style s own claim still wins over the process', () => {
    const s = initStyle(7);
    assert.strictEqual(s.cells.PLN_01.role, 'produce');
    assert.strictEqual(s.roleSources.PLN_01, 'prior claim');
});

// ═══ 9. Advanced (U9b) ═══════════════════════════════════════════════════════
//
// The wire half of these is pinned in Go (domain/flow_advanced_test.go). What
// is here is the half only the model can answer: that a draft says nothing
// until Apply, that Apply says everything, and that "N set" counts what
// domain.ClaimHas counts.

test('Advanced is absent from every cell until Apply', () => {
    const s = initStyle(7);
    for (const cell of M.toCells(s)) {
        assert.ok(!('advanced' in cell),
            cell.core_node_name + ' spoke advanced with the modal never opened');
    }
});

test('the modal opens on the stored claim, and on the defaults for a position with none', () => {
    const s = initStyle(7);
    // The fixture is Go's own AdvancedOf, so this is the wire's answer with the
    // one translation the wire needs: Go writes an empty list as null and the
    // model reads null as the default.
    const stored = FIXTURES.styles['7'].advanced.PLN_01;
    const want = advancedDefaults();
    for (const k of Object.keys(want)) if (stored[k] !== null && stored[k] !== undefined) want[k] = stored[k];
    assert.deepStrictEqual(M.advancedFor(s, 'PLN_01'), want);

});

test('a null list on the wire reads as the empty default, not as null', () => {
    // Go marshals an empty []string as null. A merge that lets null through
    // puts it on the object the modal maps over, and the sheet does not open.
    const s = M.init({
        styleId: 1, styleName: 'x', positions: POSITIONS, routing: ROUTING,
        claims: [], parts: [], flowspec: FLOWSPEC, groups: GROUPS,
        advanced: { PLN_01: { allowed_payload_codes: null, reorder_point: 5 } },
    });
    const a = M.advancedFor(s, 'PLN_01');
    assert.deepStrictEqual(a.allowed_payload_codes, []);
    assert.strictEqual(a.reorder_point, 5);
    assert.strictEqual(a.changeover_carryover_disposition, 'replace');
});

test('Apply lands on exactly one cell and travels to the wire', () => {
    const s = initStyle(7);
    const adv = Object.assign(M.advancedFor(s, 'PLN_01'), { reorder_point: 12 });
    const after = M.reduce(s, { type: 'setAdvanced', node: 'PLN_01', advanced: adv });

    const cells = M.toCells(after);
    const one = cells.find(c => c.core_node_name === 'PLN_01');
    assert.strictEqual(one.advanced.reorder_point, 12);
    assert.ok(!('reorder_point_source' in one.advanced), 'the wire carries no reorder-point stamp');
    for (const c of cells) {
        if (c.core_node_name === 'PLN_01') continue;
        assert.ok(!('advanced' in c), c.core_node_name + ' was dragged into another position s Apply');
    }
    // And the draft the modal edited is a copy: mutating it after Apply does
    // not reach the state.
    adv.reorder_point = 999;
    assert.strictEqual(M.toCells(after).find(c => c.core_node_name === 'PLN_01').advanced.reorder_point, 12);
});

test('a stored strict_pack opens on and survives an Apply to the wire', () => {
    // The sheet's object is ADVANCED_DEFAULTS merged key by key with the stored
    // block, so a key the defaults do not name is dropped on open, and an Apply
    // then sends the block without it: Expand writes the cap off.
    const f = FIXTURES.styles['7'];
    const advanced = Object.assign({}, f.advanced);
    advanced.PLN_01 = Object.assign({}, advanced.PLN_01, { strict_pack: true });
    const s = M.init({
        styleId: 7, styleName: f.name, positions: POSITIONS, routing: ROUTING,
        claims: f.claims, parts: f.parts, lastRun: f.last_run || null, flowspec: FLOWSPEC,
        groups: GROUPS, route: ROUTE, binWord: 'totes', advanced: advanced,
    });
    const adv = M.advancedFor(s, 'PLN_01');
    assert.strictEqual(adv.strict_pack, true, 'the sheet opened with the cap off');
    const after = M.reduce(s, { type: 'setAdvanced', node: 'PLN_01', advanced: adv });
    const one = M.toCells(after).find(c => c.core_node_name === 'PLN_01');
    assert.strictEqual(one.advanced.strict_pack, true, 'the Apply sent the cap off');
    // The sheet draws the control where flowspec offers it, a produce
    // position, and a role change to consume clears it (Forbidden there).
    const produce = M.reduce(after, { type: 'setRole', node: 'PLN_01', role: 'produce' });
    assert.strictEqual(M.advancedShows(produce, 'PLN_01', 'strict_pack'), true, 'not drawn on a produce position');
    const consume = M.reduce(produce, { type: 'setRole', node: 'PLN_01', role: 'consume' });
    assert.strictEqual(M.advancedShows(consume, 'PLN_01', 'strict_pack'), false, 'drawn on a consume position');
    assert.strictEqual(M.toCells(consume).find(c => c.core_node_name === 'PLN_01').advanced.strict_pack, false,
        'a consume position kept the cap');
});

test('a strict claim\'s finished-goods fields through opening the sheet and an Apply', () => {
    // A strict produce claim's three finished-goods fields: strict_pack and the
    // tolerance in the Advanced block, partial_destination on the cell. The
    // sheet opens on ADVANCED_DEFAULTS merged key by key, so a key the
    // defaults do not name is dropped on open and an Apply sends the block
    // without it. Pinned before the tolerance existed, when it was dropped;
    // ADVANCED_DEFAULTS names it now, so all three survive.
    const f = FIXTURES.styles['7'];
    const advanced = Object.assign({}, f.advanced);
    advanced.PLN_01 = Object.assign({}, advanced.PLN_01, { strict_pack: true, pack_tolerance_pct: 5 });
    const claims = f.claims.map(c => c.core_node_name === 'PLN_01'
        ? Object.assign({}, c, { role: 'produce', partial_destination: 'SYN-PARTIALS' }) : c);
    const s = M.init({
        styleId: 7, styleName: f.name, positions: POSITIONS, routing: ROUTING,
        claims: claims, parts: f.parts, lastRun: f.last_run || null, flowspec: FLOWSPEC,
        groups: GROUPS, route: ROUTE, binWord: 'totes', advanced: advanced,
    });
    const adv = M.advancedFor(s, 'PLN_01');
    assert.strictEqual(adv.strict_pack, true, 'the sheet opened with strict pack off');
    assert.strictEqual(adv.pack_tolerance_pct, 5, 'the sheet opened with the tolerance dropped');
    const after = M.reduce(s, { type: 'setAdvanced', node: 'PLN_01', advanced: adv });
    const one = M.toCells(after).find(c => c.core_node_name === 'PLN_01');
    assert.strictEqual(one.advanced.strict_pack, true, 'the Apply sent strict pack off');
    assert.strictEqual(one.advanced.pack_tolerance_pct, 5, 'the Apply sent the tolerance off');
    assert.strictEqual(one.partial_destination, 'SYN-PARTIALS', 'the Apply lost the partial home');
});

test('Apply with null puts the position back on the carry-through', () => {
    const s = initStyle(7);
    const set = M.reduce(s, { type: 'setAdvanced', node: 'PLN_01', advanced: { reorder_point: 12 } });
    const cleared = M.reduce(set, { type: 'setAdvanced', node: 'PLN_01', advanced: null });
    assert.ok(!('advanced' in M.toCells(cleared).find(c => c.core_node_name === 'PLN_01')));
});

test('changing mode clears a Forbidden advanced field and leaves an Unused one alone', () => {
    const s = initStyle(7);
    // refill_by is press-index's alone; lineside_soft_threshold is
    // Unused on produce, not Forbidden, and flowspec.go says why that matters.
    const adv = Object.assign(M.advancedFor(s, 'PLN_01'), { refill_by: 'index_robot', lineside_soft_threshold: 7 });
    let after = M.reduce(s, { type: 'setAdvanced', node: 'PLN_01', advanced: adv });
    assert.strictEqual(M.advancedFor(after, 'PLN_01').refill_by, 'index_robot');

    after = M.reduce(after, { type: 'setMode', node: 'PLN_01', mode: 'sequential' });
    const now = M.advancedFor(after, 'PLN_01');
    assert.strictEqual(now.refill_by, 'clearing_robot', 'a Forbidden field survived the mode change');
    assert.strictEqual(now.lineside_soft_threshold, 7, 'an Unused field was wiped by a UI decision');
});

test('the modal draws a field only when flowspec neither forbids it nor ignores it', () => {
    const s = initStyle(7);   // PLN_01 is two_robot_press_index / produce
    assert.strictEqual(M.advancedShows(s, 'PLN_01', 'refill_by'), true);
    assert.strictEqual(M.advancedShows(s, 'PLN_01', 'lineside_soft_threshold'), false, 'produce has no lineside cap');
    assert.strictEqual(M.advancedShows(s, 'PLN_01', 'auto_push'), false, 'auto_push is the unloader s');

    const seq = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'sequential' });
    assert.strictEqual(M.advancedShows(seq, 'PLN_01', 'refill_by'), false);
    assert.strictEqual(M.advancedShows(seq, 'PLN_01', 'lineside_soft_threshold'), false);
});

test('"N set" counts what ClaimHas counts, and nothing flowspec hides', () => {
    const s = initStyle(7);
    const base = advancedDefaults();
    assert.deepStrictEqual(M.advancedSet(s, 'PLN_01', base), []);

    // replace is the absence of an opinion; the other two are opinions.
    assert.deepStrictEqual(
        M.advancedSet(s, 'PLN_01', Object.assign({}, base, { changeover_carryover_disposition: 'replace' })), []);
    assert.deepStrictEqual(
        M.advancedSet(s, 'PLN_01', Object.assign({}, base, { changeover_carryover_disposition: 'keep_lineside' })),
        ['changeover_carryover_disposition']);

    // A reorder point is set when it is a number other than 0.
    assert.deepStrictEqual(
        M.advancedSet(s, 'PLN_01', Object.assign({}, base, { reorder_point: 40 })), ['reorder_point']);

    // A value in a field this choreography hides does not put a badge on the row.
    assert.deepStrictEqual(
        M.advancedSet(s, 'PLN_01', Object.assign({}, base, { auto_push: true })), []);
    assert.deepStrictEqual(
        M.advancedSet(s, 'PLN_01', Object.assign({}, base, { allowed_payload_codes: ['PIA27'] })),
        ['allowed_payload_codes']);
});

test('Advanced never mutates the state it is given', () => {
    const s = initStyle(7);
    const before = JSON.stringify(s);
    M.reduce(s, { type: 'setAdvanced', node: 'PLN_01', advanced: { reorder_point: 12 } });
    M.advancedFor(s, 'PLN_01').reorder_point = 999;
    M.advancedSet(s, 'PLN_01');
    assert.strictEqual(JSON.stringify(s), before);
});

// ═══ 8. presets (U10) ════════════════════════════════════════════════════════
//
// A PRESET IS A SHAPE, NEVER A PART (SYNTH R-L1). Both surfaces apply one
// through this reducer and no other path, so these are the pins for both: the
// HMI's strip card and the desktop's apply modal are the same action.

// presetFromStyle builds what a preset carries — the cells of a flow with the
// payload stripped, keyed by position, exactly as the server sends them
// (ComposerPreset.Cells / PresetRow.Shape).
function presetFromStyle(styleId) {
    const cells = {};
    for (const c of FIXTURES.styles[String(styleId)].claims) {
        cells[c.core_node_name] = {
            mode: c.swap_mode, source: c.inbound_source || '', dest: c.outbound_destination || '',
            staging: c.inbound_staging || '', parkOld: c.outbound_staging || '',
            paired: c.paired_core_node || '',
            evacNodes: (c.changeover_evac_nodes || []).slice(),
            keyRoute: (c.key_route || []).slice(),
        };
    }
    return { key: '1', name: 'Two up, index', version: 1, cells: cells };
}

// THE CASE THIS PIN EXISTS FOR: re-applying a preset to a style that drifted
// from it. Same positions, a corrected shape — and the parts must not move,
// because the preset has no opinion about them. Before U10 every one of them
// was wiped, silently, with no undo.
test('applyPreset keeps the parts the operator placed — a preset carries no part', () => {
    const s = initStyle(11);
    const before = {};
    for (const n of Object.keys(s.cells)) if (s.cells[n].part) before[n] = s.cells[n].part;
    assert.ok(Object.keys(before).length > 0, 'fixture has no placed part — the pin would prove nothing');

    // Style 11's own shape, with one field changed: what a drifted member
    // looks like when the engineer re-applies the preset it came from.
    const preset = presetFromStyle(11);
    const first = Object.keys(preset.cells)[0];
    preset.cells[first] = Object.assign({}, preset.cells[first], { dest: 'Supermarket Area' });

    const after = M.reduce(s, { type: 'applyPreset', preset: preset });
    const kept = {};
    for (const n of Object.keys(after.cells)) if (after.cells[n].part) kept[n] = after.cells[n].part;
    assert.deepStrictEqual(kept, before);
    assert.strictEqual(after.cells[first].dest, 'Supermarket Area', 'the shape did not land');
});

test('applyPreset drops none of the shape it was given', () => {
    const s = initStyle(11);
    const preset = presetFromStyle(7);
    const after = M.reduce(s, { type: 'applyPreset', preset: preset });
    for (const n of Object.keys(preset.cells)) {
        const want = preset.cells[n], got = after.cells[n];
        assert.ok(got && got.on, n + ' is not on after the apply');
        for (const k of ['mode', 'source', 'dest', 'staging', 'parkOld', 'paired']) {
            assert.strictEqual(got[k], want[k], n + ' · ' + k);
        }
    }
});

test('a position the preset does not name is cleared, not left on the old flow', () => {
    const s = initStyle(11);
    const preset = presetFromStyle(7);
    const after = M.reduce(s, { type: 'applyPreset', preset: preset });
    for (const n of Object.keys(after.cells)) {
        if (preset.cells[n]) continue;
        assert.strictEqual(after.cells[n].on, false, n + ' survived an apply that never named it');
        assert.strictEqual(after.cells[n].mode, null, n + ' kept its mode');
        // AND IT RELEASES ITS PART. The strip reads "placed" off any cell
        // carrying the part, off ones included (composer-render.js:382), so a
        // part left on a dropped position would show as placed while being
        // nowhere in the flow. Released, it goes amber and says so.
        assert.strictEqual(after.cells[n].part, null,
            n + ' kept a part on a position the new shape dropped — the strip will call it placed');
    }
});

test('a part whose position the new shape drops becomes unplaced, not silently placed', () => {
    const s = initStyle(11);
    // A shape that names ONE of style 11 s positions: every part on the others
    // has to come loose.
    const full = presetFromStyle(11);
    const one = Object.keys(full.cells)[0];
    const preset = { key: '9', name: 'One position', version: 1, cells: { [one]: full.cells[one] } };

    const partsBefore = (s.parts || []).filter(p => Object.keys(s.cells).some(n => s.cells[n].part === p));
    const after = M.reduce(s, { type: 'applyPreset', preset: preset });
    const partsAfter = (after.parts || []).filter(p => Object.keys(after.cells).some(n => after.cells[n].part === p));
    assert.ok(partsBefore.length > partsAfter.length,
        'a shape that dropped positions left every part reading as placed');
    // The palette itself is untouched: a part does not leave the style because
    // its position left the flow.
    assert.deepStrictEqual(after.parts, s.parts);
});

// AN APPLY THAT SKIPPED PREVIEW CANNOT EXIST. There is no path from the model
// to a save without a preview: applyPreset marks the draft stale, and the bar's
// button is the only save control either surface draws.
test('applyPreset leaves the bar asking for a preview, never offering a save', () => {
    let s = initStyle(7);
    s = M.applyPreview(s, { fingerprint: 'abc', order_count: 4, findings: [] });
    assert.strictEqual(M.bar(s).button.enabled, true, 'a previewed flow should be savable');

    s = M.reduce(s, { type: 'applyPreset', preset: presetFromStyle(7) });
    assert.strictEqual(s.previewStale, true);
    assert.strictEqual(M.bar(s).button.enabled, false,
        'the bar offered a save on a draft whose preview predates the apply');
});

// ONE MODEL, TWO SURFACES (SPEC §0.1). The station inits with a station's
// options and the desktop with the page's; the cells an apply produces are the
// flow, and the flow cannot depend on which screen is looking at it.
test('toCells after an apply is the same on the desktop as on the station', () => {
    const preset = presetFromStyle(7);
    const station = M.reduce(initStyle(11), { type: 'applyPreset', preset: preset });
    // The desktop's init differs only in what it knows about the press — no
    // bin word, the process s claims for the role read, no last run.
    const f = FIXTURES.styles['11'];
    const desktop = M.reduce(M.init({
        styleId: 11, styleName: f.name, positions: POSITIONS, routing: ROUTING,
        claims: f.claims, parts: f.parts, flowspec: FLOWSPEC, groups: GROUPS,
        processClaims: f.claims, advanced: f.advanced || {},
    }), { type: 'applyPreset', preset: preset });
    assert.deepStrictEqual(M.toCells(desktop), M.toCells(station));
});

// ═══ 9. the ORDERS sentences (U10 P1) ════════════════════════════════════════
//
// EXACT STRINGS, against the REAL planner's actions. The fixture's `actions`
// are the preview response for each style's own flow, generated by
// engine.PreviewFlow in the Go harness — so these assertions are what an
// operator reads at the press, not what a test author thought the planner
// would say.

// sentence is one order as a single line, robot included.
function sentence(o) {
    return 'Robot ' + o.robot + ' · ' + M.orderTrip(o);
}

function previewed(styleId) {
    const s = initStyle(styleId);
    return M.applyPreview(s, {
        fingerprint: 'fp',
        order_count: (FIXTURES.styles[String(styleId)].actions || []).length,
        actions: FIXTURES.styles[String(styleId)].actions || [],
        findings: [],
    });
}

test('the press index reads as four orders: two for Robot 1, two for Robot 2', () => {
    const s = previewed(7);
    const got = M.orderSentences(s).map(sentence);
    assert.deepStrictEqual(got, [
        'Robot 1 · PLN_02 → PLN_01',
        'Robot 2 · PLN_01 → PLN_02',
        'Robot 1 · PLN_05 → PLN_04',
        'Robot 2 · PLN_04 → PLN_05',
    ]);
    // THE PRESS'S OWN INDEX GETS NO ROW (ruled R2 on 09-12). Two positions,
    // four orders: the rows come from the planner's supply and evac orders and
    // from nothing else, so there is no row for a move no robot drives.
    const robots = got.map(x => x.slice(0, 7));
    assert.strictEqual(robots.filter(r => r === 'Robot 1').length, 2);
    assert.strictEqual(robots.filter(r => r === 'Robot 2').length, 2);
    for (const line of got) {
        assert.ok(!/index|press/i.test(line), 'a row mentions the press: ' + line);
    }
});

test('the two-robot swap names the supermarket at both ends, and the part on the way in', () => {
    const s = previewed(11);
    const got = M.orderSentences(s).map(sentence);
    assert.deepStrictEqual(got, [
        'Robot 2 · PLN_01 → Supermarket Area',
        'Robot 1 · Supermarket Empty Totes → PLN_03 · SYN-A-P010',
        'Robot 2 · PLN_04 → Supermarket Area',
        'Robot 1 · Supermarket Empty Totes → PLN_06 · SYN-A-P011',
        'Robot 2 · PLN_02 → Supermarket Area',
        'Robot 2 · PLN_05 → Supermarket Area',
    ]);
});

// `Robot N · from → to`, and `· what` only when there is something to name.
// A supply trip names the PART it carries; an evacuation takes out whatever is
// in there and stops (owner ruling R2, 2026-09-12 — the bin word it used to
// end on is gone from every surface).
test('every sentence is Robot N · from → to, and a part only when there is one', () => {
    for (const id of [7, 11]) {
        for (const line of M.orderSentences(previewed(id)).map(sentence)) {
            assert.ok(/^Robot [12] · [^→]+ → [^·]+( · .+)?$/.test(line), id + ': ' + line);
        }
    }
    // Robot 2's rows never carry one, and Robot 1's carry one when the spec
    // named a payload: the shape is not "sometimes there is a third field",
    // it is "the part, when a part is what is moving".
    for (const o of M.orderSentences(previewed(11))) {
        if (o.robot === 2 && o.what !== '') {
            assert.fail('an evacuation named what it carries: ' + sentence(o));
        }
    }
});

// REMOVED WITH THE WORD: `the bin word is the style s, singular, because an
// order moves one bin` pinned M.oneBinWord — that dropping a trailing s over
// a two-word vocabulary is exact rather than a guess at English. Owner ruling
// R2 took the word off every surface, so there is no singular to get right.

test('a leg with only one end is left out rather than half-printed', () => {
    let s = initStyle(7);
    s = M.applyPreview(s, {
        fingerprint: 'fp', order_count: 2, findings: [],
        actions: [
            { core_node_name: 'PLN_01', supply_order: { kind: 'complex', to: 'PLN_01' } },
            { core_node_name: 'PLN_04', supply_order: { kind: 'complex', from: 'PLN_05', to: 'PLN_04' } },
        ],
    });
    const got = M.orderSentences(s).map(sentence);
    assert.deepStrictEqual(got, ['Robot 1 · PLN_05 → PLN_04']);
});

// A TOOL CHANGE'S HELD LEG (owner, sixth answers, 2026-11-28, item 7). The
// preview's hold (changeover.PreviewSpec.Hold) says where the new bin waits
// until Tooling done, where it comes from and where the old bin went first:
// the one order is two rows for its one robot, the old bin off and the new one
// on, each carrying the hold; a bin that steps out and back is one row through
// its staging. Never a trip from a position to itself.
test('a tool change\'s held leg reads where the old bin goes, where the new one comes from, and where it waits', () => {
    let s = initStyle(7);
    s = M.applyPreview(s, {
        fingerprint: 'fp', order_count: 4, findings: [],
        actions: [
            { core_node_name: 'PLN_01', supply_order: { kind: 'complex', from: 'PLN_01', to: 'PLN_01',
                hold: { at: 'SLN_01', from: 'SMN_01', cleared_to: 'OUT_01' } } },
            { core_node_name: 'PLN_02', supply_order: { kind: 'complex', from: 'PLN_02', to: 'PLN_02',
                hold: { at: 'SMN_01', at_source: true, from: 'SMN_01', cleared_to: 'OUT_01' } } },
            { core_node_name: 'PLN_04', supply_order: { kind: 'complex', from: 'PLN_04', to: 'PLN_04',
                hold: { at: 'SLN_04', from: 'PLN_04' } } },
            { core_node_name: 'PLN_05', supply_order: { kind: 'complex', from: 'SMN_01', to: 'PLN_05' },
                evac_order: { kind: 'complex', from: 'PLN_05', to: 'OUT_01' } },
        ],
    });
    const rows = M.orderSentences(s);
    assert.deepStrictEqual(rows.map(sentence), [
        'Robot 1 · PLN_01 → OUT_01',
        'Robot 1 · SMN_01 → PLN_01',
        'Robot 1 · PLN_02 → OUT_01',
        'Robot 1 · SMN_01 → PLN_02',
        'Robot 1 · PLN_04 → SLN_04 → PLN_04',
        'Robot 1 · SMN_01 → PLN_05',
        'Robot 2 · PLN_05 → OUT_01',
    ]);
    const held = o => o.role + (o.hold ? ' at ' + o.hold.at + (o.hold.atSource ? ' (its source)' : '') : '') +
        (o.held ? ', held' : '');
    assert.deepStrictEqual(rows.map(held), [
        'evac, held', 'supply at SLN_01, held',
        'evac, held', 'supply at SMN_01 (its source), held',
        'back at SLN_04, held',
        'supply', 'evac',
    ]);
});

test('no preview means no sentences, and it does not throw', () => {
    assert.deepStrictEqual(M.orderSentences(initStyle(7)), []);
});


// ═══ robot drives via ════════════════════════════════════════════════════════

// THE KEY-ROUTE WALK, which only the desktop's picker asks: the LM points
// along a position's supply path, over the route model the page hands init
// (shared/scene-net.js sceneRoute, lead decision D9). It was the station's,
// inside composer-render.js; the desktop had a second picker that filtered the
// routing set for `role === 'waypoint'` — a role the schema forbids on purpose
// — so it offered nothing and the desktop's key-route authoring was inert.
// These pin what it offers.

test('via: the LM points along the short supply path, in order', () => {
    const s = initStyle(7);
    assert.deepStrictEqual(M.viaWaypoints(s, 'PLN_01'), ['LM10', 'LM11', 'LM12']);
});

test('via: the detour is not offered — the walk is shortest-path', () => {
    const s = initStyle(7);
    assert.ok(!M.viaWaypoints(s, 'PLN_01').includes('LM90'),
        'LM90 is on a route four times longer than the one through LM10');
});

test('via: the route model rides through reduce and a preview, by reference', () => {
    const s = M.applyPreview(M.reduce(initStyle(7), { type: 'select', node: 'PLN_01' }), {});
    assert.strictEqual(s.route, ROUTE);
    assert.deepStrictEqual(M.viaWaypoints(s, 'PLN_01'), ['LM10', 'LM11', 'LM12']);
});

// A waypoint the vendor map does not have is a route the robot cannot drive,
// so nothing that is not a point of the scene may be offered.
test('via: every offered point is a point of the scene', () => {
    const s = initStyle(7);
    const known = new Set();
    for (const e of SCENE.edges) { known.add(e.from); known.add(e.to); }
    for (const w of M.viaWaypoints(s, 'PLN_01')) {
        assert.ok(known.has(w), w + ' is not a point on the map');
    }
});

test('via: no route model, no waypoints — the row offers "shortest way" alone', () => {
    const bare = M.init({ styleId: 7, positions: POSITIONS, routing: ROUTING, claims: [], groups: GROUPS });
    assert.deepStrictEqual(M.viaWaypoints(bare, 'PLN_01'), []);
});

// At most four, evenly spaced (SPEC S5). A press whose supply path crosses
// twenty LM points must not put twenty chips in a popover on a touch screen.
test('via: at most four, evenly spaced', () => {
    const long = { points: { SMN_05: { x: 0, y: 0 }, PLN_02: { x: 21, y: 0 } }, edges: [{ from: 'SMN_05', to: 'LM00' }] };
    for (let i = 0; i < 20; i++) long.points['LM' + String(i).padStart(2, '0')] = { x: i + 1, y: 0 };
    for (let i = 0; i < 19; i++) long.edges.push({ from: 'LM' + String(i).padStart(2, '0'), to: 'LM' + String(i + 1).padStart(2, '0') });
    long.edges.push({ from: 'LM19', to: 'PLN_02' });
    const s = M.init({
        styleId: 7, positions: POSITIONS, routing: ROUTING, groups: GROUPS, route: routeOver(long),
        claims: FIXTURES.styles['7'].claims, flowspec: FLOWSPEC,
    });
    const got = M.viaWaypoints(s, 'PLN_01');
    assert.strictEqual(got.length, 4, 'got ' + got.join(', '));
    assert.deepStrictEqual(got, ['LM00', 'LM05', 'LM10', 'LM15']);
});

// THE WALK ON THE SHARED ROUTE SCENE (shared/testdata/js/route-scene.json), the
// scene Core's map and the shared route model are pinned on too. Three ways run
// from SMN_05 to PLN_02: A straight and two-way (20 m), C straight and stored ONE
// WAY toward SMN_05 (16.47 m), B two cubic hops (16 m of chord, 21.6 m of arc).
// The map is the Edge's shape, no length on an edge (the `len` chord left the
// wire on 2026-11-14, owner F3); the route model weighs B by its arc and keeps C
// to its stored direction, so the way is A.
//
// FLIPPED ON PURPOSE (lead decision D9, 2026-11-14): this walk used to add every
// row both ways and weigh `len`, and offered LM921 (B, by its chord) and, with
// B gone, LM931 and LM932 (C, driven backwards). U1 pinned those answers and
// predicted these.
function routeSceneMap(drop) {
    const scene = JSON.parse(fs.readFileSync(
        path.join(SRC_DIR, '..', '..', '..', '..', 'shared', 'testdata', 'js', 'route-scene.json'), 'utf8'));
    const m = { revision: 'synthetic', points: {}, edges: [] };
    for (const p of scene.points) m.points[p.name] = { class: p.class, x: p.x, y: p.y };
    for (const e of scene.segments) {
        if (drop && drop(e)) continue;
        const edge = { from: e.from, to: e.to };
        if (e.h) edge.h = e.h.slice();
        m.edges.push(edge);
    }
    return m;
}
function routeSceneState(map, groups) {
    return M.init({
        styleId: 7, positions: POSITIONS, routing: ROUTING, groups: groups || GROUPS, route: routeOver(map),
        claims: FIXTURES.styles['7'].claims, flowspec: FLOWSPEC,
    });
}

test('via (route scene): arcs, not chords, and only the stored way — A, LM911 and LM912', () => {
    assert.deepStrictEqual(M.viaWaypoints(routeSceneState(routeSceneMap()), 'PLN_01'), ['LM911', 'LM912']);
});

test('via (route scene, no B): C is one-way toward SMN_05, so not C backwards — A, LM911 and LM912', () => {
    const noB = routeSceneMap(e => !!e.h);
    assert.deepStrictEqual(M.viaWaypoints(routeSceneState(noB), 'PLN_01'), ['LM911', 'LM912']);
});

// A SOURCE MEMBER OFF THE NETWORK IS WALKED FROM ITS NEAREST VERTEX (D9's ends:
// a name that is no vertex snaps by place to the nearest vertex a row leaves).
// The old walk offered nothing for one: it started only at a name an edge
// named. BAY_9 is half a metre from SMN_05 and on no row.
test('via (route scene): a source member on no row starts at its nearest vertex with a way out', () => {
    const map = routeSceneMap();
    map.points.BAY_9 = { class: 'GeneralLocation', x: -0.5, y: 0 };
    const groups = Object.assign({}, GROUPS, { 'Supermarket Empty Totes': ['BAY_9'] });
    assert.deepStrictEqual(M.viaWaypoints(routeSceneState(map, groups), 'PLN_01'), ['LM911', 'LM912']);
});

// ═══ one definition of "a part needs a position" ═════════════════════════════

// THE MODEL'S ANSWER MUST BE THE SERVER'S. The operator sees this finding
// without a round trip, which is the whole reason the model computes it — and
// two implementations of one rule is two rules. They had already drifted: the
// model counted a part sitting on a switched-OFF cell as placed, while the
// server reads the DRAFT and a cell with no choreography is not in it, so the
// bar said the flow was ready and the preview came back with a finding under
// it.
//
// A 1-ROBOT SWAP'S STAGINGS ARE REFUSED IN THE SAVE'S WORDS (brief M answer
// 2). The model raises the pair's refusal before the save does, and on a
// recipe draft that is never previewed, and drops the server's copy of it as
// one problem; so its field and sentence are the save's own. The expectation
// is generated: composer_model_characterization_test.go asks
// domain.SingleRobotStagingRefusal for each shape of the pair. With both
// stagings set and a source, or one set beside one blank, or neither (No
// staging) with and without a source or beside a kept spot.
test('the pair\'s refusals are the save\'s: field and words, for each shape of a 1-Robot Swap\'s two stagings', () => {
    const cases = FIXTURES.pair_refusals || [];
    assert.ok(cases.length >= 6, 'the fixture carries ' + cases.length + ' of the pair\'s shapes');
    assert.ok(cases.some(p => p.message) && cases.some(p => !p.message), 'the fixture has refused shapes and saved ones');
    for (const p of cases) {
        const c = { mode: 'single_robot', staging: p.staging, parkOld: p.park_old, source: p.source };
        const got = M.pairRefusal(c, p.spot);
        const want = p.message ? { field: p.field, message: p.message } : null;
        assert.deepStrictEqual(got, want, 'the pair ' + JSON.stringify(p) + ': the model says ' + JSON.stringify(got));
        // And the finding the bar counts is that one, on the position.
        let s = initStyle(7);
        s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'single_robot' });
        s = M.reduce(s, { type: 'setStaging', node: 'PLN_01', staging: p.staging });
        s = M.reduce(s, { type: 'setParkOld', node: 'PLN_01', staging: p.park_old });
        s = M.reduce(s, { type: 'setSource', node: 'PLN_01', source: p.source });
        s = M.reduce(s, { type: 'setAdvanced', node: 'PLN_01', advanced: Object.assign(M.advancedFor(s, 'PLN_01'), { keep_staged_node: p.spot }) });
        const f = M.findings(s).find(x => x.node === 'PLN_01' && x.message === p.message);
        assert.ok(!p.message || (f && f.local && f.field === p.field && f.severity !== 'warning'),
            'the pair ' + JSON.stringify(p) + ' is not a local finding on PLN_01: ' + JSON.stringify(M.findings(s).filter(x => x.node === 'PLN_01')));
    }
});

// The expectation is generated: composer_model_characterization_test.go runs
// domain.ValidateFlowPartsPlaced over the real Hopkinsville rows for the draft
// that drops the style's first position, and puts its sentences in the
// fixture. Nothing here describes the rule twice.
for (const id of ['7', '11']) {
    test('unplaced parts (style ' + id + ') match the server, dropping the first position', () => {
        const f = FIXTURES.styles[id];
        const first = f.claims[0].core_node_name;
        let s = initStyle(Number(id));
        s = M.reduce(s, { type: 'removePosition', node: first });
        const local = M.findings(s).filter(x => x.field === 'unplaced_part');

        const want = f.unplaced_dropping_first || [];
        if (!want.length) {
            assert.strictEqual(local.length, 0,
                'the server found nothing unplaced and the model found ' + JSON.stringify(local.map(x => x.parts)));
            return;
        }
        assert.strictEqual(local.length, 1, 'one finding for all loose parts, with no node');
        // The server's sentence names the parts after a colon; the model keeps
        // them as a list. Compare the SETS, not the prose: the two surfaces
        // word this for different screens and always have.
        const serverParts = want[0].split(': ')[1].split(', ').sort();
        assert.deepStrictEqual(local[0].parts.slice().sort(), serverParts,
            'the server says ' + JSON.stringify(serverParts) + ' and the model says ' +
            JSON.stringify(local[0].parts));
    });
}

// ═══ 9. a role with nothing to offer (Amendment A) ═══════════════════════════
//
// NEVER A HEADING OVER NOTHING. The composer offers a process only its routing
// set, so a role with no enabled rows draws its heading and no chips — and an
// engineer at Hopkinsville read four of those as the derivation being broken.
// It was not: the set was empty, and the card said nothing, which from where
// they stood is the same thing.
//
// THE SENTENCE IS PINNED HERE because both surfaces render it: the station's
// cell card and the desktop's Flows pickers. One voice, one place.

// A model with no routing at all, and a count of rows that exist switched off.
function initWithRouting(routing, off) {
    return M.init({
        styleId: 7, positions: POSITIONS, routing: routing, routingOff: off,
        claims: [], parts: [], flowspec: FLOWSPEC, groups: GROUPS, route: ROUTE,
    });
}

test('a role with options gets no sentence, whatever is switched off', () => {
    const s = initWithRouting(ROUTING, { source: ['SMN_015', 'SMN_016'] });
    assert.strictEqual(M.routingNote(s, 'inbound_source', 3), '',
        'a row with chips in it must not also carry a sentence about being empty');
});

test('an empty role with nothing switched off says the set is empty', () => {
    const s = initWithRouting([], {});
    const note = M.routingNote(s, 'inbound_staging', 0);
    assert.ok(/no staging nodes/i.test(note), 'names the role: ' + note);
    assert.ok(/Settings/.test(note), 'names where to go: ' + note);
});

// THE TWO EMPTIES ARE TWO DIFFERENT NEXT ACTIONS, which is the whole reason
// the view carries a count of the rows it filtered out. A role whose names
// were found from the flows and never adopted needs a SWITCH, not new names,
// and that is invisible from the card without the count.
test('an empty role with rows switched off says how many, and to turn them on', () => {
    const s = initWithRouting([], { staging: ['SLN_09', 'SLN_010'] });
    const note = M.routingNote(s, 'outbound_staging', 0);
    assert.ok(/2 staging nodes/.test(note), 'says how many: ' + note);
    assert.ok(/switched off/.test(note), 'says what is wrong with them: ' + note);
    assert.ok(/Turn them on/.test(note), 'says the action: ' + note);
});

// A COUNT IS NOT CHECKABLE. Hopkinsville's 4x2 said "7 staging nodes ...
// switched off" while the engineer was looking at supermarket slots, and the
// card gave them no way to see that the seven were SLN lanes and that the SMNs
// in front of them were the source and destination rows — a different seven.
test('the sentence names the nodes, and counts the ones it does not name', () => {
    const s = initWithRouting([], {
        staging: ['SLN_09', 'SLN_010', 'SLN_011', 'SLN_012', 'SLN_013', 'SLN-14', 'SLN-015'],
    });
    const note = M.routingNote(s, 'inbound_staging', 0);
    assert.ok(/SLN_09, SLN_010, SLN_011/.test(note), 'names the first few: ' + note);
    assert.ok(/and 4 more/.test(note), 'counts the rest rather than listing seven: ' + note);
    assert.ok(!/SLN_013/.test(note), 'does not spell out all seven on one card line: ' + note);
});

test('a role with no more names than it spells out counts none extra', () => {
    const s = initWithRouting([], { destination: ['Supermarket Area'] });
    const note = M.routingNote(s, 'outbound_destination', 0);
    assert.ok(/Supermarket Area/.test(note), 'names it: ' + note);
    assert.ok(!/ more/.test(note), 'a fully-named list must not say "and 0 more": ' + note);
});

test('one switched-off row is singular, and so is what to do about it', () => {
    const s = initWithRouting([], { source: ['Supermarket Empty Totes'] });
    const note = M.routingNote(s, 'inbound_source', 0);
    assert.ok(/1 inbound source node /.test(note), 'a count of one must not say "nodes": ' + note);
    assert.ok(/Turn it on/.test(note), '"turn them on" over a count of one reads as a second thing: ' + note);
});

// ═══ 9b. paired_core_node — the one empty that is not a routing empty ════════
//
// THIS BLOCK USED TO PIN THE SILENCE. It read
// `routingNote(s, 'paired_core_node', 0) === ''`, on Amendment A's reasoning
// that a field whose options are the press's OWN POSITIONS must not borrow the
// routing sentence — "add them in Settings › Routing" cannot add a press
// position. That half still holds and is still pinned at the bottom. The other
// half — that no sentence was therefore owed — is what changed on 2026-09-16.
//
// At Hopkinsville the 4x2's five positions are ALL kind `front`: a position
// becomes `back` only when some live claim of the process names it as a pair or
// a staging slot, and nothing on that press ever has. So the station offers a
// 2-robot index NO back position, while flowspec marks paired_core_node
// REQUIRED for that mode — the operator picked the choreography and got the
// heading of the one field blocking the save, with nothing under it, no
// sentence and no fix-it. The field has its own words now and the pin is on
// them.
const FLAT_POSITIONS = [
    { core_node_name: 'PLN_01', kind: 'front', sequence: 1 },
    { core_node_name: 'PLN_03', kind: 'front', sequence: 3 },
];

function initFlatPress(positions) {
    return M.init({
        styleId: 7, positions: positions || FLAT_POSITIONS, routing: ROUTING, routingOff: {},
        claims: [], parts: [], flowspec: FLOWSPEC, groups: GROUPS, route: ROUTE,
    });
}

// The panel's two taps: put the position in the flow, then pick how it swaps.
function pressAt(node, mode, positions) {
    let s = initFlatPress(positions);
    s = M.reduce(s, { type: 'addPosition', node: node });
    return M.reduce(s, { type: 'setMode', node: node, mode: mode });
}

test('a press with no back position says what a 2-robot index needs', () => {
    const s = pressAt('PLN_01', 'two_robot_press_index');
    const note = M.routingNote(s, 'paired_core_node', 0, 'PLN_01');
    assert.ok(/back position/.test(note), 'names what this press has none of: ' + note);
    assert.ok(note.indexOf(M.modeLabels().two_robot_press_index) >= 0,
        'names the choreography that needs one: ' + note);
    assert.ok(!/Settings/.test(note),
        'Settings › Routing cannot add a press position, so the sentence must not send anyone there: ' + note);
});

// The panel selects a position before it draws a row for it, so the note is the
// same whether or not the caller names the node — which is what lets the
// desktop's pickers go on calling routingNote with three arguments.
test('the paired sentence falls back to the selected position', () => {
    const s = pressAt('PLN_01', 'two_robot_press_index');
    assert.strictEqual(s.selected, 'PLN_01', 'addPosition selects the position it adds');
    assert.strictEqual(M.routingNote(s, 'paired_core_node', 0),
        M.routingNote(s, 'paired_core_node', 0, 'PLN_01'));
});

// TWO CHOREOGRAPHIES PAIR AND THEY PAIR WITH DIFFERENT THINGS. An index pairs
// with a BACK position; Sequential A/B flips between two positions of any kind,
// so its empty is a press with one position and its sentence says so.
test('a one-position press says what Sequential A/B needs', () => {
    const s = pressAt('PLN_01', 'sequential', [FLAT_POSITIONS[0]]);
    const note = M.routingNote(s, 'paired_core_node', 0, 'PLN_01');
    assert.ok(note.indexOf(M.modeLabels().sequential) >= 0, 'names the choreography: ' + note);
    assert.ok(/second position/.test(note), 'says what it needs: ' + note);
    assert.ok(!/back position/.test(note),
        'a back position is what the INDEX pairs with; this mode takes any: ' + note);
});

test('a paired row with options gets no sentence, like every other row', () => {
    const s = pressAt('PLN_01', 'two_robot_press_index');
    assert.strictEqual(M.routingNote(s, 'paired_core_node', 2), '',
        'a row with chips in it must not also carry a sentence about being empty');
});

// STILL NOT A ROUTING ROLE. The sentence is its own; the role table is what
// keeps "add them in Settings › Routing" off a field about press positions.
test('paired_core_node is not a routing role', () => {
    assert.strictEqual(M.routingRoleOf('paired_core_node'), '');
});

test('every routing role maps from at least one card field', () => {
    const roles = ['inbound_source', 'inbound_staging', 'outbound_staging', 'outbound_destination']
        .map(M.routingRoleOf);
    assert.deepStrictEqual([...new Set(roles)].sort(), ['destination', 'source', 'staging']);
});


// ── legs ─────────────────────────────────────────────────────────────────────
//
// THE TABLE IS TOTAL AGAINST FLOWSPEC'S Required SET. legs() is a per-mode
// table and not a derivation (flowspec has no robot and no direction, and on a
// press index `inbound_staging` is keep-staged tooling rather than a swap leg),
// so what holds the two together is this: a staging field the spec marks
// REQUIRED for a (role, mode) must produce a line when it is set. A mode that
// grows a required staging field and no leg is a bin an operator watches for
// and never sees move.
test('every REQUIRED staging field a mode has draws a leg', () => {
    for (const role of Object.keys(FLOWSPEC.steady)) {
        for (const mode of Object.keys(FLOWSPEC.steady[role])) {
            const row = FLOWSPEC.steady[role][mode];
            let s = M.init({
                styleId: 7, positions: POSITIONS, routing: ROUTING,
                claims: [], parts: [], flowspec: FLOWSPEC, groups: GROUPS, palette: [],
            });
            s = M.reduce(s, { type: 'addPosition', node: 'PLN_01', mode: mode });
            s.cells.PLN_01.role = role;
            s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: mode });
            if (row.inbound_staging !== 'forbidden') {
                s = M.reduce(s, { type: 'setStaging', node: 'PLN_01', staging: 'PLN_02' });
            }
            if (row.outbound_staging !== 'forbidden') {
                s = M.reduce(s, { type: 'setParkOld', node: 'PLN_01', staging: 'PLN_05' });
            }
            const ends = M.legs(s).filter(l => l.from === 'PLN_01' || l.to === 'PLN_01')
                .map(l => (l.from === 'PLN_01' ? l.to : l.from));
            for (const [field, value] of [['inbound_staging', 'PLN_02'], ['outbound_staging', 'PLN_05']]) {
                if (row[field] !== 'required') continue;
                assert.ok(ends.indexOf(value) >= 0,
                    role + '/' + mode + ': flowspec REQUIRES ' + field +
                    ' and the picture draws no line to it — legs() = ' + JSON.stringify(M.legs(s)));
            }
        }
    }
});

// SINGLE ROBOT HAS TWO TRIPS AND DREW NEITHER. It is the one mode with both a
// spot for the new bin and one for the old, and the card said "One robot, parks
// and swaps" over a picture with no line on it.
test('single_robot draws the trip in and the trip out, in the claim\'s own directions', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'single_robot' });
    s = M.reduce(s, { type: 'setStaging', node: 'PLN_01', staging: 'PLN_02' });
    s = M.reduce(s, { type: 'setParkOld', node: 'PLN_01', staging: 'PLN_05' });
    const mine = M.legs(s).filter(l => l.from === 'PLN_01' || l.to === 'PLN_01');
    assert.strictEqual(mine.length, 2, 'single_robot drew ' + mine.length + ' legs: ' + JSON.stringify(mine));
    const inbound = mine.find(l => l.from === 'PLN_02');
    const outbound = mine.find(l => l.to === 'PLN_05');
    assert.ok(inbound && inbound.to === 'PLN_01',
        'the inbound staging leg runs INTO the position: ' + JSON.stringify(inbound));
    assert.ok(outbound && outbound.from === 'PLN_01',
        'the outbound staging leg runs OUT of the position: ' + JSON.stringify(outbound));
    assert.ok(mine.every(l => l.robot === 1), 'one robot makes both trips');
});

// A PRESS INDEX DRAWS NO STAGING LEG, deliberately: its `inbound_staging` is
// keep-staged tooling, not a swap trip, so a line there would claim a robot
// makes a journey nobody planned.
test('a press index draws its index leg and no staging leg', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'setMode', node: 'PLN_01', mode: 'two_robot_press_index' });
    s = M.reduce(s, { type: 'setStaging', node: 'PLN_01', staging: 'PLN_05' });
    const mine = M.legs(s).filter(l => l.from === 'PLN_01' || l.to === 'PLN_01');
    assert.strictEqual(mine.length, 1);
    assert.strictEqual(mine[0].kind, 'index');
    assert.strictEqual(mine[0].robot, 2);
});


// ── a shape that does not fit this cell ──────────────────────────────────────
//
// NOT A SILENT SKIP (SYNTH §3 B4). applyPreset walks the PICTURE's cells, so a
// shape naming a position this cell does not have applied short and said
// nothing: the diff listed the positions it could see, the save wrote them, and
// the shape the engineer believed they had applied was not the one that landed.
test('a preset naming a position this cell lacks is a finding, and a line in the diff', () => {
    let s = initStyle(7);
    const shape = { cells: {
        PLN_01: { swap_mode: 'two_robot', inbound_staging: 'PLN_02' },
        PLN_99: { swap_mode: 'two_robot', inbound_staging: 'PLN_02' },
    } };

    const diff = M.shapeDiff(s, shape);
    const missing = diff.filter(d => d.node === 'PLN_99');
    assert.strictEqual(missing.length, 1, 'the diff says nothing about PLN_99: ' + JSON.stringify(diff));
    assert.ok(/skipped/.test(missing[0].label), missing[0].label);

    s = M.reduce(s, { type: 'applyPreset', preset: shape });
    const f = M.findings(s).find(x => x.field === 'preset_position_missing');
    assert.ok(f, 'applying it raised no finding: ' + JSON.stringify(M.findings(s).map(x => x.field)));
    assert.deepStrictEqual(f.parts, ['PLN_99']);
    assert.ok(f.node === '', 'the finding names no position — the missing one is not one to tap');

    // THE REST OF THE SHAPE STILL LANDED. The finding is about what was
    // dropped, not a refusal: an engineer part way through is not helped by
    // losing the half that fits.
    assert.strictEqual(s.cells.PLN_01.mode, 'two_robot');

    // AND STARTING BLANK CLEARS IT. The finding belongs to an apply, not to
    // the flow.
    s = M.reduce(s, { type: 'startBlank' });
    assert.ok(!M.findings(s).some(x => x.field === 'preset_position_missing'));
});

// A SHAPE THAT FITS RAISES NOTHING, which is the ordinary case and the one a
// finding must not appear in.
test('a preset built for this cell raises no missing-position finding', () => {
    let s = initStyle(7);
    s = M.reduce(s, { type: 'applyPreset', preset: { cells: {
        PLN_01: { swap_mode: 'two_robot', inbound_staging: 'PLN_02' },
    } } });
    assert.ok(!M.findings(s).some(x => x.field === 'preset_position_missing'));
    assert.deepStrictEqual(M.shapeDiff(s, { cells: { PLN_01: { swap_mode: 'two_robot' } } })
        .filter(d => /skipped/.test(d.label || '')), []);
});

// ── the derivable style fields ───────────────────────────────────────────────
//
// `parts` and `claim_nodes` ride the PICKER scope only — on a composer scope
// they are the same strings the cells already carry (owner, 2026-09-17:
// carrying the same data twice is not kept). styleFacts is the one derivation,
// and it has to agree with what the server's own builder sent on the picker
// scope or the same flow reads two ways depending on which screen asked.
test('styleFacts derives parts and nodes from the cells, agreeing with the server', () => {
    const f = FIXTURES.styles['7'];
    // The picker's shape: the summary, no cells. Taken from the Go fixture, so
    // `want` is what the SERVER built, not what this test thinks it should be.
    const picker = { id: 7, parts: f.parts.map((code, i) => ({
        payload_code: code, node: f.claims.find(c => c.payload_code === code).core_node_name,
    })), claim_nodes: f.claims.map(c => c.core_node_name) };
    // The composer's shape: the cells, neither summary.
    const composer = { id: 7, claims: f.claims };

    const derived = M.styleFacts(composer);
    assert.deepStrictEqual(derived.nodes, picker.claim_nodes,
        'the derived node list is not the one the picker row shows');
    assert.deepStrictEqual(derived.parts.map(p => p.payload_code),
        picker.parts.map(p => p.payload_code),
        'the derived parts are not the ones the picker row shows');
    assert.deepStrictEqual(derived.parts.map(p => p.node), picker.parts.map(p => p.node),
        'a derived part sits on a different position from the one the server named');

    // A BLOCK THAT ALREADY HAS THEM IS LEFT ALONE — the HMI merges the picker
    // block over the fetched one, so the common case is "already present".
    const kept = M.styleFacts(Object.assign({}, composer, picker));
    assert.deepStrictEqual(kept.parts, picker.parts);
    assert.deepStrictEqual(kept.nodes, picker.claim_nodes);

    // AND A STYLE WITH NEITHER CELLS NOR SUMMARY IS EMPTY, not undefined: a
    // style nobody has set up is the row this whole unit is about, and every
    // reader does `.length` on what comes back.
    const bare = M.styleFacts({ id: 9 });
    assert.deepStrictEqual(bare.parts, []);
    assert.deepStrictEqual(bare.nodes, []);
    assert.deepStrictEqual(M.styleFacts(null).parts, []);
});

// ── the picture the composer draws ───────────────────────────────────────────
//
// pictureCells is model state in the shape renderFlowPicture wants, and the
// composer's picture is the ONLY one built that way — the board's comes off the
// server's CellPicture. So a claim field the picture draws has to be carried
// here as well, and key_route was not: the route strip was drawn on the board
// and was missing from the composer and the desktop, which draw the same cell
// through this function. The shot of it is 18-route-strip-composer.png.
test('pictureCells carries the chosen key route onto the drawn claim', () => {
    let s = initStyle(7);
    const node = Object.keys(s.cells).find(n => s.cells[n].on && s.cells[n].mode);
    assert.ok(node, 'the fixture has a cell that is on');
    s = M.reduce(s, { type: 'setVia', node: node, via: ['LM_A', 'LM_B'] });

    const drawn = M.pictureCells(s, { positions: [{ core_node_name: node }] });
    const claim = drawn.positions[0].claim;
    assert.ok(claim, 'a cell that is on draws a claim');
    // THE PICTURE'S OWN FIELD NAME, which is the server's: renderFlowPicture
    // reads pos.claim.key_route whichever side built the cell, and a second
    // spelling here would draw on one surface and not the other.
    assert.deepStrictEqual(claim.key_route, ['LM_A', 'LM_B']);

    // AND NOTHING WHERE NOTHING WAS CHOSEN. "No key route" is the shortest way,
    // and the picture draws nothing extra for it.
    const cleared = M.reduce(s, { type: 'setVia', node: node, via: [] });
    const bare = M.pictureCells(cleared, { positions: [{ core_node_name: node }] });
    assert.deepStrictEqual(bare.positions[0].claim.key_route, []);
});

// THE BAND IS PLACED BY serves, AND A DRAFT WRITES ITS OWN (the lead's D15).
// The board's picture arrives with each lane's serves from Go; a draft
// replaces every position's claim with its own, so it replaces serves the
// same way — every claim that stages at the lane, inbound or outbound, never
// partner_of — and adds a lane the draft names that the base does not carry.
test('pictureCells writes each lane\'s serves from the draft\'s own claims', () => {
    const io = { inbound_source: 'Supermarket Empty Totes', outbound_destination: 'Supermarket Area' };
    const s = M.init({
        positions: [
            { core_node_name: 'ALN_01', kind: 'front', sequence: 1 },
            { core_node_name: 'ALN_02', kind: 'front', sequence: 2 },
            { core_node_name: 'ALN_03', kind: 'front', sequence: 3 },
            { core_node_name: 'ALN_04', kind: 'front', sequence: 4 },
        ],
        claims: [
            Object.assign({ core_node_name: 'ALN_01', swap_mode: 'two_robot', inbound_staging: 'SLN_01' }, io),
            Object.assign({ core_node_name: 'ALN_02', swap_mode: 'two_robot', inbound_staging: 'SLN_02' }, io),
            Object.assign({ core_node_name: 'ALN_03', swap_mode: 'single_robot', inbound_staging: 'SLN_02',
                outbound_staging: 'SLN_04' }, io),
            // A lane that is a position is a card, not a band slot: no serves.
            Object.assign({ core_node_name: 'ALN_04', swap_mode: 'two_robot', inbound_staging: 'ALN_01' }, io),
        ],
        routing: [], groups: {},
    });
    const base = {
        positions: ['ALN_01', 'ALN_02', 'ALN_03', 'ALN_04'].map((n, i) => ({ core_node_name: n, kind: 'front', sequence: i + 1 })),
        staging: [
            // the running flow's serves, which the draft replaces
            { core_node_name: 'SLN_01', partner_of: 'ALN_09', field: 'inbound_staging', serves: ['ALN_09'] },
            { core_node_name: 'SLN_02', partner_of: 'ALN_02', field: 'inbound_staging', serves: ['ALN_02'] },
            { core_node_name: 'SLN_03' },
        ],
    };
    const drawn = M.pictureCells(s, base);
    const serves = {};
    for (const st of drawn.staging) serves[st.core_node_name] = st.serves;
    assert.deepStrictEqual(serves, { SLN_01: ['ALN_01'], SLN_02: ['ALN_02', 'ALN_03'], SLN_03: [], SLN_04: ['ALN_03'] });
    assert.strictEqual(drawn.staging[0].partner_of, 'ALN_09', 'partner_of travels through untouched, and nothing reads it');
    assert.deepStrictEqual(base.staging[0].serves, ['ALN_09'], 'the base picture is not written to');
});

// ── a part taken off is named until it is put back ──────────────────────────
// The request's taken_off: what removePart took off this draft, and nothing a
// later addPart or setPart put back. A fresh init is a fresh draft.
test('takenOff names the parts taken off this draft until they are put back', () => {
    const s0 = initStyle(7);
    const part = s0.cells.PLN_01.part;
    assert.ok(part, 'setup: PLN_01 runs no part in style 7');
    assert.deepStrictEqual(M.takenOff(s0), [], 'a fresh draft names nothing taken off');
    const off = M.reduce(s0, { type: 'removePart', payloadCode: part });
    assert.deepStrictEqual(M.takenOff(off), [part]);
    assert.deepStrictEqual(M.takenOff(M.reduce(off, { type: 'removePart', payloadCode: part })), [part],
        'taken off twice is named once');
    assert.deepStrictEqual(M.takenOff(M.reduce(off, { type: 'setPart', node: 'PLN_01', payloadCode: part })), [],
        'placed again, it is on the flow again');
    assert.deepStrictEqual(M.takenOff(M.reduce(off, { type: 'addPart', payloadCode: part })), [],
        'added back, it is on the flow again');
});

// ── a recipe's spots are suggested where the cell last ran it (W2) ──────────
// The recipe names PLN_01/PLN_04; the cell has since run it on PLN_03/PLN_06.
// The card's last_moves is read as shipped: the server keeps only what the
// Spots step would accept (domain.LegalSpotMoves), so neither surface filters
// it again (TestComposerCard_APrefillOutsideTheTargetsIsDropped is the pin).
const MOVED_RECIPE = {
    id: '1', name: 'Two spot press index',
    cells: {
        PLN_01: { core_node_name: 'PLN_01', swap_mode: 'two_robot_press_index', role: 'produce', paired_core_node: 'PLN_02' },
        PLN_04: { core_node_name: 'PLN_04', swap_mode: 'two_robot_press_index', role: 'produce', paired_core_node: 'PLN_05' },
    },
    last_moves: { PLN_01: 'PLN_03', PLN_04: 'PLN_06' },
};

test('a recipe applied with its pre-fill lands on the last-used spots, pairs and all', () => {
    const moved = M.presetMoved(MOVED_RECIPE, MOVED_RECIPE.last_moves);
    const s = M.reduce(M.reduce(initStyle(7), { type: 'startBlank' }), { type: 'applyPreset', preset: moved });
    const on = Object.keys(s.cells).filter(n => s.cells[n].on).sort();
    assert.deepStrictEqual(on, ['PLN_03', 'PLN_06']);
    assert.strictEqual(s.cells.PLN_03.paired, 'PLN_02');
    assert.strictEqual(s.cells.PLN_06.paired, 'PLN_05');
    assert.strictEqual(M.presetMoved(MOVED_RECIPE, {}), MOVED_RECIPE, 'no moves: the recipe as stored');
});

// ── the Spots step on a grouped card: at and carry, looked up ────────────────
// A card shaped like the server's (domain.RecipeSpots over groups; the Go pin
// on the same shape is TestComposerCard_AGroupedCardOffersOnlyItsGroups):
// Left Hand runs on PLN_006 or PLN_010 with PLN_005 or PLN_011 on deck, and on
// PLN_013 with PLN_014 or PLN_015, so a move there carries the deck (carry);
// Right Hand on PLN_007 or PLN_012 with PLN_008. The pre-fill stands on
// PLN_010 and PLN_012.
const GROUPED_CARD = {
    id: '3', name: 'Two spot press index',
    cells: {
        PLN_006: { core_node_name: 'PLN_006', role: 'produce', swap_mode: 'two_robot_press_index', paired_core_node: 'PLN_005' },
        PLN_007: { core_node_name: 'PLN_007', role: 'produce', swap_mode: 'two_robot_press_index', paired_core_node: 'PLN_008' },
    },
    groups: [
        { of: 'PLN_006', name: 'Left Hand', spots: [
            { core_node_name: 'PLN_006', paired_core_node: ['PLN_005', 'PLN_011'] },
            { core_node_name: 'PLN_010', paired_core_node: ['PLN_005', 'PLN_011'] },
            { core_node_name: 'PLN_013', paired_core_node: ['PLN_014', 'PLN_015'] }] },
        { of: 'PLN_007', name: 'Right Hand', spots: [
            { core_node_name: 'PLN_007', paired_core_node: ['PLN_008'] },
            { core_node_name: 'PLN_012', paired_core_node: ['PLN_008'] }] },
    ],
    last_moves: { PLN_006: 'PLN_010', PLN_007: 'PLN_012' },
    slots: [{ nodes: ['PLN_006'], role: 'produce' }, { nodes: ['PLN_007'], role: 'produce' }],
    spots: [
        { node: 'PLN_006', job: 'spot', group: 'Left Hand', targets: ['PLN_006', 'PLN_010', 'PLN_013'],
            carry: { PLN_013: { PLN_005: 'PLN_014' } } },
        { node: 'PLN_007', job: 'spot', group: 'Right Hand', targets: ['PLN_007', 'PLN_012'] },
        { node: 'PLN_005', job: 'on_deck', of: 'PLN_006', group: 'Left Hand', targets: ['PLN_005', 'PLN_011'],
            at: { PLN_006: ['PLN_005', 'PLN_011'], PLN_010: ['PLN_005', 'PLN_011'], PLN_013: ['PLN_014', 'PLN_015'] } },
        { node: 'PLN_008', job: 'on_deck', of: 'PLN_007', group: 'Right Hand', targets: ['PLN_008'],
            at: { PLN_007: ['PLN_008'], PLN_012: ['PLN_008'] } },
    ],
};
const PREFILL = GROUPED_CARD.last_moves;
const ON_013 = { PLN_006: 'PLN_013', PLN_005: 'PLN_014', PLN_007: 'PLN_012' };
// keys sorted, so a pin reads the moves and not the order they were made in
const byKey = m => JSON.stringify(Object.keys(m).sort().map(k => k + '→' + m[k]));

test('a grouped deck lights its list at the stand its spot stands on now, less where it stands', () => {
    assert.deepStrictEqual(M.spotsLit(GROUPED_CARD, PREFILL, 'PLN_005'), ['PLN_011'], 'Left Hand on PLN_010');
    assert.deepStrictEqual(M.spotsLit(GROUPED_CARD, ON_013, 'PLN_005'), ['PLN_015'],
        'Left Hand on PLN_013: its list there, not the recipe\'s own');
    assert.deepStrictEqual(M.spotsLit(GROUPED_CARD, PREFILL, 'PLN_008'), [], 'Right Hand\'s only deck');
    assert.deepStrictEqual(M.spotsLit(GROUPED_CARD, PREFILL, 'PLN_006'), ['PLN_006', 'PLN_013'],
        'a spot\'s targets less where it stands, as v0');
});

test('a grouped spot moved to a target with a carry takes its deck along', () => {
    const t = M.spotsTap(GROUPED_CARD, PREFILL, 'PLN_006', 'PLN_013');
    assert.strictEqual(byKey(t.moves), byKey(ON_013));
    assert.strictEqual(t.selected, '');
});

test('a deck already on the new stand\'s list stays; one carried earlier goes back', () => {
    const on011 = { PLN_006: 'PLN_010', PLN_005: 'PLN_011', PLN_007: 'PLN_012' };
    assert.strictEqual(byKey(M.spotsTap(GROUPED_CARD, on011, 'PLN_006', 'PLN_006').moves),
        byKey({ PLN_005: 'PLN_011', PLN_007: 'PLN_012' }), 'PLN_011 is on PLN_006\'s list too: it stays');
    assert.strictEqual(byKey(M.spotsTap(GROUPED_CARD, ON_013, 'PLN_006', 'PLN_010').moves), byKey(PREFILL),
        'PLN_014 is not on PLN_010\'s list and PLN_005 is: it goes back');
    assert.strictEqual(byKey(M.spotsTap(GROUPED_CARD, ON_013, 'PLN_005', 'PLN_015').moves),
        byKey({ PLN_006: 'PLN_013', PLN_005: 'PLN_015', PLN_007: 'PLN_012' }), 'a deck moves alone');
});

test('a spot\'s chip carries the deck that followed it, and its ✕ undoes both', () => {
    assert.deepStrictEqual(M.spotsChips(GROUPED_CARD, ON_013), [
        { node: 'PLN_006', from: 'PLN_006', to: 'PLN_013', follow: ['PLN_005'] },
        { node: 'PLN_007', from: 'PLN_007', to: 'PLN_012', follow: [] },
    ]);
    const on011 = { PLN_006: 'PLN_010', PLN_005: 'PLN_011', PLN_007: 'PLN_012' };
    assert.deepStrictEqual(M.spotsChips(GROUPED_CARD, on011).map(c => c.node + ':' + c.follow.join(',')),
        ['PLN_006:', 'PLN_005:', 'PLN_007:'], 'a deck the operator moved on its spot\'s own list is a chip of its own');
    assert.strictEqual(byKey(M.spotsUnmove(GROUPED_CARD, ON_013, 'PLN_006')), byKey({ PLN_007: 'PLN_012' }));
    assert.strictEqual(byKey(M.spotsUnmove(GROUPED_CARD, on011, 'PLN_005')), byKey(PREFILL), 'a deck\'s ✕ is its own');
});

test('against where the step opened: no chip until a part moves, a chip reads from → to, and ✕ is the undo', () => {
    assert.deepStrictEqual(M.spotsChips(GROUPED_CARD, PREFILL, PREFILL), [], 'the pre-fill is not a move');
    assert.deepStrictEqual(M.spotsChips(GROUPED_CARD, ON_013, PREFILL), [
        { node: 'PLN_006', from: 'PLN_010', to: 'PLN_013', follow: ['PLN_005'] },
    ], 'one move, from where the part stood');
    assert.strictEqual(byKey(M.spotsUnmove(GROUPED_CARD, ON_013, 'PLN_006', PREFILL)), byKey(PREFILL),
        'its ✕ puts the spot and the deck that rode along back where they opened');
    const home = { PLN_007: 'PLN_012' };
    assert.deepStrictEqual(M.spotsChips(GROUPED_CARD, home, PREFILL),
        [{ node: 'PLN_006', from: 'PLN_010', to: 'PLN_006', follow: [] }], 'to the recipe\'s own spot is a move too');
    assert.strictEqual(byKey(M.spotsUnmove(GROUPED_CARD, home, 'PLN_006', PREFILL)), byKey(PREFILL));
    // A stand another place has taken since stays taken: the ✕ moves nothing.
    const card = JSON.parse(JSON.stringify(GROUPED_CARD));
    card.spots.find(s => s.node === 'PLN_007').targets.push('PLN_010');
    const taken = { PLN_006: 'PLN_013', PLN_005: 'PLN_014', PLN_007: 'PLN_010' };
    assert.strictEqual(byKey(M.spotsUnmove(card, taken, 'PLN_006', PREFILL)), byKey(taken));
});

test('an on-deck spot with nowhere to go is inert: a tap does not select it; one with somewhere to go is a place', () => {
    assert.deepStrictEqual(M.spotsInert(GROUPED_CARD, PREFILL), ['PLN_008'], 'PLN_005 may go to PLN_011; PLN_008 nowhere');
    assert.deepStrictEqual(M.spotsInert(GROUPED_CARD, ON_013), ['PLN_008'], 'at PLN_013 PLN_005 may go to PLN_015');
    const inert = M.spotsInert(GROUPED_CARD, PREFILL);
    assert.strictEqual(M.spotsTap(GROUPED_CARD, PREFILL, '', 'PLN_008', inert).selected, '', 'the inert deck');
    assert.strictEqual(M.spotsTap(GROUPED_CARD, PREFILL, '', 'PLN_005', inert).selected, 'PLN_005', 'the deck that can move');
    assert.strictEqual(M.spotsTap(GROUPED_CARD, PREFILL, 'PLN_007', 'PLN_008', inert).selected, 'PLN_007',
        'a tap on the inert deck keeps the selection');
    assert.strictEqual(M.spotsTap(GROUPED_CARD, PREFILL, '', 'PLN_008').selected, 'PLN_008',
        'with no skip (the desktop) the deck is selected as before');
});

test('spotsPicture: what is in play is full, the hands tagged on their spots, the pairing from the pre-fill', () => {
    const sorted = xs => xs.slice().sort();
    const p = M.spotsPicture(GROUPED_CARD, PREFILL, '');
    assert.deepStrictEqual(sorted(p.active), ['PLN_005', 'PLN_008', 'PLN_010', 'PLN_012']);
    assert.deepStrictEqual(p.targets, []);
    assert.deepStrictEqual(p.tags, { PLN_010: { letter: 'L', group: 1 }, PLN_012: { letter: 'R', group: 2 } });
    const pairs = q => Object.keys(q.pairs).sort().map(n => n + '<' + sorted(q.pairs[n]).join(','));
    assert.deepStrictEqual(pairs(p), ['PLN_005<PLN_006,PLN_010,PLN_013', 'PLN_008<PLN_007,PLN_012']);
    const s = M.spotsPicture(GROUPED_CARD, PREFILL, 'PLN_006');
    assert.deepStrictEqual(s.targets, ['PLN_006', 'PLN_013']);
    assert.deepStrictEqual(sorted(s.active), ['PLN_005', 'PLN_006', 'PLN_008', 'PLN_010', 'PLN_012', 'PLN_013']);
    assert.deepStrictEqual(Object.keys(s.tags).sort(), ['PLN_006', 'PLN_010', 'PLN_012', 'PLN_013']);
    const d = M.spotsPicture(GROUPED_CARD, PREFILL, 'PLN_005');
    assert.deepStrictEqual(Object.keys(d.tags).sort(), ['PLN_010', 'PLN_012'], 'a deck and its list carry no tag');
    assert.deepStrictEqual(pairs(M.spotsPicture(GROUPED_CARD, ON_013, 'PLN_006')), pairs(p),
        'the pairing is the pre-fill\'s, whatever the moves');
});

test('spotsPicture on an ungrouped card: the recipe\'s own nodes after the moves, no tags', () => {
    const card = Object.assign({}, MOVED_RECIPE, { spots: [
        { node: 'PLN_01', job: 'spot', targets: ['PLN_01', 'PLN_03'] },
        { node: 'PLN_04', job: 'spot', targets: ['PLN_04', 'PLN_06'] },
        { node: 'PLN_02', job: 'on_deck', of: 'PLN_01', targets: ['PLN_02'] },
        { node: 'PLN_05', job: 'on_deck', of: 'PLN_04', targets: ['PLN_05'] }] });
    const p = M.spotsPicture(card, card.last_moves, '');
    assert.deepStrictEqual(p.active.slice().sort(), ['PLN_02', 'PLN_03', 'PLN_05', 'PLN_06']);
    assert.deepStrictEqual(p.tags, {});
    assert.deepStrictEqual(p.pairs, { PLN_02: ['PLN_03'], PLN_05: ['PLN_06'] });
    const t = M.spotsTap(card, card.last_moves, 'PLN_01', 'PLN_01');
    assert.strictEqual(byKey(t.moves), byKey({ PLN_04: 'PLN_06' }), 'a spot moves alone, as v0');
});

// ── a position moves whole (W1) ──────────────────────────────────────────────
// Springfield Press 6, 2026-10-21: the running style had to move from
// PLN_006/007 to PLN_010/012 and the screens had no way to say it.
test('movePosition carries every field to the new node, Advanced included, and blanks the old', () => {
    const s0 = initStyle(7);
    const was = s0.cells.PLN_01;
    const adv = M.advancedFor(s0, 'PLN_01');
    const s = M.reduce(s0, { type: 'movePosition', from: 'PLN_01', to: 'PLN_03' });
    assert.deepStrictEqual(s.cells.PLN_03, Object.assign({}, was, { advanced: adv }),
        'every field moved, and the Advanced block materialised so the new node does not reset to defaults');
    assert.strictEqual(s.cells.PLN_01.on, false);
    assert.strictEqual(s.cells.PLN_01.mode, null);
    const names = M.toCells(s).map(c => c.core_node_name);
    assert.ok(names.includes('PLN_03') && !names.includes('PLN_01'), 'the flow names PLN_03 and not PLN_01: ' + names);
    assert.strictEqual(M.toCells(s).find(c => c.core_node_name === 'PLN_03').paired_core_node, 'PLN_02',
        'the pair moves with the position');
});

test('movePosition refuses a node the flow already uses, and changes nothing', () => {
    const s0 = initStyle(7);
    for (const to of ['PLN_02', 'PLN_04', 'PLN_05', 'PLN_01']) {
        const s = M.reduce(s0, { type: 'movePosition', from: 'PLN_01', to: to });
        assert.deepStrictEqual(M.toCells(s), M.toCells(s0), 'moving PLN_01 onto ' + to + ' changed the flow');
    }
});

test('positionChoices offers this station’s free positions and never another station’s node', () => {
    const positions = [
        { core_node_name: 'PLN_01', kind: 'front', sequence: 1, station_id: 5 },
        { core_node_name: 'PLN_02', kind: 'back', sequence: 2 },
        { core_node_name: 'PLN_03', kind: 'front', sequence: 3, station_id: 5 },
        { core_node_name: 'PLN_04', kind: 'front', sequence: 4, station_id: 5 },
        { core_node_name: 'PLN_05', kind: 'back', sequence: 5 },
        { core_node_name: 'PLN_06', kind: 'front', sequence: 6, station_id: 5 },
        { core_node_name: 'PLN_07', kind: 'back', sequence: 7 },
        { core_node_name: 'ULN_002', kind: 'front', sequence: 8, station_id: 9 },
    ];
    const f = FIXTURES.styles['7'];
    const s = M.init({ styleId: 7, styleName: f.name, positions: positions, routing: ROUTING, claims: f.claims,
        parts: f.parts, flowspec: FLOWSPEC, groups: GROUPS, route: ROUTE, advanced: f.advanced || {} });
    assert.deepStrictEqual(M.positionChoices(s, 'PLN_01'), ['PLN_03', 'PLN_06', 'PLN_07'],
        'own station and stationless only; not the row itself, another row, or any pair');
    const moved = M.reduce(s, { type: 'movePosition', from: 'PLN_01', to: 'ULN_002' });
    assert.deepStrictEqual(M.toCells(moved), M.toCells(s), 'a move onto another station’s node is refused');
});

// ═══ the process-setup grid (U0, 2026-11-11) ═════════════════════════════════
//
// gridLines is what --grid writes: every answer the positions table and the
// Advanced sheet take from the model, for every mode the model offers (its
// MODES keys, through modeLabels) under both roles, one line per question.
// The pins above check the grid's RULES against flowspec at a few points; this
// records the whole grid at the base tree, so the process-setup rework that
// follows shows every cell it moves as a line in a golden diff
// (testdata/process-setup/composer-model-grid.golden.txt).
//
// A FUNCTION DECLARATION, SELF-CONTAINED. --grid calls it before the rest of
// this file has run, so it may read nothing declared with const above or
// below; the declaration itself is hoisted.
//
// Synthetic press: POS_A1 is the position asked about. Three fixtures per
// column — `blank` (nothing set, two free back positions BK_1/BK_2), `no-back`
// (nothing set, a press with no back position: hasCandidate's one case) and
// `set` (every chip's field carries a value). `(off)` is a position not on the
// flow: no claim, no mode, its role from deriveRole (consume by default,
// produce when another style claims it so).
function gridLines(M, FLOWSPEC) {
    const NODE = 'POS_A1';
    const ROLES = ['consume', 'produce'];
    const MODE_KEYS = Object.keys(M.modeLabels());
    const COLUMNS = ['partner', 'staging'];
    const BACKS = [
        { core_node_name: 'POS_A1', kind: 'front', sequence: 1 },
        { core_node_name: 'BK_1', kind: 'back', sequence: 2 },
        { core_node_name: 'BK_2', kind: 'back', sequence: 3 },
    ];
    const NO_BACK = [
        { core_node_name: 'POS_A1', kind: 'front', sequence: 1 },
        { core_node_name: 'POS_A2', kind: 'front', sequence: 2 },
    ];
    const SET = { paired_core_node: 'BK_1',
        inbound_staging: 'STG_1', outbound_staging: 'STG_2' };
    // Every Advanced key with a value that is not its INSERT default.
    const ALL_SET = {
        allowed_payload_codes: ['PART-X'], reorder_point: 5,
        auto_reorder: true, lineside_soft_threshold: 3,
        auto_push: true, keep_staged_node: 'STG_1', evacuate_on_changeover: true,
        changeover_carryover_disposition: 'keep_lineside', index_robot_supplies: true,
        auto_confirm: true, curtain_required: true, strict_pack: true, pack_tolerance_pct: 5, hold_limit: 20,
        sequence: 2, refill_by: 'index_robot',
    };
    // The page asks advancedShows about one key that is not an Advanced
    // default: advShows' partial_dest (processes-desktop.js:3984).
    const PAGE_KEYS = ['partial_destination'];

    const state = (positions, claims, processClaims) => M.init({
        styleId: 1, styleName: 'GRID', positions: positions, routing: [], claims: claims,
        processClaims: processClaims || [], parts: [], flowspec: FLOWSPEC,
    });
    const claim = (mode, role, fields) => Object.assign(
        { core_node_name: NODE, role: role, swap_mode: mode, payload_code: '' }, fields || {});
    // The fixtures for one (mode, role); mode null is the (off) position.
    // A line's (mode, role) is the fixture's claim on its word only, so each
    // fixture is checked to BE that cell before anything is read off it.
    const fixtures = (mode, role) => {
        let fx;
        if (!mode) {
            const others = role === 'consume' ? [] : [{ core_node_name: NODE, role: 'produce' }];
            const off = positions => state(positions, [], others);
            fx = { blank: off(BACKS), 'no-back': off(NO_BACK), set: off(BACKS) };
        } else {
            fx = {
                blank: state(BACKS, [claim(mode, role)]),
                'no-back': state(NO_BACK, [claim(mode, role)]),
                set: state(BACKS, [claim(mode, role, SET)]),
            };
        }
        for (const v of Object.keys(fx)) {
            const c = fx[v].cells[NODE];
            if (c.role !== role || c.mode !== mode || c.on !== !!mode) {
                throw new Error('grid fixture ' + (mode || '(off)') + '/' + role + '/' + v + ' is ' +
                    JSON.stringify({ role: c.role, mode: c.mode, on: c.on }));
            }
        }
        return fx;
    };

    const advKeys = Object.keys(M.advancedFor(state(BACKS, []), NODE));
    for (const k of advKeys) {
        if (!(k in ALL_SET)) throw new Error('ADVANCED_DEFAULTS has ' + k + ' and the grid\'s ALL_SET does not: give it a set value');
    }
    const q = v => JSON.stringify(v);
    const pad = (s, n) => String(s).padEnd(n);
    const head = (fn, mode, role) => pad(fn, 14) + pad(mode || '(off)', 22) + pad(role, 8);
    const word = (mode, role, field) => {
        const row = mode && FLOWSPEC.steady[role] && FLOWSPEC.steady[role][mode];
        return row ? (row[field] || '(absent)') : '(no row)';
    };

    const out = [
        '# composer-model grid: what the positions table and the Advanced sheet read from',
        '# composer-model.js, per mode x role. Written by composer-model.test.js --grid.',
        '# Regenerate: go test ./www -run TestComposerModelGrid -update-process-setup-golden',
        '# then READ the diff: a regenerated golden pins nothing unless someone read it.',
        '# Node ' + NODE + '. blank = nothing set, backs BK_1/BK_2 free; no-back = nothing set, no back',
        '# position; set = paired BK_1, second BK_2, inbound STG_1, outbound STG_2. (off) = not on',
        '# the flow. advancedShows notes flowspec\'s own word for the key in [ ].',
        '',
    ];
    for (const m of MODE_KEYS) out.push(pad('modeLabels', 14) + pad(m, 22) + '= ' + q(M.modeLabels()[m]));

    const modes = MODE_KEYS.concat([null]);
    out.push('');
    for (const mode of modes) {
        for (const role of ROLES) {
            const fx = fixtures(mode, role);
            for (const column of COLUMNS) {
                for (const variant of ['blank', 'no-back', 'set']) {
                    const lead = head('rowColumns', mode, role) + pad(column, 8) + pad(variant, 8) + '| ';
                    const chips = M.rowColumns(fx[variant], NODE, column);
                    if (!chips.length) out.push(lead + '(none: a dash)');
                    for (const c of chips) {
                        out.push(lead + pad(c.key, 13) + 'field=' + pad(c.field, 24) + 'label=' + pad(q(c.label), 26) +
                            'value=' + pad(q(c.value), 8) + 'required=' + pad(c.required, 6));
                    }
                }
            }
        }
    }
    out.push('');
    for (const mode of modes) {
        for (const role of ROLES) {
            const s = fixtures(mode, role).blank;
            for (const field of FLOWSPEC.fields) {
                out.push(head('fieldRequired', mode, role) + pad(field, 34) + '= ' + M.fieldRequired(s, NODE, field));
            }
        }
    }
    out.push('');
    for (const mode of modes) {
        for (const role of ROLES) {
            const s = fixtures(mode, role).blank;
            for (const key of advKeys.concat(PAGE_KEYS)) {
                out.push(head('advancedShows', mode, role) + pad(key, 34) + '= ' + pad(M.advancedShows(s, NODE, key), 6) +
                    '[' + word(mode, role, key) + ']' + (PAGE_KEYS.indexOf(key) >= 0 ? ' (page key, not an Advanced default)' : ''));
            }
        }
    }
    out.push('');
    for (const mode of modes) {
        for (const role of ROLES) {
            const s = fixtures(mode, role).blank;
            // defaults is the page's own call shape (processes-desktop.js:2277):
            // no adv, so the model reads advancedFor — the INSERT defaults here.
            out.push(head('advancedSet', mode, role) + pad('defaults', 9) + '= ' + q(M.advancedSet(s, NODE)));
            out.push(head('advancedSet', mode, role) + pad('all-set', 9) + '= ' + q(M.advancedSet(s, NODE, ALL_SET)));
        }
    }
    return out;
}

// ── report ───────────────────────────────────────────────────────────────────
if (failures) {
    console.error('\n' + failures + ' failed, ' + checks + ' passed');
    process.exit(1);
}
console.log(checks + ' characterization checks passed');
