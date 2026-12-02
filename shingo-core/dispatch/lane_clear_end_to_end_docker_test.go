//go:build docker

package dispatch

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// A buried complex demand's whole cycle completes without a human: the demand
// takes its own dig and goes `reshuffling`, the excavation completes, the
// demand comes back through ResumeCompound with its own plan intact, and the
// scanner dispatches that plan against the corridor it opened.

// TestServiceDig_BuriedComplexDemand_DigsThenDispatchesItsOwnPlan is the
// end-to-end.
//
// MUTATION: make proposeLaneClearDig return early with laneClearLaneBusy; the
// demand parks with CauseIntakeBuried and never moves, and the "a dig was
// raised" assertion fires.
func TestServiceDig_BuriedComplexDemand_DigsThenDispatchesItsOwnPlan(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	blocker := createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-E2E-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-E2E-TGT")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	demand := mkQueuedComplexParent(t, db, "uuid-e2e-service-dig", bp.Code)
	// An origin, as production stamps one: a service dig inherits the origin of
	// the demand that could not move, the only tie between the two rows.
	_, err := db.Exec(`UPDATE orders SET origin_id = $1, origin_class = 'demand' WHERE id = $2`,
		"55555555-5555-5555-5555-555555555555", demand.ID)
	testutil.MustNoErr(t, err, "stamp the demand's origin")
	demand, err = db.GetOrder(demand.ID)
	testutil.MustNoErr(t, err, "reload the demand with its origin")

	// ── THE BURIAL ────────────────────────────────────────────────────────
	d.handleComplexBuriedOnReplay(demand, &BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID})

	// (1) The demand took the dig: a demand that creates a dig becomes its
	// parent, and comes back through `queued` when the corridor opens.
	parked, err := db.GetOrder(demand.ID)
	testutil.MustNoErr(t, err, "reload the demand after the burial")
	if parked.Status != StatusReshuffling {
		t.Fatalf("demand status = %q, want %q — nothing is committed to this order, so it owns the "+
			"excavation it caused", parked.Status, StatusReshuffling)
	}
	if parked.QueueCause != string(CauseIntakeBuried) {
		t.Errorf("queue_cause = %q, want %q — the operator has to be able to read why it is waiting",
			parked.QueueCause, CauseIntakeBuried)
	}
	if strings.TrimSpace(parked.QueueReason) == "" {
		t.Error("queue_reason is blank — this is the sentence on the board while the dig runs")
	}
	kidsRaw, err := db.ListChildOrders(demand.ID)
	if kids := testutil.Must(t, kidsRaw, err, "db.ListChildOrders(demand.ID)"); len(kids) == 0 {
		t.Fatal("the demand owns no legs — it did not take the excavation, so nothing is digging " +
			"for it and its wait has no releaser")
	}

	// (2) A service dig exists, and it belongs to the demand's episode, the
	// only tie between them (there is no requester pointer).
	dig := laneClearFor(t, db, demand)
	if dig.OriginID != demand.OriginID || dig.OriginClass != demand.OriginClass {
		t.Errorf("dig origin = (%q, %q), want the demand's (%q, %q) — the cost of digging belongs to "+
			"the episode that caused it", dig.OriginID, dig.OriginClass, demand.OriginID, demand.OriginClass)
	}
	legs, err := db.ListChildOrders(dig.ID)
	testutil.MustNoErr(t, err, "list the dig's legs")
	if len(legs) != 1 {
		t.Fatalf("the dig has %d leg(s), want 1 (the single blocker) — and it must carry no retrieve: "+
			"the demand owns its own pickup", len(legs))
	}
	if testdb.OnlyCart(t, legs[0]) == nil || *testdb.OnlyCart(t, legs[0]) != blocker.ID {
		t.Errorf("the dig's leg moves %v, want the blocker %d", testdb.OnlyCart(t, legs[0]), blocker.ID)
	}
	if legs[0].VendorOrderID == "" {
		t.Errorf("the dig's leg was never dispatched (queue_cause %q) — the group was quiet",
			legs[0].QueueCause)
	}

	// (3) The excavation completes: the blocker lands in its shuffle slot and
	// the dig goes terminal on the ordinary compound path.
	driveDigToCompletion(t, db, d, dig)

	// (4) The target is reachable, and the lane is released with the dig: the
	// demand soft-reserved the bin at the dig's birth, the burial guards read
	// that row, and the demand takes the lane in its own hand when it
	// dispatches.
	acc, err := db.IsSlotAccessible(slots[1].ID)
	testutil.MustNoErr(t, err, "ask whether the target is reachable now")
	if !acc {
		t.Fatal("the target slot is still walled after the dig completed — the excavation did not " +
			"actually excavate")
	}
	if d.laneLock.IsLocked(lane.ID) {
		t.Fatalf("lane %s is still DIG-locked after the excavation finished. The digging is over; "+
			"what remains is the demand's own pickup, and a corridor held by a dig with nothing left "+
			"to do in it is an order that can never terminate", lane.Name)
	}
	holders, err := reservations.ActiveMouthRows(db.DB, lane.ID)
	testutil.MustNoErr(t, err, "read the lane's mouth holds after the dig finished")
	if len(holders) != 0 {
		t.Fatalf("lane %s holds %+v after its dig finished, want nothing: demand %d has not been "+
			"sent, and a wait keeps soft holds only", lane.Name, holders, demand.ID)
	}
	requireSoftHoldCovers(t, db, demand.ID, slots[1].ID)
	// The dig is the demand, so it does not terminate: it resumes, and
	// ResumeCompound puts it back in the acquiring set, since a re-parented
	// demand owes its own pickup.
	finished, err := db.GetOrder(dig.ID)
	testutil.MustNoErr(t, err, "reload the dig")
	// ResumeCompound is `reshuffling → pending`.
	if finished.Status != StatusPending {
		t.Fatalf("the demand is %q after its own excavation finished, want %q — it still owes its "+
			"own pickup and must go back to the acquiring set for the scanner to re-resolve it",
			finished.Status, StatusPending)
	}

	// (5) The demand is back in the acquiring set with its own steps intact,
	// and the scanner dispatches its own plan against the corridor it opened.
	after, err := db.GetOrder(demand.ID)
	testutil.MustNoErr(t, err, "reload the demand after the dig finished")
	if after.Status != StatusPending {
		t.Fatalf("demand status = %q after the dig, want %q — something moved it", after.Status, StatusPending)
	}
	kidsRaw, err = db.ListChildOrders(demand.ID)
	if kids := testutil.Must(t, kidsRaw, err, "db.ListChildOrders(demand.ID)"); len(kids) == 0 {
		t.Fatal("the demand owns no legs — it did not take the excavation")
	}

	// The history shows the round trip, reshuffling and back: a demand that
	// never entered reshuffling never took its own dig.
	history, err := db.ListOrderHistory(demand.ID)
	testutil.MustNoErr(t, err, "list the demand's history")
	excursed := false
	for _, h := range history {
		if h.Status == protocol.StatusReshuffling {
			excursed = true
		}
	}
	if !excursed {
		t.Error("the demand never passed through `reshuffling` — it did not take its own excavation, " +
			"so something else was digging and the ruling did not land")
	}
}

// driveDigToCompletion runs the dig's legs to terminal the way the fleet would,
// so the test asserts on a finished excavation rather than on a plan.
func driveDigToCompletion(t *testing.T, db *store.DB, d *Dispatcher, dig *orders.Order) {
	t.Helper()
	legs, err := db.ListChildOrders(dig.ID)
	testutil.MustNoErr(t, err, "list legs to drive")
	for _, leg := range legs {
		// Core chooses the destination first: an unbury leg is dispatched with none
		// and dwells in the lane it is digging until the release picks a slot, so
		// the harness drives that step too.
		leg = releaseDwell(t, d, db, leg)
		// The blocker physically arrives at the leg's destination.
		dest, err := db.GetNodeByDotName(leg.DeliveryNode)
		testutil.MustNoErr(t, err, "resolve the leg's destination")
		if testdb.OnlyCart(t, leg) != nil {
			testutil.MustNoErr(t, db.MoveBinClearingStaging(*testdb.OnlyCart(t, leg), dest.ID, false), "land the blocker")
		}
		// Confirmed, not merely completed: AdvanceCompoundOrder's terminal block
		// asks whether every child reached a terminal status, so a leg with only
		// completed_at set leaves the compound unfinished and the lane locked. A
		// direct write, fast-forwarding through several legal states at once.
		testdb.SeedOrderStatus(t, db, leg.ID, string(StatusConfirmed), "test harness")
	}
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(dig.ID), "advance the dig past its last leg")
}

// TestServiceDig_StaleDigDissolves_DemandUntouched: a dig that fails fails
// alone. A dig dissolved (by the stale-compound sweep, an operator, or its own
// re-plan) leaves the demand it served as it was, still waiting and readable,
// and free to have another dig proposed on the next scan.
func TestServiceDig_StaleDigDissolves_DemandUntouched(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-DIS-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-DIS-TGT")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	demand := mkQueuedComplexParent(t, db, "uuid-dissolve-isolation", bp.Code)
	buried := &BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID}

	d.handleComplexBuriedOnReplay(demand, buried)
	dig := laneClearFor(t, db, demand)

	before, err := db.GetOrder(demand.ID)
	testutil.MustNoErr(t, err, "read the demand before the dissolve")

	// ── THE DIG GOES STALE AND DISSOLVES ──────────────────────────────────
	testutil.MustNoErr(t, d.dissolveCompound(dig.ID, "test: the dig went stale"), "dissolve the dig")

	// (1) THE DEMAND IS UNTOUCHED. Same status, same cause, same sentence.
	after, err := db.GetOrder(demand.ID)
	testutil.MustNoErr(t, err, "read the demand after the dissolve")
	if after.Status != before.Status {
		t.Fatalf("the demand went %q → %q when the dig dissolved. A dig is a SERVICE: it fails alone, "+
			"and the demand it was serving is not part of its failure", before.Status, after.Status)
	}
	if after.QueueCause != before.QueueCause {
		t.Errorf("the demand's cause changed %q → %q on a dissolve that was not about it",
			before.QueueCause, after.QueueCause)
	}
	if protocol.IsTerminal(after.Status) {
		t.Fatalf("the demand is terminal (%q) — a stale dig took the work it existed to serve with it",
			after.Status)
	}

	// (2) And it re-proposes: the dissolve released the lane, so the next scan
	// plans a fresh dig. The demand is the dig, so both chapters share an id;
	// the new chapter is a fresh non-terminal leg not in the dissolved set.
	dissolvedLegs, err := db.ListChildOrders(dig.ID)
	testutil.MustNoErr(t, err, "list the dissolved chapter's legs")
	wasThere := map[int64]bool{}
	for _, c := range dissolvedLegs {
		wasThere[c.ID] = true
	}
	d.handleComplexBuriedOnReplay(after, buried)
	legs, err := db.ListChildOrders(after.ID)
	testutil.MustNoErr(t, err, "list the demand's legs after the re-proposal")
	freshLegs := 0
	for _, c := range legs {
		if !wasThere[c.ID] && !protocol.IsTerminal(c.Status) {
			freshLegs++
		}
	}
	if freshLegs == 0 {
		t.Errorf("the re-proposal planned nothing new — the demand owns %d legs and every one of "+
			"them belongs to the dissolved chapter, so its wait has no releaser", len(legs))
	}
}
