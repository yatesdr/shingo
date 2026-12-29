package robotconfidence

import (
	"math"
	"time"
)

// The write rule: which of the readings a fleet's 2-second poll produces are
// worth keeping, a correctness requirement rather than an optimization (why:
// TestWriteRule_Decide's doc).

// WriteRule holds the sampling thresholds. Every field is deployment config
// (config.RobotConfidenceConfig) rather than a constant, because the right
// values depend on how busy a plant's floor is, unlike Coverage, which
// defines what the statistic means.
type WriteRule struct {
	DeadBandMetres     float64
	DeadBandConfidence float64
	LowThreshold       float64
	// LowInterval rate-limits clause 3 so a robot sitting at low confidence
	// cannot spam a row every 2 seconds.
	LowInterval time.Duration
	// StuckInterval rate-limits clause 4.
	StuckInterval time.Duration
	// FailedInterval rate-limits clause 5.
	FailedInterval time.Duration
}

// DefaultWriteRule matches the shipped shingocore.yaml defaults. Config is
// the source of truth; this exists so tests and any caller without a loaded
// config have one honest set of values rather than a zero struct that would
// store everything.
var DefaultWriteRule = WriteRule{
	DeadBandMetres:     0.25,
	DeadBandConfidence: 0.02,
	LowThreshold:       0.50,
	LowInterval:        10 * time.Second,
	StuckInterval:      30 * time.Second,
	FailedInterval:     10 * time.Second,
}

// LastStored is the per-robot memory of the row most recently WRITTEN — not
// the last one observed. Comparing against the last stored sample is what
// makes the dead-bands cumulative: a robot creeping 0.05 m per poll still
// trips the 0.25 m band on the fifth tick, where comparing against the
// previous observation would never trip it at all.
//
// This state is in-memory and losing it on restart is correct, not a gap:
// the first sample after a restart is always stored, which re-establishes the
// baseline immediately and costs one row per robot.
type LastStored struct {
	X          float64
	Y          float64
	Confidence float64
	At         time.Time
}

// ValidConfidence reports whether c is a figure a confidence can be: 0 to 1,
// the vendor's negative-zero sentinel included, NaN not. The fleet manager has
// sent a confidence whose bytes were a piece of text, 3.6e252 as a number, from
// a robot whose other fields were all in order.
// PIN: TestWriteRule_Decide
func ValidConfidence(c float64) bool { return c >= 0 && c <= 1 }

// Observation is one robot's reading from one poll.
type Observation struct {
	Connected   bool
	RelocStatus int
	Confidence  float64
	X           float64
	Y           float64
	// OnTask is the vendor-neutral "this robot has a job" signal
	// (fleet.RobotStatus.Busy).
	OnTask bool
}

// Reasons a sample is kept or dropped. Returned alongside the decision so the
// choice is legible in tests and in a debug log, rather than being a bare
// bool nobody can explain in six months.
const (
	ReasonFirst        = "first"        // no prior stored sample (incl. after restart)
	ReasonMoved        = "moved"        // clause 1
	ReasonChanged      = "changed"      // clause 2
	ReasonLow          = "low"          // clause 3
	ReasonStuck        = "stuck"        // clause 4
	ReasonFailed       = "failed"       // clause 5
	ReasonDisconnected = "disconnected" // gate
	ReasonRelocating   = "relocating"   // gate
	ReasonInvalid      = "invalid"      // gate
	ReasonNoChange     = "no-change"    // parked, healthy, idle — the 92%
)

// Decide reports whether this observation should be stored, and why.
func (r WriteRule) Decide(obs Observation, last *LastStored, now time.Time) (bool, string) {
	// ── Gates ──────────────────────────────────────────────────────────────

	// A disconnected robot's last-known value is not a measurement: storing
	// it would record a reading nobody took.
	if !obs.Connected {
		return false, ReasonDisconnected
	}
	// Mid-relocation the pose estimate is in flight and the confidence figure
	// is transient. This is the one reloc state rejected: 0 (FAILED) and 3
	// (COMPLETED) are settled states, both worth recording.
	if obs.RelocStatus == 2 {
		return false, ReasonRelocating
	}
	// Ahead of every clause, the first sample's included: a figure that is not
	// a confidence also looks like a change, and would be the next baseline.
	if !ValidConfidence(obs.Confidence) {
		return false, ReasonInvalid
	}

	// No baseline to compare against — store it and establish one.
	if last == nil {
		return true, ReasonFirst
	}

	since := now.Sub(last.At)
	moved := math.Hypot(obs.X-last.X, obs.Y-last.Y) >= r.DeadBandMetres

	// ── Clause 1: moved ────────────────────────────────────────────────────
	// The normal case, and the one that produces the spatial coverage every
	// segment statistic is built from.
	if moved {
		return true, ReasonMoved
	}

	// ── Clause 2: changed ──────────────────────────────────────────────────
	// Catches a robot degrading while creeping — below the movement band but
	// with the number visibly moving.
	if math.Abs(obs.Confidence-last.Confidence) >= r.DeadBandConfidence {
		return true, ReasonChanged
	}

	// ── Clause 3: low ──────────────────────────────────────────────────────
	// A robot sitting at low confidence is the forensic trail for why it
	// stranded, at a cost of a few thousand rows a week.
	if obs.Confidence < r.LowThreshold && since >= r.LowInterval {
		return true, ReasonLow
	}

	// ── Clause 4: stuck ────────────────────────────────────────────────────
	// On a job and not moving. Without this the dataset is blind to the exact
	// failure it was built to catch, because a robot that has stopped looks
	// identical to a robot that is parked.
	if obs.OnTask && since >= r.StuckInterval {
		return true, ReasonStuck
	}

	// ── Clause 5: failed ───────────────────────────────────────────────────
	// A robot that loses localization, stops off-job and reports a stale high
	// value has not moved, not changed, is not below the threshold and is on
	// no task, so clauses 1 to 4 store nothing for the one robot that is
	// definitively lost. A failure is recorded whatever the number says.
	if obs.RelocStatus == 0 && since >= r.FailedInterval {
		return true, ReasonFailed
	}

	return false, ReasonNoChange
}
