//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
)

// TestFleetRefusal_ADemotedOrderIsWatched: a fleet-demoted order rests where
// the anomaly board reports it, and nothing cancels it on a timer. A demoted
// order refused again writes nothing on its retries (Park skips
// queued-to-queued, setQueueReason short-circuits an unchanged cause), so its
// staleness clock, MAX(order_history.created_at), stays at the demote's row,
// and ListAnomalies raises the order after its bound: a report, not a reap.
func TestFleetRefusal_ADemotedOrderIsWatched(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	d, _ := newTestDispatcher(t, db, testdb.NewFailingBackend())
	order, _ := armedOrderAwaitingFleet(t, db, d, "demote-sweep")

	srcNode, lineNode, _ := testdb.SetupTestData(t, db)
	derr := func() error {
		_, err := d.DispatchDirect(order, srcNode, lineNode)
		return err
	}()
	if derr == nil {
		t.Fatal("the fleet refused the create; DispatchDirect must report it")
	}
	orderRaw, err := db.GetOrder(order.ID)
	order = testutil.Must(t, orderRaw, err, "db.GetOrder(order.ID)")
	code, cause, params := FleetRefusalCause(derr, order.DeliveryNode)
	d.DemoteAfterFleetRefusal(order, derr, code, cause, params)

	got, gerr := db.GetOrder(order.ID)
	testutil.MustNoErr(t, gerr, "re-read the order")
	// It is watched: the anomaly board reports it.
	if !protocol.IsRuntimeStuckCandidate(got.Status) {
		t.Errorf("a fleet-demoted order rests in %q, which nothing flags as runtime-stuck.\n"+
			"An outage long enough to strand a burst has to reach somebody; a population that is "+
			"neither swept nor reported is the least observable state in the system.", got.Status)
	}
}
