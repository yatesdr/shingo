// processes-desktop.popover-acts.test.js, a case of TestJSUnits: the Processes
// page module booted for real under node (page-data, the composer read over a
// stubbed fetch, its own onClick on #pd-root and its document listeners), each
// pin a click walked through the page's own listeners as a browser bubble
// does, honouring stopPropagation. The first pin is the file's name: an act
// that opens #pd-pop stops the event on its way through #pd-root
// (POPOVER_ACTS), or boot()'s document closer hides the menu one listener
// later. Stubbed: the HTML parser; an element under test carries the exact
// attributes the page writes for it, at the same depth in the tree.
// TestDesktopRecipeGroups_TheDeployNoteWalks runs its `--walk` and `--floor`.

'use strict';

const fs = require('fs');
const path = require('path');
const vm = require('vm');
const assert = require('assert');

// The page code under test. This file lives in www/testdata, outside the
// embedded static tree, so no binary carries or serves it
// (TestStaticTree_HoldsNoTestJS); the code it reads stays in www/static.
const SRC_DIR = path.join(__dirname, '..', '..', '..', '..', 'static', 'js', 'pages');

// nodeProcess is node's own `process`, captured before any load: the page
// declares a `function process()` of its own (its row lookup).
const nodeProcess = process;

let failures = 0;
let checks = 0;
function test(name, fn) {
    try {
        fn();
        checks++;
    } catch (e) {
        failures++;
        console.error('FAIL  ' + name + '\n      ' + (e && e.message));
    }
}

// ── a small DOM: elements, an ancestor walk, matches, bubbling ───────────────

function classList() {
    const set = new Set();
    return {
        add: (...cs) => cs.forEach(c => set.add(c)),
        remove: (...cs) => cs.forEach(c => set.delete(c)),
        contains: c => set.has(c),
        toggle: (c, on) => { const want = on === undefined ? !set.has(c) : !!on; if (want) set.add(c); else set.delete(c); return want; },
        all: () => [...set],
        clear: () => set.clear(),
    };
}

// matches for the selector shapes this page's closest() calls use: '.class',
// '#id', '[data-x]' / '[data-x="v"]', and space-separated ancestors
// ('#pd-svg [data-pos]') — the last part on the node itself, the rest on
// strict ancestors in order.
function attrName(attr) {
    return attr.replace(/^data-/, '').replace(/-([a-z])/g, (_, c) => c.toUpperCase());
}
function matchesOne(n, part) {
    if (part.startsWith('.')) return n.classList.contains(part.slice(1));
    if (part.startsWith('#')) return n.id === part.slice(1);
    const m = part.match(/^\[([^\]=]+)(?:="([^"]*)")?\]$/);
    if (m) {
        const v = n.dataset[attrName(m[1])];
        return m[2] === undefined ? v !== undefined : v === m[2];
    }
    return false;
}
function matches(n, sel) {
    const parts = sel.trim().split(/\s+/);
    if (!matchesOne(n, parts[parts.length - 1])) return false;
    let anc = n.parentNode;
    for (let i = parts.length - 2; i >= 0; i--) {
        while (anc && !matchesOne(anc, parts[i])) anc = anc.parentNode;
        if (!anc) return false;
        anc = anc.parentNode;
    }
    return true;
}

function makeElement(id) {
    const el = {
        id: id || '',
        hidden: false,
        style: {},
        dataset: {},
        classList: classList(),
        children: [],
        parentNode: null,
        // The page's statics and a pin's stand-ins are on the page.
        isConnected: true,
        offsetParent: null,
        offsetWidth: 240,
        offsetHeight: 40,
        // Appended children survive an innerHTML write. The page re-writes
        // its markup by assignment (drawFlows); a real element drops the
        // children then parses the string — this stub keeps them, which is
        // the one behaviour the bar-goto pin needs (a button appended AFTER
        // a draw must still be in the tree for its click).
        scrollIntoView(opts) { el.lastScroll = opts; },
        clientWidth: 0,
        clientHeight: 0,
        listeners: {},
        getAttribute: () => null,
        setAttribute: () => {},
        addEventListener(type, fn) {
            (this.listeners[type] = this.listeners[type] || []).push(fn);
        },
        removeEventListener(type, fn) {
            this.listeners[type] = (this.listeners[type] || []).filter(f => f !== fn);
        },
        appendChild(c) { c.parentNode = this; this.children.push(c); return c; },
        insertBefore(c, ref) {
            c.parentNode = this;
            const i = ref ? this.children.indexOf(ref) : -1;
            if (i < 0) this.children.push(c); else this.children.splice(i, 0, c);
            return c;
        },
        contains(x) { for (let n = x; n; n = n.parentNode) if (n === this) return true; return false; },
        querySelector: () => null,
        querySelectorAll: () => [],
        getBoundingClientRect: () => ({ left: 0, top: 0, right: 200, bottom: 24, width: 200, height: 24 }),
        closest(sel) {
            for (let n = this; n; n = n.parentNode) if (matches(n, sel)) return n;
            return null;
        },
    };
    // ITS MARKUP IS ITS STRING, THEN WHAT WAS BUILT INTO IT. A page that
    // builds part of a tab as elements (Settings' shell: the shared bar and
    // its body) is read by the pins as a browser serialises it.
    let own = '';
    Object.defineProperty(el, 'innerHTML', {
        configurable: true,
        get: () => own + el.children.filter(c => c && c._made).map(serializeMade).join(''),
        set: v => { own = String(v); },
    });
    return el;
}

// A bubbling dispatch: target first, then each ancestor, then the document —
// stopPropagation ends the walk after the current node finishes its listeners,
// which is the DOM's own rule and the exact rule POPOVER_ACTS leans on.
function bubble(target, type, doc) {
    const ev = {
        type,
        target,
        bubbles: true,
        propagationStopped: false,
        stopPropagation() { this.propagationStopped = true; },
        stopImmediatePropagation() { this.propagationStopped = true; },
        defaultPrevented: false,
        preventDefault() { this.defaultPrevented = true; },
    };
    const chain = [];
    for (let n = target; n; n = n.parentNode) chain.push(n);
    chain.push(doc);
    for (const node of chain) {
        if (ev.propagationStopped) break;
        for (const fn of (node.listeners[type] || []).slice()) fn(ev);
    }
    return ev;
}

// A key press of Escape on the document, as the page's and the layer's
// keydown listeners read it.
function escapeEvent() {
    return { type: 'keydown', key: 'Escape', defaultPrevented: false, preventDefault() { this.defaultPrevented = true; } };
}

// ── what the shared components build ─────────────────────────────────────────
//
// The layer (shared/layer.js) builds its sheets and its question with dom.js's
// el(): document.createElement, attributes, text, children. An element made
// that way is a real little tree here (madeElement); the page's own markup
// stays a string on the elements the page writes it into, as above.
global.Node = function Node() {};
function madeElement(tag) {
    const el = makeElement('');
    Object.setPrototypeOf(el, global.Node.prototype);
    const attrs = {};
    let text = '';
    Object.assign(el, {
        tagName: String(tag).toUpperCase(), _made: true, nodeType: 1, disabled: false, value: '', type: '',
        getAttribute: n => (n in attrs ? attrs[n] : null),
        hasAttribute: n => n in attrs,
        removeAttribute(n) { delete attrs[n]; if (n.startsWith('data-')) delete el.dataset[attrName(n)]; },
        setAttribute(n, v) {
            v = String(v);
            attrs[n] = v;
            if (n === 'id') el.id = v;
            else if (n === 'class') el.className = v;
            else if (n === 'type') el.type = v;
            else if (n === 'value') el.value = v;
            else if (n.startsWith('data-')) el.dataset[attrName(n)] = v;
        },
        contains(x) { for (let n = x; n; n = n.parentNode) if (n === el) return true; return false; },
        remove() { if (el.parentNode) { el.parentNode.children = el.parentNode.children.filter(c => c !== el); el.parentNode = null; } },
        dispatchEvent(ev) { bubble(el, ev.type, global.document); return true; },
        click() { if (!el.disabled) bubble(el, 'click', global.document); },
        focus() {}, blur() {},
        querySelector: sel => findIn(el, sel)[0] || null,
        querySelectorAll: sel => findIn(el, sel),
        // A selector list, as a browser's closest takes one (the picker asks
        // '.picker-row, .picker-add'); past the built tree, the page's matcher.
        closest(sel) {
            const alts = String(sel).split(',').map(x => x.trim());
            for (let n = el; n; n = n.parentNode) {
                if (n._made ? alts.some(x => matchAttrs(n, x)) : matches(n, sel)) return n;
            }
            return null;
        },
    });
    Object.defineProperty(el, 'className', {
        get: () => el.classList.all().join(' '),
        set: v => { el.classList.clear(); for (const c of String(v || '').split(/\s+/).filter(Boolean)) el.classList.add(c); },
    });
    Object.defineProperty(el, 'textContent', {
        get: () => (el.children.length ? el.children.map(c => c.textContent).join('') : text),
        set: v => { el.children = []; text = String(v === null || v === undefined ? '' : v); },
    });
    Object.defineProperty(el, 'isConnected', {
        get: () => { for (let n = el; n; n = n.parentNode) if (n._static) return true; return false; },
    });
    // Its markup is the string the page wrote into it (a sheet's body), or
    // its built children's, so a pin reads a sheet's fields off the sheet.
    let own = '';
    Object.defineProperty(el, 'innerHTML', {
        get: () => (el.children.length ? el.children.map(serializeMade).join('') : own),
        set: v => { el.children = []; own = String(v); },
    });
    el.attrsOf = () => Object.assign({}, attrs);
    return el;
}
// findIn answers a selector list over a built element's children, in order.
function findIn(root, sel) {
    const alts = String(sel).split(',').map(s => s.trim()).filter(Boolean);
    const out = [];
    const walk = n => {
        for (const c of n.children) {
            if (c.nodeType !== 1) continue;
            if (alts.some(a => matchAttrs(c, a))) out.push(c);
            walk(c);
        }
    };
    walk(root);
    return out;
}
// A compound selector against a built element's own attributes: tag, .class,
// #id, [attr] and [attr="v"]; a combinator matches nothing.
function matchAttrs(n, sel) {
    if (/\s/.test(sel)) return false;
    const parts = sel.match(/\.[\w-]+|#[\w-]+|\[[^\]]+\]|^[a-z][\w-]*/gi) || [];
    return parts.length > 0 && parts.every(p => {
        if (p[0] === '.') return n.classList.contains(p.slice(1));
        if (p[0] === '#') return n.id === p.slice(1);
        if (p[0] === '[') {
            const m = /^\[([^=\]]+)(?:="([^"]*)")?\]$/.exec(p);
            return !!m && n.hasAttribute(m[1]) && (m[2] === undefined || n.getAttribute(m[1]) === m[2]);
        }
        return n.tagName === p.toUpperCase();
    });
}
// serializeMade writes a built node back as markup, its attributes and its
// class as a browser's innerHTML would, so a pin reads a sheet the layer
// built the way it read the page's.
function serializeMade(n) {
    if (n.nodeType === 3) return String(n.textContent).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
    if (!n._made) return n.innerHTML || '';
    const a = n.attrsOf();
    if (n.className) a.class = n.className; else delete a.class;
    if (n.disabled) a.disabled = ''; else delete a.disabled;
    const tag = n.tagName.toLowerCase();
    return '<' + tag + Object.keys(a).map(k => ' ' + k + '="' + String(a[k]).replace(/"/g, '&quot;') + '"').join('') + '>' + n.innerHTML + '</' + tag + '>';
}
function textNode(s) {
    const t = { nodeType: 3, textContent: String(s), parentNode: null, children: [] };
    Object.setPrototypeOf(t, global.Node.prototype);
    return t;
}
// The open sheet the layer built on the body, innermost last, or null.
function openSheetEl(doc) {
    return doc.body.children.filter(c => c.classList && c.classList.contains('layer-scrim') && findIn(c, '[role="dialog"]').length).pop() || null;
}
// pk reads and drives a picker the page drew (shared/picker.js) into its
// host: a row by its value, the note or reason beside it, a pick (a dropdown's
// list opens when its search box takes focus; a checklist's is open), a
// chip's ×, a prefix filter, and the filters it offers.
const pk = {
    rows: host => findIn(host, '.picker-row'),
    row: (host, v) => findIn(host, '.picker-row').find(r => r.getAttribute('data-value') === v) || null,
    open: host => { const q = findIn(host, '.picker-q')[0]; if (q) for (const fn of (q.listeners.focus || [])) fn({ type: 'focus' }); },
    side: (host, v) => { const r = pk.row(host, v); const t = r && findIn(r, '.picker-note, .picker-why')[0]; return t ? t.textContent : ''; },
    off: (host, v) => { const r = pk.row(host, v); return !!r && r.classList.contains('is-off'); },
    on: (host, v) => { const r = pk.row(host, v); return !!r && r.classList.contains('is-on'); },
    pick(host, v) {
        pk.open(host);
        const r = pk.row(host, v);
        if (!r) throw new Error('the picker draws no row ' + v + ': ' + host.innerHTML.slice(0, 300));
        r.click();
    },
    drop(host, v) {
        const b = findIn(host, '[data-drop]').find(x => x.getAttribute('data-drop') === v);
        if (!b) throw new Error('the picker has no chip ' + v);
        b.click();
    },
    filters: host => findIn(host, '[data-query]').map(b => ({ label: b.textContent, on: b.classList.contains('is-on') })),
    filter: (host, label) => findIn(host, '[data-query]').find(b => b.textContent === label).click(),
};
// pickerHost is a host the page draws a picker into, where this harness
// cannot find one in the markup string the page wrote (extraIds).
function pickerHost(id) { const e = madeElement('div'); e.setAttribute('id', id); return e; }

// sp reads and drives a set pick (shared/set-pick.js) the page drew into its
// host: a box by its key, what its chips hold, a click on its title (opens
// it), a chip's ×, the open list's rows (pk, on the host), and the "In use by
// other processes" fold under the list.
const sp = {
    box: (host, key) => findIn(host, '.setpick-box').find(b => b.getAttribute('data-box') === key) || null,
    open(host, key) {
        const b = sp.box(host, key);
        if (!b) throw new Error('the set pick draws no box ' + key + ': ' + host.innerHTML.slice(0, 300));
        findIn(b, '.setpick-t')[0].click();
    },
    chips: (host, key) => findIn(sp.box(host, key) || madeElement('div'), '.setpick-chip').map(c => c.children[0].textContent),
    drop(host, key, v) {
        const b = findIn(sp.box(host, key), '[data-drop]').find(x => x.getAttribute('data-drop') === v);
        if (!b) throw new Error('box ' + key + ' has no chip ' + v);
        b.click();
    },
    active: host => (findIn(host, '.setpick-box').find(b => b.classList.contains('is-on')) || { getAttribute: () => '' }).getAttribute('data-box'),
    later: host => (findIn(host, '.picker-later')[0] || { textContent: '' }).textContent,
    showLater(host) {
        const b = findIn(host, '[data-later]')[0];
        if (!b) throw new Error('the list has no "show" for its later rows: ' + host.innerHTML.slice(0, 300));
        b.click();
    },
};

// flatSetPick holds a set pick to one list: no prefix line to open, no tick
// grid, no Expand all; beside the name filter the views, All on, then the
// page's prefix filters; Groups only lists exactly the groups, drawn without
// a press; All puts every row back.
function flatSetPick(host, groups, prefixes) {
    const folds = findIn(host, '.picker-shelf, .picker-shelf-grid, [data-shelf], [data-expand]');
    if (folds.length) throw new Error('the set pick still folds its list: ' + folds.length + ' prefix lines or Expand all');
    const bar = findIn(findIn(host, '.picker-filters')[0] || madeElement('div'), 'button')
        .map(b => b.textContent + (b.classList.contains('is-on') ? '*' : ''));
    const want = ['All*', 'Groups only', 'Free only'].concat(prefixes);
    if (JSON.stringify(bar) !== JSON.stringify(want)) throw new Error('beside the name filter: ' + JSON.stringify(bar) + '\n      want ' + JSON.stringify(want));
    const all = pk.rows(host).length;
    const view = key => findIn(host, '[data-view]').find(b => b.getAttribute('data-view') === key).click();
    view('groups');
    const tops = pk.rows(host).filter(r => !r.classList.contains('picker-row--member')).map(r => r.getAttribute('data-value'));
    if (JSON.stringify(tops) !== JSON.stringify(groups)) throw new Error('Groups only lists ' + JSON.stringify(tops) + ', want ' + JSON.stringify(groups));
    view('all');
    if (pk.rows(host).length !== all) throw new Error('All draws ' + pk.rows(host).length + ' rows, not the ' + all + ' it started with');
}

// popRows is the shared picker a popover holds, as rows: { el, value, label,
// note, on, off }. THE LAST ONE DRAWN: this harness's popover keeps the
// children an innerHTML write would drop in a browser, so an earlier picker
// can still be in it (every chooser on the page is the shared picker).
function popRows(pop) {
    const pickers = findIn(pop, '.picker');
    const p = pickers[pickers.length - 1];
    if (!p) return [];
    return findIn(p, '.picker-row').map(r => ({
        el: r, value: r.getAttribute('data-value'),
        label: (findIn(r, '.picker-label')[0] || r).textContent,
        note: (findIn(r, '.picker-note, .picker-why')[0] || {}).textContent || '',
        on: r.classList.contains('is-on'), off: r.classList.contains('is-off'),
    }));
}
// popPick presses the row labelled `label` of the popover's picker.
function popPick(pop, label) {
    const r = popRows(pop).find(x => x.label === label);
    if (!r) throw new Error('the popover\'s picker has no row ' + JSON.stringify(label) + ': ' + popRows(pop).map(x => x.label).join(', '));
    r.el.click();
}
// popWords is the rows as "label · note", the on one marked *.
const popWords = pop => popRows(pop).map(r => (r.on ? '*' : '') + r.label + (r.note ? ' · ' + r.note : '')).join(' | ');

// sheetParts is the open sheet as a pin reads it: its element (the layer's shell on
// the body, else #pd-scrim, where Advanced and the apply modal draw), whether
// one is open, its status line, and its OK pressed as an engineer presses it
// (a disabled OK takes no click). A control a pin puts in the sheet goes in
// el, so its click bubbles through the sheet's own listener (onScrimClick on
// #pd-scrim).
function sheetParts(doc, scrim) {
    const made = openSheetEl(doc);
    const el = made || scrim;
    return {
        el: el,
        open: !!made || scrim.classList.contains('active'),
        status: made ? findIn(made, '[data-layer-status]')[0] : null,
        ok() {
            if (made) { findIn(made, '[data-layer-ok]')[0].click(); return; }
            const save = makeElement('');
            save.dataset.act = 'sheet-ok';
            scrim.appendChild(save);
            bubble(save, 'click', doc);
        },
    };
}

// ── the shared modules the page imports ──────────────────────────────────────
//
// loadShared runs the shared modules the page imports (its list) as the page
// imports them, each one's imports bound to the ones loaded before it;
// notice.js's toast is what the caller passes (here a recorder). It returns
// every export.
const SHARED_DIR = path.join(SRC_DIR, '..', '..', '..', '..', '..', 'shared');
function loadShared(deps) {
    const mods = { 'notice.js': { toast: deps.toast } };
    for (const file of ['dom.js', 'layer.js', 'http.js', 'picker.js', 'node-picker.js', 'part-picker.js', 'esc.js', 'exceptions.js', 'set-pick.js', 'settings.js',
        'count.js', 'count-words.js']) {
        const names = [];
        const binds = [];
        const src = fs.readFileSync(path.join(SHARED_DIR, file), 'utf8')
            .replace(/^import\s*\{([^}]*)\}\s*from\s*'\/static\/shared\/([\w.-]+)';[ \t]*$/gm, (m, list, from) => {
                // `a as b` is `a: b` in a destructuring pattern.
                binds.push('const {' + list.replace(/\b([\w$]+)\s+as\s+([\w$]+)/g, '$1: $2') + '} = __mods[' + JSON.stringify(from) + '];');
                return '';
            })
            .replace(/^export\s+(async\s+function|function|const|let|class)\s+([A-Za-z_$][\w$]*)/gm, (m, kw, name) => { names.push(name); return kw + ' ' + name; });
        mods[file] = vm.runInThisContext('(function (__mods) {' + binds.join(' ') + src + '\nreturn { ' + names.join(', ') + ' };\n})',
            { filename: file })(mods);
    }
    return Object.assign({}, mods['dom.js'], mods['layer.js'], mods['http.js'], mods['picker.js'], mods['node-picker.js'], mods['part-picker.js'],
        mods['exceptions.js'], mods['set-pick.js'], mods['settings.js'], mods['count.js'], mods['count-words.js']);
}

// The scene network and route model the page imports, loaded once the way a
// browser's module map loads them (shared/testdata/js/shared-modules.js).
const SCENE_NET = require(path.join(SHARED_DIR, 'testdata', 'js', 'shared-modules.js')).realm()('scene-net.js');

// ── the page, booted for real ────────────────────────────────────────────────

function loadPage(loadOpts) {
    loadOpts = loadOpts || {};
    // The model is the real one; openUsePreset only draws, but selectStyle and
    // drawBar run the model for real on the way to the click.
    const modelSrc = fs.readFileSync(
        path.join(SRC_DIR, '..', '..', 'operator-station', 'composer-model.js'), 'utf8');
    const modelFactory = vm.runInThisContext(
        '(function(module, exports, console){' + modelSrc + '\nreturn module.exports;})',
        { filename: 'composer-model.js' });
    const modelMod = { exports: {} };
    const ComposerModel = modelFactory(modelMod, modelMod.exports, console);

    const escSrc = fs.readFileSync(
        path.join(SRC_DIR, '..', '..', '..', '..', '..', 'shared', 'esc.js'), 'utf8');
    const escFactory = vm.runInThisContext(
        '(function(module, exports, console){' +
        escSrc.replace(/^import .*$/gm, '').replace(/export\s+function\s+esc\(/, 'function esc(') +
        '\nreturn { esc };})',
        { filename: 'esc.js' });
    const esc = escFactory({}, {}, console).esc;

    const root = makeElement('pd-root');
    const pop = makeElement('pd-pop');
    const bar = makeElement('pd-bar');
    const scrim = makeElement('pd-scrim');
    // A pin that reads the scrim's inputs wires them before boot, since a
    // deep-linked sheet is drawn (and its listeners bound) during it.
    if (loadOpts.onScrim) loadOpts.onScrim(scrim);
    const main = makeElement('pd-main');
    root.appendChild(main);

    const pageData = makeElement('page-data');
    pageData.dataset = {
        processes: JSON.stringify(loadOpts.processes || [{ id: 1, name: 'Press 1', group_id: 0, active_style_id: 1, flow_composer_enabled: loadOpts.gateOff ? false : true }]),
        processGroups: '[]',
        styles: JSON.stringify(loadOpts.styles || [{ id: 1, process_id: 1, name: 'Style A' }]),
        stations: JSON.stringify(loadOpts.stations || []),
        stationNodes: JSON.stringify(loadOpts.stationNodes || {}),
        loaderGaps: '[]',
        activeProcessId: '1',
    };

    const byId = {
        'page-data': pageData,
        'pd-root': root,
        'pd-pop': pop,
        'pd-bar': bar,
        'pd-scrim': scrim,
    };
    Object.assign(byId, loadOpts.extraIds || {});

    for (const k of Object.keys(byId)) byId[k]._static = true;
    const body = makeElement('');
    body._static = true;
    const doc = {
        readyState: 'complete',
        body: body,
        activeElement: null,
        listeners: {},
        // What the layer builds (its sheets, its question) is a real tree on
        // the body; the page's own markup stays a string.
        createElement: tag => madeElement(tag),
        createTextNode: t => textNode(t),
        getElementById: id => byId[id] || (typeof id === 'string' ? findIn(body, '#' + id)[0] || null : null),
        addEventListener(type, fn) { (doc.listeners[type] = doc.listeners[type] || []).push(fn); },
        querySelector: () => null,
        querySelectorAll: sel => (loadOpts.docQSA ? loadOpts.docQSA(sel) : []),
    };

    const win = {
        innerWidth: 1280,
        innerHeight: 800,
        // #tab=flows by default: these pins drive the Styles tab, and a fixture
        // process that cannot run yet would otherwise open on Setup.
        location: { search: loadOpts.search || '?process=1', hash: loadOpts.hash || '#tab=flows' },
        ComposerModel,
        addEventListener: () => {},
        // THE ADDRESS BAR IS UNDER TEST in the navigation pin, so boot records
        // every replaceState the page mints, and the pins read the list back.
        history: { replaceState: (st, title, url) => { win.replaceStates.push(String(url)); } },
        replaceStates: [],
    };
    // The generated flowspec block, the one the page loads beside it, for the
    // pins that read which fields a mode requires and what each is called.
    if (loadOpts.flowspec) {
        const fsSrc = fs.readFileSync(
            path.join(SRC_DIR, '..', '..', 'operator-station', 'flowspec-data.js'), 'utf8');
        vm.runInThisContext('(function(window){' + fsSrc + '\n})', { filename: 'flowspec-data.js' })(win);
    }

    const COMPOSER = (loadOpts.composer) || {
        styles: [{
            id: 1, name: 'Style A',
            claims: [{
                core_node_name: 'PLN_01', swap_mode: 'single_robot', payload_code: 'PART-A',
                inbound_source: 'SMN_010', outbound_destination: 'DN_001',
            }],
            parts: ['PART-A'],
            advanced: {},
        }],
        routing: [
            { core_node_name: 'SMN_010', role: 'source', label: 'SMN_010', enabled: true, sequence: 1 },
            { core_node_name: 'DN_001', role: 'destination', label: 'DN_001', enabled: true, sequence: 2 },
        ],
        presets: [{ id: 7, name: 'Two up', where: 'from Style A' }],
        palette: ['PART-A'],
        cell: { positions: [{ core_node_name: 'PLN_01', kind: 'front', sequence: 1 }], groups: {} },
    };

    global.window = win;
    global.document = doc;
    // THE ONE OVERLAY STACK, real (shared/layer.js), and the HTTP door, whose
    // notices are recorded (win.notices), not drawn. A sheet opens on the
    // layer: #pd-scrim for Advanced and the apply modal, the layer's shell on
    // the body for every other (openSheetEl). A pin that opens no sheet keeps
    // a thrower, so one that opens fails loudly.
    win.notices = [];
    const shared = loadShared({ toast: (message, level, o) => { win.notices.push({ message, level, opts: o }); } });
    const noopModal = () => { throw new Error('the scrim must not open in this pin'); };
    const guard = fn => (loadOpts.allowSheet ? fn : noopModal);
    const layer = {
        openLayer: shared.openLayer, closeLayer: shared.closeLayer, layerDepth: shared.layerDepth,
        openSheet: guard(o => {
            // A field a pin wired (wireSheet) is what the sheet answers for it.
            const h = shared.openSheet(o);
            const own = h.el.querySelector;
            h.el.querySelector = sel => {
                const wired = scrim._sheetFields || {};
                const m = /^\[data-f="([^"]+)"\]$/.exec(sel);
                return m && wired[m[1]] ? wired[m[1]] : own(sel);
            };
            scrim._lastSheetStatus = findIn(h.el, '[data-layer-status]')[0];
            return h;
        }),
        showModal: guard(shared.showModal), hideModal: guard(shared.hideModal),
    };
    Object.assign(global, layer, {
        send: shared.send, createPicker: shared.createPicker,
        nodePicker: shared.nodePicker, nodeSource: shared.nodeSource, nodeWhy: shared.nodeWhy,
        partPicker: shared.partPicker, partSource: shared.partSource,
        mountPicker: shared.mountPicker, nodeRows: shared.nodeRows, createSetPick: shared.createSetPick,
        exceptionList: shared.exceptionList, countOf: shared.countOf, settingsPage: shared.settingsPage,
        typedNote: shared.typedNote, uopRatio: shared.uopRatio,
    });
    // The sheets' writes build their bodies through the real body module.
    win.DesktopBodies = require(path.join(SRC_DIR, 'desktop-bodies.js'));
    Object.assign(global, { esc });
    Object.assign(win, { esc });
    // The plant-local time formats the page imports from shared/clock.js; the
    // imports are stripped, so the Settings tab's live words read these.
    Object.assign(global, { formatTime: ts => String(ts || ''), formatClock: ts => String(ts || '') });
    // A pin's answer is {ok, status?, json}; the page reads it through the
    // HTTP door (shared/http.js), which reads text() and a status, so each
    // answer is given both, from what the pin said.
    const asRead = r => Promise.resolve(r).then(res => {
        const status = res.status !== undefined ? res.status : (res.ok ? 200 : 404);
        const text = res.text || (async () => { const b = await res.json(); return b === undefined ? '' : JSON.stringify(b); });
        return Object.assign({ headers: { get: () => null }, redirected: false, url: '' }, res, { status: status, text: text });
    });
    global.fetch = (url, init) => {
        if (loadOpts.fetch) {
            const r = loadOpts.fetch(url, init);
            if (r) return asRead(r);
        }
        if (/\/api\/processes\/1\/composer$/.test(url)) {
            return asRead({ ok: true, json: async () => COMPOSER });
        }
        return asRead({ ok: false, json: async () => ({}) });
    };

    // schedulePreview must not fire: this pin is about the click, and a timer
    // landing mid-test would redraw the tab under it.
    global.setTimeout = () => 0;
    global.clearTimeout = () => {};
    // A pin that drives the preview keeps the timers instead: the page's own
    // schedulePreview hands runPreview here, and the pin runs it when it wants
    // the request on the wire.
    if (loadOpts.timers) global.setTimeout = fn => loadOpts.timers.push(fn);
    global.requestAnimationFrame = () => {};
    // The rail's re-read runs on an interval; a pin that drives it collects
    // the callback and runs it when it wants the read on the wire.
    global.setInterval = fn => { if (loadOpts.intervals) loadOpts.intervals.push(fn); return 0; };
    global.CSS = { escape: s => String(s).replace(/[^a-zA-Z0-9_-]/g, c => '\\' + c) };
    // The picture is stubbed to fail loudly if it ever runs: the pin's path
    // draws the bar but never the picture (no #pd-svg exists).
    global.renderFlowPicture = () => { throw new Error('drawPicture must not run in this pin'); };
    // The row words are the table's (front/back under a position), so they
    // are read whenever the table draws; a stub cell has no rows to name.
    global.pictureRows = () => ({});
    global.sentencesFromModel = () => { throw new Error('sentencesFromModel must not run in this pin'); };
    global.relationPlacement = () => { throw new Error('relationPlacement must not run in this pin'); };
    global.moduleOf = () => { throw new Error('moduleOf must not run in this pin'); };
    // The key-route walk's route model is the real one (shared/scene-net.js),
    // as the page imports it.
    global.sceneRoute = SCENE_NET.sceneRoute;
    win.pictureCalls = [];
    win.pictureViews = [];
    if (loadOpts.realPicture) {
        // The picture pins draw for real: operator-flow.js's own renderer,
        // row words, sentences and module membership, so what the page sizes
        // its frame from is the height the picture itself reported.
        const flow = loadFlow();
        global.renderFlowPicture = (view, opts) => {
            const markup = flow.renderFlowPicture(view, opts);
            win.pictureCalls.push(opts);
            win.pictureViews.push(view);
            return markup;
        };
        global.pictureRows = flow.pictureRows;
        global.sentencesFromModel = flow.sentencesFromModel;
        global.relationPlacement = flow.relationPlacement;
        global.moduleOf = flow.moduleOf;
    }

    let src = fs.readFileSync(path.join(SRC_DIR, 'processes-desktop.js'), 'utf8');
    src = src.replace(/^import[\s\S]*?from\s+'[^']+';\s*$/gm, '');
    // THE COMPOSER STACK'S import()s (loadStack) answer with this harness's
    // globals: the module a name is read from is the global of that name, as
    // the static imports' names are.
    src = src.replace(/\bimport\(('[^']+')\)/g, '__import($1)');
    global.__import = () => Promise.resolve(new Proxy({}, { get: (_, k) => global[k] }));
    src = src.replace(/^export\s*\{[^}]*\};?\s*$/m, '');
    // Each load gets its own function scope: the page declares top-level
    // consts (M, B, S, POPOVER_ACTS…) and this pin loads it twice.
    vm.runInThisContext('(function(){\n' + src + '\n})();',
        { filename: 'processes-desktop.js' });

    return { root, pop, bar, main, doc, win, scrim, sheet: () => sheetParts(doc, scrim) };
}

// operator-flow.js in its own context: the flow module's imports stripped and
// its station helpers stubbed, the model beside it on window so
// sentencesFromModel reads the same api the page does. No scene-geom.js:
// operator-flow.js does not import it, and neither file names any of its
// exports.
function loadFlow() {
    const dir = path.join(SRC_DIR, '..', '..', 'operator-station');
    const ctx = {
        console, Math, Set, Number, isFinite, JSON, Object, Array,
        document: { getElementById() { return null; } },
        window: { location: { hash: '' } },
        el() { return {}; },
        esc(s) { return String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;'); },
        getView() { return null; },
    };
    vm.createContext(ctx);
    vm.runInContext(fs.readFileSync(path.join(dir, 'composer-model.js'), 'utf8'), ctx);
    const raw = fs.readFileSync(path.join(dir, 'operator-flow.js'), 'utf8');
    const src = raw.replace(/^import[^;]+;\s*/mg, '').replace(/^export /mg, '');
    vm.runInContext(src + '\n__out = { renderFlowPicture, pictureRows, sentencesFromModel, relationPlacement, ' +
        'moduleOf: typeof moduleOf === "function" ? moduleOf : undefined };', ctx);
    return ctx.__out;
}

// A press tall enough to wrap at a 600 px frame: four single-robot positions
// and a press index with its on-deck partner — five modules, two to a row.
const TALL_COMPOSER = {
    styles: [{
        id: 1, name: 'Style A',
        claims: ['PLN_01', 'PLN_02', 'PLN_03', 'PLN_04'].map(n => ({
            core_node_name: n, swap_mode: 'single_robot', payload_code: 'PART-A',
            inbound_source: 'SMN_010', outbound_destination: 'DN_001',
        })).concat([{
            core_node_name: 'PLN_05', swap_mode: 'two_robot_press_index', payload_code: 'PART-A',
            paired_core_node: 'PLN_06', inbound_source: 'SMN_010', outbound_destination: 'DN_001',
        }]),
        parts: ['PART-A'],
        advanced: {},
    }],
    routing: [
        { core_node_name: 'SMN_010', role: 'source', label: 'SMN_010', enabled: true, sequence: 1 },
        { core_node_name: 'DN_001', role: 'destination', label: 'DN_001', enabled: true, sequence: 2 },
    ],
    presets: [],
    palette: ['PART-A'],
    cell: {
        positions: ['PLN_01', 'PLN_02', 'PLN_03', 'PLN_04', 'PLN_05', 'PLN_06'].map((n, i) => ({
            core_node_name: n, kind: n === 'PLN_06' ? 'back' : 'front', sequence: i + 1,
        })),
        groups: {},
    },
};

// The frame and the svg in it, as drawFlows writes them: .pd-pic laid out
// `width` px wide, #pd-svg inside it with its attributes recorded.
function pictureFrame(width) {
    const pic = makeElement('');
    pic.classList.add('pd-pic');
    pic.clientWidth = width;
    const svg = makeElement('pd-svg');
    svg.attrs = {};
    svg.setAttribute = (k, v) => { svg.attrs[k] = String(v); };
    svg.getAttribute = k => (k in svg.attrs ? svg.attrs[k] : null);
    pic.appendChild(svg);
    return { pic, svg };
}

// drawFlows writes the button as: <button class="pd-btn" data-act="use-preset">
function addUsePresetButton(main) {
    const btn = makeElement('');
    btn.classList.add('pd-btn');
    btn.dataset.act = 'use-preset';
    main.appendChild(btn);
    return btn;
}

const drain = () => new Promise(r => setImmediate(r));

let doc0 = null;
const realLoad = loadPage;
loadPage = function (...args) {
    const ctx = realLoad(...args);
    doc0 = global.document;
    return ctx;
};

async function mainAsync() {
    // ── a real click on Use a preset leaves the menu open ───────────────────
    {
        const { root, pop, main } = loadPage();
        await drain();
        await drain();
        if (!root.listeners.click || !root.listeners.click.length) {
            throw new Error('boot installed no click listener on #pd-root');
        }
        if (!doc0.listeners.click || !doc0.listeners.click.length) {
            throw new Error('boot installed no document-level closer');
        }
        const btn = addUsePresetButton(main);
        bubble(btn, 'click', doc0);
        if (pop.hidden !== false) {
            throw new Error('the popover is hidden after the click — the document-level closer ' +
                'hid it before paint, because the act does not stop the event');
        }
        // The recipes are the shared picker's rows, one per recipe.
        if (!/class="picker-row"/.test(pop.innerHTML) || !/Two up/.test(pop.innerHTML)) {
            throw new Error('the popover does not name the cell\'s presets: ' + pop.innerHTML);
        }
        checks++;
        console.log('ok: a click on Use a preset opens the preset list and it survives the bubble');
    }

    // ── the closer still closes: a click genuinely outside the popover ──────
    {
        const { root, pop, main, doc } = loadPage();
        await drain();
        await drain();
        const btn = addUsePresetButton(main);
        bubble(btn, 'click', doc);
        if (pop.hidden !== false) throw new Error('setup: the popover should be open here');
        bubble(main, 'click', doc);   // a click with no popover act behind it
        if (pop.hidden !== true) {
            throw new Error('the document-level closer no longer closes a click outside the popover');
        }
        checks++;
        console.log('ok: a click outside the popover still closes it');
    }

    // ── navigation: one replaceState per navigation ─────────────────────────
    {
        const { main, doc, win } = loadPage();
        await drain();
        await drain();
        win.replaceStates.length = 0;   // boot's own write is not the pin
        // A click on a style row lands on that flow and the URL says which.
        const styleRow = makeElement('');
        styleRow.dataset.style = '1';
        main.appendChild(styleRow);
        bubble(styleRow, 'click', doc);
        if (win.replaceStates.length !== 1 || win.replaceStates[0] !== '?process=1#style=1') {
            throw new Error('a style click must mint exactly one "?process=1#style=1", got ' +
                JSON.stringify(win.replaceStates));
        }
        // A tab click restates the tab.
        const tabBtn = makeElement('');
        tabBtn.dataset.tab = 'screens';
        main.appendChild(tabBtn);
        bubble(tabBtn, 'click', doc);
        if (win.replaceStates.length !== 2 || win.replaceStates[1] !== '?process=1#tab=screens') {
            throw new Error('a tab click must mint exactly one "?process=1#tab=screens", got ' +
                JSON.stringify(win.replaceStates));
        }
        // Returning to the list drops the state back to the bare path.
        const listBtn = makeElement('');
        listBtn.dataset.act = 'list';
        main.appendChild(listBtn);
        bubble(listBtn, 'click', doc);
        if (win.replaceStates.length !== 3 || win.replaceStates[2] !== '/processes') {
            throw new Error('returning to the list must mint exactly one bare "/processes", got ' +
                JSON.stringify(win.replaceStates));
        }
        checks++;
        console.log('ok: one replaceState per navigation, in the page\'s own vocabulary');
    }

    // ── one-shots: boot-only hash options are consumed, not re-minted ───────
    {
        const { win } = loadPage({ hash: '#style=1;part=PLN_01', allowSheet: true });
        await drain();
        await drain();
        // openProcess's own syncHash is boot's one navigation write; the
        // one-shot (;part=) must be gone from it.
        if (win.replaceStates.length !== 1) {
            throw new Error('boot must mint exactly one replaceState, got ' +
                JSON.stringify(win.replaceStates));
        }
        if (win.replaceStates[0] !== '?process=1#style=1') {
            throw new Error('boot must restate only the durable state, got ' + win.replaceStates[0]);
        }
        checks++;
        console.log('ok: boot-only deep links (;part=) are consumed, never re-minted');
    }

    // ── the Escape rule: the layer's, innermost first ───────────────────────
    // Escape is shared/layer.js's while anything is open on it; the page's own
    // acts only when nothing is (layerDepth() 0). The question over typed work
    // is sheet-stack.txt's; this pin holds the page's half: its popover and
    // its sheet are entries on the stack, the popover first.
    {
        const { pop, main, doc, sheet } = loadPage({ allowSheet: true });
        await drain();
        await drain();
        const escapeKey = () => {
            const ev = { type: 'keydown', key: 'Escape', defaultPrevented: false, preventDefault() { this.defaultPrevented = true; } };
            for (const fn of (doc.listeners.keydown || []).slice()) fn(ev);
        };
        // POPOVER FIRST. With a popover open above no sheet at all, Escape
        // closes the popover — and must not need a sheet to exist to do it.
        const btn = addUsePresetButton(main);
        bubble(btn, 'click', doc);
        if (pop.hidden !== false) throw new Error('setup: the popover should be open here');
        if (global.layerDepth() !== 1) throw new Error('the open popover is not an entry on the layer: depth ' + global.layerDepth());
        escapeKey();
        if (pop.hidden !== true) {
            throw new Error('Escape did not close the open popover; the popover arm is not first');
        }
        if (global.layerDepth() !== 0) throw new Error('the closed popover is still on the layer');
        checks++;
        console.log('ok: Escape closes the open popover first, as an entry on the layer');

        // THE SHEET IS AN ENTRY TOO. The Add-group sheet needs no fetch to
        // open; Escape with nothing typed closes it.
        const addBtn = makeElement('');
        addBtn.dataset.act = 'add-group';
        addBtn.closest = function (sel) { return sel === '[data-act]' ? this : null; };
        main.appendChild(addBtn);
        bubble(addBtn, 'click', doc);
        await drain();
        await drain();
        const el = sheet().el;
        if (!el._made || el.innerHTML.indexOf('data-f="name"') < 0) {
            throw new Error('setup: the Add-group sheet should be open on the layer here; sheet: ' + String(el.innerHTML).slice(0, 200));
        }
        escapeKey();
        if (sheet().open) throw new Error('Escape on the Add-group sheet with nothing typed did not close it');
        if (global.layerDepth() !== 0) throw new Error('the closed sheet is still on the layer: depth ' + global.layerDepth());
        checks++;
        console.log('ok: Escape closes a sheet with nothing typed, as an entry on the layer');
    }

    // ── the bar's problem line is the control ────────────────────────────────
    {
        // A claim whose choreography is unset puts the style's own position
        // under a swap_mode finding: the bar reads BLOCKED and its first
        // finding names PLN_01 — a node the engineer can go to.
        const { root, main, doc } = loadPage({
            composer: {
                styles: [{
                    id: 1, name: 'Style A',
                    claims: [{
                        core_node_name: 'PLN_01', swap_mode: null, payload_code: 'PART-A',
                        inbound_source: 'SMN_010', outbound_destination: 'DN_001',
                    }],
                    parts: ['PART-A'],
                    advanced: {},
                }],
                routing: [
                    { core_node_name: 'SMN_010', role: 'source', label: 'SMN_010', enabled: true, sequence: 1 },
                    { core_node_name: 'DN_001', role: 'destination', label: 'DN_001', enabled: true, sequence: 2 },
                ],
                presets: [],
                palette: ['PART-A'],
                cell: { positions: [{ core_node_name: 'PLN_01', kind: 'front', sequence: 1 }], groups: {} },
            },
        });
        await drain();
        await drain();
        await drain();
        await drain();
        const bar = doc.getElementById('pd-bar');
        if (!/>\d+ to fix(?: · showing the first)?</.test(bar.innerHTML)) {
            throw new Error('setup: the bar should read blocked here; bar: ' + bar.innerHTML.slice(0, 200));
        }
        if (!/data-act="bar-goto" data-node="PLN_01"/.test(bar.innerHTML)) {
            throw new Error('the blocked bar does not offer the go-to door on the line that names the position; ' +
                'bar: ' + bar.innerHTML.slice(0, 300));
        }
        // A real click on it: the page selects the position (the same state a
        // card click sets) and scrolls the table row into view. The fake root
        // cannot search a tree, so it is taught this one row — the click
        // itself still walks the page's own closest()/data-act dispatch.
        const line = makeElement('');
        line.dataset.act = 'bar-goto';
        line.dataset.node = 'PLN_01';
        const row = makeElement('');
        row.dataset.row = 'PLN_01';
        row.parentNode = main;
        main.appendChild(row);
        main.appendChild(line);
        const rootQuery = root.querySelector;
        root.querySelector = sel => (sel === '[data-row="PLN_01"]' ? row : (rootQuery ? rootQuery.call(root, sel) : null));
        bubble(line, 'click', doc);
        if (row.lastScroll === undefined) {
            throw new Error('clicking the problem line did not scroll the finding\'s row into view');
        }
        if (row.lastScroll.block !== 'nearest') {
            throw new Error('the row was scrolled with ' + JSON.stringify(row.lastScroll) + ', not nearest');
        }
        checks++;
        console.log('ok: the bar\'s problem line takes you to the finding\'s position');
    }

    // ── a finding with no position is not a control ──────────────────────────
    {
        // The unplaced-part finding has no node: PLN_01 is placed and set up,
        // but the style carries a second part with nowhere to go.
        const { main, doc } = loadPage({
            composer: {
                styles: [{
                    id: 1, name: 'Style A',
                    claims: [{
                        core_node_name: 'PLN_01', swap_mode: 'single_robot', payload_code: 'PART-A',
                        inbound_source: 'SMN_010', outbound_destination: 'DN_001',
                    }],
                    parts: ['PART-A', 'PART-B'],
                    advanced: {},
                }],
                routing: [
                    { core_node_name: 'SMN_010', role: 'source', label: 'SMN_010', enabled: true, sequence: 1 },
                    { core_node_name: 'DN_001', role: 'destination', label: 'DN_001', enabled: true, sequence: 2 },
                ],
                presets: [],
                palette: ['PART-A', 'PART-B'],
                cell: { positions: [{ core_node_name: 'PLN_01', kind: 'front', sequence: 1 }], groups: {} },
            },
        });
        await drain();
        await drain();
        await drain();
        await drain();
        const bar = doc.getElementById('pd-bar');
        if (!/>\d+ to fix(?: · showing the first)?</.test(bar.innerHTML)) {
            throw new Error('setup: the unplaced part should block the bar; bar: ' + bar.innerHTML.slice(0, 200));
        }
        if (/data-act="bar-goto"/.test(bar.innerHTML)) {
            throw new Error('the bar offers a go-to door with no position behind the finding');
        }
        checks++;
        console.log('ok: a finding with no position is not clickable');
    }

    // ── an unplaced part carries its own door off the flow ───────────────────
    {
        // The bar's fix chip was the desktop's only way to take a part that
        // sits on no position out of the style's part set; the part picker's
        // take-off needs a position. The door is on the part itself now, as on
        // the station's strip: the same removePart, an edit to the draft, no
        // request.
        const sent = [];
        const { main, doc } = loadPage({
            composer: {
                styles: [{
                    id: 1, name: 'Style A',
                    claims: [{
                        core_node_name: 'PLN_01', swap_mode: 'single_robot', payload_code: 'PART-A',
                        inbound_source: 'SMN_010', outbound_destination: 'DN_001',
                    }],
                    parts: ['PART-A', 'PART-B'],
                    advanced: {},
                }],
                routing: [
                    { core_node_name: 'SMN_010', role: 'source', label: 'SMN_010', enabled: true, sequence: 1 },
                    { core_node_name: 'DN_001', role: 'destination', label: 'DN_001', enabled: true, sequence: 2 },
                ],
                presets: [],
                palette: ['PART-A', 'PART-B'],
                cell: { positions: [{ core_node_name: 'PLN_01', kind: 'front', sequence: 1 }], groups: {} },
            },
            fetch: url => {
                if (!/\/api\/processes\/1\/composer$/.test(url)) sent.push(url);
                return null;
            },
        });
        await drain();
        await drain();
        await drain();
        await drain();
        const bar = doc.getElementById('pd-bar');
        if (!/data-act="rmpart" data-part="PART-B"[^>]*>Take PART-B off this flow</.test(bar.innerHTML)) {
            throw new Error('the unplaced part has no door off the flow; bar: ' + bar.innerHTML.slice(0, 400));
        }
        if (/data-part="PART-A"/.test(bar.innerHTML)) {
            throw new Error('a placed part was offered a door off the flow; its way out is its position');
        }
        const before = sent.length;
        const door = makeElement('');
        door.dataset.act = 'rmpart';
        door.dataset.part = 'PART-B';
        door.parentNode = main;
        main.appendChild(door);
        bubble(door, 'click', doc);
        if (/data-act="rmpart"/.test(bar.innerHTML)) {
            throw new Error('the part is still offered after its door was taken; bar: ' + bar.innerHTML.slice(0, 400));
        }
        if (/to fix/.test(bar.innerHTML) || /PART-B/.test(bar.innerHTML)) {
            throw new Error('the unplaced-part finding outlived the part; bar: ' + bar.innerHTML.slice(0, 400));
        }
        if (sent.length !== before) {
            throw new Error('taking a part off the draft sent a request: ' + sent.slice(before).join(', '));
        }
        checks++;
        console.log('ok: an unplaced part is taken off the flow from its own door, and only it');
    }

    // ── Settings' Positions box names a position another process holds ──────
    {
        // One position belongs to one process. Settings' set pick greys a live
        // position of ANOTHER process "on <that process>" (its one read of
        // /api/process-nodes), behind "In use by other processes"; every
        // position of this process is in the box, and the screen lines under
        // it say which screen holds what and which are on none.
        const host = pickerHost('sp-st');
        const scrLines = pickerHost('pd-scrlines');
        const fetched = [];
        const ok = body => Promise.resolve({ ok: true, json: async () => body });
        const { root } = loadPage({
            hash: '#tab=settings',
            stations: [
                { id: 10, process_id: 1, name: 'Screen A' },
                { id: 11, process_id: 1, name: 'Screen B' },
            ],
            stationNodes: { '10': ['PLN_01'], '11': ['PLN_02'] },
            extraIds: { 'sp-st': host, 'pd-scrlines': scrLines },
            fetch: url => {
                fetched.push(url);
                if (url === '/api/core-nodes') {
                    // claimed_by: another station claims the node. PLN_04 is
                    // also a position of this process, PLN_06 of none here.
                    const claimed = { PLN_04: 'Line B', PLN_06: 'Line B' };
                    return ok(['PLN_01', 'PLN_02', 'PLN_03', 'PLN_04', 'PLN_05', 'PLN_06']
                        .map(name => Object.assign({ name, node_type: 'PLN' }, claimed[name] ? { claimed_by: claimed[name] } : {})));
                }
                // The routing set reads, so its boxes open.
                if (url === '/api/processes/1/routing-nodes') return ok({ rows: [] });
                if (url === '/api/process-nodes') {
                    return ok([
                        { process_id: 1, core_node_name: 'PLN_01', process_name: 'Press 1', operator_station_id: 10 },
                        { process_id: 1, core_node_name: 'PLN_02', process_name: 'Press 1', operator_station_id: 11 },
                        { process_id: 1, core_node_name: 'PLN_04', process_name: 'Press 1' },
                        { process_id: 2, core_node_name: 'PLN_03', process_name: 'Press 2' },
                    ]);
                }
                return null;
            },
        });
        for (let i = 0; i < 6; i++) await drain();
        if (root.innerHTML.indexOf('<h2>Positions and routing</h2>') < 0) throw new Error('setup: Settings drew no Positions and routing');
        if (root.innerHTML.indexOf('<h2>Screens and positions</h2>') >= 0) throw new Error('a process that is not a loader still draws Screens and positions');
        const pn = fetched.filter(u => u === '/api/process-nodes').length;
        if (pn !== 1) {
            throw new Error('Settings must read /api/process-nodes exactly once for its rows, got ' + pn + ' in ' + JSON.stringify(fetched));
        }
        if (sp.active(host) !== 'positions') throw new Error('the set pick does not open on Positions: ' + sp.active(host));
        const chips = sp.chips(host, 'positions');
        if (JSON.stringify(chips) !== '["PLN_01","PLN_02","PLN_04"]') {
            throw new Error('the Positions box is not every position, each screen\'s then those on none: ' + JSON.stringify(chips));
        }
        if (pk.row(host, 'PLN_03')) throw new Error('a position another process holds is drawn among the free nodes');
        if (pk.row(host, 'PLN_06')) throw new Error('a node another station claims is drawn among the free nodes');
        if (sp.later(host).indexOf('In use by other processes · 2') !== 0) {
            throw new Error('the later fold reads ' + JSON.stringify(sp.later(host)));
        }
        sp.showLater(host);
        // A row is pickable, or greyed (the shell's excluded row), its note or
        // reason beside it.
        const row = name => {
            if (!pk.row(host, name)) throw new Error('no picker row for ' + name + ': ' + host.innerHTML.slice(0, 400));
            return (pk.off(host, name) ? 'greyed: ' : '') + (pk.on(host, name) ? 'ticked: ' : '') + pk.side(host, name);
        };
        const got = {};
        for (const n of ['PLN_01', 'PLN_02', 'PLN_03', 'PLN_04', 'PLN_05', 'PLN_06']) got[n] = row(n);
        const expect = { PLN_01: 'ticked: ', PLN_02: 'ticked: ', PLN_03: 'greyed: on Press 2', PLN_04: 'ticked: ', PLN_05: '', PLN_06: 'greyed: on Line B' };
        if (JSON.stringify(got) !== JSON.stringify(expect)) {
            throw new Error('picker notes wrong: got ' + JSON.stringify(got) + ', want ' + JSON.stringify(expect));
        }
        const lines = plain(scrLines.innerHTML);
        if (lines.indexOf('1 position on no screen: PLN_04') < 0) throw new Error('the screen lines do not say what is on no screen: ' + lines);
        // Two screens: each is its row (screenField) and holds its own
        // position as a chip, and the positions on none are offered to either.
        const rowOf = name => scrLines.innerHTML.split('<div class="pd-sfld pd-scrrow pd-screen">').find(r => r.indexOf('<b>' + name + '</b>') >= 0) || '';
        for (const [name, pos] of [['Screen A', 'PLN_01'], ['Screen B', 'PLN_02']]) {
            const r = rowOf(name);
            if (r.indexOf('<small>1 position · ') < 0 || r.indexOf('<span class="picker-chip">' + pos + '</span>') < 0) {
                throw new Error('the screen lines do not draw ' + name + ' holding ' + pos + ': ' + scrLines.innerHTML);
            }
        }
        for (const want of [
            'data-act="loose-onto" data-station="10">Put them on Screen A</button>',
            'data-act="loose-onto" data-station="11">Put them on Screen B</button>']) {
            if (scrLines.innerHTML.indexOf(want) < 0) throw new Error('the screen lines do not draw ' + want + ': ' + scrLines.innerHTML);
        }
        // A click on a greyed row does nothing. Outside Positions the same
        // node only waits behind the fold: it can be picked, and is not greyed.
        // (PLN_06, which another station claims, is held the same way in both.)
        for (const n of ['PLN_03', 'PLN_06']) {
            pk.row(host, n).click();
            if (sp.chips(host, 'positions').indexOf(n) >= 0) throw new Error('a click picked the greyed ' + n + ' into Positions');
        }
        sp.open(host, 'staging');
        if (sp.active(host) !== 'staging') throw new Error('the staging box did not open: ' + sp.active(host));
        if (sp.later(host).indexOf('In use by other processes · 2') !== 0) {
            throw new Error('outside Positions the later fold reads ' + JSON.stringify(sp.later(host)));
        }
        for (const n of ['PLN_03', 'PLN_06']) {
            if (pk.off(host, n)) throw new Error(n + ' is greyed outside Positions: ' + pk.side(host, n));
        }
        for (const n of ['PLN_03', 'PLN_06']) {
            pk.row(host, n).click();
            if (sp.chips(host, 'staging').indexOf(n) < 0) throw new Error(n + ' cannot be picked outside Positions');
            sp.drop(host, 'staging', n);
        }
        checks++;
        console.log('ok: Settings\' Positions box greys another process\'s position "on <process>" behind "In use by other processes", from one read');
    }

    // ── Settings' Positions box says which position Core did not take ───────
    {
        // A position of this process Core refused (refused_holder: another
        // station holds the node) stays ticked, so it can be taken off, and
        // says who holds it. One another station also claims that Core took
        // (a double claim made before Core refused a second) says nothing. A
        // position refused at another station's position, on no screen and
        // in no flow, comes with refused_holder alone (claimed_by names
        // claims) and says the same: this box is the one place it shows.
        const host = pickerHost('sp-st');
        const ok = body => Promise.resolve({ ok: true, json: async () => body });
        loadPage({
            hash: '#tab=settings',
            stations: [{ id: 10, process_id: 1, name: 'Screen A' }],
            stationNodes: { '10': ['PLN_01', 'PLN_02'] },
            extraIds: { 'sp-st': host, 'pd-scrlines': pickerHost('pd-scrlines') },
            fetch: url => {
                if (url === '/api/core-nodes') {
                    return ok([{ name: 'PLN_01', node_type: 'PLN', claimed_by: 'Line B', refused_holder: 'Line B' },
                        { name: 'PLN_02', node_type: 'PLN', claimed_by: 'Line B' }, { name: 'PLN_03', node_type: 'PLN' },
                        { name: 'PLN_04', node_type: 'PLN', refused_holder: 'Line B' }]);
                }
                if (url === '/api/processes/1/routing-nodes') return ok({ rows: [] });
                if (url === '/api/process-nodes') {
                    return ok([
                        { process_id: 1, core_node_name: 'PLN_01', process_name: 'Press 1', operator_station_id: 10 },
                        { process_id: 1, core_node_name: 'PLN_02', process_name: 'Press 1', operator_station_id: 10 },
                        { process_id: 1, core_node_name: 'PLN_04', process_name: 'Press 1' },
                    ]);
                }
                return null;
            },
        });
        for (let i = 0; i < 6; i++) await drain();
        const got = {};
        for (const n of ['PLN_01', 'PLN_02', 'PLN_03', 'PLN_04']) {
            if (!pk.row(host, n)) throw new Error('no picker row for ' + n + ': ' + host.innerHTML.slice(0, 400));
            got[n] = (pk.off(host, n) ? 'greyed: ' : '') + (pk.on(host, n) ? 'ticked: ' : '') + pk.side(host, n);
        }
        const expect = { PLN_01: 'ticked: not taken by Core: claimed by Line B', PLN_02: 'ticked: ', PLN_03: '',
            PLN_04: 'ticked: not taken by Core: claimed by Line B' };
        if (JSON.stringify(got) !== JSON.stringify(expect)) {
            throw new Error('picker notes wrong: got ' + JSON.stringify(got) + ', want ' + JSON.stringify(expect));
        }
        checks++;
        console.log('ok: Settings\' Positions box says which position Core did not take, and who holds it');
    }

    // ── Settings says which removed position the server had to keep ─────────
    // A screen's positions save as a set-to; a removed position with an active
    // order is disabled and kept on the screen, named in `kept`, and the save
    // says so on Settings' notice: a bare "Saved" would leave the engineer
    // believing the position was gone.
    async function saveScreenWithReply(reply) {
        const box = pickerHost('sp-st');
        const puts = [];
        const ok = body => Promise.resolve({ ok: true, json: async () => body });
        const { root } = loadPage({
            hash: '#tab=settings',
            stations: [{ id: 10, process_id: 1, name: 'Screen A', enabled: true }],
            stationNodes: { '10': ['PLN_01', 'PLN_02'] },
            extraIds: { 'sp-st': box },
            fetch: (url, init) => {
                const method = (init && init.method) || 'GET';
                // Nothing names PLN_02, so the removal goes through on the first Save.
                if (url === '/api/operator-stations/10/claimed-nodes/impact') return ok({ warning: '' });
                if (url === '/api/operator-stations/10/claimed-nodes') {
                    if (method === 'PUT') {
                        puts.push(JSON.parse(init.body));
                        return ok(reply);
                    }
                    return ok(['PLN_01', 'PLN_02']);
                }
                if (url === '/api/core-nodes') {
                    return ok(['PLN_01', 'PLN_02'].map(name => ({ name, node_type: 'PLN' })));
                }
                if (url === '/api/process-nodes') return ok([]);
                return null;
            },
        });
        for (let i = 0; i < 6; i++) await drain();
        // The engineer takes PLN_02 out of the Positions box with its chip's
        // ×, then Save: the screen that held it is written without it.
        for (let i = 0; i < 4; i++) await drain();
        sp.drop(box, 'positions', 'PLN_02');
        for (let i = 0; i < 2; i++) await drain();
        const save = findIn(root, '[data-set="save"]')[0];
        if (!save || save.disabled) throw new Error('setup: Save is not there to press after the ×');
        save.click();
        // The save, then its one read-back (afterSettingsSave): several round trips.
        for (let i = 0; i < 30; i++) await drain();
        if (puts.length !== 1 || JSON.stringify(puts[0]) !== JSON.stringify({ nodes: ['PLN_01'] })) {
            throw new Error('setup: the positions PUT was not sent as expected: ' + JSON.stringify(puts));
        }
        const m = root.innerHTML.match(/<div class="pd-notice">([^<]*)<\/div>/);
        return m ? m[1] : '';
    }

    {
        const said = await saveScreenWithReply({ status: 'ok', kept: ['PLN_02'] });
        const want = 'Saved. PLN_02 stays on this screen until its active order finishes.';
        if (said !== want) throw new Error('notice: got ' + JSON.stringify(said) + ', want ' + JSON.stringify(want));
        checks++;
        console.log('ok: a kept position is named on Settings\' notice after the save');
    }

    {
        const said = await saveScreenWithReply({ status: 'ok', kept: ['PLN_02', 'PLN_05'] });
        const want = 'Saved. PLN_02, PLN_05 stay on this screen until their active orders finish.';
        if (said !== want) throw new Error('two kept positions: notice ' + JSON.stringify(said) + ', want ' + JSON.stringify(want));
        checks++;
        console.log('ok: several kept positions are named together in one sentence');
    }

    {
        const said = await saveScreenWithReply({ status: 'ok', kept: [] });
        if (said) throw new Error('a save that kept nothing said ' + JSON.stringify(said));
        checks++;
        console.log('ok: a save that kept nothing says nothing more than "Saved"');
    }

    {
        const said = await saveScreenWithReply({ status: 'ok' });
        if (said) throw new Error('a reply without kept said ' + JSON.stringify(said));
        checks++;
        console.log('ok: a reply without kept says nothing more than "Saved"');
    }

    // ── taking a position off a screen names what it orphans first ──────────
    // Before anything is written, the save asks what still names the positions
    // (POST …/claimed-nodes/impact); a warning is shown and the save waits for
    // a second Save, a warning and not a refusal. Nothing to warn about and
    // the save goes straight through.
    async function removeFromScreen(preview, saves) {
        const box = pickerHost('sp-st');
        const puts = [];
        const previews = [];
        const ok = body => Promise.resolve({ ok: true, json: async () => body });
        const { root } = loadPage({
            hash: '#tab=settings',
            stations: [{ id: 10, process_id: 1, name: 'Screen A', enabled: true }],
            stationNodes: { '10': ['PLN_01', 'PLN_02'] },
            extraIds: { 'sp-st': box },
            fetch: (url, init) => {
                const method = (init && init.method) || 'GET';
                if (url === '/api/operator-stations/10/claimed-nodes/impact' && method === 'POST') {
                    previews.push(JSON.parse(init.body));
                    return ok(preview);
                }
                if (url === '/api/operator-stations/10/claimed-nodes') {
                    if (method === 'PUT') {
                        puts.push(JSON.parse(init.body));
                        return ok({ status: 'ok', kept: [] });
                    }
                    return ok(['PLN_01', 'PLN_02']);
                }
                if (url === '/api/core-nodes') {
                    return ok(['PLN_01', 'PLN_02'].map(name => ({ name, node_type: 'PLN' })));
                }
                if (url === '/api/process-nodes') return ok([]);
                return null;
            },
        });
        for (let i = 0; i < 10; i++) await drain();
        sp.drop(box, 'positions', 'PLN_02');
        for (let i = 0; i < 2; i++) await drain();
        const save = findIn(root, '[data-set="save"]')[0];
        const after = [];
        for (let s = 0; s < saves; s++) {
            save.click();
            for (let i = 0; i < 30; i++) await drain();
            after.push({ puts: puts.length, refusal: (findIn(root, '.set-refusal')[0] || {}).textContent || '' });
        }
        return { after, previews };
    }

    {
        const warning = 'Removing PLN_02 leaves recipe "Two up" and style "Style A" (the active style) naming ' +
            'a position this process no longer has. Save again to remove it anyway.';
        const { after, previews } = await removeFromScreen({ warning }, 2);
        if (previews.length < 1 || JSON.stringify(previews[0]) !== JSON.stringify({ nodes: ['PLN_01'] })) {
            throw new Error('a save taking PLN_02 off the screen did not ask what names it first: ' + JSON.stringify(previews));
        }
        // Said on the bar, once: the server's sentence already ends with what to do.
        if (after[0].puts !== 0 || after[0].refusal !== 'Not saved. ' + warning) {
            throw new Error('the first Save wrote before warning, or did not say the warning on the bar: ' + JSON.stringify(after[0]));
        }
        if (after[1].puts !== 1 || after[1].refusal) {
            throw new Error('a second Save after the warning did not take the position off: ' + JSON.stringify(after[1]));
        }
        checks++;
        console.log('ok: taking off a position a recipe names shows the recipe by name, and a second Save confirms it');
    }

    {
        const { after } = await removeFromScreen({ warning: '' }, 1);
        if (after[0].puts !== 1 || after[0].refusal) {
            throw new Error('a position nothing names was not taken off on the first Save, or warned: ' + JSON.stringify(after[0]));
        }
        checks++;
        console.log('ok: taking off a position nothing names goes through without a warning');
    }

    // ── selection: a card finds its row, a second click or Escape lets go ───
    // A card click selects the position and scrolls its table row into view,
    // as the bar's problem line does; the selected card clicked again, or
    // Escape with nothing else open, clears it. The stub keeps appended
    // elements, so the pin reads the selection off the markup drawFlows wrote.
    function selectionRig() {
        // The headings' sticky strip, 43 px tall — the height it renders at
        // 1280 with its two-line headings — and the bar, 57. The main column
        // is the scroller both of them sit over.
        const head = makeElement('pd-poshead');
        head.offsetHeight = 43;
        const ctx = loadPage({ extraIds: { 'pd-poshead': head } });
        ctx.bar.offsetHeight = 57;
        const { root, main } = ctx;
        ctx.box = main;
        const svg = makeElement('pd-svg');
        main.appendChild(svg);
        const card = makeElement('');
        card.dataset.pos = 'PLN_01';
        svg.appendChild(card);
        const row = makeElement('');
        row.dataset.row = 'PLN_01';
        main.appendChild(row);
        const rootQuery = root.querySelector;
        root.querySelector = sel => (sel === '[data-row="PLN_01"]' ? row
            : sel === '.pd-main' ? main
                : (rootQuery ? rootQuery.call(root, sel) : null));
        const selected = () => /class="selrow" data-row="PLN_01"/.test(root.innerHTML);
        const escapeKey = () => {
            { const ev = escapeEvent(); for (const fn of (ctx.doc.listeners.keydown || []).slice()) fn(ev); }
        };
        return Object.assign(ctx, { card, row, selected, escapeKey });
    }

    {
        const { card, row, box, doc, selected } = selectionRig();
        await drain();
        await drain();
        if (selected()) throw new Error('setup: nothing should be selected at load');
        bubble(card, 'click', doc);
        if (!selected()) throw new Error('a card click did not select its position\'s row');
        if (row.lastScroll === undefined || row.lastScroll.block !== 'nearest') {
            throw new Error('a card click did not scroll its row into view (nearest); got ' +
                JSON.stringify(row.lastScroll));
        }
        // The headings stick to the top of the main column and the bar to its
        // foot, so a row brought into view at either edge of the column would
        // land under one of them: the column reserves both heights before the
        // row is scrolled to.
        if (box.style.scrollPaddingTop !== '43px' || box.style.scrollPaddingBottom !== '57px') {
            throw new Error('a card click scrolled its row without reserving the 43 px sticky header ' +
                'and the 57 px bar on the main column; scroll-padding was ' +
                JSON.stringify([box.style.scrollPaddingTop, box.style.scrollPaddingBottom]));
        }
        bubble(card, 'click', doc);
        if (selected()) throw new Error('a second click on the selected card did not deselect it');
        checks++;
        console.log('ok: a card click selects and scrolls its row into view below the header; a second click lets go');
    }

    {
        const { row, doc, selected } = selectionRig();
        await drain();
        await drain();
        bubble(row, 'click', doc);
        if (!selected()) throw new Error('a row click did not select the row');
        bubble(row, 'click', doc);
        if (selected()) throw new Error('a second click on the selected row did not deselect it');
        checks++;
        console.log('ok: a second click on the selected row lets go');
    }

    {
        const { card, main, pop, doc, selected, escapeKey } = selectionRig();
        await drain();
        await drain();
        bubble(card, 'click', doc);
        if (!selected()) throw new Error('setup: the card click should have selected');
        // The popover is innermost: Escape closes it and keeps the selection.
        const btn = addUsePresetButton(main);
        bubble(btn, 'click', doc);
        if (pop.hidden !== false) throw new Error('setup: the popover should be open here');
        escapeKey();
        if (pop.hidden !== true) throw new Error('Escape did not close the popover first');
        if (!selected()) throw new Error('the Escape that closed the popover also dropped the selection');
        escapeKey();
        if (selected()) throw new Error('Escape with nothing else open did not deselect');
        checks++;
        console.log('ok: Escape closes the popover first, then lets go of the selection');
    }

    // ── the frame takes the picture's own height ────────────────────────────
    //
    // The picture lays out at the frame's width and reports how tall that
    // made it. The svg is that tall and the viewBox says the same, so the
    // drawing is 1:1 — never a fixed band the picture is squeezed into.
    {
        const { pic, svg } = pictureFrame(600);
        const { root, win } = loadPage({ composer: TALL_COMPOSER, extraIds: { 'pd-svg': svg }, realPicture: true });
        await drain();
        await drain();
        const call = win.pictureCalls[win.pictureCalls.length - 1];
        if (!call) throw new Error('setup: the page never drew the picture');
        const h = call.height;
        if (!(h > 430)) throw new Error('setup: the fixture should wrap past a 430 px band; the picture reported ' + h);
        if (!call.frame || call.frame.w !== pic.clientWidth) {
            throw new Error('the picture was laid out at ' + JSON.stringify(call.frame) +
                ', not the frame\'s ' + pic.clientWidth + ' px width');
        }
        if (svg.attrs.viewBox !== '0 0 600 ' + h) {
            throw new Error('the viewBox is "' + svg.attrs.viewBox + '" — want "0 0 600 ' + h +
                '", the height the picture reported');
        }
        if (svg.attrs.height !== String(h) || svg.attrs.width !== '600') {
            throw new Error('the svg is ' + svg.attrs.width + 'x' + svg.attrs.height +
                ' — want 600x' + h + ', the picture\'s own size');
        }
        if (/pd-legend/.test(root.innerHTML)) {
            throw new Error('the page still draws a fixed two-robot legend beside the picture\'s own');
        }
        if (!/class="lg"/.test(svg.innerHTML)) throw new Error('the picture drew no legend of its own');
        checks++;
        console.log('ok: the svg is the size the picture reported, and the picture carries the only legend');
    }

    // ── a selection is the module's, and so is the second click ─────────────
    //
    // Selecting the press outlines its whole module, the on-deck card
    // included, so a click on that on-deck card is a click on the selected
    // thing: it lets go rather than moving the selection inside the module.
    {
        const { pic, svg } = pictureFrame(600);
        const { doc, main, win } = loadPage({ composer: TALL_COMPOSER, extraIds: { 'pd-svg': svg }, realPicture: true });
        main.appendChild(pic);   // the click bubbles svg → frame → column → #pd-root
        await drain();
        await drain();
        const card = name => {
            const c = makeElement('');
            c.dataset.pos = name;
            svg.appendChild(c);
            return c;
        };
        const press = card('PLN_05'), deck = card('PLN_06'), other = card('PLN_01');
        // What the picture was last asked to outline. The on-deck position
        // runs no claim and so has no table row; the picture is where its
        // selection shows.
        const selected = () => win.pictureCalls[win.pictureCalls.length - 1].selected || '';
        bubble(press, 'click', doc);
        if (selected() !== 'PLN_05') throw new Error('setup: a click on the press card should select it, got "' + selected() + '"');
        bubble(deck, 'click', doc);
        if (selected()) {
            throw new Error('a click on the on-deck card of the selected module moved the selection to "' +
                selected() + '" instead of letting go');
        }
        bubble(deck, 'click', doc);
        if (selected() !== 'PLN_06') throw new Error('with nothing selected, the on-deck card should select itself');
        bubble(other, 'click', doc);
        if (selected() !== 'PLN_01') throw new Error('a click on another module\'s card should move the selection to it');
        checks++;
        console.log('ok: a second click anywhere in the selected module lets go; another module takes the selection');
    }

    // ── a redraw keeps where the engineer was scrolled ───────────────────────
    {
        const { root, main, doc } = loadPage();
        await drain();
        await drain();
        // A real innerHTML write replaces the column, the table's box and its
        // headings strip with fresh elements scrolled to the origin. The stub
        // mints a fresh set per write. The column scrolls down; the table's
        // box scrolls only sideways, and its headings follow it.
        let gen = 0;
        const fresh = {};
        const scrolled = ['.pd-main', '#pd-postbl', '#pd-poshead'];
        const at = sel => {
            const k = gen + sel;
            if (!fresh[k]) fresh[k] = Object.assign(makeElement(''), { scrollTop: 0, scrollLeft: 0 });
            return fresh[k];
        };
        let html = root.innerHTML;
        Object.defineProperty(root, 'innerHTML', {
            get: () => html,
            set: v => { html = v; gen++; },
        });
        const rootQuery = root.querySelector;
        root.querySelector = sel => (scrolled.indexOf(sel) >= 0 ? at(sel)
            : (rootQuery ? rootQuery.call(root, sel) : null));
        at('.pd-main').scrollTop = 140;
        at('#pd-postbl').scrollLeft = 60;
        at('#pd-poshead').scrollLeft = 60;
        const row = makeElement('');
        row.dataset.row = 'PLN_01';
        main.appendChild(row);
        const before = gen;
        bubble(row, 'click', doc);
        if (gen === before) throw new Error('setup: the row click did not redraw');
        const got = [at('.pd-main').scrollTop, at('#pd-postbl').scrollLeft, at('#pd-poshead').scrollLeft];
        if (got.join() !== '140,60,60') {
            throw new Error('drawFlows lost the scroll: column top, table left, headings left = ' +
                got.join(', ') + ' (want 140, 60, 60)');
        }
        checks++;
        console.log('ok: a redraw of the flow keeps the column and the table where they were scrolled');
    }

    // ── the headings scroll sideways with the rows ───────────────────────────
    // The headings are their own strip so they can stick to the main column,
    // which leaves the table's box scrolling sideways under them alone: a
    // scroll of the box carries the strip with it, or the headings sit over
    // the wrong columns.
    {
        const head = makeElement('pd-poshead');
        head.scrollLeft = 0;
        const { doc } = loadPage({ extraIds: { 'pd-poshead': head } });
        await drain();
        await drain();
        const box = Object.assign(makeElement('pd-postbl'), { scrollLeft: 120 });
        const other = Object.assign(makeElement('pd-rail-body'), { scrollLeft: 30 });
        for (const fn of (doc.listeners.scroll || [])) fn({ target: other });
        if (head.scrollLeft !== 0) throw new Error('a scroll elsewhere moved the headings to ' + head.scrollLeft);
        for (const fn of (doc.listeners.scroll || [])) fn({ target: box });
        if (head.scrollLeft !== 120) {
            throw new Error('the table scrolled sideways to 120 and its headings stayed at ' + head.scrollLeft);
        }
        checks++;
        console.log('ok: the headings strip follows the table\'s sideways scroll');
    }

    // ── the headings are a strip outside the table's sideways box ────────────
    {
        const { root } = loadPage();
        await drain();
        await drain();
        const html = root.innerHTML;
        const strip = html.indexOf('id="pd-poshead"');
        const box = html.indexOf('id="pd-postbl"');
        if (strip < 0 || box < 0 || strip > box) {
            throw new Error('the positions box has no headings strip ahead of its table box');
        }
        const stripHTML = html.slice(strip, box);
        const boxHTML = html.slice(box, html.indexOf('</table>', box));
        if (stripHTML.indexOf('<thead>') < 0 || stripHTML.indexOf('<colgroup>') < 0) {
            throw new Error('the headings strip carries no thead and colgroup of its own');
        }
        if (boxHTML.indexOf('<thead>') >= 0) {
            throw new Error('the table box still draws its own thead; the headings would show twice');
        }
        checks++;
        console.log('ok: the headings are a strip of their own, with the same columns, ahead of the rows');
    }

    // ── one phrase for adding: "Add a position" ──────────────────────────────
    {
        const { root, pop, main, doc } = loadPage({
            composer: {
                styles: [{
                    id: 1, name: 'Style A',
                    claims: [{
                        core_node_name: 'PLN_01', swap_mode: 'single_robot', payload_code: 'PART-A',
                        inbound_source: 'SMN_010', outbound_destination: 'DN_001',
                    }],
                    parts: ['PART-A'],
                    advanced: {},
                }],
                routing: [
                    { core_node_name: 'SMN_010', role: 'source', label: 'SMN_010', enabled: true, sequence: 1 },
                    { core_node_name: 'DN_001', role: 'destination', label: 'DN_001', enabled: true, sequence: 2 },
                ],
                presets: [],
                palette: ['PART-A'],
                cell: {
                    positions: [
                        { core_node_name: 'PLN_01', kind: 'front', sequence: 1 },
                        { core_node_name: 'PLN_02', kind: 'front', sequence: 2 },
                        { core_node_name: 'PLN_03', kind: 'front', sequence: 3 },
                    ],
                    groups: {},
                },
            },
        });
        await drain();
        await drain();
        const hint = '<span class="hint">click a card to find its row · click a cell to change it</span>';
        if (root.innerHTML.indexOf(hint) < 0) {
            throw new Error('the table hint does not read "click a card to find its row · click a cell to change it"');
        }
        const add = makeElement('');
        add.classList.add('pd-btn');
        add.dataset.act = 'add-position';
        main.appendChild(add);
        bubble(add, 'click', doc);
        if (pop.hidden !== false) throw new Error('setup: the free-position menu should be open');
        if (pop.innerHTML.indexOf('<div class="pd-lbl">Add a position</div>') !== 0) {
            throw new Error('the free-position menu is not headed "Add a position": ' + pop.innerHTML.slice(0, 120));
        }
        checks++;
        console.log('ok: the hint says what a card click does, and the add menu says "Add a position"');
    }

    {
        const { doc } = loadPage({
            composer: {
                styles: [{ id: 1, name: 'Style A', claims: [], parts: [], advanced: {} }],
                routing: [],
                presets: [],
                palette: [],
                cell: { positions: [{ core_node_name: 'PLN_01', kind: 'front', sequence: 1 }], groups: {} },
            },
        });
        await drain();
        await drain();
        const bar = doc.getElementById('pd-bar');
        if (!/Nothing in the flow yet/.test(bar.innerHTML)) {
            throw new Error('setup: the bar should read empty here; bar: ' + bar.innerHTML.slice(0, 200));
        }
        if (bar.innerHTML.indexOf('<div class="d">Add a position below</div>') < 0) {
            throw new Error('the desktop\'s empty bar does not read "Add a position below"; bar: ' +
                bar.innerHTML.slice(0, 300));
        }
        checks++;
        console.log('ok: the desktop\'s empty bar names its own way to add a position');
    }

    // ── the editor's dead ends: a first row, a recipe menu with no shapes ───
    //
    // wireButtons stubs the pop's querySelectorAll for any [data-x] list the
    // page binds, handing back one element per data-x="v" the page wrote, so a
    // click on one is a real click on what the page drew.
    function wireButtons(pop) {
        const made = {};
        pop.querySelectorAll = sel => {
            const m = /^\[data-([a-z-]+)\]$/.exec(sel);
            if (!m) return [];
            const re = new RegExp('data-' + m[1] + '="([^"]*)"', 'g');
            const out = [];
            let x;
            while ((x = re.exec(pop.innerHTML))) {
                const b = makeElement('');
                b.dataset[attrName('data-' + m[1])] = x[1];
                pop.appendChild(b);
                out.push(b);
                made[m[1] + '=' + x[1]] = b;
            }
            return out;
        };
        return made;
    }
    // A press with no recipes, a style with no flow, and a routing set with no
    // source and no destination, so the generator offers nothing either.
    const firstRowComposer = () => ({
        styles: [{ id: 1, name: 'Style A', claims: [], parts: [], advanced: {} }],
        routing: [],
        presets: [],
        palette: [],
        cell: {
            positions: [
                { core_node_name: 'PLN_01', kind: 'front', sequence: 1 },
                { core_node_name: 'PLN_02', kind: 'front', sequence: 2 },
            ],
            groups: {},
        },
    });

    // A style with no rows has no choreography to borrow, so "+ Add a
    // position" asks for the position, then how it swaps: the first row comes
    // from the desktop, not from a notice sending the engineer elsewhere. Nothing
    // here reads the routing set or the generator; the missing source and
    // destination are the row's to fill.
    {
        const { root, pop, main, doc } = loadPage({ composer: firstRowComposer() });
        await drain();
        await drain();
        if (root.innerHTML.indexOf('<button class="pd-addrowbtn" data-act="add-position">+ Add a position</button>') < 0) {
            throw new Error('setup: a style with no rows does not draw "+ Add a position"');
        }
        const made = wireButtons(pop);
        const add = makeElement('');
        add.classList.add('pd-btn');
        add.dataset.act = 'add-position';
        main.appendChild(add);
        bubble(add, 'click', doc);
        // The free positions are the shared picker's rows.
        if (pop.hidden !== false || !popRows(pop).some(r => r.label === 'PLN_02')) {
            throw new Error('a style with no rows: "+ Add a position" offered no position to start from; pop ' +
                JSON.stringify(pop.innerHTML.slice(0, 160)));
        }
        popPick(pop, 'PLN_02');
        if (pop.hidden !== false || pop.innerHTML.indexOf('data-freemode="single_robot"') < 0 || !made['freemode=single_robot']) {
            throw new Error('after the position, the choreographies were not offered: ' + pop.innerHTML.slice(0, 200));
        }
        bubble(made['freemode=single_robot'], 'click', doc);
        await drain();
        if (root.innerHTML.indexOf('data-row="PLN_02"') < 0) {
            throw new Error('a style with no rows did not gain PLN_02 as its first row');
        }
        if (root.innerHTML.indexOf('This style has no spots yet') >= 0) {
            throw new Error('the dead-end notice is still drawn');
        }
        // The source and destination the routing set could not fill are the
        // row's own pickers, and the bar flags the row: work to finish, not a
        // dead end.
        for (const kind of ['source', 'dest']) {
            if (root.innerHTML.indexOf('data-node="PLN_02" data-kind="' + kind + '"') < 0) {
                throw new Error('the first row has no ' + kind + ' picker to fill');
            }
        }
        const bar = doc.getElementById('pd-bar').innerHTML;
        if (bar.indexOf('data-node="PLN_02"') < 0 || bar.indexOf('class="h bad"') < 0) {
            throw new Error('the bar does not flag the new row as work to finish: ' + bar.slice(0, 200));
        }
        checks++;
        console.log('ok: a style with no rows gains its first row from "+ Add a position": a position, then a choreography');
    }

    // ── + New recipe: an empty draft at once, the mode picked at its first row ─
    // No popover and no generated shapes, on a press whose routing set has no
    // source and no destination. The mode is picked at the first "+ Add a
    // position", then offered alone; the row takes the routing set's defaults,
    // and the server's routing_gaps sentence where it has none.
    const gapWhy = "Press 1's routing set names no outbound destination — add one under Routing set";
    const recipeComposer = () => {
        const c = firstRowComposer();
        c.cell.positions.push({ core_node_name: 'PLN_03', kind: 'front', sequence: 3 });
        c.routing_gaps = { outbound_destination: gapWhy };
        return c;
    };
    function newRecipeRig(server) {
        const urls = [];
        const ctx = loadPage({
            flowspec: true,
            composer: recipeComposer(),
            fetch: url => {
                urls.push(url);
                return /\/api\/processes\/1\/composer$/.test(url)
                    ? Promise.resolve({ ok: true, json: async () => JSON.parse(JSON.stringify(server())) })
                    : null;
            },
        });
        ctx.urls = urls;
        ctx.made = wireButtons(ctx.pop);
        ctx.act = (name, data) => {
            const b = makeElement('');
            if (name === 'add-position' || name === 'new-recipe') b.classList.add('pd-btn');
            b.dataset.act = name;
            Object.assign(b.dataset, data || {});
            ctx.main.appendChild(b);
            bubble(b, 'click', ctx.doc);
        };
        return ctx;
    }

    {
        const ctx = newRecipeRig(recipeComposer);
        const { root, pop, made, act } = ctx;
        await drain();
        await drain();
        ctx.urls.length = 0;
        act('new-recipe');
        for (let i = 0; i < 4; i++) await drain();
        if (pop.hidden === false) {
            throw new Error('+ New recipe opened a popover: ' + JSON.stringify(pop.innerHTML.slice(0, 200)));
        }
        // NOTHING PREFILLS: no rows, no mode, no notes, and no read of anything
        // that could propose one — the composer alone, for the routing set.
        if (root.innerHTML.indexOf('<h1>New recipe</h1>') < 0 || root.innerHTML.indexOf('data-row=') >= 0 ||
            root.innerHTML.indexOf('class="pd-notice"') >= 0) {
            throw new Error('+ New recipe did not open an empty draft titled "New recipe"');
        }
        if (ctx.urls.some(u => !/\/api\/processes\/1\/composer$/.test(u))) {
            throw new Error('+ New recipe read more than the composer: ' + JSON.stringify(ctx.urls));
        }
        act('add-position');
        if (pop.hidden !== false || !popRows(pop).some(r => r.label === 'PLN_01')) {
            throw new Error('the empty draft\'s first "+ Add a position" did not offer the positions: ' + pop.innerHTML.slice(0, 200));
        }
        popPick(pop, 'PLN_01');
        if (pop.hidden !== false || !made['freemode=two_robot']) {
            throw new Error('the empty draft\'s first position did not then offer the modes: ' + pop.innerHTML.slice(0, 200));
        }
        bubble(made['freemode=two_robot'], 'click', ctx.doc);
        await drain();
        if (root.innerHTML.indexOf('data-row="PLN_01"') < 0 ||
            root.innerHTML.indexOf('<h1>New recipe · 2‑Robot Swap</h1>') < 0 ||
            root.innerHTML.split('data-row=').length !== 2) {
            throw new Error('the first row did not land, alone, in 2-Robot Swap');
        }
        for (const k of Object.keys(made)) delete made[k];
        act('add-position');
        if (pop.hidden !== false || Object.keys(made).some(k => k.indexOf('freemode=') === 0) || !popRows(pop).length) {
            throw new Error('the next "+ Add a position" did not go straight to the positions: ' + pop.innerHTML.slice(0, 200));
        }
        checks++;
        console.log('ok: + New recipe opens an empty draft; its first row picks the mode, the next takes it');

        const row = root.innerHTML.slice(root.innerHTML.indexOf('data-row="PLN_01"'));
        const tr = row.slice(0, row.indexOf('</tr>'));
        const at = tr.indexOf('data-kind="dest"');
        const dest = at < 0 ? '' : tr.slice(at, tr.indexOf('</td>', at));
        if (dest.indexOf('<small class="pd-gap">' + gapWhy + '</small>') < 0) {
            throw new Error('the row\'s empty destination does not carry the routing set\'s sentence: ' + tr.slice(0, 1600));
        }
        if (tr.split('pd-gap').length !== 2) {
            throw new Error('the sentence is drawn on a field other than the destination');
        }
        // The save of this row is the server's to refuse
        // (TestPresets_ARecipeRowItsModeCannotRunIsRefusedAtSave): a draft is
        // never previewed, so the bar raises no finding on it.
        checks++;
        console.log('ok: the draft\'s empty destination carries the routing set\'s sentence');
    }

    // No reload: a destination added to the routing set after the page loaded
    // reaches the next draft's first row, and the sentence is gone. The page
    // holds the composer it opened with; the server's now has DN_001.
    {
        let server = recipeComposer();
        const ctx = newRecipeRig(() => server);
        const { root, made, act } = ctx;
        await drain();
        await drain();
        server = recipeComposer();
        delete server.routing_gaps;
        server.routing = [{ core_node_name: 'DN_001', role: 'destination', label: 'DN_001', enabled: true, sequence: 1 }];
        act('new-recipe');
        for (let i = 0; i < 4; i++) await drain();
        act('add-position');
        if (!popRows(ctx.pop).some(r => r.label === 'PLN_01')) throw new Error('setup: the empty draft offered no positions');
        popPick(ctx.pop, 'PLN_01');
        if (!made['freemode=two_robot']) throw new Error('setup: the empty draft offered no modes');
        bubble(made['freemode=two_robot'], 'click', ctx.doc);
        await drain();
        const row = root.innerHTML.slice(root.innerHTML.indexOf('data-row="PLN_01"'));
        const tr = row.slice(0, row.indexOf('</tr>'));
        if (tr.indexOf('<span class="t">DN_001</span>') < 0 || tr.indexOf('pd-gap') >= 0) {
            throw new Error('a destination added without a reload did not reach the new row: ' + tr.slice(0, 1600));
        }
        checks++;
        console.log('ok: a destination added without a reload reaches the next draft\'s row, and the sentence is gone');
    }

    // A flow whose rows were all taken off is empty again, and is asked again:
    // a recipe draft whose only row went is not bound to the mode it had.
    {
        const ctx = newRecipeRig(recipeComposer);
        const { pop, made, act } = ctx;
        await drain();
        await drain();
        act('new-recipe');
        for (let i = 0; i < 4; i++) await drain();
        act('add-position');
        popPick(pop, 'PLN_01');
        bubble(made['freemode=single_robot'], 'click', ctx.doc);
        await drain();
        act('rmpos', { node: 'PLN_01' });
        await drain();
        for (const k of Object.keys(made)) delete made[k];
        act('add-position');
        if (popRows(pop).some(r => r.label === 'PLN_01')) popPick(pop, 'PLN_01');
        if (pop.hidden !== false || !made['freemode=two_robot']) {
            throw new Error('a draft emptied by its rows\' × did not offer the modes again: ' +
                JSON.stringify(pop.innerHTML.slice(0, 200)));
        }
        checks++;
        console.log('ok: a recipe draft emptied by its rows\' × offers the modes again');
    }

    // A recipe starts empty here and is built by hand: the Recipes tab neither
    // copies one from another cell nor suggests one, not even from a read that
    // carries generated shapes, and the page names neither path.
    {
        const shape = [{ core_node_name: 'PLN_01', role: 'consume', swap_mode: 'single_robot' }];
        const { root, pop, main, doc } = loadPage({
            composer: firstRowComposer(),
            fetch: url => (/\/api\/processes\/1\/presets$/.test(url)
                ? Promise.resolve({ ok: true, json: async () => ({ presets: [], candidates: [],
                    generated: [{ mode: 'single_robot', shape, where: 'PLN_01' }] }) })
                : null),
        });
        await drain();
        await drain();
        const tab = makeElement('');
        tab.dataset.tab = 'presets';
        main.appendChild(tab);
        bubble(tab, 'click', doc);
        for (let i = 0; i < 4; i++) await drain();
        const page = root.innerHTML + pop.innerHTML;
        // The Recipes tab's click lands on HMI setup's recipes, on Settings.
        if (!/id="pd-hmirecipes"/.test(page)) throw new Error('setup: the recipes beside HMI setup did not draw');
        for (const gone of ['import-from', 'Import from', 'From another cell', 'Suggested', 'shape-draft',
            'start from a suggestion']) {
            if (page.indexOf(gone) >= 0) throw new Error('the Recipes tab still offers a recipe it did not build: ' + gone);
        }
        const src = fs.readFileSync(path.join(SRC_DIR, 'processes-desktop.js'), 'utf8');
        for (const id of ['openImportFrom', 'openImportProcess', 'importPreset', 'openShapeDraft', "'shape-draft'",
            'h.import', 'h.draft', '.generated']) {
            if (src.indexOf(id) >= 0) throw new Error('the page still names a retired path: ' + id);
        }
        checks++;
        console.log('ok: no door copies or suggests a recipe, and the page names neither path');
    }


    // ── the positions table: role is a column, a value reads first, staging
    //    says what it needs and who else is parked there ─────────────────────
    //
    // The pop's option buttons are bound by querySelectorAll('[data-opt]').
    // The stub hands back one element per data-opt the page actually wrote,
    // so an option click is a real click on what the page drew.
    function wireOptions(pop) {
        const opts = [];
        pop.querySelectorAll = sel => {
            if (sel !== '[data-opt]') return [];
            opts.length = 0;
            const re = /data-opt="(\d+)"/g;
            let m;
            while ((m = re.exec(pop.innerHTML))) {
                const b = makeElement('');
                b.dataset.opt = m[1];
                pop.appendChild(b);
                opts.push(b);
            }
            return opts.slice();
        };
        return opts;
    }
    function chip(main, node, kind) {
        const b = makeElement('');
        b.classList.add('pd-sel');
        b.dataset.act = 'pick';
        b.dataset.node = node;
        b.dataset.kind = kind;
        main.appendChild(b);
        return b;
    }
    const tableComposer = (claims, staging) => ({
        styles: [{ id: 1, name: 'Style A', claims, parts: ['PART-A'], advanced: {} }],
        routing: [
            { core_node_name: 'SMN_010', role: 'source', label: 'SMN_010', enabled: true, sequence: 1 },
            { core_node_name: 'DN_001', role: 'destination', label: 'DN_001', enabled: true, sequence: 2 },
        ].concat(staging.map((n, i) => ({ core_node_name: n, role: 'staging', label: n, enabled: true, sequence: 3 + i }))),
        presets: [],
        palette: ['PART-A'],
        cell: {
            positions: [
                { core_node_name: 'PLN_01', kind: 'front', sequence: 1 },
                { core_node_name: 'PLN_02', kind: 'front', sequence: 2 },
            ],
            groups: {},
        },
    });
    // A field's word as the page draws it: read from the flowspec table the
    // page loaded, so a relabelled table does not break a pin about layout.
    const label = (win, field) => {
        const w = win.FLOWSPEC && win.FLOWSPEC.labels && win.FLOWSPEC.labels[field];
        if (!w) throw new Error('setup: the flowspec table has no label for ' + field);
        return w;
    };
    // The staging cells as drawn, for a failure message.
    const staging = root => (root.innerHTML.match(/data-kind="col:staging[^>]*>.*?<\/button>/g) || []).join('\n      ');
    const claim = (node, extra) => Object.assign({
        core_node_name: node, swap_mode: 'single_robot', payload_code: 'PART-A',
        inbound_source: 'SMN_010', outbound_destination: 'DN_001',
    }, extra || {});

    {
        const { root, pop, main, doc } = loadPage({ flowspec: true, composer: tableComposer([claim('PLN_01')], []) });
        await drain();
        await drain();
        const opts = wireOptions(pop);
        if (root.innerHTML.indexOf('<th>Position</th><th>Role</th>') < 0) {
            throw new Error('the positions table has no Role heading after Position');
        }
        if (root.innerHTML.indexOf('data-act="set-role"') >= 0) {
            throw new Error('the role is still the pill under the position name');
        }
        const roleChip = '<button class="pd-sel" data-act="pick" data-node="PLN_01" data-kind="role" ' +
            'title="Role consume"><span class="t">consume</span><i class="car"></i></button>';
        if (root.innerHTML.indexOf(roleChip) < 0) {
            throw new Error('the Role cell is not a "consume" chip with a caret');
        }
        bubble(chip(main, 'PLN_01', 'role'), 'click', doc);
        if (pop.hidden !== false) throw new Error('a click on the role chip did not open its menu');
        if (pop.innerHTML !== '<button data-opt="0" class="on">consume</button><button data-opt="1" class="">produce</button>') {
            throw new Error('the role menu is not consume (on) / produce: ' + pop.innerHTML);
        }
        bubble(opts[1], 'click', doc);
        if (root.innerHTML.indexOf('title="Role produce"><span class="t">produce</span>') < 0) {
            throw new Error('picking produce did not set the role');
        }
        checks++;
        console.log('ok: the role is a chip in its own Role column, and its menu sets it');
    }

    {
        const { root, win } = loadPage({
            flowspec: true,
            composer: tableComposer([claim('PLN_01', { inbound_staging: 'SLN_010' }), claim('PLN_02')], ['SLN_010']),
        });
        await drain();
        await drain();
        const word = label(win, 'inbound_staging');
        const set = 'data-node="PLN_01" data-kind="col:staging:staging" title="' + word + ' SLN_010">' +
            '<span class="t">SLN_010</span>';
        if (root.innerHTML.indexOf(set) < 0) {
            throw new Error('a set staging chip does not read its value alone ("SLN_010"): ' + staging(root));
        }
        // Under the STAGING heading the empty chip says the direction alone
        // (the whole word is cut to "Inbound stagi…"). A 1-Robot Swap's two
        // stagings are both or neither: PLN_01's outbound staging, blank beside
        // a set inbound one, is required, drawn red, and its title is the
        // save's refusal.
        const out = label(win, 'outbound_staging');
        const dir = out.replace(/ staging$/i, '');
        const refusal = '1‑Robot Swap requires outbound staging, or neither staging (No staging)';
        const empty = 'class="pd-sel bad" data-act="pick" data-node="PLN_01" data-kind="col:staging:parkOld" title="' +
            refusal + '"><span class="t"><span class="k">' + dir + '</span> —</span>';
        if (root.innerHTML.indexOf(empty) < 0) {
            throw new Error('an empty required staging chip does not read "' + dir + ' —" in red, the save\'s refusal its title: ' +
                staging(root));
        }
        // PLN_02 sets neither: No staging, a way to run, its direct trip the title.
        const none = 'data-node="PLN_02" data-kind="col:staging:staging" title="No staging: one robot takes the old bin out ' +
            'first, then brings the new one from SMN_010, so the line stands empty longer."><span class="pd-dim">No staging</span>';
        if (root.innerHTML.indexOf(none) < 0) {
            throw new Error('a 1-Robot Swap with neither staging does not read "No staging" with its trip as the title: ' + staging(root));
        }
        checks++;
        console.log('ok: a set chip reads its value; a required empty one reads its direction and a dash; neither reads No staging');
    }

    {
        const { root, pop, main, doc, win } = loadPage({
            flowspec: true,
            composer: tableComposer([claim('PLN_01'), claim('PLN_02', { inbound_staging: 'SLN_010' })],
                ['SLN_010', 'SLN_011']),
        });
        await drain();
        await drain();
        bubble(chip(main, 'PLN_01', 'col:staging:staging'), 'click', doc);
        if (pop.hidden !== false) throw new Error('a click on the staging chip did not open its menu');
        // The shared picker: the line saying what the pick does is its heading
        // (PLN_01 sets neither staging: No staging), No staging is offered
        // first and on, and a node another position uses says so on its row.
        const head = (pop.innerHTML.match(/^<div class="pd-lbl">(.*?)<\/div>/) || ['', ''])[1].replace(/<[^>]*>/g, '');
        const said = 'No staging: one robot takes the old bin out first, then brings the new one from SMN_010, so the line stands empty longer.';
        const want = '*No staging | SLN_010 · used by PLN_02 | SLN_011';
        if (head !== said || popWords(pop) !== want) {
            throw new Error('the staging menu does not say what No staging does and mark the shared node:\n      got  ' +
                JSON.stringify(head) + ' ' + popWords(pop) + '\n      want ' + JSON.stringify(said) + ' ' + want);
        }
        // Shared staging is a warning, never a refusal: the marked node is
        // still a choice, and choosing it sets it.
        popPick(pop, 'SLN_010');
        if (root.innerHTML.indexOf('data-node="PLN_01" data-kind="col:staging:staging" title="' + label(win, 'inbound_staging') + ' SLN_010">') < 0) {
            throw new Error('picking the shared staging node did not set it');
        }
        checks++;
        console.log('ok: the staging menu says what No staging does, offers it first, and marks a node another position uses');
    }

    // NO STAGING IS ONE PICK FOR BOTH: from either chip of
    // a 1-Robot Swap that sets both, No staging blanks the two, so no pick
    // leaves one set beside one blank, which the save refuses.
    {
        const { root, pop, main, doc } = loadPage({
            flowspec: true,
            composer: tableComposer([claim('PLN_01', { inbound_staging: 'SLN_010', outbound_staging: 'SLN_011' })],
                ['SLN_010', 'SLN_011']),
        });
        await drain();
        await drain();
        bubble(chip(main, 'PLN_01', 'col:staging:parkOld'), 'click', doc);
        const want = 'No staging | SLN_010 | *SLN_011';
        if (popWords(pop) !== want) {
            throw new Error('a set outbound staging does not offer No staging first:\n      got  ' + popWords(pop) + '\n      want ' + want);
        }
        popPick(pop, 'No staging');
        if (root.innerHTML.indexOf('data-node="PLN_01" data-kind="col:staging:staging" title="No staging: one robot') < 0 ||
            staging(root).indexOf('SLN_01') >= 0) {
            throw new Error('No staging from the outbound chip did not blank both: ' + staging(root));
        }
        checks++;
        console.log('ok: No staging from either chip of a 1-Robot Swap blanks both stagings');
    }

    // A STAGING FIELD THE MODE FORBIDS DOES NOT USE THE NODE. A two-robot
    // swap can carry an outbound staging value flowspec forbids for the mode
    // (Robot 2 takes the old bin to the dock), so the menu does not call that
    // node "used by" the position, as the picture does not; the inbound
    // staging the same claim requires still counts.
    {
        const { pop, main, doc } = loadPage({
            flowspec: true,
            composer: tableComposer([claim('PLN_01'), claim('PLN_02', {
                swap_mode: 'two_robot', inbound_staging: 'SLN_010', outbound_staging: 'SLN_011',
            })], ['SLN_010', 'SLN_011']),
        });
        await drain();
        await drain();
        bubble(chip(main, 'PLN_01', 'col:staging:staging'), 'click', doc);
        if (pop.hidden !== false) throw new Error('a click on the staging chip did not open its menu');
        // PLN_01, a 1-Robot Swap setting neither staging, is at No staging.
        const want = '*No staging | SLN_010 · used by PLN_02 | SLN_011';
        if (popWords(pop) !== want) {
            throw new Error('the staging menu counts a field the mode forbids as a use:\n      got  ' +
                popWords(pop) + '\n      want ' + want);
        }
        checks++;
        console.log('ok: a two-robot claim\'s forbidden outbound staging does not mark its node "used by"');
    }

    // THE FOOT SAYS WHAT EACH ROWLESS POSITION IS FOR. A position another row
    // draws has no row of its own; the foot names each by its role and the
    // row that sets it, as one set as another module's inbound staging is not
    // paired with anything.
    {
        const c = tableComposer([
            claim('PLN_01', { swap_mode: 'two_robot_press_index', paired_core_node: 'PLN_02' }),
            claim('PLN_03', { swap_mode: 'two_robot', inbound_staging: 'PLN_04' }),
        ], []);
        c.cell.positions = [
            { core_node_name: 'PLN_01', kind: 'front', sequence: 1 },
            { core_node_name: 'PLN_02', kind: 'back', sequence: 2 },
            { core_node_name: 'PLN_03', kind: 'front', sequence: 3 },
            { core_node_name: 'PLN_04', kind: 'back', sequence: 4 },
        ];
        const { root } = loadPage({ flowspec: true, composer: c });
        await drain();
        await drain();
        // TEN COLUMNS: the set chip's column is drawn only where a row sets
        // something for the style, and these rows set nothing.
        const want = '<tr class="paired"><td colspan="11">PLN_02 is paired core node for PLN_01 · ' +
            'PLN_04 is inbound staging for PLN_03 — no row of their own</td></tr>';
        if (root.innerHTML.indexOf(want) < 0) {
            throw new Error('the foot does not name each rowless position by its role:\n      got  ' +
                ((root.innerHTML.match(/<tr class="paired">.*?<\/tr>/) || ['(no foot)'])[0]) + '\n      want ' + want);
        }
        checks++;
        console.log('ok: the foot says which position is the paired core node and which is staging, for which row');
    }

    // ── a save says it saved, and the subtitle reads the draft ──────────────
    // Each of the five writes ends in a sentence that starts "Saved", where the
    // engineer is looking: the flow's own bar, the settings notice, or a notice
    // on the tab the write was made from. The flow's subtitle is the draft's,
    // so a mode changed in the table is the mode the head names.
    async function pin(name, fn) {
        try { await fn(); checks++; console.log('ok: ' + name); } catch (e) {
            failures++;
            console.error('FAIL  ' + name + '\n      ' + (e && e.message));
        }
    }
    const okJSON = body => Promise.resolve({ ok: true, status: 200, json: async () => body });
    const savedComposer = () => ({
        styles: [{
            id: 1, name: 'Style A',
            claims: [{
                core_node_name: 'PLN_01', swap_mode: 'single_robot', payload_code: 'PART-A',
                inbound_source: 'SMN_010', outbound_destination: 'DN_001',
            }],
            claim_modes: ['single_robot'], claim_count: 1, last_run: '09-12',
            parts: ['PART-A'], advanced: {},
        }],
        routing: [
            { core_node_name: 'SMN_010', role: 'source', label: 'SMN_010', enabled: true, sequence: 1 },
            { core_node_name: 'DN_001', role: 'destination', label: 'DN_001', enabled: true, sequence: 2 },
        ],
        presets: [],
        palette: ['PART-A'],
        cell: { positions: [{ core_node_name: 'PLN_01', kind: 'front', sequence: 1 }], groups: {} },
    });
    // A sheet's text field and status line, as the page reads them: the
    // field off whichever sheet opens next (the layer's shell answers it
    // through loadPage's openSheet, #pd-scrim through its querySelector), the
    // status line the one that sheet shows (the layer's, else #pd-scrim's).
    function wireSheet(scrim, value) {
        const input = makeElement('');
        input.value = value;
        const status = makeElement('');
        scrim._sheetFields = { name: input };
        scrim.querySelector = sel => (sel === '[data-f="name"]' ? input
            : sel === '.mf .st' ? status : null);
        const now = () => scrim._lastSheetStatus || status;
        return {
            get textContent() { return now().textContent; },
            get className() { return now().className; },
        };
    }
    function click(parent, doc, data) {
        const b = makeElement('');
        Object.assign(b.dataset, data);
        parent.appendChild(b);
        bubble(b, 'click', doc);
        return b;
    }
    const settle = async () => { for (let i = 0; i < 12; i++) await drain(); };
    // Picks "2‑Robot Swap" off the mode chip's own menu, by real clicks.
    function pickTwoRobot(main, pop, doc) {
        const opts = wireOptions(pop);
        bubble(chip(main, 'PLN_01', 'mode'), 'click', doc);
        const two = pop.innerHTML.match(/data-opt="(\d+)"(?:(?!<\/button>).)*2‑Robot Swap<\/button>/);
        if (!two) throw new Error('setup: the mode menu has no 2‑Robot Swap: ' + pop.innerHTML);
        bubble(opts.find(b => b.dataset.opt === two[1]), 'click', doc);
    }

    await pin('the subtitle names the draft\'s mode, not the saved one', async () => {
        const { root, pop, main, doc } = loadPage({ flowspec: true, composer: savedComposer() });
        await settle();
        const before = '<div class="sub">1‑Robot Swap · 1 position · last run 09-12';
        if (root.innerHTML.indexOf(before) < 0) throw new Error('setup: the subtitle is not the saved flow\'s');
        pickTwoRobot(main, pop, doc);
        const want = '<div class="sub">2‑Robot Swap · 1 position · last run 09-12';
        if (root.innerHTML.indexOf(want) < 0) {
            const got = (root.innerHTML.match(/<div class="sub">[^<]*/) || [''])[0];
            throw new Error('the subtitle does not follow the draft: got ' + JSON.stringify(got) +
                ', want ' + JSON.stringify(want));
        }
    });

    await pin('the running style with no changeover on record: no "never run here" beside running', async () => {
        // A running style set without a changeover has no last_run.
        //
        // Scar: the head read "never run here" beside the running pill.
        const composer = savedComposer();
        delete composer.styles[0].last_run;
        const { root } = loadPage({ flowspec: true, composer });
        await settle();
        const got = (root.innerHTML.match(/<div class="sub">[^<]*/) || [''])[0];
        const want = '<div class="sub">1‑Robot Swap · 1 position';
        if (got !== want) {
            throw new Error('the running style\'s sub line: got ' + JSON.stringify(got) + ', want ' + JSON.stringify(want));
        }
    });

    await pin('Save flow leaves "Saved 14:05" on the bar', async () => {
        const RealDate = Date;
        global.Date = class extends RealDate {
            constructor(...a) { if (a.length) super(...a); else super(2026, 9, 6, 14, 5, 30); }
        };
        try {
            const bar = makeElement('pd-bar');
            const saves = [];
            const { pop, main, doc } = loadPage({
                flowspec: true, composer: savedComposer(), extraIds: { 'pd-bar': bar },
                fetch: (url, init) => {
                    if (/\/flow\/save$/.test(url)) { saves.push(init.body); return okJSON({ status: 'ok' }); }
                    return null;
                },
            });
            await settle();
            pickTwoRobot(main, pop, doc);
            if (bar.innerHTML.indexOf('>Unsaved changes<') < 0) throw new Error('setup: the edit did not dirty the bar: ' + bar.innerHTML);
            click(main, doc, { act: 'save' });
            await settle();
            if (saves.length !== 1) throw new Error('setup: Save flow did not post once: ' + saves.length);
            const want = '<div class="prov">Saved 14:05</div>';
            if (bar.innerHTML.indexOf(want) < 0) {
                const got = (bar.innerHTML.match(/<div class="prov[^"]*">[^<]*<\/div>/) || [''])[0];
                throw new Error('after a save the bar reads ' + JSON.stringify(got) + ', want ' + JSON.stringify(want));
            }
        } finally {
            global.Date = RealDate;
        }
    });

    // SETTINGS' SAVE IS THE SHARED BAR'S (shared/settings.js): nothing changed
    // is nothing to send, and one change is its one section's write, then
    // "Saved" on the notice.
    await pin('Save sends only what changed, then says "Saved"', async () => {
        const puts = [];
        const { root, doc, win } = loadPage({
            hash: '#tab=settings',
            fetch: (url, init) => {
                if (url === '/api/processes/1' && init && init.method === 'PUT') {
                    puts.push(init.body);
                    return okJSON({ status: 'ok' });
                }
                return null;
            },
        });
        await settle();
        const save = findIn(root, '[data-set="save"]')[0];
        if (!save) throw new Error('Settings draws no Save on its bar');
        if (!save.disabled) throw new Error('Save is enabled with nothing changed');
        save.click();
        await settle();
        if (puts.length) throw new Error('Save with nothing changed sent ' + puts.length + ' PUT');
        click(root, doc, { act: 'st-arm', arm: 'prompt' });
        await settle();
        if (save.disabled) throw new Error('Save is still disabled after the auto-arm changed');
        save.click();
        await settle();
        if (puts.length !== 1) throw new Error('Save sent ' + puts.length + ' PUT for one change');
        if (JSON.parse(puts[0]).changeover_auto_arm !== 'prompt') throw new Error('the PUT carried ' + puts[0]);
        if (!win.notices.some(n => n.message === 'Saved' && n.level === 'success')) {
            throw new Error('no "Saved" on the notice: ' + JSON.stringify(win.notices));
        }
    });

    await pin('Save as recipe names the recipe it saved and where it is', async () => {
        const posts = [];
        const { root, main, doc, scrim, sheet } = loadPage({
            allowSheet: true, composer: savedComposer(),
            fetch: (url, init) => {
                if (url === '/api/processes/1/presets' && init && init.method === 'POST') {
                    posts.push(init.body);
                    return okJSON({ id: 9 });
                }
                return null;
            },
        });
        await settle();
        click(main, doc, { act: 'save-preset' });
        if (!sheet().open) throw new Error('setup: the naming sheet did not open');
        wireSheet(scrim, 'Single up');
        sheet().ok();
        await settle();
        if (posts.length !== 1) throw new Error('setup: the preset was not posted once: ' + posts.length);
        if (sheet().open) throw new Error('the naming sheet is still open after the save');
        const want = '<div class="pd-notice">Saved recipe Single up. It is in the rail under Recipes.</div>';
        if (root.innerHTML.indexOf(want) < 0) throw new Error('the Flows tab drew no ' + want);
    });

    await pin('Clone names the style it saved', async () => {
        const posts = [];
        const { root, main, doc, scrim, sheet } = loadPage({
            allowSheet: true, composer: savedComposer(),
            fetch: (url, init) => {
                if (url === '/api/styles/1/clone' && init && init.method === 'POST') {
                    posts.push(init.body);
                    return okJSON({ id: 2 });
                }
                return null;
            },
        });
        await settle();
        click(main, doc, { act: 'style-clone', style: '1' });
        if (!sheet().open) throw new Error('setup: the clone sheet did not open');
        wireSheet(scrim, 'Style B');
        sheet().ok();
        await settle();
        if (posts.length !== 1) throw new Error('setup: the clone was not posted once: ' + posts.length);
        const want = '<div class="pd-notice">Saved Style B, a copy of Style A.</div>';
        if (root.innerHTML.indexOf(want) < 0) throw new Error('the Flows tab drew no ' + want);
    });

    async function applyPreset(saveStatus) {
        const saves = [];
        const shape = [{
            core_node_name: 'PLN_01', swap_mode: 'single_robot',
            inbound_source: 'SMN_010', outbound_destination: 'DN_001',
        }];
        const view = { presets: [{ id: 7, name: 'Single up', version: 1, shape, members: [] }], candidates: [] };
        const { root, doc, scrim } = loadPage({
            allowSheet: true, composer: savedComposer(), hash: '#tab=presets;apply=7;tick=1',
            fetch: (url, init) => {
                if (url === '/api/processes/1/presets') return okJSON(view);
                if (/\/flow\/preview$/.test(url)) return okJSON({ fingerprint: 'fp-1', findings: [], order_count: 0 });
                if (/\/flow\/save$/.test(url)) {
                    saves.push(init.body);
                    return Promise.resolve({
                        ok: saveStatus < 300, status: saveStatus,
                        json: async () => (saveStatus < 300 ? { status: 'ok' } : { error: 'refused here' }),
                    });
                }
                return null;
            },
        });
        await settle();
        if (!scrim.classList.contains('active')) throw new Error('setup: the apply sheet did not open');
        if (!/Save to 1 part</.test(scrim.innerHTML)) throw new Error('setup: the row is not ready: ' + scrim.innerHTML);
        click(scrim, doc, { act: 'sheet-ok' });
        await settle();
        if (saves.length !== 1) throw new Error('setup: the apply did not save once: ' + saves.length);
        return { root, scrim };
    }

    await pin('a clean apply closes its dialog and says "Saved to 1 part."', async () => {
        const { root, scrim } = await applyPreset(200);
        if (scrim.classList.contains('active')) throw new Error('the apply dialog is still open after every part saved');
        const want = '<div class="pd-notice">Saved to 1 part.</div>';
        if (root.innerHTML.indexOf(want) < 0) throw new Error('the Presets tab drew no ' + want);
    });

    await pin('an apply with a refusal keeps its dialog open', async () => {
        const { root, scrim } = await applyPreset(400);
        if (!scrim.classList.contains('active')) throw new Error('the apply dialog closed over a refused part');
        if (root.innerHTML.indexOf('pd-notice') >= 0) throw new Error('a refused apply drew a success notice');
    });

    // ── a part taken off a saved flow is named to the preview and the save ──
    // PART-B put on PLN_01 moves PART-A off: the bar offers "Take PART-A off
    // this flow". The server compares the draft with the STORED flow, so until
    // the request says the part was taken off on purpose it reads it as lost
    // and the bar stays shut; the stubbed server answers exactly that rule.
    async function takeOffSavedPart() {
        const timers = [];
        const previews = [];
        const saves = [];
        const lost = {
            core_node_name: '', side: 'to', field: 'payload_code', severity: 'error',
            message: '1 part needs a position: PART-A',
        };
        const composer = savedComposer();
        composer.palette = ['PART-A', 'PART-B'];
        const page = loadPage({
            composer, timers,
            fetch: (url, init) => {
                if (/\/flow\/preview\?steps=1$/.test(url)) {
                    const body = JSON.parse(init.body);
                    previews.push(body);
                    const off = body.taken_off || [];
                    return okJSON({
                        fingerprint: 'fp-1', order_count: 1, actions: [], unresolved: [],
                        preflight: { state: 'unchecked', missing: [] },
                        findings: off.indexOf('PART-A') >= 0 ? [] : [lost],
                    });
                }
                if (/\/flow\/save$/.test(url)) {
                    saves.push(JSON.parse(init.body));
                    return okJSON({ fingerprint: 'fp-2', written: 1, deleted: 0 });
                }
                if (url === '/api/payload-catalog' || /\/payloads$/.test(url)) return okJSON([]);
                return null;
            },
        });
        const { root, main, pop, bar, doc } = page;
        const saveBtn = makeElement('');
        saveBtn.disabled = true;
        root.querySelector = sel => (sel === '[data-act="save"]' ? saveBtn : null);
        // The part picker's search box, and the popover's onclick as the
        // listener a browser makes of it.
        const q = makeElement('');
        q.focus = () => {};
        pop.querySelector = sel => (sel === '.pd-partq' ? q : null);
        pop.addEventListener('click', ev => pop.onclick && pop.onclick(ev));
        // runPreview, as the page's own schedulePreview queued it.
        const preview = async () => {
            const run = timers.filter(fn => fn.name === 'runPreview').pop();
            timers.length = 0;
            if (!run) throw new Error('setup: no preview was scheduled');
            await run();
            await settle();
        };
        await settle();
        click(main, doc, { act: 'pick', node: 'PLN_01', kind: 'part' });
        await settle();
        click(pop, doc, { pp: 'place', code: 'PART-B' });
        await preview();
        if (!/data-act="rmpart" data-part="PART-A"[^>]*>Take PART-A off this flow</.test(bar.innerHTML)) {
            throw new Error('setup: PART-A is not offered a door off the flow; bar: ' + bar.innerHTML.slice(0, 400));
        }
        if (!saveBtn.disabled) throw new Error('setup: Save is open over a part with no position');
        click(main, doc, { act: 'rmpart', part: 'PART-A' });
        await preview();
        return Object.assign(page, { previews, saves, saveBtn, preview });
    }

    await pin('a part taken off a saved flow: the preview names it, Save opens, the save names it', async () => {
        const { main, doc, bar, previews, saves, saveBtn } = await takeOffSavedPart();
        const body = previews[previews.length - 1];
        assert.deepStrictEqual(Object.keys(body), ['to_style_id', 'cells', 'taken_off'],
            'the preview body gains taken_off and nothing else');
        assert.deepStrictEqual(body.taken_off, ['PART-A'], 'the preview does not name the part taken off');
        if (/to fix|needs a position|PART-A/.test(bar.innerHTML)) {
            throw new Error('the finding outlived the take-off; bar: ' + bar.innerHTML.slice(0, 400));
        }
        if (saveBtn.disabled) throw new Error('Save is still shut after the part was taken off');
        click(main, doc, { act: 'save' });
        await settle();
        if (saves.length !== 1) throw new Error('the save was not posted once: ' + saves.length);
        assert.deepStrictEqual(Object.keys(saves[0]), ['to_style_id', 'cells', 'fingerprint', 'station_id'],
            'the save body carries no taken_off: the preview read it, the save never did');
    });

    await pin('discarding the draft forgets the part taken off', async () => {
        const { main, doc, previews, preview } = await takeOffSavedPart();
        click(main, doc, { act: 'discard' });
        await preview();
        assert.deepStrictEqual(previews[previews.length - 1].taken_off, [],
            'the discarded draft\'s take-off rode into the next preview');
    });

    // ── the reorder point and Presets say what they do ─────────────────────
    //
    // The reorder point is the number the engineer set, with no stamp beside
    // it. Presets count the parts a preset was applied to, and say
    // so; a shape whose positions run different modes has a mark of its own.

    const advComposer = () => {
        const c = savedComposer();
        c.styles[0].advanced = { PLN_01: { reorder_point: 5 } };
        return c;
    };

    // The reorder point lives on the row's Auto reorder cell. ratio is
    // PART-A's parts a cycle as the composer read sends it (uop_ratios, above
    // 1 only); none, the read as it was.
    const reorderPop = async (ratio) => {
        const composer = advComposer();
        if (ratio > 1) composer.uop_ratios = { 'PART-A': ratio };
        const ctx = loadPage({ hash: '#style=1', flowspec: true, composer: composer });
        await settle();
        const b = makeElement('');
        b.classList.add('pd-sel');
        Object.assign(b.dataset, { act: 'pick', node: 'PLN_01', kind: 'reorder' });
        ctx.main.appendChild(b);
        // The pop's markup is a string here (no parser): the field and the
        // note line the page reads back are these, as it spells them.
        const field = makeElement('');
        Object.assign(field.dataset, { f: 'rp' });
        field.value = '5';
        field.focus = () => {};
        const note = makeElement('');
        note.className = 'none';
        note.dataset.rpnote = '';
        if (ratio) ctx.pop.querySelector = sel => (sel === '[data-f="rp"]' ? field : sel === '[data-rpnote]' ? note : null);
        bubble(b, 'click', ctx.doc);
        if (ctx.pop.hidden !== false) throw new Error('a click on the Auto reorder chip did not open its popover');
        return ratio ? Object.assign(ctx, { field: field, note: note }) : ctx.pop.innerHTML;
    };

    // THE POINT IS TYPED IN PARTS and says the UoP it makes above a ratio of
    // 1: PART-A at 8 a cycle, a point of 5 reads "= 0 UoP + 5 parts", 404 typed
    // reads "= 50 UoP + 4 parts". At 1 the note line is hidden and empty.
    await pin('a reorder point says the UoP it makes above a ratio of 1, and nothing at 1', async () => {
        const ctx = await reorderPop(8);
        const note = ctx.note;
        const input = ctx.field;
        if (ctx.pop.innerHTML.indexOf('data-rpnote') < 0) throw new Error('setup: the pop has no note line: ' + ctx.pop.innerHTML);
        if (note.textContent !== '= 0 UoP + 5 parts') throw new Error('at 8 a cycle the point of 5 reads ' + JSON.stringify(note.textContent));
        input.value = '404';
        bubble(input, 'input', ctx.doc);
        if (note.textContent !== '= 50 UoP + 4 parts') throw new Error('404 typed at 8 a cycle reads ' + JSON.stringify(note.textContent));
        const one = await reorderPop(1);
        const n1 = one.note;
        if (n1.textContent || n1.className !== 'none') throw new Error('at 1 a cycle the note line reads ' + JSON.stringify(n1 && n1.textContent) + ' as ' + (n1 && n1.className));
    });

    await pin('a reorder point is the number alone, with no source tag', async () => {
        const html = await reorderPop();
        if (html.indexOf('data-f="rp"') < 0) throw new Error('setup: no reorder point field: ' + html);
        if (html.indexOf('pd-src') >= 0) {
            throw new Error('the reorder point still draws a source tag: ' +
                (html.match(/<span class="pd-src[^>]*>[^<]*<\/span>/) || [''])[0]);
        }
    });

    const presetsView = () => ({
        presets: [
            { id: 7, name: 'Single up', version: 1, mode: 'single_robot', where: 'PLN_01', members: [], drifted: [] },
            { id: 8, name: 'Mixed pair', version: 1, mode: '', where: 'PLN_01 / PLN_02', members: [], drifted: [] },
        ],
        candidates: [{ shape_key: 'k1', mode: '', where: 'PLN_01 / PLN_02', members: [1, 2], member_names: ['Style A', 'Style B'] }],
    });
    const presetsPage = hash => loadPage({
        composer: savedComposer(), hash: hash,
        fetch: url => (url === '/api/processes/1/presets' ? okJSON(presetsView()) : null),
    });

    // A recipe counts the parts it was APPLIED TO, its drift a count of those;
    // a found shape names the parts whose flow runs it, on its own line.
    await pin('Recipes say what the count counts', async () => {
        const { root } = presetsPage('#tab=presets');
        await settle();
        const h = root.innerHTML;
        if (h.indexOf('<th>Recipe</th><th>Spots</th><th>Applied to</th><th>Saved</th>') < 0) {
            throw new Error('the recipes table heads its count ' + JSON.stringify((h.match(/<thead>.*?<\/thead>/) || [''])[0]));
        }
        if (h.indexOf('<th>Drift</th>') >= 0) throw new Error('Drift is still a column of its own');
        if (h.indexOf('<label>Found in your flows<small>a shape run by styles, not named yet</small></label>') < 0 ||
            h.indexOf('<div class="pd-cand" data-cand=') < 0) {
            throw new Error('the found shapes are not a field of lines: ' + JSON.stringify((h.match(/Found in your flows.{0,300}/) || [''])[0]));
        }
        if (h.indexOf('Used by') >= 0 || h.indexOf('<th>Run by</th>') >= 0) throw new Error('a found shape still heads a count column');
    });

    await pin('a preset applied to nothing says how a part gets on it', async () => {
        const { root } = presetsPage('#tab=presets;preset=7');
        await settle();
        const want = '<p class="pd-dim">Not applied to any part yet. Saving a preset from a flow does not ' +
            'apply it to that flow; Apply to parts… does.</p>';
        if (root.innerHTML.indexOf(want) < 0) {
            throw new Error('the empty member list reads ' +
                JSON.stringify((root.innerHTML.match(/<tr class="pd-memrow"><td colspan="5">(.*?)<\/td>/) || ['', ''])[1]));
        }
    });

    // A found shape is drawn by its mode; a recipe row by its name and spots,
    // so only the found shape carries the mark.
    await pin('a mixed shape draws its own mark', async () => {
        const { root } = presetsPage('#tab=presets');
        await settle();
        const want = '<span class="pd-shape"><span class="pd-mixed" aria-hidden="true"><i></i><i></i></span>' +
            '<span class="w" title="its positions run different modes">mixed</span>';
        const n = root.innerHTML.split(want).length - 1;
        if (n !== 1) {
            throw new Error('want the mixed mark on the mixed found shape (1), got ' + n + ': ' +
                JSON.stringify(root.innerHTML.match(/<span class="pd-shape">.*?<\/span><\/span>/g)));
        }
    });

    // ── the plant map: the key route walks it, and nothing draws it ──────────
    // With no map the key route's picker has nothing to offer, and says why.
    // Neither Settings' routing panel nor the Add-process sheet draws the map,
    // with one or without; the panel's heading is the page's own (the
    // server's summary counts backfill rows only).
    const plantMap = () => ({
        revision: 4,
        points: {
            SMN_010_a: { x: 0, y: 0 }, LM1: { x: 5, y: 0 }, PLN_01: { x: 10, y: 0 }, DN_001: { x: 10, y: 5 },
        },
        edges: [{ from: 'SMN_010_a', to: 'LM1' }, { from: 'LM1', to: 'PLN_01' }],
    });
    const mapComposer = map => {
        const c = savedComposer();
        c.cell.groups = { SMN_010: ['SMN_010_a'] };
        if (map) c.map = map;
        return c;
    };
    // What a drawn map would show, and the controls that would draw it.
    const MAP_MARKS = ['Show on map', 'Hide map', 'pd-maptoggle', 'pd-map', 'pd-rsmap', 'rs-zoom', 'pd-sheetmap',
        'pd-nomap', 'class="mp-', 'data-mapname', 'No plant map on this Edge yet'];
    const viaPop = async map => {
        const ctx = loadPage({ flowspec: true, composer: mapComposer(map) });
        await settle();
        const b = makeElement('');
        b.classList.add('pd-sel');
        Object.assign(b.dataset, { act: 'pick', node: 'PLN_01', kind: 'via:0' });
        ctx.main.appendChild(b);
        bubble(b, 'click', ctx.doc);
        if (ctx.pop.hidden !== false) throw new Error('a click on the key-route chip did not open its menu');
        return ctx.pop;
    };

    await pin('the key-route picker on an Edge with no plant map says so', async () => {
        const got = (await viaPop(null)).innerHTML;
        const want = '<button data-opt="0" class="on">shortest way</button>' +
            '<div class="none">No plant map on this Edge yet</div>';
        if (got !== want) throw new Error('the key-route menu reads\n      got  ' + got + '\n      want ' + want);
    });

    await pin('the key-route picker on an Edge with a plant map offers its waypoints', async () => {
        // The shared picker, the route on marked.
        const got = popWords(await viaPop(plantMap()));
        const want = '*shortest way | LM1';
        if (got !== want) throw new Error('the key-route menu reads\n      got  ' + got + '\n      want ' + want);
    });

    const routingView = {
        rows: [
            { id: 1, core_node_name: 'SMN_010', role: 'source', label: 'SMN_010', enabled: true, sequence: 1 },
            { id: 2, core_node_name: 'DN_001', role: 'destination', label: 'DN_001', enabled: true, sequence: 2 },
        ],
        summary: 'Derived from 1 backfill row.',
    };
    // Settings' Positions and routing: the set pick's host, and its heading.
    const settingsPage = map => {
        const host = pickerHost('sp-st');
        const ctx = loadPage({
            allowSheet: true, composer: mapComposer(map), hash: '#tab=settings', extraIds: { 'sp-st': host },
            fetch: url => (url === '/api/processes/1/routing-nodes' ? okJSON(routingView) : null),
        });
        return Object.assign(ctx, { host: host });
    };
    // Its heading line is the page's own; the routing set is the set pick's
    // three role boxes, each with what it is in where-the-bin-is words. No
    // map, with a plant map or without.
    const routingHead = '<div class="pd-sect"><h2>Positions and routing</h2><span class="pd-dim">the same pick as Add process</span></div>';
    const boxSubs = host => ['positions', 'source', 'staging', 'destination'].map(k => {
        const b = sp.box(host, k);
        return b ? findIn(b, '.setpick-t')[0].textContent.replace(/(needed|optional)?\d+$/, '') + ': ' + findIn(b, '.setpick-sub')[0].textContent : k + ': none';
    });

    for (const [said, map] of [['no plant map', null], ['a plant map', plantMap()]]) {
        await pin('the Positions and routing card on an Edge with ' + said + ' reads its own heading and role words, and draws no map', async () => {
            const { root, host } = settingsPage(map);
            await settle();
            const h = root.innerHTML;
            if (h.indexOf('<h2>Positions and routing</h2>') < 0) throw new Error('setup: the routing panel is not drawn');
            if (h.indexOf(routingHead) < 0) {
                throw new Error('the heading reads ' + JSON.stringify((h.match(/<h2>Positions and routing<\/h2>.*?<\/div>/) || [''])[0]));
            }
            if (h.indexOf('<h2>Routing set</h2>') >= 0) throw new Error('a Routing set section is still drawn beside the set pick');
            const subs = boxSubs(host);
            const want = ['Positions: the spots this process works', 'Inbound: where the bin comes from',
                'Staging: where a bin waits', 'Outbound: where the bin goes'];
            if (JSON.stringify(subs) !== JSON.stringify(want)) throw new Error('the boxes read ' + JSON.stringify(subs));
            if (JSON.stringify([sp.chips(host, 'source'), sp.chips(host, 'destination')]) !== '[["SMN_010"],["DN_001"]]') {
                throw new Error('the role boxes do not hold the routing set: ' + JSON.stringify([sp.chips(host, 'source'), sp.chips(host, 'destination')]));
            }
            if ((h + host.innerHTML).indexOf('backfill') >= 0) throw new Error('the server’s backfill sentence is still drawn');
            for (const mark of MAP_MARKS) {
                if ((h + host.innerHTML).indexOf(mark) >= 0) throw new Error('the routing panel still draws ' + mark);
            }
        });
    }

    // THE ROUTING PICKERS' WRITE IS ONE PUT WITH REMOVALS, from the set pick's
    // role boxes on the page's one Save.
    await pin('taking a routing name out of its box goes through on Save, in one write, and shows what it orphans', async () => {
        const warning = 'Removed DN_001. Recipes left without their destination (2): "A" and "B".';
        const sent = [];
        const host = pickerHost('sp-st');
        const { root } = loadPage({
            allowSheet: true, composer: mapComposer(null), hash: '#tab=settings', extraIds: { 'sp-st': host },
            fetch: (url, init) => {
                if (url === '/api/processes/1/routing-nodes' && init && init.method === 'PUT') {
                    sent.push(JSON.parse(init.body));
                    return okJSON({ status: 'ok', warnings: [warning] });
                }
                return url === '/api/processes/1/routing-nodes' ? okJSON(routingView) : null;
            },
        });
        await settle();
        // The routing set is a draft: Outbound's chip ×, then Save.
        sp.drop(host, 'destination', 'DN_001');
        await settle();
        if (sent.length) throw new Error('the × wrote before Save: ' + JSON.stringify(sent));
        findIn(root, '[data-set="save"]')[0].click();
        for (let i = 0; i < 4; i++) await settle();
        if (sent.length !== 1 || JSON.stringify(sent[0].remove) !== '[{"core_node_name":"DN_001","role":"destination"}]') {
            throw new Error('the removal sent ' + JSON.stringify(sent));
        }
        if (JSON.stringify(sent[0].nodes) !== '[{"core_node_name":"SMN_010","role":"source"}]') {
            throw new Error('the one write does not carry what the boxes still hold: ' + JSON.stringify(sent[0].nodes));
        }
        if (root.innerHTML.indexOf('<div class="pd-notice">' + warning.replace(/"/g, '&quot;')) < 0) {
            throw new Error('the warning is not said after the save');
        }
    });

    // The process sheet's set pick and part picker draw into hosts this
    // harness cannot find in the sheet's markup string.
    const procHosts = () => ({ 'sp-proc': pickerHost('sp-proc'), 'npk-parts': pickerHost('npk-parts'), 'pd-still': pickerHost('pd-still') });
    const addProcessSheet = async (map, hosts) => {
        hosts = hosts || procHosts();
        const { root, doc, sheet } = loadPage({ allowSheet: true, composer: mapComposer(map), extraIds: hosts });
        await settle();
        click(root, doc, { act: 'add-process' });
        await settle();
        if (!sheet().open) throw new Error('setup: the Add process sheet did not open');
        // The pickers are the shell's, drawn into their hosts.
        return sheet().el.innerHTML + Object.values(hosts).map(h => h.innerHTML).join('');
    };

    for (const [said, map] of [['no plant map', null], ['a plant map', plantMap()]]) {
        await pin('the Add process sheet on an Edge with ' + said + ' draws no map', async () => {
            const h = await addProcessSheet(map);
            for (const mark of MAP_MARKS) {
                if (h.indexOf(mark) >= 0) throw new Error('the Add process sheet still draws ' + mark);
            }
        });
    }

    // ONE SHEET MAKES A LINE: its name, its operator
    // screen (blank: named after the process), its group, its positions and
    // routing set on the set pick, and its parts. Only the name is needed.
    await pin('Add process asks a name, its operator screen, a group, the set pick and its parts', async () => {
        const hosts = procHosts();
        const h = await addProcessSheet(plantMap(), hosts);
        for (const want of ['data-f="name"', '<label>Operator screen<small>blank: named after the process</small></label>', 'data-f="screen"',
            '<label>Group<small>groups processes on the list</small></label>', 'id="sp-proc"', 'id="npk-parts"']) {
            if (h.indexOf(want) < 0) throw new Error('the sheet does not draw ' + want + ': ' + h.slice(0, 400));
        }
        const boxes = findIn(hosts['sp-proc'], '.setpick-box').map(b => b.getAttribute('data-box') + (b.classList.contains('is-needed') ? '!' : ''));
        if (JSON.stringify(boxes) !== '["positions!","source!","staging","destination!"]') throw new Error('the set pick\'s boxes read ' + JSON.stringify(boxes));
        if (sp.active(hosts['sp-proc']) !== 'positions') throw new Error('the set pick opens on ' + sp.active(hosts['sp-proc']));
        if (hosts['npk-parts'].innerHTML.indexOf('find a part by name') < 0) throw new Error('no part picker under Parts');
        for (const gone of ['data-f="description"', 'Show on map', 'pd-sheetmap', 'data-bucket=']) {
            if (h.indexOf(gone) >= 0) throw new Error('the Add process sheet still asks ' + gone);
        }
    });

    // THE SAME ONE LIST AS SETTINGS (the shared pick; flatSetPick).
    await pin('Add process\'s set pick is the one list: the views, then the prefixes; Groups only lists the groups', async () => {
        const hosts = procHosts();
        const nodes = [{ name: 'PLN_07', node_type: 'storage' }, { name: 'SMN_010', node_type: 'storage' }, { name: 'SMN_011', node_type: 'storage' },
            { name: 'Supermarket', node_type: 'NGRP', members: ['SMN_010', 'SMN_011'] }];
        const ctx = loadPage({
            allowSheet: true, composer: savedComposer(), extraIds: hosts,
            fetch: url => (url === '/api/core-nodes' ? okJSON(nodes) : url === '/api/payload-catalog' || url === '/api/process-nodes' ? okJSON([]) : null),
        });
        await settle();
        click(ctx.root, ctx.doc, { act: 'add-process' });
        await settle();
        flatSetPick(hosts['sp-proc'], ['Supermarket'], ['PLN', 'SMN']);
    });

    // CREATE IS ONE CHAIN: the process, its screen named as typed or after
    // the process, the positions claimed on that screen, the routing set in
    // one write with its roles in the order picked, the part set. It stops at
    // the first refusal, saying what landed, and the next press resumes there:
    // nothing made is made twice.
    const createPage = (refuse) => {
        const hosts = procHosts();
        const writes = [];
        const nodes = ['PLN_07', 'PLN_08', 'SMN_010', 'SMN_011', 'STG_01', 'DN_001'].map(name => ({ name, node_type: 'storage' }));
        const ctx = loadPage({
            allowSheet: true, composer: savedComposer(), extraIds: hosts,
            fetch: (url, init) => {
                const method = (init && init.method) || 'GET';
                if (url === '/api/core-nodes') return okJSON(nodes);
                if (url === '/api/payload-catalog') return okJSON([{ code: 'PART-A', name: 'Part A' }, { code: 'PART-B', name: 'Part B' }]);
                if (url === '/api/process-nodes') return okJSON([]);
                if (method === 'GET') return null;
                writes.push({ method: method, url: url, body: JSON.parse(init.body) });
                if (url === refuse) {
                    refuse = '';
                    return Promise.resolve({ ok: false, status: 400, json: async () => ({ error: 'SMN_011 is a lane' }) });
                }
                if (url === '/api/processes') return okJSON({ id: 5 });
                if (url === '/api/operator-stations') return okJSON({ id: 40 });
                return okJSON({ status: 'ok' });
            },
        });
        return Object.assign(ctx, { hosts: hosts, writes: writes });
    };
    const typeProc = (ctx, name, screen) => {
        const n = makeElement(''), s = makeElement('');
        n.value = name;
        s.value = screen;
        ctx.scrim._sheetFields = { name: n, screen: s };
    };
    const stillLine = ctx => plain(ctx.hosts['pd-still'].innerHTML);

    await pin('Create is one chain of five writes; a refusal stops it, says what landed, and the next Create resumes there', async () => {
        const ctx = createPage('/api/processes/5/routing-nodes');
        const writes = ctx.writes;
        await settle();
        typeProc(ctx, 'Press 9', '');
        click(ctx.root, ctx.doc, { act: 'add-process' });
        await settle();
        const set = ctx.hosts['sp-proc'];
        pk.pick(set, 'PLN_07');
        pk.pick(set, 'PLN_08');
        sp.open(set, 'source');
        pk.pick(set, 'SMN_011');
        pk.pick(set, 'SMN_010');
        sp.open(set, 'staging');
        pk.pick(set, 'STG_01');
        sp.open(set, 'destination');
        pk.pick(set, 'DN_001');
        pk.pick(ctx.hosts['npk-parts'], 'PART-B');
        await settle();
        if (writes.length) throw new Error('a pick wrote before Create: ' + JSON.stringify(writes));
        if (stillLine(ctx)) throw new Error('the still-to-pick line speaks with every needed box filled: ' + JSON.stringify(stillLine(ctx)));
        ctx.sheet().ok();
        for (let i = 0; i < 3; i++) await settle();
        const want = [
            ['POST', '/api/processes'],
            ['POST', '/api/operator-stations'],
            ['PUT', '/api/operator-stations/40/claimed-nodes'],
            ['PUT', '/api/processes/5/routing-nodes'],
        ];
        const got = writes.map(w => [w.method, w.url]);
        if (JSON.stringify(got) !== JSON.stringify(want)) throw new Error('the chain up to the refusal wrote ' + JSON.stringify(got));
        if (writes[1].body.process_id !== 5 || writes[1].body.name !== 'Press 9') {
            throw new Error('the screen is not named after the process, on it: ' + JSON.stringify(writes[1].body));
        }
        if (JSON.stringify(writes[2].body) !== '{"nodes":["PLN_07","PLN_08"]}') throw new Error('the positions claimed ' + JSON.stringify(writes[2].body));
        const rows = JSON.stringify(writes[3].body);
        if (rows !== JSON.stringify({ nodes: [{ core_node_name: 'SMN_011', role: 'source' }, { core_node_name: 'SMN_010', role: 'source' },
            { core_node_name: 'STG_01', role: 'staging' }, { core_node_name: 'DN_001', role: 'destination' }] })) {
            throw new Error('the routing set is not one write, roles in the order picked: ' + rows);
        }
        const status = ctx.scrim._lastSheetStatus.textContent;
        const says = 'The process was created; its screen added; its positions claimed. Its routing set was refused: SMN_011 is a lane';
        if (status !== says) throw new Error('the refusal reads ' + JSON.stringify(status) + '\n      want ' + JSON.stringify(says));
        if (!ctx.sheet().open) throw new Error('the sheet closed on a refusal');
        ctx.sheet().ok();
        for (let i = 0; i < 4; i++) await settle();
        const again = writes.slice(4).map(w => [w.method, w.url]);
        if (JSON.stringify(again) !== JSON.stringify([['PUT', '/api/processes/5/routing-nodes'], ['PUT', '/api/processes/5/payloads']])) {
            throw new Error('the second Create did not resume at the refused write: ' + JSON.stringify(again));
        }
        if (JSON.stringify(writes[5].body) !== '{"payloads":["PART-B"]}') throw new Error('the part set wrote ' + JSON.stringify(writes[5].body));
        if (ctx.sheet().open) throw new Error('the sheet is still open after the chain landed');
    });

    // ONLY THE NAME IS NEEDED: a process with nothing picked is the process and
    // its screen, named as typed, and nothing else is written.
    await pin('Create with only a name writes the process and its typed screen, and no empty set', async () => {
        const ctx = createPage('');
        await settle();
        typeProc(ctx, 'Press 9', 'Press 9 HMI');
        click(ctx.root, ctx.doc, { act: 'add-process' });
        await settle();
        if (stillLine(ctx) !== 'Still to pick: Positions, Inbound, Outbound. You can also finish it in Setup.') {
            throw new Error('the still-to-pick line reads ' + JSON.stringify(stillLine(ctx)));
        }
        ctx.sheet().ok();
        for (let i = 0; i < 3; i++) await settle();
        const got = ctx.writes.map(w => w.method + ' ' + w.url + ' ' + (w.body.name || ''));
        if (JSON.stringify(got) !== JSON.stringify(['POST /api/processes Press 9', 'POST /api/operator-stations Press 9 HMI'])) {
            throw new Error('Create wrote ' + JSON.stringify(got));
        }
    });

    // ── the list, Add process and the rail say what they mean ────────────────
    // The list's search finds a process by any of its styles. A picker's search
    // field names what it searches; the Group field says what a group does; a
    // refused name stops being reported once the engineer types; the rail
    // names a position the way the rest of the page does.
    const listPage = () => {
        const q = makeElement('pd-q');
        const ctx = loadPage({
            search: '?list',
            styles: [
                { id: 1, process_id: 1, name: 'Style A' },
                { id: 2, process_id: 1, name: 'Style B' },
            ],
            extraIds: { 'pd-q': q },
        });
        return Object.assign(ctx, { q });
    };

    await pin('a list row carries every style name of its process as search text', async () => {
        const { root } = listPage();
        await settle();
        if (root.innerHTML.indexOf('<tr data-open="1" data-hay="Style A · Style B">') < 0) {
            throw new Error('the row reads ' + JSON.stringify((root.innerHTML.match(/<tr data-open[^>]*>/) || [''])[0]));
        }
    });

    await pin('the list search finds a process by a style that is not running', async () => {
        const { root, doc, q } = listPage();
        await settle();
        const hay = (root.innerHTML.match(/<tr data-open="1"(?: data-hay="([^"]*)")?>/) || [])[1];
        const tr = makeElement('');
        if (hay !== undefined) tr.dataset.hay = hay;
        for (const text of ['Press 1', '—', 'Style A', '2', 'on', 'not wired', 'off', '0', 'Running Style A']) {
            const td = makeElement('');
            td.textContent = text;
            tr.children.push(td);
        }
        const acts = makeElement('');
        acts.classList.add('pd-acts');
        acts.textContent = 'FlowsSettings';
        tr.children.push(acts);
        root.querySelectorAll = sel => (sel === '.pd-tbl tbody tr' ? [tr] : []);
        q.value = 'style b';
        bubble(q, 'input', doc);
        if (tr.hidden) throw new Error('searching "style b" hid the process that has Style B');
        q.value = 'style c';
        bubble(q, 'input', doc);
        if (!tr.hidden) throw new Error('searching "style c" kept a process with no such style');
    });


    await pin('the Group field says what a group does, on both sheets', async () => {
        const add = await addProcessSheet(null);
        if (add.indexOf('<label>Group<small>groups processes on the list</small></label>') < 0) {
            throw new Error('the Add process Group help reads ' + JSON.stringify((add.match(/<label>Group.*?<\/label>/) || [''])[0]));
        }
        const { root } = loadPage({ allowSheet: true, composer: savedComposer(), hash: '#tab=settings' });
        await settle();
        if (root.innerHTML.indexOf('groups processes on the list') < 0) {
            throw new Error('the Settings Group help does not say "groups processes on the list"');
        }
        if (/pure taxonomy/.test(add + root.innerHTML)) throw new Error('"pure taxonomy" is still drawn');
    });

    // The back positions line is the Staging box's note on the set pick, its
    // verb agreeing with the count.
    await pin('the routing set names one back position in the singular', async () => {
        const said = async backs => {
            const composer = savedComposer();
            composer.cell.positions = composer.cell.positions.concat(backs.map((n, i) => ({ core_node_name: n, kind: 'back', sequence: 2 + i })));
            const rows = { rows: [{ id: 1, core_node_name: 'SMN_010', role: 'source', label: 'SMN_010', enabled: true, sequence: 1 }] };
            const host = pickerHost('sp-st');
            loadPage({ allowSheet: true, composer, hash: '#tab=settings', extraIds: { 'sp-st': host },
                fetch: url => (url === '/api/processes/1/routing-nodes' ? okJSON(rows) : null) });
            await settle();
            const notes = ['positions', 'source', 'destination'].filter(k => findIn(sp.box(host, k), '.setpick-note').length);
            if (notes.length) throw new Error('the back positions are said under ' + JSON.stringify(notes) + ' too');
            return serializeMade(findIn(sp.box(host, 'staging'), '.setpick-note')[0] || textNode(''));
        };
        const got = [await said(['SLN_003']), await said(['SLN_003', 'SLN_004'])];
        const want = ['<small class="setpick-note">SLN_003 is a back position and always available</small>',
            '<small class="setpick-note">SLN_003, SLN_004 are back positions and always available</small>'];
        if (JSON.stringify(got) !== JSON.stringify(want)) {
            throw new Error('the back positions line: got ' + JSON.stringify(got) + ', want ' + JSON.stringify(want));
        }
    });

    // TO FIT ONE SCREEN AT 900 PX the sheet carries no notes: the
    // routing set's and the part set's sentences are Settings'.
    await pin('the Add process sheet repeats no note Settings carries', async () => {
        const h = await addProcessSheet(null);
        if (/<p class="pd-note">/.test(h)) {
            throw new Error('the sheet draws a note: ' + JSON.stringify((h.match(/<p class="pd-note">.*?<\/p>/) || [''])[0]));
        }
    });

    await pin('a refused name stops being reported once the engineer types', async () => {
        const { root, doc, scrim, sheet } = loadPage({ allowSheet: true, composer: mapComposer(null) });
        await settle();
        const status = wireSheet(scrim, '');
        const name = scrim.querySelector('[data-f="name"]');
        click(root, doc, { act: 'add-process' });
        await settle();
        sheet().ok();
        await settle();
        if (status.textContent !== 'A process needs a name.') {
            throw new Error('setup: the empty name was not refused, the line reads ' + JSON.stringify(status.textContent));
        }
        name.value = 'Press 9';
        name.parentNode = scrim;
        bubble(name, 'input', doc);
        if (status.textContent !== '') throw new Error('the refusal still reads ' + JSON.stringify(status.textContent));
        if (/\bbad\b/.test(status.className)) throw new Error('the line is still marked bad: ' + status.className);
    });

    // THE STATE CELL IS DATA, TONED BY WHAT IS TRUE. The running style's name
    // is typed by an engineer, so it is escaped like every other cell. The ok
    // tone marks a process making a part; a changeover is not that. The name
    // sits in its own no-wrap box so a hyphenated name breaks only after
    // "Running", and ellipsises with the full name in its title.
    await pin('the list state cell escapes the style name and tones only a running part', async () => {
        const q = makeElement('pd-q');
        const { root } = loadPage({
            search: '?list',
            processes: [
                { id: 1, name: 'Press 1', group_id: 0, active_style_id: 1 },
                { id: 2, name: 'Press 2', group_id: 0, active_style_id: 2, target_style_id: 3 },
            ],
            styles: [
                { id: 1, process_id: 1, name: 'LOADER-<b>&-RUN' },
                { id: 2, process_id: 2, name: 'Style B' },
                { id: 3, process_id: 2, name: 'Style C' },
            ],
            extraIds: { 'pd-q': q },
        });
        await settle();
        const cell = id => {
            const tr = (root.innerHTML.match(new RegExp('<tr data-open="' + id + '".*?</tr>')) || [''])[0];
            const m = tr.match(/<span class="pd-state([^"]*)">(.*?)<\/span><\/td>/);
            if (!m) throw new Error('setup: no state cell in row ' + id + ': ' + JSON.stringify(tr));
            return { cls: m[1].trim().split(/\s+/), html: m[2] };
        };
        const run = cell(1);
        if (/<b>/.test(run.html)) throw new Error('the style name is not escaped: ' + JSON.stringify(run.html));
        if (run.cls.indexOf('running') < 0) throw new Error('a running part is not toned running: ' + JSON.stringify(run.cls));
        const want = 'Running <span class="pd-statename" title="LOADER-&lt;b&gt;&amp;-RUN">LOADER-&lt;b&gt;&amp;-RUN</span>';
        if (run.html !== want) throw new Error('the running cell reads ' + JSON.stringify(run.html));
        const co = cell(2);
        if (co.cls.indexOf('running') >= 0) throw new Error('a changeover is toned running');
        if (co.html !== 'Changing over') throw new Error('the changeover cell reads ' + JSON.stringify(co.html));
        const css = fs.readFileSync(path.join(SRC_DIR, '..', '..', 'css', 'processes-desktop.css'), 'utf8');
        const rule = (css.match(/\.pd-statename\s*\{([^}]*)\}/) || [])[1] || '';
        // ON ONE LINE AND WHOLE: the cell says what is running, so the name
        // must neither break at its hyphens nor be cut to an ellipsis; the
        // list's columns size to it instead.
        if (!/white-space:\s*nowrap/.test(rule)) {
            throw new Error('.pd-statename does not hold the name on one line: ' + JSON.stringify(rule));
        }
        if (/text-overflow|overflow:\s*hidden|max-width/.test(rule)) {
            throw new Error('.pd-statename cuts the name it should show whole: ' + JSON.stringify(rule));
        }
    });

    await pin('the rail names each position in full', async () => {
        const c = savedComposer();
        c.styles[0].claim_nodes = ['PLN_01', 'PLN_02'];
        const { root } = loadPage({ composer: c });
        await settle();
        const sub = (root.innerHTML.match(/<div class="pd-row[^"]*" data-style="1">.*?<div class="s">(.*?)<\/div><\/div>/) || [])[1];
        if (sub === undefined) throw new Error('setup: the rail row for Style A is not drawn');
        if (sub.indexOf('PLN_01/PLN_02') < 0 || /\bP0[12]\b/.test(sub)) {
            throw new Error('the rail sub-line reads ' + JSON.stringify(sub));
        }
    });

    // THE RAIL IS RECIPES, THEN STYLES, each under its own label, and a
    // recipe row opens that recipe as a draft to change and save again.
    await pin('the rail lists the recipes, then the styles', async () => {
        const { root } = loadPage({});
        await settle();
        const h = root.innerHTML;
        const r = h.indexOf('Recipes · 1'), st = h.indexOf('Styles · 1');
        if (r < 0 || st < 0 || r > st) throw new Error('rail order: ' + h.slice(h.indexOf('pd-rail'), h.indexOf('pd-rail') + 600));
        if (h.indexOf('data-act="recipe-open" data-preset="7"') < 0) throw new Error('no row for recipe 7');
        if (h.indexOf('data-act="new-recipe"') < 0) throw new Error('no + New recipe');
    });

    // A PROCESS WITH A RECIPE IS DRAWN BY RELATION, AND A RECIPE IS ONE
    // STATION'S. The process-wide cell holds a press station's spots, the
    // on-deck slot it shares, and an unloader's window; the style picture
    // draws all of them, the recipe draft its own station and the shared
    // slot, not the unloader's window, two far columns off.
    await pin('the recipe draft draws its own station, by relation', async () => {
        const io = { inbound_source: 'SMN_010', outbound_destination: 'DN_001' };
        const head = Object.assign({ core_node_name: 'PLN_02', role: 'produce', swap_mode: 'two_robot_press_index',
            paired_core_node: 'PLN_01', payload_code: 'PART-A' }, io);
        const composer = {
            styles: [{ id: 1, name: 'Style A', claims: [head], parts: ['PART-A'], advanced: {} }],
            routing: [
                { core_node_name: 'SMN_010', role: 'source', label: 'SMN_010', enabled: true, sequence: 1 },
                { core_node_name: 'DN_001', role: 'destination', label: 'DN_001', enabled: true, sequence: 2 },
            ],
            presets: [{ id: 7, name: 'Two up', mode: 'two_robot_press_index', where: 'PLN_02',
                cells: { PLN_02: Object.assign({}, head, { payload_code: '' }) } }],
            palette: ['PART-A'],
            cell: {
                geometry: true,
                positions: [
                    { core_node_name: 'PLN_01', kind: 'back', sequence: 1, x: 10, y: 20.5 },
                    { core_node_name: 'PLN_02', kind: 'front', sequence: 2, x: 11, y: 20, station_id: 18 },
                    { core_node_name: 'PLN_03', kind: 'front', sequence: 3, x: 12, y: 20, station_id: 18 },
                    { core_node_name: 'ULN_02', kind: 'front', sequence: 4, x: 100, y: 20, station_id: 25 },
                ],
                groups: {},
            },
        };
        const { pic, svg } = pictureFrame(1084);
        const { doc, main, win, root } = loadPage({ composer, extraIds: { 'pd-svg': svg }, realPicture: true });
        main.appendChild(pic);
        await settle();
        const names = () => (win.pictureViews[win.pictureViews.length - 1].cell.positions || []).map(p => p.core_node_name).join(' ');
        const last = () => win.pictureCalls[win.pictureCalls.length - 1] || {};
        if (!win.pictureCalls.length) throw new Error('setup: the page never drew the picture');
        if (last().relation !== true) throw new Error('the style picture of a process with a recipe asked for relation: ' + last().relation);
        // FREE POSITIONS FOLD: the style uses PLN_02 and
        // its pair PLN_01, and "show them" draws the whole process cell.
        if (names() !== 'PLN_01 PLN_02') throw new Error('the style picture draws more than it uses; it drew ' + names());
        if (root.innerHTML.indexOf('<div class="pd-freeline">2 more positions on this process are free · ' +
            '<button class="pd-dimlink" data-act="free-toggle">show them</button></div>') < 0) {
            throw new Error('no fold line: ' + (root.innerHTML.match(/<div class="pd-freeline">.*?<\/div>/) || ['(none)'])[0]);
        }
        // The POSITIONS line names no free positions (one "+ Add a position",
        // the dashed row; the fold line is the count).
        if (/<span>2 free<\/span>| are free<\/span>/.test(root.innerHTML)) throw new Error('the POSITIONS line still lists the free names');
        click(main, doc, { act: 'free-toggle' });
        await settle();
        if (names() !== 'PLN_01 PLN_02 PLN_03 ULN_02') throw new Error('the style picture draws the whole process cell; it drew ' + names());
        const row = makeElement('');
        row.dataset.act = 'recipe-open';
        row.dataset.preset = '7';
        main.appendChild(row);
        bubble(row, 'click', doc);
        await settle();
        if (names() !== 'PLN_01 PLN_02 PLN_03') throw new Error('the recipe draft drew ' + names() + ' — want its station and the stationless slot');
        if (last().relation !== true) throw new Error('the recipe draft asked for relation: ' + last().relation);
        if (/data-pos="ULN_02"/.test(svg.innerHTML) || !/data-pos="PLN_01"/.test(svg.innerHTML)) {
            throw new Error('the recipe draft markup: ' + (svg.innerHTML.match(/data-pos="[^"]+"/g) || []).join(' '));
        }
    });

    // A STYLE BUILT ON THE HMI REACHES THE RAIL WITHOUT A RELOAD: the rail's
    // own re-read redraws its lists and nothing else. It reads the lists
    // alone (…/composer/lists), not the whole composer with its plant map.
    await pin('a style built on a station appears in the rail on its next read', async () => {
        const intervals = [];
        const body = makeElement('pd-rail-body');
        loadPage({
            intervals, extraIds: { 'pd-rail-body': body },
            fetch: url => {
                const styles = [{ id: 1, name: 'Style A', claims: [], parts: [], advanced: {} }];
                if (/\/api\/processes\/1\/composer$/.test(url)) {
                    return Promise.resolve({ ok: true, json: async () => ({ styles: styles, routing: [], presets: [],
                        palette: [], cell: { positions: [], groups: {} } }) });
                }
                if (!/\/api\/processes\/1\/composer\/lists$/.test(url)) return null;
                styles.push({ id: 2, name: 'Style B', claim_count: 2, claims: [], parts: [], advanced: {} });
                return Promise.resolve({ ok: true, json: async () => ({ styles: styles, presets: [] }) });
            },
        });
        await settle();
        if (!intervals.length) throw new Error('the page sets no re-read interval');
        intervals[0]();
        await settle();
        if (body.innerHTML.indexOf('Style B') < 0) throw new Error('the rail did not pick up Style B: ' + body.innerHTML.slice(0, 300));
    });

    // THE GATE IS A SENTENCE IN THE HEADER'S OWN TEXT STYLE. It is decided in
    // Settings and only read here, so it is drawn as words — no pill border,
    // no chip, no second door to the Settings tab.
    await pin('the app bar states the gate as plain text', async () => {
        for (const [off, words] of [[false, 'HMI setup on: operators set up styles'], [true, 'HMI setup off: operators pick from the styles']]) {
            const { root } = loadPage({ gateOff: off });
            await settle();
            const want = '<div class="pd-spacer"></div><div class="pd-gate">' + words + '</div></div>';
            if (root.innerHTML.indexOf(want) < 0) {
                throw new Error('the app bar ends ' + JSON.stringify((root.innerHTML.match(/<div class="pd-spacer"><\/div>.*?<\/div><\/div>/) || [''])[0]));
            }
        }
        const css = fs.readFileSync(path.join(SRC_DIR, '..', '..', 'css', 'processes-desktop.css'), 'utf8');
        if (/\.pd-pill\b/.test(css)) throw new Error('processes-desktop.css still styles .pd-pill');
    });

    // ── a flow Core refused says so under its row ───────────────────────────
    // Core's node list names the station holding a node Core refused this
    // Edge's claim or position at (refused_holder, with claimed_by, as Core
    // sends both). The positions table says so under the row whose node, or
    // whose paired node, it is, and a row Core took says nothing. The table
    // reads the node list itself, so the sentence needs no picker opened: it
    // draws again when the list lands (redrawPositionsTable writes #pd-posbox,
    // a built host here, whose markup is read).
    const refusedNodes = holders => url => (url === '/api/core-nodes'
        ? okJSON(Object.keys(holders).map(name => Object.assign({ name, node_type: 'PLN' },
            holders[name] ? { claimed_by: holders[name], refused_holder: holders[name] } : {})))
        : null);
    const posbox = () => ({ 'pd-posbox': makeElement('pd-posbox') });
    const refusedRows = (root, hosts) => {
        const html = hosts['pd-posbox'].outerHTML || root.innerHTML;
        const at = html.indexOf('id="pd-postbl"');
        const table = at < 0 ? '' : html.slice(at, html.indexOf('</table>', at));
        const out = {};
        let row = '';
        for (const m of table.matchAll(/<tr class="[^"]*" data-row="([^"]+)"|<tr class="pd-refusedrow"><td[^>]*><div class="pd-refusal">([^<]*)<\/div>/g)) {
            if (m[1]) row = m[1];
            else out[row] = m[2];
        }
        return out;
    };

    await pin('a claim Core refused says so under its row, naming the node and the station that holds it', async () => {
        const hosts = posbox();
        const { root } = loadPage({ flowspec: true, composer: savedComposer(), extraIds: hosts,
            fetch: refusedNodes({ PLN_01: 'Line B', PLN_02: '' }) });
        await settle();
        const got = refusedRows(root, hosts);
        const want = { PLN_01: 'Core has not taken this flow: PLN_01 is claimed by Line B. A node may be claimed by ' +
            'one station only: pick another node, or remove the claim on Line B first.' };
        if (JSON.stringify(got) !== JSON.stringify(want)) {
            throw new Error('the refused rows read ' + JSON.stringify(got) + ', want ' + JSON.stringify(want));
        }
    });

    await pin('a row whose paired node Core refused says so, naming the paired node; the other row says nothing', async () => {
        const hosts = posbox();
        const { root } = loadPage({
            extraIds: hosts,
            processes: [{ id: 1, name: 'Press 6', group_id: 0, active_style_id: 1, flow_composer_enabled: true }],
            styles: [{ id: 1, process_id: 1, name: 'SYN-RUN' }],
            stations: [{ id: 18, process_id: 1, name: 'Press 6 Operator Screen' }],
            flowspec: true, composer: press6Composer(),
            fetch: refusedNodes({ PLN_005: 'Line B', PLN_008: '', PLN_010: '', PLN_012: '' }),
        });
        await settle();
        const got = refusedRows(root, hosts);
        const want = { PLN_010: 'Core has not taken this flow: PLN_005 is claimed by Line B. A node may be claimed by ' +
            'one station only: pick another node, or remove the claim on Line B first.' };
        if (JSON.stringify(got) !== JSON.stringify(want)) {
            throw new Error('the refused rows read ' + JSON.stringify(got) + ', want ' + JSON.stringify(want));
        }
    });

    await pin('a node another station claims but Core did not refuse draws no refusal', async () => {
        const hosts = posbox();
        const { root } = loadPage({ flowspec: true, composer: savedComposer(), extraIds: hosts,
            fetch: url => (url === '/api/core-nodes' ? okJSON([{ name: 'PLN_01', node_type: 'PLN', claimed_by: 'Line B' }]) : null) });
        await settle();
        const got = refusedRows(root, hosts);
        if (Object.keys(got).length) throw new Error('a row Core took reads refused: ' + JSON.stringify(got));
    });

    // ── a free position Core refused is drawn as refused in the picture ─────
    // Core refuses a second station's position at a node another station
    // holds, with no claim on either side, and names the holder in
    // refused_holder alone (claimed_by names claims). Such a position is in
    // no flow, so the table has no row to say it under; "show them" draws it
    // in the picture, and there it is drawn as refused, in the words Settings'
    // Positions box gives it: "not taken by Core:" a line under the card's own
    // word, "claimed by H" its red pill. A free position Core took, or another
    // station claims with no refusal here, is drawn as before. cardSays reads
    // one card back: "refused: " for the alarm outline, then its lines and
    // pill, " | " between them.
    const cardSays = (svg, n) => {
        const g = new RegExp('<g class="([^"]*)" data-pos="' + n + '"').exec(svg);
        if (!g) return null;
        const words = [...cardMarkup(svg, n).matchAll(/<text class="(?:ln|needlbl)"[^>]*>(.*?)<\/text>/g)]
            .map(m => m[1].replace(/<[^>]*>/g, ''));
        return (/\bbad\b/.test(g[1]) ? 'refused: ' : '') + words.join(' | ');
    };
    const freeComposer = claims => Object.assign(savedComposer(), {
        styles: [Object.assign(savedComposer().styles[0], { claims: claims })],
        cell: { positions: ['PLN_01', 'PLN_02', 'PLN_03', 'PLN_04'].map((n, i) => ({
            core_node_name: n, kind: 'front', sequence: i + 1 })), groups: {} },
    });
    const freeNodes = url => (url === '/api/core-nodes' ? okJSON([
        { name: 'PLN_01', node_type: 'PLN' }, { name: 'PLN_02', node_type: 'PLN', refused_holder: 'Line B' },
        { name: 'PLN_03', node_type: 'PLN' }, { name: 'PLN_04', node_type: 'PLN', claimed_by: 'Line C' },
    ]) : null);
    const notRefused = (svg, names) => {
        for (const n of names) {
            const says = cardSays(svg, n);
            if (says === null) throw new Error(n + ' is not drawn: ' + (svg.match(/data-pos="[^"]+"/g) || []).join(' '));
            if (/^refused: |not taken by Core/.test(says)) throw new Error(n + ' is drawn as refused: ' + says);
        }
    };

    await pin('a free position Core refused alone is drawn as refused when shown, in Settings\' words', async () => {
        const { pic, svg } = pictureFrame(1084);
        const { doc, main } = loadPage({ flowspec: true, composer: freeComposer(savedComposer().styles[0].claims),
            extraIds: { 'pd-svg': svg }, realPicture: true, fetch: freeNodes });
        main.appendChild(pic);
        await settle();
        if (cardSays(svg.innerHTML, 'PLN_02') !== null) throw new Error('setup: the fold drew PLN_02 before "show them"');
        click(main, doc, { act: 'free-toggle' });
        await settle();
        const want = 'refused: position | not taken by Core: | claimed by Line B';
        if (cardSays(svg.innerHTML, 'PLN_02') !== want) {
            throw new Error('PLN_02 reads ' + JSON.stringify(cardSays(svg.innerHTML, 'PLN_02')) + ', want ' + JSON.stringify(want));
        }
        notRefused(svg.innerHTML, ['PLN_01', 'PLN_03', 'PLN_04']);
    });

    await pin('a refused position the picture drew before Core\'s node list landed is drawn as refused once it lands', async () => {
        // A flow that uses nothing yet draws every position at once, before
        // the node list the table asked for is read.
        const { pic, svg } = pictureFrame(1084);
        const { main } = loadPage({ flowspec: true, composer: freeComposer([]),
            extraIds: { 'pd-svg': svg }, realPicture: true, fetch: freeNodes });
        main.appendChild(pic);
        await settle();
        const want = 'refused: position | not taken by Core: | claimed by Line B';
        if (cardSays(svg.innerHTML, 'PLN_02') !== want) {
            throw new Error('PLN_02 reads ' + JSON.stringify(cardSays(svg.innerHTML, 'PLN_02')) + ', want ' + JSON.stringify(want));
        }
        notRefused(svg.innerHTML, ['PLN_01', 'PLN_03', 'PLN_04']);
    });

    await recipeGroupPins({ pin, okJSON, click, wireSheet, wireOptions, chip, settle });
    if (!nodeProcess.argv[2]) await settingsPositionsPins({ pin, okJSON, click, wireSheet, settle });
    if (!nodeProcess.argv[2]) await settingsSectionsPins({ pin, okJSON, click, settle });

    if (failures > 0) {
        console.error('FAILED: ' + failures + ' of ' + (failures + checks));
        nodeProcess.exit(1);
    }
    console.log('OK: ' + checks + ' checks passed');
    nodeProcess.exit(0);
}

// ── recipe groups: the engineer's editor in the recipe draft ─────────────────
// Set up groups lays out one card per part from the cells; In from / Out to
// are the ★ cell's fields; a group's Advanced is the sheet in group scope
// (groups[i].advanced); the picture fades and tags by focus, its layout held
// by the groups' pairs; "On the floor" is the SAVED card's; New style's Spots
// step mints the moves. P6XY is a synthetic press: spots in three columns and
// three rows, an on-deck spot at each end, an unloader far off; names only.
// TestDesktopRecipeGroups_TheDeployNoteWalks hands this script the Press 6
// fixture's read (`--walk <read> <out>`) and the saved version's
// (`--floor <read> <out>`), and posts what the page posted to the real router.
const P6XY = {
    PLN_005: [0, 0.55], PLN_006: [0.6, 0], PLN_007: [3.5, 0], PLN_008: [4.5, 0.6], PLN_009: [0.95, 0],
    PLN_010: [0.6, 0.4], PLN_011: [0.95, 0.4], PLN_012: [3.5, 0.4], PLN_013: [0.6, 0.8], PLN_014: [0.95, 0.8],
    PLN_015: [3.5, 0.8],
};
const p6cell = (head, deck, dest) => ({ core_node_name: head, role: 'produce', swap_mode: 'two_robot_press_index',
    payload_code: '', paired_core_node: deck, inbound_source: 'SMN_BUF', outbound_destination: dest });
const p6claim = (head, deck, part, dest) => Object.assign(p6cell(head, deck, dest), { payload_code: part });
// The recipe's groups, as the server stores and the desktop reads them.
const P6_GROUPS = () => [
    { of: 'PLN_006', name: 'Left Hand', spots: [
        { core_node_name: 'PLN_006', paired_core_node: ['PLN_005'] },
        { core_node_name: 'PLN_010', paired_core_node: ['PLN_005'] }] },
    { of: 'PLN_007', name: 'Right Hand', spots: [
        { core_node_name: 'PLN_007', paired_core_node: ['PLN_008'] },
        { core_node_name: 'PLN_012', paired_core_node: ['PLN_008'] }],
    advanced: { reorder_point: 1, auto_reorder: true } },
];
// The card's places for that recipe, in the shape domain.RecipeSpots ships.
const P6_GROUPED_SPOTS = () => [
    { node: 'PLN_006', job: 'spot', targets: ['PLN_006', 'PLN_010'], group: 'Left Hand' },
    { node: 'PLN_005', job: 'on_deck', of: 'PLN_006', targets: ['PLN_005'], group: 'Left Hand',
        at: { PLN_006: ['PLN_005'], PLN_010: ['PLN_005'] } },
    { node: 'PLN_007', job: 'spot', targets: ['PLN_007', 'PLN_012'], group: 'Right Hand' },
    { node: 'PLN_008', job: 'on_deck', of: 'PLN_007', targets: ['PLN_008'], group: 'Right Hand',
        at: { PLN_007: ['PLN_008'], PLN_012: ['PLN_008'] } },
];
// v0's card for the ungrouped recipe: a spot moves to any free position the
// recipes pair with its deck.
const P6_PLAIN_SPOTS = () => [
    { node: 'PLN_006', job: 'spot', targets: ['PLN_006', 'PLN_009', 'PLN_010'] },
    { node: 'PLN_005', job: 'on_deck', of: 'PLN_006', targets: ['PLN_005'] },
    { node: 'PLN_007', job: 'spot', targets: ['PLN_007', 'PLN_012'] },
    { node: 'PLN_008', job: 'on_deck', of: 'PLN_007', targets: ['PLN_008'] },
];
function press6Composer(o) {
    o = o || {};
    const card = {
        id: '7', name: 'Two spot press index', mode: 'two_robot_press_index', where: 'PLN_006 / PLN_007',
        cells: { PLN_006: p6cell('PLN_006', 'PLN_005', 'ULN_002'), PLN_007: p6cell('PLN_007', 'PLN_008', o.dest7 || 'ULN_002') },
        slots: [{ nodes: ['PLN_006'], role: 'produce' }, { nodes: ['PLN_007'], role: 'produce' }],
        last_moves: { PLN_006: 'PLN_010', PLN_007: 'PLN_012' },
        spots: o.grouped ? P6_GROUPED_SPOTS() : P6_PLAIN_SPOTS(),
    };
    if (o.grouped) card.groups = P6_GROUPS();
    const one = {
        id: '8', name: 'One spot press index', mode: 'two_robot_press_index', where: 'PLN_009',
        cells: { PLN_009: p6cell('PLN_009', 'PLN_005', 'ULN_002') }, slots: [{ nodes: ['PLN_009'], role: 'produce' }],
        spots: [{ node: 'PLN_009', job: 'spot', targets: ['PLN_009'] }, { node: 'PLN_005', job: 'on_deck', of: 'PLN_009', targets: ['PLN_005'] }],
    };
    const running = o.running || [p6claim('PLN_010', 'PLN_005', 'SYN-P6-A', 'ULN_002'), p6claim('PLN_012', 'PLN_008', 'SYN-P6-B', 'ULN_005')];
    return {
        styles: [{ id: 1, name: 'SYN-RUN', claims: running, parts: running.map(c => c.payload_code), advanced: {} }],
        routing: [
            { core_node_name: 'SMN_BUF', role: 'source', label: 'SMN_BUF', enabled: true, sequence: 1 },
            { core_node_name: 'ULN_002', role: 'destination', label: 'ULN_002', enabled: true, sequence: 1 },
            { core_node_name: 'ULN_005', role: 'destination', label: 'ULN_005', enabled: true, sequence: 2 },
            { core_node_name: 'STG_1', role: 'staging', label: 'STG_1', enabled: true, sequence: 1 },
        ],
        presets: [card, one],
        palette: ['SYN-P6-A', 'SYN-P6-B'],
        cell: {
            geometry: true,
            positions: Object.keys(P6XY).sort().map((n, i) => ({
                core_node_name: n, kind: n === 'PLN_005' || n === 'PLN_008' ? 'back' : 'front', sequence: i + 1,
                x: P6XY[n][0], y: P6XY[n][1], station_id: 18,
            })).concat([
                { core_node_name: 'ULN_002', kind: 'front', sequence: 12, x: 100, y: 0, station_id: 25 },
                { core_node_name: 'ULN_005', kind: 'front', sequence: 13, x: 101, y: 0, station_id: 25 },
            ]),
            groups: {},
        },
    };
}

// A card's own markup in the picture: from its data-pos to the next card's.
function cardMarkup(svg, n) {
    const i = svg.indexOf('data-pos="' + n + '"');
    if (i < 0) return '';
    const j = svg.indexOf('data-pos="', i + 10);
    return svg.slice(i, j < 0 ? undefined : j);
}
const cvsIn = (svg, n) => (cardMarkup(svg, n).match(/data-robot="\d" data-dir="\w"/g) || [])
    .map(s => s.replace(/data-robot="(\d)" data-dir="(\w)"/, '$1$2')).join(' ');
const faintIn = (svg, n) => new RegExp('<g class="node[^"]*\\bfaint\\b[^"]*" data-pos="' + n + '"').test(svg);
const tagIn = (svg, n) => {
    const m = cardMarkup(svg, n).match(/<g class="gtag (g\d)">.*?<text[^>]*>([^<]*)<\/text>/);
    return m ? m[2] + ' ' + m[1] : '';
};
const topIn = (svg, n) => {
    const m = new RegExp('data-pos="' + n + '"[^>]*?transform="translate\\((-?[\\d.]+),(-?[\\d.]+)\\)"').exec(svg);
    return m ? Number(m[2]) : NaN;
};
const plain = html => String(html).replace(/<\/?(div|p|br|tr|td|th|li|h\d)\b[^>]*>/g, ' ').replace(/<[^>]*>/g, '')
    .replace(/&amp;/g, '&').replace(/\s+/g, ' ').trim();
const between = (h, a, b) => { const i = h.indexOf(a); if (i < 0) return ''; const j = h.indexOf(b, i + a.length); return h.slice(i, j < 0 ? undefined : j); };

async function recipeGroupPins(h) {
    const { pin, okJSON, click, wireSheet, wireOptions, chip, settle } = h;
    const PRESS6_PAGE = {
        processes: [{ id: 1, name: 'Press 6', group_id: 0, active_style_id: 1, flow_composer_enabled: true }],
        styles: [{ id: 1, process_id: 1, name: 'SYN-RUN' }],
        stations: [{ id: 18, process_id: 1, name: 'Press 6 Operator Screen' }],
    };
    // One Press 6 page: the composer read, every POST recorded and answered
    // by `answer` (200 by default), and the Recipes tab's read.
    const p6Page = (composer, extra, answer) => {
        const posts = [];
        const ctx = loadPage(Object.assign({}, PRESS6_PAGE, {
            flowspec: true, allowSheet: true, composer: composer,
            fetch: (url, init) => {
                if (/\/api\/processes\/\d+\/composer$/.test(url)) return okJSON(composer);
                if (/\/presets$/.test(url) && !(init && init.method)) return okJSON({ presets: [], candidates: [] });
                if (init && init.method === 'POST') {
                    posts.push({ url: url, body: init.body });
                    return answer ? answer(url, init) : okJSON({ id: 99, style_id: 5, style_name: 'SYN-P6-A/B', minted: true });
                }
                return null;
            },
        }, extra || {}));
        return Object.assign(ctx, { posts: posts });
    };
    const openRecipe = async (ctx, id) => {
        click(ctx.main, ctx.doc, { act: 'recipe-open', preset: id || '7' });
        await settle();
    };
    // Picks the option labelled `label` off the popover a click opened.
    const pickOption = (ctx, open, label) => {
        open();
        if (!popRows(ctx.pop).some(r => r.label === label)) throw new Error('setup: no option ' + label + ' in ' + popWords(ctx.pop));
        popPick(ctx.pop, label);
    };
    const addSpot = (ctx, g, node) => pickOption(ctx, () => click(ctx.main, ctx.doc, { act: 'gspot-add', g: String(g) }), node);
    const setDest = (ctx, head, node) => pickOption(ctx, () => bubble(chip(ctx.main, head, 'dest'), 'click', ctx.doc), node);
    const groupsHTML = root => between(root.innerHTML, '<div class="pd-groups"', '<div class="pd-bar"');

    // The deploy note's clicks, on whatever composer read the page is given.
    async function deployNote(ctx) {
        await openRecipe(ctx, ((ctx.composer.presets || []).find(p => p.name === 'Two spot press index') || {}).id);
        if (ctx.root.innerHTML.indexOf('Recipe · Two spot press index') < 0) throw new Error('the recipe draft did not open');
        click(ctx.main, ctx.doc, { act: 'groups-setup' });
        await settle();
        addSpot(ctx, 0, 'PLN_010');
        await settle();
        addSpot(ctx, 1, 'PLN_012');
        await settle();
        setDest(ctx, 'PLN_007', 'ULN_005');
        await settle();
        click(ctx.main, ctx.doc, { act: 'shape-save' });
        if (!ctx.sheet().open) throw new Error('Save recipe… opened no naming sheet');
        const named = /data-f="name" value="([^"]*)"/.exec(ctx.sheet().el.innerHTML);
        if (!named || named[1] !== 'Two spot press index') throw new Error('the naming sheet opens on ' + (named && named[1]));
        wireSheet(ctx.scrim, named[1]);
        ctx.sheet().ok();
        await settle();
        return ctx.posts.find(p => /\/presets$/.test(p.url));
    }

    const ARGV = nodeProcess.argv.slice(2);
    if (ARGV[0] === '--walk' || ARGV[0] === '--floor') {
        const composer = JSON.parse(fs.readFileSync(ARGV[1], 'utf8'));
        const ctx = Object.assign(p6Page(composer), { composer: composer });
        await settle();
        const out = {};
        if (ARGV[0] === '--walk') {
            const posted = await deployNote(ctx);
            out.body = posted ? JSON.parse(posted.body) : null;
            out.groups = plain(groupsHTML(ctx.root));
        } else {
            await openRecipe(ctx, ((composer.presets || []).find(p => p.name === 'Two spot press index') || {}).id);
            out.floor = plain(between(ctx.root.innerHTML, '<div class="pd-floor"', '</div></div>'));
            out.cards = (ctx.root.innerHTML.match(/data-gcard="\d+"/g) || []).length;
        }
        fs.writeFileSync(ARGV[2], JSON.stringify(out));
        return;
    }

    await pin('Set up groups lays out a card per part, pre-filled from the cells', async () => {
        const ctx = p6Page(press6Composer());
        await settle();
        await openRecipe(ctx);
        if (ctx.root.innerHTML.indexOf('data-act="groups-setup"') < 0) throw new Error('the draft has no Set up groups');
        if (ctx.root.innerHTML.indexOf('data-gcard') >= 0) throw new Error('cards are drawn before Set up groups');
        click(ctx.main, ctx.doc, { act: 'groups-setup' });
        await settle();
        const g = groupsHTML(ctx.root);
        const cards = g.match(/data-gcard="\d+"/g) || [];
        if (cards.length !== 2) throw new Error('want 2 cards, got ' + cards.length + ': ' + plain(g).slice(0, 300));
        if (!/data-gname="0" value="Left Hand"/.test(g) || !/data-gname="1" value="Right Hand"/.test(g)) {
            throw new Error('the two produce slots are not named Left Hand / Right Hand: ' + (g.match(/data-gname="\d" value="[^"]*"/g) || []).join(' '));
        }
        const left = between(g, 'data-gcard="0"', 'data-gcard="1"');
        if (!/data-grow="PLN_006"/.test(left) || plain(left).indexOf('PLN_006 ★') < 0) throw new Error('Left Hand\'s ★ row is not PLN_006: ' + plain(left));
        if (/data-act="glist-rm"[^>]*data-v="PLN_005"/.test(left)) throw new Error('the ★ cell\'s own on-deck spot can be taken out of its row');
        if (plain(left).indexOf('PLN_005') < 0) throw new Error('PLN_005 is not on Left Hand\'s ★ row');
        if (/data-act="gspot-rm"[^>]*data-node="PLN_006"/.test(left)) throw new Error('the ★ row can be removed');
        if (!/data-act="glist-add"[^>]*>\+ on deck</.test(left)) throw new Error('no + on deck on the ★ row');
        if (/>\+ third<|>\+ lane</.test(left)) throw new Error('a list the ★ cell leaves blank is offered: ' + plain(left));
        if (!/data-act="gspot-add"[^>]*>\+ Add a line spot</.test(left)) throw new Error('no + Add a line spot');
        if (left.indexOf('<th>Line spot</th>') < 0) throw new Error('Left Hand\'s spot column is not headed Line spot: ' + plain(left).slice(0, 200));
        if (left.indexOf('Set for this group') < 0 || !/data-act="set-add" data-g="0"/.test(left)) throw new Error('no Set for this group on Left Hand');
    });

    await pin('+ Add a press spot offers the positions no group holds, and pre-fills the ★ row\'s lists', async () => {
        const ctx = p6Page(press6Composer());
        await settle();
        await openRecipe(ctx);
        click(ctx.main, ctx.doc, { act: 'groups-setup' });
        await settle();
        click(ctx.main, ctx.doc, { act: 'gspot-add', g: '0' });
        if (ctx.pop.innerHTML.indexOf('Add a line spot') < 0) throw new Error('the picker is not headed Add a line spot: ' + ctx.pop.innerHTML.slice(0, 160));
        const offered = popRows(ctx.pop).map(r => r.label).join(' ');
        if (offered !== 'PLN_009 PLN_010 PLN_011 PLN_012 PLN_013 PLN_014 PLN_015') {
            throw new Error('Left Hand offers ' + JSON.stringify(offered) + ' — want this station\'s positions no group holds');
        }
        addSpot(ctx, 0, 'PLN_010');
        await settle();
        const left = between(groupsHTML(ctx.root), 'data-gcard="0"', 'data-gcard="1"');
        const row = between(left, 'data-grow="PLN_010"', '</tr>');
        if (!row) throw new Error('no PLN_010 row in Left Hand: ' + plain(left));
        if (!/data-act="glist-rm"[^>]*data-v="PLN_005"/.test(row)) throw new Error('PLN_010\'s on-deck did not pre-fill PLN_005: ' + plain(row));
        if (!/data-act="gspot-rm"[^>]*data-node="PLN_010"/.test(row)) throw new Error('the added row cannot be taken out');
        click(ctx.main, ctx.doc, { act: 'gspot-add', g: '1' });
        const right = popRows(ctx.pop).map(r => r.label);
        if (right.includes('PLN_010') || right.includes('PLN_005')) {
            throw new Error('Right Hand is offered a node Left Hand holds: ' + right.join(' '));
        }
    });

    await pin('In from / Out to are the ★ cell\'s, read and written there', async () => {
        const ctx = p6Page(press6Composer());
        await settle();
        await openRecipe(ctx);
        click(ctx.main, ctx.doc, { act: 'groups-setup' });
        await settle();
        const right = () => between(groupsHTML(ctx.root), 'data-gcard="1"', '<div class="pd-floor"');
        if (!/data-node="PLN_007" data-kind="dest"[^>]*><span class="t">ULN_002</.test(right())) {
            throw new Error('Right Hand\'s Out to does not read PLN_007\'s destination: ' + plain(right()));
        }
        setDest(ctx, 'PLN_007', 'ULN_005');
        await settle();
        if (!/data-node="PLN_007" data-kind="dest"[^>]*><span class="t">ULN_005</.test(right())) throw new Error('Out to did not take ULN_005');
        const table = between(ctx.root.innerHTML, 'id="pd-postbl"', 'class="pd-groups"');
        if (!/data-row="PLN_007".*?data-kind="dest"[^>]*><span class="t">ULN_005</.test(table)) {
            throw new Error('the positions table\'s PLN_007 row does not show the card\'s ULN_005');
        }
    });

    // ── a position's Advanced sheet, and a recipe group's list ──────────────
    // Every row ends with "Advanced" (or "Advanced · N set"), opening the
    // shared sheet with every setting flowspec offers the position, each with
    // its value control; a group's is a list on its card (shared/exceptions.js).
    // Pickers are the shared picker, drawn into #pd-pop (a built host here).
    const lbl = (win, f) => {
        const w = win.FLOWSPEC && win.FLOWSPEC.labels && win.FLOWSPEC.labels[f];
        if (!w) throw new Error('setup: the flowspec table has no label for ' + f);
        return w;
    };
    const setPage = (composer) => {
        const host = pickerHost('pd-pop');
        const ctx = p6Page(composer, { extraIds: { 'pd-pop': host } });
        return Object.assign(ctx, { host: host });
    };
    const withAdvanced = (adv, claims) => {
        const c = press6Composer();
        c.styles[0].advanced = adv;
        if (claims) c.styles[0].claims.forEach(cl => Object.assign(cl, claims[cl.core_node_name] || {}));
        return c;
    };
    // typeNumber types into one of the list's number fields, the way the page
    // reads it: its root input listener, off the field's data attributes.
    const typeNumber = (ctx, data, v) => {
        const el = makeElement('');
        Object.assign(el.dataset, data);
        el.value = v;
        ctx.main.appendChild(el);
        bubble(el, 'input', ctx.doc);
    };
    const savedBody = async ctx => {
        click(ctx.main, ctx.doc, { act: 'save' });
        await settle();
        const posted = ctx.posts.find(p => /\/flow\/save$/.test(p.url));
        if (!posted) throw new Error('Save style posted nothing');
        return JSON.parse(posted.body);
    };
    const cellOf = (body, n) => (body.cells || []).find(c => c.core_node_name === n) || {};
    // segWords is a choice's answers, in order, from the first segment after
    // `after` in html: "Robot 1 / Robot 2 / Robot 3".
    const segWords = (html, after) => {
        const i = html.indexOf(after + '<div class="pd-seg">');
        if (i < 0) return '';
        const seg = html.slice(i).match(/<div class="pd-seg">(.*?)<\/div>/);
        return seg ? (seg[1].match(/>[^<]+<\/button>/g) || []).map(b => b.slice(1, -9)).join(' / ') : '';
    };

    // advSheet opens node's Advanced sheet from its row and returns its
    // markup and a click inside it.
    const advSheet = async (ctx, node) => {
        click(ctx.main, ctx.doc, { act: 'adv-open', node: node });
        await settle();
        const sh = ctx.sheet();
        if (!sh.open) throw new Error(node + '\'s Advanced did not open a sheet');
        return {
            html: () => ctx.sheet().el.innerHTML,
            click: data => click(ctx.sheet().el, ctx.doc, data),
        };
    };
    const sheetKeys = html => [...new Set((html.match(/data-key="[^"]+"/g) || []).map(k => k.slice(10, -1)))];

    await pin('every row ends with Advanced; its sheet names each setting with its help once, Next carrier with its answer', async () => {
        const ctx = setPage(withAdvanced({ PLN_010: { refill_by: 'index_robot' } }));
        await settle();
        const h = ctx.root.innerHTML;
        if (h.indexOf('data-act="advanced"') >= 0 || h.indexOf('<th>Advanced</th>') >= 0) throw new Error('the gear is still drawn');
        if (h.indexOf('id="pd-setfor"') >= 0 || h.indexOf('data-act="set-add">') >= 0) throw new Error('the list under the table or its button is still drawn');
        const row = n => between(h, 'data-row="' + n + '"', '</tr>');
        if (!/data-act="adv-open" data-node="PLN_010">Advanced · 1 set</.test(row('PLN_010'))) throw new Error('PLN_010\'s row does not read "Advanced · 1 set": ' + plain(row('PLN_010')));
        if (!/data-act="adv-open" data-node="PLN_012">Advanced</.test(row('PLN_012'))) throw new Error('PLN_012 sets nothing and its row does not read "Advanced": ' + plain(row('PLN_012')));
        const sheet = await advSheet(ctx, 'PLN_010');
        const html = sheet.html();
        const name = '<div class="pd-advname">' + lbl(ctx.win, 'refill_by') + '<small>which robot brings this part’s next carrier</small></div>';
        if (html.indexOf(name) < 0) throw new Error('Next carrier is not named with its help: ' + plain(html).slice(0, 300));
        if (html.split(name).length !== 2) throw new Error('Next carrier is named more than once');
        if (/same for every part/.test(html)) throw new Error('the next carrier still says it is the same for every part');
        if (!/class="on" data-act="set-seg" data-key="refill_by" data-node="PLN_010" data-v="index_robot"/.test(html)) throw new Error('Robot 2 is not the answer on: ' + html);
        if (!/data-act="work-goto" data-node="PLN_010">see what its robots do</.test(html)) throw new Error('the way to what Robot 2 means is not beside it: ' + plain(html));
        if (/data-node="(?!PLN_010)/.test(html.replace(/data-node="PLN_010"/g, ''))) throw new Error('the sheet names another position: ' + html);
    });

    await pin('a row\'s sheet offers what its swap takes, never the position again; a switch and its second value save', async () => {
        const ctx = setPage(press6Composer());
        await settle();
        const sheet = await advSheet(ctx, 'PLN_010');
        const keys = sheetKeys(sheet.html());
        for (const want of ['strict_pack', 'partial_dest', 'refill_by', 'evac_nodes']) {
            if (keys.indexOf(want) < 0) throw new Error('the sheet lacks ' + want + ': ' + keys.join(', '));
        }
        if (keys.some(k => /^(reorder|reorder_point|auto_reorder|sequence|changeover_carryover_disposition|pack_tolerance_pct|hold_limit|curtain_required|auto_push)$/.test(k))) {
            throw new Error('the sheet offers a field that is no setting of its own here: ' + keys.join(', '));
        }
        if (/find a position|set-addpos/.test(sheet.html())) throw new Error('the sheet asks for the position: ' + plain(sheet.html()));
        sheet.click({ act: 'set-switch', key: 'strict_pack', node: 'PLN_010', v: '1' });
        await settle();
        if (sheet.html().indexOf('data-setnum="pack_tolerance_pct"') < 0) throw new Error('the tolerance is not strict pack\'s second value: ' + sheet.html());
        typeNumber(ctx, { setnum: 'pack_tolerance_pct', key: 'pack_tolerance_pct', node: 'PLN_010' }, '5');
        if (sheet.html().indexOf('data-setnum="hold_limit"') < 0) throw new Error('the hold limit is not beside strict pack: ' + sheet.html());
        typeNumber(ctx, { setnum: 'hold_limit', key: 'hold_limit', node: 'PLN_010' }, '20');
        const body = await savedBody(ctx);
        const a = cellOf(body, 'PLN_010').advanced || {};
        if (a.strict_pack !== true || a.pack_tolerance_pct !== 5 || a.hold_limit !== 20) throw new Error('PLN_010 saved ' + JSON.stringify(a));
        if ((cellOf(body, 'PLN_012').advanced || {}).strict_pack) throw new Error('PLN_012 saved a strict pack nobody set');
    });

    // A COUNT SETTING IS TYPED IN PARTS and says the UoP it makes above a
    // ratio of 1: SYN-P6-A at 8 a cycle, a hold limit of 20 reads "= 2 UoP + 4
    // parts" beside its box; at 1 the box has no line.
    await pin('a hold limit says the UoP it makes above a ratio of 1, and nothing at 1', async () => {
        for (const [ratio, want] of [[8, '= 2 UoP + 4 parts'], [1, null]]) {
            const composer = withAdvanced({ PLN_010: { strict_pack: true, hold_limit: 20 } });
            if (ratio > 1) composer.uop_ratios = { 'SYN-P6-A': ratio };
            const ctx = setPage(composer);
            await settle();
            const html = (await advSheet(ctx, 'PLN_010')).html();
            if (html.indexOf('data-setnum="hold_limit"') < 0) throw new Error('setup: no hold limit box at ' + ratio + ': ' + html);
            const line = html.match(/<small class="pd-dim" data-uopnote="hold_limit">([^<]*)<\/small>/);
            if (want && (!line || line[1] !== want)) throw new Error('at ' + ratio + ' a cycle the hold limit of 20 reads ' + JSON.stringify(line && line[1]));
            if (!want && html.indexOf('data-uopnote') >= 0) throw new Error('at 1 a cycle a box carries a UoP line: ' + html);
        }
    });

    // AUTO REQUEST PART IS NO SETTING: a read that still carries
    // auto_request_payload, from an older Edge, draws nothing of it. The row
    // does not count it, the sheet does not name it, and a save made after an
    // edit in the sheet does not send it.
    await pin('Auto request part is gone: a read that still carries it draws, counts and saves nothing of it', async () => {
        const ctx = setPage(withAdvanced({ PLN_010: { auto_request_payload: 'PART-AR' } }));
        await settle();
        const row = between(ctx.root.innerHTML, 'data-row="PLN_010"', '</tr>');
        if (!/data-act="adv-open" data-node="PLN_010">Advanced</.test(row)) throw new Error('PLN_010 counts a setting nobody can see: ' + plain(row));
        const sheet = await advSheet(ctx, 'PLN_010');
        if (sheetKeys(sheet.html()).indexOf('auto_request_payload') >= 0 || /Auto request/i.test(plain(sheet.html()))) {
            throw new Error('the sheet offers Auto request part: ' + plain(sheet.html()));
        }
        sheet.click({ act: 'set-switch', key: 'strict_pack', node: 'PLN_010', v: '1' });
        await settle();
        const a = cellOf(await savedBody(ctx), 'PLN_010').advanced || {};
        if (a.strict_pack !== true) throw new Error('setup: the sheet edit did not reach the save: ' + JSON.stringify(a));
        if ('auto_request_payload' in a) throw new Error('the save sends Auto request part: ' + JSON.stringify(a));
    });

    await pin('Partials go to says what each kind of home does, once, with its home', async () => {
        const ctx = setPage(withAdvanced({}, { PLN_012: { partial_destination: 'ULN_005' } }));
        await settle();
        const html = (await advSheet(ctx, 'PLN_012')).html();
        const want = '<div class="pd-advname">' + lbl(ctx.win, 'partial_destination') +
            '<small>where a bin released short goes; a node group holds it to be finished, an unloader unloads it</small></div>';
        if (html.indexOf(want) < 0) throw new Error('the partial home reads ' + plain(html));
        if (!/data-act="set-pick" data-key="partial_dest" data-node="PLN_012"><span class="t">ULN_005</.test(html)) throw new Error('its value is not ULN_005: ' + html);
    });

    // A CURTAIN TIE WHERE NO CURTAIN IS WIRED (a recipe group lays it on every
    // claim it mints): it waits for nothing until a curtain is switched on, and
    // then gates every such style at once. Its sheet says so, and Off clears it.
    await pin('Curtain required set where no curtain is wired is said in the sheet, and Off takes it off', async () => {
        const ctx = setPage(withAdvanced({ PLN_010: { curtain_required: true } }));
        await settle();
        const sheet = await advSheet(ctx, 'PLN_010');
        if (!/class="on" data-act="set-switch" data-key="curtain_required" data-node="PLN_010" data-v="1"/.test(sheet.html())) throw new Error('the dormant flag is not on in the sheet: ' + sheet.html());
        if (plain(sheet.html()).indexOf('no curtain is switched on here: nothing waits until one is') < 0) throw new Error('the row does not say it waits for nothing: ' + plain(sheet.html()));
        sheet.click({ act: 'set-switch', key: 'curtain_required', node: 'PLN_010', v: '0' });
        await settle();
        const a = cellOf(await savedBody(ctx), 'PLN_010').advanced || {};
        if (a.curtain_required) throw new Error('Off did not take the flag off: ' + JSON.stringify(a));
    });

    // CARRY-OVER IS A TOOL CHANGE'S SECOND VALUE (domain.ClearanceTreatmentAtNode
    // reads it only for a marked position; the claim validator refuses it on
    // a claim that marks none): drawn only beside marks, in words from the
    // code, and the last mark taken off takes it back to Fresh bin.
    await pin('carry-over is drawn only beside a Tool change mark, and goes with the last mark', async () => {
        const ctx = setPage(withAdvanced({ PLN_010: { changeover_carryover_disposition: 'keep_lineside' } },
            { PLN_010: { changeover_evac_nodes: ['PLN_010'] } }));
        await settle();
        const sheet = await advSheet(ctx, 'PLN_010');
        const html = sheet.html();
        if (!/data-act="set-unchip" data-key="evac_nodes" data-node="PLN_010" data-v="PLN_010"/.test(html)) throw new Error('Tool change does not mark PLN_010: ' + plain(html));
        if (segWords(html, 'if the part stays</span> ') !== 'Fresh bin / Keep it / Out and back') {
            throw new Error('the carry-over is not the mark\'s second value: ' + html);
        }
        if (!/class="on" data-act="set-seg" data-key="changeover_carryover_disposition" data-node="PLN_010" data-v="keep_lineside"/.test(html)) throw new Error('Keep it is not on: ' + html);
        // AN INDEX SWAP PICKS ITS OUTBOUND STAGING BESIDE OUT AND BACK: Out
        // and back is offered with none yet, and its pick is drawn once it is
        // chosen (carryOverOut).
        if (/data-v="outbound_staging" disabled/.test(html)) throw new Error('an Index Swap’s Out and back is refused with no outbound staging; it picks one beside it: ' + plain(html));
        // WHERE EACH MARKED POSITION'S NEW BIN WAITS, picked here (rule 2):
        // PLN_010's own node, its inbound staging, or its source.
        if (!/data-act="set-pick" data-key="tc_hold" data-node="PLN_010" data-m="PLN_010"/.test(html)) throw new Error('Tool change does not say where PLN_010’s new bin waits: ' + plain(html));
        if (html.indexOf('the new bin waits here until Tooling done; none: at its source') < 0) throw new Error('the hold pick does not say what it does: ' + plain(html));
        // NO EXPLANATORY PARAGRAPH: each pick says what it does in its own
        // short phrase.
        if (/If the part stays: Fresh bin clears it/.test(html)) throw new Error('the carry-over paragraph is still drawn: ' + plain(html));
        if (/part-full bin/.test(html)) throw new Error('the carry-over still talks of a part-full bin');
        sheet.click({ act: 'set-unchip', key: 'evac_nodes', node: 'PLN_010', v: 'PLN_010' });
        await settle();
        const c = cellOf(await savedBody(ctx), 'PLN_010');
        if ((c.changeover_evac_nodes || []).length || (c.advanced || {}).changeover_carryover_disposition !== 'replace') {
            throw new Error('PLN_010 saved marks ' + JSON.stringify(c.changeover_evac_nodes) + ' and carry-over ' + JSON.stringify((c.advanced || {}).changeover_carryover_disposition));
        }
    });

    // THE MARKING ROW: under the picks, each other style whose own pick moves
    // where a marked position's new bin waits, by name, and how many wait as
    // picked above (the model's markedHolds); no phrase of its own.
    await pin('a marking style’s Tool change row names each style whose pick moves a wait, and the rest as picked above', async () => {
        const c = withAdvanced({}, { PLN_010: { changeover_evac_nodes: ['PLN_010'] } });
        const other = (id, name, staging) => ({ id: id, name: name, parts: ['SYN-P6-C'], advanced: {},
            claims: [Object.assign(p6claim('PLN_010', 'PLN_005', 'SYN-P6-C', 'ULN_002'), { inbound_staging: staging })] });
        c.styles.push(other(2, 'SYN-ALT', 'STG_1'), other(3, 'SYN-SAME', ''));
        const ctx = setPage(c);
        await settle();
        const html = plain((await advSheet(ctx, 'PLN_010')).html());
        const want = 'SYN-ALT: PLN_010 waits at STG_1 · 1 other style: as picked above';
        if (html.indexOf(want) < 0) throw new Error('the Tool change row does not read "' + want + '": ' + html);
        if (/comes first/.test(html)) throw new Error('the row still carries its phrase: ' + html);
    });

    // EACH PICK A LINE, THE HOLD-PICK PHRASE ONCE: each of a marking Index
    // Swap's hold picks is a line of its own, labelled by its position's name,
    // and the phrase that says what a hold pick does is printed once in the
    // block; Out and back to, one pick, carries its own phrase.
    await pin('the hold-pick phrase is printed once in the Tool change block, each pick a line of its own', async () => {
        const back = press6Composer().styles[0].claims.find(x => x.core_node_name === 'PLN_010').paired_core_node;
        const ctx = setPage(withAdvanced({ PLN_010: { changeover_carryover_disposition: 'outbound_staging' } },
            { PLN_010: { changeover_evac_nodes: ['PLN_010', back], outbound_staging: 'STG_1' } }));
        await settle();
        const html = (await advSheet(ctx, 'PLN_010')).html();
        const lines = (html.match(/<span class="pd-tcholds">[\s\S]*?<\/span><\/span>/g) || []).map(plain);
        const hold = 'the new bin waits here until Tooling done; none: at its source';
        const out = 'a bin whose part stays steps out here, back after Tooling done';
        const said = p => plain(html).split(p).length - 1;
        if (said(hold) !== 1) throw new Error('the hold-pick phrase is not printed once for the two picks: ' + JSON.stringify(lines));
        if (!lines.some(l => l.indexOf('PLN_010') === 0) || !lines.some(l => l.indexOf(back) === 0)) {
            throw new Error('each hold pick is not a line of its own, labelled by its position: ' + JSON.stringify(lines));
        }
        if (said(out) !== 1) throw new Error('Out and back to does not carry its phrase once: ' + JSON.stringify(lines));
    });

    // HIDDEN, NOT CLEARED: an Index Swap's stored outbound staging, which only
    // the carry-over Out and back reads, is no Staging column chip; Save style
    // sends it as stored; and with Out and back chosen, its pick beside that
    // setting reads the stored value.
    await pin('an Index Swap’s outbound staging is hidden on the Styles table, kept by Save, and read beside Out and back', async () => {
        const c = withAdvanced({}, { PLN_010: { outbound_staging: 'STG_1' } });
        const ctx = setPage(c);
        await settle();
        const row = between(ctx.root.innerHTML, 'data-row="PLN_010"', '</tr>');
        if (/data-kind="col:staging:parkOld"/.test(row)) throw new Error('the Staging column draws the outbound staging nothing reads: ' + plain(row));
        // Nor its hold picks: its swap reads no staging; they are the Tool
        // change block's.
        if (/data-kind="col:staging:/.test(row)) throw new Error('an Index Swap\'s row draws a staging pick: ' + plain(row));
        if (cellOf(await savedBody(ctx), 'PLN_010').outbound_staging !== 'STG_1') throw new Error('Save style dropped the stored outbound staging');
        const ctx2 = setPage(withAdvanced({ PLN_010: { changeover_carryover_disposition: 'outbound_staging' } },
            { PLN_010: { outbound_staging: 'STG_1', changeover_evac_nodes: ['PLN_010'] } }));
        await settle();
        const html = plain((await advSheet(ctx2, 'PLN_010')).html());
        if (html.indexOf('Out and back to STG_1') < 0) throw new Error('Out and back does not read the stored outbound staging: ' + html);
    });

    // OUT AND BACK ON EVERY SWAP TYPE: a 2‑Robot Swap and a Sequential A/B
    // offer it under Tool change as an Index Swap does, none picked yet; once
    // chosen, its "Out and back to" pick reads the stored outbound staging,
    // the one place it shows (no Staging column chip).
    await pin('a 2‑Robot Swap and a Sequential A/B offer Out and back, its pick beside it', async () => {
        for (const mode of ['two_robot', 'sequential']) {
            const ctx = setPage(withAdvanced({}, { PLN_010: { swap_mode: mode, paired_core_node: '', inbound_source: 'SMN_001',
                outbound_staging: 'STG_1', changeover_evac_nodes: ['PLN_010'] } }));
            await settle();
            const row = between(ctx.root.innerHTML, 'data-row="PLN_010"', '</tr>');
            if (/data-kind="col:staging:parkOld"/.test(row)) throw new Error(mode + ': the Staging column draws the outbound staging the carry-over alone reads: ' + plain(row));
            const sheet = (await advSheet(ctx, 'PLN_010')).html();
            if (segWords(sheet, 'if the part stays</span> ') !== 'Fresh bin / Keep it / Out and back') throw new Error(mode + ': the carry-over reads ' + plain(sheet));
            if (/data-v="outbound_staging" disabled/.test(sheet)) throw new Error(mode + ': Out and back is refused: ' + plain(sheet));
            const ctx2 = setPage(withAdvanced({ PLN_010: { changeover_carryover_disposition: 'outbound_staging' } },
                { PLN_010: { swap_mode: mode, paired_core_node: '', inbound_source: 'SMN_001', outbound_staging: 'STG_1',
                    changeover_evac_nodes: ['PLN_010'] } }));
            await settle();
            const html = plain((await advSheet(ctx2, 'PLN_010')).html());
            if (html.indexOf('Out and back to STG_1') < 0) throw new Error(mode + ': Out and back does not read the stored outbound staging: ' + html);
            if (cellOf(await savedBody(ctx2), 'PLN_010').outbound_staging !== 'STG_1') throw new Error(mode + ': Save style dropped the outbound staging');
        }
    });

    // THE HOLD PICKS ARE THE TOOL CHANGE BLOCK'S, WHERE A TOOL CHANGE IS ON:
    // an unmarked Index Swap's sheet shows
    // its inbound staging and its paired position's pick once another style
    // of the process marks a position, and none while no style marks one.
    await pin('an unmarked Index Swap shows its hold picks in its Tool change block only where a style on the process marks a position', async () => {
        const c = withAdvanced({}, { PLN_010: { inbound_staging: 'STG_1' } });
        const ctx = setPage(c);
        await settle();
        const off = (await advSheet(ctx, 'PLN_010')).html();
        if (/data-key="tc_hold"/.test(off)) throw new Error('hold picks drawn with no tool change on the process: ' + plain(off));
        const c2 = withAdvanced({}, { PLN_010: { inbound_staging: 'STG_1' } });
        c2.styles.push({ id: 2, name: 'SYN-MARKS', parts: ['SYN-P6-C'], advanced: {},
            claims: [Object.assign(p6claim('PLN_010', 'PLN_005', 'SYN-P6-C', 'ULN_002'), { changeover_evac_nodes: ['PLN_010'] })] });
        const ctx2 = setPage(c2);
        await settle();
        const on = (await advSheet(ctx2, 'PLN_010')).html();
        if (!/data-act="set-pick" data-key="tc_hold" data-node="PLN_010" data-m="PLN_010"><span class="t">STG_1</.test(on)) {
            throw new Error('the own node\'s hold pick is not drawn at STG_1: ' + plain(on));
        }
        const back = c2.styles[0].claims.find(x => x.core_node_name === 'PLN_010').paired_core_node;
        if (!new RegExp('data-act="set-pick" data-key="tc_hold" data-node="PLN_010" data-m="' + back + '"><span class="t">waits at source<').test(on)) {
            throw new Error('the back\'s hold pick is not drawn at its source: ' + plain(on));
        }
        const phrase = 'when a tool change brings this style in, its new bin waits here until Tooling done; none: at its source';
        if (plain(on).split(phrase).length - 1 !== 1) {
            throw new Error('the two hold picks do not say what they do once: ' + plain(on));
        }
    });

    // A recipe's save strips every cell's Advanced (domain.StripFlowPayload), so
    // a recipe draft has no Advanced on its rows: a group's list is the one a
    // recipe keeps.
    await pin('a recipe draft draws no Advanced on its rows', async () => {
        const ctx = setPage(withAdvanced({ PLN_010: { refill_by: 'index_robot' } }));
        await settle();
        if (ctx.root.innerHTML.indexOf('data-act="adv-open"') < 0) throw new Error('setup: the style has no Advanced to lose');
        await openRecipe(ctx);
        const h = ctx.root.innerHTML;
        if (h.indexOf('Recipe · Two spot press index') < 0) throw new Error('setup: the draft did not open');
        if (h.indexOf('adv-open') >= 0 || h.indexOf('id="pd-setfor"') >= 0) throw new Error('the recipe draft draws a style\'s settings');
    });

    const groupPage = async () => {
        const ctx = setPage(press6Composer());
        await settle();
        await openRecipe(ctx);
        click(ctx.main, ctx.doc, { act: 'groups-setup' });
        await settle();
        return ctx;
    };
    const savedGroups = async ctx => {
        click(ctx.main, ctx.doc, { act: 'shape-save' });
        wireSheet(ctx.scrim, 'Two spot press index');
        ctx.sheet().ok();
        await settle();
        const posted = ctx.posts.find(p => /\/presets$/.test(p.url));
        if (!posted) throw new Error('the save posted nothing');
        return JSON.parse(posted.body);
    };
    const groupAdd = (ctx, g, key) => {
        click(ctx.main, ctx.doc, { act: 'set-add', g: String(g) });
        pk.pick(ctx.host, key);
    };

    await pin('a group\'s + Add a setting offers its own keys only, and they ride the save as groups[i].advanced', async () => {
        const ctx = await groupPage();
        click(ctx.main, ctx.doc, { act: 'set-add', g: '1' });
        const offered = pk.rows(ctx.host).map(r => r.getAttribute('data-value'));
        for (const key of ['allowed_payload_codes', 'sequence', 'evac_nodes', 'partial_dest', 'changeover_carryover_disposition']) {
            if (offered.indexOf(key) >= 0) throw new Error('a group is offered ' + key + ', which a recipe may not say');
        }
        // AUTO REORDER IS ONE ROW, "on at <point>" as a
        // style's row reads: one setting, not Reorder point and Auto reorder.
        for (const key of ['reorder', 'keep_staged_node', 'refill_by', 'strict_pack', 'curtain_required']) {
            if (offered.indexOf(key) < 0) throw new Error('a group is not offered ' + key + ': ' + offered.join(', '));
        }
        if (offered.indexOf('reorder_point') >= 0 || offered.indexOf('auto_reorder') >= 0) throw new Error('auto reorder is two settings: ' + offered.join(', '));
        pk.pick(ctx.host, 'reorder');
        await settle();
        let right = between(groupsHTML(ctx.root), 'data-gcard="1"', '<div class="pd-floor"');
        const row = between(right, 'data-exc="set-reorder"', '</table>');
        if (!/on at <input[^>]*data-setnum="reorder_point" data-key="reorder" data-g="1"/.test(row)) throw new Error('the row does not read "on at <point>": ' + row);
        typeNumber(ctx, { setnum: 'reorder_point', key: 'reorder', g: '1' }, '1');
        right = between(groupsHTML(ctx.root), 'data-gcard="1"', '<div class="pd-floor"');
        if (right.indexOf('Set for this group') < 0 || (right.match(/data-exc="set-/g) || []).length !== 1) {
            throw new Error('Right Hand\'s card does not list the one row: ' + plain(right));
        }
        const body = await savedGroups(ctx);
        if (JSON.stringify(body.groups[1].advanced) !== '{"reorder_point":1,"auto_reorder":true}') throw new Error('Right Hand sent ' + JSON.stringify(body.groups[1].advanced));
        if (body.groups[0].advanced) throw new Error('Left Hand sent settings nobody set: ' + JSON.stringify(body.groups[0].advanced));
        if ((body.cells || []).some(c => c.advanced)) throw new Error('a cell carries settings the save would drop');
    });

    // A recipe group says its Next carrier: the engineer picks it once, on
    // the group, and the save carries it.
    //
    // Scar: at SPR Press 6 the floor's styles minted Robot 1 because the
    // recipe had nowhere to say Robot 2.
    await pin('a group\'s Next carrier is a choice of three robots, and the save sends it', async () => {
        const ctx = await groupPage();
        groupAdd(ctx, 1, 'refill_by');
        await settle();
        const right = between(groupsHTML(ctx.root), 'data-gcard="1"', '<div class="pd-floor"');
        const seg = (right.match(/<div class="pd-seg">.*?<\/div>/) || [''])[0];
        if (segWords(right, '') !== 'Robot 1 / Robot 2 / Robot 3' || !/class="on"[^>]*data-v="index_robot"/.test(seg)) {
            throw new Error('the choice is not Robot 1 / Robot 2 (on) / Robot 3: ' + seg);
        }
        click(ctx.main, ctx.doc, { act: 'set-seg', key: 'refill_by', g: '1', v: 'own_robot' });
        click(ctx.main, ctx.doc, { act: 'set-seg', key: 'refill_by', g: '1', v: 'index_robot' });
        await settle();
        const body = await savedGroups(ctx);
        if (JSON.stringify(body.groups[1].advanced) !== '{"refill_by":"index_robot"}') throw new Error('Right Hand sent ' + JSON.stringify(body.groups[1].advanced));
    });

    await pin('a group\'s strict pack carries its tolerance, and the save sends both', async () => {
        const ctx = await groupPage();
        groupAdd(ctx, 1, 'strict_pack');
        await settle();
        const right = between(groupsHTML(ctx.root), 'data-gcard="1"', '<div class="pd-floor"');
        if (right.indexOf('data-setnum="pack_tolerance_pct"') < 0) throw new Error('no tolerance beside strict pack: ' + plain(right));
        typeNumber(ctx, { setnum: 'pack_tolerance_pct', key: 'pack_tolerance_pct', g: '1' }, '5');
        const body = await savedGroups(ctx);
        if (JSON.stringify(body.groups[1].advanced) !== '{"strict_pack":true,"pack_tolerance_pct":5}') throw new Error('Right Hand sent ' + JSON.stringify(body.groups[1].advanced));
    });

    // THE DEPLOY NOTE, CLICK BY CLICK: the body is the grouped recipe
    // (P6_GROUPS), through the cells form, and the page stays on the saved recipe.
    await pin('the deploy note\'s clicks save SYNTH §2\'s recipe through the cells form', async () => {
        const ctx = Object.assign(p6Page(press6Composer()), { composer: press6Composer() });
        await settle();
        const posted = await deployNote(ctx);
        if (!posted) throw new Error('the save posted nothing');
        const groups = P6_GROUPS();
        delete groups[1].advanced;
        const want = ctx.win.DesktopBodies.flowPresetCreate('Two spot press index', {
            cells: [p6cell('PLN_006', 'PLN_005', 'ULN_002'), p6cell('PLN_007', 'PLN_008', 'ULN_005')], groups: groups,
        });
        if (posted.body !== JSON.stringify(want)) throw new Error('posted ' + posted.body + '\n      want   ' + JSON.stringify(want));
        if (ctx.sheet().open) throw new Error('the naming sheet is still open after the save');
    });

    await pin('a refused save says the server\'s words beside the cards', async () => {
        const says = 'PLN_005 is in both Left Hand and Right Hand — a node serves one group only';
        const ctx = Object.assign(p6Page(press6Composer(), null, () => Promise.resolve({
            ok: false, status: 400, json: async () => ({ error: says }),
        })), { composer: press6Composer() });
        await settle();
        await deployNote(ctx);
        const g = groupsHTML(ctx.root);
        if (g.indexOf('<div class="pd-refusal" id="pd-grefusal">' + says + '</div>') < 0) {
            throw new Error('the cards do not carry the refusal: ' + plain(g).slice(0, 300));
        }
        if (!ctx.sheet().open) throw new Error('the naming sheet closed over a refusal');
    });

    // THE PICTURE BY FOCUS, its grid held by the groups' pairs: PLN_005 feeds
    // PLN_006 and PLN_010, which stand in two rows, so it takes the middle row
    // in every state.
    await pin('the draft picture fades, tags and draws chevrons by focus', async () => {
        const { pic, svg } = pictureFrame(1084);
        const ctx = p6Page(press6Composer(), { extraIds: { 'pd-svg': svg }, realPicture: true });
        ctx.main.appendChild(pic);
        await settle();
        await openRecipe(ctx);
        click(ctx.main, ctx.doc, { act: 'groups-setup' });
        await settle();
        addSpot(ctx, 0, 'PLN_010');
        await settle();
        addSpot(ctx, 1, 'PLN_012');
        await settle();
        // The free positions shown: this pin reads every position's card,
        // the ones no group holds faint (the fold is pinned on its own).
        click(ctx.main, ctx.doc, { act: 'free-toggle' });
        await settle();
        const last = () => ctx.win.pictureCalls[ctx.win.pictureCalls.length - 1];
        const pairs = '{"PLN_005":["PLN_006","PLN_010"],"PLN_008":["PLN_007","PLN_012"]}';
        const state = (what, want) => {
            const o = last(), s = svg.innerHTML;
            if (o.relation !== true) throw new Error(what + ': not by relation');
            if (JSON.stringify(o.pairs) !== pairs) throw new Error(what + ': pairs ' + JSON.stringify(o.pairs) + ', want ' + pairs);
            if (topIn(s, 'PLN_005') - 18 !== topIn(s, 'PLN_010')) throw new Error(what + ': PLN_005 is not in PLN_010\'s row');
            for (const n of Object.keys(P6XY)) {
                const full = want.full.indexOf(n) >= 0;
                if (faintIn(s, n) === full) throw new Error(what + ': ' + n + (full ? ' is faint' : ' is full'));
            }
            for (const n of Object.keys(want.cvs)) {
                if (cvsIn(s, n) !== want.cvs[n]) throw new Error(what + ': ' + n + ' chevrons ' + JSON.stringify(cvsIn(s, n)) + ', want ' + JSON.stringify(want.cvs[n]));
            }
            for (const [n, t] of [['PLN_006', 'L g1'], ['PLN_010', 'L g1'], ['PLN_007', 'R g2'], ['PLN_012', 'R g2'], ['PLN_005', ''], ['PLN_009', '']]) {
                if (tagIn(s, n) !== t) throw new Error(what + ': ' + n + ' tag ' + JSON.stringify(tagIn(s, n)) + ', want ' + JSON.stringify(t));
            }
        };
        state('no focus', {
            full: ['PLN_005', 'PLN_006', 'PLN_007', 'PLN_008', 'PLN_010', 'PLN_012'],
            cvs: { PLN_005: '', PLN_006: '', PLN_010: '' },
        });
        if (cardMarkup(svg.innerHTML, 'PLN_006').indexOf('Left Hand · ★ default') < 0) throw new Error('PLN_006\'s card does not say it is Left Hand\'s ★ spot');
        if (cardMarkup(svg.innerHTML, 'PLN_005').indexOf('feeds PLN_006 · PLN_010') < 0) throw new Error('PLN_005\'s card does not say what it feeds');
        const card = makeElement('');
        card.dataset.gcard = '0';
        ctx.main.appendChild(card);
        bubble(card, 'mouseover', ctx.doc);
        state('Left Hand hovered', {
            full: ['PLN_005', 'PLN_006', 'PLN_010'],
            cvs: { PLN_005: '1u 2r', PLN_006: '2r', PLN_010: '2r', PLN_007: '', PLN_008: '' },
        });
        if (!/<div class="pd-grp focus" data-gcard="0"/.test(ctx.root.innerHTML) && !card.classList.contains('focus')) {
            throw new Error('the hovered card is not marked');
        }
        bubble(card, 'mouseout', ctx.doc);
        state('Left Hand left', { full: ['PLN_005', 'PLN_006', 'PLN_007', 'PLN_008', 'PLN_010', 'PLN_012'], cvs: { PLN_005: '' } });
        click(ctx.main, ctx.doc, { grow: 'PLN_010', g: '0' });
        await settle();
        state('the PLN_010 row', { full: ['PLN_005', 'PLN_010'], cvs: { PLN_005: '1u 2r', PLN_010: '2r', PLN_006: '' } });
        bubble(card, 'mouseover', ctx.doc);
        state('a pinned row outlives a hover', { full: ['PLN_005', 'PLN_010'], cvs: { PLN_010: '2r' } });
        click(ctx.main, ctx.doc, { grow: 'PLN_010', g: '0' });
        await settle();
        bubble(card, 'mouseout', ctx.doc);
        state('the row let go', { full: ['PLN_005', 'PLN_006', 'PLN_007', 'PLN_008', 'PLN_010', 'PLN_012'], cvs: { PLN_010: '' } });
    });

    // "ON THE FLOOR" IS THE SAVED CARD'S: generated from the spots, at and
    // carry Go computed, not from the draft.
    await pin('On the floor reads the saved card, and says when it is not saved yet', async () => {
        const saved = p6Page(press6Composer({ grouped: true, dest7: 'ULN_005' }));
        await settle();
        await openRecipe(saved);
        const g = groupsHTML(saved.root);
        if ((g.match(/data-gcard="\d+"/g) || []).length !== 2) throw new Error('a grouped recipe does not open with its cards: ' + plain(g).slice(0, 200));
        const floor = plain(between(saved.root.innerHTML, '<div class="pd-floor"', '</div></div>'));
        const want = 'On the floor Left Hand runs on PLN_006 or PLN_010, on deck PLN_005 · Right Hand on PLN_007 or PLN_012, ' +
            'on deck PLN_008 · nothing else is offered.';
        if (floor !== want) throw new Error('the block reads ' + JSON.stringify(floor) + '\n      want ' + JSON.stringify(want));
        addSpot(saved, 0, 'PLN_013');
        await settle();
        const dirty = plain(between(saved.root.innerHTML, '<div class="pd-floor"', '</div></div>'));
        if (dirty.indexOf(want.slice('On the floor '.length)) < 0 || dirty.indexOf('Your changes reach the floor when you save.') < 0) {
            throw new Error('an edited draft\'s block reads ' + JSON.stringify(dirty));
        }
        const fresh = p6Page(press6Composer());
        await settle();
        await openRecipe(fresh);
        click(fresh.main, fresh.doc, { act: 'groups-setup' });
        await settle();
        const unsaved = plain(between(fresh.root.innerHTML, '<div class="pd-floor"', '</div></div>'));
        const words = 'On the floor Not saved yet: what the floor can pick is said here once these groups are saved. ' +
            'Until then the floor runs this recipe without groups.';
        if (unsaved !== words) throw new Error('an unsaved block reads ' + JSON.stringify(unsaved));
    });

    await pin('On the floor says when the running style stands outside the groups', async () => {
        const ctx = p6Page(press6Composer({ grouped: true, dest7: 'ULN_005',
            running: [p6claim('PLN_013', 'PLN_005', 'SYN-P6-A', 'ULN_002'), p6claim('PLN_012', 'PLN_008', 'SYN-P6-B', 'ULN_005')] }));
        await settle();
        await openRecipe(ctx);
        const floor = plain(between(ctx.root.innerHTML, '<div class="pd-floor"', '</div></div>'));
        if (floor.indexOf('The running style SYN-RUN stands outside these groups: PLN_013 is in none of them.') < 0) {
            throw new Error('the block reads ' + JSON.stringify(floor));
        }
        const inside = p6Page(press6Composer({ grouped: true, dest7: 'ULN_005' }));
        await settle();
        await openRecipe(inside);
        if (/running style/.test(inside.root.innerHTML)) throw new Error('a running style inside its groups is reported');
    });

    // THE SHOTS HARNESS'S ONE-SHOTS: every state photographed is a URL.
    await pin('#tab=presets;recipe= opens the draft, and ;groups= ;focus= ;row= reach each state', async () => {
        const a = p6Page(press6Composer(), { hash: '#tab=presets;recipe=7;groups=1;focus=Right Hand' });
        await settle();
        if (a.root.innerHTML.indexOf('Recipe · Two spot press index') < 0) throw new Error(';recipe= opened no draft');
        if (!/<div class="pd-grp focus" data-gcard="1"/.test(a.root.innerHTML)) throw new Error(';groups=1;focus=Right Hand did not focus Right Hand');
        if (a.doc.body.dataset.pdRecipe !== 'draft;groups=2;focus=Right Hand') throw new Error('marker ' + JSON.stringify(a.doc.body.dataset.pdRecipe));
        const b = p6Page(press6Composer({ grouped: true, dest7: 'ULN_005' }), {
            hash: '#tab=presets;recipe=7;row=PLN_010',
        });
        await settle();
        if (!/<tr class="focus" data-grow="PLN_010"/.test(b.root.innerHTML)) throw new Error(';row=PLN_010 did not click the row');
        if (b.doc.body.dataset.pdRecipe !== 'draft;groups=2;floor=saved;row=PLN_010') {
            throw new Error('marker ' + JSON.stringify(b.doc.body.dataset.pdRecipe));
        }
        if (b.win.replaceStates.some(u => /recipe=|groups=|focus=|row=/.test(u))) {
            throw new Error('a one-shot was minted back into the address: ' + b.win.replaceStates.join(' | '));
        }
    });

    // ── New style's Spots step ──
    // After a part per slot: the same relation picture and the same
    // spotsTap / spotsLit the station runs, over the recipe's card, opened on
    // its last_moves. The mint sends the moves as overrides, and its body is
    // the station's mintBody bytes with the desktop's node per part.
    await pin('flowMint is the station\'s mintBody bytes for the same picks and moves', async () => {
        const B = require(path.join(SRC_DIR, 'desktop-bodies.js'));
        const modelSrc = fs.readFileSync(path.join(SRC_DIR, '..', '..', 'operator-station', 'composer-model.js'), 'utf8');
        const M = vm.runInThisContext('(function(module){' + modelSrc + '\nreturn module.exports;})', { filename: 'composer-model.js' })({ exports: {} });
        const moves = { PLN_006: 'PLN_010', PLN_007: 'PLN_012' };
        for (const mv of [moves, {}]) {
            const a = JSON.stringify(B.flowMint(7, [{ code: 'SYN-P6-A' }, { code: 'SYN-P6-B' }], 18, mv));
            const b = JSON.stringify(M.mintBody(7, ['SYN-P6-A', 'SYN-P6-B'], 18, mv));
            if (a !== b) throw new Error('moves ' + JSON.stringify(mv) + ': flowMint ' + a + '\n      mintBody ' + b);
        }
    });

    const newStylePage = (composer, hash) => {
        const ids = {};
        for (const id of ['pd-newrecipe', 'pd-newslots', 'pd-newname', 'pd-newspots']) ids[id] = makeElement(id);
        const ctx = p6Page(composer, { hash: hash, realPicture: true, extraIds: ids });
        const slot = (i, code) => Object.assign(makeElement(''), { value: code, type: 'select' });
        // The sheet's fields, answered by the layer's sheet when it opens
        // (loadPage's openSheet reads scrim._sheetFields); its status line is
        // the one that sheet shows.
        ctx.scrim._sheetFields = { slot0: slot(0, 'SYN-P6-A'), slot1: slot(1, 'SYN-P6-B'),
            recipe: Object.assign(makeElement(''), { value: '7' }), catid: Object.assign(makeElement(''), { value: '' }) };
        const tap = node => {
            const box = makeElement('pd-nsvg');
            ctx.sheet().el.appendChild(box);
            const c = makeElement('');
            c.dataset.pos = node;
            box.appendChild(c);
            bubble(c, 'click', ctx.doc);
        };
        const status = { get textContent() { return ctx.scrim._lastSheetStatus ? ctx.scrim._lastSheetStatus.textContent : ''; } };
        return Object.assign(ctx, { ids: ids, tap: tap, status: status });
    };
    await pin('New style asks where the spots go, opened where the cell last ran the recipe', async () => {
        const ctx = newStylePage(press6Composer(), '#newstyle=7');
        await settle();
        if (!ctx.sheet().open) throw new Error(';newstyle=7 opened no sheet');
        const spots = ctx.ids['pd-newspots'].innerHTML;
        if (spots.indexOf('id="pd-nsvg"') < 0) throw new Error('the sheet draws no Spots picture: ' + plain(spots).slice(0, 200));
        if (plain(spots).indexOf('PLN_006 → PLN_010') < 0 || plain(spots).indexOf('PLN_007 → PLN_012') < 0) {
            throw new Error('the Spots step is not pre-filled from last_moves: ' + plain(spots));
        }
        const o = ctx.win.pictureCalls[ctx.win.pictureCalls.length - 1] || {};
        if (o.relation !== true || o.editable !== true) throw new Error('the Spots picture is not the relation picture, tappable');
        ctx.tap('PLN_010');
        const lit = ctx.win.pictureCalls[ctx.win.pictureCalls.length - 1] || {};
        if (JSON.stringify(lit.targets) !== '["PLN_006","PLN_009"]' || lit.selected !== 'PLN_010' || !lit.selectCard) {
            throw new Error('a tap on PLN_010 lit ' + JSON.stringify(lit.targets) + ' selected ' + lit.selected);
        }
        ctx.tap('PLN_009');
        if (plain(ctx.ids['pd-newspots'].innerHTML).indexOf('PLN_006 → PLN_009') < 0) throw new Error('the move did not land: ' + plain(ctx.ids['pd-newspots'].innerHTML));
        if (ctx.doc.body.dataset.pdNewStyle !== 'spots;moves=2') throw new Error('marker ' + JSON.stringify(ctx.doc.body.dataset.pdNewStyle));
    });

    await pin('the New style mint sends the Spots step\'s moves as overrides, the station\'s bytes', async () => {
        const ctx = newStylePage(press6Composer(), '#newstyle=7');
        await settle();
        ctx.sheet().ok();
        await settle();
        const posted = ctx.posts.find(p => /\/flow\/mint$/.test(p.url));
        if (!posted) throw new Error('Create minted nothing: ' + ctx.status.textContent);
        const want = ctx.win.ComposerModel.mintBody(7, ['SYN-P6-A', 'SYN-P6-B'], 18, { PLN_006: 'PLN_010', PLN_007: 'PLN_012' });
        want.parts[0].node = 'PLN_010';
        want.parts[1].node = 'PLN_012';
        if (posted.body !== JSON.stringify(want)) throw new Error('posted ' + posted.body + '\n      want   ' + JSON.stringify(want));
    });

    // USE A RECIPE draws the relation picture of what it would lay on.
    await pin('Use a recipe shows the shape on the relation picture', async () => {
        const ctx = p6Page(press6Composer(), { realPicture: true });
        await settle();
        click(ctx.main, ctx.doc, { act: 'use-preset' });
        popPick(ctx.pop, 'Two spot press index');
        if (!ctx.sheet().open) throw new Error('Use a recipe opened no sheet');
        if (ctx.sheet().el.innerHTML.indexOf('id="pd-usvg"') < 0) throw new Error('the Use sheet draws no picture');
        const o = ctx.win.pictureCalls[ctx.win.pictureCalls.length - 1] || {};
        if (o.relation !== true) throw new Error('the Use sheet\'s picture is not by relation');
        if (JSON.stringify((o.active || []).slice().sort()) !== '["PLN_005","PLN_008","PLN_010","PLN_012"]') {
            throw new Error('the Use sheet draws full ' + JSON.stringify(o.active));
        }
    });
}

// ── Settings · the sections in order, Auto-reorder, the recipes ──────────────
//
// One page on Settings: every write recorded; the line's auto-reorder switch
// read on, never switched, and read back off once anything is posted to it.
async function settingsSectionsPins(h) {
    const { pin, okJSON, click, settle } = h;
    // Health only while it has items, then the rest; Positions and routing on
    // every process but a Core loader's. The cards in their groups' order:
    // the line, counting and part identity, at the station, Danger, whose card
    // is headed by what it does, "Delete this process".
    const ORDER = ['Line', 'Parts', 'Positions and routing', 'Production counter', 'Part identity (CATID)', 'Counted somewhere else',
        'Operator setup', 'Auto-reorder', 'Quality hold', 'Light curtain', 'Danger'];
    const GROUPS = ['The line', 'Counting and part identity', 'At the station', 'Danger'];
    const page = o => {
        o = o || {};
        const writes = [];
        let sw = o.autoReorder || { on: true };
        const ctx = loadPage(Object.assign(o.stations ? { stations: o.stations, stationNodes: o.stationNodes } : {},
            o.composer ? { composer: o.composer } : {}, o.processes ? { processes: o.processes } : {}, {
            allowSheet: true, hash: '#tab=settings', extraIds: { 'sp-st': pickerHost('sp-st'), 'pd-scrlines': pickerHost('pd-scrlines') },
            fetch: (url, init) => {
                const method = (init && init.method) || 'GET';
                if (url === '/api/processes/1/auto-reorder' && method === 'GET') return okJSON(sw);
                if (url === '/api/processes/1/presets' && o.presets) return okJSON(o.presets);
                if (url === '/api/processes/1/routing-nodes' && method === 'GET' && o.routing) return okJSON({ rows: o.routing });
                if (method === 'GET') return null;
                writes.push({ method: method, url: url, body: init.body ? JSON.parse(init.body) : null });
                if (url === '/api/processes/1/auto-reorder') {
                    sw = { on: false,
                        last_flip: { turned_on: false, by: 's.brown', source: 'processes', at: '2026-11-14T10:32:00Z' } };
                }
                return okJSON({ ok: true });
            },
        }));
        return Object.assign(ctx, { writes: writes });
    };
    const prov = ctx => (findIn(ctx.root, '.prov')[0] || {}).textContent || '';
    const switched = (ctx, key) => (ctx.root.innerHTML.match(new RegExp('data-st="' + key + '" role="switch" aria-checked="(true|false)"')) || [])[1];
    const lineRow = html => (html.match(/<button class="pd-chk[^"]*" data-act="ar-toggle".*?<\/span>/) || [''])[0];

    // THE SECTION LIST AND THE CARDS ARE ONE ORDER: the list down the left is
    // each card's button, in the order the cards are drawn. GROUPED BY WHAT
    // THEY ARE ABOUT: a heading per group on the page, and in the list over a
    // group of more than one card.
    await pin('Settings draws its section cards in their groups, and a section list of the same down the left', async () => {
        const ctx = page();
        await settle();
        const html = ctx.root.innerHTML;
        const heads = (html.match(/<h2>[^<]*<\/h2>/g) || []).map(x => x.slice(4, -5));
        const wantHeads = ORDER.map(x => (x === 'Danger' ? 'Delete this process' : x));
        if (JSON.stringify(heads) !== JSON.stringify(wantHeads)) throw new Error('the sections read ' + JSON.stringify(heads));
        const groups = (html.match(/<h3 class="pd-stgroup">[^<]*<\/h3>/g) || []).map(x => x.replace(/<[^>]+>/g, ''));
        if (JSON.stringify(groups) !== JSON.stringify(GROUPS)) throw new Error('the groups read ' + JSON.stringify(groups));
        const navGroups = (html.match(/<span class="pd-stnavg">[^<]*<\/span>/g) || []).map(x => x.replace(/<[^>]+>/g, ''));
        if (JSON.stringify(navGroups) !== JSON.stringify(GROUPS.slice(0, 3))) throw new Error('the list groups read ' + JSON.stringify(navGroups));
        const cards = (html.match(/<section class="pd-card[^"]*" data-sect="[^"]*"/g) || []).map(x => x.replace(/^.*data-sect="/, '').slice(0, -1));
        if (JSON.stringify(cards) !== JSON.stringify(ORDER)) throw new Error('the cards read ' + JSON.stringify(cards));
        if (html.indexOf('<nav class="pd-stnav" aria-label="Settings sections">') < 0) throw new Error('no section list down the left');
        const jump = (html.match(/data-act="st-jump" data-to="[^"]*"/g) || []).map(x => x.replace(/^.*data-to="/, '').slice(0, -1));
        if (JSON.stringify(jump) !== JSON.stringify(cards)) {
            throw new Error('the section list is not the cards\' order: list ' + JSON.stringify(jump) + ', cards ' + JSON.stringify(cards));
        }
        for (const gone of ['data-act="st-more"', '<h2>More</h2>', '<h2>General</h2>', 'data-act="ar-shown"', 'class="pd-jump"',
            '<h2>Screens and positions</h2>', '<h2>Routing set</h2>', '<h2>Position settings</h2>', '<h2>Changeover</h2>']) {
            if (html.indexOf(gone) >= 0) throw new Error('Settings still draws ' + gone);
        }
    });

    // THE OFFERED START LIGHTS WITHOUT A RELOAD: greyed until the Edge has
    // the bins, its item is read again on the page's timer, and the tab is
    // drawn once, when it lights. With nothing greyed the timer reads nothing.
    await pin('a health item\'s START greyed until the bins are known lights by itself', async () => {
        const intervals = [];
        let waits = true;
        let reads = 0;
        const ctx = loadPage({
            allowSheet: true, hash: '#tab=settings', intervals,
            extraIds: { 'sp-st': pickerHost('sp-st'), 'pd-scrlines': pickerHost('pd-scrlines') },
            fetch: url => {
                if (url !== '/api/processes/1/catid-health') return null;
                reads++;
                return okJSON({ items: [{ kind: 'wrong_part', severity: 'red', headline: 'The PLC is on 1002',
                    action: Object.assign({ kind: 'start_changeover', to_style_id: 20, to_style_name: 'ALT' }, waits ? { waits: true } : {}) }] });
            },
        });
        ctx.win.CatidHealth = require(path.join(SRC_DIR, 'catid-health.js'));
        const start = () => (ctx.root.innerHTML.match(/<button[^>]*data-act="ch-start"[^>]*>/) || [''])[0];
        await settle();
        intervals[0]();
        await settle();
        if (start().indexOf(' disabled') < 0) throw new Error('Core not heard, the item\'s START reads ' + JSON.stringify(start()));
        waits = false;
        intervals[0]();
        await settle();
        if (!start() || start().indexOf(' disabled') >= 0) throw new Error('Core heard, the item\'s START reads ' + JSON.stringify(start()));
        const was = reads;
        intervals[0]();
        await settle();
        if (reads !== was) throw new Error('nothing is greyed, and the timer read the items again');
    });

    // A DOT WHERE SOMETHING STILL NEEDS FILLING IN, with why, said where it is
    // reached: a counter not wired, a line with no position.
    await pin('the section list lights a dot, with why, on a counter not wired and a line still missing a position', async () => {
        const routing = [{ id: 1, core_node_name: 'SMN_010', role: 'source', label: 'SMN_010', enabled: true, sequence: 1 },
            { id: 2, core_node_name: 'DN_001', role: 'destination', label: 'DN_001', enabled: true, sequence: 1 }];
        const ctx = page({ routing: routing });
        await settle();
        const dots = (ctx.root.innerHTML.match(/data-to="[^"]*" title="[^"]*"/g) || []).map(x => x.replace(/^data-to="([^"]*)" title="([^"]*)"$/, '$1: $2'));
        const want = ['Positions and routing: still to pick: Positions', 'Production counter: not wired'];
        if (JSON.stringify(dots) !== JSON.stringify(want)) throw new Error('the dots read ' + JSON.stringify(dots));
        const wired = page({ routing: routing, processes: [{ id: 1, name: 'Press 1', group_id: 0, active_style_id: 1, flow_composer_enabled: true,
            counter_plc_name: 'PLC_A', counter_tag_name: 'CountA', counter_enabled: true }] });
        await settle();
        if (/data-to="Production counter" title=/.test(wired.root.innerHTML)) throw new Error('a wired counter still has its dot');
        if (wired.root.innerHTML.indexOf('<section class="pd-card warn" data-sect="Production counter">') >= 0) throw new Error('a wired counter\'s card is still outlined');
        if (ctx.root.innerHTML.indexOf('<section class="pd-card warn" data-sect="Production counter">') < 0) throw new Error('a counter not wired is not outlined');
    });

    // A SECTION LINK SCROLLS ITS CARD INTO VIEW: settingsHeading
    // answers the card, not the h2 inside it.
    await pin('a section link scrolls its card into view', async () => {
        const ctx = page();
        await settle();
        const card = makeElement('');
        card.classList.add('pd-card');
        const h2 = makeElement('');
        h2.textContent = 'Auto-reorder';
        card.appendChild(h2);
        ctx.root.querySelectorAll = sel => (sel === 'h2' ? [h2] : []);
        click(ctx.root, ctx.doc, { act: 'st-jump', to: 'Auto-reorder' });
        await settle();
        if (!card.lastScroll) throw new Error('the card was not scrolled to' + (h2.lastScroll ? ' (its heading was)' : ''));
    });

    // ONE LINE EACH: the note under Changeover's choice,
    // and the one under Counting on a process with an Index Swap position.
    await pin('the notes under Changeover and Counting are one line each', async () => {
        const c = { styles: [{ id: 1, name: 'Style A', claims: [{ core_node_name: 'PLN_01', role: 'produce',
            swap_mode: 'two_robot_press_index', payload_code: 'PART-A', paired_core_node: 'PLN_02' }],
            parts: ['PART-A'], advanced: {} }], routing: [], presets: [], palette: ['PART-A'],
            cell: { positions: [{ core_node_name: 'PLN_01', kind: 'front', sequence: 1 }, { core_node_name: 'PLN_02', kind: 'back', sequence: 2 }], groups: {} } };
        const ctx = page({ composer: c });
        await settle();
        const html = ctx.root.innerHTML;
        for (const line of ['Cut over automatically finishes a started changeover; it never starts one.',
            'Index Swap keeps a drained same-part bin at changeover only while counted.']) {
            if (html.indexOf('<p class="pd-note">' + line + '</p>') < 0) {
                throw new Error('no note reads ' + JSON.stringify(line) + ': ' + JSON.stringify(html.match(/<p class="pd-note">[^<]*<\/p>/g)));
            }
        }
    });

    // THREE, THEN THE REST ON ASK, as the recipes fold
    // their older versions.
    await pin('Found in your flows draws three, then "N more · show"', async () => {
        const cands = [1, 2, 3, 4, 5].map(i => ({ shape_key: 'k' + i, mode: 'single_robot', where: 'PLN_0' + i,
            members: [i], member_names: ['Style ' + i] }));
        const ctx = page({ presets: { presets: [], candidates: cands } });
        await settle();
        const rows = () => (ctx.root.innerHTML.match(/<div class="pd-cand" data-cand=/g) || []).length;
        const tail = () => plain((ctx.root.innerHTML.match(/<p class="pd-dim">[^<]*<button class="pd-dimlink" data-act="cand-more">[^<]*<\/button><\/p>/) || [''])[0]);
        if (rows() !== 3 || tail() !== '2 more · show') throw new Error('folded: ' + rows() + ' rows, ' + JSON.stringify(tail()));
        click(ctx.root, ctx.doc, { act: 'cand-more' });
        await settle();
        if (rows() !== 5 || tail() !== 'all 5 · first 3 only') throw new Error('shown: ' + rows() + ' rows, ' + JSON.stringify(tail()));
    });

    // THE LINE'S SWITCH SAVES WITH THE PAGE: a press is a draft, its meaning
    // said beside it; Save sends it on its own door, and the read-back says
    // who switched it.
    await pin('the line\'s auto-reorder switch is a draft: only Save sends it, and the read-back says who switched it', async () => {
        const ctx = page();
        await settle();
        const on = '<button class="pd-chk on" data-act="ar-toggle" role="switch" aria-checked="true"></button>' +
            '<span class="pd-swmean">On · positions armed on their style rows ask on their own</span>';
        if (lineRow(ctx.root.innerHTML) !== on) throw new Error('the line reads ' + JSON.stringify(lineRow(ctx.root.innerHTML)));
        if (ctx.root.innerHTML.indexOf('<small>never switched</small>') < 0) throw new Error('the line does not say it was never switched');
        if (ctx.root.innerHTML.indexOf('data-act="ar-flip"') >= 0) throw new Error('the pressed-at-once Switch off is still drawn');
        // Twice is where it was: nothing to save.
        click(ctx.root, ctx.doc, { act: 'ar-toggle' });
        click(ctx.root, ctx.doc, { act: 'ar-toggle' });
        await settle();
        if (ctx.writes.length || prov(ctx) !== 'No unsaved changes') throw new Error('off and on again: ' + JSON.stringify(ctx.writes) + ', ' + prov(ctx));
        click(ctx.root, ctx.doc, { act: 'ar-toggle' });
        await settle();
        if (ctx.writes.length) throw new Error('the switch wrote before Save: ' + JSON.stringify(ctx.writes));
        if (prov(ctx) !== 'Unsaved changes') throw new Error('the switch is not in the draft: ' + prov(ctx));
        const off = '<button class="pd-chk" data-act="ar-toggle" role="switch" aria-checked="false"></button>' +
            '<span class="pd-swmean">Off · no position asks on its own, and no spare is kept staged</span>';
        if (lineRow(ctx.root.innerHTML) !== off) throw new Error('pressed, the line reads ' + JSON.stringify(lineRow(ctx.root.innerHTML)));
        findIn(ctx.root, '[data-set="save"]')[0].click();
        for (let i = 0; i < 3; i++) await settle();
        if (JSON.stringify(ctx.writes) !== JSON.stringify([{ method: 'POST', url: '/api/processes/1/auto-reorder', body: { on: false } }])) {
            throw new Error('Save wrote ' + JSON.stringify(ctx.writes));
        }
        if (lineRow(ctx.root.innerHTML) !== off) throw new Error('read back, the line reads ' + JSON.stringify(lineRow(ctx.root.innerHTML)));
        if (!/<small>switched off by s\.brown, [^<]+<\/small>/.test(ctx.root.innerHTML)) throw new Error('the read-back does not say who switched it');
        if (prov(ctx) !== 'No unsaved changes') throw new Error('the bar after Save reads ' + prov(ctx));
    });

    // A LINE READ OFF stands off, the switch where it was read, until it is
    // pressed. Before the switch was the line's setting, a line off at some
    // of its positions said how many.
    await pin('a line read off says it is off, until the switch is pressed', async () => {
        const ctx = page({ autoReorder: { on: false } });
        await settle();
        if (lineRow(ctx.root.innerHTML).indexOf('<span class="pd-swmean">Off · no position asks on its own, and no spare is kept staged</span>') < 0) {
            throw new Error('the line reads ' + JSON.stringify(lineRow(ctx.root.innerHTML)));
        }
        click(ctx.root, ctx.doc, { act: 'ar-toggle' });
        await settle();
        if (lineRow(ctx.root.innerHTML).indexOf('<span class="pd-swmean">On · positions armed on their style rows ask on their own</span>') < 0) {
            throw new Error('pressed, the line reads ' + JSON.stringify(lineRow(ctx.root.innerHTML)));
        }
    });

    await pin('Show the switch on the station is a setting: Save sends it on its own door', async () => {
        const ctx = page();
        await settle();
        click(ctx.root, ctx.doc, { act: 'st-toggle', st: 'auto_reorder_switch_hmi' });
        await settle();
        if (ctx.writes.length) throw new Error('the station switch wrote before Save: ' + JSON.stringify(ctx.writes));
        if (prov(ctx) !== 'Unsaved changes') throw new Error('the station switch is not in the draft: ' + prov(ctx));
        findIn(ctx.root, '[data-set="save"]')[0].click();
        for (let i = 0; i < 3; i++) await settle();
        const want = [{ method: 'POST', url: '/api/processes/1/auto-reorder-station', body: { shown: true } }];
        if (JSON.stringify(ctx.writes) !== JSON.stringify(want)) throw new Error('Save wrote ' + JSON.stringify(ctx.writes));
    });

    // A sheet that saves over Settings re-reads the process (refreshProcess):
    // what Settings has not saved yet stays, and the bar still says so.
    await pin('a screen renamed in its sheet keeps what Settings has not saved', async () => {
        const ctx = page({ stations: [{ id: 10, process_id: 1, name: 'Screen A', enabled: true }], stationNodes: { 10: [] } });
        await settle();
        const was = switched(ctx, 'flow_composer_enabled');
        click(ctx.root, ctx.doc, { act: 'st-toggle', st: 'flow_composer_enabled' });
        await settle();
        const picked = switched(ctx, 'flow_composer_enabled');
        if (!was || picked === was) throw new Error('setup: the switch did not move: ' + was + ' -> ' + picked);
        click(ctx.root, ctx.doc, { act: 'screen-edit', station: '10' });
        await settle();
        if (!ctx.sheet().open) throw new Error('setup: the screen sheet did not open');
        ctx.sheet().ok();
        for (let i = 0; i < 3; i++) await settle();
        if (!ctx.writes.some(w => w.method === 'PUT' && w.url === '/api/operator-stations/10')) {
            throw new Error('setup: the sheet wrote ' + JSON.stringify(ctx.writes));
        }
        if (switched(ctx, 'flow_composer_enabled') !== picked) throw new Error('the switch went back when the sheet saved');
        if (prov(ctx) !== 'Unsaved changes') throw new Error('the bar forgot the draft: ' + prov(ctx));
    });

    // A repeated name is the same recipe changing: the table lists the newest
    // version of each, and the older ones on show.
    await pin('Recipes list the newest version of each, the older ones on show', async () => {
        const recipe = (id, name, version) => ({ id: id, name: name, version: version, mode: '', where: 'PLN_01 / PLN_02',
            members: [], drifted: [], created_at: '2026-11-0' + id + 'T08:00:00Z', created_by: 's.brown' });
        const ctx = page({ presets: { presets: [recipe(3, 'Two up', 2), recipe(1, 'Two up', 1), recipe(5, 'One up', 1)], candidates: [] } });
        await settle();
        const rows = () => (ctx.root.innerHTML.match(/<tr class="[^"]*" data-preset="\d+"/g) || []).map(x => x.replace(/^.*data-preset="/, '').slice(0, -1));
        if (JSON.stringify(rows()) !== '["3","5"]') throw new Error('the recipes listed ' + JSON.stringify(rows()));
        const html = ctx.root.innerHTML;
        if (html.indexOf('<label>Recipes<small>2 recipes · newest version of each</small></label>') < 0) throw new Error('the Recipes row does not say what it lists');
        if (html.indexOf('1 older version · <button class="pd-dimlink" data-act="preset-older">show</button>') < 0) throw new Error('no show for the older version');
        click(ctx.root, ctx.doc, { act: 'preset-older' });
        await settle();
        if (JSON.stringify(rows()) !== '["3","1","5"]') throw new Error('show listed ' + JSON.stringify(rows()));
        if (ctx.writes.length) throw new Error('show wrote ' + JSON.stringify(ctx.writes));
    });
}

// ── Settings · Positions and the Add positions checklist ─────────────────────
//
// Press 6 with its two screens: the press's own (18) and the Unloader (25).
// Press 4 holds PLN_001; the Bin Loader holds SMN_001, a Core loader's window.
// The screen's list the SERVER answers carries PLN_009BCD, which the page was
// not loaded with: an add that sent the page's own list would drop it.
async function settingsPositionsPins(h) {
    const { pin, okJSON, click, wireSheet, settle } = h;
    const live = () => [
        { id: 87, process_id: 1, process_name: 'Press 6', operator_station_id: 18, station_name: 'Press 6 Operator Screen',
            core_node_name: 'PLN_005', name: 'PLN_005', sequence: 1, enabled: true },
        { id: 127, process_id: 1, process_name: 'Press 6', operator_station_id: 18, station_name: 'Press 6 Operator Screen',
            core_node_name: 'PLN_006BCD', name: 'PLN_006BCD', sequence: 2, enabled: true },
        { id: 144, process_id: 1, process_name: 'Press 6', operator_station_id: 25, station_name: 'Unloader',
            core_node_name: 'ULN_002', name: 'ULN_002', sequence: 1, enabled: true },
        { id: 89, process_id: 1, process_name: 'Press 6', operator_station_id: null, station_name: '',
            core_node_name: 'PLN_009', name: 'PLN_009', sequence: 3, enabled: true },
        { id: 50, process_id: 2, process_name: 'Press 4', operator_station_id: 30, station_name: 'P400',
            core_node_name: 'PLN_001', name: 'PLN_001', sequence: 1, enabled: true },
        { id: 60, process_id: 3, process_name: 'Bin Loader', operator_station_id: 8, station_name: 'Bin Loader',
            core_node_name: 'SMN_001', name: 'SMN_001', sequence: 1, enabled: true },
    ];
    const coreNodes = [
        { name: 'PLN_001', node_type: 'storage' }, { name: 'PLN_005', node_type: 'storage' },
        { name: 'PLN_005PAL', node_type: 'storage' }, { name: 'PLN_006BCD', node_type: 'storage' },
        { name: 'PLN_006PAL', node_type: 'storage' }, { name: 'PLN_009', node_type: 'storage' },
        { name: 'SMN_001', node_type: 'storage', shared_loader: true },
        { name: 'SMN_002', node_type: 'storage' }, { name: 'ULN_002', node_type: 'storage' },
        { name: 'Press Unloader', node_type: 'NGRP', members: ['ULN_002', 'ULN_005'] },
    ];
    const claimed = { 18: ['PLN_005', 'PLN_006BCD', 'PLN_009BCD'], 25: ['ULN_002'] };
    // One Press 6 page on Settings: every write recorded, the claimed-nodes
    // read answered from `claimed` unless `readFails`, the impact from `warning`.
    const page = (hash, o) => {
        o = o || {};
        const writes = [];
        const reads = [];
        // Settings' set pick and the screen lines under it: the one editor of
        // the process's positions, except on a Core loader's process.
        const spHost = pickerHost('sp-st');
        const linesHost = pickerHost('pd-scrlines');
        const stations = o.stations || [{ id: 18, process_id: 1, name: 'Press 6 Operator Screen' }, { id: 25, process_id: 1, name: 'Unloader' }];
        const ctx = loadPage({
            allowSheet: true, hash: hash, extraIds: { 'sp-st': spHost, 'pd-scrlines': linesHost },
            processes: [Object.assign({ id: 1, name: 'Press 6', group_id: 0, active_style_id: 1, flow_composer_enabled: true }, o.process || {})],
            stations: stations,
            stationNodes: o.stationNodes || { 18: ['PLN_005', 'PLN_006BCD'], 25: ['ULN_002'] },
            fetch: (url, init) => {
                const method = (init && init.method) || 'GET';
                if (method === 'GET') reads.push(url);
                if (url === '/api/process-nodes') return okJSON((o.live || live)());
                if (url === '/api/core-nodes') return okJSON(coreNodes);
                if (url === '/api/operator-stations' && method === 'GET') return okJSON(o.stationsRead ? o.stationsRead() : stations);
                if (url === '/api/operator-stations' && method === 'POST') {
                    writes.push({ method: method, url: url, body: JSON.parse(init.body) });
                    return okJSON({ id: 40 });
                }
                // The positions on no screen: the process's own set-to.
                const lp = /^\/api\/processes\/1\/positions(\/impact)?$/.exec(url);
                if (lp && method !== 'GET') {
                    writes.push({ method: method, url: url, body: JSON.parse(init.body) });
                    return okJSON(lp[1] ? { warning: o.warning || '' } : { status: 'ok', kept: [], nodes: JSON.parse(init.body).nodes });
                }
                if (url === '/api/processes/1/routing-nodes' && method === 'PUT') {
                    writes.push({ method: method, url: url, body: JSON.parse(init.body) });
                    return okJSON({ status: 'ok' });
                }
                if (url === '/api/processes/1/routing-nodes' && !o.routingFails) {
                    return okJSON({ rows: [
                        { id: 1, core_node_name: 'SMN_002', role: 'source', label: 'SMN_002', enabled: true, sequence: 1 },
                        { id: 2, core_node_name: 'DN_001', role: 'destination', label: 'DN_001', enabled: true, sequence: 1 },
                    ] });
                }
                const m = /^\/api\/operator-stations\/(\d+)\/claimed-nodes(\/impact)?$/.exec(url);
                if (!m) return null;
                if (method === 'GET') {
                    return o.readFails ? Promise.resolve({ ok: false, status: 500, json: async () => ({}) })
                        : okJSON((o.claimed || claimed)[m[1]] || []);
                }
                writes.push({ method: method, url: url, body: JSON.parse(init.body) });
                if (m[2]) return okJSON({ warning: o.warning || '' });
                return okJSON(Object.assign({ status: 'ok', kept: [] }, o.answer ? { nodes: o.answer } : {}));
            },
        });
        return Object.assign(ctx, { writes: writes, reads: reads, spHost: spHost, linesHost: linesHost });
    };
    const prov = ctx => (findIn(ctx.root, '.prov')[0] || {}).textContent || '';

    // EACH SHORT LIST SITS WITH ITS SUBJECT: Light curtain at the
    // station, Counted somewhere else with the production counter, each a card
    // whose heading names the setting, so the list draws no name column.
    await pin('Settings says each position setting as its rule and the positions that differ, not one row per position', async () => {
        const ctx = page('#tab=settings');
        await settle();
        const html = ctx.root.innerHTML;
        for (const card of ['Light curtain', 'Counted somewhere else']) {
            if (html.indexOf('data-sect="' + card + '"><div class="pd-sect"><h2>' + card + '</h2>') < 0) throw new Error('Settings draws no ' + card + ' card');
        }
        if (html.indexOf('<div class="exc-name">') >= 0) throw new Error('a card list draws its own name column under the card heading');
        for (const gone of ['pd-posscreen', 'data-act="pos-remove"', 'data-more="pos-', 'data-act="cu-toggle"', 'data-act="pos-add"']) {
            if (html.indexOf(gone) >= 0) throw new Error('the one-row-per-position wall is still drawn: ' + gone);
        }
        // THE RULE, ONCE: no curtain is on and every position counts at the
        // production counter, so neither list has a row.
        const sum = id => (html.match(new RegExp('<div class="exc bare" data-exc="' + id + '">.*?<div class="exc-sum"><span>([^<]*)</span>')) || [])[1];
        if (sum('curtain') !== 'off at all 4 positions') throw new Error('Light curtain says ' + JSON.stringify(sum('curtain')));
        if (sum('counted') !== 'all 4 at the production counter') throw new Error('Counted somewhere else says ' + JSON.stringify(sum('counted')));
        if (html.indexOf('<table class="exc-rows">') >= 0) throw new Error('a list draws a row for a position that does not differ');
        if (html.indexOf('data-act="cu-add"') < 0 || html.indexOf('data-act="ca-add"') < 0) throw new Error('a list has no + Add');
        // A position on no screen is a line of its own under the set pick
        // (Positions and routing).
        const lines = plain(ctx.linesHost.innerHTML);
        if (lines.indexOf('1 position on no screen: PLN_009') < 0) throw new Error('PLN_009 on no screen is not said: ' + lines);
    });

    // THE PROCESS'S POSITIONS ARE THE SET PICK'S POSITIONS BOX: another
    // process's position is greyed with its name (behind "In use by other
    // processes"), every position of this process is ticked whichever screen
    // holds it, a shared loader window is offered with its note, and a group
    // is not one tick: its nodes are positions one at a time.
    await pin('the Positions box greys another process\'s position, ticks its own, offers a loader window, never ticks a group', async () => {
        const ctx = page('#tab=settings');
        await settle();
        const h = ctx.spHost;
        if (sp.active(h) !== 'positions') throw new Error('the set pick opens on ' + sp.active(h));
        if (JSON.stringify(sp.chips(h, 'positions')) !== '["PLN_005","PLN_006BCD","PLN_009BCD","ULN_002","PLN_009"]') {
            throw new Error('the Positions box holds ' + JSON.stringify(sp.chips(h, 'positions')));
        }
        sp.showLater(h);
        // A group's nodes wait under its "show"; ULN_002, on the Unloader
        // screen, is one of them.
        if (pk.row(h, 'ULN_002')) throw new Error('a member of a group is drawn before its show');
        const fold = findIn(h, '[data-fold]').find(b => b.getAttribute('data-fold') === 'Press Unloader');
        if (!fold) throw new Error('the group has no show for its nodes');
        fold.click();
        const state = n => (pk.off(h, n) ? 'off' : pk.on(h, n) ? 'on' : '') + ' ' + JSON.stringify(pk.side(h, n));
        const want = { PLN_001: 'off "on Press 4"', PLN_005: 'on ""', ULN_002: 'on ""', PLN_009: 'on ""' };
        for (const n of Object.keys(want)) {
            if (state(n) !== want[n]) throw new Error(n + ' draws ' + state(n) + '\n      want ' + want[n]);
        }
        const before = JSON.stringify(sp.chips(h, 'positions'));
        pk.pick(h, 'PLN_001');
        if (pk.on(h, 'PLN_001') || JSON.stringify(sp.chips(h, 'positions')) !== before) throw new Error('a click on a held node ticked it: ' + state('PLN_001'));
        if (pk.off(h, 'SMN_001') || pk.side(h, 'SMN_001') !== 'loader window · also on Bin Loader') {
            throw new Error('the loader window is not offered with its note: ' + JSON.stringify(pk.side(h, 'SMN_001')));
        }
        if (!pk.row(h, 'PLN_005PAL') || pk.off(h, 'PLN_005PAL')) throw new Error('PLN_005PAL is not tickable');
        // THE GROUP RULE IS SAID ONCE, above the list, not on every group row;
        // the row is greyed and says what it holds.
        const group = pk.rows(h).find(r => r.getAttribute('data-value') === 'Press Unloader');
        if (group && !pk.off(h, 'Press Unloader')) throw new Error('a group is offered as one tick');
        if (group && pk.side(h, 'Press Unloader') !== 'group · 1 node') {
            throw new Error('the group says ' + JSON.stringify(pk.side(h, 'Press Unloader')));
        }
        const hints = findIn(h, '.setpick-hint').map(x => x.textContent);
        if (JSON.stringify(hints) !== JSON.stringify(['A group is one row: its nodes are positions one at a time. Show a group to pick one.'])) {
            throw new Error('the rule above the list reads ' + JSON.stringify(hints));
        }
        if (findIn(h, '.picker-why').some(x => /positions one at a time/.test(x.textContent))) throw new Error('a group row still repeats the rule');
        // "All" is a view of the list (with Groups only, Free only), not a tick-all.
        if (findIn(h, 'button').some(b => !b.hasAttribute('data-view') && /^(all|none)$/i.test(b.textContent))) throw new Error('the picker offers a tick-all');
    });

    // ONE LIST, ONE HEIGHT A ROW. A node picked in another box is its row,
    // greyed with the box's reason, and that box's name as a tag in its
    // colour.
    await pin('Settings\' set pick is one list: the views, then the prefixes; Groups only lists the groups; a position is tagged in the roles', async () => {
        const ctx = page('#tab=settings');
        await settle();
        const h = ctx.spHost;
        flatSetPick(h, ['Press Unloader'], ['PLN', 'SMN', 'ULN']);
        sp.open(h, 'source');
        const row = pk.row(h, 'PLN_005');
        const tag = row && findIn(row, '.picker-tag')[0];
        if (!tag || tag.textContent !== 'Positions' || tag.getAttribute('data-tone') !== 'positions' || !pk.off(h, 'PLN_005') ||
            pk.side(h, 'PLN_005') !== 'a position of this process — available to every flow on it already') {
            throw new Error('a position under Inbound reads ' + (row ? row.innerHTML : '(no row)'));
        }
    });

    // A BOX CLICK OPENS THE BOX, AND NOTHING ELSE. Settings' set pick sits in
    // #pd-root (here: the host hung in it), so its clicks bubble through the
    // page's onClick, which opens a process from any [data-open].
    //
    // Scar: the box's title carried a [data-open], and the click opened
    // process NaN.
    await pin('a click on a box of Settings\' set pick opens that box and navigates nowhere', async () => {
        const ctx = page('#tab=settings');
        await settle();
        ctx.root.appendChild(ctx.spHost);
        const before = ctx.reads.length;
        sp.open(ctx.spHost, 'destination');
        for (let i = 0; i < 2; i++) await settle();
        if (sp.active(ctx.spHost) !== 'destination') throw new Error('the box did not open: ' + sp.active(ctx.spHost));
        const after = ctx.reads.slice(before);
        if (after.some(u => /NaN/.test(u))) throw new Error('the box click opened process NaN: ' + JSON.stringify(after));
        if (after.length) throw new Error('the box click read ' + JSON.stringify(after));
    });

    // A FRESH SETTINGS IS CLEAN: the set pick starts where the process is, so
    // nothing reads as unsaved before anything is picked.
    await pin('a fresh Settings load is clean: "No unsaved changes", the set pick holding what was read', async () => {
        const ctx = page('#tab=settings');
        await settle();
        if (prov(ctx) !== 'No unsaved changes') throw new Error('a fresh Settings reads ' + JSON.stringify(prov(ctx)));
        if (ctx.spHost.querySelector('.setpick') && findIn(ctx.spHost, '.setpick')[0].hasAttribute('data-dirty')) {
            throw new Error('the set pick is marked dirty on a fresh load');
        }
    });

    // ONE READ PER CHANGED SCREEN: the read before its
    // write, so a position another screen or engineer put there since is kept;
    // what the write leaves comes back in its answer, not in a second read. A
    // position picked in the Positions box goes on the line's first screen.
    await pin('Save sends the first screen\'s list as the server holds it, plus the picks, and reads it once', async () => {
        const answered = ['PLN_005', 'PLN_006BCD', 'PLN_009BCD', 'PLN_005PAL', 'PLN_006PAL'];
        const ctx = page('#tab=settings', { answer: answered });
        await settle();
        pk.pick(ctx.spHost, 'PLN_005PAL');
        pk.pick(ctx.spHost, 'PLN_006PAL');
        if (prov(ctx) !== 'Unsaved changes') throw new Error('a pick in the Positions box did not mark the bar: ' + prov(ctx));
        const reads = () => ctx.reads.filter(u => u === '/api/operator-stations/18/claimed-nodes').length;
        const was = reads();
        findIn(ctx.root, '[data-set="save"]')[0].click();
        for (let i = 0; i < 6; i++) await settle();
        const puts = ctx.writes.filter(w => w.method === 'PUT');
        if (puts.length !== 1 || puts[0].url !== '/api/operator-stations/18/claimed-nodes') throw new Error('Save wrote ' + JSON.stringify(ctx.writes));
        if (JSON.stringify(puts[0].body.nodes) !== JSON.stringify(answered)) throw new Error('Save sent ' + JSON.stringify(puts[0].body.nodes) + '\n      want ' + JSON.stringify(answered));
        if (reads() - was !== 1) throw new Error('the screen was read ' + (reads() - was) + ' times for one save, want 1 (before the write)');
    });

    // A READ THAT FAILS IS NOT AN EMPTY LIST: the save stops before it writes a
    // set-to over a list it could not see.
    await pin('a screen list that cannot be read is not written over', async () => {
        const ctx = page('#tab=settings', { readFails: true });
        await settle();
        pk.pick(ctx.spHost, 'PLN_005PAL');
        findIn(ctx.root, '[data-set="save"]')[0].click();
        for (let i = 0; i < 6; i++) await settle();
        if (ctx.writes.some(w => w.method === 'PUT')) throw new Error('a write was sent: ' + JSON.stringify(ctx.writes));
        const bar = (findIn(ctx.root, '.set-refusal')[0] || {}).textContent || '';
        if (bar.indexOf('positions could not be read, so nothing was changed') < 0) throw new Error('the bar does not say why: ' + JSON.stringify(bar));
    });

    // POSITIONS COME BEFORE THE SCREEN: one on no screen
    // stays on none, and its list is the process's own set-to (PUT
    // …/positions); a position picked new goes on the line's screen, and no
    // screen is written for one taken off none.
    await pin('a position on no screen stays on none; taking it out is the process\'s own set-to, asked about first', async () => {
        const ctx = page('#tab=settings');
        await settle();
        sp.drop(ctx.spHost, 'positions', 'PLN_009');
        await settle();
        if (plain(ctx.linesHost.innerHTML).indexOf('on no screen') >= 0) throw new Error('the lines still say a position is on no screen: ' + plain(ctx.linesHost.innerHTML));
        findIn(ctx.root, '[data-set="save"]')[0].click();
        for (let i = 0; i < 6; i++) await settle();
        const got = ctx.writes.map(w => w.method + ' ' + w.url + ' ' + JSON.stringify(w.body.nodes));
        if (JSON.stringify(got) !== JSON.stringify(['POST /api/processes/1/positions/impact []', 'PUT /api/processes/1/positions []'])) {
            throw new Error('the save wrote ' + JSON.stringify(got));
        }
    });

    // ONE SCREEN, AND POSITIONS ON NONE: "Put them on <screen>" is a draft
    // like any pick, and Save puts them on it (the screen adopts a position
    // on no screen).
    await pin('on a one-screen line, "Put them on" is a draft: Save claims the positions on no screen onto it', async () => {
        const ctx = page('#tab=settings', {
            stations: [{ id: 18, process_id: 1, name: 'Press 6 Operator Screen' }], stationNodes: { 18: ['PLN_005', 'PLN_006BCD'] },
            claimed: { 18: ['PLN_005', 'PLN_006BCD'] },
            live: () => live().filter(n => n.core_node_name !== 'ULN_002'),
        });
        await settle();
        const onto = '<button class="pd-btn quiet" data-act="loose-onto" data-station="18">Put them on Press 6 Operator Screen</button>';
        if (ctx.linesHost.innerHTML.indexOf(onto) < 0) throw new Error('the one-screen line does not offer ' + onto + ': ' + ctx.linesHost.innerHTML);
        click(ctx.root, ctx.doc, { act: 'loose-onto', station: '18' });
        await settle();
        if (ctx.writes.length) throw new Error('"Put them on" wrote before Save: ' + JSON.stringify(ctx.writes));
        if (prov(ctx) !== 'Unsaved changes') throw new Error('"Put them on" did not mark the bar: ' + prov(ctx));
        if (plain(ctx.linesHost.innerHTML).indexOf('The positions on no screen go on Press 6 Operator Screen when this is saved.') < 0) {
            throw new Error('the lines do not say what Save will do: ' + plain(ctx.linesHost.innerHTML));
        }
        findIn(ctx.root, '[data-set="save"]')[0].click();
        for (let i = 0; i < 6; i++) await settle();
        const claim = ctx.writes.find(w => w.method === 'PUT' && w.url === '/api/operator-stations/18/claimed-nodes');
        if (!claim || JSON.stringify(claim.body.nodes) !== '["PLN_005","PLN_006BCD","PLN_009"]') throw new Error('Save wrote ' + JSON.stringify(ctx.writes));
        if (ctx.writes.some(w => /\/impact$/.test(w.url))) throw new Error('a move onto the screen was asked about as a removal: ' + JSON.stringify(ctx.writes));
    });

    // THE SET PICK SAVES BOTH: a position and a routing name moved in one
    // visit are the screen's write and the routing set's one write, on the
    // one Save.
    await pin('one Save writes the Positions box to its screen and the role boxes as one routing PUT', async () => {
        const ctx = page('#tab=settings');
        await settle();
        pk.pick(ctx.spHost, 'PLN_005PAL');
        sp.open(ctx.spHost, 'destination');
        pk.pick(ctx.spHost, 'PLN_006PAL');
        findIn(ctx.root, '[data-set="save"]')[0].click();
        for (let i = 0; i < 6; i++) await settle();
        const puts = ctx.writes.filter(w => w.method === 'PUT').map(w => w.url);
        if (JSON.stringify(puts) !== '["/api/operator-stations/18/claimed-nodes","/api/processes/1/routing-nodes"]') {
            throw new Error('Save wrote ' + JSON.stringify(ctx.writes));
        }
        const rt = ctx.writes.find(w => /routing-nodes$/.test(w.url)).body;
        if (JSON.stringify(rt.nodes.filter(r => r.role === 'destination')) !== '[{"core_node_name":"DN_001","role":"destination"},{"core_node_name":"PLN_006PAL","role":"destination"}]') {
            throw new Error('the routing write is not the boxes in order: ' + JSON.stringify(rt));
        }
        if (prov(ctx) !== 'No unsaved changes') throw new Error('the bar after Save reads ' + JSON.stringify(prov(ctx)));
    });

    // A SET THAT COULD NOT BE READ IS NOT AN EMPTY SET: its three role boxes
    // say so and do not open, and Save leaves the routing set alone while the
    // positions still save.
    await pin('a routing set that could not be read closes the role boxes, Save leaves it alone, and no dot asks for its names', async () => {
        const ctx = page('#tab=settings', { routingFails: true });
        await settle();
        const closed = ['source', 'staging', 'destination'].map(k => sp.box(ctx.spHost, k).classList.contains('is-closed'));
        if (JSON.stringify(closed) !== '[true,true,true]') throw new Error('the role boxes open over an unread set: ' + JSON.stringify(closed));
        sp.open(ctx.spHost, 'source');
        if (sp.active(ctx.spHost) !== 'positions') throw new Error('a closed box opened');
        pk.pick(ctx.spHost, 'PLN_005PAL');
        findIn(ctx.root, '[data-set="save"]')[0].click();
        for (let i = 0; i < 6; i++) await settle();
        if (ctx.writes.some(w => /routing-nodes/.test(w.url))) throw new Error('Save wrote over a routing set it could not read: ' + JSON.stringify(ctx.writes));
        if (!ctx.writes.some(w => w.url === '/api/operator-stations/18/claimed-nodes')) throw new Error('the positions did not save: ' + JSON.stringify(ctx.writes));
        // Nor does the section list ask for names in a set it could not read
        // (read off a full redraw: this harness's root answers no
        // querySelector, so settingsSetMoved's in-place swap is not followed).
        pk.pick(ctx.spHost, 'PLN_006PAL');
        click(ctx.root, ctx.doc, { act: 'st-toggle', st: 'flow_composer_enabled' });
        await settle();
        const dot = (ctx.root.innerHTML.match(/data-to="Positions and routing" title="([^"]*)"/) || [])[1] || '';
        if (/Inbound|Outbound/.test(dot)) throw new Error('the section dot asks for names in a routing set that could not be read: ' + JSON.stringify(dot));
    });

    // "+ ADD A SCREEN" IS A LINE WITH NO SCREEN'S, AND IT TAKES THE
    // POSITIONS: the sheet says which, the screen is made
    // and claims them, and the Positions box starts from what it now holds,
    // so the bar does not call the screen's own positions unsaved.
    await pin('"+ Add a screen" on a line with no screen takes its positions, and the bar is clean after', async () => {
        const loose = () => live().map(n => (n.process_id === 1 ? Object.assign({}, n, { operator_station_id: null, station_name: '' }) : n));
        let made = false;
        const after = [{ id: 40, process_id: 1, name: 'Press 6' }];
        const ctx = page('#tab=settings', {
            stations: [], stationNodes: {}, live: () => (made ? live().map(n => (n.process_id === 1 ? Object.assign({}, n, { operator_station_id: 40 }) : n)) : loose()),
            stationsRead: () => (made ? after : []),
            claimed: { 40: ['PLN_005', 'PLN_006BCD', 'ULN_002', 'PLN_009'] },
        });
        await settle();
        if (plain(ctx.linesHost.innerHTML).indexOf('4 positions on no screen: PLN_005, ULN_002, PLN_006BCD, PLN_009') < 0) {
            throw new Error('setup: the positions are not on none: ' + plain(ctx.linesHost.innerHTML));
        }
        if (ctx.linesHost.innerHTML.indexOf('data-act="screen-add">+ Add a screen</button>') < 0) throw new Error('a line with no screen offers no "+ Add a screen"');
        if (ctx.linesHost.innerHTML.indexOf('data-act="loose-onto"') >= 0) throw new Error('a line with no screen offers "Put them on"');
        click(ctx.root, ctx.doc, { act: 'screen-add' });
        await settle();
        const sheet = ctx.sheet();
        if (!sheet.open) throw new Error('setup: the screen sheet did not open');
        if (sheet.el.innerHTML.indexOf('It takes the 4 positions on no screen: PLN_005, ULN_002, PLN_006BCD, PLN_009.') < 0) {
            throw new Error('the sheet does not say what it takes: ' + plain(sheet.el.innerHTML));
        }
        const name = makeElement(''), note = makeElement('');
        name.value = 'Press 6';
        note.value = '';
        ctx.scrim._sheetFields = { name: name, note: note };
        made = true;
        sheet.ok();
        for (let i = 0; i < 4; i++) await settle();
        const got = ctx.writes.map(w => w.method + ' ' + w.url);
        if (JSON.stringify(got) !== '["POST /api/operator-stations","PUT /api/operator-stations/40/claimed-nodes"]') throw new Error('the sheet wrote ' + JSON.stringify(ctx.writes));
        if (JSON.stringify(ctx.writes[1].body.nodes) !== '["PLN_005","ULN_002","PLN_006BCD","PLN_009"]') throw new Error('the screen claimed ' + JSON.stringify(ctx.writes[1].body));
        if (ctx.sheet().open) throw new Error('the sheet stayed open');
        if (prov(ctx) !== 'No unsaved changes') throw new Error('the bar after "+ Add a screen" reads ' + JSON.stringify(prov(ctx)));
        const rows = ctx.linesHost.innerHTML;
        if (rows.indexOf('<b>Press 6</b>') < 0 || rows.indexOf('<small>4 positions · ') < 0) throw new Error('the row does not say the screen holds them: ' + plain(rows));
    });

    // A LOADER'S OR UNLOADER'S PAGE: Core runs its board,
    // so it is Line, its screens and a pointer to Core: no Setup, no Styles,
    // no flow picture. Its screens keep their own rows (no set pick).
    await pin('a process whose boards Core runs opens on Settings: Line, its screens, a pointer to Core', async () => {
        const ctx = page('', { process: { core_boards: true } });
        await settle();
        const html = ctx.root.innerHTML;
        if (/data-tab="(setup|flows)"/.test(html)) throw new Error('a loader\'s process draws Setup or Styles: ' + (html.match(/<div class="pd-tabs">.*?<\/div>/) || [''])[0]);
        const heads = (html.match(/<h2>[^<]*<\/h2>/g) || []).map(x => x.slice(4, -5));
        if (JSON.stringify(heads) !== '["Line","Screens and positions","Loader board","Danger"]') throw new Error('its sections read ' + JSON.stringify(heads));
        if (html.indexOf('Core runs this board') < 0) throw new Error('no pointer to Core');
        if (/os-flow-picture/.test(html)) throw new Error('a flow picture is drawn');
        if (html.indexOf('id="sp-st"') >= 0 || findIn(ctx.spHost, '.setpick').length) throw new Error('a loader\'s Settings draws the set pick');
        if (html.indexOf('data-act="setup-show"') >= 0 || html.indexOf('data-act="setup-skip"') >= 0) throw new Error('a loader\'s process offers Setup');
    });

    // ONE SCREEN, ONE ROW: a line and a loader both draw a screen with
    // screenField, its name with Rename and Open the screen as buttons beside
    // it.
    //
    // Scar: a line drew its screen as a sentence under the pick and a loader
    // as a row, each with Edit and Open as dim text nobody found.
    await pin('a screen is drawn the same on a line and on a loader: its name, Rename and Open the screen', async () => {
        const head = html => {
            const at = html.indexOf('data-act="screen-edit" data-station="18"');
            if (at < 0) throw new Error('no Rename for screen 18: ' + plain(html).slice(0, 400));
            const start = html.lastIndexOf('<div class="pd-sfld pd-scrrow pd-screen">', at);
            const end = html.indexOf('</span></div>', at);
            if (start < 0 || end < 0) throw new Error('screen 18 is not a screen row: ' + html.slice(Math.max(0, at - 300), at + 200));
            return html.slice(start, end);
        };
        const line = page('#tab=settings');
        await settle();
        const onLine = head(line.linesHost.innerHTML);
        const loader = page('#tab=settings', { process: { core_boards: true } });
        await settle();
        const onLoader = head(loader.root.innerHTML);
        if (onLine !== onLoader) throw new Error('a line draws its screen as\n' + onLine + '\nand a loader as\n' + onLoader);
        for (const want of ['<label>Operator screen<small>' + claimed[18].length + ' positions · ', '<b>Press 6 Operator Screen</b>',
            '<button class="pd-btn" data-act="screen-edit" data-station="18">Rename</button>',
            '<a class="pd-btn" href="/operator/station/18">Open the screen</a>']) {
            if (onLine.indexOf(want) < 0) throw new Error('the screen row does not draw ' + want + ': ' + onLine);
        }
        if (/pd-dimlink/.test(onLine)) throw new Error('the screen\'s actions are dim text again: ' + onLine);
    });

    // THE SCREEN IS ABOVE THE PICK: the pick lists every node in the plant,
    // so a row drawn under it is off the page on any real line.
    await pin('a line\'s screen is drawn above the pick', async () => {
        const ctx = page('#tab=settings');
        await settle();
        const html = ctx.root.innerHTML;
        const rows = html.indexOf('id="pd-scrlines"');
        const pick = html.indexOf('id="sp-st"');
        if (rows < 0 || pick < 0) throw new Error('Positions and routing draws no ' + (rows < 0 ? 'screen rows' : 'pick') + ': ' + plain(html).slice(0, 400));
        if (rows > pick) throw new Error('the screen rows are under the pick again');
    });

    // ON A CORE LOADER'S PAGE, "ON NO SCREEN" IS TEXT. A position
    // picked there that no loader holds would turn the process back into a
    // line and its page into the full one, so there is no pick. What is on no
    // screen can still go on one: "Put them on <screen>" moves it in the
    // draft, and Save writes the screen first and the empty list after.
    await pin('a Core loader\'s positions on no screen are text, and Put them on <screen> puts them there on Save', async () => {
        const ctx = page('#tab=settings', { process: { core_boards: true } });
        await settle();
        const row = () => {
            const h = ctx.root.innerHTML;
            const at = h.indexOf('<label>On no screen');
            if (at < 0) throw new Error('no "On no screen" row: ' + plain(h).slice(0, 400));
            const start = h.lastIndexOf('<div class="pd-sfld pd-scrrow">', at);
            return h.slice(start, h.indexOf('<div class="pd-sfld', at + 10) > 0 ? h.indexOf('<div class="pd-sfld', at + 10) : h.length);
        };
        const r = row();
        if (/data-npkbox=|class="picker-q"/.test(r)) throw new Error('the row draws a pick: ' + r);
        if (r.indexOf('<span class="picker-chip">PLN_009</span>') < 0) throw new Error('PLN_009 is not drawn as text: ' + r);
        for (const [id, name] of [[18, 'Press 6 Operator Screen'], [25, 'Unloader']]) {
            if (r.indexOf('data-act="core-onto" data-station="' + id + '">Put them on ' + name + '</button>') < 0) throw new Error('no "Put them on ' + name + '": ' + r);
        }
        click(ctx.root, ctx.doc, { act: 'core-onto', station: '18' });
        await settle();
        if (plain(row()).indexOf('PLN_009 goes on Press 6 Operator Screen when this is saved') < 0) throw new Error('the row does not say where it goes: ' + plain(row()));
        if (prov(ctx) !== 'Unsaved changes') throw new Error('the bar reads ' + JSON.stringify(prov(ctx)));
        findIn(ctx.root, '[data-set="save"]')[0].click();
        for (let i = 0; i < 6; i++) await settle();
        const got = ctx.writes.map(w => w.method + ' ' + w.url);
        if (JSON.stringify(got) !== '["PUT /api/operator-stations/18/claimed-nodes","PUT /api/processes/1/positions"]') throw new Error('Save wrote ' + JSON.stringify(ctx.writes));
        if (ctx.writes[0].body.nodes.indexOf('PLN_009') < 0) throw new Error('the screen did not take PLN_009: ' + JSON.stringify(ctx.writes[0].body));
        if (ctx.writes[1].body.nodes.length) throw new Error('PLN_009 stayed on no screen: ' + JSON.stringify(ctx.writes[1].body));
    });

    // WHAT CORE CHANGED ON THE LOADER, ONE LINE EACH: a window Core added has
    // no tile until a screen takes it, and one Core removed is still a
    // position. "Put it on <screen>" and "Take it off <screen>" are drafts; the
    // one Save writes the server's list, less what comes off, plus what goes
    // on, then reads the process rows again. No pick.
    await pin('a Core loader\'s page says Core added and Core removed, one line each, and one Save puts it on or takes it off the screen', async () => {
        const ctx = page('#tab=settings', { process: { core_boards: true, core_added: ['ULN_007'], core_removed: ['PLN_006BCD'] } });
        await settle();
        const row = what => {
            const h = ctx.root.innerHTML;
            const at = h.indexOf('<label>' + what + '<small>');
            if (at < 0) throw new Error('no "' + what + '" line: ' + plain(h).slice(0, 600));
            const start = h.lastIndexOf('<div class="pd-sfld pd-scrrow">', at);
            const next = h.indexOf('<div class="pd-sfld', at + 10);
            return h.slice(start, next > 0 ? next : h.length);
        };
        const add = row('Core added ULN_007');
        for (const [id, name] of [[18, 'Press 6 Operator Screen'], [25, 'Unloader']]) {
            if (add.indexOf('data-act="core-add" data-node="ULN_007" data-station="' + id + '">Put it on ' + name + '</button>') < 0) throw new Error('no "Put it on ' + name + '": ' + add);
        }
        const off = row('Core removed PLN_006BCD');
        if (off.indexOf('data-act="core-off" data-node="PLN_006BCD">Take it off Press 6 Operator Screen</button>') < 0) throw new Error('no "Take it off": ' + off);
        if (/data-npkbox=|class="picker-q"/.test(ctx.root.innerHTML)) throw new Error('the lean page draws a pick');
        click(ctx.root, ctx.doc, { act: 'core-add', node: 'ULN_007', station: '18' });
        await settle();
        click(ctx.root, ctx.doc, { act: 'core-off', node: 'PLN_006BCD' });
        await settle();
        if (plain(row('Core added ULN_007')).indexOf('ULN_007 goes on Press 6 Operator Screen when this is saved.') < 0) throw new Error('the add does not say where it goes: ' + plain(row('Core added ULN_007')));
        if (plain(row('Core removed PLN_006BCD')).indexOf('PLN_006BCD comes off Press 6 Operator Screen when this is saved.') < 0) throw new Error('the removal does not say it comes off: ' + plain(row('Core removed PLN_006BCD')));
        if (ctx.writes.length) throw new Error('a line wrote before Save: ' + JSON.stringify(ctx.writes));
        if (prov(ctx) !== 'Unsaved changes') throw new Error('the bar reads ' + JSON.stringify(prov(ctx)));
        const before = ctx.reads.length;
        findIn(ctx.root, '[data-set="save"]')[0].click();
        for (let i = 0; i < 6; i++) await settle();
        const got = ctx.writes.map(w => w.method + ' ' + w.url);
        if (JSON.stringify(got) !== '["POST /api/operator-stations/18/claimed-nodes/impact","PUT /api/operator-stations/18/claimed-nodes"]') throw new Error('Save wrote ' + JSON.stringify(got));
        if (JSON.stringify(ctx.writes[1].body.nodes) !== '["PLN_005","PLN_009BCD","ULN_007"]') throw new Error('the screen was sent ' + JSON.stringify(ctx.writes[1].body));
        if (ctx.reads.slice(before).indexOf('/api/processes') < 0) throw new Error('the process rows were not read again: ' + JSON.stringify(ctx.reads.slice(before)));
    });

    // WHICH EDGE CORE NAMES, ONE LINE PER LOADER. The Edge takes
    // Core's windows itself, so the lines left are the case each loader is in
    // and what could not be taken: a window a running order keeps has no
    // button, and says it comes off by itself when the order ends.
    await pin('a Core loader\'s page says which Edge Core names for each loader, and a window an order keeps has no button', async () => {
        const ctx = page('#tab=settings', { process: { core_boards: true, core_removed: ['PLN_006BCD'], core_kept: ['PLN_006BCD'],
            core_loaders: [
                { key: 'loader:1', name: 'Bin Loader', case: 'here' },
                { key: 'loader:2', name: 'Unloader', case: 'elsewhere', edge: 'EDGE 2' },
                { key: 'loader:3', name: 'Empty Loader', case: 'none' },
                { key: 'loader:4', name: 'Odd Loader', case: 'here', note: 'a process named "Odd Loader" is already here' },
            ] } });
        await settle();
        const text = plain(ctx.root.innerHTML);
        for (const want of [
            "Bin LoaderCore's pick: this Edge",
            'Core moved Unloader to EDGE 2this Edge takes nothing of it; the screen stays',
            'Empty LoaderNo Edge picked: set on Core, under Loaders',
            'Not taken: a process named &quot;Odd Loader&quot; is already here.',
            'Core removed PLN_006BCDan order is still running there',
            'PLN_006BCD comes off Press 6 Operator Screen by itself when its order ends.',
        ]) {
            if (text.indexOf(want) < 0) throw new Error('no "' + want + '": ' + text.slice(0, 900));
        }
        if (/data-act="core-off"/.test(ctx.root.innerHTML)) throw new Error('a window an order keeps offers Take it off');
    });

    // ONE DOOR TAKES A POSITION OFF THE LINE: the Positions box. Save asks
    // what still names the position first, and Save again takes it off. THE
    // WRITE IS THE SERVER'S LIST: PLN_009BCD, which the page was not loaded
    // with, is not dropped by it.
    await pin('taking a position out of the Positions box asks what still names it, and Save again takes it off', async () => {
        const says = 'PLN_005 is named by recipe Two up. Save again to remove it anyway.';
        const ctx = page('#tab=settings', { warning: says });
        await settle();
        sp.drop(ctx.spHost, 'positions', 'PLN_005');
        await settle();
        const save = findIn(ctx.root, '[data-set="save"]')[0];
        save.click();
        for (let i = 0; i < 4; i++) await settle();
        const ask = ctx.writes.find(w => /\/impact$/.test(w.url));
        if (!ask || JSON.stringify(ask.body.nodes) !== '["PLN_006BCD","PLN_009BCD"]') throw new Error('the impact ask was ' + JSON.stringify(ctx.writes));
        if (ctx.writes.some(w => w.method === 'PUT')) throw new Error('the save wrote before the warning was seen');
        const bar = (findIn(ctx.root, '.set-refusal')[0] || {}).textContent || '';
        if (bar !== 'Not saved. ' + says) throw new Error('the bar does not carry the warning, once: ' + JSON.stringify(bar));
        save.click();
        for (let i = 0; i < 6; i++) await settle();
        const put = ctx.writes.find(w => w.method === 'PUT');
        if (!put || JSON.stringify(put.body.nodes) !== '["PLN_006BCD","PLN_009BCD"]') throw new Error('Save again sent ' + JSON.stringify(put));
    });
}

mainAsync().catch(e => {
    console.error('FAIL (harness): ' + (e && e.message));
    nodeProcess.exit(1);
});
