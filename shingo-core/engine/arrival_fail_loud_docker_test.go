//go:build docker

package engine

import (
	"shingo/protocol"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// TestDeliveredWithForeignCargo_FailsLoud pins that a FINISHED order whose
// robot carries a bin the ledger gives to another live order fails with a named
// integrity message (both orders named), and that the refused arrival leaves
// the bin where it is with its claim on the rightful owner. handleOrderDelivered
// returns on the refusal, before it tells the Edge the order was delivered.
//
// Scar: the arrival instrument's refusals fell from 121 to 2 to 1 as three
// extraction errors were corrected, and every survivor was explained benign, so
// a refusal past all four cuts is a state the claim lifecycle should not make.
// Parking it lost: Core cannot tell what the robot holds, and a parked order
// keeps its runtime slot, the dead-robot wedge.
func TestDeliveredWithForeignCargo_FailsLoud(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewSuccessBackend())

	bt := &bins.BinType{Code: "FL-BT", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	src := &nodes.Node{Name: "FL-SRC", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(src), "create source")
	dst := &nodes.Node{Name: "FL-DST", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(dst), "create dest")

	// The cargo, claimed by SOMEBODY ELSE and sitting nowhere near the
	// destination — a genuine ownership conflict, not a landed delivery and not a
	// terminal order's leftovers.
	bin := &bins.Bin{BinTypeID: bt.ID, Label: "FL-BIN", NodeID: &src.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(bin), "create bin")
	// The rightful owner is live and outside the acquiring set (in_transit, a
	// robot en route). testdb.CreateOrder's default, queued with no payload code,
	// is one the running scanner fails structurally, releasing the claim asserted
	// on below: a race a slow host loses. The fatal holds the fixture to that.
	thief := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	if protocol.IsAcquiring(thief.Status) {
		t.Fatalf("fixture: the rightful owner is %q, which is in the acquiring set — the fulfillment "+
			"scanner will structurally fail it and release the very claim this test asserts on. That "+
			"is a RACE, so it will pass locally and flake in CI; keep this order out of {queued, "+
			"sourcing}", thief.Status)
	}
	testdb.ClaimBinForTest(t, db, bin.ID, thief.ID)

	carrier := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = src.Name
		o.DeliveryNode = dst.Name
		o.Status = "delivered"
		o.HoldFromBirth(bin.ID)
	})
	if _, err := db.Exec(`UPDATE orders SET status='delivered' WHERE id=$1`, carrier.ID); err != nil {
		t.Fatalf("set delivered: %v", err)
	}
	carrier, err := db.GetOrder(carrier.ID)
	testutil.MustNoErr(t, err, "reload carrier")

	eng.handleOrderDelivered(carrier)

	got, err := db.GetOrder(carrier.ID)
	testutil.MustNoErr(t, err, "reload after")
	if got.Status != "failed" {
		t.Fatalf("status = %q, want %q — a robot carrying cargo the ledger assigns to another order "+
			"is an integrity fault, and law 1's carve-out is that genuine faults fail loud", got.Status, "failed")
	}

	// The message must name BOTH orders: the reader has to know who to look at.
	if !strings.Contains(got.ErrorDetail, "cargo does not match the ledger") {
		t.Errorf("failure detail %q does not carry the named integrity message", got.ErrorDetail)
	}
	if !strings.Contains(got.ErrorDetail, "claimed by order") {
		t.Errorf("failure detail does not name the claiming order: %q", got.ErrorDetail)
	}

	// AND THE BIN WAS NOT TOUCHED. The whole point of refusing is that this order
	// does not get to move a bin it does not own.
	gotBin, err := db.GetBin(bin.ID)
	testutil.MustNoErr(t, err, "reload bin")
	if gotBin.NodeID == nil || *gotBin.NodeID != src.ID {
		t.Errorf("bin moved to %v — a refused arrival must not place the bin", gotBin.NodeID)
	}
	if gotBin.ClaimedBy == nil || *gotBin.ClaimedBy != thief.ID {
		t.Errorf("bin's claim = %v, want order %d untouched — failing the carrier must not steal the "+
			"rightful owner's claim", gotBin.ClaimedBy, thief.ID)
	}
}
