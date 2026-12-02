package rds

import (
	"fmt"
	"log"
	"shingo/protocol/lockcheck"
	"shingocore/internal/lockorder"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// PollerEmitter receives state transition events from the poller.
//
// EmitBlockCompleted fires once per block, on the poll that first reads it
// FINISHED (diffBlockStates): the per-pickup signal, as RDS has no picked-up
// order state. For a pickup block the engine moves the bin to the synthetic
// _TRANSIT node, freeing its source slot (engine/wiring_block_completed.go).
type PollerEmitter interface {
	EmitOrderStatusChanged(orderID int64, rdsOrderID, oldStatus, newStatus, robotID, detail string, orderDetail *OrderDetail)
	EmitBlockCompleted(orderID int64, rdsOrderID, blockID, location, binTask string, startTime, terminateTime int64)
	EmitGraceExpired(orderID int64, rdsOrderID string)
}

// RobotChangeEmitter is the OPTIONAL half of PollerEmitter for a robot RDS
// moved an order to without changing the order's state (reportRobotSwap).
// Optional, like UnreadableEmitter, so emitters that do not care need not grow
// it.
type RobotChangeEmitter interface {
	EmitOrderRobotChanged(orderID int64, rdsOrderID, state, fromRobotID, robotID string)
}

// OrderIDResolver maps RDS order IDs back to ShinGo order IDs.
type OrderIDResolver interface {
	ResolveRDSOrderID(rdsOrderID string) (int64, error)
}

// Poller periodically checks active RDS orders for state transitions.
type Poller struct {
	client   *Client
	emitter  PollerEmitter
	resolver OrderIDResolver
	interval time.Duration
	DebugLog func(string, ...any)

	mu     lockcheck.Mutex[lockorder.RDSPoller]
	active map[string]OrderState // rdsOrderID -> last known state
	// blockStates is each active order's last-seen block states (rdsOrderID ->
	// blockID -> state), so EmitBlockCompleted fires on a block's first
	// FINISHED. Cleared with `active` when the order goes terminal.
	blockStates map[string]map[string]OrderState
	// faultedDeadline is each FAILED order's grace deadline (rdsOrderID ->
	// deadline); past it, the next poll emits grace-expiry. Cleared on
	// recovery or a terminal transition.
	faultedDeadline map[string]time.Time
	// awaitingWait holds, per RDS order, the last block a release appended
	// while leaving the order open (ExpectNextWait). Map: rdsOrderID ->
	// blockID. Cleared by the next committed transition.
	awaitingWait map[string]string
	// vehicles holds, per RDS order, the last robot RDS named for it (never
	// ""): what a later read is compared with to see a robot swap inside one
	// state (reportRobotSwap). Cleared alongside `active`.
	vehicles map[string]string
	// unreadable holds the orders whose reads are failing, since when and why
	// (poller_unreadable.go). Lazily made; cleared by a good read or Untrack.
	unreadable map[string]*unreadableOrder
	// unreadableAfter overrides UnreadableAfter (tests); 0 means the constant.
	unreadableAfter time.Duration
	graceDuration   time.Duration
	stopChan        chan struct{}
	stopOnce        sync.Once
	// doneChan closes when run() returns, which makes Stop synchronous.
	// started gates the wait: Stop is safe before Start, and waiting on a loop
	// that never launched would block forever.
	doneChan chan struct{}
	started  atomic.Bool
}

// stopDrainLimit bounds how long Stop waits for an in-flight poll to finish: a
// safety net, since each order's read is bounded by the HTTP client's timeout.
// If it is hit, a poll is wedged, and Stop returning beats hanging forever.
const stopDrainLimit = 30 * time.Second

// NewPoller returns a poller, not yet started, that reads its tracked orders
// from client every interval. graceDuration is how long a FAILED order waits
// before grace-expiry; omitted or zero, it is config's FaultGrace default.
func NewPoller(client *Client, emitter PollerEmitter, resolver OrderIDResolver, interval time.Duration, graceDuration ...time.Duration) *Poller {
	// The config default (RDSConfig.FaultGrace), so a caller that omits it
	// cannot drop to a shorter window.
	gd := 45 * time.Minute
	if len(graceDuration) > 0 && graceDuration[0] > 0 {
		gd = graceDuration[0]
	}
	return &Poller{
		client:          client,
		emitter:         emitter,
		resolver:        resolver,
		interval:        interval,
		active:          make(map[string]OrderState),
		blockStates:     make(map[string]map[string]OrderState),
		faultedDeadline: make(map[string]time.Time),
		awaitingWait:    make(map[string]string),
		vehicles:        make(map[string]string),
		graceDuration:   gd,
		stopChan:        make(chan struct{}),
		doneChan:        make(chan struct{}),
	}
}

func (p *Poller) dbg(format string, args ...any) {
	if fn := p.DebugLog; fn != nil {
		fn(format, args...)
	}
}

// Track adds an RDS order ID to the active poll set.
func (p *Poller) Track(rdsOrderID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.active[rdsOrderID]; !exists {
		p.active[rdsOrderID] = StateCreated
	}
}

// TrackReleased adds an RDS order that Core had already released past a wait
// and left open, as boot finds one: seeded WAITING, with lastBlockID (the last
// block RDS holds for it) armed as ExpectNextWait arms it. A plain Track seeds
// CREATED, so after a restart before the robot moves off, the first WAITING
// read (still the old wait) would be a transition and stage the order at its
// next wait early. An order already being polled is left as it is.
// PIN: TestPollerRestartAfterRelease
func (p *Poller) TrackReleased(rdsOrderID, lastBlockID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if state, exists := p.active[rdsOrderID]; exists && state != StateCreated {
		return
	}
	p.active[rdsOrderID] = StateWaiting
	if lastBlockID != "" {
		p.awaitingWait[rdsOrderID] = lastBlockID
	}
}

// Untrack removes an RDS order ID from the active poll set.
func (p *Poller) Untrack(rdsOrderID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.active, rdsOrderID)
	delete(p.blockStates, rdsOrderID)
	delete(p.faultedDeadline, rdsOrderID)
	delete(p.awaitingWait, rdsOrderID)
	delete(p.vehicles, rdsOrderID)
	delete(p.unreadable, rdsOrderID)
}

// ExpectNextWait records that a release appended blocks to rdsOrderID and left
// it open, so the robot is on its way to its next wait. lastBlockID is the
// last block appended.
//
// The poller emits only on a state change, and a segment shorter than one poll
// (or poll errors across it) reads WAITING before and after; unreported, Core
// keeps the order in_transit and no one can release the robot. So a WAITING
// read counts as a transition once the last appended block is FINISHED; one
// before that is the old wait.
// PIN: TestPollerReportsNextWaitAfterRelease
func (p *Poller) ExpectNextWait(rdsOrderID, lastBlockID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, tracked := p.active[rdsOrderID]; tracked {
		p.awaitingWait[rdsOrderID] = lastBlockID
	}
}

// reachedNextWait reports whether a WAITING -> WAITING read is the robot parked
// at the next wait after a release (see ExpectNextWait).
func (p *Poller) reachedNextWait(rdsID string, state OrderState, detail *OrderDetail) bool {
	if state != StateWaiting {
		return false
	}
	p.mu.Lock()
	blockID, ok := p.awaitingWait[rdsID]
	p.mu.Unlock()
	if !ok {
		return false
	}
	for _, b := range detail.Blocks {
		if b.BlockID == blockID {
			return b.State == StateFinished
		}
	}
	return false
}

// reportRobotSwap reports a robot RDS moved an order to without changing the
// order's state, through RobotChangeEmitter: a swap is not a state change, and
// unreported, Core names the old robot until the order's next transition.
// PIN: TestPollerReportsARobotSwapWithinOneState
//
// It is not a same-state status event: the engine's handleVendorStatusChange
// reads every status event as a possible transition, and after a Core-side
// release a WAITING -> WAITING event would stage the order again.
//
// Only a change from a robot already seen for the order is reported: the
// first robot read without a transition is recorded, and an empty Vehicle is
// no change. PIN: TestPollerRecordsTheFirstRobotItReadsWithoutATransition
func (p *Poller) reportRobotSwap(rdsID string, state OrderState, detail *OrderDetail, resolve func() (int64, bool)) {
	if detail.Vehicle == "" {
		return
	}
	p.mu.Lock()
	prev, seen := p.vehicles[rdsID]
	if !seen {
		p.vehicles[rdsID] = detail.Vehicle
	}
	p.mu.Unlock()
	if !seen || prev == detail.Vehicle {
		return
	}
	rc, ok := p.emitter.(RobotChangeEmitter)
	if !ok {
		return
	}
	orderID, ok := resolve()
	if !ok {
		return // the old robot stays recorded, so the next read reports it
	}
	p.mu.Lock()
	if _, tracked := p.active[rdsID]; tracked {
		p.vehicles[rdsID] = detail.Vehicle
	}
	p.mu.Unlock()
	p.dbg("robot swap %s in %s: %s -> %s", rdsID, state, prev, detail.Vehicle)
	rc.EmitOrderRobotChanged(orderID, rdsID, string(state), prev, detail.Vehicle)
}

// ActiveCount returns the number of orders being polled.
func (p *Poller) ActiveCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.active)
}

// FaultedCount returns the number of orders currently in the grace period.
func (p *Poller) FaultedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.faultedDeadline)
}

// SetGraceDuration updates the grace period for future FAILED entries.
func (p *Poller) SetGraceDuration(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.graceDuration = d
}

// Start launches the poll loop.
func (p *Poller) Start() {
	p.started.Store(true)
	go p.run()
}

// Stop halts polling and waits for the loop to exit (up to stopDrainLimit)
// before returning: after it returns, no poll begins and none is in flight.
// PIN: TestPollerStop_IsSynchronous
//
// Safe to call before Start, and twice: stopOnce guards the close, and started
// gates the wait so a loop that never launched is not waited on.
// PIN: TestPollerStop_BeforeStartDoesNotBlock
func (p *Poller) Stop() {
	p.stopOnce.Do(func() { close(p.stopChan) })
	if !p.started.Load() {
		return
	}
	select {
	case <-p.doneChan:
	case <-time.After(stopDrainLimit):
	}
}

func (p *Poller) run() {
	// Closing this tells Stop the loop is finished; deferred, so every return
	// path closes it, a panic's included.
	defer close(p.doneChan)
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		select {
		case <-p.stopChan:
			return
		case <-ticker.C:
			// Stop wins over a tick that arrived at the same moment: a select
			// with two ready cases picks at random, so without this re-check a
			// stopped poller could start another poll on a coin flip, again on
			// every tick. Stop then waits for the loop to return.
			select {
			case <-p.stopChan:
				return
			default:
			}
			p.poll()
		}
	}
}

func (p *Poller) poll() {
	p.mu.Lock()
	ids := make([]string, 0, len(p.active))
	for id := range p.active {
		ids = append(ids, id)
	}
	p.mu.Unlock()

	if len(ids) > 0 {
		if len(ids) <= 10 {
			p.dbg("poll: %d active orders [%s]", len(ids), strings.Join(ids, ", "))
		} else {
			p.dbg("poll: %d active orders", len(ids))
		}
	}

	p.checkGraceExpiry()

	failed := 0
	defer func() { p.reportUnreadable(failed, len(ids)) }()
	for _, rdsID := range ids {
		detail, err := p.client.GetOrderDetails(rdsID)
		if err != nil {
			log.Printf("poller: get order %s: %v", rdsID, err)
			p.dbg("poll error: GetOrderDetails(%s): %v", rdsID, err)
			failed++
			p.noteUnreadable(rdsID, err)
			continue
		}
		p.noteReadable(rdsID)

		p.mu.Lock()
		oldState, exists := p.active[rdsID]
		p.mu.Unlock()
		if !exists {
			continue
		}

		newState := detail.State

		// Resolve once for both the order-state and per-block transitions.
		// Doing it inside the per-event branches would either re-resolve
		// multiple times per poll cycle or risk firing one branch with a
		// stale ID.
		var resolvedOrderID int64
		var resolvedOnce bool
		resolveOrderID := func() (int64, bool) {
			if resolvedOnce {
				return resolvedOrderID, resolvedOrderID != 0
			}
			resolvedOnce = true
			oid, err := p.resolver.ResolveRDSOrderID(rdsID)
			if err != nil {
				log.Printf("poller: resolve %s: %v", rdsID, err)
				p.dbg("poll error: resolve(%s): %v — will retry next cycle", rdsID, err)
				return 0, false
			}
			resolvedOrderID = oid
			return oid, true
		}

		// Blocks before the order's state, so the events arrive in causal
		// order (a block finishes, then the order moves on) though RDS
		// samples both at one moment.
		p.diffBlockStates(rdsID, detail, resolveOrderID)

		if newState == oldState && !p.reachedNextWait(rdsID, newState, detail) {
			p.reportRobotSwap(rdsID, newState, detail, resolveOrderID)
			continue
		}

		p.dbg("transition %s: %s -> %s (robot=%s)", rdsID, oldState, newState, detail.Vehicle)

		orderID, ok := resolveOrderID()
		if !ok {
			// Resolution failed — keep the old tracked state so the
			// transition is retried on the next poll cycle instead of
			// being silently lost.
			continue
		}

		// Resolution succeeded — now commit the state transition. Any committed
		// transition answers an ExpectNextWait.
		p.mu.Lock()
		delete(p.awaitingWait, rdsID)
		if detail.Vehicle != "" {
			p.vehicles[rdsID] = detail.Vehicle
		}
		if newState == StateFailed {
			// FAILED is not terminal (SEER): record the grace deadline and keep
			// polling, so the order can recover or escalate on expiry.
			p.active[rdsID] = newState
			if _, hasDeadline := p.faultedDeadline[rdsID]; !hasDeadline {
				p.faultedDeadline[rdsID] = time.Now().Add(p.graceDuration)
				p.dbg("faulted: %s entered FAILED, grace deadline in %s", rdsID, p.graceDuration)
			}
		} else if newState.IsTerminal() {
			delete(p.active, rdsID)
			delete(p.blockStates, rdsID)
			delete(p.faultedDeadline, rdsID)
			delete(p.vehicles, rdsID)
		} else {
			p.active[rdsID] = newState
			// Recovery: order left FAILED state, clear any grace deadline.
			if _, wasFaulted := p.faultedDeadline[rdsID]; wasFaulted {
				delete(p.faultedDeadline, rdsID)
				p.dbg("faulted: %s recovered from FAILED", rdsID)
			}
		}
		p.mu.Unlock()

		p.emitter.EmitOrderStatusChanged(orderID, rdsID, string(oldState), string(newState), detail.Vehicle, fmt.Sprintf("fleet state: %s -> %s", oldState, newState), detail)
	}
}

// checkGraceExpiry scans faultedDeadline for expired entries and emits
// grace-expiry events for any orders that exceeded their grace period while
// still in FAILED state. Expired entries are untracked.
func (p *Poller) checkGraceExpiry() {
	now := time.Now()
	p.mu.Lock()
	var expired []string
	for rdsID, deadline := range p.faultedDeadline {
		if now.After(deadline) {
			if state, ok := p.active[rdsID]; ok && state == StateFailed {
				expired = append(expired, rdsID)
			}
		}
	}
	p.mu.Unlock()

	for _, rdsID := range expired {
		p.mu.Lock()
		delete(p.active, rdsID)
		delete(p.blockStates, rdsID)
		delete(p.faultedDeadline, rdsID)
		delete(p.awaitingWait, rdsID)
		delete(p.vehicles, rdsID)
		p.mu.Unlock()

		oid, err := p.resolver.ResolveRDSOrderID(rdsID)
		if err != nil {
			log.Printf("poller: resolve expired %s: %v", rdsID, err)
			continue
		}
		p.dbg("faulted: %s grace expired, emitting grace-expiry", rdsID)
		p.emitter.EmitGraceExpired(oid, rdsID)
	}
}

// diffBlockStates compares the block states in detail with the last seen for
// this order and fires EmitBlockCompleted for each block newly FINISHED,
// updating the tracked map under the poller mutex. A FINISHED block is the
// robot having done that step (PollerEmitter says what the engine does).
// PIN: TestPollerEmitsBlockCompletedOnTransition
// PIN: TestPollerBlockCompletedFiresOnce
func (p *Poller) diffBlockStates(rdsID string, detail *OrderDetail, resolveOrderID func() (int64, bool)) {
	if len(detail.Blocks) == 0 {
		return
	}

	p.mu.Lock()
	prev, ok := p.blockStates[rdsID]
	if !ok {
		prev = make(map[string]OrderState, len(detail.Blocks))
	}
	type blockTransition struct {
		blockID, location, binTask string
		startTime, terminateTime   int64
		prevState                  OrderState
	}
	var newlyFinished []blockTransition
	for _, b := range detail.Blocks {
		if b.BlockID == "" {
			continue
		}
		old := prev[b.BlockID]
		if b.State == old {
			continue
		}
		prev[b.BlockID] = b.State
		// Only the transition into FINISHED fires; later polls hold
		// prev[blockID] = FINISHED and stop at the equality check above.
		// startTime/terminateTime ride from the same snapshot, meaningful on
		// a FINISHED block only; 0 = not reported.
		if b.State == StateFinished && old != StateFinished {
			newlyFinished = append(newlyFinished, blockTransition{
				blockID:       b.BlockID,
				location:      b.Location,
				binTask:       b.BinTask,
				startTime:     b.StartTime,
				terminateTime: b.TerminateTime,
				prevState:     old,
			})
		}
	}
	p.blockStates[rdsID] = prev
	p.mu.Unlock()

	if len(newlyFinished) == 0 {
		return
	}

	orderID, ok := resolveOrderID()
	if !ok {
		// Unresolved: the blocks' previous states go back, so the next poll
		// that resolves the order reports each once; dropped, the pickup
		// they carry is lost for good.
		// PIN: TestPollerBlockFinishedSurvivesAResolveFailure
		p.mu.Lock()
		for _, b := range newlyFinished {
			if b.prevState == "" {
				delete(prev, b.blockID)
			} else {
				prev[b.blockID] = b.prevState
			}
		}
		p.mu.Unlock()
		return
	}

	for _, b := range newlyFinished {
		p.dbg("block FINISHED %s/%s @ %s (binTask=%s start=%d terminate=%d)",
			rdsID, b.blockID, b.location, b.binTask, b.startTime, b.terminateTime)
		p.emitter.EmitBlockCompleted(orderID, rdsID, b.blockID, b.location, b.binTask, b.startTime, b.terminateTime)
	}
}
