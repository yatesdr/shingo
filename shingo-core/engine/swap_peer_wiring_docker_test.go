//go:build docker

package engine

import (
	"fmt"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// The swap death rule's trigger. dispatch/swap_peer_test.go holds what
// HandleSwapPeerTerminal decides, by calling it; what makes it run in a plant
// is three subscribers in wiring.go (order failed, skipped, cancelled), each
// calling unwindSwapPeer, which no dispatch test sees. These
// emit the real event on the real bus of a started engine, with the dead leg's
// row already terminal the way the lifecycle leaves it, and read the partner
// back.
//
// MUTATION: delete the unwindSwapPeer call from any one of the three
// subscribers, and its case fails naming the event.

// swapLegsJSON renders the two_robot legs the peer handler classifies by: the
// supply sets a carrier on the line, the evac lifts the line's and takes it away.
func swapLegsJSON(line, src, out string) (supply, evac string) {
	supply = `[{"action":"pickup","node":"` + src + `"},{"action":"dropoff","node":"` + line + `"}]`
	evac = `[{"action":"wait","node":"` + line + `"},{"action":"pickup","node":"` + line + `"},` +
		`{"action":"dropoff","node":"` + out + `"}]`
	return supply, evac
}

// swapDeath is one way a leg of a pair in flight ends.
type swapDeath struct {
	name       string
	prefix     string
	dead       string // "supply" or "evac"
	deadStatus protocol.Status
	event      EventType
}

var swapDeaths = []swapDeath{
	{"supply failed", "SDW1", "supply", dispatch.StatusFailed, EventOrderFailed},
	{"supply skipped", "SDW2", "supply", dispatch.StatusSkipped, EventOrderSkipped},
	{"evac cancelled", "SDW3", "evac", dispatch.StatusCancelled, EventOrderCancelled},
}

// plant writes the pair with its one leg ended, and answers both legs and the event
// the ending has.
func (tc swapDeath) plant(t *testing.T, db *store.DB) (dead, live *orders.Order, died Event) {
	t.Helper()
	sd := testdb.SetupStandardData(t, db)
	out := &nodes.Node{Name: tc.prefix + "-OUT", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(out), "create out node")
	supplySteps, evacSteps := swapLegsJSON(sd.LineNode.Name, sd.StorageNode.Name, out.Name)

	mk := func(uuid, sib, delivery, steps string) *orders.Order {
		o := &orders.Order{
			EdgeUUID: uuid, StationUID: "line-1", OrderType: dispatch.OrderTypeComplex,
			Status: protocol.StatusInTransit, Quantity: 1, PayloadCode: sd.Payload.Code,
			ProcessNode: sd.LineNode.Name, DeliveryNode: delivery, SiblingOrderUUID: sib,
			Coordinated: true, StepsJSON: steps,
		}
		testutil.MustNoErr(t, db.CreateOrder(o), "create leg "+uuid)
		return o
	}
	supply := mk(tc.prefix+"-supply", tc.prefix+"-evac", sd.LineNode.Name, supplySteps)
	evac := mk(tc.prefix+"-evac", tc.prefix+"-supply", out.Name, evacSteps)
	dead, live = supply, evac
	if tc.dead == "evac" {
		dead, live = evac, supply
	}
	testdb.SeedOrderStatus(t, db, dead.ID, string(tc.deadStatus), "died in the test")

	switch tc.event {
	case EventOrderFailed:
		died = Event{Type: EventOrderFailed, Payload: OrderFailedEvent{
			OrderID: dead.ID, EdgeUUID: dead.EdgeUUID, StationID: dead.StationUID,
			ErrorCode: "fleet_failed", Detail: "robot faulted and was aborted"}}
	case EventOrderSkipped:
		died = Event{Type: EventOrderSkipped, Payload: OrderSkippedEvent{
			OrderID: dead.ID, EdgeUUID: dead.EdgeUUID, StationID: dead.StationUID,
			ErrorCode: "no_source_bin", Detail: "no bin at any source node"}}
	case EventOrderCancelled:
		died = Event{Type: EventOrderCancelled, Payload: OrderCancelledEvent{
			OrderID: dead.ID, EdgeUUID: dead.EdgeUUID, StationID: dead.StationUID,
			Reason: "operator cancelled", PreviousStatus: string(protocol.StatusInTransit)}}
	}
	return dead, live, died
}

func TestSwapDeathRule_ARealTerminalEventReachesThePartner(t *testing.T) {
	t.Parallel()
	for _, tc := range swapDeaths {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			eng := newTestEngine(t, db, simulator.New())
			dead, live, died := tc.plant(t, db)
			eng.Events.Emit(died)

			got, err := db.GetOrder(live.ID)
			testutil.MustNoErr(t, err, "reload the partner")
			if got.Status != dispatch.StatusCancelled {
				t.Fatalf("%s is %q after %s went %s through the engine's event, want cancelled. The handler "+
					"is pinned; what makes it run in a plant is this subscriber, and it did not unwind the pair",
					live.EdgeUUID, got.Status, dead.EdgeUUID, tc.deadStatus)
			}
			// The partner says WHY its sibling died, not only that it did (at
			// Hopkinsville a supply's row read "evac … cancelled" while the RDS
			// reason sat on the evac's). The dead row's detail is the seeded one.
			if want := "(died in the test)"; !strings.Contains(got.ErrorDetail, want) {
				t.Errorf("partner %s error_detail = %q, want it to carry the dead leg's reason %q",
					live.EdgeUUID, got.ErrorDetail, want)
			}
			if !strings.HasPrefix(got.ErrorDetail, "coordinated swap ") {
				t.Errorf("partner %s error_detail = %q, want the \"coordinated swap \" opening the "+
					"pre-code classifier keys on (domain.coreCancelPrefixes)", live.EdgeUUID, got.ErrorDetail)
			}
		})
	}
}

// TestSwapDeathRule_AnUnreadPartnerIsAskedForUntilItReads: a leg ends while Core's
// database does not answer. The partner is settled at the first asking that reads,
// here the third; while none does it is left as it is and asked for at a pace, until
// the engine stops.
// cost: 6 leaves, each its own cloned database and two waits of the pace, a wall timer of
// a second: whether the partner ends or stays over reads that fail is read off its row.
func TestSwapDeathRule_AnUnreadPartnerIsAskedForUntilItReads(t *testing.T) {
	t.Parallel()
	for _, tc := range swapDeaths {
		for _, silent := range []int64{2, 1000} {
			t.Run(fmt.Sprintf("%s, %d askings unread", tc.name, silent), func(t *testing.T) {
				t.Parallel()
				db, counter := testdb.OpenCounted(t)
				eng := newTestEngine(t, db, simulator.New())
				_, live, died := tc.plant(t, db)

				// FailWhen fails its caller's goroutine's: the after-queue's, which asks again.
				var asked atomic.Int64
				var last time.Time
				start := time.Now()
				eng.after.later(func() {
					counter.FailWhen(func(sql string) bool {
						if !strings.Contains(sql, "FROM orders WHERE") {
							return false
						}
						// One asking's reads come together; the other handlers' reads are no asking.
						if time.Since(last) > swapPeerPace/2 && strings.Contains(string(debug.Stack()), "HandleSwapPeerTerminal") {
							last = time.Now()
							asked.Add(1)
						}
						return asked.Load() <= silent
					})
					eng.Events.Emit(died)
				})
				testutil.Eventually(t, 20*time.Second, func() bool { return asked.Load() >= 3 })
				if silent == 2 {
					testutil.Eventually(t, 10*time.Second, func() bool {
						o, err := db.GetOrder(live.ID)
						return err == nil && o.Status == dispatch.StatusCancelled
					})
					return
				}
				eng.Stop()
				if most := int64(time.Since(start)/swapPeerPace) + 1; asked.Load() > most {
					t.Errorf("asked %d times in %s, want one each %s", asked.Load(), time.Since(start), swapPeerPace)
				}
				o, err := db.GetOrder(live.ID)
				testutil.MustNoErr(t, err, "reload the partner")
				if o.Status != protocol.StatusInTransit {
					t.Errorf("the partner is %s and nothing about it was read, want it as it was", o.Status)
				}
			})
		}
	}
}
