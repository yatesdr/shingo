package binresolver

import (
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
}

// ResolveMode says which direction material moves relative to the synthetic
// node being resolved, which is the only thing this package needs to know in
// order to pick a child.
//
// It used to be a protocol.OrderType, and reading the parameter that way was
// misleading in both directions. No caller has ever passed an order's actual
// type — all four pass a literal — and no order row has ever carried "store";
// the value existed to mean "I am putting a bin INTO this group", which is a
// direction, not a kind of order. Meanwhile a reader seeing an OrderType here
// would reasonably expect order.OrderType to be a legal argument, and it is
// not: a complex order resolves each STEP, and one order's steps go both ways.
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
// asker names the order the resolution is FOR. Only the NGRP and LANE paths consult it,
// and only to answer the dig-lock question about candidate lanes, but it sits
// on the interface rather than on the group resolver because the caller with
// the order in hand is out here — every production call site has one. Pass
// domain.Anyone where none exists.
type NodeResolver interface {
	Resolve(syntheticNode *nodes.Node, mode ResolveMode, payloadCode string, stated BinTypeStatement,
		asker domain.DigAsker, accept BinFilter) (*ResolveResult, error)
}

// BinFilter says which candidate bins the CALLER can actually use. nil accepts
// everything, which is every caller but one and is byte-identical to the old
// behaviour.
//
// ── WHY THE FILTER BELONGS HERE AND NOT AFTER THE ANSWER ──────────────────
//
// A destination that can only accept some bins used to let the resolver pick
// its single favourite and then VETO it. That is not a filter, it is a
// deadlock: the scan re-picks the same favourite every time, the veto refuses
// it every time, and nothing ever looks at the next candidate.
//
// THE LIVE POPULATION IS FGN_001 / UNLOADER-A — `role: consume`, `payload:
// ASSY`, plants/master.yaml [demo]. It is the only unloader that loop has, and
// requiresFullCarrier (dispatch/source_finder.go) fires on it, so the deadlock
// below is reachable today and this filter is load-bearing.
//
// THE DEADLOCK ITSELF WAS MEASURED ON A FIXTURE THAT NO LONGER EXISTS — run of
// 2026-08-30, WALL. The drain was FGN_003 on PANEL-B. The FIFO-oldest PANEL-B
// carrier was bin 19, holding 3 of 30, at Lane_01's mouth: the scan named it
// 1,715 times, the veto refused it 1,715 times, and three FULL carriers stood at
// the mouths of Lane_04, Lane_07 and Lane_15 with nothing in front of them and
// were never once considered. That unloader has since been deleted for eating
// the line's own feedstock, so read those numbers as the SHAPE of the bug rather
// than as a description of the plant. What survives them is the rule.
//
// FGN_003 NAMES TWO DIFFERENT THINGS IN THIS REPO, and the one above is the
// deleted PANEL-B drain. cmd/seeddev/testdata/seed-fixture.yaml still declares an
// FGN_003 and that one is CORRECT: it drains ASSY-C, a finished good nobody
// consumes, which is the shape an unloader is supposed to have.
//
// A bin the caller cannot use is not a candidate, so it must lose the
// comparison rather than win it and be thrown away afterwards.
//
// FIFO IS UNTOUCHED, WHICH IS THE POINT. Demand passes no filter and gets the
// oldest bin exactly as before — rotation matters when a line is being fed.
// What changes is only that a caller with a real constraint gets the oldest bin
// IT CAN USE instead of a refusal.
type BinFilter func(*bins.Bin) bool

// accepts is nil-safe: no filter means every bin is a candidate.
func (f BinFilter) accepts(b *bins.Bin) bool { return f == nil || b == nil || f(b) }

// DefaultResolver resolves synthetic nodes using the database.
// For NGRP (node group) nodes, it delegates to the GroupResolver for two-level resolution.
//
// DB is declared as the narrow Store interface (satisfied by *store.DB)
// so algorithm unit tests can substitute a fake. See store.go for the
// method set.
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
		return nil, fmt.Errorf("synthetic node %s has no children", syntheticNode.Name)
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
		// THE LANE PATH GETS THE SAME GATE. resolveSyntheticDropoff keys on
		// IsSynthetic rather than NGRP — a LANE is seeded synthetic too — so a
		// store can land here, and this branch checked neither the declared bin
		// types nor anything else about what a slot accepts. A lane whose slots
		// declared a carrier type had those declarations honoured through the
		// group resolver and ignored through this one, which is the same
		// lane/flat asymmetry payloadAllowedAt was written to end.
		//
		// AND A LANE GETS THE LANE ARM'S SELECTOR (C2a A.3). The gate alone left
		// resolveStore ranking a lane's slots as flat children, blind to depth:
		// a store aimed at a lane by name is now filled the way a lane reached
		// through its group is, back to front and never behind a bin.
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
		// Unreachable by construction now that the parameter is a two-value
		// mode rather than the open OrderType set. Kept because deleting it
		// would be a behavior change on a path nothing exercises, and this
		// commit is a retype. An empty-carrier retrieve used to land here as
		// insurance; it now maps to ResolveModeRetrieve at the call site, which
		// is where the decision belongs.
		for _, c := range children {
			if c.Enabled {
				return &ResolveResult{Node: c}, nil
			}
		}
		return nil, fmt.Errorf("no enabled children for synthetic node %s", syntheticNode.Name)
	}
}

// resolveRetrieve returns the FIRST enabled child holding any bin that satisfies
// payloadCode, taking children in the order given.
//
// It does NOT rank by age, in either dimension: it makes no comparison across
// children, and within a child it accepts the first bin ListBinsByNode returns,
// which is ordered by bin id DESC. The previous comment here claimed it found
// "the child node with the oldest unclaimed bin", which was true in neither
// respect. Cross-child age ranking exists only in GroupResolver, via binTimestamp.
//
// UNREACHABLE FROM PRODUCTION, and the doc is kept rather than the code deleted
// so the next reader learns that here instead of re-deriving it. Resolve routes
// every NGRP node to GroupResolver, and a LANE retrieve to
// GroupResolver.ResolveRetrieveInLane, before this switch, and the retrieve-mode
// entry points gate themselves (source_finder's tier 1 on NGRP or LANE,
// complex_steps' group branch on NGRP), so no caller reaches this arm with a retrieve.
// Store mode is a different matter -- resolveStore IS reachable, because
// lifecycle_service gates on IsSynthetic alone; a LANE now leaves for
// GroupResolver.ResolveStoreInLane first, so what reaches it is a synthetic
// node that is neither.
//
// Consequence worth stating: because this never runs, its ordering is not a live
// FIFO defect. The one caller generalised past the NGRP gate so far (a LANE
// source) answered the ranking question by taking the group scan's.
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
// answer would wall a later pickup of its own (plan OwnPickupLane, C2b Q1).
func (r *DefaultResolver) ResolveStoreExcludingLanes(group *nodes.Node, payloadCode string, stated BinTypeStatement,
	asker domain.DigAsker, exclude map[int64]bool) (*ResolveResult, error) {
	gr := &GroupResolver{DB: r.DB, DebugLog: r.DebugLog, ExcludeLanes: exclude}
	return gr.ResolveStore(group, payloadCode, stated, asker)
}

// RankStoreExcludingLanes is GroupResolver.RankStore with lanes set aside: the
// group's store candidates, best first (C2c's release walks them).
func (r *DefaultResolver) RankStoreExcludingLanes(group *nodes.Node, payloadCode string, stated BinTypeStatement,
	asker domain.DigAsker, exclude map[int64]bool) ([]*nodes.Node, error) {
	gr := &GroupResolver{DB: r.DB, DebugLog: r.DebugLog, ExcludeLanes: exclude}
	return gr.RankStore(group, payloadCode, stated, asker)
}
