package domain

import (
	"testing"

	"shingo/protocol"
)

// TestClassifyTermination pins the v2 success-rate classifier: confirmed
// states, hard failures, skipped, and the ambiguous STOPPED/cancelled split
// (operator cancel against system stop).
func TestClassifyTermination(t *testing.T) {
	cases := []struct {
		state  string
		detail string
		want   string
	}{
		// Confirmed family.
		{"FINISHED", "", OutcomeConfirmed},
		{"delivered", "", OutcomeConfirmed},
		{"confirmed", "", OutcomeConfirmed},
		{"finished", "anything", OutcomeConfirmed}, // case-insensitive

		// Hard failures.
		{"FAILED", "robot blocked", OutcomeFailed},
		{"failed", "", OutcomeFailed},

		// Skipped is excluded from everything but still classified.
		{"SKIPPED", "", OutcomeSkipped},
		{"skipped", "duplicate", OutcomeSkipped},

		// STOPPED/cancelled — system-initiated stops count as failures.
		{"STOPPED", "grace period expired", OutcomeFailed},
		{"STOPPED", "heartbeat timeout — marked stale", OutcomeFailed},
		{"STOPPED", "structural: no path to source", OutcomeFailed},
		{"cancelled", "abandoned: stuck queued past TTL", OutcomeFailed},
		{"Stopped", "GRACE", OutcomeFailed}, // case-insensitive on both fields

		// STOPPED/cancelled — operator cancels and unknown details default to
		// cancelled (conservative: don't inflate the failure rate).
		{"STOPPED", "cancelled by operator jdoe", OutcomeCancelled},
		{"cancelled", "cancelled by admin", OutcomeCancelled},
		{"STOPPED", "", OutcomeCancelled},
		{"canceled", "some unrecognised reason", OutcomeCancelled},
		// "aborted by" is an operator cancel.
		{"STOPPED", "aborted by operator", OutcomeCancelled},
		// Attribution wins over a failure-ish word in the same detail.
		{"cancelled", "aborted by operator (timeout while staging)", OutcomeCancelled},
		// "fleet order stopped" (RDS-origin) stays a cancel — no failure pattern.
		{"STOPPED", "fleet order stopped", OutcomeCancelled},
		// ...including when the fleet's own words after it carry one.
		{"cancelled", "fleet order stopped — RDS error 60012: wait timeout", OutcomeCancelled},

		// Anything else.
		{"weird-state", "", OutcomeOther},
		{"", "", OutcomeOther},
	}
	for _, c := range cases {
		if got := ClassifyTermination(c.state, c.detail); got != c.want {
			t.Errorf("ClassifyTermination(%q, %q) = %q, want %q", c.state, c.detail, got, c.want)
		}
	}
}

// TestSystemStopReason pins the Pareto's reason for a system-initiated stop
// with no alarm, block or error signal, derived from the terminal detail: the
// categories are ClassifyTermination's failure keywords, "grace" wins over
// "timeout", and an unrecognised detail returns "" so the caller keeps Other.
func TestSystemStopReason(t *testing.T) {
	cases := []struct {
		detail string
		want   string
	}{
		{"grace period expired", "Grace timeout"},
		{"abandoned: stuck queued past TTL", "Abandoned"},
		{"structural: no path to source", "Structural fault"},
		{"heartbeat timeout — marked stale", "Timeout"},
		{"GRACE", "Grace timeout"}, // case-insensitive
		// "grace" wins when both grace and timeout are present.
		{"grace timeout while staging", "Grace timeout"},
		// Operator cancels / unrecognised details name no category → "" (the
		// caller leaves them in Other; these never reach here as failures anyway).
		{"cancelled by operator jdoe", ""},
		{"fleet order stopped", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := SystemStopReason(c.detail); got != c.want {
			t.Errorf("SystemStopReason(%q) = %q, want %q", c.detail, got, c.want)
		}
	}
}

// TestClassifyCancelOrigin pins the uncoded cancel-origin split: shingo
// (actor-attributed cancel or abort, Core's own teardowns), RDS ("fleet order
// stopped"), and the unclassified fallback that keeps unknown details visible.
func TestClassifyCancelOrigin(t *testing.T) {
	cases := []struct {
		detail string
		want   string
	}{
		{"cancelled by admin", CancelOriginShingo},
		{"canceled by jdoe", CancelOriginShingo},
		{"aborted by operator", CancelOriginShingo},
		{"Cancelled By Operator", CancelOriginShingo}, // case-insensitive
		{"fleet order stopped", CancelOriginRDS},
		{"FLEET ORDER STOPPED", CancelOriginRDS},
		// The fleet's words after the prefix are not read.
		{"fleet order stopped — RDS error 60009: Cannot find path to new block target [PLN_05]", CancelOriginRDS},
		{"fleet order stopped — RDS: cancelled by dispatcher", CancelOriginRDS},
		// Core tearing down its own work: one per writer in coreCancelPrefixes.
		{"reshuffle dissolved: the dig's plan went stale; re-planning", CancelOriginShingo},
		{"reshuffle dissolved: a dig leg failed; the demand re-plans", CancelOriginShingo},
		{"reshuffle withdrawn: the parent ended as its dig was written", CancelOriginShingo},
		{"abandoned: stuck in staged past 30m0s", CancelOriginShingo},
		{"coordinated swap supply (order 42) failed; cancelling evac so it cannot strand the line", CancelOriginShingo},
		{"retired: restore-blockers subsystem removed", CancelOriginShingo},
		{"parent order cancelled: cancelled by admin", CancelOriginShingo},
		// Edge-authored reasons other than "aborted by operator" are not Core's and
		// stay visible as unclassified.
		{"changeover cancelled: the keep-staged spot goes back to the outgoing style", CancelOriginUnclassified},
		{"", CancelOriginUnclassified},
		{"some reason we've never seen", CancelOriginUnclassified},
	}
	for _, c := range cases {
		if got := ClassifyCancelOrigin("", c.detail); got != c.want {
			t.Errorf("ClassifyCancelOrigin(%q) = %q, want %q", c.detail, got, c.want)
		}
	}
}

// TestClassifyCancelOrigin_CodeDecides walks every terminal code through the
// cancel-origin split: a coded row is classified by its code and its prose is
// not read. The three codes a cancel writer sets are shingo; a code no cancel
// writer sets is unclassified, so a new coded writer is seen. An Edge
// changeover cancel arrives coded operator_cancelled, which is why its prose
// stops deciding; the Edge's idle send-back arrives coded abandoned.
func TestClassifyCancelOrigin_CodeDecides(t *testing.T) {
	shingo := map[protocol.TermCode]bool{
		protocol.TermOperatorCancelled: true,
		protocol.TermPeerTerminal:      true,
		protocol.TermAbandoned:         true,
	}
	for _, code := range protocol.AllTermCodes() {
		want := CancelOriginUnclassified
		if shingo[code] {
			want = CancelOriginShingo
		}
		// "fleet order stopped" would be RDS by prose; the code wins.
		if got := ClassifyCancelOrigin(code, "fleet order stopped"); got != want {
			t.Errorf("ClassifyCancelOrigin(%q, …) = %q, want %q", code, got, want)
		}
	}
	edge := "changeover cancelled: the keep-staged spot goes back to the outgoing style"
	if got := ClassifyCancelOrigin(protocol.TermOperatorCancelled, edge); got != CancelOriginShingo {
		t.Errorf("coded Edge changeover cancel = %q, want shingo", got)
	}
	if got := ClassifyCancelOrigin("", edge); got != CancelOriginUnclassified {
		t.Errorf("uncoded Edge changeover cancel = %q, want unclassified (pre-code row)", got)
	}
	// The Edge's idle send-back is the machine's by origin (shingo) and a
	// cancel by outcome: designed behaviour, not a failed order. Core's old
	// sweep's uncoded "abandoned: …" rows still read failed by their prose.
	idle := protocol.CancelReasonLineIdle
	if got := ClassifyCancelOrigin(protocol.TermAbandoned, idle); got != CancelOriginShingo {
		t.Errorf("coded idle send-back origin = %q, want shingo", got)
	}
	if coded, ok := ClassifyTermCode(protocol.StatusCancelled, protocol.TermAbandoned); !ok || coded != OutcomeCancelled {
		t.Errorf("coded idle send-back outcome = %q (ok %v), want %q", coded, ok, OutcomeCancelled)
	}
	if old := ClassifyTermination(string(protocol.StatusCancelled), "abandoned: stuck in staged past 1h0m0s"); old != OutcomeFailed {
		t.Errorf("the old sweep's uncoded abandon = %q, want %q (its prose, unchanged)", old, OutcomeFailed)
	}
}

// TestPrimaryFailureReason pins the failure classifier against the vendor JSON
// shapes Springfield records: errors_json is [{code,desc,times,...}] and
// blocks_json [{state,block_id,location}]. The load-bearing case is fleet code
// 60011 beside a block_id field: Vendor error, not Robot blocked.
//
// Scar: the classifier once lowercased the concatenated JSON and matched
// "block", which hit the block_id field name every blocks_json row carries and
// filed every failure as Robot blocked, while 60011 was every live failure.
func TestPrimaryFailureReason(t *testing.T) {
	cases := []struct {
		name, blocks, errors, want string
	}{
		{
			"regression: 60011 + block_id field is NOT Robot blocked",
			`[{"state":"FAILED","block_id":"SMN_001_unload","location":"SMN_001"}]`,
			`[{"code":60011,"desc":"task failed. cannot replan!","times":1}]`,
			FailVendor,
		},
		{"robot-blocked code (52200) + desc", `[]`, `[{"code":52200,"desc":"robot is blocked"}]`, FailBlocked},
		{"blocked via obstacle desc", `[]`, `[{"code":0,"desc":"dynamic obstacle blocked the robot field of view"}]`, FailBlocked},
		{"emergency stop desc", `[]`, `[{"code":52050,"desc":"emergency stop button pressed"}]`, FailEmergency},
		{"source-empty desc", `[]`, `[{"code":0,"desc":"no unclaimed PART bin at SMN_001"}]`, FailSourceEmpty},
		{"manifest mismatch desc", `[]`, `[{"code":0,"desc":"manifest mismatch: expected 6 got 4"}]`, FailManifest},
		{"loading timeout desc", `[]`, `[{"code":52301,"desc":"Loading timeout (30s)"}]`, FailTimeout},
		{"priority: emergency beats blocked", `[]`,
			`[{"code":52200,"desc":"robot is blocked"},{"code":0,"desc":"emergency stop pressed"}]`, FailEmergency},
		{"FAILED block, no error signal → vendor", `[{"state":"FAILED","block_id":"x","location":"SMN_002"}]`, `[]`, FailVendor},
		{"unknown vendor code only → vendor", `[]`, `[{"code":12345,"desc":"weird thing"}]`, FailVendor},
		{"empty arrays → other", `[]`, `[]`, FailOther},
		{"blank strings → other", ``, ``, FailOther},
		{"null → other", `null`, `null`, FailOther},
		// errors_json can be the JSON literal null (most Springfield rows):
		// parseJSONArray reads it as no content and falls through.
		{"json-null errors literal + FAILED block → vendor (no crash)",
			`[{"state":"FAILED","block_id":"x","location":"SMN_001"}]`, `null`, FailVendor},
		{"json-null errors literal alone → other", `[]`, `null`, FailOther},
		{"non-FAILED block with block_id is NOT Robot blocked", `[{"state":"OK","block_id":"block-99","location":"x"}]`, `[]`, FailVendor},
	}
	for _, c := range cases {
		// No robot-alarm snapshot: the classifier reads blocks and errors.
		if got := PrimaryFailureReason("", c.blocks, c.errors); got != c.want {
			t.Errorf("%s: PrimaryFailureReason(%q, %q) = %q, want %q", c.name, c.blocks, c.errors, got, c.want)
		}
	}
}

// TestPrimaryFailureReasonRobotAlarms pins the alarm snapshot as the first
// source: when a mission carries robot_alarms_json (the robot's 5xxxx alarms at
// its terminal state), the hardware fault wins over the fleet's coarse 60011 in
// errors_json. Severity order fatal>error>warning>notice picks the alarm; an
// unmappable code falls through to the blocks/errors classifier.
func TestPrimaryFailureReasonRobotAlarms(t *testing.T) {
	cases := []struct {
		name, robotAlarms, blocks, errors, want string
	}{
		{"robot hardware alarm beats fleet 60011",
			`[{"code":52138,"severity":"error","desc":"fork encoder fault"}]`,
			`[{"state":"FAILED","block_id":"x","location":"SMN_001"}]`,
			`[{"code":60011,"desc":"task failed. cannot replan!","times":1}]`,
			FailHardware},
		{"most severe alarm wins (fatal battery beats warning blocked)",
			`[{"code":52200,"severity":"warning","desc":"out of path"},{"code":52503,"severity":"fatal","desc":"battery over-temp"}]`,
			`[]`, `[]`, FailBattery},
		{"motor-fault range 5213x", `[{"code":52131,"severity":"error","desc":"GVDD undervoltage"}]`, `[]`, `[]`, FailMotor},
		{"specific 52138 overrides motor range → hardware", `[{"code":52138,"severity":"error","desc":"fork encoder"}]`, `[]`, `[]`, FailHardware},
		{"e-stop range 5200x", `[{"code":52050,"severity":"fatal","desc":"emergency stop"}]`, `[]`, `[]`, FailEmergency},
		{"battery range 524xx", `[{"code":52450,"severity":"error","desc":"battery disconnect"}]`, `[]`, `[]`, FailBattery},
		{"path-plan range 5270x", `[{"code":52702,"severity":"error","desc":"path plan failed"}]`, `[]`, `[]`, FailPathPlan},
		{"comms code 52116", `[{"code":52116,"severity":"error","desc":"network down"}]`, `[]`, `[]`, FailComms},
		{"unmappable alarm code falls through to errors classifier",
			`[{"code":99999,"severity":"error","desc":"weird vendor thing"}]`,
			`[]`, `[{"code":52200,"desc":"robot is blocked"}]`, FailBlocked},
		{"empty alarm array falls through to errors", `[]`, `[]`, `[{"code":60011,"desc":"cannot replan!"}]`, FailVendor},
		{"json-null alarm literal falls through (no crash)", `null`, `[]`, `[{"code":60011,"desc":"cannot replan!"}]`, FailVendor},
	}
	for _, c := range cases {
		if got := PrimaryFailureReason(c.robotAlarms, c.blocks, c.errors); got != c.want {
			t.Errorf("%s: PrimaryFailureReason(%q, %q, %q) = %q, want %q", c.name, c.robotAlarms, c.blocks, c.errors, got, c.want)
		}
	}
}
