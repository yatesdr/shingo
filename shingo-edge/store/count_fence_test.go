package store

import (
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// TestReleaseCount_WritesTheDeclaredCount: the release's count write puts the
// declared count on the seat, 0 included, and writes nothing else there (no
// released_* record: v73 dropped the columns, which nothing read); a node
// with no runtime row writes nothing.
// The seat holds bin 4401 at epoch 3.
func TestReleaseCount_WritesTheDeclaredCount(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	pid, err := db.CreateProcess("RCC-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: "RCC-1", Name: "RCC-1", Enabled: true})
	testutil.MustNoErr(t, err, "create node")
	_, err = db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")
	bin := int64(4401)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, &bin, 3, 25), "bind bin 4401 at epoch 3")
	read, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read the seat")

	for _, declared := range []int{7, 0} {
		before := seatRowButTheCount(t, db, nodeID)
		n := declared
		written, _, found, err := db.ReleaseCount(0, processes.CarrierOf(read), &n, nil, stationlog.Release{})
		testutil.MustNoErr(t, err, "release count")
		rt, err := db.GetProcessNodeRuntime(nodeID)
		testutil.MustNoErr(t, err, "read runtime")
		if !found || written != declared || rt.RemainingUOPCached != declared {
			t.Errorf("a release of %d: found=%t written=%d seat %d, want true %d %d",
				declared, found, written, rt.RemainingUOPCached, declared, declared)
		}
		if after := seatRowButTheCount(t, db, nodeID); after != before {
			t.Errorf("a release of %d wrote more than the count on the seat:\n before %s\n after  %s", declared, before, after)
		}
	}

	five := 5
	gone := processes.CarrierOf(&processes.RuntimeState{ProcessNodeID: nodeID + 999, ActiveBinID: &bin, ActiveBinEpoch: 3})
	if _, _, found, err := db.ReleaseCount(0, gone, &five, nil, stationlog.Release{}); err != nil || found {
		t.Fatalf("a node with no runtime row: found=%t err=%v, want false nil", found, err)
	}
}

// TestReleaseCountWithCursor_NoCountDeclaresTheSeatsOwn: with no declared
// count the statement writes the seat's count as it stands, read in the one
// instant; a cart drawn below 0 declares what it reads (no floor); and the
// release writes nothing else on the seat.
func TestReleaseCountWithCursor_NoCountDeclaresTheSeatsOwn(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	pid, err := db.CreateProcess("RCS-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: "RCS-1", Name: "RCS-1", Enabled: true})
	testutil.MustNoErr(t, err, "create node")
	_, err = db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")

	for _, c := range []struct {
		seat, want int
	}{{seat: 13, want: 13}, {seat: 0, want: 0}, {seat: -2, want: -2}} {
		before, err := db.GetProcessNodeRuntime(nodeID)
		testutil.MustNoErr(t, err, "read the empty seat")
		seated, err := db.SetProcessNodeCountFromCoreIn(db.DB, processes.CoreCount{Seat: processes.CarrierOf(before),
			Claim: before.ActiveClaimID, Epoch: before.ActiveBinEpoch, Count: c.seat, Onto: processes.OntoRead})
		if err != nil || !seated {
			t.Fatalf("seat %d: Core's count at the empty seat landed=%t err=%v", c.seat, seated, err)
		}
		read, err := db.GetProcessNodeRuntime(nodeID)
		testutil.MustNoErr(t, err, "read the seat")
		row := seatRowButTheCount(t, db, nodeID)
		written, _, found, err := db.ReleaseCount(0, processes.CarrierOf(read), nil, nil, stationlog.Release{})
		testutil.MustNoErr(t, err, "release with the seat's count")
		rt, err := db.GetProcessNodeRuntime(nodeID)
		testutil.MustNoErr(t, err, "read runtime")
		if !found || written != c.want || rt.RemainingUOPCached != c.want {
			t.Errorf("seat %d: found=%t written=%d seat after=%d, want true %d %d",
				c.seat, found, written, rt.RemainingUOPCached, c.want, c.want)
		}
		if after := seatRowButTheCount(t, db, nodeID); after != row {
			t.Errorf("seat %d: the release wrote more than the count on the seat:\n before %s\n after  %s", c.seat, row, after)
		}
	}
}

// TestReleaseCountWithCursor_LandsOnlyOnTheCartRead: the release's write is
// guarded by the cart the press read, including none. A seat still holding it
// as read takes the count; a cart landed since, the read cart gone, or the
// read cart restamped refuses it and writes nothing. Each refusal has its
// control in the first rows.
func TestReleaseCountWithCursor_LandsOnlyOnTheCartRead(t *testing.T) {
	t.Parallel()
	const a, b = int64(4401), int64(4402)
	bind := func(bin, epoch int64, count int) func(t *testing.T, db *DB, nodeID int64) {
		return func(t *testing.T, db *DB, nodeID int64) {
			t.Helper()
			testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, &bin, epoch, count), "bind")
		}
	}
	empty := func(t *testing.T, db *DB, nodeID int64) {
		t.Helper()
		testutil.MustNoErr(t, db.ClearProcessNodeActiveBinAndCount(nodeID), "clear")
	}
	for _, c := range []struct {
		name          string
		seat, between func(t *testing.T, db *DB, nodeID int64)
		lands         bool
		wantBin       int64 // 0: none
		wantCount     int
	}{
		{name: "A read, A stands", seat: bind(a, 3, 25), lands: true, wantBin: a, wantCount: 5},
		{name: "none read, none since", seat: empty, lands: true, wantCount: 5},
		{name: "A read, B landed", seat: bind(a, 3, 25), between: bind(b, 1, 40), wantBin: b, wantCount: 40},
		{name: "A read, A left", seat: bind(a, 3, 25), between: empty},
		{name: "A read, A restamped", seat: bind(a, 3, 25), between: bind(a, 4, 30), wantBin: a, wantCount: 30},
		{name: "none read, B landed", seat: empty, between: bind(b, 1, 40), wantBin: b, wantCount: 40},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			pid, err := db.CreateProcess("RCG-PROC", "", "", "", false)
			testutil.MustNoErr(t, err, "create process")
			nodeID, err := db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: "RCG-1", Name: "RCG-1", Enabled: true})
			testutil.MustNoErr(t, err, "create node")
			_, err = db.EnsureProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "ensure runtime")
			c.seat(t, db, nodeID)
			read, err := db.GetProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "read the seat")
			if c.between != nil {
				c.between(t, db, nodeID)
			}
			five := 5
			_, _, landed, err := db.ReleaseCount(0, processes.CarrierOf(read), &five, nil, stationlog.Release{})
			testutil.MustNoErr(t, err, "the release's count")
			rt, err := db.GetProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "read the seat after")
			var bin int64
			if rt.ActiveBinID != nil {
				bin = *rt.ActiveBinID
			}
			if landed != c.lands || bin != c.wantBin || rt.RemainingUOPCached != c.wantCount {
				t.Errorf("landed=%t, the seat holds bin %d at %d; want landed=%t, bin %d at %d",
					landed, bin, rt.RemainingUOPCached, c.lands, c.wantBin, c.wantCount)
			}
		})
	}
}

// seatRowButTheCount is every column of the seat's runtime row but its count
// and updated_at, as one string: what a release's count write must leave.
func seatRowButTheCount(t *testing.T, db *DB, nodeID int64) string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM pragma_table_info('process_node_runtime_states')
		WHERE name NOT IN ('remaining_uop_cached', 'updated_at') ORDER BY cid`)
	testutil.MustNoErr(t, err, "the seat's columns")
	var cols []string
	for rows.Next() {
		var c string
		testutil.MustNoErr(t, rows.Scan(&c), "a column")
		cols = append(cols, c+"=' || quote("+c+") || '")
	}
	testutil.MustNoErr(t, rows.Err(), "the seat's columns")
	testutil.MustNoErr(t, rows.Close(), "the seat's columns")
	var row string
	testutil.MustNoErr(t, db.QueryRow(`SELECT '`+strings.Join(cols, " ")+`' FROM process_node_runtime_states
		WHERE process_node_id = ?`, nodeID).Scan(&row), "the seat's row")
	return row
}
