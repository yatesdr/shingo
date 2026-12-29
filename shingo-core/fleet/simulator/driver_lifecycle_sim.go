//go:build sim

package simulator

import (
	"context"
	"fmt"
	"log"
	"math/rand"
	"os"
	"strconv"

	"shingo/protocol/clock"
	"shingocore/config"
	"shingocore/fleet"
)

// Compile-time check: DriverStarter is only implemented in sim builds.
var _ fleet.DriverStarter = (*SimulatorBackend)(nil)

// typedDriver returns the typed Driver pointer stored in the backend's driver
// field. The field is `any` in the base struct so the package compiles without
// the sim tag; this accessor gives sim-tagged callers the typed pointer.
func (s *SimulatorBackend) typedDriver() *Driver {
	d, _ := s.driver.(*Driver)
	return d
}

// NewDriverFromConfig creates the sim order-lifecycle driver and stores it on
// the backend. Its goroutine does not start: StartDriver does, after the
// engine's event handlers are wired, or the first FINISHED reaches no handler.
//
// It turns the append-timeout injection on from AppendTimeoutEnv, and accept-held
// from AcceptHeldEnv. A value that is not a rate in [0, 1], or not a boolean,
// stops the start: a run that asked for an injection and got none would read
// as clean.
func (s *SimulatorBackend) NewDriverFromConfig(cfg config.SimConfig, clk clock.Clock, rng *rand.Rand) {
	s.driver = NewDriver(s, cfg, clk, rng)
	if v := os.Getenv(AppendTimeoutEnv); v != "" {
		rate, err := strconv.ParseFloat(v, 64)
		if err == nil && rate != 0 {
			err = s.SetAppendTimeoutRate(rate)
		}
		if err != nil {
			log.Fatalf("[sim] %s=%q: %v", AppendTimeoutEnv, v, err)
		}
	}
	if v := os.Getenv(AcceptHeldEnv); v != "" {
		on, err := strconv.ParseBool(v)
		if err == nil && on {
			err = s.SetAcceptHeldBlocks(true)
		}
		if err != nil {
			log.Fatalf("[sim] %s=%q: %v", AcceptHeldEnv, v, err)
		}
	}
}

// StartDriver launches the driver goroutine. Call AFTER engine event wiring so
// FINISHED events reach live handlers. Implements fleet.DriverStarter.
func (s *SimulatorBackend) StartDriver(ctx context.Context) error {
	d := s.typedDriver()
	if d == nil {
		return fmt.Errorf("simulator: driver not created — call NewDriverFromConfig first")
	}
	go d.run(ctx)
	return nil
}
