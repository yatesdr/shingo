package uop

import (
	"path/filepath"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store"
)

// The tests in this file are the Edge half of the count-message pins: what a
// flush costs in statements, and how the accumulator numbers a pile level's
// scope.

func openCountingAccumulatorDB(t *testing.T) (*store.DB, *store.QueryCounter) {
	t.Helper()
	db, counter, err := store.OpenCounting(filepath.Join(t.TempDir(), "net.db"))
	testutil.MustNoErr(t, err, "open counting db")
	t.Cleanup(func() { db.Close() })
	return db, counter
}

// TestRunningNet_AccumulatorStatementsPerTickAndFlush: a marked drain issues 0
// statements (it is in memory until the flush), a flush issues 3 per dirty pile
// key (the level read, the seq UPSERT and the outbox INSERT), and a flush with
// nothing dirty issues 0.
func TestRunningNet_AccumulatorStatementsPerTickAndFlush(t *testing.T) {
	t.Parallel()
	db, counter := openCountingAccumulatorDB(t)
	r := New(db, "stn-test", nil, nil)

	counter.Reset()
	for i := 0; i < 5; i++ {
		r.acc.markBucket(5, "CORE-NODE-1", "PART-B", protocol.LinesideBucketActive, 1)
	}
	if got := counter.Count(); got != 0 {
		t.Errorf("5 marked drains: %d statements, want 0", got)
	}

	counter.Reset()
	r.Flush()
	if got := counter.Count(); got != 3 {
		t.Errorf("flush of one pile: %d statements, want 3", got)
	}

	counter.Reset()
	r.Flush()
	if got := counter.Count(); got != 0 {
		t.Errorf("flush with nothing dirty: %d statements, want 0", got)
	}
}

// TestRunningNet_P0g_TwoNodesOneCoreNameShareOneStream: a pile level is keyed
// by core_node_name, so two process nodes carrying one core name share one seq
// stream: seq 1, then seq 2. The level they carry, the sum over both, is
// TestFlush_TwoLocalNodesSharingACoreNameSendTheSum's.
//
// Scar: two such nodes once numbered their messages in two streams, so both
// went out as seq 1 and Core muted the second.
func TestRunningNet_P0g_TwoNodesOneCoreNameShareOneStream(t *testing.T) {
	t.Parallel()
	db := newReporterTestDB(t)
	r := New(db, "stn-test", nil, nil)

	r.acc.markBucket(34, "SMN-TEST", "PART-G", protocol.LinesideBucketActive, 0)
	r.Flush()
	r.acc.markBucket(45, "SMN-TEST", "PART-G", protocol.LinesideBucketActive, 0)
	r.Flush()

	levels := pendingOutboxByType[protocol.LinesideBucketLevel](t, db, protocol.SubjectLinesideBucketLevel)
	if len(levels) != 2 {
		t.Fatalf("queued %d level envelopes, want 2", len(levels))
	}
	if levels[0].CoreNodeName != levels[1].CoreNodeName {
		t.Fatalf("core names %q / %q, want one", levels[0].CoreNodeName, levels[1].CoreNodeName)
	}
	if levels[0].SequenceID != 1 || levels[1].SequenceID != 2 {
		t.Errorf("seqs = %d, %d, want 1, 2 (one stream per Core scope)",
			levels[0].SequenceID, levels[1].SequenceID)
	}
}
