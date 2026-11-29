package helpers

// SpeaksAsUUIDSQL is the UUID a notice about the orders row aliased o names,
// with parent the row its parent_order_id names, LEFT JOINed under that alias:
// its parent's for a station-unaware child (a dig leg, whose UUID Core minted
// and its station holds no row for), its own for every other order (a
// station-known child, a home clear's leg, has a row of its own at its
// station). It is domain.Order.SpeaksAsParent's SQL twin, asked by the
// landing's read (plantclaims.ResolveLandingAddress) and the bins feed
// (orders.ListInFlightByDeliveryNodes); TestSpeaksAs_OneAnswerForEveryAsker
// (engine) holds the two and the engine's notices to one answer.
func SpeaksAsUUIDSQL(o, parent string) string {
	return "CASE WHEN " + o + ".station_unaware AND " + o + ".parent_order_id IS NOT NULL THEN COALESCE(" +
		parent + ".edge_uuid, " + o + ".edge_uuid) ELSE " + o + ".edge_uuid END"
}
