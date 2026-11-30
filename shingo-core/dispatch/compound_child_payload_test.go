//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
)

// TestCompoundChild_CarriesTheBinsPayloadCode pins that a reshuffle child names the
// payload it is moving: analytics ask how much payload X moves in reshuffling, and
// the dispatcher feeds PayloadCode to loadSequenceForPayload, which picks the
// robot's bin-task sequence (a blank takes the default).
func TestCompoundChild_CarriesTheBinsPayloadCode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	blocker := createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-CPC-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-CPC-TGT")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	parent := mkQueuedComplexParent(t, db, "uuid-child-payload", bp.Code)
	d.planBuriedReshuffleAtIntake(parent, bp.Code, "line-1",
		&BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID})

	// The legs are read off the demand's dig (laneClearChildren).
	children := laneClearChildren(t, db, parent)

	for _, c := range children {
		if testdb.OnlyCart(t, c) == nil {
			t.Errorf("child %d (seq %d) has no bin — every reshuffle child names the bin it moves", c.ID, c.Sequence)
			continue
		}
		bin, err := db.GetBin(*testdb.OnlyCart(t, c))
		testutil.MustNoErr(t, err, "read the child's bin")
		if c.PayloadCode != bin.PayloadCode {
			t.Errorf("child %d (seq %d) payload_code = %q, want %q — the code on the bin it is moving",
				c.ID, c.Sequence, c.PayloadCode, bin.PayloadCode)
		}
		if c.PayloadCode == "" {
			t.Errorf("child %d (seq %d) payload_code is blank: reshuffle volume by payload is unanswerable from these rows, and the robot gets the default load sequence",
				c.ID, c.Sequence)
		}
	}
	_ = blocker
}
