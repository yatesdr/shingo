//go:build docker

package engine

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet"
	"shingocore/fleet/seerrds"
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

// seedPoll sets the poll cache the way the 2-second poll would have: the
// simulator backend has no driver, so its fleet lists nothing and the loop
// never reports a robot (robot_watch_docker_test.go's seam).
func seedPoll(eng *Engine, vehicle string) {
	eng.robotsMu.Lock()
	defer eng.robotsMu.Unlock()
	eng.latestPoll = []fleet.RobotStatus{idleRobot(vehicle)}
	eng.latestPollAt = time.Now()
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

	seedPoll(eng, "SIM-ROBOT-1")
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
	if ov == nil || ov.Vehicle != "SIM-ROBOT-1" || len(ov.Blocks) != 1 ||
		ov.Blocks[0].Location != "AP102" || ov.Blocks[0].BinTask != "" {
		t.Fatalf("sim order = %+v, want pinned to SIM-ROBOT-1, the AP102 block, no bin task", ov)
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
	seedPoll(eng, "SIM-ROBOT-1")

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

// rdsAnswer is how the test's RDS answers one request.
type rdsAnswer func(w http.ResponseWriter)

func rdsReplies(body string) rdsAnswer {
	return func(w http.ResponseWriter) { w.Write([]byte(body)) }
}

// rdsHangsUp drops the connection unanswered: a transport failure.
func rdsHangsUp(w http.ResponseWriter) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		conn.Close()
	}
}

// TestReleaseMaintenance_TheCallClosesOnlyWhenTheOrderIsOver pins Release's
// rule: the call closes when the release completed the order, or when the
// fleet, asked after a failed release, says the order is over (a terminal
// state, or no such order). A live order and a read that fails refuse with the
// fleet's words, and the call stays open for a retry. The SEER cases run the
// real adapter against an RDS the test answers, so the release's error and the
// read are the vendor's own shapes; the last case asks the simulator, which
// never issued the call's order.
func TestReleaseMaintenance_TheCallClosesOnlyWhenTheOrderIsOver(t *testing.T) {
	t.Parallel()
	const vid = "sg-maint-rel"
	ok := rdsReplies(`{"code":0,"msg":"ok"}`)
	detail := func(state string) rdsAnswer {
		return rdsReplies(`{"code":0,"msg":"ok","id":"` + vid + `","state":"` + state + `","vehicle":"AMR-01"}`)
	}
	down := func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("upstream unavailable"))
	}
	refused := rdsReplies(`{"code":50001,"msg":"order is not open"}`)
	cases := []struct {
		name       string
		markDone   rdsAnswer // /markComplete: the release's complete
		read       rdsAnswer // /orderDetails: nil when the release must not read
		wantClosed bool
	}{
		{"the release completes: closed, nothing read", ok, nil, true},
		{"RDS 503, the order WAITING: refused", down, detail("WAITING"), false},
		{"RDS 503, the order RUNNING: refused", down, detail("RUNNING"), false},
		{"refused, the order FINISHED: closed", refused, detail("FINISHED"), true},
		{"no answer, the order STOPPED: closed", rdsHangsUp, detail("STOPPED"), true},
		{"refused, RDS holds no such order: closed", refused, ok, true},
		{"RDS 503, the read fails too: refused", down, down, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var reads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/markComplete":
					c.markDone(w)
				case r.URL.Path == "/orderDetails/"+vid && c.read != nil:
					reads.Add(1)
					c.read(w)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			db := testDB(t)
			eng := newUnstartedEngine(t, db, seerrds.New(seerrds.Config{BaseURL: srv.URL, Timeout: 2 * time.Second}))
			releaseAndCheck(t, eng, db, vid, c.wantClosed)
			if c.read != nil && reads.Load() == 0 {
				t.Error("a failed release must ask the fleet for the order's state")
			}
		})
	}
	t.Run("the simulator holds no such mission: closed", func(t *testing.T) {
		t.Parallel()
		db := testDB(t)
		releaseAndCheck(t, newUnstartedEngine(t, db, simulator.New()), db, "sg-maint-gone", true)
	})
}

// releaseAndCheck seeds AMR-01's open call on order vid, presses Release, and
// checks the call and its audit row against wantClosed. A refusal must carry
// the fleet's words (dispatch.FleetAnswer).
func releaseAndCheck(t *testing.T, eng *Engine, db *store.DB, vid string, wantClosed bool) {
	t.Helper()
	if _, recorded, err := maintenance.RecordCall(db.DB, "AMR-01", "AP102", vid, "stephen", time.Now().UTC()); err != nil || !recorded {
		t.Fatalf("seed the call: recorded=%v err=%v", recorded, err)
	}
	err := eng.ReleaseMaintenance("AMR-01", "stephen")
	open, oerr := maintenance.InMaintenance(db.DB, "AMR-01")
	testutil.MustNoErr(t, oerr, "read the call")
	rows, aerr := db.ListEntityAudit("maintenance", 0)
	testutil.MustNoErr(t, aerr, "read the audit")
	released := 0
	for _, r := range rows {
		if r.Action == "release" {
			released++
		}
	}
	if wantClosed {
		if err != nil || open || released != 1 {
			t.Fatalf("release: err=%v, call open=%v, release audit rows=%d; want closed and audited once", err, open, released)
		}
		return
	}
	if err == nil || !open || released != 0 {
		t.Fatalf("release: err=%v, call open=%v, release audit rows=%d; want refused, the call open for a retry", err, open, released)
	}
	if dispatch.FleetAnswer(err) == "" {
		t.Errorf("the refusal %q must carry the fleet's own words", err)
	}
}

var _ fleet.Backend = (*simulator.SimulatorBackend)(nil)
