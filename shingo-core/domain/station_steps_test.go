package domain

import (
	"testing"

	"shingo/protocol"
)

// TestStationSteps_LeavesOutCoresWaitsAndNamesTheGroup pins what the station
// is told of a stored plan: Core's waits are not its steps, a station wait Core
// holds is, a step Core resolved from a group names the group, Core's marks do
// not show, and the done count is over the steps it sees.
func TestStationSteps_LeavesOutCoresWaitsAndNamesTheGroup(t *testing.T) {
	t.Parallel()
	const stored = `[
		{"action":"pickup","node":"GRP-A-3","group":"GRP-A","payload_code":"P1"},
		{"action":"wait","node":"GRP-B-WAIT","wait_kind":"lane","wait_lane":7,"wait_group":6},
		{"action":"wait","node":"TT-1","wait_kind":"turn"},
		{"action":"wait","node":"LINE-1","wait_kind":"station","purpose":"swap","turn_held_at":"2026-01-02T03:04:05Z"},
		{"action":"wait","node":"LINE-1"},
		{"action":"dropoff","node":"LINE-1","exclusive_slot":true,"vacate":{"node":"LINE-1","bin":9}},
		{"action":"dropoff","node":"OUT-2","anchor":"OUT-1"}
	]`
	got := StationSteps(stored, 4)
	want := []protocol.ComplexOrderStep{
		{Action: protocol.ActionPickup, Node: "GRP-A", PayloadCode: "P1"},
		{Action: protocol.ActionWait, Node: "LINE-1", WaitKind: protocol.WaitKindStation, Purpose: "swap"},
		{Action: protocol.ActionWait, Node: "LINE-1"},
		{Action: protocol.ActionDropoff, Node: "LINE-1", ExclusiveSlot: true},
		{Action: protocol.ActionDropoff, Node: "OUT-2"},
	}
	if !SameStationSteps(got, protocol.OrderSteps{Steps: want, Done: 2}) {
		t.Errorf("StationSteps =\n  %+v\nwant\n  %+v (done 2: the pickup and the held station wait; "+
			"Core's lane and turn waits before them are not the station's)", got, protocol.OrderSteps{Steps: want, Done: 2})
	}

	// A change that moves only Core's waits, its marks or its slot within a
	// group the station named is not news to the station.
	const replanned = `[
		{"action":"pickup","node":"GRP-A-1","group":"GRP-A","payload_code":"P1"},
		{"action":"wait","node":"LINE-1","wait_kind":"station","purpose":"swap"},
		{"action":"wait","node":"LINE-1"},
		{"action":"dropoff","node":"LINE-1","exclusive_slot":true},
		{"action":"wait","node":"GRP-C-WAIT","wait_kind":"lane","wait_lane":8},
		{"action":"dropoff","node":"OUT-2"}
	]`
	if again := StationSteps(replanned, 2); !SameStationSteps(got, again) {
		t.Errorf("a re-plan of Core's waits, marks and slot reads as news to the station:\n  %+v\n  %+v", got, again)
	}
	const moved = `[
		{"action":"pickup","node":"GRP-A-1","group":"GRP-A","payload_code":"P1"},
		{"action":"wait","node":"LINE-1","wait_kind":"station","purpose":"swap"},
		{"action":"wait","node":"LINE-1"},
		{"action":"dropoff","node":"LINE-1","exclusive_slot":true},
		{"action":"dropoff","node":"HOME-1"}
	]`
	if v := StationSteps(moved, 2); SameStationSteps(got, v) {
		t.Errorf("a drop moved to another node reads as no change to the station: %+v", v)
	}
	if done := StationSteps(replanned, 3); SameStationSteps(got, done) {
		t.Errorf("one more step done reads as no change to the station: %+v", done)
	}

	for _, text := range []string{"", "[", "{}", "null"} {
		if v := StationSteps(text, 0); v.Steps == nil || len(v.Steps) != 0 || v.Done != 0 {
			t.Errorf("StationSteps(%q) = %+v, want no steps (an empty list, never null on the wire)", text, v)
		}
	}
}
