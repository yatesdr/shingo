package store

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/outbox"
	"shingo/protocol/testutil"
)

// outbox_count_subject_test.go — what PurgeOldOutbox deletes, per subject.

// agedOutboxRow enqueues a row of msgType and backdates it: created 8 days ago
// (past the 7-day dead-letter retention), undelivered, and exhausted when
// exhausted is set. A delivered row is sent 2 days ago (past the 24h one).
func agedOutboxRow(t *testing.T, db *DB, msgType string, exhausted, delivered bool) int64 {
	t.Helper()
	id, err := db.EnqueueOutbox([]byte(`{"n":1}`), msgType)
	testutil.MustNoErr(t, err, "enqueue "+msgType)
	retries := 0
	if exhausted {
		retries = outbox.MaxRetries
	}
	_, err = db.Exec(`UPDATE outbox SET created_at = datetime('now', '-8 days'), retries = ? WHERE id = ?`, retries, id)
	testutil.MustNoErr(t, err, "backdate "+msgType)
	if delivered {
		_, err = db.Exec(`UPDATE outbox SET sent_at = datetime('now', '-2 days') WHERE id = ?`, id)
		testutil.MustNoErr(t, err, "mark delivered "+msgType)
	}
	return id
}

func outboxRowExists(t *testing.T, db *DB, id int64) bool {
	t.Helper()
	var n int
	testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE id = ?`, id).Scan(&n), "count row")
	return n == 1
}

// TestPurgeKeepsAnUndeliveredCountRow pins that the purge keeps an undelivered
// lineside_bucket_level row, whatever its age or retries: it is the only record
// of a level Core has not received. The fixture row is exhausted and past the
// dead-letter retention (messaging.PurgeOld says how a count row comes to be
// exhausted).
func TestPurgeKeepsAnUndeliveredCountRow(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	bucket := agedOutboxRow(t, db, protocol.SubjectLinesideBucketLevel, true, false)

	_, err := db.PurgeOldOutbox(outbox.MessageRetentionPeriod, outbox.DeadLetterRetentionPeriod)
	testutil.MustNoErr(t, err, "purge")

	if !outboxRowExists(t, db, bucket) {
		t.Errorf("the purge deleted an undelivered count row; its level is then lost for good")
	}
}

// TestPurge_APressWithNoAnswerOutlastsADeliveredRow: a press Core has not
// answered outlasts the delivered retention, so a station restarted after it
// still says it waits, and goes once it is as old as a dead letter; one the
// broker has not taken stays at any age.
func TestPurge_APressWithNoAnswerOutlastsADeliveredRow(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	row := func(msgType, sentAt string) int64 {
		id, err := db.EnqueueOutbox([]byte(`{"n":1}`), msgType)
		testutil.MustNoErr(t, err, "enqueue "+msgType)
		_, err = db.Exec(`UPDATE outbox SET created_at = datetime('now', '-9 days'), sent_at = datetime('now', ?) WHERE id = ?`, sentAt, id)
		testutil.MustNoErr(t, err, "age it")
		return id
	}
	for _, c := range []struct {
		name string
		id   int64
		kept bool
	}{
		{"a press sent two days ago", row(protocol.OutboxPress, "-2 days"), true},
		{"a question sent two days ago", row(protocol.SubjectEdgeAsk, "-2 days"), false},
		{"a press sent eight days ago", row(protocol.OutboxPress, "-8 days"), false},
		{"a press never sent", row(protocol.OutboxPress, ""), true},
	} {
		_, err := db.PurgeOldOutbox(outbox.MessageRetentionPeriod, outbox.DeadLetterRetentionPeriod)
		testutil.MustNoErr(t, err, "purge")
		if got := outboxRowExists(t, db, c.id); got != c.kept {
			t.Errorf("%s: kept = %v, want %v", c.name, got, c.kept)
		}
	}
}

// TestPurgeOld_OtherRowsKeepTheirRetention is the control arm: a dead letter of
// any other subject and a delivered count row are deleted past their retention,
// and a young exhausted row is kept.
func TestPurgeOld_OtherRowsKeepTheirRetention(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	deadOrder := agedOutboxRow(t, db, protocol.SubjectEdgeHeartbeat, true, false)
	sentCount := agedOutboxRow(t, db, protocol.SubjectLinesideBucketLevel, false, true)
	young, err := db.EnqueueOutbox([]byte(`{"n":1}`), protocol.SubjectEdgeHeartbeat)
	testutil.MustNoErr(t, err, "enqueue young row")
	testutil.MustNoErr(t, db.MarkOutboxExhausted(young, "test"), "exhaust young row")

	_, err = db.PurgeOldOutbox(outbox.MessageRetentionPeriod, outbox.DeadLetterRetentionPeriod)
	testutil.MustNoErr(t, err, "purge")

	if outboxRowExists(t, db, deadOrder) {
		t.Errorf("an old dead letter of an ordinary subject survived the purge")
	}
	if outboxRowExists(t, db, sentCount) {
		t.Errorf("a delivered count row past the delivered retention survived the purge")
	}
	if !outboxRowExists(t, db, young) {
		t.Errorf("a dead letter younger than the dead-letter retention was purged")
	}
}
