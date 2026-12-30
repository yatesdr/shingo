// operator-modal-waiting.test.js, a case of TestJSUnits: what the panel says of a
// position's orders. The status line (ordersSaid, operator-modal.js) says each
// one's robot by its name; a robot the fleet gave up on, and a cancel Core
// refused, are lines of their own (panelRows); the reason an order waits stands
// under the button (operator-modal-pair-wait.test.js). The real functions run in
// a vm (lend-card.js).
//
// Scar: a Springfield line showed a bare "WAITING FOR OTHER ROBOT" for 32
// minutes while the supply leg faulted three times, and the abandon sweep then
// cancelled both legs.

'use strict';

let passed = 0, failed = 0;
function eq(got, want, label) {
    if (got === want) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label + '\n   got:  ' + JSON.stringify(got) + '\n   want: ' + JSON.stringify(want));
}

const ctx = require('./lend-card.js')({ console });
const line = (orders, extra) => Object.assign({ node: { id: 7, name: 'LINE-7' }, orders: orders,
    active_claim: { role: 'consume' }, bin_state: { occupied: true } }, extra);
const said = (orders, label, extra) => ctx.ordersSaid(line(orders, extra), label || '');
const rows = (orders, extra) => JSON.stringify(ctx.panelRows(line(orders, extra)).map(r => [r.bold, r.why, !!r.stop]));
const in5 = () => new Date(Date.now() + 5 * 60 * 1000).toISOString();
const NO_BIN = { bin_state: { occupied: false } };

// ── Each robot by name, and what it does ─────────────────────────────────
eq(said([{ status: 'staged', robot_id: 'AMR-02' }, { status: 'dispatched', robot_id: 'AMR-07' }]),
    'AMR-02 waiting, AMR-07 coming', 'two robots, each by its name');
eq(said([{ status: 'in_transit', robot_id: 'AMR-07', eta: in5() }]), 'AMR-07 on its way, 5 min',
    'a robot on its way to a position with a bin on it says its time as the robot\'s');
eq(said([{ status: 'in_transit', robot_id: 'AMR-07', eta: in5() }], '', NO_BIN), 'AMR-07: bin in 5 min',
    'and to a bare one, as the bin\'s');
eq(said([{ status: 'in_transit', robot_id: 'AMR-07' }]), 'AMR-07 on its way', 'no time stamped: none invented');
eq(said([{ status: 'in_transit', eta: 'not-a-date' }]), 'Robot on its way', 'an unreadable time is no time, and no name is Robot');
eq(said([{ status: 'in_transit', robot_id: 'AMR-07', eta: new Date(Date.now() - 600000).toISOString() }]), 'AMR-07: running late',
    'a time long past reads late');
eq(said([{ status: 'faulted', robot_id: 'AMR-07', fault_line: 'Replanning · R3' }]), 'AMR-07 replanning', 'a robot the fleet is replanning is not faulted');
eq(said([{ status: 'staged', robot_id: 'AMR-07', release_sent: true, release_unsettled: true }]), 'AMR-07: released, waiting on the robot system',
    'a release Core holds until the robot system says whether it took it');
eq(said([{ status: 'staged', robot_id: 'AMR-07', release_sent: true, sent_home: true }]), 'AMR-07 going home',
    'a staged leg Core\'s changeover sends home');
eq(said([{ status: 'in_transit', robot_id: 'AMR-04', elsewhere: true }]), 'Spot: AMR-04 on its way', 'an order for the kept spot says so');

// ── Said once, and not again under the button ────────────────────────────
eq(said([{ status: 'queued' }, { status: 'queued' }], 'IN QUEUE'), '', 'the button says the wait already');
eq(said([{ status: 'acknowledged' }, { status: 'dispatched', robot_id: 'AMR-07' }], '1 OF 2 PARKED'), 'In queue, AMR-07 coming',
    'an order with no robot is in the queue, never on its way');
eq(said([{ status: 'submitted', awaits_core: true }], 'REQUEST SENT'), '', 'and so a request Core has not answered');
eq(said([{ status: 'delivered' }]), 'Bin here', 'a bin that landed');
eq(said([]), 'Order in progress', 'an order this station cannot see');

// ── What has a line of its own ───────────────────────────────────────────
const faulted = [{ status: 'faulted', robot_id: 'AMR-03', fault_line: 'Fault · Obstacle ahead' }];
eq(said(faulted), '', 'a faulted robot is not said twice');
eq(rows(faulted), JSON.stringify([['AMR-03 fault', 'Obstacle ahead', true]]), 'it is a red line: who, and why in Core\'s words');
eq(rows([{ status: 'faulted', robot_id: 'AMR-07', fault_line: 'Replanning · R3' }]), '[]', 'a robot replanning is no line of its own');
const refused = [{ status: 'dispatched', robot_id: 'AMR-03', cancel_refused: 'It is already at the line.' }];
eq(rows(refused), JSON.stringify([['Not cancelled', 'It is already at the line.', false]]), 'a cancel Core refused, with its reason');

// ── A START Core refused ─────────────────────────────────────────────────
const notStarted = 'cannot start changeover — Core refused it (Core is busy); nothing was changed';
eq(rows([], { start_refused: notStarted }), JSON.stringify([['Changeover not started', notStarted, false]]),
    'said where it would have changed the line');
eq(rows([{ status: 'staged', robot_id: 'AMR-02' }], { start_refused: notStarted }),
    JSON.stringify([['Changeover not started', notStarted, false]]), 'and with an order still there');

// ── skipNoteOf: "Step skipped" only for a skip ───────────────────────────
// A waiting position's note is the planner's reason for the desktop's Retry and
// Skip (Engine.noteWaiting), as error's, capacity_blocked's and a position with
// no order's (swap_required) are: no line.
const why = 'SYN-POS-01: style SYN-NEXT has no Outbound destination';
for (const state of ['waiting', 'swap_required', 'error', 'capacity_blocked']) {
    eq(ctx.skipNoteOf({ state: state, skip_note: why }), '', state + ' carries a reason, not a skip');
}
eq(ctx.skipNoteOf({ state: 'switched', skip_note: why }), why, 'a skipped leg keeps its line');
eq(ctx.skipNoteOf({ state: 'line_cleared', skip_note: why }), why, 'an auto-cleared drop keeps its line');
eq(ctx.skipNoteOf({ state: 'switched' }), '', 'no note, no line');
eq(ctx.skipNoteOf(null), '', 'no task, no line');
eq(rows([], { changeover_task: { state: 'switched', skip_note: why } }), JSON.stringify([['Step skipped', why, false]]), 'and the panel says it');

// ── A position in error: its reason, and where Retry and Skip are ────────
// The station has neither button: the card said "swap - error" and no more.
const inError = { state: 'error', skip_note: why };
eq(rows([], { changeover_task: inError }), JSON.stringify([['Changeover stopped here', why, true]]), 'one red line, with the reason');
eq(ctx.panelRows(line([], { changeover_task: inError })).map(r => r.then).join(), 'Retry or Skip it on the Changeover page.',
    'and where a person puts it right');
for (const state of ['waiting', 'swap_required', 'capacity_blocked', 'released', 'unchanged']) {
    eq(rows([], { changeover_task: { state: state } }), '[]', state + ' is not in error');
}

console.log('operator-modal ordersSaid, panelRows and skipNoteOf: ' + passed + ' passed, ' + failed + ' failed');
process.exit(failed === 0 ? 0 : 1);
