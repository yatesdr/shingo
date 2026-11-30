package fulfillment

import (
	"errors"
	"fmt"
	"testing"

	"shingo/protocol"
	"shingocore/dispatch"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

// These pin the scanner's three dispositions of a buried source cheaply: plan
// the dig, wait out congestion, fail a structural refusal. Burial arises over
// time (a waiting order's lane buried by a later store), and the scanner is what
// asks the order again (docs/order-builder-dispatch.md, "The scanner's plain
// path"). engine/engine_buried_replay_test.go runs it on a real database.

func buriedFinder() *fakeFinder {
	return &fakeFinder{result: dispatch.SourceResult{
		Outcome: dispatch.OutcomeReshuffle,
		Buried: &dispatch.BuriedError{
			Bin:    &bins.Bin{ID: 7},
			Slot:   &nodes.Node{ID: 71, Name: "LANE-1-S2"},
			LaneID: 70,
		},
	}}
}

// TestScanner_BuriedSource_PlansReshuffleOnReplay: a buried source on replay is
// planned, not re-queued, and the scanner dispatches nothing of the parent's.
//
// Scar: before the scanner planned digs, such an order re-queued with "source bin
// buried; awaiting reshuffle" and nothing unburied its lane.
func TestScanner_BuriedSource_PlansReshuffleOnReplay(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	order := seedQueuedRetrieve(f, 1, "LINE-A")
	d := &recordingDispatcher{}

	s := newScannerWith(t, f, buriedFinder(), d, nil)
	s.RunOnce()

	if len(d.reshuffleCalls) != 1 || d.reshuffleCalls[0] != order.ID {
		t.Fatalf("reshuffle calls = %v, want exactly [%d] — a buried source on replay must plan a compound, "+
			"otherwise nothing in the system will ever unbury the lane", d.reshuffleCalls, order.ID)
	}
	// The compound's first child is dispatched by createCompound; the scanner must
	// not also dispatch the parent directly.
	if len(d.directCalls) != 0 {
		t.Errorf("scanner dispatched the parent directly (%v) — the compound owns the delivery", d.directCalls)
	}
	if len(f.reservedBins) != 0 || len(d.confirmCalls) != 0 {
		t.Errorf("scanner held (%v) or claimed (%+v) a bin for a buried source — the compound's legs claim, not the parent",
			f.reservedBins, d.confirmCalls)
	}
}

// TestScanner_BuriedSource_Congestion_WaitsNotFails: congestion is not a fault,
// so the order stays queued under storage_rearranging and is not failed, for
// both ErrReshuffleWait causes: the lane mid-reshuffle for another order, and no
// free shuffle slot to park blockers in.
//
// Scar: no free shuffle slot once failed a sim order terminally at intake
// ("cannot plan reshuffle: need 1 slot, 0 available"), a crowded lane read as a
// broken one.
func TestScanner_BuriedSource_Congestion_WaitsNotFails(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	order := seedQueuedRetrieve(f, 2, "LINE-B")

	var failed []int64
	failFn := func(orderID int64, _, _ string) { failed = append(failed, orderID) }

	// Both congestion causes arrive as ErrReshuffleWait; the detail says which.
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"lane busy with another reshuffle", fmt.Errorf("%w: lane 70 is locked by another reshuffle", dispatch.ErrReshuffleWait)},
		{"no free shuffle slot", fmt.Errorf("%w: cannot plan reshuffle yet: no free shuffle slot: need 1 shuffle slots but only 0 available", dispatch.ErrReshuffleWait)},
	} {
		failed = nil
		f.queueReasons = nil
		d := &recordingDispatcher{reshuffleErr: tc.err}
		s := newScannerWith(t, f, buriedFinder(), d, failFn)
		s.RunOnce()

		if len(failed) != 0 {
			t.Fatalf("[%s] order %v was FAILED — this is congestion, not a broken lane; "+
				"the order must stay queued and retry (D18-Q4 wait-not-fail)", tc.name, failed)
		}
		if got := f.ordersByID[order.ID]; got.Status != protocol.StatusQueued {
			t.Errorf("[%s] status = %q, want %q (stay queued, retry next tick)", tc.name, got.Status, protocol.StatusQueued)
		}
		// Both causes park under storage_rearranging / reshuffle-congestion. On the
		// second iteration the unchanged-reason short-circuit may skip the write, so
		// the recorded write is read when there is one, else the order's fields.
		var code, cause string
		if len(f.queueReasons) == 1 {
			code, cause = f.queueReasons[0].Code, f.queueReasons[0].Cause
		} else if got := f.ordersByID[order.ID]; got != nil {
			code, cause = got.QueueCode, got.QueueCause
		}
		if code != string(protocol.QueueStorageRearranging) {
			t.Errorf("[%s] queue_code = %q, want storage_rearranging", tc.name, code)
		}
		if cause != "reshuffle-congestion" {
			t.Errorf("[%s] queue_cause = %q, want reshuffle-congestion", tc.name, cause)
		}
	}
}

// A STRUCTURAL reshuffle failure -- real lane geometry, not congestion -- must
// still fail the order through failFn, matching intake's disposition on a
// non-transient planning error. The wait-not-fail rule above must not swallow a
// genuinely unplannable lane into an infinite queue.
func TestScanner_BuriedSource_StructuralFailure_FailsOrder(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	order := seedQueuedRetrieve(f, 3, "LINE-C")

	var failed []int64
	failFn := func(orderID int64, _, _ string) { failed = append(failed, orderID) }

	d := &recordingDispatcher{reshuffleErr: errors.New("target slot has no parent lane")}
	s := newScannerWith(t, f, buriedFinder(), d, failFn)
	s.RunOnce()

	if len(failed) != 1 || failed[0] != order.ID {
		t.Fatalf("failed = %v, want [%d] — a structurally unplannable lane must fail the order, "+
			"not queue it forever", failed, order.ID)
	}
}
