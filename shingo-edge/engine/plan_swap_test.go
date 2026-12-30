package engine

import (
	"strings"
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

func consumeClaim(swapMode protocol.SwapMode) *processes.NodeClaim {
	return &processes.NodeClaim{
		Role:                protocol.ClaimRoleConsume,
		SwapMode:            swapMode,
		PayloadCode:         "WIDGET-A",
		CoreNodeName:        "CONSUME-NODE",
		InboundSource:       "FILLED-STORAGE",
		InboundStaging:      "CONSUME-IN-STAGING",
		OutboundStaging:     "CONSUME-OUT-STAGING",
		OutboundDestination: "EMPTY-STORAGE",
		PairedCoreNode:      "CONSUME-NODE-BACK",
		AutoConfirm:         false,
	}
}

// TestPlanSwap_WhatARequestRefusesToPlan: a request of one role at the other's
// line, and a claim whose swap type has no swap of its own (a stored "simple"
// row, or none), each refused in words that name it.
//
// Scar: a "simple" row got a bare delivery from its source on an occupied line.
func TestPlanSwap_WhatARequestRefusesToPlan(t *testing.T) {
	t.Parallel()
	eng, node := &Engine{}, &processes.Node{ID: 1, Name: "LINE"}
	full, empty := protocol.ClaimRoleConsume, protocol.ClaimRoleProduce
	for _, c := range []struct {
		name  string
		claim *processes.NodeClaim
		asked protocol.ClaimRole
		want  string
	}{
		{"a full asked at a produce line", produceClaim(protocol.SwapModeTwoRobot), full, "is not a consume node"},
		{"an empty asked at a consume line", consumeClaim(protocol.SwapModeTwoRobot), empty, "is not a produce node"},
		{"a simple consume row", consumeClaim("simple"), full, `the swap type "simple" has no swap of its own`},
		{"a produce row with no swap type", produceClaim(""), empty, `the swap type "" has no swap of its own`},
	} {
		if swap, err := eng.planSwap(node, c.claim, c.asked); swap != nil || err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: planned %+v, error %v; want a refusal saying %q", c.name, swap, err, c.want)
		}
	}
	for _, claim := range []*processes.NodeClaim{consumeClaim(protocol.SwapModeTwoRobot), produceClaim(protocol.SwapModeTwoRobot)} {
		swap, err := eng.planSwap(node, claim, claim.Role)
		testutil.MustNoErr(t, err, "the line's own role")
		if swap.orderCount() != 2 {
			t.Errorf("%s: %d orders, want the pair", claim.Role, swap.orderCount())
		}
	}
}
