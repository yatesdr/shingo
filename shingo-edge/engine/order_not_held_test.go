package engine

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/corecopy"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/release"
)

// order_not_held_test.go: a live order Core does not hold is ended, on Core's
// second answer that says so, once its own request has left the outbox.

// orderAsker is an engine whose order asks to Core are held for the test to
// answer.
type orderAsker struct {
	t    *testing.T
	eng  *Engine
	asks []orderAsked
}

type orderAsked struct {
	id    string
	uuids []string
}

func newOrderAsker(t *testing.T, eng *Engine) *orderAsker {
	t.Helper()
	a := &orderAsker{t: t, eng: eng}
	eng.SetSendFunc(func(env *protocol.Envelope) error {
		var data protocol.Data
		if err := env.DecodePayload(&data); err != nil || data.Subject != protocol.SubjectOrderStatusRequest {
			return err
		}
		var req protocol.OrderStatusRequest
		if err := json.Unmarshal(data.Body, &req); err != nil {
			return err
		}
		a.asks = append(a.asks, orderAsked{id: env.ID, uuids: req.OrderUUIDs})
		return nil
	})
	return a
}

// ask asks Core about every order now, d after the ask before it.
func (a *orderAsker) ask(d time.Duration) orderAsked {
	a.t.Helper()
	a.after(d)
	n := len(a.asks)
	testutil.MustNoErr(a.t, a.eng.RequestOrderStatusSync(), "ask Core about the orders")
	if len(a.asks) != n+1 {
		a.t.Fatalf("%d asks went out, want 1", len(a.asks)-n)
	}
	return a.asks[n]
}

// after moves what the asks are paced and counted by d into the past.
func (a *orderAsker) after(d time.Duration) {
	s := a.eng.coreSync
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ask.at.IsZero() {
		s.ask.at = s.ask.at.Add(-d)
	}
	for uuid, at := range s.missing {
		s.missing[uuid] = at.Add(-d)
	}
}

// answers is Core's answer to ask as the composition root takes it: every order
// asked about not held, but those held names (held, a snapshot of it queued) and
// those left out.
func (a *orderAsker) answers(ask orderAsked, held, leftOut []string) {
	var items []protocol.OrderStatusSnapshot
	for _, uuid := range ask.uuids {
		if slices.Contains(leftOut, uuid) {
			continue
		}
		it := protocol.OrderStatusSnapshot{OrderUUID: uuid}
		if slices.Contains(held, uuid) {
			it.Found, it.Status, it.Version = true, string(protocol.StatusQueued), 1
		}
		items = append(items, it)
	}
	a.eng.HandleOrderStatusSnapshots(items)
	a.eng.EndOrdersCoreDoesNotHold(ask.id, items)
}

// requestsTaken takes every REQUEST message off the outbox, as the broker does.
func requestsTaken(t *testing.T, eng *Engine) {
	t.Helper()
	rows, err := eng.db.ListUnsentOutboxByType([]string{protocol.TypeOrderRequest, protocol.TypeComplexOrderRequest})
	testutil.MustNoErr(t, err, "the unsent requests")
	for _, row := range rows {
		testutil.MustNoErr(t, eng.db.AckOutbox(row.ID), "sent")
	}
}

// TestOrderNotHeld_EndedOnTheSecondAnswerAPassApart: a two-robot REQUEST whose
// messages the broker took and Core never kept. The first answer that Core
// holds neither ends nothing; the second, a pass later, ends both, clears the
// line's order pointers and tells the station once, and REQUEST is taken again.
// With Core holding one of the two, that one stays: each order is ended on its
// own answers.
func TestOrderNotHeld_EndedOnTheSecondAnswerAPassApart(t *testing.T) {
	t.Parallel()
	for _, coreHoldsOne := range []bool{false, true} {
		t.Run(fmt.Sprintf("Core holds the partner %v", coreHoldsOne), func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			nodeID := seedLineSwapClaim(t, db, "NOTHELD", protocol.SwapModeTwoRobot)
			eng := testEngineWithOrderBridge(t, db)
			told := 0
			eng.Events.Subscribe(func(evt Event) {
				if _, ok := evt.Payload.(OrderCancelledByCoreEvent); ok {
					told++
				}
			})
			res, err := eng.RequestNodeMaterial(nodeID, 1)
			testutil.MustNoErr(t, err, "REQUEST")
			requestsTaken(t, eng)
			var held []string
			if coreHoldsOne {
				held = []string{res.OrderB.UUID}
			}

			core := newOrderAsker(t, eng)
			core.answers(core.ask(0), held, nil)
			for _, o := range []*domain.Order{res.OrderA, res.OrderB} {
				if s := reloadStatus(t, db, o.ID); protocol.IsTerminal(s) {
					t.Fatalf("order %d reads %s after one answer, want it live", o.ID, s)
				}
			}
			if _, err := eng.RequestNodeMaterial(nodeID, 1); err == nil {
				t.Fatal("fixture: REQUEST is taken with a swap in flight")
			}

			core.answers(core.ask(orderAskEvery), held, nil)
			if s := reloadStatus(t, db, res.OrderA.ID); s != orders.StatusCancelled {
				t.Errorf("order A reads %s after the second answer, want cancelled", s)
			}
			if told != 1 {
				t.Errorf("the station was told %d times of the dead swap, want once", told)
			}
			sB := reloadStatus(t, db, res.OrderB.ID)
			if coreHoldsOne {
				if sB != orders.StatusQueued {
					t.Errorf("order B, which Core holds queued, reads %s", sB)
				}
				return
			}
			if sB != orders.StatusCancelled {
				t.Errorf("order B reads %s after the second answer, want cancelled", sB)
			}
			rt, err := db.GetProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "the line's runtime")
			if rt.ActiveOrderID != nil || rt.StagedOrderID != nil {
				t.Errorf("the line still points at orders %v and %v", rt.ActiveOrderID, rt.StagedOrderID)
			}
			if rt.AutoReorder.Held != domain.HoldNone {
				t.Errorf("auto-reorder is held (%+v), want it free to ask again", rt.AutoReorder)
			}
			if _, err := eng.RequestNodeMaterial(nodeID, 1); err != nil {
				t.Errorf("REQUEST after both orders ended: %v, want it taken", err)
			}
		})
	}
}

// TestOrderNotHeld_WhatEndsNothing: each answer, or want of one, that is not
// Core saying twice in a row, a pass apart, that it holds no order whose request
// it was sent.
func TestOrderNotHeld_WhatEndsNothing(t *testing.T) {
	t.Parallel()
	const five = orderAskEvery
	for name, run := range map[string]func(t *testing.T, core *orderAsker, uuid string){
		"its request is still on the outbox": func(_ *testing.T, core *orderAsker, _ string) {
			for i := 0; i < 4; i++ {
				core.answers(core.ask(five), nil, nil)
			}
		},
		"the first answer crossed the request": func(t *testing.T, core *orderAsker, _ string) {
			crossed := core.ask(five)
			requestsTaken(t, core.eng)
			core.answers(crossed, nil, nil)
			core.answers(core.ask(five), nil, nil)
		},
		"Core held it at the ask between": func(t *testing.T, core *orderAsker, uuid string) {
			requestsTaken(t, core.eng)
			core.answers(core.ask(five), nil, nil)
			core.answers(core.ask(five), []string{uuid}, nil)
			core.answers(core.ask(five), nil, nil)
		},
		"Core could not read it at the ask between": func(t *testing.T, core *orderAsker, uuid string) {
			requestsTaken(t, core.eng)
			core.answers(core.ask(five), nil, nil)
			core.answers(core.ask(five), nil, []string{uuid})
			core.answers(core.ask(five), nil, nil)
		},
		"one answer delivered twice": func(t *testing.T, core *orderAsker, _ string) {
			requestsTaken(t, core.eng)
			ask := core.ask(five)
			core.answers(ask, nil, nil)
			core.after(five)
			core.answers(ask, nil, nil)
		},
		"the answer that crossed the request came after the next ask": func(t *testing.T, core *orderAsker, _ string) {
			crossed := core.ask(five)
			requestsTaken(t, core.eng)
			core.ask(five)
			core.answers(crossed, nil, nil)
			core.answers(core.ask(five), nil, nil)
		},
		"two asks less than a pass apart": func(t *testing.T, core *orderAsker, _ string) {
			requestsTaken(t, core.eng)
			core.answers(core.ask(five), nil, nil)
			core.answers(core.ask(demandReconcileInterval-10*time.Second), nil, nil)
		},
		"Core never answers": func(t *testing.T, core *orderAsker, _ string) {
			requestsTaken(t, core.eng)
			for i := 0; i < 4; i++ {
				core.ask(five)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newWordRig(t)
			o, err := r.eng.orderMgr.CreateMoveOrder(&r.nodeID, 1, "SRC", "TEST-NODE", false, orders.NoDemand())
			testutil.MustNoErr(t, err, "the order")
			run(t, newOrderAsker(t, r.eng), o.UUID)
			if got := r.row(o.ID); orders.IsTerminal(got.Status) {
				t.Errorf("the order was ended (%s): %q", got.Status, r.history(o.ID))
			}
		})
	}
}

// TestOrderNotHeld_WhatIsEndedAndWhatIsLeft: a live order in any state is ended
// with the reason on its history, but a delivered one: its bin is down and a
// person's CONFIRM ends it. An order a person had asked to cancel ends as their
// cancel: held as theirs, and told to nobody.
func TestOrderNotHeld_WhatIsEndedAndWhatIsLeft(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		status      protocol.Status
		personAsked bool
		ended       bool
	}{
		{status: protocol.StatusSubmitted, ended: true},
		{status: protocol.StatusQueued, ended: true},
		{status: protocol.StatusStaged, ended: true},
		{status: protocol.StatusInTransit, ended: true},
		{status: protocol.StatusFaulted, ended: true},
		{status: protocol.StatusQueued, personAsked: true, ended: true},
		{status: protocol.StatusDelivered},
		{status: protocol.StatusConfirmed},
	} {
		t.Run(fmt.Sprintf("%s, a person asked %v", row.status, row.personAsked), func(t *testing.T) {
			t.Parallel()
			r := newWordRig(t)
			id := r.leg("nh-leg", row.status)
			if row.personAsked {
				r.askCancelByHand(id, domain.CancelByPerson, "env-1")
			}
			core := newOrderAsker(t, r.eng)
			core.answers(core.ask(0), nil, nil)
			core.answers(core.ask(orderAskEvery), nil, nil)

			got := r.row(id)
			if !row.ended {
				if got.Status != row.status || len(r.events) != 0 {
					t.Errorf("the row reads %s with events %q, want it left at %s", got.Status, r.events, row.status)
				}
				return
			}
			h := r.history(id)
			want := string(row.status) + "->cancelled: " + orders.CoreHoldsNoSuchOrderDetail
			if got.Status != protocol.StatusCancelled || got.CancelIntent != "" || len(h) == 0 || h[len(h)-1] != want {
				t.Errorf("the row reads %s, cancel %q, history %q, want it ended with %q", got.Status, got.CancelIntent, h, want)
			}
			held, told := domain.HoldNone, 1
			if row.personAsked {
				held, told = domain.HoldPerson, 0
			}
			rt, err := r.db.GetProcessNodeRuntime(r.nodeID)
			testutil.MustNoErr(t, err, "the runtime row")
			if rt.AutoReorder.Held != held || len(r.toasts) != told {
				t.Errorf("the position is held %q and the station told %q, want %q and %d", rt.AutoReorder.Held, r.toasts, held, told)
			}
		})
	}
}

// TestOrderNotHeld_ThePassAsksOnlyWithALiveOrderAndCoreHeard: the minute pass
// asks Core about the orders once every orderAskEvery, and not at all with no
// live order here, before Core is heard, or with Core gone quiet.
func TestOrderNotHeld_ThePassAsksOnlyWithALiveOrderAndCoreHeard(t *testing.T) {
	t.Parallel()
	r := newWordRig(t)
	core := newOrderAsker(t, r.eng)
	passes := func(why string, want int) {
		t.Helper()
		n := len(core.asks)
		r.eng.reconcileDemand()
		r.eng.reconcileDemand()
		if got := len(core.asks) - n; got != want {
			t.Errorf("%s: two passes asked %d times, want %d", why, got, want)
		}
	}
	id := r.leg("nh-live", protocol.StatusQueued)
	passes("Core not heard", 0)
	ackHeld(r.eng)
	passes("a live order, Core heard", 1)
	last, n := r.eng.coreSync.ask.at, len(core.asks)
	r.eng.coreSync.askAboutLiveOrders(last.Add(orderAskEvery - time.Nanosecond))
	if got := len(core.asks) - n; got != 0 {
		t.Errorf("just before orderAskEvery: the pass asked %d times, want 0", got)
	}
	r.eng.coreSync.askAboutLiveOrders(last.Add(orderAskEvery))
	if got := len(core.asks) - n; got != 1 {
		t.Errorf("at orderAskEvery: the pass has asked %d times, want 1", got)
	}
	core.after(orderAskEvery)
	passes("orderAskEvery later", 1)
	core.after(orderAskEvery)
	r.eng.feeds.now = func() time.Time { return time.Now().Add(corecopy.ActableAckWithin + time.Second) }
	passes("Core quiet", 0)
	ackHeld(r.eng)
	testutil.MustNoErr(t, r.db.UpdateOrderStatus(id, string(protocol.StatusConfirmed)), "end the order")
	passes("no live order", 0)
	if at := r.eng.coreSync.ask.at; clock.Now().Sub(at) < orderAskEvery {
		t.Errorf("fixture: an ask was not due (the last at %v)", at)
	}
}

// TestOrderAsk_NamesOnlyTheLiveOrders: the ask names the orders still live here
// and none that has ended, however lately. Core reads each one named on the
// goroutine that reads every station's messages, so a list of a week's confirmed
// orders held up each RELEASE asked behind it. An order confirmed here whose
// receipt Core has not read yet then comes back Unlisted, still delivered, and
// changes nothing.
func TestOrderAsk_NamesOnlyTheLiveOrders(t *testing.T) {
	t.Parallel()
	r := newWordRig(t)
	core := newOrderAsker(t, r.eng)
	ids := map[protocol.Status]int64{}
	var live []string
	for _, st := range protocol.AllStatuses() {
		uuid := "ask-" + string(st)
		ids[st] = r.leg(uuid, st)
		if !protocol.IsTerminal(st) {
			live = append(live, uuid)
		}
	}
	named := core.ask(0).uuids
	slices.Sort(named)
	slices.Sort(live)
	if !slices.Equal(named, live) {
		t.Errorf("the ask names %v, want the live orders %v", named, live)
	}

	confirmed := ids[protocol.StatusConfirmed]
	before, history := *r.row(confirmed), r.history(confirmed)
	r.eng.HandleUnlistedOrders([]protocol.OrderProjection{{OrderUUID: "ask-confirmed", OrderType: protocol.OrderTypeRetrieve,
		Status: string(protocol.StatusDelivered), Version: before.CoreVersion + 1, SourceNode: "SRC", DeliveryNode: "TEST-NODE"}})
	after := *r.row(confirmed)
	before.CoreVersion = after.CoreVersion // noted, as from any newer word
	if !reflect.DeepEqual(after, before) {
		t.Errorf("Core's delivered over the confirmed order changed its row: %+v, want %+v", after, before)
	}
	expectRows(t, "history", r.history(confirmed), history)
}

// lostTap is a two-robot line whose evac's RELEASE was sent and is old enough
// to be lost, a regular ask behind it and its answer in.
func lostTap(t *testing.T) (*relHarness, *orderAsker) {
	t.Helper()
	h := versionedPairAtItsWaits(t)
	requestsTaken(t, h.eng)
	core := newOrderAsker(t, h.eng)
	core.ask(0)
	testutil.MustNoErr(t, h.eng.ReleaseOrderWithLineside(h.leg("evac"), dispPull(20)), "the tap")
	releaseIsOld(t, h)
	ackHeld(h.eng)
	return h, core
}

// passAsks runs one minute pass and returns how many times it asked Core.
func (a *orderAsker) passAsks() int {
	n := len(a.asks)
	a.eng.reconcileDemand()
	return len(a.asks) - n
}

// TestLostRelease_ThePassAsksAtOnce: with a RELEASE out, the leg still staged
// and the release past an ask's whole life, the next minute pass asks Core, and
// every pass after it until the release is sent again; it does not wait out
// orderAskEvery. Nothing else is asked early.
func TestLostRelease_ThePassAsksAtOnce(t *testing.T) {
	t.Parallel()
	t.Run("a lost release is sent again on that answer", func(t *testing.T) {
		t.Parallel()
		h, core := lostTap(t)
		for pass := 1; pass <= 2; pass++ {
			if got := core.passAsks(); got != 1 {
				t.Fatalf("pass %d asked %d times with a release lost, want 1", pass, got)
			}
		}
		for _, leg := range []string{"evac", "supply"} {
			if ask := core.asks[len(core.asks)-1]; !slices.Contains(ask.uuids, h.order(leg).UUID) {
				t.Errorf("the ask names %v, want every live order, the %s too", ask.uuids, leg)
			}
		}
		h.mark()
		reconciled(h, protocol.StatusStaged, 2)
		expectRows(t, "sent again", h.releasedSinceMark(), []string{"evac"})
		if got := core.passAsks(); got != 0 {
			t.Errorf("with the copy on its way the pass asked %d times, want 0", got)
		}
	})
	for name, since := range map[string]func(t *testing.T, h *relHarness){
		"the release is still on its way": func(t *testing.T, h *relHarness) {
			_, err := h.db.DB.Exec(`UPDATE orders SET release_intent = json_set(release_intent, '$.sent_at', ?) WHERE id = ?`,
				clock.Now().UTC().Format(time.RFC3339Nano), h.leg("evac"))
			testutil.MustNoErr(t, err, "a fresh release")
		},
		"no release was sent": func(t *testing.T, h *relHarness) {
			testutil.MustNoErr(t, h.db.SetOrderReleaseIntent(h.leg("evac"), ""), "no release")
		},
		"the robot moves": func(_ *testing.T, h *relHarness) {
			coreWord(h.handler, h.order("evac").UUID, protocol.StatusInTransit, 3)
		},
		"Core holds it while the fleet settles it": func(t *testing.T, h *relHarness) {
			o := h.order("evac")
			in, err := release.DecodeIntent(o.ReleaseIntent)
			testutil.MustNoErr(t, err, "decode the intent")
			h.handler.HandleOrderStaged(&protocol.Envelope{CorID: in.Env}, &protocol.OrderStaged{OrderUUID: o.UUID,
				Detail: "held", WaitKind: protocol.WaitKindSettle})
			if o := h.order("evac"); !o.ReleaseUnsettled {
				t.Fatalf("fixture: the evac's intent is %s, want it held by Core", o.ReleaseIntent)
			}
		},
		"Core sends the robot home": func(t *testing.T, h *relHarness) {
			testutil.MustNoErr(t, h.db.MarkOrderSentHome(h.order("evac").UUID), "Core sends it home")
		},
		"the station has asked to cancel it": func(t *testing.T, h *relHarness) {
			testutil.MustNoErr(t, h.eng.orderMgr.CancelOrderWithReason(h.leg("evac"), "cancelled by operator"), "CANCEL")
		},
		"Core has gone quiet": func(_ *testing.T, h *relHarness) {
			h.eng.feeds.now = func() time.Time { return time.Now().Add(corecopy.ActableAckWithin + time.Second) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, core := lostTap(t)
			since(t, h)
			if got := core.passAsks(); got != 0 {
				t.Errorf("the pass asked %d times, want 0 until orderAskEvery", got)
			}
		})
	}
}

// TestLostRelease_AnEarlyAskEndsNoOrder: Core holds no order the lost release
// was for, and says so to an ask a minute. The order is ended when it would be
// with no early ask: on the second regular answer, orderAskEvery after the
// first, which the early ones neither bring forward nor put off.
func TestLostRelease_AnEarlyAskEndsNoOrder(t *testing.T) {
	t.Parallel()
	h, core := lostTap(t)
	core.answers(core.asks[0], nil, nil)
	const passes = int(orderAskEvery / (60 * time.Second))
	for pass := 1; pass <= passes; pass++ {
		if s := h.order("evac").Status; protocol.IsTerminal(s) {
			t.Fatalf("the evac reads %s %d min after the first answer, want it live until %v", s, pass-1, orderAskEvery)
		}
		core.after(60 * time.Second)
		if got := core.passAsks(); got != 1 {
			t.Fatalf("pass %d asked %d times, want 1", pass, got)
		}
		core.answers(core.asks[len(core.asks)-1], nil, nil)
	}
	if s := h.order("evac").Status; s != protocol.StatusCancelled {
		t.Errorf("the evac reads %s %v after the first answer, want cancelled", s, orderAskEvery)
	}
}
