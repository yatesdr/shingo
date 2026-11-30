package engine

import (
	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/store/processes"
)

// changeover_spots.go keeps rule 6 of the changeover rules, spots belong to
// the line (docs/changeover-rules.md, rule 6, which states the order of the
// steps and pins each). At a swapped position it answers, for every
// changeover and the normal swap alike, where the new bin waits for the line
// (newBinWaitsAt) and where a one-robot swap parks the old bin
// (oldBinParksAt). The tool change keeps its own staging rule
// (toolChangeStaging).

// changeoverPlaces is what rule 6 reads beyond the two claims at a position:
// every line position and keep-staged spot of both styles, and Core's node
// list, which says whether a source is one spot. The zero value excludes no
// borrowed spot and takes every named source as one spot (domain.CoreNodeKinds).
// leaving, standing and wanted are rule 12's reading of the line, set only for
// a whole changeover's plan (withLine); nil, as for a plan of one position (a
// Retry, a Sequential pulling leg), checks no position for an omission
// (omittedPositions). arriving is every position a live order will set a bin
// down on that the entering claim there takes, which rule 12 counts as
// standing (liveArrivals); nil reads none.
type changeoverPlaces struct {
	line     map[string]bool
	kept     map[string]bool
	kinds    domain.CoreNodeKinds
	leaving  map[string]bool
	standing map[string]bool
	wanted   map[string]bool
	arriving map[string]bool
}

// placesFor is the two styles' places, from their claims.
func placesFor(fromClaims, toClaims []processes.NodeClaim, kinds domain.CoreNodeKinds) changeoverPlaces {
	p := changeoverPlaces{line: map[string]bool{}, kept: map[string]bool{}, kinds: kinds}
	for _, claims := range [][]processes.NodeClaim{fromClaims, toClaims} {
		for i := range claims {
			for _, pos := range claims[i].Positions() {
				p.line[pos] = true
			}
			if s := claims[i].KeepStagedNode; s != "" {
				p.kept[s] = true
			}
		}
	}
	return p
}

// changeoverPlaces is placesFor with this Edge's copy of Core's node list.
func (e *Engine) changeoverPlaces(fromClaims, toClaims []processes.NodeClaim) changeoverPlaces {
	return placesFor(fromClaims, toClaims, e.CoreNodeKinds())
}

// withLine is p with rule 12's reading of the line at START, from the two
// styles' claims and the one answer to "is there a bin on this node"
// (NodeState.Empty, binOnNode: Core's record and no landing just now, unsure
// reading a bin; state nil reads every node unsure). A bin stands on every
// position of either style the answer reads one on, and the leaving style's
// are the plan's to lift (a changeover starts from that style's steady state,
// as the planner reads it, ApplyNodeState). The entering style wants a bin on
// every position its claims with a part stand on. A claim stands on its own
// node and a press's on its back (standsOn); a Sequential A/B position's
// partner is the partner's own claim's.
func (p changeoverPlaces) withLine(fromClaims, toClaims []processes.NodeClaim, state func(string) NodeState) changeoverPlaces {
	bin := func(n string) bool { return state == nil || !state(n).Empty }
	p.leaving, p.standing, p.wanted = map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i := range fromClaims {
		for _, pos := range standsOn(&fromClaims[i]) {
			if bin(pos) {
				p.leaving[pos], p.standing[pos] = true, true
			}
		}
	}
	for i := range toClaims {
		for _, pos := range standsOn(&toClaims[i]) {
			if bin(pos) {
				p.standing[pos] = true
			}
			if toClaims[i].PayloadCode != "" {
				p.wanted[pos] = true
			}
		}
	}
	return p
}

// liveArrivals is rule 12's reading of the live orders (arriving): every
// position p's entering style wants a bin on, that no changing diff handles
// and the one answer reads no bin on, where a live order will set down a bin
// the entering claim there takes (claimTakes), as the position's own swap
// mid-flight does. An order counts while dispatched, in transit, staged or
// delivered, and only when it lifts at no node the changeover changes, so START
// neither cancels it nor holds it (cancelPreDispatchAtParticipants,
// cancelHeldLiftsAtChangingNodes). One read of the live orders, only when such
// a position exists; an unreadable list or plan is no arrival.
// PIN: TestChangeoverRule12_AnUnchangedPositionsOwnSwapMidFlightIsNotLeftBare
func (e *Engine) liveArrivals(p changeoverPlaces, diffs []ChangeoverNodeDiff, toClaims []processes.NodeClaim) map[string]bool {
	changed := map[string]bool{}
	for _, d := range diffs {
		if d.CoreNodeName != "" && changesNode(d) {
			changed[d.CoreNodeName] = true
		}
	}
	var bare []string
	for pos := range p.wanted {
		if !p.standing[pos] && !changed[pos] {
			bare = append(bare, pos)
		}
	}
	if len(bare) == 0 {
		return nil
	}
	live, err := e.db.ListActiveOrders()
	if err != nil {
		e.logFn("changeover: rule 12 cannot read the live orders, so no bin is counted as coming: %v", err)
		return nil
	}
	out := map[string]bool{}
	for i := range live {
		o := &live[i]
		switch o.Status {
		case protocol.StatusDispatched, protocol.StatusInTransit, protocol.StatusStaged, protocol.StatusDelivered:
		default:
			continue
		}
		steps, ok := e.orderSteps(o)
		if !ok && o.OrderType == protocol.OrderTypeComplex {
			continue
		}
		if liftsAtAny(steps, changed) {
			continue
		}
		for _, pos := range bare {
			if protocol.OrderPlacesBinAt(o.OrderType, steps, o.DeliveryNode, pos) && enteringTakes(toClaims, pos, o.PayloadCode) {
				out[pos] = true
			}
		}
	}
	return out
}

// liftsAtAny reports whether steps pick up at any of nodes.
func liftsAtAny(steps []protocol.ComplexOrderStep, nodes map[string]bool) bool {
	for _, s := range steps {
		if s.Action == protocol.ActionPickup && nodes[s.Node] {
			return true
		}
	}
	return false
}

// enteringTakes reports whether the entering style's claim standing on pos
// (standsOn) takes a carrier of part.
func enteringTakes(toClaims []processes.NodeClaim, pos, part string) bool {
	for i := range toClaims {
		if c := claimNaming(&toClaims[i], pos); c != nil {
			return part != "" && claimTakes(c, part)
		}
	}
	return false
}

// newBinWaitsAt is where the new bin waits for the line at a swapped position,
// by rule 6's order (docs/changeover-rules.md, rule 6). When it is the node the
// new bin is fetched from, nothing carries it there first: Robot 1 waits under
// it, or one robot fetches it after the lift. "" is rule 8, no place. An
// entering 1-Robot or 2-Robot Swap with a kept spot and no inbound staging is
// refused, naming the entering style's inbound staging, at a changeover and at
// REQUEST alike (normalWaitsAt asks this with its claim on both sides). The
// entering style's No staging is its place only when the leaving style's swap
// is a 2-Robot Swap, the one with a robot to wait under the new bin (rule 7).
// PIN: TestChangeoverRules_6_AKeptSpotNeedsAStagingNode, TestChangeoverRules_6_AOneRobotSwapWaitsAtTheLeavingStaging, TestChangeoverRules_6_WithNoStagingTheNewBinWaitsAtItsSource
func (p changeoverPlaces) newBinWaitsAt(from, to *processes.NodeClaim) (string, error) {
	if to.KeepStagedNode != "" && to.InboundStaging == "" && keepsStagedAtItsStaging(to) {
		return "", lacking(flowspec.SideTo, flowspec.InboundStaging)
	}
	src := refillPickup(from, to).Node
	switch {
	case to.InboundStaging != "":
		return to.InboundStaging, nil
	case waitsUnderNewBin(from) && waitsUnderNewBin(to) && to.KeepStagedNode == "" &&
		(p.kinds.OneSpot(src) || p.kinds.IsGroup(src)):
		return src, nil // No staging: Robot 1 waits under the new bin at the entering style's source
	case from.InboundStaging != "" && !p.line[from.InboundStaging] && !p.kept[from.InboundStaging]:
		return from.InboundStaging, nil
	case to.KeepStagedNode == "" && p.kinds.OneSpot(src):
		return src, nil
	}
	return "", nil
}

// keepsStagedAtItsStaging is the claim's type's fact that its new bin waits on
// the line's own staging (a 1-Robot Swap parks the old bin and stages the new;
// a 2-Robot Swap's Robot 1 waits under it): the types whose kept spot needs a
// staging node.
func keepsStagedAtItsStaging(c *processes.NodeClaim) bool {
	f, _ := flowspec.FactsOf(c.SwapMode)
	return f.ParksOldBin || f.WaitsUnderNewBin
}

// waitsUnderNewBin is the claim's type's fact that a robot may wait under the
// new bin where it is fetched (flowspec.Facts.WaitsUnderNewBin, the 2-Robot
// Swap): rule 6 decides whether this claim's does.
func waitsUnderNewBin(c *processes.NodeClaim) bool {
	f, _ := flowspec.FactsOf(c.SwapMode)
	return f.WaitsUnderNewBin
}

// oldBinParksAt is where a one-robot swap sets the old bin down while it
// brings the new one in: the leaving style's outbound staging, "" when its
// claim has none (a row the save would refuse).
func oldBinParksAt(from *processes.NodeClaim) string {
	return from.OutboundStaging
}
