// stranded_drop.go: the one reading that describes where a bin was set down.
// The deck is sampled, not evented, so "where did it go" is whatever the robot
// reported on the tick the deck first read empty, and that reading decays
// within seconds as the robot drives on. So the sample is frozen on the first
// at-rest empty tick and re-resolved afterwards: the raw reading, not its
// resolution, since a failed resolution would cement what a later scene sync
// could fix, and a resolved node can be renamed by the next node sync.
// A robot that has just restarted reads its deck down before it knows where it
// stands, so that sample's place is filled in when it comes (fillBlankDrops).
// PIN: TestCarriedBin_PlacementSurvivesTheStationFieldDecaying
// PIN: TestCarriedBin_LateSceneSyncResolvesAFrozenReading

package engine

import (
	"math"
	"time"

	"shingo/protocol/clock"
	"shingocore/fleet"
	"shingocore/service"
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
	// Blank is the last reading in which the robot still had no place; zero once
	// the sample has one, or can no longer be given one (fillBlankDrops).
	Blank time.Time
	// Unseen: this process last read the deck loaded longer ago than
	// deckWitnessRecency, so the drop moves no other bin's record aside.
	Unseen bool
}

// placeless: a robot that does not know where it is, as after a restart. (0,0)
// alone is a real place, so the station must be missing too.
func placeless(r fleet.RobotStatus) bool {
	return r.CurrentStation == "" && r.X == 0 && r.Y == 0
}

// standsAt: r is where the sample was taken, to within the robots' jitter.
func (d dropObservation) standsAt(r fleet.RobotStatus, jitter float64) bool {
	return math.Hypot(r.X-d.X, r.Y-d.Y) <= jitter
}

// observeDrop takes the sample. Nothing is interpreted here.
func observeDrop(robotID string, r fleet.RobotStatus, at time.Time) dropObservation {
	obs := dropObservation{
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
	if placeless(r) {
		obs.Blank = at
	}
	return obs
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
// The three refusals are three different things to tell an operator: Core was
// not running, Core was running but deaf, and Core watched the drop but never
// got to act on it in time. Collapsing them would hand the floor one sentence
// for three situations whose next actions differ. A place still to come is not
// a refusal: there is nothing to say or do yet.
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
	// dropPlaceToCome: the deck is down and the robot does not know where it is
	// yet. The caller writes nothing, and asks again.
	dropPlaceToCome
)

// verdict is what a kept sample is good for now.
func (d dropObservation) verdict(window time.Duration) dropVerdict {
	switch {
	case clock.Now().UTC().Sub(d.At) > window:
		return dropExpired
	case !d.Blank.IsZero():
		return dropPlaceToCome
	}
	return dropUsable
}

// freezeDrop returns what the watch may act on for this bin, taking the sample
// now if this is the first at-rest empty tick after a recent loaded reading.
// Unwitnessed is an anomaly though the robot stand at its order's destination:
// a person may have taken the bin off while Core was down. After a gap only a
// robot with no place yet is sampled, inside window, as Unseen: it restarted,
// and a restart sets the bin down where the robot stands. An expired sample is
// returned, not re-taken where the robot stands by then.
// PIN: TestRestart_TheCartIsBookedWhereTheRobotComesBack
// PIN: TestCarriedBin_UnwitnessedUnloadAfterARestartIsNeverPlaced
// PIN: TestCarriedBin_AnExpiredObservationDeclinesAndIsNeverRetaken
func (e *Engine) freezeDrop(binID int64, obs dropObservation, window time.Duration) (dropObservation, dropVerdict) {
	e.dropObsMu.Lock()
	defer e.dropObsMu.Unlock()
	if frozen, ok := e.dropObs[binID]; ok {
		return frozen, frozen.verdict(window)
	}
	seen, ok := e.deckSeenLoaded[binID]
	if !ok {
		return dropObservation{}, dropUnwitnessed
	}
	gap := obs.At.Sub(seen)
	obs.Unseen = gap > e.deckWitnessRecency()
	if obs.Unseen && (obs.Blank.IsZero() || gap > window) {
		return dropObservation{}, dropGapped
	}
	if e.dropObs == nil {
		e.dropObs = map[int64]dropObservation{}
	}
	e.dropObs[binID] = obs
	return obs, obs.verdict(window)
}

// heldDrop is the frozen sample the watch already took for a bin, if any, and
// what it is good for now. It takes nothing: a bin with no frozen sample has no
// answer here, and the caller falls back to what it can read.
func (e *Engine) heldDrop(binID int64, window time.Duration) (obs dropObservation, verdict dropVerdict, ok bool) {
	e.dropObsMu.Lock()
	defer e.dropObsMu.Unlock()
	if obs, ok = e.dropObs[binID]; !ok {
		return dropObservation{}, dropUnwitnessed, false
	}
	return obs, obs.verdict(window), true
}

// fillBlankDrops gives a kept set-down with no place the first one its own robot
// reports, live order or not. A robot seen loaded, or not heard from for
// deckWitnessRecency, may stand elsewhere by now: the sample is then declined
// with no place. The point's name can come a reading after x and y, and counts
// only while the robot stands on them; RobotStatus.Moving cannot say so, for it
// reads the jump from (0,0) as a move and a robot parked at the next place as
// still. Never last_station, which a restart gives back as some other place.
// PIN: TestRestart_TheCartIsBookedWhereTheRobotComesBack
func (e *Engine) fillBlankDrops() {
	now := clock.Now().UTC()
	jitter := moveJitter(math.Float64frombits(e.rowScale.Load()))
	e.dropObsMu.Lock()
	defer e.dropObsMu.Unlock()
	for id, d := range e.dropObs {
		waiting := !d.Blank.IsZero()
		if !waiting && (d.CurrentStation != "" || d.LastStation != "") {
			continue
		}
		r, ok := e.GetCachedRobotStatus(d.RobotID)
		if !ok || !r.Connected {
			continue
		}
		carrying, certain := service.RobotCarryingBin(r)
		switch {
		case waiting && (certain && carrying || now.Sub(d.Blank) > e.deckWitnessRecency()):
			d.Blank = time.Time{}
		case !certain || carrying:
			continue
		case waiting && placeless(r):
			d.Blank = now
		case waiting:
			d.Blank = time.Time{}
			d.CurrentStation, d.LastStation, d.X, d.Y, d.Angle = r.CurrentStation, "", r.X, r.Y, r.Angle
		case d.standsAt(r, jitter):
			d.CurrentStation = r.CurrentStation
		}
		e.dropObs[id] = d
	}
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
