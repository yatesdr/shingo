package helpers

import (
	"fmt"

	"shingo/protocol"
)

// SourceNodeSQL is where order o lifts from, in SQL: its source_node, but for a
// plain order that picked its bin and has no robot yet, the node its bin stands
// on. That bin can still be moved or taken, so the row keeps the source it asked
// for until its robot is sent (orders.FleetYesTx). Two read their row, for they
// were asked of the node it names: an order for one bin (named_bin_id), and a
// move of what stands on a node (source_intent local, the node no group or lane).
// o is the orders alias, "orders" for an unaliased read. The text holds no '%'.
// PIN: TestWaitingPick_ReadersSeeWhereItsBinStands
// PIN: TestWaitingPick_AMoveIsOfTheNodeItWasAskedOf
func SourceNodeSQL(o string) string {
	return fmt.Sprintf(`(CASE WHEN %[2]s AND NOT %[1]s.coordinated
			AND %[1]s.parent_order_id IS NULL AND %[1]s.named_bin_id IS NULL
			AND (%[1]s.source_intent <> 'local' OR EXISTS (
				SELECT 1 FROM nodes sn_g WHERE sn_g.is_synthetic AND %[3]s))
		THEN COALESCE((SELECT sn_n.name FROM order_bins sn_ob
			JOIN bins sn_b ON sn_b.id = sn_ob.bin_id JOIN nodes sn_n ON sn_n.id = sn_b.node_id
			WHERE sn_ob.order_id = %[1]s.id ORDER BY sn_ob.pick_step LIMIT 1), %[1]s.source_node)
		ELSE %[1]s.source_node END)`, o, BeforeFleetYesSQL(o), AtDotNameSQL("sn_g", o+".source_node"))
}

// LiftsOwnSQL is true when plan step i of order o lifts a bin the plan set down
// itself (protocol.TakesOwn). Where that is the order's first lift of the bin, the
// set-down was done before its robot was sent, by a person: the fit left it out
// (dispatch/plan.Floor.Aside). o and i are StepNodeSQL's, and the text holds no
// '%' either.
// PIN: TestOrderCartTrips_EachBinsAnswer (store)
func LiftsOwnSQL(o, i string) string {
	return fmt.Sprintf(`(CASE
		WHEN (%[2]s) IS NULL OR (%[2]s) < 0 OR left(COALESCE(%[1]s.steps_json, ''), 1) <> '[' THEN false
		ELSE COALESCE(%[1]s.steps_json::jsonb->(%[2]s)->>'takes', '') = '`+string(protocol.TakesOwn)+`' END)`, o, i)
}

// StepNodeSQL is where plan step i of order o happens, in SQL: the step's node,
// else its group, from o.steps_json; for an order with no stored steps the plan
// its endpoints imply, step 0 at SourceNodeSQL and step 1 at delivery_node; the
// empty string for anything else (an index outside the plan, a step naming
// nothing). o is the orders alias; i is an SQL expression for the step (a row's
// pick_step or drop_step). It is the SQL spelling of domain.StepNode, the one
// spelling of "where" for an order's carts. The plan is parsed once per row
// asked about. The text holds no '%', so it splices into a fmt format string.
// PIN: TestStepNodeSQL_AgreesWithStepNode
func StepNodeSQL(o, i string) string {
	return fmt.Sprintf(`(CASE
		WHEN (%[2]s) IS NULL OR (%[2]s) < 0 THEN ''
		WHEN left(COALESCE(%[1]s.steps_json, ''), 1) = '[' AND jsonb_array_length(%[1]s.steps_json::jsonb) > 0
		THEN COALESCE(NULLIF(%[1]s.steps_json::jsonb->(%[2]s)->>'node', ''), %[1]s.steps_json::jsonb->(%[2]s)->>'group', '')
		WHEN (%[2]s) = 0 THEN COALESCE(%[3]s, '')
		WHEN (%[2]s) = 1 THEN COALESCE(%[1]s.delivery_node, '')
		ELSE '' END)`, o, i, SourceNodeSQL(o))
}
