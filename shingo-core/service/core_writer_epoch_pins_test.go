//go:build docker

package service

import (
	"errors"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/audit"
)

// Characterisation pins for the two Core-side writers that set uop_remaining
// to an absolute number, RecordCount and syncUOPAndClaimTx. Each pin names
// the change that inverts it.

const pinStation = "stn-test"

func binEpoch(t *testing.T, db *store.DB, binID int64) int64 {
	t.Helper()
	var e int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT delta_epoch FROM bins WHERE id=$1`, binID).Scan(&e),
		"read delta_epoch")
	return e
}

func binRemaining(t *testing.T, db *store.DB, binID int64) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT uop_remaining FROM bins WHERE id=$1`, binID).Scan(&n),
		"read uop_remaining")
	return n
}

func consumeDelta(binID, epoch, seq int64, delta int) *protocol.BinUOPDelta {
	now := time.Now().UTC()
	return &protocol.BinUOPDelta{
		BinID:       binID,
		PayloadCode: "PART-A",
		Delta:       delta,
		Reason:      protocol.ReasonConsumeTick,
		SequenceID:  seq,
		Epoch:       epoch,
		WindowStart: now.Add(-5 * time.Second),
		WindowEnd:   now,
	}
}

// TestRecordCount_SameEpochDeltaAfterTheCountAppliesOnTop pins the Core half
// of the in-flight-delta race (the Edge half is shingo-edge engine
// TestP0f_EdgeRebasesOnCoresCursor; what Core tells the station between is
// www TestAdminCount_BroadcastsCoresNumberFenced). The Edge has a -5 delta in
// flight when an operator counts N at Core: RecordCount writes N absolutely
// and does not bump delta_epoch, so the delta is not stale and applies on top,
// and Core ends at N-5, right, since the -5 happened after the count was read.
// RecordCount enqueues one UOPAdjustment in its transaction, carrying the
// applied_net and last_seq Core held when it wrote N, which moves the Edge to
// Core's number.
func TestRecordCount_SameEpochDeltaAfterTheCountAppliesOnTop(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	bins := NewBinService(db, manifest)
	deltas := NewInventoryDeltaService(db, manifest, EpochAnnounce{Topic: announceTopic, CoreStation: "core.test"})

	// A storage node is not sent an announcement, so the bin stands at a seat
	// pinStation claims.
	seat := ownedSeat(t, db, "SEAT-P0F", pinStation)
	bin := createTestBin(t, db, seat.ID, "BIN-P0F", "PART-A", 100)
	epoch := binEpoch(t, db, bin.ID)

	// The Edge's first window lands normally: 100 -> 90.
	testutil.MustNoErr(t, deltas.ApplyBinUOPDelta(pinStation, consumeDelta(bin.ID, epoch, 1, -10)), "apply seq 1")

	// The operator counts 50 at Core while seq 2 (-5) is still in flight.
	fresh, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "read bin")
	if _, err := bins.RecordCount(fresh, 50, "operator-under-test"); err != nil {
		t.Fatalf("RecordCount: %v", err)
	}
	if got := binRemaining(t, db, bin.ID); got != 50 {
		t.Fatalf("after RecordCount uop_remaining = %d, want 50 (an absolute write)", got)
	}
	if got := binEpoch(t, db, bin.ID); got != epoch {
		t.Fatalf("RecordCount moved delta_epoch %d -> %d; the pin is that it does not bump", epoch, got)
	}
	// The count announces itself, in its transaction. These deltas carry no
	// net, so the cursor is unanchored and the fence is nil
	// (record_count_fence_test.go covers the fenced case).
	if adj := outboxAdjustments(t, db, bin.ID); len(adj) != 1 {
		t.Errorf("RecordCount enqueued %d UOPAdjustment rows, want 1 from inside its transaction", len(adj))
	}

	// The in-flight delta arrives after the count, same epoch.
	testutil.MustNoErr(t, deltas.ApplyBinUOPDelta(pinStation, consumeDelta(bin.ID, epoch, 2, -5)), "apply seq 2")
	if got := binRemaining(t, db, bin.ID); got != 45 {
		t.Errorf("after the in-flight delta uop_remaining = %d, want 45 (N-5): the delta is "+
			"same-epoch, so it applies on top of the count", got)
	}
}

// TestSyncUOPAndClaim_StartsANewGenerationAndAnnouncesIt pins that the
// partial-consumption claim (the hand's ConfirmClaimTx with RemainingUOP > 0 ->
// claimUnderReservationTx -> syncUOPAndClaimTx), which writes uop_remaining
// absolutely, ends the generation and announces the new one in its
// transaction:
//   - delta_epoch moves by one;
//   - one UOPAdjustment carrying the synced count, the new epoch and the node is
//     enqueued, with a lifecycle actor so an Edge with an empty slot does not
//     bind to it;
//   - a delta stamped with the old epoch is stale-dropped and the count stays at
//     the synced number;
//   - the ledger row is a binding boundary (audit.EpochBumpOps), so a boundary
//     exception row is written with it.
func TestSyncUOPAndClaim_StartsANewGenerationAndAnnouncesIt(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	deltas := NewInventoryDeltaService(db, manifest, EpochAnnounce{Topic: announceTopic, CoreStation: "core.test"})

	// A storage node is not sent an announcement, so the bin stands at a seat
	// pinStation claims.
	seat := ownedSeat(t, db, "SEAT-SYNC", pinStation)
	bin := createTestBin(t, db, seat.ID, "BIN-SYNC", "PART-A", 100)
	order := createAskingTestOrder(t, db, sd.LineNode.ID)
	epoch := binEpoch(t, db, bin.ID)

	remaining := 37
	testutil.MustNoErr(t, manifest.ClaimForDispatch(bin.ID, order.ID, &remaining), "ClaimForDispatch(37)")

	if got := binRemaining(t, db, bin.ID); got != 37 {
		t.Fatalf("after the sync uop_remaining = %d, want 37 (an absolute write)", got)
	}
	if got := binEpoch(t, db, bin.ID); got != epoch+1 {
		t.Errorf("syncUOPAndClaimTx left delta_epoch at %d, want %d: the sync is a lifecycle "+
			"transition and must start a new generation", got, epoch+1)
	}
	adj := outboxAdjustments(t, db, bin.ID)
	if len(adj) != 1 {
		t.Fatalf("outbox holds %d announcements for the sync, want 1: a bump nobody hears about "+
			"leaves the station stamping deltas with a retired epoch", len(adj))
	}
	if adj[0].Epoch != epoch+1 || adj[0].NewRemaining != 37 || adj[0].CoreNodeName != seat.Name {
		t.Errorf("announcement = {epoch %d, remaining %d, node %q}, want {epoch %d, remaining 37, node %q}",
			adj[0].Epoch, adj[0].NewRemaining, adj[0].CoreNodeName, epoch+1, seat.Name)
	}
	if !protocol.IsLifecycleActor(adj[0].Actor) {
		t.Errorf("announcement actor = %q, want a lifecycle actor: a dispatch claim is nobody "+
			"declaring a count, so an empty slot must not bind to it", adj[0].Actor)
	}

	// A late delta from the station, stamped with the epoch it held before.
	err := deltas.ApplyBinUOPDelta(pinStation, consumeDelta(bin.ID, epoch, 1, -2))
	if !errors.Is(err, ErrInventoryDeltaSkipped) {
		t.Errorf("old-epoch delta after the sync: err = %v, want ErrInventoryDeltaSkipped (stale-dropped)", err)
	}
	if got := binRemaining(t, db, bin.ID); got != 37 {
		t.Errorf("after the old-epoch delta uop_remaining = %d, want 37: a delta from the "+
			"retired generation must not land on the synced count", got)
	}

	var boundaries int
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT count(*) FROM bin_uop_exception WHERE bin_id=$1 AND kind='boundary' AND op=$2`,
		bin.ID, audit.OpSyncUOPAndClaim).Scan(&boundaries), "count boundary rows")
	if boundaries != 1 {
		t.Errorf("boundary exception rows for the sync = %d, want 1: an epoch bump that is not "+
			"in EpochBumpOps joins two bindings into one", boundaries)
	}
}
