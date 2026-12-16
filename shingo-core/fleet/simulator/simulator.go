// Package simulator is an in-memory fleet.Backend. It keeps every order and
// block Core sends it, so a test can read what a real fleet would have been
// sent, and it drives orders through the vendor's states (CREATED, RUNNING,
// WAITING, FINISHED, FAILED, STOPPED) with no robot or RDS server. Under
// -tags sim its Driver advances them on a clock: that is Core's sim mode
// (cmd/shingocore's newSimBackend).
//
//	sim := simulator.New()
//	d := dispatch.NewDispatcher(db, sim, emitter, "core", "dispatch", nil)
//	// ... submit orders, then inspect:
//	view := sim.GetOrderByIndex(0)
//	for _, b := range view.Blocks {
//	    assert.Equal(t, "JackLoad", b.BinTask)  // or JackUnload
//	}
package simulator

import (
	"fmt"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"sync/atomic"
	"time"

	"shingo/protocol/clock"
	"shingo/protocol/lockcheck"
	"shingocore/fleet"
	"shingocore/internal/lockorder"
	"shingocore/rds"
)

// simulatedOrder is the in-memory representation of a fleet order.
type simulatedOrder struct {
	vendorOrderID string
	state         string // vendor state: CREATED, RUNNING, WAITING, FINISHED, FAILED, STOPPED
	priority      int
	complete      bool // false for staged orders until ReleaseOrder
	// robotGroup is the SEER robot-dispatch group the order asked for: which
	// robots may take it. The simulator does not act on it, but records it
	// because it is a capability (the wrong group is a 600 kg robot sent for a
	// 1500 kg load), so a test can assert it. Read via RobotGroupFor.
	robotGroup string
	// vehicle is the robot the order was pinned to (CreateOrderRequest.Vehicle),
	// or "" for any robot. The driver honours it: a pinned order waits for that
	// robot rather than taking a free one, because a carried-bin return is
	// pinned to the robot carrying the bin (dispatch's pinnedVehicleFor), and no
	// other robot can unload that deck.
	vehicle string
	// assigned is the robot the order was last driven with
	// (DriveStateWithRobot), the simulator's answer to which robot holds it
	// (OrderVehicle). "" until then.
	assigned string
	blocks   []simulatedBlock
	// terminalAt is when the order first entered a terminal state
	// (FINISHED/STOPPED/FAILED); zero until then. The driver's eviction
	// sweep deletes terminal orders older than a retention window.
	terminalAt time.Time
	// awaitingNextWait is set when a release appends blocks and leaves the
	// order open: the robot has been sent on to its next wait. A real fleet
	// can read WAITING both before and after that segment when the RUNNING
	// between them falls inside one poll, so WAITING -> WAITING counts as a
	// transition exactly once while this is set. Cleared by any committed
	// transition.
	awaitingNextWait bool
}

type simulatedBlock struct {
	blockID  string
	location string
	binTask  string
	// action is the block's fleet.OrderBlock.Action, Core's own label for what it
	// does: the deck and the position gate read it, never the binTask.
	action string
}

// SimulatorBackend implements fleet.TrackingBackend with in-memory order tracking.
// All orders, blocks, and bin tasks are stored in memory for test inspection.
// When wired into an Engine via InitTracker, DriveState emits events
// automatically through the event pipeline.
type SimulatorBackend struct {
	mu       lockcheck.RWMutex[lockorder.Simulator]
	orders   map[string]*simulatedOrder // vendorOrderID → order
	orderSeq []string                   // creation order
	// settled is the tombstone set: every vendorOrderID this backend held and
	// evicted after it reached a terminal state. It lets a map miss say which
	// miss it is: an order that settled and was reaped (moot) or one this
	// backend never issued (ReleaseOrder's error). A minted ID is never reused
	// (PIN: TestOrderIDsAreMonotonicAndNeverReused), so a later order should
	// not shadow a tombstone.
	settled  map[string]struct{}
	seq      atomic.Int64 // monotonic order-ID source: a minted ID is never reused, so eviction is safe
	opts     Options
	clk      clock.Clock           // stamps terminalAt + (via driver) times transitions
	emitter  fleet.TrackerEmitter  // set by InitTracker
	resolver fleet.OrderIDResolver // set by InitTracker
	posGate  fleet.PositionGate    // set by SetPositionGate; nil = no occupancy model
	// driver holds the *Driver in sim builds. Typed `any` so the package still
	// compiles without the sim tag, where nothing assigns or reads it — which is
	// exactly why `unused` fires here on the default build. CI lints untagged, so
	// the suppression is load-bearing, not cosmetic.
	driver any //nolint:unused // set by NewDriverFromConfig / read by typedDriver, both sim-tagged (driver_lifecycle_sim.go)
	// table is the simulated jack tables (table_turn.go).
	table simTable
}

// New creates a SimulatorBackend with the given options.
func New(opts ...Option) *SimulatorBackend {
	s := &SimulatorBackend{
		orders:  make(map[string]*simulatedOrder),
		settled: make(map[string]struct{}),
		clk:     clock.Real(),
	}
	s.table.init()
	for _, o := range opts {
		o(&s.opts)
	}
	if s.opts.clk != nil {
		s.clk = s.opts.clk
	}
	return s
}

// isEvictableTerminal reports whether a vendor state is terminal for eviction
// purposes. Note this intentionally includes FAILED, unlike the public
// IsTerminalState (which the dispatch state machine keys on and which omits
// FAILED) — a failed sim order is just as dead and should be reaped.
func isEvictableTerminal(vendorState string) bool {
	st := rds.OrderState(vendorState)
	return st.IsTerminal() || st == rds.StateFailed
}

// stampTerminalLocked records when an order first becomes terminal. Caller must
// hold s.mu. Idempotent — only the first terminal transition is stamped.
func (s *SimulatorBackend) stampTerminalLocked(o *simulatedOrder, newState string) {
	if isEvictableTerminal(newState) && o.terminalAt.IsZero() {
		o.terminalAt = s.clk.Now()
	}
}

// EvictTerminalBefore removes every order that entered a terminal state before
// the cutoff, leaving its tombstone, and returns the count removed. The
// driver's step calls it so the order map stays bounded over a long run. A
// minted ID is never reused (PIN: TestOrderIDsAreMonotonicAndNeverReused), so
// a later order cannot collide with an evicted one.
func (s *SimulatorBackend) EvictTerminalBefore(cutoff time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.orderSeq[:0:0] // new backing array; don't alias the old slice
	evicted := 0
	for _, id := range s.orderSeq {
		o, ok := s.orders[id]
		if !ok {
			continue
		}
		if !o.terminalAt.IsZero() && o.terminalAt.Before(cutoff) {
			delete(s.orders, id)
			// The tombstone lets a later release read as moot, not as never
			// issued (ReleaseOrder).
			s.settled[id] = struct{}{}
			evicted++
			continue
		}
		kept = append(kept, id)
	}
	s.orderSeq = kept
	return evicted
}

// --- fleet.Backend implementation ---

// CreateOrder is fleet.Backend's create. It stores the order with the
// request's blocks; req.Complete picks the lifecycle: true finishes the order
// once its blocks finish, false stages it, with blocks appended later by
// ReleaseOrder, the same split a SEER fleet sees. An empty req.OrderID gets a
// minted sim-N. WithCreateFailure, or SetCreateFails in a sim build, refuses.
func (s *SimulatorBackend) CreateOrder(req fleet.CreateOrderRequest) (fleet.TransportOrderResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.opts.failOnCreate || s.createRefused() {
		return fleet.TransportOrderResult{}, fmt.Errorf("simulator: injected create failure")
	}

	vendorID := req.OrderID
	if vendorID == "" {
		vendorID = fmt.Sprintf("sim-%d", s.seq.Add(1))
	}

	order := &simulatedOrder{
		vendorOrderID: vendorID,
		state:         "CREATED",
		priority:      req.Priority,
		complete:      req.Complete,
		robotGroup:    req.RobotGroup,
		vehicle:       req.Vehicle,
	}
	for _, b := range req.Blocks {
		order.blocks = append(order.blocks, simulatedBlock{
			blockID:  b.BlockID,
			location: b.Location,
			binTask:  b.BinTask,
			action:   b.Action,
		})
	}
	s.orders[vendorID] = order
	s.orderSeq = append(s.orderSeq, vendorID)
	return fleet.TransportOrderResult{VendorOrderID: vendorID}, nil
}

// ReleaseOrder appends blocks to a staged order; complete=false keeps it
// staged, so the robot dwells at its next wait. A miss is answered as a real
// RDS answers it: an order that settled (terminal, or evicted with its
// tombstone) takes the release as moot, nil; an ID this backend never issued
// is an error, so the caller records no append that did not happen.
// PIN: TestReleaseOrderRefusesAfterTheBackendForgets
// PIN: TestReleaseOrderSettledAndEvictedStaysIdempotent
//
// A segment the order already holds any block id of is refused, adding none
// of it (fleet.RefuseHeld), as the vendor documents for addBlocks. A sim build
// can be switched to take it anyway, as a fleet that does not compare would
// (acceptHeld, deck_sim.go).
// PIN: TestReleaseOrder_ARepeatedBlockIDIsRefused
func (s *SimulatorBackend) ReleaseOrder(vendorOrderID string, blocks []fleet.OrderBlock, complete bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	order, ok := s.orders[vendorOrderID]
	if !ok {
		if _, wasSettled := s.settled[vendorOrderID]; wasSettled {
			// Settled and evicted, typically a complex order the fault model
			// failed while Core's release was on its way. Its terminal status
			// already reached Core, so the release is moot.
			return nil
		}
		return fleet.NotSent(fmt.Errorf("simulator: order %s was never issued by this backend (no mission to release)", vendorOrderID))
	}
	if isEvictableTerminal(order.state) {
		// The same moot case before eviction: terminal, so the blocks cannot apply.
		return nil
	}
	if err := fleet.RefuseHeld(vendorOrderID, order.heldLocked(), blocks); err != nil && !s.acceptHeld(vendorOrderID, blocks, err) {
		if ans, _ := fleet.AsHeld(err); ans.Held == fleet.HeldAll && !complete {
			order.awaitingNextWait = true // as the adapter arms its poller
		}
		return err
	}
	// A sim build can answer a timeout here (appendTimeout, deck_sim.go); every
	// other build takes the blocks and answers nil.
	take, err := s.appendTimeout(vendorOrderID, blocks, complete)
	if take {
		order.takeLocked(blocks, complete)
	}
	return err
}

// takeLocked puts a segment on the order as the fleet takes it: complete closes
// the order, and an open one's robot is sent on to its next wait
// (awaitingNextWait). Caller holds s.mu.
func (o *simulatedOrder) takeLocked(blocks []fleet.OrderBlock, complete bool) {
	for _, b := range blocks {
		o.blocks = append(o.blocks, simulatedBlock{
			blockID:  b.BlockID,
			location: b.Location,
			binTask:  b.BinTask,
			action:   b.Action,
		})
	}
	o.complete = complete
	o.awaitingNextWait = !complete && len(blocks) > 0
}

// heldLocked is the order's blocks as the fleet reports them, finished ones
// included. Caller holds s.mu.
func (o *simulatedOrder) heldLocked() []fleet.HeldBlock {
	held := make([]fleet.HeldBlock, len(o.blocks))
	for i, b := range o.blocks {
		held[i] = fleet.HeldBlock{ID: b.blockID, Location: b.location, BinTask: b.binTask}
	}
	return held
}

// HeldBlocks is fleet.SegmentReader: every block the order holds, as a real
// fleet's order detail lists them. An order this backend never issued, or has
// evicted, is an error: there is nothing to read.
func (s *SimulatorBackend) HeldBlocks(vendorOrderID string) ([]fleet.HeldBlock, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	order, ok := s.orders[vendorOrderID]
	if !ok {
		return nil, fmt.Errorf("simulator: order %s is not held by this backend", vendorOrderID)
	}
	return order.heldLocked(), nil
}

// CancelOrder sets the order state to STOPPED.
//
// In a sim build the dev routes can make it refuse instead (cancelRefused,
// deck_sim.go): the order is left exactly as it was — RUNNING, robot busy — as
// a vendor terminate that did not take. Every other build answers false there.
func (s *SimulatorBackend) CancelOrder(vendorOrderID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	order, ok := s.orders[vendorOrderID]
	if !ok {
		return fmt.Errorf("simulator: order %s not found", vendorOrderID)
	}
	if s.cancelRefused() {
		return fmt.Errorf("simulator: injected cancel refusal for order %s (cancel-fails is on)", vendorOrderID)
	}
	order.state = "STOPPED"
	s.stampTerminalLocked(order, "STOPPED")
	return nil
}

// SetOrderPriority updates the order's priority value.
func (s *SimulatorBackend) SetOrderPriority(vendorOrderID string, priority int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if order, ok := s.orders[vendorOrderID]; ok {
		order.priority = priority
		return nil
	}
	return fmt.Errorf("simulator: order %s not found", vendorOrderID)
}

// Ping returns nil.
func (s *SimulatorBackend) Ping() error {
	return nil
}

// Name returns "Simulator".
func (s *SimulatorBackend) Name() string { return "Simulator" }

// RobotGroupFor returns the robot-dispatch group an order was created with, and
// whether the order is known. Test-facing: the simulator does not act on the
// group, and this makes it assertable. The group is a capability (which robots
// may take the job), and getting it right is invisible without a read-back.
func (s *SimulatorBackend) RobotGroupFor(vendorOrderID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.orders[vendorOrderID]
	if !ok {
		return "", false
	}
	return o.robotGroup, true
}

// MapState translates vendor states to dispatch status strings through the
// same map the SEER RDS adapter reads (rds.OrderState.CoreStatus).
func (s *SimulatorBackend) MapState(vendorState string) string {
	return mapStateInternal(vendorState)
}

// IsTerminalState is rds.OrderState.IsTerminal: FINISHED and STOPPED. Not
// FAILED: that maps to faulted, which Core treats as a non-terminal grace
// state.
func (s *SimulatorBackend) IsTerminalState(vendorState string) bool {
	return rds.OrderState(vendorState).IsTerminal()
}

// Reconfigure is a no-op for the simulator.
func (s *SimulatorBackend) Reconfigure(_ fleet.ReconfigureParams) {}

// mapStateInternal is a pure function that translates vendor states to dispatch
// status strings. Extracted from MapState so that DriveState can call it while
// holding the write lock without risk of lock reentrancy.
func mapStateInternal(vendorState string) string {
	if st, ok := rds.OrderState(vendorState).CoreStatus(); ok {
		return string(st)
	}
	// The simulator only emits states it defines, so anything else is a sim
	// bug worth seeing rather than a vendor state worth tolerating.
	return "unknown"
}

// Compile-time interface check: SimulatorBackend must satisfy fleet.TrackingBackend.
// fleet.DriverStarter is checked in driver_lifecycle_sim.go (sim-only).
var (
	_ fleet.TrackingBackend = (*SimulatorBackend)(nil)
	_ fleet.SegmentReader   = (*SimulatorBackend)(nil)
	_ fleet.NextWaitArmer   = (*SimulatorBackend)(nil)
)

// ExpectNextWait is fleet.NextWaitArmer: an open order's robot is bound for its
// next wait, as after an append the simulator took (awaitingNextWait).
func (s *SimulatorBackend) ExpectNextWait(vendorOrderID, _ string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if order, ok := s.orders[vendorOrderID]; ok && !order.complete {
		order.awaitingNextWait = true
	}
}

// --- fleet.TrackingBackend implementation ---

// InitTracker stores the emitter and resolver so that DriveState can emit
// events automatically through the engine's event pipeline.
func (s *SimulatorBackend) InitTracker(emitter fleet.TrackerEmitter, resolver fleet.OrderIDResolver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emitter = emitter
	s.resolver = resolver
}

// SetPositionGate installs the one-bin-per-node occupancy model (fleet.PositionGated).
// Without it the driver completes every block on a timer and can "deliver" onto an
// occupied node, which no plant robot can do and which makes Core evict a good bin
// as a stale ghost. A nil gate is the timer alone, what unit tests use.
func (s *SimulatorBackend) SetPositionGate(g fleet.PositionGate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.posGate = g
}

// PositionGate returns the installed gate, or nil when no occupancy model is
// wired (unit tests, non-engine callers); the driver then completes blocks on
// its timer alone.
func (s *SimulatorBackend) PositionGate() fleet.PositionGate {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.posGate
}

// Tracker returns a no-op OrderTracker. The simulator does not need a poller —
// DriveState emits events directly — but the engine calls Tracker().Start()
// and Tracker().Stop() during lifecycle, so we return a safe stub.
func (s *SimulatorBackend) Tracker() fleet.OrderTracker {
	return &simTracker{}
}

// simTracker is a no-op OrderTracker for the simulator. The simulator emits
// events through DriveState rather than a background poller, so tracking
// operations are intentional no-ops.
type simTracker struct{}

func (t *simTracker) Track(vendorOrderID string)   {}
func (t *simTracker) Untrack(vendorOrderID string) {}
func (t *simTracker) ActiveCount() int             { return 0 }
func (t *simTracker) Start()                       {}
func (t *simTracker) Stop()                        {}
