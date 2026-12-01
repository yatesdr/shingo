// capacity.go: the dropoff-capacity gate, asked at every planning-time
// dispatch path so a full destination queues the order instead of racing the
// scanner. A concrete node is blocked while a bin stands on it or an order
// holding a claimed bin is inbound; an NGRP parent is blocked when every child
// is (checkNGRPCapacity), which makes "all children full" a queue rather than
// a fail; a LANE or _TRANSIT passes through to whoever resolves it at
// dispatch. It is pure reads: a plan's verdict says "the destination has no
// room", and dispatch's CheckDropoffCapacity says it in the queue vocabulary.

package plan

import (
	"database/sql"
	"errors"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/domain"
	"shingocore/kanban"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

// CapacityDB is the read interface used by the capacity gate. Kept
// narrow so the gate can be exercised against a fake store in tests
// without spinning up the full dispatcher harness. The concrete *store.DB
// satisfies it (the planner's Reader includes it).
type CapacityDB interface {
	GetNodeByDotName(name string) (*nodes.Node, error)
	CountBinsByNode(nodeID int64) (int, error)
	CountInFlightOrdersByDeliveryNodeExcluding(name string, excludeID int64) (int, error)
	// ListChildNodes returns the children of an NGRP for saturation
	// checking — when every child is full, the NGRP destination as a
	// whole is "blocked" and the order should queue rather than fail at
	// dispatch.
	ListChildNodes(parentID int64) ([]*nodes.Node, error)

	// The kanban level, read through the same two calls the resolver reads it
	// with, so the gate and the resolver agree whether a group can take a
	// carrier: a group at its level has empty positions that are spoken for,
	// and a gate that missed that would admit an order the resolver refuses.
	ListKanbanLevels(groupNodeID int64) ([]nodes.KanbanLevel, error)
	CountEmptyBinsOfTypeInGroup(binTypeCode string, groupNodeID int64, h domain.Height) (int, error)

	// The per-node Allowed Bin Types fence, for the same reason one question
	// over: a group whose only free positions are fenced against the arriving
	// carrier has no room for it. BinTypeForOrder is the store method the
	// resolver derives the carrier from, keyed on the asking order, so the two
	// answer alike about what is arriving.
	GetEffectiveBinTypes(nodeID int64) ([]*bins.BinType, error)
	BinTypeForOrder(orderID int64, group string) (*int64, protocol.CarrierState, error)
	// TopsAndBottomsWant is a level's tops & bottoms row, read only for a cart
	// at 0 (kanban.AtLevel's row).
	TopsAndBottomsWant(groupNodeID, binTypeID int64) (int, bool, error)
	// BinTypeBareOf names the carrier a bare marker stands for, so a slot
	// fenced to the carrier admits the bare cart too (bins.TypeAdmits).
	BinTypeBareOf(binTypeID int64) (*int64, error)
}

// CapacityVerdict is a blocked gate's answer: the cause naming which shape of
// block it was, and the params the operator sentence is generated from. The
// zero value is "not blocked". Dispatch translates it to its CapacityBlock.
type CapacityVerdict struct {
	Cause  Cause
	Params Params
	// Stated is the cart as the gate settled it, for a group's verdict: the park's
	// overflow arm reuses it rather than reading the cart again.
	Stated binresolver.BinTypeStatement
	// Node is the destination as the gate read it, on a physical node's block
	// (dropoff-occupied, dropoff-inflight): the scanner's back-to-group asks its
	// parent before reading anything (dispatch.Dispatcher.BackToGroupOnSlotBlock).
	Node *nodes.Node
}

// DropoffCapacity returns (false, zero) when the named delivery node can accept
// a bin now, and (true, block) when it cannot: block.Cause names the shape of
// refusal, which a caller writes through rather than a coarse tag, since the
// causes have different releasers. excludeOrderID is the caller's own order (0
// for a preview). Capacity is two physical facts and no status: no bin at the
// node, and no other order holding a claimed bin delivering there
// (orders.InFlightForDropoffSQL). An empty or unknown name is not blocked, so
// the dispatch fails with the real error; a failed read is blocked,
// capacity-check-failed.
// PIN: TestCollision_PlainStoreIsRefusedFromACorridorAComplexOrderOccupies (dispatch)
func DropoffCapacity(db CapacityDB, deliveryNode string, excludeOrderID int64) (blocked bool, block CapacityVerdict) {
	return DropoffCapacityOver(db, db, deliveryNode, excludeOrderID)
}

// DropoffCapacityOver is DropoffCapacity with the destination read by name
// through byName: the store, or a complex attempt's one read of its plan
// (dispatch's attemptNodes, which answers as the store does). Every other read
// is db's, and the call is observed on db, as DropoffCapacity's is, so the
// zero-write books still bracket it.
// PIN: TestAttemptNodes_AnswerAsTheStoreDoes (dispatch)
func DropoffCapacityOver(db CapacityDB, byName NodeByName, deliveryNode string, excludeOrderID int64) (blocked bool, block CapacityVerdict) {
	defer observe(db, "capacity")()
	return dropoffCapacityForTypeOver(db, byName, deliveryNode, excludeOrderID,
		binresolver.UnknownBinType("the capacity gate: no type named"))
}

// DropoffCapacityForType is DropoffCapacity for a caller that holds the
// arriving cart: the cancel-return's chooser (engine, through
// dispatch.CheckDropoffCapacityForType), the clear's home choice and the
// planner's move, each stating the cart (binresolver.KnownCarrier). Every other
// caller goes through DropoffCapacity, and the NGRP arm derives the type and
// the cart's state from the asking order it excludes (BinTypeForOrder), as the
// resolver does. The cart changes only the level question: occupancy is
// physical whatever is arriving.
func DropoffCapacityForType(db CapacityDB, deliveryNode string, excludeOrderID int64,
	stated binresolver.BinTypeStatement) (blocked bool, block CapacityVerdict) {
	return dropoffCapacityForTypeOver(db, db, deliveryNode, excludeOrderID, stated)
}

// dropoffCapacityForTypeOver is DropoffCapacityForType with the destination read
// by name through byName (DropoffCapacityOver).
func dropoffCapacityForTypeOver(db CapacityDB, byName NodeByName, deliveryNode string, excludeOrderID int64,
	stated binresolver.BinTypeStatement) (blocked bool, block CapacityVerdict) {
	if deliveryNode == "" {
		return false, CapacityVerdict{}
	}
	params := Params{Destination: deliveryNode}
	node, err := byName.GetNodeByDotName(deliveryNode)
	switch {
	case errors.Is(err, sql.ErrNoRows), err == nil && node == nil:
		// No such node — let dispatch produce the real error.
		return false, CapacityVerdict{}
	case err != nil:
		return true, CapacityVerdict{Cause: CauseCapacityCheckFailed, Params: params}
	}
	return DropoffCapacityAt(db, node, deliveryNode, excludeOrderID, stated)
}

// DropoffCapacityAt is DropoffCapacityForType for a caller already holding the node
// the name resolves to.
func DropoffCapacityAt(db CapacityDB, node *nodes.Node, deliveryNode string, excludeOrderID int64,
	stated binresolver.BinTypeStatement) (blocked bool, block CapacityVerdict) {
	params := Params{Destination: deliveryNode}
	if node.IsSynthetic {
		if node.NodeTypeCode == protocol.NodeClassNGRP {
			return checkNGRPCapacity(db, node, deliveryNode, excludeOrderID, stated)
		}
		// LANE, _TRANSIT and other synthetic types defer to whoever resolves
		// them at dispatch: _TRANSIT is no dropoff, and LANE depth and burial
		// are the lane-aware planners'.
		return false, CapacityVerdict{}
	}
	count, err := db.CountBinsByNode(node.ID)
	if err != nil {
		// Fail closed: if occupancy can't be read, don't risk dropping onto a
		// possibly-full node — gate the order so it queues until the check works.
		return true, CapacityVerdict{Cause: CauseCapacityCheckFailed, Params: params}
	}
	if count > 0 {
		// Carry the count into the sentence: "a bin is sitting there" (go
		// clear it) and "an order is on its way" (wait) want different
		// operator responses, and queue_cause reaches no surface.
		p := params
		p.BlockingBins = count
		return true, CapacityVerdict{Cause: CauseDropoffOccupied, Params: p, Node: node}
	}
	inFlight, err := db.CountInFlightOrdersByDeliveryNodeExcluding(deliveryNode, excludeOrderID)
	if err != nil {
		// Fail closed on the in-flight read as well.
		return true, CapacityVerdict{Cause: CauseCapacityCheckFailed, Params: params}
	}
	if inFlight > 0 {
		p := params
		p.InboundOrders = inFlight
		return true, CapacityVerdict{Cause: CauseDropoffInflight, Params: p, Node: node}
	}
	return false, CapacityVerdict{}
}

// checkNGRPCapacity walks the children of an NGRP destination and returns
// blocked only when every enabled, non-synthetic child admitting the carrier
// is occupied or has an in-flight order inbound (excludeOrderID excluded, so
// an order does not collide with itself). A child that cannot be read is not
// free: it fails closed, and a group with no free child and one unreadable
// reports capacity-check-failed, not ngrp-full, since only fullness sends an
// operator to clear a group. The window between this check and the
// resolver's pick is the claim race's: the loser re-queues (claim_failed).
func checkNGRPCapacity(db CapacityDB, ngrp *nodes.Node, ngrpName string, excludeOrderID int64,
	stated binresolver.BinTypeStatement) (blocked bool, block CapacityVerdict) {

	params := Params{Destination: ngrpName}

	// The carrier's type, derived as the resolver derives it (settleBinType)
	// from the asking order, before the level question, which is per type when
	// the type is known.
	// PIN: TestUnloaderEmptyOut_NamedBinIsNotParkedByAnotherTypeOverLevel (engine)
	if stated.TypeID() == nil && excludeOrderID != 0 {
		if id, state, err := db.BinTypeForOrder(excludeOrderID, ngrpName); err == nil && id != nil {
			stated = binresolver.KnownTypeInState(*id, state)
		}
	}
	binTypeID := stated.TypeID()
	defer func() { block.Stated = stated }()

	// The level before the physics: a kanban at its level has free positions
	// spoken for, so the order parks here under ngrp-at-level, through the
	// resolver's own predicate, rather than being refused a layer deeper.
	if atLevel, err := ngrpAtLevel(db, ngrp, stated); err != nil {
		// Unknown is not permission, and it is not a claim of fullness either —
		// it is the check failing, which has its own cause.
		return true, CapacityVerdict{Cause: CauseCapacityCheckFailed, Params: params}
	} else if atLevel {
		// AtLevel, so the sentence says the group is holding what it was told to
		// hold rather than "waiting for a slot" — there are free positions, and
		// an operator sent to look for room finds room and no explanation.
		atLevelParams := params
		atLevelParams.AtLevel = true
		return true, CapacityVerdict{Cause: CauseNGRPAtLevel, Params: atLevelParams}
	}
	children, err := db.ListChildNodes(ngrp.ID)
	if err != nil {
		// The child list itself is unreadable, so nothing below can be judged.
		return true, CapacityVerdict{Cause: CauseCapacityCheckFailed, Params: params}
	}
	if len(children) == 0 {
		// A genuinely empty group passes through, so the resolver's own
		// failure surfaces rather than being masked as a queue.
		return false, CapacityVerdict{}
	}
	// Enabled and admissible are counted apart. No enabled child is structural
	// and passes through to the resolver's failure; enabled children that all
	// refuse this carrier are a capacity fact about this order, and block as
	// ngrp-full, so a fenced group is not admitted and refused a layer deeper.
	enabledCount := 0
	admissible := 0
	freeCount := 0
	unreadable := 0
	for _, child := range children {
		if !child.Enabled || child.IsSynthetic {
			continue
		}
		enabledCount++
		// A read failure counts the child as unreadable, not free or fenced,
		// as the two occupancy reads below do.
		allowed, aErr := BinTypeAllowedAt(db, child.ID, binTypeID)
		if aErr != nil {
			admissible++
			unreadable++
			continue
		}
		if !allowed {
			continue
		}
		admissible++
		c, cErr := db.CountBinsByNode(child.ID)
		if cErr != nil {
			unreadable++
			continue // not counted free: we did not learn that it is
		}
		if c > 0 {
			continue
		}
		inflight, iErr := db.CountInFlightOrdersByDeliveryNodeExcluding(child.Name, excludeOrderID)
		if iErr != nil {
			unreadable++
			continue
		}
		if inflight > 0 {
			continue
		}
		freeCount++
	}
	if enabledCount == 0 {
		// No usable children at all — the resolver will fail; pass
		// through so the failure surfaces with the resolver's reason
		// rather than masking it as a queue.
		return false, CapacityVerdict{}
	}
	if freeCount > 0 {
		return false, CapacityVerdict{}
	}
	if admissible == 0 {
		// Positions exist and all are fenced against this carrier: full, from
		// this order's side, and blocked here before the resolver refuses it.
		return true, CapacityVerdict{Cause: CauseNGRPFull, Params: params}
	}
	if unreadable > 0 {
		// No free child was FOUND, but at least one could not be looked at, so
		// "full" is not something this run is entitled to say.
		return true, CapacityVerdict{Cause: CauseCapacityCheckFailed, Params: params}
	}
	return true, CapacityVerdict{Cause: CauseNGRPFull, Params: params}
}

// BinTypeAllowedAt is the gate's asking of the one carrier question
// (binresolver.CarrierAllowedAt), as binresolver's binTypeAllowed asks it: a
// nil type narrows nothing, and an empty list refuses nothing. The error is
// returned, not swallowed into a refusal: the resolver can refuse a slot and
// try the next, but this gate decides whether the whole group is full, so a
// read fault surfaces as capacity-check-failed rather than as "the group is
// full".
func BinTypeAllowedAt(db CapacityDB, nodeID int64, binTypeID *int64) (bool, error) {
	if binTypeID == nil {
		return true, nil
	}
	return binresolver.CarrierAllowedAt(db, nodeID, *binTypeID)
}

// ngrpAtLevel is the gate's level question: the group's declared
// levels, asked through kanban.AtLevel — the resolver's own
// function, so the gate and the resolver cannot disagree about whether a group
// is full — with the same count the resolver passes.
func ngrpAtLevel(db CapacityDB, ngrp *nodes.Node, stated binresolver.BinTypeStatement) (bool, error) {
	levels, err := db.ListKanbanLevels(ngrp.ID)
	if err != nil {
		return false, err
	}
	return kanban.AtLevel(levels, stated.TypeID(), stated.State(),
		func(code string, h domain.Height) (int, error) {
			return db.CountEmptyBinsOfTypeInGroup(code, ngrp.ID, h)
		},
		func(binTypeID int64) (int, bool, error) { return db.TopsAndBottomsWant(ngrp.ID, binTypeID) })
}
