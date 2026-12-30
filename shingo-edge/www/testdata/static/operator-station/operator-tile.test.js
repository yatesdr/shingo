// operator-tile.test.js, a case of TestJSUnits: what a tile of the node grid
// says and when it is filled (tileView, operator-tile.js), for a line and for a
// loader window. Filled is a person's to act on: blue for a move to make now, red
// for what nothing goes on without; every other tile is dark, with its level in a
// bar. One status, the most important one; auto-reorder and keep-staged held may
// show together. The button the tile follows is the panel's own (cellCardAction),
// real, in a vm (lend-card.js). What is drawn of it is
// operator-loader-station.test.js's (section 22). The panel of the same spot
// draws the same bar.
'use strict';

let passed = 0, failed = 0;
function eq(got, want, label) {
    if (got === want) { passed++; return; }
    failed++;
    console.error('FAIL: ' + label + '\n   got:  ' + JSON.stringify(got) + '\n   want: ' + JSON.stringify(want));
}

const panel = { innerHTML: '', querySelectorAll: () => [] };
const ctx = require('./lend-card.js')({ console, nodeModalContent: panel, getView: () => ({ process: { id: 3 } }), isReplenishing: () => false, handleModalAction: () => {} });
const NODE = { id: 12, process_id: 3, name: 'LINE-1', core_node_name: 'LINE-1' };
const inMin = m => new Date(Date.now() + m * 60000).toISOString();

function line(o) {
    o = o || {};
    const claim = o.claim === null ? null : Object.assign({ role: 'consume', swap_mode: 'two_robot', payload_code: 'PART-A',
        uop_capacity: 80, auto_reorder: true }, o.claim);
    const left = o.left === undefined ? 66 : o.left, bin = o.bin !== false;
    return Object.assign({ node: NODE, active_claim: claim, orders: [], releases_as_pair: true,
        runtime: { active_bin_id: bin ? 1 : null, remaining_uop_cached: left },
        bin_state: { occupied: bin, bin_label: 'BIN-1' } }, o.entry);
}
const view = e => ctx.tileView(e, e.loader || !e.active_claim ? null
    : ctx.cellCardAction(e, e.active_claim, e.runtime.remaining_uop_cached));
// says is the tile's fill and its statuses: 'act: Tap to release', an amber one starred.
const says = e => { const v = view(e); return (v.kind ? v.kind + ': ' : '') + v.says.map(s => (s.warn ? '*' : '') + s.text).join(' + '); };
const pair = (a, b) => [Object.assign({ id: 1, sibling_order_id: 2 }, a), Object.assign({ id: 2, sibling_order_id: 1 }, b)];

// ── An ordinary line says nothing: a dark tile, its count and its level ──
{
    const v = view(line());
    eq(says(line()), '', 'a line running: no fill and no status');
    eq(JSON.stringify([v.name, v.count, v.of, v.part, v.word]), JSON.stringify(['LINE-1', '66', '/ 80', 'PART-A', false]), 'its name, count, pack and part');
    eq(JSON.stringify(v.level), JSON.stringify({ pct: 83, color: ctx.fillColor(66 / 80, 66) }), 'its level, in the panel\'s own colour rule');
}
eq(view(line({ left: 30 })).level.color, ctx.fillColor(30 / 80, 30), 'a level getting low');
eq(view(line({ left: 0 })).level.pct, 0, 'an empty level');
eq(view(line({ left: 200 })).level.pct, 100, 'a count past the pack: a full bar, not a wider one');
eq(view(line({ left: -3 })).level.pct, 0, 'a count below nothing');
for (const [left, bar] of [[-893, '0% red'], [0, '0% red'], [20, '25% red'], [40, '50% amber'], [66, '83% green-bright'], [200, '100% green-bright']]) {
    ctx.renderModal(line({ left }));
    const m = /modal-fill-level" style="width:([^;]*);background:var\(--os-([a-z-]+)\)"/.exec(panel.innerHTML) || [];
    eq(m[1] + ' ' + m[2], bar, 'the panel\'s bar at a count of ' + left);
    const v = view(line({ left })).level;
    eq(v.pct + '% ' + v.color, m[1] + ' var(--os-' + m[2] + ')', 'the tile\'s bar is the panel\'s, at a count of ' + left);
}
eq(view(line({ bin: false, left: 9 })).count + ' ' + view(line({ bin: false, left: 9 })).level.pct, 'NO BIN 0', 'no bin: NO BIN, not the count of the last one');
{
    const v = view(line({ left: 1616, claim: { uop_capacity: 1920, pieces_per_cycle: 8 } }));
    eq(v.count + ' ' + v.of + ' ' + v.parts, '202 / 240 1616 parts', 'above a ratio of 1: units big, the parts beside them');
}
{
    const v = view(line({ claim: null }));
    eq(v.count + '|' + v.part + '|' + v.level, '--||null', 'a position with no claim has no count, part or level');
}

// ── 1 Blue: a robot or a bin waits on the operator ───────────────────────
const bothHeld = { auto_reorder_chip: 'off', auto_reorder_note: 'x', keep_staged_chip: 'off', keep_staged_note: 'y' };
eq(says(line({ entry: { swap_ready: true } })), 'act: Tap to release', 'both robots parked');
eq(says(line({ entry: Object.assign({ swap_ready: true, spot_blocked: { bin: 'B', spot: 'S', why: 'w' } }, bothHeld) })), 'act: Tap to release',
    'a RELEASE goes before a blocked spot and the holds: it can be done now');
eq(says(line({ entry: { swap_ready: true, curtain_ok: false } })), 'act: Clear light curtain', 'a RELEASE the light curtain holds: what to do first');
eq(says(line({ entry: { orders: [{ id: 1, status: 'staged' }], releases_as_pair: false } })), 'act: Tap to release', 'one robot parked for its own RELEASE');
eq(says(line({ entry: { orders: [{ id: 1, status: 'staged' }], releases_as_pair: false, release_refused: 'being cancelled' } })), 'Robot waiting',
    'a RELEASE the server refuses is nobody\'s move');
eq(says(line({ entry: { orders: [{ id: 1, status: 'delivered', auto_confirm: false }] } })), 'act: Tap to confirm', 'a bin to sign for');

// ── 2 Red: nothing goes on until someone puts it right ───────────────────
const BLOCKED = { bin: 'BIN-9', spot: 'SPOT-1', why: 'It is locked.' };
eq(says(line({ entry: Object.assign({ spot_blocked: BLOCKED, orders: pair({ status: 'dispatched' }, { status: 'queued' }) }, bothHeld) })), 'stop: Move bin off spot',
    'a bin only a person can move, before the robots and the holds');
eq(says(line({ entry: { orders: [{ id: 1, status: 'faulted', fault_line: 'Fault · Obstacle ahead' }] } })), 'stop: Robot fault', 'a robot that has faulted');
eq(says(line({ entry: { orders: [{ id: 1, status: 'faulted', fault_line: 'Replanning · R3' }] } })), 'Robot replanning', 'a robot being replanned is still coming');

// ── 3 A RELEASE that went out, a robot on the move ───────────────────────
const NOBIN = { bin: false };
const REFUSED = { supply_refused_for_me: { answered: true, payload_code: 'PART-A', loader_node: 'L' } };
const one = (o, extra) => line(Object.assign({}, extra, { entry: { orders: [Object.assign({ id: 1 }, o)] } }));
eq(says(one({ status: 'dispatched' })), 'Robot coming', 'a robot has the order');
eq(says(one({ status: 'in_transit', eta: inMin(5) }, NOBIN)), 'Bin in 5 min', 'a bin with a time');
eq(says(one({ status: 'in_transit', eta: inMin(0.2) }, NOBIN)), 'Bin arriving', 'a bin about to land');
eq(says(one({ status: 'in_transit' }, NOBIN)), 'Bin on its way', 'a bin with no time');
eq(says(one({ status: 'in_transit', eta: inMin(-10) }, NOBIN)), 'Running late', 'a bin past its time');
eq(says(one({ status: 'in_transit', eta: inMin(5) })), 'Robot on its way', 'a bin stands there: the time could be read as the wrong bin\'s');
eq(says(one({ status: 'staged', release_sent: true })), 'Released', 'released here, still parked');
eq(says(line({ entry: { orders: pair({ status: 'staged', release_sent: true }, { status: 'staged', release_sent: true }) } })), 'Released', 'a pair released, neither gone yet');
eq(says(line({ bin: false, entry: { orders: pair({ status: 'staged', release_sent: true }, { status: 'in_transit', eta: inMin(3) }) } })), 'Released',
    'one released and still here, the other on the move: Released, until the first one leaves');
eq(says(line({ entry: { orders: pair({ status: 'staged', release_sent: true }, { status: 'staged' }) } })), 'Released', 'one released, the other parked: not "1 coming"');
eq(says(line({ entry: Object.assign({ orders: pair({ status: 'staged', release_sent: true }, { status: 'staged', release_sent: true }) }, REFUSED, bothHeld) })), 'Released',
    'before an empty loader and the holds');
// Released here, and it waits to go (release_waits): nobody's move, and the server's
// line says when it was pressed and what it waits on.
const HELD = 'RELEASE at 14:02 held: waiting for the bin on SPOT-1 to be lifted';
const kept = (orders, extra) => line({ entry: Object.assign({ orders: orders, release_press: { text: HELD } }, extra) });
eq(says(kept([{ id: 1, status: 'staged', release_waits: true }], { releases_as_pair: false })), 'Released + ' + HELD, 'one robot released, its release held');
eq(says(kept(pair({ status: 'staged', release_waits: true }, { status: 'staged', release_waits: true }))), 'Released + ' + HELD, 'a pair released, held');
eq(says(kept(pair({ status: 'staged', release_waits: true }, { status: 'staged' }), { swap_ready: true })), 'act: Tap to release + ' + HELD,
    'one of a pair released and the other not: the other is still the operator\'s to release');
eq(says(kept(pair({ status: 'staged', release_waits: true }, { status: 'staged', release_waits: true }), { curtain_ok: false })), 'act: Clear light curtain + ' + HELD,
    'held at a light curtain: clearing it is the operator\'s');
eq(says(kept([{ id: 1, status: 'staged', release_waits: true }], { releases_as_pair: false, curtain_ok: false })), 'act: Clear light curtain + ' + HELD, 'and for one robot');
eq(says(one({ status: 'staged', release_sent: true, sent_home: true })), 'Robot going home', 'sent home by the changeover');
eq(says(one({ status: 'dispatched', cancel_sent: true })), 'Cancel sent', 'called off, not yet ended');
eq(says(one({ status: 'dispatched', cancel_sent: true, cancel_refused: 'no' })), 'Not cancelled', 'a cancel Core refused');
eq(says(line({ entry: { orders: pair({ status: 'staged' }, { status: 'in_transit' }) } })), '1 robot here, 1 coming', 'one of a pair parked');
eq(says(line({ entry: { orders: pair({ status: 'staged' }, { status: 'queued' }) } })), '1 robot here, 1 in queue', 'and the other with no robot yet');
eq(says(line({ entry: { orders: pair({ status: 'staged' }, { status: 'submitted', awaits_core: true }) } })), '1 robot here, 1 in queue', 'or not even taken by Core');
eq(says(line({ bin: false, entry: { orders: pair({ status: 'dispatched' }, { status: 'in_transit', eta: inMin(4) }) } })), 'Bin in 4 min', 'two on the move: the one here soonest');
eq(says(line({ entry: Object.assign({ orders: pair({ status: 'dispatched' }, { status: 'queued' }) }, bothHeld) })), 'Robot coming', 'a robot on the move goes before the holds');
eq(says(one({ status: 'in_transit', departed: true })), '', 'a robot leaving with the old bin is not this line\'s wait');
eq(says(one({ status: 'in_transit', elsewhere: true })), '', 'nor is the spot\'s own refill');

// ── 4 Amber: no parts at the loader ──────────────────────────────────────
eq(says(line({ entry: Object.assign({ orders: [{ id: 1, status: 'queued' }] }, REFUSED, bothHeld) })), '*No parts at loader', 'before the queue and the holds');
eq(says(line({ entry: { supply_refused_for_me: { answered: false } } })), '', 'not while Core has not taken the call');

// ── 5 A request Core has not answered, an order in its queue ─────────────
eq(says(line({ entry: { core_wait: { can_cancel: true }, orders: pair({ status: 'submitted', awaits_core: true }, { status: 'submitted', awaits_core: true }) } })),
    'Request sent', 'a request Core has not answered');
eq(says(line({ entry: { orders: [{ id: 1, status: 'queued' }] } })), 'In queue', 'an order in Core\'s queue');
eq(says(line({ entry: { orders: [{ id: 1, status: 'acknowledged' }] } })), 'In queue', 'an order the fleet took, with no robot yet');
eq(says(line({ entry: Object.assign({ orders: [{ id: 1, status: 'queued' }] }, bothHeld) })), 'In queue', 'before the holds');

// ── 6 Blue: run out, and nothing will bring a bin by itself ──────────────
const NO_AR = { auto_reorder: false };
eq(says(line({ left: 0, claim: NO_AR })), 'act: Tap to request', 'a consume line at nothing');
eq(says(line({ bin: false, left: 0, claim: NO_AR })), 'act: Tap to request', 'and with no bin on it');
eq(says(line({ left: 0 })), '', 'not while auto-reorder will ask');
eq(says(line({ left: 0, entry: { auto_reorder_chip: 'paused', auto_reorder_note: 'Until 13:52.' } })), '*Auto-reorder paused', 'nor while its pause ends by itself');
eq(says(line({ left: 0, entry: { auto_reorder_chip: 'off', auto_reorder_note: 'Stopped by Pat.' } })), 'act: Tap to request', 'an auto-reorder someone stopped asks for nothing');
eq(says(line({ left: 0, entry: { auto_reorder_chip: '', auto_reorder_note: 'Switched off for the line.' } })), 'act: Tap to request', 'nor one the line\'s switch holds');
eq(says(line({ left: 5, claim: NO_AR })), '', 'a line with parts left has nothing to do now');
eq(says(line({ left: 0, claim: { role: 'produce', auto_reorder: false } })), '', 'a produce line at 0 has a fresh bin');
eq(says(line({ bin: false, left: 0, claim: { role: 'produce', auto_reorder: false } })), 'act: Tap to request', 'a produce line with no bin');
eq(says(line({ bin: false, left: 0, claim: { role: 'produce', auto_reorder: false, payload_code: '' } })), '', 'with nothing a REQUEST could ask for, dark');
eq(says(line({ claim: null })), '', 'a position nobody runs stays dark');
eq(says(line({ left: 0, claim: NO_AR, entry: { changeover_task: { state: 'staging_requested' } } })), 'Changeover', 'a changeover\'s positions are its own to fill');

// ── 7 Amber: the two keepers, together or alone ──────────────────────────
eq(says(line({ entry: bothHeld })), '*Auto-reorder off + *Keep-staged off', 'both held: said together');
eq(says(line({ entry: { auto_reorder_chip: 'paused', auto_reorder_note: 'x' } })), '*Auto-reorder paused', 'one held');
eq(says(line({ entry: { auto_reorder_chip: 'off', auto_reorder_note: 'x', keep_staged_chip: 'waiting', keep_staged_note: 'y' } })), '*Auto-reorder off',
    'a keeper that only waits is not off');

// ── 8 Only good to know ──────────────────────────────────────────────────
eq(says(line({ entry: { count_waits: 'x', containment_flagged: true } })), 'Parts logged', 'parts counted with no bin landed');
eq(says(line({ entry: { containment_flagged: true, changeover_task: { state: 'x' } } })), 'Goes to quality hold', 'a part that goes to quality hold');
eq(says(line({ entry: { changeover_task: { state: 'x' }, changeover_done: true } })), 'Changeover done', 'a changeover\'s position that is done');
eq(says(line({ entry: { keep_staged_chip: 'waiting', keep_staged_note: 'y' } })), 'Keep-staged waiting', 'keep-staged waiting for something of its own');

// ── A loader window: what stands there, and the next move ────────────────
function win(role, bin, o) {
    o = o || {};
    return Object.assign({ node: NODE, loader: { role: role, layout: o.home ? 'dedicated_positions' : 'shared', parts: [{ code: 'PART-A' }],
        takes_bare: !!o.takesBare, pulled_directly: !!o.pulled }, orders: o.orders || [], bin_state: bin,
        runtime: { remaining_uop_cached: o.left || 0 } }, o.entry);
}
const both = e => view(e).count + ' / ' + says(e);
const NONE = { occupied: false }, EMPTY = { occupied: true, payload_code: '', bin_label: 'BIN-2' };
const FULL = { occupied: true, payload_code: 'PART-A', stocked: true, bin_label: 'BIN-1' };
eq(both(win('produce', NONE)), 'NO BIN / ', 'a loader with nothing to do is dark');
eq(both(win('produce', null)), 'COULD NOT LOOK / ', 'no bin read at all is not NO BIN');
eq(both(win('produce', null, { left: 4 })), 'LOADED / ', 'counted parts, no bin read');
eq(both(win('produce', EMPTY)), 'EMPTY / act: Tap to load', 'an empty waiting to be loaded');
eq(both(win('produce', NONE, { orders: [{ id: 1, status: 'delivered', delivery_node: 'LINE-1' }] })), 'NO BIN / act: Tap to load', 'an empty that landed, its bin not read yet');
eq(both(win('produce', FULL, { left: 20 })), 'PART-A / ', 'a loaded bin waits for its robot');
eq(both(win('produce', { occupied: true, payload_code: 'PART-A', stocked: false })), 'PART-A / act: Tap to clear', 'a labelled bin with nothing in it: LOAD is refused until it is cleared');
eq(both(win('produce', NONE, { orders: [{ id: 1, status: 'in_transit', delivery_node: 'LINE-1', eta: inMin(4) }, { id: 2, status: 'queued', delivery_node: 'LINE-1' }] })),
    'NO BIN / Bin in 4 min', 'an empty on its way, another behind it');
eq(both(win('produce', NONE, { orders: [{ id: 2, status: 'submitted', awaits_core: true, delivery_node: 'LINE-1' }] })), 'NO BIN / Request sent', 'a call Core has not answered');
eq(both(win('produce', NONE, { orders: [{ id: 2, status: 'in_transit', source_node: 'LINE-1', delivery_node: 'MARKET' }] })), 'NO BIN / ', 'a bin already gone is none of the window\'s');
eq(both(win('consume', NONE)), 'NO BIN / ', 'an unloader with nothing to do');
eq(both(win('consume', FULL, { orders: [{ id: 1, status: 'in_transit', delivery_node: 'LINE-1' }] })), 'PART-A / act: Tap to clear', 'a full to clear, the next one on its way or not');
eq(view(win('consume', FULL)).part, 'BIN-1', 'and which bin it is');
eq(both(win('consume', { occupied: true, payload_code: 'PART-A', held_since: 'x' })), 'PART-A / Partial held', 'a partial held for later');
eq(both(win('consume', EMPTY)), 'EMPTY / act: Tap to push empty', 'an empty to send off');
eq(both(win('consume', EMPTY, { pulled: true })), 'EMPTY / Waits for the line', 'an empty a line pulls for itself');
eq(both(win('consume', EMPTY, { entry: { assignment: { none_short: true } } })), 'EMPTY / No group is short', 'an empty no group needs');
eq(both(win('consume', { occupied: true, bare: true, payload_code: '' })), 'EMPTY / act: Tap to send on', 'a bare bin at stage 1');
eq(both(win('consume', { occupied: true, bare: true, payload_code: '' }, { takesBare: true })), 'EMPTY / act: Tap to load', 'and at stage 2');
// ── The last press there, waiting for Core or refused ────────────────────
{
    const asked = { request_press: { text: 'REQUEST EMPTY sent, waiting for Core since 10:42' } };
    const waits = { press: { text: 'LOAD sent, waiting for Core since 10:42' } };
    const refused = { press: { text: 'LOAD refused: the bin changed', refused: true } };
    const faulted = { orders: [{ id: 1, status: 'faulted', fault_line: 'Fault', delivery_node: 'LINE-1' }] };
    eq(both(win('produce', FULL, { entry: waits })), 'PART-A / LOAD sent, waiting for Core since 10:42',
        'a LOAD out: the bin is drawn loaded, and there is nothing to do here until Core answers');
    eq(both(win('produce', EMPTY, { entry: { press: { text: 'CLEAR sent, waiting for Core since 10:42' } } })),
        'EMPTY / CLEAR sent, waiting for Core since 10:42', 'a CLEAR out: not Tap to load');
    eq(both(win('produce', EMPTY, { entry: refused })), 'EMPTY / act: Tap to load + *LOAD refused: the bin changed',
        'a refused press: Core\'s words, and the move is the person\'s again');
    eq(both(win('produce', EMPTY, { entry: asked })), 'EMPTY / act: Tap to load + REQUEST EMPTY sent, waiting for Core since 10:42',
        'a request out: the bin here can still be loaded');
    eq(both(win('produce', NONE, Object.assign({ entry: waits }, faulted))), 'NO BIN / stop: Robot fault + LOAD sent, waiting for Core since 10:42',
        'a faulted robot stays red over a press out');
    eq(says(line({ entry: refused })), '*LOAD refused: the bin changed', 'and on a line\'s tile');
    eq(says(line({ entry: waits })), 'LOAD sent, waiting for Core since 10:42', 'a press out at a line');
    eq(says(line({ entry: Object.assign({ swap_ready: true }, waits) })), 'act: Tap to release + LOAD sent, waiting for Core since 10:42',
        'a press out at a line whose robots wait for RELEASE: the RELEASE is still the person\'s');
    // A RELEASE, a line's request and a changeover's START are no press on the
    // bin that stands there: the tile's own status stands beside them.
    const held = { release_press: { text: 'RELEASE held: waiting for Core' } };
    eq(says(line({ entry: Object.assign({ swap_ready: true }, held) })), 'act: Tap to release + RELEASE held: waiting for Core', 'a RELEASE that waits');
    eq(says(line({ entry: { release_press: { text: 'RELEASE refused: no', refused: true }, request_press: { text: 'Request refused: no', refused: true },
        start_refused: 'cannot start changeover' } })), '*RELEASE refused: no + *Request refused: no + *Changeover not started',
        'a RELEASE, a request and a START that Core refused');
}
{
    // A home whose clear runs with its empty still on it, and with it lifted.
    const orders = [{ status: 'reshuffling', order_type: 'move', source_node: 'LINE-1', delivery_node: 'LINE-1', payload_code: 'PART-A' }];
    eq(both(win('produce', EMPTY, { home: true, orders: orders })), 'CLEARING / ', 'a home whose clear runs with its empty on it: CLEARING');
    eq(view(win('produce', NONE, { home: true, orders: orders })).count, 'NO BIN', 'the empty lifted: NO BIN');
}

// ── What it says stays inside it (operator-render.js fitTiles) ──
{
    // A drawn grid as fitTiles reads it: how high a tile's middle is and needs to
    // be, and how wide a word is and needs to be.
    const fit = require('./lend-count.js').fnSource(require('fs').readFileSync(
        require('path').join(__dirname, '..', '..', '..', 'static', 'operator-station', 'operator-render.js'), 'utf8'), 'fitTiles');
    const drawn = (needs, wide) => {
        const cls = new Set(['os-grid--short']), props = {};
        const word = { clientWidth: 100, scrollWidth: wide, style: { setProperty: (k, v) => { props[k] = v; } } };
        const grid = { classList: { add: c => cls.add(c), remove: c => cls.delete(c) },
            querySelectorAll: q => q === '.os-node-middle' ? [{ clientHeight: 60, scrollHeight: 60 }, { clientHeight: 60, scrollHeight: needs }] : [word] };
        require('vm').runInNewContext(fit + '\nfitTiles();', { grid: grid });
        return JSON.stringify([cls.has('os-grid--short'), props['--fit'] || '']);
    };
    eq(drawn(60, 100), '[false,""]', 'room for its rows: one under the other');
    eq(drawn(74, 100), '[true,""]', 'too low for its rows: the count and its status side by side, not cut');
    eq(drawn(60, 200), '[false,"0.5"]', 'a name wider than its tile: smaller, not cut');
}

if (failed) { console.error(passed + ' passed, ' + failed + ' FAILED'); process.exit(1); }
console.log('operator tile: ' + passed + ' passed');
