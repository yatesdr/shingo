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
// abort the rest of the changeover. See 2567plandiscussion.md.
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

// failNodeTask puts a node task START (or Retry) could not order in error, with
// the reason on it: the task's skip_note, which the node's row on the
// Changeover page shows beside Retry and Skip (node-actions.html). Pin:
// TestChangeoverFlow_ANodeStartCannotPlanSaysWhy.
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

func (e *Engine) applyNodeAction(nodeTask *processes.NodeTask, action changeover.NodeAction) {
	nodeID := action.NodeID

	// ── A TOOLING EVACUATE STOPS THE PRESS, SO NOTHING IS PULLING ─────────
	//
	// An evacuate strips every position and the press goes down for the tool
	// change. `active_pull` nevertheless kept asserting that the line was still
	// drawing from one of them, because only a flip ever cleared it — and
	// that bit is now load-bearing: the release guard refuses to let a robot
	// strip a position the line is pulling from, which would have made the
	// tooling-done click unable to release the very legs it exists for.
	//
	// The honest fix is the model, not an exception in the guard. The line is
	// genuinely pulling from nothing here, so say so. Both positions, because an
	// evacuate takes the whole press and only the claimed side gets an action.
	// The guard reads the bit on a sequential pair alone (loadFlip,
	// linePullsFrom), and a press-index pair is never cleared: it has no parked
	// side (clearActivePullForEvacuate).
	if action.Situation == string(SituationEvacuate) {
		e.clearActivePullForEvacuate(nodeID)
	}

	// THE CHANGEOVER ALREADY HAS AN EPISODE AND ITS ORDERS DID NOT CARRY IT.
	// openChangeoverEpisode mints an origin and stamps it back onto the
	// changeover row, but the legs this applier creates were built through the
	// unattributed constructors — so every changeover swap reached Core with no
	// origin and landed as an orphan, and the episode it belonged to sat open
	// with no children. That also fed reconcileChildlessEpisodes, which closes
	// childless episodes as unattributed: a live changeover was eligible for it.
	//
	// Read once per action rather than per leg, so both legs of a swap take the
	// SAME origin — one demand served by two rows, which is what
	// CreateComplexOrderSiblingWithOrigin documents.
	origin := e.changeoverOrigin(nodeTask.ProcessChangeoverID)

	// BOTH UUIDs BEFORE EITHER CREATE — the same fix as applyProducePlan, and
	// this path needed it more. The supply went in with siblingUUID == "",
	// then the evac was stamped with a uuid READ BACK from the database, so a
	// swap's pairing depended on a refetch succeeding and on the supply being
	// created first. SYNTH-round2 found the changeover path creates the filler
	// first while the produce path creates the supply first, and once both
	// legs can be held no single ordering is safe.
	//
	// Pre-minting removes the refetch AND the ordering dependency: neither leg
	// is ever unpaired. The read-back-failure branch below is gone with it —
	// it existed only because the uuid was not knowable in advance.
	//
	// Creation ORDER is unchanged: the outbox drains strictly ORDER BY id, so
	// whichever leg is created first is the one Core is asked for first. That
	// is a dispatch-sequencing fact, not a pairing one.
	//
	// ONLY COMPLEX LEGS GET ONE, because only ComplexOrderRequest carries
	// SiblingOrderUUID on the wire — a retrieve leg is structurally unpairable
	// at Core. The old read-back did not know that and would happily stamp an
	// evac with a retrieve's uuid — and Core forms a pair from the forward
	// pointer alone (coordinatedPairLegs), so it would take the retrieve for the
	// evac's partner. Leaving it blank there fails open cleanly instead. Local pairing is
	// unaffected either way: LinkOrderSiblings below works on row ids, and it
	// is what supply_bin_guard and ComputeSwapReady read.
	supplyUUID, evacUUID := mintPairableLegUUID(action.SupplyOrder), mintPairableLegUUID(action.EvacOrder)
	supplySib, evacSib := evacUUID, supplyUUID

	var supplyID, evacID *int64
	if action.SupplyOrder != nil {
		id, err := e.createPlannedOrder(nodeID, action.SupplyOrder, supplySib, supplyUUID, origin)
		if err != nil {
			e.failNodeTask(nodeTask, action, "its new cart's order could not be made: "+err.Error())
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
			// The supply already exists, and the task is the only thing that names
			// a leg to the cancel (taskLeftOnStaging). Linked, a cancel aborts it
			// and Retry is refused while it is live (ReplanChangeoverNode). Pin:
			// TestKanbanPin_ALegCreatedBeforeTheApplyFailedDiesWithTheCancel.
			if supplyID != nil {
				if err := e.db.LinkChangeoverNodeOrders(nodeTask.ID, supplyID, nil); err != nil {
					log.Printf("changeover: link supply order for node task %d: %v", nodeTask.ID, err)
				}
			}
			e.failNodeTask(nodeTask, action, "the order to take its old cart away could not be made: "+err.Error())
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
	// Durable supply ↔ evac sibling linkage for two-robot swap pairs.
	// Mirrors applyConsumePlan (operator_stations.go, the operator-initiated path) —
	// without it, isSupplyLeg can't identify the supply
	// leg via SiblingOrderID, and the supply_bin_guard in
	// releaseOrderWithFullLineside misses. Plant 2026-05-11 (SNF2 ALN_001):
	// changeover-driven two-robot swap's supply bin (3600 parts) was
	// wiped on a per-order admin release because the guard couldn't
	// identify it as supply without the sibling pointer.
	//
	// Same fingerprint as the 2026-04-23 ALN_002 incident
	// (the supply_bin_guard), fixed for the operator-initiated
	// path but never backported here.
	// LinkOrderSiblings is log-and-continue here (unlike the three
	// operator-initiated sites in operator_stations.go / operator_bin_ops.go
	// / operator_produce.go which return-error). Rationale:
	//   - Orders are already persisted by createPlannedOrder above; we'd
	//     need a rollback to abort cleanly.
	//   - applyChangeoverPlan iterates per-node and a single node's
	//     failure must not abort the rest of the plan (see comment at
	//     applyChangeoverPlan: "log and continue").
	// Residual risk: a silent linkage failure here leaves a changeover
	// two-robot pair without sibling pointers, which makes
	// ComputeSwapReady return false (operator gets WAITING FOR OTHER
	// ROBOT with no escape). SHINGO_TODO.md "Residual risk" entry tracks
	// the mitigation (on-read repair or startup audit).
	if supplyID != nil && evacID != nil {
		if err := e.db.LinkOrderSiblings(*supplyID, *evacID); err != nil {
			log.Printf("changeover: link order siblings %d↔%d for node task %d: %v",
				*supplyID, *evacID, nodeTask.ID, err)
		}
	}
	// Point the node's runtime slots at THIS cycle's legs. Every
	// operator-initiated pair-creation site does this (operator_stations.go,
	// operator_bin_ops.go, operator_produce.go, operator_changeover_start.go);
	// this one never has, and the omission is what takes the RELEASE button
	// away from a changeover swap.
	//
	// Springfield SNF2 / ALN_001, 2026-08-03: the 21:19 changeover created
	// 3993 (supply) + 3994 (evac) and linked them correctly, but the runtime
	// row still named the 18:49 pair. ComputeSwapReady resolves the evac from
	// StagedOrderID, read the previous cycle's evac — confirmed 2½ hours
	// earlier — and returned false, so the operator watched both legs sit
	// staged for 13 minutes with no button and recovered through the Edge
	// admin UI. The task pointer held the right answer the whole time, but
	// ResolveSwapPair only reaches its task fallback when BOTH runtime
	// pointers are nil, so a stale pointer shadows it rather than losing to it.
	//
	// active = supply, staged = evac — the positional mapping ResolveSwapPair
	// and the four operator sites already share. Writing nil for a leg the
	// plan didn't create is deliberate: a one-legged changeover action must
	// clear the other slot, not inherit last cycle's order there.
	//
	// Log-and-continue, matching LinkOrderSiblings above and for the same
	// reason: the orders are already persisted and one node's failure must
	// not abort the rest of the plan.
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
	case "fallback_staging":
		log.Printf("changeover: FALLBACK staging node %s — supply=%d (stage-only; the mode's swap builder was bypassed because InboundStaging was blank)", action.NodeName, derefID(supplyID))
	case "fallback_retrieve":
		log.Printf("changeover: FALLBACK retrieve node %s — supply=%d (retrieve-only; the mode's swap builder was bypassed because InboundStaging was blank)", action.NodeName, derefID(supplyID))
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

// changeoverOrigin returns the demand episode a changeover's orders belong to.
//
// ONE SPELLING, FIVE SITES. These three lines were written once, in
// applyNodeAction, and the four operator-driven changeover entry points
// (StageNodeChangeoverMaterial, EvacuateNode, DeliverNewMaterialForChangeover,
// and the release path) each created their orders through the unattributed
// constructors instead. So an AUTO-planned changeover leg carried its episode
// and an OPERATOR-driven one for the same changeover did not — the same
// changeover, attributed or orphaned depending on which button produced it.
//
// openChangeoverEpisode mints the origin and stamps it onto the changeover row
// precisely so any site can read it back. This is that read, spelled once,
// because a change to it now has to land in five places — which is the rule
// this collapse exists under.
//
// A READ FAILURE DOES NOT BLOCK THE CHANGEOVER. Attribution never blocks
// transport; the leg is created carrying nothing and Core classifies it, which
// is what happened at every one of these sites before.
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
// for tooling, and on its A/B partner.
//
// NOT ON A PRESS-INDEX PAIR. Its claim names a back position too, but nothing
// is parked there: the index swaps carriers under the one press seat, which
// pulls for the pair's whole life, no release guard reads its bit (loadFlip
// and linePullsFrom answer for sequential alone), and no flip ever relights
// it. Cleared, the press seat skipped every produce tick after the tool change
// as inactive_produce (TestPressIndex_ToolingEvacuateLeavesThePressPulling).
//
// Best-effort by design: a failure here must not abort the changeover's order
// creation, which is the thing the operator is waiting on. A stale bit costs a
// release warning the operator can confirm through — the guard is a speed bump,
// not a wall — whereas a refused apply costs the whole changeover.
func (e *Engine) clearActivePullForEvacuate(nodeID int64) {
	node, err := e.db.GetProcessNode(nodeID)
	if err != nil || node == nil {
		log.Printf("changeover: evacuate could not read node %d to clear active_pull: %v", nodeID, err)
		return
	}
	claim := e.claimAtNode(node)
	pressIndex := claim.IsPressIndex() && claim.PairedCoreNode != ""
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
	// AN A/B PAIR IS NOW DARK ON BOTH SIDES UNTIL A CARRIER LANDS ON IT.
	//
	// That is correct while the press is down — the line really is pulling from
	// nothing — and nothing here schedules the bit's return. The release
	// trunk's flip (commitFlip → writePullSide) flips only from a side that is
	// pulling (release.withFlip on Flip.OwnPull), so with both sides dark no
	// release, and no cutover, relights either. The first carrier that lands on
	// either position of a sequential pair lights that position
	// (landCarrier → lightDarkSequentialPair); until then every produce tick at
	// the pair is skipped as inactive_produce
	// (TestSequential_ADarkPairLightsTheSideTheNextCarrierLandsOn).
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
