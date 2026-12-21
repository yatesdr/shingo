package engine

import (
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
	// decided is each line node's incoming claim as the changeover's legs
	// decided it (legDiffs: with its kept spot where the spare standing there
	// is the leg's to take, without it where it is not), and carryOut each
	// hold node whose spare a leaving style kept there and the changeover sends
	// back (spotReturns): the leg holding there carries it out first, and START
	// orders no return for it (notCarried). Both set by withSpots from the
	// spot reads START and the preview make; nil, the tool change reads its
	// own claims and carries nothing.
	decided  map[string]*processes.NodeClaim
	carryOut map[string]spotChange
	// toByNode is each incoming claim by the line node it stands on as its own
	// (planToolingChangeover), for withSpots.
	toByNode map[string]*processes.NodeClaim
}

// withSpots is t with the changeover's spot decisions, for every swap type:
// each entering claim that keeps a spot, decided from the spot reads as REQUEST
// and every changeover leg decide it (requestClaim, as legDiffs asks it), so the
// tool change takes the entering style's kept spare as the incoming bin where
// the spare is right; and each leaving style's spare on a hold node the
// changeover sends back (returns, spotReturns), carried out by the leg holding
// there before its hold. It decides from the claims, not the plan's diffs: a
// press's positions are synthesized with no spot, and the claim that stands on
// the node is the one whose spare it is.
func (t toolingChangeover) withSpots(reads map[string]spotRead, returns []spotChange) toolingChangeover {
	if !t.active() {
		return t
	}
	t.decided = map[string]*processes.NodeClaim{}
	for node, c := range t.toByNode {
		if spot := spotNode(c); spot != "" {
			t.decided[node], _ = requestClaim(c, spotAtRequest{read: reads[spot]})
		}
	}
	holds := map[string]bool{}
	for _, stage := range t.stageAt {
		if stage != "" {
			holds[stage] = true
		}
	}
	t.carryOut = map[string]spotChange{}
	for _, ch := range returns {
		if holds[ch.spot] && ch.leaver != nil && ch.leaver.InboundSource != "" {
			t.carryOut[ch.spot] = ch
		}
	}
	return t
}

// spotsAndReturns is withSpots and the returns START still orders itself
// (notCarried), for START, which orders both.
func (t toolingChangeover) spotsAndReturns(reads map[string]spotRead, returns []spotChange) (toolingChangeover, []spotChange) {
	t = t.withSpots(reads, returns)
	return t, t.notCarried(returns)
}

// notCarried is the returns START orders itself: every one but those a tool
// change's leg carries out (carryOut).
func (t toolingChangeover) notCarried(returns []spotChange) []spotChange {
	var out []spotChange
	for _, ch := range returns {
		if _, carried := t.carryOut[ch.spot]; !carried {
			out = append(out, ch)
		}
	}
	return out
}

// incomingAt is the decided incoming claim that stands on position as its own
// node and keeps a spot, nil when there is none (a press's paired position, a
// claim with no spot, or no spot decisions made).
func (t toolingChangeover) incomingAt(position string) *processes.NodeClaim {
	return t.decided[position]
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
	// incoming is the decided incoming claim standing on the position
	// (incomingAt), nil for none.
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

// carryOutFirst gives the leg holding on a carryOut node the leaving style's
// spare to take out first: in front of the pickup that lifts the leg's own
// incoming carrier, it lifts the spare off the node (spotPickup of the claim
// that kept it) and sets it down at that claim's inbound source, a place the
// leg names, not one Core chooses as for START's take-home, so the hold that
// follows lands on an empty node. One leg per node (carried); a leg whose hold is elsewhere is left
// as it is.
func (t toolingChangeover) carryOutFirst(a *changeover.NodeAction, carried map[string]bool) {
	stage := t.stageAt[a.CoreNodeName]
	ch, ok := t.carryOut[stage]
	if stage == "" || !ok || carried[stage] {
		return
	}
	for _, spec := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
		if spec == nil || spec.Complex == nil {
			continue
		}
		steps := spec.Complex.Steps
		last, pick := -1, -1
		for i := range steps {
			if steps[i].Action == protocol.ActionDropoff && steps[i].Node == a.CoreNodeName {
				last = i
			}
		}
		for i := last - 1; i >= 0; i-- {
			if steps[i].Action == protocol.ActionPickup {
				pick = i
				break
			}
		}
		if pick < 0 || !holdsAt(steps[pick:last], stage) {
			continue
		}
		out := make([]protocol.ComplexOrderStep, 0, len(steps)+2)
		out = append(out, steps[:pick]...)
		out = append(out, spotPickup(ch.leaver), buildStep("dropoff", ch.leaver.InboundSource))
		out = append(out, steps[pick:]...)
		spec.Complex.Steps = out
		carried[stage] = true
		return
	}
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

// holdSpareInbound is holdInbound for an Add held on its own claim's kept spot:
// the spare standing there is its incoming bin (the tool change uses the
// entering style's kept spare), so the leg lifts it there and holds it there
// until Tooling done, then sets it down; no second carrier comes to the spot.
// The keeper orders the next spare once the leg has moved it to the line
// (legHoldsOnSpot).
func holdSpareInbound(a *changeover.NodeAction, c *processes.NodeClaim) {
	spot := spotNode(c)
	steps := []protocol.ComplexOrderStep{
		spotPickup(c),
		stationWait(spot, release.PurposeToolingDone),
		{Action: protocol.ActionDropoff, Node: a.CoreNodeName},
	}
	delivery, autoConfirm, payload := a.CoreNodeName, false, c.PayloadCode
	if a.SupplyOrder != nil && a.SupplyOrder.Retrieve != nil {
		r := a.SupplyOrder.Retrieve
		delivery, autoConfirm, payload = r.DeliveryNode, r.AutoConfirm, r.PayloadCode
	}
	a.SupplyOrder = complexSpecWithPayload(delivery, a.CoreNodeName, steps, autoConfirm, payload)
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
// (planClearingAction): the same bin, naming payload, out to staging, held there
// through the setup, and back on the tooling-done release.
//
//	pickup(position) -> dropoff(staging) -> wait(staging) -> pickup(staging) -> dropoff(position)
//
// One robot makes the whole trip: no outbound, no refill, no second order. The
// wait is a station wait at the staging spot, on the same release as every
// inbound leg of the press. Its set-down at staging is a bare dropoff, not
// stagingDropoff: Core neither checks nor holds the spot for it.
func setCarryoverRoundTrip(a *changeover.NodeAction, staging, payload string) {
	position := a.CoreNodeName
	steps := []protocol.ComplexOrderStep{
		{Action: protocol.ActionPickup, Node: position},
		{Action: protocol.ActionDropoff, Node: staging},
		stationWait(staging, release.PurposeToolingDone),
		{Action: protocol.ActionPickup, Node: staging},
		{Action: protocol.ActionDropoff, Node: position},
	}
	a.SupplyOrder = complexSpecWithPayload(position, position, steps, true, payload)
	// It lifts at START too, so a live light curtain holds it as it holds the
	// clearing leg. Its count is not locked there: the bin that leaves is the
	// bin that comes back, its count carrying on.
	a.SupplyOrder.Complex.CurtainWaits = true
	a.LogTag = "carryover_outbound_staging"
}

// holdIncoming is the tool change's hold on an action that is not its trip: a
// position the new style adds, or one a press torn down beside it holds
// (toolChangeHolds). The leg that sets the incoming carrier down waits for
// Tooling done at holdAt, holding the spare it lifted where holdAt is the
// incoming claim's own kept spot (holdSpareInbound).
func (at toolingAt) holdIncoming(a *changeover.NodeAction) {
	switch {
	case !at.held:
	case at.holdAt != "" && at.incoming != nil && spotNode(at.incoming) == at.holdAt:
		holdSpareInbound(a, at.incoming)
	default:
		holdInbound(a, at.holdAt)
	}
}

// holdInbound makes the leg that delivers to this position wait at `staging` first.
//
// The bin is HELD, not parked: the robot keeps it on the deck at the staging
// node and moves in on release, so the release is a short move rather than a
// full fetch. That is why this is a wait step and not a dropoff/pickup pair.
//
// An Add's supply order is a plain retrieve, which has no steps to insert into
// and no way to express a hold — a retrieve's StagingNode is a record, not a
// gate. It becomes the equivalent complex order so the changeover's release can
// reach it.
func holdInbound(a *changeover.NodeAction, staging string) {
	if a.SupplyOrder != nil && a.SupplyOrder.Retrieve != nil {
		r := a.SupplyOrder.Retrieve
		steps := []protocol.ComplexOrderStep{
			{Action: protocol.ActionPickup, Node: r.SourceNode},
			stationWait(staging, release.PurposeToolingDone),
			{Action: protocol.ActionDropoff, Node: r.DeliveryNode},
		}
		if staging == "" {
			// Held at its source (toolChangeHoldAt): the robot waits under the
			// bin where it sits and lifts it on the release, the No-staging
			// shape (a wait, then the pickup at the same node).
			steps = []protocol.ComplexOrderStep{
				stationWait(r.SourceNode, release.PurposeToolingDone),
				{Action: protocol.ActionPickup, Node: r.SourceNode},
				{Action: protocol.ActionDropoff, Node: r.DeliveryNode},
			}
		}
		if r.RetrieveEmpty && r.SourceNode != "" {
			markInboundEmpty(steps, r.SourceNode, "")
		}
		a.SupplyOrder = complexSpecWithPayload(
			r.DeliveryNode, a.CoreNodeName, steps, r.AutoConfirm, r.PayloadCode)
		return
	}
	holdComplexInbound(a.SupplyOrder, a.CoreNodeName, staging)
	holdComplexInbound(a.EvacOrder, a.CoreNodeName, staging)
}

// holdComplexAtSource is holdComplexInbound for a position held at its source
// (toolChangeHoldAt): the wait goes in front of the pickup that lifts the
// carrier the leg then sets down at step last, at that pickup's node, so the
// robot waits under the bin where it sits and lifts it on the release.
func holdComplexAtSource(spec *changeover.OrderSpec, last int) {
	steps := spec.Complex.Steps
	pick := -1
	for i := last - 1; i >= 0; i-- {
		if steps[i].Action == protocol.ActionPickup {
			pick = i
			break
		}
	}
	if pick < 0 || steps[pick].Node == "" {
		return
	}
	out := make([]protocol.ComplexOrderStep, 0, len(steps)+1)
	out = append(out, steps[:pick]...)
	out = append(out, stationWait(steps[pick].Node, release.PurposeToolingDone))
	out = append(out, steps[pick:]...)
	spec.Complex.Steps = out
}

// holdComplexInbound inserts the staging wait immediately before the LAST
// dropoff at this position — the step that actually sets the new bin down on it.
// A wait already there (a Ready, the release of another decision) is never
// overwritten: the hold is inserted after it. It holds a leg the swap builders
// made, which writes no Tooling done wait (TestToolChange_TheTable), once.
func holdComplexInbound(spec *changeover.OrderSpec, node, staging string) {
	if spec == nil || spec.Complex == nil {
		return
	}
	steps := spec.Complex.Steps
	last := -1
	for i := range steps {
		if steps[i].Action == protocol.ActionDropoff && steps[i].Node == node {
			last = i
		}
	}
	if last < 0 {
		return // this leg does not deliver to the position; nothing inbound to hold
	}
	if staging == "" {
		holdComplexAtSource(spec, last)
		return
	}
	out := make([]protocol.ComplexOrderStep, 0, len(steps)+1)
	out = append(out, steps[:last]...)
	out = append(out, stationWait(staging, release.PurposeToolingDone))
	out = append(out, steps[last:]...)
	spec.Complex.Steps = out
}
