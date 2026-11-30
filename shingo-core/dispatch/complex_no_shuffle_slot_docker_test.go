//go:build docker

package dispatch

import (
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// complex_no_shuffle_slot_docker_test.go — which planning failures may kill a
// complex parent. Both complex entries, planBuriedReshuffleAtIntake (intake) and
// handleComplexBuriedOnReplay (the scanner's pass), go through handleComplexBurial.
// No shuffle slot is congestion and waits, with a real releaser (a slot freeing
// anywhere), as on the simple path (TestBuriedRetrieve_NoShuffleSlot_WaitsThenReshuffles).
// A geometry fault stays terminal: a target slot with no parent lane never
// changes, and a parent parked on it would wait forever under "storage
// rearranging". The fault is driven through a planning error one errors.Is away
// from the wait, so the tests are about the split. One test per site and
// disposition, since the sites differ in what they announce.

// complexBuriedFixture builds a group whose only shuffle slot is occupied, a
// buried target behind one blocker, and a complex parent in the state each site's
// own caller hands it: `pending` at intake (born there), `queued` on replay. It
// is the simple-path test's fixture (two lane slots, one shuffle slot with a
// squatter), so the only variable is which planner asks; squatter is returned for
// the liveness half of the wait tests.
func complexBuriedFixture(t *testing.T, db *store.DB, prefix string, status protocol.Status) (
	sc *testdb.CompoundScenario, parent *orders.Order, buried *BuriedError, squatter *bins.Bin,
) {
	t.Helper()
	sc = testdb.SetupCompound(t, db, testdb.CompoundConfig{
		Prefix:      prefix,
		NumSlots:    2,
		NumShuffles: 1,
		TargetSlot:  2,
		TargetAge:   2 * time.Hour,
	})

	// The one shuffle slot is taken, so a dig here has nowhere to put the blocker.
	squatter = &bins.Bin{
		BinTypeID: sc.BinType.ID, Label: prefix + "-SQUAT",
		NodeID: &sc.ShuffleSlots[0].ID, Status: "available",
	}
	testutil.MustNoErr(t, db.CreateBin(squatter), "occupy the only shuffle slot")

	parent = testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = prefix + "-complex"
		o.OrderType = OrderTypeComplex
		o.Status = status
		o.PayloadCode = sc.Payload.Code
		o.DeliveryNode = sc.LineNode.Name
	})
	buried = &BuriedError{Bin: sc.TargetBin, Slot: sc.Slots[1], LaneID: sc.Lane.ID}
	return sc, parent, buried, squatter
}

// assertParkedOnShuffleSlot is the disposition half, shared between the two
// sites because it is the property under test.
func assertParkedOnShuffleSlot(t *testing.T, db *store.DB, d *Dispatcher, parent *orders.Order, laneID int64) {
	t.Helper()
	after, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "read the parent back")

	if protocol.IsTerminal(after.Status) {
		t.Fatalf("the complex parent was TERMINALIZED (%q, %q) because no shuffle slot was free.\n"+
			"That is congestion, not a broken lane — a slot frees as soon as any other order releases "+
			"one, and the SIMPLE retrieve path queues for exactly this and has since sim order 21. A "+
			"complex parent is the more expensive one to drop: it is what a two-robot swap hangs off.",
			after.Status, after.ErrorDetail)
	}
	if after.Status != StatusQueued {
		t.Fatalf("status = %q, want %q — the scanner replays the acquiring set, so a parent parked "+
			"anywhere else is a parent nothing comes back for", after.Status, StatusQueued)
	}
	if after.QueueCode != string(protocol.QueueStorageRearranging) {
		t.Errorf("queue_code = %q, want %q", after.QueueCode, protocol.QueueStorageRearranging)
	}
	if after.QueueCause != string(CauseNoShuffleSlot) {
		t.Errorf("queue_cause = %q, want %q — the reshuffle waits clear on different signals and "+
			"must not share one tag; this one ends when any order frees a shuffle slot",
			after.QueueCause, CauseNoShuffleSlot)
	}
	if strings.TrimSpace(after.QueueReason) == "" {
		t.Error("queue_reason is blank — the operator surface has a parked complex order and nothing " +
			"to render for it")
	}

	// NOTHING STAYS HELD. A park that keeps the lane lock stops every other dig in
	// that lane for as long as it waits — and this wait ends on a slot freeing
	// somewhere else entirely, which the lane has no part in.
	if d.laneLock.IsLocked(laneID) {
		t.Error("the lane is still locked after a park that never planned anything")
	}
	kids, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "list children after the park")
	if len(kids) != 0 {
		t.Errorf("the parked parent has %d child order(s) under it — the plan was refused, so a leg "+
			"here is one the retry would find orphaned", len(kids))
	}
}

// assertDugAfterSlotFreed is the liveness half.
func assertDugAfterSlotFreed(t *testing.T, db *store.DB, parent *orders.Order) {
	t.Helper()
	after, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "read the parent back after the retry")

	// The park had a real releaser and pulling it produced an excavation: the
	// dig's legs exist.
	kids := laneClearChildren(t, db, after)
	if len(kids) == 0 {
		t.Fatalf("a shuffle slot freed and the retry still planned nothing — status %q, "+
			"queue_reason %q. The park has no releaser, which makes it a stall wearing a queue reason",
			after.Status, after.QueueReason)
	}
	// A demand that created a dig is its parent: reshuffling, with the legs
	// under it.
	if after.Status != StatusReshuffling {
		t.Errorf("demand status = %q, want %q — a shuffle slot freed, so the demand should now be "+
			"digging", after.Status, StatusReshuffling)
	}
	demandKids, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "list the demand's own children")
	if len(demandKids) == 0 {
		t.Error("the demand owns no legs — it did not take the excavation")
	}
}

// TestComplexIntake_NoShuffleSlot_WaitsThenReshuffles pins the intake site: no
// shuffle slot parks the parent, tells the station once, and the dig runs when a
// slot frees.
//
// Scar: both complex sites once sent a shuffle-slot shortage straight to
// failOrderInternal, so on the lane-stress rig one crowded lane queued a plain
// retrieve and killed a complex parent, with a two-robot swap hanging off it.
//
// MUTATION: fail the order in handleComplexBurial's laneClearNoShuffleSlot arm: the parent comes back failed.
func TestComplexIntake_NoShuffleSlot_WaitsThenReshuffles(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	tellToStations(db)
	sc, parent, buried, squatter := complexBuriedFixture(t, db, "CXNOSHUF", StatusPending)
	d, emitter := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	d.planBuriedReshuffleAtIntake(parent, sc.Payload.Code, "line-1", buried)

	assertParkedOnShuffleSlot(t, db, d, parent, sc.Lane.ID)

	// The station is told, this site's difference from its twin: intake answers
	// a request that just arrived, its neighbouring arms all announce the park,
	// and the park tells the station once, through the wait-change notify.
	if len(stationTellsOf(t, db, parent.EdgeUUID)) != 1 {
		t.Errorf("station tells = %d, want 1 — the intake site announces its parks", len(stationTellsOf(t, db, parent.EdgeUUID)))
	}
	if len(emitter.failed) != 0 {
		t.Errorf("failed events = %d, want 0 — a failure event against a parked order raises an "+
			"alarm for congestion", len(emitter.failed))
	}

	// A shuffle slot frees: some other order cleared it. Nothing is reset — the
	// same parent, the same burial, the same call.
	mustExecDispatch(t, db, `DELETE FROM bins WHERE id=$1`, squatter.ID)
	reloaded, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "reload the parked parent")
	d.planBuriedReshuffleAtIntake(reloaded, sc.Payload.Code, "line-1", buried)

	assertDugAfterSlotFreed(t, db, parent)
}

// TestComplexReplay_NoShuffleSlot_WaitsThenReshuffles pins the scanner-path twin.
// The parent already exists and is acquiring, so leaving it queued with a cause is
// the retry, and the liveness half is the same call the scanner makes on its next
// pass.
func TestComplexReplay_NoShuffleSlot_WaitsThenReshuffles(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	tellToStations(db)
	sc, parent, buried, squatter := complexBuriedFixture(t, db, "CXRPNOSHUF", StatusQueued)
	d, emitter := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	d.handleComplexBuriedOnReplay(parent, buried)

	assertParkedOnShuffleSlot(t, db, d, parent, sc.Lane.ID)

	// And this site is silent: the parent was already queued and announced, and
	// re-announcing on every scan would put an event per tick on the station.
	if len(stationTellsOf(t, db, parent.EdgeUUID)) != 0 {
		t.Errorf("station tells = %d, want 0 — the replay site parks silently, so a scan loop over a "+
			"crowded group does not become an event storm", len(stationTellsOf(t, db, parent.EdgeUUID)))
	}
	if len(emitter.failed) != 0 {
		t.Errorf("failed events = %d, want 0", len(emitter.failed))
	}

	mustExecDispatch(t, db, `DELETE FROM bins WHERE id=$1`, squatter.ID)
	reloaded, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "reload the parked parent")
	d.handleComplexBuriedOnReplay(reloaded, buried)

	assertDugAfterSlotFreed(t, db, parent)
}

// TestComplexIntake_PlannerFaultStillFails pins the intake site's terminal arm: a
// geometry fault fails the parent rather than parking it.
//
// MUTATION: make handleComplexBurial park its geometry outcomes (laneClearSlotNotInLane
// and its siblings) instead of failing: the parent is queued for a fault nothing
// clears and the status assertion should fire, with both wait tests green.
func TestComplexIntake_PlannerFaultStillFails(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	sc, parent, buried, _ := complexBuriedFixture(t, db, "CXFAULT", StatusPending)
	d, emitter := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// A target slot detached from its lane: planUnbury refuses on geometry before
	// it ever looks for a shuffle slot, with a bare error that is not
	// ErrNoShuffleSlot.
	buried.Slot = detachedSlot(t, db, sc.Slots[1].ID)

	d.planBuriedReshuffleAtIntake(parent, sc.Payload.Code, "line-1", buried)

	assertPlannerFaultTerminal(t, db, parent)
	if len(emitter.failed) != 1 {
		t.Errorf("failed events = %d, want 1 — a fault the station is never told about is a fault "+
			"nobody goes and fixes", len(emitter.failed))
	}
}

// TestComplexReplay_PlannerFaultStillFails pins the scanner-path twin's terminal
// arm. A separate test rather than a table row, so a divergence between the two
// sites cannot hide inside a loop.
func TestComplexReplay_PlannerFaultStillFails(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	sc, parent, buried, _ := complexBuriedFixture(t, db, "CXRPFAULT", StatusQueued)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	buried.Slot = detachedSlot(t, db, sc.Slots[1].ID)

	d.handleComplexBuriedOnReplay(parent, buried)

	assertPlannerFaultTerminal(t, db, parent)
}

// detachedSlot returns the slot as the planner will see it with no parent lane.
// The in-memory struct is what matters and the row is left alone: planUnbury
// reads targetSlot.ParentID off the value the BuriedError carries, which is how a
// slot whose lane was reconfigured mid-flight reaches it.
func detachedSlot(t *testing.T, db *store.DB, slotID int64) *nodes.Node {
	t.Helper()
	s, err := db.GetNode(slotID)
	testutil.MustNoErr(t, err, "load the slot")
	s.ParentID = nil
	return s
}

// mustExecDispatch runs a raw statement for fixture manipulation the store API
// deliberately has no verb for — here, some other order clearing a shuffle slot.
func mustExecDispatch(t *testing.T, db *store.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func assertPlannerFaultTerminal(t *testing.T, db *store.DB, parent *orders.Order) {
	t.Helper()
	after, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "read the parent back")
	if after.Status != protocol.StatusFailed {
		t.Fatalf("parent status = %q, want %q — this is geometry, not congestion. No shuffle slot "+
			"freeing anywhere will give this target slot a parent lane, so a park here waits forever "+
			"under a queue reason that says storage is being rearranged", after.Status, protocol.StatusFailed)
	}
	if !strings.Contains(after.ErrorDetail, "cannot plan reshuffle") {
		t.Errorf("error_detail = %q, want the planner's own account of what it could not do",
			after.ErrorDetail)
	}
	// The squatter is still sitting in the only shuffle slot, so this fixture could
	// reach the congestion arm as well. It must not: a fault test that is really
	// exercising the wait proves nothing about the split.
	if strings.Contains(after.ErrorDetail, "no free shuffle slot") {
		t.Errorf("error_detail = %q — the geometry refusal has to come first, or this test is "+
			"asserting the wrong arm", after.ErrorDetail)
	}
}
