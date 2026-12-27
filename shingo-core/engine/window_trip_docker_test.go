//go:build docker

package engine

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/tripvectors"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store/audit"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// window_trip_docker_test.go — a cart on a loader's window has at most one trip
// out of it, whatever is tapped and in whatever order (dispatch.TapWindow). The
// scanner is held in all of them: a pass runs where a test runs one (tripRig.pass).

// tripRig is a sendOutRig whose passes are the test's: a loader's window with an
// empty on it, or an unloader's with a full.
type tripRig struct {
	*sendOutRig
	passing *atomic.Bool
}

func newTripRig(t *testing.T, clear bool) *tripRig {
	t.Helper()
	r := &tripRig{sendOutRig: newSendOutRig(t, testDB(t), clear), passing: &atomic.Bool{}}
	r.holdPasses()
	return r
}

func (r *tripRig) holdPasses() {
	r.eng.fulfillment.Door(func() { r.eng.fulfillment.HoldWhile(func() bool { return !r.passing.Load() }) })
}

// pass runs one pass of the scanner.
func (r *tripRig) pass() {
	r.passing.Store(true)
	defer r.passing.Store(false)
	r.eng.fulfillment.RunOnce()
}

// oneTrip is the cart's one live trip, which must be the one trip names and be
// for the cart and the part on it.
func (r *tripRig) oneTrip(t *testing.T, step string, trip dispatch.Trip, err error) *orders.Order {
	t.Helper()
	testutil.MustNoErr(t, err, step)
	live, cart := r.live(t), r.read(t)
	if len(live) != 1 || live[0].EdgeUUID != trip.Order || trip.None != "" {
		t.Fatalf("%s: answered %+v and %s; want one live trip, the one answered", step, trip, said(live))
	}
	o := live[0]
	if o.NamedBinID == nil || *o.NamedBinID != cart.ID || o.PayloadCode != cart.PayloadCode {
		t.Fatalf("%s: the trip is for bin %v with %q, the cart is %d with %q", step, o.NamedBinID, o.PayloadCode, cart.ID, cart.PayloadCode)
	}
	return o
}

func (r *tripRig) noTrip(t *testing.T, step string, none protocol.NoTrip, trip dispatch.Trip, err error) {
	t.Helper()
	testutil.MustNoErr(t, err, step)
	if live := r.live(t); len(live) != 0 || trip != (dispatch.Trip{None: none}) {
		t.Fatalf("%s: answered %+v and %s; want no trip, %q", step, trip, said(live), none)
	}
}

// ended is order uuid, which must have been skipped as not needed.
func (r *tripRig) ended(t *testing.T, step, uuid string) {
	t.Helper()
	o, err := r.db.GetOrderByUUID(uuid)
	testutil.MustNoErr(t, err, step)
	if o.Status != protocol.StatusSkipped {
		t.Fatalf("%s: the trip that was is %s, want it %s", step, o.Status, protocol.StatusSkipped)
	}
	held, err := r.db.ListReservationsByOrder(o.ID)
	testutil.MustNoErr(t, err, "its holds")
	if len(held) != 0 {
		t.Fatalf("%s: the trip that was still holds %+v", step, held)
	}
}

// waits runs a pass, after which the trip must wait under cause.
func (r *tripRig) waits(t *testing.T, step string, cause dispatch.QueueCause) *orders.Order {
	t.Helper()
	r.pass()
	live := r.live(t)
	if len(live) != 1 || live[0].Status != protocol.StatusQueued || live[0].QueueCause != string(cause) {
		t.Fatalf("%s: after a pass %s; want one trip waiting under %s", step, said(live), cause)
	}
	return live[0]
}

// goes runs a pass, after which a robot must have the trip.
func (r *tripRig) goes(t *testing.T, step string) *orders.Order {
	t.Helper()
	r.pass()
	live := r.live(t)
	if len(live) != 1 || !atTheFleet(live[0]) {
		t.Fatalf("%s: after a pass %s; want one trip with a robot", step, said(live))
	}
	return live[0]
}

func said(live []*orders.Order) string {
	parts := []string{fmt.Sprintf("%d live trip(s)", len(live))}
	for _, o := range live {
		parts = append(parts, fmt.Sprintf("%d %s to %s with %q (cause %q, vendor %q)", o.ID, o.Status, o.DeliveryNode, o.PayloadCode, o.QueueCause, o.VendorOrderID))
	}
	return strings.Join(parts, "; ")
}

// slotsHeld is the slot rows order id holds.
func (r *tripRig) slotsHeld(t *testing.T, id int64) int {
	t.Helper()
	held, err := r.db.ListReservationsByOrder(id)
	testutil.MustNoErr(t, err, "its holds")
	n := 0
	for _, h := range held {
		if h.Kind == reservations.KindSlot {
			n++
		}
	}
	return n
}

// fill puts a bin on the group's one slot; empty takes it off again.
func (r *tripRig) fill(t *testing.T) (empty func()) {
	t.Helper()
	slot, err := r.db.GetNodeByName("SO-S1")
	testutil.MustNoErr(t, err, "the outbound's slot")
	id := createTestBinAtNode(t, r.db, "", slot.ID, "SO-IN-THE-WAY").ID
	return func() {
		_, err := r.db.Exec(`DELETE FROM bins WHERE id = $1`, id)
		testutil.MustNoErr(t, err, "the slot freed")
	}
}

func (r *tripRig) holdsWhatItLoads(t *testing.T) {
	t.Helper()
	testutil.MustNoErr(t, r.db.SetHoldLoaded(r.loader, true, 10), "a loader that holds what it loads")
}

// anotherPart is a second part the window may load.
func (r *tripRig) anotherPart(t *testing.T) string {
	t.Helper()
	code := r.part + "-B"
	_, err := r.db.Exec(`INSERT INTO payloads (code, description, uop_capacity) SELECT $2, description, uop_capacity FROM payloads WHERE code = $1`, r.part, code)
	testutil.MustNoErr(t, err, "a second part")
	return code
}

// TestWindowTrip_EveryWindow: what a PUSH answers at each window, for each cart,
// is the shared rule's answer (tripvectors.Rows), read off the loader's rows.
// MUTATION: leave a column out of loaders.WindowRulesAt.
func TestWindowTrip_EveryWindow(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, _, part := testdb.SetupTestData(t, db)
	eng := newTestEngine(t, db, simulator.New())
	loaders := service.NewLoaderService(db, nil)
	carrier, marker := s2CartType(t, db, "EW-CART")
	win := &nodes.Node{Name: tripvectors.Window, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(win), "the window")
	ngrp, err := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
	testutil.MustNoErr(t, err, "the group type")
	market := &nodes.Node{Name: tripvectors.Market, NodeTypeID: &ngrp.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(market), "the market")
	for i, tc := range tripvectors.Rows {
		t.Run(tc.Name, func(t *testing.T) { // serial: the rows share the window
			slot := &nodes.Node{Name: fmt.Sprintf("EW-S%d", i), NodeTypeID: &storNodeType(t, db).ID, ParentID: &market.ID, Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(slot), "room in the market")
			var loader int64
			var err error
			if tc.Window.TakesBare {
				_, loader, err = loaders.CreateTwoStage(service.TwoStageCreate{Name: "EW " + tc.Name})
			} else {
				loader, err = loaders.CreateLoader(service.LoaderCreate{Name: "EW " + tc.Name, Role: string(tc.Window.Role)})
			}
			testutil.MustNoErr(t, err, "the loader")
			testutil.MustNoErr(t, loaders.SetHome(loader, win.ID, "", "", 0), "its window")
			layout := "shared_window"
			if tc.Window.Home {
				layout = "dedicated_positions"
			}
			_, err = db.Exec(`UPDATE bin_loaders SET role = $2, layout = $3, pulled_directly = $4, outbound_dest = $5 WHERE id = $1`,
				loader, string(tc.Window.Role), layout, tc.Window.PulledDirectly, tc.Window.Outbound)
			testutil.MustNoErr(t, err, "its setup")
			held, typ := "", carrier.ID
			if tc.Cart.Loaded {
				held = part.Code
			}
			if tc.Cart.Bare {
				typ = marker.ID
			}
			cart := createTestBinAtNode(t, db, held, win.ID, fmt.Sprintf("EW-BIN-%d", i))
			_, err = db.Exec(`UPDATE bins SET bin_type_id = $2 WHERE id = $1`, cart.ID, typ)
			testutil.MustNoErr(t, err, "its type")
			cart, err = db.GetBin(cart.ID)
			testutil.MustNoErr(t, err, "the cart")

			trip, err := eng.PushAtWindow(WindowTap{Station: "line-1", NodeID: win.ID, Bin: cart, CoreSends: true})
			testutil.MustNoErr(t, err, "the PUSH")
			to := ""
			if trip.Order != "" {
				o, err := db.GetOrderByUUID(trip.Order)
				testutil.MustNoErr(t, err, "the trip")
				if to = o.DeliveryNode; strings.HasPrefix(to, "EW-S") {
					to = market.Name
				}
			}
			if trip.None != tc.None || to != tc.To {
				t.Errorf("the cart goes to %q, none %q; want %q, %q", to, trip.None, tc.To, tc.None)
			}
			_, err = db.Exec(`UPDATE bins SET node_id = NULL WHERE id = $1`, cart.ID)
			testutil.MustNoErr(t, err, "the window emptied")
			testutil.MustNoErr(t, loaders.RemoveHome(loader, win.ID), "the window given up")
		})
	}
	t.Run("a window no loader names", func(t *testing.T) {
		cart := createTestBinAtNode(t, db, part.Code, win.ID, "EW-BIN-NONE")
		trip, err := eng.PushAtWindow(WindowTap{Station: "line-1", NodeID: win.ID, Bin: cart, CoreSends: true})
		if err != nil || trip != (dispatch.Trip{None: protocol.NoTripNoLoader}) {
			t.Errorf("answered %+v, %v; want %s", trip, err, protocol.NoTripNoLoader)
		}
	})
}

// TestWindowTrip_ClearThenPushEmptyIsOneTrip: a CLEAR makes the empty's trip and
// PUSH, tapped once or more, answers that one, which keeps its place.
func TestWindowTrip_ClearThenPushEmptyIsOneTrip(t *testing.T) {
	t.Parallel()
	r := newTripRig(t, true)
	trip, err := r.clearCart(t)
	first := r.oneTrip(t, "the CLEAR", trip, err)
	for range 3 {
		trip, err = r.push(t)
		if o := r.oneTrip(t, "the PUSH", trip, err); o.ID != first.ID {
			t.Fatalf("the PUSH answered order %d, want the CLEAR's %d", o.ID, first.ID)
		}
	}
	r.goes(t, "the pass")
}

// TestWindowTrip_ASecondLoadReplacesTheTrip: the second count's trip stands and
// the first's has ended, its station told why.
func TestWindowTrip_ASecondLoadReplacesTheTrip(t *testing.T) {
	t.Parallel()
	r := newTripRig(t, false)
	was, err := r.load(t, r.part, 10)
	first := r.oneTrip(t, "the LOAD", was, err)
	trip, err := r.load(t, r.part, 40)
	second := r.oneTrip(t, "the second LOAD", trip, err)
	if second.ID == first.ID {
		t.Fatalf("the second LOAD kept order %d, want a trip of its own", first.ID)
	}
	r.ended(t, "the second LOAD", was.Order)
	var code, detail string
	testutil.MustNoErr(t, r.db.QueryRow(`SELECT code, detail FROM order_history WHERE order_id = $1 ORDER BY id DESC LIMIT 1`, first.ID).Scan(&code, &detail), "its history")
	if code != string(protocol.TermNotNeeded) || !strings.Contains(detail, "loaded again") {
		t.Errorf("the first trip ended as %q, %q; want %q, saying the bin was loaded again", code, detail, protocol.TermNotNeeded)
	}
	r.goes(t, "the pass")
	if b := r.read(t); b.UOPRemaining != 40 {
		t.Errorf("the cart leaves with %d, want 40", b.UOPRemaining)
	}
}

// TestWindowTrip_LoadClearLoadLeavesTheLastPartsTrip: a wrong part loaded,
// cleared and loaded right leaves one trip, of the right part.
func TestWindowTrip_LoadClearLoadLeavesTheLastPartsTrip(t *testing.T) {
	t.Parallel()
	r := newTripRig(t, false)
	other := r.anotherPart(t)
	trip, err := r.load(t, r.part, 10)
	r.oneTrip(t, "the LOAD", trip, err)
	trip, err = r.clearCart(t)
	r.noTrip(t, "the CLEAR", protocol.NoTripEmpty, trip, err)
	trip, err = r.load(t, other, 10)
	if o := r.oneTrip(t, "the second LOAD", trip, err); o.PayloadCode != other {
		t.Errorf("the trip is for %q, want %q", o.PayloadCode, other)
	}
}

// TestWindowTrip_AClearAtALoaderEndsItWithTheOutboundFull: the trip that waited
// for room at the outbound ends with the CLEAR, and no robot comes for the empty
// when room is made.
func TestWindowTrip_AClearAtALoaderEndsItWithTheOutboundFull(t *testing.T) {
	t.Parallel()
	r := newTripRig(t, false)
	empty := r.fill(t)
	was, err := r.load(t, r.part, 10)
	r.oneTrip(t, "the LOAD", was, err)
	r.waits(t, "the outbound full", dispatch.CauseNGRPFull)
	trip, err := r.clearCart(t)
	r.noTrip(t, "the CLEAR", protocol.NoTripEmpty, trip, err)
	r.ended(t, "the CLEAR", was.Order)
	empty()
	r.pass()
	if live := r.live(t); len(live) != 0 {
		t.Errorf("with room at the outbound: %s, want none", said(live))
	}
}

// TestWindowTrip_AStageTwoThatHoldsLoadThenPush: a stage 2 that holds what it
// loads: the bare cart's LOAD makes its trip, which waits for the PUSH, and the
// PUSH sends that trip.
func TestWindowTrip_AStageTwoThatHoldsLoadThenPush(t *testing.T) {
	t.Parallel()
	r := newTripRig(t, false)
	loaders := service.NewLoaderService(r.db, nil)
	_, two, err := loaders.CreateTwoStage(service.TwoStageCreate{Name: "TS"})
	testutil.MustNoErr(t, err, "a two-stage unloader")
	_, err = r.db.Exec(`UPDATE bin_loader_homes SET loader_id = $2 WHERE position_node_id = $1`, r.win, two)
	testutil.MustNoErr(t, err, "its stage-2 window")
	r.loader = two
	r.sendsTo(t, r.out.Name)
	r.holdsWhatItLoads(t)
	_, marker := s2CartType(t, r.db, "TS-CART")
	_, err = r.db.Exec(`UPDATE bins SET bin_type_id = $2 WHERE id = $1`, r.bin, marker.ID)
	testutil.MustNoErr(t, err, "a bare cart")

	trip, err := r.push(t)
	r.noTrip(t, "a PUSH of the bare cart", protocol.NoTripBare, trip, err)
	trip, err = r.load(t, r.part, 10)
	first := r.oneTrip(t, "the LOAD", trip, err)
	r.waits(t, "before the PUSH", dispatch.CauseCartLocked)
	trip, err = r.push(t)
	if o := r.oneTrip(t, "the PUSH", trip, err); o.ID != first.ID {
		t.Fatalf("the PUSH answered order %d, want the LOAD's %d", o.ID, first.ID)
	}
	r.goes(t, "after the PUSH")
}

// TestWindowTrip_AHeldCartHoldsNoSlotUntilThePush: behind the window's hold the
// trip takes nothing at a one-cart outbound, whoever stands there, says it waits
// for the PUSH, and after the PUSH waits for room and then goes.
// MUTATION: leave out the scanner's waitsForItsLock and the pass takes the slot.
func TestWindowTrip_AHeldCartHoldsNoSlotUntilThePush(t *testing.T) {
	t.Parallel()
	r := newTripRig(t, false)
	r.sendsTo(t, "SO-S1")
	r.holdsWhatItLoads(t)
	empty := r.fill(t)
	trip, err := r.load(t, r.part, 10)
	o := r.oneTrip(t, "the LOAD", trip, err)
	if n := r.slotsHeld(t, o.ID); n != 0 {
		t.Errorf("the LOAD's trip holds %d slot(s) before the PUSH, want none", n)
	}
	empty()
	o = r.waits(t, "before the PUSH, with room", dispatch.CauseCartLocked)
	if n := r.slotsHeld(t, o.ID); n != 0 || !strings.Contains(o.QueueReason, "PUSH") {
		t.Errorf("before the PUSH the trip holds %d slot(s) and says %q, want none and that it waits for PUSH", n, o.QueueReason)
	}
	empty = r.fill(t)
	trip, err = r.push(t)
	r.oneTrip(t, "the PUSH", trip, err)
	if b := r.read(t); b.Locked {
		t.Error("after the PUSH the cart is still locked")
	}
	r.waits(t, "after the PUSH, with no room", dispatch.CauseDropoffOccupied)
	empty()
	r.goes(t, "after the PUSH, with room")
}

// TestWindowTrip_APressOnTheCartHoldsIt: a loaded cart's trip waits for room,
// and a CLEAR of the cart is in its station's log, not done yet. With room again
// the trip waits for the press and says so; once Core has closed the press the
// next pass sends it.
// MUTATION: leave out the scanner's waitsForItsPress and the robot takes it.
func TestWindowTrip_APressOnTheCartHoldsIt(t *testing.T) {
	t.Parallel()
	r := newTripRig(t, false)
	r.sendsTo(t, "SO-S1")
	empty := r.fill(t)
	trip, err := r.load(t, r.part, 10)
	r.oneTrip(t, "the LOAD", trip, err)
	r.waits(t, "the LOAD, with no room", dispatch.CauseDropoffOccupied)
	_, err = r.db.Exec(`INSERT INTO edge_registry (station_uid, last_heartbeat) VALUES ('line-1', now())`)
	testutil.MustNoErr(t, err, "the station")
	_, err = r.db.Exec(`INSERT INTO station_acts (station_uid, act, kind, era, row_id, bin_id, stored_at)
		VALUES ('line-1', 'a-1', $1, 1, 1, $2, now())`, protocol.AskBinClear, r.bin)
	testutil.MustNoErr(t, err, "a CLEAR in its log")
	empty()
	o := r.waits(t, "the CLEAR not done", dispatch.CausePressWaits)
	if !strings.Contains(o.QueueReason, "done the press") {
		t.Errorf("the trip says %q, want that it waits for the press", o.QueueReason)
	}
	_, err = r.db.Exec(`UPDATE station_acts SET closed_at = now(), status = $1`, protocol.AnswerRefused)
	testutil.MustNoErr(t, err, "the CLEAR refused")
	r.goes(t, "the CLEAR refused")
}

// TestWindowTrip_ACartAPersonLocked: a LOAD of it is a LOAD, and its trip waits
// until the person unlocks it; a PUSH does not unlock it.
func TestWindowTrip_ACartAPersonLocked(t *testing.T) {
	t.Parallel()
	r := newTripRig(t, false)
	testutil.MustNoErr(t, bins.Lock(r.db.DB, r.bin, "someone"), "a person's lock")
	trip, err := r.load(t, r.part, 10)
	r.oneTrip(t, "the LOAD", trip, err)
	if o := r.waits(t, "locked", dispatch.CauseCartLocked); strings.Contains(o.QueueReason, "PUSH") {
		t.Errorf("the trip says %q: a PUSH does not take a person's lock off", o.QueueReason)
	}
	trip, err = r.push(t)
	r.oneTrip(t, "the PUSH", trip, err)
	r.waits(t, "pushed", dispatch.CauseCartLocked)
	testutil.MustNoErr(t, bins.Unlock(r.db.DB, r.bin), "unlocked")
	r.goes(t, "unlocked")
}

// TestWindowTrip_ACartMovedByHand: a cart found elsewhere while its trip waits
// behind the window's hold ends the trip, held or not; the bins page's Move of a
// cart that has a trip takes the cart and ends the trip.
func TestWindowTrip_ACartMovedByHand(t *testing.T) {
	t.Parallel()
	elsewhere := func(t *testing.T, r *tripRig) *nodes.Node {
		t.Helper()
		n := &nodes.Node{Name: "SO-ELSEWHERE", Enabled: true}
		testutil.MustNoErr(t, r.db.CreateNode(n), "a place elsewhere")
		return n
	}
	t.Run("found elsewhere", func(t *testing.T) {
		t.Parallel()
		r := newTripRig(t, false)
		r.holdsWhatItLoads(t)
		trip, err := r.load(t, r.part, 10)
		r.oneTrip(t, "the LOAD", trip, err)
		_, err = r.db.Exec(`UPDATE bins SET node_id = $2 WHERE id = $1`, r.bin, elsewhere(t, r).ID)
		testutil.MustNoErr(t, err, "the cart found elsewhere")
		r.pass()
		r.ended(t, "found elsewhere", trip.Order)
	})
	t.Run("the page's Move", func(t *testing.T) {
		t.Parallel()
		r := newTripRig(t, false)
		trip, err := r.load(t, r.part, 10)
		r.oneTrip(t, "the LOAD", trip, err)
		_, err = r.eng.CreateBinMove(BinMoveRequest{Selection: BinSelectionByLabel, BinLabel: r.read(t).Label, DestNodeID: elsewhere(t, r).ID, StationID: "page"})
		testutil.MustNoErr(t, err, "the page's Move")
		was, err := r.db.GetOrderByUUID(trip.Order)
		testutil.MustNoErr(t, err, "the trip")
		if live := r.live(t); !protocol.IsTerminal(was.Status) || len(live) != 1 || live[0].DeliveryNode != "SO-ELSEWHERE" {
			t.Errorf("the trip is %s and %s; want it ended and the Move's order alone", was.Status, said(live))
		}
	})
}

// TestWindowTrip_AFixedSetupThenPush: a cart left with no trip is given one by
// PUSH once it has a place to go, by a Core that knows only its rows.
func TestWindowTrip_AFixedSetupThenPush(t *testing.T) {
	t.Parallel()
	r := newTripRig(t, false)
	r.sendsTo(t, "")
	trip, err := r.load(t, r.part, 10)
	r.noTrip(t, "the LOAD", protocol.NoTripNoOutbound, trip, err)
	r.sendsTo(t, r.out.Name)
	r.eng.Stop()
	r.eng = newTestEngine(t, r.db, simulator.New())
	r.holdPasses()
	trip, err = r.push(t)
	r.oneTrip(t, "the PUSH", trip, err)
	r.goes(t, "the pass")
}

// bodies is what a refused tap must leave as it was: the cart and every order
// out of the window.
func (r *tripRig) bodies(t *testing.T) string {
	t.Helper()
	var got string
	testutil.MustNoErr(t, r.db.QueryRow(`SELECT (SELECT b::text FROM bins b WHERE b.id = $1) ||
		COALESCE((SELECT string_agg(o::text, '|' ORDER BY o.id) FROM orders o), '') ||
		COALESCE((SELECT string_agg(r::text, '|' ORDER BY r.id) FROM reservations r), '') ||
		(SELECT COUNT(*) FROM outbox)::text`, r.bin).Scan(&got), "the rows")
	return got
}

// TestWindowTrip_ARobotsTripRefusesAndWritesNothing: once a robot has the trip a
// LOAD and a CLEAR are refused with nothing written, and a PUSH answers the trip.
func TestWindowTrip_ARobotsTripRefusesAndWritesNothing(t *testing.T) {
	t.Parallel()
	r := newTripRig(t, false)
	trip, err := r.load(t, r.part, 10)
	r.oneTrip(t, "the LOAD", trip, err)
	robots := r.goes(t, "the pass")
	before := r.bodies(t)

	_, err = r.load(t, r.part, 40)
	var held *service.HeldCarrierError
	if !errors.As(err, &held) || held.OrderID != robots.ID || held.Waiting {
		t.Errorf("the LOAD answered %v, want it refused naming order %d and its robot", err, robots.ID)
	}
	_, err = r.clearCart(t)
	var coming *dispatch.RobotComingError
	if !errors.As(err, &coming) {
		t.Errorf("the CLEAR answered %v, want it refused for the robot on its way", err)
	}
	if after := r.bodies(t); after != before {
		t.Errorf("a refused tap wrote:\n%s\nwas\n%s", after, before)
	}
	pushed, err := r.push(t)
	r.oneTrip(t, "the PUSH", pushed, err)
	if after := r.bodies(t); after != before {
		t.Errorf("the PUSH of a cart a robot has wrote:\n%s\nwas\n%s", after, before)
	}
}

// olderStationsMove files the move a station of v0.24.2 files after its LOAD: it
// names the part and no bin.
func (r *tripRig) olderStationsMove(t *testing.T, part string) *orders.Order {
	t.Helper()
	win, err := r.db.GetNode(r.win)
	testutil.MustNoErr(t, err, "the window")
	uuid := fmt.Sprintf("older-l2-%d", len(r.moves(t)))
	r.eng.dispatcher.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: uuid, OrderType: dispatch.OrderTypeMove,
		SourceNode: win.Name, DeliveryNode: r.out.Name, PayloadCode: part, Quantity: 1, OriginClass: protocol.OriginClassNoDemand})
	o, err := r.db.GetOrderByUUID(uuid)
	testutil.MustNoErr(t, err, "the older station's move")
	return o
}

// TestWindowTrip_AnOlderStationsMoveIsTheCartsTrip: the move an older station
// filed for the full it loaded names no bin, and waits for room with none
// recorded for it. It is the cart's trip all the same: PUSH answers it, a CLEAR
// ends it. A person's move out of the window that names neither bin nor part is
// not, and stays.
// MUTATION: take the last arm out of tripOutSQL.
func TestWindowTrip_AnOlderStationsMoveIsTheCartsTrip(t *testing.T) {
	t.Parallel()
	r := newTripRig(t, false)
	r.fill(t)
	older := WindowTap{Station: "line-1", NodeID: r.win, Bin: r.read(t)}
	ten := int64(10)
	trip, err := r.eng.LoadAtWindow(older, `{"items":[]}`, r.part, &ten, false)
	if err != nil || trip != (dispatch.Trip{}) || len(r.moves(t)) != 0 {
		t.Fatalf("an older station's LOAD answered %+v, %v and left %v; want the LOAD alone", trip, err, r.moves(t))
	}
	l2 := r.olderStationsMove(t, r.part)
	if l2.NamedBinID != nil || l2.Plan != nil {
		t.Fatalf("fixture: the older station's move names bin %v, plan %+v; want neither", l2.NamedBinID, l2.Plan)
	}
	person := r.olderStationsMove(t, "")

	trip, err = r.push(t)
	if err != nil || trip.Order != l2.EdgeUUID {
		t.Fatalf("the PUSH answered %+v, %v; want the older station's %s", trip, err, l2.EdgeUUID)
	}
	trip, err = r.clearCart(t)
	testutil.MustNoErr(t, err, "the CLEAR")
	r.ended(t, "the CLEAR", l2.EdgeUUID)
	if live := r.live(t); trip != (dispatch.Trip{None: protocol.NoTripEmpty}) || len(live) != 1 || live[0].ID != person.ID {
		t.Errorf("the CLEAR answered %+v and left %s; want the person's move %d alone", trip, said(live), person.ID)
	}
}

// deliveredAndBack is the bin brought back to its window by a person after the trip an older
// station filed for it: a robot has set it down and the station has not
// confirmed yet.
func (r *tripRig) deliveredAndBack(t *testing.T) *orders.Order {
	t.Helper()
	older, ten := WindowTap{Station: "line-1", NodeID: r.win, Bin: r.read(t)}, int64(10)
	var err error
	if r.clear {
		_, err = r.eng.ClearAtWindow(older, nil, bins.StampNone, nil)
	} else {
		_, err = r.eng.LoadAtWindow(older, `{"items":[]}`, r.part, &ten, false)
	}
	testutil.MustNoErr(t, err, "the older station's tap")
	cart := r.read(t)
	r.eng.dispatcher.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: "older-named", OrderType: dispatch.OrderTypeMove, BinID: cart.ID,
		SourceNode: cart.NodeName, DeliveryNode: r.out.Name, PayloadCode: cart.PayloadCode, Quantity: 1, OriginClass: protocol.OriginClassNoDemand})
	o := r.goes(t, "the older station's move")
	for _, state := range []string{"RUNNING", "FINISHED"} {
		r.eng.fleet.(*simulator.SimulatorBackend).DriveState(o.VendorOrderID, state)
	}
	o = awaitOrderStatus(t, r.db, o.ID, protocol.StatusDelivered)
	r.handLifts(t)
	r.handPutsDown(cart.NodeName)
	if back := r.read(t); back.NodeName != cart.NodeName || back.ClaimedBy != nil {
		t.Fatalf("fixture: the bin is at %s, claimed %v; want it free at %s", back.NodeName, back.ClaimedBy != nil, cart.NodeName)
	}
	return o
}

// TestWindowTrip_ADeliveredTripIsOver: a trip that is delivered and not
// confirmed yet takes nothing off the window. A bin back there has its LOAD, its
// CLEAR or its PUSH, each with a trip of its own, and the bins page's Clear ends
// that one; the delivered trip is left to its confirm.
// MUTATION: take the delivered status out of tripOutSQL.
func TestWindowTrip_ADeliveredTripIsOver(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		clear bool
		tap   func(r *tripRig) (dispatch.Trip, error)
	}{
		"LOAD":                {false, func(r *tripRig) (dispatch.Trip, error) { return r.load(t, r.part, 40) }},
		"PUSH at a loader":    {false, func(r *tripRig) (dispatch.Trip, error) { return r.push(t) }},
		"CLEAR":               {true, func(r *tripRig) (dispatch.Trip, error) { return r.clearCart(t) }},
		"PUSH at an unloader": {true, func(r *tripRig) (dispatch.Trip, error) { return r.push(t) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTripRig(t, tc.clear)
			over := r.deliveredAndBack(t)
			trip, err := tc.tap(r)
			live := r.live(t)
			if err != nil || len(live) != 2 || live[0].ID != over.ID || trip.Order != live[1].EdgeUUID {
				t.Fatalf("answered %+v, %v and %s; want a trip of its own beside the delivered %d", trip, err, said(live), over.ID)
			}
			testutil.MustNoErr(t, r.eng.ClearOnPage(r.read(t)), "the page's Clear")
			r.ended(t, "the page's Clear", trip.Order)
			if live := r.live(t); len(live) != 1 || live[0].ID != over.ID || live[0].Status != protocol.StatusDelivered {
				t.Errorf("the page's Clear left %s; want the delivered %d as it was", said(live), over.ID)
			}
		})
	}
}

// TestWindowTrip_AnOlderStationsTapMakesNone: a tap that does not leave the trip
// to Core ends none and writes none, whatever stands.
func TestWindowTrip_AnOlderStationsTapMakesNone(t *testing.T) {
	t.Parallel()
	r := newTripRig(t, true)
	trip, err := r.clearCart(t)
	stands := r.oneTrip(t, "the CLEAR", trip, err)
	trip, err = r.eng.ClearAtWindow(WindowTap{Station: "line-1", NodeID: r.win, Bin: r.read(t)}, nil, bins.StampNone, nil)
	if live := r.live(t); err != nil || trip != (dispatch.Trip{}) || len(live) != 1 || live[0].ID != stands.ID {
		t.Errorf("an older station's CLEAR answered %+v, %v and left %s; want order %d as it was", trip, err, said(live), stands.ID)
	}
}

// TestWindowTrip_CoresClearEndsItAndMakesNone: a Clear on Core's bins page ends
// the trip that waited to take what the bin held, Core's or an older station's,
// and sends no robot; PUSH at the station makes one where the cart owes one. A
// trip a robot has goes on.
func TestWindowTrip_CoresClearEndsItAndMakesNone(t *testing.T) {
	t.Parallel()
	for name, file := range map[string]func(t *testing.T, r *tripRig) string{
		"Core's trip": func(t *testing.T, r *tripRig) string {
			trip, err := r.load(t, r.part, 10)
			return r.oneTrip(t, "the LOAD", trip, err).EdgeUUID
		},
		"an older station's": func(t *testing.T, r *tripRig) string {
			testutil.MustNoErr(t, r.eng.BinService().LoadPayload(r.bin, r.part, nil, protocol.DeclaredByPerson), "a full")
			return r.olderStationsMove(t, r.part).EdgeUUID
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTripRig(t, false)
			empty := r.fill(t)
			was := file(t, r)
			testutil.MustNoErr(t, r.eng.ClearOnPage(r.read(t)), "the page's Clear")
			r.ended(t, "the page's Clear", was)
			empty()
			r.pass()
			trip, err := r.push(t)
			r.noTrip(t, "a PUSH at the loader", protocol.NoTripEmpty, trip, err)
		})
	}
	t.Run("at an unloader, then PUSH", func(t *testing.T) {
		t.Parallel()
		r := newTripRig(t, true)
		testutil.MustNoErr(t, r.eng.ClearOnPage(r.read(t)), "the page's Clear")
		if live := r.live(t); len(live) != 0 {
			t.Fatalf("the page's Clear left %s, want none", said(live))
		}
		trip, err := r.push(t)
		r.oneTrip(t, "the PUSH", trip, err)
		r.goes(t, "the pass")
	})
	t.Run("a trip a robot has", func(t *testing.T) {
		t.Parallel()
		r := newTripRig(t, false)
		trip, err := r.load(t, r.part, 10)
		r.oneTrip(t, "the LOAD", trip, err)
		robots := r.goes(t, "the pass")
		testutil.MustNoErr(t, r.eng.ClearOnPage(r.read(t)), "the page's Clear")
		if live := r.live(t); len(live) != 1 || live[0].ID != robots.ID || r.read(t).PayloadCode != "" {
			t.Errorf("the page's Clear left %s and a bin with %q; want it cleared and the robot's trip %d on", said(live), r.read(t).PayloadCode, robots.ID)
		}
	})
}

// secondWindow gives the rig's loader another window with a bin of its own, and
// returns a rig on it.
func (r *tripRig) secondWindow(t *testing.T) *tripRig {
	t.Helper()
	win := &nodes.Node{Name: "SO-WIN-2", Enabled: true}
	testutil.MustNoErr(t, r.db.CreateNode(win), "a second window")
	testutil.MustNoErr(t, service.NewLoaderService(r.db, nil).SetHome(r.loader, win.ID, "", "", 1), "a second window")
	rig := *r.sendOutRig
	rig.win, rig.bin = win.ID, createTestBinAtNode(t, r.db, "", win.ID, "SO-BIN-2").ID
	return &tripRig{sendOutRig: &rig, passing: r.passing}
}

// TestWindowTrip_AnotherCartsTripHasTheSamePlace: two carts for one one-cart
// outbound, tapped one after the other or at once: both have their trip, one
// holds the place, the other waits for it and is not turned away.
func TestWindowTrip_AnotherCartsTripHasTheSamePlace(t *testing.T) {
	t.Parallel()
	for name, tap := range map[string]func(one, two func()){
		"one after the other": func(one, two func()) { one(); two() },
		"at once": func(one, two func()) {
			var wg sync.WaitGroup
			for _, f := range []func(){one, two} {
				wg.Add(1)
				go func() { defer wg.Done(); f() }()
			}
			wg.Wait()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			one := newTripRig(t, false)
			one.sendsTo(t, "SO-S1")
			two := one.secondWindow(t)
			trips, errs := make([]dispatch.Trip, 2), make([]error, 2)
			tap(func() { trips[0], errs[0] = one.load(t, one.part, 10) }, func() { trips[1], errs[1] = two.load(t, two.part, 10) })
			a, b := one.oneTrip(t, "the first LOAD", trips[0], errs[0]), two.oneTrip(t, "the second LOAD", trips[1], errs[1])
			if n, m := one.slotsHeld(t, a.ID), two.slotsHeld(t, b.ID); n+m != 1 {
				t.Errorf("the trips hold %d and %d of the one place, want one of them to hold it", n, m)
			}
			one.pass()
			if a, b := one.live(t)[0], two.live(t)[0]; atTheFleet(a) == atTheFleet(b) {
				t.Errorf("after a pass: %s; %s; want one gone and one waiting", said([]*orders.Order{a}), said([]*orders.Order{b}))
			}
		})
	}
}

// TestWindowTrip_TwoTapsAtOnce: two CLEARs of one full at a stage 1 at once,
// whose stamp locks the cart's row after its trip is written: neither errs, and
// one trip stands. The first's trip names the cart, and so does the second's,
// which waits for it. TestSendOut_TwoTapsMakeOneOrder is a LOAD's and a plain
// CLEAR's.
// MUTATION: lock the cart's row FOR UPDATE in ResolveBareStampTx.
func TestWindowTrip_TwoTapsAtOnce(t *testing.T) {
	t.Parallel()
	r := newTripRig(t, true)
	carrier, _ := s2CartType(t, r.db, "TT-CART")
	_, err := r.db.Exec(`UPDATE bins SET bin_type_id = $2 WHERE id = $1`, r.bin, carrier.ID)
	testutil.MustNoErr(t, err, "the cart's type")
	tx, err := r.db.Begin()
	testutil.MustNoErr(t, err, "begin")
	defer tx.Rollback() //nolint:errcheck // no-op after the rollback below
	var id int64
	testutil.MustNoErr(t, tx.QueryRow(`SELECT id FROM bins WHERE id = $1 FOR NO KEY UPDATE`, r.bin).Scan(&id), "hold the bin's row")
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := onceMore(func() (dispatch.Trip, error) {
				trip, err := r.eng.ClearAtWindow(r.tapped(t), nil, bins.StampMarker, nil)
				return trip, err
			})
			errs <- err
		}()
	}
	waitForLockWaiters(t, r.db, 2)
	testutil.MustNoErr(t, tx.Rollback(), "let the taps go")
	for range 2 {
		testutil.MustNoErr(t, <-errs, "a CLEAR")
	}
	if live := r.live(t); len(live) != 1 {
		t.Errorf("the CLEARs left %s, want one", said(live))
	}
}

// TestWindowTrip_ATapThatLookedTooEarlyGoesOnceMore: a tap has read a loader's
// full with no trip out, and waits for the bin's row while another tap's work on
// it commits. Its first run writes nothing. A CLEAR then ends the trip a PUSH
// made meanwhile, and nothing else would tell it: a loader's CLEAR takes no hold
// for a PUSH's to stand against. So does the bins page's. A PUSH then finds the
// empty a CLEAR left and makes no trip, where its first run would have sent the
// part that is gone.
// MUTATION: have AnotherTripOutTx answer false (the CLEARs), and leave the
// generation out of cartStandsTx (the PUSH).
func TestWindowTrip_ATapThatLookedTooEarlyGoesOnceMore(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// The other tap's work: on tx, which has the bin's row, and not to be seen
		// until it commits (cleared), or written once the tap waits (pushed).
		cleared, pushed bool
		tap             func(r *tripRig) (dispatch.Trip, error)
	}{
		{name: "a CLEAR behind a PUSH", pushed: true, tap: func(r *tripRig) (dispatch.Trip, error) {
			trip, err := r.eng.ClearAtWindow(r.tapped(t), nil, bins.StampNone, nil)
			return trip, err
		}},
		{name: "the bins page's Clear behind a PUSH", pushed: true, tap: func(r *tripRig) (dispatch.Trip, error) {
			return dispatch.Trip{None: protocol.NoTripEmpty}, r.eng.ClearOnPage(r.tapped(t).Bin)
		}},
		{name: "a PUSH behind a CLEAR", cleared: true, tap: func(r *tripRig) (dispatch.Trip, error) {
			return r.eng.PushAtWindow(r.tapped(t))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newTripRig(t, false)
			r.sendsTo(t, "")
			trip, err := r.load(t, r.part, 10)
			r.noTrip(t, "the LOAD", protocol.NoTripNoOutbound, trip, err)
			r.sendsTo(t, r.out.Name)
			tx, err := r.db.Begin()
			testutil.MustNoErr(t, err, "begin")
			defer tx.Rollback() //nolint:errcheck // no-op after the commit below
			var id int64
			testutil.MustNoErr(t, tx.QueryRow(`SELECT id FROM bins WHERE id = $1 FOR NO KEY UPDATE`, r.bin).Scan(&id), "hold the bin's row")
			if tc.cleared {
				_, err := r.eng.binManifest.ClearForReuseAtTx(tx, r.bin, nil, audit.OpClearForReuse, "test", protocol.DeclaredByLifecycle, nil, nil)
				testutil.MustNoErr(t, err, "the other tap's CLEAR")
			}
			done := make(chan struct{})
			runs := 0
			go func() {
				defer close(done)
				trip, err = onceMore(func() (dispatch.Trip, error) { runs++; return tc.tap(r) })
			}()
			waitForTapsAtTheBin(t, r.db, 1)
			var push *orders.Order
			if tc.pushed {
				push = testdb.CreateOrder(t, r.db, func(o *orders.Order) {
					o.OrderType, o.SourceNode, o.DeliveryNode = protocol.OrderTypeMove, r.tapped(t).Bin.NodeName, r.out.Name
					o.NamedBinID, o.PayloadCode = &r.bin, r.part
				})
			}
			testutil.MustNoErr(t, tx.Commit(), "the other tap commits")
			<-done
			r.noTrip(t, tc.name, protocol.NoTripEmpty, trip, err)
			if push != nil {
				r.ended(t, tc.name, push.EdgeUUID)
			}
			if part := r.read(t).PayloadCode; runs != 2 || part != "" {
				t.Errorf("the tap ran %d time(s) and the bin holds %q, want two runs and an empty", runs, part)
			}
		})
	}
}

// TestWindowTrip_AnotherOrderTakesTheCartMeanwhile: a line's order that holds a
// bin softly keeps it against a LOAD. A CLEAR takes it out loud, also when the
// hold was written after the CLEAR had looked: the CLEAR runs once more.
func TestWindowTrip_AnotherOrderTakesTheCartMeanwhile(t *testing.T) {
	t.Parallel()
	t.Run("a LOAD", func(t *testing.T) {
		t.Parallel()
		r := newTripRig(t, false)
		testdb.StrangerHolds(t, r.db, r.bin)
		before := r.bodies(t)
		_, err := r.load(t, r.part, 10)
		var held *service.HeldCarrierError
		if after := r.bodies(t); !errors.As(err, &held) || !held.Waiting || after != before {
			t.Errorf("answered %v, want it refused for the order that waits for the bin and nothing written", err)
		}
	})
	t.Run("a CLEAR that had looked", func(t *testing.T) {
		t.Parallel()
		r := newTripRig(t, true)
		line := testdb.CreateOrder(t, r.db, func(o *orders.Order) { o.Status = protocol.StatusQueued })
		tx, err := r.db.Begin()
		testutil.MustNoErr(t, err, "begin")
		defer tx.Rollback() //nolint:errcheck // no-op after the commit below
		testutil.MustNoErr(t, reservations.Acquire(tx, line.ID, line.ID, r.bin, "test"), "the line's hold, not yet committed")
		done := make(chan struct{})
		var trip dispatch.Trip
		var terr error
		runs := 0
		go func() {
			defer close(done)
			trip, terr = onceMore(func() (dispatch.Trip, error) {
				runs++
				trip, err := r.eng.ClearAtWindow(r.tapped(t), nil, bins.StampNone, nil)
				return trip, err
			})
		}()
		waitForLockWaiters(t, r.db, 1)
		testutil.MustNoErr(t, tx.Commit(), "the line's hold")
		<-done
		o := r.oneTrip(t, "the CLEAR", trip, terr)
		var holder int64
		testutil.MustNoErr(t, r.db.QueryRow(`SELECT order_id FROM reservations WHERE bin_id = $1`, r.bin).Scan(&holder), "who holds the bin")
		if runs != 2 || holder != o.ID {
			t.Errorf("the CLEAR ran %d time(s) and order %d holds the bin; want two runs and the trip %d", runs, holder, o.ID)
		}
	})
}

// TestWindowTrip_ATapAndTheHandNeitherErrs: a tap and the scanner's hand reach
// for one trip at once, many times and both ways round. Neither errs, and
// either the hand has the trip and the tap was refused with nothing written, or
// the tap has replaced it; the cart keeps its parts. The cart's row is held by
// the test until both wait, so they do meet.
// MUTATION: lock the cart's row at the head of tapRun.first, the order a LOAD
// took them in while its trip was written after it.
func TestWindowTrip_ATapAndTheHandNeitherErrs(t *testing.T) {
	t.Parallel()
	const rounds = 6
	for name, handFirst := range map[string]bool{"the hand first": true, "the tap first": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTripRig(t, false)
			var refused, replaced int
			for round := range rounds {
				trip, err := r.load(t, r.part, 10)
				was := r.oneTrip(t, "the LOAD", trip, err)
				tx, err := r.db.Begin()
				testutil.MustNoErr(t, err, "begin")
				var id int64
				testutil.MustNoErr(t, tx.QueryRow(`SELECT id FROM bins WHERE id = $1 FOR NO KEY UPDATE`, r.bin).Scan(&id), "hold the bin's row")
				var wg sync.WaitGroup
				var tapped dispatch.Trip
				var terr error
				n := int64(20 + round)
				hand := func() { defer wg.Done(); r.pass() }
				tap := func() { defer wg.Done(); tapped, terr = r.load(t, r.part, n) }
				first, second := tap, hand
				if handFirst {
					first, second = hand, tap
				}
				wg.Add(2)
				go first()
				waitForLockWaiters(t, r.db, 1)
				go second()
				waitForLockWaiters(t, r.db, 2)
				testutil.MustNoErr(t, tx.Rollback(), "let them go")
				wg.Wait()

				live, b := r.live(t), r.read(t)
				var held *service.HeldCarrierError
				switch {
				case errors.As(terr, &held):
					refused++
					if len(live) != 1 || live[0].ID != was.ID || !atTheFleet(live[0]) || b.UOPRemaining != 10 || b.PayloadCode != r.part {
						t.Fatalf("round %d: refused, and %s, the bin with %d of %q; want the robot's trip %d and the first count", round, said(live), b.UOPRemaining, b.PayloadCode, was.ID)
					}
				case terr == nil:
					replaced++
					if len(live) != 1 || live[0].EdgeUUID != tapped.Order || b.UOPRemaining != int(n) || b.PayloadCode != r.part {
						t.Fatalf("round %d: %s, the bin with %d of %q; want the tap's trip and its count %d", round, said(live), b.UOPRemaining, b.PayloadCode, n)
					}
				default:
					t.Fatalf("round %d: the tap answered %v", round, terr)
				}
				var failed int
				testutil.MustNoErr(t, r.db.QueryRow(`SELECT COUNT(*) FROM orders WHERE status = 'failed'`).Scan(&failed), "failed orders")
				if failed != 0 {
					t.Fatalf("round %d: %d order(s) failed", round, failed)
				}
				r.startOver(t)
			}
			// The hand logs an error it meets and leaves the order to the next pass,
			// so the database says whether it was ever a deadlock's loser.
			var deadlocks int
			testutil.MustNoErr(t, r.db.QueryRow(`SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()`).Scan(&deadlocks), "deadlocks")
			if deadlocks != 0 {
				t.Errorf("the tap and the hand deadlocked %d time(s)", deadlocks)
			}
			if handFirst && refused != rounds || !handFirst && replaced != rounds {
				t.Errorf("%d refused and %d replaced of %d: the two did not meet as the round has them", refused, replaced, rounds)
			}
		})
	}
}

// startOver ends every order and leaves the bin at the window as an empty.
func (r *tripRig) startOver(t *testing.T) {
	t.Helper()
	for _, q := range []string{
		`DELETE FROM reservations`, `UPDATE orders SET status = 'cancelled', vendor_order_id = ''`, `UPDATE nodes SET claimed_by = NULL`,
		`UPDATE bins SET claimed_by = NULL, payload_code = '', uop_remaining = 0, manifest = NULL, manifest_confirmed = false`,
	} {
		_, err := r.db.Exec(q)
		testutil.MustNoErr(t, err, q)
	}
}
