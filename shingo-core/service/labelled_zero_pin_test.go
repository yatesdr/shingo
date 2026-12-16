//go:build docker

package service

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
)

// TestPin_ReleaseAtOneThenATickLeavesTheCarrierLabelledAtZero pins the Core
// ledger half of the labelled-at-zero loop: the final release states 1, one
// more tick lands, and the carrier arrives back at a loader still labelled,
// reading 0. The pool then refuses it both ways (dispatch/binsource
// TestPin_LabelledCarrierAtZeroIsNeitherStockNorContainer) and the loader
// refuses to load it (shingo-edge TestPin_LoaderRefusesALabelledCarrierAtZero).
// The release at 1, at its row of the station's log, keeps the generation; the
// tick, the stroke at the next row, counted before the lift, lands in it; the
// lift keeps it too (bins.LiftToTransitTx ends no generation).
func TestPin_ReleaseAtOneThenATickLeavesTheCarrierLabelledAtZero(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	binSvc := NewBinService(db, manifest)

	seat := ownedSeat(t, db, "SEAT-LZ", pinStation)
	setApplied(t, db, pinStation, 1, 0)
	bin := createTestBin(t, db, sd.StorageNode.ID, "BIN-LZ", "PART-A", 1)
	_, err := binSvc.MoveByHand(placedBinAt(t, db, bin.ID), seat.ID)
	testutil.MustNoErr(t, err, "the carrier set down at the seat")
	landed := placementsOf(t, db, bin.ID)[0].Seq
	order := createTestOrder(t, db, sd.StorageNode.ID)
	claimBinForTest(t, db, bin.ID, order.ID)
	before := binEpoch(t, db, bin.ID)

	one := 1
	testutil.MustNoErr(t, manifest.SyncOrClearForReleasedFenced(bin.ID, order.ID, &one,
		protocol.DispositionReleasePartial, "sim-operator",
		&ReleaseFence{Station: pinStation, Log: &LogAnchor{Station: pinStation, Era: 1, ID: 1}}),
		"release partial 1")
	if after := binEpoch(t, db, bin.ID); after != before {
		t.Fatalf("release partial moved delta_epoch %d -> %d; a release at its log row declares the count inside the generation", before, after)
	}

	// The release's row, then the tick after it, before the lift.
	logAt(t, db, pinStation, seat, bin.ID, landed, 1, "release", "draw")
	testutil.MustNoErr(t, binSvc.MoveToTransit(bin.ID), "MoveToTransit (the lift)")
	if lifted := binEpoch(t, db, bin.ID); lifted != before {
		t.Errorf("the lift moved delta_epoch %d -> %d; a lift ends no generation", before, lifted)
	}
	if _, err := binSvc.ApplyArrival(bin.ID, sd.StorageNode.ID, false, nil, order.ID); err != nil {
		t.Fatalf("ApplyArrival at the loader: %v", err)
	}

	got, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	if got.UOPRemaining != 0 {
		t.Errorf("uop_remaining = %d, want 0 (the tick before the lift is the carrier's)", got.UOPRemaining)
	}
	if got.PayloadCode != "PART-A" {
		t.Errorf("payload_code = %q, want PART-A: a consume tick does not clear a label", got.PayloadCode)
	}
}
