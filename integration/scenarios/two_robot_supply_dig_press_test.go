// A two-robot swap whose supply leg digs its own source lane open when the
// operator presses the pair's RELEASE, and reaches its station wait after the
// take-away has confirmed. A store bound for a gated lane's mouth is inside the
// lane when the supply claims the cart behind it, so the supply waits at the
// lane's spot; the store lands in front of that cart, and the supply summons
// its own dig while its robot stands there. The evac reaches the line, and the
// operator presses RELEASE on the pair (swap_ready), as the board offers it and
// the sim operator presses it. Core's real engine on the fleet simulator and
// the Edge's real engine talk over the Bus.
//
//go:build docker

package scenarios

import (
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"

	corebins "shingocore/store/bins"
	corenodes "shingocore/store/nodes"

	"shingoedge/domain"
	edgeengine "shingoedge/engine"
	edgeorders "shingoedge/orders"
)

// TestScenario_TwoRobotSupplyDiggingAtThePress_GoesOnThatPress: the one
// RELEASE the operator pressed for the pair carries the supply to its station
// wait, as ComputeSwapReady promises ("one click means go for the pair"), and
// it goes when it gets there, though its partner has confirmed by then.
//
// Scar: in a rig run a supply stood at its station wait under
// swap-partner-finished with nothing to release it: the pair press had found
// it at its lane wait, Core's, and passed it over without an intent.
func TestScenario_TwoRobotSupplyDiggingAtThePress_GoesOnThatPress(t *testing.T) {
	t.Parallel()
	c, supply, evac, back := pressWhileTheSupplyDigs(t)

	// ── 6. The evac takes the line's bin away and is confirmed. ──
	c.drive(c.coreOf(evac), "RUNNING", "FINISHED")
	c.driveUntil("the evac delivered and confirmed", func() bool {
		if c.edgeRow(evac.ID).Status == protocol.StatusDelivered {
			mustNil(t, c.edge.Engine.OrderManager().ConfirmDelivery(evac.ID, 1), "confirm the evac")
		}
		return c.coreOf(evac).Status == protocol.StatusConfirmed
	})

	// ── 7 and 8. The dig runs, Core lets the supply into the lane, and it sets
	// its cart on the spot, its station wait: the partner has confirmed. ──
	stationWait := supplyToItsStationWait(c, supply, back)
	at := c.coreOf(supply)
	t.Logf("the supply at its station wait: Core %s, wait index %d, cause %q, reason %q; Edge release intent %q",
		at.Status, at.WaitIndex, at.QueueCause, at.QueueReason, c.edgeRow(supply.ID).ReleaseIntent)
	if at.WaitIndex == stationWait && at.QueueCause != "swap-partner-finished" {
		c.notReached("the supply's station wait reads " + at.QueueCause + ", not swap-partner-finished")
	}

	// ── 9. The press already given goes: Core passes the station wait. ──
	went := at.WaitIndex > stationWait
	for i := 0; i < ksrPasses && !went; i++ {
		c.tick()
		went = c.coreOf(supply).WaitIndex > stationWait
	}
	if !went {
		co, e := c.coreOf(supply), c.edgeRow(supply.ID)
		c.dump("the supply stands")
		t.Fatalf("supply %d stands %s at its station wait (wait index %d) under %q after %d passes: the pair RELEASE "+
			"pressed while it stood at its lane wait (Core's) left it no release (Edge release intent %q, held %q). "+
			"The pair act must hold a leg at a wait Core releases with an intent for its next station wait "+
			"(shingo-edge/release/act_plan.go PlanAct, the CoreHeld arm), as it holds a leg not yet moving",
			co.ID, co.Status, co.WaitIndex, co.QueueCause, ksrPasses, e.ReleaseIntent, e.ReleaseHeld)
	}
}

// pressWhileTheSupplyDigs builds the cell the s899 pins share and drives it to
// the operator's pair RELEASE: the supply stands at A's lane wait digging its
// own lane open, the evac at its station wait. It returns the cell, the legs
// and the lane's back slot, where the supply's cart stands.
func pressWhileTheSupplyDigs(t *testing.T) (c *ksrCell, supply, evac domain.Order, back *corenodes.Node) {
	t.Helper()
	c = newKsrCell(t, ksrOpts{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeTwoRobot, plain: true,
		bareSpot: true, dryA: true, mirror: true})
	coreDB := c.core.eng.DB()

	// ── A's market gets one gated lane, two deep: the mouth empty, A's one
	// cart behind it. The market's eight flat slots stand empty, a place for
	// the dig to park what it moves. ──
	laneType, err := coreDB.GetNodeTypeByCode("LANE")
	mustNil(t, err, "LANE type")
	mustNil(t, coreDB.SetNodeProperty(c.mktA.ID, "group_wait_points", ksrMktA+"-WAIT"), "A's waiting spot")
	lane := &corenodes.Node{Name: ksrMktA + "-L1", NodeTypeID: &laneType.ID, ParentID: &c.mktA.ID, IsSynthetic: true,
		Enabled: true}
	mustNil(t, coreDB.CreateNode(lane), "A's lane")
	var slot [3]*corenodes.Node
	for d := 1; d <= 2; d++ {
		depth := d
		slot[d] = &corenodes.Node{Name: fmt.Sprintf("%s-S%d", lane.Name, d), ParentID: &lane.ID, Depth: &depth,
			Enabled: true}
		mustNil(t, coreDB.CreateNode(slot[d]), "lane slot "+slot[d].Name)
	}
	mouth, back := slot[1], slot[2]
	cart := &corebins.Bin{BinTypeID: c.typeA.ID, Label: "S899-A-CART", NodeID: &back.ID, Status: "available"}
	mustNil(t, coreDB.CreateBin(cart), "A's cart")
	mustNil(t, coreDB.SetBinManifest(cart.ID, `{"items":[]}`, ksrPartA, 40), "A's cart manifest")
	mustNil(t, coreDB.ConfirmBinManifest(cart.ID, ""), "A's cart confirm")
	// The store's bin: another part on another carrier, standing outside.
	park := &corenodes.Node{Name: "S899-PARK", Enabled: true}
	mustNil(t, coreDB.CreateNode(park), "the store's source")
	x := &corebins.Bin{BinTypeID: c.typeB.ID, Label: "S899-X", NodeID: &park.ID, Status: "available"}
	mustNil(t, coreDB.CreateBin(x), "the store's bin")
	mustNil(t, coreDB.SetBinManifest(x.ID, `{"items":[]}`, ksrPartC, 40), "the store's manifest")
	mustNil(t, coreDB.ConfirmBinManifest(x.ID, ""), "the store's confirm")
	c.bus.PushBins()
	c.settle()

	// ── 1. A store bound for the mouth, let into the lane at its create. ──
	st, err := c.edge.Engine.OrderManager().CreateMoveOrderForBinServing("", nil, park.Name, mouth.Name, ksrPartC, edgeorders.SeenBin{ID: x.ID},
		edgeorders.NoDemand())
	mustNil(t, err, "the store into A's lane")
	c.eventually("the store with the fleet", func() bool {
		co, err := coreDB.GetOrderByUUID(st.UUID)
		return err == nil && co.VendorOrderID != ""
	})
	store, err := coreDB.GetOrderByUUID(st.UUID)
	mustNil(t, err, "the store at Core")
	c.drive(store, "RUNNING")
	t.Logf("the store %d (%s->%s) is %s, wait index %d, vendor %s", store.ID, store.SourceNode, store.DeliveryNode,
		store.Status, store.WaitIndex, c.vendorState(store.VendorOrderID))

	// ── 2. The operator's REQUEST: the supply claims the cart behind the
	// mouth (reachable: nothing stands on the mouth yet), and is sent to the
	// waiting spot, since the store's robot is in the lane. ──
	before := c.lastID()
	c.operatorRequest()
	c.tick()
	supply, evac = c.pairLegs("the swap", before)
	c.driveUntil("the swap's legs with the fleet", func() bool {
		return c.coreOf(supply).VendorOrderID != "" && c.coreOf(evac).VendorOrderID != ""
	})
	t.Logf("supply %d (Core %d) %s->%s; evac %d (Core %d) %s->%s", supply.ID, c.coreOf(supply).ID,
		supply.SourceNode, supply.DeliveryNode, evac.ID, c.coreOf(evac).ID, evac.SourceNode, evac.DeliveryNode)
	if b := coreCart(c.coreOf(supply)); b == nil || *b != cart.ID {
		c.dump("the supply's cart")
		c.notReached("the supply did not claim A's cart behind the mouth")
	}

	// ── 3. The store lands on the mouth, in front of the supply's cart. ──
	c.drive(c.coreOf(supply), "RUNNING")
	c.drive(c.mustOrder(store.ID), "FINISHED")
	c.eventually("the store ended", func() bool {
		return protocol.IsTerminal(c.mustOrder(store.ID).Status)
	})

	// ── 4. The supply's robot reaches the spot: staged at a lane wait, Core's,
	// digging its own lane open. ──
	c.drive(c.coreOf(supply), "WAITING")
	c.eventually("the supply staged at its lane wait, digging", func() bool {
		e := c.edgeRow(supply.ID)
		kids, err := coreDB.ListChildOrders(c.coreOf(supply).ID)
		return err == nil && len(kids) > 0 && e.Status == protocol.StatusStaged && e.WaitKind == protocol.WaitKindLane
	})

	// ── 5. The evac reaches the line, and the operator presses the pair's
	// RELEASE. ──
	c.drive(c.coreOf(evac), "RUNNING", "WAITING")
	c.eventually("the evac staged at its station wait", func() bool {
		e := c.edgeRow(evac.ID)
		return e.Status == protocol.StatusStaged && e.WaitKind == protocol.WaitKindStation
	})
	if e := c.edgeRow(supply.ID); e.Status != protocol.StatusStaged || e.WaitKind != protocol.WaitKindLane {
		c.notReached("the supply is not at its lane wait at the press (" + string(e.Status) + ", " + e.WaitKind + ")")
	}
	mustNil(t, c.edge.Engine.ReleaseStagedOrders(c.nodeID, edgeengine.ReleaseDisposition{CalledBy: "s899-operator"}),
		"the operator's pair RELEASE")
	c.settle()
	t.Logf("after the press: supply release intent %q, held %q; evac release intent %q",
		c.edgeRow(supply.ID).ReleaseIntent, c.edgeRow(supply.ID).ReleaseHeld, c.edgeRow(evac.ID).ReleaseIntent)
	return c, supply, evac, back
}

// supplyToItsStationWait drives the supply on from its lane wait: its dig's
// leg lifts the blocker and dwells at the lane until Core gives it somewhere to
// go, the fleet carries it, Core lets the supply into the lane, and the supply
// lifts its cart and sets it on the spot, its station wait. A release the press
// left with it goes out while it drives there (the echo) or when it stands
// there. It returns the station wait's index on Core's order.
func supplyToItsStationWait(c *ksrCell, supply domain.Order, back *corenodes.Node) int {
	c.t.Helper()
	kids, err := c.core.eng.DB().ListChildOrders(c.coreOf(supply).ID)
	mustNil(c.t, err, "the supply's dig")
	if len(kids) != 1 || kids[0].VendorOrderID == "" {
		c.notReached(fmt.Sprintf("the supply's dig has %d leg(s), want one with the fleet", len(kids)))
	}
	dig := kids[0]
	c.t.Logf("the supply's dig leg %d (%s->%s) %s", dig.ID, dig.SourceNode, dig.DeliveryNode, dig.Status)
	c.drive(dig, "RUNNING")
	if !c.liftAt(dig, dig.SourceNode, true) {
		c.notReached("the dig's leg has no pickup at " + dig.SourceNode)
	}
	c.drive(c.mustOrder(dig.ID), "WAITING")
	laneWait := c.coreOf(supply).WaitIndex
	c.driveUntil("the dig done and the supply let into the lane", func() bool {
		c.fleetStep()
		return c.coreOf(supply).WaitIndex > laneWait
	})
	stationWait := c.coreOf(supply).WaitIndex
	c.drive(c.coreOf(supply), "RUNNING")
	for _, node := range []string{back.Name, ksrSpot} {
		if !c.liftAt(c.coreOf(supply), node, true) {
			c.notReached("the supply's tail has no block at " + node)
		}
	}
	if c.coreOf(supply).WaitIndex == stationWait {
		c.drive(c.coreOf(supply), "WAITING")
		c.eventually("the supply staged at its station wait, or released for it", func() bool {
			e := c.edgeRow(supply.ID)
			return c.coreOf(supply).WaitIndex > stationWait ||
				(e.Status == protocol.StatusStaged && e.WaitKind == protocol.WaitKindStation)
		})
	}
	return stationWait
}

// TestScenario_TwoRobotSupplyDiggingAtThePress_TakeAwayCancelledReleasesNothing:
// the pair's press leaves the supply at Core's lane wait holding an intent,
// then a person cancels the take-away while the supply still stands there. The
// held intent must release nothing: Core's death rule ends the supply with its
// partner (dispatch.HandleSwapPeerTerminal), and the Edge sends no release for
// it. A supply that outlived the cancel is driven on to its station wait, where
// nothing may let it past: its line still holds the bin nobody took away.
func TestScenario_TwoRobotSupplyDiggingAtThePress_TakeAwayCancelledReleasesNothing(t *testing.T) {
	t.Parallel()
	c, supply, evac, back := pressWhileTheSupplyDigs(t)
	if in := c.edgeRow(supply.ID).ReleaseIntent; in == "" || strings.Contains(in, `"sent_at"`) {
		c.notReached(fmt.Sprintf("the press left the supply no held intent (%q)", in))
	}

	// ── 6. A person cancels the take-away while the supply digs. ──
	mustNil(t, c.edge.Engine.OrderManager().CancelOrderByPerson(evac.ID, "SYN-OPERATOR"), "a person cancels the take-away")
	c.driveUntil("the take-away ended at Core", func() bool { return protocol.IsTerminal(c.coreOf(evac).Status) })
	for i := 0; i < ksrPasses && !protocol.IsTerminal(c.coreOf(supply).Status); i++ {
		c.tick()
	}

	// ── 7. Whatever the supply would do next, if it lived. ──
	stationWait := -1
	if !protocol.IsTerminal(c.coreOf(supply).Status) {
		t.Logf("the supply outlived its take-away's cancel (%s): driving it to its station wait", c.coreOf(supply).Status)
		stationWait = supplyToItsStationWait(c, supply, back)
		for i := 0; i < ksrPasses && c.coreOf(supply).WaitIndex == stationWait; i++ {
			c.tick()
		}
	}
	co, e := c.coreOf(supply), c.edgeRow(supply.ID)
	t.Logf("the supply after the cancel: Core %s, wait index %d; Edge %s, release intent %q", co.Status, co.WaitIndex,
		e.Status, e.ReleaseIntent)
	if co.Status != protocol.StatusCancelled || strings.Contains(e.ReleaseIntent, `"sent_at"`) ||
		(stationWait >= 0 && co.WaitIndex > stationWait) {
		c.dump("the supply after its take-away's cancel")
		t.Fatalf("supply %d after a person cancelled its take-away at its lane wait: Core %s at wait index %d "+
			"(station wait %d), Edge release intent %q. The press's held intent must release nothing for a supply "+
			"whose take-away was cancelled: Core's death rule (dispatch.HandleSwapPeerTerminal) should cancel it "+
			"with its partner, and the Edge should send it no release", co.ID, co.Status, co.WaitIndex, stationWait,
			e.ReleaseIntent)
	}
}
