package fulfillment

import (
	"errors"
	"fmt"
	"log"
	"shingocore/store/reservations"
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

// Scanner monitors queued orders and fulfills them when matching
// inventory becomes available. One worker runs the passes, one at a time,
// when triggered: by events, and by a periodic safety timer.
//
// Construct via NewScanner. The zero value is not usable.
//
// dispatcher and finder are narrow consumer-side interfaces
// (see dispatcher.go). The concrete types *dispatch.Dispatcher and
// *dispatch.SourceFinder satisfy them structurally, so the
// engine wires them in unchanged. Holding interfaces here is what
// lets scanner_test.go stub a one-method fake dispatcher / finder.
type Scanner struct {
	db         Store
	dispatcher Dispatcher
	lifecycle  Lifecycle
	finder     BinFinder
	claimer    Claimer
	sendToEdge func(msgType, stationID string, payload any) error
	// failFn fails an order in the DB AND emits EventOrderFailed so the
	// standard handler chain fires (engine/wiring.go's failed subscribers; no
	// return order is made).
	// Wired at construction to engine.failOrderAndEmit. Without this, the
	// scanner's structural-error path silently terminates orders with no
	// audit trail, no Edge notification, and no bin recovery.
	failFn   func(orderID int64, code, detail string)
	logFn    func(string, ...any)
	debugLog func(string, ...any)

	scanMu lockcheck.Mutex[lockorder.Scan] // serializes scan() calls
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

// NewScanner constructs a Scanner wired to the provided dependencies.
// See package doc for the role of each argument.
//
// dispatcher and finder are accepted as narrow interfaces. Callers
// (engine) continue to pass the concrete *dispatch.Dispatcher and
// *dispatch.SourceFinder — Go's structural typing handles the rest.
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
// is past the interval. It and WorkerStopped are never both true of one state.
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
// one slot and returns: it takes no lock and never waits, so it may be called
// under any lock. A trigger that finds the slot full is answered by the pass
// already waiting in it, which has not started, so N triggers during a pass
// make one more pass (TestScanWorker_NTriggersDuringAPassMakeOneMorePass) and
// none is lost (TestScanner_ATriggerAfterTheLastScanBeganIsNeverLost).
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

// RunOnce executes a single scan pass on the caller's goroutine: the boot scan
// and tests. Only one scan runs at a time.
func (s *Scanner) RunOnce() int {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	return s.passLocked(false)
}

// passLocked is one pass, the scan lock held: one scan, with that pass's
// memory. AN ORDER IS ASKED ONCE PER PASS, because a pass scans once and the
// waiting set lists an order once; what moved during it is the next pass's
// (the order-22 shape, a pair re-parked 43 times in 3 s under one cause, was a
// pass asking again. TestScanner_AnOrderIsAskedOncePerPassAndAgainByTheTriggeredOne).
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
// recovers a panic in a pass: it kills the process
// (TestScanWorker_APanicInAPassKillsTheProcess).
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
// pass starts after it; one running ends at the next order boundary, never
// inside an order's act (a pair's two legs are one act, the leader's:
// dispatch.dispatchPairInOnePass), so when Stop returns none reads the database
// (TestScanner_StopEndsAPassBetweenOrdersNeverBetweenAPairsLegs). It takes no
// lock, returns at once when nothing was started, and gives up after
// StopJoinLimit, saying so once: a hung call holds a pass for as long as it
// hangs, and the process is going down.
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

// yieldLostHand is the scanner's answer when its hand lost the status CAS: another
// dispatcher (a hand door) took the order first and holds it. The CAS is the
// detector and the loser yields (SYNTH §2.4). The hand held nothing, and the
// fleet-refusal demote would clear every claim under the order's id, which are
// the winner's.
func (s *Scanner) yieldLostHand(order *orders.Order, err error) {
	s.logFn("fulfillment: order %d was dispatched by another caller first — yielding: %v", order.ID, err)
}

func (s *Scanner) scan(untilStop bool) int {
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
// waiting set (the orc's Stop 2 ruling, 2026-09-26: acquiring is one act, v4
// §2.6, and a demand's arrival is a scheduling event, Rule 2). The periodic
// pass stays the re-asker for whatever this parks.
//
// It takes the scan lock, so it never runs beside a pass. Reports whether the
// order was dispatched.
func (s *Scanner) AcquireOne(orderID int64) bool {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	return s.acquireLocked(orderID, nil)
}

// Door runs a door's birth, apply and acquire under the scan lock, so a pass
// never sees a born row its door has not finished (RULINGS-C1-P0 F1;
// dispatch/door.go). Its fn calls AcquireLocked, never AcquireOne.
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
	// A PAIR IS ONE UNIT OF WORK. The pair rule elects the lowest acquiring leg
	// to lead (dispatch.dispatchPairInOnePass), and a leg that is not the leader
	// defers and writes nothing. A pass reaches the leader on its own; a door's
	// one acquire does not, so it asks the leader here, under the same lock, and
	// the leader dispatches both legs or parks them. Without this a pair's second
	// leg waited for the next periodic pass (up to a minute) with no cause on it.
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

// overflowsWhileParked is MG6-1 for an order the capacity gate parks on its
// group's room (at its level, or full), and reports whether the order now holds
// a drop in the group's overflow, so the acquire goes on to it. Every order here
// is one no robot has (the acquiring set), and no other order pays for the ask.
// A window's push never comes here: it took its one chooser in the gate arm above
// (windowPushArm). This is the cap's path, for every other pusher; only a plain group has an
// overflow.
//
// WHAT A GROUP'S PARKED ORDERS PAY PER PASS. One read, the overflow of the group
// for the cart the gate settled; a group that names none (or names itself) stops
// there. With one named, the overflow's own capacity gate (the same predicate the
// resolver keeps to), and only on a pass it has room the reserve, whose resolve takes
// the overflow as intake does and is the one re-aim. A refusal anywhere leaves the
// order aimed at its group, to park under the gate's cause.
//
// ONCE PER (GROUP, TYPE) PER PASS, NOT PER ORDER. A refusal is the pass's answer for
// every order of the type parked on the group (overflowRefusedThisPass): the gate
// admits a lane group's free positions where the resolve needs an admissible lane
// slot, so on SYN_MARKET the refusal is the reserve's, and N parked orders paid it N
// times. A take is not shared: the next order asks again, as the overflow may have
// room for it too.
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
// arm wrote its cause moves to `queued`, and its station is told once, with
// that cause (dispatch.ParkAndTell's rule; the station hears a later change of
// cause through the wait-change notify). A `queued` order is already where it
// waits.
//
// AN ORDER LEFT `pending` WITH NO CAUSE IS NOT MOVED. `queued` always says why
// (C1.1.5): an arm that wrote nothing leaves the order where it was, to be asked
// on the next pass, and this says so loudly — it is a gap in that arm.
//
// The copy in hand may be stale when it still says `pending`: an arm that ended
// the order, planned its dig or lost it to another caller did so on its own
// read. So a `pending` copy is read again, and only an order still `pending` is
// parked.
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
	// Stage-3 tripwire: a simple-family order must never be classified coordinated,
	// or the IsCoordinated discriminator below inverts (a plain order routed to the
	// role gate + fast-path). The invariant is the order.Coordinated COLUMN, not
	// steps-presence — a plain order MAY carry a plan; provenance is what separates
	// it from a coordinated leg. Loud construction-bug log; the OrderType read is a
	// legitimate assertion (Stage-5 forbidigo carve-out).
	//
	// Plain orders re-enter idempotently — a held bin is reused, never re-found
	// (see the held-cart branch below) — so a waiting plain order safely
	// re-dispatches.
	dispatch.AssertSimpleNotCoordinated(order)

	// Compound children (reshuffle legs) are dispatched by the compound machinery
	// (AdvanceCompoundOrder), sequentially, never by the scanner — skip them so a
	// scanner tick can't race that sequential dispatch. Keyed off the parent link
	// (a data property), not OrderType. A compound child is the only order carrying
	// a ParentOrderID.
	if order.ParentOrderID != nil {
		return false
	}

	// No re-entrancy guard: intake never claims (the scanner is the single
	// claimer, the model complex has always used), and a door's half-applied
	// birth cannot be reached because the door holds the scan lock across it
	// (dispatch/door.go). Simple and complex carry the same guards here (none).

	// ── Dispatch discriminator (Stage 3) ──
	// Dispatch no longer branches on OrderType; it keys on plan provenance.
	// IsCoordinated == the order carries an Edge-authored coordinated plan
	// (StepsJSON). Coordinated orders take the role gate (isStorageDropoff)
	// + the unconditional line/process-node fast-path INSIDE DispatchPreparedComplex
	// (reserveComplexDestination and its 2b05dce comment) — unchanged. Plain
	// single-transport orders take the full occupancy gate + node-driven reserve
	// below. This preserves today's exact split (StepsJSON!="" ⟺ OrderType==Complex)
	// while stopping the type read — including the no-wait complex changeover
	// orders (BuildReleaseSteps / StageSteps / StagedDeliverSteps / SequentialBackfill),
	// which stay coordinated (role gate + fast-path + their hard slot claim).
	if dispatch.IsCoordinated(order) {
		if err := s.dispatcher.DispatchPreparedComplex(order); err != nil {
			// Debug, not info: this fires on every transient hold — a swap leg
			// waiting on its sibling, a finder pool with no bin yet — and the
			// scanner retries on the next tick. One plant emitted ~4,000/day
			// of it into the default logger, the same ~25k/day stream that
			// carries the TERMINAL "engine: order N failed:" line, burying the
			// signal at roughly 800:1.
			//
			// Nothing is lost by moving it: the dispatcher already logs the
			// same reason to the debug stream one frame deeper (1,997 vs 1,999
			// lines/day for the finder-pool-empty pair alone), so this line was
			// a duplicate that happened to be louder than the original.
			s.dispatcher.WaitLines().Say(s.debugLog, order.ID, dispatch.WaitOf(order),
				"fulfillment: coordinated order %d dispatch failed: %v", order.ID, err)
			return false
		}
		// Clear stale queue_reason on success (DispatchPreparedComplex also clears
		// it, but be defensive against the rare path that doesn't run to completion).
		if order.QueueReason != "" {
			s.setQueueReason(order, "", "", dispatch.QueueParams{})
		}
		return true
	}

	// ── PLAIN (single-transport) path ──
	// Full occupancy gate, relocated off the type split: a plain order is ALWAYS
	// full-gated. A simple retrieve to an occupied line stays gated — the fast-path
	// is structurally unreachable here (it lives only in the coordinated branch),
	// so it can't leak onto a single-transport order (the round-7 requirement).
	// order.ID self-exclusion (A7): the in-flight count reads every order holding a
	// claimed bin bound here (orders.InFlightForDropoffSQL), so an order retrying
	// after it has claimed must not count its own row.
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
		if blocked && !s.overflowsWhileParked(order, cap) {
			s.setQueueReason(order, protocol.QueueWaitingForSlot, cap.Cause, cap.Params)
			return false
		}
	}

	// Source: an order already holding its bin — a store (claimed at intake) or a
	// retrieve/move that soft-held its bin on an earlier pass — dispatches the held
	// bin and never re-finds. This is the length-1 idempotency: re-entry reuses the claimed bin (FindSource is not consulted,
	// no second bin). Otherwise fall through to find + claim via the shared
	// SourceFinder. The node-driven destination reserve happens just before each
	// dispatch (in dispatchHeldBin here, and after the source claim in the finder
	// path below) — after the malformed-order guards, so an invalid order fails
	// without acquiring a reservation.
	if held, err := order.OnlyBin(); err != nil || held != nil {
		return s.dispatchHeldBin(order)
	}

	payloadCode := order.PayloadCode
	// Empty-carrier and node-local sources are exempt from the payload key. An
	// empty is a generic carrier, so the operator-agnostic loader request
	// ("REQUEST EMPTY") legitimately ships a blank payload_code; a node-local
	// (move) source relocates the physical bin AT the source node — the finder's
	// concrete-node tier claims it regardless of payload. Firing the guard for
	// either turned a legitimate wait into a hard "cannot match a source bin"
	// failure [A6]. A blank payload on a full-payload (retrieve) source stays a
	// construction bug. Stage 4: keyed on SourceIntent data, not OrderType.
	if payloadCode == "" && !dispatch.SourcesEmpty(order.SourceIntent) && order.SourceIntent != dispatch.SourceIntentLocal {
		// Empty PayloadCode on a retrieve/move order is a construction
		// bug — the order was queued without the key the fulfiller
		// needs. Returning silently here would leave the order forever
		// queued with no operator-visible signal; route through the
		// standard failure path so the operator sees it.
		detail := "order has empty payload_code; cannot match a source bin"
		if s.failFn != nil {
			s.failFn(order.ID, "structural", detail)
		} else {
			s.logFn("fulfillment: order %d has empty payload_code but failFn not wired — order left in queued state, fix scanner construction",
				order.ID)
		}
		return false
	}

	// Source finding via the shared SourceFinder — the ONE seam intake planning
	// and this replay path both route through, so the scanner can't re-drift its
	// scoping from intake. The finder is pure (no claims/transitions); it returns
	// a closed outcome and, on Found, the bin AND its node together (which
	// deleted the old post-claim source-node re-resolve + its rollback).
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
		return false
	case dispatch.OutcomeReshuffle:
		// Plan the reshuffle HERE, and only here. Intake queues a buried source
		// (planning_service.go parkBuried) and the pass the queued event runs plans it
		// before HandleOrderRequest returns. Burial also arises over TIME: an order
		// that queued with an accessible source can be buried by a later store while
		// it waits, and this arm is what unburies its lane.
		//
		// The dropoff gate above is the PRECONDITION, not an incidental ordering: a
		// simple-retrieve reshuffle compound IS the delivery, so it may only be planned
		// against a destination known clear. That holds here — same tick, same
		// goroutine, under scanMu. The destination then stays covered against other
		// orders for the whole compound, and not by the parent, which holds no claim:
		// compound.go gives the retrieve child the parent's delivery node, and the
		// child counts as inbound there (orders.InFlightForDropoffSQL) from creation
		// — as a dig leg awaiting the fleet until its handover, and by the claim its
		// hand takes after it.
		//
		// Return false and never advance the compound: createCompound already
		// dispatched the first child, and the parent has left the acquiring set
		// (→ reshuffling, IsAcquiring={pending,queued}), so no later pass
		// re-plans it. Two orders buried in the SAME lane in one pass are serialized by
		// planBuriedReshuffle's lane lock — the second gets ErrReshuffleWait.
		//
		// Being able to re-plan on a LATER tick is also what finally makes the buried
		// path wait-not-fail. "No free shuffle slot" is congestion, and at
		// intake it had nowhere to go but a terminal fail (sim order 21, 2026-07-10).
		// Here it just waits: ErrReshuffleWait keeps the order queued, and the next
		// tick tries again once a slot frees.
		if err := s.dispatcher.PlanBuriedReshuffle(order, res.Buried); err != nil {
			if errors.Is(err, dispatch.ErrReshuffleWait) {
				// Congestion — the lane is busy, no shuffle slot is free right now, or a
				// blocker is claimed by an order still carrying it out. Stay queued and
				// retry next tick. NEVER fail: the lane is not broken, it is crowded.
				//
				// The cause comes off the error rather than being written flat here: the
				// three waits clear on three different signals, and a row that says only
				// "congestion" cannot tell an engineer which one to go look at.
				// THE PARAMS COME OFF THE ERROR, like the cause. This site wrote
				// only the payload, so a lane-locked row named neither the corridor
				// nor the excavation holding it — the two facts an operator needs
				// and the only ones that make the wait actionable.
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

	// ACQUIRING WRITES NO STATUS (v4 §2.6: an act, not a rung). An order that
	// waits after this point parks in `queued` with its cause, keeping its soft
	// reservations across passes (park, after fulfill returns). An order that ends
	// or is taken by another caller meanwhile is caught by the owner test in every
	// hold statement (reservations.OwnerLiveSQL) and by the hand's status CAS,
	// before any robot is asked.

	// Test seam: the deterministic claim-race hook fires at acquire time, between
	// Find and the soft reserve. Post the claim-move the
	// intake planner no longer claims, so this is the ONE find→acquire window — a
	// no-op in production, injected by concurrency tests to prove a race re-queues
	// (never drops).
	// Guarded because some scanner unit tests wire a nil dispatcher for the
	// fail path that never reaches dispatch; production always has a dispatcher.
	if s.dispatcher != nil {
		s.dispatcher.PostFindHook()
	}

	// ── Rule 1: soft until complete ───────────────────────────────────────
	// Slot FIRST, then bin — the same global order the complex path uses
	// (complex_dispatch slots → bins → confirm→fleet). Both are SOFT here (pending
	// reservations, no hard claimed_by); the hard claim for BOTH lands at dispatch,
	// in one confirm step, immediately before the fleet call. A soft-holding order
	// that hits any of the requeue branches below parks in `queued`, KEEPS its
	// soft holds, and is retried next tick (re-entering via the held-cart branch, which
	// reuses — never re-finds — its own held bin).

	// Resolve destination BEFORE the slot reserve so the reserve targets a real
	// node. A drop one carrier's at a time (a storage slot, a loader window) is held
	// soft (ReserveStorageDropoff); a line dest is a no-op. On conflict, park
	// under waiting_for_slot — no
	// bin has been acquired yet, so there is nothing to release.
	// The node value is deliberately discarded: ReserveStorageDropoff below SETTLES
	// the destination (group resolve, dug-lane re-aim) and returns the authoritative
	// one. This read stays for the distinct disposition it owns — a destination that
	// does not resolve at all parks under DestUnresolved, which the settle's generic
	// error would not say.
	if _, err := s.db.GetNodeByDotName(order.DeliveryNode); err != nil {
		s.logFn("fulfillment: dest node %q not found for order %d: %v", order.DeliveryNode, order.ID, err)
		// Destination node can't be resolved right now — re-queue and retry.
		// This is a DESTINATION failure, so it parks under waiting_for_slot with
		// DestUnresolved set, and the sentence says the node cannot be resolved.
		// It used to park under waiting_for_material purely to refresh the row,
		// which pointed the operator at inventory for a delivery-node lookup
		// failure (F6 in the 2026-07-20 queue-reason study).
		s.setQueueReason(order, protocol.QueueWaitingForSlot, dispatch.CauseDestNodeUnresolved,
			dispatch.QueueParams{Destination: order.DeliveryNode, DestUnresolved: true})
		return false
	}
	// destNode comes from the settle, not from a read taken before it.
	// THE CAUSE COMES FROM THE VERDICT. This site and the held-bin one below used
	// to derive it themselves, from the same four lines, and both got a hard read
	// failure wrong the same way — parking it as "the destination slot is
	// contended", which sends an operator to a slot that is probably empty.
	dest := s.dispatcher.ReserveStorageDropoff(order)
	if dest.Refused() {
		s.setQueueReason(order, protocol.QueueWaitingForSlot, dest.Cause,
			dispatch.QueueParams{Destination: order.DeliveryNode})
		return false
	}
	destNode := dest.Node

	// Bin SOFT-acquire: a pending reservation (no hard claim). On a lost race the
	// bin was reserved by a concurrent order — park under waiting_for_material and
	// retry. On success, record its cart NOW: an order holding a pending bin
	// reservation re-enters via the held-cart branch next tick and reuses THIS
	// bin (the owner-aware keep arm — the finders exclude pending-reserved bins owner-blind, so re-finding
	// would shop a second bin and double-source). RemainingUOP is the operator's
	// release-correction count, persisted at intake; it is threaded through the
	// confirm at dispatch (nil for retrieve/retrieve_empty = a plain claim).
	// The reserve and the pointer are ONE statement (ReserveForDispatchAndPoint):
	// a steal between two would leave a pointer on a bin with no row on it.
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

	// Error handling policy: log and continue. Do not add early returns without understanding the caller contract. See 2567plandiscussion.md.
	if err := s.db.UpdateOrderSourceNode(order.ID, sourceNode.Name); err != nil {
		s.logFn("fulfillment: update source_node for order %d: %v", order.ID, err)
	}
	// AND ON THE ORDER THIS PASS HANDS ON. The hand and the gated create read the
	// struct, not the row: a gated retrieve's classifier resolves its pickup from
	// order.SourceNode, and the source it was born with (blank, or a group) is not
	// the slot this bin stands on. It errored and left the order staged with no
	// cause for the floor to free (demo 103, 267, 409).
	order.SourceNode = sourceNode.Name
	// And its cart, as the hold wrote it (the implied plan's lift: pick 0, drop
	// 1): the gated create writes its rows against the plan it builds from these.
	order.Carts = domain.Lifts(domain.OrderPlan(order), map[int]int64{0: bin.ID})

	// Lane admission (P4), with no row written. Every lane is marked, so the
	// in-lane questions are the gate's, asked at the tail append; what parks the
	// order here is a lane that could not be read. The mouth rows are taken in
	// the hand below.
	if !s.admitLanes(order, sourceNode, destNode, dispatch.EntryFreshBin) {
		return false
	}

	// THE HAND: the slot (if a storage dropoff), the bin, the lane mouths, the
	// occupancy and the `dispatched` status in ONE transaction, then the fleet
	// call (dispatch.DispatchHand). It replaces confirm-then-dispatch, whose two
	// confirms committed separately: a bin that refused after its slot confirmed
	// left the order waiting with the slot held hard. A refused hand holds
	// nothing; the order parks under the refusing leg's cause, keeping its soft
	// holds, and re-enters via the held-bin arm next tick.
	vendorOrderID, err := s.dispatcher.DispatchHand(order, bin.ID, sourceNode, destNode)
	if err != nil {
		if dispatch.IsConcurrentTransition(err) {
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
		// A fleet that will not take an order right now is a transient
		// robot-system issue, not a permanent failure, so the refusal goes through
		// the one demote door: armor off, paper DEMOTED rather than deleted,
		// pointer kept. The retry re-confirms the pending row it kept — it does not
		// re-acquire, which is why deleting the paper here wedged the order (§8).
		s.logFn("fulfillment: fleet dispatch failed for order %d, re-queuing: %v", order.ID, err)
		// ONE DOOR. This arm used to call a release that DELETES the reservations
		// and the order_bins rows while leaving orders.bin_id
		// stamped — and the comment beside it said the order "re-soft-acquires
		// next tick", which nothing did. It re-entered through dispatchHeldBin,
		// which confirms by id and never re-acquires, and parked under
		// claim-failed forever. Armor off, paper demoted, pointer kept.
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
// next. The skip releases whatever the order holds (SkipOrderAtomic).
func (s *Scanner) skipForNamedBin(order *orders.Order, found int64, source string) {
	named := int64(0)
	if order.NamedBinID != nil {
		named = *order.NamedBinID
	}
	detail := fmt.Sprintf("move %d was for bin %d, which is no longer on %s (found bin %d there)",
		order.ID, named, source, found)
	s.logFn("fulfillment: %s — skipped", detail)
	s.dispatcher.SkipOrder(order, string(protocol.TermNotNeeded), detail)
}

// plannedSource reads the order's birth pick (orders.plan, v147) in place of a
// pick: the planned bin and its node while the pick stands, one read where a
// pick is tens (SYNTH F4). No plan, a stale one or an unreadable answer and the
// caller picks, as every order did before the plan existed.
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

// dispatchHeldBin dispatches a plain order that already holds its source bin —
// a retrieve/move that soft-acquired its bin on a prior tick and parked in
// `queued`. It never re-finds or re-acquires (re-finding would shop a second
// bin — the finders exclude pending-reserved bins owner-blind, so the held bin's
// own reservation hides it). This is the owner-aware keep arm: the order's OWN
// held bin is reused. On a transient fleet failure it parks in `queued`,
// KEEPS its soft hold, and retries next tick (the same bin re-confirms and
// re-dispatches, owner-idempotent).
func (s *Scanner) dispatchHeldBin(order *orders.Order) bool {
	// ── THE THREE ARMS BELOW ALL USED TO RETURN WITH A BLANK ROW ─────────
	//
	// This is the highest-probability blank-cause producer in the system, and the
	// reason is the retry: dispatchHeldBin is where every order that already
	// holds its bin re-enters, so the scanner hits these arms EVERY TICK for as
	// long as the condition lasts. An order can sit here for hours with nothing
	// on the row explaining it, which is the "stuck in queued, no cause" residue
	// the liveness floor kept reporting as "(none)" — a gap in the arms, never in
	// the releaser inventory.
	held, herr := order.OnlyBin()
	if herr != nil || held == nil {
		// SHADOWED. "A construction bug" is true of a broken order and FALSE of a
		// coordinator, which carries no cart, permanently and correctly — so this
		// arm would file a fault against a folder. Reachability here was NOT
		// established by reading (the scanner's own coordinator skip and
		// reshuffling ∉ IsAcquiring both guard upstream), which is exactly why
		// the spelling is measured before it is cut.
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
	// Node value discarded — the settle below returns the authoritative one. The
	// read stays for the disposition it owns (see the fresh-bin arm).
	if _, err := s.db.GetNodeByDotName(order.DeliveryNode); err != nil {
		// The DESTINATION vocabulary, not the material one — the same distinction
		// the fresh path draws at its own dest-resolve arm (CauseDestNodeUnresolved,
		// F6 in the 2026-07-20 queue-reason study): parking a delivery-node lookup
		// failure under waiting_for_material points the operator at inventory for a
		// problem that has nothing to do with it.
		s.logFn("fulfillment: held-bin order %d dest node %q not found: %v", order.ID, order.DeliveryNode, err)
		s.setQueueReason(order, protocol.QueueWaitingForSlot, dispatch.CauseDestNodeUnresolved,
			dispatch.QueueParams{Destination: order.DeliveryNode, DestUnresolved: true})
		return false
	}
	// The destination, the lanes and the hand (dispatch.HandHeld), PENDING →
	// DISPATCHED for every order (SYNTH F8, C1.1.2): it goes from its birth to the
	// hand, so its history never says it waited when it did not. The held bin is
	// still SOFT (a pending reservation from a prior tick) until the hand takes
	// it. What follows is this caller's disposition of each refusal.
	h, err := dispatch.HandHeld(s.dispatcher, order, cart, sourceNode)
	if dest := h.Dropoff; dest.Refused() {
		// A loser, or a slot that filled, requeues holding its bin and never
		// drops into an occupied slot (#115/#117, generalized).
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
	if dispatch.IsConcurrentTransition(err) {
		s.yieldLostHand(order, err)
		return false
	}
	if s.endedOrSkipped(order, err, cart, sourceNode.Name) {
		return false
	}
	if r, refused := dispatch.AsHandRefusal(err); refused {
		// ── "KEEP THE HOLD AND RETRY" NEEDS THERE TO STILL BE A HOLD ──────
		//
		// The sentence above is the whole premise of this arm, and when it is false
		// the retry is not a wait — it is a loop with no releaser. the hand's bin leg
		// runs the claim seatbelt (reservations.HeldByOwnerSQL): a hard claim may
		// only land where THIS order already holds a live reservation. So an order
		// whose soft hold has been reaped, but whose cart row survived, fails
		// the seatbelt on every tick, forever, and never shops for another bin —
		// dispatchHeldBin never re-finds, by design.
		//
		// SIM 2026-08-31, order 22. Fifty-two sim-minutes waiting (then `sourcing`) under
		// claim-failed, logging this line several times a second:
		//
		//	confirm bin 4 for order 22: bin 4 is locked, already claimed,
		//	or does not exist
		//
		// Bin 4 was none of those things. It was `available`, unclaimed, unlocked,
		// and carried NO reservation at all — and neither did order 22. The message
		// lists the three conditions the SQL tests and omits the fourth, which was
		// the one that failed. compound.go names this shape exactly: "a wait, it is
		// a queued order with claim-failed on it and no releaser, forever."
		//
		// So ask which failure this is. A hold that still exists is the transient
		// case the arm was written for — somebody else got the bin first, retry,
		// the world changes. A hold that is GONE cannot come back on its own: the
		// pointer is the only thing keeping the order in this arm, and dropping it
		// routes the order through the finder next tick, which is the releaser.
		//
		// FAIL TOWARD THE RETRY on an unreadable reservations table. A wrong "keep"
		// costs a tick and asks again; a wrong "forget" throws away a live soft hold
		// and shops for a second bin the order does not need.
		//
		// A LANE refusal is not this question: the hold is not in doubt, a
		// corridor is busy. Only a slot or bin refusal asks whether the hold is
		// still there.
		//
		// A NAMED order keeps its row (it is the cart it was issued for), and
		// re-finding it could only ever fetch that cart: so the hold on it is
		// taken again here, in the finder's one statement, and a cart that has
		// left its source ends the move as the finder's refusal would.
		if r.Leg != dispatch.HandLegLane && !s.stillHoldsBin(order, cart) {
			if order.NamedBinID != nil && *order.NamedBinID == cart {
				s.reholdNamedCart(order, cart, sourceNode.Name)
				return false
			}
			s.logFn("fulfillment: held-bin order %d no longer holds a reservation on bin %d — its soft "+
				"hold was reaped and only the pointer survived, so the claim seatbelt can never open. "+
				"Forgetting the bin so the finder picks again.", order.ID, cart)
			if cerr := s.db.ForgetHeldCart(order.ID); cerr != nil {
				// Keep the old disposition: it retries, which is where it already was.
				s.logFn("fulfillment: order %d could not forget its stale bin pointer: %v", order.ID, cerr)
			}
			s.setQueueReason(order, protocol.QueueWaitingForMaterial, dispatch.CauseHeldBinMissing,
				dispatch.QueueParams{Payload: order.PayloadCode})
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

// statusWriteFailed answers a hand whose `→ dispatched` write failed with a
// database error (dispatch.StatusWriteFailed): nothing was taken and the fleet
// was never asked, so it is not a fleet refusal. The order waits under
// read-failed, keeping its soft holds, and the next pass asks again.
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

// stillHoldsBin reports whether this order still has a live reservation on
// cart, the cart it holds.
//
// It is the question "is the premise of the retry above still true". Release
// DELETES the row rather than marking it, so any bin row returned for this order
// is a live hold — pending or confirmed, both of which satisfy the claim
// seatbelt.
//
// TRUE ON A READ ERROR, deliberately, and it is the only direction that is safe
// here: the caller uses a false answer to THROW AWAY a soft hold, and doing that
// because the database blinked would send an order shopping for a second bin
// while it still owns the first.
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

// parkRefusedHand parks an order whose hand refused. The hand held nothing —
// its transaction rolled back — so the order keeps exactly its soft holds and
// waits under the refusing leg's code and cause, which are the ones the split
// confirm and the lane acquire wrote for the same refusals. The acquire's tail
// parks it (park).
func (s *Scanner) parkRefusedHand(order *orders.Order, r *dispatch.HandRefusal) {
	s.setQueueReason(order, r.Code, r.Cause, r.ParkParams(order))
}

// admitLanes asks lane admission before dispatch (P4). Returns true to proceed;
// false when the order waits on a lane that could not be read, so the caller
// returns false too.
//
// IT REFUSES NOTHING ELSE. Both plain callers declare that the gate owns the
// entry (dispatch.EntryKind), and every lane is marked, so admission admits every
// lane: the in-lane questions are asked at the tail append. The refusal arm, and
// the held-bin dig it fed (digForBuriedHeldBin), are gone with the unmarked lane.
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

// logTransition reports a failed lifecycle transition from the scanner.
//
// A refused compare-and-swap (ConcurrentTransition) is not a failure — it is
// the CAS doing its job: another actor (operator cancel, a fail, a peer tick)
// terminalized or moved the order while this tick held a stale snapshot. It
// reads as information so a working guard doesn't look like breakage in the
// plant log. Everything else keeps its original wording.
//
// It does NOT decide control flow: call sites that must abandon the tick check
// dispatch.IsConcurrentTransition themselves and return. See fulfillOrder /
// fulfillOrderWithHeldBin, where continuing would dispatch a robot for an
// order that is no longer ours.
func (s *Scanner) logTransition(orderID int64, what string, err error) {
	if dispatch.IsConcurrentTransition(err) {
		s.logFn("fulfillment: order %d moved under us (%s) — another actor owns it now: %v", orderID, what, err)
		return
	}
	s.logFn("fulfillment: order %d %s: %v", orderID, what, err)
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

// notifyEdgeDispatched sends the ack + waybill to Edge after a successful
// dispatch. Shared by the retrieve/move path and the store path.
func (s *Scanner) notifyEdgeDispatched(order *orders.Order, sourceNode *nodes.Node, vendorOrderID string) {
	// Only a station that sent the order or that it projects to is told (v4
	// §2.5; the orc's Stop 1 ruling): an unaware station has no row to ack.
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

// pickupBeforeDropoffAt was a swap-pattern bypass for the
// dropoff-capacity gate. Removed 2026-05 along with the gate's
// application to complex orders — the bypass only covered single-
// order swaps (same order picks up at its own delivery), missing
// two-robot supply where the evac sibling owns the pickup. Complex
// orders now skip the gate entirely; the step planner is the
// choreography source of truth.
