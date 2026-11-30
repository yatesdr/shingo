package store

import (
	"fmt"

	"shingo/protocol"
	"shingocore/domain"
	"shingocore/store/orders"
)

// BinTypeForOrder answers which bin type this order will put down, for the
// per-node Allowed Bin Types gate, and beside it the cart's carrier state, so
// the store caps judge a cart at 0 on its own line (kanban.AtLevel); blank when
// the type came from no one cart. The resolver derives it from the order id in
// its dig asker, so every store resolution is typed without threading a
// parameter. Every doubt (an unreadable row, no type yet, two types held)
// returns nil, "do not narrow", not a refusal; the error is returned so the
// resolver can say a read failed.
func (db *DB) BinTypeForOrder(orderID int64, group string) (*int64, protocol.CarrierState, error) {
	// Sources, most certain first: the cart this drop sets into group; the
	// order's named_bin_id
	// (PIN: TestUnloaderEmptyOut_NamedBinIsNotParkedByAnotherTypeOverLevel);
	// its bin reservations (a complex order's legs hold carriers before its
	// carts are written); else the caller's own parameter.
	if orderID == 0 {
		return nil, "", nil
	}
	order, err := db.GetOrder(orderID)
	if err != nil {
		return nil, "", err
	}
	if order == nil {
		return nil, "", nil
	}

	cart, several, err := cartIntoGroup(order, group)
	if err != nil {
		return nil, "", err
	}
	if several && cart == nil {
		return nil, "", nil // several carts, none set down into group: no answer
	}
	for _, carrier := range []*int64{cart, order.NamedBinID} {
		if carrier == nil {
			continue
		}
		bin, err := db.GetBin(*carrier)
		if err != nil {
			return nil, "", err
		}
		if bin != nil {
			id := bin.BinTypeID
			return &id, bin.CarrierState(), nil
		}
	}

	return db.heldBinType(orderID)
}

// heldBinType reads the bin type off the order's bin reservations, for the
// orders whose rows are not the answer yet — a complex order's legs hold their
// carriers well before its rows are written. The state is the held
// cart's when the order holds exactly one, blank otherwise.
//
// SLOT AND MOUTH ROWS ARE SKIPPED, not treated as unknown: ListByOrder returns
// both kinds and sets exactly one of BinID/NodeID, so a zero BinID is a row
// about a PLACE, which names no bin type and says nothing either way.
func (db *DB) heldBinType(orderID int64) (*int64, protocol.CarrierState, error) {
	held, err := db.ListReservationsByOrder(orderID)
	if err != nil {
		return nil, "", err
	}
	var found *int64
	var state protocol.CarrierState
	carts := 0
	for _, r := range held {
		if r.BinID == 0 {
			continue
		}
		bin, err := db.GetBin(r.BinID)
		if err != nil {
			return nil, "", err
		}
		if bin == nil {
			// A hold naming a bin that no longer exists makes the set unknowable
			// rather than empty, and those are different facts.
			return nil, "", nil
		}
		if found != nil && *found != bin.BinTypeID {
			return nil, "", nil // two types held: no single answer
		}
		id := bin.BinTypeID
		found = &id
		state = bin.CarrierState()
		carts++
	}
	if carts != 1 {
		state = ""
	}
	return found, state, nil
}

// cartIntoGroup is the cart an order's drop into group sets down: its one cart,
// or of several the one whose row sets it down into group — the drop step
// names the group (its node, or its group stamp beside a node the plan
// resolved). several reports an order carrying more than one cart.
//
// A row whose drop step lies outside the plan is an error, not a guess: the
// rows describe a different plan than the stored one (a writer moved the plan
// and not its rows), and the caller resolves untyped and says so.
func cartIntoGroup(order *orders.Order, group string) (cart *int64, several bool, err error) {
	only, oerr := order.OnlyBin()
	if oerr == nil {
		return only, false, nil
	}
	steps := domain.OrderPlan(order)
	for _, c := range order.FinalDrops() {
		if *c.DropStep < 0 || *c.DropStep >= len(steps) {
			return nil, true, fmt.Errorf("order %d's row for cart %d sets it down at step %d, but its plan has %d steps",
				order.ID, c.BinID, *c.DropStep, len(steps))
		}
		s := steps[*c.DropStep]
		if group != "" && (s.Node == group || s.Group == group) {
			b := c.BinID
			return &b, true, nil
		}
	}
	return nil, true, nil
}
