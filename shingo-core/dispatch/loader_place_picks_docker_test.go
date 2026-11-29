//go:build docker

package dispatch

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/parkvectors"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

// loader_place_picks_docker_test.go — what each of loader placement's choose
// points picks, with nothing held and under each hold it respects.
//
// Loader placement (loader_place.go) walks a trip's set-downs and chooses a
// landing node for each one at a loader member at these points:
//
//   - the member the set-down is pointed at, when it is clear at its step (the
//     slot book, crediting the trip's own earlier lift and its live sibling's
//     plan) and nothing else is in flight to it (placeSetDown, ClearAtStep);
//   - the carrier's own home, when it does not belong where it was pointed
//     (homeForPayload);
//   - another free home of the cart's part (homeForPayload), then the buffers
//     the trip does not already set down at, in member order, then wait
//     (placeForLoader);
//   - for the last drop, the member a partner's committed lift empties
//     (placeVacated);
//   - quality containment's divert to a concrete node (placeForContainment).
//
// Each row puts one hold on the node the choose point would otherwise take, and
// names where the leg lands. The holds here are the ones placement reads: a bin
// standing on the node, another order on its way there holding a claimed bin,
// the order's own plan delivering there first, a carrier that does not belong,
// and another order's slot reservation or hard claim on it.
//
// A LIVE ORDER THAT ONLY NAMES THE NODE IS NOT A HOLD for a loader, and the
// rows marked "named by a live order" pin that it is not. For a loader the
// first to claim goes (CheckDropoffCapacity's doc): two returns waiting on one
// empty home each name it, and counting the name would keep both off it, and a
// return that gave its home up to a refill merely naming it is link 2 of the
// 2026-08-26 chain (TestSpringfieldIncident_ReturnHoldsHome_ReplenishYields).

// pickFixture is parkFixture with a second buffer after the first in member
// order, so a refused first buffer shows which way the walk goes.
type pickFixture struct {
	home, buffer, buffer2, outbound *nodes.Node
	loaderID                        int64
}

func newPickFixture(t *testing.T, db *store.DB) *pickFixture {
	t.Helper()
	home, buffer, outbound, loaderID := parkFixture(t, db)
	b2 := prNode(t, db, "LX-B2")
	testutil.MustNoErr(t, db.UpsertLoaderHome(store.LoaderHome{LoaderID: loaderID, PositionNodeID: b2.ID,
		Kind: loaders.HomeKindBuffer}), "second buffer")
	return &pickFixture{home: home, buffer: buffer, buffer2: b2, outbound: outbound, loaderID: loaderID}
}

// fill stands a bin on n that nobody is coming for.
func (fx *pickFixture) fill(t *testing.T, db *store.DB, n *nodes.Node, label string) {
	t.Helper()
	makeLoaderBin(t, db, "PART-X", n.ID, label, 4, time.Now().UTC())
}

// landed names where placement left the leg: "wait:<node>" for a wait, else the
// fixture role of its delivery node.
func (fx *pickFixture) landed(o *orders.Order, wait string, own *nodes.Node) string {
	if wait != "" {
		return "wait:" + fx.role(wait, own)
	}
	return fx.role(o.DeliveryNode, own)
}

func (fx *pickFixture) role(name string, own *nodes.Node) string {
	switch {
	case name == fx.home.Name:
		return "home"
	case name == fx.buffer.Name:
		return "buffer"
	case name == fx.buffer2.Name:
		return "buffer2"
	case name == fx.outbound.Name:
		return "outbound"
	case own != nil && name == own.Name:
		return "own-home"
	}
	return name
}

type pickCase struct {
	point string // the choose point, as loader_place.go names it
	hold  string
	// place builds the leg, applies the hold, runs placement, and returns where
	// the leg landed.
	place func(t *testing.T, db *store.DB, d *Dispatcher, fx *pickFixture) string
	want  string
}

// placeReturn: a swap's return coming back to the home from a line, linked to
// its supply sibling when linked is set.
func placeReturn(linked bool, hold func(t *testing.T, db *store.DB, fx *pickFixture)) func(*testing.T, *store.DB, *Dispatcher, *pickFixture) string {
	return func(t *testing.T, db *store.DB, d *Dispatcher, fx *pickFixture) string {
		line := prNode(t, db, "PICK-LINE")
		if hold != nil {
			hold(t, db, fx)
		}
		ret, steps := parkSwapPair(t, db, fx.home.Name, line.Name, linked)
		wait := d.placeForDedicatedLoader(ret, steps, nil)
		return fx.landed(ret, wait, nil)
	}
}

// placeSupplyWithWait: a leg the capacity gate judges — a supply from staging
// to the home with a wait in its plan and no process node, so its role reads
// as not-a-return.
func placeSupplyWithWait(hold func(t *testing.T, db *store.DB, fx *pickFixture)) func(*testing.T, *store.DB, *Dispatcher, *pickFixture) string {
	return func(t *testing.T, db *store.DB, d *Dispatcher, fx *pickFixture) string {
		staging := prNode(t, db, "PICK-STAGE")
		if hold != nil {
			hold(t, db, fx)
		}
		o := testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.EdgeUUID, o.StationUID, o.OrderType, o.Status = "pick-supply", "test", OrderTypeComplex, "staged"
			o.SourceNode, o.DeliveryNode, o.PayloadCode = staging.Name, fx.home.Name, "PART-X"
		})
		steps := []resolvedStep{vsWait(staging.Name), vsPick(staging.Name), vsDrop(fx.home.Name)}
		wait := d.placeForDedicatedLoader(o, steps, nil)
		return fx.landed(o, wait, nil)
	}
}

// placeMismatch: a return carrying a PART-Y carrier to PART-X's home, whose own
// carrier the sibling lifts. PART-Y's own home is a second pinned member.
func placeMismatch(hold func(t *testing.T, db *store.DB, fx *pickFixture, own *nodes.Node)) func(*testing.T, *store.DB, *Dispatcher, *pickFixture) string {
	return func(t *testing.T, db *store.DB, d *Dispatcher, fx *pickFixture) string {
		own, line := mismatchFixture(t, db, fx.loaderID, "PICK-LINE-MM")
		makeLoaderBin(t, db, "PART-Y", line.ID, "outgoing-carrier", 72, time.Now().UTC())
		fx.fill(t, db, fx.home, "sibling-lifts-this")
		if hold != nil {
			hold(t, db, fx, own)
		}
		ret, steps := parkSwapPair(t, db, fx.home.Name, line.Name, true)
		wait := d.placeForDedicatedLoader(ret, steps, nil)
		return fx.landed(ret, wait, own)
	}
}

// placeVacatedPair: a return whose home holds a carrier nobody lifts and whose
// buffers are both full, while its supply partner's committed lift takes the
// first buffer's only bin.
func placeVacatedPair(hold func(t *testing.T, db *store.DB, fx *pickFixture)) func(*testing.T, *store.DB, *Dispatcher, *pickFixture) string {
	return func(t *testing.T, db *store.DB, d *Dispatcher, fx *pickFixture) string {
		line := prNode(t, db, "PICK-VS-LINE")
		now := time.Now().UTC()
		makeLoaderBin(t, db, "PART-X", fx.home.ID, "vs-home-full", 10, now)
		partial := makeLoaderBin(t, db, "PART-X", fx.buffer.ID, "vs-partial", 4, now.Add(-time.Hour))
		fx.fill(t, db, fx.buffer2, "vs-buffer2-full")
		makeLoaderBin(t, db, "PART-X", line.ID, "vs-resident", 3, now)
		if hold != nil {
			hold(t, db, fx)
		}
		supply, ret, steps := vsPairRows(t, db, "pick-vs", line.Name, fx.buffer.Name, fx.home.Name)
		pc := vsLift(t, db, supply, partial.ID, fx.buffer.Name)
		wait := d.placeForDedicatedLoader(ret, steps, pc)
		return fx.landed(ret, wait, nil)
	}
}

// placeEarlierDrop: a part change's shape, which sets the line's cart down at
// the home on its way (pickup line, dropoff home, pickup stage, then its last
// drop: the outbound, or lastAt). Where the set-down at the home landed.
func placeEarlierDrop(lastAt func(fx *pickFixture) *nodes.Node, hold func(t *testing.T, db *store.DB, fx *pickFixture)) func(*testing.T, *store.DB, *Dispatcher, *pickFixture) string {
	return func(t *testing.T, db *store.DB, d *Dispatcher, fx *pickFixture) string {
		line, stage := prNode(t, db, "PICK-ED-LINE"), prNode(t, db, "PICK-ED-STAGE")
		if hold != nil {
			hold(t, db, fx)
		}
		last := fx.outbound
		if lastAt != nil {
			last = lastAt(fx)
		}
		o := testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.EdgeUUID, o.StationUID, o.OrderType, o.Status = "pick-earlier", "test", OrderTypeComplex, "staged"
			o.SourceNode, o.DeliveryNode, o.PayloadCode, o.ProcessNode = line.Name, last.Name, "PART-X", line.Name
		})
		steps := []resolvedStep{vsWait(line.Name), vsPick(line.Name), vsDrop(fx.home.Name), vsPick(stage.Name),
			vsDrop(last.Name)}
		if wait := d.placeForDedicatedLoader(o, steps, nil); wait != "" {
			return "wait:" + fx.role(wait, nil)
		}
		return fx.role(steps[2].Node, nil)
	}
}

func inFlightTo(n func(fx *pickFixture) *nodes.Node) func(t *testing.T, db *store.DB, fx *pickFixture) {
	return func(t *testing.T, db *store.DB, fx *pickFixture) {
		makeInFlightTo(t, db, "pick-inbound-"+n(fx).Name, n(fx).Name)
	}
}

func binOn(n func(fx *pickFixture) *nodes.Node) func(t *testing.T, db *store.DB, fx *pickFixture) {
	return func(t *testing.T, db *store.DB, fx *pickFixture) {
		fx.fill(t, db, n(fx), "pick-occupant-"+n(fx).Name)
	}
}

func both(a, b func(t *testing.T, db *store.DB, fx *pickFixture)) func(t *testing.T, db *store.DB, fx *pickFixture) {
	return func(t *testing.T, db *store.DB, fx *pickFixture) {
		a(t, db, fx)
		b(t, db, fx)
	}
}

// reservedBy puts another order's slot reservation on the node: pending, or
// confirmed when confirm is set.
func reservedBy(n func(fx *pickFixture) *nodes.Node, confirm bool) func(t *testing.T, db *store.DB, fx *pickFixture) {
	return func(t *testing.T, db *store.DB, fx *pickFixture) {
		h := strangerOrder(t, db, "pick-res-"+n(fx).Name)
		testutil.MustNoErr(t, db.ReserveSlot(n(fx).ID, h.ID), "reserve "+n(fx).Name)
		if confirm {
			testdb.SeedDispatched(t, db, h.ID, "sg-"+h.EdgeUUID) // (C1.5: a confirmed holder is dispatched)
			testutil.MustNoErr(t, db.ConfirmSlotReservation(n(fx).ID, h.ID), "confirm the reservation")
		}
	}
}

// hardClaimedBy puts another order's hard claim on the node.
func hardClaimedBy(n func(fx *pickFixture) *nodes.Node) func(t *testing.T, db *store.DB, fx *pickFixture) {
	return func(t *testing.T, db *store.DB, fx *pickFixture) {
		h := strangerOrder(t, db, "pick-claim-"+n(fx).Name, asDispatched) // (C1.5: a claimant is dispatched)
		testutil.MustNoErr(t, db.ReserveSlot(n(fx).ID, h.ID), "reserve "+n(fx).Name)
		testutil.MustNoErr(t, db.ConfirmSlotClaim(n(fx).ID, h.ID, nil), "hard-claim "+n(fx).Name)
	}
}

// namedBy points a live order at the node that holds no claim and no
// reservation: it names the node and nothing more.
func namedBy(n func(fx *pickFixture) *nodes.Node) func(t *testing.T, db *store.DB, fx *pickFixture) {
	return func(t *testing.T, db *store.DB, fx *pickFixture) {
		testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.EdgeUUID, o.StationUID, o.OrderType, o.Status = "pick-named-"+n(fx).Name, "test", OrderTypeComplex, StatusQueued
			o.DeliveryNode = n(fx).Name
		})
	}
}

func homeOf(fx *pickFixture) *nodes.Node    { return fx.home }
func bufferOf(fx *pickFixture) *nodes.Node  { return fx.buffer }
func buffer2Of(fx *pickFixture) *nodes.Node { return fx.buffer2 }

var loaderPickCases = []pickCase{
	// A return whose home is clear: the in-flight count alone.
	{point: "return-home-clear", hold: "none", want: "home",
		place: placeReturn(true, nil)},
	{point: "return-home-clear", hold: "bin the sibling lifts", want: "home",
		place: placeReturn(true, binOn(homeOf))},
	{point: "return-home-clear", hold: "in-flight to home", want: "buffer",
		place: placeReturn(true, inFlightTo(homeOf))},

	// The full capacity gate on the home: bins and in-flight.
	{point: "home-capacity-gate", hold: "none", want: "home",
		place: placeSupplyWithWait(nil)},
	{point: "home-capacity-gate", hold: "bin on home", want: "buffer",
		place: placeSupplyWithWait(binOn(homeOf))},
	{point: "home-capacity-gate", hold: "in-flight to home", want: "buffer",
		place: placeSupplyWithWait(inFlightTo(homeOf))},
	{point: "home-capacity-gate", hold: "return, carrier nobody lifts", want: "buffer",
		place: placeReturn(false, binOn(homeOf))},

	// homeForPayload: the carrier's own home, by the full capacity gate.
	{point: "own-home", hold: "none", want: "own-home",
		place: placeMismatch(nil)},
	{point: "own-home", hold: "bin on own home", want: "buffer",
		place: placeMismatch(func(t *testing.T, db *store.DB, fx *pickFixture, own *nodes.Node) {
			makeLoaderBin(t, db, "PART-Y", own.ID, "own-home-occupied", 500, time.Now().UTC())
		})},
	{point: "own-home", hold: "in-flight to own home", want: "buffer",
		place: placeMismatch(func(t *testing.T, db *store.DB, fx *pickFixture, own *nodes.Node) {
			makeInFlightTo(t, db, "pick-inbound-own", own.Name)
		})},

	// placeForLoader: buffers in member order by the full capacity gate, else
	// wait on the home. (The first two rode Pattern A's leg until brief J J3,
	// which deleted it; they take a return whose home holds a cart nobody lifts.)
	{point: "buffer-walk", hold: "bin on first buffer", want: "buffer2",
		place: placeReturn(false, both(binOn(homeOf), binOn(bufferOf)))},
	{point: "buffer-walk", hold: "in-flight to first buffer", want: "buffer2",
		place: placeReturn(false, both(binOn(homeOf), inFlightTo(bufferOf)))},
	{point: "buffer-walk", hold: "every buffer taken, order points at home", want: "wait:home",
		place: placeReturn(false, both(binOn(homeOf), both(binOn(bufferOf), binOn(buffer2Of))))},

	// placeVacated: the member a partner's committed lift empties, refused by an
	// in-flight order there.
	{point: "vacated", hold: "none", want: "buffer",
		place: placeVacatedPair(nil)},
	{point: "vacated", hold: "in-flight to the vacated buffer", want: "wait:home",
		place: placeVacatedPair(inFlightTo(bufferOf))},

	// ── Another order's slot reservation or hard claim (owner ruling 2026-10-03:
	// a loader takes the same check as every other chooser). Each of these
	// picked the held node before, and the claim door refused it on every pass.

	// A: a held home sends the bin to a buffer.
	{point: "return-home-clear", hold: "pending reservation on home", want: "buffer",
		place: placeReturn(true, reservedBy(homeOf, false))},
	{point: "return-home-clear", hold: "hard claim on home", want: "buffer",
		place: placeReturn(true, hardClaimedBy(homeOf))},
	{point: "home-capacity-gate", hold: "pending reservation on home", want: "buffer",
		place: placeSupplyWithWait(reservedBy(homeOf, false))},
	{point: "home-capacity-gate", hold: "hard claim on home", want: "buffer",
		place: placeSupplyWithWait(hardClaimedBy(homeOf))},
	{point: "own-home", hold: "pending reservation on own home", want: "buffer",
		place: placeMismatch(func(t *testing.T, db *store.DB, fx *pickFixture, own *nodes.Node) {
			reservedBy(func(*pickFixture) *nodes.Node { return own }, false)(t, db, fx)
		})},

	// H: a held first buffer picks the second (on a return whose home holds a
	// cart nobody lifts since brief J J3, as above).
	{point: "buffer-walk", hold: "pending reservation on first buffer", want: "buffer2",
		place: placeReturn(false, both(binOn(homeOf), reservedBy(bufferOf, false)))},
	{point: "buffer-walk", hold: "hard claim on first buffer", want: "buffer2",
		place: placeReturn(false, both(binOn(homeOf), hardClaimedBy(bufferOf)))},

	// C: the only free buffer held, the order pointing at the home: it waits.
	// So does a vacated buffer another order holds.
	{point: "buffer-walk", hold: "only free buffer reserved, order points at home", want: "wait:home",
		place: placeReturn(false, both(binOn(homeOf), both(binOn(buffer2Of), reservedBy(bufferOf, false))))},
	{point: "vacated", hold: "pending reservation on the vacated buffer", want: "wait:home",
		place: placeVacatedPair(reservedBy(bufferOf, false))},

	// ── Named by a live order that holds nothing: NOT a hold for a loader. These
	// land exactly where they did before the ruling (cases D, E and F of the
	// polish-loader report).
	{point: "return-home-clear", hold: "home named by a live order", want: "home",
		place: placeReturn(true, namedBy(homeOf))},
	{point: "home-capacity-gate", hold: "home named by a live order", want: "home",
		place: placeSupplyWithWait(namedBy(homeOf))},
	{point: "buffer-walk", hold: "only free buffer named by a live order, order points at home", want: "buffer",
		place: placeReturn(false, both(binOn(homeOf), both(binOn(buffer2Of), namedBy(bufferOf))))},
	{point: "vacated", hold: "vacated buffer named by a live order", want: "buffer",
		place: placeVacatedPair(namedBy(bufferOf))},

	// A set-down before the plan's last, at a member (brief H; one walk since
	// brief J J3): clear at its step, else the buffers the plan does not already
	// set down at, in member order, else wait on the member.
	{point: "earlier-drop", hold: "none", want: "home",
		place: placeEarlierDrop(nil, nil)},
	{point: "earlier-drop", hold: "bin on home", want: "buffer",
		place: placeEarlierDrop(nil, binOn(homeOf))},
	{point: "earlier-drop", hold: "in-flight to home", want: "buffer",
		place: placeEarlierDrop(nil, inFlightTo(homeOf))},
	{point: "earlier-drop", hold: "bin on home, the plan's last drop on the first buffer", want: "buffer2",
		place: placeEarlierDrop(bufferOf, binOn(homeOf))},
	{point: "earlier-drop", hold: "bin on home and on both buffers", want: "wait:home",
		place: placeEarlierDrop(nil, both(binOn(homeOf), both(binOn(bufferOf), binOn(buffer2Of))))},
}

// TestLoaderPlacementPicks pins every loader-placement pick as it stands, so a
// change to how placement tests a node shows exactly which picks moved.
func TestLoaderPlacementPicks(t *testing.T) {
	t.Parallel()
	for i, c := range loaderPickCases {
		c := c
		t.Run(fmt.Sprintf("%02d %s/%s", i, c.point, c.hold), func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			fx := newPickFixture(t, db)
			d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
			if got := c.place(t, db, d, fx); got != c.want {
				t.Fatalf("%s under %q landed at %s, want %s", c.point, c.hold, got, c.want)
			}
		})
	}
}

// TestContainmentPlacementPicks pins quality containment's divert: a concrete
// containment node takes the leg when the capacity gate passes and parks it
// when a bin stands there or another order is on its way there.
func TestContainmentPlacementPicks(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		hold string
		set  func(t *testing.T, db *store.DB, hold *nodes.Node)
		want string
	}{
		{hold: "none", want: "diverted"},
		{hold: "bin on containment node", want: "parked", set: func(t *testing.T, db *store.DB, hold *nodes.Node) {
			makeLoaderBin(t, db, "PART-QC", hold.ID, "qc-occupant", 4, time.Now().UTC())
		}},
		{hold: "in-flight to containment node", want: "parked", set: func(t *testing.T, db *store.DB, hold *nodes.Node) {
			makeInFlightTo(t, db, "qc-inbound", hold.Name)
		}},
		// G: another order's reservation or hard claim parks instead of diverting.
		{hold: "pending reservation on containment node", want: "parked", set: func(t *testing.T, db *store.DB, hold *nodes.Node) {
			h := strangerOrder(t, db, "qc-reserver")
			testutil.MustNoErr(t, db.ReserveSlot(hold.ID, h.ID), "reserve the containment node")
		}},
		{hold: "hard claim on containment node", want: "parked", set: func(t *testing.T, db *store.DB, hold *nodes.Node) {
			h := strangerOrder(t, db, "qc-claimer", asDispatched) // (C1.5: a claimant is dispatched)
			testutil.MustNoErr(t, db.ReserveSlot(hold.ID, h.ID), "reserve the containment node")
			testutil.MustNoErr(t, db.ConfirmSlotClaim(hold.ID, h.ID, nil), "hard-claim the containment node")
		}},
		// Reservation and hard claim only: a live order merely naming the node
		// still diverts.
		{hold: "containment node named by a live order", want: "diverted", set: func(t *testing.T, db *store.DB, hold *nodes.Node) {
			testdb.CreateOrder(t, db, func(o *orders.Order) {
				o.EdgeUUID, o.StationUID, o.OrderType, o.Status = "qc-named", "test", OrderTypeComplex, StatusQueued
				o.DeliveryNode = hold.Name
			})
		}},
	} {
		c := c
		t.Run(c.hold, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			_, fgn, hold := containmentFixture(t, db)
			d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
			if c.set != nil {
				c.set(t, db, hold)
			}
			o := containmentOrder(t, db, "qc-pick", fgn.Name, "PROD-QC", nil)
			got := "diverted"
			if st := d.placeForContainment(o, containmentSteps(fgn.Name, "PROD-QC")); st != nil {
				got = "parked"
			} else if o.DeliveryNode != hold.Name {
				got = "untouched:" + o.DeliveryNode
			}
			if got != c.want {
				t.Fatalf("containment under %q: %s, want %s", c.hold, got, c.want)
			}
		})
	}
}

// A LOST CLAIM NEVER RE-PICKS THE SLOT IT LOST. Placement takes the free home;
// another order then reserves it first, and the claim door refuses this one.
// The next pass must choose somewhere the door accepts. Before placement read
// reservations it chose the home again on every pass, for as long as the other
// order held it. (A return with a wait since brief J J3, which deleted the
// no-wait leg lifted at the home this rode.)
func TestLoaderPlacement_ALostClaimDoesNotRePickTheSlot(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	fx := newPickFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	o, steps := parkSwapPair(t, db, fx.home.Name, prNode(t, db, "LOST-CLAIM-LINE").Name, false)
	if wait := d.placeForDedicatedLoader(o, steps, nil); wait != "" || o.DeliveryNode != fx.home.Name {
		t.Fatalf("precondition: the free home was not picked (landed %s, wait %q)", o.DeliveryNode, wait)
	}
	winner := strangerOrder(t, db, "lost-claim-winner")
	testutil.MustNoErr(t, db.ReserveSlot(fx.home.ID, winner.ID), "the other order reserves the home first")
	if err := db.ReserveSlot(fx.home.ID, o.ID); err == nil {
		t.Fatal("precondition: the claim door accepted a slot another order holds")
	}

	wait := d.placeForDedicatedLoader(o, steps, nil)
	if wait != "" {
		t.Fatalf("the next pass waits on %s; a buffer is free", wait)
	}
	if o.DeliveryNode == fx.home.Name {
		t.Fatalf("the next pass picked %s again, the slot this order just lost to order %d", fx.home.Name, winner.ID)
	}
	n, err := db.GetNodeByDotName(o.DeliveryNode)
	testutil.MustNoErr(t, err, "read the new pick")
	if err := db.ReserveSlot(n.ID, o.ID); err != nil {
		t.Fatalf("the next pass picked %s and the claim door refused it too: %v", n.Name, err)
	}
}

// A NODE WITH NO CLAIM DOOR is not dispatched onto when another order has it
// reserved. The fixture's home is neither storage-classed nor declared
// exclusive, so the complex slot reserve never asks the door about it: before
// placement read reservations, a return was dispatched onto it with the other
// order's reservation standing.
func TestLoaderPlacement_NoClaimDoor_ReservedHomeIsNotTaken(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	fx := newPickFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	if needs := d.allocator.slotNeedsOver(d.db, []resolvedStep{vsDrop(fx.home.Name)}); len(needs) != 0 {
		t.Fatalf("precondition: %s has a claim door (%d slot need(s)); this pin is about a node without one",
			fx.home.Name, len(needs))
	}
	holder := strangerOrder(t, db, "no-door-holder")
	testutil.MustNoErr(t, db.ReserveSlot(fx.home.ID, holder.ID), "another order reserves the home")

	// A return coming back to its empty home (brief J J3 deleted the no-wait
	// leg lifted at the home this rode).
	o, steps := parkSwapPair(t, db, fx.home.Name, prNode(t, db, "NO-DOOR-LINE").Name, false)
	if wait := d.placeForDedicatedLoader(o, steps, nil); wait != "" {
		t.Fatalf("waits on %s; a buffer is free", wait)
	}
	if o.DeliveryNode == fx.home.Name {
		t.Fatalf("placed onto %s, which order %d has reserved; nothing after placement would stop the robot",
			fx.home.Name, holder.ID)
	}
}

// THE SPRINGFIELD 2026-08-05 SPECIMEN (SMN_030, 8h57m). An evac waited on its
// partner naming the empty home as its delivery node and holding nothing, and
// the refill counted it as an ask and was refused all shift. A loader still
// counts a name as nothing: the refill is created. The refill itself holds the
// home from its issue (Need.Window, owner 2026-10-25: the asks hold their
// window), so a return placed while the evac waits goes to the buffer, where it
// took the home beside the refill before and two carriers were bound for it.
func TestSpringfieldIncident_20260805_AWaitingReturnNamingTheHomeHoldsNothing(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, buffer, _, loaderID := springfieldLoaderFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID, o.OrderType, o.Status = "spr-0805-evac", "test", OrderTypeComplex, StatusQueued
		o.QueueCode = string(protocol.QueueWaitingForPartner)
		o.DeliveryNode, o.ProcessNode, o.PayloadCode = home.Name, "SPR-0805-LINE", "PART-X"
	})

	cfg, ok, err := d.LoadReplenishConfig(loaderID)
	if err != nil || !ok {
		t.Fatalf("load replenish config for loader %d: ok=%v err=%v", loaderID, ok, err)
	}
	res, err := d.ReplenishLoader(ReplenishRequest{
		Origin: ReplenishByThreshold, OrderType: OrderTypeRetrieveEmpty,
		StationID: "test", LoaderID: loaderID, PayloadCode: "PART-X", MemberNode: home.Name,
		Threshold: 100, CurrentUOP: 0, PerBinCapacity: 10,
	}, cfg)
	testutil.MustNoErr(t, err, "replenish")
	refilled := false
	for _, o := range res.Created {
		if o != nil && o.DeliveryNode == home.Name {
			refilled = true
		}
	}
	if !refilled {
		t.Fatalf("no refill to %s (held=%v): the waiting evac names it and holds nothing, which is the "+
			"8h57m deadlock", home.Name, res.HeldBy)
	}

	line := prNode(t, db, "SPR-0805-LINE2")
	ret, steps := parkSwapPair(t, db, home.Name, line.Name, true)
	if wait := d.placeForDedicatedLoader(ret, steps, nil); wait != "" || ret.DeliveryNode != buffer.Name {
		t.Fatalf("a return placed while the refill holds %s landed at %s (wait %q), want the buffer %s: "+
			"the refill holds the home from its issue", home.Name, ret.DeliveryNode, wait, buffer.Name)
	}
}

// ── EVERY BUILDER LEG THROUGH THE PARK (brief G B2, 2026-11-25) ─────────────
//
// The picks above hand-build the legs. These take every leg the Edge's step
// builders write for a consume line whose routing runs through a dedicated
// loader (shared/parkvectors, kept current by the Edge's
// TestParkVectors_AreTheBuildersShapes): each is sent through Core's intake as
// the Edge sends it, naming its partner, with its process node and without,
// and one scan pass runs. The pin is where each leg then stands: sent, or its
// status and cause; and every drop of its plan after the park, a vacate-stamped
// one marked. A leg with no pin fails and prints the line to add.

// parkWorld is the pick fixture's loader (HOME, two buffers, the outbound
// OUT) with the incoming part's home HOME-B on it, and the line's other nodes,
// keyed by the vectors' role names.
type parkWorld struct {
	fx   *pickFixture
	node map[string]string // role -> node name
	role map[string]string // node name -> role
}

func newParkWorld(t *testing.T, db *store.DB) *parkWorld {
	t.Helper()
	fx := newPickFixture(t, db)
	testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: "PART-Y", Description: "Y", UOPCapacity: 10}),
		"create PART-Y")
	w := &parkWorld{fx: fx, role: map[string]string{}, node: map[string]string{"HOME": fx.home.Name,
		"BUF": fx.buffer.Name, "BUF2": fx.buffer2.Name, "OUT": fx.outbound.Name}}
	for _, r := range []string{"HOME-B", "HOME2", "LINE", "PAIR", "STAGE", "OSTAGE", "MARKET", "MARKET-B"} {
		w.node[r] = prNode(t, db, "PV-"+r).Name
	}
	testutil.MustNoErr(t, db.UpsertLoaderHome(store.LoaderHome{LoaderID: fx.loaderID,
		PositionNodeID: w.at(t, db, "HOME-B").ID, PayloadCode: "PART-Y", Kind: loaders.HomeKindHome}), "HOME-B")
	for r, n := range w.node {
		w.role[n] = r
	}
	return w
}

func (w *parkWorld) at(t *testing.T, db *store.DB, role string) *nodes.Node {
	t.Helper()
	n, err := db.GetNodeByDotName(w.node[role])
	testutil.MustNoErr(t, err, "node "+role)
	return n
}

// put stands a cart of payload on role's node ("" payload: an empty).
func (w *parkWorld) put(t *testing.T, db *store.DB, role, payload, label string, uop int) *bins.Bin {
	t.Helper()
	if payload == "" {
		return makeEmptyBin(t, db, w.at(t, db, role).ID, label)
	}
	return makeLoaderBin(t, db, payload, w.at(t, db, role).ID, label, uop, time.Now().UTC())
}

// stock stands the walk's world for a line of role: on a consume line each
// part's full on its home and on its market, the old cart (a partial) on the
// line, a cart on the index press's back position. A produce line's homes and
// markets hold empties instead (an unloader's home holds the empty its last
// full left), the line the cart it is filling, and the back position the empty
// a produce index fills next. The buffers stand free.
func (w *parkWorld) stock(t *testing.T, db *store.DB, role string) {
	t.Helper()
	if role == string(protocol.ClaimRoleProduce) {
		w.put(t, db, "HOME", "", "pv-home-empty", 0)
		w.put(t, db, "HOME-B", "", "pv-homeb-empty", 0)
		w.put(t, db, "MARKET", "", "pv-market-empty", 0)
		w.put(t, db, "MARKET-B", "", "pv-marketb-empty", 0)
		w.put(t, db, "LINE", "PART-X", "pv-line-making", 3)
		w.put(t, db, "PAIR", "", "pv-pair-empty", 0)
		return
	}
	w.put(t, db, "HOME", "PART-X", "pv-home-full", 10)
	w.put(t, db, "HOME-B", "PART-Y", "pv-homeb-full", 10)
	w.put(t, db, "MARKET", "PART-X", "pv-market-full", 10)
	w.put(t, db, "MARKET-B", "PART-Y", "pv-marketb-full", 10)
	w.put(t, db, "LINE", "PART-X", "pv-line-old", 3)
	w.put(t, db, "PAIR", "PART-X", "pv-pair-cart", 10)
}

// groupLoader stands the loader's positions (HOME, HOME-B, BUF, BUF2) in one
// plain node group, PV-LGRP, and names it GROUP: the world of the routings
// whose source and destination name the loader's group. No look-through of any
// kind: the group is a group.
func (w *parkWorld) groupLoader(t *testing.T, db *store.DB) {
	t.Helper()
	gid, err := db.CreateNodeGroup("PV-LGRP")
	testutil.MustNoErr(t, err, "the loader's group")
	for _, r := range []string{"HOME", "HOME-B", "BUF", "BUF2"} {
		testutil.MustNoErr(t, db.ReparentNode(w.at(t, db, r).ID, &gid, 0), "put "+r+" in the loader's group")
	}
	g, err := db.GetNode(gid)
	testutil.MustNoErr(t, err, "read the loader's group")
	w.node["GROUP"], w.role[g.Name] = g.Name, "GROUP"
}

// marketBuffers stands the loader's buffers (BUF, BUF2) in a plain node group,
// PV-MARKET-GRP, and leaves its homes in none: Springfield's world
// (parkWorldSPR).
func (w *parkWorld) marketBuffers(t *testing.T, db *store.DB) {
	t.Helper()
	gid, err := db.CreateNodeGroup("PV-MARKET-GRP")
	testutil.MustNoErr(t, err, "the buffers' plant group")
	for _, r := range []string{"BUF", "BUF2"} {
		testutil.MustNoErr(t, db.ReparentNode(w.at(t, db, r).ID, &gid, 0), "put "+r+" in the plant group")
	}
	w.role["PV-MARKET-GRP"] = "MARKET-GRP"
}

// addHome2 makes HOME2 a second home pinned to the line's part.
func (w *parkWorld) addHome2(t *testing.T, db *store.DB) {
	t.Helper()
	testutil.MustNoErr(t, db.UpsertLoaderHome(store.LoaderHome{LoaderID: w.fx.loaderID,
		PositionNodeID: w.at(t, db, "HOME2").ID, PayloadCode: "PART-X", Kind: loaders.HomeKindHome}), "HOME2")
}

func parkLegUUID(name string) string { return "pv-" + strings.ReplaceAll(name, "/", "-") }

// submit sends one leg through Core's intake as the Edge sends it.
func (w *parkWorld) submit(t *testing.T, d *Dispatcher, c parkvectors.Case, sibling string, withProcess bool) string {
	t.Helper()
	var steps []protocol.ComplexOrderStep
	testutil.MustNoErr(t, json.Unmarshal(c.Steps, &steps), c.Name)
	for i := range steps {
		if steps[i].Node == "" {
			continue
		}
		n, ok := w.node[steps[i].Node]
		if !ok {
			t.Fatalf("%s: the vectors name %q, which the park world has no node for", c.Name, steps[i].Node)
		}
		steps[i].Node = n
	}
	pn := ""
	if withProcess {
		pn = w.node[c.ProcessNode]
	}
	uuid := parkLegUUID(c.Name)
	d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{OrderUUID: uuid,
		PayloadCode: c.PayloadCode, Quantity: 1, ProcessNode: pn, SiblingOrderUUID: sibling, Steps: steps})
	return uuid
}

// submitUnit sends a unit's legs in the Edge's creation order, each pair leg
// naming the other.
func (w *parkWorld) submitUnit(t *testing.T, d *Dispatcher, unit []parkvectors.Case, withProcess bool) []string {
	t.Helper()
	uuids := make([]string, len(unit))
	for i, c := range unit {
		sib := ""
		if c.Sibling != "" {
			sib = parkLegUUID(c.Sibling)
		}
		uuids[i] = w.submit(t, d, c, sib, withProcess)
	}
	return uuids
}

// landing is where a leg stands: "sent" when the fleet has it, else its status
// and cause; and every drop of its plan, by role, one carrying a vacate stamp
// marked +v(own), +v(partner) or +v(sibling). (It also read the park's drain
// record until brief J J3 deleted the drain, the record's one writer.)
func (w *parkWorld) landing(t *testing.T, db *store.DB, uuid string) string {
	t.Helper()
	o := prReloadUUID(t, db, uuid)
	state := "sent"
	if o.VendorOrderID == "" {
		state = fmt.Sprintf("%s:%s", o.Status, o.QueueCause)
	}
	steps, ok := decodeSteps(o.StepsJSON)
	if !ok {
		t.Fatalf("%s: its stored plan does not read", uuid)
	}
	var drops []string
	for _, s := range steps {
		if s.Action != protocol.ActionDropoff {
			continue
		}
		r, ok := w.role[s.Node]
		if !ok {
			r = s.Node
		}
		if st := plan.StampHonoured(s); st != nil {
			switch {
			case st.Kind != "":
				r += "+v(" + st.Kind + ")"
			case st.Partner != 0:
				r += "+v(partner)"
			default:
				r += "+v(own)"
			}
		}
		drops = append(drops, r)
	}
	return state + " drops=" + strings.Join(drops, ",")
}

// lifts is the bin each pickup of a leg's stored plan lifts after the pass: the
// pickup's node by role and the label of the bin standing there, "-" for none
// (a re-collect of a cart the trip set down earlier). The walk's world stands
// one bin on every stocked node and the pass moves none, so the label names the
// bin Core picked for that pickup.
func (w *parkWorld) lifts(t *testing.T, db *store.DB, uuid string) string {
	t.Helper()
	steps, ok := decodeSteps(prReloadUUID(t, db, uuid).StepsJSON)
	if !ok {
		t.Fatalf("%s: its stored plan does not read", uuid)
	}
	var out []string
	for _, s := range steps {
		if s.Action != protocol.ActionPickup {
			continue
		}
		r, ok := w.role[s.Node]
		if !ok {
			r = s.Node
		}
		label := "-"
		if n, err := db.GetNodeByDotName(s.Node); err == nil && n != nil {
			bs, err := db.ListBinsByNode(n.ID)
			testutil.MustNoErr(t, err, "bins on "+s.Node)
			if len(bs) == 1 {
				label = bs[0].Label
			} else if len(bs) > 1 {
				label = fmt.Sprintf("%d bins", len(bs))
			}
		}
		out = append(out, r+"="+label)
	}
	return strings.Join(out, ",")
}

// sentence is the wait's sentence with node names read back as roles.
func (w *parkWorld) sentence(t *testing.T, db *store.DB, uuid string) string {
	t.Helper()
	s := prReloadUUID(t, db, uuid).QueueReason
	for n, r := range w.role {
		s = strings.ReplaceAll(s, n, r)
	}
	return s
}

// parkUnits is the vectors in units the Edge creates together: a pair (its
// supply or Order A first, as the doors create them) or a single leg.
func parkUnits(t *testing.T, cases []parkvectors.Case) [][]parkvectors.Case {
	t.Helper()
	byName := map[string]parkvectors.Case{}
	for _, c := range cases {
		byName[c.Name] = c
	}
	done := map[string]bool{}
	var out [][]parkvectors.Case
	for _, c := range cases {
		if done[c.Name] {
			continue
		}
		done[c.Name] = true
		if c.Sibling == "" {
			out = append(out, []parkvectors.Case{c})
			continue
		}
		sib, ok := byName[c.Sibling]
		if !ok {
			t.Fatalf("%s names a partner %s the vectors do not hold", c.Name, c.Sibling)
		}
		done[sib.Name] = true
		if c.Leg == "B" || c.Leg == "evac" {
			c, sib = sib, c
		}
		out = append(out, []parkvectors.Case{c, sib})
	}
	return out
}

func parkPinKey(name string, withProcess bool) string {
	if withProcess {
		return name + " pn=LINE"
	}
	return name + " pn=none"
}

// TestLoaderPark_EveryBuilderLeg pins where today's park lands every builder
// leg, consume and produce, in the world stock stands for the leg's role (each
// part's full, or a produce line's empty, on its home; the buffers free), with
// the process node the builders' callers send and without it, and the bin each
// pickup lifts (parkLiftPins). A routing naming the loader's group runs with
// the positions in a plain group and the engine's resolver (groupLoader).
// Every other routing runs again in Springfield's world, the buffers in a
// plant group and the homes in none (marketBuffers, parkWorldSPR), and must
// answer as its plain-world pin there unless parkSPRWorldPins or
// parkSPRWorldLiftPins names it: today they name none.
//
// cost: 484 leaves (264 in the plain world, 220 before group-home-staging, 176
// before the No staging routings; 220 in Springfield's world), every builder
// leg (or swap pair), consume and produce, with and
// without a process node, each its own cloned database, loader and stock, sent
// through Core's intake and one dispatch pass. The park reads the loader's
// members, the bins and the in-flight orders through the store
// (LoaderMembersForPlacement, CheckDropoffCapacity), which the plan package's
// fakes do not stand in for, and the pin is the whole pass's answer for each
// leg.
func TestLoaderPark_EveryBuilderLeg(t *testing.T) {
	t.Parallel()
	cases, err := parkvectors.Cases()
	testutil.MustNoErr(t, err, "the park vectors")
	if len(cases) == 0 {
		t.Fatal("no park vectors: shared/parkvectors/vectors.json is empty")
	}
	seen := map[string]bool{}
	for _, unit := range parkUnits(t, cases) {
		// A routing naming GROUP runs where the loader's positions stand in a
		// plain node group, with the group resolver the engine wires.
		grouped := strings.HasPrefix(unit[0].Config, "group-") || strings.HasPrefix(unit[0].Config, "produce-group-")
		for _, world := range []string{"", parkWorldSPR} {
			if grouped && world != "" {
				continue // Springfield's buffers stand in a plant group: they cannot also be the loader's
			}
			for _, withProcess := range []bool{true, false} {
				unit, withProcess, world := unit, withProcess, world
				for _, c := range unit {
					seen[parkWorldKey(parkPinKey(c.Name, withProcess), world)] = true
				}
				t.Run(parkWorldKey(parkPinKey(unit[0].Name, withProcess), world), func(t *testing.T) {
					t.Parallel()
					db := testDB(t)
					w := newParkWorld(t, db)
					if grouped {
						w.groupLoader(t, db)
					}
					if world == parkWorldSPR {
						w.marketBuffers(t, db)
					}
					w.stock(t, db, unit[0].Role)
					d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
					if grouped || world != "" {
						d, _ = newTestDispatcherWithResolver(t, db)
					}
					uuids := w.submitUnit(t, d, unit, withProcess)
					prScanPass(t, d, db, uuids...)
					for i, c := range unit {
						key := parkPinKey(c.Name, withProcess)
						checkParkPin(t, "lands", parkBuilderPins, parkSPRWorldPins, "parkBuilderPins", "parkSPRWorldPins", key, world,
							w.landing(t, db, uuids[i]))
						checkParkPin(t, "lifts", parkLiftPins, parkSPRWorldLiftPins, "parkLiftPins", "parkSPRWorldLiftPins", key, world,
							w.lifts(t, db, uuids[i]))
					}
				})
			}
		}
	}
	for _, pins := range []map[string]string{parkBuilderPins, parkLiftPins, parkSPRWorldPins, parkSPRWorldLiftPins} {
		for key := range pins {
			if !seen[key] {
				t.Errorf("pin %q names no leg in shared/parkvectors: the builders no longer write it; delete the pin", key)
			}
		}
	}
}

// parkWorldSPR names Springfield's world in a pin key: the loader's buffers
// stand in a plant node group and its homes in none (the loader model's B1.2,
// 2026-11-29), with the engine's resolver.
const parkWorldSPR = "spr"

func parkWorldKey(key, world string) string {
	if world == "" {
		return key
	}
	return key + " world=" + world
}

// checkParkPin asks one leg's answer (what: "lands" or "lifts") against its
// pin. In the plain world the pin is pins[key]. In another world a leg answers
// as the plain world's pin unless the world's own map names it, and that map
// holds only the legs that answer differently there.
func checkParkPin(t *testing.T, what string, pins, worldPins map[string]string, pinMap, worldMap, key, world, got string) {
	t.Helper()
	want, ok := pins[key]
	if world == "" {
		switch {
		case !ok:
			t.Errorf("no pin for %s in %s; today it %s %q. Add:\n\t%q: %q,", key, pinMap, what, got, key, got)
		case got != want:
			t.Errorf("%s %s %q, pinned %q", key, what, got, want)
		}
		return
	}
	wkey := parkWorldKey(key, world)
	if own, has := worldPins[wkey]; has {
		if ok && own == want {
			t.Errorf("%s: %s pins %q, the plain world's pin; delete it from %s", wkey, worldMap, own, worldMap)
		}
		if got != own {
			t.Errorf("%s %s %q, pinned in %s %q", wkey, what, got, worldMap, own)
		}
		return
	}
	if !ok || got != want {
		t.Errorf("%s %s %q, and the plain world's pin is %q. If that is today's answer, add to %s:\n\t%q: %q,",
			wkey, what, got, want, worldMap, wkey, got)
	}
}

// parkSPRWorldPins is every leg that lands differently in Springfield's world
// (parkWorldSPR) from its plain-world pin in parkBuilderPins.
var parkSPRWorldPins = map[string]string{}

// parkSPRWorldLiftPins is every leg that lifts differently in Springfield's
// world from its plain-world pin in parkLiftPins.
var parkSPRWorldLiftPins = map[string]string{}

// TestLoaderPark_AGroupedHomeTradeLeaves is the 2-Robot swap whose new bin
// waits standing on its home (home-staging and home-nostage, consume and
// produce: Robot 1 waits on HOME, then lifts HOME's cart; Robot 2 waits at the
// line, lifts the old cart and sets it down on HOME), with the loader's
// positions in a plain node group, so HOME is a storage slot both gates and the
// hand's slot claim ask (storageDropoffOf). Over six passes with the engine's
// resolver, in either creation order, both legs must leave, with the drops the
// Edge authored, and NO stamp: a sibling waiting standing on the node is
// sequenced by the fleet, and Core holds nothing for it (plan.StampOf).
//
// It parked for good before the b2 credit (lane m-partner7, probe-npass-*.log):
// the final-drop gate read HOME occupied every pass; taught alone, the hand's
// slot claim refused; with both, the return created first still refused,
// because its slot claim was taken before its sibling's bin claim (stage 1's
// order, stageOneOrder).
func TestLoaderPark_AGroupedHomeTradeLeaves(t *testing.T) {
	t.Parallel()
	cases, err := parkvectors.Cases()
	testutil.MustNoErr(t, err, "the park vectors")
	byName := map[string]parkvectors.Case{}
	for _, c := range cases {
		byName[c.Name] = c
	}
	for _, cfg := range []string{"home-staging", "home-nostage", "produce-home-staging", "produce-home-nostage"} {
		a, okA := byName[cfg+"/two_robot/steady/A"]
		b, okB := byName[cfg+"/two_robot/steady/B"]
		if !okA || !okB {
			t.Fatalf("the park vectors have no two-robot steady pair for %s", cfg)
		}
		for _, withProcess := range []bool{true, false} {
			for _, returnFirst := range []bool{false, true} {
				a, b, withProcess, returnFirst := a, b, withProcess, returnFirst
				t.Run(fmt.Sprintf("%s %s returnFirst=%v", cfg, parkPinKey("", withProcess), returnFirst), func(t *testing.T) {
					t.Parallel()
					db := testDB(t)
					w := newParkWorld(t, db)
					w.groupLoader(t, db)
					w.stock(t, db, a.Role)
					d, _ := newTestDispatcherWithResolver(t, db)
					legs := []parkvectors.Case{a, b}
					if returnFirst {
						legs = []parkvectors.Case{b, a}
					}
					uuids := w.submitUnit(t, d, legs, withProcess)
					left := 0
					for p := 1; p <= 6 && left == 0; p++ {
						prScanPass(t, d, db, uuids...)
						sent := 0
						for _, u := range uuids {
							if prReloadUUID(t, db, u).VendorOrderID != "" {
								sent++
							}
						}
						if sent == len(uuids) {
							left = p
						}
					}
					want := map[string]string{"A": "sent drops=LINE", "B": "sent drops=HOME"}
					for i, c := range legs {
						if got := w.landing(t, db, uuids[i]); got != want[c.Leg] {
							t.Errorf("%s (leg %s) stands %q after six passes (left on pass %d, 0 = never), want %q: "+
								"a sibling standing on the home it lifts clears it for the return, unstamped",
								c.Name, c.Leg, got, left, want[c.Leg])
						}
					}
				})
			}
		}
	}
}

// TestLoaderPark_AStampedReturnIsSentOnTheLift is the owner's ruling Q1
// (2026-11-29) through the release: "in real life it functions the same just a
// safety net if a robot pickup fails it holds the evac robot for abit until
// robot one confirms pickup". The staged 2-Robot line through its home (the
// shape of SPR's 25 and HOP's 10 home returns): the supply lifts the full off
// HOME before its first wait (b1), and the return comes back to HOME. Through
// Core's intake and one pass, in either creation order, the return's drop on
// HOME is stamped with the supply's lift. The return's robot reaches its wait
// at the line, and the station releases it:
//   - before the supply's robot has lifted: Core takes the release and holds it
//     (a vacate wait, Core's), then sends the segment when the lift is reported;
//   - after the lift: the segment goes at once.
func TestLoaderPark_AStampedReturnIsSentOnTheLift(t *testing.T) {
	t.Parallel()
	cases, err := parkvectors.Cases()
	testutil.MustNoErr(t, err, "the park vectors")
	byName := map[string]parkvectors.Case{}
	for _, c := range cases {
		byName[c.Name] = c
	}
	a, b := byName["staged/two_robot/steady/A"], byName["staged/two_robot/steady/B"]
	if a.Name == "" || b.Name == "" {
		t.Fatal("the park vectors have no staged two-robot steady pair")
	}
	for _, returnFirst := range []bool{false, true} {
		for _, liftFirst := range []bool{false, true} {
			returnFirst, liftFirst := returnFirst, liftFirst
			t.Run(fmt.Sprintf("returnFirst=%v liftFirst=%v", returnFirst, liftFirst), func(t *testing.T) {
				t.Parallel()
				db := testDB(t)
				w := newParkWorld(t, db)
				w.stock(t, db, a.Role)
				backend := testdb.NewTrackingBackend()
				d, _ := newTestDispatcher(t, db, backend)
				legs := []parkvectors.Case{a, b}
				if returnFirst {
					legs = []parkvectors.Case{b, a}
				}
				uuids := w.submitUnit(t, d, legs, true)
				prScanPass(t, d, db, uuids...)
				supplyUUID, returnUUID := parkLegUUID(a.Name), parkLegUUID(b.Name)
				if got := w.landing(t, db, returnUUID); got != "sent drops=HOME+v(partner)" {
					t.Fatalf("the return stands %q after the pass, want sent with its HOME drop stamped", got)
				}
				supply := prReloadUUID(t, db, supplyUUID)
				full := binOnNode(t, db, w.node["HOME"])
				ret := prReloadUUID(t, db, returnUUID)
				// The return's robot reaches its wait at the line.
				mustExecDispatch(t, db, `UPDATE orders SET status=$2 WHERE id=$1`, ret.ID, string(StatusStaged))
				calls := func() int { return len(backend.ReleaseCalls()) }
				if liftFirst {
					vhLift(t, db, full)
					d.RedriveVacateWaits(full)
					if got := releaseOutcome(t, db, d, calls, returnUUID); !strings.HasPrefix(got, "appends=1 wait_index=1") {
						t.Fatalf("released after the supply's lift: %s, want the segment sent at once", got)
					}
					return
				}
				if got := releaseOutcome(t, db, d, calls, returnUUID); got != "appends=0 wait_index=0 status=staged errors=[]" {
					t.Fatalf("released before the supply's lift: %s, want the release taken and held", got)
				}
				held := prReloadUUID(t, db, returnUUID)
				steps, _ := decodeSteps(held.StepsJSON)
				if _, kind, _ := stationPoint(steps, held.WaitIndex); kind != WaitKindVacate {
					t.Errorf("the held return's wait is %q, want %q (Core's)", kind, WaitKindVacate)
				}
				before := calls()
				vhLift(t, db, full)
				if got := d.RedriveVacateWaits(full); len(got) != 1 || got[0] != ret.ID {
					t.Fatalf("the supply's (order %d) lift released %v, want the return [%d]", supply.ID, got, ret.ID)
				}
				if n := calls() - before; n != 1 {
					t.Errorf("%d appends on the lift, want 1", n)
				}
				if o := prReloadUUID(t, db, returnUUID); o.WaitIndex != 1 || o.Status != StatusInTransit {
					t.Errorf("after the lift the return is wait_index %d %s, want 1 in_transit", o.WaitIndex, o.Status)
				}
			})
		}
	}
}

// ── THE GROUP PICK ON A LOADER'S GROUP (brief M, the eighth answers, step 5) ─
//
// One return leg (wait at LINE, lift the cart there, set it down on the group)
// sent through Core's intake as the Edge sends it, and one scan pass, in the
// park world with the loader's positions standing in a group: where it lands.

// groupPickRow is one return into a group. world is "group" (the loader's
// positions in PV-LGRP, groupLoader), "unpinned" (the same, every home with no
// part pinned) or "spr" (the buffers in a plant group and the homes in none,
// marketBuffers; the leg names that group). stand puts a cart of the named
// payload on a role ("" an empty); a role not named stands free. cart is the
// returning cart's payload ("" an empty); the order is PART-X's either way.
// dpth sets the loader's group to store depth-first; yRides, when set, is the
// one carrier type PART-Y may ride (a payload_bin_types row; none: any), by
// code: DEFAULT is the type every fixture cart is.
type groupPickRow struct {
	name   string
	world  string
	stand  map[string]string
	cart   string
	dpth   bool
	yRides string
	want   string
}

// groupPick runs a row and returns where its leg lands (parkWorld.landing).
func groupPick(t *testing.T, r groupPickRow) string {
	t.Helper()
	db := testDB(t)
	w, d, uuid := groupPickWorld(t, db, r)
	prScanPass(t, d, db, uuid)
	return w.landing(t, db, uuid)
}

// groupPickWorld stands a row's world in db and sends its leg through intake;
// the caller runs the pass.
func groupPickWorld(t *testing.T, db *store.DB, r groupPickRow) (*parkWorld, *Dispatcher, string) {
	t.Helper()
	w := newParkWorld(t, db)
	group := "GROUP"
	switch r.world {
	case "spr":
		w.marketBuffers(t, db)
		w.node["MARKET-GRP"], group = "PV-MARKET-GRP", "MARKET-GRP"
	case "unpinned":
		for _, role := range []string{"HOME", "HOME-B"} {
			testutil.MustNoErr(t, db.UpsertLoaderHome(store.LoaderHome{LoaderID: w.fx.loaderID,
				PositionNodeID: w.at(t, db, role).ID, Kind: loaders.HomeKindHome}), "unpin "+role)
		}
		w.groupLoader(t, db)
	default:
		w.groupLoader(t, db)
	}
	if r.dpth {
		testutil.MustNoErr(t, db.SetNodeProperty(w.at(t, db, "GROUP").ID, binresolver.PropStoreAlgorithm,
			binresolver.StoreDPTH), "store depth-first")
	}
	if r.yRides != "" {
		bt, err := db.GetBinTypeByCode(r.yRides)
		if err != nil {
			bt = &bins.BinType{Code: r.yRides, Description: r.yRides}
			testutil.MustNoErr(t, db.CreateBinType(bt), "carrier "+r.yRides)
		}
		py, err := db.GetPayloadByCode("PART-Y")
		testutil.MustNoErr(t, err, "read PART-Y")
		testutil.MustNoErr(t, db.SetPayloadBinTypes(py.ID, []int64{bt.ID}), "PART-Y rides "+r.yRides)
	}
	for role, payload := range r.stand {
		w.put(t, db, role, payload, "gp-"+strings.ToLower(role), 10)
	}
	w.put(t, db, "LINE", r.cart, "gp-returning", 3)
	steps, err := json.Marshal([]protocol.ComplexOrderStep{
		{Action: protocol.ActionWait, Node: "LINE", WaitKind: protocol.WaitKindStation},
		{Action: protocol.ActionPickup, Node: "LINE"},
		{Action: protocol.ActionDropoff, Node: group},
	})
	testutil.MustNoErr(t, err, "the leg's steps")
	d, _ := newTestDispatcherWithResolver(t, db)
	uuid := w.submit(t, d, parkvectors.Case{Name: "group-pick/" + r.name, PayloadCode: "PART-X",
		ProcessNode: "LINE", Steps: steps}, "", true)
	return w, d, uuid
}

// TestLoaderGroup_AGroupWithNoPinnedMemberPicksAsToday is the guard on the
// group pick's rungs: they read a member's part pin, so a group in which no
// member is pinned to a part (every group at both plants today: Springfield's
// buffers stand in AMR Supermarket, unpinned, and no home stands in a group)
// answers exactly as it did before them, member for member.
func TestLoaderGroup_AGroupWithNoPinnedMemberPicksAsToday(t *testing.T) {
	t.Parallel()
	for _, r := range []groupPickRow{
		{name: "spr: a full, both buffers free", world: "spr", cart: "PART-X", want: "sent drops=BUF"},
		{name: "spr: a full, the first buffer taken", world: "spr", stand: map[string]string{"BUF": "PART-X"},
			cart: "PART-X", want: "sent drops=BUF2"},
		{name: "spr: an empty, both buffers free", world: "spr", cart: "", want: "sent drops=BUF"},
		{name: "spr: a full, both buffers taken", world: "spr", stand: map[string]string{"BUF": "PART-X", "BUF2": "PART-X"},
			cart: "PART-X", want: "queued:ngrp-resolve drops=MARKET-GRP"},
		{name: "unpinned: a full, every member free", world: "unpinned", cart: "PART-X", want: "sent drops=BUF"},
		{name: "unpinned: a full, the buffers taken", world: "unpinned", stand: map[string]string{"BUF": "PART-X", "BUF2": "PART-X"},
			cart: "PART-X", want: "sent drops=HOME"},
		{name: "unpinned: an empty, the buffers and HOME taken", world: "unpinned",
			stand: map[string]string{"BUF": "PART-X", "BUF2": "PART-X", "HOME": "PART-X"}, cart: "", want: "sent drops=HOME-B"},
	} {
		r := r
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			if got := groupPick(t, r); got != r.want {
				t.Errorf("lands %q, want %q: a group with no pinned member picks as it did before the rungs", got, r.want)
			}
		})
	}
}

// TestLoaderGroup_AFullOfXNeverLandsOnYsPinnedHome: the group pick reads a
// member's part pin (bin_loader_homes.payload_code, carried by the group's
// child list), so a cart of one part is never set down on another part's home.
// With X's home and both buffers taken it used to land on Y's free home, where
// the park found it on the wrong home and waited there; it now waits on the
// group. A cart of Y still lands on Y's home, and a free buffer still takes X.
func TestLoaderGroup_AFullOfXNeverLandsOnYsPinnedHome(t *testing.T) {
	t.Parallel()
	taken := map[string]string{"HOME": "PART-X", "BUF": "PART-X", "BUF2": "PART-X"}
	for _, r := range []groupPickRow{
		{name: "X's home and both buffers taken", stand: taken, cart: "PART-X", want: "queued:loader-park-no-slot drops=GROUP"},
		{name: "X's home and one buffer taken", stand: map[string]string{"HOME": "PART-X", "BUF": "PART-X"},
			cart: "PART-X", want: "sent drops=BUF2"},
		{name: "a cart of Y, everything else taken", stand: taken, cart: "PART-Y", want: "sent drops=HOME-B"},
		// An empty carries no part, so no pin refuses it (an empty is just an empty).
		{name: "an empty, everything else taken", stand: taken, cart: "", want: "sent drops=HOME-B"},
	} {
		r := r
		r.world = "group"
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			if got := groupPick(t, r); got != r.want {
				t.Errorf("lands %q, want %q", got, r.want)
			}
		})
	}
}

// TestLoaderGroup_ThePinnedHomeOfThePartBeforeAFreeBuffer: the group pick's
// second rung. A free member pinned to the cart's part ranks ahead of a free
// buffer, under like-kind and depth-first alike, as the park sends a cart
// home before a buffer (placeForLoader). The group is built with the buffers
// first (LX-B1 and LX-B2 order ahead of LX-P1 by name), so the child order
// alone took a buffer.
func TestLoaderGroup_ThePinnedHomeOfThePartBeforeAFreeBuffer(t *testing.T) {
	t.Parallel()
	for _, r := range []groupPickRow{
		{name: "a full of X, every member free", cart: "PART-X", want: "sent drops=HOME"},
		{name: "a full of X, every member free, depth-first", cart: "PART-X", dpth: true, want: "sent drops=HOME"},
		{name: "a full of Y, every member free", cart: "PART-Y", want: "sent drops=HOME-B"},
		{name: "a full of X, its home taken", stand: map[string]string{"HOME": "PART-X"}, cart: "PART-X", want: "sent drops=BUF"},
		{name: "a full of X, its home taken, depth-first", stand: map[string]string{"HOME": "PART-X"}, cart: "PART-X",
			dpth: true, want: "sent drops=BUF"},
	} {
		r := r
		r.world = "group"
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			if got := groupPick(t, r); got != r.want {
				t.Errorf("lands %q, want %q", got, r.want)
			}
		})
	}
}

// TestLoaderGroup_AnEmptyOnAnotherPartsHomeOnlyWhereItsCarrierRides is the
// owner's ruling Q2, option B (2026-11-29: "yes an empty is just an empty i
// think this is fine. because LH spot just emptied and the bins are the
// same"): an empty returning for PART-X belongs on X's home, its order's part;
// then on a free buffer; then on another part's free home, but only when its
// carrier is one that part rides; else it waits on the group.
func TestLoaderGroup_AnEmptyOnAnotherPartsHomeOnlyWhereItsCarrierRides(t *testing.T) {
	t.Parallel()
	taken := map[string]string{"HOME": "PART-X", "BUF": "PART-X", "BUF2": "PART-X"}
	for _, r := range []groupPickRow{
		{name: "every member free: its own part's home", want: "sent drops=HOME"},
		{name: "every member free, depth-first: its own part's home", dpth: true, want: "sent drops=HOME"},
		{name: "its home taken: a buffer before Y's home", stand: map[string]string{"HOME": "PART-X"}, want: "sent drops=BUF"},
		{name: "its home and the buffers taken, Y rides any carrier: Y's home", stand: taken, want: "sent drops=HOME-B"},
		{name: "its home and the buffers taken, Y rides this carrier: Y's home", stand: taken, yRides: "DEFAULT",
			want: "sent drops=HOME-B"},
		{name: "its home and the buffers taken, Y rides another carrier: it waits", stand: taken, yRides: "OTHER",
			want: "queued:loader-park-no-slot drops=GROUP"},
	} {
		r := r
		r.world, r.cart = "group", ""
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			if got := groupPick(t, r); got != r.want {
				t.Errorf("lands %q, want %q", got, r.want)
			}
		})
	}
}

// TestLoaderGroup_TheTradeOnItsOwnHomeBeforeAFreeBuffer is the group pick's
// first rung: a 2-Robot swap whose supply lifts its part's full off its home
// through the loader's group and whose return names the group. The return's
// cart goes back on the home its sibling's lift empties (ClearAtStep), ahead of
// a free buffer: stamped where the supply's lift is sent at dispatch (b1, the
// staged line: Core holds the return's release until the lift), unstamped
// where the supply waits standing on the home (b2). Both creation orders, up to
// three passes; both legs must leave, with those drops.
func TestLoaderGroup_TheTradeOnItsOwnHomeBeforeAFreeBuffer(t *testing.T) {
	t.Parallel()
	step := func(action, node string) protocol.ComplexOrderStep {
		s := protocol.ComplexOrderStep{Action: action, Node: node}
		if action == protocol.ActionWait {
			s.WaitKind = protocol.WaitKindStation
		}
		return s
	}
	ret := []protocol.ComplexOrderStep{step(protocol.ActionWait, "LINE"), step(protocol.ActionPickup, "LINE"),
		step(protocol.ActionDropoff, "GROUP")}
	for _, shape := range []struct {
		name   string
		supply []protocol.ComplexOrderStep
		want   string
	}{
		{name: "b1, the supply's lift sent at dispatch", want: "sent drops=HOME+v(partner)",
			supply: []protocol.ComplexOrderStep{step(protocol.ActionPickup, "GROUP"),
				{Action: protocol.ActionDropoff, Node: "STAGE", ExclusiveSlot: true}, step(protocol.ActionWait, "STAGE"),
				step(protocol.ActionPickup, "STAGE"), step(protocol.ActionDropoff, "LINE")}},
		{name: "b2, the supply waits standing on the home", want: "sent drops=HOME",
			supply: []protocol.ComplexOrderStep{step(protocol.ActionWait, "GROUP"), step(protocol.ActionPickup, "GROUP"),
				step(protocol.ActionDropoff, "LINE")}},
	} {
		for _, returnFirst := range []bool{false, true} {
			shape, returnFirst := shape, returnFirst
			t.Run(fmt.Sprintf("%s returnFirst=%v", shape.name, returnFirst), func(t *testing.T) {
				t.Parallel()
				db := testDB(t)
				w := newParkWorld(t, db)
				w.groupLoader(t, db)
				w.stock(t, db, string(protocol.ClaimRoleConsume))
				d, _ := newTestDispatcherWithResolver(t, db)
				marshal := func(steps []protocol.ComplexOrderStep) json.RawMessage {
					b, err := json.Marshal(steps)
					testutil.MustNoErr(t, err, "the leg's steps")
					return b
				}
				a := parkvectors.Case{Name: "trade/A", Leg: "A", Sibling: "trade/B", PayloadCode: "PART-X",
					ProcessNode: "LINE", Steps: marshal(shape.supply)}
				b := parkvectors.Case{Name: "trade/B", Leg: "B", Sibling: "trade/A", PayloadCode: "PART-X",
					ProcessNode: "LINE", Steps: marshal(ret)}
				legs := []parkvectors.Case{a, b}
				if returnFirst {
					legs = []parkvectors.Case{b, a}
				}
				uuids := w.submitUnit(t, d, legs, true)
				left := 0
				for p := 1; p <= 3 && left == 0; p++ {
					prScanPass(t, d, db, uuids...)
					sent := 0
					for _, u := range uuids {
						if prReloadUUID(t, db, u).VendorOrderID != "" {
							sent++
						}
					}
					if sent == len(uuids) {
						left = p
					}
				}
				t.Logf("left on pass %d: supply %q, return %q", left, w.landing(t, db, parkLegUUID(a.Name)),
					w.landing(t, db, parkLegUUID(b.Name)))
				if got := w.landing(t, db, parkLegUUID(b.Name)); got != shape.want {
					t.Errorf("the return stands %q (both left on pass %d, 0 = not within 3), want %q: the cart goes "+
						"back on its own home, which its sibling's lift empties, before a free buffer", got, left, shape.want)
				}
				if left == 0 {
					t.Errorf("the pair did not leave within three passes: supply %q, return %q",
						w.landing(t, db, parkLegUUID(a.Name)), w.landing(t, db, parkLegUUID(b.Name)))
				}
			})
		}
	}
}

// TestLoaderGroup_AnEmptyPullTakesItsPartsHomeOnly: a produce line's empty
// pull naming the loader's group (pickup the group, empty; set down at the
// line) takes the empty its part's home holds, as it does naming the home. The
// empty search admits a home of the part asked, standing in the group asked;
// another part's home, and the loader's buffers, stay the loader's: with only
// those holding empties the pull waits on the group.
func TestLoaderGroup_AnEmptyPullTakesItsPartsHomeOnly(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		empties []string
		want    string
	}{
		{name: "its part's home and Y's home hold empties", empties: []string{"HOME", "HOME-B"},
			want: "sent drops=LINE lifts HOME=gp-home"},
		{name: "only Y's home holds one", empties: []string{"HOME-B"},
			want: "queued:ngrp-resolve drops=LINE lifts GROUP=-"},
		{name: "only a buffer holds one", empties: []string{"BUF"},
			want: "queued:ngrp-resolve drops=LINE lifts GROUP=-"},
	} {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			w := newParkWorld(t, db)
			w.groupLoader(t, db)
			for _, role := range c.empties {
				w.put(t, db, role, "", "gp-"+strings.ToLower(role), 0)
			}
			steps, err := json.Marshal([]protocol.ComplexOrderStep{
				{Action: protocol.ActionPickup, Node: "GROUP", Empty: true},
				{Action: protocol.ActionDropoff, Node: "LINE"},
			})
			testutil.MustNoErr(t, err, "the pull's steps")
			d, _ := newTestDispatcherWithResolver(t, db)
			uuid := w.submit(t, d, parkvectors.Case{Name: "empty-pull/" + c.name, PayloadCode: "PART-X",
				ProcessNode: "LINE", Steps: steps}, "", true)
			prScanPass(t, d, db, uuid)
			if got := w.landing(t, db, uuid) + " lifts " + w.lifts(t, db, uuid); got != c.want {
				t.Errorf("the pull stands %q, want %q", got, c.want)
			}
		})
	}
}

// TestLoaderGroup_TheParkLeavesAGroupsSetDownToTheGroup is B6-22: a set-down
// resolved from the loader's group is the group's. A plan stored before the
// group pick read the pins (an upgrade keeps an order's stored plan) sets a
// full of X down on Y's home, resolved from the group, with X's home and both
// buffers taken: the park used to take it off Y's home and wait, named on the
// wrong home; the group now makes its choice again on the pass that reaches
// the hand, refuses Y's home and waits on the group, saying which of its
// members to empty (the stored drop keeps the old choice until a pass makes a
// new one; nothing dispatches it). A set-down the Edge named at the same home
// is still the park's.
func TestLoaderGroup_TheParkLeavesAGroupsSetDownToTheGroup(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		group bool // the stored drop carries the group's stamp
		want  string
	}{
		{name: "resolved from the group", group: true, want: "queued:loader-park-no-slot drops=HOME-B | " +
			"Step 2: Waiting for a slot at GROUP — empty one of BUF, BUF2, HOME and it goes"},
		{name: "named by the Edge", want: "queued:loader-park-no-slot drops=HOME-B | Waiting for a slot at HOME-B — " +
			"empty one of HOME, BUF, BUF2 and it goes"},
	} {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			w, d, uuid := groupPickWorld(t, db, groupPickRow{world: "group", cart: "PART-X",
				stand: map[string]string{"HOME": "PART-X", "BUF": "PART-X", "BUF2": "PART-X"}})
			o := prReloadUUID(t, db, uuid)
			steps, ok := decodeSteps(o.StepsJSON)
			if !ok {
				t.Fatal("the leg's stored plan does not read")
			}
			f := lastDropIndex(steps)
			steps[f].Node, steps[f].Group = w.node["HOME-B"], ""
			if c.group {
				steps[f].Group = w.node["GROUP"]
			}
			plan, err := json.Marshal(steps)
			testutil.MustNoErr(t, err, "the stored plan")
			mustExecDispatch(t, db, `UPDATE orders SET steps_json=$2, delivery_node=$3 WHERE id=$1`,
				o.ID, string(plan), w.node["HOME-B"])
			prScanPass(t, d, db, uuid)
			if got := w.landing(t, db, uuid) + " | " + w.sentence(t, db, uuid); got != c.want {
				t.Errorf("the leg stands %q, want %q", got, c.want)
			}
		})
	}
}

// TestLoaderGroup_TheWaitSaysWhichMembersToEmpty is B6-21: a cart with no
// room in the loader's group waits the loader's way (loader-park-no-slot, the
// park's sentence for a named home), at the group, naming the members that
// would take it: those pinned to its part, the unpinned ones, and for an empty
// another part's home its carrier rides; never another part's home a full may
// not stand on, nor one whose part an empty's carrier does not ride. A group
// with no pinned member waits as it did (the guard's Springfield rows).
func TestLoaderGroup_TheWaitSaysWhichMembersToEmpty(t *testing.T) {
	t.Parallel()
	taken := map[string]string{"HOME": "PART-X", "BUF": "PART-X", "BUF2": "PART-X"}
	for _, r := range []groupPickRow{
		{name: "a full of X", stand: taken, cart: "PART-X",
			want: "Step 2: Waiting for a slot at GROUP — empty one of BUF, BUF2, HOME and it goes"},
		{name: "an empty, Y riding another carrier", stand: taken, cart: "", yRides: "OTHER",
			want: "Step 2: Waiting for a slot at GROUP — empty one of BUF, BUF2, HOME and it goes"},
		{name: "a full of X in Springfield's buffer group", world: "spr", cart: "PART-X",
			stand: map[string]string{"BUF": "PART-X", "BUF2": "PART-X"}, want: "Step 2: Waiting for a slot at MARKET-GRP"},
	} {
		r := r
		if r.world == "" {
			r.world = "group"
		}
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			w, d, uuid := groupPickWorld(t, db, r)
			prScanPass(t, d, db, uuid)
			if got := w.sentence(t, db, uuid); got != r.want {
				t.Errorf("waits %q, want %q", got, r.want)
			}
		})
	}
}

// parkLiftPins is the bin today's pass lifts at every pickup of every builder
// leg (TestLoaderPark_EveryBuilderLeg, w.lifts): with parkBuilderPins, the bin
// Core picks and where the return lands, for every line whose source or
// destination names a dedicated home (brief M, the owner's third answers, C:
// pinned before a step may name the loader's group).
var parkLiftPins = map[string]string{
	// Source and destination the loader's group, staging the exact home
	// (group-home-staging and its produce twin), as they land today: a real
	// resolver, the loader's positions in a plain group (groupLoader). The
	// produce twin draws the empty its part's home holds (the empty search
	// admits a home of the part asked, standing in the group asked; it parked
	// on ngrp-resolve before, 12 of 15 legs). A return whose sibling set its
	// cart back down on the home it lifts (the vector stages on the exact
	// home) is no trade (ClearAtStep's set-back-down rule), so it takes a
	// free buffer, consume and produce alike.
	"group-home-staging/any/changeover/drop-release pn=LINE":                     "LINE=pv-line-old",
	"group-home-staging/any/changeover/drop-release pn=none":                     "LINE=pv-line-old",
	"group-home-staging/any/changeover/tooling pn=LINE":                          "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"group-home-staging/any/changeover/tooling pn=none":                          "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"group-home-staging/sequential/changeover/A pn=LINE":                         "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"group-home-staging/sequential/changeover/A pn=none":                         "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"group-home-staging/sequential/steady/A pn=LINE":                             "LINE=pv-line-old",
	"group-home-staging/sequential/steady/A pn=none":                             "LINE=pv-line-old",
	"group-home-staging/sequential/steady/backfill pn=LINE":                      "HOME=pv-home-full",
	"group-home-staging/sequential/steady/backfill pn=none":                      "HOME=pv-home-full",
	"group-home-staging/single_robot/changeover/B pn=LINE":                       "HOME-B=pv-homeb-full,LINE=pv-line-old,HOME-B=pv-homeb-full,OSTAGE=-",
	"group-home-staging/single_robot/changeover/B pn=none":                       "HOME-B=pv-homeb-full,LINE=pv-line-old,HOME-B=pv-homeb-full,OSTAGE=-",
	"group-home-staging/single_robot/steady/A pn=LINE":                           "HOME=pv-home-full,LINE=pv-line-old,HOME=pv-home-full,OSTAGE=-",
	"group-home-staging/single_robot/steady/A pn=none":                           "HOME=pv-home-full,LINE=pv-line-old,HOME=pv-home-full,OSTAGE=-",
	"group-home-staging/two_robot/changeover/evac pn=LINE":                       "LINE=pv-line-old",
	"group-home-staging/two_robot/changeover/evac pn=none":                       "LINE=pv-line-old",
	"group-home-staging/two_robot/changeover/supply pn=LINE":                     "HOME-B=pv-homeb-full,HOME-B=pv-homeb-full",
	"group-home-staging/two_robot/changeover/supply pn=none":                     "HOME-B=pv-homeb-full,HOME-B=pv-homeb-full",
	"group-home-staging/two_robot/steady/A pn=LINE":                              "HOME=pv-home-full,HOME=pv-home-full",
	"group-home-staging/two_robot/steady/A pn=none":                              "HOME=pv-home-full,HOME=pv-home-full",
	"group-home-staging/two_robot/steady/B pn=LINE":                              "LINE=pv-line-old",
	"group-home-staging/two_robot/steady/B pn=none":                              "LINE=pv-line-old",
	"group-home-staging/two_robot_press_index/changeover/evac pn=LINE":           "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"group-home-staging/two_robot_press_index/changeover/evac pn=none":           "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"group-home-staging/two_robot_press_index/changeover/supply pn=LINE":         "PAIR=pv-pair-cart",
	"group-home-staging/two_robot_press_index/changeover/supply pn=none":         "PAIR=pv-pair-cart",
	"group-home-staging/two_robot_press_index/steady/A pn=LINE":                  "LINE=pv-line-old,HOME=pv-home-full",
	"group-home-staging/two_robot_press_index/steady/A pn=none":                  "LINE=pv-line-old,HOME=pv-home-full",
	"group-home-staging/two_robot_press_index/steady/B pn=LINE":                  "PAIR=pv-pair-cart",
	"group-home-staging/two_robot_press_index/steady/B pn=none":                  "PAIR=pv-pair-cart",
	"produce-group-home-staging/any/changeover/drop-release pn=LINE":             "LINE=pv-line-making",
	"produce-group-home-staging/any/changeover/drop-release pn=none":             "LINE=pv-line-making",
	"produce-group-home-staging/any/changeover/tooling pn=LINE":                  "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-group-home-staging/any/changeover/tooling pn=none":                  "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-group-home-staging/sequential/changeover/A pn=LINE":                 "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-group-home-staging/sequential/changeover/A pn=none":                 "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-group-home-staging/sequential/steady/A pn=LINE":                     "LINE=pv-line-making",
	"produce-group-home-staging/sequential/steady/A pn=none":                     "LINE=pv-line-making",
	"produce-group-home-staging/sequential/steady/backfill pn=LINE":              "HOME=pv-home-empty",
	"produce-group-home-staging/sequential/steady/backfill pn=none":              "HOME=pv-home-empty",
	"produce-group-home-staging/single_robot/changeover/B pn=LINE":               "HOME-B=pv-homeb-empty,LINE=pv-line-making,HOME-B=pv-homeb-empty,OSTAGE=-",
	"produce-group-home-staging/single_robot/changeover/B pn=none":               "HOME-B=pv-homeb-empty,LINE=pv-line-making,HOME-B=pv-homeb-empty,OSTAGE=-",
	"produce-group-home-staging/single_robot/steady/A pn=LINE":                   "HOME=pv-home-empty,LINE=pv-line-making,HOME=pv-home-empty,OSTAGE=-",
	"produce-group-home-staging/single_robot/steady/A pn=none":                   "HOME=pv-home-empty,LINE=pv-line-making,HOME=pv-home-empty,OSTAGE=-",
	"produce-group-home-staging/two_robot/changeover/evac pn=LINE":               "LINE=pv-line-making",
	"produce-group-home-staging/two_robot/changeover/evac pn=none":               "LINE=pv-line-making",
	"produce-group-home-staging/two_robot/changeover/supply pn=LINE":             "HOME-B=pv-homeb-empty,HOME-B=pv-homeb-empty",
	"produce-group-home-staging/two_robot/changeover/supply pn=none":             "HOME-B=pv-homeb-empty,HOME-B=pv-homeb-empty",
	"produce-group-home-staging/two_robot/steady/A pn=LINE":                      "HOME=pv-home-empty,HOME=pv-home-empty",
	"produce-group-home-staging/two_robot/steady/A pn=none":                      "HOME=pv-home-empty,HOME=pv-home-empty",
	"produce-group-home-staging/two_robot/steady/B pn=LINE":                      "LINE=pv-line-making",
	"produce-group-home-staging/two_robot/steady/B pn=none":                      "LINE=pv-line-making",
	"produce-group-home-staging/two_robot_press_index/changeover/evac pn=LINE":   "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-group-home-staging/two_robot_press_index/changeover/evac pn=none":   "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-group-home-staging/two_robot_press_index/changeover/supply pn=LINE": "PAIR=pv-pair-empty",
	"produce-group-home-staging/two_robot_press_index/changeover/supply pn=none": "PAIR=pv-pair-empty",
	"produce-group-home-staging/two_robot_press_index/steady/A pn=LINE":          "LINE=pv-line-making,HOME=pv-home-empty",
	"produce-group-home-staging/two_robot_press_index/steady/A pn=none":          "LINE=pv-line-making,HOME=pv-home-empty",
	"produce-group-home-staging/two_robot_press_index/steady/B pn=LINE":          "PAIR=pv-pair-empty",
	"produce-group-home-staging/two_robot_press_index/steady/B pn=none":          "PAIR=pv-pair-empty",
	"home-fed/any/changeover/drop-release pn=LINE":                               "LINE=pv-line-old",
	"home-fed/any/changeover/drop-release pn=none":                               "LINE=pv-line-old",
	"home-fed/any/changeover/tooling pn=LINE":                                    "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-fed/any/changeover/tooling pn=none":                                    "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-fed/sequential/changeover/A pn=LINE":                                   "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-fed/sequential/changeover/A pn=none":                                   "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-fed/sequential/steady/A pn=LINE":                                       "LINE=pv-line-old",
	"home-fed/sequential/steady/A pn=none":                                       "LINE=pv-line-old",
	"home-fed/sequential/steady/backfill pn=LINE":                                "HOME=pv-home-full",
	"home-fed/sequential/steady/backfill pn=none":                                "HOME=pv-home-full",
	"home-fed/single_robot/changeover/B pn=LINE":                                 "HOME-B=pv-homeb-full,LINE=pv-line-old,STAGE=-,OSTAGE=-",
	"home-fed/single_robot/changeover/B pn=none":                                 "HOME-B=pv-homeb-full,LINE=pv-line-old,STAGE=-,OSTAGE=-",
	"home-fed/single_robot/steady/A pn=LINE":                                     "HOME=pv-home-full,LINE=pv-line-old,STAGE=-,OSTAGE=-",
	"home-fed/single_robot/steady/A pn=none":                                     "HOME=pv-home-full,LINE=pv-line-old,STAGE=-,OSTAGE=-",
	"home-fed/two_robot/changeover/evac pn=LINE":                                 "LINE=pv-line-old",
	"home-fed/two_robot/changeover/evac pn=none":                                 "LINE=pv-line-old",
	"home-fed/two_robot/changeover/supply pn=LINE":                               "HOME-B=pv-homeb-full,STAGE=-",
	"home-fed/two_robot/changeover/supply pn=none":                               "HOME-B=pv-homeb-full,STAGE=-",
	"home-fed/two_robot/steady/A pn=LINE":                                        "HOME=pv-home-full,STAGE=-",
	"home-fed/two_robot/steady/A pn=none":                                        "HOME=pv-home-full,STAGE=-",
	"home-fed/two_robot/steady/B pn=LINE":                                        "LINE=pv-line-old",
	"home-fed/two_robot/steady/B pn=none":                                        "LINE=pv-line-old",
	"home-fed/two_robot_press_index/changeover/evac pn=LINE":                     "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-fed/two_robot_press_index/changeover/evac pn=none":                     "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-fed/two_robot_press_index/changeover/supply pn=LINE":                   "PAIR=pv-pair-cart",
	"home-fed/two_robot_press_index/changeover/supply pn=none":                   "PAIR=pv-pair-cart",
	"home-fed/two_robot_press_index/steady/A pn=LINE":                            "LINE=pv-line-old,HOME=pv-home-full",
	"home-fed/two_robot_press_index/steady/A pn=none":                            "LINE=pv-line-old,HOME=pv-home-full",
	"home-fed/two_robot_press_index/steady/B pn=LINE":                            "PAIR=pv-pair-cart",
	"home-fed/two_robot_press_index/steady/B pn=none":                            "PAIR=pv-pair-cart",
	"home-nostage/any/changeover/drop-release pn=LINE":                           "LINE=pv-line-old",
	"home-nostage/any/changeover/drop-release pn=none":                           "LINE=pv-line-old",
	"home-nostage/any/changeover/tooling pn=LINE":                                "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-nostage/any/changeover/tooling pn=none":                                "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-nostage/sequential/changeover/A pn=LINE":                               "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-nostage/sequential/changeover/A pn=none":                               "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-nostage/sequential/steady/A pn=LINE":                                   "LINE=pv-line-old",
	"home-nostage/sequential/steady/A pn=none":                                   "LINE=pv-line-old",
	"home-nostage/sequential/steady/backfill pn=LINE":                            "HOME=pv-home-full",
	"home-nostage/sequential/steady/backfill pn=none":                            "HOME=pv-home-full",
	"home-nostage/single_robot/changeover/A pn=LINE":                             "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-nostage/single_robot/changeover/A pn=none":                             "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-nostage/single_robot/steady/A pn=LINE":                                 "LINE=pv-line-old,HOME=pv-home-full",
	"home-nostage/single_robot/steady/A pn=none":                                 "LINE=pv-line-old,HOME=pv-home-full",
	"home-nostage/two_robot/changeover/evac pn=LINE":                             "LINE=pv-line-old",
	"home-nostage/two_robot/changeover/evac pn=none":                             "LINE=pv-line-old",
	"home-nostage/two_robot/changeover/supply pn=LINE":                           "HOME-B=pv-homeb-full",
	"home-nostage/two_robot/changeover/supply pn=none":                           "HOME-B=pv-homeb-full",
	"home-nostage/two_robot/steady/A pn=LINE":                                    "HOME=pv-home-full",
	"home-nostage/two_robot/steady/A pn=none":                                    "HOME=pv-home-full",
	"home-nostage/two_robot/steady/B pn=LINE":                                    "LINE=pv-line-old",
	"home-nostage/two_robot/steady/B pn=none":                                    "LINE=pv-line-old",
	"home-nostage/two_robot_press_index/changeover/evac pn=LINE":                 "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-nostage/two_robot_press_index/changeover/evac pn=none":                 "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-nostage/two_robot_press_index/changeover/supply pn=LINE":               "PAIR=pv-pair-cart",
	"home-nostage/two_robot_press_index/changeover/supply pn=none":               "PAIR=pv-pair-cart",
	"home-nostage/two_robot_press_index/steady/A pn=LINE":                        "LINE=pv-line-old,HOME=pv-home-full",
	"home-nostage/two_robot_press_index/steady/A pn=none":                        "LINE=pv-line-old,HOME=pv-home-full",
	"home-nostage/two_robot_press_index/steady/B pn=LINE":                        "PAIR=pv-pair-cart",
	"home-nostage/two_robot_press_index/steady/B pn=none":                        "PAIR=pv-pair-cart",
	"home-return/any/changeover/drop-release pn=LINE":                            "LINE=pv-line-old",
	"home-return/any/changeover/drop-release pn=none":                            "LINE=pv-line-old",
	"home-return/any/changeover/tooling pn=LINE":                                 "LINE=pv-line-old,MARKET-B=pv-marketb-full",
	"home-return/any/changeover/tooling pn=none":                                 "LINE=pv-line-old,MARKET-B=pv-marketb-full",
	"home-return/sequential/changeover/A pn=LINE":                                "LINE=pv-line-old,MARKET-B=pv-marketb-full",
	"home-return/sequential/changeover/A pn=none":                                "LINE=pv-line-old,MARKET-B=pv-marketb-full",
	"home-return/sequential/steady/A pn=LINE":                                    "LINE=pv-line-old",
	"home-return/sequential/steady/A pn=none":                                    "LINE=pv-line-old",
	"home-return/sequential/steady/backfill pn=LINE":                             "MARKET=pv-market-full",
	"home-return/sequential/steady/backfill pn=none":                             "MARKET=pv-market-full",
	"home-return/single_robot/changeover/B pn=LINE":                              "MARKET-B=pv-marketb-full,LINE=pv-line-old,STAGE=-,OSTAGE=-",
	"home-return/single_robot/changeover/B pn=none":                              "MARKET-B=pv-marketb-full,LINE=pv-line-old,STAGE=-,OSTAGE=-",
	"home-return/single_robot/steady/A pn=LINE":                                  "MARKET=pv-market-full,LINE=pv-line-old,STAGE=-,OSTAGE=-",
	"home-return/single_robot/steady/A pn=none":                                  "MARKET=pv-market-full,LINE=pv-line-old,STAGE=-,OSTAGE=-",
	"home-return/two_robot/changeover/evac pn=LINE":                              "LINE=pv-line-old",
	"home-return/two_robot/changeover/evac pn=none":                              "LINE=pv-line-old",
	"home-return/two_robot/changeover/supply pn=LINE":                            "MARKET-B=pv-marketb-full,STAGE=-",
	"home-return/two_robot/changeover/supply pn=none":                            "MARKET-B=pv-marketb-full,STAGE=-",
	"home-return/two_robot/steady/A pn=LINE":                                     "MARKET=pv-market-full,STAGE=-",
	"home-return/two_robot/steady/A pn=none":                                     "MARKET=pv-market-full,STAGE=-",
	"home-return/two_robot/steady/B pn=LINE":                                     "LINE=pv-line-old",
	"home-return/two_robot/steady/B pn=none":                                     "LINE=pv-line-old",
	"home-return/two_robot_press_index/changeover/evac pn=LINE":                  "LINE=pv-line-old,MARKET-B=pv-marketb-full",
	"home-return/two_robot_press_index/changeover/evac pn=none":                  "LINE=pv-line-old,MARKET-B=pv-marketb-full",
	"home-return/two_robot_press_index/changeover/supply pn=LINE":                "PAIR=pv-pair-cart",
	"home-return/two_robot_press_index/changeover/supply pn=none":                "PAIR=pv-pair-cart",
	"home-return/two_robot_press_index/steady/A pn=LINE":                         "LINE=pv-line-old,MARKET=pv-market-full",
	"home-return/two_robot_press_index/steady/A pn=none":                         "LINE=pv-line-old,MARKET=pv-market-full",
	"home-return/two_robot_press_index/steady/B pn=LINE":                         "PAIR=pv-pair-cart",
	"home-return/two_robot_press_index/steady/B pn=none":                         "PAIR=pv-pair-cart",
	"home-staging/any/changeover/drop-release pn=LINE":                           "LINE=pv-line-old",
	"home-staging/any/changeover/drop-release pn=none":                           "LINE=pv-line-old",
	"home-staging/any/changeover/tooling pn=LINE":                                "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-staging/any/changeover/tooling pn=none":                                "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-staging/sequential/changeover/A pn=LINE":                               "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-staging/sequential/changeover/A pn=none":                               "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-staging/sequential/steady/A pn=LINE":                                   "LINE=pv-line-old",
	"home-staging/sequential/steady/A pn=none":                                   "LINE=pv-line-old",
	"home-staging/sequential/steady/backfill pn=LINE":                            "HOME=pv-home-full",
	"home-staging/sequential/steady/backfill pn=none":                            "HOME=pv-home-full",
	"home-staging/single_robot/changeover/B pn=LINE":                             "LINE=pv-line-old,HOME-B=pv-homeb-full,OSTAGE=-",
	"home-staging/single_robot/changeover/B pn=none":                             "LINE=pv-line-old,HOME-B=pv-homeb-full,OSTAGE=-",
	"home-staging/single_robot/steady/A pn=LINE":                                 "LINE=pv-line-old,HOME=pv-home-full,OSTAGE=-",
	"home-staging/single_robot/steady/A pn=none":                                 "LINE=pv-line-old,HOME=pv-home-full,OSTAGE=-",
	"home-staging/two_robot/changeover/evac pn=LINE":                             "LINE=pv-line-old",
	"home-staging/two_robot/changeover/evac pn=none":                             "LINE=pv-line-old",
	"home-staging/two_robot/changeover/supply pn=LINE":                           "HOME-B=pv-homeb-full",
	"home-staging/two_robot/changeover/supply pn=none":                           "HOME-B=pv-homeb-full",
	"home-staging/two_robot/steady/A pn=LINE":                                    "HOME=pv-home-full",
	"home-staging/two_robot/steady/A pn=none":                                    "HOME=pv-home-full",
	"home-staging/two_robot/steady/B pn=LINE":                                    "LINE=pv-line-old",
	"home-staging/two_robot/steady/B pn=none":                                    "LINE=pv-line-old",
	"home-staging/two_robot_press_index/changeover/evac pn=LINE":                 "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-staging/two_robot_press_index/changeover/evac pn=none":                 "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"home-staging/two_robot_press_index/changeover/supply pn=LINE":               "PAIR=pv-pair-cart",
	"home-staging/two_robot_press_index/changeover/supply pn=none":               "PAIR=pv-pair-cart",
	"home-staging/two_robot_press_index/steady/A pn=LINE":                        "LINE=pv-line-old,HOME=pv-home-full",
	"home-staging/two_robot_press_index/steady/A pn=none":                        "LINE=pv-line-old,HOME=pv-home-full",
	"home-staging/two_robot_press_index/steady/B pn=LINE":                        "PAIR=pv-pair-cart",
	"home-staging/two_robot_press_index/steady/B pn=none":                        "PAIR=pv-pair-cart",
	"produce-home-fed/any/changeover/drop-release pn=LINE":                       "LINE=pv-line-making",
	"produce-home-fed/any/changeover/drop-release pn=none":                       "LINE=pv-line-making",
	"produce-home-fed/any/changeover/tooling pn=LINE":                            "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-fed/any/changeover/tooling pn=none":                            "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-fed/sequential/changeover/A pn=LINE":                           "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-fed/sequential/changeover/A pn=none":                           "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-fed/sequential/steady/A pn=LINE":                               "LINE=pv-line-making",
	"produce-home-fed/sequential/steady/A pn=none":                               "LINE=pv-line-making",
	"produce-home-fed/sequential/steady/backfill pn=LINE":                        "HOME=pv-home-empty",
	"produce-home-fed/sequential/steady/backfill pn=none":                        "HOME=pv-home-empty",
	"produce-home-fed/single_robot/changeover/B pn=LINE":                         "HOME-B=pv-homeb-empty,LINE=pv-line-making,STAGE=-,OSTAGE=-",
	"produce-home-fed/single_robot/changeover/B pn=none":                         "HOME-B=pv-homeb-empty,LINE=pv-line-making,STAGE=-,OSTAGE=-",
	"produce-home-fed/single_robot/steady/A pn=LINE":                             "HOME=pv-home-empty,LINE=pv-line-making,STAGE=-,OSTAGE=-",
	"produce-home-fed/single_robot/steady/A pn=none":                             "HOME=pv-home-empty,LINE=pv-line-making,STAGE=-,OSTAGE=-",
	"produce-home-fed/two_robot/changeover/evac pn=LINE":                         "LINE=pv-line-making",
	"produce-home-fed/two_robot/changeover/evac pn=none":                         "LINE=pv-line-making",
	"produce-home-fed/two_robot/changeover/supply pn=LINE":                       "HOME-B=pv-homeb-empty,STAGE=-",
	"produce-home-fed/two_robot/changeover/supply pn=none":                       "HOME-B=pv-homeb-empty,STAGE=-",
	"produce-home-fed/two_robot/steady/A pn=LINE":                                "HOME=pv-home-empty,STAGE=-",
	"produce-home-fed/two_robot/steady/A pn=none":                                "HOME=pv-home-empty,STAGE=-",
	"produce-home-fed/two_robot/steady/B pn=LINE":                                "LINE=pv-line-making",
	"produce-home-fed/two_robot/steady/B pn=none":                                "LINE=pv-line-making",
	"produce-home-fed/two_robot_press_index/changeover/evac pn=LINE":             "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-fed/two_robot_press_index/changeover/evac pn=none":             "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-fed/two_robot_press_index/changeover/supply pn=LINE":           "PAIR=pv-pair-empty",
	"produce-home-fed/two_robot_press_index/changeover/supply pn=none":           "PAIR=pv-pair-empty",
	"produce-home-fed/two_robot_press_index/steady/A pn=LINE":                    "LINE=pv-line-making,HOME=pv-home-empty",
	"produce-home-fed/two_robot_press_index/steady/A pn=none":                    "LINE=pv-line-making,HOME=pv-home-empty",
	"produce-home-fed/two_robot_press_index/steady/B pn=LINE":                    "PAIR=pv-pair-empty",
	"produce-home-fed/two_robot_press_index/steady/B pn=none":                    "PAIR=pv-pair-empty",
	"produce-home-nostage/any/changeover/drop-release pn=LINE":                   "LINE=pv-line-making",
	"produce-home-nostage/any/changeover/drop-release pn=none":                   "LINE=pv-line-making",
	"produce-home-nostage/any/changeover/tooling pn=LINE":                        "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-nostage/any/changeover/tooling pn=none":                        "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-nostage/sequential/changeover/A pn=LINE":                       "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-nostage/sequential/changeover/A pn=none":                       "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-nostage/sequential/steady/A pn=LINE":                           "LINE=pv-line-making",
	"produce-home-nostage/sequential/steady/A pn=none":                           "LINE=pv-line-making",
	"produce-home-nostage/sequential/steady/backfill pn=LINE":                    "HOME=pv-home-empty",
	"produce-home-nostage/sequential/steady/backfill pn=none":                    "HOME=pv-home-empty",
	"produce-home-nostage/single_robot/changeover/A pn=LINE":                     "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-nostage/single_robot/changeover/A pn=none":                     "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-nostage/single_robot/steady/A pn=LINE":                         "LINE=pv-line-making,HOME=pv-home-empty",
	"produce-home-nostage/single_robot/steady/A pn=none":                         "LINE=pv-line-making,HOME=pv-home-empty",
	"produce-home-nostage/two_robot/changeover/evac pn=LINE":                     "LINE=pv-line-making",
	"produce-home-nostage/two_robot/changeover/evac pn=none":                     "LINE=pv-line-making",
	"produce-home-nostage/two_robot/changeover/supply pn=LINE":                   "HOME-B=pv-homeb-empty",
	"produce-home-nostage/two_robot/changeover/supply pn=none":                   "HOME-B=pv-homeb-empty",
	"produce-home-nostage/two_robot/steady/A pn=LINE":                            "HOME=pv-home-empty",
	"produce-home-nostage/two_robot/steady/A pn=none":                            "HOME=pv-home-empty",
	"produce-home-nostage/two_robot/steady/B pn=LINE":                            "LINE=pv-line-making",
	"produce-home-nostage/two_robot/steady/B pn=none":                            "LINE=pv-line-making",
	"produce-home-nostage/two_robot_press_index/changeover/evac pn=LINE":         "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-nostage/two_robot_press_index/changeover/evac pn=none":         "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-nostage/two_robot_press_index/changeover/supply pn=LINE":       "PAIR=pv-pair-empty",
	"produce-home-nostage/two_robot_press_index/changeover/supply pn=none":       "PAIR=pv-pair-empty",
	"produce-home-nostage/two_robot_press_index/steady/A pn=LINE":                "LINE=pv-line-making,HOME=pv-home-empty",
	"produce-home-nostage/two_robot_press_index/steady/A pn=none":                "LINE=pv-line-making,HOME=pv-home-empty",
	"produce-home-nostage/two_robot_press_index/steady/B pn=LINE":                "PAIR=pv-pair-empty",
	"produce-home-nostage/two_robot_press_index/steady/B pn=none":                "PAIR=pv-pair-empty",
	"produce-home-return/any/changeover/drop-release pn=LINE":                    "LINE=pv-line-making",
	"produce-home-return/any/changeover/drop-release pn=none":                    "LINE=pv-line-making",
	"produce-home-return/any/changeover/tooling pn=LINE":                         "LINE=pv-line-making,MARKET-B=pv-marketb-empty",
	"produce-home-return/any/changeover/tooling pn=none":                         "LINE=pv-line-making,MARKET-B=pv-marketb-empty",
	"produce-home-return/sequential/changeover/A pn=LINE":                        "LINE=pv-line-making,MARKET-B=pv-marketb-empty",
	"produce-home-return/sequential/changeover/A pn=none":                        "LINE=pv-line-making,MARKET-B=pv-marketb-empty",
	"produce-home-return/sequential/steady/A pn=LINE":                            "LINE=pv-line-making",
	"produce-home-return/sequential/steady/A pn=none":                            "LINE=pv-line-making",
	"produce-home-return/sequential/steady/backfill pn=LINE":                     "MARKET=pv-market-empty",
	"produce-home-return/sequential/steady/backfill pn=none":                     "MARKET=pv-market-empty",
	"produce-home-return/single_robot/changeover/B pn=LINE":                      "MARKET-B=pv-marketb-empty,LINE=pv-line-making,STAGE=-,OSTAGE=-",
	"produce-home-return/single_robot/changeover/B pn=none":                      "MARKET-B=pv-marketb-empty,LINE=pv-line-making,STAGE=-,OSTAGE=-",
	"produce-home-return/single_robot/steady/A pn=LINE":                          "MARKET=pv-market-empty,LINE=pv-line-making,STAGE=-,OSTAGE=-",
	"produce-home-return/single_robot/steady/A pn=none":                          "MARKET=pv-market-empty,LINE=pv-line-making,STAGE=-,OSTAGE=-",
	"produce-home-return/two_robot/changeover/evac pn=LINE":                      "LINE=pv-line-making",
	"produce-home-return/two_robot/changeover/evac pn=none":                      "LINE=pv-line-making",
	"produce-home-return/two_robot/changeover/supply pn=LINE":                    "MARKET-B=pv-marketb-empty,STAGE=-",
	"produce-home-return/two_robot/changeover/supply pn=none":                    "MARKET-B=pv-marketb-empty,STAGE=-",
	"produce-home-return/two_robot/steady/A pn=LINE":                             "MARKET=pv-market-empty,STAGE=-",
	"produce-home-return/two_robot/steady/A pn=none":                             "MARKET=pv-market-empty,STAGE=-",
	"produce-home-return/two_robot/steady/B pn=LINE":                             "LINE=pv-line-making",
	"produce-home-return/two_robot/steady/B pn=none":                             "LINE=pv-line-making",
	"produce-home-return/two_robot_press_index/changeover/evac pn=LINE":          "LINE=pv-line-making,MARKET-B=pv-marketb-empty",
	"produce-home-return/two_robot_press_index/changeover/evac pn=none":          "LINE=pv-line-making,MARKET-B=pv-marketb-empty",
	"produce-home-return/two_robot_press_index/changeover/supply pn=LINE":        "PAIR=pv-pair-empty",
	"produce-home-return/two_robot_press_index/changeover/supply pn=none":        "PAIR=pv-pair-empty",
	"produce-home-return/two_robot_press_index/steady/A pn=LINE":                 "LINE=pv-line-making,MARKET=pv-market-empty",
	"produce-home-return/two_robot_press_index/steady/A pn=none":                 "LINE=pv-line-making,MARKET=pv-market-empty",
	"produce-home-return/two_robot_press_index/steady/B pn=LINE":                 "PAIR=pv-pair-empty",
	"produce-home-return/two_robot_press_index/steady/B pn=none":                 "PAIR=pv-pair-empty",
	"produce-home-staging/any/changeover/drop-release pn=LINE":                   "LINE=pv-line-making",
	"produce-home-staging/any/changeover/drop-release pn=none":                   "LINE=pv-line-making",
	"produce-home-staging/any/changeover/tooling pn=LINE":                        "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-staging/any/changeover/tooling pn=none":                        "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-staging/sequential/changeover/A pn=LINE":                       "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-staging/sequential/changeover/A pn=none":                       "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-staging/sequential/steady/A pn=LINE":                           "LINE=pv-line-making",
	"produce-home-staging/sequential/steady/A pn=none":                           "LINE=pv-line-making",
	"produce-home-staging/sequential/steady/backfill pn=LINE":                    "HOME=pv-home-empty",
	"produce-home-staging/sequential/steady/backfill pn=none":                    "HOME=pv-home-empty",
	"produce-home-staging/single_robot/changeover/B pn=LINE":                     "LINE=pv-line-making,HOME-B=pv-homeb-empty,OSTAGE=-",
	"produce-home-staging/single_robot/changeover/B pn=none":                     "LINE=pv-line-making,HOME-B=pv-homeb-empty,OSTAGE=-",
	"produce-home-staging/single_robot/steady/A pn=LINE":                         "LINE=pv-line-making,HOME=pv-home-empty,OSTAGE=-",
	"produce-home-staging/single_robot/steady/A pn=none":                         "LINE=pv-line-making,HOME=pv-home-empty,OSTAGE=-",
	"produce-home-staging/two_robot/changeover/evac pn=LINE":                     "LINE=pv-line-making",
	"produce-home-staging/two_robot/changeover/evac pn=none":                     "LINE=pv-line-making",
	"produce-home-staging/two_robot/changeover/supply pn=LINE":                   "HOME-B=pv-homeb-empty",
	"produce-home-staging/two_robot/changeover/supply pn=none":                   "HOME-B=pv-homeb-empty",
	"produce-home-staging/two_robot/steady/A pn=LINE":                            "HOME=pv-home-empty",
	"produce-home-staging/two_robot/steady/A pn=none":                            "HOME=pv-home-empty",
	"produce-home-staging/two_robot/steady/B pn=LINE":                            "LINE=pv-line-making",
	"produce-home-staging/two_robot/steady/B pn=none":                            "LINE=pv-line-making",
	"produce-home-staging/two_robot_press_index/changeover/evac pn=LINE":         "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-staging/two_robot_press_index/changeover/evac pn=none":         "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-home-staging/two_robot_press_index/changeover/supply pn=LINE":       "PAIR=pv-pair-empty",
	"produce-home-staging/two_robot_press_index/changeover/supply pn=none":       "PAIR=pv-pair-empty",
	"produce-home-staging/two_robot_press_index/steady/A pn=LINE":                "LINE=pv-line-making,HOME=pv-home-empty",
	"produce-home-staging/two_robot_press_index/steady/A pn=none":                "LINE=pv-line-making,HOME=pv-home-empty",
	"produce-home-staging/two_robot_press_index/steady/B pn=LINE":                "PAIR=pv-pair-empty",
	"produce-home-staging/two_robot_press_index/steady/B pn=none":                "PAIR=pv-pair-empty",
	"produce-staged/any/changeover/drop-release pn=LINE":                         "LINE=pv-line-making",
	"produce-staged/any/changeover/drop-release pn=none":                         "LINE=pv-line-making",
	"produce-staged/any/changeover/tooling pn=LINE":                              "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-staged/any/changeover/tooling pn=none":                              "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-staged/sequential/changeover/A pn=LINE":                             "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-staged/sequential/changeover/A pn=none":                             "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-staged/sequential/steady/A pn=LINE":                                 "LINE=pv-line-making",
	"produce-staged/sequential/steady/A pn=none":                                 "LINE=pv-line-making",
	"produce-staged/sequential/steady/backfill pn=LINE":                          "HOME=pv-home-empty",
	"produce-staged/sequential/steady/backfill pn=none":                          "HOME=pv-home-empty",
	"produce-staged/single_robot/changeover/B pn=LINE":                           "HOME-B=pv-homeb-empty,LINE=pv-line-making,STAGE=-,OSTAGE=-",
	"produce-staged/single_robot/changeover/B pn=none":                           "HOME-B=pv-homeb-empty,LINE=pv-line-making,STAGE=-,OSTAGE=-",
	"produce-staged/single_robot/steady/A pn=LINE":                               "HOME=pv-home-empty,LINE=pv-line-making,STAGE=-,OSTAGE=-",
	"produce-staged/single_robot/steady/A pn=none":                               "HOME=pv-home-empty,LINE=pv-line-making,STAGE=-,OSTAGE=-",
	"produce-staged/two_robot/changeover/evac pn=LINE":                           "LINE=pv-line-making",
	"produce-staged/two_robot/changeover/evac pn=none":                           "LINE=pv-line-making",
	"produce-staged/two_robot/changeover/supply pn=LINE":                         "HOME-B=pv-homeb-empty,STAGE=-",
	"produce-staged/two_robot/changeover/supply pn=none":                         "HOME-B=pv-homeb-empty,STAGE=-",
	"produce-staged/two_robot/steady/A pn=LINE":                                  "HOME=pv-home-empty,STAGE=-",
	"produce-staged/two_robot/steady/A pn=none":                                  "HOME=pv-home-empty,STAGE=-",
	"produce-staged/two_robot/steady/B pn=LINE":                                  "LINE=pv-line-making",
	"produce-staged/two_robot/steady/B pn=none":                                  "LINE=pv-line-making",
	"produce-staged/two_robot_press_index/changeover/evac pn=LINE":               "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-staged/two_robot_press_index/changeover/evac pn=none":               "LINE=pv-line-making,HOME-B=pv-homeb-empty",
	"produce-staged/two_robot_press_index/changeover/supply pn=LINE":             "PAIR=pv-pair-empty",
	"produce-staged/two_robot_press_index/changeover/supply pn=none":             "PAIR=pv-pair-empty",
	"produce-staged/two_robot_press_index/steady/A pn=LINE":                      "LINE=pv-line-making,HOME=pv-home-empty",
	"produce-staged/two_robot_press_index/steady/A pn=none":                      "LINE=pv-line-making,HOME=pv-home-empty",
	"produce-staged/two_robot_press_index/steady/B pn=LINE":                      "PAIR=pv-pair-empty",
	"produce-staged/two_robot_press_index/steady/B pn=none":                      "PAIR=pv-pair-empty",
	"staged/any/changeover/drop-release pn=LINE":                                 "LINE=pv-line-old",
	"staged/any/changeover/drop-release pn=none":                                 "LINE=pv-line-old",
	"staged/any/changeover/tooling pn=LINE":                                      "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"staged/any/changeover/tooling pn=none":                                      "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"staged/sequential/changeover/A pn=LINE":                                     "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"staged/sequential/changeover/A pn=none":                                     "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"staged/sequential/steady/A pn=LINE":                                         "LINE=pv-line-old",
	"staged/sequential/steady/A pn=none":                                         "LINE=pv-line-old",
	"staged/sequential/steady/backfill pn=LINE":                                  "HOME=pv-home-full",
	"staged/sequential/steady/backfill pn=none":                                  "HOME=pv-home-full",
	"staged/single_robot/changeover/B pn=LINE":                                   "HOME-B=pv-homeb-full,LINE=pv-line-old,STAGE=-,OSTAGE=-",
	"staged/single_robot/changeover/B pn=none":                                   "HOME-B=pv-homeb-full,LINE=pv-line-old,STAGE=-,OSTAGE=-",
	"staged/single_robot/steady/A pn=LINE":                                       "HOME=pv-home-full,LINE=pv-line-old,STAGE=-,OSTAGE=-",
	"staged/single_robot/steady/A pn=none":                                       "HOME=pv-home-full,LINE=pv-line-old,STAGE=-,OSTAGE=-",
	"staged/two_robot/changeover/evac pn=LINE":                                   "LINE=pv-line-old",
	"staged/two_robot/changeover/evac pn=none":                                   "LINE=pv-line-old",
	"staged/two_robot/changeover/supply pn=LINE":                                 "HOME-B=pv-homeb-full,STAGE=-",
	"staged/two_robot/changeover/supply pn=none":                                 "HOME-B=pv-homeb-full,STAGE=-",
	"staged/two_robot/steady/A pn=LINE":                                          "HOME=pv-home-full,STAGE=-",
	"staged/two_robot/steady/A pn=none":                                          "HOME=pv-home-full,STAGE=-",
	"staged/two_robot/steady/B pn=LINE":                                          "LINE=pv-line-old",
	"staged/two_robot/steady/B pn=none":                                          "LINE=pv-line-old",
	"staged/two_robot_press_index/changeover/evac pn=LINE":                       "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"staged/two_robot_press_index/changeover/evac pn=none":                       "LINE=pv-line-old,HOME-B=pv-homeb-full",
	"staged/two_robot_press_index/changeover/supply pn=LINE":                     "PAIR=pv-pair-cart",
	"staged/two_robot_press_index/changeover/supply pn=none":                     "PAIR=pv-pair-cart",
	"staged/two_robot_press_index/steady/A pn=LINE":                              "LINE=pv-line-old,HOME=pv-home-full",
	"staged/two_robot_press_index/steady/A pn=none":                              "LINE=pv-line-old,HOME=pv-home-full",
	"staged/two_robot_press_index/steady/B pn=LINE":                              "PAIR=pv-pair-cart",
	"staged/two_robot_press_index/steady/B pn=none":                              "PAIR=pv-pair-cart",
}

// parkBuilderPins is today's landing of every builder leg
// (TestLoaderPark_EveryBuilderLeg).
var parkBuilderPins = map[string]string{
	// Source and destination the loader's group, staging the exact home
	// (group-home-staging and its produce twin), as they land today: a real
	// resolver, the loader's positions in a plain group (groupLoader). The
	// produce twin draws the empty its part's home holds (the empty search
	// admits a home of the part asked, standing in the group asked; it parked
	// on ngrp-resolve before, 12 of 15 legs). A return whose sibling set its
	// cart back down on the home it lifts (the vector stages on the exact
	// home) is no trade (ClearAtStep's set-back-down rule), so it takes a
	// free buffer, consume and produce alike.
	"group-home-staging/any/changeover/drop-release pn=LINE":                     "sent drops=BUF",
	"group-home-staging/any/changeover/drop-release pn=none":                     "sent drops=BUF",
	"group-home-staging/any/changeover/tooling pn=LINE":                          "sent drops=BUF,LINE",
	"group-home-staging/any/changeover/tooling pn=none":                          "sent drops=BUF,LINE",
	"group-home-staging/sequential/changeover/A pn=LINE":                         "sent drops=BUF,LINE",
	"group-home-staging/sequential/changeover/A pn=none":                         "sent drops=BUF,LINE",
	"group-home-staging/sequential/steady/A pn=LINE":                             "sent drops=BUF",
	"group-home-staging/sequential/steady/A pn=none":                             "sent drops=BUF",
	"group-home-staging/sequential/steady/backfill pn=LINE":                      "sent drops=LINE",
	"group-home-staging/sequential/steady/backfill pn=none":                      "sent drops=LINE",
	"group-home-staging/single_robot/changeover/B pn=LINE":                       "sent drops=HOME-B,OSTAGE,LINE,BUF",
	"group-home-staging/single_robot/changeover/B pn=none":                       "sent drops=HOME-B,OSTAGE,LINE,BUF",
	"group-home-staging/single_robot/steady/A pn=LINE":                           "sent drops=HOME,OSTAGE,LINE,BUF",
	"group-home-staging/single_robot/steady/A pn=none":                           "sent drops=HOME,OSTAGE,LINE,BUF",
	"group-home-staging/two_robot/changeover/evac pn=LINE":                       "sent drops=BUF",
	"group-home-staging/two_robot/changeover/evac pn=none":                       "sent drops=BUF",
	"group-home-staging/two_robot/changeover/supply pn=LINE":                     "sent drops=HOME-B,LINE",
	"group-home-staging/two_robot/changeover/supply pn=none":                     "sent drops=HOME-B,LINE",
	"group-home-staging/two_robot/steady/A pn=LINE":                              "sent drops=HOME,LINE",
	"group-home-staging/two_robot/steady/A pn=none":                              "sent drops=HOME,LINE",
	"group-home-staging/two_robot/steady/B pn=LINE":                              "sent drops=BUF",
	"group-home-staging/two_robot/steady/B pn=none":                              "sent drops=BUF",
	"group-home-staging/two_robot_press_index/changeover/evac pn=LINE":           "sent drops=BUF,PAIR",
	"group-home-staging/two_robot_press_index/changeover/evac pn=none":           "sent drops=BUF,PAIR",
	"group-home-staging/two_robot_press_index/changeover/supply pn=LINE":         "sent drops=LINE",
	"group-home-staging/two_robot_press_index/changeover/supply pn=none":         "sent drops=LINE",
	"group-home-staging/two_robot_press_index/steady/A pn=LINE":                  "sent drops=BUF,PAIR",
	"group-home-staging/two_robot_press_index/steady/A pn=none":                  "sent drops=BUF,PAIR",
	"group-home-staging/two_robot_press_index/steady/B pn=LINE":                  "sent drops=LINE",
	"group-home-staging/two_robot_press_index/steady/B pn=none":                  "sent drops=LINE",
	"produce-group-home-staging/any/changeover/drop-release pn=LINE":             "sent drops=BUF",
	"produce-group-home-staging/any/changeover/drop-release pn=none":             "sent drops=BUF",
	"produce-group-home-staging/any/changeover/tooling pn=LINE":                  "sent drops=BUF,LINE",
	"produce-group-home-staging/any/changeover/tooling pn=none":                  "sent drops=BUF,LINE",
	"produce-group-home-staging/sequential/changeover/A pn=LINE":                 "sent drops=BUF,LINE",
	"produce-group-home-staging/sequential/changeover/A pn=none":                 "sent drops=BUF,LINE",
	"produce-group-home-staging/sequential/steady/A pn=LINE":                     "sent drops=BUF",
	"produce-group-home-staging/sequential/steady/A pn=none":                     "sent drops=BUF",
	"produce-group-home-staging/sequential/steady/backfill pn=LINE":              "sent drops=LINE",
	"produce-group-home-staging/sequential/steady/backfill pn=none":              "sent drops=LINE",
	"produce-group-home-staging/single_robot/changeover/B pn=LINE":               "sent drops=HOME-B,OSTAGE,LINE,BUF",
	"produce-group-home-staging/single_robot/changeover/B pn=none":               "sent drops=HOME-B,OSTAGE,LINE,BUF",
	"produce-group-home-staging/single_robot/steady/A pn=LINE":                   "sent drops=HOME,OSTAGE,LINE,BUF",
	"produce-group-home-staging/single_robot/steady/A pn=none":                   "sent drops=HOME,OSTAGE,LINE,BUF",
	"produce-group-home-staging/two_robot/changeover/evac pn=LINE":               "sent drops=BUF",
	"produce-group-home-staging/two_robot/changeover/evac pn=none":               "sent drops=BUF",
	"produce-group-home-staging/two_robot/changeover/supply pn=LINE":             "sent drops=HOME-B,LINE",
	"produce-group-home-staging/two_robot/changeover/supply pn=none":             "sent drops=HOME-B,LINE",
	"produce-group-home-staging/two_robot/steady/A pn=LINE":                      "sent drops=HOME,LINE",
	"produce-group-home-staging/two_robot/steady/A pn=none":                      "sent drops=HOME,LINE",
	"produce-group-home-staging/two_robot/steady/B pn=LINE":                      "sent drops=BUF",
	"produce-group-home-staging/two_robot/steady/B pn=none":                      "sent drops=BUF",
	"produce-group-home-staging/two_robot_press_index/changeover/evac pn=LINE":   "sent drops=BUF,PAIR",
	"produce-group-home-staging/two_robot_press_index/changeover/evac pn=none":   "sent drops=BUF,PAIR",
	"produce-group-home-staging/two_robot_press_index/changeover/supply pn=LINE": "sent drops=LINE",
	"produce-group-home-staging/two_robot_press_index/changeover/supply pn=none": "sent drops=LINE",
	"produce-group-home-staging/two_robot_press_index/steady/A pn=LINE":          "sent drops=BUF,PAIR",
	"produce-group-home-staging/two_robot_press_index/steady/A pn=none":          "sent drops=BUF,PAIR",
	"produce-group-home-staging/two_robot_press_index/steady/B pn=LINE":          "sent drops=LINE",
	"produce-group-home-staging/two_robot_press_index/steady/B pn=none":          "sent drops=LINE",
	"home-fed/any/changeover/drop-release pn=LINE":                               "sent drops=OUT",
	"home-fed/any/changeover/drop-release pn=none":                               "sent drops=OUT",
	"home-fed/any/changeover/tooling pn=LINE":                                    "sent drops=OUT,LINE",
	"home-fed/any/changeover/tooling pn=none":                                    "sent drops=OUT,LINE",
	"home-fed/sequential/changeover/A pn=LINE":                                   "sent drops=OUT,LINE",
	"home-fed/sequential/changeover/A pn=none":                                   "sent drops=OUT,LINE",
	"home-fed/sequential/steady/A pn=LINE":                                       "sent drops=OUT",
	"home-fed/sequential/steady/A pn=none":                                       "sent drops=OUT",
	"home-fed/sequential/steady/backfill pn=LINE":                                "sent drops=LINE", // moved by brief H H1 (a): B23 closed, a leg that fills its line is left to go there
	"home-fed/sequential/steady/backfill pn=none":                                "sent drops=LINE", // moved by brief J J3: the drop is at its line, no loader member, and is left alone
	"home-fed/single_robot/changeover/B pn=LINE":                                 "sent drops=STAGE,OSTAGE,LINE,OUT",
	"home-fed/single_robot/changeover/B pn=none":                                 "sent drops=STAGE,OSTAGE,LINE,OUT",
	"home-fed/single_robot/steady/A pn=LINE":                                     "sent drops=STAGE,OSTAGE,LINE,OUT",
	"home-fed/single_robot/steady/A pn=none":                                     "sent drops=STAGE,OSTAGE,LINE,OUT",
	"home-fed/two_robot/changeover/evac pn=LINE":                                 "sent drops=OUT",
	"home-fed/two_robot/changeover/evac pn=none":                                 "sent drops=OUT",
	"home-fed/two_robot/changeover/supply pn=LINE":                               "sent drops=STAGE,LINE",
	"home-fed/two_robot/changeover/supply pn=none":                               "sent drops=STAGE,LINE",
	"home-fed/two_robot/steady/A pn=LINE":                                        "sent drops=STAGE,LINE",
	"home-fed/two_robot/steady/A pn=none":                                        "sent drops=STAGE,LINE",
	"home-fed/two_robot/steady/B pn=LINE":                                        "sent drops=OUT",
	"home-fed/two_robot/steady/B pn=none":                                        "sent drops=OUT",
	"home-fed/two_robot_press_index/changeover/evac pn=LINE":                     "sent drops=OUT,PAIR",
	"home-fed/two_robot_press_index/changeover/evac pn=none":                     "sent drops=OUT,PAIR",
	"home-fed/two_robot_press_index/changeover/supply pn=LINE":                   "sent drops=LINE",
	"home-fed/two_robot_press_index/changeover/supply pn=none":                   "sent drops=LINE",
	"home-fed/two_robot_press_index/steady/A pn=LINE":                            "sent drops=OUT,PAIR",
	"home-fed/two_robot_press_index/steady/A pn=none":                            "sent drops=OUT,PAIR",
	"home-fed/two_robot_press_index/steady/B pn=LINE":                            "sent drops=LINE",
	"home-fed/two_robot_press_index/steady/B pn=none":                            "sent drops=LINE",

	"home-return/any/changeover/drop-release pn=LINE":             "sent drops=BUF",
	"home-return/any/changeover/drop-release pn=none":             "sent drops=BUF",
	"home-return/any/changeover/tooling pn=LINE":                  "sent drops=BUF,LINE", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-return/any/changeover/tooling pn=none":                  "sent drops=BUF,LINE", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-return/sequential/changeover/A pn=LINE":                 "sent drops=BUF,LINE", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-return/sequential/changeover/A pn=none":                 "sent drops=BUF,LINE", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-return/sequential/steady/A pn=LINE":                     "sent drops=BUF",
	"home-return/sequential/steady/A pn=none":                     "sent drops=BUF",
	"home-return/sequential/steady/backfill pn=LINE":              "sent drops=LINE",
	"home-return/sequential/steady/backfill pn=none":              "sent drops=LINE",
	"home-return/single_robot/changeover/B pn=LINE":               "sent drops=STAGE,OSTAGE,LINE,BUF", // HOME holds a cart this trip does not lift: a free buffer
	"home-return/single_robot/changeover/B pn=none":               "sent drops=STAGE,OSTAGE,LINE,BUF", // HOME holds a cart this trip does not lift: a free buffer
	"home-return/single_robot/steady/A pn=LINE":                   "sent drops=STAGE,OSTAGE,LINE,BUF", // HOME holds a cart this trip does not lift: a free buffer
	"home-return/single_robot/steady/A pn=none":                   "sent drops=STAGE,OSTAGE,LINE,BUF", // HOME holds a cart this trip does not lift: a free buffer
	"home-return/two_robot/changeover/evac pn=LINE":               "sent drops=BUF",
	"home-return/two_robot/changeover/evac pn=none":               "sent drops=BUF",
	"home-return/two_robot/changeover/supply pn=LINE":             "sent drops=STAGE,LINE",
	"home-return/two_robot/changeover/supply pn=none":             "sent drops=STAGE,LINE",
	"home-return/two_robot/steady/A pn=LINE":                      "sent drops=STAGE,LINE",
	"home-return/two_robot/steady/A pn=none":                      "sent drops=STAGE,LINE",
	"home-return/two_robot/steady/B pn=LINE":                      "sent drops=BUF",
	"home-return/two_robot/steady/B pn=none":                      "sent drops=BUF",
	"home-return/two_robot_press_index/changeover/evac pn=LINE":   "sent drops=BUF,PAIR", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-return/two_robot_press_index/changeover/evac pn=none":   "sent drops=BUF,PAIR", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-return/two_robot_press_index/changeover/supply pn=LINE": "sent drops=LINE",
	"home-return/two_robot_press_index/changeover/supply pn=none": "sent drops=LINE",
	"home-return/two_robot_press_index/steady/A pn=LINE":          "sent drops=BUF,PAIR", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-return/two_robot_press_index/steady/A pn=none":          "sent drops=BUF,PAIR", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-return/two_robot_press_index/steady/B pn=LINE":          "sent drops=LINE",
	"home-return/two_robot_press_index/steady/B pn=none":          "sent drops=LINE",

	"home-staging/any/changeover/drop-release pn=LINE":             "sent drops=BUF",
	"home-staging/any/changeover/drop-release pn=none":             "sent drops=BUF",
	"home-staging/any/changeover/tooling pn=LINE":                  "sent drops=BUF,LINE", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-staging/any/changeover/tooling pn=none":                  "sent drops=BUF,LINE", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-staging/sequential/changeover/A pn=LINE":                 "sent drops=BUF,LINE", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-staging/sequential/changeover/A pn=none":                 "sent drops=BUF,LINE", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-staging/sequential/steady/A pn=LINE":                     "sent drops=BUF",
	"home-staging/sequential/steady/A pn=none":                     "sent drops=BUF",
	"home-staging/sequential/steady/backfill pn=LINE":              "sent drops=LINE",             // moved by brief H H1 (a): B23 closed, a leg that fills its line is left to go there
	"home-staging/sequential/steady/backfill pn=none":              "sent drops=LINE",             // moved by brief J J3: the drop is at its line, no loader member, and is left alone
	"home-staging/single_robot/changeover/B pn=LINE":               "sent drops=OSTAGE,LINE,BUF",  // HOME holds a cart this trip does not lift: a free buffer
	"home-staging/single_robot/changeover/B pn=none":               "sent drops=OSTAGE,LINE,BUF",  // HOME holds a cart this trip does not lift: a free buffer
	"home-staging/single_robot/steady/A pn=LINE":                   "sent drops=OSTAGE,LINE,HOME", // moved by brief J J3: its own earlier lift empties HOME, so the old cart goes back on it
	"home-staging/single_robot/steady/A pn=none":                   "sent drops=OSTAGE,LINE,HOME", // moved by brief J J3: its own earlier lift empties HOME, so the old cart goes back on it
	"home-staging/two_robot/changeover/evac pn=LINE":               "sent drops=BUF",
	"home-staging/two_robot/changeover/evac pn=none":               "sent drops=BUF",
	"home-staging/two_robot/changeover/supply pn=LINE":             "sent drops=LINE",
	"home-staging/two_robot/changeover/supply pn=none":             "sent drops=LINE",
	"home-staging/two_robot/steady/A pn=LINE":                      "sent drops=LINE",
	"home-staging/two_robot/steady/A pn=none":                      "sent drops=LINE",
	"home-staging/two_robot/steady/B pn=LINE":                      "sent drops=HOME",     // A2's row: HOME, no stamp, so nothing holds its release
	"home-staging/two_robot/steady/B pn=none":                      "sent drops=HOME",     // moved by brief J J3: its partner lifts HOME's cart (no stamp), as the pn=LINE twin
	"home-staging/two_robot_press_index/changeover/evac pn=LINE":   "sent drops=BUF,PAIR", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-staging/two_robot_press_index/changeover/evac pn=none":   "sent drops=BUF,PAIR", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-staging/two_robot_press_index/changeover/supply pn=LINE": "sent drops=LINE",
	"home-staging/two_robot_press_index/changeover/supply pn=none": "sent drops=LINE",
	"home-staging/two_robot_press_index/steady/A pn=LINE":          "sent drops=BUF,PAIR", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-staging/two_robot_press_index/steady/A pn=none":          "sent drops=BUF,PAIR", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"home-staging/two_robot_press_index/steady/B pn=LINE":          "sent drops=LINE",
	"home-staging/two_robot_press_index/steady/B pn=none":          "sent drops=LINE",

	"staged/any/changeover/drop-release pn=LINE":             "sent drops=BUF",
	"staged/any/changeover/drop-release pn=none":             "sent drops=BUF",
	"staged/any/changeover/tooling pn=LINE":                  "sent drops=BUF,LINE", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"staged/any/changeover/tooling pn=none":                  "sent drops=BUF,LINE", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"staged/sequential/changeover/A pn=LINE":                 "sent drops=BUF,LINE", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"staged/sequential/changeover/A pn=none":                 "sent drops=BUF,LINE", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"staged/sequential/steady/A pn=LINE":                     "sent drops=BUF",
	"staged/sequential/steady/A pn=none":                     "sent drops=BUF",
	"staged/sequential/steady/backfill pn=LINE":              "sent drops=LINE",                   // moved by brief H H1 (a): B23 closed, a leg that fills its line is left to go there
	"staged/sequential/steady/backfill pn=none":              "sent drops=LINE",                   // moved by brief J J3: the drop is at its line, no loader member, and is left alone
	"staged/single_robot/changeover/B pn=LINE":               "sent drops=STAGE,OSTAGE,LINE,BUF",  // HOME holds a cart this trip does not lift: a free buffer
	"staged/single_robot/changeover/B pn=none":               "sent drops=STAGE,OSTAGE,LINE,BUF",  // HOME holds a cart this trip does not lift: a free buffer
	"staged/single_robot/steady/A pn=LINE":                   "sent drops=STAGE,OSTAGE,LINE,HOME", // moved by brief J J3: its own earlier lift empties HOME, so the old cart goes back on it
	"staged/single_robot/steady/A pn=none":                   "sent drops=STAGE,OSTAGE,LINE,HOME", // moved by brief J J3: its own earlier lift empties HOME, so the old cart goes back on it
	"staged/two_robot/changeover/evac pn=LINE":               "sent drops=BUF",
	"staged/two_robot/changeover/evac pn=none":               "sent drops=BUF",
	"staged/two_robot/changeover/supply pn=LINE":             "sent drops=STAGE,LINE",
	"staged/two_robot/changeover/supply pn=none":             "sent drops=STAGE,LINE",
	"staged/two_robot/steady/A pn=LINE":                      "sent drops=STAGE,LINE",
	"staged/two_robot/steady/A pn=none":                      "sent drops=STAGE,LINE",
	"staged/two_robot/steady/B pn=LINE":                      "sent drops=HOME+v(partner)", // ruling Q1 (2026-11-29): its partner's lift of HOME's cart, sent at dispatch, is stamped
	"staged/two_robot/steady/B pn=none":                      "sent drops=HOME+v(partner)", // ruling Q1 (2026-11-29): its partner's lift of HOME's cart, sent at dispatch, is stamped
	"staged/two_robot_press_index/changeover/evac pn=LINE":   "sent drops=BUF,PAIR",        // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"staged/two_robot_press_index/changeover/evac pn=none":   "sent drops=BUF,PAIR",        // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"staged/two_robot_press_index/changeover/supply pn=LINE": "sent drops=LINE",
	"staged/two_robot_press_index/changeover/supply pn=none": "sent drops=LINE",
	"staged/two_robot_press_index/steady/A pn=LINE":          "sent drops=BUF,PAIR", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"staged/two_robot_press_index/steady/A pn=none":          "sent drops=BUF,PAIR", // moved by brief H H1 (c): B24 closed, the drop on the occupied HOME goes to a free buffer
	"staged/two_robot_press_index/steady/B pn=LINE":          "sent drops=LINE",
	"staged/two_robot_press_index/steady/B pn=none":          "sent drops=LINE",

	// A produce line (brief J J0.2): its fetches are Empty, and the walk's world
	// stands empties on the homes and markets (stock). Every row lands where its
	// consume twin does, for the same reason (the park reads no role, and the
	// line's cart fits the home its part is pinned to). The staged delivery,
	// which asked a full where the stage set down an empty and waited, went
	// with the stage and its builders in brief J J2.
	"produce-home-fed/any/changeover/drop-release pn=LINE":             "sent drops=OUT",
	"produce-home-fed/any/changeover/drop-release pn=none":             "sent drops=OUT",
	"produce-home-fed/any/changeover/tooling pn=LINE":                  "sent drops=OUT,LINE",
	"produce-home-fed/any/changeover/tooling pn=none":                  "sent drops=OUT,LINE",
	"produce-home-fed/sequential/changeover/A pn=LINE":                 "sent drops=OUT,LINE",
	"produce-home-fed/sequential/changeover/A pn=none":                 "sent drops=OUT,LINE",
	"produce-home-fed/sequential/steady/A pn=LINE":                     "sent drops=OUT",
	"produce-home-fed/sequential/steady/A pn=none":                     "sent drops=OUT",
	"produce-home-fed/sequential/steady/backfill pn=LINE":              "sent drops=LINE",
	"produce-home-fed/sequential/steady/backfill pn=none":              "sent drops=LINE", // moved by brief J J3: the drop is at its line, no loader member, and is left alone
	"produce-home-fed/single_robot/changeover/B pn=LINE":               "sent drops=STAGE,OSTAGE,LINE,OUT",
	"produce-home-fed/single_robot/changeover/B pn=none":               "sent drops=STAGE,OSTAGE,LINE,OUT",
	"produce-home-fed/single_robot/steady/A pn=LINE":                   "sent drops=STAGE,OSTAGE,LINE,OUT",
	"produce-home-fed/single_robot/steady/A pn=none":                   "sent drops=STAGE,OSTAGE,LINE,OUT",
	"produce-home-fed/two_robot/changeover/evac pn=LINE":               "sent drops=OUT",
	"produce-home-fed/two_robot/changeover/evac pn=none":               "sent drops=OUT",
	"produce-home-fed/two_robot/changeover/supply pn=LINE":             "sent drops=STAGE,LINE",
	"produce-home-fed/two_robot/changeover/supply pn=none":             "sent drops=STAGE,LINE",
	"produce-home-fed/two_robot/steady/A pn=LINE":                      "sent drops=STAGE,LINE",
	"produce-home-fed/two_robot/steady/A pn=none":                      "sent drops=STAGE,LINE",
	"produce-home-fed/two_robot/steady/B pn=LINE":                      "sent drops=OUT",
	"produce-home-fed/two_robot/steady/B pn=none":                      "sent drops=OUT",
	"produce-home-fed/two_robot_press_index/changeover/evac pn=LINE":   "sent drops=OUT,PAIR",
	"produce-home-fed/two_robot_press_index/changeover/evac pn=none":   "sent drops=OUT,PAIR",
	"produce-home-fed/two_robot_press_index/changeover/supply pn=LINE": "sent drops=LINE",
	"produce-home-fed/two_robot_press_index/changeover/supply pn=none": "sent drops=LINE",
	"produce-home-fed/two_robot_press_index/steady/A pn=LINE":          "sent drops=OUT,PAIR",
	"produce-home-fed/two_robot_press_index/steady/A pn=none":          "sent drops=OUT,PAIR",
	"produce-home-fed/two_robot_press_index/steady/B pn=LINE":          "sent drops=LINE",
	"produce-home-fed/two_robot_press_index/steady/B pn=none":          "sent drops=LINE",

	"produce-home-return/any/changeover/drop-release pn=LINE":             "sent drops=BUF",
	"produce-home-return/any/changeover/drop-release pn=none":             "sent drops=BUF",
	"produce-home-return/any/changeover/tooling pn=LINE":                  "sent drops=BUF,LINE",
	"produce-home-return/any/changeover/tooling pn=none":                  "sent drops=BUF,LINE",
	"produce-home-return/sequential/changeover/A pn=LINE":                 "sent drops=BUF,LINE",
	"produce-home-return/sequential/changeover/A pn=none":                 "sent drops=BUF,LINE",
	"produce-home-return/sequential/steady/A pn=LINE":                     "sent drops=BUF",
	"produce-home-return/sequential/steady/A pn=none":                     "sent drops=BUF",
	"produce-home-return/sequential/steady/backfill pn=LINE":              "sent drops=LINE",
	"produce-home-return/sequential/steady/backfill pn=none":              "sent drops=LINE",
	"produce-home-return/single_robot/changeover/B pn=LINE":               "sent drops=STAGE,OSTAGE,LINE,BUF",
	"produce-home-return/single_robot/changeover/B pn=none":               "sent drops=STAGE,OSTAGE,LINE,BUF",
	"produce-home-return/single_robot/steady/A pn=LINE":                   "sent drops=STAGE,OSTAGE,LINE,BUF",
	"produce-home-return/single_robot/steady/A pn=none":                   "sent drops=STAGE,OSTAGE,LINE,BUF",
	"produce-home-return/two_robot/changeover/evac pn=LINE":               "sent drops=BUF",
	"produce-home-return/two_robot/changeover/evac pn=none":               "sent drops=BUF",
	"produce-home-return/two_robot/changeover/supply pn=LINE":             "sent drops=STAGE,LINE",
	"produce-home-return/two_robot/changeover/supply pn=none":             "sent drops=STAGE,LINE",
	"produce-home-return/two_robot/steady/A pn=LINE":                      "sent drops=STAGE,LINE",
	"produce-home-return/two_robot/steady/A pn=none":                      "sent drops=STAGE,LINE",
	"produce-home-return/two_robot/steady/B pn=LINE":                      "sent drops=BUF",
	"produce-home-return/two_robot/steady/B pn=none":                      "sent drops=BUF",
	"produce-home-return/two_robot_press_index/changeover/evac pn=LINE":   "sent drops=BUF,PAIR",
	"produce-home-return/two_robot_press_index/changeover/evac pn=none":   "sent drops=BUF,PAIR",
	"produce-home-return/two_robot_press_index/changeover/supply pn=LINE": "sent drops=LINE",
	"produce-home-return/two_robot_press_index/changeover/supply pn=none": "sent drops=LINE",
	"produce-home-return/two_robot_press_index/steady/A pn=LINE":          "sent drops=BUF,PAIR",
	"produce-home-return/two_robot_press_index/steady/A pn=none":          "sent drops=BUF,PAIR",
	"produce-home-return/two_robot_press_index/steady/B pn=LINE":          "sent drops=LINE",
	"produce-home-return/two_robot_press_index/steady/B pn=none":          "sent drops=LINE",

	"produce-home-staging/any/changeover/drop-release pn=LINE":             "sent drops=BUF",
	"produce-home-staging/any/changeover/drop-release pn=none":             "sent drops=BUF",
	"produce-home-staging/any/changeover/tooling pn=LINE":                  "sent drops=BUF,LINE",
	"produce-home-staging/any/changeover/tooling pn=none":                  "sent drops=BUF,LINE",
	"produce-home-staging/sequential/changeover/A pn=LINE":                 "sent drops=BUF,LINE",
	"produce-home-staging/sequential/changeover/A pn=none":                 "sent drops=BUF,LINE",
	"produce-home-staging/sequential/steady/A pn=LINE":                     "sent drops=BUF",
	"produce-home-staging/sequential/steady/A pn=none":                     "sent drops=BUF",
	"produce-home-staging/sequential/steady/backfill pn=LINE":              "sent drops=LINE",
	"produce-home-staging/sequential/steady/backfill pn=none":              "sent drops=LINE", // moved by brief J J3: the drop is at its line, no loader member, and is left alone
	"produce-home-staging/single_robot/changeover/B pn=LINE":               "sent drops=OSTAGE,LINE,BUF",
	"produce-home-staging/single_robot/changeover/B pn=none":               "sent drops=OSTAGE,LINE,BUF",
	"produce-home-staging/single_robot/steady/A pn=LINE":                   "sent drops=OSTAGE,LINE,HOME", // moved by brief J J3: its own earlier lift empties HOME, so the old cart goes back on it
	"produce-home-staging/single_robot/steady/A pn=none":                   "sent drops=OSTAGE,LINE,HOME", // moved by brief J J3: its own earlier lift empties HOME, so the old cart goes back on it
	"produce-home-staging/two_robot/changeover/evac pn=LINE":               "sent drops=BUF",
	"produce-home-staging/two_robot/changeover/evac pn=none":               "sent drops=BUF",
	"produce-home-staging/two_robot/changeover/supply pn=LINE":             "sent drops=LINE",
	"produce-home-staging/two_robot/changeover/supply pn=none":             "sent drops=LINE",
	"produce-home-staging/two_robot/steady/A pn=LINE":                      "sent drops=LINE",
	"produce-home-staging/two_robot/steady/A pn=none":                      "sent drops=LINE",
	"produce-home-staging/two_robot/steady/B pn=LINE":                      "sent drops=HOME",
	"produce-home-staging/two_robot/steady/B pn=none":                      "sent drops=HOME", // moved by brief J J3: its partner lifts HOME's cart (no stamp), as the pn=LINE twin
	"produce-home-staging/two_robot_press_index/changeover/evac pn=LINE":   "sent drops=BUF,PAIR",
	"produce-home-staging/two_robot_press_index/changeover/evac pn=none":   "sent drops=BUF,PAIR",
	"produce-home-staging/two_robot_press_index/changeover/supply pn=LINE": "sent drops=LINE",
	"produce-home-staging/two_robot_press_index/changeover/supply pn=none": "sent drops=LINE",
	"produce-home-staging/two_robot_press_index/steady/A pn=LINE":          "sent drops=BUF,PAIR",
	"produce-home-staging/two_robot_press_index/steady/A pn=none":          "sent drops=BUF,PAIR",
	"produce-home-staging/two_robot_press_index/steady/B pn=LINE":          "sent drops=LINE",
	"produce-home-staging/two_robot_press_index/steady/B pn=none":          "sent drops=LINE",

	"produce-staged/any/changeover/drop-release pn=LINE":             "sent drops=BUF",
	"produce-staged/any/changeover/drop-release pn=none":             "sent drops=BUF",
	"produce-staged/any/changeover/tooling pn=LINE":                  "sent drops=BUF,LINE",
	"produce-staged/any/changeover/tooling pn=none":                  "sent drops=BUF,LINE",
	"produce-staged/sequential/changeover/A pn=LINE":                 "sent drops=BUF,LINE",
	"produce-staged/sequential/changeover/A pn=none":                 "sent drops=BUF,LINE",
	"produce-staged/sequential/steady/A pn=LINE":                     "sent drops=BUF",
	"produce-staged/sequential/steady/A pn=none":                     "sent drops=BUF",
	"produce-staged/sequential/steady/backfill pn=LINE":              "sent drops=LINE",
	"produce-staged/sequential/steady/backfill pn=none":              "sent drops=LINE", // moved by brief J J3: the drop is at its line, no loader member, and is left alone
	"produce-staged/single_robot/changeover/B pn=LINE":               "sent drops=STAGE,OSTAGE,LINE,BUF",
	"produce-staged/single_robot/changeover/B pn=none":               "sent drops=STAGE,OSTAGE,LINE,BUF",
	"produce-staged/single_robot/steady/A pn=LINE":                   "sent drops=STAGE,OSTAGE,LINE,HOME", // moved by brief J J3: its own earlier lift empties HOME, so the old cart goes back on it
	"produce-staged/single_robot/steady/A pn=none":                   "sent drops=STAGE,OSTAGE,LINE,HOME", // moved by brief J J3: its own earlier lift empties HOME, so the old cart goes back on it
	"produce-staged/two_robot/changeover/evac pn=LINE":               "sent drops=BUF",
	"produce-staged/two_robot/changeover/evac pn=none":               "sent drops=BUF",
	"produce-staged/two_robot/changeover/supply pn=LINE":             "sent drops=STAGE,LINE",
	"produce-staged/two_robot/changeover/supply pn=none":             "sent drops=STAGE,LINE",
	"produce-staged/two_robot/steady/A pn=LINE":                      "sent drops=STAGE,LINE",
	"produce-staged/two_robot/steady/A pn=none":                      "sent drops=STAGE,LINE",
	"produce-staged/two_robot/steady/B pn=LINE":                      "sent drops=HOME+v(partner)", // ruling Q1 (2026-11-29): its partner's lift of HOME's cart, sent at dispatch, is stamped
	"produce-staged/two_robot/steady/B pn=none":                      "sent drops=HOME+v(partner)", // ruling Q1 (2026-11-29): its partner's lift of HOME's cart, sent at dispatch, is stamped
	"produce-staged/two_robot_press_index/changeover/evac pn=LINE":   "sent drops=BUF,PAIR",
	"produce-staged/two_robot_press_index/changeover/evac pn=none":   "sent drops=BUF,PAIR",
	"produce-staged/two_robot_press_index/changeover/supply pn=LINE": "sent drops=LINE",
	"produce-staged/two_robot_press_index/changeover/supply pn=none": "sent drops=LINE",
	"produce-staged/two_robot_press_index/steady/A pn=LINE":          "sent drops=BUF,PAIR",
	"produce-staged/two_robot_press_index/steady/A pn=none":          "sent drops=BUF,PAIR",
	"produce-staged/two_robot_press_index/steady/B pn=LINE":          "sent drops=LINE",
	"produce-staged/two_robot_press_index/steady/B pn=none":          "sent drops=LINE",

	// No staging through the home (brief M, the owner's third answers, C): a
	// 2-Robot Swap's Robot 1 waits under the new bin on its home (design round
	// 8's same-place return); a 1-Robot Swap's is rule 8's direct trip.
	"home-nostage/any/changeover/drop-release pn=LINE":                     "sent drops=BUF",
	"home-nostage/any/changeover/drop-release pn=none":                     "sent drops=BUF",
	"home-nostage/any/changeover/tooling pn=LINE":                          "sent drops=BUF,LINE",
	"home-nostage/any/changeover/tooling pn=none":                          "sent drops=BUF,LINE",
	"home-nostage/sequential/changeover/A pn=LINE":                         "sent drops=BUF,LINE",
	"home-nostage/sequential/changeover/A pn=none":                         "sent drops=BUF,LINE",
	"home-nostage/sequential/steady/A pn=LINE":                             "sent drops=BUF",
	"home-nostage/sequential/steady/A pn=none":                             "sent drops=BUF",
	"home-nostage/sequential/steady/backfill pn=LINE":                      "sent drops=LINE",
	"home-nostage/sequential/steady/backfill pn=none":                      "sent drops=LINE",
	"home-nostage/single_robot/changeover/A pn=LINE":                       "sent drops=BUF,LINE",
	"home-nostage/single_robot/changeover/A pn=none":                       "sent drops=BUF,LINE",
	"home-nostage/single_robot/steady/A pn=LINE":                           "sent drops=BUF,LINE",
	"home-nostage/single_robot/steady/A pn=none":                           "sent drops=BUF,LINE",
	"home-nostage/two_robot/changeover/evac pn=LINE":                       "sent drops=BUF",
	"home-nostage/two_robot/changeover/evac pn=none":                       "sent drops=BUF",
	"home-nostage/two_robot/changeover/supply pn=LINE":                     "sent drops=LINE",
	"home-nostage/two_robot/changeover/supply pn=none":                     "sent drops=LINE",
	"home-nostage/two_robot/steady/A pn=LINE":                              "sent drops=LINE",
	"home-nostage/two_robot/steady/A pn=none":                              "sent drops=LINE",
	"home-nostage/two_robot/steady/B pn=LINE":                              "sent drops=HOME",
	"home-nostage/two_robot/steady/B pn=none":                              "sent drops=HOME",
	"home-nostage/two_robot_press_index/changeover/evac pn=LINE":           "sent drops=BUF,PAIR",
	"home-nostage/two_robot_press_index/changeover/evac pn=none":           "sent drops=BUF,PAIR",
	"home-nostage/two_robot_press_index/changeover/supply pn=LINE":         "sent drops=LINE",
	"home-nostage/two_robot_press_index/changeover/supply pn=none":         "sent drops=LINE",
	"home-nostage/two_robot_press_index/steady/A pn=LINE":                  "sent drops=BUF,PAIR",
	"home-nostage/two_robot_press_index/steady/A pn=none":                  "sent drops=BUF,PAIR",
	"home-nostage/two_robot_press_index/steady/B pn=LINE":                  "sent drops=LINE",
	"home-nostage/two_robot_press_index/steady/B pn=none":                  "sent drops=LINE",
	"produce-home-nostage/any/changeover/drop-release pn=LINE":             "sent drops=BUF",
	"produce-home-nostage/any/changeover/drop-release pn=none":             "sent drops=BUF",
	"produce-home-nostage/any/changeover/tooling pn=LINE":                  "sent drops=BUF,LINE",
	"produce-home-nostage/any/changeover/tooling pn=none":                  "sent drops=BUF,LINE",
	"produce-home-nostage/sequential/changeover/A pn=LINE":                 "sent drops=BUF,LINE",
	"produce-home-nostage/sequential/changeover/A pn=none":                 "sent drops=BUF,LINE",
	"produce-home-nostage/sequential/steady/A pn=LINE":                     "sent drops=BUF",
	"produce-home-nostage/sequential/steady/A pn=none":                     "sent drops=BUF",
	"produce-home-nostage/sequential/steady/backfill pn=LINE":              "sent drops=LINE",
	"produce-home-nostage/sequential/steady/backfill pn=none":              "sent drops=LINE",
	"produce-home-nostage/single_robot/changeover/A pn=LINE":               "sent drops=BUF,LINE",
	"produce-home-nostage/single_robot/changeover/A pn=none":               "sent drops=BUF,LINE",
	"produce-home-nostage/single_robot/steady/A pn=LINE":                   "sent drops=BUF,LINE",
	"produce-home-nostage/single_robot/steady/A pn=none":                   "sent drops=BUF,LINE",
	"produce-home-nostage/two_robot/changeover/evac pn=LINE":               "sent drops=BUF",
	"produce-home-nostage/two_robot/changeover/evac pn=none":               "sent drops=BUF",
	"produce-home-nostage/two_robot/changeover/supply pn=LINE":             "sent drops=LINE",
	"produce-home-nostage/two_robot/changeover/supply pn=none":             "sent drops=LINE",
	"produce-home-nostage/two_robot/steady/A pn=LINE":                      "sent drops=LINE",
	"produce-home-nostage/two_robot/steady/A pn=none":                      "sent drops=LINE",
	"produce-home-nostage/two_robot/steady/B pn=LINE":                      "sent drops=HOME",
	"produce-home-nostage/two_robot/steady/B pn=none":                      "sent drops=HOME",
	"produce-home-nostage/two_robot_press_index/changeover/evac pn=LINE":   "sent drops=BUF,PAIR",
	"produce-home-nostage/two_robot_press_index/changeover/evac pn=none":   "sent drops=BUF,PAIR",
	"produce-home-nostage/two_robot_press_index/changeover/supply pn=LINE": "sent drops=LINE",
	"produce-home-nostage/two_robot_press_index/changeover/supply pn=none": "sent drops=LINE",
	"produce-home-nostage/two_robot_press_index/steady/A pn=LINE":          "sent drops=BUF,PAIR",
	"produce-home-nostage/two_robot_press_index/steady/A pn=none":          "sent drops=BUF,PAIR",
	"produce-home-nostage/two_robot_press_index/steady/B pn=LINE":          "sent drops=LINE",
	"produce-home-nostage/two_robot_press_index/steady/B pn=none":          "sent drops=LINE",
}

// clear takes every cart off role's node.
func (w *parkWorld) clear(t *testing.T, db *store.DB, role string) {
	t.Helper()
	bs, err := db.ListBinsByNode(w.at(t, db, role).ID)
	testutil.MustNoErr(t, err, "bins on "+role)
	for _, b := range bs {
		testutil.MustNoErr(t, db.DeleteBin(b.ID), "clear "+role)
	}
}

// fillBuffers stands a cart nobody lifts on both buffers.
func (w *parkWorld) fillBuffers(t *testing.T, db *store.DB) {
	t.Helper()
	w.put(t, db, "BUF", "PART-X", "pv-buf-full", 4)
	w.put(t, db, "BUF2", "PART-X", "pv-buf2-full", 4)
}

// manualOrderCase is the Manual Order page's complex order
// (shingo-edge/www/static/js/pages/manual-order.js, createOrder; the
// production page sends the same): fetch at the staging node, set it down
// there, a bare wait, lift it again, deliver. It has no Go builder; with no
// process node picked it reaches Core with none (handlers_api_orders.go,
// PressOf), the one door that does.
func manualOrderCase(t *testing.T, name, staging, production string) parkvectors.Case {
	t.Helper()
	steps, err := json.Marshal([]protocol.ComplexOrderStep{{Action: protocol.ActionPickup, Node: staging},
		{Action: protocol.ActionDropoff, Node: staging}, {Action: protocol.ActionWait},
		{Action: protocol.ActionPickup, Node: staging}, {Action: protocol.ActionDropoff, Node: production}})
	testutil.MustNoErr(t, err, "marshal "+name)
	return parkvectors.Case{Name: name, Config: "manual", Leg: "manual", PayloadCode: "PART-X", ProcessNode: "LINE",
		Steps: steps}
}

// parkRow is one of brief G's rows, in a world of its own: the walk's world,
// then world's changes.
type parkRow struct {
	name   string
	legs   []string // vector case names (a pair in creation order), or
	manual []string // a Manual Order page order: its staging and production nodes
	world  func(t *testing.T, db *store.DB, w *parkWorld)
	// noProcess sends the legs with no process node.
	noProcess bool
	// refuseLast: the fleet refuses the last leg's create in the first pass, and
	// a second pass sends it alone (its partner committed a pass earlier).
	refuseLast bool
	// want is each leg's landing (landing) after the pass; under refuseLast the
	// last leg's after the first pass, then after the second.
	want []string
	// sentence is the first leg's wait sentence, node names read as roles.
	sentence string
}

var parkBriefRows = []parkRow{
	// The two WELD-5 rows: since the owner's ruling Q1 (2026-11-29) the return's
	// home drop carries the stamp of the supply's lift, sent at dispatch, from
	// the pass and, a pass later, from the store.
	{name: "WELD-5: two-robot through its home with staging, every buffer full",
		legs:  []string{"staged/two_robot/steady/A", "staged/two_robot/steady/B"},
		world: func(t *testing.T, db *store.DB, w *parkWorld) { w.fillBuffers(t, db) },
		want:  []string{"sent drops=STAGE,LINE", "sent drops=HOME+v(partner)"}},
	{name: "WELD-5: the return's create refused, sent alone a pass later, the full not yet lifted",
		legs:       []string{"staged/two_robot/steady/A", "staged/two_robot/steady/B"},
		refuseLast: true,
		want: []string{"sent drops=STAGE,LINE", "queued:fleet-error drops=HOME+v(partner)",
			"sent drops=HOME+v(partner)"}},
	{name: "A's line: home as source, staging and destination, every buffer full",
		legs:  []string{"home-staging/two_robot/steady/A", "home-staging/two_robot/steady/B"},
		world: func(t *testing.T, db *store.DB, w *parkWorld) { w.fillBuffers(t, db) },
		want:  []string{"sent drops=LINE", "sent drops=HOME"}},
	{name: "A's line: a buffer holding an empty, the other full",
		legs: []string{"home-staging/two_robot/steady/A", "home-staging/two_robot/steady/B"},
		world: func(t *testing.T, db *store.DB, w *parkWorld) {
			w.put(t, db, "BUF", "", "pv-buf-empty", 0)
			w.put(t, db, "BUF2", "PART-X", "pv-buf2-full", 4)
		},
		want: []string{"sent drops=LINE", "sent drops=HOME"}},
	{name: "A's line: the return's create refused, sent alone a pass later",
		legs:       []string{"home-staging/two_robot/steady/A", "home-staging/two_robot/steady/B"},
		refuseLast: true,
		want:       []string{"sent drops=LINE", "queued:fleet-error drops=HOME", "sent drops=HOME"}},
	{name: "Sequential removal through its home, no buffer free",
		legs:     []string{"staged/sequential/steady/A"},
		world:    func(t *testing.T, db *store.DB, w *parkWorld) { w.fillBuffers(t, db) },
		want:     []string{"pending:loader-park-no-slot drops=HOME"},
		sentence: "Waiting for a slot at HOME — empty one of HOME, BUF, BUF2 and it goes"},
	{name: "Sequential removal, two homes (the second bare), no buffer free",
		legs: []string{"staged/sequential/steady/A"},
		world: func(t *testing.T, db *store.DB, w *parkWorld) {
			w.addHome2(t, db)
			w.fillBuffers(t, db)
		},
		// brief H H1 (b): was pending:loader-park-no-slot drops=HOME, waiting
		// "... empty one of HOME, BUF, BUF2, HOME2 and it goes" with HOME2 bare.
		want: []string{"sent drops=HOME2"}},
	{name: "Sequential removal, two homes (the second holding a cart), no buffer free",
		legs: []string{"staged/sequential/steady/A"},
		world: func(t *testing.T, db *store.DB, w *parkWorld) {
			w.addHome2(t, db)
			w.put(t, db, "HOME2", "PART-X", "pv-home2-full", 10)
			w.fillBuffers(t, db)
		},
		want:     []string{"pending:loader-park-no-slot drops=HOME"},
		sentence: "Waiting for a slot at HOME — empty one of HOME, BUF, BUF2, HOME2 and it goes"},
	{name: "Sequential removal, two homes (the second bare), a buffer free",
		legs:  []string{"staged/sequential/steady/A"},
		world: func(t *testing.T, db *store.DB, w *parkWorld) { w.addHome2(t, db) },
		want:  []string{"sent drops=HOME2"}}, // brief H H1 (b): was BUF
	{name: "Sequential backfill after its removal landed in a buffer (B23)",
		legs: []string{"staged/sequential/steady/backfill"},
		world: func(t *testing.T, db *store.DB, w *parkWorld) {
			w.clear(t, db, "LINE")
			w.put(t, db, "BUF", "", "pv-removed-empty", 0)
		},
		want: []string{"sent drops=LINE"}}, // brief H H1 (a): was HOME, set back down on the home it lifts from
	{name: "Part change through two homes, the old home bare",
		legs:  []string{"staged/sequential/changeover/A"},
		world: func(t *testing.T, db *store.DB, w *parkWorld) { w.clear(t, db, "HOME") },
		want:  []string{"sent drops=HOME,LINE"}},
	{name: "Two-robot part change through two homes, the old home bare",
		legs:  []string{"staged/two_robot/changeover/supply", "staged/two_robot/changeover/evac"},
		world: func(t *testing.T, db *store.DB, w *parkWorld) { w.clear(t, db, "HOME") },
		want:  []string{"sent drops=STAGE,LINE", "sent drops=HOME"}},
	{name: "Manual Order page: staged at STAGE, delivered onto HOME, no process node",
		manual:    []string{"STAGE", "HOME"},
		world:     func(t *testing.T, db *store.DB, w *parkWorld) { w.put(t, db, "STAGE", "PART-X", "pv-manual-cart", 10) },
		noProcess: true,
		want:      []string{"sent drops=STAGE,BUF"}},
	{name: "Manual Order page: staged at HOME, delivered to the line, no process node",
		manual:    []string{"HOME", "LINE"},
		noProcess: true,
		want:      []string{"sent drops=HOME,LINE"}},
}

// TestLoaderPark_TheBriefsRows pins where today's park lands the rows brief G
// names, each in a world of its own: the two-robot lines through a home (with
// staging, and A's line with none) including a partner committed a pass
// earlier; the Sequential rows behind B23; the part change behind B24; the two
// homes; the one door that sends no process node.
func TestLoaderPark_TheBriefsRows(t *testing.T) {
	t.Parallel()
	cases, err := parkvectors.Cases()
	testutil.MustNoErr(t, err, "the park vectors")
	byName := map[string]parkvectors.Case{}
	for _, c := range cases {
		byName[c.Name] = c
	}
	for _, row := range parkBriefRows {
		row := row
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			var unit []parkvectors.Case
			for _, n := range row.legs {
				c, ok := byName[n]
				if !ok {
					t.Fatalf("the park vectors hold no %s", n)
				}
				unit = append(unit, c)
			}
			if row.manual != nil {
				unit = append(unit, manualOrderCase(t, "manual/"+row.manual[0]+"-"+row.manual[1], row.manual[0],
					row.manual[1]))
			}
			db := testDB(t)
			w := newParkWorld(t, db)
			w.stock(t, db, string(protocol.ClaimRoleConsume))
			if row.world != nil {
				row.world(t, db, w)
			}
			backend := &failCreateFor{MockTrackingBackend: testdb.NewTrackingBackend()}
			if row.refuseLast {
				backend.uuid = parkLegUUID(unit[len(unit)-1].Name)
			}
			d, _ := newTestDispatcher(t, db, backend)
			uuids := w.submitUnit(t, d, unit, !row.noProcess)
			prScanPass(t, d, db, uuids...)
			var got []string
			for _, u := range uuids {
				got = append(got, w.landing(t, db, u))
			}
			if row.refuseLast {
				backend.uuid = ""
				prScanPass(t, d, db, uuids[len(uuids)-1])
				got = append(got, w.landing(t, db, uuids[len(uuids)-1]))
			}
			if strings.Join(got, " | ") != strings.Join(row.want, " | ") {
				t.Errorf("lands\n\t%q\npinned\n\t%q", got, row.want)
			}
			if row.sentence != "" {
				if s := w.sentence(t, db, uuids[0]); s != row.sentence {
					t.Errorf("waits saying %q, pinned %q", s, row.sentence)
				}
			}
		})
	}
}

// TestLoaderPark_TheCartOfTheStep: a set-down at a loader member is asked about
// the cart that step carries, not the trip's first lift (brief J J3). A 1-Robot
// Swap's part change lifts the new part's full off HOME-B first and sets the
// line's old cart down on HOME last. Read as the first lift's cart, that old
// cart was a PART-Y cart pointed at PART-X's home, and the park said so in a
// payload-mismatch WARN for a cart that belongs there. It lands where it did
// (BUF: HOME still holds its spare), and says nothing about a mismatch.
//
// serial: the package's log (captureDispatchLog swaps the standard logger's output, which every test writes to)
func TestLoaderPark_TheCartOfTheStep(t *testing.T) {
	const leg = "staged/single_robot/changeover/B"
	cases, err := parkvectors.Cases()
	testutil.MustNoErr(t, err, "the park vectors")
	var unit []parkvectors.Case
	for _, c := range cases {
		if c.Name == leg {
			unit = append(unit, c)
		}
	}
	if len(unit) != 1 {
		t.Fatalf("the park vectors hold %d legs named %s, want 1", len(unit), leg)
	}
	db := testDB(t)
	w := newParkWorld(t, db)
	w.stock(t, db, unit[0].Role)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	logs := captureDispatchLog(t)
	uuids := w.submitUnit(t, d, unit, true)
	prScanPass(t, d, db, uuids...)
	key := parkPinKey(leg, true)
	if got, want := w.landing(t, db, uuids[0]), parkBuilderPins[key]; got != want {
		t.Errorf("%s lands %q, pinned %q", key, got, want)
	}
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "does not belong on home") {
			t.Errorf("the line's old cart was read as another part's: %s", line)
		}
	}
}
