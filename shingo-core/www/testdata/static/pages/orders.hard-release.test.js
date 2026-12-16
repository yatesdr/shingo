// Unit tests for the Orders page's Release If Clear (orders.js
// hardReleaseOrder, through orderControlPost). Run under plain Node by
// TestJSUnits (jsunits_test.go). Exit 0 on pass, 1 on any assertion failure.
//
// A release the wait's releaser still holds is an answer, not a failure: the
// server answers 200 with the cause and the releaser's sentence
// (apiHardReleaseOrder), and the page leaves that sentence on the order's
// control line, where it showed "OK". A real failure still shows its reason.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', 'static', 'pages');
const src = fs.readFileSync(path.join(SRC_DIR, 'orders.js'), 'utf8');

let failures = 0;
function check(name, cond, detail) {
    if (cond) {
        console.log('  ok  ' + name);
    } else {
        failures++;
        console.log('  FAIL ' + name + (detail ? ' — ' + detail : ''));
    }
}

// lift is the text of a function declaration in orders.js, braces balanced.
function lift(head) {
    const start = src.indexOf(head);
    if (start < 0) throw new Error(head + ' not found');
    let depth = 0;
    for (let j = src.indexOf('{', start); j < src.length; j++) {
        if (src[j] === '{') depth++;
        else if (src[j] === '}' && --depth === 0) return src.slice(start, j + 1);
    }
    throw new Error('unbalanced braces in ' + head);
}

const settle = () => new Promise((r) => setImmediate(r));

(async () => {
    for (const c of [
        {
            name: 'a held release shows the releaser\'s answer',
            answer: () => Promise.resolve({ released: false, cause: 'lane-occupied', answer: 'still held (lane-occupied): order 5 is inside the lane' }),
            msg: 'Not released: still held (lane-occupied): order 5 is inside the lane', redraws: 0,
        },
        { name: 'a release that went says OK and redraws', answer: () => Promise.resolve({ status: 'ok' }), msg: 'OK', redraws: 1 },
        {
            name: 'a failure shows its reason',
            answer: () => Promise.reject({ name: 'ApiError', message: 'hard release: order 9 not found' }),
            msg: 'hard release: order 9 not found', redraws: 0,
        },
    ]) {
        const line = { textContent: '' };
        const posted = [];
        let redraws = 0;
        const ctx = vm.createContext({
            uiConfirm: async () => true,
            apiPost: (url, body) => { posted.push({ url, body }); return c.answer(); },
            refreshVisibleManifest: () => { redraws++; },
            console: { error() {} },
        });
        vm.runInContext([lift('function controlMsg('), lift('function orderControlPost('),
            lift('async function hardReleaseOrder(')].join('\n') + '\nthis.hardReleaseOrder = hardReleaseOrder;', ctx);
        const button = { closest: (sel) => (sel === '.manifest' ? { querySelector: () => line } : null) };
        await ctx.hardReleaseOrder('12', button);
        await settle();
        check(c.name + ': posts the release', posted.length === 1 && posted[0].url === '/api/orders/hard-release' &&
            posted[0].body.order_id === 12, JSON.stringify(posted));
        check(c.name + ': the line reads ' + JSON.stringify(c.msg), line.textContent === c.msg, JSON.stringify(line.textContent));
        check(c.name + ': redraws ' + c.redraws, redraws === c.redraws, String(redraws));
    }
    console.log(failures === 0 ? 'orders hard release: all passed' : 'orders hard release: ' + failures + ' failed');
    process.exit(failures === 0 ? 0 : 1);
})().catch((e) => { console.error(e); process.exit(1); });
