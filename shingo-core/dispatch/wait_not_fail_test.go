package dispatch

import (
	"errors"
	"testing"

	"shingo/protocol"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// wait_not_fail_test.go — demand never terminates for congestion.

// TestLoaderSourceUnreadable_Waits pins that every error sourceFromDedicatedLoader
// returns, each wrapping a database read, makes the order wait: one failed SELECT
// against the loader pool must not kill the order.
//
// MUTATION: return `SourceResult{Outcome: OutcomeStructural, TermCode:
// "loader_source", Err: lerr}` at the loader tier in source_finder.go: the outcome
// assertion fires (OutcomeStructural, want OutcomeWait).
func TestLoaderSourceUnreadable_Waits(t *testing.T) {
	t.Parallel()

	db := newFakeFinderDB()
	posID := int64(51)
	db.addNode(&nodes.Node{ID: posID, Name: "L1"})
	db.addNode(&nodes.Node{ID: 99, Name: "DEST"})
	db.addDedicatedLoader(1, posID, "X")
	db.addBin(&bins.Bin{ID: 101, PayloadCode: "X", NodeID: &posID, UOPRemaining: 5, UOPCapacity: 10, Status: "available"})

	// The pool membership read fails. The material is right there — this is Core
	// unable to look, not a plant with nothing in it.
	db.loaderHomesErr = errors.New("connection reset by peer")

	finder := NewSourceFinder(db, nil, nil)
	order := &orders.Order{ID: 1, OrderType: OrderTypeRetrieve, SourceNode: "L1", DeliveryNode: "DEST", PayloadCode: "X"}

	res := finder.FindSource(order, IntentFull)
	if res.Outcome != OutcomeWait {
		t.Fatalf("outcome = %v, want OutcomeWait — a failed read of the loader pool is not a fact "+
			"about the plant, and terminal-failing on it drops an order that needed one retry", res.Outcome)
	}
	if res.QueueCause != CauseLoaderSourceUnreadable {
		t.Errorf("queue_cause = %q, want %q — an unreadable pool must stay distinguishable from an "+
			"honestly empty one (finder-pool-empty), because only one of them is something an "+
			"operator can act on", res.QueueCause, CauseLoaderSourceUnreadable)
	}
	// The no-fall-through invariant still holds: a loader source that could not be
	// read must NOT be answered from the plant-wide scan.
	if db.fifoCalls != 0 {
		t.Errorf("FindSourceBinFIFO called %d time(s) after an unreadable loader pool — the scoped "+
			"tier must not fall through to plant-wide FIFO", db.fifoCalls)
	}
}

// TestDispatchDirect_FleetRefusalIsNotTerminal asserts against the static
// transition table: an order a fleet refused can go back to waiting, since
// `failed` has no outgoing edges and a fleet rejection must leave the order alive
// to act on DispatchDirect's error. It builds no order and calls no
// DispatchDirect, so it does not pin DispatchDirect's own disposition, and a
// lifecycle.Fail put back there would not fire it.
func TestDispatchDirect_FleetRefusalIsNotTerminal(t *testing.T) {
	t.Parallel()

	// The state machine is the whole subject, so assert against it directly
	// rather than against a comment: `failed` is terminal and the recovery edge
	// does not exist from there.
	if protocol.IsValidTransition(protocol.StatusFailed, protocol.StatusQueued) {
		t.Fatal("failed → queued is a legal transition now; this test's premise is gone and the " +
			"scanner's rollback would have worked all along — re-derive the finding before deleting it")
	}
	// The recovery edge: a fleet refusal parks a `pending` order `queued` under
	// fleet_unavailable. The order never left the status it rests in (the hand
	// opens an ask and writes no status), so a `queued` one stays where it is.
	if !protocol.IsValidTransition(protocol.StatusPending, protocol.StatusQueued) {
		t.Error("pending → queued must be legal: it is the fleet-refusal park the caller takes after " +
			"DispatchDirect returns an error")
	}
}

// TestPlanningError_TransientCodesAreNotSilentlyTerminal is the standing guard
// on the classification itself: a code that Transient() admits must never also
// be a code a caller can only render terminally. Cheap, and it is the assertion
// the two findings above would each have tripped.
func TestPlanningError_TransientCodesAreNotSilentlyTerminal(t *testing.T) {
	t.Parallel()

	for _, code := range []string{codeClaimFailed, codeLaneLocked, codeNoShuffleSlot, codeBlockerClaimed} {
		pe := &planningError{Code: code, Detail: "x"}
		if !pe.Transient() {
			t.Errorf("code %q dropped out of Transient() — every caller now terminal-fails it", code)
		}
		// A bare planningError, which is the point: with no wrapped error
		// codeBlockerClaimed must still resolve to the claimed cause rather than
		// falling through to the blanket tag.
		if reshuffleWaitCause(pe) == CauseReshuffleCongestion && code != codeClaimFailed {
			t.Errorf("code %q has no specific wait cause, so its park is indistinguishable from the "+
				"other two reshuffle waits on the row", code)
		}
	}
}

var _ = orders.Order{}
