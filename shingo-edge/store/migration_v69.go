package store

import (
	"database/sql"
	"fmt"

	"shingo/protocol/migrate"
)

// Migration 69: station_log, the Edge's log (store/stationlog): one row per
// counted read and per change to a seat, keyed by era and a dense id within
// the era, its kind and its body (the row's JSON). A table without rowid: the
// key is the table, so a row costs no second index. Up writes no row. Its down
// step (v69Down) drops the table and the rows with it: the release before
// writes and reads no log.
// PIN: TestV69_TheLogStartsEmptyAndGoesWithItsDownStep

// v69HasTable reports whether station_log is there.
func v69HasTable(q migrate.Querier) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'station_log'`).Scan(&n)
	return n > 0, err
}

func v69Up(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS station_log (
		era  INTEGER NOT NULL,
		id   INTEGER NOT NULL,
		kind TEXT NOT NULL,
		body TEXT NOT NULL,
		PRIMARY KEY (era, id)
	) WITHOUT ROWID`); err != nil {
		return fmt.Errorf("create station_log: %w", err)
	}
	return nil
}

// v69Verify holds while station_log is there.
func v69Verify(q migrate.Querier) bool {
	has, err := v69HasTable(q)
	return err == nil && has
}

// v69Down drops station_log.
func v69Down(tx *sql.Tx) error {
	if _, err := tx.Exec(`DROP TABLE IF EXISTS station_log`); err != nil {
		return fmt.Errorf("drop station_log: %w", err)
	}
	return nil
}
