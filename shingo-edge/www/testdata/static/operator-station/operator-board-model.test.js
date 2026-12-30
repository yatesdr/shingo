// Unit tests for operator-board-model.js: the board's layout from its tiles,
// the parts a loader tile draws, coverage, the CLEAR panel's highlight, the board
// a station of loader tiles draws (boardModel) and its fit (fitBoard), with the
// proofs that no part number or bin code clips.
//
// A case of TestJSUnits: the model is pure, so it runs as it ships in a vm
// with its `export`s dropped.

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
    const g = JSON.stringify(got), w = JSON.stringify(want);
    if (g === w) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label + '\n   got:  ' + g + '\n   want: ' + w);
}

// The model imports the window model (pure as well) for the acts the old
// boards offered a part, and shared/count.js and count-words.js for a tile's
// count: all run in one vm, imports and exports dropped.
const ctx = vm.createContext({});
['../../../../shared/count.js', '../../../../shared/count-words.js', 'operator-window-state.js', 'operator-board-model.js'].forEach(function (f) {
    vm.runInContext(fs.readFileSync(path.join(SRC_DIR, f), 'utf8')
        .replace(/^import\s[^;]*;/gm, '').replace(/^export\s+/gm, ''), ctx);
});
const M = ctx;
// Top-level consts in a vm script are not properties of its context.
M.GEOM = vm.runInContext('GEOM', ctx);
M.MAX_TILE_ROWS = vm.runInContext('MAX_TILE_ROWS', ctx);
M.STEPS = vm.runInContext('STEPS', ctx);
M.DESIGN = vm.runInContext('DESIGN', ctx);
M.MAX_SCALE = vm.runInContext('MAX_SCALE', ctx);

function tile(role, o) {
    o = o || {};
    const t = {
        node: { id: o.id || 1, name: o.name || 'W1' },
        loader: {
            role: role, layout: o.dedicated ? 'dedicated_positions' : 'shared_window',
            replenishment: o.operator ? 'operator' : 'threshold', outbound_dest: '',
            parts: (o.parts || ['PART-A']).map(c => ({ code: c })),
            leaves_bare: false, pulled_directly: false,
            board_shows_all_parts: !!o.allParts,
        },
        orders: [],
    };
    if (o.bin !== undefined) t.bin_state = o.bin;
    if (o.runtime) t.runtime = o.runtime;
    return t;
}
const press = { node: { id: 9 }, active_claim: { role: 'produce' } };
function row(part, have, o) {
    return Object.assign({ cell: 'CELL', part: part, role: 'consume', have_uop: have,
        capacity_uop: 100, incoming: false, node: 'WLN', process_id: 2, process_node_id: 2,
        reorder_uop: 0, waiting: false }, o || {});
}
const stocked = part => ({ occupied: true, payload_code: part, stocked: true });

// ── boardLayout: today's routing, and the header ──
const L = tiles => { const l = M.boardLayout(tiles); return l.kind + '/' + l.header; };
eq(L([]), 'empty/changeover', 'no tiles');
eq(L([tile('produce')]), 'payload/none', 'one loader window: the payload board, no cell buttons');
eq(L([tile('produce'), tile('produce')]), 'payload/none', 'two loader windows: the payload board, no cell buttons (fixed)');
eq(L([tile('produce', { dedicated: true }), tile('produce', { dedicated: true })]), 'homes/pull-full-from-home', 'dedicated homes');
eq(L([tile('consume', { dedicated: true })]), 'homes/pull-full-from-home', 'a dedicated unloader');
eq(L([tile('consume'), tile('consume'), tile('consume')]), 'grid/changeover', 'unloader windows: slots, the header keeps CHANGEOVER');
eq(L([tile('consume')]), 'grid/none', 'one unloader window: a slot, no cell buttons');
eq(L([tile('consume'), tile('produce')]), 'payload/none', 'a station mixing roles: the payload board');
eq(L([press, tile('produce')]), 'grid/changeover', 'a loader beside a press: the node grid');
eq(L([press, tile('produce', { dedicated: true })]), 'grid/pull-full-from-home', 'a dedicated loader beside a press');
eq(L([press]), 'grid/changeover', 'a press');
const noClear = t => { t.loader.no_clear_partials = true; return t; };
eq(L([press, noClear(tile('produce', { dedicated: true }))]), 'grid/none',
    'a dedicated loader beside a press with Clear partials off: no PULL FULL FROM HOME, and no CHANGEOVER in its place');
eq(L([noClear(tile('produce', { dedicated: true })), tile('produce', { dedicated: true })]), 'homes/pull-full-from-home',
    'one dedicated loader with Clear partials on keeps the header');

// ── the parts a running style uses, and the cards ──
const t2 = tile('produce', { parts: ['PART-B', 'PART-A', 'PART-C'] });
eq(M.activeParts(t2, undefined), null, 'no serves: unknown, not empty');
eq(M.activeParts(t2, []), [], 'serves []: nothing runs');
eq(M.activeParts(t2, [row('PART-A', 5), row('PART-C', 1, { incoming: true }), row('PART-B', 1, { role: 'produce' })]),
    ['PART-A'], 'running consume rows only, in the loader\'s order');
eq(M.cardParts(t2, [row('PART-A', 5)]), ['PART-A'], 'threshold loader: the running parts');
eq(M.cardParts(t2, []), ['PART-B', 'PART-A', 'PART-C'], 'threshold loader, nothing running: every part');
eq(M.cardParts(tile('produce', { allParts: true, parts: ['PART-B', 'PART-C', 'PART-A'] }), [row('PART-C', 5)]),
    ['PART-C', 'PART-A', 'PART-B'], 'a board listing every part: every part, running first then by code');
eq(M.cardParts(tile('produce', { operator: true, parts: ['PART-B', 'PART-C', 'PART-A'] }), [row('PART-C', 5)]),
    ['PART-C'], 'an operator loader not set to list every part: the running parts');
const u = tile('consume', { parts: ['PART-A'] });
eq(M.activeParts(u, [row('PART-A', 5)]), [], 'an unloader: a cell using the part is not what it serves');
eq(M.activeParts(u, [row('PART-A', 5, { role: 'produce' })]), ['PART-A'], 'an unloader: a cell making the part');

const held = tile('produce', { parts: ['PART-A'], bin: stocked('PART-A') });
let view;
// ── coverage ──
const states = v => M.coverage(v).map(c => c.row.cell + ':' + c.state);
view = { nodes: [held], serves: [
    row('PART-B', 0, { cell: 'OUT-1' }),
    row('PART-B', 4, { cell: 'EXP-4' }),
    row('PART-B', 2, { cell: 'EXP-2' }),
    row('PART-A', 0, { cell: 'COVERED' }),
    row('PART-B', -5, { cell: 'OVERPACK' }),
    row('PART-B', null, { cell: 'UNSEEN' }),
    row('PART-B', 0, { cell: 'OUT-2' }),
    row('PART-C', 0, { cell: 'INC-OUT', incoming: true, waiting: true }),
    row('PART-C', 6, { cell: 'INC-WAIT', incoming: true, waiting: true }),
    row('PART-C', 0, { cell: 'INC-QUIET', incoming: true }),
] };
eq(states(view), ['OUT-1:out', 'OUT-2:out', 'INC-OUT:out', 'INC-WAIT:waiting', 'EXP-2:exposed', 'EXP-4:exposed',
    'OVERPACK:unknown', 'UNSEEN:unknown', 'COVERED:covered'],
'coverage: out (in the plant\'s order), waiting, exposed (fewest left first), unknown (below 0 or null, never out), covered; an incoming row not waiting draws nothing');
// A running row whose cell has asked (waiting): some left reads waiting, never
// exposed; none left reads out; a stocked bin on the board still covers it;
// an unknown count (null or below 0) reads waiting, after the counted ones,
// unless a stocked bin covers it (changed: an unknown count stayed unknown,
// so a cell with an order queued for an empty home drew plain).
eq(states({ nodes: [held], serves: [
    row('PART-B', 4, { cell: 'ASKED-4', waiting: true }),
    row('PART-B', 0, { cell: 'ASKED-0', waiting: true }),
    row('PART-A', 2, { cell: 'ASKED-COVERED', waiting: true }),
    row('PART-B', null, { cell: 'ASKED-UNSEEN', waiting: true }),
    row('PART-B', -199, { cell: 'ASKED-OVERPACK', waiting: true }),
    row('PART-A', -5, { cell: 'ASKED-OVERPACK-COVERED', waiting: true }),
    row('PART-B', 3, { cell: 'NOT-ASKED' }),
] }), ['ASKED-0:out', 'ASKED-4:waiting', 'ASKED-UNSEEN:waiting', 'ASKED-OVERPACK:waiting', 'NOT-ASKED:exposed',
    'ASKED-OVERPACK-COVERED:unknown', 'ASKED-COVERED:covered'],
'coverage: a running row that has asked reads waiting with some left or an unknown count, out with none');
eq(M.coverage({ nodes: [], serves: [row('PART-P', 3, { role: 'produce', carriers: ['TOTE-1'], rides: ['TOTE-1'] })] }).map(c => c.state), ['exposed'],
    'a produce row on an unloader: ready from the empties, absent here');
eq(M.coverage({ nodes: [], serves: [row('PART-P', 3, { role: 'produce', carriers: ['TOTE-1'], rides: ['TOTE-1'] })],
    empties: { rows: [{ bin_type: 'TOTE-1', have: 2 }] } }).map(c => c.state), ['covered'],
'a produce row on an unloader with an empty of its type: covered');
// A part may ride several bin types (row.rides, Core's rule answered on the
// server): an empty of any of them covers its row; with no rides (no catalog
// yet) no empty does.
eq(M.coverage({ nodes: [], serves: [row('PART-P', 3, { role: 'produce', carriers: ['KD-1', 'TOTE-1'], rides: ['KD-1', 'TOTE-1'] })],
    empties: { rows: [{ bin_type: 'KD-1', have: 0 }, { bin_type: 'TOTE-1', have: 2 }] } }).map(c => c.state), ['covered'],
'a produce row whose part rides two bin types, with an empty of the second: covered');
eq(M.coverage({ nodes: [], serves: [row('PART-P', 3, { role: 'produce' })],
    empties: { rows: [{ bin_type: 'TOTE-1', have: 2 }] } }).map(c => c.state), ['exposed'],
'a produce row with no rides (no catalog yet): an empty does not cover it');
eq(M.coverage({}), [], 'no serves: no coverage');

// ── clearHighlight ──
const cart = tile('consume', { bin: { occupied: true, payload_code: 'PART-A', bin_type_code: 'TOTE-1' } });
eq(M.clearHighlight(Object.assign({ assignment: { bin_type: 'KD-1' } }, cart), [row('PART-A', 0, { role: 'produce', waiting: true, carriers: ['TOTE-2'], rides: ['TOTE-2'] })]),
    { bin_type: 'KD-1' }, 'clearHighlight: the window\'s assignment first');
eq(M.clearHighlight(cart, [row('PART-A', 0, { role: 'produce', waiting: true, carriers: ['TOTE-2'], rides: ['TOTE-2'] })]), { bin_type: 'TOTE-2' },
    'clearHighlight: else a waiting row\'s bin type');
eq(M.clearHighlight(cart, [row('PART-A', 0, { role: 'produce', carriers: ['TOTE-2'], rides: ['TOTE-2'] })]), { bin_type: 'TOTE-1' },
    'clearHighlight: else like for like, the cart\'s own type');
eq(M.clearHighlight(tile('consume', { bin: { occupied: false } }), []), null, 'clearHighlight: nothing grounds a choice');
const ridesTwo = { role: 'produce', waiting: true, carriers: ['KD-1', 'TOTE-1'], rides: ['KD-1', 'TOTE-1'] };
eq(M.clearHighlight(cart, [row('PART-A', 0, ridesTwo)]), { bin_type: 'TOTE-1' },
    'clearHighlight: a cart of a type the waiting row\'s part rides goes back as it is, not as the part\'s first carrier');
eq(M.clearHighlight(tile('consume', { bin: { occupied: true, bin_type_code: 'RACK-1' } }), [row('PART-A', 0, ridesTwo)]),
    { bin_type: 'KD-1' }, 'clearHighlight: a cart of a type the waiting row\'s part does not ride: the part\'s first carrier');

eq(vm.runInContext('CLEAR_RUNNING', ctx), 'Robot on its way for the empty · partial follows', 'the clear\'s job words, one spelling for board and panel');

// ═════════════════════════════════════════════════════════════════════════════
// The board
// ═════════════════════════════════════════════════════════════════════════════

// bt builds a loader tile as BuildView ships it, with the keys the board reads
// (A4's buffer and buffer_partial, absent unless given). Options: role,
// dedicated, parts, bin, orders, refusals, buffer, partialFrom, carriers,
// leavesBare, pulledDirectly, outbound, uop, alarm, operator.
function bt(id, name, o) {
    o = o || {};
    const role = o.role || 'produce';
    const t = {
        node: { id: id, name: name, core_node_name: name },
        runtime: { remaining_uop_cached: o.uop || 0 },
        loader: {
            role: role, layout: o.dedicated ? 'dedicated_positions' : 'shared_window',
            replenishment: o.operator ? 'operator' : 'threshold',
            outbound_dest: o.outbound === undefined ? '' : o.outbound,
            parts: (o.parts || ['PART-A']).map(c => ({ code: c })),
            leaves_bare: !!o.leavesBare, pulled_directly: !!o.pulledDirectly,
            // The setting as Core's v157 backfilled it.
            board_shows_all_parts: !!o.operator,
        },
        orders: o.orders || [],
    };
    if (o.carriers) t.loader.carriers = o.carriers;
    if (o.buffer) t.loader.buffer = o.buffer;
    if (o.bin !== undefined) t.bin_state = o.bin;
    if (o.refusals) t.supply_refusals = o.refusals;
    if (o.partialFrom) t.buffer_partial = { node: o.partialFrom };
    if (o.alarm) t.ask_pending = o.alarm;
    if (o.askPending) t.ask_pending = o.askPending;
    if (o.press) t.press = o.press;
    if (o.request) t.request_press = o.request;
    return t;
}
const FULLBIN = (part, type) => ({ bin_id: 7, epoch: 3, occupied: true, payload_code: part, stocked: true, bin_type_code: type || 'TOTE-1' });
const EMPTYBIN = type => ({ bin_id: 8, epoch: 4, occupied: true, payload_code: '', stocked: false, bin_type_code: type || '' });
// The bin an act names, as the tile drew it: which bin, and which load of it.
const SAW_FULL = { bin_id: 7, epoch: 3 }, SAW_EMPTY = { bin_id: 8, epoch: 4 };
const NOBIN = { occupied: false };
const ord = (id, status, o) => Object.assign({ id: id, status: status, order_type: 'retrieve', payload_code: '',
    source_node: '', delivery_node: '', created_at: '2026-10-14T08:00:00Z' }, o || {});
const B = (view, ui) => M.boardModel(view, ui);
const zone = (b, key) => b.zones.find(z => z.key === key) || null;
const cardSay = c => [c.spot, c.headline, c.tone, c.word, c.reason];

// ── isBoard ──
eq(M.isBoard([]), false, 'isBoard: no tiles is no board');
eq(M.isBoard([bt(1, 'SMN_A1'), bt(2, 'SMN_A2', { dedicated: true })]), true, 'isBoard: every tile a loader\'s');
eq(M.isBoard([bt(1, 'ULN_1', { role: 'consume' }), bt(2, 'ULN_2', { role: 'consume' })]), true,
    'isBoard: a shared unloader\'s windows are a board (changed: they were the node grid)');
eq(M.isBoard([press, bt(1, 'SMN_A1')]), false, 'isBoard: a loader beside a press keeps the node grid');

// ── spot words, a closed set ──
eq([NOBIN, FULLBIN('PART-A'), Object.assign(FULLBIN('PART-A'), { partial: true }), EMPTYBIN('KD-1'), EMPTYBIN(''),
    { occupied: true, payload_code: 'PART-A', stocked: false },
    { occupied: true, bare: true }, undefined].map(b => M.spotWords(bt(1, 'S', { bin: b }))),
[{ words: 'no bin', code: '' }, { words: 'holds a full bin', code: '' }, { words: 'holds a partial', code: '' },
    { words: 'holds an empty', code: 'KD-1' },
    { words: 'holds an empty bin', code: '' }, { words: 'count unknown', code: '' }, { words: 'cart here', code: '' },
    { words: 'could not look', code: '' }],
'spot words: full, partial, empty of a type, empty, no bin, count unknown, a bare cart (it names itself now), could not look');

// ── Load: the colour follows the cell's state ──
{
    const homes = [
        bt(1, 'SMN_1', { dedicated: true, parts: ['PART-T'], bin: EMPTYBIN('KD-1') }),
        bt(2, 'SMN_2', { dedicated: true, parts: ['PART-W'], bin: EMPTYBIN('KD-1') }),
        bt(3, 'SMN_3', { dedicated: true, parts: ['PART-X'], bin: EMPTYBIN('KD-1') }),
        bt(4, 'SMN_4', { dedicated: true, parts: ['PART-O'], bin: EMPTYBIN('KD-1') }),
        bt(5, 'SMN_5', { dedicated: true, parts: ['PART-U'], bin: EMPTYBIN('KD-1') }),
        bt(6, 'SMN_6', { dedicated: true, parts: ['PART-N'], bin: EMPTYBIN('KD-1') }),
        bt(7, 'SMN_7', { dedicated: true, parts: ['PART-Y'], bin: EMPTYBIN('KD-1') }),
        bt(8, 'SMN_8', { dedicated: true, parts: ['PART-C'], bin: EMPTYBIN('KD-1') }),
        bt(9, 'SMN_9', { dedicated: true, parts: ['PART-V'], bin: EMPTYBIN('KD-1') }),
    ];
    const v = { station: { name: 'Bin Loader' }, nodes: homes, serves: [
        row('PART-T', 451, { cell: 'C1' }),
        row('PART-W', 4, { cell: 'C2', waiting: true }),
        row('PART-X', 67, { cell: 'C3' }),
        row('PART-O', 0, { cell: 'C4' }),
        row('PART-U', -5, { cell: 'C5' }),
        row('PART-C', 0, { cell: 'C6', incoming: true, waiting: true }),
        row('PART-Y', 2000, { cell: 'C7' }),
        row('PART-V', -199, { cell: 'C8', waiting: true }),
    ] };
    const b = B(v);
    eq(zone(b, 'load').cards.map(cardSay), [
        ['SMN_4', 'PART-O', 'red', 'NOW', 'C4 out'],
        ['SMN_8', 'PART-C', 'red', 'NOW', 'C6 out'],
        ['SMN_2', 'PART-W', 'amber', 'SOON', 'C2 waiting'],
        ['SMN_9', 'PART-V', 'amber', 'SOON', 'C8 waiting'],
        ['SMN_3', 'PART-X', 'plain', '', 'C3 has 67 left'],
        ['SMN_1', 'PART-T', 'plain', '', 'C1 has 451 left'],
        ['SMN_7', 'PART-Y', 'plain', '', 'C7 has 2,000 left'],
        ['SMN_5', 'PART-U', 'plain', '', 'C5 count unknown'],
        ['SMN_6', 'PART-N', 'plain', '', 'No line runs this part'],
    ], 'Load: out (red, ties in the plant\'s order), a cell changing over to a part it has none of (the same red), ' +
        'waiting (amber; an order queued at a count the Edge cannot read is waiting too, after the counted ones), ' +
        'then the printed count fewest first, unknown, a part no cell runs; no card says changeover');
    eq(zone(b, 'load').cards[0].spotWords + ' ' + zone(b, 'load').cards[0].spotCode, 'holds an empty KD-1',
        'Load: the spot line says what the home holds');
    eq(zone(b, 'load').cards[0].act, { kind: 'load', node: 4, saw: SAW_EMPTY, codes: ['PART-O'] }, 'Load: the card opens the load modal for its part');
    eq(b.words.slice(0, 3), ['9 to load', 'C4 out', 'C6 out'], 'top line: the count to load, then each cell out');
    // The failed served read: every Load card plain, the cells row says so.
    const failed = B({ station: {}, nodes: homes.slice(0, 1) });
    eq([cardSay(zone(failed, 'load').cards[0]), failed.cells.failed, failed.words],
        [['SMN_1', 'PART-T', 'plain', '', 'Lines: could not look'], true, ['1 to load', 'Lines: could not look']],
        'a failed served read: Load cards plain, the cells row could not look');
    // Nothing to load: the section keeps its title.
    const quiet = B({ station: {}, nodes: [bt(1, 'SMN_1', { dedicated: true, bin: FULLBIN('PART-A') })], serves: [row('PART-A', 9)] });
    eq([zone(quiet, 'load').count, zone(quiet, 'load').empty], [0, 'Nothing to load right now.'],
        'Load with nothing to load keeps its title and says so');
}

// ── a home whose own clear is in flight draws no Load card ──
{
    const orderA = ord(301, 'queued', { order_type: 'move', source_node: 'SMN_H1', delivery_node: 'LDR.SMN_B2' });
    const homes = [
        bt(1, 'SMN_H1', { dedicated: true, bin: EMPTYBIN(''), orders: [orderA], buffer: [
            { node: 'SMN_B1', state: 'partial' }, { node: 'SMN_B2', state: 'partial' }, { node: 'SMN_B3', state: 'open' }] }),
    ];
    const b = B({ station: {}, nodes: homes, serves: [row('PART-A', 3)] });
    eq(zone(b, 'load').cards, [], 'clear in flight: the home draws no Load card (changed: it drew LOAD)');
    eq(M.bufferOf(homes).map(s => s.state), ['partial', 'coming', 'open'], 'clear in flight: its spot is drawn as coming');
    eq(zone(b, 'partials').tone, 'plain', 'clear in flight: the coming spot counts as an empty, so no amber');
    // The line's demand riding on the home is not its clear: a queued move
    // naming its part bound for the line leaves the empty loadable and draws
    // the Load card.
    const demand = ord(303, 'queued', { order_type: 'move', source_node: 'SMN_H1', delivery_node: 'ALN_L1', payload_code: 'PART-A' });
    const asked = [Object.assign({}, homes[0], { orders: [demand] })];
    const d = B({ station: {}, nodes: asked, serves: [row('PART-A', -40, { waiting: true })] });
    eq(zone(d, 'load').cards.map(cardSay), [['SMN_H1', 'PART-A', 'amber', 'SOON', 'CELL waiting']],
        'demand on the home: the Load card, amber while its cell waits');
    eq(M.bufferOf(asked).map(s => s.state), ['partial', 'partial', 'open'], 'demand on the home: no buffer spot drawn as coming');
}

// ── a home whose empty an unfinished order holds offers no LOAD ──
// Core refuses a LOAD onto a carrier an order holds before delivery; the board
// does not offer it.
{
    // The job's words, written out so a change to them fails here.
    const CLEAR_RUNNING_WORDS = 'Robot on its way for the empty · partial follows';
    const parent = ord(300, 'reshuffling', { order_type: 'move', source_node: 'SMN_H1', delivery_node: 'SMN_H1', payload_code: 'PART-A' });
    const partialMove = ord(302, 'queued', { order_type: 'move', source_node: 'LDR.SMN_B1', delivery_node: 'SMN_H1', payload_code: 'PART-A' });
    const clearing = bt(1, 'SMN_H1', { dedicated: true, bin: EMPTYBIN('KD-1'), orders: [parent, partialMove],
        refusals: { 'PART-A': { refused_at: 'T1' } } });
    const b = B({ station: {}, nodes: [clearing], serves: [row('PART-A', 3)] });
    eq(zone(b, 'load').cards.map(c => [c.headline, c.reason, c.act]),
        [['PART-A', CLEAR_RUNNING_WORDS, { kind: 'modal', node: 1 }]],
        'clear running: the home card reads the job and opens the node modal (changed: a LOAD card)');
    eq([zone(b, 'load').count, b.words[0]], [0, '0 to load'], 'clear running: the job is not a load to do');
    eq(zone(b, 'refused').cards.map(c => c.act), [{ kind: 'modal', node: 1 }],
        'clear running: a standing refusal opens the node modal, not the load modal (changed: the load modal)');

    // The demand arm: the pull that lifts the empty is another station's, so
    // only the clear's own rows are here; they are enough.
    const demand = bt(1, 'SMN_H1', { dedicated: true, bin: EMPTYBIN('KD-1'), orders: [parent, partialMove] });
    eq(zone(B({ station: {}, nodes: [demand], serves: [row('PART-A', 3)] }), 'load').cards.map(c => c.reason),
        [CLEAR_RUNNING_WORDS], 'clear running, demand arm: the same card');

    // The empty gone: nothing to load and nothing to say (as before).
    const lifted = bt(1, 'SMN_H1', { dedicated: true, bin: NOBIN, orders: [parent, partialMove] });
    eq(zone(B({ station: {}, nodes: [lifted], serves: [row('PART-A', 3)] }), 'load').cards, [],
        'clear running, empty lifted: no card');

    // Unchanged: a delivered empty pull's carrier loads (the load confirms the
    // order), and a loaded carrier leaving on its outbound move draws no card.
    const l1 = ord(310, 'delivered', { order_type: 'retrieve_empty', source_node: 'LDR.SUPER', delivery_node: 'SMN_H1', payload_code: 'PART-A' });
    const pull = B({ station: {}, nodes: [bt(1, 'SMN_H1', { dedicated: true, bin: EMPTYBIN('KD-1'), orders: [l1] })], serves: [row('PART-A', 3)] });
    eq(zone(pull, 'load').cards.map(c => c.act), [{ kind: 'load', node: 1, saw: SAW_EMPTY, codes: ['PART-A'] }],
        'a delivered pull empty: LOAD, as before');
    const l2 = ord(311, 'dispatched', { order_type: 'move', source_node: 'SMN_H1', delivery_node: 'LDR.OUT', payload_code: 'PART-A' });
    const out = B({ station: {}, nodes: [bt(1, 'SMN_H1', { dedicated: true, bin: FULLBIN('PART-A'), orders: [l2] })], serves: [row('PART-A', 3)] });
    eq(zone(out, 'load').cards, [], 'a loaded carrier leaving: no card, as before');
}

// ── REPLACE PARTIAL: a home holding a partial of its own part ──
// No card: the board is unchanged, and Show all's tile opens the node modal,
// whose REPLACE PARTIAL button follows replacePartialPart.
{
    const PARTIALBIN = part => Object.assign(FULLBIN(part), { partial: true });
    const home = (bin, o) => bt(1, 'SMN_029', Object.assign({ dedicated: true, bin: bin }, o || {}));
    const P = (bin, o) => M.replacePartialPart(home(bin, o));
    const b = B({ station: {}, nodes: [home(PARTIALBIN('PART-A'))], serves: [row('PART-A', 3)] });
    eq([zone(b, 'load').cards, b.words[0]], [[], '0 to load'], 'a partial of its part: no card in Load');
    eq(b.all.map(c => c.act), [{ kind: 'modal', node: 1 }], 'Show all: the tile of the spot, opening the node modal');
    eq(P(PARTIALBIN('PART-A')), 'PART-A', 'replacePartialPart: a partial of its part');
    eq(P(FULLBIN('PART-A')), '', 'a full of its part: none');
    eq(P(PARTIALBIN('PART-Z')), '', 'a partial of another part: none');
    eq(P(Object.assign(PARTIALBIN('PART-A'), { stocked: false })), '', 'a partial at 0: none');
    eq(P(PARTIALBIN('PART-A'), { role: 'consume' }), '', 'a window of an unloader: none');
    // The home's clear runs: a move leaving it with its emptied carrier, or the
    // partial's move coming home.
    const leaving = ord(401, 'queued', { order_type: 'move', source_node: 'SMN_029', delivery_node: 'LDR.SMN_B2' });
    eq(P(PARTIALBIN('PART-A'), { orders: [leaving] }), '', 'its clear running: none');
    const coming = ord(402, 'queued', { order_type: 'move', source_node: 'LDR.SMN_B1', delivery_node: 'SMN_029', payload_code: 'PART-A' });
    eq(P(PARTIALBIN('PART-A'), { orders: [coming] }), '', 'a partial on its way home: none');
    // The line's demand on the home: offered while it waits, not once a robot has it.
    const demand = st => ord(403, st, { order_type: 'move', source_node: 'SMN_029', delivery_node: 'ALN_L1', payload_code: 'PART-A' });
    eq(P(PARTIALBIN('PART-A'), { orders: [demand('queued')] }), 'PART-A',
        'a queued move to the line: offered (Core refuses a held carrier)');
    eq(P(PARTIALBIN('PART-A'), { orders: [demand('dispatched')] }), '', 'a dispatched move leaving the home: none');
    // A partial home with a partial of its part in the buffer: Bring partials
    // home offers it, and Show all lists the home as its tile, keeping the
    // card's words and the section's tone, opening the node modal where
    // REPLACE PARTIAL and Bring partials home are.
    const withBuffer = B({ station: {}, nodes: [home(PARTIALBIN('PART-A'), {
        buffer: [{ node: 'LDR.SMN_B1', state: 'partial' }], partialFrom: 'LDR.SMN_B1' })], serves: [row('PART-A', 3)] },
    { partialsOpen: true });
    eq(zone(withBuffer, 'partials').cards.map(c => [c.spotWords, c.reason, c.act.partial]),
        [['partial', 'Take the partial bin off · partial on SMN_B1 comes here', true]],
        'a partial home: Bring partials home offers it, saying the bin on the home is a partial');
    eq(withBuffer.all.map(c => [c.act, c.tone, c.spotWords, c.reason]),
        [[{ kind: 'modal', node: 1 }, 'red', 'partial', 'Take the partial bin off · partial on SMN_B1 comes here']],
        'Show all: a partial home opens its node modal (REPLACE PARTIAL), in its Bring partials home card\'s words and tone');
    eq(M.bringHomeOf(home(PARTIALBIN('PART-A'), { partialFrom: 'LDR.SMN_B1' })),
        { home: 'SMN_029', spot: 'SMN_B1', partial: true }, 'bringHomeOf: the home, the buffer spot, a partial on the home');
}

// ── No parts available ──
{
    const nodes = [
        bt(1, 'SMN_A34', { dedicated: true, parts: ['PART-A'], bin: EMPTYBIN(''), refusals: { 'PART-A': { refused_at: 'T1' } } }),
        bt(2, 'SMN_A28', { dedicated: true, parts: ['PART-B'], bin: NOBIN, refusals: { 'PART-B': { refused_at: 'T2' } } }),
    ];
    const b = B({ station: {}, nodes: nodes.slice().reverse(), serves: [row('PART-A', 212, { cell: 'CELL-4' })] },
        { when: iso => ({ T1: '06:15', T2: 'Monday' })[iso] });
    eq(zone(b, 'refused').cards.map(cardSay), [
        ['SMN_A34', 'PART-A', 'red', '', 'CELL-4 212 left · 06:15'],
        ['SMN_A28', 'PART-B', 'plain', '', 'No line runs it · Monday'],
    ], 'No parts available: red where a cell runs the part, plain where none does; the cell, then when it was said; red first ' +
        '(changed: "Waiting on the plant", every card plain; the floor asked for the red the old boards drew, SPR 2026-10-28)');
    eq([zone(b, 'refused').title, zone(b, 'refused').tone], ['No parts available', 'red'], 'No parts available: the section is red with a red card');
    eq(zone(b, 'refused').cards[0].act, { kind: 'load', node: 1, saw: SAW_EMPTY, codes: ['PART-A'] },
        'No parts available: the tap opens the load modal (Undo and LOAD are there)');
    eq(zone(b, 'load').cards, [], 'a refused part has no Load card');
    eq(b.words.slice(0, 2), ['0 to load', '2 no parts'], 'top line counts the refusals');
    // The cell's state, short enough for a 1024 px card: out, waiting (a count
    // the Edge cannot read too), running (a count it cannot read, not asked),
    // and plain where a stocked bin on the board covers it.
    const say = (serves, extra) => zone(B({ station: {}, nodes: [nodes[0]].concat(extra || []), serves: serves },
        { when: iso => ({ T1: '06:15' })[iso] }), 'refused').cards.map(cardSay)[0].slice(2);
    eq([say([row('PART-A', 0, { cell: 'CELL-4' })]), say([row('PART-A', -199, { cell: 'CELL-4', waiting: true })]),
        say([row('PART-A', -199, { cell: 'CELL-4' })]),
        say([row('PART-A', 40, { cell: 'CELL-4' })], [bt(3, 'SMN_A35', { dedicated: true, parts: ['PART-A'], bin: FULLBIN('PART-A') })])],
    [['red', '', 'CELL-4 out · 06:15'], ['red', '', 'CELL-4 waiting · 06:15'], ['red', '', 'CELL-4 running · 06:15'],
        ['plain', '', 'CELL-4 bin ready · 06:15']],
    'No parts available: out, waiting, running at a count the Edge cannot read; plain with a bin ready on the board');
    const plain = B({ station: {}, nodes: [nodes[1]], serves: [] });
    eq([zone(plain, 'refused').tone, zone(plain, 'refused').cards[0].tone], ['plain', 'plain'], 'No parts available: plain where no cell runs a refused part');
}

// ── Clear partials: folded, opened, amber, red, unknown, none can come home ──
{
    const spots = states => states.map((s, i) => ({ node: 'LDR.SMN_B' + (i + 1), state: s }));
    const homesWith = (buffer, from) => [
        bt(1, 'SMN_H1', { dedicated: true, parts: ['PART-A'], bin: FULLBIN('PART-A'), buffer: buffer, partialFrom: from }),
        bt(2, 'SMN_H2', { dedicated: true, parts: ['PART-B'], bin: FULLBIN('PART-B'), buffer: buffer }),
    ];
    const P = (buffer, from, ui) => zone(B({ station: {}, nodes: homesWith(buffer, from), serves: [] }, ui), 'partials');
    let z = P(spots(['partial', 'empty', 'open', 'open']), 'LDR.SMN_B1');
    eq([z.tone, z.folded, z.cards.length, z.count, z.stripWords], ['plain', true, 0, 1, '1 partial · 1 empty · 2 open'],
        'partials, a normal day: folded to its strip and words, quiet');
    z = P(spots(['partial', 'empty', 'open', 'open']), 'LDR.SMN_B1', { partialsOpen: true });
    eq([z.folded, z.cards.map(cardSay), z.cards[0].number, z.cards[0].spotWords],
        [false, [['SMN_H1', 'PART-A', 'plain', '', 'Take the full bin off · partial on SMN_B1 comes here']], 1, 'full'],
        'partials opened by a tap: the numbered card, the home\'s spot line, the part, where the partial comes from');
    eq(z.cards[0].act, { kind: 'clear-home', node: 1, saw: SAW_FULL, home: 'SMN_H1', spot: 'SMN_B1', partial: false },
        'a partial\'s tap is the home\'s clear, naming the home and the spot, and the spot by its Core name for the post');
    z = P(spots(['open', 'partial', 'open']), 'SMN_B2');
    eq([z.tone, z.word, z.reason, z.folded, z.openedByBoard, z.cards.map(c => c.tone)],
        ['amber', 'SOON', 'No empty', false, true, ['plain']],
        'partials with no empty and an open spot: amber, opened by the board, the cards plain (one problem, one colour)');
    const amberAll = B({ station: {}, nodes: homesWith(spots(['open', 'partial', 'open']), 'SMN_B2'), serves: [] });
    eq([amberAll.all.map(c => [c.spot, c.tone, c.act.kind]), zone(amberAll, 'partials').cards[0].tone],
        [[['SMN_H1', 'amber', 'clear-home'], ['SMN_H2', 'plain', 'modal']], 'plain'],
        'Show all: a Bring partials home card carries its section\'s amber (no section there to colour it), its tap the clear');
    const pressed = press => {
        const nodes = homesWith(spots(['open', 'partial', 'open']), 'SMN_B2');
        nodes[0].press = press;
        const c = B({ station: {}, nodes, serves: [] }).all[0];
        return [c.tone, c.reason, c.note || ''];
    };
    const WAITS = 'BRING PARTIAL HOME sent, waiting for Core since 10:42', REFUSED = 'BRING PARTIAL HOME refused: the bin changed';
    eq([pressed({ text: WAITS }), pressed({ text: REFUSED, refused: true })],
        [['plain', WAITS, ''], ['amber', 'Take the full bin off · partial on SMN_B2 comes here', REFUSED]],
        'Show all: a home whose clear waits for Core carries no colour, one Core refused keeps its section\'s');
    z = P(spots(['partial', 'partial', 'partial']), 'SMN_B3');
    eq([z.tone, z.word, z.reason, z.cards.map(c => [c.tone, c.number])], ['red', 'NOW', 'Buffer full · clear one', [['plain', 3]]],
        'a buffer of partials with no empty and no open spot: red, any card clears it');
    const red = B({ station: {}, nodes: homesWith(spots(['partial', 'partial']), ''), serves: [] });
    eq([zone(red, 'partials').tone, zone(red, 'partials').cards.length, zone(red, 'partials').empty, red.words.indexOf('Buffer full') >= 0],
        ['red', 0, 'No partial can come home', true],
        'red with no card (no home holds a full of a partial\'s part): one plain line, the top line still says it');
    z = P(spots(['partial', 'unknown', 'partial']), 'SMN_B1');
    eq([z.tone, z.stripWords, z.strip.map(s => s.number)], ['red', '2 partials · 0 empty · 0 open · 1 ?', [1, 0, 2]],
        'an unknown spot is neither open nor empty: "?" in the words; partials numbered in the plant\'s order');
    z = P(spots(['full', 'partial', 'open']), 'SMN_B2');
    eq([z.tone, z.stripWords, z.strip.map(s => [s.state, s.number])],
        ['amber', '1 partial · 0 empty · 1 open · 1 full', [['full', 0], ['partial', 1], ['open', 0]]],
        'a full on a buffer spot (at or over the capacity of its part) is not a partial: unnumbered, counted on its own');
    z = P(spots(['unknown', 'unknown', 'unknown']), '');
    eq([z.tone, z.folded, z.stripWords], ['plain', true, '0 partials · 0 empty · 0 open · 3 ?'],
        'a failed bins read: every spot "?", the section keeps its title (it never vanishes)');
    eq(zone(B({ station: {}, nodes: [bt(1, 'SMN_H1', { dedicated: true })], serves: [] }), 'partials'), null,
        'no buffer on the tile (before it is sent, or a loader without one): no section');
    const amberTop = B({ station: {}, nodes: homesWith(spots(['partial', 'open']), 'SMN_B1'), serves: [] });
    eq(amberTop.words, ['0 to load', '1 partial', 'Buffer: no empty'], 'top line: the partials count and the buffer while amber');
    // Clear partials off (the loader's no_clear_partials): the Edge names no
    // buffer partial, and the board draws no section for the strip it still
    // sends: no zone, no red, no partials count, no buffer words.
    const off = buffer => homesWith(buffer, '').map(t => { t.loader.no_clear_partials = true; return t; });
    const redOff = B({ station: {}, nodes: off(spots(['partial', 'partial'])), serves: [] }, { partialsOpen: true });
    eq([zone(redOff, 'partials'), redOff.zones.map(z => z.key), redOff.words, M.bufferOf(off(spots(['partial'])))],
        [null, ['load'], ['0 to load'], null],
        'Clear partials off: a buffer of partials draws no section, and the top line says nothing of it');
}

// ── Check bin: a home holding a part at a count of 0 or below ──
{
    const b = B({ station: {}, nodes: [bt(1, 'SMN_A18', { dedicated: true, parts: ['PART-A'],
        bin: { occupied: true, payload_code: 'PART-A', stocked: false } })], serves: [row('PART-A', 1027)] });
    eq([zone(b, 'other:Check bin').cards.map(cardSay), zone(b, 'other:Check bin').cards[0].act, b.words],
        [[['SMN_A18', 'PART-A', 'plain', '', 'Count unknown · check bin']], { kind: 'modal', node: 1 }, ['0 to load', '1 check bin']],
        'a home holding a part at a count of 0 or below: a plain card in the catch-all, opening the node modal');
}

// ── the cells row ──
{
    const nodes = [bt(1, 'SMN_1', { dedicated: true, parts: ['PART-O'], bin: EMPTYBIN('') })];
    const v = { station: {}, nodes: nodes, serves: [
        row('PART-O', 0, { cell: 'C1', capacity_uop: 400 }),
        row('PART-Q', 0, { cell: 'C2', capacity_uop: 400 }),
        row('PART-R', 30, { cell: 'C3', capacity_uop: 400, reorder_uop: 50 }),
        row('PART-S', null, { cell: 'C4', capacity_uop: 400 }),
        row('PART-Z', -40, { cell: 'C5', capacity_uop: 400, waiting: true }),
    ] };
    const b = B(v);
    eq(b.cells.tiles.map(t => [t.cell, t.red, t.rows.map(r => [r.part, r.words, r.red, r.tick])]), [
        ['C1', true, [['PART-O', 'none left', true, 0]]],
        ['C2', false, [['PART-Q', 'none left', false, 0]]],
        ['C3', false, [['PART-R', '30 left', false, 50]]],
        ['C4', false, [['PART-S', 'count unknown', false, 0]]],
        ['C5', false, [['PART-Z', 'count unknown', false, 0]]],
    ], 'cells: red only where a red card fixes it; an out row with no card says "none left" plainly; the tick only above 0; ' +
        'unknown last, a waiting row at an unknown count with them (changed: it read "null left")');
    eq(b.words.slice(0, 3), ['1 to load', 'C1 out', 'C2 out'], 'top line: every cell out, card or none');
    // A served row's count at its part's ratio (the board's load templates):
    // at 8 the UoP left with the parts in brackets, at 1 the count as it was.
    const at8 = { 'PART-8': { uop_capacity: 800, items: [{ part_number: 'PART-8', parts_per_cycle: 8 }] },
        'PART-1': { uop_capacity: 800, items: [{ part_number: 'PART-1', parts_per_cycle: 1 }] } };
    const ratioCells = M.cellsRow({ nodes: [], load_templates: at8,
        serves: [row('PART-8', 404, { cell: 'C8' }), row('PART-1', 404, { cell: 'C1' })] });
    eq(ratioCells.tiles.map(t => t.rows[0].words), ['50 UoP left (404 parts)', '404 left'],
        'cells: a count left reads its UoP at 8, as it was at 1');
    const ratioPresses = M.pressesRow({ nodes: [], load_templates: at8, serves: [
        row('PART-8', 404, { cell: 'P8', role: 'produce', capacity_uop: 800 }),
        row('PART-1', 404, { cell: 'P1', role: 'produce', capacity_uop: 800 })] }, []);
    eq(ratioPresses.all.map(p => p.words).sort(), ['404 of 800', '50 of 100 UoP (404 of 800 parts)'],
        'presses: a count against its pack reads its UoP at 8, as it was at 1');
    // One cell with five rows.
    const hop = M.cellsRow({ nodes: [], serves: [1, 2, 3, 4, 5].map(i => row('PART-' + i, i * 10, { cell: 'CELL-H' })) });
    eq([hop.tiles.length, hop.tiles[0].rows.length, hop.tiles[0].hidden], [1, 4, 1], 'cells: at most four rows a tile, then "+N"');
    // Seven cells: the covered ones fold.
    const heldAll = [1, 2, 3, 4, 5, 6, 7].map(i => bt(i, 'H' + i, { dedicated: true, parts: ['P' + i], bin: FULLBIN('P' + i) }));
    const many = M.cellsRow({ nodes: heldAll, serves: [1, 2, 3, 4, 5, 6, 7].map(i => row('P' + i, 10, { cell: 'C' + i }))
        .concat([row('PX', 3, { cell: 'C8' })]) });
    eq([many.tiles.map(t => t.cell), many.more], [['C8'], 7], 'cells: past six, the covered cells fold into "+N more lines"');
}

// ── a whole kanban's card: the source the lit choice is for, or nothing short ──
{
    const assigned = (i, spot, a, bin) => Object.assign(
        bt(i, spot, { role: 'consume', parts: ['PART-K'], bin: bin, carriers: ['TOTE-2'] }), { assignment: a });
    const w = zone(B({ station: { name: 'Unloader' }, serves: [], nodes: [
        assigned(1, 'SMN_D1', { bin_type: 'KD-1', group: 'ZONE-45' }, EMPTYBIN('TOTE-2')),
        assigned(2, 'SMN_D2', { bin_type: 'TOTE-2', group: 'ZONE-45' }, EMPTYBIN('TOTE-2')),
        assigned(3, 'SMN_D3', { none_short: true }, EMPTYBIN('TOTE-2')),
        assigned(4, 'SMN_D4', { none_short: true }, FULLBIN('PART-K', 'TOTE-2')),
    ] }), 'windows');
    const by = {};
    w.cards.forEach(c => { by[c.spot] = c.reason; });
    eq(by.SMN_D1, 'Change to KD-1 · for ZONE-45', 'a source\'s type: the note names the group');
    eq(by.SMN_D2, 'Send it · for ZONE-45', 'a cart already of the source\'s type: the note still names the group');
    eq(by.SMN_D3, 'No group is short of this bin', 'nothing short: the card says so');
    eq(by.SMN_D4, 'No group is short of this bin', 'a full with nothing short says so (where it stands is the spot of the card; changed: "at SMN_D4 · " led it)');
}

// ── a window card's state: ARRIVED, CLEARED (a robot coming, or waiting), or none ──
{
    const move = status => [ord(70, status, { order_type: 'move', source_node: 'SMN_S2', delivery_node: 'EMPTY-SUPER' })];
    const at = (orders) => zone(B({ station: {}, serves: [], nodes: [
        bt(1, 'SMN_S1', { role: 'consume', parts: ['PART-K'], bin: FULLBIN('PART-K', 'TOTE-2'), carriers: ['TOTE-2'] }),
        bt(2, 'SMN_S2', { role: 'consume', parts: ['PART-K'], bin: EMPTYBIN('TOTE-2'), carriers: ['TOTE-2'], orders: orders }),
    ] }), 'windows').cards.map(c => [c.spot, c.word, c.tone, c.reason]);
    eq(at(move('in_transit')), [['SMN_S1', 'ARRIVED', 'green', ''], ['SMN_S2', 'CLEARED · ROBOT COMING', 'plain', '']],
        'state: a full ARRIVED, green; a cleared cart whose move a robot has, CLEARED · ROBOT COMING, owed nothing');
    eq(at(move('queued'))[1], ['SMN_S2', 'CLEARED · WAITING TO MOVE', 'plain', ''], 'state: a cleared cart whose move has no robot waits');
    eq(at([])[1], ['SMN_S2', '', 'plain', ''], 'state: a cart that waits for nothing has none');
}

// ── the unloader: one list, one red per stopped press ──
{
    const windows = [
        // SMN_B2's row carries its count (display_uop); SMN_B4's, from an
        // older Core, none. The tile's own count (uop) is the line seat's.
        bt(1, 'SMN_B2', { role: 'consume', parts: ['PART-K'], bin: Object.assign(FULLBIN('PART-K', 'TOTE-2'), { display_uop: 1027 }),
            uop: 180, carriers: ['TOTE-2', 'KD-1'] }),
        bt(2, 'SMN_B4', { role: 'consume', parts: ['PART-L'], bin: FULLBIN('PART-L', 'KD-1'), uop: 1250, carriers: ['KD-1'] }),
        bt(3, 'SMN_B3', { role: 'consume', parts: ['PART-L'], bin: EMPTYBIN('KD-1'), carriers: ['KD-1'] }),
        bt(4, 'SMN_B5', { role: 'consume', parts: ['PART-L'], bin: NOBIN, carriers: ['KD-1'] }),
    ];
    const serves = [
        row('PART-K', 400, { cell: 'PRESS-1', node: 'PLN_A1', role: 'produce', carriers: ['TOTE-2'], rides: ['TOTE-2'], capacity_uop: 400, waiting: true }),
        row('PART-K', 120, { cell: 'PRESS-1', node: 'PLN_A4', role: 'produce', carriers: ['TOTE-2'], rides: ['TOTE-2'], capacity_uop: 400 }),
        row('PART-L', 85, { cell: 'PRESS-2', node: 'PLN_A9', role: 'produce', carriers: ['KD-1'], rides: ['KD-1'], capacity_uop: 300 }),
    ];
    const empties = { group: 'EMPTY-SUPER', rows: [{ bin_type: 'TOTE-2', have: 0, spots: 1 }, { bin_type: 'KD-1', have: 2, spots: 1 }] };
    const b = B({ station: { name: 'Unloader' }, nodes: windows, serves: serves, empties: empties });
    const w = zone(b, 'windows');
    eq(w.cards.map(c => [c.spot, c.word, c.headline, c.reason, c.tone, !!c.change]), [
        ['SMN_B3', 'NOW', 'KD-1 · empty', 'Change to TOTE-2', 'red', true],
        ['SMN_B2', 'ARRIVED', 'PART-K · 1,027', 'Send back TOTE-2', 'green', false],
        ['SMN_B4', 'ARRIVED', 'PART-L', 'Change to TOTE-2', 'green', true],
    ], 'unloader: one card per cart in three lines: the spot and its state (NOW, ARRIVED); what is on the cart (a full: ' +
        'its part and the count of its row, display_uop, none where the row carried none; an empty: its type and "empty"); ' +
        'the instruction, a change marked. One red per stopped press, the first cart in the walk (an empty first) whose ' +
        'send-back bin it needs; red first. (Changed 2026-11-10: the bin type was the headline, the part and the tile count ' +
        '(0 at a window) rode the spot line, and "at <spot> · " led the reason.)');
    eq(w.cards.every(c => c.window), true, 'every cart at a window is a window card');
    eq(w.cards.filter(c => [c.word, c.headline, c.reason].join(' ').indexOf('at ' + c.spot) !== -1), [],
        'no window card names its spot but on its first line (no "at <spot>")');
    eq(w.cards.map(c => !!c.flash), [false, true, true], 'an arrived full pulses (flash); an empty cart does not');
    eq(b.presses.tiles.map(p => [p.cell, p.node, p.words, p.bin, p.part, p.ready, p.red]), [
        ['PRESS-1', 'PLN_A1', 'full', 'TOTE-2', 'PART-K', false, true],
        ['PRESS-2', 'PLN_A9', '85 of 300', 'KD-1', 'PART-L', true, false],
        ['PRESS-1', 'PLN_A4', '120 of 400', 'TOTE-2', 'PART-K', false, false],
    ], 'presses: closest to full first; red only when full and a red cart fixes it');
    eq(b.presses.empties, { group: 'EMPTY-SUPER', open: 1, lines: [{ bin: 'TOTE-2', words: 'none' }, { bin: 'KD-1', words: '2 ready' }] },
        'Empties: a line per bin type in words ("none" for a type the group holds none of), the open spots once');
    eq(b.words, ['2 arrived', '3 at the windows', 'PRESS-1 full'], 'top line: the fulls arrived, the carts, and the press that is full');
    eq(w.cards.map(c => c.act.kind), ['push-empty', 'unload', 'unload'],
        'unloader windows (the old slot grid): an empty opens the empty-cart panel, a full the CLEAR');
    eq(w.cards[1].act, { kind: 'unload', node: 1, saw: SAW_FULL, carriers: ['TOTE-2', 'KD-1'], discarding: 180, leavesBare: false, lit: { bin_type: 'TOTE-2' }, cart: 'TOTE-2' },
        'a full\'s CLEAR: its carriers and its count, the waiting press\'s bin lit');
    // One bin type at the station: no "Send back" / "Send it".
    const one = B({ station: {}, nodes: [windows[1], windows[2]], serves: [serves[2]], empties: empties });
    eq(zone(one, 'windows').cards.map(c => c.reason), ['', ''], 'one bin type at the station: no send-back note (ARRIVED stands alone on an arrived full)');
    // The Empties lines are the served presses' bin types: a type the group
    // holds that no served press uses gets no line.
    const extra = { group: 'EMPTY-SUPER', rows: empties.rows.concat([{ bin_type: 'TOTE-9', have: 6, spots: 1 }]) };
    eq(B({ station: {}, nodes: windows, serves: serves, empties: extra }).presses.empties.lines.map(l => l.bin), ['TOTE-2', 'KD-1'],
        'Empties: no line for a type no served press uses');
    // A press whose part rides two bin types (row.rides): the tile names both,
    // an empty of either is ready, the Empties tile has a line for each, and a
    // cart of either goes back as it is.
    const both = [row('PART-K', 400, { cell: 'PRESS-1', node: 'PLN_A1', role: 'produce', carriers: ['KD-1', 'TOTE-2'],
        rides: ['KD-1', 'TOTE-2'], capacity_uop: 400, waiting: true })];
    const secondReady = { group: 'EMPTY-SUPER', rows: [{ bin_type: 'TOTE-2', have: 1, spots: 1 }, { bin_type: 'KD-1', have: 0, spots: 1 }] };
    const two = B({ station: {}, nodes: windows, serves: both, empties: secondReady });
    eq(two.presses.tiles.map(p => [p.bin, p.ready]), [['KD-1 or TOTE-2', true]],
        'presses: a part on two bin types names both, and an empty of the second is ready');
    eq(two.presses.empties.lines, [{ bin: 'KD-1', words: 'none' }, { bin: 'TOTE-2', words: '1 ready' }],
        'Empties: a line for each bin type a served press rides');
    eq(zone(two, 'windows').cards.map(c => [c.spot, c.reason]).sort(), [['SMN_B2', 'Send back TOTE-2'],
        ['SMN_B3', 'Send it'], ['SMN_B4', 'Send back KD-1']],
        'a cart of either type the waiting press rides goes back as it is: no "Change to"');
    // Stopped (full, no empty ready of either type): the first cart whose
    // send-back bin it rides is its red, sent back as it is.
    const noneReady = { group: 'EMPTY-SUPER', rows: [{ bin_type: 'TOTE-2', have: 0, spots: 1 }, { bin_type: 'KD-1', have: 0, spots: 1 }] };
    const stopped = B({ station: {}, nodes: windows, serves: both, empties: noneReady });
    eq([zone(stopped, 'windows').cards.filter(c => c.tone === 'red').map(c => [c.spot, c.word, c.reason]),
        stopped.presses.tiles.map(p => p.red)], [[['SMN_B3', 'NOW', 'Send back KD-1']], [true]],
        'a stopped press on two bin types: its red is the first cart of either, sent back as it is');
    // A stage-1 unloader: no Empties tile, no note.
    const st1 = B({ station: {}, nodes: [bt(1, 'ST1', { role: 'consume', bin: FULLBIN('PART-A'), leavesBare: true })], serves: [], empties: empties });
    eq([st1.presses.empties, zone(st1, 'windows').cards[0].reason, zone(st1, 'windows').cards[0].act.leavesBare], [null, '', true],
        'stage 1: no Empties tile (its group is stage 2\'s windows), no note, Full off');
    // A held partial (main's partial home): its note says whose and since when,
    // and its tap is UNLOAD and COUNT, not the CLEAR.
    const heldBin = Object.assign({}, FULLBIN('PART-K', 'TOTE-2'), { held_since: '2026-10-18T10:00:00Z', held_for: 'P400', held_uop: 120 });
    const held = B({ station: {}, nodes: [bt(9, 'SMN_09', { role: 'consume', parts: ['PART-K'], bin: heldBin, carriers: ['TOTE-2'] })], serves: [] },
        { when: () => '10:00' });
    const hc = zone(held, 'windows').cards[0];
    eq([hc.reason, hc.act.kind, hc.act.heldFor, hc.act.count, hc.act.stageTwo], ['Partial · held for P400 · since 10:00', 'unload-held', 'P400', 120, false],
        'a held partial at a window: held for its line since its arrival; the tap is UNLOAD and COUNT with the count Core holds');
    eq([hc.tone, !!hc.flash], ['plain', false], 'a held partial is no full to unload: plain, no pulse');
    eq([hc.word, hc.headline], ['', 'PART-K · 120'], 'a held partial: no state; its part and its declared count (held_uop, from a Core that sends no display_uop)');
    // The same partial on a pulled-directly stage-2 window (SPR's pair, produce
    // and takes_bare): the held card, its act the stage 2's PARTIAL OFF · EMPTY
    // ON (stageTwo).
    const s2 = bt(10, 'ULN_09', { role: 'produce', parts: ['PART-K'], bin: heldBin, carriers: ['TOTE-2'], pulledDirectly: true });
    s2.loader.takes_bare = true;
    const held2 = B({ station: {}, nodes: [s2], serves: [] }, { when: () => '10:00' });
    const hc2 = zone(held2, 'windows').cards[0];
    eq([hc2.reason, hc2.act.kind, hc2.act.heldFor, hc2.act.count, hc2.tone, hc2.act.stageTwo],
        ['Partial · held for P400 · since 10:00', 'unload-held', 'P400', 120, 'plain', true],
        'a held partial on a stage-2 window: the held card, its act PARTIAL OFF · EMPTY ON');
    const none =B({ station: {}, nodes: [windows[3]], serves: [] });
    eq([zone(none, 'windows').count, zone(none, 'windows').empty, none.words], [0, 'No bin at any window.', ['nothing at the windows']],
        'no cart at any window: one quiet line');
}

// ── tote heights: the assignment, the spot line, the panels' choices ──
{
    const T = (on, per) => ({ occupied: true, payload_code: '', stocked: false, bin_type_code: 'TOTE-1',
        totes_on_cart: on, totes_per_layer: per });
    eq([T(24, 8), T(26, 8), T(0, 8), T(null, 8), { occupied: true, bin_type_code: 'KD-1' }].map(M.heightLabel),
        ['3 high', '3 high + 2', 'tops & bottoms', 'Unknown', ''],
        'the spot line\'s height: "3 high" on an exact multiple, "3 high + 2" over, "tops & bottoms" at 0, ' +
        '"Unknown" with no number, nothing for a type with no totes per layer');
    eq([0, 1, 3].map(M.heightWords), ['tops & bottoms', '1 high', '3 high'], 'heightWords: one spelling of a height');
    // clearHighlight's rungs with heights.
    const cart = b => bt(1, 'SMN_C1', { role: 'consume', bin: b });
    eq(M.clearHighlight(Object.assign({ assignment: { bin_type: 'TOTE-1', layers: 3 } }, cart(T(16, 8))), []),
        { bin_type: 'TOTE-1', layers: 3 }, 'clearHighlight: the assignment, its height with it');
    eq(M.clearHighlight(cart(T(24, 8)), []), { bin_type: 'TOTE-1', layers: 3 },
        'clearHighlight: like for like, a tote cart at its own height');
    eq(M.clearHighlight(cart(T(26, 8)), []), { bin_type: 'TOTE-1' },
        'clearHighlight: like for like, a cart over a whole layer names no height');
    // The panels' choices: a type the group wants heights of shows its plain
    // name (no layers) and each wanted height; any other type its one choice.
    const view = { empties: { group: 'G', rows: [{ bin_type: 'TOTE-1', have: 1, spots: 0 },
        { bin_type: 'TOTE-1', layers: 3, have: 1, want: 2, spots: 0 }, { bin_type: 'TOTE-1', layers: 5, have: 0, want: 1, spots: 0 },
        { bin_type: 'KD-1', have: 0, spots: 0 }] } };
    const choices = M.clearChoices(view, ['TOTE-1', 'KD-1']);
    eq(choices.map(M.choiceLabel), ['TOTE-1', 'TOTE-1 · 3 high', 'TOTE-1 · 5 high', 'KD-1'],
        'the CLEAR choices: the bin\'s name and each wanted height; a type with no heights keeps its one');
    eq(choices.map(c => c.layers), [undefined, 3, 5, undefined],
        'the plain type posts no layers on every window, and no tops & bottoms where the group has no row');
    eq(choices.map(c => M.isLit(c, { bin_type: 'TOTE-1', layers: 3 })), [false, true, false, false], 'the assignment lights its height');
    eq(choices.map(c => M.isLit(c, { bin_type: 'TOTE-1' })), [true, false, false, false],
        'a type with no height named lights the plain type');
    // A group with a "Tops & bottoms" row: that choice, last, the only one to declare 0.
    const withRow = { empties: { group: 'G', rows: view.empties.rows.concat([{ bin_type: 'TOTE-1', layers: 0, have: 0, want: 1, spots: 0 }]) } };
    const rowChoices = M.clearChoices(withRow, ['TOTE-1']);
    eq(rowChoices.map(M.choiceLabel), ['TOTE-1', 'TOTE-1 · 3 high', 'TOTE-1 · 5 high', 'TOTE-1 · tops & bottoms'],
        'a group with a tops & bottoms row: the plain type, each height, and tops & bottoms');
    eq(rowChoices.map(c => c.layers), [undefined, 3, 5, 0], 'only tops & bottoms declares 0');
    eq(rowChoices.map(c => M.isLit(c, { bin_type: 'TOTE-1', layers: 0 })), [false, false, false, true],
        'an assignment of tops & bottoms lights it');
    eq(choices.map(c => M.isLit(c, { bin_type: 'KD-1' })), [false, false, false, true], 'a type with one button lights it');
    eq(M.clearChoices({}, ['TOTE-1']), [{ bin_type: 'TOTE-1' }], 'no group line (a Core that sends none): today\'s one choice');

    // The board: the assignment is the window's send-back note, the cart's
    // height rides its spot line, and the Empties tile says each height small.
    const win = Object.assign(bt(1, 'SMN_C1', { role: 'consume', parts: ['PART-K'], bin: Object.assign(T(16, 8),
        { payload_code: 'PART-K', stocked: true, bin_type_code: 'KD-1', totes_on_cart: null, totes_per_layer: null }),
    uop: 40, carriers: ['TOTE-1', 'KD-1'] }), { assignment: { bin_type: 'TOTE-1', layers: 3 } });
    const empty = bt(2, 'SMN_C2', { role: 'consume', parts: ['PART-K'], bin: T(26, 8), carriers: ['TOTE-1', 'KD-1'] });
    const serves = [row('PART-K', 10, { cell: 'PRESS-1', node: 'PLN_1', role: 'produce', carriers: ['TOTE-1'], rides: ['TOTE-1'], capacity_uop: 100 })];
    const b = B({ station: {}, nodes: [win, empty], serves: serves, empties: view.empties });
    const w = zone(b, 'windows');
    const byspot = {};
    w.cards.forEach(c => { byspot[c.spot] = [c.headline, c.reason, c.act.lit, !!c.change]; });
    eq(byspot.SMN_C1, ['PART-K', 'Change to TOTE-1 · 3 high', { bin_type: 'TOTE-1', layers: 3 }, true],
        'a KD cart assigned TOTE-1 at 3 high: the instruction says so, a change, and its CLEAR lights it');
    eq(byspot.SMN_C2, ['TOTE-1 · empty · 3 high + 2', 'Send it', { bin_type: 'TOTE-1' }, false],
        'an empty tote cart over a layer: its type, "empty" and its height on the headline; like for like names no height');
    const tall = Object.assign(bt(3, 'SMN_C3', { role: 'consume', parts: ['PART-K'], bin: Object.assign(T(16, 8),
        { payload_code: 'PART-K', stocked: true }), uop: 30, carriers: ['TOTE-1', 'KD-1'] }), { assignment: { bin_type: 'TOTE-1', layers: 5 } });
    const c3 = zone(B({ station: {}, nodes: [tall], serves: serves, empties: view.empties }), 'windows').cards[0];
    eq([c3.headline, c3.reason, c3.change], ['PART-K', 'Change to TOTE-1 · 5 high', true],
        'a tote cart at 2 high assigned 5 high: a change, said with its height');
    eq(b.presses.empties.lines.map(l => [l.bin, l.words, !!l.small]),
        [['TOTE-1', '1 ready', false], ['TOTE-1 · 3 high', '1 of 2', true], ['TOTE-1 · 5 high', '0 of 1', true]],
        'Empties: per height, small, where the plant set layer wants');
}

// ── bins not known: the board claims nothing about what stands at a spot ──
{
    const homes = [
        bt(1, 'SMN_H1', { parts: ['PART-A'], dedicated: true, operator: true,
            buffer: [{ node: 'LDR.SMN_F1', state: 'unknown' }] }),
        bt(2, 'SMN_H2', { parts: ['PART-B'], dedicated: true, operator: true }),
    ];
    homes[1].supply_refusals = { 'PART-B': { refused_at: '2026-10-17T10:00:00Z' } };
    homes[0].orders = [ord(7, 'delivered', { payload_code: 'PART-A', delivery_node: 'SMN_H1' })];
    const serves = [row('PART-A', 0, { cell: 'CELL-1' }), row('PART-B', 40, { cell: 'CELL-1' })];
    const b = B({ station: { name: 'L' }, nodes: homes, serves: serves, bins: { known: false } }, { partialsOpen: true });
    eq([zone(b, 'load').cards.length, zone(b, 'load').count, zone(b, 'load').empty], [0, '', 'Could not look'],
        'bins not known: no Load card (a delivered order would offer one today), and "Could not look", not "Nothing to load"');
    eq(zone(b, 'refused').cards.length, 1, 'bins not known: No parts available stays (a refusal reads no bin)');
    eq([zone(b, 'partials').cards.length, zone(b, 'partials').empty], [0, 'Could not look'],
        'bins not known: an opened Clear partials says "Could not look"');
    eq(b.words.some(w => / to load$/.test(w)), false, 'bins not known: the top line counts no Load cards');
    eq(b.cells.failed, false, 'bins not known: the cells row stays');
    const known = B({ station: { name: 'L' }, nodes: homes, serves: serves, bins: { known: true } });
    eq([zone(known, 'load').cards.length, zone(known, 'load').empty], [1, ''], 'bins known: the Load card as before');

    const carts = [bt(1, 'SMN_C1', { role: 'consume', bin: undefined, carriers: ['TOTE-1'] })];
    const u = B({ station: {}, nodes: carts, serves: [], bins: { known: false } });
    eq([zone(u, 'windows').cards.length, zone(u, 'windows').count, zone(u, 'windows').empty], [0, '', 'Could not look'],
        'bins not known: no cart at the windows, "Could not look", not "No cart at any window"');
    eq(u.words.some(w => /at the windows$/.test(w)), false, 'bins not known: the top line says nothing at the windows');
}

// ── the board bar, where the old payload board drew it ──
{
    const bar = nodes => B({ station: {}, nodes: nodes, serves: [] }).bar;
    eq(bar([bt(1, 'SMN_A1', { bin: NOBIN, outbound: 'FG' })]).buttons.map(x => [x.label, x.enabled, x.act]),
        [['Request empty', true, { kind: 'request-empty', node: 1, saw: [] }]],
        'board bar: Request empty alone, sentence case, whatever outbound the loader has');
    eq(bar([bt(1, 'SMN_A1', { bin: EMPTYBIN('') })]).buttons.map(x => [x.label, x.enabled]), [['Request empty — bin at node', false]],
        'board bar: greyed with a bin parked');
    eq(bar([bt(1, 'SMN_A1', { dedicated: true })]), null, 'board bar: not on a home board');
    eq(bar([bt(1, 'ULN_1', { role: 'consume' }), bt(2, 'ULN_2', { role: 'consume' })]), null, 'board bar: not on a shared unloader');
    eq(bar([bt(1, 'ULN_M1', { role: 'consume', parts: ['PART-B', 'PART-A'], bin: NOBIN, operator: true }),
        bt(2, 'SMN_M2', { bin: NOBIN })]).buttons[0].act, { kind: 'request-full', node: 1, payload: 'PART-A', saw: [] },
    'board bar: Request full with the first part the board lists');
}

// ── a shared-window produce loader: one card listing the parts called for ──
{
    const win = bt(1, 'SMN_A1', { parts: ['PART-A', 'PART-B', 'PART-C'], bin: EMPTYBIN(''), operator: true });
    const b = B({ station: {}, nodes: [win], serves: [row('PART-B', 0, { cell: 'C2' }), row('PART-A', 50, { cell: 'C1' })] });
    const c = zone(b, 'load').cards;
    eq([c.length, c[0].headline, c[0].also, c[0].tone, c[0].reason, c[0].act.codes],
        [1, 'PART-B', ['PART-A', 'PART-C'], 'red', 'C2 out', ['PART-B', 'PART-A', 'PART-C']],
        'a shared-window produce loader: one card, the parts called for in coverage order, the first lit');
}

// ── alarms ──
{
    const b = B({ station: {}, nodes: [bt(1, 'SMN_1', { dedicated: true, bin: FULLBIN('PART-A'), alarm: 'Counts are piling up' }),
        bt(2, 'SMN_2', { dedicated: true, parts: ['PART-B'], bin: EMPTYBIN(''), alarm: 'Contained' })], serves: [] });
    eq(zone(b, 'load').cards.map(c => [c.spot, c.note, c.act.kind]),
        [['SMN_2', 'Contained', 'load'], ['SMN_1', 'Counts are piling up', 'modal']],
        'an alarm is its card\'s note; a tile with no card of its own gets one in the first zone, opening the node modal');
}

// An unloader's full asked of Core and not answered: the server's sentence is
// the window card's note, so the board never shows the ask as nothing at all.
{
    const PENDING = 'Request sent: PART-A';
    const b = B({ station: {}, nodes: [bt(1, 'SMN_U1', { role: 'consume', parts: ['PART-A'], bin: NOBIN, askPending: PENDING })], serves: [] });
    eq(zone(b, 'windows').cards.map(c => c.note), [PENDING], 'a pending U1 ask is the window card note');
}

// The last press at a window, in the server's words. One that waits for Core is
// its card's reason, and the card is not lit; Core's refusal is its note, in
// amber, before a note it has already. A window with no card gets one.
{
    const waits = what => ({ text: what + ' sent, waiting for Core since 10:42' });
    const REFUSED = { text: 'CLEAR refused: the bin changed', refused: true };
    const said = c => [c.spot, c.tone, c.word, c.reason, c.note || '', !!c.warn, c.act.kind];
    const load = B({ station: {}, nodes: [bt(1, 'SMN_1', { dedicated: true, parts: ['PART-B'], bin: EMPTYBIN(''), press: waits('LOAD') }),
        bt(2, 'SMN_2', { dedicated: true, bin: FULLBIN('PART-A'), press: REFUSED, askPending: 'Request sent: PART-A' })], serves: [] });
    eq(zone(load, 'load').cards.map(said), [
        ['SMN_1', 'plain', '', waits('LOAD').text, '', false, 'load'],
        ['SMN_2', 'plain', '', '', REFUSED.text + ' · Request sent: PART-A', true, 'modal'],
    ], 'a press waiting for Core, and one Core refused beside another note');

    const off = B({ station: {}, nodes: [bt(1, 'SMN_U1', { role: 'consume', parts: ['PART-A'], bin: FULLBIN('PART-A'), press: waits('CLEAR') }),
        bt(2, 'SMN_U2', { role: 'consume', parts: ['PART-A'], bin: FULLBIN('PART-A'), press: REFUSED })], serves: [] });
    eq(zone(off, 'windows').cards.map(c => said(c).concat(!!c.flash)), [
        ['SMN_U1', 'plain', '', waits('CLEAR').text, '', false, 'unload', false],
        ['SMN_U2', 'green', 'ARRIVED', '', REFUSED.text, true, 'unload', true],
    ], 'at an unloader: a CLEAR out stops the card pulsing, a refused one leaves it lit');

    const out = B({ station: {}, nodes: [bt(1, 'SMN_1', { dedicated: true, parts: ['PART-B'], bin: EMPTYBIN(''), press: waits('LOAD') })],
        serves: [row('PART-B', 0, { cell: 'CELL-1' })] });
    eq(zone(out, 'load').cards.map(said), [['SMN_1', 'red', 'NOW', 'CELL-1 out', waits('LOAD').text, false, 'load']],
        'a red card keeps its reason, the press in its note');
}

// The last request made at a window, in the server's words. The bar says the one
// made from it; a card's own state stands, the request in its note.
{
    const OUT = { text: 'REQUEST EMPTY sent, waiting for Core since 10:42' };
    const NO = { text: 'REQUEST EMPTY refused: every window is spoken for', refused: true };
    const said = c => [c.spot, c.tone, c.word, c.reason, c.note || '', !!c.warn, c.act.kind];
    const shared = B({ station: {}, nodes: [bt(1, 'SMN_A1', { bin: NOBIN, operator: true, request: OUT }), bt(2, 'SMN_A2', { bin: EMPTYBIN(''), operator: true, request: NO })],
        serves: [row('PART-A', 0, { cell: 'C1' })] });
    eq([shared.bar.says, shared.bar.buttons[0].enabled], [OUT, true], 'the bar says the request made from it waits, and can be pressed');
    eq(zone(shared, 'load').cards.map(said), [['SMN_A2', 'red', 'NOW', 'C1 out', NO.text, true, 'load']],
        'a request refused at another window is in its card\'s note, and the card keeps its state and its tap');
    const home = B({ station: {}, nodes: [bt(1, 'SMN_1', { dedicated: true, bin: EMPTYBIN(''), request: OUT })], serves: [row('PART-A', 0, { cell: 'C1' })] });
    eq([home.bar, zone(home, 'load').cards.map(said)], [null, [['SMN_1', 'red', 'NOW', 'C1 out', OUT.text, false, 'load']]],
        'with no bar the first window\'s request is in its card\'s note');
}

// ── Show all: every tile in the plant's order ──
{
    const nodes = [bt(1, 'SMN_1', { dedicated: true, bin: FULLBIN('PART-A') }), bt(2, 'SMN_2', { dedicated: true, parts: ['PART-B'], bin: EMPTYBIN('') })];
    const b = B({ station: {}, nodes: nodes, serves: [] });
    eq([b.tileCount, b.all.map(c => [c.spot, c.spotWords, c.act.kind])], [2, [['SMN_1', 'holds a full bin', 'modal'], ['SMN_2', 'holds an empty bin', 'load']]],
        'Show all: every tile in order, the same card where it has one, else a plain card opening the node modal');
}

// ═════════════════════════════════════════════════════════════════════════════
// Fit
// ═════════════════════════════════════════════════════════════════════════════

eq([999, 1000, 1024, 1359, 1360, 1799, 1800, 1920].map(M.columnsFor), [2, 3, 3, 3, 4, 4, 5, 5],
    'columns: 2 under 1000, 3 from 1000 (a 10-inch tablet at 1024), 4 from 1360, 5 from 1800 (changed: 2 under 1100, 3, 4 from 1700)');

// The proofs' strings: as dense as a real part or bin code gets (capitals and
// digits, no spaces to spare), synthetic.
const PART18 = 'PART-3184-27QX2C06';
const BIN19 = 'TOTE 52 x 61 BIN-XQ';
eq([PART18.length, BIN19.length], [18, 19], 'the proofs\' strings are 18 and 19 characters');
const card = (o) => Object.assign({ spot: 'SMN_A13', spotWords: 'holds an empty', spotCode: 'KD-1', headline: PART18, tone: 'plain' }, o || {});
const zoneOf = (cards, o) => Object.assign({ cards: cards }, o || {});
const nCards = (n, o) => Array.from({ length: n }, () => card(o));
const WIDTHS = [1000, 1024, 1280, 1359, 1360, 1799, 1800, 1920];
const HEIGHTS = { 1000: 540, 1024: 540, 1280: 800, 1359: 800, 1360: 800, 1799: 1000, 1800: 1000, 1920: 1080 };

// The clip proofs: wherever fitBoard lands, an 18-character part on a card
// (numbered or not) fits whole, and so do a window card's lines: the part and
// its count, and a 19-character bin code in its instruction.
WIDTHS.forEach(function (w) {
    [card(), card({ number: 3 }), { window: true, spot: 'SMN_A13', tone: 'green', word: 'ARRIVED', headline: PART18 + ' · 1,027',
        reason: 'Change to ' + BIN19 }]
        .forEach(function (c, k) {
            const f = M.fitBoard({ width: w, height: HEIGHTS[w] }, 0, [zoneOf([c])], false);
            eq(M.cardFits(c, f.step, M.cardInnerWidth(w, f.columns, !!c.number)), true,
                'clip proof ' + ['part', 'numbered part', 'window card'][k] + ' at ' + w + ' px, ' + f.columns + ' columns, step ' + f.step);
        });
});
// At every step a board can be asked for and every column count, a card that
// does not fit steps the board down; the smallest step always fits the
// numbered part at the narrowest width of each column count.
const SMALLEST = M.STEPS.length - 1;
[2, 3, 4, 5].forEach(function (cols) {
    const w = { 2: 800, 3: 1000, 4: 1360, 5: 1800 }[cols];
    eq(M.cardFits(card({ number: 1 }), SMALLEST, M.cardInnerWidth(w, cols, true)), true,
        'clip proof: the smallest step fits the numbered 18-character part at the narrowest ' + cols + '-column width');
});
// The 18-character part keeps three columns at 1000 px; what the smallest step
// cannot hold at three columns takes a column back (the reason's and the
// window card's pins, below).
{
    eq(M.fitBoard({ width: 1000, height: 540 }, 0, [zoneOf([card()])], false).columns, 3, 'the 18-character part keeps three columns at 1000 px');
}
// The cell tile: the longest part with "1,027 left" side by side, or the count
// under the bar, never clipped, at every width.
WIDTHS.forEach(function (w) {
    const r = { tiles: [1, 2, 3, 4, 5, 6].map(i => ({ cell: 'CELL-' + i, rows: [{ part: PART18, words: '1,027 left' }], hidden: 0 })), more: 1 };
    const L = M.statusRowLayout(r, w);
    const tileW = (w - 2 * M.GEOM.padX - (L.columns - 1) * M.GEOM.tileGap) / L.columns - M.GEOM.tilePad;
    const need = L.countUnder ? Math.max(M.textWidth(PART18, 14), M.textWidth('1,027 left', 13))
        : M.textWidth(PART18, 14) + 8 + M.textWidth('1,027 left', 13);
    eq(tileW >= need, true, 'clip proof: the cell tile at ' + w + ' px (' + L.columns + ' a line, count ' + (L.countUnder ? 'under' : 'beside') + ')');
});
// The unloader's press tile carries the 19-character bin code whole.
WIDTHS.forEach(function (w) {
    const r = { tiles: [1, 2, 3, 4, 5].map(i => ({ cell: 'P' + i, node: 'PLN_A' + i, words: '1,027 of 1,300', bin: BIN19, part: PART18 })),
        more: 0, empties: { lines: [{ bin: BIN19, words: '6 ready' }], open: 2 } };
    const L = M.statusRowLayout(r, w);
    const tileW = (w - 2 * M.GEOM.padX - (L.columns - 1) * M.GEOM.tileGap) / L.columns - M.GEOM.tilePad;
    eq(tileW >= M.textWidth(BIN19, 24), true, 'clip proof: the press tile\'s 19-character bin code at ' + w + ' px');
});

// A large loader's day, synthetic: 5 cells, 22 homes, 9 buffer spots, 2
// refusals, nothing to load, the buffer folded; its parts are 14 characters.
{
    const DAY14 = 'PART1-Q7X2C.06';
    const dayCard = o => card(Object.assign({ headline: DAY14 }, o || {}));
    const status = M.statusRowLayout({ tiles: [1, 2, 3, 4, 5].map(i => ({ cell: 'CELL-' + i, rows: [{ part: DAY14, words: '212 left' }, { part: DAY14, words: '' }], hidden: 0 })), more: 0 }, 1280);
    const zones = [zoneOf([]), zoneOf([dayCard(), dayCard()]), zoneOf([], { folded: true })];
    eq(M.fitBoard({ width: 1280, height: 800 }, status.height, zones, false), { step: 0, columns: 3, shown: [0, 2, 0], rowsPerTile: 4 },
        'fit: the large day at 1280 x 800, the largest step');
    eq(M.fitBoard({ width: 1024, height: 768 }, M.statusRowLayout({ tiles: [1, 2, 3, 4, 5].map(i => ({ cell: 'CELL-' + i,
        rows: [{ part: DAY14, words: '212 left' }], hidden: 0 })), more: 0 }, 1024).height, zones, false).columns, 3,
    'fit: the large day at 1024 x 768, three columns (changed: two)');
    // The buffer full of partials, red, nine cards.
    const red = [zoneOf([]), zoneOf([dayCard(), dayCard()]), zoneOf(Array.from({ length: 9 }, (x, i) => dayCard({ number: i + 1 })), { openedByBoard: true })];
    const f = M.fitBoard({ width: 1280, height: 800 }, status.height, red, false);
    eq([f.step, f.shown[0], f.shown[1], f.shown[2] >= 1], [2, 0, 2, true],
        'fit: nine red-buffer cards at 1280 x 800 step down; the opened partials keep their first card');
}
// A one-cell day: one cell with five rows, three Load cards; its parts are 18
// characters in four groups.
{
    const ROW18 = 'PRTY 7Q218 B XYZ12';
    const status = M.statusRowLayout({ tiles: [{ cell: 'CELL-H', rows: [1, 2, 3, 4].map(() => ({ part: ROW18, words: '1,027 left' })), hidden: 1 }], more: 0 }, 1280);
    const hop = o => card(Object.assign({ headline: ROW18 }, o || {}));
    const f = M.fitBoard({ width: 1280, height: 800 }, status.height, [zoneOf([hop({ tone: 'red' }), hop({ tone: 'amber' }), hop()])], false);
    eq([f.step, f.shown], [0, [3]], 'fit: the one-cell day (one cell, five rows, three Load cards) at the largest step');
}
// Overflow: the last zone gives way first, plain cards only; coloured cards
// are never cut; a folded partials row is never cut.
{
    const load = zoneOf([card({ tone: 'red' }), card({ tone: 'amber' })].concat(nCards(10)));
    const refused = zoneOf(nCards(6));
    const folded = zoneOf([], { folded: true });
    const f = M.fitBoard({ width: 1024, height: 768 }, 150, [load, refused, folded], true);
    eq([f.step, f.shown[2]], [SMALLEST, 0], 'overflow: the smallest step; the folded partials stay one row');
    eq(f.shown[1] < 6 && f.shown[0] === 12 || f.shown[0] >= 2, true, 'overflow: the last zone gives way before the one above it');
    const all = M.fitBoard({ width: 1024, height: 400 }, 150, [zoneOf(nCards(4, { tone: 'red' }).concat(nCards(8))), zoneOf(nCards(8))], false);
    eq([all.shown[0] >= 4, all.shown[1]], [true, 0], 'overflow: a red card is never cut, even where the board cannot hold it');
    const opened = M.fitBoard({ width: 1024, height: 600 }, 150, [zoneOf(nCards(8)), zoneOf(nCards(9, { number: 1 }), { openedByBoard: true })], false);
    eq([opened.shown[1] >= 1, opened.shown[0] < 8], [true, true], 'overflow: opened by the board, the partials keep a card and the zone before gives way');
}
// A zone cut to no card keeps its "+N more" card: the fit counts its row, so a
// board that holds the red and amber cards and a cut zone's "+N more" only by
// showing fewer rows a cell tile does so (rows per tile is the last to give).
{
    const cells = { tiles: [1, 2, 3, 4, 5].map(i => ({ cell: 'CELL-' + i,
        rows: [1, 2, 3, 4].map(() => ({ part: 'PART-A', words: '212 left' })), hidden: 2 })), more: 0 };
    const statusAt = rows => M.statusRowLayout(cells, 1024, rows).height;
    eq(statusAt(4) > statusAt(2), true, 'status row: fewer rows a tile, a shorter row');
    // Nine red and amber cards (three rows at 1024 px) the fit may not cut.
    const lit = nCards(6, { tone: 'red' }).concat(nCards(3, { tone: 'amber' }));
    const zones = [zoneOf(lit.concat(nCards(12))), zoneOf(nCards(2)), zoneOf([], { folded: true })];
    const f = M.fitBoard({ width: 1024, height: 768 }, statusAt, zones, false);
    eq([f.step, f.shown[0] >= 9], [SMALLEST, true], 'overflow: Load keeps its red and amber; what fewer rows a tile free is drawn again');
    eq(f.rowsPerTile < M.MAX_TILE_ROWS, true, 'overflow: rows per tile give way when the zones cannot');
    eq(M.fitBoard({ width: 1024, height: 768 }, statusAt, [zoneOf(nCards(2))], false).rowsPerTile, M.MAX_TILE_ROWS,
        'rows per tile stay at four where the board fits');
}

// The fit draws every card row that fits: the buffer amber at 1024 x 768
// (Load empty, two refusals, six partials opened by the board) fits whole at
// the smallest step; a zone is never cut where cutting saves no height.
{
    const strip = Array.from({ length: 9 }, () => ({ node: 'S', state: 'partial' }));
    const zones = [zoneOf([], { tone: 'plain' }), zoneOf(nCards(2), { tone: 'plain' }),
        zoneOf(nCards(6, { number: 1 }), { tone: 'amber', openedByBoard: true, strip: strip })];
    const f = M.fitBoard({ width: 1024, height: 768 }, 140, zones, false);
    eq([f.step, f.shown], [SMALLEST, [0, 2, 6]], 'the amber buffer at 1024 x 768: every card drawn, nothing cut while it fits');
    const g = M.fitBoard({ width: 1024, height: 700 }, 140, zones, false);
    eq(g.shown[1] === 0 || g.shown[1] === 2, true, 'a zone of one row is cut whole or not at all');
    eq(g.shown[2] >= 1 && g.shown[1] === 2, true, 'two refusals in one row are not cut for nothing: the opened partials give way');
}

// An alarm note is never cut: it wraps, two lines at most at the step the
// board picks (a step where it needs three is one it does not fit), and a row
// of cards is as tall as its tallest card's lines.
{
    const NOTE = 'CARRIER-0007 staged 2h at SMN_U2, not bound — Record Count on the bin tab.';
    const b = B({ station: {}, nodes: [bt(1, 'SMN_U2', { role: 'consume', dedicated: true, parts: ['PART-A'],
        bin: FULLBIN('PART-A', 'TOTE-1'), uop: 60, carriers: ['TOTE-1'], alarm: NOTE })], serves: [] });
    eq(zone(b, 'windows').cards[0].note, NOTE, 'the alarm sentence is the card note, whole');
    const noted = card({ note: NOTE });
    const narrow = M.cardInnerWidth(1024, 2, false);
    const lines = step => Math.ceil(M.textWidth(NOTE, M.STEPS[step].note) / narrow);
    eq(M.STEPS.map((x, st) => M.cardFits(noted, st, narrow)), M.STEPS.map((x, st) => lines(st) <= 2),
        'a card fits a step only where its note takes two lines or fewer');
    const f = M.fitBoard({ width: 1024, height: 768 }, 0, [zoneOf([noted])], false);
    eq(lines(f.step) <= 2, true, 'the fit picks a step where the note takes two lines or fewer');
    const tall = M.fitBoard({ width: 1024, height: 768 }, 0, [zoneOf(nCards(2).concat([card({ note: NOTE + ' ' + NOTE + ' ' + NOTE })]))], false);
    eq(M.cardHeight(card({ note: NOTE + ' ' + NOTE + ' ' + NOTE }), tall.step, narrow) > M.STEPS[tall.step].card, true,
        'a note too long for two lines at the smallest step makes its card taller, never cut');
}

// A card's reason and its "Also" parts wrap and are never cut: the fit counts
// their lines, and a step where either needs three is one the card does not
// fit.
{
    const inner = M.cardInnerWidth(1024, 3, false);
    const load = card({ tone: 'red', word: 'NOW', reason: 'CELL-1 out' });
    eq(M.STEPS.map((s, st) => [M.reasonLines(load, st, inner), M.cardHeight(load, st, inner)]), M.STEPS.map(s => [1, s.card]),
        'a short reason: one line, the step\'s card');
    const long = card({ tone: 'red', word: 'NOW', reason: 'Pull the full · partial from SMN_P12 · then load PART-3184' });
    eq(M.STEPS.map((s, st) => M.cardFits(long, st, inner)), [false, false, false, false],
        'a reason that needs three lines at three columns fits no step there');
    const f = M.fitBoard({ width: 1024, height: 768 }, 0, [zoneOf([long])], false);
    eq([f.columns, M.reasonLines(long, f.step, M.cardInnerWidth(1024, f.columns, false)) <= 2], [2, true],
        'the fit takes a column back rather than cut the reason');
    const also = card({ headline: 'PART-3', also: ['PART-3184-27QX2C90', 'PART-3184-27QX2C91'] });
    eq([M.alsoLines(also, inner), M.cardHeight(also, 2, inner) > M.STEPS[2].card], [2, true], 'the "Also" parts wrap to two lines, counted');
}

// A window card's three lines (windowCards: the spot and the cart's state,
// what is on the cart, the instruction) are never cut. At 1024 px, three
// columns: a typical arrived full is one line each, no taller than the step's
// card; a long part with its count wraps at the large steps and is one line at
// the compact ones; CLEARED · ROBOT COMING wraps beside its spot; an
// instruction too long for two lines fits no step there, and the fit takes a
// column back rather than cut it.
{
    const inner = M.cardInnerWidth(1024, 3, false);
    const win = o => Object.assign({ window: true, spot: 'SMN_01', tone: 'green', word: 'ARRIVED', headline: 'PART-K · 40',
        reason: 'Send back TOTE-2' }, o || {});
    eq(M.STEPS.map((s, st) => [M.cardFits(win(), st, inner), M.cardHeight(win(), st, inner)]), M.STEPS.map(s => [true, s.card]),
        'window card: a typical arrived full fits every step, no taller than the step\'s card');
    const hk = win({ headline: 'LK41 5019 A PIA27 · 240', reason: 'Change to TOTE-2415 · 3 high' });
    eq(M.STEPS.map((s, st) => [M.cardFits(hk, st, inner), M.headlineLines(hk, st, inner)]), [[true, 2], [true, 2], [true, 1], [true, 1]],
        'window card: a long part and its count wrap at the large steps, whole at the compact ones');
    eq(M.cardHeight(hk, 3, inner), M.STEPS[3].card, 'window card: at the compact step it is no taller than the step\'s card');
    const cleared = win({ tone: 'plain', word: 'CLEARED · ROBOT COMING', headline: 'TOTE-2415 · empty', reason: '' });
    eq(M.STEPS.map((s, st) => [M.cardFits(cleared, st, inner), M.stateLines(cleared, st, inner)]), [[true, 2], [true, 2], [true, 2], [true, 1]],
        'window card: a long state wraps beside its spot, and fits');
    const long = win({ reason: 'Send back TOTE-2415 · for ZONE-45 · Send back TOTE-2415 · for ZONE-45' });
    eq(M.STEPS.map((s, st) => M.cardFits(long, st, inner)), [false, false, false, false],
        'window card: an instruction that needs three lines fits no step at three columns');
    const f = M.fitBoard({ width: 1024, height: 768 }, 48, [zoneOf([long])], false);
    eq([f.columns, M.cardFits(long, f.step, M.cardInnerWidth(1024, f.columns, false))], [2, true],
        'window card: the fit takes a column back rather than cut the instruction');
}

// ── scale: the board grows with the screen ──
// boardViewport: the design's size on the 1024 x 768 tablet and on anything
// smaller (the fit shrinks it there), the smaller of the two ratios on a
// larger screen, at most MAX_SCALE; the fit lays out in the screen over it.
{
    const S = (w, h) => M.boardViewport({ width: w, height: h });
    eq(S(1024, 768), { scale: 1, width: 1024, height: 768 }, 'scale: the 1024 x 768 tablet is 1, at its own size');
    eq([S(1024, 600), S(1024, 1400), S(800, 480)],
        [{ scale: 1, width: 1024, height: 600 }, { scale: 1, width: 1024, height: 1400 }, { scale: 1, width: 800, height: 480 }],
        'scale: 1 at 1024 px wide whatever the height, and never under 1 on a smaller screen');
    eq([S(1280, 960).scale, S(1536, 1152).scale, S(1920, 1080).scale, S(1600, 1536).scale, S(2560, 1440).scale],
        [1.25, 1.5, 1.406, 1.562, 1.875], 'scale: grows with the screen, the smaller of the width\'s and height\'s ratio, floored to a thousandth');
    eq([S(2048, 1536).scale, S(3840, 2160).scale, S(7680, 4320).scale], [M.MAX_SCALE, M.MAX_SCALE, M.MAX_SCALE], 'scale: at most MAX_SCALE (2)');
    let short = 0;
    for (let w = M.DESIGN.width; w <= 4096; w += 13) {
        for (let h = M.DESIGN.height; h <= 3072; h += 11) {
            const v = S(w, h);
            if (v.width < M.DESIGN.width || v.height < M.DESIGN.height) short++;
        }
    }
    eq(short, 0, 'scale: the screen over the scale is never short of the design');
}
// The fit at a scale is the fit on the tablet: the same content on a screen k
// times the tablet's picks the same step, columns, cuts and rows a tile. On the
// larger screen's own px (no scale) it would pick a larger step, which the
// scale takes back: every size grew with it.
{
    const DAY14 = 'PART1-Q7X2C.06';
    const day = o => card(Object.assign({ headline: DAY14 }, o || {}));
    const dayCells = { tiles: [1, 2, 3, 4, 5].map(i => ({ cell: 'CELL-' + i, rows: [{ part: DAY14, words: '212 left' }, { part: DAY14, words: '' }], hidden: 0 })), more: 0 };
    const cells = { tiles: [1, 2, 3, 4, 5].map(i => ({ cell: 'CELL-' + i,
        rows: [1, 2, 3, 4].map(() => ({ part: 'PART-A', words: '212 left' })), hidden: 2 })), more: 0 };
    const strip = Array.from({ length: 9 }, () => ({ node: 'S', state: 'partial' }));
    const NOTE = 'CARRIER-0007 staged 2h at SMN_U2, not bound — Record Count on the bin tab.';
    const boards = [
        { name: 'the large day', status: w => M.statusRowLayout(dayCells, w).height, bar: false,
            zones: [zoneOf([]), zoneOf([day(), day()]), zoneOf([], { folded: true })] },
        { name: 'overflow', status: () => 150, bar: true,
            zones: [zoneOf([card({ tone: 'red' }), card({ tone: 'amber' })].concat(nCards(10))), zoneOf(nCards(6)), zoneOf([], { folded: true })] },
        { name: 'the amber buffer', status: () => 140, bar: false,
            zones: [zoneOf([], { tone: 'plain' }), zoneOf(nCards(2), { tone: 'plain' }),
                zoneOf(nCards(6, { number: 1 }), { tone: 'amber', openedByBoard: true, strip: strip })] },
        { name: 'rows a tile giving way', status: w => rows => M.statusRowLayout(cells, w, rows).height, bar: false,
            zones: [zoneOf(nCards(6, { tone: 'red' }).concat(nCards(3, { tone: 'amber' }), nCards(12))), zoneOf(nCards(2)), zoneOf([], { folded: true })] },
        { name: 'a wrapped note', status: () => 0, bar: false, zones: [zoneOf(nCards(4).concat([card({ note: NOTE })]))] },
    ];
    const tablet = { width: M.DESIGN.width, height: M.DESIGN.height };
    [1.25, 1.5, 2].forEach(function (k) {
        boards.forEach(function (b) {
            const at = M.boardViewport({ width: tablet.width * k, height: tablet.height * k });
            eq(M.fitBoard(at, b.status(at.width), b.zones, b.bar), M.fitBoard(tablet, b.status(tablet.width), b.zones, b.bar),
                'scale ' + k + ': ' + b.name + ' fits as it does on the tablet');
        });
    });
    const over = boards[1];
    const raw = M.fitBoard({ width: 2048, height: 1536 }, 150, over.zones, true);
    const scaled = M.fitBoard(M.boardViewport({ width: 2048, height: 1536 }), 150, over.zones, true);
    eq([scaled.step, raw.step < scaled.step], [SMALLEST, true], 'scale 2: the overflow board keeps the tablet\'s step, not the larger one its px alone would give');
}
// operator.css draws every board size at the scale: in each .os-pc-* rule
// every px length is calc(Npx * var(--os-pc-scale)), so the whole board grows
// with the screen (gaps, padding, outlines, icons, buttons, not only the type)
// and the fit stays equal to it; the step tokens are STEPS's numbers.
{
    const css = fs.readFileSync(path.join(SRC_DIR, 'operator.css'), 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
    const SCALED = /calc\(-?\d+(?:\.\d+)?px \* var\(--os-pc-scale\)\)/g;
    const bare = [];
    const within = [];
    let from = 0;
    for (let i = 0; i < css.length; i++) {
        const ch = css[i];
        if (ch === '{') { within.push(css.slice(from, i).trim()); from = i + 1; continue; }
        if (ch !== ';' && ch !== '}') continue;
        const decl = css.slice(from, i).trim();
        if (within.some(s => s.indexOf('os-pc') >= 0) && /\dpx/.test(decl.replace(SCALED, ''))) {
            bare.push(within[within.length - 1] + ' { ' + decl + ' }');
        }
        if (ch === '}') within.pop();
        from = i + 1;
    }
    eq(bare, [], 'scale: every px length in a board rule is drawn at --os-pc-scale');
    const TOKEN = { card: 'card', headline: 'headline', title: 'title', header: 'header', spot: 'spot', 'spot-name': 'spotName', note: 'note',
        instruction: 'instruction', 'instruction-line': 'instructionLine' };
    const tokensAt = function (sel) {
        const block = new RegExp(sel.replace(/[.#]/g, '\\$&') + '\\s*\\{([^}]*)\\}').exec(css)[1];
        const out = {};
        const re = /--os-pc-([\w-]+):\s*calc\((\d+)px \* var\(--os-pc-scale\)\)/g;
        let t;
        while ((t = re.exec(block)) !== null) if (TOKEN[t[1]]) out[TOKEN[t[1]]] = Number(t[2]);
        return out;
    };
    const named = s => { const o = {}; Object.keys(TOKEN).forEach(k => { o[TOKEN[k]] = s[TOKEN[k]]; }); return o; };
    eq(M.STEPS.map((s, st) => tokensAt('#os-grid.os-pc-board' + (st ? '.os-pc-step-' + st : ''))), M.STEPS.map(named),
        'scale: the step tokens in operator.css are STEPS\'s, each at --os-pc-scale');
    eq(/--os-pc-scale:\s*1;/.test(/#os-grid\.os-pc-board\s*\{([^}]*)\}/.exec(css)[1]), true, 'scale: the board is at 1 until renderBoard sets it');
    // The reason line's sizes (STEPS word, why, mark, reason): the compact
    // step's rule, every other step's the plain one.
    // lenIn is the px a rule (its selector as written, at a line's start) gives
    // a property, at the scale; null where the rule or the length is not there.
    const lenIn = function (sel, prop) {
        const at = css.indexOf('\n' + sel + ' {');
        if (at < 0) return null;
        const block = css.slice(at, css.indexOf('}', at));
        const m = /calc\((\d+)px \* var\(--os-pc-scale\)\)/.exec(block.split(prop + ':')[1] || '');
        return m ? Number(m[1]) : null;
    };
    const reasonAt = function (st) {
        const c = st === 3 ? '.os-pc-step-3 .os-pc-reason ' : '';
        return { reason: lenIn(st === 3 ? '.os-pc-step-3 .os-pc-reason' : '.os-pc-reason', 'line-height'),
            word: lenIn(c + '.os-pc-word', 'font-size'), why: lenIn(c + '.os-pc-why', 'font-size'), mark: lenIn(c + '.os-pc-mark svg', 'width') };
    };
    eq(M.STEPS.map((s, st) => reasonAt(st)), M.STEPS.map(s => ({ reason: s.reason, word: s.word, why: s.why, mark: s.mark })),
        'scale: the reason line in operator.css (its line, word, words and mark) is the one STEPS measures');
}

// ── A node tile's count and pack (tileCount) ──
// A pack of 800 at 8 a cycle reads 100; a bin pulled at 404 reads 50 with its
// 404 parts under; press and assembly alike. At a ratio of 1, a kit or a
// claim with no number the tile has nothing under.
{
    const at8 = { role: 'consume', pieces_per_cycle: 8 };
    eq(M.tileCount(at8, 800, 800, false), { count: 100, capacity: 100, parts: '800 parts' }, 'tile: a full pack at 8');
    eq(M.tileCount(at8, 404, 800, false), { count: 50, capacity: 100, parts: '404 parts' }, 'tile: pulled at 404');
    eq(M.tileCount({ role: 'produce', pieces_per_cycle: 8 }, 403, 800, false), { count: 50, capacity: 100, parts: '403 parts' },
        'tile: a press tile reads the same way');
    eq(M.tileCount(at8, -5, 800, false), { count: 0, capacity: 100, parts: '-5 parts' }, 'tile: below 0, never a lost part');
    eq(M.tileCount(at8, 0, 800, true), { count: 0, capacity: 100, parts: '' }, 'tile: no cart, nothing under');
    eq(M.tileCount({ role: 'consume', pieces_per_cycle: 1 }, 800, 800, false), { count: 800, capacity: 800, parts: '' },
        'tile: a part at 1 a cycle is as it was');
    eq(M.tileCount({ role: 'consume' }, 60, 60, false), { count: 60, capacity: 60, parts: '' }, 'tile: a claim with no number');
    eq(M.tileCount(null, 7, 0, false), { count: 7, capacity: 0, parts: '' }, 'tile: no claim');
    // The bin bound is another part, at 2 a cycle (the view's bin_ratio): its
    // count reads at 2, the claim's pack at the claim's 8.
    eq(M.tileCount(at8, 404, 800, false, 2), { count: 202, capacity: 100, parts: '404 parts' }, 'tile: a bin of another part');
    // ratioFor: the seat's bin, a part of the claim's, another part.
    const tile = { active_claim: { payload_code: 'P-8', pieces_per_cycle: 8 } };
    eq(M.ratioFor(null, tile, ''), 8, 'ratio: the seat at the claim\'s part');
    eq(M.ratioFor(null, Object.assign({ bin_ratio: 2 }, tile), ''), 2, 'ratio: the seat at its bin\'s part');
    eq(M.ratioFor(null, Object.assign({ bin_ratio: 2 }, tile), 'P-8'), 8, 'ratio: a pile of the claim\'s part');
    eq(M.ratioFor({ 'P-4': { items: [{ parts_per_cycle: 4 }] } }, tile, 'P-4'), 4, 'ratio: another part from the templates');
    eq(M.ratioFor(null, tile, 'P-X'), 1, 'ratio: a part the board does not know reads as it always did');
    // tilePart: the part the tile names, what the bin holds when the view says
    // it is another part than the claim's (bin_part), else the claim's.
    eq(M.tilePart(tile), 'P-8', 'part: a bin of the claim\'s part, or none, names the claim\'s');
    eq(M.tilePart(Object.assign({ bin_part: 'P-2' }, tile)), 'P-2 (needs P-8)',
        'part: a bin of another part names what it holds, and the part the position needs');
    eq(M.tilePart({ active_claim: {} }), '', 'part: a claim with no part names none');
}

// ── stageTwoBanner: the running banner's rows ──
{
    const s2Tile = tile('consume', { parts: ['PART-A'] });
    s2Tile.loader.takes_bare = true;
    const plain = tile('produce');
    const chip = (line, waiting) => ({ line: line, carrier: 'STD', waiting: !!waiting });
    eq(M.stageTwoBanner({ stage_two_banner: [chip('SNF3')] }, [plain]), null,
        'banner: no stage-2 tile, no banner');
    eq(M.stageTwoBanner({ stage_two_banner: [] }, [s2Tile]), null,
        'banner: stage-2 tile, no rows, no banner');
    eq(M.stageTwoBanner({}, [s2Tile]), null, 'banner: rows absent, no banner');
    eq(M.stageTwoBanner({ stage_two_banner: [chip('SNF3')] }, [s2Tile]),
        [chip('SNF3')], 'banner: the server-filtered rows ride as they are');
    const mixed = [plain, s2Tile];
    eq(M.stageTwoBanner({ stage_two_banner: [chip('SNF3')] }, mixed),
        [chip('SNF3')], 'banner: a stage-2 tile beside others still banners');
    eq(M.stageTwoBanner({ stage_two_banner: [chip('SNF3'),
        { line: 'SNF3', carrier: 'SM', waiting: false, incoming: true }] }, mixed),
        [chip('SNF3'), { line: 'SNF3', carrier: 'SM', waiting: false, incoming: true }],
        'banner: rows pass through as the server ships them (the server keeps one card per line)');
}

if (failed) { console.error(passed + ' passed, ' + failed + ' FAILED'); process.exit(1); }
console.log('operator board model: ' + passed + ' passed');
