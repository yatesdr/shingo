//go:build docker

package dispatch

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"shingo/protocol"
	"shingocore/fleet/seerrds"
	"shingocore/internal/testdb"
	"shingocore/rds"
	"shingocore/store"
	"shingocore/store/orders"
)

// One decider for every append. A gate wait's precondition is internal to Core
// (lane claim, robot inside, slot reachable) and only the evaluator knows when
// it holds; a station wait's precondition is physical at a station (a bin
// loaded, a manifest known) and only the station knows. HandleOrderRelease
// appends a station wait only.

// TestGateWait_StationReleaseIsRefused drives the invitation and then the
// click: RDS reports WAITING, MapState makes it staged, Core writes it and
// tells the station, the board renders RELEASE, and the station's OrderRelease
// passes the `staged` precondition. The staged transition (lifecycle.MarkStaged,
// as handleVendorStatusChange calls it) is asserted before the release is
// sent, so a refusal on the status precondition cannot pass for the fence.
//
// MUTATION: delete the IsGateStaged refusal in HandleOrderRelease; the release
// appends the [pickup, dropoff] tail and "append calls = 0" fires.
func TestGateWait_StationReleaseIsRefused(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneID, _, s1 := gateRetrieveLane(t, db, "GCFENCE", "GCFENCE-WAIT")
	line := lineNode(t, db, "GCFENCE-LINE")

	// A dig holds the lane, so the retrieve pre-positions and dwells on its wait.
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
	if n := len(backend.ReleaseCalls()); n != 0 {
		t.Fatalf("append calls after dispatch = %d, want 0 — a dig-held retrieve holds its tail", n)
	}

	// ── The invitation ────────────────────────────────────────────────────
	// The robot reaches the wait point. RDS calls that WAITING.
	if mapped := seerrds.MapState(string(rds.StateWaiting)); protocol.Status(mapped) != protocol.StatusStaged {
		t.Fatalf("MapState(WAITING) = %q, want %q — the invitation chain starts here and this test "+
			"depends on it", mapped, protocol.StatusStaged)
	}
	parked, err := db.GetOrder(order.ID)
	if err != nil {
		t.Fatalf("reload before staging: %v", err)
	}
	// Both transitions: `staged` is not reachable from `dispatched`
	// (protocol/types.go). The robot drives to the wait point (in_transit)
	// before it parks on the Wait block; skipping the drive would let the
	// release bounce on its own status check.
	if err := d.lifecycle.MarkInTransit(parked, "ROBOT-1", "fleet", protocol.OrderUpdate{}); err != nil {
		t.Fatalf("mark in_transit (the robot driving to the wait point): %v", err)
	}
	if err := d.lifecycle.MarkStaged(parked, "fleet", protocol.OrderUpdate{}); err != nil {
		t.Fatalf("mark staged (the transition handleVendorStatusChange makes): %v", err)
	}

	// Precondition, not an assertion about the fence: the release must arrive
	// at an order Core advertised.
	advertised, err := db.GetOrder(order.ID)
	if err != nil {
		t.Fatalf("reload after staging: %v", err)
	}
	if advertised.Status != protocol.StatusStaged {
		t.Fatalf("order status = %s, want staged — without it HandleOrderRelease bounces on its own "+
			"status check and this test proves nothing about the gate", advertised.Status)
	}
	if !IsGateStaged(advertised) {
		t.Fatalf("order must read as gate-staged (steps=%q wait=%d vendor=%q)",
			advertised.StepsJSON, advertised.WaitIndex, advertised.VendorOrderID)
	}

	// ── The click ─────────────────────────────────────────────────────────
	// A real station envelope: RoleEdge with the owning station, so checkOwnership
	// does its genuine comparison rather than being waved through as RoleCore.
	env := d.syntheticEnvelope(advertised.StationUID)
	d.HandleOrderRelease(env, &protocol.OrderRelease{OrderUUID: advertised.EdgeUUID})

	// The assertion: nobody but the evaluator advances a gate wait.
	if n := len(backend.ReleaseCalls()); n != 0 {
		t.Fatalf("append calls after the station release = %d, want 0 — a station popped a wait whose "+
			"precondition is a lane it cannot see. The robot enters a lane Core has not cleared", n)
	}
	after, err := db.GetOrder(order.ID)
	if err != nil {
		t.Fatalf("reload after release: %v", err)
	}
	if after.WaitIndex != 0 {
		t.Errorf("wait_index = %d, want 0 — the refusal must leave the wait unconsumed so the "+
			"evaluator can still advance it", after.WaitIndex)
	}
	if !IsGateStaged(after) {
		t.Error("the order must still read as gate-staged after a refused release")
	}

	// And the evaluator still can: the refusal fences the station, not the lane.
	d.laneLock.Unlock(laneID, digger.ID)
	d.EvaluateLaneReleases(laneID)
	if n := len(backend.ReleaseCalls()); n != 1 {
		t.Fatalf("append calls after the dig cleared = %d, want 1 — refusing the station must not "+
			"strand the order; the evaluator is the decider, not a second refuser", n)
	}
}

// TestStationWait_ReleaseStillWorks is the other half: a coordinated order's
// waits are station waits (its plan is Edge-authored and its preconditions are
// physical at the station), so the fence does not touch it. IsGateStaged reads
// the wait, which is unstamped on an Edge-authored plan
// (lane_gate_wait_kind_docker_test.go holds a plan with both).
//
// MUTATION: widen the fence from IsGateStaged(order) to `order.StepsJSON != ""`;
// "append calls = 1" fires, since every coordinated order carries steps.
func TestStationWait_ReleaseStillWorks(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	storageNode, lineNode, bp := testdb.SetupTestData(t, db)
	createTestBinAtNode(t, db, bp.Code, storageNode.ID, "FENCE-STATION-BIN")

	env := testEnvelope()
	o := submitComplexAndDispatch(t, d, db, env, &protocol.ComplexOrderRequest{
		OrderUUID:   "fence-station-wait",
		PayloadCode: bp.Code,
		Quantity:    1,
		Steps: []protocol.ComplexOrderStep{
			{Action: "pickup", Node: storageNode.Name},
			{Action: "wait"},
			{Action: "dropoff", Node: lineNode.Name},
		},
	})
	if o.VendorOrderID == "" {
		t.Fatalf("complex order was not dispatched (status %s)", o.Status)
	}
	if IsGateStaged(o) {
		t.Fatal("a coordinated order must never read as gate-staged — its waits belong to the station")
	}
	// Same two transitions as the gate case: the robot drives to the line, then
	// dwells there awaiting the operator. `staged` is HandleOrderRelease's
	// precondition and it is not reachable from `dispatched`.
	if err := d.lifecycle.MarkInTransit(o, "ROBOT-2", "fleet", protocol.OrderUpdate{}); err != nil {
		t.Fatalf("mark in_transit: %v", err)
	}
	if err := d.lifecycle.MarkStaged(o, "fleet", protocol.OrderUpdate{}); err != nil {
		t.Fatalf("mark staged: %v", err)
	}
	before := len(backend.ReleaseCalls())

	d.HandleOrderRelease(env, &protocol.OrderRelease{OrderUUID: o.EdgeUUID})

	if n := len(backend.ReleaseCalls()); n != before+1 {
		t.Fatalf("append calls = %d, want %d — the station's own wait must still be releasable by the "+
			"station. The fence is scoped to gate waits, not to this handler", n, before+1)
	}
}

// TestGateTail_StaleStructDoesNotDoubleAppend pins the durable half of the
// valve/evaluator guard: the two serialize on one per-lane key, and the one
// that waited learns what the other did only by a reload. An in-memory order
// says wait_index 0 while the row says 1; appending on the stale struct is a
// duplicate tail (SEER rejects duplicate block ids). It is not raced: the
// per-lane mutex is not reentrant, so a deterministic red would deadlock.
//
// MUTATION: delete the reload guard at the top of appendGateTail; the append
// goes out on the stale struct and the append-count assertion fires.
func TestGateTail_StaleStructDoesNotDoubleAppend(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	_, _, s1 := gateRetrieveLane(t, db, "GCSTALE", "GCSTALE-WAIT")
	line := lineNode(t, db, "GCSTALE-LINE")

	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = OrderTypeRetrieve
		o.SourceNode = s1.Name
		o.DeliveryNode = line.Name
		o.Status = "pending"
	})
	if _, err := d.DispatchDirect(order, s1, line); err != nil {
		t.Fatalf("DispatchDirect: %v", err)
	}

	// The lane was clear, so the valve already appended and sealed. That is the
	// durable state an evaluator pass would have left behind had it won the race.
	sealed, err := db.GetOrder(order.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if sealed.WaitIndex != 1 {
		t.Fatalf("fixture: wait_index = %d, want 1 — nothing has appended, so there is no second "+
			"append for this test to refuse", sealed.WaitIndex)
	}
	before := len(backend.ReleaseCalls())

	// The other writer's view: the struct it built before the row moved.
	stale := *sealed
	stale.WaitIndex = 0
	if !IsGateStaged(&stale) {
		t.Fatal("fixture: the stale struct must read as still awaiting a tail, or the guard under " +
			"test is not the thing being exercised")
	}

	if err := d.appendGateTail(&stale, "stale-struct probe"); !errors.Is(err, ErrAppendNotOwed) {
		t.Fatalf("appendGateTail on a stale struct returned %v — it should decline with "+
			"ErrAppendNotOwed, which every caller stops on quietly", err)
	}

	if n := len(backend.ReleaseCalls()); n != before {
		t.Fatalf("append calls = %d, want 0 — the tail went out twice for one order. The second "+
			"carries block ids the first already used, which SEER rejects outright", n-before)
	}
	final, err := db.GetOrder(order.ID)
	if err != nil {
		t.Fatalf("reload after probe: %v", err)
	}
	if final.WaitIndex != 1 {
		t.Errorf("wait_index = %d, want 1 — a declined append must not advance the row", final.WaitIndex)
	}
}

// onlyOrderError pulls the single order.error reply out of the outbox and
// returns its payload. Fatal on none or more than one: the refusal must
// speak (a silent drop leaves the Edge row staged with no chip and no
// retry), and speak once.
func onlyOrderError(t *testing.T, db *store.DB) protocol.OrderError {
	t.Helper()
	msgs, err := db.ListPendingOutbox(50)
	if err != nil {
		t.Fatalf("list outbox: %v", err)
	}
	var found []protocol.OrderError
	for _, m := range msgs {
		if m.MsgType != "order.error" {
			continue
		}
		var env protocol.Envelope
		if uErr := json.Unmarshal(m.Payload, &env); uErr != nil {
			t.Fatalf("unmarshal outbox envelope: %v", uErr)
		}
		var p protocol.OrderError
		if uErr := json.Unmarshal(env.Payload, &p); uErr != nil {
			t.Fatalf("unmarshal order.error payload: %v", uErr)
		}
		found = append(found, p)
	}
	if len(found) != 1 {
		t.Fatalf("order.error replies = %d, want exactly 1 — a refused release must come back to "+
			"the station that clicked it, exactly once", len(found))
	}
	return found[0]
}

// TestGateWait_StationReleaseIsRefusedAsInvalidState pins the wire half: the
// refusal is an order.error coded "invalid_state", one of the Edge
// HandleOrderError's two non-terminal arms (with `manifest_sync_failed`); any
// other code terminalizes the Edge row while Core holds a robot at a gate. The
// code is a literal on both sides, so this test holds it; the detail, shown to
// the operator, is asserted loosely ("waiting on a lane").
//
// MUTATION: change the fence's sendError code in complex_release.go from
// "invalid_state"; the code assertion fires and the append test stays green.
func TestGateWait_StationReleaseIsRefusedAsInvalidState(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	laneID, _, s1 := gateRetrieveLane(t, db, "GCWIRE", "GCWIRE-WAIT")
	line := lineNode(t, db, "GCWIRE-LINE")

	// A dig holds the lane, so the retrieve pre-positions and dwells on its wait.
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

	// The same invitation the sibling test drives: the robot reaches the wait
	// point, RDS says WAITING, Core writes `staged` and advertises a release.
	// Both transitions, because `staged` is not reachable from `dispatched`.
	parked, err := db.GetOrder(order.ID)
	if err != nil {
		t.Fatalf("reload before staging: %v", err)
	}
	if err := d.lifecycle.MarkInTransit(parked, "ROBOT-1", "fleet", protocol.OrderUpdate{}); err != nil {
		t.Fatalf("mark in_transit: %v", err)
	}
	if err := d.lifecycle.MarkStaged(parked, "fleet", protocol.OrderUpdate{}); err != nil {
		t.Fatalf("mark staged: %v", err)
	}
	advertised, err := db.GetOrder(order.ID)
	if err != nil {
		t.Fatalf("reload after staging: %v", err)
	}

	// Precondition: without a staged, gate-staged order the release bounces on
	// the status precondition, which also replies invalid_state, and this test
	// would pass on the wrong refusal.
	if advertised.Status != protocol.StatusStaged {
		t.Fatalf("order status = %s, want staged", advertised.Status)
	}
	if !IsGateStaged(advertised) {
		t.Fatalf("order must read as gate-staged (steps=%q wait=%d vendor=%q)",
			advertised.StepsJSON, advertised.WaitIndex, advertised.VendorOrderID)
	}

	d.HandleOrderRelease(d.syntheticEnvelope(advertised.StationUID),
		&protocol.OrderRelease{OrderUUID: advertised.EdgeUUID})

	reply := onlyOrderError(t, db)
	if reply.OrderUUID != advertised.EdgeUUID {
		t.Errorf("reply order_uuid = %q, want the released order %q", reply.OrderUUID, advertised.EdgeUUID)
	}
	if reply.ErrorCode != "invalid_state" {
		t.Errorf("error_code = %q, want \"invalid_state\" — it is the only code besides "+
			"manifest_sync_failed that Edge handles NON-terminally (edge_handler.go "+
			"HandleOrderError). Any other value routes to HandleDispatchReply/ReplyError and "+
			"kills the Edge mirror while Core's order lives on holding a robot at the gate — the "+
			"ALN_003 divergence", reply.ErrorCode)
	}
	if !strings.Contains(reply.Detail, "waiting on a lane") {
		t.Errorf("detail = %q, want it to say the order is waiting on a lane — Edge shows this "+
			"string to the operator verbatim (prefixed \"Core rejected the release: \"), and it is "+
			"the only thing that tells them their button did nothing for a reason they cannot see "+
			"from the station", reply.Detail)
	}
}
