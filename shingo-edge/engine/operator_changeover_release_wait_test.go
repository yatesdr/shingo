package engine

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/messaging"
)

// findOutboxByType returns the pending outbox messages of the given type, for
// asserting the envelopes ReleaseChangeoverWait queued.
func findOutboxByType(t *testing.T, db *store.DB, msgType string) []messaging.Message {
	t.Helper()
	msgs, err := db.ListPendingOutbox(100)
	if err != nil {
		t.Fatalf("ListPendingOutbox: %v", err)
	}
	var matches []messaging.Message
	for _, m := range msgs {
		if m.MsgType == msgType {
			matches = append(matches, m)
		}
	}
	return matches
}

// decodeOrderRelease unmarshals an outbox row into an OrderRelease envelope
// and the inner payload.
func decodeOrderRelease(t *testing.T, msg messaging.Message) protocol.OrderRelease {
	t.Helper()
	var env protocol.Envelope
	testutil.MustNoErr(t, json.Unmarshal(msg.Payload, &env), "unmarshal envelope")
	if env.Type != protocol.TypeOrderRelease {
		t.Fatalf("envelope.Type = %q, want %q", env.Type, protocol.TypeOrderRelease)
	}
	var rel protocol.OrderRelease
	testutil.MustNoErr(t, env.DecodePayload(&rel), "decode OrderRelease")
	return rel
}

// TestReleaseChangeoverWait_RoutesThroughLinesideRelease: ReleaseChangeoverWait
// releases a staged evacuation order through ReleaseOrderWithLineside, with a
// disposition read from the node's runtime cache: RemainingUOPCached > 0 sends
// the partial back with that count, 0 is release_empty. The scenario seeds 50,
// so this is the partial path (TestReleaseChangeoverWait_AutoDetectEmpty has the
// zero one), and the envelope carries a non-nil remaining_uop.
//
// Scar: the release called orderMgr.ReleaseOrder with no remaining_uop, so Core
// never synced the manifest and evacuated bins reached the supermarket with
// stale state the bin loader could not move.
func TestReleaseChangeoverWait_RoutesThroughLinesideRelease(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenario(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Start changeover — Phase 3 creates Order A (staging) + Order B (swap
	// with embedded wait). Order B is the evacuation order whose release we
	// care about for the manifest-clear bug fix.
	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "release-wait reroute")
	if err != nil {
		t.Fatalf("start changeover: %v", err)
	}

	task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if err != nil {
		t.Fatalf("get node task: %v", err)
	}
	if task.OldMaterialReleaseOrderID == nil {
		t.Fatal("expected Order B (OldMaterialReleaseOrderID) to be set after Phase 3 swap start")
	}
	orderB, err := db.GetOrder(*task.OldMaterialReleaseOrderID)
	if err != nil {
		t.Fatalf("get order B: %v", err)
	}

	// Force Order B to staged so ReleaseChangeoverWait will pick it up. In
	// production the fleet tracker advances the order to staged when the
	// robot reports WAITING; the dispatcher-level test has no fleet wiring,
	// so we set it directly.
	testutil.MustNoErr(t, db.UpdateOrderStatus(orderB.ID, string(orders.StatusStaged)), "force order B staged")

	// Drain any pending outbox messages from the changeover-start phase so
	// we can assert exactly one OrderRelease lands from the wait release.
	pending, _ := db.ListPendingOutbox(100)
	for _, m := range pending {
		_ = db.AckOutbox(m.ID)
	}

	if _, err := eng.ReleaseChangeoverWait(processID, ReleaseDisposition{CalledBy: "test-operator"}); err != nil {
		t.Fatalf("ReleaseChangeoverWait: %v", err)
	}

	// Exactly one OrderRelease envelope queued — for Order B.
	releases := findOutboxByType(t, db, protocol.TypeOrderRelease)
	if len(releases) != 1 {
		t.Fatalf("OrderRelease envelopes queued: got %d, want 1", len(releases))
	}

	rel := decodeOrderRelease(t, releases[0])
	if rel.OrderUUID != orderB.UUID {
		t.Errorf("released OrderUUID = %q, want %q (Order B)", rel.OrderUUID, orderB.UUID)
	}
	// Auto-detect: scenario seeded RemainingUOPCached=50, so the evac
	// envelope should carry remaining_uop=50 and disposition=release_partial.
	// Without RemainingUOP being non-nil at all, Core can't sync the
	// manifest — that's the original bypass we lock against.
	if rel.RemainingUOP == nil {
		t.Fatal("OrderRelease.RemainingUOP = nil; manifest sync requires non-nil")
	}
	if *rel.RemainingUOP != 50 {
		t.Errorf("OrderRelease.RemainingUOP = %d, want 50 (auto-detected from runtime cache)", *rel.RemainingUOP)
	}
	if rel.Disposition == nil || rel.Disposition.Kind != protocol.DispositionReleasePartial {
		t.Errorf("OrderRelease.Disposition = %+v, want kind=release_partial", rel.Disposition)
	}

	// Order B should now be in_transit (release dispatched).
	got, _ := db.GetOrder(orderB.ID)
	if got.Status != orders.StatusInTransit {
		t.Errorf("order B status = %q, want %q", got.Status, orders.StatusInTransit)
	}
}

// TestReleaseChangeoverWait_AutoDetectEmpty: with the line empty
// (RemainingUOPCached=0) the evac is sent as release_empty (capture_lineside
// with empty captures, release_empty on the wire), so the manifest is cleared
// and the evac bin cannot land at OutboundDestination with a stale payload.
func TestReleaseChangeoverWait_AutoDetectEmpty(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenario(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Override seed: line is empty (operator finished consumption before
	// changeover).
	runtime, err := db.GetProcessNodeRuntime(nodeID)
	if err != nil {
		t.Fatalf("get runtime: %v", err)
	}
	testutil.MustNoErr(t, db.SetProcessNodeRuntime(nodeID, runtime.ActiveClaimID, 0), "set runtime to 0")

	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "auto-detect empty")
	if err != nil {
		t.Fatalf("start changeover: %v", err)
	}
	task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	orderB, _ := db.GetOrder(*task.OldMaterialReleaseOrderID)
	testutil.MustNoErr(t, db.UpdateOrderStatus(orderB.ID, string(orders.StatusStaged)), "force staged")
	pending, _ := db.ListPendingOutbox(100)
	for _, m := range pending {
		_ = db.AckOutbox(m.ID)
	}

	if _, err := eng.ReleaseChangeoverWait(processID, ReleaseDisposition{CalledBy: "test-operator"}); err != nil {
		t.Fatalf("ReleaseChangeoverWait: %v", err)
	}

	releases := findOutboxByType(t, db, protocol.TypeOrderRelease)
	if len(releases) != 1 {
		t.Fatalf("OrderRelease envelopes queued: got %d, want 1", len(releases))
	}
	rel := decodeOrderRelease(t, releases[0])
	if rel.RemainingUOP == nil {
		t.Fatal("RemainingUOP = nil; expected &0 for release_empty")
	}
	if *rel.RemainingUOP != 0 {
		t.Errorf("RemainingUOP = %d, want 0 (auto-detected empty)", *rel.RemainingUOP)
	}
	if rel.Disposition == nil || rel.Disposition.Kind != protocol.DispositionReleaseEmpty {
		t.Errorf("Disposition = %+v, want kind=release_empty", rel.Disposition)
	}
}

// TestReleaseChangeoverWait_NoStagedOrdersIsNoOp verifies that when there
// are no staged evacuation orders (e.g. all tasks are unchanged or already
// past staged), ReleaseChangeoverWait succeeds without touching the outbox.
func TestReleaseChangeoverWait_NoStagedOrdersIsNoOp(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, _, toStyleID := seedPhase3SwapScenario(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", "no-op release"); err != nil {
		t.Fatalf("start changeover: %v", err)
	}

	// Order B is in its initial post-start status (not yet staged), so
	// ReleaseChangeoverWait should iterate, see no staged orders, and exit.
	pending, _ := db.ListPendingOutbox(100)
	for _, m := range pending {
		_ = db.AckOutbox(m.ID)
	}

	if _, err := eng.ReleaseChangeoverWait(processID, ReleaseDisposition{CalledBy: "test-operator"}); err != nil {
		t.Fatalf("ReleaseChangeoverWait: %v", err)
	}

	releases := findOutboxByType(t, db, protocol.TypeOrderRelease)
	if len(releases) != 0 {
		t.Errorf("expected 0 OrderRelease envelopes for no-staged-orders case, got %d", len(releases))
	}
}

// TestReleaseChangeoverWait_PartialFailureSurfacesError: when one task's
// release fails, ReleaseChangeoverWait returns an error naming the failed node
// (errors.Join), not a 200 OK over a bin whose manifest stayed stale.
func TestReleaseChangeoverWait_PartialFailureSurfacesError(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenario(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "partial failure")
	if err != nil {
		t.Fatalf("start changeover: %v", err)
	}

	task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if err != nil || task.OldMaterialReleaseOrderID == nil {
		t.Fatalf("expected task with OldMaterialReleaseOrderID; got err=%v task=%+v", err, task)
	}

	// Force Order B to staged so ReleaseChangeoverWait will pick it up.
	testutil.MustNoErr(t, db.UpdateOrderStatus(*task.OldMaterialReleaseOrderID, string(orders.StatusStaged)), "force order staged")

	// Inject a failure: orphan the order's ProcessNodeID so
	// ReleaseOrderWithLineside fails inside e.db.GetProcessNode. The order
	// itself still loads (the GetOrder at the top of the loop succeeds) but
	// the lineside path errors out, exercising the new failure-collection
	// code path.
	const orphanedNodeID int64 = 9999999
	if _, err := db.Exec("UPDATE orders SET process_node_id=$1 WHERE id=$2",
		orphanedNodeID, *task.OldMaterialReleaseOrderID); err != nil {
		t.Fatalf("orphan order's process node: %v", err)
	}

	_, gotErr := eng.ReleaseChangeoverWait(processID, ReleaseDisposition{CalledBy: "test-operator"})
	if gotErr == nil {
		t.Fatal("expected non-nil error from ReleaseChangeoverWait when a task fails; got nil (the swallow-and-lie regression)")
	}
	// The error message must mention the failed node so the operator/handler
	// can tell which bin needs attention.
	msg := gotErr.Error()
	if !contains(msg, task.NodeName) {
		t.Errorf("error %q does not mention failed node %q", msg, task.NodeName)
	}
}

// contains is a substring match, so this file needs no strings import.
func contains(s, substr string) bool {
	if len(substr) == 0 {
		return true
	}
	for i := 0; i+len(substr) <= len(s); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// TestReleaseChangeoverWait_SupplyManifestPreserved: with both legs staged, the
// operator's release sends two OrderRelease envelopes. The evac leg
// (OldMaterialReleaseOrderID) carries the operator's disposition
// (release_partial, count 47), which syncs Core's manifest; the supply leg
// (NextMaterialOrderID) carries no disposition and no RemainingUOP, so Core's
// SyncOrClearForReleased leaves its manifest alone.
//
// Scar: a changeover Release sent release_empty on a staged supply leg, zeroing
// its manifest before it reached the line: the bin landed empty, the lineside
// cache read 0, and consume drove the counter negative.
func TestReleaseChangeoverWait_SupplyManifestPreserved(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeTwoRobot)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "supply manifest preservation")
	if err != nil {
		t.Fatalf("start changeover: %v", err)
	}

	task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if err != nil {
		t.Fatalf("get node task: %v", err)
	}
	if task.OldMaterialReleaseOrderID == nil {
		t.Fatal("expected evac order (OldMaterialReleaseOrderID) to be set after Phase 3 swap start")
	}
	if task.NextMaterialOrderID == nil {
		t.Fatal("expected supply order (NextMaterialOrderID) to be set; this scenario assumes both legs exist")
	}

	evacOrder, err := db.GetOrder(*task.OldMaterialReleaseOrderID)
	if err != nil {
		t.Fatalf("get evac order: %v", err)
	}
	supplyOrder, err := db.GetOrder(*task.NextMaterialOrderID)
	if err != nil {
		t.Fatalf("get supply order: %v", err)
	}

	// Force both orders to staged. In production the fleet tracker
	// advances these as the robots dwell at their wait points; the
	// dispatcher-level test has no fleet wiring.
	testutil.MustNoErr(t, db.UpdateOrderStatus(evacOrder.ID, string(orders.StatusStaged)), "force evac staged")
	testutil.MustNoErr(t, db.UpdateOrderStatus(supplyOrder.ID, string(orders.StatusStaged)), "force supply staged")

	// Drain outbox so we can count exactly the envelopes produced.
	pending, _ := db.ListPendingOutbox(100)
	for _, m := range pending {
		_ = db.AckOutbox(m.ID)
	}

	// ─── The operator clicks Release. Both staged legs fire. ───
	partial := 47
	disp := ReleaseDisposition{
		Mode:         DispositionSendPartialBack,
		PartialCount: &partial,
		CalledBy:     "test-operator",
	}
	result, err := eng.ReleaseChangeoverWait(processID, disp)
	if err != nil {
		t.Fatalf("ReleaseChangeoverWait: %v", err)
	}
	if result.Released != 2 {
		t.Errorf("result.Released = %d, want 2: the evac and the supply each wait at the ready release", result.Released)
	}
	if result.Pending != 0 || result.Deferred != 0 {
		t.Errorf("result pending=%d deferred=%d, want 0 and 0", result.Pending, result.Deferred)
	}

	var evacRel, supplyRel *protocol.OrderRelease
	for _, m := range findOutboxByType(t, db, protocol.TypeOrderRelease) {
		rel := decodeOrderRelease(t, m)
		switch rel.OrderUUID {
		case evacOrder.UUID:
			evacRel = &rel
		case supplyOrder.UUID:
			supplyRel = &rel
		}
	}
	if evacRel == nil || supplyRel == nil {
		t.Fatalf("OrderRelease envelopes after click: evac %v supply %v, want one each", evacRel != nil, supplyRel != nil)
	}

	// Evac leg: disposition flows through with operator's partial count.
	if evacRel.Disposition == nil {
		t.Fatal("evac OrderRelease.Disposition = nil; want release_partial with operator's count")
	}
	if evacRel.Disposition.Kind != protocol.DispositionReleasePartial {
		t.Errorf("evac disposition kind = %q, want %q",
			evacRel.Disposition.Kind, protocol.DispositionReleasePartial)
	}
	if evacRel.Disposition.Count != partial {
		t.Errorf("evac disposition count = %d, want %d (operator's partial count)",
			evacRel.Disposition.Count, partial)
	}

	// Supply leg: the manifest-preservation contract. Its release advances the
	// wait and touches nothing at Core.
	if supplyRel.Disposition != nil || supplyRel.RemainingUOP != nil {
		t.Errorf("supply OrderRelease carries disposition %+v / remaining %v, want neither",
			supplyRel.Disposition, supplyRel.RemainingUOP)
	}
}

// TestReleaseChangeoverWait_FiresEvacOnly_OnNonStagedNonTerminal: an evac leg
// in any non-terminal status, here in_transit, is released at the click through
// ReleaseOrderWithLineside, and a supply still in its created status is
// deferred for the evac's pickup confirm.
//
// Scar: a staged-only gate skipped non-staged orders, so an operator's click
// before Robot 1 reached its wait point did nothing and the robot stuck.
func TestReleaseChangeoverWait_FiresEvacOnly_OnNonStagedNonTerminal(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeTwoRobot)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "non-staged release")
	if err != nil {
		t.Fatalf("start changeover: %v", err)
	}
	task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if err != nil {
		t.Fatalf("get node task: %v", err)
	}
	if task.OldMaterialReleaseOrderID == nil || task.NextMaterialOrderID == nil {
		t.Fatal("scenario assumes both evac+supply legs exist")
	}

	// Force evac to in_transit (not staged): it fires from there too.
	testutil.MustNoErr(t, db.UpdateOrderStatus(*task.OldMaterialReleaseOrderID, string(orders.StatusInTransit)), "force evac in_transit")
	// Supply stays in CREATED (its default after auto-stage, before
	// dispatch). It should NOT fire at click time — it's deferred for
	// pickup-confirm regardless of its current status.
	pending, _ := db.ListPendingOutbox(100)
	for _, m := range pending {
		_ = db.AckOutbox(m.ID)
	}

	result, err := eng.ReleaseChangeoverWait(processID, ReleaseDisposition{CalledBy: "phase2-test"})
	if err != nil {
		t.Fatalf("ReleaseChangeoverWait: %v", err)
	}
	if result.Released != 1 {
		t.Errorf("result.Released = %d, want 1 (evac fires from in_transit, not just from staged)", result.Released)
	}
	if result.Pending != 0 || result.Deferred != 1 {
		t.Errorf("result pending=%d deferred=%d, want 0 and 1 (the supply waits for the evac's pickup)", result.Pending, result.Deferred)
	}
	releases := findOutboxByType(t, db, protocol.TypeOrderRelease)
	if len(releases) != 1 {
		t.Fatalf("OrderRelease envelopes: got %d, want 1 (evac only)", len(releases))
	}
	evacOrder, _ := db.GetOrder(*task.OldMaterialReleaseOrderID)
	if rel := decodeOrderRelease(t, releases[0]); rel.OrderUUID != evacOrder.UUID {
		t.Errorf("OrderRelease UUID = %q, want evac %q", rel.OrderUUID, evacOrder.UUID)
	}
}

// TestHandleBinPickedUp_NoOpForNonChangeoverOrder guards against the
// auto-release branch firing on operator-station two_robot or other
// non-changeover paths. The branch lookup is by evac-order-id ONLY on
// changeover_node_tasks; an order that isn't an evac on any task must
// produce no OrderRelease envelope.
//
// Regression guard for the scoping decision: extending HandleBinPickedUp
// for changeover-only auto-release must not silently change behavior on
// other paths that fire BinPickedUp.
func TestHandleBinPickedUp_NoOpForNonChangeoverOrder(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, _, _, _ = seedPhase3SwapScenario(t, db) // ensure schema seeded
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	// Create a generic order with no changeover linkage at all.
	o, err := eng.orderMgr.CreateRetrieveOrder(orders.RetrieveSpec{Empty: true, Quantity: 1, Delivery: "ANY",
		Staging: "ANY", Origin: orders.NoDemand()})
	if err != nil {
		t.Fatalf("create generic order: %v", err)
	}

	pending, _ := db.ListPendingOutbox(100)
	for _, m := range pending {
		_ = db.AckOutbox(m.ID)
	}

	eng.HandleBinPickedUp(o.UUID, 1, "")

	releases := findOutboxByType(t, db, protocol.TypeOrderRelease)
	if len(releases) != 0 {
		t.Errorf("OrderRelease after BinPickedUp on non-changeover order: got %d, want 0", len(releases))
	}
}

// TestHandleBinPickedUp_DoesNotReleaseTerminalSupply guards idempotency: a
// lift wakes its node's intents, and a terminal supply (released earlier,
// cancelled, failed, or delivered) holds none, so the lift sends nothing for
// it.
func TestHandleBinPickedUp_DoesNotReleaseTerminalSupply(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeTwoRobot)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "terminal supply guard")
	if err != nil {
		t.Fatalf("start changeover: %v", err)
	}
	task, _ := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	evacOrder, _ := db.GetOrder(*task.OldMaterialReleaseOrderID)

	// Force supply to terminal — already cancelled.
	testutil.MustNoErr(t, db.UpdateOrderStatus(*task.NextMaterialOrderID, string(orders.StatusCancelled)), "force supply cancelled")

	pending, _ := db.ListPendingOutbox(100)
	for _, m := range pending {
		_ = db.AckOutbox(m.ID)
	}

	// Location matches the seeded node's CoreNodeName ("P3-NODE") so the
	// evac lifts at its own node and the terminal-skip is what decides,
	// not the place match (pickupLocationIs).
	eng.HandleBinPickedUp(evacOrder.UUID, 1, "P3-NODE")

	releases := findOutboxByType(t, db, protocol.TypeOrderRelease)
	if len(releases) != 0 {
		t.Errorf("OrderRelease for terminal supply: got %d, want 0 (terminal must not re-fire)", len(releases))
	}
}
