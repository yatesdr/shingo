// stranded_drop.go: the one reading that describes where a bin was set down.
// The deck is sampled, not evented, so "where did it go" is whatever the robot
// reported on the tick the deck first read empty, and that reading decays
// within seconds as the robot drives on. So the sample is frozen on the first
// at-rest empty tick and re-resolved afterwards: the raw reading, not its
// resolution, since a failed resolution would cement what a later scene sync
// could fix, and a resolved node can be renamed by the next node sync.
// PIN: TestCarriedBin_PlacementSurvivesTheStationFieldDecaying
// PIN: TestCarriedBin_LateSceneSyncResolvesAFrozenReading

package engine

import (
	"time"

	"shingo/protocol/clock"
	"shingocore/fleet"
)

// dropObservation is the raw sample: what the robot reported, not what Core
// made of it. At is Core's poll time, not the robot's (robot clocks drift),
// and is shown to an operator as when the bin was set down. LiftHeight rides
// with JackState because the note renders both, from one moment.
type dropObservation struct {
	RobotID        string
	CurrentStation string
	LastStation    string
	X, Y, Angle    float64
	JackState      int
	LiftHeight     float64
	At             time.Time
}

// observeDrop takes the sample. Nothing is interpreted here.
func observeDrop(robotID string, r fleet.RobotStatus, at time.Time) dropObservation {
	return dropObservation{
		RobotID:        robotID,
		CurrentStation: r.CurrentStation,
		LastStation:    r.LastStation,
		X:              r.X,
		Y:              r.Y,
		Angle:          r.Angle,
		JackState:      r.JackState,
		LiftHeight:     r.LiftHeight,
		At:             at,
	}
}

// status rebuilds the fields strandedNote renders, so the note and the audit
// speak from the frozen sample without every renderer growing a second
// signature.
func (d dropObservation) status() fleet.RobotStatus {
	return fleet.RobotStatus{
		VehicleID:      d.RobotID,
		CurrentStation: d.CurrentStation,
		LastStation:    d.LastStation,
		X:              d.X,
		Y:              d.Y,
		Angle:          d.Angle,
		JackState:      d.JackState,
		LiftHeight:     d.LiftHeight,
	}
}

// deckWitnessRecency bounds the gap between the reading that last showed this
// bin's deck loaded and the one that shows it empty: inside it the two are a
// transition this process watched, outside it two snapshots with a hole
// between, and a bin can leave a deck through a hole (a fleet gone
// unreachable, an AMR off the WiFi). It is twice the slower cadence that
// refreshes the mark: sweepCarriedBins runs on the 2-second robot poll
// (robotRefreshLoop, engine_background.go) and the reconciliation loop
// (sweepStrandedBins through sweepCarriedBinsAll, driven from
// startReconciliationLoop by cfg.Staging.SweepInterval, a configuration value),
// and the poll sits behind robotRefreshLoop's fleet-hash short-circuit.
// PIN: TestCarriedBin_ATelemetryGapIsNotAWitnessedDrop
func (e *Engine) deckWitnessRecency() time.Duration {
	if e.cfg == nil || e.cfg.Staging.SweepInterval <= 0 {
		return defaultDeckWitnessRecency
	}
	return 2 * e.cfg.Staging.SweepInterval
}

// defaultDeckWitnessRecency is twice config's shipped staging.sweep_interval,
// for the nil-config path (tests construct an Engine without one).
const defaultDeckWitnessRecency = 10 * time.Minute

// markDeckLoaded records when this process last saw this bin's deck loaded:
// the witness. The freeze forms only on a loaded-to-empty transition this
// process watched, so a carried bin whose deck reads empty with no recent mark
// is the unwitnessed case by construction. An instant, not a bool: a Core that
// saw the deck loaded an hour ago and heard nothing since has not watched.
func (e *Engine) markDeckLoaded(binID int64) {
	e.dropObsMu.Lock()
	defer e.dropObsMu.Unlock()
	if e.deckSeenLoaded == nil {
		e.deckSeenLoaded = map[int64]time.Time{}
	}
	e.deckSeenLoaded[binID] = clock.Now().UTC()
}

// dropVerdict is what the watch is entitled to do with a bin whose deck reads
// empty.
//
// Four answers and not two, because the three refusals are three different
// things to tell an operator: Core was not running, Core was running but deaf,
// and Core watched the drop but never got to act on it in time. Collapsing them
// would hand the floor one sentence for three situations whose next actions
// differ.
type dropVerdict int

const (
	// dropUsable: a sample this process took, still inside the window.
	dropUsable dropVerdict = iota
	// dropUnwitnessed: no mark at all — Core restarted after the unload.
	dropUnwitnessed
	// dropGapped: a mark, but older than deckWitnessRecency — Core was up and
	// heard nothing about this robot in between.
	dropGapped
	// dropExpired: a witnessed sample that outlived the inference window
	// without a placement ever becoming possible.
	dropExpired
)

// freezeDrop returns what the watch may act on for this bin, taking the sample
// now if this is the first at-rest empty tick after a recent loaded reading.
// Unwitnessed means anomaly, with no agreement-with-intent fallback: the freeze
// dies with Core, an operator may have taken the bin off while Core was down,
// and the robot parks at its order's destination often enough to agree with a
// bin a person carried elsewhere. An expired sample is returned, not dropped:
// a re-taken one would resolve to wherever the robot stands by then.
// PIN: TestCarriedBin_UnwitnessedUnloadAfterARestartIsNeverPlaced
// PIN: TestCarriedBin_AnExpiredObservationDeclinesAndIsNeverRetaken
func (e *Engine) freezeDrop(binID int64, obs dropObservation, window time.Duration) (dropObservation, dropVerdict) {
	e.dropObsMu.Lock()
	defer e.dropObsMu.Unlock()
	if frozen, ok := e.dropObs[binID]; ok {
		if clock.Now().UTC().Sub(frozen.At) > window {
			return frozen, dropExpired
		}
		return frozen, dropUsable
	}
	seen, ok := e.deckSeenLoaded[binID]
	switch {
	case !ok:
		return dropObservation{}, dropUnwitnessed
	case obs.At.Sub(seen) > e.deckWitnessRecency():
		return dropObservation{}, dropGapped
	}
	if e.dropObs == nil {
		e.dropObs = map[int64]dropObservation{}
	}
	e.dropObs[binID] = obs
	return obs, dropUsable
}

// heldDrop is the frozen sample the watch already took for a bin, if any, and
// whether it has outlived window. It takes nothing: a bin with no frozen
// sample has no answer here, and the caller falls back to what it can read.
func (e *Engine) heldDrop(binID int64, window time.Duration) (obs dropObservation, expired, ok bool) {
	e.dropObsMu.Lock()
	defer e.dropObsMu.Unlock()
	obs, ok = e.dropObs[binID]
	if !ok {
		return dropObservation{}, false, false
	}
	return obs, clock.Now().UTC().Sub(obs.At) > window, true
}

// forgetDrop discards a bin's frozen sample: when the bin is placed, and when a
// recovery order takes over the question. The seen-loaded mark is kept: a
// recovery order that fails leaves the bin on the same deck, and clearing the
// witness would make the next empty tick read as a restart.
func (e *Engine) forgetDrop(binID int64) {
	e.dropObsMu.Lock()
	delete(e.dropObs, binID)
	e.dropObsMu.Unlock()
}

// pruneDropObservations drops what no watched bin is entitled to any more,
// against the watched population only: live is every bin on a carrier node or
// at _TRANSIT (sweepCarriedBins), so a bin that left by any route is pruned and
// the maps stay bounded. Age is not a reason to delete: dropping an old sample
// left the witness to authorise a fresh one, taken hours after the drop;
// freezeDrop decides age where the answer is used.
func (e *Engine) pruneDropObservations(live map[int64]bool) {
	e.dropObsMu.Lock()
	defer e.dropObsMu.Unlock()
	for id := range e.dropObs {
		if !live[id] {
			delete(e.dropObs, id)
		}
	}
	for id := range e.deckSeenLoaded {
		if !live[id] {
			delete(e.deckSeenLoaded, id)
		}
	}
	for id := range e.returnAttempted {
		if !live[id] {
			delete(e.returnAttempted, id)
		}
	}
}
