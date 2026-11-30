//go:build docker

package dispatch

import (
	"fmt"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/dispatch/plan"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// --- Helper: setup node group with direct children for shuffle ---

// The errors are checked: a lookup that discarded its error and dereferenced
// the result turned a transient database failure (a connect timeout under the
// gate's parallel clone databases) into a nil-pointer panic, which aborts the
// whole package binary and every test running beside it.
func setupNodeGroupWithShuffle(t *testing.T, db *store.DB) (grp, lane *nodes.Node, slots []*nodes.Node, shuffleSlots []*nodes.Node, bp *payloads.Payload) {
	t.Helper()
	grpType, err := db.GetNodeTypeByCode("NGRP")
	if err != nil || grpType == nil {
		t.Fatalf("fixture: look up NGRP node type: %v (node type nil: %v). The node types are seeded "+
			"by the schema, so this is the DATABASE being unreachable, not a missing fixture — check "+
			"for `failed SASL auth: timeout` above and re-run the package serially (-p 1)",
			err, grpType == nil)
	}
	lanType, err := db.GetNodeTypeByCode("LANE")
	if err != nil || lanType == nil {
		t.Fatalf("fixture: look up LANE node type: %v (node type nil: %v) — see the NGRP arm above",
			err, lanType == nil)
	}

	bp = &payloads.Payload{Code: "PTX"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "fixture: create payload")

	// Create NGRP
	grp = &nodes.Node{Name: "GRP-TEST", NodeTypeID: &grpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "fixture: create NGRP")

	// Create 1 lane with 5 slots
	testdb.MarkGroup(t, db, grp.ID)
	lane = &nodes.Node{Name: "GRP-TEST-L1", NodeTypeID: &lanType.ID, ParentID: &grp.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(lane), "fixture: create lane")

	slots = make([]*nodes.Node, 5)
	for d := 1; d <= 5; d++ {
		depth := d
		slot := &nodes.Node{
			Name:     fmt.Sprintf("GRP-TEST-L1-S%d", d),
			ParentID: &lane.ID, Enabled: true, Depth: &depth,
		}
		testutil.MustNoErr(t, db.CreateNode(slot), "fixture: create lane slot")
		slots[d-1] = slot
	}

	// Create 4 direct physical children of the group (shuffle slots)
	shuffleSlots = make([]*nodes.Node, 4)
	for i := 0; i < 4; i++ {
		ss := &nodes.Node{
			Name:     fmt.Sprintf("GRP-TEST-DC-%d", i+1),
			ParentID: &grp.ID, Enabled: true,
		}
		testutil.MustNoErr(t, db.CreateNode(ss), "fixture: create shuffle slot")
		shuffleSlots[i] = ss
	}

	// Read back to get joined fields
	grp, err = db.GetNode(grp.ID)
	testutil.MustNoErr(t, err, "fixture: read back NGRP")
	lane, err = db.GetNode(lane.ID)
	testutil.MustNoErr(t, err, "fixture: read back lane")

	return
}

// --- Tests ---

func TestPlanReshuffle_SingleBlocker(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	// Place blocker A at depth 1
	blockerA := createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-A")

	// Place target B at depth 2
	targetB := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-B")

	plan, err := PlanReshuffle(db, targetB, slots[1], lane, grp.ID, reservations.Anyone, nil)
	if err != nil {
		t.Fatalf("PlanReshuffle: %v", err)
	}

	// Verify 2 steps: unbury A, retrieve B (no restock — blockers lie)
	if len(plan.Steps) != 2 {
		t.Fatalf("steps = %d, want 2", len(plan.Steps))
	}

	// Step 1: unbury A (depth 1 -> shuffle)
	if plan.Steps[0].StepType != "unbury" {
		t.Errorf("step 1 type = %q, want %q", plan.Steps[0].StepType, "unbury")
	}
	if plan.Steps[0].BinID != blockerA.ID {
		t.Errorf("step 1 bin = %d, want %d", plan.Steps[0].BinID, blockerA.ID)
	}
	if plan.Steps[0].Sequence != 1 {
		t.Errorf("step 1 sequence = %d, want 1", plan.Steps[0].Sequence)
	}

	// Step 2: retrieve B (depth 2)
	if plan.Steps[1].StepType != "retrieve" {
		t.Errorf("step 2 type = %q, want %q", plan.Steps[1].StepType, "retrieve")
	}
	if plan.Steps[1].BinID != targetB.ID {
		t.Errorf("step 2 bin = %d, want %d", plan.Steps[1].BinID, targetB.ID)
	}
	if plan.Steps[1].Sequence != 2 {
		t.Errorf("step 2 sequence = %d, want 2", plan.Steps[1].Sequence)
	}
}

func TestPlanReshuffle_MultipleBlockers(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	// Place blocker at depth 1
	blocker1 := createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-B1")

	// Place blocker at depth 2
	blocker2 := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-B2")

	// Place target at depth 3
	target := createTestBinAtNode(t, db, bp.Code, slots[2].ID, "BIN-TGT")

	plan, err := PlanReshuffle(db, target, slots[2], lane, grp.ID, reservations.Anyone, nil)
	if err != nil {
		t.Fatalf("PlanReshuffle: %v", err)
	}

	// Verify 3 steps: unbury depth 1, unbury depth 2, retrieve depth 3
	// (no restock — blockers lie where the unbury parked them).
	if len(plan.Steps) != 3 {
		t.Fatalf("steps = %d, want 3", len(plan.Steps))
	}

	// Unbury steps: shallowest first (depth 1, then depth 2)
	if plan.Steps[0].StepType != "unbury" {
		t.Errorf("step 1 type = %q, want %q", plan.Steps[0].StepType, "unbury")
	}
	if plan.Steps[0].BinID != blocker1.ID {
		t.Errorf("step 1 bin = %d, want %d (depth 1 blocker)", plan.Steps[0].BinID, blocker1.ID)
	}

	if plan.Steps[1].StepType != "unbury" {
		t.Errorf("step 2 type = %q, want %q", plan.Steps[1].StepType, "unbury")
	}
	if plan.Steps[1].BinID != blocker2.ID {
		t.Errorf("step 2 bin = %d, want %d (depth 2 blocker)", plan.Steps[1].BinID, blocker2.ID)
	}

	// Retrieve step
	if plan.Steps[2].StepType != "retrieve" {
		t.Errorf("step 3 type = %q, want %q", plan.Steps[2].StepType, "retrieve")
	}
	if plan.Steps[2].BinID != target.ID {
		t.Errorf("step 3 bin = %d, want %d (target)", plan.Steps[2].BinID, target.ID)
	}

	// Verify sequences
	for i, step := range plan.Steps {
		if step.Sequence != i+1 {
			t.Errorf("step %d sequence = %d, want %d", i+1, step.Sequence, i+1)
		}
	}
}

func TestPlanReshuffle_NoShuffleSlots(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lane, slots, shuffleSlots, bp := setupNodeGroupWithShuffle(t, db)

	// Fill all 4 direct children (shuffle slots) with bins
	for i, ss := range shuffleSlots {
		createTestBinAtNode(t, db, bp.Code, ss.ID, fmt.Sprintf("BIN-DC-%d", i+1))
	}

	// Place blocker at depth 1
	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-BLK")

	// Place target at depth 2
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-TGT")

	_, err := PlanReshuffle(db, target, slots[1], lane, grp.ID, reservations.Anyone, nil)
	if err == nil {
		t.Fatal("expected error about insufficient shuffle slots, got nil")
	}

	_ = grp // used to pass groupID
}

func TestCompoundOrderCreation(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	// Place blocker at depth 1
	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-CMP-BLK")

	// Place target at depth 2
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-CMP-TGT")

	// Create parent order
	parentOrder := &orders.Order{
		EdgeUUID:     "uuid-compound",
		StationUID:   "line-1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusPending,
		DeliveryNode: "LINE1-DEST",
	}
	// Create a delivery node so dispatchToFleet can resolve it
	destNode := &nodes.Node{Name: "LINE1-DEST", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(destNode), "create dest node")
	testutil.MustNoErr(t, db.CreateOrder(parentOrder), "create parent order")

	// Plan the reshuffle
	plan, err := PlanReshuffle(db, target, slots[1], lane, grp.ID, reservations.Anyone, nil)
	if err != nil {
		t.Fatalf("PlanReshuffle: %v", err)
	}

	// Create dispatcher with success backend
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// Create compound order
	testutil.MustNoErr(t, d.CreateCompoundOrder(parentOrder, plan), "CreateCompoundOrder")

	// Verify parent order status is "reshuffling"
	parentGot, err := db.GetOrder(parentOrder.ID)
	if err != nil {
		t.Fatalf("get parent order: %v", err)
	}
	if parentGot.Status != StatusReshuffling {
		t.Errorf("parent status = %q, want %q", parentGot.Status, StatusReshuffling)
	}

	// Verify child orders
	children, err := db.ListChildOrders(parentOrder.ID)
	if err != nil {
		t.Fatalf("ListChildOrders: %v", err)
	}
	if len(children) != 2 {
		t.Fatalf("child count = %d, want 2 (unbury + retrieve; no restock)", len(children))
	}

	// Verify child orders have correct parent_order_id
	for _, child := range children {
		if child.ParentOrderID == nil || *child.ParentOrderID != parentOrder.ID {
			t.Errorf("child %d parent_order_id = %v, want %d", child.ID, child.ParentOrderID, parentOrder.ID)
		}
	}

	// Verify sequences
	seqSeen := make(map[int]bool)
	for _, child := range children {
		seqSeen[child.Sequence] = true
	}
	for _, seq := range []int{1, 2} {
		if !seqSeen[seq] {
			t.Errorf("missing child with sequence %d", seq)
		}
	}

	// Verify source/delivery nodes on child orders
	for _, child := range children {
		if child.Sequence == 1 {
			// Unbury: pickup from the lane slot, and no delivery node: a blocker's
			// destination is chosen when the robot stands ready to drive, so a value
			// here means something bound it at plan time. Where it goes is pinned at
			// the choice (TestDwell_OpenDestinationReleasesOnArrival).
			if child.SourceNode == "" {
				t.Error("child seq 1 (unbury) has empty source node")
			}
			if child.DeliveryNode != "" {
				t.Errorf("child seq 1 (unbury) was born aimed at %q — an unbury leg's destination is "+
					"chosen at release, not at planning", child.DeliveryNode)
			}
		}
		if child.Sequence == 2 {
			// Retrieve: pickup from target slot, delivery to parent's delivery
			if child.SourceNode == "" {
				t.Error("child seq 2 (retrieve) has empty source node")
			}
		}
	}
}

func TestHandleChildOrderFailure(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	// Create parent order
	parentOrder := &orders.Order{
		EdgeUUID:   "uuid-fail-parent",
		StationUID: "line-1",
		OrderType:  OrderTypeRetrieve,
		Status:     StatusReshuffling,
	}
	testutil.MustNoErr(t, db.CreateOrder(parentOrder), "create parent order")

	// Create 3 child orders
	child1 := &orders.Order{
		EdgeUUID:      "uuid-fail-parent-step-1",
		StationUID:    "line-1",
		OrderType:     OrderTypeMove,
		Status:        StatusConfirmed,
		ParentOrderID: &parentOrder.ID,
		Sequence:      1,
		SourceNode:    slots[0].Name,
		DeliveryNode:  "GRP-TEST-DC-1",
	}
	testutil.MustNoErr(t, db.CreateOrder(child1), "create child1")

	child2 := &orders.Order{
		EdgeUUID:      "uuid-fail-parent-step-2",
		StationUID:    "line-1",
		OrderType:     OrderTypeMove,
		Status:        StatusFailed,
		ParentOrderID: &parentOrder.ID,
		Sequence:      2,
		SourceNode:    slots[1].Name,
		DeliveryNode:  "LINE1-DEST",
	}
	testutil.MustNoErr(t, db.CreateOrder(child2), "create child2")

	// Create a bin claimed by child3 to verify unclaim on cancel
	binC3 := createTestBinAtNode(t, db, bp.Code, slots[2].ID, "BIN-C3")

	child3 := &orders.Order{
		EdgeUUID:      "uuid-fail-parent-step-3",
		StationUID:    "line-1",
		OrderType:     OrderTypeMove,
		Status:        StatusPending,
		ParentOrderID: &parentOrder.ID,
		Sequence:      3,
		SourceNode:    slots[2].Name,
		DeliveryNode:  slots[0].Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(child3), "create child3")

	// Claim the bin by child3
	testdb.ClaimBinForTest(t, db, binC3.ID, child3.ID)

	// Lock the lane to verify it gets released
	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())
	d.laneLock.TryLock(lane.ID, parentOrder.ID)

	// Handle child 2 failure
	d.HandleChildOrderFailure(parentOrder.ID, child2.ID)

	// Verify child 3 is cancelled
	child3Got, err := db.GetOrder(child3.ID)
	if err != nil {
		t.Fatalf("get child3: %v", err)
	}
	if child3Got.Status != StatusCancelled {
		t.Errorf("child3 status = %q, want %q", child3Got.Status, StatusCancelled)
	}
	if child3Got.ErrorDetail != reshuffleLegFailedDetail {
		t.Errorf("child3 cancel reason = %q, want the chapter-end marker. The engine keys the parent's "+
			"re-drive on it; a bespoke sentence leaves the disposition to the 30-second sweep",
			child3Got.ErrorDetail)
	}

	// The disposition is a second step, called explicitly with no engine
	// wiring: in the plant the cancel emits EventOrderCancelled, the chapter-end
	// arm (engine/wiring.go) sees the marker and calls this on another
	// goroutine. {Reshuffling → Queued} fires the synchronous fulfillment
	// scanner, and the cancel path is reachable from inside it.
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parentOrder.ID), "dispose of the closed chapter")

	// ── the demand survives its dig's failure ───────────────────────────────────
	// A dig failing is congestion: the chapter closes and the demand goes back to
	// be re-planned against the lane as it stands. Only the demand's own work
	// failing fails the demand.
	parentGot, err := db.GetOrder(parentOrder.ID)
	if err != nil {
		t.Fatalf("get parent: %v", err)
	}
	// The dissolved parent resumes `reshuffling → pending`; no acquirer is wired here.
	if parentGot.Status != StatusPending {
		t.Errorf("parent status = %q, want %q — a robot breaking down mid-dig must not take the "+
			"demand out of the plant with it", parentGot.Status, StatusPending)
	}

	// And nothing was failed: a demand that re-plans but announces a failure
	// tells the station the opposite of what happened.
	if len(emitter.failed) != 0 {
		t.Errorf("failed events = %d, want 0 — the demand re-plans, so there is no failure to "+
			"announce", len(emitter.failed))
	}

	// Verify bin claimed by child3 was unclaimed
	binGot, err := db.GetBin(binC3.ID)
	if err != nil {
		t.Fatalf("get bin: %v", err)
	}
	if binGot.ClaimedBy != nil {
		t.Errorf("bin claimed_by = %v, want nil (should be unclaimed after cancel)", binGot.ClaimedBy)
	}

	// The lane lock is released by the disposition, not by
	// HandleChildOrderFailure: the corridor stays the parent's while a
	// cancelled, still-moving leg could be inside it.
	if d.laneLock.IsLocked(lane.ID) {
		t.Error("lane lock is still held after the chapter closed, want released")
	}
}

// TestHandleChildOrderFailure_InFlightSibling: HandleChildOrderFailure cancels
// every remaining non-terminal child, in-flight ones (dispatched, in_transit,
// staged) included, so none is left an orphan robot with a claimed bin.
func TestHandleChildOrderFailure_InFlightSibling(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	// Create parent order
	parentOrder := &orders.Order{
		EdgeUUID:   "uuid-inflight-parent",
		StationUID: "line-1",
		OrderType:  OrderTypeRetrieve,
		Status:     StatusReshuffling,
	}
	testutil.MustNoErr(t, db.CreateOrder(parentOrder), "create parent order")

	// Child 1: already confirmed (done)
	child1 := &orders.Order{
		EdgeUUID:      "uuid-inflight-step-1",
		StationUID:    "line-1",
		OrderType:     OrderTypeMove,
		Status:        StatusConfirmed,
		ParentOrderID: &parentOrder.ID,
		Sequence:      1,
		SourceNode:    slots[0].Name,
		DeliveryNode:  "GRP-TEST-DC-1",
	}
	testutil.MustNoErr(t, db.CreateOrder(child1), "create child1")

	// Child 2: the one that fails
	child2 := &orders.Order{
		EdgeUUID:      "uuid-inflight-step-2",
		StationUID:    "line-1",
		OrderType:     OrderTypeMove,
		Status:        StatusFailed,
		ParentOrderID: &parentOrder.ID,
		Sequence:      2,
		SourceNode:    slots[1].Name,
		DeliveryNode:  "LINE1-DEST",
	}
	testutil.MustNoErr(t, db.CreateOrder(child2), "create child2")

	// Child 3: in flight (in_transit), the key case: left alone it would be an
	// orphan robot holding a claimed bin.
	binC3 := createTestBinAtNode(t, db, bp.Code, slots[2].ID, "BIN-C3-INFLIGHT")
	child3 := &orders.Order{
		EdgeUUID:      "uuid-inflight-step-3",
		StationUID:    "line-1",
		OrderType:     OrderTypeMove,
		Status:        StatusInTransit,
		VendorOrderID: "vendor-inflight-step-3",
		ParentOrderID: &parentOrder.ID,
		Sequence:      3,
		SourceNode:    slots[2].Name,
		DeliveryNode:  slots[0].Name,
	}
	child3.HoldFromBirth(binC3.ID)
	testutil.MustNoErr(t, db.CreateOrder(child3), "create child3")
	testdb.ClaimBinForTest(t, db, binC3.ID, child3.ID)

	// Child 4: still pending — should also be cancelled
	binC4 := createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-C4-PENDING")
	child4 := &orders.Order{
		EdgeUUID:      "uuid-inflight-step-4",
		StationUID:    "line-1",
		OrderType:     OrderTypeMove,
		Status:        StatusPending,
		ParentOrderID: &parentOrder.ID,
		Sequence:      4,
		SourceNode:    slots[0].Name,
		DeliveryNode:  slots[1].Name,
	}
	child4.HoldFromBirth(binC4.ID)
	testutil.MustNoErr(t, db.CreateOrder(child4), "create child4")
	testdb.ClaimBinForTest(t, db, binC4.ID, child4.ID)

	// Lock the lane
	d, _ := newTestDispatcher(t, db, testdb.NewFailingBackend())
	d.laneLock.TryLock(lane.ID, parentOrder.ID)

	// Handle child 2 failure
	d.HandleChildOrderFailure(parentOrder.ID, child2.ID)

	// VERIFY: child 3 (in_transit) MUST be cancelled, not left as orphan
	child3Got, err := db.GetOrder(child3.ID)
	if err != nil {
		t.Fatalf("get child3: %v", err)
	}
	if child3Got.Status != StatusCancelled {
		t.Errorf("BUG: child3 (in_transit) status = %q, want cancelled — in-flight sibling left as orphan robot", child3Got.Status)
	}

	// VERIFY: child 4 (pending) also cancelled
	child4Got, err := db.GetOrder(child4.ID)
	if err != nil {
		t.Fatalf("get child4: %v", err)
	}
	if child4Got.Status != StatusCancelled {
		t.Errorf("child4 (pending) status = %q, want cancelled", child4Got.Status)
	}

	// VERIFY: child 1 (confirmed) untouched
	child1Got, _ := db.GetOrder(child1.ID)
	if child1Got.Status != StatusConfirmed {
		t.Errorf("child1 (confirmed) status = %q, want confirmed (terminal — should not be touched)", child1Got.Status)
	}

	// VERIFY: bins unclaimed
	for _, bc := range []struct {
		name string
		id   int64
	}{
		{"binC3", binC3.ID},
		{"binC4", binC4.ID},
	} {
		bin, err := db.GetBin(bc.id)
		if err != nil {
			t.Fatalf("get %s: %v", bc.name, err)
		}
		if bin.ClaimedBy != nil {
			t.Errorf("BUG: %s still claimed by %d after sibling failure — bin permanently stuck", bc.name, *bin.ClaimedBy)
		}
	}

	// The demand survives: the cancelled siblings are this test's subject, and
	// the demand behind them re-plans. The disposition is called explicitly (no
	// engine wiring; see TestHandleChildOrderFailure).
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parentOrder.ID), "dispose of the closed chapter")
	parentGot, _ := db.GetOrder(parentOrder.ID)
	// The dissolved parent resumes `reshuffling → pending`.
	if parentGot.Status != StatusPending {
		t.Errorf("parent status = %q, want %q — the legs stopped, the demand re-plans",
			parentGot.Status, StatusPending)
	}

	// VERIFY: lane lock released, by the disposition rather than by the cancel
	if d.laneLock.IsLocked(lane.ID) {
		t.Error("lane lock is still held after the chapter closed — prevents retry")
	}
}

// TestAdvanceCompoundOrder_FailedParentEmitsOrderFailed: a compound parent that
// fails emits OrderFailed, not OrderCompleted, from AdvanceCompoundOrder's
// hasFailed branch, so the failure handler runs (auto-return, the Edge's
// notice, the audit). The one path that still fails a demand is a leg that
// failed on configuration (a node that does not exist), so the fixture is a
// config-failed child; a plain leg failure re-plans and emits neither, the
// second arm.
func TestAdvanceCompoundOrder_FailedParentEmitsOrderFailed(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)

	d, emitter := newTestDispatcher(t, db, testdb.NewFailingBackend())

	parent := &orders.Order{
		EdgeUUID:     "parent-fail-event",
		StationUID:   "line-1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusReshuffling,
		PayloadCode:  bp.Code,
		DeliveryNode: lineNode.Name,
		Quantity:     1,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create parent")

	failedChild := &orders.Order{
		EdgeUUID:      "child-fail-event",
		StationUID:    parent.StationUID,
		OrderType:     OrderTypeMove,
		Status:        StatusFailed,
		ErrorDetail:   plan.ConfigFailure("source node", "NOBODY-CONFIGURED-THIS"),
		ParentOrderID: &parent.ID,
		Sequence:      1,
		SourceNode:    lineNode.Name,
		DeliveryNode:  lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(failedChild), "create failed child")
	// CreateOrder does not persist error_detail (it is written by the failure
	// paths), and the detail is the whole point of this fixture — it is what
	// tells the disposition this is configuration rather than congestion.
	testutil.MustNoErr(t, execAt(db, `UPDATE orders SET error_detail=$1 WHERE id=$2`,
		failedChild.ErrorDetail, failedChild.ID), "persist the config-failure detail")

	// Reset emitter to ignore receipt events from order creation
	emitter.failed = nil
	emitter.completed = nil

	d.AdvanceCompoundOrder(parent.ID)

	// Assert: parent failure was emitted
	if len(emitter.failed) == 0 {
		t.Fatal("expected EmitOrderFailed for parent with failed children, got none")
	}
	foundParentFailed := false
	for _, f := range emitter.failed {
		if f.orderID == parent.ID {
			foundParentFailed = true
			if f.errorCode != "reshuffle_error" {
				t.Errorf("parent failure errorCode = %q, want %q", f.errorCode, "reshuffle_error")
			}
			break
		}
	}
	if !foundParentFailed {
		t.Errorf("EmitOrderFailed did not fire for parent %d (got: %+v)", parent.ID, emitter.failed)
	}

	// Assert: parent completion was not emitted.
	for _, c := range emitter.completed {
		if c.orderID == parent.ID {
			t.Errorf("BUG REGRESSION: parent %d emitted EmitOrderCompleted for a failed compound — "+
				"the hasFailed branch in AdvanceCompoundOrder must emit EmitOrderFailed instead",
				parent.ID)
		}
	}

	// Assert: parent DB status reflects failure (sanity check)
	got, _ := db.GetOrder(parent.ID)
	if got.Status != StatusFailed {
		t.Errorf("parent status = %q, want %q", got.Status, StatusFailed)
	}

	// ── a plain leg failure emits neither ───────────────────────────────────────
	// Same shape, one difference: the leg died of something a re-plan can fix,
	// so the demand goes back to the acquiring set and emits neither `failed`
	// nor `completed`.
	emitter.failed = nil
	emitter.completed = nil

	live := &orders.Order{
		EdgeUUID:     "parent-congestion-event",
		StationUID:   "line-1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusReshuffling,
		PayloadCode:  bp.Code,
		DeliveryNode: lineNode.Name,
		Quantity:     1,
	}
	testutil.MustNoErr(t, db.CreateOrder(live), "create the congestion parent")
	brokeDown := &orders.Order{
		EdgeUUID:      "child-congestion-event",
		StationUID:    live.StationUID,
		OrderType:     OrderTypeMove,
		Status:        StatusFailed,
		ErrorDetail:   "the robot stopped responding",
		ParentOrderID: &live.ID,
		Sequence:      1,
		SourceNode:    lineNode.Name,
		DeliveryNode:  lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(brokeDown), "create the broken-down leg")

	d.AdvanceCompoundOrder(live.ID)

	for _, f := range emitter.failed {
		if f.orderID == live.ID {
			t.Errorf("parent %d emitted EmitOrderFailed for a leg that broke down. A dig failing is "+
				"congestion — the demand re-plans, and announcing a failure it did not have sends "+
				"the station the wrong answer", live.ID)
		}
	}
	for _, c := range emitter.completed {
		if c.orderID == live.ID {
			t.Errorf("parent %d emitted EmitOrderCompleted with its dig unfinished", live.ID)
		}
	}
	liveGot, _ := db.GetOrder(live.ID)
	// Resumed to `pending`.
	if liveGot.Status != StatusPending {
		t.Errorf("parent status = %q, want %q", liveGot.Status, StatusPending)
	}
}

func TestPlanReshuffleUnburyOnly_NoRetrieveNoRestock(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	// Two blockers + target.
	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-UO-B1")
	createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-UO-B2")
	_ = createTestBinAtNode(t, db, bp.Code, slots[2].ID, "BIN-UO-TGT")

	plan, err := PlanLaneMouthClear(db, slots[2], lane, grp.ID, reservations.Anyone)
	if err != nil {
		t.Fatalf("PlanLaneMouthClear: %v", err)
	}
	if len(plan.Steps) != 2 {
		t.Fatalf("steps = %d, want 2 (unbury only, no retrieve, no restock)", len(plan.Steps))
	}
	for i, s := range plan.Steps {
		if s.StepType != "unbury" {
			t.Errorf("step %d type = %q, want %q", i+1, s.StepType, "unbury")
		}
	}
}

// TestCreateCompoundOrder_StillCallsBeginReshuffle: belt-and-suspenders
// that the existing CreateCompoundOrder path still fires the
// transition for parents in Pending/Queued.
func TestCreateCompoundOrder_StillCallsBeginReshuffle(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	parent := &orders.Order{
		EdgeUUID:     "uuid-co-still",
		StationUID:   "line-1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusPending, // BeginReshuffle accepts Pending→Reshuffling
		DeliveryNode: "LINE1-DEST-STILL",
	}
	destNode := &nodes.Node{Name: "LINE1-DEST-STILL", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(destNode), "create dest")
	testutil.MustNoErr(t, db.CreateOrder(parent), "create parent")

	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-CO-S-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-CO-S-TGT")
	plan, _ := PlanReshuffle(db, target, slots[1], lane, grp.ID, reservations.Anyone, nil)

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	testutil.MustNoErr(t, d.CreateCompoundOrder(parent, plan), "CreateCompoundOrder")

	got, _ := db.GetOrder(parent.ID)
	if got.Status != StatusReshuffling {
		t.Errorf("parent status = %q, want %q (BeginReshuffle should have fired Pending→Reshuffling)", got.Status, StatusReshuffling)
	}
}

// ── the retrieve step's delivery node ───────────────────────────────────────

// TestCreateCompoundOrder_RetrieveInheritsParentDeliveryNode is the
// belt-and-suspenders companion to the test above. Simple-retrieve
// reshuffles still need the inherit-from-parent fallback for the
// retrieve step (the parent retrieve has a real lineside destination).
// This test pins the fallback so removing it would fail loudly.
func TestCreateCompoundOrder_RetrieveInheritsParentDeliveryNode(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-INH-B")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-INH-TGT")

	destNode := &nodes.Node{Name: "LINE1-DEST-INH", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(destNode), "create dest")

	parentOrder := &orders.Order{
		EdgeUUID:     "uuid-inherit",
		StationUID:   "line-1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusPending,
		DeliveryNode: "LINE1-DEST-INH",
	}
	testutil.MustNoErr(t, db.CreateOrder(parentOrder), "create parent")

	plan, err := PlanReshuffle(db, target, slots[1], lane, grp.ID, reservations.Anyone, nil)
	if err != nil {
		t.Fatalf("PlanReshuffle: %v", err)
	}
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	testutil.MustNoErr(t, d.CreateCompoundOrder(parentOrder, plan), "CreateCompoundOrder")

	children, _ := db.ListChildOrders(parentOrder.ID)
	var retrieveChild *orders.Order
	for _, c := range children {
		if c.PayloadDesc == fmt.Sprintf("reshuffle retrieve: bin %d", target.ID) {
			retrieveChild = c
			break
		}
	}
	if retrieveChild == nil {
		t.Fatal("retrieve child not found")
	}
	if retrieveChild.DeliveryNode != "LINE1-DEST-INH" {
		t.Errorf("retrieve DeliveryNode = %q, want %q (inherited from parent)",
			retrieveChild.DeliveryNode, "LINE1-DEST-INH")
	}
}
