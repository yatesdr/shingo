//go:build !sim

package main

import (
	"context"
	"fmt"
	"log"

	"shingocore/config"
	"shingocore/engine"
	"shingocore/fleet"
	"shingocore/messaging"
)

// simGuard in a non-sim build: sim.enabled is a misconfiguration, as a
// production binary contains no sim code, so it refuses loudly rather than
// ignoring the flag.
func simGuard() {
	log.Fatal("[sim] sim.enabled=true but this binary was built without -tags sim; rebuild with -tags sim to use simulation mode")
}

// newSimBackend exists so main.go compiles without the sim tag. It is not
// reached: main calls simGuard() first when cfg.Sim.Enabled, and simGuard
// exits in the !sim build. Returning an error keeps the seam honest should
// that order change.
func newSimBackend(ctx context.Context, cfg *config.Config) (fleet.TrackingBackend, error) {
	return nil, fmt.Errorf("this binary was built without sim support; rebuild with -tags sim")
}

// simWatch exists so main.go compiles without the sim tag; like newSimBackend
// it is not reached (simGuard exits first).
func simWatch(*engine.Engine) {}

// simLogPageFault is nil in a production build: main installs no page fault,
// and the data service runs none.
// PIN: TestProductionBuild_NoPageFaultIsInstalled
func simLogPageFault(*config.Config) messaging.LogPageFault { return nil }
