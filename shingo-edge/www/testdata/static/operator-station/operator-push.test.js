// Unit tests for PUSH at a loader's window (operator-board-model.js pushOf and
// what the board says beside it): a bin its window holds until a person sends
// it, a bin that owes a trip out and has none (loader.trip_owed, the server's
// reading), and a bin whose trip waits and why. A case of TestJSUnits: the
// shipping modules in a vm.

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

const ctx = vm.createContext({});
require('./lend-count.js')(ctx);
['operator-window-state.js', 'operator-board-model.js'].forEach(function (f) {
    vm.runInContext(fs.readFileSync(path.join(SRC_DIR, f), 'utf8')
        .replace(/^import\s[^;]*;/gm, '').replace(/^export\s+/gm, ''), ctx);
});

const NO_TRIP = 'Nothing is taking this bin away · PUSH sends it';
const SAW = { bin_id: 7, epoch: 3 };
const FULL = { bin_id: 7, epoch: 3, occupied: true, payload_code: 'PART-X', stocked: true, bin_type_code: 'TOTE-1' };
const EMPTY = { bin_id: 7, epoch: 3, occupied: true, payload_code: '', bin_type_code: 'TOTE-1' };
const HELD = Object.assign({}, FULL, { locked_at: new Date(Date.now() + 60000).toISOString() });

function tile(role, bin, loader, orders) {
    return {
        node: { id: 1, name: 'WIN-1', core_node_name: 'WIN-1' }, orders: orders || [], bin_state: bin,
        loader: Object.assign({ role: role, layout: 'shared_window', outbound_dest: 'MARKET', parts: [{ code: 'PART-X' }] }, loader),
    };
}
const move = (status, why) => ({ id: 1, order_type: 'move', status: status, source_node: 'WIN-1', delivery_node: 'MARKET', queue_reason: why || '' });
// The one card the board draws for the tile in a zone: state, tone, note, act and
// the bin the act is on.
function card(key, t) {
    const z = ctx.boardModel({ station: {}, nodes: [t], serves: [] }).zones.find(x => x.key === key);
    return z && z.cards.length ? [z.cards[0].word || '', z.cards[0].tone, z.cards[0].reason, z.cards[0].act.kind, z.cards[0].act.saw || null] : null;
}
const LOADER = 'other:Not sent yet', UNLOADER = 'windows';

// ── the act ──
const act = (t) => { const a = ctx.pushOf(t, null); return a && [a.kind, a.saw]; };
eq(act(tile('produce', FULL, { trip_owed: true })), ['push', SAW], 'a full that owes a trip and has none: PUSH, naming the bin');
eq(act(tile('produce', HELD)), ['push', SAW], 'a full its window holds: PUSH');
eq(act(tile('consume', EMPTY, { trip_owed: true })), ['push-empty', SAW], 'an empty that owes one: the empty-cart panel, naming the bin');
eq(act(tile('produce', FULL)), null, 'a full with its trip out: no PUSH');
eq(act(tile('consume', EMPTY)), null, 'an empty with its trip out: no PUSH');
eq(act(tile('consume', Object.assign({}, FULL, { held_since: '2026-10-18T10:00:00Z' }), { trip_owed: true })), null,
    'a partial held for its line: it waits for the line, no PUSH');

// ── a loader's window ──
eq(card(LOADER, tile('produce', FULL, { trip_owed: true })), ['', 'amber', NO_TRIP, 'push', SAW],
    'loader: a full with no trip out says so, and its tap is PUSH');
eq(card(LOADER, tile('produce', HELD)), ['', 'plain', 'Held here · PUSH sends it', 'push', SAW], 'loader: a held full says so');
eq(card(LOADER, tile('produce', FULL, {}, [move('queued', 'Waiting for a slot at MARKET')])),
    ['', 'plain', 'Waiting for a slot at MARKET', 'modal', null], 'loader: a trip that waits says why, in Core\'s words');
eq(card(LOADER, tile('produce', FULL, {}, [move('dispatched')])), null, 'loader: a robot is on it: no card');
eq(card(LOADER, tile('produce', FULL, {}, [move('queued')])), null, 'loader: Core has not said why yet: no card');
eq(card(LOADER, tile('produce', EMPTY)), null, 'loader: an empty waits for its LOAD, not for a trip');
eq(card(LOADER, tile('produce', FULL, { outbound_dest: 'WIN-1', layout: 'dedicated_positions' }, [move('queued', 'Waiting for a robot')])), null,
    'a home: a line\'s move off it is the line\'s, not the bin\'s trip out');

// ── an unloader's window ──
eq(card(UNLOADER, tile('consume', EMPTY, { trip_owed: true })), ['NOT SENT', 'amber', NO_TRIP, 'push-empty', SAW],
    'unloader: an empty with no trip out says so');
eq(card(UNLOADER, tile('consume', EMPTY, {}, [move('queued', 'Waiting for a slot at MARKET')])),
    ['CLEARED · WAITING TO MOVE', 'plain', 'Waiting for a slot at MARKET', 'push-empty', SAW], 'unloader: a trip that waits says why');
eq(card(UNLOADER, tile('consume', EMPTY, {}, [move('in_transit', 'Waiting for a slot at MARKET')])),
    ['CLEARED · ROBOT COMING', 'plain', '', 'push-empty', SAW], 'unloader: a robot is on it: the wait\'s cause is over');
eq(card(UNLOADER, tile('consume', FULL)), ['ARRIVED', 'green', '', 'unload', SAW], 'unloader: a full is there to be cleared');
eq(card(UNLOADER, tile('consume', EMPTY, {}, [move('delivered')])), ['', 'plain', '', 'push-empty', SAW],
    'unloader: a trip that is delivered and not confirmed takes nothing off the window');

// ── a stage 2, whose partial goes on ──
const S2 = { takes_bare: true };
eq(card(UNLOADER, tile('consume', FULL, Object.assign({ trip_owed: true }, S2))), ['NOT SENT', 'amber', NO_TRIP, 'push', SAW],
    'stage 2: a partial with no trip out is not one that has arrived');
eq(card(UNLOADER, tile('consume', FULL, S2, [move('queued')])), ['LOADED · WAITING TO MOVE', 'plain', '', 'unload', SAW],
    'stage 2: a partial whose trip waits');
eq(card(UNLOADER, tile('consume', HELD, S2, [move('queued', 'Waiting for PUSH: bin CART-7 is held at WIN-1')])), ['HOLDING', 'plain', '', 'push', SAW],
    'stage 2: a held partial, its trip written: the headline asks for PUSH, and Core\'s sentence does not ask again');
eq(card(UNLOADER, tile('consume', HELD, Object.assign({ trip_owed: true }, S2))), ['HOLDING', 'plain', '', 'push', SAW],
    'stage 2: a held partial with no trip out: held as a loader says it, not amber');

// ── a press there that waits for Core: PUSH is not asked for beside it ──
const headline = (t) => ctx.boardModel({ station: {}, nodes: [t], serves: [] }).zones.find(x => x.key === UNLOADER).cards[0].headline;
const pressed = (press) => Object.assign(tile('consume', HELD, S2), { press: press });
const CLEARED = { text: 'PARTIAL OFF · EMPTY ON sent, waiting for Core since 10:42' };
const pushes = / — holding, push to release \(\d+ (min|sec)\)$/, holds = / — holding \(\d+ (min|sec)\)$/;
eq(pushes.test(headline(pressed(undefined))), true, 'a held window asks for PUSH');
eq(holds.test(headline(pressed(CLEARED))), true, 'a CLEAR there waits for Core: held, and no PUSH asked, which would send the empty out as loaded');
eq(card(UNLOADER, pressed(CLEARED)), ['HOLDING', 'plain', CLEARED.text, 'push', SAW], 'and its card says what waits');
eq(pushes.test(headline(pressed({ text: 'PARTIAL OFF · EMPTY ON refused: the bin changed', refused: true }))), true,
    'Core refused it: PUSH is asked for again');

// ── a home's unloader board (not the grid): the same PUSH ──
eq(card(UNLOADER, tile('consume', EMPTY, { trip_owed: true, layout: 'dedicated_positions' })), ['NOT SENT', 'amber', NO_TRIP, 'push-empty', SAW],
    'an unloader\'s home: an empty with no trip out has PUSH too');

if (failed) { console.error(passed + ' passed, ' + failed + ' FAILED'); process.exit(1); }
console.log('operator push: ' + passed + ' passed');
