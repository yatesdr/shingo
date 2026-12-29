package audit

import (
	"fmt"
	"time"
)

// bin_uop_exception.go — the permanent exceptions ledger: "how parts moved, and
// where the negatives are", captured at event time (about 140 events a day of
// the raw stream's 7,000) so the answer outlives the raw rows' retention. It
// keeps no retention (about 10 MB a year): bounding it would discard the cheap
// half and save nothing. If it must ever be bounded, bound the two diagnostic
// kinds (stale_epoch, payload_mismatch, most of the rows), not the negative
// crossings. The permanent reader (ListBinUOPDiscrepancies) reads this table,
// not the raw stream.

// Exception kinds. Stable strings — historical rows reference them.
const (
	// ExcNegativeCrossing: a counted stroke took a bin from >= 0 to < 0. The
	// crossing, not the continuation — a bin going further negative is the
	// same excursion, and deepest_uop/recovered_at carry the shape. This is
	// the durable kind: it should never be bounded or purged.
	ExcNegativeCrossing = "negative_crossing"
	// ExcStaleEpoch: a delta dropped for carrying a retired generation. The
	// dropped quantity lives in detail. Written only by the deleted delta
	// applier; historical rows carry it.
	ExcStaleEpoch = "stale_epoch"
	// ExcPayloadMismatch: a delta dropped for naming a payload the bin does
	// not hold. Detail carries both labels. Written only by the deleted delta
	// applier; historical rows carry it.
	ExcPayloadMismatch = "payload_mismatch"
	// ExcBoundary: an EpochBumpOps write, or one marked BinUOPContext.Boundary
	// — the row that retires one binding and starts the next. Diagnostic
	// context for every other kind (a
	// crossing directly after a boundary is the release-race shape) and the
	// join key the daily roll-up segments on.
	ExcBoundary = "boundary"
	// ExcEdgeRollback: a station's count stream went backward — a message at
	// or below the scope's last applied seq, with a window that ends after the
	// last applied one. On a bin: detail carries the seqs, the windows and the
	// nets, and an edge_rollback boundary follows. On a
	// bucket scope: bin_id is NULL (v127 made it nullable), the station,
	// payload and core node name are on the row and in detail, and nothing
	// follows — a bucket has no generation to start. Written only by the
	// deleted delta applier; historical rows carry it.
	ExcEdgeRollback = "edge_rollback"
	// ExcHoldDropped: an Edge dropped some or all of a produce seat's hold
	// (pending_uop_delta) without replaying it onto a bin, and said so on
	// inventory.hold_dropped (a subject protocol declares no longer; the
	// Edge records a drop as a hold_dropped row of its station log). bin_id is NULL (a hold has no carrier, the
	// v127 shape), payload_code the held part, actor who dropped it, op the
	// reason (a protocol.HoldDrop* constant), occurred_at the Edge's time, and
	// detail {node, qty, reason, order_id, msg_id}, the station in station_uid
	// (v185 moved it out of detail). Not recovered: recovered_at stays NULL.
	// Nothing writes it now and nothing reads the rows; the rows written
	// before carry it.
	ExcHoldDropped = "hold_dropped"
)

// AppendBinUOPException records one exception at event time, on the caller's
// transaction — the same contract as AppendBinUOP. deepestUOP and recoveredAt
// are only meaningful for negative_crossing rows written by the recovery
// updater; the event-time writer passes nil and the backfill/recovery paths
// fill them (deepest folds continuations; recovered_at is set when the bin
// next reads >= 0).
//
// detail may be nil; it is the applier's metadata blob verbatim when present.
// occurredAt is required — an exception without a timestamp is not an
// exception.
func AppendBinUOPException(execer BinUOPExecer, kind string, binID int64, payloadCode, actor, stationUID string, epochSeq *int64, occurredAt time.Time, beforeUOP, afterUOP, deepestUOP *int, recoveredAt *time.Time, op string, detail []byte) error {
	var epoch any
	if epochSeq != nil {
		epoch = *epochSeq
	}
	var before any
	if beforeUOP != nil {
		before = *beforeUOP
	}
	var after any
	if afterUOP != nil {
		after = *afterUOP
	}
	var deepest any
	if deepestUOP != nil {
		deepest = *deepestUOP
	}
	var recovered any
	if recoveredAt != nil {
		recovered = *recoveredAt
	}
	var det any
	if len(detail) > 0 {
		det = []byte(detail)
	}
	if occurredAt.IsZero() {
		return fmt.Errorf("append bin_uop_exception bin=%d kind=%s: occurred_at is required", binID, kind)
	}
	if _, err := execer.Exec(`INSERT INTO bin_uop_exception
		(kind, bin_id, payload_code, actor, station_uid, epoch_seq, occurred_at, before_uop, after_uop,
		 deepest_uop, recovered_at, op, detail)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		kind, binID, payloadCode, actor, stationUID, epoch, occurredAt.UTC(), before, after,
		deepest, recovered, op, det); err != nil {
		return fmt.Errorf("append bin_uop_exception bin=%d kind=%s: %w", binID, kind, err)
	}
	return nil
}

// NextBinUOPEpochSeq returns the epoch_seq the next boundary row for one bin
// should carry: the count of boundary rows already written for it. The
// migration backfill numbers boundaries 1..n by the same count over the raw
// stream, so continuing that numbering at runtime is what keeps epoch_seq a
// stable epoch identifier after the raw stream ages out of the retention
// window — a NULL here would strand boundary rows out of any epoch.
func NextBinUOPEpochSeq(execer BinUOPExecer, binID int64) (int64, error) {
	var seq int64
	if err := execer.QueryRow(`SELECT count(*) FROM bin_uop_exception
		WHERE bin_id = $1 AND kind = $2`, binID, ExcBoundary).Scan(&seq); err != nil {
		return 0, fmt.Errorf("next epoch seq bin=%d: %w", binID, err)
	}
	return seq + 1, nil
}

// RecoverBinUOPOpenCrossing closes the still-open negative_crossing for one
// bin when a delta, or a change the count from a station's log made, lands it
// back at >= 0: a plain UPDATE, since a bin should have one open excursion.
// deepest is the excursion's floor: the crossing's own after_uop (its stroke
// is stamped at its transaction's start, before occurred_at) and every count
// since (the raw stream's after_uop while it lasts, the log's core_count; a
// row counted in the recovery's own page has none yet).
// PIN: TestExceptionLedger_CrossingAndRecoveryLifecycle
// PIN: TestExceptionLedger_DeepestIsTheCrossingsOwnWhereTheExcursionRises
// PIN: TestCountFromLog_EachEffectWritesTheApplierRows
func RecoverBinUOPOpenCrossing(execer BinUOPExecer, binID int64, recoveredAt time.Time) error {
	if _, err := execer.Exec(`
		UPDATE bin_uop_exception e
		SET deepest_uop = LEAST(e.after_uop, (
		        SELECT MIN(d.after_uop) FROM bin_uop_ledger d
		        WHERE d.bin_id = e.bin_id AND d.applied_at >= e.occurred_at
		          AND d.applied_at <= $2), (
		        SELECT MIN(v.core_count) FROM station_log_verdicts v
		        WHERE v.cart = e.bin_id AND v.core_count IS NOT NULL
		          AND COALESCE(v.settled_at, v.decided_at) >= e.occurred_at
		          AND COALESCE(v.settled_at, v.decided_at) <= $2)),
		    recovered_at = $2
		WHERE e.bin_id = $1 AND e.kind = $3 AND e.recovered_at IS NULL`,
		binID, recoveredAt.UTC(), ExcNegativeCrossing); err != nil {
		return fmt.Errorf("recover open crossing bin=%d: %w", binID, err)
	}
	return nil
}
