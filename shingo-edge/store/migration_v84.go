package store

import (
	"database/sql"
	"fmt"

	"shingo/protocol/migrate"
)

// Migration 84: idx_station_log_act, the log's index of a person's acts and
// their answers (stationlog.KindAct, KindAnswer) by the act's uuid: what a start
// reads the acts that wait from, and what the purge asks before it takes an
// act's row. It moves no row, and its down step drops it.
// PIN: TestV84_IndexesTheActsAndMovesNoRow

// v84Index carries the two kinds frozen: it serves a read only while that read
// names the same list.
const v84Index = `CREATE INDEX IF NOT EXISTS idx_station_log_act
	ON station_log (json_extract(body, '$.act')) WHERE kind IN ('act', 'answer')`

func v84Up(tx *sql.Tx) error {
	if _, err := tx.Exec(v84Index); err != nil {
		return fmt.Errorf("create idx_station_log_act: %w", err)
	}
	return nil
}

func v84Verify(q migrate.Querier) bool {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_station_log_act'`).Scan(&n)
	return err == nil && n == 1
}

func v84Down(tx *sql.Tx) error {
	if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_station_log_act`); err != nil {
		return fmt.Errorf("drop idx_station_log_act: %w", err)
	}
	return nil
}
