package domain

import (
	"slices"

	"shingo/protocol"
	"shingo/shared/claimrules"
	"shingoedge/domain/flowspec"
)

// ClaimHas reports whether a stored claim carries a value for the named
// field — the one accessor every reader of flowspec's tables uses to ask "is
// this field blank" (a Required check) or "is this field populated" (a
// Forbidden check), so the two questions cannot drift apart per reader.
//
// "Has a value" is the value-level rule the editor's drop note already uses:
// a non-empty string, a true flag, a non-zero number, a non-empty list. The
// carry-over disposition is the one exception — blank reads as replace, so
// replace is the absence of an opinion and does not count as a value.
//
// TOTAL OVER flowspec.Fields(), and TestClaimAccessorsAreTotal says so: a
// field added to the table without a case here reads as "never set", which
// would make a Required check refuse every claim and a Forbidden check refuse
// none. An unknown field is false for the same reason it is a test failure.
func ClaimHas(c *NodeClaim, f flowspec.Field) bool {
	if c == nil {
		return false
	}
	if has, ok := strictPackHas(f, c.StrictPack, c.PackTolerancePct, c.HoldLimit); ok {
		return has
	}
	switch f {
	case flowspec.InboundStaging:
		return c.InboundStaging != ""
	case flowspec.OutboundStaging:
		return c.OutboundStaging != ""
	case flowspec.PairedCoreNode:
		return c.PairedCoreNode != ""
	case flowspec.OutboundDestination:
		return c.OutboundDestination != ""
	case flowspec.InboundSource:
		return c.InboundSource != ""
	case flowspec.PayloadCode:
		return c.PayloadCode != ""
	case flowspec.AllowedPayloadCodes:
		return len(c.AllowedPayloadCodes) > 0
	case flowspec.ReorderPoint:
		return c.ReorderPoint != 0
	case flowspec.AutoReorder:
		return c.AutoReorder
	case flowspec.LinesideSoftThreshold:
		return c.LinesideSoftThreshold != 0
	case flowspec.Sequence:
		return c.Sequence != 0
	case flowspec.KeepStagedNode:
		return c.KeepStagedNode != ""
	case flowspec.CurtainRequired:
		return c.CurtainRequired
	case flowspec.ChangeoverEvacNodes:
		return len(c.ChangeoverEvacNodes) > 0
	case flowspec.PartialDestination:
		return c.PartialDestination != ""
	case flowspec.ChangeoverCarryoverDisposition:
		return c.ChangeoverCarryoverDisposition != "" && c.ChangeoverCarryoverDisposition != CarryoverReplace
	case flowspec.ChangeoverPairedStaging:
		return c.ChangeoverPairedStaging != ""
	case flowspec.ReuseCompatibleBins:
		return c.ReuseCompatibleBins
	case flowspec.RefillBy:
		return c.IndexRobotFetches()
	case flowspec.AutoConfirm:
		return c.AutoConfirm
	case flowspec.AutoPush:
		return c.AutoPush
	case flowspec.KeyRoute:
		return len(c.KeyRoute) > 0
	case flowspec.KeyTask:
		return c.KeyTask != ""
	}
	return false
}

// ClaimInputHas is ClaimHas for the write shape. The pointer-typed fields
// follow their contract: nil is "no opinion", which is not a value.
func ClaimInputHas(in NodeClaimInput, f flowspec.Field) bool {
	if has, ok := strictPackHas(f, in.StrictPack, in.PackTolerancePct, in.HoldLimit); ok {
		return has
	}
	switch f {
	case flowspec.InboundStaging:
		return in.InboundStaging != ""
	case flowspec.OutboundStaging:
		return in.OutboundStaging != ""
	case flowspec.PairedCoreNode:
		return in.PairedCoreNode != ""
	case flowspec.OutboundDestination:
		return in.OutboundDestination != ""
	case flowspec.InboundSource:
		return in.InboundSource != ""
	case flowspec.PayloadCode:
		return in.PayloadCode != ""
	case flowspec.AllowedPayloadCodes:
		return len(in.AllowedPayloadCodes) > 0
	case flowspec.ReorderPoint:
		return in.ReorderPoint != 0
	case flowspec.AutoReorder:
		return in.AutoReorder != nil && *in.AutoReorder
	case flowspec.LinesideSoftThreshold:
		return in.LinesideSoftThreshold != 0
	case flowspec.Sequence:
		return in.Sequence != nil && *in.Sequence != 0
	case flowspec.KeepStagedNode:
		return OptValue(in.KeepStagedNode) != ""
	case flowspec.CurtainRequired:
		return in.CurtainRequired
	case flowspec.ChangeoverEvacNodes:
		return len(OptValue(in.ChangeoverEvacNodes)) > 0
	case flowspec.PartialDestination:
		return in.PartialDestination != ""
	case flowspec.ChangeoverCarryoverDisposition:
		d := OptValue(in.ChangeoverCarryoverDisposition)
		return d != "" && d != CarryoverReplace
	case flowspec.ChangeoverPairedStaging:
		return OptValue(in.ChangeoverPairedStaging) != ""
	case flowspec.ReuseCompatibleBins:
		return in.ReuseCompatibleBins
	case flowspec.RefillBy:
		return in.RefillBy != nil && in.RefillBy.OrDefault() != protocol.RefillByClearingRobot
	case flowspec.AutoConfirm:
		return in.AutoConfirm
	case flowspec.AutoPush:
		return in.AutoPush
	case flowspec.KeyRoute:
		return len(OptValue(in.KeyRoute)) > 0
	case flowspec.KeyTask:
		return OptValue(in.KeyTask) != ""
	}
	return false
}

// strictPackHas is ClaimHas and ClaimInputHas for strict pack, its tolerance
// and its hold limit, which read alike off a claim and its write shape (a true
// flag, a non-zero number): ok is false for every other field. One reader for
// the three, ahead of each switch, which also keeps both switches inside the
// funlen ceiling.
func strictPackHas(f flowspec.Field, strict bool, pct, holdLimit int) (has, ok bool) {
	switch f {
	case flowspec.StrictPack:
		return strict, true
	case flowspec.PackTolerancePct:
		return pct != 0, true
	case flowspec.HoldLimit:
		return holdLimit != 0, true
	}
	return false, false
}

// StrictSteadyModes are the modes whose Steady row is enforced IN FULL at
// both write paths — every Required entry refused blank and every Forbidden
// entry refused populated — by ValidateNodeClaim at the API and by
// UpsertClaim at the store, both through SteadyViolations, so the two cannot
// disagree. The list is the shared table's (claimrules.StrictModes, which
// says why it is single_robot only, the D4 hold), so Core's plant-spec
// checker enforces the same rows in full.
func StrictSteadyModes() []protocol.SwapMode { return claimrules.StrictModes() }

// SteadyViolation is one field a claim lacks or carries against its mode's
// row: Need is Required for a blank Required field, Forbidden for a populated
// Forbidden one.
type SteadyViolation struct {
	Field flowspec.Field
	Need  flowspec.Need
}

// SteadyViolations lists what a claim in a STRICT mode gets wrong against
// flowspec.Steady, in flowspec.Fields order: every Required field that is
// blank and every Forbidden field that is populated. A mode outside
// StrictSteadyModes yields nothing — its rules are the arms the two write
// paths already carry by name — and so does a mode with no row of its own
// (blank, a typo, the in-memory press_position marker): the allowlist refuses
// it before anyone asks about its fields.
func SteadyViolations(in NodeClaimInput) []SteadyViolation {
	if !flowspec.Known(in.SwapMode) || !slices.Contains(StrictSteadyModes(), in.SwapMode) {
		return nil
	}
	row := flowspec.Steady(in.Role, in.SwapMode)
	var out []SteadyViolation
	for _, f := range flowspec.Fields() {
		switch row[f] {
		case flowspec.Required:
			if !ClaimInputHas(in, f) {
				out = append(out, SteadyViolation{Field: f, Need: flowspec.Required})
			}
		case flowspec.Forbidden:
			if ClaimInputHas(in, f) {
				out = append(out, SteadyViolation{Field: f, Need: flowspec.Forbidden})
			}
		}
	}
	return out
}
