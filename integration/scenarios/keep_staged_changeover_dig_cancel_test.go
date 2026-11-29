//go:build docker

package scenarios

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"shingo/protocol"
	corebins "shingocore/store/bins"
)

// A CHANGEOVER CANCELLED WHILE ITS OWN FETCH DIGS. In the two staging modes the
// changeover's supply fetches B itself, and with B buried in its lane that leg
// is its own dig (Core re-parents the demand and runs the excavation as its
// children). Cancelled with the first dig leg holding the blocker at the lane,
// the ruled behaviour (cancel-return, 2026-10-02/03) is: the carrying leg keeps
// going and stores the blocker in the group, the rest of the dig stands down,
// nothing is left on a robot's forks and nothing is stranded in the lane.
// Consume only: a produce leg's Empty pickup does not dig (it skips the finder).
//
// The lane reads unheld during this dig, unlike a plain refill's: the demand's
// own dig takes the soft hold on the bin it digs for one pass early, so its
// lane row need not outlive the dig (digLaneTake.inTx, handOffDugLane). That is
// the design, so the moment does not require the lane held.
// WHILE CORE DIGS, THE STATION'S OWN ORDER READS RESHUFFLING. The changeover's
// fetch of B is its own dig: the order the station made becomes the dig's
// parent, and Core's write of `reshuffling` tells its station so in the same
// transaction (the order.update store.queueTellTx queues, under the parent's
// Edge UUID). The Edge applies Core's word to its row (orders.ApplyCoreUpdate),
// and its orders page shows the row's status word (the badge in
// templates/partials/orders-body.html). The owner, 2026-11-28: "the edge should
// still show its reshuffling", when a dig leg's bins-feed inbound row came to
// be named by the station's order (protocol.NodeBinsInbound.OrderUUID): that
// changed a bins row, and no status message.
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

// WHILE CORE DIGS, IT TELLS THE STATION NOTHING BY A LEG'S UUID but the
// leg's material notices. A dig leg's UUID is one Core mints (dispatch
// legNeed), and the station has no row for it: every ack, waybill, status
// tell and staged notice Core sent under it was "not found" at the Edge (the
// M8 sim, 2026-11-28: nine per leg). The leg is station-unaware, so none goes.
// Its material notices (bin_picked_up, order.delivered) still go to its
// parent's station under its own UUID, where its landing is addressed, and the
// station does nothing with them (STOP, sixth answers item 4: naming them by
// the station's order would hand the station's own order the leg's pickup and
// delivered facts).
func TestScenario_KeepStagedChangeover_WhileItsOwnFetchDigsCoreNamesNoLegToTheStation(t *testing.T) {
	t.Parallel()
	c := newKsrCell(t, ksrOpts{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeTwoRobot, buriedB: true, claimC: true})
	named := ordersNamed(c)
	co := c.startChangeover()
	ksrDigMomentOf(c, co, false)
	material := map[string]bool{protocol.SubjectBinPickedUp: true, protocol.TypeOrderDelivered: true}
	var notices []string
	for _, n := range named() {
		if row, err := c.edge.DB.GetOrderByUUID(n.uuid); err == nil && row != nil {
			continue
		}
		if material[n.kind] {
			notices = append(notices, n.kind)
			continue
		}
		t.Errorf("Core sent the station %s for order %s, which the station has no row for", n.kind, n.uuid)
	}
	t.Logf("the leg's material notices, sent under its own UUID: %v", notices)
}

func TestScenario_KeepStagedChangeover_CancelledWhileItsOwnFetchDigs(t *testing.T) {
	t.Parallel()
	for _, mode := range []protocol.SwapMode{protocol.SwapModeTwoRobot, protocol.SwapModeSingleRobot} {
		// One cell per mode, with a claim naming the blocker's part. The cells with
		// no such claim (blocker-part-unclaimed) were removed 2026-11-24: their
		// recorded orders views equal these cells' in every run, a cascade that
		// cancels the carrying leg turns these cells red as it did those, and
		// Core's TestCancelReturn_AKeptDigLegsBinIsLeftToItsLeg holds what only
		// they covered: the sweeps decide nothing about a kept dig leg's bin when
		// no claim names its part (docs/testing/population-ledger.md, DUP).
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
