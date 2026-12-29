//go:build docker

package dispatch

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The retrieve-direction gate valve and release evaluator, against a real DB
// and a recording fleet backend: a retrieve whose source is a gated lane slot
// ships unsealed to the lane's wait point and has its [pickup@slot,
// dropoff@line] tail appended when the lane is safe. The store direction is
// lane_gate_dispatch_docker_test.go's and lane_gate_release_docker_test.go's.

// placeBin drops a bin into a slot so a retrieve has something to pull out.
func placeBin(t *testing.T, db *store.DB, slot *nodes.Node) {
	t.Helper()
	testdb.CreateBinAtNode(t, db, "DEFAULT", slot.ID, "BIN-"+slot.Name)
}

// gateRetrieveLane is gateChoreoLane with a BIN placed in the deep slot, so a
// retrieve has something to pull out. Returns the lane id, the shallow slot,
// and the deep slot (the retrieve's source).
func gateRetrieveLane(t *testing.T, db *store.DB, name, gatePoint string) (laneID int64, s0, s1 *nodes.Node) {
	t.Helper()
	laneID, s0, s1 = gateChoreoLane(t, db, name, gatePoint)
	placeBin(t, db, s1) // the bin a retrieve pulls out of the deep slot
	return laneID, s0, s1
}

// TestGateChoreo_RetrieveOpenValveCreatesUnsealedThenAppends: with the lane
// clear, a gated retrieve ships unsealed as [wait@gate] and its [pickup@slot,
// dropoff@line] tail is appended in the same call: the open valve is the
// immediate append. The create carries only the wait (for a retrieve there is
// no legal work before the lane opens), unlike the store create [pickup, wait].
func TestGateChoreo_RetrieveOpenValveCreatesUnsealedThenAppends(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	_, _, s1 := gateRetrieveLane(t, db, "GCRET", "GCRET-WAIT")
	line := lineNode(t, db, "GCRET-LINE")

	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = OrderTypeRetrieve
		o.SourceNode = s1.Name
		o.DeliveryNode = line.Name
		o.Status = "pending"
	})

	vendorID, err := d.DispatchDirect(order, s1, line)
	testutil.MustNoErr(t, err, "DispatchDirect")

	creates := backend.CreateRequests()
	if len(creates) != 1 {
		t.Fatalf("create calls = %d, want 1", len(creates))
	}
	c := creates[0]
	if c.Complete {
		t.Error("a gated retrieve must be created UNSEALED (Complete=false) even when the lane is clear — no bypass class")
	}
	if len(c.Blocks) != 1 {
		t.Fatalf("create blocks = %d (%v), want 1: [wait@gate] — a retrieve has no work before the lane opens", len(c.Blocks), c.Blocks)
	}
	if c.Blocks[0].Location != "GCRET-WAIT" {
		t.Errorf("create block = %s, want GCRET-WAIT", c.Blocks[0].Location)
	}
	if c.Blocks[0].BinTask != "Wait" {
		t.Errorf("create block binTask = %q, want Wait", c.Blocks[0].BinTask)
	}
	for _, b := range c.Blocks {
		if b.Location == s1.Name {
			t.Error("the create must NOT contain the pickup — the slot is bound at append time")
		}
	}

	// The valve was open, so the tail went out immediately.
	appends := backend.ReleaseCalls()
	if len(appends) != 1 {
		t.Fatalf("append calls = %d, want 1 (an open valve appends immediately)", len(appends))
	}
	a := appends[0]
	if a.VendorOrderID != vendorID {
		t.Errorf("append targeted %q, want the created order %q", a.VendorOrderID, vendorID)
	}
	if !a.Complete {
		t.Error("the tail append must SEAL the order (complete=true)")
	}
	if len(a.Blocks) != 2 {
		t.Fatalf("append blocks = %d (%v), want 2: [pickup@slot, dropoff@line]", len(a.Blocks), a.Blocks)
	}
	if a.Blocks[0].Location != s1.Name {
		t.Errorf("append pickup block = %s, want the lane slot %s", a.Blocks[0].Location, s1.Name)
	}
	if a.Blocks[1].Location != line.Name {
		t.Errorf("append dropoff block = %s, want the line %s", a.Blocks[1].Location, line.Name)
	}
	for _, b := range a.Blocks {
		if b.BlockID == c.Blocks[0].BlockID {
			t.Errorf("appended block id %q collides with the create block id", b.BlockID)
		}
	}

	// Durable truth on the row: the tail landed, so wait_index advanced and the order
	// is no longer gate-staged.
	reloaded, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload")
	if reloaded.WaitIndex != 1 {
		t.Errorf("wait_index = %d, want 1 after the tail sealed the order", reloaded.WaitIndex)
	}
	if IsGateStaged(reloaded) {
		t.Error("an order whose valve opened must not read as gate-staged")
	}
	var steps []resolvedStep
	testutil.MustNoErr(t, json.Unmarshal([]byte(reloaded.StepsJSON), &steps), "stored plan is not parseable")
	if len(steps) != 3 || steps[0].Action != protocol.ActionWait || steps[1].Action != protocol.ActionPickup {
		t.Errorf("stored plan = %+v, want [wait, pickup, dropoff]", steps)
	}
}

// TestGateChoreo_RetrieveContendedHoldsThenEvaluatorReleases: while a dig holds
// the lane, the retrieve creates unsealed and dwells with no tail, and the
// evaluator releases it once the dig's lock drops: it pre-positions at the gate
// while the dig works (scenesim's buried_retrieve_test.go holds the sim half).
func TestGateChoreo_RetrieveContendedHoldsThenEvaluatorReleases(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneID, _, s1 := gateRetrieveLane(t, db, "GCRET2", "GCRET2-WAIT")
	line := lineNode(t, db, "GCRET2-LINE")

	// A dig holds the lane: lock it directly, as a dig would. The owner is a
	// real order: the row is the lock, and TryLock refuses a fabricated owner.
	digger := testdb.CreateOrder(t, db)
	if !d.laneLock.TryLock(laneID, digger.ID) {
		t.Fatal("TryLock on a free lane must succeed")
	}

	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = OrderTypeRetrieve
		o.SourceNode = s1.Name
		o.DeliveryNode = line.Name
		o.Status = "pending"
	})
	if _, err := d.DispatchDirect(order, s1, line); err != nil {
		t.Fatalf("DispatchDirect: %v", err)
	}

	creates := backend.CreateRequests()
	if len(creates) != 1 || creates[0].Complete {
		t.Fatalf("want exactly 1 UNSEALED create, got %d (complete=%v)", len(creates), len(creates) > 0 && creates[0].Complete)
	}
	if n := len(backend.ReleaseCalls()); n != 0 {
		t.Fatalf("append calls = %d, want 0 — a dig-held retrieve must hold its tail", n)
	}
	reloaded, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload")
	if !IsGateStaged(reloaded) {
		t.Fatalf("a dig-held retrieve must read as gate-staged (steps=%q wait=%d vendor=%q)",
			reloaded.StepsJSON, reloaded.WaitIndex, reloaded.VendorOrderID)
	}

	// The dig clears: drop the lock and fire the evaluator (as EventOrderCompleted would).
	d.laneLock.Unlock(laneID, digger.ID)
	d.EvaluateLaneReleases(laneID)

	appends := backend.ReleaseCalls()
	if len(appends) != 1 {
		t.Fatalf("after dig clear, append calls = %d, want 1 (the evaluator released the retrieve)", len(appends))
	}
	a := appends[0]
	if !a.Complete {
		t.Error("the release append must SEAL the retrieve")
	}
	if len(a.Blocks) != 2 || a.Blocks[0].Location != s1.Name || a.Blocks[1].Location != line.Name {
		t.Errorf("append blocks = %v, want [pickup@%s, dropoff@%s]", a.Blocks, s1.Name, line.Name)
	}
	finalRaw, err := db.GetOrder(order.ID)
	if final := testutil.Must(t, finalRaw, err, "db.GetOrder(order.ID)"); IsGateStaged(final) || final.WaitIndex != 1 {
		t.Errorf("after release, order should be sealed (wait_index=1, not staged); got wait_index=%d staged=%v",
			final.WaitIndex, IsGateStaged(final))
	}
}

// TestGateChoreo_RetrieveOwnDigLegIsNotParked: a reshuffle leg whose source is a
// lane slot is spliced at the gate (spliceLaneWait, dispatchGated) like any
// lane-sourced order, and is not parked by its own parent's dig lock, which
// only the leg can clear. One leg, deliberately: admission's occupancy arm
// refuses a leg while a sibling is inside, so a two-leg fixture would prove
// that arm instead. The leg delivers to a line, so the case is the source
// gate, not gateEntryVerdict's store branch.
//
// MUTATION: make digAskerFor keep the order's own id instead of its parent's;
// the leg parks and "append calls = 0" fires.
func TestGateChoreo_RetrieveOwnDigLegIsNotParked(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneID, _, s1 := gateRetrieveLane(t, db, "GCDIG", "GCDIG-WAIT")
	line := lineNode(t, db, "GCDIG-LINE")

	// The reshuffle parent takes the dig.
	parent := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = protocol.StatusReshuffling
	})
	if !d.laneLock.TryLock(laneID, parent.ID) {
		t.Fatal("TryLock on a free lane must succeed")
	}

	leg := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = OrderTypeMove
		o.SourceNode = s1.Name
		o.DeliveryNode = line.Name
		o.ParentOrderID = &parent.ID
		o.Sequence = 1
		o.Status = "pending"
	})

	if _, err := d.DispatchDirect(leg, s1, line); err != nil {
		t.Fatalf("DispatchDirect: %v", err)
	}

	// The leg's tail went out: it entered the lane its own parent is digging,
	// the dig the leg exists to perform.
	appends := backend.ReleaseCalls()
	if len(appends) != 1 {
		reloaded, err := db.GetOrder(leg.ID)
		testutil.MustNoErr(t, err, "db.GetOrder(leg.ID)")
		t.Fatalf("append calls = %d, want 1 — the leg is parked at the gate by its own parent's dig "+
			"(leg %d, parent/dig owner %d, gate-staged=%v). Only this leg can end that dig, so nothing "+
			"clears the lock and the reshuffle never completes",
			len(appends), leg.ID, parent.ID, IsGateStaged(reloaded))
	}
	a := appends[0]
	if len(a.Blocks) != 2 || a.Blocks[0].Location != s1.Name || a.Blocks[1].Location != line.Name {
		t.Errorf("append blocks = %v, want [pickup@%s, dropoff@%s]", a.Blocks, s1.Name, line.Name)
	}
	finalRaw, err := db.GetOrder(leg.ID)
	if final := testutil.Must(t, finalRaw, err, "db.GetOrder(leg.ID)"); IsGateStaged(final) || final.WaitIndex != 1 {
		t.Errorf("the leg should be sealed (wait_index=1, not staged); got wait_index=%d staged=%v",
			final.WaitIndex, IsGateStaged(final))
	}

	// The dig row is untouched: the exemption lets the leg through and does not
	// end the dig; the reshuffle's completion does (LaneLock.Unlock).
	if owner := d.laneLock.LockedBy(laneID); owner != parent.ID {
		t.Errorf("dig owner after the leg passed = %d, want the parent %d still holding — "+
			"an exemption that released the dig would be a second writer for the lane hold",
			owner, parent.ID)
	}
}

// TestGateChoreo_RetrieveRebindsWhenItsBinMoved: the retrieve parks behind a
// dig; the dig relocates the wanted bin to another slot of the lane
// (MoveBinClearingStaging, the production move) and finishes; the retrieve
// goes out bound to where the bin is. The classifier reads burial at the bin's
// current node (pickupSlotNow), not at the slot the order names, which the
// shallower bin would read as burying. The fixture never writes the answer
// onto the order row.
//
// MUTATION: in pickupSlotNow, return the order's recorded source slot instead
// of the bin's current node; the retrieve parks and "append calls = 0" fires.
func TestGateChoreo_RetrieveRebindsWhenItsBinMoved(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneID, s0, s1 := gateRetrieveLane(t, db, "GCREB", "GCREB-WAIT")
	line := lineNode(t, db, "GCREB-LINE")

	atS1, err := db.ListBinsByNode(s1.ID)
	if err != nil || len(atS1) != 1 {
		t.Fatalf("fixture: bins at %s = %d (%v), want exactly the retrieve's target", s1.Name, len(atS1), err)
	}
	target := atS1[0]

	// A third party's dig holds the lane, so the retrieve pre-positions and dwells.
	digger := testdb.CreateOrder(t, db)
	if !d.laneLock.TryLock(laneID, digger.ID) {
		t.Fatal("TryLock on a free lane must succeed")
	}

	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = OrderTypeRetrieve
		o.SourceNode = s1.Name
		o.DeliveryNode = line.Name
		o.Status = "pending"
	})
	// The claim and bin_id stamp the scanner writes before it dispatches a plain
	// order; the rebind resolves through them. The lane is already dug, so the
	// claim bypasses reservations.Acquire (ClaimBinInDugLaneForTest).
	testdb.ClaimBinInDugLaneForTest(t, db, target.ID, order.ID)
	testdb.HoldCart(t, db, order.ID, target.ID)
	order.HoldFromBirth(target.ID)

	if _, err := d.DispatchDirect(order, s1, line); err != nil {
		t.Fatalf("DispatchDirect: %v", err)
	}
	if n := len(backend.ReleaseCalls()); n != 0 {
		t.Fatalf("append calls = %d, want 0 — a dig-held retrieve holds its tail", n)
	}

	// The dig relocates the wanted bin to the mouth slot, then finishes.
	if err := db.MoveBinClearingStaging(target.ID, s0.ID, false); err != nil {
		t.Fatalf("relocate bin %d to %s: %v", target.ID, s0.Name, err)
	}
	d.laneLock.Unlock(laneID, digger.ID)
	d.EvaluateLaneReleases(laneID)

	// The retrieve went out, bound to where the bin is.
	appends := backend.ReleaseCalls()
	if len(appends) != 1 {
		reloaded, err := db.GetOrder(order.ID)
		testutil.MustNoErr(t, err, "db.GetOrder(order.ID)")
		t.Fatalf("append calls = %d, want 1 — the retrieve is still parked with its bin at %s while the "+
			"order names %s (order %d, source_node %q, gate-staged=%v). Nothing moves the bin back, so "+
			"every later pass re-evaluates to the same refusal",
			len(appends), s0.Name, s1.Name, order.ID, reloaded.SourceNode, IsGateStaged(reloaded))
	}
	a := appends[0]
	if len(a.Blocks) != 2 {
		t.Fatalf("append blocks = %d (%v), want 2: [pickup@slot, dropoff@line]", len(a.Blocks), a.Blocks)
	}
	if a.Blocks[0].Location != s0.Name {
		t.Errorf("append pickup = %s, want the bin's CURRENT slot %s — a pickup bound to %s would send the "+
			"robot to an empty slot", a.Blocks[0].Location, s0.Name, s1.Name)
	}
	if a.Blocks[1].Location != line.Name {
		t.Errorf("append dropoff = %s, want the line %s", a.Blocks[1].Location, line.Name)
	}

	reloaded, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload")
	if reloaded.SourceNode != s0.Name {
		t.Errorf("source_node = %q, want %q — the rebind must be durable, not only in the blocks it emitted",
			reloaded.SourceNode, s0.Name)
	}
	if IsGateStaged(reloaded) || reloaded.WaitIndex != 1 {
		t.Errorf("after release the retrieve should be sealed (wait_index=1, not staged); got wait_index=%d staged=%v",
			reloaded.WaitIndex, IsGateStaged(reloaded))
	}
	var steps []resolvedStep
	testutil.MustNoErr(t, json.Unmarshal([]byte(reloaded.StepsJSON), &steps), "stored plan is not parseable")
	if len(steps) != 3 || steps[1].Action != protocol.ActionPickup || steps[1].Node != s0.Name {
		t.Errorf("stored plan = %+v, want the pickup step re-pointed at %s — steps_json is what a crash "+
			"between rebind and append replays from", steps, s0.Name)
	}
}

// hrHeldRetrieve is a retrieve standing at its lane's mark behind a third
// party's dig, its bin at the deep slot (TestGateChoreo_RetrieveRebindsWhenItsBinMoved's
// fixture, the dig left held). It returns the order, its bin and the dig.
func hrHeldRetrieve(t *testing.T, db *store.DB, d *Dispatcher, prefix string) (laneID int64, s0, s1 *nodes.Node,
	order *orders.Order, binID, digger int64) {
	t.Helper()
	laneID, s0, s1 = gateRetrieveLane(t, db, prefix, prefix+"-WAIT")
	line := lineNode(t, db, prefix+"-LINE")
	atS1, err := db.ListBinsByNode(s1.ID)
	if err != nil || len(atS1) != 1 {
		t.Fatalf("fixture: bins at %s = %d (%v), want exactly the retrieve's target", s1.Name, len(atS1), err)
	}
	dig := testdb.CreateOrder(t, db)
	if !d.laneLock.TryLock(laneID, dig.ID) {
		t.Fatal("TryLock on a free lane must succeed")
	}
	order = testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = OrderTypeRetrieve
		o.SourceNode = s1.Name
		o.DeliveryNode = line.Name
		o.Status = "pending"
	})
	testdb.ClaimBinInDugLaneForTest(t, db, atS1[0].ID, order.ID)
	testdb.HoldCart(t, db, order.ID, atS1[0].ID)
	order.HoldFromBirth(atS1[0].ID)
	_, err = d.DispatchDirect(order, s1, line)
	testutil.MustNoErr(t, err, "DispatchDirect")
	markStaged(t, db, order.ID)
	order, err = db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload the retrieve")
	if !IsGateStaged(order) {
		t.Fatalf("fixture: the retrieve must stand at the mark behind the dig (wait_index %d)", order.WaitIndex)
	}
	return laneID, s0, s1, order, atS1[0].ID, dig.ID
}

// TestHardRelease_ARetrieveBehindADigStaysHeldAndNamesTheDig: the engineer's
// release of a retrieve held behind a foreign dig runs its group's pass, which
// holds it: nothing is sent, and the engineer is told the dig's cause and the
// dig's order. Once the dig lets the lane go, the same release lets the
// retrieve in, once, its pickup re-bound to where the bin sits now.
func TestHardRelease_ARetrieveBehindADigStaysHeldAndNamesTheDig(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)
	laneID, s0, _, order, binID, digger := hrHeldRetrieve(t, db, d, "HRDIG")
	testutil.MustNoErr(t, db.MoveBinClearingStaging(binID, s0.ID, false), "the dig moves the bin to the mouth")

	err := d.HardReleaseStagedOrder(order.ID, "test-engineer")
	held, rErr := db.GetOrder(order.ID)
	testutil.MustNoErr(t, rErr, "reload the retrieve")
	if err == nil || !strings.Contains(err.Error(), "still held ("+string(CauseLaneDigActive)+")") ||
		!strings.Contains(err.Error(), fmt.Sprintf("order %d", digger)) || !IsGateStaged(held) ||
		len(backend.ReleaseCalls()) != 0 {
		t.Fatalf("the engineer's release behind a dig: err %v, gate-staged=%v, %d appends; want it held at "+
			"its mark, the error naming %s and the dig's order %d", err, IsGateStaged(held),
			len(backend.ReleaseCalls()), CauseLaneDigActive, digger)
	}
	if row := hardReleaseRow(t, db, order.ID); !strings.Contains(row, "asked by test-engineer") ||
		!strings.Contains(row, fmt.Sprintf("order %d", digger)) {
		t.Errorf("the audit row %q does not say who asked and the dig that holds the lane", row)
	}

	d.laneLock.Unlock(laneID, digger)
	testutil.MustNoErr(t, d.HardReleaseStagedOrder(order.ID, "test-engineer"), "the engineer's release once the dig is gone")
	var red []string
	if calls := backend.ReleaseCalls(); len(calls) != 1 || len(calls[0].Blocks) == 0 ||
		calls[0].Blocks[0].Location != s0.Name {
		red = append(red, fmt.Sprintf("appends %+v, want one whose pickup is %s, where the bin sits now", calls, s0.Name))
	}
	occ, err := reservations.OccupantsOf(db.DB, laneID)
	testutil.MustNoErr(t, err, "read the lane's occupants")
	if !slices.Contains(occ, order.ID) {
		red = append(red, fmt.Sprintf("the lane's occupants are %v, want the released retrieve %d among them", occ, order.ID))
	}
	if len(red) != 0 {
		t.Fatalf("%v", red)
	}
}

// TestHardRelease_ABinGoneFromItsLaneStaysHeldAndSaysWhy: the bin a retrieve
// is owed has left its lane, and the lane is open. The engineer's release runs
// the pass, which holds it under the pass's cause, and nothing is sent.
func TestHardRelease_ABinGoneFromItsLaneStaysHeldAndSaysWhy(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)
	laneID, _, _, order, binID, digger := hrHeldRetrieve(t, db, d, "HRGONE")
	away := lineNode(t, db, "HRGONE-AWAY")
	testutil.MustNoErr(t, db.MoveBinClearingStaging(binID, away.ID, false), "the bin leaves the lane")
	d.laneLock.Unlock(laneID, digger)

	err := d.HardReleaseStagedOrder(order.ID, "test-engineer")
	after, rErr := db.GetOrder(order.ID)
	testutil.MustNoErr(t, rErr, "reload the retrieve")
	want := "still held (" + string(CauseGatePickupElsewhere) + ")"
	if err == nil || !strings.Contains(err.Error(), want) || len(backend.ReleaseCalls()) != 0 || !IsGateStaged(after) {
		t.Fatalf("the engineer's release of a retrieve whose bin left the lane: err %v, %d appends, "+
			"gate-staged=%v; want it %s, nothing sent, the order still at its mark", err,
			len(backend.ReleaseCalls()), IsGateStaged(after), want)
	}
}

// hardReleaseRow is the order's last hard_release audit row, "" for none.
func hardReleaseRow(t *testing.T, db *store.DB, orderID int64) string {
	t.Helper()
	all, err := db.ListEntityAudit("order", orderID)
	testutil.MustNoErr(t, err, "read the order's audit")
	row := ""
	for _, a := range all {
		if a.Action == "hard_release" {
			row = a.NewValue
		}
	}
	return row
}
