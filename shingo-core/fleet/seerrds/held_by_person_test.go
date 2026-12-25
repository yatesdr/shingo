package seerrds

import (
	"encoding/json"
	"os"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/rds"
)

// TestHeldByPerson_TheCapturedRow: a row captured while a person drove reads as
// held by a person. The same row does not once the robot is off the network,
// the fleet has it back (its lock still named), or nobody has it.
func TestHeldByPerson_TheCapturedRow(t *testing.T) {
	raw, err := os.ReadFile("testdata/robotsstatus_person_driving_2026-12-23.json")
	testutil.MustNoErr(t, err, "read the captured row")
	for _, c := range []struct {
		name   string
		change func(*rds.RobotStatus)
		want   bool
	}{
		{"a person drives it", func(*rds.RobotStatus) {}, true},
		{"it is off the network", func(r *rds.RobotStatus) { r.ConnectionStatus = 0 }, false},
		{"the fleet has it", func(r *rds.RobotStatus) { r.UndispatchableReason.Unlock = 0 }, false},
		{"nobody has it", func(r *rds.RobotStatus) { r.UndispatchableReason.Unlock = 2 }, false},
	} {
		var resp rds.RobotsStatusResponse
		testutil.MustNoErr(t, json.Unmarshal(raw, &resp), "decode the captured row")
		c.change(&resp.Report[0])
		got := mapRobotStatus(resp.Report[0])
		if got.HeldByPerson() != c.want {
			t.Errorf("%s: held by a person = %v, want %v (unlock %d, lock holder %q)", c.name, !c.want, c.want,
				got.Undispatchable.Unlock, got.Undispatchable.LockHolder)
		}
	}
}
