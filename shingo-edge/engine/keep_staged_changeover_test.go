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
// The changeover decides nothing about a spot. From START the keeper asks Core
// for the entering claim (keptFor), a spot the changeover leaves with no line is
// asked clear, and the CANCEL asks for the staying claim again. These read what
// Core is asked (spotAsks).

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
	coreKeepsSpots(eng)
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

// spotRefills is the live orders bringing a bin to spot, by the line each row names.
func spotRefills(t *testing.T, fx *coFixture, spot string) map[string]int {
	t.Helper()
	got := map[string]int{}
	live, err := fx.db.ListActiveOrders()
	testutil.MustNoErr(t, err, "orders")
	for _, o := range live {
		for line, id := range fx.nodeIDs {
			if o.ProcessNodeID != nil && *o.ProcessNodeID == id && isRetrieve(o.OrderType) && o.DeliveryNode == spot {
				got[line]++
			}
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

// everyKeptMode is the swap modes a line may keep a spare in.
var everyKeptMode = []protocol.SwapMode{protocol.SwapModeTwoRobot, protocol.SwapModeSingleRobot,
	protocol.SwapModeSequential, protocol.SwapModeTwoRobotPressIndex}

// S5: the line keeps its spot and the part changes. START makes no order for the
// spot: the keeper asks for the entering part, and Core takes the leaving spare
// home and brings the next.
//
// Scar: a changeover's start once ordered the spot's refill itself, behind a
// lift it assumed; at Springfield's ALN_011 the leg lifted the spare the start
// had just judged wrong and sent back, leaving a return with nothing to carry
// and two refills bound for a one-bin spot.
func TestKeepStagedChangeover_APartChangeAsksForTheEnteringPart(t *testing.T) {
	t.Parallel()
	for _, mode := range everyKeptMode {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleConsume, mode, true, false}},
				[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleConsume, mode, true, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"},
					"SPOT": {Occupied: true, PayloadCode: "PART-OLD"}})
			startKSChangeover(t, fx)
			wantSpotAsks(t, fx.eng, "after START", "SPOT", "keep PART-NEW for L1")
			for _, o := range mustActive(t, fx) {
				if o.OrderType != orders.TypeComplex && (o.SourceNode == "SPOT" || o.DeliveryNode == "SPOT") {
					t.Errorf("START made order %d (%s %s to %s) for the spot, want none of its own", o.ID, o.OrderType,
						o.SourceNode, o.DeliveryNode)
				}
			}
		})
	}
}

// S6: the line changes over and its spare does not (same part, same role, a tool
// change). The spare stays, and nothing is asked: the refill after it is asked at
// the lift. A line that does not change over asks nothing either.
func TestKeepStagedChangeover_SameSpareStays(t *testing.T) {
	t.Parallel()
	for name, evacuate := range map[string]bool{"a tool change on the line": true, "an unchanged line": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, evacuate}},
				[]coClaim{{"L1", "SPOT", "SRC", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-A"}, "SPOT": {Occupied: true, PayloadCode: "PART-A"}})
			startKSChangeover(t, fx)
			fx.eng.sweepCellLevels()
			wantSpotAsks(t, fx.eng, "after START and a sweep", "SPOT")
		})
	}
}

// S7: a keep-staged line dropped from the incoming style leaves its spot with
// nobody to keep it, so it is asked clear; a line added in the incoming style
// keeps a spot Core is asked to fill.
func TestKeepStagedChangeover_DroppedAndAddedLines(t *testing.T) {
	t.Parallel()
	fx := seedDroppedLine(t)
	startKSChangeover(t, fx)
	fx.eng.sweepCellLevels()
	wantSpotAsks(t, fx.eng, "the dropped line's", "SPOT-1", "left by L1")
	wantSpotAsks(t, fx.eng, "the added line's", "SPOT-2", "keep PART-B for L2")
}

// seedDroppedLine is a changeover that drops L1, whose spare stands on SPOT-1,
// and adds L2, which keeps SPOT-2, bare.
func seedDroppedLine(t *testing.T) *coFixture {
	t.Helper()
	return seedKeepStagedChangeover(t,
		[]coClaim{{"L1", "SPOT-1", "SRC-1", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
		[]coClaim{{"L2", "SPOT-2", "SRC-2", "PART-B", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
		map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-A"},
			"SPOT-1": {Occupied: true, PayloadCode: "PART-A"}, "SPOT-2": {}})
}

// TestLeftSpot_AskedUntilCoreHasNothingToDo: a spot no line keeps any more is
// asked clear at each sweep until Core has neither made anything nor anything to
// say, and then no more. The changeover's episode goes on the ask, so its CANCEL
// ends a take-home no robot has taken. The take-home Core makes is the row of the
// line that kept the spot.
func TestLeftSpot_AskedUntilCoreHasNothingToDo(t *testing.T) {
	t.Parallel()
	fx := seedDroppedLine(t)
	coID := startKSChangeover(t, fx)
	left := func(asks []protocol.SpareKeepRequest) (n int) {
		for _, a := range asks {
			if a.Spot != "SPOT-1" {
				continue
			}
			n++
			if want := (protocol.SpareKeepRequest{Spot: "SPOT-1", Line: "L1", OriginID: fx.eng.changeoverOrigin(coID).ID,
				OriginClass: protocol.OriginClassAttached}); a != want {
				t.Errorf("asked %+v, want %+v", a, want)
			}
		}
		return n
	}
	if n := left(takeSpareAsks(t, fx.eng, protocol.SpareKeepResponse{Made: []string{"core-home"}})); n == 0 {
		t.Fatal("START asked nothing for the spot it left")
	}
	home := spotOrder(t, fx.eng, "core-home", protocol.OrderProjection{OrderType: protocol.OrderTypeMove, SourceNode: "SPOT-1",
		DeliveryNode: "MARKET-07", PayloadCode: "PART-A"})
	if home.ProcessNodeID == nil || *home.ProcessNodeID != fx.nodeIDs["L1"] {
		t.Errorf("the take-home names node %v, want L1, which kept the spot", home.ProcessNodeID)
	}
	for _, step := range []struct {
		did  protocol.SpareKeepResponse
		asks int
	}{{protocol.SpareKeepResponse{Say: "An order is taking bin BIN-W off SPOT-1."}, 1}, {protocol.SpareKeepResponse{}, 1}, {protocol.SpareKeepResponse{}, 0}} {
		fx.eng.sweepCellLevels()
		if n := left(takeSpareAsks(t, fx.eng, step.did)); n != step.asks {
			t.Errorf("a sweep asked %d for the spot, want %d (then answered %+v)", n, step.asks, step.did)
		}
	}
}

// TestLeftSpot_APersonsStopLeavesTheBin: a person's stop at the line that kept
// the spot leaves its bin where it stands, and the spot is forgotten.
func TestLeftSpot_APersonsStopLeavesTheBin(t *testing.T) {
	t.Parallel()
	fx := seedDroppedLine(t)
	holdAt(t, fx.eng, fx.nodeIDs["L1"], domain.KeeperKeepStaged, domain.HoldPerson, time.Now().Add(-time.Minute), "Pat")
	startKSChangeover(t, fx)
	fx.eng.sweepCellLevels()
	wantSpotAsks(t, fx.eng, "under Pat's stop", "SPOT-1")
	if left, err := processes.LeftSpots(fx.db.DB); err != nil || slices.Contains(left, "SPOT-1") {
		t.Errorf("the spots still to be cleared under a person's stop are %q (%v), want none of SPOT-1", left, err)
	}
}

// TestLeftSpot_APersonsCancelOfTheTakeHomeLeavesTheBin: a person's CANCEL of the
// take-home from a spot no line keeps any more is a person's stop of keep-staged
// at the line that kept it, from the press on: no other take-home is asked for,
// the spot is forgotten, and the line's auto-reorder is not held.
func TestLeftSpot_APersonsCancelOfTheTakeHomeLeavesTheBin(t *testing.T) {
	t.Parallel()
	fx := seedDroppedLine(t)
	startKSChangeover(t, fx)
	takeSpareAsks(t, fx.eng, protocol.SpareKeepResponse{Made: []string{"core-home"}})
	home := spotOrder(t, fx.eng, "core-home", protocol.OrderProjection{OrderType: protocol.OrderTypeMove, SourceNode: "SPOT-1",
		DeliveryNode: "MARKET-07", PayloadCode: "PART-A"})
	testutil.MustNoErr(t, fx.eng.orderMgr.CancelOrderByPerson(home.ID, "Pat"), "the person's cancel")
	fx.eng.sweepCellLevels()
	wantSpotAsks(t, fx.eng, "with the cancel waiting on Core", "SPOT-1")
	testutil.MustNoErr(t, fx.eng.orderMgr.ApplyCoreWord(home.UUID, orders.CoreWord{Status: protocol.StatusCancelled, Version: 2}),
		"Core's word on it")
	fx.eng.sweepCellLevels()
	wantSpotAsks(t, fx.eng, "once Core cancelled it", "SPOT-1")
	if ks, ar := keptSpotHeld(t, fx.db, fx.nodeIDs["L1"]); ks.Held != domain.HoldPerson || ar.Held != domain.HoldNone {
		t.Errorf("L1 holds keep-staged %q and auto-reorder %q, want a person's stop and nothing", ks.Held, ar.Held)
	}
	if left, err := processes.LeftSpots(fx.db.DB); err != nil || slices.Contains(left, "SPOT-1") {
		t.Errorf("the spots still to be cleared are %q (%v), want none of SPOT-1", left, err)
	}
}

// restartKS is the Edge of fx stopped and started on the same database, Core
// heard and answering.
func restartKS(t *testing.T, fx *coFixture) *Engine {
	t.Helper()
	fx.eng.Stop()
	eng := New(Config{AppConfig: fx.eng.cfg, DB: fx.db, LogFunc: t.Logf})
	eng.Start()
	t.Cleanup(eng.Stop)
	ackHeld(eng)
	coreKeepsSpots(eng)
	return eng
}

// TestLeftSpot_ARestartAsksForItAgain: the spot a changeover left with no line to
// keep it is asked clear by an Edge that stopped before Core had cleared it, with
// the changeover open, cut over, however long ago, or cancelled. One Core has
// nothing to do at is asked once and no more. A switch of the running style with
// no changeover moves no bin, and a restart after it asks for none.
func TestLeftSpot_ARestartAsksForItAgain(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		do   func(*testing.T, *coFixture)
		want map[string][]string
	}{
		{"open", func(t *testing.T, fx *coFixture) { startKSChangeover(t, fx) },
			map[string][]string{"SPOT-1": {"left by L1"}, "SPOT-2": {"keep PART-B for L2"}}},
		{"cut over", func(t *testing.T, fx *coFixture) { cutOver(t, fx, startKSChangeover(t, fx)) },
			map[string][]string{"SPOT-1": {"left by L1"}, "SPOT-2": {"keep PART-B for L2"}}},
		{"cancelled", func(t *testing.T, fx *coFixture) {
			startKSChangeover(t, fx)
			testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")
		}, map[string][]string{"SPOT-1": {"keep PART-A for L1"}, "SPOT-2": {"left by L2"}}},
		{"cut over long ago", func(t *testing.T, fx *coFixture) {
			cutOver(t, fx, startKSChangeover(t, fx))
			_, err := fx.db.Exec(`UPDATE process_changeovers SET completed_at = datetime('now', '-2 hours')`)
			testutil.MustNoErr(t, err, "end it earlier")
		}, map[string][]string{"SPOT-1": {"left by L1"}, "SPOT-2": {"keep PART-B for L2"}}},
		{"switched with no changeover", func(t *testing.T, fx *coFixture) {
			testutil.MustNoErr(t, fx.eng.SetProcessActiveStyle(fx.processID, &fx.toStyleID), "switch")
		}, map[string][]string{"SPOT-1": nil, "SPOT-2": {"keep PART-B for L2"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fx := seedDroppedLine(t)
			c.do(t, fx)
			fx.eng.sweepCellLevels()
			takeSpareAsks(t, fx.eng, protocol.SpareKeepResponse{Say: "Bin BIN-W on the spot has nowhere to go. Move it by hand."})

			eng := restartKS(t, fx)
			eng.sweepCellLevels()
			for _, spot := range []string{"SPOT-1", "SPOT-2"} {
				wantSpotAsks(t, eng, "after the restart", spot, c.want[spot]...)
			}
			takeSpareAsks(t, eng, protocol.SpareKeepResponse{})
			eng.sweepCellLevels()
			for _, a := range spareAsks(t, eng) {
				if a.PayloadCode == "" {
					t.Errorf("Core had nothing to do at %s and was asked again", a.Spot)
				}
			}
		})
	}
}

// TestLeftSpot_ASavesOutlastsARestart: a spot a save left is owed a clear until
// Core has nothing to do there, through a restart, whatever left it: the name
// cleared or moved on, the claim dropped with the line's seat, two spots left in
// turn. One Core cleared before the restart is not asked for again, nor is one a
// line keeps by then, one a style not running left, or one a person's stop left
// standing.
func TestLeftSpot_ASavesOutlastsARestart(t *testing.T) {
	t.Parallel()
	stuck := protocol.SpareKeepResponse{Say: "Bin BIN-W on the spot has nowhere to go. Move it by hand."}
	saveIn := func(t *testing.T, fx *coFixture, styleID int64, line, spot string) {
		t.Helper()
		staging := spot
		if spot == "" {
			staging = "KSCO-IN-" + line
		}
		_, err := fx.eng.StyleService().UpsertClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
			StyleID: styleID, CoreNodeName: line, Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot,
			PayloadCode: "PART-A", UOPCapacity: 40, InboundSource: "SRC", InboundStaging: staging,
			OutboundDestination: "KSCO-DEST", KeepStagedNode: domain.Ptr(spot)})
		testutil.MustNoErr(t, err, line+" keeps "+spot)
	}
	keepAt := func(t *testing.T, fx *coFixture, line, spot string) {
		t.Helper()
		p, err := fx.db.GetProcess(fx.processID)
		testutil.MustNoErr(t, err, "process")
		saveIn(t, fx, *p.ActiveStyleID, line, spot)
	}
	drop := func(t *testing.T, fx *coFixture) {
		t.Helper()
		p, err := fx.db.GetProcess(fx.processID)
		testutil.MustNoErr(t, err, "process")
		claim, err := fx.db.GetStyleNodeClaimByNode(*p.ActiveStyleID, "L1")
		testutil.MustNoErr(t, err, "claim")
		testutil.MustNoErr(t, fx.eng.StyleService().DeleteClaim(claim.ID), "drop the claim")
	}
	for name, c := range map[string]struct {
		do   func(*testing.T, *coFixture)
		did  protocol.SpareKeepResponse
		want map[string][]string
	}{
		"the name cleared": {func(t *testing.T, fx *coFixture) { keepAt(t, fx, "L1", "") }, stuck,
			map[string][]string{"SPOT": {"left by L1"}}},
		"the claim dropped, the line's seat with it": {func(t *testing.T, fx *coFixture) {
			_, err := fx.db.Exec(`UPDATE process_nodes SET derived = 1 WHERE core_node_name = 'L1'`)
			testutil.MustNoErr(t, err, "L1 is a seat on no screen")
			testutil.MustNoErr(t, fx.db.DeleteStyle(fx.toStyleID), "no other style names it")
			drop(t, fx)
			var live int
			testutil.MustNoErr(t, fx.db.QueryRow(`SELECT COUNT(*) FROM process_nodes
				WHERE core_node_name = 'L1' AND deleted_at IS NULL`).Scan(&live), "L1's row")
			if live != 0 {
				t.Fatal("fixture: L1's seat stands after the save that dropped its claim")
			}
		}, stuck, map[string][]string{"SPOT": {"left by L1"}}},
		"moved on twice": {func(t *testing.T, fx *coFixture) {
			keepAt(t, fx, "L1", "SPOT-B")
			keepAt(t, fx, "L1", "SPOT-C")
		}, stuck, map[string][]string{"SPOT": {"left by L1"}, "SPOT-B": {"left by L1"}, "SPOT-C": {"keep PART-A for L1"}}},
		"moved on and back": {func(t *testing.T, fx *coFixture) {
			keepAt(t, fx, "L1", "SPOT-B")
			keepAt(t, fx, "L1", "SPOT")
		}, stuck, map[string][]string{"SPOT-B": {"left by L1"}, "SPOT": nil}},
		"cleared before the restart": {func(t *testing.T, fx *coFixture) { keepAt(t, fx, "L1", "") },
			protocol.SpareKeepResponse{}, map[string][]string{"SPOT": nil}},
		"kept by another line since": {func(t *testing.T, fx *coFixture) {
			keepAt(t, fx, "L1", "")
			keepAt(t, fx, "L2", "SPOT")
		}, stuck, map[string][]string{"SPOT": nil}},
		"a style not running moved on": {func(t *testing.T, fx *coFixture) {
			saveIn(t, fx, fx.toStyleID, "L1", "SPOT-B")
			saveIn(t, fx, fx.toStyleID, "L1", "")
		}, stuck, map[string][]string{"SPOT-B": nil}},
		"a person's stop at the line": {func(t *testing.T, fx *coFixture) {
			holdAt(t, fx.eng, fx.nodeIDs["L1"], domain.KeeperKeepStaged, domain.HoldPerson, time.Now().Add(-time.Minute), "Pat")
			keepAt(t, fx, "L1", "")
		}, stuck, map[string][]string{"SPOT": nil}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false},
					{"L2", "SPOT-2", "SRC", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, false, false}},
				[]coClaim{{"L1", "SPOT", "SRC", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-A"},
					"SPOT": {Occupied: true, PayloadCode: "PART-A"}, "SPOT-B": {Occupied: true, PayloadCode: "PART-A"}})
			c.do(t, fx)
			takeSpareAsks(t, fx.eng, c.did)

			eng := restartKS(t, fx)
			eng.sweepCellLevels()
			for spot, want := range c.want {
				got := spotAsks(t, eng, spot)
				if want == nil {
					got = slices.DeleteFunc(got, func(a string) bool { return !strings.HasPrefix(a, "left by") })
				}
				if !slices.Equal(got, want) {
					t.Errorf("after the restart Core was asked %q for %s, want %q", got, spot, want)
				}
				if owed, err := processes.LeftSpots(fx.db.DB); err != nil || slices.Contains(owed, spot) != slices.Contains(want, "left by L1") {
					t.Errorf("after a pass the spots owed are %q (%v), %s among them is wrong", owed, err, spot)
				}
			}
			takeSpareAsks(t, eng, protocol.SpareKeepResponse{})
			eng = restartKS(t, &coFixture{eng: eng, db: fx.db})
			eng.sweepCellLevels()
			for _, a := range spareAsks(t, eng) {
				if a.PayloadCode == "" {
					t.Errorf("Core had nothing to do at %s and was asked again after another restart", a.Spot)
				}
			}
		})
	}
}

// TestLeftSpot_ACancelBeforeCoresCatalogOwesIt: a changeover being cancelled
// ends while the Edge holds no part catalog of Core's: a restart could not read
// the one it kept, or had kept none. With an index line in both styles its
// CANCEL cannot say which lines it changes, and still owes the spot only the
// abandoned style kept.
func TestLeftSpot_ACancelBeforeCoresCatalogOwesIt(t *testing.T) {
	t.Parallel()
	index := func(part string) coClaim {
		return coClaim{"L3", "", "SRC-3", part, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobotPressIndex, false, false}
	}
	fx := seedKeepStagedChangeover(t, []coClaim{index("PART-A")},
		[]coClaim{index("PART-B"), {"L2", "SPOT-2", "SRC-2", "PART-B", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
		map[string]protocol.NodeBinInfo{"L3": {Occupied: true, PayloadCode: "PART-A"}})
	co := startKSChangeover(t, fx)
	testutil.MustNoErr(t, fx.db.UpdateProcessChangeoverState(co, domain.ChangeoverCancelling), "CANCEL, its robots in process")
	fx.eng.payloadBinTypesHeld = false // no catalog until Core sends it
	testutil.MustNoErr(t, fx.eng.cancelChangeoverWrites(fx.processID, co), "its robots clear")
	if left, err := processes.LeftSpots(fx.db.DB); err != nil || !slices.Equal(left, []string{"SPOT-2"}) {
		t.Errorf("the spots still to be cleared after the CANCEL are %q (%v), want SPOT-2", left, err)
	}
}

// A CANCEL'S SPOT NO LINE KEEPS ANY MORE. A line the incoming style adds keeps a
// spot the staying style keeps for nobody. Its spare, right for the added line, is
// a bin no claim wants once the CANCEL ends: the spot is asked clear, whether the
// cancel's writes come before Core's answer or after it.
func TestKeepStagedChangeover_ACancelClearsASpotNoLineKeeps(t *testing.T) {
	t.Parallel()
	for name, endsFirst := range map[string]bool{"the cancel's writes at the answer": false, "the act's ends run them first": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT-1", "SRC-1", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
				[]coClaim{{"L1", "SPOT-1", "SRC-1", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false},
					{"L2", "SPOT-2", "SRC-2", "PART-B", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-A"},
					"SPOT-1": {Occupied: true, PayloadCode: "PART-A"}, "SPOT-2": {Occupied: true, PayloadCode: "PART-B"}})
			if endsFirst {
				withCascade(fx)
			}
			coID := startKSChangeover(t, fx)
			fx.eng.sweepCellLevels()
			wantSpotAsks(t, fx.eng, "before the CANCEL", "SPOT-2") // its spare stands

			testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")

			if co, err := fx.db.GetProcessChangeoverByID(coID); err != nil || co.State != domain.ChangeoverCancelled {
				t.Fatalf("the changeover reads %+v (%v) after the CANCEL, want cancelled", co, err)
			}
			wantSpotAsks(t, fx.eng, "after the CANCEL", "SPOT-2", "left by L2")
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

// TWO LINE NODES HAND ONE SPOT BETWEEN THE STYLES OF ONE PROCESS. From START the
// spot is the incoming line's: with the same part its spare stands and nothing is
// asked, with another the incoming line's part is asked for, and never the
// outgoing line's.
func TestKeepStagedChangeover_TwoLinesHandOneSpot(t *testing.T) {
	t.Parallel()
	for incoming, want := range map[string][]string{"PART-A": nil, "PART-B": {"keep PART-B for L2"}} {
		t.Run(incoming, func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC-1", "PART-A", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
				[]coClaim{{"L2", "SPOT", "SRC-2", incoming, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-A"},
					"SPOT": {Occupied: true, PayloadCode: "PART-A"}})
			startKSChangeover(t, fx)
			fx.eng.sweepCellLevels()
			wantSpotAsks(t, fx.eng, "after START and a sweep", "SPOT", want...)
		})
	}
}

// S8: a CANCEL gives the spot back to the staying style, in every mode: with the
// incoming part's spare landed there, or a bare spot, the staying part is asked
// for; with the staying style's own spare never moved, nothing is.
func TestKeepStagedChangeover_ACancelAsksForTheStayingPart(t *testing.T) {
	t.Parallel()
	for _, mode := range everyKeptMode {
		for name, c := range map[string]struct {
			spot protocol.NodeBinInfo
			want []string
		}{
			"the incoming spare landed": {protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-NEW"}, []string{"keep PART-OLD for L1"}},
			"the spot bare":             {protocol.NodeBinInfo{}, []string{"keep PART-OLD for L1"}},
			"the old spare never left":  {protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OLD"}, nil},
		} {
			t.Run(string(mode)+"/"+name, func(t *testing.T) {
				t.Parallel()
				rows := map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"},
					"SPOT": {Occupied: true, PayloadCode: "PART-OLD"}}
				fx := seedKeepStagedChangeover(t,
					[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleConsume, mode, true, false}},
					[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleConsume, mode, true, false}},
					rows)
				startKSChangeover(t, fx)
				takeSpareAsks(t, fx.eng, protocol.SpareKeepResponse{})
				rows["SPOT"] = c.spot
				fx.holdRows(t, rows)
				testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")
				fx.eng.sweepCellLevels()
				wantSpotAsks(t, fx.eng, "after the CANCEL", "SPOT", c.want...)
			})
		}
	}
}

// A SAVE THAT LEAVES THE SPOT ASKS CORE TO CLEAR IT: clearing the flag on the
// running style's claim, or dropping the claim. A style not running has no spare
// there, and a person's stop leaves the bin. The bins copy is not read: with none
// held it asks the same.
func TestKeepStagedSave_LeavingTheSpotAsksCoreToClearIt(t *testing.T) {
	t.Parallel()
	drop := func(t *testing.T, fx *coFixture, claim *processes.NodeClaim) {
		testutil.MustNoErr(t, fx.eng.StyleService().DeleteClaim(claim.ID), "delete claim")
	}
	clearFlag := func(t *testing.T, fx *coFixture, claim *processes.NodeClaim) {
		_, err := fx.eng.StyleService().UpsertClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
			StyleID: claim.StyleID, CoreNodeName: "L1", Role: claim.Role, SwapMode: claim.SwapMode, PayloadCode: claim.PayloadCode,
			UOPCapacity: claim.UOPCapacity, InboundSource: claim.InboundSource, InboundStaging: claim.InboundStaging,
			OutboundDestination: claim.OutboundDestination, KeepStagedNode: domain.Ptr("")})
		testutil.MustNoErr(t, err, "clear keep_staged_node")
	}
	for _, c := range []struct {
		name    string
		running bool
		prep    func(*testing.T, *coFixture)
		act     func(*testing.T, *coFixture, *processes.NodeClaim)
		want    []string
	}{
		{"clear the name on the running style", true, nil, clearFlag, []string{"left by L1"}},
		{"drop the claim on the running style", true, nil, drop, []string{"left by L1"}},
		{"drop it with no bins copy since a restart", true, func(_ *testing.T, fx *coFixture) { binsNotBack(fx.eng) }, drop,
			[]string{"left by L1"}},
		{"clear the name on a style that is not running", false, nil, clearFlag, nil},
		{"drop the claim where a person stopped keep-staged", true, func(t *testing.T, fx *coFixture) {
			holdAt(t, fx.eng, fx.nodeIDs["L1"], domain.KeeperKeepStaged, domain.HoldPerson, time.Now().Add(-time.Minute), "Pat")
		}, drop, nil},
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
			if c.prep != nil {
				c.prep(t, fx)
			}
			c.act(t, fx, claim)
			wantSpotAsks(t, fx.eng, "after the save", "SPOT", c.want...)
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

	mu := fx.eng.cellLockFor(&processes.NodeClaim{CoreNodeName: "L1"})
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

// waitParkedOnCellLock returns once goroutine gid is parked on the cell's lock
// (parkedOnCellLock) that requestNodeFromClaim takes. It yields between looks;
// no clock decides anything. A request that returns before it gets there fails
// the test with what it returned.
func waitParkedOnCellLock(t *testing.T, gid string, done <-chan error) {
	t.Helper()
	for !parkedOnCellLock(gid, "requestNodeFromClaim") {
		select {
		case err := <-done:
			t.Fatalf("the request returned %v before it waited on the cell lock", err)
		default:
		}
		runtime.Gosched()
	}
}

// parkedOnCellLock reports whether goroutine gid is blocked in the mutex Lock
// that the Engine method by calls, read off its stack: the scheduler has
// parked it there (state "sync.Mutex.Lock") and the frame that called Lock is
// by's.
func parkedOnCellLock(gid, by string) bool {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	for ; n == len(buf); n = runtime.Stack(buf, true) {
		buf = make([]byte, 2*len(buf))
	}
	for _, g := range strings.Split(string(buf[:n]), "\n\n") {
		if !strings.HasPrefix(g, "goroutine "+gid+" [sync.Mutex.Lock") {
			continue
		}
		// The first function frame above the mutex is the caller, past the
		// lock's own wrappers (protocol/lockcheck in a guard build, cellLock).
		lines := strings.Split(g, "\n")
		for i := range lines {
			if !strings.HasPrefix(lines[i], "sync.(*Mutex).Lock(") {
				continue
			}
			for _, l := range lines[i+1:] {
				if !strings.HasPrefix(l, "\t") && !strings.HasPrefix(l, "shingo/protocol/lockcheck.") &&
					!strings.HasPrefix(l, "shingoedge/engine.cellLock.") {
					return strings.HasPrefix(l, "shingoedge/engine.(*Engine)."+by+"(")
				}
			}
		}
	}
	return false
}

// A KEEPER REFILL ALREADY OUT IS CORE'S AT START. START names the spot to Core
// with the changing nodes, and Core's act ends a refill still coming to it
// (here testEngine's Core); nothing in flight refuses START. The legs are
// planned once the act is answered, so the leg does not stage on a spot the
// refill is about to land on.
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
				refill, err := fx.db.GetOrderByUUID("core-refill-L1")
				testutil.MustNoErr(t, err, "the refill")
				testutil.MustNoErr(t, fx.db.UpdateOrderStatus(refill.ID, string(protocol.StatusInTransit)), "flown")
			}
			if before := spotRefills(t, fx, "SPOT"); len(before) == 0 {
				t.Fatal("fixture: no refill out to the spot")
			}

			startKSChangeover(t, fx)

			if got := spotRefills(t, fx, "SPOT"); len(got) != 0 {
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
// keeper's traffic there untouched.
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
	if a, b := spotRefills(t, fx, "SPOT"), spotRefills(t, fx, "SPOT-2"); a["L1"] != 1 || b["L2"] != 1 {
		t.Fatalf("fixture: refills out = %v and %v, want one to each spot", a, b)
	}

	startKSChangeover(t, fx)

	if got := spotRefills(t, fx, "SPOT"); len(got) != 0 {
		t.Errorf("live refills to the changing line's spot after START = %v, want none: Core's act ended it", got)
	}
	if got := spotRefills(t, fx, "SPOT-2"); got["L2"] != 1 {
		t.Errorf("live refills to the unchanged line's spot after START = %v, want L2's one still running", got)
	}
	acts := coreFor(t, fx.eng).taken()
	if len(acts) != 1 || !slices.Contains(acts[0].ask.Nodes, "SPOT") || slices.Contains(acts[0].ask.Nodes, "SPOT-2") ||
		slices.Contains(acts[0].ask.Nodes, "L2") {
		t.Errorf("Core was asked %+v, want the act naming SPOT and neither L2 nor SPOT-2", acts)
	}
}

// A CANCEL TAKES BACK ONLY THE SPOTS ITS CHANGEOVER CHANGES. The spot of a line
// both styles run for the same part is its keeper's alone: neither START's act nor
// the CANCEL's names it, so an order Core has there runs on.
func TestKeepStagedChangeover_ACancelLeavesAnUnchangedLinesSpot(t *testing.T) {
	t.Parallel()
	produce, twoRobot := protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot
	fx := seedKeepStagedChangeover(t,
		[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", produce, twoRobot, true, false},
			{"L2", "SPOT-2", "SRC-SAME", "PART-SAME", produce, twoRobot, true, false}},
		[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", produce, twoRobot, true, false},
			{"L2", "SPOT-2", "SRC-SAME", "PART-SAME", produce, twoRobot, true, false}},
		map[string]protocol.NodeBinInfo{"L1": {Occupied: true}, "SPOT": {}, "L2": {Occupied: true}, "SPOT-2": {}})
	startKSChangeover(t, fx)
	testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")
	asks := coreFor(t, fx.eng).taken()
	if len(asks) != 2 {
		t.Fatalf("Core took %d changeover asks, want START's act and the CANCEL's", len(asks))
	}
	for _, a := range asks {
		if !slices.Contains(a.ask.Nodes, "SPOT") || slices.Contains(a.ask.Nodes, "SPOT-2") {
			t.Errorf("Core was asked %s naming %v, want the changed line's spot and not the unchanged one's", a.kind, a.ask.Nodes)
		}
	}
}
