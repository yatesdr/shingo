//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// TestCompound_UnlockReleasesEveryLaneItHeldAndWakesEachOne: a dig that held
// two lanes frees both and evaluates each. The lanes it holds are its
// reservation rows (digLanesHeld), snapshotted before terminalization deletes
// them. A dropped dig lock is the one lane-clearing event the gate's triggers
// cannot produce for themselves, so the assertion is a tail on the second lane.
//
// MUTATION: release only the first child's source lane; (a) and (c) fail.
// MUTATION: drop the EvaluateLaneReleases loop after the release; (c) fails.
//
// Scar: unlockLaneForCompound once took the first child's source lane: it
// leaked every other lane a dig held, named a superseded lane after a re-plan,
// and its fallback dropped the locks without evaluating, so every dweller
// behind them lost its only releaser.
func TestCompound_UnlockReleasesEveryLaneItHeldAndWakesEachOne(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	// Two marked lanes in one group: laneA is where the dig's children work;
	// laneB is the second lane the same dig locked, which no children walk sees.
	laneA, laneB, a, b, _ := clearLaneFixture(t, db, "TWOLANE")
	testutil.MustNoErr(t,
		db.SetNodeProperty(laneB.ID, PropLaneGatePoint, "TWOLANE-PARK-WAIT"), "mark laneB")
	laneBRaw, err := db.GetNode(laneB.ID)
	laneB = testutil.Must(t, laneBRaw, err, "db.GetNode(laneB.ID)")
	line := lineNode(t, db, "TWOLANE-LINE")

	// The dig: a compound parent whose children source out of laneA.
	parent := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = StatusReshuffling
	})
	child := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.ParentOrderID = &parent.ID
		o.Sequence = 1
		o.Status = StatusPending
		o.SourceNode = a[0].Name
		o.DeliveryNode = b[0].Name
	})
	_ = child

	// It holds both lanes.
	if !d.laneLock.TryLock(laneA.ID, parent.ID) {
		t.Fatal("precondition: the dig must hold laneA")
	}
	if !d.laneLock.TryLock(laneB.ID, parent.ID) {
		t.Fatal("precondition: the dig must hold laneB")
	}

	// A robot dwelling at laneB's mark, aimed at an empty slot, refused by
	// nothing but the dig lock above it.
	dweller := stageGatedStore(t, db, d, line, b[1], nil)
	if !IsGateStaged(dweller) {
		t.Fatalf("the dweller is not gate-staged (wait_index=%d vendor=%q) — the fixture is not "+
			"reproducing a robot parked at a mark", dweller.WaitIndex, dweller.VendorOrderID)
	}
	markStaged(t, db, dweller.ID)
	if n := appendsTo(backend, dweller.VendorOrderID); n != 0 {
		t.Fatalf("the dweller already has %d tail append(s) — it is not actually dwelling", n)
	}

	// The dig ends: snapshot the lanes while the rows still exist, then release
	// and wake, as every teardown path does.
	heldLanes := d.digLanesHeld(parent.ID)
	if len(heldLanes) != 2 {
		t.Fatalf("the snapshot saw %d lane(s), want 2 — the teardown cannot wake a lane it never "+
			"knew the dig held", len(heldLanes))
	}
	d.unlockLaneForCompound(parent.ID, heldLanes)

	// (a) Every lane it held is free, not just the first child's.
	if d.laneLock.IsLocked(laneB.ID) {
		t.Error("laneB is still dig-locked after the compound was unlocked. The dig held two lanes " +
			"and the release found one of them — the second is held by an order that no longer " +
			"exists as a dig, and nothing will ever release it")
	}
	if d.laneLock.IsLocked(laneA.ID) {
		t.Error("laneA is still dig-locked after the compound was unlocked")
	}

	// (b) Nothing is left behind: the owner-scoped release is the whole cleanup.
	if n := gateMouthRows(t, db, laneA.ID); n != 0 {
		t.Errorf("laneA still carries %d mouth row(s) owned by the finished dig", n)
	}
	if n := gateMouthRows(t, db, laneB.ID); n != 0 {
		t.Errorf("laneB still carries %d mouth row(s) owned by the finished dig", n)
	}

	// (c) The dweller behind the second lane was woken: releasing a lock frees
	// the lane, and only an evaluation turns that into a robot moving.
	if n := appendsTo(backend, dweller.VendorOrderID); n == 0 {
		after, err := db.GetOrder(dweller.ID)
		testutil.MustNoErr(t, err, "db.GetOrder(dweller.ID)")
		t.Fatalf("the dweller at laneB never got its tail — status %s, wait_index %d. The dig's "+
			"lock was the only thing refusing it, and the lock dropping is the last event in the "+
			"dig's life: every bin and order event it emitted was consumed while the lock was "+
			"still held, so if the unlock does not evaluate, nothing ever will",
			after.Status, after.WaitIndex)
	}
}

// TestCancelDoor_WakesLanesWhenAnOperatorCancelsADig: the operator cancel
// (CancelOrderWithCascade) snapshots the dig's lanes (digLanesHeld) before
// lifecycle.CancelOrder deletes the parent's reservations, so the dweller
// behind the second lane gets its tail. The fixture is the second lane: one
// lane would pass under a snapshot that returned a partial answer.
//
// MUTATION: take the snapshot after lifecycle.CancelOrder; the dweller never
// gets its tail.
//
// Scar: cancelCompoundChildren once took the snapshot after the cancel had
// emptied the rows, so every dweller waited out the floor's interval.
// Cancelling the children before the parent passes every test here; that
// ordering's rule is CancelOrderWithCascade's doc, and no test holds it.
func TestCancelDoor_WakesLanesWhenAnOperatorCancelsADig(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneA, laneB, a, b, _ := clearLaneFixture(t, db, "CANCELWAKE")
	testutil.MustNoErr(t,
		db.SetNodeProperty(laneB.ID, PropLaneGatePoint, "CANCELWAKE-PARK-WAIT"), "mark laneB")
	laneBRaw, err := db.GetNode(laneB.ID)
	laneB = testutil.Must(t, laneBRaw, err, "db.GetNode(laneB.ID)")
	line := lineNode(t, db, "CANCELWAKE-LINE")

	parent := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = StatusReshuffling
	})
	child := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.ParentOrderID = &parent.ID
		o.Sequence = 1
		o.Status = StatusPending
		o.SourceNode = a[0].Name
		o.DeliveryNode = b[0].Name
	})

	if !d.laneLock.TryLock(laneA.ID, parent.ID) {
		t.Fatal("precondition: the dig must hold laneA")
	}
	if !d.laneLock.TryLock(laneB.ID, parent.ID) {
		t.Fatal("precondition: the dig must hold laneB")
	}

	dweller := stageGatedStore(t, db, d, line, b[1], nil)
	if !IsGateStaged(dweller) {
		t.Fatalf("the dweller is not gate-staged (wait_index=%d vendor=%q)",
			dweller.WaitIndex, dweller.VendorOrderID)
	}
	markStaged(t, db, dweller.ID)
	if n := appendsTo(backend, dweller.VendorOrderID); n != 0 {
		t.Fatalf("the dweller already has %d tail append(s) — it is not actually dwelling", n)
	}

	// The operator cancels the dig, through the one cancel door.
	d.CancelOrderWithCascade(parent, parent.StationUID, "cancelled by operator",
		CancelCause{Code: protocol.TermOperatorCancelled, Actor: "operator"})

	// (a) The child was cascaded: without it the leg keeps its vendor order and
	// its bin claim while the parent is gone.
	gotChild, err := db.GetOrder(child.ID)
	testutil.MustNoErr(t, err, "reload the child")
	if !protocol.IsTerminal(gotChild.Status) {
		t.Errorf("the dig's leg is %s after its parent was cancelled. A leg outliving its parent "+
			"still has a live vendor order driving a robot and a bin still claimed", gotChild.Status)
	}

	// (b) Both lanes are free.
	if d.laneLock.IsLocked(laneA.ID) || d.laneLock.IsLocked(laneB.ID) {
		t.Errorf("lanes still dig-locked after the cancel (A=%v B=%v) — held by an order that no "+
			"longer exists", d.laneLock.IsLocked(laneA.ID), d.laneLock.IsLocked(laneB.ID))
	}

	// (c) And the dweller behind the second lane was woken: the locks were
	// released either way, and only the evaluation moves a robot.
	if n := appendsTo(backend, dweller.VendorOrderID); n == 0 {
		after, err := db.GetOrder(dweller.ID)
		testutil.MustNoErr(t, err, "db.GetOrder(dweller.ID)")
		t.Fatalf("the dweller at laneB never got its tail after the dig was CANCELLED — status %s, "+
			"wait_index %d. The cancel path terminalizes the parent, which deletes the reservations "+
			"that are the lane lock; a snapshot taken after that reads empty, and an empty snapshot "+
			"is indistinguishable from 'held nothing'. The lane is free and nobody was told.",
			after.Status, after.WaitIndex)
	}
}
