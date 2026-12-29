package store

import (
	"fmt"
	"strings"

	"shingocore/store/audit"
	"shingocore/store/plantclaims"
	"shingocore/store/registry"
)

// RemoveStaleStation removes a stale station in one audited transaction: its
// registry row, its claims mirror with the report rows Core quotes of it
// (plantclaims.RemoveStation), and its derived demand registry rows, which would
// go on addressing loader refills to it. The caller re-derives its loaders for
// the stations left; a kanban that was its loses the station, and its keeper is
// skipped out loud. Nothing else is touched (history, orders, bins, counts,
// nodes, cells, loaders). Returns the processes whose mirror it cleared; a
// station not stale is registry.ErrNotStale, nothing written. Ten statements,
// nine when its claims freed no node another station was refused at.
// PIN: TestScenario_RemovedStationIsAddressedByNothing
// PIN: TestKanbanKeeper_AsksNothingOfARemovedStation
func (db *DB) RemoveStaleStation(uid, actor string) ([]string, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("remove station %s: begin: %w", uid, err)
	}
	defer func() { _ = tx.Rollback() }()
	id, name, err := registry.RemoveStale(tx, uid)
	if err != nil {
		return nil, err
	}
	processes, err := plantclaims.RemoveStation(tx, uid)
	if err != nil {
		return nil, err
	}
	res, err := tx.Exec(`DELETE FROM demand_registry WHERE station_uid = $1`, uid)
	if err != nil {
		return nil, fmt.Errorf("remove station %s: demand registry: %w", uid, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("remove station %s: demand registry: %w", uid, err)
	}
	res, err = tx.Exec(`UPDATE kanbans SET station_uid = NULL WHERE station_uid = $1`, uid)
	if err != nil {
		return nil, fmt.Errorf("remove station %s: kanbans: %w", uid, err)
	}
	kept, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("remove station %s: kanbans: %w", uid, err)
	}
	was := fmt.Sprintf("station %s %q, claims of [%s], %d demand registry rows, the station of %d kanbans",
		uid, name, strings.Join(processes, ", "), rows, kept)
	if err := audit.Append(tx, "edge", id, "removed", was, "", actor); err != nil {
		return nil, fmt.Errorf("remove station %s: audit: %w", uid, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("remove station %s: commit: %w", uid, err)
	}
	return processes, nil
}
