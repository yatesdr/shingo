// nodes-group-map.js is what a node group's setup asks of the map: the scene
// (GET /api/map/edges, read once per page, as the shared scene shape), the
// waiting-spot list (Core says which spots it refuses and why, POST
// /api/nodegroup/wait-spots; the browser ranks them by the distance a robot
// drives from each to the way in), the Make it a lane form (it writes through
// the layout door) and Show on map (the shared scene drawing, scene-view.js).
// PIN: TestJSUnits (nodes-group.popup.test.js)

import { escapeHtml } from '/static/shared/dom.js';
import { openLayer, closeLayer, showModal, hideModal } from '/static/shared/layer.js';
import { toast } from '/static/shared/notice.js';
import { send } from '/static/shared/http.js';
import { createPicker } from '/static/shared/picker.js';
import { sceneNet, sceneRoute } from '/static/shared/scene-net.js';
import { makeProjector, dist2, laneKey, laneSpec } from '/static/shared/scene-geom.js';
import { createSceneView, svgNode } from '/static/shared/scene-view.js';
import { sceneOfRows } from '/static/components/scene-rows.js';

// HOW_MANY_DRIVEN is how many spots, nearest by straight line, get a driven
// distance; the rest follow by straight line. A route is a search of the
// whole map, so a list of every point would be a search per point.
const HOW_MANY_DRIVEN = 40;
const SPOT_HINT = 'One per robot sent at once.';

let scenePromise = null;

// loadScene is the map's rows as the shared scene shape, read once per page;
// null when there is no map (the read failed or found no rows).
export function loadScene() {
    if (!scenePromise) {
        scenePromise = send('GET', '/api/map/edges', null, { notice: false }).then((res) => {
            if (!res.ok) { scenePromise = null; return null; }
            const scene = sceneOfRows(res.body || []);
            return scene.edges.length ? scene : null;
        });
    }
    return scenePromise;
}

// pointOf is the map point a node stands at: the tile's point name, else its
// own name.
function pointOf(id, name) {
    const t = document.querySelector('.node-tile[data-id="' + id + '"]');
    return (t && t.dataset.pointName) || name || '';
}

function placeOf(scene, name) {
    const net = sceneNet(scene);
    const n = net.resolve(name);
    const p = n ? scene.points[n] : null;
    return p && typeof p.x === 'number' && isFinite(p.x) && typeof p.y === 'number' && isFinite(p.y) ? p : null;
}

// routeBetween is the way a robot drives from a to b over the map's rows
// (sceneRoute), its vertex names, or null when no route joins the two.
function routeBetween(scene, a, b) {
    const r = sceneRoute(scene, a, b);
    const net = sceneNet(scene);
    // sceneRoute snaps an end no row leaves or reaches to the nearest vertex
    // that is one: a route to somewhere else is no route to b.
    return r && r[0] === net.resolve(a) && r[r.length - 1] === net.resolve(b) ? r : null;
}

// faintLanes is the aisles a robot drives between two of the points the map
// draws (drawn, vertex names) that touch a point it leaves out: each hop of
// the route (routeBetween) from every drawn point to every other. An aisle to
// a point left out that leads on to nothing drawn lies on no such route.
function faintLanes(scene, drawn) {
    const net = sceneNet(scene);
    const byKey = new Map(net.lanes.map((l) => [laneKey(l.from, l.to), l]));
    const out = new Map();
    drawn.forEach((a) => drawn.forEach((b) => {
        const r = a === b ? null : routeBetween(scene, a, b);
        for (let i = 1; r && i < r.length; i++) {
            const k = laneKey(r[i - 1], r[i]);
            if (!(drawn.has(r[i - 1]) && drawn.has(r[i])) && byKey.has(k)) out.set(k, byKey.get(k));
        }
    }));
    return [...out.values()];
}

// driven is how far a robot drives from a to b over the map's rows
// (routeBetween, each hop's own length), or -1 when no route joins the two.
function driven(scene, a, b) {
    const r = routeBetween(scene, a, b);
    const net = sceneNet(scene);
    if (!r) return -1;
    let d = 0;
    for (let i = 1; i < r.length; i++) {
        const h = net.hop(r[i - 1], r[i]);
        d += h ? h.len : Math.sqrt(dist2(net.at[r[i - 1]], net.at[r[i]]));
    }
    return d;
}

function metres(d) { return (d < 10 ? Math.round(d * 10) / 10 : Math.round(d)) + ' m'; }

// noRouteWords is how a screen says a waiting spot Core finds no route from to
// a lane's way in (scenerow's spot-no-route), for a group of this many lanes:
// to the lane when there is one, to a lane when there are several.
// PIN: TestJSUnits (nodes-group.popup.test.js, "a waiting spot with no route to the lane")
export function noRouteWords(lanes) { return 'no route to ' + (lanes > 1 ? 'a lane' : 'the lane'); }

// LATER is the kinds of candidate Core rules out for good, whatever else is
// picked (scenerow.Candidate's kind): a lane's way in and its path. Their
// rows go after the rest. NO_ROUTE is the kind of a spot that may be picked
// but that no route leaves for a lane's way in.
const LATER = { 'way-in': true, 'on-path': true };
const NO_ROUTE = 'no-route';

// rankSpots orders the spots Core listed by the drive from each to the nearest
// of `from` (the lane's way in, or with no lane the group's own spots), the way
// a robot goes to the lane: nearest first; then, never searched, Core's
// NO_ROUTE rows, which say so (noRouteWords, for `lanes`); then a LATER kind.
// Of the rest, the first HOW_MANY_DRIVEN by straight line are searched: one
// past them is ranked by straight line, and says so (straight); one searched
// with no route found says no distance. A reason greys the row; a spot already
// picked keeps its reason as a note. By Core's kind, never its words.
// PIN: TestJSUnits (nodes-group.popup.test.js, "measured as a robot drives",
// "ranked by driving distance", "the way in and the path after the rest")
export function rankSpots(scene, from, spots, picked, lanes) {
    const starts = (from || []).map((n) => ({ n, p: scene ? placeOf(scene, n) : null })).filter((s) => s.p);
    const on = new Set(picked || []);
    const list = (spots || []).map((r) => {
        const p = scene ? placeOf(scene, r.name) : null;
        let near = null, line = Infinity;
        starts.forEach((s) => { if (p) { const d = Math.sqrt(dist2(s.p, p)); if (d < line) { line = d; near = s.n; } } });
        return { r, p, near, line, drive: -1, asked: false, cut: r.kind === NO_ROUTE };
    });
    list.filter((x) => !x.cut).sort((a, b) => a.line - b.line).slice(0, HOW_MANY_DRIVEN).forEach((x) => {
        if (!x.near) return;
        x.asked = true;
        x.drive = x.line === 0 ? 0 : driven(scene, x.r.name, x.near);
    });
    const part = (x) => (LATER[x.r.kind] ? 2 : x.cut ? 1 : 0);
    const key = (x) => (x.drive >= 0 ? x.drive : x.line);
    list.sort((a, b) => part(a) - part(b) || (a.drive < 0) - (b.drive < 0) || key(a) - key(b) || (a.r.name < b.r.name ? -1 : 1));
    const words = noRouteWords(lanes || 1);
    let straight = false;
    const rows = list.map((x) => {
        const row = { value: x.r.name, label: x.r.name };
        const byLine = !x.cut && !x.asked && isFinite(x.line);
        const dist = x.cut ? words : x.drive >= 0 ? metres(x.drive) : byLine ? metres(x.line) + ', straight line' : '';
        if (x.r.reason && !on.has(x.r.name)) row.reason = x.r.reason;
        else { row.note = [dist, x.r.reason].filter(Boolean).join(' · '); straight = straight || byLine; }
        return row;
    });
    return { rows, straight };
}

// askSpots is Core's answer for a group's waiting spots with these picked and,
// when given, a proposed layout: {synced, way_in, rows:[{name, reason}]}, or
// {error}.
function askSpots(groupID, picked, lanes) {
    const body = { group_id: groupID, picked: picked };
    if (lanes) body.lanes = lanes.map((l) => ({ id: l.id || 0, name: l.name, slots: l.slots }));
    return send('POST', '/api/nodegroup/wait-spots', body, { notice: false }).then((res) => (res.ok ? res.body || {} : { error: res.error }));
}

// fromOf is where the ranking starts: the way in Core names, else the
// group's own spots (a group with no lane yet).
function fromOf(answer, read) {
    if (answer && answer.way_in) return [answer.way_in];
    const ids = (read.direct || []).map((n) => [n.id, n.name])
        .concat(...(read.lanes || []).map((l) => (l.slots || []).map((s) => [s.id, s.name])));
    return ids.map((x) => pointOf(x[0], x[1])).filter(Boolean);
}

// spotList draws the waiting-spot list into host (multi; with chips when it is
// a form's field, without in a popover) and keeps its reasons current: every
// pick asks Core again, and an answer asked before a later pick is dropped.
// o: groupID, picked, lanes (the proposal; the lanes read when none), read,
// chips, onChange(names), head(text) for the line above it.
function spotList(host, o) {
    let picked = (o.picked || []).slice();
    let ranked = null, seq = 0;
    const picker = createPicker(host, {
        rows: () => ranked, multi: true, open: true, chips: !!o.chips, selected: picked,
        placeholder: 'Search map points', empty: () => 'No map point matches',
        onChange: (v) => { picked = (v || []).slice(); if (o.onChange) o.onChange(picked); ask(); },
    });
    function ask() {
        const mine = ++seq;
        const lanes = o.lanes ? o.lanes() : null;
        Promise.all([loadScene(), askSpots(o.groupID, picked, lanes)]).then((res) => {
            if (mine !== seq) return;
            const scene = res[0], answer = res[1];
            if (answer.error) {
                ranked = picked.map((n) => ({ value: n, label: n }));
                if (o.head) o.head('Could not check the spots: ' + answer.error);
            } else {
                const r = rankSpots(scene, fromOf(answer, o.read), answer.rows || [], picked, (lanes || o.read.lanes || []).length);
                ranked = r.rows;
                if (o.head) o.head((answer.way_in ? 'Nearest the way in, ' + answer.way_in + ', first.' : 'Nearest the group first.')
                    + (r.straight ? ' Straight line past the nearest ' + HOW_MANY_DRIVEN + '.' : ''), answer);
            }
            picker.refresh();
        });
    }
    ask();
    return { picker, ask, value: () => picked.slice() };
}

// openWaitSpots is the pop-up's Add… under Waiting spots: the list in the
// popover pop, anchored to btn. o.onChange gets the names picked at each tick,
// so the field holds them while the list is open; onDone gets them as it
// closes.
// PIN: TestJSUnits (nodes-group.popup.test.js, "a tick reaches the field")
export function openWaitSpots(pop, btn, o, onDone) {
    pop.innerHTML = '';
    pop.className = 'grp-pop grp-pop-spots';
    const head = document.createElement('div');
    head.className = 'grp-pop-head';
    head.textContent = SPOT_HINT;
    pop.appendChild(head);
    const host = document.createElement('div');
    pop.appendChild(host);
    let list = null;
    openLayer(pop, { kind: 'popover', anchor: btn, focus: false, onClose: () => onDone(list ? list.value() : o.picked) });
    list = spotList(host, {
        groupID: o.groupID, picked: o.picked, read: o.read, lanes: () => o.lanes, onChange: o.onChange,
        head: (t) => { head.textContent = t + ' ' + SPOT_HINT; },
    });
    placePop(pop, btn);
}

// POP_GAP is the room between a popover and its button, POP_PAD its least
// distance from the modal's edge, POP_MAX its tallest (style.css .grp-pop).
const POP_GAP = 4;
const POP_PAD = 8;
const POP_MAX = 360;

// placePop puts a popover under its button, or over it when the room below is
// short and there is more above, inside the box of the modal that holds the
// button (the window, with none): moved left as far as its width needs, and
// no taller than the room, so nothing in it is cut off. What does not fit
// scrolls inside it.
// PIN: TestJSUnits (nodes-group.popup.test.js, "the popover stays inside the modal")
export function placePop(pop, btn) {
    if (typeof btn.getBoundingClientRect !== 'function' || typeof pop.getBoundingClientRect !== 'function') return;
    const vw = window.innerWidth || 0, vh = window.innerHeight || 0;
    if (!vw || !vh) return;
    const modal = btn.closest ? btn.closest('.modal') : null;
    const m = modal ? modal.getBoundingClientRect() : { left: 0, top: 0, right: vw, bottom: vh };
    const box = { left: Math.max(m.left, 0) + POP_PAD, right: Math.min(m.right, vw) - POP_PAD,
        top: Math.max(m.top, 0) + POP_PAD, bottom: Math.min(m.bottom, vh) - POP_PAD };
    const r = btn.getBoundingClientRect();
    pop.style.position = 'fixed';
    const w = Math.min(pop.getBoundingClientRect().width, box.right - box.left);
    const below = box.bottom - (r.bottom + POP_GAP), above = r.top - POP_GAP - box.top;
    const up = below < POP_MAX && above > below;
    pop.style.left = Math.round(Math.max(box.left, Math.min(r.left, box.right - w))) + 'px';
    pop.style.maxHeight = Math.round(Math.max(0, Math.min(POP_MAX, up ? above : below))) + 'px';
    pop.style.top = up ? 'auto' : Math.round(r.bottom + POP_GAP) + 'px';
    pop.style.bottom = up ? Math.round(vh - r.top + POP_GAP) + 'px' : 'auto';
}

// ── Make it a lane ────────────────────────────────────────────────────────

// nextLaneName is the name a new lane is offered: LAN- and the next number.
function nextLaneName(read) {
    const taken = new Set((read.lanes || []).map((l) => l.name));
    for (let i = (read.lanes || []).length + 1; ; i++) {
        const n = 'LAN-' + (i < 10 ? '0' : '') + i;
        if (!taken.has(n)) return n;
    }
}

// openLaneForm is Make it a lane over the group read: the map's row (or, with
// none, the group's separate spots) as one lane, front to back, its name, its
// one bin type and its waiting spots. Make lane writes the layout door; onMade
// runs once it has. A group with no separate spots has no lane to make: the
// form says so and Make lane is off (the layout door refuses an empty lane).
// The bin type is asked and sent only when the save leaves the group one lane
// and nothing else, the one shape the layout door sets it for.
// PIN: TestJSUnits (nodes-group.popup.test.js, "Make it a lane", "Add a lane beside a lane")
export function openLaneForm(groupID, read, onMade) {
    const body = document.getElementById('lane-form-body');
    if (!body) return;
    const names = {};
    (read.direct || []).forEach((n) => { names[n.id] = n; });
    const suggest = read.map && read.map.suggest;
    const F = {
        slots: (suggest && suggest.slots && suggest.slots.length ? suggest.slots : (read.direct || []).map((n) => n.id)).map(Number),
        name: nextLaneName(read),
        bin: (read.group.bin_type_mode === 'specific' && (read.group.bin_type_ids || []).length === 1) ? Number(read.group.bin_type_ids[0]) : 0,
        spots: (read.wait_points || []).slice(),
        wayIn: (suggest && suggest.way_in) || '',
    };
    const synced = !!(read.map && read.map.synced);
    const lanes = () => (read.lanes || []).map((l) => ({ id: l.id, name: l.name, slots: (l.slots || []).map((s) => s.id) }))
        .concat([{ id: 0, name: F.name, slots: F.slots }]);
    const direct = () => (read.direct || []).map((n) => Number(n.id)).filter((id) => F.slots.indexOf(id) < 0);
    const oneLane = !(read.lanes || []).length && !direct().length;
    const binCode = (id) => { const b = binTypesOf().find((x) => x.id === id); return b ? b.code : 'Choose'; };
    body.innerHTML = '<div class="modal-header flex flex-between"><h2>Make it a lane</h2>'
        + '<button type="button" class="modal-close" data-lf="cancel" aria-label="Close">&times;</button></div>'
        + '<div class="set-sect"><h2>Lane</h2><span class="set-cnt"><i></i><span data-lf-count></span></span><span class="set-spacer"></span>'
        + '<button type="button" class="set-btn" data-lf="map">Show on map</button></div>'
        + '<div class="grp-rail-box" data-lf-rail></div>'
        + '<div class="set-fld"><label>Name</label><div class="v"><input type="text" class="set-inp" data-lf-name value="' + escapeHtml(F.name) + '" aria-label="Name"></div></div>'
        + '<div class="set-fld"><label>Slot order<small>Drag a slot to move it.</small></label><div class="v"><button type="button" class="set-btn" data-lf="reverse">Reverse</button></div></div>'
        + (oneLane ? '<div class="set-fld"><label>Bin type<small>One lane holds one bin type.</small></label><div class="v"><button type="button" class="set-btn" data-lf="bin"></button></div></div>' : '')
        + '<div class="set-sect"><h2>Waiting spots</h2><span class="set-cnt"><i></i><span data-lf-picked></span></span><span class="set-spacer"></span></div>'
        + '<div class="set-fld grp-fld-top"><label>Where robots wait<small data-lf-hint></small></label><div class="v"><div class="grp-spot-list" data-lf-spots></div></div></div>'
        + '<div class="form-error" data-lf-error></div>'
        + '<div class="set-savebar"><button type="button" class="set-btn quiet" data-lf="cancel">Cancel</button>'
        + '<button type="button" class="set-btn primary" data-lf="make"' + (F.slots.length ? '' : ' disabled') + '>Make lane</button></div>'
        + '<div class="grp-pop" hidden data-lf-pop></div>';
    const q = (sel) => body.querySelector(sel);
    function drawRail() {
        q('[data-lf-rail]').innerHTML = '<div class="grp-rail"><span class="set-dim">Front</span><div class="smkt-lane-slots">'
            + F.slots.map((id, i) => {
                const n = names[id] || { name: '#' + id };
                return '<div class="node-tile" draggable="true" data-lf-slot="' + i + '" title="' + escapeHtml(n.name) + '"><div class="tile-text"><span class="tile-loc">'
                    + escapeHtml(n.display_name || n.name) + '</span></div><span class="slot-depth">' + (i + 1) + '</span></div>';
            }).join('') + '</div><span class="set-dim">Back</span></div>';
        q('[data-lf-count]').textContent = F.slots.length + ' slot' + (F.slots.length === 1 ? '' : 's') + (F.wayIn ? ' · entered from ' + F.wayIn : '');
        if (oneLane) q('[data-lf="bin"]').textContent = binCode(F.bin) + ' ▾';
        q('[data-lf-picked]').textContent = F.spots.length + ' picked';
    }
    drawRail();
    if (!F.slots.length) q('[data-lf-error]').textContent = 'No separate spots to make a lane of.';
    let list = null;
    if (synced) {
        q('[data-lf-hint]').textContent = 'Nearest the way in first. ' + SPOT_HINT;
        list = spotList(q('[data-lf-spots]'), {
            groupID, picked: F.spots, read, chips: true, lanes,
            onChange: (v) => { F.spots = v; drawRail(); },
            head: (t, answer) => { if (answer && answer.way_in && answer.way_in !== F.wayIn) { F.wayIn = answer.way_in; drawRail(); } },
        });
    } else {
        q('[data-lf-hint]').textContent = 'Typed names are not checked until a map is synced.';
        q('[data-lf-spots]').innerHTML = '<input type="text" class="set-inp mid" data-lf-typed placeholder="Map point names" aria-label="Waiting spots" value="'
            + escapeHtml(F.spots.join(', ')) + '">';
    }
    let drag = -1;
    body.ondragstart = (e) => { const t = e.target.closest && e.target.closest('[data-lf-slot]'); drag = t ? Number(t.dataset.lfSlot) : -1; };
    body.ondragover = (e) => { if (drag >= 0) e.preventDefault(); };
    body.ondrop = (e) => {
        const t = e.target.closest && e.target.closest('[data-lf-slot]');
        if (drag < 0 || !t) return;
        e.preventDefault();
        const to = Number(t.dataset.lfSlot);
        const moved = F.slots.splice(drag, 1)[0];
        F.slots.splice(to, 0, moved);
        drag = -1;
        drawRail();
        if (list) list.ask();
    };
    body.oninput = (e) => {
        if (e.target.hasAttribute && e.target.hasAttribute('data-lf-name')) F.name = e.target.value.trim();
        if (e.target.hasAttribute && e.target.hasAttribute('data-lf-typed')) { F.spots = String(e.target.value).split(/[\s,]+/).filter(Boolean); drawRail(); }
    };
    body.onclick = async (e) => {
        const t = e.target.closest ? e.target.closest('[data-lf]') : null;
        if (!t) return;
        const what = t.dataset.lf;
        if (what === 'cancel') { hideModal('lane-form-modal'); return; }
        if (what === 'reverse') { F.slots.reverse(); drawRail(); if (list) list.ask(); return; }
        if (what === 'map') { showGroupOnMap(read.group.name || '', read, { direct: [], lanes: [{ id: 0, name: F.name, slots: F.slots }], wait_points: F.spots }); return; }
        if (what === 'bin') { pickBin(q('[data-lf-pop]'), t, F.bin, (v) => { F.bin = v; drawRail(); }); return; }
        if (what === 'make') {
            const err = q('[data-lf-error]');
            if (!F.slots.length) return;
            err.textContent = '';
            if (!F.name) { err.textContent = 'Name the lane.'; return; }
            if (oneLane && !F.bin && binTypesOf().length) { err.textContent = 'Choose the bin type the lane holds.'; return; }
            t.disabled = true;
            const res = await send('POST', '/api/nodegroup/layout', {
                group_id: groupID, was: read.version,
                direct: direct(),
                lanes: lanes(), wait_points: F.spots, bin_type_id: (oneLane && F.bin) || undefined,
            }, { notice: false });
            t.disabled = false;
            if (!res.ok) { err.textContent = res.error; return; }
            hideModal('lane-form-modal');
            // An order issued to a changed slot while it saved (the door's
            // issued, LayoutSaved.IssuedWhileSaving): said once, kept up, in
            // place of "Lane … made" (the one notice).
            if (res.body && res.body.issued) toast(res.body.issued, 'warning', { sticky: true });
            else toast('Lane ' + F.name + ' made', 'success');
            if (onMade) onMade();
        }
    };
    showModal('lane-form-modal');
}

function binTypesOf() {
    const d = document.getElementById('page-data');
    try { return (JSON.parse((d && d.dataset.binTypes) || '[]') || []).map((b) => ({ id: Number(b.id), code: b.code })); } catch (e) { return []; }
}

// pickBin is the lane form's Bin type list, in the popover pop under btn,
// placed as the pop-up's own popovers are (placePop).
// PIN: TestJSUnits (nodes-group.popup.test.js, "the bin type list opens under its button")
function pickBin(pop, btn, current, onPick) {
    pop.innerHTML = '';
    const host = document.createElement('div');
    pop.appendChild(host);
    openLayer(pop, { kind: 'popover', anchor: btn, focus: false });
    createPicker(host, {
        rows: binTypesOf().map((b) => ({ value: String(b.id), label: b.code })), open: true, chips: false,
        selected: current ? String(current) : '', placeholder: 'find a bin type',
        onChange: (v) => { closeLayer(pop); pop.hidden = true; if (v) onPick(Number(v)); },
    });
    placePop(pop, btn);
}


// ── Show on map ───────────────────────────────────────────────────────────

// sceneSheet loads the shared scene look (shared/scene-view.css) the first
// time a group is shown on the map; the Nodes page does not load it at boot.
// style.css sets its floor and aisle colours for the pop-up (.grp-map-host).
function sceneSheet() {
    if (document.querySelector('link[data-scene-view]')) return;
    const l = document.createElement('link');
    l.rel = 'stylesheet';
    l.href = '/static/shared/scene-view.css';
    l.setAttribute('data-scene-view', '');
    document.head.appendChild(l);
}

function cssVar(name, fallback) {
    try {
        const v = getComputedStyle(document.documentElement).getPropertyValue(name).trim();
        return v || fallback;
    } catch (e) { return fallback; }
}

// HOW_MANY_SHOWN is how many of the spots a robot may wait at, nearest the way
// in by drive, Show on map draws and fits in its view beside the lane, the
// spots picked and the spots that close a way out. Core lists every point of
// the lane's area, which on a plant is the whole floor.
const HOW_MANY_SHOWN = 8;

// kindOf is Core's kind for a waiting-spot candidate (scenerow.Candidate).
// A row with none, from a Core that sends none, is pickable when it has no
// reason and of no kind Show on map draws when it has one.
function kindOf(r) { return r.kind || (r.reason ? '' : 'pickable'); }

// candidatesOf is the candidates Show on map draws and fits (cands): every
// spot that, with those picked, closes a way out, and the HOW_MANY_SHOWN a
// robot may wait at nearest the way in (with no lane, the group's spots) by
// drive (rankSpots; one with no route to it, NO_ROUTE, may be picked too);
// left is how many more a robot may wait at, not drawn, which the legend says.
// The way in is drawn as itself and the lane's path lies under its slots, so
// neither is a candidate here.
// PIN: TestJSUnits (nodes-group.popup.test.js, "a spot Core finds no route from")
function candidatesOf(scene, rows, picked, wayIn, from) {
    const open = (rows || []).filter((r) => !picked.has(r.name) && r.name !== wayIn);
    const free = open.filter((r) => kindOf(r) === 'pickable' || kindOf(r) === NO_ROUTE);
    const near = new Set(rankSpots(scene, from, free, []).rows.slice(0, HOW_MANY_SHOWN).map((x) => x.value));
    const cands = open.filter((r) => kindOf(r) === 'closes-exits' || near.has(r.name))
        .map((r) => ({ r, p: placeOf(scene, r.name) })).filter((x) => x.p);
    return { cands, left: free.length - near.size };
}

// LABEL_EM is a character's width in a label, as a share of its font size;
// LABEL_LINE a line's height.
const LABEL_EM = 0.6;
const LABEL_LINE = 1.15;

function overlaps(a, b) { return a.l < b.r && a.r > b.l && a.t < b.b && a.b > b.t; }

// crosses says whether the segment p-q (screen points) passes through box:
// an end inside it, or a crossing of one of its sides.
function crosses(box, p, q) {
    const inside = (x, y) => x > box.l && x < box.r && y > box.t && y < box.b;
    if (inside(p[0], p[1]) || inside(q[0], q[1])) return true;
    const cut = (a, b, c, d) => {
        const den = (b[0] - a[0]) * (d[1] - c[1]) - (b[1] - a[1]) * (d[0] - c[0]);
        if (den === 0) return false;
        const t = ((c[0] - a[0]) * (d[1] - c[1]) - (c[1] - a[1]) * (d[0] - c[0])) / den;
        const u = ((c[0] - a[0]) * (b[1] - a[1]) - (c[1] - a[1]) * (b[0] - a[0])) / den;
        return t >= 0 && t <= 1 && u >= 0 && u <= 1;
    };
    const tl = [box.l, box.t], tr = [box.r, box.t], br = [box.r, box.b], bl = [box.l, box.b];
    return cut(p, q, tl, tr) || cut(p, q, tr, br) || cut(p, q, br, bl) || cut(p, q, bl, tl);
}

// labelBox is the box a label's lines take with its first line's top at y,
// centred on x, or starting or ending there.
function labelBox(lines, x, y, anchor) {
    const w = Math.max(...lines.map((l) => l.words.length * l.size * LABEL_EM));
    const h = lines.reduce((s, l) => s + l.size * LABEL_LINE, 0);
    const left = anchor === 'middle' ? x - w / 2 : anchor === 'end' ? x - w : x;
    return { l: left, r: left + w, t: y, b: y + h };
}

// placeLabels sets each label (x, y its point, clear its distance from it,
// lines its name then its reason) beside its point, never farther: under it,
// over it, to its right or to its left. The name is the line nearest the
// point: first under it, last over it, level with it at a side, its reason
// below it there or, failing that, above. The label takes the first of those
// places that keeps off the slot tiles and sits nearer its own point than any
// other point's mark, then keeps off the labels placed before it and the
// other marks, then off the aisles (aisles, screen segments), where a place
// allows each; lb.at is the place, its lines in the order drawn.
// PIN: TestJSUnits (nodes-group.popup.test.js, "no label sits under a slot tile",
// "each point's label is nearer its own mark than any other", "a point's name
// sits beside its own point")
function placeLabels(labels, tiles, marks, aisles) {
    const placed = [];
    const lh = (l) => l.size * LABEL_LINE;
    labels.forEach((lb) => {
        const name = lb.lines[0], rest = lb.lines.slice(1);
        const nh = lh(name), rh = rest.reduce((s, l) => s + lh(l), 0), c = lb.clear;
        const down = [name].concat(rest), up = rest.concat([name]);
        const tries = [
            { x: lb.x, y: lb.y + c, a: 'middle', lines: down }, { x: lb.x, y: lb.y - c - nh - rh, a: 'middle', lines: up },
            { x: lb.x + c, y: lb.y - nh / 2, a: 'start', lines: down }, { x: lb.x - c, y: lb.y - nh / 2, a: 'end', lines: down },
            { x: lb.x + c, y: lb.y - nh / 2 - rh, a: 'start', lines: up }, { x: lb.x - c, y: lb.y - nh / 2 - rh, a: 'end', lines: up },
        ];
        const box = (t) => labelBox(t.lines, t.x, t.y, t.a);
        const offTiles = (t) => !tiles.some((k) => overlaps(box(t), k));
        const others = marks.filter((m) => m !== lb.mark);
        // A label is read by its name; a reason beside the name is read as
        // the name's.
        const own = (t) => {
            const top = t.y + t.lines.slice(0, t.lines.indexOf(name)).reduce((s, l) => s + lh(l), 0);
            const b = labelBox([name], t.x, top, t.a), d = gapTo(b, lb.x, lb.y);
            return others.every((m) => gapTo(b, (m.l + m.r) / 2, (m.t + m.b) / 2) > d);
        };
        const clear = (t) => offTiles(t) && !placed.concat(others).some((k) => overlaps(box(t), k));
        const open = (t) => clear(t) && !(aisles || []).some((g) => crosses(box(t), g[0], g[1]));
        const ours = (f) => (t) => f(t) && own(t);
        lb.at = tries.find(ours(open)) || tries.find(ours(clear)) || tries.find(ours(offTiles))
            || tries.find(open) || tries.find(clear) || tries.find(offTiles) || tries[0];
        placed.push(box(lb.at));
    });
}

// NOTE_WRAP is the longest reason said on one line under a point's name; a
// longer one wraps to two lines at the space nearest its middle, so the label
// fits beside its point.
const NOTE_WRAP = 16;

// noteLines is a reason as the lines it is drawn on: itself, or two.
function noteLines(words) {
    if (words.length <= NOTE_WRAP) return [words];
    let cut = -1;
    for (let i = 0; i < words.length; i++) {
        if (words[i] === ' ' && (cut < 0 || Math.abs(i - words.length / 2) < Math.abs(cut - words.length / 2))) cut = i;
    }
    return cut < 0 ? [words] : [words.slice(0, cut), words.slice(cut + 1)];
}

// gapTo is the least distance from box b to the point (x, y): 0 inside it.
function gapTo(b, x, y) {
    return Math.hypot(Math.max(b.l - x, 0, x - b.r), Math.max(b.t - y, 0, y - b.b));
}

// showGroupOnMap draws the group on the map (#group-map-modal), to scale over
// the shared scene drawing: its slots, the way in, its waiting spots, the
// candidates (candidatesOf) Core would take (ringed) or that close a way out
// (dashed, as the way in), the aisles between two of those points, and,
// faintly, those of a route between two of them through points it leaves out
// (faintLanes); with a legend, which says when spots a
// robot may wait at are left out ("Can be picked: nearest 8 shown"; the
// picker lists them all). The view fits the lane and those candidates. A
// reason is said only on the way in and on a spot that closes a way out, and
// no label lies on a slot tile.
// PIN: TestJSUnits (nodes-group.popup.test.js, "Show on map")
export function showGroupOnMap(name, read, layout) {
    const title = document.getElementById('group-map-title');
    const host = document.getElementById('group-map-host');
    if (!host) return;
    if (title) title.textContent = name + ' on the map';
    host.textContent = 'Reading the map…';
    sceneSheet();
    showModal('group-map-modal');
    const slots = [];
    (layout.lanes || []).forEach((l) => l.slots.forEach((id) => slots.push(id)));
    (layout.direct || []).forEach((id) => slots.push(id));
    const nameOf = {};
    (read.direct || []).forEach((n) => { nameOf[n.id] = n.name; });
    (read.lanes || []).forEach((l) => (l.slots || []).forEach((s) => { nameOf[s.id] = s.name; }));
    Promise.all([loadScene(), askSpots(read.group.id, layout.wait_points || [], layout.lanes)]).then((res) => {
        const scene = res[0], answer = res[1];
        if (!scene) { host.textContent = 'No map synced.'; return; }
        const at = (n) => placeOf(scene, n);
        const slotPts = slots.map((id) => ({ n: pointOf(id, nameOf[id]), p: at(pointOf(id, nameOf[id])) })).filter((x) => x.p);
        const wayIn = (answer && answer.way_in) || (read.map && read.map.suggest && read.map.suggest.way_in) || '';
        const way = wayIn && at(wayIn) ? [{ n: wayIn, p: at(wayIn) }] : [];
        const picked = new Set(layout.wait_points || []);
        const waits = (layout.wait_points || []).map((n) => ({ n, p: at(n) })).filter((x) => x.p);
        const { cands, left } = candidatesOf(scene, answer && answer.rows, picked, wayIn, wayIn ? [wayIn] : slotPts.map((x) => x.n));
        const shown = document.querySelector('#group-map-modal [data-grp-map-shown]');
        if (shown) { shown.textContent = ': nearest ' + HOW_MANY_SHOWN + ' shown'; shown.hidden = left <= 0; }
        const focus = slotPts.concat(waits, way, cands.map((c) => ({ n: c.r.name, p: c.p })));
        if (!focus.length) { host.textContent = 'None of this group’s spots is on the map.'; return; }
        const proj = makeProjector(false);
        let minX = Infinity, minY = Infinity, maxX = -Infinity, maxY = -Infinity;
        focus.forEach((f) => { const s = proj(f.p.x, f.p.y); minX = Math.min(minX, s[0]); maxX = Math.max(maxX, s[0]); minY = Math.min(minY, s[1]); maxY = Math.max(maxY, s[1]); });
        const net = sceneNet(scene);
        const pad = Math.max((maxX - minX), (maxY - minY), net.scale * 3, 1) * 0.2;
        const view = { minX: minX - pad, minY: minY - pad, w: maxX - minX + 2 * pad, h: maxY - minY + 2 * pad };
        // The view takes the box's shape, so the group fills it rather than a
        // square in its middle; the marks are sized to the view's height.
        const aspect = (host.clientWidth || 760) / (host.clientHeight || 380);
        if (view.w / view.h < aspect) { const w = view.h * aspect; view.minX -= (w - view.w) / 2; view.w = w; }
        else { const h = view.w / aspect; view.minY -= (h - view.h) / 2; view.h = h; }
        const nodeR = view.h / 45;
        // An aisle between two points the map draws (a slot, a waiting spot,
        // the way in, a candidate) is drawn in full; one on a route between
        // two of them through points left out, faintly (faintLanes); any
        // other would end at nothing.
        const drawn = new Set(focus.map((f) => net.resolve(f.n)).filter(Boolean));
        const lanes = net.lanes.filter((l) => drawn.has(l.from) && drawn.has(l.to));
        const faint = faintLanes(scene, drawn);
        host.textContent = '';
        const view2 = createSceneView(host, { flare: cssVar('--viz-coral', '#e5484d'), accent: cssVar('--accent', '#7c7cf0'), accentGlow: cssVar('--accent-glow', 'rgba(124,124,240,0.55)') });
        view2.draw({
            view, proj, unit: Math.max(view.w, view.h), nodeR, robotR: nodeR, fontS: nodeR * 1.6,
            baseKey: 'grp', lanes, nodesKey: 'grp', nodes: () => [], routes: [], robots: [],
        });
        const svg = host.querySelector('svg');
        if (!svg) return;
        // The aisles drawn in view, as screen segments, for the labels to keep off.
        const seen = { l: view.minX, r: view.minX + view.w, t: view.minY, b: view.minY + view.h };
        const aisles = lanes.concat(faint).map((l) => [proj(l.a.x, l.a.y), proj(l.b.x, l.b.y)]).filter((g) => crosses(seen, g[0], g[1]));
        svg.appendChild(drawGroup({ proj, nodeR, at, slotPts, waits, way, cands, aisles, faint, lanes: layout.lanes || [], end: (id) => at(pointOf(id, nameOf[id])) }));
    });
}

// tileSide is a slot tile's side: TILE_MARKS of the marks' size, but never
// wider than TILE_ROOM of the nearest two slots' distance on screen (the
// larger of across and down, as squares meet), so no tile lies on the next
// when the view is wide and the slots are close.
// PIN: TestJSUnits (nodes-group.popup.test.js, "the slots' tiles do not overlap")
const TILE_MARKS = 3.4;
const TILE_ROOM = 0.9;
function tileSide(nodeR, pts) {
    let near = Infinity;
    pts.forEach((a, i) => pts.forEach((b, j) => {
        if (i < j) near = Math.min(near, Math.max(Math.abs(a[0] - b[0]), Math.abs(a[1] - b[1])));
    }));
    return near > 0 && isFinite(near) ? Math.min(nodeR * TILE_MARKS, near * TILE_ROOM) : nodeR * TILE_MARKS;
}

// drawGroup is Show on map's own layer over the scene: the faint aisles
// (o.faint, scene-net lanes, as the scene draws an aisle), the candidates'
// rings, the slot tiles, the waiting spots and the way in, then every label,
// placed by placeLabels.
function drawGroup(o) {
    const g = svgNode('g', { 'data-layer': 'group' });
    const screen = (p) => o.proj(p.x, p.y);
    const nodeR = o.nodeR, fontS = nodeR * 1.3, gap = nodeR * 0.4;
    (o.faint || []).forEach((l) => {
        const s = laneSpec(l, o.proj);
        s.attrs.class = 'grp-map-faint';
        s.attrs['stroke-width'] = nodeR * 0.48;
        g.appendChild(svgNode(s.tag, s.attrs));
    });
    const side = tileSide(nodeR, o.slotPts.map((x) => screen(x.p)));
    // A slot's number fits its tile: three digits at most across it.
    const numS = Math.min(fontS * 0.9, side * 0.42);
    const marks = [], tiles = [], labels = [];
    const mark = (s, r) => { const m = { l: s[0] - r, r: s[0] + r, t: s[1] - r, b: s[1] + r }; marks.push(m); return m; };
    const name = (words, cls) => ({ words, cls: cls || 'grp-map-label', size: fontS });
    const note = (words) => ({ words, cls: 'grp-map-note', size: fontS * 0.8 });
    const label = (rank, s, clear, m, lines) => labels.push({ rank, x: s[0], y: s[1], clear, mark: m, lines });
    o.cands.forEach((c) => {
        const s = screen(c.p);
        // A spot that cannot be picked is dashed as the way in is, its dash
        // sized to the marks (style.css sets none, which would outrank it).
        const closes = kindOf(c.r) === 'closes-exits';
        const ring = { cx: s[0], cy: s[1], r: nodeR * 0.9, class: closes ? 'grp-map-cannot' : 'grp-map-can', 'stroke-width': nodeR * 0.25 };
        if (closes) ring['stroke-dasharray'] = nodeR * 0.5;
        g.appendChild(svgNode('circle', ring));
        label(closes ? 3 : 4, s, nodeR * 0.9 + gap, mark(s, nodeR * 0.9), closes ? [name(c.r.name)].concat(noteLines(c.r.reason).map(note)) : [name(c.r.name)]);
    });
    // A slot is a tile with its name's number (SLOT_047 reads 047), the
    // whole name on hover.
    o.slotPts.forEach((x) => {
        const s = screen(x.p);
        tiles.push({ l: s[0] - side / 2, r: s[0] + side / 2, t: s[1] - side / 2, b: s[1] + side / 2 });
        const r = svgNode('rect', { x: s[0] - side / 2, y: s[1] - side / 2, width: side, height: side, rx: Math.min(nodeR * 0.5, side * 0.15), class: 'grp-map-slot', 'stroke-width': Math.min(nodeR * 0.15, side * 0.05) });
        const tip = svgNode('title', {});
        tip.textContent = x.n;
        r.appendChild(tip);
        g.appendChild(r);
        const m = /(\d+)$/.exec(x.n);
        const t = svgNode('text', { x: s[0], y: s[1] + numS * 0.35, 'text-anchor': 'middle', 'font-size': numS, class: 'grp-map-slot-name' });
        t.textContent = m ? m[1] : x.n;
        g.appendChild(t);
    });
    o.waits.forEach((x) => {
        const s = screen(x.p);
        g.appendChild(svgNode('circle', { cx: s[0], cy: s[1], r: nodeR * 1.1, class: 'grp-map-wait' }));
        label(1, s, nodeR * 1.1 + gap, mark(s, nodeR * 1.1), [name(x.n, 'grp-map-label grp-map-strong')]);
    });
    o.way.forEach((x) => {
        const s = screen(x.p);
        g.appendChild(svgNode('circle', { cx: s[0], cy: s[1], r: nodeR * 1.1, class: 'grp-map-wayin', 'stroke-width': nodeR * 0.25, 'stroke-dasharray': nodeR * 0.5 }));
        label(0, s, nodeR * 1.1 + gap, mark(s, nodeR * 1.1), [name(x.n), note('Way in')]);
    });
    o.lanes.forEach((l) => {
        if (!l.slots.length) return;
        const front = o.end(l.slots[0]), back = o.end(l.slots[l.slots.length - 1]);
        if (front) label(2, screen(front), side / 2 + gap, null, [note('Front')]);
        if (back && l.slots.length > 1) label(2, screen(back), side / 2 + gap, null, [note('Back')]);
    });
    // The way in, the waiting spots, the lane's ends and the spots that
    // close a way out take the nearest clear places first (rank).
    labels.sort((a, b) => a.rank - b.rank);
    placeLabels(labels, tiles, marks, o.aisles);
    labels.forEach((lb) => {
        let y = lb.at.y;
        lb.at.lines.forEach((ln) => {
            const t = svgNode('text', { x: lb.at.x, y: y + ln.size * 0.85, 'text-anchor': lb.at.a, 'font-size': ln.size, class: ln.cls });
            t.textContent = ln.words;
            g.appendChild(t);
            y += ln.size * LABEL_LINE;
        });
    });
    return g;
}
