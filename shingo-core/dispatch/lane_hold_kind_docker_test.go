//go:build docker

package dispatch

import (
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// TestLaneHoldKind_ASourceLockIsNotAnExcavation: a dig row the lane gate
// tagged (what an in-lane move held before it took the shared hold; no door
// writes one now) holds the lane exclusively (IsLocked) and is not an
// excavation (reserved_by); a demand digging the lane it holds that way has its
// tag promoted to the excavation's by AcquireLanesFor's admitIdempotent arm.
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
		testutil.MustNoErr(t, err, "read the excavation owner")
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
		testutil.MustNoErr(t, err, "read the excavation owner")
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
		// 1. A source hold in dig mode, as resolveOrderLaneHolds takes it for an
		//    in-lane move (a pull's outbound row is upgraded instead:
		//    TestMouth_PlainDigUpgradesTheOwnersOwnHold).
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
		testutil.MustNoErr(t, err, "read the excavation owner")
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
// DigOwner, which answers for any dig row: an in-lane move's from before moves
// held the shared row, which can stand across an upgrade, must not be announced
// to the floor as a dig, with an id. Every other test reaching this clause
// plants a real dig, where both readers agree; only such a row tells them apart.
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
		testutil.MustNoErr(t, reservations.AcquireLanesFor(db.DB, holder.ID, reservations.ModeDig,
			reservations.Anyone, nil, laneGateReservedBy, laneID), "plant the source lock")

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

// TestAdmit_AForeignDigRowRefusesAsADigWhateverItsTag: admission's dig arm
// refuses on a foreign dig row under lane-dig-active, an excavation's and one
// the gate tagged alike. Only an excavation writes a dig row; one the gate
// tagged is what an in-lane move held before it took the shared hold, and it
// still keeps everyone out.
//
// MUTATION: refuse only when ExcavationOwner names the holder; the gate-tagged
// row admits the order.
func TestAdmit_AForeignDigRowRefusesAsADigWhateverItsTag(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	_, laneID, s0 := gatedLane(t, db, "ADM-SRC", "")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	order := admitOrder(t, db, "adm-src", s0)

	// A stranger's dig row in the lane gate's tag.
	stranger := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "adm-src-holder" })
	testutil.MustNoErr(t, reservations.AcquireLanesFor(db.DB, stranger.ID, reservations.ModeDig,
		reservations.Anyone, nil, laneGateReservedBy, laneID), "plant a gate-tagged dig row")

	v, err := d.admit(admissionSituation{order: order, sourceNode: s0})
	testutil.MustNoErr(t, err, "admit against a gate-tagged dig row")
	if v.Admitted() || v.Cause() != CauseLaneDigActive {
		t.Errorf("admitted=%v cause=%q against another order's dig row, want refused with %q: a dig row "+
			"holds the lane whole whoever wrote it", v.Admitted(), v.Cause(), CauseLaneDigActive)
	}

	// And an excavation's.
	if _, err := reservations.ReleaseLanesByOwner(db.DB, stranger.ID); err != nil {
		t.Fatalf("release the gate-tagged row: %v", err)
	}
	digger := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "adm-src-digger" })
	if !d.laneLock.TryLock(laneID, digger.ID) {
		t.Fatal("the dig could not take the lane")
	}
	v, err = d.admit(admissionSituation{order: order, sourceNode: s0})
	testutil.MustNoErr(t, err, "admit against a foreign excavation")
	if v.Admitted() || v.Cause() != CauseLaneDigActive {
		t.Errorf("admitted=%v cause=%q against a real reshuffle, want refused with %q",
			v.Admitted(), v.Cause(), CauseLaneDigActive)
	}
}

// TestAdmit_AStoreWaitsBehindAPullsSourceHold: a store into a lane a sent pull
// is collecting from waits behind the pull, in the words it read when the
// pull's hold was a dig row: "Waiting for a slot — waiting behind order #N",
// cause lane-held-source. Of two pulls the lane names the lower order id. A
// pull from the lane is not kept out by another's source hold: the pulls
// sourcing from one lane share it.
//
// MUTATION: delete the source-hold arm from admitLane; the store reads
// lane-occupied "Waiting for a slot", and the direct asks are admitted.
func TestAdmit_AStoreWaitsBehindAPullsSourceHold(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, laneID, mouth := gatedLane(t, db, "SWSH", "")
	deep, err := db.GetNodeByDotName("SWSH-S1")
	testutil.MustNoErr(t, err, "the deep slot")
	line := lineNode(t, db, "SWSH-LINE")
	bp := &payloads.Payload{Code: "SWSH-P"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "payload")
	cart := createTestBinAtNode(t, db, bp.Code, deep.ID, "SWSH-CART")
	pull := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.PayloadCode = "swsh-pull", bp.Code
		o.SourceNode, o.DeliveryNode, o.Status = deep.Name, line.Name, StatusPending
	})
	testutil.MustNoErr(t, d.binManifest.ReserveForDispatch(cart.ID, pull.ID), "the pull's soft hold")
	testdb.HoldCart(t, db, pull.ID, cart.ID)
	pull, err = db.GetOrder(pull.ID)
	testutil.MustNoErr(t, err, "reload the pull")
	if _, err := d.DispatchHand(pull, cart.ID, deep, line); err != nil {
		t.Fatalf("the pull was not sent: %v", err)
	}

	st := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.DeliveryNode, o.Status = "swsh-store", mouth.Name, StatusPending
	})
	_, err = d.DispatchDirect(st, lineNode(t, db, "SWSH-LINE2"), mouth)
	testutil.MustNoErr(t, err, "the store is sent to the mark")
	st, err = db.GetOrder(st.ID)
	testutil.MustNoErr(t, err, "reload the store")
	want := fmt.Sprintf("Waiting for a slot — waiting behind order #%d", pull.ID)
	if st.QueueCode != string(protocol.QueueWaitingForSlot) || st.QueueCause != string(CauseLaneHeldSource) ||
		st.QueueReason != want {
		t.Errorf("the store reads code=%q cause=%q %q, want %q %q %q: a store waits behind the pull "+
			"collecting from the lane, and names it", st.QueueCode, st.QueueCause, st.QueueReason,
			protocol.QueueWaitingForSlot, CauseLaneHeldSource, want)
	}

	// Two pulls share the lane; the lane names the lower order id, whichever
	// hold was taken first.
	low := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "swsh-low" }, asDispatched)
	high := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "swsh-high" }, asDispatched)
	testutil.MustNoErr(t, reservations.ReleaseLane(db.DB, pull.ID, laneID), "drop the sent pull's hold")
	testutil.MustNoErr(t, reservations.ReleaseOccupancyForLane(db.DB, pull.ID, laneID), "and its occupancy")
	for _, o := range []*orders.Order{high, low} {
		testutil.MustNoErr(t, reservations.AcquireLanesFor(db.DB, o.ID, reservations.ModeOutbound,
			reservations.Anyone, nil, laneGateReservedBy, laneID), "a pull's source hold")
	}
	store := admitOrder(t, db, "swsh-ask", mouth)
	v, err := d.admit(admissionSituation{order: store, destNode: mouth, skip: skipsForGatedStoreEntry})
	testutil.MustNoErr(t, err, "admit a store")
	if v.Admitted() || v.Cause() != CauseLaneHeldSource || v.Blocker() != low.ID {
		t.Errorf("a store beside two pulls' source holds: admitted=%v cause=%q behind #%d, want refused "+
			"%q behind #%d (the lower)", v.Admitted(), v.Cause(), v.Blocker(), CauseLaneHeldSource, low.ID)
	}
	other := admitOrder(t, db, "swsh-other-pull", deep)
	if v, err := d.admit(admissionSituation{order: other, sourceNode: deep, skip: admissionSkips{reachability: true}}); err != nil || !v.Admitted() {
		t.Errorf("a pull from the lane: admitted=%v cause=%q err=%v, want admitted: the pulls "+
			"sourcing from one lane share it", v.Admitted(), v.Cause(), err)
	}
}
