// composer-model.js — the Flow Composer's pure model. No DOM, no fetch, no timers.
//
// Everything the operator does to a flow happens here: reduce(state, action)
// returns a new state, and the derived views (legs, glyphs, dockNotes, cardLines,
// bar, findings) read that state and nothing else. composer-render.js draws what
// these return; it decides nothing.
//
// WHY A PURE MODEL AND NOT A RENDERER WITH STATE IN IT. The reference file
// (REFERENCE-press400-flow-composer-HK-2026-09-03.html) mutates a `state` global
// from inside its click handlers and re-renders. That is fine for a design
// artefact and wrong here for one reason: toCells() is the wire, and the wire is
// what U7's endpoints validate. Keeping the transform pure is what lets
// composer-model.test.js assert the exact FlowCell JSON against bytes generated
// by Go's own domain.Collapse — the round-trip pin that makes a shape change on
// the server fail the JS on the same day.
//
// THE FLOWSPEC IS INJECTED, NOT FETCHED. init() takes it. There is exactly one
// flowspec on this tree — flowspec-data.js beside this file, held to
// flowspec.ExportJSON() by TestStationFlowspecFileMatchesGo — and
// this file reads whichever copy its caller hands it rather than adding a second
// delivery mechanism (the brief forbids a new endpoint, §5).

'use strict';

// ── vocabulary ───────────────────────────────────────────────────────────────
// "Robot 1" / "Robot 2", never the short forms. SPEC §0.7.
const MODES = {
    two_robot_press_index: 'Index Swap',
    two_robot: '2‑Robot Swap',
    single_robot: '1‑Robot Swap',
    sequential: 'Sequential A/B',
};

// NO_PARTNER is the partner pick's choice of none on Sequential A/B, beside
// the partner positions, and what a row with none says: a one-node line (final
// brief 2b). It is no mode and no stored value — paired_core_node is blank —
// so it is said once, here, for every surface that offers or shows it.
const NO_PARTNER = 'No partner (one node)';

// NO_STAGING is the staging pick's choice of none on a 2‑Robot Swap: the robot
// waits under the new cart at its source (brief J J1); on a 1‑Robot Swap, both
// blank, the direct trip (brief M answer 2). No mode and no stored value
// either, and said here once, as NO_PARTNER.
const NO_STAGING = 'No staging';

// AT_SOURCE is a tool change's pick with nothing picked: the new bin waits at
// its source until Tooling done, where the robot waits under it (the owner's
// fifth answers, 2026-11-28, rule 2; engine toolChangeHoldAt). No stored
// value: said here once, as NO_STAGING.
const AT_SOURCE = 'waits at source';

// TOOL_CHANGE_NOTES is what each pick of the Tool change setting does in a
// tool change, in one short phrase (the owner, 19:55: "make sure its obvious
// in the picker what inbound and outbound do"), printed once under the picks
// it is said of, not under each (the owner's eighth answers; the desktop's
// toolChangeHolds and carryOverOut): `hold`, where a marked
// position's new bin waits (inbound staging, or the paired position's pick);
// `out`, where a carried-over bin steps out to (outbound staging, beside the
// carry-over it belongs to); `in`, a hold pick of a swap that reads it only in
// a tool change bringing its style in (STAGING_READ's tool_change: an Index
// Swap's inbound staging and its paired position's pick, a Sequential A/B's
// inbound staging), in the Tool change block of every style of a process a
// tool change is on for, marked or not (holdPicks; the owner's seventh
// answers, A1).
const TOOL_CHANGE_NOTES = {
    hold: 'the new bin waits here until Tooling done; none: at its source',
    out: 'a bin whose part stays steps out here, back after Tooling done',
    in: 'when a tool change brings this style in, its new bin waits here until Tooling done; none: at its source',
};

// stagingPair: a swap whose two stagings are one choice, both set or both
// blank (NO_STAGING): the 1‑Robot Swap (flowspec.Facts.ParksOldBin). flowspec
// marks each Used; the pair is the save's rule (domain.SingleRobotStagingRefusal).
function stagingPair(mode) {
    return mode === 'single_robot';
}

// pairRefusal is that save's refusal of c's stagings, in its words, or null
// (held to them by composer-model.test.js). spot is c's keep-staged node.
function pairRefusal(c, spot) {
    const x = c || {};
    if (!stagingPair(x.mode)) return null;
    const word = MODES[x.mode];
    if (!x.staging && x.parkOld) return { field: 'inbound_staging', message: word + ' requires inbound staging, or neither staging (No staging)' };
    if (x.staging && !x.parkOld) return { field: 'outbound_staging', message: word + ' requires outbound staging, or neither staging (No staging)' };
    if (x.staging) return null;
    if (spot) {
        return { field: 'inbound_staging', message: word + ' requires a staging spot here: this line fetches its cart from ' +
            'its keep-staged spot ' + spot + ', and a kept spot needs a staging node' };
    }
    if (!x.source) {
        return { field: 'inbound_source', message: word + ' requires an inbound source with No staging: one robot takes ' +
            'the old bin out, then fetches the new one from it' };
    }
    return null;
}

// pickNote is the sentence under a pick whose none is a way to run: a 2‑Robot
// Swap's staging, a 1‑Robot Swap's two stagings and a Sequential A/B's
// partner, for the pick the cell holds (c.staging, c.parkOld, c.paired), ''
// for any other mode or field. One function feeds the Styles table's picker
// and the Setup tab's First style, so the two say it the same way, and it
// changes as the pick changes. sourceIs is what the source is when Core's node
// list says no robot can wait there ('a lane'): No staging from there is the
// save's refusal, said here too. A group is a place to wait (brief M answer
// 1a): Core sends the wait to the member its pickup resolves. A 1‑Robot
// Swap's two share one line: No staging's direct trip and the save's warning
// (as NO_PARTNER's), or the save's refusal on a blank (pairRefusal).
function pickNote(c, key, sourceIs) {
    const x = c || {};
    if ((key === 'staging' || key === 'parkOld') && stagingPair(x.mode)) {
        const r = pairRefusal(x, '');
        if (r && (r.field === 'inbound_source' || !x[key])) return r.message;
        return x.staging || x.parkOld ? '' : NO_STAGING + ': one robot takes the old bin out first, then brings the new ' +
            'one from ' + x.source + ', so the line stands empty longer.';
    }
    if (key === 'staging' && x.mode === 'two_robot') {
        if (!x.staging && sourceIs) {
            return NO_STAGING + ' waits at the source, which must be one spot or a group, and ' + x.source + ' is ' + sourceIs +
                ': pick a staging spot.';
        }
        return x.staging ? 'Staging ' + x.staging + ': the new bin is carried to ' + x.staging + ' and waits there.'
            : NO_STAGING + ': the robot waits under the new bin at ' + (x.source || 'its source') +
            '. At RELEASE one robot takes the old bin away and the other brings the new one.';
    }
    if (key === 'paired' && x.mode === 'sequential') {
        return x.paired ? 'Partner ' + x.paired + ': the line runs from one position while the other is swapped.'
            : NO_PARTNER + ': the line stands empty from each lift until the next bin is set down.';
    }
    return '';
}

// pickNone is what a pick with nothing picked is called where its none is a
// way to run, '' where it is not (a gap, drawn as a dash, or the save's
// refusal): a Sequential A/B's partner NO_PARTNER, a 2‑Robot Swap's staging
// and a 1‑Robot Swap's two NO_STAGING, a hold pick AT_SOURCE (pickNote says
// what each does). One function, so the Styles table, its picker and First
// style call a none by one name.
function pickNone(c, key) {
    const x = c || {};
    if (holdPick(x.mode, key)) return AT_SOURCE;
    if (key === 'paired') return x.mode === 'sequential' ? NO_PARTNER : '';
    if (key === 'staging' && x.mode === 'two_robot') return NO_STAGING;
    return (key === 'staging' || key === 'parkOld') && stagingPair(x.mode) ? NO_STAGING : '';
}

// SHAPE_FIELDS — what a flow's SHAPE is made of (U10).
//
// NO WORDS HERE AT ALL, which is the point. This names the FIELDS; what each
// one is CALLED comes from the generated flowspec block (fieldWord below),
// which is domain/flowspec's fieldLabels — the same table a server refusal
// words itself from.
//
// Owner ruling F3 (2026-09-12) said a field is called what the claim calls it,
// because D1's headings were invented: `old bins to` for
// `outbound_destination`, `new bins from` for `inbound_source`. The first fix
// wrote better words HERE, which left three tables — this one, Go's
// shapeFields and flowspec's — and "paired position" on one screen was "Paired
// Core Node" in the refusal about it. One table, read by all three.
//
// THE PART IS NOT IN IT, and neither is Advanced. A preset is a shape, never a
// part (SYNTH R-L1), and a reorder point is a policy on a position rather than
// a shape — a preset carrying one would apply a policy along with a shape
// without saying so.
//
// domain.shapeFields names the same fields in the same order and is
// held to this list by TestShapeFieldsMatchTheModel. The server words a
// drifted member's field list and this file words an apply's diff; both look
// the word up, so neither can spell it differently.
const SHAPE_FIELDS = [
    { field: 'swap_mode', of: c => c.mode || '' },
    { field: 'role', of: c => c.role || '' },
    { field: 'paired_core_node', of: c => c.paired || '' },
    { field: 'inbound_staging', of: c => c.staging || '' },
    { field: 'outbound_staging', of: c => c.parkOld || '' },
    { field: 'inbound_source', of: c => c.source || '' },
    { field: 'outbound_destination', of: c => c.dest || '' },
    { field: 'partial_destination', of: c => c.partialDest || '' },
    { field: 'changeover_evac_nodes', of: c => (c.evacNodes || []).join(',') },
    { field: 'changeover_paired_staging', of: c => c.pairedStaging || '' },
    { field: 'key_route', of: c => (c.keyRoute || []).join(' › ') },
];

// fieldWord is what a field is CALLED on screen, from the generated flowspec
// block — the same table domain/flowspec.Label reads, so the word in a preset
// diff, the word on a position panel row and the word in a server refusal are
// one word.
//
// The field's own name is the fallback, which is what a surface should show if
// the block is ever missing a label: `outbound_destination` is ugly and
// correct, and correct is the requirement.
function fieldWord(state, field) {
    const labels = (state && state.flowspec && state.flowspec.labels) || {};
    return labels[field] || field;
}

// CARDLINE — the two 12 px lines on a position card, ported from the reference.
//
// NO BIN WORD (owner ruling R2, 2026-09-12). The index line read `Robot 1
// brings <bin word> to PLN_05`, resolved from the style's payload; it
// says `Robot 1 supplies PLN_05`. The verb is what the operator needs — which
// robot does the far trip — and the thing it carries is drawn on the card
// below it, named by its part.
// A ONE-ROBOT CARD SAYS WHAT THE ROBOT DOES (owner's pick, 2026-10-05).
// single_robot named its two parking spots on the card, `Inbound PLN_02 ·
// Outbound PLN_05`, while the picture drew no slot for either. The module
// picture draws each spot as a slot under the card, named once there, so the
// card carries the two moves — `Robot 1 moves in · Robot 1 clears old` — a
// line for each spot the flow has set; with neither, the direct trip.
//
// ONLY THE FIELDS THE MODE HAS, which is the correction this went through.
// The first pass appended the outbound staging to two_robot and to
// two_robot_press_index as well, and ROW_FIELDS above says plainly that
// neither has it: a press index has `paired_core_node` and nothing else, and
// two_robot has `inbound_staging` alone. Printing `outbound_staging` there
// would have named a place off a stale column that the choreography never
// reads — telling an operator a bin goes somewhere it does not.
//
// TWO LINES IS THE CEILING, and it is a hard one: the lines sit at y=43 and
// y=57 and the part chip is a rect from y=64, so a third would be drawn
// through it. Each ' · ' is a line break, which is why a mode gets two
// segments and never three. At 12 px in a 188 px card that is about 27
// characters a line.
//
// THE PRESS INDEX NAMES THE ROBOT THE SWAP WILL SEND (2026-11-05). It said
// `Robot 1 supplies` whatever the refill setting said, so a press set to
// Robot 2 read Robot 1 on every card, and a style minted Robot 1 by mistake
// looked no different from one set that way on purpose. `a` is the cell's
// Advanced as stored or drafted (cellAdvanced); absent reads as Robot 1, the
// minted default.
const CARDLINE = {
    // THE REFILL GOES TO THE BACK, as the builders set it down
    // (swap.pressIndex).
    two_robot_press_index: (c, a) => {
        const back = c.paired || '?';
        const r = refillRobotOf(a);
        if (r === 1) return 'Robot 1 supplies ' + back + ' · Robot 2 indexes';
        return 'Robot 2 indexes · Robot ' + r + ' supplies ' + back;
    },
    // No staging: Robot 1 waits under the new cart at the source (NO_STAGING).
    two_robot: c => (c.staging ? 'Robot 1 stages at ' + c.staging : 'Robot 1 waits at ' + (c.source || '?')) +
        ' · Robot 2 pulls old',
    single_robot: c => ((c.staging || c.parkOld)
        ? [c.staging && 'Robot 1 moves in', c.parkOld && 'Robot 1 clears old'].filter(Boolean).join(' · ')
        : 'Robot 1 pulls old · then brings new'),
    // TWO ORDERS, ONE AFTER THE OTHER (sequential_backfill.go): Order A takes
    // the old bin out, and Order B, made at A's release, brings the new one,
    // each the robot Core sends; the work list names them Robot 1 and Robot 2.
    sequential: c => 'Robot 1 pulls old · Robot 2 brings new' + (c.paired ? ' · with ' + c.paired : ''),
};

// The four short texts of SPEC S8, keyed by the claim field the server names.
// The short pill a card carries when a field is missing. F3 reaches these
// too: `nowhere to send old bin` was a sentence about `outbound_destination`
// that never said which field it meant, and a pill an operator cannot map to a
// control is a pill they cannot act on.
const FINDING_SHORT = {
    swap_mode: 'how does it swap?',
    payload_code: 'which part?',
    inbound_staging: 'no inbound staging',
    outbound_destination: 'no outbound destination',
    unplaced_part: 'needs a position',
    preset_position_missing: 'shape needs a position this cell lacks',
    shared_staging: 'staging shared by several positions',
};

// ROW_COLUMNS — the two mode-dependent columns the desktop's positions table
// draws, and the fields each one owns. ONE ROW OF FLOWSPEC DECIDES BOTH.
//
// The table used to have a single `Partner` column that took whichever field
// the mode happened to have: `Paired` on a press index, `Staged at` on a
// two-robot swap, `A/B` on a sequential, and a dash on single_robot. That
// conflated two different questions — which position this one is PAIRED with,
// and where a bin is PARKED — and it left five fields with no editor at all,
// because a column that can only hold one thing can only show one. The owner's
// words: "other complex orders have staging spots too."
//
// So: Partner is the paired positions, Staging is the parking spots, and each
// chip is drawn exactly when the flowspec row for this (role, mode) says the
// field is Used or Required — absent when it is Forbidden or Unused. That is
// the same table the HMI's S5 mode-dependent row reads through ROW_FIELDS, so
// the two surfaces cannot disagree about what a mode has.
const ROW_COLUMNS = {
    // NO PER-MODE WORD FOR A FIELD THAT HAS A NAME (owner ruling F3). A
    // sequential's paired position read `A/B` and a press index's read
    // `Paired`, which is two names for `paired_core_node` — and `A/B` is the
    // choreography's name, which the Swaps chip beside it already carries.
    partner: [
        { key: 'paired', field: 'paired_core_node', label: {} },
    ],
    // AN INDEX SWAP'S PAIRED POSITION'S PICK IS A STAGING TOO: where its new
    // bin waits in a tool change bringing the style in, a hold pick beside the
    // own node's inbound staging (the owner's sixth answers, item 1). flowspec
    // forbids it on every swap with no second position, so only an Index Swap
    // row draws it.
    staging: [
        { key: 'staging', field: 'inbound_staging', label: {} },
        { key: 'parkOld', field: 'outbound_staging', label: {} },
        { key: 'pairedStaging', field: 'changeover_paired_staging', label: {} },
    ],
};

// THE CHIP'S WORD IS THE CLAIM'S FIELD NAME (owner ruling F3, 2026-09-12).
// `Stage new at` / `Park old at` were `inbound_staging` / `outbound_staging`
// under invented names. Inside the Staging cell the
// column heading already says Staging, so the chips carry the direction alone
// — `Inbound PLN_02 · Outbound —`.
// The composer's cell fields, and the FlowCell key each one writes. Anything
// not in this map is carried through by Expand from the prior claim and is not
// the composer's to show (brief R1b).
const CELL_TO_FIELD = {
    part: 'payload_code',
    paired: 'paired_core_node',
    staging: 'inbound_staging',
    parkOld: 'outbound_staging',
    source: 'inbound_source',
    dest: 'outbound_destination',
    partialDest: 'partial_destination',
    evacNodes: 'changeover_evac_nodes',
    // Where the paired position's new bin waits in a tool change (the Tool
    // change setting's pick, owner's fifth answers rule 2); blank, its source.
    pairedStaging: 'changeover_paired_staging',
    keyRoute: 'key_route',
};

// ADVANCED — the columns the picture has no line for (U9b, spec §2 D2).
//
// THE KEYS ARE THE WIRE'S KEYS, not a camelCase spelling of them. A cell field
// above has two names because the model had one before the wire did; this
// block is new on both sides at once, so giving it one name means the object
// the modal edits IS the object toCells sends and the view's per-position
// block reads back — no map to get wrong in either direction.
//
// The values here are the INSERT defaults, and "is anything set" is measured
// against them by advancedSet below.
const ADVANCED_DEFAULTS = {
    allowed_payload_codes: [],
    reorder_point: 0,
    auto_reorder: false,
    lineside_soft_threshold: 0,
    auto_push: false,
    keep_staged_node: '',
    changeover_carryover_disposition: 'replace',
    refill_by: 'clearing_robot',
    auto_confirm: false,
    // The light-curtain style tie: whether THIS style's full-bin releases at
    // this node wait for the node's curtain tag. The claim is the
    // (style, node) pair and the rule is THE BIN DICTATES - the departing
    // bin's own claim decides, so a part whose exit must not stop the
    // conveyor leaves this off and its releases cross a curtained node
    // without asking it. Default false = no requirement.
    curtain_required: false,
    // The pack cap on a produce position: a tick past the pack is held for
    // the next bin of the part instead of counted onto this one. Default
    // false = the count is uncapped. Without this key advancedFor drops a
    // stored true and an Apply writes the cap off.
    strict_pack: false,
    // A strict position's miscount tolerance, a percent of the pack: a
    // RELEASE this close to the pack books the bin full. Default 0 = no
    // tolerance, the real count ships. Without this key advancedFor drops a
    // stored percentage and an Apply writes it off, the strict_pack hazard.
    pack_tolerance_pct: 0,
    // A strict position's hold limit: the most parts its line's packer,
    // conveyor or accumulator holds off the cart. Past it the pile is thrown
    // away and logged. Default 0 = one pack. Without this key advancedFor
    // drops a stored limit and an Apply writes it off, the strict_pack hazard.
    hold_limit: 0,
    // The loader board's draw order. Zero is "the store's order", not
    // position zero — Expand speaks the column only when this block exists at
    // all, so a save that never opened the sheet leaves it alone.
    sequence: 0,
};

// ── helpers ──────────────────────────────────────────────────────────────────
const clone = v => JSON.parse(JSON.stringify(v));
const blankCell = () => ({
    on: false, mode: null, part: null, source: '', dest: '',
    staging: '', parkOld: '', paired: '',
    keyRoute: [], evacNodes: [], partialDest: '', role: '', pairedStaging: '',
    // null until an engineer opens the Advanced modal and presses Apply. It is
    // the same nil FlowCell.Advanced carries: untouched means Expand's
    // carry-through keeps the stored row's policy, and there is no way to say
    // that with a value.
    advanced: null,
});

function backPositions(state) {
    return state.positions.filter(p => p.kind === 'back')
        .slice().sort((a, b) => (a.sequence || 0) - (b.sequence || 0))
        .map(p => p.core_node_name);
}

// A back position is "taken" when some active cell names it as a partner or a
// park. The first free one in sequence order is what a fresh index position gets.
function freeBackPosition(state, exclude) {
    const taken = new Set();
    for (const n of Object.keys(state.cells)) {
        const c = state.cells[n];
        if (!c.on || n === exclude) continue;
        if (c.paired) taken.add(c.paired);
        if (c.staging) taken.add(c.staging);
        if (c.parkOld) taken.add(c.parkOld);
    }
    return backPositions(state).find(n => !taken.has(n)) || '';
}

// ROLE IS DERIVED (brief R2), and on the desktop it is also ASKED: a recipe
// carries the role the engineer gave each cell (pick-a-part O-3), and the
// positions table's Role chip sets it. Five sources, in order: the prior claim
// on this very node; the process's other styles' claims ON THIS NODE; the
// majority role of THIS style's other claims; the majority of the PROCESS's
// claims; then consume.
//
// THE NODE COMES BEFORE THE MAJORITIES (2026-10-18). A mixed-role cell — a
// weld cell with four consume positions and one produce — has a consume
// majority, so the majority sources said consume about its produce position on
// every new style, forever. What that position does is written on the claims
// other styles keep on it. The majorities stay for a position no style has
// used yet; whether that is right is a guess, not something "the press already
// knows".
//
// Consume survives as the floor for a process with no claims anywhere — a cell
// nobody has ever configured — where there is nothing to read and the server's
// validator answers before anything moves.
function deriveRole(claims, processClaims, node) {
    const own = (claims || []).find(c => c.core_node_name === node);
    if (own && own.role) return { role: own.role, source: 'prior claim' };
    const majority = rows => {
        const tally = {};
        for (const c of rows || []) if (c.role) tally[c.role] = (tally[c.role] || 0) + 1;
        return Object.keys(tally).sort((a, b) => tally[b] - tally[a])[0] || '';
    };
    const here = majority((processClaims || []).filter(c => c.core_node_name === node));
    if (here) return { role: here, source: "the process's other styles on this position" };
    const mine = majority(claims);
    if (mine) return { role: mine, source: 'majority of sibling claims' };
    const theirs = majority(processClaims);
    if (theirs) return { role: theirs, source: "majority of the process's other styles" };
    return { role: 'consume', source: 'default' };
}

// STAGING A MODE FORBIDS DOES NOT USE THE NODE. A claim can carry a staging
// value its mode forbids — the retired simple swap's, which no leg reads.
// The picture's shared/unused marks ask stagingFieldUsed over the claims it is
// handed, which on a setup screen are already stagingShown's (pictureCells),
// the rule the desktop's "used by" menu asks, so they cannot disagree about a
// node. A 2‑Robot Swap's and a Sequential A/B's outbound staging is not
// forbidden (the owner's seventh answers, A2): the carry-over Out and back
// reads it, and stagingShown decides where it shows.
//
// These are flowspec's Forbidden cells for the two staging columns, by mode;
// they are the same for both roles. They are carried here, not read from
// state.flowspec, because the station draws the picture before it loads
// flowspec-data.js (it waits for the first composer open), and the read-only
// panel builds no state at all. operator-flow.surface.test.js holds this
// table to flowspec-data.js for every role and mode.
const STAGING_FORBIDDEN = {
    simple: ['inbound_staging', 'outbound_staging'],
};

function stagingFieldUsed(mode, field) {
    return (STAGING_FORBIDDEN[mode] || []).indexOf(field) < 0;
}

// STAGING_READ is what reads each staging field, by swap: flowspec's
// staging_read (domain/flowspec StagingReads), the one answer every setup
// screen asks before it shows a staging (the owner's fifth answers rule 3,
// with his sixth answers item 1). `swap`: the swap's own pick; `tool_change`:
// read only by a tool change bringing the style in (a hold pick, said with
// TOOL_CHANGE_NOTES.in); `carry_over`: read only by the carry-over Out and
// back (every type's outbound staging but the 1‑Robot Swap's, his seventh
// answers, A2). Absent: nothing reads it. Carried here for the station's
// picture, as STAGING_FORBIDDEN is; composer-model.test.js holds it to
// flowspec-data.js.
const STAGING_READ = {
    single_robot: { inbound_staging: 'swap', outbound_staging: 'swap' },
    two_robot: { inbound_staging: 'swap', outbound_staging: 'carry_over' },
    two_robot_press_index: { inbound_staging: 'tool_change', outbound_staging: 'carry_over', changeover_paired_staging: 'tool_change' },
    sequential: { inbound_staging: 'tool_change', outbound_staging: 'carry_over' },
};

function stagingRead(mode, field) {
    return (STAGING_READ[mode] || {})[field] || '';
}

// holdPick says whether a cell's pick (its key) is a hold pick: read only by a
// tool change bringing its style in (stagingRead's tool_change).
function holdPick(mode, key) {
    return stagingRead(mode, CELL_TO_FIELD[key]) === 'tool_change';
}

// stagingShown says whether a setup screen shows a cell's staging field: the
// one answer the Styles table, First style, the cell picture and the HMI
// composer ask (the owner's seventh answers, A1: "dont show information or
// give them a choice to pick if its not relevant"). Read by the type's own
// swap (staging_read swap: a 1‑Robot Swap's two, a 2‑Robot Swap's inbound):
// always. Any other: never here. A pick only a tool change reads shows in the
// Advanced sheet's Tool change block and nowhere else: the carry-over's
// outbound staging (every type's but the 1‑Robot Swap's) as the "Out and back
// to" pick beside that setting (carryOverPick), a hold pick (an Index Swap's
// and a Sequential A/B's inbound staging, an Index Swap's paired position's
// pick) where a tool change is on (holdPicks). HIDE, NEVER CLEAR: a hidden
// staging stays on the cell, toCells sends it and the save keeps it. A swap
// STAGING_READ has no row for (a loader card, a retired swap) keeps
// stagingFieldUsed's answer. stagingShownFor is the same answer by swap
// type, for a picture drawn from claims rather than model state (shownCell).
function stagingShown(state, node, field) {
    const c = state.cells[node];
    if (!c || !c.mode) return false;
    return stagingShownFor(c.mode, field);
}

function stagingShownFor(mode, field) {
    if (!STAGING_READ[mode]) return stagingFieldUsed(mode, field);
    return stagingRead(mode, field) === 'swap';
}

function steadyRow(state, role, mode) {
    const fs = state.flowspec;
    if (!fs || !fs.steady || !fs.steady[role]) return null;
    return fs.steady[role][mode] || null;
}

// Clear every composer-authored field the flowspec marks forbidden for this
// (role, mode). Called on every mode change so a value from the old
// choreography cannot survive into one that refuses it.
function clearForbidden(state, cell) {
    const row = steadyRow(state, cell.role, cell.mode);
    if (!row) return cell;
    for (const key of Object.keys(CELL_TO_FIELD)) {
        const field = CELL_TO_FIELD[key];
        if (row[field] !== 'forbidden') continue;
        cell[key] = Array.isArray(cell[key]) ? [] : (key === 'part' ? null : '');
    }
    if (cell.advanced) clearForbiddenAdvanced(state, cell, cell.advanced);
    return cell;
}

// The same rule over the Advanced block, and only for Forbidden.
//
// UNUSED IS NOT CLEARED, deliberately. flowspec draws the line for us:
// Forbidden is a value the validator refuses, so a mode change that leaves one
// behind is a 422 the operator did not ask for; Unused is a value this
// choreography does not read, and clearing a column at save because a screen
// stopped drawing it is a data change made by a UI decision (flowspec.go's own
// words about reuse_compatible_bins). The modal hides both; only one is wiped.
function clearForbiddenAdvanced(state, cell, adv) {
    const row = steadyRow(state, cell.role, cell.mode);
    if (!row) return adv;
    for (const key of Object.keys(ADVANCED_DEFAULTS)) {
        if (row[key] !== 'forbidden') continue;
        adv[key] = clone(ADVANCED_DEFAULTS[key]);
    }
    return adv;
}

// advancedFor is what the modal opens on for a position: the draft's opinion
// if Apply has been pressed, else the stored claim's columns, else the INSERT
// defaults for a position being added. Always a fresh object — the modal edits
// a copy and hands it back through setAdvanced.
function advancedFor(state, node) {
    const cell = state.cells[node];
    const src = (cell && cell.advanced) || state.priorAdvanced[node] || null;
    const out = clone(ADVANCED_DEFAULTS);
    // KEY BY KEY, SKIPPING null — not Object.assign. Go marshals an empty
    // []string as null (cloneStrings reads empty as nil, and the field has no
    // omitempty because the modal is allowed to clear the list), so a straight
    // merge replaces the default [] with null and the first .map on it throws.
    // Absent and null both mean "the default", which is what a caller wants to
    // read either way.
    for (const key of Object.keys(out)) {
        if (src && src[key] !== null && src[key] !== undefined) out[key] = clone(src[key]);
    }
    return out;
}

// advancedShows says whether the modal draws a field at all, from flowspec.
// A field this choreography forbids or does not read is not a control the
// engineer should be given — the old claim editor's claimFieldVisibility said
// the same thing with a hand-written list.
function advancedShows(state, node, key) {
    const cell = state.cells[node];
    if (!cell) return false;
    const row = steadyRow(state, cell.role, cell.mode);
    if (!row) return true;
    const need = row[key];
    return need !== 'forbidden' && need !== 'unused';
}

// advancedSet is which drawn fields carry a value — the row's "N set" badge
// and each section's count.
//
// THE RULE IS domain.ClaimHas's, field for field: a non-empty string, a true
// flag, a non-zero number, a non-empty list, and the carry-over disposition's
// exception that blank-or-replace is the absence of an opinion. A second
// spelling of "has a value" would put an indigo count on a row the server
// reads as untouched.
function advancedSet(state, node, adv) {
    const a = adv || advancedFor(state, node);
    const out = [];
    for (const key of Object.keys(ADVANCED_DEFAULTS)) {
        if (!advancedShows(state, node, key)) continue;
        const v = a[key];
        if (key === 'changeover_carryover_disposition') {
            if (v && v !== 'replace') out.push(key);
            continue;
        }
        // Robot 1 is the default, as blank-or-replace is above.
        if (key === 'refill_by') {
            if (v && v !== 'clearing_robot') out.push(key);
            continue;
        }
        if (Array.isArray(v) ? v.length > 0 : Boolean(v)) out.push(key);
    }
    return out;
}

// rowColumns is what the Partner and Staging cells hold for one position:
// one entry per chip, in the order they are drawn, with the cell field it
// writes, the word in front of it and whether a blank one is a finding.
//
// An empty list means the column draws a plain dash — and a dash is not a
// control (there is no field behind it to write, and writing one anyway is how
// a save came back refused for a value nobody chose).
// A pair's staging is required once the other is set (pairRefusal).
function rowColumns(state, node, column) {
    const cell = state.cells[node];
    const out = [];
    if (!cell || !cell.mode) return out;
    const row = steadyRow(state, cell.role, cell.mode);
    const other = { staging: 'parkOld', parkOld: 'staging' };
    for (const spec of ROW_COLUMNS[column] || []) {
        const need = row ? row[spec.field] : 'used';
        if (need === 'forbidden' || need === 'unused') continue;
        // THE STAGING COLUMN DRAWS WHAT THE TYPE'S OWN SWAP READS (the
        // owner's seventh answers, A1): a staging the carry-over alone reads
        // is picked beside it (carryOverPick), one a tool change alone reads
        // in the Tool change block (holdPicks); either value stays stored.
        if (column === 'staging' && STAGING_READ[cell.mode] && stagingRead(cell.mode, spec.field) !== 'swap') continue;
        const value = cell[spec.key] || '';
        out.push({
            key: spec.key,
            field: spec.field,
            label: spec.label[cell.mode] || fieldWord(state, spec.field),
            value: value,
            required: need === 'required' || (column === 'staging' && stagingPair(cell.mode) && !!cell[other[spec.key]]),
        });
    }
    return out;
}

// toolChangePicks is the Tool change setting's picks for a position: for each
// position it marks, where that position's new bin waits until Tooling done
// (kind `hold`): its own node's is its inbound staging (key `staging`), an
// Index Swap's paired position's its changeover_paired_staging (key
// `pairedStaging`, read where flowspec does not forbid it). A blank value is
// AT_SOURCE. This is the pick of the claim on screen; the planner (engine
// toolChangeHoldAt) reads the entering claim's pick first, which markedHolds
// says beside it, per incoming style. Every swap type.
function toolChangePicks(state, node) {
    const c = state.cells[node];
    if (!c || !c.on || !c.mode) return [];
    const paired = worksSecondPosition(state, c);
    const out = [];
    for (const m of c.evacNodes || []) {
        if (m === node) {
            out.push({ position: m, kind: 'hold', key: 'staging', field: 'inbound_staging', value: c.staging || '' });
        } else if (paired && m === c.paired) {
            out.push({ position: m, kind: 'hold', key: 'pairedStaging', field: 'changeover_paired_staging', value: c.pairedStaging || '' });
        }
    }
    return out;
}

// holdPicks is the cell's picks only a tool change reads (stagingRead's
// tool_change: an Index Swap's inbound staging and its paired position's
// pick, a Sequential A/B's inbound staging), where the new bin waits when a
// tool change brings the style in (kind `in`, said with TOOL_CHANGE_NOTES.in;
// blank is AT_SOURCE): drawn in the Advanced sheet's Tool change block and
// nowhere else, and only while a tool change is on (toolChangeOn), on every
// style of the process, marked or not (the owner's seventh answers, A1). A
// position the cell marks is the mark's own pick (toolChangePicks), not
// repeated here.
function holdPicks(state, node) {
    const c = state.cells[node];
    if (!c || !c.on || !c.mode || !toolChangeOn(state)) return [];
    const marked = c.evacNodes || [];
    const out = [];
    const add = (position, key, field) => {
        if (!position || marked.indexOf(position) >= 0 || stagingRead(c.mode, field) !== 'tool_change') return;
        out.push({ position: position, kind: 'in', key: key, field: field, value: c[key] || '' });
    };
    add(node, 'staging', 'inbound_staging');
    if (worksSecondPosition(state, c)) add(c.paired, 'pairedStaging', 'changeover_paired_staging');
    return out;
}

// toolChangeOn is whether a tool change is turned on for the process: some
// style of it marks a position (changeover_evac_nodes), the draft's own cells
// or another style's stored claims (state.processStyles, which the desktop
// hands the model with each style's claims). The orc's reading of the owner's
// "only where a tool change is turned on" (seventh answers, A1).
function toolChangeOn(state) {
    if (activeCells(state).some(([, c]) => (c.evacNodes || []).length > 0)) return true;
    return (state.processStyles || []).some(st => st.id !== state.styleId &&
        (st.claims || []).some(c => (c.changeover_evac_nodes || []).length > 0));
}

// carryOverPick is the outbound staging pick beside a tool change's
// carry-over, on every swap whose outbound staging nothing else reads
// (stagingRead's carry_over: an Index Swap, a 2‑Robot Swap and a Sequential
// A/B, the owner's seventh answers, A2; a carried-over bin steps out there and
// back, domain.ClearanceTreatmentAtNode): drawn while the carry-over is Out
// and back, null otherwise. The 1‑Robot Swap's outbound staging is its own
// pick in the Staging column, which Out and back uses as it stands.
function carryOverPick(state, node, disposition) {
    const c = state.cells[node];
    if (!c || !c.on || disposition !== 'outbound_staging' || stagingRead(c.mode, 'outbound_staging') !== 'carry_over') return null;
    return { kind: 'out', key: 'parkOld', field: 'outbound_staging', value: c.parkOld || '' };
}

// worksSecondPosition is whether the cell's swap works a second position (the
// Index Swap), as the shared table says it: the paired position's tool-change
// hold is a field it takes (flowspec.Facts.SecondPosition holds the same).
function worksSecondPosition(state, c) {
    const row = c && steadyRow(state, c.role, c.mode);
    return !!row && row.changeover_paired_staging !== 'forbidden' && row.changeover_paired_staging !== 'unused';
}

// markedHolds is the marking style's Tool change row (the owner's sixth
// answers, item 1): for each position the cell marks, its own pick
// (toolChangePicks' value, '' its source) and, for every other style of the
// process a tool change may bring in (state.processStyles), where that
// position's new bin waits then: an incoming style's pick comes first. One
// answer with the planner's, computed as engine planToolingChangeover and
// toolChangeHoldAt do it (holdAt) and held to the planned legs on one fixture
// (engine TestToolChangeHolds_TheMarkingRowAnswersAsThePlan writes
// tool-change-holds.golden.json; composer-model.test.js asks this for every
// row). An answer is a staging node, 'source' (the robot waits under the bin
// where it is fetched), 'out_and_back:<node>' (a part that stays steps out
// there and back) or '' (no new bin comes to the position: its part is kept,
// or the incoming style stands elsewhere).
function markedHolds(state, node) {
    const c = state.cells[node];
    if (!c || !c.on || !c.mode) return [];
    const disp = advancedFor(state, node).changeover_carryover_disposition || 'replace';
    const from = { core_node_name: node, role: c.role, swap_mode: c.mode, payload_code: c.part || '',
        paired_core_node: c.paired || '', inbound_staging: c.staging || '', outbound_staging: c.parkOld || '',
        changeover_paired_staging: c.pairedStaging || '' };
    const others = (state.processStyles || []).filter(st => st.id !== state.styleId);
    return toolChangePicks(state, node).map(p => ({
        position: p.position, own: p.value,
        by: others.map(st => ({ style: st.name, at: holdAt(state, from, disp, st.claims || [], p.position) })),
    }));
}

// holdAt is where marked position m of the marking claim `from` waits for
// Tooling done when the style whose claims are `into` comes in (markedHolds),
// in the planner's order.
function holdAt(state, from, disp, into, m) {
    const by = {};
    for (const x of into) by[x.core_node_name] = x;
    const to = by[from.core_node_name] || null;
    const stands = x => !!x && [x.core_node_name, x.paired_core_node].indexOf(m) >= 0;
    // THE CARRY-OVER (domain.ClearanceTreatmentAtNode): a part both styles run
    // at m is kept on it, or walked out to the outbound staging and back.
    if (to && from.payload_code && from.payload_code === to.payload_code && stands(from) && stands(to)) {
        if (disp === 'keep_lineside') return '';
        if (disp === 'outbound_staging' && from.outbound_staging) return 'out_and_back:' + from.outbound_staging;
    }
    // THE OWN NODE'S STAGING (toolChangeStaging): the incoming claim's on the
    // marking claim's node, else the marking claim's; with neither and no
    // incoming claim there, a teardown that holds nothing. A position no
    // incoming claim stands on gets no new bin.
    const staging = (to && to.inbound_staging) || from.inbound_staging;
    if ((!staging && !to) || !into.some(stands)) return '';
    if (m === from.core_node_name) return staging || 'source';
    // toolChangeHoldAt: the spot picked for m by the incoming claim standing on
    // it, the incoming claim on the marking claim's node, then the marking
    // claim (toolChangePick), else its source where the claim holding it names
    // one.
    const pickOf = x => {
        if (!x) return '';
        if (m === x.core_node_name) return x.inbound_staging || '';
        const row = steadyRow(state, x.role, x.swap_mode);
        const second = !!row && row.changeover_paired_staging !== 'forbidden' && row.changeover_paired_staging !== 'unused';
        return second && m === x.paired_core_node ? x.changeover_paired_staging || '' : '';
    };
    const picked = [by[m], to, from].map(pickOf).find(Boolean);
    if (picked) return picked;
    const holder = by[m] || to;
    return holder && holder.inbound_source ? 'source' : staging || 'source';
}

// fieldRequired is flowspec's word for one claim field under this cell's
// (role, mode) — the only thing that decides whether an empty cell on the
// desktop's table is a chip or a dash. The page asks rather than carrying a
// list, for the same reason advancedShows does: a hand-written copy of this
// table is the thing the old claim editor got wrong.
function fieldRequired(state, node, field) {
    const cell = state.cells[node];
    if (!cell || !cell.mode) return false;
    const row = steadyRow(state, cell.role, cell.mode);
    return !!row && row[field] === 'required';
}

// positionChoices is where a position may move: THIS STATION'S OWN LINE
// POSITIONS, the same answer on the desktop and the HMI. A position is this
// station's when it is bound to the moving row's station (the server marks
// each position's station_id on the cell picture) or bound to none (a back or
// staging slot the press shares); a node bound to another station of the
// process — an unloader's windows — is never offered. The HMI's picture holds
// only its own station's positions, so the rule draws the same list there.
//
// Refused, as the flow already uses them: the row's own node, every other
// row, and every pair, staging and park any row names
// (including this row's own — moving onto your own partner is not a move).
function positionChoices(state, node) {
    const cell = state.cells[node];
    if (!cell || !cell.on) return [];
    const stationOf = n => {
        const p = state.positions.find(x => x.core_node_name === n);
        return (p && p.station_id) || 0;
    };
    const station = stationOf(node);
    const used = new Set();
    for (const n of Object.keys(state.cells)) {
        const c = state.cells[n];
        if (!c.on) continue;
        used.add(n);
        for (const k of ['paired', 'staging', 'parkOld']) if (c[k]) used.add(c[k]);
    }
    return state.positions.map(p => p.core_node_name).filter(n => {
        if (used.has(n)) return false;
        const st = stationOf(n);
        return st === 0 || st === station;
    });
}

// ── init ─────────────────────────────────────────────────────────────────────
function init(opts) {
    const positions = (opts.positions || []).slice()
        .sort((a, b) => (a.sequence || 0) - (b.sequence || 0));
    const claims = opts.claims || [];
    const state = {
        styleId: opts.styleId,
        styleName: opts.styleName || '',
        positions: positions,
        routing: opts.routing || [],
        // How many rows of each role the process has and has NOT switched on.
        // The rows themselves are deliberately absent (the view filters them);
        // the count is what lets a role with nothing to offer say which of the
        // two empties it is. See routingNote.
        routingOff: opts.routingOff || {},
        // TWO PART LISTS, AND CONFLATING THEM BLOCKS EVERY CHANGEOVER.
        //
        // `parts` is what THIS STYLE runs — its claimed payloads, plus whatever
        // the operator has added to the flow — and every entry of it that is
        // not on a position raises `unplaced_part`, which turns the bar
        // `blocked`, which disables Start on the HMI and Save on the desktop.
        //
        // `palette` is what the PROCESS may run: the offer list the part picker
        // draws (domain.ComposerData.Palette). It is a dozen or two names on a
        // real cell, and it has nothing to do with whether this flow is ready —
        // a cell with twelve parts in its set and one on a position would
        // otherwise read "11 parts need a position" and refuse to change over.
        parts: (opts.parts || []).slice(),
        palette: (opts.palette || []).slice(),
        // THE PARTS TAKEN OFF IN THIS DRAFT, by removePart. The server reads
        // a part the STORED flow runs and the draft places nowhere as lost
        // (domain.ValidateFlowPartsPlaced), and a part the engineer took off
        // is not lost — so the preview and save requests name these
        // (takenOff) and the server leaves them out. Draft-scoped: never
        // stored, gone with the draft (a discard or a save re-inits), and a
        // part put back on the flow leaves the list.
        takenOff: [],
        // The style's expected CATID, for the part picker's order alone. Not a
        // rule: see partOffers.
        catid: opts.catid || '',
        lastRun: opts.lastRun || null,
        flowspec: opts.flowspec || null,
        // groups is the routing group -> member nodes map the dock strip's third
        // line names. Without it that line is blank; it is never the positions
        // (those are already in the note above it).
        groups: opts.groups || {},
        // The route model the key-route walk asks (viaWaypoints): route(from,
        // to) is the vertex names of the shortest way a robot may drive, or
        // null. The desktop hands in shared/scene-net.js's sceneRoute over its
        // process's ComposerMap (lead decision D9); the station hands in none,
        // so it offers no waypoints. Carried by reference through reduce.
        route: typeof opts.route === 'function' ? opts.route : null,
        // Every claim on the process, across styles — the third role source:
        // processStyles' claims when the caller hands those.
        processClaims: opts.processClaims || [].concat(...(opts.processStyles || []).map(x => x.claims || [])),
        // Every style of the process with its claims ({ id, name, claims }):
        // the styles a tool change from this one may bring in (markedHolds).
        processStyles: opts.processStyles || [],
        cells: {},
        priorClaims: {},
        // What the Advanced modal OPENS on, keyed by position: the stored
        // claim's twelve policy columns, from the view's per-style block. Read
        // only — the draft's copy lives on the cell and starts null.
        priorAdvanced: opts.advanced || {},
        roleSources: {},
        // SHAPE is a recipe being drawn on the desktop (pick-a-part U2): no
        // style, no parts, so "which part runs here?" is not a finding.
        shape: !!opts.shape,
        // The positions the last applied preset named and this cell does not
        // have. See applyPreset and findings.
        presetDropped: [],
        selected: null,
        preview: null,
        previewStale: false,
    };
    for (const p of positions) {
        const node = p.core_node_name;
        const cell = blankCell();
        const d = deriveRole(claims, state.processClaims, node);
        cell.role = d.role;
        state.roleSources[node] = d.source;
        state.cells[node] = cell;
    }
    for (const c of claims) {
        state.priorClaims[c.core_node_name] = c;
        const cell = state.cells[c.core_node_name];
        if (!cell) continue;
        cell.on = true;
        cell.mode = c.swap_mode || null;
        cell.part = c.payload_code || null;
        cell.source = c.inbound_source || '';
        cell.dest = c.outbound_destination || '';
        cell.staging = c.inbound_staging || '';
        cell.parkOld = c.outbound_staging || '';
        cell.paired = c.paired_core_node || '';
        cell.keyRoute = (c.key_route || []).slice();
        cell.evacNodes = (c.changeover_evac_nodes || []).slice();
        cell.pairedStaging = c.changeover_paired_staging || '';
        cell.partialDest = c.partial_destination || '';
        cell.role = c.role || cell.role;
    }
    return state;
}

// ── reduce ───────────────────────────────────────────────────────────────────
function reduce(state, action) {
    const s = clone(state);
    // flowspec and the route model are DATA, not state, and go back by
    // reference: clone() is a JSON round trip, which copies flowspec (the copy
    // is dropped here) and leaves a function out altogether.
    s.flowspec = state.flowspec;
    s.route = state.route;
    const cell = action && action.node ? s.cells[action.node] : null;
    switch (action && action.type) {

        case 'addPosition': {
            if (!cell) break;
            cell.on = true;
            if (!cell.mode && action.mode) cell.mode = action.mode;
            if (!cell.source) cell.source = defaultRouting(s, 'source');
            if (!cell.dest) cell.dest = defaultRouting(s, 'destination');
            // THE PAIR THE STYLE ALREADY HAD WINS. A position put back after a
            // remove returns to the back position it was paired with, not to
            // whichever one happens to be free — the operator undid a mistake,
            // they did not ask to be re-partnered. With none, a free back
            // position is picked only for a swap that needs one (Index Swap,
            // ensurePartner below): a Sequential A/B partner is the engineer's
            // pick, and none is a one-node line (final brief 2b).
            if (!cell.paired) {
                const prior = s.priorClaims[action.node];
                if (prior && prior.paired_core_node) cell.paired = prior.paired_core_node;
            }
            // NOTHING THE SWAP FORBIDS IS KEPT, as a swap change does: a back
            // handed to a 1-Robot Swap row is a partner the save refuses, with no
            // field on First style to clear it (round 11). A position with no
            // swap yet keeps it for the swap that will take one.
            clearForbidden(s, cell);
            ensurePartner(s, action.node);
            s.selected = action.node;
            break;
        }

        case 'removePosition': {
            if (!cell) break;
            // The partner loses its role with the position it served — SPEC §3.
            const partners = [cell.paired, cell.staging, cell.parkOld].filter(Boolean);
            s.cells[action.node] = Object.assign(blankCell(), { role: cell.role });
            for (const p of partners) {
                if (s.cells[p] && !s.cells[p].on) s.cells[p] = Object.assign(blankCell(), { role: s.cells[p].role });
            }
            if (s.selected === action.node) s.selected = null;
            break;
        }

        // A POSITION MOVES WHOLE. The cell at `from` lands at `to` with every
        // field it had — mode, part, routing, partners, staging, park, key
        // route, evacuation, partial home, role — and `from` is left blank.
        // The Advanced block is MATERIALISED on the move: `to` has no stored
        // claim, so the server's carry-through would otherwise reset the
        // reorder point, allowed payloads, evac nodes, keep-staged and strict
        // pack to their defaults without a word. draftFlow diffs the move as
        // remove + add, and SaveFlow upserts before it deletes. Only a target
        // positionChoices offers is taken.
        case 'movePosition': {
            const from = s.cells[action.from];
            if (!from || !from.on || !positionChoices(state, action.from).includes(action.to)) break;
            const moved = clone(from);
            moved.advanced = advancedFor(state, action.from);
            s.cells[action.to] = moved;
            s.cells[action.from] = Object.assign(blankCell(), { role: from.role });
            if (s.selected === action.from) s.selected = action.to;
            break;
        }

        case 'setMode': {
            if (!cell) break;
            cell.mode = action.mode || null;
            clearForbidden(s, cell);
            ensurePartner(s, action.node);
            break;
        }

        case 'setPart': {
            if (!cell) break;
            // ONE POSITION PER PART. A part dragged onto a second position is a
            // move, not a copy: two positions filling the same part is a flow
            // nobody meant and the server would not catch it.
            if (action.payloadCode) {
                for (const n of Object.keys(s.cells)) {
                    if (n !== action.node && s.cells[n].part === action.payloadCode) s.cells[n].part = null;
                }
            }
            cell.part = action.payloadCode || null;
            // Placed again, it is on the flow again: no longer taken off.
            s.takenOff = s.takenOff.filter(p => p !== action.payloadCode);
            break;
        }

        // THE SEAM THE PART PICKER DISPATCHES. It adds the payload to THIS
        // STYLE's parts — the list the strip draws chips for and the list
        // `unplaced_part` reads — and it does NOT touch the palette, which is
        // the process's offer list and is the server's to change.
        //
        // NEVER PRE-PLACED. The part arrives loose, as an amber `· unplaced`
        // chip, and the operator drops it on a position. Choosing one for them
        // would be the composer deciding a flow, and the finding's own detail
        // ("drop each on a position, or take it off this flow") is the
        // instruction that follows.
        case 'addPart': {
            if (action.payloadCode && s.parts.indexOf(action.payloadCode) < 0) {
                s.parts.push(action.payloadCode);
            }
            s.takenOff = s.takenOff.filter(p => p !== action.payloadCode);
            break;
        }

        // The other half of addPart: the part leaves THIS STYLE, and any
        // position carrying it is left without a part — which the position's
        // own finding then asks for. The palette is untouched, as with addPart.
        case 'removePart': {
            if (!action.payloadCode) break;
            s.parts = s.parts.filter(p => p !== action.payloadCode);
            if (s.takenOff.indexOf(action.payloadCode) < 0) s.takenOff.push(action.payloadCode);
            for (const n of Object.keys(s.cells)) {
                if (s.cells[n].part === action.payloadCode) s.cells[n].part = null;
            }
            break;
        }

        // ROLE SET BY HAND. deriveRole only picks the starting value; a
        // position whose press does the other thing has to be told. The
        // choreography is keyed by (role, mode), so anything the new row
        // forbids is cleared — the same clean-up a mode change does. The mode
        // itself is kept: a position with no mode is not drawn as a row, and
        // the row is where the engineer re-picks one if this role lacks it.
        case 'setRole': {
            if (!cell || (action.role !== 'consume' && action.role !== 'produce')) break;
            cell.role = action.role;
            s.roleSources[action.node] = 'set by hand';
            clearForbidden(s, cell);
            ensurePartner(s, action.node);
            break;
        }

        case 'setPartner': if (cell) cell.paired = action.partner || ''; break;
        case 'setStaging': if (cell) cell.staging = action.staging || ''; break;
        case 'setParkOld': if (cell) cell.parkOld = action.staging || ''; break;
        // The Tool change setting's pick for the paired position (rule 2).
        case 'setPairedStaging': if (cell) cell.pairedStaging = action.staging || ''; break;
        case 'setSource': if (cell) cell.source = action.source || ''; break;
        case 'setDest': if (cell) cell.dest = action.dest || ''; break;
        // KEY ROUTE IS AN ORDERED LIST. SEER drives the points in the order
        // given, so LM167 › LM9 and LM9 › LM167 are different routes and the
        // action has to be able to say which. It takes the WHOLE list: a
        // caller adding, removing or reordering a point computes the new route
        // and hands it over, which keeps one action instead of three and keeps
        // the model free of an editing protocol. A bare string is still
        // accepted — the station's S5 picks exactly one waypoint — and an
        // empty string or empty list clears the route.
        case 'setVia':
            if (cell) {
                cell.keyRoute = Array.isArray(action.via) ? action.via.filter(Boolean).slice()
                    : (action.via ? [action.via] : []);
            }
            break;

        case 'setDockSource':
            for (const n of Object.keys(s.cells)) if (s.cells[n].on) s.cells[n].source = action.source || '';
            break;
        case 'setDockDest':
            for (const n of Object.keys(s.cells)) if (s.cells[n].on) s.cells[n].dest = action.dest || '';
            break;

        // A PRESET IS A SHAPE, NEVER A PART (SYNTH R-L1). So an apply replaces
        // the shape and CARRIES THE PART ACROSS: the preset has no opinion
        // about which part sits where, and an apply that dropped the parts
        // would make the strip card destructive on the floor — tap a card to
        // change how the press swaps, and the operator's placements are gone
        // with no undo and nothing said.
        //
        // It read `built[n]` over a blank cell, and a preset's cells are
        // payload-free by construction (the shape is stripped before it is
        // stored, domain/flow_preset_shape.go), so `part` came back null every
        // time.
        //
        // THE ROLE IS THE PRESS'S, NOT THE FLOW'S, and it is assigned LAST so
        // that stays true. It was assigned first and then overwritten by the
        // shape's own — `presetCells` carries `role: r.role || ''`, and
        // FlowCell.Role has no omitempty, so a shape whose role is blank
        // blanked the position's. A cell with no role finds no flowspec row
        // (`steadyRow(state, '', mode)` is null), so nothing reads as Required,
        // the desktop draws dashes where chips belong, and the save sends a
        // claim with an empty role.
        //
        // A POSITION THE PRESET DOES NOT NAME RELEASES ITS PART, and does not
        // keep one on an off cell. The strip's part chip reads "placed" from
        // ANY cell carrying the part (composer-render.js:382), off ones
        // included, so a part parked on a position the new shape dropped would
        // report as placed while being nowhere in the flow. Released, it goes
        // amber and says `· unplaced`, which is the true thing and the one the
        // operator can act on.
        case 'applyPreset': {
            // THROUGH presetCells, AND THAT IS THE FIX. This read
            // `action.preset.cells` and indexed it by position name — which
            // works for the STATION, whose strip card carries
            // ComposerPreset.Cells as a map keyed by position, and does not
            // work for the DESKTOP, whose apply modal carries PresetRow.Shape
            // as the server's ARRAY of FlowCells. `built['PLN_01']` on an
            // array is undefined, so every cell fell to the second arm and the
            // apply wrote an EMPTY flow: `Save to 1 part` would have deleted
            // every claim of the part it was applied to, under a diff that
            // said `PLN_01 · added to the flow`, because shapeDiff normalises
            // through presetCells and this did not.
            //
            // One parser for both shapes, which is what presetCells was
            // written for; the diff and the apply now read the same cells.
            const built = presetCells(action.preset);
            // THE PRESET'S ROLE WINS WHEN IT HAS ONE (pick-a-part O-3, named
            // behaviour change 2026-10-18). Role lives in the recipe cell — the
            // engineer answered it once when the recipe was generated — so a
            // blank preset role is the only case that keeps the target's.
            for (const n of Object.keys(s.cells)) {
                const role = s.cells[n].role;
                const part = s.cells[n].part;
                s.cells[n] = built[n]
                    ? Object.assign(blankCell(), built[n], { on: true, part: part, role: built[n].role || role })
                    : Object.assign(blankCell(), { role: role });
            }
            // A PRESET CELL THIS PICTURE HAS NO POSITION FOR IS A FINDING, NOT
            // A SKIP (SYNTH §3 B4). The loop above walks the PICTURE's cells,
            // so a shape naming PLN_09 on a cell that has no PLN_09 applies
            // silently and short: the diff said the positions it could see, the
            // save wrote them, and the shape the engineer thought they had
            // applied was not the shape that landed. The names are recorded on
            // the state and findings() reports them.
            s.presetDropped = droppedPresetCells(s, built);
            s.selected = null;
            break;
        }

        case 'startBlank': {
            for (const n of Object.keys(s.cells)) {
                s.cells[n] = Object.assign(blankCell(), { role: s.cells[n].role });
            }
            s.presetDropped = [];
            s.selected = null;
            break;
        }

        case 'select': s.selected = action.node || null; break;

        // The changeover marks the cell carries, from the same sheet as the
        // advanced block. They are HERE and not in it because the picture
        // draws what they do — a marked position is a card the setup clears —
        // and a field the picture draws is the cell's.
        case 'setEvacNodes': if (cell) cell.evacNodes = (action.nodes || []).slice(); break;
        // Where this cell's carrier waits when it leaves unfinished (the
        // Advanced sheet's Unfinished carriers section). Blank = where a full goes.
        case 'setPartialDest': if (cell) cell.partialDest = action.dest || ''; break;

        // Apply on the Advanced modal. The whole block at once — the modal
        // shows every field of it, so there is no half-opinion to express —
        // and null puts the position back on Expand's carry-through.
        case 'setAdvanced': {
            if (!cell) break;
            cell.advanced = action.advanced ? clearForbiddenAdvanced(s, cell, clone(action.advanced)) : null;
            break;
        }
        default: break;
    }
    // Any structural change invalidates the last preview until a new one lands.
    if (action && action.type !== 'select') s.previewStale = true;
    return s;
}

// droppedPresetCells is the positions a shape names that this cell does not
// have. Empty is the ordinary case, and an empty list is what clears a previous
// apply's finding.
function droppedPresetCells(state, built) {
    const have = new Set(state.positions.map(p => p.core_node_name));
    return Object.keys(built).filter(n => !have.has(n)).sort();
}

// An index position needs its structural partner; a fresh one takes the first
// free back position in sequence order (SPEC §3). A Sequential A/B position is
// given none: its partner is the engineer's pick (the partner pick offers no
// partner beside the positions), and none is a one-node line (final brief 2b).
// It used to take the free back position too, which an engineer meaning a
// one-node line had to notice and clear.
function ensurePartner(state, node) {
    const cell = state.cells[node];
    if (!cell || !cell.on) return;
    if (cell.mode !== 'two_robot_press_index') return;
    if (cell.paired && state.cells[cell.paired]) return;
    const free = freeBackPosition(state, node);
    if (free) cell.paired = free;
}

// enabled !== false, not enabled === true: the station view hands the composer a
// routing set it has ALREADY filtered to the adopted members, so those rows carry
// no flag at all. Requiring true here would leave every default blank on the real
// screen while the test fixture (which sets it) passed.
function defaultRouting(state, role) {
    const r = (state.routing || []).filter(x => x.enabled !== false && x.role === role)
        .sort((a, b) => (a.sequence || 0) - (b.sequence || 0))[0];
    return r ? r.core_node_name : '';
}

// ── the wire ─────────────────────────────────────────────────────────────────
// The set of positions that are only somebody else's partner — they are drawn,
// they are never rows (SPEC S9's "back positions, no row, paired").
function partnerOnly(state) {
    const out = new Set();
    for (const n of Object.keys(state.cells)) {
        const c = state.cells[n];
        if (!c.on || !c.mode) continue;
        for (const p of [c.paired, c.staging, c.parkOld]) {
            if (p && state.cells[p] && !state.cells[p].on) out.add(p);
        }
    }
    return out;
}

// takenOff is the request's taken_off: the parts removePart took off this
// draft, sorted so two requests over one draft read the same. See init.
function takenOff(state) {
    return (state.takenOff || []).slice().sort();
}

function toCells(state) {
    const only = partnerOnly(state);
    const out = [];
    for (const p of state.positions) {
        const n = p.core_node_name;
        const c = state.cells[n];
        if (!c || !c.on || !c.mode) continue;   // a position with no choreography is not yet a row
        if (only.has(n)) continue;
        // THE FOUR THAT ARE ALWAYS SPOKEN are a cell's identity: the
        // position, its role, its choreography and its part. A reader that
        // had to test for those would be reading something that is not a cell.
        const cell = {
            core_node_name: n,
            role: c.role,
            swap_mode: c.mode,
            payload_code: c.part || '',
        };
        // THE PARTNER AND ROUTING FIELDS ARE OMITTED WHEN BLANK, the same
        // omitempty the Go FlowCell carries — which is what the round-trip
        // pin compares this against. Blank and absent were always the same
        // value to both sides (Expand reads a blank cell field as a blank
        // column; init above reads a missing key as ''), and spelling them
        // out cost a third of every cell on a payload the HMI parses.
        const optional = {
            paired_core_node: c.paired,
            inbound_source: c.source,
            inbound_staging: c.staging,
            outbound_staging: c.parkOld,
            outbound_destination: c.dest,
            partial_destination: c.partialDest,
            changeover_paired_staging: c.pairedStaging,
        };
        for (const k of Object.keys(optional)) {
            if (optional[k]) cell[k] = optional[k];
        }
        // An empty slice is an absent key for the same reason.
        if (c.evacNodes && c.evacNodes.length) cell.changeover_evac_nodes = c.evacNodes.slice();
        if (c.keyRoute && c.keyRoute.length) cell.key_route = c.keyRoute.slice();
        // Spoken only when the engineer opened the modal — omitempty again,
        // and this one carries the whole meaning of the field: an absent key
        // is Expand's carry-through, a present one is an opinion.
        if (c.advanced) cell.advanced = clone(c.advanced);
        out.push(cell);
    }
    return out;
}

// ── preview ──────────────────────────────────────────────────────────────────
// Takes the body of a 200 OR a 400 (the no-orders case carries the same fields).
//
// opts.preflight says the request asked Core about the parts (?preflight=1).
// The server answers "unchecked" both when Core could not be asked and when
// nobody asked, and only the caller knows which. An answer to a question the
// caller did not ask is dropped, so nothing downstream reports an inventory
// check that was never attempted as one that failed.
function applyPreview(state, res, opts) {
    const asked = !!(opts && opts.preflight);
    const s = clone(state);
    s.flowspec = state.flowspec;
    s.route = state.route;
    s.preview = {
        actions: (res && res.actions) || [],
        // NULL, NOT ZERO, when the server sent no count. A preview of the
        // RUNNING style is validated and fingerprinted and never planned
        // (owner ruling R3), so `order_count` is absent from its body — and
        // zero is a real and different answer the bar blocks on.
        orderCount: (res && typeof res.order_count === 'number') ? res.order_count : null,
        running: !!(res && res.running),
        // Nodes the styles change that already hold the incoming part (a
        // changeover planned again after a cancel). They move nothing.
        alreadyDone: (res && res.already_done) || [],
        findings: (res && res.findings) || [],
        unresolved: (res && res.unresolved) || [],
        preflight: (asked && res && res.preflight) || null,
        fingerprint: (res && res.fingerprint) || '',
        error: (res && res.error) || '',
    };
    s.previewStale = false;
    return s;
}

// ── findings ─────────────────────────────────────────────────────────────────
// THREE LOCAL FINDINGS. A position with no choreography, a position with no
// part, and — owner ruling R8, 2026-09-12 — a part with no position. The first
// is one the server cannot raise, because a cell with no choreography is not a
// cell toCells() sends; the other two the server raises too, from the stored
// rows, and its copies are dropped below rather than counted twice. Everything
// else is the preview's findings[], mapped through findingShort. The client
// never invents a finding the server would not raise.
function findings(state) {
    const out = [];
    for (const p of state.positions) {
        const n = p.core_node_name;
        const c = state.cells[n];
        if (!c || !c.on) continue;
        if (!c.mode) {
            out.push({
                local: true, node: n, field: 'swap_mode', short: FINDING_SHORT.swap_mode,
                message: n + ' · how does it swap?',
                detail: 'Tap the position and pick a choreography.',
            });
        } else if (!c.part && !state.shape) {
            out.push({
                local: true, node: n, field: 'payload_code', short: FINDING_SHORT.payload_code,
                message: n + ' · which part runs here?',
                detail: 'Tap the position and pick one.',
            });
        }
        // A pair's refusal before the preview, and on a recipe draft (never
        // previewed); the server's copy of it is dropped below.
        const pair = c.mode ? pairRefusal(c, (cellAdvanced(state, n) || {}).keep_staged_node || '') : null;
        if (pair) {
            out.push({ local: true, node: n, field: pair.field, short: findingShort(pair), message: pair.message, detail: '' });
        }
    }
    // A PART WITH NO POSITION IS A FINDING (owner ruling R8, 2026-09-12).
    //
    // An apply that leaves parts unplaced SAVES — the engineer is part way
    // through moving a part onto a new shape and a half-built flow is not a
    // reason to lose their work. What must not happen is a CHANGEOVER the
    // robots cannot serve: nothing would be delivered for that part and the
    // line would run dry on it. So it blocks the START; the server's save
    // takes it, and the desktop's Styles Save waits until the part is placed
    // or taken off (processes-desktop.popover-acts.test.js, "a part taken off
    // a saved flow").
    //
    // ONE FINDING FOR ALL OF THEM, with no node. "Which position?" is the
    // question the finding exists to ask, so naming one would be answering it.
    // The amber `unplaced` chips on the strip already say WHICH parts, and the
    // detail names them again for the bar, which shows one line.
    //
    // A FLOW WITH NO CHOREOGRAPHY LEAVES NOTHING UNPLACED. Every part is loose
    // before the first position is set up, and `2 parts need a position` over a
    // blank stage is the screen scolding an operator for not having started —
    // `Nothing in the flow yet` is what that state says, and a position added
    // but not yet answered for says `how does it swap?` and nothing else. The
    // finding is about a flow that EXISTS and does not carry one of its parts,
    // which is the state an apply leaves behind.
    //
    // PLACED MEANS ON AN ACTIVE CELL, which is the server's rule
    // (domain.ValidateFlowPartsPlaced reads the DRAFT, and a cell that is off
    // is not in the draft). This looked at every cell including the off ones,
    // so a part left on a position the operator had switched off read as
    // placed here and as lost on the server — the bar said the flow was ready
    // and the preview came back with a finding under it.
    const loose = activeCells(state).length
        ? state.parts.filter(p => !activeCells(state).some(([, c]) => c.part === p))
        : [];
    if (loose.length) {
        out.push({
            local: true, node: '', field: 'unplaced_part', parts: loose.slice(),
            short: FINDING_SHORT.unplaced_part,
            message: loose.length === 1 ? '1 part needs a position' : loose.length + ' parts need a position',
            detail: loose.map(shortPart).join(', ') + ' — drop each on a position, or take it off this flow.',
        });
    }
    // A SHAPE THAT DID NOT FULLY APPLY SAYS SO. It is a local finding for the
    // same reason the other three are: the server cannot raise it, because the
    // cells it never received are cells it has no way to know were meant.
    if ((state.presetDropped || []).length) {
        const names = state.presetDropped;
        out.push({
            local: true, node: '', field: 'preset_position_missing', parts: names.slice(),
            short: FINDING_SHORT.preset_position_missing,
            message: names.length === 1
                ? 'The shape names ' + names[0] + ', which this cell does not have'
                : 'The shape names ' + names.length + ' positions this cell does not have',
            detail: names.join(', ') + ' — the rest of the shape was applied. Pick a shape ' +
                'built for this cell, or add the positions from the desktop.',
        });
    }
    // TWO POSITIONS ON ONE STAGING SPOT IS A WARNING, NOT A REFUSAL — the same
    // ruling the server's membership check makes (ValidateNodeClaim's
    // "a WARNING, never a refusal" arm): one physical slot is legitimately
    // named by several positions, and refusing would block a working
    // configuration to catch a likely mis-pick. But the flow will stage two
    // robots at one spot, and somebody looking for why a swap jammed deserves
    // the sentence. severity:'warning' keeps it out of the bar's blocked arm
    // (bar counts errors only) and onto the drawing beside the position's
    // card — shown, never enforced; validateFlowInputs carries errors only,
    // so the save is never blocked by it either.
    // A staging its swap does not read (stagingShown: every type's outbound
    // staging but the 1‑Robot Swap's, read by the carry-over alone; an Index
    // Swap's and a Sequential A/B's inbound staging, read by a tool change
    // alone) stages no swap, and is no screen's to warn of. A position is
    // named once however many of its stagings are the node (a 1‑Robot Swap's
    // two on one node is the save's own refusal, StagingsCollide).
    const stagedBy = {};
    for (const [n, c] of activeCells(state)) {
        for (const [spot, f] of [[c.staging, 'inbound_staging'], [c.parkOld, 'outbound_staging']]) {
            if (!spot || !stagingShown(state, n, f)) continue;
            stagedBy[spot] = stagedBy[spot] || [];
            if (stagedBy[spot].indexOf(n) < 0) stagedBy[spot].push(n);
        }
    }
    for (const spot of Object.keys(stagedBy)) {
        if (stagedBy[spot].length < 2) continue;
        out.push({
            local: true, node: '', field: 'shared_staging', parts: [spot],
            severity: 'warning',
            short: FINDING_SHORT.shared_staging,
            message: spot + ' is staged at by ' + stagedBy[spot].length + ' positions (' +
                stagedBy[spot].join(', ') + ')',
            detail: spot + ' — that is legitimate for one spot serving several ' +
                'choreographies; check it is what you meant.',
        });
    }
    const pv = state.preview;
    if (pv) {
        // ONE PROBLEM, ONE ROW. The local findings above and the server's
        // validator answer some of the same questions — a cell with a mode and
        // no part is sent, and comes back as a payload_code error on that node
        // — and a bar whose first line counts them would have said `2 things to
        // fix` about one. Keyed by node AND field, so two problems on one
        // position still read as two.
        // The server's copy of the unplaced-part finding carries no node and
        // the payload_code field (domain.ValidateFlowPartsPlaced); the local
        // one is keyed unplaced_part. Named here rather than matched by shape,
        // because two findings that mean one thing under two field names is a
        // fact about this pair and not a rule worth generalising.
        const key = (node, field) => (node || '') + '|' +
            (!node && field === 'payload_code' ? 'unplaced_part' : field);
        const local = new Set(out.map(f => key(f.node, f.field)));
        for (const f of pv.findings) {
            if (local.has(key(f.core_node_name, f.field))) continue;
            out.push({
                local: false, node: f.core_node_name, field: f.field, side: f.side,
                // NO DETAIL: the message is the whole sentence, and the bar
                // joins message and detail, so repeating it here printed the
                // server's refusal twice.
                severity: f.severity, short: findingShort(f), message: f.message,
                detail: '', check: f.check || '',
            });
        }
    }
    return out;
}

// cardFindings is what the picture marks on a card: each node's first ERROR,
// by its short text — the card outlines alarm and its red pill takes the part
// chip's slot. A WARNING is not a card's alarm: it rides the bar's note and
// never blocks (the server's "PLN_01 has no partner" on a one-node line, final
// brief 2b), and drawn red on the card it would read as a refusal of a flow
// the save takes.
function cardFindings(state) {
    const byNode = {};
    for (const f of findings(state)) {
        if (f.node && f.severity !== 'warning' && !byNode[f.node]) byNode[f.node] = f.short;
    }
    return byNode;
}

function findingShort(f) {
    if (!f) return '';
    const s = FINDING_SHORT[f.field];
    if (s) return s;
    // Never blank: an unmapped field shows the server's own sentence rather
    // than an empty pill the operator cannot act on.
    return (f.message && String(f.message)) || String(f.field || 'needs attention');
}

// shortPart is the part's name as the engineer typed it into Core. It used to
// cut everything before a trailing `PIA<n>` or `Payload`, so Hopkinsville's
// parts all read `PIA18` and two parts ending alike could not be told apart.
// A cell too narrow for the whole name ellipsises and carries it as a title.
function shortPart(p) { return String(p || ''); }

// ── derived views ────────────────────────────────────────────────────────────

// legs is WHICH choreography lines exist and what each one says. The drawing
// of them — where they sit on screen, the rounding, the dot and the ring — is
// operator-flow.js's legsFor, which takes these. Two questions, two places:
// this one is about the flow, that one is about the layout.
//
// glyphs() sat here beside it and answered a third question nobody asked: it
// had no reader on either surface, only its own test.
// A PER-MODE TABLE, HELD AGAINST FLOWSPEC BY A TOTALITY TEST — not derived
// from flowspec (SYNTH §2). flowspec says which FIELDS a choreography has; it
// carries no robot and no direction, and a leg is both. It also cannot tell the
// two staging fields apart in the way the picture needs: on a press index,
// `inbound_staging` is `used` for keep-staged tooling and is not a swap leg at
// all, so a table derived from "the field is present" would draw a trip no
// robot makes.
//
// What the test holds (composer-model.test.js) is TOTALITY: every (role, mode)
// row whose staging field flowspec marks Required must produce a leg when that
// field is set. A mode that grows a required staging field and no line is a
// bin an operator watches for and never sees move.
const LEGS = {
    two_robot_press_index: c => (c.paired
        ? [{ robot: 2, kind: 'index', from: c.paired, label: 'Robot 2 indexes' }]
        : []),
    two_robot: c => (c.staging
        ? [{ robot: 1, kind: 'move', from: c.staging, label: 'Robot 1 moves in' }]
        : []),
    // ONE ROBOT, TWO TRIPS, AND IT DREW NEITHER. single_robot is the one mode
    // with both a parking spot for the new bin and one for the old, and the
    // picture showed an operator neither of them — so the card said "One robot,
    // parks and swaps" over a drawing with no line on it at all.
    //
    // IN, THEN OUT, and the directions are the claim's own: inbound_staging is
    // where the new bin waits, so its leg runs INTO the position;
    // outbound_staging is where the old one is cleared to, so its leg runs OUT.
    single_robot: c => {
        const out = [];
        if (c.staging) out.push({ robot: 1, kind: 'move', from: c.staging, label: 'Robot 1 moves in' });
        if (c.parkOld) out.push({ robot: 1, kind: 'park', to: c.parkOld, label: 'Robot 1 clears old' });
        return out;
    },
    sequential: () => [],
};

function legs(state) {
    const out = [];
    for (const p of state.positions) {
        const n = p.core_node_name;
        const c = state.cells[n];
        if (!c || !c.on || !c.mode) continue;
        const make = LEGS[c.mode];
        if (!make) continue;
        for (const leg of make(c)) {
            // The position is one end of every leg; the table names the other,
            // and which end it is says which way the bin goes.
            //
            // THE KEY ROUTE TRAVELS WITH THE LEG, because it is a fact about
            // this cell's trip and the picture marks it ON the line: the
            // waypoints an engineer CHOSE are the ones worth naming, and the
            // rest of the path is just where the robot goes.
            out.push(Object.assign({ from: n, to: n, keyRoute: (c.keyRoute || []).slice() }, leg));
        }
    }
    return out;
}

// legFields is which claim field each mode's legs read, for the totality test.
// Derived from the table itself rather than restated, so a mode that grows a
// leg cannot be missed by the test that checks the table is total.
function legFields(mode) {
    const probe = { staging: 'S', parkOld: 'P', paired: 'D' };
    const named = (LEGS[mode] || (() => []))(probe);
    const fields = [];
    for (const leg of named) {
        const end = leg.from || leg.to;
        if (end === 'S') fields.push('inbound_staging');
        if (end === 'P') fields.push('outbound_staging');
        if (end === 'D') fields.push('paired_core_node');
    }
    return fields;
}

// WHICH ROBOTS THE CHOREOGRAPHY USES, not how many legs got drawn: an index
// flow draws one leg and still takes two robots (Robot 1 supplies the deck,
// and that trip is outside the cell so it has no line).
//
// THE WORDS, NOT A COUNT, and one set of them. The set-up card said "Robot 1
// and Robot 2" and the started screen said "2 robots" — the same fact about
// the same flow, spelled two ways, on two screens an operator sees one after
// the other. SPEC §0.7 names the robots and never abbreviates them, so that
// is the spelling, and the pluralisation the render layer carried for the
// other one goes with it.
//
// THE BAR NO LONGER SAYS IT AT ALL (owner ruling R1, 2026-09-12) — a preview
// cannot know how many AMRs the fleet will send. This answers what the
// CHOREOGRAPHY uses, which is a fact about the flow and not about the fleet.
// usesTwoRobots is whether any active cell's choreography runs Robot 2 — the
// fact behind every "Robot 2" the flow says (the robots sentence, the dock's
// outbound note, the picture's out marks and legend). One predicate, not one
// per surface: a surface that guessed would eventually disagree with one that
// derived.
function usesTwoRobots(state) {
    return activeCells(state).some(([, c]) => c.mode === 'two_robot' || c.mode === 'two_robot_press_index' || c.mode === 'sequential');
}

// refillRobotOf is the robot an index press's Advanced says brings its back
// the next carrier: 1, 2 or 3 (refill_by clearing_robot / index_robot /
// own_robot); absent or unknown is Robot 1, the default.
function refillRobotOf(a) {
    const r = a && a.refill_by;
    return r === 'index_robot' ? 2 : r === 'own_robot' ? 3 : 1;
}

// dockRobotsOf is ONE CELL'S answer to "which robot brings its new bin from
// the dock, and which takes its old one back" — the cell's own choreography,
// not the flow's. A flow can mix a single_robot cell with a two_robot one, and
// the single cell still clears with Robot 1: asking the flow (usesTwoRobots)
// for that cell's out robot drew its move to the dock in Robot 2's colour.
//
// two_robot is the one choreography whose old bin leaves on Robot 2: it pulls
// it while Robot 1 stages the new one. A PRESS INDEX'S FULL TOTE LEAVES ON
// ROBOT 1, which lifts it off the front and takes it out (the builders,
// swap.pressIndex); its Robot 2 only indexes, and this said Robot 2. A
// press index's inbound trip is whoever its refill setting names (a, the
// cell's Advanced: Robot 1, 2 or 3). A sequential line's new bin is its Order
// B's, the second order (the work list's Robot 2). Every other inbound trip is
// Robot 1's.
function dockRobotsOf(c, a) {
    return {
        in: c.mode === 'two_robot_press_index' ? refillRobotOf(a) : c.mode === 'sequential' ? 2 : 1,
        out: c.mode === 'two_robot' ? 2 : 1,
    };
}

// cellRobots is dockRobotsOf by position name, for the picture: null for a
// position that is not in the flow.
function cellRobots(state, node) {
    const c = state.cells[node];
    if (!c || !c.on || !c.mode) return null;
    return dockRobotsOf(c, cellAdvanced(state, node));
}

function robotWords(state) {
    if (activeCells(state).some(([n, c]) => c.mode === 'two_robot_press_index' && refillRobotOf(cellAdvanced(state, n)) === 3)) {
        return 'Robot 1, Robot 2 and Robot 3';
    }
    return usesTwoRobots(state) ? 'Robot 1 and Robot 2' : 'Robot 1';
}

function activeCells(state) {
    return state.positions
        .map(p => [p.core_node_name, state.cells[p.core_node_name]])
        .filter(([, c]) => c && c.on && c.mode);
}

// ── what a style block leaves out ───────────────────────────────────────────
//
// styleFacts is a style's parts and claim nodes, whichever scope the block came
// from: present on the picker's rows, DERIVED from the cells everywhere else.
//
// WHY THEY ARE ABSENT ON THE COMPOSER READS (owner, 2026-09-17: carrying the
// same data twice is not kept). `claim_nodes` is the core node of every claim
// and `parts` is the distinct payloads with the first position that carries
// each — which is what `claims` says, on the same object. The picker's rows
// have no cells (a board polling at 500 ms must not collapse forty styles'
// claims into cells it will not draw), so they keep both; the two composer
// scopes carry the cells and drop them. 15,308 bytes of the desktop read,
// measured.
//
// ONE HELPER, BOTH SURFACES. The HMI merges the picker block over the fetched
// one and so usually has them already; the desktop reads only the composer
// block and never does; and styleFor's own "no picker row for this style" arm
// returns the fetched block bare. Three callers, one derivation — a second
// would be a second answer to "which positions does this style run", which is
// the drift this file exists to prevent.
//
// THE ORDER IS THE CELLS' ORDER, which is what the server sent: sequence then
// name, out of ListLiveClaimsByProcess. A picker row reading `P01/P04` and a
// derived one reading `P04/P01` would be the same flow summarised two ways.
function styleFacts(style) {
    const s = style || {};
    const claims = s.claims || [];
    if (!claims.length) {
        return { parts: s.parts || [], nodes: s.claim_nodes || [] };
    }
    const nodes = s.claim_nodes || claims.map(c => c.core_node_name).filter(Boolean);
    let parts = s.parts;
    if (!parts) {
        parts = [];
        const seen = new Set();
        for (const c of claims) {
            const code = c.payload_code || '';
            if (!code || seen.has(code)) continue;
            seen.add(code);
            // ONE POSITION PER PART — the FIRST that carries it, which is the
            // rule the server's own builder used. A part on two positions is a
            // flow nobody meant and the set-up card names one of them either
            // way.
            parts.push({ payload_code: code, node: c.core_node_name || '' });
        }
    }
    return { parts: parts, nodes: nodes };
}

// ── the part picker's rows ───────────────────────────────────────────────────
//
// partOffers is the process's part set as the picker sheet draws it: one row
// per payload, the ones this style is already running marked, and the ones
// whose code carries the style's CATID first.
//
// HERE AND NOT IN EITHER RENDERER. The HMI's sheet and the desktop's chip
// picker offer the same list, and the day one of them decided its own order
// would be the day an operator and an engineer read two different part lists
// for one cell. Both call this.
//
// THE CATID ORDER IS AN ORDER AND NOT A FILTER. A scan carries the part
// identity, and on a cell with two dozen parts the one the operator just
// scanned should be at the top — but a CATID that matches nothing must not
// empty the sheet, because the operator may be setting up a part the PLC has
// never seen. Every row is always offered; only the order moves.
//
// CONTAINMENT, BECAUSE THERE IS NO JOIN. Nothing on this tree relates a
// payload code to a CATID except the characters they share — styles.
// expected_catid is the value the PLC reports and payload_code is Core's part
// code — so the test is "the code contains the CATID", which is checkable by
// eye and wrong in no direction that costs anything: a false match sorts a row
// up, and the row is still the row.
function partOffers(state) {
    const catid = String((state && state.catid) || '').trim().toUpperCase();
    const running = new Set((state && state.parts) || []);
    const rows = ((state && state.palette) || []).map(code => ({
        code: code,
        // Already on this flow: the sheet says so rather than offering it as
        // new, and tapping it is still harmless (addPart is idempotent).
        onFlow: running.has(code),
        match: !!catid && String(code).toUpperCase().indexOf(catid) >= 0,
    }));
    rows.sort((a, b) => {
        if (a.match !== b.match) return a.match ? -1 : 1;
        return a.code < b.code ? -1 : (a.code > b.code ? 1 : 0);
    });
    return rows;
}

// membersOf names the routing group's nodes — SMN_05, SMN_06 — which is what
// the strip's third line shows under the group name. The note above it already
// names the POSITIONS, so repeating them here said the same thing twice and
// never said where the bins actually come from.
function membersOf(state, group) {
    const m = (state.groups || {})[group];
    return Array.isArray(m) ? m.slice() : [];
}

function dockNotes(state) {
    const act = activeCells(state);
    const srcs = [...new Set(act.map(([, c]) => c.source || '—'))];
    const dsts = [...new Set(act.map(([, c]) => c.dest || '—'))];
    // A 2‑Robot Swap with No staging (NO_STAGING) brings the new cart from
    // the source straight to its line.
    const inOf = ([n, c]) =>
        c.mode === 'two_robot_press_index' ? (c.paired || '?')
            : c.mode === 'two_robot' ? (c.staging || n) : n;
    const outOf = ([n]) => n;
    // EACH CELL'S ROBOT, not the flow's: a flow that mixes a one-robot cell
    // with a two-robot one has Robot 1 clearing the first and Robot 2 the
    // second, and the note names each robot with its own positions —
    // `Outbound destination · Robot 1 ← PLN_01 · Robot 2 ← PLN_03`. A flow
    // whose cells agree has one group, and the note reads as it always has.
    const side = (dir, label, arrow, targetOf) => {
        // A LANE TWO CELLS SHARE IS NAMED ONCE: Robot 1 brings both bins up
        // through it, and "SLN_010, SLN_010" read as two lanes of one name.
        const byRobot = new Map();
        for (const cell of act) {
            const r = dockRobotsOf(cell[1], cellAdvanced(state, cell[0]))[dir];
            if (!byRobot.has(r)) byRobot.set(r, []);
            const t = targetOf(cell);
            if (byRobot.get(r).indexOf(t) < 0) byRobot.get(r).push(t);
        }
        const groups = [...byRobot.keys()].sort().map(r => ({
            robot: r, head: 'Robot ' + r + ' ' + arrow + ' ', targets: byRobot.get(r),
        }));
        return {
            label: label,
            groups: groups,
            note: [label, ...groups.map(g => g.head + g.targets.join(', '))].join(' · '),
            targets: act.map(targetOf),
            // The side's one robot, or 0 when more than one robot uses it.
            robot: groups.length > 1 ? 0 : (groups.length ? groups[0].robot : 1),
        };
    };
    const inSide = side('in', 'Inbound source', '→', inOf);
    const outSide = side('out', 'Outbound destination', '←', outOf);
    return {
        in: Object.assign(inSide, {
            group: srcs.join(' · ') || '—',
            members: srcs.length === 1 ? membersOf(state, srcs[0]) : [],
        }),
        out: Object.assign(outSide, {
            group: dsts.join(' · ') || '—',
            members: dsts.length === 1 ? membersOf(state, dsts[0]) : [],
        }),
    };
}

// cellAdvanced is the Advanced a card line reads: the draft's if Apply has
// been pressed, else the stored claim's — advancedFor's source without its
// defaults or its copy, and safe on a state built without priorAdvanced (the
// board's read-only picture). Nothing reads it but the line.
function cellAdvanced(state, node) {
    const cell = state.cells[node];
    return (cell && cell.advanced) || (state.priorAdvanced || {})[node] || null;
}

// cardLines is a position card's caption, line by line. relation says the card
// is drawn on the relation picture (operator-flow's relationPlacement).
function cardLines(state, node, relation) {
    const c = state.cells[node];
    if (!c) return [];
    // A MODE WITH NO CARD LINE IS A CARD, NOT A CRASH. CARDLINE holds the four
    // choreographies MODES names; style_node_claims also carries the legacy
    // `simple` and `manual_swap` values, and `CARDLINE[c.mode](c)` on one of
    // those threw a TypeError — on the BOARD's own read-only flow panel, which
    // is drawn from whatever the running style happens to carry. One throw
    // there takes the module down and the panel renders nothing.
    //
    // The fallback is the mode's own name, which is true and readable, rather
    // than a guess at what the legacy row means.
    if (c.on && c.mode) {
        const line = CARDLINE[c.mode];
        return line ? line(c, cellAdvanced(state, node)).split(' · ') : [String(c.mode)];
    }
    // A BACK POSITION DOING SOMEBODY'S WORK SAYS WHOSE — and now says WHICH
    // work. "PLN_05 is feeding PLN_06 — should it show PLN_05 with inbound
    // staging or whatever? Same for outbound staging if applicable." It said
    // "staging for PLN_06" for both, so the card could not tell an engineer
    // whether that slot takes the new bin in or the old one out, which is the
    // difference between the two trips drawn on the picture around it.
    //
    // THE SAME TWO WORDS THE PANEL'S ROW USES, but written out rather than
    // taken from fieldWord — which is the opposite of what F3 usually asks,
    // and the reason is this surface. operator-display.html deliberately does
    // NOT load flowspec-data.js (it says so, and why), so on the read-only
    // picture an operator actually reads, fieldWord has no labels and falls
    // back to the field's own name. `outbound_staging` is the documented
    // fallback and it is right in a refusal — on a shop-floor card it is worse
    // than the "staging for PLN_03" it would be replacing. F3 forbids a SECOND
    // NAME for a field; this is the same name, in sentence case.
    //
    // PRESS WORDS ONLY ON A PRESS-INDEX CELL (R-C): "on deck" and front/back
    // are a press's words, and an A/B pair or any other cell gets the generic
    // ones. pressIndexRow reads the mode's flowspec row, never its name.
    //
    // WITHOUT FLOWSPEC THE WORDS STAY AS THEY WERE. The board's read-only
    // picture (sentencesFromView; operator-display.html loads no
    // flowspec-data.js) cannot read a row, and the cell view marks every
    // partner "deck", so there it keeps the press words rather than guess.
    if (!state.flowspec) return legacyCardWords(state, node, relation);
    let press = false;
    for (const p of state.positions) {
        const o = state.cells[p.core_node_name];
        if (!o || !o.on || !o.mode) continue;
        const pi = pressIndexRow(state, o);
        press = press || pi;
        if (o.paired === node) return [(pi ? 'on deck for ' : 'paired with ') + p.core_node_name];
        if (o.staging === node) return ['Inbound staging', 'for ' + p.core_node_name];
        if (o.parkOld === node) return ['Outbound staging', 'for ' + p.core_node_name];
    }
    // A POSITION NOTHING NAMES HAS NO CAPTION ON THE RELATION PICTURE, as the
    // mock draws every idle card. It said its Kind there too, and Kind is not
    // the row: Press 6's back line, PLN_013, 014 and 015, is Kind "front", and
    // its three faded cards read "front position". The relation picture has
    // no row words anywhere (pictureRows). Kind stays the module picture's
    // word, and its fallback's.
    if (relation) return [];
    if (!press) return ['position'];
    return kindWords(state, node);
}

// legacyCardWords is cardLines' caption for a model with no flowspec.
function legacyCardWords(state, node, relation) {
    for (const p of state.positions) {
        const o = state.cells[p.core_node_name];
        if (!o || !o.on || !o.mode) continue;
        if (o.paired === node) return ['on deck for ' + p.core_node_name];
        if (o.staging === node) return ['Inbound staging', 'for ' + p.core_node_name];
        if (o.parkOld === node) return ['Outbound staging', 'for ' + p.core_node_name];
    }
    return relation ? [] : kindWords(state, node);
}

// kindWords is an idle press position's caption off the relation picture:
// CellPosition.Kind, as the schematic always read it.
function kindWords(state, node) {
    const pos = state.positions.find(p => p.core_node_name === node);
    return [(pos && pos.kind === 'back') ? 'back position' : 'front position'];
}

// pressIndexRow says whether a cell's choreography is a press index: its
// flowspec row allows the refill setting (refill_by), which only the press
// index has.
function pressIndexRow(state, cell) {
    const row = steadyRow(state, cell.role, cell.mode);
    const need = row && row.refill_by;
    return !!need && need !== 'forbidden' && need !== 'unused';
}

// pictureCells is model state in the shape renderFlowPicture draws: the
// server's cell picture with each position's claim replaced by what the
// operator has built.
//
// ONE ADAPTER, TWO SURFACES. It was written out twice, character for
// character, differing only in how each file spells its own state — and the
// day a field was added to a cell would have been the day the HMI and the
// desktop drew the same press differently. It belongs here because it is a
// question about model state, not about either page.
//
// The base picture travels through untouched (Object.assign over it), so the
// positions keep their geometry, their kind and their partner captions; only
// the claim is the draft's — and so is each lane's `serves`, below.
function pictureCells(state, base) {
    base = base || { positions: [] };
    const positions = (base.positions || []).map(p => {
        const c = state.cells[p.core_node_name];
        const on = c && c.on && c.mode;
        // A STAGING THE PICTURE DRAWS IS ONE THE TYPE'S OWN SWAP READS
        // (stagingShown; the owner's seventh answers, A1): never a tool
        // change's hold pick or the carry-over's outbound staging. The cell
        // keeps the value; the picture is only not handed it.
        const shown = f => stagingShown(state, p.core_node_name, f);
        return Object.assign({}, p, {
            claim: on ? {
                swap_mode: c.mode, payload_code: c.part || '',
                paired_core_node: c.paired || '',
                inbound_staging: shown('inbound_staging') ? c.staging || '' : '',
                outbound_staging: shown('outbound_staging') ? c.parkOld || '' : '', inbound_source: c.source || '',
                // An Index Swap's back's hold pick: a tool change's alone, so
                // never handed on a setup screen since the seventh answers, A1.
                changeover_paired_staging: shown('changeover_paired_staging') ? c.pairedStaging || '' : '',
                outbound_destination: c.dest || '',
                // THE ROUTE STRIP'S FIELD, and the picture reads it by the
                // SERVER's name because the board's cells come off CellPicture
                // and only these come off model state. It was missing here for
                // a round: the strip drew on the board and on nothing the
                // composer or the desktop showed, which are the two surfaces
                // that draw a cell through this function.
                key_route: (c.keyRoute || []).slice(),
            } : null,
        });
    });
    return withServes(base, positions);
}

// shownCell is a cell picture as the server sends it (the board's view,
// domain.CellPicture) with each claim handed only the stagings its swap reads
// (stagingShownFor): the one answer the setup screens draw by (pictureCells),
// asked of every picture renderFlowPicture draws (the owner's eighth answers;
// seventh answers, A1). An Index Swap's and a Sequential A/B's inbound
// staging, read only by a tool change, and the carry-over's outbound staging
// are not drawn; the claim keeps every other field. Idempotent, so a cell
// pictureCells already built passes through unchanged.
function shownCell(base) {
    base = base || { positions: [] };
    const positions = (base.positions || []).map(p => {
        const c = p.claim;
        if (!c || !c.swap_mode) return p;
        const claim = Object.assign({}, c);
        for (const f of ['inbound_staging', 'outbound_staging', 'changeover_paired_staging']) {
            if (claim[f] && !stagingShownFor(c.swap_mode, f)) claim[f] = '';
        }
        return Object.assign({}, p, { claim: claim });
    });
    return withServes(base, positions);
}

// withServes is base with positions as its positions and each staging lane's
// `serves` taken from their claims.
//
// THE BAND IS PLACED BY THE CLAIMS THAT USE IT. The board's picture arrives
// with each lane's `serves` from Go (every position whose running claim
// stages there, inbound or outbound); a draft replaces every claim, and a
// staging the picture is not handed serves nothing, so `serves` is rebuilt
// the same way, and a lane a claim names that the base does not carry joins
// the list. Without this a draft's band would sit under the running flow's
// spots. A lane that is a position is a card of its own and never in this
// list.
function withServes(base, positions) {
    const isPos = new Set(positions.map(p => p.core_node_name));
    const serves = {};
    for (const p of positions) {
        const c = p.claim;
        if (!c) continue;
        for (const n of [c.inbound_staging, c.outbound_staging, c.changeover_paired_staging]) {
            if (!n || isPos.has(n)) continue;
            serves[n] = serves[n] || [];
            if (serves[n].indexOf(p.core_node_name) < 0) serves[n].push(p.core_node_name);
        }
    }
    const staging = (base.staging || []).map(s => Object.assign({}, s, { serves: serves[s.core_node_name] || [] }));
    const listed = new Set(staging.map(s => s.core_node_name));
    for (const n of Object.keys(serves)) {
        if (!listed.has(n)) staging.push({ core_node_name: n, serves: serves[n] });
    }
    return Object.assign({}, base, { positions: positions, staging: staging });
}

// ── the picture by relation ──────────────────────────────────────────────────
//
// relationLayout is where each card of a changeover cell's picture stands
// (SYNTH round 2, rows 12-15): which spot is left or right of which, which
// row stands nearest the press, each position in a cell of its own — and
// nothing to scale (owner, 2026-10-23: "whats important is showing relation
// to points"). Pure and here, beside pictureCells, so the node pins, the HMI
// and the desktop call one copy; operator-flow.js draws what it returns.
//
// THE RULE, as an engineer checks it:
//
//   (a) Only the picture's own positions are placed. A staging lane that is
//       not a position goes in a band under the grid.
//   (b) Start with every position in one cell. Cut the plan at its widest
//       remaining gap — between two neighbouring x values (a new column) or
//       two neighbouring y values (a new row), a north-south gap counting
//       1.25 times its size — and only while two positions still share a cell.
//       So spots that line up (a drifting weld line, a deck just off its
//       back line) stay on one line, and spots side by side however close
//       are split. A column is a run of x values, never a distance: no gap on
//       the floor is ever an empty column.
//   (c) A spot alone in its column makes no row: it takes the row it stands
//       nearest, and the row nearer the grid's middle when it stands 30-70 %
//       of the way between two (so an on-deck spot between rows lines up with
//       the press spots it stands between). An on-deck spot whose pairing is
//       known takes its press spot's row instead — the caller's `pairs` when
//       given ({deck: [press, ...]}, held fixed while the operator moves
//       places: the lead's D11), else the picture's own claims. A deck whose
//       known presses stand in several rows keeps the band rule, and a row
//       change that would put two positions in one cell is not made.
//   (d) A cell where no two spots share a row is one row, in the line's order,
//       north end on the left (`turned`).
//   (e) Lanes in the band sit centred under the spots whose claims use them
//       (`staging[].serves` — every claim, never partner_of), pushed right where
//       two would touch; a lane no claim uses goes at the end, offered.
//
// FALLBACK: a position off the map, or two on one point, and there is no
// grid — `fallback` is the sentence the picture prints over today's module
// picture instead (the lead's D12).
//
// Returns {cells: {node: {c, r}}, ncols, nrows, band: [{node, c, offered}],
// fallback: '' | sentence, turned}. Column 0 is the west, row 0 the north; a
// band lane's c is a column position, fractional when it is centred between.

const ROW_BIAS = 1.25;   // a north-south gap weighs a quarter more: front and back is the relation named first
const LANE_MIN = 0.6;    // two band lanes' centres, in columns: 116-wide slots at a 210 pitch, a gap between

function isNum(v) { return typeof v === 'number' && isFinite(v); }

// hasCoords is the ONE coordinates predicate: the cell is on the plant map,
// every position of it. The module picture's order and the row words read it
// too; they read two different tests before, and disagreed on a cell whose
// geometry flag was false while its x values were set.
function hasCoords(cell) {
    const ps = (cell && cell.positions) || [];
    return !!(cell && cell.geometry) && ps.length > 0 && ps.every(p => isNum(p.x) && isNum(p.y));
}

// relationPairs is the picture's own pairing: each claimed position's paired
// position that is a position with no claim of its own.
function relationPairs(cell) {
    const ps = (cell && cell.positions) || [];
    const isPos = new Set(ps.map(p => p.core_node_name));
    const claimed = new Set(ps.filter(p => p.claim && p.claim.swap_mode).map(p => p.core_node_name));
    const out = {};
    for (const p of ps) {
        const c = p.claim;
        if (!c || !c.swap_mode) continue;
        for (const n of [c.paired_core_node]) {
            if (!n || !isPos.has(n) || claimed.has(n)) continue;
            out[n] = out[n] || [];
            if (out[n].indexOf(p.core_node_name) < 0) out[n].push(p.core_node_name);
        }
    }
    return out;
}

// offMapSentence says which positions put the cell on the fallback.
function offMapSentence(positions) {
    const off = positions.filter(p => !(isNum(p.x) && isNum(p.y))).map(p => p.core_node_name);
    if (!off.length || off.length === positions.length) return 'Shown in order: this cell is not on the plant map.';
    if (off.length === 1) return 'Shown in order: ' + off[0] + ' is not on the plant map.';
    const named = off.length > 3 ? off.slice(0, 2).concat([(off.length - 2) + ' more']) : off;
    return 'Shown in order: ' + named.slice(0, -1).join(', ') + ' and ' + named[named.length - 1] +
        ' are not on the plant map.';
}

function relationLayout(cell, opts) {
    const positions = ((cell && cell.positions) || []).filter(p => p && p.core_node_name);
    const out = { cells: {}, ncols: 0, nrows: 0, band: [], fallback: '', turned: false };
    if (!positions.length) return out;
    if (!hasCoords(cell)) { out.fallback = offMapSentence(positions); return out; }
    const pts = positions.map(p => ({ n: p.core_node_name, x: p.x, y: p.y }));

    // (b) the cuts, widest first; equal weights cut x first, then west/south first.
    const gapsOf = (vals, axis) => {
        const v = [...new Set(vals)].sort((a, b) => a - b);
        const g = [];
        for (let i = 1; i < v.length; i++) g.push({ axis: axis, at: (v[i - 1] + v[i]) / 2, size: v[i] - v[i - 1] });
        return g;
    };
    const weight = g => (g.axis === 'y' ? ROW_BIAS : 1) * g.size;
    const gaps = gapsOf(pts.map(p => p.x), 'x').concat(gapsOf(pts.map(p => p.y), 'y'))
        .sort((a, b) => weight(b) - weight(a) || (a.axis === b.axis ? a.at - b.at : (a.axis === 'x' ? -1 : 1)));
    const cutX = [], cutY = [];
    const place = () => {
        const cells = {};
        for (const p of pts) cells[p.n] = { c: cutX.filter(v => v < p.x).length, r: cutY.filter(v => v > p.y).length };
        return cells;
    };
    const clash = cells => {
        const seen = {};
        for (const p of pts) {
            const k = cells[p.n].c + ',' + cells[p.n].r;
            if (seen[k]) return [seen[k], p.n];
            seen[k] = p.n;
        }
        return null;
    };
    let cells = place();
    for (const g of gaps) {
        if (!clash(cells)) break;
        (g.axis === 'x' ? cutX : cutY).push(g.at);
        cells = place();
    }
    const point = clash(cells);
    if (point) {
        out.fallback = 'Shown in order: ' + point[0] + ' and ' + point[1] + ' stand on one point of the plant map.';
        return out;
    }

    // (c) a spot alone in its column takes a row the others make.
    const perCol = {};
    for (const p of pts) perCol[cells[p.n].c] = (perCol[cells[p.n].c] || 0) + 1;
    const lone = p => perCol[cells[p.n].c] === 1;
    const lines = {};
    for (const p of pts) if (!lone(p)) (lines[cells[p.n].r] = lines[cells[p.n].r] || []).push(p.y);
    const rows = Object.keys(lines).map(Number).sort((a, b) => a - b)
        .map(r => ({ r: r, y: lines[r].reduce((a, b) => a + b, 0) / lines[r].length }));
    if (rows.length) {
        const mid = (rows.length - 1) / 2;
        for (const p of pts) {
            if (!lone(p)) continue;
            let k = 0;
            if (p.y <= rows[rows.length - 1].y) k = rows.length - 1;
            else if (p.y < rows[0].y) {
                const i = rows.findIndex((row, j) => j + 1 < rows.length && p.y <= row.y && p.y >= rows[j + 1].y);
                const f = (rows[i].y - p.y) / (rows[i].y - rows[i + 1].y);
                k = f > 0.3 && f < 0.7 ? (Math.abs(i - mid) <= Math.abs(i + 1 - mid) ? i : i + 1) : (f < 0.5 ? i : i + 1);
            }
            cells[p.n].r = rows[k].r;
        }
    }
    // ...and a deck whose pairing is known takes its press spot's row.
    const pairs = (opts && opts.pairs) || relationPairs(cell);
    for (const p of pts) {
        const presses = (pairs[p.n] || []).filter(n => n !== p.n && cells[n]);
        const rs = [...new Set(presses.map(n => cells[n].r))];
        if (rs.length !== 1) continue;
        const c = cells[p.n].c, to = rs[0];
        if (pts.some(q => q.n !== p.n && cells[q.n].c === c && cells[q.n].r === to)) continue;
        cells[p.n].r = to;
    }
    const used = [...new Set(pts.map(p => cells[p.n].r))].sort((a, b) => a - b);
    for (const p of pts) cells[p.n].r = used.indexOf(cells[p.n].r);
    out.ncols = cutX.length + 1;
    out.nrows = used.length;

    // (d) a line is one row, north on the left.
    const perRow = {};
    for (const p of pts) perRow[cells[p.n].r] = (perRow[cells[p.n].r] || 0) + 1;
    if (out.nrows > 1 && Object.keys(perRow).every(r => perRow[r] === 1)) {
        for (const p of pts) cells[p.n] = { c: cells[p.n].r, r: 0 };
        out.ncols = out.nrows;
        out.nrows = 1;
        out.turned = true;
    }
    out.cells = cells;

    // (e) the band.
    const isPos = new Set(pts.map(p => p.n));
    const seen = new Set();
    const usedLanes = [], offered = [];
    for (const s of (cell.staging || [])) {
        const n = s && s.core_node_name;
        if (!n || isPos.has(n) || seen.has(n)) continue;
        seen.add(n);
        const by = (s.serves || []).filter(x => cells[x]);
        if (by.length) usedLanes.push({ node: n, c: by.reduce((a, x) => a + cells[x].c, 0) / by.length });
        else offered.push(n);
    }
    usedLanes.sort((a, b) => a.c - b.c || (a.node < b.node ? -1 : a.node > b.node ? 1 : 0));
    offered.sort();
    let last = -Infinity;
    const put = (node, c, isOffered) => {
        last = Math.max(c, last + LANE_MIN);
        out.band.push({ node: node, c: Math.round(last * 100) / 100, offered: isOffered });
    };
    for (const l of usedLanes) put(l.node, l.c, false);
    for (const n of offered) put(n, out.band.length ? last + LANE_MIN : 0, true);
    return out;
}

// ── robot drives via ─────────────────────────────────────────────────────────
//
// THE KEY-ROUTE WALK, which only the desktop's picker asks. A position's key
// route is picked from the LM points along its supply path. The desktop's
// picker had filtered the routing set for `role === 'waypoint'` — a role the
// schema forbids on purpose (domain/routing_set.go: "'waypoint' is deliberately
// not a role. A key route is ordered and validated against the vendor map, not
// against this list") — so it offered nothing until it read this walk. The
// station hands in no route model, so this offers it nothing; its strip names
// the key route a flow already has.
//
// THE WAY IS THE SHARED ROUTE MODEL's (lead decision D9, shared/scene-net.js
// sceneRoute): the stored rows in the direction a robot may drive them, each
// weighed by the distance driven along it (the arc on a curved row, the chord
// on a straight one), an end that is no vertex snapped to the nearest one by
// place. This walk used to add every row both ways and weigh the Edge's `len`,
// which is the chord, so it could offer points on a way no robot drives: a
// one-way lane run backwards, or a bowed aisle taken for shorter than it is.

// viaWaypoints is the LM points along this position's shortest supply path,
// from the first member of its source group, evenly spaced, at most four.
// Empty with no route model or no way there: a waypoint list invented without
// a map is a route the robot cannot drive, and the row then offers "shortest
// way" alone.
function viaWaypoints(state, node) {
    const c = state.cells[node];
    if (!c || !state.route) return [];
    const target = c.mode === 'two_robot_press_index' ? (c.paired || node)
        : (c.mode === 'two_robot' ? (c.staging || node) : node);
    const src = ((state.groups || {})[c.source] || [])[0];
    if (!src) return [];
    const path = state.route(src, target);
    if (!path) return [];
    const lms = [];
    for (const n of path) if (/^LM/.test(n)) lms.push(n);
    const step = Math.max(1, Math.floor(lms.length / 4));
    return lms.filter((_, i) => i % step === 0).slice(0, 4);
}

// ── the bottom bar ───────────────────────────────────────────────────────────
// SETUP_CHECK is the server's word on the setup check's note (domain
// FindingSetupCheck): each swap will wait for a person, so the bar draws it
// apart, in its warning style, and not in the note line (brief J decision 5).
// setupNotes is those notes' sentences, for the surfaces that draw the bar.
const SETUP_CHECK = 'setup_check';
function setupNotes(state) {
    return findings(state).filter(f => f.check === SETUP_CHECK).map(f => f.message);
}

// START_CHECK is the server's word on an error START refuses and the save
// does not (domain FindingStartCheck): a position the planner cannot plan
// from the running style. The bar still counts it, so the station's Save and
// start stays blocked on it. saveRefusals is every error but those, which is
// what the desktop's Save waits on: it refused saves the server takes (round
// 11's finding).
const START_CHECK = 'start';
function saveRefusals(state) {
    return findings(state).filter(f => f.severity !== 'warning' && f.check !== START_CHECK);
}

function bar(state) {
    const fs = findings(state);
    // THE BAR BLOCKS ON ERRORS AND NAMES WARNINGS WITHOUT BLOCKING. The
    // findings list carries both severities (the shared-staging warning rides
    // beside the errors, the way the server's membership check does), and a
    // warning is advice: `2 things to fix` over a saveable flow was the bar
    // refusing a save the engine allows. Warnings reach the engineer as the
    // blocked arm's trailing sentence — or as the ok arm's, when nothing is
    // actually wrong — all but the setup check's, which the surfaces draw
    // apart (SETUP_CHECK, setupNotes).
    const errors = fs.filter(f => f.severity !== 'warning');
    const warnings = fs.filter(f => f.severity === 'warning' && f.check !== SETUP_CHECK);
    const warningLine = warnings.length
        ? ' · note: ' + warnings.map(w => w.message).join('; ') : '';
    const active = activeCells(state);
    if (!active.length && !fs.length) {
        return {
            heading: 'Nothing in the flow yet',
            detail: 'Tap a position to add it, or pick a flow above',
            tone: 'empty',
            button: { label: 'Save and start', enabled: false },
        };
    }
    if (errors.length) {
        const first = errors[0];
        return {
            // The detail below is the first finding only, so the heading says
            // so when there are more.
            heading: errors.length + ' to fix' + (errors.length > 1 ? ' · showing the first' : ''),
            detail: first.message + (first.detail ? ' — ' + first.detail : '') + warningLine,
            tone: 'blocked',
            button: { label: 'Fix the flow to continue', enabled: false },
        };
    }
    // A PREVIEW THAT FIRES NO ORDERS IS NOT AN OK PREVIEW. The seam answers 400
    // with the same body shape when the flow plans nothing, and the refusals it
    // cannot plan around (Core unavailable for a press-index bin type, say)
    // answer 400 with `error` alone. Either way there is nothing to start, and
    // saying "Preview OK · 0 orders" over an enabled button is the composer
    // offering to start a changeover that would move no material.
    const pv = state.preview;
    // THE RUNNING STYLE IS SAVEABLE AND NOT PREVIEWED (owner ruling R3,
    // 2026-09-12). The engine writes its rows and starts nothing; the runtime
    // reads them on its next trip. There is no changeover to plan, so there is
    // no order count, and the bar says both halves of that rather than
    // borrowing the blocked arm's `0 orders` - which would be the composer
    // refusing a save the engine allows.
    // ON THE NEXT TRIP, NOT AT THE NEXT CHANGEOVER. This said changeover, and
    // the comment directly above it already said otherwise — "the runtime
    // reads them on its next trip" — so the bar was contradicting its own
    // reason on screen. The engine's ruling is explicit (flow_compose.go,
    // refuseRunningPositionMove): "SOURCES, DESTINATIONS AND ROUTES SAVE
    // FREELY MID-RUN, and take effect on the next trip. Every runtime reader
    // of the running style's flow resolves its claim at the moment it needs
    // one ... None of them caches."
    //
    // THE SWAP MODE IS ONE OF THOSE FIELDS. The produce tick, the release tap
    // and the request-empty path all read claim.SwapMode off a claim they
    // loaded for that operation (operator_produce.go's loadActiveNode,
    // release_commit.go, operator_bin_ops.go), so changing how a position
    // swaps changes how the next swap runs. Telling an engineer it waits for a
    // changeover is telling them to start one they do not need.
    //
    // The ONE edit that must wait is moving a position on or off the running
    // style, and that is refused outright with its own sentence naming the
    // position — so this heading never covered it either.
    if (pv && pv.running) {
        return {
            heading: 'running — saved changes take effect on the next trip',
            detail: 'not previewed while running · an order already on its way finishes as planned' + warningLine,
            tone: 'ok',
            button: { label: 'Save style', enabled: !state.previewStale },
        };
    }
    // ALREADY DONE IS NOT "CHANGES NOTHING". A changeover planned again after a
    // cancel can find every changing node already holding the new part: no
    // order fires, and the style still has to flip at cutover. The server says
    // which nodes (already_done) and answers it as a preview, not a refusal.
    const allDone = !!(pv && pv.orderCount === 0 && pv.alreadyDone && pv.alreadyDone.length);
    if (pv && (pv.error || (pv.orderCount === 0 && !allDone))) {
        return {
            heading: pv.error || 'This flow fires no orders',
            detail: (pv.error
                ? 'Check the flow, or ask an engineer if this needs Core.'
                : 'Nothing would move. Check the parts and the positions.') + warningLine,
            tone: 'blocked',
            button: { label: 'Fix the flow to continue', enabled: false },
        };
    }
    const orders = pv ? pv.orderCount : 0;
    const d = dockNotes(state);
    const via = [...new Set(active.flatMap(([, c]) => c.keyRoute || []))];
    // F3: the claim's names, here too. It read `Empties in X · old bins to Y ·
    // supply via Z` — three invented phrases for three fields that have names.
    let detail = 'Inbound source ' + d.in.group + ' · outbound destination ' + d.out.group +
        (via.length ? ' · key route ' + via.join(', ') : '');
    if (pv && pv.preflight && pv.preflight.state === 'unchecked') {
        detail = 'Inventory not checked — Core is unreachable';
    }
    if (pv && pv.alreadyDone && pv.alreadyDone.length) {
        detail = 'Already has the new part: ' + pv.alreadyDone.join(', ') + ' · ' + detail;
    }
    return {
        // NO ROBOT COUNT (owner ruling R1, 2026-09-12). It read `· 2 robots`,
        // counted off the choreography's roles, and a preview cannot know how
        // many AMRs the fleet will send: a two-role flow can be driven by one
        // robot making both trips, and six orders can be spread over five. The
        // roles are still named where they mean something — the picture's
        // legend, the order rows, the started screen's sentence — and the bar
        // says the one number it can stand behind.
        heading: 'Preview OK · ' + orders + (orders === 1 ? ' order' : ' orders'),
        detail: detail + warningLine,
        tone: 'ok',
        button: {
            label: 'Save and start',
            enabled: !state.previewStale && !!pv,
        },
    };
}

// ── the ORDERS sentences (U10 P1, ruled R2 on 09-12) ─────────────────────────
//
// ONE SHAPE FOR EVERY ROBOT: `Robot N · from → to · what`, the robot's name in
// the robot's colour and nothing else coloured. The HMI's S9 and the desktop's
// confirm both read this, so an operator and an engineer checking the same
// changeover read the same sentences.
//
//   Robot 1 · Supermarket Empty Totes → PLN_02 · PIA27
//   Robot 2 · PLN_03 → Supermarket Area
//
// WHAT IT REPLACED, and why. S9 said `Robot 1 · brings the new bin to PLN_02`
// and `Robot 2 · takes the old bin from PLN_01` — a verb phrase per order type,
// each naming ONE end of a move. An operator standing at the press checking
// whether the robots are about to do the right thing needs both ends: where
// the bin comes from is the half that says whether the right supermarket was
// picked, and it was the half that was missing.
//
// THE PRESS'S OWN INDEX GETS NO ROW. On a two-robot press index the press
// itself advances the bin from the back position to the line, and no robot
// drives that leg. The heading says ORDERS, an index is not one, and a row for
// it under that heading is a row claiming a robot will do something it will
// not. (It is still drawn on the PICTURE, where the heading is the press.)
function orderSentences(state) {
    const pv = state.preview;
    if (!pv || !pv.actions) return [];
    const out = [];
    for (const a of pv.actions) {
        // SupplyOrder is Robot 1 and EvacOrder is Robot 2, positionally, which
        // is what the planner means by the names (changeover/plan.go): they
        // describe what the order does, not which side of a pair it is on. A
        // single-robot mode fills one of them and the row then says Robot 1
        // for a supply and Robot 2 for an evac, which is how the picture's
        // legend colours them too.
        for (const [spec, robot] of [[a.supply_order, 1], [a.evac_order, 2]]) {
            if (!spec) continue;
            if (spec.hold && spec.hold.at) {
                out.push(...heldRows(a, spec, robot));
                continue;
            }
            const from = spec.from || '';
            const to = spec.to || spec.delivery_node || a.core_node_name || '';
            // A LEG WITH ONLY ONE END IS NOT A SENTENCE. Rather than print
            // `→ PLN_02` and let the operator guess, the row is left out and
            // the order count in the bar still says how many there are.
            if (!from || !to) continue;
            out.push({
                robot: robot,
                // role is what the order does, whatever robot number the row
                // shows: a reader asking which orders take bins off asks this.
                role: robot === 1 ? 'supply' : 'evac',
                from: from,
                to: to,
                // The new bin is named by its part; the old one has no part to
                // name, because what comes out is whatever is in there.
                //
                // NO BIN WORD (owner ruling R2). It read `PIA27 tote` and
                // `old tote`, with the word resolved from the style's payload
                // catalog. What the trip carries is said by the PART when
                // there is one to name, and by nothing when there is not: an
                // evacuation takes out whatever is in there, which is why the
                // row for it is `Robot 2 · PLN_03 → Supermarket Area` and
                // stops there.
                what: robot === 1 ? (spec.payload_code ? shortPart(spec.payload_code) : '') : '',
                node: a.core_node_name || '',
            });
        }
    }
    return out;
}

// heldRows is a tool change's held order as rows (owner, sixth answers,
// 2026-11-28, item 7), read off the preview's hold (changeover.PreviewSpec.Hold,
// which the server reads off the order's own steps): the old bin off the
// position to where it is cleared (role evac), when the order lifts one first;
// then the new bin from where it is lifted to the position (role supply), with
// where it waits until Tooling done (hold: at, atSource). A bin lifted off the
// position it comes back to steps out and back (role back, via its staging).
// Every row of a held order is held: no Release waits for it. The order's own
// from and to are its first lift and its last set-down, the position itself on
// a clearing leg, and are not the trip.
function heldRows(a, spec, robot) {
    const h = spec.hold;
    const node = a.core_node_name || '';
    const to = spec.to || spec.delivery_node || node;
    const from = h.from || spec.from || '';
    const hold = { at: h.at, atSource: !!h.at_source };
    const rows = [];
    if (h.cleared_to && spec.from) {
        rows.push({ robot: robot, role: 'evac', from: spec.from, to: h.cleared_to, what: '', node: node, held: true });
    }
    if (!from || !to) return rows;
    if (from === to) {
        rows.push({ robot: robot, role: 'back', from: from, to: to, via: h.at, what: '', node: node, hold: hold, held: true });
        return rows;
    }
    rows.push({
        robot: robot, role: 'supply', from: from, to: to,
        what: robot === 1 ? (spec.payload_code ? shortPart(spec.payload_code) : '') : '',
        node: node, hold: hold, held: true,
    });
    return rows;
}

// orderTrip is what the robot does: `PLN_03 → Supermarket Area`, and the part
// after it when there is one.
//
// `· what` ONLY WHEN THERE IS ONE, and THIS is where that rule lives. A supply
// trip names the part it carries; an evacuation takes out whatever is in there
// and the sentence stops (owner ruling R2, 2026-09-12 — the bin word it used
// to end on is gone). The confirm sheet built the same string from the fields
// and printed a trailing separator with nothing after it —
// `PLN_03 → Supermarket Area ·` — which is what one rule in two places looks
// like from the floor.
function orderTrip(o) {
    // A bin out and back names the place it steps out to (heldRows).
    const trip = o.via ? o.from + ' → ' + o.via + ' → ' + o.to : o.from + ' → ' + o.to;
    return o.what ? trip + ' · ' + o.what : trip;
}

// ── presets: the shape, and what an apply would change (U10) ─────────────────

// presetCells turns a preset's shape — the server's array of FlowCells, or the
// composer block's map keyed by position — into the model's own cell shape,
// keyed by position. One reader for both, because the strip card and the
// Presets tab are handed the same shape by two different reads.
function presetCells(preset) {
    const out = {};
    if (!preset) return out;
    const src = preset.cells || preset.shape || [];
    const rows = Array.isArray(src) ? src : Object.keys(src).map(n => Object.assign({ core_node_name: n }, src[n]));
    for (const r of rows) {
        const n = r.core_node_name || r.node || '';
        if (!n) continue;
        // Either spelling: the wire's snake_case FlowCell, or a cell already in
        // the model's words (what the composer block's `presets` carries).
        out[n] = {
            mode: r.swap_mode || r.mode || null,
            role: r.role || '',
            part: null,                       // a preset carries none, by construction
            source: r.inbound_source || r.source || '',
            dest: r.outbound_destination || r.dest || '',
            staging: r.inbound_staging || r.staging || '',
            parkOld: r.outbound_staging || r.parkOld || '',
            paired: r.paired_core_node || r.paired || '',
            partialDest: r.partial_destination || r.partialDest || '',
            evacNodes: (r.changeover_evac_nodes || r.evacNodes || []).slice(),
            pairedStaging: r.changeover_paired_staging || r.pairedStaging || '',
            keyRoute: (r.key_route || r.keyRoute || []).slice(),
        };
    }
    return out;
}

// ── the Spots step (spots v0, 2026-10-22) ────────────────────────────────────
//
// THE CARD SAYS WHERE EACH PLACE MAY GO; THIS ONLY LOOKS IT UP. A recipe
// card's `spots` (domain.RecipeSpots) gives each place of the recipe — a spot,
// an on-deck spot, a lane — its job and its targets, decided
// once in Go from the engineer's recipes, and the mint refuses anything else.
// The screen keeps its moves as recipe node → node, and its pre-fill is the
// card's last_moves as shipped (already filtered by the same rule), on the
// HMI and the desktop alike.
//
// A RECIPE WITH GROUPS ships two more lookups (recipe groups, 2026-10-24;
// SYNTH round 2 row 8): an attached place — any place with `at`, whatever its
// job (a sequential pair's B side keeps job "spot") — has at[stand], the
// nodes it may stand on while its spot stands there; a spot has
// carry[target], the attached moves its move to target brings, so an
// on-deck spot follows its spot. A spot's targets stay fixed against the
// recipe's layout; what an attached place may take moves with its spot.

// spotAt is the recipe place standing at a node after the moves, or null.
function spotAt(card, moves, node) {
    for (const s of (card && card.spots) || []) {
        if ((moves[s.node] || s.node) === node) return s;
    }
    return null;
}

// spotsLit is where the selected place (a recipe node) may move now, less
// the node it stands on and any node another place stands on: a spot's
// targets; an attached place's list at the stand its spot stands on now.
function spotsLit(card, moves, selected) {
    const spots = (card && card.spots) || [];
    const s = spots.find(x => x.node === selected);
    if (!s) return [];
    const here = moves[s.node] || s.node;
    const taken = new Set(spots.filter(x => x.node !== s.node).map(x => moves[x.node] || x.node));
    const offer = s.at ? s.at[moves[s.of] || s.of] : s.targets;
    return (offer || []).filter(n => n !== here && !taken.has(n));
}

// spotsMove is the moves after one place goes to `to` (its own node puts it
// back). A spot's attached places follow it to the new stand: one already on
// that stand's list stays; one the card carries goes where carry[to] says;
// one whose own node is on the list and that stands elsewhere goes back. An
// attached place moves alone.
function spotsMove(card, moves, node, to) {
    const spots = (card && card.spots) || [];
    const next = Object.assign({}, moves);
    const put = (n, v) => { if (v === n) delete next[n]; else next[n] = v; };
    put(node, to);
    const s = spots.find(x => x.node === node);
    if (!s || s.at) return next;
    const carry = (s.carry || {})[to] || {};
    for (const a of spots) {
        if (!a.at || a.of !== node) continue;
        const list = a.at[to] || [];
        if (list.indexOf(next[a.node] || a.node) >= 0) continue;
        if (carry[a.node]) put(a.node, carry[a.node]);
        else if (list.indexOf(a.node) >= 0) delete next[a.node];
    }
    return next;
}

// spotsTap is one tap on the Spots step, returning the moves and the selection
// after it:
//
//   - nothing selected: a place of the recipe selects that place (its own
//     job: the on-deck card selects the on-deck spot, never its press);
//   - the selected place again clears the selection;
//   - a lit node moves the selected place there, and its own node puts it
//     back (no move) — a spot taking its attached places along (spotsMove);
//   - another place of the recipe selects that one instead — nothing swaps;
//   - anything else moves nothing and keeps the selection, so the lit nodes
//     stay lit.
//
// `skip` is the places a tap passes over (the station passes spotsInert:
// an on-deck spot with nowhere to go selects nothing there). The desktop
// passes none.
function spotsTap(card, moves, selected, node, skip) {
    const next = Object.assign({}, moves);
    let at = spotAt(card, moves, node);
    if (at && (skip || []).indexOf(at.node) >= 0) at = null;
    if (!selected) return { moves: next, selected: at ? at.node : '' };
    if (at && at.node === selected) return { moves: next, selected: '' };
    if (spotsLit(card, moves, selected).indexOf(node) >= 0) {
        return { moves: spotsMove(card, moves, selected, node), selected: '' };
    }
    return { moves: next, selected: at ? at.node : selected };
}

// spotsChips is the Spots step's chips: one per place that stands somewhere
// other than where it stood when the step opened, {node, from, to, follow}.
// `opened` is the moves the step opened on (the card's pre-fill); absent, the
// recipe's own nodes. So nothing moved is no chip, and a chip reads from where
// the part was to where it is. An attached place that had to leave because its
// spot did (where it opened is not on its spot's list at the spot's new stand)
// rides in that spot's chip (`follow`) rather than having one of its own.
function spotsChips(card, moves, opened) {
    const base = opened || {};
    const spots = (card && card.spots) || [];
    const now = n => moves[n] || n;
    const was = n => base[n] || n;
    const moved = n => now(n) !== was(n);
    const follows = {};
    const folded = new Set();
    for (const s of spots) {
        if (s.at || !moved(s.node)) continue;
        follows[s.node] = spots.filter(a => a.at && a.of === s.node && moved(a.node) &&
            (a.at[now(s.node)] || []).indexOf(was(a.node)) < 0).map(a => a.node);
        follows[s.node].forEach(n => folded.add(n));
    }
    return [...new Set(Object.keys(moves).concat(Object.keys(base)))].filter(n => moved(n) && !folded.has(n))
        .map(n => ({ node: n, from: was(n), to: now(n), follow: follows[n] || [] }));
}

// spotsUnmove is a chip's ✕, an undo: the place back where it stood when the
// step opened, with the places that rode in its chip, and the chip gone. If
// another place has taken that stand since, the ✕ moves nothing.
function spotsUnmove(card, moves, node, opened) {
    const base = opened || {};
    const chip = spotsChips(card, moves, base).find(c => c.node === node);
    const next = Object.assign({}, moves);
    if (!chip) return next;
    const back = [node].concat(chip.follow);
    const taken = new Set(((card && card.spots) || []).filter(s => back.indexOf(s.node) < 0)
        .map(s => moves[s.node] || s.node));
    if (back.some(n => taken.has(base[n] || n))) return next;
    for (const n of back) {
        if (base[n] && base[n] !== n) next[n] = base[n];
        else delete next[n];
    }
    return next;
}

// spotsInert is the on-deck spots the Spots step leaves alone: an on-deck
// place with nowhere to go from the stand its spot stands on now (spotsLit is
// empty). On the station's Spots step a tap does not select one (spotsTap's
// skip) and the screen does not draw it full. Where an on-deck spot can move,
// it is a place like any other.
function spotsInert(card, moves) {
    return ((card && card.spots) || []).filter(s => s.job === 'on_deck' && !spotsLit(card, moves, s.node).length)
        .map(s => s.node);
}

// spotsPicture is what a recipe screen asks the cell picture for
// (renderFlowPicture's targets, active, tags and pairs; SYNTH round 2 row 18):
//
//   - active: where every place of the card stands after the moves — the
//     recipe's own five nodes, renamed — and what the selected place may take;
//     the rest of the cell fades;
//   - tags: a group's L/R letter on the cards its spots stand on, and on the
//     spots the selected spot may take; an on-deck spot or a lane
//     carries none (the mock: its card already names its spot);
//   - pairs: the deck rule's pairing from the state the step opens on — the
//     recipe with the card's pre-fill — and, on a grouped card, every stand
//     each on-deck place's at names, so the grid holds still while
//     the operator moves things (the lead's D11).
function spotsPicture(card, moves, selected) {
    const spots = (card && card.spots) || [];
    const at = n => moves[n] || n;
    const targets = selected ? spotsLit(card, moves, selected) : [];
    const active = [...new Set(spots.map(s => at(s.node)).concat(targets))];
    const tags = {};
    const groups = (card && card.groups) || [];
    const tag = name => ({ letter: String(name).charAt(0), group: Math.max(1, groups.findIndex(g => g.name === name) + 1) });
    for (const s of spots) if (s.group && s.job === 'spot') tags[at(s.node)] = tag(s.group);
    const sel = spots.find(s => s.node === selected);
    if (sel && sel.group && sel.job === 'spot') for (const n of targets) tags[n] = tag(sel.group);
    return { targets: targets, active: active, tags: tags, pairs: spotsPairs(card) };
}

// spotsPairs is spotsPicture's pairing: {deck: [press, ...]}, read as the
// layout's own claims-pairing reads a picture (a paired node that is no row of
// its own), over the recipe with its pre-fill.
function spotsPairs(card) {
    const lm = (card && card.last_moves) || {};
    const at = n => lm[n] || n;
    const cells = (card && card.cells) || {};
    const out = {};
    const add = (deck, press) => {
        if (!deck || !press || deck === press) return;
        out[deck] = out[deck] || [];
        if (out[deck].indexOf(press) < 0) out[deck].push(press);
    };
    for (const n of Object.keys(cells)) {
        const c = cells[n];
        const head = c.core_node_name || n;
        const f = c.paired_core_node;
        if (f && !cells[f]) add(at(f), at(head));
    }
    for (const s of (card && card.spots) || []) {
        if (!s.at || s.job !== 'on_deck') continue;
        for (const stand of Object.keys(s.at)) add(at(s.node), stand);
    }
    return out;
}

// presetMoved is the preset with its cells' nodes renamed by moves (recipe
// node → node): the shape the pick step suggests, in the composer block's
// cells map, for applyPreset and shapeDiff to read like any preset.
function presetMoved(preset, moves) {
    if (!preset || !moves || !Object.keys(moves).length) return preset;
    const r = n => (n && moves[n]) || n;
    const cells = {};
    const src = preset.cells || preset.shape || [];
    const rows = Array.isArray(src) ? src : Object.keys(src).map(n => Object.assign({ core_node_name: n }, src[n]));
    for (const row of rows) {
        const c = Object.assign({}, row);
        const n = r(c.core_node_name || c.node || '');
        c.core_node_name = n;
        for (const k of ['paired_core_node', 'inbound_staging', 'outbound_staging']) {
            if (c[k]) c[k] = r(c[k]);
        }
        cells[n] = c;
    }
    return Object.assign({}, preset, { cells: cells, shape: undefined });
}

// shapeDiff says what applying a shape would change, in the words D1 heads its
// columns with: `[{node, label, from, to}]`, in position order then field order.
//
// THE APPLY MODAL SHOWS THIS BEFORE IT SHOWS A SAVE. An engineer ticking eight
// parts is agreeing to eight writes, and "apply" is not a description of a
// write — `PLN_04 · old bins to: Supermarket Area → Empty Tote Return` is.
//
// It is the same comparison domain.CompareFlowShape makes, over the same
// fields in the same order (SHAPE_FIELDS, held to Go by
// TestShapeFieldsMatchTheModel). A position one side names and the other
// does not is reported as the whole position arriving or leaving, because that
// is what it is — not as each of its fields going blank.
function shapeDiff(state, preset) {
    const want = presetCells(preset);
    const out = [];
    const names = [];
    for (const p of state.positions) {
        const n = p.core_node_name;
        const live = state.cells[n] && state.cells[n].on;
        if (live || want[n]) names.push(n);
    }
    // A POSITION THE SHAPE NAMES AND THIS CELL DOES NOT HAVE IS A LINE IN THE
    // DIFF (SYNTH §3 B4). The loop above walks the PICTURE's positions, so such
    // a cell was invisible here — the modal showed a tidy list of what would
    // change and applied something smaller, with nothing saying which half was
    // dropped. It is worded as the event, like the other whole-position lines.
    for (const n of droppedPresetCells(state, want)) {
        out.push({ node: n, label: 'not a position of this cell — it will be skipped', whole: true });
    }
    for (const n of names) {
        const to = want[n];
        const from = (state.cells[n] && state.cells[n].on) ? state.cells[n] : null;
        // A WHOLE POSITION ARRIVING OR LEAVING IS ONE LINE, not eleven fields
        // each going blank, and it is worded as the event rather than as a
        // from-to pair: "PLN_01 · added to the flow" reads, where "PLN_01 ·
        // the position: not in the flow -> added" is the same fact spelled as
        // a field change, which it is not.
        if (!from) { out.push({ node: n, label: 'added to the flow', whole: true }); continue; }
        if (!to) { out.push({ node: n, label: 'removed from the flow', whole: true }); continue; }
        for (const f of SHAPE_FIELDS) {
            const a = f.of(from), b = f.of(to);
            if (a === b) continue;
            out.push({ node: n, label: fieldWord(state, f.field), from: a || '—', to: b || '—' });
        }
    }
    return out;
}

// ── a role with nothing to offer says why ────────────────────────────────────
//
// NEVER A HEADING OVER NOTHING (owner ruling, Amendment A 2026-09-16).
//
// The composer offers a process only its routing set, so a process with no
// enabled rows in a role gets a heading and no chips. An engineer at
// Hopkinsville read four of those — inbound staging, outbound staging, inbound
// source, outbound destination — as the derivation being broken. It was not:
// the set was empty, and the card said nothing, which from where they stood is
// the same thing.
//
// TWO EMPTIES, TWO SENTENCES, because they have two different next actions. A
// role nobody has put names in needs names. A role whose names were found from
// the flows and never switched on needs a switch — and the second one is
// invisible from the card without the count the view now carries, which is why
// it carries it.
//
// HERE, AND NOT IN EITHER RENDERER. The station's cell card and the desktop's
// Flows pickers draw from the same composer response and would otherwise say
// this in two voices, or — as happened — in one and none.
const ROLE_WORD = {
    source: 'inbound source',
    staging: 'staging',
    destination: 'outbound destination',
};

// FIELD_ROLE maps a card row to the routing role its options come from. The
// two staging fields share one role, because the routing set has one.
const FIELD_ROLE = {
    inbound_source: 'source',
    outbound_destination: 'destination',
    inbound_staging: 'staging',
    outbound_staging: 'staging',
};

function routingRoleOf(field) { return FIELD_ROLE[field] || ''; }

// ── the one field that is not a routing role, and its own two empties ────────
//
// PAIRED IS EMPTY FOR A DIFFERENT REASON AND NEEDS A DIFFERENT SENTENCE
// (2026-09-16). Amendment A gave every routing role a sentence and left
// paired_core_node silent on purpose, because its options are the press's OWN
// POSITIONS and "add them in Settings › Routing" would be false about them. The
// silence was worse than the wrong words.
//
// At Hopkinsville the 4x2's five positions are ALL kind `front` — a position
// becomes `back` only when some live claim of the process names it as a pair or
// a staging slot (domain.BackPositionNames), and nothing on that cell ever
// has — so a 2-robot index has NO back position to be offered, while flowspec marks paired_core_node REQUIRED for that mode. The
// operator picked the choreography and got the heading of the one field that
// blocks the save, with nothing under it, no sentence and no fix-it.
//
// TWO CHOREOGRAPHIES PAIR AND THEY PAIR WITH DIFFERENT THINGS, so they get
// different sentences: a press index pairs with a BACK position (which is why
// a fresh one takes the free back position, ensurePartner), and Sequential A/B flips
// between two positions of any kind.
//
// THE NEXT ACTION IS ANOTHER POSITION. The desktop's Flows picker, the one
// place a flow is drawn since the station's composer went (681a912c), offers
// the backs AND the other positions for a pair (processes-desktop's optionsFor,
// its `partnering` branch), so this sentence is read only on a cell with no
// other position at all: add one, or pick another choreography. That is the
// same shape as the routing sentences' "Settings › Routing" — the fact, then
// somewhere to go.
// THE WORD IS CELL, NOT PRESS (owner, 2026-09-17: "it could be a weld cell or
// some other process"). These three sentences are read by an operator standing
// at a 4x2 weld cell as often as at a press, and the code's own name for the
// thing they are about has always been CellPicture. The press-index mode keeps
// its own words: that one really is about a press indexing.
const PAIRED_NOTE = {
    two_robot_press_index: 'No back position on this cell — an ' + MODES.two_robot_press_index +
        ' pairs with one, and a position becomes a back position only when a flow names it. ' +
        'Add a second position to pair it with, or pick another choreography.',
    sequential: 'Only one position on this cell — ' + MODES.sequential +
        ' fills one side while the other runs, so it needs a second position to flip to.',
};

// pairedNote reads the choreography off the cell the card is open on. `node` is
// the position the panel passes; state.selected is the fallback, and it is the
// same node — the panel selects a position before it draws a row for it.
function pairedNote(state, node) {
    const c = ((state && state.cells) || {})[node || (state && state.selected)] || {};
    // A mode nobody has written words for still never draws a heading over
    // nothing. flowspec gives paired_core_node to exactly the two above; a
    // third would arrive here before anyone noticed it had no sentence.
    return PAIRED_NOTE[c.mode] || 'Nothing on this cell to pair this position with.';
}

// routingNote is the line under an empty row, or '' when the row has options.
//
// `offered` is how many the SCREEN can offer, which for staging is the routing
// rows plus the process's own back positions — a press that parks on its own
// back slot has staging without a routing row, and telling its operator the set
// is empty would be false.
//
// `node` is the position the row belongs to, and only paired_core_node reads
// it; the dock panel and the desktop's pickers have no position and pass none.

// How many switched-off names the sentence spells out before it counts the
// rest. Three fits the card's width and is enough to recognise a role by: an
// engineer who sees SLN_09 knows instantly whether the staging role holds
// staging lanes or, as they feared, supermarket slots.
const ROUTING_NOTE_NAMES = 3;

function routingNote(state, field, offered, node) {
    if (offered) return '';
    // The one card row whose options are positions rather than routing rows —
    // see PAIRED_NOTE. It is still not a routing role (routingRoleOf answers ''
    // for it) and the sentence must never send anyone to Settings › Routing to
    // look for a press position.
    if (field === 'paired_core_node') return pairedNote(state, node);
    const role = routingRoleOf(field);
    if (!role) return '';
    const word = ROLE_WORD[role] || role;
    const off = ((state.routingOff || {})[role] || []).slice();
    if (off.length) {
        // THE NAMES, BECAUSE A COUNT IS NOT CHECKABLE. This said "7 staging
        // nodes … switched off" and the first question off the floor was which
        // seven — the engineer was looking at supermarket locations and had no
        // way to tell from the card that the staging seven were SLN lanes and
        // the SMNs in front of them were the source and destination rows, a
        // different seven. Naming a few turns the sentence into something that
        // can be agreed with or disputed without leaving the screen.
        const shown = off.slice(0, ROUTING_NOTE_NAMES).join(', ');
        const rest = off.length - Math.min(off.length, ROUTING_NOTE_NAMES);
        // AGREEING IN NUMBER MATTERS ON A SHOP-FLOOR SCREEN: "turn them on"
        // over a count of one reads as a second thing the operator has not
        // found yet.
        return off.length + ' ' + word + ' node' + (off.length === 1 ? '' : 's') +
            ' found from your flows, switched off — ' + shown +
            (rest ? ' and ' + rest + ' more' : '') +
            '. Turn ' + (off.length === 1 ? 'it' : 'them') + ' on in Settings › Routing';
    }
    return 'No ' + word + ' nodes in this process’s routing set — add them in Settings › Routing';
}

// ── exported constants the render layer needs (it invents no copy) ───────────
function modeLabels() { return Object.assign({}, MODES); }
function fieldLabel(state, field) { return fieldWord(state, field); }

// ── the station's request bodies ─────────────────────────────────────────────
//
// BUILT HERE, NOT INLINE IN composer-render.js, so a Go test can send exactly
// what the station sends (www/handlers_flow_mint_test.go runs these under
// node). A pin written from a hand-built Go struct is a second copy of the
// body that agrees with the server by construction — error rows 11 and 12 of
// the pick-a-part brief.

// mintBody is POST /processes/{id}/flow/mint (and flow/preview's mint form):
// the engineer's recipe and the parts the operator picked, in tap order. The
// station sends codes only; the server places them (brief U3, R-M). overrides
// is the spots screen's moves, recipe node → the node it should use instead;
// absent when there are none. opts.split is One Part, Two Spots (the one part
// on both spots); opts.fresh is Set up new (do not reuse a style the
// parts already run in). Both are absent when false.
function mintBody(presetId, codes, stationId, overrides, opts) {
    const body = {
        preset_id: presetId,
        parts: (codes || []).map(code => ({ code: code })),
        station_id: stationId,
    };
    if (overrides && Object.keys(overrides).length) body.overrides = Object.assign({}, overrides);
    if (opts && opts.split) body.split = true;
    if (opts && opts.fresh) body.new = true;
    return body;
}

// savedBody opens a style the operator tapped: that style as it is,
// nothing resolved or minted.
function savedBody(styleId, stationId) {
    return { style_id: styleId, station_id: stationId };
}

// EXPORTED WITHOUT A GLOBAL LEXICAL NAME. Two classic scripts on one page
// share one global lexical environment, so a top-level `const api` in each is
// a redeclaration: the SECOND script dies before its last line and its global
// is never set. That is exactly what processes.html was doing —
// composer-model.js and desktop-bodies.js both declared `const api`, so
// window.DesktopBodies was undefined and every write button on the Processes
// page threw. The block is a function scope now, in both files, and
// www/classic_script_globals_test.go proves no page can make that mistake
// again.
(function () {
    const api = {
        init, reduce, toCells, takenOff, applyPreview,
        legs, dockNotes, cellRobots, cardLines, pictureCells, relationLayout, hasCoords, bar,
        findings, findingShort, cardFindings, NO_PARTNER, NO_STAGING, pickNote, stagingPair, pairRefusal, setupNotes,
        AT_SOURCE, TOOL_CHANGE_NOTES, toolChangePicks, carryOverPick,
        STAGING_READ, stagingRead, pickNone, markedHolds, stagingShown, stagingShownFor, shownCell, holdPicks, toolChangeOn,
        SETUP_CHECK, saveRefusals,
        modeLabels, rowColumns, fieldRequired, fieldLabel, shortPart, robotWords,
        partOffers, styleFacts,
        routingNote, routingRoleOf, stagingFieldUsed,
        presetCells, presetMoved, spotsLit, spotsTap, spotsChips, spotsUnmove, spotsInert, spotsPicture,
        shapeDiff, orderSentences, orderTrip, viaWaypoints,
        advancedFor, advancedShows, advancedSet, positionChoices,
        mintBody, savedBody,
    };

    if (typeof module !== 'undefined' && module.exports) module.exports = api;
    if (typeof window !== 'undefined') window.ComposerModel = api;
})();
