//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
)

// plan_read_outage_docker_test.go — the dig planner's read/absence split
// (planBuriedReshuffle), against a database that stops answering;
// read_vs_missing_test.go pins the predicate and the finder's arm. Here an
// unanswered SELECT filed as terminal kills the demand behind a buried bin, and a
// park nothing re-drives is a stall wearing a queue reason, so the outage ending
// is tested too.

// breakNodeReads makes every read of the nodes table fail the way a transport
// error does (not sql.ErrNoRows) by renaming a column the node reader selects, and
// returns the function that ends the outage. testdb gives each test its own
// database, so only this test sees it; only `nodes` is broken, since the planner's
// other reads (the lane's dig hold, the queue-reason write) must keep working.
func breakNodeReads(t *testing.T, db *store.DB) (heal func()) {
	t.Helper()
	if _, err := db.DB.Exec(`ALTER TABLE nodes RENAME COLUMN zone TO zone_during_outage`); err != nil {
		t.Fatalf("start the node-read outage: %v", err)
	}
	healed := false
	heal = func() {
		if healed {
			return
		}
		healed = true
		if _, err := db.DB.Exec(`ALTER TABLE nodes RENAME COLUMN zone_during_outage TO zone`); err != nil {
			t.Fatalf("end the node-read outage: %v", err)
		}
	}
	t.Cleanup(heal)
	return heal
}

// TestPlanBuriedReshuffle_UnreadableLane_ParksUnderTheReadCause pins the
// disposition: a dig that terminates because one SELECT did not answer takes the
// retrieve behind it with it.
//
// MUTATION: delete the `if readFailed(err)` arm in planning_service.go
// planBuriedReshuffle: the refusal comes back invalid_node ("config failure: lane
// node id 3 does not exist"), terminal, and the code assertion fires.
func TestPlanBuriedReshuffle_UnreadableLane_ParksUnderTheReadCause(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-OUTAGE-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-OUTAGE-TGT")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	order := mkDigOrder(t, db, "dig-outage-park", bp.Code, "LINE-OUTAGE")

	breakNodeReads(t, db)

	_, pe := d.planner.planBuriedReshuffle(order, &BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID})
	if pe == nil {
		t.Fatal("the dig planned a compound off a lane it could not read — every downstream step " +
			"would be built from a lane nothing looked at")
	}
	if pe.Code != codeReadFailed {
		t.Fatalf("refused with code %q (%s), want %q — the lane row is fine and the database is not",
			pe.Code, pe.Detail, codeReadFailed)
	}
	if !pe.Transient() {
		t.Fatalf("code %q is not Transient(), so one unanswered SELECT terminates the retrieve behind "+
			"this dig. A database hiccup is not a configuration fault", pe.Code)
	}

	// THE CAUSE IS ON THE ROW, AND IT IS NOT A LANE-BUSY ONE. During an outage
	// dozens of orders park in the same second; rendered as congestion that sends
	// an operator to go and look at lanes that have nothing wrong with them.
	after, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "read back the parked order")
	if protocol.IsTerminal(after.Status) {
		t.Fatalf("order is %q — terminal for a failed read", after.Status)
	}
	if after.QueueCode != string(protocol.QueueWaitingForSlot) {
		t.Errorf("queue_code = %q, want %q", after.QueueCode, protocol.QueueWaitingForSlot)
	}
	if after.QueueCause != string(CauseReadFailed) {
		t.Errorf("queue_cause = %q, want %q", after.QueueCause, CauseReadFailed)
	}

	// NOTHING STAYS HELD. The read failed before TryLock, so a lock here would be
	// one this planner never took — and a dig lock left on a lane stops every
	// other dig in it for as long as the outage lasts.
	if d.laneLock.IsLocked(lane.ID) {
		t.Error("the lane is locked after a refused dig that never reached TryLock")
	}
	kids, err := db.ListChildOrders(order.ID)
	testutil.MustNoErr(t, err, "list children after the refused dig")
	if len(kids) != 0 {
		t.Errorf("the refused dig left %d child order(s) behind", len(kids))
	}
}

// TestPlanBuriedReshuffle_ReadRecovers_ThenDigs pins that the outage ends and the
// same order digs, with nothing reset or subscribed between the attempts: a failed
// attempt that left a lock, a half-built compound or a queue reason the planner
// refused to plan over would break "the ordinary retry loop re-drives it".
//
// MUTATION: take s.laneLock.TryLock(buried.LaneID, order.ID) before the GetNode in
// planBuriedReshuffle: the second attempt refuses with lane_locked.
func TestPlanBuriedReshuffle_ReadRecovers_ThenDigs(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-HEAL-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-HEAL-TGT")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	order := mkDigOrder(t, db, "dig-outage-heal", bp.Code, "LINE-HEAL")

	heal := breakNodeReads(t, db)
	if _, pe := d.planner.planBuriedReshuffle(order,
		&BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID}); pe == nil || pe.Code != codeReadFailed {
		t.Fatalf("fixture: the first attempt must park on the failed read, got %v", pe)
	}

	heal()

	// Same call, same order, same buried bin. Only the database is answering again.
	_, pe := d.planner.planBuriedReshuffle(order, &BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID})
	if pe != nil {
		t.Fatalf("the dig still will not plan after the read recovered: %s: %s.\n"+
			"A park whose condition has cleared and which does not then proceed is a stall, and the "+
			"order behind it is as dead as if the read had been terminal", pe.Code, pe.Detail)
	}

	kids, err := db.ListChildOrders(order.ID)
	testutil.MustNoErr(t, err, "list children of the recovered dig")
	if len(kids) == 0 {
		t.Fatal("the dig reported success and created no legs")
	}
	if !d.laneLock.IsLocked(lane.ID) {
		t.Error("the recovered dig created its legs without holding the lane — the excavation is " +
			"unprotected against a second dig in the same lane")
	}
}
