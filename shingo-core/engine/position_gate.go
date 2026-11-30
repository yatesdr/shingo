package engine

import (
	"fmt"

	"shingo/protocol"
	"shingocore/fleet"
	"shingocore/store/bins"
)

// CanEnterPosition implements fleet.PositionGate: the plant's one-bin-per-node
// invariant, taught to the simulator, which completes blocks on a timer where
// a real robot stalls at an occupied position. Only a placement is held, read
// from the block's action as Core sent it (fleet.OrderBlock.Action): a pickup
// or a wait held would deadlock the robot against its own bin. A dropoff onto
// another bin holds, reporting the blocker's owner (BlockerClaimedBy, nil for
// nobody); synthetic nodes are exempt. A read failure passes, except an
// occupied position whose order cannot be resolved, which holds: occupancy is
// then a fact already read.
// PIN: TestPositionGate_NeverHoldsAPickup
// PIN: TestPositionGate_HoldsWhenTheOrderIsUnresolvable
func (e *Engine) CanEnterPosition(vendorOrderID, location, action string) fleet.PositionHold {
	// Only a placement can be obstructed. Anything else — pickup, wait, or a block
	// of no step's kind — passes untouched.
	if action != protocol.ActionDropoff {
		return fleet.PositionHold{}
	}

	blocker, occupied := e.positionOccupiedBy(location, 0)
	if !occupied {
		return fleet.PositionHold{}
	}

	order, err := e.db.GetOrderByVendorID(vendorOrderID)
	if err != nil || order == nil {
		return fleet.PositionHold{
			Held:             true,
			Reason:           fmt.Sprintf("%s holds bin %d and the order is unresolvable", location, blocker.ID),
			BlockerClaimedBy: blocker.ClaimedBy,
		}
	}

	// Re-ask with the order's identity: a bin this order already owns is not an
	// obstruction to itself (a multi-bin order placing beside its own load).
	blocker, occupied = e.positionOccupiedBy(location, order.ID)
	if !occupied {
		return fleet.PositionHold{}
	}
	return fleet.PositionHold{
		Held: true,
		Reason: fmt.Sprintf("%s holds bin %d (claimed by %s), order %d cannot place onto it",
			location, blocker.ID, claimOwner(blocker.ClaimedBy), order.ID),
		BlockerClaimedBy: blocker.ClaimedBy,
	}
}

// positionOccupiedBy is the occupancy half of CanEnterPosition, the one
// spelling of "this position is physically obstructed". forOrderID, when
// non-zero, excludes bins that order already owns (a leg placing beside its
// own load); zero means obstructed by anything. Every read failure reports not
// occupied: a physics model must not invent a stall. The gate's fail-closed
// arm stays at its call site, on a different unknown (ownership, with
// occupancy known). Retired bins never arrive: bins.ListByNode excludes them.
// PIN: TestPositionGate_OccupancyCoreExcludesTheOrdersOwnBin
func (e *Engine) positionOccupiedBy(location string, forOrderID int64) (*bins.Bin, bool) {
	node, err := e.db.GetNodeByDotName(location)
	if err != nil || node == nil || node.IsSynthetic {
		return nil, false
	}
	residents, err := e.db.ListBinsByNode(node.ID)
	if err != nil {
		return nil, false
	}
	for _, b := range residents {
		if forOrderID != 0 && b.ClaimedBy != nil && *b.ClaimedBy == forOrderID {
			continue
		}
		return b, true
	}
	return nil, false
}

func claimOwner(claimedBy *int64) string {
	if claimedBy == nil {
		return "nobody"
	}
	return fmt.Sprintf("order %d", *claimedBy)
}

// Compile-time check: the engine satisfies the gate the simulator asks for.
var _ fleet.PositionGate = (*Engine)(nil)
