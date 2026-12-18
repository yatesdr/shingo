// operator-modal-waiting.test.js, a case of TestJSUnits: the label on the
// disabled two-robot "waiting" button (waitingLabel, operator-modal.js). The
// waiting arm sits above the inFlight arm in renderModal's chain, and
// inFlight is the only other place that renders queue_reason /
// ACKNOWLEDGED / IN QUEUE / ROBOT IN TRANSIT, so the label carries them where
// the operator cannot act and most needs to know why. The real formatETA
// (operator-util.js) and waitingLabel run in a vm.
//
// Scar: a Springfield cell showed a bare "WAITING FOR OTHER ROBOT" for 32
// minutes while the supply leg faulted three times, and the abandon sweep then
// cancelled both legs.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

let passed = 0, failed = 0;
function eq(got, want, label) {
    if (got === want) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label + '\n   got:  ' + JSON.stringify(got) + '\n   want: ' + JSON.stringify(want));
}

// Extract a top-level `function NAME(...) {...}` block by brace matching, so the
// test exercises the SHIPPING source rather than a copy that can drift.
// operator-modal.js can't be loaded wholesale — it imports and touches the DOM
// at module scope — but waitingLabel is pure apart from formatETA.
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

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', 'static', 'operator-station');

// operator-util.js reads document.body at module scope and imports serverNow
// from shared/clock.js (formatETA differences a SERVER instant, not the
// browser's). Strip the import and inject the function, the way the sourcing
// harness injects onSSE and api.
// Strip the `export` keyword in ALL its forms — `export function`, `export
// async function`, `export const`. A narrower pattern misses `export async`
// and dies on fetchWithTimeout.
const utilSrc = fs.readFileSync(path.join(SRC_DIR, 'operator-util.js'), 'utf8')
    .replace(/^import[^;]+;\s*/gm, '')
    .replace(/^export\s+/gm, '');
const modalSrc = fs.readFileSync(path.join(SRC_DIR, 'operator-modal.js'), 'utf8');

const ctx = vm.createContext({
    document: { body: { dataset: { stationId: '1' } }, getElementById: () => null },
    console: console,
    // Stands in for the shared clock. With no server inline to sync from, the
    // real serverNow() falls back to Date.now() too, so this is the same answer
    // and not a special case for the test.
    serverNow: () => Date.now(),
});
vm.runInContext(utilSrc, ctx);
// waitingLabel composes blockerPhrase and WAITING_BASE now. Same outputs — every
// assertion below is byte-identical — so the extraction just follows the split.
vm.runInContext(modalSrc.match(/const WAITING_BASE = '[^']*';/)[0].replace('const ', 'var '), ctx);
vm.runInContext(extractFn(modalSrc, 'blockerPhrase'), ctx);
vm.runInContext(extractFn(modalSrc, 'waitingLabel') + '\nthis.waitingLabel = waitingLabel;', ctx);
const waitingLabel = ctx.waitingLabel;

const BASE = 'WAITING FOR OTHER ROBOT';

// No blocker resolvable — never invent a reason.
eq(waitingLabel(null), BASE, 'null blocker → bare base');
eq(waitingLabel(undefined), BASE, 'undefined blocker → bare base');

// queue_reason is Core's whole sentence and always wins over the status word.
// These two are literal strings a plant's board showed.
eq(waitingLabel({ status: 'acknowledged', queue_reason: 'Waiting for material: SYN-PART07A.06' }),
    BASE + ' — Waiting for material: SYN-PART07A.06',
    'queue_reason wins over status (SPR waiting_for_material)');
eq(waitingLabel({ status: 'acknowledged', queue_reason: 'Holding this leg until partner order 4023cd47 secures a bin' }),
    BASE + ' — Holding this leg until partner order 4023cd47 secures a bin',
    'queue_reason wins over status (SPR waiting_for_partner)');

// The incident case: the supply leg faulted three times and the operator was
// shown nothing at all.
eq(waitingLabel({ status: 'faulted' }), BASE + ' — faulted, recovering',
    'faulted is surfaced, not hidden');

// Pre-fleet family — "acknowledged" must not read as a robot on the move.
eq(waitingLabel({ status: 'acknowledged' }), BASE + ' — acknowledged, not yet dispatched',
    'acknowledged is distinguished from in transit');
eq(waitingLabel({ status: 'queued' }), BASE + ' — queued', 'queued without a reason');

// in_transit: ETA when Core stamped one, plain wording when it did not. Absent
// and unparseable ETAs must both degrade to the plain phrase, never "undefined".
eq(waitingLabel({ status: 'in_transit' }), BASE + ' — in transit', 'in_transit, no eta stamped');
eq(waitingLabel({ status: 'in_transit', eta: '' }), BASE + ' — in transit', 'in_transit, empty eta');
eq(waitingLabel({ status: 'in_transit', eta: 'not-a-date' }), BASE + ' — in transit', 'in_transit, unparseable eta');
eq(waitingLabel({ status: 'in_transit', eta: new Date(Date.now() + 5 * 60 * 1000).toISOString() }),
    BASE + ' — ETA: ~5 min', 'in_transit with a real eta');
// dispatched reads as in transit: the partner read so when its waybill wrote the
// status, and still does now that Core tells dispatched before the robot moves.
eq(waitingLabel({ status: 'dispatched' }), BASE + ' — in transit', 'dispatched reads as in transit');

// Unknown//future statuses degrade to the base rather than rendering junk.
eq(waitingLabel({ status: 'reshuffling' }), BASE, 'unmapped status → bare base');
eq(waitingLabel({}), BASE, 'blocker with no status → bare base');

// The changeover task's chip (skipNoteOf): "Auto-skipped" only for a skip. A
// waiting position's note is the planner's reason for the desktop's Retry and
// Skip (Engine.noteWaiting), as error's and capacity_blocked's are: no chip.
vm.runInContext(extractFn(modalSrc, 'skipNoteOf') + '\nthis.skipNoteOf = skipNoteOf;', ctx);
const skipNoteOf = ctx.skipNoteOf;
const why = 'SYN-POS-01: style SYN-NEXT has no Outbound destination';
for (const state of ['waiting', 'error', 'capacity_blocked']) {
    eq(skipNoteOf({ state: state, skip_note: why }), '', state + ' carries a reason, not a skip');
}
eq(skipNoteOf({ state: 'switched', skip_note: why }), why, 'a skipped leg keeps its chip');
eq(skipNoteOf({ state: 'line_cleared', skip_note: why }), why, 'an auto-cleared drop keeps its chip');
eq(skipNoteOf({ state: 'switched' }), '', 'no note, no chip');
eq(skipNoteOf(null), '', 'no task, no chip');

console.log('operator-modal waitingLabel and skipNoteOf: ' + passed + ' passed, ' + failed + ' failed');
process.exit(failed === 0 ? 0 : 1);
