//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/plantclaims"
)

// TestWindowStation_NeverARemovedStation: a window a station published before
// Remove station took it off is not addressed to it (closing ruling
// 2026-11-22: after the removal Core addresses nothing to the removed uid).
// The removal clears the station's claims mirror (plantclaims.RemoveStation),
// which is what windowStation reads (N7: the landing's claimants); a node
// assignment naming the removed station is left as it is and read by nobody
// here. The plant's one Edge left takes the window's notices, as for a window
// no one station publishes.
func TestWindowStation_NeverARemovedStation(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const live, gone = "stn-ws-live", "stn-ws-gone"
	for _, uid := range []string{live, gone} {
		_, err := db.EnrollEdge(uid, uid)
		testutil.MustNoErr(t, err, "enroll "+uid)
	}
	w := &nodes.Node{Name: "WS-W1", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(w), "window")
	_, err := db.ReplacePlantClaimsFromStation("WS-UNLOADER", gone,
		[]plantclaims.StyleRow{{ProcessID: "WS-UNLOADER", StyleID: "RUN", IsActive: true}}, nil, []string{w.Name}, 0)
	testutil.MustNoErr(t, err, "the station publishes the window")
	testutil.MustNoErr(t, db.AssignNodeToStation(w.ID, gone), "the window's node assignment names it too")
	d := &Dispatcher{db: db}
	if got := d.windowStation(w); got != gone {
		t.Fatalf("setup: the window is addressed to %q, want %q", got, gone)
	}
	_, err = db.Exec(`UPDATE edge_registry SET status = 'stale' WHERE station_uid = $1`, gone)
	testutil.MustNoErr(t, err, "stale")
	_, err = db.RemoveStaleStation(gone, "test")
	testutil.MustNoErr(t, err, "remove the station")
	if got := d.windowStation(w); got != live {
		t.Errorf("after the removal the window is addressed to %q, want the plant's one Edge left, %q", got, live)
	}
}
