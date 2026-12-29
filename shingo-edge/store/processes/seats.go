package processes

import (
	"database/sql"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
)

// SeatPlace is a seat a process's claims name with no live row to hold it:
// its node, and whether a claim names it as a side of a sequential pair, where
// a new row starts dark (InsertSeat).
type SeatPlace struct {
	Name       string
	Sequential bool
}

// SeatWork is what processID's seats lack, in one statement: the places its
// live claims of live styles name as their own node or their pair
// (claimPlacesSQL, seatKinds) with no live row on the process (missing, by
// name, sorted), and its derived rows no such claim names that hold no cart
// and no pile (retire, by id). A process whose seats are whole reads no rows.
// PIN: TestLanding_AtAClaimOnlyPairedNode, TestSeat_ASequentialSideStartsDark
func SeatWork(db DBTX, processID int64) (missing []SeatPlace, retire []int64, err error) {
	rows, err := db.Query(`
		SELECT cp.place, GROUP_CONCAT(cp.pair_mode), 0 FROM (`+claimPlacesSQL+`) cp
		WHERE cp.process_id = ?1 AND cp.kind IN `+seatKinds+`
		AND NOT EXISTS (SELECT 1 FROM process_nodes n
			WHERE n.process_id = ?1 AND n.core_node_name = cp.place AND n.deleted_at IS NULL)
		GROUP BY cp.place
		UNION ALL
		SELECT n.core_node_name, '', n.id FROM process_nodes n
		WHERE n.process_id = ?1 AND n.derived = 1 AND n.deleted_at IS NULL
		AND n.core_node_name NOT IN (SELECT cp.place FROM (`+claimPlacesSQL+`) cp
			WHERE cp.process_id = ?1 AND cp.kind IN `+seatKinds+`)
		AND NOT EXISTS (SELECT 1 FROM process_node_runtime_states r
			WHERE r.process_node_id = n.id AND r.active_bin_id IS NOT NULL)
		AND NOT EXISTS (SELECT 1 FROM node_lineside_bucket b WHERE b.node_id = n.id)
		ORDER BY 1`, processID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, modes string
		var id int64
		if err := rows.Scan(&name, &modes, &id); err != nil {
			return nil, nil, err
		}
		if id != 0 {
			retire = append(retire, id)
			continue
		}
		missing = append(missing, SeatPlace{Name: name, Sequential: anySequential(modes)})
	}
	return missing, retire, rows.Err()
}

// anySequential reports whether a comma-joined list of pair modes names one
// whose two positions take the line in turn (flowspec.Facts.ABPartner).
func anySequential(modes string) bool {
	for _, m := range strings.Split(modes, ",") {
		if f, ok := flowspec.FactsOf(protocol.SwapMode(m)); ok && f.ABPartner {
			return true
		}
	}
	return false
}

// InsertSeat writes processID's row for name on no screen, enabled, with its
// runtime row (EnsureRuntimeRow): the one way a row is made for a node no
// person put on a screen. derived marks it a seat the claims name
// (StationService.DeriveSeats); unmarked, it reads as a position, as the row a
// changeover's mint makes does. dark starts its runtime row off the pull side:
// a sequential pair's side no person put on a screen does not take the line
// from the side one did. The code is the node's name, as the mints write it,
// and the sequence the process's next. It does not bump NodeGeneration: a
// derived row is in no cell picture, which reads positions; a caller that
// writes an unmarked row bumps it (BumpNodeGeneration) after its commit.
// PIN: TestSeat_ASequentialSideStartsDark
func InsertSeat(ex DBTX, processID int64, name string, derived, dark bool) (int64, error) {
	res, err := ex.Exec(`INSERT INTO process_nodes (process_id, core_node_name, code, name, sequence, enabled, derived)
		VALUES (?1, ?2, ?2, ?2, (SELECT COALESCE(MAX(sequence), 0) + 1 FROM process_nodes WHERE process_id = ?1), 1, ?3)`,
		processID, name, derived)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if _, err := EnsureRuntimeRow(ex, id, !dark); err != nil {
		return 0, err
	}
	return id, nil
}

// PromoteNode clears a derived seat's mark: the row reads as a position on
// no screen from here on, as the row a changeover's mint has always left
// (Engine.resolveToolingNodes). Bumps NodeGeneration: readers of positions
// now see it.
// PIN: TestStart_TheSeatItTouchesReadsAsAPosition
func PromoteNode(ex DBTX, id int64) error {
	if _, err := ex.Exec(`UPDATE process_nodes SET derived = 0, updated_at = datetime('now')
		WHERE id = ? AND derived = 1`, id); err != nil {
		return err
	}
	BumpNodeGeneration()
	return nil
}

// ClaimSeatProcesses is, for each node processID has a live row at, the
// processes whose live claims of live styles name it as their own node or
// their pair, by id ascending, in one statement: a station save's removal pass
// (StationService.releaseRemovedPositions) keeps processID's own as a seat,
// and seats the others' claims once the slot is free.
// PIN: TestLooseSave_KeepsAClaimedBackRow
// PIN: TestSeat_ASaveThatReleasesASlotSeatsTheClaimsWaitingOnIt
func ClaimSeatProcesses(db DBTX, processID int64) (map[string][]int64, error) {
	rows, err := db.Query(`SELECT DISTINCT cp.place, cp.process_id FROM (`+claimPlacesSQL+`) cp
		WHERE cp.kind IN `+seatKinds+` AND cp.place IN (SELECT n.core_node_name FROM process_nodes n
			WHERE n.process_id = ? AND n.deleted_at IS NULL)
		ORDER BY cp.place, cp.process_id`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]int64{}
	for rows.Next() {
		var name string
		var pid int64
		if err := rows.Scan(&name, &pid); err != nil {
			return nil, err
		}
		out[name] = append(out[name], pid)
	}
	return out, rows.Err()
}

// DemoteNode takes a position a live claim names off every screen and keeps
// it as a derived seat (Node.Derived): its row, its runtime row (cart, count,
// orders) and its piles stay, and readers of positions stop seeing it. What a
// person set at it is cleared, as the retire cleared it and the removal
// warning says (domain.PositionClaims): the light curtain, the station
// counter, a person's auto-reorder off, which becomes the line's switch, as a
// new runtime row takes it (EnsureRuntimeRow). Enabled, as every seat is.
// Bumps NodeGeneration: the row leaves a cell picture.
// PIN: TestLooseSave_KeepsAClaimedBackRow
func DemoteNode(db *sql.DB, id int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE process_nodes SET operator_station_id = NULL, derived = 1, enabled = 1,
		curtain_enabled = 0, curtain_plc_name = '', curtain_tag_name = '', curtain_safe_value = NULL,
		line_counter_id = NULL, updated_at = datetime('now')
		WHERE id = ? AND deleted_at IS NULL`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE process_node_runtime_states SET (reorder_hold, reorder_hold_at, reorder_hold_note) = (
		SELECT CASE WHEN f.turned_on = 0 THEN ?1 ELSE '' END, CASE WHEN f.turned_on = 0 THEN f.at ELSE '' END,
		       CASE WHEN f.turned_on = 0 THEN f.by ELSE '' END
		FROM (SELECT 1) LEFT JOIN auto_reorder_flips f ON f.id = (SELECT MAX(id) FROM auto_reorder_flips
			WHERE process_id = (SELECT process_id FROM process_nodes WHERE id = ?2)))
		WHERE process_node_id = ?2 AND reorder_hold = ?1`, string(domain.ReorderHoldPersonOff), id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	BumpNodeGeneration()
	return nil
}
