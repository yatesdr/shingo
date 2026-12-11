package uop

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// sumBinDeltas drains every queued BinUOPDelta for binID from the outbox
// and returns the signed sum.
func sumBinDeltas(t *testing.T, a *accumulator, binID int64) int {
	t.Helper()
	msgs, err := a.db.ListPendingOutbox(1_000_000)
	testutil.MustNoErr(t, err, "list outbox")
	total := 0
	for _, m := range msgs {
		if m.MsgType != protocol.SubjectBinUOPDelta {
			continue
		}
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "decode envelope")
		var data protocol.Data
		testutil.MustNoErr(t, json.Unmarshal(env.Payload, &data), "decode data")
		var p protocol.BinUOPDelta
		testutil.MustNoErr(t, json.Unmarshal(data.Body, &p), "decode payload")
		if p.BinID == binID {
			total += p.Delta
		}
	}
	return total
}

// TestAccumulator_EvictDoesNotLoseRacingDelta pins binDeltaEntry.evicted: an
// idle entry deleted between recordBin's LoadOrStore and its lock must not
// swallow the record. The recordHook seam fires the eviction at exactly that
// point, so the race runs every time; without the evicted retry the delta is
// written into the deleted entry and the flushed sum is 0.
func TestAccumulator_EvictDoesNotLoseRacingDelta(t *testing.T) {
	db := newReporterTestDB(t)
	a := newAccumulator(db, "ALN_001")
	// Pin the clock so the seeded entry's lastTouched is in the distant
	// past and evictIdle(0) treats it as idle on sight.
	a.now = func() time.Time { return time.Unix(0, 0).UTC() }

	const binID int64 = 7
	key := strconv.FormatInt(binID, 10)

	// Seed an idle (delta==0, old lastTouched) entry — the state a bin
	// reaches right after a flush commits and before it's touched again.
	a.bins.Store(key, &binDeltaEntry{
		binID:       binID,
		payloadCode: "PART-A",
		epoch:       1,
		lastTouched: a.now(),
	})

	// When recordBin grabs the seeded entry, fire the eviction once —
	// dead center of the race window.
	a.recordHook = func() {
		a.recordHook = nil // one-shot
		a.evictIdle(0)
	}

	a.recordBin(binID, "PART-A", 5, protocol.ReasonProduceTick, 1)
	a.flush()

	if got := sumBinDeltas(t, a, binID); got != 5 {
		t.Fatalf("flushed delta sum = %d, want 5 — recordBin's delta was lost to a racing eviction", got)
	}
}
