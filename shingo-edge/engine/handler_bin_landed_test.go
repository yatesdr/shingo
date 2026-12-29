package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// TestLanding_RecordsWhatTheDoorwayKnows: a landing records its cart's part at
// the bind: the part its order delivered to the node, from the delivery; else
// Core's part for the bin, from the landing (Core's stands where it names
// another part than the order's: it is the bin's record); else the part the
// position's active claim names, assumed, not known. A cart neither named
// (placed by hand, an order that brought an empty or delivers elsewhere) is
// recorded assumed, not unknown.
func TestLanding_RecordsWhatTheDoorwayKnows(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name      string
		named     string // the landing's part, "" for none
		order     bool   // the landing names an order
		empty     bool   // the order brought an empty
		elsewhere bool   // the order delivers to another node
		wantPart  string
		wantKnown bool
		wantSrc   domain.CarrierSource
	}{
		{name: "the order delivered it here", order: true, wantPart: "PART-X", wantKnown: true, wantSrc: domain.CarrierFromDelivery},
		{name: "Core names the order's part", named: "PART-X", order: true, wantPart: "PART-X", wantKnown: true, wantSrc: domain.CarrierFromDelivery},
		{name: "Core names another part than the order", named: "PART-Y", order: true, wantPart: "PART-Y", wantKnown: true, wantSrc: domain.CarrierFromLanding},
		{name: "the order brought an empty", order: true, empty: true, wantPart: "PART-OLD", wantSrc: domain.CarrierSource("assumed")},
		{name: "the order delivers elsewhere", order: true, elsewhere: true, wantPart: "PART-OLD", wantSrc: domain.CarrierSource("assumed")},
		{name: "a hand-placed cart: no order, no part", wantPart: "PART-OLD", wantSrc: domain.CarrierSource("assumed")},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			eng := testEngine(t, db)
			_, nodeID, _, _, _, _ := seedChangeoverScenario(t, db)
			uuid := ""
			if row.order {
				uuid = "order-landed"
				delivery := "CO-NODE"
				if row.elsewhere {
					delivery = "ELSEWHERE"
				}
				_, err := db.CreateOrder(uuid, orders.TypeRetrieve, &nodeID, row.empty, 1, delivery, "", "", protocol.Height{},
					false, "PART-X", "", "")
				testutil.MustNoErr(t, err, "the order")
			}
			eng.HandleBinLanded(protocol.BinLanded{BinID: 9901, CoreNodeName: "CO-NODE", Count: 30, Epoch: 1,
				PayloadCode: row.named, PayloadKnown: row.named != "", OrderUUID: uuid, PlacedSeq: 1 << 40})
			rt := runtimeOf(t, eng, nodeID)
			if rt.ActiveBinID == nil || *rt.ActiveBinID != 9901 {
				t.Fatalf("the landing bound %v, want bin 9901", rt.ActiveBinID)
			}
			if string(rt.LinesidePayloadCode) != row.wantPart || rt.LinesidePayloadKnown != row.wantKnown ||
				rt.LinesideSource != string(row.wantSrc) {
				t.Errorf("the seat reads %q known %t from %q, want %q known %t from %q", rt.LinesidePayloadCode,
					rt.LinesidePayloadKnown, rt.LinesideSource, row.wantPart, row.wantKnown, row.wantSrc)
			}
		})
	}
}

// TestLanding_ANodeOfAGoneProcessReadsAsRetired: a live node whose process row
// is gone (a process deleted before its delete retired its nodes; one plant
// holds one, its only row for a staging spot four claims name, and its runtime
// row was still being written) is retired to every reader that resolves a
// Core node to a process node. A landing there binds nothing, and a count
// correction writes nothing: the lookup resolves nil, as for a node this Edge
// does not have. Before, both bound on the ghost's runtime row, a seat no
// screen shows and no process can open.
func TestLanding_ANodeOfAGoneProcessReadsAsRetired(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	gone, ghost := seedProcessNode(t, db)
	if _, err := db.EnsureProcessNodeRuntime(ghost); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM processes WHERE id = ?`, gone); err != nil {
		t.Fatalf("the old door's hard delete: %v", err)
	}
	if n, err := db.GetProcessNodeByCoreNodeName("TEST-NODE"); err == nil {
		t.Errorf("the lookup resolved the ghost, node %d, want nil", n.ID)
	}
	eng.HandleBinLanded(protocol.BinLanded{BinID: 9911, CoreNodeName: "TEST-NODE", Count: 30, Epoch: 1,
		PlacedSeq: testPlacedSeq.Add(1)})
	eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: 9912, CoreNodeName: "TEST-NODE", NewRemaining: 12,
		Actor: "admin", Epoch: 1})
	if rt := runtimeOf(t, eng, ghost); rt.ActiveBinID != nil {
		t.Errorf("the ghost's seat holds bin %d: a landing or a count bound at a node of a process that is gone",
			*rt.ActiveBinID)
	}
}

// sharedWindow is two processes holding one window (SYN-WIN): the first made
// (lower ids) holds it at firstScreen ("" for a position on no screen), the
// second on a screen. Each has a line node of its own (SYN-LINE-A, -B) whose
// orders are that process's. Returns the window nodes and the line nodes.
func sharedWindow(t *testing.T, db *store.DB, firstScreen string) (winA, winB, lineA, lineB int64) {
	t.Helper()
	mk := func(proc, screen, line string) (int64, int64) {
		pid, err := db.CreateProcess(proc, "", "", "", false)
		testutil.MustNoErr(t, err, "process "+proc)
		var at *int64
		if screen != "" {
			sid, err := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: screen, Enabled: true})
			testutil.MustNoErr(t, err, "screen "+screen)
			at = &sid
		}
		win, err := db.CreateProcessNode(processes.NodeInput{ProcessID: pid, OperatorStationID: at,
			CoreNodeName: "SYN-WIN", Name: "SYN-WIN", Enabled: true})
		testutil.MustNoErr(t, err, "window of "+proc)
		ln, err := db.CreateProcessNode(processes.NodeInput{ProcessID: pid, OperatorStationID: at,
			CoreNodeName: line, Name: line, Enabled: true})
		testutil.MustNoErr(t, err, "line of "+proc)
		for _, id := range []int64{win, ln} {
			_, err := db.EnsureProcessNodeRuntime(id)
			testutil.MustNoErr(t, err, "runtime")
		}
		return win, ln
	}
	winA, lineA = mk("SYN-PROC-A", firstScreen, "SYN-LINE-A")
	winB, lineB = mk("SYN-PROC-B", "SYN-SCREEN-B", "SYN-LINE-B")
	return winA, winB, lineA, lineB
}

// TestLanding_BindsAtTheProcessWhoseOrderItIs: when two processes hold one
// window, a landing binds at the process whose order it is (the landing names
// its order: the order's process node's process), else at the one holding the
// window on a screen, else at the lowest id. Two lines can share an unloader's
// window, so neither row is refused. Costs no statement: the order's process is
// a subquery of the lookup's one statement, the screen its station join.
//   - "a no-screen leftover": the first process holds the window on no screen.
//     A landing naming no order of this Edge's takes the unloader's window, on
//     its screen; one naming the leftover's own order binds there.
//   - "both on screens": two presses hold the window, each on its own screen.
//     The second press's order takes its own window; a landing naming no order
//     of this Edge's binds at the first press, nothing it carries telling them
//     apart.
func TestLanding_BindsAtTheProcessWhoseOrderItIs(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name, firstScreen string
		orderOf           string // "A", "B" or "" (no order of this Edge's)
		want              string // "A" or "B"
	}{
		{name: "a no-screen leftover, no order", orderOf: "", want: "B"},
		{name: "a no-screen leftover, the unloader's order", orderOf: "B", want: "B"},
		{name: "a no-screen leftover, its own order", orderOf: "A", want: "A"},
		{name: "both on screens, no order", firstScreen: "SYN-SCREEN-A", orderOf: "", want: "A"},
		{name: "both on screens, the second's order", firstScreen: "SYN-SCREEN-A", orderOf: "B", want: "B"},
		{name: "both on screens, the first's order", firstScreen: "SYN-SCREEN-A", orderOf: "A", want: "A"},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			eng := testEngine(t, db)
			winA, winB, lineA, lineB := sharedWindow(t, db, row.firstScreen)
			uuid := ""
			if row.orderOf != "" {
				uuid = "order-of-" + row.orderOf
				line := map[string]int64{"A": lineA, "B": lineB}[row.orderOf]
				_, err := db.CreateOrder(uuid, orders.TypeMove, &line, false, 1, "SYN-WIN", "", "", protocol.Height{},
					false, "SYN-PART", "", "")
				testutil.MustNoErr(t, err, "the order")
			}
			eng.HandleBinLanded(protocol.BinLanded{BinID: 9921, CoreNodeName: "SYN-WIN", Count: 30, Epoch: 1,
				PayloadCode: "SYN-PART", PayloadKnown: true, OrderUUID: uuid, PlacedSeq: testPlacedSeq.Add(1)})
			assertBoundAt(t, eng, 9921, row.want, winA, winB)
		})
	}
}

// TestSharedWindow_TheReadersWithNoOrderTakeTheScreen: the readers that
// resolve a Core node to a process node and carry no order of this Edge's
// (a count, a projection of an order Core made, the delivered fallback) bind
// at the process holding the window on a screen over one holding it on no
// screen. Before, each took the lowest id: the no-screen leftover.
func TestSharedWindow_TheReadersWithNoOrderTakeTheScreen(t *testing.T) {
	t.Parallel()
	t.Run("a count", func(t *testing.T) {
		t.Parallel()
		db := testEngineDB(t)
		eng := testEngine(t, db)
		winA, winB, _, _ := sharedWindow(t, db, "")
		eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: 9931, CoreNodeName: "SYN-WIN", NewRemaining: 12,
			Actor: "admin", Epoch: 1})
		assertBoundAt(t, eng, 9931, "B", winA, winB)
	})
	t.Run("a projection", func(t *testing.T) {
		t.Parallel()
		db := testEngineDB(t)
		eng := testEngine(t, db)
		_, winB, _, _ := sharedWindow(t, db, "")
		_, err := eng.ApplyOrderProjection(protocol.OrderProjection{OrderUUID: "core-made", OrderType: orders.TypeMove,
			Status: "dispatched", DeliveryNode: "SYN-WIN"})
		testutil.MustNoErr(t, err, "the projection")
		o, err := db.GetOrderByUUID("core-made")
		testutil.MustNoErr(t, err, "read the projected order")
		if o.ProcessNodeID == nil || *o.ProcessNodeID != winB {
			t.Errorf("the projected order names process node %v, want %d (the window on a screen)", o.ProcessNodeID, winB)
		}
	})
	t.Run("the delivered fallback", func(t *testing.T) {
		t.Parallel()
		db := testEngineDB(t)
		eng := testEngine(t, db)
		_, winB, _, _ := sharedWindow(t, db, "")
		if _, err := db.Exec(`UPDATE process_node_runtime_states SET active_bin_id = 9941 WHERE process_node_id = ?`,
			winB); err != nil {
			t.Fatal(err)
		}
		alarms := captureDeliveredNotBound(eng)
		bin := int64(9941)
		eng.handleFallbackDelivered(OrderDeliveredEvent{BinID: &bin, DeliveryNode: "SYN-WIN", FromNotice: true})
		if len(*alarms) != 0 {
			t.Errorf("the fallback checked the no-screen window, whose seat holds nothing: %+v", *alarms)
		}
	})
}

// assertBoundAt fails unless bin is bound at the window of process want ("A"
// or "B") and not at the other's.
func assertBoundAt(t *testing.T, eng *Engine, bin int64, want string, winA, winB int64) {
	t.Helper()
	held := func(id int64) bool {
		rt := runtimeOf(t, eng, id)
		return rt.ActiveBinID != nil && *rt.ActiveBinID == bin
	}
	got := map[bool]string{true: "A"}[held(winA)] + map[bool]string{true: "B"}[held(winB)]
	if got != want {
		t.Errorf("bin %d is bound at the window of %q, want %q", bin, got, want)
	}
}

// claimOnlyPairedLine is a press whose back position (SYN-BACK) is named only
// as its claims' paired_core_node: the person's screen holds the front
// (SYN-FRONT), saved through the station save, and no person's position names
// the back. Both styles claim the press as an index swap, each with its own
// part, through the claim door (StyleService.UpsertClaim), so a changeover
// between them swaps both positions. The from-style runs.
func claimOnlyPairedLine(t *testing.T, db *store.DB, eng *Engine) (processID, stationID, fromStyleID, toStyleID int64) {
	t.Helper()
	processID, err := db.CreateProcess("SYN-PRESS-LINE", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	stationID, err = db.CreateOperatorStation(stations.Input{ProcessID: processID, Code: "SYN-SCREEN",
		Name: "SYN-SCREEN", Enabled: true})
	testutil.MustNoErr(t, err, "screen")
	_, err = eng.stationService.SetNodes(stationID, []string{"SYN-FRONT"})
	testutil.MustNoErr(t, err, "the person's screen")
	fromStyleID, err = db.CreateStyle("SYN-FROM", "", processID)
	testutil.MustNoErr(t, err, "from style")
	toStyleID, err = db.CreateStyle("SYN-TO", "", processID)
	testutil.MustNoErr(t, err, "to style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &fromStyleID), "run the from style")
	for _, c := range []struct {
		style int64
		part  string
	}{{fromStyleID, "SYN-PART-OLD"}, {toStyleID, "SYN-PART-NEW"}} {
		_, err := eng.styleService.UpsertClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
			StyleID: c.style, CoreNodeName: "SYN-FRONT", PairedCoreNode: "SYN-BACK",
			Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeTwoRobotPressIndex,
			PayloadCode: c.part, UOPCapacity: 30, InboundSource: "SYN-EMPTIES", OutboundDestination: "SYN-MARKET",
		})
		testutil.MustNoErr(t, err, "claim of "+c.part)
	}
	return processID, stationID, fromStyleID, toStyleID
}

// TestLanding_AtAClaimOnlyPairedNode: a cart Core sets down at a press's back
// position, which only the press's claims name (claimOnlyPairedLine). The
// claim save made the back position a seat (StationService.DeriveSeats), so
// the landing binds the cart there.
//
// Scar: a cart stood at a claim's paired node and the Edge had no row to bind
// it; the landing was dropped, until a changeover START's mint made the row.
func TestLanding_AtAClaimOnlyPairedNode(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	claimOnlyPairedLine(t, db, eng)

	eng.HandleBinLanded(protocol.BinLanded{BinID: 9951, CoreNodeName: "SYN-BACK", Count: 30, Epoch: 1,
		PayloadCode: "SYN-PART-OLD", PayloadKnown: true, PlacedSeq: testPlacedSeq.Add(1)})

	seat, err := db.GetProcessNodeByCoreNodeName("SYN-BACK")
	if err != nil {
		t.Fatalf("SYN-BACK has no row: the claims name it as the press's pair, so it is a seat: %v", err)
	}
	seats, err := db.ProcessNodesHoldingBin(9951)
	testutil.MustNoErr(t, err, "the seats holding the cart")
	if len(seats) != 1 || seats[0].ID != seat.ID {
		t.Errorf("the cart is bound at %d seats, want SYN-BACK's (node %d): a landing at a claim's paired node binds",
			len(seats), seat.ID)
	}
}
