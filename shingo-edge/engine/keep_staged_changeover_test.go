package engine

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// KEEP-STAGED SPOTS THROUGH A CHANGEOVER, end to end through StartProcessChangeover
// and CancelProcessChangeover against a Core stub that answers for the spots.
//
// Each spot is decided once across the whole plan (changeoverSpots): a spare
// is kept when the incoming claim keeps that spot and the spare suits it (a
// full one by the part Core reads on it; an empty, for produce, by the claims'
// role and part), and taken home otherwise, where Core chooses (takenHome). The
// changeover orders no refill: the keeper fills the spot behind the leg's lift
// (keptFor). These count what lands in the order table.

type coClaim struct {
	line, spot, source, part string
	role                     protocol.ClaimRole
	mode                     protocol.SwapMode
	keepStaged               bool
	evacuate                 bool // a tool change: the outgoing claim marks its line
}

type coFixture struct {
	eng       *Engine
	db        *store.DB
	processID int64
	toStyleID int64
	nodeIDs   map[string]int64
	// places is every node the claims name, for the bins table (holdRows),
	// and spots the keep-staged ones, whose bins it names (namedSpotBins).
	places, spots []string
}

// seedKeepStagedChangeover builds a process with an active style A and a style
// B, each claim in its list, and a Core stub answering node-bins from rows.
func seedKeepStagedChangeover(t *testing.T, from, to []coClaim, rows map[string]protocol.NodeBinInfo) *coFixture {
	t.Helper()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.logFn = func(string, ...any) {}
	eng.wireEventHandlers()

	procID, err := db.CreateProcess("KSCO-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	fx := &coFixture{eng: eng, db: db, processID: procID, nodeIDs: map[string]int64{}}
	node := func(line string) int64 {
		if id, ok := fx.nodeIDs[line]; ok {
			return id
		}
		id, err := db.CreateProcessNode(processes.NodeInput{
			ProcessID: procID, CoreNodeName: line, Code: line, Name: line, Sequence: len(fx.nodeIDs) + 1, Enabled: true,
		})
		testutil.MustNoErr(t, err, "node "+line)
		fx.nodeIDs[line] = id
		_, err = db.EnsureProcessNodeRuntime(id)
		testutil.MustNoErr(t, err, "runtime "+line)
		return id
	}
	styleA, err := db.CreateStyle("KSCO-A", "", procID)
	testutil.MustNoErr(t, err, "style A")
	styleB, err := db.CreateStyle("KSCO-B", "", procID)
	testutil.MustNoErr(t, err, "style B")
	fx.toStyleID = styleB
	upsert := func(styleID int64, c coClaim) int64 {
		node(c.line)
		in := processes.NodeClaimInput{
			StyleID: styleID, CoreNodeName: c.line, Role: c.role, SwapMode: c.mode, PayloadCode: c.part,
			UOPCapacity: 40, InboundSource: c.source, InboundStaging: c.spot, OutboundDestination: "KSCO-DEST",
			ChangeoverEvacNodes: toolChangeMarks(c.evacuate, c.line),
		}
		if c.mode == protocol.SwapModeSingleRobot {
			in.OutboundStaging = "KSCO-OUT-" + c.line
		}
		// The two modes with no staging hop: the spot is a node of its own,
		// and each needs its partner or back position.
		if c.mode == protocol.SwapModeSequential || c.mode == protocol.SwapModeTwoRobotPressIndex {
			in.InboundStaging, in.PairedCoreNode = "", "KSCO-PAIR-"+c.line
		}
		id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
		testutil.MustNoErr(t, err, "claim "+c.line)
		if c.keepStaged {
			_, err = db.DB.Exec(`UPDATE style_node_claims SET keep_staged_node=? WHERE id=?`, c.spot, id)
			testutil.MustNoErr(t, err, "keep_staged_node")
		}
		return id
	}
	for _, c := range from {
		id := upsert(styleA, c)
		testutil.MustNoErr(t, db.SetProcessNodeRuntime(fx.nodeIDs[c.line], &id, 30), "runtime claim")
	}
	for _, c := range to {
		upsert(styleB, c)
	}
	testutil.MustNoErr(t, db.SetActiveStyle(procID, &styleA), "active style")
	bridgeCore(t, eng, ksNodeBinsStub(t, rows).URL)
	// The same answer in the bins table, for the sites that read it, with an
	// empty row for every place the claims name that rows leaves out.
	for _, c := range append(append([]coClaim(nil), from...), to...) {
		fx.places = append(fx.places, c.line, c.spot, c.source, "KSCO-DEST", "KSCO-OUT-"+c.line, "KSCO-PAIR-"+c.line)
		if c.keepStaged {
			fx.spots = append(fx.spots, c.spot)
		}
	}
	fx.holdRows(t, rows)
	return fx
}

// holdRows holds what Core says now, rows, as the bins table (holdCoreRows),
// with an empty row for every place the fixture's claims name that rows leaves
// out; a name in omit gets no row at all (Core did not answer for it).
func (fx *coFixture) holdRows(t *testing.T, rows map[string]protocol.NodeBinInfo, omit ...string) {
	t.Helper()
	skip := map[string]bool{}
	for _, n := range omit {
		skip[n] = true
	}
	answered := map[string]protocol.NodeBinInfo{}
	for n, b := range rows {
		if !skip[n] {
			answered[n] = b
		}
	}
	var places []string
	for _, p := range fx.places {
		if !skip[p] {
			places = append(places, p)
		}
	}
	holdCoreRows(t, fx.eng, namedSpotBins(answered, fx.spots...), places...)
}

// takenHome reports whether a return off a spot is a take-home: it names its
// bin and no destination, which Core chooses (Core's pin of where:
// TestTakeHome_WhereEachBinOnAKeptSpotGoes).
func takenHome(o domain.Order) bool {
	return o.DeliveryNode == "" && o.BinID != nil
}

// spotTraffic is every plain order to or from a spot: refills by the line they
// are attributed to, returns by where they go and what they carry.
type spotTraffic struct {
	refills map[string]int // line -> count
	returns []domain.Order
}

func readSpotTraffic(t *testing.T, fx *coFixture, spot string) spotTraffic {
	t.Helper()
	got := spotTraffic{refills: map[string]int{}}
	live, err := fx.db.ListActiveOrders()
	testutil.MustNoErr(t, err, "orders")
	lineOf := map[int64]string{}
	for line, id := range fx.nodeIDs {
		lineOf[id] = line
	}
	for _, o := range live {
		if o.ProcessNodeID == nil {
			continue
		}
		switch {
		case o.OrderType == orders.TypeRetrieve && o.DeliveryNode == spot:
			got.refills[lineOf[*o.ProcessNodeID]]++
		case o.OrderType == orders.TypeMove && o.SourceNode == spot && o.DeliveryNode != lineOf[*o.ProcessNodeID]:
			got.returns = append(got.returns, o)
		}
	}
	return got
}

func startKSChangeover(t *testing.T, fx *coFixture) int64 {
	t.Helper()
	co, err := fx.eng.StartProcessChangeover(fx.processID, fx.toStyleID, "test", "keep-staged")
	testutil.MustNoErr(t, err, "start changeover")
	return co.ID
}

// S5: the line keeps its spot and the part changes. The spare standing there
// is the outgoing part: it is taken home carrying its own part, the supply leg fetches from the market, and the start orders
// no refill.
//
// Scar: a changeover's start once ordered the spot's refill itself, behind a
// lift it assumed; at Springfield's ALN_011 the leg lifted the spare the start
// had just judged wrong and sent back, leaving a return with nothing to carry
// and two refills bound for a one-bin spot. The start orders no refill; the
// keeper orders it at the lift.
func TestKeepStagedChangeover_PartChangeSendsTheSpareBack(t *testing.T) {
	t.Parallel()
	for _, mode := range []protocol.SwapMode{protocol.SwapModeTwoRobot, protocol.SwapModeSingleRobot,
		protocol.SwapModeSequential, protocol.SwapModeTwoRobotPressIndex} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleConsume, mode, true, false}},
				[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleConsume, mode, true, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"},
					"SPOT": {Occupied: true, PayloadCode: "PART-OLD"}})
			coID := startKSChangeover(t, fx)
			got := readSpotTraffic(t, fx, "SPOT")
			if len(got.returns) != 1 || !takenHome(got.returns[0]) || got.returns[0].PayloadCode != "PART-OLD" {
				t.Fatalf("returns = %+v, want one take-home carrying PART-OLD", got.returns)
			}
			if got.refills["L1"] != 0 {
				t.Fatalf("refills for L1 = %d, want none: the keeper refills, not the start", got.refills["L1"])
			}
			assertNoTaskLink(t, fx, coID, "L1")
		})
	}
}

// S6: the line changes over and its spare does not — same part, same role, an
// evacuation (the line's own bin goes out and back). The spare stays and the
// changeover's supply lifts it; the refill after it is the keeper's, at the
// lift, so the start orders nothing. A line that does not change over at all
// orders nothing for its spot either.
func TestKeepStagedChangeover_SameSpareStays(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name        string
		evacuate    bool
		wantRefills int
	}{
		{"a tool change on the line: its leg lifts the spare, nothing from the start", true, 0},
		{"unchanged line: nothing", false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, c.evacuate}},
				[]coClaim{{"L1", "SPOT", "SRC", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-A"}, "SPOT": {Occupied: true, PayloadCode: "PART-A"}})
			startKSChangeover(t, fx)
			got := readSpotTraffic(t, fx, "SPOT")
			if len(got.returns) != 0 || got.refills["L1"] != c.wantRefills {
				t.Fatalf("returns=%d refills=%d, want none and %d", len(got.returns), got.refills["L1"], c.wantRefills)
			}
		})
	}
}

// S7: a keep-staged line dropped from the incoming style leaves its spare with
// nobody to keep it, so it goes back and nothing comes; a line added in the
// incoming style keeps a spot the keeper fills, not the start.
func TestKeepStagedChangeover_DroppedAndAddedLines(t *testing.T) {
	t.Parallel()
	fx := seedKeepStagedChangeover(t,
		[]coClaim{{"L1", "SPOT-1", "SRC-1", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
		[]coClaim{{"L2", "SPOT-2", "SRC-2", "PART-B", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
		map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-A"},
			"SPOT-1": {Occupied: true, PayloadCode: "PART-A"}, "SPOT-2": {}})
	startKSChangeover(t, fx)
	dropped := readSpotTraffic(t, fx, "SPOT-1")
	if len(dropped.returns) != 1 || !takenHome(dropped.returns[0]) || len(dropped.refills) != 0 {
		t.Fatalf("dropped line's spot: returns=%+v refills=%v, want one take-home and nothing coming",
			dropped.returns, dropped.refills)
	}
	added := readSpotTraffic(t, fx, "SPOT-2")
	// The added line is supplied straight to the line (planAddAction), and its
	// bare spot is the keeper's to fill.
	if len(added.returns) != 0 || len(added.refills) != 0 {
		t.Fatalf("added line's spot: returns=%d refills=%v, want none from the start", len(added.returns), added.refills)
	}
}

// A CANCEL'S SPOT NO LINE KEEPS ANY MORE. A line the incoming style adds keeps
// a spot the staying style keeps for nobody. Its spare, right for the added
// line at START, is a bin no claim wants once the CANCEL ends: the keeper's
// decision with no claim takes it home for that line, naming the bin, and
// orders nothing in its place, a person's stop at the line leaving it. A bin
// START was taking home, whose take-home the CANCEL's act ends before its
// answer, is decided at the answer (keepUnkeptAtAnswer). The CANCEL still
// ends; the take-home is made as it ends, not waited for.
func TestKeepStagedChangeover_ACancelTakesHomeASpotNoLineKeeps(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		onSpot  string // the part on SPOT-2 at START
		stopped bool
		ends    bool // the act's ends run the cancel's writes ahead of its answer, as in the plant
		want    int
	}{
		{"taken home at the cancel's writes", "PART-B", false, false, 1},
		{"taken home at Core's answer", "PART-B", false, true, 1},
		{"a person stopped keep-staged at the line", "PART-B", true, true, 0},
		{"its take-home from START ended by the act", "PART-X", false, true, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT-1", "SRC-1", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
				[]coClaim{{"L1", "SPOT-1", "SRC-1", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false},
					{"L2", "SPOT-2", "SRC-2", "PART-B", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-A"},
					"SPOT-1": {Occupied: true, PayloadCode: "PART-A"}, "SPOT-2": {Occupied: true, PayloadCode: c.onSpot}})
			if c.ends {
				withCascade(fx)
			}
			coID := startKSChangeover(t, fx)
			started := readSpotTraffic(t, fx, "SPOT-2").returns
			if wantStart := map[bool]int{true: 1}[c.onSpot != "PART-B"]; len(started) != wantStart {
				t.Fatalf("fixture: the start took %d bin(s) home off SPOT-2, want %d", len(started), wantStart)
			}
			if c.stopped {
				holdAt(t, fx.eng, fx.nodeIDs["L2"], domain.KeeperKeepStaged, domain.HoldPerson, time.Now().Add(-time.Minute), "Pat")
			}

			testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")

			if co, err := fx.db.GetProcessChangeoverByID(coID); err != nil || co.State != domain.ChangeoverCancelled {
				t.Fatalf("the changeover reads %+v (%v) after the CANCEL, want cancelled", co, err)
			}
			got := readSpotTraffic(t, fx, "SPOT-2")
			if len(got.returns) != c.want || len(got.refills) != 0 {
				t.Fatalf("SPOT-2 after the CANCEL: returns=%+v refills=%v, want %d and none", got.returns, got.refills, c.want)
			}
			if c.want == 1 && (!takenHome(got.returns[0]) || *got.returns[0].ProcessNodeID != fx.nodeIDs["L2"]) {
				t.Errorf("return = %+v, want a take-home naming its bin, for L2", got.returns[0])
			}
			if len(started) == 1 && c.want == 1 && got.returns[0].ID == started[0].ID {
				t.Errorf("the live take-home is START's own, want the one its act ended replaced")
			}
		})
	}
}

// A CUTOVER RESTARTS ONLY THE POSITIONS IT CHANGED. A changeover is intent to
// change those positions' claims: at its cutover both keepers restart there
// (processes.RestartChangedPositions), a person's hold included. START
// restarts nothing, and a position it leaves as it was keeps its holds.
func TestKeepStagedChangeover_ACutoverRestartsOnlyThePositionsItChanged(t *testing.T) {
	t.Parallel()
	consume, two := protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot
	fx := seedKeepStagedChangeover(t,
		[]coClaim{{"L1", "SPOT-1", "SRC-1", "PART-OLD", consume, two, true, false},
			{"L2", "SPOT-2", "SRC-2", "PART-A", consume, two, true, false}},
		[]coClaim{{"L1", "SPOT-1", "SRC-1", "PART-NEW", consume, two, true, false},
			{"L2", "SPOT-2", "SRC-2", "PART-A", consume, two, true, false}},
		map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"},
			"L2": {Occupied: true, PayloadCode: "PART-A"}, "SPOT-1": {}, "SPOT-2": {Occupied: true, PayloadCode: "PART-A"}})
	for _, line := range []string{"L1", "L2"} {
		for _, k := range []domain.Keeper{domain.KeeperAutoReorder, domain.KeeperKeepStaged} {
			holdAt(t, fx.eng, fx.nodeIDs[line], k, domain.HoldPerson, time.Now().Add(-time.Minute), "Pat")
		}
	}
	held := func(step, line string, want domain.KeeperHold) {
		t.Helper()
		ks, ar := keptSpotHeld(t, fx.db, fx.nodeIDs[line])
		if ks.Held != want || ar.Held != want {
			t.Errorf("%s: %s holds keep-staged %q and auto-reorder %q, want %q", step, line, ks.Held, ar.Held, want)
		}
	}
	coID := startKSChangeover(t, fx)
	held("after START", "L1", domain.HoldPerson)
	held("after START", "L2", domain.HoldPerson)
	cutOver(t, fx, coID)
	held("after the cutover", "L1", domain.HoldNone)
	held("after the cutover", "L2", domain.HoldPerson)
	if _, ar := keptSpotHeld(t, fx.db, fx.nodeIDs["L1"]); ar.RestartedAt.IsZero() {
		t.Error("the cutover's restart of L1's auto-reorder is not stamped; the idle rule's hour starts there")
	}
}

// TWO LINE NODES HAND ONE SPOT BETWEEN THE STYLES OF ONE PROCESS. Decided per
// spot, not per line: with the same part the spare stays for the incoming
// line; with another part it is taken home for the outgoing line, and the
// keeper refills the spot for the incoming line.
func TestKeepStagedChangeover_TwoLinesHandOneSpot(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name        string
		incoming    string
		wantReturns int
		wantRefills int
	}{
		{"same part: the spare stays for the incoming line", "PART-A", 0, 0},
		{"another part: the spare goes back, nothing from the start", "PART-B", 1, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC-1", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
				[]coClaim{{"L2", "SPOT", "SRC-2", c.incoming, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-A"},
					"SPOT": {Occupied: true, PayloadCode: "PART-A"}})
			startKSChangeover(t, fx)
			got := readSpotTraffic(t, fx, "SPOT")
			if len(got.returns) != c.wantReturns || got.refills["L2"] != c.wantRefills || got.refills["L1"] != 0 {
				t.Fatalf("returns=%d refills=%v, want %d returns and %d refills for L2", len(got.returns), got.refills,
					c.wantReturns, c.wantRefills)
			}
			if c.wantReturns == 1 && (!takenHome(got.returns[0]) || *got.returns[0].ProcessNodeID != fx.nodeIDs["L1"]) {
				t.Errorf("return = %+v, want a take-home for the outgoing line L1", got.returns[0])
			}
		})
	}
}

// S8: a changeover cancelled after its return lifted the outgoing spare and the
// keeper's refill of the incoming part landed. The cancel, the keeper's
// decision point for the style that stays, takes the incoming part's spare
// home and orders nothing while that spare stands; the keeper refills the spot
// once it reads bare.
func TestKeepStagedChangeover_CancelPutsTheSpotBack(t *testing.T) {
	t.Parallel()
	for _, mode := range []protocol.SwapMode{protocol.SwapModeTwoRobot, protocol.SwapModeSingleRobot,
		protocol.SwapModeSequential, protocol.SwapModeTwoRobotPressIndex} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			rows := map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"},
				"SPOT": {Occupied: true, PayloadCode: "PART-OLD"}}
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleConsume, mode, true, false}},
				[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleConsume, mode, true, false}},
				rows)
			startKSChangeover(t, fx)
			got := readSpotTraffic(t, fx, "SPOT")
			if len(got.returns) != 1 || len(got.refills) != 0 {
				t.Fatalf("fixture: start made refills=%v returns=%d, want none and 1", got.refills, len(got.returns))
			}
			// The return went, and the keeper's refill of the incoming part landed.
			testutil.MustNoErr(t, fx.db.UpdateOrderStatus(got.returns[0].ID, string(protocol.StatusConfirmed)), "the return went")
			rows["SPOT"] = protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-NEW"}
			bridgeCore(t, fx.eng, ksNodeBinsStub(t, rows).URL)
			fx.holdRows(t, rows)

			testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")

			refills, returns := liveSpot(t, fx, "SPOT")
			if len(returns) != 1 || returns[0].PayloadCode != "PART-NEW" || !takenHome(returns[0]) {
				t.Fatalf("returns = %+v, want the incoming part's spare taken home", returns)
			}
			if len(refills) != 0 {
				t.Fatalf("the cancel ordered %d refill(s) ahead of the leaving spare's lift", len(refills))
			}

			fx.eng.sweepCellLevels()
			if refills, _ = liveSpot(t, fx, "SPOT"); len(refills) != 0 {
				t.Fatalf("refills with the leaving spare still standing = %+v, want none ahead of its lift", refills)
			}
			rows["SPOT"] = protocol.NodeBinInfo{}
			fx.holdRows(t, rows)
			fx.eng.sweepCellLevels()
			refills, _ = liveSpot(t, fx, "SPOT")
			if len(refills) != 1 || refills[0].PayloadCode != "PART-OLD" {
				t.Fatalf("refills once the spot reads bare = %+v, want one of PART-OLD", refills)
			}
		})
	}
}

// A changeover cancelled before anything at the spot moved: the outgoing
// spare still stands there, so the style that stays wants exactly what is on
// the spot. The cancel aborts the start's return and refills and orders
// nothing. Judged by the leaver's config, as the start judges, the reverted
// test reads that spare as the incoming style's and sends it away.
func TestKeepStagedChangeover_CancelKeepsTheSpareThatNeverLeft(t *testing.T) {
	t.Parallel()
	rows := map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"},
		"SPOT": {Occupied: true, PayloadCode: "PART-OLD"}}
	fx := seedKeepStagedChangeover(t,
		[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
		[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
		rows)
	startKSChangeover(t, fx)

	testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")

	if got := readSpotTraffic(t, fx, "SPOT"); len(got.refills) != 0 || len(got.returns) != 0 {
		t.Fatalf("after cancel: refills=%v returns=%d, want none: the outgoing spare never left", got.refills, len(got.returns))
	}
}

// markSpotOrdersFlown puts the first n refills bound for a spot into the
// fleet's hands, as a dispatch reply would.
func markSpotOrdersFlown(t *testing.T, fx *coFixture, spot string, n int) {
	t.Helper()
	live, err := fx.db.ListActiveOrders()
	testutil.MustNoErr(t, err, "orders")
	for _, o := range live {
		if n == 0 {
			return
		}
		if o.OrderType == orders.TypeRetrieve && o.DeliveryNode == spot {
			testutil.MustNoErr(t, fx.db.UpdateOrderStatus(o.ID, string(protocol.StatusInTransit)), "in transit")
			n--
		}
	}
}

// assertNoTaskLink checks that no spot order is linked to the line's changeover
// task: a linked refill would be read as the changeover's own next material.
func assertNoTaskLink(t *testing.T, fx *coFixture, coID int64, line string) {
	t.Helper()
	task, err := fx.db.GetChangeoverNodeTaskByNode(coID, fx.nodeIDs[line])
	testutil.MustNoErr(t, err, "task")
	for _, id := range []*int64{task.NextMaterialOrderID, task.OldMaterialReleaseOrderID} {
		if id == nil {
			continue
		}
		o, err := fx.db.GetOrder(*id)
		testutil.MustNoErr(t, err, "linked order")
		if o.OrderType != orders.TypeComplex {
			t.Errorf("task links a %s order (%d): only the changeover's own legs are linked", o.OrderType, o.ID)
		}
	}
}

// THE SAVE THAT LEAVES A SPOT. Clearing keep_staged, or dropping the claim, on
// the RUNNING style leaves a spare standing on a spot nothing keeps; it is
// taken home where Core chooses, naming its bin, unless a person stopped
// keep-staged at the line. The same save on a style that is not running
// orders nothing: the spare there is the running style's.
func TestKeepStagedSave_LeavingTheSpotSendsTheSpareBack(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		running bool
		act     func(t *testing.T, fx *coFixture, claimID int64, in processes.NodeClaimInput)
		want    int
	}{
		{"clear the name on the running style", true, func(t *testing.T, fx *coFixture, _ int64, in processes.NodeClaimInput) {
			in.KeepStagedNode = domain.Ptr("")
			_, err := fx.eng.StyleService().UpsertClaim(domain.CoreNodeKinds{}, in)
			testutil.MustNoErr(t, err, "clear keep_staged_node")
		}, 1},
		{"drop the claim on the running style", true, func(t *testing.T, fx *coFixture, claimID int64, _ processes.NodeClaimInput) {
			testutil.MustNoErr(t, fx.eng.StyleService().DeleteClaim(claimID), "delete claim")
		}, 1},
		{"clear the name on a style that is not running", false, func(t *testing.T, fx *coFixture, _ int64, in processes.NodeClaimInput) {
			in.KeepStagedNode = domain.Ptr("")
			_, err := fx.eng.StyleService().UpsertClaim(domain.CoreNodeKinds{}, in)
			testutil.MustNoErr(t, err, "clear keep_staged_node")
		}, 0},
		{"drop the claim where a person stopped keep-staged", true, func(t *testing.T, fx *coFixture, claimID int64, _ processes.NodeClaimInput) {
			holdAt(t, fx.eng, fx.nodeIDs["L1"], domain.KeeperKeepStaged, domain.HoldPerson, time.Now().Add(-time.Minute), "Pat")
			testutil.MustNoErr(t, fx.eng.StyleService().DeleteClaim(claimID), "delete claim")
		}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
				[]coClaim{{"L1", "SPOT", "SRC", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-A"}, "SPOT": {Occupied: true, PayloadCode: "PART-A"}})
			styleID := fx.toStyleID // style B: not running
			if c.running {
				p, err := fx.db.GetProcess(fx.processID)
				testutil.MustNoErr(t, err, "process")
				styleID = *p.ActiveStyleID
			}
			claim, err := fx.db.GetStyleNodeClaimByNode(styleID, "L1")
			testutil.MustNoErr(t, err, "claim")
			in := processes.NodeClaimInput{
				StyleID: styleID, CoreNodeName: "L1", Role: claim.Role, SwapMode: claim.SwapMode, PayloadCode: claim.PayloadCode,
				UOPCapacity: claim.UOPCapacity, InboundSource: claim.InboundSource, InboundStaging: claim.InboundStaging,
				OutboundDestination: claim.OutboundDestination,
			}
			c.act(t, fx, claim.ID, in)
			got := readSpotTraffic(t, fx, "SPOT")
			if len(got.returns) != c.want {
				t.Fatalf("returns = %d, want %d", len(got.returns), c.want)
			}
			if c.want == 1 && (!takenHome(got.returns[0]) || got.returns[0].PayloadCode != "PART-A" ||
				got.returns[0].OriginClass != protocol.OriginClassNoDemand) {
				t.Errorf("return = %+v, want a take-home carrying PART-A, no demand", got.returns[0])
			}
			if len(got.refills) != 0 {
				t.Errorf("a save that leaves the spot ordered refills: %v", got.refills)
			}
		})
	}
}

// THE SAVE THAT LEAVES A SPOT, FAIL-CLOSED (site 2 of the reads). The spot is
// read from the bins table: a table that may not be decided from, and a spot
// Core does not know, leave the spare where it stands — no return, no refill.
// No HTTP read: the Core client points nowhere.
func TestKeepStagedSave_LeavingTheSpotReadsTheTable(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		prep func(fx *coFixture)
		want int
	}{
		{"the table answers", func(*coFixture) {}, 1},
		{"the table may not be decided from", func(fx *coFixture) {
			fx.eng.feeds.now = func() time.Time { return time.Now().Add(ActableAckWithin + time.Second) }
		}, 0},
		{"Core does not know the spot", func(fx *coFixture) {
			holdActableBins(t, fx.eng, protocol.NodeBinsRow{Node: "L1", Occupied: true, PayloadCode: "PART-A"},
				protocol.NodeBinsRow{Node: "SPOT", State: protocol.BinsStateUnknown})
		}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
				nil,
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-A"}, "SPOT": {Occupied: true, PayloadCode: "PART-A"}})
			coreNeverAnswers(t, fx.eng)
			c.prep(fx)
			p, err := fx.db.GetProcess(fx.processID)
			testutil.MustNoErr(t, err, "process")
			claim, err := fx.db.GetStyleNodeClaimByNode(*p.ActiveStyleID, "L1")
			testutil.MustNoErr(t, err, "claim")
			testutil.MustNoErr(t, fx.eng.StyleService().DeleteClaim(claim.ID), "delete claim")
			got := readSpotTraffic(t, fx, "SPOT")
			if len(got.returns) != c.want || len(got.refills) != 0 {
				t.Errorf("returns = %d, refills = %d; want %d, 0", len(got.returns), len(got.refills), c.want)
			}
		})
	}
}

// A REQUEST LET IN AFTER A CHANGEOVER ARMED IS REFUSED. The level keeper's
// request passes the changeover guard, then waits on the cell lock the start
// holds; let in after the changeover armed, it would build an outgoing-style
// swap no changeover leg owns. The test holds the lock as a start does and
// arms the changeover only once the request is parked on that lock, read from
// the request goroutine's own stack, so only the check under the lock can
// refuse it (a fixed sleep let a slow request meet the armed changeover at
// the first guard, and the test passed without reaching that check).
func TestKeepStagedRequest_ARequestLetInAfterAStartIsRefused(t *testing.T) {
	t.Parallel()
	rows := map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"},
		"SPOT": {Occupied: true, PayloadCode: "PART-OLD"}}
	fx := seedKeepStagedChangeover(t,
		[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
		[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
		rows)
	proc, err := fx.db.GetProcess(fx.processID)
	testutil.MustNoErr(t, err, "process")

	mu := fx.eng.primeNodeLock(&processes.NodeClaim{CoreNodeName: "L1"})
	mu.Lock()
	done := make(chan error, 1)
	gid := make(chan string, 1)
	go func() {
		gid <- goroutineID()
		_, err := fx.eng.RequestNodeMaterial(fx.nodeIDs["L1"], 1)
		done <- err
	}()
	waitParkedOnCellLock(t, <-gid, done)
	_, err = fx.eng.changeoverService.Create(fx.processID, proc.ActiveStyleID, fx.toStyleID, "test", "", nil, nil, nil)
	testutil.MustNoErr(t, err, "arm the changeover")
	mu.Unlock()

	var armed *ChangeoverArmedError
	if err := <-done; !errors.As(err, &armed) {
		t.Fatalf("the request let in after the changeover armed returned %v, want ChangeoverArmedError", err)
	}
	live, err := fx.db.ListActiveOrdersByProcessNode(fx.nodeIDs["L1"])
	testutil.MustNoErr(t, err, "orders")
	if len(live) != 0 {
		t.Fatalf("%d order(s) created by a request refused under the lock", len(live))
	}
}

// goroutineID is the calling goroutine's number, from its stack header
// ("goroutine 37 [running]:").
func goroutineID() string {
	buf := make([]byte, 64)
	buf = buf[:runtime.Stack(buf, false)]
	return strings.Fields(string(buf))[1]
}

// waitParkedOnCellLock returns once goroutine gid is blocked in the mutex Lock
// that requestNodeFromClaim takes, the cell's prime lock: the scheduler has
// parked it there (state "sync.Mutex.Lock") and the frame that called Lock is
// requestNodeFromClaim. It reads every goroutine's stack and yields between
// reads; no clock decides anything. A request that returns before it gets there
// fails the test with what it returned.
func waitParkedOnCellLock(t *testing.T, gid string, done <-chan error) {
	t.Helper()
	header := "goroutine " + gid + " [sync.Mutex.Lock"
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n == len(buf) {
			buf = make([]byte, 2*len(buf))
			continue
		}
		for _, g := range strings.Split(string(buf[:n]), "\n\n") {
			if !strings.HasPrefix(g, header) {
				continue
			}
			// The first function frame above the mutex is the request, past the
			// lock's own wrappers (protocol/lockcheck in a guard build, cellLock).
			lines := strings.Split(g, "\n")
			for i := range lines {
				if !strings.HasPrefix(lines[i], "sync.(*Mutex).Lock(") {
					continue
				}
				for _, l := range lines[i+1:] {
					if strings.HasPrefix(l, "\t") || strings.HasPrefix(l, "shingo/protocol/lockcheck.") ||
						strings.HasPrefix(l, "shingoedge/engine.cellLock.") {
						continue
					}
					if strings.HasPrefix(l, "shingoedge/engine.(*Engine).requestNodeFromClaim(") {
						return
					}
					break
				}
			}
		}
		select {
		case err := <-done:
			t.Fatalf("the request returned %v before it waited on the cell lock", err)
		default:
		}
		runtime.Gosched()
	}
}

// A KEEPER REFILL ALREADY OUT IS CORE'S AT START. START names the spot to Core
// with the changing nodes, and Core's act ends a refill still coming to it
// (here testEngine's Core); nothing in flight refuses START. The legs are
// planned once the act is answered, so the leg does not stage on a spot the
// refill is about to land on. It replaces
// TestKeepStagedChangeover_AFlyingRefillRefusesStart (the Edge refused) and
// replaces TestKeepStagedChangeover_AQueuedRefillIsCancelledAtStart (the Edge
// cancelled).
func TestKeepStagedChangeover_ARefillOutIsCoresAtStart(t *testing.T) {
	t.Parallel()
	for _, flown := range []bool{false, true} {
		t.Run(fmt.Sprintf("flown=%v", flown), func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot, true, false}},
				[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot, true, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true}, "SPOT": {}})
			queueKeeperRefill(t, fx, "L1")
			if flown {
				markSpotOrdersFlown(t, fx, "SPOT", 1)
			}
			if before := readSpotTraffic(t, fx, "SPOT").refills; len(before) == 0 {
				t.Fatal("fixture: no refill out to the spot")
			}

			startKSChangeover(t, fx)

			if got := readSpotTraffic(t, fx, "SPOT").refills; len(got) != 0 {
				t.Errorf("live refills after START = %v, want none: Core's act ended the one out", got)
			}
			acts := coreFor(t, fx.eng).taken()
			if len(acts) != 1 || !slices.Contains(acts[0].ask.Nodes, "SPOT") || !slices.Contains(acts[0].ask.Nodes, "L1") {
				t.Errorf("Core was asked %+v, want the act naming L1 and SPOT", acts)
			}
		})
	}
}

// ONLY A CHANGING LINE'S SPOT IS CORE'S AT START. START names to Core the
// spots of the lines it changes, not every spot either style keeps: a refill
// out to the changing line's spot is ended by Core's act, and one out to the
// spot of a line both styles run for the same part is left running, the
// keeper's traffic there untouched (SHAPE section 7: "the changing positions
// and changing spots together").
func TestKeepStagedChangeover_OnlyAChangingLinesSpotIsCoresAtStart(t *testing.T) {
	t.Parallel()
	produce, twoRobot := protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot
	fx := seedKeepStagedChangeover(t,
		[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", produce, twoRobot, true, false},
			{"L2", "SPOT-2", "SRC-SAME", "PART-SAME", produce, twoRobot, true, false}},
		[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", produce, twoRobot, true, false},
			{"L2", "SPOT-2", "SRC-SAME", "PART-SAME", produce, twoRobot, true, false}},
		map[string]protocol.NodeBinInfo{"L1": {Occupied: true}, "SPOT": {}, "L2": {Occupied: true}, "SPOT-2": {}})
	queueKeeperRefill(t, fx, "L1")
	queueKeeperRefill(t, fx, "L2")
	if a, b := readSpotTraffic(t, fx, "SPOT").refills, readSpotTraffic(t, fx, "SPOT-2").refills; a["L1"] != 1 || b["L2"] != 1 {
		t.Fatalf("fixture: refills out = %v and %v, want one to each spot", a, b)
	}

	startKSChangeover(t, fx)

	if got := readSpotTraffic(t, fx, "SPOT").refills; len(got) != 0 {
		t.Errorf("live refills to the changing line's spot after START = %v, want none: Core's act ended it", got)
	}
	if got := readSpotTraffic(t, fx, "SPOT-2").refills; got["L2"] != 1 {
		t.Errorf("live refills to the unchanged line's spot after START = %v, want L2's one still running", got)
	}
	acts := coreFor(t, fx.eng).taken()
	if len(acts) != 1 || !slices.Contains(acts[0].ask.Nodes, "SPOT") || slices.Contains(acts[0].ask.Nodes, "SPOT-2") ||
		slices.Contains(acts[0].ask.Nodes, "L2") {
		t.Errorf("Core was asked %+v, want the act naming SPOT and neither L2 nor SPOT-2", acts)
	}
}

// A CANCEL DECIDES AGAIN ONLY THE SPOTS ITS CHANGEOVER CHANGES. START sends
// back a wrong spare standing on the spot of a line both styles run for the
// same part (spotReturns), and its act leaves that spot alone, so a
// CANCEL before the return reaches the fleet leaves it running: one return
// for the bin, not a second ordered by the CANCEL's own decision.
func TestKeepStagedChangeover_ACancelLeavesAnUnchangedLinesSpotToItsReturn(t *testing.T) {
	t.Parallel()
	produce, twoRobot := protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot
	fx := seedKeepStagedChangeover(t,
		[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", produce, twoRobot, true, false},
			{"L2", "SPOT-2", "SRC-SAME", "PART-SAME", produce, twoRobot, true, false}},
		[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", produce, twoRobot, true, false},
			{"L2", "SPOT-2", "SRC-SAME", "PART-SAME", produce, twoRobot, true, false}},
		map[string]protocol.NodeBinInfo{"L1": {Occupied: true}, "SPOT": {}, "L2": {Occupied: true},
			"SPOT-2": {Occupied: true, PayloadCode: "PART-X"}})
	startKSChangeover(t, fx)
	if got := readSpotTraffic(t, fx, "SPOT-2").returns; len(got) != 1 || got[0].Status != orders.StatusSubmitted {
		t.Fatalf("fixture: returns off SPOT-2 after START = %+v, want START's one, not yet with the fleet", got)
	}

	testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")

	if got := readSpotTraffic(t, fx, "SPOT-2").returns; len(got) != 1 {
		t.Errorf("returns off SPOT-2 after CANCEL = %d, want START's one alone: the CANCEL leaves the spot to it", len(got))
	}
	for _, a := range coreFor(t, fx.eng).taken() {
		if slices.Contains(a.ask.Nodes, "SPOT-2") {
			t.Errorf("Core was asked %s naming SPOT-2 (%v), want the unchanged line's spot left out", a.kind, a.ask.Nodes)
		}
	}
}

// A CANCEL'S ACT ENDS ONLY THE CHANGEOVER'S OWN ORDERS. After START, a bin the
// spot's line does not want lands there and the keeper takes it home
// (takeSpotBinHome: a take-home of no episode, not yet with the fleet). The
// CANCEL's act is OnlyOrigin, so Core leaves that take-home running, and the
// keeper deciding the spot at the CANCEL reads the bin as leaving: one
// take-home for it, not a second.
func TestKeepStagedChangeover_ACancelLeavesTheKeepersUnsentReturnToRun(t *testing.T) {
	t.Parallel()
	produce, twoRobot := protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot
	rows := map[string]protocol.NodeBinInfo{"L1": {Occupied: true}, "SPOT": {}}
	fx := seedKeepStagedChangeover(t,
		[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", produce, twoRobot, true, false}},
		[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", produce, twoRobot, true, false}},
		rows)
	coID := startKSChangeover(t, fx)
	if got := readSpotTraffic(t, fx, "SPOT").returns; len(got) != 0 {
		t.Fatalf("fixture: returns off SPOT after START = %+v, want none: the spot was empty", got)
	}
	if fx.eng.changeoverOrigin(coID).ID == "" {
		t.Fatal("fixture: the changeover has no episode, so its CANCEL's act would take every unattributed order")
	}
	rows["SPOT"] = protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-X"}
	fx.holdRows(t, rows)
	node, err := fx.db.GetProcessNode(fx.nodeIDs["L1"])
	testutil.MustNoErr(t, err, "node")
	row, err := fx.eng.binsRowAt("SPOT")
	testutil.MustNoErr(t, err, "the spot's row")
	fx.eng.takeSpotBinHome(node, "SPOT", "PART-X", row.BinID, orders.NoDemand())
	keepers := readSpotTraffic(t, fx, "SPOT").returns
	if len(keepers) != 1 || keepers[0].Status != orders.StatusSubmitted {
		t.Fatalf("fixture: the keeper's return = %+v, want one, not yet with the fleet", keepers)
	}

	testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")

	got := readSpotTraffic(t, fx, "SPOT").returns
	if len(got) != 1 || got[0].ID != keepers[0].ID {
		var names []string
		for _, o := range got {
			names = append(names, fmt.Sprintf("order %d to %s (origin %q)", o.ID, o.DeliveryNode, o.OriginID))
		}
		t.Errorf("returns off SPOT after CANCEL = %v, want the keeper's alone (order %d)", names, keepers[0].ID)
	}
}
