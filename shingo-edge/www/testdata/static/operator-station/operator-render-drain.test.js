// Unit tests for isUnloaderWindow (operator-board-model.js): which loader tiles
// are windows of a shared unloader, whose tap opens the CLEAR panel for the slot
// rather than the tile's own panel. The tap itself (confirmUnloadSwap) is
// operator-loader-station.test.js's; what the tile says, operator-tile.test.js's.
// A case of TestJSUnits.

'use strict';

let passed = 0, failed = 0;
function eq(got, want, label) {
    if (got === want) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label + '\n   got:  ' + JSON.stringify(got) + '\n   want: ' + JSON.stringify(want));
}

const { isUnloaderWindow } = require('./lend-card.js')({ console });

function tile(role, layout) { return { loader: { role: role, layout: layout || 'shared_window' } }; }

// ── isUnloaderWindow: a shared unloader's window, not a dedicated home ──
eq(isUnloaderWindow(tile('consume')), true, 'shared unloader window → slot');
eq(isUnloaderWindow(tile('produce')), false, 'loader window → not a slot (keeps the payload board)');
eq(isUnloaderWindow(tile('consume', 'dedicated_positions')), false, 'dedicated unloader home → not a slot (keeps its per-position board)');
eq(isUnloaderWindow({ active_claim: { role: 'consume', swap_mode: 'two_robot' } }), false, 'a cell → not a slot');
eq(isUnloaderWindow({}), false, 'no loader → not a slot');

if (failed) { console.error(passed + ' passed, ' + failed + ' FAILED'); process.exit(1); }
console.log('unloader windows: ' + passed + ' passed');
