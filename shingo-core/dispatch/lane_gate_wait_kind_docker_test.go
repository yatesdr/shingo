//go:build docker

package dispatch

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// lane_gate_wait_kind_docker_test.go — the fence keys on the step's wait kind, not
// on the order: one coordinated plan holding an operator wait then a lane wait,
// walked through both positions:
//
//	wait_index 0 → parked at the OPERATOR wait → the station may release,
//	               the evaluator must be blind to it
//	wait_index 1 → parked at the LANE wait     → the station is refused,
//	               the evaluator must see it
//
// The plan is hand-built, so the fence is tested independently of the splice.

func TestWaitKind_FenceHoldsBothWaysOnOneCoordinatedPlan(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	_, laneID, _ := gatedLane(t, db, "WK-BOTH", "WK-BOTH"+"-WAIT")
	slots := laneSlots(t, db, laneID)
	target := slots[1] // the deeper slot; any slot of this lane will do
	line := lineNode(t, db, "WK-BOTH-LINE")

	// [pickup@line, wait(operator, bare), wait@gate(lane), dropoff@slot]
	//
	// The operator wait is BARE, which is the shape Edge emits for a "tooling
	// done" gate — and the shape most likely to break the wait numbering, since
	// it produces no RDS block.
	plan := []resolvedStep{
		{Action: protocol.ActionPickup, Node: line.Name},
		{Action: protocol.ActionWait},
		{Action: protocol.ActionWait, Node: "WK-BOTH-GATE", WaitKind: WaitKindLane, WaitLane: laneID},
		{Action: protocol.ActionDropoff, Node: target.Name},
	}
	planJSON, err := json.Marshal(plan)
	testutil.MustNoErr(t, err, "marshal plan")

	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "wk-both"
		o.StationUID = "line-1"
		o.Coordinated = true
		o.SourceNode = line.Name
		o.DeliveryNode = target.Name
		o.Status = protocol.StatusStaged
	})
	testutil.MustNoErr(t, db.UpdateOrderStepsJSON(order.ID, string(planJSON)), "persist plan")
	// A vendor order is the robot-committed witness IsGateStaged keeps.
	testutil.MustNoErr(t, db.UpdateOrderVendor(order.ID, "WK-BOTH-V1", "CREATED", ""), "set vendor order")

	// ── Position 1: parked at the OPERATOR wait ───────────────────────────
	atOperator, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload")
	if atOperator.WaitIndex != 0 {
		t.Fatalf("fixture: wait_index = %d, want 0", atOperator.WaitIndex)
	}
	if IsGateStaged(atOperator) {
		t.Fatal("a coordinated order parked at its OPERATOR wait read as gate-staged. The predicate " +
			"must name the wait the order is at, not the fact that the plan contains a lane wait " +
			"somewhere — the station owns this one")
	}

	// The evaluator must be blind to it. This is the direction that has no
	// operator-visible symptom: an evaluator that saw this order would append
	// past a wait a human still owes, silently.
	cands := stagedOnLane(t, d, mustNode(t, db, laneID))
	if containsOrder(cands, order.ID) {
		t.Fatal("the lane evaluator listed an order parked at an OPERATOR wait as its candidate. It " +
			"would append past a wait a human owes — and would run rebindGatedDropoff first, " +
			"re-aiming an authored final dropoff at a lane slot")
	}

	// The station's own release still appends only up to the lane wait.
	// The lane is held by a dig, so the order stops there and position 2
	// has an order to look at; with the lane free the station's append is
	// the lane's own event and the gate releases it through at once
	// (TestC2bPin_ASwapsLaneReturnIsReleasedByItsOwnEventNotTheFloor).
	digger := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "wk-both-digger" })
	if !d.laneLock.TryLock(laneID, digger.ID) {
		t.Fatal("fixture: the dig could not take the free lane")
	}
	before := len(backend.ReleaseCalls())
	env := d.syntheticEnvelope(atOperator.StationUID)
	d.HandleOrderRelease(env, &protocol.OrderRelease{OrderUUID: atOperator.EdgeUUID})
	if n := len(backend.ReleaseCalls()); n != before+1 {
		t.Fatalf("append calls after the station released its OWN wait = %d, want %d — the fence is "+
			"scoped to lane waits and must not swallow the station's", n, before+1)
	}

	// ── Position 2: the same order, now parked at the LANE wait ───────────
	atLane, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload after operator release")
	if atLane.WaitIndex != 1 {
		t.Fatalf("wait_index = %d, want 1 — the operator's release should have consumed exactly its "+
			"own wait", atLane.WaitIndex)
	}
	if !IsGateStaged(atLane) {
		t.Fatalf("the same order, now parked at its LANE wait, does not read as gate-staged "+
			"(steps=%q wait=%d vendor=%q). Nothing else can release it: only the evaluator knows "+
			"whether the lane is safe", atLane.StepsJSON, atLane.WaitIndex, atLane.VendorOrderID)
	}

	// Now the evaluator sees it.
	cands = stagedOnLane(t, d, mustNode(t, db, laneID))
	if !containsOrder(cands, order.ID) {
		t.Fatal("the lane evaluator cannot see an order parked at ITS wait. Nothing else advances a " +
			"lane wait, so the robot dwells until a person finds it")
	}

	// And the station is now refused.
	before = len(backend.ReleaseCalls())
	d.HandleOrderRelease(env, &protocol.OrderRelease{OrderUUID: atLane.EdgeUUID})
	if n := len(backend.ReleaseCalls()); n != before {
		t.Fatalf("append calls after the station released a LANE wait = %d, want %d — a station "+
			"advanced a wait whose precondition is a lane it cannot see, and the robot enters a lane "+
			"Core has not cleared", n, before)
	}
	final, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload after refused release")
	if final.WaitIndex != 1 {
		t.Errorf("wait_index = %d, want 1 — a refused release must leave the wait unconsumed for the "+
			"evaluator", final.WaitIndex)
	}
}

// TestWaitKind_ValveAuthoredOrdersAreUnmoved pins the valve's own shapes through
// the real dispatch path: gate-staged at wait_index 0 and not gate-staged once
// sealed.
func TestWaitKind_ValveAuthoredOrdersAreUnmoved(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneID, _, s1 := gateRetrieveLane(t, db, "WK-VALVE", "WK-VALVE-WAIT")
	line := lineNode(t, db, "WK-VALVE-LINE")

	// A dig holds the lane so the retrieve dwells rather than sealing at once.
	digger := testdb.CreateOrder(t, db)
	if !d.laneLock.TryLock(laneID, digger.ID) {
		t.Fatal("TryLock on a free lane must succeed")
	}

	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = OrderTypeRetrieve
		o.SourceNode = s1.Name
		o.DeliveryNode = line.Name
		o.Status = "pending"
	})
	if _, err := d.DispatchDirect(order, s1, line); err != nil {
		t.Fatalf("DispatchDirect: %v", err)
	}

	dwelling, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload")
	if !IsGateStaged(dwelling) {
		t.Fatalf("a valve-authored retrieve dwelling at its gate is not gate-staged "+
			"(steps=%q wait=%d vendor=%q) — the valve must stamp the wait it mints",
			dwelling.StepsJSON, dwelling.WaitIndex, dwelling.VendorOrderID)
	}

	// The stamp is on the persisted plan, not merely on the in-memory one.
	var persisted []resolvedStep
	testutil.MustNoErr(t, json.Unmarshal([]byte(dwelling.StepsJSON), &persisted), "parse persisted plan")
	w, ok := waitAt(persisted, dwelling.WaitIndex)
	if !ok || w.WaitKind != WaitKindLane || w.WaitLane != laneID {
		t.Errorf("persisted wait = %+v (ok=%v), want WaitKind %q and lane %d — steps_json is what "+
			"survives a restart, so the stamp has to be in it", w, ok, WaitKindLane, laneID)
	}

	// Sealed: the evaluator appends the tail, wait_index moves past the only
	// wait, and the order stops being gate-staged.
	d.laneLock.Unlock(laneID, digger.ID)
	d.EvaluateLaneReleases(laneID)

	sealed, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload after release")
	if sealed.WaitIndex != 1 {
		t.Fatalf("wait_index = %d, want 1 — the evaluator should have appended the tail", sealed.WaitIndex)
	}
	if IsGateStaged(sealed) {
		t.Error("a sealed order still reads as gate-staged. wait_index has moved past the plan's only " +
			"wait, so there is no wait to be parked at — every owner guard would read it as Core's forever")
	}
}

// TestWaitKind_UnstampedLaneWaitIsNotSilentlyRescued pins that an unstamped wait
// on a plain order reads as an operator wait: there is no fallback deriving a lane
// wait from !Coordinated, wait_index 0 and a plan. Every producer of lane waits
// (the valve and the splice) stamps; a fallback would make a missing stamp look
// like it worked on the one path where the old derivation agrees, and the bug
// would surface later as a fence that does not hold.
func TestWaitKind_UnstampedLaneWaitIsNotSilentlyRescued(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_ = d

	// Exactly the shape the fallback described: plain, one wait, index 0, a
	// vendor order — but the wait is unstamped.
	plan := []resolvedStep{
		{Action: protocol.ActionPickup, Node: "SRC"},
		{Action: protocol.ActionWait, Node: "GATE"},
		{Action: protocol.ActionDropoff, Node: "DEST"},
	}
	planJSON, err := json.Marshal(plan)
	testutil.MustNoErr(t, err, "marshal")
	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "wk-unstamped"
		o.StationUID = "line-1"
	})
	testutil.MustNoErr(t, db.UpdateOrderStepsJSON(order.ID, string(planJSON)), "persist plan")
	testutil.MustNoErr(t, db.UpdateOrderVendor(order.ID, "WK-UNSTAMPED-V1", "CREATED", ""), "set vendor")
	fresh, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload")

	if IsGateStaged(fresh) {
		t.Fatal("an UNSTAMPED wait was read as a lane wait. That is the deleted fallback arm coming " +
			"back: it reconstructs the old answer from order-shaped evidence, so a producer that " +
			"forgets to stamp looks correct on the plain path and breaks the fence everywhere else")
	}
}

// mustNode resolves a node by id or fails the test.
func mustNode(t *testing.T, db *store.DB, id int64) *nodes.Node {
	t.Helper()
	n, err := db.GetNode(id)
	if err != nil || n == nil {
		t.Fatalf("get node %d: %v", id, err)
	}
	return n
}

func containsOrder(cands []gateCandidate, orderID int64) bool {
	for _, c := range cands {
		if c.order.ID == orderID {
			return true
		}
	}
	return false
}

// stagedOnLane is the group evaluator's candidates (gateStagedForGroup) that
// wait for lane: the per-lane view these tests read, through the derivation a
// release runs.
func stagedOnLane(t *testing.T, d *Dispatcher, lane *nodes.Node) []gateCandidate {
	t.Helper()
	if lane.ParentID == nil {
		t.Fatalf("fixture: lane %s stands in no group", lane.Name)
	}
	cands, _, err := d.gateStagedForGroup(*lane.ParentID)
	testutil.MustNoErr(t, err, "gateStagedForGroup")
	var out []gateCandidate
	for _, c := range cands {
		if c.lane.ID == lane.ID {
			out = append(out, c)
		}
	}
	return out
}
