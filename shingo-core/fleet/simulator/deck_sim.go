//go:build sim

package simulator

import (
	"fmt"
	"log"
	"shingo/protocol"
	"shingo/protocol/lockcheck"
	"shingocore/internal/lockorder"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"sync/atomic"
)

// Each named robot carries a deck bit and a position, driven by the blocks it
// completes: a pickup lifts a bin onto the deck, a dropoff puts it down. Core's
// cancel-return (engine/stranded_transit.go, then engine/cancel_return.go)
// reads the robot's jack (service.RobotCarryingBin) to find a cancelled order's
// bin, so a cancel releases the robot and leaves its deck and position as they
// were. Beside the deck sit the injections a scenario needs: a per-robot fault,
// and fleet-wide refusals of cancel and create. The dev HTTP routes
// (www/sim_routes.go) set them from outside the driver goroutine, hence a lock.

// simLiftHeightLoaded is the mast height reported for a loaded deck, a plant's
// measured 0.06 m; anything above service.RobotCarryingBin's 0.005 m threshold
// reads as a bin.
const simLiftHeightLoaded = 0.06

// robotState is the per-robot physical state the driver keeps beside its pool
// bookkeeping. The maps are behind mu: the driver goroutine writes deck and
// position, the HTTP routes write fault and (by hand) deck, and status readers
// read all of it. The two refusal toggles are atomics.
type robotState struct {
	mu     lockcheck.Mutex[lockorder.SimDeck]
	known  map[string]bool   // every robot name ever minted — the set the toggles may name
	loaded map[string]bool   // true = a bin is on the deck
	fault  map[string]bool   // true = injected fault: IsError, takes no new order
	at     map[string]string // last point the robot completed a block at
	// cancelFails makes SimulatorBackend.CancelOrder refuse (see cancelRefused).
	// Atomic rather than under mu because CancelOrder reads it while holding the
	// backend's own lock, and nesting the two locks would be one more ordering
	// rule to keep.
	cancelFails atomic.Bool
	// createFails makes SimulatorBackend.CreateOrder refuse (see createRefused):
	// the robot system saying no to a job, for a fleet-refusal scenario.
	// Atomic for the same reason as cancelFails.
	createFails atomic.Bool
}

// init readies the maps. In place, not a constructor returning a value: the
// struct holds a mutex and an atomic, and copying either is a bug vet rightly
// refuses.
func (rs *robotState) init() {
	rs.known = map[string]bool{}
	rs.loaded = map[string]bool{}
	rs.fault = map[string]bool{}
	rs.at = map[string]string{}
}

// mint records a freshly named robot so the toggles can address it.
func (rs *robotState) mint(id string) {
	rs.mu.Lock()
	rs.known[id] = true
	rs.mu.Unlock()
}

// deckLoaded reports whether a bin is on the robot's deck.
func (rs *robotState) deckLoaded(id string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.loaded[id]
}

// faulted reports whether the robot carries an injected fault.
func (rs *robotState) faulted(id string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.fault[id]
}

// blockCompleted applies what a finished block physically did to the robot
// that ran it: the deck follows the block's action (fleet.OrderBlock.Action,
// what Core sent the block to do, never its binTask) and the robot is now AT
// the block's location. A wait, a turn or a bare move changes only the position.
func (rs *robotState) blockCompleted(robotID, location, action string) {
	if robotID == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	switch action {
	case protocol.ActionPickup:
		rs.loaded[robotID] = true
	case protocol.ActionDropoff:
		rs.loaded[robotID] = false
	}
	if location != "" {
		rs.at[robotID] = location
	}
}

// ── Injection, reached from the dev HTTP routes ──────────────────────────────

// errNoDriver is what every toggle answers on a backend with no driver: there
// is no fleet to inject into, and saying so beats silently doing nothing.
var errNoDriver = fmt.Errorf("simulator: no driver running (sim fleet not started)")

func (d *Driver) requireKnown(id string) error {
	d.robots.mu.Lock()
	defer d.robots.mu.Unlock()
	if !d.robots.known[id] {
		return fmt.Errorf("simulator: no robot %q in the sim fleet", id)
	}
	return nil
}

// SetRobotFault turns an injected fault on or off for one robot. While on the
// robot reports IsError and the driver hands it no new order — pinned or not.
// An order it is already running keeps running: the fault is a status a gate
// reads, not a stall model.
func (s *SimulatorBackend) SetRobotFault(id string, on bool) error {
	d := s.typedDriver()
	if d == nil {
		return errNoDriver
	}
	if err := d.requireKnown(id); err != nil {
		return err
	}
	d.robots.mu.Lock()
	d.robots.fault[id] = on
	d.robots.mu.Unlock()
	log.Printf("[sim] INJECT robot %s fault=%v", id, on)
	return nil
}

// SetRobotDeck forces a robot's deck loaded or empty, for setting a scenario up
// by hand. It moves no bin in Core — Core learns of it only through the jack
// reading, which is the point.
func (s *SimulatorBackend) SetRobotDeck(id string, loaded bool) error {
	d := s.typedDriver()
	if d == nil {
		return errNoDriver
	}
	if err := d.requireKnown(id); err != nil {
		return err
	}
	d.robots.mu.Lock()
	d.robots.loaded[id] = loaded
	d.robots.mu.Unlock()
	log.Printf("[sim] INJECT robot %s deck loaded=%v", id, loaded)
	return nil
}

// SetCancelFails makes every CancelOrder refuse while on: the order stays
// RUNNING and its robot stays Busy, as a vendor terminate that did not take.
func (s *SimulatorBackend) SetCancelFails(on bool) error {
	d := s.typedDriver()
	if d == nil {
		return errNoDriver
	}
	d.robots.cancelFails.Store(on)
	log.Printf("[sim] INJECT cancel-fails=%v", on)
	return nil
}

// SetCreateFails makes every CreateOrder refuse while on: the fleet refuses the
// job, and Core's caller parks the order under fleet_unavailable.
func (s *SimulatorBackend) SetCreateFails(on bool) error {
	d := s.typedDriver()
	if d == nil {
		return errNoDriver
	}
	d.robots.createFails.Store(on)
	log.Printf("[sim] INJECT create-fails=%v", on)
	return nil
}

// createRefused is CreateOrder's hook. Sim builds only, like cancelRefused.
func (s *SimulatorBackend) createRefused() bool {
	d := s.typedDriver()
	return d != nil && d.robots.createFails.Load()
}

// CancelFails reports whether cancels are currently being refused.
func (s *SimulatorBackend) CancelFails() bool {
	return s.cancelRefused()
}

// SimRobots is the fleet as the dev routes report it. Same snapshot as
// GetRobotsStatus, without the vendor-shaped padding.
func (s *SimulatorBackend) SimRobots() ([]FleetRobot, error) {
	d := s.typedDriver()
	if d == nil {
		return nil, errNoDriver
	}
	return d.Fleet(), nil
}

// cancelRefused is CancelOrder's hook. Sim builds only; the !sim stub answers
// false, so a production build's CancelOrder is unchanged.
func (s *SimulatorBackend) cancelRefused() bool {
	d := s.typedDriver()
	return d != nil && d.robots.cancelFails.Load()
}
