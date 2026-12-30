package engine

import (
	"encoding/json"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/corecopy"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// THE REQUEST PATH, FOR A KEEP-STAGED LINE. A REQUEST asks only for the line,
// and always for the whole swap: its new bin from the market, the fetch naming
// the spot. Core takes the spare standing there, waits for one on its way, or
// fetches, as it sends the robots. The request orders nothing for the spot (the
// keeper refills it). (At SPR ALN_011 a refill each request created outlived the
// request's cancel and took the carrier the cancel freed.) These drive
// RequestNodeMaterial / RequestProduceSwap end to end against a Core stub and
// read what lands in the order table.

const (
	ksLine   = "KS-LINE"
	ksSpot   = "KS-SPOT"
	ksMarket = "KS-MARKET"
	ksDest   = "KS-DEST"
	ksPart   = "PART-KS"
	ksPair   = "KS-PAIR" // a press's back position
)

// namedSpotBins is rows with the bin on each of spots named, as Core names
// every bin it holds (protocol.NodeBinsRow.BinID): an id read off what stands
// there, so another bin reads as another id. A row's own id is kept; a test of
// a bin Core does not name holds its row itself (holdActableBins).
func namedSpotBins(rows map[string]protocol.NodeBinInfo, spots ...string) map[string]protocol.NodeBinInfo {
	out := make(map[string]protocol.NodeBinInfo, len(rows))
	for n, b := range rows {
		if b.Occupied && b.BinID == 0 && slices.Contains(spots, n) {
			h := fnv.New32a()
			_, _ = h.Write([]byte(n + "|" + b.PayloadCode + "|" + b.BinTypeCode))
			b.BinID = 1000 + int64(h.Sum32()%100000)
		}
		out[n] = b
	}
	return out
}

// ksNodeBinsStub answers node-bins from a table; a name not in it is answered
// as an empty node Core has, which is what Core does for one it has.
func ksNodeBinsStub(t *testing.T, rows map[string]protocol.NodeBinInfo) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := []protocol.NodeBinInfo{}
		if r.URL.Path == "/api/telemetry/node-bins" {
			for _, n := range strings.Split(r.URL.Query().Get("nodes"), ",") {
				if n == "" {
					continue
				}
				row, ok := rows[n]
				if !ok {
					row = protocol.NodeBinInfo{}
				}
				row.NodeName = n
				out = append(out, row)
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// keepStagedCell seeds a keep-staged cell and an engine whose Core answers
// node-bins from rows.
func keepStagedCell(t *testing.T, role protocol.ClaimRole, mode protocol.SwapMode, rows map[string]protocol.NodeBinInfo) (*Engine, *store.DB, int64, *processes.NodeClaim) {
	t.Helper()
	return seedCell(t, role, mode, true, rows)
}

// seedCell is keepStagedCell with the flag chosen.
func seedCell(t *testing.T, role protocol.ClaimRole, mode protocol.SwapMode, keepStaged bool, rows map[string]protocol.NodeBinInfo) (*Engine, *store.DB, int64, *processes.NodeClaim) {
	t.Helper()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.logFn = func(string, ...any) {}

	procID, err := db.CreateProcess("KS-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: procID, CoreNodeName: ksLine, Code: "KS1", Name: ksLine, Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "node")
	styleID, err := db.CreateStyle("KS-STYLE", "", procID)
	testutil.MustNoErr(t, err, "style")
	testutil.MustNoErr(t, db.SetActiveStyle(procID, &styleID), "active style")
	in := processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: ksLine, Role: role, SwapMode: mode, PayloadCode: ksPart,
		UOPCapacity: 40, InboundSource: ksMarket, InboundStaging: ksSpot, OutboundDestination: ksDest,
	}
	if mode == protocol.SwapModeSingleRobot {
		in.OutboundStaging = "KS-OUT"
	}
	// The two modes with no staging hop: the spot is a node of its own, and a
	// press has its back position.
	if mode == protocol.SwapModeSequential || mode == protocol.SwapModeTwoRobotPressIndex {
		in.InboundStaging = ""
	}
	if mode == protocol.SwapModeTwoRobotPressIndex {
		in.PairedCoreNode = ksPair
	}
	claimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	testutil.MustNoErr(t, err, "claim")
	// The flag is written straight to the row: these tests are about the request
	// path, not the config door that admits it.
	if keepStaged {
		_, err = db.DB.Exec(`UPDATE style_node_claims SET keep_staged_node=? WHERE id=?`, ksSpot, claimID)
		testutil.MustNoErr(t, err, "keep_staged_node")
	}
	_, err = db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime")
	testutil.MustNoErr(t, db.SetProcessNodeRuntime(nodeID, &claimID, 30), "runtime claim")

	bridgeCore(t, eng, ksNodeBinsStub(t, rows).URL)
	coreKeepsSpots(eng)
	// The same answer in the bins table, for the sites that read it, with an
	// empty row for every place the claim names that rows leaves out.
	holdCoreRows(t, eng, namedSpotBins(rows, ksSpot), ksLine, ksSpot, ksMarket, ksDest, "KS-OUT", ksPair)
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "re-read node")
	claim := requestedClaimAtNode(db, node)
	if claim == nil || (claim.KeepStagedNode != "") != keepStaged {
		t.Fatalf("fixture: no claim with keep-staged %v at %s (%+v)", keepStaged, ksLine, claim)
	}
	return eng, db, nodeID, claim
}

// onDeckCarrier is the carrier a press's index carries off its on-deck for the
// role: a full of the part for consume, an empty for produce.
func onDeckCarrier(role protocol.ClaimRole) protocol.NodeBinInfo {
	if role == protocol.ClaimRoleConsume {
		return protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart, UOPRemaining: 40, UOPCapacity: 40}
	}
	return protocol.NodeBinInfo{Occupied: true}
}

// spotSays is one state of the kept spot, as the bins copy and the line's own
// orders have it.
type spotSays struct {
	name string
	bin  protocol.NodeBinInfo
	then func(t *testing.T, eng *Engine, nodeID int64)
}

// TestKeepStagedRequest_SendsTheWholeSwapAndNamesTheSpot: whatever stands on the
// spot, is coming to it or is leaving it, and with a copy that cannot say, a
// kept line's REQUEST sends one and the same swap: its new bin from the market,
// that fetch alone naming the spot. It orders nothing for the spot.
//
// Scar: the request read the spot from the copy and chose. Read bare just after a
// restart, with a refill on its way there, its swap staged on the spot the refill
// was coming to; each held the other and the line starved beside a full spare.
func TestKeepStagedRequest_SendsTheWholeSwapAndNamesTheSpot(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		spare := onDeckCarrier(role)
		spots := []spotSays{
			{"the spare standing", spare, nil},
			{"bare", protocol.NodeBinInfo{}, nil},
			{"another part's bin", protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OTHER"}, nil},
			{"the spare on its way", protocol.NodeBinInfo{}, spareComing},
			{"the spare leaving", spare, func(t *testing.T, eng *Engine, nodeID int64) {
				_, err := eng.orderMgr.CreateMoveOrderForBinServing("", &nodeID, ksSpot, ksMarket, spare.PayloadCode, orders.SeenBin{}, orders.NoDemand())
				testutil.MustNoErr(t, err, "the spare's return")
			}},
			{"not known since a restart", spare, func(_ *testing.T, eng *Engine, _ int64) { forgetBins(eng) }},
		}
		for _, mode := range protocol.ConfigurableSwapModes() {
			t.Run(string(role)+"/"+string(mode), func(t *testing.T) {
				t.Parallel()
				var want []string
				for _, spot := range spots {
					eng, db, nodeID, claim := keepStagedCell(t, role, mode,
						map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksPair: onDeckCarrier(role), ksSpot: spot.bin})
					if spot.then != nil {
						spot.then(t, eng, nodeID)
					}
					before := ordersSent(t, db, nodeID)
					door := doorMaterial
					if role == protocol.ClaimRoleProduce {
						door = doorProduce
					}
					testutil.MustNoErr(t, pressDoor(eng, nodeID, door), spot.name)
					got := ordersSent(t, db, nodeID)[len(before):]
					if want == nil {
						want = got
						assertFetchNamesTheSpot(t, eng, db, nodeID, claim)
					}
					if !slices.Equal(got, want) {
						t.Errorf("%s: sent\n %v\nwant what it sends with the spare standing\n %v", spot.name, got, want)
					}
				}
			})
		}
	}
}

// assertFetchNamesTheSpot says the line's live legs (and, for Sequential, the
// second order its RELEASE makes) fetch once from the market, naming the spot,
// and that no other step names one.
func assertFetchNamesTheSpot(t *testing.T, eng *Engine, db *store.DB, nodeID int64, claim *processes.NodeClaim) {
	t.Helper()
	var steps []protocol.ComplexOrderStep
	for _, id := range liveSwapLegs(t, db, nodeID) {
		leg, err := eng.storedStepsOf(id)
		testutil.MustNoErr(t, err, "steps")
		steps = append(steps, leg...)
	}
	if claim.SwapMode == protocol.SwapModeSequential {
		steps = append(steps, BuildSequentialBackfillSteps(claim)...)
	}
	fetches := 0
	for _, s := range steps {
		fetch := s.Action == protocol.ActionPickup && s.Node == ksMarket
		if fetch {
			fetches++
		}
		if named := s.SpareNode == ksSpot; named != fetch {
			t.Errorf("step %+v names the spot %v, want only the fetch to", s, named)
		}
	}
	if fetches != 1 {
		t.Errorf("%d fetches from the market, want 1: %+v", fetches, steps)
	}
}

// TestKeepStagedRequest_AutoReorderAsksWithTheSpotUnread: the level sweep asks
// for its line on the count alone. With the bins not known (after a restart, or
// Core not answering) and a refill on its way to the spot it sends one swap, and
// the next pass adds nothing.
//
// Scar: the sweep's ask waited for the spot to be read, and a line below its
// level starved while the copy could not answer.
func TestKeepStagedRequest_AutoReorderAsksWithTheSpotUnread(t *testing.T) {
	t.Parallel()
	for name, unread := range map[string]func(*Engine){"after a restart": forgetBins, "Core not answering": coreSilent} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, claim := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
				map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: {}})
			armLevel(t, db, 35)
			spareComing(t, eng, nodeID)
			unread(eng)
			eng.sweepCellLevels()
			eng.sweepCellLevels()
			if n := len(liveSwapLegs(t, db, nodeID)); n != 2 {
				t.Fatalf("%d swap legs after two sweeps, want one swap (2 legs)", n)
			}
			assertFetchNamesTheSpot(t, eng, db, nodeID, claim)
		})
	}
}

// forgetBins is an Edge restart as the bins copy sees it: no copy held and no
// ack since start. readsAgain then brings the read back in Core's order: the
// snapshot, which is not yet actable, then the ack that makes it so.
func forgetBins(eng *Engine) {
	eng.copies = newCoreCopies(eng, "")
	kinds, keeps := kindsNow(eng), eng.link.ChecksLate()
	beforeAnyAck(eng)
	restoreWord(eng, kinds, keeps)
}

// binsNotBack is an Edge restart whose first ack has come and whose bins copy
// has not.
func binsNotBack(eng *Engine) {
	forgetBins(eng)
	ackHeld(eng)
}

// coreSilent is a Core that stopped answering: the last ack is older than
// corecopy.ActableAckWithin on the feeds' clock.
func coreSilent(eng *Engine) {
	eng.feeds.now = func() time.Time { return time.Now().Add(corecopy.ActableAckWithin + time.Second) }
}

// readsAgain is the read arriving: Core's snapshot of cell, with the fixture's
// empty rows, then the ack that makes it actable (holdCoreRows).
func readsAgain(t *testing.T, eng *Engine, cell map[string]protocol.NodeBinInfo) {
	t.Helper()
	holdCoreRows(t, eng, namedSpotBins(cell, ksSpot), ksLine, ksSpot, ksMarket, ksDest, "KS-OUT", ksPair)
}

// armLevel switches the line's auto-reorder on at reorder point level.
func armLevel(t *testing.T, db *store.DB, level int) {
	t.Helper()
	_, err := db.DB.Exec(`UPDATE style_node_claims SET auto_reorder = 1, reorder_point = ? WHERE core_node_name = ?`, level, ksLine)
	testutil.MustNoErr(t, err, "arm the level keeper")
}

// spareComing is the keeper's refill of the spot, on its way.
func spareComing(t *testing.T, eng *Engine, nodeID int64) {
	t.Helper()
	_, err := eng.orderMgr.CreateRetrieveOrder(orders.RetrieveSpec{Process: &nodeID, Quantity: 1,
		Delivery: ksSpot, Source: ksMarket, Payload: ksPart, AutoConfirm: true, Origin: orders.Attached("coming")})
	testutil.MustNoErr(t, err, "a refill on its way")
}

// liveSwapLegs is the line's live swap legs (its complex orders), by id.
func liveSwapLegs(t *testing.T, db *store.DB, nodeID int64) []int64 {
	t.Helper()
	rows, err := db.ListActiveOrdersByProcessNode(nodeID)
	testutil.MustNoErr(t, err, "rows")
	var ids []int64
	for _, o := range rows {
		if o.OrderType == orders.TypeComplex {
			ids = append(ids, o.ID)
		}
	}
	return ids
}
