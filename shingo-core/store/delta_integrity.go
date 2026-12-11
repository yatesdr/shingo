// delta_integrity.go — the delta-drop panel's read.
//
// AT THE OUTER store/ LEVEL, not in store/bins, and that placement is the
// depguard rule working as intended: this query spans two aggregates. It reads
// bin_uop_ledger (the audit aggregate — the ops, and the dropped quantity in
// metadata) and bins (the ledger total each row is set against), and it names
// store/audit's op constants rather than re-spelling them as string literals
// that would drift the first time one is renamed. Cross-aggregate orchestration
// belongs here, for the same reason ListOrdersByBin does.

package store

import (
	"database/sql"
	"fmt"
	"time"

	"shingocore/domain"
	"shingocore/store/audit"
)

// deltaIntegrityByPayload reports, per payload over a window, the count dropped
// and the bins rebound onto mixed contents, beside the payload's ledger total,
// so a payload at -443 with ~443 UOP dropped names its mechanism on sight. It
// only reads: the applier records each drop as a ledger observation row. A
// rebind is counted, not summed in (it applies its delta). uop_lost is the net
// (dropped credits minus dropped consumes; positive reads below reality), less
// what a payload-mismatch drop's next accepted message healed (metadata.healed,
// capped at the drops' units in their direction, joined by bin). Payloads with
// no drops are omitted. PIN: TestDeltaIntegrity_ReboundIsNotALoss
// PIN: TestDeltaIntegrity_NetIsSignedTowardTheLedger
func deltaIntegrityByPayload(db *sql.DB, since time.Time) ([]domain.DeltaIntegrity, error) {
	// The delta lives in metadata as a JSON number; all three ops write it
	// under the same key. COALESCE guards a row whose metadata failed to
	// marshal — the applier logs and carries on in that case, so the row can
	// exist without one.
	rows, err := db.Query(`
		WITH drops AS (
		  SELECT payload_code,
		         bin_id,
		         op,
		         applied_at,
		         COALESCE((metadata->>'delta')::INTEGER, 0) AS delta
		    FROM bin_uop_ledger
		   WHERE op IN ($1, $2, $3)
		     AND applied_at >= $4
		     AND payload_code <> ''
		), mismatch AS (
		  SELECT bin_id, payload_code, SUM(delta) AS dropped, MIN(applied_at) AS first_at
		    FROM drops
		   WHERE op = $2
		   GROUP BY bin_id, payload_code
		), healed AS (
		  SELECT m.payload_code, m.dropped,
		         COALESCE(SUM((l.metadata->>'healed')::INTEGER), 0) AS healed
		    FROM mismatch m
		    LEFT JOIN bin_uop_ledger l
		      ON l.bin_id = m.bin_id AND l.op = $5 AND l.applied_at >= m.first_at
		     AND l.metadata ? 'healed'
		   GROUP BY m.bin_id, m.payload_code, m.dropped
		), recovered AS (
		  SELECT payload_code,
		         SUM(CASE WHEN dropped > 0 THEN LEAST(GREATEST(healed, 0), dropped)
		                  WHEN dropped < 0 THEN GREATEST(LEAST(healed, 0), dropped)
		                  ELSE 0 END)::INTEGER AS recovered
		    FROM healed
		   GROUP BY payload_code
		)
		SELECT d.payload_code,
		       COALESCE(SUM(delta)      FILTER (WHERE op <> $3 AND delta > 0), 0)::INTEGER AS credits_dropped,
		       COALESCE(SUM(-delta)     FILTER (WHERE op <> $3 AND delta < 0), 0)::INTEGER AS consumes_dropped,
		       COUNT(*)                 FILTER (WHERE op <> $3)::INTEGER                   AS drop_rows,
		       COUNT(*)                 FILTER (WHERE op = $1)::INTEGER                    AS stale_epoch_rows,
		       COUNT(*)                 FILTER (WHERE op = $2)::INTEGER                    AS payload_mismatch_rows,
		       COUNT(*)                 FILTER (WHERE op = $3)::INTEGER                    AS mixed_contents,
		       COUNT(DISTINCT bin_id)   FILTER (WHERE op <> $3)::INTEGER                   AS bins,
		       MIN(applied_at),
		       MAX(applied_at),
		       COALESCE(MAX(r.recovered), 0)
		  FROM drops d
		  LEFT JOIN recovered r ON r.payload_code = d.payload_code
		 GROUP BY d.payload_code
		 ORDER BY d.payload_code`,
		audit.OpStaleEpochDropped, audit.OpPayloadMismatchDropped, audit.OpPayloadReboundWithInventory,
		since.UTC(), audit.OpBinUOPDelta)
	if err != nil {
		return nil, fmt.Errorf("delta integrity by payload: %w", err)
	}
	defer rows.Close()

	var out []domain.DeltaIntegrity
	for rows.Next() {
		var d domain.DeltaIntegrity
		var first, last sql.NullTime
		if err := rows.Scan(&d.PayloadCode,
			&d.CreditsDropped, &d.ConsumesDropped,
			&d.DropRows, &d.StaleEpochRows, &d.PayloadMismatchRows,
			&d.MixedContents, &d.Bins, &first, &last, &d.UOPRecovered); err != nil {
			return nil, fmt.Errorf("scan delta integrity: %w", err)
		}
		d.UOPLost = d.CreditsDropped - d.ConsumesDropped - d.UOPRecovered
		if first.Valid {
			t := first.Time
			d.FirstAt = &t
		}
		if last.Valid {
			t := last.Time
			d.LastAt = &t
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// The ledger total each row is meant to be read against. One grouped read
	// over the same payloads rather than one query per row.
	totals, err := payloadLedgerTotals(db)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].LedgerTotal = totals[out[i].PayloadCode]
	}
	return out, nil
}

// payloadLedgerTotals is every payload's plant-wide in-loop bin total,
// including the non-negative ones — deltaIntegrityByPayload needs the total
// whatever its sign, because "drops happened and the ledger is FINE" is also
// worth being able to see.
func payloadLedgerTotals(db *sql.DB) (map[string]int, error) {
	rows, err := db.Query(`
		SELECT payload_code, SUM(uop_remaining)::INTEGER
		FROM bins
		WHERE payload_code <> ''
		GROUP BY payload_code`)
	if err != nil {
		return nil, fmt.Errorf("payload ledger totals: %w", err)
	}
	defer rows.Close()

	out := map[string]int{}
	for rows.Next() {
		var code string
		var total int
		if err := rows.Scan(&code, &total); err != nil {
			return nil, fmt.Errorf("scan payload ledger total: %w", err)
		}
		out[code] = total
	}
	return out, rows.Err()
}

// DeltaIntegrityByPayload reports dropped deltas per payload since `since`,
// set beside that payload's current ledger total — the mechanism panel that
// sits next to the ledger-exception list.
func (db *DB) DeltaIntegrityByPayload(since time.Time) ([]domain.DeltaIntegrity, error) {
	return deltaIntegrityByPayload(db.DB, since)
}
