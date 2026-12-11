package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store/processes"
)

func produceClaim(swapMode protocol.SwapMode) *processes.NodeClaim {
	return &processes.NodeClaim{
		Role:                protocol.ClaimRoleProduce,
		SwapMode:            swapMode,
		PayloadCode:         "WIDGET-A",
		CoreNodeName:        "PRODUCE-NODE",
		InboundSource:       "EMPTY-STORAGE",
		InboundStaging:      "PRODUCE-IN-STAGING",
		OutboundStaging:     "PRODUCE-OUT-STAGING",
		OutboundDestination: "FILLED-STORAGE",
		PairedCoreNode:      "PRODUCE-NODE-BACK",
	}
}

func produceFixtures(swapMode protocol.SwapMode) (*processes.Node, *processes.RuntimeState, *processes.NodeClaim) {
	node := &processes.Node{ID: 1, Name: "PRODUCE-NODE"}
	runtime := &processes.RuntimeState{RemainingUOPCached: 50}
	return node, runtime, produceClaim(swapMode)
}

func TestBuildProducePlan_NoSwapModeErrors(t *testing.T) {
	t.Parallel()
	node, runtime, claim := produceFixtures("")

	// Produce with no swap mode (retired simple-produce) must fail loud.
	if _, err := BuildProducePlan(node, runtime, claim, nil, Deck{}); err == nil {
		t.Fatal("BuildProducePlan: want error for a produce claim with no swap mode")
	}
}

func TestBuildProducePlan_Sequential(t *testing.T) {
	t.Parallel()
	node, runtime, claim := produceFixtures("sequential")

	plan, err := BuildProducePlan(node, runtime, claim, nil, Deck{})
	testutil.MustNoErr(t, err, "BuildProducePlan")
	if plan.Dispatch == nil {
		t.Fatalf("sequential must have a Dispatch")
	}
	if !plan.Dispatch.Orders[0].AutoConfirm {
		t.Errorf("sequential's removal order is dispatched via the auto-confirm path; order A's AutoConfirm = false, want true")
	}
	if plan.Dispatch.steps(1) != nil {
		t.Errorf("sequential is single-order; there should be no order B")
	}
}

func TestBuildProducePlan_TwoRobotPressIndex_OK(t *testing.T) {
	t.Parallel()
	node, runtime, claim := produceFixtures("two_robot_press_index")

	plan, err := BuildProducePlan(node, runtime, claim, nil, Deck{})
	testutil.MustNoErr(t, err, "BuildProducePlan")
	if plan.Dispatch == nil || plan.Dispatch.steps(0) == nil || plan.Dispatch.steps(1) == nil {
		t.Errorf("two_robot_press_index must produce both R1 and R2 steps via Dispatch")
	}
}

func TestBuildProducePlan_PreconditionErrors(t *testing.T) {
	t.Parallel()
	node, runtime, claim := produceFixtures("")

	t.Run("nil_claim", func(t *testing.T) {
		if _, err := BuildProducePlan(node, runtime, nil, nil, Deck{}); err == nil {
			t.Fatalf("expected error for nil claim")
		}
	})

	t.Run("wrong_role", func(t *testing.T) {
		c := *claim
		c.Role = protocol.ClaimRoleConsume
		if _, err := BuildProducePlan(node, runtime, &c, nil, Deck{}); err == nil {
			t.Fatalf("expected error for non-produce role")
		}
	})
}
