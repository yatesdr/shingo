package messaging

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// snapshot_coalesce_test.go — a full snapshot supersedes its unsent predecessors.
//
// After an outage the edge held an hour of superseded lineside reports and
// published all of them on recovery, so Core processed an hour of history to
// reach where the newest message alone would have put it — and most of the
// burst was discarded at the ingestor for expiry before it got that far.
//
// The dangerous half of this feature is what it must NOT apply to. A sequenced
// delta deleted by its successor is a permanently wrong count, which is exactly
// what the guard list prevents.

func snapshotTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/outbox.db?_pragma=busy_timeout(5000)")
	testutil.MustNoErr(t, err, "open")
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE outbox (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		topic TEXT NOT NULL,
		payload BLOB NOT NULL,
		msg_type TEXT NOT NULL,
		retries INTEGER NOT NULL DEFAULT 0,
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
		sent_at TIMESTAMP
	)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	return db
}

func unsentPayloads(t *testing.T, db *sql.DB, msgType string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT payload FROM outbox WHERE sent_at IS NULL AND msg_type = ? ORDER BY id`, msgType)
	testutil.MustNoErr(t, err, "query")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p []byte
		testutil.MustNoErr(t, rows.Scan(&p), "scan")
		out = append(out, string(p))
	}
	return out
}

func TestEnqueueSnapshot_SupersedesUnsentPredecessors(t *testing.T) {
	db := snapshotTestDB(t)

	// A pile level enqueued between the snapshots. It must survive all of them.
	if _, err := Enqueue(db, []byte("level-1"), protocol.SubjectLinesideBucketLevel); err != nil {
		t.Fatalf("enqueue level: %v", err)
	}

	for _, body := range []string{"snap-1", "snap-2", "snap-3"} {
		if err := EnqueueSnapshot(db, [][]byte{[]byte(body)}, protocol.SubjectLinesideLevelReport); err != nil {
			t.Fatalf("EnqueueSnapshot(%s): %v", body, err)
		}
	}

	got := unsentPayloads(t, db, protocol.SubjectLinesideLevelReport)
	if len(got) != 1 || got[0] != "snap-3" {
		t.Errorf("unsent lineside rows = %v, want exactly [snap-3] — an older full "+
			"snapshot has no value once a newer one exists", got)
	}

	if levels := unsentPayloads(t, db, protocol.SubjectLinesideBucketLevel); len(levels) != 1 {
		t.Errorf("the lineside_bucket_level was collaterally deleted (%v) — coalescing must "+
			"never touch another msg_type; a deleted level leaves Core's pile wrong", levels)
	}
}

// A multi-payload snapshot is one atomic set. plant.claims PublishAll emits a
// message per process, so a per-process enqueue would have each process delete
// the ones before it and leave Core mirroring exactly one.
func TestEnqueueSnapshot_MultiPayloadSetIsAtomic(t *testing.T) {
	db := snapshotTestDB(t)

	testutil.MustNoErr(t, EnqueueSnapshot(db, [][]byte{[]byte("old-A"), []byte("old-B")}, protocol.SubjectPlantClaims), "first set")
	testutil.MustNoErr(t, EnqueueSnapshot(db, [][]byte{[]byte("new-A"), []byte("new-B"), []byte("new-C")}, protocol.SubjectPlantClaims), "second set")

	got := unsentPayloads(t, db, protocol.SubjectPlantClaims)
	if len(got) != 3 {
		t.Fatalf("unsent claims rows = %v, want all three of the newest set", got)
	}
	for _, p := range got {
		if p == "old-A" || p == "old-B" {
			t.Errorf("a superseded process payload survived: %v", got)
		}
	}
}

// A dead-lettered snapshot is doubly worthless — superseded AND unsendable — and
// this is the only thing that clears one before the retention window.
func TestEnqueueSnapshot_ClearsDeadLetteredPredecessors(t *testing.T) {
	db := snapshotTestDB(t)

	testutil.MustNoErr(t, EnqueueSnapshot(db, [][]byte{[]byte("stale")}, protocol.SubjectLinesideLevelReport), "seed")
	if _, err := db.Exec(`UPDATE outbox SET retries = ?`, MaxRetries); err != nil {
		t.Fatalf("dead-letter it: %v", err)
	}

	testutil.MustNoErr(t, EnqueueSnapshot(db, [][]byte{[]byte("fresh")}, protocol.SubjectLinesideLevelReport), "supersede")

	got := unsentPayloads(t, db, protocol.SubjectLinesideLevelReport)
	if len(got) != 1 || got[0] != "fresh" {
		t.Errorf("unsent rows = %v, want [fresh] — a dead-lettered snapshot is "+
			"superseded like any other", got)
	}
}

// The guard is the whole safety story. Coalescing a sequenced delta or a
// discrete event is silent permanent data loss, so it must be refused rather
// than documented. A REQUEST is refused here too: only its own CANCEL takes it
// back (TakeBackRequestIn), never a newer REQUEST.
func TestEnqueueSnapshot_RefusesNonSnapshotSubjects(t *testing.T) {
	db := snapshotTestDB(t)

	for _, subject := range []string{
		protocol.SubjectLinesideBucketLevel,
		protocol.SubjectDemandOrigin,
		protocol.TypeOrderRequest,
		protocol.TypeComplexOrderRequest,
		protocol.TypeOrderCancel,
	} {
		if err := EnqueueSnapshot(db, [][]byte{[]byte("x")}, subject); err == nil {
			t.Errorf("EnqueueSnapshot accepted %q — coalescing it would delete "+
				"messages nothing else resupplies", subject)
		}
	}
}
