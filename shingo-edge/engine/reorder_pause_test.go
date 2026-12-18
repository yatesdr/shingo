package engine

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// reorder_pause_test.go — what ends an order at an armed position, and whether
// the sweep asks again at once: the writers of auto-reorder's hold (a retry
// for a cancel Core sends or a failure, a person's for a person's cancel, an
// idle hold for an old Core's abandon), and the ends that hold nothing (a
// skip, the Edge's own aborts).

// sweptOrder is the order the first sweep of a keeperFixture cell at 0 asks.
func sweptOrder(t *testing.T, eng *Engine) *storeorders.Order {
	t.Helper()
	eng.sweepCellLevels()
	if got := countOrders(t, eng.db); got != 1 {
		t.Fatalf("first sweep minted %d orders, want 1", got)
	}
	var id int64
	testutil.MustNoErr(t, eng.db.DB.QueryRow(`SELECT id FROM orders`).Scan(&id), "read order id")
	o, err := eng.db.GetOrder(id)
	testutil.MustNoErr(t, err, "read the order")
	return o
}

// TestReask_AfterEachKindOfEnd: an armed cell at 0 is asked for, the order
// ends, and the next sweep re-asks unless the end held the position, and the
// row says who held it.
func TestReask_AfterEachKindOfEnd(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, eng *Engine, o *storeorders.Order)
		hold domain.KeeperHold
		by   string
	}{
		{name: "Core cancels it", hold: domain.HoldRetry, by: "Core", end: func(t *testing.T, eng *Engine, o *storeorders.Order) {
			testutil.MustNoErr(t, eng.orderMgr.HandleDispatchReply(o.UUID, orders.ReplyCancelled, "", "", "fleet refused the order"), "Core cancels")
		}},
		{name: "an old Core abandons it", hold: domain.HoldIdle, by: "Core", end: func(t *testing.T, eng *Engine, o *storeorders.Order) {
			testutil.MustNoErr(t, eng.orderMgr.HandleDispatchReply(o.UUID, orders.ReplyCancelled, "", "",
				"abandoned: stuck in dispatched past 1h0m0s"), "Core abandons")
		}},
		{name: "it fails", hold: domain.HoldRetry, by: "Core", end: func(t *testing.T, eng *Engine, o *storeorders.Order) {
			testutil.MustNoErr(t, eng.orderMgr.HandleDispatchReply(o.UUID, orders.ReplyError, "", "", "no route"), "Core fails it")
		}},
		{name: "a person cancels it on the Orders page", hold: domain.HoldPerson, by: "Pat", end: func(t *testing.T, eng *Engine, o *storeorders.Order) {
			testutil.MustNoErr(t, eng.orderMgr.CancelOrderByPerson(o.ID, "Pat"), "a person cancels")
		}},
		{name: "the Edge aborts it for a changeover", end: func(t *testing.T, eng *Engine, o *storeorders.Order) {
			testutil.MustNoErr(t, eng.orderMgr.CancelOrderWithReason(o.ID, "cancelled at changeover start"), "the Edge aborts")
		}},
		{name: "Core skips it", end: func(t *testing.T, eng *Engine, o *storeorders.Order) {
			testutil.MustNoErr(t, eng.orderMgr.HandleDispatchReply(o.UUID, orders.ReplySkipped, "", "", "no source bin"), "Core skips")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, claimID := keeperFixture(t)
			setLevel(t, db, nodeID, claimID, 0)
			o := sweptOrder(t, eng)
			tc.end(t, eng, o)

			eng.sweepCellLevels()
			want := 2
			if tc.hold != "" {
				want = 1
			}
			if got := countOrders(t, db); got != want {
				t.Fatalf("orders after the end and one sweep = %d, want %d", got, want)
			}
			rt, err := db.GetProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "read the runtime row")
			if rt.AutoReorder.Held != tc.hold || rt.AutoReorder.By != tc.by {
				t.Errorf("the position holds %q by %q, want %q by %q", rt.AutoReorder.Held, rt.AutoReorder.By, tc.hold, tc.by)
			}
		})
	}
}

// TestCoreCancel_AnAbandonedSwapEndsOff: an old Core gives up on one leg of a
// swap ("abandoned: ...") and cancels its partner in the same call stack
// ("coordinated swap ..."), which is a retry by its words. The position ends
// idle whichever arrives first: the rank keeps the retry from stepping it
// down.
func TestCoreCancel_AnAbandonedSwapEndsOff(t *testing.T) {
	t.Parallel()
	const abandoned = "abandoned: operator-gated staging past 4h0m0s"
	const partner = "coordinated swap evac (order 1) cancelled; cancelling supply so it cannot drop onto an un-cleared line"
	for _, tc := range []struct {
		name  string
		order [2]string
	}{
		{name: "the abandon first, as Core sends it", order: [2]string{abandoned, partner}},
		{name: "the partner's first", order: [2]string{partner, abandoned}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, _ := keeperFixture(t)
			for i, reason := range tc.order {
				id, err := db.CreateOrder("swap-leg-"+string(rune('a'+i)), orders.TypeRetrieve, &nodeID, false, 1,
					"ALN_003", "", "SYN_MARKET", protocol.Height{}, false, "PANEL-B", "", "")
				testutil.MustNoErr(t, err, "create a leg")
				testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(orders.StatusStaged)), "stage the leg")
				o, err := db.GetOrder(id)
				testutil.MustNoErr(t, err, "read the leg")
				testutil.MustNoErr(t, eng.orderMgr.HandleDispatchReply(o.UUID, orders.ReplyCancelled, "", "", reason), "Core cancels a leg")
			}
			rt, err := db.GetProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "read the runtime row")
			if rt.AutoReorder.Held != domain.HoldIdle {
				t.Fatalf("after both cancels the position holds %q, want idle", rt.AutoReorder.Held)
			}
		})
	}
}

// TestGo_ARequestEndsEveryHoldButTheLines: a person's REQUEST restarts
// auto-reorder at its position (processes.RestartKeepers): it ends every kind
// of hold on the row, a person's included, and stamps the restart. It does
// not turn the line's switch on. The sweep's own ask is not a restart.
func TestGo_ARequestEndsEveryHoldButTheLines(t *testing.T) {
	t.Parallel()
	for _, held := range domain.KeeperHolds {
		t.Run(string(held), func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, claimID := keeperFixture(t)
			setLevel(t, db, nodeID, claimID, 0)
			holdAt(t, eng, nodeID, domain.KeeperAutoReorder, held, time.Now(), "fixture")
			before := time.Now().Add(-time.Second)
			if _, err := eng.RequestNodeMaterial(nodeID, 1); err != nil {
				t.Fatalf("REQUEST: %v", err)
			}
			rt, err := db.GetProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "read the runtime row")
			if rt.AutoReorder.Held != domain.HoldNone {
				t.Errorf("after REQUEST the position holds %q, want none", rt.AutoReorder.Held)
			}
			if rt.AutoReorder.RestartedAt.Before(before) {
				t.Errorf("REQUEST stamped the restart at %v, want at or after %v", rt.AutoReorder.RestartedAt, before)
			}
		})
	}

	t.Run("the line switched off", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID, claimID := keeperFixture(t)
		setLevel(t, db, nodeID, claimID, 0)
		node, err := db.GetProcessNode(nodeID)
		testutil.MustNoErr(t, err, "read the node")
		testutil.MustNoErr(t, processes.FlipAutoReorder(db.DB, node.ProcessID, false, "LINE-OPS", domain.FlipFromProcesses,
			time.Now()), "switch the line off")
		if _, err := eng.RequestNodeMaterial(nodeID, 1); err != nil {
			t.Fatalf("REQUEST: %v", err)
		}
		p, err := db.GetProcess(node.ProcessID)
		testutil.MustNoErr(t, err, "read the process")
		if p.AutoReorderOff() == nil {
			t.Error("a REQUEST turned the line's switch on; only the switch does")
		}
	})

	t.Run("the sweep's ask", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID, claimID := keeperFixture(t)
		setLevel(t, db, nodeID, claimID, 0)
		holdAt(t, eng, nodeID, domain.KeeperAutoReorder, domain.HoldRetry, time.Now().Add(-domain.KeeperRetry-time.Minute),
			"a retry run out")
		eng.sweepCellLevels()
		rt, err := db.GetProcessNodeRuntime(nodeID)
		testutil.MustNoErr(t, err, "read the runtime row")
		if !rt.AutoReorder.RestartedAt.IsZero() || rt.AutoReorder.Held != domain.HoldRetry {
			t.Errorf("the sweep's ask restarted auto-reorder (at %v, hold %q); only a person's REQUEST does",
				rt.AutoReorder.RestartedAt, rt.AutoReorder.Held)
		}
	})
}

// TestGo_TurningAutoReorderOnInProcesses: a save that turns a claim's
// auto-reorder on restarts the keeper at its position (ends its hold, stamps
// the restart); a save that leaves it on writes nothing.
func TestGo_TurningAutoReorderOnInProcesses(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, claimID := keeperFixture(t)
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "read the node")
	_, err = db.DB.Exec(`UPDATE style_node_claims SET auto_reorder=0 WHERE id=?`, claimID)
	testutil.MustNoErr(t, err, "turn the claim off")
	// Arming needs the line's counter (TestArming_ProcessesRefusesTurningItOnWithNoCounter).
	_, err = db.DB.Exec(`UPDATE processes SET counter_plc_name='PLC1', counter_tag_name='COUNT', counter_enabled=1 WHERE id=?`, node.ProcessID)
	testutil.MustNoErr(t, err, "give the line a counter")

	save := func(on bool) {
		t.Helper()
		claim, err := db.GetStyleNodeClaim(claimID)
		testutil.MustNoErr(t, err, "read the claim")
		cell := domain.Collapse(*claim)
		cell.Advanced = domain.AdvancedOf(claim)
		cell.Advanced.AutoReorder = on
		fp, err := eng.FlowFingerprint(node.ProcessID, claim.StyleID)
		testutil.MustNoErr(t, err, "fingerprint")
		_, err = eng.SaveFlow(node.ProcessID, FlowSaveRequest{
			ToStyleID: claim.StyleID, Fingerprint: fp, Source: domain.ClaimSourceAdmin, CalledBy: "test",
			Cells: []domain.FlowCell{cell},
		})
		testutil.MustNoErr(t, err, "save the flow")
	}

	holdAt(t, eng, nodeID, domain.KeeperAutoReorder, domain.HoldPerson, time.Now(), "fixture")
	save(true)
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read the runtime row")
	if rt.AutoReorder.Held != domain.HoldNone || rt.AutoReorder.RestartedAt.IsZero() {
		t.Fatalf("turning auto-reorder on left hold %q, restart %v; want ended and stamped", rt.AutoReorder.Held,
			rt.AutoReorder.RestartedAt)
	}

	holdAt(t, eng, nodeID, domain.KeeperAutoReorder, domain.HoldRetry, time.Now(), "again")
	save(true)
	rt, err = db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read the runtime row")
	if rt.AutoReorder.Held != domain.HoldRetry {
		t.Errorf("a save that left auto-reorder on ended the retry (hold %q)", rt.AutoReorder.Held)
	}
}

// TestArming_TheSweepDoesNotAskOnACountThatCannotBeTheClaims: a breached,
// armed cell whose count cannot be its claim's (produce past two packs,
// consume past one) is not asked for; at two packs, or a negative consume
// count, it is.
func TestArming_TheSweepDoesNotAskOnACountThatCannotBeTheClaims(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	f := seedWalkerProcess(t, db, "ARMING", []walkerNode{
		{Suffix: "PTWO", Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeSingleRobot,
			PayloadCode: "ARM-P1", Capacity: 100, AutoReorder: true, Remaining: 200},
		{Suffix: "POVER", Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeSingleRobot,
			PayloadCode: "ARM-P2", Capacity: 100, AutoReorder: true, Remaining: 201},
		{Suffix: "CNEG", Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSingleRobot,
			PayloadCode: "ARM-C1", Capacity: 100, ReorderPoint: 25, AutoReorder: true, Remaining: -1650},
		{Suffix: "COVER", Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSingleRobot,
			PayloadCode: "ARM-C2", Capacity: 100, ReorderPoint: 120, AutoReorder: true, Remaining: 101},
	})
	eng := testEngine(t, db)
	bridgeCore(t, eng, headOccupancyStub(t, false).URL)
	holdPlaces(t, eng, everyAs(false))

	proc, err := db.GetProcess(f.ProcessID)
	testutil.MustNoErr(t, err, "get process")
	eng.sweepProcessLevels(proc)

	assertSet(t, "nodes asked for", askedNodes(t, db, f), []string{"CNEG", "PTWO"})
}
