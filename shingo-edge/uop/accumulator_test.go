package uop

import (
	"encoding/json"
	"strconv"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/internal/testdb"
	"shingoedge/store"
)

func newReporterTestDB(t *testing.T) *store.DB {
	t.Helper()
	return testdb.Open(t)
}

// pendingOutboxByType returns the pending outbox bodies of one subject (the
// row's MsgType), unwrapped from their Envelope and Data layers.
func pendingOutboxByType[T any](t *testing.T, db *store.DB, subject string) []T {
	t.Helper()
	msgs, err := db.ListPendingOutbox(1000)
	testutil.MustNoErr(t, err, "list outbox")
	var out []T
	for _, m := range msgs {
		if m.MsgType != subject {
			continue
		}
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "decode envelope")
		var data protocol.Data
		testutil.MustNoErr(t, json.Unmarshal(env.Payload, &data), "decode data")
		var p T
		testutil.MustNoErr(t, json.Unmarshal(data.Body, &p), "decode payload")
		out = append(out, p)
	}
	return out
}

// TestInventoryDeltaReporter_BinAccumulationAndFlush pins the bin path:
// several records in one window ship as one envelope with the summed delta
// and SequenceID 1.
func TestInventoryDeltaReporter_BinAccumulationAndFlush(t *testing.T) {
	t.Parallel()
	db := newReporterTestDB(t)
	r := New(db, "ALN_001", nil, nil)

	r.acc.recordBin(42, "PART-A", -3, protocol.ReasonConsumeTick, 1)
	r.acc.recordBin(42, "PART-A", -2, protocol.ReasonConsumeTick, 1)
	r.acc.recordBin(42, "PART-A", -1, protocol.ReasonConsumeTick, 1)
	r.Flush()

	deltas := pendingOutboxByType[protocol.BinUOPDelta](t, db, protocol.SubjectBinUOPDelta)
	if len(deltas) != 1 {
		t.Fatalf("queued %d BinUOPDelta envelopes, want 1 (deltas should aggregate)", len(deltas))
	}
	got := deltas[0]
	if got.BinID != 42 {
		t.Errorf("BinID = %d, want 42", got.BinID)
	}
	if got.Delta != -6 {
		t.Errorf("Delta = %d, want -6 (sum of -3, -2, -1)", got.Delta)
	}
	if got.PayloadCode != "PART-A" {
		t.Errorf("PayloadCode = %q, want %q", got.PayloadCode, "PART-A")
	}
	if got.Reason != protocol.ReasonConsumeTick {
		t.Errorf("Reason = %q, want %q", got.Reason, protocol.ReasonConsumeTick)
	}
	if got.SequenceID != 1 {
		t.Errorf("SequenceID = %d, want 1 (first flush)", got.SequenceID)
	}
}

// TestInventoryDeltaReporter_ZeroDeltaNoFlush: a window whose records cancel
// (+5 then -5) sends nothing and allocates no seq, since flushBins skips a
// zero delta before the allocation.
func TestInventoryDeltaReporter_ZeroDeltaNoFlush(t *testing.T) {
	t.Parallel()
	db := newReporterTestDB(t)
	r := New(db, "ALN_001", nil, nil)

	r.acc.recordBin(7, "PART-X", 5, protocol.ReasonProduceTick, 1)
	r.acc.recordBin(7, "PART-X", -5, protocol.ReasonConsumeTick, 1)
	r.Flush()

	deltas := pendingOutboxByType[protocol.BinUOPDelta](t, db, protocol.SubjectBinUOPDelta)
	if len(deltas) != 0 {
		t.Errorf("queued %d envelopes for cancelled-out window, want 0", len(deltas))
	}

	// No envelope, so no seq row.
	var seq int64
	_ = db.QueryRow(`SELECT next_seq FROM inventory_delta_seq WHERE scope_kind='bin' AND scope_key=?`,
		strconv.Itoa(7)).Scan(&seq)
	if seq != 0 {
		t.Errorf("next_seq = %d, want 0 (no envelope emitted)", seq)
	}
}

// TestInventoryDeltaReporter_ScopeKeysIndependent: three bins accumulate and
// flush apart, each in its own seq stream starting at 1.
func TestInventoryDeltaReporter_ScopeKeysIndependent(t *testing.T) {
	t.Parallel()
	db := newReporterTestDB(t)
	r := New(db, "ALN_001", nil, nil)

	r.acc.recordBin(11, "PART-A", -1, protocol.ReasonConsumeTick, 1)
	r.acc.recordBin(22, "PART-B", -2, protocol.ReasonConsumeTick, 1)
	r.acc.recordBin(33, "PART-C", -3, protocol.ReasonConsumeTick, 1)
	r.Flush()

	deltas := pendingOutboxByType[protocol.BinUOPDelta](t, db, protocol.SubjectBinUOPDelta)
	if len(deltas) != 3 {
		t.Fatalf("queued %d envelopes, want 3 (one per bin)", len(deltas))
	}
	byID := map[int64]protocol.BinUOPDelta{}
	for _, d := range deltas {
		byID[d.BinID] = d
	}
	if byID[11].Delta != -1 || byID[22].Delta != -2 || byID[33].Delta != -3 {
		t.Errorf("per-bin deltas: got 11=%d 22=%d 33=%d; want -1, -2, -3",
			byID[11].Delta, byID[22].Delta, byID[33].Delta)
	}
	// Each scope starts its own seq stream at 1.
	for binID, d := range byID {
		if d.SequenceID != 1 {
			t.Errorf("bin %d SequenceID = %d, want 1 (independent scope)",
				binID, d.SequenceID)
		}
	}
}

// TestInventoryDeltaReporter_FailedEnqueueLeavesEntryIntact pins
// send-then-sweep: a flush that fails (the database closed under it) leaves
// the entry's delta whole for the next flush.
func TestInventoryDeltaReporter_FailedEnqueueLeavesEntryIntact(t *testing.T) {
	t.Parallel()
	db := newReporterTestDB(t)
	r := New(db, "ALN_001", nil, nil)

	r.acc.recordBin(99, "PART-Z", -7, protocol.ReasonConsumeTick, 1)

	// Close the DB so EnqueueOutbox / AllocateInventoryDeltaSeq fail.
	db.Close()
	r.Flush()

	// The entry still holds -7.
	v, ok := r.acc.bins.Load("99")
	if !ok {
		t.Fatal("bin entry disappeared after failed flush — must remain intact (send-then-sweep)")
	}
	e := v.(*binDeltaEntry)
	e.mu.Lock()
	got := e.delta
	e.mu.Unlock()
	if got != -7 {
		t.Errorf("delta after failed flush = %d, want -7 (entry must be untouched on enqueue failure)", got)
	}
}

// TestInventoryDeltaReporter_ConcurrentRecordsThenFlush: 100 goroutines of
// 10 records each to one bin flush as one delta of 1000, no update lost; run
// under -race it also checks the entry lock.
func TestInventoryDeltaReporter_ConcurrentRecordsThenFlush(t *testing.T) {
	t.Parallel()
	db := newReporterTestDB(t)
	r := New(db, "ALN_001", nil, nil)

	const goroutines = 100
	const perGoroutine = 10
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < perGoroutine; j++ {
				r.acc.recordBin(50, "PART-CONC", 1, protocol.ReasonProduceTick, 1)
			}
		}()
	}
	wg.Wait()
	r.Flush()

	deltas := pendingOutboxByType[protocol.BinUOPDelta](t, db, protocol.SubjectBinUOPDelta)
	if len(deltas) != 1 {
		t.Fatalf("queued %d envelopes, want 1", len(deltas))
	}
	if deltas[0].Delta != goroutines*perGoroutine {
		t.Errorf("aggregated delta = %d, want %d (no lost updates)",
			deltas[0].Delta, goroutines*perGoroutine)
	}
}

// TestInventoryDeltaReporter_StopFlushesPending: Stop runs one final flush,
// so a delta recorded before a shutdown still reaches the outbox. The interval
// is an hour so the loop never flushes first.
func TestInventoryDeltaReporter_StopFlushesPending(t *testing.T) {
	t.Parallel()
	db := newReporterTestDB(t)
	r := New(db, "ALN_001", nil, nil)
	r.SetInterval(1 * time.Hour) // never auto-flush
	r.Start()

	r.acc.recordBin(60, "PART-S", -4, protocol.ReasonConsumeTick, 1)
	r.Stop()

	deltas := pendingOutboxByType[protocol.BinUOPDelta](t, db, protocol.SubjectBinUOPDelta)
	if len(deltas) != 1 {
		t.Fatalf("queued %d envelopes after Stop, want 1 (Stop must flush pending)", len(deltas))
	}
	if deltas[0].Delta != -4 {
		t.Errorf("delta = %d, want -4", deltas[0].Delta)
	}
}

// TestInventoryDeltaReporter_BucketScopeKeyComposite pins the pile level's
// key: "<core_node_name>|<payload>|<state>", the scope Core guards a level's
// order on (InvDeltaScopeBucketLevel). A mark without a core name keys under
// "#<node id>" until the flush resolves it; that key never reaches the wire.
func TestInventoryDeltaReporter_BucketScopeKeyComposite(t *testing.T) {
	t.Parallel()
	if got, want := bucketLevelKey("CORE-NODE-1", 7, "PART-A", protocol.LinesideBucketStranded), "CORE-NODE-1|PART-A|stranded"; got != want {
		t.Errorf("bucketLevelKey = %q, want %q (Core guards order on this exact format)", got, want)
	}
	if got, want := bucketLevelKey("", 7, "PART-A", protocol.LinesideBucketActive), "#7|PART-A|active"; got != want {
		t.Errorf("bucketLevelKey without a core name = %q, want %q", got, want)
	}
}

// TestTakeAfterLift_TheWindowsAfterTheLiftComeOutOfTheBooks pins the Edge half
// of the late-lift rule (takeAfterLift): a window of the lifted
// generation that started at or after the lift time T comes out — flushed ones
// summed from memory, the unflushed one taken and never sent — and a window
// that started before T stays the carrier's. Another generation's windows are
// not counted. A lift older than the accumulator (an Edge restart since) reads
// the outbox instead, and finds the same windows.
func TestTakeAfterLift_TheWindowsAfterTheLiftComeOutOfTheBooks(t *testing.T) {
	t.Parallel()
	db := newReporterTestDB(t)
	r := New(db, "ALN_001", nil, nil)
	base := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	at := base
	r.acc.now = func() time.Time { return at }
	r.acc.bootedAt = base // booted before the lift: the in-memory list is whole

	r.acc.recordBin(42, "PART-A", -2, protocol.ReasonConsumeTick, 5) // before T
	r.Flush()
	lift := base.Add(10 * time.Second)
	at = base.Add(11 * time.Second)
	r.acc.recordBin(42, "PART-A", -3, protocol.ReasonConsumeTick, 5) // after T, flushed
	r.Flush()
	at = base.Add(12 * time.Second)
	r.acc.recordBin(42, "PART-A", -1, protocol.ReasonConsumeTick, 5) // after T, unflushed

	got, err := r.TakeAfterLift(42, 5, lift)
	testutil.MustNoErr(t, err, "take after lift")
	if got != -4 {
		t.Errorf("taken = %d, want -4 (the flushed -3 and the unflushed -1 after the lift; not the -2 before)", got)
	}
	r.Flush()
	if deltas := pendingOutboxByType[protocol.BinUOPDelta](t, db, protocol.SubjectBinUOPDelta); len(deltas) != 2 {
		t.Errorf("outbox holds %d bin deltas, want 2: the unflushed window after the lift is never sent", len(deltas))
	}
	again, err := r.TakeAfterLift(42, 5, lift)
	testutil.MustNoErr(t, err, "second take after lift")
	if again != 0 {
		t.Errorf("a second take = %d, want 0: the list clears when the carrier leaves", again)
	}

	// After a restart: a new accumulator over the same database, booted after
	// the lift, reads the outbox for the flushed windows.
	r2 := New(db, "ALN_001", nil, nil)
	r2.acc.bootedAt = lift.Add(time.Minute)
	got2, err := r2.TakeAfterLift(42, 5, lift)
	testutil.MustNoErr(t, err, "take after lift across a restart")
	if got2 != -3 {
		t.Errorf("taken across a restart = %d, want -3 (the flushed window after the lift, from the outbox)", got2)
	}
	other, err := r2.TakeAfterLift(42, 6, lift)
	testutil.MustNoErr(t, err, "take another generation after lift")
	if other != 0 {
		t.Errorf("another generation's windows taken = %d, want 0", other)
	}
}
