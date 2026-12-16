// orders.release-confirm.test.js, a case of TestJSUnits: the Orders page's
// Release asks what the station asks. It opens the count prompt only where the
// order's offer shows the count keypad (data-release-keypad="yes"); otherwise
// it confirms, with the page's primary button (a release is not destructive:
// shared/layer.js draws the OK as .btn-primary only when danger is false), and
// posts the offer's one button (data-release-button) with the body the station
// posts for it (operator-release.js releaseButtonBody). It lifts releaseOrder
// out of orders.js and stubs what it imports.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', '..', 'static', 'js', 'pages');

let passed = 0, failed = 0;
function check(cond, label, detail) {
    if (cond) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label + (detail ? '\n   ' + detail : ''));
}

// asyncFn is the text of an async function declaration, braces balanced; fn,
// of a plain one.
function asyncFn(src, name) { return lift(src, 'async function ' + name + '('); }
function fn(src, name) { return lift(src, '\nfunction ' + name + '('); }
function lift(src, head) {
    const start = src.indexOf(head);
    if (start < 0) throw new Error(head.trim() + ' not found');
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

const src = fs.readFileSync(path.join(SRC_DIR, 'orders.js'), 'utf8');
const station = fs.readFileSync(path.join(SRC_DIR, '..', '..', 'operator-station', 'operator-release.js'), 'utf8');

(async () => {
    const asked = [];
    const posted = [];
    const ctx = vm.createContext({
        confirm: async (message, opts) => { asked.push({ kind: 'confirm', message, opts: opts || {} }); return true; },
        prompt: async (message, opts) => { asked.push({ kind: 'prompt', message, opts: opts || {} }); return null; },
        api: { post: async (url, body) => { posted.push({ url, body }); } },
        toast: () => {},
        htmx: { trigger: () => {} },
        document: { body: {} },
    });
    vm.runInContext(asyncFn(src, 'releaseOrder') + '\n' + fn(src, 'releaseButtonBody') + '\nthis.releaseOrder = releaseOrder;', ctx);
    // The station's bodies, by the button that posts them.
    const sctx = vm.createContext({});
    vm.runInContext(['releasedNothingBody', 'releaseBody', 'releaseButtonBody'].map((n) => fn(station, n)).join('\n') +
        '\nthis.body = (b) => releaseButtonBody(b, {}, "admin-ui");', sctx);
    const stationBody = (b) => JSON.stringify(sctx.body(b));

    for (const [button, label] of [['release', 'RELEASE'], ['release_empty', 'RELEASE EMPTY']]) {
        asked.length = 0;
        posted.length = 0;
        await ctx.releaseOrder(41, { dataset: { releaseKeypad: 'no', releaseButton: button } });
        const c = asked.find((a) => a.kind === 'confirm');
        check(c && asked.length === 1, label + ': the release confirms and asks nothing else', JSON.stringify(asked));
        if (c) check(c.opts.danger === false, label + ': its OK is the primary button, not the red one', JSON.stringify(c.opts));
        check(posted.length === 1 && posted[0].url === '/api/orders/41/release' &&
            JSON.stringify(posted[0].body) === stationBody(button),
        label + ': it posts the body the station posts, ' + stationBody(button), JSON.stringify(posted));
    }

    // RELEASE SHORT's screen (one button, release_full) is the station's alone:
    // the page posts its RELEASE PARTIAL, RELEASE's body, as it posted before.
    posted.length = 0;
    await ctx.releaseOrder(43, { dataset: { releaseKeypad: 'no', releaseButton: 'release_full' } });
    check(posted.length === 1 && JSON.stringify(posted[0].body) === stationBody('release'),
        'RELEASE SHORT: it posts RELEASE PARTIAL, RELEASE\'s body', JSON.stringify(posted));

    for (const [dataset, label] of [[{ releaseKeypad: 'yes' }, 'the count keypad'], [{}, 'an offer that could not be read']]) {
        asked.length = 0;
        await ctx.releaseOrder(42, { dataset });
        check(asked.length === 1 && asked[0].kind === 'prompt', label + ': the release asks the count', JSON.stringify(asked));
    }

    console.log('orders release confirm: ' + passed + ' passed, ' + failed + ' failed');
    process.exit(failed === 0 ? 0 : 1);
})().catch((e) => { console.error(e); process.exit(1); });
