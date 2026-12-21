package engine

import (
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

// ksWrongBin is a bin that is not the spare standing on the spot, as Core
// names it: another part, its id and its label.
var ksWrongBin = protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OTHER", BinID: 150, BinLabel: "BIN-W"}

// marketSwapLeg stores the line's two-robot swap as a REQUEST builds it with
// no spare to take (requestClaim's withoutSpot), in status and in the line's
// slot: its supply fetches from the market and sets its carrier down on the
// spot, its staging, to collect it there again. It returns the leg's id.
func marketSwapLeg(t *testing.T, db *store.DB, nodeID int64, status protocol.Status) int64 {
	t.Helper()
	supply, _ := BuildTwoRobotSwapSteps(withoutSpot(keeperClaimByID(t, db, nodeID)))
	if drops, lifts := spotSteps(supply, ksSpot); !drops || !lifts {
		t.Fatalf("fixture: the market swap %+v does not set its carrier down on %s and collect it", supply, ksSpot)
	}
	leg := mkSwapLeg(t, db, nodeID, "market-swap", supply, "")
	testutil.MustNoErr(t, db.UpdateOrderStatus(leg.ID, string(status)), string(status))
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, &leg.ID, nil), "slot")
	return leg.ID
}

// A BIN THAT IS NOT THE SPARE GOES HOME PAST THE LINE'S QUEUED SWAP, and the
// spare comes after the swap. The swap stages on the spot and Core holds it
// queued while the bin stands there (its exclusive drop), so a keeper waiting
// for its set-down would wait for good. The take-home is made while the swap
// is queued; with the bin lifted nothing is ordered while the swap is queued,
// on its way, set down or collecting its carrier again; once it has ended, one
// refill. Real rows, through the sweep's keeper pass.
//
// Scar: the keeper waited for the queued swap and the swap for the bin until a
// person moved it, 25 to 37 minutes in the sim, the board saying only that an
// order was still bringing a bin (SPR ALN_011).
func TestKeepStagedKeeper_AWrongBinGoesHomePastTheLinesQueuedSwap(t *testing.T) {
	t.Parallel()
	line := protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}
	eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
		map[string]protocol.NodeBinInfo{ksLine: line, ksSpot: ksWrongBin})
	swap := marketSwapLeg(t, db, nodeID, protocol.StatusQueued)

	eng.sweepCellLevels()
	if got := readSpotOrders(t, db, nodeID); got.returns != 1 || got.refills != 0 {
		t.Fatalf("refills=%d returns=%d with the swap queued behind the wrong bin, want its take-home and nothing coming",
			got.refills, got.returns)
	}
	sent := sentTakeHomes(t, db)[ksSpot]
	if len(sent) != 1 || sent[0].BinID != ksWrongBin.BinID {
		t.Fatalf("take-homes sent = %+v, want one naming bin %d", sent, ksWrongBin.BinID)
	}
	if note := eng.KeepStagedNote(ksLine).Note; note != "" {
		t.Errorf("board note = %q while the bin goes home, want none", note)
	}

	// The take-home lifts the bin; Core then sends the swap, which sets its
	// carrier down, collects it and goes on to the line.
	for _, step := range []struct {
		what   string
		status protocol.Status
		spot   protocol.NodeBinInfo
	}{
		{"the bin lifted, the swap still queued", protocol.StatusQueued, protocol.NodeBinInfo{}},
		{"the swap on its way", protocol.StatusDispatched, protocol.NodeBinInfo{}},
		{"the swap's carrier set down on the spot", protocol.StatusStaged,
			protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart, BinID: 151}},
		{"the swap's carrier collected again", protocol.StatusInTransit, protocol.NodeBinInfo{}},
	} {
		testutil.MustNoErr(t, db.UpdateOrderStatus(swap, string(step.status)), step.what)
		holdCoreRows(t, eng, map[string]protocol.NodeBinInfo{ksLine: line, ksSpot: step.spot}, ksSpot)
		eng.sweepCellLevels()
		if got := readSpotOrders(t, db, nodeID); got.refills != 0 {
			t.Fatalf("%s: refills = %d, want none while the swap is live", step.what, got.refills)
		}
	}
	if n := len(sentTakeHomes(t, db)[ksSpot]); n != 1 {
		t.Errorf("take-homes sent = %d by the end of the swap, want the one", n)
	}
	testutil.MustNoErr(t, db.UpdateOrderStatus(swap, string(protocol.StatusConfirmed)), "the swap ends")
	eng.sweepCellLevels()
	if got := readSpotOrders(t, db, nodeID); got.refills != 1 {
		t.Fatalf("refills = %d once the swap has ended, want 1", got.refills)
	}
}

// WHAT STILL HOLDS THE TAKE-HOME of a bin that is not the spare: a leg of the
// line past Core's queue on its way to set its carrier down on the spot (one
// not yet queued waits a pass), and a tool change holding its bin there. That
// is the fence: Core refuses a take-home of a bin an order holds, and the
// board would then send a person to move a bin a robot holds. A holding leg
// is waited for in any status: its steps say it holds, not how far it got.
func TestKeepStagedKeeper_ALegOnItsWayOrHoldingOnTheSpotHoldsTheTakeHome(t *testing.T) {
	t.Parallel()
	line := protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}
	for _, c := range []struct {
		name   string
		holds  bool // a tool change's leg holding its bin on the spot, not the market swap
		status protocol.Status
	}{
		{"the line's swap acknowledged, not yet queued", false, protocol.StatusAcknowledged},
		{"the line's swap on its way", false, protocol.StatusDispatched},
		{"the line's swap staged at the spot", false, protocol.StatusStaged},
		{"a tool change holding its bin on the spot", true, protocol.StatusStaged},
		{"a tool change's holding leg still queued", true, protocol.StatusQueued},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, claim := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
				map[string]protocol.NodeBinInfo{ksLine: line, ksSpot: ksWrongBin})
			if c.holds {
				steps := buildToolingEvacSteps(toolChangeTrip{position: ksLine,
					from: &processes.NodeClaim{CoreNodeName: ksLine, OutboundDestination: ksDest}, to: claim, holdAt: ksSpot})
				if !holdsOnSpot(steps, ksSpot) {
					t.Fatalf("fixture: the tool change's leg %+v does not hold a bin on the spot", steps)
				}
				leg := mkSwapLeg(t, db, nodeID, "tool-change-leg", steps, "")
				testutil.MustNoErr(t, db.UpdateOrderStatus(leg.ID, string(c.status)), string(c.status))
			} else {
				marketSwapLeg(t, db, nodeID, c.status)
			}
			for i := 0; i < 3; i++ {
				eng.sweepCellLevels()
			}
			if got := readSpotOrders(t, db, nodeID); got.refills != 0 || got.returns != 0 {
				t.Fatalf("refills=%d returns=%d, want nothing while the leg sets down or holds on the spot",
					got.refills, got.returns)
			}
			if note := eng.KeepStagedNote(ksLine).Note; !strings.Contains(note, "still bringing a bin to "+ksSpot) {
				t.Errorf("board note = %q, want it to say an order of the line is still bringing a bin", note)
			}
		})
	}
}

// A PERSON'S STOP WINS over the line's queued swap: nothing is taken home and
// nothing ordered. With the swap queued behind a bin that is not the spare,
// the board names the bin (Core's label, else its id) and the spot, and says
// to move it or restart keep-staged; the stop's chip still restarts it, and
// the restart takes the bin home. Any other stop, and a spot the bins table
// cannot answer for, says the stop's own sentence.
func TestKeepStagedKeeper_APersonsStopNamesTheBinTheLinesSwapWaitsFor(t *testing.T) {
	t.Parallel()
	line := protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart}
	unlabelled := ksWrongBin
	unlabelled.BinLabel = ""
	stale := func(eng *Engine) {
		eng.feeds.now = func() time.Time { return time.Now().Add(ActableAckWithin + time.Second) }
	}
	unknown := func(eng *Engine) {
		holdActableBins(t, eng, protocol.NodeBinsRow{Node: ksLine, Occupied: true, PayloadCode: ksPart},
			protocol.NodeBinsRow{Node: ksSpot, State: protocol.BinsStateUnknown})
	}
	for _, c := range []struct {
		name string
		spot protocol.NodeBinInfo
		swap protocol.Status // the line's swap's status; "" for no swap
		prep func(eng *Engine)
		want string
	}{
		{"the swap queued behind a labelled bin", ksWrongBin, protocol.StatusQueued, nil,
			"Keep-staged is stopped and bin BIN-W blocks " + ksSpot + ". Move it, or restart keep-staged."},
		{"the swap queued behind a bin with no label", unlabelled, protocol.StatusQueued, nil,
			"Keep-staged is stopped and bin 150 blocks " + ksSpot + ". Move it, or restart keep-staged."},
		{"no swap", ksWrongBin, "", nil, "stopped here by Pat"},
		{"the swap on its way", ksWrongBin, protocol.StatusDispatched, nil, "stopped here by Pat"},
		{"the swap queued at a bare spot", protocol.NodeBinInfo{}, protocol.StatusQueued, nil, "stopped here by Pat"},
		{"the swap queued, the table may not be decided from", ksWrongBin, protocol.StatusQueued, stale,
			"stopped here by Pat"},
		{"the swap queued, Core does not know the spot", ksWrongBin, protocol.StatusQueued, unknown,
			"stopped here by Pat"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot,
				map[string]protocol.NodeBinInfo{ksLine: line, ksSpot: c.spot})
			if c.swap != "" {
				marketSwapLeg(t, db, nodeID, c.swap)
			}
			if c.prep != nil {
				c.prep(eng)
			}
			holdAt(t, eng, nodeID, domain.KeeperKeepStaged, domain.HoldPerson, time.Now(), "Pat")
			for i := 0; i < 3; i++ {
				eng.sweepCellLevels()
			}
			if got := readSpotOrders(t, db, nodeID); got.refills != 0 || got.returns != 0 {
				t.Fatalf("refills=%d returns=%d under a person's stop, want nothing", got.refills, got.returns)
			}
			w := eng.KeepStagedNote(ksLine)
			if !strings.Contains(w.Note, c.want) || w.Hold != domain.HoldPerson || w.By != "Pat" {
				t.Fatalf("board word = %+v, want a note holding %q and Pat's stop behind it", w, c.want)
			}
			if !(domain.KeeperHeld{Hold: w.Hold, Sentence: w.Note}).Restartable() {
				t.Errorf("board word = %+v: the chip does not offer the restart", w)
			}
			if !strings.HasPrefix(c.want, "Keep-staged is stopped") {
				return
			}
			testutil.MustNoErr(t, eng.RestartKeeper(nodeID, domain.KeeperKeepStaged), "the person's restart")
			if got := readSpotOrders(t, db, nodeID); got.returns != 1 || got.refills != 0 {
				t.Fatalf("refills=%d returns=%d after the restart, want the bin's take-home", got.refills, got.returns)
			}
		})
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
