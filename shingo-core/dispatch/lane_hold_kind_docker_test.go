//go:build docker

package dispatch

import (
	"strings"
	"testing"

	"shingocore/internal/testdb"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// TestLaneHoldKind_ASourceLockIsNotAnExcavation: a demand's source hold is
// ModeDig, so mode='dig' answers two questions: is the lane held exclusively
// (admitMouth, every keep-out) and is an excavation running (the causes,
// reserved_by). The exclusivity answer does not move (IsLocked stays true for
// a source lock); a demand digging the lane it sourced from has its tag
// promoted to the excavation's by AcquireLanesFor's admitIdempotent arm.
//
// MUTATION: delete the promote block in AcquireLanesFor's admitIdempotent arm;
// the third sub-test reports no excavation while the order digs.
func TestLaneHoldKind_ASourceLockIsNotAnExcavation(t *testing.T) {
	t.Parallel()

	t.Run("a demand's source hold holds the lane exclusively and is NOT an excavation", func(t *testing.T) {
		t.Parallel()
		db := testdb.Open(t)
		testdb.SetupStandardData(t, db)
		_, laneID, _ := gatedLane(t, db, "HKIND-SRC", "")
		d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

		demand := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "hkind-src" },
			testdb.AskingFor(StatusPending, "sg-hkind-src")) // the hand takes its source hold inside its ask
		adm := d.acquireOrderLanes(demand.ID, []laneHold{{laneID: laneID, mode: reservations.ModeDig}})
		admitted, err := adm.admitted, adm.err
		if err != nil || !admitted {
			t.Fatalf("the demand could not take its own source hold: admitted=%v err=%v", admitted, err)
		}

		// The exclusivity answer has not moved: reading the excavation question
		// here would let a second order into a lane a demand owns.
		if !d.laneLock.IsLocked(laneID) {
			t.Fatal("a demand's §R.101 source hold stopped excluding other orders. The lane is held " +
				"and IsLocked is the keep-out read — reporting free here admits a second order into a " +
				"single-file corridor whose bin the first one has already resolved onto, which is the " +
				"ruling reversed rather than renamed")
		}

		owner, err := d.laneLock.ExcavationOwner(laneID)
		if err != nil {
			t.Fatalf("read the excavation owner: %v", err)
		}
		if owner != 0 {
			t.Fatalf("order %d holds lane %d as a §R.101 SOURCE lock, and the lane reports excavation "+
				"owner %d. No reshuffle was planned, no parent exists and no legs will run — so an "+
				"engineer sent here by a lane-dig-active wait finds nothing to look at. That is the "+
				"alarm-with-the-wrong-name failure, not a missing alarm",
				demand.ID, laneID, owner)
		}
	})

	t.Run("a dig's lock IS an excavation", func(t *testing.T) {
		t.Parallel()
		db := testdb.Open(t)
		testdb.SetupStandardData(t, db)
		_, laneID, _ := gatedLane(t, db, "HKIND-DIG", "")
		d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

		dig := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "hkind-dig" })
		if !d.laneLock.TryLock(laneID, dig.ID) {
			t.Fatal("the dig could not take the lane")
		}

		owner, err := d.laneLock.ExcavationOwner(laneID)
		if err != nil {
			t.Fatalf("read the excavation owner: %v", err)
		}
		if owner != dig.ID {
			t.Fatalf("excavation owner of lane %d = %d, want the digging order %d. Every production "+
				"dig comes through TryLockFor, so if this reads 0 the split has stopped seeing "+
				"reshuffles at all and every dig wait is about to be labelled a source lock",
				laneID, owner, dig.ID)
		}
	})

	t.Run("a demand that digs the lane it already sourced from is an excavation", func(t *testing.T) {
		t.Parallel()
		db := testdb.Open(t)
		testdb.SetupStandardData(t, db)
		_, laneID, _ := gatedLane(t, db, "HKIND-SELF", "")
		d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

		demand := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "hkind-self" })
		// 1. The source hold, as resolveOrderLaneHolds takes it.
		adm := d.acquireOrderLanes(demand.ID, []laneHold{{laneID: laneID, mode: reservations.ModeDig}})
		admitted, err := adm.admitted, adm.err
		if err != nil || !admitted {
			t.Fatalf("source hold not admitted: admitted=%v err=%v", admitted, err)
		}
		// 2. The bin is buried, and the demand is re-parented onto its own
		//    excavation: the plain dig shape, same order id.
		if !d.laneLock.TryLockFor(laneID, demand.ID, reservations.AskerFor(demand.ID, demand.ID), stagedAtMarkOnLane(d.db, laneID)) {
			t.Fatal("the demand could not take its own lane for its own dig")
		}

		owner, err := d.laneLock.ExcavationOwner(laneID)
		if err != nil {
			t.Fatalf("read the excavation owner: %v", err)
		}
		if owner != demand.ID {
			t.Fatalf("order %d took its source hold on lane %d and then dug that lane for itself, and "+
				"the lane reports excavation owner %d. The row is the SAME row — admitMouth answers "+
				"idempotent because the mode already matches — so unless the acquire promotes the tag, "+
				"a real reshuffle keeps the source-lock name for its whole life and every wait behind "+
				"it tells the engineer there is no dig here",
				demand.ID, laneID, owner)
		}
	})
}

// TestDigWait_SentenceNamesADigOnlyWhenOneIsDigging: digWaitFor feeds
// digClause ("dig %d is working this lane") and asks for an excavation, not
// DigOwner, which answers for any exclusive holder: a plain retrieve sourcing
// from the lane must not be announced to the floor as a dig, with an id.
// Every other test reaching this clause plants a real dig, where both readers
// agree; only a source lock shows the difference.
//
// MUTATION: put DigOwner back in digWaitFor; the first sub-test reports the
// sentence naming a dig.
func TestDigWait_SentenceNamesADigOnlyWhenOneIsDigging(t *testing.T) {
	t.Parallel()

	t.Run("a source lock puts no dig in the operator's sentence", func(t *testing.T) {
		t.Parallel()
		db := testdb.Open(t)
		testdb.SetupStandardData(t, db)
		_, laneID, _ := gatedLane(t, db, "DWAIT-SRC", "")
		d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

		holder := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "dwait-src" }, asDispatched) // (C1.5: a lane holder is dispatched)
		if err := reservations.AcquireLanesFor(db.DB, holder.ID, reservations.ModeDig,
			reservations.Anyone, nil, laneGateReservedBy, laneID); err != nil {
			t.Fatalf("plant the source lock: %v", err)
		}

		if got := digWaitFor(d.laneLock, laneID); got != 0 {
			t.Fatalf("digWaitFor = %d on a lane held by a §R.101 SOURCE lock, want 0. Order %d is "+
				"sourcing from this lane, not excavating it — no reshuffle exists to name",
				got, holder.ID)
		}
		sentence := rearrangingSentence(QueueParams{
			Lane: "DWAIT-SRC", Payload: "PART-1", DigOrderID: digWaitFor(d.laneLock, laneID)})
		if strings.Contains(sentence, "dig ") {
			t.Errorf("the operator reads %q. There is no dig: the lane is held by a demand that "+
				"resolved onto a bin in it, and naming an excavation with an id is a false sentence "+
				"somebody can act on — worse than the lane alone, which is what this renders now",
				sentence)
		}
	})

	t.Run("a real excavation is still named", func(t *testing.T) {
		t.Parallel()
		db := testdb.Open(t)
		testdb.SetupStandardData(t, db)
		_, laneID, _ := gatedLane(t, db, "DWAIT-DIG", "")
		d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

		dig := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "dwait-dig" })
		if !d.laneLock.TryLock(laneID, dig.ID) {
			t.Fatal("the dig could not take the lane")
		}

		if got := digWaitFor(d.laneLock, laneID); got != dig.ID {
			t.Fatalf("digWaitFor = %d, want the digging order %d. Without this the sub-test above is "+
				"satisfied by a clause that has stopped appearing at all, and §R.111's complaint — a "+
				"wait that names no excavation leaves the operator with one word and a lookup — is "+
				"back with the fix's name on it", got, dig.ID)
		}
		sentence := rearrangingSentence(QueueParams{
			Lane: "DWAIT-DIG", Payload: "PART-1", DigOrderID: digWaitFor(d.laneLock, laneID)})
		if !strings.Contains(sentence, "is working this lane") {
			t.Errorf("the operator reads %q, and a real excavation is running — the clause must be "+
				"there", sentence)
		}
	})
}

// TestAdmit_ForeignSourceLockRefusesUnderItsOwnName: admission's dig arm still
// refuses on a foreign source lock, under the source lock's cause, and a real
// excavation keeps its own name; both halves together, since a name-only check
// would pass if the arm stopped refusing. A dig fixture is tagged as an
// excavation: an untagged dig-mode row reads as a source lock (as
// TestAdmit_ForeignDigRefusesAndOwnDigDoesNot and TestLaneGate_CauseDig tag
// theirs).
//
// MUTATION: return CauseLaneDigActive unconditionally from the arm; this test
// fails on the cause.
//
// Scar: when every demand's source hold became mode='dig', every reader kept
// saying "dig". An engineer sent to find the excavation behind a lane-dig-
// active wait found no reshuffle, no parent and no legs: the wait was right
// about the lane and wrong about the reason.
func TestAdmit_ForeignSourceLockRefusesUnderItsOwnName(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	_, laneID, s0 := gatedLane(t, db, "ADM-SRC", "")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	order := admitOrder(t, db, "adm-src", s0)

	// A stranger's source hold: the lane gate's tag, not the lock's.
	stranger := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "adm-src-holder" })
	if err := reservations.AcquireLanesFor(db.DB, stranger.ID, reservations.ModeDig,
		reservations.Anyone, nil, laneGateReservedBy, laneID); err != nil {
		t.Fatalf("plant a source lock: %v", err)
	}

	v, err := d.admit(admissionSituation{order: order, sourceNode: s0})
	if err != nil {
		t.Fatalf("admit against a foreign source lock: %v", err)
	}
	if v.Admitted() {
		t.Fatal("admitted into a lane another demand has resolved onto. §R.101 rules that a demand " +
			"owns the lane it sources from until the bin leaves by its mover — the naming split must " +
			"not weaken the keep-out, only the word for it")
	}
	if v.Cause() != CauseLaneHeldSource {
		t.Errorf("cause = %q, want %q. The holder is an ordinary demand with a source hold: no "+
			"reshuffle was planned and none will run, so %q sends the next engineer looking for an "+
			"excavation that does not exist — and it clears on a different event, in a different "+
			"time, from a dig",
			v.Cause(), CauseLaneHeldSource, CauseLaneDigActive)
	}

	// And a real excavation keeps its own name, or the test above is satisfied
	// by a split collapsed the other way.
	if _, err := reservations.ReleaseLanesByOwner(db.DB, stranger.ID); err != nil {
		t.Fatalf("release the source lock: %v", err)
	}
	digger := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "adm-src-digger" })
	if !d.laneLock.TryLock(laneID, digger.ID) {
		t.Fatal("the dig could not take the lane")
	}
	v, err = d.admit(admissionSituation{order: order, sourceNode: s0})
	if err != nil {
		t.Fatalf("admit against a foreign excavation: %v", err)
	}
	if v.Admitted() || v.Cause() != CauseLaneDigActive {
		t.Errorf("admitted=%v cause=%q against a real reshuffle, want refused with %q",
			v.Admitted(), v.Cause(), CauseLaneDigActive)
	}
}
