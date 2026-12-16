// Package claimrules is the one table of which claim fields each swap type
// requires, uses, leaves unused and forbids: Steady(role, mode), asked of one
// claim at save. The Edge asks it at both doors (domain ValidateNodeClaim,
// store/processes modeArmViolation) and in its composer, under flowspec's
// names for this package's; Core's plant-spec checker asks it too (plantspec
// Claim.typeRowFindings), so a spec Core passes is a claim the Edge saves.
// Each side keeps its own wording and cross-field checks; shared/saverules
// holds both sides' answers case by case. What a changeover needs reads two
// styles at once and is not here (the Edge engine's buildChangeoverSwap).
//
// PIN: TestRowsAreBoundOnlyHere, TestFlowspecReadsTheSharedTable
package claimrules

import "shingo/protocol"

// Need is what a mode makes of a field. There are four answers because the
// editor hides a field two ways: an Unused one keeps its stored value
// (lineside_soft_threshold on a produce claim), a Forbidden one is cleared
// (paired_core_node on a single_robot claim).
type Need uint8

const (
	// Unspecified is the zero value: the table has no entry, so a consumer
	// that sees it asked about a field this package does not know. The rows
	// are total over Fields(). PIN: TestFlowspecTablesAreTotal
	Unspecified Need = iota
	// Required: the mode cannot run without it. Refused blank at save; the
	// editor offers it.
	Required
	// Used: the mode reads it. Offered by the editor, saved as entered.
	Used
	// Unused: the mode does not read it. The editor does not offer it and
	// keeps the stored value.
	Unused
	// Forbidden: the mode must not carry it. The editor clears it when the
	// mode or role changes (composer-model.js clearForbidden); the server
	// refuses it where it has a rule for the field (StrictModes).
	Forbidden
)

var needNames = map[Need]string{
	Unspecified: "",
	Required:    "required",
	Used:        "used",
	Unused:      "unused",
	Forbidden:   "forbidden",
}

// String satisfies fmt.Stringer. Unspecified renders empty: it is the absence
// of an answer and should not read like one.
func (n Need) String() string { return needNames[n] }

// MarshalText renders the lower-case name the JSON export and the editor use.
func (n Need) MarshalText() ([]byte, error) { return []byte(n.String()), nil }

// Field names a claim column by its wire name: the json tag on the Edge's
// NodeClaimInput, the style_node_claims column and the plant spec's yaml key,
// which are one string. The Edge editor's state keys and its planner's
// labels map from it.
type Field string

// The claim columns the readers consult. The first five are the routing
// fields, the ones a swap mode's choreography drives, in the order the Edge's
// validateSwapModeRouting reports them (RoutingFields).
// PIN: TestFlowspecRoutingFieldsOrder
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
	// ChangeoverPairedStaging is where a press's paired position's new bin
	// waits during a tool change until Tooling done, picked on the Tool change
	// setting; the press's own node's is its inbound staging. Read only by a
	// tool change on a type with a second position (the Edge engine's
	// toolChangeHoldAt, which says where a blank one waits). Edge-only: no
	// wire field and no plant-spec key (plantspec specless).
	ChangeoverPairedStaging Field = "changeover_paired_staging"
	ReuseCompatibleBins     Field = "reuse_compatible_bins"
	RefillBy                Field = "refill_by"
	AutoConfirm             Field = "auto_confirm"
	AutoPush                Field = "auto_push"
	KeyRoute                Field = "key_route"
	KeyTask                 Field = "key_task"
	// PartialDestination is where a produce claim's carrier goes when it leaves
	// the line unfinished: a node group holds it to be finished later, an
	// unloader unloads it there. Blank is where a full goes, at its real
	// count. Offered on produce claims only, as "Partials go to".
	PartialDestination Field = "partial_destination"
	// CurtainRequired ties a part to the node's light curtain: its full-bin
	// releases at the node wait for the curtain tag. Used in every mode.
	CurtainRequired Field = "curtain_required"
	// StrictPack caps a produce claim's bound bin at its pack: ticks past the
	// pack are held on the seat for the next bin of the part (the Edge's
	// NodeClaim.StrictPackApplies). Forbidden on consume claims, which draw a
	// bin down, and on loader cards, whose counts are a person's. Not the
	// Edge's StrictSteadyModes, which says how fully a row is enforced at save.
	// PIN: TestStrictPack_ForbiddenOnConsumeAndLoaderClaimsOnly
	StrictPack Field = "strict_pack"
	// PackTolerancePct is a strict claim's miscount tolerance, a percent of
	// the pack: a RELEASE within it of the pack declares the bin full (the
	// Edge's NodeClaim.DeclaresFullAt). Used and Forbidden where StrictPack
	// is; with strict pack off nothing reads it and the save takes it.
	PackTolerancePct Field = "pack_tolerance_pct"
	// HoldLimit is the most parts a strict seat sets aside off the cart, the
	// pile its packer, conveyor or accumulator holds while the cart is full or
	// swapping (the Edge's NodeClaim.HoldCap); past it the pile is dropped and
	// logged. Blank (0) is one pack. Used and Forbidden where StrictPack is.
	HoldLimit Field = "hold_limit"
)

// fieldOrder is the canonical order of every field this package knows, the
// routing fields first.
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

// RoutingFields returns the five fields a swap mode's choreography drives, in
// the order the save's routing check reports them.
func RoutingFields() []Field {
	return []Field{InboundStaging, OutboundStaging, PairedCoreNode, OutboundDestination, InboundSource}
}

// RequiredFields lists the Required entries of a Steady row in canonical
// order, the shape the agreement tests compare with a validator's findings.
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
//
// KeepStagedNode, where a swap fetches its carrier with a spare kept standing,
// is Forbidden here and Used by the four swap modes: the loader card and the
// retired simple have no swap to fetch for, and the Edge's save refuses it
// there, so the editor should clear it rather than keep a value that will not
// save.
func steadyBase() map[Field]Need {
	out := make(map[Field]Need, len(fieldOrder))
	for _, f := range fieldOrder {
		out[f] = Used
	}
	out[KeepStagedNode] = Forbidden
	return out
}

// noChoreography forbids the fields only a pairing mode or an unloader reads:
// the paired position and its tool-change hold, refill_by (the index robot's
// flip) and auto-push, and reuse_compatible_bins, which no mode reads now.
// Modes that use some of them override afterwards. A tool change's marks are
// not here: every line mode a robot serves may mark its positions (the Edge's
// domain.ToolChangePositions); the loader card and the retired simple refuse
// them (toolChangeNone).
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

// steadyRows is Steady's table: one row per mode, role-neutral; Steady applies
// the role-dependent entries on top. Each entry is what a reader does: the
// Required ones match the Edge's validateSwapModeRouting and ValidateNodeClaim's
// payload rule, the Forbidden ones ValidateNodeClaim's refusals, and the
// composer derives its controls and its mode-change wipe from this table
// (composer-model.js advancedShows, clearForbidden). Where a reader once
// disagreed, the Edge's flowspec tests hold what it does now.
// PIN: TestFlowspecPinsKnownDisagreements
func steadyRows() map[protocol.SwapMode]map[Field]Need {
	rows := map[protocol.SwapMode]map[Field]Need{}

	// single_robot: one robot stages the new bin, parks the old one mid-swap
	// and takes it to its destination, which the planner needs at START. Its
	// stagings are both set or both blank (No staging: the direct trip); the
	// Edge's domain.SingleRobotStagingRefusal holds that cross-field rule.
	sr := steadyBase()
	noChoreography(sr)
	sr[PayloadCode] = Required
	sr[InboundStaging] = Used
	sr[OutboundStaging] = Used
	sr[OutboundDestination] = Required
	sr[KeepStagedNode] = Used
	rows[protocol.SwapModeSingleRobot] = sr

	// two_robot: robot A waits at inbound staging, or under the new cart at
	// its source when it is blank (the Edge's CoreNodeKinds.NoStagingRefusal
	// holds where that is refused); robot B takes the old bin straight to its
	// destination, needed at START. The swap never reads outbound staging: a
	// tool change's Out and back does (flowspec.StagingReads).
	tr := steadyBase()
	noChoreography(tr)
	tr[PayloadCode] = Required
	tr[InboundStaging] = Used
	tr[OutboundStaging] = Used
	tr[OutboundDestination] = Required
	tr[KeepStagedNode] = Used
	rows[protocol.SwapModeTwoRobot] = tr

	// two_robot_press_index: the cell with positions, reading what
	// noChoreography forbids but auto-push and reuse_compatible_bins. Both
	// stagings are Used: a tool change reads the inbound, Out and back the
	// outbound (flowspec.StagingReads), and the composer keeps a Used column
	// (composer-fields.characterization.test.js).
	pi := steadyBase()
	pi[PayloadCode] = Required
	pi[PairedCoreNode] = Required
	pi[OutboundDestination] = Required
	pi[AutoPush] = Forbidden
	// Nothing reads reuse_compatible_bins: a changeover plans a position
	// keeping its part Unchanged without an opt-in (the Edge's
	// domain.ChangeoverSituation). Unused, not Forbidden: a row that carries
	// it keeps its value, as clearing a column at save would be a data change
	// made by a UI decision.
	pi[ReuseCompatibleBins] = Unused
	pi[KeepStagedNode] = Used
	rows[protocol.SwapModeTwoRobotPressIndex] = pi

	// sequential: A/B cycling by direct trips, no staging hop. The partner is
	// Used, not Required: with none the position is a one-node line, whose
	// changeover is one leg at its node (the Edge engine's
	// TestBuildSwapChangeoverSteps_SequentialUnpaired_OneLegAtItsNode).
	// PIN: TestFlowspecPinsKnownDisagreements/D3_sequential_has_no_field_set_divergence
	sq := steadyBase()
	noChoreography(sq)
	sq[PayloadCode] = Required
	sq[PairedCoreNode] = Used
	sq[OutboundDestination] = Required
	sq[InboundSource] = Required
	// Inbound staging is where a tool change holds the incoming carrier, and a
	// claim that marks a position saves without one (it waits at its source).
	// Outbound staging is for a tool change's Out and back alone.
	// PIN: TestValidateNodeClaim_AToolChangeWithNoPickSaves
	sq[InboundStaging] = Used
	sq[OutboundStaging] = Used
	sq[KeepStagedNode] = Used
	rows[protocol.SwapModeSequential] = sq

	// manual_swap: a loader or unloader card, whose claim is Core's (the Edge
	// refuses the type at save and synthesizes the claim, Loader.SynthClaim).
	// The loader board owns its payload, a loader does not drive, and its
	// post-swap bin needs a destination; the groups the board owns are Unused,
	// their values kept.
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

	// simple: retired as a configurable mode, and refused at save before its
	// fields are asked about. The row is what the editor makes of a legacy row
	// in this mode (no choreography, no staging), and Steady's answer for a
	// mode with no row.
	simple := steadyBase()
	noChoreography(simple)
	toolChangeNone(simple)
	simple[PayloadCode] = Required
	simple[InboundStaging] = Forbidden
	simple[OutboundStaging] = Forbidden
	rows[protocol.SwapModeSimple] = simple

	return rows
}

// steadyTable is steadyRows built once: it depends on nothing outside this
// package, and the Edge's composer asks Steady on every preview. Steady
// copies the row it hands out, so no caller can write into this.
var steadyTable = steadyRows()

// Steady answers, for a claim of this role in this mode, what each field
// means. Total over Fields(); a fresh map each call.
//
// Few entries depend on the role: the lineside soft threshold, a partial's
// destination and the pack cap, and a manual_swap claim's auto-push. A blank
// or unknown role reads as consume, as the Edge's UpsertClaim stores it.
// PIN: TestFlowspecRoleMovesOnlyTheNamedEntries
//
// A mode with no row (blank, a typo, the Edge's in-memory press_position
// marker) answers as the retired "simple" row does, so the findings beside
// the swap_mode refusal keep their shape; HasRow tells the cases apart.
// PIN: TestFlowspecUnknownModeAnswersAsSimple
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
	// A partial is a produce carrier that left unfinished: a consume claim
	// has none to route, nor has a loader card.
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

// StrictModes are the types whose row is enforced in full at save: every
// Required entry refused blank and every Forbidden entry refused populated.
// Outside it a Forbidden entry is refused only where the Edge's save has a
// rule of its own for the field. The Edge's two doors (SteadyViolations) and
// Core's plant-spec checker ask this one list, so widening it stops a stored
// claim with a populated field from re-saving.
// PIN: TestFlowspecMatchesValidateNodeClaim
//
// Not sequential: its claim needs a destination and a source only at a
// changeover and the Edge engine's tests seed it without, so the Edge's store
// accepts one its API refuses (validateSwapModeRouting).
// PIN: TestStoreStillAcceptsWhatFlowspecRefuses
func StrictModes() []protocol.SwapMode {
	return []protocol.SwapMode{protocol.SwapModeSingleRobot}
}

// CorePicks reports whether a claim's field names where Core picks the node:
// its inbound source, outbound destination and partial destination. There a
// claim names a node group or a node in no group, never one member of a group,
// a loader's window, home or buffer slot included: Core picks a group's member
// by the group's rules. A staging spot names the exact node and is not this
// rule's. Core's plant-spec checker and the Edge's save (domain.CoreNodeKinds
// LegRefusal, which asks the containment destination as a destination too)
// each word the refusal their own way.
// PIN: TestSaveRules_CoresColumn, TestSaveRules_TheEdgesColumns (the golden's group_member_* and loader_home_member_* rows)
func CorePicks(f Field) bool {
	return f == InboundSource || f == OutboundDestination || f == PartialDestination
}

// KeptSpotRefused reports whether a claim's keep-staged spot is refused at
// save: keep-staged is a switch on the claim's inbound staging, not a node of
// its own, so a claim that names a keep_staged_node names its inbound staging
// there. keep is the claim's keep_staged_node, staging its inbound_staging; a
// blank keep is keep-staged off and refuses nothing. Core's plant-spec checker
// and the Edge's save at both doors (domain ValidateNodeClaim, store/processes
// UpsertClaim) ask it, each in its own words.
// PIN: TestSaveRules_CoresColumn, TestSaveRules_TheEdgesColumns (the golden's keep_staged_* rows)
func KeptSpotRefused(keep, staging string) bool { return keep != "" && keep != staging }
