// operator-release-offer.test.js, a case of TestJSUnits: the release screen
// draws the server's offer and decides nothing (releasePromptStep1HTML,
// operator-release.js). Each header key has its words; PULL PARTS and its
// chips show only when the offer pulls, the count's keypad only when it asks
// one, and the buttons are the offer's, in its order. The same offer draws the
// same screen whatever else the tile says (its claim, count, task, short) and
// whatever door the button posts to. What a release offers is
// release.OfferFor's, pinned by TestOfferGolden, whose rows carry the
// screen this page drew before.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', 'static', 'operator-station');

let passed = 0, failed = 0;
function check(cond, label, detail) {
    if (cond) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label + (detail ? '\n   ' + detail : ''));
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

// operator-release.js imports modules and touches the DOM at module scope, so
// lift the screen's functions out and give them the escape they import.
const src = fs.readFileSync(path.join(SRC_DIR, 'operator-release.js'), 'utf8');
const ctx = vm.createContext({ esc: (s) => String(s) });
require('./lend-count.js')(ctx);
vm.runInContext(
    /^const PULL_PARTS_LABEL = .*$/m.exec(src)[0] + '\n' +
    ['releaseHeaderWords', 'releaseButtonHTML', 'chipRatio', 'releasePromptStep1HTML'].map((f) => extractFn(src, f)).join('\n') +
    '\nthis.releasePromptStep1HTML = releasePromptStep1HTML;', ctx);
const { releasePromptStep1HTML } = ctx;

// state is the prompt as openReleasePrompt builds it for offer: the chips are
// the offer's parts when it pulls, prefilled with the count when there is one.
const state = (offer, count, entry) => {
    const payloads = offer.pull ? (offer.parts || []) : [];
    const selected = {};
    payloads.forEach((c) => { selected[c] = payloads.length === 1 ? count : 0; });
    return { offer, payloads, selected, partialCount: count, partialCountSuggested: count,
        url: '/api/orders/41/release', entry: entry || { runtime: { remaining_uop_cached: count } } };
};
const draw = (offer, count, entry) => releasePromptStep1HTML(state(offer, count, entry));

// ── the steady state ─────────────────────────────────────────────────────

const STEADY = { header: 'steady', pull: true, parts: ['SYN-PART'], count: true,
    buttons: ['release_partial', 'bin_empty'], asks: true };
const steady = draw(STEADY, 33);
check(steady.includes('Anything pulled to lineside during the swap?'), 'the steady header asks what was pulled', steady);
check(steady.includes('data-action="release-pick:SYN-PART"'), 'it shows the offer\'s part chips', steady);
check(steady.includes('data-action="release-submit-parts"'), 'and PULL PARTS', steady);
check(steady.includes('data-action="release-partial-edit">33 UoP'), 'the count\'s keypad, at the count', steady);
// The keypad shows only where the offer asks a count, and that release takes
// the line's bin away (release.OfferFor): its label says that and no more.
const keypadWords = 'Bin leaving the line with:';
check(steady.includes(keypadWords) && !steady.includes('supermarket'), 'the keypad says the bin leaves the line, nowhere named', steady);
check(steady.includes('data-action="release-submit:release_partial">RELEASE PARTIAL<'), 'RELEASE PARTIAL posts its button', steady);
check(steady.includes('data-action="release-underpack-confirm">BIN IS EMPTY — THE COUNT IS WRONG<'), 'BIN EMPTY confirms first', steady);
check(steady.indexOf('RELEASE PARTIAL') < steady.indexOf('BIN IS EMPTY'), 'the buttons in the offer\'s order', steady);
check(steady.includes('data-action="release-cancel"'), 'and CANCEL', steady);

const none = draw({ header: 'steady', pull: true, count: false, buttons: ['release_empty'], asks: true }, 0);
check(none.includes('No allowed payloads on this node.'), 'a pull with no parts says the node allows none', none);
check(none.includes('data-action="release-submit:release_empty">RELEASE EMPTY<'), 'RELEASE EMPTY posts its button', none);
check(!none.includes('release-partial-edit'), 'an offer that asks no count has no keypad', none);

// ── a changeover ─────────────────────────────────────────────────────────

const returnsWords = 'Changeover: the bin on the line leaves on this release.';
const returns = draw({ header: 'returns', pull: false, count: true, buttons: ['release_partial', 'bin_empty'], asks: true }, 33);
check(returns.includes(returnsWords), 'returns says the bin on the line leaves', returns);
// At 0 the same header stands over RELEASE EMPTY, and the Edge cannot know
// where the bin goes: the words claim neither parts nor a supermarket.
const returnsEmpty = draw({ header: 'returns', pull: false, count: false, buttons: ['release_empty'], asks: true }, 0);
check(returnsEmpty.includes(returnsWords), 'returns at 0 says the same', returnsEmpty);
check(!returnsEmpty.includes('with its parts') && !returnsEmpty.includes('supermarket'),
    'returns at 0 claims no parts and no destination', returnsEmpty);
check(!returns.includes('release-submit-parts') && !returns.includes('release-pick:'), 'an offer that does not pull shows no PULL PARTS', returns);
check(returns.includes('RELEASE PARTIAL') && returns.includes('33 UoP'), 'it sends the cart back with its count', returns);
check(returns.includes(keypadWords) && !returns.includes('supermarket'), 'the keypad under returns says the same', returns);

const setsDown = draw({ header: 'sets_down', pull: false, count: false, buttons: ['release'], asks: true }, 30);
check(setsDown.includes('Changeover: the robot sets a bin down on the line. Nothing leaves the line on this release.'),
    'sets_down says a bin goes onto the line', setsDown);
// A part change's supply release sets down the bin its robot carries:
// nothing waited, so the words say no bin was waiting.
check(!setsDown.includes('waiting'), 'sets_down names no waiting bin', setsDown);
check(setsDown.includes('data-action="release-submit:release">RELEASE<'), 'its one button is RELEASE', setsDown);
check(!setsDown.includes('release-partial-edit') && !setsDown.includes('supermarket'), 'no count, and nothing to the supermarket', setsDown);
check(!setsDown.includes('RELEASE PARTIAL') && !setsDown.includes('RELEASE EMPTY') && !setsDown.includes('BIN EMPTY'),
    'no button that states a count', setsDown);

const passes = draw({ header: 'passes', pull: false, count: false, buttons: ['release'], asks: true }, 30);
check(passes.includes('Changeover: nothing leaves or reaches the line on this release.'), 'passes says the line is untouched', passes);

// ── the page decides nothing ─────────────────────────────────────────────

const others = [
    { runtime: { remaining_uop_cached: 33 } },
    { runtime: { remaining_uop_cached: 33 }, changeover_task: { situation: 'evacuate' } },
    { runtime: { remaining_uop_cached: 33 }, active_claim: { role: 'produce', payload_code: 'OTHER' }, release_short: true },
    { runtime: { remaining_uop_cached: 0 }, release_purposes: [{ purpose: 'tooling_done', ready: true }] },
];
for (const offer of [STEADY, { header: 'sets_down', pull: false, count: false, buttons: ['release'], asks: true }]) {
    const want = draw(offer, 33, others[0]);
    for (const entry of others.slice(1)) {
        const s = state(offer, 33, entry);
        s.url = '/api/processes/3/changeover/release?node_id=12&purpose=tooling_done';
        check(releasePromptStep1HTML(s) === want, 'the same offer draws the same screen whatever the tile or door says (' +
            offer.header + ', ' + JSON.stringify(entry) + ')');
    }
}
// What the page once decided from, it no longer reads: the task's situation,
// RELEASE SHORT, and which door the button posts to.
for (const fact of ['changeover_task', 'release_short', '/changeover/release', 'situation']) {
    check(!src.includes(fact), 'operator-release.js reads no ' + fact + ': the offer is the server\'s');
}

console.log('operator release offer: ' + passed + ' passed, ' + failed + ' failed');
process.exit(failed === 0 ? 0 : 1);
