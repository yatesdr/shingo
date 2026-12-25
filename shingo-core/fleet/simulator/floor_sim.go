//go:build sim

package simulator

import (
	"cmp"
	"fmt"
	"hash/fnv"
	"log"
	"time"

	"shingo/protocol"
)

// What a robot does that no order asked for: a person takes its controls and
// drives it, it restarts, it stands beside a spot rather than on one, and it
// arrives at a pickup whose cart is gone. Each is set from the dev routes
// (www/sim_routes.go) and read back in the rows GetRobotsStatus reports, in the
// shape a plant's robots gave them.

// simFleetHolder is the holder a robot reports while the fleet has its
// controls. A plant's fleet manager holds every robot it drives, so a blank
// here would let code that reads "a holder is named" as "a person has it" pass
// on the simulator alone.
const simFleetHolder = "fleet@sim"

// pointNameWithin is how close a robot must stand to a point to report its
// name, metres: the fleet's own limit.
const pointNameWithin = 0.30

// drivenOff is how far from its last point a robot reads once it has driven off
// after a restart: past pointNameWithin, so it names nothing.
const drivenOff = 5.0

// Robokit's undispatchable_reason.unlock.
const (
	unlockFleet  = 0 // the fleet has the controls
	unlockOther  = 1 // someone else took them
	unlockNobody = 2 // nobody has them
)

// robotFloor is where a robot stands and who has it.
type robotFloor struct {
	at   string  // the point it stands at, or drove off from; "" until it has worked one
	off  float64 // metres beside that point
	last string  // the last point it named
	prev string  // the point before at
	by   string  // who has its controls; "" is the fleet

	// A restart: offUntil while it is silent, blankUntil while it is back with
	// no place, namedUntil while it stands where it came back.
	offUntil, blankUntil, namedUntil time.Time
	silent, blank, unheld            bool
}

// stand puts the robot at a point, or off metres beside it.
func (f *robotFloor) stand(at string, off float64) {
	if at != f.at {
		f.prev = f.at
	}
	f.at, f.off = at, off
	if off <= pointNameWithin {
		f.last = at
	}
}

// named is the point the robot reports as its current station.
func (f *robotFloor) named() string {
	if f.blank || f.off > pointNameWithin {
		return ""
	}
	return f.at
}

// PointPlace is where a named point stands on the simulated floor, metres. The
// simulator has no scene, so the place is drawn from the name: the same name is
// the same place in every run, and none is (0,0), which is a robot with no
// place.
func PointPlace(name string) (x, y float64) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	n := h.Sum32()
	return 1 + float64(n%9973)/100, 1 + float64(n/9973%9973)/100
}

// place is the robot's x and y: (0,0) while a restart has it without one. A
// robot that has worked no point stands at a place of its own.
func (f *robotFloor) place(id string) (x, y float64) {
	if f.blank {
		return 0, 0
	}
	x, y = PointPlace(cmp.Or(f.at, id))
	return x + f.off, y
}

// unlock is the row's undispatchable_reason.unlock.
func (f *robotFloor) unlock() int {
	switch {
	case f.by != "":
		return unlockOther
	case f.unheld:
		return unlockNobody
	}
	return unlockFleet
}

// takesOrders says the fleet can drive the robot now: it holds the controls and
// no restart is still playing.
func (f *robotFloor) takesOrders() bool { return f.by == "" && f.namedUntil.IsZero() }

// fleetDrives reports whether the fleet can drive this robot now. While it
// cannot, the driver hands it no order and its running order stands still.
func (rs *robotState) fleetDrives(id string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	f := rs.floor[id]
	return f == nil || f.takesOrders()
}

// noCartAt reports whether a pickup at the location finds nothing to lift.
func (rs *robotState) noCartAt(location string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.noCart[location]
}

// arrive puts a robot at a location with nothing done there.
func (rs *robotState) arrive(id, location string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if f := rs.floor[id]; f != nil {
		f.stand(location, 0)
	}
}

// tickRestarts moves every restarting robot on: silent, then back with its deck
// down and no place, then with its place, then, if it has an order, driven off.
// busy names the robots an order holds.
func (rs *robotState) tickRestarts(now time.Time, busy map[string]bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for id, f := range rs.floor {
		f.unheld = false
		if f.namedUntil.IsZero() || now.Before(f.offUntil) {
			continue
		}
		switch {
		case f.silent:
			// The lift finds its zero as the robot starts, so whatever it held
			// is on the floor, and whoever had the controls has lost them.
			f.silent, f.blank, f.unheld, f.by = false, true, true, ""
			rs.loaded[id] = false
			log.Printf("[sim] INJECT robot %s back after a restart: deck down, no place", id)
		case f.blank && !now.Before(f.blankUntil):
			f.blank, f.last = false, f.prev
			log.Printf("[sim] INJECT robot %s has its place again: %q", id, f.named())
		case !f.blank && !now.Before(f.namedUntil):
			f.namedUntil = time.Time{}
			if busy[id] && f.by == "" {
				f.last, f.off = f.at, drivenOff
			}
		}
	}
}

// withRobot runs fn on a known robot's floor state, under the lock.
func (s *SimulatorBackend) withRobot(id string, fn func(d *Driver, f *robotFloor)) error {
	d := s.typedDriver()
	if d == nil {
		return errNoDriver
	}
	if err := d.requireKnown(id); err != nil {
		return err
	}
	d.robots.mu.Lock()
	defer d.robots.mu.Unlock()
	fn(d, d.robots.floor[id])
	return nil
}

// HoldRobot gives a robot's controls to a person, by name; "" gives them back
// to the fleet. Held, it reports Unlock 1 and is not dispatchable, takes no
// order, and the order it runs stands still until the controls are back.
// PIN: TestFloor_APersonHoldsTheRobot
func (s *SimulatorBackend) HoldRobot(id, by string) error {
	err := s.withRobot(id, func(_ *Driver, f *robotFloor) { f.by = by })
	if err == nil {
		log.Printf("[sim] INJECT robot %s held by %q", id, by)
	}
	return err
}

// PlaceRobot stands a robot at a point, or off metres beside it, with no order:
// where a person drove it. Past pointNameWithin it reports its x and y and no
// name. The deck is left as it is (SetRobotDeck).
// PIN: TestFloor_BesideASpotARobotHasAPlaceAndNoName
func (s *SimulatorBackend) PlaceRobot(id, at string, off float64) error {
	if at == "" || off < 0 {
		return fmt.Errorf("simulator: robot %s needs a point to stand at and a distance of 0 or more, got %q and %g", id, at, off)
	}
	err := s.withRobot(id, func(_ *Driver, f *robotFloor) { f.stand(at, off) })
	if err == nil {
		log.Printf("[sim] INJECT robot %s stands %g m from %s", id, off, at)
	}
	return err
}

// restartNamedFor is how long a restarted robot stands where it came back
// before its order drives it off, on the sim clock: a plant's robots gave the
// name for 4 to 8 seconds.
const restartNamedFor = 6 * time.Second

// RestartRobot restarts a robot: silent for off (its row frozen, not
// connected), then back at once with its deck down, whatever it held, and no
// place for blank (no station, x and y 0), then with its place. Its order goes
// on once it has one.
// PIN: TestFloor_ARestartLowersTheDeckAndThePlaceComesLater
func (s *SimulatorBackend) RestartRobot(id string, off, blank time.Duration) error {
	if off < 0 || blank <= 0 {
		return fmt.Errorf("simulator: robot %s cannot restart with %s off and %s without a place", id, off, blank)
	}
	err := s.withRobot(id, func(_ *Driver, f *robotFloor) {
		f.silent, f.blank = true, false
		f.offUntil = s.clk.Now().Add(off)
		f.blankUntil = f.offUntil.Add(blank)
		f.namedUntil = f.blankUntil.Add(restartNamedFor)
	})
	if err == nil {
		log.Printf("[sim] INJECT robot %s restarts: off %s, no place for %s", id, off, blank)
	}
	return err
}

// SetNoCart says whether a pickup at a location finds its cart gone. While it
// does, a robot sent to lift there arrives, lifts nothing and its order fails at
// the fleet; the robot stands there until Core stops the order or the
// simulator reaps it (defaultRetention). A set-down at the location puts a cart
// there again.
// PIN: TestFloor_APickupWithNoCartFailsWhereItStands
func (s *SimulatorBackend) SetNoCart(at string, on bool) error {
	d := s.typedDriver()
	if d == nil {
		return errNoDriver
	}
	if at == "" {
		return fmt.Errorf("simulator: no location named")
	}
	d.robots.mu.Lock()
	d.robots.noCart[at] = on
	d.robots.mu.Unlock()
	log.Printf("[sim] INJECT no cart at %s=%v", at, on)
	return nil
}

// findsNoCart plays a pickup whose cart is gone, and reports whether it did:
// the robot stands at the location, its deck as it was, and the fleet reports
// the order FAILED once. The robot stays on the order (orderProgress.noCart).
func (d *Driver) findsNoCart(now time.Time, vid string, b BlockView, p *orderProgress) bool {
	if b.Action != protocol.ActionPickup || !d.robots.noCartAt(b.Location) {
		return false
	}
	d.robots.arrive(p.robotID, b.Location)
	if _, _, dfr := d.sim.DriveState(vid, "FAILED"); dfr {
		d.holdDeferred(p, now)
		return true
	}
	p.noCart = true
	log.Printf("[sim] order %s: %s found no cart to lift at %s", vid, p.robotID, b.Location)
	return true
}
