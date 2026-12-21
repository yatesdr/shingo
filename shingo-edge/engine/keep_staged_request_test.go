package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// THE REQUEST PATH, FOR A KEEP-STAGED CELL. A REQUEST asks only for the line.
// Its swap takes the spare when Core says a right one stands on the spot (one
// more name in the occupancy call the request already makes) and the market's
// carrier when none does, as a line without a spot; it orders nothing for the
// spot (the keeper refills it when it reads it bare). A wrong bin on a spot
// the swap stages on does not refuse the request: the market swap is built,
// and Core holds it until the spot clears. (At SPR ALN_011 a refill each
// request created outlived the request's cancel and took the carrier the
// cancel freed.) These drive RequestNodeMaterial / RequestProduceSwap end to
// end against a Core stub and read what lands in the order table.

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

// spotOrders is what the line's order table holds for the spot: refills bound
// for it, and returns leaving it (a move from the spot to anywhere but the line,
// a take-home whose destination Core chooses; the node-empty downgrade's move
// to the line is not a return).
type spotOrders struct {
	refills, returns int
	returnPayloads   []string
}

func readSpotOrders(t *testing.T, db *store.DB, nodeID int64) spotOrders {
	t.Helper()
	rows, err := db.ListActiveOrdersByProcessNode(nodeID)
	testutil.MustNoErr(t, err, "rows")
	var got spotOrders
	for _, o := range rows {
		switch {
		case o.OrderType == orders.TypeRetrieve && o.DeliveryNode == ksSpot:
			got.refills++
			if o.SourceNode != ksMarket || !o.AutoConfirm {
				t.Errorf("refill %d: source %q autoConfirm %v, want %q and true", o.ID, o.SourceNode, o.AutoConfirm, ksMarket)
			}
		case o.OrderType == orders.TypeMove && o.SourceNode == ksSpot && o.DeliveryNode != ksLine:
			got.returns++
			got.returnPayloads = append(got.returnPayloads, o.PayloadCode)
			if o.DeliveryNode != "" || o.BinID == nil {
				t.Errorf("return %d goes to %q naming bin %v, want a take-home: its bin named, where it goes Core's",
					o.ID, o.DeliveryNode, o.BinID)
			}
		}
	}
	return got
}

// onDeckCarrier is the carrier a press's index carries off its on-deck for the
// role: a full of the part for consume, an empty for produce. chainReadiness
// judges any other carrier there wrong.
func onDeckCarrier(role protocol.ClaimRole) protocol.NodeBinInfo {
	if role == protocol.ClaimRoleConsume {
		return protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart, UOPRemaining: 40, UOPCapacity: 40}
	}
	return protocol.NodeBinInfo{Occupied: true}
}

func TestKeepStagedRequest_AsksOnlyForTheLine(t *testing.T) {
	t.Parallel()
	occupiedLine := protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}
	cases := []struct {
		name     string
		role     protocol.ClaimRole
		mode     protocol.SwapMode
		spot     protocol.NodeBinInfo
		wantFrom string // "spot" or "market"
	}{
		{"consume two_robot, spare right: the swap takes it", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
			protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}, "spot"},
		{"consume two_robot, spot bare: the swap fetches from the market", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
			protocol.NodeBinInfo{}, "market"},
		{"consume two_robot, spare of another part on the staging spot: the market swap, held by Core", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
			protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OTHER"}, "market"},
		{"produce two_robot, empty spare: the swap takes it", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot,
			protocol.NodeBinInfo{Occupied: true}, "spot"},
		{"produce two_robot, spot bare: the swap fetches an empty from the market", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot,
			protocol.NodeBinInfo{}, "market"},
		{"produce two_robot, a full on the staging spot: the market swap, held by Core", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot,
			protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}, "market"},
		// A press has no staging hop: a wrong bin on its spot is in nobody's way.
		{"consume press, spare of another part: the refill leg fetches from the market", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobotPressIndex,
			protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OTHER"}, "market"},
		{"produce press, empty spare: the refill leg takes it", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobotPressIndex,
			protocol.NodeBinInfo{Occupied: true}, "spot"},
		{"produce press, spot bare: the refill leg fetches from the market", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobotPressIndex,
			protocol.NodeBinInfo{}, "market"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, _ := keepStagedCell(t, c.role, c.mode,
				map[string]protocol.NodeBinInfo{ksLine: occupiedLine, ksPair: onDeckCarrier(c.role), ksSpot: c.spot})
			var err error
			if c.role == protocol.ClaimRoleProduce {
				_, err = eng.RequestProduceSwap(nodeID, 0)
			} else {
				_, err = eng.RequestNodeMaterial(nodeID, 1)
			}
			testutil.MustNoErr(t, err, "request")
			if got := swapFetchesFrom(t, eng, db, nodeID); got != c.wantFrom {
				t.Errorf("the swap fetches from %q, want %q", got, c.wantFrom)
			}
			if got := readSpotOrders(t, db, nodeID); got.refills != 0 || got.returns != 0 {
				t.Errorf("the request ordered refills=%d returns=%d for the spot, want none", got.refills, got.returns)
			}
		})
	}
}

// swapFetchesFrom is where the line's swap legs fetch their carrier: "market"
// when a leg picks up at the inbound source, else "spot" when one picks up at
// the spot, "" when neither (a refused request creates no legs).
func swapFetchesFrom(t *testing.T, eng *Engine, db *store.DB, nodeID int64) string {
	t.Helper()
	rows, err := db.ListActiveOrdersByProcessNode(nodeID)
	testutil.MustNoErr(t, err, "rows")
	from := ""
	for _, o := range rows {
		if o.OrderType != orders.TypeComplex {
			continue
		}
		steps, err := eng.storedStepsOf(o.ID)
		testutil.MustNoErr(t, err, "steps")
		for _, s := range steps {
			if s.Action != protocol.ActionPickup {
				continue
			}
			// A market swap that stages on the spot also lifts there (the relay),
			// so a pickup at the market decides it.
			switch s.Node {
			case ksMarket:
				from = "market"
			case ksSpot:
				if from == "" {
					from = "spot"
				}
			}
		}
	}
	return from
}

// A refill already on its way to a spot the market swap would stage on: that
// carrier and the refill could not both be set down there, so the swap takes
// the spare that is coming (its pickup at the spot, which Core holds until the
// refill lands) and nothing new is ordered. A press stages nowhere near its
// spot, so it fetches from the market as usual.
func TestKeepStagedRequest_ASpareOnItsWayIsWaitedFor(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		mode     protocol.SwapMode
		wantFrom string
	}{
		{protocol.SwapModeTwoRobot, "spot"},
		{protocol.SwapModeTwoRobotPressIndex, "market"},
	} {
		t.Run(string(c.mode), func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, c.mode,
				map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksPair: onDeckCarrier(protocol.ClaimRoleConsume), ksSpot: {}})
			_, err := eng.orderMgr.CreateRetrieveOrder(orders.RetrieveSpec{Process: &nodeID, Quantity: 1,
				Delivery: ksSpot, Source: ksMarket, Payload: ksPart, AutoConfirm: true,
				Origin: orders.Attached("coming")})
			testutil.MustNoErr(t, err, "a refill on its way")
			_, err = eng.RequestNodeMaterial(nodeID, 1)
			testutil.MustNoErr(t, err, "request")
			if got := swapFetchesFrom(t, eng, db, nodeID); got != c.wantFrom {
				t.Errorf("the swap fetches from %q, want %q", got, c.wantFrom)
			}
			if got := readSpotOrders(t, db, nodeID); got.refills != 1 || got.returns != 0 {
				t.Errorf("refills=%d returns=%d, want only the one already coming", got.refills, got.returns)
			}
		})
	}
}

// A spare with a live return is leaving: the request does not take it. Its swap
// fetches from the market, staging on the spot the leaving spare still stands
// on, and Core holds it until the return has lifted it.
func TestKeepStagedRequest_ALeavingSpareIsNotTaken(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
		map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: {Occupied: true, PayloadCode: ksPart}})
	_, err := eng.orderMgr.CreateMoveOrderForBin(&nodeID, ksSpot, ksMarket, ksPart, 0, orders.NoDemand())
	testutil.MustNoErr(t, err, "the spare's return")
	_, err = eng.RequestNodeMaterial(nodeID, 1)
	testutil.MustNoErr(t, err, "request")
	if got := swapFetchesFrom(t, eng, db, nodeID); got != "market" {
		t.Errorf("the swap fetches from %q, want the market", got)
	}
}

// Nothing is decided on a spot Core did not answer for.
func TestKeepStagedRequest_UnknownSpotOrdersNothing(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
		map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}})
	bridgeCore(t, eng, headOccupancyStub(t, true).URL) // answers every name
	holdPlaces(t, eng, everyAs(true))
	eng.coreNodesMu.Lock()
	eng.coreNodes = map[string]protocol.NodeInfo{ksLine: {Name: ksLine}}
	eng.coreNodesMu.Unlock()
	_, err := eng.RequestNodeMaterial(nodeID, 1)
	testutil.MustNoErr(t, err, "request")
	if got := readSpotOrders(t, db, nodeID); got.refills != 0 || got.returns != 0 {
		t.Fatalf("a spot Core does not have got orders (refills=%d returns=%d)", got.refills, got.returns)
	}
}

// S4: the line reads empty and the spare stands there right, so the simple
// delivery comes from the spot. The request orders nothing to replace it: the
// keeper does, once the spare is lifted.
func TestKeepStagedRequest_EmptyLineIsFedFromTheSpot(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
		map[string]protocol.NodeBinInfo{ksLine: {}, ksSpot: {Occupied: true, PayloadCode: ksPart}})
	res, err := eng.RequestNodeMaterial(nodeID, 1)
	testutil.MustNoErr(t, err, "request")
	if res.Order == nil || res.Order.SourceNode != ksSpot || res.Order.DeliveryNode != ksLine {
		t.Fatalf("downgrade = %+v, want a move %s -> %s", res.Order, ksSpot, ksLine)
	}
	if got := readSpotOrders(t, db, nodeID); got.refills != 0 {
		t.Errorf("refills = %d, want none from the request", got.refills)
	}
}

// THE SPOT UNREAD. A kept spot the bins table cannot answer for is waited for,
// never read as bare. Read bare, the REQUEST builds the market swap, which
// stages on the spot; with the keeper's refill already on its way there, each
// holds the other and the line starves beside a full spare until a person
// cancels (an Edge restart at the sim did this). The sweep's ask waits and
// re-asks; a person's REQUEST is taken, held, and fires once the spot reads,
// unless ActableAckWithin passes first.

// unreadBy is a way the spot comes to be unread: an Edge restart, or a Core
// that stopped answering.
type unreadBy struct {
	name string
	make func(eng *Engine)
}

var spotUnreadBy = []unreadBy{{"after an Edge restart", forgetBins}, {"Core not answering", coreSilent}}

// forgetBins is an Edge restart as the bins copy sees it: no copy held and no
// ack since start. readsAgain then brings the read back in Core's order: the
// snapshot, which is not yet actable, then the ack that makes it so.
func forgetBins(eng *Engine) {
	eng.nodeBins.Store(nil)
	eng.feeds.mu.Lock()
	delete(eng.feeds.held, protocol.FeedBins)
	eng.feeds.lastAck = time.Time{}
	eng.feeds.mu.Unlock()
}

// coreSilent is a Core that stopped answering: the last ack is older than
// ActableAckWithin on the feeds' clock.
func coreSilent(eng *Engine) {
	eng.feeds.now = func() time.Time { return time.Now().Add(ActableAckWithin + time.Second) }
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

// The deadlock, as an Edge restart made it at the sim: a line below its level,
// the keeper's refill on its way to the spot, and nothing held yet. The
// sweep's ask builds nothing: a market swap would stage on the spot the refill
// is coming to.
func TestKeepStagedUnread_TheSweepBuildsNoSwapOnASpotItCannotRead(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
		map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: {}})
	armLevel(t, db, 35)
	spareComing(t, eng, nodeID)
	forgetBins(eng)
	eng.sweepCellLevels()
	if got := swapFetchesFrom(t, eng, db, nodeID); got != "" {
		t.Fatalf("the sweep built a swap fetching from the %s with the spot unread and a spare on its way to it, want none", got)
	}
}

// AUTO-REORDER WAITS: while the spot is unread each pass orders nothing and
// says so in one log line; the first pass after the read asks once, and from
// the spot, whether the spare stands there or is still coming.
func TestKeepStagedUnread_AutoReorderWaitsForTheRead(t *testing.T) {
	t.Parallel()
	line := protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}
	for _, by := range spotUnreadBy {
		for _, spot := range []struct {
			name string
			read protocol.NodeBinInfo
		}{
			{"the spare standing", protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}},
			{"the spare still coming", protocol.NodeBinInfo{}},
		} {
			t.Run(by.name+", "+spot.name, func(t *testing.T) {
				t.Parallel()
				eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
					map[string]protocol.NodeBinInfo{ksLine: line, ksSpot: {}})
				var mu sync.Mutex
				var logged []string
				eng.logFn = func(f string, a ...any) {
					mu.Lock()
					logged = append(logged, fmt.Sprintf(f, a...))
					mu.Unlock()
				}
				armLevel(t, db, 35)
				spareComing(t, eng, nodeID)
				by.make(eng)
				eng.sweepCellLevels()
				eng.sweepCellLevels()
				if n := len(liveSwapLegs(t, db, nodeID)); n != 0 {
					t.Fatalf("%d swap legs with the spot unread, want none", n)
				}
				mu.Lock()
				waits := 0
				for _, l := range logged {
					if strings.Contains(l, "demand_sweep") && strings.Contains(l, ksSpot) &&
						strings.Contains(l, "nothing is ordered until Core says what stands there") {
						waits++
					}
				}
				mu.Unlock()
				if waits != 2 {
					t.Errorf("%d sweep log lines say the ask waits for %s, want one a pass (2)", waits, ksSpot)
				}
				readsAgain(t, eng, map[string]protocol.NodeBinInfo{ksLine: line, ksSpot: spot.read})
				eng.sweepCellLevels()
				eng.sweepCellLevels()
				if n, from := len(liveSwapLegs(t, db, nodeID)), swapFetchesFrom(t, eng, db, nodeID); n != 2 || from != "spot" {
					t.Fatalf("after the read: %d swap legs fetching from %q, want one swap (2 legs) from the spot", n, from)
				}
			})
		}
	}
}

// A PERSON'S REQUEST while the spot is unread is taken and held: the door
// answers ErrAskPending, which the station shows as "sent — waiting for Core",
// and nothing is ordered. A second press joins it, and the sweep in the window
// adds nothing. The read fires it once, from the spot, and the sweep's ask
// then meets its swap; once that swap has ended, the next wake fires nothing.
// The engine is wired as at a plant, so the snapshot's own wake runs too,
// before the ack makes it actable.
func TestKeepStagedUnread_APersonsRequestIsHeldAndFiresOnce(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		role  protocol.ClaimRole
		level int // breached at the fixture's count of 30
		spare protocol.NodeBinInfo
		by    unreadBy
	}{
		{"consume, " + spotUnreadBy[0].name, protocol.ClaimRoleConsume, 35, protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}, spotUnreadBy[0]},
		{"consume, " + spotUnreadBy[1].name, protocol.ClaimRoleConsume, 35, protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}, spotUnreadBy[1]},
		{"produce, " + spotUnreadBy[0].name, protocol.ClaimRoleProduce, 20, protocol.NodeBinInfo{Occupied: true}, spotUnreadBy[0]},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			cell := map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: c.spare}
			eng, db, nodeID, _ := keepStagedCell(t, c.role, protocol.SwapModeTwoRobot, cell)
			eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
			eng.wireEventHandlers()
			armLevel(t, db, c.level)
			c.by.make(eng)
			press := func() error {
				if c.role == protocol.ClaimRoleProduce {
					_, err := eng.RequestProduceSwap(nodeID, 0)
					return err
				}
				_, err := eng.RequestNodeMaterial(nodeID, 1)
				return err
			}
			for i := 1; i <= 2; i++ {
				if err := press(); !errors.Is(err, ErrAskPending) {
					t.Fatalf("press %d answered %v, want it taken and held (ErrAskPending)", i, err)
				}
			}
			eng.sweepCellLevels()
			if n := len(liveSwapLegs(t, db, nodeID)); n != 0 {
				t.Fatalf("%d swap legs before the read, want none", n)
			}
			readsAgain(t, eng, cell)
			legs := liveSwapLegs(t, db, nodeID)
			if from := swapFetchesFrom(t, eng, db, nodeID); len(legs) != 2 || from != "spot" {
				t.Fatalf("after the read: %d swap legs fetching from %q, want one swap (2 legs) from the spot", len(legs), from)
			}
			eng.sweepNodeLevelNow(nodeID)
			if n := len(liveSwapLegs(t, db, nodeID)); n != 2 {
				t.Fatalf("%d swap legs after the sweep's ask, want the held REQUEST's 2 alone", n)
			}
			_, err := db.DB.Exec(`UPDATE style_node_claims SET auto_reorder = 0 WHERE core_node_name = ?`, ksLine)
			testutil.MustNoErr(t, err, "the level keeper off")
			for _, id := range legs {
				testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(protocol.StatusConfirmed)), "the swap ends")
			}
			ackHeld(eng)
			eng.sweepCellLevels()
			if n := len(liveSwapLegs(t, db, nodeID)); n != 0 {
				t.Fatalf("%d swap legs after the first swap ended, want none: the held REQUEST fired again", n)
			}
		})
	}
}

// The sweep's own ask lands first (the level check a RELEASE runs, which runs
// no keeper pass): the held REQUEST is answered by it and fires nothing, even
// once that swap has ended.
func TestKeepStagedUnread_TheSweepsAskAnswersAHeldRequest(t *testing.T) {
	t.Parallel()
	cell := map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: {Occupied: true, PayloadCode: ksPart}}
	eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, cell)
	armLevel(t, db, 35)
	coreSilent(eng)
	if _, err := eng.RequestNodeMaterial(nodeID, 1); !errors.Is(err, ErrAskPending) {
		t.Fatalf("the press answered %v, want it taken and held (ErrAskPending)", err)
	}
	eng.feeds.now = time.Now // Core answers again; no ack, so no wake
	eng.sweepNodeLevelNow(nodeID)
	legs := liveSwapLegs(t, db, nodeID)
	if len(legs) != 2 {
		t.Fatalf("%d swap legs from the sweep's ask, want 2", len(legs))
	}
	_, err := db.DB.Exec(`UPDATE style_node_claims SET auto_reorder = 0 WHERE core_node_name = ?`, ksLine)
	testutil.MustNoErr(t, err, "the level keeper off")
	for _, id := range legs {
		testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(protocol.StatusConfirmed)), "the swap ends")
	}
	ackHeld(eng)
	eng.sweepCellLevels()
	if n := len(liveSwapLegs(t, db, nodeID)); n != 0 {
		t.Fatalf("%d swap legs after the sweep's swap ended, want none: the held REQUEST fired after the sweep answered it", n)
	}
}

// THE BOUND: a REQUEST still held ActableAckWithin after its first press is
// dropped and never fires, even when the read then arrives; a second press
// inside the bound joins it and does not move it. By then the station's top
// line already says the bins are not current: "Bins not known yet" after a
// restart (no copy held), "Bins as of <time>" with Core silent (the copy past
// FeedAsOfAfter).
func TestKeepStagedUnread_AHeldRequestPastTheBoundNeverFires(t *testing.T) {
	t.Parallel()
	for _, silent := range []bool{false, true} {
		name := "after an Edge restart"
		if silent {
			name = "Core not answering"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cell := map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: {Occupied: true, PayloadCode: ksPart}}
			eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, cell)
			base := time.Now()
			var offset atomic.Int64
			eng.feeds.now = func() time.Time { return base.Add(time.Duration(offset.Load())) }
			if silent {
				offset.Store(int64(ActableAckWithin + time.Second))
			} else {
				forgetBins(eng)
			}
			for _, after := range []time.Duration{0, 40 * time.Second} {
				offset.Add(int64(after))
				if _, err := eng.RequestNodeMaterial(nodeID, 1); !errors.Is(err, ErrAskPending) {
					t.Fatalf("the press %v in answered %v, want it taken and held (ErrAskPending)", after, err)
				}
			}
			offset.Add(int64(ActableAckWithin + time.Second - 40*time.Second))
			st := eng.LocalNodeBins()
			_, old := CurrentAt(st.ReceivedAt, st.ConfirmedAt, eng.feeds.clock())
			if silent && (!st.Held || !old) {
				t.Errorf("at the bound the copy is held %v and old %v, want the station's \"Bins as of\"", st.Held, old)
			}
			if !silent && st.Held {
				t.Errorf("at the bound a copy is held, want the station's \"Bins not known yet\"")
			}
			readsAgain(t, eng, cell)
			eng.sweepCellLevels()
			if n := len(liveSwapLegs(t, db, nodeID)); n != 0 {
				t.Fatalf("%d swap legs: the REQUEST fired after the bound, want it dropped", n)
			}
		})
	}
}
