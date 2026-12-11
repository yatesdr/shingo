package service

import (
	"time"

	"shingocore/domain"
	"shingocore/store"
	"shingocore/store/orders"
	"shingocore/store/telemetry"
)

// MissionService centralizes mission telemetry and statistics queries, so
// handlers call it rather than *store.DB.
type MissionService struct {
	db *store.DB
}

func NewMissionService(db *store.DB) *MissionService {
	return &MissionService{db: db}
}

// Stats returns summary counters across missions matching the filter.
func (s *MissionService) Stats(f telemetry.Filter) (*telemetry.Stats, error) {
	return s.db.GetMissionStats(f)
}

// StatsV2 returns the corrected dashboard mission stats:
// success_rate = Confirmed/(Confirmed+Failed), cancelled + skipped excluded,
// system stops counted as failures.
func (s *MissionService) StatsV2(f telemetry.Filter) (*telemetry.StatsV2, error) {
	return s.db.GetMissionStatsV2(f)
}

// Timeseries returns mission metrics bucketed by hour or day for the trend
// charts.
func (s *MissionService) Timeseries(f telemetry.Filter, bucket string, loc *time.Location) ([]telemetry.Bucket, error) {
	return s.db.GetMissionTimeseries(f, bucket, loc)
}

// RobotMissionAggs returns per-robot mission count and busy time over the
// window for the Robot Fleet section's utilization bars. Busy time includes
// open orders a robot is on, up to now.
func (s *MissionService) RobotMissionAggs(f telemetry.Filter, now time.Time) ([]telemetry.RobotMissionAgg, error) {
	return s.db.GetRobotMissionAggs(f, now)
}

// HourlyConcurrency returns one fleet-concurrency point per hour of the plant
// day [dayStart, dayEnd) for the Fleet Load chart's single-day (Today) view.
func (s *MissionService) HourlyConcurrency(dayStart, dayEnd, now time.Time, stationID string) ([]telemetry.HourConcurrency, error) {
	return s.db.GetHourlyConcurrency(dayStart, dayEnd, now, stationID)
}

// DailyConcurrency returns per-day peak/avg fleet concurrency over [since,
// until] for the Fleet Load chart's multi-day (7d/30d) view, in
// plant days of the IANA zone tz.
func (s *MissionService) DailyConcurrency(since, until, now time.Time, tz, stationID string) ([]telemetry.DayConcurrency, error) {
	return s.db.GetDailyConcurrency(since, until, now, tz, stationID)
}

// OrderScope narrows a DwellStats or FaultStats read to some orders. It is
// the store's type, re-exported so www handlers name it through the service
// and never import the store package.
type OrderScope = orders.OrderScope

// DwellStats returns p50/p95/count for each requested order_history
// transition over [start, end], the per-state dwell the missions page needs:
// time-to-dispatch, transit, staged dwell, operator fill. It reads
// order_history, not mission_telemetry, which is written only on a vendor
// terminal, so a skip and most cancels never have a row. Pass nil pairs for
// the standard set; an empty scope field means "all".
func (s *MissionService) DwellStats(pairs []domain.DwellPair, scope OrderScope, start, end time.Time) ([]domain.DwellStat, error) {
	if len(pairs) == 0 {
		pairs = domain.FlowDwellPairs()
	}
	return orders.DwellStatsScoped(s.db.DB, pairs, scope,
		orders.LeadTimeRange{Start: start, End: end})
}

// FaultStats returns the /missions Faults card over [start, end]. Not
// DwellStats pairs: DwellStats measures an order's outermost faulted→X span,
// so an order that faulted twice would land in two buckets; the card pairs
// each faulted row with what followed it, a LEAD window (orders.GetFaultStats).
// noticeAfter is the config threshold, passed in so the card and every other
// fault surface use one number. scope narrows it to one station's and/or one
// robot's orders ("" means all).
func (s *MissionService) FaultStats(scope OrderScope, start, end time.Time, noticeAfter time.Duration, loc *time.Location) (*orders.FaultStats, error) {
	return orders.GetFaultStatsScoped(s.db.DB, orders.LeadTimeRange{Start: start, End: end}, scope, noticeAfter, loc)
}

// Breakdown returns the top-10 mission groups by robot or route.
func (s *MissionService) Breakdown(f telemetry.Filter, by string) ([]telemetry.BreakdownRow, error) {
	return s.db.GetMissionBreakdown(f, by)
}

// BreakdownByRobot returns the by-robot breakdown with the route index
// attached, and reports whether any route cleared minRouteSamples: "no route
// had enough missions to be a denominator" (the column drops) and "this robot
// ran on none of the routes that did" (one cell dashes) are different facts,
// and neither can be inferred from a nil index.
func (s *MissionService) BreakdownByRobot(f telemetry.Filter, minRouteSamples int) ([]telemetry.BreakdownRow, bool, error) {
	rows, err := s.db.GetMissionBreakdown(f, "robot")
	if err != nil {
		return nil, false, err
	}
	idx, qualifyingRoutes, err := s.db.GetRobotRouteIndex(f, minRouteSamples)
	if err != nil {
		return nil, false, err
	}
	for i := range rows {
		if ri, ok := idx[rows[i].Label]; ok {
			v := ri.Index
			rows[i].RouteIndex = &v
			rows[i].IndexSamples = ri.Samples
		}
		// else: RouteIndex stays nil. Not zero — see the field's comment.
	}
	return rows, qualifyingRoutes > 0, nil
}

// Failures returns the classified failure-reason Pareto.
func (s *MissionService) Failures(f telemetry.Filter) ([]telemetry.FailureReason, error) {
	return s.db.GetMissionFailures(f)
}

// Telemetry returns the latest telemetry snapshot for a single
// mission (keyed by order ID).
func (s *MissionService) Telemetry(orderID int64) (*telemetry.Mission, error) {
	return s.db.GetMissionTelemetry(orderID)
}

// ListEvents returns the event timeline for a single mission.
func (s *MissionService) ListEvents(orderID int64) ([]*telemetry.Event, error) {
	return s.db.ListMissionEvents(orderID)
}

// List returns the Missions list for the filter — finished missions and the
// orders still in flight — along with a total row count (for pagination).
func (s *MissionService) List(f telemetry.Filter) ([]*telemetry.ListRow, int, error) {
	return s.db.ListMissions(f)
}
