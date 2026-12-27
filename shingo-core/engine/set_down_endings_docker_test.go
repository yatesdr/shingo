//go:build docker

package engine

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// endingRig is one order whose robot has lifted its bin at END-SRC, going to
// END-LINE through a wait at END-STG, read by the watch as a plant's robot is.
type endingRig struct {
	t     *testing.T
	db    *store.DB
	eng   *Engine
	bin   int64
	order *orders.Order
	// hand is the robot a person drives: the order's own unless a test says.
	hand string
}

const endingRobot = "AMR-END"

// newEndingRig leaves the order queued with its bin on END-SRC, or lifted.
func newEndingRig(t *testing.T, lifted bool) *endingRig {
	t.Helper()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())
	var src int64
	for _, name := range []string{"END-SRC", "END-STG", "END-LINE", "END-SPOT", "END-OTHER"} {
		n := &nodes.Node{Name: name, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(n), "node "+name)
		if name == "END-SRC" {
			src = n.ID
		}
	}
	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID, o.Status = "ending", "edge.end", protocol.StatusQueued
		o.SourceNode, o.DeliveryNode, o.ProcessNode, o.Coordinated = "END-SRC", "END-LINE", "END-LINE", true
		o.StepsJSON = `[{"action":"pickup","node":"END-SRC"},{"action":"dropoff","node":"END-STG"},` +
			`{"action":"wait","node":"END-STG"},{"action":"pickup","node":"END-STG"},{"action":"dropoff","node":"END-LINE"}]`
	})
	b := testdb.CreateBinAtNode(t, db, sd.Payload.Code, src, "END-BIN")
	testdb.SeedCartRow(t, db, o.ID, b.ID, 0, 1)
	testdb.SeedCartRow(t, db, o.ID, b.ID, 3, 4)
	testdb.ClaimBinForTest(t, db, b.ID, o.ID)
	r := &endingRig{t: t, db: db, eng: eng, bin: b.ID, order: o, hand: endingRobot}
	if lifted {
		_, err := db.Exec(`UPDATE orders SET status='in_transit', robot_id=$1, vendor_order_id='v-ending',
			block_actions='{"lift":"pickup","park":"dropoff"}' WHERE id=$2`, endingRobot, o.ID)
		testutil.MustNoErr(t, err, "the order under way")
		r.block("lift", "END-SRC", "JackLoad")
		r.reads(loadedDispatchable(endingRobot), true)
	}
	r.reread()
	return r
}

func (r *endingRig) reread() {
	r.t.Helper()
	o, err := r.db.GetOrder(r.order.ID)
	testutil.MustNoErr(r.t, err, "re-read the order")
	r.order = o
}

// block is the fleet reporting one finished block of the order.
func (r *endingRig) block(id, at, task string) {
	r.eng.handleBlockCompleted(BlockCompletedEvent{OrderID: r.order.ID, VendorOrderID: "v-ending", BlockID: id, Location: at, BinTask: task})
}

// reads is one poll: the robot's reading, then the watch.
func (r *endingRig) reads(s fleet.RobotStatus, busy bool) {
	s.Busy = busy
	cacheRobot(r.eng, s)
	r.eng.watchDecks()
}

// setsDown is the deck going down with the robot standing at a point.
func (r *endingRig) setsDown(at string) { r.reads(atPoint(endingRobot, at, 4, 5), true) }

func (r *endingRig) cancel(o *orders.Order) {
	r.eng.dispatcher.Lifecycle().CancelOrder(o, o.Requester(), "cancelled by operator",
		dispatch.CancelCause{Code: protocol.TermOperatorCancelled, Actor: "tester"})
	r.eng.after.settle()
}

func (r *endingRig) fail() {
	r.t.Helper()
	testutil.MustNoErr(r.t, r.eng.dispatcher.Lifecycle().Fail(r.order, r.order.Requester(), "fleet_failed", "the robot faulted"), "fail")
	r.eng.after.settle()
}

// finishes is the fleet reporting an order FINISHED.
func (r *endingRig) finishes(o *orders.Order) {
	r.eng.handleVendorStatusChange(OrderStatusChangedEvent{OrderID: o.ID, VendorOrderID: o.VendorOrderID,
		OldStatus: "RUNNING", NewStatus: "FINISHED", RobotID: endingRobot})
	r.eng.after.settle()
}

// tripHome cancels the order with the bin on the deck, and is the return the
// watch then orders.
func (r *endingRig) tripHome() *orders.Order {
	r.t.Helper()
	r.cancel(r.order)
	r.reads(loadedDispatchable(endingRobot), false)
	return theReturn(r.t, r.db, r.bin)
}

// TestSetDown_EveryEndingBooksWhereTheRobotPutTheBin: when a robot sets a bin
// down, Core books where, whatever ended the order and whoever drove; a
// finished order's bin is booked at its drop. sent is where a robot is sent
// with it afterwards, "" for none.
// cost: 14 leaves, an ending each, each its own database: where a bin is booked is what the engine and the store write between them.
func TestSetDown_EveryEndingBooksWhereTheRobotPutTheBin(t *testing.T) {
	t.Parallel()
	const onDeck = "_ROBOT:" + endingRobot
	noPlace := atPoint(endingRobot, "", 0, 0)
	byHand := func(r *endingRig, from string) {
		r.lifts(from)
		r.putsDown("END-OTHER")
		r.eng.sweepStrandedBins()
	}
	cases := []struct {
		name  string
		steps func(r *endingRig)
		want  string // where the bin is booked
		note  string // what its note says, "" for none
		sent  string
	}{
		{"delivered", func(r *endingRig) {
			r.setsDown("END-LINE")
			r.finishes(r.order)
		}, "END-LINE", "", ""},
		{"cancelled, set down on a spot", func(r *endingRig) {
			r.setsDown("END-SPOT")
			r.cancel(r.order)
		}, "END-SPOT", "", ""},
		{"cancelled, set down at its wait", func(r *endingRig) {
			r.block("park", "END-STG", "JackUnload")
			r.setsDown("END-STG")
			r.cancel(r.order)
		}, "END-STG", "", "END-SRC"},
		{"cancelled on the deck", func(r *endingRig) {
			r.tripHome()
		}, onDeck, "", "END-SRC"},
		{"failed, set down on a spot", func(r *endingRig) {
			r.setsDown("END-SPOT")
			r.fail()
		}, "END-SPOT", "", ""},
		{"failed on the deck", func(r *endingRig) {
			r.fail()
			r.reads(loadedDispatchable(endingRobot), false)
		}, onDeck, "", "END-SRC"},
		{"a trip home, done", func(r *endingRig) {
			ret := r.tripHome()
			r.setsDown("END-SRC")
			r.finishes(ret)
		}, "END-SRC", "", "END-SRC"},
		{"a trip home, cancelled and set down on a spot", func(r *endingRig) {
			ret := r.tripHome()
			r.setsDown("END-SPOT")
			r.cancel(ret)
			r.eng.watchDecks()
		}, "END-SPOT", "", "END-SRC"},
		{"a restart on a spot", func(r *endingRig) {
			r.reads(noPlace, false)
			r.cancel(r.order)
			r.reads(atPoint(endingRobot, "END-SPOT", 4, 5), false)
			r.eng.sweepStrandedBins()
		}, "END-SPOT", "", ""},
		{"a restart between spots", func(r *endingRig) {
			r.reads(noPlace, false)
			r.cancel(r.order)
			r.reads(atPoint(endingRobot, "", 4, 5), false)
			r.eng.sweepStrandedBins()
		}, "_TRANSIT", "x=4.00 y=5.00", ""},
		{"a person drives the robot carrying it, then a cancel", func(r *endingRig) {
			r.putsDown("END-OTHER")
			r.cancel(r.order)
		}, "END-OTHER", "", ""},
		{"a person lifts it at its order's wait", func(r *endingRig) {
			r.block("park", "END-STG", "JackUnload")
			r.setsDown("END-STG")
			byHand(r, "END-STG")
		}, "END-OTHER", "", ""},
		{"a person lifts it with no order", func(r *endingRig) {
			r.setsDown("END-LINE")
			r.finishes(r.order)
			byHand(r, "END-LINE")
		}, "END-OTHER", "", ""},
	}
	check := func(t *testing.T, r *endingRig, want, note, sent string) {
		t.Helper()
		got := binNote(t, r.db, r.bin)
		if at := binNodeName(t, r.db, r.bin); at != want {
			t.Errorf("the bin is booked at %q (note %q), want %q", at, got, want)
		}
		if (note == "") != (got == "") || !strings.Contains(got, note) {
			t.Errorf("note %q, want it to say %q", got, note)
		}
		ords, err := r.db.ListOrdersByBin(r.bin, 20)
		testutil.MustNoErr(t, err, "the bin's orders")
		to := ""
		for _, o := range ords {
			if o.ID != r.order.ID {
				to += o.DeliveryNode
			}
		}
		if to != sent {
			t.Errorf("a robot was sent with it to %q, want %q", to, sent)
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newEndingRig(t, true)
			tc.steps(r)
			check(t, r, tc.want, tc.note, tc.sent)
		})
	}
	t.Run("skipped before the lift", func(t *testing.T) {
		t.Parallel()
		r := newEndingRig(t, false)
		testutil.MustNoErr(t, r.eng.dispatcher.Lifecycle().Skip(r.order, r.order.Requester(), "no_work", "the work was never needed"), "skip")
		r.eng.after.settle()
		check(t, r, "END-SRC", "", "")
	})
}
