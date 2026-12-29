package stationlog

import (
	"database/sql"

	"shingo/protocol"
)

// effects.go: what the count from the log does beside a count it moves, as
// the deleted delta applier did beside an applied delta
// (uop.InventoryDeltaService.CountedTx):
// a produce stroke binds its part onto a cart whose label disagrees, a count
// crossing zero opens or recovers a negative crossing, and a capture that
// leaves its cart at or below zero clears it. This package writes none of
// those rows; the page's Effects does, in the page's transaction.

// Change is a change the count from the log makes to a cart's count, as
// Effects reads it: the row it was made for (Station, Era, ID, Kind), the
// side of the count it moved as the delta stream named it (Reason, as
// CartRowsSQL reads it; none for a cutover row's carry), the row's part (none
// for a carry), the cart and its payload before the change, and its count
// before and after.
type Change struct {
	Station string
	Era, ID int64
	Kind    string
	Reason  protocol.BinUOPDeltaReason
	Part    string
	Cart    int64
	Payload string
	Before  int
	After   int
}

// Effected is what a change's effects did to its cart: its payload after
// (the part a bind wrote, "" after a clear), and Cleared where they cleared
// it: count 0, declared at the change's row.
type Effected struct {
	Payload string
	Cleared bool
}

// Effects runs the effects of each change the apply counts (Page.Effects), in
// log order, in the page's transaction: a cutover row's carry (carry), then
// the draws (countDraws). The carts' rows hold their counts from before the
// page until the apply writes them (writeCounts), but for a carry's carts and
// a capture's cart, which the apply writes first: a clear reads the count.
type Effects interface {
	CountedTx(tx *sql.Tx, c Change) (Effected, error)
}
