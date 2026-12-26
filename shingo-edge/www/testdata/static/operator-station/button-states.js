// button-states.js — what a person sees at one node of a station's screen, in
// words, for the button states table: the tile (tileView), the lines its panel adds
// (panelRows), the buttons the panel offers (renderModal) and the station's
// sign (staleSign), all the station's own code.
//
// It reads one JSON object a line, {view, node}, and answers each with one,
// {sign, says, offers}, until its input ends. Times print as HH:MM, so what it
// says does not move with the clock.
//
// Not a test itself: it sits in testdata, outside the module's embed.

'use strict';

const content = { innerHTML: '', querySelectorAll: () => [] };
let view = null;
const ctx = require('./lend-card.js')({
    console, JSON, Number, Array, Object, Math, Date, String,
    nodeModalContent: content,
    getView: () => view,
    getSelectedNodeID: () => null,
    findNodeByID: () => null,
    releasePostsAtPress: () => false,
    isReplenishing: () => false,
    handleModalAction: () => {},
    REFUSE_LABEL: 'NO PARTS AVAILABLE',
    UNDO_LABEL: 'UNDO',
});

// says is the tile's count or word, its statuses, and the panel's lines that
// are not on the tile: "EMPTY · Tap to load (blue)".
function says(entry) {
    const claim = entry.active_claim;
    const left = (entry.runtime || {}).remaining_uop_cached || 0;
    const card = claim && !ctx.loaderOf(entry) ? ctx.cellCardAction(entry, claim, left) : null;
    const tile = ctx.tileView(entry, card);
    const filled = { act: ' (blue)', stop: ' (red)' }[tile.kind] || '';
    const words = [[tile.count, tile.of].filter(Boolean).join(' ')];
    tile.says.forEach(function (s, i) { words.push(s.text + (s.warn ? ' (amber)' : i === 0 ? filled : '')); });
    ctx.panelRows(entry).forEach(function (r) {
        if (r.why || !tile.says.some(s => s.text === r.bold)) words.push('panel: ' + [r.bold, r.why, r.then].filter(Boolean).join(', '));
    });
    return words.join(' · ');
}

// offers is what a tap on the tile opens (createNodeButton): at an unloader's
// window one panel, by its act's name, or nothing with no bin there; at any other
// tile the node's panel, the cards that can be tapped and its buttons, in order, a
// greyed one with why. CLOSE is left out: it stands on every panel.
function offers(entry) {
    if (ctx.isUnloaderWindow(entry)) {
        if (!entry.bin_state || !entry.bin_state.occupied) return [];
        return ['the ' + ctx.windowAct(entry, 'grid', ctx.clearHighlight(entry, view.serves)).kind + ' panel'];
    }
    ctx.renderModal(entry);
    const html = content.innerHTML, out = [];
    const button = /<button type="button" class="os-(?:action|board-refusal)-btn[^"]*"([^>]*)>([^<]*)<\/button>(?:<div class="os-action-why">([^<]*)<\/div>)?/g;
    const card = /<div class="os-demand-card"[^>]* data-action="[^"]*"[^>]*>(.*?)(?=<div class="os-demand-card"|<button|$)/g;
    for (const m of html.matchAll(card)) out.push(m[1].replace(/<[^>]*>/g, ' ').replace(/\s+/g, ' ').trim());
    for (const m of html.matchAll(button)) {
        if (m[2] === 'CLOSE') continue;
        out.push(m[2] + (/ disabled/.test(m[1]) ? ' (grey' + (m[3] ? ': ' + m[3] : '') + ')' : ''));
    }
    return out;
}

require('readline').createInterface({ input: process.stdin }).on('line', function (line) {
    const asked = JSON.parse(line);
    view = asked.view;
    const answer = { sign: ctx.staleSign(view, { answering: true }, () => 'HH:MM').words.join(' · '), says: '', offers: [] };
    const entry = (view.nodes || []).find(n => n.node.id === asked.node);
    if (entry) {
        answer.says = says(entry);
        answer.offers = offers(entry);
    }
    process.stdout.write(JSON.stringify(answer) + '\n');
});
