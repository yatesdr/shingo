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

// TestLatestPullsReturnsNewestPerVehicle pins the read the whole tab hangs
// on: DISTINCT ON picks each vehicle's NEWEST row (the v184 deviceconfig
// pin, applied to v185). A regression here shows stale parameters per robot
// silently — a robot's manual tweak invisible until the next pull is
// indistinguishable from "the robot was never tweaked".
func TestLatestPullsReturnsNewestPerVehicle(t *testing.T) {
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
		// Round 1, indigo-kestrel #2: the newest row is the newest INSERT,
		// not the newest pulled_at — a backward clock step must not serve
		// the stale pull. This row is inserted LAST with an EARLIER stamp.
		testutil.MustNoErr(t, globalparamsstore.SavePull(ctx, db.DB, globalparamsstore.Pull{
			Vehicle: v, PulledAt: old.Add(-time.Hour), RawSHA: "newest-insert",
			Params: []byte(`[{"plugin":"MoveFactory","param":"newest-by-insert"}]`),
		}), "save newest-by-insert "+v)
	}

	rows, err := globalparamsstore.LatestPulls(ctx, db.DB)
	testutil.MustNoErr(t, err, "latest pulls")
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want one per vehicle", len(rows))
	}
	for _, r := range rows {
		if r.RawSHA != "newest-insert" {
			t.Errorf("%s latest RawSHA = %q, want the newest INSERT (its pulled_at is the EARLIEST — id order, not clock order)", r.Vehicle, r.RawSHA)
		}
		if !strings.Contains(string(r.Params), `"newest-by-insert"`) {
			t.Errorf("%s latest params = %s, want the newest insert's rows", r.Vehicle, r.Params)
		}
	}
	if rows[0].Vehicle > rows[1].Vehicle {
		t.Errorf("rows not ordered by vehicle: %s before %s", rows[0].Vehicle, rows[1].Vehicle)
	}
}

// TestSavePullIsAppendOnly pins the design decision: no upsert, no conflict
// target — history is the point (the v184 rule; the future between-pull
// diff reads it). A second save for the same vehicle must ADD a row.
func TestSavePullIsAppendOnly(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		testutil.MustNoErr(t, globalparamsstore.SavePull(ctx, db.DB, globalparamsstore.Pull{
			Vehicle: "AMR-01", PulledAt: time.Now().UTC(), RawSHA: "sha",
			Params: []byte(`[{"plugin":"NetProtocol","param":"RobotName"}]`),
		}), "save")
	}

	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT count(*) FROM robot_globalparams_pulls WHERE vehicle_id = 'AMR-01'`).Scan(&n), "count")
	if n != 2 {
		t.Fatalf("rows for AMR-01 = %d, want 2 (append-only: history is the point)", n)
	}
}
