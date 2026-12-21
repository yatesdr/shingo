// operator_changeover_start.go — START: decide writing nothing, ask Core what
// it would do with the orders still bringing a bin to the changeover's nodes,
// confirm with the operator only when a robot is sent home with a bin, then
// write the changeover's row and Core's act together (changeover_core_act.go).

package engine

import (
	"database/sql"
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

// askNodeSet is the one list of node names a changeover asks Core about: the
// changed diff nodes, the positions a changed press indexes over (where a
// queued swap's clear and prime and its index legs work), and the
// keep-staged spots of the changed nodes (spotChange.changes). Core picks the
// orders still the process's at one of them (dispatch.ChangeoverOrders). Not
// an unchanged node, its positions nor its spot: a line the entering style
// runs for the same part keeps its traffic, its keeper's included.
// PIN: TestAskNodeSet_TheChangingNodesTheirPositionsAndNothingElse, TestKeepStagedChangeover_OnlyAChangingLinesSpotIsCoresAtStart
func askNodeSet(plan *changeoverPlan) []string {
	changing := changingNodeSet(plan)
	out := append([]string(nil), changing...)
	for _, p := range plan.participants {
		if p.Role == domain.ParticipantRoleIndexedOver && slices.Contains(changing, p.OwningTaskCoreNode) {
			out = append(out, p.CoreNodeName)
		}
	}
	for _, ch := range changeoverSpots(plan.fromClaims, plan.toClaims, plan.nodes) {
		if ch.changes(changing) {
			out = append(out, ch.spot)
		}
	}
	return out
}

// changingNodeSet is the CHANGED diff nodes alone: the nodes whose bin the
// changeover's own swaps lift. Not the keep-staged spots (askNodeSet adds
// them). A press's dependent positions are in it only as the fanned-out
// per-position diff nodes they become.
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

// cancelSendBackAtStart aborts SEND BACK's unmoved orders on a fed outside
// (sendBackAtStart) at CONFIRM: the one cancel START still makes itself, kept
// as it was beside Core's act.
func (e *Engine) cancelSendBackAtStart(plan *changeoverPlan, sendBack []int64) {
	c := e.newStartCancel()
	for _, id := range sendBack {
		c.abort(id, changeoverStartCancelReason+" (SEND BACK)")
	}
	e.clearCancelledRuntimeSlots(plan, c.seen)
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

// StartProcessChangeover is START with the operator's word already given
// (StartChangeover, confirmed): the sim's operator, and the callers that are
// no person at the confirm.
func (e *Engine) StartProcessChangeover(processID, toStyleID int64, calledBy, notes string) (*processes.Changeover, error) {
	return e.StartChangeover(processID, toStyleID, calledBy, notes, true)
}

// StartChangeover is START (SHAPE section 7). It decides writing nothing: the
// plan with no seats made, then decideStart's refusals. Unconfirmed, it asks
// Core what it would do with the orders still bringing a bin to the
// changeover's nodes and, when a robot would be sent home with a bin, returns
// a *ChangeoverConfirm, still having written nothing. Then it writes the row
// and Core's act together (confirmChangeover) and plans at once, by its own
// plan, each changing position nothing old works (planClearPositions); the
// rest are planned as their old orders finish (changeoverPoint). It waits up to AskWait for the act's answer for the
// response only. Nothing in flight refuses it; a Core that will not answer the
// act does (refuseWithoutCoresAct).
// PIN: TestChangeoverStart_NothingInFlightRefusesIt, TestChangeoverStart_ARefusedStartHasWrittenNothing
// PIN: TestChangeoverStart_APositionIsPlannedOnceNothingOldWorksTheCell
func (e *Engine) StartChangeover(processID, toStyleID int64, calledBy, notes string, confirmed bool) (*processes.Changeover, error) {
	letGo, err := e.holdStartAsk(processID, "start")
	if err != nil {
		return nil, err
	}
	defer letGo()
	e.changeoverStockAdvisory(processID, toStyleID)
	plan, err := e.planChangeover(processID, toStyleID)
	if err != nil {
		return nil, err
	}
	if _, err := e.decideStart(plan); err != nil {
		return nil, err
	}
	if err := e.refuseWithoutCoresAct(startDoor); err != nil {
		return nil, err
	}
	if !confirmed {
		look, err := e.askChangeoverLook(startDoor, changeoverAskOf(plan))
		if err != nil {
			return nil, err
		}
		if c := changeoverConfirmFor(look); c != nil {
			return nil, c
		}
	}
	co, act, orderPlan, err := e.confirmChangeover(processID, toStyleID, calledBy, notes)
	if err != nil {
		return nil, err
	}
	e.planClearPositions(co, &orderPlan)
	if a, err := act.await(AskWait); err != nil || !a.OK() {
		e.logFn("changeover %d: Core's act not done yet (%v %v)", co.ID, err, a)
	}
	letGo()
	final, err := e.db.GetProcessChangeoverByID(co.ID)
	if err == nil && final == nil {
		err = fmt.Errorf("changeover %d is gone after its legs were ordered", co.ID)
	}
	if err != nil {
		// The changeover row stands and Core acts on it, so the episode stays
		// open: this read failing says nothing about the changeover.
		return nil, err
	}
	// Advisory, never blocking: participants with no process_nodes row.
	final.UnresolvedParticipants = co.UnresolvedParticipants
	if len(co.UnresolvedParticipants) > 0 {
		e.logFn("changeover: process %d → style %d started with %d participant node(s) that have no process_nodes row: %v — these cannot be gated, rendered or released until added on the process-nodes page",
			processID, toStyleID, len(co.UnresolvedParticipants), co.UnresolvedParticipants)
	}
	return final, nil
}

// actDoor is a door that needs Core's changeover act, in the operator's words
// for its refusals (refuseWithoutCoresAct, askChangeoverLook): what it cannot
// do, how to try again, and what an update of Core comes before. START's and
// CANCEL's name no button, as theirs read differently from surface to surface
// (the station's Start and CANCEL, the Changeover page's Start Changeover and
// Cancel Changeover). The sim reads "try again" as a refusal a person
// retries (simOperator.pressStart).
type actDoor struct{ cannot, again, before string }

var (
	startDoor  = actDoor{"start changeover", "try again", "a changeover can start"}
	cancelDoor = actDoor{"cancel changeover", "try again", "a changeover can be cancelled"}
)

// refuseWithoutCoresAct is door's refusal when Core will not answer the
// changeover's act, having written and sent nothing, nil when it will: no
// ack since this Edge started (the next one names Core's kinds), or Core's
// ack names no changeover act, so Core is older than this Edge and is
// updated first.
// PIN: TestChangeoverStart_ARefusedStartHasWrittenNothing, TestChangeoverCancel_ThroughCoresAct
func (e *Engine) refuseWithoutCoresAct(door actDoor) error {
	switch {
	case e.CoreAnswers(protocol.AskChangeoverAct):
		return nil
	case e.coreHeard():
		return fmt.Errorf("cannot %s — Core must be updated before %s; nothing was changed", door.cannot, door.before)
	default:
		return fmt.Errorf("cannot %s — Core has not answered this station yet; nothing was changed, "+
			"%s in a minute", door.cannot, door.again)
	}
}

// startDecision is what START decides from, each known before any write: the
// keep-staged spots, what stands on each and whether a person stopped one, the
// live orders, and SEND BACK's unmoved orders.
type startDecision struct {
	spots    []spotChange
	reads    map[string]spotRead
	stops    map[string]domain.KeeperHeld // a person's stop at a spot's lines (spotStops)
	live     []domain.Order
	sendBack []int64
}

// decideStart is START's refusals: a keep-staged spot it cannot read (it
// cannot decide whether its leg takes the spare, as a REQUEST cannot,
// readSpotAtRequest), a position it cannot plan (refuseUnplannable, rule 13),
// a SEND BACK in progress (sendBackAtStart). It writes nothing.
func (e *Engine) decideStart(plan *changeoverPlan) (*startDecision, error) {
	d := &startDecision{spots: changeoverSpots(plan.fromClaims, plan.toClaims, plan.nodes)}
	d.reads = e.readSpots(d.spots)
	if unknown := unknownSpots(d.spots, d.reads); len(unknown) > 0 {
		return nil, errUnknownSpots(unknown)
	}
	d.stops = e.spotStops(d.spots)
	if err := e.refuseUnplannable(plan, BuildChangeoverPlan(legDiffs(plan.diffs, d.reads), plan.nodes,
		e.cfg.AutoConfirm(), e.activePullSnapshot(plan.nodes),
		plan.tooling.withSpots(d.reads, spotReturns(d.spots, d.reads, d.stops)), plan.places)); err != nil {
		return nil, err
	}
	live, err := e.db.ListActiveOrders()
	if err != nil {
		return nil, err
	}
	d.live = live
	if d.sendBack, err = sendBackAtStart(plan, live); err != nil {
		return nil, err
	}
	return d, nil
}

// confirmChangeover is START's writes, at CONFIRM: the plan again, decided
// again under the changeover door and the cells' prime locks
// (startLockedLines), so a switch or a request there cannot add to what it
// decides between, and only then written: the seats its positions need
// (seatPlan); the row, its changing positions waiting, with Core's act in one
// transaction (insertStartedChangeover); the post-cutover flag cleared; SEND
// BACK's own cancel; the episode; the keep-staged spots' returns. The act and
// the plan are returned for the caller: the act to await outside the locks,
// the plan for the positions nothing old works, planned under them again
// (planClearPositions).
// PIN: TestChangeoverConfirm_ARefusalAtItsDecideHasWrittenNothing
func (e *Engine) confirmChangeover(processID, toStyleID int64, calledBy, notes string) (*processes.Changeover, *outAsk, changeover.Plan, error) {
	// Plan to insert under the door's mutex: the plan reads the active style and
	// the insert records it as the from-style, so a switch or a completion in
	// between would open a changeover from a style no longer running, which no
	// predicate completes (TestStart_RacingTheSwitchNeverInsertsAFromStyleNoLongerActive).
	// Rank 8 is outer to the cells' locks taken below; nothing here calls the door.
	e.cutoverMu.Lock()
	unlockDoor := sync.OnceFunc(e.cutoverMu.Unlock)
	defer unlockDoor()
	plan, err := e.planChangeover(processID, toStyleID)
	if err != nil {
		return nil, nil, changeover.Plan{}, err
	}
	spots := changeoverSpots(plan.fromClaims, plan.toClaims, plan.nodes)
	defer e.letGoDecided("start", processID, spots, e.lockCells(startLockedLines(plan)))
	d, err := e.decideStart(plan)
	if err != nil {
		return nil, nil, changeover.Plan{}, err
	}
	if err := e.seatPlan(plan, d); err != nil {
		return nil, nil, changeover.Plan{}, err
	}
	gone := map[int64]bool{}
	for _, id := range d.sendBack {
		gone[id] = true
	}
	// The keep-staged spots, decided once each from the read above: a bin that
	// is not the incoming spare is taken home (spotReturns), an entering leg
	// takes the spare only where requestClaim would (legDiffs), the keeper
	// fills behind its lift, and a tool change's own leg carries the spares it
	// takes or holds on: no take-home for those (spotsAndReturns).
	reads := readsLessLeaving(d.reads, d.live, d.spots, gone)
	tooling, returns := plan.tooling.spotsAndReturns(reads, spotReturns(d.spots, reads, d.stops))
	orderPlan := BuildChangeoverPlan(legDiffs(plan.diffs, reads), plan.nodes, e.cfg.AutoConfirm(),
		e.activePullSnapshot(plan.nodes), tooling, plan.places)
	// A new changeover resolves any pending post-cutover verification flag on
	// the process: the operator is acting on the mismatch (e.g. the one-tap
	// corrective changeover offered on the flag). Cleared once nothing refuses
	// and before the row, which the flag's read would take for the latest.
	// Best-effort; a stale flag is cosmetic.
	if err := e.ClearPostCutoverFlag(processID); err != nil {
		log.Printf("changeover: clear post-cutover flag for process %d: %v", processID, err)
	}
	co, act, err := e.insertStartedChangeover(plan, toStyleID, calledBy, notes, unlockDoor)
	if err != nil {
		return nil, nil, changeover.Plan{}, err
	}
	co.UnresolvedParticipants = plan.unresolvedParticipants
	// The row is committed: once the start returns, the CATID monitor re-decides.
	// A program that settled before the changeover opened is cut over on this
	// poke rather than never (the decision is not re-taken on a clock).
	defer e.pokeCutover(processID)
	// The PLC's part as the changeover starts: the evidence a pin is later
	// suggested from never suggests the value the cell was already on.
	if v, ok := e.liveIdentity(processID); ok {
		if err := e.db.SetChangeoverStartCATID(co.ID, v); err != nil {
			log.Printf("changeover: record start CATID on changeover %d: %v", co.ID, err)
		}
	}
	e.cancelSendBackAtStart(plan, d.sendBack)
	// The changeover's episode, opened once the sourcing plan exists (its
	// order count, legs and returns, is expected_orders) and before any order;
	// a keeper refill behind a leg's lift joins the leg's episode uncounted.
	e.openChangeoverEpisode(co, orderPlan.OrderCount()+len(returns), plan.toClaims)
	e.applyChangeoverSpots(returns, e.changeoverOrigin(co.ID))
	return co, act, orderPlan, nil
}

// seatPlan is START's first write, made once it has decided: the
// process_nodes rows the plan's positions need (planNodes, materialized), and
// the plan's nodes and the decision's spots read again over them, so the node
// tasks and the spots' returns name the rows as made.
// PIN: TestToolingFirstChangeoverGivesEveryPositionAnOrder, TestToolingPositionsMaterializeOnceIsIdempotent, TestSeatPlan_ChangesThePlanOnlyByTheRowsItMade
func (e *Engine) seatPlan(plan *changeoverPlan, d *startDecision) error {
	nodes, unresolved, err := e.planNodes(plan.process.ID, plan.tooling, plan.participants, true)
	if err != nil {
		return err
	}
	plan.nodes, plan.unresolvedParticipants = nodes, unresolved
	d.spots = changeoverSpots(plan.fromClaims, plan.toClaims, nodes)
	return nil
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

// insertStartedChangeover inserts the start's changeover row, its changing
// positions waiting on Core's act (NodeTaskWaiting) and the act in the same
// transaction (askChangeoverActIn), so an Edge restart loses nothing Core
// acted on; reads the row back under the door, by its id; then opens the door
// (row 10): an admin switch waiting on the door meets the open row and acts on
// it only after the start holds it.
func (e *Engine) insertStartedChangeover(plan *changeoverPlan, toStyleID int64, calledBy, notes string,
	unlockDoor func()) (*processes.Changeover, *outAsk, error) {
	defer unlockDoor()
	tasks := append([]processes.NodeTaskInput(nil), plan.nodeTasks...)
	for i := range tasks {
		if tasks[i].State == string(domain.NodeTaskSwapRequired) {
			tasks[i].State = string(domain.NodeTaskWaiting)
		}
	}
	var act *outAsk
	coID, err := e.changeoverService.CreateAnd(plan.process.ID, plan.process.ActiveStyleID, toStyleID,
		calledBy, notes, tasks, plan.participants, plan.nodes,
		func(tx *sql.Tx, coID int64) error {
			var err error
			act, err = e.askChangeoverActIn(tx, changeoverAskOf(plan), coID)
			return err
		})
	if err != nil {
		if act != nil {
			act.forget()
		}
		return nil, nil, err
	}
	changeover, err := e.db.GetProcessChangeoverByID(coID)
	if err == nil && changeover == nil {
		err = fmt.Errorf("changeover %d is gone after its insert", coID)
	}
	return changeover, act, err
}

// binDrainedAtCoreNode returns a reader of whether the bin at a CoreNodeName
// is drained (its Edge counter says no parts remain, RemainingUOPCached == 0)
// for nodes of the process: NodeState.Drain, which the planner reads
// (holdsTheIncomingPart). Drained is not Core's empty (a carrier with no
// payload code). An unwired counter reads 0 for want of ticks, so it answers
// DrainUnknown, never drained; a read error is not drained.
// PIN: TestBinDrainState_UnwiredCounterIsUnknownNotDrained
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
