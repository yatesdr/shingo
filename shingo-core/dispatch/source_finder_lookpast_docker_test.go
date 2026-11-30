//go:build docker

package dispatch

import (
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/dispatch/binresolver"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/reservations"
)

// source_finder_lookpast_docker_test.go — the finder looks past a candidate the
// destination cannot use instead of stopping on it. A drain window can only use a
// full carrier; applied as a veto after the group scan picked its one favourite,
// the scan re-picks the same favourite every pass and never looks at the next.
// FIFO is untouched for a caller with no constraint, asserted as its own case: a
// fix that de-prioritised age for everybody would be worse than the bug. The
// fixture is synthetic and depends on no plant spec.

// agedBinAt places a carrier of a given fullness at a slot, with an explicit age
// so the FIFO comparison is decided by the fixture rather than by insert order.
func agedBinAt(t *testing.T, db *store.DB, payload string, nodeID int64, label string,
	uop int, age time.Duration) *bins.Bin {
	t.Helper()
	b := testdb.CreateBinAtNode(t, db, payload, nodeID, label)
	if _, err := db.Exec(`UPDATE bins SET uop_remaining=$1, loaded_at=now() - $2::interval WHERE id=$3`,
		uop, age.String(), b.ID); err != nil {
		t.Fatalf("age bin %s: %v", label, err)
	}
	reloaded, err := db.GetBin(b.ID)
	if err != nil {
		t.Fatalf("reload bin %s: %v", label, err)
	}
	return reloaded
}

// TestGroupRetrieve_LooksPastACandidateTheCallerCannotUse pins the look-past, and
// FIFO for a caller with no constraint.
//
// Scar: a drain window waited on a partial at one lane's mouth for a whole run
// (x1,715 "waiting for a full") while three full carriers stood unheld at three
// other mouths; no empty was ever made, the empty pool went to zero, and the line
// it fed, then the one behind it, stopped.
func TestGroupRetrieve_LooksPastACandidateTheCallerCannotUse(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	wall, park, w, p, bp := clearLaneFixture(t, db, "LOOKPAST")
	if _, err := db.Exec(`UPDATE payloads SET uop_capacity=30 WHERE code=$1`, bp.Code); err != nil {
		t.Fatalf("give the payload a capacity: %v", err)
	}
	group, err := db.GetNode(*wall.ParentID)
	testutil.MustNoErr(t, err, "reload the group")

	// THE OLDEST CARRIER IS A PARTIAL, at the wall lane's mouth. This is bin 19.
	partial := agedBinAt(t, db, bp.Code, w[0].ID, "BIN-LOOKPAST-PARTIAL", 3, 90*time.Minute)
	// A FULL one, younger, at the sibling lane's mouth — nothing in front of it.
	full := agedBinAt(t, db, bp.Code, p[0].ID, "BIN-LOOKPAST-FULL", 30, 10*time.Minute)
	_ = park

	r := &binresolver.DefaultResolver{DB: db}

	// (1) NO FILTER — FIFO is exactly as it was, and the oldest wins even though
	// it is nearly empty. This is what demand must keep getting.
	unfiltered, err := r.Resolve(group, binresolver.ResolveModeRetrieve, bp.Code, binresolver.NoBinType,
		reservations.DigAsker{}, nil)
	testutil.MustNoErr(t, err, "unfiltered resolve")
	if unfiltered == nil || unfiltered.Bin == nil || unfiltered.Bin.ID != partial.ID {
		t.Fatalf("unfiltered resolve = %v, want the OLDEST bin %d — a caller with no constraint "+
			"must still get FIFO, and rotation is why", unfiltered, partial.ID)
	}

	// (2) WITH THE DRAIN WINDOW'S FILTER — the partial is not a candidate, so the
	// scan keeps looking and finds the full one in the sibling lane.
	filtered, err := r.Resolve(group, binresolver.ResolveModeRetrieve, bp.Code, binresolver.NoBinType,
		reservations.DigAsker{}, func(b *bins.Bin) bool { return b.UOPRemaining >= 30 })
	testutil.MustNoErr(t, err, "filtered resolve")
	if filtered == nil || filtered.Bin == nil {
		t.Fatalf("filtered resolve found nothing, but a full carrier is standing at %s with nothing "+
			"in front of it. Stopping on the partial is the 1,715-refusal deadlock", p[0].Name)
	}
	if filtered.Bin.ID != full.ID {
		t.Errorf("filtered resolve = bin %d (uop %d), want the FULL bin %d — a bin the caller cannot "+
			"use must lose the comparison, not win it and be thrown away afterwards",
			filtered.Bin.ID, filtered.Bin.UOPRemaining, full.ID)
	}
}
