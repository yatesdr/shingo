// operator-release-purpose.test.js, a case of TestJSUnits: the board's
// per-purpose RELEASE, the button a changeover tile shows (cellCardAction via
// changeoverReleasePurpose) and the blue tile (tileView, operator-tile.js). The
// button names the station wait's purpose and posts it, so a press meant "ready"
// cannot carry an evac through "tooling done". Whether the tile draws one is the
// server's: a ready purpose it ships an offer on (service.ReleaseOffers), never
// the task's situation read here; a node the changeover leaves unchanged stays
// filled. The real functions run in a vm (lend-card.js).
//
// Scar: the tile's blue took the changeover branch whenever the tile had a task,
// found no evac on an unchanged task, and went dark mid-shift.

'use strict';

let passed = 0, failed = 0;
function eq(got, want, label) {
    if (got === want) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label + '\n   got:  ' + JSON.stringify(got) + '\n   want: ' + JSON.stringify(want));
}

const ctx = require('./lend-card.js')({ console });
const { changeoverReleasePurpose, changeoverReleaseAction, cellCardAction, tileView } = ctx;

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

// The line's tile is filled blue exactly when its panel has the RELEASE.
const CLAIM = { role: 'consume', swap_mode: 'two_robot', payload_code: 'PART-A', uop_capacity: 80 };
const kind = t => {
    const e = Object.assign({ active_claim: CLAIM, runtime: { active_bin_id: 1, remaining_uop_cached: 40 }, orders: [] }, t);
    const v = tileView(e, cellCardAction(e, CLAIM, 40));
    return v.kind + ': ' + v.says.map(x => x.text).join(' ');
};
eq(kind(tile('unchanged', [], { swap_ready: true })), 'act: Tap to release',
    "L10: an unchanged pair is filled during another node's changeover");
eq(kind(tile('evacuate', [{ purpose: 'tooling_done', ready: true, offer: OFFER }])), 'act: Tap to release',
    'a changeover leg parked at its decision fills the tile');
eq(kind(tile('evacuate', [{ purpose: 'tooling_done', ready: false }])), ': Changeover',
    'a changeover leg not yet parked does not');
eq(kind(tile(null, [{ purpose: 'swap', ready: true }])), ': ',
    'production without swap_ready does not');

console.log('operator release purpose: ' + passed + ' passed, ' + failed + ' failed');
process.exit(failed ? 1 : 0);
