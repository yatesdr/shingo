package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// dry_source_queues_test.go — a consume REQUEST into a source Core reports dry
// queues. The pair is created and parks at Core on waiting_for_material until
// stock lands; a second request while it is parked creates nothing (the swap
// is in flight), so a loop of two legs created and cancelled together, again
// and again (as at Springfield), has nothing to re-arm.

func TestDrySource_APairQueuesAndDoesNotReArm(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	nodeID := seedLineSwapClaim(t, db, "DRYQ", protocol.SwapModeTwoRobot)
	eng := testEngine(t, db)
	testutil.MustNoErr(t, db.ReplaceSourcingState([]protocol.SourcingState{{ProcessID: "DRYQ-PROC", StyleID: "DRYQ-STYLE",
		Status: "red", Missing: []string{"PART-C"}, Absent: []string{"PART-C"}}}), "the feed: no bin of the part anywhere")

	res, err := eng.RequestNodeMaterial(nodeID, 1)
	if err != nil {
		t.Fatalf("the REQUEST into a dry source was refused (%v); it queues: the pair parks until stock lands", err)
	}
	if res.OrderA == nil || res.OrderB == nil || len(complexRequestsOnTheWire(t, db)) != 2 {
		t.Fatalf("the REQUEST did not arm the pair (legs on the wire: %d)", len(complexRequestsOnTheWire(t, db)))
	}

	if _, err := eng.RequestNodeMaterial(nodeID, 1); err == nil {
		t.Fatal("a second REQUEST while the pair is parked was accepted; it must meet the swap in flight")
	}
	if n := len(complexRequestsOnTheWire(t, db)); n != 2 {
		t.Errorf("legs on the wire after the second REQUEST = %d, want 2: nothing re-arms a parked pair", n)
	}
}
