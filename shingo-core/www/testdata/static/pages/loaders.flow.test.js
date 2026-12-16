// Unit tests for the Nodes page's stations: the create card, the box (the
// slots it asks for, what it says when one is empty, tap-to-assign) and the
// Settings behind its one link. Run under plain Node by TestJSUnits
// (jsunits_test.go). Exit 0 on pass, 1 on any assertion failure. Visibility is
// derived from state by formShape (docs/ui-style-guide.md form-state
// convention), so the rules are asserted directly as well as through the DOM.
// What these pin:
//   - the create card asks three things and nothing else;
//   - every place a station uses is a slot on its box, in plant words; an empty
//     required slot is red and says what it needs, and the header counts them;
//   - everything with a default sits in Settings, which saves one row at a time
//     and writes every other stored field back unchanged;
//   - a station's source shows: a red "Needs a place" under "Empties come
//     from", unless the station is fed directly;
//   - the Edge SKIPS a loader it cannot project and says so in journald alone:
//     the missing-member refusals are the red slots, the malformed-member ones
//     a red tag in the header (configGapHtml).
//
// Scar: Springfield ran a dedicated loader with a blank inbound_source and the
// replenishment chain was mute with nothing on any screen to say so; it lost
// 70 minutes to a shared_window unloader with windows and no payload, which
// the Edge skipped.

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

// --- harness -------------------------------------------------------------
function makeEl(id, tag) {
    const classes = new Set();
    const attrs = {};
    return {
        id: id,
        tagName: (tag || 'input').toUpperCase(),
        value: '',
        checked: false,
        disabled: false,
        textContent: '',
        innerHTML: '',
        style: {},
        dataset: {},
        classList: {
            add(c) { classes.add(c); },
            remove(c) { classes.delete(c); },
            contains(c) { return classes.has(c); },
            toggle(c, on) { if (on) classes.add(c); else classes.delete(c); },
        },
        setAttribute(k, v) { attrs[k] = String(v); },
        getAttribute(k) { return k in attrs ? attrs[k] : null; },
        addEventListener() {},
        focus() {},
    };
}

function shown(el) { return !el.classList.contains('is-hidden'); }

// load builds a fresh module instance. opts.auth renders the signed-in page.
// Every apiPost is recorded in order on h.posts, and resolves {} unless
// opts.post says otherwise. Every apiGet url is recorded on h.gets; opts.edges
// answers GET /api/edges.
function load(opts) {
    opts = opts || {};
    const ids = [
        'loader-modal', 'loader-name', 'loader-submit-btn',
        'loader-role-produce', 'loader-role-consume',
        'loader-stages-row', 'loader-stages-single', 'loader-stages-two',
        'loader-name-error', 'loader-role-error', 'loader-stages-error', 'loader-form-error',
        'loader-mix-add-type', 'loader-mix-add-want',
    ];
    const els = {};
    ids.forEach(function (id) { els[id] = makeEl(id); });
    if (opts.auth) {
        els['page-data'] = makeEl('page-data', 'div');
        els['page-data'].dataset.authenticated = 'true';
    }
    const listeners = [];
    const posts = [];
    const gets = [];
    const toasts = [];
    const confirms = [];
    // The open layer entries, innermost last (shared/layer.js's stack).
    const layer = [];
    const closeEntry = function (id, why) {
        const e = els[id]; if (e) e.classList.remove('active');
        const i = layer.findIndex(function (x) { return x.id === id; });
        if (i < 0) return;
        const entry = layer.splice(i, 1)[0];
        if (entry.onClose) entry.onClose(why);
    };
    // The page builds markup with shared/dom.js's h``; this is the
    // same helper with the same escape, quotes included.
    const esc = function (v) { return String(v).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;').replace(/'/g, '&#39;'); };
    const h = function (strings) {
        let out = strings[0];
        for (let i = 1; i < arguments.length; i++) {
            const v = arguments[i];
            if (Array.isArray(v)) out += v.join('');
            else if (v === null || v === undefined || v === false) { /* skipped */ }
            else if (typeof v === 'object' && v.__html === true) out += v.value;
            else out += esc(v);
            out += strings[i];
        }
        return out;
    };
    const ctxObj = {
        console: console,
        Promise: Promise,
        // readyState is deliberately NOT 'complete': the module's tail would
        // call init() → refresh() → apiGet and hit the network.
        document: {
            readyState: 'loading',
            getElementById(id) { return els[id] || null; },
            querySelectorAll() { return []; },
            querySelector() { return null; },
            addEventListener(type, fn, capture) { listeners.push({ type: type, fn: fn, capture: !!capture }); },
            createElement(tag) { return makeEl('', tag); },
        },
        window: { innerHeight: 900, scrollBy() {} },
        setInterval() { return 0; },
        clearInterval() {},
        setTimeout() { return 0; },
        // Injected in place of the stripped ES import.
        apiGet(url) {
            gets.push(url);
            if (url === '/api/edges' && opts.edges) return Promise.resolve(opts.edges());
            return Promise.resolve(url === '/api/loader/list' && opts.list ? { loaders: opts.list() } : {});
        },
        apiPost(url, body) { posts.push({ url: url, body: body }); return Promise.resolve(opts.post ? opts.post(url, body) : {}); },
        delegateActions() {},
        h: h,
        // The layer's modal verbs, as far as this page reads them: the card is
        // shown by its .active class, an open card is an entry, and a close of
        // an open entry (hideModal, or the layer's Escape below) calls its
        // onClose.
        showModal(id, o) {
            const e = els[id]; if (e) e.classList.add('active');
            if (!layer.some(function (x) { return x.id === id; })) layer.push({ id: id, onClose: o && o.onClose });
        },
        hideModal(id) { closeEntry(id, 'close'); },
        layerDepth() { return layer.length; },
        // app.js's setText: an absent value is the no-data dash.
        setText(id, v) { const e = els[id]; if (e) e.textContent = (v === null || v === undefined) ? '—' : v; },
        toast(msg, level) { toasts.push({ msg: msg, level: level }); },
        uiConfirm(msg) { confirms.push(msg); return Promise.resolve(opts.confirm === undefined ? true : opts.confirm); },
    };
    vm.createContext(ctxObj);
    // The shared node and part adapters, as served, in their own scope (the
    // page reads nodeWhy, partSource and partChoices).
    const shared = (f) => fs.readFileSync(path.join(SRC_DIR, '..', '..', '..', '..', 'shared', f), 'utf8')
        .replace(/^import[^;]+;\s*/mg, '').replace(/^export /mg, '');
    Object.assign(ctxObj, vm.runInContext('(function () {\n' + shared('node-picker.js') + '\n' + shared('part-picker.js') +
        '\nreturn { nodeWhy, partSource, partChoices };\n})()', ctxObj));
    const src = fs.readFileSync(path.join(SRC_DIR, 'loaders.js'), 'utf8')
        .replace(/^import[^;]+;\s*/mg, '');   // drop the ES imports; deps injected above
    vm.runInContext(src, ctxObj);
    return {
        ctx: ctxObj, els: els, posts: posts, gets: gets, listeners: listeners, toasts: toasts, confirms: confirms, layer: layer,
        // layerEscape is the layer's Escape on an untouched entry: the
        // innermost closes, and its onClose runs.
        layerEscape() { if (layer.length) closeEntry(layer[layer.length - 1].id, 'escape'); },
        set(expr) { vm.runInContext(expr, ctxObj); },
        get(expr) { return vm.runInContext(expr, ctxObj); },
    };
}

function tick() { return new Promise(function (r) { setImmediate(r); }); }
async function settle() { for (let i = 0; i < 10; i++) await tick(); }

const nodesHtml = fs.readFileSync(path.join(SRC_DIR, '..', '..', 'templates', 'nodes.html'), 'utf8');
const binsHtml = fs.readFileSync(path.join(SRC_DIR, '..', '..', 'templates', 'bins.html'), 'utf8');
const smktSrc = fs.readFileSync(path.join(SRC_DIR, 'nodes-supermarket.js'), 'utf8');

// loaderModalMarkup is #loader-modal as nodes.html writes it, through the
// </div> that closes it (its divs counted), whatever follows it on the page.
function loaderModalMarkup() {
    const a = nodesHtml.indexOf('<div id="loader-modal"');
    const re = /<div\b|<\/div>/g;
    re.lastIndex = a;
    let depth = 0;
    let m;
    while ((m = re.exec(nodesHtml))) {
        depth += m[0] === '</div>' ? -1 : 1;
        if (depth === 0) return nodesHtml.slice(a, re.lastIndex);
    }
    return nodesHtml.slice(a);
}

// Fixtures. Plain synthetic names; no plant data.
function unloader(over) {
    return Object.assign({
        id: 20, name: 'UNL-A', role: 'consume', layout: 'shared_window', replenishment: 'operator',
        inbound_source: '', outbound_dest: '', funnel_windows: false, fed_directly: false,
    }, over || {});
}
function loader(over) {
    return Object.assign({
        id: 21, name: 'LDR-A', role: 'produce', layout: 'shared_window', replenishment: 'threshold',
        inbound_source: '', outbound_dest: '', funnel_windows: false, fed_directly: false,
    }, over || {});
}
function pair(over1, over2) {
    const one = { loader: unloader(Object.assign({ id: 7, name: 'PAIR-A · stage 1', second_stage_loader_id: 8 }, over1 || {})),
        homes: [], payloads: [] };
    const two = { loader: unloader(Object.assign({ id: 8, name: 'PAIR-A · stage 2' }, over2 || {})),
        homes: [], payloads: [] };
    return [one, two];
}
function labels(group) {
    return group.slots.filter(function (s) { return s.label; }).map(function (s) { return s.label; });
}

(async function main() {

// --- frame 1: the create card --------------------------------------------

console.log('create card — three questions and nothing else');

(function cardMarkup() {
    const m = loaderModalMarkup();
    check('card: titled "New station", opened from "+ Station"',
        m.indexOf('>New station<') >= 0 && nodesHtml.indexOf('>+ Station</button>') >= 0);
    check('card: no data-backdrop-close (a data-input modal closes by button or Esc)',
        m.indexOf('data-backdrop-close') < 0);
    check('card: modal-body and modal-footer', m.indexOf('class="modal-body"') >= 0 && m.indexOf('class="modal-footer"') >= 0);
    check('card: × and Cancel both close it',
        (m.match(/data-action="closeLoaderModal"/g) || []).length === 2);
    check('card: a .form-error slot under each question',
        ['loader-name', 'loader-role', 'loader-stages'].every(function (f) {
            return m.indexOf('class="form-error" id="' + f + '-error" data-error-for="' + f + '"') >= 0;
        }));
    ['Name', 'What does it do?', 'Fills bins', 'Empties bins', 'How does the full bin come off?',
        'One station', 'The operator removes the bin and adds a bin.',
        'Two stations', 'The first takes the full bin off the cart. The second puts an empty bin on.', 'Create',
    ].forEach(function (w) { check('card words: "' + w + '"', m.indexOf(w) >= 0); });
    // A general name: one that is no press's.
    check('card: the name box suggests a line, not a press',
        m.indexOf('placeholder="e.g. LINE6-UNLOAD"') >= 0 && !/placeholder="[^"]*press/i.test(m));
    check('card: gone — layout, supply, carrier, destinations, bare type, checkboxes',
        ['loader-kind', 'loader-replenishment', 'loader-carrier-type', 'loader-stage1-sends',
            'loader-stage2-sends', 'loader-inbound', 'loader-outbound', 'loader-bare-type',
            'type="checkbox"', 'Leaves carriers bare as'].every(function (x) { return m.indexOf(x) < 0; }));
    check('card: the node datalists are gone from the page',
        nodesHtml.indexOf('loader-nodes-dl') < 0 && nodesHtml.indexOf('<datalist') < 0);
})();

(function cardShape() {
    const h = load();
    const shape = h.ctx.formShape;
    const card = function (over) { return Object.assign(h.ctx.blankForm(), over || {}); };
    check('stages: not asked before a role is picked', shape(card()).stages === false);
    check('stages: asked of an unloader', shape(card({ role: 'consume' })).stages === true);
    check('stages: never asked of a loader', shape(card({ role: 'produce' })).stages === false);
    const s = shape(card({ role: 'consume' }));
    check('card: no Settings row appears on the create card',
        ['partials', 'autoPush', 'fedDirectly', 'supply', 'dedicated', 'funnel', 'mix', 'windows', 'remove']
            .every(function (k) { return s[k] === false; }));
    check('a loader is never two stations, whatever was picked first',
        h.ctx.normalizeForm(card({ role: 'produce', stages: 'two' })).stages === '');
})();

(function cardValidation() {
    const h = load();
    const v = function (over) { return h.ctx.validateForm(Object.assign(h.ctx.blankForm(), over)); };
    const fields = function (r) { return r.errors.map(function (e) { return e.field; }).join(','); };
    check('validate: name, role required', fields(v({})) === 'loader-name,loader-role');
    check('validate: an unloader must say how the bin comes off',
        fields(v({ name: 'U', role: 'consume' })) === 'loader-stages');
    check('validate: a loader needs only name and role', v({ name: 'L', role: 'produce' }).ok);
    check('validate: an unloader with an answer is ok',
        v({ name: 'U', role: 'consume', stages: 'single' }).ok && v({ name: 'U', role: 'consume', stages: 'two' }).ok);
})();

(function cardRequests() {
    const h = load();
    const req = function (over) { return h.ctx.createRequest(Object.assign(h.ctx.blankForm(), over)); };
    const l = req({ name: 'L', role: 'produce' });
    check('create loader: /api/loader/create, role produce, no unloader switches',
        l.url === '/api/loader/create' && l.body.role === 'produce' && l.body.name === 'L' &&
        !('auto_push' in l.body) && !('accept_partials' in l.body));
    const u = req({ name: 'U', role: 'consume', stages: 'single' });
    check('create one-station unloader: auto pull defaults on',
        u.url === '/api/loader/create' && u.body.role === 'consume' && u.body.auto_push === true);
    const t = req({ name: 'P', role: 'consume', stages: 'two' });
    check('create two stations: the new body — name, accept_partials, auto_push; nothing else',
        t.url === '/api/loader/create-two-stage' &&
        JSON.stringify(Object.keys(t.body).sort()) === JSON.stringify(['accept_partials', 'auto_push', 'name']) &&
        t.body.auto_push === true && t.body.accept_partials === false);
})();

await (async function cardThroughTheDom() {
    const h = load();
    h.ctx.openLoaderModal();
    check('open: the card is active, nothing picked',
        h.els['loader-modal'].classList.contains('active') &&
        h.els['loader-role-produce'].getAttribute('aria-pressed') === 'false' &&
        !shown(h.els['loader-stages-row']));
    h.ctx.pickStationRole('consume');
    check('Empties bins: pressed, and the second question appears',
        h.els['loader-role-consume'].classList.contains('is-selected') &&
        h.els['loader-role-consume'].getAttribute('aria-pressed') === 'true' &&
        shown(h.els['loader-stages-row']));
    h.ctx.pickStationStages('two');
    check('Two stations: pressed', h.els['loader-stages-two'].classList.contains('is-selected'));
    h.ctx.pickStationRole('produce');
    check('back to Fills bins: the second question goes, and its answer with it',
        !shown(h.els['loader-stages-row']) && !h.els['loader-stages-two'].classList.contains('is-selected'));

    // Submitting a blank card shows each error under its own question.
    const h2 = load();
    h2.ctx.openLoaderModal();
    await h2.ctx.submitLoader();
    check('submit blank: errors land in their slots, nothing is posted',
        h2.els['loader-name-error'].textContent === 'Name is required' &&
        h2.els['loader-role-error'].textContent === 'Pick what it does' &&
        h2.els['loader-name'].classList.contains('form-input--error') && h2.posts.length === 0);

    // A good card posts once and closes.
    const h3 = load({ post: function () { return { id: 31 }; } });
    h3.ctx.openLoaderModal();
    h3.els['loader-name'].value = 'P';
    h3.ctx.pickStationRole('consume');
    h3.ctx.pickStationStages('two');
    await h3.ctx.submitLoader();
    check('submit two stations: one POST to create-two-stage, card closed',
        h3.posts.length === 1 && h3.posts[0].url === '/api/loader/create-two-stage' &&
        !h3.els['loader-modal'].classList.contains('active'));
    check('submit: the new station’s windows are armed for the next tap',
        h3.get('armed && armed.loaderID') === 31 && h3.get('armed && armed.slot') === 'windows');

    // A server refusal shows in the card's own error slot and keeps it open.
    const h4 = load({ post: function () { return { error: 'name taken' }; } });
    h4.ctx.openLoaderModal();
    h4.els['loader-name'].value = 'L';
    h4.ctx.pickStationRole('produce');
    await h4.ctx.submitLoader();
    check('submit refused: the reason in the card, card still open',
        h4.els['loader-form-error'].textContent === 'name taken' && h4.els['loader-modal'].classList.contains('active'));

    // Escape is the layer's while the card is open: the page's own keydown
    // leaves it, and the layer's close runs the card's onClose, which clears it.
    const h5 = load();
    h5.ctx.openLoaderModal();
    h5.els['loader-name'].value = 'X';
    h5.ctx.pickStationRole('consume');
    const esc = h5.listeners.filter(function (l) { return l.type === 'keydown'; });
    esc.forEach(function (l) { l.fn({ key: 'Escape' }); });
    check('Escape with the card open: the page\'s own keydown leaves it to the layer',
        esc.length >= 1 && h5.els['loader-modal'].classList.contains('active') && h5.layer.length === 1);
    h5.layerEscape();
    check('the layer\'s Escape: the card closes and its onClose clears what was in it',
        !h5.els['loader-modal'].classList.contains('active') &&
        h5.els['loader-name'].value === '' && !h5.els['loader-role-consume'].classList.contains('is-selected'));

    // With the layer empty, the page's Escape stops adding (h3 armed the new
    // station's windows when its card closed).
    h3.listeners.filter(function (l) { return l.type === 'keydown'; }).forEach(function (l) { l.fn({ key: 'Escape' }); });
    check('Escape with nothing open: stops adding', h3.get('armed') === null);
})();

// --- frame 2: the box ----------------------------------------------------

console.log('the box — slots in plant words, red until filled');

(function singleStationSlots() {
    const h = load();
    const u = h.ctx.stationSlots({ loader: unloader(), homes: [], payloads: [] }, null);
    check('one-station unloader: Windows · Fulls come from · Empties go to · Parts it drains',
        JSON.stringify(labels(u[0])) === JSON.stringify(['Windows', 'Fulls come from', 'Empties go to', 'Parts it drains']));
    const l = h.ctx.stationSlots({ loader: loader(), homes: [], payloads: [] }, null);
    check('loader: Windows · Empties come from · Fulls go to · Parts it fills',
        JSON.stringify(labels(l[0])) === JSON.stringify(['Windows', 'Empties come from', 'Fulls go to', 'Parts it fills']));
    const d = h.ctx.stationSlots({ loader: loader({ layout: 'dedicated_positions' }), homes: [], payloads: [] }, null);
    check('one spot per part: no shared part set — each position picks its own',
        labels(d[0]).indexOf('Parts it fills') < 0);
})();

(function pairSlots() {
    const h = load();
    const p = pair();
    const g = h.ctx.stationSlots(p[0], p[1]);
    check('stage 1: Windows · Fulls come from · Parts it drains · Carts go on to (shown, not asked)',
        JSON.stringify(labels(g[0])) === JSON.stringify(['Windows', 'Fulls come from', 'Parts it drains', 'Carts go on to']) &&
        g[0].slots[3].readonly === true && g[0].slots[3].required === false);
    check('stage 2: Windows · Carts with an empty bin go to · the wait checkbox, unticked',
        JSON.stringify(labels(g[1])) === JSON.stringify(['Windows', 'Carts with an empty bin go to']) &&
        g[1].slots[2].key === 'waitCheck' && g[1].slots[2].checked === false);
    const pw = pair({ outbound_dest: 'WAIT-G' }, { inbound_source: 'WAIT-G' });
    const gw = h.ctx.stationSlots(pw[0], pw[1]);
    check('pull mode: the box is ticked and says where carts wait; stage 1 shows no second answer',
        gw[1].slots[2].checked === true && labels(gw[1]).indexOf('Carts wait at') === 2 &&
        gw[1].slots[3].value === 'WAIT-G' && labels(gw[0]).indexOf('Carts go on to') < 0);
    // Ticked before a group is named: the slot opens, red, and nothing is saved.
    h.set('waitOpen[7] = true');
    const go = h.ctx.stationSlots(p[0], p[1]);
    check('ticked, no group yet: "Carts wait at" appears empty and required',
        go[1].slots[3] && go[1].slots[3].label === 'Carts wait at' && go[1].slots[3].empty && go[1].slots[3].required);
    check('stage 2 is not asked for parts — it is fed carts, not fulls',
        labels(g[1]).indexOf('Parts it drains') < 0);
})();

(function needsAndHeader() {
    const h = load();
    const fresh = h.ctx.stationSlots({ loader: unloader(), homes: [], payloads: [] }, null);
    check('a new one-station unloader needs 4: windows, where fulls come from, where empties go, a part',
        h.ctx.countNeeds(fresh) === 4);
    check('header: "Not running yet — 4 slots need a place"',
        h.ctx.statusText(4) === 'Not running yet — 4 slots need a place');
    check('header: singular for one', h.ctx.statusText(1) === 'Not running yet — 1 slot needs a place');
    check('header: nothing when nothing is missing', h.ctx.statusText(0) === '');
    const done = h.ctx.stationSlots({ loader: unloader({ inbound_source: 'IN-G', outbound_dest: 'OUT-G' }),
        homes: [{ position_node_id: 1 }], payloads: [{ payload_code: 'P1' }] }, null);
    check('a complete station needs nothing', h.ctx.countNeeds(done) === 0);
    const fed = h.ctx.stationSlots({ loader: unloader({ fed_directly: true, outbound_dest: 'OUT-G' }),
        homes: [{ position_node_id: 1 }], payloads: [{ payload_code: 'P1' }] }, null);
    check('fed directly from process: the source is not asked for', h.ctx.countNeeds(fed) === 0 && fed[0].slots[1].fed === true);
    const blank = h.ctx.stationSlots({ loader: unloader({ fed_directly: undefined, outbound_dest: 'OUT-G' }),
        homes: [{ position_node_id: 1 }], payloads: [{ payload_code: 'P1' }] }, null);
    check('a blank source is NOT "fed directly": only the field says so',
        h.ctx.countNeeds(blank) === 1 && blank[0].slots[1].empty && blank[0].slots[1].required && !blank[0].slots[1].fed);
    const p = pair();
    check('a new pair needs 5: two sets of windows, fulls source, a part, where carts go',
        h.ctx.countNeeds(h.ctx.stationSlots(p[0], p[1])) === 5);
})();

(function boxHtml() {
    const h = load({ auth: true });
    const html = h.ctx.gridHtml([{ loader: unloader(), homes: [], payloads: [] }]);
    check('box: header counts what is missing', html.indexOf('Not running yet — 4 slots need a place') >= 0);
    check('box: an empty required slot is red and says what it needs',
        html.indexOf('is-needed') >= 0 && html.indexOf('Needs a place') >= 0 &&
        html.indexOf('Needs a window') >= 0 && html.indexOf('Needs a part') >= 0 &&
        html.indexOf('tap, then tap a group or node') >= 0);
    check('box: each slot is a tap target (armSlot)', (html.match(/data-action="armSlot"/g) || []).length === 3);
    check('box: one Settings link', (html.match(/data-action="toggleStationSettings"/g) || []).length === 1 &&
        html.indexOf('>Settings<') >= 0);
    check('box: says what the station is', html.indexOf('Empties bins · one station') >= 0);
    const filled = h.ctx.gridHtml([{ loader: unloader({ inbound_source: 'IN-G', outbound_dest: 'OUT-G' }),
        homes: [{ position_node_id: 1 }], payloads: [{ payload_code: 'P1' }] }]);
    check('box: a filled place names it and can be cleared',
        filled.indexOf('IN-G') >= 0 && filled.indexOf('data-action="clearSlot"') >= 0 && filled.indexOf('Not running yet') < 0);
    const ro = load().ctx.gridHtml([{ loader: unloader(), homes: [], payloads: [] }]);
    check('box, signed out: still says what is missing, offers nothing to tap',
        ro.indexOf('Needs a place') >= 0 && ro.indexOf('data-action=') < 0);
})();

(function pairRendersAsOne() {
    const h = load({ auth: true });
    const p = pair();
    p[0].loader.bare_bin_type_code = 'CART-BARE';
    const html = h.ctx.gridHtml(p);
    check('pair: one station under its own name',
        (html.match(/class="loader-station loader-pair"/g) || []).length === 1 && html.indexOf('>PAIR-A<') >= 0);
    check('pair: stage 2 drawn inside the pair, not again on its own',
        (html.match(/class="loader-station[ "]/g) || []).length === 1);
    check('pair: each stage says what it does',
        html.indexOf('Stage 1 · takes the full bin off') >= 0 && html.indexOf('Stage 2 · puts an empty bin on') >= 0);
    check('pair: "Empties bins · two stations"', html.indexOf('Empties bins · two stations') >= 0);
    check('pair: no bin-type code and no "bare" anywhere on the box',
        html.indexOf('-BARE') < 0 && html.toLowerCase().indexOf('bare') < 0);
    check('pair: the wait checkbox, in plant words',
        html.indexOf('Carts wait in a group between the stations') >= 0 &&
        html.indexOf('data-action-change="toggleWaitGroup" data-loader-id="7"') >= 0);
    check('pair: stage 2 naming no payload is not flagged — the Edge allows it of an unloader',
        html.indexOf('no payloads') < 0);
})();

(function armedRendering() {
    const h = load({ auth: true });
    h.set('armed = {loaderID: 20, slot: "windows"}');
    const html = h.ctx.gridHtml([{ loader: unloader(), homes: [], payloads: [] }]);
    check('armed: the slot is marked and its button says to tap a node',
        html.indexOf('loader-slot-windows is-needed is-armed') >= 0 && html.indexOf('+ add — tap a node below') >= 0);
    h.set('loaderData = [{loader: ' + JSON.stringify(unloader()) + ', homes: [], payloads: []}]');
    check('armed: the bar says what is being added and how',
        h.ctx.assignBarHtml().indexOf('Adding a window — tap a node. Greyed nodes can’t go here.') >= 0 &&
        h.ctx.assignBarHtml().indexOf('data-action-input="filterAssign"') >= 0 &&
        h.ctx.assignBarHtml().indexOf('Esc stops adding') >= 0);
    h.set('armed = null');
    check('disarmed: no bar', h.ctx.assignBarHtml() === '');
    const esc = h.listeners.filter(function (l) { return l.type === 'keydown'; });
    h.set('armed = {loaderID: 20, slot: "windows"}');
    esc.forEach(function (l) { l.fn({ key: 'Escape' }); });
    check('Esc disarms', h.get('armed') === null);
    check('tap interception runs in the capture phase, ahead of the tile’s own action',
        h.listeners.some(function (l) { return l.type === 'click' && l.capture; }));
})();

console.log('tap-to-assign — what the grid dims, and why');

(function assignReasons() {
    const h = load();
    const p = pair();
    const other = { loader: unloader({ id: 40, name: 'PRESS4-UNLOAD' }), homes: [{ position_node_id: 140 }], payloads: [] };
    p[1].homes = [{ position_node_id: 41 }];
    h.set('loaderData = ' + JSON.stringify([p[0], p[1], other]));
    const a2 = { loaderID: 8, slot: 'windows' };
    const ctx2 = h.ctx.armContext(a2);
    const r = function (t) { return h.ctx.assignReason(a2, t, ctx2); };
    check('stage 2, direct mode', ctx2.stage === 2 && ctx2.direct === true);
    check('window slot: a group is not a window, and says so',
        r({ id: 90, name: 'G', group: true, synthetic: true }).note === 'a group can’t be a window');
    check('window slot: another station’s window says whose',
        r({ id: 140, name: 'SMN_040' }).note === 'window of PRESS4-UNLOAD' && !r({ id: 140 }).ok);
    check('window slot: its own window is marked as already there',
        r({ id: 41, name: 'SMN_041' }).current === true && r({ id: 41 }).note === 'already Stage 2');
    check('window slot, stage 2 direct: a node in a group says which',
        r({ id: 38, name: 'SMN_038', parentName: 'AMR Supermarket' }).note === 'in AMR Supermarket');
    check('window slot, stage 2: a node with a bin on it', r({ id: 44, name: 'SMN_044', hasBin: true }).note === 'has a bin on it');
    check('window slot: a free node lights up', r({ id: 42, name: 'SMN_042' }).ok && r({ id: 42 }).note === 'tap to add');
    const a1 = { loaderID: 7, slot: 'windows' };
    check('window slot, stage 1: being in a group does not stop it',
        h.ctx.assignReason(a1, { id: 38, name: 'SMN_038', parentName: 'AMR Supermarket' }, h.ctx.armContext(a1)).ok);

    const ao = { loaderID: 8, slot: 'outbound' };
    const cto = h.ctx.armContext(ao);
    const ro = function (t) { return h.ctx.assignReason(ao, t, cto); };
    check('place slot: a group lights up', ro({ id: 90, name: 'EMPTIES', group: true, synthetic: true, typeCode: 'NGRP' }).ok);
    check('place slot: a plain node is a place too', ro({ id: 42, name: 'SMN_042' }).ok);
    check('place slot: a lane is not', ro({ id: 91, name: 'LANE-1', synthetic: true, typeCode: 'LANE' }).note === 'a lane');
    check('place slot: the station’s own window is not a place to send to',
        ro({ id: 41, name: 'SMN_041' }).note === 'window of PAIR-A');

    const pw = pair({ outbound_dest: 'WAIT-G' }, { inbound_source: 'WAIT-G' });
    h.set('loaderData = ' + JSON.stringify(pw));
    const aw = { loaderID: 8, slot: 'wait' };
    const ctw = h.ctx.armContext(aw);
    check('pull mode: not direct, and the current group is marked',
        ctw.direct === false && h.ctx.assignReason(aw, { id: 90, name: 'WAIT-G', group: true }, ctw).current === true);
})();

console.log('filling a slot — the API calls, in order');

(function updateBodies() {
    const h = load();
    const s1 = unloader({ id: 7, name: 'PAIR-A · stage 1', second_stage_loader_id: 8, outbound_dest: 'DERIVED', funnel_windows: true });
    const s2 = unloader({ id: 8, name: 'PAIR-A · stage 2', outbound_dest: 'EMPTIES' });
    const w = h.ctx.waitGroupUpdates(s1, s2, 'WAIT-G');
    check('wait group: stage 2 first (pull from it), then stage 1 (send to it)',
        w.length === 2 && w[0].id === 8 && w[0].inbound_source === 'WAIT-G' && w[1].id === 7 && w[1].outbound_dest === 'WAIT-G');
    check('wait group: nothing else moves', w[0].outbound_dest === 'EMPTIES' && w[1].funnel_windows === true &&
        w[1].name === 'PAIR-A · stage 1');
    const c = h.ctx.waitGroupUpdates(s1, s2, '');
    check('unticking: both sides cleared, stage 2 first, so Core derives stage 1 again',
        c[0].id === 8 && c[0].inbound_source === '' && c[1].id === 7 && c[1].outbound_dest === '');
    const i = h.ctx.placeUpdate(unloader({ fed_directly: true }), 'inbound', 'IN-G');
    check('naming a source answers "fed directly" too', i.inbound_source === 'IN-G' && i.fed_directly === false);
})();

await (async function assignThroughTheApi() {
    const h = load({ auth: true });
    const p = pair();
    h.set('loaderData = ' + JSON.stringify(p));
    h.set('armed = {loaderID: 8, slot: "wait"}');
    h.ctx.assignToArmed({ id: 90, name: 'WAIT-G', group: true });
    await settle();
    check('tap a group for "Carts wait at": two updates, stage 2 then stage 1, then disarmed',
        h.posts.length === 2 && h.posts[0].url === '/api/loader/update' && h.posts[0].body.id === 8 &&
        h.posts[0].body.inbound_source === 'WAIT-G' && h.posts[1].body.id === 7 &&
        h.posts[1].body.outbound_dest === 'WAIT-G' && h.get('armed') === null);

    const one = [{ loader: unloader(), homes: [{ position_node_id: 5, sort_order: 0 }], payloads: [] }];
    const h2 = load({ auth: true, list: function () { return one; } });
    h2.set('loaderData = ' + JSON.stringify(one));
    h2.set('armed = {loaderID: 20, slot: "windows"}');
    h2.ctx.assignToArmed({ id: 6, name: 'N6' });
    await settle();
    check('tap a node for Windows: set-home then reorder with it last — the drop’s own calls',
        h2.posts.length === 2 && h2.posts[0].url === '/api/loader/set-home' && h2.posts[0].body.position_node_id === 6 &&
        h2.posts[1].url === '/api/loader/reorder-homes' && JSON.stringify(h2.posts[1].body.ordered_ids) === '[5,6]');
    check('tap a node for Windows: stays armed for the next one', h2.get('armed && armed.slot') === 'windows');

    // Drag: a group header dropped on a place slot.
    const lone = [{ loader: unloader(), homes: [], payloads: [] }];
    const h3 = load({ auth: true, list: function () { return lone; } });
    h3.set('loaderData = ' + JSON.stringify(lone));
    h3.set('nodesByName = {"EMPTIES": 90}; nodeInfo = {90: {id: 90, name: "EMPTIES", synthetic: true, typeCode: "NGRP"}}');
    const slotEl = makeEl('', 'div');
    slotEl.dataset.loaderId = '20';
    slotEl.dataset.slot = 'outbound';
    const dt = function (m) {
        return { types: Object.keys(m), getData(k) { return m[k] || ''; }, dropEffect: '' };
    };
    const ev = function (m) { return { preventDefault() {}, stopPropagation() {}, dataTransfer: dt(m), target: slotEl }; };
    h3.ctx.onPlaceDrop.call(slotEl, ev({ 'application/x-node-group': 'EMPTIES' }));
    await settle();
    check('drag a group onto "Empties go to": one update naming it',
        h3.posts.length === 1 && h3.posts[0].body.outbound_dest === 'EMPTIES');
    const boxEl = makeEl('', 'div');
    boxEl.dataset.loaderId = '20';
    boxEl.querySelectorAll = function () { return []; };
    h3.ctx.onBoxDrop.call(boxEl, ev({ 'application/x-node-group': 'EMPTIES' }));
    await settle();
    check('drag a group onto a Windows box: refused with "a group can’t be a window", nothing posted',
        h3.posts.length === 1 && h3.toasts.some(function (t) { return t.msg === 'a group can’t be a window'; }));
    const srcEl = makeEl('', 'div');
    srcEl.dataset.loaderId = '20';
    srcEl.dataset.slot = 'inbound';
    h3.ctx.onPlaceDrop.call(srcEl, ev({ 'application/x-node-group': 'EMPTIES' }));
    await settle();
    check('drag a group onto "Fulls come from": one update setting inbound_source',
        h3.posts.length === 2 && h3.posts[1].url === '/api/loader/update' &&
        h3.posts[1].body.inbound_source === 'EMPTIES' && h3.posts[1].body.fed_directly === false);
})();

(function supermarketIgnoresGroupDrags() {
    const body = function (fn) {
        const i = smktSrc.indexOf('function ' + fn + '(');
        return smktSrc.slice(i, smktSrc.indexOf('\n}\n', i));
    };
    check('group headers are a drag source', smktSrc.indexOf("addEventListener('dragstart', onGroupDragStart)") >= 0);
    check('a group drag carries only application/x-node-group, never text/plain',
        body('onGroupDragStart').indexOf("'application/x-node-group'") >= 0 && body('onGroupDragStart').indexOf('text/plain') < 0);
    check('onDropGrid ignores a group drag', body('onDropGrid').indexOf('isGroupDrag(e)') >= 0);
    check('the lane slots ignore a group drag', body('onDrop').indexOf('isGroupDrag(e)') >= 0);
    // Lanes in natural name order. They were collected in node-id order, so a
    // lane added later sat wherever its id fell.
    const byLaneName = vm.runInNewContext('(' + body('byLaneName') + '\n})');
    const tile = function (name) { return { dataset: { name: name } }; };
    const ordered = ['Lane_15', 'Lane_02', 'Lane_16', 'Lane_01', 'Lane_10', 'Lane_9', 'Lane_03'].map(tile)
        .sort(byLaneName).map(function (t) { return t.dataset.name; }).join(',');
    check('lanes sort in natural name order', ordered === 'Lane_01,Lane_02,Lane_03,Lane_9,Lane_10,Lane_15,Lane_16', ordered);
    check('the card sorts the lanes it draws from the tiles', body('modelFromTiles').indexOf('lanes.sort(byLaneName)') >= 0);
})();

// --- frame 3: Settings ----------------------------------------------------

console.log('settings — one link, saves as ticked, nothing else moves');

(function settingsShape() {
    const h = load();
    const shape = function (l) { return h.ctx.formShape(h.ctx.formStateFromLoader(l)); };
    const u = shape(unloader());
    check('unloader: partials, auto pull, fed directly', u.partials && u.autoPush && u.fedDirectly);
    check('unloader: no supply question', !u.supply);
    const l = shape(loader());
    check('loader: supply; no unloader switches', l.supply && !l.partials && !l.autoPush);
    check('fill one window at a time: offered to a shared-window station',
        shape(unloader()).funnel === true && shape(loader()).funnel === true);
    check('fill one window at a time: NOT offered where every spot is its own',
        shape(loader({ layout: 'dedicated_positions' })).funnel === false);
    check('mix and window capability: not for one spot per part',
        shape(loader({ layout: 'dedicated_positions' })).mix === false && shape(loader({ layout: 'dedicated_positions' })).windows === false);
    check('a pair has no layout to pick', shape(unloader({ second_stage_loader_id: 8 })).dedicated === false);
})();

(function settingsRoundTrip() {
    const h = load();
    const stored = unloader({ funnel_windows: true, inbound_source: 'IN-G', outbound_dest: 'OUT-G',
        replenishment: 'operator', name: 'PAIR-A · stage 1', second_stage_loader_id: 8 });
    const b = h.ctx.settingUpdate(stored, 'acceptPartials', true);
    check('funnel_windows round-trips unchanged when its row is not touched (true)', b.funnel_windows === true);
    check('funnel_windows round-trips unchanged when its row is not touched (false)',
        h.ctx.settingUpdate(unloader({ funnel_windows: false }), 'autoPush', true).funnel_windows === false);
    check('ticking a row changes that row only',
        b.accept_partials === true && b.inbound_source === 'IN-G' && b.outbound_dest === 'OUT-G' &&
        b.name === 'PAIR-A · stage 1' && b.layout === 'shared_window' && b.replenishment === 'operator');
    check('ticking "Fill one window at a time" writes it', h.ctx.settingUpdate(unloader(), 'funnel', true).funnel_windows === true);
    check('ticking "Fed directly" clears the source',
        h.ctx.settingUpdate(stored, 'fedDirectly', true).inbound_source === '' &&
        h.ctx.settingUpdate(stored, 'fedDirectly', true).fed_directly === true);
    check('"One spot per part" is the layout', h.ctx.settingUpdate(loader(), 'dedicated', true).layout === 'dedicated_positions');
    check('a loader never sends an unloader switch as true',
        h.ctx.settingUpdate(loader({ accept_partials: true, auto_push: true }), 'funnel', true).accept_partials === false);
    check('no bare type on the wire, ever', !('bare_bin_type_id' in b));
})();

await (async function settingsSaveThroughTheApi() {
    const h = load({ auth: true });
    h.set('loaderData = ' + JSON.stringify([{ loader: unloader({ funnel_windows: true }), homes: [], payloads: [] }]));
    const cb = makeEl('', 'input');
    cb.type = 'checkbox';
    cb.checked = true;
    cb.setAttribute('data-loader-id', '20');
    cb.setAttribute('data-field', 'acceptPartials');
    await h.ctx.saveStationSetting(cb);
    check('a ticked row saves at once: one update, funnel untouched',
        h.posts.length === 1 && h.posts[0].url === '/api/loader/update' &&
        h.posts[0].body.accept_partials === true && h.posts[0].body.funnel_windows === true);

    // A new station shows the red source slot; ticking "Fed directly by the
    // process" sends fed_directly:true, and the box then says so.
    const fresh = unloader({ fed_directly: false });
    const before = h.ctx.gridHtml([{ loader: fresh, homes: [], payloads: [] }]);
    check('a new station: the source slot is red', /loader-slot-inbound is-needed/.test(before) &&
        before.indexOf('Fed directly by the process') < 0);
    const h2 = load({ auth: true });
    h2.set('loaderData = ' + JSON.stringify([{ loader: fresh, homes: [], payloads: [] }]));
    const fed = makeEl('', 'input');
    fed.type = 'checkbox';
    fed.checked = true;
    fed.setAttribute('data-loader-id', '20');
    fed.setAttribute('data-field', 'fedDirectly');
    await h2.ctx.saveStationSetting(fed);
    check('ticking "Fed directly by the process" sends fed_directly:true and a blank source',
        h2.posts.length === 1 && h2.posts[0].body.fed_directly === true && h2.posts[0].body.inbound_source === '');
    const after = h2.ctx.gridHtml([{ loader: unloader({ fed_directly: true }), homes: [], payloads: [] }]);
    check('then the box shows "Fed directly by the process", not red',
        after.indexOf('Fed directly by the process') >= 0 && !/loader-slot-inbound is-needed/.test(after));
})();

(function pulledDirectly() {
    // "Pulled directly by the process": the outbound mirror of "fed directly",
    // on any station but a pair's stage 1. On a pair the row saves stage 2, and
    // the box's stage-2 outbound slot then says so instead of asking for a
    // place; a single station's row saves itself.
    const h = load({ auth: true });
    const [one, two] = pair();
    const html = h.ctx.settingsHtml(one, two);
    check('a pair offers "Pulled directly by the process", on stage 2',
        html.indexOf('Pulled directly by the process') >= 0 && html.indexOf('loader-set-8-pulledDirectly') >= 0);
    const single = h.ctx.settingsHtml({ loader: unloader(), homes: [], payloads: [] }, null);
    check('a single station offers it too, on itself',
        single.indexOf('Pulled directly by the process') >= 0 && single.indexOf('loader-set-20-pulledDirectly') >= 0);
    const b = h.ctx.settingUpdate(unloader({ id: 8, outbound_dest: 'EMPTIES' }), 'pulledDirectly', true);
    check('ticking it sends pulled_directly:true and a blank outbound', b.pulled_directly === true && b.outbound_dest === '');
    const named = h.ctx.placeUpdate(unloader({ id: 8, pulled_directly: true }), 'outbound', 'EMPTIES');
    check('naming where carts go answers "pulled directly" too',
        named.outbound_dest === 'EMPTIES' && named.pulled_directly === false);
    const [p1, p2] = pair({}, { pulled_directly: true });
    const groups = h.ctx.stationSlots(p1, p2);
    const out = groups[1].slots.filter(function (sl) { return sl.key === 'outbound'; })[0];
    check('the stage-2 outbound slot says "pulled directly" and is not red', out && out.pulled && !out.required);
    const grid = h.ctx.gridHtml([p1, p2]);
    check('the box shows "Pulled directly by the process"', grid.indexOf('Pulled directly by the process') >= 0);
})();

(function settingsHtml() {
    const h = load({ auth: true });
    h.set("binTypeCatalog = [{id: 1, code: 'CART', bare: false}, {id: 2, code: 'CART-BARE', bare: true}]");
    const u = { loader: unloader(), homes: [{ position_node_id: 5 }], payloads: [], window_bin_types: {} };
    h.set('loaderData = ' + JSON.stringify([u]));
    const html = h.ctx.settingsHtml(u, null);
    ['Accept partly used bins, not only full ones', 'Pull the next full automatically when a window frees',
        'Fed directly by the process', 'One spot per part (each window takes one part only)', 'Fill one window at a time',
        'Keep on hand', 'Delete station', 'Changes save as you tick them.',
    ].forEach(function (w) { check('settings words: "' + w + '"', html.indexOf(w) >= 0); });
    check('settings, unloader: no supply dropdown',
        html.indexOf('Order empties') < 0);
    check('settings: gone — "Leaves carriers bare as", the layout dropdown',
        html.indexOf('Leaves carriers bare as') < 0 && html.indexOf('Multi window') < 0 && html.indexOf('Single window') < 0);
    check('settings: every row saves as ticked, the Edge pick with them',
        (html.match(/data-action-change="saveStationSetting"/g) || []).length === 8);
    check('settings: the window-type picker never offers a bare type',
        html.indexOf('>CART<') >= 0 && html.indexOf('CART-BARE') < 0);
    check('binTypeOptions(set, false) leaves bare out', h.ctx.binTypeOptions([], false).indexOf('CART-BARE') < 0);
    const d = h.ctx.settingsHtml({ loader: loader({ layout: 'dedicated_positions' }), homes: [], payloads: [] }, null);
    check('settings, one spot per part: no "Fill one window at a time"', d.indexOf('Fill one window at a time') < 0);
    check('settings, loader: supply; the changeover checkbox is gone',
        d.indexOf('Order empties') >= 0 && d.indexOf('During a changeover') < 0);
    const p = pair();
    const ph = h.ctx.settingsHtml(p[0], p[1]);
    check('settings, pair: stage 1 rows; no layout row; windows of both stages',
        ph.indexOf('>Stage 1<') >= 0 && ph.indexOf('One spot per part') < 0 && ph.indexOf('Accept partly used bins') >= 0);
})();

// The board's two settings, apart from "Order empties", so an operator-ordered
// dedicated loader can hide an idle spot.
(function boardSettings() {
    const h = load({ auth: true });
    h.set("binTypeCatalog = []");
    const hide = 'Hide spots with nothing to do', all = 'Show every part this station takes';
    const ld = h.ctx.settingsHtml({ loader: loader({ replenishment: 'operator', layout: 'dedicated_positions' }), homes: [], payloads: [] }, null);
    check('settings, loader: a Board section with both rows', ld.indexOf('>Board<') >= 0 && ld.indexOf(hide) >= 0 && ld.indexOf(all) >= 0);
    const ud = h.ctx.settingsHtml({ loader: unloader({ layout: 'dedicated_positions' }), homes: [], payloads: [] }, null);
    check('settings, unloader with one spot per part: the board rows', ud.indexOf(hide) >= 0 && ud.indexOf(all) >= 0);
    const us = h.ctx.settingsHtml({ loader: unloader(), homes: [], payloads: [], window_bin_types: {} }, null);
    check('settings, unloader with shared windows: no board rows, its windows draw as slots', us.indexOf('>Board<') < 0 && us.indexOf(hide) < 0);
    const on = h.ctx.settingsHtml({ loader: loader({ board_hides_idle: true }), homes: [], payloads: [], window_bin_types: {} }, null);
    check('settings: a stored board_hides_idle draws ticked', /data-field="boardHidesIdle" checked/.test(on));

    const body = h.ctx.settingUpdate(loader({ replenishment: 'operator', board_shows_all_parts: true }), 'boardHidesIdle', true);
    check('ticking "Hide" sends board_hides_idle:true and leaves Order empties alone',
        body.board_hides_idle === true && body.replenishment === 'operator');
    check('the update carries the other board setting through', body.board_shows_all_parts === true);
    const off = h.ctx.settingUpdate(loader({ board_hides_idle: true }), 'name', 'LDR-B');
    check('a rename carries board_hides_idle through, not flattened', off.board_hides_idle === true && off.board_shows_all_parts === false);
})();

// Clear partials: on a dedicated station with a pinned home and a buffer spot
// only, on unless the row says no_clear_partials, with its one line saying what
// off means; switching it off sends no_clear_partials:true, and every other
// save carries the stored value through.
(function clearPartials() {
    const h = load({ auth: true });
    h.set("binTypeCatalog = []");
    const ded = function (over) { return loader(Object.assign({ replenishment: 'operator', layout: 'dedicated_positions' }, over || {})); };
    const home = { position_node_id: 1, payload_code: 'PART-A', home_kind: 'home' };
    const unpinned = { position_node_id: 2, payload_code: '', home_kind: 'home' };
    const buffer = { position_node_id: 3, payload_code: '', home_kind: 'buffer' };
    const draw = function (l, homes) { return h.ctx.settingsHtml({ loader: l, homes: homes, payloads: [] }, null); };
    const help = 'Off: the board never asks to pull a full so a buffer partial can go home.';
    const both = draw(ded(), [home, buffer]);
    check('clear partials: a dedicated station with a pinned home and a buffer spot has the switch, on',
        /data-field="clearPartials" checked/.test(both) && both.indexOf('> Clear partials</label>') >= 0);
    check('clear partials: one line under it says what off means',
        both.indexOf('<div class="form-hint">' + help + '</div>') > both.indexOf('data-field="clearPartials"'));
    check('clear partials: drawn off from a stored no_clear_partials',
        /data-field="clearPartials">/.test(draw(ded({ no_clear_partials: true }), [home, buffer])));
    check('clear partials: no buffer spot, no switch', draw(ded(), [home]).indexOf('data-field="clearPartials"') < 0);
    check('clear partials: a buffer and only an unpinned home, no switch',
        draw(ded(), [unpinned, buffer]).indexOf('data-field="clearPartials"') < 0);
    check('clear partials: a shared-window station, no switch',
        draw(loader(), [home, buffer]).indexOf('data-field="clearPartials"') < 0);
    check('clear partials: switched off, it stays drawn after the buffer goes, to be switched back on',
        /data-field="clearPartials">/.test(draw(ded({ no_clear_partials: true }), [home])));

    const offBody = h.ctx.settingUpdate(ded(), 'clearPartials', false);
    check('switching Clear partials off sends no_clear_partials:true and leaves the rest alone',
        offBody.no_clear_partials === true && offBody.replenishment === 'operator' && offBody.layout === 'dedicated_positions');
    check('switching it back on sends no_clear_partials:false',
        h.ctx.settingUpdate(ded({ no_clear_partials: true }), 'clearPartials', true).no_clear_partials === false);
    check('a rename carries no_clear_partials through, not flattened',
        h.ctx.settingUpdate(ded({ no_clear_partials: true }), 'name', 'LDR-B').no_clear_partials === true);
    check('a row that does not say keeps the clear on',
        h.ctx.settingUpdate(ded(), 'boardHidesIdle', true).no_clear_partials === false);
})();

// The Edge that works a station (v178). One pick in Settings' first section,
// right after the station name: the blank first, then every Edge Core knows
// (GET /api/edges, read signed in only), by its display name or its uid marked
// unclaimed; a stored uid Core no longer lists stays, selected. A change sends
// station_uid, every other save sends the stored uid back (a full-row
// write), and a pair's one pick saves both stages. Read-only, the card names
// the Edge in one line.
await (async function edgePick() {
    const edges = [
        { station_uid: 'stn-a', display_name: 'EDGE A', claimed_at: '2026-11-01T00:00:00Z' },
        { station_uid: 'stn-b', display_name: '', claimed_at: null },
    ];
    const h = load({ auth: true });
    h.set("binTypeCatalog = []");
    h.set('edgeChoices = ' + JSON.stringify(edges));
    const help = 'The Edge picked makes this station&#39;s operator screen and keeps its windows on it; every other Edge takes nothing of it.';
    const optionsOf = function (html) {
        const at = html.indexOf('data-field="edgeStationUID"');
        if (at < 0) return [];
        return html.slice(at, html.indexOf('</select>', at)).match(/<option[^>]*>[^<]*<\/option>/g) || [];
    };
    const draw = function (l) { return h.ctx.settingsHtml({ loader: l, homes: [], payloads: [], window_bin_types: {} }, null); };
    const picked = draw(loader({ station_uid: 'stn-a' }));
    check('edge pick: the blank first, then each Edge by its name, or its uid marked unclaimed',
        JSON.stringify(optionsOf(picked)) === JSON.stringify([
            '<option value="">No Edge picked</option>',
            '<option value="stn-a" selected>EDGE A</option>',
            '<option value="stn-b">stn-b (unclaimed)</option>',
        ]), JSON.stringify(optionsOf(picked)));
    check('edge pick: labelled Edge, right after the station name, before Order empties',
        picked.indexOf('>Edge</label>') >= 0 &&
        picked.indexOf('data-field="name"') < picked.indexOf('data-field="edgeStationUID"') &&
        picked.indexOf('data-field="edgeStationUID"') < picked.indexOf('data-field="replenishment"'));
    check('edge pick: its one line under it',
        picked.indexOf('</select><div class="form-hint">' + help + '</div>') > picked.indexOf('data-field="edgeStationUID"'));
    check('edge pick: nothing stored, the blank is selected',
        optionsOf(draw(loader()))[0] === '<option value="" selected>No Edge picked</option>');
    const gone = optionsOf(draw(loader({ station_uid: 'stn-gone' })));
    check('edge pick: a stored uid Core no longer lists shows as itself, selected, not blanked',
        gone.length === 4 && gone[0] === '<option value="">No Edge picked</option>' &&
        gone[3] === '<option value="stn-gone" selected>stn-gone</option>', JSON.stringify(gone));

    const body = h.ctx.settingUpdate(loader({ replenishment: 'operator' }), 'edgeStationUID', 'stn-b');
    check('a pick sends station_uid and leaves the rest alone',
        body.station_uid === 'stn-b' && body.replenishment === 'operator' && body.name === 'LDR-A');
    check('picking the blank sends station_uid:""',
        h.ctx.settingUpdate(loader({ station_uid: 'stn-a' }), 'edgeStationUID', '').station_uid === '');
    const stored = loader({ station_uid: 'stn-a' });
    check('every other save sends the stored uid back: a tick, a rename, a slot, the wait group',
        h.ctx.settingUpdate(stored, 'boardHidesIdle', true).station_uid === 'stn-a' &&
        h.ctx.settingUpdate(stored, 'name', 'LDR-B').station_uid === 'stn-a' &&
        h.ctx.placeUpdate(stored, 'outbound', 'EMPTIES').station_uid === 'stn-a' &&
        h.ctx.waitGroupUpdates(unloader({ id: 7, station_uid: 'stn-a' }), unloader({ id: 8, station_uid: 'stn-a' }), 'WAIT-G')
            .every(function (b) { return b.station_uid === 'stn-a'; }));
    check('a row that never named one sends the key, blank',
        h.ctx.loaderPayload(h.ctx.formStateFromLoader(loader())).station_uid === '');

    const pickEl = function (lid, uid) {
        const el = makeEl('', 'select');
        el.value = uid;
        el.setAttribute('data-loader-id', String(lid));
        el.setAttribute('data-field', 'edgeStationUID');
        return el;
    };
    h.set('loaderData = ' + JSON.stringify([{ loader: loader({ funnel_windows: true }), homes: [], payloads: [] }]));
    await h.ctx.saveStationSetting(pickEl(21, 'stn-a'));
    check('a change saves at once: one update with the uid, the rest as stored',
        h.posts.length === 1 && h.posts[0].url === '/api/loader/update' && h.posts[0].body.id === 21 &&
        h.posts[0].body.station_uid === 'stn-a' && h.posts[0].body.funnel_windows === true, JSON.stringify(h.posts));
    const tick = makeEl('', 'input');
    tick.type = 'checkbox';
    tick.checked = true;
    tick.setAttribute('data-loader-id', '21');
    tick.setAttribute('data-field', 'boardHidesIdle');
    h.set('loaderData = ' + JSON.stringify([{ loader: loader({ station_uid: 'stn-a' }), homes: [], payloads: [] }]));
    await h.ctx.saveStationSetting(tick);
    check('another setting saved through the page sends the stored uid back',
        h.posts.length === 2 && h.posts[1].body.board_hides_idle === true && h.posts[1].body.station_uid === 'stn-a');

    const hp = load({ auth: true });
    const [one, two] = pair({ funnel_windows: true }, { outbound_dest: 'EMPTIES' });
    hp.set('loaderData = ' + JSON.stringify([one, two]));
    hp.set('edgeChoices = ' + JSON.stringify(edges));
    const ph = hp.ctx.settingsHtml(one, two);
    check('a pair: one pick, on the station card', (ph.match(/data-field="edgeStationUID"/g) || []).length === 1);
    await hp.ctx.saveStationSetting(pickEl(7, 'stn-a'));
    check('a pair: the one pick saves both stages, stage 1 then stage 2, nothing else moving',
        hp.posts.length === 2 && hp.posts[0].body.id === 7 && hp.posts[1].body.id === 8 &&
        hp.posts.every(function (p) { return p.url === '/api/loader/update' && p.body.station_uid === 'stn-a'; }) &&
        hp.posts[0].body.funnel_windows === true && hp.posts[1].body.outbound_dest === 'EMPTIES' &&
        hp.posts[1].body.name === 'PAIR-A · stage 2', JSON.stringify(hp.posts));

    // The read of the Edges: signed in only.
    const ha = load({ auth: true, edges: function () { return edges; } });
    await ha.ctx.refresh();
    check('signed in, the refresh reads /api/edges and keeps what it lists',
        ha.gets.indexOf('/api/edges') >= 0 && ha.get('edgeChoices.length') === 2);
    const hr = load({ edges: function () { return edges; } });
    await hr.ctx.refresh();
    check('read-only, the refresh never asks for /api/edges', hr.gets.indexOf('/api/edges') < 0 && hr.gets.length > 0);

    // Read-only, the card names the Edge; signed in, Settings does instead.
    const card = function (hh, l, name) {
        return hh.ctx.gridHtml([{ loader: l, edge_display_name: name, homes: [], payloads: [] }]);
    };
    check('read-only: one line, the Edge by its name',
        card(hr, loader({ station_uid: 'stn-a' }), 'EDGE A').indexOf('>Edge: EDGE A</span>') >= 0);
    check('read-only: an Edge Core holds no name for is named by its uid',
        card(hr, loader({ station_uid: 'stn-b' }), '').indexOf('>Edge: stn-b</span>') >= 0);
    check('read-only: no Edge picked, no line', card(hr, loader(), '').indexOf('Edge: ') < 0);
    check('signed in: the card carries no Edge line', card(ha, loader({ station_uid: 'stn-a' }), 'EDGE A').indexOf('Edge: ') < 0);
})();

// The four drain boxes, beside Accept partials on a single unloader where the
// list says a box holds (drain_allowed), with their labels and two
// help lines; each box saves as ticked; the set round-trips, and saving any
// other setting sends it back unchanged (the update is a full-row write, so a
// flattened set would untick every box on the next rename).
(function drainBoxes() {
    const h = load({ auth: true });
    h.set("binTypeCatalog = []");
    const item = function (l, allowed) {
        return { loader: l, homes: [], payloads: [], window_bin_types: {}, drain_allowed: allowed !== false };
    };
    const html = h.ctx.settingsHtml(item(unloader({ inbound_source: 'PRESS-OUT' })), null);
    ['Drain empty bins', 'Drain tops &amp; bottoms', 'Drain leftover totes (not a whole layer)',
        'Drain tote bins with an unverified count',
        'Tote bins nobody counted are drained by the unverified box.',
        'Drains carts that land in this unloader&#39;s inbound source. Point it at a line&#39;s outbound, not a stock group.',
    ].forEach(function (w) { check('drain words: "' + w + '"', html.indexOf(w) >= 0); });
    const at = function (w) { return html.indexOf(w); };
    check('the four boxes sit beside Accept partials: after it, before the next full row',
        at('Accept partly used bins') < at('Drain empty bins') &&
        at('Drain tote bins with an unverified count') < at('Pull the next full automatically'));
    check('the unverified line is under "Drain empty bins", before the next box',
        at('Drain empty bins') < at('Tote bins nobody counted') && at('Tote bins nobody counted') < at('Drain tops'));
    check('the source line is under the four', at('Drains carts that land') > at('Drain tote bins with an unverified count'));
    check('each box is a row that saves as ticked',
        (html.match(/data-action-change="saveStationSetting" data-loader-id="20" data-field="drain-/g) || []).length === 4);

    const shape = function (it) { return h.ctx.formShape(h.ctx.formStateFromItem(it)); };
    check('no boxes on a loader, on a pair, or where the server says a box cannot hold',
        !shape(item(loader({ inbound_source: 'IN-G' }), true)).drains &&
        !shape(item(unloader({ inbound_source: 'IN-G', second_stage_loader_id: 8 }), true)).drains &&
        !shape(item(unloader({ inbound_source: 'IN-G' }), false)).drains);
    check('boxes where the server says a box holds (drain_allowed)',
        shape(item(unloader({ inbound_source: 'IN-G' }), true)).drains === true);
    check('the layout and the source are the server\'s question, not re-spelled here',
        shape(item(unloader({ inbound_source: 'IN-G', layout: 'dedicated_positions' }), true)).drains === true &&
        shape(item(unloader(), true)).drains === true);
    check('a ticked box stays drawn where the server says no, so it can be unticked',
        shape(item(unloader({ drain_states: ['leftover'] }), false)).drains === true);

    const stored = unloader({ inbound_source: 'PRESS-OUT', outbound_dest: 'EMPTIES', drain_states: ['unverified', 'empty'] });
    const on = h.ctx.settingsHtml(item(stored), null);
    check('a stored set draws its boxes ticked and only those',
        /data-field="drain-empty" checked/.test(on) && /data-field="drain-unverified" checked/.test(on) &&
        !/data-field="drain-leftover" checked/.test(on) && !/data-field="drain-tops_bottoms" checked/.test(on));
    const set = function (b) { return JSON.stringify(b.drain_states); };
    check('ticking a box adds its state, in the order the server keeps',
        set(h.ctx.settingUpdate(stored, 'drain-leftover', true)) === '["empty","leftover","unverified"]');
    check('unticking a box drops that state only', set(h.ctx.settingUpdate(stored, 'drain-empty', false)) === '["unverified"]');
    const other = h.ctx.settingUpdate(stored, 'autoPush', true);
    check('saving any other setting sends the set back unchanged', set(other) === '["empty","unverified"]' && other.auto_push === true);
    check('a rename sends the set back unchanged', set(h.ctx.settingUpdate(stored, 'name', 'UNL-B')) === '["empty","unverified"]');
    check('naming a place sends the set back unchanged', set(h.ctx.placeUpdate(stored, 'outbound', 'EMPTIES-2')) === '["empty","unverified"]');
    check('a loader never sends a drain box', set(h.ctx.settingUpdate(loader({ drain_states: ['empty'] }), 'funnel', true)) === '[]');
})();

await (async function drainBoxSavesThroughTheApi() {
    const h = load({ auth: true });
    h.set('loaderData = ' + JSON.stringify([{ loader: unloader({ inbound_source: 'PRESS-OUT', drain_states: ['empty'] }), homes: [], payloads: [] }]));
    const cb = makeEl('', 'input');
    cb.type = 'checkbox';
    cb.checked = true;
    cb.setAttribute('data-loader-id', '20');
    cb.setAttribute('data-field', 'drain-leftover');
    await h.ctx.saveStationSetting(cb);
    check('a ticked drain box saves at once: one update carrying the whole set and the source',
        h.posts.length === 1 && h.posts[0].url === '/api/loader/update' &&
        JSON.stringify(h.posts[0].body.drain_states) === '["empty","leftover"]' && h.posts[0].body.inbound_source === 'PRESS-OUT');
})();

(function binsPageBareCheckboxGone() {
    check('bins page: the bare checkbox is gone from both forms',
        binsHtml.indexOf('name="bare"') < 0 && binsHtml.indexOf('bt-edit-bare') < 0);
})();

// --- config gap: the malformed-member refusals ---------------------------

console.log('config gap — the refusals the Edge makes that are not an empty slot');

(function configGap() {
    const h = load();
    const gap = function (l, homes, payloads) { return h.ctx.configGapHtml({ loader: l, homes: homes || [], payloads: payloads || [] }); };
    check('a blank payload code is a refusal', gap(unloader(), [{ position_node_id: 1 }], [{ payload_code: '' }]).indexOf('a blank payload') >= 0);
    check('a position with no node is a refusal', gap(unloader(), [{ position_node_id: 0 }], [{ payload_code: 'p' }]).indexOf('a position with no node') >= 0);
    check('a complete station is silent', gap(unloader(), [{ position_node_id: 1 }], [{ payload_code: 'p' }]) === '');
    check('dedicated, position with no payload: legal, silent',
        gap(loader({ layout: 'dedicated_positions' }), [{ position_node_id: 62, payload_code: '' }]) === '');
    const html = gap(unloader(), [{ position_node_id: 0 }], [{ payload_code: 'p' }]);
    check('config gap is not a link', html.indexOf('<a') < 0);
    // THE SPRINGFIELD CASE: windows dragged in, payload never set. Now the
    // part slot is red and the header counts it.
    const s = h.ctx.stationSlots({ loader: unloader({ inbound_source: 'IN-G', outbound_dest: 'OUT-G' }),
        homes: [{ position_node_id: 99 }, { position_node_id: 102 }], payloads: [] }, null);
    check('windows but no part: exactly the part slot is missing', h.ctx.countNeeds(s) === 1 &&
        s[0].slots[3].key === 'parts' && s[0].slots[3].empty);
    // The dedicated blank-inbound case: the source slot is red unless the
    // station is fed directly.
    const d = h.ctx.stationSlots({ loader: loader({ layout: 'dedicated_positions', outbound_dest: 'OUT-G' }),
        homes: [{ position_node_id: 62 }], payloads: [] }, null);
    check('dedicated, blank source: "Empties come from" is red', d[0].slots[1].required && d[0].slots[1].empty);
    // THE SPRINGFIELD DEDICATED LOADER: a spot per part, fed from the
    // supermarket, no "Fulls go to" — its fulls stay on its own spots, and it
    // runs. The box must not call it "Not running yet".
    const spr = { loader: loader({ layout: 'dedicated_positions', replenishment: 'threshold',
        inbound_source: 'AMR Supermarket', outbound_dest: '' }),
        homes: [{ position_node_id: 62 }], payloads: [{ payload_code: 'X', uop_threshold: 1 }] };
    const sd = h.ctx.stationSlots(spr, null);
    check('dedicated loader, blank "Fulls go to": needs nothing', h.ctx.countNeeds(sd) === 0,
        'needs=' + h.ctx.countNeeds(sd));
    check('dedicated loader, blank "Fulls go to": says its fulls stay on its spots',
        sd[0].slots[2].stays === true && !sd[0].slots[2].required);
    const sprHtml = h.ctx.gridHtml([spr]);
    check('dedicated loader: no "Not running yet" header, and the slot reads "Stays on its own spots"',
        sprHtml.indexOf('Not running yet') < 0 && sprHtml.indexOf('Stays on its own spots') >= 0);
    const head = h.ctx.stationsHeadHtml(pair().concat([spr]));
    check('Stations heading: the page section shape, a pair counted once',
        head.indexOf('class="section-head node-section-head"') >= 0 && />Stations <span class="node-section-count">2</.test(head),
        head);
    const su = h.ctx.stationSlots({ loader: unloader({ layout: 'dedicated_positions', inbound_source: 'IN-G' }),
        homes: [{ position_node_id: 62 }], payloads: [] }, null);
    check('a dedicated UNLOADER still needs "Empties go to"', su[0].slots[2].required && su[0].slots[2].empty);
    const both = h.ctx.gridHtml([{ loader: loader({ replenishment: 'threshold' }), homes: [{ position_node_id: 0 }],
        payloads: [{ payload_code: 'X', uop_threshold: 0 }] }]);
    const g = both.indexOf('loader-config-gap'), t = both.indexOf('loader-threshold-gap');
    check('both warnings render when both apply, config gap first', g >= 0 && t >= 0 && g < t, 'gap=' + g + ' thr=' + t);
})();

// --- frame 4: member tiles on a dedicated station -----------------------------
//
// One spot per part draws a payload picker on every HOME member. Springfield's
// Nodes page carried 2,962 <option>s across 29 of them: the whole catalogue,
// copied into every picker. The fixture is that shape — 29 homes, 101 payloads.

console.log('member tiles — the payload picker, the ×, the payload change');

function dedicatedFixture() {
    const codes = [];
    for (let i = 1; i <= 101; i++) codes.push('PC-' + String(i).padStart(3, '0'));
    const homes = [];
    for (let i = 0; i < 29; i++) {
        homes.push({ position_node_id: 100 + i, home_kind: 'home',
            payload_code: i === 0 ? 'PC-001' : '', uop_threshold: i === 1 ? 5 : 0 });
    }
    const item = { loader: loader({ id: 30, layout: 'dedicated_positions', inbound_source: 'IN-G' }),
        homes: homes, payloads: [] };
    return { codes: codes, item: item };
}
function loadDedicated(opts) {
    const f = dedicatedFixture();
    const h = load(Object.assign({ auth: true }, opts || {}));
    h.set('payloadCodes = ' + JSON.stringify(f.codes));
    h.set('payloadOptionsHtml = buildPayloadOptions(payloadCodes)');
    h.set('loaderData = ' + JSON.stringify([f.item]));
    h.set('nodesById = { 100: "POS-00", 101: "POS-01", 102: "POS-02", 103: "POS-03" }');
    return { h: h, item: f.item, codes: f.codes };
}

(function payloadPickerOptions() {
    const d = loadDedicated();
    const html = d.h.ctx.gridHtml([d.item]);
    const selects = html.match(/<select class="loader-pc-sel[\s\S]*?<\/select>/g) || [];
    const options = selects.reduce(function (n, s) { return n + (s.match(/<option/g) || []).length; }, 0);
    check('29 payload pickers on 29 home positions', selects.length === 29, 'selects=' + selects.length);
    // Was 2,958 (29 x 102): the catalogue copied into every picker. At rest
    // a picker holds "+ payload" and the picked payload, nothing else.
    check('payload pickers at rest: "+ payload" each, plus the one picked',
        options === 29 + 1, 'options=' + options);
    check('the picked payload is the selected option',
        /<option value="PC-001" selected>PC-001<\/option>/.test(selects[0]), selects[0].slice(0, 200));
    check('a picker with nothing picked holds only "+ payload"',
        selects[2] === '<select class="loader-pc-sel" draggable="false"><option value="">+ payload</option></select>',
        selects[2]);
    // Opening a picker fills it from the one catalogue, keeping its value.
    const s = makeEl('', 'select');
    s.value = 'PC-001';
    d.h.ctx.fillPayloadSelect(s);
    check('an opened picker gets the whole catalogue once, value kept',
        (s.innerHTML.match(/<option/g) || []).length === d.codes.length + 1 &&
        s.innerHTML.indexOf('<option value="">+ payload</option>') === 0 &&
        s.value === 'PC-001' && s.dataset.filled === '1',
        s.innerHTML.slice(0, 120));
    s.innerHTML = 'untouched';
    d.h.ctx.fillPayloadSelect(s);
    check('a picker already filled is not filled again', s.innerHTML === 'untouched');
    // A picked code that has left the catalogue reads "+ payload" at rest, as
    // it did when the catalogue was copied in and no option matched.
    const gone = d.h.ctx.payloadSelect('NOT-IN-CATALOGUE');
    check('a picked code no longer in the catalogue renders no option of its own',
        gone.indexOf('NOT-IN-CATALOGUE') < 0 && gone.indexOf('has-payload') >= 0, gone);
})();

await (async function memberRemoveAndPayloadChange() {
    let d = loadDedicated();
    d.h.ctx.removeMember('30', '102');
    await settle();
    check('× on an empty position: removed at once, nothing asked',
        d.h.confirms.length === 0 && d.h.posts.length === 1 && d.h.posts[0].url === '/api/loader/remove-home' &&
        d.h.posts[0].body.position_node_id === 102, JSON.stringify(d.h.posts));

    // R5: a change that loses data asks first. A position's payload and
    // threshold go with it.
    d = loadDedicated();
    d.h.ctx.removeMember('30', '100');
    await settle();
    check('× on a position with a payload: asks first, naming what is lost, then removes',
        d.h.confirms.length === 1 && d.h.confirms[0].indexOf('POS-00') >= 0 &&
        d.h.confirms[0].indexOf('payload PC-001') >= 0 &&
        d.h.posts.length === 1 && d.h.posts[0].url === '/api/loader/remove-home',
        JSON.stringify(d.h.confirms) + ' posts=' + d.h.posts.length);

    d = loadDedicated();
    d.h.ctx.removeMember('30', '101');
    await settle();
    check('× on a position with only a threshold: asks first',
        d.h.confirms.length === 1 && d.h.confirms[0].indexOf('threshold 5') >= 0 && d.h.posts.length === 1,
        JSON.stringify(d.h.confirms) + ' posts=' + d.h.posts.length);

    d = loadDedicated({ confirm: false });
    d.h.ctx.removeMember('30', '100');
    await settle();
    check('× on a position with a payload, declined: nothing posted',
        d.h.confirms.length === 1 && d.h.posts.length === 0, 'posts=' + d.h.posts.length);

    d = loadDedicated();
    d.h.ctx.setMemberPayload('30', '103', 'PC-050');
    await settle();
    check('changing a position\'s payload saves at once, nothing asked',
        d.h.confirms.length === 0 && d.h.posts.length === 1 && d.h.posts[0].url === '/api/loader/set-home' &&
        d.h.posts[0].body.payload_code === 'PC-050' && d.h.posts[0].body.position_node_id === 103,
        JSON.stringify(d.h.posts));
})();

if (failures > 0) {
    console.log('\nFAILED: ' + failures + ' assertion(s)');
    process.exit(1);
}
console.log('\nPASS: stations — create card, box, tap-to-assign, settings, config gap');

})().catch(function (e) { console.log('FAIL (threw): ' + (e && e.stack || e)); process.exit(1); });
