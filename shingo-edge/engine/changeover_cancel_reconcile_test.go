package engine

import (
	"encoding/json"
	"shingo/protocol"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
)

// answerReseats is Core answering every reseat ask on eng's outbox, as Core's
// BinService.Reseat does: for a node carrier answers with a carrier, its
// landing first (the landing leaves Core's outbox ahead of the answer), then
// the answer naming the node and whether one stands there. Each ask answered
// is taken off the outbox. It returns how many it answered.
func answerReseats(t *testing.T, eng *Engine, carrier func(node string) *protocol.BinLanded) int {
	t.Helper()
	msgs, err := eng.db.ListPendingOutbox(100)
	testutil.MustNoErr(t, err, "list outbox")
	n := 0
	for _, m := range msgs {
		if m.MsgType != protocol.SubjectEdgeAsk {
			continue
		}
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "decode ask envelope")
		var data protocol.Data
		testutil.MustNoErr(t, json.Unmarshal(env.Payload, &data), "decode ask data")
		var ask protocol.EdgeAsk
		testutil.MustNoErr(t, json.Unmarshal(data.Body, &ask), "decode ask")
		if ask.Kind != protocol.AskReseat {
			continue
		}
		var req protocol.ReseatRequest
		testutil.MustNoErr(t, json.Unmarshal(ask.Body, &req), "decode reseat")
		l := carrier(req.Node)
		if l != nil {
			eng.HandleBinLanded(*l)
		}
		body, err := json.Marshal(protocol.ReseatAnswer{Node: req.Node, Landed: l != nil})
		testutil.MustNoErr(t, err, "encode answer")
		eng.HandleEdgeAnswer(answerTo(&env), &protocol.EdgeAnswer{Kind: protocol.AskReseat, Status: protocol.AnswerOK, Body: body})
		testutil.MustNoErr(t, eng.db.AckOutbox(m.ID), "take the ask off the outbox")
		n++
	}
	return n
}

// physicalLanding is the landing Core re-announces for a bin at node, with a
// placement stamp newer than any a fixture's seat holds.
func physicalLanding(node string, binID int64, uop int, epoch int64) func(string) *protocol.BinLanded {
	return func(n string) *protocol.BinLanded {
		if n != node {
			return nil
		}
		return &protocol.BinLanded{BinID: binID, CoreNodeName: node, Count: uop, Epoch: epoch, PlacedSeq: 1 << 40}
	}
}

// TestRegression_ChangeoverCancelReconcilesActiveBinFromPhysical: cancelling a
// changeover re-resolves each affected node against Core's physical
// bin-at-node and rebinds active_bin_id (with the authoritative count and
// epoch), not only the runtime order refs.
//
// Scar: at Springfield the cancel cleared only the order refs, so after an
// evac moved the bin (or an operator swapped it) consume ticks kept draining
// the stale bin.
func TestRegression_ChangeoverCancelReconcilesActiveBinFromPhysical(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenario(t, db)

	node, _ := db.GetProcessNode(nodeID)
	coreNode := node.CoreNodeName

	// Core reports a DIFFERENT bin physically at the slot than the stale
	// active pointer — the re-resolved / manually-swapped bin.
	const physicalBinID int64 = 555
	const physicalUOP = 77
	const physicalEpoch int64 = 9
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	eng.setAskKinds([]string{protocol.AskReseat})
	answerChangeovers(eng)

	_, _ = startChangeover(t, eng, db, processID, toStyleID)

	// Stamp a STALE active bin (the old bin the evac was removing, left
	// dangling). Thread the existing claim through unchanged.
	rt, _ := db.GetProcessNodeRuntime(nodeID)
	staleBin := int64(999)
	testutil.MustNoErr(t, seatBind(db, nodeID, rt.ActiveClaimID, &staleBin, 5), "seed stale active bin")

	testutil.MustNoErr(t, eng.CancelProcessChangeover(processID), "cancel")
	// The cancel asks Core to reseat the node; Core re-announces the bin.
	if n := answerReseats(t, eng, physicalLanding(coreNode, physicalBinID, physicalUOP, physicalEpoch)); n == 0 {
		t.Fatal("the cancel asked Core for no reseat")
	}

	post, _ := db.GetProcessNodeRuntime(nodeID)
	if post.ActiveBinID == nil || *post.ActiveBinID != physicalBinID {
		t.Errorf("post-cancel ActiveBinID = %v, want %d (must rebind to the physical bin, not the stale 999)",
			post.ActiveBinID, physicalBinID)
	}
	if post.RemainingUOPCached != physicalUOP {
		t.Errorf("post-cancel RemainingUOPCached = %d, want %d (must reconcile to Core's authoritative count)",
			post.RemainingUOPCached, physicalUOP)
	}
}

// TestRegression_PlainAbortReconcilesActiveBinFromPhysical verifies that a plain
// abort (order cancelled/failed, no operator changeover-cancel) must reconcile
// the node's stale active-bin pointer against Core's physical truth — the same
// rebind the changeover-cancel path does, now wired into the cancelled/failed
// bail branch of handleNodeOrderCompleted.
func TestRegression_PlainAbortReconcilesActiveBinFromPhysical(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeTwoRobot)

	node, _ := db.GetProcessNode(nodeID)
	const physicalBinID = int64(555)
	const physicalUOP = 77
	const physicalEpoch = int64(9)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	eng.setAskKinds([]string{protocol.AskReseat})
	answerChangeovers(eng)

	changeover, _ := startChangeover(t, eng, db, processID, toStyleID)
	task, _ := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if task.NextMaterialOrderID == nil {
		t.Fatal("scenario should have a next-material order")
	}
	orderID := *task.NextMaterialOrderID

	// Stamp a STALE active bin (the bin the aborted order strands).
	rt, _ := db.GetProcessNodeRuntime(nodeID)
	staleBin := int64(999)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, rt.ActiveClaimID, &staleBin, 5), "seed stale active bin")

	// Abort the order and fire its terminal completion — the bail branch must
	// reconcile the stranded pointer.
	db.UpdateOrderStatus(orderID, string(orders.StatusSubmitted))
	db.UpdateOrderStatus(orderID, string(orders.StatusCancelled))
	order, _ := db.GetOrder(orderID)
	if order.ProcessNodeID == nil {
		t.Fatal("precondition: aborted order should carry a ProcessNodeID")
	}
	eng.Events.Emit(Event{Type: EventOrderCompleted, Payload: OrderCompletedEvent{
		OrderID:       orderID,
		OrderUUID:     order.UUID,
		OrderType:     order.OrderType,
		ProcessNodeID: &nodeID,
	}})
	if n := answerReseats(t, eng, physicalLanding(node.CoreNodeName, physicalBinID, physicalUOP, physicalEpoch)); n == 0 {
		t.Fatal("the abort asked Core for no reseat")
	}

	post, _ := db.GetProcessNodeRuntime(nodeID)
	if post.ActiveBinID == nil || *post.ActiveBinID != physicalBinID {
		t.Errorf("post-abort ActiveBinID = %v, want %d (bail branch must rebind to the physical bin, not stale 999)",
			post.ActiveBinID, physicalBinID)
	}
	if post.RemainingUOPCached != physicalUOP {
		t.Errorf("post-abort RemainingUOPCached = %d, want %d", post.RemainingUOPCached, physicalUOP)
	}
}

// TestRegression_TerminalOrderReleasesRuntimeOrderSlot: a terminal order
// clears its runtime order slot, per slot: the surviving sibling of a
// two-robot swap keeps its pointer when its partner dies. Skipped is the
// sharper case and is what this pins.
//
// Scar: at SPR ALN_005/ALN_006 a skipped supply leg and a cancelled evac leg
// both reached terminal and nothing cleared the slots (the cancelled branch
// reconciled the bin pointer only, skipped fell through), so the slots held two
// dead order ids until the next restart and the screen rendered [REP] "Order
// in progress" (isReplenishing trusts a bare non-nil pointer).
func TestRegression_TerminalOrderReleasesRuntimeOrderSlot(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeTwoRobot)

	eng := testEngine(t, db)
	eng.wireEventHandlers()
	eng.setAskKinds([]string{protocol.AskReseat})
	answerChangeovers(eng)

	changeover, _ := startChangeover(t, eng, db, processID, toStyleID)
	task, _ := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if task.NextMaterialOrderID == nil {
		t.Fatal("scenario should have a next-material order")
	}
	supplyID := *task.NextMaterialOrderID

	// ALN_005's exact shape: the active slot holds the supply leg, the staged
	// slot holds its still-live evac sibling.
	sibling := int64(424242)
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, &supplyID, &sibling), "seed runtime slots")

	// Core skips the supply leg — the work turned out never to be needed.
	testutil.MustNoErr(t, db.UpdateOrderStatus(supplyID, string(orders.StatusSkipped)), "skip supply leg")
	order, _ := db.GetOrder(supplyID)
	eng.Events.Emit(Event{Type: EventOrderCompleted, Payload: OrderCompletedEvent{
		OrderID:       supplyID,
		OrderUUID:     order.UUID,
		OrderType:     order.OrderType,
		ProcessNodeID: &nodeID,
	}})

	post, _ := db.GetProcessNodeRuntime(nodeID)
	if post.ActiveOrderID != nil {
		t.Errorf("active_order_id = %d after the order was skipped, want nil — a dead order must not hold the slot (this is the [REP] phantom)",
			*post.ActiveOrderID)
	}
	if post.StagedOrderID == nil || *post.StagedOrderID != sibling {
		t.Errorf("staged_order_id = %v, want %d — the live swap sibling must survive its partner's death",
			post.StagedOrderID, sibling)
	}
}

// TestRegression_ConfirmedCompletionDoesNotReconcile is the negative case:
// a normal CONFIRMED completion must NOT trip the bail-branch reconcile
// (which would clobber a just-finalized count with Core's lineside snapshot).
// The reconcile's signature values (bin 555 / uop 77) must not appear.
func TestRegression_ConfirmedCompletionDoesNotReconcile(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeTwoRobot)

	eng := testEngine(t, db)
	eng.wireEventHandlers()
	eng.setAskKinds([]string{protocol.AskReseat})
	answerChangeovers(eng)

	changeover, _ := startChangeover(t, eng, db, processID, toStyleID)
	task, _ := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	orderID := *task.NextMaterialOrderID

	rt, _ := db.GetProcessNodeRuntime(nodeID)
	staleBin := int64(999)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBin(nodeID, rt.ActiveClaimID, &staleBin, 5), "seed active bin")

	// Drive to CONFIRMED (success), not cancelled/failed.
	db.UpdateOrderStatus(orderID, string(orders.StatusConfirmed))
	order, _ := db.GetOrder(orderID)
	eng.Events.Emit(Event{Type: EventOrderCompleted, Payload: OrderCompletedEvent{
		OrderID:       orderID,
		OrderUUID:     order.UUID,
		OrderType:     order.OrderType,
		ProcessNodeID: &nodeID,
	}})
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "read node")
	if n := answerReseats(t, eng, physicalLanding(node.CoreNodeName, 555, 77, 9)); n != 0 {
		t.Errorf("a confirmed completion asked Core for %d reseat(s), want none", n)
	}

	post, _ := db.GetProcessNodeRuntime(nodeID)
	if post.ActiveBinID != nil && *post.ActiveBinID == 555 {
		t.Errorf("ActiveBinID = 555: the reconcile fired on a confirmed completion (should not)")
	}
	if post.RemainingUOPCached == 77 {
		t.Errorf("RemainingUOPCached = 77: the reconcile fired on a confirmed completion (should not)")
	}
}

// TestCancelReconcile_RecordsTheReboundCarriersIdentity: the reconcile rebinds
// the slot to the carrier Core says is there and records that carrier's part
// through the doorway, so a changeover planned from what stands on the node,
// or the evacuation aim, acts on the right carrier. The rebind is Core's
// landing, so the identity is the landing's (CarrierFromLanding); no Core
// answering the reseat leaves the seat as it is.
func TestCancelReconcile_RecordsTheReboundCarriersIdentity(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, _ := seedPhase3SwapScenario(t, db)
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "process node")
	eng := testEngine(t, db)

	// The previous carrier, known, as its landing recorded it.
	eng.recordLinesideCarrier(nodeID, node.CoreNodeName, domain.KnownCarrier("PART-OLD"), domain.CarrierFromLanding)
	before, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime before")

	// A Core that does not answer the reseat: nothing is asked, nothing moves.
	eng.reconcileActiveBinAfterCancel(nodeID)
	if n := answerReseats(t, eng, func(string) *protocol.BinLanded { return nil }); n != 0 {
		t.Fatalf("asked a Core that does not answer the reseat %d time(s)", n)
	}
	rt, rerr := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, rerr, "read runtime")
	if string(rt.LinesidePayloadCode) != "PART-OLD" ||
		!sameBin(rt.ActiveBinID, before.ActiveBinID) {
		t.Errorf("no reseat answered, the seat moved: bin %v part %q", rt.ActiveBinID, rt.LinesidePayloadCode)
	}

	eng.setAskKinds([]string{protocol.AskReseat})
	answerChangeovers(eng)
	eng.reconcileActiveBinAfterCancel(nodeID)
	answerReseats(t, eng, func(n string) *protocol.BinLanded {
		return &protocol.BinLanded{BinID: 555, CoreNodeName: n, Count: 40, Epoch: 3, PlacedSeq: 1 << 40,
			PayloadCode: "PART-NEW", PayloadKnown: true}
	})

	post, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime after")
	if post.ActiveBinID == nil || *post.ActiveBinID != 555 {
		t.Errorf("active bin after the reseat = %v, want 555", post.ActiveBinID)
	}
	if !post.LinesidePayloadKnown || string(post.LinesidePayloadCode) != "PART-NEW" {
		t.Errorf("identity after the rebind = %q (known %v), want PART-NEW — the rebound carrier's part, "+
			"not the previous occupant's", post.LinesidePayloadCode, post.LinesidePayloadKnown)
	}
	if post.LinesideSource != string(domain.CarrierFromLanding) {
		t.Errorf("identity source = %q, want %q", post.LinesideSource, domain.CarrierFromLanding)
	}
}

// TestReseatAnswer_ALateNoneClearsOnlyWhatTheAskSaw: a reseat answer of no
// carrier is Core's read at the moment of the ask, and a cart can land at the
// seat after it. The answer must leave the seat alone unless the seat still
// holds what the ask saw: an answer for an ask this Edge does not hold (sent
// before a restart) saw nothing of this seat, and an ask that saw cart A bound
// at stamp 5 says nothing of A lifted and set down again at stamp 9. The held
// ask is the changeover cancel's (reconcileActiveBinAfterCancel), the one
// reseat asker; Core's answers are answerReseats'.
func TestReseatAnswer_ALateNoneClearsOnlyWhatTheAskSaw(t *testing.T) {
	t.Parallel()
	const a = int64(9201)
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, eng *Engine, nodeID int64, node string)
	}{
		{"an answer for an ask this Edge does not hold", func(t *testing.T, eng *Engine, _ int64, node string) {
			eng.HandleBinLanded(landing(node, a, 1, 40, "PART-RSN", 5))
			body, err := json.Marshal(protocol.ReseatAnswer{Node: node})
			testutil.MustNoErr(t, err, "encode the answer")
			eng.HandleEdgeAnswer(&protocol.Envelope{Type: protocol.TypeData, CorID: "an-ask-this-edge-never-sent"},
				&protocol.EdgeAnswer{Kind: protocol.AskReseat, Status: protocol.AnswerOK, Body: body})
		}},
		{"the cart the ask saw, lifted and set down again", func(t *testing.T, eng *Engine, nodeID int64, node string) {
			eng.HandleBinLanded(landing(node, a, 1, 40, "PART-RSN", 5))
			eng.reconcileActiveBinAfterCancel(nodeID)
			testutil.MustNoErr(t, eng.carrierLeft(nodeID, node), "the lift of A")
			eng.HandleBinLanded(landing(node, a, 2, 40, "PART-RSN", 9))
			if n := answerReseats(t, eng, func(string) *protocol.BinLanded { return nil }); n != 1 {
				t.Fatalf("answered %d reseat asks, want the cancel's one", n)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			eng := testEngine(t, db)
			eng.setAskKinds([]string{protocol.AskReseat})
			answerChangeovers(eng)
			_, nodeID, _, _ := emptySeat(t, eng, "RSN", "PART-RSN", 100)
			tc.run(t, eng, nodeID, "RSN-NODE")

			rt := runtimeOf(t, eng, nodeID)
			if rt.ActiveBinID == nil || *rt.ActiveBinID != a || rt.RemainingUOPCached != 40 {
				t.Errorf("after a reseat answer of no carrier the seat holds %v at %d, want cart %d at 40: the answer "+
					"cleared a cart the ask did not see", rt.ActiveBinID, rt.RemainingUOPCached, a)
			}
		})
	}
}

func sameBin(a, b *int64) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }
