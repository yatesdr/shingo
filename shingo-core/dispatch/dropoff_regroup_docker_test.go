//go:build docker

package dispatch

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// TestDropoffRegroup_OccupiedFungibleDropoffRevertsToItsGroup: a fungible
// dropoff (a step whose resolvedStep.Group says where it came from) blocked by
// capacity reverts to its group instead of waiting on one slot
// (revertFungibleDropoffToGroup), as the allocator does on a reservation
// conflict.
//
// Scar: in the gated sim an evac bound to an occupied slot, with its lane's
// other slots empty all run, re-queued 4,520 times and never re-asked; its
// supply leg stood holding at the cell, unable to place.
func TestDropoffRegroup_OccupiedFungibleDropoffRevertsToItsGroup(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	_, _, w, _, _ := clearLaneFixture(t, db, "RG1")
	line := lineNode(t, db, "RG1-LINE")

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: line.Name},
		{Action: protocol.ActionDropoff, Node: w[0].Name, Group: "SYN_MARKET"},
	}
	raw, mErr := json.Marshal(steps)
	testutil.MustNoErr(t, mErr, "marshal steps")

	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = line.Name
		o.DeliveryNode = w[0].Name
		o.StepsJSON = string(raw)
		o.Status = protocol.StatusPending
	})

	if !d.revertFungibleDropoffToGroup(order, steps) {
		t.Fatal("the dropoff carries a group and was not reverted — the order will sit on this one " +
			"slot forever, which is order 227 and 4,520 re-queues")
	}
	if steps[1].Node != "SYN_MARKET" {
		t.Errorf("step node = %q, want the group SYN_MARKET", steps[1].Node)
	}

	reloaded, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload")
	if reloaded.DeliveryNode != "SYN_MARKET" {
		t.Errorf("delivery_node = %q, want SYN_MARKET — the endpoint must follow the step, or the "+
			"next tick re-resolves against a node the row no longer names", reloaded.DeliveryNode)
	}
	var back []resolvedStep
	testutil.MustNoErr(t, json.Unmarshal([]byte(reloaded.StepsJSON), &back), "reparse persisted steps")
	if len(back) != 2 || back[1].Node != "SYN_MARKET" || back[1].Group != "SYN_MARKET" {
		t.Errorf("persisted steps = %+v, want the dropoff reverted to its group AND the group kept "+
			"(losing Group would make the next block un-re-askable)", back)
	}
}

// TestDropoffRegroup_ConcreteDropoffIsNotReverted: a step with no Group was
// named deliberately (a loader home, a staging node, a line position), and
// re-picking it would overrule whoever authored the plan, the rule
// redirectStoreOffDugLane states for an operator's choice. It holds and
// retries the one slot.
func TestDropoffRegroup_ConcreteDropoffIsNotReverted(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	_, _, w, _, _ := clearLaneFixture(t, db, "RG2")
	line := lineNode(t, db, "RG2-LINE")

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: line.Name},
		{Action: protocol.ActionDropoff, Node: w[0].Name}, // no Group: author-named
	}
	raw, mErr := json.Marshal(steps)
	testutil.MustNoErr(t, mErr, "marshal steps")

	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = line.Name
		o.DeliveryNode = w[0].Name
		o.StepsJSON = string(raw)
		o.Status = protocol.StatusPending
	})

	if d.revertFungibleDropoffToGroup(order, steps) {
		t.Fatal("a dropoff with no group was reverted — Core re-picking an author-named destination " +
			"is a different decision from re-resolving a fungible one")
	}
	if steps[1].Node != w[0].Name {
		t.Errorf("step node = %q, want it untouched at %s", steps[1].Node, w[0].Name)
	}
}

// TestDropoffRegroup_OccupiedSlotIsReChosenAtAcquiring drives the live path
// through DispatchPreparedComplex: a fungible complex dropoff whose resolved
// slot is occupied while a sibling slot in the same group stands empty is sent
// to the sibling on the first tick, since acquiring makes every group choice
// again (asIntent). The two tests above call the arms directly; this holds the
// path.
//
// MUTATION: make remakeAfter answer false; the tick parks on the occupied
// slot, and the test fires on delivery_node.
func TestDropoffRegroup_OccupiedSlotIsReChosenAtAcquiring(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	// A real resolver: this test is about the re-resolve, and newTestDispatcher
	// wires none, under which a group step is never resolved (plan.StepNode).
	backend := testdb.NewSuccessBackend()
	emitter := &mockEmitter{}
	d := NewDispatcher(db, backend, emitter, "core", "shingo.dispatch", &DefaultResolver{DB: db})

	_, _, w, _, _ := clearLaneFixture(t, db, "RG3")
	line := lineNode(t, db, "RG3-LINE")

	// A bin standing on the resolved slot, its siblings in the group empty
	// throughout. Nothing claims the blocker, which is why the slot-reservation
	// arm never fires for this shape and the capacity block does.
	placeBin(t, db, w[0])
	placeBin(t, db, line) // the bin the pickup leg lifts off the line

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: line.Name},
		{Action: protocol.ActionDropoff, Node: w[0].Name, Group: "RG3-GRP"},
	}
	raw, mErr := json.Marshal(steps)
	testutil.MustNoErr(t, mErr, "marshal steps")

	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = line.Name
		o.DeliveryNode = w[0].Name
		o.StepsJSON = string(raw)
		o.Status = protocol.StatusQueued
	})

	// One tick: the pass runs on the choice the order holds, the occupied slot
	// stops it at the destination, and a stop there on a group drop re-makes
	// the choices in the same pass (prepareComplexHand), so the free sibling is
	// taken on the first tick and the occupied slot's park is superseded.
	testutil.MustNoErr(t, d.DispatchPreparedComplex(order), "the one tick")

	after, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload after the tick")
	if after.DeliveryNode == w[0].Name {
		t.Fatalf("delivery_node = %q — acquiring kept the occupied slot an earlier pass chose, which is "+
			"order 227's spin", after.DeliveryNode)
	}
	if after.DeliveryNode == "RG3-GRP" {
		t.Fatalf("delivery_node is still the unresolved group — the choice landed nowhere, so the order " +
			"waits on a group that has free slots in it")
	}
	if protocol.IsAcquiring(after.Status) {
		t.Errorf("status = %q, want dispatched — a free sibling slot was available the whole time", after.Status)
	}
	if parks := dropoffOccupiedParks(t, db, order.ID); parks > 1 {
		t.Errorf("dropoff-occupied parks = %d, want at most the one the stored choice wrote before the "+
			"same pass re-made it", parks)
	}
}

// dropoffOccupiedParks counts how many times this order was recorded as parked
// on an occupied dropoff. The history row is the durable record; the queue_cause
// column only shows the LAST one, which cannot tell a single park from a spin.
func dropoffOccupiedParks(t *testing.T, db *store.DB, orderID int64) int {
	t.Helper()
	var n int
	err := db.DB.QueryRow(
		`SELECT COUNT(*) FROM order_history WHERE order_id = $1 AND code = $2`,
		orderID, string(protocol.QueueWaitingForSlot)).Scan(&n)
	testutil.MustNoErr(t, err, "count dropoff-occupied history rows")
	return n
}
