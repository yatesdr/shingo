// composer-render.js: the station's changeover modal, entered two ways by the
// process's HMI setup switch (flow_composer_enabled). Off: CHANGEOVER lists the
// styles an engineer made, and a tap asks "Change over to <style>?" then Start;
// the floor sets nothing up, and the server refuses a flow write from it
// (engine.gateRefusal). On: the styles, then every part the process runs; a
// part leads to how the press runs it, Use style or Set up new, the engineer's
// recipe (asked only when several fit), the spots, and the same check. The
// words are the desktop's: a Recipe is spots and robot moves with no part, a
// style is a recipe with its parts on it. A screen shows when it has a question:
//   saved     setup off: the styles, searchable by name, part or CATID
//   confirm   setup off, a style tapped: its name, Back and Start
//   part      setup on: the styles, then the part list
//   newpart   setup on, a part Core does not have: its number, standard pack,
//             carrier, CATID and tote numbers, sent to Core (POST
//             /api/processes/{id}/parts); done goes on to count with it
//   count     One Part, One Spot / Two Parts, Two Spots / One Part, Two Spots,
//             the ones a recipe here can run, skipped when that is one
//   second    the second part, the codes one character off the first leading;
//             asked by the groups' name ("The Right Hand part?") when every
//             recipe that runs two parts has groups
//   reuse     the styles these parts already run in: use one, or set up
//   which     the recipes that fit, by name, each with its picture
//   positions the recipe's places on the cell picture; tap one, then a place
//             marked "move here", where the engineer's recipes allow (or, on a
//             recipe with groups, its groups)
//   go        what the changeover does, the press it makes, the trips, Start
//   none      no recipe here takes these parts: an engineer sets it up
//   started   the tick, back to the board by itself
// Which recipe, Spots and Go draw the cell by relation (relationOpts).

import { renderFlowPicture } from './operator-flow.js';
import { esc } from '/static/shared/esc.js';
import { HELD_SUB, robotLine, startChangeover } from '/static/js/changeover-start.js';
import { postAnswer } from './operator-util.js';
import { binsKnown, CORE_NOT_ANSWERED } from './operator-board-model.js';

const M = () => window.ComposerModel;

// ── module state ─────────────────────────────────────────────────────────────
let view = null;        // the station view, as the board has it
let flowPayload = null; // the composer's own read — see ensureFlow
let flowPayloadFor = 0;
let flowPending = null;
let flowPendingFor = 0;
let screen = null;
let picks = [];         // part codes, in tap order
let split = false;      // One Part, Two Spots: the one pick fills both spots
let fresh = false;      // Set up new: do not reuse a style these parts run in
let chosen = 0;         // the style tapped, by style id, or 0
let recipe = null;      // the recipe (preset card) the parts mint from, or null
let moves = {};         // the Spots step's moves: recipe node → node
let opened = {};        // the moves the Spots step opened on (the pre-fill): a chip is a change from these
let selected = '';      // the recipe place the Spots step is moving (its recipe node)
let preview = null;     // the last mint preview's answer
let previewStatus = 0;
let previewAbort = null;
let countdown = null;
let confirmAnswer = null; // the open START confirm's resolve (startUI), null when none
let np = null;          // the New part form's state while it is open (npBlank)

const $ = id => document.getElementById(id);

function processID() { return view && view.process ? view.process.id : 0; }
function stationID() { return view && view.station ? view.station.id : 0; }
function stationName() { return (view && view.station && view.station.name) || ''; }
// HMI setup: the floor may set styles up here. Off, the station only
// offers the ones that exist.
function setupOn() { return !!(view && view.process && view.process.flow_composer_enabled); }
function runningID() { return (view && view.process && view.process.active_style_id) || 0; }
// The view's picker block: every live style with its parts. Polled, so a style
// minted a minute ago is here without a re-fetch.
function comp() { return (view && view.composer) || {}; }
function styles() { return comp().styles || []; }
// The composer's own read, fetched on CHANGEOVER: part rows, recipe cards and
// the cell picture.
function flow() { return flowPayload || {}; }
function presets() { return flow().presets || []; }
function partRows() { return flow().part_rows || []; }
function cell() { return (flowPayload && flowPayload.cell) || (view && view.cell) || { positions: [] }; }

function partsOf(s) { return (s.parts || []).map(p => p.payload_code || p); }
function produceSlots(p) { return (p.slots || []).filter(s => s.role === 'produce').length; }

// How many spots the picks fill: one per part, or two for One Part, Two Spots.
function spotsWanted() { return split ? 2 : picks.length; }

// The styles that run exactly these parts on this many spots — the
// server asks the same question at Go (engine.resolveByParts).
function savedMatches() {
    const want = picks.slice().sort().join('\x1f');
    return styles().filter(s => partsOf(s).slice().sort().join('\x1f') === want && (s.spots || 0) === spotsWanted());
}

// FIT: a recipe takes the parts when it has one slot per spot, and two spots
// need two PRODUCE slots — a weld cell's consume + produce recipe has two
// slots and one made part. The latest version of each name only.
function fits() {
    const n = spotsWanted();
    return presets().filter(p => (p.slots || []).length === n && (n === 1 || produceSlots(p) === n));
}

// The ways this cell can run a part, by the recipes it has.
function countOffers() {
    const out = [];
    if (presets().some(p => (p.slots || []).length === 1)) out.push('one');
    if (presets().some(p => (p.slots || []).length === 2 && produceSlots(p) === 2)) out.push('two', 'split');
    return out;
}

// A code one character off another of the same length — the plant numbers a
// left/right pair that way (SYN44 / SYN45), but which neighbour is the pair is
// not assumed: both sides lead the list.
function oneCharOff(a, b) {
    if (!a || !b || a.length !== b.length || a === b) return false;
    let n = 0;
    for (let i = 0; i < a.length; i++) if (a[i] !== b[i] && ++n > 1) return false;
    return n === 1;
}

function ensureFlow() {
    const pid = processID();
    if (flowPayload && flowPayloadFor === pid) return Promise.resolve(flowPayload);
    if (flowPending && flowPendingFor === pid) return flowPending;
    flowPendingFor = pid;
    flowPending = fetch('/api/operator-stations/' + stationID() + '/composer')
        .then(r => (r.ok ? r.json() : null))
        .then(p => {
            if (p) { flowPayload = p; flowPayloadFor = pid; }
            flowPending = null;
            return flowPayload;
        })
        .catch(() => { flowPending = null; return null; });
    return flowPending;
}

// ── root ─────────────────────────────────────────────────────────────────────
// show() rather than root() at every draw site: the root is created hidden,
// and a screen drawn into it without clearing `hidden` renders into a box
// nobody can see.
// A screen drawn over START's open confirm answers it as its CANCEL
// (keepOpenConfirm).
function show() {
    const r = root();
    r.hidden = false;
    keepOpenConfirm();
    return r;
}

function root() {
    let r = $('os-composer');
    if (r) return r;
    r = document.createElement('div');
    r.id = 'os-composer';
    r.className = 'os-comp-root';
    r.hidden = true;
    document.body.appendChild(r);
    r.addEventListener('click', onClick);
    return r;
}

function reset() {
    picks = []; split = false; fresh = false; chosen = 0;
    recipe = null; moves = {}; opened = {}; selected = ''; preview = null;
    np = null;
}

export function close() {
    const r = root();
    r.hidden = true;
    r.innerHTML = '';
    screen = null;
    reset();
    // THE HELD PAYLOAD GOES WITH THE SESSION IT WAS FETCHED FOR. An HMI runs
    // for weeks and a part set edited on the desktop fires nothing this page
    // listens to; clearing here makes the boundary the changeover session.
    flowPayload = null;
    flowPayloadFor = 0;
    if (countdown) { clearInterval(countdown); countdown = null; }
    if (previewAbort) { previewAbort.abort(); previewAbort = null; }
    keepOpenConfirm();
}

// ── open ─────────────────────────────────────────────────────────────────────
// The composer read is the part rows, the recipe cards and the card's picture:
// setup off shows none of them, so it is not fetched.
// targetStyleID, when the view lists it, opens on that style as a tap on its
// row would: the CATID prompt's one mapped style.
export function openPicker(v, targetStyleID) {
    if (v) view = v;
    if (targetStyleID && styles().some(s => s.id === targetStyleID)) { onSaved(targetStyleID); return; }
    reset();
    screen = setupOn() ? 'part' : 'saved';
    drawPartSheet('Change over to');
    if (screen === 'part') ensureFlow().then(() => { if (listing()) drawRows(''); });
}

function listing() { return screen === 'part' || screen === 'second' || screen === 'saved'; }

// The sheet's frame: a title, the search field and the rows' box. The field
// filters the rows as a part number is typed, and a tap on it raises the touch
// screen's keyboard: it takes the device's own text input, and it is not
// focused on open, so the keyboard comes up when the operator asks for it, not
// over the rows of someone who only taps one.
function drawPartSheet(title) {
    show().innerHTML =
        '<div class="os-comp-scrim on"></div>' +
        '<div class="os-comp-sheet on" role="dialog" aria-label="' + esc(title) + '">' +
        '<div class="os-comp-sheet-h"><h2>' + esc(title) + '</h2>' +
        '<label class="os-comp-search">' +
        '<svg class="mag" width="18" height="18" viewBox="0 0 18 18" aria-hidden="true">' +
        '<circle cx="7.5" cy="7.5" r="5.5" fill="none" stroke="currentColor" stroke-width="1.6"/>' +
        '<path d="M11.5 11.5 L16 16" stroke="currentColor" stroke-width="1.6" stroke-linecap="round"/></svg>' +
        '<input id="os-comp-q" type="text" autocomplete="off" ' +
        'placeholder="type a part number"></label>' +
        '<button class="os-btn os-btn-quiet" data-act="close">Close</button></div>' +
        '<div class="os-comp-sheet-b" id="os-comp-pick"><div class="grp"><span class="n">Loading…</span></div></div></div>';
    drawRows('');
    const q = $('os-comp-q');
    if (q) q.addEventListener('input', () => drawRows(q.value));
}

// CORE'S WORD ON THE PARTS, read from the same feed the board reads — the
// view's sourcing_by_style, keyed by style NAME. A red row stays TAPPABLE: the
// operator is authoritative, and the colour is information, not a gate.
function verdict(styleName) {
    const src = ((view && view.sourcing_by_style) || {})[styleName] || null;
    switch (src && src.code) {
        case 'green': return { cls: 'ok', text: 'Parts available' };
        case 'red': return { cls: 'no', text: 'No bin at Core', note: src.note || '' };
        case 'yellow': return { cls: 'unv', text: 'Running low', note: src.note || '' };
        case 'not_configured': return { cls: 'unv', text: 'Not checked at Core', note: src.note || '' };
        case 'unchecked': return { cls: 'unv', text: 'Stock not checked' };
        default: return { cls: 'unv', text: 'Unverified' };
    }
}

function spotsWord(n) { return n === 1 ? '1 spot' : (n || 0) + ' spots'; }

// One style row: its name, its parts and spots, Core's word on it. The
// running one says so. A CATID is still searched (drawRows) and not printed:
// the floor knows a part by its number. Core's note on the word rides the meta
// line (here and in partRow), not a hover: the station is a touch panel.
function savedRow(s) {
    const running = s.id === runningID();
    const v = running ? { cls: 'ok', text: 'Running' } : verdict(s.name);
    const parts = partsOf(s).map(p => M().shortPart(p));
    const meta = [parts.join(' + '), spotsWord(s.spots || 0), (s.claim_nodes || []).join(', '),
        v.note || ''].filter(Boolean).join(' · ');
    return '<button class="os-comp-row" data-act="saved" data-style="' + esc(s.id) + '">' +
        '<span class="id">' + esc(s.name) + '</span>' +
        '<span class="meta">' + esc(meta) + '</span>' +
        '<span class="vd ' + v.cls + '">' + esc(v.text) + '</span></button>';
}

// One part row. The styles it runs in are named in it.
function partRow(r) {
    const runs = styles().filter(s => partsOf(s).indexOf(r.code) >= 0);
    const v = runs.length ? verdict(runs[0].name) : { cls: 'build', text: 'Not set up yet' };
    const meta = [r.name && r.name !== r.code ? r.name : '',
        runs.length ? 'in ' + runs.map(s => s.name).join(', ') : '', v.note || '']
        .filter(Boolean).join(' · ');
    return '<button class="os-comp-row" data-act="part" data-part="' + esc(r.code) + '">' +
        '<span class="id">' + esc(M().shortPart(r.code)) + '</span>' +
        '<span class="meta">' + esc(meta) + '</span>' +
        '<span class="vd ' + v.cls + '">' + esc(v.text) + '</span>' +
        '</button>';
}

// The styles in the order an operator looks for them: the running one,
// then the ones changed over to lately, then by name.
function savedInOrder() {
    const recent = comp().recent_targets || [];
    const rank = s => (s.id === runningID() ? -1 : (recent.indexOf(s.id) >= 0 ? recent.indexOf(s.id) : 99));
    return styles().slice().sort((a, b) => rank(a) - rank(b) || String(a.name).localeCompare(String(b.name)));
}

function grp(label, note) {
    return '<div class="grp"><span class="os-lbl">' + esc(label) + '</span><span class="n">' + esc(note) + '</span></div>';
}

function count(n, word) { return n + ' ' + word + (n === 1 ? '' : 's'); }

function processName() { return (view && view.process && view.process.name) || 'this process'; }

function drawRows(q) {
    const box = $('os-comp-pick');
    if (!box) return;
    if (!flowPayload && screen !== 'saved') { box.innerHTML = grp('', 'Loading…'); return; }
    const needle = String(q || '').trim().toLowerCase();
    const savedHay = s => [s.name, s.catid || ''].concat(partsOf(s)).join('  ').toLowerCase();
    const partHay = r => [r.code, r.name || '', r.catid || ''].join('  ').toLowerCase();
    let h = '';
    let shown = 0;
    if (screen !== 'second') {
        const saved = savedInOrder().filter(s => !needle || savedHay(s).indexOf(needle) >= 0);
        if (saved.length || screen === 'saved') h += grp('Styles', count(saved.length, 'style'));
        h += saved.map(savedRow).join('');
        shown += saved.length;
        if (screen === 'saved') {
            if (!saved.length) {
                h += grp('', (needle ? 'No style here matches that.' : 'This cell has no styles yet.') +
                    ' An engineer sets them up on the desktop: Processes › ' + processName() + ' › Styles.');
            }
            box.innerHTML = h;
            return;
        }
    }
    let rows = partRows();
    if (screen === 'second') rows = rows.filter(r => r.code !== picks[0]);
    rows = rows.filter(r => !needle || partHay(r).indexOf(needle) >= 0);
    if (screen === 'second') {
        // THE MATCHING HALF LEADS: the codes one character off the first part.
        const near = rows.filter(r => oneCharOff(r.code, picks[0]));
        if (near.length) h += grp('Matching half', 'one character off ' + M().shortPart(picks[0])) + near.map(partRow).join('');
        shown += near.length;
        rows = rows.filter(r => near.indexOf(r) < 0);
    }
    // THE NEW PART DOOR leads the part list where the composer read draws it
    // (setup on, Core answering, a carrier to offer); it stands in for the
    // engineer's sentence, since the floor can now add the part itself.
    const door = screen === 'part' && newPartDoor();
    h += grp(screen === 'second' ? 'All parts' : 'Set up a part', count(rows.length, 'part')) +
        (door ? newPartRow() : '') + rows.map(partRow).join('');
    shown += rows.length;
    if (!shown) {
        h += grp('', (needle ? 'Nothing in this cell’s parts matches that.' : 'This cell has no parts yet.') +
            (door ? '' : ' An engineer adds parts on the desktop: Processes › Settings › Parts this process runs.'));
    }
    box.innerHTML = h;
}

// ── a new part: asked of Core ────────────────────────────────────────────────
// Core makes it (its checks and the desktop's), and its yes is applied here
// before the answer reaches the page: the part is in the catalog and on this
// process's part list. The form sends what was typed; every refusal's
// sentence is the server's, the Edge's or Core's, with no second copy here.

// newPartDoor: the composer read says the door is drawn.
function newPartDoor() { return !!flow().new_part; }

function newPartRow() {
    return '<button class="os-comp-row" data-act="newpart">' +
        '<span class="id">New part</span>' +
        '<span class="meta">Not in the list? Core adds it, then you set it up.</span>' +
        '<span class="vd build">Add</span></button>';
}

// npBlank is the form's state: what each field holds, the carrier picked, an
// Add part in flight, and the outcome line ({cls, text}) or null.
function npBlank(part) {
    return { part: part || '', pack: '', carrier: '', catid: '', layers: '', perTote: '', sending: false, say: null };
}

// The typed fields by input id; the carrier is a chip, held in the state.
const NP_FIELDS = [['os-np-part', 'part'], ['os-np-pack', 'pack'], ['os-np-catid', 'catid'],
    ['os-np-layers', 'layers'], ['os-np-tote', 'perTote']];

// npRead snapshots the inputs into the state before any redraw replaces them.
function npRead() {
    for (const [id, key] of NP_FIELDS) {
        const el = $(id);
        if (el) np[key] = el.value;
    }
}

// openNewPart opens the form, the part number taken from the list's search
// when one was typed: it is usually the part the operator could not find.
function openNewPart(part) {
    np = npBlank(String(part || '').trim());
    screen = 'newpart';
    drawNewPart();
}

function npField(id, key, label, numeric) {
    return '<label class="os-comp-fld"><span class="os-lbl">' + esc(label) + '</span>' +
        '<input id="' + id + '" type="text" autocomplete="off"' + (numeric ? ' inputmode="numeric"' : '') +
        ' value="' + esc(np[key]) + '"></label>';
}

function drawNewPart() {
    const carriers = flow().carrier_types || [];
    const chip = c => '<button type="button" class="os-chip btn' + (np.carrier === c ? ' on' : '') +
        '" data-act="npcarrier" data-carrier="' + esc(c) + '" aria-pressed="' + (np.carrier === c) + '">' +
        esc(c) + '</button>';
    show().innerHTML =
        '<div class="os-comp-scrim on"></div>' +
        '<div class="os-comp-setup on"><div class="os-comp-card os-comp-newpart" role="dialog" aria-label="New part">' +
        '<div class="top"><div><span class="os-lbl">Change over to</span>' +
        '<h2>New part</h2>' +
        '<div class="desc">Core adds the part, then you set it up here.</div></div>' +
        '<button class="x" data-act="topart" aria-label="Back to the part list">&#10005;</button></div>' +
        '<div class="os-comp-form">' +
        npField('os-np-part', 'part', 'Part number') +
        npField('os-np-pack', 'pack', 'Standard pack · parts in a full bin', true) +
        '<div class="os-comp-fld wide"><span class="os-lbl">Carrier</span>' +
        '<div class="os-chips">' + carriers.map(chip).join('') + '</div></div>' +
        npField('os-np-catid', 'catid', 'CATID · optional') +
        '<div class="os-comp-fld wide"><span class="os-lbl">Totes · optional</span></div>' +
        npField('os-np-layers', 'layers', 'Tote layers', true) +
        npField('os-np-tote', 'perTote', 'Parts per tote', true) +
        '</div>' +
        '<div class="os-comp-say">' +
        (np.say ? '<div class="' + np.say.cls + '">' + esc(np.say.text) + '</div>' : '') + '</div>' +
        '<div class="os-comp-acts"><button class="os-btn os-btn-quiet os-btn-lg" data-act="topart">Back</button>' +
        '<button class="os-btn os-btn-primary os-btn-lg" data-sends="1" data-act="npsend"' + (np.sending ? ' disabled' : '') +
        '>Add part</button></div>' +
        '</div></div>';
}

// npWhole is a typed number for the wire: blank is null (not given); a whole
// number is itself; anything else is 0, which the server refuses with the
// field's own sentence.
function npWhole(v) {
    const s = String(v == null ? '' : v).trim();
    if (s === '') return null;
    return /^\d+$/.test(s) ? Number(s) : 0;
}

// npWire is the door's body (www partCreateBody).
function npWire(s) {
    return {
        station_id: stationID(), part_number: s.part.trim(), standard_pack: npWhole(s.pack) || 0,
        bin_type_code: s.carrier, catid: s.catid.trim(), tote_layers: npWhole(s.layers), uop_per_tote: npWhole(s.perTote),
    };
}

// PART_WAIT_MS is how long the page waits for Add part's answer: past the
// door's own wait for Core (engine partCreateWait, 35 s), so the door's word
// comes first.
// PIN: TestComposerModalJS
const PART_WAIT_MS = 45000;

// sendNewPart is Add part. The button disables itself on the first tap and
// the form says the request is sent while the request is out: the door holds
// the request until Core's word, early or late, for the ask's whole life
// (engine CreatePart). The outcomes:
//   - 200, done: Core made the part (or had, from this cell) and it is
//     applied here; the picker opens again on it (npDone);
//   - anything else: the server's sentence, and the form can be changed and
//     sent again: Core's no (409), no answer in the ask's life (504), or the
//     Edge's own refusal, or nothing at all, which the page has said (sendTap).
// A sheet closed while it waits takes nothing back: Core's yes is applied on
// the Edge all the same, and the read the picker fetches next lists the part.
async function sendNewPart() {
    if (!np || np.sending) return;
    npRead();
    np.sending = true;
    np.say = { cls: 'os-comp-pending', text: 'Request sent' };
    drawNewPart();
    const res = await postAnswer('/api/processes/' + processID() + '/parts', npWire(np), PART_WAIT_MS);
    if (screen !== 'newpart' || !np) return;   // closed while it was out
    if (res.status === 200) { npDone(res.body); return; }
    np.sending = false;
    np.say = res.said ? null : { cls: 'os-comp-refusal', text: (res.body && res.body.error) || ('Core did not add the part (' + res.status + ').') };
    drawNewPart();
}

// npDone opens the picker again on the new part. The held composer read goes
// with close(); the read openPicker fetches lists the part, and the recipe
// cards that read carries are what the next screen asks with.
function npDone(answer) {
    const code = answer && answer.payload && answer.payload.code;
    close();
    openPicker();
    if (!code) return;
    ensureFlow().then(() => { if (screen === 'part') onPart(code); });
}

// ── a style, tapped ───────────────────────────────────────────────────
function onSaved(id) {
    const s = styles().find(x => x.id === id);
    if (!s) return;
    reset();
    chosen = s.id;
    picks = partsOf(s);
    if (!setupOn()) { screen = 'confirm'; drawConfirm(s); return; }
    go();
}

// startButton is START: grey and CORE_NOT_ANSWERED while this station's Edge
// holds no bins from Core (binsKnown); the view that says so lights it
// (setView). After a restart the kept bins light it, and the START asks Core.
// PIN: TestComposerModalJS
function startButton(words) {
    const heard = binsKnown(view);
    return '<button class="os-btn os-btn-primary os-btn-lg" data-sends="1" data-act="start"' + (heard ? '' : ' disabled') + '>' +
        (heard ? words : CORE_NOT_ANSWERED) + '</button>';
}

// The confirm, setup off: the style's name, Back and Start. The running style
// says so in the card's words and offers no Start. A refused start lands in
// .os-comp-say (showRefusal).
function drawConfirm(s) {
    const running = s.id === runningID();
    show().innerHTML =
        '<div class="os-comp-scrim on"></div>' +
        '<div class="os-comp-setup on"><div class="os-comp-card os-comp-confirm" role="dialog" aria-label="Change over">' +
        '<div class="top"><div><h2>' + esc(running ? s.name : 'Change over to ' + s.name + '?') + '</h2>' +
        (running ? '<div class="desc">' + esc(s.name) + ' is already running — there is nothing to change over.</div>' : '') +
        '</div></div>' +
        '<div class="os-comp-say"></div>' +
        '<div class="os-comp-acts"><button class="os-btn os-btn-quiet os-btn-lg" data-act="back">Back</button>' +
        (running ? '' : startButton('Start')) +
        '</div></div></div>';
}

async function startSaved() {
    const btn = root().querySelector('[data-act="start"]');
    if (btn) btn.disabled = true;
    const s = styles().find(x => x.id === chosen) || { name: '' };
    const ui = startUI({ style_name: s.name });
    const url = '/api/processes/' + processID() + '/changeover/start';
    const started = await startChangeover((body) => postAnswer(url, body), {
        to_style_id: chosen, called_by: stationName(),
    }, ui);
    if (started.cancelled) return;
    if (!started.ok) { showRefusal(started); return; }
    if (!ui.held) openStarted({ style_name: s.name });
}

// startUI is startChangeover's ui on the station (changeover-start.js): the
// confirm in the composer's own card, its CONFIRM and CANCEL taps answered by
// answerConfirm, CANCEL going back to the screen START was pressed on; and the
// held page, the started screen listing each robot sent home, which goes back
// to the board once every robot is accepted or cancelled. res is what the
// started screen names.
function startUI(res) {
    const ui = {
        held: false,
        confirm: (sentence) => new Promise((resolve) => {
            show().innerHTML =
                '<div class="os-comp-scrim on"></div>' +
                '<div class="os-comp-setup on"><div class="os-comp-card os-comp-confirm" role="dialog" ' +
                'aria-label="Confirm the changeover"><div class="top"><div><h2>Confirm the changeover</h2>' +
                '<div class="os-confirm-sentence">' + esc(sentence) + '</div></div></div>' +
                '<div class="os-comp-say"></div>' +
                '<div class="os-comp-acts"><button class="os-btn os-btn-quiet os-btn-lg" data-act="cocancel">' +
                'CANCEL</button><button class="os-btn os-btn-primary os-btn-lg" data-sends="1" data-act="coconfirm">' +
                'CONFIRM</button></div></div></div>';
            confirmAnswer = resolve;
        }),
        hold: (robots) => {
            ui.held = true;
            openStarted(res, false, robots);
            return drawHeld;
        },
        release: () => { if (screen === 'started') close(); },
    };
    return ui;
}

// answerConfirm answers the open START confirm (startUI) once: CONFIRM greys
// its button while the confirmed START is out, CANCEL goes back. CANCEL goes
// back too once that START was refused or not answered, its card still up.
function answerConfirm(yes) {
    const resolve = confirmAnswer;
    confirmAnswer = null;
    if (!resolve) {
        if (!yes) back();
        return;
    }
    if (yes) {
        const btn = root().querySelector('[data-act="coconfirm"]');
        if (btn) btn.disabled = true;
    }
    resolve(yes);
    if (!yes) back();
}

// keepOpenConfirm answers the open START confirm (startUI) as its CANCEL,
// nothing posted, when its card leaves the screen unanswered: another screen
// drawn in its place (show) or the composer closed (close). The START that
// asked is answered, cancelled. PIN: TestComposerModalJS
function keepOpenConfirm() {
    const resolve = confirmAnswer;
    confirmAnswer = null;
    if (resolve) resolve(false);
}

// drawHeld writes each held robot's line on the started screen.
function drawHeld(robots) {
    const ul = $('os-comp-held');
    if (ul) ul.innerHTML = robots.map(r => '<li>' + esc(robotLine(r)) + '</li>').join('');
}

// ── a part, and how the press runs it ────────────────────────────────────────
function onPart(code) {
    if (screen === 'second') { picks = [picks[0], code]; afterParts(); return; }
    picks = [code];
    split = false;
    const offers = countOffers();
    if (offers.length > 1) { screen = 'count'; drawCount(offers); return; }
    afterParts();
}

function drawCount(offers) {
    const btn = (act, label, desc) => offers.indexOf(act) < 0 ? '' :
        '<button class="os-btn os-btn-lg os-comp-way" data-act="' + act + '"><span>' + esc(label) +
        '</span><span class="d">' + esc(desc) + '</span></button>';
    show().innerHTML =
        '<div class="os-comp-scrim on"></div>' +
        '<div class="os-comp-setup on"><div class="os-comp-card">' +
        '<div class="top"><div><span class="os-lbl">Change over to</span>' +
        '<h2>' + esc(M().shortPart(picks[0])) + '</h2>' +
        '<div class="desc">how does the line run it?</div></div>' +
        '<button class="x" data-act="topart" aria-label="Back to the part list">&#10005;</button></div>' +
        '<div class="os-comp-ways">' +
        btn('one', 'One Part, One Spot', 'one part, one bin') +
        btn('two', 'Two Parts, Two Spots', 'pick the second part; one bin each') +
        btn('split', 'One Part, Two Spots', 'each stroke split into two bins') +
        '</div></div></div>';
}

// The parts are known: offer the styles they already run in, or set up.
function afterParts() {
    const matches = savedMatches();
    if (matches.length && !fresh) { screen = 'reuse'; drawReuse(matches); return; }
    toRecipe();
}

function drawReuse(matches) {
    show().innerHTML =
        '<div class="os-comp-scrim on"></div>' +
        '<div class="os-comp-setup on"><div class="os-comp-card">' +
        '<div class="top"><div><span class="os-lbl">Change over to</span>' +
        '<h2>' + esc(picksLabel()) + '</h2>' +
        '<div class="desc">' + (matches.length === 1 ? 'there is a saved style for this'
            : 'there are ' + matches.length + ' saved styles for this') + '</div></div>' +
        '<button class="x" data-act="topart" aria-label="Back to the part list">&#10005;</button></div>' +
        '<div class="os-comp-ways">' +
        matches.map(s => '<button class="os-btn os-btn-lg os-comp-way" data-act="saved" data-style="' + esc(s.id) + '">' +
            '<span>Use saved style</span><span class="d">' + esc(s.name + ' · ' + (s.claim_nodes || []).join(', ')) +
            '</span></button>').join('') +
        '<button class="os-btn os-btn-lg os-comp-way" data-act="setupnew"><span>Set up new</span>' +
        '<span class="d">pick a recipe and its spots</span></button>' +
        '</div></div></div>';
}

// picksLabel names the picks. The parts are asked by hand when the recipes
// have groups: the second part is "the Right Hand part", and Two Parts, Two
// Spots names each pick by its slot's group ("SYN44 (Left Hand) + SYN45 (Right
// Hand)"). Words only: the first pick goes on the first slot, so tap order is
// the hand, except where a part's own history puts it elsewhere (the server
// places it; Go draws where it lands). A saved style places its parts by its
// own claims, so reuse and a style tapped name no hand.
function picksLabel() {
    const hands = picks.length === 2 && !split && !chosen && screen !== 'reuse' ? handNames() : null;
    const parts = picks.map((p, i) => M().shortPart(p) + (hands ? ' (' + hands[i] + ')' : '')).join(' + ');
    return split ? parts + ' · One Part, Two Spots' : parts;
}

// handNames is the group names the two parts are asked by, slot by slot: the
// chosen recipe's, or, before one is chosen, those every recipe that runs two
// parts agrees on. null when one has no groups or the names differ.
function handNames() {
    const cards = recipe ? [recipe] : presets().filter(p => (p.slots || []).length === 2 && produceSlots(p) === 2);
    const names = cards.map(handsOf);
    if (!names.length || names.some(n => !n || n.length !== 2)) return null;
    return names.every(n => n.join('\x1f') === names[0].join('\x1f')) ? names[0] : null;
}

// handsOf is a card's group name for each slot (its group is the one `of` its
// ★ head), or null when a slot has none.
function handsOf(p) {
    const out = (p.slots || []).map(sl => {
        const g = (p.groups || []).find(x => (sl.nodes || []).indexOf(x.of) >= 0);
        return g ? g.name : '';
    });
    return out.length && out.every(Boolean) ? out : null;
}

function secondTitle() {
    const hands = handNames();
    return hands ? 'The ' + hands[1] + ' part?' : 'Second part';
}

// ── which recipe ─────────────────────────────────────────────────────────────
// A stale recipe is shown, not offered: one that names a node the cell no
// longer has carries the server's sentence (card.stale) and the mint would
// refuse it, so its card says why and is not a tap target, and the screen is
// not skipped past it (toRecipe), so the operator sees the sentence rather
// than a recipe that went missing.
function stale(p) { return (p.stale || []).length > 0; }

function toRecipe() {
    const f = fits();
    if (!f.length) { screen = 'none'; drawNone(); return; }
    if (f.length === 1 && !stale(f[0])) { chooseRecipe(f[0]); return; }
    screen = 'which';
    drawWhich(f);
}

// Setting up passes the Positions screen: the operator sees where the
// recipe puts the parts and may move a spot before anything is saved.
function toPositions() { screen = 'positions'; selected = ''; drawPositions(); }

// chooseRecipe takes a recipe to the Spots step, its places pre-filled where
// the last style that used it on this cell has them: the card's last_moves as
// shipped, which the server has already kept to what the Spots step allows
// (domain.LegalSpotMoves): a suggestion the operator sees and may change, not
// a step skipped.
function chooseRecipe(r) {
    recipe = r;
    moves = Object.assign({}, r.last_moves || {});
    opened = Object.assign({}, moves);
    toPositions();
}

function drawNone() {
    show().innerHTML =
        '<div class="os-comp-scrim on"></div>' +
        '<div class="os-comp-setup on"><div class="os-comp-card">' +
        '<div class="top"><div><span class="os-lbl">Change over to</span>' +
        '<h2>' + esc(picksLabel()) + '</h2>' +
        '<div class="desc">no recipe on this cell runs ' + (picks.length === 1 && !split ? 'this part' : 'this') + '</div></div>' +
        '<button class="x" data-act="topart" aria-label="Back to the part list">&#10005;</button></div>' +
        '<div class="os-comp-note">An engineer adds the recipe on the desktop: Processes › ' + esc(processName()) +
        ' › Recipes.</div></div></div>';
}

// The recipe drawn on THIS cell's picture: the composer model fed the recipe's
// cells and the picks on their slots, and the board's own renderer, by
// relation (relationOpts).
function recipePicture(p, opts) {
    const s = pictureState(renamedCells(p, moves), recipeAdvanced(p, moves));
    // The picks on their slots, in slot order — what Go's placement will say
    // unless a part's own history puts it elsewhere. One Part, Two Spots puts
    // the one part on both.
    (p.slots || []).forEach((slot, i) => {
        const code = split ? picks[0] : picks[i];
        if (!code) return;
        for (const n of slot.nodes) {
            const to = moves[n] || n;
            if (s.cells[to]) s.cells[to].part = code;
        }
    });
    return drawPicture(s, opts);
}

// cellsPicture draws a flow given as cells with their parts on — what the
// mint preview says the changeover goes to.
function cellsPicture(cells, opts) {
    const s = pictureState(cells, cellsAdvanced(cells));
    for (const c of cells) {
        if (c.payload_code && s.cells[c.core_node_name]) s.cells[c.core_node_name].part = c.payload_code;
    }
    return drawPicture(s, opts);
}

// pictureState is the composer model a picture is drawn from. advanced is
// node → Advanced as the cards' lines read it (cellAdvanced): the only thing
// on the station that reads one is which robot fetches the empty. Absent, the
// lines say the minted default.
function pictureState(cells, advanced) {
    const model = M().init({
        styleId: 0, styleName: '', shape: true, flowspec: window.FLOWSPEC || null,
        positions: (cell().positions || []).map(x => ({ core_node_name: x.core_node_name, kind: x.kind, sequence: x.sequence })),
        routing: [], claims: [], parts: [], processClaims: [], groups: cell().groups || {},
        advanced: advanced || {},
    });
    return M().reduce(model, { type: 'applyPreset', preset: { cells: cells } });
}

// cellsAdvanced is the Advanced each cell carries, by node: the mint
// preview's cells (a minted style's laid on by its recipe, a saved style's
// robot from its claims).
function cellsAdvanced(cells) {
    const out = {};
    for (const c of cells || []) if (c.advanced) out[c.core_node_name] = c.advanced;
    return out;
}

// recipeAdvanced is a recipe card's robot, by node after the moves: the
// station's read keeps one Advanced field on a group, Robot 2 fetching the
// empty (service cardGroups), and it is the group's ★ spot's.
function recipeAdvanced(p, mv) {
    const out = {};
    for (const g of (p && p.groups) || []) {
        const r = g.advanced && g.advanced.refill_by;
        if (r && r !== 'clearing_robot') out[(mv && mv[g.of]) || g.of] = { refill_by: r };
    }
    return out;
}

// drawPicture returns the picture's markup and the size it reports: the
// relation picture is wider than the frame when its grid is, and the screen's
// svg takes that width and scrolls rather than clip it.
function drawPicture(s, opts) {
    const o = Object.assign({ selected: null, findings: {} }, opts || {});
    const svg = renderFlowPicture({ cell: M().pictureCells(s, cell()), station: view && view.station }, o);
    return { svg: svg, height: o.height || 560, width: o.width || 1280 };
}

// relationOpts is a recipe screen's ask of the picture (spotsPicture): drawn
// by relation, the card's places full where they stand after the moves (and
// the selection's targets on Spots), the rest faded, the groups' tags, and
// the pairing the layout holds still. extra is the screen's own (Which and
// Go keep usedOnly for the fallback, which draws today's module picture). No
// recipe (a saved style on Go): relation and the claims' own pairing.
function relationOpts(card, sel, extra) {
    const o = Object.assign({ relation: true }, extra || {});
    if (!card) return o;
    const pv = M().spotsPicture(card, moves, sel || '');
    return Object.assign(o, { active: pv.active, tags: pv.tags, pairs: pv.pairs },
        sel ? { targets: pv.targets } : {});
}

// svgOpen is a screen's svg element for a drawn picture, at the picture's own
// size, one user unit to one pixel.
function svgOpen(pic, id) {
    return '<svg' + (id ? ' id="' + id + '"' : '') + ' class="os-flow-picture" viewBox="0 0 ' + pic.width + ' ' + pic.height +
        '" width="' + pic.width + '" height="' + pic.height + '">';
}

// renamedCells is the recipe's cells with the Positions screen's moves
// applied to every place the picture draws, as the server renames them
// (engine.applyMoves). The server renames the tool-change marks too, which
// nothing on this screen reads.
function renamedCells(p, mv) {
    const r = n => (n && mv[n]) || n;
    return Object.keys(p.cells || {}).map(n => {
        const c = Object.assign({}, p.cells[n]);
        c.core_node_name = r(c.core_node_name || n);
        c.paired_core_node = r(c.paired_core_node);
        c.inbound_staging = r(c.inbound_staging);
        c.outbound_staging = r(c.outbound_staging);
        c.changeover_paired_staging = r(c.changeover_paired_staging);
        return c;
    });
}

function drawWhich(list) {
    const cards = list.map(p => {
        if (stale(p)) {
            return '<div class="os-comp-recipe stale" aria-disabled="true">' +
                '<span class="nm">' + esc(p.name) + '</span>' +
                '<span class="where">' + esc(p.where || '') + '</span>' +
                p.stale.map(t => '<span class="why">' + esc(t) + '</span>').join('') + '</div>';
        }
        const pic = recipePicture(p, relationOpts(p, '', { usedOnly: true }));
        return '<button class="os-comp-recipe" data-act="recipe" data-preset="' + esc(p.id) + '">' +
            '<span class="nm">' + esc(p.name) + '</span>' +
            '<span class="where">' + esc(p.where || '') + '</span>' +
            '<svg class="os-flow-picture" viewBox="0 0 ' + pic.width + ' ' + pic.height + '" preserveAspectRatio="xMidYMin meet">' +
            pic.svg + '</svg></button>';
    }).join('');
    show().innerHTML =
        '<div class="os-comp-scrim on"></div>' +
        '<div class="os-comp-sheet on" role="dialog" aria-label="Which recipe?">' +
        '<div class="os-comp-sheet-h"><h2>Which recipe? · ' + esc(picksLabel()) + '</h2>' +
        '<span class="sp"></span><button class="os-btn os-btn-quiet" data-act="topart">Back</button></div>' +
        '<div class="os-comp-which">' + cards + '</div></div>';
}

// ── spots ────────────────────────────────────────────────────────────────────
// drawPositions draws the recipe's places on the cell picture: tap one, then a
// place marked "move here". Same robot moves, a different node; mode, pairing
// and role stay the recipe's. Where each place may go is the card's (`spots`,
// domain.RecipeSpots), which the screen lights and the server holds
// (engine.applyMoves); nothing swaps. On a grouped recipe a spot's on-deck
// spot follows it (carry), and one chip says so ("PLN_010 → PLN_013 (on deck
// PLN_014) ✕"). A chip is a move the operator made (spotsChips against
// `opened`), its ✕ the undo (spotsUnmove). An on-deck spot with nowhere to go
// is left alone (spotsInert). The tapped card alone is the selection (selectCard).
function drawPositions() {
    const keep = scrollOfSpots();
    const opts = relationOpts(recipe, selected, { editable: true, selectCard: true,
        selected: selected ? (moves[selected] || selected) : null });
    const inert = M().spotsInert(recipe, moves);
    const inertAt = inert.map(n => moves[n] || n);
    if (opts.active) opts.active = opts.active.filter(n => inertAt.indexOf(n) < 0);
    const lit = opts.targets || [];
    const pic = recipePicture(recipe, opts);
    const list = M().spotsChips(recipe, moves, opened).map(c => {
        const s = placeOf(c.node);
        const job = s && s.job !== 'spot' ? jobWords(s) + ': ' : '';
        const follow = c.follow.map(n => followWord(placeOf(n)) + ' ' + (moves[n] || n));
        return '<button class="os-chip btn" data-act="unmove" data-node="' + esc(c.node) + '">' +
            esc(job + c.from + ' → ' + c.to + (follow.length ? ' (' + follow.join(', ') + ')' : '')) + ' ✕</button>';
    }).join('');
    const decks = ((recipe && recipe.spots) || []).some(s => s.job === 'on_deck' && inert.indexOf(s.node) < 0);
    const sel = selected ? placeOf(selected) : null;
    // THE HINT NAMES THE GROUP: "PLN_010 · Left Hand · where this part runs".
    const here = sel ? esc(moves[sel.node] || sel.node) + ' · ' + (sel.group ? esc(sel.group) + ' · ' : '') +
        esc(jobWords(sel)) + '. ' : '';
    const nowhere = sel && sel.group ? esc(sel.group) + ' has nowhere else for it' : 'Your recipes set up nowhere else for it';
    // Nothing selected, a grouped recipe opens where the cell last ran it and
    // names the cards a tap moves; an ungrouped one keeps v0's words.
    const opening = (recipe.groups || []).length
        ? 'Where this cell last ran the recipe. Tap a <b>line spot</b>' + (decks ? ' or an <b>on-deck spot</b>' : '') +
            ' to change it · as it is? <b>Next</b>'
        : 'This is where the parts go. Tap one to change where it is · as it is? <b>Next</b>';
    show().innerHTML =
        '<div class="os-comp-full">' +
        '<div class="os-comp-hdr"><h1>Spots · ' + esc(recipe.name) + '</h1>' +
        '<span class="sub">' + esc(picksLabel()) + '</span>' +
        '<span class="sp"></span><button class="os-btn os-btn-quiet" data-act="topart">Back</button></div>' +
        '<div class="os-comp-stage">' +
        '<div class="os-comp-hint">' + (sel
            ? here + (lit.length
                ? 'Tap a spot marked <b>move here</b> to use it instead'
                : nowhere + ' — an engineer adds one on the desktop') +
                ' · tap it again to leave it'
            : opening) +
        '</div>' +
        '<div class="os-comp-scroll">' + svgOpen(pic, 'os-comp-svg') + pic.svg + '</svg></div></div>' +
        '<div class="os-comp-bar"><div class="os-chips">' + list + '</div><span class="sp"></span>' +
        '<button class="os-btn os-btn-primary" data-act="next">Next</button></div></div>';
    fitSpots(pic, keep);
}

// THE PICTURE FITS THE SCREEN. fitSpots scales the Spots svg to its box, both
// ways, so every spot is on screen without a scroll: not up (a scale of 1 at
// most) and not below MIN_FIT, where a 114 px card would be smaller than the
// 56 px a finger needs (--os-touch-min). Past that floor the picture
// scrolls, and a redraw (every tap is one) puts the scroll back where it
// was: keep is the old box's scroll, read before the redraw replaced it.
const MIN_FIT = 0.5;
function fitSpots(pic, keep) {
    const r = root();
    const box = r.querySelector ? r.querySelector('.os-comp-scroll') : null;
    const svg = $('os-comp-svg');
    if (!box || !svg || !box.clientWidth || !box.clientHeight) return;
    const k = Math.max(MIN_FIT, Math.min(1, box.clientWidth / pic.width, box.clientHeight / pic.height));
    svg.setAttribute('width', String(Math.round(pic.width * k)));
    svg.setAttribute('height', String(Math.round(pic.height * k)));
    if (keep) { box.scrollLeft = keep.left; box.scrollTop = keep.top; }
}

// scrollOfSpots is the Spots picture's scroll before a redraw, or null when
// the Spots picture is not on screen.
function scrollOfSpots() {
    const svg = $('os-comp-svg');
    const box = svg && svg.parentNode;
    return box ? { left: box.scrollLeft || 0, top: box.scrollTop || 0 } : null;
}

// placeOf is the card's place for a recipe node, or null.
function placeOf(node) { return ((recipe && recipe.spots) || []).find(s => s.node === node) || null; }

// jobWords names a place's job in the card's own words (cardLines): an on-deck
// card is "on deck for PLN_010", a lane "Inbound staging for PLN_010", where it
// now serves. A spot is "where this part runs". A place the picture draws no
// card for (a lane chip) says its field's word (flowspec's label, fieldLabel)
// in the same shape.
function jobWords(s) {
    const at = n => moves[n] || n;
    if (s.job === 'spot') return 'where this part runs';
    const st = pictureState(renamedCells(recipe, moves), recipeAdvanced(recipe, moves));
    const words = M().cardLines(st, at(s.node)).join(' ');
    if (s.of && words.indexOf(at(s.of)) >= 0) return words;
    const row = (recipe.cells || {})[s.of] || {};
    const field = s.job === 'lane' ? (row.outbound_staging === s.node ? 'outbound_staging' : 'inbound_staging') : '';
    return (field ? M().fieldLabel(st, field) : 'on deck') + ' for ' + at(s.of);
}

// followWord is an attached place's job without its spot — "on deck" — for
// the chip of the spot it followed, which names the spot already.
function followWord(s) { return s ? jobWords(s).replace(/ for \S+$/, '') : ''; }

// A TAP ON THE SPOTS STEP is the model's to decide (composer-model spotsTap):
// a place of the recipe selects that place; a place marked "move here" takes
// the selected one, its own node putting it back; another place selects that
// one instead, and nothing swaps; anything else moves nothing.
function onPositionsTap(node) {
    if (!node) return;
    const t = M().spotsTap(recipe, moves, selected, node, M().spotsInert(recipe, moves));
    moves = t.moves;
    selected = t.selected;
    drawPositions();
}

// ── go ───────────────────────────────────────────────────────────────────────
function mintBody() {
    if (chosen) return M().savedBody(chosen, stationID());
    return M().mintBody(recipe ? Number(recipe.id) : 0, picks, stationID(), moves, { split: split, fresh: fresh });
}

function go() {
    screen = 'go';
    preview = null;
    drawGo();
    runPreview().then(() => { if (screen === 'go') drawGo(); });
}

// flow/preview's mint form: read-only. The preflight is asked here — Go is the
// one screen that shows Core's word on the parts.
async function runPreview() {
    if (previewAbort) previewAbort.abort();
    previewAbort = new AbortController();
    try {
        const res = await fetch('/api/processes/' + processID() + '/flow/preview?preflight=1', {
            method: 'POST', headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify(mintBody()), signal: previewAbort.signal,
        });
        previewStatus = res.status;
        preview = await res.json().catch(() => ({}));
    } catch (e) {
        if (e && e.name === 'AbortError') return;
        previewStatus = 0;
        preview = { error: 'Could not reach this edge.' };
    }
}

// orderRobots is who moves: the robots the planned orders name.
function orderRobots(pv) {
    const robots = [...new Set(M().orderSentences({ preview: pv }).map(o => o.robot))].sort();
    return robots.length === 2 ? 'Robot 1 and Robot 2' : robots.length === 1 ? 'Robot ' + robots[0] : '';
}

function andList(xs) {
    if (xs.length <= 1) return xs.join('');
    return xs.slice(0, -1).join(', ') + ' and ' + xs[xs.length - 1];
}

function uniq(xs) { return [...new Set(xs.filter(Boolean))]; }

// goSentences is what the changeover does, in the order it happens: the bins
// that come off and where they go, the parts that come on and from where, where
// a tool change holds each new bin until Tooling done, the wait for Release,
// and Core's word on the parts. Built from the planned orders, so it says what
// the robots will do rather than how many trips that is. The line is "the
// line", whatever it is (a weld cell is not a press).
function goSentences(pv) {
    const orders = M().orderSentences({ preview: pv });
    const out = [];
    const off = orders.filter(o => o.role === 'evac');
    if (off.length) {
        out.push('Takes the bins off ' + andList(uniq(off.map(o => o.from))) + ' to ' + andList(uniq(off.map(o => o.to))) + '.');
    }
    const byPart = {};
    for (const o of orders.filter(x => x.role === 'supply')) (byPart[o.what || ''] = byPart[o.what || ''] || []).push(o);
    for (const what of Object.keys(byPart)) {
        const legs = byPart[what];
        out.push('Brings ' + (what || 'a bin') + ' to ' + andList(uniq(legs.map(o => o.to))) +
            ' from ' + andList(uniq(legs.map(o => o.from))) + '.');
    }
    out.push(...holdSentences(orders));
    const released = orders.filter(o => !o.held);
    if (released.length) {
        out.push((released.length < orders.length ? 'Every other robot' : 'Each robot') +
            ' waits at the line until you press Release.');
    } else if (!orders.length && pv.order_count === 0) out.push('No robot has to move.');
    if (pv.preflight) {
        const pf = pv.preflight;
        if (pf.state === 'unchecked') out.push('Core could not be asked whether the parts are there.');
        else if (pf.state !== 'missing') out.push('Core has a bin for every part.');
        else {
            // "No bin" only for a part Core has none of at all (Absent); a part
            // whose bins are all spoken for is "none free right now".
            const absent = pf.absent || [];
            const busy = (pf.missing || []).filter(p => absent.indexOf(p) < 0);
            if (absent.length) out.push('Core has no bin for ' + andList(absent) + ': that delivery waits until it has one.');
            if (busy.length) out.push('Core has none free for ' + andList(busy) + ' right now: that delivery waits until one is free.');
        }
    }
    return out;
}

// holdSentences says where a tool change holds each new bin until Tooling
// done, one sentence per place, in the order the rows name them: at the spot
// picked for it, at its source (the robot waits under it there), or, for a bin
// that stays, out to its staging and back (the rows' hold, read off the
// planned steps: composer-model heldRows).
function holdSentences(orders) {
    const groups = [];
    for (const o of orders) {
        if (!o.hold) continue;
        const kind = o.role === 'back' ? 'back' : o.hold.atSource ? 'source' : 'pick';
        let g = groups.find(x => x.kind === kind && x.at === o.hold.at);
        if (!g) groups.push(g = { kind: kind, at: o.hold.at, lines: [] });
        g.lines.push(o.to);
    }
    return groups.map(g => {
        const lines = uniq(g.lines);
        const one = lines.length === 1;
        const who = andList(lines);
        if (g.kind === 'back') {
            return (one ? 'The bin on ' + who + ' steps out to ' + g.at + ' and comes back'
                : 'The bins on ' + who + ' step out to ' + g.at + ' and come back') + ' after Tooling done.';
        }
        const where = g.kind === 'source' ? (one ? 'its source, ' : 'their source, ') + g.at + ',' : g.at;
        return (one ? 'The new bin for ' + who + ' waits at ' : 'The new bins for ' + who + ' wait at ') +
            where + ' until Tooling done.';
    });
}

function goName(pv) { return (pv && pv.mint && pv.mint.style_name) || picksLabel(); }

function goKind(pv) {
    if (pv && pv.mint && pv.mint.minted) return 'New style' + (recipe ? ' from ' + recipe.name : '');
    return 'Saved style';
}

function drawGo() {
    const pv = preview;
    const name = goName(pv);
    let say, trips = '', acts, title = 'Change over to ' + name + '?';
    const back = '<button class="os-btn os-btn-quiet os-btn-lg" data-act="back">Back</button>';
    if (!pv) {
        say = '<p class="os-comp-sentence">Checking what this changeover does…</p>';
        acts = back;
    } else if (previewStatus === 404) {
        screen = 'none';
        drawNone();
        return;
    } else if (pv.running || (pv.mint && pv.mint.running)) {
        title = name;
        say = '<p class="os-comp-sentence">' + esc(name) + ' is already running — there is nothing to change over.</p>';
        acts = back;
    } else if (pv.error && !pv.actions) {
        say = '<p class="os-comp-sentence os-comp-refusal">' + esc(pv.error) + '</p>';
        acts = back;
    } else {
        say = goSentences(pv).map(t => '<p class="os-comp-sentence">' + esc(t) + '</p>').join('') +
            (pv.error ? '<div class="os-comp-refusal">' + esc(pv.error) + '</div>' : '');
        const orders = M().orderSentences({ preview: pv });
        if (orders.length) {
            trips = '<table class="os-comp-trips"><tr><th>Robot</th><th>From → to</th></tr>' +
                orders.map(o => '<tr><td class="r' + o.robot + '">Robot ' + o.robot + '</td><td>' +
                    esc(M().orderTrip(o)) + '</td></tr>').join('') + '</table>';
        }
        acts = back + (pv.error ? '' : startButton('Start changeover'));
    }
    // THE PRESS IT MAKES, ALWAYS DRAWN: the flow the changeover goes to, with
    // the parts on their spots, so the operator checks a picture rather than
    // reading a list of node names — by relation, faded and tagged as the
    // Spots step drew it, on the same held grid.
    let pic = '';
    const cells = pv && pv.mint && pv.mint.cells;
    if (cells && cells.length) {
        const p = cellsPicture(cells, relationOpts(chosen ? null : recipe, '', { usedOnly: true }));
        pic = '<div class="os-comp-scroll">' + svgOpen(p) + p.svg + '</svg></div>';
    }
    show().innerHTML =
        '<div class="os-comp-full os-comp-go">' +
        '<div class="os-comp-hdr"><h1>' + esc(title) + '</h1><span class="sub">' + esc(pv ? goKind(pv) : '') + '</span></div>' +
        '<div class="os-comp-stage"><div class="os-comp-say">' + say + '</div>' + pic +
        (trips ? '<div class="os-comp-tripbox">' + trips + '</div>' : '') + '</div>' +
        '<div class="os-comp-bar acts"><span class="sp"></span>' + acts + '</div></div>';
}

// ── start ────────────────────────────────────────────────────────────────────
// start opens, resolves or mints at Go (flow/mint), then starts the changeover
// on the fingerprint it returns. Nothing is written before it but a new part:
// every screen before Start is local state, and Go's words come from
// flow/preview's mint form (read-only). The New part form's Add part asks Core
// to make the part, its own act, so backing out afterwards leaves it made. The
// confirm's Start (startSaved) is changeover/start alone, with no fingerprint:
// no card was read, so there is nothing for one to hold the start to.
async function start() {
    const btn = root().querySelector('[data-act="start"]');
    if (btn) btn.disabled = true;
    const minted = await postAnswer('/api/processes/' + processID() + '/flow/mint', mintBody());
    if (!minted.ok) { showRefusal(minted); return; }
    const ui = startUI(minted.body);
    const url = '/api/processes/' + processID() + '/changeover/start';
    const started = await startChangeover((body) => postAnswer(url, body), {
        to_style_id: minted.body.style_id, called_by: stationName(),
        flow_fingerprint: minted.body.fingerprint,
    }, ui);
    // ANYTHING THAT IS NOT A 2xx IS NOT A STARTED CHANGEOVER: the engine's
    // refusals come back 400 and the stale fingerprint 409, and both are shown
    // by name on the screen the operator is standing on. A 409 naming a
    // confirm is Core's look, asked of the operator first (startUI).
    if (started.cancelled) return;
    if (!started.ok) { showRefusal(started, minted.body.minted); return; }
    if (!ui.held) openStarted(minted.body);
}

// showRefusal says a START's refused answer (postAnswer) on the screen it was
// pressed on and gives START back. One with no answer the page has said (sendTap).
function showRefusal(answer, minted) {
    const btn = root().querySelector('[data-act="start"]');
    if (btn) btn.disabled = false;
    const say = root().querySelector('.os-comp-say');
    if (!say || answer.said) return;
    let el = say.querySelector('.os-comp-refusal');
    if (!el) {
        el = document.createElement('div');
        el.className = 'os-comp-refusal';
        say.appendChild(el);
    }
    el.textContent = (minted ? 'The style was made, and the changeover was refused: ' : '') +
        (answer.body.error || ('The changeover was refused (' + answer.status + ')'));
}

// ── started ──────────────────────────────────────────────────────────────────
// 4 s countdown, no button, back to the board by itself.
function openStarted(res, hold, sentHome) {
    screen = 'started';
    const pv = preview || {};
    const n = typeof pv.order_count === 'number' ? ' · ' + pv.order_count + ' order' + (pv.order_count === 1 ? '' : 's') : '';
    const robots = orderRobots(pv);
    // A list of facts, not a sentence: no full stop after the style's name.
    const line = ((res && res.style_name) || '') + n + (robots ? ' · ' + robots : '') +
        (res && res.minted ? ' · new style from ' + (recipe ? recipe.name : 'the recipe') : '');
    show().innerHTML =
        '<div class="os-comp-started on"><div class="ring">✓</div>' +
        '<h2>Changeover started</h2><p>' + esc(line) + '</p>' +
        (sentHome ? '<p>' + esc(HELD_SUB) + '</p><ul class="os-comp-held" id="os-comp-held"></ul>' : '') +
        '<span class="os-lbl">Started by ' + esc(stationName()) + ' · source HMI</span>' +
        (sentHome ? '' : '<div class="count" id="os-comp-count">back to the board in 4</div>') + '</div>';
    // The shot-only hold (see openFromHash), and the robots sent home, whose
    // last update lets the screen go (startUI).
    if (hold || sentHome) return;
    let k = 4;
    if (countdown) clearInterval(countdown);
    countdown = setInterval(() => {
        k--;
        const el = $('os-comp-count');
        if (k <= 0) { clearInterval(countdown); countdown = null; close(); return; }
        if (el) el.textContent = 'back to the board in ' + k;
    }, 1000);
}

// Back from Go returns to the screen before it: the spots when setting up,
// the list when a style was tapped.
function back() {
    if (chosen || !recipe) { openPicker(); return; }
    toPositions();
}

// ── events ───────────────────────────────────────────────────────────────────
function onClick(e) {
    const btn = e.target.closest && e.target.closest('[data-act]');
    if (!btn && screen === 'positions') {
        const lane = e.target.closest && e.target.closest('[data-staging]');
        const pos = e.target.closest && e.target.closest('[data-pos]');
        if (lane || pos) { e.stopPropagation(); onPositionsTap(lane ? lane.dataset.staging : pos.dataset.pos); }
        return;
    }
    if (!btn) return;
    e.stopPropagation();
    switch (btn.dataset.act) {
        case 'close': close(); break;
        case 'part': onPart(btn.dataset.part); break;
        case 'newpart': openNewPart(($('os-comp-q') || {}).value); break;
        case 'npcarrier': npRead(); np.carrier = btn.dataset.carrier; drawNewPart(); break;
        case 'npsend': sendNewPart(); break;
        case 'saved': onSaved(+btn.dataset.style); break;
        case 'topart': openPicker(); break;
        case 'back': back(); break;
        case 'coconfirm': answerConfirm(true); break;
        case 'cocancel': answerConfirm(false); break;
        case 'one': split = false; afterParts(); break;
        case 'two': split = false; screen = 'second'; drawPartSheet(secondTitle()); break;
        case 'split': split = true; afterParts(); break;
        case 'setupnew': fresh = true; toRecipe(); break;
        case 'recipe': {
            const r = presets().find(p => String(p.id) === btn.dataset.preset) || null;
            if (r) chooseRecipe(r);
            break;
        }
        case 'unmove': moves = M().spotsUnmove(recipe, moves, btn.dataset.node, opened); drawPositions(); break;
        case 'next': go(); break;
        case 'start': if (screen === 'confirm') startSaved(); else start(); break;
        default: break;
    }
}

// ── hash entry (shots) ───────────────────────────────────────────────────────
// openFromHash reads #compose=<screen>[;parts=A,B][;recipe=ID][;moves=X:Y,…]
// [;sel=NODE][;style=ID][;split=1][;hold=1]: it sets local UI state and writes
// nothing, which is how scripts/composer-shots.sh reaches each screen without
// driving the DOM. sel selects a recipe place on the Spots step;
// #compose=newpart opens the New part form (its part number from parts=)
// where the read draws the door, and only its Add part writes.
export function openFromHash() {
    const h = (window.location && window.location.hash) || '';
    const m = /#compose=([a-z]+)/.exec(h);
    if (!m) return false;
    const opt = name => { const x = new RegExp(';' + name + '=([^;]*)').exec(h); return x ? decodeURIComponent(x[1]) : ''; };
    reset();
    picks = opt('parts') ? opt('parts').split(',') : [];
    split = opt('split') === '1';
    chosen = Number(opt('style')) || 0;
    recipe = presets().find(p => String(p.id) === opt('recipe')) || null;
    moves = {};
    opened = Object.assign({}, (recipe && recipe.last_moves) || {});
    for (const pair of (opt('moves') ? opt('moves').split(',') : [])) {
        const [from, to] = pair.split(':');
        if (from && to) moves[from] = to;
    }
    selected = opt('sel');
    // ;hold=1 stops the started screen's countdown so a screenshot can catch
    // it. Local UI state, not a write.
    const hold = /;hold=1/.test(h);
    switch (m[1]) {
        case 'part': case 'saved': openPicker(); break;
        case 'newpart': if (newPartDoor()) openNewPart(picks[0]); break;
        case 'count': screen = 'count'; drawCount(countOffers()); break;
        case 'second': screen = 'second'; drawPartSheet(secondTitle()); break;
        case 'reuse': screen = 'reuse'; drawReuse(savedMatches()); break;
        case 'which': screen = 'which'; drawWhich(fits()); break;
        case 'positions': if (recipe) { screen = 'positions'; drawPositions(); } break;
        case 'none': screen = 'none'; drawNone(); break;
        case 'confirm': {
            const s = styles().find(x => x.id === chosen);
            if (s) { screen = 'confirm'; drawConfirm(s); }
            break;
        }
        case 'go': go(); break;
        case 'started':
            runPreview().then(() => openStarted({ style_name: (preview && preview.mint && preview.mint.style_name) || '',
                minted: !!(preview && preview.mint && preview.mint.minted) }, hold));
            break;
        default: return false;
    }
    return true;
}

// setView is the board's next view. A screen offering START is drawn again
// only when Core was heard or no longer is (startButton): a START that is out
// stays as its tap left it.
export function setView(v) {
    const heard = binsKnown(view);
    view = v;
    if (listing()) drawRows(($('os-comp-q') || {}).value || '');
    if (binsKnown(view) === heard) return;
    const s = styles().find(x => x.id === chosen);
    if (screen === 'confirm' && s) drawConfirm(s);
    else if (screen === 'go') drawGo();
}

// A page that throws renders the board underneath and photographs as a
// plausible shot. The shots harness reads this attribute and fails the run.
window.addEventListener('error', e => {
    try {
        document.body.dataset.composerError =
            String((e && (e.message || e.error)) || 'unknown').slice(0, 300);
    } catch (_) { /* nothing left to report with */ }
});

// ESCAPE PUTS THE MODAL AWAY, except over the started screen (it closes by its
// own countdown) and Go mid-start. The search field's text is filtering, not
// work, so nothing is asked. `screen` is the module's own state — asking root()
// here would CREATE the modal on a page that never opened it.
export function onEscape() {
    if (!screen || screen === 'started') return;
    if (['positions', 'which', 'count', 'reuse', 'none', 'confirm', 'newpart'].indexOf(screen) >= 0) { openPicker(); return; }
    close();
}

document.addEventListener('keydown', e => {
    if (e.key !== 'Escape') return;
    onEscape();
});

// A screen that changes size (a kiosk rotated, a window resized) fits the
// Spots picture again.
window.addEventListener('resize', () => { if (screen === 'positions' && recipe) drawPositions(); });

window.ComposerUI = { openPicker, close, setView, openFromHash, onEscape };

// THE HASH ENTRY FETCHES ITS OWN VIEW. On the live path the board hands one
// over (CHANGEOVER passes getView()), but a shot loads the page cold at a hash:
// this reads the same endpoints the board reads, once, and opens. Still no
// write — every screen below Start is local state and Go renders a preview.
function bootFromHash() {
    if (!/#compose=/.test((window.location && window.location.hash) || '')) return;
    const m = /\/operator\/station\/(\d+)/.exec(window.location.pathname || '');
    if (!m) return;
    fetch('/api/operator-stations/' + m[1] + '/view')
        .then(r => r.json())
        .then(v => {
            view = v;
            return fetch('/api/operator-stations/' + m[1] + '/cell')
                .then(r => (r.ok ? r.json() : null))
                .then(pic => { if (pic) view.cell = pic; })
                .catch(() => { /* the picture says there is nothing to draw */ });
        })
        .then(() => ensureFlow())
        .then(() => { openFromHash(); })
        .catch(() => { /* no view, no modal — the board still renders */ });
}

if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', bootFromHash);
else bootFromHash();
