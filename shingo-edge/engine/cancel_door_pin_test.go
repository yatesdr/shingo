package engine

// cancel_door_pin_test.go: one pin per door that cancels an order, each on rows
// whose status is Core's versioned word: the rows a cancel that asks Core can
// reach (a row with no versioned word keeps the cancel it has). Each pin
// records four things: the tile's orders in the station JSON after the tap;
// the order.cancel the Edge queued, as the JSON object it sends; Core's end,
// played through the wire handler as Core tells a station's cancel
// (order.update cancelled at the next version, then order.cancelled with the
// status Core held); and what the door's own work did while Core had not
// answered. A cancel ends a row when Core's word arrives, not at the tap.

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/messaging"
	"shingoedge/orders"
	"shingoedge/store"
	storeorders "shingoedge/store/orders"
)

// doorPin is an engine whose order manager announces on the engine's bus and
// whose handlers are wired, as engine.New's are, so a door's cancel runs the
// completion chain, and Core's word reaches it through the wire handler.
type doorPin struct {
	t   *testing.T
	eng *Engine
	db  *store.DB
	h   *messaging.EdgeHandler
	// toasts is every Core-cancel toast (OrderCancelledByCoreEvent), by order.
	toasts []string
}

func newDoorPin(t *testing.T, db *store.DB, eng *Engine) *doorPin {
	t.Helper()
	eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
	eng.wireEventHandlers()
	return adoptDoorPin(t, db, eng)
}

// adoptDoorPin is newDoorPin for a fixture that already wired the engine's
// handlers and then gave it the announcing order manager (withCascade): the
// manager's staged, delivered and departed hooks are set as wireEventHandlers
// sets them (not PlanRowOf or KeeperOf).
func adoptDoorPin(t *testing.T, db *store.DB, eng *Engine) *doorPin {
	t.Helper()
	eng.orderMgr.OnStagedMessage = eng.onStagedMessage
	eng.orderMgr.OnDeliveredMessage = eng.onDeliveredMessage
	eng.orderMgr.OnDeparted = eng.onCoreDeparted
	p := &doorPin{t: t, eng: eng, db: db, h: newEdgeHandlerFor(eng)}
	eng.Events.Subscribe(func(evt Event) {
		if c, ok := evt.Payload.(OrderCancelledByCoreEvent); ok {
			p.toasts = append(p.toasts, fmt.Sprintf("%d: %s", c.OrderID, c.Reason))
		}
	})
	return p
}

// version puts each order under Core's versioned word at its status, as
// Core's first tell does: the same status, at version 1.
func (p *doorPin) version(ids ...int64) {
	p.t.Helper()
	for _, id := range ids {
		o := p.row(id)
		p.h.HandleOrderUpdate(wire, &protocol.OrderUpdate{OrderUUID: o.UUID, Status: string(o.Status), Version: 1})
		if v := p.row(id).CoreVersion; v != 1 {
			p.t.Fatalf("fixture: order %d reads version %d after Core's word, want 1", id, v)
		}
	}
}

func (p *doorPin) row(id int64) *storeorders.Order {
	p.t.Helper()
	o, err := p.db.GetOrder(id)
	testutil.MustNoErr(p.t, err, "read order")
	return o
}

// drain marks everything the Edge has queued as sent.
func (p *doorPin) drain() {
	p.t.Helper()
	msgs, err := p.db.ListPendingOutbox(1000)
	testutil.MustNoErr(p.t, err, "read the outbox")
	for _, m := range msgs {
		testutil.MustNoErr(p.t, p.db.AckOutbox(m.ID), "ack an outbox row")
	}
}

// sent is every order.cancel queued since the last drain, oldest first, each
// as the JSON object of its payload: a key a build adds shows.
func (p *doorPin) sent() []map[string]any {
	p.t.Helper()
	msgs, err := p.db.ListUnsentOutboxByType([]string{protocol.TypeOrderCancel})
	testutil.MustNoErr(p.t, err, "read the outbox")
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].ID < msgs[j].ID })
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		var env protocol.Envelope
		testutil.MustNoErr(p.t, json.Unmarshal(m.Payload, &env), "decode an envelope")
		var body map[string]any
		testutil.MustNoErr(p.t, json.Unmarshal(env.Payload, &body), "decode an order.cancel")
		out = append(out, body)
	}
	return out
}

// cancelOf is one order.cancel as the Edge sent it before a cancel asked: no
// actor for a person's door, protocol.CancelActorEdge for the Edge's own rule.
func cancelOf(uuid, reason, actor string) map[string]any {
	m := map[string]any{"order_uuid": uuid, "reason": reason}
	if actor != "" {
		m["actor"] = actor
	}
	return m
}

// askOf is one order.cancel that asks Core (protocol.OrderCancel.Intent): the
// station has not ended its row and waits for Core's word.
func askOf(uuid, reason, actor string) map[string]any {
	m := cancelOf(uuid, reason, actor)
	m["intent"] = true
	return m
}

// expectSent fails unless the Edge queued exactly want.
func (p *doorPin) expectSent(step string, want ...map[string]any) {
	p.t.Helper()
	got := p.sent()
	if len(got) != len(want) {
		p.t.Errorf("%s: the Edge queued %v, want %v", step, got, want)
		return
	}
	for i := range want {
		if fmt.Sprint(got[i]) != fmt.Sprint(want[i]) {
			p.t.Errorf("%s: order.cancel %d is %v, want %v", step, i, got[i], want[i])
		}
	}
}

// tile is the tile's orders in the station JSON, "id status" plus each key
// the board reads beyond the row's identity that a cancel could set (none
// today): the board's own query (ListActiveByNodeKeys) marshalled as a tile
// marshals its orders (StationNodeView.MarshalJSON).
func (p *doorPin) tile(nodeID int64, coreNode string) []string {
	p.t.Helper()
	byNode, err := storeorders.ListActiveByNodeKeys(p.db.DB, []storeorders.NodeKey{{ProcessNodeID: nodeID, CoreNodeName: coreNode}})
	testutil.MustNoErr(p.t, err, "the board's orders")
	raw, err := json.Marshal(domain.StationNodeView{Orders: byNode[nodeID]})
	testutil.MustNoErr(p.t, err, "marshal the tile")
	var view struct {
		Orders []map[string]any `json:"orders"`
	}
	testutil.MustNoErr(p.t, json.Unmarshal(raw, &view), "decode the tile")
	var out []string
	for _, o := range view.Orders {
		line := fmt.Sprintf("%v %v", o["id"], o["status"])
		for _, k := range []string{"cancel_sent", "cancel_refused"} {
			if v, ok := o[k]; ok {
				line += fmt.Sprintf(" %s=%v", k, v)
			}
		}
		out = append(out, line)
	}
	sort.Strings(out)
	return out
}

// coreCancels plays Core's end of a station's cancel of order id: its
// order.update cancelled at the next version, with the reason as its detail,
// then its order.cancelled naming the status Core held.
func (p *doorPin) coreCancels(id int64, reason string, previous protocol.Status) {
	p.t.Helper()
	o := p.row(id)
	p.h.HandleOrderUpdate(wire, &protocol.OrderUpdate{OrderUUID: o.UUID, Status: string(protocol.StatusCancelled),
		Detail: reason, Version: o.CoreVersion + 1})
	p.h.HandleOrderCancelled(wire, &protocol.OrderCancelled{OrderUUID: o.UUID, Reason: reason,
		PreviousStatus: string(previous)})
}

// history is the order's history rows, "old->new: detail", in write order.
func (p *doorPin) history(id int64) []string {
	p.t.Helper()
	hs, err := p.db.ListOrderHistory(id)
	testutil.MustNoErr(p.t, err, "read the history")
	sort.Slice(hs, func(i, j int) bool { return hs[i].ID < hs[j].ID })
	out := make([]string, 0, len(hs))
	for _, h := range hs {
		out = append(out, string(h.OldStatus)+"->"+string(h.NewStatus)+": "+h.Detail)
	}
	return out
}

// historySince is the order's history rows after the first n.
func (p *doorPin) historySince(id int64, n int) []string {
	p.t.Helper()
	h := p.history(id)
	if n > len(h) {
		return nil
	}
	return h[n:]
}

func expectLines(t *testing.T, step string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: %q, want %q", step, got, want)
	}
}

// TestCancelDoorPin_OrdersPage: the Orders page's Cancel (www apiCancelOrder:
// Manager.CancelOrderByPerson) of an order with a robot on it. Its own work is
// the keeper's: a person's hold on the position's auto-reorder, so nothing
// asks there again until a person restarts it. The cancel asks Core: after
// the tap the row keeps Core's status and reads cancel sent, and nothing else
// has moved (no row, no hold, the position's order slot still the order's).
// Core's word ends it: its row, the completion's slot clear, and the person's
// hold written then, by who tapped; no "Core cancelled" toast.
func TestCancelDoorPin_OrdersPage(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	p := newDoorPin(t, db, eng)
	_, nodeID := seedProcessNode(t, db)
	_, err := db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "the position's runtime row")
	id, err := db.CreateOrder("door-page", orders.TypeRetrieve, &nodeID, false, 1, "TEST-NODE", "", "SRC",
		protocol.Height{}, false, "PART-M", "", "")
	testutil.MustNoErr(t, err, "create the order")
	testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(protocol.StatusInTransit)), "a robot carries it")
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, &id, nil), "the position's order slot")
	p.version(id)
	p.drain()
	o := p.row(id)
	before := len(p.history(id))
	why := fmt.Sprintf("cancelled order %d", id)

	testutil.MustNoErr(t, eng.orderMgr.CancelOrderByPerson(id, "Pat"), "the person's cancel")

	expectLines(t, "the tile after the tap", p.tile(nodeID, "TEST-NODE"), fmt.Sprintf("%d in_transit cancel_sent=true", id))
	p.expectSent("the tap", askOf(o.UUID, "cancelled by operator", ""))
	expectLines(t, "the rows at the tap", p.historySince(id, before))
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read the runtime row")
	if rt.ActiveOrderID == nil || *rt.ActiveOrderID != id || rt.AutoReorder.Held != "" {
		t.Errorf("after the tap the position holds order %v, %+v; want the order still, and no hold yet",
			rt.ActiveOrderID, rt.AutoReorder)
	}

	p.coreCancels(id, "cancelled by operator", protocol.StatusInTransit)
	if s := p.row(id).Status; s != orders.StatusCancelled {
		t.Errorf("after Core's word the order reads %s, want cancelled", s)
	}
	expectLines(t, "the rows at the end", p.historySince(id, before), "in_transit->cancelled: cancelled by operator")
	expectLines(t, "the toasts", p.toasts)
	rt, err = db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read the runtime row")
	if k := rt.AutoReorder; rt.ActiveOrderID != nil || k.Held != domain.HoldPerson || k.By != "Pat" || k.Why != why {
		t.Errorf("at the end the position holds order %v, %+v; want no order, a person's hold by Pat (%q)",
			rt.ActiveOrderID, k, why)
	}
}

// TestCancelDoorPin_IdleRule: the idle rule sends back a swap pair parked at a
// line silent for its hour (idle_cancel.go): idle at the position first, then
// each leg's cancel with the rule's reason and the Edge's actor, asking Core.
// After the pass the legs keep Core's status (staged) and read cancel sent,
// and the next pass sends nothing (parkedLeg skips a leg whose cancel is
// sent). Core's word ends each leg; no toast. The legs are made a second
// apart, as two made under load can be: the pass reads a line's live orders
// newest first (ListActiveStrictByProcess), and cancels a pair in order id
// order (parkedGroupOf), so the two cancels come in one order whichever way
// the legs' creation straddles a second.
func TestCancelDoorPin_IdleRule(t *testing.T) {
	t.Parallel()
	l := newIdleLine(t, 61*time.Minute)
	p := newDoorPin(t, l.db, l.eng)
	clk := clock.NewManual(time.Now())
	l.eng.reconcileClock = clk
	ids := l.addLegs(t, parked, parked)
	_, err := l.db.DB.Exec(`UPDATE orders SET created_at = datetime(created_at, '+1 second') WHERE id = ?`, ids[1])
	testutil.MustNoErr(t, err, "the second leg made a second later")
	p.version(ids...)
	p.drain()
	var want, tile []string
	var sent []map[string]any
	for _, id := range ids {
		sent = append(sent, askOf(p.row(id).UUID, protocol.CancelReasonLineIdle, protocol.CancelActorEdge))
		tile = append(tile, fmt.Sprintf("%d staged cancel_sent=true", id))
	}
	sort.Strings(tile)

	l.eng.reconcileDemand()

	expectLines(t, "the tile after the pass", p.tile(l.nodeID, "ALN_IDLE"), tile...)
	p.expectSent("the pass", sent...)
	for _, id := range ids {
		expectLines(t, fmt.Sprintf("leg %d's rows at the pass", id), p.history(id), want...)
	}
	if got := l.hold(t); got != domain.HoldIdle {
		t.Errorf("the position holds %q after the pass, want idle", got)
	}
	rt, err := l.db.GetProcessNodeRuntime(l.nodeID)
	testutil.MustNoErr(t, err, "the runtime row")
	offAt := rt.AutoReorder.At
	p.drain()
	clk.Advance(2 * time.Minute)
	l.eng.reconcileDemand()
	p.expectSent("the next pass")
	rt, err = l.db.GetProcessNodeRuntime(l.nodeID)
	testutil.MustNoErr(t, err, "the runtime row")
	if !rt.AutoReorder.At.Equal(offAt) {
		t.Errorf("the next pass wrote the hold again at %v (first %v): it read the legs whose cancel is sent as parked",
			rt.AutoReorder.At, offAt)
	}

	for _, id := range ids {
		p.coreCancels(id, protocol.CancelReasonLineIdle, protocol.StatusStaged)
		expectLines(t, fmt.Sprintf("leg %d's rows at the end", id), p.history(id),
			"staged->cancelled: "+protocol.CancelReasonLineIdle)
	}
	expectLines(t, "the toasts", p.toasts)
	if got := l.hold(t); got != domain.HoldIdle {
		t.Errorf("the position holds %q at the end, want idle", got)
	}
	if got := countOrders(t, l.db); got != 2 {
		t.Errorf("orders at the end = %d, want the two legs: nothing asked again at a held position", got)
	}
}

// TestCancelDoorPin_CancelSendBack: CANCEL on a press whose SEND BACK has not
// moved (CancelSendBack): both of SEND BACK's orders cancelled with its
// reason, asking Core, and the count of them is what the tap answers. After
// the tap both keep Core's status and read cancel sent on the outside's tile;
// a second CANCEL counts them again and sends nothing. Core's word ends each.
func TestCancelDoorPin_CancelSendBack(t *testing.T) {
	t.Parallel()
	c := seedSendBackPress(t, testEngineDB(t))
	p := newDoorPin(t, c.db, c.eng)
	res, err := c.eng.SendBack(c.press)
	testutil.MustNoErr(t, err, "SEND BACK")
	ids := []int64{res.Move.ID, res.Pull.ID}
	p.version(ids...)
	p.drain()
	press, err := c.db.GetProcessNode(c.press)
	testutil.MustNoErr(t, err, "the press")
	reason := "SEND BACK cancelled at " + press.Name
	var want []map[string]any
	var tile []string
	statusAt := map[int64]protocol.Status{}
	for _, id := range ids {
		want = append(want, askOf(p.row(id).UUID, reason, ""))
		statusAt[id] = p.row(id).Status
		tile = append(tile, fmt.Sprintf("%d %s cancel_sent=true", id, statusAt[id]))
	}
	sort.Strings(tile)

	n, err := c.eng.CancelSendBack(c.press)
	testutil.MustNoErr(t, err, "CANCEL")

	if n != 2 {
		t.Errorf("CANCEL answered %d, want both of SEND BACK's orders", n)
	}
	outside, err := c.db.GetProcessNode(c.outside)
	testutil.MustNoErr(t, err, "the outside")
	expectLines(t, "the outside's tile after the tap", p.tile(c.outside, outside.CoreNodeName), tile...)
	p.expectSent("the tap", want...)
	p.drain()
	n, err = c.eng.CancelSendBack(c.press)
	testutil.MustNoErr(t, err, "CANCEL again")
	if n != 2 {
		t.Errorf("a second CANCEL answered %d, want the two cancels still out", n)
	}
	p.expectSent("the second tap")
	for _, id := range ids {
		if s := p.row(id).Status; s != statusAt[id] {
			t.Errorf("order %d reads %s after the tap, want %s: Core's status until its word", id, s, statusAt[id])
		}
		p.coreCancels(id, reason, statusAt[id])
		if s := p.row(id).Status; s != orders.StatusCancelled {
			t.Errorf("order %d reads %s at the end, want cancelled", id, s)
		}
	}
	expectLines(t, "the toasts", p.toasts)
}

// TestCancelDoorPin_StartAsksNoCancel: a changeover START cancels no order
// itself. The order not yet with the fleet at a node the changeover acts on
// keeps its status with no cancel asked and none queued; START asks Core's act
// naming the node, and goes on to its legs; Core's word, coded not_needed,
// ends the order, clears the slot it held and toasts as Core's cancel. It inverts
// TestCancelDoorPin_StartCancels (START asked the cancel itself).
func TestCancelDoorPin_StartAsksNoCancel(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)
	core := coreFor(t, eng)
	core.orders = pickNothing
	p := newDoorPin(t, db, eng)
	id := seedOrderAt(t, db, nodeID, "CO-NODE", "door-start", "PART-OLD", orders.StatusQueued)
	p.version(id)
	p.drain()

	co, err := eng.StartProcessChangeover(processID, toStyleID, "test", "")
	testutil.MustNoErr(t, err, "START")

	if after := p.row(id); after.Status != orders.StatusQueued || after.CancelSent || after.CancelIntent != "" {
		t.Errorf("the queued order reads %s sent=%v intent=%q after START, want queued with no cancel",
			after.Status, after.CancelSent, after.CancelIntent)
	}
	p.expectSent("START")
	if asks := core.taken(); len(asks) != 1 || asks[0].kind != protocol.AskChangeoverAct ||
		!slices.Contains(asks[0].ask.Nodes, "CO-NODE") {
		t.Errorf("Core was asked %+v, want the act naming CO-NODE", asks)
	}
	tasks, err := db.ListChangeoverNodeTasks(co.ID)
	testutil.MustNoErr(t, err, "the tasks")
	if len(tasks) != 1 {
		t.Errorf("START made %d tasks, want its one", len(tasks))
	}

	o := p.row(id)
	const why = "changeover of process CO-PROC: no robot has it yet"
	p.h.HandleOrderUpdate(wire, &protocol.OrderUpdate{OrderUUID: o.UUID, Status: string(protocol.StatusCancelled),
		Detail: why, Version: o.CoreVersion + 1})
	p.h.HandleOrderCancelled(wire, &protocol.OrderCancelled{OrderUUID: o.UUID, Reason: why,
		PreviousStatus: string(orders.StatusQueued), Code: protocol.TermNotNeeded})
	if s := p.row(id).Status; s != orders.StatusCancelled {
		t.Errorf("the order reads %s at the end, want cancelled", s)
	}
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read the runtime row")
	if rt.ActiveOrderID != nil && *rt.ActiveOrderID == id {
		t.Errorf("the position's slot still names the cancelled order %d", id)
	}
	// Core's word is Core's cancel to the station, toasted as one.
	expectLines(t, "the toasts", p.toasts, fmt.Sprintf("%d: %s", id, why))
}

// coreActs plays Core's end of an order its changeover act ended: its
// order.update cancelled at the next version, with why as its detail, then its
// order.cancelled coded not_needed (the act's cause).
func (p *doorPin) coreActs(id int64, why string, previous protocol.Status) {
	p.t.Helper()
	o := p.row(id)
	p.h.HandleOrderUpdate(wire, &protocol.OrderUpdate{OrderUUID: o.UUID, Status: string(protocol.StatusCancelled),
		Detail: why, Version: o.CoreVersion + 1})
	p.h.HandleOrderCancelled(wire, &protocol.OrderCancelled{OrderUUID: o.UUID, Reason: why,
		PreviousStatus: string(previous), Code: protocol.TermNotNeeded})
}

// TestCancelDoorPin_ChangeoverCancel: a changeover's CANCEL with its swap's
// two legs live asks no cancel itself (CancelChangeover): it asks Core's act
// naming the position, for its own origin's orders alone, and the legs keep
// Core's status with no cancel asked or queued, the changeover cancelling.
// Core's word, coded not_needed, ends each leg and is toasted as Core's
// cancel, once for the swap; the last end finishes the cancel's own work: the
// task cancelled, the position's slots cleared, the row cancelled, the style
// back, no changeover open. It inverts the CANCEL that asked each leg's
// cancel itself.
func TestCancelDoorPin_ChangeoverCancel(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	core := coreFor(t, eng)
	core.orders = pickNothing
	p := newDoorPin(t, db, eng)
	processID, nodeID, fromStyleID, toStyleID := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeTwoRobot)
	co, task := startChangeover(t, eng, db, processID, toStyleID)
	supplyID, evacID := *task.NextMaterialOrderID, *task.OldMaterialReleaseOrderID
	testutil.MustNoErr(t, db.UpdateOrderStatus(supplyID, string(protocol.StatusInTransit)), "the supply drives")
	testutil.MustNoErr(t, db.UpdateOrderStatus(evacID, string(protocol.StatusStaged)), "the evac waits")
	p.version(supplyID, evacID)
	p.drain()
	asked := len(core.taken())
	statusAt := map[int64]protocol.Status{supplyID: protocol.StatusInTransit, evacID: protocol.StatusStaged}

	if err := eng.CancelProcessChangeover(processID); !errors.Is(err, ErrCancelAwaitsCore) {
		t.Fatalf("CANCEL with its legs live = %v, want ErrCancelAwaitsCore", err)
	}

	for id, s := range statusAt {
		if o := p.row(id); o.Status != s || o.CancelSent || o.CancelIntent != "" {
			t.Errorf("leg %d reads %s sent=%v intent=%q after the tap, want %s with no cancel",
				id, o.Status, o.CancelSent, o.CancelIntent, s)
		}
	}
	p.expectSent("CANCEL")
	if asks := core.taken()[asked:]; len(asks) == 0 || asks[0].kind != protocol.AskChangeoverAct ||
		asks[0].ask.Changeover != co.ID || asks[0].ask.Origin == "" || !asks[0].ask.OnlyOrigin ||
		!slices.Contains(asks[0].ask.Nodes, "P3-NODE") {
		t.Errorf("CANCEL asked Core %+v, want the act for changeover %d naming P3-NODE, for its own origin's "+
			"orders alone", asks, co.ID)
	}
	if now, err := db.GetProcessChangeoverByID(co.ID); err != nil || now.State != domain.ChangeoverCancelling {
		t.Errorf("with its legs live the changeover reads %+v (%v), want cancelling", now, err)
	}

	const why = "changeover of process P3-PROC: its robot is moving with a bin"
	p.coreActs(supplyID, why, protocol.StatusInTransit)
	p.coreActs(evacID, why, protocol.StatusStaged)
	for _, id := range []int64{supplyID, evacID} {
		if s := p.row(id).Status; s != orders.StatusCancelled {
			t.Errorf("leg %d reads %s at the end, want cancelled", id, s)
		}
	}
	expectLines(t, "the toasts", p.toasts, fmt.Sprintf("%d: %s", supplyID, why))

	tasks, err := db.ListChangeoverNodeTasks(co.ID)
	testutil.MustNoErr(t, err, "the tasks")
	for _, tk := range tasks {
		if tk.State != domain.NodeTaskCancelled {
			t.Errorf("task %d reads %s after CANCEL, want cancelled", tk.ID, tk.State)
		}
	}
	old, err := db.GetProcessChangeoverByID(co.ID)
	testutil.MustNoErr(t, err, "the cancelled changeover")
	if old.State != domain.ChangeoverCancelled {
		t.Errorf("the changeover reads %s, want cancelled", old.State)
	}
	proc, err := db.GetProcess(processID)
	testutil.MustNoErr(t, err, "the process")
	if proc.ActiveStyleID == nil || *proc.ActiveStyleID != fromStyleID {
		t.Errorf("the process runs style %v, want the outgoing style %d back", proc.ActiveStyleID, fromStyleID)
	}
	if next, err := db.GetActiveProcessChangeover(processID); err == nil && next != nil {
		t.Errorf("after CANCEL a changeover is open: %+v", next)
	}
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read the runtime row")
	for _, slot := range []*int64{rt.ActiveOrderID, rt.StagedOrderID} {
		if slot != nil && (*slot == supplyID || *slot == evacID) {
			t.Errorf("the position's slot still names leg %d", *slot)
		}
	}
}

// TestCancelDoorPin_KeepStagedSpotAsksNoCancel: a keep-staged line's
// changeover CANCEL asks no cancel of the spot's orders: Core's act, naming
// the spot, ends the return START made that no robot has taken, so the
// staying style keeps its empty, and nothing is live there after Core's word.
// A return already flying is left to land and the cancel orders nothing
// (letGoDecided drops what it turned away): the return is the changeover's
// own, so the cancel waits for it, the keeper ordering nothing at the changing
// spot meanwhile; its landing finishes the cancel and is the keeper's next
// decision point, which orders the staying part, and its sweep no second.
func TestCancelDoorPin_KeepStagedSpotAsksNoCancel(t *testing.T) {
	t.Parallel()
	const why = "changeover of process KSCO-PROC: no robot has it yet"
	t.Run("the return not flown is Core's to end", func(t *testing.T) {
		t.Parallel()
		fx := seedLanding(t, protocol.ClaimRoleProduce,
			map[string]protocol.NodeBinInfo{"L1": {Occupied: true}, "SPOT": {Occupied: true, BinTypeCode: "TYPE-A"}})
		fx.eng.SetPayloadBinTypes(ksCatalog(map[string]string{"PART-OLD": "TYPE-A", "PART-NEW": "TYPE-B"}))
		coreFor(t, fx.eng).orders = pickNothing
		p := adoptDoorPin(t, fx.db, fx.eng)
		startKSChangeover(t, fx)
		_, returns := liveSpot(t, fx, "SPOT")
		if len(returns) != 1 {
			t.Fatalf("fixture: the start made %d returns of the outgoing empty, want 1", len(returns))
		}
		ret := returns[0]
		live, err := fx.db.ListActiveOrders()
		testutil.MustNoErr(t, err, "the live orders")
		var ids []int64
		for _, o := range live {
			ids = append(ids, o.ID)
		}
		p.version(ids...)
		p.drain()
		asked := len(coreFor(t, fx.eng).taken())

		if err := fx.eng.CancelProcessChangeover(fx.processID); !errors.Is(err, ErrCancelAwaitsCore) {
			t.Fatalf("CANCEL with its legs and the return live = %v, want ErrCancelAwaitsCore", err)
		}

		if r := p.row(ret.ID); r.Status != ret.Status || r.CancelSent || r.CancelIntent != "" {
			t.Errorf("the spot's return reads %s sent=%v intent=%q after the tap, want %s with no cancel",
				r.Status, r.CancelSent, r.CancelIntent, ret.Status)
		}
		p.expectSent("CANCEL")
		if asks := coreFor(t, fx.eng).taken()[asked:]; len(asks) != 1 || !slices.Contains(asks[0].ask.Nodes, "SPOT") {
			t.Errorf("CANCEL asked Core %+v, want its act naming SPOT", asks)
		}
		if refills, returns := liveSpot(t, fx, "SPOT"); len(refills) != 0 || len(returns) != 1 || returns[0].ID != ret.ID {
			t.Errorf("after the CANCEL the spot has %d refills and %d returns live, want only the return Core's act ends",
				len(refills), len(returns))
		}
		// Core's word, here after its answer (pickNothing): the return's end
		// first, so no leg's end reads it live; real Core sends every end
		// before its answer, which the keeper waits for (actOutAt).
		p.coreActs(ret.ID, why, protocol.StatusQueued)
		for _, id := range ids {
			if id != ret.ID {
				p.coreActs(id, why, protocol.StatusQueued)
			}
		}
		if refills, returns := liveSpot(t, fx, "SPOT"); len(refills) != 0 || len(returns) != 0 {
			t.Errorf("after Core's word the spot has %d refills and %d returns live, want none", len(refills), len(returns))
		}
		if open, err := fx.db.GetActiveProcessChangeover(fx.processID); err == nil {
			t.Errorf("after Core's word changeover %d reads %s, want cancelled", open.ID, open.State)
		}
		if !slices.Contains(p.toasts, fmt.Sprintf("%d: %s", ret.ID, why)) {
			t.Errorf("the toasts %q do not carry Core's word on the return %d", p.toasts, ret.ID)
		}
	})
	t.Run("the return flying is waited for, and the keeper refills once it lands", func(t *testing.T) {
		t.Parallel()
		rows := map[string]protocol.NodeBinInfo{
			"L1": {Occupied: true, PayloadCode: "PART-OLD"}, "SPOT": {Occupied: true, PayloadCode: "PART-OLD"}}
		fx := seedLanding(t, protocol.ClaimRoleConsume, rows)
		coreFor(t, fx.eng).orders = pickNothing
		p := adoptDoorPin(t, fx.db, fx.eng)
		startKSChangeover(t, fx)
		_, returns := liveSpot(t, fx, "SPOT")
		if len(returns) != 1 {
			t.Fatalf("fixture: the start made %d returns, want 1", len(returns))
		}
		testutil.MustNoErr(t, fx.db.UpdateOrderStatus(returns[0].ID, string(protocol.StatusInTransit)), "the return flies")
		live, err := fx.db.ListActiveOrders()
		testutil.MustNoErr(t, err, "the live orders")
		var legs []int64
		for _, o := range live {
			if o.ID != returns[0].ID {
				legs = append(legs, o.ID)
			}
		}
		p.version(append([]int64{returns[0].ID}, legs...)...)
		p.drain()

		if err := fx.eng.CancelProcessChangeover(fx.processID); !errors.Is(err, ErrCancelAwaitsCore) {
			t.Fatalf("CANCEL with its return flying = %v, want ErrCancelAwaitsCore", err)
		}
		runTurnedAway(fx.eng)
		if refills, returns := liveSpot(t, fx, "SPOT"); len(returns) != 1 || len(refills) != 0 {
			t.Errorf("after the CANCEL: %d returns and %d refills live, want the one flying and no refill: "+
				"the cancel orders nothing", len(returns), len(refills))
		}
		for _, id := range legs {
			p.coreActs(id, why, protocol.StatusQueued)
		}
		if refills, returns := liveSpot(t, fx, "SPOT"); len(returns) != 1 || len(refills) != 0 {
			t.Errorf("after Core's word, the return still flying: %d returns and %d refills live, want the one "+
				"flying and no refill", len(returns), len(refills))
		}
		rows["SPOT"] = protocol.NodeBinInfo{}
		fx.holdRows(t, rows)
		ret := p.row(returns[0].ID)
		p.h.HandleOrderUpdate(wire, &protocol.OrderUpdate{OrderUUID: ret.UUID, Status: string(protocol.StatusConfirmed),
			Version: ret.CoreVersion + 1})
		refills, returns := liveSpot(t, fx, "SPOT")
		if len(returns) != 0 || len(refills) != 1 || refills[0].PayloadCode != "PART-OLD" {
			t.Errorf("after the return landed: %d returns and refills %+v live, want none and the keeper's refill "+
				"of PART-OLD", len(returns), refills)
		}
		fx.eng.sweepCellLevels()
		if refills, _ = liveSpot(t, fx, "SPOT"); len(refills) != 1 {
			t.Errorf("after the keeper's sweep %d refills, want the one still", len(refills))
		}
	})
}
