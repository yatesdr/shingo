// Package maintenance stores the maintenance call-over's setup and record
// (migration v192, was the air-knife cleaning's v158): the move points and
// battery floor a call-over picks from, and a row per call-over - a person
// sent a robot to a move point and it stays out of service until released.
//
// Pure SQL on *sql.DB. The engine (engine/maintenance.go) calls it directly,
// the way the confidence sampler calls robotconfidence.InsertBatch; the read
// side reaches it through the delegates in store/maintenance.go.
package maintenance

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Retention is how long a call row is kept.
const Retention = 90 * 24 * time.Hour

// Setup is the plant's call-over pick list: the move points a call-over may
// name, the battery floor under which a robot is not called over, and the
// kiosk key the wall page's writes present instead of a session. KioskKey is
// the setup's secret: it reaches the wall page once, via the Kiosk link, and
// never rides a public read.
type Setup struct {
	Points     []string
	MinBattery int
	KioskKey   string
	UpdatedAt  time.Time
}

// GetSetup reads the setup row. ok is false when no setup has ever been
// saved, which is every plant until someone saves one.
//
// points comes back through array_to_json rather than as a Postgres array
// literal: a point name is the fleet's, and nothing promises it is free of the
// commas and quotes a literal would have to be parsed around.
func GetSetup(db *sql.DB) (Setup, bool, error) {
	var (
		s      Setup
		points string
	)
	err := db.QueryRow(`SELECT array_to_json(points)::text, min_battery, kiosk_key, updated_at
		FROM maintenance_setup WHERE id = 1`).
		Scan(&points, &s.MinBattery, &s.KioskKey, &s.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Setup{}, false, nil
	}
	if err != nil {
		return Setup{}, false, fmt.Errorf("maintenance setup: %w", err)
	}
	if err := json.Unmarshal([]byte(points), &s.Points); err != nil {
		return Setup{}, false, fmt.Errorf("maintenance setup points: %w", err)
	}
	if s.Points == nil {
		s.Points = []string{}
	}
	return s, true, nil
}

// SaveSetup writes the setup row, replacing whatever was there, and stamps
// updated_at. Validation is the caller's (engine.SaveMaintenanceSetup): this
// stores what it is given.
func SaveSetup(db *sql.DB, s Setup) error {
	points := s.Points
	if points == nil {
		points = []string{}
	}
	_, err := db.Exec(`INSERT INTO maintenance_setup
			(id, points, min_battery, updated_at)
		VALUES (1, $1, $2, now())
		ON CONFLICT (id) DO UPDATE SET
			points = EXCLUDED.points, min_battery = EXCLUDED.min_battery,
			updated_at = EXCLUDED.updated_at`,
		points, s.MinBattery)
	if err != nil {
		return fmt.Errorf("maintenance setup save: %w", err)
	}
	return nil
}

// SetKioskKey writes the kiosk key, creating the setup row if it does not
// exist yet (a plant can rotate a key before ever saving points). An empty
// key is no key: the doors then demand a session.
func SetKioskKey(db *sql.DB, key string) error {
	_, err := db.Exec(`INSERT INTO maintenance_setup (id, points, min_battery, kiosk_key, updated_at)
		VALUES (1, '{}'::text[], 25, $1, now())
		ON CONFLICT (id) DO UPDATE SET kiosk_key = EXCLUDED.kiosk_key, updated_at = EXCLUDED.updated_at`,
		key)
	if err != nil {
		return fmt.Errorf("maintenance kiosk key save: %w", err)
	}
	return nil
}

// Call is one call-over: a person sent a robot to a move point and the robot
// stays out of service until released. ReleasedAt nil is in maintenance.
type Call struct {
	ID            int64
	VehicleID     string
	Point         string
	VendorOrderID string
	CalledBy      string
	CalledAt      time.Time
	ReleasedBy    string
	ReleasedAt    *time.Time
}

const callCols = `id, vehicle_id, point, vendor_order_id, called_by, called_at, released_by, released_at`

func scanCalls(rows *sql.Rows) ([]Call, error) {
	defer rows.Close()
	out := []Call{}
	for rows.Next() {
		var (
			c          Call
			releasedBy sql.NullString
		)
		if err := rows.Scan(&c.ID, &c.VehicleID, &c.Point, &c.VendorOrderID, &c.CalledBy,
			&c.CalledAt, &releasedBy, &c.ReleasedAt); err != nil {
			return nil, err
		}
		c.ReleasedBy = releasedBy.String
		out = append(out, c)
	}
	return out, rows.Err()
}

// RecordCall stores a call the fleet has accepted, open. inMaintenance is
// false when the robot was already out - the partial unique index
// (uq_maintenance_calls_open) refuses a second open call per robot, and a
// refused insert is a double call, not a failure: the caller reports it.
func RecordCall(db *sql.DB, vehicleID, point, vendorOrderID, calledBy string, at time.Time) (id int64, inMaintenance bool, err error) {
	err = db.QueryRow(`INSERT INTO maintenance_calls (vehicle_id, point, vendor_order_id, called_by, called_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (vehicle_id) WHERE released_at IS NULL DO NOTHING
		RETURNING id`,
		vehicleID, point, vendorOrderID, calledBy, at).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("maintenance record call: %w", err)
	}
	return id, true, nil
}

// InMaintenance reads whether a robot is out of service: an open call.
func InMaintenance(db *sql.DB, vehicleID string) (bool, error) {
	var open bool
	err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM maintenance_calls
		WHERE vehicle_id = $1 AND released_at IS NULL)`, vehicleID).Scan(&open)
	if err != nil {
		return false, fmt.Errorf("maintenance in-maintenance: %w", err)
	}
	return open, nil
}

// Release closes a robot's open call. closed is false when the robot was not
// in maintenance (a second release, or a call-over that never recorded) -
// nothing is written twice.
func Release(db *sql.DB, vehicleID, releasedBy string, at time.Time) (bool, error) {
	res, err := db.Exec(`UPDATE maintenance_calls
		SET released_at = $2, released_by = $3
		WHERE vehicle_id = $1 AND released_at IS NULL`, vehicleID, at, releasedBy)
	if err != nil {
		return false, fmt.Errorf("maintenance release: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// OpenCalls lists the robots out of service, oldest call first.
func OpenCalls(db *sql.DB) ([]Call, error) {
	rows, err := db.Query(`SELECT ` + callCols + ` FROM maintenance_calls
		WHERE released_at IS NULL ORDER BY called_at`)
	if err != nil {
		return nil, fmt.Errorf("maintenance open calls: %w", err)
	}
	return scanCalls(rows)
}

// ListCalls returns the calls made at or after since, newest first, at most
// limit.
func ListCalls(db *sql.DB, since time.Time, limit int) ([]Call, error) {
	rows, err := db.Query(`SELECT `+callCols+` FROM maintenance_calls
		WHERE called_at >= $1 ORDER BY called_at DESC LIMIT $2`, since, limit)
	if err != nil {
		return nil, fmt.Errorf("maintenance list calls: %w", err)
	}
	return scanCalls(rows)
}

// PruneCalls deletes calls older than Retention, but only when the oldest row
// is a day past it - the once-a-day condition the cleaning prune used, so the
// delete runs at most daily on any restart pattern. An OPEN call never prunes
// (released_at IS NULL): the row is the robot's out-of-service state, and a
// robot whose call is deleted while it sits at its point comes back to work
// with no record.
func PruneCalls(db *sql.DB, now time.Time) (int64, error) {
	cutoff := now.Add(-Retention)
	res, err := db.Exec(`DELETE FROM maintenance_calls
		WHERE called_at < $1 AND released_at IS NOT NULL
		  AND (SELECT min(called_at) FROM maintenance_calls) < $2`,
		cutoff, cutoff.Add(-24*time.Hour))
	if err != nil {
		return 0, fmt.Errorf("maintenance prune: %w", err)
	}
	return res.RowsAffected()
}
