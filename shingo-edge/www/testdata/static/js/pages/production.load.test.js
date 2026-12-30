// production.load.test.js, run by TestProductionLoadDefaultJS: the Production
// page's LOAD modal (production.js onLoadPayloadChanged) fills each manifest
// line's count with a full bin of the part, by protocol.ManifestItem's count
// rule: a template of ONE line counts pieces, so its default is the standard
// pack itself, not the pack times an assembly's pieces per cycle; a kit's
// lines are each the pack times their ratio. Its UoP count box takes 1 or more
// and opens on the pack, or blank for a part with no pack; the submit
// (submitLoadBin) refuses a count under 1 with the LOAD's sentence and posts
// nothing, and shows a refusal from Core as sent. LOAD and Clear Bin name the
// bin and the load the row drew at the click, whatever the row has drawn since.
// The functions are lifted
// out of production.js by name (the page wires itself when it loads) and run
// in a vm with a stubbed DOM and transport, as ask-pending.test.js runs the
// page's submits.

const fs = require('fs');
const path = require('path');
const vm = require('vm');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', '..', 'static', 'js', 'pages');
// The bin a row's button names (ask-act.js), as the page imports it.
const ASK_ACT = fs.readFileSync(path.join(SRC_DIR, '..', 'ask-act.js'), 'utf8');

let failures = 0;
let passed = 0;

function eq(what, got, want) {
    const g = JSON.stringify(got), w = JSON.stringify(want);
    if (g === w) { passed++; return; }
    failures++;
    console.log(`FAIL: ${what}\n  expected: ${w}\n  actual:   ${g}`);
}

// extractFn returns the source of the function named name in src: from its
// declaration to the brace that closes it.
function extractFn(src, name) {
    const m = new RegExp('(async\\s+)?function\\s+' + name + '\\s*\\(').exec(src);
    if (!m) throw new Error('no function ' + name);
    let depth = 0;
    for (let i = src.indexOf('{', m.index); i < src.length; i++) {
        if (src[i] === '{') depth++;
        else if (src[i] === '}' && --depth === 0) return src.slice(m.index, i + 1);
    }
    throw new Error('unclosed function ' + name);
}

// REFUSALS is shared/testdata/load-refusals.json: the one spelling of each
// sentence a LOAD is refused with, which the page's copy is held to.
const REFUSALS = JSON.parse(fs.readFileSync(
    path.join(__dirname, '..', '..', '..', '..', '..', '..', 'shared', 'testdata', 'load-refusals.json'), 'utf8'));

// COUNT is shared/count.js, real: the line counts are its linePieces.
const COUNT = (() => {
    const c = vm.createContext({});
    for (const f of ['count.js', 'count-words.js']) {
        vm.runInContext(fs.readFileSync(path.join(__dirname, '..', '..', '..', '..', '..', '..', 'shared', f), 'utf8')
            .replace(/^import\s[^;]*;[ \t]*$/mg, '').replace(/^export const /mg, 'var ').replace(/^export (?=function )/mg, ''), c);
    }
    return c;
})();

// defaults opens the modal on a part whose manifest read answers data, and
// returns each line's default count, keyed by part number.
async function defaults(data) {
    const src = fs.readFileSync(path.join(SRC_DIR, 'production.js'), 'utf8');
    const rows = { innerHTML: '', children: [], appendChild(c) { this.children.push(c); return c; } };
    const els = { 'rb-payload-code': { value: '' }, 'rb-manifest-rows': rows };
    const ctx = vm.createContext({
        document: {
            getElementById: (id) => els[id] || null,
            createElement: () => ({ style: {}, innerHTML: '' }),
        },
        rbPicker: { value: () => 'SYN-PL-A' },
        linePieces: COUNT.linePieces, uopRatio: COUNT.uopRatio, countBoxLabel: COUNT.countBoxLabel, typedNote: COUNT.typedNote,
        api: { get: async () => data },
        escapeHtml: (s) => String(s == null ? '' : s),
        encodeURIComponent, console, Promise,
    });
    vm.runInContext(extractFn(src, 'onLoadPayloadChanged') + '\n;globalThis.__fn = onLoadPayloadChanged;', ctx);
    await ctx.__fn();
    const out = {};
    for (const c of rows.children) {
        const m = /value="([^"]*)" data-part="([^"]*)"/.exec(c.innerHTML);
        if (m) out[m[2]] = m[1];
    }
    return out;
}

// countBox opens the modal on a part whose manifest read answers data, and
// returns the UoP count box's min and the value it opens on.
async function countBox(data) {
    const src = fs.readFileSync(path.join(SRC_DIR, 'production.js'), 'utf8');
    const rows = { innerHTML: '', children: [], appendChild(c) { this.children.push(c); return c; } };
    const els = { 'rb-payload-code': { value: '' }, 'rb-manifest-rows': rows };
    const ctx = vm.createContext({
        document: {
            getElementById: (id) => els[id] || null,
            createElement: () => ({ style: {}, innerHTML: '' }),
        },
        rbPicker: { value: () => 'SYN-PL-A' },
        linePieces: COUNT.linePieces, uopRatio: COUNT.uopRatio, countBoxLabel: COUNT.countBoxLabel, typedNote: COUNT.typedNote,
        api: { get: async () => data },
        escapeHtml: (s) => String(s == null ? '' : s),
        encodeURIComponent, console, Promise,
    });
    vm.runInContext(extractFn(src, 'onLoadPayloadChanged') + '\n;globalThis.__fn = onLoadPayloadChanged;', ctx);
    await ctx.__fn();
    for (const c of rows.children) {
        const box = /<input[^>]*id="rb-uop-count"[^>]*>/.exec(c.innerHTML);
        if (!box) continue;
        const min = /\smin="([^"]*)"/.exec(box[0]), value = /\svalue="([^"]*)"/.exec(box[0]);
        return { min: min ? min[1] : null, value: value ? value[1] : null };
    }
    return null;
}

// submit runs the LOAD's submit with the UoP count box holding typed, and
// returns the bodies it posted and the toasts it showed. With refusal, the
// post is refused with it, as postAct throws a refusal's error text. The modal
// was opened on DREW, and the row has drawn load 5 of the bin since.
const DREW = { nodeId: '2', allowedPayloads: '["SYN-PL-A"]', binId: '9', binEpoch: '4' };
async function submit(typed, refusal) {
    const src = fs.readFileSync(path.join(SRC_DIR, 'production.js'), 'utf8');
    const posts = [], toasts = [];
    const els = { 'rb-node-id': { value: '2' }, 'rb-payload-code': { value: '' }, 'rb-manifest-rows': {}, 'rb-uop-count': { value: typed } };
    const ctx = vm.createContext({
        document: {
            getElementById: (id) => els[id] || null,
            querySelectorAll: () => [{ value: '24', dataset: { part: 'SYN-PL-A1', desc: '' } }],
        },
        toast: (m) => toasts.push(m),
        postAct: async (url, body) => {
            posts.push(body);
            if (refusal) throw refusal;
            return {};
        },
        closeLoadBinModal: () => {},
        allowedOf: (btn) => JSON.parse(btn.dataset.allowedPayloads),
        rbField: {}, rbPicker: { set() {}, refresh() {} }, catalog: { load: async () => {} }, showModal: () => {},
        redrawRows: () => {},
        console, Promise,
    });
    vm.runInContext(extractFn(ASK_ACT, 'binSeen') + ['openLoadBinModal', 'submitLoadBin'].map(f => extractFn(src, f)).join('\n') +
        '\n;var rbSeen; globalThis.__open = openLoadBinModal; globalThis.__fn = submitLoadBin;', ctx);
    const row = { dataset: Object.assign({}, DREW) };
    await ctx.__open.call(row);
    row.dataset.binEpoch = '5';
    els['rb-payload-code'].value = 'SYN-PL-A';
    await ctx.__fn();
    return { posts: JSON.parse(JSON.stringify(posts)), toasts };
}

// requestEmpty opens Request Empty where the page's loader rows drew tiles and
// submits it after an order came to one of them, and returns what it posted.
async function requestEmpty(tiles) {
    const src = fs.readFileSync(path.join(SRC_DIR, 'production.js'), 'utf8');
    const posts = [];
    const rows = tiles.map(t => ({ dataset: { loaderTile: JSON.stringify(t) } }));
    const els = { 're-node-id': { value: '2' } };
    const ctx = vm.createContext({
        document: { getElementById: (id) => els[id] || null, querySelectorAll: (sel) => (sel === '[data-loader-tile]' ? rows : []) },
        toast: () => {}, showModal: () => {}, hideModal: () => {},
        postAct: async (url, body) => { posts.push([url, body]); return {}; },
        allowedOf: (btn) => JSON.parse(btn.dataset.allowedPayloads),
        reField: {}, rePicker: { set() {}, refresh() {}, value: () => 'SYN-PL-A' }, catalog: { load: async () => {} },
        parseInt, JSON, Array, console, Promise,
    });
    vm.runInContext('var reSeen;' + ['openRequestEmptyModal', 'submitRequestEmpty'].map(f => extractFn(src, f)).join('\n') +
        '\n;globalThis.__open = openRequestEmptyModal; globalThis.__fn = submitRequestEmpty;', ctx);
    await ctx.__open.call({ dataset: DREW });
    rows.forEach(r => { r.dataset.loaderTile = JSON.stringify(Object.assign(JSON.parse(r.dataset.loaderTile), { orders: [901] })); });
    await ctx.__fn();
    return JSON.parse(JSON.stringify(posts));
}

// clear runs Clear Bin on a row that drew DREW, and returns what it posted, the
// toasts it showed and how often it had the rows read again.
async function clear(refusal) {
    const src = fs.readFileSync(path.join(SRC_DIR, 'production.js'), 'utf8');
    const posts = [], toasts = [];
    let redrawn = 0;
    const ctx = vm.createContext({
        toast: (m) => toasts.push(m),
        postAct: async (url, body) => {
            posts.push([url, body]);
            if (refusal) throw refusal;
            return {};
        },
        redrawRows: () => { redrawn++; },
        console, Promise,
    });
    vm.runInContext(extractFn(ASK_ACT, 'binSeen') + '\n' + extractFn(src, 'clearBin') + '\n;globalThis.__fn = clearBin;', ctx);
    await ctx.__fn.call({ dataset: DREW });
    return { posts: JSON.parse(JSON.stringify(posts)), toasts, redrawn };
}

async function main() {
    if (!REFUSALS.load_of_zero || !REFUSALS.no_standard_pack) {
        throw new Error('shared/testdata/load-refusals.json holds no sentence: nothing was checked');
    }
    eq('one line at 2 pieces per assembly cycle: the default is the standard pack, 24, not 24 x 2',
        await defaults({ uop_capacity: 24, items: [{ part_number: 'SYN-PL-A1', parts_per_cycle: 2 }] }),
        { 'SYN-PL-A1': '24' });
    eq('a kit of two lines: each line is the pack times its ratio, as it always was',
        await defaults({ uop_capacity: 100, items: [
            { part_number: 'SYN-PL-L', parts_per_cycle: 2 }, { part_number: 'SYN-PL-R', parts_per_cycle: 1 }] }),
        { 'SYN-PL-L': '200', 'SYN-PL-R': '100' });

    eq('a part with a pack: the count box takes 1 or more and opens on the pack',
        await countBox({ uop_capacity: 24, items: [{ part_number: 'SYN-PL-A1', parts_per_cycle: 1 }] }),
        { min: '1', value: '24' });
    eq('a part with no pack: the count box opens blank, not on a 0 the submit refuses',
        await countBox({ items: [{ part_number: 'SYN-PL-A1', parts_per_cycle: 1 }] }),
        { min: '1', value: '' });
    const line = [{ part_number: 'SYN-PL-A1', quantity: 24, description: '' }];
    eq('a count of 0 is refused with the LOAD sentence and posts nothing', await submit('0'),
        { posts: [], toasts: [REFUSALS.load_of_zero] });
    eq('a negative count is refused the same way', await submit('-3'),
        { posts: [], toasts: [REFUSALS.load_of_zero] });
    eq('a blank count posts no uop_count: Core answers from the standard pack', await submit(''),
        { posts: [{ payload_code: 'SYN-PL-A', manifest: line, bin_id: 9, epoch: 4 }], toasts: ['Bin loaded'] });
    eq('a count of 24 posts 24', await submit('24'),
        { posts: [{ payload_code: 'SYN-PL-A', manifest: line, bin_id: 9, epoch: 4, uop_count: 24 }], toasts: ['Bin loaded'] });
    // A part with no standard pack, count blank: the page posts no uop_count and
    // has no sentence of its own; Core's refusal comes back through the Edge
    // (LoadBin's "load bin: ") and is shown as sent.
    eq('a blank count for a part with no pack: Core refuses, and the page shows its sentence as sent',
        await submit('', 'load bin: ' + REFUSALS.no_standard_pack),
        { posts: [{ payload_code: 'SYN-PL-A', manifest: line, bin_id: 9, epoch: 4 }], toasts: ['Error: load bin: ' + REFUSALS.no_standard_pack] });

    const tiles = [{ node_id: 2, node: 'SYN-W1', bin_id: 0, orders: [] }, { node_id: 3, node: 'SYN-W2', bin_id: null, orders: [7] }];
    eq('Request Empty names every loader tile as the page drew it when the form was opened', await requestEmpty(tiles),
        [['/api/process-nodes/2/request-empty', { payload_code: 'SYN-PL-A', seen: tiles }]]);

    const names = [['/api/process-nodes/2/clear-bin', { bin_id: 9, epoch: 4 }]];
    eq('Clear Bin names the bin and the load its row drew, and has the rows read again', await clear(),
        { posts: names, toasts: ['Bin cleared'], redrawn: 1 });
    eq('a refused Clear Bin shows the sentence and has the rows read again', await clear('clear bin: the bin changed'),
        { posts: names, toasts: ['Error: clear bin: the bin changed'], redrawn: 1 });

    if (failures > 0) {
        console.log(`production load: ${passed} passed, ${failures} FAILED`);
        process.exit(1);
    }
    console.log(`production load: ${passed} passed`);
}

main().catch((e) => { console.log('FAIL harness: ' + (e && e.stack || e)); process.exit(1); });
