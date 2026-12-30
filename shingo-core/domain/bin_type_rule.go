package domain

import (
	"slices"

	"shingo/protocol"
)

// BinTypeRule is payload_bin_types for one payload, resolved to a list: which
// carrier types may hold the part. A door loads it once per call and passes it
// down as a value, because the predicates it binds run per candidate bin
// (binresolver.BinUnavailableReason, binsource.RejectReason): a read per bin
// would be an N+1 on the dispatch path and I/O inside binsource (PIN:
// TestBinTypeRuleBindsBothPredicates).
//
// Where the payload has rows only those types may carry it; a payload with no
// rows constrains nothing, as helpers.PayloadBinTypeRuleArm's OR NOT EXISTS
// reads it (PIN: TestBinTypeRule_NoRulesPermitsEverything). A nil list is "no
// rows", a non-nil empty one "carryable by nothing", which refuses every type
// (PIN: TestBinTypeRule_EmptyRuleRefusesEverything). The zero value is
// unrestricted, for a door that asks for a bin without naming a part (PIN:
// TestBinTypeRule_ZeroValueIsUnrestricted).
type BinTypeRule struct {
	// allowed is nil when the payload has no payload_bin_types rows at all.
	// Unexported so the nil-vs-empty distinction cannot be flattened by a
	// caller building the struct literally.
	allowed []int64
	// totes is how many of the allowed types are tote carriers (they state
	// their totes per layer, protocol.IsToteType): 0 for the zero rule, which
	// names no type and permits every one.
	totes int
}

// NewBinTypeRule builds the rule for one payload from the bin-type ids
// payload_bin_types names for it, and those of them that are tote carriers
// (toteIDs, nil for none; an id outside binTypeIDs is not one the rule names).
// A nil binTypeIDs means the payload has no rows and constrains nothing; a
// non-nil empty slice means it is described as carryable by nothing and
// refuses every type.
func NewBinTypeRule(binTypeIDs, toteIDs []int64) BinTypeRule {
	if binTypeIDs == nil {
		return BinTypeRule{}
	}
	// A copy, so a caller's later write to its slice moves no rule; Clone keeps
	// an empty list non-nil.
	allowed := slices.Clone(binTypeIDs)
	totes := 0
	for _, id := range toteIDs {
		if slices.Contains(allowed, id) {
			totes++
		}
	}
	return BinTypeRule{allowed: allowed, totes: totes}
}

// PermitsATote reports whether a tote carrier may hold the payload: true for
// the zero rule, and for a rule with rows where it names one (PIN:
// TestBinTypeRule_PermitsATote). A part on no tote carrier cannot be wanted at
// a height, tops & bottoms included, so a wait for one is a configuration to
// fix, not a shortage (plan.CauseFinderNoToteCarrier).
func (r BinTypeRule) PermitsATote() bool { return r.allowed == nil || r.totes > 0 }

// Permits reports whether a carrier of binTypeID may hold the payload this rule
// was built for: the carrier rule both modules ask (protocol.MayRide), over
// ids. Unrestricted (the zero value) permits everything.
// PIN: TestCarrierVectors_CoresFenceAgrees
func (r BinTypeRule) Permits(binTypeID int64) bool {
	return protocol.MayRide(r.allowed, binTypeID)
}

// Restricts reports whether the rule constrains anything: true when the
// payload has rows. The loader group's member ranking reads it to decide
// whether a cart of unknown type may sit on a home pinned to the payload
// (binresolver's GroupResolver.memberRung); Permits decides a known type.
func (r BinTypeRule) Restricts() bool { return r.allowed != nil }
