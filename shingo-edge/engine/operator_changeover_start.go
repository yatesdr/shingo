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
	"strconv"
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
// order. Each status names its own remedy, because "in flight" covers four
// situations and only one is "wait, it is coming". A staged order of a part
// the changeover replaces (partChanges: the entering style's claim at the node
// does not take its part) would land the leaving part, which the changeover's
// own leg then takes away again, so its remedy is Cancel.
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

// blockNodeSet is every node the changeover physically acts on: the changed
// diff nodes plus the indexed_over press-index positions, which a robot
// traverses. Unchanged nodes are not in it: the changeover does nothing there,
// so ordinary traffic to node B does not block a changeover at node A
// (TestScenario_ReleaseIsChangeoverIndependent). It is cancelNodeSet plus the
// positions, kept as two functions because the positions must never be
// cancelled. It reads plan.participants: the changeover row does not exist yet
// when the gate runs.
// PIN: TestStartChangeover_RefusesWhileNodeHasOrderInFlight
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
	// Every keep-staged spot either style names: a refill already with the
	// fleet refuses START, else the leg would stage on a spot a refill is
	// about to land on and the two would hold each other.
	// PIN: TestKeepStagedChangeover_AFlyingRefillRefusesStart
	return append(out, keepStagedSpotNames(plan.fromClaims, plan.toClaims)...)
}

// cancelNodeSet is the changed diff nodes and the keep-staged spots, narrower
// than blockNodeSet. A spot is in it whether or not its line changes: a refill
// not yet with the fleet is cancelled, so nothing is coming to the spot when
// START decides it, and the keeper orders a refill still wanted again at its
// next decision point after START lets go (START drops the pass the cancel's
// end asked for, letGoDecided). Widening the cancel to a position deadlocks
// the press's index legs; widening it to an unchanged node starves a cell the
// entering style still feeds.
// PIN: TestKeepStagedChangeover_AQueuedRefillIsCancelledAtStart, TestKeepStagedOneOwner_AStartThatAbortsARefillLeavesTheKeeperArmed, TestKeepStagedOneOwner_AChangeoverDropsOnlyThePassesOnItsSpots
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

// cancelPreDispatchAtParticipants cancels every pre-dispatch order at a node
// the changeover touches and returns the ids it terminated: such an order has
// no carrier, and alive it would deliver the leaving style's part after the
// cutover. It cancels by status (protocol.ChangeoverStartActionFor's Cancel
// set, which the block gate reads too), never by node, because an in-flight
// leg may carry the very carrier the changeover's index legs will lift.
// Loaders need no carve-out: they do not change over, and no loader node enters
// the participants. Best-effort per order. live is the live orders START read
// once; sendBack is SEND BACK's unmoved orders, aborted here with the rest.
// PIN: TestChangeoverStart_CancelsPreDispatchAtParticipant, TestChangeoverPlan_ParticipantsNeverContainALoaderNode, TestAcknowledgedAndSubmittedAreCancelledNotBlockedAndNotIgnored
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
			c.abort(*o.SiblingOrderID, changeoverStartCancelReason+" (sibling of order "+strconv.FormatInt(o.ID, 10)+")")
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
// at a node the changeover acts on and still has a lift ahead at a changing
// node it is not yet released towards (liftHeld), at any status up to that
// release, and returns the ids. Its bin is still on the node, and the
// changeover's swap there lifts it; no robot holds it, so the cancel strands
// nothing. It runs after the gate passes, so a refused START cancels none. An
// order released towards its lift is the gate's (nodesWithOrdersInFlight). A
// linked sibling goes with it only while it is itself not yet dispatched.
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
				c.abort(sib.ID, changeoverStartCancelReason+" (sibling of order "+strconv.FormatInt(o.ID, 10)+")")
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

// nodesWithOrdersInFlight returns an operator-readable blocker per
// participating node where live choreography is still running; empty means
// clear to start. The predicate is protocol.BlocksChangeoverStart, not
// !IsTerminal: a queued, delivered, acknowledged or submitted order is no
// carrier doing anything, and blocking on one could refuse a changeover for
// good. It reads the nodes' ActiveOrderID and StagedOrderID and reports.
// Unchanged nodes are skipped. A read error fails open: reservations and Core's
// pair rule are the safety net.
// PIN: TestBlocksChangeoverStartMembership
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
		// A row whose cancel this station sent is leaving (the cancel is
		// ahead on the wire), so a CANCEL and redirect is not refused on
		// the legs its own CANCEL asked Core to cancel.
		// PIN: TestCancelDoorPin_ChangeoverCancel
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

// StartProcessChangeover opens a changeover of processID to toStyleID and
// orders all its legs up front. It refuses before the changeover row is
// inserted: a plan it cannot build, a keep-staged spot it cannot read, a
// position it cannot plan, a participating node with an order still in flight
// once the pre-dispatch orders there are cancelled. Past the insert a failed
// step is logged and the start goes on; only the final read of the row returns
// an error, with the row and its orders standing. A new refusal should go
// before the insert.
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
	// The keep-staged cells and changing presses are decided under their
	// prime locks, taken once for the start (startLockedLines), so a request
	// there cannot add to what the start decides between; as it lets go it
	// drops the keeper's marks on every spot either style names
	// (letGoDecided).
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

	// Refuse while a participating node has an order in flight, not cancel
	// it: an in-flight leg may carry a carrier the index legs need. The cancel
	// runs before the gate, or the gate refuses on what it removes; one read of
	// the live orders serves both and SEND BACK's step (sendBackAtStart).
	// PIN: TestStartChangeover_RefusesWhileNodeHasOrderInFlight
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

	// The keep-staged spots, decided once each from the read above and the
	// cancel's rows: each wrong or unwanted spare goes back (spotReturns), each
	// entering leg takes the spare only where requestClaim would (legDiffs),
	// and the keeper, not the start, fills the spot behind the leg's lift.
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
	// The changeover's episode, opened once the sourcing plan exists (its
	// order count, legs and returns, is expected_orders) and before any order;
	// a keeper refill behind a leg's lift joins the leg's episode uncounted.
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

// binDrainedAtCoreNode returns a reader of whether the bin at a CoreNodeName
// is drained (its Edge counter says no parts remain, RemainingUOPCached == 0)
// for nodes of the process; the reuse-compatible-bins shortcut skips a swap
// on it. Drained is not Core's empty (a carrier with no payload code). An
// unwired counter reads 0 for want of ticks, so it answers DrainUnknown, and
// unknown never skips a swap; a read error is not drained.
// PIN: TestBinDrainState_UnwiredCounterIsUnknownNotDrained, TestApplyReuseCompatibleBinsShortcut_UnknownDrainStateNeverSkips
func (e *Engine) binDrainedAtCoreNode(processID int64) func(coreNodeName string) DrainState {
	state := e.nodeStateAt(processID)
	return func(name string) DrainState { return state(name).Drain }
}

// counterWired reports whether anything polls the process's counter: both
// names set and the counter enabled (syncPrimaryPoint creates no reporting
// point otherwise), so a 0 is for want of a tick, not of parts. A process whose
// tag is wrong still reads as wired.
// PIN: TestBinDrainState_CounterEnabledButNoTagIsUnknown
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
