// operator-modal-lane-held.test.js, a case of TestJSUnits: which staged
// orders the RELEASE button is offered for (isStationReleasable,
// operator-modal.js). A gate-held order is `staged` because the robot reached
// the lane's wait point (RDS WAITING, which MapState turns into staged), and
// its precondition is a lane being safe, which nobody at a station can see or
// bring about; Core refuses that release. CONTROL versus STATUS: the order
// still renders with its status and reason, and only the button goes, as a
// hidden status would claim a parked robot is driving. The real
// isStationReleasable runs in a vm.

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

// Brace matching, to exercise the SHIPPING source rather than a copy that can drift.
// operator-modal.js cannot be loaded wholesale — it touches the DOM at module
// scope — but isStationReleasable is pure.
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

const modalSrc = fs.readFileSync(
    path.join(SRC_DIR, 'operator-modal.js'), 'utf8');
const ctx = { console };
vm.createContext(ctx);
vm.runInContext(extractFn(modalSrc, 'isStationReleasable'), ctx);
const isStationReleasable = ctx.isStationReleasable;

// The case this exists for: Core parked the robot at a lane gate.
eq(isStationReleasable({ status: 'staged', lane_held: true }), false,
    'a lane-held staged order offers no RELEASE — its wait belongs to Core');

// The case that must keep working: the station's own wait. This is the guard
// against the fence degenerating into "never offer RELEASE".
eq(isStationReleasable({ status: 'staged', lane_held: false }), true,
    'a station-held staged order still offers RELEASE');

// Its cancel has gone out: Core may be ending it, and the door refuses a tap.
eq(isStationReleasable({ status: 'staged', cancel_sent: true }), false,
    'a staged order whose cancel is out offers no RELEASE');

// Absent field — an older Core/Edge pairing, or a row written before the column
// was computed. Must read as releasable, i.e. exactly today's behaviour, so the
// suppression can never be caused by a MISSING signal.
eq(isStationReleasable({ status: 'staged' }), true,
    'absent lane_held degrades to releasable, not to suppressed');

// Nothing but `staged` is releasable, lane_held or not — the button belongs to
// one status and this predicate must not widen it.
eq(isStationReleasable({ status: 'in_transit', lane_held: false }), false, 'in_transit is not releasable');
eq(isStationReleasable({ status: 'in_transit', lane_held: true }), false, 'lane-held in_transit is not releasable');
eq(isStationReleasable({ status: 'delivered', lane_held: false }), false, 'delivered is not releasable');
eq(isStationReleasable({ status: 'queued', lane_held: false }), false, 'queued is not releasable');
eq(isStationReleasable({}), false, 'an order with no status is not releasable');

console.log('operator-modal isStationReleasable: ' + passed + ' passed, ' + failed + ' failed');
process.exit(failed === 0 ? 0 : 1);
