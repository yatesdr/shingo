//go:build docker

package dispatch

import (
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// keepsItsLane gives a fixture's dig what keeps its row at every ask: its
// holder is coming for a bin it soft-holds at slot, in the lane
// (holderComingForABinIn). A holder with nothing in the lane loses its row at
// the floor's first pass (sweepDigRows).
func keepsItsLane(t *testing.T, db *store.DB, digger *orders.Order, slot *nodes.Node, payloadCode string) {
	t.Helper()
	bin := testdb.CreateBinAtNode(t, db, payloadCode, slot.ID, digger.EdgeUUID+"-BIN")
	testutil.MustNoErr(t, reservations.Acquire(db.DB, digger.ID, digger.ID, bin.ID, "reserveForDispatch"),
		"fixture: the dig's holder soft-holds the bin it is coming for")
}

// floorReleaseRecords returns the recovery_actions rows this batch's floor wrote.
func floorReleaseRecords(t *testing.T, db *store.DB) []string {
	t.Helper()
	actions, err := db.ListRecoveryActions(100)
	testutil.MustNoErr(t, err, "list recovery actions")
	var out []string
	for _, a := range actions {
		if a.Action == floorReleaseAction {
			out = append(out, a.Detail)
		}
	}
	return out
}

// TestFloor_WakesAQuiescedPlantAndRecordsTheDefect pins the floor: a robot dwells
// at a lane's mark behind a dig whose lock then drops with no event, released
// through laneLock.Unlock because unlockLaneForCompound evaluates the lane it
// frees. Nothing re-asks; the floor ends the wait within one interval and records
// it on a queryable row naming the cause, which the emitter hunt runs on.
//
// Scar: a quiesced plant held this state for thirteen minutes with eight orders in
// it, and it ended only when a human looked.
//
// MUTATION: drop the RedriveHeldCompoundLegs and EvaluateLaneReleases calls from
// SweepLaneWaiters: (a) the dweller stays staged. Dropping recordFloorRelease
// passes (a) and fails (b)/(c): recovery with no evidence of a missing event.
func TestFloor_WakesAQuiescedPlantAndRecordsTheDefect(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	lane, _, w, _, bp := clearLaneFixture(t, db, "FLOORF22")
	line := lineNode(t, db, "FLOORF22-LINE")

	// A dig holds the lane, so the dweller parks behind it with a readable cause.
	digger := digHolder(t, db, "FLOORF22-dig")
	if !d.laneLock.TryLock(lane.ID, digger.ID) {
		t.Fatal("precondition: the dig must hold the lane")
	}
	keepsItsLane(t, db, digger, w[2], bp.Code)

	// A plain store is a group drop; the sibling lane declares another payload so only this lane takes it.
	dweller := stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, lane))
	if !IsGateStaged(dweller) {
		t.Fatalf("the dweller is not gate-staged (wait_index=%d vendor=%q)",
			dweller.WaitIndex, dweller.VendorOrderID)
	}
	markStaged(t, db, dweller.ID)

	// One evaluation writes the cause on the row — the state an operator sees and
	// the state the floor will later report.
	d.EvaluateLaneReleases(lane.ID)
	parked, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload dweller")
	if parked.QueueCause != string(CauseLaneDigActive) {
		t.Fatalf("dweller cause = %q, want %q — the fixture is not reproducing a dig-blocked dwell",
			parked.QueueCause, CauseLaneDigActive)
	}
	if n := appendsTo(backend, dweller.VendorOrderID); n != 0 {
		t.Fatalf("the dweller already has %d tail append(s) — it is not dwelling", n)
	}

	// A floor pass while the dig still holds the lane, so the dweller is in the
	// previous pass's snapshot when the lock drops: the floor records only a
	// waiter a pass already left waiting, and frees one it first sees releasable
	// unrecorded.
	if freed := d.SweepLaneWaiters(); freed != 0 {
		t.Fatalf("the held pass reported %d release(s); the dig still holds the lane", freed)
	}

	// ── THE PLANT QUIESCES. The lock drops and NOTHING is emitted. ──
	d.laneLock.Unlock(lane.ID, digger.ID)

	// Nothing has happened yet, and nothing will: this is the wall.
	if n := appendsTo(backend, dweller.VendorOrderID); n != 0 {
		t.Fatalf("the dweller moved with no event and no floor pass — the fixture is not quiesced")
	}

	// ── ONE FLOOR PASS. What the 60s loop does, called directly. ──
	freed := d.SweepLaneWaiters()

	// (a) THE ROBOT MOVES.
	if n := appendsTo(backend, dweller.VendorOrderID); n == 0 {
		after, err := db.GetOrder(dweller.ID)
		testutil.MustNoErr(t, err, "db.GetOrder(dweller.ID)")
		t.Fatalf("the floor did not free the dweller — status %s, wait_index %d, cause %q. The dig "+
			"lock is gone and every event that could have re-asked was consumed before it dropped; "+
			"if the periodic pass does not notice, nothing does. This is F-22",
			after.Status, after.WaitIndex, after.QueueCause)
	}
	if freed != 1 {
		t.Errorf("floor reported %d release(s), want 1 — the count is what the loop logs and what "+
			"the histogram is built from", freed)
	}

	// (b) IT IS RECORDED AS A DEFECT, not a log line.
	records := floorReleaseRecords(t, db)
	if len(records) != 1 {
		t.Fatalf("floor wrote %d recovery_actions record(s), want 1. A release the floor made and "+
			"did not record is a missing emitter nobody will ever find: the histogram of these rows "+
			"BY CAUSE is the worklist the emitter hunt runs on, and you cannot GROUP BY a log line",
			len(records))
	}

	// (c) AND THE RECORD NAMES THE CAUSE AND WHAT SHOULD HAVE FIRED.
	detail := records[0]
	if !strings.Contains(detail, string(CauseLaneDigActive)) {
		t.Errorf("the record does not name the cause the order was carrying (%q):\n  %s",
			CauseLaneDigActive, detail)
	}
	if !strings.Contains(detail, string(PopGateStaged)) {
		t.Errorf("the record does not name the population, so the loud case cannot be told from the "+
			"quiet one at read time:\n  %s", detail)
	}
	// The record says what should have ended the wait, in the releaser
	// sentence rendered into recovery_actions.detail for the Recovery tab.
	if !strings.Contains(detail, "the dig holding this lane has nothing left in it") {
		t.Errorf("the record does not say what SHOULD have ended the wait, so it reads as 'something "+
			"was slow' rather than 'this event did not fire':\n  %s", detail)
	}
}

// TestFloor_IsSilentWhenItFreesNobody pins that the floor records nothing when
// it frees nobody, which is why it snapshots state instead of calling the two
// re-drivers. A floor that records on every pass makes the tripwire's count
// meaningless, and a meaningless number reads like a healthy one, so the emitter
// hunt would run on noise.
//
// MUTATION: move recordFloorRelease above the state comparison in SweepLaneWaiters:
// a record is written for an order that never moved.
func TestFloor_IsSilentWhenItFreesNobody(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	lane, _, w, _, bp := clearLaneFixture(t, db, "FLOORQUIET")
	line := lineNode(t, db, "FLOORQUIET-LINE")

	// The dig KEEPS the lane. The dweller is genuinely blocked, so a pass over it
	// is correct to change nothing.
	digger := digHolder(t, db, "FLOORQUIET-dig")
	if !d.laneLock.TryLock(lane.ID, digger.ID) {
		t.Fatal("precondition: the dig must hold the lane")
	}
	keepsItsLane(t, db, digger, w[2], bp.Code)
	// A plain store is a group drop; the sibling lane declares another payload so only this lane takes it.
	dweller := stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, lane))
	markStaged(t, db, dweller.ID)
	d.EvaluateLaneReleases(lane.ID)

	// Three passes, because a floor that records once per ORDER rather than once
	// per RELEASE would look clean on a single pass and produce a rising count on
	// a real plant, where the same blocked order is swept every minute all shift.
	for i := 0; i < 3; i++ {
		if freed := d.SweepLaneWaiters(); freed != 0 {
			t.Fatalf("pass %d reported %d release(s) — nothing could have moved, the dig still "+
				"holds the lane", i+1, freed)
		}
	}

	if records := floorReleaseRecords(t, db); len(records) != 0 {
		t.Errorf("the floor wrote %d recovery_actions record(s) over three passes that freed "+
			"nobody:\n  %s\nA recovery record that fires when nothing was recovered destroys the "+
			"reader's ability to believe the ones that matter — and this batch's whole deliverable "+
			"is a COUNT of these rows", len(records), strings.Join(records, "\n  "))
	}

	// And the order really is still waiting — the silence must be because nothing
	// happened, not because the pass never looked.
	still, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload dweller")
	if still.QueueCause != string(CauseLaneDigActive) {
		t.Errorf("dweller cause = %q, want %q — if it is no longer blocked the silence proved nothing",
			still.QueueCause, CauseLaneDigActive)
	}
}

// TestFloorRefreshesCauseBeforeRedrive pins that the floor reports the cause the
// order carries when its lane is re-driven, not the one snapshotted when the pass
// opened: laneWaiters snapshots every lane at once and the pass re-drives lane by
// lane, so an evaluator may write a more specific cause in between. It cannot be
// read after the release: a successful release clears the cause.
func TestFloorRefreshesCauseBeforeRedrive(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	order := testdb.CreateOrder(t, db)
	if _, err := db.Exec(`UPDATE orders SET queue_cause=$2 WHERE id=$1`, order.ID, string(CauseGateRebindUnavailable)); err != nil {
		t.Fatalf("seed live cause: %v", err)
	}

	// The stale snapshot: what the pass recorded before the other lanes ran.
	waiters := []floorWaiter{{orderID: order.ID, laneID: 7, pop: PopStationWait, cause: CauseStationWait}}

	d.refreshWaiterCauses(waiters, 7)

	if waiters[0].cause != CauseGateRebindUnavailable {
		t.Errorf("cause = %q, want %q — the floor reported a snapshot the order had already moved past",
			waiters[0].cause, CauseGateRebindUnavailable)
	}

	// A waiter on a DIFFERENT lane is untouched: this lane's re-drive says nothing
	// about orders waiting elsewhere, and refreshing them here would read a value
	// that is stale again by the time their own lane runs.
	other := []floorWaiter{{orderID: order.ID, laneID: 99, pop: PopStationWait, cause: CauseStationWait}}
	d.refreshWaiterCauses(other, 7)
	if other[0].cause != CauseStationWait {
		t.Errorf("cause = %q for a waiter on another lane, want it untouched (%q)",
			other[0].cause, CauseStationWait)
	}
}

// TestF1Pin_AFloorRecordChecksTheCauseBelongsToTheWaitersPopulation pins that a
// floor record whose cause's releaser row does not list the waiter's population
// names the mismatch rather than explaining the wait with the wrong sentence. The
// floor reaches only lane waits (waitingAtLane); a gate-staged waiter can carry
// the stale cause of the station wait it just left.
func TestF1Pin_AFloorRecordChecksTheCauseBelongsToTheWaitersPopulation(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	order := testdb.CreateOrder(t, db)

	d.recordFloorRelease(floorWaiter{orderID: order.ID, laneID: 7, pop: PopGateStaged, cause: CauseStationWait})

	records := floorReleaseRecords(t, db)
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}
	if strings.Contains(records[0], "Core does not advance this one") {
		t.Errorf("a gate-staged waiter's record carries the station wait's releaser sentence:\n  %s", records[0])
	}
	if !strings.Contains(records[0], "cause from another population") {
		t.Errorf("the record does not name the population mismatch:\n  %s", records[0])
	}
}
