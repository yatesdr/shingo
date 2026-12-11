package engine

import (
	"fmt"

	"shingo/protocol"
	"shingoedge/store/processes"
)

// ConsumePlan describes everything requestNodeFromClaim will do for a
// given (node, runtime, claim) triple. Pure — no DB, fleet, or order-
// manager calls. Captures the consume-specific concerns (the simple-move
// inbound delivery and the node-empty downgrade) on top of the shared
// swap dispatch.
//
// Build with BuildConsumePlan; apply with applyConsumePlan.
type ConsumePlan struct {
	// Quantity is the operator-requested quantity for the order(s); plumbed
	// through unchanged from RequestNodeMaterial.
	Quantity int64
	// AutoConfirm is the merged claim+config auto-confirm signal for the
	// SimpleMove path (claim.AutoConfirm || cfg.Web.AutoConfirm). Unused
	// for Dispatch — those modes drive their own per-leg auto-confirm.
	AutoConfirm bool

	// SimpleMove is true when the apply caller should issue a single
	// CreateMoveOrder from SimpleSource → SimpleDest: the swap would otherwise
	// dispatch, but the node was telemetry-reported empty, so the swap is
	// downgraded to a delivery (planVacantLine). A swap type with no swap of
	// its own is refused instead of given a plain move (noSwapOfItsOwn).
	// Mutually exclusive with Dispatch.
	SimpleMove               bool
	SimpleSource, SimpleDest string
	DowngradedFromSwapMode   protocol.SwapMode // the claim's mode when SimpleMove is the vacant line's delivery

	// Chain is what the dependent positions of a press need before its swap
	// can index from them (chainReadiness): the clears and the primes, created
	// ahead of the swap, or alongside the delivery to a vacant line
	// (createClearsThenPrimes). Order tracking stays on the head node's
	// runtime; the chain's orders are not sibling-linked.
	Chain Readiness

	// Dispatch is the shared swap-mode dispatch for sequential / single_robot
	// / two_robot / two_robot_press_index. Nil when SimpleMove is true.
	Dispatch *SwapDispatch
}

// OrderCount is how many order rows applying this plan creates: a demand
// episode's expected_orders. The unit is the point. RequestNodeMaterial(node,
// 1) asks for one bin, and the plan expands it into rows (one plain delivery,
// a swap's legs and follow-ons, one per clear and prime), so a literal 1 would
// read a healthy swap episode as waste and a bad one as ordinary. Taken from
// the plan, the count is the system's own stated intent, and a healthy episode
// reads 1.0 whatever its choreography.
// PIN: TestBuildConsumePlan_PressIndexAllEmptyPrimes, TestBuildProducePlan_VacantOnDeck_PrimeAheadOfTheSwap
func (p *ConsumePlan) OrderCount() int {
	if p == nil {
		return 0
	}
	n := p.Chain.Count()
	switch {
	case p.SimpleMove:
		n++
	case p.Dispatch != nil:
		n += len(p.Dispatch.Orders) + p.Dispatch.FollowOns
	}
	return n
}

// BuildConsumePlan validates the (node, runtime, claim) triple and composes
// the consume-request plan for the claim's swap mode. Pure: no DB, fleet or
// order-manager calls. occupancy is Engine.claimOccupancy's map (a missing
// entry reads occupied); a head reported empty downgrades the swap to a
// SimpleMove (planVacantLine), a proposal the caller gates with gateLineRows.
// A press's dependent positions get chainReadiness's chain, beside the head's
// delivery or ahead of the swap; deck says what stands on each and what is
// coming. autoConfirm is the merged claim and config signal, passed in so the
// planner stays config-free. Validation errors are returned unwrapped, so the
// apply's error text stays stable.
func BuildConsumePlan(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, quantity int64, occupancy map[string]bool, deck Deck, autoConfirm bool) (*ConsumePlan, error) {
	if claim == nil {
		return nil, fmt.Errorf("node %s has no active claim", node.Name)
	}
	if claim.Role != protocol.ClaimRoleConsume {
		return nil, fmt.Errorf("node %s is not a consume node", node.Name)
	}
	if quantity < 1 {
		quantity = 1
	}

	if err := noSwapOfItsOwn(node, claim); err != nil {
		return nil, err
	}

	plan := &ConsumePlan{
		Quantity:    quantity,
		AutoConfirm: autoConfirm,
	}

	// Node-empty downgrade: a line with no bin gets the plain delivery the vacant
	// line needs (planVacantLine) instead of a swap with nothing to lift, in every
	// mode. requestNodeFromClaim gates it with gateLineRows before applying
	// it. A press whose head holds a bin and whose dependent positions are not
	// ready gets their chain ahead of the swap, as a produce press does.
	bare, err := planVacantLine(node, claim, occupancy, deck)
	if err != nil {
		return nil, err
	}
	if bare != nil && bare.dest != "" {
		plan.SimpleMove = true
		plan.SimpleSource = bare.source
		plan.SimpleDest = bare.dest
		plan.DowngradedFromSwapMode = claim.SwapMode
		plan.Chain = bare.chain
		return plan, nil
	}
	if bare != nil {
		plan.Chain = bare.chain
	}

	dispatch, err := buildSwapDispatchWith(node, claim, deck.Kinds)
	if err != nil {
		return nil, err
	}
	plan.Dispatch = dispatch
	return plan, nil
}

// isOccupied reads the occupancy map with the same missing-entry-means-
// occupied default the apply caller applies to Core telemetry failures.
// Keeps the downgrade trigger and the paired-prime check on identical
// semantics so a Core blip can't half-fire the downgrade.
func isOccupied(occupancy map[string]bool, coreNodeName string) bool {
	if coreNodeName == "" {
		return true
	}
	occ, ok := occupancy[coreNodeName]
	if !ok {
		return true
	}
	return occ
}
