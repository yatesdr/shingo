// cold-start.js — the Processes page's cold start (brief U2), pinned on
// pins.js's drivers and plant: the Setup tab at each of its states, the tabs
// and where #tab= lands, the rail and New style with and without a recipe,
// Add a position's two menus, and the U2 bugs, each as "ok <what holds>" or
// "BUG <what holds>: <what happened>" (the golden holds only ok lines; the
// red run at the base is saved in the unit's report folder).
//
// No mode is spelled here (the swap-mode-literal rule reads this file): a
// mode is found by what the model says about it — the one whose inbound
// staging is required, say.

'use strict';

let T = null;
const L = [];

const clone = x => JSON.parse(JSON.stringify(x));

// A composer read for Press A with some of it taken away, answered in place
// of the fixture's own; page overrides the page data (the process row, the
// screens), and the screens' re-read answers the same screens, so a screen
// never opened on the page is never opened on the server either.
function pressA(edit, pageEdit) {
    const composer = clone(T.FX.composer);
    if (edit) edit(composer);
    const page = clone(T.FX.page);
    if (pageEdit) pageEdit(page);
    return {
        page: page,
        extra: (method, url) => {
            const u = url.split('?')[0];
            if (method === 'GET' && /^\/api\/processes\/1\/composer$/.test(u)) return { body: clone(composer) };
            if (method === 'GET' && u === '/api/operator-stations') return { body: clone(page.stations) };
            return undefined;
        },
    };
}

// The 1-Robot Swap, found by its word: the mode whose two stagings a new row
// takes from the routing set, both or neither (brief M answer 2). Its
// stagings were required until a 1-Robot Swap could save with No staging,
// and this found it by that.
function stagingMode(page) {
    const labels = page.pd('M')().modeLabels();
    const m = Object.keys(labels).find(k => labels[k].replace('‑', '-') === '1-Robot Swap');
    if (!m) throw new Error('no mode reads "1-Robot Swap"');
    return m;
}

// + Add a position, then `node` and `mode` from the menus it opens, in
// whichever order the page asks.
function addPosition(page, node, mode) {
    page.click('root', { act: 'add-position' });
    for (let i = 0; i < 2; i++) {
        const pop = page.byId('pd-pop');
        if (pop && pop.querySelectorAll('.picker-row').length && !page.rows('pd-pop', 'data-freemode').length) T.pickerRow(page, 'pd-pop', node);
        else if (page.rows('pd-pop', 'data-freemode').length) T.pickRow(page, 'pd-pop', 'data-freemode', mode);
    }
}

async function newRecipe(o) {
    const page = await T.openPage(o);
    page.click('root', { act: 'new-recipe' });
    await page.settle();
    return page;
}

const NO_STAGING = c => { c.routing = c.routing.filter(r => r.role !== 'staging'); };
// ...and no back position either: a press that parks on its own back slot has
// staging without a routing row, so only with neither is the list empty.
const NO_STAGING_NO_BACKS = c => {
    NO_STAGING(c);
    c.cell.positions = c.cell.positions.filter(p => p.kind !== 'back');
};
const barText = page => T.text((page.byId('pd-bar') || {}).innerHTML || '');
const check = (holds, ok, detail) => L.push(ok ? 'ok   ' + holds : 'BUG  ' + holds + ': ' + detail);

// ── the U2 bugs ──────────────────────────────────────────────────────────────

// F7: staging is defaulted from the routing set, as source and destination
// are: a 1-Robot Swap's two, its usual shape, now that neither is required
// (brief M answer 2).
async function bugStagingDefault() {
    L.push('', '## F7: + Add a position on a recipe draft, a 1-Robot Swap: its stagings from the routing set');
    const page = await newRecipe();
    const mode = stagingMode(page, 'POS_A11');
    addPosition(page, 'POS_A11', mode);
    await page.settle();
    const c = page.S.model.cells.POS_A11 || {};
    check('the row is added with the mode picked', c.on && c.mode === mode, 'on=' + c.on + ' mode=' + c.mode);
    check('its inbound source and destination come from the routing set', c.source === 'GRP_A' && c.dest === 'DST_1',
        'source=' + c.source + ' dest=' + c.dest);
    check('its inbound staging comes from the routing set too (STG_1, the first staging row)', c.staging === 'STG_1',
        'staging=' + JSON.stringify(c.staging || ''));
    check('and its outbound staging from the next one (STG_2)', c.parkOld === 'STG_2',
        'outbound staging=' + JSON.stringify(c.parkOld || ''));
}

// F5, F33: the recipe draft's bar.
async function bugDraftBar() {
    L.push('', '## F5/F33: the recipe draft\'s bar, on a routing set with no staging row');
    const page = await newRecipe(pressA(NO_STAGING));
    const prov0 = (/class="prov[^"]*">([^<]*)</.exec((page.byId('pd-bar') || {}).innerHTML || '') || [])[1];
    check('an untouched draft says "No unsaved changes"', prov0 === 'No unsaved changes', 'prov=' + JSON.stringify(prov0));
    const mode = stagingMode(page, 'POS_A11');
    addPosition(page, 'POS_A11', mode);
    await page.settle();
    // With no staging row a 1-Robot Swap is added with neither staging, No
    // staging, a way to run (brief M answer 2); one staging picked (a back,
    // which the staging pick offers) leaves the other to fix, both or neither.
    const c0 = page.pd('M')().rowColumns(page.S.model, 'POS_A11', 'staging');
    check('with no staging row, the 1-Robot Swap is added at No staging: neither staging, nothing to fix',
        c0.every(c => !c.value && !c.required) && barText(page).indexOf('to fix') < 0, 'bar=' + JSON.stringify(barText(page)));
    T.pickChip(page, 'POS_A11', 'col:staging:staging', 'POS_B3');
    await page.settle();
    L.push('#    inbound staging picked as POS_B3, a back');
    const bar = barText(page);
    // Every required staging cell of the mode, left empty, is one to fix: a
    // 1-Robot Swap's blank beside a set one (pairRefusal).
    const need = page.pd('M')().rowColumns(page.S.model, 'POS_A11', 'staging').filter(c => c.required && !c.value).length;
    check('the required cells left empty (' + need + ') are "' + need + ' to fix" on the bar', need > 0 && bar.indexOf(need + ' to fix') === 0,
        'bar=' + JSON.stringify(bar));
    check('the bar never says "Preview OK" over a recipe draft', !/Preview OK/.test(bar), 'bar=' + JSON.stringify(bar));
    const save = /<button class="pd-btn primary" data-act="shape-save"( disabled)?/.exec(page.root.innerHTML) || [];
    const shapeSave = page.root.querySelector('[data-act="shape-save"]');
    check('Save recipe… is disabled while it is', !!(shapeSave && shapeSave.disabled) || !!save[1],
        'Save recipe… enabled');
    check('and the bar says "Unsaved changes" now', /Unsaved changes/.test(bar), 'bar=' + JSON.stringify(bar));
}

// F4: Back on a dirty recipe draft asks first.
async function bugDraftBack() {
    L.push('', '## F4: Back on a recipe draft');
    {
        const page = await newRecipe();
        page.click('root', { act: 'shape-cancel' });
        await page.settle();
        check('an untouched draft leaves without asking', !page.dialog() && !page.S.shapeDraft,
            'dialog=' + !!page.dialog() + ' draft=' + !!page.S.shapeDraft);
    }
    const page = await newRecipe();
    addPosition(page, 'POS_A11', stagingMode(page, 'POS_A11'));
    await page.settle();
    page.click('root', { act: 'shape-cancel' });
    await page.settle();
    const d = page.dialog();
    check('a changed draft asks before it is discarded', !!d && !!page.S.shapeDraft,
        'dialog=' + (d ? JSON.stringify(d.text) : 'none') + ', draft ' + (page.S.shapeDraft ? 'kept' : 'discarded'));
    if (!d) return;
    L.push('#    asked: ' + JSON.stringify(d.text) + ' [' + d.buttons.join(' · ') + ']');
    d.press(d.buttons.find(b => /keep/i.test(b)) || d.buttons[0]);
    await page.settle();
    check('Keep editing keeps the draft and its row', !!page.S.shapeDraft && !!(page.S.model.cells.POS_A11 || {}).on,
        'draft=' + !!page.S.shapeDraft);
    page.click('root', { act: 'shape-cancel' });
    await page.settle();
    const d2 = page.dialog();
    if (d2) d2.press(d2.buttons.find(b => /discard/i.test(b)) || d2.buttons[d2.buttons.length - 1]);
    await page.settle();
    check('Discard leaves the draft', !page.S.shapeDraft, 'draft kept');
}

// F4: every other way out of a changed recipe draft asks Back's question:
// a tab, the address bar's #tab=, the rail's + New style. Keep editing keeps
// the draft where it was; Discard lands where the click went. A write from the
// rail's ⋯ (a rename) is not a way out: the draft stays.
const LEAVES = [
    ['the Settings tab', page => page.click('root', { tab: 'settings' }),
        page => page.S.tab === 'settings' && /class="pd-sheet/.test(page.root.innerHTML)],
    ['#tab=settings typed in the address bar', page => { page.ctx.location.hash = '#tab=settings'; page.fireWindow('hashchange'); },
        page => page.S.tab === 'settings'],
    ['the rail\'s + New style', page => page.click('root', { act: 'new-style' }),
        page => page.sheetOpen() && /New style/.test(page.scrim.querySelector('.layer-head').textContent)],
];
async function changedDraft() {
    const page = await newRecipe();
    addPosition(page, 'POS_A11', stagingMode(page, 'POS_A11'));
    await page.settle();
    return page;
}
async function bugDraftLeave() {
    for (const [how, leave, landed] of LEAVES) {
        L.push('', '## F4: ' + how + ' out of a recipe draft');
        {
            const page = await newRecipe();
            leave(page);
            await page.settle();
            check('an untouched draft leaves without asking, and lands there', !page.dialog() && !page.S.shapeDraft && landed(page),
                'dialog=' + !!page.dialog() + ' draft=' + !!page.S.shapeDraft + ' tab=' + page.S.tab);
        }
        const page = await changedDraft();
        const states = page.replaceStates.length;
        leave(page);
        await page.settle();
        const d = page.dialog();
        check('a changed draft asks first, the draft still on screen', !!d && !!page.S.shapeDraft && page.S.tab === 'flows',
            'dialog=' + (d ? JSON.stringify(d.text) : 'none') + ', draft ' + (page.S.shapeDraft ? 'kept' : 'discarded') +
            ', tab ' + page.S.tab);
        if (!d) continue;
        check('the question is Back\'s', d.text === 'Discard the changes?' && d.buttons.join(' · ') === 'Keep editing · Discard',
            JSON.stringify(d.text) + ' [' + d.buttons.join(' · ') + ']');
        d.press('Keep editing');
        await page.settle();
        check('Keep editing keeps the draft and its row, on Styles', !!page.S.shapeDraft && !!(page.S.model.cells.POS_A11 || {}).on &&
            page.S.tab === 'flows' && !page.sheetOpen(), 'draft=' + !!page.S.shapeDraft + ' tab=' + page.S.tab);
        const url = page.replaceStates[page.replaceStates.length - 1] || '';
        check('and the address bar says Styles', page.replaceStates.length === states || !/#tab=/.test(url),
            'url=' + JSON.stringify(url));
        leave(page);
        await page.settle();
        const d2 = page.dialog();
        if (d2) d2.press('Discard');
        await page.settle();
        check('Discard leaves the draft and lands there', !page.S.shapeDraft && landed(page),
            'draft=' + !!page.S.shapeDraft + ' tab=' + page.S.tab);
    }
    L.push('', '## F4: a rename from the rail\'s ⋯ on a changed recipe draft');
    const page = await changedDraft();
    page.click('root', { act: 'style-rename', style: '2' });
    await page.settle();
    page.type('name', 'Style B2');
    await T.sheetOK(page);
    check('the rename lands and the draft stays, its row with it', !page.sheetOpen() && !!page.S.shapeDraft &&
        !!(page.S.model.cells.POS_A11 || {}).on && page.S.tab === 'flows',
        'sheet ' + (page.sheetOpen() ? 'open' : 'closed') + ', draft ' + (page.S.shapeDraft ? 'kept' : 'discarded'));
}

// F3: a required cell with nothing to offer is not a dead end; nor is a
// 1-Robot Swap's staging, Used since it may save with No staging (brief M
// answer 2): its usual shape is still offered, beside No staging.
async function bugDeadEnd() {
    L.push('', '## F3: a 1-Robot Swap\'s inbound staging chip, with no staging row and no back position');
    const page = await newRecipe(pressA(NO_STAGING_NO_BACKS));
    addPosition(page, 'POS_A11', stagingMode(page, 'POS_A11'));
    await page.settle();
    page.click('root', { act: 'pick', node: 'POS_A11', kind: 'col:staging:staging' });
    await page.settle();
    const pop = page.byId('pd-pop');
    const words = T.text((pop || {}).innerHTML || '');
    L.push('#    the popover: ' + JSON.stringify(words.slice(0, 160)));
    // The block is the node adapter's picker: a node it may take is a row
    // that is not greyed (is-off).
    const use = pop ? pop.querySelectorAll('.picker-row').filter(r => !r.classList.contains('is-off')) : [];
    check('the popover offers places from the plant to add and use', use.length > 0, 'nothing to pick');
    if (!use.length) return;
    const from = page.mark();
    const row = use.find(r => r.getAttribute('data-value') === 'STG_9') || use[0];
    const name = row.getAttribute('data-value');
    row.click();
    await page.settle();
    const calls = page.since(from);
    L.push('#    picked ' + name + ': ' + calls.map(c => c.method + ' ' + c.url + (c.body ? ' ' + JSON.stringify(c.body) : '')).join(' · '));
    check('Add and use is one request: the routing set gains it for staging',
        calls.length === 1 && calls[0].method === 'POST' && /\/routing-nodes$/.test(calls[0].url) &&
        calls[0].body && calls[0].body.role === 'staging' && calls[0].body.core_node_name === name,
        calls.length + ' requests');
    check('and the row uses it', (page.S.model.cells.POS_A11 || {}).staging === name,
        'staging=' + JSON.stringify((page.S.model.cells.POS_A11 || {}).staging || ''));
}

// F3's slot: a name the page's node list does not carry is offered to add and
// use (Core may have sent it since the page read its list); the Edge checks
// it on the write, and its refusal is said in the popover, which stays.
async function bugDeadEndSlot() {
    L.push('', '## F3: Add and use, a name the node list does not carry');
    const refusal = 'core has no node "STG_NEW"';
    const o = pressA(NO_STAGING_NO_BACKS);
    o.answer = (m, u) => (m === 'POST' && /\/routing-nodes$/.test(u) ? { status: 400, body: { error: refusal } } : undefined);
    const page = await newRecipe(o);
    addPosition(page, 'POS_A11', stagingMode(page, 'POS_A11'));
    await page.settle();
    page.click('root', { act: 'pick', node: 'POS_A11', kind: 'col:staging:staging' });
    await page.settle();
    const pop = page.byId('pd-pop');
    const q = pop ? pop.querySelector('.picker-q') : null;
    check('the block has a search box', !!q, 'none');
    if (!q) return;
    q.value = 'STG_NEW';
    page.fire(q, 'input');
    const slot = pop.querySelector('.picker-add');
    L.push('#    the slot: ' + JSON.stringify(slot ? slot.textContent : ''));
    check('a name with no row offers to add and use it', !!slot, 'no slot');
    if (!slot) return;
    const from = page.mark();
    slot.click();
    await page.settle();
    const calls = page.since(from);
    L.push('#    pressed: ' + calls.map(c => c.method + ' ' + c.url + (c.body ? ' ' + JSON.stringify(c.body) : '')).join(' · '));
    check('the press is the routing set\'s one upsert', calls.length === 1 && calls[0].method === 'POST' &&
        calls[0].body && calls[0].body.core_node_name === 'STG_NEW' && calls[0].body.role === 'staging', calls.length + ' requests');
    const warn = page.byId('pd-pop') ? page.byId('pd-pop').querySelector('.pd-warn') : null;
    check('the refusal is said in the popover, which stays', !!warn && !warn.hidden && warn.textContent.indexOf(refusal) >= 0,
        warn ? JSON.stringify(warn.textContent) : 'no line');
    check('and the row is as it was', !(page.S.model.cells.POS_A11 || {}).staging,
        'staging=' + JSON.stringify((page.S.model.cells.POS_A11 || {}).staging || ''));
}

// F36: HMI setup with no recipe says so, and offers New recipe there.
async function bugHmiNoRecipe() {
    L.push('', '## F36: Settings › HMI setup on a process with no recipe');
    const o = pressA(c => { c.presets = []; });
    const presetsView = { presets: [], candidates: [{
        shape_key: 'k1', suggested_name: 'Found shape', mode: '', where: 'POS_A1 / POS_A3',
        shape: clone(T.FX.server.presetsView.presets[0].shape), members: [1, 2], member_names: ['Style A', 'Style B'],
    }] };
    const extra = o.extra;
    o.extra = (m, u, b) => (m === 'GET' && /\/api\/processes\/1\/presets$/.test(u) ? { body: presetsView } : extra(m, u, b));
    o.hash = '#tab=settings';
    const page = await T.openPage(o);
    await page.settle();
    const html = page.root.innerHTML.slice(page.root.innerHTML.indexOf('<div class="pd-sheet'));
    const at = html.indexOf('id="pd-hmirecipes"');
    const hmi = at < 0 ? '' : T.text(html.slice(at, at + 1600));
    L.push('#    ' + JSON.stringify(hmi.slice(0, 160)));
    check('the HMI setup row says the process has no recipe', /no recipe/i.test(hmi), 'nothing says so');
    check('and offers New recipe there', /data-act="new-recipe"/.test(html), 'no New recipe on Settings');
    check('"Found in your flows" is beside it', /Found in your flows/.test(html), 'not on Settings');
    const before = html.slice(html.indexOf('id="pd-hmirecipes"'));
    check('HMI setup on with no recipe: the recipes row says it in the warning hue', /pd-cnt warn/.test(before.slice(0, 600)),
        'no warning');
    page.click('root', { act: 'st-toggle', st: 'flow_composer_enabled' });
    const after = page.root.innerHTML.slice(page.root.innerHTML.indexOf('id="pd-hmirecipes"'));
    const on = !!page.S.settings.flow_composer_enabled;
    check('switched ' + (on ? 'on' : 'off') + ' (not saved), the recipes row ' + (on ? 'warns' : 'does not warn'),
        /pd-cnt warn/.test(after.slice(0, 600)) === on, 'warn=' + /pd-cnt warn/.test(after.slice(0, 600)));
}

// ── style first (F2): the rail, the header and New style, with and without a recipe ──
async function pinStyleFirst() {
    for (const [title, o] of [['Press A with Recipe One', undefined],
        ['Press A with no recipe', pressA(c => { c.presets = []; })],
        ['Press A with no style and no recipe', pressA(c => { c.presets = []; c.styles = []; })]]) {
        L.push('', '## ' + title);
        const page = await T.openPage(o);
        const html = page.root.innerHTML;
        const rail = (/<div class="pd-rail-body"[^>]*>([\s\S]*?)<\/div><div class="pd-railfoot">/.exec(html) || [])[1] || '';
        const heads = [...rail.matchAll(/<div class="pd-grp pd-lbl">([^<]*)<\/div>/g)].map(m => m[1]);
        L.push('rail headings: ' + JSON.stringify(heads) + ' · + New recipe ' +
            (/data-act="new-recipe"/.test(rail) ? 'drawn' : 'not drawn'));
        L.push('rail foot: ' + JSON.stringify(T.text((/<div class="pd-railfoot">([\s\S]*?)<\/div><\/div>/.exec(html) || [])[1] || '')));
        const acts = [...html.matchAll(/<button class="pd-btn[^"]*" data-act="([^"]*)"[^>]*>([^<]*)</g)]
            .filter(m => !/pd-railfoot|pd-railadd/.test(m[0])).map(m => m[2]);
        L.push('main: ' + JSON.stringify(T.text((/<div class="pd-head">([\s\S]*?)<div class="act">/.exec(html) || [])[1] || '')) +
            ' · buttons ' + JSON.stringify(acts));
        page.click('root', { act: 'new-style' });
        await page.settle();
        const sheet = page.scrim;
        const body = sheet.querySelector('.layer-body');
        const labels = [...String(body ? body.innerHTML : '').matchAll(/<label>([^<]*)</g)].map(m => m[1]);
        const head = sheet.querySelector('.layer-head');
        L.push('New style: ' + JSON.stringify(head ? [...head.childNodes].map(n => n.textContent).join(' — ') : '') +
            ' · fields ' + JSON.stringify(labels));
        const chooser = page.byId('pd-newrecipe');
        if (chooser) {
            const field = (sheet.querySelectorAll('input').find(el => el.getAttribute('data-f') === 'recipe') || {});
            L.push('  the chooser opens on ' + JSON.stringify(String(chooser.innerHTML || '').replace(/<[^>]*>/g, '')) + ' (value ' + JSON.stringify(field.value || '') + ')');
        }
    }
}

// ── the Setup tab (ruling 2026-11-15): three steps, and when it is finished ──
//
// SETUP IS THREE STEPS: Nodes and part (the Add process sheet, opened again by
// Change…), First style (a part on each position and one way they swap, saved
// by the Styles save), Run it (the screen, opened). IT IS FINISHED WHEN THE
// LINE CAN RUN AND ITS SCREEN HAS BEEN OPENED: positions, an inbound, an
// outbound, a part, a style with a flow, a screen holding a position, and that
// screen's last_seen_at. SKIP is this browser's (pd.setup.skipped.<pid>).
const tabsOf = page => [...page.root.innerHTML.matchAll(/<button class="([^"]*)" data-tab="([^"]*)">([^<]*)</g)]
    .map(m => m[3] + (/\bon\b/.test(m[1]) ? '*' : ''));
// A step: its state (done, now, next), its title and what it holds, then its
// body's words and its controls (a primary one marked).
function setupLines(page) {
    const html = page.root.innerHTML;
    const out = [];
    const head = /<div class="pd-sutitle">([\s\S]*?)<\/div>/.exec(html);
    if (head) out.push('  title: ' + JSON.stringify(T.text(head[1])));
    for (const h of html.split(/(?=<li class="pd-sus )/).slice(1)) {
        const li = h.slice(0, h.indexOf('</li>') + 5);
        const state = (/^<li class="pd-sus ([a-z]+)"/.exec(li) || [])[1];
        const t = /<div class="pd-susb"><b>([^<]*)<\/b><small>([^<]*)<\/small>([\s\S]*)<\/div><\/li>$/.exec(li) || [];
        const acts = [...String(t[3] || '').matchAll(/<(button|a) class="pd-btn( primary)?"([^>]*)>([^<]*)</g)]
            .map(m => m[4] + (m[2] ? ' [primary]' : '') + ' (' + ((/data-act="([^"]*)"/.exec(m[3]) || [])[1] || (/href="([^"]*)"/.exec(m[3]) || [])[1] || '') + ')');
        out.push('  ' + state + ' ' + T.decode(t[1] || '?') + ': ' + JSON.stringify(T.decode(t[2] || '')) + (acts.length ? ' → ' + acts.join(' · ') : ''));
        const words = T.text(String(t[3] || '').replace(/<(button|a) class="pd-btn[\s\S]*?<\/(button|a)>/g, ''));
        if (words) out.push('      ' + JSON.stringify(words));
    }
    const end = /<div class="pd-sucard col"><div><b>([^<]*)<\/b><small>([^<]*)<\/small>/.exec(html);
    if (!out.some(l => /^  [a-z]+ /.test(l)) && end) out.push('  ' + JSON.stringify(T.decode(end[1] + ' ' + end[2])));
    const side = /<div class="pd-suside">([\s\S]*?)<div class="pd-pop"/.exec(html);
    if (side) out.push('  beside: ' + JSON.stringify(T.text(side[1])));
    const bar = /<button class="pd-dimlink pd-skip" data-act="(setup-[a-z]+)">([^<]*)</.exec(html);
    out.push('  app bar: ' + (bar ? JSON.stringify(bar[2]) + ' (' + bar[1] + ')' : 'no skip or show'));
    return out;
}
const NEVER_SEEN = pg => { for (const st of pg.stations) delete st.last_seen_at; };
const NO_FLOW = c => { c.styles = c.styles.slice(0, 1).map(st => Object.assign(st, { claims: [], claim_count: 0, claim_modes: [], last_run: '' })); c.presets = []; };
const STATES = [
    ['a new process: nothing yet', c => { c.cell.positions = []; c.routing = []; c.styles = []; c.presets = []; c.palette = []; }],
    ['positions claimed', c => { c.routing = []; c.styles = []; c.presets = []; }],
    ['and a routing set', c => { c.styles = []; c.presets = []; }],
    ['and a style with no flow yet', NO_FLOW],
    ['and its flow drawn: the line can run, its screen never opened', c => { c.styles.forEach(st => { st.last_run = ''; }); }],
];
const NOT_RUN = pg => { pg.processes[0].active_style_id = 0; pg.processes[0].flow_composer_enabled = false; NEVER_SEEN(pg); };
// A request as one line: a write with its body, but a flow preview's or
// save's (their cells are the table's goldens).
const lines = (page, from) => page.since(from).map(c => c.method + ' ' + c.url.replace('/api/processes/1', '…') +
    (c.method !== 'GET' && c.body !== undefined && !/\/flow\/(preview|save)(\?steps=1)?$/.test(c.url) ? ' ' + JSON.stringify(c.body) : ''));
// Setup's own re-read of the screens (SETUP_POLL_MS, 5 s); the rail's 10 s
// re-read of the styles runs on every tab and is not Setup's.
const setupTicks = page => page.intervals().filter(t => t.ms === 5000);

async function pinSetup() {
    L.push('', '## the Setup tab: Press A opened at each state, its screens never opened (the steps: state title: what it holds → its controls)');
    for (const [title, edit] of STATES) {
        const page = await T.openPage(pressA(edit, NOT_RUN));
        L.push('# ' + title + ' · lands on ' + page.S.tab + ' · tabs ' + JSON.stringify(tabsOf(page)) +
            ' · ' + (setupTicks(page).length ? 're-reads the screens every 5 s' : 'no re-read of the screens'));
        L.push(...setupLines(page));
    }

    L.push('', '## when Setup is finished: the line can run AND its screen has been opened (last_seen_at)');
    {
        const page = await T.openPage(pressA(c => { c.styles.forEach(st => { st.last_run = ''; }); }));
        L.push('# the line can run, its screen seen 30 s ago · lands on ' + page.S.tab + ' · tabs ' + JSON.stringify(tabsOf(page)));
    }
    {
        const page = await T.openPage(pressA(NO_FLOW));
        L.push('# its screen seen, no style with a flow · lands on ' + page.S.tab + ' · tabs ' + JSON.stringify(tabsOf(page)));
    }
    {
        // The Run it step's re-read: the screens answer seen at the next tick.
        // While down, the Edge does not answer the re-read at all.
        let seen = false, down = false;
        const o = pressA(c => { c.styles.forEach(st => { st.last_run = ''; }); }, NOT_RUN);
        const base = o.extra;
        o.extra = (m, u) => (m === 'GET' && u.split('?')[0] === '/api/operator-stations' && down ? { reject: 'Failed to fetch' }
            : m === 'GET' && u.split('?')[0] === '/api/operator-stations' && seen
                ? { body: T.FX.page.stations.map(st => Object.assign({}, st, { last_seen_at: '2026-11-11T14:05:20' })) } : base(m, u));
        const page = await T.openPage(o);
        const ticks = setupTicks(page);
        check('waiting on Run it, the screens are re-read every 5 s, one timer', ticks.length === 1,
            JSON.stringify(page.intervals().map(t => t.ms)));
        let from = page.mark();
        await ticks[0].fn();
        await page.settle();
        check('a tick with no screen opened is one read and changes nothing', lines(page, from).join() === 'GET /api/operator-stations' &&
            page.S.tab === 'setup' && /Waiting for the screen to be opened/.test(page.root.innerHTML), lines(page, from).join(' · ') + ' tab ' + page.S.tab);
        // A tick the Edge does not answer is the lost-connection banner's to
        // say, not a toast per tick (the page header's NO_NOTICE rule).
        down = true;
        from = page.mark();
        const shown = page.notices.length;
        await ticks[0].fn();
        await page.settle();
        check('a tick the Edge does not answer puts nothing on the notice and keeps waiting',
            page.notices.length === shown && lines(page, from).join() === 'GET /api/operator-stations' &&
            page.S.tab === 'setup' && /Waiting for the screen to be opened/.test(page.root.innerHTML) && setupTicks(page).length === 1,
            'notices ' + JSON.stringify(page.notices.slice(shown).map(n => n.level + ' ' + n.text)) + ' · ' + lines(page, from).join(' · '));
        down = false;
        seen = true;
        from = page.mark();
        await ticks[0].fn();
        await page.settle();
        L.push('# the screen opened, on the next tick: ' + lines(page, from).join(', '));
        L.push(...setupLines(page));
        check('it says the line is set up and stops re-reading', /is set up<\/h1>/.test(page.root.innerHTML) && setupTicks(page).length === 0,
            'timers ' + setupTicks(page).length);
        check('the tab stays while the engineer is on it', tabsOf(page).indexOf('Setup*') >= 0, JSON.stringify(tabsOf(page)));
        page.click('root', { tab: 'flows' });
        await page.settle();
        check('and goes once they leave it', tabsOf(page).indexOf('Setup') < 0 && tabsOf(page).indexOf('Setup*') < 0, JSON.stringify(tabsOf(page)));
    }

    L.push('', '## Skip and Show setup (this browser\'s, per process)');
    {
        const page = await T.openPage(pressA(STATES[1][1], NOT_RUN));
        page.click('root', { act: 'setup-skip' });
        await page.settle();
        L.push('# Skip setup: tab ' + page.S.tab + ' · tabs ' + JSON.stringify(tabsOf(page)) + ' · stored ' + JSON.stringify(page.storage) +
            ' · ' + JSON.stringify((/<button class="pd-dimlink pd-skip" data-act="(setup-[a-z]+)">([^<]*)</.exec(page.root.innerHTML) || []).slice(1)));
        check('Skip opens Settings with no Setup tab, and offers Show setup', page.S.tab === 'settings' && tabsOf(page).every(t => !/^Setup/.test(t)) &&
            /data-act="setup-show">Show setup</.test(page.root.innerHTML), 'tab ' + page.S.tab + ' tabs ' + JSON.stringify(tabsOf(page)));
    }
    {
        const page = await T.openPage(Object.assign(pressA(STATES[1][1], NOT_RUN), { storage: { 'pd.setup.skipped.1': '1' } }));
        L.push('# opened again, skipped: lands on ' + page.S.tab + ' · tabs ' + JSON.stringify(tabsOf(page)));
        page.click('root', { act: 'setup-show' });
        await page.settle();
        L.push('# Show setup: tab ' + page.S.tab + ' · tabs ' + JSON.stringify(tabsOf(page)) + ' · stored ' + JSON.stringify(page.storage));
        check('Show setup brings the tab back and forgets the skip', page.S.tab === 'setup' && !('pd.setup.skipped.1' in page.storage),
            'tab ' + page.S.tab + ' stored ' + JSON.stringify(page.storage));
    }
    {
        const page = await T.openPage(Object.assign(pressA(c => { c.styles.forEach(st => { st.last_run = ''; }); }, NOT_RUN),
            { storage: { 'pd.setup.skipped.1': '1' } }));
        check('skipped, a line that can run offers no Show setup', !/data-act="setup-show"/.test(page.root.innerHTML) && page.S.tab === 'flows',
            'tab ' + page.S.tab);
    }
    {
        const page = await T.openPage(pressA(null, pg => { pg.processes[0].core_boards = true; NEVER_SEEN(pg); }));
        check('a Core loader\'s process has no Setup, and nothing to skip', tabsOf(page).every(t => !/^Setup/.test(t)) &&
            !/data-act="setup-(skip|show)"/.test(page.root.innerHTML), JSON.stringify(tabsOf(page)));
    }

    L.push('', '## where a #tab= link lands (the Recipes tab went to Operator setup on Settings; #tab=styles is the Styles tab)');
    for (const hash of ['#tab=presets', '#tab=recipes', '#tab=presets;preset=7', '#tab=settings', '#tab=setup', '#tab=styles']) {
        const page = await T.openPage({ hash: hash });
        await page.settle();
        const html = page.root.innerHTML;
        L.push('  ' + hash + ' → tab ' + page.S.tab + ' · tabs ' + JSON.stringify(tabsOf(page)) +
            (/id="pd-hmirecipes"/.test(html) ? ' · the recipes beside HMI setup' : '') +
            (/<tr class="on" data-preset="7">/.test(html) ? ' · Recipe One expanded' : '') +
            ' · hash ' + JSON.stringify(page.replaceStates[page.replaceStates.length - 1] || ''));
    }
    {
        const page = await T.openPage({ hash: '#tab=settings' });
        const at = page.root.innerHTML.indexOf('id="pd-hmirecipes"');
        L.push('  Settings › Operator setup: ' + JSON.stringify(T.text(page.root.innerHTML.slice(at, at + 2000)).slice(0, 220)));
    }

    L.push('', '## the Setup tab\'s actions (each on a fresh page; its requests)');
    const ACTS = [
        ['Pick them (step 1, a new process with positions)', STATES[1][1], 'setup-edit'],
        ['Start (step 2, a routing set and no style: one is made, named by the first part)', STATES[2][1], 'setup-style'],
        ['Start (step 2, a style with no flow yet)', NO_FLOW, 'setup-style'],
        ['Production counter (Later, on Settings)', STATES[1][1], 'setup-later', { to: 'Production counter' }],
    ];
    for (const [title, edit, act, more] of ACTS) {
        // A style Start makes is in the composer's next read.
        let made = false;
        const o = pressA(edit, NOT_RUN);
        const base = o.extra;
        o.extra = (m, u) => {
            if (m === 'POST' && u === '/api/styles') { made = true; return undefined; }
            if (made && m === 'GET' && /^\/api\/processes\/1\/composer$/.test(u.split('?')[0])) {
                const r = base(m, u);
                r.body.styles = [{ id: 6, name: 'PART-1', claims: [], claim_count: 0, claim_modes: [], parts: [], advanced: {} }];
                return r;
            }
            return base(m, u);
        };
        const page = await T.openPage(o);
        const from = page.mark();
        page.click('root', Object.assign({ act: act }, more || {}));
        await page.settle();
        const sheet = page.sheetOpen() ? page.scrim.querySelector('.layer-head') : null;
        L.push('  ' + title + ' → tab ' + page.S.tab + (page.S.setupView ? ' (' + page.S.setupView + ' step)' : '') +
            (sheet ? ', sheet ' + JSON.stringify(sheet.childNodes[0].textContent) : '') + ' · ' + lines(page, from).join(', '));
    }
}

// ── Setup · First style: one position at a time ─────────────────────────────
//
// Round 3 (2026-11-15): the positions are a checklist (done, the one open,
// to do); the open position's part, consume or produce, swap (it starts as the
// position before it) and picks; "Done · next position" ticks it, "Not in
// this style" leaves it free; Save style is live once every position is one
// or the other. + Add a position and Take … off this line are Settings'
// positions write (savePositions).
// ── Setup · First style: the partner (round 5) ──────────────────────────────
//
// Index Swap and Sequential A/B need a Paired core node. The pick is offered
// only there, from the Styles table's own list, and starts at the map's free
// back position. A row picked as an Index Swap's partner is that press's back,
// off the checklist until the press names another; a Sequential partner is
// paired back. Modes are found by their card's name, never spelled here.
async function pinFirstStylePartner() {
    L.push('', '## Setup › First style on Press A: the Paired core node pick');
    const page = await T.openPage(pressA(NO_FLOW, NOT_RUN));
    page.click('root', { act: 'setup-style' });
    await page.settle();
    const html = () => page.root.innerHTML;
    const labels = page.pd('M')().modeLabels();
    const mode = name => Object.keys(labels).find(m => labels[m] === name);
    const fields = () => [...html().matchAll(/<div class="pd-fsfield"><span class="pd-fsflbl">(?:<i [^>]*><\/i>)?([^<]*)<\/span><button class="pd-sel" data-act="fs-(?:pick|part)"[^>]*><span class="t">([^<]*)<\/span>/g)]
        .map(m => T.decode(m[1]) + '=' + T.decode(m[2]));
    const item = n => (new RegExp('<li class="pd-fsitem ([a-z]+)[^"]*"><button data-act="fs-open" data-node="' + n + '">.*?<small>([^<]*)</small>').exec(html()) || []);
    const pick = async (key, value) => {
        page.click('root', { act: 'fs-pick', pick: key });
        await page.settle();
        const offered = (page.byId('pd-pop') ? page.byId('pd-pop').querySelectorAll('.picker-row') : []).map(r => r.getAttribute('data-value'));
        if (value) T.pickerRow(page, 'pd-pop', value);
        await page.settle();
        return offered;
    };
    // The open position's line under its picks, the bar, and where a part is.
    const note = () => T.text((/<p class="pd-fsnote">([\s\S]*?)<\/p>/.exec(html()) || [])[1] || '');
    const bar = () => T.text((/<div id="pd-bar" class="pd-fsbar">([\s\S]*?)<\/div>/.exec(html()) || [])[1] || '');
    const onPos = code => Object.keys(page.S.firstStyle.parts).filter(n => page.S.firstStyle.parts[n] === code && !page.S.firstStyle.out[n]);
    L.push('  1-Robot Swap (as it opens): ' + fields().join(' · '));
    check('a 1-Robot Swap is offered no partner', !fields().some(f => /^Paired core node=/.test(f)), fields().join(' · '));
    page.click('root', { act: 'fs-mode', mode: mode('Index Swap') });
    await page.settle();
    L.push('  Index Swap: ' + fields().join(' · '));
    check('Index Swap offers Paired core node, starting at the map\'s free back position', fields().indexOf('Paired core node=POS_B1') >= 0, fields().join(' · '));
    check('no second paired node is offered', !fields().some(f => /^Second/.test(f)), fields().join(' · '));
    const backPart = page.S.firstStyle.parts.POS_A2;
    const offered = await pick('paired', 'POS_A2');
    L.push('  its list: ' + offered.slice(0, 6).join(', ') + (offered.length > 6 ? ' …' : ''));
    check('the list is the Styles table\'s: the back positions first', offered[0] === 'POS_B1' && offered.indexOf('POS_A2') >= 0, offered.join(', '));
    L.push('  POS_A2 picked: ' + fields().join(' · ') + ' · POS_A2 ' + item('POS_A2')[1] + ' (' + T.decode(item('POS_A2')[2] || '') + ')');
    check('a row picked as the press\'s partner is its back, off the checklist', page.S.model.cells.POS_A1.paired === 'POS_A2' &&
        item('POS_A2')[1] === 'out' && T.decode(item('POS_A2')[2] || '') === 'back of POS_A1', JSON.stringify(item('POS_A2').slice(1)));
    // THE BACK'S PART IS NEVER DROPPED SILENTLY (round 10): POS_A2 had a part;
    // the pick says so in one line, naming it, and the part moves to the next
    // position with none, so no part is left without a position.
    L.push('  POS_A2 had ' + backPart + ': line "' + note() + '" · ' + backPart + ' on ' + (onPos(backPart).join(', ') || 'no position') +
        ' · bar "' + bar() + '"');
    check('the back\'s part is said on the pick, in one line, naming it', note().indexOf(backPart) >= 0 && note().indexOf('POS_A2') >= 0, JSON.stringify(note()));
    check('the back\'s part stays for the next position: on a position, not dropped', onPos(backPart).length === 1 &&
        !/needs? a position/.test(bar()), JSON.stringify({ on: onPos(backPart), bar: bar() }));
    page.click('root', { act: 'fs-mode', mode: mode('Sequential A/B') });
    await page.settle();
    check('another swap gives the back its row again', item('POS_A2')[1] !== 'out', JSON.stringify(item('POS_A2').slice(1)));
    // A PARTNER KEPT THROUGH THE SWAP CHANGE IS PAIRED AS IF PICKED (round 10):
    // POS_A2, chosen under Index Swap, runs Sequential A/B paired with POS_A1,
    // with its own part again (from where the back's pick moved it).
    const a2 = page.S.firstStyle.own.POS_A2 || {};
    L.push('  Sequential A/B, POS_A2 kept: POS_A2 runs ' + (labels[a2.mode] || '—') + ' paired with ' + ((a2.picks || {}).paired || '—') +
        ' · its part ' + (page.S.firstStyle.parts.POS_A2 || 'none') + ' · line "' + note() + '"');
    check('a partner kept through the change to Sequential A/B is paired back, as if picked', a2.mode === mode('Sequential A/B') &&
        (a2.picks || {}).paired === 'POS_A1' && page.S.model.cells.POS_A1.paired === 'POS_A2' && page.S.model.cells.POS_A2.paired === 'POS_A1',
        JSON.stringify({ own: a2, cells: [page.S.model.cells.POS_A1.paired, (page.S.model.cells.POS_A2 || {}).paired] }));
    // The line under the partner pick no longer names the back's part: it says
    // what the Sequential A/B partner does (pickNote, brief J J1).
    check('the back given its row again has its part again, and the line under the pick no longer names it',
        page.S.firstStyle.parts.POS_A2 === backPart && onPos(backPart).join() === 'POS_A2' && note().indexOf(backPart) < 0,
        JSON.stringify({ on: onPos(backPart), note: note() }));
    await pick('paired', 'POS_A3');
    const a3 = page.S.firstStyle.own.POS_A3 || {};
    L.push('  Sequential A/B, POS_A3 picked: ' + fields().join(' · ') + ' · POS_A3 runs ' + labels[a3.mode] + ' paired with ' + ((a3.picks || {}).paired || '—'));
    check('a Sequential partner is paired back', a3.mode === mode('Sequential A/B') && (a3.picks || {}).paired === 'POS_A1', JSON.stringify(a3));
    // THE PARTNER IS NOT COPIED to the next position opened: it starts the
    // same swap, unpaired, and pairs by its own pick.
    page.click('root', { act: 'fs-open', node: 'POS_A4' });
    await page.settle();
    const a4 = page.S.firstStyle.own.POS_A4 || {};
    L.push('  POS_A4 opened: ' + fields().join(' · '));
    check('the next position opened does not take the partner of the one before it', a4.mode === mode('Sequential A/B') &&
        (a4.picks || {}).paired === undefined, JSON.stringify(a4));
    // EVERY OTHER POSITION HAS A PART: the back's part is on none, and the line
    // says so rather than letting it go.
    const full = await T.openPage(pressA(c => { NO_FLOW(c); c.palette = c.palette.concat(['PART-12']); }, NOT_RUN));
    full.click('root', { act: 'setup-style' });
    await full.settle();
    full.click('root', { act: 'fs-mode', mode: mode('Index Swap') });
    await full.settle();
    const had = full.S.firstStyle.parts.POS_A2;
    full.click('root', { act: 'fs-pick', pick: 'paired' });
    await full.settle();
    T.pickerRow(full, 'pd-pop', 'POS_A2');
    await full.settle();
    const fullNote = T.text((/<p class="pd-fsnote">([\s\S]*?)<\/p>/.exec(full.root.innerHTML) || [])[1] || '');
    L.push('  every other position with a part, POS_A2 picked: line "' + fullNote + '"');
    check('with no position free, the line says the back\'s part is on none', fullNote.indexOf(had) >= 0 && /no position/.test(fullNote), JSON.stringify(fullNote));
    // THE OTHER WAY (round 10): a Sequential partner kept through a change to
    // Index Swap is that press's back, as if picked there, not a row of its own
    // and the press's back at once.
    const back = await T.openPage(pressA(NO_FLOW, NOT_RUN));
    back.click('root', { act: 'setup-style' });
    await back.settle();
    back.click('root', { act: 'fs-mode', mode: mode('Sequential A/B') });
    await back.settle();
    back.click('root', { act: 'fs-pick', pick: 'paired' });
    await back.settle();
    T.pickerRow(back, 'pd-pop', 'POS_A3');
    await back.settle();
    back.click('root', { act: 'fs-mode', mode: mode('Index Swap') });
    await back.settle();
    const bh = back.root.innerHTML;
    const a3item = (/<li class="pd-fsitem ([a-z]+)[^"]*"><button data-act="fs-open" data-node="POS_A3">.*?<small>([^<]*)<\/small>/.exec(bh) || []);
    const a3cell = back.S.model.cells.POS_A3 || {};
    L.push('  Sequential A/B partner POS_A3, then Index Swap: POS_A3 ' + (a3item[1] || '?') + ' (' + T.decode(a3item[2] || '') + ') · in the draft ' +
        (a3cell.on ? 'its own ' + labels[a3cell.mode] : 'not a cell of its own') + ' · POS_A1 paired with ' + back.S.model.cells.POS_A1.paired +
        ' · line "' + T.text((/<p class="pd-fsnote">([\s\S]*?)<\/p>/.exec(bh) || [])[1] || '') + '"');
    check('a partner kept through the change to Index Swap is the press\'s back, as if picked', back.S.model.cells.POS_A1.paired === 'POS_A3' &&
        a3item[1] === 'out' && T.decode(a3item[2] || '') === 'back of POS_A1' && !a3cell.on, JSON.stringify({ item: a3item.slice(1), cell: a3cell.on }));
}

// ── Setup · First style: a partner picked again (round 11) ──────────────────
//
// A Sequential A/B pair is two positions that name each other. Picking another
// partner unpairs the one picked before: it names no partner of this press,
// and is a row of its own again with the swap it had before it was paired. A
// swap with no partner unpairs both. An Index Swap's back picked again hands
// the old back its row back, with its part (round 10).
async function pinFirstStyleRepick() {
    L.push('', '## Setup › First style on Press A: a partner picked again');
    const open = async () => {
        const page = await T.openPage(pressA(NO_FLOW, NOT_RUN));
        page.click('root', { act: 'setup-style' });
        await page.settle();
        return page;
    };
    const labels = (await open()).pd('M')().modeLabels();
    const mode = name => Object.keys(labels).find(m => labels[m] === name);
    const item = (page, n) => (new RegExp('<li class="pd-fsitem ([a-z]+)[^"]*"><button data-act="fs-open" data-node="' + n + '">.*?<small>([^<]*)</small>')
        .exec(page.root.innerHTML) || []);
    const act = async (page, data) => { page.click('root', data); await page.settle(); };
    const pick = async (page, v) => {
        await act(page, { act: 'fs-pick', pick: 'paired' });
        T.pickerRow(page, 'pd-pop', v);
        await page.settle();
    };
    // What a position names as its partner in the draft (the model the Styles
    // save sends), where its swap takes one, and what it runs as on the step
    // (its own copy, or none of its own).
    const names = (page, n) => ((page.S.model.cells[n] || {}).on &&
        page.pd('M')().rowColumns(page.S.model, n, 'partner').some(c => c.key === 'paired') ? page.S.model.cells[n].paired || '' : '');
    const own = (page, n) => {
        const e = page.S.firstStyle.own[n];
        return e ? labels[e.mode] + ((e.picks || {}).paired ? ' paired with ' + e.picks.paired : '') : 'none of its own';
    };

    // INDEX SWAP: the back picked again (round 10 left it so; pinned here).
    const ix = await open();
    await act(ix, { act: 'fs-mode', mode: mode('Index Swap') });
    const had = ix.S.firstStyle.parts.POS_A2;
    await pick(ix, 'POS_A2');
    await pick(ix, 'POS_A3');
    L.push('  Index Swap, POS_A2 then POS_A3 picked: POS_A1 paired with ' + ix.S.model.cells.POS_A1.paired + ' · POS_A2 ' + item(ix, 'POS_A2')[1] +
        ', its part ' + (ix.S.firstStyle.parts.POS_A2 || 'none') + ' · POS_A3 ' + item(ix, 'POS_A3')[1] + ' (' + T.decode(item(ix, 'POS_A3')[2] || '') + ')');
    check('an Index Swap back picked again hands the old back its row back, with its part', item(ix, 'POS_A2')[1] !== 'out' &&
        ix.S.firstStyle.parts.POS_A2 === had && !ix.S.firstStyle.backOf.POS_A2, JSON.stringify({ item: item(ix, 'POS_A2').slice(1), part: ix.S.firstStyle.parts.POS_A2 }));
    check('and the new one is the press\'s back', ix.S.model.cells.POS_A1.paired === 'POS_A3' && item(ix, 'POS_A3')[1] === 'out' &&
        T.decode(item(ix, 'POS_A3')[2] || '') === 'back of POS_A1', JSON.stringify(item(ix, 'POS_A3').slice(1)));
    // THE NEW BACK'S PART TAKES THE PLACE THE OLD BACK GIVES BACK (round 11):
    // the old back is released first, so its part leaves the position it had
    // moved to, and the new back's part can go there; it is on no position
    // only where every position still to do has a part.
    const fs = ix.S.firstStyle;
    const freeRows = ix.pd('firstStyleRows')().filter(n => !fs.out[n] && !fs.done[n] && !fs.parts[n]);
    const went = (fs.backPart.POS_A3 || {});
    L.push('  POS_A3\'s part ' + (went.part || 'none') + ' went to ' + (went.to || 'no position') + '; positions to do with no part: ' + (freeRows.join(', ') || 'none'));
    check('the new back\'s part is on no position only when no position is free', !went.part || !!went.to || !freeRows.length,
        JSON.stringify({ went: went, free: freeRows }));

    // SEQUENTIAL A/B: POS_A2 is given a swap of its own first, so "the swap
    // it had before it was paired" is one it chose (2-Robot Swap).
    const sq = await open();
    await act(sq, { act: 'fs-open', node: 'POS_A2' });
    await act(sq, { act: 'fs-mode', mode: mode('2‑Robot Swap') });
    await act(sq, { act: 'fs-open', node: 'POS_A1' });
    await act(sq, { act: 'fs-mode', mode: mode('Sequential A/B') });
    await pick(sq, 'POS_A2');
    L.push('  Sequential A/B, POS_A2 picked: POS_A1 names ' + names(sq, 'POS_A1') + ' · POS_A2 names ' + names(sq, 'POS_A2') + ', runs ' + own(sq, 'POS_A2'));
    check('a Sequential partner picked is paired both ways', names(sq, 'POS_A1') === 'POS_A2' && names(sq, 'POS_A2') === 'POS_A1',
        JSON.stringify([names(sq, 'POS_A1'), names(sq, 'POS_A2')]));
    await pick(sq, 'POS_A3');
    L.push('  then POS_A3 picked: POS_A1 names ' + names(sq, 'POS_A1') + ' · POS_A3 names ' + names(sq, 'POS_A3') + ', runs ' + own(sq, 'POS_A3') +
        ' · POS_A2 names ' + (names(sq, 'POS_A2') || 'none') + ', runs ' + own(sq, 'POS_A2') + ' (' + item(sq, 'POS_A2')[1] + ')');
    check('picked again, the new partner is paired both ways', names(sq, 'POS_A1') === 'POS_A3' && names(sq, 'POS_A3') === 'POS_A1',
        JSON.stringify([names(sq, 'POS_A1'), names(sq, 'POS_A3')]));
    check('the old partner is unpaired: POS_A2 no longer names POS_A1', names(sq, 'POS_A2') !== 'POS_A1' &&
        ((sq.S.firstStyle.own.POS_A2 || {}).picks || {}).paired !== 'POS_A1', 'POS_A2 names ' + names(sq, 'POS_A2') + ', runs ' + own(sq, 'POS_A2'));
    check('and is a row of its own again, with the swap it had before it was paired (2-Robot Swap)', own(sq, 'POS_A2') === labels[mode('2‑Robot Swap')] &&
        item(sq, 'POS_A2')[1] !== 'out', 'it runs ' + own(sq, 'POS_A2'));
    // A SWAP WITH NO PARTNER IS NO PARTNER: both are unpaired, and POS_A3,
    // which had no copy of its own, runs as the position before it again. The
    // pick stays POS_A1's own (round 10), so Sequential A/B pairs it again.
    await act(sq, { act: 'fs-mode', mode: mode('1‑Robot Swap') });
    L.push('  then 1-Robot Swap: POS_A1 runs ' + labels[sq.S.model.cells.POS_A1.mode] + ' · POS_A3 names ' + (names(sq, 'POS_A3') || 'none') + ', runs ' + own(sq, 'POS_A3'));
    check('a swap with no partner unpairs both: POS_A3 no longer names POS_A1', sq.S.model.cells.POS_A1.mode !== mode('Sequential A/B') &&
        names(sq, 'POS_A3') !== 'POS_A1' && own(sq, 'POS_A3') === 'none of its own', 'POS_A3 names ' + names(sq, 'POS_A3') + ', runs ' + own(sq, 'POS_A3'));
    await act(sq, { act: 'fs-mode', mode: mode('Sequential A/B') });
    check('Sequential A/B again pairs the kept pick both ways, as if picked', names(sq, 'POS_A1') === 'POS_A3' && names(sq, 'POS_A3') === 'POS_A1' &&
        names(sq, 'POS_A2') !== 'POS_A1', JSON.stringify([names(sq, 'POS_A1'), names(sq, 'POS_A3'), names(sq, 'POS_A2')]));
}

async function pinFirstStyle() {
    L.push('', '## Setup › First style on Press A (a style with no flow yet): one position at a time, then its Save');
    // Once saved, the composer read holds the flow (the fixture's Style A).
    let saved = false;
    const o = pressA(NO_FLOW, NOT_RUN);
    const unsaved = o.extra;
    o.extra = (m, u) => {
        if (m === 'POST' && /\/flow\/save$/.test(u)) { saved = true; return undefined; }
        return saved && m === 'GET' && /^\/api\/processes\/1\/composer$/.test(u.split('?')[0]) ? undefined : unsaved(m, u);
    };
    const page = await T.openPage(o);
    page.click('root', { act: 'setup-style' });
    await page.settle();
    const html = () => page.root.innerHTML;
    const items = () => [...html().matchAll(/<li class="pd-fsitem ([a-z]+)[^"]*"><button data-act="fs-open" data-node="([^"]*)">.*?<small>([^<]*)<\/small>/g)]
        .map(m => m[2] + ' ' + m[1] + (m[3] && m[1] !== 'now' && m[1] !== 'todo' ? ' (' + T.decode(m[3]) + ')' : ''));
    const on = re => [...html().matchAll(re)].map(m => m[1]);
    const fields = () => [...html().matchAll(/<div class="pd-fsfield"><span class="pd-fsflbl">(?:<i [^>]*><\/i>)?([^<]*)<\/span><button class="pd-sel" data-act="fs-(?:pick|part)"[^>]*><span class="t">([^<]*)<\/span>/g)]
        .map(m => T.decode(m[1]) + '=' + T.decode(m[2]));
    const say = () => {
        L.push('  checklist: ' + items().join(' · '));
        L.push('  open: ' + (page.S.firstStyle.cur || 'none') + ' · ' + fields().join(' · ') +
            ' · role ' + on(/<button class="on" data-act="fs-role" data-role="([^"]*)"/g).join() +
            ' · swap ' + on(/<button class="pd-fsmode on" data-act="fs-mode" data-mode="([^"]*)"/g).join());
        L.push('  top: ' + JSON.stringify(T.decode((/<span class="pd-fsgo" id="pd-fsgo">([^<]*)<\/span>/.exec(html()) || [])[1] || '')) +
            ' · Save style ' + (/data-act="fs-save" disabled/.test(html()) ? 'disabled' : 'enabled'));
    };
    check('Start opens First style on its first position', page.S.tab === 'setup' && page.S.setupView === 'style' && page.S.firstStyle.cur === 'POS_A1',
        'tab ' + page.S.tab + ' view ' + page.S.setupView + ' open ' + page.S.firstStyle.cur);
    check('no "Your line so far" on this step: the checklist is the line so far', !/Your line so far/.test(html()), 'drawn');
    say();
    check('Save style waits for every position', /data-act="fs-save" disabled/.test(html()), 'enabled');
    const startMode = on(/<button class="pd-fsmode on" data-act="fs-mode" data-mode="([^"]*)"/g)[0];
    // THE ROBOT WORK LISTS ARE THE THIRD COLUMN, for the open position, from
    // the preview it asks with ?steps=1 (round 4).
    check('the open position\'s robot work lists are drawn beside it', /<div class="pd-fswork"><div class="pd-wl"><div class="pd-wlhd"><h2>Robot work lists · POS_A1<\/h2>/.test(html()),
        (/<div class="pd-fswork">[\s\S]{0,200}/.exec(html()) || ['no work column'])[0]);
    // INDEX SWAP OFFERS ITS HOLD PICKS, NOT ITS OUTBOUND STAGING (the owner's
    // sixth answers, item 1, and fifth answers rule 3): its swap reads neither
    // staging, a tool change bringing the style in holds the new bin at its
    // inbound staging and its paired position's pick (each at its source until
    // picked, said under them), and its outbound staging only the carry-over,
    // which First style does not set. Found by its card's name, so no mode is
    // spelled here.
    const labels = page.pd('M')().modeLabels();
    const indexMode = Object.keys(labels).find(m => labels[m] === 'Index Swap');
    page.click('root', { act: 'fs-mode', mode: indexMode });
    await page.settle();
    const M = page.pd('M')();
    check('Index Swap offers its two hold picks at their source and no outbound staging pick',
        /data-act="fs-pick" data-pick="staging"/.test(html()) && /data-act="fs-pick" data-pick="pairedStaging"/.test(html()) &&
        !/data-act="fs-pick" data-pick="parkOld"/.test(html()) &&
        fields().filter(f => f.endsWith('=' + M.AT_SOURCE)).length === 2 && T.decode(html()).indexOf(M.TOOL_CHANGE_NOTES.in) >= 0,
        fields().join(' · '));
    // A Sequential A/B's one hold pick, its inbound staging; never an outbound.
    page.click('root', { act: 'fs-mode', mode: Object.keys(labels).find(m => labels[m] === 'Sequential A/B') });
    await page.settle();
    check('Sequential A/B offers its inbound staging hold pick at its source and no outbound staging pick',
        /data-act="fs-pick" data-pick="staging"/.test(html()) && !/data-act="fs-pick" data-pick="(parkOld|pairedStaging)"/.test(html()) &&
        fields().filter(f => f.endsWith('=' + M.AT_SOURCE)).length === 1, fields().join(' · '));
    page.click('root', { act: 'fs-mode', mode: startMode });
    await page.settle();
    // THE OPEN POSITION'S SWAP AND ROLE: another swap, produce.
    let from = page.mark();
    const mode = (/data-act="fs-mode" data-mode="([^"]*)"/.exec(html().replace(/<button class="pd-fsmode on"[^>]*>/g, '')) || [])[1];
    page.click('root', { act: 'fs-mode', mode: mode });
    await page.settle();
    page.click('root', { act: 'fs-role', role: 'produce' });
    await page.settle();
    L.push('# POS_A1 on another swap, produce: ' + lines(page, from).join(', '));
    say();
    // A PICK IS A DROPDOWN OF ITS ROLE'S BOX.
    page.click('root', { act: 'fs-pick', pick: 'staging' });
    await page.settle();
    const offered = (page.byId('pd-pop') ? page.byId('pd-pop').querySelectorAll('.picker-row') : []).map(r => r.getAttribute('data-value'));
    L.push('# POS_A1\'s Inbound staging offers: ' + offered.join(', '));
    T.pickerRow(page, 'pd-pop', 'STG_3');
    await page.settle();
    check('the draft holds the pick', (page.S.model.cells.POS_A1 || {}).staging === 'STG_3', JSON.stringify(page.S.model.cells.POS_A1));
    // DONE · NEXT: POS_A1 ticked; POS_A2 opens on the same swap and role.
    from = page.mark();
    page.click('root', { act: 'fs-done' });
    await page.settle();
    L.push('# Done · next position: ' + lines(page, from).join(', '));
    say();
    check('POS_A1 is ticked and POS_A2 open, starting the same as POS_A1',
        page.S.firstStyle.done.POS_A1 === true && page.S.firstStyle.cur === 'POS_A2' && page.S.firstStyle.own.POS_A2.mode === mode &&
        page.S.firstStyle.own.POS_A2.role === 'produce', JSON.stringify(page.S.firstStyle.own.POS_A2));
    // A TICKED POSITION REOPENS and is changed; it stays ticked.
    page.click('root', { act: 'fs-open', node: 'POS_A1' });
    await page.settle();
    page.click('root', { act: 'fs-mode', mode: startMode });
    await page.settle();
    check('a ticked position reopens, changes, and stays ticked', page.S.firstStyle.cur === 'POS_A1' && page.S.firstStyle.done.POS_A1 === true &&
        page.S.firstStyle.own.POS_A1.mode === startMode, JSON.stringify(page.S.firstStyle.own.POS_A1));
    // A PART IS ON ONE POSITION: PART-1, on POS_A1, picked for POS_A2 moves,
    // and POS_A1 is not done any more.
    page.click('root', { act: 'fs-open', node: 'POS_A2' });
    await page.settle();
    page.click('root', { act: 'fs-part', node: 'POS_A2' });
    await page.settle();
    const pop = page.byId('pd-pop');
    const note = ((pop ? pop.querySelectorAll('.picker-row') : []).find(r => r.getAttribute('data-value') === 'PART-1') || { querySelector: () => null });
    L.push('# POS_A2\'s part, PART-1 in its list: ' + JSON.stringify((note.querySelector('.picker-note') || { textContent: '' }).textContent));
    T.pickerRow(page, 'pd-pop', 'PART-1');
    await page.settle();
    say();
    check('the part moved, and the position it left is not done', page.S.firstStyle.parts.POS_A2 === 'PART-1' && !page.S.firstStyle.parts.POS_A1 &&
        page.S.firstStyle.done.POS_A1 === false, JSON.stringify({ parts: page.S.firstStyle.parts, done: page.S.firstStyle.done }));
    // + ADD A POSITION and TAKE … OFF THIS LINE are Settings' positions write.
    page.click('root', { act: 'fs-addpos' });
    await page.settle();
    const free = (page.byId('pd-pop') ? page.byId('pd-pop').querySelectorAll('.picker-row') : []).filter(r => r.getAttribute('aria-disabled') !== 'true')
        .map(r => r.getAttribute('data-value'));
    L.push('# + Add a position offers (free): ' + free.slice(0, 6).join(', ') + (free.length > 6 ? ' …' : ''));
    from = page.mark();
    T.pickerRow(page, 'pd-pop', free[0]);
    await page.settle();
    L.push('# + Add a position ' + free[0] + ': ' + lines(page, from).filter(l => !/^GET /.test(l)).join(', '));
    check('it writes the screen\'s positions with the node, through Settings\' door (PUT …/claimed-nodes)',
        page.since(from).some(c => c.method === 'PUT' && /\/claimed-nodes$/.test(c.url) && JSON.stringify(c.body).indexOf(free[0]) >= 0),
        page.since(from).map(c => c.method + ' ' + c.url).join(' · '));
    page.click('root', { act: 'fs-open', node: 'POS_A3' });
    await page.settle();
    from = page.mark();
    page.click('root', { act: 'fs-takeoff' });
    await page.settle();
    L.push('# Take POS_A3 off this line: ' + lines(page, from).filter(l => !/^GET /.test(l)).join(', '));
    check('taking one off asks what still names it first (…/claimed-nodes/impact), as Settings does',
        page.since(from).some(c => c.method === 'POST' && /\/claimed-nodes\/impact$/.test(c.url)), page.since(from).map(c => c.method + ' ' + c.url).join(' · '));
    // EVERY POSITION DONE OR LEFT FREE: then Save style is live.
    for (let i = 0; i < 40 && page.S.firstStyle.cur; i++) {
        page.click('root', { act: page.S.firstStyle.parts[page.S.firstStyle.cur] ? 'fs-done' : 'fs-out' });
        await page.settle();
    }
    say();
    check('every position done or not in this style: Save style is live', !/data-act="fs-save" disabled/.test(html()), 'disabled');
    // THE NAME TAKES ANY TEXT; a changed one is the style's rename, written
    // before the Styles save.
    const name = page.byId('pd-fsname');
    name.value = 'FG-7731 finished';
    page.fire(name, 'input');
    from = page.mark();
    page.click('root', { act: 'fs-save' });
    await page.settle();
    L.push('# Save style: ' + lines(page, from).filter(l => !/^GET /.test(l)).join(', ') + ' · then tab ' + page.S.tab +
        (page.S.setupView ? ' (' + page.S.setupView + ')' : ''));
    const writes = page.since(from).filter(c => c.method !== 'GET').map(c => c.method + ' ' + c.url);
    check('a changed name is the rename (PUT /api/styles/1), written before the Styles save',
        writes[0] === 'PUT /api/styles/1' && writes.some(w => /\/flow\/save$/.test(w)), writes.join(' · '));
    const save = page.since(from).find(c => /\/flow\/save$/.test(c.url));
    check('Save style is the Styles save (flow/save) of the step\'s draft', !!save && Array.isArray(save.body.cells) && save.body.cells.length > 0,
        save ? JSON.stringify(save.body).slice(0, 200) : 'no flow/save');
}

// ── Setup's Change…: the process sheet again, titled Edit process ──────────
//
// SAVE WRITES ONLY WHAT MOVED, through Settings' own doors (savePositions,
// saveRouting, writePartSet): the sheet filled in from what was read, one
// change, and that change's write alone.
async function pinEditProcess() {
    L.push('', '## Setup › Change… (Edit process): Save writes only what moved, through Settings\' doors');
    const run = async (title, change) => {
        const page = await T.openPage(pressA(c => { c.styles = []; c.presets = []; }, NOT_RUN));
        page.click('root', { act: 'setup-edit' });
        await page.settle();
        const head = page.scrim.querySelector('.layer-head');
        const sp = page.byId('sp-proc');
        const chips = key => (sp.querySelectorAll('.setpick-box').find(b => b.getAttribute('data-box') === key) || { querySelectorAll: () => [] })
            .querySelectorAll('.setpick-n').map(n => n.textContent).join();
        if (!change) {
            L.push('  the sheet: ' + JSON.stringify(head ? head.childNodes[0].textContent : '') + ' · boxes hold ' +
                ['positions', 'source', 'staging', 'destination'].map(k => k + ' ' + chips(k)).join(', ') +
                ' · name ' + JSON.stringify((page.scrim.querySelector('[data-f="name"]') || {}).value) +
                ' · screens ' + JSON.stringify(T.text(String((page.scrim.querySelector('.layer-body') || {}).innerHTML || '').replace(/[\s\S]*<label>Operator screens/, 'Operator screens').slice(0, 200)).slice(0, 60)));
        }
        if (change) change(page);
        await page.settle();
        const from = page.mark();
        await T.sheetOK(page);
        L.push('  ' + title + ': ' + (lines(page, from).filter(l => !/^GET /.test(l)).join(', ') || 'no write') +
            ' · sheet ' + (page.sheetOpen() ? 'open' : 'closed') + ' · notices ' + JSON.stringify(page.notices.map(n => n.text)));
    };
    await run('nothing changed, Save');
    await run('Outbound + NEW_1, Save', page => T.setPick(page, 'proc', 'destination', 'NEW_1'));
    await run('the name typed Press A2, Save', page => page.type('name', 'Press A2'));
    await run('the part set less PART-11, Save', page => T.npk(page, 'scrim', 'parts', 'PART-11', 'drop'));
}

// ── the Add process sheet: one sheet makes a line (ruling 2026-11-15) ───────
async function pinAddProcess() {
    L.push('', '## Add process');
    const page = await T.openPage();
    page.click('root', { act: 'add-process' });
    await page.settle();
    const body = page.scrim.querySelector('.layer-body');
    const html = String(body ? body.innerHTML : '');
    const fields = [...html.matchAll(/<label>([^<]*)<small>([^<]*)<\/small>/g)].map(m => m[1] + ' (' + T.decode(m[2]) + ')');
    L.push('  fields ' + JSON.stringify(fields));
    const sp = page.byId('sp-proc');
    const boxes = sp ? sp.querySelectorAll('.setpick-box').map(b => b.getAttribute('data-box') + (b.classList.contains('is-needed') ? ' (needed)' : '')) : [];
    L.push('  the set pick: ' + JSON.stringify(boxes) + ' · open on ' + JSON.stringify(sp && (sp.querySelectorAll('.setpick-box').find(b => b.classList.contains('is-on')) || { getAttribute: () => '' }).getAttribute('data-box')));
    L.push('  still to pick: ' + JSON.stringify(T.text((page.byId('pd-still') || {}).innerHTML || '')));
    page.type('name', 'Press N');
    const from = page.mark();
    await T.sheetOK(page);
    const writes = page.since(from).filter(c => c.method !== 'GET');
    check('Create on a name alone makes the process and its screen, named after it, and nothing else',
        writes.map(c => c.method + ' ' + c.url).join(' · ') === 'POST /api/processes · POST /api/operator-stations' &&
        writes[1].body.name === 'Press N' && writes[1].body.process_id === 5,
        writes.map(c => c.method + ' ' + c.url + ' ' + JSON.stringify(c.body && c.body.name)).join(' · ') || 'nothing written');
    L.push('#    then it opens on ' + page.S.tab + ' · tabs ' + JSON.stringify(tabsOf(page)));
}

// Smoke (browser walk 2026-11-11): a style opened on a process whose screen
// has no position said "Add a position below", and nothing was below it.
async function bugNothingBelow() {
    L.push('', '## the empty flow bar names a door that is on the screen');
    const page = await T.openPage(Object.assign(pressA(c => {
        c.cell.positions = [];
        c.styles = c.styles.slice(0, 1).map(st => Object.assign(st, { claims: [], claim_count: 0, claim_modes: [], last_run: '' }));
    }, NOT_RUN), { hash: '#style=1' }));
    await page.settle();
    const bar = T.text(String((page.byId('pd-bar') || {}).innerHTML || ''));
    const foot = /data-act="add-position"/.test(page.root.innerHTML);
    check('no position to add: the bar does not send the engineer below (' + JSON.stringify(bar) + ')',
        foot || !/below/.test(bar), 'no "+ Add a position" is drawn');
}

// NO STAGING ON FIRST STYLE (brief J J1): a 2-Robot Swap shows its Inbound
// staging pick, NO_STAGING first among its choices, and the line under it
// says what the pick does (pickNote, the Styles table's words). It defaults to
// No staging from a one-node source (SRC_1, SRC_2) and to the Staging box's
// first name from the group GRP_A. Blank needs no follow: the line names a
// changed source, and a staging picked as STG_1 stays. The mode is found by
// its card's name.
async function pinFirstStyleNoStaging() {
    L.push('', '## Setup › First style on Press A: a 2-Robot Swap with no staging');
    const page = await T.openPage(pressA(c => {
        NO_FLOW(c);
        c.routing.push({ core_node_name: 'SRC_2', role: 'source', sequence: 3 });
    }, NOT_RUN));
    page.click('root', { act: 'setup-style' });
    await page.settle();
    const labels = page.pd('M')().modeLabels();
    const two = Object.keys(labels).find(m => labels[m].replace('‑', '-') === '2-Robot Swap');
    const word = page.pd('M')().NO_STAGING;
    const html = () => page.root.innerHTML;
    const shown = key => T.decode((new RegExp('data-pick="' + key + '"><span class="t">([^<]*)</span>').exec(html()) || [])[1] || '');
    const note = key => T.decode((new RegExp('data-pick="' + key + '"><span class="t">[^<]*</span><i class="car"></i></button></div>' +
        '(?:<p class="pd-fsnote">([^<]*)</p>)?').exec(html()) || [])[1] || '');
    const rows = async () => {
        page.click('root', { act: 'fs-pick', pick: 'staging' });
        await page.settle();
        const out = (page.byId('pd-pop') ? page.byId('pd-pop').querySelectorAll('.picker-row') : [])
            .map(r => r.getAttribute('data-value') + '=' + T.text(r.innerHTML));
        return out;
    };
    const now = () => (page.S.model.cells[page.S.firstStyle.cur] || {}).staging || '';
    const pick = async (key, v) => {
        page.click('root', { act: 'fs-pick', pick: key });
        await page.settle();
        T.pickerRow(page, 'pd-pop', v);
        await page.settle();
    };
    page.click('root', { act: 'fs-mode', mode: two });
    await page.settle();
    L.push('  from ' + shown('source') + ', Inbound staging reads ' + JSON.stringify(shown('staging')) + ' · ' + JSON.stringify(note('staging')));
    check('from a group, the pick is shown and defaults to the Staging box\'s first, STG_1', now() === 'STG_1' && shown('staging') === 'STG_1',
        'staging=' + JSON.stringify(now()) + ' shown ' + JSON.stringify(shown('staging')));
    const offered = await rows();
    L.push('  Inbound staging offers: ' + offered.join(' · '));
    check('NO_STAGING comes first, storing blank', (offered[0] || '') === '-=' + word, offered.join(' · '));
    await pick('source', 'SRC_1');
    L.push('  from ' + shown('source') + ', Inbound staging reads ' + JSON.stringify(shown('staging')) + ' · ' + JSON.stringify(note('staging')));
    check('from SRC_1, one node, it defaults to No staging, blank, and the line under it says the robot waits at SRC_1',
        now() === '' && shown('staging') === word && note('staging').indexOf('waits under the new bin at SRC_1.') > 0,
        'staging=' + JSON.stringify(now()));
    await pick('source', 'SRC_2');
    check('the source moved to SRC_2: still blank, and the line names SRC_2', now() === '' &&
        note('staging').indexOf('at SRC_2.') > 0, 'staging=' + JSON.stringify(now()) + ' ' + JSON.stringify(note('staging')));
    await pick('staging', 'STG_1');
    L.push('  picked STG_1: ' + JSON.stringify(note('staging')));
    check('a staging picked as STG_1 says where the cart waits', now() === 'STG_1' &&
        note('staging') === 'Staging STG_1: the new bin is carried to STG_1 and waits there.', JSON.stringify(note('staging')));
    await pick('source', 'SRC_1');
    check('and stays when the source moves to SRC_1', now() === 'STG_1', 'staging=' + JSON.stringify(now()));
    await pick('staging', '-');
    check('No staging picked again: blank, the pick reads ' + JSON.stringify(shown('staging')), now() === '' && shown('staging') === word,
        'staging=' + JSON.stringify(now()));
}

// A 1-ROBOT SWAP MAY RUN WITH NO STAGING (brief M answer 2): both its
// stagings blank, one robot takes the old bin out first, then brings the new
// one from the source. A new 1-Robot line opens with both stagings, the
// Staging box's first and next (its usual shape); No staging from either pick
// blanks both, and the line under the picks says the direct trip once. A
// staging picked beside a blank is the save's refusal (pairRefusal), on the
// bar and under the blank pick, Done off. The preview's warning, answered here
// in the server's words (domain noStagingWarning), is said once on First
// style, under the picks, as the no-partner warning is (pinFirstStyleNote);
// the Styles bar's note keeps it. With no source, No staging is the save's
// refusal by name.
async function pinFirstStyleOneRobot() {
    L.push('', '## Setup › First style on Press A: a 1-Robot Swap with No staging');
    const warned = 'POS_A1 has no staging: one robot takes the old bin out first, then brings the new one, so the line stands bare longer';
    const open = async edit => {
        let one = '';
        const o = pressA(c => { NO_FLOW(c); if (edit) edit(c); }, NOT_RUN);
        const base = o.extra;
        o.extra = (m, u, b) => {
            const body = typeof b === 'string' ? JSON.parse(b) : b;
            const c = ((body && body.cells) || []).find(x => x.core_node_name === 'POS_A1') || {};
            if (m === 'POST' && /\/flow\/preview$/.test(u.split('?')[0]) && one && c.swap_mode === one &&
                !c.inbound_staging && !c.outbound_staging && c.inbound_source) {
                return { body: { fingerprint: 'fp-1r', order_count: 4, findings: [{ core_node_name: 'POS_A1', side: 'to',
                    field: 'inbound_staging', severity: 'warning', message: warned }] } };
            }
            return base(m, u, b);
        };
        const page = await T.openPage(o);
        one = stagingMode(page);
        page.click('root', { act: 'setup-style' });
        await page.settle();
        return page;
    };
    const tools = page => {
        const html = () => page.root.innerHTML;
        const shown = key => T.decode((new RegExp('data-pick="' + key + '"><span class="t">([^<]*)</span>').exec(html()) || [])[1] || '');
        const under = () => {
            const out = [];
            html().replace(/<p class="pd-fsnote">([\s\S]*?)<\/p>/g, (_, s) => out.push(T.decode(s)));
            return out;
        };
        const cell = () => page.S.model.cells[page.S.firstStyle.cur] || {};
        const rows = async key => {
            page.click('root', { act: 'fs-pick', pick: key });
            await page.settle();
            return (page.byId('pd-pop') ? page.byId('pd-pop').querySelectorAll('.picker-row') : [])
                .map(r => r.getAttribute('data-value') + '=' + T.text(r.innerHTML));
        };
        const pick = async (key, v) => {
            page.click('root', { act: 'fs-pick', pick: key });
            await page.settle();
            T.pickerRow(page, 'pd-pop', v);
            await page.settle();
        };
        const bar = () => T.text((/<div id="pd-bar" class="pd-fsbar">([\s\S]*?)<\/div>/.exec(html()) || [])[1] || '');
        const done = () => (/data-act="fs-done"( disabled)?>/.exec(html()) || [])[1] ? 'off' : 'on';
        const state = () => 'Inbound staging=' + JSON.stringify(shown('staging')) + ' · Outbound staging=' +
            JSON.stringify(shown('parkOld')) + ' · under the picks ' + JSON.stringify(under()) + ' · bar ' + JSON.stringify(bar()) +
            ' · Done ' + done();
        return { shown, under, cell, rows, pick, bar, done, state };
    };
    const page = await open();
    const t = tools(page);
    const word = page.pd('M')().NO_STAGING;
    const trip = word + ': one robot takes the old bin out first, then brings the new one from GRP_A, so the line stands empty longer.';
    L.push('  as it opens: ' + t.state());
    check('a new 1-Robot line opens with both stagings, the Staging box\'s first and next', t.cell().staging === 'STG_1' &&
        t.cell().parkOld === 'STG_2' && t.shown('staging') === 'STG_1' && t.shown('parkOld') === 'STG_2',
        JSON.stringify({ staging: t.cell().staging, parkOld: t.cell().parkOld }));
    const offered = { staging: await t.rows('staging'), parkOld: await t.rows('parkOld') };
    L.push('  Inbound staging offers: ' + offered.staging.join(' · ') + ' · Outbound staging offers: ' + offered.parkOld.join(' · '));
    check('both picks offer No staging first', offered.staging[0] === '-=' + word && offered.parkOld[0] === '-=' + word,
        JSON.stringify(offered));
    await t.pick('parkOld', '-');
    L.push('  No staging picked from Outbound staging: ' + t.state());
    check('No staging from one pick blanks both, and both picks read it', t.cell().staging === '' && t.cell().parkOld === '' &&
        t.shown('staging') === word && t.shown('parkOld') === word,
        JSON.stringify({ staging: t.cell().staging, parkOld: t.cell().parkOld }));
    check('the line under the picks names the direct trip, once', t.under().length === 1 && t.under()[0] === trip,
        JSON.stringify(t.under()));
    const stylesNote = () => {
        const d = page.pd('M')().bar(page.S.model).detail || '';
        return d.indexOf(' · note: ') < 0 ? '' : d.slice(d.indexOf(' · note: ') + 1);
    };
    L.push('  the preview\'s warning: the ready line ' + JSON.stringify(t.bar()) + ' · the Styles bar\'s note ' + JSON.stringify(stylesNote()));
    check('the save\'s No staging warning is said once on First style, under the picks, not on the ready line; the Styles ' +
        'bar\'s note keeps it', t.bar().indexOf('Ready: ') === 0 && t.bar().indexOf('has no staging') < 0 &&
        stylesNote().indexOf(warned) >= 0, JSON.stringify({ step: t.bar(), styles: stylesNote() }));
    await t.pick('staging', 'STG_3');
    L.push('  then STG_3 picked as Inbound staging: ' + t.state());
    // Every position not opened yet runs as POS_A1 (firstEff), so each is one
    // to fix.
    const refusal = '1‑Robot Swap requires outbound staging, or neither staging (No staging)';
    check('a staging picked beside a blank is the save\'s refusal: on the bar, under the blank pick, and Done is off',
        t.cell().staging === 'STG_3' && t.cell().parkOld === '' && t.shown('parkOld') === 'pick one' &&
        t.under().indexOf(refusal) >= 0 && /^\d+ to fix/.test(t.bar()) && t.bar().indexOf(refusal) > 0 && t.done() === 'off',
        t.state());
    await t.pick('staging', '-');
    check('No staging picked again blanks both', t.cell().staging === '' && t.cell().parkOld === '', t.state());
    const lone = await open(c => { c.routing = c.routing.filter(r => r.role !== 'source'); });
    const u = tools(lone);
    await u.pick('staging', '-');
    L.push('  no Inbound box, No staging: ' + u.state());
    const named = '1‑Robot Swap requires an inbound source with No staging: one robot takes the old bin out, then fetches the new one from it';
    check('No staging with no inbound source is the save\'s refusal by name, on the bar and under the picks, Done off',
        u.cell().staging === '' && u.cell().parkOld === '' && !u.cell().source && u.under().indexOf(named) >= 0 &&
        u.bar().indexOf(named) > 0 && u.done() === 'off', u.state());
}

// THE SERVER'S WARNINGS ARE THE STEP'S NOTE (brief J J4). The Styles bar
// names a saveable flow's warnings after its line (composer-model bar,
// "· note:"); First style's ready line names the server's the same way and
// leaves out the composer's own: the staging spot a fresh draft's positions
// share is the step's default, not a choice the engineer made. The setup
// check's note (check "setup_check", the word TestPreviewFlow_TheSetupCheck
// pins on the engine's side) is drawn apart from that note line, in the bar's
// warning style (.pd-cnt.warn), on both surfaces (brief J decision 5). The
// no-partner warning is said once on First style, under the partner pick
// (pickNote's NO_PARTNER sentence), and not again on the ready line (the
// owner, brief J decision 4); the Styles bar keeps it. A warning blocks
// nothing. The preview's warnings are answered here, in the server's words
// for a one-node Sequential A/B line through one home.
async function pinFirstStyleNote() {
    L.push('', "## Setup › First style on Press A: a ready flow's warnings on its bar");
    const said = "POS_A1's old bin goes back to SRC_1, which still holds the next bin, and that loader has no " +
        'buffer and no second home for PART-1. Each swap waits until someone frees a spot';
    const lone = 'POS_A1 has no partner: one node, empty from each lift until the next bin is set down';
    let warn = false;
    const o = pressA(NO_FLOW, NOT_RUN);
    const base = o.extra;
    o.extra = (m, u) => (warn && m === 'POST' && /\/flow\/preview$/.test(u.split('?')[0])
        ? { body: { fingerprint: 'fp-note', order_count: 4, findings: [{ core_node_name: 'POS_A1', side: 'to',
            field: 'outbound_destination', severity: 'warning', check: 'setup_check', message: said }, { core_node_name: 'POS_A1',
            side: 'to', field: 'paired_core_node', severity: 'warning', message: lone }] } }
        : base(m, u));
    const page = await T.openPage(o);
    page.click('root', { act: 'setup-style' });
    await page.settle();
    const bar = () => T.text((/<div id="pd-bar" class="pd-fsbar">([\s\S]*?)<\/div>/.exec(page.root.innerHTML) || [])[1] || '');
    // The Styles bar's note for the same draft: its detail from " · note: ".
    const stylesNote = () => {
        const d = page.pd('M')().bar(page.S.model).detail || '';
        return d.indexOf(' · note: ') < 0 ? '' : d.slice(d.indexOf(' · note: ') + 1);
    };
    L.push('  as it opens: "' + bar() + '" · the Styles bar\'s note: "' + stylesNote() + '"');
    check("as it opens, the ready line has no note: the staging spots the draft shares are the Styles bar's note only",
        /^Ready: [^·]*\.$/.test(bar()) && stylesNote().indexOf('is staged at by') > 0, JSON.stringify({ step: bar(), styles: stylesNote() }));
    warn = true;
    const labels = page.pd('M')().modeLabels();
    const seq = Object.keys(labels).find(m => labels[m] === 'Sequential A/B');
    page.click('root', { act: 'fs-mode', mode: seq });
    await page.settle();
    const warned = () => {
        const html = (/<div id="pd-bar" class="pd-fsbar">([\s\S]*?)<\/div>/.exec(page.root.innerHTML) || [])[1] || '';
        const m = /<span class="pd-cnt warn"><i><\/i>([\s\S]*?)<\/span>/.exec(html);
        return m ? T.text(m[1]) : '';
    };
    L.push("  the preview's warning: \"" + bar() + '" · in the warning style: "' + warned() + '"');
    check("the setup check's note is on the ready line in the bar's warning style, not in a note line; the Styles bar " +
        'takes it from setupNotes, not its note line', bar().indexOf('Ready: ') === 0 && warned() === said &&
        bar().indexOf('· note: ') < 0 && stylesNote().indexOf(said) < 0 &&
        page.pd('M')().setupNotes(page.S.model).join('|') === said,
        JSON.stringify({ step: bar(), warned: warned(), styles: stylesNote() }));
    // The bar is a flex row that centres its children: a green dot of its own
    // was drawn halfway down the warning under "Ready" (report J's nit). The
    // harness draws nothing, so this pins the markup that keeps the dot on its
    // word: one box, the dot first, then "Ready:".
    const barHTML = (/<div id="pd-bar" class="pd-fsbar">([\s\S]*?)<\/div>/.exec(page.root.innerHTML) || [])[1] || '';
    check('the green dot is on the Ready line: the bar holds one box, the dot first in it, then "Ready:"',
        /^<span><i class="pd-cnt ok"><i><\/i><\/i> Ready: /.test(barHTML), barHTML);
    const under = [];
    page.root.innerHTML.replace(/<p class="pd-fsnote">([\s\S]*?)<\/p>/g, (_, s) => under.push(T.text(s)));
    const pickSaid = page.pd('M')().pickNote({ mode: seq }, 'paired');
    L.push('  open: ' + page.S.firstStyle.cur + ' · under its picks: ' + JSON.stringify(under));
    check('the no-partner warning is said once on First style: under ' + page.S.firstStyle.cur + "'s partner pick, " +
        "not on the ready line; the Styles bar's note keeps it", page.S.firstStyle.cur === 'POS_A1' &&
        under.indexOf(pickSaid) >= 0 && bar().indexOf('no partner') < 0 && stylesNote().indexOf(lone) > 0,
        JSON.stringify({ step: bar(), under: under, styles: stylesNote() }));
}

// ROUND 11'S FINDING: the Styles screen refused saves the server takes. The
// preview reports two errors SaveFlow does not check, a part with no position
// and a position the planner cannot plan from the running style, each marked
// check "start" (domain FindingStartCheck): the bar still counts it, and Save
// waits only on what the save itself refuses (composer-model saveRefusals).
async function pinStylesSaveWaitsOnTheSave() {
    L.push('', '## Styles › Save: an error only START refuses is on the bar and blocks no save');
    let finding = null;
    const o = pressA();
    const base = o.extra;
    o.extra = (m, u) => (finding && m === 'POST' && /\/flow\/preview$/.test(u.split('?')[0])
        ? { body: { fingerprint: 'fp-save', order_count: 3, findings: [finding] } }
        : base(m, u));
    const page = await T.openPage(o);
    const head = () => T.text((/<div class="h[^"]*">([\s\S]*?)<\/div>/.exec((page.byId('pd-bar') || {}).innerHTML || '') || [])[1] || '');
    const save = () => page.root.querySelector('[data-act="save"]');
    const saveState = () => (save() ? (save().disabled ? 'disabled' : 'enabled') : 'absent');
    finding = { core_node_name: 'POS_A1', side: 'to', field: 'inbound_source', severity: 'error',
        message: 'POS_A1 needs an inbound source' };
    await T.DRIVE.flowEdit.drive(page);
    L.push("  the validator's error: bar \"" + head() + '", Save ' + saveState());
    check("the validator's error, which the save refuses, disables Save", saveState() === 'disabled' &&
        head().indexOf('1 to fix') === 0, JSON.stringify({ bar: head(), save: saveState() }));
    finding = { core_node_name: 'POS_A1', side: 'to', field: 'inbound_source', severity: 'error', check: 'start',
        message: 'POS_A1: the changeover cannot be planned' };
    page.pd('schedulePreview')();
    await page.settle();
    L.push('  an error only START refuses: bar "' + head() + '", Save ' + saveState());
    check('an error only START refuses stays on the bar and leaves Save enabled', saveState() === 'enabled' &&
        head().indexOf('1 to fix') === 0, JSON.stringify({ bar: head(), save: saveState() }));
}

async function run(t) {
    T = t;
    T.setCurrent('cold-start.txt');
    L.push('# The cold start (brief U2): the U2 bugs, then the Setup tab, the tabs, the rail, New style and',
        '# Add a position. "ok" is what must hold; "BUG" is a bug back.');
    await bugStagingDefault();
    await bugDraftBar();
    await bugDraftBack();
    await bugDraftLeave();
    await bugDeadEnd();
    await bugDeadEndSlot();
    await bugNothingBelow();
    await bugHmiNoRecipe();
    await pinStyleFirst();
    await pinSetup();
    await pinFirstStyle();
    await pinFirstStylePartner();
    await pinFirstStyleRepick();
    await pinFirstStyleNoStaging();
    await pinFirstStyleOneRobot();
    await pinFirstStyleNote();
    await pinStylesSaveWaitsOnTheSave();
    await pinEditProcess();
    await pinAddProcess();
    T.out['cold-start.txt'] = L.join('\n') + '\n';
}

module.exports = { run };
