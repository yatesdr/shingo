//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// plainOrderIntoLane builds a plain order (no parent) that picks from a lane
// slot and delivers to a line node.
func plainOrderIntoLane(t *testing.T, db *store.DB, prefix string) (*orders.Order, int64, *nodes.Node, *nodes.Node) {
	t.Helper()
	sd := testdb.SetupStandardData(t, db)
	lane := mirrorLane(t, db, prefix+"-LANE", 3)
	slots, err := db.ListLaneSlots(lane)
	if err != nil || len(slots) < 1 {
		t.Fatalf("list lane slots: %v (got %d)", err, len(slots))
	}
	dest, err := db.GetNodeByDotName(sd.LineNode.Name)
	if err != nil {
		t.Fatalf("resolve delivery node: %v", err)
	}

	o := &orders.Order{
		EdgeUUID: prefix + "-plain", StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: StatusPending, Quantity: 1,
		SourceNode: slots[0].Name, DeliveryNode: sd.LineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create plain order")
	return o, lane, slots[0], dest
}

func digHolder(t *testing.T, db *store.DB, uuid string) *orders.Order {
	t.Helper()
	o := &orders.Order{
		EdgeUUID: uuid, StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: StatusReshuffling, Quantity: 1,
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create dig-holding order")
	return o
}

// TestAcquireLanesForOrder_ForeignDigRefuses: a plain retrieve does not walk
// into a corridor another reshuffle owns. The dig row is written
// unconditionally (LaneLock.TryLock takes a ModeDig reservation with no
// configuration check), resolveOrderLaneHolds yields the lane's hold whether
// or not it is marked, and AcquireLanesForOrder asks admission (admit), which
// refuses on the foreign dig. The compound path asks the same question
// (admitLane). The question is physical: a single-file lane being
// dug is being dug whether or not Core arbitrates its mouth.
func TestAcquireLanesForOrder_ForeignDigRefuses(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	o, lane, src, dest := plainOrderIntoLane(t, db, "FDIG")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	foreign := digHolder(t, db, "FDIG-foreign-dig")
	if !d.laneLock.TryLock(lane, foreign.ID) {
		t.Fatal("foreign dig could not take the lane")
	}

	admitted, cause, laneName, err := d.AcquireLanesForOrder(o, src, dest, EntryFreshBin)
	if err != nil {
		t.Fatalf("AcquireLanesForOrder: %v", err)
	}
	if admitted {
		t.Fatal("a plain order was admitted into a lane another reshuffle is digging. " +
			"The dig row is written regardless of enforcement mode; on `none` — what both " +
			"plants run — nothing on the plain-order path read it")
	}
	// The order's source lock meets the dig's row.
	if cause != CauseLaneHeldDig {
		t.Errorf("cause = %q, want %q", cause, CauseLaneHeldDig)
	}
	if laneName == "" {
		t.Error("no lane name reported; the operator sentence needs the contended lane")
	}
}

// TestAcquireLanesForOrder_OwnDigAdmitsTheDigOwner: laneOwnerFor returns the
// order itself when it has no parent, so an exemption
// requiring owner != order.ID would refuse the dig's owner at its own dig row.
// ownsDig answers it on its own first arm (digOwner == orderID). A resumed
// parent re-resolving its own pickup is routinely the dig owner entering the
// lane its dig holds, and the lock is released by that pickup.
//
// MUTATION: drop ownsDig's `digOwner == orderID` arm, leaving only the
// laneOwnerFor comparison; this test refuses the owner.
func TestAcquireLanesForOrder_OwnDigAdmitsTheDigOwner(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	o, lane, src, dest := plainOrderIntoLane(t, db, "ODIG")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	if !d.laneLock.TryLock(lane, o.ID) {
		t.Fatal("order could not take its own dig on the lane")
	}

	admitted, cause, _, err := d.AcquireLanesForOrder(o, src, dest, EntryFreshBin)
	if err != nil {
		t.Fatalf("AcquireLanesForOrder: %v", err)
	}
	if !admitted {
		t.Fatalf("the dig OWNER was refused at its own dig row (cause %q). Its own pickup is what "+
			"releases the lock, so this is a permanent wedge, not a wait", cause)
	}
}

// TestAcquireLanesForOrder_OwnDigAdmitsItsOwnLeg: a leg of the dig passes its
// parent's dig row; without that a leg parks behind a lock only its own
// completion clears.
func TestAcquireLanesForOrder_OwnDigAdmitsItsOwnLeg(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, lane, src, dest := plainOrderIntoLane(t, db, "LEGDIG")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	parent := digHolder(t, db, "LEGDIG-parent")
	if !d.laneLock.TryLock(lane, parent.ID) {
		t.Fatal("parent could not take the dig")
	}
	child := &orders.Order{
		EdgeUUID: "LEGDIG-child", StationUID: "line-1",
		OrderType: OrderTypeMove, Status: StatusPending, Quantity: 1,
		ParentOrderID: &parent.ID, Sequence: 1,
		SourceNode: src.Name, DeliveryNode: dest.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(child), "create child leg")

	admitted, cause, _, err := d.AcquireLanesForOrder(child, src, dest, EntryFreshBin)
	if err != nil {
		t.Fatalf("AcquireLanesForOrder: %v", err)
	}
	if !admitted {
		t.Fatalf("a leg of the dig was refused by its OWN parent's dig row (cause %q)", cause)
	}
}

// TestAcquireLanesForOrder_NoDigUnaffected: with no dig on the lane, a plain
// retrieve is admitted with no cause; the wiring adds a refusal where a dig
// exists, not a new way for ordinary work to park. It takes its source lock in
// its hand, so the order rests `pending` with its ask open.
func TestAcquireLanesForOrder_NoDigUnaffected(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	o, _, src, dest := plainOrderIntoLane(t, db, "NODIG")
	testdb.SeedAsk(t, db, o.ID, StatusPending, "sg-NODIG-plain")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	admitted, cause, laneName, err := d.AcquireLanesForOrder(o, src, dest, EntryFreshBin)
	if err != nil {
		t.Fatalf("AcquireLanesForOrder: %v", err)
	}
	if !admitted || cause != "" || laneName != "" {
		t.Fatalf("un-dug lane: admitted=%v cause=%q lane=%q, want admitted with no cause",
			admitted, cause, laneName)
	}
}
