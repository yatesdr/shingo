//go:build sim

package simulator

import (
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/config"
)

// TestRobotListerReportsTheDriverPool: GetRobotsStatus lists the driver's whole
// pool, busy and free, by the names orders.robot_id carries (AMR-nn), with free
// robots Available. The simulator is a RobotLister in sim builds only
// (parity.go).
//
// Scar: the simulator once listed one SIM-ROBOT-N per active order, each
// Available:false. No board row joined an order's robot, a robot vanished with
// its order while a bin still rode its deck, and the recovery dispatchability
// gate refused every robot.
func TestRobotListerReportsTheDriverPool(t *testing.T) {
	cfg := config.SimConfig{TransitTime: 5 * time.Second, FleetSize: 3}
	d, s, m, _ := newTestDriver(t, cfg, 1)
	s.driver = d // what NewDriverFromConfig does in production

	// Before a tick there is no snapshot, and an empty fleet is the honest
	// answer rather than an invented one.
	robots, err := s.GetRobotsStatus()
	testutil.MustNoErr(t, err, "GetRobotsStatus")
	if len(robots) != 0 {
		t.Fatalf("want no robots before the driver has stepped, got %d", len(robots))
	}

	mkTransport(t, s, "o1")
	mkTransport(t, s, "o2")
	// Enough ticks for both orders to leave CREATED and take a robot, not
	// enough for either to finish.
	runTicks(d, m, 6)

	robots, err = s.GetRobotsStatus()
	testutil.MustNoErr(t, err, "GetRobotsStatus")
	// THE WHOLE POOL, not just the working part. A fleet that shrinks when the
	// plant goes quiet answers "no" to every "is there a robot that could take
	// this".
	if len(robots) != cfg.FleetSize {
		t.Fatalf("want all %d pool members, got %d: %+v", cfg.FleetSize, len(robots), robots)
	}

	byID := map[string]bool{}
	busy, free := 0, 0
	for _, r := range robots {
		byID[r.VehicleID] = true
		if !r.Connected {
			t.Errorf("%s is not connected — a simulated robot is always reachable", r.VehicleID)
		}
		if r.Busy == r.Available {
			t.Errorf("%s reports Busy=%v Available=%v — a robot is one or the other",
				r.VehicleID, r.Busy, r.Available)
		}
		if r.Busy {
			busy++
		} else {
			free++
		}
	}
	// THE NAMES ARE THE DRIVER'S DURABLE ONES, which is what lands in
	// orders.robot_id and on the waybill.
	for _, want := range []string{"AMR-01", "AMR-02", "AMR-03"} {
		if !byID[want] {
			t.Errorf("pool member %s is missing from the fleet: %+v", want, robots)
		}
	}
	if busy != 2 {
		t.Errorf("two orders are running, so two robots are busy; got %d", busy)
	}
	if free != 1 {
		t.Errorf("the third pool member is idle and must report Available; got %d free", free)
	}
}

// TestRobotListerKeepsRobotsAfterTheirOrdersFinish: a robot stays in the
// fleet after its order ends, so a bin left on its deck belongs to a robot the
// carried-bin recovery can look up.
func TestRobotListerKeepsRobotsAfterTheirOrdersFinish(t *testing.T) {
	cfg := config.SimConfig{TransitTime: 2 * time.Second, FleetSize: 2}
	d, s, m, _ := newTestDriver(t, cfg, 1)
	s.driver = d

	mkTransport(t, s, "o1")
	runTicks(d, m, 40) // long enough for the order to finish

	robots, err := s.GetRobotsStatus()
	testutil.MustNoErr(t, err, "GetRobotsStatus")
	if len(robots) != cfg.FleetSize {
		t.Fatalf("the fleet must not shrink when the plant goes quiet; got %d of %d: %+v",
			len(robots), cfg.FleetSize, robots)
	}
	for _, r := range robots {
		if !r.Available {
			t.Errorf("%s is still busy after every order finished: %+v", r.VehicleID, r)
		}
	}
}

// TestRobotControlOpsAreNoOps: the control ops RobotLister asks for return nil
// (there is no real robot to act on).
func TestRobotControlOpsAreNoOps(t *testing.T) {
	s := New()
	testutil.MustNoErr(t, s.SetAvailability("SIM-ROBOT-1", true), "SetAvailability")
	testutil.MustNoErr(t, s.RetryFailed("SIM-ROBOT-1"), "RetryFailed")
	testutil.MustNoErr(t, s.ForceComplete("SIM-ROBOT-1"), "ForceComplete")
}
