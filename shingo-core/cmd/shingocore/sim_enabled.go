//go:build sim

package main

import (
	"context"
	"fmt"
	"log"
	"math/rand"
	"os"
	"time"

	"shingo/protocol/clock"
	"shingocore/config"
	"shingocore/fleet"
	"shingocore/fleet/simulator"
	"shingocore/messaging"
	"shingocore/simrig"
)

// simGuard enforces the SHINGO_ALLOW_SIM env gate and prints the loud
// not-for-production banner. Called from main right after config load when
// cfg.Sim.Enabled. This file is compiled only into -tags sim builds.
func simGuard() {
	if os.Getenv("SHINGO_ALLOW_SIM") != "1" {
		log.Fatal("[sim] sim.enabled=true but SHINGO_ALLOW_SIM=1 is not set; refusing to start")
	}
	log.Printf("[sim] ================ SIMULATION MODE — NOT FOR PRODUCTION ================")
}

// newSimBackend constructs the in-memory fleet simulator and its driver, which
// advances orders on the sim clock in place of the SEER RDS poller. It does
// not start the driver (ctx is unused): Engine.Start does, through
// fleet.DriverStarter, once the event handlers are wired, with a background
// context, so the driver lives for the process.
//
// The PRNG is seeded from cfg.Sim.Seed for reproducible runs; a 0 seed is
// derived from the clock and logged so any run can be replayed by pinning it.
func newSimBackend(ctx context.Context, cfg *config.Config) (fleet.TrackingBackend, error) {
	seed := cfg.Sim.Seed
	if seed == 0 {
		seed = time.Now().UnixNano()
		log.Printf("[sim] no sim.seed set; derived seed %d (set sim.seed to reproduce this run)", seed)
	}
	// The shared builders, so Core and Edge build the same clock: they must
	// agree on epoch, anchor and cap (clock.BuildSimClock). The anchor is the
	// run's, not the config's; clock.ResolveAnchor says why and is the same
	// function on both binaries. SetDefault wires clock.Now() to sim time.
	simEpoch, simAnchor, anchorSrc, err := clock.ResolveAnchor(cfg.Sim.Epoch, cfg.Sim.AnchorWall)
	if err != nil {
		log.Fatalf("[sim] %v", err)
	}
	if anchorSrc == clock.AnchorEnv {
		log.Printf("[sim] anchor from %s=%s (shared by every process in this run)",
			clock.AnchorEnv, simAnchor.Format(time.RFC3339))
	}
	clk, mode := clock.BuildSimClock(simEpoch, simAnchor, cfg.Sim.Speed, cfg.Sim.MaxSpeed)
	if banner := simClockBanner(mode, clk, simEpoch, simAnchor); banner != "" {
		log.Print(banner)
	}
	if clk.RequestedSpeed() > clk.Speed() {
		log.Printf("[sim] REQUESTED %.0f x BUT RUNNING %.0f x - capped at sim.max_speed (<= 0: clock.DefaultSimMaxSpeed).\n"+
			"      Past the cap the clock outruns the choreography and the loop wedges; above the\n"+
			"      default cap is untested. sim.speed MUST MATCH core and every edge and is changed in\n"+
			"      their config files, never through POST /api/sim/speed (a live change re-anchors one\n"+
			"      process and breaks the core-edge sync). Changing it is a down -v, not a restart.\n"+
			"      docs/dev-env/sim.md.",
			clk.RequestedSpeed(), clk.Speed())
	}
	clock.SetDefault(clk)
	rng := rand.New(rand.NewSource(seed))

	sim := simulator.New(simulator.WithClock(clk))
	sim.NewDriverFromConfig(cfg.Sim, clk, rng)

	log.Printf("[sim] fleet simulator ready (seed=%d transit=%s jitter=%.0f%% fail_rate=%.2f) — driver starts after engine wiring",
		seed, cfg.Sim.TransitTime, cfg.Sim.JitterPct*100, cfg.Sim.FailRate)
	// Scene-sync is not implemented on purpose: SceneSync treats the backend's
	// scene as authoritative and would delete the seeded nodes, so the robot
	// map stays empty. The capabilities the line names have no sim twin.
	log.Printf("[sim] fleet capabilities unavailable: scene-sync, vendor-proxy, vendor-commander, fire-alarm, node-occupancy")
	return sim, nil
}

// simClockBanner is the line newSimBackend logs naming the sim clock's mode
// and speed. The Edge's (shingoedge simClockBanner) says the same of a
// fast-forward clock: past the catch-up, Now() and every ticker run at 1×
// (clock.SimClock.effectiveNowRate, pin TestClampedClockSlowsItsWaitsToo).
// PIN: TestSimClockBanner_TheClampSlowsTheTickersToo
func simClockBanner(mode clock.SimMode, clk *clock.SimClock, epoch, anchor time.Time) string {
	switch mode {
	case clock.SimRunning:
		return fmt.Sprintf("[sim] live clock: running %.1f× wall, per-process anchor (set sim.anchor_wall in BOTH "+
			"core+edge to stop clock drift; set sim.speed in every process's config, never via POST /api/sim/speed)", clk.Speed())
	case clock.SimSyncedRunning:
		// The mode that sustains the multiplier: no clamp, so Now() and the
		// tickers agree, and a shared anchor, so Core and Edge do too.
		return fmt.Sprintf("[sim] synced running clock: %.0f× wall, sustained (epoch=%s anchor=%s; no wall clamp, "+
			"so Now() and every ticker run at the same speed) — Core/Edge in lockstep",
			clk.Speed(), epoch.Format(time.RFC3339), anchor.Format(time.RFC3339))
	case clock.SimSyncedFastForward:
		// The banner names the catch-up, the one window this clock outruns the
		// wall: past it, Now() and every ticker run at 1×, so "speed=N×" alone
		// would make a run that has caught up look fast.
		return fmt.Sprintf("[sim] fast-forward clock (synced): epoch=%s anchor=%s speed=%.0f× while catching up "+
			"to wall, then Now() and every ticker clamp to 1× — Core/Edge in lockstep",
			epoch.Format(time.RFC3339), anchor.Format(time.RFC3339), clk.Speed())
	case clock.SimUnsyncedFastForward:
		return fmt.Sprintf("[sim] fast-forward clock (UNSYNCED — set sim.anchor_wall in BOTH core+edge to stop clock drift): "+
			"epoch=%s speed=%.0f× while catching up to wall, then Now() and every ticker clamp to 1×",
			epoch.Format(time.RFC3339), clk.Speed())
	}
	return ""
}

// simLogPageFault is the page rig's fault (simrig.Pages) for
// CoreDataService.SetLogPageFault when the sim runs, nil when it does not.
// PIN: TestSimBuild_ThePageFaultIsThePageRig
func simLogPageFault(cfg *config.Config) messaging.LogPageFault {
	if !cfg.Sim.Enabled {
		return nil
	}
	log.Printf("[sim] each log page passes the page rig before it commits (simrig; POST /api/sim/rig/log-page arms one)")
	return simrig.Pages.Fault
}
