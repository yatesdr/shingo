// Package lineside holds persistence for node_lineside_bucket: the parts an
// operator pulled from a bin to the bench at a node. A pile is one row per
// (node, payload, state):
//
//   - active:   on-hand from the pull until the node's cutover. Consume ticks
//     drain it before the node's bin (Drain), and Core counts it.
//   - stranded: what an active pile had left at a cutover (StrandProcess). A
//     permanent count-anomaly record: operators run out what they pull, so
//     a leftover is most likely the size of a declaration error. It never
//     drains, never counts, and never revives; the next pull of that part
//     makes a new active pile.
//
// A row whose qty reaches 0 is deleted, so a level of 0 means "no row". Core
// mirrors each (core node, payload, state) by its level (Level), which the
// delta accumulator reads at flush; every writer here is one the accumulator
// must be told about (the Key of the row it wrote). The root store keeps
// delegate methods on *store.DB and re-exports the state constants.
// PIN: TestDrain_NeverDrainsAStrandedPile
// PIN: TestListLinesideLevels_StrandedPileIsNotSummedIn
// PIN: TestCapture_NeverTouchesAStrandedPile
package lineside

import (
	"database/sql"
	"errors"
	"fmt"

	"shingoedge/domain"
	"shingoedge/store/internal/helpers"
	"shingoedge/store/stationlog"
)

// Bucket is one row of node_lineside_bucket. The struct lives in
// shingoedge/domain under the more descriptive name LinesideBucket.
type Bucket = domain.LinesideBucket

// Pile states.
const (
	StateActive   = "active"
	StateStranded = "stranded"
)

// Key names one pile level as Core mirrors it: (CoreNodeName, PayloadCode,
// State). NodeID is the local process node the row sits on, kept so a missing
// core name can still be resolved; two local nodes with one core name give two
// Keys with one level.
type Key struct {
	NodeID       int64
	CoreNodeName string
	PayloadCode  string
	State        string
}

// Stranded is one active pile a cutover folded into its stranded row.
type Stranded struct {
	NodeID       int64
	CoreNodeName string
	PayloadCode  string
	Qty          int
}

const bucketCols = `id, node_id, payload_code, qty, state, created_at, updated_at`

func scanBucket(scanner interface{ Scan(...any) error }) (Bucket, error) {
	var b Bucket
	var createdAt, updatedAt string
	if err := scanner.Scan(&b.ID, &b.NodeID, &b.PayloadCode,
		&b.Qty, &b.State, &createdAt, &updatedAt); err != nil {
		return b, err
	}
	b.CreatedAt = helpers.ScanTime(createdAt)
	b.UpdatedAt = helpers.ScanTime(updatedAt)
	return b, nil
}

func scanBuckets(rows helpers.RowScanner) ([]Bucket, error) {
	var out []Bucket
	for rows.Next() {
		b, err := scanBucket(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func scanKeys(rows *sql.Rows, qErr error) ([]Key, error) {
	if qErr != nil {
		return nil, qErr
	}
	defer rows.Close()
	var out []Key
	for rows.Next() {
		var k Key
		if err := rows.Scan(&k.NodeID, &k.CoreNodeName, &k.PayloadCode, &k.State); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// GetByID returns one pile by id.
func GetByID(db *sql.DB, id int64) (*Bucket, error) {
	b, err := scanBucket(db.QueryRow(`SELECT `+bucketCols+` FROM node_lineside_bucket WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// ListForNode returns every pile on a node, active rows first.
func ListForNode(db *sql.DB, nodeID int64) ([]Bucket, error) {
	rows, err := db.Query(`SELECT `+bucketCols+`
		FROM node_lineside_bucket
		WHERE node_id=?
		ORDER BY CASE state WHEN 'active' THEN 0 ELSE 1 END, updated_at DESC`,
		nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBuckets(rows)
}

// ListActiveForNodes returns the active piles of a whole set of nodes in one
// query, keyed by node id. An operator-station view needs these for every
// tile, and a per-node query in the tile loop cost one query per tile on a
// connection that serialises every read (store.Open sets SetMaxOpenConns(1)).
// Nodes with no piles are absent from the map.
func ListActiveForNodes(db *sql.DB, nodeIDs []int64) (map[int64][]Bucket, error) {
	return listForNodes(db, nodeIDs, StateActive)
}

// ListStrandedForNodes is ListActiveForNodes for the stranded piles, which the
// HMI shows as count-anomaly chips.
func ListStrandedForNodes(db *sql.DB, nodeIDs []int64) (map[int64][]Bucket, error) {
	return listForNodes(db, nodeIDs, StateStranded)
}

func listForNodes(db *sql.DB, nodeIDs []int64, state string) (map[int64][]Bucket, error) {
	out := map[int64][]Bucket{}
	if len(nodeIDs) == 0 {
		return out, nil
	}
	// Deduplicate: a station can list the same node twice (a changeover
	// participant adopted as a child tile), and a duplicated id would otherwise
	// duplicate that node's piles in the result.
	seen := make(map[int64]bool, len(nodeIDs))
	args := make([]any, 0, len(nodeIDs)+1)
	placeholders := make([]byte, 0, len(nodeIDs)*2)
	for _, id := range nodeIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		if len(placeholders) > 0 {
			placeholders = append(placeholders, ',')
		}
		placeholders = append(placeholders, '?')
		args = append(args, id)
	}
	args = append(args, state)
	rows, err := db.Query(`SELECT `+bucketCols+`
		FROM node_lineside_bucket
		WHERE node_id IN (`+string(placeholders)+`) AND state=?
		ORDER BY updated_at DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	buckets, err := scanBuckets(rows)
	if err != nil {
		return nil, err
	}
	for _, b := range buckets {
		out[b.NodeID] = append(out[b.NodeID], b)
	}
	return out, nil
}

// Capture adds qty pulled to lineside to the node's ACTIVE pile of the
// payload, creating it when there is none, and returns the pile's new qty. It
// never reads or writes a stranded row: a part stranded at an earlier cutover
// stays stranded, and this pull is a new active pile beside it. qty <= 0 is a
// no-op returning 0. Its log row names the seat, the seat's Core node, read
// in the same statement as the pile, and cart, the bin the parts came off (0
// for the seat's), which Core takes them off.
// PIN: TestCapture_NeverTouchesAStrandedPile
// PIN: TestCapture_TheRowNamesTheSeatAndItsNode
func Capture(db Execer, nodeID, cart int64, payloadCode string, qty int) (int, error) {
	if qty <= 0 {
		return 0, nil
	}
	var newQty int
	err := inTx(db, func(ex Execer) error {
		var node string
		if err := ex.QueryRow(`INSERT INTO node_lineside_bucket (node_id, payload_code, qty, state)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (node_id, payload_code, state)
		DO UPDATE SET qty = qty + excluded.qty, updated_at = datetime('now')
		RETURNING qty, COALESCE((SELECT core_node_name FROM process_nodes
			WHERE id = node_lineside_bucket.node_id), '')`,
			nodeID, payloadCode, qty, StateActive).Scan(&newQty, &node); err != nil {
			return fmt.Errorf("lineside: capture: %w", err)
		}
		_, err := stationlog.AppendSeat(ex, stationlog.KindCapture, nodeID,
			stationlog.Change{Seat: nodeID, Node: node, Cart: cart, Part: payloadCode, Parts: int64(qty)})
		return err
	})
	if err != nil {
		return 0, err
	}
	return newQty, nil
}

// inTx runs fn on db when it is a transaction, else on one begun on it (a
// *sql.DB, or a type embedding one): a pile's write and its log row commit
// together.
func inTx(db Execer, fn func(Execer) error) error {
	b, ok := db.(interface{ Begin() (*sql.Tx, error) })
	if !ok {
		return fn(db)
	}
	tx, err := b.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Drain decrements the node's ACTIVE pile of the payload by up to delta and
// returns the amount it took; the caller passes the remainder (delta -
// drained) to the node's bin count. No active pile returns (0, nil): the tick
// flows through to the bin. A stranded pile is not drained. A pile that
// reaches zero is deleted.
//
// Style is not part of the match, and is not part of the pile: during a
// changeover the pile captured at the release keeps draining while the process
// still runs the from-style, until the cutover strands it.
// PIN: TestDrain_NeverDrainsAStrandedPile
func Drain(db Execer, nodeID int64, payloadCode string, delta int) (int, error) {
	if delta <= 0 {
		return 0, nil
	}
	var id int64
	var qty int
	if err := db.QueryRow(`SELECT id, qty FROM node_lineside_bucket
		WHERE node_id=? AND payload_code=? AND state=?`,
		nodeID, payloadCode, StateActive).Scan(&id, &qty); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("lineside: drain read: %w", err)
	}

	take := min(delta, qty)
	if qty-take <= 0 {
		if _, err := db.Exec(`DELETE FROM node_lineside_bucket WHERE id=?`, id); err != nil {
			return 0, fmt.Errorf("lineside: drain delete: %w", err)
		}
		return take, nil
	}
	if _, err := db.Exec(`UPDATE node_lineside_bucket
		SET qty=?, updated_at=datetime('now') WHERE id=?`, qty-take, id); err != nil {
		return 0, fmt.Errorf("lineside: drain update: %w", err)
	}
	return take, nil
}

// DeleteByID removes one pile, whatever its state: the admin Clear.
func DeleteByID(db Execer, id int64) error {
	return inTx(db, func(ex Execer) error {
		var nodeID, qty int64
		var part string
		err := ex.QueryRow(`DELETE FROM node_lineside_bucket WHERE id=? RETURNING node_id, payload_code, qty`, id).Scan(&nodeID, &part, &qty)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lineside: delete %d: %w", id, err)
		}
		_, err = stationlog.AppendSeat(ex, stationlog.KindWriteOff, nodeID,
			stationlog.Change{Seat: nodeID, Part: part, Parts: qty, Reason: "pile cleared"})
		return err
	})
}

// StrandProcess is the cutover: in one transaction, every ACTIVE pile at any
// of the process's nodes folds into its (node, payload) stranded row (qty
// summed, updated_at touched) and the active row is deleted. Returns what it
// folded, so the caller can log each as a count anomaly and send both levels.
// A node the changeover does not touch is stranded too: the rule is the
// process's style flip, not the node's swap. also, when not nil, runs on the
// same transaction after the piles fold and before the commit (the engine's
// clear of the departing part's produce holds), so the strand and the rest of
// the cutover commit together or not at all; its error rolls the strand back.
func StrandProcess(db *sql.DB, processID int64, also func(tx *sql.Tx) error) ([]Stranded, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("lineside: strand process %d: begin: %w", processID, err)
	}
	defer tx.Rollback()

	type activePile struct {
		id int64
		Stranded
	}
	rows, err := tx.Query(`SELECT b.id, b.node_id, pn.core_node_name, b.payload_code, b.qty
		FROM node_lineside_bucket b
		JOIN process_nodes pn ON pn.id = b.node_id
		WHERE pn.process_id = ? AND b.state = ?
		ORDER BY b.id`, processID, StateActive)
	if err != nil {
		return nil, fmt.Errorf("lineside: strand process %d: read: %w", processID, err)
	}
	var piles []activePile
	for rows.Next() {
		var p activePile
		if err := rows.Scan(&p.id, &p.NodeID, &p.CoreNodeName, &p.PayloadCode, &p.Qty); err != nil {
			rows.Close()
			return nil, fmt.Errorf("lineside: strand process %d: scan: %w", processID, err)
		}
		piles = append(piles, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("lineside: strand process %d: rows: %w", processID, err)
	}

	out := make([]Stranded, 0, len(piles))
	for _, p := range piles {
		if p.Qty > 0 {
			if _, err := tx.Exec(`INSERT INTO node_lineside_bucket (node_id, payload_code, qty, state)
				VALUES (?, ?, ?, ?)
				ON CONFLICT (node_id, payload_code, state)
				DO UPDATE SET qty = qty + excluded.qty, updated_at = datetime('now')`,
				p.NodeID, p.PayloadCode, p.Qty, StateStranded); err != nil {
				return nil, fmt.Errorf("lineside: strand pile %d: %w", p.id, err)
			}
			out = append(out, p.Stranded)
		}
		if _, err := tx.Exec(`DELETE FROM node_lineside_bucket WHERE id=?`, p.id); err != nil {
			return nil, fmt.Errorf("lineside: strand pile %d: delete active: %w", p.id, err)
		}
		if _, err := stationlog.AppendSeat(tx, stationlog.KindWriteOff, p.NodeID, stationlog.Change{Seat: p.NodeID,
			Node: p.CoreNodeName, Part: p.PayloadCode, Parts: int64(p.Qty), Reason: "stranded at the style flip"}); err != nil {
			return nil, fmt.Errorf("lineside: strand pile %d: its row: %w", p.id, err)
		}
	}
	if also != nil {
		if err := also(tx); err != nil {
			return nil, fmt.Errorf("lineside: strand process %d: %w", processID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("lineside: strand process %d: commit: %w", processID, err)
	}
	return out, nil
}

// ListKeys returns the Key of every pile row at nodes still alive: the boot
// resend of every level. A retired node's piles are gone (the retire deletes
// the rows), so a left-joined tombstone core name would only ever read as a
// level Core no longer has a place for.
func ListKeys(db *sql.DB) ([]Key, error) {
	return scanKeys(db.Query(`SELECT b.node_id, COALESCE(pn.core_node_name, ''), b.payload_code, b.state
		FROM node_lineside_bucket b
		LEFT JOIN process_nodes pn ON pn.id = b.node_id
		WHERE pn.deleted_at IS NULL
		ORDER BY b.id`))
}

// ListKeysForNode returns the Key of every pile row at the node: what a node
// retire takes with it, read before the delete so each level can be sent as 0
// after it. A process delete retires each of its nodes through the same verb,
// so this is the only per-scope pile list.
func ListKeysForNode(db *sql.DB, nodeID int64) ([]Key, error) {
	return scanKeys(db.Query(`SELECT b.node_id, pn.core_node_name, b.payload_code, b.state
		FROM node_lineside_bucket b
		JOIN process_nodes pn ON pn.id = b.node_id
		WHERE b.node_id = ?
		ORDER BY b.id`, nodeID))
}

// Level is the qty Core mirrors for (coreNodeName, payloadCode, state): the sum
// over every process node carrying that core name, since two local nodes with
// one core name are one place at Core. 0 when there is no row. One statement;
// the accumulator reads it once per dirty key per flush. A retired node's
// piles no longer exist, so its core name cannot qualify.
func Level(db *sql.DB, coreNodeName, payloadCode, state string) (int, error) {
	var qty int
	if err := db.QueryRow(`SELECT COALESCE(SUM(b.qty), 0)
		FROM node_lineside_bucket b
		JOIN process_nodes pn ON pn.id = b.node_id
		WHERE pn.core_node_name = ? AND b.payload_code = ? AND b.state = ?
			AND pn.deleted_at IS NULL`,
		coreNodeName, payloadCode, state).Scan(&qty); err != nil {
		return 0, fmt.Errorf("lineside: level %s/%s/%s: %w", coreNodeName, payloadCode, state, err)
	}
	return qty, nil
}

// Execer is the minimal interface shared by *sql.DB and *sql.Tx.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}
