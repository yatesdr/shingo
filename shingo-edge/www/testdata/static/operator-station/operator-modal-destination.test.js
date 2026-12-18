// operator-modal-destination.test.js, a case of TestJSUnits: the order
// descriptions' three words — the inbound/outbound split (orderIsHere), the
// half header (orderHalf) and the Final destination row (orderDestination).
// A swap's two legs carry delivery_node blank on the wire, so the split reads
// the view's delivers_here (computed off the leg's own steps) and the
// destination reads the view's destination word — the market group, with its
// resolved node in parens — never "the source", which tells an operator
// nothing. The endpoint comparison and column stay behind them for rows that
// predate the fields.
//
// Scar: a swap pair at a press showed both legs as OUTBOUND — YOUR CURRENT
// BIN with "Final destination: the source", twice, for one swap.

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

// Same brace-matching extractor as operator-modal-swap-pair.test.js: modal.js
// touches the DOM at module scope and can't be loaded wholesale, but these
// three are pure.
function extractFn(src, name) {
    const start = src.indexOf('function ' + name + '(');
    if (start < 0) throw new Error('function ' + name + ' not found');
    const open = src.indexOf('{', start);
    if (open < 0) throw new Error('no body for ' + name);
    let depth = 0;
    for (let j = open; j < src.length; j++) {
        if (src[j] === '{') depth++;
        else if (src[j] === '}') {
            depth--;
            if (depth === 0) return src.slice(start, j + 1);
        }
    }
    throw new Error('unbalanced braces in ' + name);
}

const modalSrc = fs.readFileSync(path.join(SRC_DIR, 'operator-modal.js'), 'utf8');
const ctx = vm.createContext({ console: console });
vm.runInContext(
    extractFn(modalSrc, 'orderIsHere') + '\n' +
    extractFn(modalSrc, 'orderHalf') + '\n' +
    extractFn(modalSrc, 'orderDestination') + '\n' +
    'this.orderIsHere = orderIsHere; this.orderHalf = orderHalf; this.orderDestination = orderDestination;',
    ctx);
const { orderIsHere, orderHalf, orderDestination } = ctx;

const NODE = 'PLN_001';

// ── The split ──────────────────────────────────────────────────────────
// A swap's evac leg: both endpoints blank on the wire, the view read the
// leg's steps and said the leg does not end here.
eq(orderIsHere({ delivery_node: '', delivers_here: false }, NODE), false,
    'an evac leg with blank endpoints is outbound off the view word');
// Its sibling: the empty-return leg, the view said it ends here.
eq(orderIsHere({ delivery_node: '', delivers_here: true }, NODE), true,
    'an empty-return leg with blank endpoints is inbound off the view word');
// A plain delivery Core named: the endpoint column decides as it always did.
eq(orderIsHere({ delivery_node: NODE }, NODE), true,
    'a leg delivering here by name is inbound');
eq(orderIsHere({ delivery_node: 'SYN_MARKET' }, NODE), false,
    'a leg delivering to the market is outbound');

// ── The half header ────────────────────────────────────────────────────
eq(orderHalf({ delivers_empty: false }, true), 'INBOUND — NEW MATERIAL',
    'an inbound leg of material says so');
eq(orderHalf({ delivers_empty: true }, true), 'INBOUND — EMPTY CARRIER',
    'a changeover empty-return says EMPTY CARRIER, not NEW MATERIAL');
eq(orderHalf({}, false), 'OUTBOUND — YOUR CURRENT BIN',
    'an outbound leg says YOUR CURRENT BIN');

// ── The destination row ────────────────────────────────────────────────
// The view's word: the leg's market drop, the group with its resolved node.
eq(orderDestination({ destination: 'SYN_MARKET (SMN_003)', delivery_node: '' }),
    'SYN_MARKET (SMN_003)', 'a resolved market drop reads the group with its node');
eq(orderDestination({ destination: 'SYN_MARKET', delivery_node: '' }), 'SYN_MARKET',
    'a market drop the plan names only as a group reads the group');
// Core's own word stands when it named one.
eq(orderDestination({ destination: 'ALN_007', delivery_node: 'ALN_007' }), 'ALN_007',
    'a named delivery reads as it always did');
// Rows that predate the field: the endpoint column behind it.
eq(orderDestination({ delivery_node: 'PLN_002' }), 'PLN_002',
    'an order without the view word falls back to its endpoint column');
// And nothing known is a dash, never "the source".
eq(orderDestination({}), '—', 'a leg nothing names a place for reads a dash');

console.log('orderDestination: ' + passed + ' passed, ' + failed + ' failed');
process.exit(failed === 0 ? 0 : 1);
