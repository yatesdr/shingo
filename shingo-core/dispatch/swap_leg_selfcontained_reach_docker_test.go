//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// How far the moot arm can see a self-contained leg, one that lifts the line's
// bin and puts a fresh one back in the same trip, reading false to both
// legTakesLineBin and legPlacesLineBin (swap_leg_role.go says which builders
// produce it).

// selfContainedSteps is the single_robot swap shape
// (shingo-edge/engine/material_orders.go, swap.singleRobot) reduced to the two needs that
// decide the arm: the source fetch and the line pickup. The staging hops are
// relays of this order's own dropoffs and are never needs.
func selfContainedSteps(source, line, outDest string) []resolvedStep {
	return []resolvedStep{
		{Action: protocol.ActionPickup, Node: source},
		{Action: protocol.ActionWait, Node: line, WaitKind: WaitKindStation},
		{Action: protocol.ActionPickup, Node: line},
		{Action: protocol.ActionDropoff, Node: outDest},
		{Action: protocol.ActionDropoff, Node: line},
	}
}

// TestReserve_SelfContainedLegWithALineBinAlreadyParks pins the reachability of
// reserveComplexPlan's moot arm (allocator.go), which fires on
// `len(assigned) == 0 && !anyMissWithBins`. A self-contained leg's line pickup
// is one of its needs (it precedes the line dropoff in every Edge builder, so
// complexPickups never marks it potentialRelay), so with a bin on the line the
// leg reserves it and falls to reserveHolding on the missing source. The arm
// is reachable for this shape only when the line and every other source are
// empty, where the skip is right.
func TestReserve_SelfContainedLegWithALineBinAlreadyParks(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	line := lineNode(t, db, "SCL-LINE")
	source := lineNode(t, db, "SCL-SOURCE") // concrete, and DELIBERATELY EMPTY
	outDest := lineNode(t, db, "SCL-OUT")
	bp := mootPayload(t, db, "SCLP")
	createTestBinAtNode(t, db, bp.Code, line.ID, "BIN-SCL-LINE")

	steps := selfContainedSteps(source.Name, line.Name, outDest.Name)

	// This is the self-contained shape: both predicates read false, which puts
	// it on the arm's side of the switch.
	if legTakesLineBin(steps, line.Name) || legPlacesLineBin(steps, line.Name) {
		t.Fatal("fixture is not the self-contained shape — it is some other row of the census")
	}

	order := selfContainedOrderAt(t, db, line, source)
	order.PayloadCode = bp.Code

	assigned, outcome, err := d.allocator.reserveComplexPlan(order, &ComplexPlan{ResolvedSteps: steps}, d.db)
	testutil.MustNoErr(t, err, "reserve")

	if len(assigned) != 1 {
		t.Fatalf("assigned = %d, want 1 (the line bin) — the moot arm is only reachable at zero, "+
			"so a bin on the line means this leg never gets near it", len(assigned))
	}
	if outcome != reserveHolding {
		t.Errorf("outcome = %v, want reserveHolding — the leg holds a partial set and waits for "+
			"its source to be stocked", outcome)
	}
}

func selfContainedOrderAt(t *testing.T, db *store.DB, process, source *nodes.Node) *orders.Order {
	t.Helper()
	return testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = OrderTypeComplex
		o.Status = "pending"
		o.ProcessNode = process.Name
		o.SourceNode = source.Name
	})
}
