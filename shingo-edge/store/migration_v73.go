package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"shingo/protocol/migrate"
)

// Migration 73: the old stream's tables go, after the cutover (v72) stopped
// their writers: counter_snapshots (copied into the readings history by v71),
// production_tick_cursor and catid_holds (dropped into the log by v72), with
// their indexes. It rebuilds process_node_runtime_states without
// released_bin_id, released_count, released_at and released_empty, which
// nothing reads since the flip: a copy, not DROP COLUMN, so the stored CREATE
// text is this file's (told_seq in it), every row and the AUTOINCREMENT
// sequence kept. Its down step (v73Down) puts the three tables back empty and
// the four columns at their defaults: what they held is gone, as the drop
// intends, and v72's down step then reopens no hold.
// PIN: TestV73_TheOldStreamsTablesGoAndEverySeatKeepsItsRow
// PIN: TestV73_TheDownStepPutsTheShapeBack, TestV73_ARunAfterTheTablesCameBackDropsThemAgain

// v73Tables are the tables v73 drops, each with the index it carries.
var v73Tables = []struct{ table, index string }{
	{"counter_snapshots", "idx_counter_snapshots_anomaly"},
	{"production_tick_cursor", ""},
	{"catid_holds", "idx_catid_holds_open"},
}

// runtimeColumn is a seat column a migration drops, with the declaration its
// down step adds it back by.
type runtimeColumn struct{ name, decl string }

// v73Columns are the seat columns v73 drops.
var v73Columns = []runtimeColumn{
	{"released_bin_id", "released_bin_id INTEGER"},
	{"released_count", "released_count INTEGER NOT NULL DEFAULT 0"},
	{"released_at", "released_at TEXT"},
	{"released_empty", "released_empty INTEGER NOT NULL DEFAULT 0"},
}

// v73RuntimeColumns is every column of process_node_runtime_states v73
// leaves, in v73RuntimeDDL's order: the rows are copied by these names.
var v73RuntimeColumns = []string{
	"id", "process_node_id", "active_claim_id", "active_bin_id", "active_bin_epoch",
	"last_bin_id", "last_bin_epoch", "adj_bin_id", "adj_bin_epoch", "adj_as_of_seq",
	"lineside_payload_code", "lineside_payload_known", "lineside_source", "lineside_at",
	"remaining_uop_cached", "pending_uop_delta", "active_order_id", "staged_order_id",
	"active_pull", "updated_at", "keep_staged_resumed_at", "pending_uop_payload",
	"placed_seq", "hold_stopped", "reorder_hold", "reorder_hold_at", "reorder_hold_note",
	"reorder_go_at", "told_seq",
}

// v73RuntimeDDL is process_node_runtime_states as v73 leaves it.
const v73RuntimeDDL = `CREATE TABLE process_node_runtime_states (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    process_node_id    INTEGER NOT NULL UNIQUE REFERENCES process_nodes(id) ON DELETE CASCADE,
    -- active_claim_id NAMES A STYLE'S CLAIM, NOT A CARRIER, and the name is
    -- the trap. It answers "which style-claim is this node running" —
    -- configuration and intent — and eighteen paths write it, most of them
    -- from the process's active style. It is not "the claim the bin standing
    -- here was stocked for": a changeover moves it while a carrier stays put,
    -- and reading it for identity is the defect class this table's
    -- lineside_* columns exist to end. What is standing here is
    -- lineside_payload_code below.
    --
    -- The surviving readers all want the configuration answer: the changeover
    -- readiness check, the switch-node skip arm, the release-time capacity
    -- reset, the cancel re-bind, and the clear-shaped writes that thread it
    -- back unchanged. The claim advance at applyChangeoverRelease /
    -- applyStagedDelivery is what keeps that answer current during a
    -- changeover.
    --
    -- ON DELETE SET NULL, so a deleted claim leaves the pointer NULL rather
    -- than dangling, and every reader here treats NULL as "no opinion" and
    -- fails open. That is the designed degradation and it is also why a
    -- config edit can silently widen behaviour. A reader that must not fail
    -- open should ask the running style through ResolveNodeClaim instead of
    -- dereferencing this.
    active_claim_id    INTEGER REFERENCES style_node_claims(id) ON DELETE SET NULL,
    active_bin_id      INTEGER,
    -- active_bin_epoch is the generation of the bin bound here: Core's
    -- bins.delta_epoch as Core last stated it to this seat. A statement that
    -- binds a bin writes it by processes epochAssignOnBind (the same bin only
    -- moves forward, another bin binds at its own); one that writes the bound
    -- bin's count and leaves the pointer moves it forward by
    -- epochAssignForBoundBin; Core's BinEpochRefresh and the seat repair's
    -- compare move it alone (processes.RefreshEpoch). The record-count fence
    -- compares it, and the seat's log rows carry it as gen. Survives a
    -- restart.
    active_bin_epoch   INTEGER NOT NULL DEFAULT 0,
    -- last_bin_id / last_bin_epoch are the bin that last left this slot and
    -- the stamp it left with, written by every statement that moves
    -- active_bin_id. An empty slot's active_bin_epoch belongs to no bound bin;
    -- these say whose it was, so a late correction for a carrier that has
    -- left cannot rebind it under an ended generation.
    last_bin_id        INTEGER,
    last_bin_epoch     INTEGER NOT NULL DEFAULT 0,
    -- adj_bin_id / adj_bin_epoch / adj_as_of_seq are the carrier, generation
    -- and AsOfSeq of the last fenced count this slot took (the record-count
    -- fence). A count for the same carrier and generation taken earlier in
    -- the station's stream, delivered later, is refused.
    adj_bin_id         INTEGER,
    adj_bin_epoch      INTEGER NOT NULL DEFAULT 0,
    adj_as_of_seq      INTEGER NOT NULL DEFAULT 0,
    -- lineside_payload_code is what the carrier standing here actually is,
    -- as opposed to what this node's style says should be here. Core sends
    -- it on OrderDelivered, off the same bin row it already reads for the
    -- count and the epoch; this side has no bins table and cannot look it
    -- up.
    lineside_payload_code TEXT NOT NULL DEFAULT '',
    -- lineside_payload_known is the difference between "this carrier is
    -- empty" and "nobody could tell me what this carrier is". Both spell
    -- themselves '' in the column above, and every reader that had to guess
    -- guessed the same way: fall back to the claim, i.e. to the requested
    -- identity, which is the read this column pair exists to end. Ask this
    -- flag, not the emptiness of the string.
    lineside_payload_known INTEGER NOT NULL DEFAULT 0,
    -- lineside_source names who asserted the identity: a delivery envelope,
    -- a person at the window, or the departure that took it away. Not a
    -- ranking -- an automatic source is not more trustworthy than a person
    -- here -- it is so a later reader can tell which question was answered.
    lineside_source TEXT NOT NULL DEFAULT '',
    -- lineside_at is when the identity was established. updated_at cannot
    -- answer it: every count tick moves updated_at, so a payload recorded
    -- once and ticked for an hour reads as an hour old by that clock and is
    -- not. The identity's staleness is a different question from the
    -- count's.
    lineside_at TEXT NOT NULL DEFAULT '',
    remaining_uop_cached INTEGER NOT NULL DEFAULT 0,
    -- pending_uop_delta holds tick counts that arrived while no bin was
    -- bound (the pickup->delivery gap); the next tick with a bound bin of
    -- the held part (pending_uop_payload) applies current+pending and resets
    -- it. Durable across restart.
    pending_uop_delta  INTEGER NOT NULL DEFAULT 0,
    active_order_id    INTEGER REFERENCES orders(id) ON DELETE SET NULL,
    staged_order_id    INTEGER REFERENCES orders(id) ON DELETE SET NULL,
    active_pull        INTEGER NOT NULL DEFAULT 1,
    updated_at         TEXT NOT NULL DEFAULT (datetime('now')),
    -- keep_staged_resumed_at is when an operator last resumed this line's
    -- keep-staged keeper from the board after a cancel paused it ('' = never).
    -- Its own column because the claim's updated_at is the setup card's "flow
    -- saved" date, and a resume is not a change to the flow.
    keep_staged_resumed_at TEXT NOT NULL DEFAULT '',
    -- pending_uop_payload is the part of the ticks held in pending_uop_delta,
    -- written by the hold's own statement and cleared with it. The hold
    -- replays only onto a bound carrier of that part; a different part's
    -- carrier takes none. '' is a hold from before the column, which replays
    -- as it always did.
    pending_uop_payload TEXT NOT NULL DEFAULT '',
    -- placed_seq: the placement stamp of the landing this seat last bound
    -- (Core's bin_placement_seq). The landing's bind refuses one not newer,
    -- so a redelivered or overtaken landing binds nothing. Kept by every
    -- leave; a person's bind leaves it as it is. NULL until the first
    -- landing.
    placed_seq INTEGER,
    -- hold_stopped: a produce seat's pile would have passed one pack and was
    -- thrown away whole; the seat sets nothing aside until another cart binds
    -- here or a person enters a count (a Core lifecycle message never clears
    -- it).
    hold_stopped INTEGER NOT NULL DEFAULT 0,
    -- reorder_hold: the position's auto-reorder hold ('' none, 'paused',
    -- 'off', 'person_off'), ranked in that order; the one write
    -- (HoldReorder) never sets a kind below the one held. The demand sweep
    -- does not ask while it holds (domain.AutoReorderHeld).
    reorder_hold TEXT NOT NULL DEFAULT '',
    -- reorder_hold_at: when the hold was set, the engine's clock ('' when
    -- never). A pause ends ten minutes after it.
    reorder_hold_at TEXT NOT NULL DEFAULT '',
    -- reorder_hold_note: who or what set the hold, in the board's words.
    reorder_hold_note TEXT NOT NULL DEFAULT '',
    -- reorder_go_at: the position's last go, the engine's clock ('' when
    -- never): a REQUEST, or Processes turning a claim's auto-reorder on. The
    -- same statement clears a pause or an off (GoReorder).
    reorder_go_at TEXT NOT NULL DEFAULT '',
    -- told_seq: the seat's told stamp, the highest placement stamp of any
    -- cart word this Edge has applied at the seat's node (processes
    -- writeTellSeats). NULL until the first stamped cart word. Not
    -- placed_seq, which only a landing's bind writes.
    told_seq INTEGER
)`

// v73HasTable reports whether table is there.
func v73HasTable(q migrate.Querier, table string) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n)
	return n > 0, err
}

// runtimeHasAny reports whether process_node_runtime_states has any of cols.
func runtimeHasAny(q migrate.Querier, cols []runtimeColumn) (bool, error) {
	for _, c := range cols {
		var n int
		if err := q.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('process_node_runtime_states') WHERE name = ?`,
			c.name).Scan(&n); err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
	}
	return false, nil
}

func v73Up(tx *sql.Tx) error {
	for _, d := range v73Tables {
		if d.index != "" {
			if _, err := tx.Exec(`DROP INDEX IF EXISTS ` + d.index); err != nil {
				return fmt.Errorf("drop %s: %w", d.index, err)
			}
		}
		if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + d.table); err != nil {
			return fmt.Errorf("drop %s: %w", d.table, err)
		}
	}
	has, err := runtimeHasAny(tx, v73Columns)
	if err != nil {
		return fmt.Errorf("read process_node_runtime_states' columns: %w", err)
	}
	if !has {
		return nil
	}
	return rebuildRuntime(tx, v73RuntimeDDL, v73RuntimeColumns, v73Columns)
}

// rebuildRuntime copies process_node_runtime_states aside, creates it as ddl,
// copies every row back by the columns of keep it holds (one a later
// migration dropped takes ddl's default), and carries its AUTOINCREMENT
// sequence. A file v86 has been at, on which an earlier release made a dropped
// column again, keeps v86's column too. A column in neither keep nor drop fails it
// whole, nothing changed. With foreign_keys on it refuses, as v60 does: nothing
// names this table, but the copy back would check every row's references. v73, v74
// and v75 rebuild by it.
// PIN: TestV86_ARebuildOfTheSeatsKeepsTheClosedCart
func rebuildRuntime(tx *sql.Tx, ddl string, keep []string, drop []runtimeColumn) error {
	var enforced int
	if err := tx.QueryRow(`PRAGMA foreign_keys`).Scan(&enforced); err != nil {
		return fmt.Errorf("read foreign_keys: %w", err)
	}
	if enforced != 0 {
		return errors.New("foreign_keys is on: the rebuild of process_node_runtime_states would check every row's references")
	}
	live, err := txStrings(tx, `SELECT name FROM pragma_table_info('process_node_runtime_states')`)
	if err != nil {
		return err
	}
	if slices.Contains(live, v86Column.name) {
		keep = append(slices.Clone(keep), v86Column.name)
		ddl = strings.TrimSuffix(ddl, "\n)") + ",\n    " + v86Column.decl + "\n)"
	}
	var unknown, copied []string
	for _, column := range live {
		known := slices.Contains(keep, column)
		for _, c := range drop {
			known = known || c.name == column
		}
		if !known {
			unknown = append(unknown, column)
		}
	}
	for _, k := range keep {
		if slices.Contains(live, k) {
			copied = append(copied, k)
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("process_node_runtime_states has columns this build does not know (%s): drop them by hand, "+
			"or restore a backup; nothing was changed", strings.Join(unknown, ", "))
	}
	attached, err := txStrings(tx, `SELECT type || ' ' || name FROM sqlite_master
		WHERE tbl_name = 'process_node_runtime_states' AND type IN ('index', 'trigger') AND sql IS NOT NULL`)
	if err != nil {
		return err
	}
	if len(attached) > 0 {
		return fmt.Errorf("process_node_runtime_states carries %s, which this build does not know: drop it by hand, "+
			"or restore a backup; nothing was changed", strings.Join(attached, ", "))
	}
	var seq sql.NullInt64
	err = tx.QueryRow(`SELECT seq FROM sqlite_sequence WHERE name = 'process_node_runtime_states'`).Scan(&seq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read its sequence: %w", err)
	}
	columns := strings.Join(copied, ", ")
	for _, stmt := range []string{
		`CREATE TEMP TABLE rebuild_runtime AS SELECT * FROM process_node_runtime_states`,
		`DROP TABLE process_node_runtime_states`,
		ddl,
		`INSERT INTO process_node_runtime_states (` + columns + `) SELECT ` + columns + ` FROM temp.rebuild_runtime ORDER BY id`,
		`DROP TABLE temp.rebuild_runtime`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("rebuild process_node_runtime_states: %w", err)
		}
	}
	// The copy left the sequence at max(id), which would hand a deleted row's
	// id out again.
	if seq.Valid {
		if _, err := tx.Exec(`DELETE FROM sqlite_sequence WHERE name = 'process_node_runtime_states'`); err != nil {
			return fmt.Errorf("carry its sequence: %w", err)
		}
		if _, err := tx.Exec(`INSERT INTO sqlite_sequence (name, seq) VALUES ('process_node_runtime_states', ?)`,
			seq.Int64); err != nil {
			return fmt.Errorf("carry its sequence: %w", err)
		}
	}
	return nil
}

// v73Verify is false while any of the three tables or the four columns is
// there: a release before this one that opens the file may make them again
// (TestRetiredChainReleaseRunsOnThisSchema), and v73 then runs again.
func v73Verify(q migrate.Querier) bool {
	for _, d := range v73Tables {
		if has, err := v73HasTable(q, d.table); err != nil || has {
			return false
		}
	}
	has, err := runtimeHasAny(q, v73Columns)
	return err == nil && !has
}

// v73Down puts the three tables back empty, with their indexes, as v72 left
// them, and the four columns back at their defaults, each guarded by its
// absence as v73Up is by presence.
func v73Down(tx *sql.Tx) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS counter_snapshots (
			id                 INTEGER PRIMARY KEY AUTOINCREMENT,
			reporting_point_id INTEGER NOT NULL REFERENCES reporting_points(id) ON DELETE CASCADE,
			count_value        INTEGER NOT NULL,
			delta              INTEGER NOT NULL DEFAULT 0,
			anomaly            TEXT,
			operator_confirmed INTEGER NOT NULL DEFAULT 0,
			recorded_at        TEXT NOT NULL DEFAULT (datetime('now')),
			recorded_ms        INTEGER,
			process_id         INTEGER,
			style_id           INTEGER,
			catid              TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_counter_snapshots_anomaly ON counter_snapshots(anomaly, operator_confirmed)
			WHERE anomaly IS NOT NULL AND operator_confirmed = 0`,
		`CREATE TABLE IF NOT EXISTS production_tick_cursor (
			id         INTEGER PRIMARY KEY CHECK (id = 1),
			last_id    INTEGER NOT NULL,
			updated_at TEXT NOT NULL DEFAULT (datetime('now'))
		)`,
		`CREATE TABLE IF NOT EXISTS catid_holds (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			process_id      INTEGER NOT NULL,
			catid           TEXT    NOT NULL,
			process_node_id INTEGER NOT NULL DEFAULT 0,
			payload_code    TEXT    NOT NULL DEFAULT '',
			reason          TEXT    NOT NULL,
			qty             INTEGER NOT NULL,
			strokes         INTEGER NOT NULL,
			first_tick_at   TEXT    NOT NULL,
			last_tick_at    TEXT    NOT NULL,
			resolved_at     TEXT,
			resolution      TEXT    NOT NULL DEFAULT '',
			resolved_by     TEXT    NOT NULL DEFAULT '',
			last_bin_id     INTEGER NOT NULL DEFAULT 0,
			last_declared   INTEGER NOT NULL DEFAULT 0,
			last_left_at    TEXT    NOT NULL DEFAULT ''
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_catid_holds_open
			ON catid_holds(process_id, catid, process_node_id, payload_code, last_bin_id, last_left_at) WHERE resolved_at IS NULL`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("put back the old stream's tables: %w", err)
		}
	}
	return addRuntimeColumns(tx, v73Columns)
}

// addRuntimeColumns adds each of cols to process_node_runtime_states at its
// default, each guarded by its absence: v73's and v74's down steps.
func addRuntimeColumns(tx *sql.Tx, cols []runtimeColumn) error {
	for _, c := range cols {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('process_node_runtime_states') WHERE name = ?`,
			c.name).Scan(&n); err != nil {
			return fmt.Errorf("find process_node_runtime_states.%s: %w", c.name, err)
		}
		if n > 0 {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE process_node_runtime_states ADD COLUMN ` + c.decl); err != nil {
			return fmt.Errorf("add process_node_runtime_states.%s: %w", c.name, err)
		}
	}
	return nil
}
