// nodes-group.js is a node group's pop-up on the Nodes page (#group-modal): one
// settings page (shared/settings.js settingsPage) in a wide modal, its sections
// in this order: General, Nodes, Lanes, Cart order, Kanban, Contents, then the
// foot bar. It reads the group once (GET
// /api/nodegroup/layout) and writes through three doors, each only when its
// part changed: the layout (POST /api/nodegroup/layout, with the version read),
// the kanban (POST /api/nodes/kanban/save, nodes-kanban.js saveKanban) and the
// rest (POST /api/nodegroup/settings, only the fields changed). An untouched
// Save sends nothing (its button is off until something changed), and nothing
// reloads the page: the group's card is drawn again from the read that follows
// a save (the nodegroup:changed event, nodes-supermarket.js).
// PIN: TestJSUnits (nodes-group.popup.test.js)

import { escapeHtml } from '/static/shared/dom.js';
import { confirm as uiConfirm, openLayer, closeLayer, showModal, hideModal } from '/static/shared/layer.js';
import { toast } from '/static/shared/notice.js';
import { send } from '/static/shared/http.js';
import { settingsPage } from '/static/shared/settings.js';
import { createPicker } from '/static/shared/picker.js';
import { kanbanDraft, overflowRows, renderKanbanSection, renderKeeperLevels, saveKanban } from '/static/pages/nodes-kanban.js';
import { noRouteWords, openLaneForm, openWaitSpots, placePop, showGroupOnMap } from '/static/pages/nodes-group-map.js';

// The screen's words for the stored algorithm codes (dispatch/binresolver
// group_resolver.go RetrieveFIFO, RetrieveCOST, RetrieveFAVL, StoreLKND,
// StoreDPTH). The first of each is what a group with none stored runs
// (binresolver's default), so it is what is shown for none.
const RETRIEVE = [['FIFO', 'Oldest first'], ['COST', 'Oldest it can reach'], ['FAVL', 'First available']];
const STORE = [['LKND', 'Next to the same part'], ['DPTH', 'Fill from the back']];
// EMPTY_OUT is how an empty cart is chosen here: the height wanted first (a
// known count, at least the want, then the nearest height), then the easiest
// to reach (store/bins/bins.go rankedEmptyOrder, AccessibleEmptyOrder).
const EMPTY_OUT = 'Right height, then easiest to reach.';
// A lane's slots are taken from the front and filled from the back: depth 1
// is the front (store/nodes/lanes.go ListLaneSlots orders a lane's slots by
// depth, front first; FindStoreSlotInLane stores into the deepest it may).
const LANE_OUT = 'From the front of the lane.';
const LANE_IN = 'To the back of the lane.';

// G is the open pop-up: the group, the read, the draft and the settings page.
// opens counts the opens; an answer asked under an older one is dropped.
let G = null;
let opens = 0;

function pageData() {
    const d = document.getElementById('page-data');
    return d ? d.dataset : {};
}
function pageList(raw) {
    try { return JSON.parse(raw || '[]') || []; } catch (e) { return []; }
}
function clone(v) { return JSON.parse(JSON.stringify(v)); }
function same(a, b) { return JSON.stringify(a) === JSON.stringify(b); }
function tileOf(id) { return document.querySelector('.node-tile[data-id="' + id + '"]'); }
function binTypes() {
    return pageList(pageData().binTypes).map((b) => ({ id: Number(b.id), code: b.code }));
}
function stationList() {
    return pageList(pageData().edges).map((e) => ({ id: e.station_uid, label: e.display_name || e.station_uid }));
}

// settingsOf is the settings door's half of a read, each value as the screen
// shows it: an algorithm none is stored for reads as the one that runs.
function settingsOf(g) {
    return {
        display_name: g.display_name || '',
        enabled: g.enabled !== false,
        station_mode: g.station_mode || 'all',
        stations: (g.stations || []).slice(),
        bin_type_mode: g.bin_type_mode || 'all',
        bin_type_ids: (g.bin_type_ids || []).map(Number),
        retrieve_algorithm: g.retrieve_algorithm || RETRIEVE[0][0],
        store_algorithm: g.store_algorithm || STORE[0][0],
        resolve_around: g.resolve_around === 'on' ? 'on' : 'off',
        overflow: g.overflow || '',
    };
}

// layoutOf is the layout door's half: the direct nodes, the lanes front to
// back, the waiting spots.
function layoutOf(read) {
    return {
        direct: (read.direct || []).map((n) => Number(n.id)),
        lanes: (read.lanes || []).map((l) => ({ id: Number(l.id), name: l.name, slots: (l.slots || []).map((s) => Number(s.id)) })),
        wait_points: (read.wait_points || []).slice(),
    };
}

// oneLane is a group that is one lane and nothing else: it holds one bin type
// and has no cart order to choose.
function oneLane(layout) { return layout.lanes.length === 1 && layout.direct.length === 0; }

// openGroupModal opens the pop-up for a group's tile and reads the group.
// PIN: TestJSUnits (nodes-group.popup.test.js, "open reads the group once")
export function openGroupModal(tile) {
    if (!tile || !tile.dataset) return;
    const id = Number(tile.dataset.id);
    const mine = ++opens;
    parkKanban();
    renderKanbanSection(false, 0);
    const body = document.getElementById('group-modal-body');
    body.innerHTML = '';
    // root is this open's own element: the settings page and the clicks bind
    // to it, so nothing an earlier open bound reaches this one.
    const root = document.createElement('div');
    root.className = 'grp-root';
    body.appendChild(root);
    root.appendChild(line('set-dim', 'Reading ' + tile.dataset.name + '…'));
    G = { id, name: tile.dataset.name, mine, page: null, read: null, root };
    G.layer = showModal('group-modal', { onClose: () => { if (G && G.mine === mine) G = null; } });
    send('GET', '/api/nodegroup/layout?id=' + id, null, { notice: false }).then((res) => {
        if (!G || G.mine !== mine) return;
        if (!res.ok || !res.body || !res.body.group) {
            root.innerHTML = '';
            root.appendChild(line('form-error', 'Could not read this group: ' + (res.error || 'no answer') + ' Close and reopen.'));
            return;
        }
        build(res.body);
    });
}

function line(cls, text) {
    const d = document.createElement('div');
    d.className = cls;
    d.textContent = text;
    return d;
}

// build draws the pop-up from a read and binds its settings page.
function build(read) {
    const body = G.root;
    G.read = read;
    G.version = read.version;
    G.nodes = {};
    (read.direct || []).forEach((n) => { G.nodes[n.id] = n; });
    (read.lanes || []).forEach((l) => (l.slots || []).forEach((s) => { G.nodes[s.id] = s; }));
    G.base = { settings: settingsOf(read.group), layout: layoutOf(read) };
    G.draft = clone(G.base);
    G.kanbanOpen = false;
    body.innerHTML = '';
    ['head', 'general', 'nodes', 'lanes', 'order', 'kanban', 'contents'].forEach((k) => {
        const part = document.createElement('div');
        part.dataset.grp = k;
        body.appendChild(part);
    });
    const bar = document.createElement('div');
    bar.className = 'set-savebar';
    bar.innerHTML = '<button type="button" class="set-btn danger" data-gs="delete">Delete group…</button>'
        + '<span class="prov">No unsaved changes</span>'
        + '<button type="button" class="set-btn quiet" data-set="discard">Discard</button>'
        + '<button type="button" class="set-btn primary" data-set="save">Save</button>';
    body.appendChild(bar);
    const pop = document.createElement('div');
    pop.className = 'grp-pop';
    pop.hidden = true;
    body.appendChild(pop);
    G.pop = pop;
    wire(body);
    draw();
    G.page = settingsPage(body, {
        stopOnFailure: true,
        afterSave: afterSave,
        sections: {
            layout: { label: 'Layout', read: () => clone(G.draft.layout), write: (v) => { G.draft.layout = clone(v); draw(); }, save: saveLayout },
            settings: { label: 'Settings', read: () => clone(G.draft.settings), write: (v) => { G.draft.settings = clone(v); draw(); }, save: saveSettings },
            kanban: { label: 'Kanban', read: () => (G.kanbanOpen ? kanbanDraft() : null), write: () => openKanban(), save: saveKanbanPart },
        },
    });
    sync();
    if (G.layer) G.layer.markClean();
}

// wire binds the open's clicks and typing to its root.
function wire(body) {
    body.addEventListener('click', onClick);
    body.addEventListener('input', onInput);
    body.addEventListener('click', () => Promise.resolve().then(sync));
    body.addEventListener('input', () => Promise.resolve().then(sync));
    body.addEventListener('change', () => Promise.resolve().then(sync));
}

// sync marks the pop-up as holding work while any section is dirty, so a
// backdrop click or Escape asks before it discards (layer.js data-dirty).
function sync() {
    if (!G || !G.page) return;
    G.page.update();
    const bar = G.root.querySelector('.set-savebar');
    if (!bar) return;
    if (G.page.isDirty()) bar.setAttribute('data-dirty', '');
    else bar.removeAttribute('data-dirty');
}

// draw puts the draft on screen, every part but the kanban editor, which
// keeps its own fields.
function draw() {
    const part = (k) => G.root.querySelector('[data-grp="' + k + '"]');
    part('head').innerHTML = headHTML();
    part('general').innerHTML = generalHTML();
    part('nodes').innerHTML = nodesHTML();
    part('lanes').innerHTML = lanesHTML();
    part('order').innerHTML = orderHTML();
    drawKanbanHead();
    part('contents').innerHTML = contentsHTML();
}

function sect(title, count, warn, buttons) {
    return '<div class="set-sect"><h2>' + escapeHtml(title) + '</h2>'
        + (count ? '<span class="set-cnt' + (warn ? ' warn' : '') + '"><i></i>' + escapeHtml(count) + '</span>' : '')
        + '<span class="set-spacer"></span>' + (buttons || '') + '</div>';
}
function fld(label, small, value, attrs) {
    return '<div class="set-fld"' + (attrs || '') + '><label>' + escapeHtml(label) + (small ? '<small>' + escapeHtml(small) + '</small>' : '')
        + '</label><div class="v">' + value + '</div></div>';
}
function btn(gs, text, cls, extra) {
    return '<button type="button" class="set-btn' + (cls ? ' ' + cls : '') + '" data-gs="' + gs + '"' + (extra || '') + '>' + escapeHtml(text) + '</button>';
}

// IN_USE_OFF is what Off on the In use switch does, said under it, on or off,
// by the group's kind (inUseOff). A kanban with a level: the keeper stops at a
// group that is off (store.KanbanPictureRow Live, engine
// KanbanKeeper.tickKanban), and the push chooser skips it. Any other group:
// Request Move to it is refused (plan.ChooseMove); a move sent as an order
// request is not. Either way, an order aimed at one of its slots does not read
// the group's flag.
// PIN: TestKanbanKeeper_AGroupNotInUseAsksAndMovesNothing (the keeper),
// TestBinMove_AGroupNotInUseIsRefusedInItsScreensWords (Request Move),
// TestGroupNotInUse_OrdersToItsSlotsStillRun (orders to its slots)
// PIN: TestJSUnits (nodes-group.popup.test.js, "the In use switch")
const IN_USE_OFF = {
    kanban: 'Off: Core stops kanban refills here. Orders to its slots still run.',
    other: 'Off: Request Move to this group is refused. Orders to its slots still run.',
};

// inUseOff is the In use line for the group read: the kanban's when it
// declares a level (kanban.state is neither "off" nor "no level set": the
// keeper and the push chooser act only on one), else the other.
function inUseOff() {
    const state = (G.read.kanban && G.read.kanban.state) || 'off';
    return state === 'off' || state === 'no level set' ? IN_USE_OFF.other : IN_USE_OFF.kanban;
}

function headHTML() {
    const s = G.draft.settings;
    return '<div class="grp-head"><h2>' + escapeHtml(G.name) + '</h2>'
        + '<input type="text" class="set-inp mid" data-gs-field="display_name" maxlength="120" autocomplete="off"'
        + ' value="' + escapeHtml(s.display_name) + '" data-was="' + escapeHtml(G.base.settings.display_name) + '" placeholder="Display name" aria-label="Display name">'
        + '<span class="set-spacer"></span><span class="grp-inuse"><span class="grp-inuse-row"><span class="set-dim">In use</span>'
        + '<button type="button" class="set-chk' + (s.enabled ? ' on' : '') + '" data-gs="enabled" aria-label="In use" aria-pressed="' + s.enabled + '"></button></span>'
        + '<small>' + escapeHtml(inUseOff()) + '</small></span>'
        + '<button type="button" class="modal-close" data-gs="close" aria-label="Close">&times;</button></div>';
}

function stationsLabel(s) {
    if (s.station_mode === 'none') return 'Core only';
    if (s.station_mode !== 'specific') return 'Any station';
    if (!s.stations.length) return 'No station';
    const all = stationList();
    const name = (id) => { const x = all.find((e) => e.id === id); return x ? x.label : id; };
    return s.stations.length <= 2 ? s.stations.map(name).join(', ') : s.stations.length + ' stations';
}

function codeOf(id) {
    const b = binTypes().find((x) => x.id === Number(id));
    return b ? b.code : '#' + id;
}

function generalHTML() {
    const s = G.draft.settings;
    let h = sect('General');
    h += fld('Stations', 'Which stations may order from this group.', btn('stations', stationsLabel(s) + ' ▾'));
    let bins;
    if (oneLane(G.draft.layout)) {
        const one = s.bin_type_mode === 'specific' && s.bin_type_ids.length === 1 ? codeOf(s.bin_type_ids[0])
            : s.bin_type_mode === 'specific' && s.bin_type_ids.length ? s.bin_type_ids.length + ' bin types' : 'Any bin type';
        bins = btn('bintype', one + ' ▾') + '<span class="set-dim">One lane holds one bin type.</span>';
    } else if (s.bin_type_mode === 'specific' && s.bin_type_ids.length) {
        // The types held, each with its ×; the last one taken off leaves any.
        bins = s.bin_type_ids.map((id) => '<span class="set-chip">' + escapeHtml(codeOf(id))
            + ' <button type="button" class="set-chip-x" data-gs="unbin" data-id="' + id + '" aria-label="Remove ' + escapeHtml(codeOf(id)) + '">&times;</button></span>').join('')
            + btn('bins', 'Add…');
    } else {
        bins = btn('bins', 'Any bin type ▾');
    }
    h += fld('Bin types', 'What this group holds.', bins);
    // A plain group's overflow; a kanban has none (service.KanbanSave Overflow).
    // A stored group no longer on the page still names the button.
    if (G.read.kanban && G.read.kanban.state === 'off') {
        h += fld('Overflow', 'Where a cart goes when this group has no slot for it.', btn('overflow', (s.overflow || NO_OVERFLOW) + ' ▾'));
    }
    return h;
}

// tileHTML is a node drawn as the page's tile is, with its depth when it is a
// lane slot.
function tileHTML(id, depth) {
    const n = G.nodes[id] || { name: '#' + id };
    const page = tileOf(id);
    const cls = page ? String(page.className).split(/\s+/).filter((c) => /^tile-/.test(c) && c !== 'tile-synthetic') : [];
    return '<div class="node-tile' + (cls.length ? ' ' + cls.join(' ') : '') + '" title="' + escapeHtml(n.name) + '">'
        + '<div class="tile-text"><span class="tile-loc">' + escapeHtml(n.display_name || n.name) + '</span></div>'
        + (depth ? '<span class="slot-depth">' + depth + '</span>' : '') + '</div>';
}

function nodesHTML() {
    const d = G.draft.layout.direct;
    if (!d.length) return '';
    return sect('Nodes', d.length + ' separate spot' + (d.length === 1 ? '' : 's'))
        + '<div class="grp-rail-box"><div class="smkt-lane-slots grp-direct">' + d.map((id) => tileHTML(id)).join('') + '</div></div>';
}

function railHTML(slots) {
    return '<div class="grp-rail"><span class="set-dim">Front</span><div class="smkt-lane-slots">'
        + slots.map((id, i) => tileHTML(id, i + 1)).join('') + '</div><span class="set-dim">Back</span></div>';
}

function mapOf() { return G.read.map || { synced: false, line: '', lanes: [], spots_missing: [] }; }

// lanesCount is the Lanes title: how many, and what the map says when it
// disagrees or could not be asked. A waiting spot the map lacks is said with
// lanes or none, as the card's mark says it; one Core finds no route from to a
// lane's way in (map.spots_no_route, checked only against a lane) is said with
// lanes: to the lane when Core read one, to a lane when it read several.
// PIN: TestJSUnits (nodes-group.popup.test.js, "a waiting spot the map lacks",
// "a waiting spot with no route to the lane")
function lanesCount() {
    const L = G.draft.layout.lanes, m = mapOf();
    if (!L.length) {
        if (!m.synced) return ['none · no map synced, layout not checked', true];
        const t = ['none'];
        if (m.suggest) t.push('map shows one row');
        if ((m.spots_missing || []).length) t.push('waiting spot not on map');
        return [t.join(' · '), t.length > 1];
    }
    const slots = L.reduce((n, l) => n + l.slots.length, 0);
    let t = L.length + ' lane' + (L.length === 1 ? '' : 's') + ' · ' + slots + ' slot' + (slots === 1 ? '' : 's');
    let warn = false;
    if (!m.synced) { t += ' · no map synced, layout not checked'; warn = true; }
    else if ((m.lanes || []).some((x) => x.differs)) { t += ' · map differs'; warn = true; }
    if ((m.spots_missing || []).length) { t += ' · waiting spot not on map'; warn = true; }
    if ((m.spots_no_route || []).length) { t += ' · waiting spot has ' + noRouteWords((m.lanes || []).length); warn = true; }
    return [t, warn];
}

function lanesHTML() {
    const L = G.draft.layout.lanes, m = mapOf();
    const c = lanesCount();
    let h = sect('Lanes', c[0], c[1]);
    L.forEach((l, i) => {
        h += '<div class="grp-lane"><div class="set-dim grp-lane-name">' + escapeHtml(l.name || 'New lane')
            + (L.length > 1 ? ' ' + btn('reverse', 'Reverse', 'quiet', ' data-lane="' + i + '"') + btn('unlane', 'Remove lane', 'quiet', ' data-lane="' + i + '"') : '')
            + '</div>' + railHTML(l.slots) + '</div>';
    });
    let buttons;
    if (!m.synced) {
        buttons = G.draft.layout.direct.length ? btn('addlane', 'Add a lane') : '';
    } else if (!L.length && m.suggest) {
        buttons = btn('makelane', 'Make it a lane', 'primary') + btn('showmap', 'Show on map');
    } else if (L.length === 1) {
        buttons = btn('showmap', 'Show on map') + btn('reverse', 'Reverse', '', ' data-lane="0"') + btn('unlane', 'Remove lane', 'quiet', ' data-lane="0"');
    } else {
        buttons = btn('showmap', 'Show on map') + (G.draft.layout.direct.length ? btn('addlane', 'Add a lane', 'quiet') : '');
    }
    h += fld('Map', m.synced ? (m.line || '') : 'Sync the map to check the layout.', buttons);
    const spots = G.draft.layout.wait_points;
    if (!m.synced) {
        h += fld('Waiting spots', 'Typed names are not checked until a map is synced.',
            '<input type="text" class="set-inp mid" data-gs-field="wait_typed" value="' + escapeHtml(spots.join(', '))
            + '" data-was="' + escapeHtml(G.base.layout.wait_points.join(', ')) + '" placeholder="Map point names" aria-label="Waiting spots">');
    } else if (L.length || spots.length || m.suggest) {
        h += fld('Waiting spots', L.length ? 'One per robot sent at once.' : 'Where robots wait for a lane.',
            '<span class="grp-spot-chips">' + spotChipsHTML(spots) + '</span>' + btn('spots', 'Add…'));
    }
    return h;
}

// spotChipsHTML is the waiting spots as chips, each with its ×, or None. A
// spot Core lists with no route to a lane's way in (map.spots_no_route, as the
// group was last read) is in the warning style; the screen reads the list.
// PIN: TestJSUnits (nodes-group.popup.test.js, "a waiting spot with no route to the lane")
function spotChipsHTML(spots) {
    if (!spots.length) return '<span class="grp-val">None</span>';
    const noRoute = new Set(mapOf().spots_no_route || []);
    return spots.map((n) => '<span class="set-chip' + (noRoute.has(n) ? ' warn' : '') + '">' + escapeHtml(n)
        + ' <button type="button" class="set-chip-x" data-gs="unspot" data-name="' + escapeHtml(n) + '" aria-label="Remove ' + escapeHtml(n) + '">&times;</button></span>').join('');
}

// drawSpotChips draws the waiting spots' chips again, and nothing else.
function drawSpotChips() {
    const box = G.root.querySelector('.grp-spot-chips');
    if (box) box.innerHTML = spotChipsHTML(G.draft.layout.wait_points);
}

function seg(gs, choices, on) {
    return '<div class="set-seg">' + choices.map((c) => '<button type="button" data-gs="' + gs + '" data-v="' + c[0] + '"'
        + (c[0] === on ? ' class="on"' : '') + '>' + escapeHtml(c[1]) + '</button>').join('') + '</div>';
}

function orderHTML() {
    const s = G.draft.settings, L = G.draft.layout;
    if (oneLane(L)) {
        return sect('Cart order', 'front first')
            + fld('Full carts out', '', '<span class="grp-val">' + LANE_OUT + '</span>')
            + fld('Putting away', '', '<span class="grp-val">' + LANE_IN + '</span>')
            + fld('Empty carts out', '', '<span class="grp-val">' + EMPTY_OUT + '</span>');
    }
    const word = (RETRIEVE.find((r) => r[0] === s.retrieve_algorithm) || ['', s.retrieve_algorithm])[1];
    let h = sect('Cart order', String(word).toLowerCase());
    h += fld('Full carts out', '', seg('retrieve', RETRIEVE, s.retrieve_algorithm));
    h += fld('Putting away', '', seg('store', STORE, s.store_algorithm));
    // Prefer a free lane is resolve-around: a choice among like-kind lanes, so
    // it is asked only where there are two lanes and like-kind put-away. Its
    // value is kept when it is not asked.
    if (L.lanes.length >= 2 && s.store_algorithm === 'LKND') {
        h += fld('Prefer a free lane', '', '<button type="button" class="set-chk' + (s.resolve_around === 'on' ? ' on' : '')
            + '" data-gs="resolve" aria-label="Prefer a free lane" aria-pressed="' + (s.resolve_around === 'on') + '"></button>');
    }
    h += fld('Empty carts out', '', '<span class="grp-val">' + EMPTY_OUT + '</span>');
    return h;
}

// The kanban part: its state in the title, and Set up… opening the editor
// (nodes.html #group-kanban-editor, nodes-kanban.js) under it.
function drawKanbanHead() {
    const part = G.root.querySelector('[data-grp="kanban"]');
    if (!part) return;
    let head = part.querySelector('.grp-kanban-head');
    if (!head) {
        head = document.createElement('div');
        head.className = 'grp-kanban-head';
        part.insertBefore(head, part.firstChild);
    }
    const state = (G.read.kanban && G.read.kanban.state) || 'off';
    head.innerHTML = sect('Kanban', state, state === 'no level set', G.kanbanOpen ? '' : btn('kanban', 'Set up…'));
}

// parkKanban takes the editor out of the body before it is cleared, so the
// next open finds it.
function parkKanban() {
    const ed = document.getElementById('group-kanban-editor');
    const home = document.getElementById('group-kanban-home');
    if (ed && home && ed.parentNode !== home) { ed.hidden = true; home.appendChild(ed); }
}

function openKanban() {
    const part = G.root.querySelector('[data-grp="kanban"]');
    const ed = document.getElementById('group-kanban-editor');
    if (!part || !ed) return;
    G.kanbanOpen = false;
    part.appendChild(ed);
    ed.hidden = false;
    const mine = G.mine;
    renderKeeperLevels(G.name, G.id);
    renderKanbanSection(true, G.id).then(() => {
        if (!G || G.mine !== mine) return;
        G.kanbanOpen = !!kanbanDraft();
        drawKanbanHead();
        if (G.page) G.page.rebase(['kanban']);
        sync();
    });
    drawKanbanHead();
}

function contentsHTML() {
    const ids = G.draft.layout.direct.concat(...G.draft.layout.lanes.map((l) => l.slots));
    const carts = ids.reduce((n, id) => { const t = tileOf(id); return n + (t ? Number(t.dataset.count || 0) : 0); }, 0);
    return sect('Contents', carts + ' cart' + (carts === 1 ? '' : 's'), false, carts ? btn('contents', 'Show', 'quiet') : '')
        + '<div class="grp-contents" hidden></div>';
}

// ── the clicks ────────────────────────────────────────────────────────────

function laneAt(el) { return G.draft.layout.lanes[Number(el.dataset.lane)]; }

function onClick(e) {
    const t = e.target && e.target.closest ? e.target.closest('[data-gs]') : null;
    if (!t || !G || !G.read) return;
    const s = G.draft.settings, L = G.draft.layout;
    switch (t.dataset.gs) {
        case 'close': closeModal(); return;
        case 'enabled': s.enabled = !s.enabled; break;
        case 'retrieve': s.retrieve_algorithm = t.dataset.v; break;
        case 'store': s.store_algorithm = t.dataset.v; break;
        case 'resolve': s.resolve_around = s.resolve_around === 'on' ? 'off' : 'on'; break;
        case 'unbin': {
            s.bin_type_ids = s.bin_type_ids.filter((x) => x !== Number(t.dataset.id));
            if (!s.bin_type_ids.length) s.bin_type_mode = 'all';
            break;
        }
        case 'unspot': L.wait_points = L.wait_points.filter((n) => n !== t.dataset.name); break;
        case 'reverse': laneAt(t).slots.reverse(); break;
        case 'unlane': {
            const l = laneAt(t);
            L.lanes = L.lanes.filter((x) => x !== l);
            L.direct = L.direct.concat(l.slots);
            break;
        }
        case 'bins': pickBins(t); return;
        case 'bintype': pickOneBin(t); return;
        case 'stations': pickStations(t); return;
        case 'overflow': pickOverflow(t); return;
        case 'spots': pickSpots(t); return;
        case 'makelane': case 'addlane': laneForm(); return;
        case 'showmap': showGroupOnMap(G.name, G.read, G.draft.layout); return;
        case 'kanban': openKanban(); return;
        case 'contents': showContents(t); return;
        case 'delete': deleteGroup(); return;
        default: return;
    }
    draw();
}

function onInput(e) {
    const f = e.target && e.target.dataset ? e.target.dataset.gsField : '';
    if (!f || !G || !G.read) return;
    if (f === 'display_name') G.draft.settings.display_name = e.target.value;
    if (f === 'wait_typed') G.draft.layout.wait_points = String(e.target.value).split(/[\s,]+/).filter(Boolean);
}

function closeModal() {
    hideModal('group-modal');
}

// ── the pickers, each in the pop-up's one popover ─────────────────────────

// popPick opens the shared picker in the popover under btn over rows; onDone
// gets the value as it closes (multi: the list ticked).
function popPick(btn, rows, opts, onDone) {
    const pop = G.pop;
    pop.className = 'grp-pop';
    pop.innerHTML = opts.head ? '<div class="grp-pop-head">' + opts.head + '</div>' : '';
    const host = document.createElement('div');
    pop.appendChild(host);
    let picker = null;
    openLayer(pop, { kind: 'popover', anchor: btn, focus: false, onClose: () => {
        if (picker) onDone(picker.value());
        pop.hidden = true;
        draw();
        sync();
    } });
    picker = createPicker(host, { rows: rows, multi: !!opts.multi, open: true, chips: false, selected: opts.selected,
        placeholder: opts.placeholder || '', empty: opts.empty ? () => opts.empty : undefined,
        onChange: opts.multi ? undefined : () => closeLayer(pop) });
    placePop(pop, btn);
    return picker;
}

function pickBins(btn) {
    const s = G.draft.settings;
    const rows = binTypes().map((b) => ({ value: String(b.id), label: b.code }));
    popPick(btn, rows, { multi: true, selected: s.bin_type_mode === 'specific' ? s.bin_type_ids.map(String) : [], placeholder: 'find a bin type' }, (v) => {
        const ids = (v || []).map(Number);
        s.bin_type_ids = ids;
        s.bin_type_mode = ids.length ? 'specific' : 'all';
    });
}

function pickOneBin(btn) {
    const s = G.draft.settings;
    const rows = binTypes().map((b) => ({ value: String(b.id), label: b.code }));
    popPick(btn, rows, { selected: s.bin_type_ids.length === 1 ? String(s.bin_type_ids[0]) : '', placeholder: 'find a bin type' }, (v) => {
        if (!v) return;
        s.bin_type_mode = 'specific';
        s.bin_type_ids = [Number(v)];
    });
}

// pickStations: any station, Core only, or the stations ticked.
function pickStations(btn) {
    const s = G.draft.settings;
    const rows = [{ value: '*all', label: 'Any station' }, { value: '*none', label: 'Core only', note: 'no station orders from here' }]
        .concat(stationList().map((e) => ({ value: e.id, label: e.label, section: 'Only these' })));
    const sel = s.station_mode === 'all' ? ['*all'] : s.station_mode === 'none' ? ['*none'] : s.stations.slice();
    popPick(btn, rows, { multi: true, selected: sel, placeholder: 'find a station' }, (v) => {
        const picked = (v || []).filter((x) => x !== '*all' && x !== '*none');
        const fresh = (v || []).filter((x) => sel.indexOf(x) < 0);
        if (fresh.indexOf('*all') >= 0 || !(v || []).length) { s.station_mode = 'all'; s.stations = []; }
        else if (fresh.indexOf('*none') >= 0) { s.station_mode = 'none'; s.stations = []; }
        else if (picked.length) { s.station_mode = 'specific'; s.stations = picked; }
    });
}

// NO_OVERFLOW is the Overflow choice that names no group, and the button's
// words with none stored.
const NO_OVERFLOW = 'No overflow';

// pickOverflow: no overflow, or one of the page's other groups
// (nodes-kanban.js overflowRows), in the popover Stations and Bin types open.
// PIN: TestJSUnits (nodes-group.popup.test.js, "Overflow, a plain group's")
function pickOverflow(btn) {
    const s = G.draft.settings;
    const rows = [{ value: '*none', label: NO_OVERFLOW }].concat(overflowRows(G.id));
    popPick(btn, rows, { selected: s.overflow || '*none', placeholder: 'find a group' }, (v) => {
        if (!v) return;
        s.overflow = v === '*none' ? '' : v;
    });
}

// pickSpots is the waiting-spot list (nodes-group-map.js openWaitSpots): the
// map's points nearest the way in first, each one Core refuses greyed with why.
// Each tick is a chip in the field at once, and the bar counts it; only the
// chips are drawn again, so the Add… the list hangs from stays put.
// PIN: TestJSUnits (nodes-group.popup.test.js, "a tick reaches the field")
function pickSpots(btn) {
    const L = G.draft.layout;
    const take = (names) => { L.wait_points = names; drawSpotChips(); sync(); };
    openWaitSpots(G.pop, btn, { groupID: G.id, picked: L.wait_points.slice(), lanes: L.lanes, read: G.read, onChange: take }, (names) => {
        G.pop.hidden = true;
        take(names);
    });
}

// laneForm opens Make it a lane over the pop-up. It writes through the layout
// door itself, against the version read, so it waits for the pop-up's own
// layout changes to be saved or discarded.
function laneForm() {
    if (!same(G.draft.layout, G.base.layout)) {
        toast('Save or discard the layout changes first.', 'warning');
        return;
    }
    const mine = G.mine;
    openLaneForm(G.id, G.read, () => {
        if (G && G.mine === mine) reread().catch((e) => toast(String(e && e.message || e), 'error'));
    });
}

function showContents(btn) {
    const box = G.root.querySelector('.grp-contents');
    if (!box) return;
    box.hidden = false;
    btn.disabled = true;
    const ids = G.draft.layout.direct.concat(...G.draft.layout.lanes.map((l) => l.slots))
        .filter((id) => { const t = tileOf(id); return t && Number(t.dataset.count || 0) > 0; });
    box.textContent = 'Reading…';
    Promise.all(ids.map((id) => send('GET', '/api/nodes/inventory?id=' + id, null, { notice: false }))).then((answers) => {
        const rows = [];
        answers.forEach((res, i) => {
            const n = G.nodes[ids[i]] || { name: '#' + ids[i] };
            if (!res.ok) { rows.push('<tr><td>' + escapeHtml(n.name) + '</td><td colspan="3">' + escapeHtml(res.error) + '</td></tr>'); return; }
            (res.body || []).forEach((b) => rows.push('<tr><td>' + escapeHtml(n.display_name || n.name) + '</td><td>' + escapeHtml(b.label || 'Bin #' + b.id)
                + '</td><td>' + escapeHtml(b.bin_type_code || '-') + '</td><td>' + escapeHtml(b.payload_code || 'empty') + '</td></tr>'));
        });
        box.innerHTML = '<table class="grp-contents-table"><thead><tr><th>Node</th><th>Bin</th><th>Type</th><th>Contents</th></tr></thead><tbody>'
            + rows.join('') + '</tbody></table>';
    });
}

// deleteGroup deletes the group after its "cannot be undone" confirm. What a
// forced delete would also do (drop a kanban's source lanes, fail the orders
// that take from the group, or both, in the door's one line) is asked once
// (postAsking, DELETE_ASK); on no nothing more is sent.
// PIN: TestJSUnits (nodes-group.popup.test.js, "Delete group…: a refusal
// force overrides is asked once")
async function deleteGroup() {
    if (!await uiConfirm('Delete group "' + G.name + '"? This cannot be undone.')) return;
    const res = await postAsking('/api/nodegroup/delete', { id: G.id }, DELETE_ASK);
    if (!res) return;
    if (!res.ok) { toast(res.error, 'error', { sticky: true }); return; }
    hideModal('group-modal');
    location.reload();
}

// ── the three doors ───────────────────────────────────────────────────────

// ANSWERED_NO is a door's refusal the operator chose to keep: nothing is
// written and the draft stays.
const ANSWERED_NO = { ok: false, error: 'you answered no.' };

// SAVE_ASK and DELETE_ASK are postAsking's questions. At the group delete,
// force also fails the active orders the door names (order_ids), so that
// refusal is asked too; a layout save's order_ids name a bound order, which
// force does not override.
const SAVE_ASK = { question: 'Save anyway?', orders: false };
const DELETE_ASK = { question: 'Delete anyway?', orders: true };

// postAsking posts body to one of the group's doors. A refusal that may be
// overridden (409 needs_force, or with how.orders a 409 naming order_ids) is
// asked about once in the door's words, as the kanban editor's save asks
// (nodes-kanban.js postConfirmable), and on yes the same body is posted again
// with force; on no it answers null and nothing more is sent.
// PIN: TestJSUnits (nodes-group.popup.test.js, "a layout save that would drop
// a kanban's source": no, then yes; "Delete group…: a refusal force overrides
// is asked once")
async function postAsking(url, body, how) {
    const h = how || SAVE_ASK;
    const res = await send('POST', url, body, { notice: false });
    const b = res.body;
    if (res.ok || res.status !== 409 || !b || !(b.needs_force || (h.orders && (b.order_ids || []).length > 0))) return res;
    const named = (b.kanbans || []).join(', ');
    const words = b.error || (named ? 'A kanban takes from a lane this removes: ' + named + '.' : res.error);
    if (!await uiConfirm(words + '\n\n' + h.question)) return null;
    return send('POST', url, Object.assign({ force: true }, body), { notice: false });
}

// saveLayout posts the whole layout, against the version read. The door
// refuses a group changed since ("Changed since you opened it.") and a lane
// with a bound order; its sentence is shown and the draft kept. A layout that
// drops a lane a kanban takes from is asked about (postAsking). A save that
// wrote may name an order issued to a changed slot while it saved (the
// door's issued): said once, on a notice that stays until dismissed, and it
// is the save's one notice (shown: settingsPage adds no "Saved").
// PIN: TestJSUnits (nodes-group.popup.test.js, "the layout door", "an order
// issued while the layout saved")
async function saveLayout(d) {
    const body = {
        group_id: G.id, was: G.version, direct: d.direct,
        lanes: d.lanes.map((l) => ({ id: l.id || 0, name: l.name, slots: l.slots })),
        wait_points: d.wait_points,
    };
    const res = await postAsking('/api/nodegroup/layout', body);
    if (!res) return ANSWERED_NO;
    if (!res.ok) return { ok: false, error: res.error };
    if (res.body && res.body.version) G.version = res.body.version;
    if (res.body && res.body.issued) {
        toast(res.body.issued, 'warning', { sticky: true });
        return { ok: true, shown: true };
    }
    return { ok: true };
}

// saveSettings posts only the fields that changed. A narrower set of bin types
// over carts standing here is asked about (postAsking). The door writes its
// fields one by one (www Handlers.writeGroupSettings), so a server failure
// (5xx) may leave some written: the group is read back (afterSave, partway),
// and the line is the door's words, which name only the parts not saved
// (settingsPage puts no "Not saved." before a partway part), and says the
// pop-up shows what Core holds.
// PIN: TestJSUnits (nodes-group.popup.test.js, "one field", "a settings save
// the door fails part-way")
async function saveSettings(d) {
    const body = { group_id: G.id };
    Object.keys(d).forEach((k) => { if (!same(d[k], G.base.settings[k])) body[k] = d[k]; });
    if (Object.keys(body).length === 1) return { ok: true };
    const res = await postAsking('/api/nodegroup/settings', body);
    if (!res) return ANSWERED_NO;
    if (res.status >= 500) return { ok: false, partway: true, error: res.error.replace(/\.$/, '') + '; shown as Core holds it now.' };
    if (!res.ok) return { ok: false, error: res.error };
    return { ok: true };
}

async function saveKanbanPart() {
    const ok = await saveKanban();
    if (ok === null) return { ok: false, error: 'you answered no.' };
    return ok ? { ok: true } : { ok: false, shown: true, error: 'see the notice.' };
}

// afterSave reads the group back once a part saved, or may have saved part of
// it (partway), takes those parts as the new start, and has the card drawn
// again from it; a kanban save is read back for the Kanban title's words (its
// levels). The bar's mark is set again, and a save that leaves nothing unsaved
// is the start for Escape's "Discard the changes?" too: the kanban editor
// keeps its own fields, so they still differ from the open's.
// PIN: TestJSUnits (nodes-group.popup.test.js, "Escape after a save", "the
// title reads the levels saved", "a settings save the door fails part-way")
async function afterSave(out) {
    const saved = ['layout', 'settings'].filter((n) => out.own[n] && (out.own[n].ok || out.own[n].partway));
    if (saved.length || (out.own.kanban && out.own.kanban.ok)) await reread(saved);
    if (!G || !G.page) return;
    sync();
    if (G.layer && !G.page.isDirty()) G.layer.markClean();
}

// reread reads the group again. Every part that is not dirty (and those just
// saved) takes the read as its start; a part still holding unsaved work keeps it.
async function reread(saved) {
    const mine = G.mine;
    const res = await send('GET', '/api/nodegroup/layout?id=' + G.id, null, { notice: false });
    if (!G || G.mine !== mine) return;
    if (!res.ok || !res.body || !res.body.group) throw new Error('could not read the group back: ' + (res.error || 'no answer'));
    const read = res.body;
    const dirty = G.page ? G.page.dirtySections() : [];
    const fresh = (n) => (saved || []).indexOf(n) >= 0 || dirty.indexOf(n) < 0;
    G.read = read;
    G.version = read.version;
    (read.direct || []).forEach((n) => { G.nodes[n.id] = n; });
    (read.lanes || []).forEach((l) => (l.slots || []).forEach((x) => { G.nodes[x.id] = x; }));
    if (fresh('settings')) { G.base.settings = settingsOf(read.group); G.draft.settings = clone(G.base.settings); }
    if (fresh('layout')) { G.base.layout = layoutOf(read); G.draft.layout = clone(G.base.layout); }
    draw();
    if (G.page) G.page.rebase(['settings', 'layout'].filter(fresh));
    sync();
    document.dispatchEvent(new CustomEvent('nodegroup:changed', { detail: { id: G.id, read: read } }));
}
