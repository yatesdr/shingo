package store

import "fmt"

// AllocateInventoryDeltaSeq returns the next SequenceID for an inventory-delta
// scope and the scope's running net after adding netAdd, in one UPSERT on
// (scope_kind, scope_key, epoch). scopeKey is the key Core's dedup table uses
// (the BinID as text); a new epoch (a bin load) starts the seq at 1 and the net
// at 0. net is the signed sum of every delta flushed for the scope, so Core,
// applying it less what it has applied, heals a lost, reordered or muted
// message with the next. The caller passes only what the row has not absorbed:
// a flush whose outbox INSERT fails after this has burned the seq and added its
// delta (accumulator.flushBins). Rows are durable; old epochs are not swept.
// PIN: TestRunningNet_AllocateSeqIsOneStatement
// PIN: TestRunningNet_FailedEnqueueDoesNotDoubleTheNet
func (db *DB) AllocateInventoryDeltaSeq(scopeKind, scopeKey string, epoch, netAdd int64) (seq, net int64, err error) {
	err = db.QueryRow(`
		INSERT INTO inventory_delta_seq (scope_kind, scope_key, epoch, next_seq, net, updated_at)
		VALUES (?, ?, ?, 1, ?, datetime('now'))
		ON CONFLICT (scope_kind, scope_key, epoch)
		DO UPDATE SET next_seq = next_seq + 1, net = net + excluded.net, updated_at = datetime('now')
		RETURNING next_seq, net`,
		scopeKind, scopeKey, epoch, netAdd,
	).Scan(&seq, &net)
	if err != nil {
		return 0, 0, fmt.Errorf("allocate inventory_delta_seq scope=%s/%s epoch=%d: %w",
			scopeKind, scopeKey, epoch, err)
	}
	return seq, net, nil
}

// AllocateInventoryLevelSeq returns the next SequenceID for a scope whose
// messages carry a whole level rather than a delta (a lineside pile's row), so
// there is no running net to advance: the level itself is what heals a lost or
// reordered message. One UPSERT on the same table and key shape as the bin
// scopes, at epoch 0.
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
