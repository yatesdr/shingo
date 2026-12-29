//go:build docker

package service

import (
	"testing"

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

// TestRecordCount_WritesTheCountInItsGenerationAndAnnouncesIt: an operator
// counts N at Core: RecordCount writes N absolutely, does not bump
// delta_epoch, and enqueues one UOPAdjustment in its transaction. What Core
// tells the station is www TestAdminCount_BroadcastsCoresNumberFenced.
func TestRecordCount_WritesTheCountInItsGenerationAndAnnouncesIt(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupStandardData(t, db)
	manifest := announcingService(db)
	bins := NewBinService(db, manifest)

	// A storage node is not sent an announcement, so the bin stands at a seat
	// pinStation claims.
	seat := ownedSeat(t, db, "SEAT-P0F", pinStation)
	bin := createTestBin(t, db, seat.ID, "BIN-P0F", "PART-A", 100)
	epoch := binEpoch(t, db, bin.ID)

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
	// The count announces itself, in its transaction
	// (record_count_fence_test.go covers the fence it carries).
	if adj := outboxAdjustments(t, db, bin.ID); len(adj) != 1 {
		t.Errorf("RecordCount enqueued %d UOPAdjustment rows, want 1 from inside its transaction", len(adj))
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
//   - the ledger row is a binding boundary (audit.EpochBumpOps), so a boundary
//     exception row is written with it.
func TestSyncUOPAndClaim_StartsANewGenerationAndAnnouncesIt(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	manifest := announcingService(db)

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

	var boundaries int
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT count(*) FROM bin_uop_exception WHERE bin_id=$1 AND kind='boundary' AND op=$2`,
		bin.ID, audit.OpSyncUOPAndClaim).Scan(&boundaries), "count boundary rows")
	if boundaries != 1 {
		t.Errorf("boundary exception rows for the sync = %d, want 1: an epoch bump that is not "+
			"in EpochBumpOps joins two bindings into one", boundaries)
	}
}
