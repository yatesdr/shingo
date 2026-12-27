package fulfillment

import (
	"errors"
	"fmt"
	"log"
	"shingocore/store/reservations"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/lockcheck"
	"shingocore/dispatch"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/internal/lockorder"
	"shingocore/service"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// Scanner acquires the orders in the acquiring set. One worker runs the
// passes, one at a time, when triggered: by events, and by a periodic safety
// timer. Construct it with NewScanner; the zero value is not usable.
//
// Its dependencies are the consumer-side interfaces in dispatcher.go and
// store.go, which the engine satisfies with the concrete dispatch, service and
// store types and the package's tests with fakes.
type Scanner struct {
	db         Store
	dispatcher Dispatcher
	lifecycle  Lifecycle
	finder     BinFinder
	claimer    Claimer
	sendToEdge func(msgType, stationID string, payload any) error
	// failFn fails an order and emits EventOrderFailed, so the engine's failed
	// subscribers run (engine.failOrderAndEmit; no return order is made). When
	// it is nil the order is not failed: the structural error is logged.
	failFn   func(orderID int64, code, detail string)
	logFn    func(string, ...any)
	debugLog func(string, ...any)

	// catchingUp reports that Core is still reading what waited for it
	// (HoldWhile); nil, as in most tests, is never.
	catchingUp func() bool

	scanMu lockcheck.Mutex[lockorder.Scan] // held by a pass, Door and AcquireOne
	// pushRefusedThisPass is the (group, type) resolves this pass found no slot in,
	// shared by every window's push it asks (plan.PushRefusals); nil outside a pass.
	pushRefusedThisPass plan.PushRefusals
	// overflowRefusedThisPass is the (group, type)s whose overflow this pass has asked
	// for an order parked on their room and been refused, or that name none
	// (overflowsWhileParked), guarded by scanMu; nil outside a pass. Every
	// other order parked on the same group shares the answer.
	overflowRefusedThisPass map[overflowAsk]bool

	// wake is the one slot a trigger fills and the worker (runPasses) empties.
	wake     chan struct{}
	stopChan chan struct{}
	stopOnce sync.Once
	started  atomic.Bool
	stopWait time.Duration // StopJoinLimit, shorter in a test

	// What the freeze alarm reads of the worker (WorkerStopped, RunningLong):
	// monotonic nanoseconds since born, wall time whatever the sim's clock. Each
	// mark is an atomic, so the watch takes no lock the worker could hold.
	born         time.Time
	interval     atomic.Int64 // the safety timer's, on the wall; 0 until started
	askedAt      atomic.Int64 // the first trigger no pass start has answered; 0 none
	lockWait     atomic.Bool  // the worker is waiting for the scan lock, and nothing else
	runningSince atomic.Int64 // the worker's pass running now; 0 none

	// What Stop joins: each is set before its goroutine starts and closed when
	// that ends, and is nil when it never started.
	workerDone, timerDone, bootDone chan struct{}
}

// StopJoinLimit bounds how long a stop waits for work in hand: just past the
// fleet client's default timeout (config.Defaults' rds.timeout, 10 s), so one
// fleet call in hand can finish and a hung one cannot hang the shutdown
// (TestScanner_StopGivesUpAtItsBound).
const StopJoinLimit = 12 * time.Second

// NewScanner returns a Scanner wired to its dependencies: sendFn tells a
// station (protocol.OrderAck, protocol.OrderWaybill), failFn is Scanner's
// failFn, and logFn and debugLog are the plant log and the debug stream.
func NewScanner(
	db Store,
	dispatcher Dispatcher,
	lifecycle Lifecycle,
	finder BinFinder,
	claimer Claimer,
	sendFn func(string, string, any) error,
	failFn func(orderID int64, code, detail string),
	logFn func(string, ...any),
	debugLog func(string, ...any),
) *Scanner {
	return &Scanner{
		db:         db,
		dispatcher: dispatcher,
		lifecycle:  lifecycle,
		finder:     finder,
		claimer:    claimer,
		sendToEdge: sendFn,
		failFn:     failFn,
		logFn:      logFn,
		debugLog:   debugLog,
		wake:       make(chan struct{}, 1),
		stopChan:   make(chan struct{}),
		stopWait:   StopJoinLimit,
		born:       time.Now(),
	}
}

// HoldWhile has passes send nothing while catchingUp reports true, and the
// dispatcher's doors with them (dispatch.Acquirer.CatchingUp). Whoever ends the wait
// calls Trigger. Set before the scanner starts, or under Door.
func (s *Scanner) HoldWhile(catchingUp func() bool) { s.catchingUp = catchingUp }

// CatchingUp is what HoldWhile was given.
func (s *Scanner) CatchingUp() bool { return s.catchingUp != nil && s.catchingUp() }

// mono is t on the worker marks' scale: never 0, which says "none".
func (s *Scanner) mono(t time.Time) int64 { return int64(t.Sub(s.born)) + 1 }

// WorkerStopped is how long a trigger has gone with no pass started by a
// worker that is neither running one nor waiting for the scan lock: a worker
// dead, or wedged outside the lock, while the lock still turns over. 0 until
// that is the timer's interval on the wall: the timer triggers every interval,
// so a live worker has started a pass within it. A worker that waits for the
// lock is not stopped; the probe on the lock names who holds that up.
func (s *Scanner) WorkerStopped(now time.Time) time.Duration {
	// The worker's marks are read before askedAt: a pass that ends moves
	// askedAt to its end before it clears them (passEnded).
	if s.lockWait.Load() || s.runningSince.Load() != 0 || s.stopping() {
		return 0
	}
	return s.pastInterval(now, s.askedAt.Load())
}

// RunningLong is how long the worker's pass running now has run, 0 until that
// is past the interval. It and WorkerStopped are not both non-zero in one state.
// PIN: TestScanner_AWorkerWedgedOutsideTheLockReadsStopped
// PIN: TestScanner_AWorkerBusyIsNotStopped
func (s *Scanner) RunningLong(now time.Time) time.Duration {
	return s.pastInterval(now, s.runningSince.Load())
}

// pastInterval is the time since the mark once it is past the interval, else 0.
func (s *Scanner) pastInterval(now time.Time, mark int64) time.Duration {
	interval := time.Duration(s.interval.Load())
	if mark == 0 || interval == 0 {
		return 0
	}
	if d := time.Duration(s.mono(now) - mark); d >= interval {
		return d
	}
	return 0
}

// Trigger asks the worker for a pass that starts after this call. It fills the
// one slot and returns: it takes no lock and does not wait, so it may be called
// under any lock. A trigger that finds the slot full is answered by the pass
// already waiting in it, which has not started, so N triggers during a pass
// make one more pass and none is lost.
// PIN: TestScanWorker_NTriggersDuringAPassMakeOneMorePass
// PIN: TestScanner_ATriggerAfterTheLastScanBeganIsNeverLost
func (s *Scanner) Trigger() {
	// Marked before the send: the pass that answers the send clears the mark
	// when it starts, and could start before a mark made after it.
	if s.askedAt.Load() == 0 {
		s.askedAt.CompareAndSwap(0, s.mono(time.Now()))
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// RunOnce executes a single scan pass on the caller's goroutine, under the scan
// lock, and returns how many orders it fulfilled, for tests (directly, or
// through Engine.RunFulfillmentScan). The boot pass is StartBootScan's.
func (s *Scanner) RunOnce() int {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	return s.passLocked(false)
}

// passLocked is one pass, the scan lock held: one scan, with that pass's
// memory. An order is asked once per pass, because a pass scans once and the
// waiting set lists an order once; what moved during it is the next pass's.
// PIN: TestScanner_AnOrderIsAskedOncePerPassAndAgainByTheTriggeredOne
//
// untilStop is the worker's and the boot scan's: their pass ends at the next
// order boundary once Stop is called.
func (s *Scanner) passLocked(untilStop bool) int {
	s.overflowRefusedThisPass = map[overflowAsk]bool{}
	s.pushRefusedThisPass = plan.PushRefusals{}
	defer func() { s.overflowRefusedThisPass, s.pushRefusedThisPass = nil, nil }()
	return s.scan(untilStop)
}

// StartPeriodicSweep starts the pass worker and the timer that triggers it
// every interval, as a safety net. The timer runs no pass itself. Nothing
// recovers a panic in a pass: it kills the process.
// PIN: TestScanWorker_APanicInAPassKillsTheProcess
func (s *Scanner) StartPeriodicSweep(interval time.Duration) {
	if s.stopping() || !s.started.CompareAndSwap(false, true) {
		return
	}
	s.interval.Store(int64(interval))
	s.workerDone, s.timerDone = make(chan struct{}), make(chan struct{})
	go s.runPasses()
	go func() {
		defer close(s.timerDone)
		ticker := clock.Default().NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.stopChan:
				return
			case <-ticker.C():
				s.Trigger()
			}
		}
	}()
}

// runPasses is the one goroutine that runs triggered passes, one after another,
// until Stop.
func (s *Scanner) runPasses() {
	defer close(s.workerDone)
	for {
		select {
		case <-s.stopChan:
			return
		case <-s.wake:
			s.workerPass()
		}
	}
}

// workerPass is one triggered pass. A Stop while it waited for the scan lock
// leaves it unrun.
func (s *Scanner) workerPass() {
	s.lockWait.Store(true)
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	defer s.passEnded()
	if s.stopping() {
		return
	}
	s.askedAt.Store(0)
	s.runningSince.Store(s.mono(time.Now()))
	s.lockWait.Store(false)
	s.passLocked(true)
}

// passEnded clears the worker's marks, by defer, so a pass that ends in a
// Goexit reads as a stopped worker and not as one running long. A trigger that
// waited behind the pass starts waiting on a free worker now.
func (s *Scanner) passEnded() {
	if at := s.askedAt.Load(); at != 0 {
		s.askedAt.CompareAndSwap(at, s.mono(time.Now()))
	}
	s.lockWait.Store(false)
	s.runningSince.Store(0)
}

// StartBootScan runs the boot pass on its own goroutine, directly and not
// through the worker, and calls finished when it has ended. Stop joins it.
func (s *Scanner) StartBootScan(finished func()) {
	s.bootDone = make(chan struct{})
	go func() {
		defer close(s.bootDone)
		s.bootPass()
		finished()
	}()
}

func (s *Scanner) bootPass() {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	if !s.stopping() {
		s.passLocked(true)
	}
}

// Stop ends the worker, its timer and the boot scan, and waits for them. No
// pass starts after it; one running ends at the next order boundary, not
// inside an order's act (a pair's two legs are one act, the leader's:
// dispatch.dispatchPairInOnePass), so when Stop returns none reads the
// database. It takes no lock, returns at once when nothing was started, and
// gives up after StopJoinLimit, saying so once: a hung call holds a pass for as
// long as it hangs, and the process is going down.
// PIN: TestScanner_StopEndsAPassBetweenOrdersNeverBetweenAPairsLegs
// PIN: TestScanner_StopOfANeverStartedScannerReturnsAtOnce
func (s *Scanner) Stop() {
	s.stopOnce.Do(func() { close(s.stopChan) })
	t := time.NewTimer(s.stopWait)
	defer t.Stop()
	for _, j := range []struct {
		what string
		done chan struct{}
	}{{"the scan worker", s.workerDone}, {"the safety timer", s.timerDone}, {"the boot scan", s.bootDone}} {
		if j.done == nil {
			continue
		}
		select {
		case <-j.done:
		case <-t.C:
			s.logFn("fulfillment: stop gave up waiting for %s after %s; shutting down without it", j.what, s.stopWait)
			return
		}
	}
}

func (s *Scanner) stopping() bool {
	select {
	case <-s.stopChan:
		return true
	default:
		return false
	}
}

// yieldLostHand is the scanner's answer when its hand lost the ask's CAS:
// another dispatcher (a hand door) took the order first and holds it, and the
// loser yields. The hand held nothing, and the fleet-refusal demote would clear
// every claim under the order's id, which are the winner's.
// PIN: TestScanner_LosingTheCASToAHandYields
func (s *Scanner) yieldLostHand(order *orders.Order, err error) {
	s.logFn("fulfillment: order %d moved under this pass (dispatched by another caller, or its plan changed) — yielding: %v", order.ID, err)
}

func (s *Scanner) scan(untilStop bool) int {
	if s.CatchingUp() {
		return 0
	}
	orders, err := s.db.ListAcquiringOrders()
	if err != nil {
		log.Printf("fulfillment: list acquiring orders: %v", err)
		return 0
	}
	if s.dispatcher != nil {
		s.dispatcher.WaitLines().Keep(orders)
	}
	if len(orders) == 0 {
		return 0
	}

	if s.debugLog != nil {
		s.debugLog("fulfillment: scanning %d queued orders", len(orders))
	}

	fulfilled := 0
	for i, order := range orders {
		if untilStop && s.stopping() {
			s.logFn("fulfillment: stopping; the pass ends with %d of %d waiting orders not asked", len(orders)-i, len(orders))
			break
		}
		if s.tryFulfill(order) {
			fulfilled++
		}
	}
	if fulfilled > 0 {
		s.logFn("fulfillment: fulfilled %d queued orders", fulfilled)
	}
	return fulfilled
}

// AcquireOne tries one order once, as a door births it, without walking the
// waiting set: acquiring is one act, and a demand's arrival is a scheduling
// event. The periodic pass stays the re-asker for whatever this parks. It takes
// the scan lock, so it does not run beside a pass. Reports whether the order
// was dispatched.
// PIN: TestAcquireOne_TriesOneOrderAndNotTheWaitingSet
func (s *Scanner) AcquireOne(orderID int64) bool {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	return s.acquireLocked(orderID, nil)
}

// Door runs fn, a door's birth, apply and acquire, under the scan lock, so no
// pass runs beside a born row its door has not finished (dispatch/door.go). fn
// calls AcquireLocked: AcquireOne would take the lock again.
func (s *Scanner) Door(fn func()) {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	fn()
}

// AcquireLocked is AcquireOne for a caller inside Door. pick, when not nil, is
// the source the door chose before its INSERT, used in place of finding one.
func (s *Scanner) AcquireLocked(orderID int64, pick *dispatch.SourceResult) bool {
	return s.acquireLocked(orderID, pick)
}

func (s *Scanner) acquireLocked(orderID int64, pick *dispatch.SourceResult) bool {
	order, err := s.db.GetOrder(orderID)
	if err != nil || !order.Acquiring() {
		return false
	}
	if s.fulfill(order, pick) {
		return true
	}
	// A pair is one unit of work: the lowest acquiring leg leads
	// (dispatch.dispatchPairInOnePass) and the other defers, writing nothing. A
	// pass reaches the leader on its own; a door's one acquire asks it here,
	// under the same lock, and it dispatches or parks both legs.
	// Scar: core-fulfillment-door-pair-leader-unasked
	if leader := s.pairLeaderToAsk(order); leader != nil {
		if !s.fulfill(leader, nil) {
			s.park(leader)
		}
	}
	s.park(order)
	if fresh, err := s.db.GetOrder(orderID); err == nil {
		return fresh.Status == protocol.StatusDispatched
	}
	return false
}

// pairLeaderToAsk returns the order's pair partner when it is the leg that leads
// this pair's pass — top-level, still acquiring, and the lower id — else nil.
func (s *Scanner) pairLeaderToAsk(order *orders.Order) *orders.Order {
	if order.SiblingOrderUUID == "" {
		return nil
	}
	sib, err := s.db.GetOrderByUUID(order.SiblingOrderUUID)
	if err != nil || sib == nil || sib.ParentOrderID != nil || sib.ID >= order.ID ||
		!sib.Acquiring() {
		return nil
	}
	return sib
}

func (s *Scanner) tryFulfill(order *orders.Order) bool {
	// Re-check. The scan set is the acquiring set (pending or queued, no ask
	// open), so re-verify the order is still acquiring: not cancelled, failed,
	// dispatched or asked for by another caller between listing and processing.
	current, err := s.db.GetOrder(order.ID)
	if err != nil || !current.Acquiring() {
		return false
	}
	// Use the fresh copy for all subsequent operations.
	if s.fulfill(current, nil) {
		return true
	}
	s.park(current)
	return false
}

// overflowAsk keys a pass's overflow refusals: the group an order is parked on and
// the type it carries. A kanban's overflow is per type, so one type's refusal says
// nothing of another's; the group and the type name the target, so the memo saves the
// read that would name it.
type overflowAsk struct {
	group string
	typ   int64
}

// overflowsWhileParked is the overflow ask for an order the capacity gate parks
// on its group's room (at its level, or full), and reports whether the order
// now holds a drop in the group's overflow, so the acquire goes on to it. A
// window's push does not come here (windowPushArm); a plain group has the
// overflow. It reads the group's overflow for the cart the gate settled (none,
// or the group itself, stops there), asks that overflow's own capacity gate,
// and on room the reserve, whose resolve takes the overflow as intake does. A
// refusal leaves the order aimed at its group, under the gate's cause, and is
// the pass's answer for every order of that type parked on that group
// (overflowRefusedThisPass); a take is not shared.
func (s *Scanner) overflowsWhileParked(order *orders.Order, block dispatch.CapacityBlock) bool {
	if block.Cause != dispatch.CauseNGRPAtLevel && block.Cause != dispatch.CauseNGRPFull {
		return false
	}
	ask := overflowAsk{group: order.DeliveryNode}
	if id := block.Stated.TypeID(); id != nil {
		ask.typ = *id
	}
	if s.overflowRefusedThisPass[ask] {
		return false
	}
	overflow := s.db.OverflowNameOf(ask.group)
	took := overflow != "" && overflow != ask.group
	if took {
		blocked, _ := dispatch.CheckDropoffCapacityForType(s.db, overflow, order.ID, block.Stated)
		took = !blocked && !s.dispatcher.ReserveStorageDropoff(order).Refused()
	}
	if !took && s.overflowRefusedThisPass != nil {
		s.overflowRefusedThisPass[ask] = true
	}
	return took
}

// ownCart is the one cart an order names or holds; nil for several or none,
// which the held-bin arm and the finder tell apart.
func ownCart(order *orders.Order) *int64 {
	if order.NamedBinID != nil {
		return order.NamedBinID
	}
	held, err := order.OnlyBin()
	if err != nil {
		return nil
	}
	return held
}

// waitsForItsPress parks a cart's trip out of a loader's window while a press
// that names the cart is not done (stationlog.HoldsTrip): the parts go with the
// cart, and Core would not know them. A read that fails parks it too, for the
// trip can wait and a cart that has gone cannot be called back. No other order
// asks. PIN: TestWindowTrip_APressOnTheCartHoldsIt (engine)
func (s *Scanner) waitsForItsPress(order *orders.Order) bool {
	cart := ownCart(order)
	if cart == nil || !strings.HasPrefix(order.EdgeUUID, dispatch.SendOutEdgeUUIDPrefix) {
		return false
	}
	hold, err := s.db.HoldsTrip(*cart, time.Since(s.born))
	switch {
	case err != nil:
		s.logFn("fulfillment: order %d: %v — waiting", order.ID, err)
		s.setQueueReason(order, protocol.QueueWaitingForMaterial, dispatch.CauseReadFailed, dispatch.QueueParams{})
	case hold == nil:
		return false
	default:
		s.setQueueReason(order, protocol.QueueWaitingForMaterial, dispatch.CausePressWaits,
			dispatch.PressWait(hold.Bin, hold.Kind == protocol.AskBinLoad, hold.GaveUp))
	}
	return true
}

// waitsForItsLock parks an order whose own cart, named or held, is locked where
// the order lifts it: no lock lets a robot take it, so the order asks for no
// drop until the lock comes off. A cart that has left the source is the hold
// statement's to refuse (skipForNamedBin).
// PIN: TestWindowTrip_AHeldCartHoldsNoSlotUntilThePush (dispatch)
func (s *Scanner) waitsForItsLock(order *orders.Order) bool {
	cart := ownCart(order)
	if cart == nil {
		return false
	}
	bin, err := s.db.GetBin(*cart)
	if err != nil || !bin.Locked || bin.NodeID == nil {
		return false
	}
	source, err := s.db.GetNodeByDotName(order.SourceNode)
	if err != nil || source.ID != *bin.NodeID {
		return false
	}
	s.setQueueReason(order, protocol.QueueWaitingForMaterial, dispatch.CauseCartLocked, dispatch.LockedCartWait(bin))
	return true
}

// windowPushArm is the gate arm for a push off an unloader's window (the shape:
// dispatch.WindowPushShaped; the rest the chooser's one statement asks). A push is
// decided on Short, so it asks the chooser in the capacity gate's place: the gate is
// the cap, and it would admit a push whose gap an ask already covers.
//
//   - done: the push was the chooser's. On ok it holds its drop, and the acquire goes
//     on to it; otherwise its wait is written. Nothing took it means it parks named
//     at its group, under the cause the gate gives that group's park.
//   - not done: it is no window's push, and the gate asks. It is handed the node and
//     the cart read here, so a shaped order that is no push pays one statement more
//     than an unshaped one and reads the cart once.
func (s *Scanner) windowPushArm(order *orders.Order) (done, ok bool, node *nodes.Node, stated binresolver.BinTypeStatement) {
	if !dispatch.WindowPushShaped(order) || s.dispatcher == nil {
		return false, false, nil, stated
	}
	node, err := s.db.GetNodeByDotName(order.DeliveryNode)
	if err != nil || node == nil || node.NodeTypeCode != protocol.NodeClassNGRP {
		return false, false, node, stated
	}
	choice, stated := s.dispatcher.ChooseWindowPush(order, node, s.pushRefusedThisPass)
	if !choice.Applies {
		return false, false, node, stated
	}
	if choice.Slot == nil {
		block := dispatch.PushParkBlock(order.DeliveryNode, choice)
		s.setQueueReason(order, protocol.QueueWaitingForSlot, block.Cause, block.Params)
		return true, false, node, stated
	}
	if dest := s.dispatcher.ReserveChosenPush(order, choice.Slot); dest.Refused() {
		s.setQueueReason(order, protocol.QueueWaitingForSlot, dest.Cause,
			dispatch.QueueParams{Destination: order.DeliveryNode})
		return true, false, node, stated
	}
	return true, true, node, stated
}

// park is the tail of an acquire that did not dispatch: a `pending` order whose
// arm wrote its cause moves to `queued`, and its station is told once, with that
// cause (Dispatcher.ParkAndTell's rule; a later change of cause reaches it through
// the wait-change tell). A `queued` order is already where it waits.
//
// A `pending` order with no cause is not moved, since `queued` says why: it is
// asked again on the next pass, and the log line names the gap in its arm. The
// copy in hand may be stale (an arm that ended the order, planned its dig or lost
// it to another caller did so on its own read), so it is read again and only an
// order still `pending` is parked.
func (s *Scanner) park(order *orders.Order) {
	if order.Status != protocol.StatusPending {
		return
	}
	fresh, err := s.db.GetOrder(order.ID)
	if err != nil || fresh.Status != protocol.StatusPending {
		return
	}
	if fresh.QueueCode == "" {
		s.logFn("fulfillment: order %d was asked and not dispatched, and no cause was written — "+
			"left pending for the next pass (find the arm that parks without a cause)", fresh.ID)
		return
	}
	// The park's own write tells the station `queued` with the cause.
	if err := s.lifecycle.Park(fresh, "fulfillment"); err != nil {
		s.logTransition(fresh.ID, "pending → queued after its acquire", err)
		return
	}
}

// fulfill is one acquire attempt on an order already read fresh: a pass's
// acquiring order, or a door's just-born one. pick, when not nil, is the door's
// pre-INSERT source.
func (s *Scanner) fulfill(order *orders.Order, pick *dispatch.SourceResult) bool {
	// A plain order classified coordinated would take the coordinated branch
	// below; the tripwire says so loudly (dispatch.AssertSimpleNotCoordinated).
	dispatch.AssertSimpleNotCoordinated(order)

	// Compound children (reshuffle legs) are the compound machinery's
	// (AdvanceCompoundOrder), which dispatches them in turn; the scanner skips
	// any order with a parent so a pass cannot race it.
	if order.ParentOrderID != nil {
		return false
	}

	// No re-entrancy guard: intake claims nothing (the scanner is the one
	// claimer), and a door's half-applied birth is unreachable because the door
	// holds the scan lock across it (dispatch/door.go).

	// Dispatch keys on plan provenance, not OrderType: a coordinated order
	// (dispatch.IsCoordinated, the Coordinated column) takes
	// DispatchPreparedComplex, which keeps its own role gate and line fast-path;
	// a plain order takes the capacity gate and the node-driven reserve below.
	if dispatch.IsCoordinated(order) {
		if err := s.dispatcher.DispatchPreparedComplex(order); err != nil {
			// Debug, and once per wait (dispatch.WaitLines): it fires on every
			// wait a coordinated order is refused into, the dispatcher logs the
			// reason one frame deeper, and at info it buries the terminal fail line.
			// PIN: TestScanner_ACoordinatedWaitSaysItsLineOncePerWait
			s.dispatcher.WaitLines().Say(s.debugLog, order.ID, dispatch.WaitOf(order),
				"fulfillment: coordinated order %d dispatch failed: %v", order.ID, err)
			return false
		}
		// The fleet's yes clears the row's wait (LifecycleService.Dispatch) and
		// not the copy in hand, so a copy still carrying a reason writes the clear.
		if order.QueueReason != "" {
			s.setQueueReason(order, "", "", dispatch.QueueParams{})
		}
		return true
	}

	if s.waitsForItsLock(order) || s.waitsForItsPress(order) {
		return false
	}

	// The plain path. A plain order takes the capacity gate (a window's push asks
	// its chooser instead, windowPushArm); the line fast-path is the coordinated
	// branch's. The gate leaves order.ID out of the in-flight count
	// (orders.InFlightForDropoffSQL), so an order retrying after its claim does not
	// count its own row. PIN: TestScannerCapacityGatePassesOrderID
	done, pushed, drop, stated := s.windowPushArm(order)
	switch {
	case done && !pushed:
		return false
	case !done:
		var (
			blocked bool
			cap     dispatch.CapacityBlock
		)
		if drop != nil {
			blocked, cap = dispatch.CheckDropoffCapacityAt(s.db, drop, order.DeliveryNode, order.ID, stated)
		} else {
			blocked, cap = dispatch.CheckDropoffCapacity(s.db, order.DeliveryNode, order.ID)
		}
		// A slot Core chose that another order filled or claimed goes back to its
		// group, which is gated now: a group with room lets it on, a full one parks
		// it under the group's cause, waiting for any child.
		// PIN: TestScanner_AParkedStoreWhoseChosenSlotFilledChoosesAgain
		if blocked && s.dispatcher != nil {
			if group := s.dispatcher.BackToGroupOnSlotBlock(order, cap); group != "" {
				blocked, cap = dispatch.CheckDropoffCapacity(s.db, group, order.ID)
			}
		}
		if blocked && !s.overflowsWhileParked(order, cap) {
			s.setQueueReason(order, protocol.QueueWaitingForSlot, cap.Cause, cap.Params)
			return false
		}
	}

	// An order already holding its bin (a store, held from birth, or one that
	// soft-held its bin on an earlier pass) dispatches it and does not re-find:
	// re-entry reuses the bin. The destination is reserved just before each
	// dispatch, after the malformed-order guards, so an invalid order fails
	// holding no reservation. PIN: TestStoreReplayDispatchesOwnClaimedBin
	if held, err := order.OnlyBin(); err != nil || held != nil {
		return s.dispatchHeldBin(order)
	}
	// A plan stored by an earlier try is for the bin this order has lost.
	// PIN: TestWaitingPick_WithNothingElseToPickItReadsFromTheGroup
	if order.StepsJSON != "" && order.NamedBinID == nil {
		if err := s.dispatcher.DropStoredPlan(order); err != nil {
			if dispatch.MovedUnderThePass(err) {
				s.yieldLostHand(order, err)
			} else {
				s.statusWriteFailed(order, err)
			}
			return false
		}
	}

	payloadCode := order.PayloadCode
	// An empty source and a node-local (move) source need no payload key: an empty
	// is a generic carrier ("REQUEST EMPTY" ships a blank payload_code), and the
	// finder's concrete-node tier lifts a move's bin whatever it holds. A blank
	// payload on a full-carrier source is a construction bug, failed (failFn) so
	// the operator sees it. PIN: TestScanner_TryFulfill_PayloadlessMove_ReachesFinder
	if payloadCode == "" && !dispatch.SourcesEmpty(order.SourceIntent) && order.SourceIntent != dispatch.SourceIntentLocal {
		detail := "order has empty payload_code; cannot match a source bin"
		if s.failFn != nil {
			s.failFn(order.ID, "structural", detail)
		} else {
			s.logFn("fulfillment: order %d has empty payload_code but failFn not wired — order left in queued state, fix scanner construction",
				order.ID)
		}
		return false
	}

	// The source comes from the SourceFinder intake planning routes through too, so
	// the two scope alike. It claims nothing, and returns a closed outcome and, on
	// Found, the bin with its node.
	intent := dispatch.IntentFull
	if dispatch.SourcesEmpty(order.SourceIntent) {
		intent = dispatch.IntentEmpty
	}
	var res dispatch.SourceResult
	planned := false
	if pick != nil {
		res, planned = *pick, true
	} else {
		res, planned = s.plannedSource(order)
	}
	if !planned {
		res = s.finder.FindSource(order, intent)
	}
	// mapFinderOutcome is the shared admission point: it fails loudly on an
	// unknown outcome instead of letting a default arm mis-file it.
	switch dispatch.MapFinderOutcome(res) {
	case dispatch.OutcomeWait:
		s.setQueueReason(order, res.QueueCode, res.QueueCause, res.QueueParams)
		// Once per wait, not per pass: a busy plant asks a waiting order dozens
		// of times a second. PIN: TestScanner_AFinderWaitSaysItsLineOncePerWait
		s.waitLines().Say(s.debugLog, order.ID, dispatch.WaitOf(order),
			"fulfillment: order %d waits for its source: %s (%s)", order.ID, res.QueueCause, order.QueueReason)
		return false
	case dispatch.OutcomeReshuffle:
		// The scanner is where a plain order's dig is planned, after the capacity gate
		// above, its precondition: the compound's retrieve is the delivery. The parent
		// leaves the acquiring set and its first child is dispatched, so this returns
		// false and advances nothing (docs/order-builder-dispatch.md, "The scanner's
		// plain path"). PIN: TestScanner_BuriedSource_PlansReshuffleOnReplay
		if err := s.dispatcher.PlanBuriedReshuffle(order, res.Buried); err != nil {
			if errors.Is(err, dispatch.ErrReshuffleWait) {
				// Congestion (a lane busy, no free shuffle slot, a blocker claimed by an
				// order still carrying it out) waits and does not fail. The cause and the
				// params come off the error: the waits clear on different signals, and
				// the row names the corridor and the dig holding it.
				// PIN: TestScanner_BuriedSource_Congestion_WaitsNotFails
				s.setQueueReason(order, protocol.QueueStorageRearranging, dispatch.ReshuffleWaitCause(err),
					dispatch.ReshuffleWaitParams(err, order.PayloadCode))
				return false
			}
			if errors.Is(err, dispatch.ErrParentGone) {
				// The order ended while its dig was being planned (a cancel landed
				// after this pass read it). Nothing was written and nothing waits:
				// no fail on a terminal order, no queue reason on it.
				s.logFn("fulfillment: order %d ended while its dig was planned — no dig: %v", order.ID, err)
				return false
			}
			// Structural — real lane geometry (no parent group, bad target slot). Route
			// through failFn so the standard EventOrderFailed chain fires, the same
			// disposition intake gives a non-transient planning error.
			if s.failFn != nil {
				s.failFn(order.ID, "reshuffle", err.Error())
			} else {
				s.logFn("fulfillment: order %d reshuffle plan failed but failFn not wired — order left queued, fix scanner construction: %v",
					order.ID, err)
			}
			return false
		}
		s.logFn("fulfillment: order %d source buried — reshuffle compound planned on replay", order.ID)
		return false
	case dispatch.OutcomeStructural:
		// Terminal (permanent/config). Route through failFn so the standard
		// EventOrderFailed chain fires (engine/wiring.go; no return order is made).
		// A nil failFn in production is a wiring mistake — log loudly, don't mask.
		if s.failFn != nil {
			s.failFn(order.ID, "structural", res.Err.Error())
		} else {
			s.logFn("fulfillment: order %d structural error but failFn not wired — order left in queued state, fix scanner construction: %v",
				order.ID, res.Err)
		}
		return false
	}

	// OutcomeFound.
	bin, sourceNode := res.Bin, res.Node

	// Acquiring writes no status: an order that waits after this point parks in
	// `queued` with its cause (park), keeping its soft reservations across passes.
	// One that ends or is taken by another caller meanwhile is caught by every hold
	// statement's owner test (reservations.OwnerLiveSQL) and the hand's CAS.

	// The claim-race hook (PostFindHook) fires in the one window between the find
	// and the soft reserve: a no-op in production, set by concurrency tests to
	// make a race deterministic. A nil dispatcher is some unit tests' fail path.
	if s.dispatcher != nil {
		s.dispatcher.PostFindHook()
	}

	// Soft until complete (docs/reservations.md): slot first, then bin, the order
	// the complex path takes. Both are pending reservations here; the hand makes
	// both hard in one transaction before the fleet call. An order a branch below
	// parks keeps its soft holds and re-enters through the held-bin arm, which
	// reuses its bin. PIN: TestRule1_NoHardClaimWhileWaitingForSlot

	// The destination is read before the reserve for the disposition this read
	// owns: one that does not resolve parks under CauseDestNodeUnresolved, which
	// the settle's generic error would not say. The node is discarded:
	// ReserveStorageDropoff settles the destination and returns it.
	if _, err := s.db.GetNodeByDotName(order.DeliveryNode); err != nil {
		s.logFn("fulfillment: dest node %q not found for order %d: %v", order.DeliveryNode, order.ID, err)
		// A destination failure parks under waiting_for_slot with DestUnresolved,
		// so the sentence names the node, not inventory. No bin is held yet.
		// PIN: TestScanner_TryFulfill_DestNodeLookupFails_RequeuesNoBinAcquired
		s.setQueueReason(order, protocol.QueueWaitingForSlot, dispatch.CauseDestNodeUnresolved,
			dispatch.QueueParams{Destination: order.DeliveryNode, DestUnresolved: true})
		return false
	}
	// destNode comes from the settle, not from a read taken before it, and a
	// refusal parks under the verdict's own cause (dispatch.StorageDropoff), so a
	// failed read does not read as a contended slot.
	// Scar: core-fulfillment-unread-dest-parked-as-contended
	dest := s.dispatcher.ReserveStorageDropoff(order)
	if dest.Refused() {
		s.setQueueReason(order, protocol.QueueWaitingForSlot, dest.Cause,
			dispatch.QueueParams{Destination: order.DeliveryNode})
		return false
	}
	destNode := dest.Node

	// The bin's soft hold and the order's pointer to it, in one statement
	// (ReserveForDispatchAndPoint), so a steal cannot leave a pointer on a bin with
	// no row. The pointer brings the order back through the held-bin arm: the
	// finders skip pending-reserved bins whoever holds them, so a re-find would
	// shop a second bin. A lost race parks under waiting_for_material.
	if err := s.claimer.ReserveForDispatchAndPoint(bin.ID, order.ID); err != nil {
		if errors.Is(err, reservations.ErrOwnerEnded) {
			return false // the order ended after this pass read it: nothing held, nothing to park
		}
		if errors.Is(err, reservations.ErrNotTheNamedBin) {
			s.skipForNamedBin(order, bin.ID, sourceNode.Name)
			return false
		}
		if s.debugLog != nil {
			s.debugLog("fulfillment: soft-reserve bin %d for order %d failed: %v", bin.ID, order.ID, err)
		}
		// The bin was reserved by a concurrent order in the Find→Reserve window —
		// the order IS waiting on material again, so park it under that code (the
		// race is the cause). The slot soft-reserve above is retained; it is
		// owner-aware and harmless to hold across the retry.
		s.setQueueReason(order, protocol.QueueWaitingForMaterial, dispatch.CauseBinLockRace,
			dispatch.QueueParams{Payload: order.PayloadCode})
		return false
	}

	// The order this pass hands on reads as its next read will: from where its bin
	// stands (orders.SourceNodeSQL), its birth value (blank, or a group) staying on
	// the row until the robot is sent; and its cart as the hold wrote it, the
	// implied plan's lift. The hand and the gated create read these.
	// Scar: core-fulfillment-gated-pickup-read-birth-source
	order.SourceNode = sourceNode.Name
	order.Carts = domain.Lifts(domain.OrderPlan(order), map[int]int64{0: bin.ID})

	// Lane admission, with no row written. Every lane is marked, so the
	// in-lane questions are the gate's, asked at the tail append; what parks the
	// order here is a lane that could not be read. The mouth rows are taken in
	// the hand below.
	if !s.admitLanes(order, sourceNode, destNode, dispatch.EntryFreshBin) {
		return false
	}

	// The hand (dispatch.DispatchHand): the slot if a storage drop, the bin, the
	// lane mouths, the occupancy and the ask in one transaction, so no refused leg
	// leaves another held hard; then the fleet, whose yes writes `dispatched`. A
	// refused hand holds nothing: the order parks under the refusing leg's cause,
	// keeping its soft holds, and re-enters through the held-bin arm.
	vendorOrderID, err := s.dispatcher.DispatchHand(order, bin.ID, sourceNode, destNode)
	if err != nil {
		if dispatch.MovedUnderThePass(err) {
			s.yieldLostHand(order, err)
			return false
		}
		if s.endedOrSkipped(order, err, bin.ID, sourceNode.Name) {
			return false
		}
		if r, refused := dispatch.AsHandRefusal(err); refused {
			s.logFn("fulfillment: hand for order %d refused, re-queuing (soft holds kept): %v", order.ID, err)
			s.parkRefusedHand(order, r)
			return false
		}
		if s.statusWriteFailed(order, err) {
			return false
		}
		// A fleet that will not take the order now is transient: the refusal goes
		// through the one demote door, armor off, paper demoted rather than
		// deleted, pointer kept, since the retry re-enters through dispatchHeldBin,
		// which holds by id and does not re-acquire.
		// PIN: TestScanner_RequeuePaths_SetQueueCode
		// Scar: core-fulfillment-fleet-refusal-deleted-paper
		s.logFn("fulfillment: fleet dispatch failed for order %d, re-queuing: %v", order.ID, err)
		code, cause, params := dispatch.FleetRefusalCause(err, order.DeliveryNode)
		s.dispatcher.DemoteAfterFleetRefusal(order, err, code, cause, params)
		return false
	}

	s.logFn("fulfillment: order %d fulfilled — bin %d (%s -> %s) vendor=%s",
		order.ID, bin.ID, sourceNode.Name, destNode.Name, vendorOrderID)
	s.notifyEdgeDispatched(order, sourceNode, vendorOrderID)
	return true
}

// endedOrSkipped answers a hand refused with something that is not a wait
// (dispatch.NotAWait), and reports whether err was one: an order that ended
// after this pass read it is left alone (nothing claimed, nothing to requeue,
// its row untouched), and a move whose named bin has left its source is
// skipped.
func (s *Scanner) endedOrSkipped(order *orders.Order, err error, found int64, source string) bool {
	switch {
	case errors.Is(err, reservations.ErrOwnerEnded):
		return true
	case errors.Is(err, reservations.ErrNotTheNamedBin):
		s.skipForNamedBin(order, found, source)
		return true
	}
	return false
}

// skipForNamedBin ends a move whose named bin has left its source. The hold or
// claim statement refused the bin it found (reservations.NamedBinSQL): it is not
// the bin the move was for, or that bin no longer stands on the source. Either
// way the move's work is gone, and waiting would only lift whatever lands there
// next. found is the bin refused, the move's own when it held that one and looked
// for no other. The skip releases whatever the order holds (SkipOrderAtomic).
// PIN: TestScanner_AMovesEndingSaysWhatStandsOnItsSource
func (s *Scanner) skipForNamedBin(order *orders.Order, found int64, source string) {
	named := int64(0)
	if order.NamedBinID != nil {
		named = *order.NamedBinID
	}
	detail := fmt.Sprintf("move %d was for bin %d, which is no longer on %s", order.ID, named, source)
	if found != named {
		detail += fmt.Sprintf(" (found bin %d there)", found)
	}
	s.logFn("fulfillment: %s — skipped", detail)
	s.dispatcher.SkipOrder(order, string(protocol.TermNotNeeded), detail)
}

// plannedSource reads the order's birth pick (orders.plan) in place of a pick:
// the planned bin and its node while the pick stands, one read where a pick is
// tens. No plan, a stale one or an unreadable answer and the caller picks.
//
// The asker is the order itself: a plain order in this arm has no compound
// parent (those are skipped above), so it owns its own lanes.
func (s *Scanner) plannedSource(order *orders.Order) (dispatch.SourceResult, bool) {
	if order.Plan == nil {
		return dispatch.SourceResult{}, false
	}
	node, err := s.db.PlannedPickStands(order.Plan, domain.AskerFor(order.ID, order.ID))
	if err != nil {
		s.logFn("fulfillment: order %d: read its planned bin %d: %v — picking instead", order.ID, order.Plan.BinID, err)
		return dispatch.SourceResult{}, false
	}
	if node == nil {
		if s.debugLog != nil {
			s.debugLog("fulfillment: order %d: planned bin %d at %s no longer stands — picking again",
				order.ID, order.Plan.BinID, order.Plan.Node)
		}
		return dispatch.SourceResult{}, false
	}
	return dispatch.SourceResult{Outcome: dispatch.OutcomeFound, Bin: &bins.Bin{ID: order.Plan.BinID}, Node: node}, true
}

// dispatchHeldBin dispatches a plain order that already holds its source bin (a
// store held from birth, or a retrieve or move that soft-held its bin on an
// earlier pass). It does not re-find or re-acquire: the finders skip
// pending-reserved bins whoever holds them, so a re-find would shop a second
// bin. On a transient fleet refusal the order parks in `queued` keeping its
// hold, and the next pass hands the same bin again.
func (s *Scanner) dispatchHeldBin(order *orders.Order) bool {
	// Each arm here writes its cause: every order holding its bin re-enters here
	// each pass while its condition lasts, so an arm that returned with a blank
	// row would leave the order queued for hours with no cause.
	// Scar: core-fulfillment-held-arm-blank-cause
	held, herr := order.OnlyBin()
	if herr != nil || held == nil {
		// "A construction bug" is false of a coordinator, which carries no cart
		// correctly; whether one reaches here is unestablished, so the folder
		// shadow records the answer (service/folder_shadow.go).
		owns, oerr := s.db.OrderOwnsNoCargo(order.ID)
		service.NoteFolderShadow(service.FolderSiteHeldBinDispatch, order.ID, owns, oerr)
		// The plain path only routes here when the order holds a cart, so none
		// here is a construction bug, and several is one too (a plain order
		// carries one) — surface it, don't dispatch with no cart or a guess.
		s.logFn("fulfillment: order %d reached dispatchHeldBin with no one held cart (%v); skipping", order.ID, herr)
		s.setQueueReason(order, protocol.QueueWaitingForMaterial, dispatch.CauseHeldBinMissing,
			dispatch.QueueParams{Payload: order.PayloadCode})
		return false
	}
	cart := *held
	sourceNode, err := s.db.GetNodeByDotName(order.SourceNode)
	if err != nil {
		s.logFn("fulfillment: held-bin order %d source node %q not found: %v", order.ID, order.SourceNode, err)
		s.setQueueReason(order, protocol.QueueWaitingForMaterial, dispatch.CauseReadFailed,
			dispatch.QueueParams{Payload: order.PayloadCode})
		return false
	}
	// A bin the order cannot lift where it lifts from is let go, and the finder
	// picks again from the source the order asked for.
	// PIN: TestWaitingPick_ALostBinIsPickedAgainFromTheGroup
	// PIN: TestWaitingPick_AMoveIsOfTheNodeItWasAskedOf
	if order.NamedBinID == nil && s.heldBinGone(order, cart, sourceNode) {
		if err := s.db.ReleaseReservation(order.ID, cart); err != nil {
			s.logFn("fulfillment: order %d: let go of bin %d, which it cannot lift: %v", order.ID, cart, err)
		}
		s.forgetHeldBin(order, cart, "no robot can lift it at "+sourceNode.Name)
		return false
	}
	// Node value discarded — the settle below returns the authoritative one. The
	// read stays for the disposition it owns (see the fresh-bin arm).
	if _, err := s.db.GetNodeByDotName(order.DeliveryNode); err != nil {
		// The destination's vocabulary, as at the fresh arm's dest read: a
		// delivery-node failure under waiting_for_material would point the
		// operator at inventory.
		s.logFn("fulfillment: held-bin order %d dest node %q not found: %v", order.ID, order.DeliveryNode, err)
		s.setQueueReason(order, protocol.QueueWaitingForSlot, dispatch.CauseDestNodeUnresolved,
			dispatch.QueueParams{Destination: order.DeliveryNode, DestUnresolved: true})
		return false
	}
	// The destination, the lanes and the hand, in one call (dispatch.HandHeld);
	// the held bin is soft until the hand takes it. What follows is this
	// caller's disposition of each refusal.
	h, err := dispatch.HandHeld(s.dispatcher, order, cart, sourceNode)
	if dest := h.Dropoff; dest.Refused() {
		// A loser, or a slot that filled, waits holding its bin rather than drop
		// into an occupied slot.
		s.setQueueReason(order, protocol.QueueWaitingForSlot, dest.Cause,
			dispatch.QueueParams{Destination: order.DeliveryNode})
		if s.debugLog != nil {
			s.debugLog("fulfillment: held-bin order %d holding — destination not secured (%s): %v",
				order.ID, dest.Cause, dest.Err)
		}
		return false
	}
	if h.Lanes != nil {
		s.parkUnreadLanes(order, h.Lanes)
		return false
	}
	destNode, vendorOrderID := h.Dropoff.Node, h.Vendor
	if dispatch.MovedUnderThePass(err) {
		s.yieldLostHand(order, err)
		return false
	}
	if s.endedOrSkipped(order, err, cart, sourceNode.Name) {
		return false
	}
	if r, refused := dispatch.AsHandRefusal(err); refused {
		// Retrying needs a hold: the hand's bin leg claims only over this order's
		// live reservation (reservations.HeldByOwnerSQL), so a reaped hold under a
		// surviving pointer refuses every pass. On a slot or bin refusal (a lane's
		// is not in doubt) a hold that is gone drops the pointer and the finder
		// picks again; a named order holds its cart again (reholdNamedCart).
		// PIN: TestRule1_ConfirmFailWithNoHoldForgetsTheBin
		if r.Leg != dispatch.HandLegLane && !s.stillHoldsBin(order, cart) {
			if order.NamedBinID != nil && *order.NamedBinID == cart {
				s.reholdNamedCart(order, cart, sourceNode.Name)
				return false
			}
			s.forgetHeldBin(order, cart, "its hold on it is gone")
			return false
		}
		s.logFn("fulfillment: held-bin order %d hand refused, re-queuing (hold kept): %v", order.ID, err)
		s.parkRefusedHand(order, r)
		return false
	}
	if s.statusWriteFailed(order, err) {
		return false
	}
	if err != nil {
		s.logFn("fulfillment: held-bin order %d fleet dispatch failed, re-queuing (paper kept): %v", order.ID, err)
		// The same one door as the fresh-bin arm above, and this arm needed it
		// more: an order that is ALREADY holding its bin is the exact shape the
		// pointer wedge traps, because dispatchHeldBin is where it comes back to.
		code, cause, params := dispatch.FleetRefusalCause(err, order.DeliveryNode)
		s.dispatcher.DemoteAfterFleetRefusal(order, err, code, cause, params)
		return false
	}
	s.logFn("fulfillment: held-bin order %d fulfilled — bin %d (%s -> %s) vendor=%s",
		order.ID, cart, sourceNode.Name, destNode.Name, vendorOrderID)
	s.notifyEdgeDispatched(order, sourceNode, vendorOrderID)
	return true
}

// heldBinGone reports whether the bin a plain order picked is not to be lifted at
// source, where the order lifts from (orders.SourceNodeSQL). A refill follows its
// bin, so its bin is gone when that is no spot: another bin landed on its spot, or
// a person set it down where Core cannot book it. A move of what stands on a node
// does not, so its bin is gone when it stands anywhere else. An unread bin is
// taken as there: the hand asks the row again.
func (s *Scanner) heldBinGone(order *orders.Order, cart int64, source *nodes.Node) bool {
	if source.IsSynthetic || order.SourceIntent != dispatch.SourceIntentLocal {
		return source.IsSynthetic
	}
	bin, err := s.db.GetBin(cart)
	return err == nil && (bin.NodeID == nil || *bin.NodeID != source.ID)
}

// forgetHeldBin drops a plain order's pointer to a held bin it cannot fetch, for
// the reason why, so the finder picks again on the next pass. A failed write is
// logged and the next pass comes back here.
func (s *Scanner) forgetHeldBin(order *orders.Order, cart int64, why string) {
	s.logFn("fulfillment: order %d forgets bin %d so the finder picks again: %s", order.ID, cart, why)
	if err := s.db.ForgetHeldCart(order.ID); err != nil {
		s.logFn("fulfillment: order %d could not forget its stale bin pointer: %v", order.ID, err)
	}
	s.setQueueReason(order, protocol.QueueWaitingForMaterial, dispatch.CauseHeldBinMissing,
		dispatch.QueueParams{Payload: order.PayloadCode})
}

// statusWriteFailed answers an order not sent because a write before the
// fleet's ask failed (dispatch.StatusWriteFailed: its plan, its carts or the
// ask): nothing was taken and the fleet was not asked, so it is not a fleet
// refusal. The order waits under read-failed,
// keeping its soft holds, and the next pass asks again.
func (s *Scanner) statusWriteFailed(order *orders.Order, err error) bool {
	var swf *dispatch.StatusWriteFailed
	if !errors.As(err, &swf) {
		return false
	}
	s.logFn("fulfillment: order %d: %v — waiting (soft holds kept)", order.ID, err)
	s.setQueueReason(order, protocol.QueueWaitingForMaterial, dispatch.CauseReadFailed,
		dispatch.QueueParams{Payload: order.PayloadCode})
	return true
}

// stillHoldsBin reports whether order still has a live reservation on cart, the
// premise of the held-bin arm's retry. Release deletes the row, so any bin row
// returned for the order is a live hold, pending or confirmed, and either
// satisfies the claim seatbelt. A read error answers true: the caller drops a
// soft hold on false, and dropping one because the database blinked would send
// the order shopping for a second bin while it owns the first.
// PIN: TestRule1_ConfirmFailUnreadableReservationsKeepsTheHold
func (s *Scanner) stillHoldsBin(order *orders.Order, cart int64) bool {
	if order == nil {
		return false
	}
	held, err := s.db.ListReservationsByOrder(order.ID)
	if err != nil {
		s.logFn("fulfillment: order %d — could not read its reservations (%v); assuming the hold "+
			"stands and retrying", order.ID, err)
		return true
	}
	for _, r := range held {
		if r.Kind == reservations.KindBin && r.BinID == cart {
			return true
		}
	}
	return false
}

// reholdNamedCart takes the soft hold on a named order's cart again after its
// hold was reaped, in the finder's one statement (ReserveForDispatchAndPoint):
// the order keeps its row for the cart it names, and re-finding could only
// ever fetch that cart. A cart no longer standing on its source ends the move,
// as the finder's refusal does (skipForNamedBin); a hold lost to a race waits
// under the finder's cause. The next pass dispatches the held cart.
func (s *Scanner) reholdNamedCart(order *orders.Order, cart int64, source string) {
	err := s.claimer.ReserveForDispatchAndPoint(cart, order.ID)
	switch {
	case err == nil:
		s.logFn("fulfillment: named order %d held its cart %d again — its soft hold was reaped", order.ID, cart)
		s.setQueueReason(order, protocol.QueueWaitingForMaterial, dispatch.CauseHeldBinMissing,
			dispatch.QueueParams{Payload: order.PayloadCode})
	case errors.Is(err, reservations.ErrOwnerEnded):
	case errors.Is(err, reservations.ErrNotTheNamedBin):
		s.skipForNamedBin(order, cart, source)
	default:
		s.setQueueReason(order, protocol.QueueWaitingForMaterial, dispatch.CauseBinLockRace,
			dispatch.QueueParams{Payload: order.PayloadCode})
	}
}

// parkRefusedHand writes the wait of an order whose hand refused. The hand held
// nothing (its transaction rolled back), so the order keeps its soft holds and
// waits under the refusing leg's code and cause (dispatch.HandRefusal). The
// acquire's tail parks it (park).
func (s *Scanner) parkRefusedHand(order *orders.Order, r *dispatch.HandRefusal) {
	s.setQueueReason(order, r.Code, r.Cause, r.ParkParams(order))
}

// admitLanes asks lane admission before dispatch and reports whether to go on:
// false when the order waits on a lane that could not be read, and the caller
// returns false too. It refuses nothing else: both plain callers declare that
// the gate owns the entry (dispatch.EntryKind), and every lane is marked, so
// admission admits every lane and the in-lane questions are asked at the tail
// append.
func (s *Scanner) admitLanes(order *orders.Order, sourceNode, destNode *nodes.Node, kind dispatch.EntryKind) bool {
	if _, _, _, err := s.dispatcher.AdmitLanesForOrder(order, sourceNode, destNode, kind); err != nil {
		s.parkUnreadLanes(order, err)
		return false
	}
	return true
}

// parkUnreadLanes parks an order whose lanes could not be read: a wait, and the
// next pass asks again.
func (s *Scanner) parkUnreadLanes(order *orders.Order, err error) {
	s.logFn("fulfillment: lane acquire for order %d errored: %v (retrying)", order.ID, err)
	s.setQueueReason(order, protocol.QueueWaitingForMaterial, dispatch.CauseLaneAcquireError,
		dispatch.QueueParams{Payload: order.PayloadCode})
}

// logTransition reports a failed lifecycle transition from the scanner (its
// caller is park). A refused compare-and-swap (ConcurrentTransition) is the CAS
// doing its job: another actor (an operator cancel, a fail, another pass) moved
// or ended the order while this pass held a stale copy, so it reads as
// information, not breakage. It decides no control flow: a caller that must
// give the order up checks dispatch.IsConcurrentTransition itself.
func (s *Scanner) logTransition(orderID int64, what string, err error) {
	if dispatch.IsConcurrentTransition(err) {
		s.logFn("fulfillment: order %d moved under us (%s) — another actor owns it now: %v", orderID, what, err)
		return
	}
	s.logFn("fulfillment: order %d %s: %v", orderID, what, err)
}

// waitLines is the dispatcher's once-per-wait sayer, nil (which says every
// line) when no dispatcher is wired.
func (s *Scanner) waitLines() *dispatch.WaitLines {
	if s.dispatcher == nil {
		return nil
	}
	return s.dispatcher.WaitLines()
}

// setQueueReason is the scanner's door onto the queue-reason columns — the
// package-local name for dispatch.WriteQueueDetail, which holds the decision.
//
// s.logFn IS A STRUCT FIELD, NOT AN INJECTED PARAMETER, and that is what the
// door's log-sink argument exists for: the scanner writes to the plant log
// through a sink the process wires up, and the dispatch side writes through the
// standard logger. One body, two destinations.
func (s *Scanner) setQueueReason(order *orders.Order, code protocol.QueueCode, cause dispatch.QueueCause, params dispatch.QueueParams) {
	dispatch.WriteQueueDetail(s.db, s.logFn, "fulfillment", order, code, cause, params)
}

// notifyEdgeDispatched sends the ack and the waybill to the order's station
// after a dispatch; its callers are fulfill and dispatchHeldBin.
func (s *Scanner) notifyEdgeDispatched(order *orders.Order, sourceNode *nodes.Node, vendorOrderID string) {
	// Only a station that sent the order or that it projects to is told: an
	// unaware station has no row to ack.
	if order.Requester() == "" || order.StationUnaware {
		return
	}
	if err := s.sendToEdge(protocol.TypeOrderAck, order.Requester(), &protocol.OrderAck{
		OrderUUID:     order.EdgeUUID,
		ShingoOrderID: order.ID,
		SourceNode:    sourceNode.Name,
	}); err != nil {
		s.logFn("fulfillment: ack for order %d: %v", order.ID, err)
	}
	if err := s.sendToEdge(protocol.TypeOrderWaybill, order.Requester(), &protocol.OrderWaybill{
		OrderUUID: order.EdgeUUID,
		WaybillID: vendorOrderID,
	}); err != nil {
		s.logFn("fulfillment: waybill for order %d: %v", order.ID, err)
	}
}
