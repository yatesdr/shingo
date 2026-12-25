//go:build sim

package simulator

import (
	"context"
	"fmt"
	"log"
	"math/rand"
	"sort"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"time"

	"shingo/protocol/clock"
	"shingo/protocol/lockcheck"
	"shingocore/config"
	"shingocore/internal/lockorder"
)

// defaultRetention is how long a terminal order lingers before the eviction
// sweep reaps it. Not currently exposed in SimConfig (add a yaml key if a plant
// needs to tune it); 10m is long enough to inspect a finished order in the UI.
const defaultRetention = 10 * time.Minute

// createdFraction is the share of a transit time an order spends in CREATED
// before going RUNNING. Flat, not jittered, so it draws no PRNG value and
// keeps the draw sequence simple.
const createdFraction = 0.3

// driverPhase tracks where the driver has taken an order.
type driverPhase int

const (
	phaseCreated driverPhase = iota // waiting to go RUNNING
	phaseRunning                    // RUNNING, completing blocks one at a time
	phaseDone                       // driver finished with it (FINISHED/FAILED/STOPPED)
)

// orderProgress is the driver's private per-order bookkeeping. Never shared with
// the engine — the driver owns it and only its single goroutine (or a test
// thread) touches it, so no lock is needed.
type orderProgress struct {
	phase       driverPhase
	blockIndex  int       // next block to complete
	deadline    time.Time // when the next transition is due
	robotID     string    // non-empty while holding a robot from the pool
	blockStart  time.Time // when the in-flight block began: the startTime CompleteBlock reports
	queuedSince time.Time // non-zero while waiting for a free robot
	staged      bool      // driven to WAITING (status "staged") at a wait dwell
	heldAt      string    // non-empty while stalled at an occupied position (log-once)
	heldSince   time.Time // when the current hold began — bounds an unresolvable hold
	heldWarned  bool      // the unresolvable-hold diagnostic is printed once per hold
	lastSent    bool      // a complete order's last block was reported FINISHED (once, ahead of the order)
	// pendingFault: the fault die said FAILED and its report deferred; the
	// retry re-reports exactly that FAILED without a new roll. A retry is not
	// a re-decision, and not rolling keeps a deferral free of PRNG draws, as a
	// queued wait is.
	pendingFault bool
	// noCart: the robot found nothing to lift and the fleet failed the order
	// (findsNoCart); it holds the robot until Core stops it or it is reaped.
	noCart bool
}

// Driver advances simulated orders through their lifecycle on a clock tick,
// reporting each block as it completes and finishing or failing orders with
// jittered, seeded timing. It is the sim-mode stand-in for the SEER RDS poller,
// which reports these transitions from real robot motion.
type Driver struct {
	sim        *SimulatorBackend
	clk        clock.Clock
	rng        *rand.Rand
	transit    time.Duration
	transitMin time.Duration // uniform-transit lower bound; 0 = use transit±jitter
	transitMax time.Duration // uniform-transit upper bound
	jitter     float64       // fractional jitter, e.g. 0.2 → ±20%
	failRate   float64       // 0..1 probability a transition faults instead
	retention  time.Duration
	progress   map[string]*orderProgress

	// Finite-fleet state. Touched only by the driver goroutine (or the test
	// thread), like progress: no locking. fleetSize 0 is the infinite fleet:
	// robotsInUse and queuedCount stay 0 and Metrics() is empty.
	fleetSize   int
	robotsInUse int
	queuedCount int

	// freeRobots is the FIFO of free robot names, the pool every order's
	// robot comes from, so a fleet-shaped metric sees robots, not orders
	// (PIN: TestDriverPool_FleetSizeBoundsDistinctRobots). FIFO, so a lightly
	// loaded sim rotates through the pool (longest-idle first, as a real
	// dispatcher does) rather than pinning AMR-01. A finite fleet mints exactly
	// fleetSize names at construction; the infinite fleet mints on demand and
	// settles at the run's peak concurrency. Two live orders should never share
	// a name (PIN: TestDriverPool_NoConcurrentDuplicates).
	freeRobots []string
	mintedBots int
	maxInUse   int
	maxQueued  int
	lastMetric time.Time     // instant of the last metric accrual
	robotBusy  time.Duration // ∫ robotsInUse dt
	queueWait  time.Duration // ∫ queuedCount dt
	elapsed    time.Duration // ∫ dt since the first step

	// fleetMu guards fleetSnap, the fleet as step() last published it.
	// Everything above is touched only by step(), on one goroutine, so none
	// of it is locked; GetRobotsStatus is called from HTTP handlers and the
	// confidence collector, so it reads this copy instead. One writer, many
	// readers, and the driver stays single-threaded.
	fleetMu   lockcheck.RWMutex[lockorder.SimFleet]
	fleetSnap []FleetRobot

	// robots is each named robot's physical state — deck, position, injected
	// fault — plus the cancel-refusal toggle (deck_sim.go). Locked, because the
	// dev HTTP routes write it from outside the driver goroutine.
	robots robotState

	// appendTimeouts is the append-timeout injection (deck_sim.go): its rate is
	// set from outside, and its draws and late segments are the backend's lock's.
	appendTimeouts appendTimeouts

	// pinWaitLogged remembers which pinned orders have already said they are
	// waiting for their robot, so a long wait logs once and not every tick.
	pinWaitLogged map[string]bool
}

// FleetRobot is one member of the simulated fleet as the driver knows it: a
// durable name from the pool, whether it holds an order, where it last worked,
// its deck and its injected fault.
type FleetRobot struct {
	ID   string
	Busy bool
	// At is the location of the last block this robot completed, kept after
	// its order ends; "" until it has completed one. A coarse position: the
	// robot reads as standing there while it drives to its next block, and a
	// robot whose order was cancelled after the pickup stands where it lifted
	// the bin, which the cancel-return reads. "" too while it stands beside a
	// point rather than on it, or a restart has it without a place.
	At string
	// Last is the last point it named, X and Y where it stands, metres.
	Last string
	X, Y float64
	// Loaded is the deck: true when the last pickup or dropoff this robot
	// completed was a pickup (robotState.blockCompleted), or a scenario forced
	// it. Reported as the jack state.
	Loaded bool
	// Fault is the injected fault toggle: reported as IsError, and the driver
	// assigns the robot no new order while it is on.
	Fault bool
	// HeldBy is the person who has its controls, "" for the fleet, and Unlock
	// what it reports of that.
	HeldBy string
	Unlock int
	// Connected is false while a restart has it silent, Placed while it has no
	// place yet (RestartRobot).
	Connected, Placed bool
}

// NewDriver builds a Driver from sim config. Exported so a caller can build
// one and start its goroutine only once the engine's handlers are wired
// (StartDriver). A test calls step() directly with a manual clock:
// synchronous and deterministic, no goroutine.
func NewDriver(sim *SimulatorBackend, cfg config.SimConfig, clk clock.Clock, rng *rand.Rand) *Driver {
	transit := cfg.TransitTime
	if transit <= 0 {
		transit = 5 * time.Second
	}
	transitMin, transitMax := cfg.TransitMin, cfg.TransitMax
	// Scale transit by speed on a real clock. A SimClock (fast-forward)
	// already scales time, so transit stays at its base value there.
	if _, ok := clk.(*clock.SimClock); !ok {
		transit = cfg.Scaled(transit)
		transitMin = cfg.Scaled(transitMin)
		transitMax = cfg.Scaled(transitMax)
	}
	d := &Driver{
		sim:        sim,
		clk:        clk,
		rng:        rng,
		transit:    transit,
		transitMin: transitMin,
		transitMax: transitMax,
		jitter:     cfg.JitterPct,
		failRate:   cfg.FailRate,
		retention:  defaultRetention,
		progress:   make(map[string]*orderProgress),
		fleetSize:  cfg.FleetSize,

		pinWaitLogged: make(map[string]bool),
	}
	d.robots.init()
	// Its own source, so the driver's draws stay the sequence its seed gives.
	d.appendTimeouts.rng = rand.New(rand.NewSource(cfg.Seed))
	// Mint the named fleet up front for a finite pool (sim.fleet_size; the
	// infinite fleet mints on demand, see freeRobots).
	for i := 0; i < cfg.FleetSize; i++ {
		d.freeRobots = append(d.freeRobots, d.mintRobot())
	}
	return d
}

// mintRobot names the next pool member and registers it with the robot state,
// so the injection toggles can address it.
func (d *Driver) mintRobot() string {
	d.mintedBots++
	id := robotName(d.mintedBots)
	d.robots.mint(id)
	return id
}

// robotName renders a pool slot as a plant-style vehicle ID. Two digits keeps
// AMR-01..AMR-99 sorting lexically, which is how every per-robot breakdown
// orders its rows.
func robotName(n int) string {
	return fmt.Sprintf("AMR-%02d", n)
}

func (d *Driver) run(ctx context.Context) {
	// The driver ticks at 1 sim-second intervals. When using SimClock
	// (fast-forward), the ticker fires at 1s/speed real time — so at
	// 100× speed it fires every 10ms, stepping once per sim-second.
	// This naturally sustains high speed without explicit batching.
	ticker := d.clk.NewTicker(time.Second)
	defer ticker.Stop()
	ticks := 0
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C():
			d.step(now)
			// The finite-fleet readout for robot sizing, every ~10 simulated
			// minutes, silent for the infinite fleet. Same goroutine as
			// step(), so the metric read is race-free.
			ticks++
			if d.fleetSize > 0 && ticks%600 == 0 {
				m := d.Metrics()
				log.Printf("[sim] fleet size=%d util=%.0f%% peak_busy=%d peak_queue=%d queued_now=%d queue_wait_total=%s",
					m.FleetSize, m.Utilization*100, m.MaxRobotsInUse, m.MaxQueued,
					m.OrdersQueuedNow, m.QueueWaitTotal.Round(time.Second))
			}
		}
	}
}

// step advances every active order whose deadline has passed, then runs the
// eviction sweep and forgets bookkeeping for orders the sim no longer holds.
// Orders are visited in creation order (VendorOrderIDs), so the PRNG draw
// sequence is the same across runs with one seed.
// PIN: TestDriverDeterministicWithSeed
func (d *Driver) step(now time.Time) {
	d.accrue(now)
	defer d.publishFleet()
	d.robots.tickRestarts(now, d.busyRobots())
	d.landLateAppends(now) // before the walk, so a segment landed now runs this tick
	for _, vid := range d.sim.VendorOrderIDs() {
		ov := d.sim.GetOrder(vid)
		if ov == nil {
			continue
		}
		p, tracked := d.progress[vid]
		if !tracked {
			// Don't pick up an order that's already terminal (e.g. cancelled
			// before the driver ever saw it).
			if isEvictableTerminal(ov.State) {
				continue
			}
			d.progress[vid] = &orderProgress{
				phase:    phaseCreated,
				deadline: now.Add(time.Duration(createdFraction * float64(d.transit))),
			}
			continue // scheduled this tick; first advance happens on a later tick
		}
		if p.phase == phaseDone {
			continue
		}
		if p.noCart && ov.State == "FAILED" {
			continue // its robot stands at the empty spot until Core stops it
		}
		// The engine cancelled (or otherwise terminated) the order out from
		// under us — stop driving it (releasing any robot it held).
		if isEvictableTerminal(ov.State) {
			d.markDone(p)
			continue
		}
		if p.robotID != "" && !d.robots.fleetDrives(p.robotID) {
			// A person has the robot, or it is restarting: the order stands
			// still, and its next move is a whole one once the fleet has it.
			p.deadline = now.Add(d.transit)
			continue
		}
		if now.Before(p.deadline) {
			continue
		}
		d.advance(now, vid, ov, p)
	}

	d.sim.EvictTerminalBefore(now.Add(-d.retention))
	d.gcProgress()
}

// advance performs one due transition for a single order.
func (d *Driver) advance(now time.Time, vid string, ov *OrderView, p *orderProgress) {
	switch p.phase {
	case phaseCreated:
		// A fault already rolled whose FAILED report deferred is re-reported
		// first: the verdict is cast, and holding its report behind a robot
		// wait would invert the order.
		if d.retryPendingFault(vid, p, now) {
			return
		}
		// A move needs a robot this order may take. With none free the order
		// queues: it stays CREATED, retries next tick and accrues queue-wait,
		// with no PRNG draw, so an order that never waits draws the same
		// sequence. An order retrying a deferred RUNNING holds its robot
		// already, so a full pool is not full for it.
		if p.robotID == "" && d.waitForRobot(now, vid, ov.Vehicle, p) {
			return
		}
		d.dequeue(p) // leaving CREATED this tick, unless the RUNNING report defers
		switch d.faultOrDefer(vid, p, now) {
		case faultDone:
			p.phase = phaseDone
			return
		case faultDeferred:
			return
		}
		if p.robotID == "" {
			d.acquireRobot(p, ov.Vehicle) // a retried attempt re-supplies the robot it holds
		}
		// The first RUNNING carries the pool robot's ID, as a real fleet's
		// does: Core records it and names it in the station's waybill
		// (engine's handleVendorStatusChange). A deferred report keeps the
		// robot and stays CREATED; re-acquiring on the retry would
		// double-count it in use.
		if _, _, dfr := d.sim.DriveStateWithRobot(vid, "RUNNING", p.robotID); dfr {
			d.holdDeferred(p, now)
			return
		}
		p.phase = phaseRunning
		p.blockIndex = 0
		p.blockStart = now
		p.deadline = d.nextDeadline(now)

	case phaseRunning:
		blocks := ov.Blocks
		// A deferred FAILED is re-reported first, as in phaseCreated.
		if d.retryPendingFault(vid, p, now) {
			return
		}
		// No more released blocks to process.
		if p.blockIndex >= len(blocks) {
			if ov.Complete {
				switch d.faultOrDefer(vid, p, now) {
				case faultDone:
					d.markDone(p)
					return
				case faultDeferred:
					return
				}
				if _, _, dfr := d.sim.DriveState(vid, "FINISHED"); dfr {
					// Hold the transition: no markDone, which frees the
					// robot, because a robot freed behind a FINISHED that
					// never landed can be assigned twice. Retry on the
					// re-armed deadline.
					d.holdDeferred(p, now)
					return
				}
				d.markDone(p)
				return
			}
			// A staged order dwells at its wait until ReleaseOrder brings
			// more blocks. Drive WAITING (status staged) once, as a real
			// fleet reports it there: the Edge's release keys on staged, and
			// without it the order reads as a frozen in_transit.
			if !p.staged {
				if _, _, dfr := d.sim.DriveState(vid, "WAITING"); dfr {
					// Hold the transition: p.staged must not latch, or the
					// WAITING is never retried and the order dwells as a
					// frozen in_transit. The retry re-enters this arm.
					// PIN: TestDriverDeferredWaitingDoesNotLatchStaged
					d.holdDeferred(p, now)
					return
				}
				p.staged = true
			}
			p.deadline = now.Add(time.Second)
			return
		}

		// Blocks were released after the wait — resume movement from staged.
		if p.staged {
			if _, _, dfr := d.sim.DriveState(vid, "RUNNING"); dfr {
				// Hold the transition with p.staged still latched, so the
				// retry re-takes this arm; cleared first, the order would sit
				// in staged with no transition left to leave it.
				d.holdDeferred(p, now)
				return
			}
			p.staged = false
			// The staged dwell belongs to the WAIT, not to the block that
			// follows it, so the block clock restarts on resume.
			p.blockStart = now
		}

		switch d.faultOrDefer(vid, p, now) {
		case faultDone:
			d.markDone(p)
			return
		case faultDeferred:
			return
		}
		if d.findsNoCart(now, vid, blocks[p.blockIndex], p) {
			return
		}

		// A complete order's final block is reported, then the order's
		// FINISHED, as rds.Poller.diffBlockStates reports both in one poll;
		// the engine records the delivery from the FINISHED. The block is
		// reported once (a deferred FINISHED retries alone), and it takes the
		// occupancy hold. PIN: TestDriverReportsTheLastBlockBeforeTheOrderFinishes
		if ov.Complete && p.blockIndex == len(blocks)-1 {
			b := blocks[p.blockIndex]
			if d.holdForPosition(now, vid, b.Location, b.Action, p) {
				return
			}
			if !p.lastSent {
				d.sim.CompleteBlock(vid, b.BlockID, b.Location, b.BinTask, p.blockStart.Unix(), now.Unix())
				p.lastSent = true
			}
			if _, _, dfr := d.sim.DriveState(vid, "FINISHED"); dfr {
				// Hold the transition: the retry re-takes the position check
				// first, which a gate-passing retry passes again. No markDone:
				// the robot stays assigned until FINISHED lands, as in the
				// drain arm above.
				d.holdDeferred(p, now)
				return
			}
			// The deck follows the final block too: its unload empties it.
			// Applied before markDone, which forgets which robot ran it.
			d.robots.blockCompleted(p.robotID, b.Location, b.Action)
			d.markDone(p)
			return
		}

		b := blocks[p.blockIndex]
		if d.holdForPosition(now, vid, b.Location, b.Action, p) {
			return
		}
		d.sim.CompleteBlock(vid, b.BlockID, b.Location, b.BinTask, p.blockStart.Unix(), now.Unix())
		// The deck follows the block whether or not an emitter heard it: the
		// lift happened on the robot, not in Core.
		d.robots.blockCompleted(p.robotID, b.Location, b.Action)
		p.blockIndex++
		p.blockStart = now
		p.deadline = d.nextDeadline(now)
	}
}

// --- Finite-fleet helpers ---------------------------------------------------
//
// A robot is held from the moment an order departs CREATED (goes RUNNING) until
// it reaches a terminal driver phase. With fleetSize 0 the counts are no-ops:
// the infinite fleet.

// waitForRobot holds an order in CREATED when no robot it may take is free,
// and reports whether it did: a pinned order waits for its own robot, and an
// unpinned one skips robots that are faulted or carrying a bin (eligibleFree).
// The infinite fleet holds only a pinned order here (robotFor mints for the
// rest), and that wait stays out of the queue metrics, which are zero for the
// infinite fleet.
func (d *Driver) waitForRobot(now time.Time, vid, vehicle string, p *orderProgress) bool {
	if d.robotFor(vehicle) {
		return false
	}
	if d.fleetSize > 0 {
		d.enqueue(now, p)
	}
	if vehicle != "" && !d.pinWaitLogged[vid] {
		d.pinWaitLogged[vid] = true
		log.Printf("[sim] order %s is pinned to %s and waits for it (busy, faulted or not in the fleet)",
			vid, vehicle)
	}
	p.deadline = now.Add(time.Second)
	return true
}

// enqueue marks an order as waiting for a free robot. Idempotent across the
// ticks it spends queued (queuedSince is set once).
func (d *Driver) enqueue(now time.Time, p *orderProgress) {
	if p.queuedSince.IsZero() {
		p.queuedSince = now
		d.queuedCount++
		if d.queuedCount > d.maxQueued {
			d.maxQueued = d.queuedCount
		}
	}
}

// dequeue clears the waiting marker when an order leaves CREATED.
func (d *Driver) dequeue(p *orderProgress) {
	if !p.queuedSince.IsZero() {
		p.queuedSince = time.Time{}
		d.queuedCount--
	}
}

// busyRobots names the robots an order holds.
func (d *Driver) busyRobots() map[string]bool {
	busy := make(map[string]bool, len(d.progress))
	for _, p := range d.progress {
		if p.robotID != "" {
			busy[p.robotID] = true
		}
	}
	return busy
}

// publishFleet copies the pool into the snapshot readers see.
//
// BOTH HALVES, and that is the point. The free robots are as much a part of
// the fleet as the busy ones — a board that shows only robots currently
// holding an order shows a fleet that shrinks to nothing when the plant goes
// quiet, and every gate that asks "is there a robot that could take this"
// answers no.
func (d *Driver) publishFleet() {
	snap := make([]FleetRobot, 0, len(d.freeRobots)+len(d.progress))
	for id := range d.busyRobots() {
		snap = append(snap, FleetRobot{ID: id, Busy: true})
	}
	for _, id := range d.freeRobots {
		snap = append(snap, FleetRobot{ID: id, Busy: false})
	}
	sort.Slice(snap, func(i, j int) bool { return snap[i].ID < snap[j].ID })

	d.fleetMu.Lock()
	d.fleetSnap = snap
	d.fleetMu.Unlock()
}

// Fleet returns the simulated fleet as of the last tick. Safe from any
// goroutine; nil before the driver's first step.
//
// Busy is the tick's snapshot; deck, position and fault are read LIVE, so a
// toggle set from the dev routes shows on the very next read rather than a
// tick later.
func (d *Driver) Fleet() []FleetRobot {
	d.fleetMu.RLock()
	out := append([]FleetRobot(nil), d.fleetSnap...)
	d.fleetMu.RUnlock()

	d.robots.mu.Lock()
	defer d.robots.mu.Unlock()
	for i := range out {
		id := out[i].ID
		if f := d.robots.floor[id]; f != nil {
			out[i].At, out[i].Last = f.named(), f.last
			if f.blank {
				out[i].Last = ""
			}
			out[i].X, out[i].Y = f.place(id)
			out[i].HeldBy, out[i].Unlock = f.by, f.unlock()
			out[i].Connected, out[i].Placed = !f.silent, !f.blank
		}
		out[i].Loaded = d.robots.loaded[id]
		out[i].Fault = d.robots.fault[id]
	}
	return out
}

// eligibleFree returns the index in freeRobots of the robot an order may take,
// or -1: one the fleet can drive (fleetDrives) and that is not faulted. A
// pinned order may take only its own robot, and a loaded deck does not stop it,
// because the pinned order is the one that unloads it. An unpinned order takes
// the first (longest-idle) one carrying no bin: handing a fresh pickup to a
// robot with a bin already on its deck is a lift onto a full jack.
func (d *Driver) eligibleFree(vehicle string) int {
	for i, id := range d.freeRobots {
		if d.robots.faulted(id) || !d.robots.fleetDrives(id) {
			continue
		}
		if id == vehicle || (vehicle == "" && !d.robots.deckLoaded(id)) {
			return i
		}
	}
	return -1
}

// robotFor reports whether an order pinned to vehicle ("" = any) can take a
// robot this tick. The infinite fleet can always supply an unpinned order —
// acquireRobot mints — but never invents a pinned robot: a pin names a robot
// that must already exist.
func (d *Driver) robotFor(vehicle string) bool {
	if d.eligibleFree(vehicle) >= 0 {
		return true
	}
	return vehicle == "" && d.fleetSize <= 0
}

// acquireRobot takes a robot from the pool and records its ID on the order.
// The caller has already confirmed via robotFor that one is available; for the
// infinite fleet with no eligible free robot, the pool grows by one name.
func (d *Driver) acquireRobot(p *orderProgress, vehicle string) {
	i := d.eligibleFree(vehicle)
	if i < 0 {
		d.freeRobots = append(d.freeRobots, d.mintRobot())
		i = len(d.freeRobots) - 1
	}
	p.robotID = d.freeRobots[i]
	d.freeRobots = append(d.freeRobots[:i], d.freeRobots[i+1:]...)

	if d.fleetSize <= 0 {
		return
	}
	d.robotsInUse++
	if d.robotsInUse > d.maxInUse {
		d.maxInUse = d.robotsInUse
	}
}

// releaseRobot returns a held robot to the back of the pool.
func (d *Driver) releaseRobot(p *orderProgress) {
	if p.robotID == "" {
		return
	}
	d.freeRobots = append(d.freeRobots, p.robotID)
	p.robotID = ""
	if d.fleetSize > 0 {
		d.robotsInUse--
	}
}

// markDone moves an order to the terminal driver phase, releasing any robot it
// held and clearing any queue marker — so robot/queue accounting can never leak
// on a fault, finish, or engine-side cancellation.
func (d *Driver) markDone(p *orderProgress) {
	d.releaseRobot(p)
	d.dequeue(p)
	p.phase = phaseDone
}

// accrue integrates the finite-fleet metrics over the interval since the last
// step. robotsInUse/queuedCount are constant across [lastMetric, now] — they
// only change inside advance, after this call — so a left-Riemann sum is exact.
func (d *Driver) accrue(now time.Time) {
	if d.lastMetric.IsZero() {
		d.lastMetric = now
		return
	}
	dt := now.Sub(d.lastMetric)
	if dt <= 0 {
		return
	}
	d.robotBusy += time.Duration(d.robotsInUse) * dt
	d.queueWait += time.Duration(d.queuedCount) * dt
	d.elapsed += dt
	d.lastMetric = now
}

// FleetMetrics is a snapshot of finite-fleet utilization for robot sizing.
// Zero-valued for the infinite fleet (fleet_size unset).
type FleetMetrics struct {
	FleetSize       int
	Elapsed         time.Duration // simulated time integrated since the first step
	RobotBusyTime   time.Duration // Σ robot-busy time (∫ robotsInUse dt)
	Utilization     float64       // RobotBusyTime / (FleetSize × Elapsed), 0..1
	QueueWaitTotal  time.Duration // Σ order-time spent waiting for a robot
	OrdersQueuedNow int           // orders currently waiting for a robot
	MaxRobotsInUse  int           // peak concurrent robots in use
	MaxQueued       int           // peak concurrent queue depth
}

// Metrics returns the current finite-fleet snapshot for the sizing loops. Call
// it from the driver goroutine or after the driver has stopped — the fields are
// not lock-protected (the driver is deliberately single-goroutine).
func (d *Driver) Metrics() FleetMetrics {
	m := FleetMetrics{
		FleetSize:       d.fleetSize,
		Elapsed:         d.elapsed,
		RobotBusyTime:   d.robotBusy,
		QueueWaitTotal:  d.queueWait,
		OrdersQueuedNow: d.queuedCount,
		MaxRobotsInUse:  d.maxInUse,
		MaxQueued:       d.maxQueued,
	}
	if d.fleetSize > 0 && d.elapsed > 0 {
		m.Utilization = float64(d.robotBusy) / (float64(d.fleetSize) * float64(d.elapsed))
	}
	return m
}

// faultResult is what a fault roll means for the attempt in flight. The
// FAILED report is a DriveState like any other, so it can defer too.
type faultResult int

const (
	faultNone     faultResult = iota // no fault drawn — proceed with the transition
	faultDeferred                    // FAILED drawn, but the report deferred — hold and retry
	faultDone                        // FAILED committed — the order is done failing
)

// faultOrDefer rolls the fault die (no value drawn while failRate<=0, so the
// zero-fault path keeps a clean jitter-only draw sequence) and, when it says
// fail, reports FAILED to the backend. The FAILED report is a DriveState like
// any other, so it can defer too:
//
//   - faultNone: no fault drawn — the caller proceeds with its transition.
//   - faultDone: FAILED committed; the caller marks the order done.
//   - faultDeferred: FAILED drawn but its report did not land — the order is
//     latched on pendingFault and parked for this tick; the caller returns.
//
// The die is NOT re-rolled on the retry: retryPendingFault re-reports the
// already-drawn verdict, so a resolver outage cannot flip a drawn fault into
// a clean run or burn extra PRNG draws.
func (d *Driver) faultOrDefer(vid string, p *orderProgress, now time.Time) faultResult {
	if d.failRate <= 0 {
		return faultNone
	}
	if d.rng.Float64() >= d.failRate {
		return faultNone
	}
	if _, _, dfr := d.sim.DriveState(vid, "FAILED"); dfr {
		p.pendingFault = true
		d.holdDeferred(p, now)
		return faultDeferred
	}
	return faultDone
}

// retryPendingFault re-reports a FAILED whose report deferred; true
// when the order is (still) in this routine's care and the caller must hold.
// When the report lands the order is done; the caller never learns which.
func (d *Driver) retryPendingFault(vid string, p *orderProgress, now time.Time) bool {
	if !p.pendingFault {
		return false
	}
	if _, _, dfr := d.sim.DriveState(vid, "FAILED"); dfr {
		d.holdDeferred(p, now)
		return true
	}
	p.pendingFault = false
	d.markDone(p)
	return true
}

// holdDeferred parks an order whose in-flight transition deferred:
// no phase advance, no commit, and a retry when the re-armed deadline fires.
// The fleet-full arm in phaseCreated is the same shape. The re-arm
// deliberately does NOT draw from the PRNG — a retry is not a new move, and
// a deferral must stay as cheap to the draw sequence as a queued wait is.
func (d *Driver) holdDeferred(p *orderProgress, now time.Time) {
	p.deadline = now.Add(time.Second)
}

// nextDeadline returns now + the time for one move. With transit_min/_max set
// it draws a uniform time in [min,max), one PRNG draw. Otherwise it is base
// transit × (1 ± jitter): one draw when jitter>0, none when jitter==0.
func (d *Driver) nextDeadline(now time.Time) time.Time {
	if d.transitMin > 0 && d.transitMax > d.transitMin {
		span := d.transitMax - d.transitMin
		return now.Add(d.transitMin + time.Duration(d.rng.Float64()*float64(span)))
	}
	factor := 1.0
	if d.jitter > 0 {
		factor += d.jitter * (2*d.rng.Float64() - 1) // [1-jitter, 1+jitter)
	}
	return now.Add(time.Duration(float64(d.transit) * factor))
}

// gcProgress drops bookkeeping for orders the simulator has evicted, so the
// progress map stays bounded over long soaks.
func (d *Driver) gcProgress() {
	for vid, p := range d.progress {
		if !d.sim.HasOrder(vid) {
			// Defensive: a terminal order already released via markDone, but
			// never leak a robot or queue slot if one is reaped mid-flight.
			d.releaseRobot(p)
			d.dequeue(p)
			delete(d.progress, vid)
			delete(d.pinWaitLogged, vid)
		}
	}
}

// unresolvableHoldAfter is how long a position hold behind a blocker an order
// owns may run before the driver says it is not a queue. Simulated time, like
// every driver duration, so it means the same at every speed. A genuine queue
// is bounded by the owning order's remaining transit (15-20 simulated seconds
// in shingocore.dev.yaml), and the longest seen cleared inside a minute.
// PIN: TestUnresolvableHoldAfter_CannotFireOnAGenuineQueue
const unresolvableHoldAfter = 5 * time.Minute

// holdForPosition reports whether the order is held this tick at location, so
// the caller must not advance it: the plant's one-bin-per-node invariant, asked
// of the installed PositionGate. A robot cannot lower a bin onto an occupied
// position, so it stalls until the position clears; a timer alone "delivers"
// onto it, and Core evicts a good bin as a ghost (engine/position_gate_test.go).
// A hold that never clears is a deadlock the sim has found, surfaced and not
// released: a release would invent a recovery the plant does not have. With no
// gate, blocks complete on the timer. A held order re-checks each tick with no
// PRNG draw. PIN: TestNotAQueueKeepsTheBoundWhenAnOrderOwnsTheBlocker
func (d *Driver) holdForPosition(now time.Time, vid, location, action string, p *orderProgress) bool {
	g := d.sim.PositionGate()
	if g == nil || location == "" {
		return false
	}
	hold := g.CanEnterPosition(vid, location, action)
	if !hold.Held {
		if p.heldAt != "" {
			log.Printf("[sim] order %s resumed at %s (position cleared)", vid, p.heldAt)
			p.heldAt = ""
		}
		return false
	}
	if p.heldAt != location {
		log.Printf("[sim] order %s HOLDING at %s — %s (a robot cannot place onto an occupied position)",
			vid, location, hold.Reason)
		p.heldAt = location
		p.heldSince = now
		p.heldWarned = false
	}
	// Say once that the hold is not a queue: at once behind a blocker nobody
	// claims (nothing will move it, so the order never ends and its cell,
	// lineside position and robot are lost for the run), after
	// unresolvableHoldAfter behind an owned one, which may still be a queue.
	// PIN: TestNotAQueueFiresImmediatelyWhenNobodyOwnsTheBlocker
	if !p.heldWarned && (hold.BlockerClaimedBy == nil || now.Sub(p.heldSince) >= unresolvableHoldAfter) {
		p.heldWarned = true
		log.Printf("[sim] order %s HAS BEEN HOLDING AT %s FOR %s AND IS NOT A QUEUE — %s. "+
			"Nothing is scheduled to move that bin, so this order never terminates: the cell it is "+
			"serving never swaps again, its lineside position is lost for the run, and the robot stays "+
			"assigned to it. See ISSUE-sim-position-hold-deadlock-2026-09-06.md",
			vid, location, now.Sub(p.heldSince).Round(time.Second), hold.Reason)
	}
	// Re-check on the next tick. Deliberately does NOT draw from the PRNG, so the
	// seeded draw sequence stays identical for any order that never has to hold.
	p.deadline = now.Add(time.Second)
	return true
}
