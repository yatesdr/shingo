package engine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// WHAT EACH BUTTON MAKES, FOR EVERY ROLE AND SWAP MODE, ON A LINE WITH A BIN
// AND ON ONE WITHOUT. The answer is the mode's whole swap either way: Core leaves
// out the lift of a bin that is not there as it sends the robots, and brings a
// press's bare back its bin. Each row drives one request end to end against a Core stub
// that answers node-bins and counts every call, and records the orders the line
// then holds, the Core round trips and the orders its demand episode expects.

const (
	censusDeck = "KS-DECK"

	doorMaterial = "material request"
	doorProduce  = "produce request"
	doorEmptyBin = "empty-bin request"

	lineBare     = "bare"
	lineOccupied = "occupied"
	// lineDeckBare is a press whose head holds a bin and whose paired position
	// does not.
	lineDeckBare = "head occupied, paired bare"
)

// requestTrips is the Core round trips one request makes: none.
const requestTrips = 0

// censusResult is what one request left behind.
type censusResult struct {
	legs     int    // swap legs (complex orders)
	toHead   int    // plain orders bound for the line's own position
	toDeck   int    // plain orders bound for the press's paired position
	trips    int    // Core round trips the request made (requestTrips)
	expected int    // the demand episode's expected orders; 0 when none opened
	refused  string // the refusal, "" when the request went through
}

// censusStub answers node-bins for the named nodes, occupied exactly when
// listed, and counts every call made to it.
func censusStub(t *testing.T, calls *atomic.Int32, occupied ...string) *httptest.Server {
	t.Helper()
	occ := map[string]bool{}
	for _, n := range occupied {
		occ[n] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		out := []protocol.NodeBinInfo{}
		if r.URL.Path == "/api/telemetry/node-bins" {
			for _, n := range strings.Split(r.URL.Query().Get("nodes"), ",") {
				if n != "" {
					out = append(out, protocol.NodeBinInfo{NodeName: n, Occupied: occ[n]})
				}
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// seedCensusCell is one line of the given role and mode with the counted parts
// given, and a press's paired position when the mode has one.
func seedCensusCell(t *testing.T, role protocol.ClaimRole, mode protocol.SwapMode, uop int) (*Engine, *store.DB, int64) {
	t.Helper()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.logFn = func(string, ...any) {}
	procID, err := db.CreateProcess("CENSUS-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: procID, CoreNodeName: ksLine, Code: "CN1", Name: ksLine, Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "node")
	styleID, err := db.CreateStyle("CENSUS-STYLE", "", procID)
	testutil.MustNoErr(t, err, "style")
	testutil.MustNoErr(t, db.SetActiveStyle(procID, &styleID), "active style")
	in := processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: ksLine, Role: role, SwapMode: mode, PayloadCode: ksPart,
		UOPCapacity: 40, InboundSource: ksMarket, InboundStaging: ksSpot, OutboundDestination: ksDest,
	}
	switch mode {
	case protocol.SwapModeSingleRobot:
		in.OutboundStaging = "KS-OUT"
	case protocol.SwapModeTwoRobotPressIndex:
		in.PairedCoreNode = censusDeck
	}
	claimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	testutil.MustNoErr(t, err, "claim")
	_, err = db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime")
	testutil.MustNoErr(t, db.SetProcessNodeRuntime(nodeID, &claimID, uop), "runtime claim")
	return eng, db, nodeID
}

// censusCarrier is what a census line holds where occupied: on a press's
// on-deck, the carrier its index carries for the role (a full of the part for
// consume, an empty for produce), and elsewhere a bin with no part.
func censusCarrier(role protocol.ClaimRole, node string, occupied bool) protocol.NodeBinInfo {
	b := protocol.NodeBinInfo{NodeName: node, Occupied: occupied}
	if occupied && role == protocol.ClaimRoleConsume && node == censusDeck {
		b.PayloadCode, b.UOPRemaining, b.UOPCapacity = ksPart, 40, 40
	}
	return b
}

// runCensusRow seeds the line, presses the door and reads what it left.
func runCensusRow(t *testing.T, role protocol.ClaimRole, mode protocol.SwapMode, door, line string, uop int) censusResult {
	t.Helper()
	var occupied []string
	switch line {
	case lineOccupied:
		occupied = []string{ksLine, censusDeck}
	case lineDeckBare:
		occupied = []string{ksLine}
	}
	return runCensusPress(t, role, mode, door, uop, occupied...)
}

// runCensusPress seeds the line with a bin on exactly the positions named
// occupied, presses the door and reads what it left.
func runCensusPress(t *testing.T, role protocol.ClaimRole, mode protocol.SwapMode, door string, uop int, occupied ...string) censusResult {
	t.Helper()
	eng, db, nodeID := seedCensusCell(t, role, mode, uop)
	var calls atomic.Int32
	bridgeCore(t, eng, censusStub(t, &calls, occupied...).URL)
	holdPlaces(t, eng, func(n string) (protocol.NodeBinInfo, bool) {
		return censusCarrier(role, n, slices.Contains(occupied, n)), true
	})

	var err error
	switch door {
	case doorMaterial:
		_, err = eng.RequestNodeMaterial(nodeID, 1)
	case doorProduce:
		_, err = eng.RequestProduceSwap(nodeID, 0)
	case doorEmptyBin:
		_, err = eng.RequestEmptyBin(nodeID, ksPart, nil)
	}
	got := censusResult{trips: int(calls.Load())}
	if err != nil {
		got.refused = err.Error()
	}
	rows, rerr := db.ListActiveOrdersByProcessNode(nodeID)
	testutil.MustNoErr(t, rerr, "the line's rows")
	for _, o := range rows {
		switch {
		case o.OrderType == orders.TypeComplex:
			got.legs++
		case o.DeliveryNode == ksLine:
			got.toHead++
		case o.DeliveryNode == censusDeck:
			got.toDeck++
		default:
			t.Errorf("an order the census does not place: %d %s %s->%s", o.ID, o.OrderType, o.SourceNode, o.DeliveryNode)
		}
	}
	open, oerr := db.ListOpenDemandOrigins()
	testutil.MustNoErr(t, oerr, "episodes")
	for _, o := range open {
		if o.ExpectedOrders != nil {
			got.expected = *o.ExpectedOrders
		}
	}
	return got
}

// TestRequestCensus pins, row by row, what each button makes: the mode's swap
// on a line with a bin and on one without, with nothing counted or not. Both
// roles get the same row; only what the bin carries differs, a full for consume
// and an empty for produce.
func TestRequestCensus(t *testing.T) {
	t.Parallel()
	type census struct {
		role protocol.ClaimRole
		mode protocol.SwapMode
		door string
		line string
		uop  int
		want censusResult
	}
	swapOf := map[protocol.SwapMode]censusResult{
		protocol.SwapModeSingleRobot:        {legs: 1, trips: requestTrips, expected: 1},
		protocol.SwapModeTwoRobot:           {legs: 2, trips: requestTrips, expected: 2},
		protocol.SwapModeSequential:         {legs: 1, trips: requestTrips, expected: 2},
		protocol.SwapModeTwoRobotPressIndex: {legs: 2, trips: requestTrips, expected: 2},
	}
	var rows []census
	for mode, swap := range swapOf {
		lines := []string{lineOccupied, lineBare}
		if mode == protocol.SwapModeTwoRobotPressIndex {
			lines = append(lines, lineDeckBare)
		}
		for _, line := range lines {
			rows = append(rows,
				census{protocol.ClaimRoleConsume, mode, doorMaterial, line, 30, swap},
				census{protocol.ClaimRoleProduce, mode, doorProduce, line, 30, swap},
				// Nothing is bound at the line, so a count of 0 finalizes no bin.
				census{protocol.ClaimRoleProduce, mode, doorProduce, line, 0, swap},
				// The empty-bin request, pressed at a count of 0 as the station offers it.
				census{protocol.ClaimRoleProduce, mode, doorEmptyBin, line, 0, swap})
		}
	}
	for _, r := range rows {
		name := strings.Join([]string{string(r.role), string(r.mode), r.door, r.line}, "/")
		if r.uop == 0 {
			name += "/count 0"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := runCensusRow(t, r.role, r.mode, r.door, r.line, r.uop)
			if got != r.want {
				t.Errorf("got %+v, want %+v", got, r.want)
			}
		})
	}
}

// A consume line whose head Core does not know is sent its swap too: Core answers
// a node it does not have as present and empty.
func TestRequestCensus_ConsumeHeadCoreDoesNotKnowReadsOccupied(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := seedCensusCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, 30)
	var calls atomic.Int32
	bridgeCore(t, eng, censusStub(t, &calls).URL) // every node reads empty
	holdPlaces(t, eng, occupiedAt())
	eng.SetCoreNodes([]protocol.NodeInfo{{Name: ksMarket}, {Name: ksSpot}, {Name: ksDest}}, false)

	_, err := eng.RequestNodeMaterial(nodeID, 1)
	testutil.MustNoErr(t, err, "material request")
	rows, err := db.ListActiveOrdersByProcessNode(nodeID)
	testutil.MustNoErr(t, err, "rows")
	for _, o := range rows {
		if o.OrderType != orders.TypeComplex {
			t.Errorf("a %s %s->%s to a head Core does not know, want the swap", o.OrderType, o.SourceNode, o.DeliveryNode)
		}
	}
}
