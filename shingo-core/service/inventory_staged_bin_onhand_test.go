//go:build docker

package service

import (
	"context"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/store/nodes"
)

// TestSystemUOPForPayload_StagedBinCountsTowardOnHand pins that a bin parked
// staged at a consuming line counts in full toward SystemUOPForPayload. That
// is right (a freshly staged bin is inventory, and excluding staged would
// under-count every healthy delivery), and it is a trap: a stale staged bin
// whose parts were consumed but whose uop_remaining never moved keeps the
// total at or above threshold, and the monitor's fire gate
// (engine/threshold_monitor.go) suppresses the reorder while the line runs
// out. The divergence is made visible and correctable elsewhere; the sum
// stands.
func TestSystemUOPForPayload_StagedBinCountsTowardOnHand(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := NewInventoryService(db)

	const payload = "PART-SNF3"

	// A dumping ground node for the bins to sit on (SystemUOPForPayload applies
	// no node filter — location is irrelevant to on-hand, only status is).
	line := &nodes.Node{Name: "ALN_003", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(line), "create line node")

	// The phantom: CARRIER-0024 staged at the line, Core still holds its
	// delivered snapshot of 150 because no delta ever carried its bin id.
	phantom := createTestBin(t, db, line.ID, "CARRIER-0024", payload, 150)
	if _, err := db.Exec(`UPDATE bins SET status='staged' WHERE id=$1`, phantom.ID); err != nil {
		t.Fatalf("stage phantom bin: %v", err)
	}

	// The real remaining on-hand for this payload: one small available bin (14).
	// Total = 150 + 14 = 164, which is what the monitor sees.
	createTestBin(t, db, line.ID, "CARRIER-REAL", payload, 14)

	res, err := svc.SystemUOPForPayload(context.Background(), []string{payload})
	if err != nil {
		t.Fatalf("SystemUOPForPayload: %v", err)
	}
	if len(res.Counts) != 1 {
		t.Fatalf("counts = %d, want 1", len(res.Counts))
	}
	got := res.Counts[0]

	// The staged 150 is fully included: on-hand reads 164 even though the line
	// physically ran down to ~14. A threshold of 160 would never fire.
	if got.BinUOP != 164 {
		t.Errorf("BinUOP = %d, want 164 (staged CARRIER-0024's 150 counts in full alongside the real 14)",
			got.BinUOP)
	}
	if got.TotalUOP != 164 {
		t.Errorf("TotalUOP = %d, want 164 — the staged phantom keeps on-hand >= a 160 threshold, so the empty-to-SM signal stays suppressed while the line starves",
			got.TotalUOP)
	}
}

// A staged carrier that takes counts is bound and consuming, not a phantom:
// Core's `staged` at a seat is the ordinary state of a carrier the Edge has
// bound, its accepted deltas land on bins.uop_remaining, and the total the
// threshold monitor decides off moves with them, the property every fire
// path's decision stands on.
func TestSystemUOPForPayload_StagedCarrierTakesAcceptedDeltas(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := NewInventoryService(db)
	deltas := NewInventoryDeltaService(db, NewBinManifestService(db, EpochAnnounce{}), EpochAnnounce{})

	const payload = "PART-STAGED-CONSUMING"
	line := &nodes.Node{Name: "ALN_P0B", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(line), "create line node")
	carrier := createTestBin(t, db, line.ID, "CARRIER-P0B", payload, 150)
	if _, err := db.Exec(`UPDATE bins SET status='staged' WHERE id=$1`, carrier.ID); err != nil {
		t.Fatalf("stage carrier: %v", err)
	}
	var epoch int64
	testutil.MustNoErr(t, db.QueryRow(`SELECT delta_epoch FROM bins WHERE id=$1`, carrier.ID).Scan(&epoch), "read epoch")

	testutil.MustNoErr(t, deltas.ApplyBinUOPDelta("stn-p0b", &protocol.BinUOPDelta{
		BinID: carrier.ID, PayloadCode: payload, Delta: -10,
		Reason: protocol.ReasonConsumeTick, SequenceID: 1, Epoch: epoch,
	}), "apply consume delta to the staged carrier")

	var remaining int
	testutil.MustNoErr(t, db.QueryRow(`SELECT uop_remaining FROM bins WHERE id=$1`, carrier.ID).Scan(&remaining), "read uop")
	if remaining != 140 {
		t.Errorf("staged carrier uop_remaining = %d after a -10 delta, want 140", remaining)
	}
	res, err := svc.SystemUOPForPayload(context.Background(), []string{payload})
	testutil.MustNoErr(t, err, "SystemUOPForPayload")
	if len(res.Counts) != 1 || res.Counts[0].TotalUOP != 140 {
		t.Errorf("SystemUOPForPayload = %+v, want a total of 140 — the staged carrier counts, at its consumed level", res.Counts)
	}
}
