// Package audit holds audit-log persistence for shingo-core: the audit_log
// rows and the bin UOP ledger, its exceptions ledger and daily roll-up. The
// outer store/ keeps one-line delegate methods on *store.DB; callers name
// audit.Entry directly.
package audit

import (
	"database/sql"

	"shingocore/domain"
)

// Entry is the audit-log row entity. The struct is domain.AuditEntry, which
// the www handlers name; this alias keeps the audit.Entry name this package's
// helpers and service.AuditService use.
type Entry = domain.AuditEntry

// Append writes an audit-log row.
func Append(db BinUOPExecer, entityType string, entityID int64, action, oldValue, newValue, actor string) error {
	_, err := db.Exec(`INSERT INTO audit_log (entity_type, entity_id, action, old_value, new_value, actor) VALUES ($1, $2, $3, $4, $5, $6)`,
		entityType, entityID, action, oldValue, newValue, actor)
	return err
}

// List returns the most recent audit-log entries up to limit.
func List(db *sql.DB, limit int) ([]*Entry, error) {
	rows, err := db.Query(`SELECT id, entity_type, entity_id, action, old_value, new_value, actor, created_at FROM audit_log ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEntries(rows)
}

// ListForEntity returns all audit-log entries for one entity.
func ListForEntity(db *sql.DB, entityType string, entityID int64) ([]*Entry, error) {
	rows, err := db.Query(`SELECT id, entity_type, entity_id, action, old_value, new_value, actor, created_at FROM audit_log WHERE entity_type=$1 AND entity_id=$2 ORDER BY id DESC`, entityType, entityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEntries(rows)
}

// ListForAction returns every audit-log entry of one action on one entity
// type, oldest first: one statement for a page that marks each entity the
// action touched.
func ListForAction(db *sql.DB, entityType, action string) ([]*Entry, error) {
	rows, err := db.Query(`SELECT id, entity_type, entity_id, action, old_value, new_value, actor, created_at FROM audit_log WHERE entity_type=$1 AND action=$2 ORDER BY id`, entityType, action)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEntries(rows)
}

func scanEntries(rows *sql.Rows) ([]*Entry, error) {
	var entries []*Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.EntityType, &e.EntityID, &e.Action, &e.OldValue, &e.NewValue, &e.Actor, &e.CreatedAt); err != nil {
			return nil, err
		}
		entries = append(entries, &e)
	}
	return entries, rows.Err()
}
