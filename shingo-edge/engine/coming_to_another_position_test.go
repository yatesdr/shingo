package engine

import (
	"testing"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// A CARRIER COMING TO ANOTHER POSITION DOES NOT WORK THE CELL. On an index
// line a plain order bound for a position behind the front (Robot 3's) brings
// the line no bin, so it neither refuses the line's REQUEST nor silences the
// level sweep; both read worksTheCell. Everything that lifts from the line,
// sets down on it or is a multi-step leg still does.
//
// Scar: read as working the cell, an order to an index line's back position
// refused the line's REQUEST with "a bin is already on its way" and silenced
// its level sweep for the whole trip, while no bin was on its way to the line.
func TestWorksTheCell_ABinToAPositionBehindTheFrontDoesNot(t *testing.T) {
	t.Parallel()
	press := &processes.NodeClaim{CoreNodeName: "CP-FRONT", SwapMode: protocol.SwapModeTwoRobotPressIndex,
		Role: protocol.ClaimRoleProduce, PairedCoreNode: "CP-BACK"}
	row := func(typ protocol.OrderType, src, dst string) domain.Order {
		return domain.Order{ID: 1, OrderType: typ, SourceNode: src, DeliveryNode: dst, Status: protocol.StatusSubmitted}
	}
	departed := func(o domain.Order) domain.Order {
		o.Departed = true
		return o
	}
	for _, c := range []struct {
		name  string
		o     domain.Order
		works bool
	}{
		{"an empty to the back", row(protocol.OrderTypeRetrieve, "CP-MKT", "CP-BACK"), false},
		{"an empty to the back (a retrieve_empty)", row(protocol.OrderTypeRetrieveEmpty, "CP-MKT", "CP-BACK"), false},
		{"a move onto the back from a buffer", row(protocol.OrderTypeMove, "CP-BUF", "CP-BACK"), false},
		{"a retrieve to the line", row(protocol.OrderTypeRetrieve, "CP-MKT", "CP-FRONT"), true},
		{"a move off the line to the back", row(protocol.OrderTypeMove, "CP-FRONT", "CP-BACK"), true},
		{"a move off the back", row(protocol.OrderTypeMove, "CP-BACK", "CP-MKT"), true},
		{"a multi-step leg ending on the back", row(protocol.OrderTypeComplex, "", "CP-BACK"), true},
		// A live multi-step leg works the cell wherever it is bound, until it
		// is stamped departed: neither its delivery_node nor its steps are read.
		{"a multi-step leg bound off the cell", row(protocol.OrderTypeComplex, "", "CP-MKT"), true},
		{"a multi-step leg bound off the cell, departed", departed(row(protocol.OrderTypeComplex, "", "CP-MKT")), false},
	} {
		if got := worksTheCell(&c.o, press); got != c.works {
			t.Errorf("%s: works the cell = %v, want %v", c.name, got, c.works)
		}
	}

	// The same rows on a mode with no positions behind its line: an order to
	// a node of that name still works the cell.
	single := &processes.NodeClaim{CoreNodeName: "CP-FRONT", SwapMode: protocol.SwapModeSingleRobot,
		Role: protocol.ClaimRoleProduce, PairedCoreNode: "CP-BACK"}
	if o := row(protocol.OrderTypeRetrieve, "CP-MKT", "CP-BACK"); !worksTheCell(&o, single) {
		t.Error("a retrieve to a node a single-robot claim does not hold as a position stopped working its cell")
	}
}

// A TAKE-HOME OFF THE KEEP-STAGED SPOT DOES NOT WORK THE CELL, nor does the bin
// brought there: either can wait at Core for hours (no room at home, a dry
// source), and the line's REQUEST and auto-reorder go on. A move off the spot to
// the line does work it.
func TestWorksTheCell_ATakeHomeOffTheSpotDoesNot(t *testing.T) {
	t.Parallel()
	claim := &processes.NodeClaim{CoreNodeName: "LINE", SwapMode: protocol.SwapModeTwoRobot, Role: protocol.ClaimRoleConsume,
		InboundStaging: "SPOT", KeepStagedNode: "SPOT"}
	for _, c := range []struct {
		name     string
		typ      protocol.OrderType
		src, dst string
		works    bool
	}{
		{"the wrong bin taken home", protocol.OrderTypeMove, "SPOT", "SOME-LANE", false},
		{"the spare brought", protocol.OrderTypeRetrieve, "MKT", "SPOT", false},
		{"the bin moved from the spot to the line", protocol.OrderTypeMove, "SPOT", "LINE", true},
		{"a bin moved off the line", protocol.OrderTypeMove, "LINE", "SOME-LANE", true},
	} {
		o := &domain.Order{ID: 1, OrderType: c.typ, SourceNode: c.src, DeliveryNode: c.dst, Status: protocol.StatusQueued}
		if got := worksTheCell(o, claim); got != c.works {
			t.Errorf("%s: works the cell = %v, want %v", c.name, got, c.works)
		}
	}
}
