// operator-release-purpose.test.js, a case of TestJSUnits: the board's
// per-purpose RELEASE, the button a changeover tile shows (cellCardAction via
// changeoverReleasePurpose) and the blue glow (isReleaseReady,
// operator-render.js). The button names the station wait's purpose and posts
// it, so a press meant "ready" cannot carry an evac through "tooling done".
// Whether the tile draws one is the server's: a ready purpose it ships an
// offer on (service.ReleaseOffers), never the task's situation read here; a
// node the changeover leaves unchanged keeps its glow. The real functions run
// in a vm.
//
// Scar: the glow took the changeover branch whenever the tile had a task,
// found no evac on an unchanged task, and went dark mid-shift.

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

function extractFn(src, name) {
    const start = src.indexOf('function ' + name + '(');
    if (start < 0) throw new Error('function ' + name + ' not found');
    const open = src.indexOf('{', start);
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
const renderSrc = fs.readFileSync(path.join(SRC_DIR, 'operator-render.js'), 'utf8');
const ctx = { console };
vm.createContext(ctx);
for (const fn of ['changeoverReleasePurpose', 'changeoverReleaseAction']) {
    vm.runInContext(extractFn(modalSrc, fn), ctx);
}
vm.runInContext(extractFn(renderSrc, 'isReleaseReady'), ctx);
const { changeoverReleasePurpose, changeoverReleaseAction, isReleaseReady } = ctx;

const NODE = { id: 12, process_id: 3 };
const tile = (situation, purposes, extra) => Object.assign({
    node: NODE,
    changeover_task: situation ? { situation: situation } : null,
    release_purposes: purposes,
}, extra || {});
// OFFER is an offer the server put on a purpose: the tile draws its
// changeover RELEASE.
const OFFER = { header: 'sets_down', pull: false, count: false, buttons: ['release'], asks: true };

// The button names the wait the leg is parked at.
let t = tile('evacuate', [{ purpose: 'tooling_done', ready: true, offer: OFFER }]);
eq(changeoverReleasePurpose(t), 'tooling_done', 'an evac parked at its tooling wait owes tooling done');
let a = changeoverReleaseAction(t, 'tooling_done');
eq(a.label, 'RELEASE: TOOLING DONE', 'the button says which decision it makes');
eq(a.action, 'release-prompt:/api/processes/3/changeover/release?node_id=12&purpose=tooling_done|purpose:tooling_done',
    'and posts that purpose for that node, opening the offer on that purpose');
eq(changeoverReleaseAction(tile('swap', []), 'ready').label, 'RELEASE: READY', 'a ready wait reads READY');

// The earliest owed decision first; a purpose present but not parked offers none.
t = tile('swap', [{ purpose: 'ready', ready: false }, { purpose: 'tooling_done', ready: true, offer: OFFER }]);
eq(changeoverReleasePurpose(t), 'tooling_done', 'only a purpose a leg is parked at is offered');
eq(changeoverReleasePurpose(tile('swap', [{ purpose: 'ready', ready: false }])), null,
    'a leg still driving to its ready wait offers no RELEASE yet');

// The production arms keep what is theirs: the server ships no offer at an
// unchanged node, nor on swap, and the page draws no changeover RELEASE
// without one, whatever the task says.
eq(changeoverReleasePurpose(tile('unchanged', [{ purpose: 'swap', ready: true }])), null,
    'an unchanged node keeps its production button (L10)');
eq(changeoverReleasePurpose(tile(null, [{ purpose: 'swap', ready: true }])), null,
    'no changeover: no changeover button');
eq(changeoverReleasePurpose(tile('swap', [{ purpose: 'ready', ready: true }])), null,
    'a ready purpose the server put no offer on draws no changeover RELEASE, task or not');
eq(changeoverReleasePurpose(tile(null, [{ purpose: 'ready', ready: true, offer: OFFER }])), 'ready',
    'the page reads the offer, not the task: the server decided the button');
eq(changeoverReleasePurpose(tile('swap', undefined)), null,
    'a leg with no stored purposes (created before Edge v8) falls through to the old arms');

// The glow.
eq(isReleaseReady(tile('unchanged', [], { swap_ready: true })), true,
    "L10: an unchanged pair keeps its glow during another node's changeover");
eq(isReleaseReady(tile('evacuate', [{ purpose: 'tooling_done', ready: true, offer: OFFER }])), true,
    'a changeover leg parked at its decision glows');
eq(isReleaseReady(tile('evacuate', [{ purpose: 'tooling_done', ready: false }])), false,
    'a changeover leg not yet parked does not');
eq(isReleaseReady(tile(null, [{ purpose: 'swap', ready: true }])), false,
    'production without swap_ready does not glow: a single-robot release has no ready moment');

console.log('operator release purpose: ' + passed + ' passed, ' + failed + ' failed');
process.exit(failed ? 1 : 0);
