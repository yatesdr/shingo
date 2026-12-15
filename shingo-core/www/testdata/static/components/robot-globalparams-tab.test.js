// robot-globalparams-tab.test.js — the client-side comparison rules, pinned
// from the JS side. Run under plain node by TestGlobalParamsTabJS
// (globalparams_tab_jsrules_test.go), the plantclock convention. Exit 0 on
// pass.
//
// WHY THIS FILE EXISTS: the tab's comparison is
// client-side by design (the master dropdown must not refetch), so the row
// filter, red-beats-blue, the "(Default)" drift marker and the JS mirror
// of globalparams.Equal live where no Go test can reach them. This file
// drives the REAL module (loaded unmodified through the realm's ES-module
// loader) with the same vectors the Go suite pins, so a silent edit on
// either side fails a test on both sides.
//
// Vectors are the measured evidence: MaxSpinRotAcc noise (1e-5 apart, one
// firmware truncates to 29.99999), ObsExpansion's real change (0.1 → 0.04,
// 6e-2), the FG_ALAWYS_REPLAN drift shape (at own default, differs from
// master), and the AMR-01 presence diffs (param on one robot, absent on the
// master).

'use strict';

const path = require('path');

const REPO = path.join(__dirname, '..', '..', '..', '..', '..');
const { makeRealm } = require(path.join(REPO, 'shared', 'testdata', 'helper-pins-harness', 'world.js'));

const realm = makeRealm({ surface: 'core' });
const tab = realm.load('/static/components/robot-globalparams-tab.js');

let failures = 0;
function check(name, cond, detail) {
    if (cond) return;
    failures++;
    console.log('FAIL ' + name + (detail ? ': ' + detail : ''));
}
function eq(name, got, want) {
    check(name, got === want, 'got ' + JSON.stringify(got) + ', want ' + JSON.stringify(want));
}

// ── equal: the JS mirror of globalparams.Equal ────────────────────────────
// The same vectors TestEqual_FloatTolerance pins in Go.

eq('float noise (1e-5) is equal', tab.equal('double', '29.99999', '29.999999999999996'), true);
eq('float noise (exact 30) is equal', tab.equal('double', '30', '29.999999999999996'), true);
eq('a real change (6e-2) is unequal', tab.equal('double', '0.1', '0.04'), false);
eq('identical values are equal', tab.equal('double', '1.0', '1.0'), true);
eq('uint32 compares exactly', tab.equal('uint32', '20', '5'), false);
eq('uint32 equal', tab.equal('uint32', '502', '502'), true);
eq('string equal', tab.equal('string', 'AMR-02', 'AMR-02'), true);
eq('string unequal', tab.equal('string', 'AMR-02', 'AMR-03'), false);
eq('untyped (bool spelling) equal', tab.equal('', 'true', 'true'), true);
eq('untyped (bool spelling) unequal', tab.equal('', 'true', 'false'), false);
eq('type match is case-insensitive (double)', tab.equal('Double', '30', '29.999999999999996'), true);
eq('one side unparseable falls back to exact', tab.equal('double', 'abc', 'abc'), true);
eq('one side unparseable, unequal', tab.equal('double', 'abc', 'abd'), false);

// ── cellState: one cell's state under the settled precedence ─────────────

const row = (v, d, type) => ({ value: v, default: d, type: type || 'double' });

// modified from own default, no Compare: plain, shows the value.
let st = tab.cellState(row('0.33', '1.0'), row('0.33', '1.0'), { compared: false, isMaster: false });
eq('modified cell is plain', st.cls, '');
eq('modified cell shows the value', st.text, '0.33');

// at own default, no Compare: blue, shows the DEFAULT (
// the spec's "at-default cells show the row's stored defaultValue").
st = tab.cellState(row('1.0', '1.0'), row('1.0', '1.0'), { compared: false, isMaster: false });
eq('at-default cell is blue', st.cls, 'dc-cell dc-blue');
eq('at-default cell shows the default', st.text, '1.0');

// Compare, manual difference: the robot's 0.33 against the master's 1.0 —
// red, bare value.
st = tab.cellState(row('0.33', '1.0'), row('1.0', '1.0'), { compared: true, isMaster: false });
eq('manual difference is red', st.cls, 'dc-cell dc-red');
eq('manual red shows the bare value', st.text, '0.33');

// Compare, drift: at own default AND differs from master (the
// FG_ALAWYS_REPLAN shape) — red BEATS blue, and the value carries
// "(Default)" inline.
st = tab.cellState(row('True', 'True', 'bool'), row('False', 'False', 'bool'), { compared: true, isMaster: false });
eq('drift cell is red, not blue (red beats blue)', st.cls, 'dc-cell dc-red');
eq('drift red carries the (Default) marker', st.text, 'True (Default)');

// Compare, robot LACKS the param the master has: absence is a compared
// state — a red dash (deviceconfig's StateAbsentDiffers lesson; the AMR-01
// presence diffs are the live case).
st = tab.cellState(null, row('5.0', '3.0'), { compared: true, isMaster: false });
eq('robot-lacks-master-has is a red dash', st.cls, 'dc-cell dc-red');
eq('robot-lacks-master-has renders the dash', st.text, '—');

// Compare, robot HAS the param the master lacks: red, shows the value.
st = tab.cellState(row('0.33', '1.0'), null, { compared: true, isMaster: false });
eq('robot-has-master-lacks is red', st.cls, 'dc-cell dc-red');
eq('robot-has-master-lacks shows the value', st.text, '0.33');

// No Compare, robot lacks the param: grey absent dash, never red.
st = tab.cellState(null, row('5.0', '3.0'), { compared: false, isMaster: false });
eq('absent without Compare is grey', st.cls, 'gp-absent');

// The master's own cell never reds against itself. NOTE: through the real
// call shape this vector is vacuous —
// the renderer passes the SAME row object as r and m for the master's
// column, so equal(r, m) holds by data identity; the isMaster flag in
// cellState is kept defensive, and this vector documents that defense.
st = tab.cellState(row('0.33', '1.0'), row('0.33', '1.0'), { compared: true, isMaster: true });
eq('the master column never reds', st.cls, '');

// Pending and no-value: the yellow family (a robot not
// yet pulled must be visible, not missing). PENDING BEATS RED (: a pending cell stays yellow even in Compare mode —
// cellState checks pending before the compared branch, and this vector is
// what pins that order.
st = tab.cellState(null, null, { compared: false, isMaster: false, pending: true });
eq('pending cell is yellow', st.cls, 'dc-cell dc-yellow');
eq('pending cell renders the ellipsis', st.text, '…');
st = tab.cellState(row('0.33', '1.0'), row('1.0', '1.0'), { compared: true, isMaster: false, pending: true });
eq('pending beats red under Compare', st.cls, 'dc-cell dc-yellow');
st = tab.cellState(null, null, { compared: false, isMaster: false, noValue: true });
eq('no-value cell is yellow', st.cls, 'dc-cell dc-yellow');
eq('no-value cell renders the dash', st.text, '—');

// The known JS/Go parse divergence, PINNED as shipped: parseFloat accepts
// trailing garbage where Go's
// ParseFloat fails into string comparison, so '30abc' compares equal to
// '30' here and unequal in Go — unreachable through the stored path
// (ValueString emits canonical numbers), documented rather than fixed;
// if strictness ever lands, these two vectors change with it.
eq('documented divergence: trailing garbage parses (JS only)', tab.equal('double', '30abc', '30'), true);
eq('documented divergence: NaN-string self-compares (JS only)', tab.equal('double', 'NaN', 'NaN'), true);

// ── rowShows: the row filter — modified OR (Compare-mode) mismatch ───────

const rows = (pairs) => new Map(pairs); // [vehicle, row-or-null]
const masterRow = (vehicle, r) => ({ vehicle: vehicle, row: r });

// A modified param anywhere shows the row without Compare.
eq('modified row shows (no Compare)',
    tab.rowShows(rows([['AMR-02', row('0.33', '1.0')]]), masterRow('AMR-02', row('0.33', '1.0')), false), true);

// All at default, no Compare: no row.
eq('all-at-default row hides (no Compare)',
    tab.rowShows(rows([['AMR-02', row('1.0', '1.0')]]), masterRow('AMR-02', row('1.0', '1.0')), false), false);

// Compare, value mismatch: the row shows.
eq('value mismatch shows the row (Compare)',
    tab.rowShows(rows([['AMR-02', row('0.33', '1.0')]]), masterRow('AMR-03', row('1.0', '1.0')), true), true);

// Compare, drift only (everyone at their own defaults, values differ):
// the row shows — this is option B's whole point.
eq('drift-only row shows (Compare)',
    tab.rowShows(
        rows([['AMR-01', row('True', 'True', 'bool')], ['AMR-02', row('False', 'False', 'bool')]]),
        masterRow('AMR-02', row('False', 'False', 'bool')), true), true);

// Compare, presence diff: the robot has what the master lacks — the row
// shows even though nobody modified anything (the AMR-01 22/13 case).
eq('robot-has-master-lacks shows the row (Compare)',
    tab.rowShows(
        rows([['AMR-01', row('True', 'False', 'bool')], ['AMR-02', null]]),
        masterRow('AMR-02', null), true), true);

// Compare, presence diff the other way: the robot lacks what the master has.
eq('robot-lacks-master-has shows the row (Compare)',
    tab.rowShows(
        rows([['AMR-01', null], ['AMR-02', row('0.33', '1.0')]]),
        masterRow('AMR-02', row('0.33', '1.0')), true), true);

// Mismatch rows are a Compare-mode view: the same presence
// diff, no Compare, nothing modified — no row.
eq('presence diff hides without Compare',
    tab.rowShows(
        rows([['AMR-01', row('True', 'True', 'bool')], ['AMR-02', null]]),
        masterRow('AMR-02', null), false), false);

// A NO-DATA robot (pending, failed, or never
// pulled) never enters the row filter's rows map — the fixed visibleRows
// builds the map from data-bearing columns only. The two shapes that used
// to fabricate rows: a master with data and NO other data-bearing robot
// (first pull where the fleet failed, or mid-walk with Compare on), and a
// master alone at its defaults.
eq('no other data-bearing robot: no fabricated rows (F-A)',
    tab.rowShows(
        rows([['AMR-02', row('False', 'False', 'bool')]]),
        masterRow('AMR-02', row('False', 'False', 'bool')), true), false);
eq('empty rows map (all robots no-data): no rows (F-A)',
    tab.rowShows(rows([]), masterRow('AMR-02', row('False', 'False', 'bool')), true), false);

// The advanced flag is display metadata only: it NEVER filters a row. A
// modified param shows however it is flagged — an advanced-off filter
// once hid eight modified lines (BackBasedOnRecPath, FG_DWA,
// FG_AVOID_ADVANCED, ManualSlowDownDist, ManualStopDist,
// EmergencyStopDist, RobotName, RobotNote), so the checkbox is gone.
eq('advanced-flagged modified row shows (no Compare)',
    tab.rowShows(rows([['AMR-02', { value: '1.5', default: '0.2', type: 'double', advanced: true }]]),
        masterRow('AMR-02', row('1.5', '0.2')), false), true);
eq('the advanced toggle is gone from the module surface',
    typeof tab.toggleAdvancedGlobalParams, 'undefined');

if (failures) {
    console.log('robot-globalparams-tab: ' + failures + ' failure(s)');
    process.exit(1);
}
console.log('robot-globalparams-tab: ok');
