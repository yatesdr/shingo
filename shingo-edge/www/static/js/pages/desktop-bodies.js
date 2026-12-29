// desktop-bodies.js: every request body the Processes page sends, in one
// place, built from explicit inputs. Each handler the desktop writes to writes
// every field it decodes (no partial update on the process PUT, the style PUT
// or either station handler), so a field left out is set to its zero value:
// every builder starts from the row as it stands and overlays the change, and
// a Go test posts exactly these bodies to the real router and reads the rows
// back. PIN: TestDesktopWritePaths_EveryBodyNamesEveryColumnItsHandlerWrites
//
// Nothing here reads page state: every input is an argument. A classic script
// plus CommonJS, as composer-model.js is, for the page's window and require().

'use strict';

// processSettings: PUT /api/processes/{id}, the Settings tab's Save. process is
// the row as it stands, draft the editor's state. No production_state: it is
// derived from the style pointers and this page neither reads nor writes it.
// group_id is the draft's (the group picker is on this screen), and null is
// the handler's "Ungrouped", so it is always sent.
function processSettings(process, draft) {
    return {
        name: draft.name || '',
        description: draft.description || '',
        counter_plc_name: draft.counter_plc_name || '',
        counter_tag_name: draft.counter_tag_name || '',
        counter_enabled: !!draft.counter_enabled,
        // The part-identity tag: '' derives it from the counter tag, and
        // identity_none says the process has none. Both ride the draft, so a
        // rename cannot switch the CATID monitor off.
        identity_tag_name: draft.identity_tag_name || '',
        identity_none: !!draft.identity_none,
        changeover_auto_arm: draft.changeover_auto_arm || '',
        group_id: draft.group_id || null,
    };
}

// processCreate: POST /api/processes, the Add-process sheet's first write. It
// names every field the handler decodes: on an INSERT a field left out gets the
// column's zero, right for a new process anyway, but spelled the defaults are
// readable (an empty counter and an unset auto-arm are Settings' questions).
// No production_state: a new process is in production by the store's default.
// group_id is null for Ungrouped, the handler's own spelling.
function processCreate(draft) {
    return {
        name: (draft && draft.name) || '',
        description: (draft && draft.description) || '',
        counter_plc_name: '',
        counter_tag_name: '',
        counter_enabled: false,
        changeover_auto_arm: 'auto',
        group_id: (draft && draft.group_id) || null,
    };
}

// stationNodes — PUT /api/operator-stations/{id}/claimed-nodes.
//
// THE WHOLE LIST, because SetNodes is a set-to: a name left out is a position
// DETACHED from this station, which is the correct semantics for an edit and
// the reason this body is never a delta.
//
// Trimmed and deduplicated here as well as in the service, so the body says
// exactly what the engineer picked rather than leaving the page and the store
// with two ideas of it.
function stationNodes(names) {
    const out = [];
    for (const raw of names || []) {
        const name = String(raw || '').trim();
        if (name && out.indexOf(name) < 0) out.push(name);
    }
    return { nodes: out };
}

// processGate — PATCH /api/processes/{id}. The only PATCHable field, flipped on
// its own after a review of the routing set and never as a side effect of a
// save (see apiPatchProcess).
function processGate(enabled) {
    return { flow_composer_enabled: !!enabled };
}

// processContainment — POST /api/processes/{id}/containment-setting. The
// Quality Hold settings toggle's write: enabled stamps the destination onto
// the process's produce claims; disabled clears them. The CLAIM stays the
// storage (the divert reads the claim); this body is the batch editor's
// intent, and destination is required whenever enabled is true - the server
// refuses an on-toggle with nowhere to send bins.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
function processContainment(enabled, destination) {
    return { enabled: !!enabled, destination: String(destination || '') };
}

// nodeCurtain - POST /api/process-nodes/{id}/curtain-setting. One node's FG
// light-curtain release interlock: the toggle, the PLC/tag pointers, and the
// tag reading that allows a release. safe_value is true, false, or null for
// "not chosen" - never coerced, because which value means "released" is a
// site fact and a default would invert the gate wherever it guessed wrong.
// The server refuses an enabled interlock with null or a pointer missing.
function nodeCurtain(enabled, plcName, tagName, safeValue) {
    return {
        enabled: !!enabled,
        plc_name: String(plcName || ''),
        tag_name: String(tagName || ''),
        safe_value: (safeValue === true || safeValue === false) ? safeValue : null,
    };
}

// styleWrite — PUT /api/styles/{id}, for both the rename and the Expected
// CATID sheet. apiUpdateStyle refuses a zero process_id and writes description,
// so the style as it stands is the base and the sheet's one field is the
// overlay.
//
// expected_catid falls back to `catid` because the list read and the composer
// read spell it differently on the two blocks the page holds.
function styleWrite(style, processID, change) {
    const base = {
        name: (style && style.name) || '',
        description: (style && style.description) || '',
        process_id: (style && style.process_id) || processID,
        expected_catid: (style && (style.expected_catid || style.catid)) || '',
    };
    return Object.assign(base, change || {});
}

// styleCreate — POST /api/styles, the rail's "+ New part flow".
//
// process_id is REFUSED WHEN ZERO by apiCreateStyle, so it is an argument
// rather than something a caller may forget, and expected_catid rides along
// because the handler has its own setter for it and a style named without one
// is a style the PLC can never match to a scan. description is named for the
// same reason every other builder names it: the handler decodes it.
function styleCreate(name, processID, catid) {
    return {
        name: name || '',
        description: '',
        process_id: Number(processID) || 0,
        expected_catid: catid || '',
    };
}

// processGroupCreate: POST /api/process-groups, the Processes list's "Add group".
//
// A group is pure taxonomy: the Processes list groups its rows by it, and
// nothing else reads it — no dispatch, count or routing — so the two fields
// the handler decodes are the whole of it. A duplicate name comes back 409 by
// name, which is why the sheet shows the refusal instead of guarding.
function processGroupCreate(name, description) {
    return { name: name || '', description: description || '' };
}

// styleClone — POST /api/styles/{id}/clone. The handler takes the new name and
// copies the rest from the source, so the name is the whole body.
function styleClone(name) {
    return { name: name || '' };
}

// processActiveStyle — PUT /api/processes/{id}/active-style, "Mark as running".
// An admin correction to shingo's record of what the press is already
// stamping; no robot moves and no other field is touched.
function processActiveStyle(styleID) {
    return { style_id: Number(styleID) };
}

// stationWrite: POST /api/operator-stations and PUT /api/operator-stations/{id}.
// Both handlers decode the whole StationInput, so an edit starts from the
// station as it stands: code, area_label, sequence and controller_node_id are
// not on the sheet and survive it, and `enabled` is spoken, as a missing bool
// decodes false and would switch a live HMI off.
function stationWrite(station, processID, editing, change) {
    const base = editing ? {
        process_id: (station && station.process_id) || processID,
        code: (station && station.code) || '',
        name: (station && station.name) || '',
        note: (station && station.note) || '',
        area_label: (station && station.area_label) || '',
        sequence: (station && station.sequence) || 0,
        controller_node_id: (station && station.controller_node_id) || '',
        enabled: !!(station && station.enabled),
    } : {
        process_id: processID, code: '', name: '', note: '', area_label: '',
        sequence: 0, controller_node_id: '', enabled: true,
    };
    return Object.assign(base, change || {});
}

// routingEnable: PATCH /api/processes/{id}/routing-nodes/{rowID}, `enabled` and
// nothing else. The switch is the approval and the server records it
// (origin='engineer' and the session user on a backfilled row): a page that
// sent an origin would be deciding authorship.
function routingEnable(enabled) {
    return { enabled: !!enabled };
}

// routingAdd: POST /api/processes/{id}/routing-nodes; origin and called_by are
// server-stamped, not taken from a body. Sequence is not decoration:
// composer-model's defaultRouting picks a cell's default source and
// destination by lowest sequence within the role, so `after` (how many rows the
// role has) puts a new name at the end of its role, and the first one added
// stays the default. An argument, like every input here.
function routingAdd(name, role, after) {
    return {
        core_node_name: name, role: role, label: name, enabled: true,
        sequence: Number(after) > 0 ? Number(after) + 1 : 1,
    };
}

// routingSet: PUT /api/processes/{id}/routing-nodes, the whole list, one body
// for a sheet that writes a set (Add process), where a request per name would
// be a transaction each on one SQLite connection, any of them failing after
// the others landed (routingAdd stays the Routing tab's one name). No sequence
// field: the list's order is the sequence, counted per role by the server
// (service.PutRoutingNodes), not a second implementation of the default.
// origin, called_by and enabled are not here: the server stamps authorship and
// naming a row is the switch. remove is the names taken out (name and role),
// in the same all-or-nothing write; absent when none.
function routingSet(rows, remove) {
    const row = r => ({
        core_node_name: String((r && r.core_node_name) || ''),
        role: String((r && r.role) || ''),
    });
    const body = { nodes: (rows || []).map(row) };
    if (remove && remove.length) body.remove = remove.map(row);
    return body;
}

// processPayloads — PUT /api/processes/{id}/payloads, the part set.
//
// A SET-TO: the picker holds the whole list, so the body is the whole list and
// an unticked part stops being offered. An EMPTY list is a real answer — "this
// cell has no part set of its own" — and the server takes it, because the
// palette an operator sees is still the union with what the cell's flows
// already run.
function processPayloads(codes) {
    return { payloads: (codes || []).map(String) };
}

// flowPresetCreate: POST /api/processes/{id}/presets, the naming modal. Exactly
// one source (the handler refuses more or fewer): a style's saved flow (Save
// as preset…), an offered candidate shape, or cells the engineer drew (a New
// shape draft); naming a candidate also stamps the styles that run it.
// created_by is not here: the session is the author, as for the routing set's
// origin and the flow save's source. A recipe draft's groups (Set up groups)
// ride with its cells; the server checks them by name and stores them.
function flowPresetCreate(name, from) {
    const body = { name: name || '' };
    if (from && from.styleID) body.from_style_id = Number(from.styleID);
    else if (from && from.shapeKey) body.from_candidate_shape = String(from.shapeKey);
    else if (from && Array.isArray(from.cells)) body.cells = from.cells.map(c => Object.assign({}, c, { payload_code: '' }));
    if (body.cells && Array.isArray(from.groups) && from.groups.length) body.groups = from.groups;
    return body;
}

// flowMint: POST /api/processes/{id}/flow/mint, the desktop's New part flow.
// The desktop names a node per part; the station's builder (composer-model.js
// mintBody) sends codes only; neither sends cells or an author, the handler's.
// overrides is the Spots step's moves (recipe node → the node to use), absent
// when none, as mintBody writes it, so a pick with no node and the same moves
// is mintBody's body byte for byte. PIN: TestJSUnits/processes-desktop.popover-acts.test.js
function flowMint(presetID, picks, stationID, overrides) {
    const body = {
        preset_id: Number(presetID) || 0,
        parts: (picks || []).map(p => (p.node ? { code: String(p.code), node: String(p.node) } : { code: String(p.code) })),
        station_id: Number(stationID) || 0,
    };
    if (overrides && Object.keys(overrides).length) body.overrides = Object.assign({}, overrides);
    return body;
}

// flowPresetApplySave: POST /api/processes/{id}/flow/save, one row of the apply
// modal, the same door as the desktop's own Save with two columns added. Apply
// is not an endpoint (handlers_flow_presets.go): a preset reaches a style
// through flow/preview and then this, on that preview's fingerprint, so a
// preset changes no style without a preview on screen. Both provenance fields
// or neither (the handler refuses an id without a version): written from one
// object, they cannot be half-sent.
function flowPresetApplySave(styleID, cells, fingerprint, stationID, preset) {
    const body = {
        to_style_id: Number(styleID),
        cells: cells,
        fingerprint: fingerprint || '',
        station_id: Number(stationID) || 0,
    };
    if (preset && preset.id && preset.version) {
        body.source_preset_id = Number(preset.id);
        body.source_preset_version = Number(preset.version);
    }
    return body;
}

// ── the lane rule every leg picker shares ────────────────────────────────────
// Not a body, but here: the pickers need a DOM and the rule does not, and the
// page calls this rather than spell it again. A leg names a node or a group,
// not a lane: the claim and routing saves refuse a lane on every leg
// (domain.CoreNodeKinds). Where Core picks (a source or a destination) a leg
// names the group, not a member; a staging spot names the exact node. One
// predicate, on the node as Core's list sent it (handlers_catalog.go marks a
// member with its group).
const LANE_ON_A_LEG = 'a lane — a flow names its group, or the spot itself, never a lane';
const MEMBER_ON_A_PICK = 'a member of a group — Core picks the member, so a source or destination names the group';

function isLane(node) {
    return !!node && node.node_type === 'LANE';
}

// isMember says Core's list puts the node in a group.
function isMember(node) {
    return !!node && !!node.group;
}

// legExclusion is a picker's `exclude` answer for a name in a role (source,
// destination or staging): the reason when Core's list says it is a lane, or
// a member of a group where Core picks, else ''. A name not in the list is not
// refused here; the save answers for it.
function legExclusion(coreNodes, name, role) {
    const n = (coreNodes || []).find(c => c.name === name);
    if (isLane(n)) return LANE_ON_A_LEG;
    if (role !== 'staging' && isMember(n)) return MEMBER_ON_A_PICK + ' (' + n.group + ')';
    return '';
}

// ── the apply loop's two decisions ───────────────────────────────────────────
//
// NOT A BODY, AND HERE ANYWAY. runPresetApply is the page's only unguarded
// state machine: it walks every ticked style, saves each one, and reacts to
// what comes back. The walk itself needs a DOM and a network; the two
// DECISIONS inside it do not, and they are the two that were wrong.
//
// This file is where the page's logic goes to be testable — the same reason
// the eight body builders are here.

// applyOrder is the order a preset apply saves its styles in: the rail's,
// with the RUNNING style last.
//
// The fingerprint covers BOTH sides — the target's claims and the claims of
// the style the press is running — because the planner switches on the
// outgoing claim's mode. So saving the running style moves the from-side under
// every other row's fingerprint at once, and an apply that reached it in rail
// order 409-cascaded through everything after it. Last, it invalidates nothing
// that still has to be written.
function applyOrder(styles, runningStyleID) {
    const all = (styles || []).slice();
    if (!runningStyleID) return all;
    return all.filter(s => s.id !== runningStyleID).concat(all.filter(s => s.id === runningStyleID));
}

// applyOutcome says what a save's response means for one row: retry it once
// after a fresh preview, record it saved, or record the refusal by name. A
// stale 409 is the ordinary outcome of the row before (its save moved the rows
// this one was fingerprinted against), so the row is retried, once (attempt):
// a second means something is moving the rows. A 409 without `stale` is a rule
// refusing the save (writeFlowRefusal), which a retry would only repeat.
// PIN: TestJSUnits/apply-loop.test.js
function applyOutcome(status, body, attempt) {
    if (status === 409 && body && body.stale && (attempt || 1) < 2) {
        return { retry: true, text: 'the flow changed since you previewed — previewing again' };
    }
    if (status >= 200 && status < 300) {
        return { retry: false, ok: true, text: 'saved' };
    }
    return {
        retry: false, ok: false,
        text: (body && body.error) || 'refused (' + status + ')',
    };
}

// saveOutcome says what a flow/save response means for the Save button, one
// decision with one set of branches. Every refusal by name: a 403 (the
// flow-composer gate), a 400 or a 500 says the server's sentence, not a Save
// button that did nothing. A 409 is two things: `stale` (the rows moved under
// the fingerprint) re-previews and says so; without it a rule refused the save
// (the running-position move), and its sentence naming the style and positions
// reaches the screen. PIN: TestJSUnits/apply-loop.test.js
function saveOutcome(status, body) {
    const b = body || {};
    if (status === 409) {
        return b.stale
            ? { kind: 'stale', text: 'The flow changed since you previewed — checking it again' }
            : { kind: 'refused', text: b.error || 'Refused' };
    }
    if (status === 422) return { kind: 'findings', text: '' };
    if (status >= 200 && status < 300) return { kind: 'saved', text: '' };
    return { kind: 'refused', text: b.error || ('The save was refused (' + status + ')') };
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
        processCreate, processSettings, processGate, flowMint, processContainment, nodeCurtain, processGroupCreate,
        styleCreate, styleWrite, styleClone,
        processActiveStyle, stationWrite, stationNodes, routingEnable, routingAdd,
        routingSet, processPayloads,
        flowPresetCreate, flowPresetApplySave,
        applyOrder, applyOutcome, saveOutcome,
        isLane, isMember, legExclusion,
    };

    if (typeof module !== 'undefined' && module.exports) module.exports = api;
    if (typeof window !== 'undefined') window.DesktopBodies = api;
})();
