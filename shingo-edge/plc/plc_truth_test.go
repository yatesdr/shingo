package plc

import (
	"sync"
	"testing"
)

// The PLC is the truth. A counter that leapt past the jump
// threshold and a counter that went backward are both counts: the poll hands
// the engine their delta in the pass that read them, so the units are charged
// to the carrier bound at the read, each read carrying its anomaly as a
// record. Read off the real poll pass over the tick rig, with an emitter that
// records the counter deltas the pass hands the engine.

// emittedDelta is one counted read's strokes the poll handed the count
// (CountRead).
type emittedDelta struct {
	delta   int64
	anomaly string
}

// deltaRecorder is mockEmitter plus a record of every counter delta and every
// read with strokes, and of every counted read's catch-up reason.
type deltaRecorder struct {
	mockEmitter
	dmu      sync.Mutex
	deltas   []emittedDelta
	reads    []CountedRead
	catchUps []string
}

func (d *deltaRecorder) CountRead(r CountedRead) bool {
	if !d.mockEmitter.CountRead(r) {
		return false
	}
	d.dmu.Lock()
	d.catchUps = append(d.catchUps, r.CatchUp)
	d.dmu.Unlock()
	if strokes(r) {
		d.dmu.Lock()
		d.deltas = append(d.deltas, emittedDelta{delta: r.Delta, anomaly: r.Anomaly})
		d.reads = append(d.reads, r)
		d.dmu.Unlock()
	}
	return true
}

func (d *deltaRecorder) emitted() []emittedDelta {
	d.dmu.Lock()
	defer d.dmu.Unlock()
	return append([]emittedDelta(nil), d.deltas...)
}

// counted is every read with strokes the poll handed the count, in order.
func (d *deltaRecorder) counted() []CountedRead {
	d.dmu.Lock()
	defer d.dmu.Unlock()
	return append([]CountedRead(nil), d.reads...)
}

// TestPLCTruth_JumpEmitsItsDeltaInThePass: a jump past the threshold emits its
// whole delta in the pass that read it.
//
// Scar: a jump's units were once held for an operator's Confirm, which
// charged whatever carrier was bound by then.
func TestPLCTruth_JumpEmitsItsDeltaInThePass(t *testing.T) {
	t.Parallel()
	em := &deltaRecorder{}
	r := newTickRigEmitting(t, em)

	r.pass(10)
	r.pass(500) // +490 over a threshold of 100

	got := em.emitted()
	if len(got) != 2 || got[0] != (emittedDelta{10, ""}) || got[1] != (emittedDelta{490, "jump"}) {
		t.Errorf("emitted deltas = %+v, want {10 \"\"} then {490 jump} in the pass that read it", got)
	}
}

// TestPLCTruth_ResetIsCountedAsATick: a reset's newCount is parts, and the
// count gets it with the anomaly on it. The engine's half is engine's
// TestPLCTruth_ResetCountsNewCount.
//
// Scar: a reset was once emitted and then dropped downstream for good.
func TestPLCTruth_ResetIsCountedAsATick(t *testing.T) {
	t.Parallel()
	em := &deltaRecorder{}
	r := newTickRigEmitting(t, em)

	r.pass(10)
	r.pass(3)

	got := em.emitted()
	if len(got) != 2 || got[1] != (emittedDelta{3, "reset"}) {
		t.Errorf("emitted deltas = %+v, want {10 \"\"} then {3 reset}", got)
	}
	if reads := em.counted(); len(reads) != 2 || reads[1].Tags[0].Value != 3 {
		t.Errorf("counted reads = %+v, want the reset's read at 3", reads)
	}
}
