//go:build docker

package engine

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
)

// TestBinMove_ToAConcreteStorageSlotDispatches pins that a bin move to a
// concrete storage slot dispatches: acquiring reserves the slot
// (dispatch.HandHeld's ReserveStorageDropoff) before the slot leg's claim
// (ConfirmSlotClaim), which lands only for an order holding a live slot
// reservation. The fixture is the smallest that reaches it: an empty STOR node
// outside any lane, so no lane admission or occupancy can be the refusal.
//
// Scar: the door once never reserved the slot, so every move to a storage slot
// refused at the slot leg; every bin-move test went to a line node, which has
// no slot leg, so nothing caught it.
func TestBinMove_ToAConcreteStorageSlotDispatches(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.LineNode.ID, "BMS-BIN")
	res, err := eng.CreateBinMove(BinMoveRequest{
		Selection: BinSelectionByLabel, BinLabel: bin.Label,
		SourceNodeID: sd.LineNode.ID, DestNodeID: sd.StorageNode.ID, StationID: "test",
	})

	testutil.MustNoErr(t, err, "a bin move to an empty storage slot outside any lane was refused")
	if res == nil || res.VendorOrderID == "" {
		t.Fatalf("the move was accepted but never reached the fleet (result %+v)", res)
	}
	var slotOwner *int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT claimed_by FROM nodes WHERE id = $1`, sd.StorageNode.ID).Scan(&slotOwner),
		"read the destination's claim")
	if slotOwner == nil || *slotOwner != res.OrderID {
		t.Errorf("the destination slot is claimed by %v, want the dispatched move (%d)", slotOwner, res.OrderID)
	}
}
