// Package helpers holds the low-level utilities and the shared SQL every store
// sub-package composes. It lives under store/internal/, so only packages under
// shingocore/store/... can import it (Go's internal/ rule): engine, service, www
// and other callers outside the store reach its names through store re-exports.
package helpers

import (
	"database/sql"
	"fmt"
	"log"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/domain"
)

// NullableInt converts *int to a value safe for SQL params (nil-safe).
func NullableInt(p *int) any {
	if p != nil {
		return *p
	}
	return nil
}

// NullableInt64 converts *int64 to a value safe for SQL params (nil-safe).
func NullableInt64(p *int64) any {
	if p != nil {
		return *p
	}
	return nil
}

// NullableString converts *string to a value safe for SQL params (nil-safe):
// nil is NULL, and "" is the empty string.
func NullableString(p *string) any {
	if p != nil {
		return *p
	}
	return nil
}

// NullableText maps a Go empty string to a SQL NULL. For columns where "" and
// NULL are meaningfully different — queue_code/queue_cause (a pre-schema row
// reads back NULL, not the empty code) and orders.origin_id (a UUID column that
// rejects "" outright, and whose partial index keys on IS NOT NULL). Non-empty
// strings pass through.
func NullableText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// NullableTime converts *time.Time to a UTC value safe for SQL params (nil-safe).
func NullableTime(p *time.Time) any {
	if p != nil {
		return p.UTC()
	}
	return nil
}

// QueryRower is satisfied by both *sql.DB and *sql.Tx, so an insert primitive
// built on it can run standalone or inside a caller's transaction. Same idea as
// bins.binExecer, narrowed to the single method InsertID needs — deliberately
// NOT widened to Exec/Query, because a caller that needs those should take the
// concrete handle and say so.
type QueryRower interface {
	QueryRow(query string, args ...any) *sql.Row
}

// RowsQuerier is the read a many-row primitive takes, satisfied by *sql.DB and
// *sql.Tx, so the same read runs standalone or inside a caller's read
// transaction (store.ReadSnapshot).
type RowsQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// InsertID executes an INSERT ... RETURNING id query and returns the new row ID.
func InsertID(db QueryRower, query string, args ...any) (int64, error) {
	var id int64
	err := db.QueryRow(query, args...).Scan(&id)
	return id, err
}

// EvictStaleGhostBinsTx reconciles one bin per physical node at arrival: any
// non-retired bin other than keepBinID still recorded at destNodeID moves to
// _TRANSIT with anomaly_at stamped, and its id is returned for the caller to
// surface (ListAnomalies, RecoverTransitAnomaly). A completed delivery proves
// the slot was empty, so the record is wrong and the newcomer right. A stale
// record has two causes, an untracked manual move or Core recording two bins at
// one node, and a live holder's claim tells them apart (the WARN below).
// Synthetic nodes hold many bins by design and are exempt. PlaceBinTx calls it
// for every writer; docs/storage-protections.md (tier 6) places it among the
// protections. PIN: TestApplyArrival_EvictsStaleGhostOnOccupiedPhysicalNode
func EvictStaleGhostBinsTx(tx *sql.Tx, destNodeID, keepBinID int64) ([]int64, error) {
	var occupied bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM bins WHERE node_id=$1 AND id<>$2 AND status<>'retired')`,
		destNodeID, keepBinID).Scan(&occupied); err != nil {
		return nil, fmt.Errorf("check destination occupancy node %d: %w", destNodeID, err)
	}
	if !occupied {
		return nil, nil
	}
	var isSynthetic bool
	if err := tx.QueryRow(`SELECT is_synthetic FROM nodes WHERE id=$1`, destNodeID).Scan(&isSynthetic); err != nil {
		return nil, fmt.Errorf("lookup destination node %d: %w", destNodeID, err)
	}
	if isSynthetic {
		return nil, nil
	}
	var transitID int64
	if err := tx.QueryRow(`SELECT id FROM nodes WHERE name=$1`, domain.TransitNodeName).Scan(&transitID); err != nil {
		return nil, fmt.Errorf("lookup transit node %q: %w", domain.TransitNodeName, err)
	}
	// The position is evicted; ownership is not. A live holder may be carrying
	// the bin right now, so its claim survives; a dead one (none, or terminal) is
	// cleared. A bin that keeps its claim is still returned: its position moved.
	// PIN: TestApplyArrival_GhostEvictionKeepsALiveHolderClaim
	rows, err := tx.Query(fmt.Sprintf(`UPDATE bins SET
			node_id=$1, anomaly_at=$4, updated_at=NOW(),
			claimed_by = CASE WHEN EXISTS (
				SELECT 1 FROM orders o WHERE o.id = bins.claimed_by AND o.status NOT IN (%s)
			) THEN bins.claimed_by ELSE NULL END
		WHERE node_id=$2 AND id<>$3 AND status<>'retired'
		RETURNING id, claimed_by`, protocol.TerminalStatusSQLList()),
		transitID, destNodeID, keepBinID, clock.Now().UTC())
	if err != nil {
		return nil, fmt.Errorf("evict stale bin(s) from node %d: %w", destNodeID, err)
	}
	defer rows.Close()
	var evicted []int64
	for rows.Next() {
		var id int64
		var heldBy sql.NullInt64
		if err := rows.Scan(&id, &heldBy); err != nil {
			return nil, fmt.Errorf("scan evicted bin id at node %d: %w", destNodeID, err)
		}
		if heldBy.Valid {
			// A tripwire, not a rescue notice: a bin a live order owns was recorded
			// in a slot another delivery just completed into, so something upstream
			// put it there. A silent save is indistinguishable from no save.
			log.Printf("WARN: ghost eviction moved bin %d off node %d but KEPT its claim — "+
				"order %d is live and may be carrying it. The position was already wrong when "+
				"the delivery landed: find what recorded this bin here.",
				id, destNodeID, heldBy.Int64)
		}
		evicted = append(evicted, id)
	}
	return evicted, rows.Err()
}

// DemandRankColumnsSQL is the demand an order presents at a rank comparison, as
// three columns — priority, created_at, the demand's id — for the order at alias
// o LEFT JOINed to its parent at alias p (p.id = o.parent_order_id). A compound
// leg presents its parent's demand. orders.LoadDemandRank reads it for one
// order, and the dig walk's slot read reads it for each slot's pending holder
// (nodes.TakeableSlotsInGroup), so the two cannot resolve a leg differently.
// The ORDERING is not here: orders.DemandRank.Outranks is its one comparator.
func DemandRankColumnsSQL(o, p string) string {
	return fmt.Sprintf(`COALESCE(%[2]s.priority, %[1]s.priority), COALESCE(%[2]s.created_at, %[1]s.created_at), COALESCE(%[2]s.id, %[1]s.id)`, o, p)
}
