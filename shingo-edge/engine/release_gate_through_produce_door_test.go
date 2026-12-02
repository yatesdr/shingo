package engine

import (
	"errors"
	"shingoedge/release"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/orders"
)

// TestPlacingLegGate_HoldsAPairTheProduceDoorCreated: the release-time
// collision guard (refusePlacingLegWhileSiblingPending), reached through a door
// that writes Active = R1 and Staged = R2 (for press-index, the evac in the
// active slot). An unflipped R1 is staged and would set a carrier on the
// backfill position while R2, which lifts the on-deck carrier off it, is
// queued: the release is held. The classifySwapLegsBySteps re-label is not
// pinned: the guard holds either arrangement.
//
// MUTATION: drop the refusePlacingLegWhileSiblingPending call from
// ReleaseStagedOrders; the release goes through and this fails.
func TestPlacingLegGate_HoldsAPairTheProduceDoorCreated(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	nodeID, node, claim := seedSwapClaim(t, db, protocol.SwapModeTwoRobotPressIndex)
	_, err := db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")
	claimID := claim.ID
	testutil.MustNoErr(t, db.SetProcessNodeRuntime(nodeID, &claimID, 50), "seed a produced count")
	eng := testEngine(t, db)

	res, err := eng.RequestProduceSwap(nodeID, 0)
	testutil.MustNoErr(t, err, "REQUEST SWAP on "+node.Name)
	if res.OrderA == nil || res.OrderB == nil {
		t.Fatalf("fixture: the produce door did not build a two-leg press-index swap")
	}
	r1, r2 := res.OrderA.ID, res.OrderB.ID

	testutil.MustNoErr(t, db.UpdateOrderStatus(r1, string(orders.StatusStaged)), "R1 staged")
	testutil.MustNoErr(t, db.UpdateOrderStatus(r2, string(orders.StatusQueued)), "R2 queued")

	err = eng.ReleaseStagedOrders(nodeID, ReleaseDisposition{CalledBy: "operator:test"})
	var held *release.HeldError
	if !errors.As(err, &held) || held.Gate != release.G7 {
		t.Fatalf("release returned %v, want a G7 hold — R1 would set a carrier on the "+
			"backfill position R2 has not cleared, on a pair whose runtime slots the produce door wrote", err)
	}
}
