//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/reservations"
)

// TestCompound_HeldLegSentence_NamesTheRefusingLane pins that a held compound leg's
// sentence names the lane that refused it (GateVerdict.Lane), not the leg's
// delivery node. The leg picks from a lane a foreign order occupies and delivers
// to LINE1-IN, a line node that is no lane at all.
//
// Scar: a reshuffle's last leg delivering to an unloader window put "Rearranging
// lane <window> to reach this material" on the board for a loader window.
func TestCompound_HeldLegSentence_NamesTheRefusingLane(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	parent, children, lane, _ := twoLegCompound(t, db, "LANENAME")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	foreign := digHolder(t, db, "LANENAME-foreign-occupant")
	if _, err := reservations.AcquireOccupancy(db.DB, foreign.ID, lane); err != nil {
		t.Fatalf("foreign occupancy: %v", err)
	}
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "advance (held)")

	held, err := db.GetOrder(children[0].ID)
	testutil.MustNoErr(t, err, "get held leg")
	laneNode, err := db.GetNode(lane)
	testutil.MustNoErr(t, err, "get lane")
	if held.QueueCause != string(CauseLaneOccupied) {
		t.Fatalf("queue_cause = %q, want %q", held.QueueCause, CauseLaneOccupied)
	}
	want := "Rearranging lane " + laneNode.Name + " to reach this material"
	if held.QueueReason != want {
		t.Errorf("queue_reason = %q, want %q — the lane that refused, not the leg's destination %s",
			held.QueueReason, want, held.DeliveryNode)
	}
}
