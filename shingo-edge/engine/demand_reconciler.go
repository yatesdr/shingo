package engine

import (
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// demand_reconciler.go: the correctness floor under the Edge's close paths and
// its level asks. Every site that closes an episode is a notification path, and
// an absence (a claim deleted, a style swapped, a changeover cancelled by a
// path that knows nothing of episodes) fires nothing. So this sweep closes any
// open episode whose precondition no longer holds, however it stopped holding:
// the notification sites close promptly, and this closes eventually. It is the
// Edge half because the preconditions live in the Edge's claims and
// process_changeovers; Core sweeps its threshold episodes and the ownerless
// cases. See docs/sweeps-and-monitors.md, "Edge — background loops".

// demandReconcileInterval is how long an episode can stay open after its
// precondition stops holding. Not a hot path — this is the floor under the
// notification sites, not a replacement for them, so a minute of latency on
// the rare miss costs nothing.
var demandReconcileInterval = 60 * time.Second

func (e *Engine) startDemandReconciler() {
	e.loops.spawn(e.runDemandReconciler)
}

// reconcilerClock is the clock the reconciler's loop takes its ticker from:
// Config.DemandReconcileClock when set, else the process default, read now and
// not at construction, because sim startup installs its clock during boot
// (clock.Default). PIN: TestDemandReconciler_TheDefaultClock.
func (e *Engine) reconcilerClock() clock.Clock {
	if e.reconcileClock != nil {
		return e.reconcileClock
	}
	return clock.Default()
}

// runDemandReconciler runs reconcileDemand every demandReconcileInterval until
// the engine stops.
func (e *Engine) runDemandReconciler() {
	ticker := e.reconcilerClock().NewTicker(demandReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-e.stopChan:
			return
		case <-ticker.C():
			e.reconcileDemand()
		}
	}
}

// reconcileDemand is the minute pass: the idle rule, the changeovers
// (sweepChangeovers), so the level reads what they ordered, then both halves
// of the level work, in the order that makes the second half correct.
// sweepCellLevels refreshes below_reorder_since from the live count;
// reconcileDemandEpisodes reads that column to decide what to close. Run the
// other way round, every close would be deciding on a flag one period stale.
// Last, every few minutes, Core is asked about the live orders.
func (e *Engine) reconcileDemand() {
	e.idleCancelLines()
	e.sweepChangeovers()
	e.sweepCellLevels()
	e.reconcileDemandEpisodes()
	e.coreSync.askAboutLiveOrders(clock.Now())
}

// The level keeper. A level read only on its data path goes blind when that
// path stops: a consume cell that has run out produces no ticks (the PLC stops
// a machine with an empty input), and a press at capacity stops pressing. So
// the level is walked here, beside the close pass, and the tick is an
// accumulator. The ask is derived from the claim's part on hand
// (RuntimeState.ClaimPartOnHand, of remaining_uop_cached, which the tick and
// the delivery handler write) and, at a production position, from whether its
// bin holds another part's parts, never from below_reorder_since, which
// records where the level was when something last looked. One pass over the
// node table per period.

// sweepCellLevels evaluates every cell's level and asks for the ones that are
// breached with nothing already coming. It keeps the keep-staged spots on the
// way, and asks again for each spot left with no line to keep it
// (processes.LeftSpots).
func (e *Engine) sweepCellLevels() {
	procs, err := e.db.ListProcesses()
	if err != nil {
		e.logFn("demand_sweep: list processes: %v", err)
		return
	}
	for i := range procs {
		e.sweepProcessLevels(&procs[i])
	}
	left, err := processes.LeftSpots(e.db.DB)
	if err != nil {
		e.logFn("demand_sweep: %v — the next pass asks for them", err)
	}
	e.keepSpotsAt(left...)
}

func (e *Engine) sweepProcessLevels(process *processes.Process) {
	// The same node population the tick sees: ListProcessNodesByProcess filters
	// retired rows, so a decommissioned node cannot be reordered for.
	nodes, err := e.db.ListProcessNodesByProcess(process.ID)
	if err != nil {
		e.logFn("demand_sweep: list nodes for process %s: %v", process.Name, err)
		return
	}
	if len(nodes) == 0 {
		return
	}
	// The claims and the runtime rows come back in two queries, not two per
	// node, on the path the board's next poll waits behind. Same rows, same
	// order, same decisions: NodeClaimSet.Resolve applies the per-node
	// resolver's precedence (store.claimStyleOrder), and a node with no
	// runtime row is absent from the map.
	claims, err := e.db.NodeClaimsForStyles(store.ClaimStyleIDs(process))
	if err != nil {
		// Fails to inaction, like every other arm in this file: a pass that
		// cannot read the claims decides nothing and the next one re-decides.
		e.logFn("demand_sweep: read claims for process %s: %v", process.Name, err)
		return
	}
	runtimes, err := e.db.ProcessNodeRuntimes(nodeIDsOf(nodes))
	if err != nil {
		e.logFn("demand_sweep: read runtime rows for process %s: %v", process.Name, err)
		return
	}
	for i := range nodes {
		node := &nodes[i]
		claim := claims.Resolve(process, node, store.ActiveStyleFirst)
		if claim == nil {
			continue
		}
		runtime := runtimes[node.ID]
		if runtime == nil {
			continue
		}
		// The keep-staged keeper: a spot is kept with or without auto-reorder or
		// a swap in flight, and through a changeover for the incoming claim
		// (keptFor), resolved on its own: the active claim above would judge the
		// incoming spare wrong.
		if kept := sweptSpotClaim(process, node, claim, claims); spotNode(kept) != "" {
			e.keepSpot(node, kept)
		}
		e.sweepNodeLevel(node, runtime, claim, process.AutoReorderOff())
	}
}

// sweptSpotClaim is keptFor for the sweep, from the claim rows it has already
// read: active, or while a changeover is armed the target style's claim on the
// node and nothing else (TargetStyleFirst falls back to the active claim where
// the target claims nothing, and that is a spot nobody keeps now).
func sweptSpotClaim(process *processes.Process, node *processes.Node, active *processes.NodeClaim, claims *store.NodeClaimSet) *processes.NodeClaim {
	var target int64
	if process.TargetStyleID != nil {
		target = *process.TargetStyleID
	}
	return keptFor(active, target, func(styleID int64) *processes.NodeClaim {
		if c := claims.Resolve(process, node, store.TargetStyleFirst); c != nil && c.StyleID == styleID {
			return c
		}
		return nil
	})
}

// nodeIDsOf is the id list the batched runtime read takes, in the walk's own
// order. Shared by the three per-node walkers.
func nodeIDsOf(nodes []processes.Node) []int64 {
	ids := make([]int64, 0, len(nodes))
	for i := range nodes {
		ids = append(ids, nodes[i].ID)
	}
	return ids
}

// sweepNodeLevel is the whole decision for one claim: record where the level
// is, then ask if it is breached and nothing is already on its way. lineOff is
// the line's switch (Process.AutoReorderOff), read with the process. Every arm
// fails to inaction: a check that cannot see its input asks for nothing and
// closes nothing, and the next pass re-decides. A parked A/B side is not
// skipped: a side drained before the flip is asked for on the same terms as
// any node, the reorder_point opt-out honoured and a bin inbound seen. Another
// part's bin breaches a consume level, and its parts a production one, except
// at a position a changeover is changing, which its gate holds.
// PIN: TestLevelSweep_APositionHoldingAnotherPartsBin, TestLevelSweep_AProductionPositionHoldingAnotherPartsParts, TestChangeoverCancel_APositionItChangesAsksNothing
func (e *Engine) sweepNodeLevel(node *processes.Node, runtime *processes.RuntimeState, claim *processes.NodeClaim, lineOff *domain.AutoReorderFlip) {
	if node == nil || runtime == nil || claim == nil {
		return
	}
	// manual_swap nodes (loaders, unloaders) have no PLC tag on their
	// contents, so their count is a declaration, not a measurement; loader
	// replenishment is Core's, and Core's loaders are asked too: one drawn over
	// a position leaves the claim stored there (synthLoaderClaim).
	// PIN: TestLevelSweep_AWindowOfCoresLoadersIsNotAskedFor
	if claim.IsLoaderNode() || e.synthLoaderClaim(node.CoreNodeName) != nil {
		return
	}
	// The claim's part on hand (RuntimeState.ClaimPartOnHand): none where a
	// consume seat records another part, so its level breaches and the ask
	// below, REQUEST's own swap, lifts that bin; none where a production
	// position's bin holds another part's parts, breached below.
	remaining := runtime.ClaimPartOnHand(claim)

	// The evaluators stamp and clear below_reorder_since, reached only from
	// here, and run whatever auto_reorder says: the flag governs whether the
	// Edge acts, not whether a shortfall is recorded. One level (DemandLevel)
	// serves the evaluator and the order decision; only the comparison's
	// direction is per role. A level of 0 is the opt-out on either side.
	level := claim.DemandLevel()
	if level <= 0 {
		return
	}
	var breached bool
	switch claim.Role {
	case protocol.ClaimRoleConsume:
		e.evaluateCellLevel(claim, remaining)
		breached = remaining <= level
	case protocol.ClaimRoleProduce:
		// A bin holding another part's parts is breached as a full one is: the
		// process cannot fill it with its claim's part, so REQUEST's
		// production swap below lifts it now.
		other := runtime.HoldsAnotherPartsParts(claim)
		e.evaluateProduceLevel(claim, remaining, other)
		breached = remaining >= level || other
	default:
		return
	}

	// RECOMPUTED, NOT TAKEN FROM THE EVALUATOR'S RETURN VALUE, and the
	// difference is the hysteresis band. Inside it the evaluator reports its
	// first return from the FLAG — correct for "is this episode still running",
	// wrong for "should we order". A cell at 26 against a level of 25 sits in
	// the band with the flag still set, and the tick never ordered there.
	if !breached || !claim.AutoReorder {
		return
	}
	// A HOLD AT THE POSITION — a retry after a failure, a line gone idle, a
	// person's cancel — or the line switched off, decided by the one decider
	// the station view reads too, from the keeper row the runtime read carried
	// and the process row: no statement, and the dedup read below is not made
	// for a held position.
	if held := domain.AutoReorderHeld(claim, lineOff, runtime, e.reconcilerClock().Now()); held.Holds() {
		e.debugFn("demand_sweep: node %s below its level, but its auto-reorder is held: %s", node.Name, held.Sentence)
		return
	}

	// The dedup is the node: process_node_id is written by the Edge at create
	// time, so this sees an order this pass made a moment ago (origin_id is
	// written only by Core's projection), and a bin already inbound from any
	// path; an episode-grain count would let two nodes of one process
	// sharing a payload shadow each other.
	rows, err := e.db.ListActiveOrdersByProcessNode(node.ID)
	if err != nil {
		e.logFn("demand_sweep: node %s is below its level but its in-flight orders cannot be read (%v) "+
			"— asking for nothing this pass; the next one re-decides", node.Name, err)
		return
	}
	// orderWorksTheCell, not the bare query, and this return is the reason the
	// AUTOMATIC half of the feature exists for consume cells at all. It sits
	// above CanAcceptOrders, so without the filter a departed leg stops the
	// sweep here and the guards downstream never get asked. See leg_departure.go.
	for _, o := range rows {
		// A carrier coming to another of the claim's positions (a keep-staged
		// refill, a bin sent to an index line's back) does not work the cell
		// (comingToAnotherPosition): read as working it, every such trip would
		// silence the keeper, and a dry market would silence it for good.
		if !worksTheCell(&o, claim) {
			continue
		}
		e.debugFn("demand_sweep: node %s below its level, but order %d (%s, %s) already points here",
			node.Name, o.ID, o.OrderType, o.Status)
		return
	}
	// One door call's guard reads, shared by the participant gate and the
	// request's guards, over the rows this pass holds (the node, its runtime
	// row and the claim: same columns, same precedence); nothing this pass
	// writes reaches them first.
	// PIN: TestLevelSweep_WhatTheAsksMint
	g := newGuardReads(node)
	if canAccept, reason := e.canAcceptOrdersWith(g, node, runtime, claim); !canAccept {
		e.debugFn("demand_sweep: node %s below its level but not accepting orders: %s", node.Name, reason)
		return
	}

	e.logFn("demand_sweep: node %s role=%s remaining=%d — below its level with nothing in flight; asking",
		node.Name, claim.Role, remaining)
	var askErr error
	switch claim.Role {
	case protocol.ClaimRoleConsume:
		_, askErr = e.requestNodeFromClaim(g, node, runtime, claim, 1, protocol.EpisodeTriggerAutoreorder)
	case protocol.ClaimRoleProduce:
		_, askErr = e.requestProduceSwapFor(g, node, runtime, claim, protocol.EpisodeTriggerAutoreorder)
	}
	if askErr != nil {
		// Not an error state. The guards downstream refuse for good reasons and
		// say why; the level is still breached, so the next pass asks again.
		e.logFn("demand_sweep: ask for node %s refused: %v", node.Name, askErr)
	}
}

// reconcileDemandEpisodes is one pass. Split from the loop so tests drive it
// directly rather than waiting on a ticker.
func (e *Engine) reconcileDemandEpisodes() {
	open, err := e.db.ListOpenDemandOrigins()
	if err != nil {
		e.logFn("demand_reconciler: list open episodes: %v", err)
		return
	}
	for i := range open {
		ep := &open[i]
		reason, stale, err := e.episodePreconditionGone(ep)
		if err != nil {
			// A read failure is NOT evidence the precondition is gone. Leaving
			// the episode open is the honest outcome — the next pass asks
			// again, and a check that cannot see its input must never render
			// as a finding.
			e.logFn("demand_reconciler: evaluate %s: %v", ep.EpisodeKey, err)
			continue
		}
		if !stale {
			// Only a row at revision 0 is sent: this pass republishes nothing else.
			if ep.Revision == store.RevisionUnsent {
				e.resendUnsentOpen(ep)
			}
			continue
		}
		e.logFn("demand_reconciler: closing %s (origin=%s kind=%s) — precondition no longer holds: %s",
			ep.EpisodeKey, ep.OriginID, ep.Kind, reason)
		e.closeEpisode(ep.EpisodeKey, reason, protocol.ClosedBySweep)
	}
}

// episodePreconditionGone asks whether one episode should still be open, and
// says WHY it should not.
//
// The reason is not decoration. "recovered" and "claim_removed" are different
// facts about the plant — one is a cell that got its material, the other is a
// need that stopped being asked because the configuration moved underneath it.
// A surface that merged them could not tell a healthy ending from a silent
// disappearance.
func (e *Engine) episodePreconditionGone(ep *store.OpenOrigin) (reason string, gone bool, err error) {
	switch ep.Kind {
	case protocol.EpisodeKindCell:
		return e.cellPreconditionGone(ep)
	case protocol.EpisodeKindChangeover:
		return e.changeoverPreconditionGone(ep)
	default:
		// Threshold episodes belong to Core's sweep and must never be closed
		// from here: Edge cannot read a plant-wide in-loop total, so it has no
		// basis to say the precondition failed. An unknown kind is left alone
		// for the same reason — silence beats a guess.
		return "", false, nil
	}
}

// cellPreconditionGone: is any claim on this process still below its level for
// this payload and direction?
func (e *Engine) cellPreconditionGone(ep *store.OpenOrigin) (string, bool, error) {
	// The episode stores the claim's role (ep.Direction), so the sweep reads
	// it as is, with no translation that could pick the wrong role.
	role := string(ep.Direction)
	breached, err := e.db.CellLevelStillBreached(ep.ProcessID, ep.PayloadCode, role)
	if err != nil {
		return "", false, err
	}
	if breached {
		return "", false, nil
	}
	// The flag is not set anywhere that counts. Two ways that happens, and they
	// are different facts: the level came back up (the rising edge cleared it,
	// and the close simply did not land), or there is no such claim to be
	// below any more. Ask which.
	claimed, err := e.db.CellPayloadStillClaimed(ep.ProcessID, ep.PayloadCode, role)
	if err != nil {
		return "", false, err
	}
	if claimed {
		return protocol.CloseReasonRecovered, true, nil
	}
	return protocol.CloseReasonClaimRemoved, true, nil
}

// changeoverPreconditionGone: is the changeover row still running?
func (e *Engine) changeoverPreconditionGone(ep *store.OpenOrigin) (string, bool, error) {
	parsed, err := protocol.ParseEpisodeKey(ep.EpisodeKey)
	if err != nil {
		return "", false, err
	}
	co, err := e.db.GetProcessChangeoverByID(parsed.ChangeoverID)
	if err != nil {
		return "", false, err
	}
	if co == nil {
		// The row is gone. A changeover that was deleted rather than resolved
		// did not complete, and calling it complete would inflate every
		// changeover success figure that ever reads this column.
		return protocol.CloseReasonCancelled, true, nil
	}
	switch co.State {
	case domain.ChangeoverCompleted:
		return protocol.CloseReasonChangeoverComplete, true, nil
	case domain.ChangeoverCancelled:
		return protocol.CloseReasonCancelled, true, nil
	default:
		return "", false, nil
	}
}

// sweepNodeLevelNow runs the level decision for one node immediately, off the
// period.
//
// A LATENCY OPTIMISATION, IN THE SENSE THIS FILE'S HEADER ALREADY USES — the
// same relationship the notification close paths have to the close sweep. It
// makes nothing possible that the next pass would not do anyway, so a caller
// that forgets it costs a minute and never correctness.
func (e *Engine) sweepNodeLevelNow(nodeID int64) {
	node, err := e.db.GetProcessNode(nodeID)
	if err != nil {
		e.logFn("demand_sweep: immediate level check for node %d: %v", nodeID, err)
		return
	}
	runtime, err := e.db.EnsureProcessNodeRuntime(nodeID)
	if err != nil {
		e.logFn("demand_sweep: immediate level check for node %d: %v", nodeID, err)
		return
	}
	process, err := e.db.GetProcess(node.ProcessID)
	if err != nil {
		e.logFn("demand_sweep: immediate level check for node %d: %v", nodeID, err)
		return
	}
	e.sweepNodeLevel(node, runtime, requestedClaimForProcess(e.db, process, node), process.AutoReorderOff())
}
