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
	storemsg "shingoedge/store/messaging"
	"shingoedge/store/processes"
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
	process, err := e.db.GetProcess(processID)
	if err != nil {
		process = nil
	}
	styles := store.ClaimStyleIDs(process)
	if !slices.Contains(styles, tickStyleID) {
		styles = append(styles, tickStyleID)
	}
	claims, err := e.db.NodeClaimsForStyles(styles)
	if err != nil {
		claims = nil
	}
	runtimes, err := e.db.ProcessNodeRuntimes(nodeIDsOf(nodes))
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
// safety net handleABFallthrough.
func (e *Engine) handleCounterDelta(delta CounterDeltaEvent) {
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

	nodes, err := e.db.ListProcessNodesByProcess(delta.ProcessID)
	if err != nil {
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
	// tick draws no cart: its draw goes to the holds ledger. An off-plan tick,
	// or a hold's release (tickRelease), charges only a node whose bound
	// carrier is the tick's style's part; the other shares go to the ledger.
	catid string
	kind  plc.TickKind
	// unit is what delta counts: counted cycles (a stroke, a held or
	// off-plan share's release), which a consume spot multiplies by its
	// part's pieces per cycle, or pieces (a "no cart" row's release, whose
	// quantity is what the cart did not give), drawn as they are.
	unit drawUnit
}

// drawUnit is what a walk's delta counts (tickScope.unit).
type drawUnit int

const (
	// drawCycles: the counter's step, or a ledger share kept in strokes. The
	// zero value: every stroke the PLC counts.
	drawCycles drawUnit = iota
	// drawPieces: a "no cart" row's quantity, already pieces.
	drawPieces
)

// consumeDraw is the pieces this tick takes at a consume spot of claim: the
// step times the ratio of the bin at the seat (ratio, Engine.seatRatio;
// NodeClaim.ConsumeDrawAt), or the pieces a "no cart" row's release carries. A
// produce spot never reads it.
func (t tickScope) consumeDraw(claim *processes.NodeClaim, ratio int) int {
	if t.unit == drawPieces {
		return t.delta
	}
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
	if r := e.stationService.PartRatio(part); r > 0 {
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

		// An off-plan or release share is decided where the tick would be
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
				// tick's style's claim, not a re-derived one (R43-1).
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

// heldForItsPart holds the share of an off-plan tick or a hold's release at a
// node whose cart is not the tick's style's part, or that has no cart: such a
// tick charges only a cart of its part (and never the seat hold). qty is the
// node's share: the step, or a produce spot's part of it (produceShares).
// Reports whether it held the share.
func (e *Engine) heldForItsPart(tick tickScope, qty int, process *processes.Process, node *processes.Node,
	runtime *processes.RuntimeState, claim *processes.NodeClaim, claims *store.NodeClaimSet) bool {
	if (tick.kind != plc.TickOffPlan && tick.kind != tickRelease) || carrierIsPart(process, node, runtime, claim, claims) {
		return false
	}
	if qty > 0 {
		e.holdCatidDraw(tick, node.ID, claim.PayloadCode, qty)
	}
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
// pieces went. A Charge's preview reads produceShares and says nothing.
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
	// heldShares: an off-plan tick's or a release's shares held in the
	// ledger.
	heldShares int
}

// charged is how many positions the tick was charged to.
func (a tickAttribution) charged() int {
	return a.consumeTicks + a.produceTicks + a.fallthroughTicks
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
// a position whose cart is another part, a held stroke's share at every
// position counted here (walkTick, holdHeldTick). With no identity (no
// monitor, identity none, a stale read) the stroke is the active style's.
func (e *Engine) handleLineCounterDelta(ev LineCounterDeltaEvent) {
	if ev.ProcessID == 0 || ev.CounterID == 0 || ev.Delta <= 0 {
		log.Printf("ERROR: station counter delta malformed, dropped: counter=%d process=%d delta=%d",
			ev.CounterID, ev.ProcessID, ev.Delta)
		return
	}
	all, err := e.db.ListProcessNodesByProcess(ev.ProcessID)
	if err != nil {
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
		p, err := e.db.GetProcess(ev.ProcessID)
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

// holdHeldTick puts a held stroke's draw in the ledger, counted in the walk's
// account. The cell counter's stroke is the whole draw (node 0); a station's
// is each position counted at it, its own row (payload ""), never the cell's
// node-0 row: a release of a node-0 hold walks the cell counter's positions,
// not the station's. A station position is held under the tick's style's
// claim, else the running or the target style's: a held stroke's part is no
// style's, and a position only the target claims (its cart landed early)
// holds its share like any other. One neither claims holds nothing and is
// named in the unattributed line.
func (e *Engine) holdHeldTick(process *processes.Process, nodes []processes.Node, claims *store.NodeClaimSet, tick tickScope, attr *tickAttribution) {
	if tick.counter == 0 {
		e.holdCatidDraw(tick, 0, "", tick.delta)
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
			e.holdCatidDraw(tick, nodes[i].ID, "", tick.delta)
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
// the walk's account; an off-plan or release share there is held instead when
// the cart is not its part (heldForItsPart).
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
		fresh, err := e.db.GetProcessNodeRuntime(node.ID)
		if err != nil || fresh == nil {
			log.Printf("counter delta: node %s: the seat changed since the tick read it and cannot be re-read (%v); %d not charged or held",
				node.CoreNodeName, err, input)
			return rt, false, 0
		}
		rt = fresh
	}
}

// chargeOrHold is one attempt of applyHoldAndReplay on the seat as rt holds
// it. written is false only when the seat refused the write (it changed since
// rt was read); a failed statement is logged and counts as written, as before.
func (e *Engine) chargeOrHold(node *processes.Node, rt *processes.RuntimeState, input, sign int, parts tickParts) (bound bool, binAttributed int, written bool) {
	seat := processes.SeatAsReadOf(rt)
	held := int(rt.PendingUOPDelta)
	if held == 0 {
		e.endUnheldEpisode(node.ID)
	}
	if rt.ActiveBinID != nil && !rt.HoldStopped {
		// A stopped seat keeps its note (holdNoteStopped) across bound strokes
		// until the stop is lifted, so it is logged once, not per stroke.
		e.endCarrierNote(node.ID)
	}
	if rt.ActiveBinID != nil && parts.pack > 0 {
		return e.chargeStrict(node, rt, input, parts)
	}
	if rt.ActiveBinID != nil {
		binAttributed = input
		replay := held != 0 && holdIsOf(rt.PendingUOPPayload, parts.carrier)
		if replay {
			binAttributed = input + held
		}
		noBin := e.noBinRows(node.ID)
		ok, err := e.writeSeatWithDrops(node, noBin, func(ex processes.DBTX) (bool, error) {
			return processes.ChargeSeatUOP(ex, node.ID, sign*binAttributed, replay, seat)
		})
		if err != nil {
			log.Printf("update UOP for node %d (replay %t): %v", node.ID, replay, err)
			return true, binAttributed, true
		}
		if !ok {
			return false, 0, false
		}
		e.endNoBinEpisode(node.ID, noBin)
		if replay {
			e.endUnheldEpisode(node.ID)
		}
		return true, binAttributed, true
	}
	if input == 0 {
		return false, 0, true
	}
	if rt.HoldStopped {
		// After a throw-away the seat sets nothing aside, carrier coming or
		// not, until another cart binds here or a person enters a count.
		// The stroke joins the no-cart stretch.
		e.noteCarrier(node, holdNoteStopped, fmt.Sprintf("%d of part %s not set aside -- the seat threw away a pile "+
			"past one pack and holds nothing until another cart binds here or a person counts", input, parts.tick))
		e.noteNoBinStroke(node.ID, parts.tick, input)
		return false, 0, true
	}
	if !e.carrierComing(node) {
		hold, pastPack := betweenBins(rt, parts.tick, parts.holdCap, input)
		if pastPack {
			return e.throwAwayUnbound(node, rt, input, parts.tick, true)
		}
		if !hold {
			return e.dropPileAndLogTick(node, rt, input, parts.tick)
		}
	}
	if held == 0 || holdIsOf(rt.PendingUOPPayload, parts.hold) {
		if parts.holdCap > 0 && held+input > parts.holdCap {
			// With a carrier coming the pile never grows past one pack.
			return e.throwAwayUnbound(node, rt, input, parts.tick, false)
		}
		noBin := e.noBinRows(node.ID)
		ok, err := e.writeSeatWithDrops(node, noBin, func(ex processes.DBTX) (bool, error) {
			return processes.HoldSeatUOP(ex, node.ID, input, parts.hold, seat)
		})
		if err != nil {
			log.Printf("hold pending UOP for node %d: %v", node.ID, err)
			return false, 0, true
		}
		if ok {
			e.endNoBinEpisode(node.ID, noBin)
		}
		return false, 0, ok
	}
	e.sendNoBinEpisode(node, holdDropByTick)
	e.noteUnheldTick(node, rt.PendingUOPPayload, parts.tick, held, input)
	return false, 0, true
}

// tickParts is what applyHoldAndReplay compares for one produce tick.
type tickParts struct {
	// tick is the part the tick is of: the matched claim's part, for the
	// log line.
	tick string
	// hold is the part a hold written for this tick records, and the part an
	// existing hold must be of for the tick to join it: the tick's part.
	hold string
	// carrier is the part of the bound carrier, as the tick's bin delta is
	// stamped (the claim's part for a fill). A hold replays onto the carrier
	// only when it is of this part.
	carrier string
	// pack is the bound bin's cap when the strict arm applies to the seat as
	// read (strictPackFor), else 0. Carried per attempt like the parts, so a
	// retry after a refused write decides it again on the fresh row.
	pack int
	// holdCap is the most the seat may set aside (holdCap: the claim's
	// UOPCapacity whether or not strict_pack is set), on every arm.
	holdCap int
}

// carrierIsPart reports whether the node's bound carrier is the claim's part:
// the part the seat records (known, or assumed at its bind), else
// the ACTIVE style's claim's part there (never the tick's own claim's, which
// would always match). A seat records no part only where its bind had no claim
// part to assume, so the fallback is today's. An empty seat has no carrier of
// any part.
func carrierIsPart(process *processes.Process, node *processes.Node, rt *processes.RuntimeState,
	claim *processes.NodeClaim, claims *store.NodeClaimSet) bool {
	if rt == nil || rt.ActiveBinID == nil {
		return false
	}
	part := string(rt.LinesidePayloadCode)
	if !rt.PartRecorded() {
		part = ""
		if process != nil && process.ActiveStyleID != nil {
			if active := claims.Resolve(process, node, store.ExactStyle(*process.ActiveStyleID)); active != nil {
				part = active.PayloadCode
			}
		}
	}
	return part != "" && claimTakes(claim, part)
}

// claimTakes reports whether a carrier of part is the claim's part: its
// primary or an allowed alternate (AllowedPayloads).
func claimTakes(claim *processes.NodeClaim, part string) bool {
	return claim != nil && (part == claim.PayloadCode || slices.Contains(claim.AllowedPayloads(), part))
}

// recordedOtherPart is the consume stroke's other-part rule (chargeOrLog): the
// seat's bound carrier records a part the claim does not take, known or assumed
// at its bind, a known-empty carrier included, so the stroke does not draw it
// and is logged. A cart assumed the departing part (bound under it) takes no
// incoming stroke, before the flip and after it alike: the flip moves no seat.
// A carrier that records no part is taken as the claim's part.
func recordedOtherPart(rt *processes.RuntimeState, claim *processes.NodeClaim) bool {
	return rt != nil && rt.ActiveBinID != nil && rt.PartRecorded() && !claimTakes(claim, string(rt.LinesidePayloadCode))
}

// holdIsOf reports whether a hold recorded as heldPart may take, or replay
// onto, part. "" is a hold from before the part was recorded, which goes
// anywhere, as every hold did then.
func holdIsOf(heldPart, part string) bool {
	return heldPart == "" || heldPart == part
}

// noteUnheldTick logs, once per episode, a tick neither charged nor held
// because the seat holds another part's ticks. The episode is the pair
// of parts at this node; it ends when the hold clears. Caller holds countMu.
func (e *Engine) noteUnheldTick(node *processes.Node, heldPart, tickPart string, held, input int) {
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
}

// endUnheldEpisode forgets the once-per-episode note for a node whose hold has
// cleared. Caller holds countMu.
func (e *Engine) endUnheldEpisode(nodeID int64) {
	if e.unheldTickLogged != nil {
		delete(e.unheldTickLogged, nodeID)
	}
}

// handleConsumeTick applies a stroke to one active-pull consume node: drain
// lineside first, then charge the cart of the stroke's part standing there, or
// log the stroke with no such cart (chargeOrLog). The caller does the A/B
// inactive-pair check. The Edge's count is the durable truth for a bin at its
// nodes, mirrored to Core by the deltas published here; a delta Core rejects
// is recorded on Core's ledger and not healed here. A count may go below zero
// (an overpack) and is not clamped: Core does not clamp, and the release
// records what the cart reads.
func (e *Engine) handleConsumeTick(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, tick tickScope) {
	// The drain, the count write and the record are one change to the seat;
	// the lineside report must see all of it or none (countMu).
	e.countMu.Lock()
	defer e.countMu.Unlock()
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
// for the next bin of the part. It emits BinUOPDelta(produce_tick) for what
// the bin was charged (nothing at 0). No pile is touched.
func (e *Engine) handleProduceTick(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, delta int) {
	// Hold-and-replay: increment the bin at the slot, or hold the parts for
	// the next bin when none is bound. The count write and the record are one
	// change to the seat, so the lineside report sees both or neither
	// (countMu).
	e.countMu.Lock()
	// A fill's carrier is the part it is being filled with, the claim's
	// (producedPayload): an empty arrives known-empty, so its resident part
	// would never match the hold. The consume seat's other-part rule is not a
	// produce seat's (tickParts).
	part, pack, capN := producedPayload(claim), strictPackFor(claim), holdCap(claim)
	runtime, _, binAttributed := e.applyHoldAndReplay(node, runtime, delta, +1, func(*processes.RuntimeState) tickParts {
		return tickParts{tick: part, hold: part, carrier: part, pack: pack, holdCap: capN}
	})

	if sink := e.deltaSink(); sink != nil && binAttributed > 0 {
		binID, _, epoch := e.binAtNode(runtime, claim)
		payload := producedPayload(claim)
		_ = sink.Produced(uop.TickEvent{
			NodeID:       node.ID,
			BinID:        binID,
			PayloadCode:  payload,
			BinEpoch:     epoch,
			BinRemainder: binAttributed, // what the bin was charged: this tick + any replayed hold, capped by the pack
		})
	}
	e.countMu.Unlock()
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

// strictSplit is one strict tick's division of the seat: what is offered to
// the bin (avail), what the bin takes (charge), the pile the seat keeps (hold
// of holdPart, before the stroke's rest joins it), the stroke's part no bin
// takes (rest), whether the pile with that rest would pass one pack (past) and
// what was dropped on the way (drops).
type strictSplit struct {
	avail, charge, hold, rest int
	holdPart                  string
	foreign, past             bool
	drops                     []protocol.HoldDropped
}

// splitStrict divides one tick on a bound strict seat, from the seat as read:
// count is the bin's count, held and heldPart the hold, part the tick's part,
// pack the bin's cap (strictPackFor) and capN the hold's (holdCap). Pure. The
// bin takes max(0, min(avail, pack-count)), so a count at or past the pack
// takes 0. A hold of another part is not offered (foreign; chargeStrict drops
// the rest as foreign_hold). A hold of the part larger than the pack is dropped
// whole (backstop). Otherwise the hold is offered with the tick, pile first;
// past reports that together they would pass one pack (chargeStrict throws the
// pile away), else they are held together under the tick's part.
func splitStrict(count, held int, heldPart, part string, input, pack, capN int) strictSplit {
	room := max(0, pack-count)
	if held != 0 && !holdIsOf(heldPart, part) {
		s := strictSplit{avail: input, charge: min(input, room), hold: held, holdPart: heldPart, foreign: true}
		s.rest = input - s.charge
		return s
	}
	pile := held
	var s strictSplit
	if held > capN {
		s.drops = append(s.drops, protocol.HoldDropped{PayloadCode: heldPart, Qty: int64(held), Reason: protocol.HoldDropBackstop})
		pile = 0
	}
	s.avail = input + pile
	s.charge = min(s.avail, room)
	fromPile := min(pile, s.charge)
	s.hold, s.rest = pile-fromPile, input-(s.charge-fromPile)
	if s.hold > 0 {
		s.holdPart = heldPart
	}
	s.past = s.hold+s.rest > capN
	return s
}

// chargeStrict is chargeOrHold's arm for a bound bin under strict_pack: one
// guarded statement (processes.ChargeSeatUOPStrict) and, when something fits
// nowhere, its hold_dropped rows in the same transaction (writeSeatWithDrops).
// It returns the charged amount as binAttributed. A refused write returns
// written false and applyHoldAndReplay re-reads once; a failed write is logged
// and emits nothing. What the bin does not take of the stroke joins the
// no-cart stretch on a stopped seat, is dropped beside another part's hold
// (foreign_hold), throws the pile away and stops the seat when it would pass
// one pack (throwAwayPile), and is otherwise held for the next bin of the part.
func (e *Engine) chargeStrict(node *processes.Node, rt *processes.RuntimeState, input int, parts tickParts) (bound bool, binAttributed int, written bool) {
	s := splitStrict(rt.RemainingUOPCached, int(rt.PendingUOPDelta), rt.PendingUOPPayload, parts.tick, input, parts.pack, parts.holdCap)
	seat := processes.SeatAsReadOf(rt)
	charge := func(hold int, holdPart string) func(processes.DBTX) (bool, error) {
		return func(ex processes.DBTX) (bool, error) {
			return processes.ChargeSeatUOPStrict(ex, node.ID, s.avail, parts.pack, hold, holdPart, seat)
		}
	}
	toStretch := 0
	switch {
	case rt.HoldStopped:
		toStretch = s.rest
	case s.foreign:
		if s.rest > 0 {
			s.drops = append(s.drops, protocol.HoldDropped{PayloadCode: parts.tick, Qty: int64(s.rest), Reason: protocol.HoldDropForeignHold})
		}
	case s.past:
		switch committed, written := e.throwAwayPile(node, s.hold, s.holdPart, parts.tick, s.rest, s.drops, charge(0, "")); {
		case !written:
			return false, 0, false
		case !committed:
			return true, 0, true // the count did not move: nothing is emitted
		}
		return true, s.charge, true
	default:
		s.hold += s.rest
		if s.hold > 0 {
			s.holdPart = parts.tick
		}
	}
	var noBin []protocol.HoldDropped
	if toStretch == 0 {
		noBin = e.noBinRows(node.ID)
	}
	ok, err := e.writeSeatWithDrops(node, append(s.drops, noBin...), charge(s.hold, s.holdPart))
	if err != nil {
		log.Printf("counter delta: node %s: strict charge of %d (pack %d): %v", node.CoreNodeName, input, parts.pack, err)
		return true, 0, true
	}
	if !ok {
		return false, 0, false
	}
	e.endNoBinEpisode(node.ID, noBin)
	if toStretch > 0 {
		e.noteCarrier(node, holdNoteStopped, fmt.Sprintf("%d of part %s past the bin's pack not set aside -- the seat "+
			"threw away a pile past one pack and holds nothing until another cart binds here or a person counts", toStretch, parts.tick))
		e.noteNoBinStroke(node.ID, parts.tick, toStretch)
	}
	if s.hold == 0 {
		e.endUnheldEpisode(node.ID)
	}
	return true, s.charge, true
}

// errSeatRefused rolls back writeSeatWithDrops's transaction when the seat
// refused the write: no seat change, so no message.
var errSeatRefused = errors.New("seat changed since it was read")

// writeSeatWithDrops writes one change to a produce seat and, when it lands,
// one hold_dropped message per drop (protocol.SubjectHoldDropped) in one SQLite
// transaction: a crash leaves both or neither. write is the seat's guarded
// statement; a refusal writes no message. Each drop is stamped with the node,
// the time and, when it names none, the tick as its actor, and logged after
// the commit. With no drop it is write alone, outside a transaction. The
// sweep (sweepProduceHold) writes its drops here too; the flip carry
// (carryFlipBucket) and the cutover clear (cutoverClears) use its halves
// (holdDrops, writeSeatAndDropsIn, dropsQueued). Caller holds countMu.
func (e *Engine) writeSeatWithDrops(node *processes.Node, drops []protocol.HoldDropped, write func(processes.DBTX) (bool, error)) (bool, error) {
	if len(drops) == 0 {
		return write(e.db.DB)
	}
	return e.writeSeatsInTx(node, drops, write)
}

// writeSeatsInTx is writeSeatWithDrops always in one transaction, drops or
// none: for a write of more than one guarded statement (the flip carry's two
// seats), which must land together or not at all. write reports false when
// any of its seats refused, and the transaction rolls back. Caller holds
// countMu.
func (e *Engine) writeSeatsInTx(node *processes.Node, drops []protocol.HoldDropped, write func(processes.DBTX) (bool, error)) (bool, error) {
	q, err := e.holdDrops(node, drops)
	if err != nil {
		return false, err
	}
	err = e.db.InTx(func(tx *sql.Tx) error {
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

// queuedDrops is one seat's hold_dropped rows, built and ready to enqueue.
type queuedDrops struct {
	node    string
	drops   []protocol.HoldDropped
	envs    [][]byte
	msgType string
}

// holdDrops stamps each drop with the node, the time and, when it names none,
// the tick as its actor, and builds its envelope
// (orders.Manager.HoldDroppedEnvelope). No statement.
func (e *Engine) holdDrops(node *processes.Node, drops []protocol.HoldDropped) (queuedDrops, error) {
	q := queuedDrops{node: node.CoreNodeName, drops: drops, envs: make([][]byte, len(drops))}
	now := time.Now().UTC()
	for i := range drops {
		drops[i].Node = node.CoreNodeName
		drops[i].OccurredAt = now
		if drops[i].CalledBy == "" {
			drops[i].CalledBy = holdDropByTick
		}
		env, mt, err := e.orderMgr.HoldDroppedEnvelope(drops[i])
		if err != nil {
			return q, err
		}
		q.envs[i], q.msgType = env, mt
	}
	return q, nil
}

// writeSeatAndDropsIn runs the seat's guarded write on tx and, when it lands,
// enqueues the drops' rows on the same tx. A refusal (the seat changed since it
// was read) wrote nothing and enqueues nothing: false, nil.
func writeSeatAndDropsIn(tx *sql.Tx, write func(processes.DBTX) (bool, error), q queuedDrops) (bool, error) {
	ok, err := write(tx)
	if err != nil || !ok {
		return false, err
	}
	for _, env := range q.envs {
		if _, err := store.EnqueueOutboxIn(tx, env, q.msgType); err != nil {
			return false, fmt.Errorf("queue hold_dropped: %w", err)
		}
	}
	return true, nil
}

// dropsQueued wakes the drainer and logs each drop, after the commit.
func dropsQueued(q queuedDrops) {
	if len(q.drops) == 0 {
		return
	}
	storemsg.NotifyEnqueued()
	for _, d := range q.drops {
		log.Printf("produce hold: node %s: %d of part %q dropped from the hold (%s, by %s); hold_dropped queued for Core",
			q.node, d.Qty, d.PayloadCode, d.Reason, d.CalledBy)
	}
}

// handleABFallthrough is the safety net when no active-pull consume node took a
// process tick but an inactive paired consume node is visible: it draws the
// first such node so the count flows to lineside storage rather than being
// dropped (the pile first, then the cart of the stroke's part, or the ledger:
// chargeOrLog). It emits BinUOPDelta(ab_fallthrough) against that node's bin
// and marks its drained piles; no operator action or active-pull state
// surfaces a flush trigger here, so the periodic flush carries the change.
func (e *Engine) handleABFallthrough(tick tickScope, node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim) {
	log.Printf("A/B fallthrough: no active-pull node for process %d, decrementing fallback node %s",
		tick.processID, node.Name)
	if claim == nil {
		return
	}
	e.countMu.Lock() // one change to the seat, as in handleConsumeTick
	defer e.countMu.Unlock()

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
	_ = sink.Consumed(uop.TickEvent{
		NodeID:       node.ID,
		CoreNodeName: node.CoreNodeName,
		BinID:        binID,
		PayloadCode:  payload,
		BinEpoch:     epoch,
		Drains:       drains,
		BinRemainder: binRemainder,
	})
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
	_ = sink.Fallthrough(uop.TickEvent{
		NodeID:       node.ID,
		CoreNodeName: node.CoreNodeName,
		BinID:        binID,
		PayloadCode:  payload,
		BinEpoch:     epoch,
		Drains:       drains,
		BinRemainder: binRemainder,
	})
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
// marks each pile's level dirty, and binRemainder becomes a BinUOPDelta. Only
// active piles drain, whatever the tick's style, until the cutover strands
// them. A multi-part claim drains each part by up to delta: the node counter
// is the primary part's cart, and the secondary piles drain to keep the board
// honest.
func (e *Engine) drainLinesideFirst(nodeID int64, claim *processes.NodeClaim, delta int) (drains map[string]int, binRemainder int) {
	drains = make(map[string]int)
	binRemainder = delta
	if delta <= 0 || claim == nil {
		return drains, binRemainder
	}

	// Primary part controls the node-counter math.
	if primary := claim.PayloadCode; primary != "" {
		drained, err := e.db.DrainLinesideBucket(nodeID, primary, delta)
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
		drained, err := e.db.DrainLinesideBucket(nodeID, part, delta)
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
