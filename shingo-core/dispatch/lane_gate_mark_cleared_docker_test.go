//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// A dwelling robot says why it waits. A lane is never without a mark (the
// store refuses removing a group's last wait point while it has lanes:
// TestLane_NeverWithoutAMark).

// TestGateDwell_CarriesItsCauseAndClearsItOnEntry: a dwelling robot's row
// carries the evaluator's verdict, and the cause is cleared when it enters.
// The lane is marked, the order staged with its wait at index 0, and another
// order holds the lane, so the verdict is lane-occupied.
//
// MUTATION: delete the recordLaneWait call on evaluateGroupReleasesPass's
// refusal arm; the cause assertion fires with an empty string.
//
// Scar: three orders sat `staged` 77 minutes on the lane-stress rig with a
// blank queue_cause while the verdict went to a debug log.
func TestGateDwell_CarriesItsCauseAndClearsItOnEntry(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	srcNode, _, bp := testdb.SetupTestData(t, db)
	_, laneID, mouth := gatedLane(t, db, "DWELLCAUSE", "DWELLCAUSE-WAIT")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	blocker := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwellcause-blocker"
		o.Status, o.VendorOrderID = StatusDispatched, "sg-dwellcause-blocker"
	})
	testutil.MustNoErr(t, d.TakeLaneOccupancy(blocker.ID, mouth), "somebody is inside the lane")

	bin := testdb.CreateBinAtNode(t, db, bp.Code, srcNode.ID, "DWELLCAUSE-BIN")
	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwellcause"
		o.OrderType = OrderTypeMove
		o.PayloadCode = bp.Code
		o.SourceNode = srcNode.Name
		o.DeliveryNode = mouth.Name
		o.Status = StatusPending
	})
	testdb.HoldCart(t, db, order.ID, bin.ID)
	orderRaw, err := db.GetOrder(order.ID)
	order = testutil.Must(t, orderRaw, err, "db.GetOrder(order.ID)")
	_, dErr := d.DispatchDirect(order, srcNode, mouth)
	testutil.MustNoErr(t, dErr, "the gated dispatch must create, unsealed")

	// The evaluator passes over a dweller it cannot admit.
	d.EvaluateLaneReleases(laneID)

	held, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(order.ID)")
	if held.QueueCause == "" {
		t.Fatalf("order %d is dwelling at the mark with NO cause on its row. An operator sees a "+
			"robot parked and nothing that says why — which is how three of these went 77 minutes "+
			"unexplained on the rig.", order.ID)
	}
	if QueueCause(held.QueueCause) != CauseLaneOccupied {
		t.Errorf("cause = %q, want %q — the sentence has to name what it is actually waiting for",
			held.QueueCause, CauseLaneOccupied)
	}

	// The lane clears; the dweller goes in; the cause must not survive it.
	d.ReleaseLaneOccupancy(blocker.ID) // the blocker leaves the lane
	d.EvaluateLaneReleases(laneID)

	entered, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "db.GetOrder(order.ID)")
	if entered.QueueCause != "" {
		t.Errorf("order %d entered the lane still carrying cause %q — a stale wait on a robot that "+
			"is now driving is the same lie as the blank was, told the other way round",
			order.ID, entered.QueueCause)
	}
}
