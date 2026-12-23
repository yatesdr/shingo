package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// changeover_cancel_start_test.go: START and the orders already out, asserted
// through StartChangeover. The Edge cancels none of them: START asks Core what
// it would do with each order still bringing a bin to the changeover's nodes,
// confirms only when a robot is sent home with a bin, and writes the row with
// Core's act, whose answer plans the waiting positions (changeover_core_act.go).
// What Core does with each order is Core's to say:
// PIN: TestChangeoverOrders_EachOrderByWhatItsRobotHasDone

// seedSecondProcess creates an independent process + node, for asserting the
// cancel does not reach across process boundaries.
func seedSecondProcess(t *testing.T, db *store.DB) (processID, nodeID int64) {
	t.Helper()
	processID, err := db.CreateProcess("OTHER-PROC", "unrelated process", "", "", false)
	testutil.MustNoErr(t, err, "create other process")
	nodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "OTHER-NODE",
		Code:         "OTH1",
		Name:         "Other Node",
		Sequence:     1,
		Enabled:      true,
	})
	testutil.MustNoErr(t, err, "create other node")
	db.EnsureProcessNodeRuntime(nodeID)
	return processID, nodeID
}

// seedOrderAt creates an order attached to a node, drives it to the given
// status, and parks it in the node's active runtime slot.
//
// delivery_node is set to the node's CORE name as well as the process_node_id
// being attached, so the order is discoverable both by the runtime-slot surface
// and by the destination-keyed one. These tests specify what happens to the
// order, not how it was found.
func seedOrderAt(t *testing.T, db *store.DB, nodeID int64, coreNode, uuid, payload string, status protocol.Status) int64 {
	t.Helper()
	id, err := db.CreateOrder(uuid, orders.TypeMove, &nodeID, false, 1,
		coreNode, "", "SOURCE-OLD", protocol.Height{}, false, payload, "", "")
	testutil.MustNoErr(t, err, "create order "+uuid)
	testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(status)), "set status "+string(status))
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, &id, nil), "attach order to runtime")
	return id
}

func reloadStatus(t *testing.T, db *store.DB, orderID int64) protocol.Status {
	t.Helper()
	o, err := db.GetOrder(orderID)
	testutil.MustNoErr(t, err, "reload order")
	return o.Status
}

// TestChangeoverStart_NothingInFlightRefusesIt: an order at a changing node,
// at any status a robot can be in, neither refuses START nor is cancelled by
// the Edge: START writes its row with Core's act, and Core acts on the order
// (here a Core that picks nothing, so what the Edge does shows alone).
func TestChangeoverStart_NothingInFlightRefusesIt(t *testing.T) {
	t.Parallel()
	for _, status := range []protocol.Status{orders.StatusQueued, orders.StatusPending, orders.StatusInTransit,
		orders.StatusStaged, orders.StatusFaulted} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
			eng := testEngine(t, db)
			coreFor(t, eng).orders = pickNothing
			orderID := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-out-"+string(status), "PART-OLD", status)

			co, err := eng.StartChangeover(processID, toStyleID, "test", "", true)
			if err != nil {
				t.Fatalf("START refused with a %s order at the node: %v", status, err)
			}
			if got := reloadStatus(t, db, orderID); got != status {
				t.Errorf("the %s order is %s after START: the Edge cancels nothing, Core's act does", status, got)
			}
			acts := coreFor(t, eng).taken()
			if len(acts) != 1 || acts[0].kind != protocol.AskChangeoverAct || acts[0].ask.Changeover != co.ID {
				t.Errorf("Core was asked %+v, want the one act for changeover %d", acts, co.ID)
			}
		})
	}
}

// TestChangeoverStart_TheEdgeCancelsNeitherLegOfAPair: a queued leg's linked
// sibling, whatever it is doing, is left to Core: its act cancels the leg its
// rest brings a bin to, and the death rule takes the partner unless it has
// departed the line or set its bin down (resolveSwapPeer).
func TestChangeoverStart_TheEdgeCancelsNeitherLegOfAPair(t *testing.T) {
	t.Parallel()
	for _, status := range []protocol.Status{orders.StatusInTransit, orders.StatusStaged} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
			eng := testEngine(t, db)
			coreFor(t, eng).orders = pickNothing

			supplyID := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-queued-supply", "PART-OLD", orders.StatusQueued)
			evacID, err := db.CreateOrder("uuid-moving-evac", orders.TypeComplex, &nodeID, false, 1,
				"CO-NODE", "", "SOURCE-OLD", protocol.Height{}, false, "PART-OLD", "", "")
			testutil.MustNoErr(t, err, "create evac leg")
			testutil.MustNoErr(t, db.UpdateOrderStatus(evacID, string(status)), "the evac's status")
			testutil.MustNoErr(t, db.LinkOrderSiblings(supplyID, evacID), "link siblings")
			testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, &supplyID, &evacID), "attach both legs")

			if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
				t.Fatalf("START refused with the queued leg's sibling %s: %v", status, err)
			}
			if got := reloadStatus(t, db, supplyID); got != orders.StatusQueued {
				t.Errorf("queued supply = %s, want queued: Core's act ends it", got)
			}
			if got := reloadStatus(t, db, evacID); got != status {
				t.Errorf("its %s sibling = %s, want as it was", status, got)
			}
		})
	}
}

// TestChangeoverStart_ARefusedStartHasWrittenNothing: a START that is refused
// or not confirmed has changed nothing. Core's look finds a robot it would
// send home with a bin, so START asks the operator to confirm: no changeover,
// the post-cutover flag standing, the queued order as it was, no act asked. A
// Core that will not answer the act refuses START the same way, in the
// operator's words.
func TestChangeoverStart_ARefusedStartHasWrittenNothing(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, fromStyleID, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)
	core := coreFor(t, eng)
	core.orders = func(string, protocol.ChangeoverAsk) []protocol.ChangeoverOrder {
		return []protocol.ChangeoverOrder{{OrderUUID: "uuid-moving", Node: "CO-NODE", Robot: "AMR-1",
			Verdict: protocol.ChangeoverRedirect}}
	}

	earlier, err := db.InsertCompletedChangeover(processID, &fromStyleID, fromStyleID, "test", "test", "an earlier cutover")
	testutil.MustNoErr(t, err, "an earlier changeover")
	testutil.MustNoErr(t, db.SetChangeoverVerifyMismatch(earlier, "CATID-OTHER"), "flag it")
	queued := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-queued", "PART-OLD", orders.StatusQueued)
	unchanged := func(why string) {
		t.Helper()
		if got := reloadStatus(t, db, queued); got != orders.StatusQueued {
			t.Errorf("%s: the queued order = %s, want queued as it was", why, got)
		}
		if _, ok := eng.PostCutoverFlag(processID); !ok {
			t.Errorf("%s: the post-cutover flag was cleared", why)
		}
		if co, err := db.GetActiveProcessChangeover(processID); err == nil && co != nil {
			t.Errorf("%s: a changeover is open: %+v", why, co)
		}
	}

	_, err = eng.StartChangeover(processID, toStyleID, "test", "", false)
	var confirm *ChangeoverConfirm
	if !errors.As(err, &confirm) || confirm.Sentence != "1 robot in process. It will be sent home with its bin." {
		t.Fatalf("START with a robot to send home = %v, want the confirm", err)
	}
	unchanged("not confirmed")
	for _, a := range core.taken() {
		if a.kind != protocol.AskChangeoverLook {
			t.Errorf("Core was asked %s before CONFIRM, want the look alone", a.kind)
		}
	}

	// A Core that will not answer the act refuses START in the operator's
	// words, having asked nothing: one older than this Edge (its ack names
	// every kind but the changeover's), and none heard since this Edge started.
	var older []string
	for _, k := range protocol.AskKinds() {
		if k != protocol.AskChangeoverLook && k != protocol.AskChangeoverAct {
			older = append(older, k)
		}
	}
	for _, c := range []struct {
		name, want string
		ack        func()
	}{
		{"a Core older than this Edge",
			"cannot start changeover — Core must be updated before a changeover can start; nothing was changed",
			func() { eng.setAskKinds(older) }},
		// START's words name no button: the station's reads Start (or CONFIRM),
		// the Changeover page's Start Changeover, the health strip's Start
		// changeover to its style.
		{"no Core heard yet", "cannot start changeover — Core has not answered, nothing was done",
			func() { beforeAnyAck(eng) }},
	} {
		c.ack()
		asked := len(core.taken())
		if _, err := eng.StartChangeover(processID, toStyleID, "test", "", true); err == nil || err.Error() != c.want {
			t.Errorf("START with %s = %v, want %q", c.name, err, c.want)
		}
		if n := len(core.taken()) - asked; n != 0 {
			t.Errorf("START with %s asked Core %d times, want none", c.name, n)
		}
		unchanged(c.name)
	}

	// Its look asked and not answered within the wait: no tap is held, so the
	// words say what Core did, not that the station waits.
	eng.setAskKinds(protocol.AskKinds())
	eng.asks.mu.Lock()
	eng.asks.waitClock = waitRunOut{clock.Real()} // the scripted Core off, no answer comes
	eng.asks.mu.Unlock()
	want := "cannot start changeover — Core has not answered, nothing was done"
	if _, err := eng.StartChangeover(processID, toStyleID, "test", "", false); err == nil || err.Error() != want ||
		!errors.Is(err, ErrAskPending) {
		t.Errorf("START with its look unanswered = %v, want %q", err, want)
	}
	unchanged("its look unanswered")
}

// TestChangeoverConfirm_ARefusalAtItsDecideHasWrittenNothing: CONFIRM decides
// again under its locks (confirmChangeover) before it writes, so a refusal
// there leaves nothing behind: here the first changeover of a marked press,
// whose paired position has no process_nodes row, with nowhere for the leaving
// bins to go. No row is made for the position, no changeover opens, and Core is
// asked nothing.
func TestChangeoverConfirm_ARefusalAtItsDecideHasWrittenNothing(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, fromStyleID, toStyleID := seedMarkedPressScenario(t, db)
	_, err := db.DB.Exec(`UPDATE style_node_claims SET outbound_destination = '' WHERE style_id = ?`, fromStyleID)
	testutil.MustNoErr(t, err, "no destination for the leaving bins")
	eng := testEngine(t, db)
	coreNeverAnswers(t, eng)
	before, err := db.ListPendingOutbox(100)
	testutil.MustNoErr(t, err, "the outbox before")

	_, _, _, err = eng.confirmChangeover(processID, toStyleID, "test", "")
	if err == nil || !strings.Contains(err.Error(), "Outbound destination") {
		t.Fatalf("CONFIRM of a trip with nowhere to take the leaving bin = %v, want the refusal naming it", err)
	}
	nodes, err := db.ListProcessNodesByProcess(processID)
	testutil.MustNoErr(t, err, "the process's nodes")
	for _, n := range nodes {
		if n.CoreNodeName == "PRESS-B" {
			t.Errorf("a refused CONFIRM made a row for the press's position PRESS-B (%+v)", n)
		}
	}
	if co, err := db.GetActiveProcessChangeover(processID); err == nil && co != nil {
		t.Errorf("a refused CONFIRM opened a changeover: %+v", co)
	}
	after, err := db.ListPendingOutbox(100)
	testutil.MustNoErr(t, err, "the outbox after")
	if len(after) != len(before) {
		t.Errorf("a refused CONFIRM queued %d message(s), want none", len(after)-len(before))
	}
	if asked := coreFor(t, eng).taken(); len(asked) != 0 {
		t.Errorf("a refused CONFIRM asked Core %+v, want nothing", asked)
	}
}

// TestChangeoverStart_ARefusedActIsShownOnTheWaitingPositions: a changing
// position an old order works waits (NodeTaskWaiting), so the cutover waits
// too. Core refusing START's act changes none of that, and plans nothing: the
// person is told, on the waiting position's note and by the changeover event
// the stations refresh on; Retry on a waiting position is refused, asking
// nothing; the old order's end plans the position. The look and the act name
// the changing node.
func TestChangeoverStart_ARefusedActIsShownOnTheWaitingPositions(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)
	eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
	eng.wireEventHandlers()
	seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-old-leg", "PART-OLD", orders.StatusQueued)
	var toldMu sync.Mutex
	var told []string
	eng.Events.Subscribe(func(ev Event) {
		if p, ok := ev.Payload.(ChangeoverChangedEvent); ok && ev.Type == EventChangeoverChanged && p.ProcessID == processID {
			toldMu.Lock()
			told = append(told, p.Action)
			toldMu.Unlock()
		}
	})
	core := coreFor(t, eng)
	core.refuseAct = "Core is busy"

	co, err := eng.StartChangeover(processID, toStyleID, "test", "", false)
	testutil.MustNoErr(t, err, "START")
	if asks := core.taken(); len(asks) != 2 || asks[0].kind != protocol.AskChangeoverLook ||
		!slices.Contains(asks[0].ask.Nodes, "CO-NODE") || asks[1].ask.Changeover != co.ID {
		t.Fatalf("Core was asked %+v, want the look then the act, naming CO-NODE", asks)
	}
	task, err := db.GetChangeoverNodeTaskByNode(co.ID, nodeID)
	testutil.MustNoErr(t, err, "the node's task")
	if task.State != domain.NodeTaskWaiting || task.NextMaterialOrderID != nil {
		t.Fatalf("the task after a refused act is %s with leg %v, want waiting with none", task.State, task.NextMaterialOrderID)
	}
	if !strings.Contains(task.SkipNote, "Core refused") || !strings.Contains(task.SkipNote, "Core is busy") {
		t.Errorf("the waiting position's note after a refused act = %q, want it to say Core refused, and why",
			task.SkipNote)
	}
	toldMu.Lock()
	if !slices.Contains(told, "act-refused") {
		t.Errorf("the stations were told %v after a refused act, want act-refused", told)
	}
	toldMu.Unlock()
	ok, _, err := eng.canCompleteChangeover(co.ID)
	testutil.MustNoErr(t, err, "the cutover's gate")
	if ok {
		t.Error("the cutover may complete with a position waiting on its old order")
	}

	asked := len(core.taken())
	if err := eng.ReplanChangeoverNode(processID, nodeID); err == nil || !strings.Contains(err.Error(), "is waiting") {
		t.Errorf("Retry on a waiting position = %v, want it refused: the position is planned when its old order ends", err)
	}
	if n := len(core.taken()) - asked; n != 0 {
		t.Errorf("Retry on a waiting position asked Core %d times, want none", n)
	}
	core.end(t, eng, "CO-PROC", protocol.ChangeoverOrder{OrderUUID: "uuid-old-leg"})
	task, err = db.GetChangeoverNodeTaskByNode(co.ID, nodeID)
	testutil.MustNoErr(t, err, "the node's task")
	if task.State == domain.NodeTaskWaiting || task.NextMaterialOrderID == nil {
		t.Errorf("the task after its old order ended is %s with leg %v, want planned with its leg", task.State, task.NextMaterialOrderID)
	}
}

// TestChangeoverStart_AnExpiredActIsAskedAgainWhenCoreAnswers: START's act is
// sent while an old order still works a changing position, and Core is away
// past the act's life. When Core answers again the act is asked again by
// itself, on either sign of the loss, as a CANCEL's is
// (TestChangeoverCancel_AnExpiredActIsAskedAgainWhenCoreAnswers), and the
// changeover goes on as when Core took the act in its life: the old order is
// ended, and its position planned.
func TestChangeoverStart_AnExpiredActIsAskedAgainWhenCoreAnswers(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		lost func(eng *Engine, coID int64, sent protocol.Envelope) // nil: the act is not lost
	}{
		{"Core answers the act in its life", nil},
		{"Core answers the act it got too late", func(eng *Engine, _ int64, sent protocol.Envelope) {
			eng.HandleEdgeAnswer(answerTo(&sent), &protocol.EdgeAnswer{Kind: protocol.AskChangeoverAct,
				Status: protocol.AnswerExpired, Sentence: "the request reached Core too late — nothing was done"})
		}},
		{"Core's ack after the act's forget time", func(eng *Engine, coID int64, _ protocol.Envelope) {
			eng.asks.mu.Lock()
			for _, p := range eng.asks.pending {
				if p.starts == coID {
					p.expires = clock.Now().Add(-time.Second)
				}
			}
			eng.asks.mu.Unlock()
			ackHeld(eng)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
			eng := testEngineWithOrderBridge(t, db)
			oldID := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-old-leg", "PART-OLD", orders.StatusQueued)
			core := coreFor(t, eng)
			core.holdActs(true)
			co, err := eng.StartChangeover(processID, toStyleID, "test", "", true)
			testutil.MustNoErr(t, err, "START")
			acts := actsOnOutbox(t, eng)
			if len(acts) != 1 || acts[0].ask.Changeover != co.ID {
				t.Fatalf("fixture: acts on the outbox after START = %+v, want its one", acts)
			}

			if c.lost != nil {
				testutil.MustNoErr(t, db.AckOutbox(acts[0].id), "the act, sent")
				c.lost(eng, co.ID, acts[0].env)
				c.lost(eng, co.ID, acts[0].env)
				if n := len(actsOnOutbox(t, eng)); n != 1 {
					t.Errorf("Core heard again: %d act(s) asked again, want 1 for the one expiry", n)
				}
			}
			core.holdActs(false)
			core.answer(t, eng)

			old, err := db.GetOrder(oldID)
			testutil.MustNoErr(t, err, "the old order")
			if old.Status != orders.StatusCancelled {
				t.Errorf("with Core answering again the old order reads %s, want cancelled by the changeover", old.Status)
			}
			tk, err := db.GetChangeoverNodeTaskByNode(co.ID, nodeID)
			testutil.MustNoErr(t, err, "the position's task")
			if tk.State == domain.NodeTaskWaiting || tk.NextMaterialOrderID == nil {
				t.Errorf("with Core answering again the position reads %s, note %q, want it planned with its leg",
					taskReads(tk), tk.SkipNote)
			}
		})
	}
}

// TestChangeoverStart_LeavesAnotherProcessAlone scopes the act. A changeover
// on one process names only its own nodes to Core, so an order at another
// process's node, however similar it looks, is not ended by its act.
func TestChangeoverStart_LeavesAnotherProcessAlone(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	_, otherNodeID := seedSecondProcess(t, db)
	eng := testEngine(t, db)

	mine := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-mine", "PART-OLD", orders.StatusQueued)
	theirs := seedOrderAt(t, db, otherNodeID, "OTHER-NODE", "uuid-theirs", "PART-OLD", orders.StatusQueued)

	if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
		t.Fatalf("changeover refused: %v", err)
	}
	if got := reloadStatus(t, db, mine); got != orders.StatusCancelled {
		t.Errorf("own-process order = %s, want cancelled by Core's act", got)
	}
	if got := reloadStatus(t, db, theirs); got == orders.StatusCancelled {
		t.Error("an order at another process's node was cancelled: the act names this changeover's nodes alone")
	}
	for _, a := range coreFor(t, eng).taken() {
		if slices.Contains(a.ask.Nodes, "OTHER-NODE") {
			t.Errorf("the %s named another process's node: %v", a.kind, a.ask.Nodes)
		}
	}
}

// TestChangeoverStart_ClearsTheRuntimeSlotItCancelled: after Core's act ends
// an order the slot names no dead work. A pointer left at a cancelled order is
// the phantom-badge family: the board reads the slot, finds a terminal order
// and renders state for work that no longer exists. The invariant is not "the
// slot is empty": the order's end plans the waiting position
// (changeoverPoint), and the plan repoints the slots at the legs it creates
// (applyChangeoverPlan), so the fresh supply leg sits where the order was.
// The order's end reaches the engine as on a plant (wireEventHandlers).
func TestChangeoverStart_ClearsTheRuntimeSlotItCancelled(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)
	eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
	eng.wireEventHandlers()

	cancelledID := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-slotclear", "PART-OLD", orders.StatusQueued)

	if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
		t.Fatalf("changeover refused: %v", err)
	}
	if got := reloadStatus(t, db, cancelledID); got != orders.StatusCancelled {
		t.Fatalf("fixture: the queued order is %s, want cancelled by Core's act", got)
	}
	runtime, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "reload runtime")
	if runtime == nil {
		return
	}
	for _, slot := range []struct {
		name string
		id   *int64
	}{{"active", runtime.ActiveOrderID}, {"staged", runtime.StagedOrderID}} {
		if slot.id == nil {
			continue
		}
		o, gerr := db.GetOrder(*slot.id)
		if gerr != nil || o == nil {
			t.Errorf("%s slot points at order %d which does not load: %v", slot.name, *slot.id, gerr)
			continue
		}
		if orders.IsTerminal(protocol.Status(o.Status)) {
			t.Errorf("%s slot points at order %d in terminal status %s", slot.name, o.ID, o.Status)
		}
	}
}

// TestChangeoverStart_NoReleaseForALegCoreSendsHome: once Core has answered
// the act (here inside START's wait for it), the station view offers no
// RELEASE for a leg the act sends home: no ready purpose and no offer for the
// leg, while its robot is still parked staged at the station wait (Core
// holding the redirect for the fleet), and after Core's word with the new
// steps home; the leg's row reads sent home and released, so its tile says
// "Going home". From CONFIRM to the answer the position waits on Core and
// offers no RELEASE at all (TestChangeoverStart_NoReleaseWhileCoreActs).
// Core refusing a RELEASE that reaches it after the redirect is the backstop
// for a tap already in flight.
func TestChangeoverStart_NoReleaseForALegCoreSendsHome(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	spec := pairSpec{mode: protocol.SwapModeTwoRobot}
	h.steadyPair(spec)
	h.coreStagesAt("supply", 0)
	supply := h.order("supply")
	offered := func(when string) (ready bool, offer bool) {
		t.Helper()
		purposes, offers, err := h.eng.stationService.NodeReleaseOffers(h.nodeID)
		testutil.MustNoErr(t, err, "the node's offers "+when)
		for _, p := range purposes {
			ready = ready || p.Ready
		}
		_, offer = offers[fmt.Sprint(supply.ID)]
		return ready, offer
	}
	if ready, offer := offered("before START"); !ready || !offer {
		t.Fatalf("fixture: the parked supply is not offered RELEASE before START (ready %v, offer %v)", ready, offer)
	}

	toID, err := h.db.CreateStyle("SYN-NEXT", "", h.processID)
	testutil.MustNoErr(t, err, "the next style")
	_, err = h.db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spec.claimInput(toID, fxPartNext))
	testutil.MustNoErr(t, err, "its claim")
	_, err = h.eng.StartChangeover(h.processID, toID, "test", "", true)
	testutil.MustNoErr(t, err, "START, confirmed")
	if s := h.order("supply").Status; s != protocol.StatusStaged {
		t.Fatalf("fixture: the supply is %s after the act, want still parked staged", s)
	}
	if ready, offer := offered("after CONFIRM"); ready || offer {
		t.Errorf("after CONFIRM, Core sending the supply home: RELEASE ready %v, offer for the leg %v; want neither", ready, offer)
	}
	goingHome := func(when string) {
		t.Helper()
		if o := h.order("supply"); !o.SentHome || !o.ReleaseSent {
			t.Errorf("%s: the supply reads sent home %v, release sent %v; want both, so its tile says Going home",
				when, o.SentHome, o.ReleaseSent)
		}
	}
	goingHome("after CONFIRM")

	steps, err := h.eng.storedStepsOf(supply.ID)
	testutil.MustNoErr(t, err, "the supply's steps")
	at := slices.IndexFunc(steps, func(s protocol.ComplexOrderStep) bool { return s.Action == protocol.ActionWait })
	if at < 0 {
		t.Fatal("fixture: the supply has no wait")
	}
	home := append(slices.Clone(steps[:at+1]), protocol.ComplexOrderStep{Action: protocol.ActionDropoff, Node: "SYN-HOME"})
	o := h.order("supply")
	h.handler.HandleOrderUpdate(&protocol.Envelope{}, &protocol.OrderUpdate{OrderUUID: o.UUID,
		Status: string(protocol.StatusStaged), Version: o.CoreVersion + 1, Steps: &protocol.OrderSteps{Steps: home, Done: at}})
	if ready, offer := offered("after Core's word with the steps home"); ready || offer {
		t.Errorf("after Core's new steps home: RELEASE ready %v, offer for the leg %v; want neither", ready, offer)
	}
	goingHome("after Core's word with the steps home")
}

// TestChangeoverStart_NoReleaseWhileCoreActs: from the operator's CONFIRM until
// Core answers the act, the position waits (NodeTaskWaiting) and the
// changeover overrides a RELEASE there: no ready purpose, no offer for its
// legs, no swap-ready, and a tap that still arrives at the pair's, the order's
// or the node's door is refused having written nothing. Core's answer plans
// nothing: the supply it sends home still works the cell, so the position
// still waits.
func TestChangeoverStart_NoReleaseWhileCoreActs(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	spec := pairSpec{mode: protocol.SwapModeTwoRobot}
	h.steadyPair(spec)
	h.coreStagesAt("supply", 0)
	supply := h.order("supply")
	core := coreFor(t, h.eng)
	core.holdActs(true)
	toID, err := h.db.CreateStyle("SYN-NEXT", "", h.processID)
	testutil.MustNoErr(t, err, "the next style")
	_, err = h.db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spec.claimInput(toID, fxPartNext))
	testutil.MustNoErr(t, err, "its claim")
	co, err := h.eng.StartChangeover(h.processID, toID, "test", "", true)
	testutil.MustNoErr(t, err, "START, confirmed")
	task := func() domain.NodeTaskState {
		t.Helper()
		tk, err := h.db.GetChangeoverNodeTaskByNode(co.ID, h.nodeID)
		testutil.MustNoErr(t, err, "the position's task")
		return tk.State
	}
	if s := task(); s != domain.NodeTaskWaiting {
		t.Fatalf("fixture: the position's task is %s with Core's act unanswered, want waiting", s)
	}

	purposes, offers, err := h.eng.stationService.NodeReleaseOffers(h.nodeID)
	testutil.MustNoErr(t, err, "the node's offers")
	for _, p := range purposes {
		if p.Ready {
			t.Errorf("RELEASE %s is ready while Core decides the changeover's robots", p.Purpose)
		}
	}
	if len(offers) != 0 {
		t.Errorf("the node offers RELEASE for %v while Core decides the changeover's robots", offers)
	}
	view, err := h.eng.stationService.BuildView(context.Background(), h.stationID)
	testutil.MustNoErr(t, err, "the station's view")
	for i := range view.Nodes {
		if view.Nodes[i].Node.ID == h.nodeID && view.Nodes[i].SwapReady {
			t.Error("the tile is swap-ready while Core decides the changeover's robots")
		}
	}

	node, err := h.db.GetProcessNode(h.nodeID)
	testutil.MustNoErr(t, err, "the node")
	want := "RELEASE is not offered at " + node.CoreNodeName + " yet: Core is deciding what the changeover does with " +
		"the robots coming there, nothing was done"
	disp := ReleaseDisposition{CalledBy: "test"}
	for _, door := range []struct {
		name string
		tap  func() error
	}{
		{"the pair's", func() error { return h.eng.ReleaseStagedOrders(h.nodeID, disp) }},
		{"the order's", func() error { return h.eng.ReleaseOrderWithLineside(supply.ID, disp) }},
		{"the node's", func() error {
			_, err := h.eng.ReleaseChangeoverWaitForNode(h.processID, h.nodeID, disp)
			return err
		}},
	} {
		if err := door.tap(); err == nil || err.Error() != want {
			t.Errorf("RELEASE at %s door while Core decides = %v, want %q", door.name, err, want)
		}
		if o := h.order("supply"); o.ReleaseIntent != "" {
			t.Errorf("RELEASE at %s door wrote the supply's intent %q", door.name, o.ReleaseIntent)
		}
		if s := task(); s != domain.NodeTaskWaiting {
			t.Errorf("RELEASE at %s door moved the position's task to %s", door.name, s)
		}
	}

	core.holdActs(false)
	core.answer(t, h.eng)
	if s := task(); s != domain.NodeTaskWaiting {
		t.Errorf("the position is %s after Core's answer, the supply it sent home still working the cell; "+
			"want waiting: the answer plans nothing", s)
	}
}

// TestChangeoverStart_ARefusedActOffersTheStagedRobotsReleaseAgain: Core
// refuses START's act while the old supply stands staged at the changing
// position's wait. The act is no longer out there, so the RELEASE window
// closes: the supply is offered RELEASE again, as before START, though the
// position still waits for the old pair to clear.
func TestChangeoverStart_ARefusedActOffersTheStagedRobotsReleaseAgain(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	spec := pairSpec{mode: protocol.SwapModeTwoRobot}
	h.steadyPair(spec)
	h.coreStagesAt("supply", 0)
	supply := h.order("supply")
	offered := func(when string) bool {
		t.Helper()
		purposes, offers, err := h.eng.stationService.NodeReleaseOffers(h.nodeID)
		testutil.MustNoErr(t, err, "the node's offers "+when)
		ready := slices.ContainsFunc(purposes, func(p domain.ReleasePurpose) bool { return p.Ready })
		_, offer := offers[fmt.Sprint(supply.ID)]
		return ready && offer
	}
	if !offered("before START") {
		t.Fatal("fixture: the parked supply is not offered RELEASE before START")
	}
	coreFor(t, h.eng).refuseAct = "Core is busy"
	co := h.startOver(spec)
	if tk := h.positionTask(co); tk.State != domain.NodeTaskWaiting {
		t.Fatalf("fixture: after Core refused the act the position reads %s, want waiting", taskReads(tk))
	}
	if !offered("after Core refused the act") {
		t.Error("after Core refused START's act the supply staged at the position is not offered RELEASE, want it " +
			"offered as before START")
	}
}

// TestChangeoverConfirm_TheSentence: the confirm is one brief message, only
// when a robot is sent home with a bin, a faulted robot called out.
func TestChangeoverConfirm_TheSentence(t *testing.T) {
	t.Parallel()
	o := func(verdict, robot string) protocol.ChangeoverOrder {
		return protocol.ChangeoverOrder{Verdict: verdict, Robot: robot}
	}
	for _, tc := range []struct {
		look []protocol.ChangeoverOrder
		want string
	}{
		{nil, ""},
		{[]protocol.ChangeoverOrder{o(protocol.ChangeoverCancel, "")}, ""},
		{[]protocol.ChangeoverOrder{o(protocol.ChangeoverRedirect, "AMR-1"), o(protocol.ChangeoverRecover, "AMR-2"),
			o(protocol.ChangeoverCancel, "")}, "2 robots in process. Both will be sent home with their bins."},
		{[]protocol.ChangeoverOrder{o(protocol.ChangeoverRedirect, "AMR-1"), o(protocol.ChangeoverFaulted, "AMR-3")},
			"2 robots in process. One will be sent home with its bin. Robot AMR-3 has faulted: its job is cancelled " +
				"and recovery is tried. Get the team lead."},
	} {
		got := ""
		if c := changeoverConfirmFor(tc.look); c != nil {
			got = c.Sentence
		}
		if got != tc.want {
			t.Errorf("confirm for %+v = %q, want %q", tc.look, got, tc.want)
		}
	}
}

// TestChangeoverPlan_ParticipantsNeverContainALoaderNode: a changeover's node
// set is built from style claims, and a loader (domain.Loader) carries no
// style, no active_style_id and no swap mode, so a manual_swap loader window
// cannot enter it. That is why the cancel carries no swap-mode carve-out for
// loaders; a change that puts a loader node in the set fails here first.
func TestChangeoverPlan_ParticipantsNeverContainALoaderNode(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, _, toStyleID, _, _ := seedChangeoverScenario(t, db)

	// A manual_swap loader window on the same process, claimed by the ACTIVE
	// style — the shape the deleted carve-out was written to defend against.
	loaderNodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "SMN-LOADER",
		Code:         "SMN1",
		Name:         "Loader Window",
		Sequence:     2,
		Enabled:      true,
	})
	testutil.MustNoErr(t, err, "create loader node")
	db.EnsureProcessNodeRuntime(loaderNodeID)

	eng := testEngine(t, db)
	plan, err := eng.planChangeover(processID, toStyleID)
	testutil.MustNoErr(t, err, "plan changeover")

	for _, p := range plan.participants {
		if p.CoreNodeName == "SMN-LOADER" {
			t.Fatalf("a loader window entered plan.participants (role %q) — loaders do not "+
				"change over, and the cancel relies on that instead of a swap-mode clause. "+
				"If this is now legitimate, the carve-out discussion reopens", p.Role)
		}
	}
	for _, d := range plan.diffs {
		if d.CoreNodeName == "SMN-LOADER" {
			t.Fatal("a loader window entered plan.diffs — same invariant, one level down")
		}
	}
}

// startOver starts a changeover, confirmed, of the harness's process onto a
// new style whose claim at the front node is spec's for the next part.
func (h *relHarness) startOver(spec pairSpec) *processes.Changeover {
	h.t.Helper()
	toID, err := h.db.CreateStyle("SYN-NEXT", "", h.processID)
	testutil.MustNoErr(h.t, err, "the next style")
	_, err = h.db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spec.claimInput(toID, fxPartNext))
	testutil.MustNoErr(h.t, err, "its claim")
	co, err := h.eng.StartChangeover(h.processID, toID, "test", "", true)
	testutil.MustNoErr(h.t, err, "START, confirmed")
	return co
}

// positionTask is the front node's task in changeover co.
func (h *relHarness) positionTask(co *processes.Changeover) *processes.NodeTask {
	h.t.Helper()
	tk, err := h.db.GetChangeoverNodeTaskByNode(co.ID, h.nodeID)
	testutil.MustNoErr(h.t, err, "the position's task")
	return tk
}

// positionPlanned is whether a changing position's task has been planned: off
// waiting, with a leg made for it.
func positionPlanned(tk *processes.NodeTask) bool {
	return tk.State != domain.NodeTaskWaiting && (tk.NextMaterialOrderID != nil || tk.OldMaterialReleaseOrderID != nil)
}

// taskReads is a task's state and legs, for a failure line.
func taskReads(tk *processes.NodeTask) string {
	leg := func(id *int64) string {
		if id == nil {
			return "none"
		}
		return fmt.Sprint(*id)
	}
	return fmt.Sprintf("%s (supply %s, evac %s)", tk.State, leg(tk.NextMaterialOrderID), leg(tk.OldMaterialReleaseOrderID))
}

// coreEnds is Core's order.cancelled for a leg its changeover act ended, in
// the act's words, through the order manager as a plant's arrives.
func (h *relHarness) coreEnds(leg string) {
	h.t.Helper()
	p, err := h.db.GetProcess(h.processID)
	testutil.MustNoErr(h.t, err, "the process")
	coreFor(h.t, h.eng).end(h.t, h.eng, p.Name, protocol.ChangeoverOrder{OrderUUID: h.order(leg).UUID,
		Why: "its robot has lifted nothing"})
}

// coreSendsHome is Core's word with new steps for a leg parked at its first
// station wait: the steps up to that wait, then home, none of them at the
// front node.
func (h *relHarness) coreSendsHome(leg string) {
	h.t.Helper()
	o := h.order(leg)
	steps, err := h.eng.storedStepsOf(o.ID)
	testutil.MustNoErr(h.t, err, "the leg's steps")
	at := slices.IndexFunc(steps, func(s protocol.ComplexOrderStep) bool { return s.Action == protocol.ActionWait })
	if at < 0 {
		h.t.Fatalf("fixture: %s has no wait", leg)
	}
	home := append(slices.Clone(steps[:at+1]), protocol.ComplexOrderStep{Action: protocol.ActionDropoff, Node: "SYN-HOME"})
	h.handler.HandleOrderUpdate(&protocol.Envelope{}, &protocol.OrderUpdate{OrderUUID: o.UUID,
		Status: string(protocol.StatusStaged), Version: o.CoreVersion + 1, Steps: &protocol.OrderSteps{Steps: home, Done: at}})
}

// TestChangeoverStart_APositionIsPlannedOnceNothingOldWorksTheCell: Core's
// act is never answered. A changing position with no old order at it is
// planned at CONFIRM. A position an old swap pair works waits while a leg of
// the pair works the cell, and is planned once none does: the pair's last leg
// ending, lifting the old bin away (its pickup), or taken out of the process
// by Core's new steps. No answer and no Retry is needed.
func TestChangeoverStart_APositionIsPlannedOnceNothingOldWorksTheCell(t *testing.T) {
	t.Parallel()
	spec := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	t.Run("nothing old, at CONFIRM", func(t *testing.T) {
		t.Parallel()
		h := newRelHarness(t)
		h.seedNode(spec)
		coreFor(t, h.eng).holdActs(true)
		co := h.startOver(spec)
		if tk := h.positionTask(co); !positionPlanned(tk) {
			t.Errorf("a position with no old order at it reads %s after CONFIRM, Core's act "+
				"unanswered, want it planned", taskReads(tk))
		}
	})
	for _, c := range []struct {
		name        string
		first, last string
		clear       func(h *relHarness)
	}{
		{"the pair's last leg ends", "evac", "supply", func(h *relHarness) { h.coreEnds("supply") }},
		{"the pair's last leg lifts the old bin away", "supply", "evac", func(h *relHarness) { h.pickedUp("evac") }},
		{"Core's new steps take the pair's last leg out of the process", "evac", "supply",
			func(h *relHarness) { h.coreSendsHome("supply") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			h.steadyPair(spec)
			h.coreStagesAt("supply", 0)
			coreFor(t, h.eng).holdActs(true)
			co := h.startOver(spec)
			for _, when := range []string{"at CONFIRM", "with one leg of the old pair working the cell"} {
				if tk := h.positionTask(co); tk.State != domain.NodeTaskWaiting || positionPlanned(tk) {
					t.Fatalf("%s: the position reads %s, want waiting with none", when, taskReads(tk))
				}
				if when == "at CONFIRM" {
					h.coreEnds(c.first)
				}
			}
			c.clear(h)
			if o := h.order(c.last); orderWorksTheCell(o) {
				t.Fatalf("fixture: the old pair's %s reads %s, departed %v: it still works the cell", c.last, o.Status,
					o.Departed)
			}
			if tk := h.positionTask(co); !positionPlanned(tk) {
				t.Errorf("once no leg of the old pair works the cell the position reads %s, want it "+
					"planned", taskReads(tk))
			}
		})
	}
}

// TestChangeoverStart_CoresAnswerToTheActPlansNothing: Core answers START's
// act OK, inside START's wait, while a leg of the old swap pair at the
// changing position still works the cell: one it picked nothing for, or the
// staged supply it sends home and leaves running. The position stays waiting,
// with no leg made for it, until no leg of the old pair works the cell.
func TestChangeoverStart_CoresAnswerToTheActPlansNothing(t *testing.T) {
	t.Parallel()
	spec := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	for _, c := range []struct {
		name  string
		picks func(string, protocol.ChangeoverAsk) []protocol.ChangeoverOrder
		clear func(h *relHarness)
	}{
		{"it picks nothing", pickNothing, func(h *relHarness) { h.coreEnds("evac"); h.coreEnds("supply") }},
		{"it sends the staged supply home", nil, func(h *relHarness) { h.coreSendsHome("supply") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			h.steadyPair(spec)
			h.coreStagesAt("supply", 0)
			coreFor(t, h.eng).orders = c.picks
			co := h.startOver(spec)
			if asks := coreFor(t, h.eng).taken(); len(asks) == 0 || asks[len(asks)-1].kind != protocol.AskChangeoverAct {
				t.Fatalf("fixture: Core took %+v, want its act answered", asks)
			}
			if o := h.order("supply"); !orderWorksTheCell(o) {
				t.Fatalf("fixture: the old supply reads %s, departed %v: it no longer works the cell", o.Status, o.Departed)
			}
			if tk := h.positionTask(co); tk.State != domain.NodeTaskWaiting || positionPlanned(tk) {
				t.Errorf("after Core's answer, an old leg still working the cell, the position reads %s; "+
					"want waiting with none", taskReads(tk))
			}
			c.clear(h)
			for _, leg := range []string{"evac", "supply"} {
				if o := h.order(leg); orderWorksTheCell(o) {
					t.Fatalf("fixture: the old pair's %s reads %s, departed %v: it still works the cell", leg, o.Status,
						o.Departed)
				}
			}
			if tk := h.positionTask(co); !positionPlanned(tk) {
				t.Errorf("once no leg of the old pair works the cell the position reads %s, want it "+
					"planned", taskReads(tk))
			}
		})
	}
}

// TestChangeoverStart_AReleaseOfTheOldPairLeavesThePositionToPlan: Core has
// answered START's act, or refused it, and the old swap pair is still parked
// at the changing position, so RELEASE is offered there. The tap is the old
// pair's: the position keeps waiting, the cutover with it, and is planned once
// the pair has ended, however that goes: Core's cancel ahead of its answer to
// the RELEASE, a RELEASE refused first, or one taken and the pair run out.
//
// Scar: in a simulation RELEASE was tapped between Core's answer and its
// cancel of the old robot. The tap marked the changeover's position released.
// No robot was sent for it, and the cutover went through with the old part
// still on the line.
func TestChangeoverStart_AReleaseOfTheOldPairLeavesThePositionToPlan(t *testing.T) {
	t.Parallel()
	spec := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	ended := func(h *relHarness) { h.coreEnds("evac"); h.coreEnds("supply") }
	for _, c := range []struct {
		name    string
		refused bool // Core refuses START's act
		ends    func(h *relHarness)
	}{
		{"Core's cancel comes first", false, ended},
		{"Core refuses the RELEASE first", false, func(h *relHarness) {
			h.coreRefuses("supply", "invalid_state")
			h.coreRefuses("evac", "invalid_state")
			ended(h)
		}},
		{"Core refused the act and the pair runs out", true, func(h *relHarness) {
			h.coreConfirms("evac")
			h.coreConfirms("supply")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			h.steadyPair(spec)
			h.coreStagesAt("supply", 0)
			h.coreStagesAt("evac", 0)
			if core := coreFor(t, h.eng); c.refused {
				core.refuseAct = "Core is busy"
			} else {
				core.orders = pickNothing
			}
			co := h.startOver(spec)
			h.mark()
			testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, ReleaseDisposition{CalledBy: "test"}),
				"the position's RELEASE")
			if sent := h.releasedSinceMark(); len(sent) != 2 {
				t.Fatalf("fixture: the RELEASE sent %v, want both of the old pair", sent)
			}
			if tk := h.positionTask(co); tk.State != domain.NodeTaskWaiting {
				t.Errorf("RELEASE of the old pair moved the changeover's position to %s, want it still waiting", taskReads(tk))
			}
			c.ends(h)
			if tk := h.positionTask(co); !positionPlanned(tk) {
				t.Errorf("the old pair ended, the position reads %s; want it planned", taskReads(tk))
			}
		})
	}
}

// TestChangeoverStart_AcrossARestartAPositionIsPlannedOnceClear: the Edge
// restarts with START's act out, never answered. At boot a waiting position
// nothing old works (the old pair's ends written, the Edge down before it
// acted on them) is planned; one the old pair still works waits, and is
// planned when the pair ends after the restart.
func TestChangeoverStart_AcrossARestartAPositionIsPlannedOnceClear(t *testing.T) {
	t.Parallel()
	spec := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	for _, endedWhileDown := range []bool{true, false} {
		name := "the old pair ends after the restart"
		if endedWhileDown {
			name = "the old pair's ends written before the Edge went down"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			h.steadyPair(spec)
			h.coreStagesAt("supply", 0)
			coreFor(t, h.eng).holdActs(true)
			co := h.startOver(spec)
			if tk := h.positionTask(co); tk.State != domain.NodeTaskWaiting {
				t.Fatalf("fixture: the position reads %s at CONFIRM, the old pair working the cell; want waiting", tk.State)
			}
			if endedWhileDown {
				for _, leg := range []string{"evac", "supply"} {
					testutil.MustNoErr(t, h.db.UpdateOrderStatus(h.leg(leg), string(protocol.StatusCancelled)),
						"the "+leg+"'s end, written before the Edge went down")
				}
			}
			h.restart()
			coreFor(t, h.eng).holdActs(true)
			h.eng.restoreChangeoverState()
			if !endedWhileDown {
				if tk := h.positionTask(co); tk.State != domain.NodeTaskWaiting || positionPlanned(tk) {
					t.Fatalf("at boot, the old pair working the cell, the position reads %s; want "+
						"waiting with none", taskReads(tk))
				}
				h.coreEnds("evac")
				h.coreEnds("supply")
			}
			if tk := h.positionTask(co); !positionPlanned(tk) {
				t.Errorf("nothing old working the cell, the position reads %s after the restart; want "+
					"it planned", taskReads(tk))
			}
		})
	}
}
