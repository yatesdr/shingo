package dispatch

import (
	"encoding/json"
	"fmt"
	"log"
	"slices"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// HandleComplexOrderRequest processes a multi-step transport order from the
// Edge. It queues the order and lets the scanner dispatch it, so the
// dropoff-capacity gate (Scanner.tryFulfill) is the one sync point for
// capacity across fresh intake and replay (capacity.go). One unit under the
// scan lock (door.go): validate and resolve the steps; create the order born
// `pending`; ack the Edge; one acquire (DispatchPreparedComplex), which fits the
// plan to the floor first, then dispatches, plans a dig, or parks in `queued`
// with its cause. Intake parks nothing itself.
// PIN: TestComplexIntake_ASwapTheFloorHasGoesAtOnce (engine)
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

	// A set-down must name where the bin goes, and a lift that names no bin
	// where to find one: nothing in Core fills either in. Refused here, naming
	// the step, with no row written, before a step that must wait keeps the
	// rest as sent (stepsAsResolved).
	// PIN: TestComplexIntake_RefusesASetDownThatNamesNoNode, TestComplexIntake_RefusesALiftThatNamesNoPlace
	if i := slices.IndexFunc(p.Steps, func(s protocol.ComplexOrderStep) bool {
		return s.Node == "" && (s.Action == protocol.ActionDropoff || (s.Action == protocol.ActionPickup && s.BinID == 0))
	}); i >= 0 {
		why := "sets the bin down but names no node: every set-down must name where the bin goes"
		if p.Steps[i].Action == protocol.ActionPickup {
			why = "lifts a bin but names no place to find it: check the line's inbound source"
		}
		d.refuseComplexIntake(env, p, "invalid_steps", fmt.Sprintf("step %d of %d %s", i+1, len(p.Steps), why))
		return
	}

	payloadCode := p.PayloadCode

	// Resolve steps up front, so the scanner does not re-resolve on the happy
	// path. A group that cannot answer now, buried, dry or full, keeps its name in
	// the plan for the acquire to ask, and so does every step when a read failed;
	// structural, unknown-action and unknown-node errors reject at once. The asker is reservations.Anyone: the order has no id
	// a dig could be held for.
	resolvedSteps, err := d.pure.ComplexSteps(p.Steps,
		SourceNeed{PayloadCode: payloadCode, Asker: reservations.Anyone, ProcessNode: p.ProcessNode})
	if err != nil {
		switch class, _ := classifyResolutionError(err); class {
		case ResolutionBuried, ResolutionCapacity, ResolutionTransient:
			resolvedSteps = stepsAsResolved(p.Steps)
		default:
			// Structural / fatal — terminal at intake.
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
	if p.QualityHoldBy != "" {
		need.Hold = pickupHold(p)
	}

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
	if err != nil && need.Hold != nil { // pickupHold's bin
		bin, berr := d.db.GetBin(need.Hold.Bin)
		if berr != nil || bin == nil {
			bin = &bins.Bin{ID: need.Hold.Bin}
		}
		if lerr := cartLifecycleErr(cartRefusal(err, bin, need.Hold.At), need.Hold.At); lerr != nil {
			d.refuseComplexIntake(env, p, lerr.Code, lerr.Detail, lerr.Touched...)
			return
		}
	}
	if err != nil {
		log.Printf("dispatch: issue complex order: %v", err)
		d.refuseComplexIntake(env, p, "internal_error", err.Error())
		return
	}

	// Two-robot swap pairing, the back-link (supply→evac,
	// LinkSiblingsByEdgeUUID): the forward pointer is already in the issue's
	// INSERT, so pair recognition does not depend on this; the peer-death
	// handler needs the back-link, healed on read if this fails.
	if p.SiblingOrderUUID != "" {
		if _, err := d.db.LinkOrderSiblingsByEdgeUUID(order.EdgeUUID, p.SiblingOrderUUID); err != nil {
			log.Printf("dispatch: link complex order %d sibling %s: %v", order.ID, p.SiblingOrderUUID, err)
		}
	}
	d.emitter.EmitOrderReceived(order.ID, order.EdgeUUID, stationID, OrderTypeComplex, payloadCode, order.DeliveryNode)
	if need.Hold != nil {
		d.emitter.EmitBinHeld(need.Hold.Bin)
	}

	// Ack to edge before the acquire so the edge's order-table row exists when
	// the dispatched-event fires (the acquire dispatches synchronously, and the
	// edge needs to have already recorded the order ID).
	d.sendAck(env, order.EdgeUUID, order.ID, order.SourceNode)

	d.acquireBorn(order.ID, nil)
}

// pickupHold is the quality hold p asks for (protocol.ComplexOrderRequest's
// QualityHoldBy), on the bin a pickup names, at the node it names, where the
// station saw the bin: one a person has moved, loaded or cleared since refuses
// the order at its issue, as a plain line's hold does (store.MarkHoldTx). A bin moved while the
// born order waits stays on hold, and the order does not follow it: it waits, or
// is skipped once the line is bare. A request no pickup of which names a bin gets
// a hold on none, which the issue refuses.
// PIN: TestQualityHold_ACurtainedLinesHoldRidesItsOrder
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func pickupHold(p *protocol.ComplexOrderRequest) *store.HoldMark {
	hold := &store.HoldMark{By: p.QualityHoldBy, Epoch: p.Epoch}
	if i := slices.IndexFunc(p.Steps, func(s protocol.ComplexOrderStep) bool {
		return s.Action == protocol.ActionPickup && s.BinID != 0
	}); i >= 0 {
		hold.Bin, hold.At = p.Steps[i].BinID, p.Steps[i].Node
	}
	return hold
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
// and neither the record nor the partner is touched. touched names the nodes the
// refusal is about (rowsAt).
func (d *Dispatcher) refuseComplexIntake(env *protocol.Envelope, p *protocol.ComplexOrderRequest, code, detail string, touched ...string) {
	d.replies.SendRefusal(env, protocol.OrderError{OrderUUID: p.OrderUUID, ErrorCode: code, Detail: detail, Rows: d.rowsAt(touched)})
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
