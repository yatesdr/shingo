//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// TestLaneEntry_ADeeperStoreThatHoldsNothingIsAPlanNotAPresence: a deeper store
// is counted by Tier 2 only when it holds a row there or is dispatched: a
// parked order that only names a slot is a plan, not a presence, the same rule
// as the take (nodes.SlotTakeableSQL).
//
// Scar: a queued order that had only named a deeper slot, and whose drop was
// then re-chosen into another lane, walled a shallower store under
// lane-deeper-pending.
func TestLaneEntry_ADeeperStoreThatHoldsNothingIsAPlanNotAPresence(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, laneID, s0 := gatedLane(t, db, "TEPLAN", "")
	laneNode, err := db.GetNode(laneID)
	testutil.MustNoErr(t, err, "get lane")
	slots, err := db.ListLaneSlots(laneID)
	testutil.MustNoErr(t, err, "list slots")
	var s1 *nodes.Node
	for _, s := range slots {
		if s.ID != s0.ID {
			s1 = s
		}
	}
	shallow := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = s0.Name
		o.Status = "queued"
	})
	deeper := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = s1.Name
		o.Status = "queued"
	})

	v, err := d.laneEntryCause(laneNode, shallow, s0)
	testutil.MustNoErr(t, err, "naming only")
	if !v.Admitted() {
		t.Fatalf("a queued deeper order that only names %s walls the lane (%q): it holds nothing there, so "+
			"its drop can be re-chosen anywhere, and nothing it does releases this wait", s1.Name, v.Cause())
	}

	// The same order holding its slot is coming there, and still walls it.
	testutil.MustNoErr(t, db.ReserveSlot(s1.ID, deeper.ID), "the deeper order holds its slot")
	v, err = d.laneEntryCause(laneNode, shallow, s0)
	testutil.MustNoErr(t, err, "holding its slot")
	if v.Admitted() || v.Cause() != CauseLaneDeeperPending {
		t.Fatalf("a queued deeper order holding %s does not wall the lane (admitted=%v cause=%q)",
			s1.Name, v.Admitted(), v.Cause())
	}
}
