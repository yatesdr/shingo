package clock

import (
	"shingo/protocol/lockcheck"
	"sync"
	"time"
)

// SimClock is a clock whose simulated time advances at a speed multiplier
// relative to real time. Two modes:
//
//   - Fast-forward (NewSimClock, NewSimClockAnchored): epoch is in the past;
//     the clock advances at speed× until it catches up to wall-now, then clamps
//     and tracks real time. It replays history and joins the present.
//   - Running (NewRunningClock, NewRunningClockAnchored): the clock keeps
//     advancing at speed× past wall-now (no clamp), so a cranked sim sustains
//     N× indefinitely — a 20-minute transit completes in 20/speed real minutes.
//
// When speed = 1 a running clock behaves like Real(). Thread-safe.
type SimClock struct {
	mu          lockcheck.Mutex[lockcheck.SimClock]
	epoch       time.Time        // simulated start time
	speed       float64          // EFFECTIVE time multiplier (the rate the clock actually advances; clamped to maxSpeed)
	requested   float64          // last requested multiplier before clamping — for an honest "asked N×, running M×" readout
	maxSpeed    float64          // effective-speed cap; 0 = uncapped. Past this the clock degrades to the cap instead of outrunning the real choreography and wedging.
	start       time.Time        // wall instant epoch corresponds to: construction, the shared anchor, or the last re-anchor
	wallFn      func() time.Time // injectable for tests; defaults to time.Now
	clampToWall bool             // fast-forward stops at wall-now once caught up; a running clock does not
}

// clampLocked returns speed bounded by maxSpeed (when set). Caller holds s.mu.
func (s *SimClock) clampLocked(speed float64) float64 {
	if s.maxSpeed > 0 && speed > s.maxSpeed {
		return s.maxSpeed
	}
	return speed
}

// NewSimClock creates a fast-forward clock starting at epoch, advancing at the
// given multiplier, that clamps to wall-now once it catches up. speed <= 0
// defaults to 1.0.
func NewSimClock(epoch time.Time, speed float64) *SimClock {
	if speed <= 0 {
		speed = 1.0
	}
	return &SimClock{
		epoch:       epoch,
		speed:       speed,
		requested:   speed,
		start:       time.Now(),
		wallFn:      time.Now,
		clampToWall: true,
	}
}

// NewSimClockAnchored creates a fast-forward clock on a SHARED wall anchor:
// sim-now = epoch + effectiveSpeed × (wallNow − anchorWall), clamped to wall
// once caught up. Two processes given the same (epoch, anchorWall, speed,
// maxSpeed) compute the same simulated time at any wall instant, whenever each
// booted, so Core's and Edge's envelope stamps and expiries agree. The cap is
// baked into the effective speed without SetMaxSpeed's re-anchor, which would
// reset start to this process's wall-now. speed <= 0 defaults to 1.0; maxSpeed
// <= 0 means uncapped. A live SetSpeed re-anchors one process and breaks the
// sync.
// PIN: TestSimClockAnchored_TwoProcessesAgree
func NewSimClockAnchored(epoch, anchorWall time.Time, speed, maxSpeed float64) *SimClock {
	if speed <= 0 {
		speed = 1.0
	}
	s := &SimClock{
		epoch:       epoch,
		requested:   speed,
		maxSpeed:    maxSpeed,
		start:       anchorWall,
		wallFn:      time.Now,
		clampToWall: true,
	}
	s.speed = s.clampLocked(speed)
	return s
}

// NewRunningClockAnchored is NewRunningClock's synchronized twin: the same
// no-clamp, genuinely-speed× behaviour, computed from a SHARED (epoch, anchor)
// pair so two processes given the same config agree exactly. It is the "start
// here and run fast" intent, an epoch at or after its anchor; an epoch before
// it ("replay history, then join the present") is NewSimClockAnchored, which
// clamps. speed <= 0 defaults to 1.0; maxSpeed <= 0 means uncapped, and the cap
// is baked in as NewSimClockAnchored bakes it.
// PIN: TestEpochAtAnchorIsASyncedRunningClock
func NewRunningClockAnchored(epoch, anchorWall time.Time, speed, maxSpeed float64) *SimClock {
	if speed <= 0 {
		speed = 1.0
	}
	s := &SimClock{
		epoch:       epoch,
		requested:   speed,
		maxSpeed:    maxSpeed,
		start:       anchorWall,
		wallFn:      time.Now,
		clampToWall: false,
	}
	s.speed = s.clampLocked(speed)
	return s
}

// NewRunningClock creates a live clock that starts now and advances at `speed` ×
// real time with NO clamp — so a cranked sim keeps running N× faster than the
// wall clock instead of pinning to the present. speed <= 0 defaults to 1.0
// (≈ real time).
func NewRunningClock(speed float64) *SimClock {
	if speed <= 0 {
		speed = 1.0
	}
	now := time.Now()
	return &SimClock{
		epoch:       now,
		speed:       speed,
		requested:   speed,
		start:       now,
		wallFn:      time.Now,
		clampToWall: false,
	}
}

// DefaultSimMaxSpeed caps the effective sim multiplier when sim.max_speed is
// unset. The integration sim (real Core, Edge, Kafka and databases) processes
// the choreography only so fast; a clock that outruns it makes sim-time
// timeouts misfire and the loop wedges. Core and Edge should cap at the same
// value or their fast-forward clocks drift, which sharing this const through
// BuildSimClock holds. The cap is the fastest speed measured to work, and above
// it is untested: docs/dev-env/sim.md, "The speed ceiling is 10×".
// PIN: TestBuildSimClock_MaxSpeedDefault
const DefaultSimMaxSpeed = 10.0

// SimMode is which kind of clock BuildSimClock constructed, returned so the caller
// can log a binary-appropriate banner without re-deriving (and re-risking) the
// construction switch.
type SimMode int

const (
	SimRunning             SimMode = iota // live: no epoch, or no shared anchor and an epoch not yet past (dropped) → speed× from boot, no clamp, per-process anchor (drifts)
	SimSyncedFastForward                  // epoch BEFORE a shared anchor → replays history at speed×, then clamps to wall at 1×
	SimUnsyncedFastForward                // epoch before boot, no shared anchor → as above, and drifts vs the other binary
	// SimSyncedRunning is epoch AT OR AFTER a shared anchor: no clamp, so it
	// genuinely sustains speed×, and shared-anchor so two binaries agree. The
	// run's env anchor (ResolveAnchor) builds it.
	SimSyncedRunning
)

// BuildSimClock constructs the sim clock from (epoch, anchorWall, speed,
// maxSpeed) for every binary, so Core and Edge cannot differ in how they cap or
// anchor: a difference is silent cross-process clock drift. maxSpeed <= 0
// defaults to DefaultSimMaxSpeed. The shape picks the mode:
//
//	epoch before anchor   → SimSyncedFastForward: replay history, then clamp to wall
//	epoch at/after anchor → SimSyncedRunning: start here and run fast, in lockstep
//	epoch, no anchor      → SimUnsyncedFastForward; SimRunning if the epoch is not past
//	no epoch              → SimRunning
//
// The synced modes bake the cap in, as SetMaxSpeed would re-anchor to this
// process's wall-now. No config is refused (that check would read time.Now and
// reject a replay for aging): a clamped clock's waits follow its Now instead.
// PIN: TestBuildSimClock_Modes, TestEpochAtAnchorIsASyncedRunningClock
func BuildSimClock(epoch, anchorWall time.Time, speed, maxSpeed float64) (*SimClock, SimMode) {
	if maxSpeed <= 0 {
		maxSpeed = DefaultSimMaxSpeed
	}
	if epoch.IsZero() {
		clk := NewRunningClock(speed)
		clk.SetMaxSpeed(maxSpeed)
		return clk, SimRunning
	}

	// No shared anchor means the clock anchors on this process's own wall-now,
	// so that is the anchor every question below is asked about.
	anchor, synced := anchorWall, true
	if anchorWall.IsZero() {
		anchor, synced = time.Now(), false
	}

	if !epoch.Before(anchor) {
		// "Start here and run fast." Without a shared anchor that is the
		// epoch.IsZero() arm's NewRunningClock, and the configured epoch is
		// dropped.
		if !synced {
			clk := NewRunningClock(speed)
			clk.SetMaxSpeed(maxSpeed)
			return clk, SimRunning
		}
		return NewRunningClockAnchored(epoch, anchor, speed, maxSpeed), SimSyncedRunning
	}

	if synced {
		return NewSimClockAnchored(epoch, anchor, speed, maxSpeed), SimSyncedFastForward
	}
	clk := NewSimClock(epoch, speed)
	clk.SetMaxSpeed(maxSpeed)
	return clk, SimUnsyncedFastForward
}

// effectiveNowRate is the rate at which Now is ACTUALLY advancing right now: 1
// once a clamping clock has caught up to wall, else speed. After and the ticker
// pump divide by it, so a clock's waits and its Now agree on how fast the world
// is going. Caller must NOT hold s.mu.
// PIN: TestClampedClockSlowsItsWaitsToo
func (s *SimClock) effectiveNowRate() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clampToWall {
		wallNow := s.wallFn()
		simNow := s.epoch.Add(time.Duration(float64(wallNow.Sub(s.start)) * s.speed))
		if simNow.After(wallNow) {
			return 1 // caught up: this clock is tracking wall, and so do its waits
		}
	}
	return s.speed
}

// Now returns the current simulated time.
func (s *SimClock) Now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nowLocked()
}

func (s *SimClock) nowLocked() time.Time {
	wallNow := s.wallFn()
	elapsed := wallNow.Sub(s.start)

	// Simulated time = epoch + speed × elapsed
	simNow := s.epoch.Add(time.Duration(float64(elapsed) * s.speed))

	// Fast-forward clocks clamp at wall-now once caught up; a running (live)
	// clock keeps advancing past wall-now so the sim sustains N×.
	if s.clampToWall && simNow.After(wallNow) {
		return wallNow
	}
	return simNow
}

// After returns a channel that fires after simulated duration d. The real wait
// is d / effectiveNowRate, not d/speed: a clamped clock waits in wall time
// because it is passing wall time.
func (s *SimClock) After(d time.Duration) <-chan time.Time {
	realDur := time.Duration(float64(d) / s.effectiveNowRate())
	return time.After(realDur)
}

// NewTicker returns a ticker that fires every simulated duration d. The real
// interval is d / effectiveNowRate, recomputed on every tick so a live SetSpeed
// (or the clamp) re-paces the ticker on the next cycle — this is what lets the
// dev speed toggle change the production/transit rate mid-run. The channel
// delivers the current simulated time at each tick, and drops a tick the
// consumer has not taken, as time.Ticker does.
func (s *SimClock) NewTicker(d time.Duration) Ticker {
	t := &simTicker{
		clk:     s,
		baseDur: d,
		ch:      make(chan time.Time, 1),
		stop:    make(chan struct{}),
	}
	go t.pump()
	return t
}

type simTicker struct {
	clk      *SimClock
	mu       lockcheck.Mutex[lockcheck.SimTimer]
	baseDur  time.Duration // simulated interval between ticks; guarded by mu (Reset)
	ch       chan time.Time
	stop     chan struct{}
	stopOnce sync.Once
}

func (t *simTicker) C() <-chan time.Time { return t.ch }

// Reset changes the SIMULATED interval. pump re-reads baseDur every cycle, so
// the new rate takes effect on the next tick rather than needing the ticker
// rebuilt — the same property that lets a live SetSpeed re-pace it.
func (t *simTicker) Reset(d time.Duration) {
	t.mu.Lock()
	t.baseDur = d
	t.mu.Unlock()
}

// base reads the simulated interval under lock, for pump.
func (t *simTicker) base() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.baseDur
}

// Stop halts the ticker. Idempotent — safe to call more than once, matching
// time.Ticker.Stop, so a defer plus an explicit Stop can't double-close.
func (t *simTicker) Stop() {
	t.stopOnce.Do(func() { close(t.stop) })
}

// pump arms a one-shot timer each cycle at the CURRENT speed, so a live
// SetSpeed takes effect on the very next tick instead of staying frozen at the
// rate in force when the ticker was created.
func (t *simTicker) pump() {
	for {
		realDur := time.Duration(float64(t.base()) / t.clk.currentSpeed())
		if realDur < time.Millisecond {
			realDur = time.Millisecond // floor to avoid spinning
		}
		timer := time.NewTimer(realDur)
		select {
		case <-t.stop:
			timer.Stop()
			return
		case <-timer.C:
			now := t.clk.Now()
			select {
			case t.ch <- now:
			default: // non-blocking: coalesce if consumer is slow
			}
		}
	}
}

// SetSpeed changes the speed multiplier live, re-anchored so simulated time
// carries on from where it is. Now and After use it from their next call and
// existing tickers from their next cycle (pump re-reads the rate). The
// effective speed is capped at maxSpeed; RequestedSpeed keeps the request. On a
// shared anchor it re-anchors this process alone and breaks the sync.
func (s *SimClock) SetSpeed(speed float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if speed <= 0 {
		speed = 1.0
	}
	s.requested = speed
	// Re-anchor: the new speed starts from the current sim time. A running
	// clock keeps its accumulated lead over wall-now; only a fast-forward clock
	// clamps the re-anchor point.
	simNow := s.nowLocked()
	wallNow := s.wallFn()
	if s.clampToWall && simNow.After(wallNow) {
		simNow = wallNow
	}
	s.epoch = simNow
	s.start = wallNow
	// Past the cap the request is kept but the clock runs at the cap
	// (DefaultSimMaxSpeed says why).
	s.speed = s.clampLocked(speed)
}

// SetMaxSpeed sets the effective-speed cap and re-clamps the current speed,
// re-anchoring so the change is seamless. 0 = uncapped. BuildSimClock applies
// sim.max_speed through it for the modes with no shared anchor (the synced
// ones bake it in), so over-cranking the dev top-strip degrades to the cap
// instead of wedging the loop.
func (s *SimClock) SetMaxSpeed(max float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxSpeed = max
	simNow := s.nowLocked()
	wallNow := s.wallFn()
	if s.clampToWall && simNow.After(wallNow) {
		simNow = wallNow
	}
	s.epoch = simNow
	s.start = wallNow
	s.speed = s.clampLocked(s.requested)
}

// Epoch returns the simulated start time.
func (s *SimClock) Epoch() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch
}

// Speed returns the current EFFECTIVE multiplier (the rate the clock actually
// advances, after the maxSpeed clamp) — for the dev speed readout / endpoint.
func (s *SimClock) Speed() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.speed
}

// RequestedSpeed returns the last requested multiplier (pre-clamp). It exceeds
// Speed() when a request was capped by maxSpeed — lets the dev top-strip show
// "asked N×, running M×" honestly.
func (s *SimClock) RequestedSpeed() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requested
}

// MaxSpeed returns the effective-speed cap (0 = uncapped).
func (s *SimClock) MaxSpeed() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxSpeed
}

// currentSpeed is the ticker pump's rate: effectiveNowRate, not s.speed, so a
// clamped clock's tickers tick at wall rate; 1.0 if that is not positive.
func (s *SimClock) currentSpeed() float64 {
	if r := s.effectiveNowRate(); r > 0 {
		return r
	}
	return 1.0
}
