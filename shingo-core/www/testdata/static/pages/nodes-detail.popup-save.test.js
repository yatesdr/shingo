// Unit tests for the node pop-up's load and Save (nodes-detail.js
// openNodeModal, loadNodeDetail, handleNodeSave). Run under plain Node by
// TestJSUnits (jsunits_test.go). Exit 0 on pass, 1 on any
// assertion failure.
//
// The pop-up opens on defaults and fills in the node's stored settings after,
// so, as on the payloads page, it writes nothing until the detail for the node
// it shows has loaded, and then writes what the person changed. A node group
// opens its own pop-up (nodes-group.js, nodes-group.popup.test.js), which took
// this file's group cases with it: the four group settings, the waiting
// spots, the kanban, and what a group's save posts.
//
// Scar: the fill died on a ReferenceError, and every Save on a group wrote the
// defaults over its retrieve and store algorithms, its ASRS switch and
// resolve-around, unawaited.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', 'static', 'pages');

let failures = 0;
function check(name, cond, detail) {
    if (cond) {
        console.log('  ok  ' + name);
    } else {
        failures++;
        console.log('  FAIL ' + name + (detail ? ' — ' + detail : ''));
    }
}
function same(name, got, want) {
    const g = JSON.stringify(got), w = JSON.stringify(want);
    check(name, g === w, 'got ' + g + ', want ' + w);
}
// A rejection the page leaves unhandled is an error it never showed anyone.
process.on('unhandledRejection', (e) => check('the page handles its own errors', false, String(e && e.message || e)));

// --- a fake DOM: just what the pop-up reads and writes ----------------------

// matches answers the few selector shapes the pop-up's queries use: .cls,
// [data-foo-bar], tag, tag.cls and tag[attr="v"].
function matches(e, sel) {
    let m;
    if ((m = /^\[data-([a-z-]+)\]$/.exec(sel))) {
        const key = m[1].replace(/-([a-z])/g, (_, c) => c.toUpperCase());
        return e.dataset[key] !== undefined;
    }
    if ((m = /^([a-z]*)\.([\w-]+)$/.exec(sel))) {
        return (!m[1] || e.tagName === m[1]) && e.classList.contains(m[2]);
    }
    if ((m = /^([a-z]+)\[(\w+)="([^"]*)"\]$/.exec(sel))) {
        return e.tagName === m[1] && String(e[m[2]]) === m[3];
    }
    return /^[a-z]+$/.test(sel) && e.tagName === sel;
}

function fakeEl(tag) {
    const classes = new Set();
    const e = {
        tagName: tag || 'div', type: '', name: '', value: '', checked: false, textContent: '',
        dataset: {}, style: {}, children: [], parent: null, submitted: 0,
        classList: {
            add(c) { classes.add(c); },
            remove(c) { classes.delete(c); },
            toggle(c, on) { if (on === undefined ? !classes.has(c) : on) classes.add(c); else classes.delete(c); },
            contains(c) { return classes.has(c); },
        },
        get className() { return Array.from(classes).join(' '); },
        set className(v) { classes.clear(); String(v).split(/\s+/).filter(Boolean).forEach((c) => classes.add(c)); },
        appendChild(c) { c.parent = e; e.children.push(c); return c; },
        remove() { if (e.parent) e.parent.children = e.parent.children.filter((c) => c !== e); },
        closest(sel) { for (let p = e; p; p = p.parent) if (matches(p, sel)) return p; return fakeEl(); },
        querySelector(sel) { return e.querySelectorAll(sel)[0] || null; },
        querySelectorAll(sel) {
            const out = [];
            (function walk(n) { n.children.forEach((c) => { if (matches(c, sel)) out.push(c); walk(c); }); })(e);
            return out;
        },
        addEventListener() {}, scrollIntoView() {}, focus() {},
        submit() { e.submitted++; },
    };
    let html = '';
    Object.defineProperty(e, 'innerHTML', {
        get() { return html; },
        set(v) {
            html = v;
            e.children = [];
            // The boxes a row is drawn with, by class, with the value each was drawn with.
            const re = /<(input|span|button)([^>]*)>/g;
            let m;
            while ((m = re.exec(v)) !== null) {
                const attr = (name) => { const a = new RegExp(' ' + name + '="([^"]*)"').exec(m[2]); return a ? a[1] : ''; };
                const c = fakeEl(m[1]);
                c.className = attr('class');
                c.value = attr('value');
                e.appendChild(c);
            }
        },
    });
    return e;
}

function newDocument() {
    const byId = {};
    const doc = {
        body: fakeEl('body'),
        getElementById(id) { return (byId[id] = byId[id] || Object.assign(fakeEl(), { id })); },
        createElement(tag) { return fakeEl(tag); },
        addEventListener() {},
        querySelector() { return null; },
        querySelectorAll() { return []; },
    };
    doc.getElementById('page-data').dataset = { authenticated: 'true', binTypes: '[]', edges: '[]' };
    // As the template draws it: the table turn starts hidden.
    doc.getElementById('nf-table-turn').classList.add('hide');
    return doc;
}

// --- the network, controlled per test ---------------------------------------

function deferred() {
    let resolve, reject;
    const p = new Promise((res, rej) => { resolve = res; reject = rej; });
    return { p, resolve, reject };
}

// nodeAdapter is the shared node adapter (shared/node-picker.js) as served,
// over a shell that keeps only its value: these tests read the saves, and the
// pickers' rows are core-pickers/kanban-page.txt's.
function nodeAdapter() {
    const src = fs.readFileSync(path.join(SRC_DIR, '..', '..', '..', '..', 'shared', 'node-picker.js'), 'utf8')
        .replace(/^import[^;]+;\s*/mg, '').replace(/^export /mg, '');
    const shell = (host, o) => {
        let v = o.selected == null ? '' : String(o.selected);
        return { el: host, input: { addEventListener() {} }, value: () => v, set(x) { v = x == null ? '' : String(x); }, refresh() {}, destroy() {} };
    };
    return vm.runInNewContext('(function (createPicker, el) {\n' + src + '\nreturn { nodeSource, nodePicker, nodeWhy };\n})', {})(shell, () => ({}));
}

// run evaluates one page module in its own context, its imports taken from
// lent and its exports left as the context's globals. An import() resolves to
// the module lent under its URL (globals.__lazy).
function run(name, globals, lent) {
    const file = path.join(SRC_DIR, name);
    const src = fs.readFileSync(file, 'utf8')
        .replace(/\bimport\('([^']*)'\)/g, (_, spec) => '__lazy(' + JSON.stringify(spec) + ')')
        .replace(/^import \{([^}]*)\} from '([^']*)';$/mg, (_, names) => {
            // `confirm as uiConfirm` binds uiConfirm: lend by the name the page uses.
            names.split(',').map((n) => n.trim().split(/\s+as\s+/).pop()).filter(Boolean).forEach((n) => {
                globals[n] = lent(n);
            });
            return '';
        })
        .replace(/^export /mg, '');
    const ctx = vm.createContext(globals);
    vm.runInContext(src, ctx, { filename: file });
    return ctx;
}

// load runs nodes-detail.js and the nodes-kanban.js it imports in a fresh page,
// each in its own context over one document. gets maps a URL prefix to the
// answer for that GET (the rest never answer); posts are recorded and
// answered by post(url, body), which defaults to success.
function load(gets, post) {
    const posts = [];
    const opened = [];
    const toasts = [];
    const doc = newDocument();
    const answer = (url, body) => {
        posts.push({ url, body });
        return post ? post(url, body) : Promise.resolve({});
    };
    const app = Object.assign(nodeAdapter(), {
        escapeHtml: (s) => String(s == null ? '' : s),
        el() { return fakeEl(); },
        api() { return new Promise(() => {}); },
        delegateActions() {},
        openFromQuery() {},
        uiConfirm() { return Promise.resolve(true); },
        toast(message, level) { toasts.push({ message, level }); },
        apiGet(url) {
            for (const prefix of Object.keys(gets)) {
                if (url.indexOf(prefix) === 0) return gets[prefix](url);
            }
            return new Promise(() => {});
        },
        apiPost: answer,
    });
    const lazy = { '/static/pages/nodes-group.js': { openGroupModal(tile) { opened.push(tile); } } };
    const globals = () => ({
        document: doc,
        console: { log() {}, warn() {}, error() {} },
        setTimeout() {}, clearTimeout() {},
        JSON, Promise, Error, Set, Map, Array, Object, Number, String, Math,
        parseInt, parseFloat, isFinite, encodeURIComponent,
        __lazy: (spec) => (lazy[spec] ? Promise.resolve(lazy[spec]) : Promise.reject(new Error('nothing lent at ' + spec))),
    });
    const fromApp = (n) => app[n];
    const kanban = run('nodes-kanban.js', globals(), fromApp);
    // An older nodes-detail.js may import a name nodes-kanban.js no longer has.
    const ctx = run('nodes-detail.js', globals(), (n) => app[n] ||
        (typeof kanban[n] === 'function' ? (...a) => kanban[n](...a) : () => Promise.resolve(true)));
    return { ctx, doc, posts, toasts, opened, form: doc.getElementById('node-form') };
}

// props are the posts that write a node property.
function props(posts) {
    return posts.filter((p) => p.url === '/api/nodes/properties/set').map((p) => p.body);
}

// spot is a plain node's tile, as the nodes page draws it; group a group's.
function spot(id, name) {
    return { dataset: { id: String(id), name: name, typeCode: 'NODE', nodeTypeId: '1', synthetic: 'false', enabled: 'true', count: '0' } };
}
function group(id, name) {
    return { dataset: { id: String(id), name: name, typeCode: 'NGRP', nodeTypeId: '3', synthetic: 'true', enabled: 'true', count: '0' } };
}

// detail is /api/nodes/detail's answer for a spot with these properties.
function detail(id, props) {
    return {
        node: { id: id, node_type_code: 'NODE', parent_id: null },
        bin_type_mode: 'all', station_mode: 'all',
        stations: [], effective_stations: [], bin_types: [], effective_bin_types: [],
        properties: Object.keys(props).map((k) => ({ key: k, value: props[k] })),
    };
}

// A spot's stored table turn: a quarter turn, before the set-down.
const STORED = { table_turn_rad: String(Math.PI / 2), table_turn_side: 'set_down' };
const DEFAULTS = { deg: '', side: 'lift' };
const DETAIL = '/api/nodes/detail';
const FAILED = "Could not load this node's saved settings. Nothing will be saved. Close and reopen.";

// idOf is the node id a URL asks about.
const idOf = (url) => Number(/id=(\d+)/.exec(url)[1]);

const settle = async () => { for (let i = 0; i < 6; i++) await new Promise((r) => setImmediate(r)); };

function shown(doc) {
    return { deg: doc.getElementById('nf-turn-deg').value, side: doc.getElementById('nf-turn-side').value };
}

// opened is a page with spot 12 open and its detail answered.
async function opened(props, post) {
    const page = load({ [DETAIL]: () => Promise.resolve(detail(12, props)) }, post);
    page.ctx.openNodeModal(spot(12, 'SPOT-A'));
    await settle();
    return page;
}

async function main() {
    console.log("opening a spot shows its stored table turn");
    {
        const { doc } = await opened(STORED);
        same('the stored turn in the form', shown(doc), { deg: '90', side: 'set_down' });
        check('the section is shown', !doc.getElementById('nf-table-turn').classList.contains('hide'));
    }

    console.log("Save with nothing changed writes no property");
    {
        const { ctx, posts, form } = await opened(STORED);
        await ctx.handleNodeSave(null, null);
        same('no property posts', props(posts), []);
        check('the form is submitted', form.submitted === 1, 'submitted ' + form.submitted);
    }

    console.log("one changed setting writes that key alone, and the form waits for it");
    {
        const write = deferred();
        const { ctx, doc, posts, form } = await opened(STORED, () => write.p);
        doc.getElementById('nf-turn-side').value = 'lift';
        const saving = ctx.handleNodeSave(null, null);
        await settle();
        same('exactly the changed key', props(posts), [{ node_id: 12, key: 'table_turn_side', value: 'lift' }]);
        check('not submitted while the write is out', form.submitted === 0, 'submitted ' + form.submitted);
        write.resolve({});
        await saving;
        check('submitted once it answers', form.submitted === 1, 'submitted ' + form.submitted);
    }

    console.log("a write that fails stops the save");
    {
        const { ctx, doc, posts, toasts, form } = await opened(STORED, () => Promise.reject('fleet is offline'));
        doc.getElementById('nf-turn-side').value = 'lift';
        await ctx.handleNodeSave(null, null);
        same('the one write was tried', posts.map((p) => p.body), [{ node_id: 12, key: 'table_turn_side', value: 'lift' }]);
        check('the form is not submitted', form.submitted === 0, 'submitted ' + form.submitted);
        check('the reason is shown', toasts.some((t) => t.level === 'error' && t.message.indexOf('fleet is offline') >= 0), JSON.stringify(toasts));
    }

    console.log("a detail that fails to load: Save writes nothing and says why");
    {
        const { ctx, doc, posts, toasts, form } = load({ [DETAIL]: () => Promise.reject('502 Bad Gateway') });
        ctx.openNodeModal(spot(12, 'SPOT-A'));
        await settle();
        same('the pop-up says so', doc.getElementById('nf-load-error').textContent, FAILED);
        await ctx.handleNodeSave(null, null);
        same('nothing posted', posts, []);
        check('the form is not submitted', form.submitted === 0, 'submitted ' + form.submitted);
        check('Save says why', toasts.some((t) => t.message === FAILED), JSON.stringify(toasts));
    }

    console.log("a fill that throws part-way counts as failed, not loaded (the 2026-10-08 shape)");
    {
        const broken = detail(12, STORED);
        broken.bin_types = {}; // not a list: the fill throws before the properties
        const { ctx, doc, posts, form } = load({ [DETAIL]: () => Promise.resolve(broken) });
        ctx.openNodeModal(spot(12, 'SPOT-A'));
        await settle();
        same('the pop-up says so', doc.getElementById('nf-load-error').textContent, FAILED);
        await ctx.handleNodeSave(null, null);
        check('Save writes nothing', form.submitted === 0 && posts.length === 0, 'submitted ' + form.submitted + ', posts ' + posts.length);
    }

    console.log("a Save before the detail answers writes nothing and says so");
    {
        const { ctx, posts, toasts, form } = load({ [DETAIL]: () => new Promise(() => {}) });
        ctx.openNodeModal(spot(12, 'SPOT-A'));
        await ctx.handleNodeSave(null, null);
        same('nothing posted', posts, []);
        check('the form is not submitted', form.submitted === 0, 'submitted ' + form.submitted);
        check('Save says why', toasts.length === 1, JSON.stringify(toasts));
    }

    console.log("a late answer for the last node opened changes nothing in the next");
    {
        const answers = { 12: deferred(), 13: deferred() };
        const { ctx, doc, posts, form } = load({ [DETAIL]: (url) => answers[idOf(url)].p });
        ctx.openNodeModal(spot(12, 'SPOT-A'));
        ctx.openNodeModal(spot(13, 'SPOT-B'));
        answers[12].resolve(detail(12, STORED));
        await settle();
        same("12's settings are not in 13's form", shown(doc), DEFAULTS);
        await ctx.handleNodeSave(null, null);
        check("12's answer does not count as 13's load", form.submitted === 0 && posts.length === 0, 'submitted ' + form.submitted + ', posts ' + posts.length);
    }

    console.log("a late failure for the last node opened does not block the next");
    {
        const answers = { 12: deferred(), 13: deferred() };
        const { ctx, doc, posts, form } = load({ [DETAIL]: (url) => answers[idOf(url)].p });
        ctx.openNodeModal(spot(12, 'SPOT-A'));
        ctx.openNodeModal(spot(13, 'SPOT-B'));
        answers[13].resolve(detail(13, {}));
        await settle();
        answers[12].reject('timeout');
        await settle();
        same("12's failure is not shown in 13's pop-up", doc.getElementById('nf-load-error').textContent, '');
        await ctx.handleNodeSave(null, null);
        check('13 saves, and writes none of its settings', form.submitted === 1 && props(posts).length === 0,
            'submitted ' + form.submitted + ', ' + JSON.stringify(props(posts)));
    }

    console.log("a spot's Save posts the tile's name, enabled, type and parent with the form (nodes-detail.js, the comment at its top)");
    {
        const { ctx, doc, form } = await opened(STORED);
        await ctx.handleNodeSave(null, null);
        same('the form carries the tile', {
            name: doc.getElementById('nf-name').value, enabled: doc.getElementById('nf-enabled').checked,
            type: doc.getElementById('nf-node-type-id').value, parent: doc.getElementById('nf-parent-id').value,
        }, { name: 'SPOT-A', enabled: true, type: '1', parent: '' });
        check('the form is submitted', form.submitted === 1, 'submitted ' + form.submitted);
    }

    console.log("a group's tile opens the group's own pop-up, not this one");
    {
        const { ctx, posts, opened: groups } = load({ [DETAIL]: () => Promise.resolve(detail(12, {})) });
        ctx.openNodeModal(group(12, 'GRP-A'));
        await settle();
        same('the group pop-up is opened for it', groups.map((t) => t.dataset.name), ['GRP-A']);
        same('this pop-up reads nothing for it', posts, []);
    }

    if (failures) {
        console.log(failures + ' failure(s)');
        process.exit(1);
    }
    console.log('all passed');
    // Its fakes that never answer are still waiting: the end is said
    // (ran-to-end.js).
    process.exit(0);
}

main().catch((e) => { console.log('FAIL harness: ' + (e && e.stack || e)); process.exit(1); });
