//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

// mootPayload creates a payload for these fixtures. Inline rather than shared:
// clearLaneFixture builds a whole gated lane group, which this shape does not
// need — the deadlock is about a press pair, not a lane.
func mootPayload(t *testing.T, db *store.DB, code string) *payloads.Payload {
	t.Helper()
	bp := &payloads.Payload{Code: code, Description: code, UOPCapacity: 10}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload "+code)
	return bp
}

// TestReserve_EvacHoldingItsReplacementIsMootWhenTheLineBinIsGone: a swap evac
// whose line bin is gone, holding a reservation on its own replacement, has no
// work left, and the reserve answers reserveMoot (the lineBinGone arm). An
// evac that fetches its own replacement has reserved it by the time its line
// pickup misses, so "reserved nothing" alone would never see it.
//
//	evac  (64): wait PLN_001 → pickup PLN_001 → dropoff STORE
//	            → pickup SPARE(empty) → dropoff PLN_002
//	index (65): wait PLN_002 → pickup PLN_002(empty) → dropoff PLN_001
//
// MUTATION: drop the lineBinGone arm; the reserve returns reserveHolding.
//
// Scar: on the lane-stress rig such an evac held partials against an empty
// line node for 33 minutes with no way out.
func TestReserve_EvacHoldingItsReplacementIsMootWhenTheLineBinIsGone(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	front := lineNode(t, db, "MOOT-PLN-001") // the line position — DELIBERATELY EMPTY
	back := lineNode(t, db, "MOOT-PLN-002")  // paired on-deck position
	store := lineNode(t, db, "MOOT-STORE")
	spare := lineNode(t, db, "MOOT-SPARE")
	bp := mootPayload(t, db, "MOOTP")

	// The replacement carrier the evac fetches for itself — present and free, so
	// the evac WILL hold a reservation by the time its line pickup misses.
	createTestBinAtNode(t, db, bp.Code, spare.ID, "BIN-MOOT-SPARE")

	evac := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = OrderTypeComplex
		o.Coordinated = true
		o.Status = "pending"
		o.ProcessNode = front.Name
		o.SourceNode = front.Name
	})
	steps := []resolvedStep{
		{Action: protocol.ActionWait, Node: front.Name},
		{Action: protocol.ActionPickup, Takes: protocol.TakesOld, Node: front.Name}, // the line bin — GONE
		{Action: protocol.ActionDropoff, Node: store.Name},
		{Action: protocol.ActionPickup, Takes: protocol.TakesNew, Node: spare.Name}, // its own replacement
		{Action: protocol.ActionDropoff, Node: back.Name},
	}

	// Sanity: a pure evac that secures its own replacement.
	if !legTakesLineBin(steps, front.Name) {
		t.Fatal("fixture is not a pure evac — the narrowing under test would not apply")
	}
	// The evac fetches its own carrier, so it holds a reservation by the time
	// its line pickup misses.
	pickups := 0
	for _, st := range steps {
		if st.Action == protocol.ActionPickup {
			pickups++
		}
	}
	if pickups < 2 {
		t.Fatal("fixture does not fetch its own replacement — that property is the whole point")
	}

	plan := &ComplexPlan{ResolvedSteps: steps}
	assigned, outcome, err := d.allocator.reserveComplexPlan(evac, plan, d.db)
	testutil.MustNoErr(t, err, "reserve")

	if outcome != reserveMoot {
		t.Errorf("outcome = %v, want reserveMoot. The bin this leg came to remove is gone and "+
			"nothing can put one back except its own sibling, which is held until this leg "+
			"commits. Holding here is a wait with nothing to wait for — it parked two robots "+
			"for 33 minutes on the rig. (held %d partial(s), which is exactly why the "+
			"len(assigned)==0 test could not see it)", outcome, len(assigned))
	}
}

// TestReserve_EvacWithBinsPresentStillHolds: when the line node has a bin that
// is merely taken by someone else, the work is not void (whoever holds it will
// finish), so the reserve holds rather than skips.
func TestReserve_EvacWithBinsPresentStillHolds(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	front := lineNode(t, db, "HOLD-PLN-001")
	back := lineNode(t, db, "HOLD-PLN-002")
	store := lineNode(t, db, "HOLD-STORE")
	spare := lineNode(t, db, "HOLD-SPARE")
	bp := mootPayload(t, db, "HOLDP")

	createTestBinAtNode(t, db, bp.Code, spare.ID, "BIN-HOLD-SPARE")
	// A bin IS at the line — reserved by another order, so present-but-taken.
	resident := createTestBinAtNode(t, db, bp.Code, front.ID, "BIN-HOLD-RESIDENT")
	other := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "pending" })
	testutil.MustNoErr(t, d.binManifest.ReserveForDispatch(resident.ID, other.ID), "other order reserves the line bin")

	evac := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = OrderTypeComplex
		o.Coordinated = true
		o.Status = "pending"
		o.ProcessNode = front.Name
		o.SourceNode = front.Name
	})
	plan := &ComplexPlan{ResolvedSteps: []resolvedStep{
		{Action: protocol.ActionWait, Node: front.Name},
		{Action: protocol.ActionPickup, Node: front.Name},
		{Action: protocol.ActionDropoff, Node: store.Name},
		{Action: protocol.ActionPickup, Node: spare.Name},
		{Action: protocol.ActionDropoff, Node: back.Name},
	}}

	_, outcome, err := d.allocator.reserveComplexPlan(evac, plan, d.db)
	testutil.MustNoErr(t, err, "reserve")

	if outcome == reserveMoot {
		t.Error("an evac whose line bin is merely TAKEN was skipped as moot. The bin is there " +
			"and whoever holds it will finish — deleting this order deletes real work, and the " +
			"press would sit unswapped with no order on the board explaining why")
	}
}

// TestReserve_FillerWithEmptySourceStillHolds: a leg that places a bin on the
// line and finds its source empty is waiting for a replacement not yet staged,
// which is demand, so it holds (TestReserveFillerLegWithEmptySourceHoldsNotMoot
// tells the incident).
func TestReserve_FillerWithEmptySourceStillHolds(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	front := lineNode(t, db, "FILL-PLN-001")
	back := lineNode(t, db, "FILL-PLN-002") // empty source
	mootPayload(t, db, "FILLP")

	filler := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = OrderTypeComplex
		o.Coordinated = true
		o.Status = "pending"
		o.ProcessNode = front.Name
		o.SourceNode = back.Name
	})
	plan := &ComplexPlan{ResolvedSteps: []resolvedStep{
		{Action: protocol.ActionWait, Node: back.Name},
		{Action: protocol.ActionPickup, Node: back.Name},
		{Action: protocol.ActionDropoff, Node: front.Name},
	}}

	_, outcome, err := d.allocator.reserveComplexPlan(filler, plan, d.db)
	testutil.MustNoErr(t, err, "reserve")

	if outcome == reserveMoot {
		t.Error("a filler with an unstaged source was skipped as moot — that is demand, not " +
			"void work, and skipping it kills the index leg and its evac sibling with it")
	}
}
