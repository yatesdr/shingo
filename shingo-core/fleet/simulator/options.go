package simulator

import "shingo/protocol/clock"

// Options controls simulated backend behavior.
type Options struct {
	failOnCreate bool        // inject fleet creation failures
	clk          clock.Clock // clock for terminal-order timestamps + eviction
}

// Option configures a SimulatorBackend.
type Option func(*Options)

// WithClock injects the clock used to stamp terminal-order timestamps (for
// eviction) and, via the driver, to time transitions. Defaults to clock.Real();
// tests pass a manual clock for deterministic eviction.
func WithClock(c clock.Clock) Option {
	return func(o *Options) { o.clk = c }
}

// WithCreateFailure makes every CreateOrder return an error, for a test of a
// fleet outage.
func WithCreateFailure() Option {
	return func(o *Options) { o.failOnCreate = true }
}
