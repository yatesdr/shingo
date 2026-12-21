package engine

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
	ordermgr "shingoedge/orders"
	"shingoedge/store/processes"
)

// Keep-staged spots across a changeover. A changeover decides each spot once,
// across the whole plan, not per line node: two line nodes in two styles of one
// process may name the same spot, and the spare one style leaves there may be
// what the other wants, which the outgoing claim's view alone would send away.
// At a spot it decides two things and refills nothing: whether the bin standing
// there is taken home (spotReturns, the keeper's decideSpot for the incoming
// claim), and whether each incoming leg takes it (legDiffs, through
// requestClaim, the REQUEST's own door). The refill is the keeper's, as at any
// other time: it reads the spot for the incoming claim from START to cutover
// (keptFor) and orders behind the leg's lift, not ahead of it.
// PIN: TestKeepStagedChangeover_TwoLinesHandOneSpot, TestKeepStagedChangeover_PartChangeSendsTheSpareBack

// spotChange is one spot through a changeover.
type spotChange struct {
	spot string
	// keeper is the incoming claim that keeps a spare on the spot; nil when no
	// incoming claim does, and then the spot is to be left empty.
	keeper     *processes.NodeClaim
	keeperNode *processes.Node
	// leaver is the outgoing claim that kept a spare there; nil when none did.
	leaver     *processes.NodeClaim
	leaverNode *processes.Node
	// home is the take-home the keeper's decision makes of the spot's bin
	// (spotReturns); the zero plan before it is decided, or for none.
	home spotPlan
}

// changeoverSpots lists every keep-staged spot the outgoing or the incoming
// claims name, with who keeps it and who kept it. Pure. Called with the styles
// reversed to put a cancelled changeover's spots back.
func changeoverSpots(outgoing, incoming []processes.NodeClaim, nodes []processes.Node) []spotChange {
	byNode := make(map[string]*processes.Node, len(nodes))
	for i := range nodes {
		byNode[nodes[i].CoreNodeName] = &nodes[i]
	}
	changes := map[string]*spotChange{}
	at := func(spot string) *spotChange {
		if c := changes[spot]; c != nil {
			return c
		}
		c := &spotChange{spot: spot}
		changes[spot] = c
		return c
	}
	for i := range outgoing {
		c := &outgoing[i]
		if spot := spotNode(c); spot != "" {
			ch := at(spot)
			ch.leaver, ch.leaverNode = c, byNode[c.CoreNodeName]
		}
	}
	for i := range incoming {
		c := &incoming[i]
		if spot := spotNode(c); spot != "" {
			ch := at(spot)
			ch.keeper, ch.keeperNode = c, byNode[c.CoreNodeName]
		}
	}
	out := make([]spotChange, 0, len(changes))
	for _, ch := range changes {
		out = append(out, *ch)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].spot < out[j].spot })
	return out
}

// changes reports whether the changeover changes the spot: kept in one style
// only, kept for another line, or kept for a line the changeover changes
// (changing, changingNodeSet). A changeover's asks name such a spot to Core
// (askNodeSet) and its CANCEL decides it again (cancelledChangeoverSpots); a
// spot one line keeps for the same part in both styles is its keeper's alone.
func (ch spotChange) changes(changing []string) bool {
	if ch.keeper == nil || ch.leaver == nil || ch.keeper.CoreNodeName != ch.leaver.CoreNodeName {
		return true
	}
	return slices.Contains(changing, ch.keeper.CoreNodeName)
}

// homeLine is the line a spot's take-home is attributed to: the outgoing
// claim's, whose spare it was, or the incoming claim's when no outgoing claim
// kept the spot.
func (ch spotChange) homeLine() *processes.Node {
	if ch.leaver != nil {
		return ch.leaverNode
	}
	return ch.keeperNode
}

// spotReturns is the spots whose bin is taken home, each decided once by the
// keeper's decision (decideSpot) for the claim that keeps it from now (nil
// when none does), from reads with a spare already leaving taken off them
// (readsLessLeaving) and stops, a person's stop at a line that keeps or kept
// the spot (spotStops). A bin is judged by what it is, not by who left it
// there or when: an empty one style left serves the other when both parts
// ride its carrier, and at a cancel the empty standing is judged the same
// whichever style it came from. The start and the cancel count them and
// create them from this one list.
func spotReturns(changes []spotChange, reads map[string]spotRead, stops map[string]domain.KeeperHeld) []spotChange {
	var out []spotChange
	for _, ch := range changes {
		f := spotFacts{read: reads[ch.spot], held: stops[ch.spot]}
		if plan, _ := decideSpot(ch.spot, ch.keeper, f); plan.home != 0 {
			ch.home = spotPlan{home: plan.home, homeCarries: plan.homeCarries}
			out = append(out, ch)
		}
	}
	return out
}

// spotStops is a person's stop of keep-staged (domain.HoldPerson) at the lines
// that keep or kept each spot, by spot: nothing moves on a spot a person
// stopped (decideSpot). A line whose keeper row cannot be read reads stopped,
// logged, so nothing moves on a spot whose stop is unknown. One statement per
// line.
func (e *Engine) spotStops(changes []spotChange) map[string]domain.KeeperHeld {
	out := map[string]domain.KeeperHeld{}
	now := e.reconcilerClock().Now()
	for _, ch := range changes {
		for _, n := range []*processes.Node{ch.keeperNode, ch.leaverNode} {
			if n == nil || out[ch.spot].Hold == domain.HoldPerson {
				continue
			}
			st, _, err := processes.KeepStagedState(e.db.DB, n.ID)
			if err != nil {
				e.logFn("keep-staged: spot %s: read %s's keeper row: %v — nothing moves there this time", ch.spot, n.Name, err)
				out[ch.spot] = domain.KeeperHeld{Hold: domain.HoldPerson,
					Sentence: "Keep-staged waits: its stop could not be read."}
				continue
			}
			if held := domain.KeepStagedHeld(st, nil, now); held.Hold == domain.HoldPerson {
				out[ch.spot] = held
			}
		}
	}
	return out
}

// readsLessLeaving takes a spare that already has a live return off its spot's
// read (lessLeaving), from the live rows the decision point has read, leaving
// out the orders ended, which take nothing off it: START's SEND BACK cancels.
// A return is a plain move off the spot to anywhere but a line that keeps or
// kept it.
func readsLessLeaving(reads map[string]spotRead, live []domain.Order, changes []spotChange, ended map[int64]bool) map[string]spotRead {
	out := make(map[string]spotRead, len(reads))
	for spot, r := range reads {
		out[spot] = r
	}
	for _, ch := range changes {
		lines := map[string]bool{}
		for _, c := range []*processes.NodeClaim{ch.keeper, ch.leaver} {
			if c != nil {
				lines[c.CoreNodeName] = true
			}
		}
		leaving := 0
		for i := range live {
			o := &live[i]
			if ended[o.ID] || ordermgr.IsTerminal(o.Status) {
				continue
			}
			if o.OrderType == protocol.OrderTypeMove && o.SourceNode == ch.spot && !lines[o.DeliveryNode] {
				leaving++
			}
		}
		if r, ok := out[ch.spot]; ok {
			out[ch.spot] = r.lessLeaving(leaving)
		}
	}
	return out
}

// legDiffs is the diffs the changeover's legs are built from: the supply of
// each incoming claim that keeps a spot decided by requestClaim, the REQUEST's
// door, from the same read. A leg takes the spare standing there when it is
// right and not leaving, and is otherwise the market swap a line with no spot
// runs (withoutSpot); the keeper fills the spot behind it.
//
// A copy: plan.diffs and plan.toClaims keep the claim as saved, which is what
// the node tasks record. An Add is left as it is: its carrier goes straight to
// the line, not by the spot (planAddAction).
func legDiffs(diffs []ChangeoverNodeDiff, reads map[string]spotRead) []ChangeoverNodeDiff {
	out := make([]ChangeoverNodeDiff, len(diffs))
	copy(out, diffs)
	for i := range out {
		d := &out[i]
		spot := spotNode(d.ToClaim)
		if spot == "" || d.Situation == SituationAdd {
			continue
		}
		d.ToClaim, _ = requestClaim(d.ToClaim, spotAtRequest{read: reads[spot]})
	}
	return out
}

// unknownSpots names every spot Core did not answer for, sorted.
func unknownSpots(changes []spotChange, reads map[string]spotRead) []string {
	var out []string
	for _, ch := range changes {
		if !reads[ch.spot].known {
			out = append(out, ch.spot)
		}
	}
	return out
}

// errUnknownSpots is the refusal a changeover's start and preview give when Core
// did not say what stands on a keep-staged spot: the leg cannot be decided, as a
// REQUEST's cannot on a spot the table cannot answer for (readSpotAtRequest),
// and the next press re-asks.
func errUnknownSpots(spots []string) error {
	return fmt.Errorf("cannot start changeover — Core did not say what stands on keep-staged spot %s; press again",
		strings.Join(spots, ", "))
}

// lockCells takes the prime lock of every line in lines, once each, in name
// order, and returns their release. A changeover start holds its lines'
// (startLockedLines) for its whole body and a changeover cancel its spots'
// lines, as a request holds its cell's, so neither decides a spot, or cancels
// a press's chain, from rows the other is about to write. primeNodeLock is not
// re-entrant: a line named twice is locked once.
func (e *Engine) lockCells(lines []string) func() {
	sorted := append([]string(nil), lines...)
	sort.Strings(sorted)
	var held []cellLock
	for i, line := range sorted {
		if i > 0 && line == sorted[i-1] {
			continue
		}
		mu := e.primeNodeLock(&processes.NodeClaim{CoreNodeName: line})
		mu.Lock()
		held = append(held, mu)
	}
	return func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i].Unlock()
		}
	}
}

// startLocksLine is the one predicate for the lines a changeover's start may
// hold the cell lock of: a line that keeps a spot, or a press (whose dependent
// positions are where the start cancels a queued swap's clear and prime). A
// request on such a line asks the changeover gate again under its lock, since
// it may have been let in after the start armed the changeover.
func startLocksLine(claim *processes.NodeClaim) bool {
	return claim != nil && (spotNode(claim) != "" || claim.WorksSecondPosition())
}

// startLockedLines is the lines a changeover's start holds for its whole body:
// every line either style's claim keeps a spot on, and every press line the
// changeover changes (changingNodeSet), each through startLocksLine.
func startLockedLines(plan *changeoverPlan) []string {
	changing := map[string]bool{}
	for _, n := range changingNodeSet(plan) {
		changing[n] = true
	}
	var out []string
	for _, claims := range [][]processes.NodeClaim{plan.fromClaims, plan.toClaims} {
		for i := range claims {
			c := &claims[i]
			if startLocksLine(c) && (spotNode(c) != "" || changing[c.CoreNodeName]) {
				out = append(out, c.CoreNodeName)
			}
		}
	}
	return out
}

// spotLines is every line node that keeps or kept one of the spots.
func spotLines(changes []spotChange) []string {
	var out []string
	for _, ch := range changes {
		for _, c := range []*processes.NodeClaim{ch.keeper, ch.leaver} {
			if c != nil {
				out = append(out, c.CoreNodeName)
			}
		}
	}
	return out
}

// readSpots reads every spot from the bins table. A spot the table cannot
// answer for, or Core does not have, reads unknown.
func (e *Engine) readSpots(changes []spotChange) map[string]spotRead {
	reads, _ := e.readSpotsAnd(changes, nil)
	return reads
}

// readSpotsAnd is readSpots with more nodes in the same read: also's rows come
// back whole, by node name (a changeover's parks; staging is on the watch
// list). It reads the bins table under the decision rule (binsForDecision): a
// table that may not be decided from answers nothing, so every spot reads
// unknown, a start or a preview refuses (errUnknownSpots, the changeover's
// fail-closed sentence) and a cancel orders no spot or park move, logged. A
// name the table holds no row for is unknown (a spot) or absent (also).
func (e *Engine) readSpotsAnd(changes []spotChange, also []string) (map[string]spotRead, map[string]protocol.NodeBinsRow) {
	reads := make(map[string]spotRead, len(changes))
	extra := map[string]protocol.NodeBinsRow{}
	if len(changes)+len(also) == 0 {
		return reads, extra
	}
	names := make([]string, 0, len(changes)+len(also))
	for _, ch := range changes {
		names = append(names, ch.spot)
	}
	names = append(names, also...)
	rows, err := e.binsForDecision(names...)
	if err != nil {
		e.logFn("keep-staged: %d node(s) at changeover: the bins table cannot answer (%s) — no spot orders this time",
			len(names), binsWhy(err))
		return reads, extra
	}
	catalog := e.PayloadBinTypes()
	for _, ch := range changes {
		if r, ok := rows[ch.spot]; ok {
			if read := readOfBinsRow(r, catalog); read.known {
				reads[ch.spot] = read
			}
		}
	}
	for _, n := range also {
		if r, ok := rows[n]; ok {
			extra[n] = r
		}
	}
	return reads, extra
}

// applyChangeoverSpots makes each take-home the decision made (spotReturns),
// through the keeper's one apply (applySpotPlan), for no claim: nothing is
// refilled here. The take-homes carry the changeover's origin and no task
// link (a task-linked one would be read as the changeover's own material).
func (e *Engine) applyChangeoverSpots(returns []spotChange, origin ordermgr.Origin) {
	for _, ch := range returns {
		if n := ch.homeLine(); n != nil {
			e.applySpotPlan(n, ch.spot, nil, ch.home, origin)
		}
	}
}

// cancelledChangeoverSpots is changeoverSpots for a changeover being cancelled,
// the spots it changes alone (spotChange.changes), the ones its CANCEL's act
// names (changeoverAskOfOpen): the incoming style's claims are the ones
// leaving, the outgoing style's the ones keeping.
// PIN: TestKeepStagedChangeover_ACancelLeavesAnUnchangedLinesSpotToItsReturn
func (e *Engine) cancelledChangeoverSpots(co *processes.Changeover) []spotChange {
	in, err := e.replanInputsOf(co)
	if err != nil {
		e.logFn("keep-staged: changeover %d cancel: read its styles: %v — spots left as they are", co.ID, err)
		return nil
	}
	changing := changingNodeSet(&changeoverPlan{diffs: in.diffs})
	var out []spotChange
	for _, ch := range changeoverSpots(in.toClaims, in.fromClaims, in.nodes) {
		if ch.changes(changing) {
			out = append(out, ch)
		}
	}
	return out
}

// keepCancelledSpots is a CANCEL's spots as a decision point of the keeper,
// run under their cells' locks once its writes put the staying style back:
// the keeper's pass (keepSpotLocked) for each spot a line keeps now, and the
// decision with no claim (keepUnkeptSpotLocked) for each spot no line keeps
// any more, for the line that kept it. The cancel orders nothing of its own.
// A spot a changeover act is out for is decided again at Core's answer
// (keepSpotsAt, keepUnkeptAtAnswer).
// PIN: TestChangeoverCancel_ASpotALegSetABinDownOnIsCores, TestKeepStagedChangeover_CancelPutsTheSpotBack
// PIN: TestKeepStagedChangeover_ACancelTakesHomeASpotNoLineKeeps
func (e *Engine) keepCancelledSpots(spots []spotChange) {
	for _, ch := range spots {
		switch {
		case ch.keeper != nil && ch.keeperNode != nil:
			node, claim := e.lineKeeping(ch.keeperNode.ID, ch.spot)
			if claim == nil {
				e.logFn("keep-staged: changeover cancel: spot %s: %s does not read as keeping it — its next pass decides",
					ch.spot, ch.keeper.CoreNodeName)
				continue
			}
			e.keptSpotLines.LoadOrStore(keptSpotLine{spot: ch.spot, nodeID: node.ID}, keptLine{})
			e.keepSpotLocked(node, claim)
		case ch.leaverNode != nil:
			e.keepUnkeptSpotLocked(ch.leaverNode, ch.spot)
		}
	}
}

// unkeptSpots is the spots of changes no claim keeps from now.
func unkeptSpots(changes []spotChange) []spotChange {
	var out []spotChange
	for _, ch := range changes {
		if ch.keeper == nil && ch.leaverNode != nil {
			out = append(out, ch)
		}
	}
	return out
}

// keepUnkeptAtAnswer is Core's answer to a CANCEL's act as the decision point
// of the spots its changeover changed that no line keeps any more, once its
// writes ran (the changeover reads cancelled): those writes leave a spot an
// act is out for to the answer, as the keeper does (actOutAt). Two reads and
// the styles' claims, on the answer to a CANCEL alone.
// PIN: TestKeepStagedChangeover_ACancelTakesHomeASpotNoLineKeeps
func (e *Engine) keepUnkeptAtAnswer(coID int64) {
	co, err := e.db.GetProcessChangeoverByID(coID)
	if err != nil || co == nil || co.State != domain.ChangeoverCancelled {
		return
	}
	spots := unkeptSpots(e.cancelledChangeoverSpots(co))
	if len(spots) == 0 {
		return
	}
	defer e.lockCells(spotLines(spots))()
	for _, ch := range spots {
		e.keepUnkeptSpotLocked(ch.leaverNode, ch.spot)
	}
}

// spotsCleared is the save that clears a keep-staged flag, moves a spot or
// drops a keep-staged claim, as a decision point for each spot it left: the
// decision with no claim (keepUnkeptSpotLocked), under the line's cell lock,
// takes the bin standing there home where Core chooses. It acts for the
// running style alone (a style not running has no spare there), and not for
// a spot the running style still keeps after the save (moved between cells
// in one save, it is the new keeper's).
// PIN: TestKeepStagedSave_LeavingTheSpotSendsTheSpareBack, TestKeepStagedSave_LeavingTheSpotReadsTheTable
func (e *Engine) spotsCleared(moved []processes.KeptSpot) {
	for _, k := range moved {
		style, err := e.db.GetStyle(k.StyleID)
		if err != nil || style == nil {
			continue
		}
		process, err := e.db.GetProcess(style.ProcessID)
		if err != nil || process == nil || process.ActiveStyleID == nil || *process.ActiveStyleID != k.StyleID {
			continue
		}
		claims, err := e.db.ListStyleNodeClaims(k.StyleID)
		if err != nil {
			e.logFn("keep-staged: spot %s left by %s: read the running style: %v — left as it is", k.Spot, k.Line, err)
			continue
		}
		if slices.ContainsFunc(claims, func(c processes.NodeClaim) bool { return spotNode(&c) == k.Spot }) {
			continue
		}
		nodes, err := e.db.ListProcessNodesByProcess(style.ProcessID)
		node := findNodeByCoreName(nodes, k.Line)
		if err != nil || node == nil {
			e.logFn("keep-staged: spot %s left by %s: no process node for the line — left as it is", k.Spot, k.Line)
			continue
		}
		mu := e.primeNodeLock(&processes.NodeClaim{CoreNodeName: k.Line})
		mu.Lock()
		e.keepUnkeptSpotLocked(node, k.Spot)
		mu.Unlock()
	}
}
