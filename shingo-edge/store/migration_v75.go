package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"shingo/protocol"
	"shingo/protocol/migrate"
	"shingoedge/store/internal/helpers"
)

// Migration 75: keeper state. Each position's keepers (auto-reorder,
// keep-staged) get a row each in keeper_states, running or held with who, when
// and why (domain/keeper_state.go). Today's holds move over
// (v75MoveAutoReorder, v75MoveKeepStaged) and the old copies go in the same
// step: the runtime table is rebuilt as v73 does (rebuildRuntime) without
// reorder_hold, _at, _note, reorder_go_at and keep_staged_resumed_at. The
// line's switch stays its flips (auto_reorder_flips), read as the line's
// setting. Its down step (v75Down) puts the columns back with what they can
// hold of the rows, and drops the table.
// PIN: TestV75_TodaysHoldsMoveAndTheColumnsGo
// PIN: TestV75_TheDownStepPutsTheHoldsBack, TestV75_ARunAfterAColumnCameBackDropsItAgain

// v75Columns are the seat columns v75 drops.
var v75Columns = []runtimeColumn{
	{"keep_staged_resumed_at", "keep_staged_resumed_at TEXT NOT NULL DEFAULT ''"},
	{"reorder_hold", "reorder_hold TEXT NOT NULL DEFAULT ''"},
	{"reorder_hold_at", "reorder_hold_at TEXT NOT NULL DEFAULT ''"},
	{"reorder_hold_note", "reorder_hold_note TEXT NOT NULL DEFAULT ''"},
	{"reorder_go_at", "reorder_go_at TEXT NOT NULL DEFAULT ''"},
}

// v75RuntimeColumns is every column of process_node_runtime_states v75
// leaves, in v75RuntimeDDL's order: the rows are copied by these names.
var v75RuntimeColumns = []string{
	"id", "process_node_id", "active_claim_id", "active_bin_id", "active_bin_epoch",
	"last_bin_id", "last_bin_epoch",
	"lineside_payload_code", "lineside_payload_known", "lineside_source", "lineside_at",
	"remaining_uop_cached", "pending_uop_delta", "active_order_id", "staged_order_id",
	"active_pull", "updated_at", "pending_uop_payload",
	"placed_seq", "hold_stopped", "told_seq",
}

// v75ResumeDDL and v75HoldDDL are the text v74RuntimeDDL declares the five
// columns by, their comments with them; v75RuntimeDDL is v74's without them.
const (
	v75ResumeDDL = `    -- keep_staged_resumed_at is when an operator last resumed this line's
    -- keep-staged keeper from the board after a cancel paused it ('' = never).
    -- Its own column because the claim's updated_at is the setup card's "flow
    -- saved" date, and a resume is not a change to the flow.
    keep_staged_resumed_at TEXT NOT NULL DEFAULT '',
`
	v75HoldDDL = `    -- reorder_hold: the position's auto-reorder hold ('' none, 'paused',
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
`
)

// v75RuntimeDDL is process_node_runtime_states as v75 leaves it.
var v75RuntimeDDL = strings.Replace(strings.Replace(v74RuntimeDDL, v75ResumeDDL, "", 1), v75HoldDDL, "", 1)

// v75KeeperDDL is keeper_states as v75 makes it.
const v75KeeperDDL = `CREATE TABLE keeper_states (
    -- One row per position and keeper (domain.Keeper: 'auto_reorder',
    -- 'keep_staged'); a position with no row is running. Written by the hold
    -- (store/processes.HoldKeeper), Core's word on who cancelled
    -- (SettleCancelHold), the restarts and the idle rule's end, and deleted
    -- with a retired or demoted position; every writer is named in the
    -- engine's census (keeperRowDoors). Read with the runtime row and by the
    -- keep-staged keeper.
    process_node_id INTEGER NOT NULL REFERENCES process_nodes(id) ON DELETE CASCADE,
    keeper          TEXT NOT NULL,
    -- held: '' running, 'retry' (timed: domain.KeeperRetry), 'idle' (until
    -- the line counts a part) or 'person' (until a person restarts it),
    -- ranked in that order; a write never sets a kind below the one held.
    held            TEXT NOT NULL DEFAULT '',
    -- held_at, held_by, held_why: when (the engine's clock), who and why, in
    -- the board's words; '' while running.
    held_at         TEXT NOT NULL DEFAULT '',
    held_by         TEXT NOT NULL DEFAULT '',
    held_why        TEXT NOT NULL DEFAULT '',
    -- held_order_id: the order whose end set the hold, which Core's word on
    -- who cancelled it settles; NULL for a hold no single order set.
    held_order_id   INTEGER,
    -- restarted_at: a person's last restart of auto-reorder here, where the
    -- idle rule's hour starts ('' when never, and on keep-staged rows).
    restarted_at    TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (process_node_id, keeper)
)`

func v75Up(tx *sql.Tx) error {
	if v75RuntimeDDL == v74RuntimeDDL || strings.Contains(v75RuntimeDDL, "reorder_") ||
		strings.Contains(v75RuntimeDDL, "keep_staged_resumed_at") {
		return errors.New("v75: v74's text of process_node_runtime_states no longer declares the five columns " +
			"as v75ResumeDDL and v75HoldDDL have them; nothing was changed")
	}
	has, err := v73HasTable(tx, "keeper_states")
	if err != nil {
		return fmt.Errorf("find keeper_states: %w", err)
	}
	if !has {
		if _, err := tx.Exec(v75KeeperDDL); err != nil {
			return fmt.Errorf("create keeper_states: %w", err)
		}
	}
	if has, err = runtimeHasAny(tx, v75Columns); err != nil || !has {
		return err
	}
	// A release before this one may have made only some of the five again;
	// the moves read all five.
	if err := addRuntimeColumns(tx, v75Columns); err != nil {
		return err
	}
	if err := v75MoveAutoReorder(tx); err != nil {
		return err
	}
	if err := v75MoveKeepStaged(tx); err != nil {
		return err
	}
	return rebuildRuntime(tx, v75RuntimeDDL, v75RuntimeColumns, v75Columns)
}

// v75MoveAutoReorder moves each position's auto-reorder hold and last go onto
// its keeper row, one statement: a pause is a retry (it keeps its stamp, so it
// ends when it did), an off is idle (it ends at a counted part, as it did), a
// person's off copied from the line's switch is dropped where that switch is
// off now (the switch is the line's setting) and kept as a person's hold where
// it is not, and a kind this build does not know stays as it is (it holds,
// and a restart clears it). The last go is the restart. On a second run (a
// release before this one wrote the columns again) a hold the columns carry
// is newer than the row and replaces it, and the later restart stands; a row
// whose columns hold nothing is kept.
func v75MoveAutoReorder(tx *sql.Tx) error {
	_, err := tx.Exec(`INSERT INTO keeper_states
			(process_node_id, keeper, held, held_at, held_by, held_why, restarted_at)
		SELECT m.process_node_id, 'auto_reorder', m.held, CASE m.held WHEN '' THEN '' ELSE m.reorder_hold_at END,
			CASE m.held WHEN '' THEN ''
				WHEN 'retry' THEN CASE WHEN m.reorder_hold_note LIKE 'a person cancelled order %' THEN 'a person' ELSE 'Core' END
				WHEN 'idle' THEN CASE WHEN m.reorder_hold_note LIKE 'the line counted no part for %' THEN 'the idle rule' ELSE 'Core' END
				WHEN 'person' THEN m.reorder_hold_note
				ELSE '' END,
			CASE m.held WHEN '' THEN ''
				WHEN 'person' THEN 'switched auto-reorder off here'
				ELSE m.reorder_hold_note END,
			m.reorder_go_at
		FROM (SELECT r.process_node_id, r.reorder_hold_at, r.reorder_hold_note, r.reorder_go_at,
				CASE r.reorder_hold WHEN 'paused' THEN 'retry' WHEN 'off' THEN 'idle'
					WHEN 'person_off' THEN CASE WHEN f.turned_on = 0 THEN '' ELSE 'person' END
					ELSE r.reorder_hold END AS held
			FROM process_node_runtime_states r
			JOIN process_nodes pn ON pn.id = r.process_node_id
			LEFT JOIN auto_reorder_flips f ON f.id = (SELECT MAX(id) FROM auto_reorder_flips WHERE process_id = pn.process_id)
			WHERE r.reorder_hold <> '' OR r.reorder_go_at <> '') m
		WHERE m.held <> '' OR m.reorder_go_at <> ''
		ON CONFLICT (process_node_id, keeper) DO UPDATE SET
			held = CASE WHEN excluded.held <> '' THEN excluded.held ELSE keeper_states.held END,
			held_at = CASE WHEN excluded.held <> '' THEN excluded.held_at ELSE keeper_states.held_at END,
			held_by = CASE WHEN excluded.held <> '' THEN excluded.held_by ELSE keeper_states.held_by END,
			held_why = CASE WHEN excluded.held <> '' THEN excluded.held_why ELSE keeper_states.held_why END,
			held_order_id = CASE WHEN excluded.held <> '' THEN NULL ELSE keeper_states.held_order_id END,
			restarted_at = MAX(keeper_states.restarted_at, excluded.restarted_at)`)
	if err != nil {
		return fmt.Errorf("v75: move the auto-reorder holds: %w", err)
	}
	return nil
}

// v75KeptLine is a live position whose claim keeps a spot (the target style's
// claim while one is armed, else the active style's), what v75MoveKeepStaged
// decides a stop for.
type v75KeptLine struct {
	nodeID                    int64
	line, spot                string
	claimSaved, resumed       string
	lastID                    int64
	lastStatus, lastType      string
	lastSource, lastDelivery  string
	lastEnded, newestOtherNew string
}

// v75MoveKeepStaged writes each kept line's keep-staged stop as it stood: the
// previous Edge decided it on each pass from the line's orders. The line's
// newest refill to its spot, or return from it, ended cancelled, failed or
// skipped, and nothing re-armed it since (a later order of the line, a save of
// the claim, or a resume stamp no earlier than the end). It held until a
// person resumed it, so it moves as a person's hold at the order's end, why in
// the board's words. On a second run (a release before this one made the
// columns again) a stop is decided by that release's resume stamp, and a row
// already there is kept.
func v75MoveKeepStaged(tx *sql.Tx) error {
	// The re-arming orders are the ones the keeper read (orders.KeptSpotRowsQuery)
	// that are neither a refill nor a return: every live one, and the newest
	// by id of the rest.
	rows, err := tx.Query(fmt.Sprintf(`SELECT pn.id, pn.core_node_name, c.keep_staged_node, COALESCE(c.updated_at, ''),
			COALESCE(r.keep_staged_resumed_at, ''),
			o.id, o.status, o.order_type, o.source_node, o.delivery_node, o.updated_at,
			COALESCE((SELECT MAX(x.created_at) FROM orders x WHERE x.process_node_id = pn.id
				AND NOT (x.order_type IN ('retrieve', 'retrieve_empty') AND x.delivery_node = c.keep_staged_node)
				AND NOT (x.order_type = 'move' AND x.source_node = c.keep_staged_node AND x.delivery_node <> c.core_node_name)
				AND (x.status NOT IN (%s) OR x.id = (SELECT MAX(y.id) FROM orders y WHERE y.process_node_id = pn.id
					AND NOT (y.delivery_node = c.keep_staged_node AND y.order_type IN ('retrieve', 'retrieve_empty', 'move'))
					AND NOT (y.order_type = 'move' AND y.source_node = c.keep_staged_node AND y.delivery_node <> c.core_node_name)))), '')
		FROM process_nodes pn
		JOIN processes p ON p.id = pn.process_id AND p.deleted_at IS NULL
		JOIN style_node_claims c ON c.style_id = COALESCE(p.target_style_id, p.active_style_id)
			AND c.core_node_name = pn.core_node_name AND c.retired_at IS NULL AND c.keep_staged_node <> ''
		LEFT JOIN process_node_runtime_states r ON r.process_node_id = pn.id
		JOIN orders o ON o.id = (SELECT MAX(k.id) FROM orders k WHERE k.process_node_id = pn.id AND (
			(k.order_type IN ('retrieve', 'retrieve_empty') AND k.delivery_node = c.keep_staged_node)
			OR (k.order_type = 'move' AND k.source_node = c.keep_staged_node AND k.delivery_node <> c.core_node_name)))
		WHERE pn.deleted_at IS NULL AND o.status IN ('cancelled', 'failed', 'skipped')`, protocol.TerminalStatusSQLList()))
	if err != nil {
		return fmt.Errorf("v75: read the kept lines: %w", err)
	}
	var lines []v75KeptLine
	for rows.Next() {
		var l v75KeptLine
		if err := rows.Scan(&l.nodeID, &l.line, &l.spot, &l.claimSaved, &l.resumed, &l.lastID, &l.lastStatus,
			&l.lastType, &l.lastSource, &l.lastDelivery, &l.lastEnded, &l.newestOtherNew); err != nil {
			rows.Close()
			return fmt.Errorf("v75: read a kept line: %w", err)
		}
		lines = append(lines, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("v75: read the kept lines: %w", err)
	}
	for _, l := range lines {
		if !l.stopped() {
			continue
		}
		what, by := "refill to", "a person"
		if l.lastType == "move" && l.lastSource == l.spot {
			what = "return from"
		}
		if l.lastStatus != "cancelled" {
			by = "Core"
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO keeper_states
				(process_node_id, keeper, held, held_at, held_by, held_why, held_order_id)
			VALUES (?, 'keep_staged', 'person', ?, ?, ?, ?)`,
			l.nodeID, helpers.ScanTime(l.lastEnded).UTC().Format(helpers.TimeLayout), by,
			fmt.Sprintf("the last %s %s was %s", what, l.spot, l.lastStatus), l.lastID); err != nil {
			return fmt.Errorf("v75: move node %d's keep-staged stop: %w", l.nodeID, err)
		}
	}
	return nil
}

// stopped is the keeper's stop as it was decided before v75 (the engine's
// spotPause): an order of the line made after the end, or a save of the claim
// after it, re-armed it; so did a resume stamp no earlier than it.
func (l v75KeptLine) stopped() bool {
	ended := helpers.ScanTime(l.lastEnded)
	for _, at := range []string{l.newestOtherNew, l.claimSaved} {
		if at != "" && helpers.ScanTime(at).After(ended) {
			return false
		}
	}
	return l.resumed == "" || helpers.ScanTime(l.resumed).Before(ended)
}

// v75Verify is false while keeper_states is missing or any of the five
// columns is there: a release before this one that opens the file may make
// them again (TestRetiredChainReleaseRunsOnThisSchema), and v75 then runs
// again, a keeper row already there kept.
func v75Verify(q migrate.Querier) bool {
	if has, err := v73HasTable(q, "keeper_states"); err != nil || !has {
		return false
	}
	has, err := runtimeHasAny(q, v75Columns)
	return err == nil && !has
}

// v75Down puts the five columns back and writes into them what they can hold
// of the keeper rows, then drops keeper_states. Auto-reorder's retry and a
// person's hold for a cancel become a pause at their stamp (the release before
// paused for a person's cancel), a person's hold no order set (v75's move of a
// person's off) a person's off by its who, idle an off with its why, the last
// restart the last go; every live position of a line switched off takes a
// person's off, as that release's switch wrote it. Keep-staged's stop is
// decided from the orders by that release: every position whose keep-staged
// is not held gets the resume stamp, so a stop a person restarted, or one a
// resume had ended before v75, stays ended.
func v75Down(tx *sql.Tx) error {
	if err := addRuntimeColumns(tx, v75Columns); err != nil {
		return err
	}
	has, err := v73HasTable(tx, "keeper_states")
	if err != nil || !has {
		return err
	}
	for _, stmt := range []string{
		`UPDATE process_node_runtime_states SET (reorder_hold, reorder_hold_at, reorder_hold_note, reorder_go_at) = (
			SELECT CASE k.held WHEN 'retry' THEN 'paused' WHEN 'idle' THEN 'off'
					WHEN 'person' THEN CASE WHEN k.held_order_id IS NULL THEN 'person_off' ELSE 'paused' END ELSE '' END,
				CASE WHEN k.held IN ('retry', 'person', 'idle') THEN k.held_at ELSE '' END,
				CASE k.held WHEN 'person' THEN CASE WHEN k.held_order_id IS NULL THEN k.held_by
						ELSE 'a person cancelled order ' || k.held_order_id END
					WHEN 'retry' THEN k.held_why WHEN 'idle' THEN k.held_why ELSE '' END,
				k.restarted_at
			FROM keeper_states k WHERE k.process_node_id = process_node_runtime_states.process_node_id
				AND k.keeper = 'auto_reorder')
		WHERE process_node_id IN (SELECT process_node_id FROM keeper_states WHERE keeper = 'auto_reorder')`,
		`UPDATE process_node_runtime_states SET (reorder_hold, reorder_hold_at, reorder_hold_note) = (
			SELECT 'person_off', f.at, f.by FROM process_nodes pn
			JOIN auto_reorder_flips f ON f.id = (SELECT MAX(id) FROM auto_reorder_flips WHERE process_id = pn.process_id)
			WHERE pn.id = process_node_runtime_states.process_node_id)
		WHERE process_node_id IN (SELECT pn.id FROM process_nodes pn
			JOIN auto_reorder_flips f ON f.id = (SELECT MAX(id) FROM auto_reorder_flips WHERE process_id = pn.process_id)
			WHERE pn.deleted_at IS NULL AND f.turned_on = 0)`,
		`UPDATE process_node_runtime_states SET keep_staged_resumed_at = datetime('now')
		WHERE process_node_id NOT IN (SELECT process_node_id FROM keeper_states WHERE keeper = 'keep_staged' AND held <> '')`,
		`DROP TABLE keeper_states`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("v75 down: %w", err)
		}
	}
	return nil
}
