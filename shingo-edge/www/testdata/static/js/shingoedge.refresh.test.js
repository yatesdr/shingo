// shingoedge.refresh.test.js, run by TestProductionRefreshJS: how the three
// partials that refresh live (Production, Changeover, Orders) do it.
//   - refreshOnEvents: each sse: name in a partial's hx-trigger, read off its
//     template, becomes one subscription on the page's one bus stream, in the
//     template's order, and each frame of that type one htmx.trigger(element,
//     'sse:<type>', data), the event hx-trigger listens for;
//   - joinReloads: when the partial reloads for those and for a person's own
//     press. The last change always shows, order news keeps its distance, and a
//     press never waits for it.
// The hub's functions are cut out of shingoedge.js and run in a vm context with
// a stub document, a recording onSSE (the page passes shared/bus.js's) and htmx
// as far as a trigger goes. Timers and the clock are fakes.

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The code under test. This file lives in www/testdata, outside the embedded
// static tree, so no binary carries or serves it (TestStaticTree_HoldsNoTestJS).
const WWW = path.join(__dirname, '..', '..', '..');
const HUB = fs.readFileSync(path.join(WWW, 'static', 'js', 'shingoedge.js'), 'utf8');

let failures = 0;
let passed = 0;

function check(what, cond, expected, actual) {
    if (cond) { passed++; return; }
    failures++;
    console.log(`FAIL: ${what}\n  expected: ${expected}\n  actual:   ${actual}`);
}

// cut returns one top-level function of the hub, from its line to the brace
// that closes it, `export` dropped.
function cut(name) {
    const m = new RegExp('^(?:export )?function ' + name + '\\(', 'm').exec(HUB);
    if (!m) throw new Error('shingoedge.js has no function ' + name + '; the cut has drifted');
    let i = HUB.indexOf('{', m.index);
    for (let depth = 0; i < HUB.length; i++) {
        if (HUB[i] === '{') depth++;
        else if (HUB[i] === '}' && --depth === 0) break;
    }
    return HUB.slice(m.index, i + 1).replace(/^export /, '');
}

// triggerOf reads an element's hx-trigger off its template.
function triggerOf(template, id) {
    const html = fs.readFileSync(path.join(WWW, 'templates', template), 'utf8');
    const m = new RegExp('<div[^>]*\\bid="' + id + '"[^>]*>', 's').exec(html);
    if (!m) throw new Error(template + ': no #' + id);
    const t = /hx-trigger="([^"]*)"/.exec(m[0]);
    if (!t) throw new Error(template + ': #' + id + ' has no hx-trigger');
    return t[1];
}

// page is one tab: the elements by id, the subscriptions made, the triggers
// fired.
function page(elements) {
    const p = { subs: [], fired: [], elements: Object.assign({}, elements) };
    const ctx = vm.createContext({
        document: { getElementById: (id) => p.elements[id] || null },
        window: { htmx: { trigger: (el, name, data) => p.fired.push([el.id, name, data]) } },
        Array, String, console,
    });
    vm.runInContext(cut('sseTriggerTypes') + '\n' + cut('refreshOnEvents'), ctx);
    p.refreshOnEvents = ctx.refreshOnEvents;
    p.window = ctx.window;
    p.onSSE = (type, fn) => { p.subs.push([type, fn]); return () => {}; };
    p.frame = (type, data) => p.subs.filter((s) => s[0] === type).forEach((s) => s[1](data, { type }));
    return p;
}
function element(id, trigger) {
    return { id, getAttribute: (k) => (k === 'hx-trigger' ? trigger : null) };
}

const PARTIALS = [
    ['production.html', 'production-content', ['order-update', 'order-failed', 'counter-update'], 5000, ['refreshProduction', 'refreshMaterial']],
    ['changeover.html', 'changeover-content', ['order-update', 'order-failed', 'changeover-update'], 2000, ['refreshChangeover']],
    ['orders.html', 'orders-content', ['order-update', 'order-completed', 'order-failed'], 3000, ['refreshOrders']],
];

for (const [template, id, want] of PARTIALS) {
    const trig = triggerOf(template, id);
    const p = page({ [id]: element(id, trig) });
    const n = p.refreshOnEvents(id, p.onSSE);
    const types = p.subs.map((s) => s[0]);
    check(`${template}: one subscription per sse: trigger, in order`, types.join(',') === want.join(','),
        want.join(','), types.join(','));
    check(`${template}: returns the count`, n === want.length, want.length, n);
    for (const type of want) {
        p.fired.length = 0;
        p.frame(type, { id: 7 });
        check(`${template}: a ${type} frame fires sse:${type} on #${id} once`,
            p.fired.length === 1 && p.fired[0][0] === id && p.fired[0][1] === 'sse:' + type && p.fired[0][2].id === 7,
            `[${id} sse:${type}]`, JSON.stringify(p.fired));
    }
}

// --- the element is looked up on each frame ---------------------------------
{
    const p = page({ 'orders-content': element('orders-content', 'refreshOrders from:body, sse:order-update') });
    p.refreshOnEvents('orders-content', p.onSSE);
    delete p.elements['orders-content'];
    p.frame('order-update', {});
    check('a frame after the element left the page fires nothing', p.fired.length === 0, 0, p.fired.length);
    p.elements['orders-content'] = element('orders-content', '');
    p.frame('order-update', {});
    check('a frame once a new element of that id is in fires on it', p.fired.length === 1, 1, p.fired.length);
    p.window.htmx = undefined;
    let threw = null;
    try { p.frame('order-update', {}); } catch (e) { threw = e; }
    check('no htmx on the page: a frame does nothing and does not throw', threw === null && p.fired.length === 1, 'no throw', String(threw));
}

// --- nothing to subscribe ---------------------------------------------------
{
    const p = page({});
    check('no such element: 0, nothing subscribed', p.refreshOnEvents('changeover-content', p.onSSE) === 0 && p.subs.length === 0,
        '0 and none', p.subs.length);
    const q = page({ x: element('x', 'refreshX from:body, sse:') });
    check('an element with no sse:<type> trigger: 0, nothing subscribed', q.refreshOnEvents('x', q.onSSE) === 0 && q.subs.length === 0,
        '0 and none', q.subs.length);
}

// --- when a partial reloads --------------------------------------------------
// openPage runs a page's own refreshOnEvents and joinReloads lines over the
// hub's functions. request is htmx's part, as htmx.min.js has it: a trigger with
// throttle: starts its time, and while that runs every trigger of the element is
// dropped; the rest ask htmx:confirm, and what is not held back is a reload.
function openPage(template, id) {
    let now = 1000000, timers = [], nextID = 1, throttled = 0;
    const listeners = [], subs = [], reloads = [], start = now;
    const trig = triggerOf(template, id), el = element(id, trig);
    const request = (target, type) => {
        const spec = trig.split(',').map((s) => s.trim()).find((s) => s.split(/\s+/)[0] === type);
        if (target === el && (!spec || now < throttled)) return false;
        const wait = /throttle:(\d+)s/.exec(spec || '');
        if (wait) throttled = now + wait[1] * 1000;
        let held = false;
        const issue = () => { reloads.push(now - start); };
        listeners.forEach((fn) => fn({ detail: { elt: target, triggeringEvent: { type }, issueRequest: issue }, preventDefault() { held = true; } }));
        if (!held) issue();
        return held;
    };
    const ctx = vm.createContext({
        document: {
            getElementById: (x) => (x === id ? el : null),
            body: { addEventListener: (type, fn) => { if (type === 'htmx:confirm') listeners.push(fn); } },
        },
        window: { htmx: { trigger: (target, type) => request(target, type) } },
        onSSE: (type, fn) => { subs.push([type, fn]); },
        setTimeout: (fn, ms) => { timers.push({ id: nextID, at: now + ms, fn }); return nextID++; },
        clearTimeout: (x) => { timers = timers.filter((t) => t.id !== x); },
        Date: { now: () => now }, Math, Array, String, console,
    });
    const src = fs.readFileSync(path.join(WWW, 'static', 'js', 'pages', template.replace('.html', '.js')), 'utf8');
    const calls = src.match(/^(refreshOnEvents|joinReloads)\([^;]*\);$/gm) || [];
    const verbs = ['sseTriggerTypes', 'refreshOnEvents', 'joinReloads'].filter((n) => HUB.includes('function ' + n + '('));
    vm.runInContext(verbs.map(cut).concat(calls).join('\n'), ctx);
    return {
        reloads,
        advance(ms) {
            const until = now + ms;
            for (;;) {
                timers.sort((a, b) => a.at - b.at);
                if (!timers.length || timers[0].at > until) break;
                const t = timers.shift();
                now = t.at;
                t.fn();
            }
            now = until;
        },
        news: (type) => subs.filter((s) => s[0] === type).forEach((s) => s[1]({})),
        press: (type) => request(el, type),
        button: () => request({ id: 'some-node-button' }, 'click'),
    };
}

for (const [template, id, types, gap, presses] of PARTIALS) {
    const saw = (what, p, want) => check(`${template}: ${what}`, p.reloads.join(',') === want.join(','), want.join(', '), p.reloads.join(', '));
    for (const press of presses) {
        // The news of a person's cancel, 0.7 s after the press.
        let p = openPage(template, id);
        p.news('order-update'); p.advance(1000);
        p.press(press); p.advance(700);
        p.news('order-update'); p.advance(20000);
        saw(`an order changes, ${press}, then its news: a reload for each, the last one ${gap} ms after the press's`, p, [300, 1300, 1300 + gap]);

        // An action's own burst.
        p = openPage(template, id);
        p.press(press); types.forEach((t) => { p.advance(40); p.news(t); });
        p.advance(20000);
        saw(`${press} and the news it causes are one reload`, p, [300]);

        // A press while order news waits: the news rides along.
        p = openPage(template, id);
        p.news('order-update'); p.advance(400);
        p.news('order-update'); p.advance(100);
        p.press(press); p.advance(20000);
        saw(`${press} gets through while order news waits, and takes it along`, p, [300, 800]);
    }
    const busy = openPage(template, id);
    for (let i = 0; i < 100; i++) { busy.news('order-update'); busy.advance(200); }
    const between = busy.reloads.slice(1).map((at, i) => at - busy.reloads[i]);
    check(`${template}: order news five times a second reloads every ${gap} ms`,
        between.length >= 3 && between.every((ms) => ms === gap), gap, between.join(','));
    const other = openPage(template, id);
    check(`${template}: another element's request is left alone`, other.button() === false && other.reloads.join() === '0', 'issued at once', other.reloads.join());
}
{
    // Production's counts keep 10 s, and order news does not wait for them.
    const p = openPage('production.html', 'production-content');
    p.news('counter-update'); p.advance(1000);
    p.news('counter-update'); p.advance(1000);
    p.news('order-update'); p.advance(5000);
    p.news('counter-update'); p.advance(20000);
    check('production.html: counts 10 s apart, order news 5 s after the last reload', p.reloads.join() === '300,5300,15300', '300,5300,15300', p.reloads.join());
}

console.log(`${passed} passed, ${failures} failed`);
if (failures > 0) process.exit(1);
