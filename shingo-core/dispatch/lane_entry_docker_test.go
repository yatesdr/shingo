//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// TestLaneEntryTiers_ParksDeeperPending: a shallow store parks behind a deeper
// active cross-origin store in the same lane, against real rows. It runs with a
// bare delivery_node and with a dot-qualified one ("LANE.SLOT"), because a
// dotted row invisible to the active-set query would let the gate admit
// silently. Both park.
func TestLaneEntryTiers_ParksDeeperPending(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	check := func(prefix string, deliveryFor func(lane, slot string) string) {
		_, laneID, s0 := gatedLane(t, db, prefix, prefix+"-WAIT") // S0 depth0, S1 depth1, gated by its mark
		laneNode, err := db.GetNode(laneID)
		if err != nil {
			t.Fatalf("[%s] get lane: %v", prefix, err)
		}
		slots, err := db.ListLaneSlots(laneID)
		if err != nil {
			t.Fatalf("[%s] list slots: %v", prefix, err)
		}
		var s1 *nodes.Node
		for _, s := range slots {
			dptRaw, err := db.GetSlotDepth(s.ID)
			if dpt := testutil.Must(t, dptRaw, err, "db.GetSlotDepth(s.ID)"); dpt == 1 {
				s1 = s
			}
		}
		if s1 == nil {
			t.Fatalf("[%s] fixture should have a depth-1 slot", prefix)
		}

		// A shallow store queued for S0, and a deeper store active in S1 (its
		// delivery_node written in the format under test). Different origins: both
		// resolve to no style claim → cross-origin (Tier 2).
		shallow := testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.DeliveryNode = s0.Name
			o.Status = "queued"
		})
		deep := testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.DeliveryNode = deliveryFor(laneNode.Name, s1.Name)
			o.Status = "in_transit"
		})
		// Never sent to the fleet (no vendor order), so it walls the lane only
		// through the slot it holds: a plan alone is not a presence.
		testutil.MustNoErr(t, db.ReserveSlot(s1.ID, deep.ID), "the deeper store holds its slot")

		v, err := d.laneEntryCause(laneNode, shallow, s0)
		if err != nil || v.Admitted() || v.Cause() != CauseLaneDeeperPending {
			t.Fatalf("[%s] deep active: admitted=%v cause=%q err=%v, want refused with %q", prefix, v.Admitted(), v.Cause(), err, CauseLaneDeeperPending)
		}
	}

	check("TEBARE", func(lane, slot string) string { return slot })             // bare delivery_node
	check("TEDOT", func(lane, slot string) string { return lane + "." + slot }) // dot-qualified
}

// TestLaneEntry_DwellingCandidateStillBlocks: a gate-staged order standing at a
// mark with its bin on the deck has not placed, and still walls a shallower
// entrant: stillComingToLane counts it (IsGateStaged and its wait names this
// lane), though it is dispatched, holds no inbound mouth row and is not in the
// corridor. The dweller is real (dispatched through the valve, refused entry,
// parked at its mark with a lane wait in its own plan), since a hand-built row
// could assert a shape the plant cannot produce.
//
// MUTATION: delete the `IsGateStaged(o) && gateWaitLane(o) == laneID` case from
// stillComingToLane; the shallow store is admitted with no cause.
func TestLaneEntry_DwellingCandidateStillBlocks(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, _, w, _, _ := clearLaneFixture(t, db, "DWBLK")
	line := lineNode(t, db, "DWBLK-LINE")

	// A REAL DWELLER at the deep slot: parked behind a deeper-still blocker, then
	// left standing at the mark when that blocker places. Its bin is on the deck
	// and its lane wait is un-appended.
	deeper := stageDeeperBlocker(t, db, d, line, w[2], "dwblk-deeper")
	// A plain store is a group drop; the sibling lane declares another payload so only this lane takes it.
	dweller := stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, wall))
	if !IsGateStaged(dweller) {
		t.Fatalf("fixture: the dweller must be gate-staged (wait_index=%d vendor=%q)",
			dweller.WaitIndex, dweller.VendorOrderID)
	}
	markStaged(t, db, dweller.ID)
	placeDeeperBlocker(t, db, d, deeper.ID, w[2].Name)

	// It is dispatched, holds no inbound mouth row, and is not in the corridor:
	// the three facts a placed order also shows.
	reloaded, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload dweller")
	if reloaded.VendorOrderID == "" {
		t.Fatal("fixture: the dweller must be dispatched, or the not-dispatched arm carries this " +
			"test and it proves nothing about dwelling")
	}
	rows, err := reservations.ActiveMouthRows(db.DB, wall.ID)
	testutil.MustNoErr(t, err, "read mouth rows")
	for _, r := range rows {
		if r.OrderID == dweller.ID && r.Mode == reservations.ModeInbound {
			t.Fatal("fixture: the dweller must hold NO inbound mouth row — if it does, the row arm " +
				"carries this test and the gate-staged arm is untested")
		}
	}
	occupants, err := reservations.OccupantsOf(db.DB, wall.ID)
	testutil.MustNoErr(t, err, "read occupancy")
	for _, id := range occupants {
		if id == dweller.ID {
			t.Fatal("fixture: the dweller must NOT hold lane occupancy — it is outside the corridor, " +
				"which is what dwelling means")
		}
	}

	// THE CLAIM: a SHALLOWER store is refused, deepest-first, because the dweller
	// is still coming.
	shallow := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = w[0].Name
		o.Status = "queued"
	})
	laneNode, err := db.GetNode(wall.ID)
	testutil.MustNoErr(t, err, "reload lane")

	v, err := d.laneEntryCause(laneNode, shallow, w[0])
	testutil.MustNoErr(t, err, "classify the shallow entrant")
	if v.Admitted() {
		t.Fatalf("the shallow store was ADMITTED while a robot dwells at the mark holding a bin for "+
			"%s — it would drive in ahead of the dweller and seal its slot in. That is the latent "+
			"defect the release pass header named", w[1].Name)
	}
	if v.Cause() != CauseLaneDeeperPending {
		t.Errorf("cause = %q, want %q — a dweller is a deeper store that has not placed, and the "+
			"row an engineer reads has to say so", v.Cause(), CauseLaneDeeperPending)
	}
}
