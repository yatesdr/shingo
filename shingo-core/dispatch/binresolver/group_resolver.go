package binresolver

import (
	"errors"
	"fmt"
	"log"
	"shingocore/domain"
	"sort"
	"strings"
	"time"

	"shingo/protocol"
	"shingocore/dispatch/binsource"
	"shingocore/kanban"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

// ErrBuried indicates the target bin exists but is blocked by shallower bins.
var ErrBuried = errors.New("bin is buried")

// StructuralError indicates a permanent resolution failure — the group
// structure cannot satisfy the request regardless of inventory changes.
type StructuralError struct {
	Group   string
	Payload string
	Reason  string
}

func (e *StructuralError) Error() string {
	return fmt.Sprintf("structural: %s (group=%s, payload=%s)",
		e.Reason, e.Group, e.Payload)
}

// BuriedError provides detail about a buried bin for reshuffle planning.
type BuriedError struct {
	Bin    *bins.Bin
	Slot   *nodes.Node
	LaneID int64
}

func (e *BuriedError) Error() string {
	return fmt.Sprintf("bin %d is buried at slot %s in lane %d", e.Bin.ID, e.Slot.Name, e.LaneID)
}

func (e *BuriedError) Unwrap() error { return ErrBuried }

// Node-property keys an NGRP's algorithm is stored under (with
// PropResolveAround in helpers.go). The nodes page writes these exact keys;
// www's node_algorithm_vocabulary_drift_test pins the page to these constants.
const (
	PropRetrieveAlgorithm = "retrieve_algorithm"
	PropStoreAlgorithm    = "store_algorithm"
)

// Retrieval algorithm codes.
const (
	RetrieveFIFO = "FIFO" // strict FIFO: globally oldest bin, proactive reshuffle when buried is older
	RetrieveCOST = "COST" // cost-optimized: oldest accessible bin, reshuffle only when none accessible
	RetrieveFAVL = "FAVL" // first available unclaimed bin, no reshuffle
)

// Storage algorithm codes.
const (
	StoreLKND = "LKND" // Like Kind: consolidate matching payload codes, then emptiest
	StoreDPTH = "DPTH" // Depth First: pack back-to-front regardless of payload
)

// GroupResolver handles NGRP → LANE → Slot and NGRP → direct child resolution.
//
// DB is the narrow Store interface (satisfied by *store.DB); see
// store.go. This lets per-algorithm tests drive the resolver with a
// fake and avoid database fixtures.
type GroupResolver struct {
	DB       Store
	DebugLog func(string, ...any)
	// ExcludeLanes are lanes a store resolve must not offer: a drop that would
	// stand in front of a later pickup of its own plan in that lane (plan
	// OwnPickupLane, C2b Q1). Nil excludes nothing. Store paths only.
	ExcludeLanes map[int64]bool
	// Loop says the door's read found this cart of the kanban's own loop (nodes.KanbanDoor.Loop).
	// The level governs the keeper's asks and strangers' stores: a cart of the loop lands
	// whenever a slot admits it. Decided there, never again here.
	Loop bool
	// Trade is the group pick's first rung, the swap on the cart's own pinned
	// home: asked of a member pinned to the cart's part that holds bins, it
	// answers the bins a lift committed before this set-down takes off it, and
	// false when no such lift clears it (plan.Planner.ClearAtStep). Only the
	// dispatch pass's re-made choice sets it (plan's ReComplexSteps, which has
	// the order and its swap sibling); nil asks nothing, which is every other
	// pick's answer, and every group no member of which is pinned asks nothing
	// either.
	Trade TradeFunc
	// LiftFrom narrows a retrieve from a loader's group to bins standing on
	// these member nodes, the spots a swap's returning cart can land on once
	// this leg lifts from one (plan.Need.LiftFrom; LiftWhereTheReturnLands).
	// nil narrows nothing. Read only by the group's pool arm (scanLoaderGroup).
	LiftFrom []int64
}

// TradeFunc is GroupResolver.Trade's question.
type TradeFunc func(child *nodes.Node) (vacating []int64, ok bool)

// rungTrade is the rung of the swap on the cart's own pinned home: ahead of
// every free candidate.
const rungTrade = -2

// tradeOn reports whether an occupied flat child is the swap on the cart's
// own pinned home (GroupResolver.Trade): pinned to the cart's part (an empty's,
// the part it belongs to), nothing else bound for it, and every bin on it one
// a committed lift takes first. One read beyond the question, the bins on it,
// and only for such a member.
func (r *GroupResolver) tradeOn(child *nodes.Node, cart cartPart, count, inflight int) bool {
	own := cart.part
	if own == "" {
		own = cart.emptyOf
	}
	if r.Trade == nil || child.Pin == "" || child.Pin != own || count < 1 || inflight > 0 {
		return false
	}
	vacating, ok := r.Trade(child)
	if !ok {
		return false
	}
	on, err := r.DB.ListBinsByNode(child.ID)
	if err != nil {
		return false
	}
	gone := make(map[int64]bool, len(vacating))
	for _, id := range vacating {
		gone[id] = true
	}
	for _, b := range on {
		if !gone[b.ID] {
			return false
		}
	}
	return true
}

// withoutExcludedLanes is children less ExcludeLanes.
func (r *GroupResolver) withoutExcludedLanes(children []*nodes.Node) []*nodes.Node {
	if len(r.ExcludeLanes) == 0 {
		return children
	}
	out := make([]*nodes.Node, 0, len(children))
	for _, c := range children {
		if !r.ExcludeLanes[c.ID] {
			out = append(out, c)
		}
	}
	return out
}

func (r *GroupResolver) dbg(format string, args ...any) {
	if fn := r.DebugLog; fn != nil {
		fn(format, args...)
	}
}

// getGroupAlgorithm reads an algorithm property from the node group,
// returning defaultVal if unset. When ASRS is explicitly disabled on the
// group (asrs_enabled="off"), the configured algorithm is ignored and the
// default applies — that is what the operator's "Enable ASRS" toggle means
// at runtime. Unset asrs_enabled (every existing group) leaves behavior
// unchanged.
func (r *GroupResolver) getGroupAlgorithm(groupID int64, key, defaultVal string) string {
	if r.DB.GetNodeProperty(groupID, "asrs_enabled") == "off" {
		return defaultVal
	}
	v := r.DB.GetNodeProperty(groupID, key)
	if v == "" {
		return defaultVal
	}
	return v
}

// ResolveRetrieve finds the best accessible bin across all lanes and direct children.
//
// asker is the order this resolution is for. It is what keeps a dig from
// hiding a lane from the order the dig was RUN for — pass domain.Anyone
// only when there is genuinely no order behind the call, which reproduces the
// owner-blind behaviour this parameter was added to end.
func (r *GroupResolver) ResolveRetrieve(group *nodes.Node, payloadCode string, asker domain.DigAsker,
	accept BinFilter) (*ResolveResult, error) {
	algo := r.getGroupAlgorithm(group.ID, PropRetrieveAlgorithm, RetrieveFIFO)
	strategy := retrieveStrategies[algo]
	return r.scanForBestBin(group, payloadCode, strategy, asker, accept)
}

// retrieveStrategy controls how a retrieve algorithm scores accessible bins,
// whether it checks for buried bins, and how it decides between accessible vs buried.
type retrieveStrategy struct {
	label      string
	firstMatch bool
	// skipBuriedIfAccessible skips the buried-bin DB scan when an accessible
	// bin was found. COST sets this because it only reshuffles when no
	// accessible bin exists; FIFO clears it because it reshuffles even when
	// an accessible bin is found if the buried bin is older.
	skipBuriedIfAccessible bool
	checkBuried            func(r *GroupResolver, children []*nodes.Node, payloadCode string, accept BinFilter) (buried *bins.Bin, slot *nodes.Node, laneID int64)
	shouldTriggerBuried    func(buried *bins.Bin, buriedTime time.Time, accessible *bins.Bin, accessibleTime time.Time) bool
}

var retrieveStrategies = map[string]retrieveStrategy{
	RetrieveFIFO: {
		label:       "FIFO",
		firstMatch:  false,
		checkBuried: checkOldestBuried,
		shouldTriggerBuried: func(buried *bins.Bin, buriedTime time.Time, accessible *bins.Bin, accessibleTime time.Time) bool {
			return accessible == nil || buriedTime.Before(accessibleTime)
		},
	},
	RetrieveCOST: {
		label:                  "COST",
		firstMatch:             false,
		skipBuriedIfAccessible: true,
		checkBuried:            checkShallowestBuried,
		shouldTriggerBuried: func(buried *bins.Bin, buriedTime time.Time, accessible *bins.Bin, accessibleTime time.Time) bool {
			return accessible == nil
		},
	},
	RetrieveFAVL: {
		label:      "FAVL",
		firstMatch: true,
	},
}

// checkOldestBuried scans all lanes for the globally oldest buried bin.
// THE FILTER RIDES HERE TOO, AND THE CODE SAID SO BEFORE IT WAS WRITTEN.
// requiresFullCarrier's own note warned that teaching the resolver to prefer
// fulls would need the fullness rule inside it AND INSIDE THE BURIED-BIN
// LOOKUPS BEHIND IT, or a dig would be spent exposing a carrier that check then
// declines. (That note has since been rewritten to record the surgery as done —
// dispatch/source_finder.go, at the requiresFullCarrier guard — so it no longer
// reads as a warning against doing it.) Filtering only the accessible scan is
// precisely the half-fix it described: the
// accessible partials vanish, bestBin goes nil, the buried arm fires on an
// UNFILTERED lookup, and a whole excavation is spent exposing a carrier the
// caller refuses on arrival. A dig is the largest action this system takes; it
// must not be spent on a bin nobody can use.
func checkOldestBuried(r *GroupResolver, children []*nodes.Node, payloadCode string, accept BinFilter) (*bins.Bin, *nodes.Node, int64) {
	var best *bins.Bin
	var bestSlot *nodes.Node
	var bestLaneID int64
	var bestTime time.Time

	for _, child := range children {
		if !child.Enabled || child.NodeTypeCode != protocol.NodeClassLANE {
			continue
		}
		buried, slot, err := r.DB.FindOldestBuriedBin(child.ID, payloadCode)
		if err != nil || buried == nil || !accept.accepts(buried) {
			continue
		}
		bTime := binTimestamp(buried)
		if best == nil || bTime.Before(bestTime) {
			best = buried
			bestSlot = slot
			bestLaneID = child.ID
			bestTime = bTime
		}
	}
	return best, bestSlot, bestLaneID
}

// checkShallowestBuried scans lanes for the shallowest buried bin (cheapest to unblock).
func checkShallowestBuried(r *GroupResolver, children []*nodes.Node, payloadCode string, accept BinFilter) (*bins.Bin, *nodes.Node, int64) {
	for _, child := range children {
		if !child.Enabled || child.NodeTypeCode != protocol.NodeClassLANE {
			continue
		}
		buried, slot, err := r.DB.FindBuriedBin(child.ID, payloadCode)
		if err == nil && buried != nil && accept.accepts(buried) {
			return buried, slot, child.ID
		}
	}
	return nil, nil, 0
}

// scanForBestBin is the shared scanner for all retrieve algorithms. It iterates
// child nodes, finds accessible bins, optionally probes for buried bins, and
// delegates the algorithm-specific decisions to the strategy.
//
// ── DIRECT CHILDREN ONLY, AND THE PLANT HAS A SECOND ANSWER ──────────────────
//
// This walks one level: a LANE child is searched via FindSourceBinInLane, a
// non-synthetic child is a slot and is read directly, and a SYNTHETIC child that
// is not a LANE — a NESTED GROUP — falls through both arms below and is silently
// skipped. Bins inside a group inside this group are invisible here.
//
// The group-scoped EMPTY finders answer the same question differently: they
// recurse the whole subtree (bins.FindEmptyOfTypeInGroup /
// FindEmptyCompatibleInGroup, over nodetree.DescendantsOf), so a nested group's
// slots ARE in scope for them.
//
// So "what is in this group" has two live answers, and which one you get depends
// on whether you are retrieving a LOADED carrier (here, nesting invisible) or
// sourcing an EMPTY one (there, nesting visible). Neither is wrong on its own;
// they have simply never been reconciled.
//
// NESTING SEMANTICS FOR SOURCING IS AN OPEN OWNER RULING. It is not decided, and
// this comment is not deciding it. Kanbans sidestep the question
// entirely — they are refused at save time unless they are flat — but every
// other group in the plant still lives with the disagreement, so the first
// person who needs nested sourcing to behave one specific way has to get that
// ruling rather than fix whichever site they happened to open.
func (r *GroupResolver) scanForBestBin(group *nodes.Node, payloadCode string, s retrieveStrategy,
	asker domain.DigAsker, accept BinFilter) (*ResolveResult, error) {
	children, err := r.DB.ListChildNodesUnlocked(group.ID, asker)
	if err != nil {
		return nil, fmt.Errorf("list children of %s: %w", group.Name, err)
	}
	res, err := r.scanChildren(children, payloadCode, s, asker, accept)
	if err != nil || res != nil {
		return res, err
	}
	return nil, r.classifyEmptyGroup(group, payloadCode)
}

// scanChildren is scanForBestBin's body over a child list the CALLER chose:
// the group's dig-filtered children, or a single lane (ResolveRetrieveInLane).
// It returns (nil, nil) when nothing is found, and the caller says why.
//
// THE PART'S CARRIER RULE IS READ AT THE FIRST FLAT CHILD HOLDING BINS, once
// per scan: a lane's mouth asks it in SQL, and a lane-only group reads nothing
// more. A failed read skips the flat children, as a failed ListBinsByNode skips
// its child: a slot child is never judged without the rule.
func (r *GroupResolver) scanChildren(children []*nodes.Node, payloadCode string, s retrieveStrategy,
	asker domain.DigAsker, accept BinFilter) (*ResolveResult, error) {
	if payloadCode != "" && pinnedIn(children) {
		return r.scanLoaderGroup(children, payloadCode, s, asker, accept)
	}
	var bestBin *bins.Bin
	var bestNode *nodes.Node
	var bestTime time.Time
	var rule domain.BinTypeRule
	var ruleErr error
	ruleRead := false

	for _, child := range children {
		if !child.Enabled {
			continue
		}

		if child.NodeTypeCode == protocol.NodeClassLANE {
			b, err := r.DB.FindSourceBinInLane(child.ID, payloadCode, asker.OrderID)
			if err != nil {
				r.dbg("%s: FindSourceBinInLane lane=%s: %v", s.label, child.Name, err)
				continue
			}
			// A bin the caller cannot use is not a candidate. Skipping the LANE
			// rather than looking deeper in it is deliberate: anything behind
			// this bin is buried, and exposing it is an excavation, which is a
			// different decision made somewhere else. See BinFilter.
			if !accept.accepts(b) {
				r.dbg("%s: lane=%s holds bin %d, which this caller cannot use — looking elsewhere",
					s.label, child.Name, b.ID)
				continue
			}

			if s.firstMatch {
				slot, _ := r.DB.GetNode(*b.NodeID)
				return &ResolveResult{Node: slot, Bin: b}, nil
			}

			bTime := binTimestamp(b)
			if bestBin == nil || bTime.Before(bestTime) {
				bestBin = b
				bestTime = bTime
				slot, err := r.DB.GetNode(*b.NodeID)
				if err != nil {
					r.dbg("%s: GetNode for bin %d slot: %v", s.label, b.ID, err)
				}
				bestNode = slot
			}
		} else if !child.IsSynthetic {
			nodeBins, err := r.DB.ListBinsByNode(child.ID)
			if err != nil {
				r.dbg("%s: ListBinsByNode node=%s: %v", s.label, child.Name, err)
				continue
			}
			if len(nodeBins) > 0 && !ruleRead {
				rule, ruleErr = r.DB.LoadBinTypeRule(payloadCode)
				ruleRead = true
			}
			if ruleErr != nil {
				r.dbg("%s: LoadBinTypeRule payload=%s: %v — skipping node=%s", s.label, payloadCode, ruleErr, child.Name)
				continue
			}
			for _, b := range nodeBins {
				if !isBinAvailableForRetrieve(b, payloadCode, rule, asker) || !accept.accepts(b) {
					continue
				}
				if s.firstMatch {
					return &ResolveResult{Node: child, Bin: b}, nil
				}
				bTime := binTimestamp(b)
				if bestBin == nil || bTime.Before(bestTime) {
					bestBin = b
					bestTime = bTime
					bestNode = child
				}
			}
		}
	}

	if s.checkBuried != nil && !(s.skipBuriedIfAccessible && bestBin != nil) {
		buried, buriedSlot, buriedLaneID := s.checkBuried(r, children, payloadCode, accept)
		if buried != nil && s.shouldTriggerBuried(buried, binTimestamp(buried), bestBin, bestTime) {
			r.dbg("%s: buried bin %d (%s) triggers reshuffle in lane %d",
				s.label, buried.ID, binTimestamp(buried).Format(time.RFC3339), buriedLaneID)
			return nil, &BuriedError{Bin: buried, Slot: buriedSlot, LaneID: buriedLaneID}
		}
	}

	if bestBin != nil {
		return &ResolveResult{Node: bestNode, Bin: bestBin}, nil
	}
	return nil, nil
}

// scanLoaderGroup is scanChildren for a loader's group: a group with a member
// pinned to a part. ITS FLAT CHILDREN RANK AS THE LOADER'S POOL, so a source
// naming the loader's group takes the bin a source naming one of its homes
// takes (plan's sourceFromDedicatedLoader; brief M's eighth answers, F-43):
//   - the pool's members, a buffer or a home pinned to a part, never an
//     unpinned home (inert, as the pool's InSourcePool leaves it out);
//   - their bins in one statement (ListBinsByNodes) less any on quality hold
//     or on a switched-off position, and less what accept refuses;
//   - ranked by the pool's ranker (binsource.Source, Drain, the part's carrier
//     rule): a bin of the part, FIFO, a full only when its manifest is
//     confirmed, a partial or a staged bin taken as the pool takes them, where
//     the group retrieve's own predicate (isBinAvailableForRetrieve) refused
//     both; another order's reservation refused, the asker's own taken;
//   - narrowed to LiftFrom when set (LiftWhereTheReturnLands).
//
// A lane child is scanned as any group's (scanChildren over the lanes alone),
// and the older of the two answers wins. No group at either plant has a pinned
// member, so every plant group scans as it did. Reads: the bins (one), the rule
// (one, when any bin stands), against one per flat child before. Pinned by
// TestFinder_ANamedLoaderGroupRanksAsItsPool.
func (r *GroupResolver) scanLoaderGroup(children []*nodes.Node, payloadCode string, s retrieveStrategy,
	asker domain.DigAsker, accept BinFilter) (*ResolveResult, error) {
	var lanes []*nodes.Node
	var ids []int64
	member := map[int64]*nodes.Node{}
	for _, c := range children {
		switch {
		case !c.Enabled:
		case c.NodeTypeCode == protocol.NodeClassLANE:
			lanes = append(lanes, c)
		case c.IsSynthetic, c.LoaderHome && c.Pin == "":
		default:
			ids = append(ids, c.ID)
			member[c.ID] = c
		}
	}
	var laneRes *ResolveResult
	if len(lanes) > 0 {
		res, err := r.scanChildren(lanes, payloadCode, s, asker, accept)
		if err != nil {
			return nil, err
		}
		laneRes = res
	}
	var flatRes *ResolveResult
	if len(ids) > 0 {
		onPool, err := r.DB.ListBinsByNodes(ids)
		if err != nil {
			return nil, fmt.Errorf("list bins across the loader's group: %w", err)
		}
		var cands []binsource.Cand
		byID := map[int64]*bins.Bin{}
		for _, b := range onPool {
			if b.QualityHold || b.AtDisabledNode || b.NodeID == nil || !accept.accepts(b) {
				continue
			}
			cands = append(cands, CandFromBin(b))
			byID[b.ID] = b
		}
		if len(cands) > 0 {
			rule, err := r.DB.LoadBinTypeRule(payloadCode)
			if err != nil {
				return nil, fmt.Errorf("load the carrier rule of %s: %w", payloadCode, err)
			}
			want := binsource.Want{Payload: payloadCode, Intent: binsource.Drain, BinTypes: rule, Asker: asker.OrderID}
			if best, ok := binsource.Source(cands, want); ok {
				if len(r.LiftFrom) > 0 {
					best = LiftWhereTheReturnLands(cands, byID, r.LiftFrom, want, best)
				}
				b := byID[best.BinID]
				flatRes = &ResolveResult{Node: member[*b.NodeID], Bin: b}
			}
		}
	}
	switch {
	case flatRes == nil:
		return laneRes, nil
	case laneRes == nil || laneRes.Bin == nil:
		return flatRes, nil
	case binTimestamp(laneRes.Bin).Before(binTimestamp(flatRes.Bin)):
		return laneRes, nil
	}
	return flatRes, nil
}

// ResolveRetrieveInLane resolves a retrieve INSIDE ONE LANE, for a need that
// named the lane as its source.
//
// It is the group scan over a one-element child list, so a lane behaves
// exactly as it does inside its own group: the mouth bin via
// FindSourceBinInLane, the caller's filter, the parent group's retrieve
// algorithm, and the buried check that digs for a usable bin behind an unusable
// mouth. Without that last part a drain window sourcing from a lane would wait
// forever on a partial at the mouth with a full behind it — the 1,715-refusal
// shape BinFilter exists for.
//
// THE DIG LOCK IS THE GROUP'S: a lane another order is digging is dropped from
// the parent's ListChildNodesUnlocked, and a lane missing from it is not
// searched. A lane with no parent has no such list and is searched as is.
//
// Reads, FIFO strategy: two node-property reads for the algorithm, the parent's
// unlocked children, the mouth bin, its slot, the oldest buried bin — six, one
// fewer than the same lane as the only child of an NGRP (which also lists the
// group's children in DefaultResolver.Resolve).
//
// Nothing found is a plain error, never a StructuralError: the lane may simply
// be empty now, and the caller queues scoped
// (TestResolveRetrieveInLane_EmptyLaneWaits).
func (r *GroupResolver) ResolveRetrieveInLane(lane *nodes.Node, payloadCode string, asker domain.DigAsker,
	accept BinFilter) (*ResolveResult, error) {
	algoAt := lane.ID
	if lane.ParentID != nil {
		algoAt = *lane.ParentID
		siblings, err := r.DB.ListChildNodesUnlocked(algoAt, asker)
		if err != nil {
			return nil, fmt.Errorf("list children of lane %s's group: %w", lane.Name, err)
		}
		unlocked := false
		for _, c := range siblings {
			if c.ID == lane.ID {
				unlocked = true
				break
			}
		}
		if !unlocked {
			return nil, fmt.Errorf("no bin of requested payload in lane %s: the lane is held by a dig", lane.Name)
		}
	}
	strategy := retrieveStrategies[r.getGroupAlgorithm(algoAt, PropRetrieveAlgorithm, RetrieveFIFO)]
	res, err := r.scanChildren([]*nodes.Node{lane}, payloadCode, strategy, asker, accept)
	if err != nil || res != nil {
		return res, err
	}
	return nil, fmt.Errorf("no bin of requested payload in lane %s", lane.Name)
}

// binTimestamp returns the effective timestamp for a bin (LoadedAt if set, else CreatedAt).
func binTimestamp(b *bins.Bin) time.Time {
	if b.LoadedAt != nil {
		return *b.LoadedAt
	}
	return b.CreatedAt
}

// classifyEmptyGroup determines whether a group resolution failure is
// structural (permanent) or transient (inventory may arrive).
//
// Intentionally looser than the resolution loop. The loop skips lanes for
// multiple reasons (locked, full, buried, payload mismatch). This helper
// only checks structural capability — not whether bins are available now.
// A false "transient" is safer than a false "structural".
//
// On any DB error during classification, returns transient.
func (r *GroupResolver) classifyEmptyGroup(
	group *nodes.Node, payloadCode string,
) error {
	// Reads the UNFILTERED children on purpose. The scan above walks
	// ListChildNodesUnlocked, which drops dig-held lanes in the query — but a
	// dig-held lane is still a CONFIGURED lane, and this helper answers a
	// configuration question. Classifying off the filtered set would make a
	// group whose only lane is mid-dig report "no enabled child nodes", i.e.
	// StructuralError, i.e. TERMINAL: a dig would kill every order aimed at that
	// group instead of making them wait. The golden suite caught exactly that.
	//
	// The extra read costs nothing where it sits. This runs only after
	// resolution has already failed to find anything, and the payload-capability
	// loop below already issues a query per child.
	children, err := r.DB.ListChildNodes(group.ID)
	if err != nil {
		r.dbg("classifyEmptyGroup: ListChildNodes(%d) error: %v, defaulting to transient", group.ID, err)
		return fmt.Errorf("no bin of requested payload in node group %s", group.Name)
	}

	hasEnabled := false
	for _, child := range children {
		if child.Enabled {
			hasEnabled = true
			break
		}
	}
	if !hasEnabled {
		return &StructuralError{
			Group: group.Name, Payload: payloadCode,
			Reason: "group has no enabled child nodes",
		}
	}

	if payloadCode != "" {
		hasCapable := false
		for _, child := range children {
			if !child.Enabled {
				continue
			}
			payloads, err := r.DB.GetEffectivePayloads(child.ID)
			if err != nil {
				r.dbg("classifyEmptyGroup: GetEffectivePayloads(%d) error: %v, "+
					"defaulting to transient", child.ID, err)
				return fmt.Errorf("no bin of requested payload in node group %s",
					group.Name)
			}
			if len(payloads) == 0 {
				hasCapable = true
				break
			}
			for _, p := range payloads {
				if p.Code == payloadCode {
					hasCapable = true
					break
				}
			}
			if hasCapable {
				break
			}
		}
		if !hasCapable {
			return &StructuralError{
				Group: group.Name, Payload: payloadCode,
				Reason: "no child node accepts this payload type",
			}
		}
	}

	return fmt.Errorf("no bin of requested payload in node group %s", group.Name)
}

// ResolveStore finds the best slot for storing a bin in a node group.
func (r *GroupResolver) ResolveStore(group *nodes.Node, payloadCode string, stated BinTypeStatement, asker domain.DigAsker) (*ResolveResult, error) {
	// ── THE TYPE IS DERIVED, NOT DEMANDED ───────────────────────────────────
	//
	// The parameter stays an OVERRIDE and the derivation is the default, which
	// is the order that makes both callers right. A level keeper's ask names a
	// carrier type before any carrier exists and its order may not be readable
	// by id yet, so it must be able to say so; everything else has an order with
	// a bin or a hold behind it and should not have to.
	//
	// This is the line that puts the per-node Allowed Bin Types gate into
	// service. It was written, tested, and inert: five of the seven store call
	// sites passed nil, so binTypeAllowed below was simply never reached with
	// anything to check. Deriving here rather than at each call site is what
	// makes that un-forgettable — a new store path gets the gate by existing.
	stated = r.settleBinType(stated, asker, group)
	binTypeID := stated.TypeID()
	if err := r.groupAdmitsStore(group, payloadCode, stated); err != nil {
		return nil, err
	}

	algo := r.getGroupAlgorithm(group.ID, PropStoreAlgorithm, StoreLKND)
	switch algo {
	case StoreDPTH:
		return r.resolveStoreDPTH(group, payloadCode, storePart(stated, payloadCode), binTypeID, asker)
	default:
		return r.resolveStoreLKND(group, payloadCode, storePart(stated, payloadCode), binTypeID, asker)
	}
}

// RankStore is ResolveStore's candidates in the group's own order, best first:
// the same fences, the same per-lane read, the same comparator (LKND's
// candidateBetter, stable, so the first is exactly ResolveStore's answer; DPTH's
// child order, lanes before flat children). One slot per lane — its deepest
// usable one — and each usable flat child.
//
// C2c's release walks it (ruling 3: a refused mouth is the next candidate, not a
// wait, while the group has one), so a refusal costs no second read of the group
// (DESIGN-C2c §7.3: the group's slot state read once per release).
func (r *GroupResolver) RankStore(group *nodes.Node, payloadCode string, stated BinTypeStatement,
	asker domain.DigAsker) ([]*nodes.Node, error) {
	stated = r.settleBinType(stated, asker, group)
	binTypeID := stated.TypeID()
	if err := r.groupAdmitsStore(group, payloadCode, stated); err != nil {
		return nil, err
	}
	var candidates []storageCandidate
	var err error
	if r.getGroupAlgorithm(group.ID, PropStoreAlgorithm, StoreLKND) == StoreDPTH {
		candidates, err = r.storeCandidatesDPTH(group, payloadCode, storePart(stated, payloadCode), binTypeID, asker)
	} else {
		candidates, err = r.storeCandidatesLKND(group, payloadCode, storePart(stated, payloadCode), binTypeID, asker)
		if err == nil {
			sort.SliceStable(candidates, func(i, j int) bool { return candidateBetter(candidates[i], candidates[j]) })
		}
	}
	if err != nil {
		return nil, err
	}
	out := make([]*nodes.Node, 0, len(candidates))
	for _, c := range candidates {
		out = append(out, c.node)
	}
	return out, nil
}

// storeCandidatesDPTH is depth-first's whole candidate list, in its order: every
// lane with a usable slot in child order, then every usable flat child —
// resolveStoreDPTH's two passes without the early return, asked the same fences.
func (r *GroupResolver) storeCandidatesDPTH(group *nodes.Node, payloadCode string, part cartPart, binTypeID *int64,
	asker domain.DigAsker) ([]storageCandidate, error) {
	children, err := r.DB.ListChildNodesUnlocked(group.ID, asker)
	if err != nil {
		return nil, fmt.Errorf("list children of %s: %w", group.Name, err)
	}
	return r.dpthCandidates(group, r.withoutExcludedLanes(children), payloadCode, part, binTypeID, asker)
}

// dpthCandidates is storeCandidatesDPTH over a child list already read.
func (r *GroupResolver) dpthCandidates(group *nodes.Node, children []*nodes.Node, payloadCode string, part cartPart,
	binTypeID *int64, asker domain.DigAsker) ([]storageCandidate, error) {
	var out []storageCandidate
	for _, child := range children {
		if !child.Enabled || child.NodeTypeCode != protocol.NodeClassLANE ||
			!r.payloadAllowedAt(child.ID, payloadCode) || !r.binTypeAllowed(child.ID, binTypeID) {
			continue
		}
		if slot, sErr := r.DB.FindStoreSlotInLaneExcluding(child.ID, asker.OrderID); sErr == nil {
			out = append(out, storageCandidate{node: slot})
		}
	}
	for _, child := range children {
		if !child.Enabled || child.IsSynthetic || child.ClaimedBy != nil ||
			!r.payloadAllowedFor(child, payloadCode, part) || !r.binTypeAllowed(child.ID, binTypeID) {
			continue
		}
		count, cErr := r.DB.CountBinsByNode(child.ID)
		if cErr != nil {
			continue
		}
		inflight, _ := r.DB.CountActiveOrdersByDeliveryNodeExcluding(child.Name, asker.OrderID)
		traded := false
		if count+inflight >= 1 {
			if traded = r.tradeOn(child, part, count, inflight); !traded {
				continue
			}
		}
		if spoken, sErr := r.DB.SlotSpokenForByStranger(child.ID, asker.OrderID); sErr != nil || spoken {
			continue
		}
		rung, ok := r.memberRung(child, part, binTypeID)
		if !ok {
			continue
		}
		if traded {
			rung = rungTrade
		}
		out = append(out, storageCandidate{node: child, rung: rung})
	}
	if len(out) == 0 {
		return nil, r.noRoom(group, children, payloadCode, part, binTypeID)
	}
	// Depth-first's own order within a rung (lanes, then flat children), the
	// rungs first: a stable sort, so a group with every candidate on one rung
	// keeps its order.
	sort.SliceStable(out, func(i, j int) bool { return out[i].rung < out[j].rung })
	return out, nil
}

// memberRung is a free flat child's rung for a cart (storageCandidate.rung),
// and false when the child may not take it:
//   - a member pinned to the cart's part ranks ahead of every other candidate
//     (rungPart), so a cart goes home before it goes to a buffer, as the park
//     sends it (dispatch.placeForLoader: another home of the part, then a
//     buffer). An empty's part is the one it belongs to, its order's.
//   - an empty on ANOTHER part's home (the owner's ruling Q2, option B,
//     2026-11-29: "an empty is just an empty ... because LH spot just emptied
//     and the bins are the same"): only when its carrier is one that home's
//     part rides, the part's payload_bin_types (none: any carrier;
//     loaders.GetHomeCarriersByPositionNode's rule), and ranked after its own
//     home and every unpinned member (rungOther). A carrier nobody named
//     rides only a part that takes any carrier. One read of the part's rule,
//     asked only of a free home of another part an empty is offered.
//   - anything else is ordinary (0). A full of another part never reaches
//     here: payloadAllowedFor refused it.
//
// Pinned by TestLoaderGroup_ThePinnedHomeOfThePartBeforeAFreeBuffer and
// TestLoaderGroup_AnEmptyOnAnotherPartsHomeOnlyWhereItsCarrierRides.
func (r *GroupResolver) memberRung(child *nodes.Node, cart cartPart, binTypeID *int64) (int, bool) {
	if child.Pin == "" {
		return 0, true
	}
	own := cart.part
	if own == "" {
		own = cart.emptyOf
	}
	switch {
	case own != "" && child.Pin == own:
		return rungPart, true
	case cart.part != "":
		return 0, true
	}
	rule, err := r.DB.LoadBinTypeRule(child.Pin)
	if err != nil {
		r.dbg("store: carrier rule of %s unreadable (%v) — an empty is not offered %s", child.Pin, err, child.Name)
		return 0, false
	}
	if binTypeID == nil {
		return rungOther, !rule.Restricts()
	}
	return rungOther, rule.Permits(*binTypeID)
}

// ridesHome is memberRung's fence alone: whether a cart may be set down on the
// child at all (an empty on another part's home only where its carrier rides).
func (r *GroupResolver) ridesHome(child *nodes.Node, cart cartPart, binTypeID *int64) bool {
	_, ok := r.memberRung(child, cart, binTypeID)
	return ok
}

// The group pick's rungs off the ordinary 0 (storageCandidate.rung): a free
// member pinned to the cart's part ahead, an empty on another part's home its
// carrier rides behind.
const (
	rungPart  = -1
	rungOther = 1
)

// pinnedIn reports whether any child of a group's child list is pinned to a
// part: a loader's group, which DPTH ranks through its candidates so the
// rungs can order them, where every other group keeps its first-found walk.
func pinnedIn(children []*nodes.Node) bool {
	for _, c := range children {
		if c.Pin != "" {
			return true
		}
	}
	return false
}

// StoreFitsPaper asks a slot that is free but for a stranger's paper the fences
// ResolveStore asks of a free one, so a take cannot place where a free choice
// would be refused (C2c ruling 1: the hard rules before anything else): the
// group's declared level and its empties-only refusal, then the payload and the
// carrier the lane declares and the slot declares. The carrier is settled from
// the asker exactly as ResolveStore settles it. Reachability, the burial guard
// and takeability are the read's (nodes.PaperSlotsInGroup).
func (r *GroupResolver) StoreFitsPaper(group, lane, slot *nodes.Node, payloadCode string, stated BinTypeStatement,
	asker domain.DigAsker) bool {
	stated = r.settleBinType(stated, asker, group)
	binTypeID := stated.TypeID()
	if r.groupAdmitsStore(group, payloadCode, stated) != nil {
		return false
	}
	return r.payloadAllowedAt(lane.ID, payloadCode) && r.binTypeAllowed(lane.ID, binTypeID) &&
		r.payloadAllowedAt(slot.ID, payloadCode) && r.binTypeAllowed(slot.ID, binTypeID)
}

// groupAdmitsStore is ResolveStore's group-level refusals, asked before any
// child: the empties-only declaration and the declared level. Moved out of
// ResolveStore unchanged so StoreFitsPaper asks the same two.
func (r *GroupResolver) groupAdmitsStore(group *nodes.Node, payloadCode string, stated BinTypeStatement) error {
	return r.groupAdmitsStoreVacating(group, nil, payloadCode, stated)
}

// groupAdmitsStoreVacating is groupAdmitsStore with the group counted as it will
// stand once a committed lift has emptied vacated: its carriers leave the level
// count. A nil vacated counts the group as it stands.
func (r *GroupResolver) groupAdmitsStoreVacating(group, vacated *nodes.Node, payloadCode string, stated BinTypeStatement) error {
	// ── THE LEVEL IS A CAP ON STRANGERS, AND THIS IS WHERE IT BINDS ─────────
	//
	// A kanban holds a declared mix of empty carriers. Its own loop's carts land whatever
	// the mix says (r.Loop). A cart from anywhere else is refused past the level, or the
	// kanban becomes the place the plant parks whatever it has no room for.
	//
	// ResolutionCapacity, which means QUEUE-ON-FULL: the caller parks the push
	// and retries, inheriting the whole park / re-resolve / revert path a full
	// group already has. It is not an error and nothing is cancelled. A push that
	// finds every kanban destination at level is backpressure, which is
	// uncomfortable and correct.
	//
	// EVALUATED PER RESOLVE, NOT PER CHILD. The level is a property of the GROUP
	// — four carriers across it, wherever they stand — so a per-child evaluation
	// would be asking a question the configuration does not answer.
	levels, err := r.DB.ListKanbanLevels(group.ID)
	if err != nil {
		return fmt.Errorf("read declared level for %s: %w", group.Name, err)
	}

	// A level is of EMPTIES: this refusal is one of the five fragments a kanban of fulls would widen.
	// ── A DECLARED LEVEL SAYS WHAT THE GROUP HOLDS, AND IT IS EMPTIES ───────
	//
	// Every kanban level counts EMPTY carriers of a bin type
	// (CountEmptyBinsOfTypeInGroup) and the keeper tops the group up with empty
	// carriers. Declaring one is therefore a declaration that the group is an
	// kanban, and a store carrying a payload does not belong in it — it is
	// not merely a poor fit, it is a carrier the keeper's own count cannot see,
	// occupying a slot the keeper will then try to refill.
	//
	// FAIL-SAFE, AND SAID PLAINLY. The path that produced labelled stores into a
	// lineside kanban was an ordering race at the operator's CLEAR
	// (shingo-edge operator_bin_ops.go), and that race is closed. So this arm's
	// runtime population may well be empty, and a run that never fires it has
	// proved nothing about it either way — it is certified by a unit test, not by
	// a board read. It is here because the refusal is one line and the failure it
	// catches is a payload-bearing carrier parked in a kanban, where
	// nothing looks for it.
	//
	// CAPACITY-SHAPED ON PURPOSE: the order parks under its own cause, which names the
	// condition rather than reading as a slot shortage.
	//
	// THE KEEPER CANNOT BE REFUSED BY THIS. Its own stores pass an empty
	// payloadCode (kanban_keeper.go), which is what a kanban is for.
	if payloadCode != "" && len(levels) > 0 {
		return fmt.Errorf("payload %s cannot be stored in empties-only node group %s", payloadCode, group.Name)
	}

	if r.Loop {
		return nil
	}
	if full, err := r.atDeclaredLevel(group, vacated, stated, levels); err != nil {
		return err
	} else if full {
		return kanban.RefusedAtLevel(group.Name)
	}
	return nil
}

// ResolveStoreVacated asks whether one flat child of a group may take a store
// once the bins a committed lift takes off it have gone — the vacated-slot
// rule's NGRP arm (dispatch/vacated_slot.go), asked only after ResolveStore has
// answered "no available slot".
//
// THE RESOLVER'S OWN FENCES, NOT A COPY OF THEM. Enabled, dig-free, unclaimed by
// anyone else, payloadAllowedAt and binTypeAllowed are asked here, and the
// empties-only refusal and the kanban level through groupAdmitsStoreVacating, so
// the vacated arm cannot admit a store the ordinary one would refuse for any
// reason other than the bin standing there.
//
// THE VACATING BINS ARE ABSENT, AND ONLY THEY ARE. Every bin on the child must be
// in vacating, or the child is not free after the lift either. The level counts
// the group without this child's carriers: an empty of the declared type lifted
// off it lowers the count by one (level-neutral against the carrier the store
// puts down), and a full lifted off it lowers nothing.
//
// THE ASKER'S OWN TRAFFIC IS NOT TRAFFIC. The in-flight count excludes it,
// which the ordinary scan's CountActiveOrdersByDeliveryNode does not.
func (r *GroupResolver) ResolveStoreVacated(group, child *nodes.Node, vacating []int64, payloadCode string,
	stated BinTypeStatement, asker domain.DigAsker) (*ResolveResult, error) {
	stated = r.settleBinType(stated, asker, group)
	binTypeID := stated.TypeID()
	if err := r.groupAdmitsStoreVacating(group, child, payloadCode, stated); err != nil {
		return nil, err
	}
	children, err := r.DB.ListChildNodesUnlocked(group.ID, asker)
	if err != nil {
		return nil, fmt.Errorf("list children of %s: %w", group.Name, err)
	}
	var c *nodes.Node
	for _, n := range children {
		if n.ID == child.ID {
			c = n
			break
		}
	}
	switch {
	case c == nil:
		return nil, fmt.Errorf("%s is not an available child of %s", child.Name, group.Name)
	case !c.Enabled || c.IsSynthetic || c.NodeTypeCode == protocol.NodeClassLANE:
		return nil, fmt.Errorf("%s is not a flat enabled slot of %s", c.Name, group.Name)
	case c.ClaimedBy != nil && *c.ClaimedBy != asker.OrderID:
		return nil, fmt.Errorf("%s is claimed by order %d", c.Name, *c.ClaimedBy)
	case !r.payloadAllowedFor(c, payloadCode, storePart(stated, payloadCode)):
		return nil, fmt.Errorf("%s does not accept payload %s", c.Name, payloadCode)
	case !r.ridesHome(c, storePart(stated, payloadCode), binTypeID):
		return nil, fmt.Errorf("%s is another part's home, and the empty's carrier is not one that part rides", c.Name)
	case !r.binTypeAllowed(c.ID, binTypeID):
		return nil, fmt.Errorf("%s does not accept the arriving carrier type", c.Name)
	}
	onNode, err := r.DB.ListBinsByNode(c.ID)
	if err != nil {
		return nil, fmt.Errorf("list bins at %s: %w", c.Name, err)
	}
	gone := make(map[int64]bool, len(vacating))
	for _, id := range vacating {
		gone[id] = true
	}
	for _, b := range onNode {
		if !gone[b.ID] {
			return nil, fmt.Errorf("%s holds bin %d, which no committed lift takes", c.Name, b.ID)
		}
	}
	inflight, err := r.DB.CountActiveOrdersByDeliveryNodeExcluding(c.Name, asker.OrderID)
	if err != nil {
		return nil, fmt.Errorf("count orders inbound to %s: %w", c.Name, err)
	}
	if inflight > 0 {
		return nil, fmt.Errorf("%s has %d other order(s) inbound", c.Name, inflight)
	}
	// ANOTHER ORDER'S SLOT RESERVATION is the claim door's own refusal (a slot
	// reservation is exclusive per node), and nothing above reads it: a holder
	// reserve-holding with no bin and no delivery_node on this child passes every
	// other test here.
	spoken, err := r.DB.SlotSpokenForByStranger(c.ID, asker.OrderID)
	if err != nil {
		return nil, fmt.Errorf("read slot reservations at %s: %w", c.Name, err)
	}
	if spoken {
		return nil, fmt.Errorf("%s is reserved by another order", c.Name)
	}
	return &ResolveResult{Node: c}, nil
}

// ── THE STORE RESOLVERS ARE OWNER-AWARE, AND THE OWNER WAS ALREADY IN HAND ──
//
// Both arms below ask the slot selector through FindStoreSlotInLaneExcluding
// with asker.OrderID, not the blind FindStoreSlotInLane. The asker was already a
// parameter — it was threaded for the dig-lock question — so this costs nothing
// and closes a trap that is documented at the selector and was reachable here.
//
// The blind form's guards are owner-BLIND: an order that already holds a slot in
// a lane matches its own claim, its own reservation AND its own delivery_node, so
// its own slot is invisible to it and the resolver returns the next-best one,
// which is SHALLOWER. Any re-resolve through here therefore walked an order
// forward out of the slot it was holding and toward the mouth, which is the
// motion that builds a lane bubble.
//
// domain.Anyone carries OrderID 0, and order ids are positive, so every
// call site that has no order in hand keeps exactly the behaviour it had. This
// is the same convention nodes.FindStoreSlotInLaneExcluding documents for its own
// exclude parameter.

// ResolveStoreInLane resolves a store aimed at a LANE by name: the slot the
// lane arms below would choose for it, through the same selector.
//
// It used to go through DefaultResolver.resolveStore, the flat-children ranker,
// which asks each slot for bins, inbound and the slot book and nothing about
// depth: into an empty lane it chose the mouth and sealed the two slots behind
// it, and with a bin in the middle it could choose the slot behind that bin
// (C2a A.3, TestC2aPin_ANamedLaneStoreTakesTheReachableDeepestSlot).
// FindStoreSlotInLaneExcluding is the deepest empty slot reachable from the
// mouth, refusing one that would bury a claimed bin, owner-aware (see the note
// above). The bin-type gate is kept on the lane and on the slot chosen.
func (r *GroupResolver) ResolveStoreInLane(lane *nodes.Node, binTypeID *int64, asker domain.DigAsker) (*ResolveResult, error) {
	if !r.binTypeAllowed(lane.ID, binTypeID) {
		return nil, fmt.Errorf("lane %s does not take this carrier", lane.Name)
	}
	slot, err := r.DB.FindStoreSlotInLaneExcluding(lane.ID, asker.OrderID)
	if err != nil {
		return nil, fmt.Errorf("no store slot in lane %s: %w", lane.Name, err)
	}
	if !r.binTypeAllowed(slot.ID, binTypeID) {
		return nil, fmt.Errorf("lane %s's store slot %s does not take this carrier", lane.Name, slot.Name)
	}
	return &ResolveResult{Node: slot}, nil
}

// resolveStoreLKND consolidates matching payload codes first, then picks the emptiest slot.
func (r *GroupResolver) resolveStoreLKND(group *nodes.Node, payloadCode string, part cartPart, binTypeID *int64, asker domain.DigAsker) (*ResolveResult, error) {
	candidates, err := r.storeCandidatesLKND(group, payloadCode, part, binTypeID, asker)
	if err != nil {
		return nil, err
	}
	return &ResolveResult{Node: bestStorageCandidate(candidates)}, nil
}

// storeCandidatesLKND is like-kind's candidate set: one per lane with a usable
// slot (its deepest), and each usable flat child, with what the ranking reads.
// resolveStoreLKND takes the best; RankStore orders them all. Empty is the
// capacity error.
func (r *GroupResolver) storeCandidatesLKND(group *nodes.Node, payloadCode string, part cartPart, binTypeID *int64, asker domain.DigAsker) ([]storageCandidate, error) {
	// Lanes that had a usable slot and were refused by the burial guard. Kept so
	// a group that comes up empty can say whether it is FULL or merely CLOSED —
	// two conditions with the same disposition (walk on) and completely different
	// diagnoses. See noteClosedLanes.
	var closedByClaim []string
	children, err := r.DB.ListChildNodesUnlocked(group.ID, asker)
	if err != nil {
		return nil, fmt.Errorf("list children of %s: %w", group.Name, err)
	}
	children = r.withoutExcludedLanes(children)

	// Resolve-around (§13.3), off by default: only when the group enables it does
	// the ranker consult each lane's mouth. Read once — a no-op group read when
	// unset, and no per-lane mouth query happens at all when off, so the off path
	// is byte-identical.
	resolveAround := r.DB.GetNodeProperty(group.ID, PropResolveAround) == "on"

	var candidates []storageCandidate

	for _, child := range children {
		if !child.Enabled {
			continue
		}

		if child.NodeTypeCode == protocol.NodeClassLANE {
			// Skip lanes with payload restrictions that don't match
			if !r.payloadAllowedAt(child.ID, payloadCode) {
				continue
			}

			// Skip lanes with bin type restrictions that don't match
			if !r.binTypeAllowed(child.ID, binTypeID) {
				continue
			}

			slot, err := r.DB.FindStoreSlotInLaneExcluding(child.ID, asker.OrderID)
			if err != nil {
				if errors.Is(err, nodes.ErrLaneClosedByClaim) {
					closedByClaim = append(closedByClaim, child.Name)
				}
				r.dbg("LKND: FindStoreSlotInLane lane=%s: %v", child.Name, err)
				continue // lane is full, or closed to stores by a claim
			}

			count, _ := r.DB.CountBinsInLane(child.ID)
			slots, _ := r.DB.ListLaneSlots(child.ID)

			hasMatch := false
			if payloadCode != "" {
				for _, s := range slots {
					bins, _ := r.DB.ListBinsByNode(s.ID)
					for _, b := range bins {
						if b.PayloadCode == payloadCode {
							hasMatch = true
							break
						}
					}
					if hasMatch {
						break
					}
				}
			}

			// Resolve-around consults the lane's mouth only when the arm is on.
			// A read error is non-fatal — treat the lane as compatible (the arm is
			// opportunistic, never load-bearing; the mouth gate still arbitrates).
			laneCompatible := false
			if resolveAround {
				ok, cErr := r.DB.LaneAcceptsInbound(child.ID)
				if cErr != nil {
					r.dbg("LKND: LaneAcceptsInbound lane=%s: %v", child.Name, cErr)
				}
				laneCompatible = cErr != nil || ok
			}

			candidates = append(candidates, storageCandidate{node: slot, hasMatch: hasMatch, count: count, depth: nodeDepth(child), laneCompatible: laneCompatible})
		} else if !child.IsSynthetic {
			if child.ClaimedBy != nil {
				continue // slot already claimed by another order's dispatch
			}
			// Skip flat slots with payload restrictions that don't match — the
			// SAME refusal the lane branch above makes, and it was missing here.
			// A flat child can carry node_payloads exactly as a lane can, and
			// this branch read only the bin type, so a group of flat slots that
			// declared what each slot holds would accept anything into any of
			// them and then consolidate the wrong payloads together.
			if !r.payloadAllowedFor(child, payloadCode, part) {
				continue
			}
			count, err := r.DB.CountBinsByNode(child.ID)
			if err != nil {
				r.dbg("LKND: CountBinsByNode node=%s: %v", child.Name, err)
				continue
			}
			// The asker's own delivery is not a competitor for the slot it
			// names: a re-choice (asIntent) asks with it already written.
			inflight, _ := r.DB.CountActiveOrdersByDeliveryNodeExcluding(child.Name, asker.OrderID)
			traded := false
			if count+inflight >= 1 {
				// THE SWAP ON THE CART'S OWN PINNED HOME (the first rung), or not a
				// candidate.
				if traded = r.tradeOn(child, part, count, inflight); !traded {
					continue
				}
			}
			// Another order's slot reservation: the claim door refuses it, so
			// offering it hands the caller the same refusal on every resolve.
			if spoken, sErr := r.DB.SlotSpokenForByStranger(child.ID, asker.OrderID); sErr != nil || spoken {
				continue
			}

			// Skip nodes with bin type restrictions that don't match
			if !r.binTypeAllowed(child.ID, binTypeID) {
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

			rung, ok := r.memberRung(child, part, binTypeID)
			if !ok {
				continue
			}
			if traded {
				rung = rungTrade
			}
			candidates = append(candidates, storageCandidate{node: child, rung: rung,
				hasMatch: hasMatch, count: count, depth: nodeDepth(child)})
		}
	}

	if len(candidates) == 0 {
		r.noteClosedLanes(group, closedByClaim)
		return nil, r.noRoom(group, children, payloadCode, part, binTypeID)
	}

	return candidates, nil
}

// NoRoomError is a store into a loader's group (a group with a member pinned
// to a part) that found no member free for the cart, with the members that
// would take it (Takers, in the group's child order): a member pinned to the
// cart's part, an unpinned member, and for an empty another part's home its
// carrier rides, each where the cart's carrier fits. The wait it parks under
// says which to empty (dispatch's loader-park-no-slot sentence, B6-21). Its
// text is the group's plain no-room error, so every reader that classifies
// capacity by its words reads it as before.
type NoRoomError struct {
	Group  string
	Takers []string
}

func (e *NoRoomError) Error() string {
	return fmt.Sprintf("no available slot in node group %s", e.Group)
}

// noRoom is the error a store with no candidate returns: a NoRoomError naming
// its takers for a loader's group, and the plain no-room error for every other
// group, which reads nothing more. A loader's group pays a carrier read per
// flat member, and the part's rule for another part's home an empty would
// take, on this path only.
func (r *GroupResolver) noRoom(group *nodes.Node, children []*nodes.Node, payloadCode string, cart cartPart,
	binTypeID *int64) error {
	if !pinnedIn(children) {
		return fmt.Errorf("no available slot in node group %s", group.Name)
	}
	e := &NoRoomError{Group: group.Name}
	for _, c := range children {
		if !c.Enabled || c.IsSynthetic || c.NodeTypeCode == protocol.NodeClassLANE {
			continue
		}
		if r.payloadAllowedFor(c, payloadCode, cart) && r.ridesHome(c, cart, binTypeID) && r.binTypeAllowed(c.ID, binTypeID) {
			e.Takers = append(e.Takers, c.Name)
		}
	}
	return e
}

// resolveStoreDPTH packs back-to-front regardless of payload. Prefers lanes over direct children.
func (r *GroupResolver) resolveStoreDPTH(group *nodes.Node, payloadCode string, part cartPart, binTypeID *int64, asker domain.DigAsker) (*ResolveResult, error) {
	// See resolveStoreLKND: lanes the burial guard refused, for the diagnosis on
	// the empty-group path.
	var closedByClaim []string
	children, err := r.DB.ListChildNodesUnlocked(group.ID, asker)
	if err != nil {
		return nil, fmt.Errorf("list children of %s: %w", group.Name, err)
	}
	children = r.withoutExcludedLanes(children)
	if pinnedIn(children) {
		candidates, err := r.dpthCandidates(group, children, payloadCode, part, binTypeID, asker)
		if err != nil {
			return nil, err
		}
		return &ResolveResult{Node: candidates[0].node}, nil
	}

	// First pass: try lanes (deepest empty slot)
	for _, child := range children {
		if !child.Enabled || child.NodeTypeCode != protocol.NodeClassLANE {
			continue
		}

		// Skip lanes with payload restrictions that don't match
		if !r.payloadAllowedAt(child.ID, payloadCode) {
			continue
		}

		// Skip lanes with bin type restrictions that don't match
		if !r.binTypeAllowed(child.ID, binTypeID) {
			continue
		}

		slot, err := r.DB.FindStoreSlotInLaneExcluding(child.ID, asker.OrderID)
		if err != nil {
			if errors.Is(err, nodes.ErrLaneClosedByClaim) {
				closedByClaim = append(closedByClaim, child.Name)
			}
			r.dbg("DPTH: FindStoreSlotInLane lane=%s: %v", child.Name, err)
			continue // lane is full, or closed to stores by a claim
		}
		return &ResolveResult{Node: slot}, nil
	}

	// Second pass: direct children
	for _, child := range children {
		if !child.Enabled || child.IsSynthetic {
			continue
		}
		if child.ClaimedBy != nil {
			continue // slot already claimed by another order's dispatch
		}

		// Skip flat slots with payload restrictions that don't match — see the
		// same call in resolveStoreLKND's flat branch. DPTH packs back-to-front
		// "regardless of payload", but that is about ORDERING preference, not
		// about ignoring a slot that declared what it holds.
		if !r.payloadAllowedFor(child, payloadCode, part) {
			continue
		}

		// Skip nodes with bin type restrictions that don't match
		if !r.binTypeAllowed(child.ID, binTypeID) {
			continue
		}

		count, err := r.DB.CountBinsByNode(child.ID)
		if err != nil {
			r.dbg("DPTH: CountBinsByNode node=%s: %v", child.Name, err)
			continue
		}
		// The asker's own delivery is not a competitor (resolveStoreLKND's flat
		// branch).
		inflight, _ := r.DB.CountActiveOrdersByDeliveryNodeExcluding(child.Name, asker.OrderID)
		if count+inflight >= 1 {
			continue
		}
		// Another order's slot reservation: see the same check in
		// resolveStoreLKND's flat branch.
		if spoken, sErr := r.DB.SlotSpokenForByStranger(child.ID, asker.OrderID); sErr != nil || spoken {
			continue
		}
		return &ResolveResult{Node: child}, nil
	}

	r.noteClosedLanes(group, closedByClaim)
	return nil, fmt.Errorf("no available slot in node group %s", group.Name)
}

// noteClosedLanes reports a group that came up empty with at least one lane
// refused by the burial guard rather than genuinely full.
//
// LOUD, and only on the whole-group failure. A single closed lane is a non-event
// — the scan walks to a sibling and the store lands — so per-lane logging would
// be noise at dispatch volume. A group where every lane is either full or closed
// is the condition that actually costs something: the store parks, and it parks
// for as long as the claims last.
//
// The message stays out of the returned error deliberately. The queue-reason
// classifier reads that message by substring and takes the group name as
// everything after "node group " to end of string (dispatch/complex.go), so any
// suffix here would surface inside the operator sentence as part of the group's
// name. The park keeps its existing shape; this line is the engineer-facing half.
//
// Repeats per resolution attempt, which for a parked store means per scanner
// tick. That is intended: a single line is a lane doing its job, and a stream of
// them is the signal — sustained closure means the claims are not clearing, which
// is a stalled robot or a stalled dig, and that is the incident to chase.
func (r *GroupResolver) noteClosedLanes(group *nodes.Node, closed []string) {
	if len(closed) == 0 {
		return
	}
	log.Printf("store slot: node group %s has no free slot; %d lane(s) closed to stores by a claimed bin deeper in them: %s",
		group.Name, len(closed), strings.Join(closed, ", "))
}

// settleBinType fills in a carrier the caller could not name, and says so when
// it still cannot.
//
// THE CALLER'S STATEMENT WINS. A caller that named a type knows something this
// lookup does not — the level keeper names a carrier before one exists, and its
// order may not be readable by id yet — so a known carrier is returned
// untouched.
//
// THE LOOKUP IS A COURTESY, NOT THE CONTRACT. It recovers the common case (an
// order with a bin, or holding one) so six of the eight resolution sites need
// say nothing. The two that resolve before their order row exists cannot be
// recovered here and must name their own carrier; the log line below is what
// makes a site that does not stand out in the plant's own traffic rather than
// in somebody's reading of the call graph.
//
// A READ FAILURE NARROWS NOTHING, the opposite direction from binTypeAllowed's
// refusal and deliberately so. That one asks "may this carrier go here", where
// a failed read could put a bin where it does not fit. This asks "what IS the
// carrier", and failing to learn that must leave the resolve as it was before
// the fence existed rather than refusing to place anything at all.
func (r *GroupResolver) settleBinType(stated BinTypeStatement, asker domain.DigAsker, group *nodes.Node) BinTypeStatement {
	if !stated.gap() {
		return stated // already named, or a retrieve that places nothing
	}
	if asker.OrderID != 0 {
		id, state, err := r.DB.BinTypeForOrder(asker.OrderID, group.Name)
		if err != nil {
			log.Printf("store slot: bin type for order %d unreadable (%v) — resolving %s untyped",
				asker.OrderID, err, group.Name)
			return stated
		}
		if id != nil {
			out := KnownTypeInState(*id, state)
			out.part, out.partKnown, out.emptyOf = stated.part, stated.partKnown, stated.emptyOf
			return out
		}
	}
	// THE LINE THAT ANSWERS "WHICH PATHS ARE BLIND". Reasoning about which of
	// eight sites can name a carrier is how this was got wrong twice; a group
	// name and a caller's own reason, on real traffic, answers it in a shift.
	// It fires only on a store into a group whose slots could be fenced, which
	// is rare enough to read and common enough to catch every path that matters.
	log.Printf("store slot: resolving %s without knowing what it places (%s) — "+
		"the per-node Allowed Bin Types fence cannot apply to this order",
		group.Name, stated.why)
	return stated
}

// binTypeAllowed checks whether a bin type is permitted at a node via effective
// bin types. An empty set is "no restrictions declared" and allows everything;
// a non-empty set allows only its members.
//
// A NIL binTypeID ALLOWS, and it lives here rather than at the four call sites.
// Each of them used to wrap this in `if binTypeID != nil`, which is four copies
// of one rule and a nil dereference waiting for the fifth caller. Folding it in
// makes every site read exactly like the payloadAllowedAt call beside it.
//
// A READ FAILURE REFUSES, and it used to allow. The two were spelled as one
// condition — `if err != nil || len(bts) == 0` — which reads a list that could
// not be READ as a list that is EMPTY, and those are different facts. An
// unreadable node_bin_types would silently open every node to every carrier for
// as long as the read kept failing, which is the direction that puts a bin
// somewhere it physically does not fit. Refusing is recoverable: the store
// resolver moves to the next candidate slot, and a group whose reads are all
// failing parks under a cause instead of packing a lane wrong.
//
// THE REFUSAL IS LOGGED because it is indistinguishable, from the caller's side,
// from an honest "this type is not allowed here" — and a silent refusal on a
// database fault is how a transient read problem becomes an unexplained park.
//
// THE `bin_type_mode` PROPERTY IS DELIBERATELY NOT READ HERE, and this is not
// the same question engine.binTypeRefusal answers. That one is the stranded-
// transit inference path's "should this leg be refused", where a node set to
// `specific` with nothing assigned accepts nothing. Dispatch's question is "may
// this carrier go to this node", and the recorded decision on the difference
// (engine/stranded_transit.go: "Nothing in dispatch changes") stands. Merging
// the two would close every store slot at a node configured `specific` and left
// unassigned — a ruling of its own, not a bug fix, and not taken here.
func (r *GroupResolver) binTypeAllowed(nodeID int64, binTypeID *int64) bool {
	if binTypeID == nil {
		return true // nothing known about the carrier = nothing to narrow on
	}
	// THE ONE CARRIER QUESTION (CarrierAllowedAt), the one the window pulls and
	// the gate (plan.BinTypeAllowedAt) ask, so a group the gate admits a cart to
	// is one this places it in, a bare marker where its carrier fits included.
	ok, err := CarrierAllowedAt(r.DB, nodeID, *binTypeID)
	if err != nil {
		log.Printf("store slot: node %d carrier fence unreadable (%v); refusing bin type %d "+
			"— a list that could not be read is not an empty list", nodeID, err, *binTypeID)
		return false
	}
	return ok
}

// payloadAllowedFor is payloadAllowedAt asked of a flat child from the group's
// child list, which carries each member's part pin (nodes.Node.Pin): a home
// pinned to a part takes a cart of that part, or an empty, and nothing else,
// answered from the pin with no read of node_payloads. A loader position
// carries no node_payloads rows (the loader's save refuses one that does), so
// the pin is the one restriction it has; every other child asks
// payloadAllowedAt. part is the cart's (storePart: the payload of the cart
// being placed when the caller names it, else the store's payload). So a full
// of one part is never set down on another part's home by the group pick, as
// the park never sets it down there (dispatch.homeAcceptsCarrier). Pinned by
// TestLoaderGroup_AFullOfXNeverLandsOnYsPinnedHome.
func (r *GroupResolver) payloadAllowedFor(child *nodes.Node, payloadCode string, cart cartPart) bool {
	if child.Pin != "" {
		return cart.part == "" || cart.part == child.Pin
	}
	return r.payloadAllowedAt(child.ID, payloadCode)
}

// payloadAllowedAt reports whether a store of payloadCode may land at a child
// node — lane or flat slot alike.
//
// ONE SPELLING FOR EVERY STORE ARM: the lane arms (LKND and DPTH), StoreFitsPaper,
// and, through payloadAllowedFor for any child no part is pinned to, the flat
// arms and ResolveStoreVacated. This was written out four times, and only twice:
// both lane branches carried it and neither flat branch did, so a group of flat
// slots that declared its payloads had those declarations ignored for stores
// while an identically-configured laned group honoured them. The asymmetry was
// not a decision anybody recorded; the flat branches simply never grew the
// clause the lane branches have.
//
// AN UNDECLARED NODE ACCEPTS EVERYTHING. node_payloads is a restriction, not a
// whitelist that defaults closed — a node with no rows takes any payload, which
// is every node in every plant that has not been configured otherwise. Reversing
// that would close every default slot in the system.
//
// AN UNTYPED STORE IS NOT REFUSED EITHER. payloadCode == "" is an empty carrier,
// and an empty carrier has no payload to check against a declaration.
//
// A READ FAILURE ALLOWS. GetEffectivePayloads' error is dropped here, matching
// what all four sites did before: refusing on a transient read would close a
// group's slots for as long as the read failed, and the store has other gates
// (bin type, capacity, the mouth) behind this one.
func (r *GroupResolver) payloadAllowedAt(nodeID int64, payloadCode string) bool {
	if payloadCode == "" {
		return true
	}
	declared, _ := r.DB.GetEffectivePayloads(nodeID)
	if len(declared) == 0 {
		return true
	}
	for _, p := range declared {
		if p.Code == payloadCode {
			return true
		}
	}
	return false
}

// atDeclaredLevel reports whether a kanban is already holding what it
// was told to hold.
//
// ── THE ASYMMETRY, STATED ───────────────────────────────────────────────────
//
// PER-TYPE WHEN THE CALLER KNOWS THE TYPE. A group declaring "four 45x58 and two
// 45x48" that is full of 45x58 must still accept a 45x48 — the levels are
// separate declarations and the cap is per declaration.
//
// GROUP-TOTAL WHEN IT DOES NOT. An untyped store carries no way to say which
// declaration it would fill, so the only honest cap is the sum: refuse when the
// group holds as many empties as every declaration together asked for. That is
// deliberately the LOOSER reading. The alternative — refuse whenever any single
// declaration is met — would turn one satisfied type into a fence against every
// other, and an untyped push has done nothing to deserve that.
//
// The asymmetry is a consequence of what the caller knows, not a policy choice,
// and it disappears the moment MG4-2 gives the untyped path a derived type.
//
// A GROUP WITH NO DECLARED LEVEL IS A PLAIN GROUP, and this is a no-op for it.
//
// A READ FAILURE REFUSES THE STORE rather than allowing it, and that direction
// is chosen: allowing means overfilling a group past a cap somebody set, which
// nothing later corrects, while refusing means the push parks and retries. The
// error propagates rather than being swallowed into "not full" — MG3-1a's rule
// applies here too.
//
// The levels are READ BY THE CALLER and passed in, because ResolveStore needs
// the same list one line earlier to decide whether the group is a kanban
// at all. One read, two questions.
func (r *GroupResolver) atDeclaredLevel(group, vacated *nodes.Node, stated BinTypeStatement, levels []nodes.KanbanLevel) (bool, error) {
	full, err := kanban.AtLevel(levels, stated.TypeID(), stated.State(), func(code string, h domain.Height) (int, error) {
		if vacated != nil {
			return r.DB.CountEmptyBinsOfTypeInGroupExcludingNode(code, group.ID, vacated.ID, h)
		}
		return r.DB.CountEmptyBinsOfTypeInGroup(code, group.ID, h)
	}, func(binTypeID int64) (int, bool, error) {
		return r.DB.TopsAndBottomsWant(group.ID, binTypeID)
	})
	if err != nil {
		return false, fmt.Errorf("%s: %w", group.Name, err)
	}
	return full, nil
}
