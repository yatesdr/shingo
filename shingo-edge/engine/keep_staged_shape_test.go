package engine

import (
	"testing"

	"shingo/protocol"
	"shingoedge/store/processes"
)

// keepStagedClaim is the golden claim keeping its spare on its inbound staging,
// where the robot waits under it.
func keepStagedClaim(role protocol.ClaimRole, mode protocol.SwapMode, payload string) *processes.NodeClaim {
	c := goldenClaim(role, mode, payload, false)
	c.PairedCoreNode = "" // single_robot forbids pairing; two_robot does not read it
	c.KeepStagedNode = c.InboundStaging
	return c
}

// A keep-staged FROM claim changing over to a claim that keeps no spare is
// planned like any other changeover: the full shape for the to-claim. The spare
// left on the spot is Core's to take home, asked by START (leaveSpots).
func TestPlanNodeAction_KeepStagedFromClaimIsPlanned(t *testing.T) {
	t.Parallel()
	for _, mode := range []protocol.SwapMode{protocol.SwapModeTwoRobot, protocol.SwapModeSingleRobot} {
		from := keepStagedClaim(protocol.ClaimRoleConsume, mode, "P-FROM")
		to := keepStagedClaim(protocol.ClaimRoleConsume, mode, "P-TO")
		to.KeepStagedNode = ""
		action := planNodeAction(ChangeoverNodeDiff{CoreNodeName: "LINE", Situation: SituationSwap,
			FromClaim: from, ToClaim: to}, &processes.Node{ID: 1, Name: "LINE"}, false, nil)
		if action.Err != nil {
			t.Fatalf("%s: a keep-staged from-claim was refused: %v", mode, action.Err)
		}
		if refills := refillPickupsIn(action, to.InboundSource); len(refills) == 0 {
			t.Errorf("%s: the to-claim keeps no spare, so its supply fetches from %q; it did not", mode, to.InboundSource)
		}
	}
}
