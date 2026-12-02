package store

// shifts.go: the *DB doors onto store/shifts.

import "shingoedge/store/shifts"

// ListShifts returns all shifts ordered by shift_number.
func (db *DB) ListShifts() ([]shifts.Shift, error) {
	return shifts.List(db.DB)
}

// UpsertShift inserts a shift, or updates the one with its shift_number in
// place.
func (db *DB) UpsertShift(shiftNumber int, name, startTime, endTime string) error {
	return shifts.Upsert(db.DB, shiftNumber, name, startTime, endTime)
}

// DeleteShift removes a shift by shift_number.
func (db *DB) DeleteShift(shiftNumber int) error {
	return shifts.Delete(db.DB, shiftNumber)
}
