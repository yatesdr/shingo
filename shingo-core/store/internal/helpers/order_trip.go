package helpers

import "shingocore/domain"

// LostByHandSQL is true of bin b when a person driving a robot set it down where
// Core cannot book it: the two stamps are written as one
// (service.BinService.SetDownByHand). Any other lost bin is stamped after its
// lift, by its order's end or by an eviction. No robot's reading and no order's
// finish says where such a bin is, so no pass books it.
// PIN: TestHandMove_AFullSpotIsLostWithTheNote
const LostByHandSQL = `COALESCE(b.anomaly_at = b.last_lift_at, false)`

// OrderCartTripSQL is domain.Trip asked of each bin of a set of orders: one row
// per bin an order of $1 (a bigint[]) has a row for, as (order id, bin id,
// carried, at_last, short), in bin order. It is the one SQL spelling; the half
// an order's row answers without a read is domain.Order.TripFromRow, and
// store.DB.OrderTrips composes the two (domain.TripOf).
//
//   - carried: the bin is claimed by the order and stands at _TRANSIT, not lost
//     by hand. A robot has lifted it and not set it down; the lift is not
//     audited, so the bin's position is the fact. The end releases the claim, so
//     it reads only while the order is live.
//   - at_last: the bin has a drop, and stands on its final drop's node with the
//     order's claim on it gone. The final drop is its highest drop step
//     (domain.Order.FinalDrops); its node is the plan's (StepNodeSQL), resolved
//     as nodes.GetByDotName resolves a name, which is how the landing finds
//     where to put the cart (engine settleCarts); the landing is a handoff and
//     releases the claim (store.ApplyMultiBinArrival).
//   - short: the bin stands on the node of one of its drops before its final
//     one, and not on where its first lift was: a relay's park on staging,
//     claimed (live) or not (ended). Where its first lift is of a bin set down
//     already (LiftsOwnSQL), standing there is short too: a person put it there.
//
// A bin whose row is gone answers none. One statement whatever the size of
// the set; the plan is parsed once per step asked (StepNodeSQL's COST). A
// variable only because it is composed from StepNodeSQL; nothing assigns it.
var OrderCartTripSQL = `
SELECT o.id, c.bin_id,
	COALESCE(b.claimed_by = o.id AND b.node_id IN (SELECT id FROM nodes WHERE name = '` + domain.TransitNodeName + `')
		AND NOT ` + LostByHandSQL + `, false),
	c.final_drop IS NOT NULL AND b.claimed_by IS DISTINCT FROM o.id
	AND EXISTS (SELECT 1 FROM nodes n WHERE n.id = b.node_id AND ` + AtDotNameSQL("n", "w.last_at") + `),
	CASE WHEN EXISTS (SELECT 1 FROM nodes n WHERE n.id = b.node_id AND ` + AtDotNameSQL("n", "w.lift_at") + `)
	THEN ` + LiftsOwnSQL("o", "c.first_pick") + `
	ELSE EXISTS (SELECT 1 FROM order_bins d
	         CROSS JOIN LATERAL (SELECT ` + StepNodeSQL("o", "d.drop_step") + ` AS name) dn
	         JOIN nodes n ON n.id = b.node_id AND ` + AtDotNameSQL("n", "dn.name") + `
	         WHERE d.order_id = o.id AND d.bin_id = c.bin_id AND d.drop_step < c.final_drop) END
FROM orders o
CROSS JOIN LATERAL (SELECT ob.bin_id, min(ob.pick_step) AS first_pick, max(ob.drop_step) AS final_drop
                      FROM order_bins ob WHERE ob.order_id = o.id GROUP BY ob.bin_id) c
CROSS JOIN LATERAL (SELECT ` + StepNodeSQL("o", "c.final_drop") + ` AS last_at,
                           ` + StepNodeSQL("o", "c.first_pick") + ` AS lift_at) w
LEFT JOIN bins b ON b.id = c.bin_id
WHERE o.id = ANY($1::bigint[])
ORDER BY o.id, c.bin_id`

// CartOwedInLaneSQL is true when order (an SQL expression for an order id) has a
// cart to set down in lane (one for a lane's node id) that is not recorded
// there: a row of the order drops in a slot of the lane and the cart's bin
// stands anywhere else. It is asked of a lane whose occupancy the order holds,
// and no other robot is let into that lane meanwhile, so a cart that is not on
// its slot was not recorded there: it is on its way, or it stands there
// unrecorded. The claim is not asked: a cart whose claim another order took is
// no more recorded for it, and the settle that fails the order reads the same
// row to know the cart never landed (engine's takenSinceItsLanding).
// PIN: TestLaneOccupancy_HeldUntilTheCartSetDownIsRecorded
func CartOwedInLaneSQL(order, lane string) string {
	return `EXISTS (
		SELECT 1 FROM order_bins owed
		  JOIN orders owed_o ON owed_o.id = owed.order_id
		  JOIN bins owed_b ON owed_b.id = owed.bin_id
		  CROSS JOIN LATERAL (SELECT ` + StepNodeSQL("owed_o", "owed.drop_step") + ` AS name) owed_at
		  JOIN nodes owed_slot ON owed_slot.parent_id = ` + lane + ` AND ` + AtDotNameSQL("owed_slot", "owed_at.name") + `
		 WHERE owed.order_id = ` + order + ` AND owed.drop_step IS NOT NULL
		   AND owed_b.node_id IS DISTINCT FROM owed_slot.id)`
}

// AtDotNameSQL is true when node n is the node name (an SQL text expression)
// names, as nodes.GetByDotName resolves it: a name with no dot, whole; else
// the child named after the first dot under a parent named before it. Node
// references are bare or dotted depending on the planner that wrote them.
func AtDotNameSQL(n, name string) string {
	return `(CASE WHEN strpos(` + name + `, '.') = 0 THEN ` + n + `.name = ` + name + `
		ELSE ` + n + `.name = substr(` + name + `, strpos(` + name + `, '.') + 1)
		 AND ` + n + `.parent_id IN (SELECT p.id FROM nodes p WHERE p.name = split_part(` + name + `, '.', 1)) END)`
}
