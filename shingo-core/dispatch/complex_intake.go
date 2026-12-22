package dispatch

import (
	"encoding/json"
	"fmt"
	"log"
	"slices"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// HandleComplexOrderRequest processes a multi-step transport order from the
// Edge. It queues the order and lets the scanner dispatch it, so the
// dropoff-capacity gate (Scanner.tryFulfill) is the one sync point for
// capacity across fresh intake and replay (capacity.go). One unit under the
// scan lock (door.go): validate and resolve the steps; create the order born
// `pending`; ack the Edge; one acquire (DispatchPreparedComplex), which
// dispatches or parks in `queued` with its cause. An intake that already knows
// it waits parks at once.
func (d *Dispatcher) HandleComplexOrderRequest(env *protocol.Envelope, p *protocol.ComplexOrderRequest) {
	d.door(func() { d.handleComplexOrderRequest(env, p) })
}

func (d *Dispatcher) handleComplexOrderRequest(env *protocol.Envelope, p *protocol.ComplexOrderRequest) {
	stationID := env.Src.Station
	d.dbg("complex order request: station=%s uuid=%s steps=%d", stationID, p.OrderUUID, len(p.Steps))
	// A repeat of a request Core holds for this station answers nothing, as the
	// plain door's does (Dispatcher.requestHeld; TestRunTwice_ComplexRequest).
	if d.requestHeld(env, p.OrderUUID, "complex order request") {
		return
	}

	if len(p.Steps) == 0 {
		d.refuseComplexIntake(env, p, "invalid_steps", "complex order requires at least one step")
		return
	}

	// A set-down must name where the cart goes: nothing in Core fills a
	// dropoff with no node. Refused here, naming the step, with no row
	// written. The Edge's step builders name one; the door this answers is
	// the Edge's /api/orders/complex posted by hand.
	// PIN: TestComplexIntake_RefusesASetDownThatNamesNoNode
	if i := slices.IndexFunc(p.Steps, func(s protocol.ComplexOrderStep) bool {
		return s.Action == protocol.ActionDropoff && s.Node == ""
	}); i >= 0 {
		d.refuseComplexIntake(env, p, "invalid_steps", fmt.Sprintf(
			"step %d of %d sets the bin down but names no node: every set-down must name where the bin goes",
			i+1, len(p.Steps)))
		return
	}

	payloadCode := p.PayloadCode

	// Resolve steps up front, so the scanner does not re-resolve on the happy
	// path. A capacity-shaped failure creates the order and parks it with the
	// resolver's message (DispatchPreparedComplex re-resolves each tick);
	// structural, unknown-action and unknown-node errors reject at once. The
	// asker is reservations.Anyone: the order has no id a dig could be held for.
	resolvedSteps, err := d.pure.ComplexSteps(p.Steps,
		SourceNeed{PayloadCode: payloadCode, Asker: reservations.Anyone, ProcessNode: p.ProcessNode})
	var (
		queueParams QueueParams
		queueCode   protocol.QueueCode
		queueCause  QueueCause
		// buried non-nil selects the reshuffle tail below. The parent row
		// itself is the same row either way, which is why this is a flag and
		// not a second creation site.
		buried *BuriedError
	)
	if err != nil {
		class, payload := classifyResolutionError(err)
		switch class {
		case ResolutionBuried:
			// The source bin is buried. The parent is born pending as any
			// other; the tail then plans an unbury compound and pivots it to
			// reshuffling, and it resumes to pending and its acquire when the
			// compound completes. The NGRP-bearing steps are kept for the
			// resume's re-resolution (reResolveComplexStepsFor).
			resolvedSteps = stepsAsResolved(p.Steps)
			// A fetch whose bin may stand on a kept spot digs for nothing here: the
			// pass fits the plan first, and digs only if it still must.
			if !namesKeptSpot(p.Steps) {
				buried = payload.(*BuriedError)
			}
		case ResolutionCapacity:
			// Capacity-shaped — preserve the original step shape (NGRP
			// names intact) so the replay path has the input it needs
			// to re-attempt. Pick the queue code from the typed kind so a
			// saturated dropoff (slot) and a dry empty pool (material) park
			// under the right operator category without re-sniffing the error.
			resolvedSteps = stepsAsResolved(p.Steps)
			capDetail := capacityDetailFrom(payload)
			queueCause = causeForCapacity(capDetail, CauseIntakeResolve)
			queueCode = queueCodeForCapacity(capDetail.kindOf())
			_, intakeDelivery := extractEndpoints(resolvedSteps)
			queueParams = queueParamsForCapacity(capDetail, payloadCode, intakeDelivery)
		default:
			// Structural / transient / fatal — terminal at intake.
			d.refuseComplexIntake(env, p, "resolution_failed", err.Error())
			return
		}
	}

	keepWaitsOfOldRequest(resolvedSteps, env)
	stepsJSON, err := json.Marshal(resolvedSteps)
	if err != nil {
		d.refuseComplexIntake(env, p, "internal_error", "failed to marshal steps")
		return
	}

	need := complexNeed(stationID, p, resolvedSteps, string(stepsJSON))

	// Do the things this order names exist (checkOrderRefs)? Before the issue
	// and the ack, so a refusal leaves nothing behind. Only the checks: the
	// synthetic-destination rewrite does not apply, since the steps already
	// name concrete nodes.
	if _, lerr := d.lifecycle.checkOrderRefs(row(need, plan.Plan{})); lerr != nil {
		d.refuseComplexIntake(env, p, lerr.Code, lerr.Detail)
		return
	}

	// Issued holding nothing: a multi-leg order knows neither its carts nor its
	// slots at plan grain, so its holds are the reserve pass's, every pass
	// (Allocator.reserveComplexPlan), which is the family's declared shape.
	order, _, err := d.IssueOrder(need, plan.Plan{})
	if err != nil {
		log.Printf("dispatch: issue complex order: %v", err)
		d.refuseComplexIntake(env, p, "internal_error", err.Error())
		return
	}
	if queueCode != "" {
		// Queue detail is written after the issue, never by it (orders.Create
		// does not persist it), through the one door so the struct carries the
		// wait for the announcement and the push (orders.WaitTold). This first wait
		// tells nobody; the announcement does.
		d.setQueueReason(order, queueCode, queueCause, queueParams)
		log.Printf("dispatch: complex order %d parked at intake — %s", order.ID, order.QueueReason)
	}

	// Two-robot swap pairing, the back-link (supply→evac,
	// LinkSiblingsByEdgeUUID): the forward pointer is already in the issue's
	// INSERT, so pair recognition does not depend on this; the peer-death
	// handler needs the back-link, healed on read if this fails. Not on the
	// buried path, which never made this call.
	if p.SiblingOrderUUID != "" && buried == nil {
		if _, err := d.db.LinkOrderSiblingsByEdgeUUID(order.EdgeUUID, p.SiblingOrderUUID); err != nil {
			log.Printf("dispatch: link complex order %d sibling %s: %v", order.ID, p.SiblingOrderUUID, err)
		}
	}
	d.emitter.EmitOrderReceived(order.ID, order.EdgeUUID, stationID, OrderTypeComplex, payloadCode, order.DeliveryNode)

	// Ack to edge before the acquire so the edge's order-table row exists when
	// the dispatched-event fires (the acquire dispatches synchronously, and the
	// edge needs to have already recorded the order ID).
	d.sendAck(env, order.EdgeUUID, order.ID, order.SourceNode)

	// A buried parent does not go to the scanner: it has nothing the scanner
	// could act on until the blocking bin has been moved. The reshuffle tail
	// takes it from here and either dispatches the unbury compound or parks the
	// parent for a later replay. While Core catches up it is left for the pass,
	// which plans the same dig: a dig sends robots.
	if buried != nil && !d.catchingUp() {
		d.dbg("complex: order %s buried at intake — bin %d in lane %d (slot %s)",
			p.OrderUUID, buried.Bin.ID, buried.LaneID, buried.Slot.Name)
		d.planBuriedReshuffleAtIntake(order, payloadCode, stationID, buried)
		return
	}

	// An intake that already knows it waits parks with its cause; otherwise the
	// one acquire, under the lock this door holds: dispatched before this
	// returns, or parked with the blocking signal on the row.
	if queueCode != "" {
		d.parkBorn(order)
		return
	}
	d.acquireBorn(order, nil)
}

// complexNeed is the row complex intake writes, stated as a need: the request's
// facts, its endpoints and steps as resolved at intake, and its coordinated
// part (ComplexSpec). It is issued pending like every order; its one acquire
// goes looking, resting in `queued` with its cause. The dropoff-capacity gate
// counts holders, not statuses (orders.InFlightForDropoffSQL). Both legs of a
// swap carry the same origin: one request at the station is one demand
// served by two rows, so counting the legs as two would read every swap-mode
// episode twice.
func complexNeed(stationID string, p *protocol.ComplexOrderRequest, steps []resolvedStep, stepsJSON string) Need {
	source, delivery := extractEndpoints(steps)
	originID, originClass := classifyInboundOrigin(p.OriginID, p.OriginClass, stationID, p.OrderUUID)
	// The sender is split once, here, as the plain intake splits it
	// (LifecycleService.CreateInboundOrder): a Core actor's name is the
	// requested_by and leaves the station blank.
	stationUID, requestedBy := domain.SplitRequester(stationID)
	return Need{
		Type:         OrderTypeComplex,
		Station:      stationUID,
		RequestedBy:  requestedBy,
		Ref:          p.OrderUUID,
		Quantity:     p.Quantity,
		Priority:     p.Priority,
		Desc:         p.PayloadDesc,
		PayloadCode:  p.PayloadCode,
		OriginID:     originID,
		OriginClass:  originClass,
		StationKnows: true,
		Source:       source,
		Delivery:     delivery,
		Steps:        stepsJSON,
		ProcessNode:  p.ProcessNode,
		Sibling:      p.SiblingOrderUUID,
		Complex:      &ComplexSpec{KeyRoute: p.KeyRoute, KeyTask: p.KeyTask},
	}
}

// refuseComplexIntake answers a complex request Core will not ingest. A solo
// request's reply is all of it. A refused leg of a pair is recorded
// (orders.IntakeRefusal), and a partner already here, naming this leg and
// still acquiring, fails on the spot with this refusal as its reason; a later
// partner finds the record (coordinatedPairLegs). A row under this UUID means
// it was not refused: a duplicate-uuid create from another station lands here,
// and neither the record nor the partner is touched.
func (d *Dispatcher) refuseComplexIntake(env *protocol.Envelope, p *protocol.ComplexOrderRequest, code, detail string) {
	d.sendError(env, p.OrderUUID, code, detail)
	if p.SiblingOrderUUID == "" {
		return
	}
	// A missing row comes back as sql.ErrNoRows, which is the answer this wants;
	// any other error means it cannot be told, and the partner is left alone.
	if own, err := d.db.GetOrderByUUID(p.OrderUUID); readFailed(err) || own != nil {
		return
	}
	if err := d.db.RecordIntakeRefusal(p.OrderUUID, code, detail); err != nil {
		log.Printf("dispatch: record intake refusal of %s (pair with %s): %v", p.OrderUUID, p.SiblingOrderUUID, err)
	}
	partner, err := d.db.GetOrderByUUID(p.SiblingOrderUUID)
	if err != nil || partner == nil || partner.SiblingOrderUUID != p.OrderUUID || !partner.Acquiring() {
		return
	}
	_ = d.failForRefusedPartner(partner, &orders.IntakeRefusal{
		EdgeUUID: p.OrderUUID, ErrorCode: code, Detail: detail,
	})
}
