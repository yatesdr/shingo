//go:build docker

package engine

import (
	"slices"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// hold_spot_docker_test.go: a robot that is to stand on a spot with a bin on it,
// and whatever else wants that spot.

// holdRig is a line with a spot its robot holds at, on a fleet that can refuse.
type holdRig struct {
	t     *testing.T
	eng   *Engine
	db    *store.DB
	fleet *testdb.MockTrackingBackend
	part  string
	at    map[string]*nodes.Node
}

func newHoldRig(t *testing.T) *holdRig {
	t.Helper()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	r := &holdRig{t: t, db: db, fleet: testdb.NewTrackingBackend(), part: sd.Payload.Code, at: map[string]*nodes.Node{}}
	r.eng = newTestEngine(t, db, r.fleet)
	for _, name := range []string{"LINE", "LINE-2", "SPOT", "STG", "OUT", "OUT-2", "MKT", "MKT-2", "MKT-3"} {
		r.at[name] = &nodes.Node{Name: name, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(r.at[name]), "node "+name)
	}
	return r
}

// stand puts a bin of the line's part at each node, labelled by it.
func (r *holdRig) stand(names ...string) {
	r.t.Helper()
	for _, name := range names {
		testdb.CreateBinAtNode(r.t, r.db, r.part, r.at[name].ID, "AT-"+name)
	}
}

func (r *holdRig) order(uuid string) *orders.Order {
	r.t.Helper()
	return testdb.RequireOrder(r.t, r.db, uuid)
}

// trip sends an order of steps for the line, and refill a plain retrieve to the
// spot, as a station older than spare.keep sends it.
func (r *holdRig) trip(uuid, line string, steps []protocol.ComplexOrderStep) {
	r.t.Helper()
	r.eng.Dispatcher().HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{OrderUUID: uuid,
		PayloadCode: r.part, Quantity: 1, ProcessNode: line, Steps: steps})
	r.eng.RunFulfillmentScan()
}

func (r *holdRig) refill(uuid, from string) {
	r.t.Helper()
	r.eng.Dispatcher().HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: uuid, OrderType: dispatch.OrderTypeRetrieve,
		PayloadCode: r.part, SourceNode: from, DeliveryNode: "SPOT", Quantity: 1})
	r.eng.RunFulfillmentScan()
}

// went fails unless the order has a robot; waits, unless it has none and waits
// under one of causes.
func (r *holdRig) went(uuid, when string) *orders.Order {
	r.t.Helper()
	o := r.order(uuid)
	if o.VendorOrderID == "" {
		r.t.Fatalf("%s: %s did not go: %s under %q (%s)", when, uuid, o.Status, o.QueueCause, o.QueueReason)
	}
	return o
}

func (r *holdRig) waits(uuid, when string, causes ...dispatch.QueueCause) {
	r.t.Helper()
	o := r.order(uuid)
	if o.VendorOrderID != "" || !slices.Contains(causes, dispatch.QueueCause(o.QueueCause)) {
		r.t.Fatalf("%s: %s is %s, robot %q, under %q (%s), want it waiting under %v", when, uuid, o.Status, o.VendorOrderID, o.QueueCause,
			o.QueueReason, causes)
	}
}

// leaves releases the order's robot from its last wait: it drives off the spot.
func (r *holdRig) leaves(uuid string) {
	r.t.Helper()
	o, waits := r.order(uuid), 0
	for _, s := range domain.OrderPlan(o) {
		if s.Action == protocol.ActionWait {
			waits++
		}
	}
	testutil.MustNoErr(r.t, r.db.UpdateOrderWaitIndex(o.ID, o.WaitIndex, waits), "release "+uuid)
	r.eng.RunFulfillmentScan()
}

// lands sets the refill's bin down on the spot and ends the order.
func (r *holdRig) lands(uuid string) {
	r.t.Helper()
	o := r.order(uuid)
	_, err := r.eng.BinService().ApplyMultiBinArrival(o.ID, []orders.BinArrivalInstruction{{BinID: *testdb.OnlyCart(r.t, o), ToNodeID: r.at["SPOT"].ID}})
	testutil.MustNoErr(r.t, err, "the bin of "+uuid)
	_, err = r.db.TerminalizeOrder(o.ID, protocol.StatusConfirmed, "delivered")
	testutil.MustNoErr(r.t, err, "the end of "+uuid)
	r.eng.RunFulfillmentScan()
}

// cleared is a person moving what stands on the spot out of the way.
func (r *holdRig) cleared() {
	r.t.Helper()
	standing, err := r.db.ListBinsByNode(r.at["SPOT"].ID)
	testutil.MustNoErr(r.t, err, "what stands on the spot")
	for _, b := range standing {
		_, err := r.eng.BinService().MoveByHand(b, r.at["OUT-2"].ID)
		testutil.MustNoErr(r.t, err, "take it off the spot")
	}
	r.eng.RunFulfillmentScan()
}

// lifts is where the order's plan lifts, in its order.
func (r *holdRig) lifts(uuid string) (at []string) {
	for _, s := range domain.OrderPlan(r.order(uuid)) {
		if s.Action == protocol.ActionPickup {
			at = append(at, s.Node)
		}
	}
	return at
}

func holdStep(action, node string, takes protocol.Takes) protocol.ComplexOrderStep {
	return protocol.ComplexOrderStep{Action: action, Node: node, Takes: takes}
}

// spareFetch is a line's fetch of its new bin from the market, or from the spot
// where that keeps one.
func spareFetch(from string) protocol.ComplexOrderStep {
	return protocol.ComplexOrderStep{Action: protocol.ActionPickup, Node: from, Takes: protocol.TakesNew, SpareNode: "SPOT"}
}

// toolTrip is a tool change's one trip at line (the Edge's toolChangeTrip): the old
// bin out, then the new one fetched, held at the spot and set down.
func toolTrip(line, out, from string) []protocol.ComplexOrderStep {
	return []protocol.ComplexOrderStep{holdStep(protocol.ActionPickup, line, protocol.TakesOld), pinDrop(out),
		spareFetch(from), pinStationWait("SPOT"), pinDrop(line)}
}

// outAndBack is a carried-over position's trip (the Edge's setCarryoverRoundTrip):
// its bin set down at the spot, undeclared, and brought back.
func outAndBack(line string) []protocol.ComplexOrderStep {
	return []protocol.ComplexOrderStep{holdStep(protocol.ActionPickup, line, protocol.TakesOld), pinDrop("SPOT"),
		pinStationWait("SPOT"), holdStep(protocol.ActionPickup, "SPOT", protocol.TakesOwn), pinDrop(line)}
}

// holdingTrips is each plan whose robot stands at SPOT with a bin on it: one for
// each of the Edge's three builders, and one no builder makes, which names no
// kept spot.
func holdingTrips() map[string][]protocol.ComplexOrderStep {
	return map[string][]protocol.ComplexOrderStep{
		"bringAndHold": toolTrip("LINE", "OUT", "MKT"),
		"holdInbound":  {spareFetch("MKT"), pinStationWait("SPOT"), pinDrop("LINE")},
		"holdComplexInbound": {spareFetch("MKT"), {Action: protocol.ActionDropoff, Node: "STG", ExclusiveSlot: true}, pinStationWait("STG"),
			holdStep(protocol.ActionPickup, "STG", protocol.TakesOwn), pinStationWait("SPOT"), pinDrop("LINE")},
		"made up": {holdStep(protocol.ActionPickup, "MKT-3", protocol.TakesNew), pinDrop("LINE-2"),
			holdStep(protocol.ActionPickup, "MKT", protocol.TakesNew), pinStationWait("SPOT"), pinDrop("LINE")},
	}
}

// TestHold_TheRobotAndARefillTakeTurnsAtTheSpot: a robot that is to stand on a spot
// with a bin on it and a refill of that spot, stock for both. Whichever is sent
// first, the other waits until the spot is free, and then goes: the refill once the
// robot has driven off; the trip once the refill's bin stands there, which it takes
// where its fetch names the spot, or once that bin is gone.
// cost: 8 leaves, each its own cloned database: the gate counts orders in SQL.
func TestHold_TheRobotAndARefillTakeTurnsAtTheSpot(t *testing.T) {
	t.Parallel()
	for name, steps := range holdingTrips() {
		t.Run(name+"/the trip first", func(t *testing.T) {
			t.Parallel()
			r := newHoldRig(t)
			r.stand("LINE", "MKT", "MKT-2", "MKT-3")
			r.trip("trip", "LINE", steps)
			o := r.went("trip", "alone")
			r.refill("refill", "MKT-2")
			r.waits("refill", "the robot is on its way", dispatch.CauseDropoffInflight)
			at := slices.IndexFunc(domain.OrderPlan(o), func(s domain.PlanStep) bool { return s.Action == protocol.ActionWait && s.Node == "SPOT" })
			testutil.MustNoErr(t, r.db.AdvanceOrderStepsDone(o.ID, at+1), "the robot is there")
			r.eng.RunFulfillmentScan()
			r.waits("refill", "the robot stands there", dispatch.CauseDropoffInflight)
			r.leaves("trip")
			r.went("refill", "the robot has driven off")
		})
		t.Run(name+"/the refill first", func(t *testing.T) {
			t.Parallel()
			r := newHoldRig(t)
			r.stand("LINE", "MKT", "MKT-2", "MKT-3")
			r.refill("refill", "MKT-2")
			r.went("refill", "alone")
			r.trip("trip", "LINE", steps)
			r.waits("trip", "a bin is on its way there", dispatch.CauseHoldingForOutside, dispatch.CauseDropoffInflight)
			r.lands("refill")
			if name == "made up" {
				r.waits("trip", "a bin stands there", dispatch.CauseDropoffOccupied)
				r.cleared()
				r.went("trip", "the bin is gone")
				return
			}
			r.went("trip", "the bin stands there")
			if got := r.lifts("trip"); !slices.Contains(got, "SPOT") || slices.Contains(got, "MKT") {
				t.Errorf("it lifts at %v, want its new bin off SPOT", got)
			}
		})
	}
}

// TestHold_TwoOrdersSentBackToTheQueueGoOneAtATime: the fleet refused both, so
// neither holds the spot. When it takes orders again one goes, and the other once
// the first is done there.
func TestHold_TwoOrdersSentBackToTheQueueGoOneAtATime(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"trip", "refill"} {
		t.Run(first+" first", func(t *testing.T) {
			t.Parallel()
			r := newHoldRig(t)
			r.stand("LINE", "MKT", "MKT-2")
			send := map[string]func(){"trip": func() { r.trip("trip", "LINE", toolTrip("LINE", "OUT", "MKT")) },
				"refill": func() { r.refill("refill", "MKT-2") }}
			second := map[string]string{"trip": "refill", "refill": "trip"}[first]
			r.fleet.SetFail(true)
			send[first]()
			send[second]()
			for _, uuid := range []string{first, second} {
				r.waits(uuid, "the fleet refuses", dispatch.CauseFleetRefusedCreate)
			}
			r.fleet.SetFail(false)
			r.eng.RunFulfillmentScan()
			r.eng.RunFulfillmentScan()
			trip, refill := r.order("trip"), r.order("refill")
			if (trip.VendorOrderID == "") == (refill.VendorOrderID == "") {
				t.Fatalf("robots: trip %q (%s), refill %q (%s), want one of them", trip.VendorOrderID, trip.QueueCause, refill.VendorOrderID, refill.QueueCause)
			}
			if trip.VendorOrderID != "" {
				r.leaves("trip")
				r.went("refill", "the robot has driven off")
				return
			}
			r.lands("refill")
			r.went("trip", "the refill's bin stands there")
		})
	}
}

// TestHold_ATripWithNoBinTakesNoSpot: a trip whose stock does not come holds the
// spot from nobody. The kept spot is refilled past it, and the trip goes with that
// bin; stock that comes later is not needed.
func TestHold_ATripWithNoBinTakesNoSpot(t *testing.T) {
	t.Parallel()
	r := newHoldRig(t)
	r.stand("LINE")
	r.trip("trip", "LINE", toolTrip("LINE", "OUT", "MKT"))
	if o := r.order("trip"); o.VendorOrderID != "" {
		t.Fatalf("fixture: the trip went with no bin to bring: %v", r.lifts("trip"))
	}
	kept := keepSpare(t, r.eng, protocol.SpareKeepRequest{Spot: "SPOT", Line: "LINE", PayloadCode: r.part, Fill: true, Source: "MKT-2"})
	if len(kept.Made) != 1 {
		t.Fatalf("the spot's keeper made %v and says %q, want one refill", kept.Made, kept.Say)
	}
	r.stand("MKT-2")
	r.eng.RunFulfillmentScan()
	r.went(kept.Made[0], "its stock has come")
	r.lands(kept.Made[0])
	r.went("trip", "the refill's bin stands there")
	if got := r.lifts("trip"); !slices.Contains(got, "SPOT") {
		t.Errorf("it lifts at %v, want its new bin off SPOT", got)
	}
}

// TestHold_AnotherOrdersFetchThatNamesTheSpotGoesToTheMarket: the bin on a robot
// that stands at a kept spot is not one that will land there, so a line that
// fetches from that spot does not wait for it.
// MUTATION: read takingSpotSQL in ListInFlightByDeliveryNodes; it waits until the
// robot drives off.
func TestHold_AnotherOrdersFetchThatNamesTheSpotGoesToTheMarket(t *testing.T) {
	t.Parallel()
	r := newHoldRig(t)
	r.stand("LINE", "MKT", "MKT-2")
	r.trip("trip", "LINE", toolTrip("LINE", "OUT", "MKT"))
	r.went("trip", "alone")
	r.trip("other", "LINE-2", []protocol.ComplexOrderStep{spareFetch("MKT-2"), pinDrop("LINE-2")})
	r.went("other", "a robot stands on the spot it names")
	if got := r.lifts("other"); !slices.Equal(got, []string{"MKT-2"}) {
		t.Errorf("it lifts at %v, want the market", got)
	}
}

// TestHold_TheTripAsksAboutTheSpotBeforeItGoes: a bin nobody is taking away stands
// where the robot is to hold, and the trip waits until it is gone. One the trip
// itself lifts there first is in nobody's way.
// MUTATION: ask what stands there now in holdBlocked (CheckDropoffCapacityOver); the
// trip waits for the bin it is to lift itself.
func TestHold_TheTripAsksAboutTheSpotBeforeItGoes(t *testing.T) {
	t.Parallel()
	bring := []protocol.ComplexOrderStep{holdStep(protocol.ActionPickup, "MKT", protocol.TakesNew), pinStationWait("SPOT"), pinDrop("LINE")}
	t.Run("a bin stands there", func(t *testing.T) {
		t.Parallel()
		r := newHoldRig(t)
		r.stand("SPOT", "MKT")
		r.trip("trip", "LINE", bring)
		r.waits("trip", "a bin stands there", dispatch.CauseDropoffOccupied)
		r.cleared()
		r.went("trip", "it is gone")
	})
	t.Run("it lifts that bin itself", func(t *testing.T) {
		t.Parallel()
		r := newHoldRig(t)
		r.stand("SPOT", "MKT")
		r.trip("trip", "LINE", append([]protocol.ComplexOrderStep{holdStep(protocol.ActionPickup, "SPOT", protocol.TakesNew), pinDrop("LINE-2")}, bring...))
		r.went("trip", "its own lift clears the spot")
	})
}

// TestHold_TwoTripsThatHoldAtOneSpotBothGo: two positions of one line whose robots
// stand at one spot at a tool change both go, whichever is sent first. All wait for
// one release, which nobody can give while an old bin is still in the tool, and the
// trip held back is the one to take it out: waiting for each other they never would.
// The out-and-back's set-down is one Core does not check, so two of those set two
// bins down on one spot.
// MUTATION: ask CheckDropoffCapacityOver in place of holdBlocked; "a trip and a
// trip" waits for ever.
// MUTATION: drop holdBlocked's DeliveryNode test, or its binHolder one; the trip
// after an out-and-back does, before its bin is set down or once it stands there.
func TestHold_TwoTripsThatHoldAtOneSpotBothGo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		first, second []protocol.ComplexOrderStep
		down          bool // the first has set its bin down on the spot
	}{
		{name: "a trip and a trip", first: toolTrip("LINE", "OUT", "MKT"), second: toolTrip("LINE-2", "OUT-2", "MKT-2")},
		{name: "a trip after an out-and-back", first: outAndBack("LINE"), second: unspared(toolTrip("LINE-2", "OUT-2", "MKT-2"))},
		{name: "a trip after an out-and-back whose bin stands there", first: outAndBack("LINE"),
			second: unspared(toolTrip("LINE-2", "OUT-2", "MKT-2")), down: true},
		{name: "an out-and-back after a trip", first: toolTrip("LINE", "OUT", "MKT"), second: outAndBack("LINE-2")},
		{name: "two out-and-backs", first: outAndBack("LINE"), second: outAndBack("LINE-2")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newHoldRig(t)
			r.stand("LINE", "LINE-2", "MKT", "MKT-2")
			r.trip("first", "LINE", tc.first)
			if o := r.went("first", "alone"); tc.down {
				_, err := r.eng.BinService().ApplyIntermediateStore(*testdb.OnlyCart(t, o), r.at["SPOT"].ID, false, nil, o.ID)
				testutil.MustNoErr(t, err, "its bin on the spot")
				testutil.MustNoErr(t, r.db.AdvanceOrderStepsDone(o.ID, 2), "its set-down done")
			}
			r.trip("second", "LINE-2", tc.second)
			r.went("second", "the old bin of LINE-2 is still in the tool, and only this trip takes it out")
		})
	}
}

// unspared is steps as a line that keeps no bin on the spot sends them.
func unspared(steps []protocol.ComplexOrderStep) []protocol.ComplexOrderStep {
	out := slices.Clone(steps)
	for i := range out {
		out[i].SpareNode = ""
	}
	return out
}
