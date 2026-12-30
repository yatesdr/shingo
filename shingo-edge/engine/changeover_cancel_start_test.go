package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/release"
	"shingoedge/store"
	"shingoedge/store/catalog"
	storeorders "shingoedge/store/orders"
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
			"cannot start changeover — Core must be updated, nothing was done",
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

	_, _, err = eng.confirmChangeover(processID, toStyleID, "test", "")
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

// takenBack asserts START of changeover coID was taken back: the changeover is
// cancelled, its tasks with it, the process runs the style it ran toward none,
// nothing of the changeover's own was ordered, its episode is closed, and the
// orders that were out, live, stand as they stood.
func (h *relHarness) takenBack(when string, coID int64, before []orderReads) {
	h.t.Helper()
	co, err := h.db.GetProcessChangeoverByID(coID)
	testutil.MustNoErr(h.t, err, "the changeover")
	if co.State != domain.ChangeoverCancelled {
		h.t.Errorf("%s: the changeover reads %s, want cancelled", when, co.State)
	}
	tasks, err := h.db.ListChangeoverNodeTasks(coID)
	testutil.MustNoErr(h.t, err, "its tasks")
	for _, tk := range tasks {
		if tk.State != domain.NodeTaskCancelled {
			h.t.Errorf("%s: %s reads %s, want cancelled", when, tk.NodeName, taskReads(&tk))
		}
	}
	p, err := h.db.GetProcess(h.processID)
	testutil.MustNoErr(h.t, err, "the process")
	if p.TargetStyleID != nil || p.ActiveStyleID == nil || co.FromStyleID == nil || *p.ActiveStyleID != *co.FromStyleID {
		h.t.Errorf("%s: the process runs %v toward %v, want the style it ran and none", when, p.ActiveStyleID, p.TargetStyleID)
	}
	if after := h.liveOrders(); !slices.Equal(after, before) {
		h.t.Errorf("%s: the live orders read %v, want them as before START: %v", when, after, before)
	}
	key := protocol.ChangeoverEpisodeKey(h.eng.cfg.StationID(), coID)
	if open, err := h.db.GetOpenDemandOrigin(key); err == nil && open != nil {
		h.t.Errorf("%s: the changeover's episode is still open", when)
	}
}

// orderReads is one live order as liveOrders reads it.
type orderReads struct {
	uuid       string
	status     protocol.Status
	cancelSent bool
}

// liveOrders is every live order, by id.
func (h *relHarness) liveOrders() []orderReads {
	h.t.Helper()
	live, err := h.db.ListActiveOrders()
	testutil.MustNoErr(h.t, err, "the live orders")
	slices.SortFunc(live, func(a, b domain.Order) int { return int(a.ID - b.ID) })
	out := make([]orderReads, 0, len(live))
	for _, o := range live {
		out = append(out, orderReads{o.UUID, o.Status, o.CancelSent})
	}
	return out
}

// TestChangeoverStart_ARefusedActTakesTheStartBack: Core refuses START's act.
// The changeover is taken back whole, whether the answer comes inside the
// tap's wait, after it, or after a restart with the act still unsent: no order
// of either style is ended or made, and the process runs on. The tap says Core
// refused and that nothing was changed; START pressed again starts.
func TestChangeoverStart_ARefusedActTakesTheStartBack(t *testing.T) {
	t.Parallel()
	spec := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	const why = "Core is busy"
	for _, c := range []struct {
		name string
		late func(h *relHarness) // the answer after START's wait; nil: inside it
	}{
		{"in the tap's wait", nil},
		{"after the tap's wait", func(h *relHarness) {
			core := coreFor(h.t, h.eng)
			core.refuseAct = why
			core.holdActs(false)
			core.answer(h.t, h.eng)
		}},
		{"after a restart, the act still on the outbox", func(h *relHarness) {
			h.restart()
			core := coreFor(h.t, h.eng)
			core.refuseAct = why
			h.eng.restoreChangeoverState()
			core.answer(h.t, h.eng)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			h.steadyPair(spec)
			h.coreStagesAt("supply", 0)
			h.coreStagesAt("evac", 0)
			toID := h.nextStyle(spec)
			before := h.liveOrders()
			core := coreFor(t, h.eng)
			if c.late == nil {
				core.refuseAct = why
			} else {
				core.holdActs(true)
			}
			_, err := h.eng.StartChangeover(h.processID, toID, "test", "", true)
			if c.late != nil {
				testutil.MustNoErr(t, err, "START, Core's act unanswered")
				c.late(h)
			} else if want := "cannot start changeover — Core refused it (" + why + "); nothing was changed"; err == nil || err.Error() != want {
				t.Errorf("START whose act Core refused = %v, want %q", err, want)
			}
			h.takenBack("Core refused START's act", latestChangeover(t, h.db, h.processID).ID, before)

			core = coreFor(t, h.eng)
			core.mu.Lock()
			core.refuseAct = ""
			core.mu.Unlock()
			co, err := h.eng.StartChangeover(h.processID, toID, "test", "", true)
			if err != nil || co.State != domain.ChangeoverActive {
				t.Errorf("START pressed again = %+v (%v), want it started", co, err)
			}
		})
	}
}

// twoPositions adds a second changing position, CO-NODE-2, to
// seedChangeoverScenario's process, in both styles, and returns its node.
func twoPositions(t *testing.T, db *store.DB, processID, from, to int64) int64 {
	t.Helper()
	id, err := db.CreateProcessNode(processes.NodeInput{ProcessID: processID, CoreNodeName: "CO-NODE-2", Code: "CO2",
		Name: "Second Node", Sequence: 2, Enabled: true})
	testutil.MustNoErr(t, err, "the second position")
	for style, part := range map[int64]string{from: "PART-OLD-2", to: "PART-NEW-2"} {
		_, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{StyleID: style,
			CoreNodeName: "CO-NODE-2", Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot, PayloadCode: part,
			UOPCapacity: 100, InboundSource: "SOURCE-2", InboundStaging: "IN-STAGING-2", OutboundDestination: "DEST-2"})
		testutil.MustNoErr(t, err, "the second position's claim")
	}
	_, err = db.EnsureProcessNodeRuntime(id)
	testutil.MustNoErr(t, err, "its runtime")
	return id
}

// TestChangeoverStart_ARefusalThatTakesNothingBack: only START's own act, held
// by this station, with every position still waiting, takes the START back. Any
// other refusal changes nothing: the changeover stays as it stood, and no
// position says Core refused anything.
func TestChangeoverStart_ARefusalThatTakesNothingBack(t *testing.T) {
	t.Parallel()
	refuses := func(t *testing.T, eng *Engine) {
		t.Helper()
		core := coreFor(t, eng)
		core.mu.Lock()
		core.refuseAct = "Core is busy"
		core.mu.Unlock()
		core.holdActs(false)
		core.answer(t, eng)
	}
	for _, c := range []struct {
		name   string
		holds  bool // START's own act is not answered
		refuse func(t *testing.T, f cancelFx) *Engine
		state  domain.ChangeoverState
	}{
		{"an act asked again, after a yes to START's", false, func(t *testing.T, f cancelFx) *Engine {
			f.core.holdActs(true)
			aMinute(f.eng)
			if n := len(actsOnOutbox(t, f.eng)); n != 1 {
				t.Fatalf("fixture: %d act(s) asked again, want 1", n)
			}
			refuses(t, f.eng)
			return f.eng
		}, domain.ChangeoverActive},
		{"START's act, a position ordered since it lapsed", true, func(t *testing.T, f cancelFx) *Engine {
			f.expired()
			f.eng.changeoverPoint(f.processID)
			if n := f.legs(t); n != 1 {
				t.Fatalf("fixture: %d position(s) ordered once the act lapsed, want the clear one", n)
			}
			refuses(t, f.eng)
			return f.eng
		}, domain.ChangeoverActive},
		{"START's act, sent before a restart", true, func(t *testing.T, f cancelFx) *Engine {
			sent := actsOnOutbox(t, f.eng)[0]
			f.sent(t)
			eng := f.restarted(t)
			eng.HandleEdgeAnswer(answerTo(&sent.env), &protocol.EdgeAnswer{Kind: protocol.AskChangeoverAct,
				Status: protocol.AnswerRefused, Sentence: "Core is busy"})
			return eng
		}, domain.ChangeoverActive},
		{"START's act, the changeover cut over by force since", true, func(t *testing.T, f cancelFx) *Engine {
			to := f.co.ToStyleID
			testutil.MustNoErr(t, f.eng.SetProcessActiveStyle(f.processID, &to), "the forced cutover")
			refuses(t, f.eng)
			return f.eng
		}, domain.ChangeoverCompleted},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, nodeID, from, to, _, _ := seedChangeoverScenario(t, db)
			twoPositions(t, db, processID, from, to)
			eng := testEngineWithOrderBridge(t, db)
			old := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-old-leg", "PART-OLD", orders.StatusQueued)
			core := coreFor(t, eng)
			core.orders = pickNothing
			core.holdActs(c.holds)
			co, err := eng.StartProcessChangeover(processID, to, "test", "")
			testutil.MustNoErr(t, err, "START")
			f := cancelFx{db: db, eng: eng, core: core, processID: processID, from: from, co: co}
			c.refuse(t, f)
			if now := changeoverRow(t, db, co.ID); now.State != c.state {
				t.Errorf("the changeover reads %s, want %s still", now.State, c.state)
			}
			for _, tk := range f.tasks(t) {
				if tk.State == domain.NodeTaskCancelled || strings.Contains(tk.SkipNote, "refused") {
					t.Errorf("%s reads %s, note %q; want it as it stood, no refusal said", tk.NodeName, taskReads(&tk), tk.SkipNote)
				}
			}
			if s := reloadStatus(t, db, old); s != orders.StatusQueued {
				t.Errorf("the old order reads %s, want it left queued", s)
			}
		})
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

// oldRobotsSaid opens a RELEASE's refusal, and the tile's sentence, at a
// position the changeover is still clearing (release.OldOrderAt).
const oldRobotsSaid = "RELEASE is not offered at " + fxPress + ": the changeover waits on Core to clear the robots"

// noRelease asserts the front node offers no RELEASE of legs, its live orders:
// no ready purpose, no offer, not swap-ready, the tile and the Orders page
// saying why; and that a tap that still arrives at the pair's door (with a
// pull and without) or a leg's own is refused in the same words, having
// written nothing.
func (h *relHarness) noRelease(when, why string, legs ...string) {
	h.t.Helper()
	purposes, offers, err := h.eng.stationService.NodeReleaseOffers(h.nodeID)
	testutil.MustNoErr(h.t, err, "the node's offers "+when)
	if len(offers) != 0 || slices.ContainsFunc(purposes, func(p domain.ReleasePurpose) bool { return p.Ready || p.Offer != nil }) {
		h.t.Errorf("%s: the node offers RELEASE %v, purposes %+v; want none", when, offers, purposes)
	}
	if ready, err := h.eng.stationService.NodeSwapReady(h.nodeID); err != nil || ready {
		h.t.Errorf("%s: the node reads swap-ready %v (%v), want not", when, ready, err)
	}
	if tile := h.tile(); tile.SwapReady || !strings.Contains(tile.ReleaseRefused, why) {
		h.t.Errorf("%s: the tile reads swap-ready %v, and of its RELEASE %q; want not ready, and %q", when, tile.SwapReady,
			tile.ReleaseRefused, why)
	}
	var rows []storeorders.Order
	for _, leg := range legs {
		rows = append(rows, *h.order(leg))
	}
	page, refused := h.eng.stationService.OrderReleaseOffers(rows)
	for _, o := range rows {
		if o.Status == protocol.StatusStaged && (page[o.ID] != nil || !strings.Contains(refused[o.ID], why)) {
			h.t.Errorf("%s: the Orders page's row of order %d offers %v, refusal %q; want none and %q", when, o.ID, page[o.ID],
				refused[o.ID], why)
		}
	}
	pull := ReleaseDisposition{Mode: DispositionCaptureLineside, LinesideCapture: map[string]int{fxPart: 7, fxPartNext: 20}, CalledBy: "test"}
	taps := map[string]func() error{}
	if len(legs) == 2 {
		taps["the pair's door"] = func() error { return h.eng.ReleaseStagedOrders(h.nodeID, ReleaseDisposition{CalledBy: "test"}) }
		taps["the pair's door, with a pull"] = func() error { return h.eng.ReleaseStagedOrders(h.nodeID, pull) }
	}
	for _, leg := range legs {
		taps["the "+leg+"'s door"] = func() error {
			return h.eng.ReleaseOrderWithLineside(h.leg(leg), ReleaseDisposition{CalledBy: "test", DeclareFull: true})
		}
	}
	for door, tap := range taps {
		h.mark()
		if err := tap(); err == nil || !strings.Contains(err.Error(), why) {
			h.t.Errorf("%s: RELEASE at %s = %v, want it refused: %q", when, door, err, why)
		}
		if sent := h.releasedSinceMark(); len(sent) != 0 {
			h.t.Errorf("%s: RELEASE at %s released %v, want nothing", when, door, sent)
		}
		for _, leg := range legs {
			if in := h.order(leg).ReleaseIntent; in != "" {
				h.t.Errorf("%s: RELEASE at %s was remembered on the %s: %s", when, door, leg, in)
			}
		}
		for _, part := range []string{fxPart, fxPartNext} {
			if n := h.pile(part); n != 0 {
				h.t.Errorf("%s: RELEASE at %s booked %d of %s to the lineside pile, want none", when, door, n, part)
			}
		}
	}
}

// tile is the front node's tile on its station's board.
func (h *relHarness) tile() domain.StationNodeView {
	h.t.Helper()
	view, err := h.eng.stationService.BuildView(context.Background(), h.stationID)
	testutil.MustNoErr(h.t, err, "the station's view")
	for i := range view.Nodes {
		if view.Nodes[i].Node.ID == h.nodeID {
			return view.Nodes[i]
		}
	}
	h.t.Fatal("the station's view has no tile for the front node")
	return domain.StationNodeView{}
}

// offersRead is what the front node offers RELEASE for, purposes and offers.
func (h *relHarness) offersRead() string {
	h.t.Helper()
	purposes, offers, err := h.eng.stationService.NodeReleaseOffers(h.nodeID)
	testutil.MustNoErr(h.t, err, "the node's offers")
	return fmt.Sprintf("%+v %+v", purposes, offers)
}

// TestChangeoverStart_NoReleaseWhileCoreActs: while an old order works a
// position the changeover changes, nothing at the position is offered RELEASE,
// and a tap that still arrives at any door is refused having written nothing.
// It holds from CONFIRM until the old orders are gone, whatever is known of
// Core's act: out, answered yes with the robots still there, lapsed
// unanswered, or out across a restart.
func TestChangeoverStart_NoReleaseWhileCoreActs(t *testing.T) {
	t.Parallel()
	spec := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	for _, c := range []struct {
		name string
		then func(h *relHarness)
	}{
		{"the act is out", func(*relHarness) {}},
		{"Core took the act, its cancels still to come", func(h *relHarness) {
			core := coreFor(h.t, h.eng)
			core.orders = pickNothing
			core.holdActs(false)
			core.answer(h.t, h.eng)
		}},
		{"the act lapsed unanswered", func(h *relHarness) { h.actsLapse() }},
		{"the Edge restarted with the act sent", func(h *relHarness) {
			for _, a := range actsOnOutbox(h.t, h.eng) {
				testutil.MustNoErr(h.t, h.db.AckOutbox(a.id), "the act, sent")
			}
			h.restart()
			coreFor(h.t, h.eng).holdActs(true)
			h.eng.restoreChangeoverState()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			h.steadyPair(spec)
			h.coreStagesAt("supply", 0)
			h.coreStagesAt("evac", 0)
			coreFor(t, h.eng).holdActs(true)
			setAskClock(h.eng, waitRunOut{clock.Real()}) // the tap of a START whose act is held
			co := h.startOver(spec)
			c.then(h)
			if tk := h.positionTask(co); tk.State != domain.NodeTaskWaiting {
				t.Fatalf("the position reads %s with the old pair working it, want waiting", taskReads(tk))
			}
			h.noRelease(c.name, oldRobotsSaid, "supply", "evac")
			if _, err := h.eng.ReleaseChangeoverWaitForNode(h.processID, h.nodeID, ReleaseDisposition{CalledBy: "test"}); err == nil ||
				!strings.Contains(err.Error(), "the changeover has not ordered its robots there yet") {
				t.Errorf("RELEASE at the changeover's door of a position it has not ordered for = %v, want that said", err)
			}
			if tk := h.positionTask(co); tk.State != domain.NodeTaskWaiting {
				t.Errorf("after the refused taps the position reads %s, want waiting still", taskReads(tk))
			}
			h.coreEnds("evac")
			h.coreEnds("supply")
			h.eng.reconcileDemand()
			if tk := h.positionTask(co); (c.name != "the act is out") != positionPlanned(tk) {
				t.Errorf("the old pair ended, the position reads %s; want it ordered once the act is answered or lapsed", taskReads(tk))
			}
		})
	}
}

// TestForcedCutover_TheOldRobotsLeftThereAreNotReleased: the old robots parked
// at a position still waiting, and the changeover past it: cut over by force,
// or Complete Station taken there. The new style runs the line, so their
// RELEASE is offered nowhere and refused at every door, and a robot ordered for
// the new style since is offered its own.
func TestForcedCutover_TheOldRobotsLeftThereAreNotReleased(t *testing.T) {
	t.Parallel()
	spec := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	for _, c := range []struct {
		name string
		past func(h *relHarness, co *processes.Changeover) error
	}{
		{"cut over by force", func(h *relHarness, co *processes.Changeover) error {
			return h.eng.SetProcessActiveStyle(h.processID, &co.ToStyleID)
		}},
		{"Complete Station", func(h *relHarness, _ *processes.Changeover) error {
			return h.eng.SwitchOperatorStationToTarget(h.processID, h.stationID)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			h.steadyPair(spec)
			h.coreStagesAt("supply", 0)
			h.coreStagesAt("evac", 0)
			coreFor(t, h.eng).orders = pickNothing
			co := h.startOver(spec)
			testutil.MustNoErr(t, c.past(h, co), c.name)
			if tk := h.positionTask(co); positionPlanned(tk) {
				t.Fatalf("fixture: the position reads %s, want nothing ordered for it", taskReads(tk))
			}
			h.noRelease(c.name, oldRobotsSaid, "supply", "evac")
			h.coreEnds("evac")
			h.coreEnds("supply")
			if tile := h.tile(); tile.ReleaseRefused != "" {
				t.Errorf("the old robots gone, the tile still says %q", tile.ReleaseRefused)
			}
		})
	}
}

// TestChangeoverStart_ARefusedStartIsSaidOnTheTiles: after Core refuses START,
// each position it would have changed says so on its tile, in the sentence
// START answers with, the old robots there or not, and in the page's own field;
// it goes after ten minutes, and as soon as another changeover starts.
func TestChangeoverStart_ARefusedStartIsSaidOnTheTiles(t *testing.T) {
	t.Parallel()
	spec := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	const want = "cannot start changeover — Core refused it (Core is busy); nothing was changed"
	refused := func(t *testing.T, ended bool) (*relHarness, int64) {
		t.Helper()
		h := newRelHarness(t)
		h.steadyPair(spec)
		h.coreStagesAt("supply", 0)
		h.coreStagesAt("evac", 0)
		toID := h.nextStyle(spec)
		coreFor(t, h.eng).refuseAct = "Core is busy"
		if said := h.tile().StartRefused; said != "" {
			t.Errorf("before START the tile says %q", said)
		}
		if _, err := h.eng.StartChangeover(h.processID, toID, "test", "second shift", true); err == nil {
			t.Fatal("fixture: START was accepted")
		}
		if ended {
			h.coreEnds("evac")
			h.coreEnds("supply")
		}
		raw, err := json.Marshal(h.tile())
		testutil.MustNoErr(t, err, "the tile's JSON")
		var said struct {
			StartRefused string `json:"start_refused"`
		}
		testutil.MustNoErr(t, json.Unmarshal(raw, &said), "read it")
		if said.StartRefused != want {
			t.Errorf("after Core refused START the tile says %q, want %q (the old robots ended: %v)", said.StartRefused, want, ended)
		}
		return h, toID
	}
	t.Run("ten minutes", func(t *testing.T) {
		t.Parallel()
		h, _ := refused(t, false)
		_, err := h.db.DB.Exec(`UPDATE process_changeovers SET completed_at=?`,
			clock.Now().UTC().Add(-11*time.Minute).Format("2006-01-02 15:04:05"))
		testutil.MustNoErr(t, err, "eleven minutes on")
		if said := h.tile().StartRefused; said != "" {
			t.Errorf("eleven minutes on the tile still says %q", said)
		}
	})
	t.Run("started again", func(t *testing.T) {
		t.Parallel()
		h, toID := refused(t, true)
		core := coreFor(t, h.eng)
		core.mu.Lock()
		core.refuseAct = ""
		core.mu.Unlock()
		_, err := h.eng.StartChangeover(h.processID, toID, "test", "", true)
		testutil.MustNoErr(t, err, "START again")
		if said := h.tile().StartRefused; said != "" {
			t.Errorf("the changeover started, and the tile says %q", said)
		}
	})
}

// actsLapse puts every act out past its life and its forget time.
func (h *relHarness) actsLapse() { cancelFx{eng: h.eng}.expired() }

// TestChangeoverStart_ARefusedActOffersTheStagedRobotsReleaseAgain: Core
// refuses START's act while the old supply stands staged at the changing
// position's wait. The START is taken back, so the changeover is no longer
// open and the supply is offered RELEASE again as before START: the running
// style's own release.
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
	before := h.offersRead()
	coreFor(t, h.eng).refuseAct = "Core is busy"
	if _, err := h.eng.StartChangeover(h.processID, h.nextStyle(spec), "test", "", true); err == nil {
		t.Error("START whose act Core refused was accepted, want it refused")
	}
	if co, err := h.db.GetActiveProcessChangeover(h.processID); err == nil {
		t.Errorf("after Core refused START's act changeover %d is %s, want none open", co.ID, co.State)
	}
	if !offered("after Core refused the act") {
		t.Error("after Core refused START's act the supply staged at the position is not offered RELEASE, want it " +
			"offered as before START")
	}
	if after := h.offersRead(); after != before {
		t.Errorf("after Core refused START's act the node offers %s, want what it offered before START: %s", after, before)
	}
}

// TestChangeoverStart_TheOldRobotsReleaseIsNeverTheEnteringStyles: every way
// an old robot's RELEASE reads the style: the pile its pull is booked to, the
// pack a produce bin is judged and declared against, the line a Sequential
// release moves. While the position waits no such tap is taken; once Core
// refuses the act it is the running style's, as with no START at all.
//
// Scar: from CONFIRM until the old robots left, RELEASE read the entering
// style: 20 parts of the wrong part were booked, a full bin shipped short, and
// a Sequential line moved to its other side.
// cost: 14 leaves, each a station driven through START: the pile, the pack and the line moved are rows a RELEASE leaves.
func TestChangeoverStart_TheOldRobotsReleaseIsNeverTheEnteringStyles(t *testing.T) {
	t.Parallel()
	pull := ReleaseDisposition{Mode: DispositionCaptureLineside, LinesideCapture: map[string]int{fxPart: 12}, CalledBy: "test"}
	full := ReleaseDisposition{CalledBy: "test", DeclareFull: true}
	plain := ReleaseDisposition{CalledBy: "test"}
	two := protocol.SwapModeTwoRobot
	for _, c := range []struct {
		name              string
		mode              protocol.SwapMode
		role, next        protocol.ClaimRole
		count, pack, then int // the bin's count, its pack, the next style's
		disp              ReleaseDisposition
	}{
		{"consume, a pull", two, protocol.ClaimRoleConsume, protocol.ClaimRoleConsume, 42, 100, 100, pull},
		{"consume into produce, a pull", two, protocol.ClaimRoleConsume, protocol.ClaimRoleProduce, 42, 100, 100, pull},
		{"produce, a full bin, a bigger pack next", two, protocol.ClaimRoleProduce, protocol.ClaimRoleProduce, 100, 100, 200, plain},
		{"produce, a short bin, a smaller pack next", two, protocol.ClaimRoleProduce, protocol.ClaimRoleProduce, 60, 100, 50, plain},
		{"produce, RELEASE FULL", two, protocol.ClaimRoleProduce, protocol.ClaimRoleProduce, 42, 100, 100, full},
		{"single robot, consume", protocol.SwapModeSingleRobot, protocol.ClaimRoleConsume, protocol.ClaimRoleConsume, 42, 100, 100, plain},
		{"Sequential, produce", protocol.SwapModeSequential, protocol.ClaimRoleProduce, protocol.ClaimRoleProduce, 42, 100, 100, plain},
	} {
		// built is the old robots parked at the line; tapped, the RELEASE, and
		// all it wrote.
		legs := []string{"evac", "supply"}
		built := func(t *testing.T) *relHarness {
			h := newRelHarness(t)
			testutil.MustNoErr(t, h.db.UpsertPayloadCatalog(&catalog.CatalogEntry{ID: 1, Name: fxPart, Code: fxPart, UOPCapacity: c.pack}), "its pack")
			testutil.MustNoErr(t, h.db.UpsertPayloadCatalog(&catalog.CatalogEntry{ID: 2, Name: fxPartNext, Code: fxPartNext, UOPCapacity: c.then}), "the next pack")
			switch c.mode {
			case protocol.SwapModeSingleRobot:
				h.singleRobot(c.role)
				legs = []string{"swap"}
			case protocol.SwapModeSequential:
				h.sequentialAB(c.role, true)
				legs = []string{"removal"}
			default:
				h.steadyPair(pairSpec{mode: c.mode, role: c.role})
			}
			h.binAtPress(c.count)
			_, err := h.db.DB.Exec(`UPDATE style_node_claims SET strict_pack = 1`)
			testutil.MustNoErr(t, err, "strict pack")
			h.countAt(h.nodeID, c.count)
			for _, leg := range legs {
				h.coreStagesAt(leg, 0)
			}
			return h
		}
		tapped := func(h *relHarness) string {
			h.mark()
			var err error
			if len(legs) == 2 {
				err = h.eng.ReleaseStagedOrders(h.nodeID, c.disp)
			} else {
				err = h.eng.ReleaseOrderWithLineside(h.leg(legs[0]), c.disp)
			}
			out := h.outcome(err) + fmt.Sprintf(" | piles %d/%d", h.pile(fxPart), h.pile(fxPartNext))
			for _, leg := range legs {
				for _, rel := range h.releaseEnvelopes()[leg] {
					rel.OrderUUID = leg
					if rel.Disposition != nil {
						rel.Disposition.LogEra, rel.Disposition.LogID, rel.Disposition.Gen = 0, 0, 0
					}
					raw, _ := json.Marshal(rel)
					out += " | " + string(raw)
				}
			}
			if h.partnerID != 0 {
				out += " | " + h.activePull()
			}
			if err == nil && c.role == protocol.ClaimRoleProduce {
				row, _ := json.Marshal(releaseRowOf(h.t, h))
				out += " | " + string(row)
			}
			return out
		}
		starts := func(h *relHarness) (*processes.Changeover, error) {
			if c.mode == protocol.SwapModeSequential {
				return h.pairOver()
			}
			toID := h.nextStyle(pairSpec{mode: c.mode, role: c.next})
			_, err := h.db.DB.Exec(`UPDATE style_node_claims SET strict_pack = 1`)
			testutil.MustNoErr(h.t, err, "strict pack")
			return h.eng.StartChangeover(h.processID, toID, "test", "", true)
		}
		t.Run(c.name+"/the position waits", func(t *testing.T) {
			t.Parallel()
			h := built(t)
			coreFor(t, h.eng).orders = pickNothing
			co, err := starts(h)
			testutil.MustNoErr(t, err, "START")
			got := tapped(h)
			if !strings.HasPrefix(got, "refuse:old-robots") || !strings.Contains(got, "| rel=- | ingest=0 capred=0 | piles 0/0") {
				t.Errorf("RELEASE of the old robots at the waiting position: %s; want it refused having written nothing", got)
			}
			if h.partnerID != 0 && h.activePull() != "pull="+fxPress {
				t.Errorf("the refused RELEASE left the line at %s, want the front still", h.activePull())
			}
			for _, leg := range legs {
				h.coreEnds(leg)
			}
			// A Sequential line's pulling side is ordered at its partner's delivery.
			tasks, err := h.db.ListChangeoverNodeTasks(co.ID)
			testutil.MustNoErr(t, err, "the changeover's tasks")
			if !slices.ContainsFunc(tasks, func(tk processes.NodeTask) bool { return positionPlanned(&tk) }) {
				t.Errorf("the old robots ended and the position reads %s, want it ordered", taskReads(h.positionTask(co)))
			}
		})
		t.Run(c.name+"/Core refused the act", func(t *testing.T) {
			t.Parallel()
			want := tapped(built(t))
			h := built(t)
			coreFor(t, h.eng).refuseAct = "Core is busy"
			_, _ = starts(h)
			if got := tapped(h); got != want {
				t.Errorf("with the START taken back, RELEASE of the old robots:\n got %s\nwant %s, as with no START", got, want)
			}
		})
	}
}

// TestChangeoverCancel_KeepsThePointerAtALiveOldOrder: CANCEL of a changeover
// whose position still waits, the old robots parked at the line. They are the
// running style's again: a second request is refused for them, RELEASE goes as
// with no changeover at all, and a Sequential line's robot, once it lifts its
// bin, is followed by the one that brings the next.
func TestChangeoverCancel_KeepsThePointerAtALiveOldOrder(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		mode protocol.SwapMode
		role protocol.ClaimRole
		legs []string // the last lifts the line's bin
	}{
		{"two robots", protocol.SwapModeTwoRobot, protocol.ClaimRoleConsume, []string{"supply", "evac"}},
		{"single robot", protocol.SwapModeSingleRobot, protocol.ClaimRoleConsume, []string{"swap"}},
		{"Sequential", protocol.SwapModeSequential, protocol.ClaimRoleProduce, []string{"removal"}},
	} {
		// reads is what the line does with its old robots, from here on.
		reads := func(h *relHarness) string {
			ready, err := h.eng.stationService.NodeSwapReady(h.nodeID)
			testutil.MustNoErr(h.t, err, "swap-ready")
			var again error
			if c.role == protocol.ClaimRoleConsume {
				_, again = h.eng.RequestNodeMaterial(h.nodeID, 1)
			} else {
				_, again = h.eng.RequestProduceSwap(h.nodeID, 0)
			}
			out := fmt.Sprintf("swap-ready %v, offers %s, a second request: %v", ready, h.offersRead(), again)
			h.mark()
			if len(c.legs) == 2 {
				err = h.eng.ReleaseStagedOrders(h.nodeID, ReleaseDisposition{CalledBy: "test"})
			} else {
				err = h.eng.ReleaseOrderWithLineside(h.leg(c.legs[0]), ReleaseDisposition{CalledBy: "test"})
			}
			out += ", RELEASE: " + h.outcome(err)
			h.pickedUp(c.legs[len(c.legs)-1])
			live, err := h.db.ListActiveOrdersByProcessNode(h.nodeID)
			testutil.MustNoErr(h.t, err, "the line's orders")
			for _, o := range live {
				out += fmt.Sprintf(", %s to %s", o.OrderType, o.DeliveryNode)
			}
			return out
		}
		built := func(t *testing.T) *relHarness {
			h := newRelHarness(t)
			switch c.mode {
			case protocol.SwapModeSingleRobot:
				h.singleRobot(c.role)
			case protocol.SwapModeSequential:
				h.sequentialAB(c.role, true)
			default:
				h.steadyPair(pairSpec{mode: c.mode, role: c.role})
			}
			for _, leg := range c.legs {
				h.coreStagesAt(leg, 0)
			}
			return h
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			want := reads(built(t))
			h := built(t)
			coreFor(t, h.eng).orders = pickNothing
			var co *processes.Changeover
			if c.mode == protocol.SwapModeSequential {
				co = h.startPairOver()
			} else {
				co = h.startOver(pairSpec{mode: c.mode, role: c.role})
			}
			if tk := h.positionTask(co); tk.State != domain.NodeTaskWaiting {
				t.Fatalf("fixture: the position reads %s, want waiting", taskReads(tk))
			}
			testutil.MustNoErr(t, h.eng.CancelChangeover(h.processID, true), "CANCEL")
			if got := reads(h); got != want {
				t.Errorf("the changeover cancelled, the old robots:\n got %s\nwant %s, as with no changeover", got, want)
			}
		})
	}
}

// TestChangeoverStart_ARememberedReleaseWaitsForItsAct: RELEASE of the old
// pair is pressed and held (the light curtain) before START. Once the curtain
// clears, the held press goes nowhere while the position waits: Core's yes ends
// its robots and it never goes; with no answer it stays held; Core's refusal
// takes the START back, and it goes as the running style's.
func TestChangeoverStart_ARememberedReleaseWaitsForItsAct(t *testing.T) {
	t.Parallel()
	spec := pairSpec{mode: protocol.SwapModeTwoRobot}
	for _, c := range []struct {
		name string
		acts func(h *relHarness) // Core's answer, after START
		goes bool
	}{
		{"Core says yes", func(h *relHarness) {
			core := coreFor(h.t, h.eng)
			core.orders = pickNothing
			core.holdActs(false)
			core.answer(h.t, h.eng)
		}, false},
		{"no answer", func(h *relHarness) { h.actsLapse() }, false},
		{"Core refuses", func(h *relHarness) {
			core := coreFor(h.t, h.eng)
			core.refuseAct = "Core is busy"
			core.holdActs(false)
			core.answer(h.t, h.eng)
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			h.steadyPair(spec)
			h.coreStagesAt("supply", 0)
			h.coreStagesAt("evac", 0)
			h.armCurtain(curtainLive)
			var held *release.HeldError
			if err := h.eng.ReleaseStagedOrders(h.nodeID, ReleaseDisposition{CalledBy: "test"}); !errors.As(err, &held) {
				t.Fatalf("fixture: RELEASE under a live curtain = %v, want it held", err)
			}
			coreFor(t, h.eng).holdActs(true)
			h.startOver(spec)
			c.acts(h)
			h.mark()
			h.wl.set(curtainSafe)
			h.eng.fireIntents(h.nodeID, "test: the curtain clears")
			sent := h.releasedSinceMark()
			if goes := len(sent) == 2; goes != c.goes || (!goes && len(sent) != 0) {
				t.Errorf("the curtain cleared and the remembered RELEASE sent %v; want it to go: %v", sent, c.goes)
			}
			if c.goes {
				return
			}
			for _, leg := range []string{"evac", "supply"} {
				if o := h.order(leg); !strings.Contains(o.ReleaseHeld, "for the changeover") {
					t.Errorf("the %s's held RELEASE says %q, want it waiting for the changeover", leg, o.ReleaseHeld)
				}
				h.coreEnds(leg)
			}
			h.mark()
			h.eng.fireIntents(h.nodeID, "test: the robots ended")
			if sent := h.releasedSinceMark(); len(sent) != 0 {
				t.Errorf("Core ended the old robots and the remembered RELEASE sent %v, want nothing", sent)
			}
		})
	}
}

// TestRelease_NotOnceTheOrdersCancelIsSent: a person has pressed CANCEL on one
// of the pair's orders and Core has not answered. RELEASE is not offered and a
// tap is refused, having written nothing, at the pair's and the order's door;
// Core refusing the cancel offers it again.
func TestRelease_NotOnceTheOrdersCancelIsSent(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	h.steadyPair(pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume})
	h.coreStagesAt("supply", 0)
	h.coreStagesAt("evac", 0)
	// The orders are a Core's whose word the station waits for.
	_, err := h.db.DB.Exec(`UPDATE orders SET core_version = 1`)
	testutil.MustNoErr(t, err, "version the orders")
	before := h.offersRead()
	testutil.MustNoErr(t, h.eng.orderMgr.AskCancel(h.leg("evac"), orders.CancelAsk{By: domain.CancelByPerson, Who: "test"}), "CANCEL")
	if o := h.order("evac"); !o.CancelSent {
		t.Fatal("fixture: the evac's cancel is not out")
	}
	h.mark()
	for door, tap := range map[string]func() error{
		"the pair's": func() error { return h.eng.ReleaseStagedOrders(h.nodeID, ReleaseDisposition{CalledBy: "test"}) },
		"the order's": func() error {
			return h.eng.ReleaseOrderWithLineside(h.leg("evac"), ReleaseDisposition{CalledBy: "test"})
		},
	} {
		if err := tap(); err == nil || !strings.Contains(err.Error(), "its cancel has been sent") {
			t.Errorf("RELEASE at %s door with the evac's cancel out = %v, want it refused, the cancel named", door, err)
		}
	}
	if sent := h.releasedSinceMark(); len(sent) != 0 {
		t.Errorf("RELEASE with the evac's cancel out sent %v, want nothing", sent)
	}
	_, offers, err := h.eng.stationService.NodeReleaseOffers(h.nodeID)
	testutil.MustNoErr(t, err, "the offers")
	if _, ok := offers[fmt.Sprint(h.leg("evac"))]; ok {
		t.Error("the evac is offered RELEASE with its cancel out")
	}
	if h.tile().SwapReady {
		t.Error("the pair's tile is swap-ready with the evac's cancel out")
	}
	o := h.order("evac")
	in, err := domain.DecodeCancelIntent(o.CancelIntent)
	testutil.MustNoErr(t, err, "the cancel's intent")
	if !h.eng.orderMgr.RefuseCancel(in.Env, o.UUID, "The robot is at its drop") {
		t.Fatal("fixture: Core's refusal answered no cancel")
	}
	if after := h.offersRead(); after != before {
		t.Errorf("once the cancel is no longer out the node offers %s, want %s", after, before)
	}
}

// TestChangeoverStart_OrdersNothingUntilItsActIsAnswered: START's act is out
// and nothing old works the position. Nothing is ordered for it, so Core's
// refusal would have nothing to take back; Core's yes orders it, and so does
// the act lapsing unanswered, on the minute pass.
func TestChangeoverStart_OrdersNothingUntilItsActIsAnswered(t *testing.T) {
	t.Parallel()
	spec := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	for _, c := range []struct {
		name string
		then func(h *relHarness)
	}{
		{"Core says yes", func(h *relHarness) {
			coreFor(h.t, h.eng).holdActs(false)
			coreFor(h.t, h.eng).answer(h.t, h.eng)
		}},
		{"the act lapses", func(h *relHarness) { h.actsLapse(); h.eng.reconcileDemand() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			h.seedNode(spec)
			coreFor(t, h.eng).holdActs(true)
			co := h.startOver(spec)
			h.eng.reconcileDemand()
			h.eng.changeoverPoint(h.processID)
			if tk := h.positionTask(co); tk.State != domain.NodeTaskWaiting || positionPlanned(tk) {
				t.Errorf("with START's act unanswered the position reads %s, want waiting with nothing ordered", taskReads(tk))
			}
			c.then(h)
			if tk := h.positionTask(co); !positionPlanned(tk) {
				t.Errorf("after that the position reads %s, want it ordered", taskReads(tk))
			}
		})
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
	co, err := h.eng.StartChangeover(h.processID, h.nextStyle(spec), "test", "", true)
	testutil.MustNoErr(h.t, err, "START, confirmed")
	return co
}

// nextStyle is a new style of the harness's process whose claim at the front
// node is spec's for the next part.
func (h *relHarness) nextStyle(spec pairSpec) int64 {
	h.t.Helper()
	toID, err := h.db.CreateStyle("SYN-NEXT", "", h.processID)
	testutil.MustNoErr(h.t, err, "the next style")
	_, err = h.db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, spec.claimInput(toID, fxPartNext))
	testutil.MustNoErr(h.t, err, "its claim")
	return toID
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

// TestChangeoverStart_APositionIsPlannedOnceNothingOldWorksTheCell: START's
// act has lapsed, never answered. A position an old swap pair works waits while
// a leg of the pair works the cell, and is planned once none does: the pair's
// last leg ending, lifting the old bin away (its pickup), or taken out of the
// process by Core's new steps. No answer and no Retry is needed.
func TestChangeoverStart_APositionIsPlannedOnceNothingOldWorksTheCell(t *testing.T) {
	t.Parallel()
	spec := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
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
			h.actsLapse()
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

// TestChangeoverStart_APlannedPositionDropsWhyItWaited: an index press whose
// station restarted during its START, with a kept catalog it could not read,
// cannot be planned until Core's arrives, and its row says so. Planned once it
// has, the row and the tile say it no more: a note left there reads as a step
// skipped.
func TestChangeoverStart_APlannedPositionDropsWhyItWaited(t *testing.T) {
	t.Parallel()
	h := newRelHarness(t)
	spec := pairSpec{mode: protocol.SwapModeTwoRobotPressIndex, role: protocol.ClaimRoleConsume}
	h.seedNode(spec)
	catalog := []protocol.PayloadBinTypeInfo{{PayloadCode: fxPart, BinTypeCode: "SYN-BIN"},
		{PayloadCode: fxPartNext, BinTypeCode: "SYN-BIN"}}
	h.eng.SetPayloadBinTypes(catalog)
	coreFor(t, h.eng).holdActs(true)
	co := h.startOver(spec)
	h.eng.payloadBinTypesHeld = false // the restart that kept no catalog
	h.actsLapse()
	h.eng.reconcileDemand()
	if tk := h.positionTask(co); tk.State != domain.NodeTaskWaiting || !strings.Contains(tk.SkipNote, "Core not heard from yet") {
		t.Fatalf("fixture: with no catalog the position reads %s, note %q; want it waiting, saying why", taskReads(tk), tk.SkipNote)
	}
	h.eng.SetPayloadBinTypes(catalog)
	h.eng.reconcileDemand()
	if tk := h.positionTask(co); !positionPlanned(tk) || tk.SkipNote != "" {
		t.Errorf("once Core's catalog arrived the position reads %s, note %q; want it planned and no note", taskReads(tk), tk.SkipNote)
	}
}

// TestChangeoverStart_AYesPlansNoPositionAnOldOrderWorks: Core answers START's
// act OK, inside START's wait, while a leg of the old swap pair at the
// changing position still works the cell: one it picked nothing for, or the
// staged supply it sends home and leaves running. The position stays waiting,
// with no leg made for it, until no leg of the old pair works the cell.
func TestChangeoverStart_AYesPlansNoPositionAnOldOrderWorks(t *testing.T) {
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
// answered START's act and its cancels of the old swap pair are still to come.
// A RELEASE tapped in between is refused, the position keeps waiting and the
// cutover with it, and the position is planned once Core has ended the pair.
//
// Scar: in a simulation RELEASE was tapped between Core's answer and its
// cancel of the old robot. The tap marked the changeover's position released.
// No robot was sent for it, and the cutover went through with the old part
// still on the line.
func TestChangeoverStart_AReleaseOfTheOldPairLeavesThePositionToPlan(t *testing.T) {
	t.Parallel()
	spec := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	h := newRelHarness(t)
	h.steadyPair(spec)
	h.coreStagesAt("supply", 0)
	h.coreStagesAt("evac", 0)
	coreFor(t, h.eng).orders = pickNothing
	co := h.startOver(spec)
	h.mark()
	if err := h.eng.ReleaseStagedOrders(h.nodeID, ReleaseDisposition{CalledBy: "test"}); err == nil {
		t.Error("RELEASE of the old pair at the changeover's waiting position was taken, want it refused")
	}
	if sent := h.releasedSinceMark(); len(sent) != 0 {
		t.Errorf("RELEASE of the old pair sent %v, want nothing", sent)
	}
	if tk := h.positionTask(co); tk.State != domain.NodeTaskWaiting {
		t.Errorf("RELEASE of the old pair moved the changeover's position to %s, want it still waiting", taskReads(tk))
	}
	if ok, _, err := h.eng.canCompleteChangeover(co.ID); err != nil || ok {
		t.Errorf("with the position waiting the cutover may complete: %v (%v), want it to wait", ok, err)
	}
	h.coreEnds("evac")
	h.coreEnds("supply")
	if tk := h.positionTask(co); !positionPlanned(tk) {
		t.Errorf("Core ended the old pair and the position reads %s; want it planned", taskReads(tk))
	}
}

// TestChangeoverStart_AcrossARestartAPositionIsPlannedOnceClear: the Edge
// restarts with START's act sent and not answered. At boot a waiting position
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
			cancelFx{db: h.db, eng: h.eng}.sent(t)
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
