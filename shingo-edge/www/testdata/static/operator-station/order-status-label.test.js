// order-status-label.test.js, a case of TestJSUnits: the modal status line's
// leg sentence (orderStatusLabel, operator-util.js) — the type and status in
// plain words, the operator's own order id spliced into Core's cause sentence
// after its step prefix, the place a slot wait names rewritten to the view's
// destination word (the group with its concrete node in parens), and a
// faulted order's fault line in place of a cause. A material sentence names
// where the material waits — the source — and stays as Core said it. The
// status colours read the tile's dot hues (STATUS_COLORS), faulted the badge
// ink.
//
// Scar: the status line read "complex: queued — Step 2: Waiting for a slot at
// SYN_MARKET" twice for a swap pair — engine words, no order id, and the bare
// group where the operator needed to know which slot.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC = path.join(__dirname, '..', '..', '..', 'static', 'operator-station', 'operator-util.js');

let passed = 0, failed = 0;
function eq(got, want, label) {
    if (got === want) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label + '\n   got:  ' + JSON.stringify(got) + '\n   want: ' + JSON.stringify(want));
}

// operator-util.js is an ES module: strip the export keywords and imports,
// run it in a vm with the imports stubbed, then lift the functions under test.
const src = fs.readFileSync(SRC, 'utf8')
    .replace(/^import\s[^;]*;/gm, '')
    .replace(/^export\s+/gm, '');
const ctx = vm.createContext({
    console,
    serverNow: () => Date.now(),
    toast: () => {},
    document: { body: { dataset: { stationId: '1' } } },
    setTimeout, clearTimeout,
});
vm.runInContext(src + '\nthis.orderStatusLabel = orderStatusLabel; this.STATUS_COLORS = STATUS_COLORS; this.queueCauseWords = queueCauseWords;', ctx);
const { orderStatusLabel, STATUS_COLORS, queueCauseWords } = ctx;

// ── The plain shapes ───────────────────────────────────────────────────
eq(orderStatusLabel({ order_type: 'complex', status: 'in_transit' }), 'Complex: In transit',
    'a moving leg reads the type and status in plain words');
eq(orderStatusLabel({ id: 11002, order_type: 'move', status: 'queued',
    queue_reason: 'Waiting for a slot at Test A- stage 2' }),
    'Move: Queued — Order 11002 Waiting for a slot at Test A- stage 2',
    'a cause without a step prefix takes the id first');

// ── The id inside the cause ────────────────────────────────────────────
eq(orderStatusLabel({ id: 13619, order_type: 'complex', status: 'queued',
    queue_reason: 'Step 2: Waiting for a slot at SYN_MARKET' }),
    'Complex: Queued — Step 2: Order 13619 Waiting for a slot at SYN_MARKET',
    'the id rides after the cause\'s step prefix');

// ── The destination rewrite ────────────────────────────────────────────
eq(orderStatusLabel({ id: 1, order_type: 'complex', status: 'queued', delivery_node: 'SMN_012',
    destination: 'SMN_018 (SMN_012)',
    queue_reason: 'Step 2: Waiting for a slot at SMN_012' }),
    'Complex: Queued — Step 2: Order 1 Waiting for a slot at SMN_018 (SMN_012)',
    'a named endpoint swaps to the group with its node');
eq(orderStatusLabel({ id: 2, order_type: 'complex', status: 'queued',
    destination: 'SYN_MARKET',
    queue_reason: 'Step 2: Waiting for a slot at SYN_MARKET' }),
    'Complex: Queued — Step 2: Order 2 Waiting for a slot at SYN_MARKET',
    'a destination that says what the cause says changes nothing');
eq(orderStatusLabel({ id: 3, order_type: 'retrieve', status: 'queued',
    destination: 'SMN_018 (SMN_012)',
    queue_reason: 'Waiting for material: ASSY in SYN_MARKET' }),
    'Retrieve: Queued — Order 3 Waiting for material: ASSY in SYN_MARKET',
    'a material sentence names where the material waits — the source — and stays');
eq(orderStatusLabel({ id: 4, order_type: 'move', status: 'queued',
    destination: 'SMN_018 (SMN_012)',
    queue_reason: 'Step 2: Waiting for a slot at SMN_0181' }),
    'Move: Queued — Step 2: Order 4 Waiting for a slot at SMN_0181',
    'a name inside a longer name does not swap');

// ── Faulted and silent ─────────────────────────────────────────────────
eq(orderStatusLabel({ id: 5, order_type: 'complex', status: 'faulted',
    fault_line: 'Fault · cannot replan · 3m 12s' }),
    'Complex: Faulted — Fault · cannot replan · 3m 12s',
    'a faulted order carries its fault line');
eq(orderStatusLabel(null), '', 'no order, no label');

// ── The button label's cause words ─────────────────────────────────────
eq(queueCauseWords('Step 2: Waiting for a slot at SYN_MARKET'), 'Waiting for a slot at SYN_MARKET',
    'the step prefix strips from the button label');
eq(queueCauseWords('Waiting for material: ASSY in SYN_MARKET'), 'Waiting for material: ASSY in SYN_MARKET',
    'a sentence with no step prefix returns whole');
eq(queueCauseWords(''), '', 'no cause says nothing');
eq(queueCauseWords('Step 12: Waiting for a slot at SMN_018'), 'Waiting for a slot at SMN_018',
    'a two-digit step strips too');

// ── The colours ────────────────────────────────────────────────────────
eq(STATUS_COLORS.queued, 'var(--status-queued-dot)', 'queued reads its tile dot');
eq(STATUS_COLORS.in_transit, 'var(--status-in-transit-dot)', 'in_transit reads its tile dot');
eq(STATUS_COLORS.faulted, 'var(--status-faulted-ink)', 'faulted reads the badge ink, not its pale dot');
eq(STATUS_COLORS.delivered, 'var(--status-delivered-dot)', 'delivered reads green');
eq(STATUS_COLORS.staged, 'var(--status-staged-dot)', 'staged reads teal');
eq(STATUS_COLORS.dispatched, 'var(--status-dispatched-dot)', 'dispatched reads blue');
eq(STATUS_COLORS.pending, 'var(--status-pending-dot)', 'pending reads slate');
eq(STATUS_COLORS.reshuffling, 'var(--status-reshuffling-dot)', 'reshuffling reads pink');

console.log('orderStatusLabel: ' + passed + ' passed, ' + failed + ' failed');
process.exit(failed === 0 ? 0 : 1);
