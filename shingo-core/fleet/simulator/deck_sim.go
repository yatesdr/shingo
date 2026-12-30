//go:build sim

package simulator

import (
	"context"
	"fmt"
	"log"
	"math"
	"math/rand"
	"shingo/protocol"
	"shingo/protocol/lockcheck"
	"shingocore/fleet"
	"shingocore/internal/lockorder"
	"slices"
	"strings"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"sync/atomic"
	"time"
)

// Each named robot carries a deck bit and a position, driven by the blocks it
// completes: a pickup lifts a bin onto the deck, a dropoff puts it down. Core's
// cancel-return (engine/stranded_transit.go, then engine/cancel_return.go)
// reads the robot's jack (service.RobotCarryingBin) to find a cancelled order's
// bin, so a cancel releases the robot and leaves its deck and position as they
// were. Beside the deck sit the injections a scenario needs: a per-robot fault,
// fleet-wide refusals of cancel and create, and append timeouts. The dev HTTP
// routes (www/sim_routes.go) and Core's start set them from outside the driver
// goroutine, hence a lock.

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
	known  map[string]bool        // every robot name ever minted — the set the toggles may name
	loaded map[string]bool        // true = a bin is on the deck
	fault  map[string]bool        // true = injected fault: IsError, takes no new order
	floor  map[string]*robotFloor // where each robot stands and who has it (floor_sim.go)
	noCart map[string]bool        // locations a pickup finds empty (SetNoCart)
	// cancelFails makes SimulatorBackend.CancelOrder refuse (see cancelRefused).
	// Atomic rather than under mu because CancelOrder reads it while holding the
	// backend's own lock, and nesting the two locks would be one more ordering
	// rule to keep.
	cancelFails atomic.Bool
	// createFails makes SimulatorBackend.CreateOrder refuse (see createRefused):
	// the robot system saying no to a job, for a fleet-refusal scenario.
	// Atomic for the same reason as cancelFails.
	createFails atomic.Bool
	// acceptHeld makes ReleaseOrder and a late landing take a segment that
	// repeats a block id the order holds (see acceptHeld). Atomic for the same
	// reason as cancelFails: both read it under the backend's lock.
	acceptHeld atomic.Bool
}

// init readies the maps. In place, not a constructor returning a value: the
// struct holds a mutex and an atomic, and copying either is a bug vet rightly
// refuses.
func (rs *robotState) init() {
	rs.known = map[string]bool{}
	rs.loaded = map[string]bool{}
	rs.fault = map[string]bool{}
	rs.floor = map[string]*robotFloor{}
	rs.noCart = map[string]bool{}
}

// mint records a freshly named robot so the toggles can address it.
func (rs *robotState) mint(id string) {
	rs.mu.Lock()
	rs.known[id] = true
	rs.floor[id] = &robotFloor{}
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
		delete(rs.noCart, location)
	}
	if f := rs.floor[robotID]; f != nil && location != "" {
		f.stand(location, 0)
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

// ── Repeated block ids ───────────────────────────────────────────────────────

// AcceptHeldEnv is the environment variable a sim Core reads at start
// (NewDriverFromConfig): true makes the fleet take a segment repeating a block
// id the order holds; unset or false refuses it, as the vendor documents. The
// dev stack's compose file passes it to Core.
const AcceptHeldEnv = "SHINGO_SIM_ACCEPT_HELD_BLOCKS"

// SetAcceptHeldBlocks makes the fleet take, while on, a segment that repeats a
// block id the order already holds: the robot holds and runs those blocks
// twice, as a fleet that does not compare an add against the order would. Off,
// such a segment is refused (fleet.RefuseHeld).
func (s *SimulatorBackend) SetAcceptHeldBlocks(on bool) error {
	d := s.typedDriver()
	if d == nil {
		return errNoDriver
	}
	d.robots.acceptHeld.Store(on)
	log.Printf("[sim] INJECT accept-held=%v", on)
	return nil
}

// acceptHeld is the hook ReleaseOrder and landLateLocked ask, under s.mu, when
// fleet.RefuseHeld refuses a segment: true takes it anyway, and logs one line
// naming the order, the segment's blocks and the refusal it overrode.
// PIN: TestAcceptHeld_TheSwitchTakesARepeatedSegment
func (s *SimulatorBackend) acceptHeld(vid string, blocks []fleet.OrderBlock, refusal error) bool {
	d := s.typedDriver()
	if d == nil || !d.robots.acceptHeld.Load() {
		return false
	}
	log.Printf("[sim] INJECT accept-held order=%s blocks=%s taken; the fleet would have answered: %v", vid, blockIDs(blocks), refusal)
	return true
}

// ── Append timeouts ──────────────────────────────────────────────────────────

// AppendTimeoutEnv is the environment variable a sim Core reads its
// append-timeout rate from at start (NewDriverFromConfig); unset or 0 is off.
// The dev stack's compose file passes it to Core, so a run turns the injection
// on without a config edit.
const AppendTimeoutEnv = "SHINGO_SIM_APPEND_TIMEOUT_RATE"

// The late case's delay on the sim clock, uniform over [lateAppendMin,
// lateAppendMin+lateAppendSpan): from under the soonest ask again (a lane pass
// on the next event, the sim operator's press 3 s after a refused release) to
// the floor's minute (the lane and vacate liveness sweep), so some late
// segments land before Core asks again and some after.
const (
	lateAppendMin  = time.Second
	lateAppendSpan = 59 * time.Second
)

// timeoutCase is what a fired append timeout does with the segment.
type timeoutCase int

const (
	timeoutNone  timeoutCase = iota // not fired: taken, nil
	timeoutTaken                    // taken now, and the call times out anyway
	timeoutLate                     // taken after a delay, unless held by then
	timeoutNever                    // never taken
)

func (c timeoutCase) String() string { return [...]string{"none", "taken", "late", "never"}[c] }

// appendTimeouts is the append-timeout injection (SetAppendTimeoutRate). rate
// is atomic, set from outside the driver; rng and late belong to the backend's
// lock: ReleaseOrder rolls under it, and the driver's step lands late segments
// under it.
type appendTimeouts struct {
	rate atomic.Uint64 // math.Float64bits of the probability; 0 is off
	rng  *rand.Rand
	late []lateAppend
}

// lateAppend is a segment the fleet takes at due, unless it holds it by then.
type lateAppend struct {
	vid      string
	blocks   []fleet.OrderBlock
	complete bool
	due      time.Time
}

// roll is one append's draw: none with probability 1-rate, else taken, late or
// never, a third each of the draws under the rate. Caller holds the backend's
// lock.
func (a *appendTimeouts) roll() timeoutCase {
	rate := math.Float64frombits(a.rate.Load())
	if rate <= 0 {
		return timeoutNone
	}
	u := a.rng.Float64()
	if u >= rate {
		return timeoutNone
	}
	return timeoutTaken + timeoutCase(u/rate*3)
}

// SetAppendTimeoutRate makes an append the simulator would take answer a
// timeout with probability rate (0 is off). The error is neither a refusal nor
// a held answer (fleet.ClearRefusal and fleet.AsHeld are false), and the
// segment is taken now, taken later on the sim clock, or never, evenly
// (appendTimeout). An append with no blocks is not rolled.
func (s *SimulatorBackend) SetAppendTimeoutRate(rate float64) error {
	d := s.typedDriver()
	if d == nil {
		return errNoDriver
	}
	if !(rate >= 0 && rate <= 1) {
		return fmt.Errorf("simulator: append-timeout rate %v is not a probability in [0, 1]", rate)
	}
	d.appendTimeouts.rate.Store(math.Float64bits(rate))
	log.Printf("[sim] INJECT append-timeout rate=%g", rate)
	return nil
}

// appendTimeout is ReleaseOrder's hook, under s.mu, for an append the
// simulator would take (not moot, not never-issued, not held): take says
// whether the blocks go on the order now, err is what the call answers. The
// !sim stub takes them and answers nil.
// One log line per firing names the case, the order and the blocks.
// PIN: TestAppendTimeout_EachCaseAnswersATimeoutAndHoldsAsItsCaseSays
func (s *SimulatorBackend) appendTimeout(vid string, blocks []fleet.OrderBlock, complete bool) (take bool, err error) {
	d := s.typedDriver()
	if d == nil || len(blocks) == 0 {
		return true, nil
	}
	c := d.appendTimeouts.roll()
	if c == timeoutNone {
		return true, nil
	}
	line := fmt.Sprintf("[sim] INJECT append-timeout case=%s order=%s blocks=%s", c, vid, blockIDs(blocks))
	if c == timeoutLate {
		delay := lateAppendMin + time.Duration(d.appendTimeouts.rng.Float64()*float64(lateAppendSpan))
		d.appendTimeouts.late = append(d.appendTimeouts.late,
			lateAppend{vid: vid, blocks: slices.Clone(blocks), complete: complete, due: s.clk.Now().Add(delay)})
		line += " in=" + delay.Round(time.Second).String()
	}
	log.Print(line)
	return c == timeoutTaken, fmt.Errorf("simulator: injected append timeout for order %s: %w", vid, context.DeadlineExceeded)
}

// landLateAppends lands every late segment due by now, each through the compare
// any append meets (fleet.RefuseHeld): a segment Core sent again first, or one
// whose order has settled, adds nothing (with accept-held on, the first one
// lands again). One log line each.
// PIN: TestAppendTimeout_ALateTailCoreSentAgainAddsNothing
func (d *Driver) landLateAppends(now time.Time) {
	s := d.sim
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := d.appendTimeouts.late[:0]
	for _, l := range d.appendTimeouts.late {
		if now.Before(l.due) {
			kept = append(kept, l)
			continue
		}
		s.landLateLocked(l)
	}
	d.appendTimeouts.late = kept
}

// landLateLocked lands one late segment. Caller holds s.mu.
func (s *SimulatorBackend) landLateLocked(l lateAppend) {
	ids := blockIDs(l.blocks)
	order, ok := s.orders[l.vid]
	if !ok || isEvictableTerminal(order.state) {
		log.Printf("[sim] INJECT append-timeout late dropped order=%s blocks=%s: the order has settled", l.vid, ids)
		return
	}
	if err := fleet.RefuseHeld(l.vid, order.heldLocked(), l.blocks); err != nil && !s.acceptHeld(l.vid, l.blocks, err) {
		log.Printf("[sim] INJECT append-timeout late dropped order=%s blocks=%s: %v", l.vid, ids, err)
		return
	}
	order.takeLocked(l.blocks, l.complete)
	log.Printf("[sim] INJECT append-timeout late landed order=%s blocks=%s", l.vid, ids)
}

// blockIDs is a segment's block ids, comma-joined, for a log line.
func blockIDs(blocks []fleet.OrderBlock) string {
	ids := make([]string, len(blocks))
	for i, b := range blocks {
		ids[i] = b.BlockID
	}
	return strings.Join(ids, ",")
}
