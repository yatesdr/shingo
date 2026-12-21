// wiring_counter_delta.go: counter-delta UOP tracking, A/B paired-node cycling,
// and the lineside drain consume ticks run before touching the node counter.
// A tick is an accumulator: it moves the count, records the bin delta and marks
// each drained pile's level dirty. Whether a level is breached, and whether to
// ask for material, is the demand reconciler's level sweep
// (demand_reconciler.go), which still runs when a cell runs dry and stops
// ticking. Subscribed via wireEventHandlers (wiring.go) on EventCounterDelta;
// handleCounterDelta dispatches to the consume, produce and fallback handlers.

package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"shingo/protocol"
	"shingoedge/plc"
	"shingoedge/store"
	"shingoedge/store/lineside"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
	"shingoedge/uop"
)

// counterDeltaRows reads, once per tick, what the walk needs for every node:
// the process, the claims of its styles (the active, the target and the tick's
// own, in one query) and the nodes' runtime rows: three statements, not three
// per node, on the path every PLC count takes. Each failure is carried, not
// returned, so the skip ladder still answers for each node: an unreadable
// process or claims read gives every node no_claim, an unreadable runtimes read
// gives every node no_runtime, and the caller's unattributed line names it.
func (e *Engine) counterDeltaRows(processID, tickStyleID int64, nodes []processes.Node) (*processes.Process, *store.NodeClaimSet, map[int64]*processes.RuntimeState) {
	process, err := processes.Get(e.countDB(), processID)
	if err != nil {
		process = nil
	}
	styles := store.ClaimStyleIDs(process)
	if !slices.Contains(styles, tickStyleID) {
		styles = append(styles, tickStyleID)
	}
	claims, err := store.NodeClaimsForStylesOn(e.countDB(), styles)
	if err != nil {
		claims = nil
	}
	runtimes, err := processes.RuntimesForNodes(e.countDB(), nodeIDsOf(nodes))
	if err != nil {
		runtimes = nil
	}
	return process, claims, runtimes
}

// handleCounterDelta processes a production counter tick: a consume node's
// cart of the tick's part is drawn down, a produce node's bin is filled (up to
// its pack when NodeClaim.StrictPackApplies). A consume stroke with no cart of
// its part is logged in the ledger (chargeOrLog); a produce stroke with no bin
// is held for the next (applyHoldAndReplay). The walk validates the tick,
// resolves each node's claim under the tick's style, skips the A/B inactive
// side, and hands each node to handleConsumeTick, handleProduceTick or the A/B
// safety net handleABFallthrough. The tick is one count of its own
// (inCountTx): a counted poll's count runs countDelta inside its own.
func (e *Engine) handleCounterDelta(delta CounterDeltaEvent) {
	if err := e.inCountTx(func() error {
		e.countDelta(delta)
		return nil
	}); err != nil {
		log.Printf("ERROR: counter delta rolled back: process=%d style=%d delta=%d: %v",
			delta.ProcessID, delta.StyleID, delta.Delta, err)
	}
}

// countDelta is handleCounterDelta inside the open count. Caller holds
// countMu.
func (e *Engine) countDelta(delta CounterDeltaEvent) {
	if delta.ProcessID == 0 || delta.StyleID == 0 || delta.Delta <= 0 {
		// A malformed tick is not a quiet no-op: the PLC path only
		// emits delta > 0 with both ids set (plc/manager.go), so
		// anything landing here means the count moved somewhere
		// upstream and arrived unusable.
		log.Printf("ERROR: counter delta malformed, dropped: process=%d style=%d delta=%d",
			delta.ProcessID, delta.StyleID, delta.Delta)
		return
	}
	// A jump or a reset is counted like any tick (close-out 2b: the PLC is
	// the truth). A reset's delta is newCount, the strokes since the counter
	// restarted, and it used to be dropped here.

	nodes, err := processes.ListNodesByProcess(e.countDB(), delta.ProcessID)
	if err != nil {
		e.countFailed(err)
		log.Printf("ERROR: counter delta dropped, cannot list nodes: process=%d style=%d delta=%d: %v",
			delta.ProcessID, delta.StyleID, delta.Delta, err)
		return
	}
	process, claims, runtimes := e.counterDeltaRows(delta.ProcessID, delta.StyleID, nodes)
	e.walkTick(process, nodes, claims, runtimes, tickScope{
		processID: delta.ProcessID,
		styleID:   delta.StyleID,
		delta:     int(delta.Delta),
		source:    fmt.Sprintf("rp=%d", delta.ReportingPointID),
		catid:     delta.CATID,
		kind:      delta.Kind,
	})
}

// tickScope is one counted tick as the walk takes it: whose count it is (for
// the log line), the style it was made under, and how many.
type tickScope struct {
	processID int64
	styleID   int64
	delta     int
	// source names the counter, "rp=N" for the process's reporting point,
	// "lc=N" for a station counter.
	source string
	// counter is the station counter the tick is from, 0 for the process's
	// production counter. A position is charged only by the counter it is
	// counted at (countedAt).
	counter int64
	// catid and kind are how the tick was attributed (attributeTick). A held
	// tick draws no cart, nor does an off-plan tick's share at a node whose
	// part differs under the running style: the draw row is their record.
	// Elsewhere an off-plan tick charges only a bound carrier of the tick's
	// style's part (walkStroke).
	catid string
	kind  plc.TickKind
}

// consumeDraw is the pieces this tick takes at a consume spot of claim: the
// step times the ratio of the bin at the seat (ratio, Engine.seatRatio;
// NodeClaim.ConsumeDrawAt). A produce spot never reads it.
func (t tickScope) consumeDraw(claim *processes.NodeClaim, ratio int) int {
	return claim.ConsumeDrawAt(t.delta, ratio)
}

// seatRatio is the UOP ratio a consume seat draws at: the ratio of the part of
// the bin bound there (RuntimeState.SeatPart), read from this Edge's catalog
// copy when that part is not the claim's (StationService.PartRatio, held
// between catalog writes: no statement on a tick between them); the claim's
// (NodeClaim.PiecesPerCycle) when it is, when nothing is bound, or when the
// copy has no row for the bin's part. Brief step 6: a seat with an empty
// payload code drew 1 per cycle from any bin, and a seat holding another
// allowed part drew at the claim's part's ratio. PIN:
// TestConsume_DrawsAtTheBinsPart.
func (e *Engine) seatRatio(runtime *processes.RuntimeState, claim *processes.NodeClaim) int {
	part := runtime.SeatPart(claim.PayloadCode)
	if part == "" || part == claim.PayloadCode || e.stationService == nil {
		return claim.PiecesPerCycle
	}
	if r := e.partRatio(part); r > 0 {
		return r
	}
	return claim.PiecesPerCycle
}

// walkTick charges one tick to the process's nodes. Each node's claim is the
// one the tick's style has there (store.ExactStyle): a node that style claims
// is charged under its claim, a node it does not claim is not — whichever
// style is active. With the tick's style the active one this is what the
// active-first resolution and its style-mismatch drop did. A tick no node took
// is logged as unattributed, naming why each node declined it. Returns the
// walk's account.
func (e *Engine) walkTick(process *processes.Process, nodes []processes.Node, claims *store.NodeClaimSet,
	runtimes map[int64]*processes.RuntimeState, tick tickScope) tickAttribution {
	// Why this tick did or did not land: a tick that matches no node (a
	// produce node has no fallthrough net) gets a log line, not silence.
	attr := tickAttribution{nodesWalked: len(nodes)}
	if tick.kind == plc.TickHeld {
		e.holdHeldTick(process, nodes, claims, tick, &attr)
		e.logUnattributed(tick, attr)
		return attr
	}
	// The A/B pairs, each on its own (abPairOf: two claims that name each
	// other). Per pair, per tick, one lit side is charged (a second lit side
	// is skipped: a new pair is lit on both until its first release); with no
	// side lit, the first dark side is the safety net. A press-index front
	// names its back in the same field and is never a pair.
	ab := newABPairs(nodes)
	// THE PRODUCE SPOTS OF ONE PART SHARE THE STEP. A counter steps by how
	// many of a part one hit made, so two spots of the tick's style running
	// that part on this counter split it (produceShares); a spot alone, an
	// LH/RH die's two parts, an A/B pair (one spot) each take the whole step.
	shares := e.produceSharesLogged(process, nodes, claims, runtimes, tick, ab.byCore)

	for _, node := range nodes {
		runtime := runtimes[node.ID]
		if runtime == nil {
			attr.noRuntime++
			continue
		}

		// The claim the tick's style has at this node. A node it does not
		// claim is not charged: another style's claim there (the active or
		// the target) is a style mismatch, none at all is no claim.
		claim := claims.Resolve(process, &node, store.ExactStyle(tick.styleID))
		if claim == nil {
			if claims.Resolve(process, &node, store.ActiveStyleFirst) != nil {
				attr.styleMismatch++
			} else {
				attr.noClaim++
			}
			continue
		}

		// manual_swap nodes (loaders, unloaders) have no PLC tags tied to
		// their bins (the line's PLC counts the parts), so they take no
		// decrement and no bin delta, and a hand-loaded bin keeps its count.
		if claim.IsLoaderNode() {
			attr.manualSwap++
			continue
		}
		// A position counted at another counter is that counter's: the
		// production walk skips a bound position, and counts it as landed —
		// its station counter takes the stroke.
		if countedAt(&node, claim) != tick.counter {
			attr.otherCounter++
			continue
		}

		// An off-plan share is decided where the tick would be
		// charged: after a pair's dark side and its second lit side are
		// skipped, so a pair holds one share, not two.
		pair := abPairOf(process, &node, claim, claims, ab.byCore, tick.styleID)
		switch claim.Role {
		case protocol.ClaimRoleConsume:
			// A/B cycling: only decrement the active-pull side.
			// The inactive side holds staged material.
			if isInactivePairedNode(claim, runtime) {
				attr.inactiveConsume++
				// The first dark side of a pair is its fallback, under the
				// tick's style's claim, not a re-derived one.
				if pair != "" {
					ab.noteDark(pair, node, runtime, claim)
				}
				continue
			}
			if pair != "" && e.secondLitSide(tick, ab.of(pair), &node, pair) {
				attr.secondLit++
				continue
			}
			if e.heldForItsPart(tick, tick.delta, process, &node, runtime, claim, claims) {
				attr.heldShares++
				continue
			}
			nodeCopy := node
			attr.consumeTicks++
			e.handleConsumeTick(&nodeCopy, runtime, claim, tick)

		case protocol.ClaimRoleProduce:
			// A/B cycling: only increment the active-pull side.
			// The inactive side holds its current production.
			if isInactivePairedNode(claim, runtime) {
				attr.inactiveProduce++
				continue
			}
			if pair != "" && e.secondLitSide(tick, ab.of(pair), &node, pair) {
				attr.secondLit++
				continue
			}
			// This spot's share of the step: the whole step unless another
			// spot of its part shares it. A share of 0 (a step of 1 between
			// two spots) is still this spot's, and charges nothing.
			share := shares[node.ID]
			if e.heldForItsPart(tick, share, process, &node, runtime, claim, claims) {
				attr.heldShares++
				continue
			}
			nodeCopy := node
			attr.produceTicks++
			if share > 0 {
				e.handleProduceTick(&nodeCopy, runtime, claim, share)
			}

		default:
			attr.unknownRole++
		}
	}

	// A/B fallthrough, per pair: a pair with no lit side charges its first
	// dark side, the "count to lineside storage" safety net.
	e.fallThrough(process, claims, tick, ab, &attr)
	e.logUnattributed(tick, attr)
	return attr
}

// logUnattributed names a tick no node took, and why each declined it: the
// cell counted and nothing recorded where.
func (e *Engine) logUnattributed(tick tickScope, attr tickAttribution) {
	if attr.landed() {
		return
	}
	log.Printf("ERROR: counter delta unattributed: process=%d style=%d delta=%d %s %s — the cell counted and no node took it",
		tick.processID, tick.styleID, tick.delta, tick.source, attr.skipReport())
	// Also to the debug log, where it lands on the diagnostics page under the
	// "engine" subsystem. The journal is the record; this is the copy a
	// technician can reach from the UI without SSH.
	e.debugFn("counter delta unattributed: process=%d style=%d delta=%d %s %s",
		tick.processID, tick.styleID, tick.delta, tick.source, attr.skipReport())
}

// heldForItsPart asks the count rule whether the share is the wrong part at
// the node (protocol.StrokeWrongPart): an off-plan tick at a seat whose part
// differs under the running style, with or without a cart, or a stroke of its
// cart's part (walkStroke) where the cart is not the tick's style's part or
// there is none, charges no cart and no seat hold: its draw row (drawRow) is
// its record. qty is the node's share: the step, or a produce spot's part of
// it (produceShares). It runs before the pile, so a wrong part drains none.
// Reports whether it held it.
// PIN: TestWrongPart_ACartAtTheSeatIsNotCharged, TestWrongPart_ACommonPositionsCartIsCharged
func (e *Engine) heldForItsPart(tick tickScope, qty int, process *processes.Process, node *processes.Node,
	runtime *processes.RuntimeState, claim *processes.NodeClaim, claims *store.NodeClaimSet) bool {
	in := walkStroke(plcPartOf(tick.kind), qty, process, node, runtime, claim, claims)
	out := protocol.Stroke(in)
	if out.Kind != protocol.StrokeWrongPart {
		return false
	}
	e.drawRow(node, in, out)
	return true
}

// produceShares is each produce spot's share of the tick's step, by node id,
// and the parts whose step did not divide between their spots. The spots are
// the produce spots this walk takes the tick at, by walkTick's own ladder and
// with no statement of its own: a runtime row, the tick's style's claim, not a
// loader, counted at this counter, and not a dark A/B side nor a pair's
// second lit side, so a pair is one spot. Those of one part (the claim's
// payload code) split the step between them in node order (shareStep); a
// spot alone, and a spot whose claim names no part, takes the whole step.
// Spots of different parts are untouched: an LH/RH die's two parts each take
// the whole step. Pure. PIN: TestProduce_TwoSpotsOfOnePartShareTheStep.
func produceShares(process *processes.Process, nodes []processes.Node, claims *store.NodeClaimSet,
	runtimes map[int64]*processes.RuntimeState, tick tickScope, byCore map[string]*processes.Node) (map[int64]int, []string) {
	byPart := map[string][]int64{}
	var parts []string
	seenPair := map[string]bool{}
	for i := range nodes {
		node := &nodes[i]
		rt := runtimes[node.ID]
		if rt == nil {
			continue
		}
		claim := claims.Resolve(process, node, store.ExactStyle(tick.styleID))
		if claim == nil || claim.IsLoaderNode() || countedAt(node, claim) != tick.counter ||
			claim.Role != protocol.ClaimRoleProduce || isInactivePairedNode(claim, rt) {
			continue
		}
		if pair := abPairOf(process, node, claim, claims, byCore, tick.styleID); pair != "" {
			if seenPair[pair] {
				continue
			}
			seenPair[pair] = true
		}
		part := producedPayload(claim)
		if part == "" {
			// No part named: a spot of its own, never grouped with another.
			part = fmt.Sprintf("(node %d, no part)", node.ID)
		}
		if _, ok := byPart[part]; !ok {
			parts = append(parts, part)
		}
		byPart[part] = append(byPart[part], node.ID)
	}
	shares := make(map[int64]int, len(nodes))
	var uneven []string
	for _, part := range parts {
		ids := byPart[part]
		for i, s := range shareStep(tick.delta, len(ids)) {
			shares[ids[i]] = s
		}
		if len(ids) > 1 && tick.delta%len(ids) != 0 {
			uneven = append(uneven, fmt.Sprintf("%s over %d spots", part, len(ids)))
		}
	}
	return shares, uneven
}

// shareStep splits a step between n spots: each takes step/n, and the first
// step%n spots in node order one more, so the shares sum to the step for every
// step and spot count, and the same step always splits the same way. The
// owner has not ruled which cavity an odd piece is (a counter cannot say);
// this is the safety net so no piece is lost. Pure. PIN:
// TestShareStep_SumsToTheStepFloorFirst.
func shareStep(step, n int) []int {
	if n <= 0 {
		return nil
	}
	out := make([]int, n)
	for i := range out {
		out[i] = step / n
		if i < step%n {
			out[i]++
		}
	}
	return out
}

// produceSharesLogged is produceShares for the walk: the shares, with a step
// that did not divide said once per process and part, and where the odd
// pieces went.
func (e *Engine) produceSharesLogged(process *processes.Process, nodes []processes.Node, claims *store.NodeClaimSet,
	runtimes map[int64]*processes.RuntimeState, tick tickScope, byCore map[string]*processes.Node) map[int64]int {
	shares, uneven := produceShares(process, nodes, claims, runtimes, tick, byCore)
	for _, u := range uneven {
		if _, seen := e.unevenShareLogged.LoadOrStore(fmt.Sprintf("%d|%s", tick.processID, u), struct{}{}); !seen {
			log.Printf("counter delta: process %d: a step of %d did not divide for part %s; the odd pieces went to "+
				"the first spots in node order (logged once)", tick.processID, tick.delta, u)
		}
	}
	return shares
}

// tickAttribution is the running account of one counter tick's walk over a
// process's nodes: how many were looked at, and the reason each one that
// declined the tick declined it. It exists so an unattributed tick can name
// its own cause in a log line instead of leaving a query against the runtime
// table as the only way to find out.
type tickAttribution struct {
	nodesWalked int

	// Skip reasons, in the order the loop tests them.
	noRuntime       int
	noClaim         int
	styleMismatch   int
	manualSwap      int
	inactiveConsume int
	inactiveProduce int
	unknownRole     int
	// secondLit: the second lit side of an A/B pair, skipped.
	secondLit int
	// otherCounter: positions counted at another counter (a station
	// counter's, in the production walk). Landed: that counter takes them.
	otherCounter int

	// Landings.
	consumeTicks     int
	produceTicks     int
	fallthroughTicks int
	// heldShares: a held or off-plan tick's shares, drawn from no cart.
	heldShares int
}

// landed reports whether any node — or the A/B safety net — took the tick.
func (a tickAttribution) landed() bool {
	return a.consumeTicks+a.produceTicks+a.fallthroughTicks+a.heldShares+a.otherCounter > 0
}

// skipReport renders the walk for a log line: the node count followed by
// every non-zero skip reason. Zero-valued reasons are omitted so the line
// says what happened rather than what did not.
func (a tickAttribution) skipReport() string {
	var b strings.Builder
	fmt.Fprintf(&b, "nodes=%d", a.nodesWalked)
	for _, r := range []struct {
		name string
		n    int
	}{
		{"no_runtime", a.noRuntime},
		{"no_claim", a.noClaim},
		{"style_mismatch", a.styleMismatch},
		{string(protocol.SwapModeManualSwap), a.manualSwap},
		{"inactive_consume", a.inactiveConsume},
		{"inactive_produce", a.inactiveProduce},
		{"second_lit_side", a.secondLit},
		{"unknown_role", a.unknownRole},
	} {
		if r.n > 0 {
			fmt.Fprintf(&b, " %s=%d", r.name, r.n)
		}
	}
	if a.nodesWalked == 0 {
		b.WriteString(" (process has no nodes)")
	}
	return b.String()
}

// countedAt is the station counter a position is counted at, 0 for the
// process's production counter. A bound position whose claim names an A/B
// partner (a pairing made after the binding) counts as unbound: pairs under
// station counters are deferred, and a pair is charged by the production walk.
func countedAt(node *processes.Node, claim *processes.NodeClaim) int64 {
	if node.LineCounterID == nil || claim.ABPartner() != "" {
		return 0
	}
	return *node.LineCounterID
}

// handleLineCounterDelta charges a station counter's strokes to the positions
// counted at it, under the attribution the poll gave them, as the production
// walk takes a cell stroke: today's part under the active style, the target's
// under the target (an incoming-only position is charged once the PLC runs
// it), and a part Shingo cannot place by its style held — an off-plan share at
// every position here whose part differs under the running style, a held
// stroke's share at every position counted here (walkTick, holdHeldTick). With no identity (no
// monitor, identity none, a stale read) the stroke is the active style's.
// The strokes are one count of their own (inCountTx).
func (e *Engine) handleLineCounterDelta(ev LineCounterDeltaEvent) {
	if err := e.inCountTx(func() error {
		e.countLineDelta(ev)
		return nil
	}); err != nil {
		log.Printf("ERROR: station counter %d delta rolled back: process=%d delta=%d: %v",
			ev.CounterID, ev.ProcessID, ev.Delta, err)
	}
}

// countLineDelta is handleLineCounterDelta inside the open count. Caller holds
// countMu.
func (e *Engine) countLineDelta(ev LineCounterDeltaEvent) {
	if ev.ProcessID == 0 || ev.CounterID == 0 || ev.Delta <= 0 {
		log.Printf("ERROR: station counter delta malformed, dropped: counter=%d process=%d delta=%d",
			ev.CounterID, ev.ProcessID, ev.Delta)
		return
	}
	all, err := processes.ListNodesByProcess(e.countDB(), ev.ProcessID)
	if err != nil {
		e.countFailed(err)
		log.Printf("ERROR: station counter %d delta dropped, cannot list nodes: process=%d delta=%d: %v",
			ev.CounterID, ev.ProcessID, ev.Delta, err)
		return
	}
	var nodes []processes.Node
	for _, n := range all {
		if n.LineCounterID != nil && *n.LineCounterID == ev.CounterID {
			nodes = append(nodes, n)
		}
	}
	if len(nodes) == 0 {
		e.debugFn("station counter %d: %d counted, no position counted at it", ev.CounterID, ev.Delta)
		return
	}
	styleID, kind := ev.StyleID, ev.Kind
	if styleID == 0 {
		p, err := processes.Get(e.countDB(), ev.ProcessID)
		if err != nil || p == nil || p.ActiveStyleID == nil {
			log.Printf("ERROR: station counter %d delta dropped, no active style: process=%d delta=%d: %v",
				ev.CounterID, ev.ProcessID, ev.Delta, err)
			return
		}
		styleID, kind = *p.ActiveStyleID, plc.TickToday
	}
	process, claims, runtimes := e.counterDeltaRows(ev.ProcessID, styleID, nodes)
	e.walkTick(process, nodes, claims, runtimes, tickScope{
		processID: ev.ProcessID,
		styleID:   styleID,
		delta:     int(ev.Delta),
		source:    fmt.Sprintf("lc=%d", ev.CounterID),
		counter:   ev.CounterID,
		catid:     ev.CATID,
		kind:      kind,
	})
}

// holdHeldTick writes a held stroke's draw row, drawn from no cart and counted
// in the walk's account: the rule's answer for a part no one style makes
// (protocol.Stroke, PLCPartUnplaced: the wrong part whatever the seat holds,
// so asked once). The cell counter's stroke is the whole draw (no seat); a
// station's is each position counted at it, its own row.
// A station position is held under the tick's style's claim, else the running
// or the target style's: a held stroke's part is no style's, and a position
// only the target claims (its cart landed early) holds its share like any
// other. One neither claims holds nothing and is named in the unattributed
// line.
func (e *Engine) holdHeldTick(process *processes.Process, nodes []processes.Node, claims *store.NodeClaimSet, tick tickScope, attr *tickAttribution) {
	in := protocol.StrokeInput{Parts: tick.delta, PLCPart: plcPartOf(tick.kind)}
	held := protocol.Stroke(in)
	if tick.counter == 0 {
		e.drawRow(nil, in, held)
		attr.heldShares++
		return
	}
	for i := range nodes {
		claim := claims.Resolve(process, &nodes[i], store.ExactStyle(tick.styleID))
		if claim == nil {
			claim = claims.Resolve(process, &nodes[i], store.ActiveStyleFirst)
		}
		switch {
		case claim == nil:
			attr.noClaim++
		case claim.IsLoaderNode():
			attr.manualSwap++
		case countedAt(&nodes[i], claim) != tick.counter:
			attr.otherCounter++
		default:
			e.drawRow(&nodes[i], in, held)
			attr.heldShares++
		}
	}
}

// abPairs is one tick's walk's A/B pairs: each pair's account, in the order
// the walk first met them, and the process's nodes by core name.
type abPairs struct {
	byCore map[string]*processes.Node
	pairs  map[string]*abPairTick
	order  []string
}

func newABPairs(nodes []processes.Node) *abPairs {
	a := &abPairs{byCore: make(map[string]*processes.Node, len(nodes)), pairs: map[string]*abPairTick{}}
	for i := range nodes {
		a.byCore[nodes[i].CoreNodeName] = &nodes[i]
	}
	return a
}

// of returns the pair's account, opening it.
func (a *abPairs) of(key string) *abPairTick {
	p := a.pairs[key]
	if p == nil {
		p = &abPairTick{}
		a.pairs[key] = p
		a.order = append(a.order, key)
	}
	return p
}

// noteDark records a dark side; the first a pair meets is its fallback. With
// neither side lit and both holding a cart of the tick's part, the stroke
// therefore charges the side the walk meets first, the process's node order
// (sequence, then name), and leaves the other cart alone: there is no
// active-pull side to prefer; what happens at that side is the consume rule
// (handleABFallthrough).
// PIN: TestFallthrough_NeitherLitChargesTheFirstSideInTheProcessOrder
func (a *abPairs) noteDark(key string, node processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim) {
	if p := a.of(key); p.fallback == nil {
		p.fallback = &abFallback{node: &node, runtime: runtime, claim: claim}
	}
}

// fallThrough charges each pair with no lit side to its first dark side, on
// the walk's account; an off-plan share there is held instead
// when the rule finds it the wrong part there (heldForItsPart).
func (e *Engine) fallThrough(process *processes.Process, claims *store.NodeClaimSet, tick tickScope, a *abPairs, attr *tickAttribution) {
	for _, key := range a.order {
		p := a.pairs[key]
		if p.lit || p.fallback == nil {
			continue
		}
		f := p.fallback
		if e.heldForItsPart(tick, tick.delta, process, f.node, f.runtime, f.claim, claims) {
			attr.heldShares++
			continue
		}
		e.handleABFallthrough(tick, f.node, f.runtime, f.claim)
		attr.fallthroughTicks++
	}
}

// abPairTick is one A/B pair's account in one tick's walk: whether a lit side
// took it, and the first dark side seen, its fallback.
type abPairTick struct {
	lit      bool
	fallback *abFallback
}

type abFallback struct {
	node    *processes.Node
	runtime *processes.RuntimeState
	claim   *processes.NodeClaim
}

// abPairOf names the A/B pair a claim belongs to — its node and its partner,
// sorted — when the partner's claim under the tick's style names it back; ""
// when it names no partner, is a press-index front (whose field names its
// back position), or its partner does not name it back.
func abPairOf(process *processes.Process, node *processes.Node, claim *processes.NodeClaim, claims *store.NodeClaimSet,
	byCore map[string]*processes.Node, styleID int64) string {
	if claim.ABPartner() == "" {
		return ""
	}
	partner := byCore[claim.PairedCoreNode]
	if partner == nil {
		return ""
	}
	pc := claims.Resolve(process, partner, store.ExactStyle(styleID))
	if pc.ABPartner() != node.CoreNodeName {
		return ""
	}
	a, b := node.CoreNodeName, partner.CoreNodeName
	if b < a {
		a, b = b, a
	}
	return a + "|" + b
}

// secondLitSide marks the pair lit by this side, and reports whether another
// side already took this tick: then this one is skipped, logged once per pair.
func (e *Engine) secondLitSide(tick tickScope, p *abPairTick, node *processes.Node, pair string) bool {
	if !p.lit {
		p.lit = true
		return false
	}
	if _, seen := e.bothLitLogged.LoadOrStore(fmt.Sprintf("%d|%s", tick.processID, pair), struct{}{}); !seen {
		log.Printf("A/B pair %s on process %d: both sides lit — charging one per tick; %s skipped (logged once)",
			pair, tick.processID, node.Name)
	}
	return true
}

// applyHoldAndReplay applies one produce tick to a seat's cached counter
// (handleProduceTick): with a bin bound it charges the tick plus any hold and
// clears the hold, with none it holds the tick (docs/uop-architecture.md,
// "Process semantics": a hold's part, a carrier coming, one pack at most, the
// strict seat). sign is +1 (fill). It returns the seat the tick was applied to,
// whether a bin was charged, and binAttributed (what the bin took, replayed
// hold included; 0 records no delta). The write names the seat as read
// (processes.SeatAsRead) and moves the count by a delta; a seat that changed
// refuses it and the tick re-reads once under countMu. partsOf gives a seat's
// tick parts.
// PIN: TestHoldCap_EverySiteStopsAtTheSameNumber, TestThrowAway_ACarrierComingNoLongerGrowsThePile
func (e *Engine) applyHoldAndReplay(node *processes.Node, runtime *processes.RuntimeState, input, sign int,
	partsOf func(*processes.RuntimeState) tickParts) (rt *processes.RuntimeState, bound bool, binAttributed int) {
	rt = runtime
	for attempt := 0; ; attempt++ {
		var written bool
		bound, binAttributed, written = e.chargeOrHold(node, rt, input, sign, partsOf(rt))
		if written {
			return rt, bound, binAttributed
		}
		if attempt == 1 {
			log.Printf("counter delta: node %s: the seat changed twice under the count lock; %d not charged or held",
				node.CoreNodeName, input)
			return rt, false, 0
		}
		fresh, err := processes.GetRuntime(e.countDB(), node.ID)
		if err != nil || fresh == nil {
			log.Printf("counter delta: node %s: the seat changed since the tick read it and cannot be re-read (%v); %d not charged or held",
				node.CoreNodeName, err, input)
			return rt, false, 0
		}
		rt = fresh
	}
}

// chargeOrHold is one attempt of applyHoldAndReplay on the seat as rt holds
// it: the count rule decides the stroke (protocol.Stroke), with a carrier
// coming asked only where the rule reads it (carrierComing, one statement),
// and the arm's writer writes the outcome, and the stroke's draw (drawRow)
// once it has landed. written is false only when the seat refused the write
// (it changed since rt was read); a failed statement is logged, counts as
// written, and fails the open count.
func (e *Engine) chargeOrHold(node *processes.Node, rt *processes.RuntimeState, input, sign int, parts tickParts) (bound bool, binAttributed int, written bool) {
	in := parts.stroke(rt, input)
	if in.NeedsCartComing() {
		in.CartComing = e.carrierComing(node)
	}
	out := protocol.Stroke(in)
	bound, binAttributed, written = e.produceArm(node, processes.SeatAsReadOf(rt), in, out, sign, parts.renameFor(out))
	if written {
		e.drawRow(node, in, out)
	}
	return bound, binAttributed, written
}

// produceArm writes one produce stroke's outcome (out, of in) on the seat as
// read: the arm's writer for each kind (chargeOrHold). rename is the part a
// charge records its cart as (tickParts.renameFor), "" for none.
func (e *Engine) produceArm(node *processes.Node, seat processes.SeatAsRead, in protocol.StrokeInput, out protocol.StrokeOutcome,
	sign int, rename string) (bound bool, binAttributed int, written bool) {
	if in.Held == 0 {
		e.endUnheldEpisode(node.ID)
	}
	if in.CartPresent && !in.Stopped {
		// A stopped seat keeps its note (holdNoteStopped) across bound strokes
		// until the stop is lifted, so it is logged once, not per stroke.
		e.endCarrierNote(node.ID)
	}
	switch out.Kind {
	case protocol.StrokeCharged:
		return e.chargeBound(node, seat, out, sign, rename)
	case protocol.StrokeStrict:
		return e.chargeStrict(node, seat, in, out, rename)
	case protocol.StrokeThrownAway:
		return e.throwAway(node, seat, in, out, rename)
	case protocol.StrokeHeld:
		return e.holdStroke(node, seat, in, out)
	case protocol.StrokeNotHeld:
		return e.dropPileAndLogTick(node, seat, in, out)
	case protocol.StrokeStopped:
		// After a throw-away the seat sets nothing aside, carrier coming or
		// not, until another cart binds here or a person enters a count.
		e.noteCarrier(node, holdNoteStopped, fmt.Sprintf("%d of part %s not set aside -- the seat threw away a pile "+
			"past one pack and holds nothing until another cart binds here or a person counts", out.Stretch, in.Part))
	case protocol.StrokeBesideOtherHold:
		e.noteUnheldTick(node, in.HeldPart, in.Part, in.Held, in.Parts)
	}
	return false, 0, true
}

// chargeBound writes the rule's charge to a bound cart the strict arm does not
// cap (protocol.StrokeCharged): the stroke and, when the rule replays it, the
// seat's hold, which the statement clears (processes.ChargeSeatUOP), and the
// cart's part where rename names one (writeCharge). Returns the charge as
// binAttributed. Caller holds countMu.
func (e *Engine) chargeBound(node *processes.Node, seat processes.SeatAsRead, out protocol.StrokeOutcome, sign int,
	rename string) (bound bool, binAttributed int, written bool) {
	ok, err := e.writeCharge(node, nil, rename, func(ex processes.DBTX) (bool, error) {
		return processes.ChargeSeatUOP(ex, sign*out.Charge, out.Replay, seat)
	})
	if err != nil {
		log.Printf("update UOP for node %d (replay %t): %v", node.ID, out.Replay, err)
		e.countFailed(err)
		return true, out.Charge, true
	}
	if !ok {
		return false, 0, false
	}
	if out.Replay {
		e.endUnheldEpisode(node.ID)
	}
	return true, out.Charge, true
}

// writeCharge runs write, a produce stroke's charge to its bound cart, with
// the stroke's drops (writeSeatWithDrops). With rename set the cart is
// recorded as that part with the charge (chargeNaming), in one transaction
// (writeSeatsInTx): a refused charge records neither. Caller holds countMu.
func (e *Engine) writeCharge(node *processes.Node, drops []protocol.HoldDropped, rename string,
	write func(processes.DBTX) (bool, error)) (bool, error) {
	if rename == "" {
		return e.writeSeatWithDrops(node, drops, write)
	}
	return e.writeSeatsInTx(node, drops, e.chargeNaming(node.ID, rename, write))
}

// holdStroke writes the rule's hold (protocol.StrokeHeld): the stroke joins the
// seat's hold of its part for the next cart (processes.HoldSeatUOP). Caller
// holds countMu.
func (e *Engine) holdStroke(node *processes.Node, seat processes.SeatAsRead, in protocol.StrokeInput, out protocol.StrokeOutcome) (bound bool, binAttributed int, written bool) {
	ok, err := processes.HoldSeatUOP(e.countDB(), out.Hold-in.Held, out.HoldPart, seat)
	if err != nil {
		log.Printf("hold pending UOP for node %d: %v", node.ID, err)
		e.countFailed(err)
		return false, 0, true
	}
	return false, 0, ok
}

// tickParts is what applyHoldAndReplay hands the count rule for one produce
// tick besides the seat: the tick's part (the matched claim's: the part a hold
// records and a bound carrier is filled with) and the claim's counting
// settings, of which the rule decides the strict pack and the hold cap; and,
// for the arm's writers, whether the seat's cart is an empty of another part
// (renames, produceTickParts). Carried per attempt, so a retry after a refused
// write decides again on the fresh row. The zero value is a produce seat with
// no part and no pack.
type tickParts struct {
	part     string
	settings protocol.CountSettings
	renames  bool
}

// renameFor is the part a stroke that took out records its cart as: the
// tick's part, where the seat's cart is an empty of another part (renames)
// and the stroke puts parts into it; "" for none.
func (p tickParts) renameFor(out protocol.StrokeOutcome) string {
	if !p.renames || out.Charge <= 0 {
		return ""
	}
	return p.part
}

// stroke is the rule's input for input strokes at the produce seat rt read
// (seatInput). The role is produce whatever the settings say: this is the
// produce seat's arm.
func (p tickParts) stroke(rt *processes.RuntimeState, input int) protocol.StrokeInput {
	in := seatInput(rt)
	in.CountSettings, in.Part, in.Parts = p.settings, p.part, input
	in.Role = protocol.ClaimRoleProduce
	return in
}

// claimTakes reports whether a carrier of part is the claim's part
// (NodeClaim.Takes).
func claimTakes(claim *processes.NodeClaim, part string) bool {
	return claim.Takes(part)
}

// holdIsOf is the rule's protocol.HoldIsOf, for the hold's readers outside a
// stroke: the flip carry, the lift and the sweep.
func holdIsOf(heldPart, part string) bool {
	return protocol.HoldIsOf(heldPart, part)
}

// noteUnheldTick logs, once per episode, a tick neither charged nor held
// because the seat holds another part's ticks. The episode is the pair
// of parts at this node; it ends when the hold clears. After the open count
// commits (afterCount). Caller holds countMu.
func (e *Engine) noteUnheldTick(node *processes.Node, heldPart, tickPart string, held, input int) {
	e.afterCount(func() {
		key := heldPart + "|" + tickPart
		if e.unheldTickLogged == nil {
			e.unheldTickLogged = map[int64]string{}
		}
		if e.unheldTickLogged[node.ID] == key {
			return
		}
		e.unheldTickLogged[node.ID] = key
		log.Printf("counter delta: node %s: %d of part %s not charged -- no carrier takes it and the seat holds %d of part %s "+
			"for that part's next carrier, which keeps its hold (D12); logged once until the hold clears",
			node.CoreNodeName, input, tickPart, held, heldPart)
	})
}

// endUnheldEpisode forgets the once-per-episode note for a node whose hold has
// cleared, after the open count commits (afterCount). Caller holds countMu.
func (e *Engine) endUnheldEpisode(nodeID int64) {
	e.afterCount(func() {
		if e.unheldTickLogged != nil {
			delete(e.unheldTickLogged, nodeID)
		}
	})
}

// handleConsumeTick applies a stroke to one active-pull consume node: drain
// lineside first, then charge the cart of the stroke's part standing there, or
// log the stroke with no such cart (chargeOrLog). The caller does the A/B
// inactive-pair check. The Edge's count is the durable truth for a bin at its
// nodes, mirrored to Core by the deltas published here; a delta Core rejects
// is recorded on Core's ledger and not healed here. A count may go below zero
// (an overpack) and is not clamped: Core does not clamp, and the release
// records what the cart reads. The drain, the count write and the record are
// one change to the seat, in the count's transaction; the lineside report sees
// all of it or none (countMu, which the caller holds).
func (e *Engine) handleConsumeTick(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, tick tickScope) {
	// The draw is pieces (tickScope.consumeDraw). Lineside first: the active
	// pile of the node's primary part is parts pulled at the release, which
	// leave the station before the new bin is tapped; the remainder goes to
	// the cart, or to the ledger.
	drains, binRemainder := e.drainLinesideFirst(node.ID, claim, tick.consumeDraw(claim, e.seatRatio(runtime, claim)))
	runtime, binAttributed := e.chargeOrLog(node, runtime, claim, tick, binRemainder)

	// emitConsumeTickDeltas marks the drained piles always, and records a
	// bin delta for binAttributed — 0 when the stroke was logged, so nothing
	// reaches Core's bin for a cart that did not take it.
	e.emitConsumeTickDeltas(node, runtime, claim, drains, binAttributed)
}

// handleProduceTick applies a delta to one active-pull produce node; the
// caller does the A/B inactive-pair check, and asking for the next bin is the
// demand reconciler's sweep. A press keeps making parts until someone swaps the
// bin: without strict_pack the count passes the pack, with it
// (NodeClaim.StrictPackApplies) the bin stops at the pack and the rest is held
// for the next bin of the part. What the bin was charged reaches Core as the
// stroke's draw row (the sink's Produced records nothing). No pile is touched.
// Caller holds countMu.
func (e *Engine) handleProduceTick(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, delta int) {
	// A fill's carrier is the part it is being filled with, the claim's
	// (producedPayload): an empty arrives known-empty, so its resident part
	// would never match the hold. The consume seat's other-part rule is not a
	// produce seat's: an empty of another part takes the stroke and is
	// recorded as the claim's part with it (produceTickParts).
	runtime, _, binAttributed := e.applyHoldAndReplay(node, runtime, delta, +1, func(rt *processes.RuntimeState) tickParts {
		return produceTickParts(claim, rt)
	})

	if sink := e.deltaSink(); sink != nil && binAttributed > 0 {
		binID, _, epoch := e.binAtNode(runtime, claim)
		ev := uop.TickEvent{
			NodeID:       node.ID,
			BinID:        binID,
			PayloadCode:  producedPayload(claim),
			BinEpoch:     epoch,
			BinRemainder: binAttributed, // what the bin was charged: this tick + any replayed hold, capped by the pack
		}
		e.afterCount(func() { _ = sink.Produced(ev) })
	}
}

// producedPayload is the part a produce tick is stamped with: the part of the
// claim the tick was matched to (the claim.StyleID == delta.StyleID guard in
// handleCounterDelta), the part the press just made. Not binAtNode's resident
// payload: a produce node is delivered a known-empty carrier, so the resident
// payload is "" for the whole fill, and Core's first-delta bind
// (shingo-core/uop/applier.go), which needs a part on the wire, would never
// label the bin.
func producedPayload(claim *processes.NodeClaim) string {
	if claim == nil {
		return ""
	}
	return claim.PayloadCode
}

// ── Strict pack ──────────────────────────────────────────────────────────

// strictPackFor is the pack the strict arm caps the seat's bound bin at, or 0
// when the arm does not apply. The gate is the claim's own
// (domain.NodeClaim.StrictPackApplies, through CappedPack): the one predicate
// the release's declaration and the tile's label read too.
func strictPackFor(claim *processes.NodeClaim) int {
	return claim.CappedPack()
}

// holdDropByTick is the actor a tick-time hold_dropped row names.
const holdDropByTick = "edge:tick"

// chargeStrict writes the rule's strict charge (protocol.StrokeStrict) to a
// bound cart: one guarded statement (strictWrite) and the stroke's drops
// (backstop, foreign_hold) in the same transaction, with the cart's part where
// rename names one (writeCharge). It returns the charge as binAttributed. A refused write returns written false
// and applyHoldAndReplay re-reads once; a failed write is logged and emits
// nothing. A stopped seat's rest is set aside nowhere.
// The flip's carry (carryFlipBucket) takes the same arms, with a flip's
// outcomes. Caller holds countMu.
func (e *Engine) chargeStrict(node *processes.Node, seat processes.SeatAsRead, in protocol.StrokeInput, out protocol.StrokeOutcome,
	rename string) (bound bool, binAttributed int, written bool) {
	ok, err := e.writeCharge(node, out.Drops, rename, strictWrite(seat, in, out))
	if err != nil {
		log.Printf("counter delta: node %s: strict charge of %d (pack %d): %v", node.CoreNodeName, in.Parts, in.StrictPack(), err)
		e.countFailed(err)
		return true, 0, true
	}
	if !ok {
		return false, 0, false
	}
	if out.Stretch > 0 {
		e.noteCarrier(node, holdNoteStopped, fmt.Sprintf("%d of part %s past the bin's pack not set aside -- the seat "+
			"threw away a pile past one pack and holds nothing until another cart binds here or a person counts", out.Stretch, in.Part))
	}
	if out.Hold == 0 {
		e.endUnheldEpisode(node.ID)
	}
	return true, out.Charge, true
}

// strictWrite is a strict charge's statement (processes.ChargeSeatUOPStrict):
// the cart takes the rule's charge, decided on the count as read, which the
// statement pins, so a cap of count + charge makes it charge exactly that; the
// seat's hold becomes the rule's.
func strictWrite(seat processes.SeatAsRead, in protocol.StrokeInput, out protocol.StrokeOutcome) func(processes.DBTX) (bool, error) {
	return func(ex processes.DBTX) (bool, error) {
		return processes.ChargeSeatUOPStrict(ex, out.Charge, in.Count+out.Charge, out.Hold, out.HoldPart, seat)
	}
}

// errSeatRefused rolls back writeSeatWithDrops's transaction when the seat
// refused the write: no seat change, so no row.
var errSeatRefused = errors.New("seat changed since it was read")

// writeSeatWithDrops writes one change to a produce seat and, when it lands,
// one hold_dropped row per drop (writeSeatAndDropsIn) in one SQLite
// transaction: a crash leaves both or neither. write is the seat's guarded
// statement; a refusal writes no row. Each drop is stamped with the node and,
// when it names none, the tick as its actor, and logged after the commit.
// With no drop it is write alone. The sweep (sweepProduceHold)
// writes its drops here too; the flip carry writes through writeSeatsInTx, the
// cutover clear (cutoverClears) through its halves. Inside a count, all of it
// is the count's (countDB). Caller holds countMu.
func (e *Engine) writeSeatWithDrops(node *processes.Node, drops []protocol.HoldDropped, write func(processes.DBTX) (bool, error)) (bool, error) {
	if len(drops) == 0 {
		return write(e.countDB())
	}
	return e.writeSeatsInTx(node, drops, write)
}

// writeSeatsInTx is writeSeatWithDrops always in one transaction, drops or
// none: for a write of more than one guarded statement (the flip carry's two
// seats), which must land together or not at all. write reports false when
// any of its seats refused, and the transaction rolls back. Inside a count it
// is a savepoint of the count's transaction, so a refusal undoes it alone and
// the drops are logged after the count commits. Caller holds countMu.
func (e *Engine) writeSeatsInTx(node *processes.Node, drops []protocol.HoldDropped, write func(processes.DBTX) (bool, error)) (bool, error) {
	q := stampDrops(node, drops)
	if ct := e.countTx; ct != nil {
		ok, err := ct.savepoint(func() (bool, error) { return writeSeatAndDropsIn(ct.tx, write, q) })
		if err != nil || !ok {
			return false, err
		}
		e.afterCount(func() { dropsQueued(q) })
		return true, nil
	}
	err := e.db.InTx(func(tx *sql.Tx) error {
		ok, err := writeSeatAndDropsIn(tx, write, q)
		if err == nil && !ok {
			err = errSeatRefused
		}
		return err
	})
	if errors.Is(err, errSeatRefused) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	dropsQueued(q)
	return true, nil
}

// queuedDrops is one seat's drops, each to be written as its hold_dropped row.
type queuedDrops struct {
	seat  int64
	node  string
	drops []protocol.HoldDropped
}

// stampDrops stamps a copy of each drop with the node, the time and, when it
// names none, the tick as its actor: the stamps are the drop's hold_dropped
// row's. The caller's slice is left as it was, since a stroke's drops are its
// outcome's (protocol.StrokeOutcome.Drops), which its draw row (drawRow,
// written after the arm) records as the rule's answer. No statement.
// PIN: TestDrawRow_ItsDropsAreTheRulesAnswer
func stampDrops(node *processes.Node, drops []protocol.HoldDropped) queuedDrops {
	now := time.Now().UTC()
	drops = slices.Clone(drops)
	for i := range drops {
		drops[i].Node = node.CoreNodeName
		drops[i].OccurredAt = now
		if drops[i].CalledBy == "" {
			drops[i].CalledBy = holdDropByTick
		}
	}
	return queuedDrops{seat: node.ID, node: node.CoreNodeName, drops: drops}
}

// writeSeatAndDropsIn runs the seat's guarded write on tx and, when it lands,
// writes one hold_dropped row per drop on the same tx: its part, parts, reason
// and actor, the drop's record (holdDropRow). A refusal (the seat changed since
// it was read) wrote nothing and writes no row: false, nil.
// PIN: TestStrictPack_PastOnePackThrowsThePileAwayAndStops
func writeSeatAndDropsIn(tx *sql.Tx, write func(processes.DBTX) (bool, error), q queuedDrops) (bool, error) {
	ok, err := write(tx)
	if err != nil || !ok {
		return false, err
	}
	for _, d := range q.drops {
		if _, err := stationlog.AppendSeat(tx, stationlog.KindHoldDropped, q.seat, holdDropRow(q.seat, d)); err != nil {
			return false, err
		}
	}
	return true, nil
}

// holdDropRow is a drop's hold_dropped row: the seat, its node, the part and
// parts dropped, the drop's reason (protocol.HoldDropReason) and its actor.
func holdDropRow(seat int64, d protocol.HoldDropped) stationlog.Change {
	return stationlog.Change{Seat: seat, Node: d.Node, Part: d.PayloadCode, Parts: d.Qty, Reason: string(d.Reason),
		By: d.CalledBy}
}

// dropsQueued logs each drop, after the commit.
func dropsQueued(q queuedDrops) {
	for _, d := range q.drops {
		log.Printf("produce hold: node %s: %d of part %q dropped from the hold (%s, by %s)",
			q.node, d.Qty, d.PayloadCode, d.Reason, d.CalledBy)
	}
}

// handleABFallthrough is the safety net when no active-pull consume node took a
// process tick but an inactive paired consume node is visible: it draws the
// first such node so the count flows to lineside storage rather than being
// dropped (the pile first, then the cart of the stroke's part, or the ledger:
// chargeOrLog). The cart's share is the stroke's draw row, and the sink's
// Fallthrough marks the drained piles; no operator action or active-pull state
// surfaces a flush trigger here, so the periodic flush carries the levels.
func (e *Engine) handleABFallthrough(tick tickScope, node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim) {
	log.Printf("A/B fallthrough: no active-pull node for process %d, decrementing fallback node %s",
		tick.processID, node.Name)
	if claim == nil {
		return
	}
	// claim is the one captured in handleCounterDelta's loop, past the
	// claim.StyleID == delta.StyleID guard; requestedClaimAtNode would prefer
	// the active style's claim, which mid-changeover mis-attributes the drain
	// and the bin delta. The draw is pieces (consumeDraw).
	drains, binRemainder := e.drainLinesideFirst(node.ID, claim, tick.consumeDraw(claim, e.seatRatio(runtime, claim)))
	runtime, binAttributed := e.chargeOrLog(node, runtime, claim, tick, binRemainder)
	e.emitFallthroughDeltas(node, runtime, claim, drains, binAttributed)
}

// emitConsumeTickDeltas records the pile drains and the bin delta for one
// consume tick. Resolves the bin context via binAtNode, then delegates
// the actual emission to uop.Mutator.Consumed which locks in the
// reason taxonomy (a pile drain + consume_tick).
func (e *Engine) emitConsumeTickDeltas(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, drains map[string]int, binRemainder int) {
	sink := e.deltaSink()
	if sink == nil {
		return
	}
	binID, payload, epoch := e.binAtNode(runtime, claim)
	ev := uop.TickEvent{
		NodeID:       node.ID,
		CoreNodeName: node.CoreNodeName,
		BinID:        binID,
		PayloadCode:  payload,
		BinEpoch:     epoch,
		Drains:       drains,
		BinRemainder: binRemainder,
	}
	e.afterCount(func() { _ = sink.Consumed(ev) })
}

// emitFallthroughDeltas mirrors emitConsumeTickDeltas but routes through
// uop.Mutator.Fallthrough which tags the bin delta with ab_fallthrough
// while marking the pile drains the same way (the pile physically
// drained regardless of which side of the A/B pair the count
// attributed to).
func (e *Engine) emitFallthroughDeltas(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, drains map[string]int, binRemainder int) {
	sink := e.deltaSink()
	if sink == nil {
		return
	}
	binID, payload, epoch := e.binAtNode(runtime, claim)
	ev := uop.TickEvent{
		NodeID:       node.ID,
		CoreNodeName: node.CoreNodeName,
		BinID:        binID,
		PayloadCode:  payload,
		BinEpoch:     epoch,
		Drains:       drains,
		BinRemainder: binRemainder,
	}
	e.afterCount(func() { _ = sink.Fallthrough(ev) })
}

// binAtNode resolves a delta's bin attribution (binID, payloadCode, epoch), the
// epoch being the bin's load-lifecycle epoch that Core's dedup reads; (0, "", 0)
// when no bin is bound (active_bin_id nil), and the caller emits no bin delta.
// runtime.ActiveBinID is the bin physically at the slot, whatever order put it
// there. payloadCode is what the bin holds, since Core validates the delta
// against it: the resident payload Core sent on the delivery envelope, or the
// part a bind assumed (CarrierAssumed). It falls back to the claim only when no
// part is known (the known bit, not ""), so a known-empty carrier never takes
// the claim's part.
// PIN: TestBinAtNode_KnownEmptyCarrierDoesNotFallBackToTheClaim, TestBinAtNode_UnestablishedCarrierStillFallsBackToTheClaim
func (e *Engine) binAtNode(runtime *processes.RuntimeState, claim *processes.NodeClaim) (int64, string, int64) {
	if runtime == nil || runtime.ActiveBinID == nil {
		return 0, "", 0
	}
	claimPart := ""
	if claim != nil {
		claimPart = claim.PayloadCode
	}
	return *runtime.ActiveBinID, runtime.SeatPart(claimPart), runtime.ActiveBinEpoch
}

// drainLinesideFirst decrements the node's active lineside piles for the
// claim's parts by delta (the stroke's draw in pieces) and returns drains, the
// quantity drained per part (an empty map when none), and binRemainder, the
// pieces left for the node counter after the primary part's drain (secondary
// drains do not reduce it). The caller hands drains to the mutator, which
// marks each pile's level dirty, and binRemainder is the seat's draw
// (chargeOrLog). Only active piles drain, whatever the tick's style, until the
// cutover strands them. A multi-part claim drains each part by up to delta:
// the node counter is the primary part's cart, and the secondary piles drain
// to keep the board honest.
func (e *Engine) drainLinesideFirst(nodeID int64, claim *processes.NodeClaim, delta int) (drains map[string]int, binRemainder int) {
	drains = make(map[string]int)
	binRemainder = delta
	if delta <= 0 || claim == nil {
		return drains, binRemainder
	}

	// Primary part controls the node-counter math.
	if primary := claim.PayloadCode; primary != "" {
		drained, err := e.drainPile(nodeID, primary, delta)
		if err != nil {
			log.Printf("lineside: drain primary part %q on node %d: %v", primary, nodeID, err)
		} else {
			if drained > 0 {
				drains[primary] = drained
			}
			binRemainder = delta - drained
		}
	}

	// Secondary parts: drain independently for UI honesty. Skip if they
	// match the primary (avoids a double-drain when AllowedPayloads
	// includes the primary).
	for _, part := range claim.AllowedPayloads() {
		if part == "" || part == claim.PayloadCode {
			continue
		}
		drained, err := e.drainPile(nodeID, part, delta)
		if err != nil {
			log.Printf("lineside: drain secondary part %q on node %d: %v", part, nodeID, err)
			continue
		}
		if drained > 0 {
			drains[part] = drained
		}
	}
	return drains, binRemainder
}

// drainPile drains up to delta of part from the node's active pile and, when
// it drained any, writes the pile drain's row (stationlog.KindPileDrain) on
// the same handle (countDB: the count's transaction inside one). A failed
// statement fails the open count. Caller holds countMu.
func (e *Engine) drainPile(nodeID int64, part string, delta int) (int, error) {
	drained, err := lineside.Drain(e.countDB(), nodeID, part, delta)
	if err == nil && drained > 0 {
		_, err = stationlog.Append(e.countDB(), stationlog.KindPileDrain, stationlog.Change{
			Seat: nodeID, Part: part, Parts: int64(drained), Reason: e.drainReason()})
	}
	if err != nil {
		e.countFailed(err)
	}
	return drained, err
}

// drainReason is why a pile drained: the lift's late strokes ("lift"), in the
// pickup's word, else a count's stroke ("stroke").
func (e *Engine) drainReason() string {
	if ct := e.countTx; ct == nil || ct.word == stationlog.WordPickup {
		return "lift"
	}
	return "stroke"
}
