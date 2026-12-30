package engine

import (
	"slices"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
)

// changeover_act_again_test.go: a changeover's act asked again. While a
// changeover is open and a changing position still waits on an order that is
// not the changeover's own, Core's act is asked again, whatever became of the
// act before it: never heard, answered too late, lost with a restart, or
// answered before the order it was for reached Core.

// aMinute is the Edge's minute pass and the heartbeat ack after it.
func aMinute(eng *Engine) {
	eng.reconcileDemand()
	ackHeld(eng)
}

// oldOrderEnds asserts the act asked again was one, for co and naming only the
// position, and that Core's answer to it ends the old order and plans the
// position.
func (f cancelFx) oldOrderEnds(t *testing.T, eng *Engine, old *domain.Order) {
	t.Helper()
	acts := actsOnOutbox(t, eng)
	if len(acts) != 1 {
		t.Fatalf("with a position waiting on an old order Core still works, %d act(s) were asked again, want 1", len(acts))
	}
	if a := acts[0].ask; a.Changeover != f.co.ID || a.OnlyOrigin || a.Origin == "" ||
		a.Origin != eng.changeoverOrigin(f.co.ID).ID || !slices.Contains(a.Nodes, "CO-NODE") {
		t.Errorf("the act asked again is %+v, want START's for changeover %d at CO-NODE, its own orders left alone", a, f.co.ID)
	}
	coreFor(t, eng).holdActs(false)
	coreFor(t, eng).answer(t, eng)
	if s := reloadStatus(t, f.db, old.ID); s != orders.StatusCancelled {
		t.Errorf("after Core took the act the old order reads %s, want ended", s)
	}
}

// planned asserts the changeover's one position has its order.
func (f cancelFx) planned(t *testing.T, why string) {
	t.Helper()
	if tk := f.tasks(t)[0]; !positionPlanned(&tk) {
		t.Errorf("%s: the position reads %s, note %q, want it planned", why, taskReads(&tk), tk.SkipNote)
	}
}

// openLostActFx is openWaitingCancelFx with START's act sent and never
// answered.
func openLostActFx(t *testing.T) (cancelFx, *domain.Order) {
	t.Helper()
	db := testEngineDB(t)
	processID, nodeID, from, to, _, _ := seedChangeoverScenario(t, db)
	eng := testEngineWithOrderBridge(t, db)
	oldID := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-old-leg", "PART-OLD", orders.StatusQueued)
	core := coreFor(t, eng)
	core.holdActs(true)
	co, err := eng.StartProcessChangeover(processID, to, "test", "")
	testutil.MustNoErr(t, err, "START")
	f := cancelFx{db: db, eng: eng, core: core, processID: processID, from: from, co: co}
	old, err := db.GetOrder(oldID)
	testutil.MustNoErr(t, err, "the old order")
	return f, old
}

// sent takes every act off the outbox, as the broker does.
func (f cancelFx) sent(t *testing.T) {
	t.Helper()
	for _, a := range actsOnOutbox(t, f.eng) {
		testutil.MustNoErr(t, f.db.AckOutbox(a.id), "the act, sent")
	}
}

// expired is every act out past its life and its forget time.
func (f cancelFx) expired() {
	f.eng.asks.mu.Lock()
	defer f.eng.asks.mu.Unlock()
	for _, p := range f.eng.asks.pending {
		p.expires = clock.Now().Add(-time.Second)
	}
}

// restarted is a new engine on f's database, booted.
func (f cancelFx) restarted(t *testing.T) *Engine {
	t.Helper()
	eng := testEngineWithOrderBridge(t, f.db)
	coreFor(t, eng).holdActs(true)
	eng.restoreChangeoverState()
	return eng
}

// TestChangeoverStart_ItsActIsAskedAgainWhileAPositionWaits: a position waits
// on an old order still alive at Core. The act is asked again, once at a time,
// and the position is planned with nobody pressing anything.
func TestChangeoverStart_ItsActIsAskedAgainWhileAPositionWaits(t *testing.T) {
	t.Parallel()
	t.Run("Core answered it before the old order reached Core", func(t *testing.T) {
		t.Parallel()
		f, old := openWaitingCancelFx(t) // Core took the act and picked nothing
		f.core.mu.Lock()
		f.core.orders = nil
		f.core.mu.Unlock()
		f.core.holdActs(true)
		aMinute(f.eng)
		aMinute(f.eng)
		f.oldOrderEnds(t, f.eng, old)
		f.planned(t, "Core took the act asked again")
	})
	t.Run("the Edge restarted with it sent and not answered", func(t *testing.T) {
		t.Parallel()
		f, old := openLostActFx(t)
		f.sent(t)
		eng := f.restarted(t)
		aMinute(eng)
		f.oldOrderEnds(t, eng, old)
		f.planned(t, "after the restart")
	})
	t.Run("the Edge restarted with it still on the outbox", func(t *testing.T) {
		t.Parallel()
		f, old := openLostActFx(t)
		eng := f.restarted(t)
		aMinute(eng)
		if n := len(actsOnOutbox(t, eng)); n != 1 {
			t.Errorf("%d act(s) on the outbox after the restart, want START's own and no second", n)
		}
		core := coreFor(t, eng)
		core.refuseAct = "Core is busy"
		core.holdActs(false)
		core.answer(t, eng)
		if co, err := f.db.GetProcessChangeoverByID(f.co.ID); err != nil || co.State != domain.ChangeoverCancelled {
			t.Errorf("Core refused START's own act after the restart: the changeover reads %+v (%v), want it taken back", co, err)
		}
		if s := reloadStatus(t, f.db, old.ID); s != old.Status {
			t.Errorf("the old order reads %s, want it as it was (%s)", s, old.Status)
		}
	})
}

// TestForcedCutover_ItsActIsAskedAgainWhileAnOldOrderWorksThePosition: a
// changeover completed past its gate with a position still waiting. Its act
// lost, or answered before the old order reached Core, is asked again, before
// or after a restart, and the old order ends; the position is not planned, the
// changeover being over. An order made for the position since is not Core's to
// end, so nothing is asked about it.
func TestForcedCutover_ItsActIsAskedAgainWhileAnOldOrderWorksThePosition(t *testing.T) {
	t.Parallel()
	forced := func(t *testing.T) (cancelFx, *domain.Order) {
		t.Helper()
		f, old := openWaitingCancelFx(t)
		f.core.mu.Lock()
		f.core.orders = nil
		f.core.mu.Unlock()
		f.core.holdActs(true)
		to := f.co.ToStyleID
		testutil.MustNoErr(t, f.eng.SetProcessActiveStyle(f.processID, &to), "the forced cutover")
		if co, err := f.db.GetProcessChangeoverByID(f.co.ID); err != nil || co.State != domain.ChangeoverCompleted {
			t.Fatalf("fixture: the changeover reads %+v (%v), want completed", co, err)
		}
		if n := len(actsOnOutbox(t, f.eng)); n != 1 {
			t.Fatalf("fixture: %d act(s) at the forced cutover, want its one", n)
		}
		f.sent(t)
		return f, old
	}
	t.Run("its act was lost", func(t *testing.T) {
		t.Parallel()
		f, old := forced(t)
		f.expired()
		aMinute(f.eng)
		aMinute(f.eng)
		f.oldOrderEnds(t, f.eng, old)
	})
	t.Run("the Edge restarted", func(t *testing.T) {
		t.Parallel()
		f, old := forced(t)
		eng := f.restarted(t)
		aMinute(eng)
		aMinute(eng)
		f.oldOrderEnds(t, eng, old)
	})
	t.Run("an order made since is left alone", func(t *testing.T) {
		t.Parallel()
		f, old := forced(t)
		f.expired()
		testutil.MustNoErr(t, f.db.UpdateOrderStatus(old.ID, string(orders.StatusCancelled)), "the old order ends")
		seedOrderAt(t, f.db, *old.ProcessNodeID, "CO-NODE", "uuid-new-request", "PART-NEW", orders.StatusQueued)
		aMinute(f.eng)
		aMinute(f.eng)
		if n := len(actsOnOutbox(t, f.eng)); n != 0 {
			t.Errorf("%d act(s) asked with only an order made since the cutover at the position, want none", n)
		}
	})
}

// TestChangeoverAct_AskedAgainOnlyForWhatCoreWouldEnd: nothing is asked where
// Core has nothing to do or cannot be heard: the old order is on its way home
// by Core's act, or delivered and waiting to be confirmed; or no ack has come,
// where a minute with Core away puts no act on the outbox to pile up.
func TestChangeoverAct_AskedAgainOnlyForWhatCoreWouldEnd(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		set  func(t *testing.T, f cancelFx, old *domain.Order)
		pass func(eng *Engine)
	}{
		{"Core sent it home", func(t *testing.T, f cancelFx, old *domain.Order) {
			testutil.MustNoErr(t, f.db.UpdateOrderStatus(old.ID, string(orders.StatusStaged)), "staged")
			testutil.MustNoErr(t, f.db.MarkOrderSentHome(old.UUID), "sent home")
		}, aMinute},
		{"it is delivered", func(t *testing.T, f cancelFx, old *domain.Order) {
			testutil.MustNoErr(t, f.db.UpdateOrderStatus(old.ID, string(orders.StatusDelivered)), "delivered")
		}, aMinute},
		{"Core is not heard", func(*testing.T, cancelFx, *domain.Order) {}, func(eng *Engine) { eng.reconcileDemand() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f, old := openWaitingCancelFx(t)
			f.core.holdActs(true)
			c.set(t, f, old)
			for i := 0; i < 5; i++ {
				c.pass(f.eng)
			}
			if n := len(actsOnOutbox(t, f.eng)); n != 0 {
				t.Errorf("%d act(s) asked again, want none", n)
			}
			if tk := f.tasks(t)[0]; tk.State != domain.NodeTaskWaiting {
				t.Errorf("the position reads %s, want waiting on the old order still", taskReads(&tk))
			}
		})
	}
}

// TestChangeoverAct_AskedAgainNamesOnlyTheWaitingPositions: of two changing
// positions one is planned and has an order a person made since; the other
// waits. The act asked again names the waiting one alone, so the order at the
// planned one runs on.
func TestChangeoverAct_AskedAgainNamesOnlyTheWaitingPositions(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, from, to, _, _ := seedChangeoverScenario(t, db)
	otherID := twoPositions(t, db, processID, from, to)
	eng := testEngineWithOrderBridge(t, db)
	core := coreFor(t, eng)
	core.orders = pickNothing
	old := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-old-leg", "PART-OLD", orders.StatusQueued)
	co, err := eng.StartProcessChangeover(processID, to, "test", "")
	testutil.MustNoErr(t, err, "START")
	second, err := db.GetChangeoverNodeTaskByNode(co.ID, otherID)
	testutil.MustNoErr(t, err, "the second position's task")
	if !positionPlanned(second) {
		t.Fatalf("fixture: the second position reads %s, want planned at CONFIRM", taskReads(second))
	}
	since := seedOrderAt(t, db, otherID, "CO-NODE-2", "uuid-since", "PART-NEW-2", orders.StatusQueued)
	core.mu.Lock()
	core.orders = nil
	core.mu.Unlock()

	aMinute(eng)
	core.answer(t, eng)
	asks := core.taken()
	if last := asks[len(asks)-1]; last.kind != protocol.AskChangeoverAct || last.ask.Origin == "" ||
		!slices.Contains(last.ask.Nodes, "CO-NODE") || slices.Contains(last.ask.Nodes, "CO-NODE-2") {
		t.Errorf("the last act Core took is %+v, want one naming the waiting CO-NODE and not CO-NODE-2", last)
	}
	if s := reloadStatus(t, db, old); s != orders.StatusCancelled {
		t.Errorf("the old order reads %s, want ended", s)
	}
	if s := reloadStatus(t, db, since); s != orders.StatusQueued {
		t.Errorf("the order made since START at the planned position reads %s, want it left queued", s)
	}
}

// TestChangeoverAct_ASwitchedPositionsOldOrderIsNamed: Complete Station taken
// at a position still waiting on an old order. The act asked again names the
// position until the old order ends, though the position itself has gone over.
// Core ends every order at a position it is told of but the changeover's own, so
// one made there since for the entering style ends with it.
func TestChangeoverAct_ASwitchedPositionsOldOrderIsNamed(t *testing.T) {
	t.Parallel()
	f, old := openWaitingCancelFx(t)
	f.core.holdActs(true)
	testutil.MustNoErr(t, f.eng.SwitchNodeToTarget(f.processID, *old.ProcessNodeID), "Complete Station")
	if tk := f.tasks(t)[0]; tk.State != domain.NodeTaskSwitched {
		t.Fatalf("fixture: the position reads %s, want switched", taskReads(&tk))
	}
	since := seedOrderAt(t, f.db, *old.ProcessNodeID, "CO-NODE", "uuid-since", "PART-NEW", orders.StatusQueued)
	f.core.mu.Lock()
	f.core.orders = nil
	f.core.mu.Unlock()
	aMinute(f.eng)
	f.oldOrderEnds(t, f.eng, old)
	if s := reloadStatus(t, f.db, since); s != orders.StatusCancelled {
		t.Errorf("the entering style's order made since reads %s; Core ends every order there but the changeover's own", s)
	}
	f.core.holdActs(true)
	aMinute(f.eng)
	if n := len(actsOnOutbox(t, f.eng)); n != 0 {
		t.Errorf("%d act(s) asked with nothing old left at the position, want none", n)
	}
}

// TestOldOrders_WhatAChangeoverStillClears: the one answer the RELEASE doors,
// the tile and the act asked again share, by where the order's position stands
// in the changeover. One order at CO-NODE, made before START unless since.
func TestOldOrders_WhatAChangeoverStillClears(t *testing.T) {
	t.Parallel()
	const waiting, planned, switched = domain.NodeTaskWaiting, domain.NodeTaskStagingRequested, domain.NodeTaskSwitched
	const active, completed = domain.ChangeoverActive, domain.ChangeoverCompleted
	at := func(s protocol.Status) string { return `UPDATE orders SET status='` + string(s) + `' WHERE id=?` }
	for _, c := range []struct {
		name  string
		co    domain.ChangeoverState
		task  domain.NodeTaskState
		part  string
		since bool
		set   string // done to the order
		want  bool
	}{
		{"at a position that waits", active, waiting, "PART-OLD", false, "", true},
		{"at one that waits, whatever its part and time", active, waiting, "PART-NEW", true, "", true},
		{"at one that waits, with a bin on it already", active, waiting, "PART-OLD", false, at(orders.StatusInTransit), true},
		{"at one that waits, the changeover's own", active, waiting, "PART-OLD", false,
			`UPDATE orders SET origin_id=(SELECT origin_id FROM process_changeovers) WHERE id=?`, false},
		{"at one that waits, delivered", active, waiting, "PART-OLD", false, at(orders.StatusDelivered), false},
		{"at one that waits, its robot gone with the bin", active, waiting, "PART-OLD", false,
			`UPDATE orders SET departed_at=CURRENT_TIMESTAMP WHERE id=?`, false},
		{"at one already ordered for", active, planned, "PART-OLD", false, "", false},
		{"at one switched, the old style's", active, switched, "PART-OLD", false, "", true},
		{"at one switched, the entering style's", active, switched, "PART-NEW", false, "", false},
		{"at one switched, made since", active, switched, "PART-OLD", true, "", false},
		{"cut over by force past it, the old style's", completed, waiting, "PART-OLD", false, "", true},
		{"cut over by force past it, made since", completed, waiting, "PART-OLD", true, "", false},
		{"cut over by force past it, with no part named", completed, waiting, "", false, "", false},
		{"the changeover being cancelled", domain.ChangeoverCancelling, waiting, "PART-OLD", false, "", false},
		{"the changeover cancelled", domain.ChangeoverCancelled, waiting, "PART-OLD", false, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f, old := openWaitingCancelFx(t)
			exec := func(q string, args ...any) {
				t.Helper()
				_, err := f.db.DB.Exec(q, args...)
				testutil.MustNoErr(t, err, q)
			}
			exec(`UPDATE process_changeovers SET state=?, started_at='2026-01-05 08:00:00'`, c.co)
			exec(`UPDATE changeover_node_tasks SET state=?`, c.task)
			made := "2026-01-05 07:00:00"
			if c.since {
				made = "2026-01-05 09:00:00"
			}
			exec(`UPDATE orders SET payload_code=?, created_at=? WHERE id=?`, c.part, made, old.ID)
			if c.set != "" {
				exec(c.set, old.ID)
			}
			co := changeoverRow(t, f.db, f.co.ID)
			live, err := f.db.ListActiveOrdersByProcessStrict(f.processID)
			testutil.MustNoErr(t, err, "the live orders")
			got, err := f.eng.OldOrdersAt(co, live)
			testutil.MustNoErr(t, err, "the old orders")
			if (got[old.ID] == "CO-NODE") != c.want || (!c.want && len(got) != 0) {
				t.Errorf("still clearing %v; want order %d at CO-NODE: %v", got, old.ID, c.want)
			}
			// With no episode the changeover's own orders cannot be told from
			// the rest, so none is said to be old.
			exec(`UPDATE process_changeovers SET origin_id=''`)
			if got, err := f.eng.OldOrdersAt(co, live); err != nil || len(got) != 0 {
				t.Errorf("a changeover with no episode still clears %v (%v), want nothing", got, err)
			}
		})
	}
}

// TestChangeoverCancel_AnAnsweredActIsAskedAgainWhileItsOwnOrdersWork: CANCEL's
// act, answered before one of the changeover's own orders reached Core, is
// asked again while that order works the position, and the cancel finishes.
func TestChangeoverCancel_AnAnsweredActIsAskedAgainWhileItsOwnOrdersWork(t *testing.T) {
	t.Parallel()
	f := openCancelFx(t, false)
	f.core.mu.Lock()
	f.core.orders = pickNothing
	f.core.mu.Unlock()
	// The answer comes within CANCEL's wait and ends nothing.
	if err := f.eng.CancelChangeover(f.processID, true); err == nil {
		t.Fatal("fixture: CANCEL finished with its orders working the position")
	}
	f.stillOpen(t, "Core's act picked nothing")
	f.core.mu.Lock()
	f.core.orders = nil
	f.core.mu.Unlock()
	aMinute(f.eng)
	f.core.answer(t, f.eng)
	f.cancelled(t, "Core took the act asked again")
}

// TestChangeoverStart_TheMinutePassPlansAWaitingPosition: the old order's end
// reached the row and no event came of it (the Edge went down on it, a write no
// event follows). The minute pass plans the position it was waited on at.
func TestChangeoverStart_TheMinutePassPlansAWaitingPosition(t *testing.T) {
	t.Parallel()
	f, old := openWaitingCancelFx(t)
	testutil.MustNoErr(t, f.db.UpdateOrderStatus(old.ID, string(orders.StatusCancelled)), "the old order's end")
	if n := f.legs(t); n != 0 {
		t.Fatalf("fixture: %d position(s) planned with no event, want none", n)
	}
	f.eng.reconcileDemand()
	f.planned(t, "the minute pass")
}
