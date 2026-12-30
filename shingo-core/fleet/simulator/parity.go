//go:build sim

package simulator

import (
	"cmp"

	"shingocore/fleet"
)

// The simulator is a fleet.RobotLister in sim builds only, so the sim-mode
// robots board renders. Untagged, it would answer the www handler tests that
// expect 501 from a backend with no RobotLister. It is no SceneSyncer in any
// build: scene sync (scenesync.SyncScenePoints) deletes every node missing
// from the fleet's scene, and a synthetic scene would wipe the seeded nodes.
// The seed tool owns the nodes, so scene sync reports unsupported.
var _ fleet.RobotLister = (*SimulatorBackend)(nil)

// GetRobotsStatus reports the driver's fleet (Driver.Fleet): the whole named
// pool, busy robots Busy and free ones Available, by the names that land in
// orders.robot_id, so a board row joins an order's robot; empty with no driver.
// The deck reads as a plant robot's at rest: loaded is JackState 1 with the
// jack up, empty is JackState 3 at height 0, the two states
// service.RobotCarryingBin reads as certain. A sim deck is never mid-travel.
// CurrentStation is where the robot last completed a block (FleetRobot.At),
// kept while it drives on and after its order ends. X and Y are that point's
// place (PointPlace). A person at the controls, a restart and a robot beside a
// spot read as a plant's robots gave them (floor_sim.go).
// PIN: TestRobotListerReportsTheDriverPool
// PIN: TestDeck_LoadsOnPickupAndEmptiesOnFinalUnload
func (s *SimulatorBackend) GetRobotsStatus() ([]fleet.RobotStatus, error) {
	d := s.typedDriver()
	if d == nil {
		// No driver: nothing is assigning work, so there is no fleet. Honest,
		// and it keeps the non-driver test backends from inventing robots.
		return []fleet.RobotStatus{}, nil
	}
	robots := make([]fleet.RobotStatus, 0)
	for _, r := range d.Fleet() {
		jackState, liftHeight := 3, 0.0 // empty at rest
		if r.Loaded {
			jackState, liftHeight = 1, simLiftHeightLoaded // loaded at rest
		}
		// The table as a plant robot reports it while a turn runs: task 2
		// until it settles (table_turn.go).
		table := s.TableStatus(r.ID)
		taskStatus := 0
		if table.TaskStatus == fleet.TaskStatusRunning {
			taskStatus = fleet.TaskStatusRunning
		}
		robots = append(robots, fleet.RobotStatus{
			VehicleID:    r.ID,
			Connected:    r.Connected,
			Available:    !r.Busy && r.Connected && r.Placed && r.Unlock == unlockFleet,
			Busy:         r.Busy,
			IsError:      r.Fault,
			JackState:    jackState,
			JackIsFull:   r.Loaded,
			IsLoaded:     r.Loaded,
			LiftHeight:   liftHeight,
			BatteryLevel: 100,
			Model:        "SimBot",
			CurrentMap:   "sim",
			// Localization is chosen, not defaulted: RelocStatus 0 is FAILED
			// and would read the whole fleet as lost. No advanced area, said
			// as an empty list. A robot steps from point to point, so no
			// segment statistic should be read from a sim row.
			AreaIDs:     []string{},
			Confidence:  0.95,
			RelocStatus: 1,
			// One hash on every robot: a sim fleet is never split across
			// maps, so the confidence roll-up's map-mismatch quarantine
			// (store/robotconfidence's rollup) quarantines nothing.
			MapMD5:         "sim-map-md5",
			CurrentStation: r.At,
			LastStation:    r.Last,
			X:              r.X,
			Y:              r.Y,
			Undispatchable: fleet.Undispatchable{
				Disconnect: !r.Connected,
				Unlock:     r.Unlock,
				LockHolder: holderName(r),
			},
			TableAngle: table.TableAngle,
			TaskStatus: taskStatus,
			// No route: a block completes after its transit with nothing in
			// between, and the simulator has no scene to name points from. A
			// route is the fleet's own plan; an invented one is an estimate.
			PathIDs: nil,
		})
	}
	return robots, nil
}

// holderName is who the row says has the controls: a person by name, else the
// fleet, or nobody in the moment they change hands.
func holderName(r FleetRobot) string {
	if r.Unlock == unlockNobody {
		return ""
	}
	return cmp.Or(r.HeldBy, simFleetHolder)
}

// SetAvailability is a no-op for the simulator (no real robot to pause).
func (s *SimulatorBackend) SetAvailability(vehicleID string, available bool) error { return nil }

// RetryFailed is a no-op for the simulator.
func (s *SimulatorBackend) RetryFailed(vehicleID string) error { return nil }

// ForceComplete is a no-op for the simulator (orders complete via the driver).
func (s *SimulatorBackend) ForceComplete(vehicleID string) error { return nil }
