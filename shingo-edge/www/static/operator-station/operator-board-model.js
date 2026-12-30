// operator-board-model.js: the loader and unloader board's model: the layout
// a station's tiles make, the parts each loader tile draws and which a running
// style uses, each served cell's coverage, the CLEAR panel's highlight, and the
// board a station of loader tiles draws (boardModel) with its fit (fitBoard).
// Every read of a loader tile is here, off tile.loader and view.serves (the
// keys BuildView ships, domain.TileLoader and domain.ServedRow), but a window's
// role, which tileRole reads through windowRole; a Go test reads this file's
// `tile.`, `loader.`, `row.`, `bin.` and `view.` reads and checks each is a key
// of the station's JSON. PIN: TestStationView_ModelReadsAreWireKeys
// Pure: no DOM and no fetch; it reads its arguments and operator-window-state.js.

'use strict';

import { cardModel, emptyCarrierHeld, CLEAR_RUNNING, isActiveStatus, leavesAsDemand, windowRole } from './operator-window-state.js';
import { countBracketed, countOfSaid, countReading } from '/static/shared/count-words.js';
import { uopRatio } from '/static/shared/count.js';

// ratioFor is a part's UOP ratio as the board knows it. code '' is the seat's
// bin: its own part's ratio when the view sends one (bin_ratio: the bin is
// another part than the claim's), else the claim's. A code that is the claim's
// part reads the claim's (NodeClaim.PiecesPerCycle); any other, the part's load
// template on a loader board (templates: the view's load_templates, count.js
// uopRatio); else 1, which shows a count as it always was. A pile of a part
// that is neither the tile's claim's nor on the board's templates reads in
// parts only.
export function ratioFor(templates, entry, code) {
    const claim = entry && entry.active_claim;
    if (claim && !code) return Number(entry.bin_ratio) || Number(claim.pieces_per_cycle) || 1;
    if (claim && code === claim.payload_code) return Number(claim.pieces_per_cycle) || 1;
    const t = templates && templates[code];
    return t ? uopRatio(t.items) : 1;
}

// tilePart is the part a node tile and its panel name: where the view says the
// bin bound here is a part the claim does not take (bin_part,
// StationNodeView.Part), that part with the claim's beside it as the part the
// position needs; else the claim's; '' with neither. A position is never shown
// holding the part its claim wants when its bin holds one the claim does not
// take; an allowed alternate's bin is named as the claim's part.
export function tilePart(entry) {
    const claim = entry && entry.active_claim;
    const needs = (claim && claim.payload_code) || '';
    const holds = entry && entry.bin_part;
    if (holds) return needs ? holds + ' (needs ' + needs + ')' : holds;
    return needs;
}

// tileCount is what a node tile shows of its count and its pack, press and
// assembly alike: UoP big, the parts small beside it. Above
// a ratio of 1 (the claim's part's, NodeClaim.PiecesPerCycle) the count and the
// pack read in UoP where they stood, and the parts the bin holds go under them:
// 404 of a pack of 800 at 8 a cycle reads 50 / 100 with "404 parts" under. At a
// ratio of 1, or a claim with no number, the count and the pack as they are and
// nothing under: the tile as it always was. A tile with no cart says nothing
// under (count-words.js countReading). binRatio is the view's bin_ratio: the
// bin bound here is another part, read at its own ratio; the pack is the
// claim's and reads at the claim's.
export function tileCount(claim, count, capacity, noCarrier, binRatio) {
    const ratio = claim ? Number(claim.pieces_per_cycle) || 1 : 1;
    const c = countReading(count, Number(binRatio) || ratio);
    return { count: c.big, capacity: countReading(capacity, ratio).big, parts: noCarrier ? '' : c.small };
}

// loaderOf is a tile's loader, or null on every tile that is not a Core
// loader's window or position.
export function loaderOf(tile) {
    return (tile && tile.loader) || null;
}

// tileRole is a loader tile's role as its window is worked, produce (a loader)
// or consume (an unloader): consume at a stage-2 window whatever Core's role
// (windowRole, operator-window-state.js). Every role read on the board goes
// through it.
export function tileRole(tile) {
    return windowRole(tile);
}

// takesBare: a window of a two-stage unloader's stage 2 (Core's takes_bare).
// It draws as an unloader's window (tileRole), and nothing on the glass asks a
// carrier into it: stage 1 or Core's stage-2 pull brings every cart.
export function takesBare(tile) {
    const loader = loaderOf(tile);
    return !!loader && !!loader.takes_bare;
}

// stageTwoOn is a stage-2 bare cart's card, the one place its words are
// decided: what goes on the cart, from the side the lines that source from
// this stage 2 are on (tile.loader.stage_two_side, the server's served pass).
// A produce line takes an empty (EMPTY ON), a consume line a full (FULL ON, the
// count defaulting to the pack); a partial goes on for either (PARTIAL ON, the
// count typed). With no line sourcing from here, EMPTY ON alone.
export function stageTwoOn(tile) {
    const loader = loaderOf(tile) || {};
    const side = loader.stage_two_side || '';
    const partial = loader.partial_parts || [];
    const full = side === 'consume' || side === 'mixed' ? (loader.full_parts || []) : [];
    const empty = side !== 'consume';
    let copy = 'Put an empty on.';
    if (side === 'consume') copy = 'Put a full on — count defaults to the pack. Or a partial — type the count.';
    else if (side === 'mixed') copy = 'Put an empty or a full on — a full\'s count defaults to the pack. Or a partial — type the count.';
    else if (partial.length) copy = 'Put an empty on, or a partial — type the count.';
    return { side: side, empty: empty, full: full, partial: partial, copy: copy };
}

// stageTwoBanner is the running banner's rows: the lines a stage-2 feeds, one
// chip per line and the bin types its running payload may ride, in words
// ("KD-1 or TOTE-1"). The server filters them (view.stage_two_banner: the
// served produce claims whose inbound source names this stage 2's windows —
// no other line, however close, rides); this gate keeps the banner off every
// board that is not a stage-2's, and returns null when there is no row to
// show: no banner, not an empty bar.
export function stageTwoBanner(view, tiles) {
    if (!tiles || !tiles.some(function (t) { return takesBare(t); })) return null;
    const rows = view.stage_two_banner;
    if (!Array.isArray(rows) || rows.length === 0) return null;
    return rows;
}

// partCodes is the parts a loader tile can load, in the loader's order.
export function partCodes(tile) {
    const loader = loaderOf(tile);
    return loader ? (loader.parts || []).map(function (p) { return p.code; }) : [];
}

// carriersOf is the bin types an unloader tile's CLEAR panels offer, from
// Core's catalog for the tile's parts, or every type in the catalog when the
// parts match none or there are none (service carriersFor). Empty when Core has
// sent no catalog: the panel then asks no type.
export function carriersOf(tile) {
    const loader = loaderOf(tile);
    return (loader && loader.carriers) || [];
}

// showsAllParts: the station's board lists every part this loader takes, not
// only what a running style needs (Core's bin_loaders.board_shows_all_parts,
// backfilled from replenishment = operator).
export function showsAllParts(tile) {
    const loader = loaderOf(tile);
    return !!loader && !!loader.board_shows_all_parts;
}

// isDedicated: a loader with a home per part (Core's dedicated_positions).
export function isDedicated(tile) {
    const loader = loaderOf(tile);
    return !!loader && loader.layout === 'dedicated_positions';
}

// clearsPartials: this dedicated loader's board asks for Clear partials (a
// home's full pulled so a buffer partial goes home). Off where Core's
// bin_loaders.no_clear_partials says so: the buffer section, its words and the
// header's FULL BIN OFF HOME are not drawn. Absent is on.
function clearsPartials(tile) {
    const loader = loaderOf(tile);
    return isDedicated(tile) && !loader.no_clear_partials;
}

// isUnloaderWindow: a window of a shared unloader, a stage 2's among them (a
// tap on a full is the CLEAR panel, on an empty the empty-cart panel).
export function isUnloaderWindow(tile) {
    return tileRole(tile) === 'consume' && !isDedicated(tile);
}

// ── the layout ───────────────────────────────────────────────────────────────

// boardLayout is the layout a station's claimed tiles make. A station whose
// every tile is a loader's draws the board (isBoard), which reads kind to give
// each tap its act (windowAct, boardBar); header is read only where loader and
// press tiles mix, on the node grid's header (renderHeader).
//
//   kind   'empty'    no tiles;
//          'homes'    every tile a loader's and one of them dedicated;
//          'payload'  every tile a loader's, none dedicated, not every one an
//                     unloader (with the board bar);
//          'grid'     every other station: a shared unloader's windows, or
//                     a loader beside a press.
//   header 'pull-full-from-home' on a station with a dedicated loader whose
//          Clear partials is on (clearsPartials);
//          'none' on a station whose dedicated loaders all have it off, on a
//          payload board, and on a station of one loader tile;
//          'changeover' (CHANGEOVER, or CUTOVER and CANCEL) otherwise.
export function boardLayout(tiles) {
    const loaders = tiles.filter(function (t) { return !!loaderOf(t); });
    const homes = loaders.some(isDedicated);
    const all = loaders.length >= 1 && loaders.length === tiles.length;
    const slots = all && !homes && loaders.every(isUnloaderWindow);
    let kind = 'grid';
    if (tiles.length === 0) kind = 'empty';
    else if (all && !slots) kind = homes ? 'homes' : 'payload';
    let header = 'changeover';
    if (loaders.some(clearsPartials)) header = 'pull-full-from-home';
    else if (homes) header = 'none';
    else if (kind === 'payload' || (tiles.length === 1 && loaders.length === 1)) header = 'none';
    return { kind: kind, header: header, loaders: loaders };
}

// ── the parts a running style uses ───────────────────────────────────────────

// servedRole is the role of the cells a tile serves: a loader fills cells that
// consume, an unloader empties cells that produce.
function servedRole(tile) {
    return tileRole(tile) === 'produce' ? 'consume' : 'produce';
}

// activeParts is the tile's parts that a running style of a served cell uses
// (a row of view.serves of the tile's served role, not incoming), in the
// loader's order; null when serves is absent (the board could not look), which
// is not the same as [] (it looked, nothing runs).
export function activeParts(tile, serves) {
    if (!Array.isArray(serves)) return null;
    const role = servedRole(tile);
    return partCodes(tile).filter(function (code) {
        return serves.some(function (row) { return !row.incoming && row.role === role && row.part === code; });
    });
}

// cardParts is the parts a loader tile draws a card for: every part on a
// loader whose board lists every part (showsAllParts), running parts first
// then by code; on any other the running parts, or every part when none runs
// or the board could not look.
export function cardParts(tile, serves) {
    const parts = partCodes(tile);
    const active = activeParts(tile, serves) || [];
    if (!showsAllParts(tile)) return active.length > 0 ? active : parts;
    return parts.slice().sort(function (a, b) {
        const ra = active.indexOf(a) !== -1 ? 0 : 1;
        const rb = active.indexOf(b) !== -1 ? 0 : 1;
        if (ra !== rb) return ra - rb;
        return a < b ? -1 : (a > b ? 1 : 0);
    });
}

// ── coverage ─────────────────────────────────────────────────────────────────

const STATE_ORDER = { out: 0, waiting: 1, exposed: 2, unknown: 3, covered: 4 };

// readyAt reports whether a tile of this board holds a stocked bin of the
// part: what a served cell running short is waiting for.
function readyAt(view, part) {
    return (view.nodes || []).some(function (tile) {
        const bin = tile.bin_state;
        return !!loaderOf(tile) && !!bin && bin.occupied && bin.payload_code === part && bin.stocked;
    });
}

// emptyReady reports whether the board's empties hold one of the bin types
// (view.empties, absent until the board reads its outbound group): a served
// row's rides, the types its part may ride by Core's rule, answered on the
// server.
function emptyReady(view, binTypes) {
    const empties = view.empties;
    if (!empties || !Array.isArray(empties.rows)) return false;
    return empties.rows.some(function (r) { return (binTypes || []).indexOf(r.bin_type) !== -1 && r.have > 0; });
}

// coverage grades each served row, most urgent first:
//
//   a running row: left = have_uop; ready (covered) when a tile of this board
//   holds a stocked bin of the part, or for a produce row on an unloader board
//   when the empties hold one of a type it rides. A count below 0 (overpack, the
//   cell still runs) or null (a cell the Edge cannot see) is never out: it is
//   'waiting' while the cell has asked for it and nothing here is ready (a
//   queued order is not hidden by a count the Edge cannot read), else
//   'unknown'. A count of 0 or more, not ready: 'out' with none left, else
//   'waiting' while the cell has asked for it (row.waiting: an order queued
//   with Core's reason) and 'exposed' when it has not;
//   an incoming row: drawn only while waiting, 'out' with none left, else
//   'waiting'; never exposed.
//
// Ordered out, waiting, exposed, unknown, covered, then by the count, fewest
// left first; rows of one state and count keep the plant's order (serves').
export function coverage(view) {
    const serves = (view && view.serves) || [];
    const out = [];
    serves.forEach(function (row, i) {
        const left = row.have_uop;
        const known = typeof left === 'number' && left >= 0;
        let state;
        if (row.incoming) {
            if (!row.waiting) return;
            state = known && left === 0 ? 'out' : 'waiting';
        } else {
            const ready = row.role === 'produce' ? emptyReady(view, row.rides) : readyAt(view, row.part);
            if (!known) state = row.waiting && !ready ? 'waiting' : 'unknown';
            else if (ready) state = 'covered';
            else if (left === 0) state = 'out';
            else state = row.waiting ? 'waiting' : 'exposed';
        }
        out.push({ row: row, state: state, left: known ? left : null, i: i });
    });
    out.sort(function (a, b) {
        if (a.state !== b.state) return STATE_ORDER[a.state] - STATE_ORDER[b.state];
        const la = a.left === null ? Infinity : a.left;
        const lb = b.left === null ? Infinity : b.left;
        if (la !== lb) return la - lb;
        return a.i - b.i;
    });
    return out;
}

// ── the CLEAR panel's highlight ──────────────────────────────────────────────

// clearHighlight is the choice an unloader's CLEAR panel lights for the cart at
// a window, {bin_type, layers?}: the window's assignment from Core
// (tile.assignment, from the group line of the Edge's copy; absent from a Core
// that sends none); else for a waiting row, the cart's own type where its part
// rides it (row.rides), else its part's first carrier; else like for like, the
// cart's own type, and for a tote cart the height it stands at (heightOf).
// Nothing when nothing grounds a choice, and nothing when Core says no group is
// short of this cart (assignment.none_short): like for like would light a place
// the cart has no need to go, and the operator's PUSH EMPTY parks it against the
// kanban until something is short. clearChoices always offers the lit choice.
export function clearHighlight(tile, serves) {
    const assignment = tile && tile.assignment;
    if (assignment && assignment.none_short) return null;
    if (assignment && assignment.bin_type) {
        return typeof assignment.layers === 'number'
            ? { bin_type: assignment.bin_type, layers: assignment.layers } : { bin_type: assignment.bin_type };
    }
    const role = servedRole(tile);
    const waiting = (serves || []).find(function (row) {
        return row.waiting && row.role === role && !!row.carriers && row.carriers.length > 0;
    });
    const bin = tile && tile.bin_state;
    if (waiting) {
        const own = bin && bin.occupied ? bin.bin_type_code || '' : '';
        return { bin_type: own && (waiting.rides || []).indexOf(own) !== -1 ? own : waiting.carriers[0] };
    }
    if (bin && bin.occupied && bin.bin_type_code) {
        const h = heightOf(bin);
        return h && h.extra === 0 ? { bin_type: bin.bin_type_code, layers: h.layers } : { bin_type: bin.bin_type_code };
    }
    return null;
}

// ── a cart's height ──────────────────────────────────────────────────────────

// heightOf is the height a cart stands at, from its tote numbers
// (bin_state.totes_on_cart, totes_per_layer): {layers, extra}, extra the totes
// over a whole layer; null when either number is not known.
export function heightOf(bin) {
    if (!bin || typeof bin.totes_on_cart !== 'number' || typeof bin.totes_per_layer !== 'number' || bin.totes_per_layer <= 0) {
        return null;
    }
    return { layers: Math.floor(bin.totes_on_cart / bin.totes_per_layer), extra: bin.totes_on_cart % bin.totes_per_layer };
}

// heightWords is a height's words, one spelling for every place a height is
// said: "tops & bottoms" at 0 layers (a tote cart with no totes on it), "N
// high" above.
export function heightWords(layers) {
    return layers === 0 ? 'tops & bottoms' : layers + ' high';
}

// heightLabel is a cart's height as a window card's headline says it (an
// empty's, windowCards): "3 high" on an
// exact multiple, "3 high + 2" with two totes over, "tops & bottoms" at 0,
// "Unknown" with no number, and nothing for a type with no totes per layer.
export function heightLabel(bin) {
    if (!bin || typeof bin.totes_per_layer !== 'number') return '';
    if (typeof bin.totes_on_cart !== 'number') return 'Unknown';
    const h = heightOf(bin);
    return h.extra > 0 ? h.layers + ' high + ' + h.extra : heightWords(h.layers);
}

// choiceLabel is a CLEAR choice's words: the bin's name, with its height where
// it names one ("TOTE-1 · 3 high", "TOTE-1 · tops & bottoms"); the bin's name
// alone for the plain type, which declares no height.
export function choiceLabel(choice) {
    if (!choice) return '';
    return choice.bin_type + (typeof choice.layers === 'number' ? ' · ' + heightWords(choice.layers) : '');
}

// wantedHeights is the heights the board's empties group wants of a bin type,
// lowest first: the height rows of view.empties (layers set). None on a group
// with no layer wants, or from a Core that sends no group lines.
export function wantedHeights(view, binType) {
    const rows = (view && view.empties && view.empties.rows) || [];
    const out = [];
    rows.forEach(function (r) {
        if (r.bin_type === binType && typeof r.layers === 'number' && out.indexOf(r.layers) === -1) out.push(r.layers);
    });
    return out.sort(function (a, b) { return a - b; });
}

// clearChoices is what the CLEAR panels offer for a window's bin types: per
// type, the plain type {bin_type}, posting no layers; for a type the group
// wants heights of, each wanted height {bin_type, layers}, lowest first; last,
// tops & bottoms {bin_type, layers: 0}, where the group has that row. A type
// with no wanted heights keeps its one choice. The cart's family bounds the
// types, as it bounds Core's walk (kanban.SameFamily): with cartType and
// view.family, only the cart's family; else every type. The lit choice is
// offered whatever its family (a whole kanban's is a source's type), appended
// last when nothing above is it, so PUSH AS and CLEAR both show it. PIN: TestJSUnits/operator-board-model.test.js
export function clearChoices(view, carriers, cartType, lit) {
    const out = [];
    const families = (view && view.family) || {};
    const own = families[cartType];
    (carriers || []).forEach(function (t) {
        if (own && families[t] !== own && !(lit && lit.bin_type === t)) return;
        out.push({ bin_type: t });
        const heights = wantedHeights(view, t);
        heights.forEach(function (h) { if (h > 0) out.push({ bin_type: t, layers: h }); });
        if (heights.indexOf(0) !== -1) out.push({ bin_type: t, layers: 0 });
    });
    if (lit && lit.bin_type && !out.some(function (c) { return isLit(c, lit); })) {
        out.push(typeof lit.layers === 'number' ? { bin_type: lit.bin_type, layers: lit.layers } : { bin_type: lit.bin_type });
    }
    return out;
}

// isLit reports whether a panel's choice is the lit one: the same type, and
// the same height where either names one.
export function isLit(choice, lit) {
    if (!choice || !lit || choice.bin_type !== lit.bin_type) return false;
    const a = typeof choice.layers === 'number' ? choice.layers : null;
    const b = typeof lit.layers === 'number' ? lit.layers : null;
    return a === b;
}

// ── what the screen knows: the stale sign ────────────────────────────────────

// binsKnown reports whether the view's bins are known: false while the Edge
// holds no copy of Core's node bins, or when the read over HTTP failed
// (view.bins.known). A view with no bins key is an older Edge's and reads as
// known, as before. While bins are not known an absent bin_state means
// nothing: no act whose offer reads it is offered, and a tile says "could
// not look".
export function binsKnown(view) {
    return !(view && view.bins && view.bins.known === false);
}

// binsWaiting reports whether the doors refuse on the bins until Core answers
// (view.bins.waiting, the Edge's decision rule): the sign says so.
export function binsWaiting(view) {
    return !!(view && view.bins && view.bins.waiting);
}

// binsActable reports whether a door that decides on the bins copy may be
// pressed: the bins known and the doors not waiting, the Edge's rule
// (engine BinsActable). Otherwise the door answers engine BinsNotCurrent, so
// it is drawn not pressable, saying CORE_NOT_ANSWERED, and lit again with the
// next view once Core answers. A door that asks Core (CLEAR, PUSH, a request, and
// a LOAD, a quality hold, a VERIFY GOOD or a SEND BACK of a bin the station has
// seen) is not gated on it: Core decides.
// PIN: TestJSUnits/operator-loader-station.test.js (section 25)
export function binsActable(view) {
    return binsKnown(view) && !binsWaiting(view);
}

// CORE_NOT_ANSWERED is what a door not pressable by binsActable says: the
// sign's words, and the start of the refusal behind it. Not "waiting": nothing
// was asked of Core that it could still act on.
export const CORE_NOT_ANSWERED = 'Core has not answered';

// RESTARTING is what the station says while its Edge is away (operator.js
// linkChanged): a restart, or a network that dropped, which looks the same
// from here.
export const RESTARTING = 'Station restarting';

// staleSign is the station's sign, in the top line of every station: its
// words and the header dot. link is {answering, away, dataAt}
// (operator-state.js getLink); clock(iso) prints a time.
//
//   "Station restarting · data from <time>"   the Edge away (RESTARTING), and
//                                        nothing else: what Core has not said
//                                        is old news from a page cut off
//   "Not answering · data from <time>"   a failed view fetch, or the stream down
//   "Core has not answered"              the doors refuse on the bins until it
//                                        does (binsWaiting), with "· bins as of
//                                        <time>" when the copy is not current,
//                                        as one a restart read back is at once
//   "Bins as of <time>"                  the held copy is not current
//   "Bins not known yet"                 view.bins.known false: a station that
//                                        has never had them from Core
//   "Containment not known yet"          view.containment.known false
//   "Catalog as of <time>"               the held payload catalog is not current,
//                                        and, while waiting, the bins' time said
//   "Catalog not known yet"              view.catalog.known false
//   "Live"                               none of these
//
// The dot: offline while not answering, stale while anything else is said,
// online when live. PIN: TestJSUnits/operator-refresh.test.js
export function staleSign(view, link, clock) {
    const words = [];
    const answering = !link || link.answering !== false;
    if (!answering) words.push((link.away ? RESTARTING : 'Not answering') + (link.dataAt ? ' · data from ' + clock(link.dataAt) : ''));
    if (view && !(link && link.away)) {
        if (!binsKnown(view)) words.push('Bins not known yet');
        else if (binsWaiting(view)) words.push(CORE_NOT_ANSWERED + (view.bins.as_of ? ' · bins as of ' + clock(view.bins.as_of) : ''));
        else if (view.bins && view.bins.as_of) words.push('Bins as of ' + clock(view.bins.as_of));
        if (view.containment && view.containment.known === false) words.push('Containment not known yet');
        if (view.catalog && view.catalog.known === false) words.push('Catalog not known yet');
        else if (view.catalog && view.catalog.as_of && (!binsWaiting(view) || view.bins.as_of)) words.push('Catalog as of ' + clock(view.catalog.as_of));
    }
    let dot = 'online';
    if (!answering) dot = 'offline';
    else if (words.length > 0) dot = 'stale';
    return { live: words.length === 0, words: words.length > 0 ? words : ['Live'], dot: dot };
}

// ═════════════════════════════════════════════════════════════════════════════
// The board: a station whose every tile is a loader's
// ═════════════════════════════════════════════════════════════════════════════
// What the board draws, decided here and drawn by operator-board.js. Colour is
// an instruction on one ladder: 'red' (act now, the word NOW), 'amber' (act
// soon, SOON) and 'plain' (no word); beside it 'green', a full at an unloader
// window ready to unload (ARRIVED). The reason beside a word is three words
// or fewer.
// The card is the button: an act is {kind, node, ...}, and operator-board.js
// maps each kind onto its panel. PIN: TestJSUnits/operator-loader-station.test.js
//
//   load              the load modal for the parts (openLoadBin)
//   unload            the CLEAR panel (confirmUnloadSwap; BIN OFF at stage 1)
//   unload-held       a held partial's panel (confirmUnloadHeld; PARTIAL OFF ·
//                     EMPTY ON at a stage 2)
//   push              the push panel (confirmPush)
//   push-empty        the empty-cart panel (confirmPushEmpty; Send on when bare,
//                     EMPTY ON or PARTIAL ON when bare at a stage 2)
//   clear-home        the home's clear (confirmClearLoaderHome)
//   modal             the node modal
//   request-empty, request-full    the board bar's two

// isBoard reports whether a station's tiles draw as the board: every tile
// carries tile.loader. A shared unloader's windows are a board too; a station
// that mixes loader and press tiles keeps the node grid.
export function isBoard(tiles) {
    return tiles.length > 0 && tiles.every(function (t) { return !!loaderOf(t); });
}

// fmtCount writes a count the way the board prints it: "1,027".
export function fmtCount(n) {
    return String(n).replace(/\B(?=(\d{3})+(?!\d))/g, ',');
}

function spotOf(tile) {
    return (tile.node && (tile.node.name || tile.node.core_node_name)) || '';
}

// shortNode drops a group prefix: "GROUP.SMN_A1" is the spot SMN_A1.
function shortNode(name) {
    return String(name || '').replace(/^.*\./, '');
}

// spotWords is what a spot holds, from a closed set: "holds a full bin",
// "holds a partial" (Core's row flag: parts, fewer than the part's capacity),
// "holds an empty <bin>" (words "holds an empty", code the bin), "holds an
// empty bin", "cart here" (a cart with no bin on it - it says what stands
// there, amended from the R2 "no bin" word, which denied the cart's
// presence on the stage-2 screen), "count unknown" (a bin with a part and a
// count of 0 or below) and "could not look" (no bin read).
export function spotWords(tile) {
    const bin = tile.bin_state;
    if (!bin) return { words: 'could not look', code: '' };
    if (bin.bare) return { words: 'cart here', code: bin.bin_type_code || '' };
    if (!bin.occupied) return { words: 'no bin', code: '' };
    if (bin.payload_code && bin.stocked && bin.partial) return { words: 'holds a partial', code: '' };
    if (bin.payload_code) return { words: bin.stocked ? 'holds a full bin' : 'count unknown', code: '' };
    if (bin.bin_type_code) return { words: 'holds an empty', code: bin.bin_type_code };
    return { words: 'holds an empty bin', code: '' };
}

// ROBOT_ON_IT is the order statuses with a robot given the order: protocol.IsVendorActive as
// the board holds it. Before them the order is waiting, a slot or a cart or a turn.
const ROBOT_ON_IT = ['dispatched', 'in_transit', 'staged'];

function liveOrders(tile) {
    return (tile.orders || []).filter(function (o) { return isActiveStatus(o.status); });
}

// clearMoves is a home's own clear while it runs: the move of the home's
// emptied carrier off the home (Core's clear, on its spot arm, to an open
// buffer spot; pushed to the station as a plain row), live on the home's
// orders. The home draws no Load card until it ends, and the spot it goes to
// is drawn as coming. A move naming its part bound for the line is the line's
// demand on the home (leavesAsDemand), not its clear.
function clearMoves(tile) {
    const home = (tile.node && tile.node.core_node_name) || '';
    if (!home || tileRole(tile) !== 'produce') return [];
    return liveOrders(tile).filter(function (o) {
        return o.order_type === 'move' && shortNode(o.source_node) === shortNode(home) && !leavesAsDemand(tile, o);
    });
}

// CLEAR_RUNNING (the job a home's card says while its clear runs) and
// clearRunning are declared beside cardModel, so the home's panel says the same
// words from the same rule.

// clearRow is the home's clear while it runs: a live move that delivers TO the
// home (Core's clear pushes its parent, home to home, and the partial's move,
// spot to home, to the station), or null. A loader's own moves leave a home
// and never deliver to it, so nothing else reads as a clear.
function clearRow(tile) {
    const home = (tile.node && tile.node.core_node_name) || '';
    if (!home || tileRole(tile) !== 'produce') return null;
    return liveOrders(tile).find(function (o) {
        return o.order_type === 'move' && shortNode(o.delivery_node) === shortNode(home);
    }) || null;
}

// ── what a part is at the served cells ───────────────────────────────────────

// worstRow is the most urgent drawn row of a part among the served rows of one
// role (coverage's order), or null when no cell runs it.
function worstRow(cov, part, role) {
    for (let i = 0; i < cov.length; i++) {
        if (cov[i].row.role === role && cov[i].row.part === part) return cov[i];
    }
    return null;
}

// loadReason is a Load card's colour and reason, from the cell its part
// serves. The colour follows the cell's state, never the kind of demand: none
// of the part (an active row that is out, or an incoming row waiting with
// none) is red; a cell that has asked with some left is amber; the rest is
// plain. rank orders the cards: out, waiting, the count the card prints
// (fewest first), unknown, could not look, a part no cell runs.
function loadReason(view, cov, part) {
    if (!Array.isArray(view.serves)) return { tone: 'plain', reason: 'Lines: could not look', rank: [4, 0] };
    const c = worstRow(cov, part, 'consume');
    if (!c) return { tone: 'plain', reason: 'No line runs this part', rank: [5, 0] };
    const cell = c.row.cell;
    if (c.state === 'out') return { tone: 'red', word: 'NOW', reason: cell + ' out', rank: [0, 0], fixes: cell + '|' + part };
    if (c.state === 'waiting') return { tone: 'amber', word: 'SOON', reason: cell + ' waiting', rank: [1, c.left === null ? Infinity : c.left] };
    if (c.state === 'unknown') return { tone: 'plain', reason: cell + ' count unknown', rank: [3, 0] };
    return { tone: 'plain', reason: cell + ' has ' + leftWords(view, c.row.part, c.left), rank: [2, c.left] };
}

// leftWords is a served row's count as what is left: "212 left" at a ratio of
// 1, and above it the UoP with the parts in brackets, "50 UoP left (404
// parts)" (count-words.js countBracketed), the part's ratio from the board's
// load templates (ratioFor).
function leftWords(view, part, left) {
    return countBracketed(left, ratioFor(view.load_templates, null, part), fmtCount(left) + ' left', 'left');
}

function byRank(a, b) {
    for (let i = 0; i < Math.max(a.rank.length, b.rank.length); i++) {
        const x = a.rank[i] || 0, y = b.rank[i] || 0;
        if (x !== y) return x - y;
    }
    return a.order - b.order;
}

// ── the cells row (a loader) ─────────────────────────────────────────────────

const MAX_STATUS_TILES = 6;
export const MAX_TILE_ROWS = 4;

// cellsRow is the loader's status row: one tile per served cell, a row per
// drawn consume row (coverage: an incoming row only while it waits). A covered
// row is a bar with no words; exposed and waiting say "N left", out "none
// left", any row whose count is not known "count unknown" (a waiting row too).
// A tile is red only when a red card on this
// board fixes it (fixes holds "cell|part"). Rows: out and exposed first, at
// most four, then "+N". Cells: by the worst drawn row's count, covered rows
// left out, unknown last; past six, the covered cells fold into "+N more
// lines". failed when the served read failed.
export function cellsRow(view, fixes) {
    if (!Array.isArray(view.serves)) return { failed: true, tiles: [], more: 0 };
    fixes = fixes || {};
    const cells = [];
    const byCell = {};
    coverage(view).forEach(function (c) {
        if (c.row.role !== 'consume') return;
        let cell = byCell[c.row.cell];
        if (!cell) {
            cell = { cell: c.row.cell, rows: [], first: c.i };
            byCell[c.row.cell] = cell;
            cells.push(cell);
        }
        cell.first = Math.min(cell.first, c.i);
        let words = c.left === null ? 'count unknown' : leftWords(view, c.row.part, c.left);
        if (c.state === 'out') words = 'none left';
        else if (c.state === 'covered') words = '';
        cell.rows.push({
            part: c.row.part, state: c.state, words: words,
            left: c.left, capacity: c.row.capacity_uop,
            tick: c.row.reorder_uop > 0 ? c.row.reorder_uop : 0,
            red: c.state === 'out' && !!fixes[c.row.cell + '|' + c.row.part],
        });
    });
    cells.forEach(function (cell) {
        let worst = Infinity;
        let unknown = false;
        cell.rows.forEach(function (r) {
            if (r.left === null) unknown = true;
            else if (r.state !== 'covered') worst = Math.min(worst, r.left);
        });
        cell.group = worst !== Infinity ? 0 : (unknown ? 2 : 1);
        cell.worst = worst === Infinity ? 0 : worst;
        cell.red = cell.rows.some(function (r) { return r.red; });
        cell.covered = cell.rows.every(function (r) { return r.state === 'covered'; });
        cell.hidden = Math.max(0, cell.rows.length - MAX_TILE_ROWS);
        cell.rows = cell.rows.slice(0, MAX_TILE_ROWS);
    });
    cells.sort(function (a, b) {
        if (a.group !== b.group) return a.group - b.group;
        if (a.worst !== b.worst) return a.worst - b.worst;
        return a.first - b.first;
    });
    let tiles = cells;
    let more = 0;
    if (cells.length > MAX_STATUS_TILES) {
        tiles = cells.filter(function (c) { return !c.covered; });
        more = cells.length - tiles.length;
    }
    return {
        failed: false, more: more,
        tiles: tiles.map(function (c) {
            return { cell: c.cell, rows: c.rows, hidden: c.hidden, red: c.red, covered: c.covered };
        }),
    };
}

// ── the presses row and the empties (an unloader) ────────────────────────────

// emptiesOf is the board's empties group, view.empties {group, rows:
// [{bin_type, have, spots, want?}]}: null when there is none to draw (no group
// read, or a stage-1 unloader, whose outbound group is stage 2's windows and
// not an empties source).
function emptiesOf(view, tiles) {
    const e = view.empties;
    if (!e || !Array.isArray(e.rows)) return null;
    if (tiles.some(function (t) { return !!loaderOf(t).leaves_bare; })) return null;
    return e;
}

// typeRow is a bin type's own row of the empties (a height's row carries
// layers), or null.
function typeRow(e, binType) {
    return e.rows.find(function (r) { return r.bin_type === binType && typeof r.layers !== 'number'; }) || null;
}

function emptiesHave(e, binType) {
    const r = typeRow(e, binType);
    return r ? r.have || 0 : 0;
}

// pressesRow is the unloader's status row: one tile per running produce row,
// "N of M" or "full", its bin types the headline ("KD-1 or TOTE-1"), its part;
// not ready ("no empty ready") when the empties hold none of a type it rides
// (row.rides). Closest to full first, a count the Edge cannot see last; past
// six tiles the ready ones fold. Then the Empties tile, in words: a line per
// type of the empties' rows a served press rides, each once, "N ready" or
// "none" ("N of M" where the group wants M), and under it, small, a line per
// height the group wants of it ("TOTE-1 · 3 high  1 of 2"); the group's open
// spots once (every row carries the group's count); its name.
export function pressesRow(view, tiles) {
    const e = emptiesOf(view, tiles);
    const rows = (view.serves || []).filter(function (r) { return r.role === 'produce' && !r.incoming; });
    const presses = rows.map(function (r, i) {
        const known = typeof r.have_uop === 'number' && r.have_uop >= 0;
        const full = known && r.capacity_uop > 0 && r.have_uop >= r.capacity_uop;
        let words = 'count unknown';
        if (known && !full) {
            words = countOfSaid(r.have_uop, r.capacity_uop, ratioFor(view.load_templates, null, r.part),
                fmtCount(r.have_uop) + ' of ' + fmtCount(r.capacity_uop));
        } else if (known) words = 'full';
        return {
            cell: r.cell, node: shortNode(r.node), bin: (r.carriers || []).join(' or '), rides: r.rides || [], part: r.part,
            have: known ? r.have_uop : null, capacity: r.capacity_uop, words: words,
            full: full, ready: !!e && (r.rides || []).some(function (t) { return emptiesHave(e, t) > 0; }), red: false,
            room: known ? r.capacity_uop - r.have_uop : Infinity, i: i,
        };
    });
    presses.sort(function (a, b) {
        if (a.full !== b.full) return a.full ? -1 : 1;
        if (a.room !== b.room) return a.room - b.room;
        return a.i - b.i;
    });
    let empties = null;
    if (e) {
        const types = [];
        rows.forEach(function (r) {
            (r.rides || []).forEach(function (t) { if (typeRow(e, t) && types.indexOf(t) === -1) types.push(t); });
        });
        let open = 0;
        e.rows.forEach(function (r) { open = Math.max(open, r.spots || 0); });
        empties = {
            group: e.group || '', open: open,
            lines: [],
        };
        types.forEach(function (t) {
            const have = emptiesHave(e, t);
            const typed = typeRow(e, t);
            const want = typed && typeof typed.want === 'number' ? typed.want : null;
            empties.lines.push({ bin: t, words: want !== null ? have + ' of ' + want : (have > 0 ? have + ' ready' : 'none') });
            // Per height, small, where the plant set layer wants.
            e.rows.forEach(function (r) {
                if (r.bin_type !== t || typeof r.layers !== 'number') return;
                empties.lines.push({ bin: choiceLabel({ bin_type: t, layers: r.layers }), small: true,
                    words: (r.have || 0) + (typeof r.want === 'number' ? ' of ' + r.want : ' ready') });
            });
        });
    }
    return { all: presses, empties: empties };
}

// foldPresses keeps the status row to six tiles: past six, the ready presses
// that are not full fold into "+N more".
function foldPresses(presses) {
    if (presses.length <= MAX_STATUS_TILES) return { tiles: presses, more: 0 };
    const tiles = presses.filter(function (p) { return p.full || !p.ready; });
    return { tiles: tiles, more: presses.length - tiles.length };
}

// ── the buffer (a dedicated loader's partial spots) ──────────────────────────

// bufferOf is the loader's buffer spots, tile.loader.buffer [{node, state}] in
// the plant's order (state partial | empty | open | unknown; unknown is a spot
// the board cannot place: a count of 0 or below, no payload, or not read), or
// null when the loader has none or its Clear partials is off (loader
// no_clear_partials): then the board draws no buffer section, no strip, words
// or count. A spot a
// clear is moving a home's carrier to is 'coming': it ends holding an empty.
// Partials are numbered in order.
export function bufferOf(tiles) {
    let spots = null;
    tiles.forEach(function (t) {
        const loader = loaderOf(t);
        if (!spots && loader && !loader.no_clear_partials && Array.isArray(loader.buffer) && loader.buffer.length > 0) spots = loader.buffer;
    });
    if (!spots) return null;
    const coming = {};
    tiles.forEach(function (t) {
        clearMoves(t).forEach(function (o) { coming[shortNode(o.delivery_node)] = true; });
    });
    let n = 0;
    return spots.map(function (s) {
        const node = shortNode(s.node);
        const state = coming[node] ? 'coming' : s.state;
        return { node: node, state: state, number: state === 'partial' ? ++n : 0 };
    });
}

// partialsState grades the buffer on what a clear makes, an empty: red when it
// holds a partial and no spot is empty or open ("NOW · Buffer full · clear
// one"); amber when it holds a partial and no empty ("SOON · No empty");
// plain, and folded, otherwise. An unknown spot is neither open nor empty; a
// coming one counts as an empty. A full (at or over its part's capacity) is
// not a partial: counted on its own, it grades nothing.
export function partialsState(spots) {
    const n = { partial: 0, empty: 0, open: 0, full: 0, unknown: 0 };
    spots.forEach(function (s) {
        if (s.state === 'partial') n.partial++;
        else if (s.state === 'empty' || s.state === 'coming') n.empty++;
        else if (s.state === 'open') n.open++;
        else if (s.state === 'full') n.full++;
        else n.unknown++;
    });
    let tone = 'plain';
    if (n.partial > 0 && n.empty === 0) tone = n.open === 0 ? 'red' : 'amber';
    const words = [n.partial + (n.partial === 1 ? ' partial' : ' partials'), n.empty + ' empty', n.open + ' open'];
    if (n.full > 0) words.push(n.full + ' full');
    if (n.unknown > 0) words.push(n.unknown + ' ?');
    return { tone: tone, counts: n, words: words.join(' · ') };
}

// ── the acts ─────────────────────────────────────────────────────────────────

// partAct is a loader tile's act for a part (cardModel):
// 'load', 'unload' or '' for none.
function partAct(tile, code) {
    return cardModel(tile, code).action;
}

// binSeen is the bin a tile draws, as a button that acts on it sends it: which
// bin and which load of it, both 0 where the tile draws none. An act takes it
// when it is drawn, so a panel or a form still open when the tile redraws sends
// the bin it was opened on, and Core refuses that one if it has gone or changed.
// PIN: TestJSUnits/operator-loader-station.test.js (section 28)
export function binSeen(tile) {
    const bin = tile.bin_state || {};
    return bin.occupied ? { bin_id: bin.bin_id || 0, epoch: bin.epoch || 0 } : { bin_id: 0, epoch: 0 };
}

// loaderSeen is what a request at a loader names: each loader's tile of tiles as
// the station sent it (seen, domain.TileSeen), so that Core refuses one made
// before the person saw what is coming.
// PIN: TestJSUnits/operator-loader-station.test.js (section 28)
export function loaderSeen(tiles) {
    return (tiles || []).map(function (t) { return t.seen; }).filter(Boolean);
}

function unloadAct(tile, lit) {
    const bin = tile.bin_state || {};
    // A held partial in its partial home is not cleared on the plain CLEAR:
    // its tap (operator-render.js confirmUnloadHeld) offers PARTIAL OFF · EMPTY
    // ON with COUNT beside it at a stage 2 (takesBare), else UNLOAD and COUNT;
    // both post the clear with unload, Core's held_uop riding along.
    if (bin.held_since) {
        return { kind: 'unload-held', node: tile.node.id, saw: binSeen(tile), heldFor: bin.held_for || '', count: bin.held_uop || 0,
            stageTwo: takesBare(tile), pack: bin.uop_capacity || 0, part: bin.payload_code || '' };
    }
    return {
        kind: 'unload', node: tile.node.id, saw: binSeen(tile), carriers: carriersOf(tile),
        discarding: (tile.runtime && tile.runtime.remaining_uop_cached) || 0,
        leavesBare: !!loaderOf(tile).leaves_bare, lit: lit, cart: bin.bin_type_code,
    };
}

// pushEmptyAct is the empty-cart panel for the cart on a window. A bare cart at
// a stage-2 window (takesBare) carries its card (stageTwo, stageTwoOn); anywhere
// else stageTwo is null.
function pushEmptyAct(tile, lit) {
    const bin = tile.bin_state || {};
    return { kind: 'push-empty', node: tile.node.id, saw: binSeen(tile), carriers: carriersOf(tile), bare: !!bin.bare, lit: lit,
        cart: bin.bin_type_code, stageTwo: bin.bare && takesBare(tile) ? stageTwoOn(tile) : null };
}

// pushOf is PUSH at a loader's window: the act for a bin its hold keeps until a
// person sends it (bin.locked_at), or one that owes a trip out and has none
// (loader.trip_owed, the server's reading), else null. A held partial waits for
// its line. The board's cards and the node modal's button both read it.
// PIN: TestJSUnits/operator-push.test.js
export function pushOf(tile, lit) {
    const bin = tile.bin_state || {};
    const loader = loaderOf(tile) || {};
    const owed = !!loader.trip_owed && !bin.held_since;
    if (!bin.payload_code) return owed ? pushEmptyAct(tile, lit) : null;
    if (!bin.locked_at && !owed) return null;
    return { kind: 'push', node: tile.node.id, saw: binSeen(tile), payload: bin.payload_code, cart: bin.bin_type_code };
}

// NO_TRIP is what a card says of a bin that owes a trip out and has none.
const NO_TRIP = 'Nothing is taking this bin away · PUSH sends it';

// tripsOut is the live moves taking the bin off a window: not a delivered one,
// which waits only for its confirm.
function tripsOut(tile) {
    const home = (tile.node && tile.node.core_node_name) || '';
    return liveOrders(tile).filter(function (o) {
        return o.order_type === 'move' && o.status !== 'delivered' && shortNode(o.source_node) === shortNode(home);
    });
}

// outboundOf is where a window's loader sends its bins on: its outbound, '' for
// none and for the window itself. A home's bins stay.
export function outboundOf(tile) {
    const to = shortNode((loaderOf(tile) || {}).outbound_dest);
    return to !== shortNode(tile.node && tile.node.core_node_name) ? to : '';
}

function robotOn(orders) {
    return orders.some(function (o) { return ROBOT_ON_IT.indexOf(o.status) !== -1; });
}

// tripCause is why trips wait, in Core's words (queue_reason): '' once a robot
// is on one, or where Core has not said.
function tripCause(trips) {
    const waits = !robotOn(trips) && trips.find(function (o) { return !!o.queue_reason; });
    return waits ? waits.queue_reason : '';
}

// windowAct is what a tap on an unloader window opens: PUSH where that is what
// the bin waits for (pushOf); else, where every window is a shared unloader's
// (the node grid too), a full the CLEAR and an empty the empty-cart panel, and
// on a payload or home board the card's act (cardModel), the CLEAR for either.
// On the node grid, which has no part cards, an open window opens its panel,
// where REQUEST FULL is; a stage-2 window requests nothing, so nothing (null).
export function windowAct(tile, kind, lit) {
    const bin = tile.bin_state || {};
    if (kind === 'grid' && !bin.occupied) return takesBare(tile) ? null : { kind: 'modal', node: tile.node.id };
    const push = pushOf(tile, lit);
    if (push) return push;
    if (kind === 'grid') return bin.payload_code ? unloadAct(tile, lit) : pushEmptyAct(tile, lit);
    const codes = bin.payload_code ? [bin.payload_code] : partCodes(tile);
    if (codes.some(function (c) { return partAct(tile, c) === 'unload'; })) return unloadAct(tile, lit);
    return { kind: 'modal', node: tile.node.id };
}

// refusalsOf is a loader tile's standing refusals, by part.
function refusalsOf(tile) {
    return tile.supply_refusals || {};
}

// bufferPartialOf is the buffer spot holding a partial this home can pull back
// (tile.buffer_partial {node}), or null.
function bufferPartialOf(tile) {
    return tile.buffer_partial || null;
}

// bringHomeOf is a home's Bring partials home, or null: a home with a bin of a
// part on it, full or partial, a partial of that part on a buffer spot
// (bufferPartialOf), and no clear of its own running (clearMoves). {home, spot,
// partial}: the home and the buffer spot as the confirm names them, and
// whether the bin on the home is a partial (Core's row flag). The board's card
// and the node modal's button both read it, so they offer it on the same
// homes. The caller checks binsKnown.
export function bringHomeOf(tile) {
    const bp = bufferPartialOf(tile);
    const bin = tile.bin_state || {};
    if (!bp || !bp.node || clearMoves(tile).length > 0 || !bin.occupied || !bin.payload_code) return null;
    return { home: spotOf(tile), spot: shortNode(bp.node), partial: !!bin.partial };
}

// alarmOf is a tile's alarm sentence: a contained payload, or an unloader's
// full asked of Core and not answered (the server's ask_pending, verbatim).
function alarmOf(tile) {
    if (tile.containment_flagged) return 'Contained: its next delivery goes to the hold spot';
    if (tile.ask_pending) return tile.ask_pending;
    return '';
}

// pressWaits is whether the last press at a tile's node waits for Core: there is
// nothing to do there until Core answers.
export function pressWaits(tile) {
    return !!tile.press && !tile.press.refused;
}

// sayPress puts the last press at a card's node on it, the server's sentence.
// One that waits for Core takes the reason's place, as on a tile
// (operator-tile.js withPress), and the state that asks for a tap goes with it:
// there is nothing to do here until Core answers.
// A red card keeps its reason, and so does one about a part (of), with the
// press in its note. So is Core's refusal, in amber: the move is the person's.
function sayPress(card, press, of) {
    if (!press.refused && card.tone !== 'red' && !of) {
        Object.assign(card, { tone: 'plain', word: card.window && card.tone === 'plain' ? card.word : '', reason: press.text, change: false, flash: false });
        return;
    }
    card.note = press.text + (card.note ? ' · ' + card.note : '');
    card.warn = !!press.refused;
}

// sayRequest puts the last request made at a card's window in its note: the bin
// there can still be loaded or sent, so the card's own state stands.
function sayRequest(card, request) {
    card.note = request.text + (card.note ? ' · ' + card.note : '');
    card.warn = card.warn || !!request.refused;
}

function headlineOf(tile) {
    const bin = tile.bin_state || {};
    if (tileRole(tile) === 'consume') return bin.bin_type_code || partCodes(tile)[0] || '';
    return bin.payload_code || partCodes(tile)[0] || '';
}

// ── the loader's cards ───────────────────────────────────────────────────────

// refusalReason is a standing refusal's colour and reason. Red while a cell
// runs the part and no stocked bin of it is on the board: the line will not
// get it, so it shows red, as a refused call does. Plain when no cell runs it
// or a stocked bin covers it. The
// reason is the cell and when it was said, short enough for a 1024 px card:
// "CELL out", "CELL waiting", "CELL 212 left", "CELL running" (a count the
// Edge cannot read); plain "CELL bin ready" (covered) or "No line runs it".
function refusalReason(view, c, when) {
    const at = when ? ' · ' + when : '';
    if (!c || c.state === 'covered') return { tone: 'plain', reason: (c ? c.row.cell + ' bin ready' : 'No line runs it') + at };
    const cell = c.row.cell;
    let words = cell + ' running';
    if (c.state === 'out') words = cell + ' out';
    else if (c.state === 'waiting') words = cell + ' waiting';
    else if (c.left !== null) words = cell + ' ' + leftWords(view, c.row.part, c.left);
    return { tone: 'red', reason: words + at };
}

// replacePartialPart is the part a home's REPLACE PARTIAL takes off as a
// partial and puts on again full, or '' where it offers none: the node modal's
// button, with no card on the board (a card per partial would crowd out the
// loads; Show all's tile opens the modal). A loader's home (produce; never a
// stage 2, which tileRole reads as an unloader) holding a stocked bin of one of
// its own parts at fewer than its capacity (the row's partial). Not while the
// home's clear runs (a move leaving it, clearMoves, or one delivering to it,
// clearRow), and not once a robot has an order leaving the home: the carrier
// is promised, and Core refuses a LOAD of a held carrier anyway. The tap is
// the LOAD; the Edge sends it to Core as a replace (engine LoadBin).
export function replacePartialPart(tile) {
    const bin = tile.bin_state;
    if (!bin || !bin.occupied || !bin.payload_code || !bin.stocked || !bin.partial) return '';
    if (tileRole(tile) !== 'produce' || partCodes(tile).indexOf(bin.payload_code) === -1) return '';
    if (clearMoves(tile).length > 0 || clearRow(tile)) return '';
    const home = (tile.node && tile.node.core_node_name) || '';
    const taken = liveOrders(tile).some(function (o) {
        return ROBOT_ON_IT.indexOf(o.status) !== -1 && shortNode(o.source_node) === shortNode(home);
    });
    return taken ? '' : bin.payload_code;
}

// loaderCards sorts a loader tile's work into its zones: Load (one card per
// home and part, or per shared window listing the parts called for, the first
// by coverage lit), No parts available (a standing refusal, red while a cell
// runs the part; its tap opens the load modal, where Undo and LOAD are), Clear
// partials (tile.buffer_partial), Not sent yet (a loaded bin that waits for
// PUSH, pushOf, or whose trip out waits and Core says why) and Check bin (a bin
// with a part and a count of 0 or below).
function loaderCards(t, ctx) {
    const view = ctx.view;
    const spot = spotWords(t);
    const refusals = refusalsOf(t);
    const inFlight = clearMoves(t).length > 0;
    // The empty on the home is an unfinished order's: nothing here offers LOAD
    // on it (emptyCarrierHeld), and a running clear's card says the job.
    const held = emptyCarrierHeld(t);
    const loadable = [];
    cardParts(t, view.serves).forEach(function (code) {
        if (refusals[code]) {
            const r = refusalReason(view, worstRow(ctx.cov, code, 'consume'), ctx.when(refusals[code].refused_at));
            ctx.refused.push(ctx.card(t, 'refused:' + code, [r.tone === 'red' ? 0 : 1], {
                tone: r.tone, spotWords: spot.words, spotCode: spot.code, headline: code, reason: r.reason,
                act: held ? { kind: 'modal', node: t.node.id } : { kind: 'load', node: t.node.id, saw: binSeen(t), codes: [code] },
            }));
            return;
        }
        if (!inFlight && !held && ctx.known && partAct(t, code) === 'load') loadable.push(code);
    });
    const clearing = held && ctx.known ? clearRow(t) : null;
    if (clearing) {
        ctx.load.push(ctx.card(t, 'clearing', [1], {
            spotWords: spot.words, spotCode: spot.code, headline: clearing.payload_code || cardParts(t, view.serves)[0] || '',
            reason: CLEAR_RUNNING, job: true, act: { kind: 'modal', node: t.node.id },
        }));
    }
    if (loadable.length > 0) {
        const lit = loadable.map(function (code, i) { return { code: code, r: loadReason(view, ctx.cov, code), order: i }; });
        lit.sort(function (a, b) { return byRank(a.r, b.r) || a.order - b.order; });
        const first = lit[0].r;
        const card = ctx.card(t, 'load', first.rank, {
            tone: first.tone, word: first.word || '', reason: first.reason,
            spotWords: spot.words, spotCode: spot.code, headline: lit[0].code,
            act: { kind: 'load', node: t.node.id, saw: binSeen(t), codes: lit.map(function (x) { return x.code; }) },
        });
        if (lit.length > 1) card.also = lit.slice(1).map(function (x) { return x.code; });
        if (first.fixes) card.fixes = first.fixes;
        ctx.load.push(card);
    }
    const bin = t.bin_state || {};
    if (!ctx.known) return;
    const push = bin.payload_code ? pushOf(t, null) : null;
    const trips = outboundOf(t) && bin.payload_code ? tripsOut(t) : [];
    const cause = tripCause(trips);
    if (push || cause) {
        const holding = !!bin.locked_at;
        ctx.other('Not sent yet', ctx.card(t, 'send', [0], {
            tone: push && !holding ? 'amber' : 'plain', spotWords: spot.words, headline: bin.payload_code,
            reason: push ? (holding ? 'Held here · PUSH sends it' : NO_TRIP) : cause,
            act: push || { kind: 'modal', node: t.node.id },
        }));
    }
    const bring = bringHomeOf(t);
    if (bring) {
        // What is on the home, Core's row flag: a full bin or a partial.
        const held = bring.partial ? 'partial' : 'full';
        ctx.partials.push(ctx.card(t, 'partial', [0], {
            spotWords: held, headline: bin.payload_code,
            reason: 'Take the ' + held + ' bin off · partial on ' + bring.spot + ' comes here', partialSpot: bring.spot,
            act: { kind: 'clear-home', node: t.node.id, saw: binSeen(t), home: bring.home, spot: bring.spot, partial: bring.partial },
        }));
    } else if (loadable.length === 0 && bin.occupied && bin.payload_code && !bin.stocked) {
        ctx.other('Check bin', ctx.card(t, 'check', [0], {
            spotWords: 'count unknown', headline: bin.payload_code, reason: 'Count unknown · check bin',
            act: { kind: 'modal', node: t.node.id },
        }));
    }
}

// ── the unloader's cards ─────────────────────────────────────────────────────

// windowCards is the unloader's one list: one card per cart at a window, in
// three lines (window: true; operator-board.js windowCard). First the spot's
// name and the cart's state: ARRIVED (a full to unload, green), CLEARED · ROBOT
// COMING or CLEARED · WAITING TO MOVE (its move off is live), NOW (a stopped
// press's red), or nothing. Then what is on the cart: a full's part and count
// (Core's bin.display_uop, or a held partial's held_uop; none where Core sent
// none, not a 0), an empty's type, "empty" and its height, a bare cart "no
// bin". Then the instruction: "Change to <bin>" (amber) when the send-back
// type or height (clearHighlight) is not the cart's own, else "Send back <bin>"
// or "Send it" on a station of more than one bin type. The spot is named once.
function windowCards(consumers, ctx) {
    // While the bins are not known no cart is drawn: what stands at a window is
    // what each card and its act read.
    if (!ctx.known) return;
    const types = {};
    consumers.forEach(function (t) { carriersOf(t).forEach(function (c) { types[c] = true; }); });
    const multi = Object.keys(types).length > 1;
    consumers.forEach(function (t) {
        const bin = t.bin_state;
        const loader = loaderOf(t);
        if (!bin || !bin.occupied) {
            // A window with nothing on it draws no card: there is nothing to
            // load onto and nothing to push. The operator requests an empty
            // and the system brings a cart; the card appears when it lands.
            if (ctx.kind === 'grid') return;
            const code = partCodes(t).find(function (c) { return partAct(t, c) === 'unload'; });
            if (code) {
                ctx.other('Unload', ctx.card(t, 'unload', [0], {
                    spotWords: 'no bin', headline: code, act: unloadAct(t, null),
                }));
            }
            return;
        }
        const full = !!bin.payload_code;
        const own = bin.bin_type_code || '';
        const lit = loader.leaves_bare ? null : clearHighlight(t, ctx.view.serves);
        const back = lit ? lit.bin_type : '';
        // A change is another type, or a height the cart does not stand at.
        const at = heightOf(bin);
        const atLayers = at && at.extra === 0 ? at.layers : null;
        const changes = !!back && !!own && (back !== own || (typeof lit.layers === 'number' && lit.layers !== atLayers));
        // A cart on its way out: its move off this window is live (the stage-1
        // cart to stage 2, an emptied cart's U2, a stage 2's partial). It
        // stands here until a robot lifts it, and says so rather than read as
        // if nobody had dealt with it.
        const outbound = !full || takesBare(t) ? tripsOut(t) : [];
        const leaving = outbound.length > 0;
        // ON ITS WAY MEANS A ROBOT HAS IT. A parked push is a live move with no robot, and
        // telling the window it is coming sends a person away from a cart that is staying.
        const robot = robotOn(outbound);
        // THE BIN HOLD: a hold-enabled loader's loaded cart holds until the
        // operator pushes it (or the dwell expires). The headline says holding
        // with the countdown, and asks for the PUSH unless a press there waits
        // for Core; the act is the push panel. The deadline is bin.locked_at (RFC 3339) + the
        // loader's dwell minutes; past it the tile is the normal loaded view.
        const dwellMs = (loader.dwell_minutes || 5) * 60000;
        const deadline = Date.parse(bin.locked_at) + dwellMs;
        const holding = full && !!bin.locked_at && deadline > Date.now();
        // The bin owes a trip out and has none: PUSH is what it waits for.
        const owed = !!loader.trip_owed && !bin.held_since && !holding;
        const noneShort = !!(t.assignment && t.assignment.none_short);
        // The group the choice is for, when Core names one (a source a whole kanban
        // repays): words only, the push still names the unloader's one outbound.
        const forGroup = t.assignment && t.assignment.group ? ' · for ' + t.assignment.group : '';
        let note = '';
        if (full && bin.held_since) {
            const since = ctx.when(bin.held_since);
            note = 'Partial · held for ' + (bin.held_for || 'its line') + (since ? ' · since ' + since : '');
        } else if (holding) note = '';
        else if (owed) note = NO_TRIP;
        // A cart leaving says so in its state, and why it waits where it does.
        else if (leaving && !noneShort) note = tripCause(outbound);
        // A bare cart is not finished, so it does not wait for the line (a bug
        // fixed: it said so); at a stage-2 window its tap says what to put on
        // (EMPTY ON or PARTIAL ON) and the card names nothing to send back.
        else if (loader.pulled_directly && !full && !bin.bare) note = 'The bin waits here for the line';
        else if (bin.bare && takesBare(t)) note = '';
        else if (noneShort) note = 'No group is short of this bin';
        else if (changes) note = 'Change to ' + choiceLabel(lit) + forGroup;
        else if (back && (multi || forGroup)) note = (full ? 'Send back ' + choiceLabel(lit) : 'Send it') + forGroup;
        // A full at the window has arrived, ready to unload: green and ARRIVED,
        // pulsing until it is (flash), so shipping sees a bin arrive and at
        // which spot. A held partial is no full to unload and
        // stays plain: its card's act is the held panel (unloadAct).
        const arrived = full && !bin.held_since && !holding && !leaving && !owed;
        let state = arrived ? 'ARRIVED' : '';
        if (holding) state = 'HOLDING';
        if (leaving && !noneShort && !holding) state = (full ? 'LOADED' : 'CLEARED') + (robot ? ' · ROBOT COMING' : ' · WAITING TO MOVE');
        if (owed) state = 'NOT SENT';
        const count = typeof bin.display_uop === 'number' ? bin.display_uop
            : (bin.held_since && typeof bin.held_uop === 'number' ? bin.held_uop : null);
        let headline = 'no bin';
        // The count at its part's ratio: "PART-A — 50 UoP (404 parts)" above 1.
        if (full) {
            headline = bin.payload_code + (count !== null ? ' · ' +
                countBracketed(count, ratioFor(ctx.view && ctx.view.load_templates, null, bin.payload_code), fmtCount(count), '') : '');
        }
        else if (bin.bare) {
            // A bare cart names itself and its type: "no bin" denied the cart's
            // presence (the stage-2 screen read an occupied window as empty).
            headline = (own || bin.bin_label || 'Cart') + ' · cart, no bin';
        }
        else {
            const height = heightLabel(bin);
            headline = (own || bin.bin_label || 'Unknown bin') + ' · empty' + (height ? ' · ' + height : '');
        }
        if (holding) {
            const secs = Math.max(0, Math.round((deadline - Date.now()) / 1000));
            const label = secs >= 120 ? Math.ceil(secs / 60) + ' min' : secs + ' sec';
            headline += (pressWaits(t) ? ' — holding (' : ' — holding, push to release (') + label + ')';
        }
        ctx.windows.push(ctx.card(t, 'cart', [arrived ? 1 : 2], {
            window: true, headline: headline,
            tone: arrived ? 'green' : (owed ? 'amber' : 'plain'), word: state, flash: arrived,
            reason: note, change: changes && note.indexOf('Change to ') === 0,
            back: back, own: own, full: full,
            act: windowAct(t, ctx.kind, lit),
        }));
    });
}

// lightStoppedPresses gives each stopped press one red: a full press with no
// empty ready of a type it rides lights the first cart, carts holding an empty
// first and then fulls, each in the plant's order, whose send-back bin is one
// it rides (press.rides): "NOW · Change to <bin>" or "NOW · Send back <bin>".
// The press's tile is red with it; every other cart keeps its own colour (an
// arrived full stays green, a red one keeps pulsing).
function lightStoppedPresses(presses, windows) {
    const walk = windows.slice().sort(function (a, b) {
        if (a.full !== b.full) return a.full ? 1 : -1;
        return a.order - b.order;
    });
    presses.forEach(function (p) {
        if (!p.full || p.ready) return;
        const cart = walk.find(function (c) { return c.tone !== 'red' && !!c.back && p.rides.indexOf(c.back) !== -1; });
        if (!cart) return;
        cart.tone = 'red';
        cart.word = 'NOW';
        cart.change = !!cart.own && cart.own !== cart.back;
        cart.reason = (cart.change ? 'Change to ' : 'Send back ') + cart.back;
        cart.rank = [0];
        p.red = true;
    });
}

// ── the board ────────────────────────────────────────────────────────────────

// boardModel is everything the board draws, from the view:
//
//   title, words   the top line: the station, its counts by zone, then which
//                  cell is out or full and the buffer's state while it is red
//                  or amber
//   tileCount      Show all's N
//   sign           the station's stale sign (staleSign), from ui
//   bar            the board bar (boardBar: {buttons, says}), or null
//   cells          the loader's status row (cellsRow), or null
//   presses        the unloader's status row and its Empties tile, or null
//   zones          [{key, title, count, tone, word, reason, cards, empty,
//                  folded, openedByBoard, strip, stripWords}] in order: Load,
//                  No parts available, At the windows, the catch-all zones
//                  (each titled by its act), Bring partials home
//   all            every tile's cards in the plant's order (Show all); a tile
//                  with no card gets a plain one opening the node modal; a
//                  Bring partials home card carries its section's tone
//
// ui: {partialsOpen: the partials opened by a tap, when(iso): the time a
// refusal was said, sign: the station's stale sign}.
//
// While the bins are not known (binsKnown) the board claims nothing about what
// stands at a spot: no Load card, cart at a window, partial or Check bin card;
// Load, At the windows and an opened Bring partials home say "Could not look",
// with no count in their titles or the top line. No parts available, the cells
// row and the strip ("?") stay. PIN: TestJSUnits/operator-board-model.test.js
export function boardModel(view, ui) {
    ui = ui || {};
    const tiles = (view.nodes || []).filter(function (t) { return !!loaderOf(t); });
    const producers = tiles.filter(function (t) { return tileRole(t) === 'produce'; });
    const consumers = tiles.filter(function (t) { return tileRole(t) === 'consume'; });
    const otherCards = {}, otherOrder = [];
    const ctx = {
        view: view, cov: coverage(view), kind: boardLayout(tiles).kind, known: binsKnown(view),
        when: ui.when || function () { return ''; },
        load: [], refused: [], partials: [], windows: [],
        other: function (label, card) {
            if (!otherCards[label]) { otherCards[label] = []; otherOrder.push(label); }
            otherCards[label].push(card);
        },
        card: function (t, key, rank, o) {
            const i = tiles.indexOf(t);
            return Object.assign({
                key: key + ':' + t.node.id, tile: i, order: i, rank: rank, tone: 'plain', word: '', reason: '',
                spot: spotOf(t), spotWords: '', spotCode: '',
            }, o);
        },
    };
    producers.forEach(function (t) { loaderCards(t, ctx); });
    ctx.load.sort(byRank);
    ctx.refused.sort(byRank);

    const words = [];
    let presses = null;
    if (consumers.length > 0) {
        windowCards(consumers, ctx);
        const pr = pressesRow(view, tiles);
        lightStoppedPresses(pr.all, ctx.windows);
        ctx.windows.sort(byRank);
        pr.all.forEach(function (p) { if (p.full) words.push(p.cell + ' full'); });
        const fold = foldPresses(pr.all);
        presses = { tiles: fold.tiles, more: fold.more, empties: pr.empties };
    }

    // Alarms and the last press: said on the tile's cards; a tile with no card of
    // its own gets one in the board's first zone, which opens the node modal.
    const cards = ctx.load.concat(ctx.refused, ctx.partials, ctx.windows);
    otherOrder.forEach(function (l) { cards.push.apply(cards, otherCards[l]); });
    const bar = boardBar(tiles, ctx.kind, view);
    tiles.forEach(function (t, i) {
        const alarm = alarmOf(t);
        const request = bar && i === 0 ? null : t.request_press; // the bar says its own
        if (!alarm && !t.press && !request) return;
        const mine = cards.filter(function (c) { return c.tile === i; });
        if (mine.length === 0) {
            const spot = spotWords(t);
            const card = ctx.card(t, 'alarm', [9], {
                spotWords: spot.words, spotCode: spot.code, headline: headlineOf(t),
                act: { kind: 'modal', node: t.node.id },
            });
            (producers.length > 0 ? ctx.load : ctx.windows).push(card);
            cards.push(card);
            mine.push(card);
        }
        mine.forEach(function (c) {
            if (alarm) c.note = alarm;
            if (t.press) sayPress(c, t.press, ctx.refused.indexOf(c) !== -1);
            if (request) sayRequest(c, request);
        });
    });

    // The buffer.
    const spots = bufferOf(tiles);
    let partials = null;
    if (spots) {
        const st = partialsState(spots);
        ctx.partials.forEach(function (c) {
            const s = spots.find(function (x) { return x.node === c.partialSpot; });
            c.number = s ? s.number : 0;
        });
        ctx.partials.sort(function (a, b) { return (a.number || 99) - (b.number || 99) || a.order - b.order; });
        const opened = st.tone !== 'plain' || !!ui.partialsOpen;
        partials = {
            key: 'partials', title: 'Bring partials home', count: ctx.partials.length, tone: st.tone,
            word: st.tone === 'red' ? 'NOW' : (st.tone === 'amber' ? 'SOON' : ''),
            reason: st.tone === 'red' ? 'Buffer full · clear one' : (st.tone === 'amber' ? 'No empty' : ''),
            cards: opened ? ctx.partials : [], folded: !opened, openedByBoard: st.tone !== 'plain',
            strip: spots, stripWords: st.words,
            empty: opened && ctx.partials.length === 0 ? (ctx.known ? 'No partial can come home' : 'Could not look') : '',
        };
        if (st.tone === 'red') words.push('Buffer full');
        else if (st.tone === 'amber') words.push('Buffer: no empty');
    }

    // A running clear's card is the home's job, not a load to do.
    const toLoad = ctx.load.filter(function (c) { return !c.job; }).length;
    const zones = [];
    if (producers.length > 0) {
        zones.push({ key: 'load', title: 'Load', count: ctx.known ? toLoad : '', tone: 'plain', cards: ctx.load,
            empty: ctx.load.length === 0 ? (ctx.known ? 'Nothing to load right now.' : 'Could not look') : '' });
        if (ctx.refused.length > 0) {
            const red = ctx.refused.some(function (c) { return c.tone === 'red'; });
            zones.push({ key: 'refused', title: 'No parts available', count: ctx.refused.length, tone: red ? 'red' : 'plain', cards: ctx.refused });
        }
    }
    if (consumers.length > 0) {
        zones.push({ key: 'windows', title: 'At the windows', count: ctx.known ? ctx.windows.length : '', tone: 'plain', cards: ctx.windows,
            empty: ctx.windows.length === 0 ? (ctx.known ? 'No bin at any window.' : 'Could not look') : '' });
    }
    otherOrder.forEach(function (l) {
        zones.push({ key: 'other:' + l, title: l, count: otherCards[l].length, tone: 'plain', cards: otherCards[l] });
    });
    if (partials) zones.push(partials);

    // The cells row: red on a cell only where a red card fixes it; the top
    // line names every cell that is out, card or none.
    let cells = null;
    if (producers.length > 0) {
        const fixes = {};
        ctx.load.forEach(function (c) { if (c.tone === 'red' && c.fixes) fixes[c.fixes] = true; });
        cells = cellsRow(view, fixes);
        const out = [];
        ctx.cov.forEach(function (c) {
            if (c.row.role === 'consume' && c.state === 'out' && out.indexOf(c.row.cell) === -1) out.push(c.row.cell);
        });
        out.reverse().forEach(function (cell) { words.unshift(cell + ' out'); });
        if (cells.failed) words.push('Lines: could not look');
    }

    const counts = [];
    if (producers.length > 0) {
        if (ctx.known) counts.push(toLoad + ' to load');
        if (ctx.refused.length > 0) counts.push(ctx.refused.length + ' no parts');
    }
    if (consumers.length > 0 && ctx.known) {
        const arrived = ctx.windows.filter(function (c) { return c.flash; }).length;
        if (arrived > 0) counts.push(arrived + ' arrived');
        counts.push(ctx.windows.length > 0 ? ctx.windows.length + ' at the windows' : 'nothing at the windows');
    }
    otherOrder.forEach(function (l) { counts.push(otherCards[l].length + ' ' + l.toLowerCase()); });
    if (spots) {
        const p = spots.filter(function (s) { return s.state === 'partial'; }).length;
        counts.push(p + (p === 1 ? ' partial' : ' partials'));
    }

    // Show all has no Bring partials home section to colour its cards, so each
    // carries the section's tone itself, but for a home whose press waits for
    // Core: there is nothing to do there (sayPress).
    const bufferTone = partials ? partials.tone : 'plain';
    const byTile = tiles.map(function () { return []; });
    cards.forEach(function (c) {
        byTile[c.tile].push(c.partialSpot && !pressWaits(tiles[c.tile]) ? Object.assign({}, c, { tone: bufferTone }) : c);
    });
    const all = [];
    tiles.forEach(function (t, i) {
        // A home holding a partial of its part opens its node modal from Show
        // all, whatever cards it has on the board: REPLACE PARTIAL is there,
        // and so is Bring partials home (bringHomeOf). Its Bring partials home
        // card keeps its words and its tone on that tile.
        const replacing = ctx.known && replacePartialPart(t);
        if (byTile[i].length > 0 && !replacing) { all.push.apply(all, byTile[i]); return; }
        const bring = byTile[i].find(function (c) { return !!c.partialSpot; });
        if (bring) {
            all.push(Object.assign({}, bring, { key: 'tile:' + t.node.id, act: { kind: 'modal', node: t.node.id } }));
            return;
        }
        const spot = spotWords(t);
        all.push(ctx.card(t, 'tile', [0], {
            spotWords: spot.words, spotCode: spot.code, headline: headlineOf(t),
            act: { kind: 'modal', node: t.node.id },
        }));
    });

    return {
        title: (view.station && view.station.name) || '',
        words: counts.concat(words),
        tileCount: tiles.length,
        banner: stageTwoBanner(view, tiles),
        bar: bar,
        sign: ui.sign || null,
        cells: cells,
        presses: presses,
        zones: zones,
        all: all,
    };
}

// comingTo reports whether an order brings a bin to a window, whichever of the
// loader's tiles holds it: a request's order is on the tile that asked, and Core
// sends its bin to a free window.
function comingTo(tile, windows) {
    const here = shortNode(tile.node.core_node_name);
    return windows.some(function (w) {
        return liveOrders(w).some(function (o) { return shortNode(o.delivery_node) === here; });
    });
}

// boardBar is the board's bar on a board of shared windows: REQUEST EMPTY on a
// loader, REQUEST FULL with the first part the board lists on an unloader,
// offered while a window of the loader's role holds no bin and nothing is
// coming to it, posting for the first window (the server stages at the free
// one). The request is not offered while the bins are not known (whether a
// window holds a bin is what it asks), nor at a stage-2 window (takesBare),
// which nothing is asked into. says is the last request made from the bar, or
// null: that it waits for Core, or Core's refusal.
// PIN: TestJSUnits/operator-board-model.test.js
function boardBar(tiles, kind, view) {
    if (kind !== 'payload') return null;
    const entry = tiles[0];
    if (takesBare(entry)) return null;
    const role = tileRole(entry);
    const isProduce = role === 'produce';
    const windows = tiles.filter(function (t) { return tileRole(t) === role; });
    const holdsBin = function (t) { return !!(t.bin_state && t.bin_state.occupied); };
    const known = binsKnown(view);
    const canRequest = known && windows.some(function (t) { return !holdsBin(t) && !comingTo(t, windows); });
    const payload = isProduce ? '' : (cardParts(entry, view.serves)[0] || '');
    if (!isProduce && !payload) return null;
    const label = isProduce ? 'Request empty' : 'Request full';
    let why = windows.every(holdsBin) ? 'bin at node' : 'bin already inbound';
    if (!known) why = 'could not look';
    return { says: entry.request_press || null, buttons: [{
        key: 'request', enabled: canRequest,
        label: canRequest ? label : label + ' — ' + why,
        act: Object.assign(isProduce ? { kind: 'request-empty', node: entry.node.id } : { kind: 'request-full', node: entry.node.id, payload: payload },
            { saw: loaderSeen(tiles) }),
    }] };
}

// ═════════════════════════════════════════════════════════════════════════════
// Fit: one step for the whole board, columns from the width
// ═════════════════════════════════════════════════════════════════════════════
//
// The board does not scroll (Show all is the one view that may). fitBoard picks
// the largest step at which every zone fits; where none does, the last zone
// gives way first to a "+N more" card, then the one before it.
// PIN: TestJSUnits/operator-board-model.test.js ("fit", with the clip proofs)

// STEPS are the board's four sizes: a card's least height (cardHeight grows
// one with more lines) and headline, a section title and its header row, the
// spot line, the note, the gap between a card's lines and each line of the
// reason; on the reason line the word (NOW, SOON, ARRIVED), its words and the
// mark: 20, 17 and 18 px on a 24 px line at every step but the compact one
// (16, 15 and 16 px on 18 px). A window card's instruction has its own size on
// its own line. The compact step is what a 10-inch tablet falls to before any
// card goes behind "+N more"; spotName, larger than the words beside it, is
// where the card is, what matters most to the person walking to it.
export const STEPS = [
    { card: 120, headline: 32, title: 24, header: 34, spot: 15, spotName: 19, note: 15, lineGap: 5, reason: 24, word: 20, why: 17, mark: 18,
        instruction: 22, instructionLine: 26 },
    { card: 98, headline: 26, title: 20, header: 30, spot: 14, spotName: 18, note: 14, lineGap: 5, reason: 24, word: 20, why: 17, mark: 18,
        instruction: 20, instructionLine: 24 },
    { card: 74, headline: 20, title: 18, header: 28, spot: 13, spotName: 15, note: 13, lineGap: 0, reason: 24, word: 20, why: 17, mark: 18,
        instruction: 18, instructionLine: 24 },
    { card: 64, headline: 18, title: 16, header: 26, spot: 12, spotName: 14, note: 12, lineGap: 0, reason: 18, word: 16, why: 15, mark: 16,
        instruction: 15, instructionLine: 18 },
];

// GEOM is the board's fixed geometry in px, shared with operator.css's
// .os-pc-* rules: the page's padding, the top line, the gaps between bands and
// cards, the board bar, a section's padding and outline, a card's padding,
// outline, chevron and numbered badge, a folded section and the partials
// header's strip box and Show button, the status row's label, a tile's padding,
// head and lines, the press tile and an Empties line, the gaps on a reason line
// and on a window card. Measured on the glass in headless Chrome at each step.
export const GEOM = {
    padX: 20, padTop: 14, padBottom: 16, topLine: 40, gap: 10, bar: 56,
    sectionPadX: 12, sectionPadY: 22, sectionBorder: 3, headerGap: 10, cardGap: 10,
    cardPadX: 14, cardPadY: 2, cardBorder: 3, chevron: 26, badge: 48, folded: 58, stripBox: 36, toggle: 48, zoneLine: 21,
    alsoLine: 17,
    statusLabel: 27, tilePad: 27, tileGap: 10, tileHead: 43, rowLine: 37, rowUnder: 56, rowBar: 14, rowMore: 23,
    pressTile: 132, emptiesLine: 25, emptiesFoot: 46, statusFold: 48, reasonGap: 8, stateGap: 12,
};

// DESIGN is the screen STEPS, GEOM and operator.css's .os-pc-* sizes are drawn
// for, in CSS px: a 10-inch tablet, which lays the station out 1024 px wide
// (operator-display.html's viewport). MAX_SCALE is the most the board grows on
// a larger screen.
export const DESIGN = { width: 1024, height: 768 };
export const MAX_SCALE = 2;

// boardViewport is a screen (viewport {width, height}, CSS px) as the board
// lays it out: {scale, width, height}. scale is the smaller of the screen's
// width and height over DESIGN's, not under 1 (a smaller screen keeps the
// design's sizes and the fit shrinks them), at most MAX_SCALE, floored to a
// thousandth so the screen over it is not a rounding error short. width and
// height are the screen over scale, in the design's px: operator.css
// multiplies every size by --os-pc-scale (renderBoard sets it), so the fit
// and the status row lay out in these. A 1024-px tablet is scale 1.
// PIN: TestJSUnits/operator-board-model.test.js ("scale")
export function boardViewport(viewport) {
    const ratio = Math.min(viewport.width / DESIGN.width, viewport.height / DESIGN.height);
    const scale = ratio > 1 ? Math.min(MAX_SCALE, Math.floor(ratio * 1000) / 1000) : 1;
    return { scale: scale, width: viewport.width / scale, height: viewport.height / scale };
}

// columnsFor is the card columns at a width: 2 under 1000 px, 3 from 1000, 4
// from 1360, 5 from 1800 (each the narrowest at which the compact step holds a
// numbered 18-character part). A 10-inch tablet lays the station out at 1024
// px (operator-display.html's viewport), where two columns would draw each card
// as a half-screen strip and cut the rest behind "+N more".
export function columnsFor(width) {
    if (width >= 1800) return 5;
    if (width >= 1360) return 4;
    if (width >= 1000) return 3;
    return 2;
}

// textWidth is a string's width in px at a font size, weight 600, measured
// high on purpose: per class of character, between the station sans's mean
// and its widest (headless Chrome, 600 weight: capitals 0.62 em mean and 0.77
// widest, digits 0.58), so a fit that passes here does not clip on the glass.
export function textWidth(s, px) {
    let em = 0;
    String(s || '').split('').forEach(function (ch) {
        if ('MWmw@%'.indexOf(ch) !== -1) em += 0.97;
        else if ("ijlI.,:;|!`'".indexOf(ch) !== -1) em += 0.31;
        else if (ch === ' ') em += 0.28;
        else if (ch === '·') em += 0.25;
        else if (ch === '-' || ch === '_') em += 0.42;
        else if (ch >= '0' && ch <= '9') em += 0.58;
        else if (ch >= 'A' && ch <= 'Z') em += 0.68;
        else if (ch >= 'a' && ch <= 'z') em += 0.56;
        else em += 0.68;
    });
    return Math.ceil(em * px);
}

// cardInnerWidth is the width a card's text column has at a viewport width and
// column count: the section's width shared by the columns, less the card's
// padding, outline and chevron, and the badge on a numbered card.
export function cardInnerWidth(width, cols, numbered) {
    const g = GEOM;
    const section = width - 2 * g.padX - 2 * (g.sectionPadX + g.sectionBorder);
    const card = (section - (cols - 1) * g.cardGap) / cols;
    return Math.floor(card - 2 * g.cardPadX - 2 * g.cardBorder - g.chevron - (numbered ? g.badge : 0));
}

// cardFits reports whether a card's part number or bin code and its spot
// line's names fit unclipped at a step: the headline whole, and on the spot
// line the spot and its bin code whole (the words between them give way, never
// a code); and its note, its reason and its "Also" line, which wrap and are
// never cut, in two lines or fewer. A window card is its own (windowCardFits).
export function cardFits(card, step, inner) {
    if (card.window) return windowCardFits(card, step, inner);
    const s = STEPS[step];
    if (textWidth(card.headline, s.headline) > inner) return false;
    if (noteLines(card, step, inner) > 2) return false;
    if (reasonLines(card, step, inner) > 2) return false;
    if (alsoLines(card, inner) > 2) return false;
    const code = card.spotCode || '';
    return textWidth(card.spot, s.spotName) + textWidth(' · ' + code + (code ? ' · ' : ''), s.spot) <= inner;
}

// noteLines is the lines a card's note wraps to at a step, measured high (a
// wrap breaks at a word, so a line holds nine tenths of the column).
export function noteLines(card, step, inner) {
    if (!card.note) return 0;
    return Math.max(1, Math.ceil(textWidth(card.note, STEPS[step].note) / (inner * 0.9)));
}

// reasonLines is the lines a card's reason line takes at a step: its mark and
// word (NOW, ARRIVED; bold and spaced .05 em) first, then the reason, which
// wraps in what the column has left beside them, measured high as the note
// is. The reason is the card's instruction ("Send back TOTE-2", "Change to
// TOTE-1 · 3 high") and is not cut ("Send back T…" says nothing); where it
// takes more than two lines the card does not fit the step.
export function reasonLines(card, step, inner) {
    if (!card.word && !card.reason) return 0;
    if (!card.reason) return 1;
    const s = STEPS[step];
    let lead = 0;
    // The mark: on every coloured line, and beside any word (operator-board.js wordLine).
    if (card.word || card.tone === 'red' || card.tone === 'amber' || card.tone === 'green') lead += s.mark + GEOM.reasonGap;
    if (card.word) lead += textWidth(card.word, s.word) + Math.ceil(card.word.length * 0.05 * s.word) + GEOM.reasonGap;
    const why = textWidth((card.word ? '· ' : '') + card.reason, s.why);
    return Math.max(1, Math.ceil(why / ((inner - lead) * 0.9)));
}

// alsoLines is the lines a card's "Also" line (the other parts a home takes)
// wraps to, never cut: a part is never what gives way.
export function alsoLines(card, inner) {
    if (!card.also || !card.also.length) return 0;
    return Math.max(1, Math.ceil(textWidth('Also ' + card.also.join(', '), 14) / (inner * 0.9)));
}

// cardHeight is a card's height at a step: the step's, or its lines' where
// they need more (a long note at the smallest step). The lines are the spot
// line, the headline, the reason's lines, the "Also" line's and the note's,
// with the step's gap between them (operator.css's line-heights: 1.2, the
// headline 1.05, the reason the step's reason line).
export function cardHeight(card, step, inner) {
    if (card.window) return windowCardHeight(card, step, inner);
    const g = GEOM;
    const s = STEPS[step];
    let h = Math.ceil(Math.max(s.spot, s.spotName) * 1.2) + s.lineGap + Math.ceil(s.headline * 1.05);
    if (card.word || card.reason) h += s.lineGap + reasonLines(card, step, inner) * s.reason;
    if (card.also && card.also.length) h += s.lineGap + alsoLines(card, inner) * g.alsoLine;
    if (card.note) h += s.lineGap + noteLines(card, step, inner) * Math.ceil(s.note * 1.2);
    return Math.max(s.card, h + 2 * (g.cardPadY + g.cardBorder));
}

// A window card's three lines (windowCards; operator-board.js windowCard),
// each never cut: the spot's name, whole, with the cart's state beside it,
// which wraps in the room the name leaves; the headline, what is on the cart,
// which wraps (a part with its count is wider than a narrow column); the
// instruction, at its own size, which wraps; and the alarm note as on any card.
// A step where any of them needs three lines is one the card does not fit.

// stateLines is the lines a window card's state takes beside its spot's name,
// its mark (a coloured state's) and its words at the spot line's size, bold
// and spaced .05 em, measured high as the note is.
export function stateLines(card, step, inner) {
    if (!card.word) return 0;
    const s = STEPS[step];
    const room = inner - textWidth(card.spot, s.spotName) - GEOM.stateGap;
    const mark = card.tone === 'plain' ? 0 : Math.ceil(s.spot * 1.2) + GEOM.reasonGap;
    const need = mark + textWidth(card.word, s.spot) + Math.ceil(card.word.length * 0.05 * s.spot);
    if (need <= room) return 1;
    return room > 0 ? Math.ceil(need / (room * 0.9)) : Infinity;
}

// headlineLines is the lines a window card's headline wraps to: one where it
// fits whole, else measured high.
export function headlineLines(card, step, inner) {
    const w = textWidth(card.headline, STEPS[step].headline);
    return w <= inner ? 1 : Math.ceil(w / (inner * 0.9));
}

// instructionLines is the lines a window card's instruction wraps to.
export function instructionLines(card, step, inner) {
    if (!card.reason) return 0;
    return Math.max(1, Math.ceil(textWidth(card.reason, STEPS[step].instruction) / (inner * 0.9)));
}

function windowCardFits(card, step, inner) {
    if (textWidth(card.spot, STEPS[step].spotName) > inner) return false;
    return stateLines(card, step, inner) <= 2 && headlineLines(card, step, inner) <= 2 &&
        instructionLines(card, step, inner) <= 2 && noteLines(card, step, inner) <= 2;
}

// windowCardHeight is a window card's height at a step: the spot's line (a
// state on more lines adds the spot line's size a line, its first sitting on
// the name's baseline), the headline's lines, the instruction's (its own
// line, STEPS instructionLine) and the note's, the step's gap between them.
function windowCardHeight(card, step, inner) {
    const g = GEOM;
    const s = STEPS[step];
    let h = Math.ceil(s.spotName * 1.2) + Math.max(0, stateLines(card, step, inner) - 1) * Math.ceil(s.spot * 1.2);
    h += s.lineGap + headlineLines(card, step, inner) * Math.ceil(s.headline * 1.05);
    if (card.reason) h += s.lineGap + instructionLines(card, step, inner) * s.instructionLine;
    if (card.note) h += s.lineGap + noteLines(card, step, inner) * Math.ceil(s.note * 1.2);
    return Math.max(s.card, h + 2 * (g.cardPadY + g.cardBorder));
}

function zoneRows(n, cut, cols) {
    const slots = n + (cut > 0 ? 1 : 0);
    return Math.ceil(slots / cols);
}

// cardRowsHeight is the height of a zone's drawn cards: each row as tall as
// its tallest card (cardHeight; a "+N more" card is the step's), the gaps
// between rows.
function cardRowsHeight(cards, shown, cut, step, cols, width) {
    const slots = cards.slice(0, shown).map(function (c) {
        return cardHeight(c, step, cardInnerWidth(width, cols, !!c.number));
    });
    if (cut > 0) slots.push(STEPS[step].card);
    let h = 0;
    let rows = 0;
    for (let i = 0; i < slots.length; i += cols) {
        h += Math.max.apply(null, slots.slice(i, i + cols));
        rows++;
    }
    return h + (rows - 1) * GEOM.cardGap;
}

// zoneHeight is a section's height with shown of its cards drawn. A zone cut
// to no card still draws its "+N more" card, one row. The partials header
// holds the strip's boxes, and its Show / Hide button unless the board opened
// it; with no card, its empty sentence is a line under the header.
function zoneHeight(z, shown, step, cols, width) {
    const g = GEOM;
    const s = STEPS[step];
    if (z.folded) return g.folded;
    let header = s.header;
    if (z.strip) header = Math.max(header, z.openedByBoard ? g.stripBox : g.toggle);
    // The outline by tone is red 3 px, amber 2, plain 1, and operator.css
    // takes the difference out of the padding, so every zone's outline and
    // padding come to the plain one's (a red zone was counted 4 px tall).
    const base = 2 + g.sectionPadY + header;
    const cut = z.cards.length - shown;
    if (shown === 0 && cut === 0) return base + (z.strip && z.empty ? g.headerGap + g.zoneLine : 0);
    return base + g.headerGap + cardRowsHeight(z.cards, shown, cut, step, cols, width);
}

function boardHeight(zones, shown, step, cols, fixedTop, width) {
    let h = fixedTop;
    zones.forEach(function (z, i) { h += zoneHeight(z, shown[i], step, cols, width) + (i > 0 ? GEOM.gap : 0); });
    return h + GEOM.padBottom;
}

// fitBoard is the board's fit: (viewport {width, height} in the design's px,
// boardViewport's; the status row's height; the zones with their cards;
// whether the board bar is drawn) to {step, columns, shown (cards drawn per
// zone; the rest behind "+N more"), rowsPerTile}. statusHeight is a number,
// or a function of the rows a cell tile shows (statusRowLayout's height at
// that count) where those may give way.
//
//   - the width's columns, fewer where the smallest step would clip a code;
//   - the largest step at which every card's codes fit unclipped (cardFits) and
//     every zone fits the height;
//   - where no step fits the height, the smallest step whose codes fit, and the
//     zones give way from the last: cards are cut from the end of a zone, plain
//     ones only (a red or amber card is never cut; they sort first), and a
//     "+N more" card takes one slot, in a zone cut to no card too;
//   - a folded Bring partials home is one row and never cut; opened by the board
//     (amber or red) it keeps its first card and gives way only after every
//     other zone has;
//   - where the zones can give no more, a cell tile shows fewer rows (the rest
//     behind its "+N"), down to one.
export function fitBoard(viewport, statusHeight, zones, hasBar) {
    const g = GEOM;
    const statusAt = typeof statusHeight === 'function' ? statusHeight : function () { return statusHeight; };
    const topAt = function (rows) {
        const h = statusAt(rows);
        return g.padTop + g.topLine + g.gap + (hasBar ? g.bar + g.gap : 0) + (h > 0 ? h + g.gap : 0);
    };
    let fixedTop = topAt(MAX_TILE_ROWS);
    const full = zones.map(function (z) { return z.folded ? 0 : z.cards.length; });
    const fitsAt = function (step, n) {
        return zones.every(function (z) {
            return z.cards.every(function (c) { return cardFits(c, step, cardInnerWidth(viewport.width, n, !!c.number)); });
        });
    };
    // The width's columns (columnsFor), one fewer while the smallest step
    // cannot hold every card's codes at that many, or its reason or a window
    // card's lines in two lines each: a column goes back rather than a cut.
    let cols = columnsFor(viewport.width);
    while (cols > 2 && !fitsAt(STEPS.length - 1, cols)) cols--;
    const fits = function (step) { return fitsAt(step, cols); };
    for (let step = 0; step < STEPS.length; step++) {
        if (!fits(step)) continue;
        if (boardHeight(zones, full, step, cols, fixedTop, viewport.width) <= viewport.height) {
            return { step: step, columns: cols, shown: full, rowsPerTile: MAX_TILE_ROWS };
        }
    }
    const step = STEPS.length - 1;
    const shown = full.slice();
    const keep = zones.map(function (z) {
        if (z.folded) return 0;
        const coloured = z.cards.filter(function (c) { return c.tone !== 'plain'; }).length;
        return z.openedByBoard ? Math.max(1, coloured) : coloured;
    });
    const giveWay = function (i) {
        const z = zones[i];
        while (boardHeight(zones, shown, step, cols, fixedTop, viewport.width) > viewport.height && shown[i] > keep[i]) {
            const rows = zoneRows(shown[i], z.cards.length - shown[i], cols);
            // One row fewer, with a slot for "+N more".
            shown[i] = Math.max(keep[i], Math.min(shown[i] - 1, (rows - 1) * cols - 1));
        }
    };
    for (let i = zones.length - 1; i >= 0; i--) {
        if (zones[i].folded || zones[i].openedByBoard) continue;
        giveWay(i);
    }
    zones.forEach(function (z, i) { if (z.openedByBoard) giveWay(i); });
    let rows = MAX_TILE_ROWS;
    while (rows > 1 && boardHeight(zones, shown, step, cols, fixedTop, viewport.width) > viewport.height) {
        rows--;
        fixedTop = topAt(rows);
    }
    // Give back what fits: a cut that saved no height (a zone of one row cut to
    // its "+N more"), or room a later cut freed, draws its cards again, the
    // first zone first. PIN: TestJSUnits/operator-board-model.test.js ("draws every card row that fits")
    zones.forEach(function (z, i) {
        while (shown[i] < full[i]) {
            shown[i]++;
            if (boardHeight(zones, shown, step, cols, fixedTop, viewport.width) > viewport.height) { shown[i]--; break; }
        }
    });
    return { step: step, columns: cols, shown: shown, rowsPerTile: rows };
}

// statusRowLayout lays the status row (cellsRow's or pressesRow's) out at a
// width (the design's px, boardViewport's): its tiles per line, each wide enough for its longest part and count
// side by side (or with the count moved under the bar where that cannot fit),
// the lines it takes and its height, the input fitBoard takes. A cell tile
// shows at most rowsPerTile of its rows (MAX_TILE_ROWS when not given), the
// rest behind its "+N"; the "+N more" and Empties tiles sit beside the tiles.
export function statusRowLayout(status, width, rowsPerTile) {
    const most = rowsPerTile || MAX_TILE_ROWS;
    const g = GEOM;
    if (!status) return { columns: 0, lines: 0, height: 0, countUnder: false };
    const avail = width - 2 * g.padX;
    const n = status.tiles.length + (status.more > 0 ? 1 : 0) + (status.empties ? 1 : 0) + (status.failed ? 1 : 0);
    if (n === 0) return { columns: 0, lines: 0, height: 0, countUnder: false };
    let side = 0, under = 0;
    status.tiles.forEach(function (t) {
        if (t.rows) {
            t.rows.forEach(function (r) {
                const part = textWidth(r.part, 14);
                const words = textWidth(r.words, 13);
                side = Math.max(side, part + (r.words ? 8 + words : 0));
                under = Math.max(under, part, words);
            });
            side = Math.max(side, textWidth(t.cell, 14));
            under = Math.max(under, textWidth(t.cell, 14));
        } else {
            const top = textWidth(t.cell + ' · ' + t.node, 14) + 8 + textWidth(t.words, 13);
            const need = Math.max(top, textWidth(t.bin, 24), textWidth(t.part + ' · no empty ready', 12));
            side = Math.max(side, need);
            under = Math.max(under, need);
        }
    });
    if (status.empties) {
        status.empties.lines.forEach(function (l) {
            const w = textWidth(l.bin, 14) + 8 + textWidth(l.words, 14);
            side = Math.max(side, w);
            under = Math.max(under, w);
        });
    }
    const perLine = function (need) {
        return Math.max(1, Math.floor((avail + g.tileGap) / (need + g.tilePad + g.tileGap)));
    };
    let countUnder = false;
    let per = perLine(side);
    if (per < Math.min(n, MAX_STATUS_TILES + 1) && perLine(under) > per) {
        countUnder = true;
        per = perLine(under);
    }
    const columns = Math.min(per, Math.max(n, 4));
    const lines = Math.ceil(n / Math.min(per, n));
    // A cell tile's height: its head, each drawn row (a covered row is its
    // bar alone), and the "+N" when rows are hidden; the row is the tallest.
    let tileH = g.pressTile;
    if (status.tiles.length > 0 && status.tiles[0].rows) {
        tileH = 0;
        status.tiles.forEach(function (t) {
            const drawn = t.rows.slice(0, most);
            let h = g.tileHead + (t.hidden > 0 || t.rows.length > drawn.length ? g.rowMore : 0);
            drawn.forEach(function (r) { h += r.words ? (countUnder ? g.rowUnder : g.rowLine) : g.rowBar; });
            tileH = Math.max(tileH, h);
        });
    }
    if (status.empties) tileH = Math.max(tileH, g.tileHead + status.empties.lines.length * g.emptiesLine + g.emptiesFoot);
    return {
        columns: columns, lines: lines, countUnder: countUnder,
        height: g.statusLabel + lines * tileH + (lines - 1) * g.tileGap,
    };
}
