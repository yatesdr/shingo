package fulfillment

import (
	"errors"
	"testing"

	"shingo/protocol"
	"shingocore/dispatch"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// These tests pin soft until complete (docs/reservations.md) on the plain path:
// it soft-holds its destination slot and its source bin (pending reservations,
// no hard claimed_by) while it waits, and the hand claims both, in one
// transaction, just before the fleet call.

// foundFinderFor returns a finder that reports a found bin at a resolved source node.
func foundFinderFor(binID int64, nodeName string) *fakeFinder {
	return &fakeFinder{result: dispatch.SourceResult{
		Outcome: dispatch.OutcomeFound,
		Bin:     &bins.Bin{ID: binID},
		Node:    &nodes.Node{ID: 900 + binID, Name: nodeName},
	}}
}

// storageDest seeds a node typed as a concrete storage dropoff (a STOR child), so
// the dispatch the fake hand records names a storage destination.
func storageDest(f *fakeStore, name string, id int64) *nodes.Node {
	n := &nodes.Node{ID: id, Name: name, NodeTypeCode: protocol.NodeClassSTOR}
	f.nodesByDot[name] = n
	return n
}

// TestRule1_NoHardClaimWhileWaitingForSlot pins the plain path's headline rule:
// an order waiting on its destination slot holds no hard bin claim. The bin is
// soft-reserved only, and the hand does not run until dispatch.
//
// Scar: the scanner once hard-claimed the bin before it reserved the slot, so a
// slot wait stranded a hard claim.
func TestRule1_NoHardClaimWhileWaitingForSlot(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	order := seedQueuedRetrieve(f, 200, "STOR-01")
	order.PayloadCode = "PN-R1"
	storageDest(f, "STOR-01", 2000)
	// Slot reserve fails (another order holds the slot) → the order waits in queued.
	dispatcher := &recordingDispatcher{reserveErr: errors.New("slot held by order 999")}
	s := newScannerWith(t, f, foundFinderFor(201, "SRC-01"), dispatcher, func(int64, string, string) {
		t.Errorf("soft-holding must not fail the order")
	})

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0 (parked on slot wait)", got)
	}
	if len(dispatcher.confirmCalls) != 0 {
		t.Errorf("confirm-at-dispatch must not run while waiting on a slot: %+v", dispatcher.confirmCalls)
	}
	// The order rests in `queued`, under waiting_for_slot.
	last := f.queueReasons[len(f.queueReasons)-1]
	if last.Code != string(protocol.QueueWaitingForSlot) {
		t.Errorf("queue_code = %q, want waiting_for_slot", last.Code)
	}
	for _, u := range f.statusUpdates {
		if u.Status != string(protocol.StatusQueued) {
			t.Fatalf("a soft-holding order rests in queued, got trail %v", f.statusUpdates)
		}
	}
}

// TestRule1_ConfirmAtDispatchHardClaimsBoth: once dispatch proceeds, the confirm
// step hard-claims BOTH the slot (storage dest) and the bin — exactly once, and
// only at dispatch (not at acquire). Before dispatch the bin is soft only.
func TestRule1_ConfirmAtDispatchHardClaimsBoth(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	order := seedQueuedRetrieve(f, 201, "STOR-02")
	order.PayloadCode = "PN-R1B"
	storageDest(f, "STOR-02", 2001)
	dispatcher := &recordingDispatcher{}
	s := newScannerWith(t, f, foundFinderFor(202, "SRC-02"), dispatcher, func(int64, string, string) {
		t.Errorf("happy path must not fail the order")
	})

	if got := s.RunOnce(); got != 1 {
		t.Fatalf("RunOnce: got %d, want 1 (dispatched)", got)
	}
	// One confirm-at-dispatch call carrying the bin id + the storage dest.
	if len(dispatcher.confirmCalls) != 1 {
		t.Fatalf("confirm-at-dispatch calls = %d, want 1: %+v", len(dispatcher.confirmCalls), dispatcher.confirmCalls)
	}
	cc := dispatcher.confirmCalls[0]
	if cc.orderID != 201 || cc.binID != 202 || cc.dest != "STOR-02" {
		t.Errorf("confirm call = %+v, want {order 201, bin 202, dest STOR-02}", cc)
	}
}

// TestRule1_ReentryReusesOwnBin: a soft-holding order re-entered on a later tick
// (still queued, BinID set at soft-acquire) reuses ITS OWN bin — the finder is
// never consulted again, no second bin is reserved. This is the owner-aware keep
// arm: the SQL finders exclude pending-reserved bins owner-blind, so re-finding
// would shop a second bin and double-source.
func TestRule1_ReentryReusesOwnBin(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	heldBin := int64(203)
	order := &orders.Order{
		ID: 202, Status: protocol.StatusQueued, OrderType: protocol.OrderTypeRetrieve,
		SourceNode: "SRC-03", DeliveryNode: "STOR-03", PayloadCode: "PN-R1C",
	}
	order.HoldFromBirth(heldBin)
	f.queued = append(f.queued, order)
	f.ordersByID[202] = order
	f.nodesByDot["SRC-03"] = &nodes.Node{ID: 903, Name: "SRC-03"}
	storageDest(f, "STOR-03", 2003)
	// A found finder that, if consulted, would return a DIFFERENT bin — proving the
	// held bin is reused, not re-found.
	finder := foundFinderFor(9999, "WRONG-SRC")
	dispatcher := &recordingDispatcher{}
	s := newScannerWith(t, f, finder, dispatcher, func(int64, string, string) {
		t.Errorf("re-entry must not fail the order")
	})

	if got := s.RunOnce(); got != 1 {
		t.Fatalf("RunOnce: got %d, want 1 (re-entered and dispatched)", got)
	}
	if len(finder.calls) != 0 {
		t.Errorf("re-entry must NOT consult the finder (owner-aware reuse): %+v", finder.calls)
	}
	// The held bin (203) is reused — confirm carries 203, not 9999.
	if len(dispatcher.confirmCalls) != 1 || dispatcher.confirmCalls[0].binID != 203 {
		t.Errorf("confirm = %+v, want the held bin 203 (reused, not re-found)", dispatcher.confirmCalls)
	}
}

// TestRule1_ConfirmFailKeepsSoftHold: a confirm-at-dispatch failure (e.g. the pending
// reservation was reaped) parks the order under claim_failed and KEEPS
// the soft hold — next tick re-enters via BinID and re-confirms (owner-idempotent).
// No hard claim is left stranded on a non-dispatched order.
func TestRule1_ConfirmFailKeepsSoftHold(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	heldBin := int64(204)
	order := &orders.Order{
		ID: 203, Status: protocol.StatusQueued, OrderType: protocol.OrderTypeRetrieve,
		SourceNode: "SRC-04", DeliveryNode: "STOR-04", PayloadCode: "PN-R1D",
	}
	order.HoldFromBirth(heldBin)
	f.queued = append(f.queued, order)
	f.ordersByID[203] = order
	f.nodesByDot["SRC-04"] = &nodes.Node{ID: 904, Name: "SRC-04"}
	storageDest(f, "STOR-04", 2004)
	// The soft hold is seeded, or "keeps its soft hold" would be the case with no
	// hold, which TestRule1_ConfirmFailWithNoHoldForgetsTheBin pins.
	f.reservedBins = append(f.reservedBins, [2]int64{heldBin, order.ID})
	dispatcher := &recordingDispatcher{confirmErr: errors.New("pending reservation reaped")}
	s := newScannerWith(t, f, foundFinderFor(204, "SRC-04"), dispatcher, func(int64, string, string) {
		t.Errorf("confirm failure must requeue, not fail the order")
	})

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0 (confirm failed, requeued)", got)
	}
	if len(dispatcher.confirmCalls) != 1 {
		t.Fatalf("confirm must be attempted once: %+v", dispatcher.confirmCalls)
	}
	last := f.queueReasons[len(f.queueReasons)-1]
	if last.Code != string(protocol.QueueWaitingForMaterial) || last.Cause != "claim-failed" {
		t.Errorf("queue on confirm fail = %+v, want waiting_for_material/claim-failed", last)
	}
	for _, u := range f.statusUpdates {
		if u.Status != string(protocol.StatusQueued) {
			t.Fatalf("a confirm-failed order rests in queued, got %v", f.statusUpdates)
		}
	}
}

// TestRule1_ConfirmFailWithNoHoldForgetsTheBin pins the difference between a
// wait and a loop: keeping the hold and retrying is right for a lost race, and
// wrong when the hold is gone, since the hand's claim seatbelt lands only over
// this order's live reservation and dispatchHeldBin does not re-find. An order
// whose hold was reaped forgets its bin pointer, so the finder picks again.
//
// Scar: a sim order sat under claim-failed for 52 sim-minutes, logging several
// times a second that its bin was "locked, already claimed, or does not exist"
// while the bin was free and the order held no reservation: the message names
// three conditions the SQL tests and omits the one that failed.
func TestRule1_ConfirmFailWithNoHoldForgetsTheBin(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	heldBin := int64(304)
	order := &orders.Order{
		ID: 303, Status: protocol.StatusQueued, OrderType: protocol.OrderTypeRetrieve,
		SourceNode: "SRC-05", DeliveryNode: "STOR-05", PayloadCode: "PN-R1E",
	}
	order.HoldFromBirth(heldBin)
	f.queued = append(f.queued, order)
	f.ordersByID[303] = order
	f.nodesByDot["SRC-05"] = &nodes.Node{ID: 905, Name: "SRC-05"}
	storageDest(f, "STOR-05", 2005)
	// NO reservation for this order: the hold was reaped and only the pointer is left.
	dispatcher := &recordingDispatcher{confirmErr: errors.New("bin is locked, already claimed, or does not exist")}
	s := newScannerWith(t, f, foundFinderFor(304, "SRC-05"), dispatcher, func(int64, string, string) {
		t.Errorf("a lost hold must re-find, not fail the order")
	})

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0", got)
	}
	if len(f.clearedBinIDs) != 1 || f.clearedBinIDs[0] != order.ID {
		t.Fatalf("the stale bin pointer was not forgotten (%v). Without that the order stays in the "+
			"held-bin arm retrying a seatbelt that can never open — order 22, 52 minutes", f.clearedBinIDs)
	}
	last := f.queueReasons[len(f.queueReasons)-1]
	if last.Cause == "claim-failed" {
		t.Errorf("cause = %+v, want something other than claim-failed: the bin is not claimed by "+
			"anyone, and that cause sends a reader looking for the order that took it", last)
	}
}

// TestRule1_ConfirmFailWithNoHoldHoldsANamedCartAgain is the named half of
// the no-hold case. A named order keeps its row for the cart it was issued for (the
// scanner's forget leaves it), so forgetting would route it straight back to
// the held arm. Re-finding it could only ever fetch that cart, so the held arm
// takes the soft hold on it again, in the finder's one statement, and forgets
// nothing.
func TestRule1_ConfirmFailWithNoHoldHoldsANamedCartAgain(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	named := int64(314)
	order := &orders.Order{
		ID: 313, Status: protocol.StatusQueued, OrderType: protocol.OrderTypeMove,
		NamedBinID: &named, SourceNode: "SRC-07", DeliveryNode: "STOR-07", PayloadCode: "PN-R1G",
	}
	order.HoldFromBirth(named)
	f.queued = append(f.queued, order)
	f.ordersByID[313] = order
	f.nodesByDot["SRC-07"] = &nodes.Node{ID: 907, Name: "SRC-07"}
	storageDest(f, "STOR-07", 2007)
	// NO reservation for this order: the hold was reaped and only its row is left.
	dispatcher := &recordingDispatcher{confirmErr: errors.New("bin is locked, already claimed, or does not exist")}
	s := newScannerWith(t, f, foundFinderFor(314, "SRC-07"), dispatcher, func(int64, string, string) {
		t.Errorf("a lost hold on a named cart must hold it again, not fail the order")
	})

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0", got)
	}
	if len(f.clearedBinIDs) != 0 {
		t.Errorf("the named order was forgotten (%v): its row survives, so it would come straight "+
			"back to the held arm and the seatbelt that cannot open", f.clearedBinIDs)
	}
	held := false
	for _, r := range f.reservedBins {
		held = held || (r[0] == named && r[1] == order.ID)
	}
	if !held {
		t.Fatalf("the named cart %d was not held again (reserved: %v)", named, f.reservedBins)
	}
}

// TestScanner_AMovesEndingSaysWhatStandsOnItsSource: a move whose bin has left
// its source ends saying so, and names the bin found there only when one was: an
// order that held its own bin looked for no other.
func TestScanner_AMovesEndingSaysWhatStandsOnItsSource(t *testing.T) {
	t.Parallel()
	const left = "move 313 was for bin 314, which is no longer on SRC-07"
	for _, tc := range []struct {
		name string
		held bool
		want string
	}{
		{"it held its bin", true, left},
		{"another bin was found", false, left + " (found bin 999 there)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeStore()
			named := int64(314)
			order := &orders.Order{
				ID: 313, Status: protocol.StatusQueued, OrderType: protocol.OrderTypeMove, SourceIntent: dispatch.SourceIntentLocal,
				NamedBinID: &named, SourceNode: "SRC-07", DeliveryNode: "STOR-07", PayloadCode: "PN-R1G",
			}
			dispatcher := &recordingDispatcher{}
			if tc.held {
				order.HoldFromBirth(named)
				dispatcher.confirmErr = reservations.ErrNotTheNamedBin
			} else {
				f.errReserveBin = reservations.ErrNotTheNamedBin
			}
			f.queued = append(f.queued, order)
			f.ordersByID[313] = order
			f.nodesByDot["SRC-07"] = &nodes.Node{ID: 907, Name: "SRC-07"}
			storageDest(f, "STOR-07", 2007)
			s := newScannerWith(t, f, foundFinderFor(999, "SRC-07"), dispatcher, func(int64, string, string) {
				t.Errorf("a move whose bin has left is skipped, not failed")
			})
			s.RunOnce()
			if len(dispatcher.skipDetails) != 1 || dispatcher.skipDetails[0] != tc.want {
				t.Errorf("ended with %q, want %q", dispatcher.skipDetails, tc.want)
			}
		})
	}
}

// TestRule1_ConfirmFailUnreadableReservationsKeepsTheHold pins the direction of
// the doubt. The caller uses a false answer to THROW AWAY a soft hold, so an
// unreadable reservations table must read as "the hold stands" — otherwise a
// database blink sends an order shopping for a second bin while it owns the
// first.
func TestRule1_ConfirmFailUnreadableReservationsKeepsTheHold(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	heldBin := int64(404)
	order := &orders.Order{
		ID: 403, Status: protocol.StatusQueued, OrderType: protocol.OrderTypeRetrieve,
		SourceNode: "SRC-06", DeliveryNode: "STOR-06", PayloadCode: "PN-R1F",
	}
	order.HoldFromBirth(heldBin)
	f.queued = append(f.queued, order)
	f.ordersByID[403] = order
	f.nodesByDot["SRC-06"] = &nodes.Node{ID: 906, Name: "SRC-06"}
	storageDest(f, "STOR-06", 2006)
	f.errListReservations = errors.New("reservations table unreadable")
	dispatcher := &recordingDispatcher{confirmErr: errors.New("confirm refused")}
	s := newScannerWith(t, f, foundFinderFor(404, "SRC-06"), dispatcher, func(int64, string, string) {
		t.Errorf("must not fail the order")
	})

	if got := s.RunOnce(); got != 0 {
		t.Fatalf("RunOnce: got %d, want 0", got)
	}
	if len(f.clearedBinIDs) != 0 {
		t.Fatalf("a hold was thrown away because the reservations read failed (%v) — the doubt must "+
			"fall toward keeping it", f.clearedBinIDs)
	}
}
