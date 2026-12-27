package fulfillment

import (
	"time"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
	"shingocore/store/stationlog"
)

// Store is the DB surface the scanner depends on, declared consumer-side:
// *store.DB satisfies it, and the tests' fakeStore stands in for it with no
// database. It embeds the capacity gate's read set (plan.CapacityDB), since the
// scanner hands s.db whole to dispatch.CheckDropoffCapacity, which declares
// each read's reason; of those the scanner calls only GetNodeByDotName itself.
// The rest are what the scanner calls, or hands on to dispatch.WriteQueueDetail
// (SetOrderQueueDetail).
type Store interface {
	plan.CapacityDB

	// Order reads. ListAcquiringOrders is the scanner's scan set — top-level
	// orders in {pending, queued} (the acquiring set).
	ListAcquiringOrders() ([]*orders.Order, error)
	GetOrder(id int64) (*orders.Order, error)
	// GetOrderByUUID finds a pair leg's partner (orders.sibling_order_uuid).
	GetOrderByUUID(uuid string) (*orders.Order, error)
	// GetBin reads an order's own cart, for the lock that keeps it where it
	// stands (waitsForItsLock).
	GetBin(id int64) (*bins.Bin, error)
	// HoldsTrip is the press in a station's log that a cart's trip out of a
	// loader's window waits for (waitsForItsPress).
	HoldsTrip(bin int64, up time.Duration) (*stationlog.TripHold, error)
	// PlannedPickStands is how acquiring reads a birth pick (orders.plan): the
	// planned bin's node while the pick stands for this asker, nil when it is
	// stale and the scanner picks again.
	PlannedPickStands(p *domain.PlannedPick, asker domain.DigAsker) (*nodes.Node, error)
	// OrderOwnsNoCargo tells a coordinator (owns legs, NULL bin_id permanently
	// and correctly) from a defective single-bin order. dispatchHeldBin records
	// its answer beside its own branch (service/folder_shadow.go).
	OrderOwnsNoCargo(orderID int64) (bool, error)
	// OverflowNameOf is how the capacity gate's park asks whether the group it
	// parked an order on names an overflow destination for the cart's type (a
	// kanban's level row or its own row, a plain group's property), one read before
	// any resolve (overflowsWhileParked). A type of 0 is the group's own.
	OverflowNameOf(groupName string) string

	// Mutations performed on the order during fulfillment.
	//
	// ReleaseReservation releases the order's soft pending bin reservation only;
	// no claimed_by is touched, none having been written. The held-bin arm lets
	// go with it of a bin no robot can lift.
	ReleaseReservation(orderID, binID int64) error
	// ForgetHeldCart forgets a plain order's stale held cart (its row) so the
	// order re-finds.
	ForgetHeldCart(orderID int64) error
	// ListReservationsByOrder is how the held-bin arm asks whether the soft hold
	// it is retrying against still exists. Release DELETES the row, so any row
	// returned here is a live hold.
	ListReservationsByOrder(orderID int64) ([]reservations.Reservation, error)
	// SetOrderQueueDetail records why an order is sitting queued — the generated
	// sentence, its structured queue code, and the engineer-only cause — together.
	// The code is typed so a caller cannot pass free text; the sentence comes from
	// dispatch.FormatQueueSentence. Pass empty values to clear (on dispatch).
	SetOrderQueueDetail(id int64, reason string, code protocol.QueueCode, cause string) error
}

// Compile-time check that *store.DB satisfies Store. If the store
// package drops or renames one of the methods above, this assertion
// catches it before the build fails somewhere further downstream.
var _ Store = (*store.DB)(nil)
