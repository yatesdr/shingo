// operator-release-single-outcome.test.js, a case of TestJSUnits: what a
// release posts (operator-release.js). An offer that asks nothing (the
// server's release.Offer, asks false) posts its one button's body at the
// press and opens no prompt (openReleasePrompt), whatever else the tile says;
// an offer that asks opens its screen. The bodies are asserted field by field
// (releaseButtonBody), and RELEASE SHORT's two answers. Which release asks is
// release.OfferFor's, pinned by TestOfferGolden.
//
// Scar: both plants reported tapping RELEASE twice for one action: the prompt
// answered it with RELEASE FULL / RELEASE EMPTY.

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
function truthy(got, label) {
    if (got) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label + '\n   got: ' + JSON.stringify(got));
}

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

// operator-release.js touches document at module scope, so lift the
// functions out rather than evaluating the module, and stand in for the
// modal, the post and the toast with recorders.
const src = fs.readFileSync(path.join(SRC_DIR, 'operator-release.js'), 'utf8');
let posted = [], closed = [], toasts = [], screens = [];
const ctx = vm.createContext({
    console: console,
    getView: () => ({ station: { name: 'P400' } }),
    modalOpening: () => 7,
    closeModalFrom: (o) => { closed.push(o); },
    postAction: (url, body) => { posted.push({ url: url, body: body }); return Promise.resolve(true); },
    loadViewRef: null,
    toast: (words) => { toasts.push(words); },
    STATION_TOASTS: {},
    renderReleaseFullPrompt: () => { screens.push('short'); },
    renderReleasePromptStep1: () => { screens.push('step1'); },
});
require('./lend-count.js')(ctx);
vm.runInContext(
    'let releasePromptState = null;\n' +
    ['calledByFromView', 'releasedNothingBody', 'releaseBody', 'releaseButtonBody', 'releaseOfferOf']
        .map((f) => extractFn(src, f)).join('\n') + '\n' +
    'async ' + extractFn(src, 'openReleasePrompt') + '\n' +
    'this.releaseButtonBody = releaseButtonBody; this.calledByFromView = calledByFromView;\n' +
    'this.openReleasePrompt = openReleasePrompt; this.promptState = () => releasePromptState;\n' +
    'this.resetPrompt = () => { releasePromptState = null; };', ctx);
const { releaseButtonBody, calledByFromView, openReleasePrompt } = ctx;

function reset() { posted = []; closed = []; toasts = []; screens = []; ctx.resetPrompt(); }
const URL = '/api/orders/41/release';
const tileWith = (offer, extra) => Object.assign({ release_offers: { 41: offer } }, extra || {});
const PRODUCE = { header: '', pull: false, count: false, buttons: ['release'], asks: false };
const EMPTY = { header: 'steady', pull: true, count: false, buttons: ['release_empty'], asks: false };
const ASKS = { header: 'steady', pull: true, parts: ['PART-A'], count: true,
    buttons: ['release_partial', 'bin_empty'], asks: true };

(async function main() {

// ── an offer that asks nothing posts at the press ────────────────────────

reset();
await openReleasePrompt(URL, tileWith(PRODUCE), '41');
eq(posted.length, 1, 'a release that asks nothing posts once, at the press');
eq(posted[0] && posted[0].url, URL, 'to the door the button names');
const p = posted[0] && posted[0].body;
// A PRODUCE RELEASE CARRIES NO DISPOSITION: capture_lineside with an empty
// qty_by_part is the RELEASE EMPTY wire shape (ComputeReleaseRemainingUOP
// turns it into &0 and Core clears the carrier), and an absent mode reaches
// its default, "no manifest action".
//
// Scar: the RELEASE FULL button sent capture_lineside with an empty
// qty_by_part, inert only while the produce-role branch discarded the
// disposition; releaseOrderDropFastPath skips that branch, so at a changeover
// it emptied full bins (at Hopkinsville, 46 wipes and 140,762 parts).
eq(p && p.disposition, undefined, 'RELEASE posts NO disposition: the bin goes out as it is');
// No lineside fields at all, rather than empty ones: an empty qty_by_part is
// still an ANSWER to "what was pulled to lineside?", and the answer it encodes
// is "nothing, so the bin is empty".
eq(p && p.qty_by_part, undefined, 'RELEASE carries no qty_by_part: it answers no lineside question');
eq(p && p.called_by, 'P400', 'RELEASE names the station');
eq(JSON.stringify(closed), '[7]', 'a yes closes the modal it came from');
eq(ctx.promptState(), null, 'and opens no prompt');

reset();
await openReleasePrompt(URL, tileWith(EMPTY), '41');
eq(posted[0] && posted[0].body.disposition, 'capture_lineside', 'RELEASE EMPTY posts capture_lineside');
eq(JSON.stringify(posted[0] && posted[0].body.qty_by_part), '{}', 'with nothing pulled: the cart goes back at 0');

// The page decides nothing: the tile's claim, count, task and short change
// nothing; only the offer does.
reset();
await openReleasePrompt(URL, tileWith(PRODUCE, { active_claim: { role: 'consume' },
    runtime: { remaining_uop_cached: 40 }, changeover_task: { situation: 'evacuate' }, release_short: true }), '41');
eq(posted.length === 1 && posted[0].body.disposition, undefined,
    'the same offer posts the same body whatever else the tile says');

// ── an offer that asks opens its screen ──────────────────────────────────

reset();
await openReleasePrompt(URL, tileWith(ASKS, { runtime: { remaining_uop_cached: 33 } }), '41');
eq(posted.length, 0, 'a release that asks posts nothing at the press');
eq(screens.join(','), 'step1', 'it opens the prompt');
const st = ctx.promptState();
eq(st && st.offer, ASKS, 'the prompt holds the offer it draws');
eq(st && st.payloads.join(','), 'PART-A', 'the chips are the offer\'s parts');
eq(st && st.selected['PART-A'], 33, 'one part is prefilled with the count');
eq(st && st.partialCount, 33, 'RELEASE PARTIAL starts at the count');

reset();
await openReleasePrompt(URL, tileWith({ header: 'returns', pull: false, parts: ['PART-A'], count: true,
    buttons: ['release_partial', 'bin_empty'], asks: true }, { runtime: { remaining_uop_cached: 33 } }), '41');
eq(ctx.promptState() && ctx.promptState().payloads.length, 0, 'an offer that does not pull shows no chips');

reset();
await openReleasePrompt(URL, tileWith({ header: 'short', buttons: ['release_full'], asks: true }), '41');
eq(screens.join(','), 'short', 'RELEASE SHORT opens its own screen');
eq(posted.length, 0, 'and posts nothing yet');

// The key finds the offer: a changeover RELEASE's on its purpose, the pair's.
reset();
await openReleasePrompt('/api/processes/3/changeover/release?node_id=12&purpose=ready',
    { release_purposes: [{ purpose: 'ready', ready: true, offer: PRODUCE }] }, 'purpose:ready');
eq(posted.length, 1, 'a changeover RELEASE opens the offer on its purpose');
reset();
await openReleasePrompt('/api/process-nodes/12/release-staged', { release_offers: { pair: ASKS } }, 'pair');
eq(screens.join(','), 'step1', 'the pair opens the pair\'s offer');

// No offer: nothing is guessed.
reset();
await openReleasePrompt(URL, tileWith(PRODUCE), '42');
eq(posted.length + screens.length, 0, 'a release with no offer on the board posts nothing and opens nothing');
eq(toasts.length, 1, 'and says so');

// ── each button's body ───────────────────────────────────────────────────

const partial = releaseButtonBody('release_partial', { partialCount: 12, partialCountSuggested: 30 }, 'P400');
eq(partial.disposition, 'send_partial_back', 'RELEASE PARTIAL sends the cart back with a count');
eq(partial.partial_count, 12, 'the count the keypad holds');
eq(partial.partial_count_suggested, 30, 'beside the count the screen opened with, so Core can audit an override');
eq(releaseButtonBody('bin_empty', {}, 'P400'), null, 'BIN EMPTY posts nothing by itself: it confirms first');
eq(releaseButtonBody('release_full', {}, 'P400'), null, 'RELEASE SHORT\'s answers are its screen\'s');

// ── called_by matches the server's TrimSpace ─────────────────────────────
//
// A station row created with " " is truthy in JS. Shipped as called_by=" " the
// backend rejects it as "release requires called_by", and the operator gets an
// error on a release that skipped the modal — worse than the extra tap.
const blankCtx = vm.createContext({ console: console, getView: () => ({ station: { name: '   ' } }) });
vm.runInContext(extractFn(src, 'calledByFromView') + '\nthis.calledByFromView = calledByFromView;', blankCtx);
eq(blankCtx.calledByFromView(), 'operator', 'whitespace-only station name falls back');

const noStationCtx = vm.createContext({ console: console, getView: () => null });
vm.runInContext(extractFn(src, 'calledByFromView') + '\nthis.calledByFromView = calledByFromView;', noStationCtx);
eq(noStationCtx.calledByFromView(), 'operator', 'no view falls back');
eq(calledByFromView(), 'P400', 'a real station name is used verbatim');

// ── RELEASE SHORT asks: partial or full ──────────────────────────────────
//
// The one produce release with a choice in it, the offer's "short" screen:
// the person at the line may see a full cart the count calls short. RELEASE
// PARTIAL posts the plain produce body; RELEASE FULL adds declare_full and
// nothing else — no disposition, so it can never be the RELEASE EMPTY wire
// shape that wiped full bins at Hopkinsville.
const fullCtx = vm.createContext({ console: console, esc: (v) => String(v), getView: () => ({ station: { name: 'P400' } }) });
require('./lend-count.js')(fullCtx);
vm.runInContext(
    extractFn(src, 'releaseFullBody') + '\n' +
    extractFn(src, 'releaseFullPromptHTML') + '\n' +
    'this.releaseFullBody = releaseFullBody; this.releaseFullPromptHTML = releaseFullPromptHTML;', fullCtx);
const short = { active_claim: { role: 'produce', uop_capacity: 2400 }, runtime: { remaining_uop_cached: 1990 }, release_short: true };
const fb = fullCtx.releaseFullBody('P400');
eq(fb.declare_full, true, 'RELEASE FULL declares');
eq(fb.called_by, 'P400', 'RELEASE FULL names who declared it');
eq(fb.disposition, undefined, 'RELEASE FULL carries no disposition — it cannot clear the bin');
eq(fb.qty_by_part, undefined, 'RELEASE FULL answers no lineside question');
eq(releaseButtonBody('release', {}, 'P400').declare_full, undefined, 'the plain produce body (RELEASE PARTIAL) does not declare');

const html = fullCtx.releaseFullPromptHTML(short);
truthy(html.indexOf('Counted 1990 of 2400') >= 0, 'the prompt shows the count against the pack');
truthy(html.indexOf('data-action="release-short-partial"') >= 0 && html.indexOf('>RELEASE PARTIAL<') >= 0, 'RELEASE PARTIAL is offered');
truthy(html.indexOf('data-action="release-short-full"') >= 0 && html.indexOf('>RELEASE FULL<') >= 0, 'RELEASE FULL is offered');
truthy(html.indexOf('data-action="release-cancel"') >= 0, 'CANCEL is offered');

console.log('release single-outcome: ' + passed + ' passed, ' + failed + ' failed');
process.exit(failed === 0 ? 0 : 1);
})();
