package engine

import (
	"log"
	"shingoedge/release"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	ordermgr "shingoedge/orders"
	"shingoedge/store/processes"
)

// applyChangeoverPlan creates orders for each NodeAction in the plan, links
// them to their changeover node tasks, and advances the task state.
//
// Error handling policy: log and continue. A failure on one node must not
// abort the rest of the changeover.
//
// The pulling side of a sequential pair goes last, and is held while its
// partner's leg is still to deliver (changeover_sequential_order.go).
func (e *Engine) applyChangeoverPlan(co *processes.Changeover, plan changeover.Plan) {
	var pulling []changeover.NodeAction
	for _, action := range plan.Actions {
		if _, ok := e.sequentialPartnerToHoldFor(action); ok {
			pulling = append(pulling, action)
			continue
		}
		e.applyPlannedAction(co, action)
	}
	for _, action := range pulling {
		if e.pullingSideHeld(co, plan, action) {
			log.Printf("changeover: %s's leg is held until its partner's leg delivers", action.NodeName)
			continue
		}
		e.applyPlannedAction(co, action)
	}
}

// applyPlannedAction is one action of applyChangeoverPlan.
func (e *Engine) applyPlannedAction(co *processes.Changeover, action changeover.NodeAction) {
	nodeTask, err := e.db.GetChangeoverNodeTaskByNode(co.ID, action.NodeID)
	if err != nil {
		log.Printf("changeover: cannot find node task for %s: %v", action.NodeName, err)
		return
	}
	if action.Err != nil {
		e.failNodeTask(nodeTask, action, action.Err.Error())
		return
	}
	e.applyNodeAction(nodeTask, action)
}

// failNodeTask puts a node task START could not order in error, with the
// reason on it: the task's skip_note, which the node's row on the Changeover
// page shows beside Retry and Skip (node-actions.html). Its callers are an
// order START could not create, and a planned action in error: one whose
// entering style names no inbound source, which waits here
// (cannotPlanError.Waits), or one START's own check refuses before anything is
// ordered (refuseUnplannable, rule 13;
// TestChangeoverFlow_AStartThatCannotPlanAPositionPlacesNoOrder), reached only
// when the plan built once the position is clear (planClearPositions), or a
// Retry's, differs from the one START checked.
func (e *Engine) failNodeTask(nodeTask *processes.NodeTask, action changeover.NodeAction, reason string) {
	log.Printf("changeover: auto-create orders for %s (%s): %s — Retry or Skip it on the Changeover page",
		action.NodeName, action.Situation, reason)
	if err := e.db.UpdateChangeoverNodeTaskState(nodeTask.ID, domain.NodeTaskError); err != nil {
		log.Printf("changeover: update node task %d state to error: %v", nodeTask.ID, err)
	}
	if err := e.db.SetChangeoverNodeTaskSkipNote(nodeTask.ID, reason); err != nil {
		log.Printf("changeover: the reason on node task %d: %v", nodeTask.ID, err)
	}
}

// applyNodeAction makes action's orders and names them on nodeTask. Why the
// position was not ordered before goes first (SkipNote): a leg that fails here
// says why itself (failNodeTask).
// PIN: TestSequentialChangeover_AHeldLegThatCannotBePlannedSaysWhy
func (e *Engine) applyNodeAction(nodeTask *processes.NodeTask, action changeover.NodeAction) {
	nodeID := action.NodeID
	if nodeTask.SkipNote != "" {
		if err := e.db.SetChangeoverNodeTaskSkipNote(nodeTask.ID, ""); err != nil {
			log.Printf("changeover: clear the reason on node task %d: %v", nodeTask.ID, err)
		}
	}

	// A tooling evacuate stops the press, so nothing is pulling: clear
	// active_pull on both positions, or the release guard (which refuses to
	// strip a position the line pulls from) would refuse the tooling-done
	// release. The guard reads the bit on a sequential pair alone; a
	// press-index pair is never cleared (clearActivePullForEvacuate).
	if action.Situation == string(SituationEvacuate) {
		e.clearActivePullForEvacuate(nodeID)
	}

	// The changeover's episode, read once per action so both legs of a swap
	// take the same origin; without it the legs reach Core as orphans and the
	// open episode has no children (reconcileChildlessEpisodes would close it).
	origin := e.changeoverOrigin(nodeTask.ProcessChangeoverID)

	// Both uuids before either create (mintPairableLegUUID), so neither leg
	// is ever unpaired and pairing needs no read-back. Creation order still
	// decides which leg Core is asked for first (the outbox drains by id).
	// Only complex legs get one: a retrieve carries no SiblingOrderUUID, and
	// Core pairs on the forward pointer alone (coordinatedPairLegs).
	// PIN: TestChangeoverApplier_BothLegsGoOutPaired
	supplyUUID, evacUUID := mintPairableLegUUID(action.SupplyOrder), mintPairableLegUUID(action.EvacOrder)
	supplySib, evacSib := evacUUID, supplyUUID

	var supplyID, evacID *int64
	if action.SupplyOrder != nil {
		id, err := e.createPlannedOrder(nodeID, action.SupplyOrder, supplySib, supplyUUID, origin)
		if err != nil {
			e.failNodeTask(nodeTask, action, "its new bin's order could not be made: "+err.Error())
			return
		}
		supplyID = &id
		if action.ClearsAtStart {
			e.lockClearingCount(nodeID, id)
		}
	}
	if action.EvacOrder != nil {
		id, err := e.createPlannedOrder(nodeID, action.EvacOrder, evacSib, evacUUID, origin)
		if err != nil {
			// The supply already exists, and the task names the leg to Retry,
			// which is refused while it is live (ReplanChangeoverNode); a
			// CANCEL's act on Core ends it at the task's position. PIN:
			// TestKanbanPin_ALegCreatedBeforeTheApplyFailedDiesWithTheCancel.
			if supplyID != nil {
				if err := e.db.LinkChangeoverNodeOrders(nodeTask.ID, supplyID, nil); err != nil {
					log.Printf("changeover: link supply order for node task %d: %v", nodeTask.ID, err)
				}
			}
			e.failNodeTask(nodeTask, action, "the order to take its old bin away could not be made: "+err.Error())
			return
		}
		evacID = &id
		if action.ClearsAtStart && supplyID == nil {
			e.lockClearingCount(nodeID, id) // a marked drop: its evac is the lift
		}
	}

	if supplyID != nil || evacID != nil {
		if err := e.db.LinkChangeoverNodeOrders(nodeTask.ID, supplyID, evacID); err != nil {
			log.Printf("changeover: link orders for node task %d: %v", nodeTask.ID, err)
		}
	}
	// The durable supply/evac sibling link, as sendSwap writes it:
	// isSupplyLeg and the supply bin guard read SiblingOrderID. A failure is
	// logged and the plan goes on: the orders exist, and one node's failure
	// must not abort the rest; ComputeSwapReady then reads false for the pair.
	// PIN: TestChangeoverApplier_LinksTheTwoRobotPairBothWays
	if supplyID != nil && evacID != nil {
		if err := e.db.LinkOrderSiblings(*supplyID, *evacID); err != nil {
			log.Printf("changeover: link order siblings %d↔%d for node task %d: %v",
				*supplyID, *evacID, nodeTask.ID, err)
		}
	}
	// Point the node's runtime slots at this cycle's legs (active = supply,
	// staged = evac), as every operator pair site does; nil clears a slot the
	// action left out. A stale pointer shadows ResolveSwapPair's task
	// fallback, and RELEASE disappears. Log-and-continue, as above.
	// PIN: TestChangeoverApplier_RepointsRuntimeAtNewLegs
	if supplyID != nil || evacID != nil {
		if err := e.db.UpdateProcessNodeRuntimeOrders(nodeID, supplyID, evacID); err != nil {
			log.Printf("changeover: update runtime orders for node %d (supply=%v evac=%v): %v",
				nodeID, supplyID, evacID, err)
		}
	}
	if action.NextState != "" {
		if err := e.db.UpdateChangeoverNodeTaskState(nodeTask.ID, action.NextState); err != nil {
			log.Printf("changeover: update node task %d state to %s: %v", nodeTask.ID, action.NextState, err)
		}
	}

	logChangeoverAction(action, supplyID, evacID)
}

// mintPairableLegUUID pre-mints a uuid for a leg that can actually carry a
// sibling pointer to Core, and returns "" for one that cannot (nil, or a
// retrieve spec — see the call site).
func mintPairableLegUUID(spec *changeover.OrderSpec) string {
	if spec == nil || spec.Complex == nil {
		return ""
	}
	return ordermgr.NewOrderUUID()
}

// specSteps is a planned leg's complex steps, or nil for a leg with none.
func specSteps(spec *changeover.OrderSpec) []protocol.ComplexOrderStep {
	if spec == nil || spec.Complex == nil {
		return nil
	}
	return spec.Complex.Steps
}

// createPlannedOrder creates one leg. orderUUID is the pre-minted uuid for this
// leg (empty for a single-order spec, which mints its own); siblingUUID is its
// partner's.
func (e *Engine) createPlannedOrder(nodeID int64, spec *changeover.OrderSpec, siblingUUID, orderUUID string, origin ordermgr.Origin) (int64, error) {
	switch {
	case spec.Complex != nil:
		return e.createComplexFromSpec(nodeID, spec.Complex, siblingUUID, orderUUID, origin)
	case spec.Retrieve != nil:
		return e.createRetrieveFromSpec(nodeID, spec.Retrieve, origin)
	}
	return 0, nil
}

func (e *Engine) createComplexFromSpec(nodeID int64, c *changeover.ComplexOrderSpec, siblingUUID, orderUUID string, origin ordermgr.Origin) (int64, error) {
	steps, firstWait := c.Steps, -1
	if c.CurtainWaits {
		// The changeover created this leg, not a press: a live curtain at its
		// wait asks for a RELEASE press (Q8).
		steps, firstWait = withCurtainWaits(c.Steps, e.curtainedCoreNodes(),
			func(n string) protocol.ComplexOrderStep { return stationWait(n, release.PurposeReady) })
	}
	o, err := e.orderMgr.CreateComplexOrderPaired(&nodeID, 1, c.DeliveryNode, c.ProcessNode, steps, c.AutoConfirm, c.PayloadCode, siblingUUID, orderUUID, origin)
	if err != nil {
		return 0, err
	}
	e.writeCreationIntent(o.ID, firstWait, release.PurposeReady, "", release.Choices{})
	return o.ID, nil
}

func (e *Engine) createRetrieveFromSpec(nodeID int64, r *changeover.RetrieveOrderSpec, origin ordermgr.Origin) (int64, error) {
	o, err := e.orderMgr.CreateRetrieveOrder(ordermgr.RetrieveSpec{Process: &nodeID, Delivery: r.DeliveryNode,
		Source: r.SourceNode, Staging: r.StagingNode, Payload: r.PayloadCode, Quantity: 1, Empty: r.RetrieveEmpty,
		AutoConfirm: r.AutoConfirm, Origin: origin})
	if err != nil {
		return 0, err
	}
	return o.ID, nil
}

func logChangeoverAction(action changeover.NodeAction, supplyID, evacID *int64) {
	switch action.LogTag {
	case "swap":
		log.Printf("changeover: swap node %s — supply=%d (staging), evac=%d (swap w/ wait)", action.NodeName, derefID(supplyID), derefID(evacID))
	case "swap_sequential":
		log.Printf("changeover: swap node %s — order=%d (this position's own trip, at its ready wait)", action.NodeName, derefID(supplyID))
	case "evacuate_staged_position":
		log.Printf("changeover: tool change node %s — order=%d (cleared at START, held at staging for Tooling done)", action.NodeName, derefID(supplyID))
	case "carryover_outbound_staging":
		log.Printf("changeover: tool change node %s — order=%d (its part carries over: out to staging and back on Tooling done)", action.NodeName, derefID(supplyID))
	case "drop":
		if action.ClearsAtStart {
			log.Printf("changeover: drop node %s — evac=%d (marked: cleared at START, nothing comes back)", action.NodeName, derefID(evacID))
			break
		}
		log.Printf("changeover: drop node %s — evac=%d (single-robot release w/ staged wait)", action.NodeName, derefID(evacID))
	case "add":
		log.Printf("changeover: add node %s — supply=%d (direct deliver; node is new in this style, no evacuation)", action.NodeName, derefID(supplyID))
	default:
		// A tag this switch does not name still says what it created: a new
		// shape is never applied silently.
		log.Printf("changeover: %s node %s — supply=%d evac=%d", action.LogTag, action.NodeName, derefID(supplyID), derefID(evacID))
	}
}

func derefID(id *int64) int64 {
	if id == nil {
		return 0
	}
	return *id
}

// changeoverOrigin returns the demand episode a changeover's orders belong to,
// the origin openChangeoverEpisode stamped on the changeover row, so every
// changeover door attributes its orders the same way. A read failure does not
// block the changeover: the leg carries nothing and Core classifies it.
func (e *Engine) changeoverOrigin(processChangeoverID int64) ordermgr.Origin {
	originID, err := e.db.GetChangeoverOriginID(processChangeoverID)
	if err != nil {
		e.logFn("changeover: read episode for changeover %d: %v — orders will be unattributed",
			processChangeoverID, err)
		return ordermgr.Origin{}
	}
	if originID == "" {
		// The changeover has no episode. Not an error and not no_demand: the
		// episode exists for every changeover this build opens, so an empty one
		// here means an older row, and Core's orphan class is the true answer.
		return ordermgr.Origin{}
	}
	return ordermgr.Attached(originID)
}

// clearActivePullForEvacuate drops the pull bit on a position being evacuated
// for tooling, and on its A/B partner; not on a press-index pair, whose seat
// pulls for the pair's whole life (cleared, it would skip every produce tick
// after the tool change). Best-effort: a stale bit costs a release warning the
// operator can confirm through, a refused apply the whole changeover.
// PIN: TestPressIndex_ToolingEvacuateLeavesThePressPulling
func (e *Engine) clearActivePullForEvacuate(nodeID int64) {
	node, err := e.db.GetProcessNode(nodeID)
	if err != nil || node == nil {
		log.Printf("changeover: evacuate could not read node %d to clear active_pull: %v", nodeID, err)
		return
	}
	claim := e.claimAtNode(node)
	pressIndex := claim.WorksSecondPosition() && claim.PairedCoreNode != ""
	ids := []int64{nodeID}
	if claim != nil && claim.PairedCoreNode != "" {
		if nodes, lErr := e.db.ListProcessNodesByProcess(node.ProcessID); lErr == nil {
			for i := range nodes {
				if nodes[i].CoreNodeName == claim.PairedCoreNode {
					ids = append(ids, nodes[i].ID)
				}
			}
		}
	}
	for _, id := range ids {
		e.db.EnsureProcessNodeRuntime(id)
		if pressIndex {
			continue
		}
		if err := e.db.SetActivePull(id, false); err != nil {
			log.Printf("changeover: evacuate could not clear active_pull on node %d: %v", id, err)
		}
	}
	if pressIndex {
		log.Printf("changeover: tooling evacuate at node %s — a press-index pair has no parked side; active_pull left set",
			node.CoreNodeName)
		return
	}
	// An A/B pair is dark on both sides until a carrier lands on it: no
	// release or cutover relights it (commitFlip flips only from a pulling
	// side), and the first carrier to land lights its side
	// (lightDarkSequentialPair); until then its produce ticks are skipped.
	// PIN: TestSequential_ADarkPairLightsTheSideTheNextCarrierLandsOn
	log.Printf("changeover: tooling evacuate at node %s — active_pull cleared on %d position(s); "+
		"the process is down, so the line is pulling from nothing; a sequential pair is lit again "+
		"on the position the next carrier lands on", node.CoreNodeName, len(ids))
}

// lockClearingCount is what a Ready press's release does, for a lift a tool
// change makes at START with no release in front of it (NodeAction.ClearsAtStart):
// the departing produce carrier's count is final here, so its release-time
// ingest ships and the seat lets the carrier go (finalizeDepartingProduce),
// before the robot lifts. START is the operator's press. A consume position
// ships no count, as its release ships none; a seat with no count ships
// nothing. Once per order, through the release ledger, so a later release of
// the same leg ships nothing more.
func (e *Engine) lockClearingCount(nodeID, orderID int64) {
	node, err := e.db.GetProcessNode(nodeID)
	if err != nil || node == nil {
		log.Printf("changeover: lock the count at START for node %d: read node: %v", nodeID, err)
		return
	}
	runtime, err := e.db.GetProcessNodeRuntime(nodeID)
	if err != nil {
		log.Printf("changeover: lock the count at START for node %s: read seat: %v", node.Name, err)
		return
	}
	resident, err := e.residentClaim(node, runtime)
	if err != nil || resident == nil || resident.Role != protocol.ClaimRoleProduce {
		return
	}
	order, err := e.db.GetOrder(orderID)
	if err != nil {
		log.Printf("changeover: lock the count at START for node %s: read order %d: %v", node.Name, orderID, err)
		return
	}
	if err := e.finalizeDepartingProduce(node, order, finalizeBy{origin: release.OriginChangeoverNode, changeover: true}); err != nil {
		log.Printf("changeover: lock the count at START for node %s: %v", node.Name, err)
	}
}
