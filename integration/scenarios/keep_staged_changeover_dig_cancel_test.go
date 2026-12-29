//go:build docker

package scenarios

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"shingo/protocol"
	corebins "shingocore/store/bins"
	coreorders "shingocore/store/orders"
)

// TestScenario_KeepStagedChangeover_WhileItsOwnFetchDigsTheStationReadsReshuffling:
// the changeover's fetch of B is its own dig, so the order the station made
// becomes the dig's parent, and Core's write of reshuffling tells its station
// in the same transaction (the order.update store.DB.queueTellTx queues, under
// the parent's Edge UUID). The Edge applies Core's word to its row
// (orders.Manager.ApplyCoreUpdate), and its orders page shows the row's status.
// The bins feed naming that order on its inbound row (NodeBinsInbound.OrderUUID)
// does not stand in for the tell. The dig's lane is logged, not asserted
// (ksrDigMomentOf): it should read held, the dig row kept for its order until
// the bin it uncovers leaves the lane (digLaneTake.inTx).
func TestScenario_KeepStagedChangeover_WhileItsOwnFetchDigsTheStationReadsReshuffling(t *testing.T) {
	t.Parallel()
	c := newKsrCell(t, ksrOpts{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeTwoRobot, buriedB: true, claimC: true})
	co := c.startChangeover()
	ksrDigMomentOf(c, co, false)
	parent := c.mustOrder(c.dig.parentID)
	row, err := c.edge.DB.GetOrderByUUID(parent.EdgeUUID)
	if err != nil || row == nil {
		c.dump("the dig's parent has no station row")
		t.Fatalf("the dig's parent (Core order %d, %s) has no row at the station (%v): it is not the station's order",
			parent.ID, parent.EdgeUUID, err)
	}
	if parent.Status != protocol.StatusReshuffling || row.Status != protocol.StatusReshuffling {
		c.dump("while the dig works")
		t.Errorf("while Core digs for it, the station's order %s reads %q at the station and %q at Core; want "+
			"reshuffling at both", parent.EdgeUUID, row.Status, parent.Status)
	}
}

// orderNamed is one Core → Edge message that names an order: its type (a data
// message by its subject) and the order_uuid it carries.
type orderNamed struct{ kind, uuid string }

// ordersNamed records, from now on, every message Core sends the cell's Edge
// that names an order at the top of its body (order_uuid), in the order sent.
func ordersNamed(c *ksrCell) func() []orderNamed {
	var mu sync.Mutex
	var seen []orderNamed
	c.bus.RewriteCoreToEdge(func(raw []byte) []byte {
		var env protocol.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			return raw
		}
		kind, body := env.Type, []byte(env.Payload)
		if env.Type == protocol.TypeData {
			var d protocol.Data
			if err := env.DecodePayload(&d); err != nil {
				return raw
			}
			kind, body = d.Subject, d.Body
		}
		var named struct {
			OrderUUID string `json:"order_uuid"`
		}
		if json.Unmarshal(body, &named) == nil && named.OrderUUID != "" {
			mu.Lock()
			seen = append(seen, orderNamed{kind: kind, uuid: named.OrderUUID})
			mu.Unlock()
		}
		return raw
	})
	return func() []orderNamed {
		mu.Lock()
		defer mu.Unlock()
		return append([]orderNamed(nil), seen...)
	}
}

// nameNoStranger fails the test for every message Core sent the station that
// names an order the station has no row for, and returns how many messages of
// each kind named one it has.
func nameNoStranger(c *ksrCell, named []orderNamed) map[string]int {
	c.t.Helper()
	known := map[string]int{}
	for _, n := range named {
		if row, err := c.edge.DB.GetOrderByUUID(n.uuid); err == nil && row != nil {
			known[n.kind]++
			continue
		}
		c.t.Errorf("Core sent the station %s for order %s, which the station has no row for", n.kind, n.uuid)
	}
	return known
}

// TestScenario_KeepStagedChangeover_WhileItsOwnFetchDigsCoreNamesNoLegToTheStation:
// a dig leg's UUID is one Core mints (dispatch legNeed) and the station has no
// row for it, so Core sends nothing under it. This changeover's fetch is a
// complex order whose dig only clears the lane (its one leg moves the blocker,
// and the fetch then lifts B itself under its own UUID), so the leg tells the
// station nothing at its lift or its set-down. A plain retrieve's dig leg,
// which brings the station's own bin, speaks as the station's order
// (TestScenario_KeepStagedChangeover_TheSpotsRefillDigsAndItsRetrieveLegSpeaksAsTheRefill).
//
// Scar: in one sim run every ack, waybill, status tell and staged notice Core
// sent under a leg's UUID was "not found" at the Edge, nine per leg.
func TestScenario_KeepStagedChangeover_WhileItsOwnFetchDigsCoreNamesNoLegToTheStation(t *testing.T) {
	t.Parallel()
	c := newKsrCell(t, ksrOpts{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeTwoRobot, buriedB: true, claimC: true})
	named := ordersNamed(c)
	co := c.startChangeover()
	ksrDigMomentOf(c, co, false)
	nameNoStranger(c, named())
	// The leg sets the blocker down (Core seals it a destination, the fleet
	// finishes it) and the dig's chapter closes.
	c.driveUntil("the dig's leg set the blocker down", func() bool {
		c.fleetStep()
		leg := c.mustOrder(c.dig.child.ID)
		return protocol.IsTerminal(leg.Status)
	})
	c.settle()
	t.Logf("named to the station, by kind, all its own orders: %v", nameNoStranger(c, named()))
}

// TestScenario_KeepStagedChangeover_TheSpotsRefillDigsAndItsRetrieveLegSpeaksAsTheRefill:
// on the produce press cell the keeper's refill of the spot is a plain
// retrieve, and with B buried Core digs for it: one leg moves the blocker to
// the lane's group, and the retrieve leg brings B's empty to the spot. That leg
// speaks as the station's order: its lift, its landing and its delivered reach
// the station under the refill's UUID, each once (the refill never goes to the
// fleet itself: Core confirms it when its last leg is). The blocker's leg tells
// the station nothing, and nothing names a leg's minted UUID. The spot is no
// seat, so the landing binds nothing here; at a seat the refill's own landing
// is the one whose hold survives (TestLanding_TheHoldLandsOnlyOnACartAnOrderOfOursDelivered).
func TestScenario_KeepStagedChangeover_TheSpotsRefillDigsAndItsRetrieveLegSpeaksAsTheRefill(t *testing.T) {
	t.Parallel()
	c := newKsrCell(t, ksrOpts{role: protocol.ClaimRoleProduce, mode: protocol.SwapModeTwoRobotPressIndex,
		buriedB: true, claimC: true})
	named := ordersNamed(c)
	co := c.startChangeover()
	ksrDigMoment(c, co)
	parent := c.mustOrder(c.dig.parentID)
	if row, err := c.edge.DB.GetOrderByUUID(parent.EdgeUUID); err != nil || row == nil || !ksrIsRetrieve(row.OrderType) {
		c.notReached("the dig's parent is not the station's refill")
	}
	// The blocker's leg sets it down, and the retrieve leg is sent.
	var retrieve *coreorders.Order
	c.driveUntil("the dig's retrieve leg with the fleet", func() bool {
		if leg := c.mustOrder(c.dig.child.ID); !protocol.IsTerminal(leg.Status) {
			c.fleetStep()
		}
		kids, err := c.core.eng.DB().ListChildOrders(parent.ID)
		mustNil(t, err, "the dig's legs")
		for _, k := range kids {
			if k.ID != c.dig.child.ID && k.DeliveryNode == parent.DeliveryNode && k.VendorOrderID != "" {
				retrieve = k
				return true
			}
		}
		return false
	})
	// The fleet reports the retrieve's lift at the lane, then its set-down on
	// the spot.
	c.drive(retrieve, "RUNNING")
	if !c.liftAt(retrieve, retrieve.SourceNode, true) {
		c.notReached("the retrieve leg has no pickup at " + retrieve.SourceNode)
	}
	c.drive(retrieve, "FINISHED")
	c.settle()
	if got := c.mustOrder(parent.ID); got.Status != protocol.StatusConfirmed {
		c.dump("after the retrieve leg")
		t.Fatalf("the refill is %s at Core after its dig, want confirmed", got.Status)
	}

	nameNoStranger(c, named())
	kinds := map[string]int{}
	for _, n := range named() {
		if n.uuid == parent.EdgeUUID {
			kinds[n.kind]++
		}
	}
	t.Logf("named to the station under the refill's UUID, by kind: %v", kinds)
	// The landing once too: the completion net, on the leg's delivered and
	// its confirm, re-applies nothing (it announced the landing three times).
	for _, k := range []string{protocol.SubjectBinPickedUp, protocol.SubjectBinLanded, protocol.TypeOrderDelivered} {
		if kinds[k] != 1 {
			t.Errorf("the refill was told %s %d times, want once: the retrieve leg's, as the refill", k, kinds[k])
		}
	}
}

// TestScenario_KeepStagedChangeover_CancelledWhileItsOwnFetchDigs: in the two
// staging modes the changeover's supply fetches B itself, and with B buried
// that leg is its own dig (Core re-parents the demand and runs the excavation
// as its children). Cancelled with the first dig leg holding the blocker at
// the lane, the carrying leg keeps going and stores the blocker in the group,
// the rest of the dig stands down, nothing is left on a robot's forks or
// claimed, the lane is free, and no ended order holds a reservation. Consume
// only: a produce leg's Empty pickup does not dig (it skips the finder).
func TestScenario_KeepStagedChangeover_CancelledWhileItsOwnFetchDigs(t *testing.T) {
	t.Parallel()
	for _, mode := range []protocol.SwapMode{protocol.SwapModeTwoRobot, protocol.SwapModeSingleRobot} {
		// One cell per mode, with a claim naming the blocker's part. With no
		// claim naming it, the sweeps decide nothing about a kept dig leg's bin:
		// Core's TestCancelReturn_AKeptDigLegsBinIsLeftToItsLeg holds that.
		t.Run(string(mode)+"/blocker-part-claimed", func(t *testing.T) {
			t.Parallel()
			c := newKsrCell(t, ksrOpts{role: protocol.ClaimRoleConsume, mode: mode, buriedB: true, claimC: true})
			co := c.startChangeover()
			ksrDigMomentOf(c, co, false)
			c.dump("at the cancel: the changeover's own fetch digging")
			mustNil(t, c.edge.Engine.CancelProcessChangeover(c.processID), "cancel")
			c.caseEStore()
			c.quiet()
			c.dump("after the cancel")

			db := c.core.eng.DB()
			bins, err := db.ListBins()
			mustNil(t, err, "bins")
			for _, b := range bins {
				at := c.nodeName(b.NodeID)
				if at == "_TRANSIT" || strings.HasPrefix(at, corebins.CarrierNodePrefix) {
					t.Errorf("bin %s is left at %s after the cancel: on a robot's forks", b.Label, at)
				}
				if b.ClaimedBy != nil {
					t.Errorf("bin %s at %s is still claimed by order %d", b.Label, at, *b.ClaimedBy)
				}
			}
			if c.core.eng.Dispatcher().LaneLock().IsLocked(c.laneB.ID) {
				t.Errorf("B's lane is still held after the dig stood down")
			}
			for _, o := range c.rows() {
				co, err := db.GetOrderByUUID(o.UUID)
				if err != nil || !protocol.IsTerminal(co.Status) {
					continue
				}
				res, err := db.ListReservationsByOrder(co.ID)
				mustNil(t, err, "reservations")
				for _, r := range res {
					t.Errorf("%s order %d still holds a %v reservation on bin %d / node %q",
						co.Status, co.ID, r.Kind, r.BinID, c.nodeName(&r.NodeID))
				}
			}
		})
	}
}
