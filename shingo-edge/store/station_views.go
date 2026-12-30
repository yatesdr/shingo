package store

import (
	"fmt"

	"shingoedge/domain"
	"shingoedge/store/processes"
)

// StationNodeView and OperatorStationView are the operator-station page's
// view types. The structs live in shingoedge/domain, so www can build them
// without importing this package; the aliases keep the store.X names service
// code uses.
type (
	StationNodeView     = domain.StationNodeView
	OperatorStationView = domain.OperatorStationView
)

// stagedSiblingPair reads the pair off the durable record: the two staged legs
// on this process node, each linked to the other by sibling_order_id (the
// INTEGER FK, not the wire's SiblingOrderUUID). ok is false for anything else:
// two legs linked to third orders, or more than two staged.
func stagedSiblingPair(db *DB, processNodeID int64) (evacID, supplyID *int64, ok bool) {
	staged, err := db.ListStagedOrdersByProcessNode(processNodeID)
	if err != nil || len(staged) != 2 {
		return nil, nil, false
	}
	a, b := staged[0], staged[1]
	if a.SiblingOrderID == nil || *a.SiblingOrderID != b.ID {
		return nil, nil, false
	}
	if b.SiblingOrderID == nil || *b.SiblingOrderID != a.ID {
		return nil, nil, false
	}
	// ORDER BY created_at, so a is the first leg opened: the leg the staged
	// slot would have held, which ResolveSwapPair's positional names call the
	// evac.
	aID, bID := a.ID, b.ID
	return &aID, &bID, true
}

// ReleasesAsPair reports whether a node's swap pair is released as one, by
// /release-staged (Engine.ReleaseStagedOrders), rather than leg by leg through
// /api/orders/{id}/release. The board's pair-wait arm reads it
// (StationNodeView.ReleasesAsPair) and it is ComputeSwapReady's outer gate, so
// the button and the arm that explains its absence agree on which pairs they
// are for. The two-robot family only: sequential links its legs but routes
// each leg's disposition on its own release, single_robot's changeover relay
// releases its swap leg alone, and manual_swap makes no pair.
func ReleasesAsPair(claim *processes.NodeClaim) bool {
	return claim != nil && claim.SwapMode.IsTwoRobot()
}

// ComputeSwapReady reports whether a two-robot pair's single RELEASE shows. It
// resolves the pair as the click does (ResolveSwapPair) and asks for the
// staged-slot leg, the positional evac, at staged with no release sent: the
// release sends the evac first, so a supply parked alone waits. The supply's
// status is not asked: ReleaseStagedOrders sends a driving supply ahead and
// holds one not yet moving, or at a wait Core releases, with an intent that
// goes once it moves (its robot goes to its wait and drives in): one click is
// "go for the pair". For two_robot_press_index, whose positional names are
// inverted, either leg parked will do. A claim outside the two-robot family,
// or a node with no sibling-linked pair (a drop, a single leg), reads false.
// PIN: TestScenario_TwoRobotSupplyDiggingAtThePress_GoesOnThatPress (integration)
// PIN: TestComputeSwapReady_OnlyOneStaged
// PIN: TestComputeSwapReady_SupplyStatusIrrelevant
// PIN: TestComputeSwapReady_PressIndex_EitherLegStaged
// PIN: TestComputeSwapReady_DropHasNoSibling_ViaTaskPointer
// PIN: TestComputeSwapReady_NonTwoRobotClaim
func ComputeSwapReady(db *DB, claim *processes.NodeClaim, runtime *processes.RuntimeState, task *processes.NodeTask) bool {
	if !ReleasesAsPair(claim) {
		return false
	}
	// The click's own resolver, so the board and the click resolve one pair.
	// PIN: TestComputeSwapReady_AnswersFromTheClicksResolver
	evacOrderID, supplyOrderID, err := ResolveSwapPair(db, runtime, task)
	if err != nil || evacOrderID == nil {
		return false
	}
	evac, gerr := db.GetOrder(*evacOrderID)
	if gerr != nil || evac == nil {
		return false
	}
	// The evac alone gates: a supply gate would take the button away while the
	// supply faults, which the release already holds through. A leg whose release
	// went out (Order.ReleaseSent) or waits to go (Order.ReleaseWaits) stands
	// staged until Core says its robot moves, and is not ready again.
	// PIN: TestVersionedRelease_TheTapLeavesTheLegStagedWithItsReleaseSent
	releasable := func(o *domain.Order) bool {
		return o.Status == "staged" && !o.ReleaseSent && !o.ReleaseWaits
	}
	if releasable(evac) {
		return true
	}
	// press-index: role labels are inverted and the legs are fleet-sequenced,
	// so accept the pair as release-ready when the SIBLING leg is parked too.
	// So is a pair whose evac is released already: the tap is the sibling's.
	// PIN: TestRelease_APressBesideAKeptOneReleasesTheOtherRobot
	if (claim.IsPressIndex() || evac.ReleaseWaits) && supplyOrderID != nil {
		if sib, serr := db.GetOrder(*supplyOrderID); serr == nil && sib != nil {
			return releasable(sib)
		}
	}
	return false
}

// ResolveSwapPair returns a two-robot swap's (evac, supply) order IDs: from the
// runtime's StagedOrderID and ActiveOrderID, else from the staged legs linked
// on this node (stagedSiblingPair), else from the changeover task's
// OldMaterialReleaseOrderID, with a missing half read off the found leg's
// sibling pointer. It errors when no leg resolves or the pair is not linked (a
// single-leg flow uses the per-order release). ComputeSwapReady and the
// release (Engine.loadPairLegs, under ReleaseStagedOrders) both resolve
// through it, so the button and the click name one pair. The names are
// positional: see docs/order-lifecycle.md, "Releasing a swap pair".
// PIN: TestResolveSwapPair_TaskFallbackWhenRuntimePointersNil
// PIN: TestResolveSwapPair_FindsThePairFromTheDurableRecord
// PIN: TestComputeSwapReady_StaleActiveOrderPointer
func ResolveSwapPair(db *DB, runtime *processes.RuntimeState, task *processes.NodeTask) (evacID, supplyID *int64, err error) {
	if runtime != nil {
		if runtime.StagedOrderID != nil {
			id := *runtime.StagedOrderID
			evacID = &id
		}
		if runtime.ActiveOrderID != nil {
			id := *runtime.ActiveOrderID
			supplyID = &id
		}
	}
	// With both runtime pointers nil, the staged legs answer before the task:
	// the pointers are two columns of one row, while each staged leg carries
	// its own node and sibling link. Anchored on the staged leg, as the runtime
	// path is, so either rung gives the legs the same names.
	// PIN: TestResolveSwapPair_RuntimePointersStillLead
	// PIN: TestResolveSwapPair_FindsThePairFromTheDurableRecord
	if evacID == nil && supplyID == nil && runtime != nil {
		if a, b, ok := stagedSiblingPair(db, runtime.ProcessNodeID); ok {
			evacID, supplyID = a, b
		}
	}
	// Task fallback, last. The planner stamps task.OldMaterialReleaseOrderID at
	// order-creation time and runtime mutations don't clear it — but it names
	// only the release leg, so it still needs the sibling walk below to find
	// the other half.
	if evacID == nil && supplyID == nil && task != nil && task.OldMaterialReleaseOrderID != nil {
		id := *task.OldMaterialReleaseOrderID
		evacID = &id
	}
	if evacID == nil && supplyID == nil {
		return nil, nil, fmt.Errorf("no tracked orders to release")
	}
	// Walk the sibling pointer for the half we don't have.
	if evacID == nil {
		supply, err := db.GetOrder(*supplyID)
		if err != nil {
			return nil, nil, fmt.Errorf("get supply order %d: %w", *supplyID, err)
		}
		if supply.SiblingOrderID == nil {
			return nil, nil, fmt.Errorf("order %d has no sibling — not a coordinated pair", *supplyID)
		}
		id := *supply.SiblingOrderID
		evacID = &id
	} else if supplyID == nil {
		evac, err := db.GetOrder(*evacID)
		if err != nil {
			return nil, nil, fmt.Errorf("get evac order %d: %w", *evacID, err)
		}
		if evac.SiblingOrderID == nil {
			return nil, nil, fmt.Errorf("order %d has no sibling — not a coordinated pair (single-leg flow should use per-order release)", *evacID)
		}
		id := *evac.SiblingOrderID
		supplyID = &id
	} else {
		// Both halves are set and no sibling pointer has been read here: the
		// evac's must name the supply, or a stale ActiveOrderID on an unrelated
		// live order passes as the supply half. The supply's back-pointer is
		// not read: no caller tells that state apart.
		// PIN: TestComputeSwapReady_StaleActiveOrderPointer
		evac, gerr := db.GetOrder(*evacID)
		if gerr != nil {
			return nil, nil, fmt.Errorf("get evac order %d: %w", *evacID, gerr)
		}
		if evac.SiblingOrderID == nil || *evac.SiblingOrderID != *supplyID {
			return nil, nil, fmt.Errorf("order %d is not paired with %d — stale or missing sibling linkage (single-leg flow should use per-order release)", *evacID, *supplyID)
		}
	}
	return evacID, supplyID, nil
}
