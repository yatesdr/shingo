package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/orders"
)

// release_guard_test.go: a release while held moves nothing ("released: 0,
// pending: 1, no desync"). Core refuses a release for anything not staged or in
// transit (invalid_state, shingo-core/dispatch/complex_release.go), and
// Manager.ReleaseOrderWithDisposition guards only a terminal row, so the act
// holds a leg Core would refuse: no envelope queued, the Edge row unmoved, and
// the leg counted pending. A pool-sourced supply leg sitting in a wait state
// makes this the normal path.

// TestReleaseChangeoverWait_HeldLegIsNotReleasedAndCountsPending is the V6
// core: a leg that Core would refuse must not be released, must be counted
// Pending (so the operator knows to come back), and must leave BOTH sides'
// status untouched.
func TestReleaseChangeoverWait_HeldLegIsNotReleasedAndCountsPending(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenario(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "release guard")
	if err != nil {
		t.Fatalf("start changeover: %v", err)
	}
	task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if err != nil {
		t.Fatalf("get node task: %v", err)
	}
	if task.OldMaterialReleaseOrderID == nil {
		t.Fatal("expected an evac order on the task")
	}
	evacID := *task.OldMaterialReleaseOrderID

	// Hold the evac at queued — Core has it but it has not reached a wait.
	// This is the exact state the old code released into.
	testutil.MustNoErr(t, db.UpdateOrderStatus(evacID, string(orders.StatusQueued)), "hold evac at queued")

	// Drain the changeover-start envelopes so the assertion below is exact.
	pending, _ := db.ListPendingOutbox(100)
	for _, m := range pending {
		_ = db.AckOutbox(m.ID)
	}

	result, err := eng.ReleaseChangeoverWait(processID, ReleaseDisposition{CalledBy: "test-operator"})
	if err != nil {
		t.Fatalf("ReleaseChangeoverWait: %v", err)
	}

	if result.Released != 0 {
		t.Errorf("Released = %d, want 0 — a leg Core would refuse must not count as released", result.Released)
	}
	if result.Pending == 0 {
		t.Error("Pending = 0, want >=1 — the held leg must be surfaced so the operator clicks again")
	}

	// No envelope may be queued: Core would answer invalid_state.
	if releases := findOutboxByType(t, db, protocol.TypeOrderRelease); len(releases) != 0 {
		t.Errorf("OrderRelease envelopes queued: got %d, want 0 (Core would refuse every one)", len(releases))
	}

	// THE DESYNC ASSERTION. The old path transitioned the Edge row to
	// in_transit while Core still held it at queued, and no later
	// re-release could heal it.
	got, err := db.GetOrder(evacID)
	if err != nil {
		t.Fatalf("re-read evac: %v", err)
	}
	if got.Status != orders.StatusQueued {
		t.Errorf("evac status = %q, want %q — the Edge row must not move when the release was never sent",
			got.Status, orders.StatusQueued)
	}
}

// TestReleaseChangeoverWait_StagedLegStillReleases is the over-blocking guard:
// the fix must not make the normal release a no-op. Companion to the test
// above — same scenario, staged instead of queued.
func TestReleaseChangeoverWait_StagedLegStillReleases(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenario(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "release guard happy path")
	if err != nil {
		t.Fatalf("start changeover: %v", err)
	}
	task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if err != nil {
		t.Fatalf("get node task: %v", err)
	}
	if task.OldMaterialReleaseOrderID == nil {
		t.Fatal("expected an evac order on the task")
	}
	evacID := *task.OldMaterialReleaseOrderID
	testutil.MustNoErr(t, db.UpdateOrderStatus(evacID, string(orders.StatusStaged)), "force evac staged")

	pending, _ := db.ListPendingOutbox(100)
	for _, m := range pending {
		_ = db.AckOutbox(m.ID)
	}

	result, err := eng.ReleaseChangeoverWait(processID, ReleaseDisposition{CalledBy: "test-operator"})
	if err != nil {
		t.Fatalf("ReleaseChangeoverWait: %v", err)
	}
	if result.Released != 1 {
		t.Errorf("Released = %d, want 1 — a staged leg must still release", result.Released)
	}
	if releases := findOutboxByType(t, db, protocol.TypeOrderRelease); len(releases) != 1 {
		t.Errorf("OrderRelease envelopes queued: got %d, want 1", len(releases))
	}
}

// TestReleaseChangeoverWaitForNode_ScopesToThatTask pins the per-node release:
// the same path, same sequencing, same dispositions — narrowed to one node's
// task. A wrong node id releases nothing (and queues nothing); the right one
// releases exactly the staged leg.
func TestReleaseChangeoverWaitForNode_ScopesToThatTask(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID := seedPhase3SwapScenario(t, db)
	eng := testEngine(t, db)
	eng.wireEventHandlers()

	changeover, err := eng.StartProcessChangeover(processID, toStyleID, "test", "per-node release")
	if err != nil {
		t.Fatalf("start changeover: %v", err)
	}
	task, err := db.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	if err != nil {
		t.Fatalf("get node task: %v", err)
	}
	if task.OldMaterialReleaseOrderID == nil {
		t.Fatal("expected an evac order on the task")
	}
	testutil.MustNoErr(t, db.UpdateOrderStatus(*task.OldMaterialReleaseOrderID, string(orders.StatusStaged)), "stage evac")

	pending, _ := db.ListPendingOutbox(100)
	for _, m := range pending {
		_ = db.AckOutbox(m.ID)
	}

	// Wrong node: nothing releases, nothing is queued.
	result, err := eng.ReleaseChangeoverWaitForNode(processID, nodeID+9999, ReleaseDisposition{CalledBy: "test"})
	if err != nil {
		t.Fatalf("scoped release (wrong node): %v", err)
	}
	if result.Released != 0 || result.Pending != 0 {
		t.Errorf("wrong-node release = %+v, want zero activity", result)
	}
	if msgs := findOutboxByType(t, db, protocol.TypeOrderRelease); len(msgs) != 0 {
		t.Errorf("wrong-node release queued %d envelope(s), want 0", len(msgs))
	}

	// Right node: exactly the staged evac releases.
	result, err = eng.ReleaseChangeoverWaitForNode(processID, nodeID, ReleaseDisposition{CalledBy: "test"})
	if err != nil {
		t.Fatalf("scoped release: %v", err)
	}
	if result.Released != 1 {
		t.Errorf("Released = %d, want 1", result.Released)
	}
	if msgs := findOutboxByType(t, db, protocol.TypeOrderRelease); len(msgs) != 1 {
		t.Errorf("release envelopes = %d, want 1", len(msgs))
	}
}
