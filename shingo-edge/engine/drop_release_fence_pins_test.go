package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// The drop-changeover release is written like the lineside release. The
// release ends no generation: it writes the
// declared count on the seat at its RELEASE row, which the disposition names,
// and carries no stream fence, so Core declares it at the row with no bump and
// the ticks until the lift stay the carrier's in both books (R1); a drop
// released as empty is charged until the lift like any other.

// dropConsumeRelease builds a consume cell whose incoming style drops the
// node, with its evac leg staged, and releases it with d.
func dropConsumeRelease(t *testing.T, d ReleaseDisposition) (*relHarness, []protocol.OrderRelease) {
	t.Helper()
	h := newRelHarness(t)
	coAt(coSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume, drop: true}, "evac", protocol.StatusStaged)(h)
	h.mark()
	testutil.MustNoErr(t, h.eng.ReleaseOrderWithLineside(h.leg("evac"), d), "drop release")
	envs := h.releaseEnvelopes()["evac"]
	if len(envs) != 1 {
		t.Fatalf("drop release sent %d OrderRelease envelopes for the evac leg, want 1", len(envs))
	}
	return h, envs
}

// TestPinDropRelease_IsFencedAndChargesTheBinUntilTheLift: SEND PARTIAL BACK 7
// on a consume drop. The release names its RELEASE row, carries no stream
// fence, and the seat reads the declared 7, so a tick after the release lands
// on 7 in both books.
//
// Scar: at a plant a changeover that dropped its node released the evac with
// the toClaim bookkeeping skipped and no disposition, so the returning bin's
// manifest arrived empty instead of carrying the operator's partial count (node
// ALN_002). The drop release passes the disposition through
// (releaseOrderDropFastPath), and the RemainingUOP of 7 here is that count.
func TestPinDropRelease_IsFencedAndChargesTheBinUntilTheLift(t *testing.T) {
	t.Parallel()
	h, envs := dropConsumeRelease(t, dispPartial(7))
	rel := envs[0]
	if rel.RemainingUOP == nil || *rel.RemainingUOP != 7 {
		t.Fatalf("release RemainingUOP = %v, want 7", rel.RemainingUOP)
	}
	if rel.AsOf != nil {
		t.Errorf("the drop release carries a stream fence %+v, want none: Core declares it at its log row", rel.AsOf)
	}
	if rel.Disposition == nil || rel.Disposition.LogID == 0 {
		t.Fatalf("the drop release names no RELEASE row (%+v): Core would bump the generation at the release, and "+
			"the ticks until the lift would be dropped as stale (R1: a release ends no generation)", rel.Disposition)
	}
	rt, err := h.db.GetProcessNodeRuntime(h.nodeID)
	testutil.MustNoErr(t, err, "read the seat")
	if rt.RemainingUOPCached != 7 {
		t.Errorf("seat count after the release = %d, want the declared 7 (the count its row is at)", rt.RemainingUOPCached)
	}
}
