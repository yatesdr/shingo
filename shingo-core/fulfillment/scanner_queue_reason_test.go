package fulfillment

import (
	"errors"
	"fmt"
	"testing"

	"shingo/protocol"
	"shingocore/dispatch"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// Sentinel errors injected into the fakes to drive each requeue path.
var (
	errFleet = errors.New("fleet create failed")
	errClaim = errors.New("claim race")
	// errReserve is a genuine slot-contention refusal, wrapping the sentinel the
	// reserve arm tags contention with, so a test injecting it asserts the
	// contended cause on the real classification, not on any error at all.
	errReserve = fmt.Errorf("%w: another order holds it", dispatch.ErrSlotContended)
	// errReserveRead is the OTHER shape at the same door: the reserve could not be
	// evaluated at all. Nothing is known about the slot.
	errReserveRead = fmt.Errorf("count bins at LINE-D: %w", dispatch.ErrSlotUnreadable)
)

// TestScanner_RequeuePaths_SetQueueCode pins that each requeue path parks the
// order under a structured queue code for its own cause:
//   - fleet dispatch failure (plain and held-bin) → fleet_unavailable
//   - claim contention requeue                   → waiting_for_material
//   - destination slot reserve conflict          → waiting_for_slot
//
// The two fleet arms assert the door (Dispatcher.DemoteAfterFleetRefusal), not
// the store: the scanner names the wait, and that the name reaches the row is the
// door's own test (dispatch/fleet_demote_docker_test.go).
//
// Scar: four requeue paths once parked with no queue-reason write, leaving the
// previous wait's reason on the row.
func TestScanner_RequeuePaths_SetQueueCode(t *testing.T) {
	t.Parallel()

	// A dispatcher fake whose DispatchDirect always fails — drives the fleet-
	// unavailable requeue on BOTH the plain path and the held-bin path.
	failDispatch := &recordingDispatcher{directErr: errFleet}

	// --- Plain path: order with a found source, fleet dispatch fails ---
	t.Run("plain fleet fail sets fleet_unavailable", func(t *testing.T) {
		f := newFakeStore()
		order := seedQueuedRetrieve(f, 10, "LINE-A")
		order.PayloadCode = "PN-FLEET"
		// Source node + dest node resolve; finder returns a found bin.
		f.nodesByDot["LINE-A"] = &nodes.Node{ID: 100, Name: "LINE-A"}
		finder := foundFinderWith(20, "SRC-A")
		s := newScannerWith(t, f, finder, failDispatch, nil)
		s.RunOnce()

		assertDemoted(t, failDispatch, demoteCall{orderID: 10,
			code: string(protocol.QueueFleetUnavailable), cause: "fleet-error"})
	})

	// --- Held-bin path: order already holding a bin, fleet dispatch fails ---
	t.Run("held-bin fleet fail sets fleet_unavailable", func(t *testing.T) {
		f := newFakeStore()
		order := seedQueuedRetrieve(f, 11, "LINE-B")
		binID := int64(30)
		order.HoldFromBirth(binID)
		order.SourceNode = "SRC-B"
		f.nodesByDot["LINE-B"] = &nodes.Node{ID: 101, Name: "LINE-B"}
		f.nodesByDot["SRC-B"] = &nodes.Node{ID: 102, Name: "SRC-B"}
		// held-bin path does not consult the finder; pass a found stand-in so the
		// constructor is happy.
		s := newScannerWith(t, f, foundFinderWith(30, "SRC-B"), failDispatch, nil)
		s.RunOnce()

		assertDemoted(t, failDispatch, demoteCall{orderID: 11,
			code: string(protocol.QueueFleetUnavailable), cause: "fleet-error"})
	})

	// --- Bin soft-acquire race: ReserveForDispatch fails (another order reserved
	// the bin in the find→reserve window), order requeues waiting on material. ---
	t.Run("bin reserve race sets waiting_for_material", func(t *testing.T) {
		f := newFakeStore()
		order := seedQueuedRetrieve(f, 12, "LINE-C")
		order.PayloadCode = "PN-CLAIM"
		f.nodesByDot["LINE-C"] = &nodes.Node{ID: 103, Name: "LINE-C"}
		f.errReserveBin = errClaim // soft-reserve fails — the Rule-1 analog of the old claim race
		finder := foundFinderWith(40, "SRC-C")
		s := newScannerWith(t, f, finder, &recordingDispatcher{}, nil)
		s.RunOnce()

		// The plain path resolves dest + reserves the slot soft FIRST, then tries to
		// soft-acquire the bin; the race fails and requeues under material (lock-race).
		found := false
		for _, qr := range f.queueReasons {
			if qr.OrderID == 12 && qr.Code == string(protocol.QueueWaitingForMaterial) &&
				qr.Cause == "lock-race" {
				found = true
			}
		}
		if !found {
			t.Fatalf("soft-reserve race did not record waiting_for_material/lock-race; got %v", f.queueReasons)
		}
	})

	// --- Destination slot reserve conflict → waiting_for_slot ---
	t.Run("slot reserve conflict sets waiting_for_slot", func(t *testing.T) {
		f := newFakeStore()
		order := seedQueuedRetrieve(f, 13, "LINE-D")
		order.PayloadCode = "PN-SLOT"
		f.nodesByDot["LINE-D"] = &nodes.Node{ID: 104, Name: "LINE-D"}
		finder := foundFinderWith(50, "SRC-D")
		d := &recordingDispatcher{reserveErr: errReserve}
		s := newScannerWith(t, f, finder, d, nil)
		s.RunOnce()

		found := false
		for _, qr := range f.queueReasons {
			if qr.OrderID == 13 && qr.Code == string(protocol.QueueWaitingForSlot) &&
				qr.Cause == "slot-reserved" {
				found = true
			}
		}
		if !found {
			t.Fatalf("the store's destination-slot conflict did not record waiting_for_slot/slot-reserved; got %v", f.queueReasons)
		}
	})

	// --- An unreadable destination is not a contended one ---
	// A failed read parks under the reserve verdict's own cause, not "the slot is
	// contended". No fixture produces a hard DB error, which is why this seam
	// exists.
	t.Run("unreadable destination is not contention", func(t *testing.T) {
		f := newFakeStore()
		order := seedQueuedRetrieve(f, 14, "LINE-E")
		order.PayloadCode = "PN-READ"
		f.nodesByDot["LINE-E"] = &nodes.Node{ID: 105, Name: "LINE-E"}
		finder := foundFinderWith(51, "SRC-E")
		d := &recordingDispatcher{reserveErr: errReserveRead}
		s := newScannerWith(t, f, finder, d, nil)
		s.RunOnce()

		for _, qr := range f.queueReasons {
			if qr.OrderID != 14 {
				continue
			}
			if qr.Cause == string(dispatch.CauseStoreSlotContended) {
				t.Fatalf("a failed READ parked as %q. Nothing about the slot was established — "+
					"telling an operator it is contended invents a fact and points them at the "+
					"wrong end of the plant", qr.Cause)
			}
			if qr.Cause != string(dispatch.CauseCapacityCheckFailed) {
				t.Fatalf("an unreadable destination parked under %q, want %q — the undetermined "+
					"family", qr.Cause, dispatch.CauseCapacityCheckFailed)
			}
			return
		}
		t.Fatalf("order 14 recorded no queue reason at all; got %v", f.queueReasons)
	})

	// --- An UNRESOLVED GROUP is not a contended slot either ---
	t.Run("unresolved group names the resolution, not the slot", func(t *testing.T) {
		f := newFakeStore()
		order := seedQueuedRetrieve(f, 15, "SYN-GRP")
		order.PayloadCode = "PN-GRP"
		f.nodesByDot["SYN-GRP"] = &nodes.Node{ID: 106, Name: "SYN-GRP", IsSynthetic: true}
		finder := foundFinderWith(52, "SRC-G")
		unresolved := dispatch.SyntheticUnresolved{OrderID: 15, Group: "SYN-GRP",
			Err: errors.New("no available slot in node group SYN-GRP")}
		d := &recordingDispatcher{reserveErr: unresolved}
		s := newScannerWith(t, f, finder, d, nil)
		s.RunOnce()

		for _, qr := range f.queueReasons {
			if qr.OrderID != 15 {
				continue
			}
			if qr.Cause != string(dispatch.CauseNGRPResolve) {
				t.Fatalf("a destination that was never narrowed to one position parked under %q, "+
					"want %q — the row blames the slot layer for a resolution that never ran",
					qr.Cause, dispatch.CauseNGRPResolve)
			}
			return
		}
		t.Fatalf("order 15 recorded no queue reason at all; got %v", f.queueReasons)
	})
}

// foundFinderWith returns a finder that reports a found bin at the given node.
func foundFinderWith(binID int64, nodeName string) BinFinder {
	return &fakeFinder{result: dispatch.SourceResult{
		Outcome: dispatch.OutcomeFound,
		Bin:     &bins.Bin{ID: binID},
		Node:    &nodes.Node{ID: 900, Name: nodeName},
	}}
}

// TestScanner_APlanChangedUnderTheCreateYields: a create whose plan write the
// door refused (orders.ErrPlanChangeRefused: the order was cancelled or
// re-planned since the pass read it) held nothing and sent nothing, so the
// scanner yields, as it does to a lost ask CAS: no trip through the
// fleet-refusal door, no wait named on the row. Both arms, fresh bin and held.
func TestScanner_APlanChangedUnderTheCreateYields(t *testing.T) {
	t.Parallel()
	changed := fmt.Errorf("persist gated plan for order 20: %w", orders.ErrPlanChangeRefused)

	t.Run("fresh bin", func(t *testing.T) {
		d := &recordingDispatcher{directErr: changed}
		f := newFakeStore()
		order := seedQueuedRetrieve(f, 20, "LINE-P")
		order.PayloadCode = "PN-PLAN"
		f.nodesByDot["LINE-P"] = &nodes.Node{ID: 120, Name: "LINE-P"}
		s := newScannerWith(t, f, foundFinderWith(50, "SRC-P"), d, nil)
		s.RunOnce()
		if len(d.directCalls) != 1 {
			t.Fatalf("the create was asked %d times, want 1", len(d.directCalls))
		}
		assertYielded(t, d, f, 20)
	})

	t.Run("held bin", func(t *testing.T) {
		d := &recordingDispatcher{directErr: changed}
		f := newFakeStore()
		order := seedQueuedRetrieve(f, 21, "LINE-Q")
		order.HoldFromBirth(51)
		order.SourceNode = "SRC-Q"
		f.nodesByDot["LINE-Q"] = &nodes.Node{ID: 121, Name: "LINE-Q"}
		f.nodesByDot["SRC-Q"] = &nodes.Node{ID: 122, Name: "SRC-Q"}
		s := newScannerWith(t, f, foundFinderWith(51, "SRC-Q"), d, nil)
		s.RunOnce()
		if len(d.directCalls) != 1 {
			t.Fatalf("the create was asked %d times, want 1", len(d.directCalls))
		}
		assertYielded(t, d, f, 21)
	})
}

// assertYielded: the order met no door after its create and had no wait
// written on it.
func assertYielded(t *testing.T, d *recordingDispatcher, f *fakeStore, orderID int64) {
	t.Helper()
	if len(d.demoteCalls) != 0 {
		t.Errorf("order %d went through the fleet-refusal door %+v; a refused plan write is not the fleet's", orderID, d.demoteCalls)
	}
	for _, qr := range f.queueReasons {
		if qr.OrderID == orderID {
			t.Errorf("order %d had a wait written (%+v); the pass yields and the next reads it again", orderID, qr)
		}
	}
}

// assertDemoted checks that a fleet refusal reached the one door for this order,
// under the expected name. It reports what the door DID see, because "the wait
// was never named" and "the wait was named wrongly" are different defects and a
// bare "not found" cannot tell them apart.
func assertDemoted(t *testing.T, d *recordingDispatcher, want demoteCall) {
	t.Helper()
	for _, got := range d.demoteCalls {
		if got == want {
			return
		}
	}
	t.Errorf("order %d did not reach the fleet-refusal door as %+v; the door saw %+v",
		want.orderID, want, d.demoteCalls)
}
