package uop

import (
	"encoding/json"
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

// TestInventoryDeltaReporter_FailedEnqueueLeavesEntryIntact pins
// send-then-sweep: a flush that fails (the database closed under it) leaves
// the pile key dirty, with its drain, for the next flush.
func TestInventoryDeltaReporter_FailedEnqueueLeavesEntryIntact(t *testing.T) {
	t.Parallel()
	db := newReporterTestDB(t)
	r := New(db, "ALN_001", nil, nil)

	r.acc.markBucket(9, "CORE-Z", "PART-Z", protocol.LinesideBucketActive, 7)

	// Close the DB so the level read fails.
	db.Close()
	r.Flush()

	v, ok := r.acc.buckets.Load(bucketLevelKey("CORE-Z", 9, "PART-Z", protocol.LinesideBucketActive))
	if !ok {
		t.Fatal("pile entry disappeared after failed flush — must remain intact (send-then-sweep)")
	}
	e := v.(*bucketLevelEntry)
	e.mu.Lock()
	dirty, drained := e.marks != e.sentMarks, e.drained
	e.mu.Unlock()
	if !dirty || drained != 7 {
		t.Errorf("after failed flush: dirty %t, drained %d; want dirty with 7 (entry must be untouched on failure)", dirty, drained)
	}
}

// TestInventoryDeltaReporter_ConcurrentRecordsThenFlush: 100 goroutines of
// 10 drains each on one pile key flush as one level carrying a drain of 1000,
// no update lost; run under -race it also checks the entry lock.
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
				r.acc.markBucket(5, "CORE-CONC", "PART-CONC", protocol.LinesideBucketActive, 1)
			}
		}()
	}
	wg.Wait()
	r.Flush()

	levels := pendingOutboxByType[protocol.LinesideBucketLevel](t, db, protocol.SubjectLinesideBucketLevel)
	if len(levels) != 1 {
		t.Fatalf("queued %d envelopes, want 1", len(levels))
	}
	if levels[0].Drained != goroutines*perGoroutine {
		t.Errorf("aggregated drain = %d, want %d (no lost updates)",
			levels[0].Drained, goroutines*perGoroutine)
	}
}

// TestInventoryDeltaReporter_StopFlushesPending: Stop runs one final flush,
// so a pile marked dirty before a shutdown still reaches the outbox. The
// interval is an hour so the loop never flushes first.
func TestInventoryDeltaReporter_StopFlushesPending(t *testing.T) {
	t.Parallel()
	db := newReporterTestDB(t)
	r := New(db, "ALN_001", nil, nil)
	r.SetInterval(1 * time.Hour) // never auto-flush
	r.Start()

	r.acc.markBucket(6, "CORE-S", "PART-S", protocol.LinesideBucketActive, 4)
	r.Stop()

	levels := pendingOutboxByType[protocol.LinesideBucketLevel](t, db, protocol.SubjectLinesideBucketLevel)
	if len(levels) != 1 {
		t.Fatalf("queued %d envelopes after Stop, want 1 (Stop must flush pending)", len(levels))
	}
	if levels[0].Drained != 4 {
		t.Errorf("drain = %d, want 4", levels[0].Drained)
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
