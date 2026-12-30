package engine

import (
	"log"
	"runtime/debug"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"sync/atomic"

	"shingo/protocol/liveness"
	"shingo/protocol/lockcheck"
	"shingocore/internal/lockorder"
)

// after.go: work a synchronous subscriber must not do on the emitter's
// goroutine. Many emits happen inside the scan lock (a door's OrderReceived, a
// pass's terminal events, the lane gate's chapter end), and a subscriber that
// acquires an order, or creates one that is then acquired, needs that lock: a
// sync.Mutex taken twice on one goroutine waits for itself, and Core freezes.
// The two count hooks hand their checks here too, so the one inbound reader
// does not wait behind a refill's acquire (ThresholdMonitor.evaluateAfter).
// One goroutine runs the work in the order handed over; handing over never
// blocks and takes only this queue's leaf lock. The freeze alarm watches the
// drain, and depth (on Core Health) is the work not yet finished.
// PIN: TestDoorPin_ABinUpdateInsideTheScanLockDoesNotFreezeCore
type afterQueue struct {
	mu    lockcheck.Mutex[lockorder.AfterQueue]
	work  []func()
	wake  chan struct{}
	logFn func(string, ...any)

	started atomic.Bool
	ended   chan struct{} // closed when run returns

	turnover atomic.Pointer[liveness.Loop]
	depth    atomic.Int64
}

func newAfterQueue(logFn func(string, ...any)) *afterQueue {
	return &afterQueue{wake: make(chan struct{}, 1), ended: make(chan struct{}), logFn: logFn}
}

// join waits, after stop has closed, for the work in hand: run starts no more
// (TestAfterQueue_StopWaitsForTheWorkInHand). A queue never run returns at once.
func (q *afterQueue) join() {
	if q.started.Load() {
		<-q.ended
	}
}

// later hands fn to the queue's goroutine.
func (q *afterQueue) later(fn func()) {
	q.depth.Add(1)
	q.mu.Lock()
	q.work = append(q.work, fn)
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// run serves the queue until stop closes. The work in hand then finishes
// (Engine.Stop joins it) and work still queued is dropped; the engine is going
// down. Six kinds are handed here (every later call: wiring.go,
// wiring_lane_gate.go, Engine.caughtUp, ThresholdMonitor.evaluateAfter,
// Engine.returnSetDownBins and Engine.unwindSwapPeer); what the next engine does about each:
//   - a resumed parent's acquire (resumeAcquire): the parent is left
//     `pending`, which the restart's own write has told its station; the boot
//     scan (startBootScan) asks it, and the write where it lands tells the
//     station. PIN: TestResume_AnAcquireDroppedAtStopIsAskedAndToldByTheNextEngine;
//   - a threshold recheck (BinUpdated, or a count's: its message's offset is
//     committed by then): the monitor's startup sweep evaluates every binding;
//   - a swap request's contradiction note: lost; it is a log line and a chip;
//   - a home clear's re-run (RerunClearsFor): the lane liveness floor's 60 s
//     tick runs it again (dispatch sweepVacateWaiters);
//   - an ended order's set-down bins' return: the stranded sweep's slow pass
//     makes it (sweepStrandedBins, through returnSetDownBinsOf);
//   - a dead swap leg's partner that did not read: not asked again. One not yet
//     sent is asked at its next pass (dispatch applySwapGates); one on its way
//     goes on until a person cancels it.
func (q *afterQueue) run(stop <-chan struct{}) {
	q.started.Store(true)
	defer close(q.ended)
	for {
		select {
		case <-stop:
			return
		case <-q.wake:
		}
		for {
			// Read before each piece: a join that found the queue not yet
			// started returned at once, and stop had closed before it looked.
			select {
			case <-stop:
				return
			default:
			}
			q.mu.Lock()
			if len(q.work) == 0 {
				q.mu.Unlock()
				break
			}
			fn := q.work[0]
			q.work = q.work[1:]
			q.mu.Unlock()
			q.turnover.Load().Turn(func() { q.do(fn) })
			q.depth.Add(-1)
		}
	}
}

func (q *afterQueue) do(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			msg := "engine: after-emit work panicked: %v\n%s"
			if q.logFn != nil {
				q.logFn(msg, r, debug.Stack())
				return
			}
			log.Printf(msg, r, debug.Stack())
		}
	}()
	fn()
}

// WatchAfterQueue marks the after-queue's drain for the freeze alarm.
func (e *Engine) WatchAfterQueue(l *liveness.Loop) { e.after.turnover.Store(l) }

// AfterQueueDepth is the after-emit work handed over and not yet finished.
func (e *Engine) AfterQueueDepth() int64 { return e.after.depth.Load() }
