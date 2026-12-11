package engine

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// TestCancelLockPin_ACancelNeverConfirmsUnderItsCellLocks: the changeover cancel
// holds the keep-staged cells' prime locks from its aborts to its reconcile and
// confirms nothing under them. Its aborts run the completion cascade on the
// same goroutine; read as an operator cancelling one order, the orphan handler
// would confirm a delivered linked order, whose keep-spot kick takes the prime
// lock the cancel holds: a sync.Mutex taken twice on one goroutine waits for
// itself, and every REQUEST and release act on the cell with it. The fixture
// flips the active style mid-changeover, keeps a live leg and a delivered leg on
// the kept spot, and runs the intent worker (without it, drainIntentsInline
// wakes on this goroutine and the lock guard stops it first).
func TestCancelLockPin_ACancelNeverConfirmsUnderItsCellLocks(t *testing.T) {
	t.Parallel()
	fx := seedLanding(t, protocol.ClaimRoleConsume, lineRows(protocol.ClaimRoleConsume))
	fx.eng.startIntentWorker() // as a started Edge runs: release acts on their worker
	coID := startKSChangeover(t, fx)
	task, err := fx.db.GetChangeoverNodeTaskByNode(coID, fx.nodeIDs["L1"])
	testutil.MustNoErr(t, err, "the line's task")

	line := fx.nodeIDs["L1"]
	live, err := fx.db.CreateOrder("pin-live-leg", protocol.OrderTypeRetrieve, &line, false, 1,
		"L1", "", "SRC-NEW", protocol.Height{}, false, "PART-NEW", "", "")
	testutil.MustNoErr(t, err, "a live leg")
	testutil.MustNoErr(t, fx.db.UpdateOrderStatus(live, string(protocol.StatusInTransit)), "flying")
	landed, err := fx.db.CreateOrder("pin-landed-leg", protocol.OrderTypeRetrieve, &line, false, 1,
		"SPOT", "", "SRC-OLD", protocol.Height{}, false, "PART-OLD", "", "")
	testutil.MustNoErr(t, err, "a landed leg")
	testutil.MustNoErr(t, fx.db.UpdateOrderStatus(landed, string(protocol.StatusDelivered)), "delivered")
	_, err = fx.db.DB.Exec(`UPDATE changeover_node_tasks SET next_material_order_id=?, old_material_release_order_id=? WHERE id=?`,
		live, landed, task.ID)
	testutil.MustNoErr(t, err, "link both legs to the task")
	testutil.MustNoErr(t, fx.db.SetActiveStyle(fx.processID, &fx.toStyleID), "the style flipped mid-changeover")

	done := make(chan error, 1)
	go func() { done <- fx.eng.CancelProcessChangeover(fx.processID) }()
	select {
	case err := <-done:
		testutil.MustNoErr(t, err, "cancel")
	case <-time.After(10 * time.Second):
		t.Fatal("the changeover cancel did not return in 10 s: it waits on a cell lock it holds")
	}
}
