package store

// outbox.go: the *DB doors onto the outbox table, most of them in
// store/messaging.

import (
	"time"

	"shingoedge/store/messaging"
)

// MaxOutboxRetries is the number of delivery attempts before a message is
// considered dead-lettered and skipped by the drainer.
const MaxOutboxRetries = messaging.MaxRetries

// EnqueueOutbox inserts a new outbound message and returns its row id.
func (db *DB) EnqueueOutbox(payload []byte, msgType string) (int64, error) {
	return messaging.Enqueue(db.DB, payload, msgType)
}

// EnqueueSnapshotOutbox replaces every unsent row of msgType with the given
// payloads. messaging.EnqueueSnapshot refuses a subject that is not a full
// snapshot.
func (db *DB) EnqueueSnapshotOutbox(payloads [][]byte, msgType string) error {
	return messaging.EnqueueSnapshot(db.DB, payloads, msgType)
}

// ListPendingOutbox returns the next batch of un-sent messages whose
// retry count is below MaxOutboxRetries.
func (db *DB) ListPendingOutbox(limit int) ([]messaging.Message, error) {
	return messaging.ListPending(db.DB, limit)
}

// ListUnsentOutboxByType returns every unsent outbox message matching any of
// the given msg_type values (messaging.ListUnsentByType). No product code calls
// it; the engine's tests read the outbox through it.
func (db *DB) ListUnsentOutboxByType(msgTypes []string) ([]messaging.Message, error) {
	return messaging.ListUnsentByType(db.DB, msgTypes)
}

// GetOutboxMessage returns one outbox row by id.
func (db *DB) GetOutboxMessage(id int64) (*messaging.Message, error) {
	return messaging.Get(db.DB, id)
}

// ListDeadLetterOutbox returns un-sent messages that have hit
// MaxOutboxRetries.
func (db *DB) ListDeadLetterOutbox(limit int) ([]messaging.Message, error) {
	return messaging.ListDeadLetter(db.DB, limit)
}

// AckOutbox marks a message as sent.
func (db *DB) AckOutbox(id int64) error {
	return messaging.Ack(db.DB, id)
}

// IncrementOutboxRetries bumps the retry counter on a message.
func (db *DB) IncrementOutboxRetries(id int64) error {
	return messaging.IncrementRetries(db.DB, id)
}

// MarkOutboxExhausted forces a message into the implicit dead-letter
// state (retries = MaxRetries) in a single UPDATE. Used by the
// outbox drainer's per-message panic boundary to ensure a
// poison-pill message doesn't loop forever.
func (db *DB) MarkOutboxExhausted(id int64, reason string) error {
	return messaging.MarkExhausted(db.DB, id, reason)
}

// CountPendingOutbox returns the number of un-sent outbox messages
// (sent_at IS NULL AND retries < MaxRetries). Surfaced via /status
// as a wedge indicator — a steadily growing outbox depth is the
// operational signal that Kafka or Core is unreachable.
func (db *DB) CountPendingOutbox() (int, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE sent_at IS NULL AND retries < ?`, messaging.MaxRetries).Scan(&n)
	return n, err
}

// CountDeadLetterOutbox returns the number of unsent messages that have
// exhausted their retries (sent_at IS NULL AND retries >= MaxRetries). The
// drainer's pending query filters on retries < MaxRetries, so nothing sends
// them again. /status shows it beside CountPendingOutbox, which counts only
// rows under the cap: a depth falling to zero during an outage can mean the
// backlog died.
// PIN: TestStatus_ReportsDeadLettersAndLastPublish
func (db *DB) CountDeadLetterOutbox() (int, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE sent_at IS NULL AND retries >= ?`, messaging.MaxRetries).Scan(&n)
	return n, err
}

// RequeueOutbox resets the retry counter so a dead-lettered message
// will be picked up by the drainer again.
func (db *DB) RequeueOutbox(id int64) error {
	return messaging.Requeue(db.DB, id)
}

// PurgeOldOutbox deletes delivered messages past the delivered cutoff and
// dead-lettered ones past their own, longer cutoff. The two windows differ
// because the rows mean opposite things — a delivered row is a receipt, a dead
// letter is the only surviving record of a destroyed message.
func (db *DB) PurgeOldOutbox(delivered, deadLetter time.Duration) (int64, error) {
	return messaging.PurgeOld(db.DB, delivered, deadLetter)
}

// OutboxPayloadsSince returns the payload of every outbox row of msgType
// enqueued at or after since (to the second created_at keeps), sent or not,
// oldest first. One read. Its caller is the late pickup after an Edge restart
// (uop's flushedSinceFromOutbox): the accumulator's in-memory list of flushed
// windows died with the process, and the rows it would have listed are still
// here until the purge.
func (db *DB) OutboxPayloadsSince(msgType string, since time.Time) ([][]byte, error) {
	rows, err := db.Query(`SELECT payload FROM outbox WHERE msg_type = ? AND created_at >= ? ORDER BY id`,
		msgType, since.UTC().Format("2006-01-02 15:04:05"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]byte
	for rows.Next() {
		var p []byte
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
