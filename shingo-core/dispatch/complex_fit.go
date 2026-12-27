package dispatch

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	binsstore "shingocore/store/bins"
	"shingocore/store/orders"
)

// complex_fit.go: a swap is sent whole, and each pass fits it to the floor
// (plan.Fit). An order that waits keeps the plan as sent (waitingPlan); the
// fitted one is written when the robots are sent (storeFitted), and never for a
// leg left nothing to take away, which is skipped (skipMoot).

// oldRequest is how old a request may be when Core first reads it for its waits
// to go by what the line holds: past it, a person may have fed the line by hand.
// How long a request has since waited at Core is not looked at.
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

// fitToFloor is the plan this pass works: sent, the plan as sent, fitted to what
// stands on the floor (plan.Fit). done is an order that goes no further this
// pass: a bin is on its way to the kept spot it takes from, one stands in its way
// that cannot be moved yet, the floor left it nothing to lift (moot, the caller's
// to skip), or the floor could not be read.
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
		say := floor.InTheWay[waitsAt].Say
		d.setQueueReason(order, protocol.QueueWaitingForOutside, CauseHoldingForOutside, QueueParams{Payload: order.PayloadCode, Say: say})
		why := cmp.Or(say, "a bin is on its way there")
		d.waitLines.Say(d.DebugLog, order.ID, WaitOf(order), "complex: order %d waits at %s: %s", order.ID, waitsAt, why)
		return nil, dispatchStep{done: true, err: fmt.Errorf("complex order %d waits at %s: %s", order.ID, waitsAt, why)}
	case hasPickup(sent) && !hasPickup(fitted):
		return nil, dispatchStep{done: true, moot: true}
	}
	if isFitted(fitted) {
		// A bin an earlier pass held for a lift the floor has since left out or
		// moved goes first: the finders pass over a held bin, the order's own too.
		if err := d.allocator.letGoOfStrays(order, fitted); err != nil {
			return nil, dispatchStep{done: true, err: err}
		}
	}
	return fitted, dispatchStep{}
}

// skipMoot skips a leg that found no old bin to take away, and returns what its
// pass answers.
func (d *Dispatcher) skipMoot(order *orders.Order) error {
	err := fmt.Errorf("complex order %d: %s holds no bin to take away", order.ID, order.ProcessNode)
	d.skipOrderInternal(order, codeNoSourceBin, err.Error())
	return err
}

func hasPickup(steps []resolvedStep) bool {
	return slices.ContainsFunc(steps, func(s resolvedStep) bool { return s.Action == protocol.ActionPickup })
}

// floorOf reads what the fit of sent asks of the floor, and the partner leg where
// the line is bare: the plan its robot runs, and how far it has got. A plan that
// names no kept spot and swaps nothing at the line reads nothing.
// PIN: TestFitToFloor_ALegGoesByWhatItsPartnerStillHasToDo
func (d *Dispatcher) floorOf(order *orders.Order, sent []resolvedStep, pc *pairPass) (f plan.Floor, partner *plan.Partner, err error) {
	f = plan.Floor{Line: order.ProcessNode, Part: order.PayloadCode, Spares: map[string]plan.Spare{}, InTheWay: map[string]plan.InTheWay{}}
	if plan.AsksOfLine(sent, f.Line) {
		if f.LineBare, err = d.lineBare(order, pc); err != nil {
			return f, nil, err
		}
	}
	for i, s := range sent {
		if s.Action != protocol.ActionPickup {
			continue
		}
		if s.SpareNode != "" {
			if f.Spares[s.SpareNode], err = d.spareAt(order, sent, s.SpareNode, f.LineBare); err != nil {
				return f, nil, err
			}
		}
		if s.Takes == protocol.TakesClear {
			if err = d.inTheWay(order, sent, i, &f); err != nil {
				return f, nil, err
			}
		}
	}
	if !f.LineBare {
		return f, nil, nil
	}
	if f.Aside, err = d.oldBinAside(order); err != nil {
		return f, nil, err
	}
	leg, steps, ok := d.siblingLeg(order, pc).get()
	switch {
	case !ok && order.SiblingOrderUUID != "":
		return f, nil, fmt.Errorf("read partner %s of order %d", order.SiblingOrderUUID, order.ID)
	case !ok:
		return f, nil, nil
	case leg.Status == StatusDelivered || protocol.IsTerminal(leg.Status):
		return f, &plan.Partner{Steps: steps, Done: len(steps)}, nil
	}
	return f, &plan.Partner{Steps: steps, Done: leg.StepsDone}, nil
}

// lineBare reports that no old bin stands on the order's line and none is on its
// way there: the one its partner brings is aside, set down there or not. What is
// coming is read before what stands, so a bin landing between the two reads is seen
// as one or the other: read bare, a solo leg that takes the old bin away is
// skipped for good. It is read once for a pair's two legs, so both are fitted to
// one floor.
// PIN: TestFloorReads_ABinLandingBetweenTheTwoReadsIsSeen
// PIN: TestFitToFloor_ThePartnersNewBinIsNotTheOldOne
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
	bare := !coming
	if bare && len(bins) > 0 {
		brings, err := d.partnerBrings(order, line)
		if err != nil {
			return false, err
		}
		bare = !slices.ContainsFunc(bins, func(b *binsstore.Bin) bool { return !slices.Contains(brings, b.ID) })
	}
	if pc != nil {
		pc.line, pc.lineBare = line, bare
	}
	return bare, nil
}

// oldBinAside is the bin the order was to lift off its line, where it stands on a
// spot the order's plan sets it down on: a person moved it there while the order
// waited, and the order goes on with it. None for a bin another order has claimed
// since. The order's rows name the bin, so an order with none reads nothing.
// PIN: TestHandMove_ABinSetDownOnItsOrdersSpotGoesHomeWhenTheOrderEnds (engine)
func (d *Dispatcher) oldBinAside(order *orders.Order) (plan.AsideBin, error) {
	old := cartLiftedAt(order, order.ProcessNode)
	if old == nil {
		return plan.AsideBin{}, nil
	}
	bin, err := d.db.GetBin(*old)
	if errors.Is(err, sql.ErrNoRows) {
		return plan.AsideBin{}, nil
	}
	if err != nil {
		return plan.AsideBin{}, fmt.Errorf("read bin %d, which order %d lifts at %s: %w", *old, order.ID, order.ProcessNode, err)
	}
	if bin.ClaimedBy != nil && *bin.ClaimedBy != order.ID {
		return plan.AsideBin{}, nil
	}
	for _, c := range order.Carts {
		if c.BinID == *old && c.DropStep != nil && domain.StepNode(order, *c.DropStep) == bin.NodeName {
			return plan.AsideBin{Node: bin.NodeName, Bin: *old}, nil
		}
	}
	return plan.AsideBin{}, nil
}

// partnerBrings is the bins the order's partner lifts elsewhere and sets down at
// line, the lift done or not.
func (d *Dispatcher) partnerBrings(order *orders.Order, line string) ([]int64, error) {
	if order.SiblingOrderUUID == "" {
		return nil, nil
	}
	partner, err := d.db.GetOrderByUUID(order.SiblingOrderUUID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read partner %s of order %d: %w", order.SiblingOrderUUID, order.ID, err)
	}
	var out []int64
	for _, c := range partner.CartsSettingDownAt(line) {
		if c.PickStep != nil && domain.StepNode(partner, *c.PickStep) != line {
			out = append(out, c.BinID)
		}
	}
	return out, nil
}

// binComing reports whether a bin is about to be set down at node (comingTo).
func (d *Dispatcher) binComing(order *orders.Order, node string) (bool, error) {
	coming, err := d.comingTo(order, node)
	return len(coming) > 0, err
}

// comingTo is the orders that hold a bin and will still set it down at node, on
// the way or at their end, the asker and its partner aside, by either link: one
// may never have been written. An order with no bin yet is not coming: waiting for
// one could be waiting for this order. Nor is one whose robot only stands there
// with a bin: that bin never lands.
// PIN: TestFitToFloor_ALegDoesNotWaitForItsPartnersBin
// PIN: TestHold_AnotherOrdersFetchThatNamesTheSpotGoesToTheMarket
func (d *Dispatcher) comingTo(order *orders.Order, node string) (out []orders.DropoffInbound, err error) {
	coming, err := d.db.ListSettingDownAt(node)
	if err != nil {
		return nil, fmt.Errorf("orders setting down at %s: %w", node, err)
	}
	for _, in := range coming {
		if in.OrderID == order.ID || (order.SiblingOrderUUID != "" && in.EdgeUUID == order.SiblingOrderUUID) {
			continue
		}
		partner, err := d.db.OrderSiblingUUID(in.OrderID)
		if err != nil {
			return nil, fmt.Errorf("the partner of order %d, setting down at %s: %w", in.OrderID, node, err)
		}
		if partner == "" || partner != order.EdgeUUID {
			out = append(out, in)
		}
	}
	return out, nil
}

// spareAt is what the kept spot offers the order's fetch. It asks the reserve's
// own question of the very pickup the fitted plan would make there: a bin the
// order holds already, or one findAvailableForNeed would bind. What is coming is
// read first, as lineBare reads it, and answers only where no such bin stands.
// PIN: TestFloorReads_ABinLandingBetweenTheTwoReadsIsSeen
// PIN: TestFitToFloor_ACarrierThePartMayNotRideIsNoSpare
// PIN: TestFitToFloor_APickedPartialIsTheBinTaken
// PIN: TestFitToFloor_AToolChangeGoesOnEveryFloor
func (d *Dispatcher) spareAt(order *orders.Order, sent []resolvedStep, spot string, lineBare bool) (plan.Spare, error) {
	taken, _ := plan.Fit(sent, nil, plan.Floor{Line: order.ProcessNode, LineBare: lineBare, Part: order.PayloadCode,
		Spares: map[string]plan.Spare{spot: plan.SpareStands}})
	coming, err := d.binComing(order, spot)
	if err != nil {
		return plan.SpareNone, err
	}
	held, err := d.allocator.heldReservations(order.ID)
	if err != nil {
		return plan.SpareNone, err
	}
	for _, s := range sent {
		if hb := matchHeldToNeed(held, s, pickupPartSupply); s.Takes == protocol.TakesClear && s.BinID != 0 && hb != nil {
			hb.used = true // held to be carried off the spot: never the bin to fetch there
		}
	}
	for _, pk := range complexPickups(taken) {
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
	if coming {
		return plan.SpareComes, nil
	}
	return plan.SpareNone, nil
}

// inTheWay reads into f what lift i of sent is to clear off its node: the bin
// standing there with its home, or why it stays, and that one is on its way
// there. It is what a kept spot needs where no bin is to be brought to it
// (plan.KeepSpot, TakeHome), the order and its partner left out: a bin the
// order's own fetch would take there is the right one, and in nobody's way.
// PIN: TestClearingLift_WhatStandsOnTheSpotIsSeenTo
func (d *Dispatcher) inTheWay(order *orders.Order, sent []resolvedStep, i int, f *plan.Floor) error {
	node := sent[i].Node
	spot, err := d.db.GetNodeByDotName(node)
	if err != nil {
		return fmt.Errorf("read %s: %w", node, err)
	}
	req := protocol.SpareKeepRequest{Spot: spot.Name, Line: order.ProcessNode}
	for _, s := range sent {
		if s.Action == protocol.ActionPickup && s.SpareNode == node {
			req.PayloadCode, req.Empty = resolvedStepPayload(s, order.PayloadCode), s.Empty
		}
	}
	coming, err := d.binComing(order, node) // before what stands, as lineBare reads it
	if err != nil {
		return err
	}
	facts, bin, err := d.spotFacts(spot, req, order)
	if err != nil {
		return err
	}
	if bin == nil {
		if coming {
			f.Spares[node] = plan.SpareComes
		}
		return nil
	}
	act, say := plan.KeepSpot(facts)
	if act != plan.SpotTakeHome {
		if say != "" {
			f.InTheWay[node] = plan.InTheWay{Say: say}
		}
		return nil
	}
	// The home an earlier pass chose for this bin stays while it has room: the
	// order may hold it, and the chooser would read its own hold as no room. Not
	// when that pass gave the slot to another of the plan's set-downs too: then
	// that is the hold, and the chooser should pass it over.
	// PIN: TestClearingLift_TwoSetDownsInOneMarketTakeTwoSlots
	chosen, _, err := d.loadPlan(order, false)
	if err != nil {
		return err
	}
	if i+1 < len(sent) && sent[i].BinID == bin.ID && !tripSetsDownAt(chosen, sent[i+1].Node, i+1) {
		if home, _, err := d.dropAt(sent[i+1].Node, bin, order); err != nil {
			return err
		} else if home != nil {
			f.InTheWay[node] = plan.InTheWay{Bin: bin.ID, Home: home.Name}
			return nil
		}
	}
	home, _, say, err := d.spotHome(bin, func(format string, args ...any) { d.allocator.say(order.ID, outsideWait, format, args...) })
	if err != nil {
		return err
	}
	f.InTheWay[node] = plan.InTheWay{Bin: bin.ID, Home: home, Say: say}
	return nil
}

// waitingPlan is what an order that waits is stored as when this pass works
// steps: the plan as sent with the pass's choices on it, and what its bin rows
// do. Rows written for a fitted plan name its positions, so they are written
// again on the plan as sent.
func waitingPlan(order *orders.Order, steps []resolvedStep) ([]resolvedStep, orders.BinRows) {
	sent := plan.AsSent(steps)
	if stored, ok := decodeSteps(order.StepsJSON); ok && isFitted(stored) {
		return sent, orders.BinRows{Replace: true, Rows: rowsAsSent(order, stored, sent)}
	}
	return sent, orders.BinRows{Shift: unspliceCarts(order, sent)}
}

// rowsAsSent is the bin rows of an order whose stored plan was fitted, on the plan
// as sent: each bin from where that plan first lifts it (plan.FirstLift), a lift
// the floor had done included, so the order still knows where its bin stood. A bin
// the fit took from elsewhere is lifted at no step of it, and has no row.
func rowsAsSent(order *orders.Order, stored, sent []resolvedStep) []orders.OrderBinRow {
	claimed := map[int]int64{}
	for _, c := range order.Carts {
		if c.PickStep == nil || *c.PickStep < 0 || *c.PickStep >= len(stored) {
			continue
		}
		if at := plan.SentAt(stored, *c.PickStep); at >= 0 {
			claimed[plan.FirstLift(sent, at)] = c.BinID
		}
	}
	return orders.CartRows(onPlan(order, sent), claimed)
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
