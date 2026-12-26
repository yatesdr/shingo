// operator_changeover_cutover.go: process-wide cutover and completion.
// completeCutover is the one door every completion of a changeover goes
// through: the operator's CUTOVER, the CATID monitor's fire, the admin switch
// and the boot restore. The completion chain never calls it; a terminal
// transition only pokes the monitor (pokeCutover). A Sequential pair has no
// cutover button of its own: releasing a sequential position moves the line
// to its partner, guarded by the partner's readiness, so the per-node release
// is its cutover.

package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// canCompleteChangeover reports whether a changeover row may transition to
// completed: every changeover_node_tasks row is terminal
// (domain.IsNodeTaskStateTerminal), and every order a task links that places a
// bin at a participant node is terminal (orderGatesCutover). It returns (false,
// blockers, nil) when blocked, one structured blocker per reason, which feed
// both the click-time toast (domain.BlockersToReasons, byte-identical) and the
// live "waiting on:" panel. Every blocker is Hard: the door's CutoverForced
// records them and completes anyway, and nothing else overrides them.
func (e *Engine) canCompleteChangeover(changeoverID int64) (bool, []domain.Blocker, error) {
	tasks, err := e.db.ListChangeoverNodeTasks(changeoverID)
	if err != nil {
		return false, nil, err
	}
	blockers, err := e.cutoverBlockers(changeoverID, tasks)
	return err == nil && len(blockers) == 0, blockers, err
}

// cutoverBlockers is canCompleteChangeover's answer over the changeover's tasks
// as read: nil when nothing blocks.
func (e *Engine) cutoverBlockers(changeoverID int64, tasks []processes.NodeTask) ([]domain.Blocker, error) {
	var blockers []domain.Blocker
	for _, task := range tasks {
		if !domain.IsNodeTaskStateTerminal(task.State, task.Situation) {
			blockers = append(blockers, domain.Blocker{
				Reason:   fmt.Sprintf("task at node %s in %s", task.NodeName, task.State),
				NodeName: task.NodeName,
				Hard:     true,
			})
		}
	}
	// Conjunct 2′: an order gates cutover only when it places a bin at a
	// participant node (protocol.PlacesBinAt over its own steps), so an evac
	// driving its old bin to the market does not block; its slot-clear flows
	// into conjunct 1. This expression is the hard conjunct. An order whose
	// steps cannot be read gates (fail closed); delivery_node is never read.
	participants, err := e.db.ListChangeoverParticipants(changeoverID)
	if err != nil {
		return nil, err
	}
	participantNames := make([]string, 0, len(participants))
	for _, p := range participants {
		participantNames = append(participantNames, p.CoreNodeName)
	}

	for _, orderID := range linkedOrderIDs(tasks) {
		order, err := e.db.GetOrder(orderID)
		if err != nil {
			// A missing order row is deliberately NOT a blocker: the order was
			// GC'd or never persisted, and refusing cutover over a row nobody
			// can act on would wedge the changeover permanently.
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, err
		}
		if protocol.IsTerminal(order.Status) {
			continue
		}
		if !e.orderGatesCutover(order.ID, participantNames) {
			continue
		}
		blockers = append(blockers, domain.Blocker{
			Reason:  fmt.Sprintf("order %d in %s", order.ID, order.Status),
			OrderID: order.ID,
			Hard:    true,
		})
	}
	return blockers, nil
}

// filledSide is a side of a Sequential pair the changeover left out on its
// empty whose bin the line has put the leaving style's parts in since.
type filledSide struct {
	task    *processes.NodeTask
	blocker domain.Blocker
}

// sidesFilledSince looks again at each side of a Sequential pair the changeover
// co left out (sideHoldsAnEmpty; only a pair's side is left out holding an
// empty): one whose bound bin holds parts by the station's count is in the
// answer, its blocker naming the bin. The line runs the leaving style until the
// flip, so the parts are that style's; past the flip (an Edge that stopped
// before the row was finished) they are the entering one's, and none is
// answered. A count nothing can vouch for says nothing. With no side left out
// it reads nothing.
// PIN: TestCutover_ASideLeftOutThatHoldsPartsIsSwappedFirst, TestCutover_AFlipLeftUnfinishedIsNotHeldByPartsMadeSince
func (e *Engine) sidesFilledSince(co *processes.Changeover, tasks []processes.NodeTask) ([]filledSide, error) {
	var out []filledSide
	var process *processes.Process
	for i := range tasks {
		t := &tasks[i]
		if t.State != domain.NodeTaskUnchanged || t.Situation == string(SituationUnchanged) || t.FromClaimID == nil {
			continue
		}
		from, err := e.db.GetStyleNodeClaim(*t.FromClaimID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && from.ABPartner() == "") {
			continue
		}
		if err == nil && process == nil {
			process, err = e.db.GetProcess(co.ProcessID)
		}
		if err != nil {
			return nil, err
		}
		if process.ActiveStyleID != nil && *process.ActiveStyleID == co.ToStyleID {
			return nil, nil
		}
		rt, err := e.db.GetProcessNodeRuntime(t.ProcessNodeID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if drainOf(rt, counterWired(process)) != NotDrained {
			continue
		}
		out = append(out, filledSide{task: t, blocker: domain.Blocker{
			Reason:   fmt.Sprintf("%s at %s holds parts of the style leaving", e.boundBinName(from.CoreNodeName, *rt.ActiveBinID), t.NodeName),
			NodeName: t.NodeName,
			Hard:     true,
		}})
	}
	return out, nil
}

// boundBinName is bin, bound at coreNode's seat, by the label the bins copy
// gives it; "the bin" when the copy cannot answer or shows another there.
func (e *Engine) boundBinName(coreNode string, bin int64) string {
	if rows, err := e.binsForDecision(coreNode); err == nil && rows[coreNode].BinID == bin && rows[coreNode].BinLabel != "" {
		return "bin " + rows[coreNode].BinLabel
	}
	return "the bin"
}

// swapFilledSides puts each side back to waiting, with why, tells the stations,
// and decides the changeover at its one point, which orders their swaps the
// usual way (planClearPositions). The caller holds cutoverMu and read co active
// under it, so the point plans, and does not finish a cancel, which takes that
// mutex.
func (e *Engine) swapFilledSides(co *processes.Changeover, sides []filledSide) {
	for _, s := range sides {
		if err := e.db.UpdateChangeoverNodeTaskState(s.task.ID, domain.NodeTaskWaiting); err != nil {
			log.Printf("cutover: changeover %d: put %s back to waiting: %v", co.ID, s.task.NodeName, err)
			continue
		}
		if err := e.db.SetChangeoverNodeTaskSkipNote(s.task.ID, s.blocker.Reason); err != nil {
			log.Printf("changeover: the reason on node task %d: %v", s.task.ID, err)
		}
	}
	e.changeoverPointFor(co)
	e.Events.Emit(Event{Type: EventChangeoverChanged, Payload: ChangeoverChangedEvent{ProcessID: co.ProcessID,
		Action: "side-waits"}})
}

// orderGatesCutover reports whether an order places a bin at any node the
// changeover reconfigures (protocol.Arriving over its whole plan); an order
// whose shape cannot be read, or that has no steps (a single-leg order),
// gates. That is exact here because the gate sees only the changeover's own
// orders: every single-leg order a changeover creates delivers to a node being
// reconfigured (the RetrieveOrderSpec sites in changeover_planner.go), and
// every evacuation leg is multi-leg (complexSpecWithPayload). A single-leg
// evacuation spec would break that; then this should become
// orderPlacesBinAtAny.
func (e *Engine) orderGatesCutover(orderID int64, participantNames []string) bool {
	stepsJSON, err := e.db.GetOrderStepsJSON(orderID)
	if err != nil || stepsJSON == "" {
		return true // cannot read the leg's shape — block, per the note above
	}
	steps, err := decodeSteps(stepsJSON)
	if err != nil {
		return true // an unreadable itinerary blocks
	}
	return protocol.Arriving(steps, participantNames...)
}

// ChangeoverGateStatus is the read-only projection of the cutover gate for
// the active changeover on a process: can it complete, and if not, what is it
// waiting on. It mutates nothing, so the HMI can poll it. The cutover also looks
// at each side the changeover left out and orders the swap of one it finds
// filled (sidesFilledSince); nothing orders it before, so the poll does not list
// it as waited on. (true, nil, nil) when no changeover is active, which the
// panel renders as "no changeover" rather than as an error.
func (e *Engine) ChangeoverGateStatus(processID int64) (bool, []domain.Blocker, error) {
	changeover, err := e.db.GetActiveProcessChangeover(processID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil, nil
		}
		return false, nil, err
	}
	return e.canCompleteChangeover(changeover.ID)
}

// linkedOrderIDs returns the deduped order IDs referenced by a changeover's
// node tasks — both the next-material and old-material-release legs — in
// first-seen order. canCompleteChangeover and the cutover auto-confirm
// pre-pass share it so they reason over exactly the same order set.
func linkedOrderIDs(tasks []processes.NodeTask) []int64 {
	seen := map[int64]struct{}{}
	var ids []int64
	for _, task := range tasks {
		for _, orderID := range []*int64{task.NextMaterialOrderID, task.OldMaterialReleaseOrderID} {
			if orderID == nil {
				continue
			}
			if _, dup := seen[*orderID]; dup {
				continue
			}
			seen[*orderID] = struct{}{}
			ids = append(ids, *orderID)
		}
	}
	return ids
}

// autoConfirmDeliveredLinkedOrders confirms any changeover-linked order the
// fleet has already delivered but the operator hasn't acknowledged. A
// delivered-but-unconfirmed order is non-terminal, so it would otherwise
// block canCompleteChangeover even though the material is physically on the
// line. ConfirmDelivery emits the completion synchronously, so the gate that
// runs immediately after sees the order as confirmed.
//
// in_transit/staged/faulted orders are left untouched — they still block the
// gate, as intended. On a ConfirmDelivery error the order is left delivered
// so the gate reports it rather than masking a real failure.
func (e *Engine) autoConfirmDeliveredLinkedOrders(changeoverID int64) error {
	tasks, err := e.db.ListChangeoverNodeTasks(changeoverID)
	if err != nil {
		return err
	}
	for _, orderID := range linkedOrderIDs(tasks) {
		order, err := e.db.GetOrder(orderID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		if order.Status != protocol.StatusDelivered {
			continue
		}
		if err := e.orderMgr.ConfirmDelivery(order.ID, order.Quantity); err != nil {
			log.Printf("cutover: auto-confirm delivered order %d failed, leaving for gate: %v", order.ID, err)
		}
	}
	return nil
}

// CutoverMode is how the changeover door treats a red gate.
type CutoverMode int

const (
	// CutoverGated refuses while the gate is red, with the gate's sentence.
	// The operator's CUTOVER, the monitor's 60 s declaration and the restore
	// use it. It has no bypass.
	CutoverGated CutoverMode = iota
	// CutoverForced evaluates the gate for the record only: the blockers it
	// overrides go on the row's notes and back to the caller, and the
	// triggered_by gains "-forced". Past a red gate it asks Core's act before
	// the flip (actBeforeForcedFlip), which leaves the changeover's own orders
	// alone; the Edge leaves every node task and order as it stands. A leg
	// still moving lands as an ordinary delivery once no changeover is active.
	// Its callers are counted by TestForceDoor_ThreeCallers.
	CutoverForced
)

// The triggered_by values the door and the switches write (domain.Changeover).
// A forced completion that overrode a red gate appends "-forced".
const (
	triggeredManual      = "manual"
	triggeredAutoCATID   = "auto-catid"
	triggeredAdminSwitch = "admin-switch"
	triggeredRestore     = "restore"
	triggeredForced      = "-forced"
)

// errNotTheOpenChangeover is the door's no-op: the changeover it was asked to
// complete is not the one open (it ended, or another opened). Nothing moved.
var errNotTheOpenChangeover = errors.New("the changeover is not the open one")

// errChangeoverCancelling is the door's refusal of a changeover a CANCEL has
// marked (domain.ChangeoverCancelling), in the words the floor reads.
var errChangeoverCancelling = errors.New("cannot cutover: the changeover is being cancelled")

// CompleteProcessProductionCutover is the operator's CUTOVER: the door, gated,
// on the changeover open now. With none open, or one that ended before the
// door took it, it is a logged no-op.
func (e *Engine) CompleteProcessProductionCutover(processID int64) error {
	changeover, err := e.db.GetActiveProcessChangeover(processID)
	if errors.Is(err, sql.ErrNoRows) {
		e.logFn("cutover: process %d has no changeover open — nothing to cut over", processID)
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = e.completeCutover(processID, changeover.ID, triggeredManual, CutoverGated); errors.Is(err, errNotTheOpenChangeover) {
		return nil
	}
	return err
}

// completeCutover is the door: under one engine mutex it completes changeover
// changeoverID on the process (the delivered-order pre-pass, the gate, the
// flip, the finalize). A changeover that is no longer open, or not the open
// one, is a logged no-op reported as errNotTheOpenChangeover. It returns the
// blockers a CutoverForced completion overrode; nil otherwise. The completion
// chain never calls it (it would take cutoverMu on a goroutine the door may
// hold it on); the chain pokes.
// PIN: TestDoor_CompletionChainOnlyPokes
func (e *Engine) completeCutover(processID, changeoverID int64, by string, mode CutoverMode) ([]domain.Blocker, error) {
	e.cutoverMu.Lock()
	defer e.cutoverMu.Unlock()
	return e.completeCutoverLocked(processID, changeoverID, by, mode)
}

// completeCutoverLocked is the door's body; the caller holds cutoverMu (the
// admin switch's third-style path completes, then flips, under one hold).
func (e *Engine) completeCutoverLocked(processID, changeoverID int64, by string, mode CutoverMode) ([]domain.Blocker, error) {
	changeover, err := e.db.GetActiveProcessChangeover(processID)
	if errors.Is(err, sql.ErrNoRows) {
		e.logFn("cutover: process %d changeover %d is not open — nothing to do (%s)", processID, changeoverID, by)
		return nil, errNotTheOpenChangeover
	}
	if err != nil {
		return nil, err
	}
	if changeover.ID != changeoverID {
		e.logFn("cutover: process %d changeover %d is not the open one (%d) — nothing to do (%s)",
			processID, changeoverID, changeover.ID, by)
		return nil, errNotTheOpenChangeover
	}
	// A changeover being cancelled is not cut over, gated or forced, and
	// nothing is written: its cancel finishes it (finishCancelIfClear).
	// PIN: TestChangeoverCancel_ACancellingChangeoverIsReadOffItsRow
	if changeover.State == domain.ChangeoverCancelling {
		e.logFn("cutover: process %d changeover %d is being cancelled — nothing to do (%s)", processID, changeoverID, by)
		return nil, errChangeoverCancelling
	}
	// Auto-confirm any linked order the fleet already delivered, so the gate
	// below isn't blocked on an operator clerical step for material that is
	// physically on the line. in_transit/staged/faulted still block.
	if err := e.autoConfirmDeliveredLinkedOrders(changeover.ID); err != nil {
		return nil, err
	}
	// The gate runs before the flip: a gated refusal must leave the style and
	// the row as they were. BlockersToReasons keeps the refusal byte-identical
	// to what it produced before blockers became structured — the 400 toast is
	// a contract the floor reads.
	tasks, err := e.db.ListChangeoverNodeTasks(changeover.ID)
	if err != nil {
		return nil, err
	}
	blockers, err := e.cutoverBlockers(changeover.ID, tasks)
	if err != nil {
		return nil, err
	}
	filled, err := e.sidesFilledSince(changeover, tasks)
	if err != nil {
		return nil, err
	}
	for _, s := range filled {
		blockers = append(blockers, s.blocker)
	}
	triggeredBy, notes := by, ""
	if len(blockers) > 0 {
		reasons := strings.Join(domain.BlockersToReasons(blockers), "; ")
		if mode == CutoverGated {
			if len(filled) > 0 {
				e.swapFilledSides(changeover, filled)
			}
			return nil, fmt.Errorf("cannot cutover: %s", reasons)
		}
		triggeredBy = by + triggeredForced
		notes = "forced past: " + reasons
		e.logFn("cutover: process %d changeover %d completed past its gate (%s): %s", processID, changeover.ID, by, reasons)
		e.actBeforeForcedFlip(changeover)
	}
	toStyleID := changeover.ToStyleID
	e.noteLanding(processID, changeover.FromStyleID)
	// The flip goes through the shared verb (lineside_strand.go) so it
	// strands the piles, syncs the reporting point AND publishes plant.claims.
	// Verb errors are returned: a failed write must not finalize the row.
	if err := e.flipActiveStyle(processID, &toStyleID); err != nil {
		return nil, err
	}
	return blockers, e.finalizeChangeoverRow(processID, changeover.ID, triggeredBy, notes)
}

// actBeforeForcedFlip is a forced cutover's Core act, queued ahead of the flip
// and not waited on, as a forced cutover is not a question:
// START's ask for the changeover (changeoverAskOfOpen), whose own orders Core
// leaves alone, so an order still bringing the outgoing part to its nodes is
// turned back while what the changeover put in motion carries on. Core not
// answering the kind, a changeover with no episode (Core could not tell its
// orders from the rest), or the ask not queued, is logged and the flip goes on.
// PIN: TestForcedCutover_AsksCoresActBeforeTheFlip
func (e *Engine) actBeforeForcedFlip(co *processes.Changeover) {
	if why := e.link.Takes(protocol.AskChangeoverAct); why != nil {
		e.logFn("cutover: changeover %d forced with no %s asked: %v", co.ID, protocol.AskChangeoverAct, why)
		return
	}
	ask, err := e.changeoverAskOfOpen(co)
	if err == nil && ask.Origin == "" {
		err = errors.New("the changeover has no episode")
	}
	var act *outAsk
	if err == nil {
		act, err = e.openAsk(protocol.AskChangeoverAct, ask, nil, nil)
	}
	if err == nil {
		if _, err = e.db.EnqueueOutbox(act.data, protocol.SubjectEdgeAsk); err != nil {
			act.forget()
		}
	}
	if err != nil {
		e.logFn("cutover: changeover %d forced with no act asked: %v", co.ID, err)
		return
	}
	act.leave()
	e.logFn("cutover: changeover %d forced: Core asked to act on the orders still coming to %s", co.ID,
		strings.Join(ask.Nodes, ", "))
}

// finalizeChangeoverRow runs the door's post-gate, post-flip steps: clear the
// target style, write the completed row (latched: a row another writer ended
// is processes.ErrChangeoverEnded), restart the keepers at the positions it
// changed (processes.RestartChangedPositions; a failure is logged), close the
// demand episode and open the post-cutover verify watch.
//
// Step order is load-bearing: restoreChangeoverState reads (active_style,
// changeover.state) jointly during crash recovery and the invariant it relies
// on is "active_style flipped ⇒ changeover writeable to completed."
// Reordering would break that recovery contract.
func (e *Engine) finalizeChangeoverRow(processID, changeoverID int64, triggeredBy, notes string) error {
	if err := e.db.SetTargetStyle(processID, nil); err != nil {
		return err
	}
	if err := e.db.UpdateProcessChangeoverStateWithTrigger(changeoverID, domain.ChangeoverCompleted, triggeredBy, notes); err != nil {
		return err
	}
	if err := processes.RestartChangedPositions(e.db.DB, changeoverID, clock.Now()); err != nil {
		e.logFn("cutover: process %d: %v", processID, err)
	}
	e.closeChangeoverEpisode(changeoverID, protocol.CloseReasonChangeoverComplete, protocol.ClosedByNotification)
	// Open the post-cutover part-id verification watch: within a short window, if
	// the press's live CATID still disagrees with the new active style, this
	// changeover is flagged for operator confirmation on the station.
	e.openPostCutoverVerify(processID, changeoverID, clock.Now())
	return nil
}

// pokeCutover tells the CATID monitor something that can change its decision
// on the process happened — a node task or order reached a terminal state, or
// a changeover started. Zero statements: a non-blocking send the monitor
// drains on its goroutine, dropped when the buffer is full or no monitor runs.
func (e *Engine) pokeCutover(processID int64) {
	select {
	case e.cutoverPokes <- processID:
	default:
	}
}
