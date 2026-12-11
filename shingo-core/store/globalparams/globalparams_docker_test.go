//go:build docker

package globalparamsstore_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	globalparamsstore "shingocore/store/globalparams"
)

// TestSavePullKeepsLatestOnly pins the owner's 2026-12-11 retention ruling:
// the tab is a verification tool, so the store keeps ONE row per robot —
// the latest pull. Three saves for the same vehicle (the third with an
// EARLIER stamp, so clock order cannot masquerade as replace order) must
// leave one row, and it must carry the newest INSERT's values.
func TestSavePullKeepsLatestOnly(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	ctx := context.Background()

	old := time.Now().Add(-2 * time.Hour).UTC()
	for _, v := range []string{"AMR-01", "AMR-02"} {
		testutil.MustNoErr(t, globalparamsstore.SavePull(ctx, db.DB, globalparamsstore.Pull{
			Vehicle: v, PulledAt: old, RawSHA: "old",
			Params: []byte(`[{"plugin":"MoveFactory","param":"stale"}]`),
		}), "save old "+v)
		testutil.MustNoErr(t, globalparamsstore.SavePull(ctx, db.DB, globalparamsstore.Pull{
			Vehicle: v, PulledAt: old.Add(time.Hour), RawSHA: "new",
			Params: []byte(`[{"plugin":"MoveFactory","param":"fresh"}]`),
		}), "save new "+v)
		// The newest INSERT carries the EARLIEST stamp: replace semantics
		// follow INSERT order, never the wall clock, so a backward clock
		// step cannot resurrect a stale pull (round 1, indigo-kestrel #2,
		// subsumed by one-row-per-robot).
		testutil.MustNoErr(t, globalparamsstore.SavePull(ctx, db.DB, globalparamsstore.Pull{
			Vehicle: v, PulledAt: old.Add(-time.Hour), RawSHA: "newest-insert",
			Params: []byte(`[{"plugin":"MoveFactory","param":"newest-by-insert"}]`),
		}), "save newest-by-insert "+v)
	}

	for _, v := range []string{"AMR-01", "AMR-02"} {
		var n int
		testutil.MustNoErr(t, db.DB.QueryRow(`SELECT count(*) FROM robot_globalparams_pulls WHERE vehicle_id = $1`, v).Scan(&n), "count "+v)
		if n != 1 {
			t.Fatalf("rows for %s = %d, want 1 (latest pull only — no history is kept)", v, n)
		}
	}

	rows, err := globalparamsstore.LatestPulls(ctx, db.DB)
	testutil.MustNoErr(t, err, "latest pulls")
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want one per vehicle", len(rows))
	}
	for _, r := range rows {
		if r.RawSHA != "newest-insert" {
			t.Errorf("%s latest RawSHA = %q, want the newest INSERT (its pulled_at is the EARLIEST)", r.Vehicle, r.RawSHA)
		}
		if !strings.Contains(string(r.Params), `"newest-by-insert"`) {
			t.Errorf("%s latest params = %s, want the newest insert's rows", r.Vehicle, r.Params)
		}
	}
	if rows[0].Vehicle > rows[1].Vehicle {
		t.Errorf("rows not ordered by vehicle: %s before %s", rows[0].Vehicle, rows[1].Vehicle)
	}
}
