package engine

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/release"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// TestChangeoverCancel_ThroughCoresAct: CANCEL goes through Core's door as
// START does. A Core that does not answer the changeover's asks refuses it
// having written nothing; unconfirmed, with a robot Core would send home with
// a bin, it returns START's confirm having asked Core's look alone; confirmed,
// Core's act names the position and the positions START stored as indexed
// over by it (a carrier coming behind a front is ended there), and takes the
// changeover's own orders alone; the leg staged at its wait is sent home and
// the other ends at Core's word.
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

	beforeAnyAck(eng)
	// CANCEL's words name no button: the station's reads CANCEL, the
	// Changeover page's Cancel Changeover.
	want := "cannot cancel changeover — Core has not answered this station yet; nothing was changed, " +
		"try again in a minute"
	if err := eng.CancelChangeover(processID, true); err == nil || err.Error() != want {
		t.Errorf("CANCEL with a Core that does not answer the act = %v, want %q", err, want)
	}
	unchanged("Core not answering")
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
	testutil.MustNoErr(t, eng.CancelChangeover(processID, true), "CANCEL confirmed")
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
	proc, err := db.GetProcess(processID)
	testutil.MustNoErr(t, err, "the process")
	if proc.ActiveStyleID == nil || *proc.ActiveStyleID != fromStyleID || proc.TargetStyleID != nil {
		t.Errorf("the process runs %v toward %v, want style %d and no target", proc.ActiveStyleID, proc.TargetStyleID, fromStyleID)
	}
}

// TestChangeoverCancel_AppliesOnCoresAnswer: CANCEL queues Core's act and
// writes nothing of the cancel; the cancel applies on Core's answer. Refused,
// nothing changed and the changeover is open. Not answered in the tap's wait,
// the tap says so, a second CANCEL sends nothing, Core ending a leg meanwhile
// leaves its task as it stood, and the late answer cancels the changeover;
// after an Edge restart too, read off Core's ends (the act's own and its
// partner's by the pair rule), so no CUTOVER goes through before the answer.
// A START answer that arrives while the act is out makes no order; a refusal
// then plans the positions it held.
func TestChangeoverCancel_AppliesOnCoresAnswer(t *testing.T) {
	t.Parallel()
	type fx struct {
		db              *store.DB
		eng             *Engine
		core            *changeoverCore
		processID, from int64
		co              *processes.Changeover
	}
	open := func(t *testing.T, holdStart bool) fx {
		t.Helper()
		db := testEngineDB(t)
		processID, _, from, to, _, _ := seedChangeoverScenario(t, db)
		eng := testEngine(t, db)
		core := coreFor(t, eng)
		core.holdActs(holdStart)
		co, err := eng.StartProcessChangeover(processID, to, "test", "")
		testutil.MustNoErr(t, err, "START")
		return fx{db: db, eng: eng, core: core, processID: processID, from: from, co: co}
	}
	tasks := func(t *testing.T, f fx) []processes.NodeTask {
		t.Helper()
		tk, err := f.db.ListChangeoverNodeTasks(f.co.ID)
		testutil.MustNoErr(t, err, "the tasks")
		return tk
	}
	stillOpen := func(t *testing.T, f fx, why string) {
		t.Helper()
		if open, err := f.db.GetActiveProcessChangeover(f.processID); err != nil || open.ID != f.co.ID {
			t.Errorf("%s: the open changeover is %+v (%v), want %d still", why, open, err, f.co.ID)
		}
		for _, tk := range tasks(t, f) {
			if tk.State == domain.NodeTaskCancelled {
				t.Errorf("%s: task %d was cancelled", why, tk.ID)
			}
		}
	}
	cancelled := func(t *testing.T, f fx, why string) {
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
	legs := func(t *testing.T, f fx) int {
		t.Helper()
		n := 0
		for _, tk := range tasks(t, f) {
			if tk.NextMaterialOrderID != nil {
				n++
			}
		}
		return n
	}

	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		f := open(t, false)
		f.core.refuseCancels("Core is busy")
		err := f.eng.CancelChangeover(f.processID, true)
		want := "cannot cancel changeover — Core refused it (Core is busy); nothing was changed, try again"
		if err == nil || err.Error() != want {
			t.Errorf("a refused CANCEL = %v, want %q", err, want)
		}
		stillOpen(t, f, "refused")
	})

	t.Run("answered late", func(t *testing.T) {
		t.Parallel()
		f := open(t, false)
		f.eng.wireEventHandlers()
		task := tasks(t, f)[0]
		if task.OldMaterialReleaseOrderID == nil {
			t.Fatalf("fixture: task %+v has no evac", task)
		}
		f.core.holdActs(true)
		if err := f.eng.CancelChangeover(f.processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
			t.Fatalf("CANCEL with Core's answer still to come = %v, want ErrCancelAwaitsCore", err)
		}
		if got, want := ErrCancelAwaitsCore.Error(), "Cancel sent — Core has not answered yet; "+
			"the changeover is cancelled when it does"; got != want {
			t.Errorf("the pending CANCEL says %q, want %q", got, want)
		}
		stillOpen(t, f, "Core not answered")
		asked := len(f.core.taken())
		if err := f.eng.CancelChangeover(f.processID, false); !errors.Is(err, ErrCancelAwaitsCore) {
			t.Errorf("a second CANCEL while the act is out = %v, want ErrCancelAwaitsCore", err)
		}
		if n := len(f.core.taken()) - asked; n != 0 {
			t.Errorf("a second CANCEL asked Core %d time(s), want none", n)
		}
		evac, err := f.db.GetOrder(*task.OldMaterialReleaseOrderID)
		testutil.MustNoErr(t, err, "the evac")
		f.core.end(t, f.eng, "CO-PROC", protocol.ChangeoverOrder{OrderUUID: evac.UUID, Why: "its robot has lifted nothing"})
		f.eng.Events.Emit(Event{Type: EventOrderCompleted, Payload: OrderCompletedEvent{OrderID: evac.ID,
			OrderUUID: evac.UUID, OrderType: evac.OrderType, ProcessNodeID: evac.ProcessNodeID}})
		if now, err := f.db.GetChangeoverNodeTaskByNode(f.co.ID, task.ProcessNodeID); err != nil || now.State != task.State {
			t.Errorf("the task reads %+v (%v) after Core ended its evac with the act out, want %s as it stood",
				now, err, task.State)
		}
		f.core.holdActs(false)
		f.core.answer(t, f.eng)
		cancelled(t, f, "the late answer")
	})

	t.Run("answered late across a restart", func(t *testing.T) {
		t.Parallel()
		f := open(t, false)
		task := tasks(t, f)[0]
		if task.NextMaterialOrderID == nil || task.OldMaterialReleaseOrderID == nil {
			t.Fatalf("fixture: task %+v has no swap", task)
		}
		f.core.holdActs(true)
		if err := f.eng.CancelChangeover(f.processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
			t.Fatalf("CANCEL with Core's answer still to come = %v, want ErrCancelAwaitsCore", err)
		}
		restarted := testEngine(t, f.db)
		restarted.wireEventHandlers()
		// Core's act ends the evac, and the pair rule its partner, each in
		// Core's words (dispatch's changeoverAct and HandleSwapPeerTerminal).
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
			testutil.MustNoErr(t, restarted.orderMgr.HandleCancelledNotice(&protocol.OrderCancelled{OrderUUID: o.UUID,
				Reason: end.why, Code: end.code}), "Core's end of a leg")
			restarted.Events.Emit(Event{Type: EventOrderCompleted, Payload: OrderCompletedEvent{OrderID: o.ID,
				OrderUUID: o.UUID, OrderType: o.OrderType, ProcessNodeID: o.ProcessNodeID}})
		}
		if now, err := f.db.GetChangeoverNodeTaskByNode(f.co.ID, task.ProcessNodeID); err != nil || now.State != task.State {
			t.Errorf("the task reads %+v (%v) after Core ended its legs across a restart, want %s as it stood",
				now, err, task.State)
		}
		if err := restarted.CompleteProcessProductionCutover(f.processID); err == nil {
			t.Error("CUTOVER with Core's ends in and its answer to come went through, want it refused")
		}
		coreFor(t, restarted).answer(t, restarted)
		cancelled(t, f, "the late answer after a restart")
	})

	t.Run("a START answer while the act is out", func(t *testing.T) {
		t.Parallel()
		f := open(t, true)
		if err := f.eng.CancelChangeover(f.processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
			t.Fatalf("CANCEL with Core's answer still to come = %v, want ErrCancelAwaitsCore", err)
		}
		f.core.holdActs(false)
		f.core.answer(t, f.eng)
		if n := legs(t, f); n != 0 {
			t.Errorf("%d position(s) planned on START's answer with the CANCEL's act out, want none", n)
		}
		cancelled(t, f, "the CANCEL's answer")
	})

	t.Run("refused after a START answer it held", func(t *testing.T) {
		t.Parallel()
		f := open(t, true)
		if err := f.eng.CancelChangeover(f.processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
			t.Fatalf("CANCEL with Core's answer still to come = %v, want ErrCancelAwaitsCore", err)
		}
		f.core.refuseCancels("Core is busy")
		f.core.holdActs(false)
		f.core.answer(t, f.eng)
		stillOpen(t, f, "refused")
		if n := legs(t, f); n == 0 {
			t.Error("no position planned after the CANCEL was refused, want START's held answer to plan them")
		}
	})
}

// TestChangeoverCancel_ASpotALegSetABinDownOnIsCores: a supply leg set its new
// bin down on the kept spot (its staging) and waits there with its rest still
// to lift it (decision 21). CANCEL decides that spot nothing: Core's act takes
// the bin with its order, so the Edge orders no return of it. The leg not yet
// with the fleet set nothing down, and the bin there is the spot's own, decided
// by the cancel as at any decision point.
func TestChangeoverCancel_ASpotALegSetABinDownOnIsCores(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		flown   bool
		returns int
	}{{"set down and waiting", true, 0}, {"not yet with the fleet", false, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := pinCase{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeTwoRobot, read: readBare, staging: true}
			fx := c.seed(t)
			coreFor(t, fx.eng).orders = pickNothing
			startKSChangeover(t, fx)
			var leg *domain.Order
			for _, o := range changeoverLegs(t, fx) {
				steps, err := fx.eng.storedStepsOf(o.ID)
				testutil.MustNoErr(t, err, "the leg's steps")
				if legSetAsideOn(steps, &domain.Order{Status: protocol.StatusInTransit}, pinSpot) {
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

			testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "CANCEL")

			if _, returns := liveSpot(t, fx, pinSpot); len(returns) != tc.returns {
				t.Errorf("returns from %s after the CANCEL = %+v, want %d", pinSpot, returns, tc.returns)
			}
		})
	}
}

// TestLegSetAsideOn_WhereTheLegStands: whether a leg may stand between
// setting a bin down on the spot and lifting it there again, from where the
// Edge knows it stands (its status and its last station wait), over a two
// robot supply and a single robot swap that both stage on the spot.
func TestLegSetAsideOn_WhereTheLegStands(t *testing.T) {
	t.Parallel()
	step := func(a, n, kind string) protocol.ComplexOrderStep {
		return protocol.ComplexOrderStep{Action: a, Node: n, WaitKind: kind}
	}
	const st = protocol.WaitKindStation
	twoRobot := []protocol.ComplexOrderStep{step(protocol.ActionPickup, "SRC", ""), step(protocol.ActionDropoff, "SPOT", ""),
		step(protocol.ActionWait, "SPOT", st), step(protocol.ActionPickup, "SPOT", ""), step(protocol.ActionDropoff, "L1", "")}
	singleRobot := []protocol.ComplexOrderStep{step(protocol.ActionPickup, "SRC", ""), step(protocol.ActionDropoff, "SPOT", ""),
		step(protocol.ActionWait, "L1", st), step(protocol.ActionPickup, "L1", ""), step(protocol.ActionDropoff, "PARK", ""),
		step(protocol.ActionPickup, "SPOT", ""), step(protocol.ActionDropoff, "L1", ""), step(protocol.ActionPickup, "PARK", ""),
		step(protocol.ActionDropoff, "OUT", "")}
	liftOnly := []protocol.ComplexOrderStep{step(protocol.ActionPickup, "SPOT", ""), step(protocol.ActionDropoff, "L1", "")}
	zero := 0
	for _, tc := range []struct {
		name   string
		steps  []protocol.ComplexOrderStep
		status protocol.Status
		wait   *int
		kind   string
		want   bool
	}{
		{"two robot, queued", twoRobot, protocol.StatusQueued, nil, "", false},
		{"two robot, dispatched", twoRobot, protocol.StatusDispatched, nil, "", true},
		{"two robot, driving to its wait", twoRobot, protocol.StatusInTransit, nil, "", true},
		{"two robot, at its wait", twoRobot, protocol.StatusStaged, &zero, st, true},
		{"two robot, released past its wait", twoRobot, protocol.StatusInTransit, &zero, "", true},
		{"two robot, delivered", twoRobot, protocol.StatusDelivered, &zero, "", false},
		{"single robot, at the line's wait", singleRobot, protocol.StatusStaged, &zero, st, true},
		{"single robot, released past it", singleRobot, protocol.StatusInTransit, &zero, "", true},
		{"a leg that only lifts from the spot", liftOnly, protocol.StatusInTransit, nil, "", false},
	} {
		o := &domain.Order{Status: tc.status, StationWait: tc.wait, WaitKind: tc.kind}
		if got := legSetAsideOn(tc.steps, o, "SPOT"); got != tc.want {
			t.Errorf("%s: set aside = %v, want %v", tc.name, got, tc.want)
		}
		if legSetAsideOn(tc.steps, o, "ELSEWHERE") {
			t.Errorf("%s: set aside on a spot it never touches", tc.name)
		}
	}
}
