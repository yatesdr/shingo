//go:build docker

package dispatch

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// dig_unplannable_disposition_docker_test.go — the caller half of the residual
// "cannot be planned" bucket (classify_plan_error_test.go is the classifier half):
//
//	findBuriedBlockers   BlockersInFrontOf read fails        → situation 1
//	findBuriedBlockers   ListBinsByNode read fails           → situation 2
//	findShuffleSlotsFor  ListChildNodesUnlocked read fails   → situation 3
//	planUnbury           slot is in no lane                  → situation 4
//
// (all four in reshuffle.go)
//
// Three are a momentary database stutter on a healthy plant and must not fail an
// order, since the demand is not going away; the fourth is a configuration fault
// and fails loudly, so an engineer can fix it. The stutters share a disposition but
// not a call site, so each isolatable site gets its own pin.

// breakLaneReads makes reads of the nodes/bins tables fail the way a transport
// error does — an error that is NOT sql.ErrNoRows, which is the distinction the
// whole disposition turns on. Returns the healer.
//
// Renaming a column rather than stopping the server: testdb hands each test its
// own database, so the blast radius is this test, and it is the mechanism
// plan_read_outage_docker_test.go already uses for the layer above.
func breakLaneReads(t *testing.T, db *store.DB, table, col string) func() {
	t.Helper()
	if _, err := db.DB.Exec(`ALTER TABLE ` + table + ` RENAME COLUMN ` + col + ` TO ` + col + `_broken`); err != nil {
		t.Fatalf("start the %s read outage: %v", table, err)
	}
	healed := false
	heal := func() {
		if healed {
			return
		}
		healed = true
		if _, err := db.DB.Exec(`ALTER TABLE ` + table + ` RENAME COLUMN ` + col + `_broken TO ` + col); err != nil {
			t.Fatalf("end the %s read outage: %v", table, err)
		}
	}
	t.Cleanup(heal)
	return heal
}

// assertParkedOnTheRead is the disposition all three stutters share.
func assertParkedOnTheRead(t *testing.T, db *store.DB, demand *orders.Order, situation string) {
	t.Helper()
	after, err := db.GetOrder(demand.ID)
	testutil.MustNoErr(t, err, "read the demand back")

	if protocol.IsTerminal(after.Status) {
		t.Fatalf("%s: the demand is %q (%q).\n"+
			"A database stutter killed an operator's order. The plant is healthy — the lane, the bins "+
			"and the robot are all fine — and the same read usually answers on the next sweep. "+
			"PLAN §R.45: the demand waits.", situation, after.Status, after.ErrorDetail)
	}
	if !protocol.IsAcquiring(after.Status) {
		t.Errorf("%s: the demand is %q, which is outside the acquiring set — nothing re-drives it, "+
			"so the park has no releaser", situation, after.Status)
	}
	if after.QueueCause != string(CauseReadFailed) {
		t.Errorf("%s: queue_cause = %q, want %q — during an outage dozens of orders park at once, and "+
			"rendering that as congestion sends an operator to look at lanes",
			situation, after.QueueCause, CauseReadFailed)
	}
	if strings.TrimSpace(after.QueueReason) == "" {
		t.Errorf("%s: queue_reason is blank — the operator has a parked order and nothing to read", situation)
	}
}

// buriedDemandFixture is a complex demand whose bin is buried behind one blocker.
func buriedDemandFixture(t *testing.T, db *store.DB, tag string) (*Dispatcher, *orders.Order, *BuriedError) {
	t.Helper()
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)
	createTestBinAtNode(t, db, bp.Code, slots[0].ID, tag+"-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, tag+"-TGT")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	demand := mkQueuedComplexParent(t, db, "uuid-"+tag, bp.Code)
	return d, demand, &BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID}
}

// Situations 1 and 3 are not pinned end to end here. Both read `nodes`, as does
// the lane read at the top of planBuriedReshuffleAtIntake, which parks on its own
// readFailed arm first: breaking `nodes` parks the demand upstream of the code
// under test, and the fixture passes with the arm removed. They are backstops for
// a narrow window (the lane read answering, a later read failing), pinned where
// the decision is made: classify_plan_error_test.go covers every arm, both error
// shapes included. Situation 2 reads `bins`, which the lane read never touches.

// TestDigUnplannable_BinReadStutter_Waits pins situation 2: the read of what is in
// a blocking slot fails, reached only after the first read succeeds, and the
// demand waits.
//
// MUTATION: delete the readFailed arm from classifyPlanError: the demand comes back
// failed with "cannot plan reshuffle: list bins at blocker slot ...".
func TestDigUnplannable_BinReadStutter_Waits(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	d, demand, buried := buriedDemandFixture(t, db, "STUT2")

	heal := breakLaneReads(t, db, "bins", "status")
	d.planBuriedReshuffleAtIntake(demand, demand.PayloadCode, "line-1", buried)
	assertParkedOnTheRead(t, db, demand, "situation 2 (bins read)")

	heal()
	reloaded, err := db.GetOrder(demand.ID)
	testutil.MustNoErr(t, err, "reload after the outage")
	d.planBuriedReshuffleAtIntake(reloaded, reloaded.PayloadCode, "line-1", buried)
	laneClearFor(t, db, reloaded)
}

// TestDigUnplannable_SlotInNoLane_FailsLoudly pins situation 4: a slot that is a
// child of no lane fails the demand, deliberately, and the message names the slot,
// since the first question anyone asks is "which one?".
//
// MUTATION: route ErrSlotNotInLane into the read-failure arm: the demand parks under
// "storage rearranging" forever, with nobody told, and the status assertion fires.
func TestDigUnplannable_SlotInNoLane_FailsLoudly(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	d, demand, buried := buriedDemandFixture(t, db, "NOLANE")

	// Detach the target slot from its lane: the one thing no bin moving anywhere
	// can repair.
	if _, err := db.DB.Exec(`UPDATE nodes SET parent_id=NULL WHERE id=$1`, buried.Slot.ID); err != nil {
		t.Fatalf("detach the slot: %v", err)
	}
	orphan, err := db.GetNode(buried.Slot.ID)
	testutil.MustNoErr(t, err, "reload the detached slot")
	buried.Slot = orphan

	d.planBuriedReshuffleAtIntake(demand, demand.PayloadCode, "line-1", buried)

	after, err := db.GetOrder(demand.ID)
	testutil.MustNoErr(t, err, "read the demand back")
	if !protocol.IsTerminal(after.Status) {
		t.Fatalf("the demand is %q, want a terminal — only a person editing configuration can attach "+
			"a slot to a lane, so waiting here is a park under a cause that never clears and nobody "+
			"is told anything is wrong (PLAN §R.45)", after.Status)
	}
	if !strings.Contains(after.ErrorDetail, orphan.Name) {
		t.Errorf("the failure detail does not name the slot: %q — the first question is which one",
			after.ErrorDetail)
	}
}
