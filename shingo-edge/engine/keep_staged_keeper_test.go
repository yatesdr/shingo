package engine

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// THE KEEPER: one decision for a keep-staged spot (decideSpot), asked by the
// sweep, by a lift at the spot and by an order's end. Most tests seed a keep-staged
// consume cell whose swap leg sits in the runtime slot still acquiring
// (queued), and a bare spot.

func holdingSwap(t *testing.T, db *store.DB, nodeID int64) {
	t.Helper()
	claim := keeperClaimByID(t, db, nodeID)
	a, _ := BuildTwoRobotSwapSteps(claim)
	leg := mkSwapLeg(t, db, nodeID, "floor-swap", a, "")
	testutil.MustNoErr(t, db.UpdateOrderStatus(leg.ID, string(protocol.StatusQueued)), "queued")
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, &leg.ID, nil), "slot")
}

func keeperClaimByID(t *testing.T, db *store.DB, nodeID int64) *processes.NodeClaim {
	t.Helper()
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "node")
	return requestedClaimAtNode(db, node)
}

// refillEnd is how endedRefill ends a refill, through the order manager, as
// its end comes at the plant.
type refillEnd string

const (
	endByPerson      refillEnd = "cancelled by a person" // the Orders page's cancel
	endFailedReply   refillEnd = "failed by Core's reply"
	endSkippedReply  refillEnd = "skipped by Core's reply"
	endCancelledWord refillEnd = "cancelled by Core's word" // an order.update Core sent unasked
	endFailedWord    refillEnd = "failed by Core's word"
)

// endedRefill is a refill to the spot ended by how. Each end writes its hold on
// the keep-staged keeper (orders keeper_hold.go) before the end runs it.
func endedRefill(t *testing.T, eng *Engine, db *store.DB, nodeID int64, how refillEnd) {
	t.Helper()
	o, err := eng.orderMgr.CreateRetrieveOrder(orders.RetrieveSpec{Process: &nodeID, Quantity: 1,
		Delivery: ksSpot, Source: ksMarket, Payload: ksPart, AutoConfirm: true,
		Origin: orders.Attached("floor-prior")})
	testutil.MustNoErr(t, err, "prior refill")
	want := protocol.StatusCancelled
	switch how {
	case endByPerson:
		err = eng.orderMgr.CancelOrderByPerson(o.ID, "Pat")
	case endFailedReply:
		want, err = protocol.StatusFailed, eng.orderMgr.HandleDispatchReply(o.UUID, orders.ReplyError, "", "", "no route")
	case endSkippedReply:
		want, err = protocol.StatusSkipped, eng.orderMgr.HandleDispatchReply(o.UUID, orders.ReplySkipped, "", "", "no source bin")
	case endCancelledWord, endFailedWord:
		if how == endFailedWord {
			want = protocol.StatusFailed
		}
		testutil.MustNoErr(t, eng.orderMgr.ApplyCoreWord(o.UUID, orders.CoreWord{Status: protocol.StatusInTransit, Version: 1}),
			"Core's word: in transit")
		err = eng.orderMgr.ApplyCoreWord(o.UUID, orders.CoreWord{Status: want, Version: 2, Detail: "fleet stop"})
	default:
		t.Fatalf("endedRefill: no door ends a refill %s", how)
	}
	testutil.MustNoErr(t, err, "end the refill")
	if got, err := db.GetOrder(o.ID); err != nil || got.Status != want {
		t.Fatalf("the refill reads %+v (%v), want it %s", got, err, want)
	}
}

func keeperCell(t *testing.T) (*Engine, *store.DB, int64) {
	t.Helper()
	eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
		map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}, ksSpot: {}})
	return eng, db, nodeID
}

// A refill that ended failed, skipped or cancelled is not re-created at once:
// a failure, a skip or Core's own cancel holds the keeper for its retry
// (domain.KeeperRetry), and a person's cancel until a person restarts it (at
// SPR, five cancels drew five identical re-creations). REQUEST restarts it.
// The engine is wired as at a plant, so the end runs the keeper at once
// (kickKeepSpot): the hold is written before it.
func TestKeepStagedKeeper_EndedRefillIsNotRecreated(t *testing.T) {
	t.Parallel()
	for _, ended := range []refillEnd{endFailedReply, endSkippedReply, endByPerson, endCancelledWord, endFailedWord} {
		t.Run(string(ended), func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID := keeperCell(t)
			eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
			eng.wireEventHandlers()
			holdingSwap(t, db, nodeID)
			endedRefill(t, eng, db, nodeID, ended)
			for i := 0; i < 5; i++ {
				eng.sweepCellLevels()
			}
			if got := readSpotOrders(t, db, nodeID); got.refills != 0 {
				t.Fatalf("the keeper re-created %d refill(s) after one ended %s", got.refills, ended)
			}
		})
	}
}

// SPR ALN_011: the swap was planned before keep-staged was switched on: it
// fetches its own carrier and drops it on the spot as its staging stop, and a
// wrong bin stands there. Nothing is ordered while a live leg still drops onto
// the spot (a return of the standing bin plus two refills would queue behind
// the swap's own carrier, and the swap behind the bin).
func TestKeepStagedKeeper_SwapThatDropsOnTheSpotOrdersNothing(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
		map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart},
			ksSpot: {Occupied: true, PayloadCode: "SOMETHING-ELSE", BinID: 150}})
	claim := keeperClaimByID(t, db, nodeID)
	planned := *claim
	planned.KeepStagedNode = "" // planned before the flag
	a, _ := BuildTwoRobotSwapSteps(&planned)
	leg := mkSwapLeg(t, db, nodeID, "pre-flag-swap", a, "")
	testutil.MustNoErr(t, db.UpdateOrderStatus(leg.ID, string(protocol.StatusQueued)), "queued")
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, &leg.ID, nil), "slot")

	for i := 0; i < 3; i++ {
		eng.sweepCellLevels()
	}
	got := readSpotOrders(t, db, nodeID)
	if got.refills != 0 || got.returns != 0 {
		t.Fatalf("refills=%d returns=%d, want 0 and 0: the swap drops onto the spot itself", got.refills, got.returns)
	}
}

// A tool change takes the entering style's kept spare as its incoming bin:
// its leg lifts the spare off the spot and holds it there until Tooling
// done, then sets it down on the line. The spot reads empty from the lift
// on, while the robot still stands on it with the bin: the keeper orders the
// next spare once the leg has moved it to the line, never while it holds
// there, or a second bin comes to the node.
func TestKeepStagedKeeper_ALegHoldingTheLiftedSpareOrdersNothing(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
		map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart}})
	steps := buildToolingEvacSteps(toolChangeTrip{position: ksLine, from: &processes.NodeClaim{CoreNodeName: ksLine, OutboundDestination: ksDest},
		to: keeperClaimByID(t, db, nodeID), holdAt: ksSpot})
	if !holdsOnSpot(steps, ksSpot) {
		t.Fatalf("the tool change's leg %+v does not lift the spare and hold it on the spot: the fixture is wrong", steps)
	}
	leg := mkSwapLeg(t, db, nodeID, "tool-change-leg", steps, "")
	testutil.MustNoErr(t, db.UpdateOrderStatus(leg.ID, string(protocol.StatusQueued)), "queued")
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, &leg.ID, nil), "slot")

	for i := 0; i < 3; i++ {
		eng.sweepCellLevels()
	}
	if got := readSpotOrders(t, db, nodeID); got.refills != 0 || got.returns != 0 {
		t.Fatalf("refills=%d returns=%d while the leg holds the spare on the spot, want 0 and 0", got.refills, got.returns)
	}
}

func TestKeepStagedKeeper_ARefillOnItsWaySuppresses(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := keeperCell(t)
	holdingSwap(t, db, nodeID)
	_, err := eng.orderMgr.CreateRetrieveOrder(orders.RetrieveSpec{Process: &nodeID, Quantity: 1,
		Delivery: ksSpot, Source: ksMarket, Payload: ksPart, AutoConfirm: true,
		Origin: orders.Attached("floor-coming")})
	testutil.MustNoErr(t, err, "refill on its way")
	eng.sweepCellLevels()
	if got := readSpotOrders(t, db, nodeID); got.refills != 1 {
		t.Fatalf("refills = %d, want only the one already on its way", got.refills)
	}
}

// An idle keep-staged line with a bare spot is topped up: the keeper runs on
// the sweep whether or not a swap is in flight, and orders exactly one.
func TestKeepStagedKeeper_IdleBareSpotGetsOneRefill(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := keeperCell(t)
	for i := 0; i < 3; i++ {
		eng.sweepCellLevels()
	}
	if got := readSpotOrders(t, db, nodeID); got.refills != 1 {
		t.Fatalf("refills = %d on an idle bare spot after three sweeps, want exactly 1", got.refills)
	}
}

// Whoever holds the cell's prime lock decides the cell now, and a keeper pass
// started in that moment does not decide beside it: turned away, it is marked
// and run once the cell is free (drainKeeperMarks), from the rows the holder
// wrote. Here the test holds the lock and writes two refills while the pass
// starts: the pass, whether turned away and run by the drain or run after the
// holder let go, finds both coming and adds nothing. Without the lock the
// keeper reads nothing coming and adds its own.
func TestKeepStagedKeeper_RequestAndKeeperTogetherCreateOnce(t *testing.T) {
	t.Parallel()
	eng, db, nodeID := keeperCell(t)
	holdingSwap(t, db, nodeID)
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "node")
	claim := keeperClaimByID(t, db, nodeID)
	mu := eng.primeNodeLock(claim)
	mu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		eng.keepSpot(node, claim, keeperSweep)
	}()
	eng.refillSpot(node, claim, 2, orders.Attached("floor-request"))
	mu.Unlock()
	<-done
	eng.drainKeeperMarks()

	if got := readSpotOrders(t, db, nodeID); got.refills != 2 {
		t.Fatalf("refills = %d, want the request's 2 and nothing from the keeper", got.refills)
	}
}

// A changeover start aborts the keep-staged line's waiting swap and the refill
// coming to its spot while it holds the line's prime lock. The refill's
// completion cascade is delivered on the start's own goroutine and kicks the
// keeper; the keeper must not wait for a lock its caller holds.
func TestKeepStagedKeeper_StartAbortingTheCellDoesNotWaitOnItself(t *testing.T) {
	t.Parallel()
	fx := seedKeepStagedChangeover(t,
		[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
		[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
		map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"}, "SPOT": {}})
	// The production emitter: an abort's completion cascade runs in the caller.
	fx.eng.orderMgr = orders.NewManager(fx.db, &orderEmitter{bus: fx.eng.Events}, "test.station")
	nodeID := fx.nodeIDs["L1"]
	// The refill is the older row, so the start aborts it first, while the swap
	// still holds the line's slot and the keeper goes as far as the lock.
	_, err := fx.eng.orderMgr.CreateRetrieveOrder(orders.RetrieveSpec{Process: &nodeID, Quantity: 1,
		Delivery: "SPOT", Source: "SRC-OLD", Payload: "PART-OLD", AutoConfirm: true,
		Origin: orders.Attached("floor-start")})
	testutil.MustNoErr(t, err, "refill coming")
	holdingSwap(t, fx.db, nodeID)

	// The start runs on the test's own goroutine, with no clock of its own; its
	// return is the answer, not its time (under -race a start that waits on
	// nothing has taken 32 s). A start that waits on its own lock never
	// returns, and go test -timeout fails it with every goroutine's stack.
	_, err = fx.eng.StartProcessChangeover(fx.processID, fx.toStyleID, "test", "keep-staged")
	testutil.MustNoErr(t, err, "start")
}

// A produce refill is an empty-in. Edge writes it as retrieve with
// retrieve_empty set; Core promotes it to retrieve_empty and its projection
// overwrites the row's order_type. Under either spelling it is a refill: it is
// counted as coming, so the keeper adds nothing while two are on their way, and
// it does not work the cell, so the level keeper still asks for the swap.
func TestKeepStagedKeeper_ProduceRefillsUnderCoresSpelling(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, claim := keepStagedCell(t, protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot,
		map[string]protocol.NodeBinInfo{ksLine: {Occupied: true}, ksSpot: {}})
	holdingSwap(t, db, nodeID)
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "node")
	eng.refillSpot(node, claim, 2, orders.Attached("produce-request"))
	_, err = db.DB.Exec(`UPDATE orders SET order_type=? WHERE delivery_node=?`, string(protocol.OrderTypeRetrieveEmpty), ksSpot)
	testutil.MustNoErr(t, err, "Core's spelling")

	rows, err := db.ListActiveOrdersByProcessNode(nodeID)
	testutil.MustNoErr(t, err, "rows")
	for i := range rows {
		if rows[i].DeliveryNode == ksSpot && worksTheCell(&rows[i], claim) {
			t.Fatalf("refill %d (%s) works the cell: the level keeper would never ask for the swap", rows[i].ID, rows[i].OrderType)
		}
	}
	for i := 0; i < 3; i++ {
		eng.sweepCellLevels()
	}
	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COUNT(*) FROM orders WHERE delivery_node=?`, ksSpot).Scan(&n), "count")
	if n != 2 {
		t.Fatalf("orders to the spot = %d after three sweeps, want the 2 already coming", n)
	}
}

// THE KEEPER DECIDES FROM THE BINS TABLE (site 3 of the reads), and a refill
// whose row has ended while Core's read still has it inbound is still coming:
// the table is pushed a moment after an order ends, so for that moment the
// read shows the spot bare while the line's rows show the refill confirmed.
// Counted by the read's own inbound list, no second refill is ordered behind
// it; with the read no longer holding it inbound, the bare spot is refilled.
// A table that may not be decided from orders nothing.
func TestKeepStagedKeeper_DecidesFromTheTable(t *testing.T) {
	t.Parallel()
	landedRefill := func(t *testing.T, eng *Engine, db *store.DB, nodeID int64) string {
		t.Helper()
		o, err := eng.orderMgr.CreateRetrieveOrder(orders.RetrieveSpec{Process: &nodeID, Quantity: 1,
			Delivery: ksSpot, Source: ksMarket, Payload: ksPart, AutoConfirm: true,
			Origin: orders.Attached("floor-landed")})
		testutil.MustNoErr(t, err, "refill")
		testutil.MustNoErr(t, db.UpdateOrderStatus(o.ID, string(protocol.StatusConfirmed)), "the refill landed")
		return o.UUID
	}
	line := protocol.NodeBinsRow{Node: ksLine, Occupied: true, PayloadCode: ksPart, Stocked: true}

	t.Run("a landed refill the read still has inbound", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID := keeperCell(t)
		coreNeverAnswers(t, eng)
		uuid := landedRefill(t, eng, db, nodeID)
		holdActableBins(t, eng, line, protocol.NodeBinsRow{Node: ksSpot,
			Inbound: []protocol.NodeBinsInbound{{OrderUUID: uuid}}})
		eng.sweepCellLevels()
		if got := readSpotOrders(t, db, nodeID); got.refills != 0 {
			t.Fatalf("refills = %d behind a refill Core still has inbound, want 0", got.refills)
		}
		// The next read: the refill stands on the spot, and it is the spare.
		holdActableBins(t, eng, line, protocol.NodeBinsRow{Node: ksSpot, Occupied: true, PayloadCode: ksPart, Stocked: true})
		eng.sweepCellLevels()
		if got := readSpotOrders(t, db, nodeID); got.refills != 0 {
			t.Fatalf("refills = %d with the spare standing, want 0", got.refills)
		}
	})
	t.Run("a landed refill the read no longer has inbound", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID := keeperCell(t)
		coreNeverAnswers(t, eng)
		landedRefill(t, eng, db, nodeID)
		holdActableBins(t, eng, line, protocol.NodeBinsRow{Node: ksSpot})
		eng.sweepCellLevels()
		if got := readSpotOrders(t, db, nodeID); got.refills != 1 {
			t.Fatalf("refills = %d on a bare spot nothing is coming to, want 1", got.refills)
		}
	})
	t.Run("a table that may not be decided from", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID := keeperCell(t)
		coreNeverAnswers(t, eng)
		eng.feeds.now = func() time.Time { return time.Now().Add(ActableAckWithin + time.Second) }
		eng.sweepCellLevels()
		if got := readSpotOrders(t, db, nodeID); got.refills != 0 {
			t.Fatalf("refills = %d from a table not actable, want 0", got.refills)
		}
	})
}
