package engine

import (
	"errors"
	"shingoedge/release"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store"
)

// ---------------------------------------------------------------------------
// A refused RELEASE has shipped none of the departing bin's paperwork. The
// refusal is advisory ("the other robot has not cleared the press yet, click
// again"), so shipping the ingest manifest, clearing active_bin_id and zeroing
// remaining_uop_cached before asking would hand the press's count to a bin
// that has not left while the press still makes parts into it. The gate tests
// call refusePlacingLegWhileSiblingPending directly; these drive the whole act.
// ---------------------------------------------------------------------------

// ingestManifestsQueued counts the ingest-manifest envelopes sitting in the
// outbox — the observable half of "the paperwork shipped".
func ingestManifestsQueued(t *testing.T, db *store.DB) int {
	t.Helper()
	msgs, err := db.ListPendingOutbox(200)
	testutil.MustNoErr(t, err, "ListPendingOutbox")
	n := 0
	for _, m := range msgs {
		if m.MsgType == protocol.TypeOrderIngest {
			n++
		}
	}
	return n
}

func remainingUOP(t *testing.T, db *store.DB, nodeID int64) int {
	t.Helper()
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "get runtime")
	if rt == nil {
		t.Fatal("no runtime row")
	}
	return rt.RemainingUOPCached
}

// TestReleaseStagedOrders_HeldReleaseSplitsAtThePress is the held press. The
// supply leg is staged and the evac has not run, so the release holds: no
// robot moves, and each leg's intent is remembered. The operator's RELEASE is
// still the declaration that the bin is full, so the departing bin's count
// splits at the press (its ingest ships and the slot clears) whether the
// robots go now or later. A refusal, by contrast, leaves no trace
// (TestReleasePathsGateBeforeSideEffects).
func TestReleaseStagedOrders_HeldReleaseSplitsAtThePress(t *testing.T) {
	t.Parallel()
	eng, nodeID, _, _ := seedSwapPairAt(t,
		protocol.SwapModeTwoRobotPressIndex, protocol.StatusQueued, protocol.StatusStaged)
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntime(nodeID, nil, 42), "seed a live count")
	manifestsBefore := ingestManifestsQueued(t, eng.db)
	releasesBefore := len(findOutboxByType(t, eng.db, protocol.TypeOrderRelease))

	err := eng.ReleaseStagedOrders(nodeID, ReleaseDisposition{CalledBy: "operator:test"})
	if _, ok := errors.AsType[*release.HeldError](err); !ok {
		t.Fatalf("want the release held; got %T (%v)", err, err)
	}
	if got := len(findOutboxByType(t, eng.db, protocol.TypeOrderRelease)); got != releasesBefore {
		t.Errorf("a HELD release queued %d release envelope(s), want none", got-releasesBefore)
	}
	if got := ingestManifestsQueued(t, eng.db); got != manifestsBefore+1 {
		t.Errorf("a held press queued %d ingest manifest(s), want 1 — the count splits at the operator's RELEASE",
			got-manifestsBefore)
	}
	if got := remainingUOP(t, eng.db, nodeID); got != 0 {
		t.Errorf("remaining_uop_cached = %d after a held press, want 0 — the later parts belong to the next bin", got)
	}
}

// TestReleaseStagedOrders_AllowedReleaseStillShipsPaperwork is the control. The
// hoist must not turn into "the paperwork never runs": an ordinary release —
// both legs releasable, nothing to collide with — still stamps the manifest and
// starts the window.
func TestReleaseStagedOrders_AllowedReleaseStillShipsPaperwork(t *testing.T) {
	t.Parallel()
	eng, nodeID, _, _ := seedSwapPairAt(t,
		protocol.SwapModeTwoRobotPressIndex, protocol.StatusStaged, protocol.StatusStaged)

	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntime(nodeID, nil, 42), "seed a live count")
	manifestsBefore := ingestManifestsQueued(t, eng.db)

	testutil.MustNoErr(t, eng.ReleaseStagedOrders(nodeID, ReleaseDisposition{CalledBy: "operator:test"}),
		"release a pair with nothing to collide with")

	if got := ingestManifestsQueued(t, eng.db); got <= manifestsBefore {
		t.Error("an allowed produce release queued no ingest manifest — the departing bin's count " +
			"has to reach Core, and moving the gate above the paperwork must not skip it")
	}
	if got := remainingUOP(t, eng.db, nodeID); got != 0 {
		t.Errorf("remaining_uop_cached = %d after an allowed release, want 0 — the count now belongs "+
			"to the departing bin and the hold-and-replay window starts here", got)
	}
}
