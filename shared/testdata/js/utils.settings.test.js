// Unit tests for the settings-page helpers in /static/shared/settings.js:
// durationFromText / durationToText, collectList and settingsPage.
// Run under plain Node by TestJSUnits (jsunits_test.go). Exit 0 on
// pass, 1 on any assertion failure.
//
// Self-contained: a DOM stub with just what the helpers touch (classes,
// data-* attributes, children, insertBefore, events), and a fake send so a
// save is one recorded call rather than a network request.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The shared sources under test. This file lives in testdata, outside the
// module's embed, so no binary carries it (TestSharedFiles_HoldNoTestJS);
// the code it reads stays at the module root.
const SRC_DIR = path.join(__dirname, '..', '..');

// sharedSource is the shared modules this test runs, as one script in import
// order: each file's import lines dropped (a file before it declares those
// names), an aliased binding (`send as httpSend`) kept as a var of the name;
// the caller drops `export`.
function sharedSource(files) {
    return files.map((f) => fs.readFileSync(path.join(SRC_DIR, f), 'utf8')
        .replace(/^import\s*\{([^}]*)\}\s*from\s*['"][^'"]+['"];?/gm, (_, names) => names.split(',')
            .map((n) => n.trim().split(/\s+as\s+/)).filter((p) => p.length === 2)
            .map((p) => 'var ' + p[1] + ' = ' + p[0] + ';').join(' '))).join('\n');
}

let passed = 0;
let failed = 0;
function assert(cond, label) {
    if (cond) { passed++; }
    else { failed++; console.error('FAIL: ' + label); }
}
function eq(got, want, label) {
    assert(got === want, label + ': got ' + JSON.stringify(got) + ', want ' + JSON.stringify(want));
}

// ─── DOM stub ─────────────────────────────────────────────────────────────
class Node {
    constructor(tag, text) {
        this.tagName = (tag || '#text').toUpperCase();
        this.children = [];
        this.parentNode = null;
        this.attrs = {};
        this.dataset = {};
        this.classes = new Set();
        this.hidden = false;
        this.disabled = false;
        this.style = {};
        this._text = text === undefined ? '' : String(text);
        this._listeners = {};
        const self = this;
        this.classList = {
            add: (c) => self.classes.add(c),
            remove: (c) => self.classes.delete(c),
            contains: (c) => self.classes.has(c),
            toggle: (c, on) => {
                const want = on === undefined ? !self.classes.has(c) : !!on;
                if (want) self.classes.add(c); else self.classes.delete(c);
                return want;
            },
        };
    }
    set className(v) { this.classes = new Set(String(v).split(/\s+/).filter(Boolean)); }
    get className() { return Array.from(this.classes).join(' '); }
    get textContent() {
        if (this.tagName === '#TEXT') return this._text;
        return this.children.map((c) => c.textContent).join('');
    }
    set textContent(v) { this.children = []; this.appendChild(new Node('#text', v)); }
    setAttribute(k, v) { this.attrs[k] = String(v); }
    getAttribute(k) {
        if (k.indexOf('data-') === 0) {
            const key = k.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase());
            return Object.prototype.hasOwnProperty.call(this.dataset, key) ? this.dataset[key] : null;
        }
        return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null;
    }
    appendChild(c) {
        if (c.parentNode) c.parentNode.removeChild(c);
        c.parentNode = this; this.children.push(c); return c;
    }
    insertBefore(c, ref) {
        if (c.parentNode) c.parentNode.removeChild(c);
        c.parentNode = this;
        const i = ref ? this.children.indexOf(ref) : -1;
        if (i < 0) this.children.push(c); else this.children.splice(i, 0, c);
        return c;
    }
    removeChild(c) {
        const i = this.children.indexOf(c);
        if (i >= 0) this.children.splice(i, 1);
        c.parentNode = null;
        return c;
    }
    remove() { if (this.parentNode) this.parentNode.removeChild(this); }
    get nextSibling() {
        if (!this.parentNode) return null;
        const sibs = this.parentNode.children;
        return sibs[sibs.indexOf(this) + 1] || null;
    }
    addEventListener(ev, fn) { (this._listeners[ev] = this._listeners[ev] || []).push(fn); }
    dispatch(ev, target) {
        let cur = target || this;
        const e = { type: ev, target: target || this };
        while (cur) {
            (cur._listeners[ev] || []).forEach((fn) => fn(e));
            cur = cur.parentNode;
        }
    }
    matches(sel) {
        let m = /^\.([\w-]+)$/.exec(sel);
        if (m) return this.classes.has(m[1]);
        m = /^\[([\w-]+)(?:="((?:[^"\\]|\\.)*)")?\]$/.exec(sel);
        if (m) {
            const v = this.getAttribute(m[1]);
            if (m[2] === undefined) return v !== null;
            return v === m[2].replace(/\\(.)/g, '$1');
        }
        throw new Error('stub selector not supported: ' + sel);
    }
    querySelectorAll(sel) {
        const out = [];
        const walk = (n) => {
            for (const c of n.children) {
                if (c.tagName !== '#TEXT' && c.matches(sel)) out.push(c);
                walk(c);
            }
        };
        walk(this);
        return out;
    }
    querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
    closest(sel) {
        let cur = this;
        while (cur) { if (cur.tagName !== '#TEXT' && cur.matches(sel)) return cur; cur = cur.parentNode; }
        return null;
    }
}

function mk(tag, cls, data, children) {
    const n = new Node(tag);
    if (cls) n.className = cls;
    Object.assign(n.dataset, data || {});
    (children || []).forEach((c) => n.appendChild(c));
    return n;
}

// The page's timers are the harness's: each context gets these in place of
// setTimeout and clearTimeout. A toast lives 10 s (notice.js LIFETIME_MS), and
// the drop timers of the four toasts this file raises kept node up ten seconds
// past the last assertion (the PASS line at 37 ms, the exit at 10,022 ms).
// runPageTimers runs what is still pending, soonest first, once the
// assertions are done and before the verdict, so one that throws still fails.
const pageTimers = new Map(); // handle -> { fn, args, due, seq }
let pageTimerSeq = 0;
function pageSetTimeout(fn, ms, ...args) {
    const h = setTimeout(() => { pageTimers.delete(h); fn(...args); }, ms);
    pageTimers.set(h, { fn, args, due: Date.now() + (Number(ms) || 0), seq: pageTimerSeq++ });
    return h;
}
function pageClearTimeout(h) {
    pageTimers.delete(h);
    clearTimeout(h);
}
function runPageTimers() {
    for (let n = 0; pageTimers.size > 0; n++) {
        if (n === 1000) throw new Error('the page keeps setting timers: ' + pageTimers.size + ' pending after 1000 run');
        const [h, t] = Array.from(pageTimers).sort((a, b) => a[1].due - b[1].due || a[1].seq - b[1].seq)[0];
        pageClearTimeout(h);
        t.fn(...t.args);
    }
}

function loadUtils(fetchImpl) {
    // notice.js's toast and http.js's send are settings.js's own.
    const src = sharedSource(['dom.js', 'notice.js', 'http.js', 'settings.js']);
    const transformed = src
        .replace(/export\s+(async\s+)?function\s+/g, '$1function ')
        .replace(/export\s+const\s+/g, 'const ');
    const body = mk('body');
    const toasts = [];
    const ctx = vm.createContext({
        Node,
        document: {
            body,
            createElement: (t) => new Node(t),
            createTextNode: (t) => new Node('#text', t),
            getElementById: () => null,
            addEventListener: () => {},
            querySelectorAll: () => [],
        },
        window: { addEventListener: () => {} },
        console, setTimeout: pageSetTimeout, clearTimeout: pageClearTimeout, Promise,
        fetch: fetchImpl || (() => Promise.reject(new Error('no fetch in this test'))),
        EventSource: function () {},
        location: { reload: () => {} },
    });
    vm.runInContext(transformed +
        '; this.durationFromText = durationFromText; this.durationToText = durationToText;' +
        ' this.collectList = collectList; this.settingsPage = settingsPage;' +
        ' this.toast = toast;', ctx);
    ctx.__toasts = toasts;
    return ctx;
}

const tick = () => new Promise((r) => setTimeout(r, 0));

(async () => {
    const u = loadUtils();

    // ─── durations, text → Go ─────────────────────────────────────────────
    for (const [text, want] of [
        ['45 min', '45m0s'], ['45min', '45m0s'], ['10 s', '10s'], ['1 h', '1h0m0s'],
        ['1 h 30 min', '1h30m0s'], ['90 s', '1m30s'], ['500 ms', '500ms'], ['1.5 h', '1h30m0s'],
        ['2 minutes', '2m0s'], ['3 hours', '3h0m0s'], ['0', '0s'], ['  10 S ', '10s'],
        // A Go string typed in is accepted, and comes back as Go writes it.
        ['45m0s', '45m0s'], ['1h30m', '1h30m0s'], ['10s', '10s'], ['1m30.5s', '1m30.5s'], ['250ms', '250ms'],
        ['1h0m0s', '1h0m0s'],
    ]) {
        eq(u.durationFromText(text), want, 'durationFromText(' + JSON.stringify(text) + ')');
    }
    for (const bad of ['abc', '45', '10 parsecs', '-5 min', '5 min x', 'min']) {
        eq(u.durationFromText(bad), null, 'durationFromText(' + JSON.stringify(bad) + ') is not a duration');
    }
    eq(u.durationFromText(''), '', 'blank stays blank');
    eq(u.durationFromText('   '), '', 'whitespace is blank');

    // ─── durations, Go → text ─────────────────────────────────────────────
    for (const [goStr, want] of [
        ['45m0s', '45 min'], ['10s', '10 s'], ['1h0m0s', '1 h'], ['1h30m0s', '1 h 30 min'],
        ['1m30s', '1 min 30 s'], ['500ms', '500 ms'], ['0s', '0 s'], ['2h', '2 h'], ['24h0m0s', '24 h'],
    ]) {
        eq(u.durationToText(goStr), want, 'durationToText(' + JSON.stringify(goStr) + ')');
    }
    eq(u.durationToText('garbage'), 'garbage', 'an unparseable stored value is shown as stored');
    eq(u.durationToText(''), '', 'blank shows blank');
    // Round trip: what the box shows parses back to what was stored.
    for (const goStr of ['45m0s', '10s', '1h0m0s', '1h30m0s', '1m30s', '500ms', '0s']) {
        eq(u.durationFromText(u.durationToText(goStr)), goStr, 'round trip ' + goStr);
    }

    // ─── list collect after remove-first ──────────────────────────────────
    {
        const list = mk('div', null, null, [
            mk('div', 'row', { v: 'a:9093' }), mk('div', 'row', { v: 'b:9093' }), mk('div', 'row', { v: 'c:9093' }),
        ]);
        const read = (r) => r.dataset.v;
        eq(JSON.stringify(u.collectList(list, '.row', read)), '["a:9093","b:9093","c:9093"]', 'collect all rows');
        list.children[0].remove();
        eq(JSON.stringify(u.collectList(list, '.row', read)), '["b:9093","c:9093"]', 'remove-first keeps the rest');
        list.children[1].remove();
        eq(JSON.stringify(u.collectList(list, '.row', read)), '["b:9093"]', 'remove-last keeps the first');
        list.appendChild(mk('div', 'row', { v: '' }));
        eq(JSON.stringify(u.collectList(list, '.row', read)), '["b:9093"]', 'a blank new row is left out');
        eq(JSON.stringify(u.collectList(null, '.row', read)), '[]', 'no container, no rows');
    }

    // ─── settingsPage: dirty tracking, one request, errors, discard ───────
    {
        // The page's draft lives in two plain objects standing in for its
        // inputs; read/write go through them as a page's would go through the DOM.
        const fleet = { host: 'rds', port: '8088' };
        const plant = { tz: 'UTC' };
        const root = mk('div', 'set-page set-ui');
        const hostInput = mk('input', 'set-inp', { field: 'host' });
        const portInput = mk('input', 'set-inp', { field: 'port' });
        const hostRow = mk('div', 'set-fld', null, [mk('label'), mk('div', 'v', null, [hostInput])]);
        const portRow = mk('div', 'set-fld', null, [mk('label'), mk('div', 'v', null, [portInput])]);
        root.appendChild(hostRow);
        root.appendChild(portRow);

        const calls = [];
        let answer = { ok: true, status: 200, body: { ok: true, status: 'ok', applied: ['fleet'], restart: [], failed: [] } };
        const page = u.settingsPage(root, {
            url: '/api/config',
            send: (method, url, body) => { calls.push({ method, url, body: JSON.parse(JSON.stringify(body)) }); return Promise.resolve(answer); },
            sections: {
                fleet: {
                    read: () => ({ host: fleet.host, port: fleet.port }),
                    write: (v) => { fleet.host = v.host; fleet.port = v.port; },
                    validate: (d) => (/^\d+$/.test(d.port) ? null : { port: 'Port must be a number.' }),
                    body: (d) => ({ host: d.host, port: Number(d.port) }),
                },
                plant: {
                    read: () => ({ tz: plant.tz }),
                    write: (v) => { plant.tz = v.tz; },
                },
            },
        });
        const bar = root.querySelector('.set-savebar');
        const prov = bar.querySelector('.prov');
        const saveBtn = bar.querySelector('[data-set="save"]');
        const discardBtn = bar.querySelector('[data-set="discard"]');
        assert(!!bar && !!saveBtn && !!discardBtn, 'the save bar is built when the page drew none');
        eq(prov.textContent, 'No unsaved changes', 'clean page');
        eq(saveBtn.disabled, true, 'Save is disabled until dirty');
        eq(discardBtn.disabled, true, 'Discard is disabled until dirty');
        eq(page.isDirty(), false, 'not dirty at load');

        fleet.host = 'rds2';
        root.dispatch('input', hostInput);
        await tick();
        eq(prov.textContent, 'Unsaved changes', 'an input makes the page dirty');
        assert(prov.classList.contains('dirty'), 'the dirty words take the dirty class');
        eq(saveBtn.disabled, false, 'Save is enabled when dirty');
        eq(JSON.stringify(page.dirtySections()), '["fleet"]', 'only the touched section is dirty');

        fleet.host = 'rds';
        page.update();
        eq(page.isDirty(), false, 'typing the old value back is clean again');

        // A client-side refusal: nothing is sent, the error sits under its row.
        fleet.port = 'abc';
        page.update();
        await page.save();
        eq(calls.length, 0, 'a client validation failure sends nothing');
        let err = root.querySelector('[data-err-for="port"]');
        assert(!!err && err.textContent === 'Port must be a number.', 'the field error is drawn');
        assert(err && err.parentNode === root && portRow.nextSibling === err, 'the error line sits right under its row');

        // A server refusal: one request, the server's errors under the fields.
        fleet.port = '9090';
        plant.tz = 'America/Chicago';
        page.update();
        answer = { ok: false, status: 400, body: { ok: false, error: 'Unknown time zone', errors: { tz: 'Unknown time zone', host: 'Host is unreachable' } } };
        await page.save();
        eq(calls.length, 1, 'one save is one request');
        eq(calls[0].method, 'PUT', 'the save is a PUT');
        eq(calls[0].url, '/api/config', 'to the URL the page passed');
        eq(JSON.stringify(calls[0].body), '{"fleet":{"host":"rds","port":9090},"plant":{"tz":"America/Chicago"}}',
            'the body is {section: wire} for the dirty sections, through body()');
        eq(root.querySelector('[data-err-for="port"]'), null, 'the old client error is cleared');
        err = root.querySelector('[data-err-for="host"]');
        assert(!!err && hostRow.nextSibling === err, 'a server field error is drawn under its row');
        const refusal = root.querySelector('.set-refusal');
        assert(refusal && !refusal.hidden && /Unknown time zone/.test(refusal.textContent),
            'an error with no field on the page goes in the refusal box: ' + (refusal && refusal.textContent));
        eq(page.isDirty(), true, 'a refused save stays dirty');

        // Only one section dirty: only it is sent.
        plant.tz = 'UTC';
        page.update();
        answer = { ok: true, status: 200, body: { ok: true, status: 'ok', applied: ['fleet'], restart: ['Fleet address'], failed: [] } };
        await page.save();
        eq(calls.length, 2, 'second save, second request');
        eq(JSON.stringify(Object.keys(calls[1].body)), '["fleet"]', 'a clean section is not sent');
        eq(page.isDirty(), false, 'a saved page is clean');
        eq(prov.textContent, 'No unsaved changes', 'and says so');
        eq(saveBtn.disabled, true, 'Save is disabled again');
        eq(root.querySelector('.set-err'), null, 'a good save clears the field errors');
        const notice = root.querySelector('.set-notice');
        assert(notice && !notice.hidden && /Fleet address/.test(notice.textContent), 'the restart notice names the field');
        assert(notice.nextSibling === refusal && refusal.nextSibling === bar, 'notice and refusal sit directly above the bar');
        eq(refusal.hidden, true, 'no refusal after a clean save');

        // failed: saved, but a reconfigure did not take.
        fleet.host = 'rds3';
        page.update();
        answer = { ok: true, status: 200, body: { ok: true, applied: [], restart: [], failed: ['fleet'] } };
        await page.save();
        assert(!refusal.hidden && /not applied: fleet/.test(refusal.textContent), 'failed is shown: ' + refusal.textContent);
        eq(page.isDirty(), false, 'a save with a failed apply is still saved');
        eq(notice.hidden, true, 'an empty restart list clears the notice');

        // Discard writes the last saved values back.
        fleet.host = 'typo';
        plant.tz = 'Mars/Base';
        page.update();
        eq(JSON.stringify(page.dirtySections()), '["fleet","plant"]', 'two sections dirty');
        discardBtn.dispatch('click');
        eq(fleet.host, 'rds3', 'discard restores the saved host');
        eq(plant.tz, 'UTC', 'discard restores the saved zone');
        eq(page.isDirty(), false, 'discarded page is clean');
    }

    // ─── a section with its own save (Edge Shifts: PUT /api/shifts) ───────
    {
        const cfg = { tz: 'UTC' };
        const shifts = { rows: ['06:00-14:00'] };
        const root = mk('div', 'set-page set-ui');
        const tzRow = mk('div', 'set-fld', null, [mk('input', 'set-inp', { field: 'tz' })]);
        const shRow = mk('div', 'set-fld', null, [mk('input', 'set-inp', { field: 'shift_1' })]);
        root.appendChild(tzRow);
        root.appendChild(shRow);

        const order = [];
        let sharedAnswer = { ok: true, status: 200, body: { ok: true, applied: ['station'], restart: [], failed: [] } };
        let ownAnswer = { ok: true };
        const page = u.settingsPage(root, {
            url: '/api/config',
            send: (method, url, body) => { order.push({ door: url, body: JSON.parse(JSON.stringify(body)) }); return Promise.resolve(sharedAnswer); },
            sections: {
                station: { read: () => ({ tz: cfg.tz }), write: (v) => { cfg.tz = v.tz; } },
                shifts: {
                    label: 'shifts',
                    read: () => ({ rows: shifts.rows.slice() }),
                    write: (v) => { shifts.rows = v.rows.slice(); },
                    save: (d) => { order.push({ door: 'shifts', body: d }); return Promise.resolve(ownAnswer); },
                },
            },
        });
        const refusal = root.querySelector('.set-refusal');

        // Only the own-save section dirty: no shared request at all.
        shifts.rows = ['06:00-14:00', '14:00-22:00'];
        page.update();
        let out = await page.save();
        eq(order.length, 1, 'own-save only: one call');
        eq(order[0].door, 'shifts', 'and it is the section\x27s own save, not the shared door');
        eq(out.ok, true, 'own-save only: ok');
        eq(page.isDirty(), false, 'a saved own-save section is clean');

        // Both dirty: the shared request first, without the own-save section, then the own save.
        order.length = 0;
        cfg.tz = 'America/Chicago';
        shifts.rows = ['07:00-15:00'];
        page.update();
        out = await page.save();
        eq(order.map((o) => o.door).join(','), '/api/config,shifts', 'shared request first, then the own save');
        eq(JSON.stringify(Object.keys(order[0].body)), '["station"]', 'an own-save section is left out of the shared request');
        eq(JSON.stringify(order[1].body), '{"rows":["07:00-15:00"]}', 'the own save gets its draft');
        eq(page.isDirty(), false, 'both saved, page clean');
        eq(refusal.hidden, true, 'no refusal when both saved');

        // Partial: shared saves, own save fails with a field error and a general one.
        order.length = 0;
        cfg.tz = 'UTC';
        shifts.rows = ['25:00-26:00'];
        page.update();
        ownAnswer = { ok: false, error: 'shift hours are out of range', errors: { shift_1: 'Start must be 00:00-23:59.' } };
        out = await page.save();
        eq(out.ok, false, 'a partial outcome is not ok');
        eq(order.length, 2, 'both parts were sent');
        eq(JSON.stringify(page.dirtySections()), '["shifts"]', 'only the section that saved is clean');
        const err = root.querySelector('[data-err-for="shift_1"]');
        assert(!!err && shRow.nextSibling === err, 'the own save\x27s field error is drawn under its row');
        assert(!refusal.hidden && refusal.textContent === 'Settings saved; shifts failed: see the marked fields.',
            'the partial outcome is said plainly: ' + JSON.stringify(refusal.textContent));

        // The other way round, with an error that has no field on the page.
        order.length = 0;
        cfg.tz = 'Mars/Base';
        page.update();
        sharedAnswer = { ok: false, status: 400, body: { ok: false, error: 'Unknown time zone', errors: { timezone: 'Unknown time zone' } } };
        ownAnswer = { ok: true };
        out = await page.save();
        eq(JSON.stringify(page.dirtySections()), '["station"]', 'the refused shared section stays dirty, the saved own section is clean');
        assert(refusal.textContent === 'Settings failed: Unknown time zone; shifts saved.',
            'shared failure, own success: ' + JSON.stringify(refusal.textContent));
        eq(root.querySelector('[data-err-for="shift_1"]'), null, 'the previous field errors are cleared');

        // An own save that throws is a failure, not an exception out of save().
        order.length = 0;
        sharedAnswer = { ok: true, status: 200, body: { ok: true, restart: [], failed: [] } };
        cfg.tz = 'UTC';
        shifts.rows = ['08:00-16:00'];
        page.update();
        const throwing = u.settingsPage(mk('div', 'set-ui'), {
            url: '/x', send: () => Promise.resolve(sharedAnswer),
            sections: { s: { label: 'shifts', read: () => ({ v: shifts.rows[0] }), save: () => Promise.reject(new Error('offline')) } },
        });
        shifts.rows = ['09:00-17:00'];
        throwing.update();
        out = await throwing.save();
        eq(out.ok, false, 'a thrown own save is a failure');
        eq(throwing.isDirty(), true, 'and stays dirty');
        eq(throwing.state.refusal, 'Not saved. Offline', 'one part only: the plain refusal');

        // An own save the door already said on the notice (a lapsed session's
        // "Signed out" with Sign in: shown) adds nothing to "not saved" or
        // "failed" (the Edge's shifts, config.js).
        order.length = 0;
        cfg.tz = 'America/Chicago';
        shifts.rows = ['10:00-18:00'];
        page.update();
        ownAnswer = { ok: false, shown: true, error: 'Signed out' };
        out = await page.save();
        assert(refusal.textContent === 'Settings saved; shifts failed.', 'partial, own save shown: ' + JSON.stringify(refusal.textContent));
        const shownOnly = u.settingsPage(mk('div', 'set-ui'), {
            url: '/x', send: () => Promise.resolve(sharedAnswer),
            sections: { s: { label: 'shifts', read: () => ({ v: shifts.rows[0] }), save: () => Promise.resolve({ ok: false, shown: true, error: 'Signed out' }) } },
        });
        shifts.rows = ['11:00-19:00'];
        shownOnly.update();
        await shownOnly.save();
        eq(shownOnly.state.refusal, 'Not saved.', 'one part only, shown: nothing after "Not saved."');

        // An own save the door wrote in part (partway): its error names only
        // what was not saved (the Nodes page's group pop-up, nodes-group.js).
        const inPart = (withShared) => u.settingsPage(mk('div', 'set-ui'), {
            url: '/x', send: () => Promise.resolve(sharedAnswer),
            sections: Object.assign(withShared ? { station: { read: () => ({ tz: cfg.tz }), write: (v) => { cfg.tz = v.tz; } } } : {}, {
                s: { label: 'shifts', read: () => ({ v: shifts.rows[0] }),
                    save: () => Promise.resolve({ ok: false, partway: true, error: 'Shift 2 of LINE-1 was not saved: the store refused it.' }) },
            }),
        });
        const onePart = inPart(false);
        shifts.rows = ['12:00-20:00'];
        onePart.update();
        await onePart.save();
        eq(onePart.state.refusal, 'Shift 2 of LINE-1 was not saved: the store refused it.',
            'one part only, written in part: the door\x27s words alone, no "Not saved."');
        const twoParts = inPart(true);
        cfg.tz = 'Europe/Paris';
        shifts.rows = ['13:00-21:00'];
        twoParts.update();
        await twoParts.save();
        eq(twoParts.state.refusal, 'Settings saved; shifts saved in part: Shift 2 of LINE-1 was not saved: the store refused it.',
            'with another part, written in part: "saved in part" before the door\x27s words, not "failed"');
    }

    // ─── afterSave and rebase: a page whose sections have their own doors ──
    // reads back once after a save (the Processes page's Settings), and
    // re-baselines the sections that saved from what it read.
    {
        const draft = { a: 'one', b: 'two' };
        let readBacks = 0;
        let seen = null;
        const page = u.settingsPage(mk('div', 'set-ui'), {
            sections: {
                a: { read: () => ({ v: draft.a }), save: () => Promise.resolve({ ok: true }) },
                b: { read: () => ({ v: draft.b }), save: () => Promise.resolve({ ok: false, error: 'refused' }) },
            },
            afterSave: async (out) => {
                readBacks++;
                seen = out;
                draft.a = draft.a.toUpperCase();   // the server normalised it
                page.rebase(Object.keys(out.own).filter((n) => out.own[n].ok));
            },
        });
        draft.a = 'uno';
        draft.b = 'dos';
        page.update();
        const out = await page.save();
        eq(readBacks, 1, 'afterSave runs once per save');
        eq(seen === out, true, 'afterSave is handed the outcome');
        eq(JSON.stringify(page.dirtySections()), '["b"]', 'the section that saved is clean as read back; the refused one stays dirty');
        page.rebase();
        eq(page.isDirty(), false, 'rebase() with no names takes every section as saved');
        const failing = u.settingsPage(mk('div', 'set-ui'), {
            sections: { a: { read: () => ({ v: draft.a }), save: () => Promise.resolve({ ok: true }) } },
            afterSave: () => Promise.reject(new Error('read failed')),
        });
        draft.a = 'eins';
        failing.update();
        const bad = await failing.save();
        eq(bad.ok, false, 'a read-back that fails is a failed save');
        assert(/reading back failed: read failed/.test(failing.state.refusal), 'and says so: ' + JSON.stringify(failing.state.refusal));
    }

    // ─── an own save that put up its own notice (shown, on ok): no "Saved" ─
    // The Nodes page's group pop-up says an order issued while its layout
    // saved on a notice of its own (nodes-group.js saveLayout): one notice.
    {
        const said = async (answer) => {
            const ctx = loadUtils();
            const d = { v: 1 };
            const page = ctx.settingsPage(mk('div', 'set-ui'), {
                sections: { s: { read: () => ({ v: d.v }), save: () => Promise.resolve(answer) } },
            });
            d.v = 2;
            page.update();
            const out = await page.save();
            return JSON.stringify({ ok: out.ok, toasts: ctx.document.body.querySelectorAll('.notice-toast').map((t) => t.querySelector('.notice-text').textContent) });
        };
        eq(await said({ ok: true }), '{"ok":true,"toasts":["Saved"]}', 'an own save: "Saved" on the notice');
        eq(await said({ ok: true, shown: true }), '{"ok":true,"toasts":[]}', 'an own save that put up its own notice (shown): no "Saved"');
    }

    // ─── stopOnFailure: the own saves stop at the first that fails ────────
    {
        const d = { a: 1, b: 1, c: 1 };
        const sent = [];
        const sec = (n, ok) => ({ label: n, read: () => ({ v: d[n] }),
            save: () => { sent.push(n); return Promise.resolve(ok ? { ok: true } : { ok: false, error: 'refused' }); } });
        const page = u.settingsPage(mk('div', 'set-ui'), { stopOnFailure: true,
            sections: { a: sec('a', true), b: sec('b', false), c: sec('c', true) } });
        d.a = 2; d.b = 2; d.c = 2;
        page.update();
        const out = await page.save();
        eq(JSON.stringify(sent), '["a","b"]', 'after b fails, c is not sent');
        eq(JSON.stringify(page.dirtySections()), '["b","c"]', 'the failed one and the one not sent stay dirty');
        eq(out.own.c && out.own.c.skipped, true, 'the outcome marks c skipped');
        eq(page.state.refusal, 'A saved; b failed: refused; c not sent.', 'and says it: ' + JSON.stringify(page.state.refusal));
    }

    // ─── the default save door: http.js's send, the notice off ────────────
    // Both servers' config pages save through settingsPage's default door, PUT
    // /api/config. Each answer is as its server writes it: Core configRefusal
    // and requireAuth's 401; the Edge's writeConfigRefusal and its admin
    // routes' 303 to /login, which fetch follows. A lapsed session is no save.
    {
        const reply = (status, text, extra) => Object.assign({
            ok: status >= 200 && status < 300, status, redirected: false, url: '',
            headers: { get: (k) => (String(k).toLowerCase() === 'content-type' ? (extra && extra.type) || 'application/json' : null) },
            text: () => Promise.resolve(text),
        }, extra || {});
        const saveWith = async (answer) => {
            const sent = [];
            const ctx = loadUtils((url, init) => {
                sent.push({ url, method: init && init.method, headers: init && init.headers, body: init && init.body });
                return typeof answer === 'function' ? answer() : Promise.resolve(answer);
            });
            const draft = { port: '8088' };
            const portInput = mk('input', 'set-inp', { field: 'port' });
            const portRow = mk('div', 'set-fld', null, [mk('label'), mk('div', 'v', null, [portInput])]);
            const root = mk('div', 'set-page set-ui', null, [portRow]);
            const page = ctx.settingsPage(root, {
                url: '/api/config',
                sections: { fleet: { read: () => ({ port: draft.port }), write: (v) => { draft.port = v.port; } } },
            });
            draft.port = '9090';
            page.update();
            const out = await page.save();
            // A toast's words and its action's label, without its ×.
            const toasts = ctx.document.body.querySelectorAll('.notice-toast').map((t) => t.querySelector('.notice-text').textContent
                + ((t.querySelector('.notice-action') || {}).textContent || ''));
            const errFor = root.querySelector('[data-err-for="port"]');
            return { out, page, sent, toasts, fieldErr: errFor ? errFor.textContent : null };
        };
        const CONFIG_REFUSAL = '{"error":"Port must be a number.","errors":{"port":"Port must be a number."},"ok":false}\n';

        let r = await saveWith(reply(200, '{"ok":true,"applied":["fleet"],"restart":[],"failed":[]}\n'));
        eq(r.sent.length, 1, 'default door: one request');
        eq(r.sent[0].method + ' ' + r.sent[0].url, 'PUT /api/config', 'default door: PUT to the page\'s URL');
        eq(JSON.stringify(r.sent[0].headers), '{"Accept":"application/json","Content-Type":"application/json"}', 'default door: asks for JSON, sends JSON');
        eq(r.sent[0].body, '{"fleet":{"port":"9090"}}', 'default door: the shared request');
        eq(r.out.ok, true, 'default door: a 200 saves');
        eq(r.page.isDirty(), false, 'default door: saved is clean');
        eq(JSON.stringify(r.toasts), '["Saved"]', 'default door: "Saved" on the notice');

        for (const [who, status] of [['Core configRefusal', 400], ['Edge writeConfigRefusal', 400]]) {
            r = await saveWith(reply(status, CONFIG_REFUSAL));
            eq(r.fieldErr, 'Port must be a number.', who + ': the field error under its row');
            eq(r.page.state.refusal, 'Not saved. See the marked fields.', who + ': the refusal box');
            eq(r.page.isDirty(), true, who + ': stays dirty');
            eq(JSON.stringify(r.toasts), '[]', who + ': nothing on the notice (the page says it)');
        }

        r = await saveWith(reply(401, '{"error":"unauthorized"}\n'));
        eq(r.page.state.refusal, 'Not saved.', 'Core lapsed session (401): the box adds nothing, the notice says Signed out');
        eq(r.page.isDirty(), true, 'Core lapsed session: stays dirty');

        r = await saveWith(reply(200, '<!DOCTYPE html><html><body><form action="/login">', {
            redirected: true, url: 'http://edge.test/login?next=%2Fconfig', type: 'text/html; charset=utf-8',
        }));
        eq(r.out.ok, false, 'Edge lapsed session (303 to the login page): not a save');
        eq(r.page.state.refusal, 'Not saved.', 'Edge lapsed session: the box adds nothing');
        eq(r.page.isDirty(), true, 'Edge lapsed session: stays dirty');
        eq(JSON.stringify(r.toasts), '["Signed outSign in"]', 'Edge lapsed session: no "Saved"; Signed out once, on the notice, with Sign in');

        r = await saveWith(reply(502, '<html><body>Bad Gateway</body></html>', { type: 'text/html' }));
        eq(r.page.state.refusal, 'Not saved. Server error (502)', 'a proxy\'s HTML page: a sentence, not its markup');

        r = await saveWith(() => Promise.reject(new TypeError('Failed to fetch')));
        eq(r.page.state.refusal, 'Not saved. No answer from the server', 'no answer: the door\'s sentence');
        eq(r.page.isDirty(), true, 'no answer: stays dirty');
    }

    // ─── a page that drew its own bar keeps it ────────────────────────────
    {
        const own = mk('div', 'set-savebar', null, [
            mk('span', 'prov'), mk('button', 'set-btn quiet', { set: 'discard' }), mk('button', 'set-btn primary', { set: 'save' }),
        ]);
        const root = mk('div', 'set-page set-ui', null, [own]);
        u.settingsPage(root, { url: '/x', restart: ['Station UID'], sections: { a: { read: () => ({}) } } });
        eq(root.querySelectorAll('.set-savebar').length, 1, 'no second bar');
        const notice = root.querySelector('.set-notice');
        assert(notice && !notice.hidden && /Station UID/.test(notice.textContent), 'the notice at render shows the server list');
    }

    runPageTimers();
    if (failed > 0) {
        console.error('FAILED: ' + failed + ' of ' + (passed + failed));
        process.exit(1);
    }
    console.log('PASS: ' + passed + ' assertions for settings helpers in shared/settings.js');
})().catch((e) => { console.error(e && e.stack || e); process.exit(1); });
