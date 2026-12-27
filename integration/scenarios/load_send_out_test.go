//go:build docker

package scenarios

// The trip a LOAD or a CLEAR owes its bin: a loader's window sends the bin it
// filled to the loader's outbound, an unloader's sends the one it emptied. Both
// sides real: the taps go through the Edge's own doors, Core answers them as
// asks, and the fleet simulator carries what Core sends. By hand: when the
// station hears Core's answer, which is the wire between them.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"shingo/integration/harness"
	"shingo/protocol"

	"shingocore/service"
	corebins "shingocore/store/bins"
	coreloaders "shingocore/store/loaders"
	corenodes "shingocore/store/nodes"
	coreorders "shingocore/store/orders"

	"shingoedge/domain"
	edgeengine "shingoedge/engine"
	edgemessaging "shingoedge/messaging"
	edgeorder "shingoedge/orders"
	edgeservice "shingoedge/service"
	edgeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

const lsoWindow = "LSO-W1"

// lsoDoor is one of the two taps that leave a bin with nowhere to be but on its
// way out: what brings the bin to the window, and the tap.
type lsoDoor struct {
	name string
	role protocol.ClaimRole
	in   string // the loader's inbound source
	out  string // its outbound
	left int    // what the bin holds once the tap is applied
	// counted has Core count the station from its log.
	counted bool
	// bring asks for the bin the tap is made on, as the operator does.
	bring func(e *edgeengine.Engine, window int64) (*edgeorders.Order, error)
	tap   func(e *edgeengine.Engine, window int64) error
	// older files the move a station of v0.24.2 files after the tap.
	older func(r *lsoRig) error
}

var (
	lsoLoad = lsoDoor{name: "LOAD", role: protocol.ClaimRoleProduce, in: ksrDest, out: ksrMktA, left: 40,
		bring: func(e *edgeengine.Engine, window int64) (*edgeorders.Order, error) {
			return e.RequestEmptyBin(window, ksrPartA, nil)
		},
		tap: func(e *edgeengine.Engine, window int64) error {
			pack := int64(40)
			return e.LoadBin(window, drawnAt(e, window), ksrPartA, &pack, nil)
		},
		older: func(r *lsoRig) error {
			_, err := r.edge.Engine.OrderManager().CreateMoveOrderWithUOP(&r.window, 1, lsoWindow, ksrMktA, ksrPartA, nil, true, edgeorder.NoDemand())
			return err
		}}
	lsoClear = lsoDoor{name: "CLEAR", role: protocol.ClaimRoleConsume, in: ksrMktA, out: ksrDest, left: 0,
		bring: func(e *edgeengine.Engine, window int64) (*edgeorders.Order, error) {
			return e.RequestFullBin(window, ksrPartA, nil)
		},
		tap: func(e *edgeengine.Engine, window int64) error {
			return e.ClearBin(window, drawnAt(e, window), "", false, nil)
		},
		older: func(r *lsoRig) error {
			_, err := r.edge.Engine.OrderManager().CreateMoveOrderForBinServing("", &r.window, lsoWindow, ksrDest, "", edgeorder.SeenBin{ID: r.bin.ID}, edgeorder.NoDemand())
			return err
		}}
)

// lsoRig is a one-window loader or unloader beside a consume line that asks for
// nothing, with the bin its door works standing on the window.
type lsoRig struct {
	*ksrCell
	door     lsoDoor
	window   int64 // the window's process node on the Edge
	windowID int64 // and its node on Core
	brought  *edgeorders.Order
	bin      *corebins.Bin
}

// newLsoRig makes the loader with edit's settings over the door's, and brings
// the bin to its window. The order that brought it is delivered and not yet
// received.
func newLsoRig(t *testing.T, door lsoDoor, edit func(*service.LoaderCreate)) *lsoRig {
	t.Helper()
	r := &lsoRig{door: door, ksrCell: newKsrCell(t, ksrOpts{role: protocol.ClaimRoleConsume,
		mode: protocol.SwapModeSequential, plain: true, bareSpot: true, nodeList: true, mirror: true, counted: door.counted})}
	coreDB := r.core.eng.DB()

	w := &corenodes.Node{Name: lsoWindow, Enabled: true}
	mustNil(t, coreDB.CreateNode(w), "the window")
	r.windowID = w.ID
	slot, err := coreDB.GetNodeByName(ksrDest + "-1")
	mustNil(t, err, "an empties slot")
	mustNil(t, coreDB.CreateBin(&corebins.Bin{BinTypeID: r.typeA.ID, Label: "LSO-EMPTY", NodeID: &slot.ID,
		Status: "available"}), "an empty")

	in := service.LoaderCreate{Name: "LSO-LOADER", Role: string(door.role), InboundSource: door.in, OutboundDest: door.out,
		Replenishment: protocol.LoaderReplenishmentOperator}
	if edit != nil {
		edit(&in)
	}
	loaders := r.core.eng.LoaderService()
	id, err := loaders.CreateLoader(in)
	mustNil(t, err, "the loader")
	mustNil(t, loaders.SetPayload(id, ksrPartA, 0), "its part")
	mustNil(t, loaders.SetHome(id, w.ID, r.pinned(id), "home", 0), "its window")
	r.askNodeList()
	r.settle()

	proc, err := r.edge.DB.CreateProcess("LSO-OPS", "the loader's screen", "", "", false)
	mustNil(t, err, "the loader's process")
	board, err := r.edge.Engine.StationService().CreateLoaderBoard(fmt.Sprintf("loader:%d", id), proc)
	mustNil(t, err, "the loader's screen")
	windows, err := r.edge.DB.ListProcessNodesByStation(board)
	mustNil(t, err, "the screen's windows")
	if len(windows) != 1 || windows[0].CoreNodeName != lsoWindow {
		t.Fatalf("fixture: the loader's screen has windows %+v, want %s alone", windows, lsoWindow)
	}
	r.window = windows[0].ID
	r.bus.PushBins()
	r.settle()

	mustNil(t, r.bus.Asking(func() error {
		r.brought, err = door.bring(r.edge.Engine, r.window)
		return err
	}), "ask for the bin")
	r.driveUntil("the bin on the window", func() bool {
		r.fleetStep()
		on := r.binsAt(lsoWindow)
		if len(on) == 1 {
			r.bin = on[0]
		}
		return len(on) == 1
	})
	r.settle()
	if o := r.broughtRow(); o.Status != protocol.StatusDelivered {
		t.Fatalf("fixture: the order that brought the bin is %s at Core, want delivered", o.Status)
	}
	return r
}

func (r *lsoRig) broughtRow() *coreorders.Order {
	r.t.Helper()
	o, err := r.core.eng.DB().GetOrderByUUID(r.brought.UUID)
	mustNil(r.t, err, "the order that brought the bin")
	return o
}

// coreReceives has Core's sweep confirm the delivered order that brought the
// bin, as it does when nobody at the window has.
func (r *lsoRig) coreReceives() {
	r.t.Helper()
	time.Sleep(2 * time.Millisecond) // past the sweep's cutoff
	_, err := r.core.eng.Reconciliation().AutoConfirmStuckDeliveredOrders(time.Millisecond)
	mustNil(r.t, err, "Core's sweep")
	r.settle()
	if o := r.broughtRow(); o.Status != protocol.StatusConfirmed {
		r.t.Fatalf("fixture: the order that brought the bin is %s after Core's sweep, want confirmed", o.Status)
	}
}

// tapUnanswered taps, carries the ask to Core and keeps Core's answer in Core's
// outbox until the station has given up waiting for it.
func (r *lsoRig) tapUnanswered() {
	r.t.Helper()
	r.giveUpOnce("held back", func() bool {
		r.bus.PumpEdgeOutbox()
		return r.answersHeld() == 1
	})
	r.applied()
}

// giveUpOnce is the door's tap given up on (giveUp) once answered says Core has
// answered it.
func (r *lsoRig) giveUpOnce(how string, answered func() bool) {
	r.t.Helper()
	r.giveUp("the "+r.door.name+" with its answer "+how, func() error { return r.door.tap(r.edge.Engine, r.window) }, answered)
}

// giveUp presses, calls carried until it says the messages have gone as far as
// the case has them go (nil: nowhere), and then ends the station's wait, which
// must not have heard Core.
func (c *ksrCell) giveUp(what string, press func() error, carried func() bool) {
	c.t.Helper()
	if err := c.unheard(what, press, carried); !errors.Is(err, edgeengine.ErrAskPending) {
		c.t.Fatalf("%s returned %v, want %v", what, err, edgeengine.ErrAskPending)
	}
}

// unheard is what giveUp's tap says when its wait ends.
func (c *ksrCell) unheard(what string, press func() error, carried func() bool) error {
	c.t.Helper()
	done := make(chan error, 1)
	go func() { done <- harness.Tap(press) }()
	for start := time.Now(); carried != nil && !carried(); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 30*time.Second {
			c.t.Fatalf("fixture: %s: Core has not answered", what)
		}
	}
	// Core may answer before the tap has begun to wait: end the wait until the
	// tap returns.
	for {
		c.taps.runOut()
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// answersHeld counts the answers Core has given that the station has not heard.
func (c *ksrCell) answersHeld() int {
	c.t.Helper()
	var n int
	mustNil(c.t, c.core.eng.DB().QueryRow(`SELECT count(*) FROM outbox WHERE sent_at IS NULL AND msg_type = $1`,
		"data.reply."+protocol.SubjectEdgeAnswer).Scan(&n), "the answers in Core's outbox")
	return n
}

// applied holds that Core has done what the tap asked: the bin on the window
// holds what the door leaves in it.
func (r *lsoRig) applied() {
	r.t.Helper()
	part := ""
	if r.door.left > 0 {
		part = ksrPartA
	}
	b, err := r.core.eng.DB().GetBin(r.bin.ID)
	mustNil(r.t, err, "the bin")
	if b.PayloadCode != part || b.UOPRemaining != r.door.left {
		r.t.Fatalf("fixture: after the %s Core holds %s with %d of %q, want %d of %q", r.door.name, b.Label,
			b.UOPRemaining, b.PayloadCode, r.door.left, part)
	}
}

// trips is every order Core holds that leaves the window, oldest first, but one
// a later tap put another in the place of.
func (r *lsoRig) trips() []*coreorders.Order {
	r.t.Helper()
	db := r.core.eng.DB()
	rows, err := db.Query(`SELECT id FROM orders WHERE source_node = $1 AND status <> 'skipped' ORDER BY id`, lsoWindow)
	mustNil(r.t, err, "the orders leaving the window")
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		mustNil(r.t, rows.Scan(&id), "scan")
		ids = append(ids, id)
	}
	mustNil(r.t, rows.Err(), "the orders leaving the window")
	var out []*coreorders.Order
	for _, id := range ids {
		o, err := db.GetOrder(id)
		mustNil(r.t, err, "order")
		out = append(out, o)
	}
	return out
}

// stands is the world as a failure prints it: the bin, the trips, and the order
// that brought it.
func (r *lsoRig) stands() string {
	r.t.Helper()
	b, err := r.core.eng.DB().GetBin(r.bin.ID)
	mustNil(r.t, err, "the bin")
	var trips []string
	for _, o := range r.trips() {
		trips = append(trips, fmt.Sprintf("%d %s to %s", o.ID, o.Status, o.DeliveryNode))
	}
	brought := "none"
	if r.brought != nil {
		brought = string(r.broughtRow().Status)
	}
	return fmt.Sprintf("bin %s at %s holds %d of %q; orders leaving %s: %v; the order that brought the bin: %s", b.Label,
		r.binAt(b.Label), b.UOPRemaining, b.PayloadCode, lsoWindow, trips, brought)
}

// wantTrip fails unless one order took the bin from the window to the loader's
// outbound, the station holds that order as the window's, and the receipt of
// the order that brought the bin, however late, moves nothing. A loader's
// window is then free for its next empty, which the station asks for when the
// trip lands.
func (r *lsoRig) wantTrip(when string) {
	r.t.Helper()
	out := func() bool { return len(r.trips()) == 1 && strings.HasPrefix(r.binAt(r.bin.Label), r.door.out+"-") }
	if !out() {
		r.t.Fatalf("%s: want one order to take the bin to %s; %s", when, r.door.out, r.stands())
	}
	row, err := r.edge.DB.GetOrderByUUID(r.trips()[0].EdgeUUID)
	mustNil(r.t, err, "the station's row of the trip")
	if row.ProcessNodeID == nil || *row.ProcessNodeID != r.window {
		r.t.Errorf("%s: the station's row of the trip names process node %v, want the window's (%d)", when,
			row.ProcessNodeID, r.window)
	}
	if r.door.role == protocol.ClaimRoleProduce {
		r.driveUntil("the window's next empty asked for", func() bool { return r.nextEmpties() == 1 })
	}
	r.coreReceives()
	if !out() {
		r.t.Errorf("%s: want the bin left at %s by the receipt of the order that brought it; %s", when, r.door.out,
			r.stands())
	}
}

// nextEmpties counts the empties coming to the window beside the order that
// brought the bin.
func (r *lsoRig) nextEmpties() int {
	r.t.Helper()
	var n int
	mustNil(r.t, r.core.eng.DB().QueryRow(`SELECT count(*) FROM orders WHERE delivery_node = $1 AND edge_uuid <> $2
		AND status NOT IN ('confirmed', 'cancelled', 'failed', 'skipped')`, lsoWindow, r.brought.UUID).Scan(&n),
		"the empties coming to the window")
	return n
}

// wantStay fails unless the bin is on the window and nothing leaves it.
func (r *lsoRig) wantStay(when string) {
	r.t.Helper()
	if n := len(r.trips()); n != 0 || r.binAt(r.bin.Label) != lsoWindow {
		r.t.Errorf("%s: want the bin to stay and no order; %s", when, r.stands())
	}
}

// lsoAnswers are the ways the station can hear Core's answer to its tap.
var lsoAnswers = []struct {
	name string
	hear func(r *lsoRig)
}{
	{"answered in the tap's wait", func(r *lsoRig) {
		err := r.bus.Asking(func() error { return r.door.tap(r.edge.Engine, r.window) })
		var none *edgeengine.TripError // the tap stood, and the person hears why the bin stays
		if !errors.As(err, &none) {
			mustNil(r.t, err, "the tap")
		}
		r.applied()
	}},
	{"answered late", func(r *lsoRig) {
		r.tapUnanswered()
		r.settle()
	}},
	{"restarted before the answer", func(r *lsoRig) {
		r.tapUnanswered()
		r.restartEdge(func() {})
		if n := r.answersHeld(); n != 0 {
			r.t.Fatalf("fixture: %d answers still wait in Core's outbox after the restart, want none", n)
		}
	}},
}

// TestScenario_LoaderWindow_TheBinLeavesHoweverTheAnswerComes: the operator
// taps LOAD at a loader's window, or CLEAR at an unloader's, and Core applies
// it. The bin goes to the loader's outbound with nobody pressing again: when
// Core's answer comes inside the tap's wait, when it comes after it, and when
// the station restarts in between, so the answer finds nobody who asked. A LOAD
// is run with the empty's order received by Core's sweep before the tap, and
// with it delivered and not received. A CLEAR is itself the full's receipt.
//
// Scar: in a simulation a station was restarted between a LOAD's tap and its
// answer. The full bin stood on the window for good, which also kept the next
// empty out, and the line its part fed ran dry with six orders waiting.
// cost: 9 leaves, each its own Core, Edge and databases, some with a station restart: when Core's answer
// comes, against the tap that asked, is the case.
func TestScenario_LoaderWindow_TheBinLeavesHoweverTheAnswerComes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		door     lsoDoor
		brought  string
		received bool
	}{
		{lsoLoad, "the empty's order received", true},
		{lsoLoad, "the empty's order delivered", false},
		{lsoClear, "the full's order delivered", false},
	} {
		for _, answer := range lsoAnswers {
			t.Run(fmt.Sprintf("%s/%s/%s", tc.door.name, tc.brought, answer.name), func(t *testing.T) {
				t.Parallel()
				r := newLsoRig(t, tc.door, nil)
				if tc.received {
					r.coreReceives()
				}
				answer.hear(r)
				r.quiet()
				r.wantTrip(answer.name)
			})
		}
	}
}

// TestScenario_LoaderWindow_OneTripForOneLoad: a bin leaves once, however often it
// is loaded: a second LOAD puts its trip in the first one's place, or is refused
// once a robot has it, whether the station heard the first one's answer or
// restarted before it. When a person cancels the trip the bin stands on the
// window, the station says nothing takes it away, and PUSH makes the trip.
// cost: 4 leaves, each its own Core, Edge and databases: either side could make a second trip, so that one is
// made takes both.
func TestScenario_LoaderWindow_OneTripForOneLoad(t *testing.T) {
	t.Parallel()
	for _, answer := range lsoAnswers {
		t.Run("a second LOAD/"+answer.name, func(t *testing.T) {
			t.Parallel()
			r := newLsoRig(t, lsoLoad, nil)
			r.coreReceives()
			answer.hear(r)
			err := r.bus.Asking(func() error { return r.door.tap(r.edge.Engine, r.window) })
			t.Logf("the second LOAD: %v", err)
			r.quiet()
			r.wantTrip("a second LOAD")
		})
	}
	t.Run("a cancelled trip", func(t *testing.T) {
		t.Parallel()
		r := newLsoRig(t, lsoLoad, nil)
		r.coreReceives()
		mustNil(t, r.bus.Asking(func() error { return r.door.tap(r.edge.Engine, r.window) }), "the LOAD")
		r.settle()
		trips := r.trips()
		if len(trips) != 1 {
			t.Fatalf("fixture: want one trip after the LOAD; %s", r.stands())
		}
		row, err := r.edge.DB.GetOrderByUUID(trips[0].EdgeUUID)
		mustNil(t, err, "the station's row of the trip")
		mustNil(t, r.edge.Engine.OrderManager().CancelOrder(row.ID), "a person cancels the trip")
		r.quiet()
		r.sweep()
		r.quiet()
		if trips = r.trips(); len(trips) != 1 || trips[0].Status != protocol.StatusCancelled ||
			r.binAt(r.bin.Label) != lsoWindow {
			t.Fatalf("want the one trip cancelled and the bin on the window; %s", r.stands())
		}
		if !r.tileOwesTrip() {
			t.Errorf("the station says nothing of the bin with no trip out; %s", r.stands())
		}
		r.push()
		if trips = r.trips(); len(trips) != 2 || !strings.HasPrefix(r.binAt(r.bin.Label), ksrMktA+"-") {
			t.Errorf("want the PUSH to send the bin again; %s", r.stands())
		}
	})
}

// TestScenario_LoaderWindow_AHeldBinLeavesAtThePush: at a loader that holds what
// it loads, the loaded bin's trip waits behind the hold, and the operator's PUSH
// sends it, whether the station heard the LOAD's answer or restarted before it.
// cost: 3 leaves, each its own Core, Edge and databases, one with a station restart: the PUSH is the station's
// and the trip that waits for it Core's.
func TestScenario_LoaderWindow_AHeldBinLeavesAtThePush(t *testing.T) {
	t.Parallel()
	for _, answer := range lsoAnswers {
		t.Run(answer.name, func(t *testing.T) {
			t.Parallel()
			r := newLsoRig(t, lsoLoad, nil)
			r.holdLoaded()
			answer.hear(r)
			r.quiet()
			r.push()
			r.wantTrip("after the PUSH")
		})
	}
}

// TestScenario_LoaderWindow_NoTripWhereNothingIsOwed: a loader with no outbound
// sends nothing out, and one pulled directly keeps its bin for the line to take,
// whether the station heard the answer or restarted before it.
// cost: 9 leaves, each its own Core, Edge and databases: either side could make the trip, so that none is made
// takes both.
func TestScenario_LoaderWindow_NoTripWhereNothingIsOwed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		door lsoDoor
		edit func(*service.LoaderCreate)
	}{
		{"LOAD, no outbound", lsoLoad, func(in *service.LoaderCreate) { in.OutboundDest = "" }},
		{"LOAD, pulled directly", lsoLoad, func(in *service.LoaderCreate) { in.PulledDirectly = true }},
		{"CLEAR, pulled directly", lsoClear, func(in *service.LoaderCreate) { in.PulledDirectly = true }},
	} {
		for _, answer := range lsoAnswers {
			t.Run(tc.name+"/"+answer.name, func(t *testing.T) {
				t.Parallel()
				r := newLsoRig(t, tc.door, tc.edit)
				answer.hear(r)
				r.quiet()
				r.wantStay(tc.name)
			})
		}
	}
}

// holdLoaded has the loader hold what it loads until the operator's PUSH.
func (r *lsoRig) holdLoaded() {
	r.t.Helper()
	loaders := r.core.eng.LoaderService()
	all, err := loaders.List()
	mustNil(r.t, err, "the loader")
	if len(all) != 1 {
		r.t.Fatalf("fixture: %d loaders, want one", len(all))
	}
	mustNil(r.t, loaders.Update(service.LoaderUpdate{ID: all[0].ID, Name: all[0].Name, OutboundDest: all[0].OutboundDest,
		InboundSource: all[0].InboundSource, HoldLoaded: true}), "the hold")
	r.settle()
}

// tileOwesTrip is the station's screen saying that nothing takes the window's bin
// away.
func (r *lsoRig) tileOwesTrip() bool {
	r.t.Helper()
	r.bus.PushBins()
	r.settle()
	node, err := r.edge.DB.GetProcessNode(r.window)
	mustNil(r.t, err, "the window")
	if node.OperatorStationID == nil {
		r.t.Fatalf("fixture: the window is on no screen")
	}
	view, err := r.edge.Engine.StationService().BuildView(context.Background(), *node.OperatorStationID)
	mustNil(r.t, err, "the loader's screen")
	r.edge.Engine.StationService().StampBins(view, edgeservice.BoardBinsFromCopy(r.edge.Engine.LocalNodeBins().Rows), true, nil)
	for _, tile := range view.Nodes {
		if tile.Node.CoreNodeName == lsoWindow {
			return tile.Loader != nil && tile.Loader.TripOwed
		}
	}
	r.t.Fatalf("fixture: the loader's screen has no tile for %s", lsoWindow)
	return false
}

// push is the operator's PUSH of the bin, which must be on the window.
func (r *lsoRig) push() {
	r.t.Helper()
	if at := r.binAt(r.bin.Label); at != lsoWindow {
		r.t.Fatalf("the held bin left before the PUSH: it is at %s; %s", at, r.stands())
	}
	mustNil(r.t, r.bus.Asking(func() error {
		return r.edge.Engine.PushBin(r.window, drawnAt(r.edge.Engine, r.window))
	}), "PUSH")
	r.quiet()
}

// load is the operator's LOAD of n, and what follows with nobody touching
// anything.
func (r *lsoRig) load(n int64) {
	r.t.Helper()
	mustNil(r.t, r.bus.Asking(func() error {
		return r.edge.Engine.LoadBin(r.window, drawnAt(r.edge.Engine, r.window), ksrPartA, &n, nil)
	}),
		fmt.Sprintf("the LOAD of %d", n))
	r.quiet()
}

// partialHome has the line that makes the loader's part keep its unfinished
// bins in a home of their own.
func (r *lsoRig) partialHome() {
	r.t.Helper()
	db := r.core.eng.DB()
	ngrp, err := db.GetNodeTypeByCode("NGRP")
	mustNil(r.t, err, "NGRP type")
	home := &corenodes.Node{Name: ksrHome, IsSynthetic: true, NodeTypeID: &ngrp.ID, Enabled: true}
	mustNil(r.t, db.CreateNode(home), "the partial home")
	mustNil(r.t, db.CreateNode(&corenodes.Node{Name: ksrHome + "-1", ParentID: &home.ID, Enabled: true}), "its slot")
	_, err = r.edge.Engine.StyleService().UpsertClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: r.styleA, CoreNodeName: lsoWindow, Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeSequential,
		PayloadCode: ksrPartA, UOPCapacity: 40, ReorderPoint: 10, InboundSource: ksrDest, InboundStaging: ksrSpot,
		OutboundStaging: ksrOutStg, OutboundDestination: ksrMktA, PartialDestination: ksrHome,
		KeepStagedNode: domain.Ptr(""), AutoReorder: domain.Ptr(true)})
	mustNil(r.t, err, "the line that makes the part")
	mustNil(r.t, edgemessaging.NewPlantClaimsPublisher(r.edge.DB, "edge.test", 0).PublishChanged(r.processID), "its claims")
	r.settle()
	r.bus.PushBins()
	r.settle()
}

// fillMarket stands a bin in every free slot of the loader's outbound and
// returns the last one's.
func (r *lsoRig) fillMarket() (last *corebins.Bin) {
	r.t.Helper()
	for i := 1; i <= 8; i++ {
		if slot := fmt.Sprintf("%s-%d", ksrMktA, i); len(r.binsAt(slot)) == 0 {
			last = r.standAt(slot)
		}
	}
	return last
}

// openMarket takes last, the bin fillMarket set down last, off the market.
func (r *lsoRig) openMarket(last *corebins.Bin) {
	r.t.Helper()
	elsewhere, err := r.core.eng.DB().GetNodeByName(ksrDest + "-6")
	mustNil(r.t, err, "a slot elsewhere")
	r.moveByHand(last, elsewhere.ID, "a bin off the outbound")
	r.quiet()
}

// standAt stands an empty of the part's carrier on a node.
func (r *lsoRig) standAt(node string) *corebins.Bin {
	r.t.Helper()
	db := r.core.eng.DB()
	n, err := db.GetNodeByName(node)
	mustNil(r.t, err, node)
	b := &corebins.Bin{BinTypeID: r.typeA.ID, Label: "LSO-AT-" + node, NodeID: &n.ID, Status: "available"}
	mustNil(r.t, db.CreateBin(b), "a bin at "+node)
	return b
}

// wantOne fails unless one order took the bin, holding count, to a place whose
// name starts with to.
func (r *lsoRig) wantOne(to string, count int) {
	r.t.Helper()
	b, err := r.core.eng.DB().GetBin(r.bin.ID)
	mustNil(r.t, err, "the bin")
	if len(r.trips()) != 1 || !strings.HasPrefix(r.binAt(b.Label), to) || b.UOPRemaining != count {
		r.t.Errorf("want one order to take the bin with %d to %s; %s", count, to, r.stands())
	}
}

// lsoCoreSends is how a LOAD's or a CLEAR's ask leaves the bin's trip to Core.
var lsoCoreSends = regexp.MustCompile(`,"core_sends":true`)

// TestScenario_LoaderWindow_EitherSideOlder: an older side takes core_sends off
// the wire. An older station files the bin's move itself, after a LOAD naming no
// bin, as v0.24.2 does, and it is the bin's one trip, at a PUSH too: with the
// outbound full it waits with no bin on record. An older Core makes none and
// says nothing of it: the tap stands, the person is told, and the bin stays.
// cost: 4 leaves, each its own Core, Edge and databases: what an older side leaves off the ask or its answer
// shows only with the other side there.
func TestScenario_LoaderWindow_EitherSideOlder(t *testing.T) {
	t.Parallel()
	for _, door := range []lsoDoor{lsoLoad, lsoClear} {
		older := func(t *testing.T) (*lsoRig, error) {
			r := newLsoRig(t, door, nil)
			r.bus.RewriteEdgeToCore(func(raw []byte) []byte { return lsoCoreSends.ReplaceAll(raw, nil) })
			err := r.bus.Asking(func() error { return door.tap(r.edge.Engine, r.window) })
			r.applied()
			r.quiet()
			r.wantStay("before anything makes the trip")
			return r, err
		}
		t.Run(door.name+"/an older Core", func(t *testing.T) {
			t.Parallel()
			_, err := older(t)
			var none *edgeengine.TripError
			if !errors.As(err, &none) || !none.Warn {
				t.Errorf("the tap answered %v, want it done, with a warning that nothing takes the bin away", err)
			}
		})
		t.Run(door.name+"/an older station", func(t *testing.T) {
			t.Parallel()
			r, _ := older(t)
			var last *corebins.Bin
			if door.out == ksrMktA {
				last = r.fillMarket()
			}
			saw := drawnAt(r.edge.Engine, r.window)
			mustNil(t, door.older(r), "the older station's own move")
			r.settle()
			_ = r.bus.Asking(func() error { return r.edge.Engine.PushBin(r.window, saw) })
			r.quiet()
			if last != nil {
				r.openMarket(last)
			}
			if n := len(r.trips()); n != 1 || !strings.HasPrefix(r.binAt(r.bin.Label), door.out+"-") {
				t.Errorf("want the older station's one move to take the bin to %s, and a PUSH to add none; %s", door.out, r.stands())
			}
		})
	}
}

// TestScenario_LoaderWindow_AShortLoadGoesWhereItsLineKeepsPartials: a bin loaded
// with less than a full one goes to the partial home of the line that makes its
// part, and to the loader's outbound where the line has none. Behind the
// window's hold it goes to the outbound at the PUSH, home or not.
// cost: 3 leaves, each its own Core, Edge and databases: the line that keeps partials is the station's, and the
// trip Core's.
func TestScenario_LoaderWindow_AShortLoadGoesWhereItsLineKeepsPartials(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		home, held bool
		to         string
	}{
		{"a partial home", true, false, ksrHome + "-1"},
		{"no partial home", false, false, ksrMktA + "-"},
		{"a partial home, behind the hold", true, true, ksrMktA + "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newLsoRig(t, lsoLoad, nil)
			if tc.home {
				r.partialHome()
			}
			if tc.held {
				r.holdLoaded()
			}
			r.load(10)
			if tc.held {
				r.push()
			}
			r.wantOne(tc.to, 10)
		})
	}
}

// TestScenario_LoaderWindow_ASecondLoadBeforeTheRobot: until a robot is on its
// way for a loaded bin the operator may load it again. The second LOAD ends the
// first one's trip and makes its own, for what the bin now holds, and that one
// takes it: behind the window's hold, and while the outbound is full.
// cost: 2 leaves, each its own Core, Edge and databases: the second LOAD is asked by the station and must meet
// the trip Core made for the first.
func TestScenario_LoaderWindow_ASecondLoadBeforeTheRobot(t *testing.T) {
	t.Parallel()
	again := func(r *lsoRig) {
		r.load(10)
		first := r.trips()
		if len(first) != 1 {
			r.t.Fatalf("fixture: want one trip waiting after the first LOAD; %s", r.stands())
		}
		r.load(40)
		o, err := r.core.eng.DB().GetOrder(first[0].ID)
		mustNil(r.t, err, "the first LOAD's trip")
		row, err := r.edge.DB.GetOrderByUUID(o.EdgeUUID)
		mustNil(r.t, err, "the station's row of it")
		if second := r.trips(); o.Status != protocol.StatusSkipped || row.Status != protocol.StatusSkipped ||
			len(second) != 1 || second[0].ID == o.ID {
			r.t.Fatalf("want the first LOAD's trip skipped, at the station too (%s), and one of the second's; %s", row.Status, r.stands())
		}
	}
	t.Run("behind the hold", func(t *testing.T) {
		t.Parallel()
		r := newLsoRig(t, lsoLoad, nil)
		r.partialHome()
		r.holdLoaded()
		again(r)
		r.push()
		r.wantOne(ksrMktA+"-", 40)
	})
	t.Run("the outbound full", func(t *testing.T) {
		t.Parallel()
		r := newLsoRig(t, lsoLoad, nil)
		last := r.fillMarket()
		again(r)
		r.openMarket(last)
		r.wantOne(ksrMktA+"-", 40)
	})
}

// TestScenario_LoaderWindow_AHeldBinKeepsNoSlot: the trip of a bin its window
// holds waits for the PUSH and keeps no slot of the outbound meanwhile, so a bin
// set down there takes the one it might have had, and the PUSH sends the held
// bin to another.
func TestScenario_LoaderWindow_AHeldBinKeepsNoSlot(t *testing.T) {
	t.Parallel()
	r := newLsoRig(t, lsoLoad, nil)
	r.holdLoaded()
	r.load(40)
	var slots int
	mustNil(t, r.core.eng.DB().QueryRow(`SELECT count(*) FROM reservations WHERE resource_kind = 'slot'
		AND order_id IN (SELECT id FROM orders WHERE source_node = $1)`, lsoWindow).Scan(&slots), "its slots")
	if len(r.trips()) != 1 || slots != 0 {
		t.Fatalf("want one trip waiting, holding no slot (it holds %d); %s", slots, r.stands())
	}
	taken := ksrMktA + "-1"
	if len(r.binsAt(taken)) == 0 {
		r.standAt(taken)
	}
	r.push()
	r.wantOne(ksrMktA+"-", 40)
	if at := r.binAt(r.bin.Label); at == taken {
		t.Errorf("the bin went to %s, where another bin stands", at)
	}
}

// TestScenario_LoaderWindow_TheAnswerIsLost: Core's answer never reaches the
// station, and the station's ask reaches Core a second time. Core sends its
// first answer again, which names the trip it made, and makes no second one.
func TestScenario_LoaderWindow_TheAnswerIsLost(t *testing.T) {
	t.Parallel()
	for kind, door := range map[string]lsoDoor{protocol.AskBinLoad: lsoLoad, protocol.AskBinClear: lsoClear} {
		t.Run(door.name, func(t *testing.T) {
			t.Parallel()
			r := newLsoRig(t, door, nil)
			var ask []byte
			var answers []string
			r.bus.RewriteEdgeToCore(func(raw []byte) []byte {
				if lsoCoreSends.Match(raw) {
					ask = raw
				}
				return raw
			})
			lost := true
			r.bus.RewriteCoreToEdge(func(raw []byte) []byte {
				if !strings.Contains(string(raw), `"subject":"`+protocol.SubjectEdgeAnswer+`","data":{"kind":"`+kind+`"`) {
					return raw
				}
				answers = append(answers, string(raw))
				if lost {
					return []byte("lost") // a header the Edge's reader cannot read: dropped
				}
				return raw
			})
			r.giveUpOnce("lost", func() bool {
				r.bus.PumpAll()
				return len(answers) == 1
			})
			lost = false
			r.side.Ingestor.HandleRaw(ask)
			r.quiet()
			r.wantTrip("the ask sent twice")
			if names := `"sent_order":"` + r.trips()[0].EdgeUUID + `"`; len(answers) != 2 || answers[0] != answers[1] ||
				!strings.Contains(answers[0], names) {
				t.Errorf("Core answered %q, want one answer twice, with %s", answers, names)
			}
		})
	}
}

// secondWindow gives the loader another window and returns it on the station.
func (r *lsoRig) secondWindow() int64 {
	r.t.Helper()
	w, loaders := &corenodes.Node{Name: lsoWindow + "B", Enabled: true}, r.core.eng.LoaderService()
	mustNil(r.t, r.core.eng.DB().CreateNode(w), "the second window")
	all, err := loaders.List()
	mustNil(r.t, err, "the loader")
	mustNil(r.t, loaders.SetHome(all[0].ID, w.ID, r.pinned(all[0].ID), "home", 0), "its second window")
	r.askNodeList()
	r.settle()
	node, err := r.edge.DB.GetProcessNodeByCoreNodeName(w.Name)
	mustNil(r.t, err, "the second window on the station")
	r.bus.PushBins()
	r.settle()
	return node.ID
}

// pinned is the part a window of the loader is for: the rig's where each window
// has its own, none where they share the loader's.
func (r *lsoRig) pinned(loader int64) string {
	r.t.Helper()
	l, err := r.core.eng.LoaderService().Get(loader)
	mustNil(r.t, err, "the loader")
	if l.Layout == coreloaders.LayoutDedicatedPositions {
		return ksrPartA
	}
	return ""
}

// ordered counts the orders ever made for the loader's windows.
func (r *lsoRig) ordered() (n int) {
	r.t.Helper()
	mustNil(r.t, r.core.eng.DB().QueryRow(`SELECT count(*) FROM orders WHERE delivery_node LIKE $1`,
		lsoWindow+"%").Scan(&n), "the orders for the windows")
	return n
}

// TestScenario_LoaderWindow_ARequestNamesWhatItsStationSaw: the orders and the
// bins a REQUEST EMPTY names are the ones Core holds. With the empty of an
// earlier request standing at one window, a request at the other brings one. A
// request that waits on the station while another empty comes brings none, though a
// window is free for it, and the station says why.
// cost: the station and Core both real: that they name one order and one bin alike shows only between them.
func TestScenario_LoaderWindow_ARequestNamesWhatItsStationSaw(t *testing.T) {
	t.Parallel()
	r := newActsWindow(t, lsoLoad)
	r.window = r.secondWindow()
	r.standAt(ksrDest + "-2")
	r.standAt(ksrDest + "-3")
	r.door.tap = func(e *edgeengine.Engine, window int64) error {
		_, err := e.RequestEmptyBin(window, ksrPartA, nil)
		return err
	}

	r.tap("a request beside a bin the station knows of", r.presses)
	r.driveUntil("its empty at the second window", func() bool {
		r.fleetStep()
		return len(r.binsAt(lsoWindow+"B")) == 1
	})
	r.settle()
	r.coreReceives()
	for slot, b := range map[string]*corebins.Bin{"-5": r.bin, "-6": r.binsAt(lsoWindow + "B")[0]} {
		elsewhere, err := r.core.eng.DB().GetNodeByName(ksrDest + slot)
		mustNil(t, err, "a slot elsewhere")
		r.moveByHand(b, elsewhere.ID, "a window's empty")
	}
	r.quiet()
	r.bus.PushBins()
	r.settle()
	if n := r.ordered(); n != 2 {
		t.Fatalf("fixture: %d orders made for the windows, want 2", n)
	}

	r.bus.RewriteEdgeToCore(func(raw []byte) []byte {
		if bytes.Contains(raw, []byte(`"kind":"act"`)) {
			return []byte("lost on the way")
		}
		return raw
	})
	r.giveUp("the REQUEST EMPTY", r.presses, nil)
	var body []byte
	mustNil(t, r.edge.DB.QueryRow(`SELECT json_remove(json_extract(body, '$.ask'), '$.seen') FROM station_log
		WHERE kind = 'act' ORDER BY era DESC, id DESC LIMIT 1`).Scan(&body), "the request in the station's log")
	older, err := protocol.NewDataEnvelope(protocol.SubjectEdgeAsk,
		protocol.Address{Role: protocol.RoleEdge, Station: "edge.test"}, protocol.Address{Role: protocol.RoleCore},
		&protocol.EdgeAsk{Kind: protocol.AskLoaderRetrieve, Body: body})
	mustNil(t, err, "the same of an older station, which says nothing of what it saw")
	mustNil(t, r.edge.Engine.SendEnvelope(older), "the older station's request")
	at := func(node string) int { return len(r.binsAt(node)) }
	r.driveUntil("the empty an older station's request brings", func() bool {
		r.fleetStep()
		return at(lsoWindow)+at(lsoWindow+"B") == 1
	})
	r.settle()
	r.coreReceives()

	r.bus.RewriteEdgeToCore(nil)
	mustNil(t, r.edge.Heartbeat(), "the heartbeat, whose answer has the station send its rows again")
	r.settle()
	if n := r.ordered(); n != 3 {
		t.Errorf("the request that landed late left %d orders made for the windows, want the 3 there were", n)
	}
	said := ""
	for _, p := range r.edge.Engine.LocalNodeBins().Presses {
		said += p.Text
	}
	if !strings.Contains(said, "REQUEST EMPTY") || !strings.Contains(said, "after this was pressed") {
		t.Errorf("the station says %q, want the request refused for the order made since", said)
	}
}

// TestScenario_LoaderWindow_ABinForEachWindow: a loader's windows do not wait
// for each other, nor an unloader's. With the first window's bin delivered and
// not worked, REQUEST EMPTY and REQUEST FULL order one to the second. Pressed
// again they order nothing and say what the window waits on: while there is no
// bin to send, so that the order holds none, and again once it stands there. The
// LOAD or CLEAR at each window receives its own. A board of shared windows
// presses at its first window (boardBar), and the bin goes to the free one.
// cost: 4 leaves, each its own Core, Edge and databases: the station opens the demand its presses join, and Core counts it.
func TestScenario_LoaderWindow_ABinForEachWindow(t *testing.T) {
	t.Parallel()
	for _, door := range []lsoDoor{lsoLoad, lsoClear} {
		for _, layout := range []string{coreloaders.LayoutDedicatedPositions, coreloaders.LayoutSharedWindow} {
			t.Run(door.name+"/"+layout, func(t *testing.T) {
				t.Parallel()
				r := newLsoRig(t, door, func(in *service.LoaderCreate) { in.Layout = layout })
				db, other := r.core.eng.DB(), lsoWindow+"B"
				second := r.secondWindow()
				from := second
				if layout == coreloaders.LayoutSharedWindow {
					from = r.window
				}
				if door.name == lsoLoad.name {
					r.standAt(ksrDest + "-2")
				}
				request := func(when, says string) {
					t.Helper()
					err := r.bus.Asking(func() error { _, err := door.bring(r.edge.Engine, from); return err })
					r.settle()
					said := ""
					if err != nil {
						said = err.Error()
					}
					if n := r.ordered(); n != 2 || (says == "") != (err == nil) || !strings.Contains(said, says) {
						t.Fatalf("a request %s: %d orders made for the windows and the station says %q, want 2 and %q", when, n, said, says)
					}
				}
				hold := func(on bool) {
					for _, slot := range []string{"-1", "-2", "-3", "-4"} {
						for _, b := range r.binsAt(door.in + slot) {
							mustNil(t, db.SetBinQualityHold(b.ID, on, "line-1"), "a bin the window could get")
						}
					}
				}

				hold(true)
				request("beside the first window's bin", "")
				request("again, its order holding no bin", "a bin is coming to "+other)
				hold(false)
				r.driveUntil("the bin at the second window", func() bool {
					r.fleetStep()
					return len(r.binsAt(other)) == 1
				})
				r.settle()
				request("again, the bin standing there", "a bin stands at "+other)

				for _, window := range []int64{r.window, second} {
					mustNil(t, r.bus.Asking(func() error { return door.tap(r.edge.Engine, window) }), door.name)
					r.settle()
				}
				var open int
				mustNil(t, db.QueryRow(`SELECT count(*) FROM orders WHERE delivery_node LIKE $1 AND status <> 'confirmed'`,
					lsoWindow+"%").Scan(&open), "the bins not received")
				if open != 0 {
					t.Errorf("after a %s at each window %d of the orders that brought their bins are not received, want none", door.name, open)
				}
			})
		}
	}
}

// newLsoPair is a two-stage unloader beside the line: a full stands on stage 1's
// window, stage 1's carts wait in a group, and stage 2 works lsoWindow, sending
// its carts to ksrDest. It returns stage 1's window on the station.
func newLsoPair(t *testing.T) (r *lsoRig, stage1 int64) {
	t.Helper()
	r = &lsoRig{ksrCell: newKsrCell(t, ksrOpts{role: protocol.ClaimRoleConsume,
		mode: protocol.SwapModeSequential, plain: true, bareSpot: true, nodeList: true, mirror: true})}
	db, loaders := r.core.eng.DB(), r.core.eng.LoaderService()
	ngrp, err := db.GetNodeTypeByCode("NGRP")
	mustNil(t, err, "NGRP type")
	wait := &corenodes.Node{Name: "LSO-WAIT", IsSynthetic: true, NodeTypeID: &ngrp.ID, Enabled: true}
	mustNil(t, db.CreateNode(wait), "the wait group")
	one, two := &corenodes.Node{Name: "LSO-S1", Enabled: true}, &corenodes.Node{Name: lsoWindow, Enabled: true}
	for _, n := range []*corenodes.Node{one, two, {Name: "LSO-WAIT-1", ParentID: &wait.ID, Enabled: true},
		{Name: "LSO-WAIT-2", ParentID: &wait.ID, Enabled: true}} {
		mustNil(t, db.CreateNode(n), n.Name)
	}
	r.windowID = two.ID
	s1, s2, err := loaders.CreateTwoStage(service.TwoStageCreate{Name: "LSO-PAIR"})
	mustNil(t, err, "the pair")
	mustNil(t, loaders.SetPayload(s1, ksrPartA, 0), "stage 1's part")
	mustNil(t, loaders.SetPayload(s2, ksrPartA, 0), "stage 2's part")
	mustNil(t, loaders.SetHome(s1, one.ID, "", "", 0), "stage 1's window")
	mustNil(t, loaders.SetHome(s2, two.ID, "", "", 0), "stage 2's window")
	second, err := loaders.Get(s2)
	mustNil(t, err, "stage 2")
	mustNil(t, loaders.Update(service.LoaderUpdate{ID: s2, Name: second.Name, InboundSource: wait.Name,
		OutboundDest: ksrDest}), "stage 2 pulls from the wait group")
	r.bin = &corebins.Bin{BinTypeID: r.typeA.ID, Label: "LSO-FULL", NodeID: &one.ID, Status: "available"}
	mustNil(t, db.CreateBin(r.bin), "a full")
	mustNil(t, db.SetBinManifest(r.bin.ID, `{"items":[]}`, ksrPartA, 40), "its parts")
	mustNil(t, db.ConfirmBinManifest(r.bin.ID, ""), "its count")
	r.askNodeList()
	r.settle()

	proc, err := r.edge.DB.CreateProcess("LSO-OPS", "the loader's screen", "", "", false)
	mustNil(t, err, "the loader's process")
	window := func(loader int64) int64 {
		board, err := r.edge.Engine.StationService().CreateLoaderBoard(fmt.Sprintf("loader:%d", loader), proc)
		mustNil(t, err, "the stage's screen")
		windows, err := r.edge.DB.ListProcessNodesByStation(board)
		mustNil(t, err, "the screen's windows")
		if len(windows) != 1 {
			t.Fatalf("fixture: the stage's screen has windows %+v, want one", windows)
		}
		return windows[0].ID
	}
	stage1, r.window = window(s1), window(s2)
	r.bus.PushBins()
	r.settle()
	return r, stage1
}

// TestScenario_LoaderWindow_ATwoStageUnloader: a CLEAR at stage 1 sends the bare
// cart to the wait group, and its landing there has stage 2 pull it, as nobody
// stands at the group to receive it. At stage 2 the operator sends the cart on
// empty (CLEAR) or with parts on it (LOAD), and either goes to stage 2's
// outbound however the answer comes.
// cost: 6 leaves, each its own Core, Edge and databases: the cart's landing at stage 1's group has to reach
// the station for stage 2 to pull it.
func TestScenario_LoaderWindow_ATwoStageUnloader(t *testing.T) {
	t.Parallel()
	partialOn := lsoLoad
	partialOn.out = ksrDest
	for _, door := range []lsoDoor{lsoClear, partialOn} {
		for _, answer := range lsoAnswers {
			t.Run(door.name+"/"+answer.name, func(t *testing.T) {
				t.Parallel()
				r, stage1 := newLsoPair(t)
				r.door = door
				mustNil(t, r.bus.Asking(func() error { return r.edge.Engine.ClearBin(stage1, drawnAt(r.edge.Engine, stage1), "", false, nil) }), "stage 1's CLEAR")
				r.driveUntil("stage 2's pull of the cart", func() bool {
					r.fleetStep()
					return r.binAt(r.bin.Label) == lsoWindow
				})
				r.quiet()
				answer.hear(r)
				r.quiet()
				r.wantOne(ksrDest+"-", door.left)
				if trips := r.trips(); len(trips) == 1 && trips[0].NamedBinID == nil {
					t.Errorf("order %d names no bin; an unloader's window sends the bin it finished and no other", trips[0].ID)
				}
			})
		}
	}
}
