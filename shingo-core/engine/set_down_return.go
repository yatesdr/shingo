package engine

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/dispatch"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/store/bins"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// set_down_return.go: a bin a cancelled or failed order set down short of its
// last drop (domain.TripSetDownShort) goes home, unless it is the right spare
// on its kept spot (dispatch.Dispatcher.SpareStays), by a plain move that names
// it: a robot the fleet picks goes to the spot, lifts it, drives and drops it
// where the one chooser says (dispatch.Dispatcher.BinHome). The carried bin's
// twin is cancel_return.go; the same orders qualify (recoveryRefused).
//
//   - One try per (bin, order): the move's reference is minted from the pair
//     (setDownReturnRef), so a second attempt finds the first, whatever became
//     of it, and a return cancelled or failed is left for a person.
//   - A failed order's bins wait until its robot reads idle, as the carried
//     bin's return does: Core stopped that robot at the failure. One whose
//     robot never does within the sweep's window is held, with the notice.
//   - Two triggers: the order's end, from the after-queue (a cancel can be
//     emitted under the scanner's lock, and the acquire takes it), and the
//     stranded sweep, the slow pass that makes a return only where none was.
//   - Its own fleet job: dispatch mints the job's id from the return's order
//     id, so the fleet's reports resolve to it (GetOrderByVendorID) and the
//     terminate chase of the ended order never stops it.
//     PIN: TestSetDownReturn_ItsJobIsItsOwn

const (
	actionSetDownReturnOrdered = "set_down_bin_return_ordered"
	actionSetDownReturnHeld    = "set_down_bin_return_held"
)

// returnSetDownBins hands the order's set-down bins to the after-queue; called
// by the cancelled and failed handlers.
func (e *Engine) returnSetDownBins(orderID int64) {
	e.after.later(func() {
		o, err := e.db.GetOrder(orderID)
		if err != nil || o == nil {
			e.logFn("engine: set-down return: order %d unreadable: %v", orderID, err)
			return
		}
		e.returnSetDownBinsOf([]*orders.Order{o}, time.Time{})
	})
}

// returnSetDownBinsOf returns every bin the given ended orders set down short,
// in one read of where their bins are, but a right spare on its kept spot
// (dispatch.Dispatcher.SpareStays), which is left. since bounds how long ago an
// order may have ended (zero: no bound, the end's own pass); a failed order
// that ended before it, its robot never having read idle, has its bins held
// (giveUpSetDownReturn), so the give-up is not silent.
// PIN: TestSetDownReturn_EachBinSetDownShortGoesHome
func (e *Engine) returnSetDownBinsOf(list []*orders.Order, since time.Time) {
	var ask, gaveUp []*orders.Order
	for _, o := range list {
		hist, err := e.db.LatestOrderHistoryForStatus(o.ID, o.Status)
		if err != nil || recoveryRefused(o, hist) != "" {
			continue
		}
		if !since.IsZero() && hist.CreatedAt.Before(since) {
			if o.Status == protocol.StatusFailed {
				gaveUp = append(gaveUp, o)
			}
			continue
		}
		if o.Status == protocol.StatusFailed && !e.robotReadsIdle(o.RobotID) {
			continue
		}
		ask = append(ask, o)
	}
	if len(ask)+len(gaveUp) == 0 {
		return
	}
	all := slices.Concat(ask, gaveUp)
	carts, err := e.db.OrderCartTrips(all)
	if err != nil {
		e.logFn("engine: set-down return: where the bins are: %v", err)
		return
	}
	for i, o := range all {
		for _, c := range carts[o.ID] {
			if c.Trip != domain.TripSetDownShort {
				continue
			}
			stays, err := e.dispatcher.SpareStays(o, c.BinID)
			switch {
			case err != nil:
				e.logFn("engine: set-down return: is bin %d of order %d a spare on its spot: %v (asked again at the next sweep)",
					c.BinID, o.ID, err)
			case stays:
			case i < len(ask):
				e.returnSetDownBin(o, c.BinID)
			default:
				e.giveUpSetDownReturn(o, c.BinID, clock.Now().UTC().Sub(since))
			}
		}
	}
}

// giveUpSetDownReturn holds a failed order's set-down bin whose robot did not
// read idle within the window: no later pass asks for it. It is held as a
// return with no room at home is (holdSetDownBin), and only when no return was
// made and no other order holds the bin.
// PIN: TestSetDownReturn_EachBinSetDownShortGoesHome
func (e *Engine) giveUpSetDownReturn(carrier *orders.Order, binID int64, window time.Duration) {
	if prior, err := e.db.GetOrderByUUID(setDownReturnRef(binID, carrier.ID)); err == nil && prior != nil {
		return
	}
	bin, err := e.BinService().GetBin(binID)
	if err != nil || bin == nil || bin.NodeID == nil || bin.HasPendingReservation || bin.ClaimedBy != nil {
		return
	}
	e.holdSetDownBin(carrier, bin, fmt.Sprintf("its robot %s did not read idle within the %s window",
		carrier.RobotID, protocol.FormatDuration(window.Round(time.Minute))))
}

// robotReadsIdle: no robot to wait for, or one connected and not busy.
func (e *Engine) robotReadsIdle(robotID string) bool {
	if robotID == "" {
		return true
	}
	r, ok := e.GetCachedRobotStatus(robotID)
	return ok && r.Connected && !r.Busy
}

// setDownReturnRef is the return's reference, one per (bin, order).
func setDownReturnRef(binID, orderID int64) string {
	return fmt.Sprintf("recovery-set-down-%d-of-%d", binID, orderID)
}

// returnSetDownBin issues and acquires one bin's return, or holds the bin and
// says why. A hold is not the last word: every sweep in the window asks again,
// so a bin whose home was full goes when there is room. The choice and the
// issue run under onDeckMu, as the carried bin's door does: the chooser names a
// slot before the order exists, and the issue is what takes it from the next
// chooser.
func (e *Engine) returnSetDownBin(carrier *orders.Order, binID int64) {
	e.onDeckMu.Lock()
	order, bin, why := e.issueSetDownReturn(carrier, binID)
	e.onDeckMu.Unlock()
	if bin == nil {
		return
	}
	if order == nil {
		e.holdSetDownBin(carrier, bin, why)
		return
	}
	e.dispatcher.AcquireStanding(order.ID)
	detail := fmt.Sprintf("order %d: %s from %s to %s (%s)", order.ID, bin.Label, bin.NodeName, order.DeliveryNode, why)
	if aerr := e.db.RecordRecoveryAction(actionSetDownReturnOrdered, "bin", bin.ID, detail, cancelReturnActor); aerr != nil {
		e.logFn("engine: set-down return: audit row for bin %d: %v", bin.ID, aerr)
	}
	e.logFn("engine: set-down return: bin %d of %s order %d — %s", bin.ID, carrier.Status, carrier.ID, detail)
	e.notifyBinReturn(carrier, bin, protocol.BinReturnReturning, order.DeliveryNode, "")
}

// holdSetDownBin is a set-down return's hold: the audit row, the log line and
// the station's "held" notice, saying where the bin is and why (the station's
// line names no place: the Edge's BinReturnLine). Said once per (bin, order) in
// this process (setDownHeld), whatever holds it.
// PIN: TestSetDownReturn_EachBinSetDownShortGoesHome
func (e *Engine) holdSetDownBin(carrier *orders.Order, bin *bins.Bin, why string) {
	if _, said := e.setDownHeld.LoadOrStore(setDownReturnRef(bin.ID, carrier.ID), struct{}{}); said {
		return
	}
	held := fmt.Sprintf("order %d %s with the bin set down at %s: held — %s", carrier.ID, carrier.Status, bin.NodeName, why)
	if aerr := e.db.RecordRecoveryAction(actionSetDownReturnHeld, "bin", bin.ID, held, cancelReturnActor); aerr != nil {
		e.logFn("engine: set-down return: audit hold for bin %d: %v", bin.ID, aerr)
	}
	e.logFn("engine: set-down return: bin %d %s", bin.ID, held)
	e.notifyBinReturn(carrier, bin, protocol.BinReturnHeld, "", "set down at "+bin.NodeName+"; "+why)
}

// issueSetDownReturn chooses the bin's home and issues the move: the order and
// the chooser's note, or no order and why. A nil bin is nothing to say: its
// return was made once already, the bin is gone, it stands on its home, or
// another order holds it (its claim or its soft hold, read first and met again
// at the issue) and it is that order's now: a station's move may be taking it
// home already. So is a bin a person has lifted from there and not set down
// (hand_move.go), or a bin whose home did not read: the next sweep asks again, of
// where it stands then.
// PIN: TestSetDownReturn_EachBinSetDownShortGoesHome
// PIN: TestHandMove_NoRobotIsSentForABinInTheAir
func (e *Engine) issueSetDownReturn(carrier *orders.Order, binID int64) (*orders.Order, *bins.Bin, string) {
	ref := setDownReturnRef(binID, carrier.ID)
	if prior, err := e.db.GetOrderByUUID(ref); err == nil && prior != nil {
		return nil, nil, ""
	}
	lift, lifted := e.liftedByHand(binID)
	bin, err := e.BinService().GetBin(binID)
	if err != nil || bin == nil || bin.NodeID == nil {
		return nil, nil, ""
	}
	if lifted && *bin.NodeID == lift.NodeID || bin.HasPendingReservation || bin.ClaimedBy != nil {
		return nil, nil, ""
	}
	at, err := e.db.GetNode(*bin.NodeID)
	if err != nil || at == nil {
		return nil, nil, ""
	}
	dest, note, err := e.dispatcher.BinHome(bin, carrier)
	if errors.Is(err, dispatch.ErrHomeUnread) {
		e.logFn("engine: set-down return: where bin %d of order %d goes: %v (asked again at the next sweep)", binID, carrier.ID, err)
		return nil, nil, ""
	}
	if err != nil {
		return nil, bin, err.Error()
	}
	if dest.ID == at.ID {
		return nil, nil, ""
	}
	p := e.dispatcher.PlanMove(plan.Given{Bin: bin, Source: at, Dest: dest})
	if p.Refused != nil {
		return nil, bin, moveRefusal(p.Refused, bin, at, dest).Error()
	}
	recovers := carrier.ID
	need := dispatch.Need{
		Type:        dispatch.OrderTypeMove,
		Ref:         ref,
		Quantity:    1,
		Desc:        fmt.Sprintf("return of a bin order %d set down at %s", carrier.ID, at.Name),
		PayloadCode: bin.PayloadCode,
		// Core reconciling its own books with the floor: no place asked.
		OriginClass: protocol.OriginClassNoDemand,
		Projects:    e.recoveryStation(dest),
		Cart:        bin.ID,
		Recovers:    &recovers,
	}
	held, err := dispatch.OneCarrierAt(e.db, dest)
	if err != nil {
		e.logFn("engine: set-down return: where bin %d of order %d goes: %v (asked again at the next sweep)", binID, carrier.ID, err)
		return nil, nil, ""
	}
	if held {
		need.Window = dest
	}
	order, _, err := e.dispatcher.IssueOrder(need, p)
	if errors.Is(err, reservations.ErrReservationConflict) {
		return nil, nil, ""
	}
	if err != nil {
		return nil, bin, fmt.Sprintf("the return to %s could not be issued: %v", dest.Name, err)
	}
	return order, bin, note
}
