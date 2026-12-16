package store

import "fmt"

// AllocateInventoryLevelSeq returns the next SequenceID for a scope whose
// messages carry a whole level rather than a delta (a lineside pile's row), so
// there is no running net to advance: the level itself is what heals a lost or
// reordered message. One UPSERT on (scope_kind, scope_key, epoch), at epoch 0.
// The table's bin scopes are no longer written or read: they hold the delta
// stream's last positions, which v72's cutover row carried into the log.
func (db *DB) AllocateInventoryLevelSeq(scopeKind, scopeKey string) (int64, error) {
	var seq int64
	err := db.QueryRow(`
		INSERT INTO inventory_delta_seq (scope_kind, scope_key, epoch, next_seq, updated_at)
		VALUES (?, ?, 0, 1, datetime('now'))
		ON CONFLICT (scope_kind, scope_key, epoch)
		DO UPDATE SET next_seq = next_seq + 1, updated_at = datetime('now')
		RETURNING next_seq`,
		scopeKind, scopeKey,
	).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("allocate inventory_delta_seq scope=%s/%s: %w", scopeKind, scopeKey, err)
	}
	return seq, nil
}
