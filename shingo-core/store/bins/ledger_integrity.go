// Read-side forensics on the bins UOP ledger: the binding Core holds about each
// carrier, and what its count reads against it (CarrierBindings, for
// /material-flags).
//
// bins.uop_remaining is signed with no CHECK (the piles' lineside_buckets.qty
// has CHECK (qty >= 0)), and a stroke counted from a station's log is a raw
// accumulate. A negative count should not be clamped: it is the evidence of the
// drift (an overpack, an untracked delivery, a hand move). It does not stop
// replenishment (ThresholdMonitor.checkBindings).
// PIN: TestThresholdMonitor_NegativeTotal_StillEmitsSignal

package bins

import (
	"database/sql"
	"fmt"
	"strings"

	"shingocore/domain"
	"shingocore/store/internal/helpers"
)

// CarrierBinding is domain.CarrierBinding. The row type lives in
// shingocore/domain so www handlers can name it without importing this
// persistence package (the depguard rule).
type CarrierBinding = domain.CarrierBinding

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
