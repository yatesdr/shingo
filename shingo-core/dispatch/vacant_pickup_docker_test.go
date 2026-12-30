//go:build docker

package dispatch

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/plantclaims"
)

// vacant_pickup_docker_test.go — a press pair whose index leg names a vacant
// on-deck position: Core waits for a carrier coming to it, holds for a carrier
// named by a move taking it away, and otherwise fetches the carrier from the
// claim's inbound source (reanchorVacantPickup), for both roles, flipped and
// unflipped; and every pickup the fallback must leave alone. The pair is a
// steady swap, attached as the Edge attaches it to its cell's episode: the
// fetch is a steady leg's alone (a changeover's leg, and a leg whose episode
// Core does not hold, wait for the carrier coming instead).

// vpCell is one fed press cell, its claim mirrored for station line-1: the
// press, its on-deck (DECK), the claim's inbound source (IN, holding the
// carrier the fallback fetches), the node R1's refill fetches from (REFILL)
// and the outbound (OUT).
type vpCell struct {
	t                            *testing.T
	db                           *store.DB
	d                            *Dispatcher
	role                         protocol.ClaimRole
	part                         string
	binType                      int64
	press, deck, in, refill, out *nodes.Node
	inCarrier                    *bins.Bin
	// origin is the cell's open episode, which the pair's legs are attached to.
	origin string
	// elseFrom is what the index leg's lift at the on-deck names as where to
	// fetch from, blank for an Edge that names nothing.
	elseFrom string
}

func newVPCell(t *testing.T, prefix string, role protocol.ClaimRole) vpCell {
	t.Helper()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	c := vpCell{t: t, db: db, d: d, role: role, part: sd.Payload.Code, binType: sd.BinType.ID,
		press: prNode(t, db, prefix+"-PRESS"), deck: prNode(t, db, prefix+"-DECK"),
		in: prNode(t, db, prefix+"-IN"), refill: prNode(t, db, prefix+"-REFILL"), out: prNode(t, db, prefix+"-OUT")}
	prResident(t, db, c.press, sd.BinType.ID, c.part, prefix+"-ON-PRESS")
	c.inCarrier = c.carrierAt(c.in, prefix+"-AT-IN")
	c.carrierAt(c.refill, prefix+"-AT-REFILL")
	c.claim(t, nil)
	c.origin = testdb.OpenEpisode(t, db, protocol.EpisodeKindCell,
		protocol.CellEpisodeKey("VP-PROC", c.part, role))
	return c
}

// submitLeg sends one leg attached to origin (the cell's episode for a steady
// swap; "" for an orphan), as the Edge sends it.
func (c vpCell) submitLeg(uuid, sibling, origin string, steps ...protocol.ComplexOrderStep) {
	class := protocol.OriginClassAttached
	if origin == "" {
		class = ""
	}
	c.d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
		OrderUUID: uuid, PayloadCode: c.part, Quantity: 1, ProcessNode: c.press.Name,
		SiblingOrderUUID: sibling, Steps: steps, OriginID: origin, OriginClass: class,
	})
}

// carrierAt stands the carrier the role's index carries at node: an empty for
// produce, a full of the part for consume.
func (c vpCell) carrierAt(node *nodes.Node, label string) *bins.Bin {
	c.t.Helper()
	if c.role == protocol.ClaimRoleConsume {
		return prResident(c.t, c.db, node, c.binType, c.part, label)
	}
	return testdb.CreateBinAtNode(c.t, c.db, "", node.ID, label)
}

// reread is b as the store holds it now.
func (c vpCell) reread(b *bins.Bin) *bins.Bin {
	c.t.Helper()
	got, err := c.db.GetBin(b.ID)
	testutil.MustNoErr(c.t, err, "re-read "+b.Label)
	return got
}

// claim mirrors the press's claim; extra rows ride the same report.
func (c vpCell) claim(t *testing.T, extra []plantclaims.ClaimRow) {
	t.Helper()
	rows := append([]plantclaims.ClaimRow{{
		ProcessID: "VP-PROC", StyleID: "VP-STYLE", CoreNodeName: c.press.Name, Role: c.role,
		SwapMode: protocol.SwapModeTwoRobotPressIndex, PayloadCode: c.part, InboundSource: c.in.Name,
		OutboundDestination: c.out.Name, PairedCoreNode: c.deck.Name,
	}}, extra...)
	_, err := c.db.ReplacePlantClaimsFromStation("VP-PROC", "line-1",
		[]plantclaims.StyleRow{{ProcessID: "VP-PROC", StyleID: "VP-STYLE", IsActive: true}}, rows, nil, 0)
	testutil.MustNoErr(t, err, "the press's claim")
}

// pickDeck is the index leg's on-deck pickup as the Edge's steady-state
// builder writes it: Empty-flagged on a produce press, plain on a consume one.
func (c vpCell) pickDeck() protocol.ComplexOrderStep {
	s := prPick(c.deck.Name)
	s.Empty, s.ElseFrom = c.role == protocol.ClaimRoleProduce, c.elseFrom
	return s
}

func (c vpCell) pickRefill() protocol.ComplexOrderStep {
	s := prPick(c.refill.Name)
	s.Empty = c.role == protocol.ClaimRoleProduce
	return s
}

// submitPair sends the steady-state pair (R1 lifts the press and, unflipped,
// refills the on-deck; R2 indexes the on-deck onto the press and, flipped,
// refills it), each leg naming the partner it is given ("" for a blank link).
func (c vpCell) submitPair(prefix string, flipped bool, r1Names, r2Names string) (r1, r2 string) {
	r1, r2 = prefix+"-r1", prefix+"-r2"
	r1Steps := []protocol.ComplexOrderStep{prWait(c.press.Name), prPick(c.press.Name), prDrop(c.out.Name)}
	r2Steps := []protocol.ComplexOrderStep{prWait(c.deck.Name), c.pickDeck(), prDrop(c.press.Name)}
	if flipped {
		r2Steps = append(r2Steps, c.pickRefill(), prDrop(c.deck.Name))
	} else {
		r1Steps = append(r1Steps, c.pickRefill(), prDrop(c.deck.Name))
	}
	c.submitLeg(r1, r1Names, c.origin, r1Steps...)
	c.submitLeg(r2, r2Names, c.origin, r2Steps...)
	return r1, r2
}

func (c vpCell) scan(uuids ...string) {
	for range 3 {
		prScanPass(c.t, c.d, c.db, uuids...)
	}
}

// requireTook says the pair went to the fleet with the index leg's on-deck
// pickup moved to the carrier at want.
func (c vpCell) requireTook(r1, r2 string, want *nodes.Node) {
	c.t.Helper()
	l1, l2 := prReloadUUID(c.t, c.db, r1), prReloadUUID(c.t, c.db, r2)
	if l1.VendorOrderID == "" || l2.VendorOrderID == "" {
		c.t.Fatalf("the pair did not go: r1 %s code %q cause %q, r2 %s code %q cause %q", l1.Status, l1.QueueCode,
			l1.QueueCause, l2.Status, l2.QueueCode, l2.QueueCause)
	}
	var steps []protocol.ComplexOrderStep
	testutil.MustNoErr(c.t, json.Unmarshal([]byte(l2.StepsJSON), &steps), "r2 steps")
	if steps[1].Node != want.Name {
		c.t.Errorf("the index leg's on-deck pickup is at %s, want %s", steps[1].Node, want.Name)
	}
}

// requireHolds says both legs hold, unsent, on the code given.
func (c vpCell) requireHolds(code protocol.QueueCode, uuids ...string) {
	c.t.Helper()
	for _, u := range uuids {
		o := prReloadUUID(c.t, c.db, u)
		if o.VendorOrderID != "" || o.QueueCode != string(code) {
			c.t.Errorf("%s: %s vendor %q code %q cause %q, want held on %s", u, o.Status, o.VendorOrderID,
				o.QueueCode, o.QueueCause, code)
		}
	}
}

// TestVacantPickup_APairNeverWaitsOnItsOwnRefill: with nothing else coming to
// the vacant on-deck, the pair fetches the index leg's carrier from the claim's
// inbound source, never waiting on its own R1's refill to that position, for
// both roles, flipped and unflipped, and whichever side carries the sibling
// link (it is best-effort from the supply back to the evac). A consume pair
// fetches a full of the part.
func TestVacantPickup_APairNeverWaitsOnItsOwnRefill(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
		for _, flipped := range []bool{false, true} {
			for _, link := range []string{"both", "r1 only", "r2 only"} {
				name := string(role) + map[bool]string{false: "/unflipped", true: "/flipped"}[flipped] + "/" + link
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					c := newVPCell(t, "VP1", role)
					r1Names, r2Names := "VP1-r2", "VP1-r1"
					switch link {
					case "r1 only":
						r2Names = ""
					case "r2 only":
						r1Names = ""
					}
					r1, r2 := c.submitPair("VP1", flipped, r1Names, r2Names)
					c.scan(r1, r2)
					c.requireTook(r1, r2, c.in)
				})
			}
		}
	}
}

// liveOrder stands another live order for the coming read: placing at the
// on-deck by its steps (a complex leg) or its delivery node (a plain one). A
// `dispatched` one is born `pending` and names its job (sg-<uuid>) in the
// write that moves it: the INSERT does not bind a vendor id.
func (c vpCell) liveOrder(uuid string, orderType protocol.OrderType, status protocol.Status, delivery string, steps []resolvedStep) *orders.Order {
	c.t.Helper()
	raw := ""
	if steps != nil {
		j, err := json.Marshal(steps)
		testutil.MustNoErr(c.t, err, "steps")
		raw = string(j)
	}
	born := status
	if status == protocol.StatusDispatched {
		born = protocol.StatusPending
	}
	o := &orders.Order{EdgeUUID: uuid, StationUID: "line-1", OrderType: orderType, Status: born, Quantity: 1,
		PayloadCode: c.part, DeliveryNode: delivery, ProcessNode: c.press.Name, StepsJSON: raw}
	testutil.MustNoErr(c.t, c.db.CreateOrder(o), "order "+uuid)
	if status == protocol.StatusDispatched {
		testdb.SeedDispatched(c.t, c.db, o.ID, "sg-"+uuid)
		o.Status, o.VendorOrderID = status, "sg-"+uuid
	}
	return o
}

// TestVacantPickup_ACarrierComingIsWaitedFor: another live order placing a
// carrier at the vacant on-deck holds the pair, both legs on
// waiting_for_outside (parkPair copies the wait to the partner): a previous
// pair's refill still travelling, and a prime the market cannot fill yet
// (queued). Cancelled, it is no longer coming and the pair fetches its own.
func TestVacantPickup_ACarrierComingIsWaitedFor(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		make func(c vpCell) *orders.Order
	}{
		{"a previous pair's refill still travelling", func(c vpCell) *orders.Order {
			return c.liveOrder("prev-r1", protocol.OrderTypeComplex, protocol.StatusInTransit, c.deck.Name,
				prResolved(prWait(c.press.Name), prPick(c.press.Name), prDrop(c.out.Name), prPick(c.refill.Name), prDrop(c.deck.Name)))
		}},
		{"a prime the market cannot fill yet (queued)", func(c vpCell) *orders.Order {
			return c.liveOrder("prime", protocol.OrderTypeRetrieve, protocol.StatusQueued, c.deck.Name, nil)
		}},
		{"a complex leg whose delivery node is blank", func(c vpCell) *orders.Order {
			return c.liveOrder("blank-leg", protocol.OrderTypeComplex, protocol.StatusDispatched, "",
				prResolved(prPick(c.refill.Name), prDrop(c.deck.Name)))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			cell := newVPCell(t, "VP2", protocol.ClaimRoleProduce)
			coming := c.make(cell)
			r1, r2 := cell.submitPair("VP2", false, "VP2-r2", "VP2-r1")
			cell.scan(r1, r2)
			cell.requireHolds(protocol.QueueWaitingForOutside, r1, r2)

			_, err := cell.db.Exec(`UPDATE orders SET status = 'cancelled' WHERE id = $1`, coming.ID)
			testutil.MustNoErr(t, err, "cancel the coming order")
			cell.scan(r1, r2)
			cell.requireTook(r1, r2, cell.in)
		})
	}
}

// TestVacantPickup_ALegThatOnlyLiftsThereIsNotComing: a live leg that lifts
// from the on-deck and sets nothing down there is not a carrier coming to it.
func TestVacantPickup_ALegThatOnlyLiftsThereIsNotComing(t *testing.T) {
	t.Parallel()
	c := newVPCell(t, "VP3", protocol.ClaimRoleProduce)
	c.liveOrder("lifter", protocol.OrderTypeComplex, protocol.StatusInTransit, c.out.Name,
		prResolved(prPick(c.deck.Name), prDrop(c.out.Name)))
	r1, r2 := c.submitPair("VP3", false, "VP3-r2", "VP3-r1")
	c.scan(r1, r2)
	c.requireTook(r1, r2, c.in)
}

// TestVacantPickup_ANamedMoveOffTheOutsideHoldsThePair is SEND BACK then
// REQUEST SWAP: the cart on the on-deck is the cart of a station's move
// taking it to the outbound, issued through the wire door, which holds it from
// the issue, so the index leg's find passes over it and the pair holds on
// waiting_for_outside. The move lifts and a carrier is coming: still
// waiting_for_outside. It lands: the pair takes it. The first two passes on
// that one wait say the pair's line once (WaitLines).
func TestVacantPickup_ANamedMoveOffTheOutsideHoldsThePair(t *testing.T) {
	t.Parallel()
	c := newVPCell(t, "VP4", protocol.ClaimRoleProduce)
	outside := testdb.CreateBinAtNode(t, c.db, "", c.deck.ID, "VP4-OUTSIDE")
	c.d.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: "send-back-move",
		OrderType: protocol.OrderTypeMove, Quantity: 1, SourceNode: c.deck.Name, DeliveryNode: c.out.Name,
		BinID: outside.ID})
	move := prReloadUUID(t, c.db, "send-back-move")
	if testdb.OnlyCart(t, move) == nil || *testdb.OnlyCart(t, move) != outside.ID {
		t.Fatalf("fixture: SEND BACK's move holds %v, want its cart %d from its issue", testdb.OnlyCart(t, move), outside.ID)
	}

	r1, r2 := c.submitPair("VP4", false, "VP4-r2", "VP4-r1")
	said := prCaptureDebug(t, c.d)
	c.scan(r1, r2)
	c.requireHolds(protocol.QueueWaitingForOutside, r1, r2)
	if b := c.reread(outside); b.ClaimedBy != nil {
		t.Fatalf("the named cart is claimed by %d; the index leg must leave it to its move", *b.ClaimedBy)
	}

	// The move is sent and claims its cart before it lifts it: the find no
	// longer returns the cart, and the pair still holds for outside material.
	_, err := c.db.Exec(`UPDATE bins SET claimed_by = $1 WHERE id = $2`, move.ID, outside.ID)
	testutil.MustNoErr(t, err, "the move claims its cart")
	testdb.SeedDispatched(t, c.db, move.ID, "sg-send-back-move") // the move is sent: the fleet has its job
	c.scan(r1, r2)
	c.requireHolds(protocol.QueueWaitingForOutside, r1, r2)
	if n := said("holds for outside material"); n != 1 {
		t.Errorf("the pair's outside-material line was said %d times over two passes on one wait, want once", n)
	}

	// The move lifts it; the pull bringing tops & bottoms is coming.
	_, err = c.db.Exec(`UPDATE bins SET node_id = $1, claimed_by = NULL WHERE id = $2`, c.out.ID, outside.ID)
	testutil.MustNoErr(t, err, "the move lifts the cart")
	_, err = c.db.Exec(`UPDATE orders SET status = 'in_transit' WHERE id = $1`, move.ID)
	testutil.MustNoErr(t, err, "the move travels")
	pull := c.liveOrder("pull", protocol.OrderTypeRetrieve, protocol.StatusDispatched, c.deck.Name, nil)
	c.scan(r1, r2)
	c.requireHolds(protocol.QueueWaitingForOutside, r1, r2)

	// It lands.
	landed := testdb.CreateBinAtNode(t, c.db, "", c.deck.ID, "VP4-LANDED")
	_, err = c.db.Exec(`UPDATE orders SET status = 'confirmed' WHERE id IN ($1, $2)`, move.ID, pull.ID)
	testutil.MustNoErr(t, err, "both land")
	c.scan(r1, r2)
	c.requireTook(r1, r2, c.deck)
	if b := c.reread(landed); b.ClaimedBy == nil {
		t.Error("the landed carrier is not the index leg's")
	}
}

// TestVacantPickup_SendBackTakesThePairsHoldOutLoud: the pair's index leg has
// promised itself the on-deck's cart (a pending hold, before its hand). SEND
// BACK's move for that cart is a station's act, so a person's: its issue takes
// the pair's hold and holds the cart itself, and the pair, finding the cart
// held on its next pass, waits for outside material.
func TestVacantPickup_SendBackTakesThePairsHoldOutLoud(t *testing.T) {
	t.Parallel()
	c := newVPCell(t, "VP9", protocol.ClaimRoleProduce)
	cart := testdb.CreateBinAtNode(t, c.db, "", c.deck.ID, "VP9-ON-DECK")
	r1, r2 := c.submitPair("VP9", false, "VP9-r2", "VP9-r1")
	testdb.ReserveBin(t, c.db, prReloadUUID(t, c.db, r2).ID, cart.ID)

	c.d.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: "vp9-send-back",
		OrderType: protocol.OrderTypeMove, Quantity: 1, SourceNode: c.deck.Name, DeliveryNode: c.out.Name,
		BinID: cart.ID})
	move := prReloadUUID(t, c.db, "vp9-send-back")
	var holder int64
	testutil.MustNoErr(t, c.db.QueryRow(`SELECT order_id FROM reservations WHERE bin_id = $1 AND state = 'pending'`,
		cart.ID).Scan(&holder), "the cart's hold")
	if holder != move.ID {
		t.Fatalf("the cart is held by order %d, want SEND BACK's move %d: a station's move takes a pending hold", holder, move.ID)
	}
	c.scan(r1, r2)
	c.requireHolds(protocol.QueueWaitingForOutside, r1, r2)
}

// TestVacantPickup_ACarrierBeingTakenOffHoldsForOutside: the carrier on the
// on-deck is named by a live move taking it away (a wrong carrier's clear,
// SEND BACK's move) that has been sent and claims it, so the find no longer
// returns it; the pair holds on waiting_for_outside, never waiting_for_material,
// for both roles, flipped and unflipped. So does a carrier the produce filter
// refuses (it holds the part) once its clear is live, before the clear is sent.
// With no move taking it Core asks for its take-home, which
// TestFedPosition_AWrongBinGoesHomeAndThePairGoes (engine) covers.
// MUTATION: drop missPickup's miss-with-bins arm: every row reads waiting_for_material.
func TestVacantPickup_ACarrierBeingTakenOffHoldsForOutside(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
		for _, flipped := range []bool{false, true} {
			t.Run(string(role)+map[bool]string{false: "/unflipped", true: "/flipped"}[flipped], func(t *testing.T) {
				t.Parallel()
				c := newVPCell(t, "VP7", role)
				cart := testdb.CreateBinAtNode(t, c.db, "", c.deck.ID, "VP7-ON-DECK")
				move := &orders.Order{EdgeUUID: "vp7-move", StationUID: "line-1", OrderType: protocol.OrderTypeMove,
					Status: protocol.StatusPending, Quantity: 1, SourceNode: c.deck.Name, DeliveryNode: c.out.Name,
					NamedBinID: &cart.ID}
				testutil.MustNoErr(t, c.db.CreateOrder(move), "the named move")
				testdb.SeedDispatched(t, c.db, move.ID, "sg-vp7-move") // sent: the fleet has its job
				_, err := c.db.Exec(`UPDATE bins SET claimed_by = $1 WHERE id = $2`, move.ID, cart.ID)
				testutil.MustNoErr(t, err, "the move claims its cart")
				r1, r2 := c.submitPair("VP7", flipped, "VP7-r2", "VP7-r1")
				c.scan(r1, r2)
				c.requireHolds(protocol.QueueWaitingForOutside, r1, r2)
			})
		}
	}
	t.Run("produce/a carrier the filter refuses", func(t *testing.T) {
		t.Parallel()
		c := newVPCell(t, "VP8", protocol.ClaimRoleProduce)
		full := prResident(t, c.db, c.deck, c.binType, c.part, "VP8-FULL-ON-DECK")
		clearMove := &orders.Order{EdgeUUID: "vp8-clear", StationUID: "line-1", OrderType: protocol.OrderTypeMove,
			Status: protocol.StatusQueued, Quantity: 1, SourceNode: c.deck.Name, DeliveryNode: c.out.Name,
			NamedBinID: &full.ID}
		testutil.MustNoErr(t, c.db.CreateOrder(clearMove), "its clear")
		r1, r2 := c.submitPair("VP8", false, "VP8-r2", "VP8-r1")
		c.scan(r1, r2)
		c.requireHolds(protocol.QueueWaitingForOutside, r1, r2)
	})
}

// TestVacantPickup_ABinWithNowhereToGoIsLoggedOnceAWait: the on-deck holds a
// bin the pair cannot use and Core has no home for. Every pass asks for it
// again, and the reason it stays is logged once.
// MUTATION: hand keepSpare log.Printf from askFedPosition: a line a pass.
func TestVacantPickup_ABinWithNowhereToGoIsLoggedOnceAWait(t *testing.T) {
	t.Parallel()
	c := newVPCell(t, "VP10", protocol.ClaimRoleConsume)
	testutil.MustNoErr(t, c.db.CreatePayload(&payloads.Payload{Code: "VP10-NO-LINE", UOPCapacity: 10}), "a part no line runs")
	prResident(t, c.db, c.deck, c.binType, "VP10-NO-LINE", "VP10-STRAY")
	var lines []string
	c.d.DebugLog = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	r1, r2 := c.submitPair("VP10", false, "VP10-r2", "VP10-r1")
	for range 4 {
		c.scan(r1, r2)
	}
	c.requireHolds(protocol.QueueWaitingForOutside, r1, r2)
	said := 0
	for _, l := range lines {
		if strings.Contains(l, "no home with room") {
			said++
		}
	}
	if said != 1 {
		t.Errorf("why the bin stays was logged %d times over 4 passes, want once", said)
	}
}

// TestVacantPickup_TheRefillFromTheSameSourceKeepsItsCarrier: the claim's inbound
// source is a group of two carriers of the role (empties for produce, fulls for
// consume), the on-deck is vacant with nothing coming, and the pair's refill of
// the on-deck draws from that group too (flipped, the index leg's own later
// pickup; unflipped, the other leg's). The fallback leaves that carrier to the
// refill and takes the other, and the pair goes.
//
// MUTATION: answer reserveComplexPlan's misses in step order: flipped holds.
// MUTATION: ask the fallback's finder as the leg itself: consume, flipped holds.
func TestVacantPickup_TheRefillFromTheSameSourceKeepsItsCarrier(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
		for _, flipped := range []bool{false, true} {
			t.Run(string(role)+"/"+map[bool]string{false: "unflipped", true: "flipped"}[flipped], func(t *testing.T) {
				t.Parallel()
				refillKeepsItsCarrier(t, role, flipped)
			})
		}
	}
}

func refillKeepsItsCarrier(t *testing.T, role protocol.ClaimRole, flipped bool) {
	t.Helper()
	c := newVPCell(t, "VP9", role)
	names, _ := c.sourceGroup("VP9", 2)
	first, slots := names[0], map[string]bool{names[0]: true, names[1]: true}

	// The refill arrives resolved, as the plant's did (run 2's order 390:
	// the group's slot its finder ranks first), before the fallback runs.
	refill := prPick(first)
	refill.Empty = role == protocol.ClaimRoleProduce
	r1Steps := []protocol.ComplexOrderStep{prWait(c.press.Name), prPick(c.press.Name), prDrop(c.out.Name)}
	r2Steps := []protocol.ComplexOrderStep{prWait(c.deck.Name), c.pickDeck(), prDrop(c.press.Name)}
	if flipped {
		r2Steps = append(r2Steps, refill, prDrop(c.deck.Name))
	} else {
		r1Steps = append(r1Steps, refill, prDrop(c.deck.Name))
	}
	c.submitLeg("VP9-r1", "VP9-r2", c.origin, r1Steps...)
	c.submitLeg("VP9-r2", "VP9-r1", c.origin, r2Steps...)
	for range 3 {
		c.scan("VP9-r1", "VP9-r2")
	}

	l1, l2 := prReloadUUID(t, c.db, "VP9-r1"), prReloadUUID(t, c.db, "VP9-r2")
	if l1.VendorOrderID == "" || l2.VendorOrderID == "" {
		t.Fatalf("the pair did not go: r1 %s %q %q, r2 %s %q %q", l1.Status, l1.QueueCode, l1.QueueReason,
			l2.Status, l2.QueueCode, l2.QueueReason)
	}
	var s1, s2 []protocol.ComplexOrderStep
	testutil.MustNoErr(t, json.Unmarshal([]byte(l1.StepsJSON), &s1), "r1 steps")
	testutil.MustNoErr(t, json.Unmarshal([]byte(l2.StepsJSON), &s2), "r2 steps")
	refills := s1
	if flipped {
		refills = s2
	}
	index, refilled := s2[1].Node, refills[3].Node
	if !slots[index] || !slots[refilled] || index == refilled {
		t.Errorf("the index leg took the carrier at %s and the refill the one at %s; want one each from %v",
			index, refilled, slots)
	}
}

// sourceGroup makes the claim's inbound source a group of n slots, each holding
// the carrier the role's index carries, and gives the cell Core's own resolver:
// a full named by its group is chosen by the group scan. It returns the slots,
// the one the finder ranks first in front, and the cell's fleet.
func (c *vpCell) sourceGroup(prefix string, n int) (slots []string, fleet *testdb.MockTrackingBackend) {
	c.t.Helper()
	c.d, fleet = newTestDispatcherWithResolver(c.t, c.db)
	grpID, err := c.db.CreateNodeGroup(prefix + "-SOURCE")
	testutil.MustNoErr(c.t, err, "the inbound group")
	testdb.MarkGroup(c.t, c.db, grpID)
	c.in, err = c.db.GetNode(grpID)
	testutil.MustNoErr(c.t, err, "read the group")
	for i := 1; i <= n; i++ {
		s := &nodes.Node{Name: fmt.Sprintf("%s-SOURCE-%d", prefix, i), Enabled: true, ParentID: &grpID}
		testutil.MustNoErr(c.t, c.db.CreateNode(s), "slot")
		// A carrier of the claim's type in stock, as the refill's group
		// resolution asks for (it reads the carrier type the leg carries).
		b := &bins.Bin{BinTypeID: c.binType, Label: fmt.Sprintf("%s-%d", prefix, i), NodeID: &s.ID, Status: "available"}
		testutil.MustNoErr(c.t, c.db.CreateBin(b), "a carrier in the group")
		if c.role == protocol.ClaimRoleConsume {
			testutil.MustNoErr(c.t, c.db.SetBinManifest(b.ID, `{"items":[]}`, c.part, 100), "a full of the part")
			testutil.MustNoErr(c.t, c.db.ConfirmBinManifest(b.ID, ""), "confirm the full")
		}
		slots = append(slots, s.Name)
	}
	c.claim(c.t, nil)
	return slots, fleet
}

// TestVacantPickup_ARefusedPairStartsFromTheBackAgain: the fleet refuses a pair
// whose index leg was to fetch the back's carrier from one slot of the source,
// and that slot is empty when the pair is asked for again. The pair goes with
// the carrier in the other slot: the slot was that pass's choice, not the plan.
// The refused pair is stored with the lift at the back. An Edge that names where
// to fetch (ElseFrom) and one that does not are alike.
func TestVacantPickup_ARefusedPairStartsFromTheBackAgain(t *testing.T) {
	t.Parallel()
	for _, named := range []bool{false, true} {
		t.Run(map[bool]string{false: "an older Edge", true: "ElseFrom"}[named], func(t *testing.T) {
			t.Parallel()
			c := newVPCell(t, "VP11", protocol.ClaimRoleConsume)
			slots, fleet := c.sourceGroup("VP11", 2)
			if named {
				c.elseFrom = c.in.Name
			}
			fleet.SetFail(true)
			r1, r2 := c.submitPair("VP11", false, "VP11-r2", "VP11-r1")
			prScanPass(t, c.d, c.db, r1, r2)
			if o := prReloadUUID(t, c.db, r2); o.VendorOrderID != "" || storedPlan(t, o)[1].Node != c.deck.Name {
				t.Errorf("refused, the index leg is %s with its lift at %s, want it waiting with the lift at %s",
					o.Status, storedPlan(t, o)[1].Node, c.deck.Name)
			}
			gone, err := c.db.GetNodeByDotName(slots[0])
			testutil.MustNoErr(t, err, "the slot chosen first")
			standing, err := c.db.ListBinsByNode(gone.ID)
			testutil.MustNoErr(t, err, "its carrier")
			for _, u := range []string{r1, r2} {
				_ = c.db.ReleaseReservation(prReloadUUID(t, c.db, u).ID, standing[0].ID)
			}
			taker := c.liveOrder("taker", protocol.OrderTypeRetrieve, protocol.StatusInTransit, c.out.Name, nil)
			testdb.ClaimBinForTest(t, c.db, standing[0].ID, taker.ID)
			fleet.SetFail(false)
			c.scan(r1, r2)
			other, err := c.db.GetNodeByDotName(slots[1])
			testutil.MustNoErr(t, err, "the other slot")
			c.requireTook(r1, r2, other)
		})
	}
}

// TestElseFrom_ABareBackIsFetchedWhateverTheEpisode: an index leg that names
// where to fetch its back's carrier is fetched for from there, for a
// changeover's leg and for a leg whose episode Core does not hold, though the
// claim active at the line draws from elsewhere (a changeover's entering style is
// not active yet). Without the name, each of these waits
// (TestVacantPickup_PickupsTheFallbackLeavesAlone).
func TestElseFrom_ABareBackIsFetchedWhateverTheEpisode(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
		for _, leg := range []struct {
			name   string
			origin func(c vpCell) string
		}{
			{"a changeover's index leg", func(c vpCell) string {
				return testdb.OpenEpisode(t, c.db, protocol.EpisodeKindChangeover, "changeover|VP12-"+string(role))
			}},
			{"a leg with no origin", func(vpCell) string { return "" }},
			{"a leg whose episode Core does not hold", func(vpCell) string { return "00000000-0000-4000-8000-000000000005" }},
		} {
			t.Run(string(role)+"/"+leg.name, func(t *testing.T) {
				t.Parallel()
				c := newVPCell(t, "VP12", role)
				entering := prNode(t, c.db, "VP12-ENTERING")
				c.carrierAt(entering, "VP12-AT-ENTERING")
				c.elseFrom, c.origin = entering.Name, leg.origin(c)
				r1, r2 := c.submitPair("VP12", false, "VP12-r2", "VP12-r1")
				c.scan(r1, r2)
				c.requireTook(r1, r2, entering)
			})
		}
	}
}

// TestVacantPickup_PickupsTheFallbackLeavesAlone: each of these holds at the
// vacant position (waiting_for_material), never fetched from the inbound source:
// a changeover's index leg and a leg whose episode Core cannot say (no origin, or
// one Core does not hold), both roles; a pickup that names its bin; and a
// sequential cell's partner position. A changeover's leg is told by its episode's
// kind (demand_origins.kind), read in FedInboundSource's statement, not its class
// (a steady REQUEST swap is attached too); a failed episode read is born with no
// origin, so no origin is the unsure case.
func TestVacantPickup_PickupsTheFallbackLeavesAlone(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
		for _, leg := range []struct {
			name   string
			origin func(c vpCell) string
		}{
			{"a changeover's index leg", func(c vpCell) string {
				return testdb.OpenEpisode(t, c.db, protocol.EpisodeKindChangeover, "changeover|VP5-"+string(role))
			}},
			{"a leg with no origin", func(vpCell) string { return "" }},
			{"a leg whose episode Core does not hold", func(vpCell) string { return "00000000-0000-4000-8000-000000000005" }},
		} {
			t.Run(string(role)+"/"+leg.name, func(t *testing.T) {
				t.Parallel()
				c := newVPCell(t, "VP5", role)
				c.submitLeg("co-r2", "", leg.origin(c), prWait(c.deck.Name), c.pickDeck(), prDrop(c.press.Name))
				c.scan("co-r2")
				c.requireHolds(protocol.QueueWaitingForMaterial, "co-r2")
				if b := c.reread(c.inCarrier); b.ClaimedBy != nil {
					t.Errorf("the inbound source's carrier is claimed by %d: the fallback fetched for %s", *b.ClaimedBy, leg.name)
				}
			})
		}
	}
	t.Run("a pickup that names its bin", func(t *testing.T) {
		t.Parallel()
		c := newVPCell(t, "VP6", protocol.ClaimRoleProduce)
		// The cart the pickup names stands on the on-deck when the order is
		// made (intake sends a named pickup to wherever its bin stands), and
		// leaves before the reserve: the pickup holds for the cart it names.
		named := testdb.CreateBinAtNode(t, c.db, "", c.deck.ID, "VP6-NAMED")
		pick := c.pickDeck()
		pick.BinID = named.ID
		prSubmitLeg(c.d, "named-r2", "", c.part, c.press.Name, prWait(c.deck.Name), pick, prDrop(c.press.Name))
		_, err := c.db.Exec(`UPDATE bins SET node_id = $1 WHERE id = $2`, c.out.ID, named.ID)
		testutil.MustNoErr(t, err, "the named cart leaves the on-deck")
		c.scan("named-r2")
		c.requireHolds(protocol.QueueWaitingForMaterial, "named-r2")
		if b := c.reread(c.inCarrier); b.ClaimedBy != nil {
			t.Errorf("the inbound source's carrier is claimed by %d: a named pickup fetched another", *b.ClaimedBy)
		}
	})
	t.Run("a sequential partner", func(t *testing.T) {
		t.Parallel()
		c := newVPCell(t, "VP7", protocol.ClaimRoleProduce)
		// The on-deck is a core node of the same style: a sequential pair.
		c.claim(t, []plantclaims.ClaimRow{{ProcessID: "VP-PROC", StyleID: "VP-STYLE", CoreNodeName: c.deck.Name,
			Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeSequential, PayloadCode: c.part,
			InboundSource: c.in.Name, OutboundDestination: c.out.Name, PairedCoreNode: c.press.Name, Seq: 1}})
		prSubmitLeg(c.d, "seq-leg", "", c.part, c.press.Name, prWait(c.deck.Name), c.pickDeck(), prDrop(c.press.Name))
		c.scan("seq-leg")
		c.requireHolds(protocol.QueueWaitingForMaterial, "seq-leg")
	})
}

// TestVacantPickup_AChangeoversLegWaitsForACarrierComing: the fetch is a steady
// leg's alone, the wait is everyone's. A changeover's index leg at a vacant
// on-deck with a carrier coming there holds on waiting_for_outside, as the
// steady pair does (TestVacantPickup_ACarrierComingIsWaitedFor), for both
// roles.
func TestVacantPickup_AChangeoversLegWaitsForACarrierComing(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleProduce, protocol.ClaimRoleConsume} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			c := newVPCell(t, "VP10", role)
			c.liveOrder("prime", protocol.OrderTypeRetrieve, protocol.StatusQueued, c.deck.Name, nil)
			origin := testdb.OpenEpisode(t, c.db, protocol.EpisodeKindChangeover, "changeover|VP10-"+string(role))
			c.submitLeg("co-r2", "", origin, prWait(c.deck.Name), c.pickDeck(), prDrop(c.press.Name))
			c.scan("co-r2")
			c.requireHolds(protocol.QueueWaitingForOutside, "co-r2")
		})
	}
}

// TestVacantPickup_TheOnDeckPickupBindsWhatItNames: the index leg's on-deck
// pickup, steady or a changeover's, binds the carrier standing there by what
// the step says it lifts: an Empty pickup on a produce press binds the empty,
// a pickup naming no part on a consume press binds a full of the order's part.
// A produce pickup that names the part (the stamp a changeover's index leg
// carried until the Edge said Empty) binds no empty: an empty is no stock of a
// part. So the Edge that writes Empty goes out with, or before, the Core that
// judges stock.
func TestVacantPickup_TheOnDeckPickupBindsWhatItNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		role  protocol.ClaimRole
		named bool
		binds bool
	}{
		{"produce, Empty", protocol.ClaimRoleProduce, false, true},
		{"consume, naming no part", protocol.ClaimRoleConsume, false, true},
		{"produce, naming the part", protocol.ClaimRoleProduce, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newVPCell(t, "VP9", tc.role)
			standing := c.carrierAt(c.deck, "VP9-STANDING")
			pick := c.pickDeck()
			if tc.named {
				pick = prPick(c.deck.Name)
				pick.PayloadCode = c.part
			}
			c.submitLeg("co-r2", "", c.origin, prWait(c.deck.Name), pick, prDrop(c.press.Name))
			c.scan("co-r2")
			o := prReloadUUID(t, c.db, "co-r2")
			b, err := c.db.GetBin(standing.ID)
			testutil.MustNoErr(t, err, "the standing carrier")
			took := o.VendorOrderID != "" && b.ClaimedBy != nil && *b.ClaimedBy == o.ID
			if took != tc.binds {
				t.Errorf("%s vendor %q code %q, standing carrier claimed by %v: took=%v, want %v", o.Status,
					o.VendorOrderID, o.QueueCode, b.ClaimedBy, took, tc.binds)
			}
		})
	}
}
