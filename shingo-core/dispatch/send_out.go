package dispatch

import (
	"database/sql"
	"errors"
	"fmt"
	"log"

	"github.com/google/uuid"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// send_out.go: the move a LOAD or a CLEAR at a loader's window owes its bin,
// issued in the transaction that loads or clears it. The two commit together,
// so nothing the station hears or misses after its tap can leave the bin
// standing. The scanner takes the order from there, as it takes every pending
// one: nothing here holds the scan lock or asks the fleet.

// SendOut is the move out of a loader's window that a tap there owes.
type SendOut struct {
	Station string // who tapped
	Window  string
	To      string    // where the station's setup sends what leaves the window
	Bin     *bins.Bin // as the tap will leave it
	// Names is an unloader's empty-out: the order names its bin, holds it from
	// its issue and names no part. Otherwise it is a loader's, for the part, with
	// the bin its planned pick, so a person may load that bin again until a
	// robot is on its way for it.
	// PIN: TestScenario_LoaderWindow_ASecondLoadBeforeTheRobot (integration/scenarios)
	Names bool
}

// errMoveStands stops an issue whose bin an order is already taking out.
var errMoveStands = errors.New("an order already takes the bin out")

// SendOutWith runs act, the tap's own write, with the move out issued last in
// its transaction (then), and returns that order's uuid: a live one's when an
// order already takes the bin out. act runs once whatever becomes of the order,
// and its error is returned as itself with nothing written. "" is an act that
// stands with no order, as none could be made: the station files it and hears
// why. The drop is chosen before the transaction, on the bin as act will leave
// it, and rides the INSERT. The bin's row, which act locks before then runs,
// tells two taps on one bin apart.
// PIN: TestSendOut_TwoTapsMakeOneOrder, TestSendOut_TheTapStandsWithNoOrder (engine)
func (d *Dispatcher) SendOutWith(out SendOut, act func(then func(*sql.Tx) error) error) (string, error) {
	req := &protocol.OrderRequest{OrderUUID: SendOutEdgeUUIDPrefix + uuid.New().String(), OrderType: OrderTypeMove,
		SourceNode: out.Window, DeliveryNode: out.To, Quantity: 1, OriginClass: protocol.OriginClassNoDemand}
	if out.Names {
		req.BinID = out.Bin.ID
	} else {
		req.PayloadCode = out.Bin.PayloadCode
	}
	var (
		acted           bool
		actErr, refused error
		stands          string
	)
	order, _, lerr := d.lifecycle.createInbound(out.Station, req, out.Bin,
		func(o *orders.Order, _ string, _ *bins.Bin) (p plan.Plan) {
			p, refused = d.sendOutPlan(o, out)
			return p
		},
		func(o *orders.Order, need Need, p plan.Plan) (taken Taken, err error) {
			if refused != nil {
				return Taken{}, refused
			}
			var built *orders.Order
			acted = true
			actErr = act(func(tx *sql.Tx) (err error) {
				if stands, err = orders.MoveOutOf(tx, out.Window, out.Bin.ID); err != nil || stands != "" {
					return err
				}
				built, taken, refused, err = d.issueBeside(tx, need, p)
				return err
			})
			switch {
			case actErr != nil:
				return Taken{}, actErr
			case refused != nil:
				return Taken{}, refused
			case stands != "":
				return Taken{}, errMoveStands
			}
			*o = *built
			return taken, nil
		})
	switch {
	case actErr != nil:
		return "", actErr
	case stands != "":
		return stands, nil
	case lerr != nil:
		log.Printf("dispatch: no order made to take bin %s off %s to %s: %s", out.Bin.Label, out.Window, out.To, lerr.Detail)
		if !acted {
			return "", act(nil)
		}
		return "", nil
	}
	log.Printf("dispatch: order %d takes bin %s off %s to %s", order.ID, out.Bin.Label, out.Window, order.DeliveryNode)
	return order.EdgeUUID, nil
}

// sendOutPlan is the drop and the pick the order is issued with, or why there
// is no order to issue. An unloader's is the wire's named move's, whole. A
// loader's names its part, so it is the wire's unnamed move's: the bin is its
// pick whatever the drop's gate said, and its by-contents drop is asked after
// the gate. A bin behind the window's hold is asked no by-contents drop, as a
// move whose bin is not to be had yet is not.
// PIN: TestScenario_LoaderWindow_AShortLoadGoesWhereItsLineKeepsPartials (integration/scenarios)
func (d *Dispatcher) sendOutPlan(o *orders.Order, out SendOut) (plan.Plan, error) {
	dec := d.planner.decideTransport(o, o.PayloadCode, out.Bin)
	switch {
	case dec.refused != nil:
		return plan.Plan{}, dec.refused
	case dec.destErr != nil:
		return plan.Plan{}, dec.destErr
	}
	p := dec.Plan()
	if !out.Names {
		p.Outcome, p.Bin, p.Node = plan.OutcomeFound, out.Bin, &nodes.Node{Name: out.Bin.NodeName}
		if dec.picked && !out.Bin.Locked {
			if home := d.planner.placeByContentsMove(o, dec.pick); home != nil {
				p.Dest = home
			}
		}
	}
	if p.Dest != nil && p.Dest.Name == out.Bin.NodeName {
		return plan.Plan{}, fmt.Errorf("source and destination are the same node (%s)", p.Dest.Name)
	}
	return p, nil
}

// issueBeside is issue on a transaction that stands without the order: one
// refused for what it would hold (its bin, the bin's lane, its window) leaves
// nothing behind and is returned as refused. err is the database's, and ends
// the transaction it came in.
func (d *Dispatcher) issueBeside(tx *sql.Tx, need Need, p plan.Plan) (o *orders.Order, taken Taken, refused, err error) {
	if _, err = tx.Exec(`SAVEPOINT send_out`); err != nil {
		return nil, Taken{}, nil, fmt.Errorf("issue beside the tap: %w", err)
	}
	o, taken, err = issue(tx, need, p)
	switch {
	case err == nil:
		return o, taken, nil, d.db.QueueHolderTellTx(tx, taken.windowTell)
	case errors.Is(err, reservations.ErrReservationConflict), errors.Is(err, reservations.ErrNotTheNamedBin),
		errors.Is(err, reservations.ErrLaneDugByAnother), errors.Is(err, ErrWindowTaken):
		refused = err
		if _, err = tx.Exec(`ROLLBACK TO SAVEPOINT send_out`); err != nil {
			err = fmt.Errorf("issue beside the tap: %w", err)
		}
		return nil, Taken{}, refused, err
	}
	return nil, Taken{}, nil, err
}
