package dispatch

import (
	"fmt"
	"log"
	"slices"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/dispatch/plan"
	"shingocore/store/orders"
)

// complex_fit.go: a swap is sent whole, and each pass fits it to the floor
// (plan.Fit). An order that waits keeps the plan as sent (waitingPlan); the
// fitted one is written when the robots are sent (storeFitted).

// oldRequest is how old a request may be when Core first reads it for its waits
// to go by what the line holds: past it, a person may have fed the line by hand.
const oldRequest = 10 * time.Minute

// keepWaitsOfOldRequest marks the waits of a request sent more than oldRequest
// ago, on Core's clock against the envelope's, so the fit keeps them.
func keepWaitsOfOldRequest(steps []resolvedStep, env *protocol.Envelope) {
	if env.Timestamp.IsZero() || clock.Now().Sub(env.Timestamp) <= oldRequest {
		return
	}
	for i := range steps {
		steps[i].KeepWait = steps[i].Action == protocol.ActionWait
	}
}

// namesKeptSpot reports a request with a fetch whose bin may stand on a kept spot.
func namesKeptSpot(steps []protocol.ComplexOrderStep) bool {
	return slices.ContainsFunc(steps, func(s protocol.ComplexOrderStep) bool { return s.SpareNode != "" })
}

// fitToFloor is the plan this pass works: sent, the plan as sent, fitted to what
// stands on the floor (plan.Fit). done is an order that goes no further this
// pass: a bin is on its way to the kept spot it takes from, the floor left it
// nothing to lift (skipped, as the reserve skips a leg with nothing to take), or
// the floor could not be read.
func (d *Dispatcher) fitToFloor(order *orders.Order, sent []resolvedStep, pc *pairPass) ([]resolvedStep, dispatchStep) {
	floor, partner, err := d.floorOf(order, sent, pc)
	if err != nil {
		log.Printf("dispatch: complex order %d: the floor was not read: %v (holding)", order.ID, err)
		d.setQueueReason(order, protocol.QueueWaitingForMaterial, CauseReadFailed, QueueParams{Payload: order.PayloadCode})
		return nil, dispatchStep{done: true, err: err}
	}
	fitted, waitsAt := plan.Fit(sent, partner, floor)
	switch {
	case waitsAt != "":
		d.setQueueReason(order, protocol.QueueWaitingForOutside, CauseHoldingForOutside, QueueParams{Payload: order.PayloadCode})
		d.waitLines.Say(d.DebugLog, order.ID, WaitOf(order), "complex: order %d waits for the bin on its way to %s", order.ID, waitsAt)
		return nil, dispatchStep{done: true, err: fmt.Errorf("complex order %d waits for the bin on its way to %s", order.ID, waitsAt)}
	case hasPickup(sent) && !hasPickup(fitted):
		d.skipOrderInternal(order, codeNoSourceBin, fmt.Sprintf("complex order %d: %s holds no bin to take away", order.ID, order.ProcessNode))
		return nil, dispatchStep{done: true, err: fmt.Errorf("complex order %d moot — skipped", order.ID)}
	}
	return fitted, dispatchStep{}
}

func hasPickup(steps []resolvedStep) bool {
	return slices.ContainsFunc(steps, func(s resolvedStep) bool { return s.Action == protocol.ActionPickup })
}

// floorOf reads what the fit of sent asks of the floor, and the partner leg's
// plan as sent where the line is bare. A plan that names no kept spot and swaps
// nothing at the line reads nothing.
func (d *Dispatcher) floorOf(order *orders.Order, sent []resolvedStep, pc *pairPass) (f plan.Floor, partner []resolvedStep, err error) {
	f = plan.Floor{Line: order.ProcessNode, Part: order.PayloadCode, Spares: map[string]plan.Spare{}}
	for _, s := range sent {
		if s.Action != protocol.ActionPickup || s.SpareNode == "" {
			continue
		}
		if f.Spares[s.SpareNode], err = d.spareAt(order, sent, s.SpareNode); err != nil {
			return f, nil, err
		}
	}
	if !plan.AsksOfLine(sent, f.Line) {
		return f, nil, nil
	}
	if f.LineBare, err = d.lineBare(order, pc); err != nil || !f.LineBare {
		return f, nil, err
	}
	if _, steps, ok := d.siblingLeg(order, pc).get(); ok {
		partner = plan.AsSent(withoutInsertedWaits(steps))
	} else if order.SiblingOrderUUID != "" {
		return f, nil, fmt.Errorf("read partner %s of order %d", order.SiblingOrderUUID, order.ID)
	}
	return f, partner, nil
}

// lineBare reports that no bin stands on the order's line and none is on its
// way there, its partner's own aside. What is coming is read before what stands,
// so a bin landing between the two reads is seen as one or the other: read bare,
// the leg that takes the old bin away is skipped for good. It is read once for a
// pair's two legs, so both are fitted to one floor.
func (d *Dispatcher) lineBare(order *orders.Order, pc *pairPass) (bool, error) {
	line := order.ProcessNode
	if pc != nil && pc.line == line {
		return pc.lineBare, nil
	}
	node, err := d.db.GetNodeByDotName(line)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", line, err)
	}
	coming, err := d.binComing(order, line)
	if err != nil {
		return false, err
	}
	bins, err := d.db.ListBinsByNode(node.ID)
	if err != nil {
		return false, fmt.Errorf("list bins at %s: %w", line, err)
	}
	bare := len(bins) == 0 && !coming
	if pc != nil {
		pc.line, pc.lineBare = line, bare
	}
	return bare, nil
}

// binComing reports whether an order that holds a bin will still set it down at
// node, on the way or at its end, the asker and its partner aside. An order with
// no bin yet is not coming: waiting for one could be waiting for this order.
func (d *Dispatcher) binComing(order *orders.Order, node string) (bool, error) {
	coming, err := d.db.ListSettingDownAt(node)
	if err != nil {
		return false, fmt.Errorf("orders setting down at %s: %w", node, err)
	}
	return slices.ContainsFunc(coming, func(in orders.DropoffInbound) bool {
		return in.OrderID != order.ID && (order.SiblingOrderUUID == "" || in.EdgeUUID != order.SiblingOrderUUID)
	}), nil
}

// spareAt is what the kept spot offers the order's fetch. It asks the reserve's
// own question of the very pickup the fitted plan would make there: a bin the
// order holds already, or one findAvailableForNeed would bind.
// PIN: TestFitToFloor_ACarrierThePartMayNotRideIsNoSpare
// PIN: TestFitToFloor_APickedPartialIsTheBinTaken
func (d *Dispatcher) spareAt(order *orders.Order, sent []resolvedStep, spot string) (plan.Spare, error) {
	taken, _ := plan.Fit(sent, nil, plan.Floor{Part: order.PayloadCode, Spares: map[string]plan.Spare{spot: plan.SpareStands}})
	held, err := d.allocator.heldReservations(order.ID)
	if err != nil {
		return plan.SpareNone, err
	}
	for _, pk := range complexPickups(taken, order.ProcessNode) {
		if pk.step.SpareNode != spot || pk.step.Node != spot {
			continue
		}
		if matchHeldToNeed(held, pk.step, pk.kind) != nil {
			return plan.SpareStands, nil
		}
		bin, _, err := d.allocator.findAvailableForNeed(pk, resolvedStepPayload(pk.step, order.PayloadCode), d.db)
		if err != nil {
			return plan.SpareNone, err
		}
		if bin != nil {
			return plan.SpareStands, nil
		}
		if pk.step.BinID != 0 {
			return plan.SpareNone, nil // a picked bin, which stands elsewhere: what is coming is another
		}
	}
	coming, err := d.binComing(order, spot)
	if err != nil {
		return plan.SpareNone, err
	}
	if coming {
		return plan.SpareComes, nil
	}
	return plan.SpareNone, nil
}

// waitingPlan is what an order that waits is stored as when this pass works
// steps: the plan as sent with the pass's choices on it, and what its bin rows
// do. Rows written for a fitted plan name its positions, so they go: the next
// hand writes them again.
func waitingPlan(order *orders.Order, steps []resolvedStep) ([]resolvedStep, orders.BinRows) {
	sent := plan.AsSent(steps)
	if stored, ok := decodeSteps(order.StepsJSON); ok && isFitted(stored) {
		return sent, orders.BinRows{Replace: true}
	}
	return sent, orders.BinRows{Shift: unspliceCarts(order, sent)}
}

// isFitted reports a plan the floor changed: it carries the plan as sent.
func isFitted(steps []resolvedStep) bool {
	return slices.ContainsFunc(steps, func(s resolvedStep) bool { return s.Sent != nil })
}

// storeFitted writes the plan the robots are about to be sent on, when it is not
// the plan as sent, and tells the station. The bin rows already name its
// positions (recordClaimedBins).
func (d *Dispatcher) storeFitted(order *orders.Order, steps []resolvedStep) error {
	if !isFitted(steps) {
		return nil
	}
	source, delivery := extractEndpoints(steps)
	return storePlan(d.db, order, steps, planWrite{source: &source, delivery: &delivery})
}

// backToSent puts an order whose robots were not sent back on the plan as sent.
// A write that fails is left to the next pass, which does the same.
func (d *Dispatcher) backToSent(order *orders.Order) {
	if steps, ok := decodeSteps(order.StepsJSON); ok && isFitted(steps) {
		_ = d.persistWidenedPlan(order, withoutInsertedWaits(steps)) // logged there
	}
}
