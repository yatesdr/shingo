// ask-pending.test.js, a case of TestJSUnits: a desktop page's action that
// went to Core as an ask and is still out (the Edge answers 202 {pending,
// notice}) says so, and does not say it was done. The Production page's LOAD
// and REQUEST EMPTY and the containment page's hold clear are each lifted out
// of their file by name and run in a vm with stubbed DOM, toast and
// transport; postAct (ask-act.js) is loaded the same way and driven with a
// stubbed fetch.
//
// Scar: the three posted through api.post, which resolves any 2xx, and showed
// "Bin loaded" / "Empty bin requested" / "Hold cleared" over an act Core had
// not answered.

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', '..', 'static', 'js', 'pages');

let failures = 0;
let passed = 0;

function check(what, cond, expected, actual) {
    if (cond) { passed++; return; }
    failures++;
    console.log(`FAIL: ${what}\n  expected: ${expected}\n  actual:   ${actual}`);
}

// extractFn returns the source of the function named name in src: from its
// declaration to the brace that closes it.
function extractFn(src, name) {
    const re = new RegExp('(async\\s+)?function\\s+' + name + '\\s*\\(');
    const m = re.exec(src);
    if (!m) throw new Error('no function ' + name);
    let i = src.indexOf('{', m.index);
    let depth = 0;
    for (; i < src.length; i++) {
        if (src[i] === '{') depth++;
        else if (src[i] === '}') { depth--; if (depth === 0) return src.slice(m.index, i + 1); }
    }
    throw new Error('unclosed function ' + name);
}

const PENDING = { status: 'pending', pending: true, notice: 'Request sent' };
const KEPT = { status: 'pending', pending: true, kept: true, notice: 'LOAD sent, waiting for Core since 10:42' };

// A transport whose every action is answered 202 pending: api.post resolves
// the body (shingoedge.js answered reads any 2xx as done), postAct returns it.
function pendingTransport(posted) {
    return {
        api: { post: async (url, body) => { posted.push(url); return PENDING; } },
        postAct: async (url, body) => { posted.push(url); return PENDING; },
    };
}

function pageContext(extra) {
    const toasts = [];
    const els = {
        'rb-node-id': { value: '42' },
        'rb-payload-code': { value: 'PART-A' },
        're-node-id': { value: '42' },
        're-payload': { value: 'PART-A' },
    };
    const qty = { value: '5', dataset: { part: 'P-1', desc: '' } };
    const document = {
        getElementById: (id) => els[id] || null,
        querySelectorAll: (sel) => (sel === '.rb-manifest-qty' ? [qty] : []),
        querySelector: () => null,
    };
    const ctx = vm.createContext(Object.assign({
        document,
        window: { location: { reload: () => toasts.push(['reload']) } },
        toast: (msg, type) => toasts.push([type, msg]),
        hideModal: () => {},
        // The Request empty part field (shared/part-picker.js), picked.
        rePicker: { value: () => 'PART-A' },
        closeLoadBinModal: () => {},
        confirmHolding: async () => true,
        applyHeldReload: () => {},
        rbSeen: { bin_id: 9, epoch: 4 },
        reSeen: [],
        binSeen: () => ({ bin_id: 9, epoch: 4 }),
        redrawRows: () => {},
        parseInt, String, Number, isNaN, JSON, console, Promise,
    }, extra));
    return { ctx, toasts };
}

function runPage(file, fn, setup) {
    const src = fs.readFileSync(path.join(SRC_DIR, file), 'utf8');
    const posted = [];
    const { ctx, toasts } = pageContext(pendingTransport(posted));
    vm.runInContext(extractFn(src, fn) + '\n;globalThis.__fn = ' + fn + ';', ctx);
    return { run: () => ctx.__fn.apply(setup || null, setup ? [setup] : []), toasts, posted };
}

async function pagesSayPending() {
    const cases = [
        ['production.js', 'submitLoadBin', null, 'Bin loaded'],
        ['production.js', 'submitRequestEmpty', null, 'Empty bin requested'],
        ['containment.js', 'unholdHeldBin', { dataset: { binId: '7' } }, 'Hold cleared'],
    ];
    for (const [file, fn, el, doneWords] of cases) {
        const p = runPage(file, fn, el);
        await p.run();
        const said = JSON.stringify(p.toasts);
        check(`${fn}: the act was sent`, p.posted.length === 1, '1 post', p.posted.length);
        check(`${fn}: a 202 pending answer shows no success toast`,
            !p.toasts.some(([type]) => type === 'success'), 'no success toast', said);
        check(`${fn}: a 202 pending answer never says "${doneWords}"`,
            !said.includes(doneWords), 'not ' + doneWords, said);
        check(`${fn}: a 202 pending answer shows the notice`,
            p.toasts.some(([type, msg]) => type === 'info' && msg === PENDING.notice), 'info: ' + PENDING.notice, said);
        check(`${fn}: a 202 pending answer does not reload the page over the notice`,
            !p.toasts.some(([kind]) => kind === 'reload'), 'no reload', said);
    }
}

// postAct: the 202 is held by URL for ASK_HOLD_MS, but not a press the Edge
// keeps until Core answers; a 200 is the body, a refusal throws its sentence —
// and the hold is the station's.
async function postActHolds() {
    const src = fs.readFileSync(path.join(SRC_DIR, '..', 'ask-act.js'), 'utf8');
    let now = 1000;
    const sent = [];
    let answer = { status: 202, body: PENDING };
    const ctx = vm.createContext({
        Date: { now: () => now },
        Map, JSON, String, Promise, console,
        fetch: async (url, opts) => {
            sent.push(url);
            const a = answer;
            const res = {
                ok: a.status >= 200 && a.status < 300,
                status: a.status,
                json: async () => a.body,
                text: async () => JSON.stringify(a.body),
                clone() { return res; },
            };
            return res;
        },
    });
    vm.runInContext(src.replace(/^export const /gm, 'var ').replace(/^export /gm, ''), ctx);

    const first = await ctx.postAct('/api/process-nodes/42/load-bin', {});
    check('postAct: a 202 pending answer is returned as pending', first && first.pending === true, 'pending', JSON.stringify(first));
    const again = await ctx.postAct('/api/process-nodes/42/load-bin', {});
    check('postAct: the same act inside the hold is not sent again', sent.length === 1, '1 send', sent.length);
    check('postAct: the held act answers pending with the notice', again && again.pending && again.notice === PENDING.notice,
        'pending + notice', JSON.stringify(again));
    answer = { status: 200, body: { ok: true } };
    const other = await ctx.postAct('/api/process-nodes/43/load-bin', {});
    check('postAct: another node is not held', sent.length === 2 && other && other.ok === true, '2 sends, ok', sent.length + ' ' + JSON.stringify(other));
    now += ctx.ASK_HOLD_MS + 1;
    await ctx.postAct('/api/process-nodes/42/load-bin', {});
    check('postAct: past the hold the act is sent again', sent.length === 3, '3 sends', sent.length);
    answer = { status: 202, body: KEPT };
    const kept = await ctx.postAct('/api/process-nodes/45/load-bin', {});
    await ctx.postAct('/api/process-nodes/45/load-bin', {});
    check('postAct: a kept press is pending, and holds no URL', sent.length === 5 && kept.notice === KEPT.notice,
        '5 sends + ' + KEPT.notice, sent.length + ' ' + JSON.stringify(kept));
    answer = { status: 400, body: { error: KEPT.notice, notice: true, kept: true } };
    const second = await ctx.postAct('/api/process-nodes/45/load-bin', {}).catch((e) => ({ thrown: e }));
    check('postAct: a press not taken while one waits is pending, not an error', second.pending && second.notice === KEPT.notice,
        'pending + ' + KEPT.notice, JSON.stringify(second));
    answer = { status: 409, body: { error: 'bin changed since you looked' } };
    let thrown = null;
    try { await ctx.postAct('/api/process-nodes/44/load-bin', {}); } catch (e) { thrown = e; }
    check('postAct: a refusal throws its sentence', thrown === 'bin changed since you looked', 'the sentence', String(thrown));

    // The hold is the station's: one number for one rule (operator-util.js).
    const util = fs.readFileSync(path.join(SRC_DIR, '..', '..', 'operator-station', 'operator-util.js'), 'utf8');
    const m = /const ASK_HOLD_MS = (\d+);/.exec(util);
    check('postAct holds as long as the station does', m && Number(m[1]) === ctx.ASK_HOLD_MS,
        'station ' + (m && m[1]), String(ctx.ASK_HOLD_MS));
}

// manualRequests: the form's section is drawn from the manual order page, and
// again on a frame that redraws the screens while it says anything.
async function manualRequests() {
    const src = fs.readFileSync(path.join(SRC_DIR, '..', 'ask-act.js'), 'utf8');
    const box = { children: [], innerHTML: '' };
    const read = [];
    const ctx = vm.createContext({
        Map,
        document: { getElementById: (id) => (id === 'mo-requests' ? box : null) },
        fetch: async (url) => { read.push(url); return { ok: true, text: async () => '<p>sent</p>' }; },
        DOMParser: class { parseFromString(html) { return { getElementById: () => ({ innerHTML: html }) }; } },
    });
    vm.runInContext(src.replace(/^export /gm, ''), ctx);
    await ctx.readManualRequests(true);
    check('manualRequests: with nothing said, a frame reads nothing', read.length === 0, 'no read', read.join(' '));
    await ctx.readManualRequests();
    check('manualRequests: the section is the manual order page\'s', read.join(' ') === '/manual-order' && box.innerHTML === '<p>sent</p>',
        '/manual-order, <p>sent</p>', read.join(' ') + ', ' + box.innerHTML);
    box.children = [1];
    await ctx.readManualRequests(true);
    check('manualRequests: while it says anything, a frame reads it again', read.length === 2, '2 reads', read.length);
}

(async () => {
    await pagesSayPending();
    await manualRequests();
    let postActLoaded = true;
    try { fs.accessSync(path.join(SRC_DIR, '..', 'ask-act.js')); } catch (e) { postActLoaded = false; }
    if (postActLoaded) {
        await postActHolds();
    } else {
        failures++;
        console.log('FAIL: static/js/ask-act.js does not exist');
    }
    if (failures > 0) {
        console.log(`\nFAILED: ${failures} assertion(s); ${passed} passed`);
        process.exit(1);
    }
    console.log(`OK: ${passed} assertions passed`);
})();
