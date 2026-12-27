// Package binresolver turns a synthetic node (a node group, or a lane in one)
// into the physical child an order takes a bin from or puts one into
// (NodeResolver; ResolveMode is the direction), and asks the carrier questions
// that choice depends on: what a bin's type is (BinTypeStatement) and whether
// that type may stand at a node (CarrierAllowedAt). It reads through Store and
// writes nothing; the planner-purity depguard rule in .golangci.yml keeps the
// store and the hold writers out of it.
package binresolver

import (
	"errors"
	"fmt"
	"shingocore/domain"

	"shingo/protocol"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

// ResolveResult carries the resolved node and optionally a specific bin.
type ResolveResult struct {
	Node *nodes.Node
	Bin  *bins.Bin // set when resolver identified a specific bin
	// PassedOver is the bin FIFO would have taken, when LiftFrom took another
	// from a loader's group; nil otherwise (plan.Plan.PassedOver reads it).
	PassedOver *bins.Bin
}

// ResolveMode says which direction material moves relative to the synthetic
// node being resolved, which is all this package needs to pick a child. It is
// a direction, not an order type: a complex order resolves each step, and one
// order's steps go both ways.
type ResolveMode string

const (
	// ResolveModeRetrieve: take a bin OUT of this node. Picks the child holding
	// the best matching bin.
	ResolveModeRetrieve ResolveMode = "retrieve"
	// ResolveModeStore: put a bin INTO this node. Picks the child with room,
	// consolidating with like payload where it can.
	ResolveModeStore ResolveMode = "store"
)

// NodeResolver resolves a synthetic node to a physical child node.
//
// asker names the order the resolution is for: the lane scans ask the
// dig-lock question for it, and the flat arms leave its own reservation,
// in-flight delivery and slot hold out of the competition. It sits on the
// interface because the caller holding the order is out here; pass
// domain.Anyone where there is none.
type NodeResolver interface {
	Resolve(syntheticNode *nodes.Node, mode ResolveMode, payloadCode string, stated BinTypeStatement,
		asker domain.DigAsker, accept BinFilter) (*ResolveResult, error)
}

// BinFilter says which candidate bins the caller can use; nil accepts every
// bin, and is what every need but a full-carrier one passes
// (plan.Finder.requiresFullCarrier). The scan asks it at selection, so a bin
// the caller cannot use loses the comparison rather than winning it and being
// vetoed afterwards: a veto after the answer re-picks the same favourite every
// pass and never looks at the next candidate. FIFO is untouched for a nil
// filter; a caller with a constraint gets the oldest bin it can use.
// PIN: TestResolveRetrieveInLane_AFilteredMouthLosesTheComparison
type BinFilter func(*bins.Bin) bool

// accepts is nil-safe: no filter means every bin is a candidate.
func (f BinFilter) accepts(b *bins.Bin) bool { return f == nil || b == nil || f(b) }

// ErrNoChildren is a synthetic node's refusal when nothing stands under it.
var ErrNoChildren = errors.New("has no children")

// DefaultResolver resolves synthetic nodes using the database, handing an
// NGRP node, and a LANE retrieve, to the GroupResolver. DB is the narrow Store
// interface (satisfied by *store.DB), so a unit test substitutes a fake.
type DefaultResolver struct {
	DB       Store
	DebugLog func(string, ...any)
}

// Compile-time assertion that *DefaultResolver satisfies NodeResolver.
var _ NodeResolver = (*DefaultResolver)(nil)

func (r *DefaultResolver) dbg(format string, args ...any) {
	if fn := r.DebugLog; fn != nil {
		fn(format, args...)
	}
}

// Resolve selects the best physical child of a synthetic node for the given
// direction of travel.
func (r *DefaultResolver) Resolve(syntheticNode *nodes.Node, mode ResolveMode, payloadCode string, stated BinTypeStatement,
	asker domain.DigAsker, accept BinFilter) (*ResolveResult, error) {
	// A LANE NAMED AS A RETRIEVE SOURCE resolves inside that lane with the group
	// scan's own ranking and buried check (GroupResolver.ResolveRetrieveInLane).
	// Ahead of the child listing below, which that path does not need.
	if syntheticNode.NodeTypeCode == protocol.NodeClassLANE && mode == ResolveModeRetrieve {
		gr := &GroupResolver{DB: r.DB, DebugLog: r.DebugLog}
		return gr.ResolveRetrieveInLane(syntheticNode, payloadCode, asker, accept)
	}
	children, err := r.DB.ListChildNodes(syntheticNode.ID)
	if err != nil {
		return nil, fmt.Errorf("list children of %s: %w", syntheticNode.Name, err)
	}
	if len(children) == 0 {
		return nil, fmt.Errorf("synthetic node %s %w", syntheticNode.Name, ErrNoChildren)
	}

	// Delegate to group resolver for NGRP nodes
	gr := &GroupResolver{DB: r.DB, DebugLog: r.DebugLog}
	if syntheticNode.NodeTypeCode == protocol.NodeClassNGRP {
		switch mode {
		case ResolveModeRetrieve:
			return gr.ResolveRetrieve(syntheticNode, payloadCode, asker, accept)
		case ResolveModeStore:
			return gr.ResolveStore(syntheticNode, payloadCode, stated, asker)
		}
	}

	switch mode {
	case ResolveModeRetrieve:
		node, err := r.resolveRetrieve(children, payloadCode, asker)
		if err != nil {
			return nil, err
		}
		return &ResolveResult{Node: node}, nil
	case ResolveModeStore:
		// A LANE reaches here as well as a flat synthetic node: the dispatcher's
		// resolveSyntheticDropoff keys on IsSynthetic. Both get the bin-type
		// gate, and a lane gets the lane arm's selector (back to front, never
		// behind a bin), the same as a lane reached through its group.
		stated = gr.settleBinType(stated, asker, syntheticNode)
		if syntheticNode.NodeTypeCode == protocol.NodeClassLANE {
			return gr.ResolveStoreInLane(syntheticNode, stated.TypeID(), asker)
		}
		node, err := r.resolveStore(children, payloadCode, stated.TypeID(), gr, asker.OrderID)
		if err != nil {
			return nil, err
		}
		return &ResolveResult{Node: node}, nil
	default:
		// Unreachable while ResolveMode has two values; it answers the first
		// enabled child.
		for _, c := range children {
			if c.Enabled {
				return &ResolveResult{Node: c}, nil
			}
		}
		return nil, fmt.Errorf("no enabled children for synthetic node %s", syntheticNode.Name)
	}
}

// resolveRetrieve returns the first enabled child, in the order given,
// holding any bin that satisfies payloadCode. It ranks nothing: no comparison
// across children, and within a child the first bin ListBinsByNode returns
// (bin id descending). Cross-child age ranking is GroupResolver's (binTimestamp).
//
// It should be unreachable from production: the finder's tier 1 asks only
// NGRP or LANE sources and the complex walk only NGRP groups (resolvesGroup),
// and Resolve hands both to GroupResolver first, so its order is not a live
// FIFO defect. resolveStore is reachable, for a flat synthetic node.
func (r *DefaultResolver) resolveRetrieve(children []*nodes.Node, payloadCode string, asker domain.DigAsker) (*nodes.Node, error) {
	rule, err := r.DB.LoadBinTypeRule(payloadCode)
	if err != nil {
		return nil, err
	}
	for _, child := range children {
		if !child.Enabled {
			continue
		}
		bins, err := r.DB.ListBinsByNode(child.ID)
		if err != nil {
			r.dbg("resolveRetrieve: ListBinsByNode node=%s: %v", child.Name, err)
			continue
		}
		for _, b := range bins {
			if !isBinAvailableForRetrieve(b, payloadCode, rule, asker) {
				continue
			}
			return child, nil
		}
	}
	return nil, fmt.Errorf("no child node has an available unclaimed bin")
}

// resolveStore finds the best child node for storage (consolidation-first, then emptiest).
func (r *DefaultResolver) resolveStore(children []*nodes.Node, payloadCode string,
	binTypeID *int64, gr *GroupResolver, owner int64) (*nodes.Node, error) {
	var candidates []storageCandidate
	for _, child := range children {
		if !child.Enabled || child.IsSynthetic {
			continue
		}
		// BEFORE THE COUNTS, because it is the cheaper refusal: a nil type short-
		// circuits without touching the database, and a declared mismatch skips
		// two queries this child was going to fail anyway.
		if !gr.binTypeAllowed(child.ID, binTypeID) {
			continue
		}
		count, err := r.DB.CountBinsByNode(child.ID)
		if err != nil {
			r.dbg("resolveStore: CountBinsByNode node=%s: %v", child.Name, err)
			continue
		}
		// The asker's own delivery is not a competitor for the slot it names:
		// a re-choice (asIntent) asks with it already written.
		inflight, _ := r.DB.CountActiveOrdersByDeliveryNodeExcluding(child.Name, owner)
		if count+inflight >= 1 {
			continue
		}
		// Another order's slot reservation, which is also what a hard slot claim
		// carries: the claim door refuses it, so it is not a candidate.
		if spoken, sErr := r.DB.SlotSpokenForByStranger(child.ID, owner); sErr != nil || spoken {
			continue
		}

		hasMatch := false
		if payloadCode != "" {
			bins, _ := r.DB.ListBinsByNode(child.ID)
			for _, b := range bins {
				if b.PayloadCode == payloadCode {
					hasMatch = true
					break
				}
			}
		}
		candidates = append(candidates, storageCandidate{node: child, count: count, hasMatch: hasMatch})
	}

	if len(candidates) == 0 {
		return nil, fmt.Errorf("no child node available for storage")
	}

	return bestStorageCandidate(candidates), nil
}

// ResolveRetrieveLifting is Resolve's NGRP retrieve arm with a loader's group's
// pool narrowed to liftFrom (GroupResolver.LiftFrom): the same reads, in the
// same order, and the same answer wherever liftFrom narrows nothing.
func (r *DefaultResolver) ResolveRetrieveLifting(group *nodes.Node, payloadCode string, asker domain.DigAsker,
	accept BinFilter, liftFrom []int64) (*ResolveResult, error) {
	children, err := r.DB.ListChildNodes(group.ID)
	if err != nil {
		return nil, fmt.Errorf("list children of %s: %w", group.Name, err)
	}
	if len(children) == 0 {
		return nil, fmt.Errorf("synthetic node %s has no children", group.Name)
	}
	gr := &GroupResolver{DB: r.DB, DebugLog: r.DebugLog, LiftFrom: liftFrom}
	return gr.ResolveRetrieve(group, payloadCode, asker, accept)
}

// ResolveStoreTrading is Resolve's NGRP store arm with the group pick's first
// rung asked (GroupResolver.Trade): the same reads, in the same order, and the
// same answer wherever trade clears nothing.
func (r *DefaultResolver) ResolveStoreTrading(group *nodes.Node, payloadCode string, stated BinTypeStatement,
	asker domain.DigAsker, trade TradeFunc) (*ResolveResult, error) {
	children, err := r.DB.ListChildNodes(group.ID)
	if err != nil {
		return nil, fmt.Errorf("list children of %s: %w", group.Name, err)
	}
	if len(children) == 0 {
		return nil, fmt.Errorf("synthetic node %s has no children", group.Name)
	}
	gr := &GroupResolver{DB: r.DB, DebugLog: r.DebugLog, Trade: trade}
	return gr.ResolveStore(group, payloadCode, stated, asker)
}

// ResolveStoreExcludingLanes is Resolve's NGRP store arm with lanes set aside
// (GroupResolver.ExcludeLanes): the re-ask a plan makes when the group's first
// answer would wall a later pickup of its own (plan.Planner.OwnPickupLane).
func (r *DefaultResolver) ResolveStoreExcludingLanes(group *nodes.Node, payloadCode string, stated BinTypeStatement,
	asker domain.DigAsker, exclude map[int64]bool) (*ResolveResult, error) {
	gr := &GroupResolver{DB: r.DB, DebugLog: r.DebugLog, ExcludeLanes: exclude}
	return gr.ResolveStore(group, payloadCode, stated, asker)
}

// RankStoreExcludingLanes is GroupResolver.RankStore with lanes set aside: the
// group's store candidates, best first, for plan.Planner.ChooseDrop's ranked
// need (DropNeed.Ranked).
func (r *DefaultResolver) RankStoreExcludingLanes(group *nodes.Node, payloadCode string, stated BinTypeStatement,
	asker domain.DigAsker, exclude map[int64]bool) ([]*nodes.Node, error) {
	gr := &GroupResolver{DB: r.DB, DebugLog: r.DebugLog, ExcludeLanes: exclude}
	return gr.RankStore(group, payloadCode, stated, asker)
}
