package engine

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// carrier_handoff_pins_test.go: the Edge's carrier-handoff pins: a landing binds
// the carrier, a delivered binds nothing, and a count is written only by the
// act that owns it. The pins that need the landing subject itself
// (protocol.BinLanded) are in carrier_handoff_pending_test.go. The CONTROL
// pins assert what holds whichever way the handoff rules go.

// binPtr is a bin id as the store's pointer argument.
func binPtr(id int64) *int64 { return &id }

// tickConsume emits one consume tick of delta for the style.
func tickConsume(eng *Engine, processID, styleID int64, delta int64) {
	eng.Events.Emit(Event{Type: EventCounterDelta, Payload: CounterDeltaEvent{
		ProcessID: processID, StyleID: styleID, Delta: delta,
	}})
}

func runtimeOf(t *testing.T, eng *Engine, nodeID int64) *processes.RuntimeState {
	t.Helper()
	rt, err := eng.db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read runtime")
	if rt == nil {
		t.Fatal("runtime row missing")
	}
	return rt
}

// The seat fixtures below build a seat through the doors production writes it
// by, each from the row as it stands: the landing's bind (processes.BindLanding),
// the leave (processes.LeaveSeat), the claim (processes.SetRuntimeClaim), Core's
// count (processes.SetCountFromCore, and at an empty seat
// processes.SetRuntimeClaimCountAndEpoch) and the tick's hold
// (processes.HoldSeatUOP), so a seat they build is one the plant can reach. A
// door that refuses is the fixture's error.

// seatBind puts bin (nil: none) on the seat with count n and the claim: Core's
// count for the cart already bound, else the leave of the cart bound and the
// landing's bind of bin at the seat's stamp.
func seatBind(db *store.DB, nodeID int64, claimID, bin *int64, n int) error {
	rt, err := db.GetProcessNodeRuntime(nodeID)
	if err != nil {
		return err
	}
	if bin != nil && rt.ActiveBinID != nil && *rt.ActiveBinID == *bin {
		return landedBy("Core's count")(db.SetProcessNodeCountFromCoreIn(db.DB, nodeID, claimID, *bin, rt.ActiveBinEpoch, n, "",
			stationlog.Ref{}))
	}
	if rt.ActiveBinID != nil {
		if err := landedBy("the leave")(db.LeaveProcessNodeSeat(db.DB, nodeID, processes.Leave{BinID: rt.ActiveBinID})); err != nil {
			return err
		}
	}
	if bin == nil {
		return seatClaimCount(db, nodeID, claimID, n)
	}
	if err := db.SetProcessNodeActiveClaim(nodeID, claimID); err != nil {
		return err
	}
	ok, _, err := db.BindLandingAt(nodeID, processes.LandingBind{BinID: *bin, Epoch: rt.ActiveBinEpoch, Count: n})
	return landedBy("the landing's bind")(ok, err)
}

// seatClaimCount writes the claim and count n on the seat as it stands: Core's
// count for the cart bound, or at an empty seat the count Core makes there.
func seatClaimCount(db *store.DB, nodeID int64, claimID *int64, n int) error {
	rt, err := db.GetProcessNodeRuntime(nodeID)
	if err != nil {
		return err
	}
	return seatClaimCountDoors(db, rt, claimID, n)
}

// seatCount writes count n on the seat as it stands, its claim kept.
func seatCount(db *store.DB, nodeID int64, n int) error {
	rt, err := db.GetProcessNodeRuntime(nodeID)
	if err != nil {
		return err
	}
	return seatClaimCountDoors(db, rt, rt.ActiveClaimID, n)
}

// seatCart puts bin (nil: none) on the seat, its count kept: the leave of the
// cart bound, then the landing's bind of bin at the seat's stamp and count, or
// with none Core's count at the empty seat.
func seatCart(db *store.DB, nodeID int64, bin *int64) error {
	rt, err := db.GetProcessNodeRuntime(nodeID)
	if err != nil {
		return err
	}
	if bin == nil {
		if rt.ActiveBinID != nil {
			if err := landedBy("the leave")(db.LeaveProcessNodeSeat(db.DB, nodeID, processes.Leave{BinID: rt.ActiveBinID})); err != nil {
				return err
			}
		}
		left, err := db.GetProcessNodeRuntime(nodeID)
		if err != nil {
			return err
		}
		return seatClaimCountDoors(db, left, rt.ActiveClaimID, rt.RemainingUOPCached)
	}
	if rt.ActiveBinID != nil {
		if *rt.ActiveBinID == *bin {
			return nil
		}
		if err := landedBy("the leave")(db.LeaveProcessNodeSeat(db.DB, nodeID, processes.Leave{BinID: rt.ActiveBinID})); err != nil {
			return err
		}
	}
	ok, _, err := db.BindLandingAt(nodeID, processes.LandingBind{BinID: *bin, Epoch: rt.ActiveBinEpoch, Count: rt.RemainingUOPCached})
	return landedBy("the landing's bind")(ok, err)
}

// seatHold adds delta of part to the seat's hold, as a tick at it holds.
func seatHold(db *store.DB, nodeID int64, delta int, part string) error {
	rt, err := db.GetProcessNodeRuntime(nodeID)
	if err != nil {
		return err
	}
	return landedBy("the tick's hold")(processes.HoldSeatUOP(db.DB, delta, part, processes.SeatAsReadOf(rt)))
}

// seatClaimCountDoors is seatClaimCount on the seat as rt read it.
func seatClaimCountDoors(db *store.DB, rt *processes.RuntimeState, claimID *int64, n int) error {
	if rt.ActiveBinID != nil {
		return landedBy("Core's count")(db.SetProcessNodeCountFromCoreIn(db.DB, rt.ProcessNodeID, claimID, *rt.ActiveBinID, rt.ActiveBinEpoch, n, "",
			stationlog.Ref{}))
	}
	return landedBy("Core's count at an empty seat")(db.SetProcessNodeRuntimeClaimCountAndEpoch(processes.CarrierOf(rt), claimID, n, 0, rt.ActiveBinEpoch, ""))
}

// landedBy reads a door's answer as a fixture's error: refused is one.
func landedBy(door string) func(ok bool, err error) error {
	return func(ok bool, err error) error {
		if err == nil && !ok {
			return fmt.Errorf("%s refused the seat as it stands", door)
		}
		return err
	}
}

// emptySeat seeds a consume node with nothing bound and returns its ids.
func emptySeat(t *testing.T, eng *Engine, prefix, part string, capacity int) (processID, nodeID, styleID, claimID int64) {
	t.Helper()
	processID, nodeID, styleID, claimID = seedConsumeNode(t, eng.db, consumeNodeConfig{
		Prefix: prefix, PayloadCode: part, UOPCapacity: capacity, InitialUOP: 0,
	})
	testutil.MustNoErr(t, seatBind(eng.db, nodeID, &claimID, nil, 0), "empty the seat")
	return processID, nodeID, styleID, claimID
}

// landBound is Core's landing of bin at node, stamped newer than any before.
func landBound(eng *Engine, node string, binID, epoch int64, count int) {
	eng.HandleBinLanded(protocol.BinLanded{
		BinID:        binID,
		CoreNodeName: node,
		Count:        count,
		Epoch:        epoch,
		PlacedSeq:    testPlacedSeq.Add(1),
	})
}

// deliver emits the event of an order.delivered for bin at the node.
func deliver(t *testing.T, eng *Engine, nodeID int64, uuid, node string, binID int64) {
	t.Helper()
	orderID, err := eng.db.CreateOrder(uuid, orders.TypeRetrieve, &nodeID, false, 1, node, "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, err, "create order")
	bid := binID
	testutil.MustNoErr(t, eng.db.UpdateOrderBinID(orderID, &bid), "order bin")
	eng.Events.Emit(Event{Type: EventOrderDelivered, Payload: OrderDeliveredEvent{
		OrderID: orderID, OrderUUID: uuid, OrderType: orders.TypeRetrieve,
		ProcessNodeID: &nodeID, BinID: &bid, FromNotice: true,
	}})
}

// TestPinH5_LandingThenDeliveredKeepsTheTicks: order.delivered closes the
// order, binds nothing and writes no count. The carrier lands at N, the line
// counts k, then the order's delivered arrives naming the same bin at the same
// generation with Core's arrival snapshot N: the seat reads N − k.
func TestPinH5_LandingThenDeliveredKeepsTheTicks(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	processID, nodeID, styleID, _ := emptySeat(t, eng, "HLD1", "PART-HLD1", 100)

	const bin, epoch, n, k = int64(8101), int64(4), 100, 3
	landBound(eng, "HLD1-NODE", bin, epoch, n)
	for i := 0; i < k; i++ {
		tickConsume(eng, processID, styleID, 1)
	}
	deliver(t, eng, nodeID, "uuid-hld1", "HLD1-NODE", bin)

	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != n-k {
		t.Errorf("count = %d, want %d: the delivered wrote Core's arrival snapshot over the %d parts "+
			"the line counted after the carrier landed (H.5: delivered writes no count)", got, n-k, k)
	}
}

// TestPinH5_DeliveredThenLandingKeepsTheTicks: the same bin already bound keeps
// its count when its landing comes again at the stamp the seat was told. The
// reverse order of the pin above: the delivered, k ticks, then the landing for
// the same bin redelivered.
func TestPinH5_DeliveredThenLandingKeepsTheTicks(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	processID, nodeID, styleID, _ := emptySeat(t, eng, "HLD2", "PART-HLD2", 100)

	const bin, epoch, n, k = int64(8102), int64(4), 100, 3
	deliver(t, eng, nodeID, "uuid-hld2", "HLD2-NODE", bin)
	// The delivered binds nothing, so the landing behind it is the bind; the
	// ticks count from there, and the landing again keeps them.
	l := protocol.BinLanded{BinID: bin, CoreNodeName: "HLD2-NODE", Count: n, Epoch: epoch, PlacedSeq: testPlacedSeq.Add(1)}
	eng.HandleBinLanded(l)
	for i := 0; i < k; i++ {
		tickConsume(eng, processID, styleID, 1)
	}
	eng.HandleBinLanded(l)

	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != n-k {
		t.Errorf("count = %d, want %d: a landing for the bin already bound, at the stamp the seat was told, "+
			"must keep its count (H.4)", got, n-k)
	}
}

// TestPinH4_RedeliveredLandingKeepsTheTicks: a redelivered landing (the Edge has
// no inbound dedup and the landing does not expire) carries the same bin,
// generation and placement stamp, which the seat was told by its first copy:
// not above the told stamp, so it re-binds nothing and writes no count. A
// landing of the bin bound at a newer stamp is a move the seat never heard and
// binds Core's count (TestLanding_TheSameCartTakesCoresCountOnlyAboveTheToldStamp).
func TestPinH4_RedeliveredLandingKeepsTheTicks(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	processID, nodeID, styleID, _ := emptySeat(t, eng, "HLD3", "PART-HLD3", 100)

	const bin, epoch, n, k = int64(8103), int64(4), 100, 3
	l := protocol.BinLanded{BinID: bin, CoreNodeName: "HLD3-NODE", Count: n, Epoch: epoch, PlacedSeq: testPlacedSeq.Add(1)}
	eng.HandleBinLanded(l)
	for i := 0; i < k; i++ {
		tickConsume(eng, processID, styleID, 1)
	}
	eng.HandleBinLanded(l)

	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != n-k {
		t.Errorf("count = %d, want %d: the redelivered landing rewrote the count", got, n-k)
	}
}

// releaseEmptyAt binds bin at the seat with count, stages an order for it and
// releases it empty through the operator's door (RELEASE EMPTY = capture
// lineside with nothing captured).
func releaseEmptyAt(t *testing.T, eng *Engine, nodeID, claimID int64, node string, bin int64, count int) {
	t.Helper()
	b := bin
	testutil.MustNoErr(t, seatBind(eng.db, nodeID, &claimID, &b, count), "bind the outgoing bin")
	srv := mockBinUOPServer(t, map[int64]int{})
	bridgeCore(t, eng, srv.URL)
	orderID, err := eng.db.CreateOrder("uuid-rel-"+node, orders.TypeRetrieve,
		&nodeID, false, 1, node, "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, err, "create order")
	testutil.MustNoErr(t, eng.db.UpdateProcessNodeRuntimeOrders(nodeID, &orderID, nil), "runtime order")
	testutil.MustNoErr(t, eng.db.UpdateOrderStatus(orderID, "staged"), "stage the order")
	disp := ReleaseDisposition{Mode: DispositionCaptureLineside, LinesideCapture: map[string]int{}}
	testutil.MustNoErr(t, eng.ReleaseOrderWithLineside(orderID, disp), "release empty")
}

func pileQty(t *testing.T, eng *Engine, nodeID int64) int {
	t.Helper()
	bs, err := eng.db.ListLinesideBuckets(nodeID)
	testutil.MustNoErr(t, err, "list piles")
	n := 0
	for _, b := range bs {
		if b.State == "active" {
			n += b.Qty
		}
	}
	return n
}

// TestPinR2_HeldTicksAreNotReplayedOntoADifferentPart: held ticks replay onto
// the next bin of the same part. Hold k ticks of part X, cut over to Y, land a
// Y bin at N; one Y tick reads N − 1. Also the "a different part takes none"
// half of the R3 pin above.
func TestPinR2_HeldTicksAreNotReplayedOntoADifferentPart(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	processID, nodeID, fromStyleID, toStyleID, fromClaimID, toClaimID := seedChangeoverScenario(t, db)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &fromClaimID, nil, 0), "empty the seat")

	const k = 2
	for i := 0; i < k; i++ {
		tickConsume(eng, processID, fromStyleID, 1)
	}
	if seat := readSeat55(t, eng, processID, nodeID); seat.hold != 0 || seat.logged != k {
		t.Fatalf("fixture: held %d, logged %d; want none held, %d logged", seat.hold, seat.logged, k)
	}

	testutil.MustNoErr(t, eng.SetProcessActiveStyle(processID, &toStyleID), "cut over to Y")
	testutil.MustNoErr(t, db.SetProcessNodeRuntime(nodeID, &toClaimID, 0), "seat on Y's claim")
	const n = 200
	landBound(eng, "CO-NODE", 8301, 1, n)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "PART-NEW", true, "delivery"), "the carrier is Y")
	tickConsume(eng, processID, toStyleID, 1)

	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != n-1 {
		t.Errorf("Y bin = %d, want %d: %d ticks of PART-OLD were replayed onto a PART-NEW carrier (R2)", got, n-1, k)
	}
}

// TestPinH_ClaimAdvanceLeavesTheCount: a claim change does not write the count.
// The completion cascade's claim advance (advanceClaimOnRelease) wrote back a
// count read when the completion context was loaded, so a tick landing between
// that read and the write was erased.
func TestPinH_ClaimAdvanceLeavesTheCount(t *testing.T) {
	t.Parallel()

	t.Run("advanceClaimOnRelease", func(t *testing.T) {
		t.Parallel()
		db := testEngineDB(t)
		eng := testEngine(t, db)
		eng.wireEventHandlers()
		processID, nodeID, toStyleID, fromClaimID, _ := seedDirectChangeover(t, db)
		b := int64(8401)
		testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &fromClaimID, &b, 3000), "bind")
		ctx := releaseCtx(t, eng, db, processID, nodeID, toStyleID)
		before := ctx.runtime.RemainingUOPCached

		fromStyle := activeStyleOf(t, eng, processID)
		tickConsume(eng, processID, fromStyle, 2)
		advanceClaimOnRelease(eng, ctx)

		if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != before-2 {
			t.Errorf("count = %d, want %d: the claim advance wrote back the count it read before the tick", got, before-2)
		}
	})
}

func activeStyleOf(t *testing.T, eng *Engine, processID int64) int64 {
	t.Helper()
	p, err := eng.db.GetProcess(processID)
	testutil.MustNoErr(t, err, "read process")
	if p.ActiveStyleID == nil {
		t.Fatal("process has no active style")
	}
	return *p.ActiveStyleID
}

// countWrite matches a statement that writes remaining_uop_cached.
var countWrite = regexp.MustCompile(`(?is)UPDATE\s+process_node_runtime_states\s+SET.*remaining_uop_cached\s*=`)

// TestPinH_ClaimAdvanceStatementWritesNoCount: the two sites that re-read before
// they write (reconcileNodeTask, SwitchNodeToTarget) issue a claim-only UPDATE.
// Their race is not reachable from one goroutine, so the pin is on the
// statement: the same statement count, with one column less than
// processes.SetRuntime's (active_claim_id, remaining_uop_cached).
func TestPinH_ClaimAdvanceStatementWritesNoCount(t *testing.T) {
	t.Parallel()

	t.Run("reconcileNodeTask", func(t *testing.T) {
		t.Parallel()
		db, counter := testEngineDBCounting(t)
		nodeID, toStyleID, toClaimID, task := seedStagingRestoreTask(t, db)
		bin := int64(8411)
		testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &toClaimID, &bin, 3, 175), "bind")
		eng := testEngine(t, db)
		eng.SetInventoryDeltaSink(&fakeDeltaSink{db: db})

		counter.Reset()
		if !eng.reconcileNodeTask(task, toStyleID) {
			t.Fatal("reconcileNodeTask did not advance the staging task")
		}
		for _, s := range counter.Statements() {
			if countWrite.MatchString(s) {
				t.Errorf("the restore's claim advance wrote the count: %s", oneLine(s))
			}
		}
	})

	t.Run("SwitchNodeToTarget", func(t *testing.T) {
		t.Parallel()
		db, counter := testEngineDBCounting(t)
		eng := testEngine(t, db)
		processID, nodeID, _, toStyleID, fromClaimID, _ := seedChangeoverScenario(t, db)
		eng.wireEventHandlers()
		_, _ = startChangeover(t, eng, db, processID, toStyleID)
		testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &fromClaimID, binPtr(8412), 1, 1750), "bind")

		counter.Reset()
		testutil.MustNoErr(t, eng.SwitchNodeToTarget(processID, nodeID), "switch")
		for _, s := range counter.Statements() {
			if countWrite.MatchString(s) {
				t.Errorf("the switch's claim advance wrote the count: %s", oneLine(s))
			}
		}
	})
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// TestPinH_OrderBSimpleCompletionLeavesADifferentCarrier: Order B's simple
// completion (applyOrderBSimple) checks which carrier is on the seat before
// clearing it. Order B carried bin X away; bin Y has since landed on the seat.
// Y stays bound with its count.
func TestPinH_OrderBSimpleCompletionLeavesADifferentCarrier(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	_, nodeID, _, claimID := emptySeat(t, eng, "HOB", "PART-HOB", 100)

	const departed, landed = int64(8501), int64(8502)
	y := landed
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &y, 90), "Y on the seat")
	orderID, err := db.CreateOrder("uuid-hob", orders.TypeMove, &nodeID, false, 1, "HOB-OUT", "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, err, "create Order B")
	x := departed
	testutil.MustNoErr(t, db.UpdateOrderBinID(orderID, &x), "Order B carried X")
	order, err := db.GetOrder(orderID)
	testutil.MustNoErr(t, err, "read order")
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "read node")
	rt := runtimeOf(t, eng, nodeID)
	ctx := &orderCompletionCtx{order: order, node: node, runtime: rt, e: eng,
		nodeTask: &processes.NodeTask{State: domain.NodeTaskLineCleared}}

	applyOrderBSimple(eng, ctx)

	got := runtimeOf(t, eng, nodeID)
	if got.ActiveBinID == nil || *got.ActiveBinID != landed || got.RemainingUOPCached != 90 {
		t.Errorf("seat = bin %v count %d, want bin %d count 90: Order B for bin %d cleared the carrier that landed after it",
			got.ActiveBinID, got.RemainingUOPCached, landed, departed)
	}
}

// TestPinH_PickupHandlerReadsItsOrderOnce: HandleBinPickedUp reads the order by
// uuid once, and onPickupForIntents does not read it again: one read per
// pickup, counted on the statement text of orders.GetByUUID ("WHERE o.uuid = ?").
func TestPinH_PickupHandlerReadsItsOrderOnce(t *testing.T) {
	t.Parallel()
	db, counter := testEngineDBCounting(t)
	eng := testEngine(t, db)
	_, nodeID, _, claimID := emptySeat(t, eng, "HPU", "PART-HPU", 100)
	b := int64(8601)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, &b, 10), "bind")
	_, err := db.CreateOrder("uuid-hpu", orders.TypeComplex, &nodeID, false, 1, "HPU-OUT", "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, err, "create order")

	counter.Reset()
	eng.HandleBinPickedUp("uuid-hpu", b, "HPU-NODE")
	n := 0
	for _, s := range counter.Statements() {
		if strings.Contains(s, "o.uuid = ?") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the pickup read its order by uuid %d times, want 1", n)
	}
}

// TestPinF7_LocalClearThenTickThenUnfencedEchoKeepsTheTick: a person's CLEAR is
// applied twice at the station, from the HTTP reply and again from the unfenced
// A4 broadcast of the same act. The local clear (ClearBin) writes 0 at E+1; one
// tick charges −1 at E+1 and Core applies its delta; Core's A4 {B, 0, E+1,
// lifecycle} then arrives. Both books read −1. The clear's own write is
// reproduced by its store statement: the door is a loader door and a loader
// takes no PLC tick, so the tick is on a line seat. The observable is the A4
// arm, the same for either.
func TestPinF7_LocalClearThenTickThenUnfencedEchoKeepsTheTick(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	processID, nodeID, styleID, claimID := emptySeat(t, eng, "HF7C", "PART-HF7C", 100)
	const bin, e = int64(8701), int64(5)
	b := bin
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &claimID, &b, e, 40), "bound at E")
	landed, err := db.SetProcessNodeRuntimeClaimCountAndEpoch(processes.CarrierOf(runtimeOf(t, eng, nodeID)), &claimID, 0, bin, e+1, "")
	testutil.MustNoErr(t, err, "the local CLEAR")
	if !landed {
		t.Fatal("the local CLEAR did not land on the bound carrier")
	}

	tickConsume(eng, processID, styleID, 1)
	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID: bin, CoreNodeName: "HF7C-NODE", NewRemaining: 0, Epoch: e + 1, Actor: protocol.ActorCoreLifecycle,
	})

	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != -1 {
		t.Errorf("count = %d, want -1: the clear's echo erased the tick counted after it", got)
	}
}

// TestPinF7_LocalLoadThenTickThenUnfencedEchoKeepsTheTick: LOAD the same way:
// ManualLoad writes N at E+1 from the reply; one tick; Core's A4 {B, N, E+1}
// arrives. The station reads N − 1.
func TestPinF7_LocalLoadThenTickThenUnfencedEchoKeepsTheTick(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	processID, nodeID, styleID, claimID := emptySeat(t, eng, "HF7L", "PART-HF7L", 100)
	const bin, e, n = int64(8702), int64(6), 60
	b := bin
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &claimID, &b, e+1, n), "the local LOAD")

	tickConsume(eng, processID, styleID, 1)
	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID: bin, CoreNodeName: "HF7L-NODE", NewRemaining: n, Epoch: e + 1, Actor: protocol.ActorCoreLifecycle,
	})

	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != n-1 {
		t.Errorf("count = %d, want %d: the load's echo erased the tick counted after it", got, n-1)
	}
}

// ── Controls ──

// TestControlH_EmptySeatLandingSeedsCoresCount, a CONTROL: a landing on an
// empty seat binds the carrier with Core's count and generation.
func TestControlH_EmptySeatLandingSeedsCoresCount(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	_, nodeID, _, _ := emptySeat(t, eng, "HCE", "PART-HCE", 100)

	landBound(eng, "HCE-NODE", 8801, 7, 64)

	rt := runtimeOf(t, eng, nodeID)
	if rt.ActiveBinID == nil || *rt.ActiveBinID != 8801 || rt.RemainingUOPCached != 64 || rt.ActiveBinEpoch != 7 {
		t.Errorf("seat = bin %v count %d epoch %d, want 8801/64/7", rt.ActiveBinID, rt.RemainingUOPCached, rt.ActiveBinEpoch)
	}
}

// TestControlH_ADifferentCarrierWrites, a CONTROL: a landing of a different
// carrier binds it with its own count (the old one left; a placement stamp,
// which this fixture does not set, is what would refuse it).
func TestControlH_ADifferentCarrierWrites(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	_, nodeID, _, claimID := emptySeat(t, eng, "HCD", "PART-HCD", 100)
	old := int64(8802)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &claimID, &old, 2, 12), "old carrier")

	landBound(eng, "HCD-NODE", 8803, 1, 77)

	rt := runtimeOf(t, eng, nodeID)
	if rt.ActiveBinID == nil || *rt.ActiveBinID != 8803 || rt.RemainingUOPCached != 77 {
		t.Errorf("seat = bin %v count %d, want 8803/77", rt.ActiveBinID, rt.RemainingUOPCached)
	}
}

// TestControlH_ANewerGenerationWrites — CONTROL: Core's announcement of a new
// generation of the bound bin (a reset by a person) writes its count.
func TestControlH_ANewerGenerationWrites(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	_, nodeID, _, claimID := emptySeat(t, eng, "HCG", "PART-HCG", 100)
	b := int64(8804)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &claimID, &b, 3, 12), "bound at 3")

	eng.HandleUOPAdjustment(protocol.UOPAdjustment{
		BinID: b, CoreNodeName: "HCG-NODE", NewRemaining: 80, Epoch: 4, Actor: "admin",
	})

	rt := runtimeOf(t, eng, nodeID)
	if rt.RemainingUOPCached != 80 || rt.ActiveBinEpoch != 4 {
		t.Errorf("seat = count %d epoch %d, want 80/4", rt.RemainingUOPCached, rt.ActiveBinEpoch)
	}
}

// TestControlH_ProduceTickWithNoBinIsHeldAndReplayed, a CONTROL: a produce tick
// at a seat with no carrier, while the next carrier is coming (a live order
// placing it), is held, and replays onto that carrier when the order's landing
// binds it. The hold lands only on a cart an order of this Edge's delivered; an
// older Core's Bound, which names no order, drops it.
func TestControlH_ProduceTickWithNoBinIsHeldAndReplayed(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	processID, nodeID, styleID, claimID := seedProduceNode(t, db, protocol.SwapModeSimple)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, nil, 0), "empty the seat")
	supply, err := db.GetOrder(p2Supply(t, eng, claimID))
	testutil.MustNoErr(t, err, "read the supply leg")

	tickConsume(eng, processID, styleID, 1)
	tickConsume(eng, processID, styleID, 1)
	if got := runtimeOf(t, eng, nodeID).PendingUOPDelta; got != 2 {
		t.Fatalf("held = %d, want 2", got)
	}
	eng.HandleBinLanded(protocol.BinLanded{BinID: 8805, CoreNodeName: "PRODUCE-NODE", Epoch: 1,
		OrderUUID: supply.UUID, PlacedSeq: 1 << 40})
	tickConsume(eng, processID, styleID, 1)

	rt := runtimeOf(t, eng, nodeID)
	if rt.RemainingUOPCached != 3 || rt.PendingUOPDelta != 0 {
		t.Errorf("seat = count %d held %d, want 3/0", rt.RemainingUOPCached, rt.PendingUOPDelta)
	}
}

// ── The changeover run-out ──
//
// Across a changeover the run-out strokes counted while no cart is bound are
// held under the incoming part, so the new cart absorbs them on its first tick,
// as the next cart does at every swap. The rig: k=2 before the lift, g=3 in the
// gap, m=4 after the new cart lands at 53; the old cart released at 17; the
// next old-part cart lands at 30.

const runOutNode = "CO-NODE"

// runOutRig binds the old cart at 17 on a consume seat running PART-OLD and
// starts a changeover to PART-NEW. Every tick is the from-style's until a
// cutover.
func runOutRig(t *testing.T) (eng *Engine, db *store.DB, pid, nodeID, from, to int64) {
	t.Helper()
	db = testEngineDB(t)
	eng = testEngine(t, db)
	eng.wireEventHandlers()
	var fromClaim int64
	pid, nodeID, from, to, fromClaim, _ = seedChangeoverScenario(t, db)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &fromClaim, binPtr(9101), 17), "bind the old cart")
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "PART-OLD", true, "delivery"), "the old cart is PART-OLD")
	startChangeover(t, eng, db, pid, to)
	return eng, db, pid, nodeID, from, to
}

// runOutToGap runs the k ticks before the lift, the lift, and the g ticks in
// the gap.
func runOutToGap(t *testing.T, eng *Engine, pid, nodeID, from int64) {
	t.Helper()
	for i := 0; i < 2; i++ {
		tickConsume(eng, pid, from, 1)
	}
	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != 15 {
		t.Fatalf("old cart at the lift = %d, want 15 (R1: charged until the lift)", got)
	}
	testutil.MustNoErr(t, eng.carrierLeft(nodeID, runOutNode), "the lift")
	for i := 0; i < 3; i++ {
		tickConsume(eng, pid, from, 1)
	}
}

// landCart binds a cart of part at the seat at count.
func landCart(t *testing.T, eng *Engine, nodeID, bin int64, part string, count int) {
	t.Helper()
	landBound(eng, runOutNode, bin, 1, count)
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeLinesidePayload(nodeID, part, part != "", "delivery"), "the cart's part")
}

// TestPinChangeover_SamePartSwapAfterCutoverCharges: after the cutover, a
// same-part swap's gap ticks are logged and the next cart lands fresh.
func TestPinChangeover_SamePartSwapAfterCutoverCharges(t *testing.T) {
	t.Parallel()
	eng, _, pid, nodeID, from, to := runOutRig(t)
	runOutToGap(t, eng, pid, nodeID, from)
	landCart(t, eng, nodeID, 9102, "PART-NEW", 53)
	for i := 0; i < 4; i++ {
		tickConsume(eng, pid, from, 1)
	}
	testutil.MustNoErr(t, eng.SetProcessActiveStyle(pid, &to), "cut over")

	testutil.MustNoErr(t, eng.carrierLeft(nodeID, runOutNode), "a same-part swap's lift")
	for i := 0; i < 2; i++ {
		tickConsume(eng, pid, to, 1)
	}
	landCart(t, eng, nodeID, 9104, "PART-NEW", 60)
	tickConsume(eng, pid, to, 1)
	if seat := readSeat55(t, eng, pid, nodeID); seat.cart != 59 || seat.hold != 0 {
		t.Errorf("next cart after one tick = %d, hold %d; want 59 (its own stroke) and none held", seat.cart, seat.hold)
	}
}

// runOutBeforeTheStart is the run-out rig with the old cart lifted and three
// strokes logged under PART-OLD before the changeover opens: a mirror position
// whose cart ran out first. The changeover is started last.
func runOutBeforeTheStart(t *testing.T) (eng *Engine, pid, nodeID, from int64) {
	t.Helper()
	db := testEngineDB(t)
	eng = testEngine(t, db)
	eng.wireEventHandlers()
	var fromClaim, to int64
	pid, nodeID, from, to, fromClaim, _ = seedChangeoverScenario(t, db)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, &fromClaim, binPtr(9101), 17), "bind the old cart")
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(nodeID, "PART-OLD", true, "delivery"), "the old cart is PART-OLD")
	testutil.MustNoErr(t, eng.carrierLeft(nodeID, runOutNode), "the old cart is lifted before the changeover")
	for i := 0; i < 3; i++ {
		tickConsume(eng, pid, from, 1)
	}
	if seat := readSeat55(t, eng, pid, nodeID); seat.hold != 0 || seat.logged != 3 {
		t.Fatalf("seat before the start = hold %d, logged %d; want none held, 3 logged", seat.hold, seat.logged)
	}
	startChangeover(t, eng, db, pid, to)
	return eng, pid, nodeID, from
}

// TestPinChangeover_PayloadUnknownLanding: a cart that landed during the
// changeover naming no part and no order (a cart placed by hand) is recorded at
// its bind as the part the position's claim names, assumed: the outgoing one,
// which the seat still points at. It takes the outgoing strokes, and the gap's
// strokes stay logged. The cutover's flip changes nothing: the cart keeps its
// assumed part, so an incoming stroke is logged, not drawn from it, until a
// person names it or a cart of the part lands.
func TestPinChangeover_PayloadUnknownLanding(t *testing.T) {
	t.Parallel()
	eng, db, pid, nodeID, from, to := runOutRig(t)
	co, err := db.GetActiveProcessChangeover(pid)
	testutil.MustNoErr(t, err, "the open changeover")
	openedBefore(t, eng, co.ID)
	runOutToGap(t, eng, pid, nodeID, from)
	landBound(eng, runOutNode, 9106, 1, 53)
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeLinesidePayload(nodeID, "PART-OLD", false, "assumed"),
		"the bind's record: the claim's part, assumed")
	tickConsume(eng, pid, from, 1)
	if seat := readSeat55(t, eng, pid, nodeID); seat.cart != 52 || seat.hold != 0 || seat.logged != 3 {
		t.Fatalf("before the cutover = %d, hold %d, logged %d; want 52, none, 3 logged", seat.cart, seat.hold, seat.logged)
	}
	testutil.MustNoErr(t, eng.SetProcessActiveStyle(pid, &to), "cut over")
	if rt := runtimeOf(t, eng, nodeID); rt.LinesidePayloadKnown || rt.LinesidePayloadCode != "PART-OLD" || rt.LinesideSource != "assumed" {
		t.Fatalf("after the cutover the seat reads %q known %t from %q, want PART-OLD assumed as its bind left it",
			rt.LinesidePayloadCode, rt.LinesidePayloadKnown, rt.LinesideSource)
	}
	tickConsume(eng, pid, to, 1)
	if seat := readSeat55(t, eng, pid, nodeID); seat.cart != 52 || seat.logged != 4 {
		t.Errorf("after the cutover, one incoming tick = cart %d, logged %d; want 52 and 4: logged, not drawn", seat.cart, seat.logged)
	}
}

// TestHoldPart_CatidDoesNotRetagTheHold: a tick of a style that claims no node
// at the seat (the shape an off-plan or held CATID tick takes) reaches no seat
// hold: the hold keeps its count and its part.
func TestHoldPart_CatidDoesNotRetagTheHold(t *testing.T) {
	t.Parallel()
	eng, db, pid, nodeID, from, _ := runOutRig(t)
	runOutToGap(t, eng, pid, nodeID, from)
	before := runtimeOf(t, eng, nodeID)
	third, err := db.CreateStyle("Style-THIRD", "", pid)
	testutil.MustNoErr(t, err, "third style")
	tickConsume(eng, pid, third, 5)
	after := runtimeOf(t, eng, nodeID)
	if after.PendingUOPDelta != before.PendingUOPDelta || after.PendingUOPPayload != before.PendingUOPPayload {
		t.Errorf("hold %d of %q → %d of %q: a tick of no claimed style moved the seat hold",
			before.PendingUOPDelta, before.PendingUOPPayload, after.PendingUOPDelta, after.PendingUOPPayload)
	}
}
