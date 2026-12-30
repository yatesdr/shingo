// Which news a Core page keeps while it waits to redraw, for the three pages
// that wait on the shared debounce (shared/dom.js):
//   - orders.js: with an order's pop-up open, that order's news redraws it,
//     whatever other orders' news comes before the wait is over;
//   - mission-detail.js: the same for the mission's own order;
//   - robots.js: the fleet's news comes every 2 s, and each redraws the grid.
// Each page runs whole in a vm, on a fake clock and with the real debounce; what
// it imports besides is a stand-in that answers anything. Run under plain Node by
// TestJSUnits (jsunits_test.go). Exit 0 on pass, 1 on any assertion failure.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', 'static', 'pages');
const DOM = fs.readFileSync(path.join(SRC_DIR, '..', '..', '..', '..', 'shared', 'dom.js'), 'utf8');
const DEBOUNCE = /^export function debounce\([\s\S]*?\n\}/m.exec(DOM)[0].replace('export ', '');

let failures = 0;
function eq(name, got, want) {
    const ok = got === want;
    if (!ok) failures++;
    console.log((ok ? '  ok  ' : '  FAIL ') + name + (ok ? '' : ': got ' + JSON.stringify(got) + ', want ' + JSON.stringify(want)));
}

// anything stands in for what a test does not look at: it can be called, read
// and written, and is itself again each time.
const anything = new Proxy(function() {}, {
    get: (_t, k) => (k === Symbol.toPrimitive ? () => '' : k === Symbol.iterator ? [][Symbol.iterator] : k === 'then' ? undefined : anything),
    set: () => true,
    apply: () => anything,
});

// open runs one page. news hands it a frame; tick lets time pass; reads is every
// address it asked for and drawn the times it redrew a list.
function open(file, byID) {
    let now = 0, seq = 0;
    const timers = new Map(), subs = {}, reads = [], drawn = [], actions = {};
    const src = fs.readFileSync(path.join(SRC_DIR, file), 'utf8');
    const ctx = {
        console, Promise,
        document: {
            getElementById: (id) => (byID && byID[id]) || anything,
            querySelector: () => null, querySelectorAll: () => [], addEventListener() {}, body: anything,
        },
        location: { search: '', pathname: '/', href: 'http://core/' },
        history: anything,
        setInterval: () => 0,
        setTimeout: (fn, ms) => { timers.set(++seq, { at: now + (ms || 0), fn }); return seq; },
        clearTimeout: (id) => { timers.delete(id); },
        fetch: (url) => { reads.push(url); return new Promise(() => {}); },
    };
    ctx.window = ctx;
    for (const names of src.matchAll(/^import \{([^}]*)\}/gm)) {
        names[1].split(',').forEach((n) => { ctx[n.trim().split(' as ').pop()] = anything; });
    }
    delete ctx.debounce;
    ctx.onSSE = (type, fn) => { (subs[type] = subs[type] || []).push(fn); };
    ctx.apiGet = ctx.fetch;
    ctx.delegateActions = (_root, map) => { Object.assign(actions, map); };
    ctx.reconcileList = () => { drawn.push(now); };
    vm.createContext(ctx);
    vm.runInContext(DEBOUNCE + '\n' + src.replace(/^import[^;]+;\s*/gm, ''), ctx);
    return {
        actions, drawn,
        news: (type, data) => (subs[type] || []).forEach((fn) => fn(data)),
        reads: (url) => reads.filter((u) => u === url).length,
        tick(ms) {
            const end = now + ms;
            for (;;) {
                const due = [...timers].filter(([, t]) => t.at <= end).sort((a, b) => a[1].at - b[1].at || a[0] - b[0])[0];
                if (!due) break;
                timers.delete(due[0]);
                now = due[1].at;
                due[1].fn();
            }
            now = end;
        },
    };
}

console.log('orders: the open pop-up and its own order\'s news');
{
    const read = '/api/orders/enriched?id=12', rows = '/orders/rows';
    const p = open('orders.js');
    p.actions.openOrderModal('12');
    eq('opening the pop-up reads its order', p.reads(read), 1);
    p.news('order-update', { order_id: 12 });
    p.tick(500);
    p.news('order-update', { order_id: 99 });
    p.tick(5000);
    eq('its order\'s news, with another\'s 0.5 s after it: read again', p.reads(read), 2);
    p.news('order-update', { order_id: 12 });
    for (let i = 0; i < 10; i++) { p.tick(1000); p.news('order-update', { order_id: 99 }); }
    eq('its order\'s news under a steady stream of others\': read again', p.reads(read), 3);
    p.tick(5000);
    eq('others\' news alone reads nothing', p.reads(read), 3);
    eq('and leaves the rows behind the pop-up to their own sweep', p.reads(rows), 0);
    for (let i = 0; i < 5; i++) p.news('order-update', { order_id: 12 });
    p.tick(5000);
    eq('a burst of its order\'s news is one read', p.reads(read), 4);

    p.news('order-update', { order_id: 12 });
    p.actions.closeOrderModal();
    p.tick(5000);
    eq('closed before the wait is over: the rows are redrawn instead', p.reads(read) + ' ' + p.reads(rows), '4 1');

    const q = open('orders.js');
    q.news('order-update', { order_id: 12 });
    q.news('order-update', { order_id: 99 });
    q.tick(5000);
    eq('no pop-up: any order\'s news redraws the rows, once a burst', q.reads(rows), 1);
}

console.log('mission: the page\'s own order\'s news');
{
    const read = '/api/missions/12';
    const p = open('mission-detail.js', { 'mission-order-id': { textContent: '12' } });
    eq('the page reads its mission', p.reads(read), 1);
    p.news('order-update', { order_id: 12 });
    p.tick(50);
    p.news('order-update', { order_id: 99 });
    p.tick(5000);
    eq('its order\'s news, with another\'s 0.05 s after it: read again', p.reads(read), 2);
    p.news('order-update', { order_id: 99 });
    p.tick(5000);
    eq('another\'s news alone reads nothing', p.reads(read), 2);
    for (let i = 0; i < 5; i++) p.news('order-update', { order_id: 12 });
    p.tick(5000);
    eq('a burst of its order\'s news is one read', p.reads(read), 3);
}

console.log('robots: news every 2 s, each a little early or late');
{
    const p = open('robots.js');
    for (let i = 0; i < 10; i++) { p.news('robot-update', []); p.tick(i % 2 ? 2050 : 1950); }
    eq('ten polls\' news are ten redraws', p.drawn.length, 10);
}

console.log(failures === 0 ? 'news waits: all passed' : 'news waits: ' + failures + ' failed');
process.exit(failures === 0 ? 0 : 1);
