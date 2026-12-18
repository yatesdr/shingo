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
// At a spot it decides two things and refills nothing: whether the spare
// standing there goes back (sendsBack), and whether each incoming leg takes it
// (legDiffs, through requestClaim, the REQUEST's own door). The refill is the
// keeper's, as at any other time: it reads the spot for the incoming claim from
// START to cutover (keptFor) and orders behind the leg's lift, not ahead of it.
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

// sendsBack is the changeover's decision for one spot, from Core's read with a
// spare already leaving taken off it (readsLessLeaving): the bin standing there
// goes back when no incoming claim keeps the spot, or it does not suit the
// incoming claim (spareIsRight): by what it carries and whether the incoming
// part may ride its carrier. The bin is judged by what it is, not by who left
// it there or when: an empty one style left serves the other when both parts
// ride its carrier, and at a cancel the empty standing is judged the same
// whichever style it came from. Nothing is decided on an unknown read; a start
// refuses one (unknownSpots).
func (ch spotChange) sendsBack(read spotRead) bool {
	if !read.known || !read.occupied {
		return false
	}
	return ch.keeper == nil || !spareIsRight(ch.keeper, read)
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

// returnTo is where an unwanted spare goes: back to whatever supplied it, the
// outgoing claim's inbound source, or the incoming claim's when no outgoing
// claim kept the spot.
func (ch spotChange) returnTo() (*processes.NodeClaim, *processes.Node) {
	if ch.leaver != nil {
		return ch.leaver, ch.leaverNode
	}
	return ch.keeper, ch.keeperNode
}

// spotReturns is the spots whose spare goes back, each decided once: the start
// and the cancel count them and create them from this one list.
func spotReturns(changes []spotChange, reads map[string]spotRead) []spotChange {
	var out []spotChange
	for _, ch := range changes {
		if ch.sendsBack(reads[ch.spot]) {
			out = append(out, ch)
		}
	}
	return out
}

// readsLessLeaving takes a spare that already has a live return off its spot's
// read (lessLeaving), from the live rows the decision point has read, leaving
// out the orders ended, which take nothing off it: START's SEND BACK cancels,
// or the returns cancelSpotReturns reads as ended by a CANCEL's act. A return
// is a plain move off the spot to anywhere but a line that keeps or kept it.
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
// REQUEST's cannot (readSpotAtRequest fails closed), and the next press re-asks.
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

// applyChangeoverSpots sends back each spare the decision sent back
// (spotReturns). The returns carry the changeover's origin and no task link (a
// task-linked return would be read as the changeover's own material).
func (e *Engine) applyChangeoverSpots(returns []spotChange, reads map[string]spotRead, origin ordermgr.Origin) {
	for _, ch := range returns {
		read := reads[ch.spot]
		if c, n := ch.returnTo(); c != nil && n != nil {
			e.returnSpare(n, ch.spot, c.InboundSource, read.payload, read.binID, origin)
			e.logFn("keep-staged: changeover spot %s: the spare goes back to %s", ch.spot, c.InboundSource)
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

// cancelSpotReturns is a changeover CANCEL's spot decision (spotReturns) on
// the spots read now, with the styles reversed: a spare already leaving taken
// off its read (readsLessLeaving), where a return is one Core's act ends when
// it is the changeover's own, of origin (the act is OnlyOrigin), and not yet
// with the fleet (protocol.ChangeoverStartActionFor); and no spot a leg of
// tasks set a bin down on that its rest still lifts (legSetAsideOn, decision
// 21): Core's act takes that bin with its order, and a return of the Edge's
// would be a second decider of it. A spot it cannot read is decided nothing.
// PIN: TestChangeoverCancel_ASpotALegSetABinDownOnIsCores, TestKeepStagedChangeover_ACancelLeavesTheKeepersUnsentReturnToRun
func (e *Engine) cancelSpotReturns(spots []spotChange, tasks []processes.NodeTask, origin string) ([]spotChange, map[string]spotRead) {
	reads, _ := e.readSpotsAnd(spots, nil)
	if len(spots) == 0 {
		return nil, reads
	}
	live, err := e.db.ListActiveOrders()
	if err != nil {
		e.logFn("keep-staged: changeover cancel: read the live orders: %v — no spot orders this time", err)
		return nil, reads
	}
	ended := map[int64]bool{}
	legs := map[int64]bool{}
	for _, t := range tasks {
		for _, id := range []*int64{t.NextMaterialOrderID, t.OldMaterialReleaseOrderID} {
			if id != nil {
				legs[*id] = true
			}
		}
	}
	setAside := map[string]bool{}
	for i := range live {
		o := &live[i]
		if o.OriginID == origin && protocol.ChangeoverStartActionFor(o.Status) == protocol.ChangeoverStartCancel {
			ended[o.ID] = true
		}
		if !legs[o.ID] {
			continue
		}
		steps, err := e.storedStepsOf(o.ID)
		if err != nil {
			continue
		}
		for _, ch := range spots {
			if legSetAsideOn(steps, o, ch.spot) {
				setAside[ch.spot] = true
				e.logFn("keep-staged: changeover cancel: spot %s: order %d set its bin down there — Core's act takes it",
					ch.spot, o.ID)
			}
		}
	}
	reads = readsLessLeaving(reads, live, spots, ended)
	var mine []spotChange
	for _, ch := range spots {
		if !setAside[ch.spot] {
			mine = append(mine, ch)
		}
	}
	return spotReturns(mine, reads), reads
}

// legSetAsideOn reports whether leg o, whose steps are steps, may stand
// between setting a bin down on spot and lifting it there again (a staging's
// relay, relayPickup): with the fleet, the set-down not after the station wait
// it stands at or heads to, and the lift not before the one it last left. The
// Edge knows where a leg stands only by its waits (o.Status, o.StationWait): a
// leg driving between two may be either side of a step there, and reads as
// standing between, so Core takes the bin rather than two deciders.
// PIN: TestLegSetAsideOn_WhereTheLegStands
func legSetAsideOn(steps []protocol.ComplexOrderStep, o *domain.Order, spot string) bool {
	if protocol.ChangeoverStartActionFor(o.Status) != protocol.ChangeoverStartBlock {
		return false // nothing set down yet, or delivered, or ended
	}
	var waits []int
	for i, s := range steps {
		if s.Action == protocol.ActionWait && protocol.IsStationWaitKind(s.WaitKind) {
			waits = append(waits, i)
		}
	}
	at := func(k int) int {
		if k < len(waits) {
			return waits[k]
		}
		return len(steps)
	}
	lo, hi := 0, at(0)
	if k := o.StationWait; k != nil {
		lo, hi = at(*k)+1, at(*k+1) // past wait k, heading to the next
		if o.Status == protocol.StatusStaged && o.WaitKind == protocol.WaitKindStation {
			lo, hi = at(*k), at(*k)
		}
	}
	for i, s := range steps {
		if s.Node != spot || s.Action != protocol.ActionDropoff || i >= hi {
			continue
		}
		for j := i + 1; j < len(steps); j++ {
			if steps[j].Node == spot && steps[j].Action == protocol.ActionPickup {
				if j >= lo {
					return true
				}
				break
			}
		}
	}
	return false
}

// spotsCleared is the save that clears a keep-staged flag, moves a spot or
// drops a keep-staged claim: target zero for each spot it left. A spare left
// standing there would hold the full shape's staging dropoff behind it, so it
// goes back to the claim's inbound source by a plain move. It acts for the
// running style alone (a style not running has no spare there), and not for a
// spot the running style still keeps after the save (moved between cells in
// one save, it is the new keeper's). It reads the bins table unattended (the
// spots are on the watch list, ListClaimWatchPlaces): a table that may not be
// decided from, a spot with no row, or one Core does not know leaves the spare
// where it stands, logged; the board names a bin a person must move.
// PIN: TestKeepStagedSave_LeavingTheSpotSendsTheSpareBack, TestKeepStagedSave_LeavingTheSpotReadsTheTable
func (e *Engine) spotsCleared(moved []processes.KeptSpot) {
	if len(moved) == 0 {
		return
	}
	type gone struct {
		k    processes.KeptSpot
		node *processes.Node
	}
	var left []gone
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
			e.logFn("keep-staged: spot %s left by %s: read the running style: %v — spare left where it stands", k.Spot, k.Line, err)
			continue
		}
		stillKept := false
		for _, c := range claims {
			if spotNode(&c) == k.Spot {
				stillKept = true
			}
		}
		if stillKept {
			continue
		}
		nodes, err := e.db.ListProcessNodesByProcess(style.ProcessID)
		node := findNodeByCoreName(nodes, k.Line)
		if err != nil || node == nil {
			e.logFn("keep-staged: spot %s left by %s: no process node for the line — spare left where it stands", k.Spot, k.Line)
			continue
		}
		left = append(left, gone{k, node})
	}
	if len(left) == 0 {
		return
	}
	names := make([]string, 0, len(left))
	for _, g := range left {
		names = append(names, g.k.Spot)
	}
	rows, err := e.binsForDecision(names...)
	if err != nil {
		e.logFn("keep-staged: %d spot(s) left by a save: the bins table cannot answer (%s) — spares left where they stand",
			len(names), binsWhy(err))
		return
	}
	for _, g := range left {
		row, ok := rows[g.k.Spot]
		if !ok {
			e.logFn("keep-staged: spot %s left by %s: the bins table holds no row for it — spare left where it stands",
				g.k.Spot, g.k.Line)
			continue
		}
		read := readOfBinsRow(row, nil) // target zero: whatever stands there goes, so nothing is judged
		if !read.known || !read.occupied {
			continue
		}
		mu := e.primeNodeLock(&processes.NodeClaim{CoreNodeName: g.k.Line})
		mu.Lock()
		e.returnSpare(g.node, g.k.Spot, g.k.Source, read.payload, read.binID, ordermgr.NoDemand())
		mu.Unlock()
		e.logFn("keep-staged: spot %s no longer kept by %s: its spare goes back to %s", g.k.Spot, g.k.Line, g.k.Source)
	}
}
