package store

// Delegate file: audit-log CRUD lives in store/audit/. This file
// preserves the *store.DB method surface so external callers don't need
// to change. AddBinNote stays here as a thin convenience wrapper —
// it crosses naming concerns ("bin" entity type) and is small enough to
// keep at the outer level rather than push into audit/.

import (
	"time"

	"shingocore/store/audit"
)

func (db *DB) AppendAudit(entityType string, entityID int64, action, oldValue, newValue, actor string) error {
	return audit.Append(db.DB, entityType, entityID, action, oldValue, newValue, actor)
}

func (db *DB) ListEntityAudit(entityType string, entityID int64) ([]*audit.Entry, error) {
	return audit.ListForEntity(db.DB, entityType, entityID)
}

// ListAuditByAction returns every audit-log entry of one action on one entity
// type, oldest first (audit.ListForAction).
func (db *DB) ListAuditByAction(entityType, action string) ([]*audit.Entry, error) {
	return audit.ListForAction(db.DB, entityType, action)
}

// AddBinNote appends a typed note to a bin's audit trail.
func (db *DB) AddBinNote(binID int64, noteType, message, actor string) error {
	return db.AppendAudit("bin", binID, "note:"+noteType, "", message, actor)
}

// PurgeOldBinUOPDelta deletes bin_uop_ledger delta rows older than the
// retention window (D6: 90 days). The exceptions ledger and the daily roll-up
// carry the permanent record; see audit.PurgeOldBinUOPDelta.
func (db *DB) PurgeOldBinUOPDelta(keepDays int, now time.Time) (int64, error) {
	return audit.PurgeOldBinUOPDelta(db.DB, keepDays, now)
}

// PurgeOldDeclarations is the retention of the counts declared for carts
// (audit.PurgeOldDeclarations).
func (db *DB) PurgeOldDeclarations(keepDays int, now time.Time) (int64, error) {
	return audit.PurgeOldDeclarations(db.DB, keepDays, now)
}
