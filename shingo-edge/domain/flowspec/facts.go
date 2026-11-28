package flowspec

import (
	"shingo/protocol"
	"shingo/shared/claimrules"
)

// Facts is what a position running a swap type has: the questions code outside
// the swap door (engine swapAt) asks instead of comparing a type name, so the
// next swap type is a row here and a door arm, not a hunt through the readers
// (brief M, M5). Steady is the same types' save rules; the two are held to
// agree (TestFacts_AgreeWithTheSaveRules).
//
// Three facts are the type's "may": a claim of the type has the thing only
// when a field says so, and NodeClaim's methods read the field
// (ABPartner, ParksOldBin; WaitsUnderNewBin is rule 6's and the save's to
// decide, from the staging, the keep-staged spot and Core's node list).
type Facts struct {
	// SecondPosition: the type's one claim works a second line position beside
	// its own, its back (PairedCoreNode), whose bins its swap moves: the Index
	// Swap. A Sequential A/B partner is not one: the partner is its own claim's
	// position (ABPartner).
	SecondPosition bool
	// FeedsForward: the next bin moves forward to the line from the second
	// position (the Index Swap's index leg).
	FeedsForward bool
	// ABPartner: a claim of the type may name an A/B partner, a position of its
	// own claim the line alternates with (Sequential). Per claim:
	// NodeClaim.ABPartner.
	ABPartner bool
	// ReleasedAsPair: the type's swap is two legs released together, the
	// fact protocol.SwapMode.IsTwoRobot states (read from it, not restated).
	ReleasedAsPair bool
	// ParksOldBin: one robot parks the old bin while it brings the new one (the
	// 1-Robot Swap). Per claim: NodeClaim.ParksOldBin (it needs an outbound
	// staging).
	ParksOldBin bool
	// WaitsUnderNewBin: a robot may wait under the new bin where it is fetched
	// (the 2-Robot Swap set to No staging). Per claim: rule 6 and the save
	// decide it (engine changeoverPlaces.newBinWaitsAt,
	// domain.CoreNodeKinds.NoStagingRefusal).
	WaitsUnderNewBin bool
}

// factsTable is one row per configurable swap type. A type with no row (the
// retired "simple", a loader's manual_swap, the press-position marker, an
// unknown name) has none of the facts, and says so (FactsOf's ok).
var factsTable = map[protocol.SwapMode]Facts{
	protocol.SwapModeSingleRobot:        {ParksOldBin: true},
	protocol.SwapModeTwoRobot:           {WaitsUnderNewBin: true},
	protocol.SwapModeTwoRobotPressIndex: {SecondPosition: true, FeedsForward: true},
	protocol.SwapModeSequential:         {ABPartner: true},
}

// FactsOf is the type's row, and whether it has one.
func FactsOf(mode protocol.SwapMode) (Facts, bool) {
	f, ok := factsTable[mode]
	f.ReleasedAsPair = mode.IsTwoRobot()
	return f, ok
}

// HasSteadyRow reports whether the type has save rules of its own in the
// shared table (claimrules.HasRow). Steady answers a type with none as the
// retired "simple" row does (so the findings beside the type's refusal keep
// their shape); a caller that must not read that answer as the type's own asks
// this first.
func HasSteadyRow(mode protocol.SwapMode) bool { return claimrules.HasRow(mode) }
