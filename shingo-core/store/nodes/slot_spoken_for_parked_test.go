//go:build docker

package nodes_test

import (
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// spokenForLane builds a marked group with one two-deep lane and returns the
// group and the lane's slots, mouth first.
func spokenForLane(t *testing.T, db *store.DB, prefix string) (int64, *nodes.Node, *nodes.Node) {
	t.Helper()
	grp := testdb.MarkedGroup(t, db, prefix+"-GRP")
	laneType, err := db.GetNodeTypeByCode(protocol.NodeClassLANE)
	testutil.MustNoErr(t, err, "LANE type")
	lane := &nodes.Node{Name: prefix + "-LANE", NodeTypeID: &laneType.ID, ParentID: grp, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(lane), "create lane")
	var slots []*nodes.Node
	for d := 1; d <= 2; d++ {
		depth := d
		s := &nodes.Node{Name: fmt.Sprintf("%s-S%d", prefix, d), ParentID: &lane.ID, Enabled: true, Depth: &depth}
		testutil.MustNoErr(t, db.CreateNode(s), "create slot")
		slots = append(slots, s)
	}
	return *grp, slots[0], slots[1]
}

// namingOrder is an order at status whose delivery_node names slot and that
// holds no row for it. A `dispatched` one is an order the fleet has, and names
// its job: it is born pending (the INSERT binds no vendor id) and moved to
// `dispatched` with the job sg-<uuid> in one write.
func namingOrder(t *testing.T, db *store.DB, uuid string, status protocol.Status, slot *nodes.Node) int64 {
	t.Helper()
	born := status
	if status == protocol.StatusDispatched {
		born = protocol.StatusPending
	}
	o := &orders.Order{EdgeUUID: uuid, StationUID: "edge.1", OrderType: "complex", Status: born, Quantity: 1,
		DeliveryNode: slot.Name}
	if err := orders.Create(db.DB, o); err != nil {
		t.Fatalf("create order %s: %v", uuid, err)
	}
	if status == protocol.StatusDispatched {
		testdb.SeedDispatched(t, db, o.ID, "sg-"+uuid)
	}
	return o.ID
}

// TestSlotSpokenFor_AParkedOrderThatOnlyNamesASlotDoesNotHoldIt pins that a
// pre-dispatch order counts only through the rows it holds: a queued order that
// only names a slot as delivery_node (a parked swap return, whose parkPair
// released its slot) does not hold it; one that soft-reserves it does, and so
// does a dispatched one naming it.
//
// Scar: in a demo run such a slot, counted as spoken for, was missing from a
// dwelling dig's parking (SlotTakeableSQL, through TakeableSlotsInGroup), and so
// were the slots in front of it (EntombsASpokenForSlotSQL): the dig stood under
// no-shuffle-slot and the market could not drain.
func TestSlotSpokenFor_AParkedOrderThatOnlyNamesASlotDoesNotHoldIt(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	grp, mouth, deep := spokenForLane(t, db, "SFP-Q")
	namingOrder(t, db, "sfp-parked", protocol.StatusQueued, deep)
	take, err := nodes.TakeableSlotsInGroup(db.DB, grp, 0)
	testutil.MustNoErr(t, err, "takeable slots")
	if !take[deep.ID].Free {
		t.Errorf("%s is not free to a dig while the only thing on it is a queued order that names it and "+
			"holds no row: that order holds nothing, and the slot is the parking the dig waits for", deep.Name)
	}
	entomb, err := db.SlotsThatWouldEntombASpokenForSlot(grp)
	testutil.MustNoErr(t, err, "entombing slots")
	if entomb[mouth.ID] {
		t.Errorf("%s is refused as parking for entombing %s, which only a queued order holding nothing names",
			mouth.Name, deep.Name)
	}

	// Control: a dispatched order naming the slot still holds it.
	grp2, mouth2, deep2 := spokenForLane(t, db, "SFP-D")
	namingOrder(t, db, "sfp-dispatched", protocol.StatusDispatched, deep2)
	take2, err := nodes.TakeableSlotsInGroup(db.DB, grp2, 0)
	testutil.MustNoErr(t, err, "takeable slots")
	if take2[deep2.ID].Free {
		t.Errorf("%s reads free while a dispatched order is bound for it", deep2.Name)
	}
	if entomb2, err := db.SlotsThatWouldEntombASpokenForSlot(grp2); err != nil || !entomb2[mouth2.ID] {
		t.Errorf("%s is not refused in front of a slot a dispatched order is bound for (err %v)", mouth2.Name, err)
	}

	// Control: a queued order holding a reservation on the slot still holds it.
	grp3, _, deep3 := spokenForLane(t, db, "SFP-R")
	holder := namingOrder(t, db, "sfp-reserving", protocol.StatusQueued, deep3)
	testutil.MustNoErr(t, reservations.AcquireSlot(db.DB, holder, deep3.ID, "test"), "reserve the slot")
	take3, err := nodes.TakeableSlotsInGroup(db.DB, grp3, 0)
	testutil.MustNoErr(t, err, "takeable slots")
	if take3[deep3.ID].Free {
		t.Errorf("%s reads free while a queued order holds its reservation", deep3.Name)
	}
}
