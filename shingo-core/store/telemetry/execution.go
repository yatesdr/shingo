package telemetry

import "fmt"

// Execution time, as opposed to lead time. mission_telemetry.duration_ms is lead
// time: order created to terminal, queueing included. Execution time is
// assignment to completion, both read from order_history (LifecycleService's
// canonical statuses, on one clock), not mission_events, whose new_state holds
// raw vendor states. Assignment is the first acknowledged/in_transit row (the
// queue and the vendor handoff, 'dispatched', excluded); completion is the first
// terminal-ish row, 'delivered' for a confirmed mission, so the operator's
// confirm wait is excluded. assignmentExpr and completionExpr read them as
// correlated subqueries over order_history (indexed by order_id).

// assignmentStatesSQL / completionStatesSQL are the order_history.status sets
// bounding robot execution. Kept as SQL literals so the persistence layer takes
// no protocol import; order_history stores lowercase canonical values.
const (
	assignmentStatesSQL = `'acknowledged','in_transit'`
	completionStatesSQL = `'delivered','confirmed','failed','cancelled','skipped'`
)

// assignmentExpr returns the SQL correlated subquery for a mission's execution
// start — MIN(created_at) over its acknowledged/in_transit transitions in
// order_history. NULL when the mission never reached a robot (e.g. failed in
// Core's planning space). alias is the mission_telemetry table alias in the
// surrounding query.
func assignmentExpr(alias string) string {
	return fmt.Sprintf(`(SELECT MIN(oh.created_at) FROM order_history oh
		WHERE oh.order_id = %s.order_id AND oh.status IN (`+assignmentStatesSQL+`))`, alias)
}

// completionExpr returns the SQL correlated subquery for a mission's execution
// end — MIN(created_at) over its terminal-ish transitions in order_history
// (delivered wins over confirmed for a confirmed mission). NULL when none
// recorded. alias is the mission_telemetry table alias.
func completionExpr(alias string) string {
	return fmt.Sprintf(`(SELECT MIN(oh.created_at) FROM order_history oh
		WHERE oh.order_id = %s.order_id AND oh.status IN (`+completionStatesSQL+`))`, alias)
}

// faultedDwellMSExpr returns SQL for the total time a mission spent `faulted`,
// in milliseconds: over each faulted transition, the gap to the next status (a
// mission still faulted at its terminal counts up to that terminal row). It is
// subtracted from execution time for the Overview's run time (the average tile,
// the P50/P95 trend, their drill): run time measures the work, and a mission
// that sat faulted, then recovered or was finished by hand, has its assignment
// long before its completion. Fleet busy time (fleet.go) keeps faulted time in:
// a faulted robot is still on its order.
func faultedDwellMSExpr(alias string) string {
	return fmt.Sprintf(`COALESCE((
		SELECT SUM(EXTRACT(EPOCH FROM (h.next_at - h.created_at))) * 1000
		FROM (
			SELECT oh.created_at, oh.status,
			       LEAD(oh.created_at) OVER (ORDER BY oh.created_at, oh.id) AS next_at
			FROM order_history oh WHERE oh.order_id = %s.order_id
		) h
		WHERE h.status = 'faulted' AND h.next_at IS NOT NULL
	), 0)`, alias)
}

// executionMSExpr returns SQL for execution time in milliseconds for one
// mission: completion − assignment (both from order_history) MINUS the time
// the mission spent faulted. NULL when the mission has no assignment (never
// executed); aggregate callers COALESCE/AVG (NULLs skipped) or filter `> 0`.
// alias is the mission_telemetry table alias.
//
// Floored at 0: execution time is never negative, and a mission whose faulted
// dwell exceeds its span is a data problem, not a robot that worked backwards.
func executionMSExpr(alias string) string {
	return fmt.Sprintf(`GREATEST(EXTRACT(EPOCH FROM (%s - %s)) * 1000 - %s, 0)`,
		completionExpr(alias), assignmentExpr(alias), faultedDwellMSExpr(alias))
}
