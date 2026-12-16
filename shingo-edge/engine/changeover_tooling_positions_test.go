package engine

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// ---------------------------------------------------------------------------
// THE FIRST CHANGEOVER SEES EVERY POSITION. A press position that owns no
// style_node_claims row also owns no process_nodes row until something creates
// one, and ChangeoverService.Create runs after the plan is built; the planner
// has to see the paired position on the first changeover of a marked press, not
// only on the second, after the first left the row behind. (On the sim, two
// previews minutes apart gave one action, then two, with nothing changed but
// the row's existence.)
// ---------------------------------------------------------------------------

// seedMarkedPressScenario builds a press-index cell whose PAIRED position has no
// process_nodes row, which is the shipped state of every press before its first
// changeover: demo.yaml declares the station, the Edge row is created on demand.
func seedMarkedPressScenario(t *testing.T, db *store.DB) (processID, fromStyleID, toStyleID int64) {
	t.Helper()

	processID, err := db.CreateProcess("POSITION-PRESS", "marked press", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	// ONLY the front position gets a row. PRESS-B is named by the claims and by
	// nothing else — exactly the shipped condition.
	if _, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "PRESS-A", Code: "PRESS-A", Name: "PRESS-A",
		Sequence: 1, Enabled: true,
	}); err != nil {
		t.Fatalf("create front node: %v", err)
	}

	fromStyleID, err = db.CreateStyle("POSITION-FROM", "outgoing, marks both positions", processID)
	testutil.MustNoErr(t, err, "create from style")
	toStyleID, err = db.CreateStyle("POSITION-TO", "incoming, stages", processID)
	testutil.MustNoErr(t, err, "create to style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &fromStyleID), "set active style")

	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID:             fromStyleID,
		CoreNodeName:        "PRESS-A",
		Role:                protocol.ClaimRoleProduce,
		SwapMode:            protocol.SwapModeTwoRobotPressIndex,
		PayloadCode:         "PART-OLD",
		UOPCapacity:         30,
		PairedCoreNode:      "PRESS-B",
		InboundSource:       "EMPTIES",
		OutboundDestination: "MARKET",
		ChangeoverEvacNodes: &[]string{"PRESS-A", "PRESS-B"},
	}); err != nil {
		t.Fatalf("upsert from claim: %v", err)
	}
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID:             toStyleID,
		CoreNodeName:        "PRESS-A",
		Role:                protocol.ClaimRoleProduce,
		SwapMode:            protocol.SwapModeTwoRobotPressIndex,
		PayloadCode:         "PART-OLD",
		UOPCapacity:         30,
		PairedCoreNode:      "PRESS-B",
		InboundSource:       "EMPTIES",
		OutboundDestination: "MARKET",
		InboundStaging:      "IN-STAGE",
	}); err != nil {
		t.Fatalf("upsert to claim: %v", err)
	}
	return processID, fromStyleID, toStyleID
}

// TestToolingFirstChangeoverPreviewsEveryPosition is the two-previews evidence as an
// assertion: the operator's preview must show the work the changeover will
// actually do, on the first arm as on the second.
func TestToolingFirstChangeoverPreviewsEveryPosition(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, toStyleID := seedMarkedPressScenario(t, db)
	eng := testEngine(t, db)
	coreNeverAnswers(t, eng)

	plan, err := eng.PreviewChangeoverPlan(processID, toStyleID)
	testutil.MustNoErr(t, err, "preview")
	covered := map[string]bool{}
	for _, a := range plan.Actions {
		covered[a.CoreNodeName] = true
	}
	for _, position := range []string{"PRESS-A", "PRESS-B"} {
		if !covered[position] {
			t.Errorf("preview does not cover marked position %s (covers %v).\n"+
				"A position with no process_nodes row is still a position with a bin on it. The row is "+
				"created by ChangeoverService.Create, which runs after planning — so on the "+
				"FIRST changeover of a press the paired position was silently skipped.",
				position, keysOf(covered))
		}
	}
}

// TestToolingFirstChangeoverGivesEveryPositionAnOrder is the same defect one layer
// further down, and it is the one that costs material: even where the plan
// covers a position, the applier drops its action unless the position also has a node
// TASK — and tasks are built from the diffs, which never mention an expanded
// position.
func TestToolingFirstChangeoverGivesEveryPositionAnOrder(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, toStyleID := seedMarkedPressScenario(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	coreNeverAnswers(t, eng)

	co, err := eng.StartProcessChangeover(processID, toStyleID, "test", "first changeover")
	testutil.MustNoErr(t, err, "start changeover")
	tasks, err := db.ListChangeoverNodeTasks(co.ID)
	testutil.MustNoErr(t, err, "list node tasks")
	byNode := map[string]processes.NodeTask{}
	for _, task := range tasks {
		node, err := db.GetProcessNode(task.ProcessNodeID)
		if err != nil {
			t.Fatalf("get node %d: %v", task.ProcessNodeID, err)
		}
		byNode[node.CoreNodeName] = task
	}
	for _, position := range []string{"PRESS-A", "PRESS-B"} {
		task, ok := byNode[position]
		if !ok {
			t.Errorf("marked position %s has no changeover node task (tasks exist for %v).\n"+
				"applyChangeoverPlan finds a task by node id and skips the action when there is "+
				"none, so a position with no task gets no order however well it was planned.",
				position, keysOf(byNode))
			continue
		}
		if task.NextMaterialOrderID == nil {
			t.Errorf("marked position %s got a task in state %q but no order.\n"+
				"Its bin is in the way of the setup and its replacement must hold at staging; "+
				"neither happens without a leg.", position, task.State)
		}
	}
}

// TestToolingPositionsMaterializeOnceIsIdempotent guards the obvious way to get the
// fix wrong: creating the row on every plan would duplicate process_nodes, and
// this schema has been through one duplicate-node cleanup already
// (the retired chain's boot collapse) after PLC ticks were counted three times.
func TestToolingPositionsMaterializeOnceIsIdempotent(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, toStyleID := seedMarkedPressScenario(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	coreNeverAnswers(t, eng)

	if _, err := eng.PreviewChangeoverPlan(processID, toStyleID); err != nil {
		t.Fatalf("preview: %v", err)
	}
	if _, err := eng.PreviewChangeoverPlan(processID, toStyleID); err != nil {
		t.Fatalf("second preview: %v", err)
	}
	if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", "idempotence"); err != nil {
		t.Fatalf("start changeover: %v", err)
	}

	nodes, err := db.ListProcessNodesByProcess(processID)
	testutil.MustNoErr(t, err, "list nodes")
	count := map[string]int{}
	for _, n := range nodes {
		count[n.CoreNodeName]++
	}
	for position, n := range count {
		if n != 1 {
			t.Errorf("process node %s exists %d times — position materialization must be idempotent", position, n)
		}
	}
	if count["PRESS-B"] != 1 {
		t.Errorf("PRESS-B has %d process_nodes rows after a preview, a preview and a start; want exactly 1",
			count["PRESS-B"])
	}
}

// keysOf renders a set for a failure message.
func keysOf[V any](m map[string]V) string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return strings.Join(out, ",")
}

// seedDisjointPressScenario is the shape the sim caught: the incoming style
// runs the same press on DIFFERENT nodes, and neither of the new nodes has a
// process_nodes row yet.
//
// PLN_006 is the one that matters. It is an ADD — synthesized by the cross-mode
// fan-out, named by no mark — so a fix that materialises only MARKED nodes
// leaves it exactly where N1-a left the paired node: a task, no order, and a
// hard cutover blocker.
func seedDisjointPressScenario(t *testing.T, db *store.DB) (processID, toStyleID int64) {
	t.Helper()
	processID, err := db.CreateProcess("DISJOINT-PRESS", "moves nodes", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	if _, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "OLD-A", Code: "OLD-A", Name: "OLD-A",
		Sequence: 1, Enabled: true,
	}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	fromStyleID, err := db.CreateStyle("DJ-FROM", "outgoing", processID)
	testutil.MustNoErr(t, err, "create from style")
	toStyleID, err = db.CreateStyle("DJ-TO", "incoming, elsewhere", processID)
	testutil.MustNoErr(t, err, "create to style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &fromStyleID), "set active style")

	base := processes.NodeClaimInput{
		Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeTwoRobotPressIndex,
		PayloadCode: "PART-OLD", UOPCapacity: 30,
		InboundSource: "EMPTIES", OutboundDestination: "MARKET",
	}
	from := base
	from.StyleID, from.CoreNodeName, from.PairedCoreNode = fromStyleID, "OLD-A", "OLD-B"
	from.ChangeoverEvacNodes = &[]string{"OLD-A", "OLD-B"}
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, from); err != nil {
		t.Fatalf("upsert from claim: %v", err)
	}
	to := base
	to.StyleID, to.CoreNodeName, to.PairedCoreNode = toStyleID, "NEW-A", "NEW-B"
	to.InboundStaging = "IN-STAGE"
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, to); err != nil {
		t.Fatalf("upsert to claim: %v", err)
	}
	return processID, toStyleID
}

// TestDisjointChangeoverGivesEveryTouchedNodeAnOrder: the plan touches more
// nodes than a MARK names, and every one of them gets an order.
//
// An Add exists because the cross-mode pass synthesized it, so nothing about it
// is marked — but it still has to be planned, and a node with no row at plan
// time gets no action, then a task with no order, then a cutover it blocks.
func TestDisjointChangeoverGivesEveryTouchedNodeAnOrder(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, toStyleID := seedDisjointPressScenario(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	coreNeverAnswers(t, eng)

	co, err := eng.StartProcessChangeover(processID, toStyleID, "test", "disjoint")
	testutil.MustNoErr(t, err, "start changeover")
	tasks, err := db.ListChangeoverNodeTasks(co.ID)
	testutil.MustNoErr(t, err, "list tasks")
	got := map[string]processes.NodeTask{}
	for _, task := range tasks {
		node, err := db.GetProcessNode(task.ProcessNodeID)
		testutil.MustNoErr(t, err, "get node")
		got[node.CoreNodeName] = task
	}
	for _, node := range []string{"OLD-A", "OLD-B", "NEW-A", "NEW-B"} {
		task, ok := got[node]
		if !ok {
			t.Errorf("no task for %s (tasks: %v)", node, keysOf(got))
			continue
		}
		if task.NextMaterialOrderID == nil && task.OldMaterialReleaseOrderID == nil {
			t.Errorf("%s got a task in state %q and no order at all.\n"+
				"Every node this changeover touches must be planned on the FIRST arm — an Add is "+
				"named by no mark, so a fix scoped to marked nodes leaves it blocking the cutover "+
				"with nothing to do.", node, task.State)
		}
	}
}

// TestStart_AVacantClaimOnlyBackPosition: the press of claimOnlyPairedLine,
// its front holding a cart and its back vacant by Core's record, changed over
// twice, each START cancelled before the next. The plan reads each position
// from its row and Core's record (nodeStateAt). The claim save made the back
// a seat (StationService.DeriveSeats), so both STARTs plan the front's swap
// and an add at the vacant back.
//
// Scar: the first START found no row for the back, could not answer for it,
// and planned the press as one swap at the front; only its mint gave the back
// a row, so a second START planned differently from the first.
func TestStart_AVacantClaimOnlyBackPosition(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	coreNeverAnswers(t, eng)
	processID, _, _, toStyleID := claimOnlyPairedLine(t, db, eng)
	eng.SetPayloadBinTypes([]protocol.PayloadBinTypeInfo{{PayloadCode: "SYN-PART-OLD", BinTypeCode: "SYN-TOTE"},
		{PayloadCode: "SYN-PART-NEW", BinTypeCode: "SYN-TOTE"}})
	eng.SetCoreNodes([]protocol.NodeInfo{{Name: "SYN-FRONT"}, {Name: "SYN-BACK"}}, false)
	eng.binWatchSource = eng.stationService.WatchedBinNodes
	testutil.MustNoErr(t, pushBins(eng, protocol.NodeBinsRow{Node: "SYN-FRONT", Occupied: true},
		protocol.NodeBinsRow{Node: "SYN-BACK"}), "Core's record")

	for i, want := range []string{"SYN-BACK=add SYN-FRONT=swap", "SYN-BACK=add SYN-FRONT=swap"} {
		co, err := eng.StartProcessChangeover(processID, toStyleID, "test", "")
		testutil.MustNoErr(t, err, "start")
		tasks, err := db.ListChangeoverNodeTasks(co.ID)
		testutil.MustNoErr(t, err, "the start's tasks")
		var got []string
		for _, task := range tasks {
			node, err := db.GetProcessNode(task.ProcessNodeID)
			testutil.MustNoErr(t, err, "the task's node")
			got = append(got, node.CoreNodeName+"="+task.Situation)
		}
		slices.Sort(got)
		if strings.Join(got, " ") != want {
			t.Errorf("START %d plans %v, want %s", i+1, got, want)
		}
		testutil.MustNoErr(t, eng.CancelProcessChangeover(processID), "cancel")
	}
}

// TestStart_AnOccupiedClaimOnlyBackPosition: the press of claimOnlyPairedLine
// with a cart set down at each position by Core's record and one landed at
// the back, changed over to a part on another carrier type, so each position
// gets its own trip. The claim save made the back a seat, so the landing
// bound the cart there, and START plans the back as it plans a back position
// a person put on the screen: a swap, with the cart it lifts on record.
//
// Scar: the landing at the back was dropped, START's mint made a row with no
// cart, and the trip lifted a cart the Edge had never recorded.
func TestStart_AnOccupiedClaimOnlyBackPosition(t *testing.T) {
	t.Parallel()
	want := "SYN-BACK=swap bin=9991 trips to SYN-BACK; SYN-FRONT=swap bin=0 trips to SYN-FRONT"
	for _, onScreen := range []bool{false, true} {
		db := testEngineDB(t)
		eng := testEngine(t, db)
		eng.wireEventHandlers()
		coreNeverAnswers(t, eng)
		processID, stationID, _, toStyleID := claimOnlyPairedLine(t, db, eng)
		if onScreen {
			_, err := eng.stationService.SetNodes(stationID, []string{"SYN-FRONT", "SYN-BACK"})
			testutil.MustNoErr(t, err, "the back on the screen too")
		}
		eng.SetPayloadBinTypes([]protocol.PayloadBinTypeInfo{{PayloadCode: "SYN-PART-OLD", BinTypeCode: "SYN-TOTE"},
			{PayloadCode: "SYN-PART-NEW", BinTypeCode: "SYN-CART"}})
		eng.SetCoreNodes([]protocol.NodeInfo{{Name: "SYN-FRONT"}, {Name: "SYN-BACK"}}, false)
		eng.binWatchSource = eng.stationService.WatchedBinNodes
		testutil.MustNoErr(t, pushBins(eng, protocol.NodeBinsRow{Node: "SYN-FRONT", Occupied: true},
			protocol.NodeBinsRow{Node: "SYN-BACK", Occupied: true}), "Core's record")
		eng.HandleBinLanded(protocol.BinLanded{BinID: 9991, CoreNodeName: "SYN-BACK", Count: 30, Epoch: 1,
			PayloadCode: "SYN-PART-OLD", PayloadKnown: true, PlacedSeq: testPlacedSeq.Add(1)})

		co, err := eng.StartProcessChangeover(processID, toStyleID, "test", "")
		testutil.MustNoErr(t, err, "start")
		tasks, err := db.ListChangeoverNodeTasks(co.ID)
		testutil.MustNoErr(t, err, "the start's tasks")
		var got []string
		for _, task := range tasks {
			node, err := db.GetProcessNode(task.ProcessNodeID)
			testutil.MustNoErr(t, err, "the task's node")
			rt, err := db.GetProcessNodeRuntime(node.ID)
			testutil.MustNoErr(t, err, "the task's runtime")
			var bin int64
			if rt.ActiveBinID != nil {
				bin = *rt.ActiveBinID
			}
			trips, err := db.ListActiveOrdersByProcessNode(node.ID)
			testutil.MustNoErr(t, err, "the task's orders")
			var to []string
			for _, o := range trips {
				to = append(to, o.DeliveryNode)
			}
			got = append(got, fmt.Sprintf("%s=%s bin=%d trips to %s", node.CoreNodeName, task.Situation, bin,
				strings.Join(to, ",")))
		}
		slices.Sort(got)
		if g := strings.Join(got, "; "); g != want {
			t.Errorf("back on a screen %v: START plans %s, want %s", onScreen, g, want)
		}
	}
}

// TestStart_TheSeatItTouchesReadsAsAPosition: the press of
// claimOnlyPairedLine, its back a derived seat, changed over. START plans the
// back on the seat's own row, and from START on the row reads as a position
// on no screen, as the row a START's mint has always left: the pages after a
// START show what they showed.
func TestStart_TheSeatItTouchesReadsAsAPosition(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	coreNeverAnswers(t, eng)
	processID, _, _, toStyleID := claimOnlyPairedLine(t, db, eng)
	eng.SetPayloadBinTypes([]protocol.PayloadBinTypeInfo{{PayloadCode: "SYN-PART-OLD", BinTypeCode: "SYN-TOTE"},
		{PayloadCode: "SYN-PART-NEW", BinTypeCode: "SYN-TOTE"}})
	eng.SetCoreNodes([]protocol.NodeInfo{{Name: "SYN-FRONT"}, {Name: "SYN-BACK"}}, false)
	eng.binWatchSource = eng.stationService.WatchedBinNodes
	testutil.MustNoErr(t, pushBins(eng, protocol.NodeBinsRow{Node: "SYN-FRONT", Occupied: true},
		protocol.NodeBinsRow{Node: "SYN-BACK"}), "Core's record")
	seat, err := db.GetProcessNodeByCoreNodeName("SYN-BACK")
	testutil.MustNoErr(t, err, "the back's seat")

	_, err = eng.StartProcessChangeover(processID, toStyleID, "test", "")
	testutil.MustNoErr(t, err, "start")
	back, err := db.GetProcessNodeByCoreNodeName("SYN-BACK")
	testutil.MustNoErr(t, err, "the back's row after START")
	if back.ID != seat.ID || back.Derived || back.OperatorStationID != nil {
		t.Errorf("after START the back is node %d derived %v on screen %v; want the seat's row %d, a position "+
			"on no screen, as a START's mint leaves", back.ID, back.Derived, back.OperatorStationID != nil, seat.ID)
	}
}
