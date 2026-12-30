//go:build docker

package uop_test

import (
	"database/sql"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store/audit"
	"shingocore/uop"
)

// These pin the exceptions ledger's apply-time half: every exception the count
// from a station's log produces (CountedTx) lands on bin_uop_exception in the
// page's transaction. The log's rows age out (docs/data-model.md) and these do
// not, so a missing writer here is a row missing for good.

// TestExceptionLedger_CrossingAndRecoveryLifecycle drives one bin through a
// crossing, a continuation, and a recovery, and pins what each stage writes:
// the crossing opens a negative_crossing row; the continuation writes NOTHING
// (same excursion); the recovery closes the row and folds the deepest.
func TestExceptionLedger_CrossingAndRecoveryLifecycle(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := uop.NewInventoryDeltaService(db, service.NewBinManifestService(db, service.EpochAnnounce{}))

	bin := createTestBin(t, db, sd.StorageNode.ID, "BIN-EXC-CROSS", "PART-X", 10)
	arm := countedAt(t, db, svc, bin.ID, sd.StorageNode.ID, sd.StorageNode.Name)

	// Crossing: 10 → -4.
	arm.stroke(effectStroke{protocol.ReasonConsumeTick, "PART-X", -14})
	var n, before, after int
	var recoveredNull bool
	var deepestNull *int // deepest_uop stays NULL until the recovery folds it
	testutil.MustNoErr(t, db.QueryRow(`SELECT count(*), min(before_uop), min(after_uop),
	       bool_and(recovered_at IS NULL)
		FROM bin_uop_exception WHERE bin_id=$1 AND kind='negative_crossing'`,
		bin.ID).Scan(&n, &before, &after, &recoveredNull), "read crossing")
	if n != 1 || before != 10 || after != -4 {
		t.Fatalf("crossing row = n=%d before=%d after=%d, want 1 row 10→-4", n, before, after)
	}
	if !recoveredNull {
		t.Error("fresh crossing must be open (recovered_at NULL)")
	}
	testutil.MustNoErr(t, db.QueryRow(`SELECT deepest_uop FROM bin_uop_exception
		WHERE bin_id=$1 AND kind='negative_crossing'`, bin.ID).Scan(&deepestNull), "read deepest")
	if deepestNull != nil {
		t.Errorf("open crossing deepest_uop = %d, want NULL (folded only at recovery)", *deepestNull)
	}

	// Continuation: -4 → -20. Same excursion — no new row, deepest still open.
	arm.stroke(effectStroke{protocol.ReasonConsumeTick, "PART-X", -16})
	testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM bin_uop_exception
		WHERE bin_id=$1 AND kind='negative_crossing'`, bin.ID).Scan(&n), "count after continuation")
	if n != 1 {
		t.Fatalf("continuation rows = %d, want 1 (continuations do not write)", n)
	}

	// Recovery: a produce tick -20 → +5 closes the excursion, deepest folds -20.
	arm.stroke(effectStroke{protocol.ReasonProduceTick, "PART-X", 25})
	var deepest int // at recovery this is folded and non-NULL
	testutil.MustNoErr(t, db.QueryRow(`SELECT count(*), min(deepest_uop), bool_and(recovered_at IS NOT NULL)
		FROM bin_uop_exception WHERE bin_id=$1 AND kind='negative_crossing'`,
		bin.ID).Scan(&n, &deepest, &recoveredNull), "read recovery")
	if n != 1 {
		t.Fatalf("recovery rows = %d, want 1 (still one excursion)", n)
	}
	if deepest != -20 {
		t.Errorf("deepest = %d, want -20 (the continuation folded in at recovery)", deepest)
	}
	if !recoveredNull {
		t.Error("recovered excursion must carry recovered_at")
	}
}

// TestExceptionLedger_DeepestIsTheCrossingsOwnWhereTheExcursionRises: a
// crossing 1 -> -3, a continuation that rises to -1, then a recovery: the
// excursion's deepest is the crossing's own -3, which the window over the
// strokes since the crossing does not hold (the crossing's stroke is stamped
// before it).
func TestExceptionLedger_DeepestIsTheCrossingsOwnWhereTheExcursionRises(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	svc := uop.NewInventoryDeltaService(db, service.NewBinManifestService(db, service.EpochAnnounce{}))

	bin := createTestBin(t, db, sd.StorageNode.ID, "BIN-EXC-RISE", "PART-X", 1)
	arm := countedAt(t, db, svc, bin.ID, sd.StorageNode.ID, sd.StorageNode.Name)
	for _, s := range []effectStroke{{protocol.ReasonConsumeTick, "PART-X", -4}, {protocol.ReasonProduceTick, "PART-X", 2},
		{protocol.ReasonProduceTick, "PART-X", 3}} {
		arm.stroke(s)
	}
	var deepest sql.NullInt64
	testutil.MustNoErr(t, db.QueryRow(`SELECT deepest_uop FROM bin_uop_exception
		WHERE bin_id=$1 AND kind='negative_crossing' AND recovered_at IS NOT NULL`, bin.ID).Scan(&deepest), "read the recovered crossing")
	if !deepest.Valid || deepest.Int64 != -3 {
		t.Errorf("deepest = %v, want -3: the crossing's own count, below the continuation's -1", deepest)
	}
}

// TestExceptionLedger_BoundaryWrittenForEveryBumpOp drives a load cycle
// (set_for_production, then clear_for_reuse) through the manifest service and
// pins that each bump op wrote its boundary row through the AppendBinUOP hook,
// which is what keeps a new bump site (audit.EpochBumpOps) from missing its
// boundary.
func TestExceptionLedger_BoundaryWrittenForEveryBumpOp(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	mSvc := service.NewBinManifestService(db, service.EpochAnnounce{})

	bin := createTestBin(t, db, sd.StorageNode.ID, "BIN-EXC-BOUND", "", 0)

	if _, err := mSvc.SetFromTemplate(bin.ID, sd.Payload.Code, nil, protocol.DeclaredByLifecycle); err != nil {
		t.Fatalf("set for production: %v", err)
	}
	if _, err := mSvc.ClearForReuseResolved(bin.ID, func(*sql.Tx) (*int64, error) { return nil, nil }, protocol.DeclaredByLifecycle, nil, service.Beside{}); err != nil {
		t.Fatalf("clear for reuse: %v", err)
	}

	rows, err := db.Query(`SELECT op, epoch_seq FROM bin_uop_exception
		WHERE bin_id=$1 AND kind='boundary' ORDER BY id`, bin.ID)
	testutil.MustNoErr(t, err, "read boundaries")
	defer rows.Close()
	var got []struct {
		op  string
		seq int64
	}
	for rows.Next() {
		var r struct {
			op  string
			seq int64
		}
		testutil.MustNoErr(t, rows.Scan(&r.op, &r.seq), "scan boundary")
		got = append(got, r)
	}
	if len(got) != 2 {
		t.Fatalf("boundary rows = %d, want 2 (set_for_production + clear_for_reuse): %+v", len(got), got)
	}
	if got[0].op != audit.OpSetForProduction || got[0].seq != 1 {
		t.Errorf("boundary 1 = %s seq %d, want set_for_production seq 1", got[0].op, got[0].seq)
	}
	if got[1].op != audit.OpClearForReuse || got[1].seq != 2 {
		t.Errorf("boundary 2 = %s seq %d, want clear_for_reuse seq 2", got[1].op, got[1].seq)
	}
}
