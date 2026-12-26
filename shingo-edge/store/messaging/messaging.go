// Package messaging holds the Edge's outbox rows: durable messages to Core,
// drained by protocol/outbox (the name matches Core's store/messaging). The
// root store keeps one-line delegate methods on *store.DB and the
// store.MaxOutboxRetries constant.
package messaging

import (
	"database/sql"
	"fmt"
	"sync/atomic"
	"time"

	"shingo/protocol"
	"shingo/protocol/outbox"
	"shingoedge/store/internal/helpers"
)

// MaxRetries is the number of delivery attempts before a message is
// considered dead-lettered and skipped by the drainer.
// The cap is protocol/outbox's — the drainer that enforces it lives there.
const MaxRetries = outbox.MaxRetries

// Message is one outbox row.
type Message struct {
	ID        int64      `json:"id"`
	Payload   []byte     `json:"payload"`
	MsgType   string     `json:"msg_type"`
	Retries   int        `json:"retries"`
	CreatedAt time.Time  `json:"created_at"`
	SentAt    *time.Time `json:"sent_at"`
}

// EnqueueIn inserts an outbound message through ex — the transaction the
// effect it reports runs in — without waking the drainer: the row is not
// visible until the caller commits, and the caller calls NotifyEnqueued then.
func EnqueueIn(ex interface {
	Exec(query string, args ...any) (sql.Result, error)
}, payload []byte, msgType string) (int64, error) {
	res, err := ex.Exec(`INSERT INTO outbox (topic, payload, msg_type) VALUES ('orders', ?, ?)`, payload, msgType)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// NotifyEnqueued wakes the drainer after a committed EnqueueIn.
func NotifyEnqueued() { notifyEnqueued() }

// Enqueue inserts a new outbound message, wakes the drainer, and returns its
// row id.
func Enqueue(db *sql.DB, payload []byte, msgType string) (int64, error) {
	res, err := db.Exec(`INSERT INTO outbox (topic, payload, msg_type) VALUES ('orders', ?, ?)`, payload, msgType)
	if err != nil {
		return 0, err
	}
	notifyEnqueued()
	return res.LastInsertId()
}

// coalescableSubjects is the one list of message types a newer message may
// delete an older unsent one for: a type whose every message is a complete
// snapshot, so receiving the newest alone loses nothing.
//
//   - inventory.lineside_level_report carries every consuming node.
//   - plant.claims PublishAll carries every process, and Core replaces its
//     mirror per process on each message. Only the full snapshot (boot,
//     re-register, the hourly timer) comes through here: a single-process
//     edit (PublishChanged) is complete for ONE process, not the plant, and
//     superseding through it would delete a pending snapshot's other
//     processes — so it uses plain Enqueue.
//   - edge.cells carries the Edge's whole cell catalog, and Core applies it as
//     authoritative (a cell it leaves out goes stale), so the newest catalog
//     is everything an older unsent one said.
//
// Everything else stays off it: a lineside_bucket_level is one pile's level
// among many, production.tick and demand.origin are discrete events, and an
// order.* is one word about one order, which no later message repeats. Only its
// own CANCEL takes back a REQUEST (TakeBackRequestIn), and only the next press
// at its window a press (TakeBackIn).
// PIN: TestEnqueueSnapshot_RefusesNonSnapshotSubjects
var coalescableSubjects = map[string]bool{
	protocol.SubjectLinesideLevelReport: true,
	protocol.SubjectPlantClaims:         true,
	protocol.SubjectEdgeCells:           true,
}

// EnqueueSnapshot replaces every unsent row of msgType with the given payloads,
// in one transaction: after an outage only the newest snapshot is worth
// sending, where the backlog would have Core replay an hour of history the
// ingestor mostly discards for expiry. The DELETE includes dead-lettered rows
// of the type, which nothing else clears before retention. Delete and inserts
// commit together, so a crash leaves the previous snapshot, not none. The
// drainer's doorbell rings once, after commit: the drainer reads every pending
// row per pass, and a ring before commit would race it against uncommitted
// rows.
// PIN: TestEnqueueSnapshot_MultiPayloadSetIsAtomic
// PIN: TestEnqueueSnapshot_ClearsDeadLetteredPredecessors
// PIN: TestDoorbell_SnapshotRingsOnceAfterCommit
func EnqueueSnapshot(db *sql.DB, payloads [][]byte, msgType string) error {
	if !coalescableSubjects[msgType] {
		return fmt.Errorf("EnqueueSnapshot: %q is not a coalescable subject — only "+
			"full-snapshot types may supersede their predecessors; sequenced deltas "+
			"and discrete events must use Enqueue", msgType)
	}
	if len(payloads) == 0 {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("enqueue snapshot %s: begin: %w", msgType, err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM outbox WHERE sent_at IS NULL AND msg_type = ?`, msgType); err != nil {
		return fmt.Errorf("enqueue snapshot %s: supersede: %w", msgType, err)
	}
	for _, payload := range payloads {
		if _, err := tx.Exec(
			`INSERT INTO outbox (topic, payload, msg_type) VALUES ('orders', ?, ?)`,
			payload, msgType,
		); err != nil {
			return fmt.Errorf("enqueue snapshot %s: insert: %w", msgType, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("enqueue snapshot %s: commit: %w", msgType, err)
	}

	notifyEnqueued()
	return nil
}

// TakeBackRequestIn deletes the REQUEST of an order from the outbox in tx, the
// transaction its CANCEL is queued in, unless the broker has taken it. A
// drainer that has already read the row may still send it, and marks a row
// that is gone, so the caller sends the CANCEL all the same.
// PIN: TestCancelRequest_TakesBackTheRequestAlone
func TakeBackRequestIn(tx *sql.Tx, orderUUID string) error {
	_, err := tx.Exec(`DELETE FROM outbox WHERE sent_at IS NULL AND msg_type IN (?, ?)
		AND json_extract(CAST(payload AS TEXT), '$.p.order_uuid') = ?`,
		protocol.TypeOrderRequest, protocol.TypeComplexOrderRequest, orderUUID)
	return err
}

// TakeBackIn deletes row id in tx, the transaction that queues the press taking
// its place, unless the broker has taken it; with sent, all the same. It
// reports whether it did. A drainer that has already read the row may still
// send it.
// PIN: TestPress_TheLastOneWinsUntilItHasLeft
func TakeBackIn(tx *sql.Tx, id int64, sent bool) (bool, error) {
	res, err := tx.Exec(`DELETE FROM outbox WHERE id = ? AND (sent_at IS NULL OR ?)`, id, sent)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Delete removes row id: a press whose answer has been applied.
func Delete(db *sql.DB, id int64) error {
	_, err := db.Exec(`DELETE FROM outbox WHERE id = ?`, id)
	return err
}

// OfferAgain has the drainer send again every row of msgType sent over
// unanswered ago and written less than madeWithin ago, and returns how many.
// The receiver tells a second copy by its envelope id.
// PIN: TestPress_ASecondCopyGoesOnlyWhileCoreKeepsItsAnswer
func OfferAgain(db *sql.DB, msgType string, unanswered, madeWithin time.Duration) (int64, error) {
	now := time.Now().UTC() // as PurgeOld: the columns hold UTC in this layout
	res, err := db.Exec(`UPDATE outbox SET sent_at = NULL WHERE msg_type = ? AND sent_at <= ? AND created_at > ?`,
		msgType, now.Add(-unanswered).Format(helpers.TimeLayout), now.Add(-madeWithin).Format(helpers.TimeLayout))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// enqueueNotifier is the drainer's doorbell, set once at wiring time. It lives
// here, beside the three outbox INSERTs (EnqueueIn, Enqueue, EnqueueSnapshot),
// rather than on DB. Enqueue and EnqueueSnapshot ring it; EnqueueIn does not:
// its row is invisible until the caller commits, and the caller rings through
// NotifyEnqueued then.
var enqueueNotifier atomic.Pointer[func()]

// SetEnqueueNotifier registers fn to run after each successful Enqueue or
// EnqueueSnapshot, and on each NotifyEnqueued. Passing
// nil clears it. Wired in cmd/shingoedge to the drainer's Notify.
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

// ListUnsentByType returns every un-sent outbox message matching one of
// the given msg_type values. Caller decodes the payload — store stays
// schema-agnostic. Its callers go through store.ListUnsentOutboxByType.
func ListUnsentByType(db *sql.DB, msgTypes []string) ([]Message, error) {
	if len(msgTypes) == 0 {
		return nil, nil
	}
	placeholders := ""
	args := make([]any, 0, len(msgTypes))
	for i, mt := range msgTypes {
		if i > 0 {
			placeholders += ","
		}
		placeholders += "?"
		args = append(args, mt)
	}
	q := `SELECT id, payload, msg_type, retries, created_at FROM outbox WHERE sent_at IS NULL AND msg_type IN (` + placeholders + `) ORDER BY id`
	return listRows(db, q, args...)
}

// ListByType returns every outbox message of msgType, sent or not, oldest
// first.
func ListByType(db *sql.DB, msgType string) ([]Message, error) {
	return listRows(db, `SELECT id, payload, msg_type, retries, created_at FROM outbox WHERE msg_type = ? ORDER BY id`, msgType)
}

// listRows reads the messages of a query of id, payload, msg_type, retries and
// created_at.
func listRows(db *sql.DB, query string, args ...any) ([]Message, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var msgs []Message
	for rows.Next() {
		var m Message
		var createdAt string
		if err := rows.Scan(&m.ID, &m.Payload, &m.MsgType, &m.Retries, &createdAt); err != nil {
			return nil, err
		}
		m.CreatedAt = helpers.ScanTime(createdAt)
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// ListPending returns the next batch of un-sent messages whose retry
// count is below MaxRetries.
func ListPending(db *sql.DB, limit int) ([]Message, error) {
	return listRows(db, `SELECT id, payload, msg_type, retries, created_at FROM outbox WHERE sent_at IS NULL AND retries < ? ORDER BY id LIMIT ?`, MaxRetries, limit)
}

// Get returns one outbox row by id. Used by the Replay path, which has to read
// the stored envelope before offering to resend it.
func Get(db *sql.DB, id int64) (*Message, error) {
	var m Message
	var sentAt sql.NullString
	var createdAt string
	err := db.QueryRow(
		`SELECT id, payload, msg_type, retries, created_at, sent_at FROM outbox WHERE id = ?`, id,
	).Scan(&m.ID, &m.Payload, &m.MsgType, &m.Retries, &createdAt, &sentAt)
	if err != nil {
		return nil, err
	}
	m.CreatedAt = helpers.ScanTime(createdAt)
	if sentAt.Valid {
		t := helpers.ScanTime(sentAt.String)
		m.SentAt = &t
	}
	return &m, nil
}

// ListDeadLetter returns un-sent messages that have hit MaxRetries.
func ListDeadLetter(db *sql.DB, limit int) ([]Message, error) {
	return listRows(db, `SELECT id, payload, msg_type, retries, created_at FROM outbox WHERE sent_at IS NULL AND retries >= ? ORDER BY id LIMIT ?`, MaxRetries, limit)
}

// Ack marks a message as sent.
func Ack(db *sql.DB, id int64) error {
	_, err := db.Exec(`UPDATE outbox SET sent_at = datetime('now') WHERE id = ?`, id)
	return err
}

// IncrementRetries bumps the retry counter on a message.
func IncrementRetries(db *sql.DB, id int64) error {
	_, err := db.Exec(`UPDATE outbox SET retries = retries + 1 WHERE id = ?`, id)
	return err
}

// MarkExhausted forces a row into the implicit dead-letter state in
// a single UPDATE by setting retries to MaxRetries. The drainer's
// existing skip-when-exhausted behavior applies unchanged; PurgeOld
// cleans up on its normal cadence. reason is accepted to match the
// protocol/outbox Store interface but is not persisted — the schema
// doesn't carry a last_error column.
func MarkExhausted(db *sql.DB, id int64, reason string) error {
	_, err := db.Exec(`UPDATE outbox SET retries = ? WHERE id = ?`, MaxRetries, id)
	return err
}

// Requeue resets the retry counter so a dead-lettered message will be
// picked up by the drainer again.
func Requeue(db *sql.DB, id int64) error {
	_, err := db.Exec(`UPDATE outbox SET retries = 0 WHERE id = ? AND sent_at IS NULL`, id)
	return err
}

// PurgeOld deletes delivered rows past the delivered cutoff and dead-lettered
// rows past their own, longer one. A delivered press still here has had no
// answer, and boot reads it back, so it stays for the longer one too. See Core's
// PurgeOldOutbox for why the statement splits.
//
// An undelivered row of the count subject (lineside_bucket_level) is not
// deleted, at any age. The drainer does not dead-letter it, so one is exhausted
// by the panic boundary or by a budget spent before that rule existed, and
// either way it is the one record of a level Core has not received.
// PIN: TestPurgeKeepsAnUndeliveredCountRow, TestPurge_APressWithNoAnswerOutlastsADeliveredRow
func PurgeOld(db *sql.DB, delivered, deadLetter time.Duration) (int64, error) {
	// .UTC() is load-bearing: created_at and sent_at are SQLite's
	// datetime('now'), UTC, and the comparison is a string compare against that
	// layout, so a local cutoff west of UTC keeps rows hours past retention.
	// Core's twin has the same trap (shingo-core/store/messaging PurgeOldOutbox).
	now := time.Now().UTC()
	sentCutoff := now.Add(-delivered).Format(helpers.TimeLayout)
	deadCutoff := now.Add(-deadLetter).Format(helpers.TimeLayout)

	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	sentRes, err := tx.Exec(`DELETE FROM outbox WHERE sent_at IS NOT NULL AND sent_at < ? AND (msg_type <> ? OR sent_at < ?)`,
		sentCutoff, protocol.OutboxPress, deadCutoff)
	if err != nil {
		return 0, err
	}
	deadRes, err := tx.Exec(`DELETE FROM outbox WHERE sent_at IS NULL AND retries >= ? AND created_at < ?
		AND msg_type <> ?`,
		MaxRetries, deadCutoff, protocol.SubjectLinesideBucketLevel)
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
