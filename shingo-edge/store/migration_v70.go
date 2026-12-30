package store

import (
	"database/sql"
	"fmt"

	"shingo/protocol/migrate"
)

// Migration 70: the closed cart's home moves from
// process_node_runtime_states.closed_bin_id to the log: the "after" of a
// seat's latest cart row, indexed by idx_station_log_seat_cart (v86 puts it back
// on the seat's row). Up writes a RELEASE row (close, rule 0, count 0:
// the count it shipped is not in the seat) for each seat closed that the log
// does not show closed, starts the told stamp of each closed-only seat at 0
// where it has none, then drops the column. Down (v70Down) adds the column
// back set from the log and drops the index; the rows stay.
// PIN: TestV70_UpDownUpKeepsEverySeatsClosedCart

// v70CartKinds is stationlog.cartKindsSQL, frozen: the index serves the
// store's read of a seat's cart rows (stationlog.SeatPartsSinceAct) only while the
// two lists are the same.
const v70CartKinds = `'release', 'bind', 'leave', 'count', 'seat_created', 'seat_deleted'`

// v70Index is the log's index of its cart rows by seat.
const v70Index = `CREATE INDEX IF NOT EXISTS idx_station_log_seat_cart
	ON station_log (json_extract(body, '$.seat'), era, id) WHERE kind IN (` + v70CartKinds + `)`

// v70LogClosed is the cart the log shows seat s (a runtime row) holding
// closed, NULL for none: the after of the seat's latest cart row.
const v70LogClosed = `(SELECT CASE WHEN json_extract(l.body, '$.after.closed') THEN json_extract(l.body, '$.after.cart') END
	FROM station_log l
	WHERE l.kind IN (` + v70CartKinds + `) AND json_extract(l.body, '$.seat') = +s.process_node_id
	ORDER BY l.era DESC, l.id DESC LIMIT 1)`

// releasesOf writes the RELEASE row of each seat closed now (column, its closed cart)
// that the log does not show closed, in the log's newest era after its highest id, by
// seat. v70's up step and v86's down step.
func releasesOf(column string) string {
	return `INSERT INTO station_log (era, id, kind, body)
	SELECT h.era, h.top + ROW_NUMBER() OVER (ORDER BY s.process_node_id), 'release', json_object(
		'seat', s.process_node_id, 'node', COALESCE(n.core_node_name, ''), 'cart', s.` + column + `,
		'gen', s.active_bin_epoch, 'count', 0, 'rule', 0, 'close', json('true'),
		'after', json_object('cart', s.` + column + `, 'closed', json('true'), 'count', s.remaining_uop_cached,
			'held', s.pending_uop_delta, 'held_part', s.pending_uop_payload,
			'stopped', json(CASE WHEN s.hold_stopped THEN 'true' ELSE 'false' END), 'told', s.told_seq))
	  FROM process_node_runtime_states s
	  LEFT JOIN process_nodes n ON n.id = s.process_node_id
	  JOIN (SELECT e.era, COALESCE((SELECT MAX(id) FROM station_log WHERE era = e.era), 0) AS top
	          FROM (SELECT COALESCE(MAX(era), 1) AS era FROM station_log) e) h
	 WHERE s.active_bin_id IS NULL AND s.` + column + ` IS NOT NULL
	   AND ` + v70LogClosed + ` IS NOT s.` + column
}

func v70HasIndex(q migrate.Querier) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_station_log_seat_cart'`).Scan(&n)
	return n > 0, err
}

func v70Up(tx *sql.Tx) error {
	if _, err := tx.Exec(v70Index); err != nil {
		return fmt.Errorf("create idx_station_log_seat_cart: %w", err)
	}
	has, err := v67HasColumn(tx)
	if err != nil || !has {
		return err
	}
	if _, err := tx.Exec(`UPDATE process_node_runtime_states SET told_seq = 0
		WHERE told_seq IS NULL AND active_bin_id IS NULL AND closed_bin_id IS NOT NULL`); err != nil {
		return fmt.Errorf("start the closed seats' told stamps: %w", err)
	}
	if _, err := tx.Exec(releasesOf("closed_bin_id")); err != nil {
		return fmt.Errorf("write the closed seats' RELEASE rows: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE process_node_runtime_states DROP COLUMN closed_bin_id`); err != nil {
		return fmt.Errorf("drop process_node_runtime_states.closed_bin_id: %w", err)
	}
	return nil
}

// v70Verify holds while the column is gone and the index is there.
func v70Verify(q migrate.Querier) bool {
	has, err := v67HasColumn(q)
	if err != nil || has {
		return false
	}
	idx, err := v70HasIndex(q)
	return err == nil && idx
}

// v70Down adds the column back, set for each seat holding no cart open to the
// cart the log shows it holding closed, and drops the index. The rows stay,
// and up again writes none for a seat they show closed.
func v70Down(tx *sql.Tx) error {
	has, err := v67HasColumn(tx)
	if err != nil {
		return err
	}
	if !has {
		if _, err := tx.Exec(`ALTER TABLE process_node_runtime_states ADD COLUMN closed_bin_id INTEGER`); err != nil {
			return fmt.Errorf("add process_node_runtime_states.closed_bin_id: %w", err)
		}
		if _, err := tx.Exec(`UPDATE process_node_runtime_states AS s SET closed_bin_id = ` + v70LogClosed + `
			WHERE s.active_bin_id IS NULL`); err != nil {
			return fmt.Errorf("set process_node_runtime_states.closed_bin_id from the log: %w", err)
		}
	}
	if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_station_log_seat_cart`); err != nil {
		return fmt.Errorf("drop idx_station_log_seat_cart: %w", err)
	}
	return nil
}
