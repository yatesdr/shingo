// Package stations holds operator_station persistence for shingo-edge.
//
// Phase 5b of the architecture plan moved the operator_stations CRUD
// out of the flat store/ package and into this sub-package. The outer
// store/ keeps one-line delegate methods on *store.DB; callers name
// stations.Station directly.
//
// SetStationNodes (the cross-aggregate orchestration that adds/removes
// process_nodes for a station) lives at the top-level store package
// because it spans this aggregate, the processes aggregate, and the
// orders aggregate.
package stations

import (
	"database/sql"
	"strings"

	"shingoedge/domain"
	"shingoedge/store/internal/helpers"
)

// Station and Input are the operator-station data types. The structs
// live in shingoedge/domain (Stage 2A.2); these aliases keep the
// stations.Station / stations.Input names used by every scan helper,
// Create/Update call site, and the outer store/ re-exports.
//
// The domain rename `Input` → `StationInput` exists so the type is
// self-describing once outside this package; the alias here keeps
// the local stations.Input name for backward compatibility.
type (
	Station = domain.Station
	Input   = domain.StationInput
)

const stationSelect = `s.id, s.process_id, s.code, s.name, s.note, s.area_label, s.sequence,
	s.controller_node_id, s.enabled, s.health_status,
	COALESCE(s.last_seen_at, ''), s.created_at, s.updated_at, s.core_loader_key, COALESCE(p.name, ''), s.deleted_at`

// liveStation is the WHERE fragment for "not a tombstone" (Edge v64), on the
// stationSelect alias s.
const liveStation = ` s.deleted_at IS NULL`

// liveStationRow is the same on an unaliased write: every write of a station
// row but the delete's carries it, so a tombstone is written once, by the
// delete.
const liveStationRow = ` AND deleted_at IS NULL`

const stationJoin = `FROM operator_stations s
	LEFT JOIN processes p ON p.id = s.process_id`

func scanStation(scanner interface{ Scan(...any) error }) (Station, error) {
	var s Station
	var lastSeen, createdAt, updatedAt string
	var deletedAt sql.NullString
	err := scanner.Scan(
		&s.ID, &s.ProcessID, &s.Code, &s.Name, &s.Note, &s.AreaLabel, &s.Sequence,
		&s.ControllerNodeID, &s.Enabled, &s.HealthStatus,
		&lastSeen, &createdAt, &updatedAt, &s.CoreLoaderKey, &s.ProcessName, &deletedAt,
	)
	if err != nil {
		return s, err
	}
	if lastSeen != "" {
		t := helpers.ScanTime(lastSeen)
		s.LastSeenAt = &t
	}
	s.CreatedAt = helpers.ScanTime(createdAt)
	s.UpdatedAt = helpers.ScanTime(updatedAt)
	s.DeletedAt = helpers.ScanTimePtr(deletedAt)
	return s, nil
}

func scanStations(rows helpers.RowScanner) ([]Station, error) {
	var out []Station
	for rows.Next() {
		s, err := scanStation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// List returns every live operator_stations row: a tombstone (Edge v64) is
// left out. Get reads one.
func List(db *sql.DB) ([]Station, error) {
	rows, err := db.Query(`SELECT ` + stationSelect + ` ` + stationJoin + ` WHERE` + liveStation + ` ORDER BY p.name, s.sequence, s.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanStations(rows)
}

// ListByProcess returns the live operator_stations rows of one process.
func ListByProcess(db *sql.DB, processID int64) ([]Station, error) {
	rows, err := db.Query(`SELECT `+stationSelect+` `+stationJoin+` WHERE s.process_id = ? AND`+liveStation+` ORDER BY s.sequence, s.name`, processID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanStations(rows)
}

// Get returns one operator_station by id, a tombstone included (DeletedAt
// set): changeover history that names a deleted screen reads its row. A
// screen's own doors ask GetLive.
func Get(db *sql.DB, id int64) (*Station, error) {
	s, err := scanStation(db.QueryRow(`SELECT `+stationSelect+` `+stationJoin+` WHERE s.id = ?`, id))
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// GetLive is Get for a screen's own doors: a tombstone is sql.ErrNoRows, the
// answer the deleted row gave before Edge v64.
func GetLive(db *sql.DB, id int64) (*Station, error) {
	s, err := Get(db, id)
	if err == nil && s.DeletedAt != nil {
		return nil, sql.ErrNoRows
	}
	return s, err
}

// Create inserts a station, generating code and sequence when not
// supplied.
func Create(db *sql.DB, in Input) (int64, error) {
	if strings.TrimSpace(in.Code) == "" {
		code, err := generateCode(db, in.ProcessID, in.Name)
		if err != nil {
			return 0, err
		}
		in.Code = code
	}
	if in.Sequence <= 0 {
		next, err := nextSequence(db, in.ProcessID)
		if err != nil {
			return 0, err
		}
		in.Sequence = next
	}
	res, err := db.Exec(`INSERT INTO operator_stations (
		process_id, code, name, note, area_label, sequence, controller_node_id, enabled, core_loader_key
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.ProcessID, in.Code, in.Name, in.Note, in.AreaLabel, in.Sequence, in.ControllerNodeID, in.Enabled, in.CoreLoaderKey)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Update modifies an operator_station, falling back to the existing
// code/sequence when blank.
func Update(db *sql.DB, id int64, in Input) error {
	if strings.TrimSpace(in.Code) == "" || in.Sequence <= 0 {
		existing, err := Get(db, id)
		if err != nil {
			return err
		}
		if strings.TrimSpace(in.Code) == "" {
			in.Code = existing.Code
		}
		if in.Sequence <= 0 {
			in.Sequence = existing.Sequence
		}
	}
	_, err := db.Exec(`UPDATE operator_stations SET
		process_id=?, code=?, name=?, note=?, area_label=?, sequence=?, controller_node_id=?, enabled=?, updated_at=datetime('now')
		WHERE id=?`+liveStationRow,
		in.ProcessID, in.Code, in.Name, in.Note, in.AreaLabel, in.Sequence, in.ControllerNodeID, in.Enabled, id)
	return err
}

// SetLoader names the Core loader a station works (core_loader_key): the
// Edge's take writes it on a screen it acts on for that loader. Update never
// touches the column, so a screen's edit keeps it.
func SetLoader(db *sql.DB, id int64, loaderKey string) error {
	_, err := db.Exec(`UPDATE operator_stations SET core_loader_key=?, updated_at=datetime('now') WHERE id=? AND core_loader_key<>?`+liveStationRow,
		loaderKey, id, loaderKey)
	return err
}

// Delete removes an operator_station and reports whether it moved positions.
// THE ROW IS TOMBSTONED, NOT DELETED (Edge v64): changeover history names it
// (changeover_station_tasks). Its code and its Core loader are freed and it is
// disabled; lists leave it out (List) and its own doors answer it as not found
// (GetLive).
// Its positions stay the process's, on no screen: their pointer to it is
// cleared in the same transaction, as the column's declared SET NULL would
// (the Edge runs with foreign keys off, so the clause never fires). A caller
// told positions moved publishes processes.BumpNodeGeneration (the store's
// DeleteOperatorStation does). Pin:
// TestOperatorStations_DeleteStation_LeavesItsPositionsOnNoScreen.
func Delete(db *sql.DB, id int64) (movedPositions bool, err error) {
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE process_nodes SET operator_station_id = NULL, updated_at = datetime('now')
		WHERE operator_station_id = ?`, id)
	if err != nil {
		return false, err
	}
	moved, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(`UPDATE operator_stations SET deleted_at = datetime('now'), updated_at = datetime('now'),
		enabled = 0, core_loader_key = '', code = code || '~deleted-' || id WHERE id=?`+liveStationRow, id); err != nil {
		return false, err
	}
	return moved > 0, tx.Commit()
}

// Touch updates last_seen_at and health_status on an operator_station
// (called from the HMI poll handler).
func Touch(db *sql.DB, id int64, healthStatus string) error {
	_, err := db.Exec(`UPDATE operator_stations SET health_status=?, last_seen_at=datetime('now'), updated_at=datetime('now') WHERE id=?`+liveStationRow,
		healthStatus, id)
	return err
}

// Move swaps the sequence of a station with its neighbour in the given
// direction ("up" or "down"). No-op when at the edge.
func Move(db *sql.DB, id int64, direction string) error {
	station, err := GetLive(db, id)
	if err != nil {
		return err
	}
	order := "DESC"
	cmp := "<"
	if direction == "down" {
		order = "ASC"
		cmp = ">"
	}
	other, err := scanStation(db.QueryRow(
		`SELECT `+stationSelect+` `+stationJoin+` WHERE s.process_id=? AND`+liveStation+` AND s.sequence `+cmp+` ? ORDER BY s.sequence `+order+`, s.name LIMIT 1`,
		station.ProcessID, station.Sequence,
	))
	if err != nil {
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}
	_, err = db.Exec(`UPDATE operator_stations
		SET sequence = CASE
			WHEN id = ? THEN ?
			WHEN id = ? THEN ?
			ELSE sequence
		END,
		updated_at=datetime('now')
		WHERE id IN (?, ?)`,
		station.ID, other.Sequence,
		other.ID, station.Sequence,
		station.ID, other.ID,
	)
	return err
}

func nextSequence(db *sql.DB, processID int64) (int, error) {
	var maxSeq sql.NullInt64
	if err := db.QueryRow(`SELECT MAX(sequence) FROM operator_stations WHERE process_id=?`, processID).Scan(&maxSeq); err != nil {
		return 0, err
	}
	if !maxSeq.Valid {
		return 1, nil
	}
	return int(maxSeq.Int64) + 1, nil
}

func generateCode(db *sql.DB, processID int64, name string) (string, error) {
	return helpers.GenerateUniqueCode(db, "operator_stations", "process_id", processID, helpers.SlugName(name, "station"), "station")
}

// GetNodeNames returns the core_node_name list for a station's
// process_nodes (helper used by the HMI surface to render the
// node-picker).
//
// LIVE rows only. This is a picker source and the input to a wholesale-replace
// save, so a retired row answering here resurrects the position the operator
// just removed — the same split as liveNodes on the process-node list paths.
func GetNodeNames(db *sql.DB, stationID int64) ([]string, error) {
	rows, err := db.Query(`SELECT core_node_name FROM process_nodes
		WHERE operator_station_id=? AND deleted_at IS NULL ORDER BY sequence, name`, stationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}
