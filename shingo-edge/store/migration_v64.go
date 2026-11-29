package store

import (
	"database/sql"
	"fmt"
	"strings"

	"shingo/protocol/migrate"
)

// Migration 64: deleted processes and stations are tombstoned, and the one-time
// orphan sweep (brief M, eighth answers, section 3; owner: "i just include the
// sweep now").
//
// THE COLUMNS. processes.deleted_at and operator_stations.deleted_at. The
// process door (processes.Delete) and the station door (stations.Delete) set
// them instead of deleting the row, and free what the row held that a live row
// may want (the process's UNIQUE name, its counter tag; the station's code and
// loader): the history that names a deleted process or station keeps a parent
// to read. List and ListByProcess leave tombstones out; Get reads them, as
// GetStyle reads a deleted style.
//
// THE SWEEP. The Edge runs SQLite with foreign keys off, so every parent
// deleted before this left its children (2026-11-29: SPR 1,585 foreign-key
// rows, HOP 113). The sweep runs once, in v64's transaction, in this order:
//
//  1. Config whose parent is gone, deleted: claims of a gone style no
//     changeover task names (the July runbook's R1, narrowed: R1 deleted
//     every one, and its R4/R5 then nulled the tasks' pointers, which is a
//     write to history), runtime rows of gone nodes (R2), runtime pointers to
//     gone claims (R3), and the routing and payload rows of gone processes.
//  2. A position's pointer to a gone station, cleared (its declared SET
//     NULL).
//  3. The live children of gone processes, retired as their own doors
//     retire them: styles (and their reporting points), their claims and the
//     claims of gone styles that changeover history names, nodes (and their
//     runtime rows), and stations.
//  4. A tombstone for every parent a kept row still names: claims (style from
//     the changeover that names them), process nodes and stations (process
//     from the changeover that names them, else one placeholder process),
//     styles, then processes. Each is inserted deleted or retired, never
//     live: the runbook's T2 inserted a process with no deleted_at, which
//     every list reads as live.
//
// HISTORY IS NOT WRITTEN: orders, order_history, process_changeovers,
// changeover_node_tasks, changeover_station_tasks, changeover_participants,
// hourly_counts, hourly_counts_local_legacy and counter_snapshots are kept on
// purpose (schema comments), and no statement here writes one. Lineside piles
// are not touched either: a pile at a node the sweep retires is a level Core
// mirrors, and a migration cannot send its 0 (the plants held none on
// 2026-11-29). Pinned by TestV64_TheSweepLeavesNoOrphanAndNoHistoryMoves.
//
// Its down step (`shingoedge migrate down 64`, v64Down) hard-deletes every
// tombstoned process and station, as the release before deleted them, and
// drops both columns (TestV64_DownLeavesWhatV63Runs). The sweep's deletes are
// not put back: they were rows no reader could reach.

// v64Columns is each table v64 adds deleted_at to.
var v64Columns = []string{"processes", "operator_stations"}

// v64ColumnNote is the column's comment, kept in the schema's text (SQLite
// keeps a block comment of ADD COLUMN): the history tables cannot carry one
// without a rebuild, so the tombstone column says it for them. No comma,
// quote, parenthesis or semicolon: shared/scripts/docgen reads the schema's
// DDL as SQL, and a block comment is not one of the comment forms it skips.
const v64ColumnNote = `/* Edge v64 tombstone: the delete sets it instead of removing the row
       because history names the row. History is kept on purpose: orders
       order_history process_changeovers changeover_node_tasks
       changeover_station_tasks changeover_participants hourly_counts
       hourly_counts_local_legacy and counter_snapshots. No config delete
       reaches them and the v64 sweep writes none. counter_snapshots keeps
       its own age retention. Lists leave a tombstone out and a read by id
       sees it. */`

// v64Placeholder names the one tombstone process a process node history names
// is put under when no changeover says whose it was.
const v64Placeholder = "(deleted process, unknown)"

func v64HasColumn(q migrate.Querier, table string) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = 'deleted_at'`, table).Scan(&n)
	return n > 0, err
}

func v64Up(tx *sql.Tx) error {
	for _, table := range v64Columns {
		has, err := v64HasColumn(tx, table)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE ` + table + ` ADD COLUMN deleted_at TEXT ` + v64ColumnNote); err != nil {
			return fmt.Errorf("add %s.deleted_at: %w", table, err)
		}
	}
	steps, err := v64Sweep(tx)
	if err != nil {
		return err
	}
	for _, s := range steps {
		if _, err := tx.Exec(s.q); err != nil {
			return fmt.Errorf("v64 sweep, %s: %w", s.name, err)
		}
	}
	return nil
}

// v64Step is one statement of the sweep, named for the error and the
// pre-listing.
type v64Step struct{ name, q string }

// v64Sweep is the sweep's statements in order. The tombstone steps read which
// rows name each parent from the schema's own foreign keys
// (pragma_foreign_key_list), so a reference this file does not spell out is
// still given its parent.
func v64Sweep(tx *sql.Tx) ([]v64Step, error) {
	named := map[string]string{}
	for _, parent := range []string{"style_node_claims", "process_nodes", "operator_stations", "styles", "processes"} {
		u, err := v64NamedBy(tx, parent)
		if err != nil {
			return nil, err
		}
		named[parent] = u
	}
	const goneProcess = `process_id NOT IN (SELECT id FROM processes)`
	// nodeProc and stationProc are the process a changeover that names the
	// node or station says it was of; NULL when none does.
	nodeProc := `COALESCE(
		(SELECT MIN(c.process_id) FROM changeover_node_tasks t
		   JOIN process_changeovers c ON c.id = t.process_changeover_id WHERE t.process_node_id = m.id),
		(SELECT MIN(c.process_id) FROM changeover_participants t
		   JOIN process_changeovers c ON c.id = t.process_changeover_id WHERE t.process_node_id = m.id))`
	stationProc := `(SELECT MIN(c.process_id) FROM changeover_station_tasks t
		   JOIN process_changeovers c ON c.id = t.process_changeover_id WHERE t.operator_station_id = m.id)`
	placeholder := `(SELECT id FROM processes WHERE name = '` + v64Placeholder + `')`
	return []v64Step{
		// 1. Config whose parent is gone.
		{"claims of a gone style no changeover task names", `DELETE FROM style_node_claims
			WHERE style_id NOT IN (SELECT id FROM styles)
			  AND id NOT IN (SELECT from_claim_id FROM changeover_node_tasks WHERE from_claim_id IS NOT NULL)
			  AND id NOT IN (SELECT to_claim_id FROM changeover_node_tasks WHERE to_claim_id IS NOT NULL)`},
		{"runtime rows of gone nodes", `DELETE FROM process_node_runtime_states
			WHERE process_node_id NOT IN (SELECT id FROM process_nodes)`},
		{"runtime pointers to gone claims", `UPDATE process_node_runtime_states SET active_claim_id = NULL
			WHERE active_claim_id IS NOT NULL AND active_claim_id NOT IN (SELECT id FROM style_node_claims)`},
		{"routing rows of gone processes", `DELETE FROM process_routing_nodes WHERE ` + goneProcess},
		{"payload rows of gone processes", `DELETE FROM process_payloads WHERE ` + goneProcess},
		// 2. A position's pointer to a gone station.
		{"positions' pointers to gone stations", `UPDATE process_nodes SET operator_station_id = NULL
			WHERE operator_station_id IS NOT NULL AND operator_station_id NOT IN (SELECT id FROM operator_stations)`},
		// 3. The live children of gone processes.
		{"claims of gone processes and gone styles", `UPDATE style_node_claims
			SET retired_at = datetime('now'), updated_at = datetime('now')
			WHERE retired_at IS NULL AND (style_id NOT IN (SELECT id FROM styles)
			   OR style_id IN (SELECT id FROM styles WHERE process_id IS NOT NULL AND ` + goneProcess + `))`},
		{"reporting points of styles of gone processes", `UPDATE reporting_points SET enabled = 0
			WHERE enabled = 1 AND style_id IN (SELECT id FROM styles WHERE process_id IS NOT NULL AND ` + goneProcess + `)`},
		{"styles of gone processes", `UPDATE styles SET deleted_at = datetime('now')
			WHERE deleted_at IS NULL AND process_id IS NOT NULL AND ` + goneProcess},
		{"runtime rows of live nodes of gone processes", `DELETE FROM process_node_runtime_states
			WHERE process_node_id IN (SELECT id FROM process_nodes WHERE deleted_at IS NULL AND ` + goneProcess + `)`},
		{"live nodes of gone processes", `UPDATE process_nodes SET deleted_at = datetime('now'), updated_at = datetime('now')
			WHERE deleted_at IS NULL AND ` + goneProcess},
		{"live stations of gone processes", `UPDATE operator_stations SET deleted_at = datetime('now'),
			updated_at = datetime('now'), enabled = 0, core_loader_key = '', code = code || '~deleted-' || id
			WHERE deleted_at IS NULL AND ` + goneProcess},
		// 4. Tombstones, each kind before the parents it names.
		{"tombstone claims", `INSERT INTO style_node_claims (id, style_id, core_node_name, role, swap_mode,
				retired_at, updated_at, called_by)
			SELECT m.id, MIN(m.style_id), '(deleted claim ' || m.id || ')', '', '', datetime('now'), datetime('now'),
				'edge v64 sweep'
			  FROM (SELECT t.from_claim_id AS id, COALESCE(c.from_style_id, c.to_style_id) AS style_id
			          FROM changeover_node_tasks t JOIN process_changeovers c ON c.id = t.process_changeover_id
			         WHERE t.from_claim_id IS NOT NULL
			        UNION ALL
			        SELECT t.to_claim_id, c.to_style_id
			          FROM changeover_node_tasks t JOIN process_changeovers c ON c.id = t.process_changeover_id
			         WHERE t.to_claim_id IS NOT NULL) m
			 WHERE m.id IN (` + named["style_node_claims"] + `)
			 GROUP BY m.id`},
		{"the placeholder process", `INSERT INTO processes (name, description, deleted_at)
			SELECT '` + v64Placeholder + `', 'tombstone: the process of a deleted node no changeover names', datetime('now')
			 WHERE NOT EXISTS (SELECT 1 FROM processes WHERE name = '` + v64Placeholder + `')
			   AND (EXISTS (SELECT 1 FROM (` + named["process_nodes"] + `) m WHERE ` + nodeProc + ` IS NULL)
			     OR EXISTS (SELECT 1 FROM (` + named["operator_stations"] + `) m WHERE ` + stationProc + ` IS NULL))`},
		{"tombstone process nodes", `INSERT INTO process_nodes (id, process_id, core_node_name, code, name, enabled,
				deleted_at, updated_at)
			SELECT m.id, COALESCE(` + nodeProc + `, ` + placeholder + `),
				'', 'deleted-' || m.id, '(deleted node ' || m.id || ')', 0, datetime('now'), datetime('now')
			  FROM (` + named["process_nodes"] + `) m`},
		{"tombstone stations", `INSERT INTO operator_stations (id, process_id, code, name, enabled, deleted_at, updated_at)
			SELECT m.id, COALESCE(` + stationProc + `, ` + placeholder + `),
				'deleted-' || m.id, '(deleted station ' || m.id || ')', 0, datetime('now'), datetime('now')
			  FROM (` + named["operator_stations"] + `) m`},
		{"tombstone styles", `INSERT INTO styles (id, process_id, name, description, deleted_at)
			SELECT m.id, NULL, '(deleted style ' || m.id || ')', 'tombstone inserted by Edge v64', datetime('now')
			  FROM (` + named["styles"] + `) m`},
		{"tombstone processes", `INSERT INTO processes (id, name, description, deleted_at)
			SELECT m.id, '(deleted process ' || m.id || ')', 'tombstone inserted by Edge v64', datetime('now')
			  FROM (` + named["processes"] + `) m`},
	}, nil
}

// v64NamedBy is a SELECT of every id of parent that a row of another table
// names through a declared foreign key and that parent does not hold, as the
// column m.id: the parents a tombstone is inserted for. Read when the sweep
// is built, so the UNION is of the references the schema declares then.
func v64NamedBy(tx *sql.Tx, parent string) (string, error) {
	rows, err := tx.Query(`SELECT m.name, f."from" FROM sqlite_master m, pragma_foreign_key_list(m.name) f
		WHERE m.type = 'table' AND f."table" = ? AND (f."to" = 'id' OR f."to" IS NULL) ORDER BY m.name, f."from"`, parent)
	if err != nil {
		return "", fmt.Errorf("read the references to %s: %w", parent, err)
	}
	defer rows.Close()
	var parts []string
	for rows.Next() {
		var child, col string
		if err := rows.Scan(&child, &col); err != nil {
			return "", err
		}
		parts = append(parts, fmt.Sprintf(`SELECT %q AS id FROM %q WHERE %q IS NOT NULL`, col, child, col))
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(parts) == 0 {
		return `SELECT NULL AS id WHERE 0`, nil
	}
	return `SELECT id FROM (` + strings.Join(parts, " UNION ") + `) WHERE id NOT IN (SELECT id FROM "` +
		parent + `")`, nil
}

// v64Verify holds while both tables have deleted_at.
func v64Verify(q migrate.Querier) bool {
	for _, table := range v64Columns {
		if has, err := v64HasColumn(q, table); err != nil || !has {
			return false
		}
	}
	return true
}

// v64Down hard-deletes every tombstoned process and station, as the release
// before this one deleted them, then drops both columns.
func v64Down(tx *sql.Tx) error {
	for _, table := range v64Columns {
		has, err := v64HasColumn(tx, table)
		if err != nil {
			return err
		}
		if !has {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM ` + table + ` WHERE deleted_at IS NOT NULL`); err != nil {
			return fmt.Errorf("delete the tombstoned %s: %w", table, err)
		}
		if _, err := tx.Exec(`ALTER TABLE ` + table + ` DROP COLUMN deleted_at`); err != nil {
			return fmt.Errorf("drop %s.deleted_at: %w", table, err)
		}
	}
	return nil
}
