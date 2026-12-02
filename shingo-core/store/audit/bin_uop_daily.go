package audit

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// bin_uop_delta_daily: the permanent daily roll-up of the raw delta stream, the
// "how parts moved" answer once retention deletes the raw rows. It keeps no
// retention (about 10 rows a day): bounding it would remove the only permanent
// record of daily part flow. Grain: (day, bin_id, epoch_seq, payload_code,
// reason, station_uid). The daily job re-aggregates a whole day from the raw rows
// and upserts, so it is idempotent per day and a missed day is re-derivable for
// as long as its raw rows survive.

// RollupBinUOPDeltaDay aggregates one UTC day (the daily ticker passes
// yesterday) of raw bin_uop_delta rows into bin_uop_delta_daily, upserting per
// group, so a re-run after a partial failure is safe. A day whose raw rows have
// aged out is not re-derivable. The epoch window is the whole stream, not the
// day: epoch_seq counts bump ops from the start of the bin's history, as
// NextBinUOPEpochSeq does, so a multi-day epoch carries into today's roll-up and
// agrees with the exceptions ledger; only the outer predicate restricts to the
// day.
// PIN: TestRollupBinUOPDeltaDay_IsIdempotentPerDay, TestRollupBinUOPDeltaDay_TheEpochCarriesAcrossDays
func RollupBinUOPDeltaDay(db *sql.DB, day time.Time) (int64, error) {
	bumps := pgBumpOpsArraySQL()
	res, err := db.Exec(`INSERT INTO bin_uop_delta_daily
		(day, bin_id, epoch_seq, payload_code, reason, station_uid,
		 ticks, consumed, added, first_uop, last_uop, min_uop, crossings)
	SELECT (w.applied_at AT TIME ZONE 'UTC')::date, w.bin_id, w.epoch_seq,
	       w.payload_code,
	       COALESCE(w.metadata->>'reason', ''), w.station_uid,
	       count(*)::int,
	       COALESCE(sum(-(w.metadata->>'delta')::int) FILTER (WHERE (w.metadata->>'delta')::int < 0), 0)::int,
	       COALESCE(sum((w.metadata->>'delta')::int)  FILTER (WHERE (w.metadata->>'delta')::int > 0), 0)::int,
	       (array_agg(w.before_uop ORDER BY w.id))[1],
	       (array_agg(w.after_uop ORDER BY w.id))[array_upper(array_agg(w.after_uop ORDER BY w.id), 1)],
	       min(w.after_uop),
	       count(*) FILTER (WHERE w.before_uop >= 0 AND w.after_uop < 0)::int
	FROM (
	    SELECT a.id, a.op, a.bin_id, a.applied_at, a.before_uop, a.after_uop,
	           a.payload_code, a.station_uid, a.metadata,
	           count(*) FILTER (WHERE a.op = ANY(`+bumps+`)) OVER (
		       PARTITION BY a.bin_id ORDER BY a.id ROWS UNBOUNDED PRECEDING) AS epoch_seq
	    FROM bin_uop_ledger a
	) w
	WHERE w.op = 'bin_uop_delta'
	  AND w.applied_at >= $1 AND w.applied_at < $1 + interval '1 day'
	GROUP BY 1, 2, 3, 4, 5, 6
	ON CONFLICT (day, bin_id, epoch_seq, payload_code, reason, station_uid) DO UPDATE SET
		ticks     = EXCLUDED.ticks,
		consumed  = EXCLUDED.consumed,
		added     = EXCLUDED.added,
		first_uop = EXCLUDED.first_uop,
		last_uop  = EXCLUDED.last_uop,
		min_uop   = EXCLUDED.min_uop,
		crossings = EXCLUDED.crossings`,
		day.UTC().Truncate(24*time.Hour))
	if err != nil {
		return 0, fmt.Errorf("rollup bin_uop_delta_daily %s: %w", day.Format("2006-01-02"), err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// pgBumpOpsArraySQL returns EpochBumpOps as a quoted Postgres array literal,
// the boundary ops the roll-up's epoch window counts.
// PIN: TestRollupBinUOPDeltaDay_AggregatesAtTheReviewedGrain
func pgBumpOpsArraySQL() string {
	parts := make([]string, len(EpochBumpOps))
	for i, op := range EpochBumpOps {
		parts[i] = `"` + strings.ReplaceAll(op, `"`, `\"`) + `"`
	}
	return `'{` + strings.Join(parts, ",") + `}'`
}

// PurgeOldBinUOPDelta deletes bin_uop_ledger's bin_uop_delta rows older than
// keepDays: the raw deltas are kept 90 days, and the exceptions ledger and the
// daily roll-up are the permanent record. Delta rows only: the other ops (bump
// ops, cycle counts, overrides, the drop observations) stay, since the epoch
// derivation counts bump ops and the rest are rare and kept for forensics. A
// DELETE, not partitions: the hottest index is per bin. 90 days matches
// heartbeatRetentionDays and is three times the deepest reader (binsOccupancyDaily,
// 30 days). The backfills that derive from these rows are in the retired chain,
// which store.migrate requires, so the purge destroys no source they need.
// PIN: TestPurgeOldBinUOPDelta_DeletesOnlyExpiredDeltaRows
func PurgeOldBinUOPDelta(db *sql.DB, keepDays int, now time.Time) (int64, error) {
	cutoff := now.UTC().AddDate(0, 0, -keepDays)
	res, err := db.Exec(`DELETE FROM bin_uop_ledger
		WHERE op = 'bin_uop_delta' AND applied_at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("purge bin_uop_ledger delta rows: %w", err)
	}
	return res.RowsAffected()
}
