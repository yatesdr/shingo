package engine

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/orders"
)

// The line-pull guard was moved onto the trunk because a third door bypassed
// it. Core's own release precondition had the same shape and was never moved:
// the changeover doors checked it and the per-order door — /orders/{id}/release,
// straight into ReleaseOrderWithLineside — did not.
//
// Without the check, Manager.ReleaseOrderWithDisposition forces the row to
// in_transit anyway, so Edge records a release Core never accepted and the two
// disagree about an order nobody is moving. The operator gets a success they
// do not have.
func TestReleaseOrderWithLineside_RefusesWhatCoreWillNotTake(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, claimID := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "REL-PRE", PayloadCode: "PART-RP", UOPCapacity: 100, InitialUOP: 50,
	})
	bin := int64(8100)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bin, 50), "seed runtime")
	orderID, err := db.CreateOrder("uuid-rel-pre", orders.TypeRetrieve,
		&nodeID, false, 1, "REL-PRE-NODE", "", "", protocol.Height{}, false, "PART-RP", "", "")
	testutil.MustNoErr(t, err, "create order")
	// Left at its created status — not staged, not in_transit.
	eng := testEngine(t, db)

	err = eng.ReleaseOrderWithLineside(orderID, ReleaseDisposition{Mode: DispositionCaptureLineside})
	if err == nil {
		t.Fatal("releasing a non-releasable order reported success. Core refuses anything that " +
			"is not staged or in_transit, so this would leave Edge recording a release that " +
			"never happened.")
	}
	if !strings.Contains(err.Error(), "Core will not release") {
		t.Errorf("refusal does not say what refused it: %v", err)
	}
}

// "Not releasable" tells an operator nothing they can act on. When Core has
// mirrored a queue reason onto the order, the refusal names it.
func TestReleaseOrderWithLineside_RefusalNamesCoresBlocker(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, claimID := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "REL-WHY", PayloadCode: "PART-RW", UOPCapacity: 100, InitialUOP: 50,
	})
	bin := int64(8101)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bin, 50), "seed runtime")
	orderID, err := db.CreateOrder("uuid-rel-why", orders.TypeRetrieve,
		&nodeID, false, 1, "REL-WHY-NODE", "", "", protocol.Height{}, false, "PART-RW", "", "")
	testutil.MustNoErr(t, err, "create order")
	testutil.MustNoErr(t, db.SetOrderQueueReason("uuid-rel-why", "no empty slot at SMN_029", "no_slot"), "mirror queue reason")
	eng := testEngine(t, db)

	err = eng.ReleaseOrderWithLineside(orderID, ReleaseDisposition{Mode: DispositionCaptureLineside})
	if err == nil {
		t.Fatal("expected a refusal")
	}
	for _, want := range []string{"no empty slot at SMN_029", "no_slot"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal does not carry %q — the operator needs to know what to go fix, not "+
				"that a predicate returned false.\nGot: %v", want, err)
		}
	}
}

// A staged order still releases. The check is a precondition, not a new door.
func TestReleaseOrderWithLineside_StagedStillReleases(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, claimID := seedConsumeNode(t, db, consumeNodeConfig{
		Prefix: "REL-OK", PayloadCode: "PART-RO", UOPCapacity: 100, InitialUOP: 50,
	})
	bin := int64(8102)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &bin, 50), "seed runtime")
	orderID, err := db.CreateOrder("uuid-rel-ok", orders.TypeRetrieve,
		&nodeID, false, 1, "REL-OK-NODE", "", "", protocol.Height{}, false, "PART-RO", "", "")
	testutil.MustNoErr(t, err, "create order")
	testutil.MustNoErr(t, db.UpdateOrderStatus(orderID, "staged"), "stage order")
	eng := testEngine(t, db)

	testutil.MustNoErr(t, eng.ReleaseOrderWithLineside(orderID, ReleaseDisposition{Mode: DispositionCaptureLineside}), "a staged order must still release")
}
