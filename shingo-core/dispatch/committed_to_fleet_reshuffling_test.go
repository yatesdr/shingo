package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingocore/store/orders"
)

// TestSwapLegCommittedToFleet_ReshufflingIsNotCommitted pins that a leg in
// `reshuffling` (waiting on a dig, or a demand that is its own dig's parent) reads
// not committed: a holder mid-dig has collected nothing yet. The callers are the
// lane hand-off gates in dig_lock_release.go, where the answer decides what happens
// to a holder's dig row and its corridor. A leg visibly digging looks committed,
// which is why this is pinned. The pair's own version of the question is pinned by
// behaviour: TestPairRule_ASupplyDiggingForItsBinHoldsItsEvac.
//
// MUTATION: move StatusReshuffling into the committed list and this fails.
func TestSwapLegCommittedToFleet_ReshufflingIsNotCommitted(t *testing.T) {
	t.Parallel()

	if swapLegCommittedToFleet(&orders.Order{Status: StatusReshuffling}) {
		t.Error("a leg mid-dig reads as COMMITTED TO THE FLEET. It holds no vendor order, is not en " +
			"route and has collected nothing — and the lane hand-off gates in dig_lock_release.go read " +
			"this answer to decide what happens to its dig row and its corridor.")
	}
}

// TestSwapLegCommittedToFleet_CoversEveryStatusDeliberately is the totality
// half: every status this predicate can be asked about has a stated answer, so
// a new status cannot arrive and silently take `default`.
//
// The predicate is asked about a SIBLING, which can be in any status a swap leg
// reaches. Reading `default: return false` as a decision is the mistake this
// whole entry is about — it is a fallback, and a fallback that happens to be
// right is indistinguishable from one that is not.
//
// Scar: the predicate was once written to test a live claim, and it deadlocked
// the rig the moment a supply staged its replacement and the store unclaimed
// the bin: the sibling read as not committed while it was doing its part. It
// reads dispatch state, so a dropped claim cannot change the answer.
func TestSwapLegCommittedToFleet_CoversEveryStatusDeliberately(t *testing.T) {
	t.Parallel()

	// committed: the fleet has this leg and is acting on it.
	for _, s := range []struct {
		status protocol.Status
		why    string
	}{
		{StatusDispatched, "handed to the fleet"},
		{StatusInTransit, "a robot is carrying it"},
		{StatusStaged, "parked mid-plan, still the fleet's"},
		{StatusDelivered, "done its part"},
		{StatusConfirmed, "done and acknowledged"},
	} {
		if !swapLegCommittedToFleet(&orders.Order{Status: s.status}) {
			t.Errorf("%s reads as NOT committed (%s) — its partner would keep waiting on a leg that "+
				"is already doing the work, which is the deadlock direction", s.status, s.why)
		}
	}

	// not committed: the fleet does not have this leg, or will not act on it.
	for _, s := range []struct {
		status protocol.Status
		why    string
	}{
		{StatusPending, "not yet acquiring"},
		{StatusQueued, "acquiring — the state a leg is held FROM"},
		{StatusSourcing, "history only since C1; a row still saying it is not the fleet's"},
		{StatusReshuffling, "mid-dig; has not begun this swap's own work"},
		{StatusFailed, "will not do its part; a recovery may still come"},
		{StatusCancelled, "will not do its part"},
	} {
		if swapLegCommittedToFleet(&orders.Order{Status: s.status}) {
			t.Errorf("%s reads as COMMITTED (%s) — its partner would release early, and on the "+
				"supply side that is the line clearing with no replacement coming", s.status, s.why)
		}
	}
}
