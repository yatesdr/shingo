package telemetry

import (
	"database/sql"
	"fmt"

	"shingocore/domain"
)

// BreakdownRow is one grouped slice of missions for the breakdown panels
// (by robot, by route).
type BreakdownRow = domain.TelemetryBreakdownRow

// RouteIndex is one robot's route index and the sample count behind it.
type RouteIndex = domain.TelemetryRouteIndex

// routeExpr is the route label, and it is deliberately ONE expression used by
// both the by-route grouping and the route-index denominator. Two copies of it
// would be two definitions of "the same route", and the index divides one by a
// median taken over the other — a drift between them would not fail, it would
// quietly index each mission against a different route's median.
const routeExpr = `COALESCE(NULLIF(source_node,''),'?') || ' → ' || COALESCE(NULLIF(delivery_node,''),'?')`

// GetBreakdown returns the top-10 mission groups by count for the given
// dimension over the filter window. by is "robot" (group by
// robot_id) or "route" (group by source→delivery). The group expression is
// chosen from a fixed switch — never interpolated from user input.
func GetBreakdown(db *sql.DB, f Filter, by string) ([]BreakdownRow, error) {
	var groupExpr string
	switch by {
	case "route":
		groupExpr = routeExpr
	default: // "robot"
		groupExpr = "robot_id"
	}
	where, args := buildWhere(f)
	if by != "route" {
		// Skip rows with no robot attributed.
		if where == "" {
			where = " WHERE robot_id <> ''"
		} else {
			where += " AND robot_id <> ''"
		}
	}
	// duration_ms > 0 in the average, as in every duration query here: a clock
	// skew writes negative durations (the sim does on nearly every row), which
	// would drag the average to nonsense. Count stays unfiltered, so the bar
	// still shows real volume.
	q := fmt.Sprintf(`SELECT %s AS label, COUNT(*),
		COALESCE(AVG(duration_ms) FILTER (WHERE duration_ms > 0), 0)::BIGINT
		FROM mission_telemetry%s
		GROUP BY label ORDER BY COUNT(*) DESC LIMIT 10`, groupExpr, where)
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BreakdownRow
	for rows.Next() {
		var r BreakdownRow
		if err := rows.Scan(&r.Label, &r.Count, &r.AvgDurationMS); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRobotRouteIndex computes the route index per robot, and how many routes
// qualified as a denominator. RDS assigns the routes, so a robot's mean mission
// duration measures which routes it drew; each mission is indexed against its
// own route's median instead, so the number says "this robot runs its routes
// 1.3x longer than they normally take" (PIN: TestRouteIndex_ImmuneToRouteMix).
// The median of ratios, since durations are heavy-tailed and a mean lets one
// blocked trip decide. A route under minRouteSamples is excluded, not greyed: its
// "median" is partly the mission itself. qualifyingRoutes tells the caller
// whether any route cleared the floor (drop the column) or none of its robots
// ran one (an empty column). duration_ms > 0 throughout, as elsewhere here.
func GetRobotRouteIndex(db *sql.DB, f Filter, minRouteSamples int) (map[string]RouteIndex, int, error) {
	if minRouteSamples < 1 {
		// A floor below 1 is not a lenient setting, it is a broken one: n=1 makes
		// every mission its own median and every index exactly 1.0, which is a
		// column of 1.0s that looks like a finding. Config already falls back on
		// a non-positive value; this is the belt.
		minRouteSamples = 1
	}
	where, args := buildWhere(f)
	if where == "" {
		where = " WHERE robot_id <> '' AND duration_ms > 0"
	} else {
		where += " AND robot_id <> '' AND duration_ms > 0"
	}
	args = append(args, minRouteSamples)
	minArg := len(args)

	q := fmt.Sprintf(`
WITH m AS (
	SELECT robot_id, %s AS route, duration_ms
	FROM mission_telemetry%s
), r AS (
	SELECT route, COUNT(*) AS n,
	       percentile_cont(0.5) WITHIN GROUP (ORDER BY duration_ms) AS med
	FROM m GROUP BY route
), q AS (
	SELECT route, med FROM r WHERE n >= $%d AND med > 0
), idx AS (
	SELECT m.robot_id, m.duration_ms::float8 / q.med AS ratio
	FROM m JOIN q ON q.route = m.route
)
SELECT robot_id, COUNT(*) AS n,
       percentile_cont(0.5) WITHIN GROUP (ORDER BY ratio) AS idx,
       (SELECT COUNT(*) FROM q) AS qualifying_routes
FROM idx GROUP BY robot_id`, routeExpr, where, minArg)

	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("robot route index: %w", err)
	}
	defer rows.Close()

	out := map[string]RouteIndex{}
	qualifying := 0
	for rows.Next() {
		var robot string
		var n int64
		var idx float64
		var qr int
		if err := rows.Scan(&robot, &n, &idx, &qr); err != nil {
			return nil, 0, fmt.Errorf("scan robot route index: %w", err)
		}
		qualifying = qr
		out[robot] = RouteIndex{Index: idx, Samples: n}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("robot route index rows: %w", err)
	}

	// Zero rows says no robot ran a qualifying route, not whether any route
	// qualified: ask separately, since the two states get different UI (drop
	// the column, or show it empty). PIN: TestRouteIndex_NoRouteQualifies
	if len(out) == 0 {
		if err := db.QueryRow(fmt.Sprintf(`
WITH m AS (SELECT %s AS route, duration_ms FROM mission_telemetry%s)
SELECT COUNT(*) FROM (
	SELECT route FROM m GROUP BY route
	HAVING COUNT(*) >= $%d AND percentile_cont(0.5) WITHIN GROUP (ORDER BY duration_ms) > 0
) x`, routeExpr, where, minArg), args...).Scan(&qualifying); err != nil {
			return nil, 0, fmt.Errorf("qualifying route count: %w", err)
		}
	}
	return out, qualifying, nil
}
