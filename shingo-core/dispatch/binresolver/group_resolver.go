package binresolver

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"shingocore/domain"
	"slices"
	"sort"
	"strings"
	"time"

	"shingo/protocol"
	"shingocore/dispatch/binsource"
	"shingocore/kanban"
	"shingocore/scenerow"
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
// PropResolveAround in helpers.go). The nodes page writes these exact keys.
// PIN: TestNodeAlgorithmVocabularyMatchesResolver (www)
const (
	PropRetrieveAlgorithm = "retrieve_algorithm"
	PropStoreAlgorithm    = "store_algorithm"
)

// Retrieval algorithm codes. A group whose only storage is one lane runs COST
// in FIFO's place (retrieveRule).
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
	// stand in front of a later pickup of its own plan in that lane
	// (plan.Planner.OwnPickupLane). Nil excludes nothing. Store paths only.
	ExcludeLanes map[int64]bool
	// Loop says the door's read found this cart of the kanban's own loop
	// (nodes.KanbanDoor.Loop). The level governs the keeper's asks and
	// strangers' stores: a cart of the loop lands whenever a slot admits it,
	// decided by the door and not again here.
	Loop bool
	// Trade is the group pick's first rung, the swap on the cart's own pinned
	// home: asked of a member pinned to the cart's part that holds bins, it
	// answers the bins a lift committed before this set-down takes off it, and
	// false when no such lift clears it (plan.Planner.ClearAtStep). The
	// dispatch pass's re-made choice sets it (plan.Planner.ReComplexSteps,
	// which has the order and its swap sibling); nil asks nothing, and nor
	// does a group no member of which is pinned to a part.
	Trade TradeFunc
	// LiftFrom narrows a retrieve from a loader's group to bins standing on
	// these member nodes, the spots a swap's returning cart can land on once
	// this leg lifts from one (plan.Need.LiftFrom; LiftWhereTheReturnLands).
	// nil narrows nothing. The group's pool arm reads it (scanLoaderGroup).
	LiftFrom []int64
	// unread is the first read that failed of a child this resolve then passed
	// over (missed), told only with a refusal (Unread).
	unread error
}

// missed keeps a read that failed of a child the resolve passes over for the
// next: a full lane and one a claim closes did answer.
func (r *GroupResolver) missed(err error) {
	if r.unread == nil && err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, nodes.ErrLaneClosedByClaim) {
		r.unread = err
	}
}

// unreadError is a no-room refusal of a group one of whose children did not
// read: the refusal, in its own words, to every reader but Unread.
type unreadError struct{ refusal, read error }

func (e *unreadError) Error() string { return e.refusal.Error() }
func (e *unreadError) Unwrap() error { return e.refusal }

// refused is the resolve's refusal, with the read it passed over if there was one.
func refused(refusal, unread error) error {
	if unread == nil {
		return refusal
	}
	return &unreadError{refusal: refusal, read: unread}
}

// Unread is the read that failed on the way to a store's refusal: a child of the
// group was passed over for it, so the group was not found full. Nil when every
// child answered.
// PIN: TestStore_AChildThatDoesNotReadIsNotAFullOne
func Unread(err error) error {
	if u, ok := errors.AsType[*unreadError](err); ok {
		return u.read
	}
	return nil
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
// returning defaultVal if unset. No other key sets it aside. It is the stored
// value: the retrieve rule's readers ask retrieveRule, which sets FIFO aside
// for a group whose only storage is one lane.
// PIN: TestGroupAlgorithm_TheASRSSwitch
func (r *GroupResolver) getGroupAlgorithm(groupID int64, key, defaultVal string) string {
	v := r.DB.GetNodeProperty(groupID, key)
	if v == "" {
		return defaultVal
	}
	return v
}

// retrieveRule is the group's retrieve strategy, the one answer every reader
// of the rule gets (ResolveRetrieve, ResolveRetrieveInLane, DigsForBuried):
// the stored rule, FIFO when none is stored, but COST's in FIFO's place for a
// group whose only storage is one lane. That lane's oldest cart should be its
// deepest, and a dig parks only outside the lane it digs
// (TestFindShuffleSlots_MustNotParkInTheDugLane, dispatch). COST and FAVL
// stand as stored: FAVL never digs. One lane is the group pop-up's oneLane over
// all the group's children (scenerow.OneLane), a dig-held lane included. The
// stored value is never written; only FIFO reads the children, and a failed
// read keeps FIFO.
// PIN: TestOneLaneGroup_AFullPullTakesTheFrontCart (dispatch)
func (r *GroupResolver) retrieveRule(groupID int64) retrieveStrategy {
	algo := r.getGroupAlgorithm(groupID, PropRetrieveAlgorithm, RetrieveFIFO)
	if algo != RetrieveFIFO {
		return retrieveStrategies[algo]
	}
	children, err := r.DB.ListChildNodes(groupID)
	if err != nil {
		r.dbg("retrieve rule: ListChildNodes(%d): %v — keeping the stored rule %s", groupID, err, algo)
	} else if scenerow.OneLane(children) {
		algo = RetrieveCOST
	}
	return retrieveStrategies[algo]
}

// ResolveRetrieve finds the best accessible bin across all lanes and direct children.
//
// asker is the order this resolution is for, so a dig does not hide a lane
// from the order the dig was run for. Pass domain.Anyone only when there is no
// order behind the call: it is the owner-blind answer.
func (r *GroupResolver) ResolveRetrieve(group *nodes.Node, payloadCode string, asker domain.DigAsker,
	accept BinFilter) (*ResolveResult, error) {
	return r.scanForBestBin(group, payloadCode, r.retrieveRule(group.ID), asker, accept)
}

// DigsForBuried reports whether the group's retrieve rule (retrieveRule),
// between buried, a cart behind accessible, and accessible itself, would dig
// for buried: the rule's own comparison (shouldTriggerBuried) over
// binTimestamp. FIFO digs when buried is the older, except in a group whose
// only storage is one lane; COST and FAVL take the accessible cart. The lane
// gate asks it before it re-aims a waiting full pull at the cart in front.
// PIN: TestReaim_WhenAFullPullTakesTheFrontCartInEachShapeOfGroup (dispatch)
func (r *GroupResolver) DigsForBuried(groupID int64, buried, accessible *bins.Bin) bool {
	s := r.retrieveRule(groupID)
	return s.shouldTriggerBuried != nil &&
		s.shouldTriggerBuried(buried, binTimestamp(buried), accessible, binTimestamp(accessible))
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

// checkOldestBuried scans all lanes for the globally oldest buried bin the
// caller can use. The filter rides in the buried lookups as at selection: a
// dig is the largest action this system takes, and filtering only the
// accessible scan would spend one exposing a carrier the caller refuses on
// arrival. PIN: TestResolveRetrieveInLane_NoDigForABuriedBinTheCallerRefuses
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
// It walks one level: a LANE child through FindSourceBinInLane, a
// non-synthetic child read directly, and a nested group (synthetic, not a
// LANE) skipped, so bins in a group inside this group are not seen. The
// group-scoped empty finders recurse the subtree instead; the two answers are
// set out in docs/order-builder-dispatch.md, "What a group holds".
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
// its child: a slot child is not judged without the rule.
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
			// A bin the caller cannot use is not a candidate, and the lane is
			// skipped rather than searched deeper: what is behind it is buried,
			// and a dig is the buried check's decision (BinFilter).
			// PIN: TestResolveRetrieveInLane_AFilteredMouthLosesTheComparison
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
// pinned to a part. Its flat children rank as the loader's pool, so a source
// naming the loader's group takes the bin a source naming one of its homes
// takes (plan.Finder's sourceFromDedicatedLoader):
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
// and the older of the two answers wins, unless LiftFrom put the pool's on a
// spot it names: a lane's cart frees none of them
// (TestScanLoaderGroup_TakesTheCartWhereTheReturnLands). Reads: the bins (one)
// and the rule (one, when any bin stands).
// PIN: TestFinder_ANamedLoaderGroupRanksAsItsPool (dispatch)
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
	// fifo is the pool's oldest, flatRes the pool's answer: the same cart unless
	// LiftFrom took another.
	var fifo, flatRes *ResolveResult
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
				at := func(c binsource.Cand) *ResolveResult {
					b := byID[c.BinID]
					return &ResolveResult{Node: member[*b.NodeID], Bin: b}
				}
				fifo = at(best)
				flatRes = fifo
				if len(r.LiftFrom) > 0 {
					flatRes = at(LiftWhereTheReturnLands(cands, byID, r.LiftFrom, want, best))
				}
			}
		}
	}
	if flatRes == nil {
		return laneRes, nil
	}
	if laneRes != nil && laneRes.Bin != nil && binTimestamp(laneRes.Bin).Before(binTimestamp(fifo.Bin)) {
		fifo = laneRes
	}
	if flatRes.Bin.ID != fifo.Bin.ID && slices.Contains(r.LiftFrom, flatRes.Node.ID) {
		flatRes.PassedOver = fifo.Bin
		return flatRes, nil
	}
	return fifo, nil
}

// ResolveRetrieveInLane resolves a retrieve inside one lane, for a need that
// named the lane as its source. It is the group scan over a one-element child
// list, so a lane behaves as it does inside its own group: the mouth bin via
// FindSourceBinInLane, the caller's filter, the parent's retrieveRule (a lane
// with no parent asks its own), and the buried check that digs for a usable
// bin behind an unusable mouth. The dig lock is the group's: a lane missing
// from the parent's ListChildNodesUnlocked is not searched, and a lane with no
// parent is searched as is. It reads once fewer than the same lane reached
// through its group. Nothing found is a plain error, not structural: the
// caller queues scoped.
// PIN: TestResolveRetrieveInLane_ReadsNoMoreThanTheGroupPath
// PIN: TestResolveRetrieveInLane_EmptyLaneWaits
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
	res, err := r.scanChildren([]*nodes.Node{lane}, payloadCode, r.retrieveRule(algoAt), asker, accept)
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
	// The unfiltered children: a dig-held lane is still a configured lane, so
	// a group whose only lane is mid-dig waits rather than going structural
	// (terminal). This runs only after the scan found nothing.
	// PIN: TestGolden_RetrieveAlgorithms (locked_lane_buried_bin)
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
	// The carrier is derived (settleBinType) and stated is the override, for a
	// caller that names a type before any carrier exists (a keeper's ask), so
	// a new store path gets the Allowed Bin Types gate by existing.
	// PIN: TestCensus_BinTypeStatements (dispatch)
	r.unread = nil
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
// child order, lanes before flat children). One slot per lane, its deepest
// usable one, and each usable flat child. plan.Planner.ChooseDrop's ranked need
// walks it, so a refused mouth is the next candidate rather than a wait, with
// no second read of the group.
func (r *GroupResolver) RankStore(group *nodes.Node, payloadCode string, stated BinTypeStatement,
	asker domain.DigAsker) ([]*nodes.Node, error) {
	r.unread = nil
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
		} else {
			r.missed(sErr)
		}
	}
	for _, child := range children {
		if !child.Enabled || child.IsSynthetic || child.ClaimedBy != nil ||
			!r.payloadAllowedFor(child, payloadCode, part) || !r.binTypeAllowed(child.ID, binTypeID) {
			continue
		}
		count, cErr := r.DB.CountBinsByNode(child.ID)
		if cErr != nil {
			r.missed(cErr)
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
			r.missed(sErr)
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
//   - an empty on another part's home, which takes it as its own: only when
//     its carrier is one that home's part rides, the part's payload_bin_types
//     (none: any carrier; loaders.GetHomeCarriersByPositionNode's rule), and
//     ranked after its own home and every unpinned member (rungOther). A
//     carrier nobody named rides only a part that takes any carrier. One read
//     of the part's rule, asked only of a free home of another part an empty
//     is offered.
//   - anything else is ordinary (0). A full of another part does not reach
//     here: payloadAllowedFor refused it.
//
// PIN: TestLoaderGroup_ThePinnedHomeOfThePartBeforeAFreeBuffer (dispatch)
// PIN: TestLoaderGroup_AnEmptyOnAnotherPartsHomeOnlyWhereItsCarrierRides (dispatch)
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
		r.missed(err)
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
// would be refused (the hard rules before anything else): the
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
// child: the empties-only declaration and the declared level. StoreFitsPaper
// asks the same two.
func (r *GroupResolver) groupAdmitsStore(group *nodes.Node, payloadCode string, stated BinTypeStatement) error {
	return r.groupAdmitsStoreVacating(group, nil, payloadCode, stated)
}

// groupAdmitsStoreVacating is groupAdmitsStore with the group counted as it will
// stand once a committed lift has emptied vacated: its carriers leave the level
// count. A nil vacated counts the group as it stands.
func (r *GroupResolver) groupAdmitsStoreVacating(group, vacated *nodes.Node, payloadCode string, stated BinTypeStatement) error {
	// The level caps strangers: the loop's own carts land whatever the mix
	// says (r.Loop), and any other cart is refused past the level, judged for
	// the group, not per child. The refusal is capacity (queue-on-full): the
	// caller parks and retries. PIN: TestLevelFilter_AtLevelRefuses
	levels, err := r.DB.ListKanbanLevels(group.ID)
	if err != nil {
		return fmt.Errorf("read declared level for %s: %w", group.Name, err)
	}

	// A level is of EMPTIES: this refusal is one of the five fragments a kanban of fulls would widen.
	// A declared level counts empties, so the group is empties-only: a store
	// with a payload is a carrier the keeper's count cannot see. Capacity-
	// shaped, under its own cause; the keeper's stores pass "" and land.
	// PIN: TestEmptiesOnly_LabelledStoreRefused
	// PIN: TestEmptiesOnly_EmptyCarrierStillLands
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
// once the bins a committed lift takes off it have gone: the vacated-slot
// rule's NGRP arm (dispatch/vacated_slot.go), asked after ResolveStore has
// answered "no available slot". It asks the resolver's own fences, not a
// copy: enabled, dig-free, unclaimed by anyone else, payloadAllowedFor,
// ridesHome and binTypeAllowed, and the empties-only refusal and the kanban
// level through groupAdmitsStoreVacating, leaving out the asker's own
// deliveries and slot hold as the ordinary scan does. Every bin on the child
// must be in vacating, and the level counts the group without its carriers.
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
	// Another order's slot reservation is the claim door's refusal (exclusive
	// per node), and nothing above reads it: a holder with no bin and no
	// delivery_node on this child passes every other test here.
	spoken, err := r.DB.SlotSpokenForByStranger(c.ID, asker.OrderID)
	if err != nil {
		return nil, fmt.Errorf("read slot reservations at %s: %w", c.Name, err)
	}
	if spoken {
		return nil, fmt.Errorf("%s is reserved by another order", c.Name)
	}
	return &ResolveResult{Node: c}, nil
}

// The store arms below ask the slot selector owner-aware
// (FindStoreSlotInLaneExcluding with asker.OrderID), so a re-resolve sees the
// slot its order already holds and does not walk it shallower, toward the
// mouth (Store.FindStoreSlotInLaneExcluding).

// ResolveStoreInLane resolves a store aimed at a LANE by name: the slot the
// lane arms below would choose, through the same selector,
// FindStoreSlotInLaneExcluding: the deepest empty slot reachable from the
// mouth, refusing one that would bury a claimed bin, owner-aware. The bin-type
// gate is asked of the lane and of the slot chosen.
// PIN: TestC2aPin_ANamedLaneStoreTakesTheReachableDeepestSlot (dispatch)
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

	// Resolve-around, off by default: read once for the group, and only when
	// it is on does the ranker ask each lane's mouth.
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
				r.missed(err)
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

			// A mouth read error is not fatal: the lane counts as compatible,
			// since the arm is opportunistic and the mouth gate still arbitrates.
			laneCompatible := false
			if resolveAround {
				ok, cErr := r.DB.LaneAcceptsInbound(child.ID)
				if cErr != nil {
					r.dbg("LKND: LaneAcceptsInbound lane=%s: %v", child.Name, cErr)
				}
				laneCompatible = cErr != nil || ok
			}

			// A LANE's own depth is not read: lanes tie at 0, so a separate spot
			// (depth 1) fills before a lane, and lanes go emptiest first.
			// PIN: TestLKND_ALanesOwnDepthRanksNothing, TestLKND_AFlatSpotFillsBeforeALane
			candidates = append(candidates, storageCandidate{node: slot, hasMatch: hasMatch, count: count, laneCompatible: laneCompatible})
		} else if !child.IsSynthetic {
			if child.ClaimedBy != nil {
				continue // slot already claimed by another order's dispatch
			}
			// Skip flat slots with payload restrictions that don't match, the
			// same refusal the lane branch makes.
			// PIN: TestFlatPayloadDeclaration_LKNDRefusesMismatch
			if !r.payloadAllowedFor(child, payloadCode, part) {
				continue
			}
			count, err := r.DB.CountBinsByNode(child.ID)
			if err != nil {
				r.missed(err)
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
				r.missed(sErr)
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
// says which to empty, and a swap's supply lifts from one of them when it can
// (plan.Planner.NoRoomFor). Its text is the group's plain no-room error, so
// every reader that classifies capacity by its words reads it the same.
type NoRoomError struct {
	Group  string
	Takers []*nodes.Node
}

// TakerNames lists the takers' node names, for a sentence or a record.
func (e *NoRoomError) TakerNames() string {
	names := make([]string, 0, len(e.Takers))
	for _, n := range e.Takers {
		names = append(names, n.Name)
	}
	return strings.Join(names, ", ")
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
	unread := r.unread // the candidates' own, before the takers are read
	if !pinnedIn(children) {
		return refused(fmt.Errorf("no available slot in node group %s", group.Name), unread)
	}
	e := &NoRoomError{Group: group.Name}
	for _, c := range children {
		if !c.Enabled || c.IsSynthetic || c.NodeTypeCode == protocol.NodeClassLANE {
			continue
		}
		if r.payloadAllowedFor(c, payloadCode, cart) && r.ridesHome(c, cart, binTypeID) && r.binTypeAllowed(c.ID, binTypeID) {
			e.Takers = append(e.Takers, c)
		}
	}
	return refused(e, unread)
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
			r.missed(err)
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

		// Skip flat slots with payload restrictions that don't match: DPTH's
		// "regardless of payload" is its ordering, not a licence to ignore a
		// slot's declaration. PIN: TestFlatPayloadDeclaration_DPTHRefusesMismatch
		if !r.payloadAllowedFor(child, payloadCode, part) {
			continue
		}

		// Skip nodes with bin type restrictions that don't match
		if !r.binTypeAllowed(child.ID, binTypeID) {
			continue
		}

		count, err := r.DB.CountBinsByNode(child.ID)
		if err != nil {
			r.missed(err)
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
			r.missed(sErr)
			continue
		}
		return &ResolveResult{Node: child}, nil
	}

	r.noteClosedLanes(group, closedByClaim)
	return nil, refused(fmt.Errorf("no available slot in node group %s", group.Name), r.unread)
}

// noteClosedLanes logs a group that came up empty with at least one lane
// refused by the burial guard rather than full, on the whole-group failure
// only: one closed lane is a non-event, since the scan walks on. The line
// stays out of the returned error, because dispatch's groupFromResolutionError
// reads the group name as everything after "node group ". It repeats per
// resolution attempt, so a parked store logs it each scanner tick, and a
// stream of them means the claims are not clearing: a stalled robot or dig.
func (r *GroupResolver) noteClosedLanes(group *nodes.Node, closed []string) {
	if len(closed) == 0 {
		return
	}
	log.Printf("store slot: node group %s has no free slot; %d lane(s) closed to stores by a claimed bin deeper in them: %s",
		group.Name, len(closed), strings.Join(closed, ", "))
}

// settleBinType fills in a carrier the caller could not name, and says so when
// it still cannot. A carrier the caller named is returned untouched: the level
// keeper names one before it exists. The lookup (Store.BinTypeForOrder) is a
// courtesy that recovers an order with a bin or holding one; a site that
// resolves before its order row exists must name its own carrier. A read
// failure narrows nothing, the opposite of binTypeAllowed's refusal: failing
// to learn what the carrier is leaves the resolve untyped rather than
// refusing to place anything.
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
	// The line that answers which paths are blind: the group and the caller's
	// own reason, on every untyped store this lookup could not recover.
	log.Printf("store slot: resolving %s without knowing what it places (%s) — "+
		"the per-node Allowed Bin Types fence cannot apply to this order",
		group.Name, stated.why)
	return stated
}

// binTypeAllowed reports whether a carrier of binTypeID may stand at nodeID,
// by CarrierAllowedAt. A nil binTypeID allows: nothing known about the carrier
// narrows nothing. A read failure refuses, and is logged: a list that could
// not be read is not an empty one, and refusing moves the store to the next
// slot instead of opening every node to every carrier while the read fails.
//
// The bin_type_mode property is not read here. engine.binTypeRefusal asks a
// different question, the stranded-transit inference's "should this leg be
// refused", where a node set to specific with nothing assigned accepts
// nothing; merging the two would close every such store slot.
func (r *GroupResolver) binTypeAllowed(nodeID int64, binTypeID *int64) bool {
	if binTypeID == nil {
		return true // nothing known about the carrier = nothing to narrow on
	}
	// THE ONE CARRIER QUESTION (CarrierAllowedAt), the one the window pulls and
	// the gate (plan.BinTypeAllowedAt) ask, so a group the gate admits a cart to
	// is one this places it in, a bare marker where its carrier fits included.
	ok, err := CarrierAllowedAt(r.DB, nodeID, *binTypeID)
	if err != nil {
		r.missed(err)
		log.Printf("store slot: node %d carrier fence unreadable (%v); refusing bin type %d "+
			"— a list that could not be read is not an empty list", nodeID, err, *binTypeID)
		return false
	}
	return ok
}

// payloadAllowedFor is payloadAllowedAt asked of a flat child from the group's
// child list, which carries each member's part pin (nodes.Node.Pin): a home
// pinned to a part takes a cart of that part, or an empty, and nothing else,
// answered from the pin with no read of node_payloads (a loader position
// carries none; the loader's save refuses one that does). Every other child
// asks payloadAllowedAt. part is the cart's (storePart). So the group pick
// does not set a full of one part down on another part's home, as the park
// does not (dispatch.homeAcceptsCarrier).
// PIN: TestLoaderGroup_AFullOfXNeverLandsOnYsPinnedHome (dispatch)
func (r *GroupResolver) payloadAllowedFor(child *nodes.Node, payloadCode string, cart cartPart) bool {
	if child.Pin != "" {
		return cart.part == "" || cart.part == child.Pin
	}
	return r.payloadAllowedAt(child.ID, payloadCode)
}

// payloadAllowedAt reports whether a store of payloadCode may land at a child
// node, lane or flat slot alike: the one spelling for every store arm (the
// lane arms, StoreFitsPaper, and through payloadAllowedFor the flat arms and
// ResolveStoreVacated). An undeclared node accepts everything (node_payloads
// is a restriction, not a whitelist), and so does an empty carrier
// (payloadCode ""). A read failure allows: refusing would close a group's
// slots for as long as the read failed, and the bin type, capacity and the
// mouth still gate the store.
// PIN: TestFlatPayloadDeclaration_UndeclaredSlotAcceptsAnything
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

// atDeclaredLevel reports whether a kanban already holds what it was told to
// hold: kanban.AtLevel over this group's counts, as it will stand once vacated
// is emptied when vacated is set (a known type on its own line, an unknown one
// on the group total). A group with no declared level is a plain group. A read
// failure returns the error and the store is refused, since a refused push
// parks and retries while an overfilled cap is never corrected
// (TestLevelFilter_ReadFailureRefusesAndPropagates). The caller reads levels
// and passes them in: it needs them to know whether the group is a kanban.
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
