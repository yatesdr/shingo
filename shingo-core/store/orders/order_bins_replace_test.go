//go:build docker

// Black-box (package orders_test) per the cycle note in orders_test.go.
package orders_test

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// TestReplaceOrderBins_ReplacesTheSetRatherThanMergingIntoIt pins that a
// re-allocation's rows replace the last one's, in the smallest form: the
// arrival check (engine.applyBinArrivalForOrder) fails an order loud on a row
// for a bin it does not hold (cargo_ledger_mismatch), so a row left by a
// rolled-back allocation kills an order carrying exactly what it should.
//
// Scar: in the sim an order refused about 40 times at a lane, re-allocated on
// each pass, dispatched holding one bin and failed at arrival on the row an
// early attempt had left for another, by then claimed by nobody.
func TestReplaceOrderBins_ReplacesTheSetRatherThanMergingIntoIt(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB
	sd := testdb.SetupStandardData(t, d)

	// Real bins: order_bins carries a foreign key, which is the point — these are
	// rows about material, not labels.
	binA := testdb.CreateBinAtNode(t, d, "PART-A", sd.StorageNode.ID, "BIN-OBR-A").ID
	binB := testdb.CreateBinAtNode(t, d, "PART-A", sd.StorageNode.ID, "BIN-OBR-B").ID
	binC := testdb.CreateBinAtNode(t, d, "PART-A", sd.StorageNode.ID, "BIN-OBR-C").ID

	o := newPendingOrder("uuid-order-bins-replace")
	o.Status = protocol.StatusQueued
	testutil.MustNoErr(t, orders.Create(db, o), "create")

	binsOf := func() []int64 {
		t.Helper()
		rows, err := orders.ListOrderBins(db, o.ID)
		testutil.MustNoErr(t, err, "list order_bins")
		out := make([]int64, 0, len(rows))
		for _, r := range rows {
			out = append(out, r.BinID)
		}
		return out
	}

	// The first allocation: two pickups, bins A and B.
	testutil.MustNoErr(t, orders.ReplaceOrderBins(db, o.ID, []orders.OrderBinRow{
		{BinID: binA, PickStep: 1, DropStep: 2},
		{BinID: binB, PickStep: 3, DropStep: 4},
	}), "first allocation")
	if got := binsOf(); len(got) != 2 {
		t.Fatalf("fixture: the first allocation recorded %v, want two rows", got)
	}

	// It is refused at the lane, its claims roll back, and a later pass allocates
	// a DIFFERENT pair. Only bin B is common to both.
	testutil.MustNoErr(t, orders.ReplaceOrderBins(db, o.ID, []orders.OrderBinRow{
		{BinID: binB, PickStep: 1, DropStep: 2},
		{BinID: binC, PickStep: 3, DropStep: 4},
	}), "second allocation")

	got := binsOf()
	want := map[int64]bool{binB: true, binC: true}
	if len(got) != 2 {
		t.Fatalf("the junction rows are %v, want exactly the second allocation's two bins.\n"+
			"A bin the order no longer holds is a row the arrival check fails the order on.", got)
	}
	for _, b := range got {
		if !want[b] {
			t.Errorf("bin %d survived an allocation that did not claim it (rows: %v). That row is what "+
				"applyMultiBinArrivalForOrder refuses on, and the refusal is a loud failure of an order "+
				"carrying exactly what it should.", b, got)
		}
	}

	// And the row that IS common carries the SECOND allocation's facts, not the
	// first's — the set is replaced, so nothing survives by having been there.
	rows, err := orders.ListOrderBins(db, o.ID)
	testutil.MustNoErr(t, err, "re-list")
	for _, r := range rows {
		if r.BinID == binB && (r.PickStep != 1 || r.DropStep != 2) {
			t.Errorf("the re-claimed bin's lift is (%d, %d), want (1, 2) — it was re-claimed at a different step "+
				"and the row still names the first allocation's", r.PickStep, r.DropStep)
		}
	}
	// The allocation holds what it points at, as the allocator's claims do; the
	// teardown reads a pointer with no hold as a wedge.
	testdb.ReserveBin(t, d, o.ID, binB)
	testdb.ReserveBin(t, d, o.ID, binC)
}
