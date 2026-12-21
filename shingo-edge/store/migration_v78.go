package store

import (
	"database/sql"
	"fmt"
	"log"

	"shingo/protocol/migrate"
)

// Migration 78: changeover_station_tasks goes, with its index. Its rows are
// what a changeover started by an older build kept per station; nothing
// writes it (a station's badge on the Changeover page is derived from its
// positions' tasks, stationBadge) and its one reader, the unused style
// delete-impact count, no longer reads it. v78 logs how many rows it drops.
// Its down step puts the table back empty, with its index: what it held is
// gone, as the drop intends.
// PIN: TestV78_TheStationTasksGoAndADownPutsThemBackEmpty, TestV78_ARunAfterTheTableCameBackDropsItAgain

// v78Table is the table v78 drops.
const v78Table = "changeover_station_tasks"

func v78Up(tx *sql.Tx) error {
	has, err := v73HasTable(tx, v78Table)
	if err != nil || !has {
		return err
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM ` + v78Table).Scan(&n); err != nil {
		return fmt.Errorf("count %s: %w", v78Table, err)
	}
	for _, stmt := range []string{`DROP INDEX IF EXISTS idx_cst_changeover_id`, `DROP TABLE ` + v78Table} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("drop %s: %w", v78Table, err)
		}
	}
	log.Printf("store: v78 drops table %s (%d rows)", v78Table, n)
	return nil
}

// v78Verify is false while the table is there: a release before this one
// that opens the file may make it again (TestRetiredChainReleaseRunsOnThisSchema),
// and v78 then runs again.
func v78Verify(q migrate.Querier) bool {
	has, err := v73HasTable(q, v78Table)
	return err == nil && !has
}

// v78Down puts the table back empty, with its index, as v77 left it.
func v78Down(tx *sql.Tx) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS changeover_station_tasks (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    process_changeover_id INTEGER NOT NULL REFERENCES process_changeovers(id) ON DELETE CASCADE,
    operator_station_id   INTEGER NOT NULL REFERENCES operator_stations(id) ON DELETE CASCADE,
    state                 TEXT NOT NULL DEFAULT 'waiting',
    updated_at            TEXT NOT NULL DEFAULT (datetime('now')),
    UNIQUE(process_changeover_id, operator_station_id)
)`,
		`CREATE INDEX IF NOT EXISTS idx_cst_changeover_id ON changeover_station_tasks(process_changeover_id)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("put back %s: %w", v78Table, err)
		}
	}
	return nil
}
