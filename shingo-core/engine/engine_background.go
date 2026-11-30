package engine

import (
	"crypto/sha256"
	"encoding/json"
	"time"

	"shingocore/config"
	"shingocore/fleet"

	"shingo/protocol"
	"shingo/protocol/clock"
)

// ── Background loops ────────────────────────────────────────────────
//
// robotRefreshLoop keeps the in-memory robot status cache warm and
// only emits EventRobotsUpdated when the serialized state actually
// changes (SHA-256 compare), so UI subscribers don't re-render on
// every poll. claimSweepLoop runs the orphaned-claim passes on the configured
// staging sweep interval. (It also released staged bins whose staging had
// expired; staging no longer expires, resolveNodeStaging.)

// robotRefreshLoop polls robot status every 2 seconds, answers each live robot
// watch from the poll, and emits EventRobotsUpdated only when the robot state
// has actually changed. A watch that is new or changed between polls is
// answered at once from the latest poll (answerAskedRobotWatches), on this
// goroutine, so no answer can reach an Edge after a newer poll's.
//
// Its cadence is protocol.RobotPollInterval, the interval every
// robot.positions says it was sampled at. The hourly robot record caps the
// time one poll may credit at twice it (robot_hours.go).
func (e *Engine) robotRefreshLoop() {
	ticker := clock.Default().NewTicker(protocol.RobotPollInterval)
	defer ticker.Stop()
	var prevHash [sha256.Size]byte
	routesNotDrawn := map[string]routeNotDrawn{}
	for {
		select {
		case <-e.stopChan:
			return
		case <-e.robotWatchAsked:
			e.answerAskedRobotWatches(time.Now())
		case <-ticker.C():
			if !e.fleetConnected.Load() {
				continue
			}
			rl, ok := e.fleet.(fleet.RobotLister)
			if !ok {
				continue
			}
			robots, err := rl.GetRobotsStatus()
			if err != nil {
				e.dbg("engine: robot refresh: %v", err)
				continue
			}
			// Name each robot's planned route, and say which robots are moving,
			// before anything reads this poll: the cache, the hash below, the
			// robot-update frame and the robot feed all carry both. Moving is in
			// the hash, so a robot coming to rest moves it once, as its linger
			// runs out.
			now := time.Now()
			e.resolveRobotPaths(robots, routesNotDrawn)
			e.markRobotMotion(robots, now)
			// Update robot position cache (used for telemetry snapshots)
			e.robotsMu.Lock()
			e.latestPoll, e.latestPollAt = robots, now
			for _, r := range robots {
				// The fleet (SEER RDS) occasionally lists an unprovisioned slot
				// with no vehicle id; don't cache a keyless ghost — it renders as
				// a nameless fleet row and inflates the count for every consumer.
				if r.VehicleID == "" {
					continue
				}
				e.robotsCache[r.VehicleID] = r
			}
			e.robotsMu.Unlock()

			// Localization-confidence sampling taps THIS poll rather than
			// adding one. It also has to run before the unchanged-hash
			// short-circuit below: the readings worth keeping while a robot
			// sits still — degrading in place, stuck on a job, or lost —
			// are exactly the ones that leave the fleet hash untouched.
			e.sampleRobotConfidence(robots, now)

			// The hourly robot record taps the same poll, before the hash
			// short-circuit for the same reason: time connected and charging
			// accrues on the polls where nothing changed.
			e.tapRobotHours(robots, now)

			// The live robot feed (robot_watch.go): one robot.positions per
			// station with a live watch, before the hash short-circuit, since a
			// still robot is still answered. With no watch it does nothing. The
			// asks are cleared first, so one landing after the clear is answered
			// from this poll straight after it.
			e.robotWatches.takeAsked()
			e.publishRobotPositions(robots, now, nil)

			data, _ := json.Marshal(robots)
			hash := sha256.Sum256(data)
			if hash == prevHash {
				continue
			}
			prevHash = hash

			// A bin riding a deck is placed the moment the deck reports empty.
			// Behind the hash short-circuit, unlike the sampler: this wants a
			// transition, and jack_state is in the hashed status, so a deck
			// going 1 → 3 moves the hash. The reconciliation sweep re-checks the
			// same population, so a missed edge waits one interval.
			e.sweepCarriedBins()

			// A table turn re-asks its held orders on a status change (the
			// table angle and task state are hashed), behind the short-circuit
			// and an in-memory flag: the fleet hash moves on almost every tick,
			// and with no turn pending this asks nothing
			// (dispatch/table_turn_hold.go).
			if e.dispatcher != nil && e.dispatcher.TableTurnPending() {
				e.dispatcher.RedriveTableTurns(0)
			}

			e.Events.Emit(Event{
				Type:    EventRobotsUpdated,
				Payload: RobotsUpdatedEvent{Robots: robots},
			})
		}
	}
}

// laneLivenessFloorInterval is the MAXIMUM WAIT the floor imposes, not a poll
// rate: the longest an order that could be released can sit after the event that
// should have freed it went missing. Events do the work continuously; on a
// healthy plant this pass finds nothing.
//
// 60s, matching the fulfillment scanner's sweep, because they are the same kind
// of thing over different populations and two different numbers would invite the
// question of why.
const laneLivenessFloorInterval = 60 * time.Second

// laneLivenessFloorLoop is the lane liveness floor: the periodic pass over the
// two wait populations no other floor covers, gate-staged dwellers and
// compound legs Core has not yet handed to the fleet. What it drives is
// level-triggered and idempotent already, so the loop is only a trigger
// (dispatch.SweepLaneWaiters).
func (e *Engine) laneLivenessFloorLoop() {
	if e.dispatcher == nil {
		return
	}
	ticker := clock.Default().NewTicker(laneLivenessFloorInterval)
	defer ticker.Stop()
	for {
		select {
		case <-e.stopChan:
			return
		case <-ticker.C():
			// The count is deliberately not logged when zero. Every release it
			// makes writes its own recovery_actions record naming the order and
			// the cause; a periodic "floor released 0" line would be the cry-wolf
			// AdvanceStuckReshuffleParents warns about, one level up.
			if n := e.dispatcher.SweepLaneWaiters(); n > 0 {
				e.logFn("engine: lane liveness floor released %d order(s) an event should have — "+
					"see recovery_actions (%s) for the causes", n, "lane_floor_release")
			}
			// The standoff tripwire rides the same tick, after the floor: the
			// floor's re-drive clears a wait that only looked circular, so what
			// survives it is real. Alarm only, silent at zero: a line here means
			// a set of loaded robots is holding itself still.
			if n := e.dispatcher.SweepMutualDigHolds(); n > 0 {
				e.logFn("engine: %d MUTUAL DIG HOLD(S) detected — digs waiting on each other in a "+
					"closed loop that cannot self-clear. See recovery_actions (%s). Dig admission "+
					"is supposed to make this unreachable, so each one is a defect in the "+
					"usable-capacity claim", n, "dig_standoff_detected")
			}

			// The stalled-chapter watchdog runs last on the same tick, after the
			// passes that clear a chapter which only looked stuck. It resolves
			// rather than reports: a demand in `reshuffling` with an open leg is
			// a machine-owned wait no other sweep covers.
			if r := e.dispatcher.SweepStalledChapters(); r.Dissolved+r.Waiting+r.Residue > 0 {
				e.logFn("engine: stalled-chapter watchdog: %d dissolved and re-queued, %d waiting on a "+
					"committed vehicle, %d unresolvable — see recovery_actions (%s) for the last group, "+
					"which is the only one a human owes anything",
					r.Dissolved, r.Waiting, r.Residue, "chapter_stalled_unresolvable")
			}

			// THE OTHER WAY A DIG HELD FOREVER — its own lane, for a bin whose
			// demand had gone — was swept from here and no longer can be. A
			// finished dig keeps its corridor as its own outbound hold and that
			// hold ends with the demand, so the population this asked about does
			// not exist.
		}
	}
}

// claimSweepLoop periodically releases claims an order no longer owns.
func (e *Engine) claimSweepLoop() {
	// staging.ttl is retired: staging no longer expires (resolveNodeStaging).
	// This loop is where staged bins used to expire, so it is where a value
	// still set is reported: the key is accepted so no plant's file stops Core
	// from starting, and a value set there is ignored, and said so once.
	if e.cfg.Staging.TTL > 0 {
		e.logFn("engine: staging.ttl is set (%s) and ignored: staged bins no longer expire", e.cfg.Staging.TTL)
	}
	interval := e.cfg.Staging.SweepInterval
	if interval <= 0 {
		interval = config.DefaultStagingSweepInterval
	}
	// clock.Default(), not time.NewTicker: the sweep runs on the injected clock
	// so a simulated plant sweeps at its own rate. The rule is in
	// docs/dev-env/sim.md.
	ticker := clock.Default().NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-e.stopChan:
			return
		case <-ticker.C():
			orphaned, err := e.db.ReleaseOrphanedClaims()
			if err != nil {
				e.logFn("engine: orphan claim sweep error: %v", err)
			} else if orphaned > 0 {
				e.logFn("engine: released %d orphaned bin claims from terminal orders", orphaned)
			}
			// And the live-order arm, on the same tick with its own count: that
			// sweep heals a claim leaked past a terminal transition, this one
			// ownership drift under a running order, and a merged number could
			// not tell them apart. Each row is logged by the sweep; this is the
			// count.
			drifted, err := e.db.ReleaseAcquiringOrphanClaims()
			if err != nil {
				e.logFn("engine: acquiring-order orphan claim sweep error: %v", err)
			} else if drifted > 0 {
				e.logFn("engine: cleared %d orphaned claim(s) held by live acquiring orders — "+
					"two-books ownership drift, see the RECONCILIATION lines for which", drifted)
			}
		}
	}
}
