//go:build docker

package dispatch

import (
	"fmt"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

func occupants(t *testing.T, db *store.DB, laneID int64) []int64 {
	t.Helper()
	got, err := reservations.OccupantsOf(db.DB, laneID)
	if err != nil {
		t.Fatalf("OccupantsOf(%d): %v", laneID, err)
	}
	return got
}

// mustTake is the take-and-assert form for the tests below, which are about
// occupancy's LIFETIME and need the write to have happened before they read.
func mustTake(t *testing.T, d *Dispatcher, orderID int64, ns ...*nodes.Node) {
	t.Helper()
	if err := d.TakeLaneOccupancy(orderID, ns...); err != nil {
		t.Fatalf("TakeLaneOccupancy(order %d): %v", orderID, err)
	}
}

// TestLaneOccupancy_EndsWhenTheRobotLeavesTheLane pins Hold B's lifetime: one
// leg's row answering "is a robot physically inside the lane now", released at
// the pickup (the bin entering transit), the same signal that releases Hold A's
// per-block mouth hold. Hold A, the dig's claim owned by the compound parent,
// spans the whole reshuffle. The release is early only for a leg that picks and
// places inside the same lane; if two robots are ever seen in one lane, the fix
// should be a real exit event at the mouth, not a release at the dropoff, which
// holds the corridor falsely occupied until a line delivery minutes out.
//
// TestOccupancy_ReleasedWhenTheRobotLeavesNotWhenItDrops reproduces the jam end to end.
func TestLaneOccupancy_EndsWhenTheRobotLeavesTheLane(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := mirrorLane(t, db, "LANE-OCC", 3)
	slots, err := db.ListLaneSlots(lane)
	if err != nil || len(slots) < 2 {
		t.Fatalf("list lane slots: %v (got %d)", err, len(slots))
	}

	child := testdb.CreateOrder(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// Dispatched into the lane: inside from the moment Core commits to sending it.
	mustTake(t, d, child.ID, slots[0], nil)
	if got := occupants(t, db, lane); len(got) != 1 || got[0] != child.ID {
		t.Fatalf("occupants after dispatch = %v, want [%d]", got, child.ID)
	}

	// Taking it again is a no-op, not a second row. Re-entry into
	// AdvanceCompoundOrder is routine, and a hold that counts entries rather than
	// occupants would never reach zero.
	mustTake(t, d, child.ID, slots[0], nil)
	if got := occupants(t, db, lane); len(got) != 1 {
		t.Fatalf("occupants after a repeated take = %v, want exactly one row", got)
	}

	// THE PICKUP: the bin leaves the slot and the robot leaves with it, the
	// event that releases Hold A's per-block mouth hold; Hold B rides it too.
	d.HandleTransitForLaneGate(child.ID, slots[0].ID)
	if got := occupants(t, db, lane); len(got) != 0 {
		t.Fatalf("occupants after PICKUP = %v, want empty — the robot has lifted its bin and is "+
			"driving out, and its next drop can be a line delivery minutes away. Holding the "+
			"corridor until then refuses every other entrant to a lane nobody is in", got)
	}

	// THE DROPOFF release still runs: it is the right release for an order
	// whose visit ends in a place. Idempotent here: the row is already gone.
	d.ReleaseLaneOccupancy(child.ID)
	if got := occupants(t, db, lane); len(got) != 0 {
		t.Fatalf("occupants after DROPOFF = %v, want empty", got)
	}
}

// TestLaneOccupancy_TerminalChildLeavesNothingBehind pins that a leg that fails
// or is cancelled is inside no lane. TerminalizeOrder releases reservations by
// order, kind-agnostic, in the transaction that ends the order, so occupancy
// cannot outlive its owner; there should be no second cleanup path, which would
// be a second writer for one fact.
func TestLaneOccupancy_TerminalChildLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	lane := mirrorLane(t, db, "LANE-OCC-TERM", 3)
	slots, err := db.ListLaneSlots(lane)
	if err != nil || len(slots) == 0 {
		t.Fatalf("list lane slots: %v", err)
	}

	child := testdb.CreateOrder(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	mustTake(t, d, child.ID, slots[0])
	if got := occupants(t, db, lane); len(got) != 1 {
		t.Fatalf("occupants after dispatch = %v, want one", got)
	}

	testutil.MustNoErr(t, db.FailOrderAtomic(child.ID, "leg failed mid-lane"), "FailOrderAtomic")

	if got := occupants(t, db, lane); len(got) != 0 {
		t.Fatalf("occupants after the leg failed = %v, want empty — a lane cannot stay occupied by an "+
			"order that no longer exists to leave it", got)
	}
}

// TestLaneOccupancy_TwoLegsTwoLanes: occupancy is per (order, node), so a leg
// that spans two lanes is inside both, and one leg leaving does not evict
// another.
func TestLaneOccupancy_TwoLegsTwoLanes(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	laneA := mirrorLane(t, db, "LANE-OCC-A", 3)
	laneB := mirrorLane(t, db, "LANE-OCC-B", 3)
	slotsA, _ := db.ListLaneSlots(laneA)
	slotsB, _ := db.ListLaneSlots(laneB)

	legOne := testdb.CreateOrder(t, db, asDispatched) // an occupant is dispatched
	legTwo := testdb.CreateOrder(t, db, asDispatched)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// A dig leg picks out of A and places into B: it is inside both while it works.
	mustTake(t, d, legOne.ID, slotsA[0], slotsB[0])
	if got := occupants(t, db, laneA); len(got) != 1 {
		t.Fatalf("lane A occupants = %v, want the leg", got)
	}
	if got := occupants(t, db, laneB); len(got) != 1 {
		t.Fatalf("lane B occupants = %v, want the leg", got)
	}

	mustTake(t, d, legTwo.ID, slotsB[1])
	if got := occupants(t, db, laneB); len(got) != 2 {
		t.Fatalf("lane B occupants = %v, want both legs (recording, not arbitrating, at this step)", got)
	}

	d.ReleaseLaneOccupancy(legOne.ID)
	if got := occupants(t, db, laneA); len(got) != 0 {
		t.Fatalf("lane A occupants after leg one placed = %v, want empty", got)
	}
	if got := occupants(t, db, laneB); len(got) != 1 || got[0] != legTwo.ID {
		t.Fatalf("lane B occupants = %v, want only leg two — one leg leaving must not evict another", got)
	}
}

// blockOccupancyFor makes AcquireOccupancy fail for exactly one order, through
// the production SQL, and restores the table on cleanup.
//
// Scoped to one order id on purpose. The obvious ways to break this write —
// closing the pool, renaming the table — are table-wide, and these tests share a
// database and run in parallel; a blast radius wider than the case under test
// would fail its NEIGHBOURS and read as this test passing. NOT VALID skips the
// existing-row scan, so the constraint applies to new inserts only and adding it
// cannot fail on rows another test is mid-way through writing.
func blockOccupancyFor(t *testing.T, db *store.DB, orderID int64) {
	t.Helper()
	name := fmt.Sprintf("tmp_block_occ_%d", orderID)
	_, err := db.Exec(fmt.Sprintf(
		`ALTER TABLE reservations ADD CONSTRAINT %s
		 CHECK (NOT (resource_kind = 'occupancy' AND order_id = %d)) NOT VALID`, name, orderID))
	if err != nil {
		t.Fatalf("install occupancy-write block for order %d: %v", orderID, err)
	}
	t.Cleanup(func() {
		if _, dErr := db.Exec(fmt.Sprintf(`ALTER TABLE reservations DROP CONSTRAINT IF EXISTS %s`, name)); dErr != nil {
			t.Errorf("drop occupancy-write block %s: %v", name, dErr)
		}
	})
}

// TestCompound_UnrecordableOccupancyHoldsTheChild pins that a leg whose
// occupancy cannot be recorded is held: the read fails closed (admitLane refuses
// an unreadable lane), and the write must agree, or a lane whose occupancy was not
// recorded reads as empty to the next leg. Two assertions: the leg is not in the
// lane, and it is not stranded but stands at the mark, gate-staged, which the
// lane's evaluator and floor re-ask. The take is the first refusal reachable:
// the child is pending with both nodes set, the lane is empty and no vendor id
// exists yet, so the test cannot pass on another arm.
//
// MUTATION: make appendGateTail ignore takeLaneOccupancyByID's error: assertion 1 should fire.
func TestCompound_UnrecordableOccupancyHoldsTheChild(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	parent, children, lane, _ := twoLegCompound(t, db, "OCCFAIL")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	blockOccupancyFor(t, db, children[0].ID)

	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "advance with an unwritable occupancy row must hold the child, not error out")

	// 1. Leg one is not in the lane: its occupancy is taken when the gate
	// appends its tail into the lane, and with the write failing nothing is
	// appended.
	held, err := db.GetOrder(children[0].ID)
	testutil.MustNoErr(t, err, "reload leg one")
	if inFlight(t, db, children[0].ID) && !IsGateStaged(held) {
		t.Error("leg one was sent into a lane its occupancy could not be recorded for — the next " +
			"leg's admission read sees an empty lane and follows it in")
	}
	if got := occupants(t, db, lane); len(got) != 0 {
		t.Errorf("lane occupants = %v, want none", got)
	}

	// 2. And it is not stranded: it stands at the mark, gate-staged, which is a
	// candidate the lane's evaluator and its floor re-ask on every pass, so the
	// append that takes its occupancy is retried once the write works.
	if !IsGateStaged(held) {
		t.Fatalf("leg one is %s (wait index %d), want it held at the mark — a candidate the gate re-asks",
			held.Status, held.WaitIndex)
	}
}

// blockAskFor makes the leg's claim write fail for exactly one order, through
// the production CAS, and restores the table on cleanup. The claim is the
// hand's ask (orders.TakeAskTx: asked_vendor_order_id written on a row with no
// ask open, status untouched), so that is the write blocked. Blocking a write of
// `dispatched` instead would let the hand commit and the fleet create the job,
// and fail only the fleet's yes: a different arm (handoverToFleet's unwritable
// yes), not the refused claim this file pins. Scoped to one id for the reason
// blockOccupancyFor is: these tests share a database.
func blockAskFor(t *testing.T, db *store.DB, orderID int64) func() {
	t.Helper()
	name := fmt.Sprintf("tmp_block_ask_%d", orderID)
	drop := func() {
		if _, dErr := db.Exec(fmt.Sprintf(`ALTER TABLE orders DROP CONSTRAINT IF EXISTS %s`, name)); dErr != nil {
			t.Errorf("drop ask block %s: %v", name, dErr)
		}
	}
	_, err := db.Exec(fmt.Sprintf(
		`ALTER TABLE orders ADD CONSTRAINT %s
		 CHECK (NOT (id = %d AND asked_vendor_order_id <> '')) NOT VALID`, name, orderID))
	if err != nil {
		t.Fatalf("install ask block for order %d: %v", orderID, err)
	}
	t.Cleanup(drop)
	return drop
}

// TestCompound_RefusedStatusClaimDoesNotDispatch pins that a refused claim (the
// hand's ask, orders.TakeAskTx) sends nothing, leaves no occupancy row, and keeps
// the leg pending, so it goes once the refusal lifts. A row left standing would
// read the lane busy to every other leg, for a leg that was never sent. The
// occupancy and the claim commit together in commitToFleet's hand, so a refusal
// inside it leaves no row. The refusal is driven through the production CAS, not
// two goroutines: a refused CAS is the state the interleaving produces, and a
// raced test would catch it only sometimes. The occupancy take succeeds first,
// so the test cannot pass on TestCompound_UnrecordableOccupancyHoldsTheChild's guard.
func TestCompound_RefusedStatusClaimDoesNotDispatch(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	parent, children, lane, _ := twoLegCompound(t, db, "CASREFUSE")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	unblock := blockAskFor(t, db, children[0].ID)

	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "a refused claim must hold the child, not error out")

	// 1. The loser sends nothing.
	if inFlight(t, db, children[0].ID) {
		c0, _ := db.GetOrder(children[0].ID)
		t.Errorf("leg one was dispatched as %q after the database REFUSED its claim (the ask) — "+
			"that refusal is another caller already owning this child, and dispatching anyway is two "+
			"robots sent to do one leg", c0.VendorOrderID)
	}

	// 2. And leaves no occupancy behind. Without this the hold is self-inflicted.
	if got := occupants(t, db, lane); len(got) != 0 {
		t.Errorf("lane occupants after the refused claim = %v, want none — admission refuses on another "+
			"order's row, so leaving leg one's behind holds every other leg out of an empty lane", got)
	}

	// 3. Liveness: lift the refusal and the same call sends the leg.
	unblock()
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "re-drive after the refusal lifted")
	if !inFlight(t, db, children[0].ID) {
		c0, _ := db.GetOrder(children[0].ID)
		t.Fatalf("leg one is %s (vendor %q) after the refusal lifted — the hold was permanent, which is "+
			"a wedge, not fail-closed", c0.Status, c0.VendorOrderID)
	}
}

// TestLaneOccupancy_HeldUntilTheCartSetDownIsRecorded: an order whose robot has
// set its cart down at a lane's front slot keeps the lane until Core's record
// has the cart there. Between the two the slot reads empty, and a pull waiting
// for the cart behind would be let in past a cart that stands in its way. Once
// the cart is recorded the same release gives the lane back, and the pull, an
// empty's, is re-aimed at the cart in front.
//
// MUTATION: make ReleaseLaneOccupancy drop every row (reservations.ReleaseAllOccupancy):
// the pull goes in to the deep slot.
func TestLaneOccupancy_HeldUntilTheCartSetDownIsRecorded(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	groupID, laneID, front := gatedLane(t, db, "SETDOWN", "")
	deep, err := db.GetNodeByDotName("SETDOWN-S1")
	testutil.MustNoErr(t, err, "the deep slot")
	transit, err := db.GetNodeByDotName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "_TRANSIT")
	var btID int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code) VALUES ('SETDOWN-BT') RETURNING id`).Scan(&btID), "bin type")
	deepCart := emptyCartAt(t, d, btID, deep.ID, "SETDOWN-DEEP")
	topCart := emptyCartAt(t, d, btID, transit.ID, "SETDOWN-TOP")

	topup := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.OrderType = "setdown-topup", OrderTypeRetrieveEmpty
		o.SourceNode, o.DeliveryNode, o.Status = "SETDOWN-ELSEWHERE", front.Name, StatusInTransit
	})
	testdb.HoldCart(t, db, topup.ID, topCart.ID)
	testdb.ClaimBinForTest(t, db, topCart.ID, topup.ID)
	mustTake(t, d, topup.ID, front)

	pull := sendPullFor(t, d, deepCart, deep, "setdown-pull")
	d.EvaluateGroupReleases(groupID)
	pull = reloadOrder(t, db, pull.ID)
	if !IsGateStaged(pull) || pull.QueueCause != string(CauseLaneOccupied) {
		t.Fatalf("precondition: the pull is staged=%v under %q, want waiting under %q",
			IsGateStaged(pull), pull.QueueCause, CauseLaneOccupied)
	}

	// The drop block has finished and the cart is not recorded yet.
	d.ReleaseLaneOccupancy(topup.ID)
	if got := occupants(t, db, laneID); len(got) != 1 || got[0] != topup.ID {
		t.Errorf("occupants with the cart set down and not recorded = %v, want [%d]", got, topup.ID)
	}
	d.EvaluateGroupReleases(groupID)
	pull = reloadOrder(t, db, pull.ID)
	if !IsGateStaged(pull) {
		t.Fatalf("the pull was sent in to %s while order %d's cart stands unrecorded at %s in front of it",
			pull.SourceNode, topup.ID, front.Name)
	}

	// The record catches up; the lane goes back, and nobody is sent past the cart.
	_, err = db.ApplyMultiBinArrival(topup.ID, []orders.BinArrivalInstruction{{BinID: topCart.ID, ToNodeID: front.ID}}, nil)
	testutil.MustNoErr(t, err, "record the top-up's cart at its slot")
	d.ReleaseLaneOccupancy(topup.ID)
	if got := occupants(t, db, laneID); len(got) != 0 {
		t.Errorf("occupants once the cart is recorded = %v, want none", got)
	}
	d.EvaluateGroupReleases(groupID)
	pull = reloadOrder(t, db, pull.ID)
	if IsGateStaged(pull) || pull.SourceNode != front.Name {
		t.Errorf("with the cart recorded the pull is staged=%v for %s (cause %q), want let in for the cart at %s",
			IsGateStaged(pull), pull.SourceNode, pull.QueueCause, front.Name)
	}
}
