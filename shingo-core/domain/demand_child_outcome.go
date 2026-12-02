// demand_child_outcome.go — the read shape behind the demand causes view's
// per-child column (www's ClassifyChild).
//
// Here rather than in store/ for the depguard reason the rest of the demand
// grain is: www may not import shingocore/store, so a row shape a handler names
// has to be declared where a handler can reach it. store/ aliases it.

package domain

// ChildStatusCount is how many of one episode's child orders sit at one status,
// split by whether the fleet vendor ever acknowledged them.
//
// IT IS RAW, AND THAT IS THE POINT. This carries no notion of "consumed",
// "dying" or "churn" — those are display classifications, they change as the
// protocol grows, and they belong in one tested pure function rather than
// spread between a SQL CASE and the Go that renders it.
type ChildStatusCount struct {
	OriginID string

	// Status is the order's CURRENT status, as a raw string. Not protocol.Status
	// deliberately: the whole reason the classifier has an "unrecognised" bucket
	// is that a row on disk can carry a value this build does not know, and
	// typing it as the enum here would suggest a guarantee the database does not
	// make.
	Status string

	// ReachedVendor is whether vendor_order_id is non-empty: whether the fleet
	// vendor ever took the order. It is the one thing on a finished order's row
	// that says which side of dispatch it ended on (orders has no dispatched or
	// cancelled stamp, and asked_vendor_order_id is blank once the fleet
	// answers), and it is sound one way only: false proves the vendor never had
	// it, not that a cancel was a re-arm. www.ClassifyChild names its
	// categories after that limit.
	ReachedVendor bool

	Count int
}
