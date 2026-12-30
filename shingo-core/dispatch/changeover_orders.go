package dispatch

import (
	"fmt"
	"log"
	"slices"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/store/orders"
)

// changeover_orders.go — a changeover's question to Core and its act: which of
// the station's orders are still the process's at a node the changeover
// changes (a step still to run sets a bin there or lifts one), and what Core
// does with each, by what its robot has done. The look writes nothing; the act
// does it, on what is true when it arrives. An order is judged by its own steps
// and where its bins are (store.DB.OrderCartTrips), not by claims, tool marks or
// pair links: a swap's partner follows its leg by the death rule
// (resolveSwapPeer), which leaves one that has departed the line.

// ChangeoverOrders answers a changeover's look (act false) or does its act (act
// true): each live order of the station not yet departed from ask.Nodes
// (protocol.Departed: an unlifted evac is picked, a lifted one finishes), its
// verdict by what its robot has done (changeoverVerdict). Never picked: an order
// already sent home (RedirectedHome), a recovery, a compound's own leg, and what
// the ask leaves out (changeoverTakes). The act's cancels are coded
// protocol.TermNotNeeded: the station holds no keeper for them. An error is a
// read that failed, or an act that ended nothing; an order it could not end
// beside others it did says so in its row, and the Edge asks again.
// PIN: TestChangeoverOrders_EachOrderByWhatItsRobotHasDone
// PIN: TestFedPosition_ThePairEndedBeforeItsTakeHomeIsSent (engine)
func (d *Dispatcher) ChangeoverOrders(station string, ask protocol.ChangeoverAsk, act bool) ([]protocol.ChangeoverOrder, error) {
	live, err := d.db.ListActiveOrdersByStation(station)
	if err != nil {
		return nil, fmt.Errorf("read the station's orders: %w", err)
	}
	var picked []*orders.Order
	at := map[int64]string{}
	for _, o := range live {
		if !changeoverTakes(ask, o.OriginID) {
			continue
		}
		if node := changeoverNodeOf(o, ask.Nodes); node != "" {
			picked = append(picked, o)
			at[o.ID] = node
		}
	}
	if len(picked) == 0 {
		return nil, nil
	}
	trips, err := d.db.OrderCartTrips(picked)
	if err != nil {
		return nil, fmt.Errorf("read where the orders' bins are: %w", err)
	}
	out := make([]protocol.ChangeoverOrder, len(picked))
	for i, o := range picked {
		verdict, why := changeoverVerdict(o, trips[o.ID])
		out[i] = protocol.ChangeoverOrder{OrderUUID: o.EdgeUUID, Node: at[o.ID], Robot: o.RobotID,
			Verdict: verdict, Why: why}
	}
	if !act {
		return out, nil
	}
	// Home first, so a redirected supply has departed when its partner's cancel
	// asks the pair rule (resolveSwapPeer). Oldest first in each round, so a pair
	// ends before the take-home a pass made for it (askFedPosition) and no pass
	// makes it again: the station's orders are listed newest first.
	acted, failed := false, error(nil)
	for _, home := range []bool{true, false} {
		for i, o := range slices.Backward(picked) {
			if (out[i].Verdict == protocol.ChangeoverRedirect) != home {
				continue
			}
			if out[i].Verdict, out[i].Why, err = d.changeoverAct(o, out[i].Verdict, out[i].Why, ask); err != nil {
				failed = err
				out[i].Why = "Core could not end it; the changeover asks again"
			} else {
				acted = true
			}
		}
	}
	if failed != nil && !acted {
		return nil, fmt.Errorf("end the orders: %w", failed)
	}
	return out, nil
}

// changeoverTakes reports whether the ask takes an order of origin: a CANCEL's
// (OnlyOrigin) only its own episode's, START's and a forced cutover's every
// origin but their own episode's.
func changeoverTakes(ask protocol.ChangeoverAsk, origin string) bool {
	if ask.OnlyOrigin {
		return origin == ask.Origin
	}
	return ask.Origin == "" || origin != ask.Origin
}

// changeoverNodeOf is the node of nodes the order's rest sets a bin on or lifts
// one from, "" when it has departed them all or is not one a changeover picks.
func changeoverNodeOf(o *orders.Order, nodes []string) string {
	if protocol.IsTerminal(o.Status) || o.ParentOrderID != nil || o.RecoversOrderID != nil || RedirectedHome(o) {
		return ""
	}
	rest := restOf(domain.OrderPlan(o), o.StepsDone)
	for _, n := range nodes {
		if n != "" && !protocol.Departed(rest, n) {
			return n
		}
	}
	return ""
}

// changeoverVerdict is what Core does with a picked order, by what its robot
// has done: faulted, cancelled with the recovery tried; no robot yet, or
// nothing lifted, cancelled; parked at a station wait with a bin set down short
// or carried, redirected home; parked at Core's own lane, vacate or turn wait
// with one, or moving with one, cancelled for the recovery to take its bins (the
// redirect handles station waits only).
// PIN: TestChangeoverOrders_EachOrderByWhatItsRobotHasDone
func changeoverVerdict(o *orders.Order, carts []domain.CartTrip) (string, string) {
	lifted := slices.ContainsFunc(carts, func(c domain.CartTrip) bool {
		return c.Trip == domain.TripCarried || c.Trip == domain.TripSetDownShort
	})
	switch {
	case o.Status == StatusFaulted:
		return protocol.ChangeoverFaulted, "its robot faulted; its job is cancelled and the recovery is tried"
	case o.VendorOrderID == "":
		return protocol.ChangeoverCancel, "no robot has it yet"
	case !lifted:
		return protocol.ChangeoverCancel, "its robot has lifted nothing"
	case o.Status != StatusStaged:
		return protocol.ChangeoverRecover, "its robot is moving with a bin; the recovery takes it home"
	}
	if kind := parkedWaitKind(o); protocol.IsCoreWaitKind(kind) {
		return protocol.ChangeoverRecover, fmt.Sprintf("its robot waits at Core's own %s wait with a bin; the recovery takes it home", kind)
	}
	return protocol.ChangeoverRedirect, "its robot waits with a bin; it is sent home with its bins"
}

// parkedWaitKind is the kind of the wait the order is parked at, "" when its
// plan names none there.
func parkedWaitKind(o *orders.Order) string {
	steps, ok := decodeSteps(o.StepsJSON)
	if !ok {
		return ""
	}
	if at := waitPosition(steps, o.WaitIndex); at >= 0 {
		return steps[at].WaitKind
	}
	return ""
}

// changeoverAct does the verdict to the order and answers what was done: a
// redirect through the redirect home (redirectHome), which falls back to the
// recovery where it cannot send the robot home and is refused where the order
// moved on since it was judged (then cancelled for the recovery too); every
// other verdict through the cancel door (CancelOrderWithCascade), with an audit
// row on an order this ends. The reason of a cancel written here opens with the
// process the changeover is of; a cancel the redirect home writes carries its own.
// The error is a cancel that was not written: the order stands as it was.
// PIN: TestChangeoverOrders_EachOrderByWhatItsRobotHasDone
// PIN: TestFedPosition_ThePairEndedBeforeItsTakeHomeIsSent (engine)
func (d *Dispatcher) changeoverAct(o *orders.Order, verdict, why string, ask protocol.ChangeoverAsk) (string, string, error) {
	cause := CancelCause{Code: protocol.TermNotNeeded}
	of := "changeover of process " + ask.Process + ": "
	reason := of + why
	if verdict == protocol.ChangeoverRedirect {
		switch v, said := d.redirectHome(o.ID, cause, ask.OnlyOrigin); v {
		case RedirectSent, RedirectHeld:
			return verdict, why, nil
		case RedirectCancelled:
			return protocol.ChangeoverRecover, said, nil
		default:
			verdict, why, reason = protocol.ChangeoverRecover, "not sent home ("+said+"); the recovery takes its bins",
				of+"not sent home: "+said
		}
	}
	// Read again: the cancel writes from the status it reads, and the order
	// may have moved since the station's orders were read.
	if fresh, err := d.db.GetOrder(o.ID); err == nil && fresh != nil {
		o = fresh
	}
	// One that ended since, as a swap's second leg does with its first
	// (resolveSwapPeer), is not cancelled here: the door only ends its legs.
	live := !protocol.IsTerminal(o.Status)
	err := d.CancelOrderWithCascade(o, o.Requester(), reason, cause)
	if live && err == nil {
		log.Printf("dispatch: order %d cancelled for a changeover: %s", o.ID, reason)
		d.db.AppendAudit("order", o.ID, "changeover_cancelled", "", reason, "system")
	}
	return verdict, why, err
}
