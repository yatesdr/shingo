package store

// Delegate file: recovery_actions CRUD lives in store/recovery/.
// This file preserves the *store.DB method surface so external callers
// don't need to change.

import (
	"database/sql"

	"shingocore/store/recovery"
)

func (db *DB) RecordRecoveryAction(action, targetType string, targetID int64, detail, actor string) error {
	return recovery.RecordAction(db.DB, action, targetType, targetID, detail, actor)
}

// RecordRecoveryActionTx is RecordRecoveryAction in the transaction that made
// what it records.
func (db *DB) RecordRecoveryActionTx(tx *sql.Tx, action, targetType string, targetID int64, detail, actor string) error {
	return recovery.RecordAction(tx, action, targetType, targetID, detail, actor)
}

// ListOrderRecoveryActions returns the rows of one action on an order, newest
// first.
func (db *DB) ListOrderRecoveryActions(action string, orderID int64) ([]*recovery.Action, error) {
	return recovery.ListOrderActions(db.DB, action, orderID)
}

func (db *DB) ListRecoveryActions(limit int) ([]*recovery.Action, error) {
	return recovery.ListActions(db.DB, limit)
}
