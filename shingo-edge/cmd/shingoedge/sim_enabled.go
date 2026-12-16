//go:build sim

package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingoedge/backup"
	"shingoedge/config"
	"shingoedge/engine"
	"shingoedge/plc"
	"shingoedge/plc/simwarlink"
	"shingoedge/simrig"
)

// simClock holds the clock constructed for sim mode, shared between
// simWarlinkClient and startSimSubsystems so the sim operator gets the same
// SimClock for scaled After() calls.
var simClock clock.Clock

// simGuard enforces the SHINGO_ALLOW_SIM env gate and prints the loud
// not-for-production banner. main calls it right after config load when
// cfg.Sim.Enabled; it is compiled only into -tags sim builds.
func simGuard() {
	if os.Getenv("SHINGO_ALLOW_SIM") != "1" {
		log.Fatal("[sim] sim.enabled=true but SHINGO_ALLOW_SIM=1 is not set; refusing to start")
	}
	log.Printf("[sim] ================ SIMULATION MODE — NOT FOR PRODUCTION ================")
}

// simWarlinkClient builds the fake WarLink client injected into the PLC manager
// in sim mode, or nil when sim is disabled, so engine.Config.Warlink stays nil
// and NewManager builds the real HTTP client. The fake's counter tickers run on
// context.Background(): they live for the process, like Core's sim driver. The
// fake itself outlives the process: it is kept in sim-plc.json beside the
// database (simwarlink.NewKeptFakeClient), so a restarted Edge finds its PLC
// counted on across the stop, as a plant's does; a down -v starts it fresh.
// It builds the sim clock, which simClock shares with startSimSubsystems.
func simWarlinkClient(cfg *config.Config) plc.WarlinkClient {
	if !cfg.Sim.Enabled {
		return nil
	}
	log.Printf("[sim] injecting fake WarLink client (%d sim process(es))", len(cfg.Sim.Processes))
	// The sim clock comes from the shared builder (clock.BuildSimClock, with
	// the default cap Core uses), so Core and Edge build it identically; any
	// divergence is silent drift across the Kafka seam. The anchor is the
	// run's, not the file's (clock.ResolveAnchor, the same function on both
	// binaries, says why). SetDefault wires clock.Now() to sim time.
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
	clock.SetDefault(clk) // wire the global now-provider so all clock.Now() use sim time
	simClock = clk
	kept := filepath.Join(filepath.Dir(cfg.DatabasePath), "sim-plc.json")
	log.Printf("[sim] the fake PLC is kept in %s: it counts on across an Edge stop", kept)
	return simwarlink.NewKeptFakeClient(context.Background(), cfg.Sim, clk, kept)
}

// simClockBanner is the line simWarlinkClient logs naming the sim clock's mode
// and speed. Core's (shingocore simClockBanner) says the same of a
// fast-forward clock: past the catch-up, Now() and every ticker run at 1×
// (clock.SimClock.effectiveNowRate, pin TestClampedClockSlowsItsWaitsToo).
// PIN: TestSimClockBanner_TheClampSlowsTheTickersToo
func simClockBanner(mode clock.SimMode, clk *clock.SimClock, epoch, anchor time.Time) string {
	switch mode {
	case clock.SimRunning:
		return fmt.Sprintf("[sim] live clock: running %.1f× wall, per-process anchor (set sim.anchor_wall in BOTH "+
			"core+edge to stop clock drift; set sim.speed in every process's config, never via POST /api/sim/speed)", clk.Speed())
	case clock.SimSyncedRunning:
		return fmt.Sprintf("[sim] synced running clock: %.0f× wall, sustained (epoch=%s anchor=%s; no wall clamp, "+
			"so Now() and every ticker run at the same speed) — must match core",
			clk.Speed(), epoch.Format(time.RFC3339), anchor.Format(time.RFC3339))
	case clock.SimSyncedFastForward:
		// The banner names the catch-up window, because that is the only time this
		// clock is faster than wall — see the matching sentence in core's.
		return fmt.Sprintf("[sim] fast-forward clock (synced): epoch=%s anchor=%s speed=%.0f× while catching up "+
			"to wall, then Now() and every ticker clamp to 1× — must match core",
			epoch.Format(time.RFC3339), anchor.Format(time.RFC3339), clk.Speed())
	case clock.SimUnsyncedFastForward:
		return fmt.Sprintf("[sim] fast-forward clock (UNSYNCED — set sim.anchor_wall in BOTH core+edge to stop clock drift): "+
			"epoch=%s speed=%.0f× while catching up to wall, then Now() and every ticker clamp to 1×",
			epoch.Format(time.RFC3339), clk.Speed())
	}
	return ""
}

// startSimSubsystems runs the sim-only edge startup after eng.Start(), behind
// this indirection so main.go names no sim-tagged code:
//
//   - start the WarLink poller: engine.Start() skips it (the dev config sets
//     warlink.enabled=false), and without the poll loop the production sim is
//     silently inert;
//   - wire the readiness gate into the fake PLC, so a starved machine stops
//     ticking (as the produce side's no_bin_bound hold does);
//   - start the sim operator (auto LOAD/CLEAR via the EventBus) when enabled,
//     on context.Background() and the sim clock (simClock).
//
// The WarLink fake is injected at engine.New(), so the poller dials it.
func startSimSubsystems(eng *engine.Engine, cfg *config.Config, wlClient plc.WarlinkClient) {
	log.Printf("[sim] starting WarLink poller explicitly (warlink.enabled=false in dev config)")
	eng.PLCManager().StartWarLinkPoller()

	// Wire the readiness gate into the fake PLC client.
	// Compose: calendar gate AND machine-readiness gate.
	if fake, ok := wlClient.(*simwarlink.FakeClient); ok && eng.DB() != nil {
		machineGate := makeReadinessGate(eng.DB().DB, fake.Overrun)
		cal := simwarlink.NewProductionCalendar(simwarlink.CalendarConfig{
			Enabled: cfg.Sim.Calendar.Enabled,
			Weekend: cfg.Sim.Calendar.Weekend,
			Shifts:  convertShifts(cfg.Sim.Calendar.Shifts),
		})

		gate := func(plcName string) bool {
			// Calendar gate: off-shift = no tick.
			if cal != nil && !cal.IsOnShift(clock.Now()) {
				return false
			}
			return machineGate(plcName)
		}

		if cal != nil {
			log.Printf("[sim] readiness gate wired (G3 + calendar: %d shifts, weekends=%v)",
				len(cfg.Sim.Calendar.Shifts), cfg.Sim.Calendar.Weekend)
		} else {
			log.Printf("[sim] readiness gate wired (G3, no calendar)")
		}
		fake.SetReadinessFunc(gate)
	}

	if cfg.Sim.Operators.Enabled {
		// Share the sim clock so operator LOAD/CLEAR delays re-pace with live
		// speed changes too (not a separate real clock).
		opClk := simClock
		if opClk == nil {
			opClk = clock.Real()
		}
		eng.StartSimOperator(context.Background(), cfg.Sim, opClk)
	}
}

// makeReadinessGate builds a function that checks whether a process's machine
// is ready to tick. A real PLC counts only when the machine cycles: starved
// (a consume node empty) or with no output bin (a produce node), it stops, so
// the fake PLC uses this to suppress the ticks a starved line could not make.
// The per-node conditions are engine.SimMachineReady's. overrun reports the
// PLC's overrun switch (simwarlink.FakeClient.Overrun, POST /api/sim/overrun):
// on, the PLC keeps counting past a full or absent produce carrier, and every
// other stop holds. It returns true on any error: a DB glitch should not stop
// the sim.
func makeReadinessGate(db *sql.DB, overrun func(plcName string) bool) simwarlink.ReadinessFunc {
	// The process and active style are resolved per-call from reporting_points
	// (keyed by the PLC name the fake WarLink passes) — no startup cache, so a
	// changeover that re-points rp.style_id is picked up on the very next tick.
	return func(plcName string) bool {
		// Resolve the process and active style for this PLC name from the
		// reporting_points table.
		var processID, styleID int64
		err := db.QueryRow(`
			SELECT p.id, s.id
			FROM reporting_points rp
			JOIN styles s ON rp.style_id = s.id
			JOIN processes p ON s.process_id = p.id
			WHERE rp.plc_name = ? AND rp.enabled = 1 AND s.deleted_at IS NULL
			LIMIT 1`, plcName).Scan(&processID, &styleID)
		if err != nil {
			return true // fail-open on DB error
		}

		// ONE SPELLING. The per-node conditions used to live here, and the sim
		// OPERATOR needs the same answer to decide when to press RELEASE — a
		// carrier is done exactly when the machine has stopped for want of it.
		// Two copies of that is how the two drift apart, and a drift at the zero
		// boundary deadlocks the rig. See engine.SimMachineReady.
		return engine.SimMachineReady(db, processID, styleID, overrun(plcName))
	}
}

// simInboundHook puts the receive-side rigs (simrig.Default) between the
// ingestor and the router when sim is on, so a rig armed through POST
// /api/sim/rig acts on a word from Core after it was read and before it is
// handled. With sim off it is next itself, as in a production build.
func simInboundHook(cfg *config.Config, next func(*protocol.Envelope)) func(*protocol.Envelope) {
	if !cfg.Sim.Enabled {
		return next
	}
	log.Printf("[sim] the words from Core pass the receive-side rigs first (simrig; POST /api/sim/rig arms one)")
	return simrig.Default.Wrap(next)
}

// simBackupStorage keeps the Edge's backups in sim-backups beside its database
// when sim is on, as the dev stack runs no S3, for the backup and restore rig
// (POST /api/sim/rig/edge-backup and /api/sim/rig/edge-restore).
func simBackupStorage(svc *backup.Service, cfg *config.Config) {
	if !cfg.Sim.Enabled {
		return
	}
	dir := filepath.Join(filepath.Dir(cfg.DatabasePath), "sim-backups")
	svc.UseDirStorage(dir)
	log.Printf("[sim] backups are kept in %s, not on S3 (POST /api/sim/rig/edge-backup takes one)", dir)
}

// convertShifts adapts config shift types to calendar shift types.
func convertShifts(shifts []config.SimShiftConfig) []simwarlink.ShiftConfig {
	out := make([]simwarlink.ShiftConfig, len(shifts))
	for i, s := range shifts {
		out[i] = simwarlink.ShiftConfig{Start: s.Start, End: s.End}
		for _, b := range s.Break {
			out[i].Breaks = append(out[i].Breaks, simwarlink.BreakConfig{Start: b.Start, End: b.End})
		}
	}
	return out
}
