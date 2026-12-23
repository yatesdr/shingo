package dispatch

import (
	"fmt"
	"log"
	"slices"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// spare_keep.go: the spare.keep ask (protocol.AskSpareKeep). The station names a
// spot and what belongs there; Core reads its rows once under the scan lock,
// decides (plan.KeepSpot) and makes at most one order, through the intake a
// station's own order goes through.

// KeepSpare answers a station's spare.keep: what the spot needs now, done. An
// error is a read that failed, and nothing was made.
// PIN: TestSpareKeep_WhatTheSpotNeeds (engine)
func (d *Dispatcher) KeepSpare(station string, req protocol.SpareKeepRequest) (out protocol.SpareKeepResponse, err error) {
	d.door(func() { out, err = d.keepSpare(station, req, log.Printf) })
	return out, err
}

// keepSpare is KeepSpare for a caller that holds the scan lock. logf takes the
// line an ask repeats while a bin has nowhere to go: a scan pass asks every pass
// (askFedPosition).
func (d *Dispatcher) keepSpare(station string, req protocol.SpareKeepRequest, logf func(string, ...any)) (protocol.SpareKeepResponse, error) {
	out := protocol.SpareKeepResponse{Made: []string{}}
	spot, err := d.db.GetNodeByDotName(req.Spot)
	switch {
	case plan.ReadFailed(err):
		return out, fmt.Errorf("read %s: %w", req.Spot, err)
	case spot == nil:
		out.Say = fmt.Sprintf("Core has no node %s.", req.Spot)
	case spot.IsSynthetic:
		out.Say = fmt.Sprintf("%s is a group, not one position.", spot.Name)
	case !spot.Enabled:
		out.Say = fmt.Sprintf("%s is switched off.", spot.Name)
	}
	if out.Say != "" {
		return out, nil
	}
	req.Spot = spot.Name
	facts, bin, err := d.spotFacts(spot, req, nil)
	if err != nil {
		return out, err
	}
	var ask *protocol.OrderRequest
	act, say := plan.KeepSpot(facts)
	switch act {
	case plan.SpotTakeHome:
		ask, say = d.spotTakeHome(bin, req, logf)
	case plan.SpotBring:
		ask, say, err = d.spotRefill(req)
	}
	if err != nil || ask == nil {
		out.Say = say
		return out, err
	}
	order, refusal := d.takeOrder(&protocol.Envelope{Src: protocol.Address{Role: protocol.RoleEdge, Station: station}}, ask)
	if refusal != nil {
		out.Say = fmt.Sprintf("%s: %s.", spot.Name, refusal.Detail)
		return out, nil
	}
	log.Printf("dispatch: spare.keep %s for %s: order %d, %s to %s", spot.Name, req.Line, order.ID,
		order.SourceNode, order.DeliveryNode)
	out.Made = append(out.Made, order.EdgeUUID)
	return out, nil
}

// spotTakeHome is the move that takes bin home (spotHome), or why it stays.
func (d *Dispatcher) spotTakeHome(bin *bins.Bin, req protocol.SpareKeepRequest, logf func(string, ...any)) (*protocol.OrderRequest, string) {
	dest, why, say := d.spotHome(bin, logf)
	if say != "" {
		return nil, say
	}
	log.Printf("dispatch: spare.keep: bin %s off %s to %s (%s)", bin.Label, bin.NodeName, dest, why)
	return &protocol.OrderRequest{OrderUUID: SpareEdgeUUIDPrefix + uuid.New().String(), OrderType: protocol.OrderTypeMove,
		BinID: bin.ID, SourceNode: bin.NodeName, DeliveryNode: dest, ProcessNode: req.Line,
		PayloadCode: bin.PayloadCode, PayloadDesc: fmt.Sprintf("bin %s off %s", bin.Label, bin.NodeName), Quantity: 1,
		OriginID: req.OriginID, OriginClass: req.OriginClass}, ""
}

// spotHome is where a bin standing on a kept spot goes (TakeHome) and why there,
// or say, the operator's sentence for why it stays.
func (d *Dispatcher) spotHome(bin *bins.Bin, logf func(string, ...any)) (dest, why, say string) {
	if bin.Locked {
		return "", "", spotStays(bin)
	}
	home, why, err := d.TakeHome(bin)
	if err == nil && home.Name != bin.NodeName {
		return home.Name, why, ""
	}
	logf("dispatch: spare.keep: bin %s stays on %s: no home with room: %v", bin.Label, bin.NodeName, err)
	return "", "", spotStays(bin)
}

// spotStays is the operator's sentence for a bin Core has no move for.
// PIN: TestSpotStays_EverySentenceNeedsAPerson
func spotStays(bin *bins.Bin) string {
	stuck := protocol.StuckBin{Label: bin.Label, Spot: bin.NodeName, Why: protocol.StuckNoHome}
	switch {
	case bin.Locked:
		stuck.Why = protocol.StuckLocked
	case bin.QualityHold:
		stuck.Why = protocol.StuckOnHold
	}
	return stuck.Say()
}

// spotRefill is the retrieve of one right bin to the spot, or why there is none.
// A source that will never answer is said here: its order would fail at its
// birth, one an ask.
func (d *Dispatcher) spotRefill(req protocol.SpareKeepRequest) (*protocol.OrderRequest, string, error) {
	if req.Source != "" {
		if src, err := d.db.GetNodeByDotName(req.Source); plan.ReadFailed(err) {
			return nil, "", fmt.Errorf("read %s: %w", req.Source, err)
		} else if src == nil {
			return nil, fmt.Sprintf("Core has no node %s to fetch a bin for %s from.", req.Source, req.Spot), nil
		}
	}
	intent := SourceIntentFull
	if req.Empty {
		intent = SourceIntentEmpty
	}
	dec := d.planner.decideTransport(&orders.Order{SourceIntent: intent, SourceNode: req.Source, DeliveryNode: req.Spot,
		PayloadCode: req.PayloadCode, ProcessNode: req.Line, Quantity: 1}, req.PayloadCode, nil)
	if dec.picked && MapFinderOutcome(dec.pick) == OutcomeStructural {
		log.Printf("dispatch: spare.keep: no refill of %s from %s: %v", req.Spot, req.Source, dec.pick.Err)
		return nil, fmt.Sprintf("No bin for %s can come from %s. Check that source's setup.", req.Spot, req.Source), nil
	}
	return &protocol.OrderRequest{OrderUUID: SpareEdgeUUIDPrefix + uuid.New().String(),
		OrderType: protocol.OrderTypeRetrieve, RetrieveEmpty: req.Empty, PayloadCode: req.PayloadCode, Quantity: 1,
		SourceNode: req.Source, DeliveryNode: req.Spot, ProcessNode: req.Line,
		OriginID: req.OriginID, OriginClass: req.OriginClass}, "", nil
}

// spotFacts reads what plan.KeepSpot asks of the spot, and the bin it is about.
// The orders are read before the bins, so a bin landing between the two reads is
// seen still coming, standing, or both. asker is the order that asks for its own
// robot (inTheWay), nil for a station: it and its partner are left out, and a bin
// it holds is held by nobody.
// PIN: TestFloorReads_ABinLandingBetweenTheTwoReadsIsSeen
func (d *Dispatcher) spotFacts(spot *nodes.Node, req protocol.SpareKeepRequest, asker *orders.Order) (plan.SpotFacts, *bins.Bin, error) {
	f := plan.SpotFacts{Spot: spot.Name, Fill: req.Fill && req.PayloadCode != ""}
	live, err := d.db.ListLiveOrdersNaming(spot.Name)
	if err != nil {
		return f, nil, err
	}
	standing, err := d.db.ListBinsByNode(spot.ID)
	if err != nil {
		return f, nil, fmt.Errorf("list bins at %s: %w", spot.Name, err)
	}
	var bin *bins.Bin
	right := false
	for _, b := range standing {
		ok, err := d.isSpare(b, req)
		if err != nil {
			return f, nil, err
		}
		if bin == nil || (right && !ok) { // a wrong bin beside a right one is the one to see to
			bin, right = b, ok
		}
	}
	if bin != nil {
		by := binHolder(bin)
		f.Bin = &plan.SpotBin{Label: bin.Label, Right: right, Held: by != 0 && (asker == nil || by != asker.ID)}
		if !right && !f.Bin.Held {
			if f.Bin.Failed, err = d.failedTakeHome(bin); err != nil {
				return f, nil, err
			}
		}
	}
	for _, o := range live {
		if asker != nil && (o.ID == asker.ID || (asker.SiblingOrderUUID != "" && o.EdgeUUID == asker.SiblingOrderUUID)) {
			continue
		}
		so, there, err := d.orderAtSpot(o, live, bin, req)
		if err != nil {
			return f, nil, err
		}
		if there {
			f.Orders = append(f.Orders, so)
		}
	}
	return f, bin, nil
}

// isSpare reports whether b is a right bin for the spot: the one the line's own
// fetch would take there (binForNeed), whoever holds it now.
func (d *Dispatcher) isSpare(b *bins.Bin, req protocol.SpareKeepRequest) (bool, error) {
	if req.PayloadCode == "" {
		return false, nil
	}
	kind := pickupPartSupply
	if req.Empty {
		kind = pickupEmptySupply
	}
	return d.wouldTake(b, pickupNeed{kind: kind, setDown: req.Line, step: resolvedStep{Action: protocol.ActionPickup,
		Node: b.NodeName, Empty: req.Empty, PayloadCode: req.PayloadCode}}, req.PayloadCode)
}

// wouldTake reports whether the need would take b, were no order holding it.
func (d *Dispatcher) wouldTake(b *bins.Bin, pk pickupNeed, part string) (bool, error) {
	free := *b
	free.ClaimedBy, free.HasPendingReservation, free.PendingReservedBy = nil, false, nil
	got, err := d.allocator.binForNeed(pk, part, []*bins.Bin{&free})
	return got != nil, err
}

// binHolder is the order that holds b, 0 for none.
func binHolder(b *bins.Bin) int64 {
	switch {
	case b.ClaimedBy != nil:
		return *b.ClaimedBy
	case b.PendingReservedBy != nil:
		return *b.PendingReservedBy
	}
	return 0
}

// failedTakeHome reports whether the last order that was to take b off the node
// it stands on failed or was skipped: asked again, it would again. A cancelled
// one is no refusal, and a bin set down there since starts afresh.
func (d *Dispatcher) failedTakeHome(b *bins.Bin) (bool, error) {
	ords, err := d.db.ListOrdersByBin(b.ID, 10)
	if err != nil {
		return false, fmt.Errorf("the orders of bin %s: %w", b.Label, err)
	}
	for _, o := range ords {
		switch {
		case o.SourceIntent == SourceIntentLocal && o.SourceNode == b.NodeName:
			return o.Status == protocol.StatusFailed || o.Status == protocol.StatusSkipped, nil
		case len(o.CartsSettingDownAt(b.NodeName)) > 0 && o.Status == protocol.StatusConfirmed:
			return false, nil
		}
	}
	return false, nil
}

// orderAtSpot is what live order o still has to do at the spot, ok=false for
// nothing. live is every order naming the spot, its partner among them; bin is
// the bin standing there.
func (d *Dispatcher) orderAtSpot(o *orders.Order, live []*orders.Order, bin *bins.Bin,
	req protocol.SpareKeepRequest) (so plan.SpotOrder, ok bool, err error) {
	lifts, drops := touches(o, req.Spot)
	// An order clearing a lane for its bin has sent no robot of its own: the
	// dig's legs have, and a leg bound for the spot is in live itself.
	sent := !o.AwaitingFleet() && o.Status != protocol.StatusReshuffling
	holds, stands := holdsAt(o, req.Spot)
	so = plan.SpotOrder{Sent: sent, SetsDown: drops, NeedsBin: lifts, Stands: stands}
	if !lifts && !drops && !holds {
		return so, false, nil
	}
	plain := !IsCoordinated(o)
	so.Brings = plain && drops && o.PayloadCode == req.PayloadCode && SourcesEmpty(o.SourceIntent) == req.Empty
	so.Away = plain && o.DeliveryNode != req.Line
	for _, p := range live {
		if p.EdgeUUID != "" && p.EdgeUUID == o.SiblingOrderUUID || o.EdgeUUID != "" && o.EdgeUUID == p.SiblingOrderUUID {
			first, _ := touches(p, req.Spot)
			so.NeedsBin = so.NeedsBin || first
		}
	}
	if bin == nil || !lifts {
		return so, true, nil
	}
	if so.Takes = binHolder(bin) == o.ID; !so.Takes && !so.Sent {
		so.Takes, err = d.wouldLift(o, bin)
	}
	return so, true, err
}

// touches is what order o still does at node: lifts, that it lifts a bin there
// before it sets one down, and drops, that it sets one down. The set-down that
// ends the order is still to come until the order is delivered, whatever
// steps_done says: that is when its bin is recorded there (the engine's
// recordSetDown), and settingDownSQL counts it as long.
func touches(o *orders.Order, node string) (lifts, drops bool) {
	if o.Status == protocol.StatusDelivered {
		return false, false
	}
	steps := domain.OrderPlan(o)
	for _, s := range steps[min(max(o.StepsDone, 0), max(len(steps)-1, 0)):] {
		if s.Node != node {
			continue
		}
		switch s.Action {
		case protocol.ActionPickup:
			lifts = lifts || !drops
		case protocol.ActionDropoff:
			drops = true
		}
	}
	return lifts, drops
}

// holdsAt reports whether o's robot has a wait still to come at node (holds), and
// whether it stands there now, with a bin (stands). No bin stands on the node
// then, and the robot does or will.
// PIN: TestSpareKeep_ARobotThatIsToHoldAtTheSpotKeepsTheRefillOff
func holdsAt(o *orders.Order, node string) (holds, stands bool) {
	steps, ok := decodeSteps(o.StepsJSON)
	if !ok {
		return false, false
	}
	for i := o.WaitIndex; ; i++ {
		at := waitPosition(steps, i)
		if at < 0 {
			return holds, stands
		}
		if steps[at].Node == node {
			holds = true
			stands = stands || (i == o.WaitIndex && at > 0 && o.StepsDone >= at &&
				(steps[at-1].Node == node || o.Status == StatusStaged))
		}
	}
}

// wouldLift reports whether waiting order o's lift at the bin's node would take it.
func (d *Dispatcher) wouldLift(o *orders.Order, bin *bins.Bin) (bool, error) {
	steps, ok := decodeSteps(o.StepsJSON)
	if !ok {
		steps = []resolvedStep{{Action: protocol.ActionPickup, Node: o.SourceNode, Empty: SourcesEmpty(o.SourceIntent)},
			{Action: protocol.ActionDropoff, Node: o.DeliveryNode}}
	}
	needs := complexPickups(steps, o.ProcessNode)
	i := slices.IndexFunc(needs, func(pk pickupNeed) bool { return pk.step.Node == bin.NodeName })
	if i < 0 {
		return false, nil
	}
	if needs[i].step.IfThere {
		return true, nil // it takes whatever stands in its way
	}
	if o.SourceIntent == SourceIntentLocal {
		needs[i].kind = pickupRemoval
	}
	return d.wouldTake(bin, needs[i], resolvedStepPayload(needs[i].step, o.PayloadCode))
}
