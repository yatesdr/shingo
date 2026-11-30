// Package claimrules is the one table of which claim fields each swap type
// requires, uses, leaves unused and forbids: Steady(role, mode), the unary
// question a save asks of one claim.
//
// TWO MODULES ASK IT. The Edge's claim save reads it at both doors (shingo-edge
// domain ValidateNodeClaim at the API, store/processes modeArmViolation at the
// store) and its composer reads it through flowspec's Export; the Edge's own
// names for it (flowspec.Steady, flowspec.Field, flowspec.Need) are aliases of
// this package's, so there is one table and no copy (flowspec
// TestFlowspecReadsTheSharedTable). Core's plant-spec checker (shingo-core
// plantspec Validate) is the second asker, by the owner's ruling (brief M,
// 2026-11-28: unify and extract): what a claim's type requires and, for a
// StrictModes type, forbids, and the refill_by and keep-staged rules, it reads
// from here (plantspec Claim.typeRowFindings). The shared save-rules golden
// (shared/saverules) holds both sides' answers case by case, and is where a
// difference that remains shows.
//
// It lives in shared/ because a disagreement reaches the floor: a plant spec
// Core's checker passes seeds a claim the Edge refuses on its next save, or a
// claim the Edge saves is one the spec could never declare. Each side keeps
// its own wording and its own extra checks (node kinds, the spec-only fields,
// the cross-field rules a per-field table cannot say); what a type requires
// and forbids, field by field, is said here and nowhere else
// (TestRowsAreBoundOnlyHere).
//
// Before the table existed the answer was written six times in three
// languages — the Edge's ValidateNodeClaim, store/processes UpsertClaim, the
// changeover planner's field list, and the admin page's claimFieldVisibility,
// claimForbiddenFields and compare grid — and they disagreed. A claim could
// pass the save-time validator and be refused by the planner minutes later,
// after the operator had pressed START (the 2026-06-23 ALN_001
// dropoff-to-nowhere).
//
// WHAT A CHANGEOVER NEEDS IS NOT HERE. A changeover reads fields off both
// styles at a position, which no single claim can be asked at save; the Edge
// planner's builders say what each swap needs (engine buildChangeoverSwap).
//
// FAITHFUL, NOT CORRECTED. The rows record what the readers do today,
// divergences included, and the divergences are pinned by name in the Edge's
// tests (flowspec TestFlowspecPinsKnownDisagreements). Resolving one is a
// behaviour change and gets its own commit.
//
// DEPENDENCIES: stdlib and protocol only (docs/shared-layer-promotion.md).
package claimrules

import "shingo/protocol"

// Need is what a mode makes of a field.
//
// FOUR ANSWERS, NOT THREE. The obvious set — required, used, forbidden — cannot
// say what the editor does today, which is two different things with a hidden
// control: it hides lineside_soft_threshold on a produce claim and CARRIES THE
// STORED VALUE THROUGH, and it hides paired_core_node on a single_robot claim
// and CLEARS IT AT SAVE. One is Unused, the other Forbidden, and collapsing
// them would make the editor's drop note lie in one direction or the other.
type Need uint8

const (
	// Unspecified is the zero value and means the table has no entry. It is
	// never a legitimate answer: the tables are total over Fields() and the
	// tests say so. A consumer that sees it has asked about a field this
	// package does not know.
	Unspecified Need = iota
	// Required: the mode cannot run without it. Refused blank at save; the
	// editor offers it.
	Required
	// Used: the mode reads it. Offered by the editor, saved as entered.
	Used
	// Unused: the mode never reads it. The editor does not offer it and carries
	// the stored value through untouched.
	Unused
	// Forbidden: the mode must not carry it. The editor clears it at save and
	// says so; the server refuses it where it has a rule for the field.
	Forbidden
)

var needNames = map[Need]string{
	Unspecified: "",
	Required:    "required",
	Used:        "used",
	Unused:      "unused",
	Forbidden:   "forbidden",
}

// String satisfies fmt.Stringer. Unspecified renders empty on purpose: it is
// the absence of an answer and must not read like one.
func (n Need) String() string { return needNames[n] }

// MarshalText renders the lower-case name the JSON export and the editor use.
func (n Need) MarshalText() ([]byte, error) { return []byte(n.String()), nil }

// Field names a claim column, by its WIRE name — the json tag on the Edge's
// NodeClaimInput, the style_node_claims column and the plant spec's yaml key,
// which are the same string. The Edge editor's camelCase state keys and its
// planner's diagnostic labels both map from this; neither is the identity.
type Field string

// The claim columns the readers consult. The first five are the ROUTING
// fields — the ones a swap mode's choreography actually drives — and their
// order is load-bearing: the Edge's validateSwapModeRouting reports findings
// in Fields() order. Reorder these and the diagnostics change.
const (
	InboundStaging      Field = "inbound_staging"
	OutboundStaging     Field = "outbound_staging"
	PairedCoreNode      Field = "paired_core_node"
	OutboundDestination Field = "outbound_destination"
	InboundSource       Field = "inbound_source"

	PayloadCode                    Field = "payload_code"
	AllowedPayloadCodes            Field = "allowed_payload_codes"
	ReorderPoint                   Field = "reorder_point"
	AutoReorder                    Field = "auto_reorder"
	LinesideSoftThreshold          Field = "lineside_soft_threshold"
	Sequence                       Field = "sequence"
	KeepStagedNode                 Field = "keep_staged_node"
	ChangeoverEvacNodes            Field = "changeover_evac_nodes"
	ChangeoverCarryoverDisposition Field = "changeover_carryover_disposition"
	// ChangeoverPairedStaging is where an Index Swap's paired position's new
	// bin waits during a tool change, until Tooling done: a staging node the
	// plant picks on the Tool change setting, blank for its source (the owner's
	// fifth answers, 2026-11-28, rule 2). The press's own node's is its inbound
	// staging. Read only by a tool change, and only on a type with a second
	// position (the Edge's toolChangeHoldAt); Edge-only, no wire field, so a
	// plant spec has no key for it (Core's plantspec specless).
	ChangeoverPairedStaging Field = "changeover_paired_staging"
	ReuseCompatibleBins     Field = "reuse_compatible_bins"
	RefillBy                Field = "refill_by"
	AutoConfirm             Field = "auto_confirm"
	AutoPush                Field = "auto_push"
	KeyRoute                Field = "key_route"
	KeyTask                 Field = "key_task"
	// PartialDestination is where a produce claim's carrier goes when it leaves
	// the line unfinished: a node group holds it to be finished later, an
	// unloader unloads it there. Blank = where a full goes, at its real count.
	// Offered on produce claims only. Worded "Partials go to", the row's name
	// in the Advanced sheet's Finished goods section.
	PartialDestination Field = "partial_destination"
	// CurtainRequired is the light-curtain style tie: this part's full-bin
	// releases at the node wait for the node's curtain tag. A FlowAdvanced
	// column since pick-a-part U5; Used in every mode (steadyBase).
	CurtainRequired Field = "curtain_required"
	// StrictPack caps a produce claim's bound bin at its pack: ticks past the
	// pack are held on the seat for the next bin of the part instead of
	// counted onto this one (the Edge's NodeClaim.StrictPackApplies). Offered
	// on produce claims; Forbidden on consume claims, which draw a bin down and
	// have no pack to stop at, and on loader cards, whose counts are a
	// person's. Not to be confused with the Edge's StrictSteadyModes
	// (domain/claim_fields.go), which says how fully a mode's row is enforced
	// at save.
	StrictPack Field = "strict_pack"
	// PackTolerancePct is a strict claim's miscount tolerance, a percent of
	// the pack: a station's RELEASE of a bin within it of the pack declares the
	// bin full (the Edge's NodeClaim.DeclaresFullAt). Used and Forbidden
	// exactly where StrictPack is; it has no reader with strict pack off, and
	// the save does not refuse one there.
	PackTolerancePct Field = "pack_tolerance_pct"
	// HoldLimit is the most parts a strict seat sets aside off the cart, the
	// pile its line's packer, conveyor or accumulator can hold while the cart
	// is full or swapping (the Edge's NodeClaim.HoldCap). Past it the whole
	// pile is thrown away and logged. Blank (0) is one pack. Used and Forbidden
	// exactly where StrictPack is; it has no reader with strict pack off.
	HoldLimit Field = "hold_limit"
)

// fieldOrder is the canonical order of every field this package knows. See
// the note on the constants for why the first five are fixed.
var fieldOrder = []Field{
	InboundStaging, OutboundStaging, PairedCoreNode, OutboundDestination, InboundSource,
	PayloadCode, AllowedPayloadCodes, ReorderPoint, AutoReorder,
	LinesideSoftThreshold, Sequence, KeepStagedNode,
	ChangeoverEvacNodes, ChangeoverCarryoverDisposition, ChangeoverPairedStaging,
	ReuseCompatibleBins, RefillBy, AutoConfirm, AutoPush,
	KeyRoute, KeyTask, PartialDestination, CurtainRequired,
	StrictPack, PackTolerancePct, HoldLimit,
}

// Fields returns every field, in canonical order. A fresh slice each call.
func Fields() []Field {
	out := make([]Field, len(fieldOrder))
	copy(out, fieldOrder)
	return out
}

// RoutingFields returns the five fields a swap mode's choreography drives —
// the ones the save-time routing check and the planner's registry consult —
// in the order both report them.
func RoutingFields() []Field {
	return []Field{InboundStaging, OutboundStaging, PairedCoreNode, OutboundDestination, InboundSource}
}

// RequiredFields lists the Required entries of a Steady row in canonical
// order — the shape the agreement tests compare against a validator's
// findings.
func RequiredFields(row map[Field]Need) []Field {
	var out []Field
	for _, f := range fieldOrder {
		if row[f] == Required {
			out = append(out, f)
		}
	}
	return out
}

// ── Steady ────────────────────────────────────────────────────────────

// steadyBase is the answer for a field no reader has an opinion about: it is
// offered and saved as entered. Every row below starts from this and overrides.
func steadyBase() map[Field]Need {
	out := make(map[Field]Need, len(fieldOrder))
	for _, f := range fieldOrder {
		out[f] = Used
	}
	// KeepStagedNode is the node the full or the empty comes from instead of
	// the inbound source, with a spare kept standing on it. Every swap fetches
	// a fresh carrier, so the four swap modes override this to Used below; it
	// is Forbidden by default for the rows with no swap to fetch for (the
	// loader card, the retired simple). Forbidden rather than Unused because
	// the Edge's server refuses it there (ValidateNodeClaim and the store's
	// modeArmViolation), so the editor must clear it on a mode change rather
	// than carry a value that will not save.
	out[KeepStagedNode] = Forbidden
	return out
}

// noChoreography is the profile every mode WITHOUT press positions, an A/B
// pair or a staging hop shares: the fields those choreographies drive are
// cleared at save and refused where the server has a rule (the index-robot
// flip applies to a press-index cell only). Modes that use some of these
// override afterwards. A tool change's marks are NOT here: every line mode a
// robot serves may mark its positions (the Edge's domain.ToolChangePositions),
// and only the loader card and the retired simple row refuse them
// (toolChangeNone).
func noChoreography(m map[Field]Need) {
	m[PairedCoreNode] = Forbidden
	// The paired position's tool-change hold goes with the paired position.
	m[ChangeoverPairedStaging] = Forbidden
	m[ReuseCompatibleBins] = Forbidden
	m[RefillBy] = Forbidden
	m[AutoPush] = Forbidden
}

// toolChangeNone refuses a tool change's marks, and the carry-over disposition
// that applies to marked positions only, on a row no robot serves as a line.
func toolChangeNone(m map[Field]Need) {
	m[ChangeoverEvacNodes] = Forbidden
	m[ChangeoverCarryoverDisposition] = Forbidden
	m[ChangeoverPairedStaging] = Forbidden
}

// steadyRows is Steady's table: one row per mode, role-neutral. The
// role-dependent entries are applied on top in Steady itself.
//
// EVERY ENTRY IS WHAT A READER DOES TODAY. Required entries come from the
// Edge's validateSwapModeRouting and ValidateNodeClaim's payload rule;
// Forbidden entries from ValidateNodeClaim's refusals and the mode-change wipe
// (composer-model.js's clearForbidden and clearForbiddenAdvanced); Unused
// entries from the fields the composer draws no control for (rowFields for the
// positions table, advancedShows for the sheet) and does not wipe. The
// divergences are marked D1..D6 and pinned in the Edge's flowspec tests;
// nothing here resolves one.
//
// THOSE FOUR JS READERS ALL DERIVE FROM THIS TABLE, which is why the list above
// reads as one rule rather than four. It used to name claimForbiddenFields and
// claimFieldVisibility instead — hand-written lists on the admin page's claim
// modal, a second copy of this table that could disagree with it. U9d deleted
// that page (processes.js, docs/ui-style-guide.md's worked example) and the
// composer asks Steady directly, so the shape of the D-list changed with it:
// a divergence can now only be between this table and a GO reader.
func steadyRows() map[protocol.SwapMode]map[Field]Need {
	rows := map[protocol.SwapMode]map[Field]Need{}

	// single_robot: one robot does the whole swap: it stages the incoming bin
	// at its inbound staging, parks the outgoing one at its outbound staging
	// mid-swap, and takes it home to its outbound destination.
	//
	// ITS STAGINGS ARE USED, NOT REQUIRED (owner, 2026-11-28, brief M answer
	// 2): both, or neither. With neither (No staging) the one robot takes the
	// old bin out to its destination, then fetches the new one from its source
	// (rule 8's direct trip), and the line stands bare longer, which the save
	// warns. One set and one blank, No staging with no source, and No staging
	// beside a keep-staged spot are refused (the Edge's
	// domain.SingleRobotStagingRefusal), which this table cannot say.
	//
	// D1 RESOLVED: OutboundDestination is Required at save, as the planner has
	// always required it on the outgoing claim (Changeover). Before this a
	// claim with no destination saved clean and was refused after the operator
	// pressed START.
	sr := steadyBase()
	noChoreography(sr)
	sr[PayloadCode] = Required
	sr[InboundStaging] = Used
	sr[OutboundStaging] = Used
	sr[OutboundDestination] = Required
	sr[KeepStagedNode] = Used
	rows[protocol.SwapModeSingleRobot] = sr

	// two_robot: robot A waits at inbound staging until robot B clears the
	// line; robot B takes the old bin straight out to the outbound
	// destination, so the swap never reads outbound staging.
	//
	// OUTBOUND STAGING IS USED, NOT FORBIDDEN (the owner's seventh answers,
	// 2026-11-29, A2: Out and back on every swap type): a tool change's
	// carry-over Out and back walks a kept bin out to it and back (the Edge's
	// domain.ClearanceTreatmentAtNode), and that is its only reader
	// (flowspec.StagingReads). Before, it was Forbidden and the editor cleared
	// it on a mode change, while the save took it (D7).
	//
	// INBOUND STAGING IS USED, NOT REQUIRED (brief J J1). Blank is "No
	// staging": robot A waits under the new cart at its source (rule 6,
	// the Edge engine's changeoverPlaces.newBinWaitsAt). The save refuses
	// blank where the source is a lane or a keep-staged spot is set
	// (the Edge's CoreNodeKinds.NoStagingRefusal), which this table cannot say.
	//
	// D2 RESOLVED: OutboundDestination is Required at save, as D1. The
	// dispatcher already refused to build robot B's leg without one; the
	// refusal now arrives on the field, before START.
	tr := steadyBase()
	noChoreography(tr)
	tr[PayloadCode] = Required
	tr[InboundStaging] = Used
	tr[OutboundStaging] = Used
	tr[OutboundDestination] = Required
	tr[KeepStagedNode] = Used
	rows[protocol.SwapModeTwoRobot] = tr

	// two_robot_press_index: the cell with positions. Everything the
	// noChoreography profile forbids is this mode's to use.
	//
	// D5 RESOLVED BY DELETION, and it is the only one on the list that no code
	// change closed. InboundStaging / OutboundStaging are Used here — the
	// staged tooling changeover reads to-claim InboundStaging
	// (changeover_tooling.go) and the composer draws both columns. The
	// disagreement was the claim modal's claimForbiddenFields, a hand-written
	// drop list that cleared both at save whatever this table said. U9d deleted
	// that modal; what replaced it wipes a field only where this table says
	// Forbidden (composer-model.js clearForbidden), so a Used column is now
	// kept by construction. Pinned in
	// shingo-edge/www/testdata/static/js/pages/composer-fields.characterization.test.js,
	// which derives its expectation from Steady rather than listing fields.
	pi := steadyBase()
	pi[PayloadCode] = Required
	pi[PairedCoreNode] = Required
	pi[OutboundDestination] = Required
	pi[AutoPush] = Forbidden
	// ReuseCompatibleBins is Unused, and press-index was its only user. The
	// no-swap shortcut it armed is baked in (2026-09-09): a drained produce
	// position whose next style makes the same part is not swapped, without
	// anyone opting in. Unused rather than Forbidden on purpose — the seven
	// Hopkinsville rows that carry it keep their value, because clearing a
	// column at save is a data change and this is a UI one.
	pi[ReuseCompatibleBins] = Unused
	pi[KeepStagedNode] = Used
	rows[protocol.SwapModeTwoRobotPressIndex] = pi

	// sequential: A/B cycling by direct trips, no staging hop: where the old
	// bin goes and where the new carrier comes from. The partner position is
	// Used, not Required (final brief 2b): a sequential position with no
	// partner is a one-node line, whose two orders name its own node only and
	// whose changeover is one leg at it (the Edge engine's
	// TestBuildSwapChangeoverSteps_SequentialUnpaired_OneLegAtItsNode).
	sq := steadyBase()
	noChoreography(sq)
	sq[PayloadCode] = Required
	sq[PairedCoreNode] = Used
	sq[OutboundDestination] = Required
	sq[InboundSource] = Required
	// Inbound staging is where a tool change holds the incoming carrier: Used.
	// A claim that marks a position saves without one: the carrier then waits
	// at its source (the owner's fifth answers, 2026-11-28, rule 2; the Edge's
	// TestValidateNodeClaim_AToolChangeWithNoPickSaves). Outbound staging is
	// Used for the carry-over Out and back alone, as on a 2-Robot Swap.
	sq[InboundStaging] = Used
	sq[OutboundStaging] = Used
	sq[KeepStagedNode] = Used
	rows[protocol.SwapModeSequential] = sq

	// manual_swap: a loader or unloader card. Core owns the loader's payload
	// set from the loader board, so the edge-side payload is cleared at save
	// and the groups the board owns are hidden with their values carried
	// through. A loader does not drive, so key routes are refused.
	//
	// D6: OutboundDestination is Required (the store and the validator both
	// refuse a blank one — the post-swap bin has nowhere to go) and the editor
	// HIDES the group; the stored value round-trips through the hidden input.
	ms := steadyBase()
	noChoreography(ms)
	toolChangeNone(ms)
	ms[OutboundDestination] = Required
	ms[PayloadCode] = Forbidden
	ms[KeyRoute] = Forbidden
	ms[KeyTask] = Forbidden
	ms[AutoPush] = Used // consume only; produce is overridden in Steady
	// A loader card's count is a person's (the PLC tick skips manual_swap
	// claims), so there is no tick for a pack to stop.
	ms[StrictPack], ms[PackTolerancePct], ms[HoldLimit] = Forbidden, Forbidden, Forbidden
	for _, f := range []Field{
		ReorderPoint, AutoReorder, LinesideSoftThreshold,
		InboundStaging, OutboundStaging, InboundSource,
		AutoConfirm,
	} {
		ms[f] = Unused
	}
	rows[protocol.SwapModeManualSwap] = ms

	// simple: RETIRED as a configurable mode; the save path refuses it before
	// asking about routing. The row exists because the editor can still be
	// handed a legacy row in this mode, and this is what it does with one: no
	// choreography fields, no staging, and the staging values cleared at save
	// exactly as for sequential. It is also the answer for a mode this package
	// does not know at all — see Steady.
	simple := steadyBase()
	noChoreography(simple)
	toolChangeNone(simple)
	simple[PayloadCode] = Required
	simple[InboundStaging] = Forbidden
	simple[OutboundStaging] = Forbidden
	rows[protocol.SwapModeSimple] = simple

	return rows
}

// steadyTable is steadyRows built ONCE. It is a constant function of the
// package's own tables — nothing outside can change what it answers — and it
// was being rebuilt on every call: a map of every field for every row, per
// validated claim, per cell, per preview. The Edge's composer previews
// every 400 ms while a flow is edited.
//
// Steady still copies the row it hands out, so a caller that writes into its
// answer cannot reach this.
var steadyTable = steadyRows()

// Steady answers the unary question: for a claim of this role in this mode,
// what does each field mean. Total over Fields(); a fresh map each call.
//
// ROLE. Few entries depend on it: the lineside soft threshold is a
// consume-side idea and is not offered on a produce claim; a partial is a
// produce carrier's; the pack cap is a produce setting; auto-push is a consume
// manual_swap (unloader) fact. A blank or unknown role reads as consume, which
// is what the Edge's UpsertClaim stores for one.
//
// UNKNOWN MODE. A mode with no row — blank, a typo, the Edge's in-memory
// press_position marker — answers as the retired "simple" row does: no
// choreography-specific field is used. That is exactly what every reader did
// before the table existed (a switch with no matching arm, a set of mode
// booleans all false), so the findings that accompany the swap_mode refusal
// keep their shape. Use HasRow to tell the cases apart.
func Steady(role protocol.ClaimRole, mode protocol.SwapMode) map[Field]Need {
	rows := steadyTable
	row, ok := rows[mode]
	if !ok {
		row = rows[protocol.SwapModeSimple]
	}
	out := make(map[Field]Need, len(row))
	for f, n := range row {
		out[f] = n
	}
	if role != protocol.ClaimRoleProduce {
		role = protocol.ClaimRoleConsume
	}
	// A partial is a produce carrier that left unfinished: a consume claim has
	// none to route, and a loader card's claim is not published to Core.
	if role == protocol.ClaimRoleProduce {
		out[LinesideSoftThreshold] = Unused
		if mode == protocol.SwapModeManualSwap {
			out[AutoPush] = Forbidden
			out[PartialDestination] = Unused
		}
	} else {
		out[PartialDestination] = Unused
		// A consume tick draws its bin down: there is no pack for it to stop
		// at, so the cap is a produce setting.
		out[StrictPack], out[PackTolerancePct], out[HoldLimit] = Forbidden, Forbidden, Forbidden
	}
	return out
}

// HasRow reports whether the type has save rules of its own. Steady answers a
// type with none as the retired "simple" row does (so the findings beside the
// type's refusal keep their shape); a caller that must not read that answer as
// the type's own asks this first.
func HasRow(mode protocol.SwapMode) bool {
	_, ok := steadyTable[mode]
	return ok
}

// StrictModes are the types whose row is enforced IN FULL at save: every
// Required entry refused blank and every Forbidden entry refused populated.
// For a type outside it the Forbidden entries are refused only where a reader
// has a rule of its own for the field (the Edge's ValidateNodeClaim: a tool
// change's marks, refill_by, key_route, the carry-over disposition, the
// keep-staged spot), and the editor clears the rest. Three readers ask this
// one list, so a type joins it for all of them at once: the Edge's two doors
// (domain.SteadyViolations, at ValidateNodeClaim and at the store's
// modeArmViolation) and Core's plant-spec checker (plantspec Validate).
//
// single_robot (D4). NOT sequential, which D4 also named, and the reason is
// measured rather than argued: the Edge engine's runtime test corpus seeds
// sequential claims as its default shape at 141 sites in ~35 files — no A/B
// partner (87), outbound staging populated (36), inbound staging populated
// (11), no destination (7) — because a sequential claim runs steady-state
// replenishment by direct trips and needs none of those until a changeover.
// Enforcing the row at the Edge's store refuses every one of those seeds. The
// Edge's API already refuses the same claims (validateSwapModeRouting's
// sequential arm), no live sequential claim exists at either plant, and
// re-shaping 141 fixtures is a change of its own; the store-side half stays
// pinned (shingo-edge store TestStoreStillAcceptsWhatFlowspecRefuses) until
// the owner rules.
//
// Not the others either: two_robot, two_robot_press_index and manual_swap
// carry Forbidden entries that only the editor enforces today (D7, pinned in
// shingo-edge domain TestFlowspecMatchesValidateNodeClaim; the two paired
// positions excepted, which the Edge store's save drops on a mode that names
// none rather than refusing, NodeClaimInput.SavedPair), and widening this list
// is a behaviour change with its own commit and its own plant query — a
// populated field the store starts refusing is a claim that refuses to
// re-save, and a spec Core's checker starts refusing.
func StrictModes() []protocol.SwapMode {
	return []protocol.SwapMode{protocol.SwapModeSingleRobot}
}

// CorePicks reports whether a claim's field names where Core picks the node:
// the claim's inbound source, its outbound destination and its partial
// destination. There a claim names a node group or a node in no group, never
// one member of a group: Core picks a group's member by the group's rules
// (owner, 2026-11-11). No member is an exception, a loader's window, home or
// buffer slot included (owner, 2026-11-28 19:22, "ok no exception", which took
// back the loader-home arm of that day's second answers). A staging spot names
// the exact node, and this is not its rule.
//
// Both sides ask it, each wording the refusal its own way: Core's plant-spec
// checker (plantspec Validate) and the Edge's save (domain.CoreNodeKinds
// LegRefusal, which asks every destination leg as an outbound destination, the
// containment destination included: a column of the Edge's claim and of Core's
// mirror, but no field of this table, and a plant spec has no key for it). The
// shared save-rules golden pins the two answers side by side (its
// group_member_* and loader_home_member_* rows).
func CorePicks(f Field) bool {
	return f == InboundSource || f == OutboundDestination || f == PartialDestination
}

// KeptSpotRefused reports whether a claim's keep-staged spot is refused at
// save: keep-staged is a switch on the claim's inbound staging, not a node of
// its own (owner, 2026-11-28, second answers 1b, restating his 2026-10-16
// ruling: "they need inbound staging turned on and that's the node keep staged
// should use"), so a claim that names a keep_staged_node names its inbound
// staging there, and names one. keep is the claim's keep_staged_node, staging
// its inbound_staging; a blank keep is keep-staged off and refuses nothing.
// Every configurable swap type; the types whose row forbids a spot refuse it
// anyway.
//
// Both sides ask it, each in its own words: Core's plant-spec checker
// (plantspec Validate) and the Edge's save at both doors (domain
// ValidateNodeClaim, store/processes UpsertClaim). The shared save-rules
// golden pins the three answers side by side (its keep_staged_* rows).
func KeptSpotRefused(keep, staging string) bool { return keep != "" && keep != staging }
