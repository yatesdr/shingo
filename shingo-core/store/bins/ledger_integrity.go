// Read-side forensics on the bins UOP ledger: which counts went negative, when,
// how far and behind what, so a person can recount them. The reads take
// bin_uop_ledger's before_uop and after_uop, and bin_uop_exception.
//
// bins.uop_remaining is signed with no CHECK (the piles' lineside_buckets.qty
// has CHECK (qty >= 0)), and ApplyBinUOPDelta (package uop) is a raw
// accumulate. A negative count should not be clamped: it is the evidence of the
// drift (an overpack, an untracked delivery, a hand move). It does not stop
// replenishment (ThresholdMonitor.checkBindings).
// PIN: TestThresholdMonitor_NegativeTotal_StillEmitsSignal

package bins

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"shingocore/domain"
	"shingocore/store/internal/helpers"
)

// The row types live in shingocore/domain so www handlers can name them
// without importing this persistence package (the depguard rule).
type (
	NegativeExcursion = domain.NegativeExcursion
	OpenNegativeBin   = domain.OpenNegativeBin
	RecordAccuracy    = domain.RecordAccuracy
	CarrierBinding    = domain.CarrierBinding
)

// CarrierBindings returns every carrier with the binding ShinGo holds about it:
// the payload, when the binding started (BoundAt), and what the ledger reads.
// It selects none: /material-flags' selectors (www.BuildBindingRows,
// www.SelectUndeclaredCarriers) judge every row, a carrier whose boundary
// predates the audit trail included, which a SQL filter would drop unseen.
// BoundAt is the newest boundaryOps row, nil when there is none; not
// bins.loaded_at, which not every new count writes, so it runs early. boundaryOps
// is audit.EpochBumpOps, passed by store.DB.CarrierBindings: the
// store-sub-pkg-isolation depguard rule keeps store/audit out of this package,
// and the op set should not be typed out here.
// PIN: TestCarrierBindings_BoundAtIsTheNewestEpochBumpOnly, TestCarrierBindings_PreservesEveryAbsence
func CarrierBindings(db *sql.DB, boundaryOps []string) ([]CarrierBinding, error) {
	if len(boundaryOps) == 0 {
		// An empty set would make bound_at NULL for every carrier — which the view
		// renders as "age unknown" and lists as a candidate, so EVERY carrier would
		// be flagged. Refuse rather than produce that: a page where every row is
		// flagged has flagged nothing, and it would look like a finding.
		return nil, fmt.Errorf("carrier bindings: no boundary ops supplied — every " +
			"binding age would read as unknown and every carrier would be a candidate")
	}
	// pgx stdlib has no native []string array param: a positional IN list.
	ph := make([]string, len(boundaryOps))
	args := make([]any, len(boundaryOps))
	for i, op := range boundaryOps {
		ph[i] = fmt.Sprintf("$%d", i+1)
		args[i] = op
	}

	// The carrier-rule columns ride this read, so /material-flags has one
	// population of carriers for both its sections. declared_types (the types
	// the payload is declared for: the fix the page shows) is aggregated only
	// for a flagged carrier, gated by the CASE on the undeclared stamp.
	// PIN: TestCarrierBindings_CarriesTheCarrierRuleFinding
	q := `
SELECT b.id, COALESCE(b.label,''), COALESCE(b.payload_code,''), COALESCE(n.name,''),
       b.uop_remaining,
       p.uop_capacity,
       (SELECT MAX(a.applied_at) FROM bin_uop_ledger a
         WHERE a.bin_id = b.id AND a.op IN (` + strings.Join(ph, ",") + `)) AS bound_at,
       b.last_counted_at,
       b.anomaly_at,
       COALESCE(bt.code, ''),
       b.undeclared_carrier_at,
       CASE WHEN ` + helpers.BinInUndeclaredCarrierSQL + ` THEN COALESCE((
           SELECT string_agg(bt2.code, ', ' ORDER BY bt2.code)
           FROM payload_bin_types pbt
           JOIN payloads p2   ON p2.id  = pbt.payload_id
           JOIN bin_types bt2 ON bt2.id = pbt.bin_type_id
           WHERE p2.code = b.payload_code), '') ELSE '' END AS declared_types
FROM bins b
LEFT JOIN nodes n ON n.id = b.node_id
LEFT JOIN bin_types bt ON bt.id = b.bin_type_id
LEFT JOIN payloads p ON b.payload_code <> '' AND p.code = b.payload_code
ORDER BY b.id`

	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("carrier bindings: %w", err)
	}
	defer rows.Close()

	var out []CarrierBinding
	for rows.Next() {
		var c CarrierBinding
		// capacity is NULL for an unbound carrier and for a payload row that does
		// not exist; ZERO for a payload that exists with no capacity set. Both
		// mean "cannot size a negative", and both are carried as nil rather than
		// as 0 — a 0 here would divide, and the quotient would render.
		var capacity sql.NullInt64
		var boundAt, counted, anomaly, undeclared sql.NullTime
		if err := rows.Scan(&c.BinID, &c.Label, &c.PayloadCode, &c.NodeName,
			&c.UOPRemaining, &capacity, &boundAt, &counted, &anomaly,
			&c.BinTypeCode, &undeclared, &c.DeclaredBinTypes); err != nil {
			return nil, fmt.Errorf("scan carrier binding: %w", err)
		}
		if capacity.Valid && capacity.Int64 > 0 {
			v := int(capacity.Int64)
			c.UOPCapacity = &v
		}
		if boundAt.Valid {
			t := boundAt.Time
			c.BoundAt = &t
		}
		if counted.Valid {
			t := counted.Time
			c.LastCountedAt = &t
		}
		if anomaly.Valid {
			t := anomaly.Time
			c.AnomalyAt = &t
		}
		if undeclared.Valid {
			t := undeclared.Time
			c.UndeclaredCarrierAt = &t
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// NegativeExcursions returns the crossings of zero since since, newest first, at
// most limit (200 when limit <= 0). A crossing is a bin_uop_ledger row with
// before_uop >= 0 and after_uop < 0; a continuation further below zero is the
// same excursion, folded into Deepest, the floor before the bin next reads >= 0.
//
// PrecededByRelease marks a crossing that a row taking the bin from above 0 to
// exactly 0 (a release or a clear) preceded within releaseWindow: a late
// consume delta debiting a just-zeroed bin. A dropped delta cannot explain a
// negative (it leaves the count too high), so the flag is reported either way.
// PIN: TestNegativeExcursions_FindsCrossingNotContinuation, TestNegativeExcursions_PrecededByRelease
func NegativeExcursions(db *sql.DB, since time.Time, releaseWindow time.Duration, limit int) ([]NegativeExcursion, error) {
	if limit <= 0 {
		limit = 200
	}
	const q = `
WITH crossings AS (
    SELECT a.id, a.bin_id, a.applied_at, a.before_uop, a.after_uop,
           a.op, a.source,
           -- The who, or for a station's own count (actor blank since v185) its station.
           COALESCE(NULLIF(a.actor, ''), a.station_uid) AS actor, COALESCE(a.metadata::text,'') AS metadata,
           a.payload_code
    FROM bin_uop_ledger a
    WHERE a.applied_at >= $1
      AND a.before_uop IS NOT NULL
      AND a.before_uop >= 0
      AND a.after_uop < 0
)
SELECT c.bin_id,
       COALESCE(NULLIF(c.payload_code,''), b.payload_code, '') AS payload_code,
       COALESCE(b.label,''), COALESCE(n.name,''),
       c.applied_at, c.before_uop, c.after_uop,
       -- Deepest: the floor reached before the bin next read >= 0.
       COALESCE((SELECT MIN(d.after_uop) FROM bin_uop_ledger d
                 WHERE d.bin_id = c.bin_id AND d.applied_at >= c.applied_at
                   AND d.applied_at < COALESCE((SELECT MIN(r.applied_at) FROM bin_uop_ledger r
                                                WHERE r.bin_id = c.bin_id
                                                  AND r.applied_at > c.applied_at
                                                  AND r.after_uop >= 0), 'infinity')), c.after_uop) AS deepest,
       (SELECT MIN(r.applied_at) FROM bin_uop_ledger r
        WHERE r.bin_id = c.bin_id AND r.applied_at > c.applied_at AND r.after_uop >= 0) AS recovered_at,
       c.op, c.source, c.actor, c.metadata,
       EXISTS (SELECT 1 FROM bin_uop_ledger p
               WHERE p.bin_id = c.bin_id
                 AND p.applied_at < c.applied_at
                 AND p.applied_at >= c.applied_at - $2::interval
                 AND p.after_uop = 0
                 AND p.before_uop > 0) AS preceded_by_release
FROM crossings c
LEFT JOIN bins b ON b.id = c.bin_id
LEFT JOIN nodes n ON n.id = b.node_id
ORDER BY c.applied_at DESC
LIMIT $3`

	rows, err := db.Query(q, since.UTC(), fmt.Sprintf("%d seconds", int(releaseWindow.Seconds())), limit)
	if err != nil {
		return nil, fmt.Errorf("negative excursions: %w", err)
	}
	defer rows.Close()

	var out []NegativeExcursion
	for rows.Next() {
		var e NegativeExcursion
		var recovered sql.NullTime
		if err := rows.Scan(&e.BinID, &e.PayloadCode, &e.Label, &e.NodeName,
			&e.CrossedAt, &e.BeforeUOP, &e.AfterUOP, &e.Deepest, &recovered,
			&e.Op, &e.Source, &e.Actor, &e.Metadata, &e.PrecededByRelease); err != nil {
			return nil, fmt.Errorf("scan negative excursion: %w", err)
		}
		if recovered.Valid {
			t := recovered.Time
			e.RecoveredAt = &t
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// OpenNegativeBins lists the bins below zero now, most negative first, each
// with its node, count and since when: blank on a good day. The count is read
// off bins; the crossing is dated from bin_uop_exception, which keeps its rows,
// rather than bin_uop_ledger, whose 90-day retention can delete an old
// excursion's crossing row. A bin with no negative_crossing row is listed with
// a nil NegativeSince, not hidden.
// PIN: TestOpenNegativeBins_DatesTheBinByItsExceptionRow
func OpenNegativeBins(db *sql.DB) ([]OpenNegativeBin, error) {
	const q = `
SELECT b.id, COALESCE(b.label,''), COALESCE(b.payload_code,''), COALESCE(n.name,''),
       b.uop_remaining,
       (SELECT MAX(e.occurred_at) FROM bin_uop_exception e
        WHERE e.bin_id = b.id AND e.kind = 'negative_crossing') AS negative_since,
       b.last_counted_at
FROM bins b
LEFT JOIN nodes n ON n.id = b.node_id
WHERE b.uop_remaining < 0
ORDER BY b.uop_remaining ASC`

	rows, err := db.Query(q)
	if err != nil {
		return nil, fmt.Errorf("open negative bins: %w", err)
	}
	defer rows.Close()

	var out []OpenNegativeBin
	for rows.Next() {
		var b OpenNegativeBin
		var since, counted sql.NullTime
		if err := rows.Scan(&b.BinID, &b.Label, &b.PayloadCode, &b.NodeName,
			&b.UOPRemaining, &since, &counted); err != nil {
			return nil, fmt.Errorf("scan open negative bin: %w", err)
		}
		if since.Valid {
			t := since.Time
			b.NegativeSince = &t
		}
		if counted.Valid {
			t := counted.Time
			b.LastCountedAt = &t
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// NegativePayloads maps each payload code whose plant-wide bin total
// (SUM(uop_remaining)) is negative to that total: the payloads the threshold
// monitor decides on from a count it cannot trust. It is no list of suppressed
// replenishment (a negative total still orders); it is the condition the
// monitor logs, readable as state (Engine.NegativeLedgerPayloads).
func NegativePayloads(db *sql.DB) (map[string]int, error) {
	rows, err := db.Query(`
		SELECT payload_code, SUM(uop_remaining)::INTEGER
		FROM bins
		WHERE payload_code <> ''
		GROUP BY payload_code
		HAVING SUM(uop_remaining) < 0`)
	if err != nil {
		return nil, fmt.Errorf("negative payloads: %w", err)
	}
	defer rows.Close()

	out := map[string]int{}
	for rows.Next() {
		var code string
		var total int
		if err := rows.Scan(&code, &total); err != nil {
			return nil, fmt.Errorf("scan negative payload: %w", err)
		}
		out[code] = total
	}
	return out, rows.Err()
}

// GetRecordAccuracy computes inventory-record accuracy: bins counted, never
// counted, and counted longer than staleAfter ago, and the corrections since
// since. A correction is a bin_uop_ledger row whose op names a correction, a
// count or a recount; there is no table of its own.
func GetRecordAccuracy(db *sql.DB, since time.Time, staleAfter time.Duration) (*RecordAccuracy, error) {
	var r RecordAccuracy
	err := db.QueryRow(`
		SELECT
		  COUNT(*) FILTER (WHERE last_counted_at IS NOT NULL),
		  COUNT(*) FILTER (WHERE last_counted_at IS NULL),
		  COUNT(*) FILTER (WHERE last_counted_at IS NOT NULL AND last_counted_at < $1),
		  COALESCE(EXTRACT(DAY FROM (NOW() - MIN(last_counted_at)))::INTEGER, 0)
		FROM bins`,
		time.Now().UTC().Add(-staleAfter)).
		Scan(&r.BinsWithCount, &r.BinsNeverCounted, &r.StaleBins, &r.OldestCountDays)
	if err != nil {
		return nil, fmt.Errorf("record accuracy (bins): %w", err)
	}

	err = db.QueryRow(`
		SELECT COUNT(*),
		       COALESCE(AVG(ABS(after_uop - before_uop)), 0)::float8,
		       COALESCE(MAX(ABS(after_uop - before_uop)), 0)
		FROM bin_uop_ledger
		WHERE applied_at >= $1
		  AND before_uop IS NOT NULL
		  AND (op LIKE '%correction%' OR op LIKE '%count%' OR op LIKE '%recount%')`,
		since.UTC()).
		Scan(&r.Corrections, &r.MeanAbsCorrection, &r.LargestCorrection)
	if err != nil {
		return nil, fmt.Errorf("record accuracy (corrections): %w", err)
	}
	return &r, nil
}
