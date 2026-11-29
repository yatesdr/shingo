// Package flowspec is the Edge's reading of which claim fields each swap mode
// uses, requires and refuses: Steady(role, mode), the unary question the save
// path and the editor ask of one claim.
//
// THE TABLE IS SHARED (brief M, 2026-11-28: the owner's "unify and extract").
// Its rows, its Field and its Need live in shared/claimrules, where Core's
// plant-spec checker can read the same rows; Field and Need here are type
// aliases of that package's and Steady, Fields, RoutingFields and
// RequiredFields hand its answers through, so the Edge's readers keep their
// names and there is no second copy (TestFlowspecReadsTheSharedTable). What
// stays here is the Edge's own: the fields' words (Label), the facts a
// position running a type has (Facts), the composer's export (Export), the
// in-memory press_position marker, and the two roles in the editor's order.
//
// The admin page's three are gone: U9d deleted its claim modal, and the
// composer that replaced it reads this package's Document instead of carrying
// lists of its own. The JS readers named in the rows' comments
// (claimrules.steadyRows) are that one reader seen from four angles — see
// Document.
//
// WHAT A CHANGEOVER NEEDS IS NOT HERE. A changeover reads fields off both
// styles at a position, which no single claim can be asked at save; the
// planner's builders say what each swap needs and which style lacks it
// (engine buildChangeoverSwap, cannotPlanError), and the save preview asks
// the planner (engine planFindings). Side below names those two styles.
//
// FAITHFUL, NOT CORRECTED. The table records what the readers do today,
// divergences included. Where readers disagree about a (mode, field), Steady
// carries the save-time validator's answer and the disagreement is pinned by
// name in the tests — TestFlowspecPinsKnownDisagreements — rather than quietly
// resolved. Resolving one is a behaviour change and gets its own commit.
//
// NO IMPORTS FROM engine, store OR www, and none from domain either: domain
// consults this package, so an import back would be a cycle. The one domain
// constant the planner needs (the press_position marker) is defined here and
// aliased there for the same reason.
package flowspec

import (
	"encoding/json"

	"shingo/protocol"
	"shingo/shared/claimrules"
)

// Need is what a mode makes of a field: the shared table's (claimrules.Need,
// which says what each answer means), under the name the Edge's readers use.
type Need = claimrules.Need

// The four answers and the zero value, as claimrules states them.
const (
	Unspecified = claimrules.Unspecified
	Required    = claimrules.Required
	Used        = claimrules.Used
	Unused      = claimrules.Unused
	Forbidden   = claimrules.Forbidden
)

// Field names a claim column, by its WIRE name: the shared table's
// (claimrules.Field), under the name the Edge's readers use.
type Field = claimrules.Field

// The claim columns the table consults, as claimrules states them (in its
// canonical order, whose first five are the routing fields).
const (
	InboundStaging      = claimrules.InboundStaging
	OutboundStaging     = claimrules.OutboundStaging
	PairedCoreNode      = claimrules.PairedCoreNode
	OutboundDestination = claimrules.OutboundDestination
	InboundSource       = claimrules.InboundSource

	PayloadCode                    = claimrules.PayloadCode
	AllowedPayloadCodes            = claimrules.AllowedPayloadCodes
	ReorderPoint                   = claimrules.ReorderPoint
	AutoReorder                    = claimrules.AutoReorder
	LinesideSoftThreshold          = claimrules.LinesideSoftThreshold
	Sequence                       = claimrules.Sequence
	KeepStagedNode                 = claimrules.KeepStagedNode
	ChangeoverEvacNodes            = claimrules.ChangeoverEvacNodes
	ChangeoverCarryoverDisposition = claimrules.ChangeoverCarryoverDisposition
	ChangeoverPairedStaging        = claimrules.ChangeoverPairedStaging
	ReuseCompatibleBins            = claimrules.ReuseCompatibleBins
	RefillBy                       = claimrules.RefillBy
	AutoConfirm                    = claimrules.AutoConfirm
	AutoPush                       = claimrules.AutoPush
	KeyRoute                       = claimrules.KeyRoute
	KeyTask                        = claimrules.KeyTask
	PartialDestination             = claimrules.PartialDestination
	CurtainRequired                = claimrules.CurtainRequired
	StrictPack                     = claimrules.StrictPack
	PackTolerancePct               = claimrules.PackTolerancePct
	HoldLimit                      = claimrules.HoldLimit
)

const (
	// SwapMode and Role are NOT columns the per-mode matrices consult — they
	// are the two discriminants the matrices are keyed BY, so they are not in
	// the shared table's fields (Fields()). They are here because they are claim
	// field names that surfaces have to WORD, and the words belong in the one
	// table with the rest (owner ruling F3): the preset compare listed
	// "swaps" and "role" beside "inbound staging" from a second table of its
	// own, so a field's name depended on which screen had printed it.
	SwapMode Field = "swap_mode"
	Role     Field = "role"
)

// fieldLabels is the diagnostic wording for each field — the field the
// changeover planner names when it cannot plan a position (engine
// cannotPlanError), which the operator sees in START's refusal. One name
// per field on every surface (F27): the editor's refusals say "a paired core
// node" for a press index and a sequential alike.
var fieldLabels = map[Field]string{
	InboundStaging:                 "Inbound staging",
	OutboundStaging:                "Outbound staging",
	PairedCoreNode:                 "Paired core node",
	OutboundDestination:            "Outbound destination",
	InboundSource:                  "Inbound source",
	PayloadCode:                    "Part",
	AllowedPayloadCodes:            "Allowed parts",
	ReorderPoint:                   "Reorder point",
	AutoReorder:                    "Auto reorder",
	LinesideSoftThreshold:          "Lineside soft threshold",
	Sequence:                       "Board order",
	KeepStagedNode:                 "Keep staged node",
	ChangeoverEvacNodes:            "Tool change",
	ChangeoverCarryoverDisposition: "Carry-over disposition",
	ChangeoverPairedStaging:        "Paired inbound staging",
	ReuseCompatibleBins:            "Reuse compatible bins",
	RefillBy:                       "Next carrier",
	AutoConfirm:                    "Auto confirm",
	AutoPush:                       "Auto push",
	KeyRoute:                       "Key route",
	KeyTask:                        "Key task",
	PartialDestination:             "Partials go to",
	CurtainRequired:                "Curtain required",
	StrictPack:                     "Strict pack",
	PackTolerancePct:               "Pack tolerance %",
	HoldLimit:                      "Most held off the cart",
	SwapMode:                       "Swap mode",
	Role:                           "Role",
}

// Fields returns every field the table knows, in its canonical order
// (claimrules.Fields). A fresh slice each call.
func Fields() []Field { return claimrules.Fields() }

// RoutingFields returns the five fields a swap mode's choreography drives, in
// the order the save-time routing check reports them (claimrules.RoutingFields).
func RoutingFields() []Field { return claimrules.RoutingFields() }

// Label is the diagnostic name of a field. Unknown fields label as their wire
// name rather than as nothing, so a message about one still names it.
func Label(f Field) string {
	if l, ok := fieldLabels[f]; ok {
		return l
	}
	return string(f)
}

// SwapModePressPosition marks a per-position claim synthesized from a
// press-index parent during a changeover — one physical position treated as an
// independent slot. It is NEVER PERSISTED (UpsertClaim's allowlist rejects it)
// and never reaches Steady; the changeover planner builds its swap itself
// (engine buildChangeoverSwap). Defined here
// rather than in domain because domain imports this package; domain aliases it.
const SwapModePressPosition protocol.SwapMode = "press_position"

// Roles returns the two claim roles in the order the editor offers them.
func Roles() []protocol.ClaimRole {
	return []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce}
}

// Known reports whether mode has a Steady row of its own. The retired "simple"
// does — the editor can still be handed a legacy row in that mode and the
// table says what it does with one — so this is AllSwapModes, not the
// configurable subset.
func Known(mode protocol.SwapMode) bool {
	for _, m := range protocol.AllSwapModes() {
		if m == mode {
			return true
		}
	}
	return false
}

// ── Steady ────────────────────────────────────────────────────────────

// Steady answers the unary question: for a claim of this role in this mode,
// what does each field mean. It is the shared table's answer
// (claimrules.Steady, which says how role and an unknown mode read), handed
// through: total over Fields(), a fresh map each call.
func Steady(role protocol.ClaimRole, mode protocol.SwapMode) map[Field]Need {
	return claimrules.Steady(role, mode)
}

// ── Changeover ────────────────────────────────────────────────────────

// Side names which style of a changeover a field is read from: a finding's
// side (domain.NodeFinding), and the side the planner names when a position
// cannot be planned. What each swap needs is its builder's to say (engine
// buildChangeoverSwap).
type Side string

const (
	SideFrom Side = "from" // the outgoing style's claim
	SideTo   Side = "to"   // the incoming style's claim
)

// ── Export ────────────────────────────────────────────────────────────

// Document is the JSON shape of both tables, for the readers that are not Go.
//
// ONE READER, AND IT IS THE COMPOSER'S MODEL. composer-model.js takes this as
// its oracle: steadyRow looks a (role, mode) row up in it, and rowFields,
// advancedShows, clearForbidden and clearForbiddenAdvanced are all that row
// read four ways. This said the admin page derived claimFieldVisibility and
// claimForbiddenFields from it and that the composer's model "will" — both
// halves are now wrong in the same direction: U9d deleted the admin page's
// claim modal and the model is the reader that arrived.
//
// Keys are wire names; needs are their lower-case names.
type Document struct {
	Fields        []Field                                                     `json:"fields"`
	RoutingFields []Field                                                     `json:"routing_fields"`
	Labels        map[Field]string                                            `json:"labels"`
	Roles         []protocol.ClaimRole                                        `json:"roles"`
	Modes         []protocol.SwapMode                                         `json:"modes"`
	Steady        map[protocol.ClaimRole]map[protocol.SwapMode]map[Field]Need `json:"steady"`
	// StagingRead is what reads each staging field, by type (StagingReads):
	// the one place every setup screen asks whether a staging shows ("read
	// here", the owner's fifth answers rule 3). composer-model.js carries a copy
	// for the station's picture, held to this by composer-model.test.js.
	StagingRead map[protocol.SwapMode]map[Field]StagingRead `json:"staging_read"`
}

// Export renders the table. Steady is rendered for every role and every mode
// with a row of its own (Known). Deterministic:
// slices are in canonical order and encoding/json sorts map keys.
func Export() Document {
	doc := Document{
		Fields:        Fields(),
		RoutingFields: RoutingFields(),
		Labels:        map[Field]string{},
		Roles:         Roles(),
		Modes:         protocol.ConfigurableSwapModes(),
		Steady:        map[protocol.ClaimRole]map[protocol.SwapMode]map[Field]Need{},
		StagingRead:   map[protocol.SwapMode]map[Field]StagingRead{},
	}
	for _, mode := range protocol.ConfigurableSwapModes() {
		doc.StagingRead[mode] = StagingReads(mode)
	}
	for f, l := range fieldLabels {
		doc.Labels[f] = l
	}
	for _, role := range Roles() {
		doc.Steady[role] = map[protocol.SwapMode]map[Field]Need{}
		for _, mode := range protocol.AllSwapModes() {
			doc.Steady[role][mode] = Steady(role, mode)
		}
	}
	return doc
}

// ExportJSON is Export as indented JSON with a trailing newline — the exact
// bytes of the golden flowspec.json and of the block embedded in the admin
// page, so a drift test can compare them verbatim.
func ExportJSON() ([]byte, error) {
	b, err := json.MarshalIndent(Export(), "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// RequiredFields lists the Required entries of a Steady row in canonical
// order (claimrules.RequiredFields) — the shape the agreement tests compare
// against a validator's findings.
func RequiredFields(row map[Field]Need) []Field { return claimrules.RequiredFields(row) }
