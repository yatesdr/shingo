package engine

import (
	"fmt"
	"slices"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	"shingoedge/release"
	"shingoedge/store/processes"
)

// ── TOOLING IS A DECORATOR, NOT A COMPETITOR ────────────────────────────────
//
// A press whose outgoing claim marks positions is going down for a tool change.
// The rule the floor gave us is one sentence: the marked positions are cleared, the
// new material waits at inbound staging, the operator does the tool change and
// marks it done, and the material moves in.
//
// ── SHINGO DOES NOT TOUCH TOOLING, AND THERE IS NO BAY ──────────────────────
//
// The tool change is human work done at the asset. What shingo owes it is FLOOR
// SPACE and TIMING: get the material off the marked positions quickly so the people
// have room to set up the next run, and hold the incoming material out of the
// cell until they say they are done, rather than delivering it to line nodes a
// human is standing in. Some cells change over without evacuating anything at
// all, because their tool change happens internally.
//
// So CLEARANCE IS NORMAL ROUTING. A marked position's bin goes wherever that cell's
// bins ordinarily go — its unloader, its buffer, its market: the outgoing
// claim's outbound, where Core sends the carrier by what it holds as it does any
// carrier lifted off a line — and this pass leaves that leg alone. There is no
// destination of the tool change's own: one existed (an override, and before it
// a "tooling bay" with one slot, where the second bin of a two-position press
// had nowhere to go and robots dwelt holding bins nothing would take away), and
// it was a second place to answer where a carrier goes.
//
// WHY THIS IS A PASS OVER THE FINISHED PLAN AND NOT A FIFTH FAN-OUT.
//
// It used to be a fan-out — FanOutStagedToolingEvacuation — sitting in the diff
// pipeline beside the bin-type fan-out (now PlanPressPositions), and the two competed. The
// bin-type pass ran first and rewrote the diff's SwapMode to press_position;
// the tooling pass's predicate required two_robot_press_index; so on a press
// that was BOTH marked and changing bin type, tooling silently did nothing.
// Marked positions were never cleared and new material drove into a cell with a
// human in it. No error, no advisory. That is N1, proven on the sim
// 2026-08-24, and the shape it broke is the common one: a press changing
// carrier type is a press changing tooling.
//
// Precedence between passes is the disease. This pass has no precedence to get
// wrong: it runs LAST, it reads the ORIGINAL claims rather than whatever an
// earlier pass rewrote, and it edits legs the pipeline already produced. There
// is no changeover shape it can miss, because it never has to recognise one.
//
// ── A MARKED PRESS NEVER INDEXES ────────────────────────────────────────────
//
// The whole-cell same-bin-type builder (swap.pressIndex)
// evacuates ONLY the front position and then INDEXES the paired bin forward
// onto it. That index motion is exactly what a tool change forbids. So the diff
// pipeline splits a marked press position by position, as it splits a press
// changing carrier type (shouldFanOutPressIndex), each position's situation
// its own (domain.ChangeoverSituation): this pass then replaces the marked
// positions' legs and leaves every unmarked position its ordinary per-position
// changeover. It creates no node of its own; the marks only choose which
// planned legs are the tool change's.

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
	// incoming is the incoming claim on one position as the changeover's legs
	// decided it (toolingChangeover.decided), set per position by the
	// decorator: its kept spot stays where the spare is the leg's to take
	// (legDiffs). Nil: the leg reads to, synthesized for a press position.
	incoming *processes.NodeClaim
}

// toolingChangeover is the tooling decoration for ONE changeover. The zero
// value is "not a tooling changeover" and decorates nothing.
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

// withSpots is t with the changeover's spot decisions (owner, third answers D
// and fifth answers rule 1: his 2026-10-16 rule for every swap type): each
// incoming claim that keeps a spot, decided from the spot reads as REQUEST and
// every changeover leg decide it (requestClaim, as legDiffs asks it), so the
// tool change takes the entering style's kept spare as the incoming bin where
// the spare is right; and each leaving style's spare on a hold node the
// changeover sends back (returns, spotReturns), carried out by the leg holding
// there before its hold. Decided from the claims rather than the plan's
// diffs: a press's positions are synthesized for the plan with no spot
// (domain.SynthesizePositionClaim), and the claim that stands on the node is
// the one whose spare it is.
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

// planToolingChangeover reads the ORIGINAL claim lists — not the diffs — and
// answers two questions: which positions have their clearance redirected by an
// override, and which positions hold their incoming material at staging.
//
// Reading the originals is the whole point. The diffs are what the earlier
// passes rewrote, and the field the old predicate keyed on (SwapMode) is one of
// the fields they rewrite.
//
// SCOPE IS THE CHANGEOVER, which is the cell. A changeover belongs to one
// process; if that process's outgoing style marks positions, the cell is down. The
// staging set is therefore drawn from every INCOMING press-index claim, which
// is what makes the disjoint-node shape work at all: when style 1 runs on
// PLN_001-002 and style 2 on PLN_005-006, nothing pairs the two sides, and the
// only honest reading of "the press" is the cell they both belong to.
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
		// CARRY-OVER SPLITS THE MARKED POSITIONS THREE WAYS. A position whose part the
		// cell keeps may not need clearing at all (keep_lineside — it never
		// appears below, so nothing in this pass touches its leg or builds one)
		// or may only need to be out of the way (outbound_staging — the same
		// bin walks out and comes back). Everything else is cleared, which
		// includes every position whose part is changing: the disposition is about
		// a bin the cell keeps and there is no such bin there.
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
			continue // every marked position keeps its part; nothing to decorate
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

// toolChangeStaging is where a marked cell's incoming carrier waits for
// Tooling done: the incoming claim's inbound staging on the cell's node, else
// the marked claim's own, which the save requires of a claim with marks.
func toolChangeStaging(p toolingPress) string {
	if p.to != nil && p.to.InboundStaging != "" {
		return p.to.InboundStaging
	}
	return p.from.InboundStaging
}

// toolChangeHoldAt is where one marked position's incoming carrier waits for
// Tooling done, in press p: the staging spot picked for the position, or ""
// for its source, where the robot waits under the bin it fetches on the
// release (owner, fifth answers, 2026-11-28, rules 1 and 2: the No-staging
// rule, and the picker). It is the one answer for a marked position, every
// swap type.
//
//   - The press's own node holds at the press's staging (toolChangeStaging),
//     as before: its pick is the inbound staging.
//   - Any other position holds at the spot picked for it (toolChangePick): by
//     the incoming claim that stands on it as its own node (its inbound
//     staging: an Index Swap leaving into a two-position Sequential A/B holds
//     each position at its own entering claim's staging, the older bug of the
//     fifth answers), else by the press's incoming claim, else by the marking
//     claim (an Index Swap's paired position's changeover_paired_staging, read
//     in the order the own node's inbound staging is).
//   - Else nothing is picked for it, so its carrier waits at its source
//     (heldAtSource), when the incoming claim names one; with none it holds as
//     the press's own node.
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
// carrier waits at staging until the operator's Tooling done, mapped to that
// staging. presses get their staging set (toolChangeStaging).
//
//   - Every marked position: it is cleared at START and filled after Tooling
//     done.
//   - Every position the incoming style ADDS to the process, a node no
//     outgoing claim stands on (the disjoint shape: a press that moved). It is
//     filled during the tool change with no Ready press to gate it, so it
//     waits at its incoming claim's staging when that claim names one.
//
// An unmarked position an outgoing claim stands on is NOT held: it gets its
// ordinary changeover and its ordinary Ready press.
func toolChangeHolds(presses []toolingPress, fromClaims, toClaims []processes.NodeClaim) map[string]string {
	holds := map[string]string{}
	toByNode := make(map[string]*processes.NodeClaim, len(toClaims))
	for i := range toClaims {
		toByNode[toClaims[i].CoreNodeName] = &toClaims[i]
	}
	for i := range presses {
		presses[i].staging = toolChangeStaging(presses[i])
		if presses[i].staging == "" {
			continue
		}
		for _, position := range presses[i].positions {
			holds[position] = toolChangeHoldAt(presses[i], position, toByNode)
		}
	}
	occupied := outgoingPositions(fromClaims)
	for i := range toClaims {
		tc := &toClaims[i]
		if tc.InboundStaging == "" {
			continue
		}
		for _, position := range tc.ToolChangePositions() {
			if occupied[position] {
				continue
			}
			// The claim's own node holds at its inbound staging; its paired
			// position has no spot of its own and waits at its source
			// (toolChangeHoldAt's rule, for a position only the incoming style
			// stands on).
			holds[position] = tc.InboundStaging
			if position != tc.CoreNodeName && heldAtSource(tc) {
				holds[position] = ""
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

// resolveToolingNodes makes sure every marked position is a node this plan can
// name, and it is the fix for N1-a.
//
// A marked position owns no claim row, so nothing had ever created its
// process_nodes row except ChangeoverService.Create — which runs after the plan
// is built. The first changeover of a press therefore planned around a position
// that did not exist yet, and the second one worked because the first had left
// the row behind.
//
// materialize splits the two callers. Start writes the rows here, BEFORE
// planning, and re-reads so the ids are real. Preview must not write, so it
// carries the same positions as unsaved nodes and shows the operator the work the
// changeover will actually do.
//
// The refusal is LOUD, and deliberately so: a node this cannot resolve is a node
// whose work silently does not happen, and the silent version of that sentence
// is the whole reason N1 existed.
func (e *Engine) resolveToolingNodes(processID int64, t toolingChangeover,
	participants []domain.ParticipantInput, nodes []processes.Node,
	materialize bool) ([]processes.Node, error) {

	positions := changeoverTouchedNodes(t, participants)
	if len(positions) == 0 {
		return nodes, nil
	}
	have := make(map[string]bool, len(nodes))
	for i := range nodes {
		have[nodes[i].CoreNodeName] = true
	}
	created := false
	for _, position := range positions {
		if have[position] {
			continue
		}
		have[position] = true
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
		if _, err := e.db.CreateProcessNode(processes.NodeInput{
			ProcessID:    processID,
			CoreNodeName: position,
			Code:         position,
			Name:         position,
			Enabled:      true,
		}); err != nil {
			return nil, fmt.Errorf("cannot start changeover: this changeover acts on node %s, "+
				"which this process does not have and which could not be created: %w", position, err)
		}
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
// PARTICIPANTS the diffs produced, plus the marked nodes.
//
// BOTH HALVES, AND THE SECOND ONE WAS FOUND THE HARD WAY. Scoping this to the
// marked nodes fixed the paired node and left the Adds exactly where they were:
// an Add exists because PlanPressPositions synthesized it, so no mark names it,
// and on a disjoint changeover its node has no row either. It got a task, no
// order, and blocked the cutover — the same defect as N1-a, one branch over,
// caught by the spot-check that was meant to confirm the fix.
//
// The marks are still added explicitly rather than trusted to appear among the
// participants: a marked node is a node this pass may expand an action for
// whatever the diffs did with it.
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

// refuseToolingChangeoverWithoutStaging is START's backstop for the save's rule
// that a claim with marks names inbound staging: a tool change holds the
// incoming carriers there (toolChangeHolds), so every hold has to say where.
// Scoped by the marks, never by the mode: a changeover with no marks is none of
// its business, and in one with marks it names the marked cells whose refill
// has no staging (the incoming claim on the node names none, and nor does the
// marked claim, a row saved before the rule) and every incoming claim that adds
// a node to the process with none.
//
// Named fields, named cells. "changeover requires inbound staging" sends an
// engineer to the wrong page on a line with six presses.
func refuseToolingChangeoverWithoutStaging(fromClaims, toClaims []processes.NodeClaim) error {
	t := planToolingChangeover(fromClaims, toClaims)
	if !t.active() {
		return nil
	}
	var marked, missing []string
	for _, p := range t.presses {
		marked = append(marked, p.from.CoreNodeName)
		if p.expandsPositions() && p.staging == "" {
			missing = append(missing, p.from.CoreNodeName)
		}
	}
	occupied := outgoingPositions(fromClaims)
	for i := range toClaims {
		tc := &toClaims[i]
		if tc.InboundStaging != "" {
			continue
		}
		for _, position := range tc.ToolChangePositions() {
			if !occupied[position] {
				missing = append(missing, tc.CoreNodeName)
				break
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("cannot start changeover: %s marks positions for a tool change, which holds the incoming "+
		"carriers at inbound staging until Tooling done — set inbound staging on the claim for %s",
		strings.Join(marked, ", "), strings.Join(missing, ", "))
}

// applyToolingChangeover is the decorator. It runs LAST, over the finished
// plan, in which the diff pipeline has already planned a marked press position
// by position (shouldFanOutPressIndex) and every other marked cell node by
// node. It makes two edits:
//
//   - every MARKED position whose action lifts the old carrier and brings the
//     new one is given the tool change's leg instead (toolingPositionAction):
//     lift at START, take it out to the outgoing claim's outbound, fetch the
//     replacement, hold it at staging until Tooling done, set it down. A
//     carried-over part whose cell chose outbound_staging walks out and back
//     instead (setCarryoverRoundTrip);
//   - every leg that delivers to a held position (toolChangeHolds) gains a wait
//     at its staging, so the carrier stays out of the cell until the operator
//     releases it.
//
// A marked position the incoming style does not use is a drop, and it is
// cleared at START like the clearing leg (clearDropAtStart), whether the press
// is refilled elsewhere or torn down.
//
// An unmarked position keeps the action the pipeline planned: its ordinary
// changeover, released by its own Ready press. An unmarked drop still waits
// for its Ready.
func applyToolingChangeover(p changeover.Plan, nodes []processes.Node, t toolingChangeover, fallbackAutoConfirm bool) changeover.Plan {
	if !t.active() {
		return p
	}
	cleared := map[string]toolingPress{}
	marked := map[string]bool{}
	for _, press := range t.presses {
		for _, position := range press.positions {
			marked[position] = true
		}
		if !press.expandsPositions() {
			continue // a teardown: nothing comes back, its drops stand as planned
		}
		for _, position := range press.positions {
			cleared[position] = press
		}
	}
	actions := append([]changeover.NodeAction(nil), p.Actions...)
	carried := map[string]bool{}
	for i := range actions {
		a := &actions[i]
		if press, ok := cleared[a.CoreNodeName]; ok && liftsAndRefills(a) {
			if node := findNodeByCoreName(nodes, a.CoreNodeName); node != nil {
				// Each position's leg holds where that position holds
				// (toolChangeHoldAt), not where the press's own node does, and
				// takes the incoming claim as its leg was decided (withSpots):
				// the entering style's kept spare is the incoming bin where the
				// spare is right.
				if stage, ok := t.stageAt[a.CoreNodeName]; ok {
					press.staging = stage
				}
				press.incoming = t.incomingAt(a.CoreNodeName)
				*a = toolingPositionAction(press, a.CoreNodeName, node)
				if staging := press.roundTrip[a.CoreNodeName]; staging != "" {
					setCarryoverRoundTrip(a, staging)
				}
				t.carryOutFirst(a, carried)
			}
			continue
		}
		if marked[a.CoreNodeName] && a.Situation == string(SituationDrop) {
			clearDropAtStart(a)
		}
		if stage, ok := t.stageAt[a.CoreNodeName]; ok {
			if c := t.incomingAt(a.CoreNodeName); stage != "" && c != nil && spotNode(c) == stage {
				holdSpareInbound(a, c)
			} else {
				holdInbound(a, stage, fallbackAutoConfirm)
			}
			t.carryOutFirst(a, carried)
		}
	}
	return changeover.Plan{Actions: actions}
}

// carryOutFirst gives the leg holding on a carryOut node the leaving style's
// spare to take out first: in front of the pickup that lifts the leg's own
// incoming carrier, it lifts the spare off the node (spotPickup of the claim
// that kept it) and sets it down where START's return would have taken it
// (spotChange.returnTo's inbound source), so the hold that follows lands on an
// empty node (owner, third and fifth answers: "a spare of the leaving style is
// moved out first"). One leg per node (carried); a leg whose hold is elsewhere
// is left as it is.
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
// the spare standing there is its incoming bin (owner, third answers D: the
// tool change uses the entering style's kept spare), so the leg lifts it there
// and holds it there until Tooling done, then sets it down; no second carrier
// comes to the spot. The keeper orders the next spare once the leg has moved
// it to the line (legHoldsOnSpot).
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

// liftsAndRefills reports whether the pipeline planned this node as a carrier
// out and a carrier in: a swap or an evacuation. An Add only brings one (it is
// held, never cleared), a Drop only takes one away, and an errored action is
// left to report its error.
func liftsAndRefills(a *changeover.NodeAction) bool {
	if a.Err != nil {
		return false
	}
	return a.Situation == string(SituationSwap) || a.Situation == string(SituationEvacuate)
}

// toolingPositionAction is ONE marked position's clearance: one robot lifts the bin off
// the position, takes it wherever this cell's bins go (or to the override, if the
// cell named one), fetches the replacement, holds it at staging until the
// operator marks the change done, and sets it down on the position.
//
// This is the shape the sim proved on the floor (2026-08-24), and it is now
// produced HERE rather than by a builder a separate predicate selected.
func toolingPositionAction(press toolingPress, position string, node *processes.Node) changeover.NodeAction {
	// A press position has no claim of its own: it is synthesized from the
	// press's, as the per-position fan-out does. Any other mode marks its own
	// node, whose claims are the leg's as they stand (a keep-staged incoming
	// claim keeps the spot its refill lifts from).
	fromPosition, toPosition := press.from, press.to
	if press.from.WorksSecondPosition() {
		fromPosition = domain.SynthesizePositionClaim(press.from, position)
		toPosition = domain.SynthesizePositionClaim(press.to, position)
	}
	// The incoming claim standing on the position, as its leg was decided
	// (withSpots), keeps its kept spot where the spare is the leg's to take:
	// the tool change's incoming bin is then that spare.
	if press.incoming != nil {
		toPosition = press.incoming
	}

	// The replacement leg is a fresh EMPTY carrier for a produce position, and
	// names the incoming style when the carrier type changes — refillPickup owns
	// both, inside buildToolingEvacSteps.
	steps := buildToolingEvacSteps(position, press.from.OutboundDestination, fromPosition, toPosition, press.staging)
	// The order OPENS by lifting the old bin off the position, so it carries the
	// from-style payload; without it the pickup filters for the new payload and
	// finds no bin (the ALN_001 shape).
	supply := complexSpecWithPayload(position, position, steps, true, fromPosition.PayloadCode)
	// THE LIFT GOES AT START, with no Ready press in front of it, so START
	// does what that press does elsewhere: a position behind a live light
	// curtain gets its curtain wait before the lift (CurtainWaits, S7), and the
	// departing produce count is locked when the leg is created
	// (ClearsAtStart; the applier's lockClearingCount).
	supply.Complex.CurtainWaits = true
	return changeover.NodeAction{
		NodeID:        node.ID,
		NodeName:      node.Name,
		CoreNodeName:  position,
		Situation:     string(SituationEvacuate),
		SupplyOrder:   supply,
		NextState:     domain.NodeTaskStagingRequested,
		LogTag:        "evacuate_staged_position",
		ClearsAtStart: true,
	}
}

// clearDropAtStart is a marked drop's clearance: the position leaves the
// style, so nothing comes back, and its lift goes at START as the clearing
// leg's does. The Ready wait in front of the lift goes; START does what that
// press does elsewhere, as for the clearing leg: a live light curtain holds
// the lift (CurtainWaits) and the departing produce count is locked when the
// leg is created (ClearsAtStart, on the drop's evac leg).
func clearDropAtStart(a *changeover.NodeAction) {
	if a.Err != nil || a.EvacOrder == nil || a.EvacOrder.Complex == nil {
		return
	}
	c := a.EvacOrder.Complex
	c.Steps = slices.DeleteFunc(slices.Clone(c.Steps), func(s protocol.ComplexOrderStep) bool {
		return s.Action == protocol.ActionWait && s.Node == a.CoreNodeName && s.Purpose == string(release.PurposeReady)
	})
	c.CurtainWaits = true
	a.ClearsAtStart = true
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

// setCarryoverRoundTrip rewrites one position's action into the carry-over shape: the
// SAME bin out to staging, held there through the setup, and back on the
// tooling-done release.
//
//	pickup(position) -> dropoff(staging) -> wait(staging) -> pickup(staging) -> dropoff(position)
//
// It REPLACES the action's orders rather than editing them, because there is
// nothing here to edit: no outbound destination (the bin is not leaving the
// cell), no refill leg (the bin that comes back is the bin that left), and no
// inbound hold to add (the wait is already the same gate). An evac order, if
// the pipeline planned one, is dropped for the same reason — one robot makes
// this whole trip.
//
// The wait is a station wait at the staging spot, which is what puts this leg
// on the same release as every inbound leg of the press: one tooling-done, and
// the kept bin walks back in beside the new material.
func setCarryoverRoundTrip(a *changeover.NodeAction, staging string) {
	if a == nil || staging == "" {
		return
	}
	position := a.CoreNodeName
	steps := []protocol.ComplexOrderStep{
		{Action: protocol.ActionPickup, Node: position},
		{Action: protocol.ActionDropoff, Node: staging},
		stationWait(staging, release.PurposeToolingDone),
		{Action: protocol.ActionPickup, Node: staging},
		{Action: protocol.ActionDropoff, Node: position},
	}
	payload := ""
	if a.SupplyOrder != nil && a.SupplyOrder.Complex != nil {
		payload = a.SupplyOrder.Complex.PayloadCode
	}
	a.SupplyOrder = complexSpecWithPayload(position, position, steps, true, payload)
	// It lifts at START too, so a live light curtain holds it as it holds the
	// clearing leg. Its count is not locked there: the bin that leaves is the
	// bin that comes back, its count carrying on.
	a.SupplyOrder.Complex.CurtainWaits = true
	a.ClearsAtStart = false
	a.EvacOrder = nil
	a.Situation = string(SituationEvacuate)
	a.NextState = domain.NodeTaskStagingRequested
	a.LogTag = "carryover_outbound_staging"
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
func holdInbound(a *changeover.NodeAction, staging string, fallbackAutoConfirm bool) {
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
		_ = fallbackAutoConfirm
		return
	}
	holdComplexInbound(a.SupplyOrder, a.CoreNodeName, staging)
	holdComplexInbound(a.EvacOrder, a.CoreNodeName, staging)
}

// holdComplexAtSource is holdComplexInbound for a position held at its source
// (toolChangeHoldAt): the wait goes in front of the pickup that lifts the
// carrier the leg then sets down at step last, at that pickup's node, so the
// robot waits under the bin where it sits and lifts it on the release. A wait
// already there is left as it is.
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
	if pick > 0 && steps[pick-1].Action == protocol.ActionWait && steps[pick-1].Node == steps[pick].Node &&
		steps[pick-1].Purpose == string(release.PurposeToolingDone) {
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
//
// A leg whose step before that dropoff is already a Tooling done wait is
// retargeted rather than given a second one: the clearing leg this pass builds
// arrives already held, and a pass that is not idempotent is one nobody can
// re-run. Any other wait there (a Ready, the release of another decision) is
// never overwritten: the hold is inserted after it.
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
	if last > 0 && steps[last-1].Action == protocol.ActionWait && steps[last-1].Purpose == string(release.PurposeToolingDone) {
		steps[last-1] = stationWait(staging, release.PurposeToolingDone)
		return
	}
	out := make([]protocol.ComplexOrderStep, 0, len(steps)+1)
	out = append(out, steps[:last]...)
	out = append(out, stationWait(staging, release.PurposeToolingDone))
	out = append(out, steps[last:]...)
	spec.Complex.Steps = out
}
