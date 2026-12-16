package audit

import (
	"database/sql"
	"fmt"
	"time"
)

// PurgeOldBinUOPDelta deletes bin_uop_ledger's bin_uop_delta rows older than
// keepDays: the raw deltas are kept 90 days, and the exceptions ledger is the
// permanent record. Delta rows only: the other ops (bump
// ops, cycle counts, overrides, the drop observations) stay, since the epoch
// derivation counts bump ops and the rest are rare and kept for forensics. A
// DELETE, not partitions: the hottest index is per bin. 90 days is three
// times the deepest reader (binsOccupancyDaily, 30 days). The backfills that derive from these rows are in the retired chain,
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
