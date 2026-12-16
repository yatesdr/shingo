//go:build docker

package dispatch

import (
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// twoLegCompound builds a parent with two pending children, both working the
// same lane: leg one lifts the mouth slot, leg two the slot behind it. It
// returns the parent, the children in sequence order, and the lane. The lane,
// slots, bins and children are real rows, each leg holding the bin it lifts
// from birth as the planner's legs do, and the scenario is driven through
// AdvanceCompoundOrder and the production occupancy release, never by writing
// the state a test wants to see.
func twoLegCompound(t *testing.T, db *store.DB, prefix string) (*orders.Order, []*orders.Order, int64, []*nodes.Node) {
	t.Helper()
	sd := testdb.SetupStandardData(t, db)
	lane := mirrorLane(t, db, prefix+"-LANE", 3)
	slots, err := db.ListLaneSlots(lane)
	if err != nil || len(slots) < 2 {
		t.Fatalf("list lane slots: %v (got %d)", err, len(slots))
	}

	parent := &orders.Order{
		EdgeUUID: prefix + "-parent", StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: protocol.StatusReshuffling, Quantity: 1,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create parent")

	var children []*orders.Order
	for i := range 2 {
		bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, slots[i].ID, fmt.Sprintf("%s-B%d", prefix, i))
		c := &orders.Order{
			EdgeUUID: prefix + "-child" + string(rune('1'+i)), StationUID: "line-1",
			OrderType: OrderTypeMove, Status: StatusPending, Quantity: 1,
			ParentOrderID: &parent.ID, Sequence: i + 1,
			SourceNode: slots[i].Name, DeliveryNode: sd.LineNode.Name,
		}
		c.HoldFromBirth(bin.ID)
		testutil.MustNoErr(t, db.CreateOrder(c), "create child")
		children = append(children, c)
	}
	return parent, children, lane, slots
}

func inFlight(t *testing.T, db *store.DB, id int64) bool {
	t.Helper()
	o, err := db.GetOrder(id)
	if err != nil {
		t.Fatalf("get order %d: %v", id, err)
	}
	return o.VendorOrderID != "" && !protocol.IsTerminal(o.Status)
}

// TestCompound_TwoChildrenInFlightAtOnce asserts the overlap itself: two
// children of one reshuffle, both carrying vendor order ids, neither terminal,
// at the same moment. A run in which no two children ever overlap passes
// whether or not a sibling rule exists, so only the positive assertion holds
// it. The sequence: leg one dispatches and takes the lane; leg two is refused
// while leg one is inside (the lane gate); leg one places its bin, releasing
// occupancy while still non-terminal; leg two dispatches into that window.
//
// MUTATION: refuse a child at the top of AdvanceCompoundOrder while any sibling
// is non-terminal; step 4 leaves leg two pending and this test fails.
func TestCompound_TwoChildrenInFlightAtOnce(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	parent, children, lane, _ := twoLegCompound(t, db, "CONC")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// 1. Leg one goes out and takes the lane.
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "advance (leg one)")
	if !inFlight(t, db, children[0].ID) {
		t.Fatal("leg one was not dispatched")
	}
	if occ, _ := reservations.OccupantsOf(db.DB, lane); len(occ) != 1 {
		t.Fatalf("lane occupants after leg one dispatched = %v, want exactly leg one", occ)
	}

	// 2. Leg two must wait — the lane is occupied, not the siblings busy.
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "advance (leg two, blocked)")
	if inFlight(t, db, children[1].ID) {
		t.Fatal("leg two entered a lane leg one is still inside — the Hold B gate did not hold")
	}

	// 3. Leg one PLACES its bin, which left the lane on its robot. Occupancy
	// ends; the order does not.
	drop, err := db.GetNodeByDotName(children[0].DeliveryNode)
	testutil.MustNoErr(t, err, "resolve leg one's drop")
	testutil.MustNoErr(t, db.MoveBinClearingStaging(*testdb.OnlyCart(t, children[0]), drop.ID, false),
		"leg one's bin reaches its drop")
	d.ReleaseLaneOccupancy(children[0].ID)
	if occ, _ := reservations.OccupantsOf(db.DB, lane); len(occ) != 0 {
		t.Fatalf("lane occupants after leg one placed = %v, want none", occ)
	}
	if !inFlight(t, db, children[0].ID) {
		t.Fatal("leg one must still be IN FLIGHT after placing — if it is already terminal this test " +
			"cannot distinguish the new rule from the old one, and proves nothing")
	}

	// 4. Leg two enters that window.
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "advance (leg two, lane clear)")

	// THE ASSERTION. Both legs of one reshuffle, in flight, at the same moment.
	oneUp, twoUp := inFlight(t, db, children[0].ID), inFlight(t, db, children[1].ID)
	if !oneUp || !twoUp {
		c0, _ := db.GetOrder(children[0].ID)
		c1, _ := db.GetOrder(children[1].ID)
		t.Fatalf("only one child is in flight — leg one (%s, vendor %q) and leg two (%s, vendor %q). "+
			"Two legs of one reshuffle must be able to overlap once the lane is clear; that overlap IS "+
			"what removing the sibling-in-flight guard was for",
			c0.Status, c0.VendorOrderID, c1.Status, c1.VendorOrderID)
	}
	if occ, _ := reservations.OccupantsOf(db.DB, lane); len(occ) != 1 || occ[0] != children[1].ID {
		t.Errorf("lane occupants = %v, want exactly leg two (%d) — one inside while two are in flight",
			occ, children[1].ID)
	}
}

// TestCompound_LaneGateHoldsWhileOccupied is the other half: overlap is allowed
// only when the lane is clear, a property of the lane rather than of the
// sibling set.
//
// MUTATION: delete admission's occupancy arm (the OccupantsOf refusal in
// admitLane, which AdvanceCompoundOrder asks); leg two dispatches into the
// occupied lane and the "entered a lane leg one is still inside" assertion
// fires.
func TestCompound_LaneGateHoldsWhileOccupied(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	parent, children, lane, _ := twoLegCompound(t, db, "GATE")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "advance (leg one)")

	// Re-drive repeatedly: the production path calls this on every block
	// completion, so a gate that only holds on the first attempt is not a gate.
	for range 5 {
		testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "advance (repeat)")
	}

	if inFlight(t, db, children[1].ID) {
		t.Fatal("leg two entered a lane leg one is still inside")
	}
	if occ, _ := reservations.OccupantsOf(db.DB, lane); len(occ) != 1 || occ[0] != children[0].ID {
		t.Errorf("lane occupants = %v, want exactly leg one (%d)", occ, children[0].ID)
	}
}
