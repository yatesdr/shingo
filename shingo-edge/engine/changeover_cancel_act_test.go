package engine

import (
	"context"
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
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// TestChangeoverCancel_APositionItDoesNotReachKeepsRunning: the line's style
// does not change before cutover, so a position the changeover does not change
// runs on while it is open and while it is cancelling: its auto-reorder asks
// for it as with no changeover open, and its REQUEST orders. A cancelling
// changeover's row is read for its own positions and orders alone.
func TestChangeoverCancel_APositionItDoesNotReachKeepsRunning(t *testing.T) {
	t.Parallel()
	for _, state := range []domain.ChangeoverState{domain.ChangeoverActive, domain.ChangeoverCancelling} {
		for _, door := range []string{"auto-reorder", "REQUEST"} {
			t.Run(string(state)+", "+door, func(t *testing.T) {
				t.Parallel()
				eng, db, nodeID, claimID := keeperFixture(t)
				node, err := db.GetProcessNode(nodeID)
				testutil.MustNoErr(t, err, "the position")
				changing, err := db.CreateProcessNode(processes.NodeInput{ProcessID: node.ProcessID,
					CoreNodeName: "ALN_004", Code: "A04", Name: "ALN_004", Sequence: 2, Enabled: true})
				testutil.MustNoErr(t, err, "the position the changeover changes")
				// The style changed to claims the position as the one leaving does,
				// so START's task there is unchanged.
				from := keeperClaim(t, db, nodeID)
				to, err := db.CreateStyle("KEEPER-STYLE-NEXT", "", node.ProcessID)
				testutil.MustNoErr(t, err, "the style changed to")
				_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
					StyleID: to, CoreNodeName: "ALN_003", Role: protocol.ClaimRoleConsume,
					SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PANEL-B",
					UOPCapacity: 40, ReorderPoint: 25, AutoReorder: domain.Ptr(true),
					InboundSource: "SYN_MARKET", OutboundDestination: "SYN_MARKET",
					InboundStaging: "SLN_005", OutboundStaging: "SLN_006",
				})
				testutil.MustNoErr(t, err, "its claim at the position")
				coID, _ := openChangingTask(t, db, node.ProcessID, changing, "swap", domain.NodeTaskStagingRequested, nil, nil)
				_, err = db.Exec(`UPDATE process_changeovers SET state = ?, from_style_id = ?, to_style_id = ? WHERE id = ?`,
					state, from.StyleID, to, coID)
				testutil.MustNoErr(t, err, "the changeover's styles and state")
				_, err = db.Exec(`INSERT INTO changeover_node_tasks (process_changeover_id, process_node_id, situation, state)
					VALUES (?, ?, 'unchanged', 'unchanged')`, coID, nodeID)
				testutil.MustNoErr(t, err, "its task at the position, unchanged")
				setLevel(t, db, nodeID, claimID, 0)

				if door == "auto-reorder" {
					eng.sweepCellLevels()
				} else if _, err := eng.RequestNodeMaterial(nodeID, 1); err != nil {
					t.Fatalf("REQUEST at a position the changeover does not reach, it %s: %v, want ordered", state, err)
				}
				live, err := db.ListActiveOrdersByProcessNode(nodeID)
				testutil.MustNoErr(t, err, "the position's orders")
				if len(live) != 1 {
					t.Errorf("%s at a position the changeover does not reach, it %s: %d orders, want 1",
						door, state, len(live))
				}
			})
		}
	}
}

// TestChangeoverCancel_APositionItChangesAsksNothing: a position the
// changeover changes holds a bin of another part than the claim the keeper
// reads there, while it is open and while it is being cancelled: the incoming
// part's bin, landed, under the staying style's claim, or, at a position only
// the incoming style claims, the staying part's bin under the incoming claim.
// A consume position reads none of its claim's part on hand there, and a
// production position holds another part's parts, so at a level of 25
// counting 10 or 30 the claim's level is breached in both roles (one count by
// its level, the other by the bin's part), and the keeper asks nothing.
func TestChangeoverCancel_APositionItChangesAsksNothing(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, state := range []domain.ChangeoverState{domain.ChangeoverActive, domain.ChangeoverCancelling} {
			for _, incoming := range []bool{true, false} {
				for _, count := range []int{10, 30} {
					changingPositionAsksNothing(t, role, state, incoming, count)
				}
			}
		}
	}
}

// changingPositionAsksNothing is one row of
// TestChangeoverCancel_APositionItChangesAsksNothing.
func changingPositionAsksNothing(t *testing.T, role protocol.ClaimRole, state domain.ChangeoverState, incoming bool, count int) {
	at := "the staying part's bin under the incoming claim"
	if incoming {
		at = "the incoming part's bin under the staying claim"
	}
	t.Run(fmt.Sprintf("%s, %s, %s, counting %d", role, state, at, count), func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID, claimID := keeperFixture(t)
		_, err := db.Exec(`UPDATE style_node_claims SET role = ? WHERE id = ?`, role, claimID)
		testutil.MustNoErr(t, err, "the staying claim's role")
		if role == protocol.ClaimRoleProduce {
			// A production level is its reorder point under its pack, the
			// catalog's: 25 of 40 for both parts.
			for _, part := range []string{"PANEL-B", "PANEL-C"} {
				testutil.MustNoErr(t, seedClaimCapacity(db, processes.NodeClaimInput{PayloadCode: part, UOPCapacity: 40}),
					"the part's pack")
			}
		}
		node, err := db.GetProcessNode(nodeID)
		testutil.MustNoErr(t, err, "the position")
		from := keeperClaim(t, db, nodeID)
		to, err := db.CreateStyle("KEEPER-STYLE-NEXT", "", node.ProcessID)
		testutil.MustNoErr(t, err, "the style changed to")
		// The staying style claims ALN_003 for PANEL-B; the incoming one
		// claims ALN_003, or ALN_004 alone, for PANEL-C.
		subject, at, situation, holds := nodeID, "ALN_003", string(SituationSwap), "PANEL-C"
		if !incoming {
			subject, err = db.CreateProcessNode(processes.NodeInput{ProcessID: node.ProcessID,
				CoreNodeName: "ALN_004", Code: "A04", Name: "ALN_004", Sequence: 2, Enabled: true})
			testutil.MustNoErr(t, err, "the position only the incoming style claims")
			_, err = db.EnsureProcessNodeRuntime(subject)
			testutil.MustNoErr(t, err, "its runtime row")
			testutil.MustNoErr(t, db.SetTargetStyle(node.ProcessID, &to), "the process's target style")
			at, situation, holds = "ALN_004", string(SituationAdd), "PANEL-B"
		}
		toClaimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
			StyleID: to, CoreNodeName: at, Role: role,
			SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PANEL-C",
			UOPCapacity: 40, ReorderPoint: 25, AutoReorder: domain.Ptr(true),
			InboundSource: "SYN_MARKET", OutboundDestination: "SYN_MARKET",
			InboundStaging: "SLN_005", OutboundStaging: "SLN_006",
		})
		testutil.MustNoErr(t, err, "its claim at the position")
		coID, _ := openChangingTask(t, db, node.ProcessID, subject, situation, domain.NodeTaskStagingRequested, nil, nil)
		_, err = db.Exec(`UPDATE process_changeovers SET state = ?, from_style_id = ?, to_style_id = ? WHERE id = ?`,
			state, from.StyleID, to, coID)
		testutil.MustNoErr(t, err, "the changeover's styles and state")
		holdPartAt(t, eng, subject, at, holds)
		testutil.MustNoErr(t, seatCount(db, subject, count), "the bin's count")
		read := claimID
		if !incoming {
			read = toClaimID
		}

		eng.sweepCellLevels()
		if since, err := db.GetClaimBelowReorderSince(read); err != nil || since == nil {
			t.Errorf("the claim's level reads not breached (%v, %v): the %d the bin holds is %s, "+
				"none of the claim's part", since, err, count, holds)
		}
		live, err := db.ListActiveOrdersByProcessNode(subject)
		testutil.MustNoErr(t, err, "the position's orders")
		if len(live) != 0 {
			t.Errorf("the keeper's pass at a position the changeover changes, it %s: %d order(s), want none",
				state, len(live))
		}
	})
}

// TestChangeoverCancel_ThroughCoresAct: CANCEL goes through Core's door as
// START does. A Core that does not answer the changeover's asks refuses it
// having written nothing; unconfirmed, with a robot Core would send home with
// a bin, it returns START's confirm having asked Core's look alone; confirmed,
// Core's act names the position and the positions START stored as indexed
// over by it (a carrier coming behind a front is ended there), and takes the
// changeover's own orders alone; the leg staged at its wait is sent home and
// the other ends at Core's word. The cancel waits for the leg sent home, and
// finishes once Core's new steps take it off the cell.
func TestChangeoverCancel_ThroughCoresAct(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, fromStyleID, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)
	core := coreFor(t, eng)
	co, task := startChangeover(t, eng, db, processID, toStyleID)
	supplyID, evacID := *task.NextMaterialOrderID, *task.OldMaterialReleaseOrderID
	testutil.MustNoErr(t, db.UpdateOrderStatus(supplyID, string(protocol.StatusStaged)), "the supply waits with its bin")
	_, err := db.Exec(`INSERT INTO changeover_participants (process_changeover_id, core_node_name, role, owning_task_id)
		VALUES (?, 'CO-INDEX-B', ?, ?)`, co.ID, domain.ParticipantRoleIndexedOver, task.ID)
	testutil.MustNoErr(t, err, "a position START stored as indexed over")
	unchanged := func(why string) {
		t.Helper()
		if open, err := db.GetActiveProcessChangeover(processID); err != nil || open == nil || open.ID != co.ID {
			t.Errorf("%s: the open changeover is %+v (%v), want %d still", why, open, err, co.ID)
		}
		tk, err := db.GetChangeoverNodeTaskByNode(co.ID, task.ProcessNodeID)
		testutil.MustNoErr(t, err, "the task")
		if tk.State == domain.NodeTaskCancelled {
			t.Errorf("%s: the task was cancelled", why)
		}
		for _, id := range []int64{supplyID, evacID} {
			if s := reloadStatus(t, db, id); protocol.IsTerminal(s) {
				t.Errorf("%s: leg %d reads %s", why, id, s)
			}
		}
	}

	// CANCEL's words name no button: the station's reads CANCEL, the
	// Changeover page's Cancel Changeover.
	for _, c := range []struct {
		core, want string
		ack        func()
	}{
		{"not heard yet", "cannot cancel changeover — Core has not answered, nothing was done", func() { beforeAnyAck(eng) }},
		{"older than this Edge", "cannot cancel changeover — Core must be updated, nothing was done",
			func() { eng.setAskKinds(kindsBut(protocol.AskChangeoverAct)) }},
	} {
		c.ack()
		if err := eng.CancelChangeover(processID, true); err == nil || err.Error() != c.want {
			t.Errorf("CANCEL with a Core %s = %v, want %q", c.core, err, c.want)
		}
		unchanged("a Core " + c.core)
	}
	answerChangeovers(eng)

	asked := len(core.taken())
	err = eng.CancelChangeover(processID, false)
	var confirm *ChangeoverConfirm
	if !errors.As(err, &confirm) || confirm.Sentence != "1 robot in process. It will be sent home with its bin." {
		t.Fatalf("CANCEL with a robot to send home = %v, want the confirm", err)
	}
	unchanged("not confirmed")
	if asks := core.taken()[asked:]; len(asks) != 1 || asks[0].kind != protocol.AskChangeoverLook {
		t.Errorf("Core was asked %+v before the confirm, want the look alone", asks)
	}

	asked = len(core.taken())
	if err := eng.CancelChangeover(processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
		t.Errorf("CANCEL confirmed, its supply sent home and still at the cell = %v, want ErrCancelAwaitsCore", err)
	}
	asks := core.taken()[asked:]
	if len(asks) != 1 || asks[0].kind != protocol.AskChangeoverAct || asks[0].ask.Changeover != co.ID ||
		asks[0].ask.Origin != eng.changeoverOrigin(co.ID).ID || asks[0].ask.Origin == "" || !asks[0].ask.OnlyOrigin ||
		!slices.Contains(asks[0].ask.Nodes, "CO-NODE") || !slices.Contains(asks[0].ask.Nodes, "CO-INDEX-B") {
		t.Errorf("Core was asked %+v, want the act for changeover %d naming CO-NODE and CO-INDEX-B, for its own "+
			"origin's orders alone", asks, co.ID)
	}
	if s := reloadStatus(t, db, evacID); s != orders.StatusCancelled {
		t.Errorf("the evac reads %s, want ended at Core's word", s)
	}
	supply, err := db.GetOrder(supplyID)
	testutil.MustNoErr(t, err, "the supply")
	if f, err := release.DecodeFacts(supply.ReleaseFacts); err != nil || !f.SentHome {
		t.Errorf("the supply's facts %q do not say Core sent it home", supply.ReleaseFacts)
	}
	if now, err := db.GetProcessChangeoverByID(co.ID); err != nil || now.State != domain.ChangeoverCancelling {
		t.Errorf("with the supply sent home still at the cell the changeover reads %+v (%v), want cancelling", now, err)
	}
	core.takesHome(t, eng, supplyID)
	proc, err := db.GetProcess(processID)
	testutil.MustNoErr(t, err, "the process")
	if proc.ActiveStyleID == nil || *proc.ActiveStyleID != fromStyleID || proc.TargetStyleID != nil {
		t.Errorf("the process runs %v toward %v, want style %d and no target", proc.ActiveStyleID, proc.TargetStyleID, fromStyleID)
	}
}

// cancelFx is seedChangeoverScenario's process with its changeover STARTed,
// the engine and the Core it meets.
type cancelFx struct {
	db              *store.DB
	eng             *Engine
	core            *changeoverCore
	processID, from int64
	co              *processes.Changeover
}

// openCancelFx seeds seedChangeoverScenario and STARTs its changeover, the
// act held unanswered when holdStart; the engine wired as engine.New wires it
// (testEngineWithOrderBridge), so an order's end reaches the changeover's one
// point.
func openCancelFx(t *testing.T, holdStart bool) cancelFx {
	t.Helper()
	db := testEngineDB(t)
	processID, _, from, to, _, _ := seedChangeoverScenario(t, db)
	eng := testEngineWithOrderBridge(t, db)
	core := coreFor(t, eng)
	core.holdActs(holdStart)
	co, err := eng.StartProcessChangeover(processID, to, "test", "")
	testutil.MustNoErr(t, err, "START")
	return cancelFx{db: db, eng: eng, core: core, processID: processID, from: from, co: co}
}

// openWaitingCancelFx is openCancelFx with an old order at the changing
// position that Core's act leaves running (it picks nothing), so the position
// waits. The old order is returned.
func openWaitingCancelFx(t *testing.T) (cancelFx, *domain.Order) {
	t.Helper()
	db := testEngineDB(t)
	processID, nodeID, from, to, _, _ := seedChangeoverScenario(t, db)
	eng := testEngineWithOrderBridge(t, db)
	oldID := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-old-leg", "PART-OLD", orders.StatusQueued)
	core := coreFor(t, eng)
	core.orders = pickNothing
	co, err := eng.StartProcessChangeover(processID, to, "test", "")
	testutil.MustNoErr(t, err, "START")
	f := cancelFx{db: db, eng: eng, core: core, processID: processID, from: from, co: co}
	if n := f.legs(t); n != 0 {
		t.Fatalf("fixture: %d position(s) planned with the old order working the cell, want none", n)
	}
	old, err := db.GetOrder(oldID)
	testutil.MustNoErr(t, err, "the old order")
	return f, old
}

// tasks is the changeover's tasks.
func (f cancelFx) tasks(t *testing.T) []processes.NodeTask {
	t.Helper()
	tk, err := f.db.ListChangeoverNodeTasks(f.co.ID)
	testutil.MustNoErr(t, err, "the tasks")
	return tk
}

// stillOpen asserts the changeover is open with no task cancelled.
func (f cancelFx) stillOpen(t *testing.T, why string) {
	t.Helper()
	if open, err := f.db.GetActiveProcessChangeover(f.processID); err != nil || open.ID != f.co.ID {
		t.Errorf("%s: the open changeover is %+v (%v), want %d still", why, open, err, f.co.ID)
	}
	for _, tk := range f.tasks(t) {
		if tk.State == domain.NodeTaskCancelled {
			t.Errorf("%s: task %d was cancelled", why, tk.ID)
		}
	}
}

// cancelled asserts the changeover is cancelled and the process runs the
// style it was leaving, toward none.
func (f cancelFx) cancelled(t *testing.T, why string) {
	t.Helper()
	if co, err := f.db.GetProcessChangeoverByID(f.co.ID); err != nil || co.State != domain.ChangeoverCancelled {
		t.Errorf("%s: the changeover reads %+v (%v), want cancelled", why, co, err)
	}
	proc, err := f.db.GetProcess(f.processID)
	testutil.MustNoErr(t, err, "the process")
	if proc.ActiveStyleID == nil || *proc.ActiveStyleID != f.from || proc.TargetStyleID != nil {
		t.Errorf("%s: the process runs %v toward %v, want style %d", why, proc.ActiveStyleID, proc.TargetStyleID, f.from)
	}
}

// coreEndsItsLegs is Core's ends of task's two legs on eng, a wired engine
// (testEngineWithOrderBridge): its act ends the evac, and the pair rule its
// partner, each in Core's words (dispatch's changeoverAct and
// HandleSwapPeerTerminal).
func (f cancelFx) coreEndsItsLegs(t *testing.T, eng *Engine, task processes.NodeTask) {
	t.Helper()
	ends := []struct {
		id   int64
		why  string
		code protocol.TermCode
	}{
		{*task.OldMaterialReleaseOrderID, "changeover of process CO-PROC: its robot has lifted nothing",
			protocol.TermNotNeeded},
		{*task.NextMaterialOrderID, fmt.Sprintf("coordinated swap evac (order %d) cancelled (changeover of process "+
			"CO-PROC: its robot has lifted nothing); cancelling supply so it cannot drop onto an un-cleared line",
			*task.OldMaterialReleaseOrderID), protocol.TermPeerTerminal},
	}
	for _, end := range ends {
		o, err := f.db.GetOrder(end.id)
		testutil.MustNoErr(t, err, "a leg")
		testutil.MustNoErr(t, eng.orderMgr.HandleCancelledNotice(&protocol.OrderCancelled{OrderUUID: o.UUID,
			Reason: end.why, Code: end.code}), "Core's end of a leg")
	}
}

// legs is how many of the changeover's tasks have a supply leg.
func (f cancelFx) legs(t *testing.T) int {
	t.Helper()
	n := 0
	for _, tk := range f.tasks(t) {
		if tk.NextMaterialOrderID != nil {
			n++
		}
	}
	return n
}

// TestChangeoverCancel_FinishesOnceItsOwnRobotsAreClear: CANCEL marks the
// changeover cancelling with Core's act queued, and the cancel's writes run
// once no leg of its own works the cell, at whichever point sees it; Core's
// answer applies nothing, and its refusal puts the changeover back unchanged.
// Not finished in the tap's wait, the tap says so, a second CANCEL sends
// nothing (unless the first act expired unanswered: then it asks again), one
// leg's end leaves its task as it stood, and the last one's cancels it, across
// a restart too. With nothing of its own running it is cancelled at the tap:
// an old order's end then plans nothing, and a refusal leaves it cancelled.
func TestChangeoverCancel_FinishesOnceItsOwnRobotsAreClear(t *testing.T) {
	t.Parallel()
	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		f := openCancelFx(t, false)
		f.core.refuseCancels("Core is busy")
		err := f.eng.CancelChangeover(f.processID, true)
		want := "cannot cancel changeover — Core refused it (Core is busy); nothing was changed"
		if err == nil || err.Error() != want {
			t.Errorf("a refused CANCEL = %v, want %q", err, want)
		}
		f.stillOpen(t, "refused")
		if co, err := f.db.GetProcessChangeoverByID(f.co.ID); err != nil || co.State != domain.ChangeoverActive {
			t.Errorf("the refused changeover reads %+v (%v), want active again", co, err)
		}
	})

	t.Run("a second CANCEL once its act expired asks again", func(t *testing.T) {
		t.Parallel()
		f := openCancelFx(t, false)
		f.core.holdActs(true)
		if err := f.eng.CancelChangeover(f.processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
			t.Fatalf("CANCEL with its legs still running = %v, want ErrCancelAwaitsCore", err)
		}
		// The act sent, and Core never answering it: its entry past its expiry.
		for _, a := range actsOnOutbox(t, f.eng) {
			testutil.MustNoErr(t, f.db.AckOutbox(a.id), "the act, sent")
		}
		out := len(actsOnOutbox(t, f.eng))
		f.eng.asks.mu.Lock()
		for _, p := range f.eng.asks.pending {
			if p.cancels == f.co.ID {
				p.expires = clock.Now().Add(-time.Second)
			}
		}
		f.eng.asks.mu.Unlock()
		if err := f.eng.CancelChangeover(f.processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
			t.Errorf("a second CANCEL once its act expired = %v, want ErrCancelAwaitsCore", err)
		}
		if n := len(actsOnOutbox(t, f.eng)) - out; n != 1 {
			t.Errorf("a second CANCEL once its act expired put %d act(s) on the outbox, want 1", n)
		}
		f.core.refuseCancels("Core is busy")
		f.core.holdActs(false)
		f.core.answer(t, f.eng)
		if co, err := f.db.GetProcessChangeoverByID(f.co.ID); err != nil || co.State != domain.ChangeoverActive {
			t.Errorf("after Core refused the act asked again the changeover reads %+v (%v), want active", co, err)
		}
	})

	t.Run("its legs end after the tap's wait", func(t *testing.T) {
		t.Parallel()
		f := openCancelFx(t, false)
		task := f.tasks(t)[0]
		if task.OldMaterialReleaseOrderID == nil {
			t.Fatalf("fixture: task %+v has no evac", task)
		}
		f.core.holdActs(true)
		if err := f.eng.CancelChangeover(f.processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
			t.Fatalf("CANCEL with its legs still running = %v, want ErrCancelAwaitsCore", err)
		}
		if got, want := ErrCancelAwaitsCore.Error(), "Cancel sent — the changeover is cancelled once its "+
			"robots in process are clear"; got != want {
			t.Errorf("the pending CANCEL says %q, want %q", got, want)
		}
		f.stillOpen(t, "its legs still running")
		asked := len(f.core.taken())
		if err := f.eng.CancelChangeover(f.processID, false); !errors.Is(err, ErrCancelAwaitsCore) {
			t.Errorf("a second CANCEL while cancelling = %v, want ErrCancelAwaitsCore", err)
		}
		if n := len(f.core.taken()) - asked; n != 0 {
			t.Errorf("a second CANCEL asked Core %d time(s), want none", n)
		}
		evac, err := f.db.GetOrder(*task.OldMaterialReleaseOrderID)
		testutil.MustNoErr(t, err, "the evac")
		f.core.end(t, f.eng, "CO-PROC", protocol.ChangeoverOrder{OrderUUID: evac.UUID, Why: "its robot has lifted nothing"})
		if now, err := f.db.GetChangeoverNodeTaskByNode(f.co.ID, task.ProcessNodeID); err != nil || now.State != task.State {
			t.Errorf("the task reads %+v (%v) after Core ended its evac, want %s as it stood", now, err, task.State)
		}
		f.stillOpen(t, "its supply still running")
		f.core.holdActs(false)
		f.core.answer(t, f.eng)
		f.cancelled(t, "Core's act ending its supply")
	})

	t.Run("its legs end across a restart", func(t *testing.T) {
		t.Parallel()
		f := openCancelFx(t, false)
		task := f.tasks(t)[0]
		if task.NextMaterialOrderID == nil || task.OldMaterialReleaseOrderID == nil {
			t.Fatalf("fixture: task %+v has no swap", task)
		}
		f.core.holdActs(true)
		if err := f.eng.CancelChangeover(f.processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
			t.Fatalf("CANCEL with its legs still running = %v, want ErrCancelAwaitsCore", err)
		}
		restarted := testEngineWithOrderBridge(t, f.db)
		coreFor(t, restarted).holdActs(true)
		evac, err := f.db.GetOrder(*task.OldMaterialReleaseOrderID)
		testutil.MustNoErr(t, err, "the evac")
		f.core.end(t, restarted, "CO-PROC", protocol.ChangeoverOrder{OrderUUID: evac.UUID, Why: "its robot has lifted nothing"})
		if now, err := f.db.GetChangeoverNodeTaskByNode(f.co.ID, task.ProcessNodeID); err != nil || now.State != task.State {
			t.Errorf("the task reads %+v (%v) after Core ended its evac across a restart, want %s as it stood",
				now, err, task.State)
		}
		if err := restarted.CompleteProcessProductionCutover(f.processID); err == nil {
			t.Error("CUTOVER with its supply still running went through, want it refused")
		}
		f.coreEndsItsLegs(t, restarted, task)
		f.cancelled(t, "its last leg's end after a restart")
	})

	t.Run("nothing of its own running", func(t *testing.T) {
		t.Parallel()
		f, old := openWaitingCancelFx(t)
		f.core.holdActs(true)
		if err := f.eng.CancelChangeover(f.processID, true); err != nil {
			t.Fatalf("CANCEL with nothing of its own running = %v, want cancelled at the tap", err)
		}
		f.cancelled(t, "the tap, Core's act still out")
		f.core.end(t, f.eng, "CO-PROC", protocol.ChangeoverOrder{OrderUUID: old.UUID})
		if n := f.legs(t); n != 0 {
			t.Errorf("%d position(s) planned on the old order's end after the cancel, want none", n)
		}
		f.core.refuseCancels("Core is busy")
		f.core.holdActs(false)
		f.core.answer(t, f.eng)
		f.cancelled(t, "Core's refusal after the cancel")
	})
}

// TestChangeoverCancel_AnExpiredActIsAskedAgainWhenCoreAnswers: CANCEL's act
// sent, Core away past its life, and no second CANCEL. When Core answers again
// the act is asked again by itself, once for the expiry, and the cancel
// finishes: on Core's answer to the act it got too late (AnswerExpired,
// nothing done, which is no refusal), or on Core's first ack once the act's
// forget time passed unanswered (the act never reached it).
func TestChangeoverCancel_AnExpiredActIsAskedAgainWhenCoreAnswers(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		back func(f cancelFx, sent protocol.Envelope)
	}{
		{"Core answers the act it got too late", func(f cancelFx, sent protocol.Envelope) {
			f.eng.HandleEdgeAnswer(answerTo(&sent), &protocol.EdgeAnswer{Kind: protocol.AskChangeoverAct,
				Status: protocol.AnswerExpired, Sentence: "the request reached Core too late — nothing was done"})
		}},
		{"Core's ack after the act's forget time", func(f cancelFx, _ protocol.Envelope) {
			f.eng.asks.mu.Lock()
			for _, p := range f.eng.asks.pending {
				if p.cancels == f.co.ID {
					p.expires = clock.Now().Add(-time.Second)
				}
			}
			f.eng.asks.mu.Unlock()
			ackHeld(f.eng)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := openCancelFx(t, false)
			f.core.holdActs(true)
			if err := f.eng.CancelChangeover(f.processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
				t.Fatalf("CANCEL with its legs still running = %v, want ErrCancelAwaitsCore", err)
			}
			acts := actsOnOutbox(t, f.eng)
			if len(acts) != 1 {
				t.Fatalf("fixture: %d act(s) on the outbox after CANCEL, want 1", len(acts))
			}
			testutil.MustNoErr(t, f.db.AckOutbox(acts[0].id), "the act, sent")
			for i := 1; i <= 2; i++ {
				c.back(f, acts[0].env)
				if co, err := f.db.GetProcessChangeoverByID(f.co.ID); err != nil || co.State != domain.ChangeoverCancelling {
					t.Fatalf("Core heard again (%d): the changeover reads %+v (%v), want still cancelling", i, co, err)
				}
				if n := len(actsOnOutbox(t, f.eng)); n != 1 {
					t.Errorf("Core heard again (%d): %d act(s) asked again, want 1 for the one expiry", i, n)
				}
			}
			f.core.holdActs(false)
			f.core.answer(t, f.eng)
			f.cancelled(t, "Core's answer to the act asked again")
		})
	}
}

// TestChangeoverCancel_ACancellingChangeoverIsReadOffItsRow: CANCEL's act is
// out, Core not answering, and the Edge restarts. The changeover reads as
// being cancelled from its row: a second CANCEL sends nothing and answers the
// pending notice, and CUTOVER, gated or forced, and its RELEASE are refused. Once nothing of its
// own works the cell the cancel applies with no answer from Core, the process
// on the style it was leaving: at boot, or when Core's ends of its legs arrive
// after it. At boot a CANCEL whose act was sent and not answered is asked
// again; one whose act still waits on the outbox is not asked twice.
// cost: 6 leaves, each its own Edge and database, stopped and booted again: what a restart reads back is only
// what the row holds.
func TestChangeoverCancel_ACancellingChangeoverIsReadOffItsRow(t *testing.T) {
	t.Parallel()
	// restartCancelling CANCELs with Core's answer held, runs before on the
	// engine going down, and boots a new one on the database.
	restartCancelling := func(t *testing.T, f cancelFx, before func()) *Engine {
		t.Helper()
		f.core.holdActs(true)
		if err := f.eng.CancelChangeover(f.processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
			t.Fatalf("CANCEL with Core's answer still to come = %v, want ErrCancelAwaitsCore", err)
		}
		if before != nil {
			before()
		}
		restarted := testEngineWithOrderBridge(t, f.db)
		coreFor(t, restarted).holdActs(true)
		restarted.restoreChangeoverState()
		return restarted
	}
	swapTask := func(t *testing.T, f cancelFx) processes.NodeTask {
		t.Helper()
		task := f.tasks(t)[0]
		if task.NextMaterialOrderID == nil || task.OldMaterialReleaseOrderID == nil {
			t.Fatalf("fixture: task %+v has no swap", task)
		}
		return task
	}

	t.Run("a second CANCEL sends nothing", func(t *testing.T) {
		t.Parallel()
		f := openCancelFx(t, false)
		restarted := restartCancelling(t, f, nil)
		out := len(actsOnOutbox(t, restarted))
		if err := restarted.CancelChangeover(f.processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
			t.Errorf("a second CANCEL after the restart = %v, want the pending notice (ErrCancelAwaitsCore)", err)
		}
		if n := len(actsOnOutbox(t, restarted)) - out; n != 0 {
			t.Errorf("a second CANCEL after the restart put %d act(s) on the outbox, want none", n)
		}
		f.stillOpen(t, "a second CANCEL")
	})

	t.Run("CUTOVER and its RELEASE are refused", func(t *testing.T) {
		t.Parallel()
		f := openCancelFx(t, false)
		restarted := restartCancelling(t, f, nil)
		if err := restarted.CompleteProcessProductionCutover(f.processID); err == nil ||
			!strings.Contains(err.Error(), "being cancelled") {
			t.Errorf("CUTOVER of a changeover being cancelled = %v, want refused as being cancelled", err)
		}
		if _, err := restarted.ReleaseChangeoverWait(f.processID, ReleaseDisposition{CalledBy: "test"}); err == nil ||
			!strings.Contains(err.Error(), "being cancelled") {
			t.Errorf("RELEASE of a changeover being cancelled = %v, want refused as being cancelled", err)
		}
		to := f.co.ToStyleID
		if err := restarted.SetProcessActiveStyle(f.processID, &to); err == nil {
			t.Error("the admin's switch to the target of a changeover being cancelled went through, want it refused")
		}
		proc, err := f.db.GetProcess(f.processID)
		testutil.MustNoErr(t, err, "the process")
		if proc.ActiveStyleID == nil || *proc.ActiveStyleID != f.from {
			t.Errorf("the process runs %v after the refused cutovers, want style %d", proc.ActiveStyleID, f.from)
		}
	})

	for _, endedBefore := range []bool{true, false} {
		name := "its legs end after the boot"
		if endedBefore {
			name = "its legs' ends written before the Edge went down"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := openCancelFx(t, false)
			task := swapTask(t, f)
			var before func()
			if endedBefore {
				// The ends written, the Edge going down before any point ran on
				// them: the boot's point is the one that sees them.
				before = func() {
					for _, id := range []int64{*task.OldMaterialReleaseOrderID, *task.NextMaterialOrderID} {
						testutil.MustNoErr(t, f.db.UpdateOrderStatus(id, string(orders.StatusCancelled)), "a leg's end")
					}
				}
			}
			restarted := restartCancelling(t, f, before)
			if !endedBefore {
				f.stillOpen(t, "at boot, its legs still working the cell")
				f.coreEndsItsLegs(t, restarted, task)
			}
			f.cancelled(t, "nothing of its own working the cell, Core not answering")
		})
	}

	for _, sent := range []bool{true, false} {
		name := "its act still on the outbox is not asked twice"
		if sent {
			name = "its act sent and not answered is asked again at boot"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := openCancelFx(t, false)
			var before func()
			if sent {
				before = func() {
					for _, a := range actsOnOutbox(t, f.eng) {
						testutil.MustNoErr(t, f.db.AckOutbox(a.id), "the act, sent")
					}
				}
			}
			restarted := restartCancelling(t, f, before)
			var cancels int
			for _, a := range actsOnOutbox(t, restarted) {
				if a.ask.OnlyOrigin && a.ask.Changeover == f.co.ID {
					cancels++
				}
			}
			if cancels != 1 {
				t.Errorf("after the boot %d CANCEL act(s) for the changeover wait on the outbox, want 1", cancels)
			}
		})
	}
}

// cancelledCoreAway is build, then a CANCEL whose act Core never answers: held
// unanswered, then past its expiry (Core away past the act's TTL), so the
// changeover stays cancelling with no act out and no door's Core window open.
func cancelledCoreAway(build func(h *relHarness)) func(h *relHarness) {
	return func(h *relHarness) {
		build(h)
		coreFor(h.t, h.eng).holdActs(true)
		if err := h.eng.CancelChangeover(h.processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
			h.t.Fatalf("CANCEL with its legs staged = %v, want ErrCancelAwaitsCore", err)
		}
		h.eng.asks.mu.Lock()
		for _, p := range h.eng.asks.pending {
			p.expires = clock.Now().Add(-time.Second)
		}
		h.eng.asks.mu.Unlock()
		if h.eng.asks.actOut(func(*pendingAsk) bool { return true }) {
			h.t.Fatal("fixture: an act is still out")
		}
		h.extra = nil
	}
}

// TestChangeoverCancel_NoReleaseAtAPositionItChanges: the changeover is being
// cancelled, Core never answering its act. At the position it changes, its
// pair staged, nothing is offered RELEASE (no ready purpose, no offer, not
// swap-ready) and the tile names why; a tap at the pair's or the order's door
// is refused in the same words having written nothing, and Complete Station
// answers the cancel's refusal rather than reporting the station done. The
// neighbour it leaves unchanged is still offered its pair, and releases it.
func TestChangeoverCancel_NoReleaseAtAPositionItChanges(t *testing.T) {
	t.Parallel()
	S := protocol.StatusStaged
	h := newRelHarness(t)
	cancelledCoreAway(coAt(coSpec{mode: protocol.SwapModeTwoRobot, neighbour: true},
		"evac", S, "supply", S, "nevac", S, "nsupply", S))(h)
	want := release.ErrChangeoverCancelling.Error()

	purposes, offers, err := h.eng.stationService.NodeReleaseOffers(h.nodeID)
	testutil.MustNoErr(t, err, "the changing position's offers")
	for _, p := range purposes {
		if p.Ready || p.Offer != nil {
			t.Errorf("RELEASE %s is offered at the changing position while the changeover is cancelled", p.Purpose)
		}
	}
	if len(offers) != 0 {
		t.Errorf("the changing position offers RELEASE for %v while the changeover is cancelled", offers)
	}
	view, err := h.eng.stationService.BuildView(context.Background(), h.stationID)
	testutil.MustNoErr(t, err, "the station's view")
	for i := range view.Nodes {
		tile := view.Nodes[i]
		if tile.Node.ID != h.nodeID {
			continue
		}
		if tile.SwapReady {
			t.Error("the changing position's tile is swap-ready while the changeover is cancelled")
		}
		if tile.ReleaseRefused != want {
			t.Errorf("the changing position's tile says %q of its RELEASE, want %q", tile.ReleaseRefused, want)
		}
	}
	page, refused := h.eng.stationService.OrderReleaseOffers([]storeorders.Order{*h.order("supply"), *h.order("nsupply")})
	if id := h.leg("supply"); page[id] != nil || refused[id] != want {
		t.Errorf("the Orders page's row at the changing position: offer %v, refusal %q, want none and %q", page[id], refused[id], want)
	}
	if id := h.leg("nsupply"); page[id] == nil || refused[id] != "" {
		t.Errorf("the Orders page's row at the unchanged neighbour: offer %v, refusal %q, want an offer and none", page[id], refused[id])
	}
	if _, nb, err := h.eng.stationService.NodeReleaseOffers(h.partnerID); err != nil || nb["pair"].Buttons == nil {
		t.Errorf("the unchanged neighbour's pair offer = %v (%v), want one", nb, err)
	}

	disp := ReleaseDisposition{CalledBy: "test"}
	for _, door := range []struct {
		name string
		tap  func() error
	}{
		{"the pair's", func() error { return h.eng.ReleaseStagedOrders(h.nodeID, disp) }},
		{"the order's", func() error { return h.eng.ReleaseOrderWithLineside(h.leg("supply"), disp) }},
	} {
		if err := door.tap(); err == nil || err.Error() != want {
			t.Errorf("RELEASE at %s door while the changeover is cancelled = %v, want %q", door.name, err, want)
		}
		for _, leg := range []string{"evac", "supply"} {
			if o := h.order(leg); o.Status != S || o.ReleaseIntent != "" {
				t.Errorf("RELEASE at %s door left the %s %s with intent %q, want staged with none",
					door.name, leg, o.Status, o.ReleaseIntent)
			}
		}
	}
	if err := h.eng.SwitchOperatorStationToTarget(h.processID, h.stationID); err == nil ||
		!strings.Contains(err.Error(), "being cancelled") {
		t.Errorf("Complete Station while the changeover is cancelled = %v, want the cancel's refusal", err)
	}
	if err := h.eng.ReleaseStagedOrders(h.partnerID, disp); err != nil {
		t.Errorf("RELEASE of the unchanged neighbour's pair = %v, want released", err)
	}
	for _, leg := range []string{"nevac", "nsupply"} {
		if o := h.order(leg); o.Status != protocol.StatusInTransit {
			t.Errorf("the neighbour's %s is %s after its RELEASE, want in_transit", leg, o.Status)
		}
	}
}

// TestChangeoverCancel_APositionItsSwapLandedOnIsJudgedByItsBin: the
// changeover's swap at the position has landed, Core's bins saying the new
// part's bin stands there, when the CANCEL applies. The tile the board serves
// keeps the staying style's claim and names what the bin holds
// (StationNodeView.Part), never the claim's part. CANCEL orders no
// bin there, nor at a boot or a replayed end after it, and with the position's
// auto-reorder off nothing else does: REQUEST is the person's way.
func TestChangeoverCancel_APositionItsSwapLandedOnIsJudgedByItsBin(t *testing.T) {
	t.Parallel()
	f, nodeID, sid, supply := cancelAtAPosition(t, false, true)
	tile := positionTile(t, f, sid, nodeID)
	if rt := tile.Runtime; rt == nil || string(rt.LinesidePayloadCode) != "PART-NEW" || rt.RemainingUOPCached != 40 {
		t.Errorf("the tile's seat reads %+v, want PART-NEW at 40, the bin on it", rt)
	}
	if tile.Part() != "PART-NEW" || tile.BinPart != "PART-NEW" || tileClaimPart(tile) != "PART-OLD" {
		t.Errorf("the tile names %q (bin_part %q) under a claim for %s, want PART-NEW, what the bin on it "+
			"holds, under the staying style's claim for PART-OLD, the part it needs", tile.Part(), tile.BinPart,
			tileClaimPart(tile))
	}
	ordersAt(t, f, nodeID, "after the cancel", 0)
	f.eng.sweepNodeLevelNow(nodeID)
	ordersAt(t, f, nodeID, "after a pass of the keeper, off here", 0)
	f.eng.restoreChangeoverState()
	emitOrderCompleted(f.eng, supply.ID, supply.UUID, supply.OrderType, &nodeID)
	ordersAt(t, f, nodeID, "after a boot and a replayed end", 0)
}

// TestChangeoverCancel_AutoReorderAsksForAPositionHoldingAnotherPart: as
// above, the position's auto-reorder on, its level 20 of a pack of 100. The
// position holds none of its claim's part, so the keeper's pass asks for it
// as for any position in that state, through its own door, once; the 40 the
// other part's bin holds is not the claim's.
func TestChangeoverCancel_AutoReorderAsksForAPositionHoldingAnotherPart(t *testing.T) {
	t.Parallel()
	f, nodeID, _, _ := cancelAtAPosition(t, true, true)
	ordersAt(t, f, nodeID, "after the cancel", 0)
	f.eng.sweepNodeLevelNow(nodeID)
	asked := ordersAt(t, f, nodeID, "after the keeper's pass", -1)
	f.eng.sweepNodeLevelNow(nodeID)
	ordersAt(t, f, nodeID, "after a second pass", asked)
}

// TestChangeoverCancel_APositionLeftEmptyReadsEmptyAndItsKeeperAsks: the
// changeover's old bin left the position and its new one never landed when
// the CANCEL applies, Core's bins saying nothing stands there. The tile reads
// no bin under the staying claim's part. CANCEL orders nothing; the keeper's
// pass, with auto-reorder on, asks once for the staying part, and with it off
// asks nothing.
func TestChangeoverCancel_APositionLeftEmptyReadsEmptyAndItsKeeperAsks(t *testing.T) {
	t.Parallel()
	for _, auto := range []bool{true, false} {
		t.Run(fmt.Sprintf("auto-reorder %v", auto), func(t *testing.T) {
			t.Parallel()
			f, nodeID, sid, _ := cancelAtAPosition(t, auto, false)
			tile := positionTile(t, f, sid, nodeID)
			if rt := tile.Runtime; rt == nil || rt.ActiveBinID != nil || tileClaimPart(tile) != "PART-OLD" {
				t.Errorf("the tile reads %+v under a claim for %s, want no bin under PART-OLD", rt, tileClaimPart(tile))
			}
			ordersAt(t, f, nodeID, "after the cancel", 0)
			f.eng.sweepNodeLevelNow(nodeID)
			want := 0
			if auto {
				want = -1
			}
			asked := ordersAt(t, f, nodeID, "after the keeper's pass", want)
			f.eng.sweepNodeLevelNow(nodeID)
			ordersAt(t, f, nodeID, "after a second pass", asked)
		})
	}
}

// cancelAtAPosition is openCancelFx's changeover cancelled at its one
// position, put on a station, its staying claim's auto-reorder set to auto and
// its level to 20 of a pack of 100, the old bin left. With landed, both legs
// ended, the new bin set down holding 40, and Core's bins say it stands
// there; without, the new one's leg ended short, and Core's bins say nothing
// stands there. Returns the position, its station and the supply leg.
func cancelAtAPosition(t *testing.T, auto, landed bool) (cancelFx, int64, int64, *storeorders.Order) {
	t.Helper()
	f := openCancelFx(t, false)
	f.eng.wireEventHandlers()
	task := f.tasks(t)[0]
	nodeID := task.ProcessNodeID
	sid, err := f.db.CreateOperatorStation(stations.Input{ProcessID: f.processID, Name: "SYN-STATION", Enabled: true})
	testutil.MustNoErr(t, err, "the station")
	_, err = f.db.DB.Exec(`UPDATE process_nodes SET operator_station_id=? WHERE id=?`, sid, nodeID)
	testutil.MustNoErr(t, err, "the position on it")
	_, err = f.db.DB.Exec(`UPDATE style_node_claims SET auto_reorder=?, reorder_point=20 WHERE style_id=?`, auto, f.from)
	testutil.MustNoErr(t, err, "the staying claim's auto-reorder and level")
	supply, err := f.db.GetOrder(*task.NextMaterialOrderID)
	testutil.MustNoErr(t, err, "the supply")
	evac, err := f.db.GetOrder(*task.OldMaterialReleaseOrderID)
	testutil.MustNoErr(t, err, "the evac")
	markOrderTerminal(f.db, evac.ID)
	emitOrderCompletedWithBinUOP(f.eng, evac.ID, evac.UUID, evac.OrderType, &nodeID, 40)
	markOrderTerminal(f.db, supply.ID)
	// The seed's seat counts 50 with no bin bound, so no leave can clear it:
	// the fixture writes what the old bin's leave leaves (carrierLeft).
	row := protocol.NodeBinsRow{Node: "CO-NODE"}
	testutil.MustNoErr(t, seatCount(f.db, nodeID, 0), "the old bin's leave")
	if landed {
		emitOrderCompletedWithBinUOP(f.eng, supply.ID, supply.UUID, supply.OrderType, &nodeID, 40)
		supply, err = f.db.GetOrder(supply.ID)
		testutil.MustNoErr(t, err, "the supply, landed")
		row = protocol.NodeBinsRow{Node: "CO-NODE", Occupied: true, BinID: *supply.BinID, PayloadCode: "PART-NEW", Stocked: true}
	}
	holdActableBins(t, f.eng, row)
	testutil.MustNoErr(t, f.eng.CancelChangeover(f.processID, true), "CANCEL")
	f.cancelled(t, "CANCEL")
	return f, nodeID, sid, supply
}

// positionTile is the position's tile on the station's view.
func positionTile(t *testing.T, f cancelFx, sid, nodeID int64) domain.StationNodeView {
	t.Helper()
	view, err := f.eng.stationService.BuildView(context.Background(), sid)
	testutil.MustNoErr(t, err, "the station's view")
	i := slices.IndexFunc(view.Nodes, func(n domain.StationNodeView) bool { return n.Node.ID == nodeID })
	if i < 0 {
		t.Fatalf("the station's view has no tile for the position")
	}
	return view.Nodes[i]
}

// ordersAt asserts the position's live orders number want (-1: at least one,
// each carrying PART-OLD, the staying part, or no part), and returns how many
// there are.
func ordersAt(t *testing.T, f cancelFx, nodeID int64, when string, want int) int {
	t.Helper()
	live, err := f.db.ListActiveOrdersByProcessNode(nodeID)
	testutil.MustNoErr(t, err, "the position's live orders")
	switch {
	case want >= 0 && len(live) != want:
		t.Errorf("%s: the position has %d live order(s), want %d", when, len(live), want)
	case want < 0 && len(live) == 0:
		t.Errorf("%s: the position has no live order, want an ask for PART-OLD", when)
	}
	for _, o := range live {
		if want < 0 && o.PayloadCode != "" && o.PayloadCode != "PART-OLD" {
			t.Errorf("%s: order %d carries %s, want PART-OLD, the staying style's", when, o.ID, o.PayloadCode)
		}
	}
	return len(live)
}

// tileClaimPart is the part a tile's claim names, "no claim" without one.
func tileClaimPart(tile domain.StationNodeView) string {
	if tile.ActiveClaim == nil {
		return "no claim"
	}
	return tile.ActiveClaim.PayloadCode
}

// TestChangeoverCancel_ASpotALegSetABinDownOnIsCores: a supply leg set its new
// bin down on the kept spot (its staging) and waits there with its rest still
// to lift it. The cancel waits for Core to take the bin off the
// spot with its order, and asks nothing for the spot until then; whatever the
// bins copy still shows there, Core is then asked for the staying part, and
// decides on its own rows. A leg not yet with the fleet set nothing down.
func TestChangeoverCancel_ASpotALegSetABinDownOnIsCores(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		flown bool
	}{{"set down and waiting", true}, {"not yet with the fleet", false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := pinCase{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeTwoRobot, read: readBare, staging: true}
			fx := c.seed(t)
			coreFor(t, fx.eng).orders = pickNothing
			coID := startKSChangeover(t, fx)
			var leg *domain.Order
			for _, o := range changeoverLegs(t, fx) {
				steps, err := fx.eng.storedStepsOf(o.ID)
				testutil.MustNoErr(t, err, "the leg's steps")
				if drops, lifts := spotSteps(steps, pinSpot); drops && lifts {
					leg = &o
				}
			}
			if leg == nil {
				t.Fatalf("fixture: no leg sets a bin down on %s and lifts it again", pinSpot)
			}
			if tc.flown {
				stageAtItsWait(t, fx.db, leg.ID)
			}
			rows := map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"},
				pinSpot: {Occupied: true, PayloadCode: "PART-NEW"}}
			bridgeCore(t, fx.eng, pinNodeBinsStub(t, rows, nil).URL)
			fx.holdRows(t, rows)

			withCascade(fx)
			core := coreFor(t, fx.eng)
			if err := fx.eng.CancelProcessChangeover(fx.processID); !errors.Is(err, ErrCancelAwaitsCore) {
				t.Fatalf("CANCEL with its legs running = %v, want ErrCancelAwaitsCore", err)
			}
			takeSpareAsks(t, fx.eng, protocol.SpareKeepResponse{})
			fx.eng.sweepCellLevels()
			wantSpotAsks(t, fx.eng, "the CANCEL still waiting", pinSpot)
			for _, o := range changeoverLegs(t, fx) {
				if o.ID != leg.ID || !tc.flown {
					core.end(t, fx.eng, "KSCO-PROC", protocol.ChangeoverOrder{OrderUUID: o.UUID})
				}
			}
			if tc.flown {
				testutil.MustNoErr(t, fx.db.UpdateOrderStatus(leg.ID, string(protocol.StatusInTransit)), "lifted off the spot")
				core.takesHome(t, fx.eng, leg.ID)
			}
			if co, err := fx.db.GetProcessChangeoverByID(coID); err != nil || co.State != domain.ChangeoverCancelled {
				t.Fatalf("the changeover reads %+v (%v) once its legs are off the cell, want cancelled", co, err)
			}

			wantSpotAsks(t, fx.eng, "after the CANCEL", pinSpot, "keep PART-OLD for L1")
		})
	}
}
