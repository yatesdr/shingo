package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/corecopy"
	"shingoedge/domain"
	"shingoedge/messaging"
	"shingoedge/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
	"shingoedge/store/stations"
)

// answerSeatRepairs is Core answering every seat repair ask on eng's outbox,
// as Core's BinService.Reseat answers one with what the seat saw: carrier
// names the cart at a node (nil: none), and notYours whether the landing's rule
// addresses it to another station. A cart for the asker goes first, as a
// landing with no order echoing what the seat saw (BinLanded.Repair), carrying
// carrier's stamp, that of the placement that put the cart there (0: none;
// stampedCartAt), unless the seat held it closed; then the answer, carrying the
// same stamp. A carrier with no bin (stampedNoneAt) is no cart, its stamp that
// of the placement that left the node empty. Each ask answered is taken off
// the outbox. It returns the requests, in order.
func answerSeatRepairs(t *testing.T, eng *Engine, carrier func(node string) *protocol.BinLanded, notYours bool) []protocol.SeatRepairRequest {
	t.Helper()
	msgs, err := eng.db.ListPendingOutbox(100)
	testutil.MustNoErr(t, err, "list outbox")
	var asked []protocol.SeatRepairRequest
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
		if ask.Kind != protocol.AskSeatRepair {
			continue
		}
		var req protocol.SeatRepairRequest
		testutil.MustNoErr(t, json.Unmarshal(ask.Body, &req), "decode seat repair")
		answer := protocol.SeatRepairAnswer{Node: req.Node, Saw: req.Saw}
		if l := carrier(req.Node); l != nil {
			answer.BinID, answer.NotYours = l.BinID, notYours
			if !notYours {
				answer.PlacedSeq = l.PlacedSeq
			}
			if !notYours && l.BinID != 0 && !(req.Saw.BinID == 0 && req.Saw.ClosedBinID == l.BinID) {
				repair, saw := *l, req.Saw
				repair.OrderUUID, repair.Repair = "", &saw
				eng.HandleBinLanded(repair)
			}
		}
		body, err := json.Marshal(answer)
		testutil.MustNoErr(t, err, "encode answer")
		eng.HandleEdgeAnswer(answerTo(&env), &protocol.EdgeAnswer{Kind: protocol.AskSeatRepair, Status: protocol.AnswerOK, Body: body})
		testutil.MustNoErr(t, eng.db.AckOutbox(m.ID), "take the ask off the outbox")
		asked = append(asked, req)
	}
	return asked
}

// cartAt is Core's cart at node for answerSeatRepairs: bin at count and epoch,
// of part.
func cartAt(node string, binID, epoch int64, count int, part string) func(string) *protocol.BinLanded {
	return func(n string) *protocol.BinLanded {
		if n != node {
			return nil
		}
		return &protocol.BinLanded{BinID: binID, CoreNodeName: node, Count: count, Epoch: epoch,
			PayloadCode: part, PayloadKnown: part != ""}
	}
}

// cartOf is a seat's cart pointer as a number, 0 for none.
func cartOf(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// stampedCartAt is cartAt with seq, the stamp of the placement that put the
// cart at node, which Core's repair landing carries.
func stampedCartAt(node string, binID, epoch int64, count int, part string, seq int64) func(string) *protocol.BinLanded {
	at := cartAt(node, binID, epoch, count, part)
	return func(n string) *protocol.BinLanded {
		l := at(n)
		if l != nil {
			l.PlacedSeq = seq
		}
		return l
	}
}

// noCart is Core with no cart at any node, for answerSeatRepairs.
func noCart(string) *protocol.BinLanded { return nil }

// TestRepairLanding_AnEmptySeatIsReboundAtItsOwnStamp: a seat bound cart A at
// stamp 5 is emptied and keeps its placed_seq; Core still has A there, placed
// at 5, so the seat repair's landing carries 5, the seat's own stamp, and must
// bind A again: the repair lands on an equal stamp (processes.BindLanding), not
// only on a newer one.
func TestRepairLanding_AnEmptySeatIsReboundAtItsOwnStamp(t *testing.T) {
	t.Parallel()
	const a, placedA = int64(9311), int64(5)
	const node = "SRL-NODE"
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.setAskKinds([]string{protocol.AskSeatRepair})
	_, nodeID, _, _ := emptySeat(t, eng, "SRL", "PART-SRL", 100)
	eng.HandleBinLanded(landing(node, a, 1, 30, "PART-SRL", placedA))
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, nil, 1, 30), "empty the seat")
	if rt := runtimeOf(t, eng, nodeID); rt.ActiveBinID != nil || cartOf(rt.PlacedSeq) != placedA {
		t.Fatalf("the emptied seat holds cart %d at stamp %d, want none at %d",
			cartOf(rt.ActiveBinID), cartOf(rt.PlacedSeq), placedA)
	}

	eng.reconcileActiveBinAfterCancel(nodeID)
	answerSeatRepairs(t, eng, stampedCartAt(node, a, 1, 30, "PART-SRL", placedA), false)

	rt := runtimeOf(t, eng, nodeID)
	if got, seq := cartOf(rt.ActiveBinID), cartOf(rt.PlacedSeq); got != a || seq != placedA {
		t.Errorf("after the seat repair the seat holds cart %d at stamp %d, want cart %d at %d: a repair carrying "+
			"the seat's own stamp was refused as not newer", got, seq, a, placedA)
	}
}

// TestRepairLanding_BindsOnlyOverWhatTheAskSaw: a seat repair's landing
// (BinLanded.Repair) binds at the seat whose held ask saw what it echoes, only
// while that seat still holds what it saw, and writes the stamp it carries,
// that of the placement that put the cart there (none: the seat's stays). The
// seat holds cart A at stamp 5 and Core placed B there at 7; the asker is the
// changeover cancel (reconcileActiveBinAfterCancel), answered as Core answers
// (answerSeatRepairs).
func TestRepairLanding_BindsOnlyOverWhatTheAskSaw(t *testing.T) {
	t.Parallel()
	const a, b, c = int64(9301), int64(9302), int64(9303)
	const node = "SRB-NODE"
	const placedB = int64(7)
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, eng *Engine, nodeID int64)
		want int64 // the cart the seat holds after
		seq  int64 // its placed_seq after
		cnt  int   // its count after
	}{
		{"Core's cart over the one the ask saw", func(t *testing.T, eng *Engine, nodeID int64) {
			eng.reconcileActiveBinAfterCancel(nodeID)
			answerSeatRepairs(t, eng, stampedCartAt(node, b, 2, 40, "PART-SRB", placedB), false)
		}, b, placedB, 40},
		{"Core's cart, at a node with no placement, moves no stamp", func(t *testing.T, eng *Engine, nodeID int64) {
			eng.reconcileActiveBinAfterCancel(nodeID)
			answerSeatRepairs(t, eng, cartAt(node, b, 2, 40, "PART-SRB"), false)
		}, b, 5, 40},
		{"a cart landed since the ask keeps its seat", func(t *testing.T, eng *Engine, nodeID int64) {
			eng.reconcileActiveBinAfterCancel(nodeID)
			eng.HandleBinLanded(landing(node, c, 1, 60, "PART-SRB", 10))
			answerSeatRepairs(t, eng, stampedCartAt(node, b, 2, 40, "PART-SRB", placedB), false)
		}, c, 10, 60},
		{"a repair for an ask this Edge does not hold", func(t *testing.T, eng *Engine, _ int64) {
			seq := int64(5)
			eng.HandleBinLanded(protocol.BinLanded{BinID: b, CoreNodeName: node, Count: 40, Epoch: 2,
				PayloadCode: "PART-SRB", PayloadKnown: true, Repair: &protocol.SeatSaw{BinID: a, PlacedSeq: &seq}})
		}, a, 5, 30},
		{"another station's cart", func(t *testing.T, eng *Engine, nodeID int64) {
			eng.reconcileActiveBinAfterCancel(nodeID)
			answerSeatRepairs(t, eng, cartAt(node, b, 2, 40, "PART-SRB"), true)
		}, a, 5, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			eng := testEngine(t, db)
			eng.setAskKinds([]string{protocol.AskReseat, protocol.AskSeatRepair})
			_, nodeID, _, _ := emptySeat(t, eng, "SRB", "PART-SRB", 100)
			eng.HandleBinLanded(landing(node, a, 1, 30, "PART-SRB", 5))
			tc.run(t, eng, nodeID)

			rt := runtimeOf(t, eng, nodeID)
			got, seq := cartOf(rt.ActiveBinID), cartOf(rt.PlacedSeq)
			if got != tc.want || seq != tc.seq || rt.RemainingUOPCached != tc.cnt {
				t.Errorf("the seat holds cart %d at %d, stamp %d; want cart %d at %d, stamp %d", got,
					rt.RemainingUOPCached, seq, tc.want, tc.cnt, tc.seq)
			}
			if got == b && (rt.LinesidePayloadCode != "PART-SRB" || !rt.LinesidePayloadKnown || rt.LinesideSource != string(domain.CarrierFromLanding)) {
				t.Errorf("the repaired cart's identity = %q known %t from %q, want PART-SRB known from the landing",
					rt.LinesidePayloadCode, rt.LinesidePayloadKnown, rt.LinesideSource)
			}
		})
	}
}

// TestRepairLanding_ReplacesAClosedCart: a seat holding a produce cart closed
// (a RELEASE shipped its count, RuntimeState.ClosedBinID) and Core naming
// another cart there: the repair binds Core's cart and the closed cart ends.
// Core sends nothing for the closed cart itself: a landing would open it.
func TestRepairLanding_ReplacesAClosedCart(t *testing.T) {
	t.Parallel()
	const a, b = int64(9311), int64(9312)
	for _, core := range []int64{a, b} {
		db := testEngineDB(t)
		eng := testEngine(t, db)
		eng.setAskKinds([]string{protocol.AskSeatRepair})
		_, nodeID, _, _ := emptySeat(t, eng, "SRC", "PART-SRC", 100)
		eng.HandleBinLanded(landing("SRC-NODE", a, 1, 30, "PART-SRC", 5))
		eng.countMu.Lock()
		_, err := eng.closeSeatIn(eng.db.DB, nodeID, binPtr(a), stationlog.Release{})
		eng.countMu.Unlock()
		testutil.MustNoErr(t, err, "the RELEASE closes cart A")

		eng.reconcileActiveBinAfterCancel(nodeID)
		answerSeatRepairs(t, eng, cartAt("SRC-NODE", core, 2, 40, "PART-SRC"), false)
		rt := runtimeOf(t, eng, nodeID)
		switch {
		case core == a && (rt.ActiveBinID != nil || rt.ClosedBinID == nil || *rt.ClosedBinID != a):
			t.Errorf("Core has the closed cart: the seat holds open %d closed %d, want closed cart %d alone",
				cartOf(rt.ActiveBinID), cartOf(rt.ClosedBinID), a)
		case core == b && (rt.ActiveBinID == nil || *rt.ActiveBinID != b || rt.ClosedBinID != nil):
			t.Errorf("Core has another cart: the seat holds open %d closed %d, want cart %d open and none closed",
				cartOf(rt.ActiveBinID), cartOf(rt.ClosedBinID), b)
		}
	}
}

// TestRepairLanding_NeverOpensTheSeatsClosedCart: a seat repair's landing
// naming the cart the seat holds closed, what Core sends when its copy of the
// log has not yet applied the RELEASE's row, binds nothing: the seat keeps the
// cart closed. The Edge's own log decides, whatever Core's copy has.
func TestRepairLanding_NeverOpensTheSeatsClosedCart(t *testing.T) {
	t.Parallel()
	const a = int64(9313)
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.setAskKinds([]string{protocol.AskSeatRepair})
	_, nodeID, _, _ := emptySeat(t, eng, "SRC", "PART-SRC", 100)
	eng.HandleBinLanded(landing("SRC-NODE", a, 1, 30, "PART-SRC", 5))
	eng.countMu.Lock()
	_, err := eng.closeSeatIn(eng.db.DB, nodeID, binPtr(a), stationlog.Release{})
	eng.countMu.Unlock()
	testutil.MustNoErr(t, err, "the RELEASE closes cart A")

	eng.reconcileActiveBinAfterCancel(nodeID)
	saw := seatSawOf(runtimeOf(t, eng, nodeID))
	repair := landing("SRC-NODE", a, 2, 40, "PART-SRC", 5)
	repair.OrderUUID, repair.Repair = "", &saw
	eng.HandleBinLanded(repair)
	if asked := answerSeatRepairs(t, eng, cartAt("SRC-NODE", a, 2, 40, "PART-SRC"), false); len(asked) != 1 || !asked[0].Saw.Same(saw) {
		t.Fatalf("the seat asked %+v, want one ask that saw %+v: the landing had no ask to answer", asked, saw)
	}
	if rt := runtimeOf(t, eng, nodeID); rt.ActiveBinID != nil || cartOf(rt.ClosedBinID) != a {
		t.Errorf("a repair's landing of the closed cart %d left the seat holding open %d, closed %d; want it closed "+
			"alone: the landing opened a cart its RELEASE closed", a, cartOf(rt.ActiveBinID), cartOf(rt.ClosedBinID))
	}
}

// TestRepairLanding_TheCartOurOrderDeliveredKeepsThePile: a seat repair's
// landing of the cart this seat's own order delivered carries the seat's pile
// as that cart's own landing would have (strangerBy: an order of this Edge's
// placing a bin here), and a repair landing of any other cart drops it, as a
// stranger's landing does, whether the delivered word asks at once or, on a
// restarted Edge, on the first ack (askOwedDeliveries).
//
// Scar: on the sim rig an Edge killed between taking a landing and handling it
// drew 17 with no cart; the delivered word asked the repair, and the repair's
// bind dropped the 17 (hold_dropped by edge:landing).
func TestRepairLanding_TheCartOurOrderDeliveredKeepsThePile(t *testing.T) {
	t.Parallel()
	const delivered, other = int64(9591), int64(9592)
	const node, pile = "SRQ-NODE", int64(17)
	for _, tc := range []struct {
		name    string
		core    int64 // the cart Core has at the seat
		restart bool  // no ack has named Core's kinds when the word arrives
		kept    bool
		drops   []protocol.HoldDropped
	}{
		{"the cart the order delivered", delivered, false, true, nil},
		{"the cart the order delivered, asked on the first ack", delivered, true, true, nil},
		{"another cart", other, false, false, []protocol.HoldDropped{{Reason: protocol.HoldDropNoCarrier, Qty: pile,
			PayloadCode: "PART-SRQ", Node: node, CalledBy: holdDropByLanding}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := testEngine(t, testEngineDB(t))
			eng.wireEventHandlers()
			beforeAnyAck(eng)
			if !tc.restart {
				eng.setAskKinds([]string{protocol.AskSeatRepair})
			}
			_, nodeID, _, _ := emptySeat(t, eng, "SRQ", "PART-SRQ", 100)
			testutil.MustNoErr(t, seatHold(eng.db, nodeID, int(pile), "PART-SRQ"), "the line drew 17 with no cart")
			deliver(t, eng, nodeID, "uuid-srq", node, delivered)
			if tc.restart {
				eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Asks: []string{protocol.AskSeatRepair}})
			}
			if n := len(answerSeatRepairs(t, eng, stampedCartAt(node, tc.core, 1, 40, "PART-SRQ", 9), false)); n != 1 {
				t.Fatalf("the delivery not bound asked %d seat repair(s), want 1", n)
			}
			rt := runtimeOf(t, eng, nodeID)
			if cartOf(rt.ActiveBinID) != tc.core {
				t.Fatalf("the repair bound cart %d, want Core's %d", cartOf(rt.ActiveBinID), tc.core)
			}
			want := int64(0)
			if tc.kept {
				want = pile
			}
			if rt.PendingUOPDelta != want {
				t.Errorf("the seat's pile after the repair's bind = %d, want %d", rt.PendingUOPDelta, want)
			}
			assertDrops(t, eng.db, tc.drops...)
		})
	}
}

// TestRepairLanding_AnAskNamingNoOrderCarriesOnlyTheSeatsLatestDelivery: a
// seat repair asked by a door that names no order (here the compare) lands a
// cart that is ours, and carries the seat's pile, only when the seat's latest
// delivery to its node brought exactly that cart and no order of the seat's
// has delivered to the node or taken a bin from it since. An order still on
// its way to the node has delivered nothing. Any other cart is a stranger's,
// and its bind drops the pile: a cart delivered here once and gone since is
// never ours.
func TestRepairLanding_AnAskNamingNoOrderCarriesOnlyTheSeatsLatestDelivery(t *testing.T) {
	t.Parallel()
	const x, y = int64(9631), int64(9632)
	const node, pile = "SRP-NODE", int64(17)
	type order struct {
		typ      protocol.OrderType
		source   string // the node a move takes its bin from
		delivery string
		bin      int64 // the bin the order carried (0: none learned)
		statuses []protocol.Status
	}
	delivered := []protocol.Status{protocol.StatusInTransit, protocol.StatusDelivered}
	ours := order{orders.TypeRetrieve, "", node, x, delivered}
	drops := []protocol.HoldDropped{{Reason: protocol.HoldDropNoCarrier, Qty: pile, PayloadCode: "PART-SRP", Node: node,
		CalledBy: holdDropByLanding}}
	for _, tc := range []struct {
		name   string
		orders []order
		drops  []protocol.HoldDropped
	}{
		{"the cart the seat's latest delivery brought", []order{ours}, nil},
		{"the same cart, another order still on its way to the node",
			[]order{ours, {orders.TypeRetrieve, "", node, 0, []protocol.Status{protocol.StatusInTransit}}}, nil},
		{"the same cart, another delivery to the node after it",
			[]order{ours, {orders.TypeRetrieve, "", node, y, delivered}}, drops},
		{"a cart delivered here earlier and moved off since",
			[]order{ours, {orders.TypeMove, node, "SRP-ELSEWHERE", x, delivered}}, drops},
		{"a cart delivered here, and an order since taking a bin from the node",
			[]order{ours, {orders.TypeMove, node, "SRP-ELSEWHERE", 0, []protocol.Status{protocol.StatusInTransit}}}, drops},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := seatRepairEngine(t, protocol.AskSeatRepair)
			_, nodeID, _, _ := emptySeat(t, eng, "SRP", "PART-SRP", 100)
			testutil.MustNoErr(t, seatHold(eng.db, nodeID, int(pile), "PART-SRP"), "the line drew 17 with no cart")
			for i, o := range tc.orders {
				id, err := eng.db.CreateOrder(fmt.Sprintf("uuid-srp-%d", i), o.typ, &nodeID, false, 1, o.delivery, "", o.source,
					protocol.Height{}, false, "", "", "")
				testutil.MustNoErr(t, err, "create order")
				if o.bin != 0 {
					bin := o.bin
					testutil.MustNoErr(t, eng.db.UpdateOrderBinID(id, &bin), "the order's bin")
				}
				old := protocol.StatusPending
				for _, st := range o.statuses {
					testutil.MustNoErr(t, eng.db.InsertOrderHistory(id, string(old), string(st), ""), "history")
					testutil.MustNoErr(t, eng.db.UpdateOrderStatus(id, string(st)), "status")
					old = st
				}
			}
			ackHeld(eng)
			for hb := 1; hb <= 3 && cartOf(runtimeOf(t, eng, nodeID).ActiveBinID) == 0; hb++ {
				if hb == 1 {
					testutil.MustNoErr(t, pushBins(eng, stampedRow(node, x, 1, 7)), "Core has cart X, confirmed once")
				} else {
					ackHeld(eng)
				}
				floorPass(eng)
				answerSeatRepairs(t, eng, stampedCartAt(node, x, 1, 40, "PART-SRP", 7), false)
			}
			rt := runtimeOf(t, eng, nodeID)
			if cartOf(rt.ActiveBinID) != x {
				t.Fatalf("the compare's repair bound cart %d, want Core's %d", cartOf(rt.ActiveBinID), x)
			}
			want := int64(0)
			if tc.drops == nil {
				want = pile
			}
			if rt.PendingUOPDelta != want {
				t.Errorf("the seat's pile after the repair's bind = %d, want %d", rt.PendingUOPDelta, want)
			}
			assertDrops(t, eng.db, tc.drops...)
		})
	}
}

// TestSeatRepair_ANoneLeavesOnlyWhatTheAskSaw: a seat repair answered with no
// cart at the node: the cart the held ask saw left, its departure recorded,
// only while the seat still holds what the ask saw. A cart lifted and set down
// again since keeps its seat; an answer for an ask this Edge does not hold, or
// one saying the cart is another station's, changes nothing; a closed cart is
// left to its lift (closedCartLeft).
func TestSeatRepair_ANoneLeavesOnlyWhatTheAskSaw(t *testing.T) {
	t.Parallel()
	const a = int64(9321)
	const node = "SRN-NODE"
	for _, tc := range []struct {
		name   string
		run    func(t *testing.T, eng *Engine, nodeID int64)
		left   bool
		closed bool
	}{
		{"the cart the ask saw", func(t *testing.T, eng *Engine, nodeID int64) {
			eng.reconcileActiveBinAfterCancel(nodeID)
			answerSeatRepairs(t, eng, noCart, false)
		}, true, false},
		{"the cart the ask saw, lifted and set down again", func(t *testing.T, eng *Engine, nodeID int64) {
			eng.reconcileActiveBinAfterCancel(nodeID)
			testutil.MustNoErr(t, eng.carrierLeft(nodeID, node), "the lift of A")
			eng.HandleBinLanded(landing(node, a, 2, 40, "PART-SRN", 9))
			answerSeatRepairs(t, eng, noCart, false)
		}, false, false},
		{"an answer for an ask this Edge does not hold", func(t *testing.T, eng *Engine, _ int64) {
			seq := int64(5)
			body, err := json.Marshal(protocol.SeatRepairAnswer{Node: node, Saw: protocol.SeatSaw{BinID: a, PlacedSeq: &seq}})
			testutil.MustNoErr(t, err, "encode the answer")
			eng.HandleEdgeAnswer(&protocol.Envelope{Type: protocol.TypeData, CorID: "an-ask-this-edge-never-sent"},
				&protocol.EdgeAnswer{Kind: protocol.AskSeatRepair, Status: protocol.AnswerOK, Body: body})
		}, false, false},
		{"a closed cart Core no longer has", func(t *testing.T, eng *Engine, nodeID int64) {
			eng.countMu.Lock()
			_, err := eng.closeSeatIn(eng.db.DB, nodeID, binPtr(a), stationlog.Release{})
			eng.countMu.Unlock()
			testutil.MustNoErr(t, err, "the RELEASE closes cart A")
			eng.reconcileActiveBinAfterCancel(nodeID)
			answerSeatRepairs(t, eng, noCart, false)
		}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			eng := testEngine(t, db)
			eng.setAskKinds([]string{protocol.AskSeatRepair})
			_, nodeID, _, _ := emptySeat(t, eng, "SRN", "PART-SRN", 100)
			eng.HandleBinLanded(landing(node, a, 1, 40, "PART-SRN", 5))
			tc.run(t, eng, nodeID)

			rt := runtimeOf(t, eng, nodeID)
			switch {
			case tc.closed:
				if rt.ActiveBinID != nil || rt.ClosedBinID == nil || *rt.ClosedBinID != a {
					t.Errorf("the seat holds open %d closed %d, want cart %d closed: its lift ends it",
						cartOf(rt.ActiveBinID), cartOf(rt.ClosedBinID), a)
				}
			case tc.left:
				if rt.ActiveBinID != nil || rt.RemainingUOPCached != 0 {
					t.Errorf("the seat holds cart %d at %d, want none: Core has no cart there", cartOf(rt.ActiveBinID),
						rt.RemainingUOPCached)
				}
				assertDeparted(t, eng, nodeID, true)
			default:
				if rt.ActiveBinID == nil || *rt.ActiveBinID != a || rt.RemainingUOPCached != 40 {
					t.Errorf("the seat holds cart %d at %d, want cart %d at 40: the answer cleared a cart the ask did not see",
						cartOf(rt.ActiveBinID), rt.RemainingUOPCached, a)
				}
			}
		})
	}
}

// TestCancelReconcile_AsksTheSeatRepairOfACoreThatAnswersIt: the changeover
// cancel asks the seat repair, naming what the seat holds, of a Core whose ack
// names it, and the reseat of a Core whose ack names only that (older than the
// repair); a Core naming neither is asked nothing.
func TestCancelReconcile_AsksTheSeatRepairOfACoreThatAnswersIt(t *testing.T) {
	t.Parallel()
	const a = int64(9331)
	for _, tc := range []struct {
		kinds  []string
		repair int
		reseat int
	}{
		{[]string{protocol.AskReseat, protocol.AskSeatRepair}, 1, 0},
		{[]string{protocol.AskReseat}, 0, 1},
		{nil, 0, 0},
	} {
		db := testEngineDB(t)
		eng := testEngine(t, db)
		eng.setAskKinds(tc.kinds)
		_, nodeID, _, _ := emptySeat(t, eng, "SRK", "PART-SRK", 100)
		eng.HandleBinLanded(landing("SRK-NODE", a, 1, 40, "PART-SRK", 5))
		eng.reconcileActiveBinAfterCancel(nodeID)
		reseats := answerReseats(t, eng, noCart)
		asked := answerSeatRepairs(t, eng, noCart, false)
		if len(asked) != tc.repair || reseats != tc.reseat {
			t.Errorf("a Core answering %v: asked %d seat repair(s) and %d reseat(s), want %d and %d", tc.kinds,
				len(asked), reseats, tc.repair, tc.reseat)
			continue
		}
		if tc.repair == 1 {
			if saw := asked[0].Saw; asked[0].Node != "SRK-NODE" || saw.BinID != a || saw.ClosedBinID != 0 ||
				saw.PlacedSeq == nil || *saw.PlacedSeq != 5 {
				t.Errorf("the seat repair asked %+v (stamp %v), want SRK-NODE holding cart %d at stamp 5", asked[0],
					saw.PlacedSeq, a)
			}
		}
	}
}

// TestSeatRepair_OneAskPerSeat: an ask for a seat is not sent while one for
// that seat is out; once it is answered, the seat may be asked about again.
func TestSeatRepair_OneAskPerSeat(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.setAskKinds([]string{protocol.AskSeatRepair})
	_, nodeID, _, _ := emptySeat(t, eng, "SR1", "PART-SR1", 100)
	eng.HandleBinLanded(landing("SR1-NODE", 9341, 1, 40, "PART-SR1", 5))
	eng.reconcileActiveBinAfterCancel(nodeID)
	eng.reconcileActiveBinAfterCancel(nodeID)
	if n := len(answerSeatRepairs(t, eng, cartAt("SR1-NODE", 9341, 1, 40, "PART-SR1"), false)); n != 1 {
		t.Errorf("two asks about one seat while the first was out sent %d, want 1", n)
	}
	eng.reconcileActiveBinAfterCancel(nodeID)
	if n := len(answerSeatRepairs(t, eng, cartAt("SR1-NODE", 9341, 1, 40, "PART-SR1"), false)); n != 1 {
		t.Errorf("an ask about the seat once the first was answered sent %d, want 1", n)
	}
}

// floorPass is one scan of the stranded monitor: the seat repair's floor pass.
func floorPass(eng *Engine) { (&strandedMonitor{eng: eng}).sweep() }

// seatRepairEngine is an engine whose Core answers kinds, its feed clock a
// second behind the wall clock that stamps a snapshot's receipt (corecopy),
// so a snapshot applied straight after an ack reads as newer than the ack, as
// it is, on a clock as coarse as Windows' tick.
func seatRepairEngine(t *testing.T, kinds ...string) *Engine {
	t.Helper()
	eng := testEngine(t, testEngineDB(t))
	eng.setAskKinds(kinds)
	eng.feeds.now = func() time.Time { return time.Now().Add(-time.Second) }
	return eng
}

// coreHas answers every seat repair ask as Core with the cart binID at node.
func coreHas(binID int64, part string) func(string) *protocol.BinLanded {
	return func(n string) *protocol.BinLanded {
		return &protocol.BinLanded{BinID: binID, CoreNodeName: n, Count: 40, Epoch: 2, PayloadCode: part, PayloadKnown: true}
	}
}

// TestSeatRepair_TheCompare: a seat holds Core's cart by bin identity alone,
// never the generation or the stamp; a closed cart holds where Core has it or
// nothing (its lift ends it). The copy has a word on a node only from an empty
// row or a one-cart occupied row: no row, an unknown node, a group, or a node
// holding several bins says nothing.
func TestSeatRepair_TheCompare(t *testing.T) {
	t.Parallel()
	seq := int64(3)
	for _, tc := range []struct {
		saw   protocol.SeatSaw
		core  int64
		holds bool
	}{
		{protocol.SeatSaw{}, 0, true},
		{protocol.SeatSaw{}, 7, false},
		{protocol.SeatSaw{BinID: 7, PlacedSeq: &seq}, 7, true},
		{protocol.SeatSaw{BinID: 7}, 8, false},
		{protocol.SeatSaw{BinID: 7}, 0, false},
		{protocol.SeatSaw{ClosedBinID: 7}, 7, true},
		{protocol.SeatSaw{ClosedBinID: 7}, 0, true},
		{protocol.SeatSaw{ClosedBinID: 7}, 8, false},
	} {
		if got := seatHolds(tc.saw, tc.core); got != tc.holds {
			t.Errorf("a seat holding open %d closed %d against Core's %d: holds %t, want %t", tc.saw.BinID,
				tc.saw.ClosedBinID, tc.core, got, tc.holds)
		}
	}
	c := corecopy.IndexBins(protocol.NodeBinsSnapshot{Rows: []protocol.NodeBinsRow{
		{Node: "EMPTY", State: protocol.BinsStateEmpty},
		{Node: "ONE", State: protocol.BinsStateOccupied, Occupied: true, BinID: 7, Bins: 1},
		{Node: "TWO", State: protocol.BinsStateOccupied, Occupied: true, BinID: 7, Bins: 2},
		{Node: "UNKNOWN", State: protocol.BinsStateUnknown},
		{Node: "GROUP", State: protocol.BinsStateGroup, Bins: 1},
		{Node: "NO-BIN", State: protocol.BinsStateOccupied, Occupied: true, Bins: 1},
	}})
	for node, want := range map[string]struct {
		cart int64
		word bool
	}{"EMPTY": {0, true}, "ONE": {7, true}, "TWO": {}, "UNKNOWN": {}, "GROUP": {}, "NO-BIN": {}, "ABSENT": {}} {
		if cart, word := coreCartAt(c, node); cart != want.cart || word != want.word {
			t.Errorf("Core's cart at %s = %d (word %t), want %d (word %t)", node, cart, word, want.cart, want.word)
		}
	}
}

// TestSeatRepair_TwoConfirmsAskOnce: a seat holding another cart than Core's
// copy is asked about once the difference has stood through two heartbeat
// acks confirming the copy, not before, and once: the answer's landing binds
// Core's cart and the next pass asks nothing. The snapshot after the first ack
// records the difference (at a restart the boot's snapshots come before that
// ack and record nothing). A difference whose seat takes another cart before
// it is asked about starts its count again; a change of Core's cart alone does
// not (TestSeatRepair_ACoreCartChangeKeepsTheCount).
func TestSeatRepair_TwoConfirmsAskOnce(t *testing.T) {
	t.Parallel()
	const a, b, c, d = int64(9401), int64(9402), int64(9403), int64(9404)
	const node = "SRW-NODE"
	eng := seatRepairEngine(t, protocol.AskSeatRepair)
	_, nodeID, _, _ := emptySeat(t, eng, "SRW", "PART-SRW", 100)
	eng.HandleBinLanded(landing(node, a, 1, 30, "PART-SRW", 5))
	ackHeld(eng)

	testutil.MustNoErr(t, pushBins(eng, occupiedRow(node, b, 2)), "Core has cart B, confirmed once")
	floorPass(eng)
	if n := len(answerSeatRepairs(t, eng, coreHas(b, "PART-SRW"), false)); n != 0 {
		t.Fatalf("a difference confirmed once asked %d time(s), want 0", n)
	}
	ackHeld(eng)
	floorPass(eng)
	asked := answerSeatRepairs(t, eng, coreHas(b, "PART-SRW"), false)
	if len(asked) != 1 || asked[0].Node != node || asked[0].Saw.BinID != a {
		t.Fatalf("a difference confirmed twice asked %+v, want one ask naming cart %d at %s", asked, a, node)
	}
	if got := cartOf(runtimeOf(t, eng, nodeID).ActiveBinID); got != b {
		t.Fatalf("the seat holds cart %d after the answer, want Core's cart %d", got, b)
	}
	ackHeld(eng)
	floorPass(eng)
	if n := len(answerSeatRepairs(t, eng, coreHas(b, "PART-SRW"), false)); n != 0 {
		t.Errorf("a seat holding Core's cart asked %d time(s), want 0", n)
	}

	testutil.MustNoErr(t, pushBins(eng, occupiedRow(node, d, 2)), "Core has cart D, confirmed once")
	eng.HandleBinLanded(landing(node, c, 1, 50, "PART-SRW", 9))
	ackHeld(eng)
	floorPass(eng)
	if n := len(answerSeatRepairs(t, eng, coreHas(d, "PART-SRW"), false)); n != 0 {
		t.Errorf("a difference that changed after two confirmations asked %d time(s), want 0", n)
	}
	ackHeld(eng)
	ackHeld(eng)
	floorPass(eng)
	if asked := answerSeatRepairs(t, eng, coreHas(d, "PART-SRW"), false); len(asked) != 1 || asked[0].Saw.BinID != c {
		t.Errorf("the changed difference confirmed twice asked %+v, want one ask naming cart %d", asked, c)
	}
}

// TestSeatRepair_ARestartedEdgeComparesItsSeatsOnce: a seat that differs from
// the bins copy a restart read back is seen at the first word Core gives on the
// copy, so it is asked about two acks on. That word is the ack that confirms
// the copy, which brings no snapshot, or the snapshot that takes the copy's
// place, though nothing at the seat's node changed in it.
func TestSeatRepair_ARestartedEdgeComparesItsSeatsOnce(t *testing.T) {
	t.Parallel()
	const a, b = int64(9461), int64(9462)
	const node = "SRB-NODE"
	for _, tc := range []struct {
		name string
		word func(t *testing.T, eng *Engine)
	}{
		{"Core confirms the copy", func(_ *testing.T, eng *Engine) { ackHeld(eng) }},
		{"Core sends newer bins", func(t *testing.T, eng *Engine) {
			eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Asks: []string{protocol.AskSeatRepair},
				Feeds: map[string]string{protocol.FeedBins: "newer"}})
			testutil.MustNoErr(t, pushBins(eng, occupiedRow(node, b, 2), occupiedRow("SYN-A9", 7, 1)), "the newer bins")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			first := seatRepairEngine(t, protocol.AskSeatRepair)
			emptySeat(t, first, "SRB", "PART-SRB", 100)
			first.HandleBinLanded(landing(node, a, 1, 30, "PART-SRB", 5))
			ackHeld(first)
			testutil.MustNoErr(t, pushBins(first, occupiedRow(node, b, 2)), "Core has cart B")

			eng := restartedEdge(t, first)
			eng.setAskKinds([]string{protocol.AskSeatRepair})
			eng.feeds.now = first.feeds.now
			tc.word(t, eng)
			if _, _, restored := eng.FeedTimes(protocol.FeedBins); restored {
				t.Error("after Core's word the copy still reads as read back: every ack would compare the seats again")
			}
			ackHeld(eng)
			ackHeld(eng)
			floorPass(eng)
			if asked := answerSeatRepairs(t, eng, coreHas(b, "PART-SRB"), false); len(asked) != 1 || asked[0].Saw.BinID != a {
				t.Errorf("two acks after Core's first word the difference asked %+v, want one ask naming cart %d", asked, a)
			}
		})
	}
}

// TestSeatRepair_ACoreCartChangeKeepsTheCount: a seat whose cart is not Core's
// on two acks in a row is asked about, whatever Core's cart is on each. The
// seat holds A; Core's copy names first one thing and then another at the
// node, one ack each (pushBins): an empty node then a cart, or one cart then
// another. Asked once; Core's answer that the cart is another station's marks
// it, and a later change of Core's cart asks again, once, at the next pass:
// the answer was about the cart Core had then.
func TestSeatRepair_ACoreCartChangeKeepsTheCount(t *testing.T) {
	t.Parallel()
	const a, b, c, d = int64(9451), int64(9452), int64(9453), int64(9454)
	const node = "SRK-NODE"
	for _, tc := range []struct {
		name          string
		first, second protocol.NodeBinsRow
		core          int64 // the second's cart
	}{
		{"an empty node then a cart", protocol.NodeBinsRow{Node: node}, occupiedRow(node, b, 2), b},
		{"one cart then another", occupiedRow(node, b, 2), occupiedRow(node, c, 2), c},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := seatRepairEngine(t, protocol.AskSeatRepair)
			emptySeat(t, eng, "SRK", "PART-SRK", 100)
			eng.HandleBinLanded(landing(node, a, 1, 30, "PART-SRK", 5))
			ackHeld(eng)
			testutil.MustNoErr(t, pushBins(eng, tc.first), "Core's first word, confirmed once")
			floorPass(eng)
			if n := len(answerSeatRepairs(t, eng, noCart, false)); n != 0 {
				t.Fatalf("a difference confirmed once asked %d time(s), want 0", n)
			}
			testutil.MustNoErr(t, pushBins(eng, tc.second), "Core's second word, confirmed once")
			floorPass(eng)
			asked := answerSeatRepairs(t, eng, coreHas(tc.core, "PART-SRK"), true)
			if len(asked) != 1 || asked[0].Saw.BinID != a {
				t.Fatalf("cart A, not Core's on two acks in a row, asked %+v, want one ask naming cart %d", asked, a)
			}
			ackHeld(eng)
			floorPass(eng)
			if n := len(answerSeatRepairs(t, eng, coreHas(tc.core, "PART-SRK"), true)); n != 0 {
				t.Errorf("the answered difference asked %d more time(s), want 0", n)
			}
			testutil.MustNoErr(t, pushBins(eng, occupiedRow(node, d, 2)), "Core's cart changes after the answer")
			floorPass(eng)
			if n := len(answerSeatRepairs(t, eng, coreHas(d, "PART-SRK"), true)); n != 1 {
				t.Errorf("the answered difference, Core's cart changed, asked %d time(s), want 1", n)
			}
			ackHeld(eng)
			floorPass(eng)
			if n := len(answerSeatRepairs(t, eng, coreHas(d, "PART-SRK"), true)); n != 0 {
				t.Errorf("the difference answered again asked %d more time(s), want 0", n)
			}
		})
	}
}

// differingSeats makes n seats, prefix00 up, each holding a cart Core's copy
// has another cart in place of, the copy confirmed by two acks since.
func differingSeats(t *testing.T, eng *Engine, prefix string, n int) {
	t.Helper()
	rows := make([]protocol.NodeBinsRow, 0, n)
	for i := range n {
		p := fmt.Sprintf("%s%02d", prefix, i)
		emptySeat(t, eng, p, "PART-"+prefix, 100)
		eng.HandleBinLanded(landing(p+"-NODE", 9500+int64(i), 1, 30, "PART-"+prefix, 5))
		rows = append(rows, occupiedRow(p+"-NODE", 9600+int64(i), 2))
	}
	ackHeld(eng)
	testutil.MustNoErr(t, pushBins(eng, rows...), "Core's copy")
	ackHeld(eng)
}

// TestSeatRepair_TheCapPerPass: one floor pass asks about at most 20 seats
// (seatRepairAskCap); the next asks about the rest, and a seat whose ask Core
// answered (here: another station's cart) is not asked about again while its
// difference stands.
func TestSeatRepair_TheCapPerPass(t *testing.T) {
	t.Parallel()
	eng := seatRepairEngine(t, protocol.AskSeatRepair)
	differingSeats(t, eng, "SRP", 25)
	for pass, want := range []int{20, 5, 0} {
		floorPass(eng)
		if n := len(answerSeatRepairs(t, eng, coreHas(9999, "PART-SRP"), true)); n != want {
			t.Errorf("pass %d over 25 differing seats asked %d, want %d", pass+1, n, want)
		}
	}
}

// TestSeatRepair_NoWordAsksNothing: a seat the copy has no word on (no row, an
// unknown node, a group, a node holding several bins) is asked nothing, and
// neither is a Core whose ack does not name the seat repair (an older Core).
func TestSeatRepair_NoWordAsksNothing(t *testing.T) {
	t.Parallel()
	t.Run("no word", func(t *testing.T) {
		t.Parallel()
		eng := seatRepairEngine(t, protocol.AskSeatRepair)
		var rows []protocol.NodeBinsRow
		for i, row := range []protocol.NodeBinsRow{
			{State: protocol.BinsStateUnknown},
			{State: protocol.BinsStateGroup, Bins: 1},
			{State: protocol.BinsStateOccupied, Occupied: true, BinID: 9701, Bins: 2},
			{},
		} {
			p := fmt.Sprintf("SRX%d", i)
			emptySeat(t, eng, p, "PART-SRX", 100)
			eng.HandleBinLanded(landing(p+"-NODE", 9710+int64(i), 1, 30, "PART-SRX", 5))
			if row.State != "" {
				row.Node = p + "-NODE"
				rows = append(rows, row)
			}
		}
		ackHeld(eng)
		testutil.MustNoErr(t, pushBins(eng, rows...), "Core's copy")
		ackHeld(eng)
		ackHeld(eng)
		floorPass(eng)
		if asked := answerSeatRepairs(t, eng, noCart, false); len(asked) != 0 {
			t.Errorf("seats the copy has no word on asked %+v, want nothing", asked)
		}
	})
	t.Run("an older Core", func(t *testing.T) {
		t.Parallel()
		eng := seatRepairEngine(t, protocol.AskReseat)
		differingSeats(t, eng, "SRO", 1)
		floorPass(eng)
		ackHeld(eng)
		ackHeld(eng)
		floorPass(eng)
		if asked, reseats := answerSeatRepairs(t, eng, noCart, false), answerReseats(t, eng, noCart); len(asked)+reseats != 0 {
			t.Errorf("a Core answering only the reseat was asked %d seat repair(s) and %d reseat(s), want none",
				len(asked), reseats)
		}
	})
}

// TestSeatRepair_NotYoursIsNotAskedAgain: Core answering that the cart at the
// node is another station's leaves the seat as it is, and the difference is
// not asked about again while it stands; a new difference at the seat is.
func TestSeatRepair_NotYoursIsNotAskedAgain(t *testing.T) {
	t.Parallel()
	eng := seatRepairEngine(t, protocol.AskSeatRepair)
	differingSeats(t, eng, "SRY", 1)
	floorPass(eng)
	if n := len(answerSeatRepairs(t, eng, coreHas(9600, "PART-SRY"), true)); n != 1 {
		t.Fatalf("the difference asked %d time(s), want 1", n)
	}
	if got := cartOf(runtimeOf(t, eng, mustNodeIDByName(t, eng, "SRY00-NODE")).ActiveBinID); got != 9500 {
		t.Errorf("another station's cart: the seat holds %d, want its own cart 9500", got)
	}
	ackHeld(eng)
	ackHeld(eng)
	floorPass(eng)
	if n := len(answerSeatRepairs(t, eng, coreHas(9600, "PART-SRY"), true)); n != 0 {
		t.Errorf("the answered difference asked %d more time(s), want 0", n)
	}
	testutil.MustNoErr(t, pushBins(eng, occupiedRow("SRY00-NODE", 9601, 2)), "Core has another cart")
	ackHeld(eng)
	floorPass(eng)
	if n := len(answerSeatRepairs(t, eng, coreHas(9601, "PART-SRY"), true)); n != 1 {
		t.Errorf("a new difference asked %d time(s), want 1", n)
	}
}

// TestSeatRepair_ARepairThatCannotHealIsAskedOnce: every failed or cancelled
// order at a seat reconciles it (handleNodeOrderCompleted, through
// reconcileActiveBinAfterCancel), and the seat repair is asked about a seat it
// cannot heal once, however many orders fail there; about a seat that holds
// Core's cart it is not asked at all. A restored Core's copy has cart B at the seat,
// placed at stamp 3, under the seat's own stamp 10 for cart A, so Core's
// repair landing is refused (not newer) and the seat keeps A; or Core's copy
// has the seat's own cart A at the seat's stamp, so there is nothing to heal
// and a landing would only re-bind A. The copy is actable throughout.
//
// Scar: on the sim rig after a Core restore, an unloader cart's empty-out that
// Core refused was re-tapped about every 2 s, and each failed order asked the
// repair and re-landed or refused a cart, about 280 repair messages a minute.
func TestSeatRepair_ARepairThatCannotHealIsAskedOnce(t *testing.T) {
	t.Parallel()
	const a, b = int64(9561), int64(9562)
	const node = "SRV-NODE"
	for _, tc := range []struct {
		name string
		row  protocol.NodeBinsRow
		core func(string) *protocol.BinLanded
		asks int
	}{
		{"Core's cart is older than the seat's", stampedRow(node, b, 2, 3), stampedCartAt(node, b, 2, 40, "PART-SRV", 3), 1},
		{"the seat holds Core's cart", stampedRow(node, a, 1, 10), stampedCartAt(node, a, 1, 30, "PART-SRV", 10), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := seatRepairEngine(t, protocol.AskSeatRepair)
			_, nodeID, _, _ := emptySeat(t, eng, "SRV", "PART-SRV", 100)
			eng.HandleBinLanded(landing(node, a, 1, 30, "PART-SRV", 10))
			ackHeld(eng)
			testutil.MustNoErr(t, pushBins(eng, tc.row), "Core's copy")
			asks := 0
			for range 5 {
				eng.reconcileActiveBinAfterCancel(nodeID)
				asks += len(answerSeatRepairs(t, eng, tc.core, false))
			}
			if asks != tc.asks {
				t.Errorf("five failed orders at the seat asked the seat repair %d time(s), want %d: a repair that "+
					"cannot heal repeats itself and its landing on every failed order", asks, tc.asks)
			}
			if rt := runtimeOf(t, eng, nodeID); cartOf(rt.ActiveBinID) != a || cartOf(rt.PlacedSeq) != 10 {
				t.Errorf("the seat holds cart %d at stamp %d, want its own cart %d at 10", cartOf(rt.ActiveBinID),
					cartOf(rt.PlacedSeq), a)
			}
		})
	}
}

// TestSeatRepair_WhatItCannotHealSaysWhatHelps: the journal's line on such a seat names
// what a person does. A count alone does not help: Core refuses it for a bin it has
// somewhere else (its refusal says the same), so the bin is moved on Core's page first.
func TestSeatRepair_WhatItCannotHealSaysWhatHelps(t *testing.T) {
	logged := captureLog(t)
	const a, b = int64(9563), int64(9564)
	const node = "SRW-NODE"
	eng := seatRepairEngine(t, protocol.AskSeatRepair)
	_, nodeID, _, _ := emptySeat(t, eng, "SRW", "PART-SRW", 100)
	eng.HandleBinLanded(landing(node, a, 1, 30, "PART-SRW", 10))
	ackHeld(eng)
	testutil.MustNoErr(t, pushBins(eng, stampedRow(node, b, 2, 3)), "Core's copy")
	eng.reconcileActiveBinAfterCancel(nodeID)
	answerSeatRepairs(t, eng, stampedCartAt(node, b, 2, 40, "PART-SRW", 3), false)
	const helps = "on Core's page, move the bin that stands at SRW-NODE there first, and bin 9564 off it where that is another; then count it"
	if got := logged.String(); strings.Count(got, helps) != 1 {
		t.Errorf("the journal says\n%s\nwant once: %s", got, helps)
	}
}

// TestSeatRepair_ASharedNameAsksForTheSeatALandingBinds: two seats at one node
// name compare as one. Neither asks while either holds Core's cart (here the
// seat an order of its process brought it to); when neither does, only the
// seat a landing with no order binds at asks
// (processes.GetNodeByCoreNodeNameForOrder), so one cart is never asked for
// into two seats.
func TestSeatRepair_ASharedNameAsksForTheSeatALandingBinds(t *testing.T) {
	t.Parallel()
	const node = "SRS-NODE"
	eng := seatRepairEngine(t, protocol.AskSeatRepair)
	_, first, _, _ := emptySeat(t, eng, "SRS", "PART-SRS", 100)
	pid, err := eng.db.CreateProcess("SRS-TWO", "", "", "", false)
	testutil.MustNoErr(t, err, "the second process")
	second, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: node, Code: "SRS2",
		Name: "SRS2", Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "the second seat at the name")
	_, err = eng.db.EnsureProcessNodeRuntime(second)
	testutil.MustNoErr(t, err, "the second seat's row")
	want, err := eng.db.GetProcessNodeByCoreNodeNameForOrder(node, "")
	testutil.MustNoErr(t, err, "the seat a landing binds at")
	other := first
	if want.ID == first {
		other = second
	}

	_, err = eng.db.CreateOrder("uuid-srs", orders.TypeRetrieve, &other, false, 1, node, "", "", protocol.Height{},
		false, "", "", "")
	testutil.MustNoErr(t, err, "the other seat's order")
	brought := landing(node, 9801, 1, 30, "PART-SRS", 5)
	brought.OrderUUID = "uuid-srs"
	eng.HandleBinLanded(brought)
	if got := cartOf(runtimeOf(t, eng, other).ActiveBinID); got != 9801 {
		t.Fatalf("the order's landing bound %d at its seat, want 9801", got)
	}
	ackHeld(eng)
	testutil.MustNoErr(t, pushBins(eng, occupiedRow(node, 9801, 2)), "Core has the bound cart")
	ackHeld(eng)
	ackHeld(eng)
	floorPass(eng)
	if asked := answerSeatRepairs(t, eng, noCart, false); len(asked) != 0 {
		t.Errorf("a seat holding Core's cart beside an empty one asked %+v, want nothing", asked)
	}
	testutil.MustNoErr(t, pushBins(eng, occupiedRow(node, 9802, 2)), "Core has another cart")
	ackHeld(eng)
	floorPass(eng)
	asked := answerSeatRepairs(t, eng, coreHas(9802, "PART-SRS"), false)
	if len(asked) != 1 {
		t.Fatalf("two seats at one name, neither holding Core's cart, asked %d time(s), want 1", len(asked))
	}
	if got := cartOf(runtimeOf(t, eng, want.ID).ActiveBinID); got != 9802 {
		t.Errorf("the seat a landing binds at (node %d) holds %d, want Core's cart 9802", want.ID, got)
	}
	if got := cartOf(runtimeOf(t, eng, other).ActiveBinID); got == 9802 {
		t.Errorf("the other seat (node %d) holds Core's cart too", other)
	}
}

// TestSeatRepair_ADeliveredNotBoundAsksAtOnce: a delivery whose landing did
// not bind its cart at the seat asks the seat repair at once, with no copy and
// no confirmations, naming what the seat holds; a Core that does not answer the
// seat repair is asked nothing.
func TestSeatRepair_ADeliveredNotBoundAsksAtOnce(t *testing.T) {
	t.Parallel()
	for _, kinds := range [][]string{{protocol.AskSeatRepair}, {protocol.AskReseat}} {
		eng := testEngine(t, testEngineDB(t))
		eng.wireEventHandlers()
		eng.setAskKinds(kinds)
		_, nodeID, _, _ := emptySeat(t, eng, "SRD", "PART-SRD", 100)
		eng.HandleBinLanded(landing("SRD-NODE", 9901, 1, 30, "PART-SRD", 5))
		deliver(t, eng, nodeID, "uuid-srd-"+kinds[0], "SRD-NODE", 9902)
		asked := answerSeatRepairs(t, eng, coreHas(9902, "PART-SRD"), false)
		want := 0
		if kinds[0] == protocol.AskSeatRepair {
			want = 1
		}
		if len(asked) != want {
			t.Errorf("a Core answering %v: the delivery not bound asked %d seat repair(s), want %d", kinds, len(asked), want)
			continue
		}
		if want == 1 && (asked[0].Saw.BinID != 9901 || cartOf(runtimeOf(t, eng, nodeID).ActiveBinID) != 9902) {
			t.Errorf("the ask named cart %d and the seat holds %d, want 9901 and then Core's 9902", asked[0].Saw.BinID,
				cartOf(runtimeOf(t, eng, nodeID).ActiveBinID))
		}
	}
}

// TestSeatRepair_ADeliveredNotBoundBeforeTheFirstAckAsksOnIt: a restarted
// Edge knows no ask kinds until Core's first heartbeat ack, and the delivery
// check can find its cart unbound before that ack (the Edge killed after its
// consumer took a landing and before it handled it). The first ack naming the
// seat repair asks once, naming what the seat holds then; an older Core's ack,
// or a seat bound before the ack, asks nothing, and an answer that leaves the
// seat unbound (another station's cart) is not asked again on the next ack.
func TestSeatRepair_ADeliveredNotBoundBeforeTheFirstAckAsksOnIt(t *testing.T) {
	t.Parallel()
	const cart = int64(9921)
	for _, tc := range []struct {
		name     string
		kinds    []string
		bound    bool // the cart's landing binds it before the ack
		notYours bool // Core answers that the cart is another station's
		want     int
	}{
		{"the first ack naming the seat repair asks", []string{protocol.AskSeatRepair}, false, false, 1},
		{"an older Core is asked nothing", []string{protocol.AskReseat}, false, false, 0},
		{"a seat bound before the ack is asked nothing", []string{protocol.AskSeatRepair}, true, false, 0},
		{"an answer leaving it unbound is not asked again", []string{protocol.AskSeatRepair}, false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := testEngine(t, testEngineDB(t))
			beforeAnyAck(eng)
			eng.wireEventHandlers()
			_, nodeID, _, _ := emptySeat(t, eng, "SRK", "PART-SRK", 100)
			deliver(t, eng, nodeID, "uuid-srk", "SRK-NODE", cart)
			if n := len(answerSeatRepairs(t, eng, coreHas(cart, "PART-SRK"), tc.notYours)); n != 0 {
				t.Fatalf("before any ack: %d seat repair(s) asked, want 0 (Core's kinds are not known)", n)
			}
			if tc.bound {
				eng.HandleBinLanded(landing("SRK-NODE", cart, 1, 30, "PART-SRK", 5))
			}
			ack := &protocol.EdgeHeartbeatAck{Asks: tc.kinds}
			eng.OnCoreAck(ack)
			asked := answerSeatRepairs(t, eng, coreHas(cart, "PART-SRK"), tc.notYours)
			if len(asked) != tc.want {
				t.Fatalf("the first ack, naming %v: %d seat repair(s) asked, want %d", tc.kinds, len(asked), tc.want)
			}
			wantCart := cart
			if tc.notYours {
				wantCart = 0
			}
			if got := cartOf(runtimeOf(t, eng, nodeID).ActiveBinID); tc.want == 1 && (asked[0].Saw.BinID != 0 || got != wantCart) {
				t.Errorf("the ask named cart %d and the seat holds %d, want none and then %d", asked[0].Saw.BinID, got, wantCart)
			}
			eng.OnCoreAck(ack)
			if n := len(answerSeatRepairs(t, eng, coreHas(cart, "PART-SRK"), tc.notYours)); n != 0 {
				t.Errorf("the second ack asked %d seat repair(s), want 0: the ask owed to the first ack goes once", n)
			}
		})
	}
}

// TestPlacedSeqHigh_IsTheHighestStampASeatHasBound: the heartbeat's highest
// placement stamp is read from the seats at Start and raised by each stamped
// bind; a landing the seat refuses and a seat repair's landing with no stamp do
// not move it.
func TestPlacedSeqHigh_IsTheHighestStampASeatHasBound(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.setAskKinds([]string{protocol.AskSeatRepair})
	_, nodeID, _, _ := emptySeat(t, eng, "SRH", "PART-SRH", 100)
	eng.HandleBinLanded(landing("SRH-NODE", 9951, 1, 30, "PART-SRH", 41))
	if got := eng.PlacedSeqHigh(); got != 41 {
		t.Errorf("after a landing stamped 41 the highest stamp is %d, want 41", got)
	}
	eng.HandleBinLanded(landing("SRH-NODE", 9952, 1, 30, "PART-SRH", 7))
	eng.reconcileActiveBinAfterCancel(nodeID)
	answerSeatRepairs(t, eng, cartAt("SRH-NODE", 9953, 2, 40, "PART-SRH"), false)
	if got, cart := eng.PlacedSeqHigh(), cartOf(runtimeOf(t, eng, nodeID).ActiveBinID); got != 41 || cart != 9953 {
		t.Errorf("after a refused landing and a repair, the highest stamp is %d and the seat holds %d, want 41 and 9953",
			got, cart)
	}
	boot := testEngine(t, db)
	boot.loadPlacedSeqHigh()
	if got := boot.PlacedSeqHigh(); got != 41 {
		t.Errorf("an engine started on these seats reads the highest stamp as %d, want 41", got)
	}
}

// toldOf is a seat's told stamp (told_seq), -1 for none.
func toldOf(t *testing.T, eng *Engine, nodeID int64) int64 {
	t.Helper()
	var seq sql.NullInt64
	testutil.MustNoErr(t, eng.db.QueryRow(`SELECT told_seq FROM process_node_runtime_states WHERE process_node_id = ?`,
		nodeID).Scan(&seq), "read the told stamp")
	if !seq.Valid {
		return -1
	}
	return seq.Int64
}

// liftAt is Core's pickup of bin at node, stamped seq, for an order this Edge
// does not hold (BinPickedUp reaches every station claiming the seat).
func liftAt(eng *Engine, node string, binID, seq int64) {
	eng.HandleBinPickedUpMessage(protocol.BinPickedUp{OrderUUID: "uuid-not-held", BinID: binID, Location: node,
		PickedUpAt: time.Now(), Epoch: 2, PlacedSeq: seq})
}

// releasedAt is Core's Released of bin at node, stamped seq (a hand move, a
// retire or an eviction; 0 is an older Core's, with no stamp).
func releasedAt(eng *Engine, node string, binID, seq int64) {
	eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: binID, CoreNodeName: node, Released: true, PlacedSeq: seq,
		Actor: protocol.ActorCoreLifecycle})
}

// TestToldStamp_APickupAndARetireOfAnotherCartMoveIt: the seat's told stamp is
// the highest stamp of any cart word applied at its node, whichever cart the
// word names. A seat holding cart A is told a lift of B and a Released of C
// at its node; it keeps A, and its told stamp is each word's.
func TestToldStamp_APickupAndARetireOfAnotherCartMoveIt(t *testing.T) {
	t.Parallel()
	const node, a, b, c = "TSA-NODE", int64(9901), int64(9902), int64(9903)
	eng := testEngine(t, testEngineDB(t))
	_, nodeID, _, _ := emptySeat(t, eng, "TSA", "PART-TSA", 100)
	eng.HandleBinLanded(landing(node, a, 1, 30, "PART-TSA", 10))
	if got := toldOf(t, eng, nodeID); got != 10 {
		t.Errorf("after the landing of A stamped 10 the seat's told stamp is %d, want 10 (-1: none)", got)
	}
	liftAt(eng, node, b, 12)
	if got, cart := toldOf(t, eng, nodeID), cartOf(runtimeOf(t, eng, nodeID).ActiveBinID); got != 12 || cart != a {
		t.Errorf("after a lift of B stamped 12 the seat holds %d told %d, want A (%d) told 12", cart, got, a)
	}
	releasedAt(eng, node, c, 14)
	if got, cart := toldOf(t, eng, nodeID), cartOf(runtimeOf(t, eng, nodeID).ActiveBinID); got != 14 || cart != a {
		t.Errorf("after a Released of C stamped 14 the seat holds %d told %d, want A (%d) told 14", cart, got, a)
	}
}

// TestToldStamp_OutOfOrderWordsLeaveTheHigher: the told stamp moves as a max.
// A late lift (stamp 15) after the landing it lifts from (20) leaves 20; a
// landing (25) applied after a Released stamped above it (30) leaves 30.
func TestToldStamp_OutOfOrderWordsLeaveTheHigher(t *testing.T) {
	t.Parallel()
	const node = "TSO-NODE"
	eng := testEngine(t, testEngineDB(t))
	_, nodeID, _, _ := emptySeat(t, eng, "TSO", "PART-TSO", 100)
	eng.HandleBinLanded(landing(node, 9911, 1, 30, "PART-TSO", 20))
	liftAt(eng, node, 9911, 15)
	if got := toldOf(t, eng, nodeID); got != 20 {
		t.Errorf("a lift stamped 15 applied after a landing stamped 20 left the told stamp at %d, want 20", got)
	}
	releasedAt(eng, node, 9912, 30)
	eng.HandleBinLanded(landing(node, 9913, 1, 30, "PART-TSO", 25))
	if got := toldOf(t, eng, nodeID); got != 30 {
		t.Errorf("a landing stamped 25 applied after a Released stamped 30 left the told stamp at %d, want 30", got)
	}
}

// TestToldStamp_TwoSeatsOnOneNodeBothMove: two processes' seats at one node
// are each told every cart word there: the landing that binds one of them and
// the lift of that cart move both.
func TestToldStamp_TwoSeatsOnOneNodeBothMove(t *testing.T) {
	t.Parallel()
	const node = "TST-NODE"
	eng := testEngine(t, testEngineDB(t))
	_, first, _, _ := emptySeat(t, eng, "TST", "PART-TST", 100)
	pid, err := eng.db.CreateProcess("TST-TWO", "", "", "", false)
	testutil.MustNoErr(t, err, "the second process")
	second, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: node, Code: "TST2",
		Name: "TST2", Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "the second seat at the node")
	_, err = eng.db.EnsureProcessNodeRuntime(second)
	testutil.MustNoErr(t, err, "the second seat's row")
	eng.HandleBinLanded(landing(node, 9921, 1, 30, "PART-TST", 5))
	if a, b := toldOf(t, eng, first), toldOf(t, eng, second); a != 5 || b != 5 {
		t.Errorf("after a landing stamped 5 the two seats' told stamps are %d and %d, want 5 and 5", a, b)
	}
	liftAt(eng, node, 9921, 6)
	if a, b := toldOf(t, eng, first), toldOf(t, eng, second); a != 6 || b != 6 {
		t.Errorf("after the lift stamped 6 the two seats' told stamps are %d and %d, want 6 and 6", a, b)
	}
}

// TestToldStamp_NeitherAFeedRowNorAnUnstampedWordMovesIt: the bins copy's row
// is not a cart word, and a word with no stamp (an older Core's Released, a
// seat repair's landing at a node with no placement) carries none to tell: a
// seat with no told stamp keeps none, until its first stamped word.
func TestToldStamp_NeitherAFeedRowNorAnUnstampedWordMovesIt(t *testing.T) {
	t.Parallel()
	const node = "TSF-NODE"
	eng := seatRepairEngine(t, protocol.AskSeatRepair)
	_, nodeID, _, _ := emptySeat(t, eng, "TSF", "PART-TSF", 100)
	ackHeld(eng)
	testutil.MustNoErr(t, pushBins(eng, occupiedRow(node, 9931, 2)), "Core's copy has a cart at the node")
	if got := toldOf(t, eng, nodeID); got != -1 {
		t.Errorf("after a feed row the seat's told stamp is %d, want none", got)
	}
	releasedAt(eng, node, 9932, 0)
	eng.reconcileActiveBinAfterCancel(nodeID)
	answerSeatRepairs(t, eng, cartAt(node, 9931, 2, 40, "PART-TSF"), false)
	if got, cart := toldOf(t, eng, nodeID), cartOf(runtimeOf(t, eng, nodeID).ActiveBinID); got != -1 || cart != 9931 {
		t.Errorf("after an unstamped Released and a seat repair's landing the seat holds %d told %d, want 9931 told none",
			cart, got)
	}
	liftAt(eng, node, 9933, 7)
	if got := toldOf(t, eng, nodeID); got != 7 {
		t.Errorf("after the first stamped word (a lift stamped 7) the seat's told stamp is %d, want 7", got)
	}
}

// TestPlacedSeqHigh_IsTheHighestToldStamp: the heartbeat's stamp names the
// highest told stamp, so a lift's stamp above every landing a seat bound
// raises it, in memory and as an engine started on the seats reads it.
func TestPlacedSeqHigh_IsTheHighestToldStamp(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	emptySeat(t, eng, "TSH", "PART-TSH", 100)
	eng.HandleBinLanded(landing("TSH-NODE", 9941, 1, 30, "PART-TSH", 41))
	liftAt(eng, "TSH-NODE", 9942, 50)
	if got := eng.PlacedSeqHigh(); got != 50 {
		t.Errorf("after a lift stamped 50 the heartbeat's stamp is %d, want 50", got)
	}
	boot := testEngine(t, db)
	boot.loadPlacedSeqHigh()
	if got := boot.PlacedSeqHigh(); got != 50 {
		t.Errorf("an engine started on these seats reads the heartbeat's stamp as %d, want 50", got)
	}
}

// stampedNoneAt is Core with no cart at node, for answerSeatRepairs, its
// answer carrying seq, the stamp of the placement that left the node empty
// (0: none).
func stampedNoneAt(node string, seq int64) func(string) *protocol.BinLanded {
	return func(n string) *protocol.BinLanded {
		if n != node {
			return nil
		}
		return &protocol.BinLanded{CoreNodeName: node, PlacedSeq: seq}
	}
}

// TestToldStamp_ARepairMovesItByItsStamp: a seat repair's words are cart words
// at its node: its landing and its answer of no cart (the leave) tell every
// seat there the stamp they carry, that of the placement Core answered from;
// one with no stamp (0: no such placement) tells nothing. The seat holds a
// cart at each ask, which the changeover cancel makes
// (reconcileActiveBinAfterCancel).
func TestToldStamp_ARepairMovesItByItsStamp(t *testing.T) {
	t.Parallel()
	const node = "TSR-NODE"
	eng := testEngine(t, testEngineDB(t))
	eng.setAskKinds([]string{protocol.AskSeatRepair})
	_, nodeID, _, _ := emptySeat(t, eng, "TSR", "PART-TSR", 100)
	seat := func() (cart, told int64) {
		return cartOf(runtimeOf(t, eng, nodeID).ActiveBinID), toldOf(t, eng, nodeID)
	}
	eng.HandleBinLanded(landing(node, 9961, 1, 30, "PART-TSR", 5))
	eng.reconcileActiveBinAfterCancel(nodeID)
	answerSeatRepairs(t, eng, stampedCartAt(node, 9962, 2, 40, "PART-TSR", 8), false)
	if cart, told := seat(); cart != 9962 || told != 8 {
		t.Errorf("after a repair's landing stamped 8 the seat holds %d told %d, want 9962 told 8", cart, told)
	}
	eng.reconcileActiveBinAfterCancel(nodeID)
	answerSeatRepairs(t, eng, stampedNoneAt(node, 0), false)
	if cart, told := seat(); cart != 0 || told != 8 {
		t.Errorf("after a repair's answer of no cart with no stamp the seat holds %d told %d, want none told 8",
			cart, told)
	}
	eng.HandleBinLanded(landing(node, 9963, 1, 30, "PART-TSR", 20))
	eng.reconcileActiveBinAfterCancel(nodeID)
	answerSeatRepairs(t, eng, stampedNoneAt(node, 25), false)
	if cart, told := seat(); cart != 0 || told != 25 {
		t.Errorf("after a repair's answer of no cart stamped 25 the seat holds %d told %d, want none told 25",
			cart, told)
	}
}

// stampedRow is Core's copy of bin at node at generation epoch, the node's
// latest placement stamped seq (protocol.NodeBinsRow.PlacedSeq; 0 for none).
func stampedRow(node string, binID, epoch, seq int64) protocol.NodeBinsRow {
	r := occupiedRow(node, binID, epoch)
	r.PlacedSeq = seq
	return r
}

// TestSeatRepair_AStampAboveTheToldStampIsAsked: a seat holding Core's cart is
// asked about when the copy's stamp at its node is above the seat's told
// stamp: a cart move Core made there that the Edge never applied (here the
// cart was lifted and set down again, refilled, both words lost). Two
// confirmations, as for a cart, then one ask; Core's answer lands the cart as
// Core has it, at its stamp, and the next pass asks nothing. The compare binds
// nothing and moves no stamp.
func TestSeatRepair_AStampAboveTheToldStampIsAsked(t *testing.T) {
	t.Parallel()
	const a = int64(9471)
	const node = "SRS-NODE"
	eng := seatRepairEngine(t, protocol.AskSeatRepair)
	_, nodeID, _, _ := emptySeat(t, eng, "SRS", "PART-SRS", 100)
	eng.HandleBinLanded(landing(node, a, 1, 30, "PART-SRS", 5))
	ackHeld(eng)

	testutil.MustNoErr(t, pushBins(eng, stampedRow(node, a, 2, 9)), "Core has cart A placed at 9, confirmed once")
	floorPass(eng)
	if n := len(answerSeatRepairs(t, eng, noCart, false)); n != 0 {
		t.Fatalf("a stamp difference confirmed once asked %d time(s), want 0", n)
	}
	if rt := runtimeOf(t, eng, nodeID); cartOf(rt.ActiveBinID) != a || rt.RemainingUOPCached != 30 ||
		cartOf(rt.PlacedSeq) != 5 || toldOf(t, eng, nodeID) != 5 {
		t.Fatalf("the compare moved the seat: cart %d at %d, placed %d, told %d; want cart %d at 30, placed 5, told 5",
			cartOf(rt.ActiveBinID), rt.RemainingUOPCached, cartOf(rt.PlacedSeq), toldOf(t, eng, nodeID), a)
	}
	ackHeld(eng)
	floorPass(eng)
	asked := answerSeatRepairs(t, eng, stampedCartAt(node, a, 2, 50, "PART-SRS", 9), false)
	if len(asked) != 1 || asked[0].Node != node || asked[0].Saw.BinID != a {
		t.Fatalf("a stamp difference confirmed twice asked %+v, want one ask naming cart %d at %s", asked, a, node)
	}
	if rt := runtimeOf(t, eng, nodeID); cartOf(rt.ActiveBinID) != a || rt.RemainingUOPCached != 50 ||
		cartOf(rt.PlacedSeq) != 9 || toldOf(t, eng, nodeID) != 9 {
		t.Fatalf("after the answer the seat holds cart %d at %d, placed %d, told %d; want Core's: %d at 50, at 9",
			cartOf(rt.ActiveBinID), rt.RemainingUOPCached, cartOf(rt.PlacedSeq), toldOf(t, eng, nodeID), a)
	}
	ackHeld(eng)
	floorPass(eng)
	if n := len(answerSeatRepairs(t, eng, noCart, false)); n != 0 {
		t.Errorf("a seat told Core's stamp asked %d time(s), want 0", n)
	}
}

// TestSeatRepair_AStampDiffersOnlyAboveAToldStamp: the copy's stamp is a
// difference only where the seat has a told stamp and the copy's is above it;
// a seat with none (bound by no cart word) is compared on the cart alone, and
// a stamp at or below the told one (a Core restored behind the seat) is none.
// Each seat holds Core's cart; the copy stands through three confirmations.
func TestSeatRepair_AStampDiffersOnlyAboveAToldStamp(t *testing.T) {
	t.Parallel()
	const a = int64(9481)
	const node = "SRT-NODE"
	for _, tc := range []struct {
		name string
		told int64 // the seat's told stamp; 0: none, the cart bound by no word
		copy int64 // the copy's stamp at the node
		asks int
	}{
		{"no told stamp, the copy's at 9", 0, 9, 0},
		{"told 9, the copy's at 9", 9, 9, 0},
		{"told 12, the copy's at 9", 12, 9, 0},
		{"told 5, the copy's at 9", 5, 9, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := seatRepairEngine(t, protocol.AskSeatRepair)
			_, nodeID, _, claimID := emptySeat(t, eng, "SRT", "PART-SRT", 100)
			if tc.told == 0 {
				bin := a
				testutil.MustNoErr(t, seatBind(eng.db, nodeID, &claimID, &bin, 30), "bind with no cart word")
			} else {
				eng.HandleBinLanded(landing(node, a, 1, 30, "PART-SRT", tc.told))
			}
			if got, want := toldOf(t, eng, nodeID), map[bool]int64{true: -1, false: tc.told}[tc.told == 0]; got != want {
				t.Fatalf("fixture: the seat is told %d, want %d", got, want)
			}
			ackHeld(eng)
			testutil.MustNoErr(t, pushBins(eng, stampedRow(node, a, 1, tc.copy)), "Core's copy")
			asks := 0
			for range 3 {
				floorPass(eng)
				asks += len(answerSeatRepairs(t, eng, noCart, true))
				ackHeld(eng)
			}
			if asks != tc.asks {
				t.Errorf("asked %d time(s), want %d", asks, tc.asks)
			}
		})
	}
}

// TestSeatRepair_NoAskOnAWordStillInFlight: a cart move whose row reaches the
// copy before its word reaches the seat is not asked about when the word lands
// before the second confirmation (seatRepairConfirms, 2: a heartbeat apart).
// The word is another cart's landing, or a lift and a return of the seat's own
// cart, which only the stamp shows.
func TestSeatRepair_NoAskOnAWordStillInFlight(t *testing.T) {
	t.Parallel()
	if seatRepairConfirms != 2 {
		t.Fatalf("seatRepairConfirms = %d, want 2", seatRepairConfirms)
	}
	const a, b = int64(9491), int64(9492)
	const node = "SRF-NODE"
	for _, tc := range []struct {
		name   string
		row    protocol.NodeBinsRow
		arrive func(eng *Engine)
	}{
		{"another cart's landing", stampedRow(node, b, 1, 7), func(eng *Engine) {
			eng.HandleBinLanded(landing(node, b, 1, 40, "PART-SRF", 7))
		}},
		{"a lift and a return of the seat's cart", stampedRow(node, a, 2, 9), func(eng *Engine) {
			liftAt(eng, node, a, 8)
			eng.HandleBinLanded(landing(node, a, 2, 60, "PART-SRF", 9))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := seatRepairEngine(t, protocol.AskSeatRepair)
			emptySeat(t, eng, "SRF", "PART-SRF", 100)
			eng.HandleBinLanded(landing(node, a, 1, 30, "PART-SRF", 5))
			ackHeld(eng)
			testutil.MustNoErr(t, pushBins(eng, tc.row), "the row ahead of its word, confirmed once")
			floorPass(eng)
			asks := len(answerSeatRepairs(t, eng, noCart, false))
			tc.arrive(eng)
			for range 2 {
				ackHeld(eng)
				floorPass(eng)
				asks += len(answerSeatRepairs(t, eng, noCart, false))
			}
			if asks != 0 {
				t.Errorf("a word in flight was asked about %d time(s), want 0", asks)
			}
		})
	}
}

// TestSeatRepair_ADroppedLandingIsHealedWithinThreeHeartbeats: a cart word
// Core sent and the Edge lost is healed with no person: the copy's row (its
// push confirmed by the next heartbeat's ack) shows the difference, the floor
// pass asks once it has stood two acks, and Core's answer puts the seat where
// Core has it, within three heartbeats. The loss is another cart's landing, a
// lift, or a lift and a return of the seat's own cart (refilled), which only
// the copy's stamp shows.
func TestSeatRepair_ADroppedLandingIsHealedWithinThreeHeartbeats(t *testing.T) {
	t.Parallel()
	const a, b = int64(9501), int64(9502)
	const node = "SRH-NODE"
	for _, tc := range []struct {
		name  string
		row   protocol.NodeBinsRow
		core  func(string) *protocol.BinLanded
		cart  int64 // Core's cart, the seat's after the heal
		count int
		told  int64
	}{
		{"another cart's landing", stampedRow(node, b, 1, 7), stampedCartAt(node, b, 1, 40, "PART-SRH", 7), b, 40, 7},
		{"a lift", protocol.NodeBinsRow{Node: node, PlacedSeq: 8}, stampedNoneAt(node, 8), 0, 0, 8},
		{"a lift and a return of the seat's cart", stampedRow(node, a, 2, 9), stampedCartAt(node, a, 2, 60, "PART-SRH", 9),
			a, 60, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := seatRepairEngine(t, protocol.AskSeatRepair)
			_, nodeID, _, _ := emptySeat(t, eng, "SRH", "PART-SRH", 100)
			eng.HandleBinLanded(landing(node, a, 1, 30, "PART-SRH", 5))
			ackHeld(eng)
			healed := 0
			for hb := 1; hb <= 3 && healed == 0; hb++ {
				if hb == 1 {
					testutil.MustNoErr(t, pushBins(eng, tc.row), "the row Core pushed, confirmed by heartbeat 1")
				} else {
					ackHeld(eng)
				}
				floorPass(eng)
				answerSeatRepairs(t, eng, tc.core, false)
				rt := runtimeOf(t, eng, nodeID)
				if cartOf(rt.ActiveBinID) == tc.cart && (tc.cart == 0 || rt.RemainingUOPCached == tc.count) &&
					toldOf(t, eng, nodeID) == tc.told {
					healed = hb
				}
			}
			if healed == 0 {
				rt := runtimeOf(t, eng, nodeID)
				t.Fatalf("after three heartbeats the seat holds cart %d at %d, told %d; want Core's cart %d at %d, told %d",
					cartOf(rt.ActiveBinID), rt.RemainingUOPCached, toldOf(t, eng, nodeID), tc.cart, tc.count, tc.told)
			}
			t.Logf("healed at heartbeat %d", healed)
		})
	}
}

// applyBins is Core's push of rows to eng with no ack after it: pushBins
// without its confirming ack, for a line whose next ack quotes a table that
// has moved on (ackMovedOn).
func applyBins(t *testing.T, eng *Engine, rows ...protocol.NodeBinsRow) {
	t.Helper()
	_, own, ok := eng.binWatchList()
	if !ok {
		t.Fatal("applyBins: the watch list has no digest")
	}
	for i := range rows {
		if rows[i].State == "" {
			rows[i].State = protocol.BinsStateEmpty
			if rows[i].Occupied {
				rows[i].State = protocol.BinsStateOccupied
			}
		}
	}
	snap := protocol.NodeBinsSnapshot{ListDigest: own, Rows: rows, Groups: []protocol.NodeBinsGroup{}}
	var err error
	snap.Digest, err = protocol.NodeBinsDigest(snap)
	testutil.MustNoErr(t, err, "applyBins: digest")
	testutil.MustNoErr(t, eng.ApplyNodeBinsSnapshot(snap), "applyBins: apply")
}

// ackMovedOn is a heartbeat ack from a Core whose bins table changed after the
// push eng holds (on a busy line an order's inbound row, a cart's generation
// or stamp changes between pushes): it quotes a bins digest eng does not
// hold, and every other feed as eng holds it, as ackHeld does.
func ackMovedOn(eng *Engine) {
	feeds := heldFeeds(eng)
	feeds[protocol.FeedBins] = "moved-on:" + feeds[protocol.FeedBins]
	_, own, _ := eng.binWatchList()
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: feeds, Owned: ownedBinWatch(own), Asks: kindsNow(eng)})
}

// TestSeatRepair_OnABusyLineTheSeatsOwnCartConfirms: the heal of
// TestSeatRepair_ADroppedLandingIsHealedWithinThreeHeartbeats, and the guard
// of TestSeatRepair_NoAskOnAWordStillInFlight, on a busy line. Each
// heartbeat's ack quotes a bins table that moved on at another node after the
// push the Edge holds, and Core's next push brings it, so no ack ever confirms
// the whole copy. The seat's own difference stands through each ack, and that
// is what the ask waits for: a lost landing heals within three heartbeats, and
// a word that lands before the second confirmation is not asked about.
//
// Scar: on the sim rig, at about 110 bins pushes a minute against 2 acks, a
// lost landing took 8m31s to heal.
func TestSeatRepair_OnABusyLineTheSeatsOwnCartConfirms(t *testing.T) {
	t.Parallel()
	const a, b, other = int64(9581), int64(9582), int64(9589)
	const node, busy = "SRU-NODE", "SRU-BUSY"
	for _, tc := range []struct {
		name   string
		arrive bool // the landing's word reaches the seat after the first confirmation
	}{
		{"a lost landing heals", false},
		{"a word still in flight is not asked about", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := seatRepairEngine(t, protocol.AskSeatRepair)
			_, nodeID, _, _ := emptySeat(t, eng, "SRU", "PART-SRU", 100)
			eng.HandleBinLanded(landing(node, a, 1, 30, "PART-SRU", 5))
			ackHeld(eng)
			pushes := int64(0)
			push := func() {
				pushes++
				applyBins(t, eng, stampedRow(node, b, 1, 7), occupiedRow(busy, other, pushes))
			}
			push()
			asks, healed := 0, 0
			for hb := 1; hb <= 3 && healed == 0; hb++ {
				ackMovedOn(eng)
				push()
				floorPass(eng)
				asks += len(answerSeatRepairs(t, eng, stampedCartAt(node, b, 1, 40, "PART-SRU", 7), false))
				if tc.arrive && hb == 1 {
					eng.HandleBinLanded(landing(node, b, 1, 40, "PART-SRU", 7))
				}
				if rt := runtimeOf(t, eng, nodeID); !tc.arrive && cartOf(rt.ActiveBinID) == b && rt.RemainingUOPCached == 40 {
					healed = hb
				}
			}
			switch {
			case tc.arrive && asks != 0:
				t.Errorf("a word in flight was asked about %d time(s), want 0", asks)
			case !tc.arrive && healed == 0:
				rt := runtimeOf(t, eng, nodeID)
				t.Fatalf("after three heartbeats on a busy line the seat holds cart %d at %d, want Core's cart %d at 40 "+
					"(asked %d time(s)): no ack quoted the whole copy, so the difference never confirmed", cartOf(rt.ActiveBinID),
					rt.RemainingUOPCached, b, asks)
			case !tc.arrive:
				t.Logf("healed at heartbeat %d", healed)
			}
		})
	}
}

// TestSeatRepair_AnOlderCoresRowHasNoStamp: a new Edge decodes a row from a
// Core older than the stamp (no placed_seq key) as a row with no stamp, and a
// seat holding its cart, whatever its told stamp, is not asked about.
func TestSeatRepair_AnOlderCoresRowHasNoStamp(t *testing.T) {
	t.Parallel()
	const a = int64(9511)
	const node = "SRO-NODE"
	var row protocol.NodeBinsRow
	testutil.MustNoErr(t, json.Unmarshal([]byte(fmt.Sprintf(`{"node":%q,"state":"occupied","occupied":true,"bins":1,`+
		`"bin_id":%d,"bin_label":"AS-BIN","manifest_confirmed":false,"epoch":1,"stocked":true,"partial":false}`, node, a)),
		&row), "decode an older Core's row")
	if row.PlacedSeq != 0 || row.BinID != a {
		t.Fatalf("an older Core's row decodes with stamp %d, cart %d; want no stamp, cart %d", row.PlacedSeq, row.BinID, a)
	}
	eng := seatRepairEngine(t, protocol.AskSeatRepair)
	emptySeat(t, eng, "SRO", "PART-SRO", 100)
	eng.HandleBinLanded(landing(node, a, 1, 30, "PART-SRO", 5))
	ackHeld(eng)
	testutil.MustNoErr(t, pushBins(eng, row), "an older Core's copy")
	asks := 0
	for range 3 {
		floorPass(eng)
		asks += len(answerSeatRepairs(t, eng, noCart, false))
		ackHeld(eng)
	}
	if asks != 0 {
		t.Errorf("a seat holding an older Core's cart asked %d time(s), want 0", asks)
	}
}

// TestSeatRepair_TheCompareAdoptsAHigherGeneration: the copy's generation for
// the cart a seat holds is adopted when it is higher (RefreshEpoch's rule:
// forward only, only while that cart is bound), on the snapshot's apply; the
// count, the cart and the stamps stay. A lower generation, another cart's, or
// one whose row's stamp is above the seat's told stamp (the repair brings it,
// with Core's count) leaves the seat's.
func TestSeatRepair_TheCompareAdoptsAHigherGeneration(t *testing.T) {
	t.Parallel()
	const a, b = int64(9521), int64(9522)
	const node = "SRG-NODE"
	eng := seatRepairEngine(t, protocol.AskSeatRepair)
	_, nodeID, _, _ := emptySeat(t, eng, "SRG", "PART-SRG", 100)
	eng.HandleBinLanded(landing(node, a, 1, 30, "PART-SRG", 5))
	ackHeld(eng)
	for _, step := range []struct {
		what string
		row  protocol.NodeBinsRow
		want int64
	}{
		{"Core's generation 3 of the seat's cart", stampedRow(node, a, 3, 5), 3},
		{"Core's generation 2 of the seat's cart", stampedRow(node, a, 2, 5), 3},
		{"another cart's generation 7", stampedRow(node, b, 7, 5), 3},
		{"generation 4 of the seat's cart, the stamp ahead", stampedRow(node, a, 4, 9), 3},
	} {
		testutil.MustNoErr(t, pushBins(eng, step.row), step.what)
		rt := runtimeOf(t, eng, nodeID)
		if rt.ActiveBinEpoch != step.want || cartOf(rt.ActiveBinID) != a || rt.RemainingUOPCached != 30 ||
			cartOf(rt.PlacedSeq) != 5 || toldOf(t, eng, nodeID) != 5 {
			t.Errorf("%s: the seat holds cart %d at %d, generation %d, placed %d, told %d; want cart %d at 30, "+
				"generation %d, placed 5, told 5", step.what, cartOf(rt.ActiveBinID), rt.RemainingUOPCached,
				rt.ActiveBinEpoch, cartOf(rt.PlacedSeq), toldOf(t, eng, nodeID), a, step.want)
		}
	}
}

// TestSeatRepair_TheCompareAdoptionLogsItsOwnLine: the compare's adoption of a
// higher generation logs as the bins copy's, never in the words of Core's epoch
// refresh, so a person reading the Edge's log can tell the two apart. The seat
// holds A at generation 1; the copy names A at generation 3, at the seat's own
// stamp, so the compare adopts it.
// serial: the stdlib logger (captureLog)
func TestSeatRepair_TheCompareAdoptionLogsItsOwnLine(t *testing.T) {
	const a = int64(9531)
	const node = "SRL-NODE"
	eng := seatRepairEngine(t, protocol.AskSeatRepair)
	emptySeat(t, eng, "SRL", "PART-SRL", 100)
	eng.HandleBinLanded(landing(node, a, 1, 30, "PART-SRL", 5))
	ackHeld(eng)
	buf := captureLog(t)
	testutil.MustNoErr(t, pushBins(eng, stampedRow(node, a, 3, 5)), "Core's generation 3 of the seat's cart")
	got := buf.String()
	want := fmt.Sprintf("seat repair: bins copy: bin %d at node %s adopted epoch 3 (was 1)", a, node)
	if !strings.Contains(got, want) || strings.Contains(got, "bin_epoch_refresh:") {
		t.Errorf("the compare's adoption logged:\n%s\nwant a line %q and none in the epoch refresh's words", got, want)
	}
}

// seatMadeByAClaim is a consume seat a claim save makes on a running style
// (claimSaveMakesASeat), and then its process's claims report, which asks
// about the seat behind it (reportClaims). It returns the process, the style
// and the seat.
func seatMadeByAClaim(t *testing.T, eng *Engine, prefix string) (processID, styleID, nodeID int64) {
	t.Helper()
	processID, styleID, nodeID = claimSaveMakesASeat(t, eng, prefix)
	reportClaims(t, eng, processID)
	return processID, styleID, nodeID
}

// claimSaveMakesASeat is a consume seat a claim save makes on a running style
// (StyleService.UpsertClaim, whose derivation makes it:
// StationService.DeriveSeatsMade), at prefix-NODE, of part PART-prefix, armed
// to reorder at 10 of 40, swapped by two robots, waiting for its process's
// claims report (awaitClaimsReport). It returns the process, the style and the
// seat.
func claimSaveMakesASeat(t *testing.T, eng *Engine, prefix string) (processID, styleID, nodeID int64) {
	t.Helper()
	processID, err := eng.db.CreateProcess(prefix+"-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	styleID, err = eng.db.CreateStyle(prefix+"-STYLE", "", processID)
	testutil.MustNoErr(t, err, "style")
	testutil.MustNoErr(t, eng.db.SetActiveStyle(processID, &styleID), "run the style")
	_, err = eng.styleService.UpsertClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: prefix + "-NODE", Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PART-" + prefix, UOPCapacity: 40,
		ReorderPoint: 10, AutoReorder: domain.Ptr(true),
		InboundSource: "SYN-MARKET", OutboundDestination: "SYN-MARKET",
	})
	testutil.MustNoErr(t, err, "the claim save")
	n, err := eng.db.GetProcessNodeByCoreNodeName(prefix + "-NODE")
	if err != nil || !n.Derived {
		t.Fatalf("fixture: the claim save made no seat at %s-NODE (%v)", prefix, err)
	}
	return processID, styleID, n.ID
}

// reportClaims is processID's claims report as the spec-change loop publishes
// it after a claim write (messaging PlantClaimsPublisher.PublishChanged), its
// hooks wired as cmd/shingoedge/main.go wires them: the report goes into the
// outbox, and then the engine asks about the seats the write made (Sent).
func reportClaims(t *testing.T, eng *Engine, processID int64) {
	t.Helper()
	pub := messaging.NewPlantClaimsPublisher(eng.db, "edge.test", 0)
	pub.Reported, pub.ReportedAll, pub.Sent = eng.ClaimsReported, eng.ClaimsReportedAll, eng.ClaimsSent
	testutil.MustNoErr(t, pub.PublishChanged(processID), "the claims report")
}

// TestSeatRepair_ASeatMadeWhereCoreHoldsACartIsBoundToItAtOnce: a seat just
// made (here by a claim save, asked behind its claims report) asks the seat
// repair with no copy and no heartbeat ack after it, naming no cart; Core's
// answer binds the cart it holds at the node with the stamp of the placement
// that put it there, so the seat's draws are judged from the first. A save
// that makes no seat asks nothing; a Core that does not answer the seat repair
// is asked nothing.
//
// Scar: on the sim a claim save made a seat where Core held a full cart; the
// seat read empty until two heartbeats had confirmed the difference, five
// minutes, its draws charged nothing, and the demand sweep ordered a swap for
// the full cart.
func TestSeatRepair_ASeatMadeWhereCoreHoldsACartIsBoundToItAtOnce(t *testing.T) {
	t.Parallel()
	const cart, stamp = int64(9431), int64(5700)
	for _, kinds := range [][]string{{protocol.AskSeatRepair}, {protocol.AskReseat}} {
		eng := seatRepairEngine(t, kinds...)
		processID, _, nodeID := seatMadeByAClaim(t, eng, "SMC")
		core := stampedCartAt("SMC-NODE", cart, 2, 40, "PART-SMC", stamp)
		asked := answerSeatRepairs(t, eng, core, false)
		if kinds[0] != protocol.AskSeatRepair {
			if len(asked) != 0 {
				t.Errorf("a Core answering %v: the seat just made asked %d seat repair(s), want 0", kinds, len(asked))
			}
			continue
		}
		rt := runtimeOf(t, eng, nodeID)
		if len(asked) != 1 || asked[0].Saw.BinID != 0 || asked[0].Saw.ClosedBinID != 0 ||
			cartOf(rt.ActiveBinID) != cart || toldOf(t, eng, nodeID) != stamp || rt.RemainingUOPCached != 40 {
			t.Fatalf("a seat made where Core holds bin %d placed at %d: %d seat repair(s) asked %+v, and the seat "+
				"holds %d told %d at %d; want one ask naming no cart, and then bin %d told %d at 40, with no ack",
				cart, stamp, len(asked), asked, cartOf(rt.ActiveBinID), toldOf(t, eng, nodeID), rt.RemainingUOPCached,
				cart, stamp)
		}
		eng.deriveSeats(processID)
		reportClaims(t, eng, processID)
		if n := len(answerSeatRepairs(t, eng, core, false)); n != 0 {
			t.Errorf("a save that made no seat asked %d seat repair(s) with its claims report, want 0", n)
		}
	}
}

// TestSeatRepair_AClaimSavesSeatIsAskedBehindItsClaimsReport: a seat a claim
// save makes waits for its process's claims report (awaitClaimsReport), so
// Core takes the claim, and places a cart standing at the node, before it
// answers the seat repair. The save asks nothing, nor does another process's
// report; its own report asks once, behind the report in the outbox, and the
// answer binds Core's cart with its stamp. A report that never comes is swept
// by the second heartbeat ack after the save (claimsWaitDueLocked): the first
// asks nothing, the second asks once, and neither the ack after nor a late
// report asks again.
func TestSeatRepair_AClaimSavesSeatIsAskedBehindItsClaimsReport(t *testing.T) {
	t.Parallel()
	const cart, stamp = int64(9491), int64(5760)
	core := stampedCartAt("SCR-NODE", cart, 2, 40, "PART-SCR", stamp)
	bound := func(t *testing.T, eng *Engine, nodeID int64, asked []protocol.SeatRepairRequest) {
		t.Helper()
		if rt := runtimeOf(t, eng, nodeID); len(asked) != 1 || asked[0].Node != "SCR-NODE" ||
			cartOf(rt.ActiveBinID) != cart || toldOf(t, eng, nodeID) != stamp {
			t.Fatalf("%d seat repair(s) asked %+v, and the seat holds %d told %d; want one ask at SCR-NODE, and "+
				"then bin %d told %d", len(asked), asked, cartOf(rt.ActiveBinID), toldOf(t, eng, nodeID), cart, stamp)
		}
	}
	t.Run("its claims report asks behind it", func(t *testing.T) {
		t.Parallel()
		eng := seatRepairEngine(t, protocol.AskSeatRepair)
		processID, _, nodeID := claimSaveMakesASeat(t, eng, "SCR")
		other, _, _ := claimSaveMakesASeat(t, eng, "SCO")
		if n := len(answerSeatRepairs(t, eng, core, false)); n != 0 {
			t.Fatalf("the claim saves asked %d seat repair(s) before their claims reports, want 0: Core answers "+
				"before it takes the claim, so a cart at the node binds untold", n)
		}
		reportClaims(t, eng, other)
		if asked := answerSeatRepairs(t, eng, core, false); len(asked) != 1 || asked[0].Node != "SCO-NODE" {
			t.Fatalf("another process's claims report asked %+v, want its own seat SCO-NODE only", asked)
		}
		reportClaims(t, eng, processID)
		msgs, err := eng.db.ListPendingOutbox(100)
		testutil.MustNoErr(t, err, "list outbox")
		var order []string
		for _, m := range msgs {
			if m.MsgType == protocol.SubjectPlantClaims || m.MsgType == protocol.SubjectEdgeAsk {
				order = append(order, m.MsgType)
			}
		}
		if !slices.Equal(order, []string{protocol.SubjectPlantClaims, protocol.SubjectPlantClaims, protocol.SubjectEdgeAsk}) {
			t.Fatalf("the outbox after the claims report holds %v, want the two reports and then the ask: the "+
				"outbox drains in id order, so Core takes the claim first", order)
		}
		bound(t, eng, nodeID, answerSeatRepairs(t, eng, core, false))
	})
	t.Run("a report that never comes is asked on the second ack", func(t *testing.T) {
		t.Parallel()
		eng := seatRepairEngine(t, protocol.AskSeatRepair)
		processID, _, nodeID := claimSaveMakesASeat(t, eng, "SCR")
		ack := &protocol.EdgeHeartbeatAck{Asks: []string{protocol.AskSeatRepair}}
		eng.OnCoreAck(ack)
		if n := len(answerSeatRepairs(t, eng, core, false)); n != 0 {
			t.Fatalf("the first ack after the claim save asked %d seat repair(s), want 0: the report may be on "+
				"its way", n)
		}
		eng.OnCoreAck(ack)
		bound(t, eng, nodeID, answerSeatRepairs(t, eng, core, false))
		eng.OnCoreAck(ack)
		reportClaims(t, eng, processID)
		if n := len(answerSeatRepairs(t, eng, core, false)); n != 0 {
			t.Errorf("the ack after the sweep and a late report asked %d seat repair(s), want 0: the wait "+
				"asks once", n)
		}
	})
}

// TestSeatRepair_EveryDoorThatMakesASeatAsksForIt: each write that makes a
// seat (its runtime row with the seat-created row: processes.EnsureRuntimeRow)
// asks the seat repair for it, and the answer binds Core's cart there with its
// stamp. A write that changes a claim at Core asks nothing until its process's
// claims report is out, then asks behind it: a claim save's derivation, a
// screen's new position, a position adopted with no seat row, a position on no
// screen (a position is a claim at Core). A write that changes none asks at
// once: a screen's save that frees a slot a claim names, a changeover's tasks
// (a node it mints and a node with no seat row), a changeover start's tooling
// position.
func TestSeatRepair_EveryDoorThatMakesASeatAsksForIt(t *testing.T) {
	t.Parallel()
	process := func(t *testing.T, eng *Engine) int64 {
		t.Helper()
		id, err := eng.db.CreateProcess("SYN-DOOR-PROC", "", "", "", false)
		testutil.MustNoErr(t, err, "process")
		return id
	}
	// noSeatRow is a process node with no runtime row, as the process-node API
	// (ProcessService.CreateNode) makes one.
	noSeatRow := func(t *testing.T, eng *Engine, processID int64, name string) processes.Node {
		t.Helper()
		id, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: processID, CoreNodeName: name, Code: name,
			Name: name, Sequence: 1, Enabled: true})
		testutil.MustNoErr(t, err, "node "+name)
		n, err := eng.db.GetProcessNode(id)
		testutil.MustNoErr(t, err, "read node "+name)
		return *n
	}
	screen := func(t *testing.T, eng *Engine, processID int64, names ...string) int64 {
		t.Helper()
		id, err := eng.db.CreateOperatorStation(stations.Input{ProcessID: processID, Code: "SYN-SCREEN",
			Name: "SYN-SCREEN", Enabled: true})
		testutil.MustNoErr(t, err, "screen")
		_, err = eng.stationService.SetNodes(id, names)
		testutil.MustNoErr(t, err, "the screen's save")
		return id
	}
	for _, tc := range []struct {
		name string
		// make returns the seats made, sorted, and the process whose claims
		// report they wait for (0: none, they ask at once).
		make func(t *testing.T, eng *Engine) ([]string, int64)
	}{
		{"a claim save", func(t *testing.T, eng *Engine) ([]string, int64) {
			p, _, _ := claimSaveMakesASeat(t, eng, "SDC")
			return []string{"SDC-NODE"}, p
		}},
		{"a screen's new position", func(t *testing.T, eng *Engine) ([]string, int64) {
			p := process(t, eng)
			screen(t, eng, p, "SDS-NODE")
			return []string{"SDS-NODE"}, p
		}},
		{"a position adopted with no seat row", func(t *testing.T, eng *Engine) ([]string, int64) {
			p := process(t, eng)
			noSeatRow(t, eng, p, "SDA-NODE")
			screen(t, eng, p, "SDA-NODE")
			return []string{"SDA-NODE"}, p
		}},
		{"a position on no screen", func(t *testing.T, eng *Engine) ([]string, int64) {
			p := process(t, eng)
			_, err := eng.stationService.SetLoosePositions(p, []string{"SDL-NODE"})
			testutil.MustNoErr(t, err, "the loose positions save")
			return []string{"SDL-NODE"}, p
		}},
		{"a screen's save that frees a slot a claim names", func(t *testing.T, eng *Engine) ([]string, int64) {
			held := process(t, eng)
			id := screen(t, eng, held, "SDF-NODE")
			reportClaims(t, eng, held)
			answerSeatRepairs(t, eng, noCart, false)
			p, err := eng.db.CreateProcess("SDF-PROC", "", "", "", false)
			testutil.MustNoErr(t, err, "the claim's process")
			style, err := eng.db.CreateStyle("SDF-STYLE", "", p)
			testutil.MustNoErr(t, err, "style")
			testutil.MustNoErr(t, eng.db.SetActiveStyle(p, &style), "run the style")
			_, err = eng.styleService.UpsertClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
				StyleID: style, CoreNodeName: "SDF-NODE", Role: protocol.ClaimRoleConsume,
				SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PART-SDF", UOPCapacity: 40,
				InboundSource: "SYN-MARKET", OutboundDestination: "SYN-MARKET",
			})
			testutil.MustNoErr(t, err, "a claim at the screen's position, which seats nothing there")
			reportClaims(t, eng, p)
			if n := len(answerSeatRepairs(t, eng, noCart, false)); n != 0 {
				t.Fatalf("fixture: the claim at another process's position asked %d seat repair(s), want 0", n)
			}
			_, err = eng.stationService.SetNodes(id, nil)
			testutil.MustNoErr(t, err, "the screen's save that frees SDF-NODE")
			return []string{"SDF-NODE"}, 0
		}},
		{"a changeover's tasks", func(t *testing.T, eng *Engine) ([]string, int64) {
			p := process(t, eng)
			from, err := eng.db.CreateStyle("SDO-FROM", "", p)
			testutil.MustNoErr(t, err, "from style")
			to, err := eng.db.CreateStyle("SDO-TO", "", p)
			testutil.MustNoErr(t, err, "to style")
			old := noSeatRow(t, eng, p, "SDO-OLD")
			_, err = eng.changeoverService.Create(p, &from, to, "test", "", []processes.NodeTaskInput{
				{ProcessID: p, CoreNodeName: "SDO-OLD", Situation: "add", State: "waiting"},
				{ProcessID: p, CoreNodeName: "SDO-MINT", Situation: "add", State: "waiting"},
			}, nil, []processes.Node{old})
			testutil.MustNoErr(t, err, "create changeover")
			return []string{"SDO-MINT", "SDO-OLD"}, 0
		}},
		{"a changeover start's tooling position", func(t *testing.T, eng *Engine) ([]string, int64) {
			processID, _, toStyleID := seedMarkedPressScenario(t, eng.db)
			eng.wireEventHandlers()
			coreNeverAnswers(t, eng)
			answerChangeovers(eng)
			_, err := eng.StartProcessChangeover(processID, toStyleID, "test", "")
			testutil.MustNoErr(t, err, "start changeover")
			return []string{"PRESS-A", "PRESS-B"}, 0
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := seatRepairEngine(t, protocol.AskSeatRepair)
			made, report := tc.make(t, eng)
			carts := map[string]int64{}
			for i, n := range made {
				carts[n] = 9441 + int64(i)
			}
			stampOf := func(cart int64) int64 { return cart - 9441 + 5701 }
			core := func(n string) *protocol.BinLanded {
				c, ok := carts[n]
				if !ok {
					return nil
				}
				return &protocol.BinLanded{BinID: c, CoreNodeName: n, Count: 40, Epoch: 2, PlacedSeq: stampOf(c)}
			}
			if report != 0 {
				if early := answerSeatRepairs(t, eng, core, false); len(early) != 0 {
					t.Fatalf("the write asked %d seat repair(s) before its claims report, want 0: Core answers "+
						"before it takes the claim, so a cart at the node binds untold", len(early))
				}
				reportClaims(t, eng, report)
			}
			var asked []string
			for _, r := range answerSeatRepairs(t, eng, core, false) {
				asked = append(asked, r.Node)
			}
			slices.Sort(asked)
			if !slices.Equal(asked, made) {
				t.Fatalf("the seat repair was asked for %v, want %v: each seat made, at once or behind its "+
					"claims report", asked, made)
			}
			for _, n := range made {
				node, err := eng.db.GetProcessNodeByCoreNodeName(n)
				testutil.MustNoErr(t, err, "seat "+n)
				if cart, told := cartOf(runtimeOf(t, eng, node.ID).ActiveBinID), toldOf(t, eng, node.ID); cart != carts[n] ||
					told != stampOf(carts[n]) {
					t.Errorf("seat %s holds %d told %d, want Core's bin %d told %d", n, cart, told, carts[n],
						stampOf(carts[n]))
				}
			}
		})
	}
}

// TestSeatRepair_ASeatMadeBeforeTheFirstAckAsksOnIt: boot's seat pass
// (StationService.DeriveAllSeats) runs before Core's first heartbeat ack names
// the kinds Core answers, so a seat it makes is owed to that ack: the first
// ack naming the seat repair asks for it once, naming no cart, and the answer
// binds Core's cart with its stamp; an older Core's ack asks nothing, nor does
// a seat a landing told a stamp before the ack, nor the second ack.
func TestSeatRepair_ASeatMadeBeforeTheFirstAckAsksOnIt(t *testing.T) {
	t.Parallel()
	const cart, stamp = int64(9451), int64(5710)
	for _, tc := range []struct {
		name   string
		kinds  []string
		landed bool // a landing binds the cart at the seat, with its stamp, before the ack
		want   int
	}{
		{"the first ack naming the seat repair asks", []string{protocol.AskSeatRepair}, false, 1},
		{"an older Core is asked nothing", []string{protocol.AskReseat}, false, 0},
		{"a seat told a stamp before the ack is asked nothing", []string{protocol.AskSeatRepair}, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := testEngine(t, testEngineDB(t))
			beforeAnyAck(eng)
			processID, err := eng.db.CreateProcess("SMB-PROC", "", "", "", false)
			testutil.MustNoErr(t, err, "process")
			styleID, err := eng.db.CreateStyle("SMB-STYLE", "", processID)
			testutil.MustNoErr(t, err, "style")
			testutil.MustNoErr(t, eng.db.SetActiveStyle(processID, &styleID), "run the style")
			_, err = eng.db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
				StyleID: styleID, CoreNodeName: "SMB-NODE", Role: protocol.ClaimRoleConsume,
				SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PART-SMB", UOPCapacity: 40,
				InboundSource: "SYN-MARKET", OutboundDestination: "SYN-MARKET",
			})
			testutil.MustNoErr(t, err, "a claim from before this build, with no seat")
			eng.stationService.DeriveAllSeats()
			node, err := eng.db.GetProcessNodeByCoreNodeName("SMB-NODE")
			testutil.MustNoErr(t, err, "the seat boot's pass made")
			core := stampedCartAt("SMB-NODE", cart, 2, 40, "PART-SMB", stamp)
			if n := len(answerSeatRepairs(t, eng, core, false)); n != 0 {
				t.Fatalf("before any ack: %d seat repair(s) asked, want 0 (Core's kinds are not known)", n)
			}
			if tc.landed {
				eng.HandleBinLanded(landing("SMB-NODE", cart, 2, 40, "PART-SMB", stamp))
			}
			ack := &protocol.EdgeHeartbeatAck{Asks: tc.kinds}
			eng.OnCoreAck(ack)
			asked := answerSeatRepairs(t, eng, core, false)
			if len(asked) != tc.want {
				t.Fatalf("the first ack, naming %v: %d seat repair(s) asked, want %d", tc.kinds, len(asked), tc.want)
			}
			if got, told := cartOf(runtimeOf(t, eng, node.ID).ActiveBinID), toldOf(t, eng, node.ID); tc.want == 1 &&
				(asked[0].Saw.BinID != 0 || got != cart || told != stamp) {
				t.Errorf("the ask named cart %d and the seat holds %d told %d, want none and then %d told %d",
					asked[0].Saw.BinID, got, told, cart, stamp)
			}
			eng.OnCoreAck(ack)
			if n := len(answerSeatRepairs(t, eng, core, false)); n != 0 {
				t.Errorf("the second ack asked %d seat repair(s), want 0: the ask owed to the first ack goes once", n)
			}
		})
	}
}

// TestSeatRepair_ADrawAfterAMadeSeatsBindChargesTheCart: a stroke counted at
// a seat a claim save made where Core holds a cart, after the seat repair's
// answer and with no heartbeat ack, draws from that cart: the seat's count
// moves, and the draw row names the cart and carries the told stamp the
// repair's landing brought, which Core judges a draw by (DESIGN M6) and
// charges the cart on.
func TestSeatRepair_ADrawAfterAMadeSeatsBindChargesTheCart(t *testing.T) {
	t.Parallel()
	const cart, stamp = int64(9461), int64(5720)
	eng := seatRepairEngine(t, protocol.AskSeatRepair)
	processID, styleID, nodeID := seatMadeByAClaim(t, eng, "SMD")
	answerSeatRepairs(t, eng, stampedCartAt("SMD-NODE", cart, 2, 40, "PART-SMD", stamp), false)
	countStrokes(eng, CounterDeltaEvent{ProcessID: processID, StyleID: styleID, Delta: 1})
	var d stationlog.Draw
	lastOf(t, eng.db, stationlog.KindDraw, &d)
	told := int64(-1)
	if d.Told != nil {
		told = *d.Told
	}
	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; d.Seat != nodeID || d.Cart != cart || told != stamp || got != 39 {
		t.Errorf("a stroke at the seat made where Core holds bin %d: the draw at seat %d names cart %d told %d, and "+
			"the seat reads %d; want seat %d, cart %d told %d, and 39", cart, d.Seat, d.Cart, told, got, nodeID, cart,
			stamp)
	}
}

// TestSeatRepair_AMadeSeatsExpiredAskIsOwedToTheNextAck: a seat just made
// asks the seat repair at once (askMadeSeats); an ask Core does not hear in its
// life (protocol.AskTTL), forgotten by the Edge unanswered or answered expired
// by Core, is owed to Core's next heartbeat ack, as a seat made before the
// first ack is: that ack asks again, naming no cart, and the answer binds
// Core's cart with its stamp. An ack while the ask is out asks nothing, nor
// does one after a landing told the seat a stamp, nor the ack after the answer.
//
// Scar: an expired ask about a seat just made was forgotten and left to the
// floor pass, which asks only where Core's cart differs from the seat's.
func TestSeatRepair_AMadeSeatsExpiredAskIsOwedToTheNextAck(t *testing.T) {
	t.Parallel()
	const cart, stamp = int64(9481), int64(5740)
	for _, tc := range []struct {
		name    string
		expired bool // Core answers the ask expired; otherwise the Edge forgets it, unanswered
		landed  bool // a landing binds the cart at the seat, with its stamp, before the next ack
		want    int
	}{
		{"an ask forgotten unanswered is asked on the next ack", false, false, 1},
		{"an ask Core answered expired is asked on the next ack", true, false, 1},
		{"a seat a landing told a stamp since is asked nothing", false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := seatRepairEngine(t, protocol.AskSeatRepair)
			_, _, nodeID := seatMadeByAClaim(t, eng, "SMX")
			// The made seat's ask leaves the outbox and Core does not hear it.
			msgs, err := eng.db.ListPendingOutbox(100)
			testutil.MustNoErr(t, err, "list outbox")
			var sent []protocol.Envelope
			for _, m := range msgs {
				if m.MsgType != protocol.SubjectEdgeAsk {
					continue
				}
				var env protocol.Envelope
				testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "decode ask envelope")
				sent = append(sent, env)
				testutil.MustNoErr(t, eng.db.AckOutbox(m.ID), "the ask leaves")
			}
			if len(sent) != 1 {
				t.Fatalf("fixture: the seat made sent %d ask(s), want 1", len(sent))
			}
			ack := &protocol.EdgeHeartbeatAck{Asks: []string{protocol.AskSeatRepair}}
			core := stampedCartAt("SMX-NODE", cart, 2, 40, "PART-SMX", stamp)
			eng.OnCoreAck(ack)
			if n := len(answerSeatRepairs(t, eng, core, false)); n != 0 {
				t.Fatalf("an ack while the made seat's ask is out: %d seat repair(s) asked, want 0", n)
			}
			if tc.expired {
				eng.HandleEdgeAnswer(answerTo(&sent[0]), &protocol.EdgeAnswer{Kind: protocol.AskSeatRepair,
					Status: protocol.AnswerExpired, Sentence: "the request reached Core too late — nothing was done"})
			} else {
				eng.asks.mu.Lock()
				for _, p := range eng.asks.pending {
					p.expires = time.Now().Add(-time.Hour) // past its forget time
				}
				eng.asks.mu.Unlock()
			}
			if tc.landed {
				eng.HandleBinLanded(landing("SMX-NODE", cart, 2, 40, "PART-SMX", stamp))
			}
			eng.OnCoreAck(ack)
			asked := answerSeatRepairs(t, eng, core, false)
			if len(asked) != tc.want {
				t.Fatalf("the next ack after the made seat's ask expired: %d seat repair(s) asked, want %d", len(asked),
					tc.want)
			}
			if got, told := cartOf(runtimeOf(t, eng, nodeID).ActiveBinID), toldOf(t, eng, nodeID); got != cart ||
				told != stamp || (tc.want == 1 && asked[0].Saw.BinID != 0) {
				t.Errorf("the seat holds %d told %d, want Core's bin %d told %d, asked naming no cart", got, told, cart,
					stamp)
			}
			eng.OnCoreAck(ack)
			if n := len(answerSeatRepairs(t, eng, core, false)); n != 0 {
				t.Errorf("the ack after the answer asked %d seat repair(s), want 0: the owed ask goes once", n)
			}
		})
	}
}

// TestSeatRepair_SeatsPastTheCapStayOwedToTheNextAck: the seats an ask
// pass's cap (seatRepairAskCap) leaves, of those owed to an ack or just made,
// are owed to Core's next heartbeat ack, not dropped: n seats just made, owed
// to the first ack (boot's seat pass) or asked behind their claims report (one
// screen save, Core answering), are each asked once within ceil(n/cap) passes,
// at most cap a pass, and then hold Core's cart with its stamp.
func TestSeatRepair_SeatsPastTheCapStayOwedToTheNextAck(t *testing.T) {
	t.Parallel()
	const stamp = int64(5750)
	for _, tc := range []struct {
		name string
		n    int
		boot bool // boot's seat pass makes them before the first ack; otherwise a screen's save and its report
	}{
		{"45 seats boot's pass made, owed to the first ack", 45, true},
		{"25 positions one screen save made, asked behind its claims report", 25, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng := testEngine(t, testEngineDB(t))
			lastRunsWord(t, eng, protocol.AskSeatRepair)
			if !tc.boot {
				eng.setAskKinds([]string{protocol.AskSeatRepair})
			}
			processID, err := eng.db.CreateProcess("SCP-PROC", "", "", "", false)
			testutil.MustNoErr(t, err, "process")
			names := make([]string, tc.n)
			carts := map[string]int64{}
			for i := range names {
				names[i] = fmt.Sprintf("SCP-NODE-%02d", i+1)
				carts[names[i]] = 9500 + int64(i)
			}
			if tc.boot {
				styleID, err := eng.db.CreateStyle("SCP-STYLE", "", processID)
				testutil.MustNoErr(t, err, "style")
				testutil.MustNoErr(t, eng.db.SetActiveStyle(processID, &styleID), "run the style")
				for _, n := range names {
					_, err = eng.db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
						StyleID: styleID, CoreNodeName: n, Role: protocol.ClaimRoleConsume,
						SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PART-SCP", UOPCapacity: 40,
						InboundSource: "SYN-MARKET", OutboundDestination: "SYN-MARKET",
					})
					testutil.MustNoErr(t, err, "a claim from before this build, with no seat")
				}
				eng.stationService.DeriveAllSeats()
			} else {
				id, err := eng.db.CreateOperatorStation(stations.Input{ProcessID: processID, Code: "SYN-SCREEN",
					Name: "SYN-SCREEN", Enabled: true})
				testutil.MustNoErr(t, err, "screen")
				_, err = eng.stationService.SetNodes(id, names)
				testutil.MustNoErr(t, err, "the screen's save")
				reportClaims(t, eng, processID)
			}
			core := func(n string) *protocol.BinLanded {
				return &protocol.BinLanded{BinID: carts[n], CoreNodeName: n, Count: 40, Epoch: 2,
					PayloadCode: "PART-SCP", PayloadKnown: true, PlacedSeq: stamp}
			}
			ack := &protocol.EdgeHeartbeatAck{Asks: []string{protocol.AskSeatRepair}}
			passes := (tc.n + seatRepairAskCap - 1) / seatRepairAskCap
			asked := map[string]int{}
			for pass := 1; pass <= passes+1; pass++ {
				if tc.boot || pass > 1 {
					eng.OnCoreAck(ack)
				}
				got := answerSeatRepairs(t, eng, core, false)
				if len(got) > seatRepairAskCap || (pass > passes && len(got) != 0) {
					t.Errorf("pass %d of %d asked %d seat repair(s), want at most %d, and none after the last",
						pass, passes, len(got), seatRepairAskCap)
				}
				for _, r := range got {
					asked[r.Node]++
				}
			}
			var lost []string
			for _, n := range names {
				node, err := eng.db.GetProcessNodeByCoreNodeName(n)
				testutil.MustNoErr(t, err, "seat "+n)
				if asked[n] != 1 || cartOf(runtimeOf(t, eng, node.ID).ActiveBinID) != carts[n] ||
					toldOf(t, eng, node.ID) != stamp {
					lost = append(lost, fmt.Sprintf("%s (asked %d)", n, asked[n]))
				}
			}
			if len(lost) > 0 {
				t.Errorf("of %d seats made, %d were not asked once and bound to Core's cart within %d pass(es): %v",
					tc.n, len(lost), passes, lost)
			}
		})
	}
}
