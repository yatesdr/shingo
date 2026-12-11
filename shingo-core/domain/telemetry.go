package domain

import (
	"encoding/json"
	"strings"
	"time"

	"shingo/protocol"
)

// TelemetryEvent records a single state transition during a mission, with a
// robot position snapshot at that moment. It is persisted by store/telemetry,
// which re-exports it as telemetry.Event; it lives here so handlers building
// mission-detail responses need not import the store.
type TelemetryEvent struct {
	ID            int64     `json:"id"`
	OrderID       int64     `json:"order_id"`
	VendorOrderID string    `json:"vendor_order_id"`
	OldState      string    `json:"old_state"`
	NewState      string    `json:"new_state"`
	RobotID       string    `json:"robot_id"`
	RobotX        *float64  `json:"robot_x,omitempty"`
	RobotY        *float64  `json:"robot_y,omitempty"`
	RobotAngle    *float64  `json:"robot_angle,omitempty"`
	RobotBattery  *float64  `json:"robot_battery,omitempty"`
	RDSStation    string    `json:"rds_station"`
	BlocksJSON    string    `json:"blocks_json"`
	ErrorsJSON    string    `json:"errors_json"`
	Detail        string    `json:"detail"`
	CreatedAt     time.Time `json:"created_at"`
}

// TelemetryMission is a mission's summary row, written when its order reaches
// a terminal state, with vendor and Core durations and the serialised block,
// error, warning, notice and robot-alarm snapshots for later inspection.
// store/telemetry re-exports it as telemetry.Mission.
type TelemetryMission struct {
	ID               int64              `json:"id"`
	OrderID          int64              `json:"order_id"`
	VendorOrderID    string             `json:"vendor_order_id"`
	RobotID          string             `json:"robot_id"`
	StationUID       string             `json:"station_uid"`
	RequestedBy      string             `json:"requested_by,omitempty"` // the order's Core actor; see domain.Order
	OrderType        protocol.OrderType `json:"order_type"`
	SourceNode       string             `json:"source_node"`
	DeliveryNode     string             `json:"delivery_node"`
	TerminalState    string             `json:"terminal_state"`
	VendorCreated    *time.Time         `json:"vendor_created,omitempty"`
	VendorCompleted  *time.Time         `json:"vendor_completed,omitempty"`
	CoreCreated      *time.Time         `json:"core_created,omitempty"`
	CoreCompleted    *time.Time         `json:"core_completed,omitempty"`
	DurationMS       int64              `json:"duration_ms"`
	VendorDurationMS int64              `json:"vendor_duration_ms"`
	BlocksJSON       string             `json:"blocks_json"`
	ErrorsJSON       string             `json:"errors_json"`
	WarningsJSON     string             `json:"warnings_json"`
	NoticesJSON      string             `json:"notices_json"`
	RobotAlarmsJSON  string             `json:"robot_alarms_json"`
	CreatedAt        time.Time          `json:"created_at"`
}

// TelemetryFilter is the query for mission-telemetry lookups. Handlers parse
// HTTP query parameters into one and pass it through the service layer, so it
// is the contract between handler and service, not a persistence detail.
// store/telemetry re-exports it as telemetry.Filter.
type TelemetryFilter struct {
	StationID string
	RobotID   string
	State     string
	Since     *time.Time
	Until     *time.Time
	Limit     int
	Offset    int
}

// TelemetryStats is the legacy aggregate over a (typically) date-bounded set
// of TelemetryMission rows, served by /api/missions/stats. store/telemetry
// re-exports it as telemetry.Stats.
type TelemetryStats struct {
	TotalMissions int64   `json:"total_missions"`
	Completed     int64   `json:"completed"`
	Failed        int64   `json:"failed"`
	Cancelled     int64   `json:"cancelled"`
	AvgDurationMS int64   `json:"avg_duration_ms"`
	P50DurationMS int64   `json:"p50_duration_ms"`
	P95DurationMS int64   `json:"p95_duration_ms"`
	SuccessRate   float64 `json:"success_rate"`
}

// TelemetryStatsV2 is the mission-stats shape /api/missions/stats/v2 serves to
// the overview dashboard. A deliberate cancel or a never-needed skip is not a
// fulfillment failure, so neither is in the success rate's denominator:
//
//	success_rate = Confirmed / (Confirmed + Failed) * 100
//
// Counts come from the orders table, every terminal order including failures
// that never became a mission (store/telemetry/order_outcome.go); durations
// come from mission_telemetry, since only a mission has an execution interval.
type TelemetryStatsV2 struct {
	Total     int64 `json:"total"`     // all terminal orders in the window
	Confirmed int64 `json:"confirmed"` // orders.status='confirmed'
	Failed    int64 `json:"failed"`    // orders.status='failed' (incl. pre-dispatch + system stops)
	Cancelled int64 `json:"cancelled"` // all cancels (shingo + rds + unclassified)
	// The three below split Cancelled by origin (ClassifyCancelOrigin) and sum
	// to it; the Cancelled tile shows them, so a fleet-stop wedge is visible.
	CancelledShingo   int64   `json:"cancelled_shingo"`   // "cancelled by …" / "aborted by …"
	CancelledRDS      int64   `json:"cancelled_rds"`      // "fleet order stopped" (vendor-side)
	UnclassifiedStops int64   `json:"unclassified_stops"` // cancel detail matched no pattern
	Skipped           int64   `json:"skipped"`            // excluded from everything; reported for visibility
	SuccessRate       float64 `json:"success_rate"`       // Confirmed/(Confirmed+Failed)*100, 0 when denom 0
	// AvgExecutionMS is assignment→terminal (what the robot spent);
	// AvgDurationMS is created→terminal (lead time, the wait included). The
	// Avg Duration tile headlines execution and shows lead time beneath it.
	AvgExecutionMS int64 `json:"avg_execution_ms"`
	AvgDurationMS  int64 `json:"avg_duration_ms"`
	P50DurationMS  int64 `json:"p50_duration_ms"`
	P95DurationMS  int64 `json:"p95_duration_ms"`
}

// TelemetryBucket is one time bucket of mission metrics for the trend charts.
// One fetch returns every metric per bucket, for the throughput, success-rate,
// duration and cancellation charts and the hero sparklines. The counts and
// SuccessRate come from the orders table, as TelemetryStatsV2's do, so a
// bucket's success rate has the hero's definition; P50/P95 come from
// mission_telemetry, and telemetry.GetTimeseries merges the two by bucket.
type TelemetryBucket struct {
	BucketStart   time.Time `json:"bucket_start"`
	Total         int64     `json:"total"`
	Confirmed     int64     `json:"confirmed"`
	Failed        int64     `json:"failed"`
	Cancelled     int64     `json:"cancelled"`
	SuccessRate   float64   `json:"success_rate"`
	P50DurationMS int64     `json:"p50_ms"`
	P95DurationMS int64     `json:"p95_ms"`
}

// TelemetryBreakdownRow is one grouped slice of missions (by robot or route)
// for the breakdown panels: a label, its mission count and average duration.
type TelemetryBreakdownRow struct {
	Label         string `json:"label"`
	Count         int64  `json:"count"`
	AvgDurationMS int64  `json:"avg_duration_ms"`

	// RouteIndex is the median over this robot's missions of (mission duration
	// ÷ the median duration of that mission's route): 1.0 runs its routes in
	// their normal time, 1.3 takes 30% longer. Indexing measures the robot, not
	// the routes RDS gave it. It is nil, never 0, for a robot whose missions all
	// ran on routes below RouteIndexMinRouteSamples; missions.js prints a dash
	// and says why.
	RouteIndex *float64 `json:"route_index"`

	// IndexSamples is how many of the row's missions ran on a route that
	// cleared the route-sample floor, 0 when RouteIndex is nil. It is shown
	// beside the index: a median of ratios over four missions is a weaker claim
	// than one over four hundred.
	IndexSamples int64 `json:"index_samples"`
}

// TelemetryRouteIndex is the per-robot route index and its sample count, keyed
// by robot outside this struct.
type TelemetryRouteIndex struct {
	Index   float64
	Samples int64
}

// DwellPair names one order_history state transition to measure. Exported so
// callers can ask for a pair outside the standard set without a new query.
type DwellPair struct {
	// Key is the stable name the UI and any consumer keys on. From/To are the
	// order_history statuses; changing them changes what the key means, so
	// treat the triple as one unit.
	Key string `json:"key"`
	// From is a set, because a span can open on either of two rungs; a
	// single-status pair carries a one-element slice.
	From []string `json:"from"`
	To   string   `json:"to"`
	// FromEarliest anchors the span at the first from-row an order has rather
	// than its last. False, the default, spans MAX(from) to MAX(to).
	FromEarliest bool `json:"from_earliest,omitempty"`
}

// AcquiringEntryStatuses is the from-set of "how long did this order wait
// before a robot was committed to it": the rungs an order stands on while it
// is still in Core's hands. The wait starts at birth: every order is born
// pending, and one its first hand takes goes pending → dispatched with no
// queued row, so a from-set of queued alone would drop it from
// time_to_dispatch and from AvgL1QueueSeconds, which sets reorder points
// (PIN: TestQueueWaitMetrics_CountAnOrderThatNeverQueued). The dwell pair and
// the lead-time helper both read this one spelling (PIN:
// TestAcquiringEntrySeamIsSpelledOnce).
func AcquiringEntryStatuses() []string { return []string{"pending", "queued"} }

// DwellStat is the p50/p95 of one DwellPair over a window, in seconds. A
// renderer should show Count beside the percentiles, and say so rather than
// draw a chart when Count is small: a p95 over four samples is noise.
type DwellStat struct {
	DwellPair
	P50Seconds float64 `json:"p50_seconds"`
	P95Seconds float64 `json:"p95_seconds"`
	Count      int64   `json:"count"`
}

// FlowDwellPairs is the standard per-state dwell set: where an order's time
// goes between being asked for and being confirmed. staged has two exits
// (staged→in_transit when the wait is released, staged→delivered when the
// staged leg is the last), answering different questions, so both are measured.
//
// time_to_dispatch ends at dispatched, the fleet call made, which every order
// that reaches a robot writes (no adapter reports acknowledged). It runs from
// the first acquiring row to the last dispatched, so a fleet-refused order
// that parks again counts the whole outage as its wait.
func FlowDwellPairs() []DwellPair {
	return []DwellPair{
		// The first acquiring row, not the last queued one: a wait in the line
		// starts when the order joined it (AcquiringEntryStatuses).
		{Key: "time_to_dispatch", From: AcquiringEntryStatuses(), To: "dispatched", FromEarliest: true},
		{Key: "transit", From: []string{"in_transit"}, To: "delivered"},
		{Key: "staged_release", From: []string{"staged"}, To: "in_transit"},
		{Key: "staged_delivery", From: []string{"staged"}, To: "delivered"},
		{Key: "operator_fill", From: []string{"delivered"}, To: "confirmed"},
	}
}

// Termination outcome buckets returned by ClassifyTermination.
const (
	OutcomeConfirmed = "confirmed"
	OutcomeFailed    = "failed"
	OutcomeCancelled = "cancelled"
	OutcomeSkipped   = "skipped"
	OutcomeOther     = "other"
)

// FailureReason is one row of the failure Pareto: a categorical reason, its
// count, and a few sample order IDs for the hover drill.
type FailureReason struct {
	Reason         string  `json:"reason"`
	Count          int64   `json:"count"`
	SampleOrderIDs []int64 `json:"sample_order_ids"`
}

// The failure-Pareto categories: stable display strings the Pareto groups on.
const (
	FailEmergency   = "Emergency stop"
	FailMotor       = "Motor fault"    // 5213x GVDD/FET/VDD motor faults
	FailBattery     = "Battery"        // 524xx/525xx connect/disconnect/low/temp
	FailHardware    = "Hardware fault" // PGV/fork-encoder/fork-pick — mechanical, distinct from blocked
	FailComms       = "Comms"          // laser data invalid / network
	FailPathPlan    = "Path planning"  // path-plan / charger faults
	FailBlocked     = "Robot blocked"  // out-of-path / slipping / skid
	FailSourceEmpty = "Source bin empty"
	FailManifest    = "Manifest mismatch"
	FailTimeout     = "Timeout"
	FailVendor      = "Vendor error"
	FailOther       = "Other"
)

// seerErr is one entry of mission_telemetry.errors_json, and seerBlock one of
// blocks_json. The classifier reads parsed codes and descs, never the raw text,
// where a field name such as block_id reads as a category (PIN:
// TestPrimaryFailureReason).
type seerErr struct {
	Code int    `json:"code"`
	Desc string `json:"desc"`
}

type seerBlock struct {
	State    string `json:"state"`
	BlockID  string `json:"block_id"`
	Location string `json:"location"`
}

// seerRobotAlarm is one entry of mission_telemetry.robot_alarms_json: the
// robot's active alarms (5xxxx codes), snapshotted from its cached status when
// the mission's order reaches a terminal state. severity is
// fatal|error|warning|notice.
type seerRobotAlarm struct {
	Code     int    `json:"code"`
	Severity string `json:"severity"`
	Desc     string `json:"desc"`
}

// PrimaryFailureReason classifies a failed mission into one failure-Pareto
// category. The robot's alarm snapshot decides first (robotAlarmCategory);
// else the highest-ranked category (failRank) among errors_json's codes
// (seerCodeCategory) and descs (descCategory); else the failed blocks'
// locations. Vendor content with no category is FailVendor, none is FailOther.
// The fleet's 60011 ("task failed. cannot replan!") is a vendor error; the
// richer why (a starved source, RDS down) is in order_history.detail.
func PrimaryFailureReason(robotAlarmsJSON, blocksJSON, errorsJSON string) string {
	// The robot's own alarm snapshot carries the hardware fault (5xxxx) that
	// errors_json's fleet codes lack: the most severe alarm decides.
	if cat := robotAlarmCategory(robotAlarmsJSON); cat != "" {
		return cat
	}
	best := ""
	var errs []seerErr
	if parseJSONArray(errorsJSON, &errs) {
		for _, e := range errs {
			if cat, ok := seerCodeCategory(e.Code); ok {
				best = higherFailPriority(best, cat)
			}
			if cat := descCategory(e.Desc); cat != "" {
				best = higherFailPriority(best, cat)
			}
		}
	}
	// Blocks carry the failing leg; its desc/location occasionally names a
	// category, but usually only "where" (a node name), not "why". Use it only
	// to refine when errors gave nothing.
	if best == "" {
		var blocks []seerBlock
		if parseJSONArray(blocksJSON, &blocks) {
			for _, b := range blocks {
				if !strings.EqualFold(b.State, "FAILED") {
					continue
				}
				if cat := descCategory(b.Location); cat != "" {
					best = higherFailPriority(best, cat)
				}
			}
		}
	}
	if best != "" {
		return best
	}
	// Vendor content with no category signal → Vendor error; empty → Other.
	if jsonArrayHasContent(errorsJSON) || jsonArrayHasContent(blocksJSON) {
		return FailVendor
	}
	return FailOther
}

// seerCodeCategory maps a SEER code to a category: the robot-level 5xxxx
// alarms from SEER's alarm-code list and the fleet's 6xxxx range. A robot
// alarm's desc is also read by descCategory; this map covers the codes whose
// desc carries no category keyword, notably the fleet's. Extend it as new
// codes are observed.
func seerCodeCategory(code int) (string, bool) {
	// Specific codes take precedence over the ranges below.
	switch code {
	case 52200, 52201, 52313, 52718: // out-of-path / slipping / skid stop
		return FailBlocked, true
	case 52127, 52138: // PGV connection / fork encoder
		return FailHardware, true
	case 52116: // network
		return FailComms, true
	case 52716, 52717: // charger issues
		return FailPathPlan, true
	case 52503: // battery temperature
		return FailBattery, true
	}
	switch {
	case code >= 52130 && code <= 52139: // 5213x motor faults (GVDD/FET/VDD)
		return FailMotor, true
	case code >= 52160 && code <= 52169: // 5216x fork pick errors
		return FailHardware, true
	case code >= 52400 && code <= 52599: // 524xx/525xx battery connect/disconnect/low
		return FailBattery, true
	case code >= 52700 && code <= 52709: // 5270x path planning (52702 path plan failed)
		return FailPathPlan, true
	case code >= 52100 && code <= 52109: // 5210x laser data invalid
		return FailComms, true
	case (code >= 52000 && code <= 52099) || (code >= 55000 && code <= 55009): // e-stop range
		return FailEmergency, true
	case code >= 60000 && code < 70000:
		// Fleet-orchestration range (e.g. 60011 "task failed. cannot replan!").
		// No finer signal in errors_json — the real reason is in
		// order_history.detail. Honest bucket: vendor error.
		return FailVendor, true
	}
	return "", false
}

// robotAlarmCategory picks the most severe mappable alarm from a
// robot_alarms_json snapshot and returns its category, or "" when there is
// none. Severity order: fatal > error > warning > notice.
func robotAlarmCategory(robotAlarmsJSON string) string {
	var alarms []seerRobotAlarm
	if !parseJSONArray(robotAlarmsJSON, &alarms) {
		return ""
	}
	best, bestSev := "", -1
	for _, a := range alarms {
		cat, ok := seerCodeCategory(a.Code)
		if !ok {
			continue
		}
		if sev := alarmSeverityRank(a.Severity); sev > bestSev {
			bestSev, best = sev, cat
		}
	}
	return best
}

func alarmSeverityRank(s string) int {
	switch strings.ToLower(s) {
	case "fatal":
		return 3
	case "error":
		return 2
	case "warning":
		return 1
	default: // notice / unknown
		return 0
	}
}

// descCategory matches category keywords against a parsed desc or location
// string, never raw JSON. The vocabulary follows SEER's alarm descriptions
// (obstacle, blocked, emergency stop, timeout).
func descCategory(s string) string {
	d := strings.ToLower(s)
	switch {
	case strings.Contains(d, "emergency") || strings.Contains(d, "e-stop") || strings.Contains(d, "estop"):
		return FailEmergency
	case strings.Contains(d, "blocked") || strings.Contains(d, "obstacle"):
		return FailBlocked
	case strings.Contains(d, "no bin") || strings.Contains(d, "no unclaimed") ||
		strings.Contains(d, "no available bin") || strings.Contains(d, "starv") ||
		strings.Contains(d, "empty payload") || strings.Contains(d, "source bin"):
		return FailSourceEmpty
	case strings.Contains(d, "manifest") || strings.Contains(d, "mismatch"):
		return FailManifest
	case strings.Contains(d, "timeout") || strings.Contains(d, "timed out"):
		return FailTimeout
	}
	return ""
}

// failRank orders the categories when more than one signal is present.
// Robot-hardware faults rank just below emergency and above the material-flow
// categories: a motor, battery or comms fault is a more definitive root cause
// than "blocked".
var failRank = map[string]int{
	FailEmergency: 12, FailMotor: 11, FailBattery: 10, FailHardware: 9,
	FailComms: 8, FailPathPlan: 7, FailBlocked: 6, FailSourceEmpty: 5,
	FailManifest: 4, FailTimeout: 3, FailVendor: 2, FailOther: 0,
}

// higherFailPriority returns whichever category ranks higher in failRank; the
// empty string ranks below everything.
func higherFailPriority(a, b string) string {
	if a == "" {
		return b
	}
	if failRank[b] > failRank[a] {
		return b
	}
	return a
}

// parseJSONArray unmarshals a JSON array string into v, returning false for
// empty/null/invalid input.
func parseJSONArray(s string, v any) bool {
	t := strings.TrimSpace(s)
	if t == "" || t == "null" || t == "[]" {
		return false
	}
	return json.Unmarshal([]byte(t), v) == nil
}

// jsonArrayHasContent reports whether a serialized JSON array string carries
// any entries (i.e. not "", "[]", or whitespace/null).
func jsonArrayHasContent(j string) bool {
	t := strings.TrimSpace(j)
	return t != "" && t != "[]" && t != "null"
}

// ClassifyTermination maps a mission's terminal_state, with the detail of its
// terminal order_history transition, to a coarse outcome for the v2 success
// rate. FINISHED/delivered/confirmed → confirmed; FAILED → failed; SKIPPED →
// skipped; anything unknown → other. STOPPED/cancelled is decided by its detail
// (classifyCancelByDetail), defaulting to cancelled so an unknown detail does
// not inflate the failure rate.
func ClassifyTermination(terminalState, detail string) string {
	switch strings.ToLower(strings.TrimSpace(terminalState)) {
	case "finished", "delivered", "confirmed":
		return OutcomeConfirmed
	case "failed":
		return OutcomeFailed
	case "skipped":
		return OutcomeSkipped
	case "stopped", "cancelled", "canceled":
		return classifyCancelByDetail(detail)
	default:
		return OutcomeOther
	}
}

// classifyCancelByDetail is the fallback for a cancel with no code. A cancel
// is ambiguous (an operator cancel and a grace-timeout abandon are both
// cancelled), and rows written before order_history.code (migration 55) carry
// no other signal. A coded row should be classified by ClassifyTermCode; this
// prose match stays only because deleting it would reclassify existing rows.
// A fleet stop is a cancel, actor-attributed words are a cancel, then
// grace/timeout/structural/abandon is a failure; anything else is a cancel.
func classifyCancelByDetail(detail string) string {
	// A fleet stop stays a cancel whatever the fleet's words after the prefix
	// say: an RDS "timeout" must not move it into the failure rate.
	if IsFleetStopDetail(detail) {
		return OutcomeCancelled
	}
	d := strings.ToLower(detail)
	// Actor-attributed cancels are deliberate, even when the detail also
	// mentions a failure word: attribution wins.
	if strings.Contains(d, "cancelled by") || strings.Contains(d, "canceled by") ||
		strings.Contains(d, "aborted by") {
		return OutcomeCancelled
	}
	if strings.Contains(d, "grace") || strings.Contains(d, "timeout") ||
		strings.Contains(d, "structural") || strings.Contains(d, "abandon") {
		return OutcomeFailed
	}
	return OutcomeCancelled
}

// ClassifyTermCode maps a typed protocol.TermCode to an outcome bucket. It
// returns false for the empty code, which a pre-migration row and an uncoded
// transition both carry; callers then fall back to ClassifyTermination on the
// status and detail.
func ClassifyTermCode(status protocol.Status, code protocol.TermCode) (string, bool) {
	if code == "" {
		return "", false
	}
	switch code {
	case protocol.TermOperatorCancelled, protocol.TermNotNeeded, protocol.TermPeerTerminal, protocol.TermAbandoned:
		// Deliberate or unnecessary, not failures. TermPeerTerminal is a leg
		// unwound with its sibling (one dead swap is not two failures);
		// TermAbandoned is the Edge's idle send-back, the design working.
		// Uncoded "abandoned:" rows still read failed by their prose
		// (classifyCancelByDetail).
		if status == protocol.StatusSkipped {
			return OutcomeSkipped, true
		}
		return OutcomeCancelled, true
	default:
		// Everything else in the vocabulary is a thing that went wrong:
		// no_source_bin, grace_timeout, structural, claim_failed, and the rest.
		return OutcomeFailed, true
	}
}

// SystemStopReason derives a failure reason from a terminal order_history
// detail, for a system-initiated stop (grace timeout, abandon, structural
// fault) with no alarm, block or error signal, where PrimaryFailureReason
// falls through to FailOther. It returns "" for a detail naming no known
// category, so callers keep Other. The keywords are classifyCancelByDetail's;
// "grace" is checked before "timeout", the more specific bucket first.
func SystemStopReason(detail string) string {
	d := strings.ToLower(detail)
	switch {
	case strings.Contains(d, "grace"):
		return "Grace timeout"
	case strings.Contains(d, "abandon"):
		return "Abandoned"
	case strings.Contains(d, "structural"):
		return "Structural fault"
	case strings.Contains(d, "timeout"):
		return "Timeout"
	default:
		return ""
	}
}

// FleetStopDetail opens the reason Core writes when the fleet stops an order
// Core did not ask it to stop (engine's fleetStopReason). The fleet's code and
// text follow it ("fleet order stopped — RDS error 60009: Cannot find path to
// new block target [PLN_05]"), so the classifiers key on the prefix: what
// follows is vendor prose, never read for attribution or failure words. Older
// rows are the bare prefix.
const FleetStopDetail = "fleet order stopped"

// IsFleetStopDetail reports whether a terminal detail is a fleet stop's. Both
// cancel classifiers read it, so the sentence and its readers agree (PIN:
// TestFleetStopReason_StaysRDSOrigin, TestClassifyCancelOrigin).
func IsFleetStopDetail(detail string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(detail)), FleetStopDetail)
}

// The cancel-origin buckets of the v2 stats split, meaningful only for rows
// ClassifyTermination placed in the cancelled bucket.
const (
	CancelOriginShingo       = "shingo"       // a person via shingo ("cancelled by …" / "aborted by …"), or Core tearing down its own work
	CancelOriginRDS          = "rds"          // vendor-side stop, unattributed: "fleet order stopped"
	CancelOriginUnclassified = "unclassified" // detail matched no known pattern — surfaced so unknowns don't hide
)

// coreCancelPrefixes open the details Core writes when it cancels an order
// itself without a code, no person or fleet involved; each names its writer.
// A coded writer does not belong here: its code decides (cancelCodeOrigin).
// "coordinated swap " stays for rows written before swap_peer.go coded
// peer_terminal. A new uncoded Core cancel reason that starts with none of
// these lands in unclassified, the visible failure that bucket exists for:
// code it, or add its prefix here.
var coreCancelPrefixes = []string{
	"reshuffle dissolved:",                // dispatch.ReshuffleDissolveDetail / ReshuffleLegFailedDetail (compound.go)
	"reshuffle withdrawn:",                // reshuffleWithdrawnDetail (compound.go)
	"abandoned:",                          // a wait given up: Core's old stuck sweep (uncoded rows), the Edge's idle rule
	"coordinated swap ",                   // a swap leg unwound with its dead peer (dispatch/swap_peer.go), pre-code rows
	"retired: restore-blockers subsystem", // one-off retirement sweep (store/orders.go)
}

// cancelCodeOrigin is the origin of a coded cancel. The coded cancel writers
// set one of three: operator_cancelled (Dispatcher.HandleOrderCancel, the UI's
// engine CancelOrder, carried-bin recovery's supersede), peer_terminal
// (dispatch's swap_peer.go and clear_home.go) and abandoned
// (HandleOrderCancel for OrderCancel.Actor = protocol.CancelActorEdge, the
// Edge's idle send-back). Any other code stays unclassified, so a new coded
// writer is seen rather than guessed at (PIN:
// TestClassifyCancelOrigin_CodeDecides).
func cancelCodeOrigin(code protocol.TermCode) string {
	switch code {
	case protocol.TermOperatorCancelled, protocol.TermPeerTerminal, protocol.TermAbandoned:
		return CancelOriginShingo
	}
	return CancelOriginUnclassified
}

// ClassifyCancelOrigin splits a cancelled mission by origin. Fleet stops stay
// cancels, not failures, shown apart from shingo's own, and an unknown detail
// is counted unclassified rather than defaulted. A coded row is classified by
// its code (an Edge changeover cancel carries operator_cancelled and is
// shingo's whatever its prose says); the prose is read only for uncoded rows.
// Shingo's origin includes Core's own teardowns (coreCancelPrefixes).
func ClassifyCancelOrigin(code protocol.TermCode, detail string) string {
	if code != "" {
		return cancelCodeOrigin(code)
	}
	// Before the attribution words: the fleet's text after the prefix is the
	// vendor's, and "cancelled by …" inside it is not a person in shingo.
	if IsFleetStopDetail(detail) {
		return CancelOriginRDS
	}
	d := strings.ToLower(detail)
	switch {
	case strings.Contains(d, "cancelled by") || strings.Contains(d, "canceled by") ||
		strings.Contains(d, "aborted by"):
		return CancelOriginShingo
	case strings.Contains(d, "fleet order stopped"):
		return CancelOriginRDS
	}
	for _, p := range coreCancelPrefixes {
		if strings.HasPrefix(d, p) {
			return CancelOriginShingo
		}
	}
	return CancelOriginUnclassified
}
