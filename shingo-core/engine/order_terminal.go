package engine

import (
	"shingo/protocol"

	"shingocore/store/orders"
)

// orderIsTerminal reports whether order is finished. A nil order or an unset
// status is not terminal, though protocol.IsTerminal("") is true (the empty
// status has no outgoing transition): reapplyRefused skips its re-apply on a
// terminal order, and an order whose row did not load must not read as done.
// The arm lives in the predicate, not at the call site, so a new caller gets it.
// protocol.IsTerminal stays right for a status already read and validated; use
// this where the answer gates an irreversible act on a row that may not load.
// PIN: TestOrderIsTerminal_FailsClosed
func orderIsTerminal(order *orders.Order) bool {
	return order != nil && order.Status != "" && protocol.IsTerminal(order.Status)
}
