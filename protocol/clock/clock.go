// Package clock provides an injectable time source, so sim code runs on a wall
// clock in dev and a deterministic manual clock in tests. Sim timing (the robot
// driver, the fake-WarLink tickers, the sim-operator delays) should take a Clock
// rather than call time.Now, time.After or time.NewTicker directly.
package clock

import (
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)

	"shingo/protocol/lockcheck"
	"time"
)

// Clock is the injectable time source.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
	NewTicker(d time.Duration) Ticker
}

// Ticker is the subset of *time.Ticker the sim depends on.
type Ticker interface {
	C() <-chan time.Time
	Stop()
	// Reset changes the interval, in the clock's own time domain — so on a sim
	// clock the new duration is simulated, like the one the ticker was built
	// with. Loops whose cadence is re-read from config on every tick (the PLC
	// poll rate) need it; without it they would be stuck at the rate in force
	// when the loop started.
	Reset(d time.Duration)
}

var (
	_ Clock = realClock{}
	_ Clock = (*Manual)(nil)
)

// Real returns a Clock backed by the standard library — the dev/production impl.
func Real() Clock { return realClock{} }

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }
func (realClock) NewTicker(d time.Duration) Ticker       { return realTicker{time.NewTicker(d)} }

type realTicker struct{ t *time.Ticker }

func (r realTicker) C() <-chan time.Time   { return r.t.C }
func (r realTicker) Stop()                 { r.t.Stop() }
func (r realTicker) Reset(d time.Duration) { r.t.Reset(d) }

// The process default clock, read by Now, Default and AsSimClock. It is
// realClock until sim startup installs its SimClock (SetDefault, which the sim
// builds' startup and tests call), so in production Now is time.Now. Now
// serves code with no Clock wired through its constructor (store layers, the
// protocol envelope, www handlers); code that already holds a Clock (the sim
// driver, the fake WarLink) should call that.

var (
	defaultMu lockcheck.RWMutex[lockcheck.ClockDefault]
	defaultCl Clock = realClock{}
)

// Now returns the current time from the default clock.  In production this is
// time.Now().  In sim it returns the injected simulated time.
func Now() time.Time {
	defaultMu.RLock()
	c := defaultCl
	defaultMu.RUnlock()
	return c.Now()
}

// Default returns the process clock itself, for periodic loops that need After
// or NewTicker rather than just Now. A loop whose work is simulated takes its
// cadence from here, so it keeps pace with the sim-time stamps it compares; one
// whose work is real (an SSE keepalive, a Kafka reconnect backoff, file
// retention) calls time directly. The rule and the kinds that stay wall are in
// docs/dev-env/sim.md, "Which loops scale with sim time". With no SimClock
// installed this is realClock, so Default().NewTicker(d) is time.NewTicker(d).
// A loop should read it when it starts, not cache it at construction: sim
// startup installs the SimClock during boot, and a clock captured before that
// stays the real one.
func Default() Clock {
	defaultMu.RLock()
	defer defaultMu.RUnlock()
	return defaultCl
}

// SetDefault replaces the process default clock; sim startup calls it once. It
// takes the default's lock, so it is safe beside Now, Default and AsSimClock,
// but a loop that already read Default keeps the clock it read.
func SetDefault(c Clock) {
	defaultMu.Lock()
	defaultCl = c
	defaultMu.Unlock()
}

// AsSimClock returns the process default clock as a *SimClock when sim mode
// installed one, else nil. It lets the dev speed endpoint reach SetSpeed/Speed
// without threading a clock handle through every constructor.
func AsSimClock() *SimClock {
	defaultMu.RLock()
	defer defaultMu.RUnlock()
	sc, _ := defaultCl.(*SimClock)
	return sc
}

// ScaleTTL converts a wall-time message-expiry budget into the clock domain the
// envelope is stamped in: protocol's NewEnvelope and NewDataEnvelope stamp exp
// from Now. Under a SimClock at speed S a sim TTL T is T/S of wall time, short
// enough for a pipeline hiccup to expire order-lifecycle messages (order.ack,
// order.update, order.delivered) and strand their orders; scaling by S keeps the
// real budget at T. It reads Speed, not the rate Now advances at, so once a
// clamping clock has caught up to wall every TTL is S times the configured one:
// over-generous, which strands nothing. With no SimClock installed, or speed
// <= 1, it returns d unchanged.
func ScaleTTL(d time.Duration) time.Duration {
	sc := AsSimClock()
	if sc == nil {
		return d
	}
	speed := sc.Speed()
	if speed <= 1 {
		return d
	}
	return time.Duration(float64(d) * speed)
}
