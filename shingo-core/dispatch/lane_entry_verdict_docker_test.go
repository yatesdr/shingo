//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// lane_entry_verdict_docker_test.go — the tiered gate's GateVerdict arms. An
// unreadable lane refuses (a bare GateVerdict refuses, asserted in
// admission_docker_test.go), and the tiered-entry tests (lane_entry_pure_test.go,
// lane_entry_docker_test.go) assert every tier and both dispositions; this file
// adds the depth-1 arm. The undetermined arm is not reached with real data: every
// read in laneEntryCause is a plain SELECT, GetSlotDepth scans a NULL depth to 0
// rather than erroring, and nothing in a shared test database can fail those
// SELECTs without breaking every other test using the table.

// TestLaneEntryTiers_DepthOneLaneStillAdmits pins that a depth-1 lane (nothing to
// order) admits while an unreadable lane (nothing known) refuses. Refusing the
// depth-1 case would park every store into every single-slot lane, with no cause
// on the row. The destination resolves and its lane is marked, so the slot count
// is the first thing the call can answer on.
//
// MUTATION: return GateVerdict{} for the `len(slots) < 2` arm too: a one-slot lane refuses every entry with an empty cause.
func TestLaneEntryTiers_DepthOneLaneStillAdmits(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	_, laneID, s0 := gatedLane(t, db, "TEDEPTH1", "TEDEPTH1-WAIT")
	slots := laneSlots(t, db, laneID)
	// Reduce the lane to a single slot: depth-1 lanes are ordering-exempt.
	if _, err := db.DB.Exec(`DELETE FROM nodes WHERE id = $1`, slots[1].ID); err != nil {
		t.Fatalf("drop the second slot: %v", err)
	}

	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "te-depth1"
		o.DeliveryNode = s0.Name
		o.Status = "queued"
	})

	laneNode, err := db.GetNode(laneID)
	testutil.MustNoErr(t, err, "get lane")
	v, err := d.laneEntryCause(laneNode, order, s0)
	testutil.MustNoErr(t, err, "depth-1 lane")
	if !v.Admitted() {
		t.Errorf("a single-slot lane refused with %q. There is no ordering to do in a lane with one "+
			"slot, and refusing here would park every store in every depth-1 lane in the plant",
			v.Cause())
	}
}
