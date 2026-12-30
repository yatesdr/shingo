// lend-card.js — what a line's card and its tile are decided by, real, for a
// floor test that builds its vm context by hand: the panel's pure functions
// (operator-modal.js), the tile's (operator-tile.js) and what the two read. A
// name the test has lent already (renderModal's DOM, getView) is the test's.
//
//   require('./lend-card.js')(ctx);   // ctx: a vm context, or an object to make one
//
// Not a test itself: it sits in testdata, outside the module's embed.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');
const lendCount = require('./lend-count.js');
const { script, fnSource } = lendCount;

const SRC_DIR = path.join(__dirname, '..', '..', '..', 'static', 'operator-station');
const read = f => fs.readFileSync(path.join(SRC_DIR, f), 'utf8');

// Pure in what they are handed: no element is read when the file loads.
const MODAL = ['isStationReleasable', 'changeoverReleasePurpose', 'changeoverReleaseAction', 'swapPair', 'releasedHeld', 'pairWaitAction', 'causesOf',
    'coreWaitAction', 'cellCardAction', 'sendBackCard', 'ordersSaid', 'partCause', 'panelRows', 'panelRow', 'skipNoteOf', 'actionBtn', 'sendsAtTap',
    'loaderOffersClear', 'inWindow', 'pressIsStale', 'renderModal'];

module.exports = function lendCard(ctx) {
    const lent = Object.assign({}, ctx);
    if (!('serverNow' in lent)) lent.serverNow = () => Date.now();
    if (!('esc' in lent)) lent.esc = s => String(s == null ? '' : s);
    if (!('posting' in lent)) lent.posting = new Set();
    lendCount(ctx);
    ['order-status.js', 'operator-window-state.js', 'operator-board-model.js', 'operator-tile.js'].forEach(function (f) {
        vm.runInContext(script(read(f)), ctx, { filename: f });
    });
    ['fillColor', 'levelOf', 'formatETA', 'distinctQueueCauses'].forEach(function (fn) {
        vm.runInContext(fnSource(read('operator-util.js'), fn), ctx, { filename: 'operator-util.js#' + fn });
    });
    const modal = read('operator-modal.js');
    // No finger is on the panel.
    vm.runInContext('var pressInFlight = false, pendingEntry = null;', ctx);
    // The panel's fixed words: a const of one string, or of one button.
    (modal.match(/^const [A-Z_]+ = (?:'[^']*'|\{[^}]*\});/gm) || []).forEach(function (c) {
        vm.runInContext(c.replace('const ', 'var '), ctx, { filename: 'operator-modal.js' });
    });
    MODAL.forEach(function (fn) { vm.runInContext(fnSource(modal, fn), ctx, { filename: 'operator-modal.js#' + fn }); });
    return Object.assign(ctx, lent);
};
