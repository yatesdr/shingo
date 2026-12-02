//go:build docker

package www

import (
	"net/http"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
)

// TestBinMove_OperatorDoorRecordsItsOwnCreation pins that an operator's
// bin-move has a first entry in its own history. Order history is written by
// status transitions and the INSERT is not one, so orders.Create writes the
// birth row in the order's own transaction, whatever the door.
//
// Scar: an order created directly at pending had no entry saying it ever
// started; the engineer's door wrote a redundant pending→pending row and the
// operator's did not, so the one order class a person creates by hand had no
// record of when, or by which door, it was created.
func TestBinMove_OperatorDoorRecordsItsOwnCreation(t *testing.T) {
	t.Parallel()
	sim := simulator.New()
	h, db := testHandlersWithSim(t, sim)
	sd := testdb.SetupStandardData(t, db)

	free := &nodes.Node{Name: "LINE-FREE-FOR-HISTORY", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(free), "create free node")
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-HISTORY")

	resp, status := submitRetrieveSpecific(t, h, bin.Label, free.Name)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; err=%q", status, resp.Error)
	}

	history, err := db.ListOrderHistory(resp.OrderID)
	testutil.MustNoErr(t, err, "list order history")
	if len(history) == 0 {
		t.Fatal("order has no history at all")
	}

	var sawPending bool
	for _, e := range history {
		if e.Status == "pending" {
			sawPending = true
		}
	}
	if !sawPending {
		var got []string
		for _, e := range history {
			got = append(got, string(e.Status))
		}
		t.Errorf("no pending entry in this order's history; it has %v.\n"+
			"The order was created at pending, so its own history should say so — otherwise its timeline starts at whatever happened next, and nothing records that a person made it.", got)
	}
}
