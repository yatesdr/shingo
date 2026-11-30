//go:build docker

package dispatch

import (
	"testing"

	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// Each admission caller asks exactly its question set. Most assertions are
// negative: a caller must not refuse on a question its skip set skips,
// because a caller silently gaining a question passes every positive test.
//
// The lanes have no gate point of their own (noneLaneWithTwoSlots); their
// group is marked because a lane cannot be created in an unmarked group.

// noneLaneWithTwoSlots builds a lane with no gate point of its own and returns
// its slots, shallowest first.
func noneLaneWithTwoSlots(t *testing.T, db *store.DB, prefix string) (laneID int64, shallow, deep *nodes.Node) {
	t.Helper()
	_, laneID, _ = gatedLane(t, db, prefix, "") // no gate point of its own
	slots := laneSlots(t, db, laneID)
	return laneID, slots[0], slots[1]
}

// TestQuestionSet_PlainEntryDoesNotAskOccupancy was deleted: the plain path asks it.

// TestQuestionSet_PlainEntryDoesNotAskReachability holds skipsForPlainEntry's
// reachability skip: the order's source bin sits behind another and the plain
// path admits anyway. A held-bin order (dispatchHeldBin) never calls the
// finder, so nothing asks whether its bin is buried; the skip records that gap.
//
// MUTATION: delete `reachability: true` from skipsForPlainEntry; this fails
// with lane-target-buried.
func TestQuestionSet_PlainEntryDoesNotAskReachability(t *testing.T) {
	t.Parallel()
	testdb.DisableWedgeSweep(t, "the order row is an argument to AcquireLanesForOrder, not a sourcing scenario")
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	_, shallow, deep := noneLaneWithTwoSlots(t, db, "QS-PLAIN-REACH")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	line, err := db.GetNodeByDotName(sd.LineNode.Name)
	if err != nil {
		t.Fatalf("resolve line node: %v", err)
	}

	// A bin in the mouth slot buries the one the order wants.
	testdb.CreateBinAtNode(t, db, "DEFAULT", shallow.ID, "QS-PLAIN-BLOCKER")
	wanted := testdb.CreateBinAtNode(t, db, "DEFAULT", deep.ID, "QS-PLAIN-WANTED")

	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "qs-plain-reach"
		o.StationUID = "line-1"
		o.SourceNode = deep.Name
		o.HoldFromBirth(wanted.ID)
	})

	admitted, cause, _, err := d.AcquireLanesForOrder(order, deep, line, EntryFreshBin)
	if err != nil {
		t.Fatalf("AcquireLanesForOrder: %v", err)
	}
	if !admitted {
		t.Fatalf("the plain entry path refused on %q for a buried source. It has never asked that "+
			"question — the audit table in admission.go records the cell as empty and names it an "+
			"owner decision. A refactor must not close it", cause)
	}
}

// TestQuestionSet_PlainEntryStillAsksTheDig is the positive half: a plain
// retrieve is refused with CauseLaneHeldDig at a lane another reshuffle owns.
// lane_dig_read_test.go covers the same; it is here so skipsForPlainEntry's
// three arms read as one set, two skipped and one asked.
func TestQuestionSet_PlainEntryStillAsksTheDig(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	laneID, shallow, _ := noneLaneWithTwoSlots(t, db, "QS-PLAIN-DIG")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	line, err := db.GetNodeByDotName(sd.LineNode.Name)
	if err != nil {
		t.Fatalf("resolve line node: %v", err)
	}

	foreign := digHolder(t, db, "qs-plain-dig-foreign")
	if !d.laneLock.TryLock(laneID, foreign.ID) {
		t.Fatal("foreign dig could not take the lane")
	}

	order := admitOrder(t, db, "qs-plain-dig", shallow)
	admitted, cause, laneName, err := d.AcquireLanesForOrder(order, shallow, line, EntryFreshBin)
	if err != nil {
		t.Fatalf("AcquireLanesForOrder: %v", err)
	}
	// The source-lane hold meets the foreign dig's row.
	if admitted || cause != CauseLaneHeldDig {
		t.Fatalf("admitted=%v cause=%q, want refused with %q — a plain retrieve never walks into a "+
			"corridor another reshuffle owns", admitted, cause, CauseLaneHeldDig)
	}
	if laneName == "" {
		t.Error("no lane name on the refusal; the operator sentence names the contended lane, and " +
			"carrying it is why GateVerdict gained a lane field when digRefusalFor was folded in")
	}
}

// TestQuestionSet_GateStagedRetrieveAsksOccupancy holds that
// laneGateRetrieveCause asks occupancy: plain orders take occupancy rows, so a
// gate-staged retrieve that skipped it would be released into a lane another
// robot is placing in. The refusal has a releaser by construction: the order
// keeps dwelling at its gate point and the evaluator re-runs on every
// lane-clearing event (engine/wiring_lane_gate.go).
//
// MUTATION: add an `occupancy` skip to admissionSkips, honour it in admitLane
// and set it in laneGateRetrieveCause; the occupied lane admits.
func TestQuestionSet_GateStagedRetrieveAsksOccupancy(t *testing.T) {
	t.Parallel()
	testdb.DisableWedgeSweep(t, "the order row is an argument to AcquireLanesForOrder, not a sourcing scenario")
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	laneID, shallow, _ := noneLaneWithTwoSlots(t, db, "QS-RETR-OCC")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// The retrieve's own bin, in the mouth slot, with nothing in front: only the
	// occupancy read can refuse.
	wanted := testdb.CreateBinAtNode(t, db, "DEFAULT", shallow.ID, "QS-RETR-OCC-BIN")

	inside := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "qs-retr-occ-inside" })
	if _, err := reservations.AcquireOccupancy(db.DB, inside.ID, laneID); err != nil {
		t.Fatalf("acquire occupancy: %v", err)
	}

	retrieve := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "qs-retr-occ"
		o.StationUID = "line-1"
		o.SourceNode = shallow.Name
		o.HoldFromBirth(wanted.ID)
	})

	v, err := d.laneGateRetrieveCause(shallow, retrieve)
	if err != nil {
		t.Fatalf("laneGateRetrieveCause: %v", err)
	}
	if v.Admitted() || v.Cause() != CauseLaneOccupied {
		t.Fatalf("a gate-staged retrieve was released into a lane another order is inside "+
			"(admitted=%v cause=%q). The mouth gate cannot see that order — on `none` it holds no "+
			"mouth row — and it holds no dig either, so nothing else on this path refuses it",
			v.Admitted(), v.Cause())
	}
}

// TestQuestionSet_GateStagedRetrieveAsksDigAndReachability is the positive half
// of the same set: both questions the hand-written classifier asked, still
// asked, with the same two causes.
func TestQuestionSet_GateStagedRetrieveAsksDigAndReachability(t *testing.T) {
	t.Parallel()
	testdb.DisableWedgeSweep(t, "the order row is an argument to AcquireLanesForOrder, not a sourcing scenario")
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	laneID, shallow, deep := noneLaneWithTwoSlots(t, db, "QS-RETR-POS")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// Reachability: a bin in the mouth slot buries the one the retrieve wants.
	testdb.CreateBinAtNode(t, db, "DEFAULT", shallow.ID, "QS-RETR-BLOCKER")
	wanted := testdb.CreateBinAtNode(t, db, "DEFAULT", deep.ID, "QS-RETR-WANTED")

	buried := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "qs-retr-buried"
		o.StationUID = "line-1"
		o.SourceNode = deep.Name
		o.HoldFromBirth(wanted.ID)
	})

	v, err := d.laneGateRetrieveCause(deep, buried)
	if err != nil {
		t.Fatalf("laneGateRetrieveCause (buried): %v", err)
	}
	if v.Admitted() || v.Cause() != CauseLaneTargetBuried {
		t.Errorf("buried retrieve: admitted=%v cause=%q, want refused with %q",
			v.Admitted(), v.Cause(), CauseLaneTargetBuried)
	}

	// The dig arm, planted second so the burial arm above was read without it:
	// a dig excludes everything and would mask the reachability verdict.
	foreign := digHolder(t, db, "qs-retr-foreign-dig")
	if !d.laneLock.TryLock(laneID, foreign.ID) {
		t.Fatal("foreign dig could not take the lane")
	}
	v, err = d.laneGateRetrieveCause(deep, buried)
	if err != nil {
		t.Fatalf("laneGateRetrieveCause (dig): %v", err)
	}
	if v.Admitted() || v.Cause() != CauseLaneDigActive {
		t.Errorf("dig-held retrieve: admitted=%v cause=%q, want refused with %q — a dig excludes "+
			"everything and is asked before the burial",
			v.Admitted(), v.Cause(), CauseLaneDigActive)
	}
}

// TestQuestionSet_CompoundLegSkipsNothing holds the zero admissionSkips, which
// the compound advance passes (AdvanceCompoundOrder): it asks occupancy, so an
// occupied lane refuses the leg. admission_docker_test.go and
// compound_admission_docker_test.go cover the arms; this holds the default's
// direction, since a zero value that skipped would fail every forgetful
// caller open.
//
// MUTATION: invert the struct to an "asks" set (zero value asks nothing); the
// occupied lane admits.
func TestQuestionSet_CompoundLegSkipsNothing(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	laneID, shallow, _ := noneLaneWithTwoSlots(t, db, "QS-COMPOUND")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	inside := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "qs-compound-inside" }, asDispatched) // an occupant is dispatched
	if _, err := reservations.AcquireOccupancy(db.DB, inside.ID, laneID); err != nil {
		t.Fatalf("acquire occupancy: %v", err)
	}

	leg := admitOrder(t, db, "qs-compound-leg", shallow)
	// The zero skip set, spelled the way AdvanceCompoundOrder spells it: omitted.
	v, err := d.admit(admissionSituation{order: leg, sourceNode: shallow})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if v.Admitted() || v.Cause() != CauseLaneOccupied {
		t.Fatalf("a caller that omitted the skip set was ADMITTED into an occupied lane "+
			"(admitted=%v cause=%q). The zero value must ask everything: forgetting has to be the "+
			"safe direction, or a new lane-entry path fails open",
			v.Admitted(), v.Cause())
	}
}
