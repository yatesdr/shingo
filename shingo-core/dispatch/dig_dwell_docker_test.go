//go:build docker

package dispatch

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// dig_dwell_docker_test.go — the outbound dwell, end to end. A dig leg
// dispatches unsealed with no destination, comes to the shallowest slot of the
// lane it digs (or stays put if it is already there), and Core chooses where the
// blocker goes at release and appends the tail.
//
// Fixtures release through the production triggers (EvaluateWaitLaneForStagedOrder,
// EvaluateLaneReleases, the dig release), not the resolver, because a test that
// reaches a state production cannot is testing something else. The no-return
// pair (TestNoReturnToADugLane_TheAssertionFires) is the named exception.

// setupDwellGroup builds an unmarked group:
//
//	DW-GRP
//	├── DW-DUG   depth 3: S1 · S2 · S3        <- the dig happens here
//	├── DW-SIB   depth 2: S1 · S2             <- sibling lane, the shuffle pool
//	└── DW-PARK  (a direct child of the group)
//
// No lane carries a gate point: the always-shallowest dwell needs no mark, and
// the waiting position is a real Core node rather than a map-point property.
func setupDwellGroup(t *testing.T, db *store.DB, prefix string, sibDepth int, withPark bool) (grp, dug, sib, park *nodes.Node, dugSlots, sibSlots []*nodes.Node, bp *payloads.Payload) {
	t.Helper()
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "db.GetNodeTypeByCode(\"NGRP\")")
	lanType, err := db.GetNodeTypeByCode("LANE")
	testutil.MustNoErr(t, err, "db.GetNodeTypeByCode(\"LANE\")")

	bp = &payloads.Payload{Code: prefix + "-P"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload")

	grp = &nodes.Node{Name: prefix + "-GRP", NodeTypeID: &grpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")

	mkLane := func(name string, depth int) (*nodes.Node, []*nodes.Node) {
		testdb.MarkGroup(t, db, grp.ID)
		lane := &nodes.Node{Name: name, NodeTypeID: &lanType.ID, ParentID: &grp.ID, Enabled: true, IsSynthetic: true}
		testutil.MustNoErr(t, db.CreateNode(lane), "create "+name)
		var slots []*nodes.Node
		for i := 1; i <= depth; i++ {
			at := i
			s := &nodes.Node{Name: fmt.Sprintf("%s-S%d", name, i), ParentID: &lane.ID, Enabled: true, Depth: &at}
			testutil.MustNoErr(t, db.CreateNode(s), "create slot")
			slots = append(slots, s)
		}
		reloaded, err := db.GetNode(lane.ID)
		testutil.MustNoErr(t, err, "db.GetNode(lane.ID)")
		return reloaded, slots
	}
	dug, dugSlots = mkLane(prefix+"-DUG", 3)
	if sibDepth > 0 {
		sib, sibSlots = mkLane(prefix+"-SIB", sibDepth)
	}
	if withPark {
		park = &nodes.Node{Name: prefix + "-PARK", ParentID: &grp.ID, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(park), "create parking")
	}
	grpRaw, err := db.GetNode(grp.ID)
	grp = testutil.Must(t, grpRaw, err, "db.GetNode(grp.ID)")
	return grp, dug, sib, park, dugSlots, sibSlots, bp
}

// liftBin models the lift: the bin leaves its slot for the transit node, then
// the lane-gate handler runs on that event.
//
// Both halves matter. The handler decides whether a bin entering transit is a
// robot leaving or a dweller that lifted and stayed, and both the occupancy hold
// and flip 2 read the bin's position to answer it; a bin still in its slot while
// the event says transit is a state production cannot produce.
func liftBin(t *testing.T, db *store.DB, d *Dispatcher, leg *orders.Order, from, transit *nodes.Node) {
	t.Helper()
	if testdb.OnlyCart(t, leg) == nil {
		t.Fatalf("leg %d carries no bin to lift", leg.ID)
	}
	testutil.MustNoErr(t, db.MoveBinToTransit(*testdb.OnlyCart(t, leg), transit.ID), "lift the blocker into transit")
	d.HandleTransitForLaneGate(leg.ID, from.ID)
}

// transitNode makes the synthetic node a lifted bin lives at while a robot is
// carrying it.
func transitNode(t *testing.T, db *store.DB, name string) *nodes.Node {
	t.Helper()
	n := &nodes.Node{Name: name, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(n), "create the transit node")
	return n
}

// planDigFor buries a target behind blockers and plans the dig, returning the
// demand and its legs in sequence order.
func planDigFor(t *testing.T, db *store.DB, d *Dispatcher, bp *payloads.Payload, lane *nodes.Node,
	targetSlot *nodes.Node, target *orders.Order) []*orders.Order {
	t.Helper()
	_, pe := d.planner.planBuriedReshuffle(target, &BuriedError{
		Bin: mustBinAt(t, db, targetSlot), Slot: targetSlot, LaneID: lane.ID})
	if pe != nil {
		t.Fatalf("the dig must plan: %s: %s", pe.Code, pe.Detail)
	}
	_ = bp
	return legsOf(t, db, target.ID)
}

func mustBinAt(t *testing.T, db *store.DB, slot *nodes.Node) *bins.Bin {
	t.Helper()
	list, err := db.ListBinsByNode(slot.ID)
	testutil.MustNoErr(t, err, "list bins at "+slot.Name)
	if len(list) == 0 {
		t.Fatalf("no bin at %s — the fixture is wrong", slot.Name)
	}
	return list[0]
}

// planOf returns a leg's steps_json parsed.
func planOf(t *testing.T, db *store.DB, legID int64) []resolvedStep {
	t.Helper()
	leg, err := db.GetOrder(legID)
	testutil.MustNoErr(t, err, "reload the leg")
	var steps []resolvedStep
	testutil.MustNoErr(t, json.Unmarshal([]byte(leg.StepsJSON), &steps), "parse the leg's plan")
	return steps
}

// TestDwell_LiftsAndWaitsAtTheShallowestSlot pins the shape. A dig at depth 3
// emits blockers at S1 and S2. Leg 1 lifts the S1 blocker, already at the
// shallowest slot, and does not move; leg 2 lifts from S2 and comes forward to
// S1. Neither leg names a destination, and each one's wait names the dug lane, a
// real lane with an evaluator, a floor, a cause vocabulary and a tripwire.
//
// MUTATION: make dwellSlotFor return the leg's own pickup slot instead of the
// lane's shallowest. Leg 2 then waits at S2 with S1 empty in front of it and the
// depth assertion fires: the robot holds the corridor deeper than it needs to.
func TestDwell_LiftsAndWaitsAtTheShallowestSlot(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, dug, _, _, dugSlots, _, bp := setupDwellGroup(t, db, "DWSHAL", 2, true)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWSHAL-BLK1")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWSHAL-BLK2")
	createTestBinAtNode(t, db, bp.Code, dugSlots[2].ID, "DWSHAL-TGT")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwshal"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWSHAL-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[2], demand)
	if len(legs) != 3 {
		t.Fatalf("the dig has %d leg(s), want two unburies and a retrieve", len(legs))
	}

	// ── LEG 1: LIFTS AT DEPTH 1 AND DOES NOT MOVE ────────────────────────────
	steps := afterEntryWait(t, planOf(t, db, legs[0].ID), dug.ID)
	if len(steps) != 2 {
		t.Fatalf("leg 1's plan is %d step(s) (%+v), want [pickup, wait] — an unsealed dwell", len(steps), steps)
	}
	if steps[0].Action != protocol.ActionPickup || steps[0].Node != dugSlots[0].Name {
		t.Fatalf("leg 1 picks %s at %q, want a pickup at the shallowest blocker %s",
			steps[0].Action, steps[0].Node, dugSlots[0].Name)
	}
	if steps[1].Action != protocol.ActionWait || steps[1].WaitKind != WaitKindLane {
		t.Fatalf("leg 1's second step is %s/%q, want a LANE wait", steps[1].Action, steps[1].WaitKind)
	}
	if steps[1].WaitLane != dug.ID {
		t.Fatalf("leg 1's wait names lane %d, want the DUG lane %d. A wait naming no lane — or the wrong "+
			"one — is invisible to every evaluator and to the 60-second floor with no timer to "+
			"end it: unbounded, unreleasable and silent, with a bin in the gripper",
			steps[1].WaitLane, dug.ID)
	}
	if steps[1].Node != dugSlots[0].Name {
		t.Errorf("leg 1 waits at %q, want %s — it lifted the shallowest blocker, so it is ALREADY at the "+
			"shallowest slot and must not move at all", steps[1].Node, dugSlots[0].Name)
	}
	if legs[0].DeliveryNode != "" {
		t.Errorf("leg 1 was born aimed at %q — a dwelling leg names no destination, which is the "+
			"commitment the dwell exists to remove", legs[0].DeliveryNode)
	}

	// ── LEG 2: LIFTS AT DEPTH 2 AND COMES FORWARD TO DEPTH 1 ─────────────────
	// Run leg 1 out first so leg 2 is the one being dispatched.
	landLeg(t, d, db, legs[0])
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(demand.ID), "advance onto leg 2")

	steps = afterEntryWait(t, planOf(t, db, legs[1].ID), dug.ID)
	if len(steps) != 2 || steps[1].Action != protocol.ActionWait {
		t.Fatalf("leg 2's plan is %+v, want [pickup, wait]", steps)
	}
	if steps[0].Node != dugSlots[1].Name {
		t.Fatalf("leg 2 picks at %q, want the second blocker %s", steps[0].Node, dugSlots[1].Name)
	}
	if steps[1].Node != dugSlots[0].Name {
		t.Errorf("leg 2 waits at %q, want the lane's shallowest slot %s. Waiting there costs no new "+
			"motion — a robot that picked at depth 2 has to reverse out through depth 1 to leave the lane "+
			"at all, so it is a pause at a point it was already going to drive",
			steps[1].Node, dugSlots[0].Name)
	}
	if steps[1].WaitLane != dug.ID {
		t.Errorf("leg 2's wait names lane %d, want the dug lane %d", steps[1].WaitLane, dug.ID)
	}
}

// TestDwell_OpenDestinationReleasesOnArrival pins the cheap case: with somewhere
// to put the blocker, the release happens when the robot reports staged (one
// round trip, not a 60-second floor interval), and the leg leaves with a sealed
// tail aimed at the slot Core picked against fresh state.
//
// It calls the dispatcher's trigger directly, so it does not cover the staged arm
// of engine/wiring_vendor_status.go calling EvaluateWaitLaneForStagedOrder; the
// engine's compound suite (TestBuriedBin_ReshuffleViaEngine) drives that arm.
//
// MUTATION: make releaseDwellingDigLeg return a refusal unconditionally: the leg stands at its wait.
func TestDwell_OpenDestinationReleasesOnArrival(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, dug, _, park, dugSlots, _, bp := setupDwellGroup(t, db, "DWOPEN", 2, true)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWOPEN-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWOPEN-TGT")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwopen"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWOPEN-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)

	// It is dwelling: dispatched, unsealed, no destination.
	if legs[0].VendorOrderID == "" {
		t.Fatalf("the dig leg was never dispatched (queue_cause %q)", legs[0].QueueCause)
	}
	if legs[0].DeliveryNode != "" {
		t.Fatalf("the leg is already aimed at %q before the robot has arrived anywhere", legs[0].DeliveryNode)
	}

	// THE ARRIVAL. This is the production trigger, and the release is its effect.
	arriveAtDwell(t, db, d, legs[0])

	released, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload the leg after arrival")
	if released.DeliveryNode == "" {
		t.Fatalf("the leg is still dwelling (queue_cause %q) with the group's parking standing empty — "+
			"an open destination must release on arrival, not on the floor's next tick", released.QueueCause)
	}
	if released.DeliveryNode != park.Name {
		t.Errorf("the leg was released onto %q, want the free parking %s", released.DeliveryNode, park.Name)
	}
	if IsGateStaged(released) {
		t.Errorf("the leg is still gate-staged after its tail was appended (wait_index=%d) — the wait it "+
			"is parked at should be behind it now", released.WaitIndex)
	}
	// The tail is on the plan, not only on the column: the robot is driven from
	// steps_json, and a column moving without its step sends a robot to one
	// node while the plan says another.
	steps := afterEntryWait(t, planOf(t, db, legs[0].ID), dug.ID)
	if len(steps) != 3 || steps[2].Action != protocol.ActionDropoff || steps[2].Node != park.Name {
		t.Errorf("the leg's plan is %+v, want a dropoff at %s appended after the wait", steps, park.Name)
	}
}

// TestDwell_ATurnedAwayReleaseTakesNothing: a dwelling leg's release turned
// away because another releaser holds the leg at its wait takes nothing: no
// destination chosen, no slot claimed, no plan change, no occupancy row. The
// claim comes before the choice (waitClaim). Turned away at the append instead,
// it had bound a destination the other releaser's robot was not driving to.
func TestDwell_ATurnedAwayReleaseTakesNothing(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)
	_, dug, _, _, dugSlots, _, bp := setupDwellGroup(t, db, "DWINF", 2, false)
	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWINF-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWINF-TGT")
	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwinf"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWINF-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)
	leg, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload the leg")
	if !IsGateStaged(leg) || leg.DeliveryNode != "" {
		t.Fatalf("fixture: the leg must be dwelling with no destination; it is at wait %d aimed at %q",
			leg.WaitIndex, leg.DeliveryNode)
	}
	inFlight := appendKey{order: leg.ID, wait: leg.WaitIndex}
	d.appending.Store(inFlight, struct{}{})
	defer d.appending.Delete(inFlight)
	appends := len(backend.ReleaseCalls())
	before := releaseBooks(t, db, leg.ID)

	arriveAtDwell(t, db, d, legs[0])

	after, err := db.GetOrder(leg.ID)
	testutil.MustNoErr(t, err, "reload the leg after the pass")
	var red []string
	if n := len(backend.ReleaseCalls()) - appends; n != 0 {
		red = append(red, fmt.Sprintf("the pass sent %d appends while another releaser held the wait, want 0", n))
	}
	if books := releaseBooks(t, db, leg.ID); books != before {
		red = append(red, fmt.Sprintf("the turned-away pass wrote the leg's books:\nbefore %s\nafter  %s", before, books))
	}
	if after.QueueCause != "" {
		red = append(red, fmt.Sprintf("the turned-away pass wrote cause %q on the leg; nothing is owed by it", after.QueueCause))
	}
	if len(red) != 0 {
		t.Fatalf("a dwell release turned away by another releaser: %v", red)
	}
}

// TestDwell_ARefusedAppendIsRetriedOnTheNextPass: the fleet refuses a dwelling
// leg's tail once, after bindDwellTail has written the drop into the plan. The
// leg is still a dweller (its wait stands in the lane it digs), so the next
// pass appends the bound tail; a predicate read off "nothing after the wait"
// reads the bound drop as a mis-spliced entry and strands the robot.
func TestDwell_ARefusedAppendIsRetriedOnTheNextPass(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)
	_, dug, _, _, dugSlots, _, bp := setupDwellGroup(t, db, "DWRETRY", 2, false)
	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWRETRY-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWRETRY-TGT")
	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwretry"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWRETRY-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)
	liftBin(t, db, d, legs[0], dugSlots[0], transitNode(t, db, "DWRETRY-TRANSIT"))

	backend.SetReleaseError(errFleetRefused)
	d.EvaluateWaitLaneForStagedOrder(legs[0].ID)
	refused, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload the leg after the refusal")
	if refused.DeliveryNode == "" || !IsGateStaged(refused) {
		t.Fatalf("fixture: the refused pass must bind a destination and leave the leg dwelling; "+
			"aimed at %q, wait %d, cause %q", refused.DeliveryNode, refused.WaitIndex, refused.QueueCause)
	}
	if !d.holdsOccupancyThroughDwell(refused.ID, dug.ID) {
		t.Errorf("after a refused tail the robot still stands in %s holding its blocker, but the leg "+
			"no longer reads as dwelling there: a lift event would drop its row", dug.Name)
	}

	backend.SetReleaseError(nil)
	before := len(backend.ReleaseCalls())
	d.EvaluateWaitLaneForStagedOrder(legs[0].ID)
	after, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload the leg after the retry")
	var calls []testdb.ReleaseCall
	for _, c := range backend.ReleaseCalls()[before:] {
		if c.VendorOrderID == refused.VendorOrderID {
			calls = append(calls, c)
		}
	}
	var red []string
	if IsGateStaged(after) {
		red = append(red, fmt.Sprintf("the leg is still dwelling at wait %d (cause %q)", after.WaitIndex, after.QueueCause))
	}
	if len(calls) != 1 || len(calls[0].Blocks) == 0 || calls[0].Blocks[0].Location != refused.DeliveryNode {
		red = append(red, fmt.Sprintf("want one append carrying the bound drop at %s, got %+v", refused.DeliveryNode, calls))
	}
	if len(red) != 0 {
		t.Fatalf("a dwelling leg the fleet refused once was not retried: %v", red)
	}
}

// TestDwell_ABindThatFailsHalfwayLeavesOneDrop: binding a dwelling leg's
// destination writes the plan's drop, the open lift's set-down and the
// delivery node. The second write fails once, as a crash between the writes
// would leave it; the next pass binds the leg, and its plan carries one drop
// after the wait, the one the delivery node names and the append sends. Its
// own database: the failure is a trigger, which a shared one would leak.
func TestDwell_ABindThatFailsHalfwayLeavesOneDrop(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)
	_, dug, _, _, dugSlots, _, bp := setupDwellGroup(t, db, "DWHALF", 2, false)
	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWHALF-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWHALF-TGT")
	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwhalf"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWHALF-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)
	liftBin(t, db, d, legs[0], dugSlots[0], transitNode(t, db, "DWHALF-TRANSIT"))

	// Break the second write for this leg alone: the open lift's set-down.
	_, err := db.DB.Exec(fmt.Sprintf(`CREATE FUNCTION refuse_open_lift_drop() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'the open lift''s drop is refused'; END $$;
		CREATE TRIGGER refuse_open_lift_drop BEFORE UPDATE OF drop_step ON order_bins FOR EACH ROW
		WHEN (OLD.order_id = %d AND OLD.drop_step IS NULL AND NEW.drop_step IS NOT NULL)
		EXECUTE FUNCTION refuse_open_lift_drop()`, legs[0].ID))
	testutil.MustNoErr(t, err, "break the open lift's drop")
	before := len(backend.ReleaseCalls())
	d.EvaluateWaitLaneForStagedOrder(legs[0].ID)
	failed, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload the leg after the failed bind")
	if n := len(backend.ReleaseCalls()) - before; n != 0 || !IsGateStaged(failed) {
		t.Fatalf("fixture: the failed bind must send nothing and leave the leg dwelling; %d appends, wait %d, cause %q",
			n, failed.WaitIndex, failed.QueueCause)
	}

	_, err = db.DB.Exec(`DROP TRIGGER refuse_open_lift_drop ON order_bins`)
	testutil.MustNoErr(t, err, "mend the open lift's drop")
	d.EvaluateWaitLaneForStagedOrder(legs[0].ID)
	after, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload the leg after the next pass")
	steps := planOf(t, db, after.ID)
	var drops []string
	for _, s := range steps[failed.WaitIndex+1:] {
		if s.Action == protocol.ActionDropoff {
			drops = append(drops, s.Node)
		}
	}
	var calls []testdb.ReleaseCall
	for _, c := range backend.ReleaseCalls()[before:] {
		if c.VendorOrderID == failed.VendorOrderID {
			calls = append(calls, c)
		}
	}
	var red []string
	if len(drops) != 1 {
		red = append(red, fmt.Sprintf("the plan carries %d drops after its wait %v, want 1", len(drops), drops))
	} else if after.DeliveryNode != drops[0] {
		red = append(red, fmt.Sprintf("the delivery node is %q, the plan drops at %s", after.DeliveryNode, drops[0]))
	}
	if IsGateStaged(after) {
		red = append(red, fmt.Sprintf("the leg is still dwelling at wait %d (cause %q)", after.WaitIndex, after.QueueCause))
	}
	if len(calls) != 1 || len(calls[0].Blocks) != 1 {
		red = append(red, fmt.Sprintf("want one append carrying one drop, got %+v", calls))
	}
	if len(red) != 0 {
		t.Fatalf("a dwelling leg whose bind failed halfway: %v", red)
	}
}

// TestDwell_AnEndedLegsTailIsNotBound: the tail bind is written only on the
// leg its pass read. A leg that ended since the read (a cancel landed first),
// or whose plan another writer rewrote since, gets no tail: the bind is
// refused, and the plan, the delivery node and the open lift's set-down stand
// as the other writer left them.
func TestDwell_AnEndedLegsTailIsNotBound(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, prefix string
		race         func(t *testing.T, db *store.DB, leg *orders.Order)
	}{
		{"a cancel landed first", "DWEND", func(t *testing.T, db *store.DB, leg *orders.Order) {
			_, err := db.DB.Exec(`UPDATE orders SET status=$2 WHERE id=$1`, leg.ID, protocol.StatusCancelled)
			testutil.MustNoErr(t, err, "the cancel")
		}},
		{"its plan was rewritten", "DWNEW", func(t *testing.T, db *store.DB, leg *orders.Order) {
			_, err := db.DB.Exec(`UPDATE orders SET steps_json=$2 WHERE id=$1`, leg.ID,
				strings.Replace(leg.StepsJSON, `"action":"wait"`, `"action":"wait","anchor":"newer"`, 1))
			testutil.MustNoErr(t, err, "the newer plan")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
			_, dug, _, _, dugSlots, sibSlots, bp := setupDwellGroup(t, db, tc.prefix, 2, false)
			createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, tc.prefix+"-BLK")
			createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, tc.prefix+"-TGT")
			demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
				o.EdgeUUID, o.OrderType, o.PayloadCode = strings.ToLower(tc.prefix), OrderTypeRetrieve, bp.Code
				o.DeliveryNode, o.Status = lineNode(t, db, tc.prefix+"-LINE").Name, protocol.StatusPending
			})
			legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)
			liftBin(t, db, d, legs[0], dugSlots[0], transitNode(t, db, tc.prefix+"-TRANSIT"))
			read, err := db.GetOrder(legs[0].ID)
			testutil.MustNoErr(t, err, "the pass's read of the leg")
			tc.race(t, db, read)
			raced, err := db.GetOrder(read.ID)
			testutil.MustNoErr(t, err, "the leg as the other writer left it")

			bErr := bindDwellTail(db, read, sibSlots[0])

			after, err := db.GetOrder(read.ID)
			testutil.MustNoErr(t, err, "reload")
			rows, err := db.ListOrderBins(read.ID)
			testutil.MustNoErr(t, err, "the leg's rows")
			var drops []int
			for _, r := range rows {
				drops = append(drops, r.DropStep)
			}
			if bErr == nil || after.StepsJSON != raced.StepsJSON || after.DeliveryNode != raced.DeliveryNode ||
				slices.ContainsFunc(drops, func(d int) bool { return d >= 0 }) {
				t.Errorf("the bind on a stale read: err %v; plan %s → %s; delivery %q → %q; drop steps %v (want "+
					"refused, nothing written, the open lift still open)", bErr, raced.StepsJSON, after.StepsJSON,
					raced.DeliveryNode, after.DeliveryNode, drops)
			}
		})
	}
}

// TestDwell_ClosedDestinationWaitsWithACauseAndWakesOnAGroupSlot pins the
// expensive case. The group is full, so the robot stands in the lane it digs
// holding a blocker, and the wait names its owner (the dug lane, which the floor
// sweeps), its cause (no-shuffle-slot, on the row) and its releaser (a slot
// freeing anywhere in the group, not in the dweller's own lane). The wake half
// calls DwellerLanesSharingGroupWith directly; production wakes the group through
// EvaluateGroupReleases, which this test does not drive.
//
// MUTATION: skip the dwell arm in gateCandidateAt: the cause assertion fires (a blank row).
func TestDwell_ClosedDestinationWaitsWithACauseAndWakesOnAGroupSlot(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, dug, sib, _, dugSlots, sibSlots, bp := setupDwellGroup(t, db, "DWFULL", 2, false)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWFULL-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWFULL-TGT")
	// The sibling lane is FULL, and there is no group parking, so the pool is dry.
	evictable := createTestBinAtNode(t, db, bp.Code, sibSlots[0].ID, "DWFULL-SIB1")
	createTestBinAtNode(t, db, bp.Code, sibSlots[1].ID, "DWFULL-SIB2")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwfull"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWFULL-LINE").Name
		o.Status = protocol.StatusPending
	})
	// The dig plans against a dry pool only because the count check would
	// refuse it, so the fixture frees one sibling slot to let the dig start
	// and re-fills it before the release: the group closing while the robot
	// works.
	testutil.MustNoErr(t, db.MoveBinClearingStaging(evictable.ID, dugSlots[0].ID, false), "park a bin out of the way")
	// dugSlots[0] now holds two bins conceptually; instead move it to the line.
	line := lineNode(t, db, "DWFULL-PARKING")
	testutil.MustNoErr(t, db.MoveBinClearingStaging(evictable.ID, line.ID, false), "clear the sibling's mouth")

	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)
	if legs[0].VendorOrderID == "" {
		t.Fatalf("the dig leg was never dispatched (queue_cause %q)", legs[0].QueueCause)
	}

	// THE GROUP CLOSES while the robot is working: the freed sibling slot fills.
	refill := createTestBinAtNode(t, db, bp.Code, sibSlots[0].ID, "DWFULL-REFILL")

	// The robot lifts the blocker and arrives at its wait. A robot reporting its
	// arrival at the dwell wait has the blocker up (the wait follows the pickup),
	// so the bin is in transit; only its durable half is modelled here, because
	// the release under test is the arrival's.
	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "find the transit node")
	testutil.MustNoErr(t, db.MoveBinToTransit(*testdb.OnlyCart(t, legs[0]), transit.ID), "lift the blocker")
	d.EvaluateWaitLaneForStagedOrder(legs[0].ID)
	held, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload the dwelling leg")
	if held.DeliveryNode != "" {
		t.Fatalf("the leg was released onto %q with every slot in the group occupied — a blocker cannot "+
			"be put down where a bin already is", held.DeliveryNode)
	}

	// (a) THE CAUSE IS ON THE ROW.
	if QueueCause(held.QueueCause) != CauseNoShuffleSlot {
		t.Errorf("the dwelling leg carries cause %q, want %q. A robot parked in a lane holding a bin with "+
			"a blank row is indistinguishable from one nobody has evaluated — the shape that held three "+
			"robots for a whole soak", held.QueueCause, CauseNoShuffleSlot)
	}

	// (b) THE OWNER IS A REAL LANE, AND THE FLOOR CAN SEE IT.
	if lane := laneOfGateWait(held); lane != dug.ID {
		t.Fatalf("the dweller's wait names lane %d, want the dug lane %d — a zero here is the silent trap: "+
			"ended by no timer, invisible to every evaluator and dropped by the floor",
			lane, dug.ID)
	}
	waiters, err := d.laneWaiters()
	testutil.MustNoErr(t, err, "read the floor's waiting set")
	found := false
	for _, w := range waiters {
		if w.orderID == held.ID {
			found = true
			if w.pop != PopGateStaged {
				t.Errorf("the floor files the dweller under %q, want %q", w.pop, PopGateStaged)
			}
			if w.laneID != dug.ID {
				t.Errorf("the floor thinks the dweller is waiting on lane %d, want %d", w.laneID, dug.ID)
			}
		}
	}
	if !found {
		t.Fatalf("the 60-second floor cannot see the dwelling leg %d at all. Its event releaser may be "+
			"incomplete — that is survivable — but a population with no floor is F-22, and this one is a "+
			"committed robot rather than a row", held.ID)
	}

	// (c) THE RELEASER: A SLOT FREES SOMEWHERE ELSE IN THE GROUP, not in the
	// dweller's own lane, which will not clear while the dweller stands in it.
	testutil.MustNoErr(t, db.MoveBinClearingStaging(refill.ID, line.ID, false), "free a sibling slot")
	for _, laneID := range d.DwellerLanesSharingGroupWith(sibSlots[0].ID) {
		d.EvaluateLaneReleases(laneID)
	}

	freed, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload after the group freed a slot")
	if freed.DeliveryNode == "" {
		t.Fatalf("a slot freed in %s and the dweller in %s was never re-asked (cause %q) — its lane is "+
			"the one lane that cannot clear, so an event set keyed on the dweller's own lane never "+
			"releases it", sib.Name, dug.Name, freed.QueueCause)
	}
	if freed.DeliveryNode != sibSlots[0].Name {
		t.Errorf("the leg was released onto %q, want the slot that just freed %s",
			freed.DeliveryNode, sibSlots[0].Name)
	}
}

// TestDwell_HoldsItsLaneUntilItDrivesOut pins that the occupancy row survives the
// lift: a dwelling robot has raised a bin and stays standing in the lane. The dig
// lock does not cover this, because a sibling leg is exempt from its own parent's
// dig lock (ownsDig routes the leg's question to its parent), which is exactly
// the population that queues behind a dwelling robot.
//
// MUTATION: delete the holdsOccupancyThroughDwell early return in
// releaseOccupancyOnExit. The row drops at the lift, the next leg is admitted,
// and two robots stand nose to tail in one single-file corridor.
func TestDwell_HoldsItsLaneUntilItDrivesOut(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, dug, _, park, dugSlots, _, bp := setupDwellGroup(t, db, "DWOCC", 2, true)

	blocker := createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWOCC-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWOCC-TGT")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwocc"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWOCC-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)

	// The robot is inside the lane, and the row says so.
	occ, err := reservations.OccupantsOf(db.DB, dug.ID)
	testutil.MustNoErr(t, err, "occupants at dispatch")
	if len(occ) != 1 || occ[0] != legs[0].ID {
		t.Fatalf("lane occupants at dispatch = %v, want exactly the dig leg %d", occ, legs[0].ID)
	}

	// THE LIFT. The bin enters transit — and under a sealed plan that was the exit.
	liftBin(t, db, d, legs[0], dugSlots[0], transitNode(t, db, "DWOCC-TRANSIT"))
	occ, err = reservations.OccupantsOf(db.DB, dug.ID)
	testutil.MustNoErr(t, err, "occupants after the lift")
	if len(occ) != 1 || occ[0] != legs[0].ID {
		t.Fatalf("lane occupants after the lift = %v, want the dwelling leg %d still in place. It lifted "+
			"and STAYED — releasing here declares an occupied corridor empty and admits a sibling in "+
			"behind a robot that has not moved", occ, legs[0].ID)
	}
	_ = blocker

	// THE RELEASE. Now it has a destination and is driving out, so the lane frees.
	d.EvaluateWaitLaneForStagedOrder(legs[0].ID)
	released, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload after release")
	if released.DeliveryNode != park.Name {
		t.Fatalf("the leg was released onto %q, want %s", released.DeliveryNode, park.Name)
	}
	// The dweller's row is gone. The next leg of this same dig is admitted
	// during the drive-out, so asserting an empty lane here would pin
	// serialization instead of the release.
	occ, err = reservations.OccupantsOf(db.DB, dug.ID)
	testutil.MustNoErr(t, err, "occupants after the release")
	for _, o := range occ {
		if o == legs[0].ID {
			t.Errorf("the dwelling leg %d still occupies the lane after its tail was appended "+
				"(occupants %v). It has its waybill and is driving out — holding past this point "+
				"reinstates the serialization the sibling-in-flight guard was retired to remove",
				legs[0].ID, occ)
		}
	}
}

// TestDwell_ClaimsItsSlotAtTheMomentItChoosesIt pins the claim itself: the
// exclusive slot claim exists on the chosen node the moment the choice is made.
// Two dwellers in different lanes release under different mutexes, so between
// choosing a slot and writing delivery_node that slot reads free to every other
// chooser. TestFindShuffleSlots_TwoDigsDivertOntoDifferentSlots pins the
// diversion end to end; a sequential fixture cannot enter the window, so this
// test asserts the mechanism.
//
// Scar: two digs picked adjacent slots three seconds apart, a blocker landed on
// a blocker, EvictStaleGhostBinsTx threw a bin to transit, and two bins were
// orphaned.
//
// MUTATION: delete the claimStoreSlot call from bindChosenDestination: the leg is released with a destination nothing holds.
func TestDwell_ClaimsItsSlotAtTheMomentItChoosesIt(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, dug, _, park, dugSlots, _, bp := setupDwellGroup(t, db, "DWCLAIM", 2, true)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWCLAIM-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWCLAIM-TGT")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwclaim"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWCLAIM-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)
	released := releaseDwell(t, d, db, legs[0])
	if released.DeliveryNode != park.Name {
		t.Fatalf("the leg was released onto %q, want %s", released.DeliveryNode, park.Name)
	}

	rows, err := db.ListReservationsByOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "list the released leg's reservations")
	held := false
	for _, r := range rows {
		if r.Kind == reservations.KindSlot && r.NodeID == park.ID {
			held = true
		}
	}
	if !held {
		t.Errorf("leg %d was released onto %s holding no slot reservation on it (%d reservation(s)). "+
			"The choice and the claim have to be one act: a slot chosen and not claimed still reads "+
			"free to the next dweller released in the same breath, and the second blocker lands on "+
			"the first", legs[0].ID, park.Name, len(rows))
	}
}

// TestDwell_WalksPastASlotAdmissionRefuses pins that the release-time chooser
// walks its candidates. findShuffleSlots does not ask the dig question, so it
// offers the same first candidate every time; the fixture makes that slot one in
// a lane a foreign dig holds, with a legal slot behind it. A leg whose every
// candidate is refused still waits (TestDwell_WaitsWhenEveryCandidateIsRefused).
//
// Scar: on the lane-stress rig a resolver that took one answer re-asked its way
// into a livelock: seven digs stood loaded under lane-dig-active for a 17-minute
// window with nine legal slots empty elsewhere in their groups. It does not
// self-clear, because the dig holding the refused lane is stuck the same way.
//
// MUTATION: break out of the candidate loop after the first refusal: the leg dwells with the free slot empty.
func TestDwell_WalksPastASlotAdmissionRefuses(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	grp, dug, sib, _, dugSlots, sibSlots, bp := setupDwellGroup(t, db, "DWWALK", 2, false)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWWALK-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWWALK-TGT")

	// A THIRD LANE, ungated and empty: the legal answer standing behind the
	// refused one. Pass 2 fills deepest-first and walks lanes in name order, so
	// DWWALK-SIB is offered before this one.
	lanType, err := db.GetNodeTypeByCode("LANE")
	testutil.MustNoErr(t, err, "db.GetNodeTypeByCode(\"LANE\")")
	testdb.MarkGroup(t, db, grp.ID)
	open := &nodes.Node{Name: "DWWALK-ZOPEN", NodeTypeID: &lanType.ID, ParentID: &grp.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(open), "create the open lane")
	openDepth := 1
	openSlot := &nodes.Node{Name: "DWWALK-ZOPEN-S1", ParentID: &open.ID, Enabled: true, Depth: &openDepth}
	testutil.MustNoErr(t, db.CreateNode(openSlot), "create the open slot")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwwalk"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWWALK-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)

	// A FOREIGN DIG TAKES THE SIBLING LANE — the lane whose slots the resolver is
	// about to be offered first.
	foreign := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "dwwalk-foreign" })
	if !d.laneLock.TryLock(sib.ID, foreign.ID) {
		t.Fatal("the foreign dig could not take the sibling lane")
	}

	released := releaseDwell(t, d, db, legs[0])
	if released.DeliveryNode == "" {
		t.Fatalf("the leg is still dwelling (cause %q) with %s standing free and unheld. "+
			"findShuffleSlots offers %s first and admission refuses it, so a resolver that gives up on "+
			"the first refusal re-asks its way into a livelock — seven digs stood loaded for a whole "+
			"window that way", released.QueueCause, openSlot.Name, sib.Name)
	}
	if got := released.DeliveryNode; got != openSlot.Name {
		t.Errorf("the leg was released onto %q, want the one slot no dig holds (%s)", got, openSlot.Name)
	}
	// AND IT DID NOT SIMPLY IGNORE THE DIG. The refused lane's slots are still
	// refused, not merely deprioritised: nothing landed in the foreign dig's lane.
	for _, s := range sibSlots {
		var n int
		testutil.MustNoErr(t, db.DB.QueryRow(
			`SELECT COUNT(*) FROM orders WHERE delivery_node = $1`, s.Name).Scan(&n), "count inbound")
		if n != 0 {
			t.Errorf("%d order(s) are aimed at %s, which a foreign dig holds — walking past a refusal "+
				"must not become ignoring it", n, s.Name)
		}
	}
}

// TestDwell_WaitsWhenEveryCandidateIsRefused pins that a leg whose every
// candidate is in a dig-held lane waits, holding its blocker, under
// CauseDigHoldsParking with the holding lane in its Where, and neither forces its
// way in nor reports a group that is not full as full. findShuffleSlots reads the
// group through ListChildNodesUnlocked, so the refusal comes from the pool, not
// admission; TestDwell_WaitsWhenTheWalkIsExhausted pins the walk's exhaustion arm.
//
// MUTATION: delete the errors.As(&DigParkingHeldError) arm in dwellDestination.
// Both assertions fire: the shortfall leaves as a hard error and the leg parks
// under gate-release-failed, a fault cause for ordinary congestion.
func TestDwell_WaitsWhenEveryCandidateIsRefused(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, dug, sib, _, dugSlots, _, bp := setupDwellGroup(t, db, "DWALLHELD", 2, false)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWALLHELD-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWALLHELD-TGT")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwallheld"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWALLHELD-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)

	foreign := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "dwallheld-foreign" })
	if !d.laneLock.TryLock(sib.ID, foreign.ID) {
		t.Fatal("the foreign dig could not take the sibling lane")
	}

	arriveAtDwell(t, db, d, legs[0])
	held, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload the dwelling leg")
	if held.DeliveryNode != "" {
		t.Fatalf("the leg was released onto %q — every candidate is in a lane a foreign dig holds, and "+
			"walking past a refusal must not turn into overriding it", held.DeliveryNode)
	}
	if QueueCause(held.QueueCause) != CauseDigHoldsParking {
		t.Errorf("the dwelling leg carries cause %q, want %q. The group is NOT full — every slot it "+
			"could reach is in somebody else's excavation, and those two clear on different events",
			held.QueueCause, CauseDigHoldsParking)
	}
	if !strings.Contains(held.QueueReason, sib.Name) {
		t.Errorf("the operator-facing reason is %q and does not name %s — the lane that has to free is "+
			"the sibling, not the one the robot is standing in, and a reason that points at the robot's "+
			"own lane sends an operator to look at the one thing behaving correctly",
			held.QueueReason, sib.Name)
	}
}

// TestDwell_FullGroupIsNotBlamedOnADig pins the other half of the cause split. A
// dig runs on the sibling lane and the sibling lane is packed solid; removing the
// dig would not have found this leg a slot, so the cause is CauseNoShuffleSlot
// ("the group is full", which clears when anything places), not
// CauseDigHoldsParking, which would send an engineer to a dig that is in nobody's
// way. This is why digHeldParking re-runs the walk over the unfiltered group
// rather than blaming any dig-held lane in the diff.
//
// MUTATION: in digHeldParking, return the DigParkingHeldError as soon as the diff
// is non-empty: this test's cause assertion fires and the refused-candidate test stays green.
func TestDwell_FullGroupIsNotBlamedOnADig(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, dug, sib, _, dugSlots, sibSlots, bp := setupDwellGroup(t, db, "DWBLME", 2, false)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWBLME-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWBLME-TGT")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwblme"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWBLME-LINE").Name
		o.Status = protocol.StatusPending
	})
	// THE DIG PLANS FIRST, against a group that had room — which is the only way
	// to reach the release-time question at all. The plan-time count check would
	// otherwise refuse the dig outright and this would be a test about that.
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)

	// And now the pool closes under it: the sibling packs solid, and a dig
	// takes it, a pool eaten out from under a dig that had already planned.
	// The cause has to say which of the two facts is the reason.
	for i, s := range sibSlots {
		createTestBinAtNode(t, db, bp.Code, s.ID, fmt.Sprintf("DWBLME-SIB%d", i))
	}

	foreign := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "dwblme-foreign" })
	if !d.laneLock.TryLock(sib.ID, foreign.ID) {
		t.Fatal("the foreign dig could not take the sibling lane")
	}

	arriveAtDwell(t, db, d, legs[0])
	held, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload the dwelling leg")
	if held.DeliveryNode != "" {
		t.Fatalf("the leg was released onto %q — the group has no empty slot in it", held.DeliveryNode)
	}
	if QueueCause(held.QueueCause) != CauseNoShuffleSlot {
		t.Errorf("the dwelling leg carries cause %q, want %q. A dig IS holding the sibling lane, and it "+
			"is not the reason — the lane is full, so lifting right of way would find this leg nothing. "+
			"Blaming the dig sends an engineer to the one thing behaving correctly",
			held.QueueCause, CauseNoShuffleSlot)
	}
}

// TestDwell_WaitsWhenTheWalkIsExhausted pins the candidate walk's own exhaustion
// arm. Admission asks several questions and right of way answers only the dig
// one, at the pool; occupancy is another. A robot physically inside the sibling
// lane refuses a candidate that is genuinely in the pool, so the leg walks its
// whole candidate list, is refused everywhere, and settles under the last
// refusal's cause rather than "no shuffle slot".
//
// MUTATION: in dwellDestination, drop the `if refused.Cause() != ""` arm so
// exhaustion always reports CauseNoShuffleSlot. The cause assertion fires.
func TestDwell_WaitsWhenTheWalkIsExhausted(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, dug, sib, _, dugSlots, _, bp := setupDwellGroup(t, db, "DWEXH", 2, false)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWEXH-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWEXH-TGT")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwexh"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWEXH-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)

	// A ROBOT INSIDE THE SIBLING LANE, not a dig holding it. The lane stays in the
	// pool — this is exactly the case right of way does not remove.
	inside := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "dwexh-inside" })
	_, aErr := reservations.AcquireOccupancy(db.DB, inside.ID, sib.ID)
	testutil.MustNoErr(t, aErr, "occupy the sibling lane")

	arriveAtDwell(t, db, d, legs[0])
	held, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload the dwelling leg")
	if held.DeliveryNode != "" {
		t.Fatalf("the leg was released onto %q while a robot is inside the only lane with room — "+
			"walking past a refusal must not turn into overriding it", held.DeliveryNode)
	}
	if QueueCause(held.QueueCause) != CauseLaneOccupied {
		t.Errorf("the exhausted walk settled under cause %q, want %q — the last refusal is the true one, "+
			"and it clears when that robot places, not when the group frees a slot",
			held.QueueCause, CauseLaneOccupied)
	}
}

// TestDwell_ComposesWithTheGatedEntry pins the two corridor-row rules meeting on
// a marked dug lane:
//
//	gated entry  a compound leg's dispatch takes no occupancy row on a gated lane:
//	             the robot stands next to the corridor, not in it
//	dwell        a dwelling leg holds its row across the dwell: it lifts and stays
//
// The leg meets both in turn: no row at the create, a row at the entry append,
// held through the lift and dwell, dropped when its tail is appended. Here the
// entry append writes the row (on an unmarked lane the dispatch does), so a fix
// holding only a dispatch-written row passes TestDwell_HoldsItsLaneUntilItDrivesOut.
//
// MUTATION: delete the holdsOccupancyThroughDwell early return in releaseOccupancyOnExit: the lift assertion fires.
func TestDwell_ComposesWithTheGatedEntry(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	grp, dug, _, park, dugSlots, _, bp := setupDwellGroup(t, db, "DWGATE", 2, true)
	testutil.MustNoErr(t, db.SetNodeProperty(grp.ID, PropGroupWaitPoints, "DWGATE-MARK"), "mark the group")
	dugRaw, err := db.GetNode(dug.ID)
	dug = testutil.Must(t, dugRaw, err, "db.GetNode(dug.ID)")

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWGATE-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWGATE-TGT")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwgate"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWGATE-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)
	if legs[0].VendorOrderID == "" {
		t.Fatalf("the dig leg was never dispatched (queue_cause %q)", legs[0].QueueCause)
	}

	// ── THE PLAN CARRIES BOTH WAITS ──────────────────────────────────────────
	// The inbound one is spliced before the pickup because the lane is marked; the
	// outbound one is the dwell. Two waits, one plan, released independently.
	steps := planOf(t, db, legs[0].ID)
	if len(steps) != 3 {
		t.Fatalf("the leg's plan is %+v, want [wait@mark, pickup, wait@dwell]", steps)
	}
	if steps[0].Action != protocol.ActionWait || steps[0].Node != "DWGATE-MARK" {
		t.Fatalf("step 0 is %s@%q, want the inbound wait at the lane's mark", steps[0].Action, steps[0].Node)
	}
	if steps[2].Action != protocol.ActionWait || steps[2].Node != dugSlots[0].Name {
		t.Fatalf("step 2 is %s@%q, want the outbound dwell at the shallowest slot %s",
			steps[2].Action, steps[2].Node, dugSlots[0].Name)
	}

	// ── THE ROW IS THE APPEND'S, NOT THE CREATE'S ────────────────────────────
	// The lane was open, so the valve appended the entry tail back to back with the
	// create; the row's writer is appendGateTail and the leg's own dispatch took
	// nothing. The contended case (a robot at the mark with no row) is
	// TestGatedLeg_TakesNoOccupancyOnTheLaneItStandsOutsideOf.
	occ, err := reservations.OccupantsOf(db.DB, dug.ID)
	testutil.MustNoErr(t, err, "occupants after the entry append")
	if len(occ) != 1 || occ[0] != legs[0].ID {
		t.Fatalf("lane %s occupants after the gate opened = %v, want the leg %d — the tail append is "+
			"the moment it actually enters, and the row is that moment's", dug.Name, occ, legs[0].ID)
	}

	// ── THE LIFT DOES NOT RELEASE IT ─────────────────────────────────────────
	liftBin(t, db, d, legs[0], dugSlots[0], transitNode(t, db, "DWGATE-TRANSIT"))
	occ, err = reservations.OccupantsOf(db.DB, dug.ID)
	testutil.MustNoErr(t, err, "occupants after the lift")
	if len(occ) != 1 || occ[0] != legs[0].ID {
		t.Fatalf("lane %s occupants after the lift = %v, want the dwelling leg %d still holding. The two "+
			"fixes meet here: the row this leg holds was taken by the APPEND rather than the create, and "+
			"it must survive the lift because the robot does not leave at the lift any more",
			dug.Name, occ, legs[0].ID)
	}

	// ── AND THE DWELL'S OWN RELEASE DROPS IT ─────────────────────────────────
	released := releaseDwell(t, d, db, legs[0])
	if released.DeliveryNode != park.Name {
		t.Fatalf("the leg was released onto %q, want %s", released.DeliveryNode, park.Name)
	}
	occ, err = reservations.OccupantsOf(db.DB, dug.ID)
	testutil.MustNoErr(t, err, "occupants after the dwell released")
	for _, o := range occ {
		if o == legs[0].ID {
			t.Errorf("lane %s still records the dwelling leg %d as inside it after its tail was "+
				"appended (occupants %v) — the row taken by the entry append must be dropped by the "+
				"dwell's own release, or the two fixes together hold a corridor for the whole leg",
				dug.Name, legs[0].ID, occ)
		}
	}
}

// TestFlip2_TheDigKeepsItsLaneWhileALegDwellsInIt pins flip 2 under the dwell.
// Flip 2 releases the dug lane's claim when the last blocker leaves the lane, not
// when the compound terminates; "any non-terminal leg still picks from this
// lane" reads false the moment a dweller lifts, with a loaded robot still in the
// corridor. A service dig (one blocker, no retrieve) owned by the requester
// itself: after the lift the lane lock holds; after the drive-out exactly one
// mouth hold remains, the requester's lock (ModeDig), shut to the drop that would
// re-bury the uncovered bin. resolve_lane_lock_docker_test.go pins the lock's life.
//
// MUTATION: delete the holdsOccupancyThroughDwell arm from legStillNeedsLane: the claim drops at the lift.
func TestFlip2_TheDigKeepsItsLaneWhileALegDwellsInIt(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	grp, dug, _, park, dugSlots, _, bp := setupDwellGroup(t, db, "DWFLIP", 2, true)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWFLIP-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWFLIP-TGT")

	// A service dig: one blocker, no retrieve, so the claim's fate depends
	// only on that leg; a plain buried retrieve would keep the lane for its
	// own tail's target and hide the arm under test. The demand holds its bin
	// and owns its own excavation, as the resolve path builds it.
	target, err := db.GetBinByLabel("DWFLIP-TGT")
	testutil.MustNoErr(t, err, "reload the target bin")
	requester := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwflip-req"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.SourceNode = dugSlots[1].Name
		o.DeliveryNode = lineNode(t, db, "DWFLIP-LINE").Name
		o.OriginID = "44444444-4444-4444-4444-444444444444"
		o.OriginClass = "demand"
		o.Status = protocol.StatusPending
	})
	testdb.HoldCart(t, db, requester.ID, target.ID)
	requester, err = db.GetOrder(requester.ID)
	testutil.MustNoErr(t, err, "reload the requester")
	plan, err2 := PlanLaneMouthClear(db, dugSlots[1], dug, grp.ID, reservations.Anyone)
	err = err2
	testutil.MustNoErr(t, err, "plan the lane clear")
	// The requester owns its own excavation, so it is the parent.
	parent := requester
	if !d.laneLock.TryLock(dug.ID, parent.ID) {
		t.Fatal("the dig could not take the lane it is about to excavate")
	}
	testutil.MustNoErr(t, d.CreateCompoundOrder(parent, plan), "create the dig")

	legs := legsOf(t, db, parent.ID)
	if len(legs) != 1 {
		t.Fatalf("the service dig has %d leg(s), want exactly the blocker's unbury", len(legs))
	}
	if legs[0].VendorOrderID == "" {
		t.Fatalf("the dig's leg never went out (queue_cause %q)", legs[0].QueueCause)
	}

	// ── THE LIFT: the bin is off the floor, the robot is not out of the lane ──
	liftBin(t, db, d, legs[0], dugSlots[0], transitNode(t, db, "DWFLIP-TRANSIT"))
	if !d.laneLock.IsLocked(dug.ID) {
		t.Fatalf("the dig released lane %s at the LIFT, while its leg is standing in the lane holding "+
			"the blocker. 'Any non-terminal leg still picks from this lane' reads false the moment a "+
			"dweller lifts — and a sibling leg is exempt from its own parent's dig lock by design, so "+
			"the population this claim excludes is precisely the one that would queue in behind it",
			dug.Name)
	}

	// ── THE DRIVE-OUT: Core chooses a destination and the robot leaves ────────
	released := releaseDwell(t, d, db, legs[0])
	if released.DeliveryNode != park.Name {
		t.Fatalf("the leg was released onto %q, want the free parking %s", released.DeliveryNode, park.Name)
	}

	// ── AND THE CORRIDOR STAYS WITH THE COLLECTOR ─────────────────────────
	// This service dig owns no retrieve, so when its blocker leaves, the
	// uncovered bin stands at an open mouth. The collector is the excavator,
	// so its own lane lock, taken at resolve, is the one hold left.
	holders, err := reservations.ActiveMouthRows(db.DB, dug.ID)
	testutil.MustNoErr(t, err, "read the lane's mouth holds after the excavation")
	if len(holders) != 1 || holders[0].OrderID != requester.ID {
		t.Fatalf("lane %s holds %+v after its dig finished, want exactly one hold for the collector "+
			"%d — the excavator and the collector are one order now, and the corridor it locked at "+
			"resolve is the corridor it is still coming for", dug.Name, holders, requester.ID)
	}
	if holders[0].Mode != reservations.ModeDig {
		t.Errorf("the collector's hold is %s, want the lane LOCK — a shared mode admits the drop that "+
			"re-buries the bin the excavation just uncovered", holders[0].Mode)
	}
}

// TestDwell_TheChosenSlotCannotBeBuriedBeforeTheRobotArrives pins that the
// destination is chosen when the robot stands ready to drive, so nothing can wall
// it between choice and arrival. The fixture buries what a plan-time pick would
// have taken, at the moment it would have been taken, and the leg picks
// somewhere else.
//
// Scar: a leg dispatched aimed at a slot in another lane, nothing held it, and two
// ordinary stores into shallower slots walled it; admission refused with
// lane-target-buried and handleStaleDigLeg could only hold or re-plan the dig.
//
// MUTATION: have planUnbury write shuffleSlots[i] onto each step's ToNode: the leg is aimed at the walled slot.
func TestDwell_TheChosenSlotCannotBeBuriedBeforeTheRobotArrives(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	// A sibling lane AND a parking node: the sibling's deepest slot is what a
	// plan-time pick takes (pass 2 fills deepest-first), and the parking is where
	// there is still to go once that slot is walled. Without the second option the
	// test would only be proving that a full group waits.
	_, dug, sib, park, dugSlots, sibSlots, bp := setupDwellGroup(t, db, "DWBURY", 2, true)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWBURY-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWBURY-TGT")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwbury"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWBURY-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)
	if legs[0].DeliveryNode != "" {
		t.Fatalf("the leg is aimed at %q at plan time — the window this test is about is back",
			legs[0].DeliveryNode)
	}

	// THE BURIAL. Pass 2 fills deepest-first, so the slot a plan-time pick
	// takes is the sibling lane's deepest, and an ordinary store into the
	// slot in front of it walls that pick out.
	deepest := sibSlots[len(sibSlots)-1]
	createTestBinAtNode(t, db, bp.Code, sibSlots[0].ID, "DWBURY-WALL")

	// The robot arrives and Core chooses NOW, against the lane as it stands.
	arriveAtDwell(t, db, d, legs[0])
	released, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload after the release")
	if released.DeliveryNode == "" {
		t.Fatalf("the leg is still dwelling (cause %q) — %s's deepest slot is walled, but the group's "+
			"parking %s is standing empty, so there IS somewhere to go", released.QueueCause, sib.Name, park.Name)
	}
	if released.DeliveryNode == deepest.Name {
		t.Fatalf("Core chose %s, which is behind the bin that just landed at %s. A leg cannot reach a "+
			"slot with a bin in front of it: admission refuses with lane-target-buried and the leg goes "+
			"to handleStaleDigLeg, whose two dispositions are hold forever or dissolve the whole parent "+
			"dig. Choosing at release is supposed to remove the window this arrives through",
			released.DeliveryNode, sibSlots[0].Name)
	}

	// AND IT IS REACHABLE, which is the positive form of the same claim.
	dest, err := db.GetNodeByDotName(released.DeliveryNode)
	testutil.MustNoErr(t, err, "resolve the chosen destination")
	acc, err := db.IsSlotAccessible(dest.ID)
	testutil.MustNoErr(t, err, "ask whether the chosen slot is reachable")
	if !acc {
		t.Errorf("Core chose %s, which is not reachable — the choice is made against fresh state, so "+
			"an unreachable answer means it read something stale", dest.Name)
	}
	_ = dug
}

// ── NO BIN RETURNS TO A DUG LANE ──────────────────────────────────────────
//
// TestNoReturnToADugLane_TheAssertionFires and TestNoReturnToADugLane_ALegalSlotStillBinds
// are a pair: the first shows the guard fires on the one destination never to be
// chosen, the second that it does not refuse everything. They call
// bindChosenDestination directly, against this file's rule, because no production
// path offers this destination (shuffleSlotsFrom's Pass 2 skips the dug lane);
// the guard is for a future writer who deletes that skip or adds a chooser.
// Putting a blocker back at its own lane's mouth re-buries the bin the dig was
// raised to uncover.

// TestNoReturnToADugLane_TheAssertionFires is the red half.
//
// The fixture makes the retreat maximally attractive: the blocker is LIFTED
// first, so the mouth slot it came from is genuinely empty, unclaimed and
// reachable — every ordinary reason to refuse it is gone, and the only thing
// standing between the leg and its old slot is the invariant.
//
// MUTATION: delete the guard at the top of bindChosenDestination. The leg then
// claims the slot it just emptied and binds a tail driving the blocker back into
// the lane the dig is digging, which is the dig undone.
func TestNoReturnToADugLane_TheAssertionFires(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, dug, _, _, dugSlots, sibSlots, bp := setupDwellGroup(t, db, "DWNORET", 2, false)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWNORET-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWNORET-TGT")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwnoret"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWNORET-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)

	// LIFT IT, so the slot the retreat wants is empty and legal.
	liftBin(t, db, d, legs[0], dugSlots[0], transitNode(t, db, "DWNORET-TRANSIT"))

	_, _, err := d.bindChosenDestination(legs[0], dug, dugSlots[0], false)
	if err == nil {
		t.Fatalf("bindChosenDestination accepted %s — a slot INSIDE %s, the lane leg %d is digging. "+
			"The blocker would go back where it came from, in front of the target the dig exists to "+
			"uncover, and the excavation would be undone at its last step",
			dugSlots[0].Name, dug.Name, legs[0].ID)
	}
	if !strings.Contains(err.Error(), dug.Name) {
		t.Errorf("the refusal is %q, which does not name %s. A construction fault has to say which "+
			"lane it was about or the next reader cannot act on it", err.Error(), dug.Name)
	}

	// AND NOTHING WAS WRITTEN. A guard that refuses after claiming the slot has
	// still taken the slot out of the pool for everybody else.
	reloaded, gErr := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, gErr, "reload the refused leg")
	if reloaded.DeliveryNode != "" {
		t.Errorf("the refused leg carries delivery_node %q — the guard fired after the write instead "+
			"of before it", reloaded.DeliveryNode)
	}
	rows, rErr := db.ListReservationsByOrder(legs[0].ID)
	testutil.MustNoErr(t, rErr, "list the refused leg's reservations")
	for _, r := range rows {
		if r.Kind == reservations.KindSlot && r.NodeID == dugSlots[0].ID {
			t.Errorf("the refused leg holds a slot reservation on %s — it claimed the slot it was "+
				"about to be refused for, and nobody else can use it now", dugSlots[0].Name)
		}
	}
	_ = sibSlots
}

// TestNoReturnToADugLane_ALegalSlotStillBinds is the green half, and it is what
// stops the guard above from being satisfied by a function that refuses
// everything. Same fixture, same call, one field different: a slot in the SIBLING
// lane, which is where a blocker is supposed to go.
//
// MUTATION: widen the guard to any lane in the group (drop the `== lane.ID`
// comparison and refuse whenever dest has a lane parent). This fires — the dig
// can no longer park anywhere at all, which is the famine made permanent.
func TestNoReturnToADugLane_ALegalSlotStillBinds(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, dug, sib, _, dugSlots, sibSlots, bp := setupDwellGroup(t, db, "DWNORETOK", 2, false)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWNORETOK-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWNORETOK-TGT")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwnoretok"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWNORETOK-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)
	liftBin(t, db, d, legs[0], dugSlots[0], transitNode(t, db, "DWNORETOK-TRANSIT"))

	dest, verdict, err := d.bindChosenDestination(legs[0], dug, sibSlots[0], false)
	testutil.MustNoErr(t, err, "bind a legal destination in "+sib.Name)
	if !verdict.Admitted() {
		t.Fatalf("a slot in %s was refused with %q — the guard is refusing legal parking, not the "+
			"dug lane", sib.Name, verdict.Cause())
	}
	if dest == nil || dest.ID != sibSlots[0].ID {
		t.Fatalf("bound %v, want %s", dest, sibSlots[0].Name)
	}
	reloaded, gErr := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, gErr, "reload the bound leg")
	if reloaded.DeliveryNode != sibSlots[0].Name {
		t.Errorf("the leg's delivery_node is %q, want %s — the choice was not written down",
			reloaded.DeliveryNode, sibSlots[0].Name)
	}
}

// TestDwell_TheDigReleaseWakesTheDwellerItWasBlocking pins that the dig-lock
// release reaches a leg parked under dig-holds-parking, which stands in one lane
// and names another. Nothing moves, no bin changes slot, no order terminates: the
// only event is the foreign dig letting go of the sibling lane.
//
// The rival dig is a bare lock with no legs: a dig whose excavation is done, still
// holding its lane until flip 2. Owing is derived from a dig's open legs, so a
// legless dig owes nothing; a usable-capacity test built on it would not exercise it.
//
// MUTATION: delete the EvaluateDwellersSharingGroupWith call from maybeReleaseDigOnLastBlockerOut: the leg stays parked.
func TestDwell_TheDigReleaseWakesTheDwellerItWasBlocking(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, dug, sib, _, dugSlots, sibSlots, bp := setupDwellGroup(t, db, "DWWAKE", 2, false)

	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "DWWAKE-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "DWWAKE-TGT")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "dwwake"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = lineNode(t, db, "DWWAKE-LINE").Name
		o.Status = protocol.StatusPending
	})
	legs := planDigFor(t, db, d, bp, dug, dugSlots[1], demand)

	foreign := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "dwwake-foreign" })
	if !d.laneLock.TryLock(sib.ID, foreign.ID) {
		t.Fatal("the foreign dig could not take the sibling lane")
	}

	// PARK IT, and confirm the premise before testing the release.
	arriveAtDwell(t, db, d, legs[0])
	parked, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload the parked leg")
	if QueueCause(parked.QueueCause) != CauseDigHoldsParking {
		t.Fatalf("the fixture did not reach the state under test: cause is %q, want %q",
			parked.QueueCause, CauseDigHoldsParking)
	}

	// THE ONLY EVENT: the foreign dig lets go. No bin moves, nothing terminates.
	d.maybeReleaseDigOnLastBlockerOut(sib.ID)

	woken, err := db.GetOrder(legs[0].ID)
	testutil.MustNoErr(t, err, "reload the leg after the dig released")
	if woken.DeliveryNode == "" {
		t.Fatalf("the leg is still parked (cause %q) after the dig holding its parking released %s. "+
			"That release IS this cause's releaser — a robot standing in a lane holding a blocker "+
			"with two free slots in front of it, waiting for the 60-second floor to notice",
			woken.QueueCause, sib.Name)
	}
	inSibling := false
	for _, s := range sibSlots {
		if woken.DeliveryNode == s.Name {
			inSibling = true
		}
	}
	if !inSibling {
		t.Errorf("the leg woke onto %q, which is not one of %s's slots — it was released, but not "+
			"into the space that actually freed", woken.DeliveryNode, sib.Name)
	}
	_ = dug
}

// TestGroupTrigger_EntrantDwellerIsWokenBySiblingLane pins that
// DwellerLanesSharingGroupWith returns an entrant dweller's lane (a robot waiting
// to be let into a lane) when a sibling lane in its group changes, not only the
// lanes of dig legs whose wait gates an append. It calls the function directly;
// production wakes a group through EvaluateGroupReleases.
//
// MUTATION: restore a skip of every waiter that does not dwell in its lane
// (dwellsInItsLane) in DwellerLanesSharingGroupWith: this fires.
func TestGroupTrigger_EntrantDwellerIsWokenBySiblingLane(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// Two lanes in ONE group: the dweller waits outside the wall lane, and the
	// event happens over in the park lane.
	wall, park, w, p, _ := clearLaneFixture(t, db, "GTRIG")
	line := lineNode(t, db, "GTRIG-LINE")

	deep := stageDeeperBlocker(t, db, d, line, w[2], "gtrig-deep")
	_ = deep
	// A plain store is a group drop; the sibling lane declares another payload so only this lane takes it.
	dweller := stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, wall))
	if !IsGateStaged(dweller) {
		t.Fatalf("fixture: the dweller must be gate-staged (wait_index=%d)", dweller.WaitIndex)
	}
	markStaged(t, db, dweller.ID)

	// IT IS AN ENTRANT, NOT AN OUTBOUND DWELL. Asserted, because the whole claim
	// is about the population the old filter excluded — if this dweller happened
	// to be an outbound one the test would pass with the filter restored and
	// prove nothing.
	var steps []resolvedStep
	testutil.MustNoErr(t, json.Unmarshal([]byte(dweller.StepsJSON), &steps), "parse the dweller's plan")
	_, dwells, err := d.dwellsInItsLane(steps, dweller.WaitIndex)
	testutil.MustNoErr(t, err, "read the dweller's wait")
	if dwells {
		t.Fatal("fixture: this dweller gates an APPEND, so it is an outbound dwell — the old filter " +
			"would have kept it and this test would not be about the gap")
	}

	// A slot frees in the SIBLING lane. That is the event, and its node is in the
	// park lane, nowhere near the dweller's.
	lanes := d.DwellerLanesSharingGroupWith(p[0].ID)

	found := false
	for _, id := range lanes {
		if id == wall.ID {
			found = true
		}
	}
	if !found {
		t.Errorf("a change at %s (lane %s) did not re-ask %s, where a robot is standing outside "+
			"waiting to get in — got lanes %v. An entrant dweller waits for the 60-second floor "+
			"instead of for the event that actually changed its answer",
			p[0].Name, park.Name, wall.Name, lanes)
	}
}

// TestNodeIDsForOrder_IncludesTheLaneItWaitedOn pins that a gate-staged order's
// keys include the lane it waited on. Its WaitLane is not necessarily either
// endpoint (a spliced plan can wait on a lane it picks from on the way somewhere
// else), and that lane's queue is the one its terminal event shortens.
//
// MUTATION: delete the wait-step walk in NodeIDsForOrder: the dweller's own lane is absent and this fires.
func TestNodeIDsForOrder_IncludesTheLaneItWaitedOn(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, _, w, _, _ := clearLaneFixture(t, db, "NIDW")
	line := lineNode(t, db, "NIDW-LINE")

	deep := stageDeeperBlocker(t, db, d, line, w[2], "nidw-deep")
	_ = deep
	// A plain store is a group drop; the sibling lane declares another payload so only this lane takes it.
	dweller := stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, wall))
	if !IsGateStaged(dweller) {
		t.Fatalf("fixture: the dweller must be gate-staged (wait_index=%d)", dweller.WaitIndex)
	}

	got := d.NodeIDsForOrder(dweller.ID)
	for _, id := range got {
		if id == wall.ID {
			return
		}
	}
	t.Errorf("NodeIDsForOrder(%d) = %v, which omits lane %s (%d) — the lane this order's robot is "+
		"parked outside. When it goes terminal, the one place that certainly wants re-asking is "+
		"the lane whose queue just got shorter", dweller.ID, got, wall.Name, wall.ID)
}

// TestGateKeysForOrder_AgreesWithTheKeysOneAtATime pins the terminal triggers'
// one read (GateKeysForOrder) to the keys as the gate made them one at a time:
// LaneIDsForOrder's lanes, each with GroupIDForLane, then NodeIDsForOrder's
// nodes, each through GateKeysForNode, in that order. Over a gate-staged store
// (a lane slot drop and a wait on its lane), the order staged deeper in the same
// lane, an order bound for a name Core has not got, and an order that does not
// exist. The want column names the dweller's wait lane among its keys, so a
// fixture that stops building a wait fails here rather than agreeing vacuously.
func TestGateKeysForOrder_AgreesWithTheKeysOneAtATime(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, _, w, _, _ := clearLaneFixture(t, db, "GKFO")
	line := lineNode(t, db, "GKFO-LINE")
	deep := stageDeeperBlocker(t, db, d, line, w[2], "gkfo-deep")
	dweller := stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, wall))
	if !IsGateStaged(dweller) {
		t.Fatalf("fixture: the dweller must be gate-staged (wait_index=%d)", dweller.WaitIndex)
	}
	nowhere := mkPlainOrder(t, db, "gkfo-nowhere", protocol.OrderTypeStore, "", "GKFO-NOPE")

	oneAtATime := func(orderID int64) (lanes, keys []GateKey) {
		for _, laneID := range d.LaneIDsForOrder(orderID) {
			lanes = append(lanes, GateKey{Lane: laneID, Group: d.GroupIDForLane(laneID)})
		}
		for _, nodeID := range d.NodeIDsForOrder(orderID) {
			l, g := d.GateKeysForNode(nodeID)
			keys = append(keys, GateKey{Lane: l, Group: g})
		}
		return lanes, keys
	}
	for _, c := range []struct {
		name     string
		id       int64
		wantLane int64 // a lane the lane keys must name; 0: none asked
	}{
		{"the dweller", dweller.ID, wall.ID},
		{"the deeper store", deep.ID, 0},
		{"bound for nowhere", nowhere.ID, 0},
		{"no such order", 1 << 40, 0},
	} {
		wantLanes, wantKeys := oneAtATime(c.id)
		gotLanes, gotKeys := d.GateKeysForOrder(c.id)
		if !reflect.DeepEqual(gotLanes, wantLanes) || !reflect.DeepEqual(gotKeys, wantKeys) {
			t.Errorf("%s: GateKeysForOrder = %v, %v; one at a time %v, %v", c.name, gotLanes, gotKeys, wantLanes, wantKeys)
		}
		if c.wantLane == 0 {
			continue
		}
		named := false
		for _, k := range gotLanes {
			named = named || k.Lane == c.wantLane
		}
		if !named {
			t.Errorf("%s: the lane keys %v do not name lane %d", c.name, gotLanes, c.wantLane)
		}
	}
}

// afterEntryWait checks a dig leg's plan opens with the gate's wait at the mark
// of the lane it digs (every lane entry goes through the gate; its own dig
// exempts it, so it is released at once) and returns the plan after that wait.
func afterEntryWait(t *testing.T, steps []resolvedStep, lane int64) []resolvedStep {
	t.Helper()
	if len(steps) == 0 || steps[0].Action != protocol.ActionWait || steps[0].WaitKind != WaitKindLane ||
		steps[0].WaitLane != lane {
		t.Fatalf("the leg's plan %+v does not open with the gate's wait for lane %d", steps, lane)
	}
	return steps[1:]
}
