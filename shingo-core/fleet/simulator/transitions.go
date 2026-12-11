package simulator

import (
	"log"
)

// StateTransition records a single vendor state change for a simulated order.
type StateTransition struct {
	VendorOrderID string
	OldState      string
	NewState      string
	MappedStatus  string // the dispatch status this maps to
	// Deferred is true when the transition did not happen: the resolver could
	// not map the vendor id yet, so the state has not advanced and nothing was
	// emitted. The driver (or the test) retries.
	Deferred bool
}

// DriveState moves a simulated order to newState and returns the old state,
// the mapped dispatch status, and whether the transition deferred. Wired into
// an Engine (InitTracker), it resolves the vendor ID before it commits and
// emits OrderStatusChanged after, outside the lock: the EventBus calls
// subscribers synchronously, and one that reads the simulator would deadlock.
// A resolver miss defers: the state does not advance, nothing emits,
// mappedStatus is "" and the caller retries, as rds.Poller keeps its tracked
// state and retries on the same miss. A miss committed anyway would be a lost
// transition that leaves no trace. An unknown order returns empty strings.
// PIN: TestDriveState_UnresolvableTransitionIsHeld
func (s *SimulatorBackend) DriveState(vendorOrderID, newState string) (oldState, mappedStatus string, deferred bool) {
	s.mu.Lock()
	order, ok := s.orders[vendorOrderID]
	if !ok {
		s.mu.Unlock()
		return "", "", false
	}
	oldState = order.state
	if !isTransitionLocked(order, newState) {
		// Not a transition — nothing to resolve, commit, emit or defer.
		s.mu.Unlock()
		return oldState, mapStateInternal(newState), false
	}
	emitter := s.emitter
	resolver := s.resolver
	if emitter == nil || resolver == nil {
		// Unwired backend (a test drives transitions and emits on the bus
		// itself): commit in place. No resolver can miss, so nothing defers.
		s.commitStateLocked(order, newState)
		s.mu.Unlock()
		return oldState, mapStateInternal(newState), false
	}
	// AN ORDER WITH NO BIN TASK MOVES NO BINS: its transitions have nothing to
	// resolve against Core's rows — the maintenance call-over's orderless door
	// drives a point with no order row and no cart on purpose — so they commit
	// without the resolver. A deferral here would hold the mission forever,
	// because no Core order row will ever exist for it to resolve to, and the
	// robot would stand busy on a mission nothing can advance or release.
	if orderCarriesNoBinTask(order) {
		s.commitStateLocked(order, newState)
		s.mu.Unlock()
		return oldState, mapStateInternal(newState), false
	}
	s.mu.Unlock()

	orderID, err := resolver.ResolveVendorOrderID(vendorOrderID)
	if err != nil {
		// Hold the transition, don't drop it: the state does not advance and
		// the caller retries, as the RDS poller does.
		log.Printf("simulator: deferred %s → %s for %s: no Core order resolves to it yet, will retry (%v)",
			oldState, newState, vendorOrderID, err)
		return oldState, "", true
	}

	// Re-validate before committing: the order may have been cancelled, moved
	// on or evicted while the lock was dropped to resolve. A stale attempt
	// must neither commit nor emit — driving a transition at a since-cancelled
	// order would resurrect it on Edge.
	s.mu.Lock()
	order, ok = s.orders[vendorOrderID]
	if !ok || order.state != oldState || !isTransitionLocked(order, newState) {
		current := "gone"
		if ok {
			current = order.state
		}
		s.mu.Unlock()
		log.Printf("simulator: voided %s → %s for %s: the order moved to %s while the attempt was in flight",
			oldState, newState, vendorOrderID, current)
		return oldState, "", false
	}
	s.commitStateLocked(order, newState)
	mappedStatus = mapStateInternal(newState)
	s.mu.Unlock()

	// Emit after the commit, outside the lock. The state is on record before
	// any subscriber runs, and the event never describes a transition the
	// vendor did not take.
	emitter.EmitOrderStatusChanged(orderID, vendorOrderID, oldState, newState, "", "", nil)
	return
}

// DriveStateWithRobot is DriveState with the robot ID a real fleet puts on
// every status event, recorded on the order (OrderVehicle). It reaches the
// engine's handleVendorStatusChange (effectiveRobotID), the robot persistence
// and clobber-prevention paths DriveState's empty robot cannot. A deferral is
// DriveState's; the simulator does not keep the robot ID across the retry, so
// the caller re-supplies it, as the driver holds orderProgress.robotID.
// PIN: TestDriveStateWithRobot_UnresolvableTransitionIsHeld
func (s *SimulatorBackend) DriveStateWithRobot(vendorOrderID, newState, robotID string) (oldState, mappedStatus string, deferred bool) {
	s.mu.Lock()
	order, ok := s.orders[vendorOrderID]
	if !ok {
		s.mu.Unlock()
		return "", "", false
	}
	oldState = order.state
	if !isTransitionLocked(order, newState) {
		// Not a transition — nothing to resolve, commit, emit or defer.
		s.mu.Unlock()
		return oldState, mapStateInternal(newState), false
	}
	emitter := s.emitter
	resolver := s.resolver
	if emitter == nil || resolver == nil {
		// Unwired backend: commit in place, as DriveState's unwired arm does.
		s.commitStateLocked(order, newState)
		order.assignRobot(robotID)
		s.mu.Unlock()
		return oldState, mapStateInternal(newState), false
	}
	// The binTask-less bypass, as DriveState's: an orderless mission has
	// nothing to resolve against Core's rows, and holding it would strand the
	// robot on a mission nothing can advance or release.
	if orderCarriesNoBinTask(order) {
		s.commitStateLocked(order, newState)
		order.assignRobot(robotID)
		s.mu.Unlock()
		return oldState, mapStateInternal(newState), false
	}
	s.mu.Unlock()

	orderID, err := resolver.ResolveVendorOrderID(vendorOrderID)
	if err != nil {
		// Same hold-don't-drop as DriveState: the state does not advance, the
		// caller retries. Retrying re-supplies the robot ID from the caller's
		// own progress bookkeeping.
		log.Printf("simulator: deferred %s → %s for %s (robot %s): no Core order resolves to it yet, will retry (%v)",
			oldState, newState, vendorOrderID, robotID, err)
		return oldState, "", true
	}

	// Re-validate: same supersede window as DriveState.
	s.mu.Lock()
	order, ok = s.orders[vendorOrderID]
	if !ok || order.state != oldState || !isTransitionLocked(order, newState) {
		current := "gone"
		if ok {
			current = order.state
		}
		s.mu.Unlock()
		log.Printf("simulator: voided %s → %s for %s (robot %s): the order moved to %s while the attempt was in flight",
			oldState, newState, vendorOrderID, robotID, current)
		return oldState, "", false
	}
	s.commitStateLocked(order, newState)
	order.assignRobot(robotID)
	mappedStatus = mapStateInternal(newState)
	s.mu.Unlock()

	// Emit after the commit, outside the lock — same discipline as DriveState:
	// the state is on record before any subscriber runs.
	emitter.EmitOrderStatusChanged(orderID, vendorOrderID, oldState, newState, robotID, "", nil)
	return
}

// DriveSimpleLifecycle drives an order RUNNING then FINISHED, with no WAITING,
// the shape of a simple retrieve, and returns each step. A deferred step is
// recorded with Deferred=true and an empty MappedStatus, and the next step is
// still tried: with no clock it cannot wait out a deferral, so the caller reads
// Deferred and retries if its scenario needs to. An unknown order returns nil.
func (s *SimulatorBackend) DriveSimpleLifecycle(vendorOrderID string) []StateTransition {
	s.mu.RLock()
	_, ok := s.orders[vendorOrderID]
	s.mu.RUnlock()
	if !ok {
		return nil
	}

	steps := []string{"RUNNING", "FINISHED"}
	var transitions []StateTransition
	for _, newState := range steps {
		oldState, mappedStatus, deferred := s.DriveState(vendorOrderID, newState)
		transitions = append(transitions, StateTransition{
			VendorOrderID: vendorOrderID,
			OldState:      oldState,
			NewState:      newState,
			MappedStatus:  mappedStatus,
			Deferred:      deferred,
		})
	}
	return transitions
}

// isTransitionLocked reports whether driving order to newState is a transition
// the fleet would report. A changed state is. WAITING -> WAITING is one only
// after a release sent the robot on to its next wait (awaitingNextWait): the
// robot left and parked again, and the RUNNING between was never seen. The
// RDS poller applies the same rule (rds.Poller.ExpectNextWait).
func isTransitionLocked(order *simulatedOrder, newState string) bool {
	if order.state != newState {
		return true
	}
	return newState == "WAITING" && order.awaitingNextWait
}

// assignRobot records the robot an order was driven with. Caller holds s.mu.
func (o *simulatedOrder) assignRobot(robotID string) {
	if robotID != "" {
		o.assigned = robotID
	}
}

// commitStateLocked records a transition. Any committed transition answers
// the release that armed awaitingNextWait. Caller holds s.mu.
func (s *SimulatorBackend) commitStateLocked(order *simulatedOrder, newState string) {
	order.state = newState
	order.awaitingNextWait = false
	s.stampTerminalLocked(order, newState)
}

// orderCarriesNoBinTask reports whether none of the order's blocks name a bin
// task: such an order moves no bins, so its transitions have nothing to
// resolve against Core's rows (the maintenance call-over's orderless door).
func orderCarriesNoBinTask(o *simulatedOrder) bool {
	for _, b := range o.blocks {
		if b.binTask != "" {
			return false
		}
	}
	return true
}
