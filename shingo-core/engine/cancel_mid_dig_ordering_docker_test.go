//go:build docker

package engine

import (
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/eventbus"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
)

// cancelObservation is one subscriber's-eye view of a cancellation: which order
// was announced, and what the parent looked like at that moment.
type cancelObservation struct {
	orderID      int64
	parentStatus protocol.Status
}

// TestCompound_OperatorCancelMidDig_ParentIsTornDownFirst pins that
// HandleOrderCancel cancels the parent before its children: a subscriber of
// EventOrderCancelled (the lane gate's RedriveHeldCompoundLegs) reaches back
// into the compound, so an observer on the real bus reads the parent's row as
// each cancel is announced. End-state tests see the same rows either way.
//
// Scar: children first, the redrive dissolved the dig and the terminal arm
// raced the parent's own cancel to `failed`: an operator asked for cancelled
// and got failed.
//
// MUTATION (verified): in dispatcher.go HandleOrderCancel, swap the two
// teardown lines so cancelCompoundChildren runs first: every assertion fires.
func TestCompound_OperatorCancelMidDig_ParentIsTornDownFirst(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	// A four-deep lane, so the dig has several legs and the teardown has
	// something to be half-way through. Two would demonstrate the ordering; the
	// depth is what makes the window a real one rather than a single instant.
	sc := testdb.SetupCompound(t, db, testdb.CompoundConfig{
		Prefix:      "CANCELORD",
		NumSlots:    4,
		NumShuffles: 4,
		TargetSlot:  4,
		TargetAge:   2 * time.Hour,
	})

	sim := simulator.New()
	eng := newTestEngine(t, db, sim)
	d := eng.Dispatcher()
	env := testEnvelope()

	d.HandleOrderRequest(env, &protocol.OrderRequest{
		OrderUUID:    "cancelord-dig",
		OrderType:    dispatch.OrderTypeRetrieve,
		PayloadCode:  sc.Payload.Code,
		SourceNode:   sc.Grp.Name,
		DeliveryNode: sc.LineNode.Name,
		Quantity:     1,
	})

	parent := testdb.RequireOrderStatus(t, db, "cancelord-dig", dispatch.StatusReshuffling)
	children, err := db.ListChildOrders(parent.ID)
	if err != nil {
		t.Fatalf("list children: %v", err)
	}
	if len(children) < 2 {
		t.Fatalf("fixture: expected several legs under the dig, got %d — with one leg there is no "+
			"half-way for an observer to catch", len(children))
	}
	childIDs := map[int64]bool{}
	for _, c := range children {
		childIDs[c.ID] = true
	}

	// The first leg is out and its robot is moving: the operator is cancelling a
	// dig that is genuinely under way, not a plan on paper.
	first, err := db.GetOrder(children[0].ID)
	if err != nil {
		t.Fatalf("get first leg: %v", err)
	}
	if first.VendorOrderID == "" {
		t.Fatal("fixture: the first leg was never dispatched")
	}
	sim.DriveState(first.VendorOrderID, "RUNNING")

	// THE OBSERVER. Reads the parent's row from the database at announcement
	// time — not a cached struct — because the row is what every real subscriber
	// consults, and the guard the dissolve and the terminal arm both check is
	// "has the parent left `reshuffling`".
	var mu sync.Mutex
	var seen []cancelObservation
	var parentFailed bool
	eventbus.SubscribeTyped(eng.Events, func(evt eventbus.TypedEvent[EventType, OrderCancelledEvent]) {
		p, err := db.GetOrder(parent.ID)
		if err != nil {
			return
		}
		mu.Lock()
		seen = append(seen, cancelObservation{orderID: evt.Payload.OrderID, parentStatus: p.Status})
		mu.Unlock()
	}, EventOrderCancelled)
	eventbus.SubscribeTyped(eng.Events, func(evt eventbus.TypedEvent[EventType, OrderFailedEvent]) {
		if evt.Payload.OrderID == parent.ID {
			mu.Lock()
			parentFailed = true
			mu.Unlock()
		}
	}, EventOrderFailed)

	d.HandleOrderCancel(env, &protocol.OrderCancel{
		OrderUUID: "cancelord-dig",
		Reason:    "operator cancelled mid-dig",
	})

	mu.Lock()
	observed := append([]cancelObservation(nil), seen...)
	sawParentFailed := parentFailed
	mu.Unlock()

	if len(observed) == 0 {
		t.Fatal("no cancellation was announced at all — the teardown emitted nothing, so this test " +
			"is asserting over an empty list and would pass for the wrong reason")
	}

	// THE PARENT GOES FIRST. Not "the parent is cancelled by the end" — first,
	// before anything else in the family is announced, because the first thing an
	// observer can see has to be a parent that has left `reshuffling`.
	if observed[0].orderID != parent.ID {
		t.Errorf("the first cancellation announced was order %d (a leg), not the parent %d — a "+
			"subscriber woken by it finds the compound half torn down",
			observed[0].orderID, parent.ID)
	}

	// AND NOBODY EVER SEES HALF-DONE. Every leg's announcement must find the
	// parent already terminal; a leg announced over a `reshuffling` parent is
	// exactly the state RedriveHeldCompoundLegs re-admits into and the dissolve
	// dissolves.
	sawChild := false
	for i, obs := range observed {
		if !childIDs[obs.orderID] {
			continue
		}
		sawChild = true
		if obs.parentStatus != protocol.StatusCancelled {
			t.Errorf("announcement %d cancelled leg %d while the parent read %q — the teardown is "+
				"observable in progress, and the observers of this event reach back into the compound "+
				"(RedriveHeldCompoundLegs → AdvanceCompoundOrder) rather than merely watching it",
				i, obs.orderID, obs.parentStatus)
		}
	}
	if !sawChild {
		t.Error("no LEG cancellation was announced — every child was already terminal, so the " +
			"ordering this test exists for was never exercised")
	}

	// THE OPERATOR GETS WHAT THEY ASKED FOR. `failed` and `cancelled` are both
	// terminal and both release everything, so the end-state assertions in
	// TestCompound_CancelParentWhileChildInFlight cannot tell them apart — but one
	// of them raises an alarm against a dig nothing went wrong with.
	if sawParentFailed {
		t.Error("the parent was announced FAILED during a cancel — an operator asked for cancelled " +
			"and an observer of the teardown turned it into a fault report")
	}
	final, err := db.GetOrder(parent.ID)
	if err != nil {
		t.Fatalf("read the parent back: %v", err)
	}
	if final.Status != protocol.StatusCancelled {
		t.Errorf("parent finished %q, want %q", final.Status, protocol.StatusCancelled)
	}
}
