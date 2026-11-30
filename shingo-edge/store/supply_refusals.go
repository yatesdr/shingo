package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"shingo/protocol"
	"shingoedge/store/messaging"
)

// supply_refusals.go: a loader operator's standing statement that they cannot
// fill a call, and the cell's answer to it. A row exists while a refusal stands
// and is deleted when it resolves, as demand_origins_open is: the history is
// Core's. Keyed on the card, (loader_node, payload_code), which both board
// layouts reduce to (a shared window draws one card per payload, a dedicated
// home one per position), so no layout branch reaches this file.

// SupplyRefusal is one open refusal, in full.
type SupplyRefusal struct {
	LoaderNode  string
	PayloadCode string

	RefusedAt time.Time
	// RefusedBy is the station name, not a person: the loader board carries no
	// operator identity.
	RefusedBy string

	// AckAt is nil until the cell answers. That nil is a real state, told and
	// not answered, and the one the board surfaces.
	AckAt        *time.Time
	AckChoice    string // "" | "wait" | "changeover"
	AckProcessID string // the process NAME of the cell that ANSWERED
}

// Answered reports whether the customer has responded. Distinct from "refused":
// a refusal with no answer is the case that needs surfacing.
func (r SupplyRefusal) Answered() bool { return r.AckAt != nil }

const supplyRefusalCols = `loader_node, payload_code, refused_at, refused_by,
	ack_at, ack_choice, ack_process_id`

func scanSupplyRefusal(sc interface{ Scan(...any) error }) (*SupplyRefusal, error) {
	var (
		r         SupplyRefusal
		refusedAt string
		ackAt     sql.NullString
	)
	if err := sc.Scan(&r.LoaderNode, &r.PayloadCode, &refusedAt, &r.RefusedBy,
		&ackAt, &r.AckChoice, &r.AckProcessID); err != nil {
		return nil, err
	}
	if t, err := time.Parse(time.RFC3339Nano, refusedAt); err == nil {
		r.RefusedAt = t
	}
	if ackAt.Valid && ackAt.String != "" {
		if t, err := time.Parse(time.RFC3339Nano, ackAt.String); err == nil {
			r.AckAt = &t
		}
	}
	return &r, nil
}

// OpenSupplyRefusal records a refusal for one card, idempotent on the card: a
// second press is the same statement said twice, so the insert leaves an
// existing row alone, its clock and its ack included.
// PIN: TestSupplyRefusal_OpenIsIdempotentOnTheCard
func (db *DB) OpenSupplyRefusal(loaderNode, payloadCode, refusedBy string) error {
	_, err := db.Exec(
		`INSERT INTO supply_refusals_open (`+supplyRefusalCols+`)
		 VALUES (?,?,?,?,NULL,'','')
		 ON CONFLICT(loader_node, payload_code) DO NOTHING`,
		loaderNode, payloadCode, time.Now().UTC().Format(time.RFC3339Nano), refusedBy)
	if err != nil {
		return fmt.Errorf("open supply refusal %s/%s: %w", loaderNode, payloadCode, err)
	}
	return nil
}

// ErrNoOpenRefusal is returned when no refusal stands for a card.
var ErrNoOpenRefusal = errors.New("no open supply refusal for that card")

// GetSupplyRefusal returns the open refusal for one card, or ErrNoOpenRefusal.
func (db *DB) GetSupplyRefusal(loaderNode, payloadCode string) (*SupplyRefusal, error) {
	r, err := scanSupplyRefusal(db.QueryRow(
		`SELECT `+supplyRefusalCols+` FROM supply_refusals_open
		  WHERE loader_node = ? AND payload_code = ?`, loaderNode, payloadCode))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoOpenRefusal
	}
	if err != nil {
		return nil, fmt.Errorf("get supply refusal %s/%s: %w", loaderNode, payloadCode, err)
	}
	return r, nil
}

// ListOpenSupplyRefusals returns every open refusal. The board reads it once
// per poll and indexes it in memory: the table holds one row per card refused
// right now, so a whole-table read is cheaper than a query per card.
func (db *DB) ListOpenSupplyRefusals() ([]SupplyRefusal, error) {
	return listOpenSupplyRefusals(db)
}

func listOpenSupplyRefusals(q interface {
	Query(query string, args ...any) (*sql.Rows, error)
}) ([]SupplyRefusal, error) {
	rows, err := q.Query(`SELECT ` + supplyRefusalCols + ` FROM supply_refusals_open`)
	if err != nil {
		return nil, fmt.Errorf("list open supply refusals: %w", err)
	}
	defer rows.Close()
	var out []SupplyRefusal
	for rows.Next() {
		r, err := scanSupplyRefusal(rows)
		if err != nil {
			return nil, fmt.Errorf("scan supply refusal: %w", err)
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// AckSupplyRefusal records the cell's answer. The first answer wins (the UPDATE
// is guarded on ack_at IS NULL): a second can only be a double-tap or a second
// tab. It reports whether a row was updated, so the caller can tell
// "recorded" from "already answered".
// PIN: TestSupplyRefusal_AckRecordsFirstAnswerOnly
func (db *DB) AckSupplyRefusal(loaderNode, payloadCode, choice, processID string) (bool, error) {
	res, err := db.Exec(
		`UPDATE supply_refusals_open
		    SET ack_at = ?, ack_choice = ?, ack_process_id = ?
		  WHERE loader_node = ? AND payload_code = ? AND ack_at IS NULL`,
		time.Now().UTC().Format(time.RFC3339Nano), choice, processID, loaderNode, payloadCode)
	if err != nil {
		return false, fmt.Errorf("ack supply refusal %s/%s: %w", loaderNode, payloadCode, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeleteSupplyRefusal removes the open refusal for one card, its answer with
// it: an answer left behind would make the next refusal read as answered, and
// the cell's modal would not fire for it. Its callers each end the episode: a
// LOAD at the window (Engine.clearRefusalOnLoad), an UNDO, and a Closed from
// another Edge. It reports whether a row went, so a LOAD tells the plant only
// when there was a refusal to end.
// PIN: TestSupplyRefusal_DeleteTakesTheAckWithIt
func (db *DB) DeleteSupplyRefusal(loaderNode, payloadCode string) (bool, error) {
	res, err := db.Exec(
		`DELETE FROM supply_refusals_open WHERE loader_node = ? AND payload_code = ?`,
		loaderNode, payloadCode)
	if err != nil {
		return false, fmt.Errorf("delete supply refusal %s/%s: %w", loaderNode, payloadCode, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SupplyRefusalMerge decides, from the open set read inside the transaction,
// the set to keep and the encoded supply.refusal messages to enqueue with it.
type SupplyRefusalMerge func(open []SupplyRefusal) (keep []SupplyRefusal, outbox [][]byte, err error)

// ReconcileSupplyRefusals reads the open set, hands it to merge, and replaces
// the table with what merge keeps, enqueuing merge's messages, in ONE
// transaction. The read is inside it so an operator's refuse, answer or undo
// landing between the read and the write cannot be overwritten by a merge that
// never saw it; the messages are inside it so a kept row and the message that
// re-sends it to Core commit together or not at all. An error from merge rolls
// everything back and leaves the table as it was.
func (db *DB) ReconcileSupplyRefusals(merge SupplyRefusalMerge) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("reconcile supply refusals: begin: %w", err)
	}
	defer tx.Rollback()
	open, err := listOpenSupplyRefusals(tx)
	if err != nil {
		return err
	}
	keep, outbox, err := merge(open)
	if err != nil {
		return err
	}
	if err := replaceSupplyRefusals(tx, keep); err != nil {
		return err
	}
	for _, p := range outbox {
		if _, err := messaging.EnqueueIn(tx, p, protocol.SubjectSupplyRefusal); err != nil {
			return fmt.Errorf("reconcile supply refusals: enqueue: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("reconcile supply refusals: commit: %w", err)
	}
	if len(outbox) > 0 {
		messaging.NotifyEnqueued()
	}
	return nil
}

// replaceSupplyRefusals rewrites the open table as rows. The table holds a
// handful of rows, one per card refused right now, and it is rewritten when
// Core's digest differed from this Edge's, so a whole rewrite costs less
// than working out which rows moved.
func replaceSupplyRefusals(tx *sql.Tx, rows []SupplyRefusal) error {
	if _, err := tx.Exec(`DELETE FROM supply_refusals_open`); err != nil {
		return fmt.Errorf("reconcile supply refusals: clear: %w", err)
	}
	for _, r := range rows {
		var ackAt any
		if r.AckAt != nil {
			ackAt = r.AckAt.UTC().Format(time.RFC3339Nano)
		}
		if _, err := tx.Exec(
			`INSERT INTO supply_refusals_open (`+supplyRefusalCols+`) VALUES (?,?,?,?,?,?,?)`,
			r.LoaderNode, r.PayloadCode, r.RefusedAt.UTC().Format(time.RFC3339Nano), r.RefusedBy,
			ackAt, r.AckChoice, r.AckProcessID); err != nil {
			return fmt.Errorf("reconcile supply refusals: insert %s/%s: %w", r.LoaderNode, r.PayloadCode, err)
		}
	}
	return nil
}
