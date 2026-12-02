// Package messaging holds Core's outbox rows and the inbox idempotency
// record. The store package keeps store.MaxOutboxRetries and one-line
// delegates on *store.DB (store/outbox.go, store/inbox.go).
package messaging

import (
	"database/sql"
	"errors"
	"sync/atomic"
	"time"

	"shingo/protocol/outbox"
)

// MaxOutboxRetries is the number of delivery attempts before a message is
// dead-lettered and skipped by the drainer. It is protocol/outbox's cap,
// named here: the drainer that enforces it lives there.
const MaxOutboxRetries = outbox.MaxRetries

// OutboxMessage is one queued outbound envelope.
type OutboxMessage struct {
	ID         int64      `json:"id"`
	Topic      string     `json:"topic"`
	Payload    []byte     `json:"payload"`
	MsgType    string     `json:"msg_type"`
	DstStation string     `json:"dst_station"`
	Retries    int        `json:"retries"`
	CreatedAt  time.Time  `json:"created_at"`
	SentAt     *time.Time `json:"sent_at,omitempty"`
}

// EnqueueOutbox writes a new outbox row on ex — the pool for an ordinary
// send, or a transaction when the message must live or die with the work that
// caused it (see EnqueueDataToEdge).
func EnqueueOutbox(ex Execer, topic string, payload []byte, eventType, dstStation string) error {
	_, err := ex.Exec(`INSERT INTO outbox (topic, payload, msg_type, dst_station) VALUES ($1, $2, $3, $4)`,
		topic, payload, eventType, dstStation)
	if err != nil {
		return err
	}
	notifyEnqueued()
	return nil
}

// enqueueNotifier is the drainer's doorbell, set once at wiring time. It lives
// here rather than on DB because both outbox inserts are here (EnqueueOutbox,
// EnqueueOutboxReturningID), reached through DB.EnqueueOutbox for an ordinary
// send and directly with a transaction for a message that must live or die
// with its work: a hook on DB would miss the second.
// PIN: TestDoorbell_OneInsertIntoOutbox
var enqueueNotifier atomic.Pointer[func()]

// SetEnqueueNotifier registers fn to run after each successful enqueue. Passing
// nil clears it. Wired in cmd/shingocore to the drainer's Notify.
func SetEnqueueNotifier(fn func()) {
	if fn == nil {
		enqueueNotifier.Store(nil)
		return
	}
	enqueueNotifier.Store(&fn)
}

func notifyEnqueued() {
	if p := enqueueNotifier.Load(); p != nil {
		(*p)()
	}
}

// ListPendingOutbox returns unsent rows whose retries are below the cap.
func ListPendingOutbox(db *sql.DB, limit int) ([]*OutboxMessage, error) {
	rows, err := db.Query(`SELECT id, topic, payload, msg_type, dst_station, retries, created_at, sent_at FROM outbox WHERE sent_at IS NULL AND retries < $1 ORDER BY id LIMIT $2`, MaxOutboxRetries, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOutbox(rows)
}

// ListDeadLetterOutbox returns unsent rows that exhausted retries.
func ListDeadLetterOutbox(db *sql.DB, limit int) ([]*OutboxMessage, error) {
	rows, err := db.Query(`SELECT id, topic, payload, msg_type, dst_station, retries, created_at, sent_at FROM outbox WHERE sent_at IS NULL AND retries >= $1 ORDER BY id LIMIT $2`, MaxOutboxRetries, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanOutbox(rows)
}

func scanOutbox(rows *sql.Rows) ([]*OutboxMessage, error) {
	var msgs []*OutboxMessage
	for rows.Next() {
		var m OutboxMessage
		if err := rows.Scan(&m.ID, &m.Topic, &m.Payload, &m.MsgType, &m.DstStation, &m.Retries, &m.CreatedAt, &m.SentAt); err != nil {
			return nil, err
		}
		msgs = append(msgs, &m)
	}
	return msgs, rows.Err()
}

// AckOutbox marks an outbox row sent.
func AckOutbox(db *sql.DB, id int64) error {
	_, err := db.Exec(`UPDATE outbox SET sent_at=NOW() WHERE id=$1`, id)
	return err
}

// IncrementOutboxRetries bumps the retries counter on an outbox row.
func IncrementOutboxRetries(db *sql.DB, id int64) error {
	_, err := db.Exec(`UPDATE outbox SET retries=retries+1 WHERE id=$1`, id)
	return err
}

// MarkOutboxExhausted forces a row into the implicit dead-letter state in a
// single UPDATE by setting retries to MaxOutboxRetries. The outbox drainer's
// per-message panic boundary calls it. reason is accepted to match the
// protocol/outbox Store interface and is not stored: outbox has no column
// for it.
func MarkOutboxExhausted(db *sql.DB, id int64, reason string) error {
	_, err := db.Exec(`UPDATE outbox SET retries=$1 WHERE id=$2`, MaxOutboxRetries, id)
	return err
}

// RequeueOutbox resets retries to 0 on an unsent row.
func RequeueOutbox(db *sql.DB, id int64) error {
	_, err := db.Exec(`UPDATE outbox SET retries=0 WHERE id=$1 AND sent_at IS NULL`, id)
	return err
}

// PurgeOldOutbox deletes delivered rows past the delivered cutoff and
// dead-lettered rows past their own, longer one, and returns how many went.
// It is two statements in one transaction because the cutoffs differ, not for
// speed: an OR could use no index on either arm (idx_outbox_pending is the
// inverse of the delivered arm), and a purge of a table this small costs
// nothing measurable either way.
func PurgeOldOutbox(db *sql.DB, delivered, deadLetter time.Duration) (int64, error) {
	// Bind a time.Time, not a formatted string: sent_at/created_at are
	// TIMESTAMPTZ, and a zoneless literal would be compared in the session
	// TimeZone, shifting the cutoff by the offset on a non-UTC session.
	now := time.Now().UTC()

	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	sentRes, err := tx.Exec(`DELETE FROM outbox WHERE sent_at IS NOT NULL AND sent_at < $1`,
		now.Add(-delivered))
	if err != nil {
		return 0, err
	}
	deadRes, err := tx.Exec(`DELETE FROM outbox WHERE sent_at IS NULL AND retries >= $1 AND created_at < $2`,
		MaxOutboxRetries, now.Add(-deadLetter))
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}

	sentN, err := sentRes.RowsAffected()
	if err != nil {
		return 0, err
	}
	deadN, err := deadRes.RowsAffected()
	if err != nil {
		return 0, err
	}
	return sentN + deadN, nil
}

// RecordInboundMessage records a processed inbound envelope ID. Returns
// true when the message is newly recorded, false when it was already seen.
func RecordInboundMessage(db *sql.DB, msgID, msgType string) (bool, error) {
	res, err := db.Exec(`INSERT INTO inbox (msg_id, msg_type) VALUES ($1, $2) ON CONFLICT (msg_id) DO NOTHING`,
		msgID, msgType)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// InboundSeen reports whether an inbound envelope ID has its inbox row: one
// read by primary key. The order channel's dedup asks it before the handler
// and writes the row after (middleware.NewInboxDedup), so a row there means the
// message was handled to the end.
func InboundSeen(db *sql.DB, msgID string) (bool, error) {
	var seen bool
	err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM inbox WHERE msg_id = $1)`, msgID).Scan(&seen)
	return seen, err
}

// InboxRetentionPeriod is how long processed inbound message IDs are kept:
// ninety days, the heartbeat partitions' window, and far longer than the
// redelivery the record guards against, an outbox resend of a message whose
// publish ack was lost.
const InboxRetentionPeriod = 90 * 24 * time.Hour

// PurgeOldInbox deletes processed-message records older than the given
// duration and returns how many went. The table grows by a few megabytes a
// year at a plant, so this is not about size: the inbox is purged as its
// outbox twin is, rather than kept for ever by omission, and the purge is the
// reader idx_inbox_processed_at exists for.
func PurgeOldInbox(db *sql.DB, olderThan time.Duration) (int64, error) {
	// Bind a time.Time, not a formatted string: processed_at is TIMESTAMPTZ
	// and a zoneless literal would be compared in the session TimeZone,
	// shifting the cutoff by the offset on a non-UTC session (same trap
	// PurgeOldOutbox documents above).
	cutoff := time.Now().UTC().Add(-olderThan)
	res, err := db.Exec(`DELETE FROM inbox WHERE processed_at < $1`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// EnqueueOutboxReturningID is EnqueueOutbox for a send whose row id a caller
// keeps: the answer to an ask whose repeat must be answered by re-sending it
// (RecordInboundReply, ReplayOutbox). The same row and the same doorbell; the
// other of the two outbox inserts (TestDoorbell_OneInsertIntoOutbox).
func EnqueueOutboxReturningID(db *sql.DB, topic string, payload []byte, eventType, dstStation string) (int64, error) {
	var id int64
	if err := db.QueryRow(`INSERT INTO outbox (topic, payload, msg_type, dst_station) VALUES ($1, $2, $3, $4) RETURNING id`,
		topic, payload, eventType, dstStation).Scan(&id); err != nil {
		return 0, err
	}
	notifyEnqueued()
	return id, nil
}

// ReplayOutbox puts a row back in the drain, sent or not: its bytes go out
// again, the same envelope with the same ID. For an ask's answer only, whose
// ask arrived twice (an Edge outbox resend after a lost publish ack): the
// repeat is answered with the first answer, not acted on again. false when the
// row is gone (purged after its retention).
func ReplayOutbox(db *sql.DB, id int64) (bool, error) {
	res, err := db.Exec(`UPDATE outbox SET sent_at = NULL, retries = 0 WHERE id = $1`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 1 {
		notifyEnqueued()
	}
	return n == 1, nil
}

// RecordInboundReply records, on a processed inbound message's inbox row, the
// outbox row that answered it.
func RecordInboundReply(db *sql.DB, msgID string, outboxID int64) error {
	_, err := db.Exec(`UPDATE inbox SET reply_outbox_id = $2 WHERE msg_id = $1`, msgID, outboxID)
	return err
}

// InboundReply is the outbox row that answered a processed inbound message;
// ok false when none is recorded (not yet answered, or answered before the
// column existed).
func InboundReply(db *sql.DB, msgID string) (outboxID int64, ok bool, err error) {
	var id sql.NullInt64
	err = db.QueryRow(`SELECT reply_outbox_id FROM inbox WHERE msg_id = $1`, msgID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id.Int64, id.Valid, nil
}
