// operator_changeover_start.go — kick off a changeover.
//
// StartProcessChangeover logs the stock advisory, calls planChangeover
// (see operator_changeover_plan.go), REFUSES if a participating node still
// has an order in flight, creates the changeover row via changeoverService,
// and emits all robot orders with embedded waits.

package engine

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/engine/changeover"
	ordermgr "shingoedge/orders"
	"shingoedge/store/processes"
)

// changeoverBlockerFor renders the operator-facing sentence for one blocking
// order. Each status names its own remedy, because "in flight" is the same
// sentence for four different situations and only one of them is "wait, it is
// coming" — an operator told that about a faulted order waits for a robot that
// is not on its way.
//
// A staged order of a part the changeover replaces (partChanges: the incoming
// style's claim at the node does not take its part) is a swap of the outgoing
// part, staged before the new one was confirmed; released, it lands the
// outgoing part, and the changeover's own leg then takes it away again — two
// trips per position. Its remedy is Cancel (decision 49).
func changeoverBlockerFor(nodeName string, orderID int64, status protocol.Status, partChanges bool) string {
	switch status {
	case protocol.StatusStaged:
		remedy := "Release the wait"
		if partChanges {
			remedy = "Cancel it"
		}
		return fmt.Sprintf("%s: order %d is staged — a robot is holding a bin there. "+
			"%s, then start the changeover", nodeName, orderID, remedy)
	case protocol.StatusFaulted:
		return fmt.Sprintf("%s: order %d faulted mid-move and still holds its bin. "+
			"Needs maintenance or a team lead — it is not clearable from this screen",
			nodeName, orderID)
	default:
		// dispatched / in_transit: a carrier really is on its way. This is the
		// only case where "wait and press again" is the whole answer, and it is
		// the case the old blanket wording was written for.
		return carrierOnItsWay(nodeName, orderID, status)
	}
}

// carrierOnItsWay is the sentence for an order whose carrier is moving: one on
// its way to land, or one released to lift the node's bin, which is leaving.
func carrierOnItsWay(nodeName string, orderID int64, status protocol.Status) string {
	return fmt.Sprintf("%s: order %d is %s — a carrier is on its way. "+
		"Wait for it to land, then start the changeover", nodeName, orderID, status)
}

// blockNodeSet is every node the changeover physically ACTS ON: the CHANGED diff
// nodes, plus the indexed_over press-index positions.
//
// The positions are the Hopkinsville blind spot — the removed AbortNodeOrders sweep
// missed orders 1249/1251 "only because it walks plan.diffs (the task nodes)"
// while they were delivering to PLN_02 and PLN_05, and the gate that replaced it
// inherited the same walk. A robot is physically traversing those positions, so
// they block.
//
// SituationUnchanged NODES ARE NOT IN THIS SET, and this is a correction. They
// were, on the claim that "a carrier moving toward an unchanged node of this
// process is still a carrier the changeover will collide with." That is not
// true: at an unchanged node the changeover does nothing — no evacuation, no
// supply leg, no claim change — so a carrier landing there collides with
// nothing. The claim went unchallenged while the gate read runtime pointers,
// which almost never held those orders; keying the gate on destination made it
// see them and turned every cell's ordinary production traffic into a reason a
// changeover elsewhere in the process could not start.
//
// TestScenario_ReleaseIsChangeoverIndependent is the invariant, and it is a real
// product requirement rather than a test artefact: an operator changing over
// node A must not be blocked by a normal order in flight to node B.
//
// This makes the set equal to cancelNodeSet plus the positions — but they stay two
// functions, because the positions are exactly what must never be cancelled.
//
// plan.participants, not ListChangeoverParticipants: the changeover row does not
// exist yet when the gate runs (Create is below, the gate above it), so there is
// no changeoverID to read by. The in-memory set is built in planChangeover.
func blockNodeSet(plan *changeoverPlan) []string {
	changed := make(map[string]bool, len(plan.diffs))
	for _, d := range plan.diffs {
		if d.CoreNodeName == "" || !changesNode(d) {
			continue
		}
		changed[d.CoreNodeName] = true
	}
	out := make([]string, 0, len(plan.participants))
	for _, p := range plan.participants {
		if p.CoreNodeName == "" {
			continue
		}
		if p.Role == domain.ParticipantRoleIndexedOver || changed[p.CoreNodeName] {
			out = append(out, p.CoreNodeName)
		}
	}
	// Every keep-staged spot either style names: a refill already with the fleet
	// refuses START. It is the half of "nothing is coming to the spot when START
	// decides it" that the cancel below cannot give (cancelNodeSet aborts the
	// half not yet flown). A start that let one through would build its leg as a
	// market swap staging on a spot a refill is about to land on, and the keeper
	// waits for a leg that drops there: the two would hold each other for good.
	// Pinned by TestKeepStagedChangeover_AFlyingRefillRefusesStart.
	return append(out, keepStagedSpotNames(plan.fromClaims, plan.toClaims)...)
}

// cancelNodeSet is the CHANGED diff nodes and the keep-staged spots — deliberately
// narrower than blockNodeSet, and they must stay two separately named functions.
//
// A spot is in it whether or not its line changes: a refill not yet with the
// fleet is cancelled here, so that when START decides the spot nothing is
// coming to it (blockNodeSet refuses one already flown). A refill still wanted
// by a keep-staged claim is not lost: the keeper orders it again for the claim
// the spot is kept for (keptFor) at its next decision point after START lets go
// of the cell's lock, at the latest the next level sweep
// (TestKeepStagedOneOwner_AStartThatAbortsARefillLeavesTheKeeperArmed). Not as
// START lets go: the pass the cancelled refill's end asked for is turned away by
// START's lock, and START drops it (letGoDecided,
// TestKeepStagedOneOwner_AChangeoverDropsOnlyThePassesOnItsSpots). Pinned by
// TestKeepStagedChangeover_AQueuedRefillIsCancelledAtStart.
//
// Widening the BLOCK to a position is safe: it says "not yet", the operator presses
// again. Widening the CANCEL to one is the Hopkinsville deadlock — and widening
// it to a SituationUnchanged node is a second, quieter bug: the incoming style
// still claims that payload at that node, so the order is still wanted and
// cancelling it would starve the cell the changeover is meant to keep running.
//
// One shared variable here would be one edit away from either.
func cancelNodeSet(plan *changeoverPlan) []string {
	// And the keep-staged spots: a refill not yet with the fleet is cancelled
	// rather than left to land a spare for the outgoing style, and to be counted
	// as coming for the incoming one.
	return append(changingNodeSet(plan), keepStagedSpotNames(plan.fromClaims, plan.toClaims)...)
}

// changingNodeSet is the CHANGED diff nodes alone: the nodes whose bin the
// changeover's own swaps lift. An order with a lift still ahead at one of them
// wants the same bin (orderLiftAheadAt). Not the keep-staged spots, whose
// decision already counts a return with the fleet as the spare leaving
// (readsLessLeaving). A press's dependent positions are in it only as the
// fanned-out per-position diff nodes they become; the start's one cancel of
// orders AT them is a queued swap's clear and prime (chainOrder).
func changingNodeSet(plan *changeoverPlan) []string {
	out := make([]string, 0, len(plan.diffs))
	for _, diff := range plan.diffs {
		if !changesNode(diff) || diff.CoreNodeName == "" {
			continue
		}
		out = append(out, diff.CoreNodeName)
	}
	return out
}

// changesNode is whether the changeover changes what a node runs: every diff
// but an Unchanged one, AND an AlreadyDone one. A node that already holds the
// incoming part moves nothing, but the styles still differ there, so an order
// the outgoing style left at it is exactly the order the start must cancel or
// wait for — left alone, it would deliver the old part onto a node the new
// style runs. The "still wanted" reasoning above holds only for a node whose
// claims are the same.
func changesNode(d ChangeoverNodeDiff) bool {
	return d.Situation != SituationUnchanged || d.AlreadyDone || d.NothingToTake
}

// cancelPreDispatchAtParticipants cancels every PRE-DISPATCH order sitting at a
// node this changeover touches, and returns the ids it terminated.
//
// An operator starting a changeover is direct communication that the line is
// going a different direction. A pre-dispatch order has no carrier assigned, so
// leaving it alive serves nobody: it survives the cutover holding a claim on the
// outgoing style's payload, and eventually delivers material to a cell that
// stopped running that style hours ago.
//
// WHY THIS IS SAFE WHERE THE SWEEP IT RESEMBLES WAS NOT. An AbortNodeOrders
// sweep used to run here and was removed (8553178a) because it cancelled BY
// NODE. On a press-index swap the in-flight legs are frequently carrying the
// very empty carriers the changeover's own index legs are about to pick up, and
// cancelling those mid-delivery leaves the index legs waiting for bins that are
// never coming — a permanent deadlock (HK 2026-07-28: orders 1249/1251 escaped
// it only by accident). This cancels BY STATUS, scoped to the statuses
// protocol.ChangeoverStartActionFor calls Cancel, none of which can hold a
// carrier. Same operation, different rule, and the rule is the entire difference.
//
// THE STATUS SET COMES FROM THE SHARED CLASSIFIER, NOT FROM IsPreDispatch. It
// used to come from IsPreDispatch and that was the SNF2 defect of 30 July: that
// predicate answers the fulfillment scanner's question ("is this a retryable
// acquisition state"), which excludes submitted and acknowledged, and an order
// sitting in either when a changeover started survived it. Two styles were then
// live against one node. The classifier answers THIS question and the block gate
// reads the same function, so the two halves cannot disagree about a status.
//
// NO LOADER CARVE-OUT, AND THERE MUST NOT BE ONE. Earlier revisions of this
// design carried a swap-mode clause to spare threshold L1s and operator
// REQUEST EMPTY orders. It was deleted rather than written: loaders do not
// change over. domain.Loader carries no style, no active_style_id and no swap
// mode; plan.diffs is built from style claims, so a loader node cannot enter the
// set in the first place. The invariant is asserted in
// TestChangeoverPlan_ParticipantsNeverContainALoaderNode — an assertion about
// the node set, which is where the truth lives, rather than a special case here
// that would quietly become load-bearing.
//
// Best-effort per order: one failure is logged and the rest proceed. A changeover
// half-cleared is not worse than one not cleared at all, and refusing to start
// over a single stuck abort would put the operator back where they were.
//
// live is the live orders START read once (ListActiveOrders), handed to SEND
// BACK's step and to this; sendBack is the SEND BACK orders that step found
// unmoved at a changing press's outside, aborted here with the rest, once.
func (e *Engine) cancelPreDispatchAtParticipants(plan *changeoverPlan, live []domain.Order, sendBack []int64) []int64 {
	c := e.newStartCancel()
	for _, id := range sendBack {
		c.abort(id, changeoverStartCancelReason+" (SEND BACK)")
	}
	nodes := cancelNodeSet(plan)
	if len(nodes) == 0 {
		return c.cancelled
	}
	chains := chainPositions(plan)
	for i := range live {
		o := live[i]
		if protocol.ChangeoverStartActionFor(o.Status) != protocol.ChangeoverStartCancel {
			continue
		}
		if !e.orderPlacesBinAtAny(&o, nodes) && !chainOrder(&o, chains) {
			continue
		}
		c.abort(o.ID, changeoverStartCancelReason)
		// BOTH LEGS OR NEITHER. A complex consume request is created as a linked
		// pair; cancelling one leg leaves the survivor parked on
		// waiting_for_partner for a partner that will never claim a bin, which is
		// a worse state than the one being cleared. The sibling is aborted even
		// when its own destination is not in the set.
		if o.SiblingOrderID != nil {
			c.abort(*o.SiblingOrderID, changeoverStartCancelReason+" (sibling of order "+itoa64(o.ID)+")")
		}
	}
	e.clearCancelledRuntimeSlots(plan, c.seen)
	return c.cancelled
}

// chainPositions is, per process node of a press the changeover changes, that
// press's dependent positions: where a queued swap's clear and prime act
// (createClearsThenPrimes).
func chainPositions(plan *changeoverPlan) map[int64][]string {
	changing := map[string]bool{}
	for _, n := range changingNodeSet(plan) {
		changing[n] = true
	}
	out := map[int64][]string{}
	for i := range plan.fromClaims {
		c := &plan.fromClaims[i]
		if !c.WorksSecondPosition() || !changing[c.CoreNodeName] {
			continue
		}
		for _, n := range plan.nodes {
			if n.CoreNodeName == c.CoreNodeName {
				out[n.ID] = c.DependentPositions()
			}
		}
	}
	return out
}

// chainOrder is whether o is a changing press's queued clear or prime: a simple
// order on the press's process node that places at, or lifts from, one of its
// dependent positions. It is cancelled with the start's other cancels, once
// (startCancel). Never a complex order: the index legs act at those positions
// too, and are the swap's, not the chain's. A moving prime is not cancelled
// (its status is not Cancel's) and blocks the start, as every carrier coming to
// a position the changeover acts on does; a moving clear neither, and need not:
// its bin is named, and Core leaves it to the move.
func chainOrder(o *domain.Order, chains map[int64][]string) bool {
	if o.ProcessNodeID == nil || o.OrderType == protocol.OrderTypeComplex {
		return false
	}
	for _, pos := range chains[*o.ProcessNodeID] {
		if o.DeliveryNode == pos || o.SourceNode == pos {
			return true
		}
	}
	return false
}

// changeoverStartCancelReason is the one reason every order cancelled at a
// changeover's start carries.
const changeoverStartCancelReason = "cancelled at changeover start — the line is changing over"

// startCancel aborts orders at a changeover's start, each once, and keeps the
// ids it terminated. Best-effort per order: one failure is logged and the rest
// proceed.
type startCancel struct {
	e         *Engine
	seen      map[int64]bool
	cancelled []int64
}

func (e *Engine) newStartCancel() *startCancel {
	return &startCancel{e: e, seen: map[int64]bool{}}
}

// abort asks Core to cancel the order (orders.Manager.AskCancel), as a flow
// that decides the order's spot (domain.CancelByDecided: its completion leaves
// the keep-staged keeper's pass to the start). An order already ended, or
// whose cancel is already out (an earlier pass of this start asked it), is
// not counted again.
func (c *startCancel) abort(orderID int64, why string) {
	if c.seen[orderID] {
		return
	}
	c.seen[orderID] = true
	order, err := c.e.db.GetOrder(orderID)
	if err != nil || order == nil || protocol.IsTerminal(order.Status) || order.CancelSent {
		return
	}
	if err := c.e.orderMgr.AskCancel(orderID, ordermgr.CancelAsk{Reason: why, By: domain.CancelByDecided}); err != nil {
		c.e.logFn("changeover: cancel %s order %d at start: %v", order.Status, orderID, err)
		return
	}
	c.cancelled = append(c.cancelled, orderID)
}

// cancelHeldLiftsAtChangingNodes cancels every live order that places no bin
// at a node the changeover acts on and still has a lift ahead of it at a
// changing node it has not been released towards (liftHeld), at any status up
// to that release: not yet dispatched, dispatched, in transit, staged at its
// wait. Its bin is still on the node, and the changeover's own swap there lifts
// it; left alive, the two would lift one bin and the second would wait for
// good. No robot holds that bin, so the cancel strands nothing. It returns the
// ids it terminated.
//
// It runs after the gate has passed, so a START the gate refuses cancels none
// of them: a robot waiting at a wait is not sent away for a changeover that
// did not start. An order released towards its lift, or faulted before it, is
// the gate's (nodesWithOrdersInFlight), and one whose lift is behind it is
// neither's.
//
// A linked sibling goes with it only while the sibling is itself not yet
// dispatched (BOTH LEGS OR NEITHER, as above). A sibling that places at a node
// the changeover acts on and is with the fleet has refused START already.
func (e *Engine) cancelHeldLiftsAtChangingNodes(plan *changeoverPlan) ([]int64, error) {
	changing, bin := changingNodeSet(plan), e.binAt(plan.process.ID)
	if len(changing) == 0 {
		return nil, nil
	}
	live, err := e.db.ListActiveOrders()
	if err != nil {
		return nil, err
	}
	block := blockNodeSet(plan)
	c := e.newStartCancel()
	for i := range live {
		o := live[i]
		if o.Status == protocol.StatusFaulted || protocol.ChangeoverStartActionFor(o.Status) == protocol.ChangeoverStartPass {
			continue
		}
		if e.orderPlacesBinAtAny(&o, block) {
			continue
		}
		if ahead, _ := e.orderLiftAheadAt(&o, changing, bin); ahead != liftHeld {
			continue
		}
		c.abort(o.ID, changeoverStartCancelReason)
		if o.SiblingOrderID != nil {
			if sib, serr := e.db.GetOrder(*o.SiblingOrderID); serr == nil && sib != nil &&
				protocol.ChangeoverStartActionFor(sib.Status) == protocol.ChangeoverStartCancel {
				c.abort(sib.ID, changeoverStartCancelReason+" (sibling of order "+itoa64(o.ID)+")")
			}
		}
	}
	e.clearCancelledRuntimeSlots(plan, c.seen)
	return c.cancelled, nil
}

// clearCancelledRuntimeSlots clears only the runtime pointers whose orders the
// start terminated. A stale pointer to a cancelled order is the phantom-badge
// family; clearing slots unconditionally would drop a live order's pointer
// alongside the dead one. Walked separately from the cancel because the
// destination surface finds orders that were never in a slot — the pointer is
// UI state, not truth.
func (e *Engine) clearCancelledRuntimeSlots(plan *changeoverPlan, seen map[int64]bool) {
	for _, diff := range plan.diffs {
		node := findNodeByCoreName(plan.nodes, diff.CoreNodeName)
		if node == nil {
			continue
		}
		runtime, rerr := e.db.GetProcessNodeRuntime(node.ID)
		if rerr != nil || runtime == nil {
			continue
		}
		newActive, newStaged := runtime.ActiveOrderID, runtime.StagedOrderID
		if newActive != nil && seen[*newActive] {
			newActive = nil
		}
		if newStaged != nil && seen[*newStaged] {
			newStaged = nil
		}
		if newActive != runtime.ActiveOrderID || newStaged != runtime.StagedOrderID {
			if uerr := e.db.UpdateProcessNodeRuntimeOrders(node.ID, newActive, newStaged); uerr != nil {
				e.logFn("changeover: clear runtime slots for node %s after cancel: %v", node.Name, uerr)
			}
		}
	}
}

// nodesWithOrdersInFlight returns an operator-readable blocker per participating
// node where LIVE CHOREOGRAPHY is still running. Empty means the changeover is
// clear to start.
//
// The predicate is protocol.BlocksChangeoverStart, NOT !IsTerminal. IsTerminal
// is derived from validTransitions, so its complement is eleven statuses, and
// nine of them are not a carrier doing anything: a queued order has no bin
// assigned, a delivered one has already landed and is waiting on a clerical
// confirm, and acknowledged/submitted are Edge-lifecycle words the fleet never
// emits. Blocking on those refused changeovers the operator was standing at the
// line to run, and in the acknowledged case refused them PERMANENTLY — nothing
// reaps that status and this HMI exposes no operator order cancel, so the only
// exit was an Edge restart. See protocol.BlocksChangeoverStart for the set and
// the Hopkinsville reasoning behind it.
//
// Reads the same two runtime pointers the old AbortNodeOrders sweep did
// (ActiveOrderID, StagedOrderID) — the difference is entirely what we do with
// them: report instead of cancel. Unchanged nodes are skipped; the changeover
// does not touch them.
//
// Fail-open on a read error. A flaky SQLite read must not block a changeover the
// operator is standing at the line to run; the resource-level gates (reservations
// and Core's dispatch-time pair rule) are the real safety net and they hold
// regardless.
func (e *Engine) nodesWithOrdersInFlight(plan *changeoverPlan) []string {
	nodes := blockNodeSet(plan)
	if len(nodes) == 0 {
		return nil
	}
	live, err := e.db.ListActiveOrders()
	if err != nil {
		// Fail OPEN, as this function always has. A flaky read must not block a
		// changeover the operator is standing at the line to run; the
		// resource-level gates (reservations, Core's dispatch-time pair rule) are
		// the real safety net and they hold regardless.
		e.logFn("changeover: list active orders for the start gate: %v", err)
		return nil
	}
	// Name the place the way the operator's board does. The destination
	// surface matches on core node names, but those are wiring identifiers —
	// resolve back to the process node's display name when we have one, and
	// fall back to the raw name for a node this process does not own (an
	// indexed_over position on another station, say).
	nameOf := func(coreName string) string {
		if node := findNodeByCoreName(plan.nodes, coreName); node != nil && node.Name != "" {
			return node.Name
		}
		return coreName
	}
	changing, bin := changingNodeSet(plan), e.binAt(plan.process.ID)
	var blockers []string
	for i := range live {
		o := live[i]
		// A row whose cancel this station sent is leaving: the cancel is ahead of
		// this start's orders on the wire, and Core never refuses the cancel of an
		// order still on its way (a cart it set down reads delivered, which does
		// not block). Read as blocking, a CANCEL and redirect would be refused on
		// the legs its own CANCEL had just asked Core to cancel. Pinned by
		// TestCancelDoorPin_ChangeoverCancel.
		if !protocol.BlocksChangeoverStart(o.Status) || o.CancelSent {
			continue
		}
		if e.orderPlacesBinAtAny(&o, nodes) {
			partChanges := o.PayloadCode != "" && !incomingTakes(plan, o.DeliveryNode, o.PayloadCode)
			blockers = append(blockers, changeoverBlockerFor(nameOf(o.DeliveryNode), o.ID, o.Status, partChanges))
			continue
		}
		// An order that only lifts a changing node's bin. Released towards the
		// lift, the bin is leaving: not yet, the carrier's sentence. Faulted
		// before it, the robot's state is unknown: the faulted sentence. Not
		// released, it is cancelled once the gate passes
		// (cancelHeldLiftsAtChangingNodes); lifted, it is neither.
		ahead, at := e.orderLiftAheadAt(&o, changing, bin)
		switch {
		case ahead == liftNone:
		case o.Status == protocol.StatusFaulted:
			blockers = append(blockers, changeoverBlockerFor(nameOf(at), o.ID, o.Status, false))
		case ahead == liftLeaving:
			blockers = append(blockers, carrierOnItsWay(nameOf(at), o.ID, o.Status))
		}
	}
	return blockers
}

// incomingTakes reports whether the target style's claim at coreNode takes
// part (its part or an allowed alternate); a node it does not claim takes none.
func incomingTakes(plan *changeoverPlan, coreNode, part string) bool {
	for i := range plan.toClaims {
		if plan.toClaims[i].CoreNodeName == coreNode {
			return slices.Contains(plan.toClaims[i].AllowedPayloads(), part)
		}
	}
	return false
}

// Error handling policy: log and continue. Do not add early returns without understanding the caller contract. See 2567plandiscussion.md.
func (e *Engine) StartProcessChangeover(processID, toStyleID int64, calledBy, notes string) (*processes.Changeover, error) {
	// A new changeover resolves any pending post-cutover verification flag on the
	// process — the operator is acting on the mismatch (e.g. the one-tap corrective
	// changeover offered on the flag). Best-effort; a stale flag is cosmetic.
	if err := e.ClearPostCutoverFlag(processID); err != nil {
		log.Printf("changeover: clear post-cutover flag for process %d: %v", processID, err)
	}

	e.changeoverStockAdvisory(processID, toStyleID)
	// Plan to insert under the door's mutex: the plan reads the active style and
	// the insert records it as the from-style, so a switch or a completion in
	// between would open a changeover from a style no longer running, which no
	// predicate completes (TestStart_RacingTheSwitchNeverInsertsAFromStyleNoLongerActive).
	// Rank 8 is outer to the cells' locks taken below; nothing here calls the door.
	e.cutoverMu.Lock()
	unlockDoor := sync.OnceFunc(e.cutoverMu.Unlock)
	defer unlockDoor()
	plan, err := e.planChangeover(processID, toStyleID, true)
	if err != nil {
		return nil, err
	}
	// The keep-staged cells and the changing presses are decided under their
	// prime locks, taken once for the whole start (startLockedLines): from the
	// cancel below, which clears the spots of orders not yet flown and a press's
	// queued clear and prime, to the last spot order, so a request on one of
	// those lines cannot add to what the start is deciding between. Every
	// keep-staged spot either style names is the start's to decide (spots): as it
	// lets go, on every return, it drops the keeper's marks on them
	// (letGoDecided), so no pass a held lock turned away there orders, the moment
	// the start returns, the refill the start leaves to the keeper.
	spots := changeoverSpots(plan.fromClaims, plan.toClaims, plan.nodes)
	defer e.letGoDecided("start", processID, spots, e.lockCells(startLockedLines(plan)))
	// Every keep-staged spot, read in ONE call under those locks and before
	// anything is cancelled. A start that cannot tell what stands on a spot
	// cannot decide whether its leg takes the spare, so it refuses, as a REQUEST
	// does (readSpotAtRequest), and a refused start cancels nothing.
	spotReads := e.readSpots(spots)
	if unknown := unknownSpots(spots, spotReads); len(unknown) > 0 {
		return nil, errUnknownSpots(unknown)
	}
	// Rule 13: if any position cannot be planned, START places no order. The
	// plan is built here, before anything is cancelled, from the reads the legs
	// are ordered from below, and one position in error refuses the whole
	// start, naming the position, the style and the field.
	if err := e.refuseUnplannable(plan, BuildChangeoverPlan(legDiffs(plan.diffs, spotReads), plan.nodes,
		e.cfg.AutoConfirm(), e.activePullSnapshot(plan.nodes),
		plan.tooling.withSpots(spotReads, spotReturns(spots, spotReads)), plan.places)); err != nil {
		return nil, err
	}

	// Refuse while a participating node still has an order in flight.
	//
	// This replaces an AbortNodeOrders sweep that used to run just below, after
	// the changeover row was created — it cancelled every non-terminal order on
	// the affected nodes to clear the way. That is worse than rude on a
	// press-index swap: those in-flight legs are often carrying the very empty
	// carriers the new changeover's index legs will need to pick up.
	//
	// Hopkinsville 2026-07-28 is the proof, from the bin audit trail. Orders
	// 1249/1251 (steady-state swaps, started 15:29) held bins 2 and 5 — the
	// carriers bound for PLN_02 and PLN_05. The auto-armed changeover fired at
	// 15:53:35 and its index legs could not reserve, because those carriers were
	// still in transit. They landed at 15:56:53 and 15:58:33, and each index leg
	// claimed its bin ONE SECOND later. The reserve loop did its job perfectly.
	//
	// The sweep missed 1249/1251 only because it walks plan.diffs (the task
	// nodes, PLN_01/PLN_04) while those orders were delivering to the
	// indexed_over nodes (PLN_02/PLN_05). Had it caught them, their carriers
	// would have been cancelled mid-delivery and the index legs would have waited
	// for bins that were never coming — a permanent deadlock. The changeover
	// survived by accident.
	//
	// So: don't cancel the operator's work, and don't invent a changeover-level
	// queue either. The only caller left is a human pressing a button (CATID
	// auto-arm no longer starts changeovers, it completes them), and a human can
	// be told "not yet" and press again. Give-up stays operator-driven, per
	// docs/reservations.md.
	// CANCEL FIRST, THEN GATE. Reversed, the gate would refuse on the very orders
	// the cancel is about to remove and the fix would do nothing. Both read the
	// plan, so both run after planChangeover.
	// ONE READ OF THE LIVE ORDERS for SEND BACK's step and the cancel: SEND
	// BACK's own orders at a changing press's outside refuse the start while
	// one moves, and are cancelled with the rest while none does
	// (sendBackAtStart). The local cancel is synchronous, so the later reads
	// meet no live SEND BACK order.
	live, err := e.db.ListActiveOrders()
	if err != nil {
		return nil, err
	}
	sendBack, err := sendBackAtStart(plan, live)
	if err != nil {
		return nil, err
	}
	cancelled := e.cancelPreDispatchAtParticipants(plan, live, sendBack)
	if len(cancelled) > 0 {
		// Named at INFO, not swallowed: cancelling at initiation destroys a
		// request the process may still need if the changeover is later
		// abandoned, and it self-heals only where the claim has auto-reorder.
		// This line is what the abandon path's operator-facing sentence is
		// eventually built from.
		e.logFn("changeover: process %d → style %d cancelled %d pre-dispatch order(s) at start: %v",
			processID, toStyleID, len(cancelled), cancelled)
	}

	if blockers := e.nodesWithOrdersInFlight(plan); len(blockers) > 0 {
		return nil, fmt.Errorf("cannot start changeover — %s", strings.Join(blockers, "; "))
	}
	lifts, lerr := e.cancelHeldLiftsAtChangingNodes(plan)
	if lerr != nil {
		return nil, lerr
	}
	if len(lifts) > 0 {
		e.logFn("changeover: process %d → style %d cancelled %d order(s) on their way to lift a changing node's bin at start: %v",
			processID, toStyleID, len(lifts), lifts)
		cancelled = append(cancelled, lifts...)
	}

	changeover, err := e.insertStartedChangeover(plan, toStyleID, calledBy, notes, unlockDoor)
	if err != nil {
		return nil, err
	}
	// The row is committed: once the start returns, the CATID monitor re-decides.
	// A program that settled before the changeover opened is cut over on this
	// poke rather than never (the decision is not re-taken on a clock).
	defer e.pokeCutover(processID)
	// The PLC's part as the changeover starts: the evidence a pin is later
	// suggested from never suggests the value the cell was already on.
	if v, ok := e.liveIdentity(processID); ok {
		if err := e.db.SetChangeoverStartCATID(changeover.ID, v); err != nil {
			log.Printf("changeover: record start CATID on changeover %d: %v", changeover.ID, err)
		}
	}

	// The keep-staged spots, decided once each across the whole plan from the read
	// above and the rows the pre-dispatch cancel read: what it cancelled is gone,
	// and a return already with the fleet means the spare there is leaving. Each
	// spot's wrong or unwanted spare goes back (spotReturns), and each incoming
	// leg takes the spare only where requestClaim says it would (legDiffs). The
	// start orders no refill: the keeper fills the spot behind the leg's lift.
	gone := make(map[int64]bool, len(cancelled))
	for _, id := range cancelled {
		gone[id] = true
	}
	spotReads = readsLessLeaving(spotReads, live, spots, gone)
	// A tool change takes the entering style's kept spare as its incoming bin
	// where the leg was decided to, and its own leg carries a leaving style's
	// spare off a node it holds on before the hold: START orders no return for
	// those (withSpots, notCarried).
	tooling, returns := plan.tooling.spotsAndReturns(spotReads, spotReturns(spots, spotReads))

	// Create ALL robot orders up front with embedded wait steps.
	// Operator controls flow by releasing waits, not by triggering individual orders.
	orderPlan := BuildChangeoverPlan(legDiffs(plan.diffs, spotReads), plan.nodes, e.cfg.AutoConfirm(), e.activePullSnapshot(plan.nodes), tooling, plan.places)
	// The changeover's demand episode, opened once the sourcing plan exists —
	// its order count IS expected_orders — and before any order does. Unlike
	// the cell kinds this is an EVENT trigger: the changeover arming is the
	// edge, so there is no level and no hysteresis. It counts the legs and the
	// returns; a keeper refill behind a leg's lift joins the leg's episode
	// (liftingOrigin) without being counted here.
	e.openChangeoverEpisode(changeover, orderPlan.OrderCount()+len(returns), plan.toClaims)
	e.rearmKeptLines(plan.toClaims, plan.nodes)
	e.applyChangeoverPlan(changeover, orderPlan)
	e.applyChangeoverSpots(returns, spotReads, e.changeoverOrigin(changeover.ID))

	final, err := e.db.GetProcessChangeoverByID(changeover.ID)
	if err == nil && final == nil {
		err = fmt.Errorf("changeover %d is gone after its legs were ordered", changeover.ID)
	}
	if err != nil {
		// The changeover row stands and its orders are out, so the episode stays
		// open: this read failing says nothing about the changeover, and closing
		// would take the changeover's cover off it. CANCEL closes the episode, as it
		// does a running changeover whose node leg failed in the apply
		// (TestKanbanPin_StartWhoseApplyFailsLeavesTheEpisodeOpen).
		return nil, err
	}
	// Advisory, never blocking: participants with no process_nodes row. Logged
	// as well as returned so it lands in the record even when the caller is a
	// script that discards the response body.
	final.UnresolvedParticipants = plan.unresolvedParticipants
	if len(plan.unresolvedParticipants) > 0 {
		e.logFn("changeover: process %d → style %d started with %d participant node(s) that have no process_nodes row: %v — these cannot be gated, rendered or released until added on the process-nodes page",
			processID, toStyleID, len(plan.unresolvedParticipants), plan.unresolvedParticipants)
	}
	return final, nil
}

// refuseUnplannable is rule 13's refusal: every position of the order plan the
// planner could not plan, in one sentence, each naming the position and, where
// the planner named one (cannotPlanError), the style by its name and the field
// it lacks. nil when every position plans.
func (e *Engine) refuseUnplannable(plan *changeoverPlan, orderPlan changeover.Plan) error {
	var why []string
	for _, a := range orderPlan.Actions {
		if a.Err == nil {
			continue
		}
		var c *cannotPlanError
		if !errors.As(a.Err, &c) {
			why = append(why, fmt.Sprintf("%s: %v", a.CoreNodeName, a.Err))
			continue
		}
		if c.Field == flowspec.SwapMode {
			why = append(why, fmt.Sprintf("%s: style %s's swap type %q has no changeover trip", a.CoreNodeName,
				e.changeoverStyleName(plan, c.Side), c.Mode))
			continue
		}
		why = append(why, fmt.Sprintf("%s: style %s has no %s", a.CoreNodeName, e.changeoverStyleName(plan, c.Side),
			flowspec.Label(c.Field)))
	}
	if len(why) == 0 {
		return nil
	}
	return fmt.Errorf("cannot start changeover — %s", strings.Join(why, "; "))
}

// changeoverStyleName is the name of the plan's leaving or entering style, by
// side; its id when the name cannot be read.
func (e *Engine) changeoverStyleName(plan *changeoverPlan, side flowspec.Side) string {
	if side == flowspec.SideTo {
		if plan.style != nil {
			return plan.style.Name
		}
		return "(the entering style)"
	}
	if plan.process.ActiveStyleID == nil {
		return "(no style running)"
	}
	if s, err := e.db.GetStyle(*plan.process.ActiveStyleID); err == nil && s != nil {
		return s.Name
	}
	return fmt.Sprintf("%d", *plan.process.ActiveStyleID)
}

// insertStartedChangeover inserts the start's changeover row and reads it back
// under the door, by its id, then opens the door (row 10): an admin switch
// waiting on the door meets the open row and acts on it only after the start
// holds it, so the start never reads "no rows" for a changeover it created.
// The start's later read is by the id too: a switch that completes the
// changeover while its legs are ordered leaves the start its row.
func (e *Engine) insertStartedChangeover(plan *changeoverPlan, toStyleID int64, calledBy, notes string,
	unlockDoor func()) (*processes.Changeover, error) {
	defer unlockDoor()
	coID, err := e.changeoverService.Create(plan.process.ID, plan.process.ActiveStyleID, toStyleID,
		calledBy, notes, plan.stationIDs, plan.nodeTasks, plan.participants, plan.nodes)
	if err != nil {
		return nil, err
	}
	changeover, err := e.db.GetProcessChangeoverByID(coID)
	if err == nil && changeover == nil {
		err = fmt.Errorf("changeover %d is gone after its insert", coID)
	}
	return changeover, err
}

// binDrainedAtCoreNode returns a closure that reports whether the physical bin
// at a CoreNodeName has been DRAINED — its counter says no parts remain
// (RemainingUOPCached == 0) — for nodes in the given process. The
// reuse-compatible-bins shortcut uses it to skip press-index swaps when the next
// style produces the same payload and reuse_compatible_bins is opted in. Errors
// collapse to "not drained" — defensive, never auto-skip a swap on the basis of
// a runtime read failure.
//
// ── DRAINED, NOT EMPTY, AND THE TWO WORDS MEAN DIFFERENT THINGS ───────────
//
// This was binEmptyAtCoreNode, and "empty" is Core's word for a carrier with NO
// PAYLOAD CODE — the thing EmptyCarrierWhere selects, the thing a kanban
// 's level counts, the thing a retrieve_empty fetches. What this reads is
// an EDGE runtime counter: how many parts the operator (or a PLC tick) says are
// left in a bin that still carries its payload and its manifest. A drained bin
// is not an empty carrier; Core would refuse to call it one.
//
// The two are on opposite sides of the Core/Edge seam and the shortcut sits
// exactly on it: it decides, from an Edge count, whether to skip moving a
// physical carrier Core is tracking.
//
// THE ADJACENT CAVEAT WAS LIVE, AND IS WHY THIS ANSWERS THREE WAYS. A press
// counter that is not wired reads RemainingUOPCached == 0 ALWAYS — that is the
// case at Springfield today, and produce_plan.go's prime branch is ordered
// around it. Asked as a bool, this predicate answered "drained" for every
// position at such a press, and the only thing keeping that theoretical was the
// per-claim ReuseCompatibleBins opt-in, which no plantspec key and no fixture
// ever set. The opt-in is gone (2026-09-09), so the predicate carries its own
// caveat instead: an unwired counter answers DrainUnknown, and unknown never
// skips a swap.
func (e *Engine) binDrainedAtCoreNode(processID int64) func(coreNodeName string) DrainState {
	state := e.nodeStateAt(processID)
	return func(name string) DrainState { return state(name).Drain }
}

// counterWired is whether anything polls the process's counter.
//
// IS THERE A COUNTER AT ALL. Asked once, for the process, because that is
// where the counter is configured: syncPrimaryPoint creates no reporting
// point unless both names are set (and switches off the one that read a tag
// since blanked), and leaves it disabled unless the
// checkbox is on, so any of the three missing means nothing is polling and
// RemainingUOPCached is 0 for want of a tick rather than for want of parts.
//
// This is the strongest signal Edge has, and it is not perfect: the
// reporting-point checkbox is decoupled from what actually polls, so a
// process whose tag is wrong still reads as counting. What it does do is
// separate the case that exists at a plant today — a press with no counter
// tag at all — from a genuine zero, which a bool could not do.
func counterWired(process *processes.Process) bool {
	return process != nil && process.CounterPLCName != "" && process.CounterTagName != "" && process.CounterEnabled
}

// drainOf is the counter's word on the bin a runtime row has bound.
func drainOf(rt *processes.RuntimeState, wired bool) DrainState {
	if !wired || rt == nil || rt.ActiveBinID == nil {
		// No counter, no row, or no bin at the position, so "is the bin
		// drained" has no subject. Not the same as an empty one, and not a
		// bin to reuse.
		return DrainUnknown
	}
	if rt.RemainingUOPCached == 0 {
		return Drained
	}
	return NotDrained
}
