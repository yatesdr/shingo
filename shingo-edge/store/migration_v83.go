package store

import (
	"database/sql"
	"fmt"
	"log"
	"strings"

	"shingo/protocol/migrate"
)

// Migration 83, in three parts, each of which reads what is there, so a second
// run finds nothing to do. The readings history goes: v71 copied an Edge's
// readings from before the log into an era below the live ones, for the
// shipper to send Core once, and an Edge 14 days on the log holds none. The
// rows still held are deleted (the log says how many), with the newest counted
// reading of a point that has not counted since, which named one, and the
// table of where the sending had got to. The columns nothing reads go
// (v83Unread). orders gains the delivery's facts (v83Delivery).
// PIN: TestV83_TheReadingsHistoryGoesWithItsStream, TestV83_AStationBornOnTheLogKeepsItsRows
// PIN: TestV83_TheUnreadColumnsGoAndEveryRowStays, TestV83_EveryOrderStaysWithNoDelivery

// v83Stream is the table of how far the readings history had been sent.
const v83Stream = "station_log_history_sent"

// v83Delivery is the column v83 adds: the Core node order.delivered says the
// order's bin rests at, "" when it named none, NULL until that message has
// come (store/orders.WriteDelivery). It starts NULL on every order: one whose
// message came before the column is as one whose has not.
// PIN: TestDelivery_TheFollowOnsRunOnceAcrossARestart
const v83Delivery = "delivered_dest"

// v83SyncedAt is the declaration the three synced_at columns had.
const v83SyncedAt = "synced_at TEXT NOT NULL DEFAULT (datetime('now'))"

// v83Unread is the columns v83 drops, each with the declaration its down step
// puts it back by: written or left at their default, and read by nothing. The
// archive's six are columns style_node_claims itself no longer has.
// orders.external_ref, which this build does not read either, stays:
// RetiredChainRelease, which a refused start sends a person to, reads it with
// every order.
// PIN: TestTheRefusalsRemedy
var v83Unread = []struct{ table, name, decl string }{
	{"process_groups", "sort_order", "sort_order INTEGER NOT NULL DEFAULT 0"},
	{"scene_geometry_meta", "synced_at", v83SyncedAt},
	{"sourcing_state", "synced_at", v83SyncedAt},
	{"core_loaders", "synced_at", v83SyncedAt},
	{ClaimQuarantineTable, "release_node", "release_node TEXT"},
	{ClaimQuarantineTable, "inbound_source_node", "inbound_source_node TEXT"},
	{ClaimQuarantineTable, "inbound_source_node_group", "inbound_source_node_group TEXT"},
	{ClaimQuarantineTable, "outbound_source_node", "outbound_source_node TEXT"},
	{ClaimQuarantineTable, "outbound_source_node_group", "outbound_source_node_group TEXT"},
	{ClaimQuarantineTable, "outbound_source", "outbound_source TEXT"},
}

// v83HasColumn reports whether table has the column.
func v83HasColumn(q migrate.Querier, table, column string) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n)
	return n > 0, err
}

func v83Up(tx *sql.Tx) error {
	res, err := tx.Exec(`DELETE FROM station_log WHERE era < 1`)
	if err != nil {
		return fmt.Errorf("delete the readings history: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete the readings history: %w", err)
	}
	log.Printf("store: v83 deletes %d row(s) of the readings history", n)
	// v85 drops the points' table: a second run of this one finds none.
	if points, err := v73HasTable(tx, "reporting_points"); err != nil {
		return fmt.Errorf("find reporting_points: %w", err)
	} else if points {
		if _, err := tx.Exec(`UPDATE reporting_points SET last_counted_era = NULL, last_counted_id = NULL
			WHERE last_counted_era < 1`); err != nil {
			return fmt.Errorf("clear the points' readings in the history: %w", err)
		}
	}
	if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + v83Stream); err != nil {
		return fmt.Errorf("drop %s: %w", v83Stream, err)
	}
	for _, c := range v83Unread {
		has, err := v83HasColumn(tx, c.table, c.name)
		if err != nil {
			return fmt.Errorf("find %s.%s: %w", c.table, c.name, err)
		}
		if !has {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE ` + c.table + ` DROP COLUMN ` + c.name); err != nil {
			return fmt.Errorf("drop %s.%s: %w", c.table, c.name, err)
		}
	}
	if has, err := v83HasColumn(tx, "orders", v83Delivery); err != nil || has {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN ` + v83Delivery + ` TEXT`); err != nil {
		return fmt.Errorf("add orders.%s: %w", v83Delivery, err)
	}
	return nil
}

// v83Verify holds while the log has no row below its first era
// (stationlog.FirstEra), so its readers and writers need no guard against one,
// the stream's table and the unread columns are gone, and orders has the
// delivery's column. The first read is a seek on the primary key.
func v83Verify(q migrate.Querier) bool {
	var history bool
	if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM station_log WHERE era < 1)`).Scan(&history); err != nil || history {
		return false
	}
	if has, err := v73HasTable(q, v83Stream); err != nil || has {
		return false
	}
	for _, c := range v83Unread {
		if has, err := v83HasColumn(q, c.table, c.name); err != nil || has {
			return false
		}
	}
	has, err := v83HasColumn(q, "orders", v83Delivery)
	return err == nil && has
}

// v83Down puts the stream's table back empty, which the release before reads
// as no history to send, and the unread columns at their defaults, and takes
// the delivery's column off. What each held is gone.
func v83Down(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS station_log_history_sent (
		id      INTEGER PRIMARY KEY CHECK (id = 1),
		through INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("put back %s: %w", v83Stream, err)
	}
	for _, c := range v83Unread {
		has, err := v83HasColumn(tx, c.table, c.name)
		if err != nil {
			return fmt.Errorf("find %s.%s: %w", c.table, c.name, err)
		}
		if has {
			continue
		}
		if err := v83PutBack(tx, c.table, c.decl); err != nil {
			return fmt.Errorf("put back %s.%s: %w", c.table, c.name, err)
		}
	}
	if has, err := v83HasColumn(tx, "orders", v83Delivery); err != nil || !has {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE orders DROP COLUMN ` + v83Delivery); err != nil {
		return fmt.Errorf("drop orders.%s: %w", v83Delivery, err)
	}
	return nil
}

// v83PutBack adds a column by its declaration. SQLite adds none whose default
// is an expression, so a synced_at is written into the table's stored text,
// before its first column, and the table rebuilt by that (rebuildTable).
func v83PutBack(tx *sql.Tx, table, decl string) error {
	if decl != v83SyncedAt {
		_, err := tx.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + decl)
		return err
	}
	var text string
	if err := tx.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&text); err != nil {
		return err
	}
	return rebuildTable(tx, table, strings.Replace(text, "(", "(\n    "+decl+",", 1))
}
