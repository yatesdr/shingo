//go:build docker

package engine

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
)

// ---------------------------------------------------------------------------
// The recovery door's LANE arm parked a busy corridor instead of terminalizing
// it, and this file pinned the park and what re-drove it. Every lane is marked
// now, and a recovery is unload-only (its bin is on the robot), so its lane
// entry is the gate's: a busy corridor holds it at the mark, after dispatch, and
// nothing refuses it before. Those pins are retired; the fleet-refusal arm below
// is unchanged.
// ---------------------------------------------------------------------------

// TestRecoveryFleetRefusalStaysTerminal pins the arm that does NOT convert.
//
// A fleet refusal is the sanctioned demand-by-hand exception: a person pressed
// Recover and is owed an answer, and nothing re-drives a plant whose fleet is
// down. Parking here would hand the operator a row with a cause and no releaser
// — a row with a cause and no releaser.
func TestRecoveryFleetRefusalStaysTerminal(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewTrackingBackend()
	eng := newTestEngine(t, db, backend)

	bin, _ := seedCarriedHome(t, db, "AMR-FLEET")
	cacheRobot(eng, dispatchableRobot("AMR-FLEET"))

	backend.SetFail(true)
	if _, _, err := eng.RecoverCarriedBin(bin.ID, "operator:test"); err == nil {
		t.Fatal("a fleet refusal must still answer the operator, not park silently")
	}

	// AND THE ORDER IS OVER: an answer alone can sit on a row left live.
	order := testdb.RequireOrderStatus(t, db, recoveryEdgeUUID(bin.ID, "AMR-FLEET"), protocol.StatusFailed)
	if want := "the fleet did not accept the order"; !strings.Contains(order.ErrorDetail, want) {
		t.Errorf("recovery order failed with %q, want the fleet's refusal (%q)", order.ErrorDetail, want)
	}
}

// TestRecovery_AFailedReadEndsNothing: whichever one statement of a press on Recover
// fails, no order of it is ended: it waits for the database and says so, or it was
// never made and the person is told to press again. Either way the bin comes down
// once the database answers.
func TestRecovery_AFailedReadEndsNothing(t *testing.T) {
	t.Parallel()
	db, counter := testdb.OpenCounted(t)
	backend := testdb.NewTrackingBackend()
	eng := newTestEngine(t, db, backend)
	eng.fulfillment.Door(func() { eng.fulfillment.HoldWhile(func() bool { return true }) })
	bin, _ := seedCarriedHome(t, db, "AMR-DB")
	cacheRobot(eng, dispatchableRobot("AMR-DB"))
	for n := 1; ; n++ {
		var err error
		failed := testdb.FailNth(counter, n, func() { _, _, err = eng.RecoverCarriedBin(bin.ID, "operator:test") })
		o, readErr := db.GetOrderByUUID(recoveryEdgeUUID(bin.ID, "AMR-DB"))
		switch {
		case errors.Is(readErr, sql.ErrNoRows):
			if err == nil {
				t.Errorf("statement %d failed: no order, and the person was told of none\n   %.200s", n, failed)
			}
		case protocol.IsTerminal(o.Status):
			t.Errorf("statement %d failed and the order is %s: %s\n   %.200s", n, o.Status, o.ErrorDetail, failed)
		case o.VendorOrderID == "" && o.QueueReason != "" && o.QueueReason != silent:
			t.Errorf("statement %d failed and the order waits for %q\n   %.200s", n, o.QueueReason, failed)
		}
		if failed == "" {
			testutil.MustNoErr(t, err, "a press with every statement answered")
			return
		}
		for _, sql := range []string{`DELETE FROM reservations`, `UPDATE bins SET claimed_by=NULL`, `UPDATE nodes SET claimed_by=NULL`,
			`UPDATE orders SET status='cancelled', edge_uuid=edge_uuid||'-'||id, asked_vendor_order_id='' WHERE edge_uuid NOT LIKE 'carried-%'`} {
			_, err := db.Exec(sql)
			testutil.MustNoErr(t, err, "put the plant back: "+sql)
		}
	}
}
