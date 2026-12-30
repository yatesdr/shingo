package plc

import (
	"testing"

	"shingo/protocol/testutil"
)

// A counter that has never been read seeds from its first read: the PLC's tag
// is a running total the Edge has never seen, so the first read is where it
// starts counting. Read off the real poll pass.

// TestCounterSeed_FirstReadChargesNothing: the first read of a new production
// counter emits no delta and stores the count and the poll time.
//
// Scar: at first wiring a Springfield press point charged its counter's whole
// running total (8938) onto its two bound bins.
func TestCounterSeed_FirstReadChargesNothing(t *testing.T) {
	t.Parallel()
	em := &deltaRecorder{}
	r := newUnreadTickRig(t, em, 0)

	r.pass(8938)

	if got := em.emitted(); len(got) != 0 {
		t.Errorf("emitted deltas = %+v, want none: a first read is where counting starts", got)
	}
	made := r.made()
	if made.LastCount != 8938 {
		t.Errorf("last_count = %d, want 8938, the seed", made.LastCount)
	}
	if made.LastPollAt == nil {
		t.Error("last_poll_at is NULL after the first read, want the poll time: the next read would seed again")
	}
}

// TestCounterSeed_SecondReadEmitsTheDifference: after the seed, the counter
// counts from it.
func TestCounterSeed_SecondReadEmitsTheDifference(t *testing.T) {
	t.Parallel()
	em := &deltaRecorder{}
	r := newUnreadTickRig(t, em, 0)

	r.pass(8938)
	r.pass(8941)

	if got := em.emitted(); len(got) != 1 || got[0] != (emittedDelta{3, ""}) {
		t.Errorf("emitted deltas = %+v, want one {3 \"\"}", got)
	}
	if reads := em.counted(); len(reads) != 1 || reads[0].Tags[0].Value != 8941 {
		t.Errorf("counted reads = %+v, want one at 8941", reads)
	}
}

// TestCounterSeed_FirstReadOfZeroIsARead: a counter that reads 0 the first
// time has been read. Its next read is parts, not a second seed.
func TestCounterSeed_FirstReadOfZeroIsARead(t *testing.T) {
	t.Parallel()
	em := &deltaRecorder{}
	r := newUnreadTickRig(t, em, 0)

	r.pass(0)
	if made := r.made(); made.LastPollAt == nil {
		t.Fatal("last_poll_at is NULL after a first read of 0, want the poll time")
	}
	r.pass(5)

	if got := em.emitted(); len(got) != 1 || got[0] != (emittedDelta{5, ""}) {
		t.Errorf("emitted deltas = %+v, want one {5 \"\"}: the second read counts", got)
	}
}

// TestCounterSeed_FailedFirstReadLeavesItUnread: a first poll that cannot read
// the tag is not a read. The first good read seeds.
func TestCounterSeed_FailedFirstReadLeavesItUnread(t *testing.T) {
	t.Parallel()
	em := &deltaRecorder{}
	r := newUnreadTickRig(t, em, 0)

	r.mgr.pollCounters() // no value in the cache: the read fails
	if made := r.made(); made.LastPollAt != nil {
		t.Fatalf("last_poll_at = %v after a failed read, want NULL", made.LastPollAt)
	}
	r.pass(120)

	if got := em.emitted(); len(got) != 0 {
		t.Errorf("emitted deltas = %+v, want none: the first good read seeds", got)
	}
	if made := r.made(); made.LastCount != 120 || made.LastPollAt == nil {
		t.Errorf("last_count/last_poll_at = %d/%v, want 120 and a poll time", made.LastCount, made.LastPollAt)
	}
}

// TestPoll_RepointMidPassKeepsTheSeed: a pass lists its counters, then reads
// and writes each. A re-point to another tag landing between the list and the
// write made the counter unread (its next read seeds); the pass's write of the
// OLD tag's count must not mark it read again, or the next pass charges the
// new tag's whole running total.
func TestPoll_RepointMidPassKeepsTheSeed(t *testing.T) {
	t.Parallel()
	em := &deltaRecorder{}
	r := newTickRigEmitting(t, em)
	r.pass(10)
	listed := r.made()
	testutil.MustNoErr(t, r.db.SetProcessCounter(r.proc, rigPLC, "Other_Count", true, "", false), "re-point")
	r.setCount(15)
	r.mgr.pollCounter(listed)

	got, err := r.db.ProductionCounter(r.proc)
	testutil.MustNoErr(t, err, "read the counter")
	if got.LastPollAt != nil || got.TagName != "Other_Count" {
		t.Errorf("counter after the pass = tag %q read at %v (count %d), want Other_Count unread: its first read must seed",
			got.TagName, got.LastPollAt, got.LastCount)
	}
}

// TestPoll_FailedWriteDoesNotEmit: a counted read whose write fails leaves the
// counter's count where it was, so the next pass counts the same strokes again.
// Emitting them now as well would charge them twice.
func TestPoll_FailedWriteDoesNotEmit(t *testing.T) {
	t.Parallel()
	em := &deltaRecorder{}
	r := newTickRigEmitting(t, em)
	r.pass(10)
	before := len(em.emitted())
	if _, err := r.db.Exec(`CREATE TRIGGER read_write_refused BEFORE UPDATE OF last_count ON line_counters
		BEGIN SELECT RAISE(ABORT, 'write refused'); END`); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	r.pass(15)
	if got := em.emitted(); len(got) != before {
		t.Errorf("emitted %+v after a failed write, want nothing new", got[before:])
	}
}

// TestCatchUp_TheFirstReadOfARunAfterASeedIsNone: a run's first counted read
// of a counter counted before it is a catch-up ("start": its strokes were made
// while no Edge counted); a counter this run seeded is none, and nor is the
// read after a catch-up.
func TestCatchUp_TheFirstReadOfARunAfterASeedIsNone(t *testing.T) {
	t.Parallel()
	em := &deltaRecorder{}
	r := newUnreadTickRig(t, em, 0)
	r.pass(100)
	r.pass(103)
	rerun := &deltaRecorder{}
	r.mgr = newTestManager(r.db, r.cfg, rerun, nil)
	r.mgr.plcs[rigPLC] = &ManagedPLC{Name: rigPLC, Status: "Connected", Values: map[string]TagValue{}}
	r.pass(105)
	r.pass(106)
	if got := em.catchUps; len(got) != 1 || got[0] != "" {
		t.Errorf("the seeding run's reads: %q, want one, no catch-up", got)
	}
	if got := rerun.catchUps; len(got) != 2 || got[0] != "start" || got[1] != "" {
		t.Errorf("the next run's reads: %q, want start, then none", got)
	}
}

// TestCatchUp_AStopEndsAtTheFirstReadAfterIt: a stop ends at the first read
// after it, moved or not. A read that failed, then an unchanged read, then one
// stroke: the unchanged read is counted, 0 strokes, as the stop's catch-up,
// and the stroke's read is none. The same for a run's start on an idle line:
// its first read, unchanged, is the start's catch-up, and the run's first
// stroke is none.
func TestCatchUp_AStopEndsAtTheFirstReadAfterIt(t *testing.T) {
	t.Parallel()
	t.Run("a read that failed", func(t *testing.T) {
		t.Parallel()
		em := &deltaRecorder{}
		r := newTickRigEmitting(t, em)
		r.pass(10)
		r.mgr.plcs[rigPLC].mu.Lock()
		delete(r.mgr.plcs[rigPLC].Values, rigTag)
		r.mgr.plcs[rigPLC].mu.Unlock()
		r.mgr.pollCounters() // no value in the cache: the read fails
		r.pass(10)
		r.pass(11)
		if got := em.catchUps; len(got) != 3 || got[0] != "" || got[1] != "read_failed" || got[2] != "" {
			t.Errorf("counted reads' catch-ups: %q, want none (10 strokes), read_failed (the unchanged read after the failed one), none (the stroke)", got)
		}
		if got := em.emitted(); len(got) != 2 || got[1] != (emittedDelta{1, ""}) {
			t.Errorf("reads with strokes %+v, want {10} then {1}: the unchanged read counts no stroke", got)
		}
	})
	t.Run("a run's start", func(t *testing.T) {
		t.Parallel()
		em := &deltaRecorder{}
		r := newUnreadTickRig(t, em, 0)
		r.pass(100)
		rerun := &deltaRecorder{}
		r.mgr = newTestManager(r.db, r.cfg, rerun, nil)
		r.mgr.plcs[rigPLC] = &ManagedPLC{Name: rigPLC, Status: "Connected", Values: map[string]TagValue{}}
		r.pass(100)
		r.pass(101)
		if got := rerun.catchUps; len(got) != 2 || got[0] != "start" || got[1] != "" {
			t.Errorf("the next run's counted reads: %q, want start (its first read, unchanged), then none", got)
		}
	})
}
