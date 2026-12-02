// Package cms holds the CMS inventory feed's two tables: cms_transactions, the
// rows recorded at a CMS boundary, and cms_postings, the POSTs that carry them
// to the middleware. *store.DB keeps one-line delegates
// (store/cms_transactions.go); callers name cms.Transaction directly.
package cms

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"shingocore/store/internal/helpers"
)

// Source types for cms_transactions.source_type, spelled once so a typo is a
// compile error rather than a row no query matches. Postable says which of them
// reach the middleware.
const (
	SourceTypeMovement = "movement"
	// SourceTypeClear is a carrier cleared for reuse at a CMS boundary (the
	// unloader's clear, a replace at the line, a loader home's zero): material
	// leaving a tagged storeroom for a CMS zone shingo cannot see. It is
	// one-sided by construction, which is why it is its own type: a movement is
	// a pair, and a reader may expect the other row to exist.
	SourceTypeClear = "clear"
	// SourceTypeCorrection names rows an older build wrote. Nothing writes it
	// now; it is kept so old rows still have a named type.
	SourceTypeCorrection = "correction"
)

// Postable reports whether a source type belongs on the inventory feed: the
// question engine/wiring.go's CMS subscriber asks of every recorded row before
// it becomes a posting. It sits beside the vocabulary so a new source type
// forces the decision in the same edit: a type it refuses writes
// cms_transactions rows that never reach CMS. Movements and clears pass;
// SourceTypeCorrection does not, since a correction is not an inventory
// transfer.
// PIN: TestCMSPostingSubscriber_QueuesMovementsAndFiltersCorrections
func Postable(sourceType string) bool {
	return sourceType == SourceTypeMovement || sourceType == SourceTypeClear
}

// Transaction is the cms_transactions row entity. Delta is signed and is the
// whole story: negative leaves the boundary, positive arrives at it. The row
// carries no type and no before/after quantities: the type would be
// sign(delta) stored twice, and a running total read from a subtree scan is not
// sound under concurrent moves.
type Transaction struct {
	ID     int64 `json:"id"`
	NodeID int64 `json:"node_id"`
	// NodeName is the boundary: the tagged ancestor the location resolved to,
	// which Storeroom derives from. It is often a group in the node tree rather
	// than a place a carrier can stand, so it does not say where the material
	// was; LocationNodeName does.
	NodeName string `json:"node_name"`
	// LocationNodeID and LocationNodeName are where the material was: the
	// concrete node the walk started from, before it climbed to the boundary.
	// The boundary is an ancestor of many nodes and cannot be walked back down.
	// Zero and empty on rows written before v111 and on any path with no
	// concrete node to name; never inferred from the boundary.
	LocationNodeID   int64  `json:"location_node_id,omitempty"`
	LocationNodeName string `json:"location_node_name"`
	CatID            string `json:"cat_id"`
	Delta            int64  `json:"delta"`
	BinID            *int64 `json:"bin_id,omitempty"`
	BinLabel         string `json:"bin_label"`
	PayloadCode      string `json:"payload_code"`
	SourceType       string `json:"source_type"`
	OrderID          *int64 `json:"order_id,omitempty"`
	// Storeroom is the CMS code of the boundary this row is about, stamped at
	// build time from the node property. It travels on the row so the wire
	// layer needs no reach-back into the node tree — a translator that had to
	// look it up could not be a pure function.
	Storeroom string `json:"storeroom"`
	// RobotID is the AMR that carried the bin, captured from the event.
	// Blank for an operator drag, which has no robot.
	RobotID string `json:"robot_id"`
	// PostingID is NULL until a posting claims this row. NULL is the queue:
	// "recorded locally, not yet sent".
	PostingID *int64    `json:"posting_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

const selectCols = `id, node_id, node_name, location_node_id, location_node_name, cat_id, delta, bin_id, bin_label, payload_code, source_type, order_id, storeroom, robot_id, posting_id, created_at`

func scanTransaction(row interface{ Scan(...any) error }) (*Transaction, error) {
	var t Transaction
	var binID sql.NullInt64
	var orderID sql.NullInt64
	var postingID sql.NullInt64
	var locationNodeID sql.NullInt64
	err := row.Scan(&t.ID, &t.NodeID, &t.NodeName,
		&locationNodeID, &t.LocationNodeName, &t.CatID, &t.Delta,
		&binID, &t.BinLabel, &t.PayloadCode,
		&t.SourceType, &orderID, &t.Storeroom, &t.RobotID, &postingID,
		&t.CreatedAt)
	if err != nil {
		return nil, err
	}
	if locationNodeID.Valid {
		t.LocationNodeID = locationNodeID.Int64
	}
	if binID.Valid {
		t.BinID = &binID.Int64
	}
	if orderID.Valid {
		t.OrderID = &orderID.Int64
	}
	if postingID.Valid {
		t.PostingID = &postingID.Int64
	}
	return &t, nil
}

func scanTransactions(rows *sql.Rows) ([]*Transaction, error) {
	var txns []*Transaction
	for rows.Next() {
		t, err := scanTransaction(rows)
		if err != nil {
			return nil, err
		}
		txns = append(txns, t)
	}
	return txns, rows.Err()
}

// Create inserts the given cms_transactions rows in a single transaction
// and sets each row's ID on success.
func Create(db *sql.DB, txns []*Transaction) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin cms tx: %w", err)
	}
	defer tx.Rollback()
	if err := CreateInTx(tx, txns); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateInTx inserts the rows inside a transaction the caller owns, and sets
// each row's ID on success. It serves the clear paths (engine's
// ClearForReuseStampAndBookDeparture, ReplaceAndBookDeparture and issueClear),
// where the rows and the clear commit together: the clear destroys the
// contents the quantities derive from, and rows committed before a failed
// clear are a departure the plant never made. A row duplicating one already
// recorded (idx_cms_txn_one_movement: several emitters can report one arrival)
// is skipped, keeps ID zero and is logged, so a clear is not refused because
// the ledger already knew of it.
// PIN: TestCreateInTx_AFailedRowTakesTheCallersWorkWithIt, TestCreateInTx_ASecondReportOfTheSameMovementIsNotBooked
func CreateInTx(q helpers.QueryRower, txns []*Transaction) error {
	skipped := 0
	for _, t := range txns {
		// posting_id is not inserted: a new row is unsent, and NULL is what the
		// unposted index selects on.
		var locationNodeID any
		if t.LocationNodeID != 0 {
			locationNodeID = t.LocationNodeID
		}
		id, err := helpers.InsertID(q, `INSERT INTO cms_transactions (node_id, node_name, location_node_id, location_node_name, cat_id, delta, bin_id, bin_label, payload_code, source_type, order_id, storeroom, robot_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13) ON CONFLICT DO NOTHING RETURNING id`,
			t.NodeID, t.NodeName, locationNodeID, t.LocationNodeName, t.CatID, t.Delta,
			helpers.NullableInt64(t.BinID), t.BinLabel, t.PayloadCode, t.SourceType,
			helpers.NullableInt64(t.OrderID), t.Storeroom, t.RobotID)
		if errors.Is(err, sql.ErrNoRows) {
			skipped++
			continue
		}
		if err != nil {
			return fmt.Errorf("create cms transaction: %w", err)
		}
		t.ID = id
	}
	if skipped > 0 {
		log.Printf("cms: %d of %d movement row(s) were already recorded — a second emitter reported the same arrival; not booking it twice",
			skipped, len(txns))
	}
	return nil
}

// ListByNode returns the most recent cms_transactions for a node.
func ListByNode(db *sql.DB, nodeID int64, limit, offset int) ([]*Transaction, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM cms_transactions WHERE node_id=$1 ORDER BY id DESC LIMIT $2 OFFSET $3`, selectCols),
		nodeID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTransactions(rows)
}

// ListAll returns the most recent cms_transactions across all nodes.
func ListAll(db *sql.DB, limit, offset int) ([]*Transaction, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM cms_transactions ORDER BY id DESC LIMIT $1 OFFSET $2`, selectCols),
		limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTransactions(rows)
}

// ListUnpostedOlderThan returns transactions no posting has claimed, older than
// age, oldest first: the poster's orphan sweep. posting_id IS NULL is the
// queue; a row belongs to a POST or it does not. The age keeps the sweep off
// the happy path: the subscriber creates a row's posting moments after the row,
// on another goroutine, and a sweep with no grace would race it for every row.
// AttachPosting takes only NULL rows, so the race is churn, not a double claim.
// A row that predates the feed carries posting_id 0 and is not listed.
// PIN: TestPostingHealth_ARowThatPredatesTheFeedIsNotUnposted
func ListUnpostedOlderThan(db *sql.DB, age time.Duration, limit int) ([]*Transaction, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM cms_transactions
		WHERE posting_id IS NULL AND created_at < NOW() - $1::interval
		ORDER BY id LIMIT $2`, selectCols),
		fmt.Sprintf("%d milliseconds", age.Milliseconds()), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTransactions(rows)
}

// ListByPosting returns every transaction a posting carries, ordered by id,
// which is the order wire.Build sends them in (Build sorts by id itself, and
// EntryNumber is the row id).
func ListByPosting(db *sql.DB, postingID int64) ([]*Transaction, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT %s FROM cms_transactions
		WHERE posting_id=$1 ORDER BY id`, selectCols), postingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTransactions(rows)
}

// AttachPosting claims the given transactions for a posting and returns how
// many it took, so the caller can tell a partial claim from a complete one. It
// takes only rows with posting_id NULL: two postings carrying one transaction
// would book the same transfer twice.
func AttachPosting(db *sql.DB, txnIDs []int64, postingID int64) (int, error) {
	if len(txnIDs) == 0 {
		return 0, nil
	}
	// A positional IN list rather than pq.Array, as store/bins and store/nodes
	// write it: the package takes no driver dependency.
	ph := make([]string, len(txnIDs))
	args := make([]any, 0, len(txnIDs)+1)
	args = append(args, postingID)
	for i, id := range txnIDs {
		ph[i] = fmt.Sprintf("$%d", i+2)
		args = append(args, id)
	}
	res, err := db.Exec(fmt.Sprintf(`UPDATE cms_transactions SET posting_id=$1
		WHERE id IN (%s) AND posting_id IS NULL`, strings.Join(ph, ", ")), args...)
	if err != nil {
		return 0, fmt.Errorf("attach posting %d: %w", postingID, err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}
