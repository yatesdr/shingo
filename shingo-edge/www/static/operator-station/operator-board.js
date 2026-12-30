// operator-board.js — draws the loader and unloader board: a station whose
// every tile is a loader's (isBoard). What it draws is boardModel's and how
// big is fitBoard's (operator-board-model.js); this file is the DOM.
//
// The board is drawn in bands: the top line, the board bar, the status row and
// one section per zone. A band is rebuilt only when what it draws changed (its
// model output and its share of the fit); every other band keeps its nodes
// and listeners. PIN: TestJSUnits/operator-loader-station.test.js (section 12)
//
// Every tap goes through the acts its caller hands in (operator-render.js).

import { el, SENDS } from './operator-util.js';
import { boardModel, boardViewport, fitBoard, statusRowLayout, GEOM } from './operator-board-model.js';

// What the person at the screen chose; this screen only, nothing is stored.
let showAll = false;
let partialsOpen = false;
// opened: the zones (by key) opened past the fit by their "+N more": every card
// drawn in place and the board scrolls, not Show all, which draws them as plain
// cards among every spot. PIN: TestJSUnits/operator-loader-station.test.js
let opened = {};
// statusOpen: the board's status row (a loader's cells, an unloader's presses)
// opened from its folded line.
let statusOpen = false;

// drawn is the board on the glass: one {key, sig, el} a band, in order. sig is
// the band's inputs as JSON; a band whose sig is unchanged is kept.
let drawn = [];

// resetBoard forgets the drawn board, when the grid is drawn as something
// else and its children are gone.
export function resetBoard() { drawn = []; }

// mark is the shape that goes with a colour: red a solid disc, amber an open
// triangle, green a ringed check, so they read apart without the hue.
// currentColor draws it.
function mark(tone) {
    const span = el('span', { className: 'os-pc-mark' });
    if (tone === 'green') {
        span.innerHTML = '<svg width="18" height="18" viewBox="0 0 18 18" aria-hidden="true"><circle cx="9" cy="9" r="7.6" fill="none" ' +
            'stroke="currentColor" stroke-width="1.8"/><path d="M5.4 9.3L7.9 11.7L12.6 6.6" fill="none" stroke="currentColor" ' +
            'stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/></svg>';
        return span;
    }
    span.innerHTML = tone === 'red'
        ? '<svg width="18" height="18" viewBox="0 0 18 18" aria-hidden="true"><circle cx="9" cy="9" r="8" fill="currentColor"/>' +
          '<path class="os-pc-mark-ink" d="M9 4.6V10" stroke-width="2.2" stroke-linecap="round"/>' +
          '<circle class="os-pc-mark-dot" cx="9" cy="13.1" r="1.25"/></svg>'
        : '<svg width="18" height="18" viewBox="0 0 18 18" aria-hidden="true"><path d="M9 2.5L16.5 15.5H1.5Z" fill="none" ' +
          'stroke="currentColor" stroke-width="1.8" stroke-linejoin="round"/><path d="M9 7.5V11" stroke="currentColor" ' +
          'stroke-width="1.8" stroke-linecap="round"/><circle cx="9" cy="13.2" r="1" fill="currentColor"/></svg>';
    return span;
}

function chevron() {
    const span = el('span', { className: 'os-pc-chevron' });
    span.innerHTML = '<svg width="14" height="22" viewBox="0 0 14 22" aria-hidden="true"><path d="M3 3L11 11L3 19" fill="none" ' +
        'stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"/></svg>';
    return span;
}

// wordLine is a tone's word and its reason: "NOW · CELL-1 out". Plain carries no
// word, only the reason. A coloured line always carries its mark, a word or
// not (a refused part's red card has none: its section says No parts).
function wordLine(cls, tone, word, reason) {
    const line = el('span', { className: cls });
    if (word || tone === 'red' || tone === 'amber' || tone === 'green') line.appendChild(mark(tone));
    if (word) line.appendChild(el('span', { className: 'os-pc-word', textContent: word }));
    if (reason) line.appendChild(el('span', { className: 'os-pc-why', textContent: (word ? '· ' : '') + reason }));
    return line;
}

// noteLine is a card's note, amber where Core refused a press (sayPress).
function noteLine(card) {
    return el('span', { className: 'os-pc-note' + (card.warn ? ' os-pc-note--warn' : ''), textContent: card.note });
}

// windowCard draws a cart at an unloader window in its three lines
// (windowCards): the spot's name with the cart's state beside it (its mark on
// a coloured state), what is on the cart, and the instruction, a change amber;
// then any alarm note. The chevron and the tap are any card's.
function windowCard(card, acts) {
    const btn = el('button', { type: 'button', className: 'os-pc-card os-pc-card--window os-pc-card--' + card.tone +
        (card.flash ? ' os-pc-card--flash' : '') });
    const body = el('span', { className: 'os-pc-card-body' });
    const top = el('span', { className: 'os-pc-win-top' });
    top.appendChild(el('span', { className: 'os-pc-spot-name', textContent: card.spot }));
    if (card.word) {
        const state = el('span', { className: 'os-pc-state' });
        if (card.tone !== 'plain') state.appendChild(mark(card.tone));
        state.appendChild(el('span', { className: 'os-pc-state-words', textContent: card.word }));
        top.appendChild(state);
    }
    body.appendChild(top);
    body.appendChild(el('span', { className: 'os-pc-headline', textContent: card.headline }));
    if (card.reason) {
        body.appendChild(el('span', { className: 'os-pc-instruction' + (card.change ? ' os-pc-instruction--change' : ''),
            textContent: card.reason }));
    }
    if (card.note) body.appendChild(noteLine(card));
    btn.appendChild(body);
    btn.appendChild(chevron());
    btn.addEventListener('click', function () { acts.act(card.act); });
    return btn;
}

// buildCard draws one card. The spot's name and any code on the spot line
// never shrink; the words between them do.
function buildCard(card, acts) {
    if (card.window) return windowCard(card, acts);
    const btn = el('button', { type: 'button', className: 'os-pc-card os-pc-card--' + card.tone + (card.flash ? ' os-pc-card--flash' : '') });
    if (card.number) {
        btn.classList.add('os-pc-card--numbered');
        btn.appendChild(el('span', { className: 'os-pc-num', textContent: String(card.number) }));
    }
    const body = el('span', { className: 'os-pc-card-body' });
    const spot = el('span', { className: 'os-pc-spot' });
    spot.appendChild(el('span', { className: 'os-pc-spot-name', textContent: card.spot }));
    if (card.spotWords) spot.appendChild(el('span', { className: 'os-pc-spot-words', textContent: ' · ' + card.spotWords }));
    if (card.spotCode) spot.appendChild(el('span', { className: 'os-pc-spot-code', textContent: ' ' + card.spotCode }));
    body.appendChild(spot);
    body.appendChild(el('span', { className: 'os-pc-headline', textContent: card.headline }));
    if (card.also && card.also.length) {
        body.appendChild(el('span', { className: 'os-pc-also', textContent: 'Also ' + card.also.join(', ') }));
    }
    if (card.word || card.reason) body.appendChild(wordLine('os-pc-reason', card.tone, card.word, card.reason));
    if (card.note) body.appendChild(noteLine(card));
    btn.appendChild(body);
    btn.appendChild(chevron());
    btn.addEventListener('click', function () { acts.act(card.act); });
    return btn;
}

// moreCard opens its zone in place (opened); lessCard, drawn after an opened
// zone's last card, folds it back to the fit.
function moreCard(n, key, acts) {
    const btn = el('button', { type: 'button', className: 'os-pc-card os-pc-more', textContent: '+' + n + ' more' });
    btn.addEventListener('click', function () { opened[key] = true; acts.rerender(); });
    return btn;
}

function lessCard(key, acts) {
    const btn = el('button', { type: 'button', className: 'os-pc-card os-pc-more os-pc-less', textContent: 'Show less' });
    btn.addEventListener('click', function () { delete opened[key]; acts.rerender(); });
    return btn;
}

// ── the bands ────────────────────────────────────────────────────────────────

// buildBanner draws the stage-2 running banner (stageTwoBanner): one chip per
// line and the bin types its running payload may ride, a waiting line's tag amber
// at its chip's edge. A changeover in flight rides as incoming chips beside
// the running ones, and the label names it. Display-only: nothing here taps.
function buildBanner(rows) {
    const bar = el('div', { className: 'os-s2b' });
    const changing = rows.some(function (r) { return r.incoming; });
    bar.appendChild(el('span', { className: 'os-s2b-label' + (changing ? ' os-s2b-label--changing' : ''),
        textContent: changing ? 'CHANGE OVER IN PROGRESS' : 'RUNNING' }));
    rows.forEach(function (r) {
        const chip = el('span', { className: 'os-s2b-chip' + (r.incoming ? ' os-s2b-chip--incoming' : '') });
        chip.appendChild(el('span', { className: 'os-s2b-chip-line', textContent: r.line }));
        chip.appendChild(el('span', { className: 'os-s2b-chip-dot', textContent: '·' }));
        chip.appendChild(el('span', { className: 'os-s2b-chip-type', textContent: r.carrier }));
        if (r.incoming) chip.appendChild(el('span', { className: 'os-s2b-chip-in', textContent: 'incoming' }));
        if (r.waiting) chip.appendChild(el('span', { className: 'os-s2b-chip-wait', textContent: 'waiting' }));
        bar.appendChild(chip);
    });
    return bar;
}

function buildTop(m, acts) {
    const top = el('div', { className: 'os-pc-top' });
    const left = el('div', { className: 'os-pc-top-left' });
    left.appendChild(el('span', { className: 'os-pc-title', textContent: m.title }));
    left.appendChild(el('span', { className: 'os-pc-words', textContent: m.words.join(' · ') }));
    top.appendChild(left);
    // The stale sign: what the screen knows, in words (staleSign).
    if (m.sign) {
        top.appendChild(el('span', { className: 'os-pc-sign os-pc-sign--' + m.sign.dot, textContent: m.sign.words.join(' · ') }));
    }
    const btn = el('button', { type: 'button', className: 'os-pc-btn os-pc-showall',
        textContent: showAll ? 'Show work' : 'Show all ' + m.tileCount });
    btn.addEventListener('click', function () { showAll = !showAll; acts.rerender(); });
    top.appendChild(btn);
    return top;
}

function buildBar(bar, acts) {
    const wrap = el('div', { className: 'os-pc-bar' });
    bar.buttons.forEach(function (b) {
        const btn = el('button', { type: 'button', className: 'os-pc-btn' + (b.key === 'request' ? ' os-pc-btn--primary' : ''),
            textContent: b.label, dataset: /^request-/.test(b.act.kind) ? SENDS : null });
        if (!b.enabled || acts.busy(b.act)) btn.disabled = true;
        else btn.addEventListener('click', function () { acts.act(b.act); });
        wrap.appendChild(btn);
    });
    if (bar.says) wrap.appendChild(el('span', { className: 'os-pc-bar-says' + (bar.says.refused ? ' os-pc-note--warn' : ''), textContent: bar.says.text }));
    return wrap;
}

function bar(fraction, tick, cls) {
    const track = el('span', { className: 'os-pc-track' + (cls ? ' ' + cls : '') });
    const fill = el('span', { className: 'os-pc-fill' });
    fill.style.width = Math.round(Math.max(0, Math.min(1, fraction)) * 100) + '%';
    track.appendChild(fill);
    if (tick > 0) {
        const t = el('span', { className: 'os-pc-tick' });
        t.style.left = Math.round(Math.min(1, tick) * 100) + '%';
        track.appendChild(t);
    }
    return track;
}

// buildStatusBar is a board's status row folded to one line, the one shape
// both rows fold to (a loader's cells, an unloader's presses): a label, each
// item with its words, red where red, and Show / Hide. The whole line is the
// tap, and opening it draws the row's tiles under it.
function buildStatusBar(label, items, open, acts) {
    const red = items.some(function (it) { return it.red; });
    const btn = el('button', { type: 'button', className: 'os-pc-cellbar' + (red ? ' os-pc-cellbar--red' : '') });
    btn.appendChild(el('span', { className: 'os-pc-cellbar-label', textContent: label }));
    const list = el('span', { className: 'os-pc-cellbar-list' });
    items.forEach(function (it) {
        const cell = el('span', { className: 'os-pc-cellbar-cell' + (it.red ? ' os-pc-cellbar-cell--red' : '') +
            (it.quiet ? ' os-pc-cellbar-cell--quiet' : '') });
        cell.appendChild(el('span', { className: 'os-pc-cellbar-name', textContent: it.name }));
        if (it.words) cell.appendChild(el('span', { className: 'os-pc-cellbar-words', textContent: it.words }));
        list.appendChild(cell);
    });
    btn.appendChild(list);
    btn.appendChild(el('span', { className: 'os-pc-cellbar-toggle', textContent: open ? 'Hide' : 'Show' }));
    btn.addEventListener('click', function () { statusOpen = !statusOpen; acts.rerender(); });
    return btn;
}

// cellItems are the cells row's folded items: each cell, closest to running
// out first, with its most urgent row's words ("waiting" for a cell that has
// asked), red where a red card fixes it.
function cellItems(cells) {
    const items = [];
    if (cells.failed) items.push({ name: 'could not look', quiet: true });
    cells.tiles.forEach(function (t) {
        const first = t.rows[0];
        items.push({ name: t.cell, words: first ? (first.state === 'waiting' ? 'waiting' : first.words) : '',
            red: t.red, quiet: t.covered });
    });
    if (cells.more > 0) items.push({ name: '+' + cells.more + ' more', quiet: true });
    return items;
}

// pressItems are the presses row's folded items: each press, closest to full
// first, with its count ("24 of 132", "full"), red where a red cart fixes it;
// then the empties ready, by bin.
function pressItems(p) {
    const items = p.tiles.map(function (t) {
        return { name: t.cell + ' · ' + t.node, words: t.words, red: t.red };
    });
    if (p.more > 0) items.push({ name: '+' + p.more + ' more', quiet: true });
    if (p.empties) {
        items.push({ name: 'Empties', words: p.empties.lines.filter(function (l) { return !l.small; })
            .map(function (l) { return l.bin + ' ' + l.words; }).join(', ') });
    }
    return items;
}

function buildCells(cells, layout, rowsPerTile, open, acts) {
    const wrap = el('div', { className: 'os-pc-status' });
    wrap.appendChild(buildStatusBar('Lines', cellItems(cells), open, acts));
    if (!open) return wrap;
    const row = el('div', { className: 'os-pc-tiles' + (layout.countUnder ? ' os-pc-tiles--under' : '') });
    row.style.setProperty('--os-pc-tile-cols', String(layout.columns || 1));
    if (cells.failed) {
        row.appendChild(el('div', { className: 'os-pc-tile os-pc-tile--quiet', textContent: 'Lines: could not look' }));
    }
    cells.tiles.forEach(function (t) {
        const tile = el('div', { className: 'os-pc-tile' + (t.red ? ' os-pc-tile--red' : '') + (t.covered ? ' os-pc-tile--quiet' : '') });
        tile.appendChild(el('div', { className: 'os-pc-tile-name', textContent: t.cell }));
        const hidden = t.hidden + Math.max(0, t.rows.length - rowsPerTile);
        t.rows.slice(0, rowsPerTile).forEach(function (r) {
            const line = el('div', { className: 'os-pc-row os-pc-row--' + r.state + (r.red ? ' os-pc-row--red' : '') });
            if (r.words) {
                const words = el('div', { className: 'os-pc-row-words' });
                words.appendChild(el('span', { className: 'os-pc-row-part', textContent: r.part }));
                words.appendChild(el('span', { className: 'os-pc-row-count', textContent: r.words }));
                line.appendChild(words);
            }
            const cap = r.capacity > 0 ? r.capacity : 0;
            line.appendChild(bar(cap && r.left != null ? r.left / cap : 0, cap ? r.tick / cap : 0,
                r.left == null ? 'os-pc-track--unknown' : ''));
            tile.appendChild(line);
        });
        if (hidden > 0) tile.appendChild(el('div', { className: 'os-pc-tile-more', textContent: '+' + hidden }));
        row.appendChild(tile);
    });
    if (cells.more > 0) row.appendChild(el('div', { className: 'os-pc-tile os-pc-tile--quiet os-pc-tile--more', textContent: '+' + cells.more + ' more lines' }));
    wrap.appendChild(row);
    return wrap;
}

// buildPresses is an unloader board's status band: the lines it serves, under
// the word "Lines", as on a loader's (buildCells).
function buildPresses(p, layout, open, acts) {
    const wrap = el('div', { className: 'os-pc-status' });
    wrap.appendChild(buildStatusBar('Lines', pressItems(p), open, acts));
    if (!open) return wrap;
    const row = el('div', { className: 'os-pc-tiles' });
    row.style.setProperty('--os-pc-tile-cols', String(layout.columns || 1));
    p.tiles.forEach(function (t) {
        const tile = el('div', { className: 'os-pc-tile os-pc-press' + (t.red ? ' os-pc-tile--red' : '') });
        const top = el('div', { className: 'os-pc-press-top' });
        top.appendChild(el('span', { className: 'os-pc-tile-name', textContent: t.cell + ' · ' + t.node }));
        top.appendChild(el('span', { className: 'os-pc-row-count', textContent: t.words }));
        tile.appendChild(top);
        tile.appendChild(el('div', { className: 'os-pc-press-bin', textContent: t.bin }));
        tile.appendChild(bar(t.capacity > 0 && t.have != null ? t.have / t.capacity : 0, 0, ''));
        tile.appendChild(el('div', { className: 'os-pc-press-part', textContent: t.part + (t.ready ? '' : ' · no empty ready') }));
        row.appendChild(tile);
    });
    if (p.more > 0) row.appendChild(el('div', { className: 'os-pc-tile os-pc-tile--quiet os-pc-tile--more', textContent: '+' + p.more + ' more' }));
    if (p.empties) {
        const tile = el('div', { className: 'os-pc-tile os-pc-empties' });
        tile.appendChild(el('div', { className: 'os-pc-tile-name', textContent: 'Empties ready' }));
        p.empties.lines.forEach(function (l) {
            const line = el('div', { className: 'os-pc-empties-line' + (l.words === 'none' ? ' os-pc-empties-line--none' : '') +
                (l.small ? ' os-pc-empties-line--height' : '') });
            line.appendChild(el('span', { className: 'os-pc-row-part', textContent: l.bin }));
            line.appendChild(el('span', { className: 'os-pc-row-count', textContent: l.words }));
            tile.appendChild(line);
        });
        tile.appendChild(el('div', { className: 'os-pc-empties-open', textContent: p.empties.open + ' open' }));
        if (p.empties.group) tile.appendChild(el('div', { className: 'os-pc-press-part', textContent: p.empties.group }));
        row.appendChild(tile);
    }
    wrap.appendChild(row);
    return wrap;
}

// buildStrip draws the buffer's spots in the plant's order: a numbered outline
// a partial, "F" a full, a filled box an empty bin, a filled box with an
// outline one coming (a clear is moving an empty there), a dashed box open,
// "?" a spot the board cannot place.
function buildStrip(z) {
    const strip = el('span', { className: 'os-pc-strip' });
    z.strip.forEach(function (s) {
        const box = el('span', { className: 'os-pc-spot-box os-pc-spot-box--' + s.state });
        if (s.state === 'partial') box.textContent = String(s.number);
        else if (s.state === 'full') box.textContent = 'F';
        else if (s.state === 'unknown') box.textContent = '?';
        strip.appendChild(box);
    });
    return strip;
}

// buildZone draws a zone with shown of its cards, the rest behind "+N more";
// less, where the zone is opened past the fit, ends it with "Show less".
function buildZone(z, shown, cols, less, acts) {
    const sec = el('section', { className: 'os-pc-zone os-pc-zone--' + z.tone + (z.folded ? ' os-pc-zone--folded' : '') });
    const head = el('div', { className: 'os-pc-zone-head' });
    head.appendChild(el('span', { className: 'os-pc-rail' }));
    head.appendChild(el('span', { className: 'os-pc-zone-title', textContent: z.title }));
    head.appendChild(el('span', { className: 'os-pc-zone-count', textContent: String(z.count) }));
    if (z.word) head.appendChild(wordLine('os-pc-zone-reason', z.tone, z.word, z.reason));
    // A zone with no card says so beside its title; the partials section,
    // whose header carries its strip, says it on one line under the header.
    const emptyLine = z.empty && z.cards.length === 0 ? z.empty : '';
    if (emptyLine && !z.strip) head.appendChild(el('span', { className: 'os-pc-zone-empty', textContent: emptyLine }));
    if (z.strip) {
        if (z.folded) head.appendChild(el('span', { className: 'os-pc-strip-words', textContent: z.stripWords }));
        head.appendChild(buildStrip(z));
        if (!z.openedByBoard) {
            const t = el('button', { type: 'button', className: 'os-pc-btn os-pc-toggle', textContent: z.folded ? 'Show' : 'Hide' });
            t.addEventListener('click', function () { partialsOpen = !partialsOpen; acts.rerender(); });
            head.appendChild(t);
        }
    }
    sec.appendChild(head);
    if (emptyLine && z.strip) sec.appendChild(el('div', { className: 'os-pc-zone-empty os-pc-zone-line', textContent: emptyLine }));
    // A zone cut to no card still draws its "+N more" (fitBoard counts it).
    if (z.cards.length > 0) {
        const grid = el('div', { className: 'os-pc-cards' });
        grid.style.setProperty('--os-pc-cols', String(cols));
        z.cards.slice(0, shown).forEach(function (c) { grid.appendChild(buildCard(c, acts)); });
        if (shown < z.cards.length) grid.appendChild(moreCard(z.cards.length - shown, z.key, acts));
        else if (less) grid.appendChild(lessCard(z.key, acts));
        sec.appendChild(grid);
    }
    return sec;
}

// ── the board ────────────────────────────────────────────────────────────────

// renderBoard draws the board into grid. viewport is {width, height}; acts is
// {act(act), busy(act), rerender()}, the caller's door to each panel and
// whether a bar request is in flight; when(iso) the clock a refusal's time is
// printed in; sign the station's stale sign (staleSign), drawn in the top line.
export function renderBoard(grid, view, viewport, acts, when, sign) {
    const m = boardModel(view, { partialsOpen: partialsOpen, when: when, sign: sign });
    const status = m.cells || m.presses;
    // The status row (a loader's cells, an unloader's presses) is one folded
    // line (GEOM.statusFold) to the fit: the board is the work. Opened, its
    // tiles draw under the line and the board scrolls to the work below them.
    // PIN: TestJSUnits/operator-loader-station.test.js (section 16)
    const statusAt = function () { return status ? GEOM.statusFold : 0; };
    // The board grows with the screen (boardViewport): operator.css draws
    // every size at --os-pc-scale, and the fit and the status row lay out in
    // the design's px, the screen over the scale.
    const at = boardViewport(viewport);
    let zones = m.zones;
    let fit;
    if (showAll) {
        zones = [{ key: 'all', title: 'All spots', count: m.all.length, tone: 'plain', cards: m.all }];
        fit = fitBoard({ width: at.width, height: Infinity }, statusAt, zones, !!m.bar);
    } else {
        fit = fitBoard(at, statusAt, zones, !!m.bar);
    }
    // A zone opened by its "+N more" draws every card at the fit's step and
    // columns, and the board scrolls; a zone the fit no longer cuts is closed.
    let shown = fit.shown;
    const less = zones.map(function () { return false; });
    if (!showAll) {
        shown = fit.shown.map(function (n, i) {
            const z = zones[i];
            if (!opened[z.key]) return n;
            if (n >= z.cards.length) { delete opened[z.key]; return n; }
            less[i] = true;
            return z.cards.length;
        });
    }
    const layout = statusRowLayout(status, at.width, fit.rowsPerTile);
    grid.style.setProperty('--os-pc-scale', String(at.scale));
    grid.classList.remove('os-pc-step-0', 'os-pc-step-1', 'os-pc-step-2', 'os-pc-step-3');
    grid.classList.add('os-pc-step-' + fit.step);
    if (showAll) grid.classList.add('os-pc-showall'); else grid.classList.remove('os-pc-showall');
    if (less.some(Boolean)) grid.classList.add('os-pc-zoneopen'); else grid.classList.remove('os-pc-zoneopen');
    if (status && statusOpen) grid.classList.add('os-pc-cellsopen'); else grid.classList.remove('os-pc-cellsopen');

    const bands = [];
    if (m.banner) {
        bands.push({ key: 'banner', inputs: [m.banner], build: function () { return buildBanner(m.banner); } });
    }
    bands.push({ key: 'top', inputs: [m.title, m.words, m.tileCount, showAll, m.sign], build: function () { return buildTop(m, acts); } });
    if (m.bar) {
        bands.push({ key: 'bar', inputs: [m.bar, m.bar.buttons.map(function (b) { return acts.busy(b.act); })],
            build: function () { return buildBar(m.bar, acts); } });
    }
    if (m.cells) {
        bands.push({ key: 'cells', inputs: [m.cells, layout, fit.rowsPerTile, statusOpen],
            build: function () { return buildCells(m.cells, layout, fit.rowsPerTile, statusOpen, acts); } });
    }
    if (m.presses) {
        bands.push({ key: 'presses', inputs: [m.presses, layout, statusOpen],
            build: function () { return buildPresses(m.presses, layout, statusOpen, acts); } });
    }
    zones.forEach(function (z, i) {
        bands.push({ key: 'zone:' + z.key, inputs: [z, shown[i], fit.columns, less[i]],
            build: function () { return buildZone(z, shown[i], fit.columns, less[i], acts); } });
    });
    if (drawn.length === 0) grid.innerHTML = '';
    drawn = bands.map(function (b, i) {
        const sig = JSON.stringify(b.inputs);
        const kept = drawn.find(function (d) { return d.key === b.key && d.sig === sig; });
        const node = kept ? kept.el : b.build();
        if (grid.children[i] !== node) grid.insertBefore(node, grid.children[i] || null);
        return { key: b.key, sig: sig, el: node };
    });
    while (grid.children.length > drawn.length) grid.children[drawn.length].remove();
}
