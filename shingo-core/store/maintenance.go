package store

// Delegate file: the maintenance call-over record lives in store/maintenance/.
// The engine calls that package directly on db.DB, the way the confidence
// sampler calls robotconfidence.InsertBatch; these are the doors the read side
// uses.

import (
	"time"

	"shingocore/store/loaders"
	"shingocore/store/maintenance"
)

// MaintenanceSetup is the plant's call-over pick list; ok is false when none
// has been saved.
func (db *DB) MaintenanceSetup() (maintenance.Setup, bool, error) {
	return maintenance.GetSetup(db.DB)
}

// MaintenanceCalls lists calls made since, newest first.
func (db *DB) MaintenanceCalls(since time.Time, limit int) ([]maintenance.Call, error) {
	return maintenance.ListCalls(db.DB, since, limit)
}

// MaintenanceOpenCalls lists the robots out of service, oldest call first.
func (db *DB) MaintenanceOpenCalls() ([]maintenance.Call, error) {
	return maintenance.OpenCalls(db.DB)
}

// SetMaintenanceKioskKey writes the kiosk wall's write credential, creating
// the setup row if it does not exist yet.
func (db *DB) SetMaintenanceKioskKey(key string) error {
	return maintenance.SetKioskKey(db.DB, key)
}

// SetHoldLoaded writes the stage-2 hold's toggle and dwell through the
// loaders package's dedicated setter (v194's columns ride a setter, not the
// base write, on group_node_id's pattern).
func (db *DB) SetHoldLoaded(id int64, hold bool, dwell int) error {
	return loaders.SetHoldLoaded(db.DB, id, hold, dwell)
}
