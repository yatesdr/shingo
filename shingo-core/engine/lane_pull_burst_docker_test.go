//go:build docker

package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// Empty pulls from a group whose only storage is one lane, through the
// production scanner and the fleet simulator: the dispatch package's harness
// has no scanner (dispatch/door.go, SetAcquirer), so who is sent and who parks
// is asked here. The waiting spot is the group's mark (testdb.MarkGroup).

// oneLaneGroup builds a marked group whose only storage is one lane of n slots
// at depth 1..n, depth 1 the mouth.
func oneLaneGroup(t *testing.T, db *store.DB, prefix string, n int) (grp *nodes.Node, laneID int64, slots []*nodes.Node) {
	t.Helper()
	grpID, err := nodes.CreateGroup(db.DB, prefix+"-GRP")
	testutil.MustNoErr(t, err, "CreateGroup")
	testdb.MarkGroup(t, db, grpID)
	laneID, err = nodes.AddLane(db.DB, grpID, prefix+"-LANE")
	testutil.MustNoErr(t, err, "AddLane")
	for depth := 1; depth <= n; depth++ {
		at := depth
		s := &nodes.Node{Name: fmt.Sprintf("%s-S%d", prefix, depth), Enabled: true, ParentID: &laneID, Depth: &at}
		testutil.MustNoErr(t, db.CreateNode(s), "create slot")
		slots = append(slots, s)
	}
	grp, err = db.GetNode(grpID)
	testutil.MustNoErr(t, err, "reload group")
	return grp, laneID, slots
}

// pullEmpty asks for an empty carrier from group to dest, as a station does.
func pullEmpty(eng *Engine, uuid, group, dest string) {
	eng.Dispatcher().HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{
		OrderUUID: uuid, OrderType: protocol.OrderTypeRetrieve, RetrieveEmpty: true,
		SourceNode: group, DeliveryNode: dest, Quantity: 1,
	})
}

// liftFrontCart completes the pickup block of the sent order o, as the fleet
// reports the lift: the engine moves the bin to transit and releases the
// order's hold on the lane at that event (HandleTransitForLaneGate).
func liftFrontCart(t *testing.T, sim *simulator.SimulatorBackend, o *orders.Order) {
	t.Helper()
	for _, b := range sim.BlocksForOrder(o.VendorOrderID) {
		if b.Action == protocol.ActionPickup {
			if !sim.CompleteBlock(o.VendorOrderID, b.BlockID, b.Location, b.BinTask, 0, 0) {
				t.Fatalf("the pickup block %s of order %d was not emitted", b.BlockID, o.ID)
			}
			return
		}
	}
	t.Fatalf("order %d (%s) has no pickup block with the fleet: %+v", o.ID, o.VendorOrderID,
		sim.BlocksForOrder(o.VendorOrderID))
}

// burstState splits the burst into the orders the fleet has and the orders
// still acquiring, by uuid.
func burstState(t *testing.T, db *store.DB, uuids []string) (sent, parked []*orders.Order) {
	t.Helper()
	for _, u := range uuids {
		o := testdb.RequireOrder(t, db, u)
		if o.VendorOrderID != "" && !protocol.IsAcquiring(o.Status) {
			sent = append(sent, o)
		} else {
			parked = append(parked, o)
		}
	}
	return sent, parked
}

// TestEmptyBurst_FourPullsOneLane_AllSentInCartOrder: a burst of four empty
// pulls on one lane of four carts. All four are sent at once, pull i for the
// i-th cart from the mouth: each cart behind is in turn, as the carts in front
// are being collected by sent orders. They enter one at a time in cart order:
// the first goes in, the other three wait at the lane's waiting spot, and each
// lift lets in exactly the next. This inverts the pin that sent one and
// parked three under finder-group-empty while the first pull's dig-mode hold
// hid the lane.
// MUTATION (verified): make resolveOrderLaneHolds take reservations.ModeDig:
// one pull is sent and three park.
func TestEmptyBurst_FourPullsOneLane_AllSentInCartOrder(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	grp, _, slots := oneLaneGroup(t, db, "EB4", 4)
	carts := make([]int64, len(slots))
	for i, s := range slots {
		carts[i] = landAt(t, db, sd.BinType.ID, s.ID, fmt.Sprintf("EB4-CART-%d", i+1))
	}

	sim := simulator.New()
	eng := newTestEngine(t, db, sim)
	// Each pull is for its own position at the line (a two-off line calls for
	// left and right), so the dropoff capacity gate parks none of them.
	uuids := []string{"eb4-1", "eb4-2", "eb4-3", "eb4-4"}
	for i, u := range uuids {
		at := &nodes.Node{Name: fmt.Sprintf("EB4-LINE-%d", i+1), Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(at), "create "+at.Name)
		pullEmpty(eng, u, grp.Name, at.Name)
	}

	sent, parked := burstState(t, db, uuids)
	if len(sent) != 4 || sim.OrderCount() != 4 {
		var why []string
		for _, o := range parked {
			why = append(why, o.EdgeUUID+": "+o.QueueCause)
		}
		t.Fatalf("%d pulls sent (%d fleet orders), want all 4: the carts behind are in turn (parked: %s)",
			len(sent), sim.OrderCount(), strings.Join(why, ", "))
	}
	pulls := make([]*orders.Order, len(uuids))
	for i, u := range uuids {
		pulls[i] = testdb.RequireOrder(t, db, u)
		if c := testdb.OnlyCart(t, pulls[i]); pulls[i].SourceNode != slots[i].Name || c == nil || *c != carts[i] {
			t.Fatalf("pull %s lifts from %s, want %s and its cart %d: pulls take the carts in cart order",
				u, pulls[i].SourceNode, slots[i].Name, carts[i])
		}
	}

	// In: the pulls whose pickup the fleet has. One at a time, in cart order.
	inside := func() []string {
		var in []string
		for _, o := range pulls {
			for _, b := range sim.BlocksForOrder(o.VendorOrderID) {
				if b.Action == protocol.ActionPickup {
					in = append(in, o.EdgeUUID)
					break
				}
			}
		}
		return in
	}
	for k := range pulls {
		deadline := time.Now().Add(10 * time.Second)
		for len(inside()) < k+1 && time.Now().Before(deadline) {
			time.Sleep(25 * time.Millisecond)
		}
		if in := inside(); len(in) != k+1 || in[k] != uuids[k] {
			t.Fatalf("after %d lift(s) the pulls with a pickup are %v, want %v: one at a time, in cart order",
				k, in, uuids[:k+1])
		}
		if k < len(pulls)-1 {
			liftFrontCart(t, sim, pulls[k])
		}
	}
}
