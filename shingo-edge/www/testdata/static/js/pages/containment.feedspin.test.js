// containment.feedspin.test.js, a case of TestJSUnits: the Quality
// Containment page builds from the Edge's held copy of Core's containment
// feed, so it polls nothing and reloads on the bus's `containment` event;
// while a dialog is open the reload is held and applied when it closes. The
// module runs through vm.runInContext with the import line stripped and its
// imports supplied as globals, as changeover.refresh.test.js loads its target;
// setInterval, onSSE (shared/bus.js), delegateActions, confirm and layerDepth
// are captured, so the test drives the SSE handler and the verbs directly.
//
// Scar: a 5 s poll of /api/containment/state reloaded on changed text, and a
// change seen under an open modal was swallowed, never reloaded after it.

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

const SRC = fs.readFileSync(path.join(SRC_DIR, 'containment.js'), 'utf8');
// The bin a row's button names (ask-act.js), as the page imports it.
const BIN_SEEN = (/export (function binSeen[^]*?\n\}\n)/.exec(fs.readFileSync(path.join(SRC_DIR, '..', 'ask-act.js'), 'utf8')) || ['', ''])[1];

// waits: a line of the page says a press waits for Core (data-waits).
function makeContext(waits) {
    const intervals = [];
    const state = {
        modalOpen: false, fetches: 0, reloads: 0, sse: [], actions: null,
        confirmResolve: null, posts: 0, body: null, postFails: false, answer: {}, toasts: [],
    };
    const document = {
        hidden: false,
        body: {},
        querySelector(sel) { return waits && sel === '[data-waits]' ? {} : null; },
        getElementById() { return null; },
        addEventListener() {},
    };
    const context = vm.createContext({
        document,
        window: { location: { reload() { state.reloads++; } }, addEventListener() {} },
        // Every verb posts through postAct (ask-act.js), which throws a sentence.
        postAct: (_url, body) => {
            state.posts++;
            state.body = body;
            return state.postFails ? Promise.reject('refused') : Promise.resolve(state.answer);
        },
        // A dialog the test opens and closes: modalOpen is true while the
        // promise is pending, as the confirm overlay is in the DOM.
        confirm: () => new Promise((resolve) => {
            state.modalOpen = true;
            state.confirmResolve = (ok) => { state.modalOpen = false; resolve(ok); };
        }),
        // The layer's count of open entries (shared/layer.js): the confirm
        // above is one while it is pending.
        layerDepth: () => (state.modalOpen ? 1 : 0),
        toast: (text, level, opts) => { state.toasts.push({ text, level, opts }); },
        delegateActions: (_root, actions) => { state.actions = actions; },
        onSSE: (type, fn) => { state.sse.push({ type, fn }); return () => {}; },
        fetch: async () => { state.fetches++; return { ok: true, text: async () => '' }; },
        setInterval: (fn, ms) => { intervals.push({ fn, ms }); return intervals.length; },
        clearInterval: () => {},
        setTimeout: () => 0,
        clearTimeout: () => {},
        console, parseInt, JSON, Math, Array, Object, String, Number, Boolean, Promise, Error,
    });
    const src = SRC.replace(/^import \{[^}]+\} from [^\n]+\n+/gm, '');
    vm.runInContext(BIN_SEEN + src, context);
    const fire = () => {
        state.sse.filter((s) => s.type === 'containment').forEach((s) => s.fn({ digest: 'd2' }));
    };
    const tick = () => new Promise((r) => setImmediate(r));
    return { state, intervals, fire, tick };
}

(async () => {
    // --- no poll; one SSE subscription ---------------------------------------
    {
        const t = makeContext();
        check('no interval is registered', t.intervals.length === 0, 0, t.intervals.length);
        // The containment type on the page's one stream; the new-build banner
        // is the hub's.
        const types = t.state.sse.map((s) => s.type).join(',');
        check('the page subscribes containment on the bus', types === 'containment', 'containment', types);
        check('the containment subscription is a function',
            t.state.sse.length > 0 && typeof t.state.sse[0].fn === 'function', true, false);
        check('the source no longer polls /api/containment/state',
            SRC.indexOf("fetch('/api/containment/state')") < 0, true, false);
        check('nothing is fetched', t.state.fetches === 0, 0, t.state.fetches);
    }

    // --- nothing reloads without an event; each event reloads once ------------
    {
        const t = makeContext();
        check('no reload without an event', t.state.reloads === 0, 0, t.state.reloads);
        t.fire();
        check('a containment event reloads once', t.state.reloads === 1, 1, t.state.reloads);
    }

    // --- an open dialog holds the reload; cancel applies it -------------------
    {
        const t = makeContext();
        const pending = t.state.actions.unholdHeldBin({ dataset: { binId: '5' } });
        check('the dialog is open', t.state.modalOpen === true, true, t.state.modalOpen);
        t.fire();
        check('no reload while the dialog is open', t.state.reloads === 0, 0, t.state.reloads);
        t.state.confirmResolve(false);
        await pending;
        check('the held reload is applied when the dialog is cancelled', t.state.reloads === 1, 1, t.state.reloads);
        check('a cancelled dialog posts nothing', t.state.posts === 0, 0, t.state.posts);
        t.fire();
        check('the next event reloads', t.state.reloads === 2, 2, t.state.reloads);
    }

    // --- a confirmed verb reloads once; a failed one applies the held reload --
    {
        const t = makeContext();
        const pending = t.state.actions.unholdHeldBin({ dataset: { binId: '5' } });
        t.fire();
        t.state.confirmResolve(true);
        await pending;
        check('a confirmed verb reloads once (its own reload)', t.state.reloads === 1, 1, t.state.reloads);
    }
    {
        const t = makeContext();
        t.state.postFails = true;
        const pending = t.state.actions.verifyContainmentBin({ dataset: { node: 'A', binId: '11' } });
        t.fire();
        t.state.confirmResolve(true);
        await pending;
        await t.tick();
        check('a failed verb applies the held reload', t.state.reloads === 1, 1, t.state.reloads);
    }
    {
        const t = makeContext();
        t.state.postFails = true;
        const pending = t.state.actions.recallContained({ dataset: { payload: 'P' } });
        t.state.confirmResolve(true);
        await pending;
        await t.tick();
        check('a failed verb with nothing held does not reload', t.state.reloads === 0, 0, t.state.reloads);
    }

    // --- what each verb says, and which leave the page as it is ---------------
    // Core decides on each move, so none says done. What a recall did not send is
    // on no row, so it stays up beside a Refresh.
    const said = async (verb, dataset, answer) => {
        const t = makeContext();
        t.state.answer = answer;
        const pending = t.state.actions[verb]({ dataset });
        t.state.confirmResolve(true);
        await pending;
        const last = t.state.toasts[t.state.toasts.length - 1] || {};
        return [last.text, last.level, !!(last.opts && last.opts.sticky), t.state.reloads].join(' | ');
    };
    const waiting = 'bin 11: VERIFY GOOD sent, waiting for Core since 10:42';
    for (const [what, verb, dataset, answer, want] of [
        ['a VERIFY GOOD', 'verifyContainmentBin', { node: 'A', binId: '11' }, { status: 'ok' },
            'VERIFY GOOD sent for bin #11 | success | false | 1'],
        ['a second VERIFY GOOD while the first waits', 'verifyContainmentBin', { node: 'A', binId: '11' }, { pending: true, notice: waiting },
            waiting + ' | info | false | 0'],
        ['a recall', 'recallContained', { payload: 'P' }, { created: 2, refusals: null }, 'Recall sent for 2 bin(s) | success | false | 1'],
        ['a recall of nothing', 'recallContained', { payload: 'P' }, { created: 0 }, 'No bin of P stands at its FG drop nodes | info | false | 0'],
        ['a recall with two not sent', 'recallContained', { payload: 'P' }, { created: 1, refusals: ['bin 4: a', 'bin 5: b'] },
            'Recall sent for 1 bin(s). Not sent: bin 4: a; bin 5: b | warning | true | 0'],
    ]) {
        const got = await said(verb, dataset, answer);
        check(what, got === want, want, got);
    }

    // --- each names the bin, its load and its hold as its row drew them --------
    for (const [verb, want] of [
        ['verifyContainmentBin', '{"bin_id":11,"epoch":5,"hold_at":"2026-05-01T09:00:00.123456Z","node_name":"A","actor":"containment-screen"}'],
        ['unholdHeldBin', '{"bin_id":11,"epoch":5,"hold_at":"2026-05-01T09:00:00.123456Z"}'],
    ]) {
        const t = makeContext();
        const row = { node: 'A', binId: '11', binEpoch: '5', holdAt: '2026-05-01T09:00:00.123456Z' };
        const pending = t.state.actions[verb]({ dataset: row });
        t.state.confirmResolve(true);
        await pending;
        const got = JSON.stringify(t.state.body);
        check(verb + ' names what its row drew', got === want, want, got);
    }

    // --- a line that waits: the order's change reloads too --------------------
    {
        const t = makeContext(true);
        t.state.sse.filter((s) => s.type === 'order-update').forEach((s) => s.fn({}));
        check('an order\'s change reloads a page with a line that waits', t.state.reloads === 1, 1, t.state.reloads);
    }

    if (failures > 0) {
        console.log(`\nFAILED: ${failures} assertion(s); ${passed} passed`);
        process.exit(1);
    }
    console.log(`OK: ${passed} assertions passed`);
})().catch((e) => { console.log('ERROR: ' + (e && e.stack || e)); process.exit(1); });
