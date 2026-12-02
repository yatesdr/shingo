//go:build docker

package engine

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
)

// A refused recovery must be retryable. recoveryEdgeUUID is deterministic per
// (bin, robot), so a racing double-create fails on the edge_uuid unique index
// instead of putting two robots on one bin; a refusal terminalizes the order,
// and the next attempt frees the uuid that dead row holds
// (ReleaseTerminalEdgeUUID). The refusals are the ordinary path, a "not now":
// slot_unavailable, lane_held and fleet_failed are things a working plant does.

// TestRecoverCarriedBin_RetryAfterAFleetRefusal: the fleet refuses, which fails
// the order; then the fleet recovers and the operator presses again. That
// second press must produce an order.
//
// Scar: a refusal once left a terminal row holding the one uuid its (bin,
// robot) pair can use, the in-flight check (live orders only) saw nothing, and
// every retry died on the unique index: the bin was unrecoverable by order for
// good, with a pallet jack the only exit.
func TestRecoverCarriedBin_RetryAfterAFleetRefusal(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewTrackingBackend()
	eng := newTestEngine(t, db, backend)

	bin, _ := seedCarriedHome(t, db, "AMR-RETRY")
	cacheRobot(eng, dispatchableRobot("AMR-RETRY"))

	// The fleet is not taking orders right now.
	backend.SetFail(true)
	if _, _, err := eng.RecoverCarriedBin(bin.ID, "operator:test"); err == nil {
		t.Fatal("want a refusal while the fleet is refusing")
	}

	// The fleet comes back, and the operator presses again.
	backend.SetFail(false)
	order, _, err := eng.RecoverCarriedBin(bin.ID, "operator:test")
	if err != nil {
		t.Fatalf("retry after a refusal failed: %v\n"+
			"The refusal terminalized an order holding this (bin, robot) pair's only deterministic "+
			"edge_uuid, and the in-flight check does not see terminal rows — so the retry collides "+
			"with the unique index and the bin can never be recovered by order again.", err)
	}
	if order == nil || order.ID == 0 {
		t.Fatal("retry returned no order")
	}
	if protocol.IsTerminal(order.Status) {
		t.Errorf("retry produced a terminal order (%s) — it must be a live one", order.Status)
	}
	if order.RobotID != "AMR-RETRY" {
		t.Errorf("retry order robot = %q, want AMR-RETRY", order.RobotID)
	}

	// The fleet really was asked this time.
	if len(backend.CreateRequests()) == 0 {
		t.Error("no fleet create request on the successful retry")
	}
}

// TestRecoverCarriedBin_LiveOrderStillBlocksARetry is the guard the clear must
// not weaken. Only a TERMINAL prior may be cleared out of the way; a live one
// still owns the bin, and a second order on one bin is the phantom-delivery
// shape this whole subsystem exists to avoid.
func TestRecoverCarriedBin_LiveOrderStillBlocksARetry(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	bin, _ := seedCarriedHome(t, db, "AMR-LIVE")
	cacheRobot(eng, dispatchableRobot("AMR-LIVE"))

	first, _, err := eng.RecoverCarriedBin(bin.ID, "operator:test")
	testutil.MustNoErr(t, err, "first recovery")

	_, _, err = eng.RecoverCarriedBin(bin.ID, "operator:test")
	if err == nil {
		t.Fatal("a live recovery order must still refuse a second press")
	}
	if !strings.Contains(err.Error(), "already in flight") {
		t.Errorf("refusal = %q, want it to name the live order", err.Error())
	}

	// And the live order is untouched — nothing cleared its uuid.
	live, err := db.GetOrder(first.ID)
	testutil.MustNoErr(t, err, "re-read the live order")
	if live.EdgeUUID == "" {
		t.Error("the live order's edge_uuid was cleared — only a terminal prior may be cleared, " +
			"and clearing a live one would let a second order be minted for the same bin")
	}
}
