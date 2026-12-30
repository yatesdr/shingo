package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// feed_copy.go — what this Edge holds of each Core feed, across a restart.
//
// One row per Core feed key (protocol.FeedContainment, ...). The digest is kept
// where the data is kept (the engine's persistDigest), with the build that
// wrote it: containment, the bins and the node list carry their body here, the
// node list's loaders live in core_loaders and the catalog's rows in
// payload_catalog. The scene revision lives with the geometry, so its row keeps
// the two times alone; refusals are digested from their own table. The times
// are what the screens say "as of" with after a restart while Core is
// unreachable.

// FeedCopy is one feed_copy row. A zero time is stored as NULL.
type FeedCopy struct {
	Feed        string
	Digest      string
	Body        string
	ReceivedAt  time.Time
	ConfirmedAt time.Time
}

// ListFeedCopies reads every held feed row, for the engine to load at boot.
func (db *DB) ListFeedCopies() ([]FeedCopy, error) {
	rows, err := db.Query(`SELECT feed, digest, COALESCE(body, ''), COALESCE(received_at, ''), COALESCE(confirmed_at, '')
		FROM feed_copy`)
	if err != nil {
		return nil, fmt.Errorf("list feed copies: %w", err)
	}
	defer rows.Close()
	var out []FeedCopy
	for rows.Next() {
		var fc FeedCopy
		var received, confirmed string
		if err := rows.Scan(&fc.Feed, &fc.Digest, &fc.Body, &received, &confirmed); err != nil {
			return nil, fmt.Errorf("scan feed copy: %w", err)
		}
		fc.ReceivedAt = parseFeedTime(received)
		fc.ConfirmedAt = parseFeedTime(confirmed)
		out = append(out, fc)
	}
	return out, rows.Err()
}

// ConfirmFeedCopies moves the confirmed time of each copy's row to at, in one
// statement, and leaves the bodies as they are. Where a row is not the copy (a
// save that failed left an older one, or none), each copy is then written
// whole, so no time stands beside a copy it is not of.
// PIN: TestOnCoreAck_AConfirmationWritesItsTimeAlone
func (db *DB) ConfirmFeedCopies(at time.Time, copies []FeedCopy) error {
	if len(copies) == 0 {
		return nil
	}
	args := []any{feedTime(at)}
	for _, fc := range copies {
		args = append(args, fc.Feed, fc.Digest)
	}
	res, err := db.Exec(`UPDATE feed_copy SET confirmed_at = ?
		WHERE (feed, digest) IN (VALUES `+strings.Repeat("(?, ?), ", len(copies)-1)+`(?, ?))`, args...)
	if err != nil {
		return fmt.Errorf("confirm feed copies: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == int64(len(copies)) {
		return err
	}
	var failed error
	for _, fc := range copies {
		failed = errors.Join(failed, db.SaveFeedCopy(fc))
	}
	return failed
}

// SaveFeedCopy writes one feed row whole, when its digest changed
// (corecopy.Copies.Hold).
func (db *DB) SaveFeedCopy(fc FeedCopy) error {
	_, err := db.Exec(`
		INSERT INTO feed_copy (feed, digest, body, received_at, confirmed_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(feed) DO UPDATE SET
			digest = excluded.digest, body = excluded.body,
			received_at = excluded.received_at, confirmed_at = excluded.confirmed_at`,
		fc.Feed, fc.Digest, nullIfEmpty(fc.Body), feedTime(fc.ReceivedAt), feedTime(fc.ConfirmedAt))
	if err != nil {
		return fmt.Errorf("save feed copy %s: %w", fc.Feed, err)
	}
	return nil
}

// feedTimeLayout is RFC3339Nano with every digit kept. SQLite writes a changed
// row's pages alone while the row keeps its length, so a time of one width
// should leave the pages of a long body where they are.
const feedTimeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func feedTime(t time.Time) sql.NullString {
	if t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: t.UTC().Format(feedTimeLayout), Valid: true}
}

func parseFeedTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func nullIfEmpty(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}
