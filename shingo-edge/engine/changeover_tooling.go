package engine

import (
	"cmp"
	"fmt"
	"slices"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	"shingoedge/release"
	"shingoedge/store/processes"
)

// A tool change is a fact on a position. A press whose leaving claim marks
// positions is going down for a tool change: the marked positions are cleared,
// the new material waits out of the cell until the operator marks the tool
// change done, and then moves in. Shingo owes the tool change floor space and
// timing, not a destination: a marked position's bin goes by normal routing,
// the leaving claim's outbound. This file holds the facts (the marks, where each
// incoming carrier is held, the carried-over round trips), read from the
// original claims rather than the diffs an earlier pass rewrote, so a press both
// marked and changing bin type is read as marked. The planner reads them at a
// position before it asks the swap type (toolingAt, planNodeActionIn).
// PIN: TestToolingBeatsRelabel

// toolingPress is one marked press in a changeover.
type toolingPress struct {
	from *processes.NodeClaim // the OUTGOING claim — it owns the position marks
	to   *processes.NodeClaim // the incoming claim on the SAME node, if any
	// positions are the core nodes of every marked position the layout actually has.
	positions []string
	staging   string
	// roundTrip is the subset of positions whose part carries over and whose cell
	// chose outbound_staging, mapped to the spot their bin waits at.
	roundTrip map[string]string
}

// toolingChangeover is the tool change's facts for ONE changeover. The zero
// value is no tool change.
type toolingChangeover struct {
	presses []toolingPress
	// stageAt maps a held position's core node to the staging node its INCOMING
	// bin waits at (toolChangeHoldAt), "" for its source: the robot waits there
	// and fetches the bin on the release. A position that is not held is absent.
	stageAt map[string]string
	// roundTrip maps a marked position whose part CARRIES OVER, and whose cell
	// chose outbound_staging, to the staging spot its bin waits at. That bin
	// does not go to the supermarket and no replacement is fetched: the same
	// carrier hops out to clear the floor and returns on the tooling-done
	// release. Empty for every other position.
	roundTrip map[string]string
	// carryOut is each kept spot a leg holds at (withCarryOuts), with where its
	// bin is set down by a Core that does not choose that itself ("" for where
	// the leg's own bin comes from): the leg takes what stands there off it first.
	carryOut map[string]string
	// toByNode is each incoming claim by the line node it stands on as its own
	// (planToolingChangeover), for incomingAt.
	toByNode map[string]*processes.NodeClaim
}

// withCarryOuts is t with the kept spots its legs clear on their way in: each
// spot of either style a leg holds at, but one whose keeping a person stopped
// (stopped). The leg's robot waits there with its own bin on it, so the spot
// should be bare. What stands there is Core's to read, as it sends the robot
// (protocol.TakesClear).
// PIN: TestToolChange_ItsLegClearsTheSpotItHoldsOn
func (t toolingChangeover) withCarryOuts(spots []spotChange, stopped func(spotChange) bool) toolingChangeover {
	holds := map[string]bool{}
	for _, stage := range t.stageAt {
		holds[stage] = true
	}
	source := func(c *processes.NodeClaim) string {
		if c == nil {
			return ""
		}
		return c.InboundSource
	}
	t.carryOut = map[string]string{}
	for _, ch := range spots {
		if holds[ch.spot] && !stopped(ch) {
			t.carryOut[ch.spot] = cmp.Or(source(ch.leaver), source(ch.keeper))
		}
	}
	return t
}

// incomingAt is the incoming claim that stands on position as its own node and
// keeps a spot, nil when there is none (a press's paired position, a claim with
// no spot). A press's positions are planned from synthesized claims, which keep
// no spot; the claim standing on the node is the one whose spare it is.
func (t toolingChangeover) incomingAt(position string) *processes.NodeClaim {
	if c := t.toByNode[position]; spotNode(c) != "" {
		return c
	}
	return nil
}

func (t toolingChangeover) active() bool { return len(t.presses) > 0 }

// toolingAt is the tool change at one position, as the planner reads it before
// it asks the swap type (planNodeActionIn). The zero value is no tool change.
type toolingAt struct {
	// marked: a leaving claim marks the position and does not keep its bin
	// there (planToolingChangeover's positions).
	marked bool
	// clears: an incoming claim refills the marking press (expandsPositions),
	// so the tool change's trip clears and refills the position.
	clears bool
	// roundTrip is the staging a carried-over bin waits at, "" for none.
	roundTrip string
	// held: the incoming carrier waits for Tooling done, at holdAt, "" for its
	// source (toolChangeHolds).
	held   bool
	holdAt string
	// incoming is the incoming claim standing on the position that keeps a
	// spot (incomingAt), nil for none.
	incoming *processes.NodeClaim
}

// at is the tool change's facts at position. Where two presses mark it, the
// last that refills it gives its trip.
func (t toolingChangeover) at(position string) toolingAt {
	var at toolingAt
	for _, p := range t.presses {
		if !slices.Contains(p.positions, position) {
			continue
		}
		at.marked = true
		if p.expandsPositions() {
			at.clears, at.roundTrip = true, p.roundTrip[position]
		}
	}
	at.holdAt, at.held = t.stageAt[position]
	at.incoming = t.incomingAt(position)
	return at
}

// planToolingChangeover reads the original claim lists, not the diffs (which
// earlier passes rewrote), and answers which positions hold their incoming
// material at staging. Its scope is the changeover's cell: the staging set is
// drawn from every incoming press-index claim, so a style on other nodes than
// the leaving one's (the disjoint shape) is held too.
// PIN: TestToolingAcrossDisjointNodes
func planToolingChangeover(fromClaims, toClaims []processes.NodeClaim) toolingChangeover {
	toByNode := make(map[string]*processes.NodeClaim, len(toClaims))
	for i := range toClaims {
		toByNode[toClaims[i].CoreNodeName] = &toClaims[i]
	}

	t := toolingChangeover{toByNode: toByNode}
	for i := range fromClaims {
		fc := &fromClaims[i]
		marked := domain.MarkedEvacNodes(fc)
		if len(marked) == 0 {
			continue
		}
		// Carry-over splits the marked positions three ways: a part the cell
		// keeps may need no clearing (keep_lineside: no leg here touches it)
		// or only to be out of the way (outbound_staging: the same bin walks
		// out and back); everything else, a changing part included, is cleared.
		var positions []string
		for _, position := range marked {
			switch domain.ClearanceTreatmentAtNode(fc, toByNode[fc.CoreNodeName], position) {
			case domain.ClearanceKeep:
				continue
			case domain.ClearanceRoundTrip:
				if t.roundTrip == nil {
					t.roundTrip = make(map[string]string)
				}
				t.roundTrip[position] = fc.OutboundStaging
			}
			positions = append(positions, position)
		}
		if len(positions) == 0 {
			continue // every marked position keeps its part; nothing to clear
		}
		t.presses = append(t.presses, toolingPress{
			from:      fc,
			to:        toByNode[fc.CoreNodeName],
			positions: positions,
			roundTrip: pressRoundTrips(t.roundTrip, positions),
		})
	}
	if !t.active() {
		return toolingChangeover{}
	}

	t.stageAt = toolChangeHolds(t.presses, fromClaims, toClaims)
	return t
}

// toolChangeStaging is where a marked cell's own node's incoming carrier waits
// for Tooling done: the incoming claim's inbound staging on the cell's node,
// else the marked claim's own; "" for neither, its source.
func toolChangeStaging(p toolingPress) string {
	if p.to != nil && p.to.InboundStaging != "" {
		return p.to.InboundStaging
	}
	return p.from.InboundStaging
}

// toolChangeHoldAt is where one marked position's incoming carrier waits for
// Tooling done in press p, the one answer for every swap type: the press's own
// node at the press's staging (toolChangeStaging); any other position at the
// spot picked for it (toolChangePick: the incoming claim standing on it as its
// own node, else the press's incoming claim, else the marking claim's
// changeover_paired_staging); else, when the incoming claim names a source,
// "" for the source, where the robot waits under the bin it fetches
// (heldAtSource); with none, as the press's own node.
// PIN: TestToolChange_ThePairedPositionWaitsAtItsPick
func toolChangeHoldAt(p toolingPress, position string, toByNode map[string]*processes.NodeClaim) string {
	if position == p.from.CoreNodeName {
		return p.staging
	}
	own := toByNode[position]
	for _, c := range []*processes.NodeClaim{own, p.to, p.from} {
		if pick := toolChangePick(c, position); pick != "" {
			return pick
		}
	}
	if own == nil {
		own = p.to
	}
	if heldAtSource(own) {
		return ""
	}
	return p.staging
}

// toolChangePick is the staging spot claim c picks for position in a tool
// change, "" for none: its inbound staging for its own node, and for its
// press's paired position the spot picked for it on the Tool change setting
// (changeover_paired_staging, read only on a type with a second position).
func toolChangePick(c *processes.NodeClaim, position string) string {
	switch {
	case c == nil || position == "":
		return ""
	case position == c.CoreNodeName:
		return c.InboundStaging
	case c.WorksSecondPosition() && position == c.PairedCoreNode:
		return c.ChangeoverPairedStaging
	}
	return ""
}

// heldAtSource reports whether an incoming claim's carrier can wait at its
// source for a tool change: the claim names one to wait at.
func heldAtSource(c *processes.NodeClaim) bool { return c != nil && c.InboundSource != "" }

// toolChangeHolds is the tool change's holds: the positions whose incoming
// carrier waits until Tooling done, mapped to where it waits (toolChangeHoldAt,
// "" for its source); presses get their staging set (toolChangeStaging). Every
// marked position of a refilled press is held (a press with no incoming claim
// on its node and no staging is a teardown: drops, nothing held), and every
// position the incoming style adds to the process, which no Ready press gates.
// An unmarked position an outgoing claim stands on is not held.
func toolChangeHolds(presses []toolingPress, fromClaims, toClaims []processes.NodeClaim) map[string]string {
	holds := map[string]string{}
	toByNode := make(map[string]*processes.NodeClaim, len(toClaims))
	for i := range toClaims {
		toByNode[toClaims[i].CoreNodeName] = &toClaims[i]
	}
	for i := range presses {
		presses[i].staging = toolChangeStaging(presses[i])
		if presses[i].staging == "" && !presses[i].expandsPositions() {
			continue
		}
		for _, position := range presses[i].positions {
			holds[position] = toolChangeHoldAt(presses[i], position, toByNode)
		}
	}
	occupied := outgoingPositions(fromClaims)
	for i := range toClaims {
		tc := &toClaims[i]
		for _, position := range tc.ToolChangePositions() {
			if occupied[position] {
				continue
			}
			// The spot the claim picks for the position (toolChangePick: its
			// inbound staging for its own node, its paired staging for its
			// press's back), else its source, toolChangeHoldAt's rule for a
			// position only the incoming style stands on. With neither a pick
			// nor a source, the paired position holds as the own node does.
			holds[position] = toolChangePick(tc, position)
			if holds[position] == "" && position != tc.CoreNodeName && !heldAtSource(tc) {
				holds[position] = tc.InboundStaging
			}
		}
	}
	return holds
}

// outgoingPositions is every position an outgoing claim stands on.
func outgoingPositions(fromClaims []processes.NodeClaim) map[string]bool {
	out := map[string]bool{}
	for i := range fromClaims {
		for _, position := range fromClaims[i].ToolChangePositions() {
			out[position] = true
		}
	}
	return out
}

// resolveToolingNodes makes sure every position the changeover acts on is a
// node this plan can name. materialize splits the callers: START, once it has
// decided (seatPlan), writes here and re-reads for real ids; a plan writes
// nothing and carries a missing position as an unsaved node. The writes: a
// derived seat it acts on reads as a position on no screen from here on
// (processes.PromoteNode), as the row a mint leaves always has; a position
// with no row at all (no derivation ran for its claims, or another process
// holds it) gets one through the seat door (processes.InsertSeat), and the seat
// repair is asked about it at once (askMadeSeats). A node this cannot resolve
// is a loud refusal, since its work would otherwise not happen.
// PIN: TestToolingFirstChangeoverGivesEveryPositionAnOrder, TestToolingFirstChangeoverPreviewsEveryPosition
// PIN: TestStart_TheSeatItTouchesReadsAsAPosition, TestSeatRepair_EveryDoorThatMakesASeatAsksForIt
func (e *Engine) resolveToolingNodes(processID int64, t toolingChangeover,
	participants []domain.ParticipantInput, nodes []processes.Node,
	materialize bool) ([]processes.Node, error) {

	positions := changeoverTouchedNodes(t, participants)
	if len(positions) == 0 {
		return nodes, nil
	}
	have := make(map[string]*processes.Node, len(nodes))
	for i := range nodes {
		have[nodes[i].CoreNodeName] = &nodes[i]
	}
	created := false
	for _, position := range positions {
		if n, ok := have[position]; ok {
			if materialize && n != nil && n.Derived {
				if err := processes.PromoteNode(e.db.DB, n.ID); err != nil {
					return nil, fmt.Errorf("cannot start changeover: node %s: %w", position, err)
				}
				created = true
			}
			continue
		}
		have[position] = nil
		if !materialize {
			nodes = append(nodes, processes.Node{
				ProcessID:    processID,
				CoreNodeName: position,
				Code:         position,
				Name:         position,
				Enabled:      true,
			})
			continue
		}
		id, err := processes.InsertSeat(e.db.DB, processID, position, false, false)
		if err != nil {
			return nil, fmt.Errorf("cannot start changeover: this changeover acts on node %s, "+
				"which this process does not have and which could not be created: %w", position, err)
		}
		processes.BumpNodeGeneration()
		e.askMadeSeats([]int64{id})
		created = true
	}
	if created {
		// Re-read rather than patch the slice: the ids have to be the real ones
		// or the node tasks below point at rows that do not exist.
		return e.db.ListProcessNodesByProcess(processID)
	}
	return nodes, nil
}

// expandsPositions reports whether this press's marked positions are refilled:
// an incoming claim stands on its own node. A press with none is a teardown:
// there is nothing to refill with, its positions are drops as the pipeline
// planned them, and nothing waits at staging for them.
func (p toolingPress) expandsPositions() bool { return p.to != nil }

// changeoverTouchedNodes is every node this changeover acts on, deduped: the
// participants the diffs produced (an Add PlanPressPositions synthesized has no
// mark and, on a disjoint changeover, no row), plus the marked nodes, added
// explicitly so each position the tool change clears has a node to plan its
// trip at, whatever the diffs did with it.
func changeoverTouchedNodes(t toolingChangeover, participants []domain.ParticipantInput) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(n string) {
		if n == "" || seen[n] {
			return
		}
		seen[n] = true
		out = append(out, n)
	}
	for _, p := range participants {
		add(p.CoreNodeName)
	}
	for _, press := range t.presses {
		for _, position := range press.positions {
			add(position)
		}
	}
	return out
}

// carryOutFirst gives the leg holding on a carryOut node a lift to make first:
// in front of the pickup of the leg's own incoming carrier, it takes what stands
// in the way off the node (TakesClear), so the hold that follows lands on an empty
// one. One leg per node (carried); a leg whose hold is elsewhere, or that is in
// error and never ordered, is left as it is.
// PIN: TestToolChange_ALeavingRowWithNoSourceStillHasItsSpotCleared, TestToolChange_ALegNotOrderedClearsNoSpot
func (t toolingChangeover) carryOutFirst(a *changeover.NodeAction, carried map[string]bool) {
	stage := t.stageAt[a.CoreNodeName]
	to, holds := t.carryOut[stage]
	if !holds || carried[stage] || a.Err != nil {
		return
	}
	for _, spec := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
		if spec == nil || spec.Complex == nil {
			continue
		}
		steps := spec.Complex.Steps
		last := lastSetDown(steps, a.CoreNodeName)
		pick := liftBefore(steps, last)
		if pick < 0 || !holdsAt(steps[pick:last], stage) {
			continue
		}
		spec.Complex.Steps = slices.Insert(slices.Clone(steps), pick,
			protocol.ComplexOrderStep{Action: protocol.ActionPickup, Node: stage, Takes: protocol.TakesClear},
			buildStep("dropoff", cmp.Or(to, steps[pick].Node)))
		carried[stage] = true
		return
	}
}

// lastSetDown is the index of the last step that sets a carrier down at node, -1
// for none.
func lastSetDown(steps []protocol.ComplexOrderStep, node string) int {
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Action == protocol.ActionDropoff && steps[i].Node == node {
			return i
		}
	}
	return -1
}

// liftBefore is the index of the last lift before step i, -1 for none.
func liftBefore(steps []protocol.ComplexOrderStep, i int) int {
	for i--; i >= 0; i-- {
		if steps[i].Action == protocol.ActionPickup {
			return i
		}
	}
	return -1
}

// holdsAt reports whether steps hold a carrier on node: a Tooling done wait
// there.
func holdsAt(steps []protocol.ComplexOrderStep, node string) bool {
	for _, s := range steps {
		if s.Action == protocol.ActionWait && s.Node == node && s.Purpose == string(release.PurposeToolingDone) {
			return true
		}
	}
	return false
}

// pressRoundTrips narrows the changeover-wide round-trip map to one press's
// positions, so the expansion does not have to reach back out to the changeover.
func pressRoundTrips(all map[string]string, positions []string) map[string]string {
	if len(all) == 0 {
		return nil
	}
	var out map[string]string
	for _, position := range positions {
		if staging, ok := all[position]; ok {
			if out == nil {
				out = make(map[string]string, len(positions))
			}
			out[position] = staging
		}
	}
	return out
}

// setCarryoverRoundTrip gives a carried-over position its trip
// (planClearingAction): the bin out to staging, held there through the setup,
// and back on the tooling-done release.
//
//	pickup(position) -> dropoff(staging) -> wait(staging) -> pickup(staging) -> dropoff(position)
//
// One robot makes the whole trip, and its wait is released with every inbound leg
// of the line. Its set-down at staging is a bare dropoff, not stagingDropoff: Core
// neither checks nor holds the spot for it. The lift back names its part, the
// claim's source as where to fetch one (ElseFrom) and the claim's kept spot: Core
// sends the robot there where the position holds no bin to carry out.
// PIN: TestCarryover_TheTripBackNamesWhereToFetch
func setCarryoverRoundTrip(a *changeover.NodeAction, staging string, from, to *processes.NodeClaim) {
	position := a.CoreNodeName
	back := liftOrFetch(staging, nil, to)
	back.Takes, back.PayloadCode, back.SpareNode = protocol.TakesOwn, to.PayloadCode, spotNode(to)
	steps := []protocol.ComplexOrderStep{
		takeOld(position),
		{Action: protocol.ActionDropoff, Node: staging},
		stationWait(staging, release.PurposeToolingDone),
		back,
		{Action: protocol.ActionDropoff, Node: position},
	}
	a.SupplyOrder = complexSpecWithPayload(position, position, steps, true, from.PayloadCode)
	// It lifts at START too, so a live light curtain holds it as it holds the
	// clearing leg. Its count is not locked there: the bin that leaves is the
	// bin that comes back, its count carrying on.
	a.SupplyOrder.Complex.CurtainWaits = true
	a.LogTag = "carryover_outbound_staging"
}

// holdIncoming is the tool change's hold on an action that is not its trip: a
// position the new style adds, or one a press torn down beside it holds
// (toolChangeHolds). The leg that sets the incoming carrier down waits for
// Tooling done at holdAt.
func (at toolingAt) holdIncoming(a *changeover.NodeAction) {
	if at.held {
		holdInbound(a, at.holdAt, spotNode(at.incoming))
	}
}

// holdInbound makes the leg that delivers to this position wait at `staging`
// first. The bin is HELD, not parked: the robot keeps it on the deck there and
// moves in on release, so this is a wait step and not a dropoff/pickup pair.
//
// An Add's supply order is a plain retrieve, which has no steps to hold: it
// becomes the equivalent complex order so the changeover's release can reach
// it, its fetch wanting what the retrieve wanted and naming spare, the incoming
// claim's kept spot ("" for none), as every fetch of the line does (refillPickup).
// PIN: TestRefill_AProduceChangeoverAsksForAnEmptyWithOrWithoutASource
func holdInbound(a *changeover.NodeAction, staging, spare string) {
	if a.SupplyOrder != nil && a.SupplyOrder.Retrieve != nil {
		r := a.SupplyOrder.Retrieve
		fetch := protocol.ComplexOrderStep{Action: protocol.ActionPickup, Takes: protocol.TakesNew,
			Node: r.SourceNode, Empty: r.RetrieveEmpty, SpareNode: spare}
		steps := []protocol.ComplexOrderStep{
			fetch,
			stationWait(staging, release.PurposeToolingDone),
			{Action: protocol.ActionDropoff, Node: r.DeliveryNode},
		}
		if staging == "" {
			// Held at its source (toolChangeHoldAt): the robot waits under the
			// bin where it sits and lifts it on the release, the No-staging
			// shape (a wait, then the pickup at the same node).
			steps = []protocol.ComplexOrderStep{
				stationWait(r.SourceNode, release.PurposeToolingDone),
				fetch,
				{Action: protocol.ActionDropoff, Node: r.DeliveryNode},
			}
		}
		a.SupplyOrder = complexSpecWithPayload(
			r.DeliveryNode, a.CoreNodeName, steps, r.AutoConfirm, r.PayloadCode)
		return
	}
	holdComplexInbound(a.SupplyOrder, a.CoreNodeName, staging, spare)
	holdComplexInbound(a.EvacOrder, a.CoreNodeName, staging, spare)
}

// holdComplexInbound makes a leg the swap builders made wait for Tooling done:
// immediately before the last set-down at this position, the one that sets the
// new bin down on it, or, held at its source (staging blank), in front of the
// lift of that bin, at that lift's node. A wait already there (a Ready, the
// release of another decision) is never overwritten: the hold goes after it. A
// leg whose builder named no kept spot, a press position's (incomingAt), has
// its fetch name spare. The builders write no Tooling done wait, so a leg is
// held once.
// PIN: TestToolChange_TheTable, TestToolChange_AHeldPositionsFetchNamesItsSpot
func holdComplexInbound(spec *changeover.OrderSpec, node, staging, spare string) {
	if spec == nil || spec.Complex == nil {
		return
	}
	steps := slices.Clone(spec.Complex.Steps)
	at := lastSetDown(steps, node)
	pick := liftBefore(steps, at)
	if at < 0 || (staging == "" && (pick < 0 || steps[pick].Node == "")) {
		return // this leg brings the position nothing, or waits nowhere
	}
	if pick >= 0 && spare != "" && !slices.ContainsFunc(steps, func(s protocol.ComplexOrderStep) bool { return s.SpareNode != "" }) {
		steps[pick].SpareNode = spare
	}
	if staging == "" {
		at, staging = pick, steps[pick].Node
	}
	spec.Complex.Steps = slices.Insert(steps, at, stationWait(staging, release.PurposeToolingDone))
}
