package engine

import (
	"fmt"

	"shingo/protocol"
	"shingoedge/store/processes"
)

// ProducePlan describes everything RequestProduceSwap will do for a given
// (node, runtime, claim) triple. Pure: no DB, fleet or order-manager calls.
// It carries no manifest and resets no count: the departing bin is finalized
// at the operator's RELEASE (finalizeDepartingProduce).
//
// Build with BuildProducePlan; apply with applyProducePlan.
type ProducePlan struct {
	// Dispatch is the shared swap-mode dispatch for sequential / single_robot /
	// two_robot / two_robot_press_index. A claim whose type has no swap of its
	// own is refused (noSwapOfItsOwn). Nil on a vacant line's
	// plan (SimpleMove), and when a finalizing request with nothing counted
	// drops the swap and keeps the chain (requestProduceSwapFor); the apply's
	// swap arm runs only on a non-nil Dispatch.
	Dispatch *SwapDispatch

	// Chain is what the dependent positions of a press need before its swap can
	// index from them (chainReadiness): the clears and the primes, created ahead
	// of the swap, or alongside the empty to a vacant line
	// (createClearsThenPrimes).
	Chain Readiness

	// SimpleMove is the empty-line plan (planVacantLine): Core reports no bin on the
	// line, so there is nothing to lift and the swap collapses to one plain
	// order bringing an empty from SimpleSource. FromSpot says SimpleSource is
	// the keep-staged spot, whose standing spare is moved rather than retrieved.
	// Mutually exclusive with Dispatch.
	SimpleMove   bool
	SimpleSource string
	FromSpot     bool
}

// OrderCount is how many order rows applying this plan creates, the demand
// episode's expected_orders: the mirror of ConsumePlan.OrderCount, which says
// why the unit matters.
func (p *ProducePlan) OrderCount() int {
	if p == nil {
		return 0
	}
	// One row per clear and per prime, then the line's delivery or the swap's
	// legs.
	n := p.Chain.Count()
	switch {
	case p.SimpleMove:
		n++
	case p.Dispatch != nil:
		n += len(p.Dispatch.Orders) + p.Dispatch.FollowOns
	}
	return n
}

// BuildProducePlan validates the (node, runtime, claim) triple and composes
// the produce plan for the claim's swap mode. Pure: no DB, fleet or
// order-manager calls. occupancy is Engine.claimOccupancy's map, read as the
// consume side reads it (a missing entry reads occupied). deck is what the
// request read of the dependent positions (chainReadiness): what stands on
// each and whether a carrier is on its way, so a second request while the
// first prime travels adds nothing. Validation errors are returned unwrapped,
// so the apply's error text stays stable.
// PIN: TestBuildProducePlan_AlreadyPrimedAddsNoPrime
func BuildProducePlan(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, occupancy map[string]bool, deck Deck) (*ProducePlan, error) {
	if claim == nil {
		return nil, fmt.Errorf("node %s has no active claim", node.Name)
	}
	if claim.Role != protocol.ClaimRoleProduce {
		return nil, fmt.Errorf("node %s is not a produce node", node.Name)
	}

	if err := noSwapOfItsOwn(node, claim); err != nil {
		return nil, err
	}

	// A VACANT POSITION GETS A BIN, in every mode and for both roles
	// (planVacantLine): every swap opens by lifting the line's bin, and with
	// none there a single-robot lift holds at Core for good and a two-robot or
	// sequential removal is skipped. The caller gates a vacant line's delivery
	// (gateLineRows).
	bare, err := planVacantLine(node, claim, occupancy, deck)
	if err != nil {
		return nil, err
	}
	if bare != nil && bare.dest != "" {
		return &ProducePlan{SimpleMove: true, SimpleSource: bare.source, Chain: bare.chain}, nil
	}

	// NO COUNT HERE. Whether a request may ask with nothing counted is the
	// question of the request that finalizes a filled bin (requestProduceSwapFor),
	// not of what the line needs.
	plan := &ProducePlan{}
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
