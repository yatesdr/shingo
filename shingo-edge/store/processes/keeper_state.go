package processes

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"shingoedge/domain"
	"shingoedge/store/internal/helpers"
)

// keeper_state.go — the keeper rows (keeper_states; domain/keeper_state.go):
// one per position and keeper. Read with the runtime row (runtimeSelect) and
// by the keep-staged keeper (KeepStagedState). Written by a hold (HoldKeeper,
// SettleCancelHold), a restart (RestartKeepers, RestartAutoReorderAtCoreNode,
// RestartChangedPositions) and the idle rule (TakeIdleHolds, EndIdleHolds). A
// position with no row is running. A keep-staged row also names the spots its
// line left (LeaveSpot), which no hold or restart touches.

// keeperCols is the keeper row's columns as runtimeSelect reads them, under the
// alias k; a position with no row reads running.
const keeperCols = `COALESCE(k.held, ''), COALESCE(k.held_at, ''), COALESCE(k.held_by, ''), COALESCE(k.held_why, ''),
		COALESCE(k.restarted_at, '')`

// keeperScan is keeperCols scanned.
type keeperScan struct{ held, at, by, why, restarted string }

func (s keeperScan) state() domain.KeeperState {
	return domain.KeeperState{
		Held: domain.KeeperHold(s.held), At: helpers.ScanTime(s.at), By: s.by, Why: s.why,
		RestartedAt: helpers.ScanTime(s.restarted),
	}
}

// keeperRank is the rank of the held kind in col, in SQL, built from
// domain.KeeperHolds so the write's guard and domain's Rank cannot disagree: 0
// for none and for a word this Edge does not know.
func keeperRank(col string) string {
	var b strings.Builder
	b.WriteString("(CASE " + col)
	for _, k := range domain.KeeperHolds {
		fmt.Fprintf(&b, " WHEN '%s' THEN %d", k, k.Rank())
	}
	b.WriteString(" ELSE 0 END)")
	return b.String()
}

// keeperRunning is the SET that ends a hold: what a restart and the idle
// rule's end write.
const keeperRunning = `held = '', held_at = '', held_by = '', held_why = '', held_order_id = NULL`

// KeeperHoldRow is one hold: the keeper, the kind (it must hold:
// domain.KeeperHolds), when (the engine's clock), who and why in the board's
// words, and the order whose end set it (0 for none). The order is what
// SettleCancelHold finds the hold by.
type KeeperHoldRow struct {
	Keeper  domain.Keeper
	Held    domain.KeeperHold
	At      time.Time
	By, Why string
	OrderID int64
}

// HoldKeeper writes h at a live position and reports whether it wrote. A row
// holding a kind ranked above h's is not written; an equal kind is (a second
// retry restamps the first). The rank is the statement's WHERE, so two
// cancels of one swap arriving back to back cannot each read the row before
// the other writes. A retry still running that another order wrote is shared
// from then on: its order is none, so neither order's word settles it
// (SettleCancelHold), and a swap partner's unwind cannot end the retry its
// dead leg wrote.
// PIN: TestHoldKeeper_TheRankNeverStepsDown, TestCoreWord_CoresEndToastsAndHoldsOnceAtTheLiveToTerminalEdge
func HoldKeeper(db DBTX, processNodeID int64, h KeeperHoldRow) (bool, error) {
	if h.Held.Rank() == 0 {
		return false, fmt.Errorf("hold %s on node %d: %q is not a hold", h.Keeper, processNodeID, string(h.Held))
	}
	wrote, err := oneRow(db.Exec(`INSERT INTO keeper_states (process_node_id, keeper, held, held_at, held_by, held_why, held_order_id)
		SELECT id, ?1, ?2, ?3, ?4, ?5, NULLIF(?6, 0) FROM process_nodes WHERE id = ?7 AND deleted_at IS NULL
		ON CONFLICT (process_node_id, keeper) DO UPDATE SET held = excluded.held, held_at = excluded.held_at,
			held_by = excluded.held_by, held_why = excluded.held_why,
			held_order_id = CASE WHEN keeper_states.held = excluded.held AND keeper_states.held_at > ?8
				AND keeper_states.held_order_id IS NOT excluded.held_order_id THEN NULL ELSE excluded.held_order_id END
		WHERE `+keeperRank("keeper_states.held")+` <= `+keeperRank("excluded.held"),
		string(h.Keeper), string(h.Held), h.At.UTC().Format(helpers.TimeLayout), h.By, h.Why, h.OrderID, processNodeID,
		h.At.Add(-domain.KeeperRetry).UTC().Format(helpers.TimeLayout)))
	if err != nil {
		return false, fmt.Errorf("hold %s on node %d: %w", h.Keeper, processNodeID, err)
	}
	return wrote, nil
}

// SettleCancelHold is Core's word on who cancelled an order (order.cancelled's
// Code and ByPerson), applied to the retry its end wrote (held_order_id, still
// a retry): to a person's hold, by and why, or to running (held HoldNone). A
// hold the order did not write, or one a higher kind has replaced, is left. It
// reports how many rows it moved.
// PIN: TestCoreWord_TheStationsOwnCancelIsNotCoresToast
func SettleCancelHold(db DBTX, orderID int64, held domain.KeeperHold, by, why string) (int64, error) {
	set := keeperRunning
	args := []any{}
	if held != domain.HoldNone {
		set = `held = ?, held_by = ?, held_why = ?`
		args = append(args, string(held), by, why)
	}
	args = append(args, orderID, string(domain.HoldRetry))
	res, err := db.Exec(`UPDATE keeper_states SET `+set+` WHERE held_order_id = ? AND held = ?`, args...)
	if err != nil {
		return 0, fmt.Errorf("settle order %d's hold: %w", orderID, err)
	}
	return res.RowsAffected()
}

// restartKeepers ends every hold of keepers at the positions nodes selects
// (a SELECT of process_nodes ids, with args), in one statement, and stamps
// auto-reorder's restart (at; the idle rule's hour starts there). A position
// with no row gets one, running.
func restartKeepers(db DBTX, keepers []domain.Keeper, at time.Time, nodes string, args ...any) error {
	if len(keepers) == 0 {
		return nil
	}
	// ?1 is at; the rest bind in the statement's order: nodes', then the
	// keepers'.
	ks := make([]string, len(keepers))
	all := make([]any, 0, len(keepers)+1+len(args))
	all = append(all, at.UTC().Format(helpers.TimeLayout))
	all = append(all, args...)
	for i, k := range keepers {
		ks[i] = "SELECT ? AS keeper"
		all = append(all, string(k))
	}
	_, err := db.Exec(`INSERT INTO keeper_states (process_node_id, keeper, restarted_at)
		SELECT n.id, k.keeper, CASE WHEN k.keeper = '`+string(domain.KeeperAutoReorder)+`' THEN ?1 ELSE '' END
		FROM (`+nodes+`) n, (`+strings.Join(ks, " UNION ALL ")+`) k WHERE true
		ON CONFLICT (process_node_id, keeper) DO UPDATE SET `+keeperRunning+`, restarted_at = excluded.restarted_at`,
		all...)
	return err
}

// dropKeepers ends both keepers' holds and restarts at a position being retired
// or taken off its screen. The row goes, unless it names a spot its line left
// (LeaveSpot): the bin there is owed its trip home whatever becomes of the line.
// PIN: TestLeftSpot_ASavesOutlastsARestart
func dropKeepers(tx DBTX, processNodeID int64) error {
	if _, err := tx.Exec(`DELETE FROM keeper_states WHERE process_node_id = ? AND left_spots = '[]'`, processNodeID); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE keeper_states SET `+keeperRunning+`, restarted_at = '' WHERE process_node_id = ?`, processNodeID)
	return err
}

// RestartKeepers is a person restarting keepers at a position: a REQUEST
// there, or the tile's restart. at is the engine's clock.
// PIN: TestRestartKeepers_ARequestRestartsBothKeepers
func RestartKeepers(db DBTX, processNodeID int64, at time.Time, keepers ...domain.Keeper) error {
	if err := restartKeepers(db, keepers, at, `SELECT ? AS id`, processNodeID); err != nil {
		return fmt.Errorf("restart %v at node %d: %w", keepers, processNodeID, err)
	}
	return nil
}

// RestartAutoReorderAtCoreNode is RestartKeepers for auto-reorder at every
// live position of processID on coreNode, in one statement: Processes turning
// a claim's auto-reorder on, which names its position by core node.
func RestartAutoReorderAtCoreNode(db DBTX, processID int64, coreNode string, at time.Time) error {
	if err := restartKeepers(db, []domain.Keeper{domain.KeeperAutoReorder}, at,
		`SELECT id FROM process_nodes WHERE process_id = ? AND core_node_name = ? AND deleted_at IS NULL`,
		processID, coreNode); err != nil {
		return fmt.Errorf("restart auto-reorder at %s on process %d: %w", coreNode, processID, err)
	}
	return nil
}

// PersonHolds is, for each of processNodeIDs, the keepers a person holds there
// (domain.HoldPerson), auto-reorder first, in one statement: what a position's
// removal takes with it, for the station editor's warning.
// PIN: TestRemovalImpact_WhatThePositionTakesWithItIsNamed
func PersonHolds(db DBTX, processNodeIDs []int64) (map[int64][]domain.Keeper, error) {
	out := map[int64][]domain.Keeper{}
	if len(processNodeIDs) == 0 {
		return out, nil
	}
	args := []any{string(domain.HoldPerson)}
	for _, id := range processNodeIDs {
		args = append(args, id)
	}
	rows, err := db.Query(`SELECT process_node_id, keeper FROM keeper_states WHERE held = ?
		AND process_node_id IN (`+strings.Repeat(",?", len(processNodeIDs))[1:]+`) ORDER BY process_node_id, keeper`, args...)
	if err != nil {
		return nil, fmt.Errorf("the person's holds at %d positions: %w", len(processNodeIDs), err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var k string
		if err := rows.Scan(&id, &k); err != nil {
			return nil, err
		}
		out[id] = append(out[id], domain.Keeper(k))
	}
	return out, rows.Err()
}

// RestartChangedPositions is a changeover's cutover restarting both keepers at
// every position it changed (a node task whose situation is not unchanged), in
// one statement. A position it left as it was keeps its hold.
// PIN: TestKeepStagedChangeover_ACutoverRestartsOnlyThePositionsItChanged
func RestartChangedPositions(db DBTX, changeoverID int64, at time.Time) error {
	if err := restartKeepers(db, domain.Keepers, at,
		`SELECT process_node_id AS id FROM changeover_node_tasks WHERE process_changeover_id = ? AND situation <> ?`,
		changeoverID, string(domain.SituationUnchanged)); err != nil {
		return fmt.Errorf("restart the positions changeover %d changed: %w", changeoverID, err)
	}
	return nil
}

// EndIdleHolds ends the idle rule's holds (domain.KeeperByIdleRule) set before
// before at any position of the process, both keepers, in one statement, and
// reports how many ended: the line has counted a part after them
// (engine/idle_cancel.go). Core's give-up, a retry and a person's hold are left
// as they are.
// PIN: TestIdleCancel_APartAfterTheStopEndsTheOff
func EndIdleHolds(db DBTX, processID int64, before time.Time) (int64, error) {
	res, err := db.Exec(`UPDATE keeper_states SET `+keeperRunning+`
		WHERE held = ? AND held_at < ? AND held_by = ?
		  AND process_node_id IN (SELECT id FROM process_nodes WHERE process_id = ?)`,
		string(domain.HoldIdle), before.UTC().Format(helpers.TimeLayout), domain.KeeperByIdleRule, processID)
	if err != nil {
		return 0, fmt.Errorf("end the idle holds on process %d: %w", processID, err)
	}
	return res.RowsAffected()
}

// TakeIdleHolds makes every other idle hold of the process, Core's give-up, the
// idle rule's, and reports how many: the line has stopped, its last part
// lastPart, so the next one ends them (EndIdleHolds). held_at moves up to
// lastPart where the line ran on after the hold was set; the why, which the
// board shows, stays Core's.
// PIN: TestIdleCancel_CoresGiveUpAcrossARestart
func TakeIdleHolds(db DBTX, processID int64, lastPart time.Time) (int64, error) {
	res, err := db.Exec(`UPDATE keeper_states SET held_by = ?1, held_at = MAX(held_at, ?2)
		WHERE held = ?3 AND held_by <> ?1 AND process_node_id IN (SELECT id FROM process_nodes WHERE process_id = ?4)`,
		domain.KeeperByIdleRule, lastPart.UTC().Format(helpers.TimeLayout), string(domain.HoldIdle), processID)
	if err != nil {
		return 0, fmt.Errorf("take the idle holds on process %d: %w", processID, err)
	}
	return res.RowsAffected()
}

// KeepStagedState is the keep-staged keeper's row at a position and its line's
// switch (the flip that switched it off; nil when on), in one statement: what
// the keeper's pass decides on (domain.KeepStagedHeld).
func KeepStagedState(db DBTX, processNodeID int64) (domain.KeeperState, *domain.AutoReorderFlip, error) {
	var ks keeperScan
	var flipID sql.NullInt64
	var flip domain.AutoReorderFlip
	var flipAt string
	err := db.QueryRow(`SELECT `+keeperCols+`, f.id, COALESCE(f.process_id, 0), COALESCE(f.turned_on, 1),
			COALESCE(f.by, ''), COALESCE(f.source, ''), COALESCE(f.at, '')
		FROM process_nodes pn
		LEFT JOIN keeper_states k ON k.process_node_id = pn.id AND k.keeper = ?
		LEFT JOIN auto_reorder_flips f ON f.id = (SELECT MAX(id) FROM auto_reorder_flips WHERE process_id = pn.process_id)
		WHERE pn.id = ?`, string(domain.KeeperKeepStaged), processNodeID).Scan(
		&ks.held, &ks.at, &ks.by, &ks.why, &ks.restarted, &flipID, &flip.ProcessID, &flip.TurnedOn, &flip.By, &flip.Source, &flipAt)
	if err != nil {
		return domain.KeeperState{}, nil, fmt.Errorf("read keep-staged at node %d: %w", processNodeID, err)
	}
	if !flipID.Valid || flip.TurnedOn {
		return ks.state(), nil, nil
	}
	flip.ID, flip.At = flipID.Int64, helpers.ScanTime(flipAt)
	return ks.state(), &flip, nil
}
