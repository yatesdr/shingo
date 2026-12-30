package store

import (
	"database/sql"
	"fmt"
	"log"

	"shingo/protocol/migrate"
)

// Migration 85: one table of counters. A process's production counter was a
// reporting_points row (its readings, a copy of the running style and of the
// process's switch) and two columns of the process (its PLC and tag), kept in
// step by code; a station counter was one line_counters row. Both are
// line_counters rows now, a production counter's with a point: the number
// reporting_points gave it, which the station's log and Core know it by. The
// two kinds' numbers collide, so none is given again: point and id stay two
// columns, and the table's sequence starts above both tables'. The running
// style and the switch are read off the process.
// PIN: TestV85_EveryCounterKeepsItsNumberAndItsReadings, TestV85_ANewCounterTakesNoOldNumber
// PIN: TestV85_AFileThatWasNotInStep, TestV85_TheCountersOutlastTheOldTables

// v85LineCountersDDL is line_counters as v85 leaves it. A tag is one counter's
// of its kind; a blank one is a process that names its PLC alone.
const v85LineCountersDDL = `CREATE TABLE line_counters (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    process_id      INTEGER NOT NULL,
    label           TEXT    NOT NULL DEFAULT '',
    plc_name        TEXT    NOT NULL,
    tag_name        TEXT    NOT NULL,
    last_count      INTEGER NOT NULL DEFAULT 0,
    last_poll_at    TEXT,
    warlink_managed INTEGER NOT NULL DEFAULT 0,
    tag_name_2      TEXT    NOT NULL DEFAULT '',
    last_count_2    INTEGER NOT NULL DEFAULT 0,
    last_poll_at_2  TEXT,
    warlink_managed_2 INTEGER NOT NULL DEFAULT 0,
    deepest_run_out INTEGER NOT NULL DEFAULT 0,
    -- point: the number the station's log knows a production counter by; NULL
    -- for a station counter, which the log knows by its id. The three columns
    -- after it are a production counter's: the last read that counted a part,
    -- and the log key of its newest counted reading.
    point            INTEGER,
    last_part_at     TEXT,
    last_counted_era INTEGER,
    last_counted_id  INTEGER
)`

var v85Indexes = []struct{ name, on string }{
	{"idx_line_counters_tag", `line_counters(plc_name, tag_name, point IS NULL) WHERE tag_name <> ''`},
	{"idx_line_counters_point", `line_counters(point)`},
	{"idx_line_counters_production", `line_counters(process_id) WHERE point IS NOT NULL`},
}

// v85PointsDDL and v85StationsDDL are the two tables as v85's down step puts
// them back.
const (
	v85PointsDDL = `CREATE TABLE reporting_points (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    style_id        INTEGER NOT NULL REFERENCES styles(id) ON DELETE CASCADE,
    plc_name        TEXT NOT NULL,
    tag_name        TEXT NOT NULL,
    last_count      INTEGER NOT NULL DEFAULT 0,
    last_poll_at    TEXT,
    last_part_at    TEXT,
    enabled         INTEGER NOT NULL DEFAULT 1,
    warlink_managed INTEGER NOT NULL DEFAULT 0,
    last_counted_era INTEGER,
    last_counted_id  INTEGER,
    UNIQUE(plc_name, tag_name)
)`
	v85StationsDDL = `CREATE TABLE line_counters (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    process_id      INTEGER NOT NULL,
    label           TEXT    NOT NULL DEFAULT '',
    plc_name        TEXT    NOT NULL,
    tag_name        TEXT    NOT NULL,
    last_count      INTEGER NOT NULL DEFAULT 0,
    last_poll_at    TEXT,
    warlink_managed INTEGER NOT NULL DEFAULT 0,
    tag_name_2      TEXT    NOT NULL DEFAULT '',
    last_count_2    INTEGER NOT NULL DEFAULT 0,
    last_poll_at_2  TEXT,
    warlink_managed_2 INTEGER NOT NULL DEFAULT 0,
    deepest_run_out INTEGER NOT NULL DEFAULT 0,
    UNIQUE (plc_name, tag_name)
)`
)

// v85Old is where a file before v85 keeps a process's counter.
var v85Old = []string{"counter_plc_name", "counter_tag_name"}

// v85Up reads what is there, so it runs again on a file the release a refused
// start sends a person to (RetiredChainRelease) has started: that one puts the
// old table and columns back empty, and the counters stand.
func v85Up(tx *sql.Tx) error {
	merged, err := v83HasColumn(tx, "line_counters", "point")
	if err != nil {
		return fmt.Errorf("find line_counters.point: %w", err)
	}
	if !merged {
		if err := rebuildTable(tx, "line_counters", v85LineCountersDDL); err != nil {
			return err
		}
	}
	for _, ix := range v85Indexes {
		if _, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS ` + ix.name + ` ON ` + ix.on); err != nil {
			return fmt.Errorf("index %s: %w", ix.name, err)
		}
	}
	has, err := v73HasTable(tx, "reporting_points")
	if err != nil {
		return fmt.Errorf("find reporting_points: %w", err)
	}
	named, err := v83HasColumn(tx, "processes", v85Old[0])
	if err != nil {
		return fmt.Errorf("find processes.%s: %w", v85Old[0], err)
	}
	if has && named {
		if err := v85Numbers(tx, "line_counters"); err != nil {
			return err
		}
		if err := v85Production(tx, merged); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DROP TABLE IF EXISTS reporting_points`); err != nil {
		return fmt.Errorf("drop reporting_points: %w", err)
	}
	for _, column := range v85Old {
		if has, err := v83HasColumn(tx, "processes", column); err != nil {
			return fmt.Errorf("find processes.%s: %w", column, err)
		} else if !has {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE processes DROP COLUMN ` + column); err != nil {
			return fmt.Errorf("drop processes.%s: %w", column, err)
		}
	}
	return nil
}

// v85Numbers starts each table's sequence at the highest number either table
// has given out.
func v85Numbers(tx *sql.Tx, tables ...string) error {
	var high int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM sqlite_sequence
		WHERE name IN ('line_counters', 'reporting_points')`).Scan(&high); err != nil {
		return fmt.Errorf("read the counters' sequences: %w", err)
	}
	for _, table := range tables {
		if _, err := tx.Exec(`DELETE FROM sqlite_sequence WHERE name = ?`, table); err != nil {
			return fmt.Errorf("carry %s's sequence: %w", table, err)
		}
		if _, err := tx.Exec(`INSERT INTO sqlite_sequence (name, seq) VALUES (?, ?)`, table, high); err != nil {
			return fmt.Errorf("carry %s's sequence: %w", table, err)
		}
	}
	return nil
}

// v85Counter is a live process's counter as a file before v85 has it: the PLC
// and tag it names, and the point on them, if any.
type v85Counter struct {
	process               int64
	plc, tag              string
	point                 sql.NullInt64
	count                 int64
	polled, part          sql.NullString
	managed               int64
	own, read             bool // the point is the process's; its reading stands
	countedEra, countedID sql.NullInt64
}

// v85Production writes a row for each live process that names a counter and
// has none in line_counters, under its point's number. A point the poll did
// not read though its process counts is unread; one on no style is the down
// step's, for a process with none running, and its reading stands. Of two
// processes on one tag, the one whose style the point is on has it, and the
// other keeps its PLC. A file that already holds counters (merged) made its
// points since, numbered from 1 again: they take new numbers.
func v85Production(tx *sql.Tx, merged bool) error {
	rows, err := tx.Query(`SELECT p.id, p.counter_plc_name, p.counter_tag_name, rp.id, COALESCE(rp.last_count, 0), rp.last_poll_at,
			rp.last_part_at, COALESCE(rp.warlink_managed, 0), st.id IS NOT NULL OR rp.style_id IS 0,
			(st.id IS NOT NULL OR rp.style_id IS 0) AND (rp.enabled = 1 OR p.counter_enabled = 0), rp.last_counted_era, rp.last_counted_id
		  FROM processes p
		  LEFT JOIN reporting_points rp ON rp.plc_name = p.counter_plc_name AND rp.tag_name = p.counter_tag_name
		  LEFT JOIN styles st ON st.id = rp.style_id AND st.process_id = p.id
		 WHERE p.deleted_at IS NULL AND (p.counter_plc_name <> '' OR p.counter_tag_name <> '')
		   AND NOT EXISTS (SELECT 1 FROM line_counters c WHERE c.process_id = p.id AND c.point IS NOT NULL)
		 ORDER BY st.id IS NULL, p.id`)
	if err != nil {
		return fmt.Errorf("read the processes' counters: %w", err)
	}
	defer rows.Close()
	var all []v85Counter
	for rows.Next() {
		var c v85Counter
		if err := rows.Scan(&c.process, &c.plc, &c.tag, &c.point, &c.count, &c.polled, &c.part, &c.managed, &c.own, &c.read,
			&c.countedEra, &c.countedID); err != nil {
			return fmt.Errorf("read the processes' counters: %w", err)
		}
		all = append(all, c)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the processes' counters: %w", err)
	}
	for _, c := range all {
		if err := v85Write(tx, c, merged); err != nil {
			return fmt.Errorf("process %d's counter %s/%s: %w", c.process, c.plc, c.tag, err)
		}
	}
	stray, err := txStrings(tx, `SELECT id || ' (' || plc_name || '/' || tag_name || ')' FROM reporting_points rp
		WHERE NOT EXISTS (SELECT 1 FROM line_counters c WHERE c.point IS NOT NULL AND c.plc_name = rp.plc_name AND c.tag_name = rp.tag_name)
		ORDER BY id`)
	if err != nil {
		return fmt.Errorf("read the points no process counts on: %w", err)
	}
	for _, s := range stray {
		log.Printf("store: v85 drops reporting point %s: no process counts on it", s)
	}
	return nil
}

// v85Write writes one process's counter (v85Production).
func v85Write(tx *sql.Tx, c v85Counter, merged bool) error {
	if c.tag != "" {
		var other sql.NullInt64
		if err := tx.QueryRow(`SELECT MIN(process_id) FROM line_counters WHERE point IS NOT NULL AND plc_name = ? AND tag_name = ?`,
			c.plc, c.tag).Scan(&other); err != nil {
			return err
		}
		if other.Valid {
			log.Printf("store: v85 leaves process %d with no counter tag: process %d counts on %s/%s", c.process, other.Int64, c.plc, c.tag)
			c = v85Counter{process: c.process, plc: c.plc}
		}
	}
	if merged {
		c.point = sql.NullInt64{}
	}
	if !c.read {
		c.count, c.polled = 0, sql.NullString{}
	}
	if !c.own {
		c.countedEra, c.countedID = sql.NullInt64{}, sql.NullInt64{}
	}
	_, err := tx.Exec(`INSERT INTO line_counters (process_id, point, plc_name, tag_name, last_count, last_poll_at, last_part_at,
			warlink_managed, last_counted_era, last_counted_id)
		VALUES (?1, COALESCE(?2, (SELECT seq + 1 FROM sqlite_sequence WHERE name = 'line_counters')), ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10)`,
		c.process, c.point, c.plc, c.tag, c.count, c.polled, c.part, c.managed, c.countedEra, c.countedID)
	return err
}

// v85Verify holds while the counters are in one table, and the old one and the
// process's columns are gone.
func v85Verify(q migrate.Querier) bool {
	if has, err := v83HasColumn(q, "line_counters", "point"); err != nil || !has {
		return false
	}
	if has, err := v73HasTable(q, "reporting_points"); err != nil || has {
		return false
	}
	for _, column := range v85Old {
		if has, err := v83HasColumn(q, "processes", column); err != nil || has {
			return false
		}
	}
	return true
}

// v85Down gives each production counter back as a point under its number, on
// its process's running style (0 for none: the release before polls no such
// point, and moves it to the style the process is given) and as its switch
// says. One that names no tag is its process's PLC alone.
func v85Down(tx *sql.Tx) error {
	has, err := v83HasColumn(tx, "line_counters", "point")
	if err != nil || !has {
		return err
	}
	for _, s := range []struct{ what, q string }{
		{"the points' table", v85PointsDDL},
		{"the process's PLC", `ALTER TABLE processes ADD COLUMN counter_plc_name TEXT NOT NULL DEFAULT ''`},
		{"the process's tag", `ALTER TABLE processes ADD COLUMN counter_tag_name TEXT NOT NULL DEFAULT ''`},
		{"the processes' names", `UPDATE processes SET counter_plc_name = c.plc_name, counter_tag_name = c.tag_name
			FROM line_counters c WHERE c.process_id = processes.id AND c.point IS NOT NULL`},
		{"the points", `INSERT INTO reporting_points (id, style_id, plc_name, tag_name, last_count, last_poll_at, last_part_at, enabled,
				warlink_managed, last_counted_era, last_counted_id)
			SELECT c.point, COALESCE(p.active_style_id, 0), c.plc_name, c.tag_name, c.last_count, c.last_poll_at, c.last_part_at,
				p.counter_enabled, c.warlink_managed, c.last_counted_era, c.last_counted_id
			  FROM line_counters c JOIN processes p ON p.id = c.process_id
			 WHERE c.point IS NOT NULL AND c.tag_name <> '' ORDER BY c.point`},
		{"the production counters' rows", `DELETE FROM line_counters WHERE point IS NOT NULL`},
	} {
		if _, err := tx.Exec(s.q); err != nil {
			return fmt.Errorf("v85 down, %s: %w", s.what, err)
		}
	}
	for _, ix := range v85Indexes {
		if _, err := tx.Exec(`DROP INDEX IF EXISTS ` + ix.name); err != nil {
			return fmt.Errorf("drop %s: %w", ix.name, err)
		}
	}
	for _, column := range []string{"point", "last_part_at", "last_counted_era", "last_counted_id"} {
		if _, err := tx.Exec(`ALTER TABLE line_counters DROP COLUMN ` + column); err != nil {
			return fmt.Errorf("drop line_counters.%s: %w", column, err)
		}
	}
	if err := rebuildTable(tx, "line_counters", v85StationsDDL); err != nil {
		return err
	}
	return v85Numbers(tx, "line_counters", "reporting_points")
}
