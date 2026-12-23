package www

import (
	"bytes"
	"flag"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/engine/releasefake"
	"shingoedge/internal/testdb"
	"shingoedge/messaging"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
	"shingoedge/uop"
)

var updateBoardHealthyGolden = flag.Bool("update-board-healthy-golden", false,
	"rewrite testdata/board-healthy-line/* from the board's current answer and render")

// landedAt is the time a landing recorded the cart's part, the clock's: a
// set one is scrubbed, the zero time is kept.
var landedAt = regexp.MustCompile(`"(lineside_at)":"[1-9][0-9]{3}-[^"]*"`)

// healthyLine is one line of the healthy-line case, a process on one screen:
// its running style claiming two positions in role, each holding a cart of
// part at count.
type healthyLine struct {
	name  string
	role  protocol.ClaimRole
	part  string
	spots []string
	count int
}

var healthyLines = []healthyLine{
	{"consume", protocol.ClaimRoleConsume, "SYN-PART-IN", []string{"SYN-IN-1", "SYN-IN-2"}, 30},
	{"produce", protocol.ClaimRoleProduce, "SYN-PART-OUT", []string{"SYN-OUT-1", "SYN-OUT-2"}, 20},
}

// TestBoard_AHealthyLineDrawsAsItDoes pins a healthy line's board: a consume
// line and a produce line, each on its own screen with its kiosk connected, a
// cart of the running style's part at every position, one stroke each, and
// Core heard (bins, catalog and containment held and acked). Each /view is
// read twice and pinned byte for byte, then drawn twice by the board's own
// modules (operator-board-render.golden.js) and the drawing pinned; without
// node the drawing skips. The CATID monitor's reads are the engine's, out of
// reach here: the right part is the running style's on every cart.
// Regenerate for a named change only, with -update-board-healthy-golden.
func TestBoard_AHealthyLineDrawsAsItDoes(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, router, eng := realFlowRouterEngine(t, db)
	// The count reporter main installs: a landing binds through it.
	eng.SetInventoryDeltaSink(uop.New(db, "test.station", db, db))
	screens := map[string]int64{}
	var catalog []protocol.CatalogPayloadInfo
	var seq int64
	for i, line := range healthyLines {
		processID, err := db.CreateProcess("SYN-"+line.name+"-LINE", "", "", "", false)
		testutil.MustNoErr(t, err, "process")
		stationID, err := db.CreateOperatorStation(stations.Input{ProcessID: processID, Code: "SYN-" + line.name + "-SCREEN",
			Name: "SYN-" + line.name + "-SCREEN", Enabled: true})
		testutil.MustNoErr(t, err, "screen")
		// The screen's kiosk is connected: its stream touches the station
		// online, as the event hub's toucher does (NewRouter).
		testutil.MustNoErr(t, eng.StationService().Touch(stationID, "online"), "the kiosk connects")
		_, err = eng.StationService().SetNodes(stationID, line.spots)
		testutil.MustNoErr(t, err, "the screen's positions")
		styleID, err := db.CreateStyle("SYN-"+line.name+"-STYLE", "", processID)
		testutil.MustNoErr(t, err, "style")
		testutil.MustNoErr(t, db.SetActiveStyle(processID, &styleID), "run the style")
		in, out := "SYN-MARKET", "SYN-EMPTIES"
		if line.role == protocol.ClaimRoleProduce {
			in, out = out, in
		}
		for _, spot := range line.spots {
			_, err := eng.StyleService().UpsertClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
				StyleID: styleID, CoreNodeName: spot, Role: line.role, SwapMode: protocol.SwapModeSingleRobot,
				PayloadCode: line.part, UOPCapacity: 50, InboundSource: in, OutboundDestination: out,
			})
			testutil.MustNoErr(t, err, "claim at "+spot)
		}
		for j, spot := range line.spots {
			seq++
			eng.HandleBinLanded(protocol.BinLanded{BinID: int64(100*(i+1) + j + 1), CoreNodeName: spot,
				Count: line.count, Epoch: 1, PlacedSeq: seq, PayloadCode: line.part, PayloadKnown: true})
		}
		eng.Events.Emit(engine.Event{Type: engine.EventCounterDelta,
			Payload: engine.CounterDeltaEvent{ProcessID: processID, StyleID: styleID, Delta: 1}})
		catalog = append(catalog, protocol.CatalogPayloadInfo{ID: int64(i + 1), Name: line.part, Code: line.part, UOPCapacity: 50})
		screens[line.name] = stationID
	}
	holdHealthyFeeds(t, eng, catalog)

	dir := filepath.Join("testdata", "board-healthy-line")
	if *updateBoardHealthyGolden {
		testutil.MustNoErr(t, os.MkdirAll(dir, 0o755), "mkdir "+dir)
	}
	views := map[string][]byte{}
	for _, line := range healthyLines {
		get := func() []byte {
			resp := doRequest(t, router, "GET", "/api/operator-stations/"+itoa(screens[line.name])+"/view", nil, nil)
			assertStatus(t, resp, http.StatusOK)
			body, err := io.ReadAll(resp.Body)
			testutil.MustNoErr(t, err, "read /view")
			body = boardVolatile.ReplaceAll(body, []byte(`"$1":"-"`))
			return append(landedAt.ReplaceAll(body, []byte(`"$1":"-"`)), '\n')
		}
		view := get()
		if again := get(); !bytes.Equal(view, again) {
			t.Fatalf("%s: /view answers differently on a second read: the pin cannot hold it", line.name)
		}
		holdBoardGolden(t, filepath.Join(dir, line.name+"-view.json"), view, "the board's view of a healthy "+line.name+" line")
		views[line.name] = view
	}
	// The views are checked above whatever the machine; the drawing needs node.
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH; the views were checked, the board's drawing of them was not")
	}
	for _, line := range healthyLines {
		drawn := drawBoard(t, nodePath, views[line.name])
		if again := drawBoard(t, nodePath, views[line.name]); !bytes.Equal(drawn, again) {
			t.Fatalf("%s: the board draws one view two ways: the pin cannot hold it", line.name)
		}
		holdBoardGolden(t, filepath.Join(dir, line.name+"-drawn.txt"), drawn, "the board's drawing of a healthy "+line.name+" line")
	}
}

// TestBoard_AReleaseReadsReleasedUntilItsRobotLeaves: from the RELEASE tap until
// the robots leave, the line's tile says Released, over the order rows the tap
// leaves: both legs still staged at Core's version, and nothing heard from Core.
// When the release is lost on its way out, that is all the board has until the
// station sends it again. Once one robot has left and the other still stands,
// it is Released still; once both have left, the tile says what comes.
func TestBoard_AReleaseReadsReleasedUntilItsRobotLeaves(t *testing.T) {
	t.Parallel()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH; the board's drawing is what this reads")
	}
	db := testdb.Open(t)
	_, router, eng := realFlowRouterEngine(t, db)
	// Core's points of the act, which the release asks before it goes.
	eng.SetReleasePointSource(releasefake.DB{DB: db})
	processID, err := db.CreateProcess("SYN-RELEASE-LINE", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	stationID, err := db.CreateOperatorStation(stations.Input{ProcessID: processID, Code: "SYN-RELEASE-SCREEN",
		Name: "SYN-RELEASE-SCREEN", Enabled: true})
	testutil.MustNoErr(t, err, "screen")
	_, err = eng.StationService().SetNodes(stationID, []string{"SYN-REL-1"})
	testutil.MustNoErr(t, err, "the screen's position")
	styleID, err := db.CreateStyle("SYN-RELEASE-STYLE", "", processID)
	testutil.MustNoErr(t, err, "style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &styleID), "run the style")
	_, err = eng.StyleService().UpsertClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "SYN-REL-1", Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot,
		PayloadCode: "SYN-PART-IN", UOPCapacity: 50, InboundSource: "SYN-MARKET", InboundStaging: "SYN-STAGE-IN",
		OutboundStaging: "SYN-STAGE-OUT", OutboundDestination: "SYN-EMPTIES",
	})
	testutil.MustNoErr(t, err, "claim")
	nodes, err := db.ListProcessNodesByStation(stationID)
	if err != nil || len(nodes) != 1 {
		t.Fatalf("the screen's position: %v (%d)", err, len(nodes))
	}
	node := nodes[0].ID

	post := func(url string, body any) {
		t.Helper()
		assertStatus(t, doRequest(t, router, "POST", url, body, nil), http.StatusOK)
	}
	tile := func(when, status string, release bool) {
		t.Helper()
		resp := doRequest(t, router, "GET", "/api/operator-stations/"+itoa(stationID)+"/view", nil, nil)
		assertStatus(t, resp, http.StatusOK)
		view, err := io.ReadAll(resp.Body)
		testutil.MustNoErr(t, err, "read /view")
		drawn := string(drawBoard(t, nodePath, view))
		var said []string
		for _, m := range boardSays.FindAllStringSubmatch(drawn, -1) {
			said = append(said, m[1])
		}
		if len(said) != 1 || said[0] != status {
			t.Errorf("%s: the tile says %q, want %q", when, said, status)
		}
		if got := strings.Contains(drawn, "os-node-btn--act"); got != release {
			t.Errorf("%s: a RELEASE offered on the tile: %v, want %v", when, got, release)
		}
	}

	post("/api/process-nodes/"+itoa(node)+"/request", nil)
	legs, err := db.ListActiveOrders()
	if err != nil || len(legs) != 2 {
		t.Fatalf("the swap's two orders: %v (%d)", err, len(legs))
	}
	core := messaging.NewEdgeHandler(eng.OrderManager())
	say := func(leg int, status protocol.Status, version int64) {
		core.HandleOrderUpdate(&protocol.Envelope{}, &protocol.OrderUpdate{OrderUUID: legs[leg].UUID, Status: string(status), Version: version})
	}
	first := 0
	for leg := range legs {
		say(leg, protocol.StatusStaged, 2)
		core.HandleOrderStaged(&protocol.Envelope{}, &protocol.OrderStaged{OrderUUID: legs[leg].UUID, StationWait: &first, WaitKind: protocol.WaitKindStation})
	}
	tile("both robots parked", "Tap to release", true)

	post("/api/process-nodes/"+itoa(node)+"/release-staged", map[string]any{"called_by": "SYN-OPERATOR", "disposition": "capture_lineside"})
	for _, o := range legs {
		if row, err := db.GetOrder(o.ID); err != nil || row.Status != protocol.StatusStaged || row.CoreVersion != 2 || !row.ReleaseSent {
			t.Fatalf("after the tap order %d is %+v (%v), want staged at Core's version 2 with its release sent", o.ID, row, err)
		}
	}
	tile("released, Core not heard", "Released", false)
	say(0, protocol.StatusInTransit, 3)
	tile("one robot gone, the other still here", "Released", false)
	say(1, protocol.StatusInTransit, 3)
	tile("both gone", "Bin on its way", false)
}

// boardSays is each status a drawn tile shows.
var boardSays = regexp.MustCompile(`os-node-say[^\n]*?"([^"\n]*)"\n`)

// holdHealthyFeeds holds Core's three feeds the board reads, as a heard Core
// sends them: the bins copy (a stocked cart of each line's part at each of its
// positions, every other watched node empty), the catalog and an empty
// containment snapshot, then acks all three digests, and returns once the bins
// copy may be decided from (holdToteAtBack's loop, with the lines' carts).
func holdHealthyFeeds(t *testing.T, eng *engine.Engine, catalog []protocol.CatalogPayloadInfo) {
	t.Helper()
	catalogDigest, err := protocol.CatalogDigest(catalog)
	testutil.MustNoErr(t, err, "catalog digest")
	eng.ApplyCatalog(&protocol.CatalogPayloadsResponse{Payloads: catalog, Digest: catalogDigest})
	containment := protocol.ContainmentSnapshot{Flags: []protocol.PayloadContainmentRow{},
		HeldBins: []protocol.HeldBinRow{}, Destinations: []protocol.ContainmentDestination{}}
	containment.Digest, err = protocol.ContainmentDigest(containment)
	testutil.MustNoErr(t, err, "containment digest")
	testutil.MustNoErr(t, eng.ApplyContainmentSnapshot(containment), "apply containment")
	carts := map[string]protocol.NodeBinsRow{}
	for i, line := range healthyLines {
		for j, spot := range line.spots {
			carts[spot] = protocol.NodeBinsRow{Node: spot, State: protocol.BinsStateOccupied, Occupied: true,
				BinID: int64(100*(i+1) + j + 1), BinLabel: spot + "-CART", BinTypeCode: "SYN-TOTE",
				PayloadCode: line.part, Stocked: true, UOPCapacity: 50}
		}
	}
	var why string
	for i := 0; i < 50; i++ {
		watched := eng.StationService().WatchedBinNodes()
		listDigest, err := protocol.BinWatchDigest(watched)
		testutil.MustNoErr(t, err, "watch digest")
		snap := protocol.NodeBinsSnapshot{ListDigest: listDigest, Groups: []protocol.NodeBinsGroup{}}
		for _, n := range watched {
			row, ok := carts[n]
			if !ok {
				row = protocol.NodeBinsRow{Node: n, State: protocol.BinsStateEmpty}
			}
			snap.Rows = append(snap.Rows, row)
		}
		if snap.Digest, err = protocol.NodeBinsDigest(snap); err != nil {
			t.Fatalf("digest: %v", err)
		}
		testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(snap), "apply the bins copy")
		eng.OnCoreAck(&protocol.EdgeHeartbeatAck{
			Feeds: map[string]string{protocol.FeedBins: snap.Digest, protocol.FeedCatalog: catalogDigest,
				protocol.FeedContainment: containment.Digest},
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

// drawBoard is the board's drawing of view (operator-board-render.golden.js).
// The view goes in, and the drawing comes out, through a temp folder, not
// beside the script: static/ is embedded and served.
func drawBoard(t *testing.T, nodePath string, view []byte) []byte {
	t.Helper()
	dir := t.TempDir()
	in, out := filepath.Join(dir, "view.json"), filepath.Join(dir, "drawn.txt")
	testutil.MustNoErr(t, os.WriteFile(in, view, 0o644), "write the view")
	script := filepath.Join("testdata", "static", "operator-station", "operator-board-render.golden.js")
	if msg, err := exec.Command(nodePath, script, in, out).CombinedOutput(); err != nil {
		t.Fatalf("draw the board:\n%s\nerror: %v", msg, err)
	}
	drawn, err := os.ReadFile(out)
	testutil.MustNoErr(t, err, "read the drawing")
	return drawn
}

// holdBoardGolden writes got to path under -update-board-healthy-golden, and
// otherwise fails at the first byte where got and the golden part.
func holdBoardGolden(t *testing.T, path string, got []byte, what string) {
	t.Helper()
	if *updateBoardHealthyGolden {
		testutil.MustNoErr(t, os.WriteFile(path, got, 0o644), "write "+path)
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Errorf("%s: no golden (%v); regenerate with -update-board-healthy-golden and read it", path, err)
		return
	}
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if i := firstByteDiff(want, got); i >= 0 {
		t.Errorf("%s moved at byte %d of %s; a healthy line's board is to stay as it is. If the move is meant, "+
			"regenerate with go test ./www -run TestBoard_AHealthyLineDrawsAsItDoes -update-board-healthy-golden "+
			"and read the diff.\n  golden: %s\n  today:  %s", what, i, path, around(want, i), around(got, i))
	}
}
