//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// admission_docker_test.go — the one decision, exercised arm by arm.
//
// admit has no production callers yet; step 5 moves the existing sites onto it
// one at a time. These tests are what those moves will be compared against, so
// each arm here states an answer a delegating site must keep giving.

// laneSlots returns a gated lane's slots, shallowest first.
func laneSlots(t *testing.T, db *store.DB, laneID int64) []*nodes.Node {
	t.Helper()
	slots, err := db.ListLaneSlots(laneID)
	if err != nil || len(slots) < 2 {
		t.Fatalf("list lane slots: %v (got %d, want >= 2)", err, len(slots))
	}
	return slots
}

// admitOrder makes a plain order sourcing from slot.
func admitOrder(t *testing.T, db *store.DB, uuid string, slot *nodes.Node, opts ...func(*orders.Order)) *orders.Order {
	t.Helper()
	return testdb.CreateOrder(t, db, append([]func(*orders.Order){func(o *orders.Order) {
		o.EdgeUUID = uuid
		o.StationUID = "line-1"
		o.SourceNode = slot.Name
	}}, opts...)...)
}

// asDispatched builds an order the fleet has: `dispatched`, naming its job
// (sg-<edge uuid>, so it runs after the option that sets the uuid). A hard hold
// (a bin or slot claim, a confirmed mouth or occupancy row) is a committed
// robot's: the holds-at-rest teardown forbids one on a waiting order, so a
// fixture whose point is the hold builds its holder here. A holder the test then
// runs the hand's own primitives on is not the fleet's yet: it rests with an ask
// (testdb.AskingFor).
func asDispatched(o *orders.Order) {
	o.Status, o.VendorOrderID = StatusDispatched, "sg-"+o.EdgeUUID
}

// TestAdmit_PhysicalChecksIgnoreTheEnforcementMode pins that admission's physical
// arms (dig, occupancy) refuse on a lane read as unmarked too: configuration
// selects who arbitrates mouth mode-sharing, not whether a corridor is
// single-file. The facts admission reads are written unconditionally
// (TakeLaneOccupancy resolves lanes with no mode check; both reshuffle planners
// take the dig lock without one), so gating the reads would leave rows written
// and never consulted. Every other admission test builds mouth-enforced lanes.
//
// MUTATION: return Admitted() early for a lane read as unmarked, ahead of
// admitLane's dig arm: this fires on both arms.
func TestAdmit_PhysicalChecksIgnoreTheEnforcementMode(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	_, laneID, s0 := gatedLane(t, db, "ADM-OFF", "") // enforcement unset → none
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	order := admitOrder(t, db, "adm-off", s0)

	// A foreign dig still excludes, on a lane Core does not arbitrate.
	stranger := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "adm-off-dig" })
	if err := reservations.AcquireLanes(db.DB, stranger.ID, reservations.ModeDig, "test", laneID); err != nil {
		t.Fatalf("plant a dig: %v", err)
	}
	v, err := d.admit(admissionSituation{order: order, sourceNode: s0})
	if err != nil {
		t.Fatalf("admit with a dig on an ungated lane: %v", err)
	}
	if v.Admitted() {
		t.Errorf("admitted into a lane another reshuffle is digging, because the group is not " +
			"mouth-enforced. Configuration chooses who arbitrates mouth mode-sharing; it does not " +
			"make a single-file corridor shareable")
	}
	if _, err := reservations.ReleaseLanesByOwner(db.DB, stranger.ID); err != nil {
		t.Fatalf("release the dig: %v", err)
	}

	// And so does an occupant.
	inside := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "adm-off-inside" }, asDispatched) // an occupant is dispatched
	if _, err := reservations.AcquireOccupancy(db.DB, inside.ID, laneID); err != nil {
		t.Fatalf("acquire occupancy: %v", err)
	}
	v, err = d.admit(admissionSituation{order: order, sourceNode: s0})
	if err != nil {
		t.Fatalf("admit with an occupant on an ungated lane: %v", err)
	}
	if v.Admitted() || v.Cause() != CauseLaneOccupied {
		t.Errorf("admitted=%v cause=%q into an occupied ungated lane, want refused with %q — "+
			"TakeLaneOccupancy writes that row without consulting the mode, so reading it behind a "+
			"mode check means writing a fact nothing ever reads",
			v.Admitted(), v.Cause(), CauseLaneOccupied)
	}
}

// TestAdmit_ForeignDigRefusesAndOwnDigDoesNot pins the exclusion arm and its
// exemption together, because either alone is misleading. A dig excludes every
// other order from the lane for the whole reshuffle but not its own legs: parking
// a leg behind its parent's dig deadlocks, since that dig clears only when the
// leg runs.
//
// MUTATION: delete the !d.ownsDig term from admitLane's dig arm: the own-leg arm fires with lane-dig-active.
func TestAdmit_ForeignDigRefusesAndOwnDigDoesNot(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	_, laneID, s0 := gatedLane(t, db, "ADM-DIG", "")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	digger := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "adm-dig-parent"
		o.Status = protocol.StatusReshuffling
	})
	// Tagged as an excavation: a demand's source hold is mode='dig' as well,
	// so the kind is read off reserved_by (reservations.IsExcavation) and an
	// untagged row reads as a source lock.
	if err := reservations.AcquireLanes(db.DB, digger.ID, reservations.ModeDig,
		reservations.ByExcavation, laneID); err != nil {
		t.Fatalf("acquire dig: %v", err)
	}

	// A stranger is kept out.
	stranger := admitOrder(t, db, "adm-dig-stranger", s0)
	v, err := d.admit(admissionSituation{order: stranger, sourceNode: s0})
	if err != nil {
		t.Fatalf("admit stranger: %v", err)
	}
	if v.Admitted() || v.Cause() != CauseLaneDigActive {
		t.Errorf("stranger: admitted=%v cause=%q, want refused with %q — a dig excludes everyone else "+
			"for the whole reshuffle", v.Admitted(), v.Cause(), CauseLaneDigActive)
	}

	// The digger's OWN leg is not.
	leg := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "adm-dig-leg"
		o.StationUID = "line-1"
		o.SourceNode = s0.Name
		o.OrderType = protocol.OrderTypeMove
		o.ParentOrderID = &digger.ID
	})
	v, err = d.admit(admissionSituation{order: leg, sourceNode: s0})
	if err != nil {
		t.Fatalf("admit own leg: %v", err)
	}
	if !v.Admitted() {
		t.Errorf("the dig's OWN leg was refused with %q. The lock exists to let this leg run; parking "+
			"it behind the lock deadlocks, because the lock only clears when the leg completes",
			v.Cause())
	}
}

// TestAdmit_OccupantRefusesAndSelfDoesNot pins Hold B, the per-leg presence row,
// and its self arm: admit is re-asked on every event for an order already inside
// its lane (the compound re-drive does that), so an order blocked by its own
// occupancy would refuse itself forever from its dispatch.
//
// MUTATION: drop the `occ != s.order.ID` term: the self arm fires with lane-occupied.
func TestAdmit_OccupantRefusesAndSelfDoesNot(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	_, laneID, s0 := gatedLane(t, db, "ADM-OCC", "")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	inside := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "adm-occ-inside" }, asDispatched) // an occupant is dispatched
	if _, err := reservations.AcquireOccupancy(db.DB, inside.ID, laneID); err != nil {
		t.Fatalf("acquire occupancy: %v", err)
	}

	newcomer := admitOrder(t, db, "adm-occ-newcomer", s0)
	v, err := d.admit(admissionSituation{order: newcomer, sourceNode: s0})
	if err != nil {
		t.Fatalf("admit newcomer: %v", err)
	}
	if v.Admitted() || v.Cause() != CauseLaneOccupied {
		t.Errorf("newcomer: admitted=%v cause=%q, want refused with %q — a robot is inside a "+
			"single-file lane", v.Admitted(), v.Cause(), CauseLaneOccupied)
	}

	// The order already inside is not blocked by itself. Its own row is the only
	// one left, so nothing else can be supplying the verdict.
	insideAgain := admitOrder(t, db, "adm-occ-inside-2", s0, asDispatched) // in flight, so dispatched
	if _, err := reservations.AcquireOccupancy(db.DB, insideAgain.ID, laneID); err != nil {
		t.Fatalf("acquire second occupancy: %v", err)
	}
	if err := reservations.ReleaseAllOccupancy(db.DB, inside.ID); err != nil {
		t.Fatalf("release first occupant: %v", err)
	}
	v, err = d.admit(admissionSituation{order: insideAgain, sourceNode: s0})
	if err != nil {
		t.Fatalf("admit self: %v", err)
	}
	if !v.Admitted() {
		t.Errorf("an order already inside refused ITSELF with %q — admit is re-asked on every event "+
			"for an in-flight order, so this would refuse forever from its own dispatch onward", v.Cause())
	}
}

// TestAdmit_BuriedRefusesAtThePickupEndOnly pins the reachability arm and its
// boundary: a buried source is admission's question (the bin cannot be reached),
// a buried destination is the placer's and the tiered-entry rules', and asking
// it here would reject stores that depth-ordering exists to sequence.
//
// MUTATION: drop the `if !isSource` early return so reachability runs at both
// ends: the destination arm fires with lane-target-buried and the source arm stays green.
func TestAdmit_BuriedRefusesAtThePickupEndOnly(t *testing.T) {
	t.Parallel()
	testdb.DisableWedgeSweep(t, "the order row is an argument to the admission gate, not a sourcing scenario")
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	_, laneID, _ := gatedLane(t, db, "ADM-BURIED", "")
	slots := laneSlots(t, db, laneID)
	shallow, deep := slots[0], slots[1]
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// A bin in the mouth slot buries the one behind it.
	testdb.CreateBinAtNode(t, db, "DEFAULT", shallow.ID, "ADM-BLOCKER")
	wanted := testdb.CreateBinAtNode(t, db, "DEFAULT", deep.ID, "ADM-WANTED")

	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "adm-buried"
		o.StationUID = "line-1"
		o.SourceNode = deep.Name
		o.HoldFromBirth(wanted.ID)
	})

	v, err := d.admit(admissionSituation{order: order, sourceNode: deep})
	if err != nil {
		t.Fatalf("admit buried source: %v", err)
	}
	if v.Admitted() || v.Cause() != CauseLaneTargetBuried {
		t.Errorf("buried SOURCE: admitted=%v cause=%q, want refused with %q — the bin sits behind "+
			"another and a robot sent for it cannot reach it",
			v.Admitted(), v.Cause(), CauseLaneTargetBuried)
	}

	// The same order, lane and buried bin, moved from the source field to the
	// destination field: the only difference between the two calls, so the
	// verdict changing is the isSource flag. A different order whose pickup is
	// outside the lane would leave the mutation green.
	v, err = d.admit(admissionSituation{order: order, destNode: deep})
	if err != nil {
		t.Fatalf("admit buried destination: %v", err)
	}
	if !v.Admitted() {
		t.Errorf("buried DESTINATION refused with %q. Where a store lands behind an occupied slot is "+
			"the placer's question and the ordering gate's, not admission's — refusing here would "+
			"reject stores that depth-ordering exists to sequence", v.Cause())
	}
}

// TestAdmit_UndeterminedIsNeverAdmitted pins that an undetermined answer refuses,
// which is why admission returns a struct rather than a bool. Two halves, since
// either alone is satisfiable by the wrong implementation:
//
//   - the type: a bare GateVerdict is not admitted (a `type verdict bool` fails here);
//   - a real undetermined path: an order whose pickup slot cannot be resolved,
//     reached through production code with everything upstream satisfied.
//
// MUTATION: return Admitted() alongside the error in admitLane's pickupSlotNow
// arm: the second half fires and the type half stays green.
func TestAdmit_UndeterminedIsNeverAdmitted(t *testing.T) {
	t.Parallel()

	// The type's own property — no database needed, and that is the point.
	var zero GateVerdict
	if zero.Admitted() {
		t.Fatal("the zero GateVerdict reports ADMITTED. Every undetermined arm returns this " +
			"value, so a caller that ignored the error would be told to proceed — the exact shape " +
			"this type exists to make unreachable")
	}

	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	_, _, s0 := gatedLane(t, db, "ADM-UNDET", "")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// No bin, and a source name that resolves to nothing: pickupSlotNow cannot
	// say which slot this order wants. Dig and occupancy are both clear, so this
	// is the first arm that can fail.
	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "adm-undetermined"
		o.StationUID = "line-1"
		o.SourceNode = "NO-SUCH-NODE-ADM"
	})

	v, err := d.admit(admissionSituation{order: order, sourceNode: s0})
	if err == nil {
		t.Fatal("an unresolvable pickup slot returned no error — the fixture no longer reaches the " +
			"arm under test, so this proves nothing about it")
	}
	if v.Admitted() {
		t.Errorf("admitted=%v alongside err=%v. An undetermined answer must never be an admission: "+
			"refusing costs a retry on the next event, and sending a robot into a lane whose state "+
			"could not be read costs a collision", v.Admitted(), err)
	}
}

// TestAdmit_NoOrderIsAnError: a situation with no order is a caller bug rather
// than a refusal with a cause — there is no order to park and no row to write a
// cause onto. Asserted so the arm cannot quietly become a silent admit.
func TestAdmit_NoOrderIsAnError(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	v, err := d.admit(admissionSituation{})
	if err == nil {
		t.Fatal("admit with no order returned a nil error")
	}
	if v.Admitted() {
		t.Error("admit with no order ADMITTED the move")
	}
}

// TestAdmit_GatedCallerIsAdmittedPastAForeignDig pins that admitLane decides a
// declaring caller's entry (entryWhenGated) before it reads the dig: the
// caller's create stops at the wait point, so the dig is the gate's question.
// The fixture is a lane under a foreign excavation, asked twice by one order:
// with the flag it is admitted, without it the dig arm refuses it, which shows
// the fixture reaches that arm.
//
// Scar: entryWhenGated once deferred only occupancy. The dig arm ran first, so
// a gated order whose lane was being dug was parked whole at dispatch, its
// pre-lane work never sent, and was asked again at the gate anyway.
func TestAdmit_GatedCallerIsAdmittedPastAForeignDig(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	testdb.SetupStandardData(t, db)
	_, laneID, s0 := gatedLane(t, db, "ADM-GDIG", "")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	digger := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "adm-gdig-parent"
		o.Status = protocol.StatusReshuffling
	})
	if err := reservations.AcquireLanes(db.DB, digger.ID, reservations.ModeDig,
		reservations.ByExcavation, laneID); err != nil {
		t.Fatalf("acquire dig: %v", err)
	}
	order := admitOrder(t, db, "adm-gdig-gated", s0)

	v, err := d.admit(admissionSituation{order: order, sourceNode: s0})
	if err != nil {
		t.Fatalf("admit without the flag: %v", err)
	}
	if v.Admitted() || v.Cause() != CauseLaneDigActive {
		t.Fatalf("fixture: without entryWhenGated admitted=%v cause=%q, want refused with %q",
			v.Admitted(), v.Cause(), CauseLaneDigActive)
	}

	v, err = d.admit(admissionSituation{order: order, sourceNode: s0,
		skip: admissionSkips{entryWhenGated: true}})
	if err != nil {
		t.Fatalf("admit with the flag: %v", err)
	}
	if !v.Admitted() {
		t.Errorf("a caller whose create stops at the wait point was refused with %q. The dig is "+
			"the gate's question at the tail append; refusing here parks the order before its "+
			"pre-lane work", v.Cause())
	}
}

// TestAdmit_PickupElsewhereIsARefusalNotAnError pins admitLane's reachability
// arm on a definite answer: when the order's bin is not in the lane it is
// entering, admission refuses with gate-pickup-elsewhere and no error. The
// fixture is TestPickupSlot_BinElsewhereIsARefusalNotAnError's: the order's
// cart row names a bin standing outside the lane, and nothing else is in the
// way, so the reachability arm is the first that can answer.
//
// Scar: this arm once passed the bare error up. The evaluator logged and
// skipped, the order carried no cause and was never proposed a heal dig, and
// one order sat ten hours holding a bin, a robot and a lane.
func TestAdmit_PickupElsewhereIsARefusalNotAnError(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	_, _, w, _, bp := clearLaneFixture(t, db, "ADMELSE")
	away := lineNode(t, db, "ADMELSE-AWAY")
	gone := createTestBinAtNode(t, db, bp.Code, away.ID, "BIN-ADMELSE-GONE")
	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.Status = "staged"
		o.SourceNode = w[0].Name
	})
	testdb.SeedCartRow(t, db, order.ID, gone.ID, 0, 1)
	order, err := db.GetOrder(order.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}

	v, err := d.admit(admissionSituation{order: order, sourceNode: w[0]})
	if err != nil {
		t.Fatalf("admit returned an error for a bin that is definitely elsewhere: %v. An error "+
			"leaves the order with no cause, so the evaluator can only log and skip it", err)
	}
	if v.Admitted() || v.Cause() != CauseGatePickupElsewhere {
		t.Errorf("admitted=%v cause=%q, want refused with %q", v.Admitted(), v.Cause(),
			CauseGatePickupElsewhere)
	}
}
