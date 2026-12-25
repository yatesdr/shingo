//go:build docker

package dispatch

// Characterization tests for complex_dispatch.go's HandleComplexOrderRequest and
// DispatchPreparedComplex: the early-return, fail and queue-reason branches, pinned
// as current behaviour so a move of the bodies cannot drop or reorder a guard. Not
// design intent. Covered elsewhere and not duplicated: skip (no_source_bin,
// TestPhase0_DispositionTriad_NoSourceBin_Complex); swap-hold (waiting_for_partner,
// TestPairRule_AwaitingPartnerParksThenGoesWhenThePartnerLands,
// swap_sibling_link_test.go); reserve-holding (complex_reserve_test.go); the
// happy-path claim and dispatch (complex_dispatch_path_test.go).

import (
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// ── HandleComplexOrderRequest: intake rejects (no order row created) ──────────

// TestChar_HandleComplexOrderRequest_EmptySteps_RejectsAtIntake pins the
// zero-steps guard (complex_intake.go, HandleComplexOrderRequest): an intake
// with no steps is rejected synchronously with invalid_steps and NO order row is
// created — waiting cannot fix an empty request.
func TestChar_HandleComplexOrderRequest_EmptySteps_RejectsAtIntake(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	testdb.SetupTestData(t, db)
	d, emitter := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
		OrderUUID:   "char-empty-steps",
		PayloadCode: "PART-A",
		Steps:       nil,
	})

	if _, err := db.GetOrderByUUID("char-empty-steps"); err == nil {
		t.Fatal("empty-steps intake created an order row; want none (rejected before CreateOrder)")
	}
	if len(emitter.received) != 0 {
		t.Errorf("received events = %d, want 0 (rejected before order creation)", len(emitter.received))
	}
}

// TestChar_HandleComplexOrderRequest_UnresolvableNode_RejectsAtIntake pins the
// structural/fatal resolution branch (complex_intake.go,
// HandleComplexOrderRequest's default case): a pickup that names a node Core
// does not have resolves to ResolutionFatal, which terminal-rejects at intake
// (resolution_failed) with NO order row — unlike a capacity-shaped failure, an
// unknown node is not fixable by waiting and must not create a queued row that
// replays forever.
func TestChar_HandleComplexOrderRequest_UnresolvableNode_RejectsAtIntake(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	testdb.SetupTestData(t, db)
	d, emitter := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
		OrderUUID:   "char-bad-node",
		PayloadCode: "PART-A",
		Steps: []protocol.ComplexOrderStep{
			{Action: protocol.ActionPickup, Node: "NODE-DOES-NOT-EXIST"},
			{Action: protocol.ActionDropoff, Node: "ALSO-MISSING"},
		},
	})

	if _, err := db.GetOrderByUUID("char-bad-node"); err == nil {
		t.Fatal("unresolvable-node intake created an order row; want none (structural reject)")
	}
	if len(emitter.received) != 0 {
		t.Errorf("received events = %d, want 0 (structural resolution failure rejects before order creation)", len(emitter.received))
	}
}

// TestComplexIntake_RefusesAPayloadCoreDoesNotHave pins that complex intake, like
// the wire door, refuses an order naming a payload Core does not have: no row, no
// announcement and no ACK. Accepted, it would sit queued for material that cannot
// arrive, with the Edge told yes.
func TestComplexIntake_RefusesAPayloadCoreDoesNotHave(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, _ := testdb.SetupTestData(t, db)
	d, emitter := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
		OrderUUID:   "complex-unknown-payload",
		PayloadCode: "PART-THAT-DOES-NOT-EXIST",
		Steps: []protocol.ComplexOrderStep{
			{Action: protocol.ActionDropoff, Node: lineNode.Name},
			{Action: protocol.ActionWait},
			{Action: protocol.ActionPickup, Node: lineNode.Name},
		},
	})

	if _, err := db.GetOrderByUUID("complex-unknown-payload"); err == nil {
		t.Error("an order naming a payload Core does not have was written to the table; it will wait for material that cannot arrive")
	}
	if len(emitter.received) != 0 {
		t.Errorf("received events = %d, want 0", len(emitter.received))
	}
}

// TestComplexIntake_RefusesASetDownThatNamesNoNode pins that a dropoff with no node
// is refused at intake, naming its step, with no row written: nothing in Core fills
// one, so the create, or the release that appends it, would send the fleet a
// set-down with no location. The Edge's /api/orders/complex posted by hand with no
// wait is the one door that can still send one (Core's test-orders page refuses
// the blank itself, www buildPageSwap).
func TestComplexIntake_RefusesASetDownThatNamesNoNode(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	storage, line, bp := testdb.SetupTestData(t, db)
	in, out := prNode(t, db, "NONODE-IN-STAGE"), prNode(t, db, "NONODE-OUT-STAGE")
	for _, c := range []struct {
		name, uuid, want string
		steps            []protocol.ComplexOrderStep
	}{
		{name: "a 1-Robot leg, outgoing blank (the test-orders page's before 2026-11-28)", uuid: "nonode-single-robot",
			want: "step 10 of 10 sets the bin down but names no node",
			steps: []protocol.ComplexOrderStep{prPick(storage.Name), prDropExcl(in.Name), prDrop(line.Name),
				{Action: protocol.ActionWait}, prPick(line.Name), prDropExcl(out.Name), prPick(in.Name),
				prDrop(line.Name), prPick(out.Name), {Action: protocol.ActionDropoff}}},
		{name: "the Edge's complex-order API by hand, no wait", uuid: "nonode-hand-post",
			want:  "step 2 of 2 sets the bin down but names no node",
			steps: []protocol.ComplexOrderStep{prPick(storage.Name), {Action: protocol.ActionDropoff}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, emitter := newTestDispatcher(t, db, testdb.NewTrackingBackend())
			env := testEnvelope()
			env.ID = "env-" + c.uuid
			refusals := d.RefusalsFor(env, func() {
				d.HandleComplexOrderRequest(env, &protocol.ComplexOrderRequest{OrderUUID: c.uuid,
					PayloadCode: bp.Code, Quantity: 1, Steps: c.steps})
			})
			if o, err := db.GetOrderByUUID(c.uuid); err == nil && o != nil {
				t.Fatalf("a set-down naming no node was written as order %d (%s, delivery %q); the fleet is sent "+
					"a set-down with no location", o.ID, o.Status, o.DeliveryNode)
			}
			if len(refusals) != 1 || refusals[0].ErrorCode != "invalid_steps" ||
				!strings.Contains(refusals[0].Detail, c.want) {
				t.Errorf("refusals = %+v, want one invalid_steps saying %q", refusals, c.want)
			}
			if len(emitter.received) != 0 {
				t.Errorf("received events = %d, want 0", len(emitter.received))
			}
		})
	}
}

// TestComplexIntake_RefusesALiftThatNamesNoPlace pins that a lift with neither a
// node nor a bin is refused at intake, naming its step, with no row written, though
// a bin of its part stands in the plant: a line draws from its own source, never
// from wherever its part is. A station whose save did not ask for the source sends
// one. A lift that names its bin goes to where that bin stands.
//
// Scar: with an earlier step's group full, the order was stored with the lift as
// sent, which no later pass reads.
func TestComplexIntake_RefusesALiftThatNamesNoPlace(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	storage, line, bp := testdb.SetupTestData(t, db)
	bin := testdb.CreateBinAtNode(t, db, bp.Code, storage.ID, "BIN-NOPLACE")
	ngrp, err := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
	testutil.MustNoErr(t, err, "the group type")
	full := &nodes.Node{Name: "NOPLACE-FULL", IsSynthetic: true, Enabled: true, NodeTypeID: &ngrp.ID}
	testutil.MustNoErr(t, db.CreateNode(full), "a group")
	slot := &nodes.Node{Name: "NOPLACE-FULL-S1", Enabled: true, ParentID: &full.ID}
	testutil.MustNoErr(t, db.CreateNode(slot), "its one slot")
	testdb.CreateBinAtNode(t, db, bp.Code, slot.ID, "BIN-NOPLACE-FULL")
	const says = "lifts a bin but names no place to find it: check the line's inbound source"
	for _, c := range []struct {
		name, uuid, want string
		steps            []protocol.ComplexOrderStep
	}{
		{name: "a full of the part", uuid: "noplace-full", want: "step 1 of 2 " + says,
			steps: []protocol.ComplexOrderStep{{Action: protocol.ActionPickup}, prDrop(line.Name)}},
		{name: "an empty for the part", uuid: "noplace-empty", want: "step 1 of 2 " + says,
			steps: []protocol.ComplexOrderStep{{Action: protocol.ActionPickup, Empty: true}, prDrop(line.Name)}},
		{name: "after a set-down in a full group", uuid: "noplace-after-full", want: "step 3 of 4 " + says,
			steps: []protocol.ComplexOrderStep{prPick(line.Name), prDrop(full.Name), {Action: protocol.ActionPickup}, prDrop(line.Name)}},
		{name: "it names its bin", uuid: "noplace-names-bin",
			steps: []protocol.ComplexOrderStep{{Action: protocol.ActionPickup, BinID: bin.ID}, prDrop(line.Name)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, _ := newTestDispatcherWithResolver(t, db)
			env := testEnvelope()
			env.ID = "env-" + c.uuid
			refusals := d.RefusalsFor(env, func() {
				d.HandleComplexOrderRequest(env, &protocol.ComplexOrderRequest{OrderUUID: c.uuid,
					PayloadCode: bp.Code, Quantity: 1, Steps: c.steps})
			})
			o, err := db.GetOrderByUUID(c.uuid)
			if c.want == "" {
				testutil.MustNoErr(t, err, "the order")
			} else if err == nil && o != nil {
				t.Errorf("an order was written with the steps %s, want none", o.StepsJSON)
			}
			if c.want == "" {
				if len(refusals) != 0 {
					t.Errorf("refusals = %+v, want none", refusals)
				}
			} else if len(refusals) != 1 || refusals[0].ErrorCode != "invalid_steps" || refusals[0].Detail != c.want {
				t.Errorf("refusals = %+v, want one invalid_steps saying %q", refusals, c.want)
			}
		})
	}
}

// ── DispatchPreparedComplex: guard / fail / queue-reason branches ─────────────

// TestChar_DispatchPreparedComplex_NonAcquiringStatus_NoOp pins the entry guard
// (complex_dispatch.go, DispatchPreparedComplex): a non-acquiring order (already
// dispatched, or a parent mid-reshuffle) is a NO-OP that returns nil — never
// re-dispatched. The guard is defense-in-depth for any direct caller past the
// scanner's own gate.
func TestChar_DispatchPreparedComplex_NonAcquiringStatus_NoOp(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	testdb.SetupTestData(t, db)
	d, emitter := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	// In-memory order only: the guard returns before touching the DB.
	order := &orders.Order{
		EdgeUUID:   "char-nonacquiring",
		StationUID: "line-1",
		OrderType:  OrderTypeComplex,
		Status:     StatusDispatched, // not in the acquiring set {pending, queued}
		StepsJSON:  `[{"action":"pickup","node":"X"},{"action":"dropoff","node":"Y"}]`,
	}

	if err := d.DispatchPreparedComplex(order); err != nil {
		t.Fatalf("non-acquiring order should be a nil no-op, got err=%v", err)
	}
	if order.Status != StatusDispatched {
		t.Errorf("status = %q, want unchanged %q", order.Status, StatusDispatched)
	}
	if len(emitter.dispatched)+len(emitter.failed)+len(emitter.skipped) != 0 {
		t.Errorf("non-acquiring no-op emitted terminal events: dispatched=%d failed=%d skipped=%d",
			len(emitter.dispatched), len(emitter.failed), len(emitter.skipped))
	}
}

// TestChar_DispatchPreparedComplex_InvalidStoredSteps_Fails pins the stored-steps
// parse guard (complex_dispatch.go, prepareComplexSteps) — and, through it,
// failOrderInternal: unparseable StepsJSON routes to a terminal fail with
// invalid_steps and an EmitOrderFailed, and the error is returned to the scanner
// verbatim.
func TestChar_DispatchPreparedComplex_InvalidStoredSteps_Fails(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	testdb.SetupTestData(t, db)
	d, emitter := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	order := &orders.Order{
		EdgeUUID:   "char-bad-json",
		StationUID: "line-1",
		OrderType:  OrderTypeComplex,
		Status:     StatusQueued,
		Quantity:   1,
		StepsJSON:  `{ this is not valid json`,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order with bad steps json")

	err := d.DispatchPreparedComplex(order)
	if err == nil {
		t.Fatal("invalid stored steps must return a non-nil error")
	}
	// A terminal fail emits EmitOrderFailed exactly once: the lifecycle
	// transition's fireFailed hook (lifecycle.go) is the authoritative emit, and
	// failOrderInternal's own emit fires only when the transition errored.
	if len(emitter.failed) != 1 {
		t.Fatalf("failed events = %d, want 1 (single authoritative fireFailed emit)", len(emitter.failed))
	}
	for i, f := range emitter.failed {
		if f.errorCode != "invalid_steps" {
			t.Errorf("failed[%d] code = %q, want %q", i, f.errorCode, "invalid_steps")
		}
	}
	got, gerr := db.GetOrder(order.ID)
	testutil.MustNoErr(t, gerr, "re-read order")
	if got.Status != StatusFailed {
		t.Errorf("order status = %q, want %q", got.Status, StatusFailed)
	}
}

// TestChar_FailOrderInternal_ARefusedFailTellsTheEdgeNothing: when lifecycle.Fail
// refuses the transition (the order already finished, or another writer moved
// it first), the order's own transition told the Edge what happened; a fallback
// emit here would tell it "failed" for an order that confirmed or was
// cancelled. Converted (plant-ready R1.3, F1): it pinned the fallback firing on
// a refused transition. The fallback stays for a write error, which is the case
// it was for.
func TestChar_FailOrderInternal_ARefusedFailTellsTheEdgeNothing(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	testdb.SetupTestData(t, db)
	for _, st := range []protocol.Status{StatusConfirmed, StatusCancelled, StatusFailed} {
		d, emitter := newTestDispatcher(t, db, testdb.NewTrackingBackend())
		// In-memory order only: Fail's IsTerminal guard returns before touching the DB.
		order := &orders.Order{EdgeUUID: "char-fail-refused-" + string(st), StationUID: "line-1", OrderType: OrderTypeComplex, Status: st}
		d.failOrderInternal(order, "invalid_steps", "a refused fail")
		if len(emitter.failed) != 0 {
			t.Errorf("%s order: failed events = %d, want 0 (the Edge is not told an order failed that %s)", st, len(emitter.failed), st)
		}
	}
}

// TestChar_SkipOrderInternal_ARefusedSkipTellsTheEdgeNothing mirrors the fail
// case: a refused skip tells the Edge nothing. Converted with it (F1).
func TestChar_SkipOrderInternal_ARefusedSkipTellsTheEdgeNothing(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	testdb.SetupTestData(t, db)
	for _, st := range []protocol.Status{StatusConfirmed, StatusCancelled, StatusSkipped} {
		d, emitter := newTestDispatcher(t, db, testdb.NewTrackingBackend())
		order := &orders.Order{EdgeUUID: "char-skip-refused-" + string(st), StationUID: "line-1", OrderType: OrderTypeComplex, Status: st}
		d.skipOrderInternal(order, "no_source_bin", "a refused skip")
		if len(emitter.skipped) != 0 {
			t.Errorf("%s order: skipped events = %d, want 0", st, len(emitter.skipped))
		}
	}
}

// TestC2bPin_AComplexOrderTheFleetRefusesRequeues pins that a fully sourceable
// complex order (bin present, claim succeeds) the fleet refuses is a blip, not a
// failure: it goes through DemoteAfterFleetRefusal (`dispatched → queued` under
// fleet_unavailable, holding nothing) and the next pass re-dispatches it. A
// terminal fleet_failed would, for a pair leg, have the engine cancel its partner.
func TestC2bPin_AComplexOrderTheFleetRefusesRequeues(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	storageNode, lineNode, bp := testdb.SetupTestData(t, db)
	// Failing backend: everything before CreateOrder (reserve/confirm/claim) is
	// DB-only and succeeds; the fleet CreateOrder call is the failure point.
	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	testdb.CreateBinAtNode(t, db, bp.Code, storageNode.ID, "BIN-FLEET-FAIL")

	order := &orders.Order{
		EdgeUUID:     "char-fleet-fail",
		StationUID:   "line-1",
		OrderType:    OrderTypeComplex,
		Status:       StatusQueued,
		Quantity:     1,
		PayloadCode:  bp.Code,
		SourceNode:   storageNode.Name,
		DeliveryNode: lineNode.Name, // LINE dropoff: not a concrete storage slot, no slot gate
		ProcessNode:  storageNode.Name,
		StepsJSON: `[{"action":"pickup","node":"` + storageNode.Name + `"},` +
			`{"action":"dropoff","node":"` + lineNode.Name + `"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")

	if err := d.DispatchPreparedComplex(order); err == nil {
		t.Fatal("fleet CreateOrder failure must return a non-nil error")
	}
	after, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload the refused order")
	var violations []string
	for _, f := range emitter.failed {
		violations = append(violations, fmt.Sprintf("order %d failed as %s on a fleet refusal", f.orderID, f.errorCode))
	}
	if after.Status != StatusQueued || after.QueueCause != string(CauseFleetRefusedCreate) {
		violations = append(violations, fmt.Sprintf("order %d is %s under %q, want %s under %q",
			after.ID, after.Status, after.QueueCause, StatusQueued, CauseFleetRefusedCreate))
	}
	violations = append(violations, testdb.HoldsAtRest(t, db)...)
	if len(violations) != 0 {
		t.Fatalf("a complex fleet refusal did not wait like every other order: %v", violations)
	}
}

// TestChar_DispatchPreparedComplex_ContendedConcreteSlot_QueuesWaitingForSlot
// pins the slot-reserve-incomplete branch (complex_dispatch.go,
// reserveComplexDestination) — the reservation-native slot guard (the
// split-brain fix): when a concrete storage
// dropoff slot is already reserved by another order, this order does NOT
// hard-grab or dispatch; it parks with queue_code=waiting_for_slot (cause
// slot-reserve) and returns an error so the scanner replays it on the next
// slot-vacancy tick.
func TestChar_DispatchPreparedComplex_ContendedConcreteSlot_QueuesWaitingForSlot(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	srcNode, _, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	// A concrete storage slot: a direct child of an NGRP (the storageDropoffOf
	// role gate). No bin sits on it and no order is inbound to it, so the capacity
	// gate (614) passes and control reaches the slot RESERVE (637).
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "NGRP type")
	grp := &nodes.Node{Name: "CHAR-SLOT-NGRP", Enabled: true, IsSynthetic: true, NodeTypeID: &grpType.ID}
	testutil.MustNoErr(t, db.CreateNode(grp), "create NGRP")
	slot := &nodes.Node{Name: "CHAR-SLOT-S1", Enabled: true, ParentID: &grp.ID}
	testutil.MustNoErr(t, db.CreateNode(slot), "create slot")

	// Another order already holds the slot reservation (soft — the reservation-
	// native stand-in for "it got there first"). Give it a delivery node OTHER than
	// the slot so it never counts as inbound to the slot.
	other := &orders.Order{EdgeUUID: "char-slot-other", StationUID: "line-1",
		OrderType: OrderTypeComplex, Status: StatusPending, Quantity: 1}
	testutil.MustNoErr(t, db.CreateOrder(other), "create contending order")
	testutil.MustNoErr(t, db.ReserveSlot(slot.ID, other.ID), "other reserves the slot")

	// This order's supply pickup has a real bin (so supply-widening resolves Found
	// and control reaches the slot leg rather than parking on material), and its
	// dropoff is the contended slot.
	testdb.CreateBinAtNode(t, db, bp.Code, srcNode.ID, "BIN-SLOT-CONTEND")
	order := &orders.Order{
		EdgeUUID:     "char-slot-contend",
		StationUID:   "line-1",
		OrderType:    OrderTypeComplex,
		Status:       StatusQueued,
		Quantity:     1,
		PayloadCode:  bp.Code,
		SourceNode:   srcNode.Name,
		DeliveryNode: slot.Name,
		ProcessNode:  srcNode.Name,
		StepsJSON: `[{"action":"pickup","node":"` + srcNode.Name + `"},` +
			`{"action":"dropoff","node":"` + slot.Name + `"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(order), "create order")
	order, _ = db.GetOrder(order.ID)

	if err := d.DispatchPreparedComplex(order); err == nil {
		t.Fatal("order should requeue on the contended slot (non-nil error), not dispatch")
	}

	got, gerr := db.GetOrder(order.ID)
	testutil.MustNoErr(t, gerr, "re-read order")
	if got.QueueCode != string(protocol.QueueWaitingForSlot) {
		t.Errorf("queue_code = %q, want %q (parked on the contended slot)",
			got.QueueCode, string(protocol.QueueWaitingForSlot))
	}
	if got.Status != StatusQueued {
		t.Errorf("status = %q, want queued (requeued to retry)", got.Status)
	}
}
