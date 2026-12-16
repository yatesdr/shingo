package www

import (
	"bytes"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/internal/testdb"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

var updateBoardClaimOnlyGolden = flag.Bool("update-board-claim-only-golden", false,
	"rewrite testdata/board-claim-only-back/*.json from the board's current answers")

// boardVolatile is each field of the board's answers a clock or a process-wide
// counter writes: the rows' timestamps, and the cell picture's version, which
// reads processes.NodeGeneration, bumped by every test's node write.
var boardVolatile = regexp.MustCompile(`"(created_at|updated_at|cell_version|version)":"[^"]*"`)

// TestBoard_AClaimOnlyBackPosition pins what the operator board gets for a
// line whose back position only its claims name: a press whose screen holds
// the front (SYN-FRONT), and both styles claim it as an index swap paired with
// SYN-BACK, which no person's position names. The board's three reads (/view,
// /cell, /composer) are pinned byte for byte, the volatile fields
// (boardVolatile) aside, each read twice, with Core's bins copy holding a tote
// cart at the back position (holdToteAtBack). The back position adds no tile, no
// card, no SEND BACK line and no move target. Regenerate only for a named
// change:
//
//	go test ./www -run TestBoard_AClaimOnlyBackPosition -update-board-claim-only-golden
func TestBoard_AClaimOnlyBackPosition(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, router, eng := realFlowRouterEngine(t, db)
	processID, err := db.CreateProcess("SYN-PRESS-LINE", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	stationID, err := db.CreateOperatorStation(stations.Input{ProcessID: processID, Code: "SYN-SCREEN",
		Name: "SYN-SCREEN", Enabled: true})
	testutil.MustNoErr(t, err, "screen")
	_, err = eng.StationService().SetNodes(stationID, []string{"SYN-FRONT"})
	testutil.MustNoErr(t, err, "the person's screen")
	fromStyleID, err := db.CreateStyle("SYN-FROM", "", processID)
	testutil.MustNoErr(t, err, "from style")
	toStyleID, err := db.CreateStyle("SYN-TO", "", processID)
	testutil.MustNoErr(t, err, "to style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &fromStyleID), "run the from style")
	for _, c := range []struct {
		style int64
		part  string
	}{{fromStyleID, "SYN-PART-OLD"}, {toStyleID, "SYN-PART-NEW"}} {
		_, err := eng.StyleService().UpsertClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
			StyleID: c.style, CoreNodeName: "SYN-FRONT", PairedCoreNode: "SYN-BACK",
			Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeTwoRobotPressIndex,
			PayloadCode: c.part, UOPCapacity: 30, InboundSource: "SYN-EMPTIES", OutboundDestination: "SYN-MARKET",
		})
		testutil.MustNoErr(t, err, "claim of "+c.part)
	}

	// Core's bins copy holds a cart of empty totes at the back position and none
	// at the front: the shape a SEND BACK line is drawn for, were the back
	// position the press's outside node.
	holdToteAtBack(t, eng)

	dir := filepath.Join("testdata", "board-claim-only-back")
	if *updateBoardClaimOnlyGolden {
		testutil.MustNoErr(t, os.MkdirAll(dir, 0o755), "mkdir "+dir)
	}
	for _, read := range []string{"view", "cell", "composer"} {
		get := func() []byte {
			resp := doRequest(t, router, "GET", "/api/operator-stations/"+itoa(stationID)+"/"+read, nil, nil)
			assertStatus(t, resp, http.StatusOK)
			body, err := io.ReadAll(resp.Body)
			testutil.MustNoErr(t, err, "read /"+read)
			return append(boardVolatile.ReplaceAll(body, []byte(`"$1":"-"`)), '\n')
		}
		got := get()
		if again := get(); !bytes.Equal(got, again) {
			t.Fatalf("/%s answers differently on a second read: the pin cannot hold it", read)
		}
		path := filepath.Join(dir, read+".json")
		if *updateBoardClaimOnlyGolden {
			testutil.MustNoErr(t, os.WriteFile(path, got, 0o644), "write "+path)
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("%s: no golden (%v); regenerate with -update-board-claim-only-golden and read it", path, err)
			continue
		}
		if i := firstByteDiff(want, got); i >= 0 {
			t.Errorf("/%s moved at byte %d; the board shows a line's claim-only back position as it did:\n  golden: %s\n  board:  %s",
				read, i, around(want, i), around(got, i))
		}
	}
}

// holdToteAtBack holds, as the engine's bins copy, every node of its watch list
// bare except SYN-BACK, which holds a cart of empty totes, and returns once the
// copy may be decided from (holdRunningMoveBins' loop, with a tote row).
func holdToteAtBack(t *testing.T, eng *engine.Engine) {
	t.Helper()
	perLayer, onCart := 4, 8
	var why string
	for i := 0; i < 50; i++ {
		watched := eng.StationService().WatchedBinNodes()
		listDigest, err := protocol.BinWatchDigest(watched)
		testutil.MustNoErr(t, err, "watch digest")
		snap := protocol.NodeBinsSnapshot{ListDigest: listDigest, Groups: []protocol.NodeBinsGroup{}}
		for _, n := range watched {
			row := protocol.NodeBinsRow{Node: n, State: protocol.BinsStateEmpty}
			if n == "SYN-BACK" {
				row = protocol.NodeBinsRow{Node: n, State: protocol.BinsStateOccupied, Occupied: true,
					BinLabel: "SYN-TOTE-1", TotesPerLayer: &perLayer, TotesOnCart: &onCart}
			}
			snap.Rows = append(snap.Rows, row)
		}
		if snap.Digest, err = protocol.NodeBinsDigest(snap); err != nil {
			t.Fatalf("digest: %v", err)
		}
		testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(snap), "apply the bins copy")
		eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedBins: snap.Digest},
			Owned: map[string]protocol.OwnedAnswer{protocol.OwnedBinWatch: {Digest: "core-holds-the-list",
				Members: protocol.OwnedSingleton(listDigest, false)}}})
		var ok bool
		if ok, why = eng.BinsActable(); ok {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the bins copy never became actable: %s", why)
}

// firstByteDiff is the first offset at which a and b differ, or -1.
func firstByteDiff(a, b []byte) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return i
		}
	}
	if len(a) != len(b) {
		return min(len(a), len(b))
	}
	return -1
}
