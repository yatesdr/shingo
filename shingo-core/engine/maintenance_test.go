package engine

import (
	"testing"

	"shingocore/fleet"
)

// idleRobot is a robot every call-over guard passes: connected, localized,
// deck empty and certain, well charged, doing nothing. In error and off
// dispatch are NOT refusals — those are the robots you call over.
func idleRobot(id string) fleet.RobotStatus {
	return fleet.RobotStatus{VehicleID: id, Connected: true, Available: true,
		RelocStatus: 1, JackState: 3, BatteryLevel: 80}
}

// TestCallRefusal_EveryGuard pins each guard's words and that a robot passing
// all of them is eligible. Order matters only for which sentence a robot with
// two problems shows; each case breaks exactly one.
func TestCallRefusal_EveryGuard(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		mut  func(*fleet.RobotStatus, *bool)
		want string
	}{
		{"eligible", func(*fleet.RobotStatus, *bool) {}, ""},
		{"disconnected", func(r *fleet.RobotStatus, _ *bool) { r.Connected = false }, "not connected"},
		{"emergency", func(r *fleet.RobotStatus, _ *bool) { r.Emergency = true }, "emergency stop"},
		{"blocked", func(r *fleet.RobotStatus, _ *bool) { r.Blocked = true }, "blocked"},
		{"busy", func(r *fleet.RobotStatus, _ *bool) { r.Busy = true }, "on a task"},
		{"carrying", func(r *fleet.RobotStatus, _ *bool) { r.JackState = 1 }, "may be carrying a bin"},
		{"deck uncertain", func(r *fleet.RobotStatus, _ *bool) { r.JackState = 2 }, "may be carrying a bin"},
		{"IsLoaded alone, no jack report", func(r *fleet.RobotStatus, _ *bool) { r.JackState = 0; r.IsLoaded = true }, "may be carrying a bin"},
		{"reloc failed", func(r *fleet.RobotStatus, _ *bool) { r.RelocStatus = 0 }, "not localized"},
		{"relocing", func(r *fleet.RobotStatus, _ *bool) { r.RelocStatus = 2 }, "not localized"},
		{"reloc completed unconfirmed is fine", func(r *fleet.RobotStatus, _ *bool) { r.RelocStatus = 3 }, ""},
		{"low battery", func(r *fleet.RobotStatus, _ *bool) { r.BatteryLevel = 24 }, "battery 24% is below 25%"},
		{"battery at floor is fine", func(r *fleet.RobotStatus, _ *bool) { r.BatteryLevel = 25 }, ""},
		{"already out", func(_ *fleet.RobotStatus, v *bool) { *v = true }, "already in maintenance"},
		// NOT refusals: the robots you call over.
		{"in error is fine", func(r *fleet.RobotStatus, _ *bool) { r.IsError = true }, ""},
		{"off dispatch is fine", func(r *fleet.RobotStatus, _ *bool) { r.Available = false }, ""},
		{"charging is fine", func(r *fleet.RobotStatus, _ *bool) { r.Charging = true }, ""},
	}
	for _, c := range cases {
		r, in := idleRobot("AMR-01"), false
		c.mut(&r, &in)
		if got := CallRefusal(r, in, 25); got != c.want {
			t.Errorf("%s: CallRefusal = %q, want %q", c.name, got, c.want)
		}
	}
}
