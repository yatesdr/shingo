// composer-model.js: the Flow Composer's pure model. No DOM, no fetch, no timers.
// Everything the operator does to a flow happens here: reduce(state, action)
// returns a new state, and the derived views (legs, glyphs, dockNotes,
// cardLines, bar, findings) read that state and nothing else; composer-render.js
// draws what these return and decides nothing. It is pure because toCells() is
// the wire the flow endpoints validate: composer-model.test.js asserts its exact
// FlowCell JSON against bytes Go's domain.Collapse generates, so a shape change
// on the server fails the JS. PIN: TestComposerModelCharacterization
//
// The flowspec is injected (init takes it), not fetched: flowspec-data.js is
// its one copy, held to Go by TestStationFlowspecFileMatchesGo.

'use strict';

// ── vocabulary ───────────────────────────────────────────────────────────────
// "Robot 1" / "Robot 2", not the short forms.
const MODES = {
    two_robot_press_index: 'Index Swap',
    two_robot: '2‑Robot Swap',
    single_robot: '1‑Robot Swap',
    sequential: 'Sequential A/B',
};

// NO_PARTNER is the partner pick's choice of none on Sequential A/B, beside
// the partner positions, and what a row with none says: a one-node line. It
// is no mode and no stored value (paired_core_node is blank),
// so it is said once, here, for every surface that offers or shows it.
const NO_PARTNER = 'No partner (one node)';

// NO_STAGING is the staging pick's choice of none on a 2‑Robot Swap: the robot
// waits under the new cart at its source; on a 1‑Robot Swap, both
// blank, the direct trip. No mode and no stored value
// either, and said here once, as NO_PARTNER.
const NO_STAGING = 'No staging';

// AT_SOURCE is a tool change's pick with nothing picked: the new bin waits at
// its source until Tooling done, where the robot waits under it
// (engine toolChangeHoldAt). No stored
// value: said here once, as NO_STAGING.
const AT_SOURCE = 'waits at source';

// TOOL_CHANGE_NOTES is what each pick of the Tool change setting does in a tool
// change, in one short phrase, printed once under the picks it is said of
// (toolChangeHolds, carryOverOut): `hold`, where a marked position's new bin
// waits (inbound staging, or the paired position's pick); `out`, where a
// carried-over bin steps out to (outbound staging); `in`, a hold pick a swap
// reads only in a tool change bringing its style in (STAGING_READ's
// tool_change), in the Tool change block of every style of a process with a
// tool change on (holdPicks).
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

// pickNote is the sentence under a pick whose none is a way to run (a 2‑Robot
// Swap's staging, a 1‑Robot Swap's two stagings, a Sequential A/B's partner),
// for the pick the cell holds, '' for any other mode or field. The Styles
// table's picker and the Setup tab's First style both read it, so they say it
// alike. sourceIs is what the source is when Core's node list says no robot can
// wait there ('a lane'): No staging from there is the save's refusal, said
// here too. A group is a place to wait: Core sends the wait to the member its
// pickup resolves. A 1‑Robot Swap's two share one line (pairRefusal).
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

// SHAPE_FIELDS is what a flow's shape is made of: the fields, with no words.
// What each is called comes from the generated flowspec block (fieldWord),
// domain/flowspec's fieldLabels, the table a server refusal words itself from
// too, so a field has one name on every screen. The part is not in it (a
// preset is a shape, not a part), nor is Advanced (a reorder point is a policy
// on a position, not a shape). domain.shapeFields names the same fields in the
// same order. PIN: TestShapeFieldsMatchTheModel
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

// CARDLINE: the two 12 px lines on a position card, by mode. The index line
// says which robot does the far trip (`Robot 1 supplies PLN_05`), not the bin
// it carries, which the card draws below by its part. A one-robot card says
// what the robot does, a line per spot the flow has set (`Robot 1 moves in ·
// Robot 1 clears old`), else the direct trip. Only the fields the mode has (a
// press index has paired_core_node alone, two_robot inbound_staging alone), so
// no line names a place the choreography does not read. Two lines is the
// ceiling: the part chip's rect starts at y=64 under lines at 43 and 57, so a
// mode gets two ' · ' segments, about 27 characters a line. The press index
// names the robot the swap sends (`a`, the cell's Advanced; absent is Robot 1).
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

// The four short texts, keyed by the claim field the server names: the short
// pill a card carries when a field is missing, each naming its field, since
// a pill an operator cannot map to a control is one they cannot act on.
const FINDING_SHORT = {
    swap_mode: 'how does it swap?',
    payload_code: 'which part?',
    inbound_staging: 'no inbound staging',
    outbound_destination: 'no outbound destination',
    unplaced_part: 'needs a position',
    preset_position_missing: 'shape needs a position this cell lacks',
    shared_staging: 'staging shared by several positions',
};

// ROW_COLUMNS: the two mode-dependent columns the desktop's positions table
// draws, and the fields each owns, both decided by one row of flowspec.
// Partner is the paired positions, Staging the parking spots: which position
// this one is paired with and where a bin is parked are two questions, and
// one column could edit only one field. Each chip is drawn when the flowspec
// row for this (role, mode) says the field is Used or Required, and absent
// when Forbidden or Unused. A chip's word is the claim's field name; in the
// Staging cell the heading says Staging, so a chip carries the direction alone
// (`Inbound PLN_02 · Outbound —`).
const ROW_COLUMNS = {
    // No per-mode word for a field that has a name: a
    // sequential's paired position read `A/B` and a press index's read
    // `Paired`, which is two names for `paired_core_node` — and `A/B` is the
    // choreography's name, which the Swaps chip beside it already carries.
    partner: [
        { key: 'paired', field: 'paired_core_node', label: {} },
    ],
    // AN INDEX SWAP'S PAIRED POSITION'S PICK IS A STAGING TOO: where its new
    // bin waits in a tool change bringing the style in, a hold pick beside the
    // own node's inbound staging. flowspec
    // forbids it on every swap with no second position, so only an Index Swap
    // row draws it.
    staging: [
        { key: 'staging', field: 'inbound_staging', label: {} },
        { key: 'parkOld', field: 'outbound_staging', label: {} },
        { key: 'pairedStaging', field: 'changeover_paired_staging', label: {} },
    ],
};

// The composer's cell fields, and the FlowCell key each one writes. Anything
// not in this map is carried through by Expand from the prior claim and is not
// the composer's to show.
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
    // change setting's pick); blank, its source.
    pairedStaging: 'changeover_paired_staging',
    keyRoute: 'key_route',
};

// ADVANCED: the columns the picture has no line for.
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

// deriveRole: the role is derived, and on the desktop also asked (a recipe
// carries the role the engineer gave each cell; the positions table's Role
// chip sets it). Five sources, in order: the prior claim on this node; the
// process's other styles' claims on this node; the majority role of this
// style's other claims; the majority of the process's claims; then consume.
// The node comes before the majorities, so a mixed-role cell's one produce
// position is not called consume by the majority on every new style. Consume
// is the floor for a process with no claims anywhere, where the server's
// validator answers before anything moves. PIN: TestComposerRolesDerivedThenSettable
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

// STAGING_FORBIDDEN: a staging its mode forbids does not use the node (a
// retired simple swap's value, which no leg reads). These are flowspec's
// Forbidden cells for the two staging columns by mode (the same for both
// roles), carried here because the station draws the picture before it loads
// flowspec-data.js and the read-only panel builds no state. A 2‑Robot Swap's
// and a Sequential A/B's outbound staging is not forbidden: the carry-over's
// Out and back reads it. PIN: TestJSUnits/operator-flow.surface.test.js
const STAGING_FORBIDDEN = {
    simple: ['inbound_staging', 'outbound_staging'],
};

function stagingFieldUsed(mode, field) {
    return (STAGING_FORBIDDEN[mode] || []).indexOf(field) < 0;
}

// STAGING_READ is what reads each staging field, by swap: flowspec's
// staging_read (domain/flowspec StagingReads), the one answer every setup
// screen asks before it shows a staging. `swap`: the swap's own pick;
// `tool_change`: read only by a tool change bringing the style in (a hold
// pick, said with TOOL_CHANGE_NOTES.in); `carry_over`: read only by the
// carry-over Out and back (every type's outbound staging but the 1‑Robot
// Swap's). Absent: nothing reads it. Carried here for the station's picture,
// as STAGING_FORBIDDEN is. PIN: TestComposerModelCharacterization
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

// stagingShown says whether a setup screen shows a cell's staging field, the
// one answer the Styles table, First style, the cell picture and the HMI
// composer ask: a field shows where it is relevant. Read by the type's own
// swap (staging_read swap: a 1‑Robot Swap's two, a 2‑Robot Swap's inbound):
// shown. A pick only a tool change reads shows only in the Advanced sheet's
// Tool change block (carryOverPick, holdPicks). Hidden is not cleared: the
// staging stays on the cell, toCells sends it, the save keeps it. A swap
// STAGING_READ has no row for keeps stagingFieldUsed's answer.
// stagingShownFor is the same answer by swap type, for a picture of claims.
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
    // Key by key, skipping null, not Object.assign: Go marshals an empty
    // []string as null (the field has no omitempty, as the modal may clear
    // the list), and a straight merge would put null over the default [] for
    // the first .map to throw on. Absent and null both mean the default.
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
        // The Staging column draws what the type's own swap reads: a
        // staging the carry-over alone reads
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
// style of the process, marked or not. A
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
// hands the model with each style's claims).
function toolChangeOn(state) {
    if (activeCells(state).some(([, c]) => (c.evacNodes || []).length > 0)) return true;
    return (state.processStyles || []).some(st => st.id !== state.styleId &&
        (st.claims || []).some(c => (c.changeover_evac_nodes || []).length > 0));
}

// carryOverPick is the outbound staging pick beside a tool change's
// carry-over, on every swap whose outbound staging nothing else reads
// (stagingRead's carry_over: an Index Swap, a 2‑Robot Swap and a Sequential
// A/B; a carried-over bin steps out there and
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

// markedHolds is the marking style's Tool change row: for each position the
// cell marks, its own pick (toolChangePicks' value, '' its source) and, for
// every other style of the process a tool change may bring in, where that
// position's new bin waits then, an incoming style's pick first. An answer is
// a staging node, 'source' (the robot waits under the bin where it is
// fetched), 'out_and_back:<node>' (a part that stays steps out there and back)
// or '' (no new bin comes: its part is kept, or the incoming style stands
// elsewhere). One answer with the planner's (engine toolChangeHoldAt):
// PIN: TestToolChangeHolds_TheMarkingRowAnswersAsThePlan, TestComposerModelCharacterization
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

// positionChoices is where a position may move: this station's own line
// positions, the same answer on the desktop and the HMI. A position is this
// station's when bound to the moving row's station (the cell picture's
// station_id) or to none (a back or staging slot the press shares); a node
// bound to another station of the process is not offered. Refused, as the
// flow already uses them: the row's own node, every other row, and every
// pair, staging and park any row names, this row's own included.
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
        // Two part lists: `parts` is what this style runs (its claimed
        // payloads and what the operator added), each one off a position
        // raising `unplaced_part` and blocking Start and Save; `palette` is
        // what the process may run (domain.ComposerData.Palette), the picker's
        // offer list, which says nothing about whether this flow is ready.
        parts: (opts.parts || []).slice(),
        palette: (opts.palette || []).slice(),
        // The parts taken off in this draft (removePart): the server reads a
        // part the stored flow runs and the draft places nowhere as lost
        // (domain.ValidateFlowPartsPlaced), so the preview and save name these
        // (takenOff) and the server leaves them out. Draft-scoped: never
        // stored, and a part put back on the flow leaves the list.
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
        // SHAPE is a recipe being drawn on the desktop: no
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
            // The pair the style already had wins: a position put back after a
            // remove returns to the back position it was paired with. With
            // none, a free back position is picked only for a swap that needs
            // one (an Index Swap, ensurePartner); a Sequential A/B partner is
            // the engineer's pick, and none is a one-node line.
            if (!cell.paired) {
                const prior = s.priorClaims[action.node];
                if (prior && prior.paired_core_node) cell.paired = prior.paired_core_node;
            }
            // NOTHING THE SWAP FORBIDS IS KEPT, as a swap change does: a back
            // handed to a 1-Robot Swap row is a partner the save refuses, with no
            // field on First style to clear it. A position with no
            // swap yet keeps it for the swap that will take one.
            clearForbidden(s, cell);
            ensurePartner(s, action.node);
            s.selected = action.node;
            break;
        }

        case 'removePosition': {
            if (!cell) break;
            // The partner loses its role with the position it served.
            const partners = [cell.paired, cell.staging, cell.parkOld].filter(Boolean);
            s.cells[action.node] = Object.assign(blankCell(), { role: cell.role });
            for (const p of partners) {
                if (s.cells[p] && !s.cells[p].on) s.cells[p] = Object.assign(blankCell(), { role: s.cells[p].role });
            }
            if (s.selected === action.node) s.selected = null;
            break;
        }

        // A position moves whole: the cell at `from` lands at `to` with every
        // field it had, and `from` is left blank. Advanced is materialised on
        // the move, as `to` has no stored claim to carry it through. draftFlow
        // diffs the move as remove + add, and SaveFlow upserts before it
        // deletes. Only a target positionChoices offers is taken.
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

        // addPart, the part picker's seam: it adds the payload to this style's
        // parts (what the strip draws and `unplaced_part` reads), not to the
        // palette, which is the server's. It is not pre-placed: it arrives as
        // an amber `· unplaced` chip for the operator to drop on a position,
        // as the finding's own detail says.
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

        // Role set by hand: deriveRole picks the starting value only. The
        // choreography is keyed by (role, mode), so anything the new row
        // forbids is cleared, as a mode change does; the mode is kept, since
        // the row is where the engineer re-picks one this role lacks.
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
        // A key route is an ordered list (SEER drives the points in order, so
        // LM167 › LM9 is not LM9 › LM167), and the action takes the whole
        // list: the caller computes the new route. A bare string (the
        // station's one waypoint) is accepted; an empty string or list clears.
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

        // A preset is a shape, not a part: an apply replaces the shape and
        // carries each position's part across, so tapping a strip card does
        // not drop the operator's placements. A position the preset does not
        // name releases its part (a part is placed only on an active cell),
        // which then says `needs a position`.
        case 'applyPreset': {
            // Through presetCells, the one parser for both shapes: the
            // station's strip card carries Cells as a map by position, the
            // desktop's modal the server's array of FlowCells, and indexing an
            // array by name would apply an empty flow. shapeDiff reads the same.
            const built = presetCells(action.preset);
            // The preset's role wins when it has one (role lives in the recipe
            // cell); a blank preset role keeps the target's.
            for (const n of Object.keys(s.cells)) {
                const role = s.cells[n].role;
                const part = s.cells[n].part;
                s.cells[n] = built[n]
                    ? Object.assign(blankCell(), built[n], { on: true, part: part, role: built[n].role || role })
                    : Object.assign(blankCell(), { role: role });
            }
            // A preset cell this picture has no position for is a finding, not
            // a skip: the loop walks the picture's cells, so a shape naming a
            // position the cell lacks would apply short. findings() reports
            // presetDropped.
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
// free back position in sequence order. A Sequential A/B position is
// given none: its partner is the engineer's pick (the partner pick offers no
// partner beside the positions), and none is a one-node line.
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
// they are not rows.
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
        // The partner and routing fields are omitted when blank, the same
        // omitempty the Go FlowCell carries, which the round-trip pin compares
        // against: blank and absent are one value to both sides (Expand reads
        // a blank cell field as a blank column; init reads a missing key as '').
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
        // (the engine's rule), so `order_count` is absent from its body, and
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
// part, and a part with no position. The first
// is one the server cannot raise, because a cell with no choreography is not a
// cell toCells() sends; the other two the server raises too, from the stored
// rows, and its copies are dropped below rather than counted twice. Everything
// else is the preview's findings[], mapped through findingShort. The client
// invents no finding the server would not raise.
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
    // A part with no position is a finding, one for all of them with no node
    // (the strip's amber chips say which). It blocks the start, which the
    // robots could not serve, not the save (a half-built flow keeps the work).
    // A flow with no choreography leaves nothing unplaced, and placed means on
    // an active cell, the server's rule (domain.ValidateFlowPartsPlaced).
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
    // Two positions on one staging spot is a warning, not a refusal, as the
    // server's membership check rules (ValidateNodeClaim): one slot may be
    // named by several positions. severity 'warning' keeps it out of the bar's
    // blocked arm and the save; a staging its swap does not read
    // (stagingShown) is not warned of, and a position is named once.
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
        // One problem, one row: the local findings and the server's validator
        // answer some of the same questions, so they are keyed by node and
        // field (two problems on one position still read as two). The server's
        // unplaced-part finding (no node, payload_code) and the local one
        // (unplaced_part) are named here as the one pair that means one thing.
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

// cardFindings is what the picture marks on a card: each node's first error,
// by its short text (the card outlines alarm and its red pill takes the part
// chip's slot). A warning is not a card's alarm: it rides the bar's note and
// does not block (the server's "PLN_01 has no partner" on a one-node line),
// and red on the card it would read as a refusal of a flow the save takes.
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

// shortPart is the part's name as the engineer typed it into Core, uncut, so
// two parts ending alike can be told apart. A cell too narrow for the whole
// name ellipsises and carries it as a title.
function shortPart(p) { return String(p || ''); }

// ── derived views ────────────────────────────────────────────────────────────

// LEGS is a per-mode table, not derived from flowspec: flowspec says which
// fields a choreography has and carries no robot or direction, and on a press
// index `inbound_staging` is used for keep-staged tooling and is no swap leg.
// A test holds it total: every (role, mode) row whose staging field flowspec
// marks Required makes a leg when that field is set, so a required staging
// is not a bin an operator watches for and never sees move.
// PIN: TestComposerModelCharacterization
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

// legs is which choreography lines exist and what each says; operator-flow.js
// draws them (legRobot, drawModule). This one is about the flow, that one the
// layout.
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
            // The key route travels with the leg: the waypoints an engineer
            // chose are a fact about this cell's trip, marked on its line.
            out.push(Object.assign({ from: n, to: n, keyRoute: (c.keyRoute || []).slice() }, leg));
        }
    }
    return out;
}

// usesTwoRobots is whether any active cell's choreography runs Robot 2: which
// robots the choreography uses, not how many legs are drawn (an index flow
// draws one leg and takes two robots). It is the one fact behind every
// "Robot 2" the flow says (the robots sentence, the dock's outbound note, the
// picture's out marks and legend), said in words, "Robot 1" and "Robot 2", not
// a count; the bar says no robot count, as a preview cannot know what the
// fleet will send.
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

// dockRobotsOf is one cell's answer to which robot brings its new bin from the
// dock and which takes its old one back: the cell's own choreography, not the
// flow's (a flow can mix a single_robot cell with a two_robot one). two_robot's
// old bin leaves on Robot 2, which pulls it while Robot 1 stages the new one;
// a press index's full tote leaves on Robot 1 (swap.pressIndex), and its
// inbound trip is whoever its refill setting names (a, the cell's Advanced). A
// sequential line's new bin is its Order B's (Robot 2). Every other inbound
// trip is Robot 1's.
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
// from: present on the picker's rows (which have no cells: a board polling at
// 500 ms does not collapse forty styles' claims), derived from the cells on
// the composer reads, which drop them as the same data twice. One helper for
// both surfaces and styleFor's fetched-block arm, so "which positions does
// this style run" has one answer, in the cells' order (sequence then name, as
// the server sends it: ListLiveClaimsByProcess).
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
// partOffers is the process's part set as the picker sheet draws it: one row
// per payload, the ones this style is already running marked, and the ones
// whose code carries the style's CATID first.
// Here and not in either renderer, so the HMI's sheet and the desktop's chip
// picker offer one list in one order. The CATID order is an order, not a
// filter: a scan puts the scanned part at the top, and a CATID that matches
// nothing empties nothing (the part may be new to the PLC). A match is "the
// code contains the CATID", the only relation of a payload code to a CATID
// (styles.expected_catid is the PLC's value): a false match only sorts a row up.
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
    // A mode with no card line (a legacy `simple` or `manual_swap` row) is a
    // card, not a crash: it reads the mode's own name, since a throw on the
    // board's read-only panel would take the module down.
    if (c.on && c.mode) {
        const line = CARDLINE[c.mode];
        return line ? line(c, cellAdvanced(state, node)).split(' · ') : [String(c.mode)];
    }
    // A back position doing somebody's work says whose and which: inbound or
    // outbound staging, in the panel row's words written out (the station loads
    // no flowspec-data.js, so fieldWord would give the field's own name). Press
    // words ("on deck") only on a press-index cell (pressIndexRow); without
    // flowspec the board keeps them (legacyCardWords) rather than guess.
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
    // A position nothing names has no caption on the relation picture, which
    // has no row words anywhere (pictureRows): Kind is not the row there (a
    // back line can be Kind "front"). Kind stays the module picture's word.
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
// operator has built. One adapter for both surfaces, here because it is a
// question about model state, so the HMI and the desktop draw a press alike.
// The base picture travels through untouched (Object.assign over it), so the
// positions keep their geometry, kind and partner captions; only the claim
// is the draft's, and so is each lane's `serves`.
function pictureCells(state, base) {
    base = base || { positions: [] };
    const positions = (base.positions || []).map(p => {
        const c = state.cells[p.core_node_name];
        const on = c && c.on && c.mode;
        // A STAGING THE PICTURE DRAWS IS ONE THE TYPE'S OWN SWAP READS
        // (stagingShown): not a tool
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
                // The route strip's field, by the server's name: the board's
                // cells come off CellPicture, these off model state, and the
                // composer and the desktop draw a cell through this function.
                key_route: (c.keyRoute || []).slice(),
            } : null,
        });
    });
    return withServes(base, positions);
}

// shownCell is a cell picture as the server sends it (the board's view,
// domain.CellPicture) with each claim handed only the stagings its swap reads
// (stagingShownFor): the one answer the setup screens draw by (pictureCells),
// asked of every picture renderFlowPicture draws. An Index Swap's and a
// Sequential A/B's inbound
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
// `serves` taken from their claims: a draft replaces every claim, so `serves`
// (every position whose claim stages there, as Go sends it for the board) is
// rebuilt the same way, and a lane a claim names that the base lacks joins
// the list; else a draft's band would sit under the running flow's spots. A
// lane that is a position is a card of its own, not in this list.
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
// relationLayout is where each card of a changeover cell's picture stands:
// which spot is left or right of which, which row is nearest the press, each
// position in a cell of its own, and nothing to scale. Pure and beside
// pictureCells, so the node pins, the HMI and the desktop call one copy, and
// operator-flow.js draws what it returns. The rule, as an engineer checks it:
//   (a) Only the picture's own positions are placed; a staging lane that is
//       not a position goes in a band under the grid.
//   (b) Start with every position in one cell; cut the plan at its widest
//       remaining gap, between two neighbouring x values (a new column) or y
//       values (a new row, a north-south gap counting ROW_BIAS times its
//       size), only while two positions still share a cell. A column is a run
//       of x values, not a distance: no floor gap is an empty column.
//   (c) A spot alone in its column takes the row it stands nearest, the one
//       nearer the grid's middle when it stands 30-70 % between two. An
//       on-deck spot whose pairing is known takes its press spot's row (the
//       caller's `pairs`, {deck: [press, ...]}, else the picture's claims),
//       unless its presses span rows or the move would share a cell.
//   (d) A cell where no two spots share a row is one row in the line's order,
//       north end on the left (`turned`).
//   (e) Band lanes sit centred under the spots whose claims use them
//       (`staging[].serves`), pushed right where two would touch; a lane no
//       claim uses goes at the end, offered.
// A position off the map, or two on one point, gives no grid: `fallback` is
// the module picture's sentence. Returns {cells: {node: {c, r}}, ncols, nrows,
// band: [{node, c, offered}], fallback, turned}; column 0 is the west, row 0
// the north. PIN: TestJSUnits/operator-flow.geometry.test.js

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
// The key-route walk, which only the desktop's picker asks: a position's key
// route is picked from the LM points along its supply path, not from the
// routing set (domain/routing_set.go: 'waypoint' is not a role). The station
// hands in no route model, so it is offered nothing. The way is the shared
// route model's (shared/scene-net.js sceneRoute): the stored rows in the
// direction a robot may drive them, each weighed by the distance driven along
// it (the arc on a curved row, the chord on a straight one), an end that is
// no vertex snapped to the nearest one, so no point is offered on a way no
// robot drives.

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
// apart, in its warning style, and not in the note line.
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
    // The bar blocks on errors and names warnings without blocking: a warning
    // (the shared-staging one, as the server's membership check has it) is
    // advice, so it is the blocked or ok arm's trailing sentence, all but the
    // setup check's, which the surfaces draw apart (SETUP_CHECK, setupNotes).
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
    // A preview that fires no orders is not an ok preview: the seam answers
    // 400 (with the preview's shape when the flow plans nothing, or `error`
    // alone), and there is nothing to start.
    const pv = state.preview;
    // The running style is saveable and not previewed: the engine writes its
    // rows and starts nothing, and every runtime reader resolves the claim
    // when it needs one (refuseRunningPositionMove's doc), the swap mode
    // included, so a save takes effect on the next trip, not a changeover.
    // Moving a position on or off the running style is refused on its own.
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
        // No robot count: a preview cannot know how many AMRs the fleet will
        // send (one robot can make both trips). The roles are named where they
        // mean something (the legend, the order rows, the started screen); the
        // bar says the one number it can stand behind.
        heading: 'Preview OK · ' + orders + (orders === 1 ? ' order' : ' orders'),
        detail: detail + warningLine,
        tone: 'ok',
        button: {
            label: 'Save and start',
            enabled: !state.previewStale && !!pv,
        },
    };
}

// ── the ORDERS sentences ──────────────────────────────────────────────────────
// orderSentences: one shape for every robot, `Robot N · from → to · what`,
// the robot's name in its colour and nothing else coloured, read by the HMI's
// Go screen and the desktop's confirm alike:
//   Robot 1 · Supermarket Empty Totes → PLN_02 · PIA27
//   Robot 2 · PLN_03 → Supermarket Area
// Both ends of every move: where the bin comes from says whether the right
// supermarket was picked. The press's own index gets no row (no robot drives
// that leg; the picture still draws it).
function orderSentences(state) {
    const pv = state.preview;
    if (!pv || !pv.actions) return [];
    const out = [];
    for (const a of pv.actions) {
        // SupplyOrder is Robot 1 and EvacOrder is Robot 2, positionally, as
        // the planner names them (changeover/plan.go): what the order does,
        // not which side of a pair, which is how the legend colours them too.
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
                // The new bin is named by its part; the old one has none to
                // name (an evacuation takes out whatever is in there), so its
                // row stops at the destination.
                what: robot === 1 ? (spec.payload_code ? shortPart(spec.payload_code) : '') : '',
                node: a.core_node_name || '',
            });
        }
    }
    return out;
}

// heldRows is a tool change's held order as rows, read off the preview's hold
// (changeover.PreviewSpec.Hold,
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

// orderTrip is what the robot does: `PLN_03 → Supermarket Area`, then
// ` · what` only when there is one, the one place that rule lives: a supply
// trip names the part it carries, and an evacuation's sentence stops.
function orderTrip(o) {
    // A bin out and back names the place it steps out to (heldRows).
    const trip = o.via ? o.from + ' → ' + o.via + ' → ' + o.to : o.from + ' → ' + o.to;
    return o.what ? trip + ' · ' + o.what : trip;
}

// ── presets: the shape, and what an apply would change ───────────────────────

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

// ── the Spots step ──────────────────────────────────────────────────────────
// The card says where each place may go; this only looks it up. A recipe
// card's `spots` (domain.RecipeSpots) gives each place (a spot, an on-deck
// spot, a lane) its job and targets, decided in Go from the engineer's
// recipes, and the mint refuses anything else. Moves are kept as recipe node
// → node, pre-filled from the card's last_moves. A recipe with groups ships
// two more lookups: an attached place (any place with `at`) has at[stand], the
// nodes it may stand on while its spot stands there; a spot has
// carry[target], the attached moves its move brings, so an on-deck spot
// follows its spot. A spot's targets stay fixed; an attached place's move.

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
// (renderFlowPicture's targets, active, tags and pairs):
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
//     the operator moves things.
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

// shapeDiff says what applying a shape would change, in the desktop table's
// words: `[{node, label, from, to}]`, in position order then field order, shown
// before a save (`PLN_04 · old bins to: Supermarket Area → Empty Tote Return`,
// not "apply"). It is the comparison domain.CompareFlowShape makes, over the
// same fields in the same order (SHAPE_FIELDS; PIN: TestShapeFieldsMatchTheModel).
// A position one side names and the other does not is the whole position
// arriving or leaving, not each of its fields going blank.
function shapeDiff(state, preset) {
    const want = presetCells(preset);
    const out = [];
    const names = [];
    for (const p of state.positions) {
        const n = p.core_node_name;
        const live = state.cells[n] && state.cells[n].on;
        if (live || want[n]) names.push(n);
    }
    // A position the shape names and this cell lacks is a line in the diff
    // (the loop above walks the picture's positions), worded as the event,
    // like the other whole-position lines, so the modal shows what is skipped.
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
// A heading is not drawn over nothing: the composer offers a process only its
// routing set, and an empty role read as the derivation broken. Two empties,
// two sentences, for two next actions: a role nobody has named needs names; a
// role whose names were found from the flows and never switched on needs a
// switch (the count the view carries says which). Here, not in either
// renderer, so the station's card and the desktop's Flows pickers say it alike.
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
// paired_core_node is empty for its own reason: its options are the cell's own
// positions, so "add them in Settings › Routing" would be false. A position is
// `back` only when a live claim names it as a pair or staging slot
// (domain.BackPositionNames), so a cell of all-front positions offers a press
// index no back position while flowspec marks the pair Required. A press index
// pairs with a back position (ensurePartner), Sequential A/B with a position
// of any kind; the desktop's Flows picker offers the backs and the other
// positions (optionsFor), so these say add a position or pick another
// choreography. The word is cell, not press, but for the press index's own.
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
        // The names, not a count: "7 staging nodes switched off" leaves the
        // engineer asking which seven, and naming a few (ROUTING_NOTE_NAMES)
        // makes the sentence one to agree with or dispute on the screen.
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
// Built here, not inline in composer-render.js, so a Go test sends exactly what
// the station sends (it runs these under node): a pin from a hand-built Go
// struct would agree with the server by construction.
// PIN: TestFlowMint_SetupGatesTheStationsMint

// mintBody is POST /processes/{id}/flow/mint (and flow/preview's mint form):
// the engineer's recipe and the parts the operator picked, in tap order. The
// station sends codes only; the server places them. overrides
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
