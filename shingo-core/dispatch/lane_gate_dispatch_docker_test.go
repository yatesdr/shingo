//go:build docker

package dispatch

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// gateChoreoLane builds a gated lane (a group, a LANE with the given wait point,
// and two depth-ordered slots) and returns the lane id plus its shallow (depth-0)
// and deep (depth-1) slots. A blank gatePoint leaves the lane unmarked, which is
// the whole of "not gated".
func gateChoreoLane(t *testing.T, db *store.DB, name, gatePoint string) (laneID int64, s0, s1 *nodes.Node) {
	t.Helper()
	_, laneID, s0 = gatedLane(t, db, name, gatePoint)
	slots, err := db.ListLaneSlots(laneID)
	if err != nil {
		t.Fatalf("list slots: %v", err)
	}
	for _, s := range slots {
		dptRaw, err := db.GetSlotDepth(s.ID)
		if dpt := testutil.Must(t, dptRaw, err, "db.GetSlotDepth(s.ID)"); dpt == 1 {
			s1 = s
		}
	}
	if s1 == nil {
		t.Fatal("fixture should have a depth-1 slot")
	}
	return laneID, s0, s1
}

// TestGateChoreo_OpenValveCreatesUnsealedThenAppends pins the uniform shape: every
// lane-bound order on a gated group ships unsealed, ending at the wait point, with
// no bypass for the uncontended case. With the lane clear the create is
// Complete:false with a Wait block and no dropoff, and the dropoff arrives as a
// separate sealing append: the open and contended paths are one code path.
func TestGateChoreo_OpenValveCreatesUnsealedThenAppends(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	// The valve is a release and asks the chooser, which binds a store to its
	// lane's deepest reachable slot; the order aims at that slot, so the append
	// is the one dropoff it named.
	_, _, s0 := gateChoreoLane(t, db, "GCOPEN", "GCOPEN-WAIT")
	line := lineNode(t, db, "GCOPEN-LINE")
	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = s0.Name
		o.Status = "pending"
	})

	vendorID, err := d.DispatchDirect(order, line, s0)
	if err != nil {
		t.Fatalf("DispatchDirect: %v", err)
	}

	creates := backend.CreateRequests()
	if len(creates) != 1 {
		t.Fatalf("create calls = %d, want 1", len(creates))
	}
	c := creates[0]
	if c.Complete {
		t.Error("a lane-bound order must be created UNSEALED (Complete=false) even when the lane is clear — no bypass class")
	}
	if len(c.Blocks) != 2 {
		t.Fatalf("create blocks = %d (%v), want 2: [pickup@source, wait@gate]", len(c.Blocks), c.Blocks)
	}
	if c.Blocks[0].Location != line.Name || c.Blocks[1].Location != "GCOPEN-WAIT" {
		t.Errorf("create blocks = [%s, %s], want [%s, GCOPEN-WAIT]", c.Blocks[0].Location, c.Blocks[1].Location, line.Name)
	}
	if c.Blocks[1].BinTask != "Wait" {
		t.Errorf("second create block binTask = %q, want Wait", c.Blocks[1].BinTask)
	}
	for _, b := range c.Blocks {
		if b.Location == s0.Name {
			t.Error("the create must NOT contain the dropoff — the slot is bound at append time")
		}
	}

	// The valve was open, so the tail went out immediately, in the same call.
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
	if len(a.Blocks) != 1 || a.Blocks[0].Location != s0.Name {
		t.Fatalf("append blocks = %v, want exactly [dropoff@%s]", a.Blocks, s0.Name)
	}
	// Block ids must continue the create's numbering, not restart — a duplicate id
	// is the one thing SEER rejects outright.
	if a.Blocks[0].BlockID == c.Blocks[0].BlockID || a.Blocks[0].BlockID == c.Blocks[1].BlockID {
		t.Errorf("appended block id %q collides with a create block id", a.Blocks[0].BlockID)
	}

	// Durable truth on the order row: the tail landed, so wait_index advanced and
	// the order is no longer gate-staged.
	reloaded, err := db.GetOrder(order.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.WaitIndex != 1 {
		t.Errorf("wait_index = %d, want 1 after the tail sealed the order", reloaded.WaitIndex)
	}
	if IsGateStaged(reloaded) {
		t.Error("an order whose valve opened must not read as gate-staged")
	}
	if reloaded.StepsJSON == "" {
		t.Fatal("the gated plan must be persisted for restart recovery")
	}
	var steps []resolvedStep
	if err := json.Unmarshal([]byte(reloaded.StepsJSON), &steps); err != nil {
		t.Fatalf("stored plan is not parseable: %v", err)
	}
	if len(steps) != 3 || steps[1].Action != protocol.ActionWait {
		t.Errorf("stored plan = %+v, want [pickup, wait, dropoff]", steps)
	}
	if reloaded.Coordinated {
		t.Error("a plain gated order must stay NOT coordinated — steps_json presence must not flip provenance")
	}
}

// TestGateChoreo_ContendedCreatesUnsealedAndHolds: same create, no tail. The
// order is left gate-staged for the release evaluator (increment 4).
func TestGateChoreo_ContendedCreatesUnsealedAndHolds(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	_, s0, s1 := gateChoreoLane(t, db, "GCHOLD", "GCHOLD-WAIT")
	line := lineNode(t, db, "GCHOLD-LINE")

	// A deeper cross-origin store is in flight and has not placed: Tier 2 parks
	// the shallow entrant, so its valve is CLOSED.
	deep := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = s1.Name
		// STILL COMING, NOT YET DISPATCHED. See stageDeeperBlocker: a gated
		// lane no longer writes a destination mouth row, so a blocker states
		// itself through stillComingToLane's not-dispatched arm instead of
		// through a row. Same order, same depth, same Tier-2 wall.
		o.Status = "queued"
	})
	testutil.MustNoErr(t, db.ReserveSlot(s1.ID, deep.ID), "the deeper store holds its slot (a plan alone walls nothing)")

	shallow := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = s0.Name
		o.Status = "pending"
	})
	if _, err := d.DispatchDirect(shallow, line, s0); err != nil {
		t.Fatalf("DispatchDirect: %v", err)
	}

	creates := backend.CreateRequests()
	if len(creates) != 1 || creates[0].Complete {
		t.Fatalf("want exactly 1 UNSEALED create, got %d (complete=%v)", len(creates), len(creates) > 0 && creates[0].Complete)
	}
	if n := len(backend.ReleaseCalls()); n != 0 {
		t.Fatalf("append calls = %d, want 0 — a contended order must hold its tail", n)
	}

	reloaded, err := db.GetOrder(shallow.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.WaitIndex != 0 {
		t.Errorf("wait_index = %d, want 0 — no tail was appended", reloaded.WaitIndex)
	}
	if !IsGateStaged(reloaded) {
		t.Errorf("a contended gated order must read as gate-staged (steps=%q wait=%d vendor=%q coordinated=%v)",
			reloaded.StepsJSON, reloaded.WaitIndex, reloaded.VendorOrderID, reloaded.Coordinated)
	}
}
