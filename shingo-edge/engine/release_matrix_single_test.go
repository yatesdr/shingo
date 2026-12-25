package engine

// release_matrix_single_test.go — the single_robot steady state.
//
// One robot, one order: it lifts the node's bin and sets the new one in a
// single leg, so it has no pair and no pair door; the operator releases it with
// the per-order click (door 2). Same runner and outcome as the matrix.

import (
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// singleRobot builds a steady-state single_robot node through the REQUEST door
// and names its one order "swap".
func (h *relHarness) singleRobot(role protocol.ClaimRole) {
	h.t.Helper()
	h.seedNode(pairSpec{mode: protocol.SwapModeSingleRobot, role: role})
	var res *NodeOrderResult
	var err error
	if role == protocol.ClaimRoleConsume {
		res, err = h.eng.RequestNodeMaterial(h.nodeID, 1)
	} else {
		res, err = h.eng.RequestProduceSwap(h.nodeID, 0)
	}
	testutil.MustNoErr(h.t, err, "request single_robot swap")
	o := res.Order
	if o == nil {
		o = res.OrderA
	}
	if o == nil {
		h.t.Fatalf("fixture: single_robot request built no order: %+v", res)
	}
	h.addLeg("swap", o.ID)
}

func TestReleaseMatrixSingleRobot(t *testing.T) {
	t.Parallel()
	S := protocol.StatusStaged
	runRelCells(t, []relCell{
		// Produce: the bin's count ships as its ingest at RELEASE (S1b), and the
		// release carries no count.
		{name: "d2/single_robot/swap leg staged",
			want:  "ok | swap=in_transit | rel=swap | ingest=1 capred=0 | uop=0 | env:swap uop=nil kind=-",
			build: func(h *relHarness) { h.singleRobot(protocol.ClaimRoleProduce); statuses(h, "swap", S) },
			act:   orderClick("swap", dispEmpty), probe: probes(pUOP, pEnv)},
		{name: "d2/single_robot/swap leg, curtain live",
			want:  "hold:curtain | swap=staged | rel=- | ingest=1 capred=0 | uop=0",
			build: withCurtain(curtainLive, func(h *relHarness) { h.singleRobot(protocol.ClaimRoleProduce); statuses(h, "swap", S) }),
			act:   orderClick("swap", dispEmpty), probe: probes(pUOP)},
		{name: "d2/single_robot consume/swap leg, PULL PARTS",
			want: "ok | swap=in_transit | rel=swap | ingest=0 capred=-5 | uop=42 | env:swap uop=nil kind=pull_parts",
			build: func(h *relHarness) {
				h.singleRobot(protocol.ClaimRoleConsume)
				statuses(h, "swap", S)
				h.binAtPress(fxCount)
			},
			act: orderClick("swap", dispPull(5)), probe: probes(pUOP, pEnv)},
		// The bin was another part than the line's row allows: its pile is that
		// part's, and the line's strokes, drawing their own part, leave it.
		{name: "d2/single_robot consume/swap leg, PULL PARTS of a part the claim does not allow",
			want: "ok | swap=in_transit | rel=swap | ingest=0 capred=-5 | piles PART-X=0 PART-Y=5",
			build: func(h *relHarness) {
				h.singleRobot(protocol.ClaimRoleConsume)
				statuses(h, "swap", S)
				seatPart(h, fxPartNext, true)
				h.binAtPress(fxCount)
			},
			act: func(h *relHarness) error {
				err := orderClick("swap", ReleaseDisposition{Mode: DispositionCaptureLineside,
					LinesideCapture: map[string]int{fxPartNext: 5}, CalledBy: "operator"})(h)
				tickConsume(h.eng, h.processID, activeStyleOf(h.t, h.eng, h.processID), 2)
				return err
			},
			probe: func(h *relHarness) []string {
				return []string{fmt.Sprintf("piles %s=%d %s=%d", fxPart, h.pile(fxPart), fxPartNext, h.pile(fxPartNext))}
			}},
	})
}
