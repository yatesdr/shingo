//go:build docker

package engine

import (
	"errors"
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/fleet"
	"shingocore/fleet/simulator"
	"shingocore/store"
	"shingocore/store/maintenance"
	"shingocore/store/scene"
)

// seedAP puts AP102 in the scene as a LocationMark — a move point, which Core
// never makes nodes of.
func seedAP(t *testing.T, db *store.DB) {
	t.Helper()
	testutil.MustNoErr(t, db.UpsertScenePoint(&scene.Point{AreaName: "default", InstanceName: "AP102",
		ClassName: "LocationMark", PropertiesJSON: "{}"}), "seed AP102")
}

func apSetup() MaintenanceSetupInput {
	return MaintenanceSetupInput{Points: []string{"AP102"}, MinBattery: 0}
}

func countOrders(t *testing.T, db *store.DB) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, db.QueryRow(`SELECT count(*) FROM orders`).Scan(&n), "count orders")
	return n
}

// waitForPoll waits for the engine's 2-second poll to report the robot, so
// CallOver's refusal read sees it.
func waitForPoll(t *testing.T, eng *Engine, vehicle string) {
	t.Helper()
	for i := 0; i < 600; i++ {
		robots, _ := eng.latestPolledRobots()
		for _, r := range robots {
			if r.VehicleID == vehicle {
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("the poll never reported %s", vehicle)
}

// TestCallOver_OnePinnedOrderAndNoOrdersRow: the call-over sends an sg-maint-
// order pinned to the robot through the one point, records the call with who
// called, writes no Core orders row, and Release closes it.
// serial: the engine fixture boots the shared schema and the simulator's fleet answers every engine in the process, so two boots interleave
func TestCallOver_OnePinnedOrderAndNoOrdersRow(t *testing.T) {
	db := testDB(t)
	seedAP(t, db)
	flt := simulator.New()
	eng := newTestEngine(t, db, flt)
	testutil.MustNoErr(t, eng.SaveMaintenanceSetup(apSetup(), "test"), "save setup (LocationMark accepted)")
	ordersBefore := countOrders(t, db)

	waitForPoll(t, eng, "SIM-ROBOT-1")
	testutil.MustNoErr(t, eng.CallOver("SIM-ROBOT-1", "AP102", "test"), "call over")

	open, err := maintenance.OpenCalls(db.DB)
	testutil.MustNoErr(t, err, "open calls")
	if len(open) != 1 || open[0].VehicleID != "SIM-ROBOT-1" || open[0].Point != "AP102" || open[0].CalledBy != "test" {
		t.Fatalf("open = %+v, want one call for SIM-ROBOT-1 to AP102 by test", open)
	}
	vid := open[0].VendorOrderID
	if !strings.HasPrefix(vid, "sg-maint-") {
		t.Errorf("vendor id %q lacks sg-maint-", vid)
	}
	ov := flt.GetOrder(vid)
	if ov == nil || ov.Vehicle != "SIM-ROBOT-1" || !ov.Complete || len(ov.Blocks) != 1 ||
		ov.Blocks[0].Location != "AP102" || ov.Blocks[0].BinTask != "" {
		t.Fatalf("sim order = %+v, want pinned, complete, AP102, no bin task", ov)
	}
	if n := countOrders(t, db); n != ordersBefore {
		t.Errorf("orders rows %d → %d: a call-over must never write one", ordersBefore, n)
	}

	// A second call is refused: one open call per robot.
	if err := eng.CallOver("SIM-ROBOT-1", "AP102", "test"); err == nil ||
		!strings.Contains(err.Error(), "already in maintenance") {
		t.Errorf("second call: err = %v, want already in maintenance", err)
	}

	// The point must be a saved one.
	if err := eng.CallOver("SIM-ROBOT-1", "AP999", "test"); err == nil ||
		!strings.Contains(err.Error(), "not a saved move point") {
		t.Errorf("unknown point: err = %v, want refused", err)
	}

	// Release closes the call, and the robot can be called over again.
	testutil.MustNoErr(t, eng.ReleaseMaintenance("SIM-ROBOT-1", "test"), "release")
	if open, err := maintenance.InMaintenance(db.DB, "SIM-ROBOT-1"); err != nil || open {
		t.Errorf("after release: open=%v err=%v, want false", open, err)
	}
	if err := eng.ReleaseMaintenance("SIM-ROBOT-1", "test"); err == nil ||
		!strings.Contains(err.Error(), "not in maintenance") {
		t.Errorf("second release: err = %v, want not in maintenance", err)
	}
	testutil.MustNoErr(t, eng.CallOver("SIM-ROBOT-1", "AP102", "test"), "call over again")
	open, err = maintenance.OpenCalls(db.DB)
	testutil.MustNoErr(t, err, "open calls after second call")
	if len(open) != 1 || open[0].CalledBy != "test" {
		t.Fatalf("open after second call = %+v, want one fresh call", open)
	}
}

// TestCallOver_Refusals pins the doors' words: no setup, a point that is not
// in the scene, a robot not in the poll.
// serial: the engine fixture boots the shared schema and the simulator's fleet answers every engine in the process, so two boots interleave
func TestCallOver_Refusals(t *testing.T) {
	db := testDB(t)
	flt := simulator.New()
	eng := newTestEngine(t, db, flt)

	if err := eng.CallOver("SIM-ROBOT-1", "AP102", "test"); err == nil ||
		err.Error() != "no move points are set up" {
		t.Errorf("no setup: err = %v, want refused by name", err)
	}

	seedAP(t, db)
	testutil.MustNoErr(t, eng.SaveMaintenanceSetup(apSetup(), "test"), "save setup")
	waitForPoll(t, eng, "SIM-ROBOT-1")

	if err := eng.CallOver("SIM-ROBOT-1", "AP999", "test"); err == nil ||
		err.Error() != "AP999 is not a saved move point" {
		t.Errorf("unsaved point: err = %v, want refused by name", err)
	}

	// A point in the setup that is not in the scene is refused at save, so the
	// door never sees it; assert that guard directly.
	setupErr := eng.SaveMaintenanceSetup(MaintenanceSetupInput{Points: []string{"AP999"}, MinBattery: 0}, "test")
	if setupErr == nil {
		t.Error("a setup with a point not in the scene saved")
	}
	var refusal *MaintenanceSetupRefusal
	if !errors.As(setupErr, &refusal) || refusal.Fields["points.0"] == "" {
		t.Errorf("unsaved-point refusal = %v, want points.0 named", setupErr)
	}

	// A robot the fleet does not list is refused by name.
	if err := eng.CallOver("AMR-NOT-THERE", "AP102", "test"); err == nil ||
		err.Error() != "not in the fleet's latest report" {
		t.Errorf("unknown robot: err = %v, want refused by name", err)
	}
}

var _ fleet.Backend = (*simulator.SimulatorBackend)(nil)
