package uop

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"

	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/bins"
	"shingocore/store/stationlog"
)

// invDeltaScopeBucketLevel is the inventory_delta_dedup scope_kind of a pile
// level. The Edge writes the same value, so both sides spell it from protocol.
const invDeltaScopeBucketLevel = protocol.InvDeltaScopeBucketLevel

// ErrInventoryDeltaSkipped indicates a pile level was not applied and that
// this is not a failure: it was at or below its scope's high-water mark (a
// duplicate or a late level). ApplyLinesideBucketLevel wraps it with the seqs,
// for the log. Callers treat it as a skip (messaging.CoreDataService logs it
// at debug), not a failure.
var ErrInventoryDeltaSkipped = errors.New("inventory delta skipped")

// ManifestClearer is the part of service.BinManifestService the count from a
// station's log calls on its own transaction (CountedTx): the capture clear
// when a capture leaves the cart's count at or below zero. It takes the
// caller's *sql.Tx, so its write commits or rolls back with the count
// (docs/uop-architecture.md, "Manifest-clearing trigger"). It lives here
// because service imports uop.
type ManifestClearer interface {
	// ClearForReuseAtTx clears the bin's manifest and starts its next
	// generation, returning it; its declaration is anchored at at, a row of a
	// station's log, or as a count made at Core for nil. clearCaptured passes
	// a nil binTypeID and a nil held (the bin's own count is the ledger's) and
	// discards the generation, which the clear announces itself.
	ClearForReuseAtTx(tx *sql.Tx, binID int64, binTypeID *int64, op, source string, by protocol.Declarer,
		at *audit.LogAnchor, held *int) (int64, error)
}

// InventoryDeltaService applies the Edge's LinesideBucketLevel envelopes to
// Core's lineside_buckets mirror, ordered in each pile's own
// inventory_delta_dedup scope, and runs the effects of the count from a
// station's log (CountedTx). A nil binManifest turns off the capture clear;
// the composition roots (engine, messaging) pass one.
type InventoryDeltaService struct {
	db          *store.DB
	binManifest ManifestClearer
}

// NewInventoryDeltaService constructs the service. binManifest may be nil (see
// InventoryDeltaService).
func NewInventoryDeltaService(db *store.DB, binManifest ManifestClearer) *InventoryDeltaService {
	return &InventoryDeltaService{db: db, binManifest: binManifest}
}

// producedStroke is a produce stroke as its bind reads it: the cart, its
// label and count before the stroke, the stroke's part and parts, and its
// name in the log line (the log row's era and id).
type producedStroke struct {
	bin          int64
	have, part   string
	before, made int
	name         string
}

// bindProduced is a produce stroke's bind (CountedTx): the press names what
// fills the cart, so a label disagreement does not freeze the count. At count 0
// it binds quietly (payload_bound_first_delta, metadata the old label); with
// parts aboard it rebinds and flags a recount (payload_rebound_with_inventory,
// also the parts aboard and the stroke's). The rows name no stroke, and their
// source strings are the deleted delta applier's, kept so the ledger's ops read
// as one population across the cutover. It does not bump delta_epoch. Returns
// the payload after: the part, else the label.
// PIN: TestCountFromLog_EachEffectWritesTheApplierRows
func bindProduced(tx *sql.Tx, station string, p producedStroke) (string, error) {
	if p.part == "" || p.part == p.have {
		return p.have, nil
	}
	op, source := audit.OpPayloadBoundFirstDelta, "service/inventory_delta_service.go:firstDeltaBind"
	produced := bins.Produced{}
	meta := map[string]any{"old_payload": p.have}
	if p.before != 0 {
		op, source = audit.OpPayloadReboundWithInventory, "service/inventory_delta_service.go:reboundWithInventory"
		// The anomaly rides the rebind's UPDATE: a write on s.db here would
		// block on this transaction's own row lock.
		produced.FlagAnomaly = true
		meta["inventory_at_rebind"], meta["delta"] = p.before, p.made
	}
	if err := bins.RecordProducedTx(tx, p.bin, p.part, produced); err != nil {
		return "", fmt.Errorf("bind payload %q onto bin=%d (%s): %w", p.part, p.bin, op, err)
	}
	metadata, err := json.Marshal(meta)
	if err != nil {
		return "", fmt.Errorf("marshal %s audit metadata bin=%d: %w", op, p.bin, err)
	}
	if err := audit.AppendBinUOPOverride(tx, p.bin, p.before, p.before, op, source, nil, p.part, "", station, metadata); err != nil {
		return "", err
	}
	if p.before != 0 {
		log.Printf("produce stroke payload REBOUND with inventory bin=%d %q→%q units_aboard=%d %s — counting continues; bin flagged for cycle count",
			p.bin, p.have, p.part, p.before, p.name)
	}
	return p.part, nil
}

// crossZero keeps a cart's negative crossings (bin_uop_exception) for the
// count from the log (CountedTx): a count from >= 0 to < 0 opens one, its
// detail the caller's record of what moved the count; one from < 0 to >= 0
// recovers it and folds its deepest; a continuation writes nothing. The op
// stays the deleted delta applier's "bin_uop_delta", so the ledger's crossings
// read as one population. The log's rows age out (docs/data-model.md); these
// do not.
// PIN: TestExceptionLedger_CrossingAndRecoveryLifecycle
// PIN: TestCountFromLog_EachEffectWritesTheApplierRows
func crossZero(tx *sql.Tx, binID int64, station, payload string, before, after int, detail []byte) error {
	switch {
	case before >= 0 && after < 0:
		return audit.AppendBinUOPException(tx, audit.ExcNegativeCrossing, binID, payload, "", station, nil,
			clock.Now().UTC(), &before, &after, nil, nil, "bin_uop_delta", detail)
	case before < 0 && after >= 0:
		return audit.RecoverBinUOPOpenCrossing(tx, binID, clock.Now().UTC())
	}
	return nil
}

// clearCaptured clears a cart a capture left at or below zero (CountedTx), in
// the caller's transaction, its count already written (ClearForReuseAtTx:
// released_capture_empty, or released_overpack below zero), declared at at,
// the capture's row. The clear announces the new generation itself
// (bumpEpoch). DeclaredByLifecycle: Core concluded it empty, so the station
// binds no empty slot to it. The source string is the deleted delta applier's,
// kept as bindProduced keeps its.
// PIN: TestCountFromLog_EachEffectWritesTheApplierRows
func (s *InventoryDeltaService) clearCaptured(tx *sql.Tx, binID int64, at *audit.LogAnchor) error {
	if _, err := s.binManifest.ClearForReuseAtTx(tx, binID, nil, audit.OpReleasedCaptureEmpty,
		"service/inventory_delta_service.go:ApplyBinUOPDelta", protocol.DeclaredByLifecycle, at, nil); err != nil {
		return fmt.Errorf("clear manifest on capture_reduction zero bin=%d: %w", binID, err)
	}
	return nil
}

// CountedTx runs, in the log apply's transaction, the effects of a change
// the count from a station's log made (stationlog.Effects), the ones the
// deleted delta applier ran beside an applied delta: a produce stroke's
// bind (bindProduced), a crossing (crossZero, its detail the row's side,
// parts and key), and a capture's clear at or below zero (clearCaptured,
// declared at the capture's row). A cutover row's carry writes its one
// ledger row (carried) and its crossing. A nil binManifest clears nothing.
// The bins feed is told of a clear after the commit by the page's caller
// (stationlog.Counted.Cleared).
// PIN: TestCountFromLog_EachEffectWritesTheApplierRows
// PIN: TestCountFromLog_TheCarryWritesOneRowPerScopeThatMovedACount
func (s *InventoryDeltaService) CountedTx(tx *sql.Tx, c stationlog.Change) (stationlog.Effected, error) {
	out := stationlog.Effected{Payload: c.Payload}
	part := c.Part
	if c.Kind == stationlog.KindCutover {
		if err := carried(tx, c); err != nil {
			return stationlog.Effected{}, err
		}
		part = c.Payload
	}
	if c.Reason == protocol.ReasonProduceTick {
		bound, err := bindProduced(tx, c.Station, producedStroke{bin: c.Cart, have: c.Payload, part: c.Part,
			before: c.Before, made: c.After - c.Before, name: fmt.Sprintf("row %d/%d", c.Era, c.ID)})
		if err != nil {
			return stationlog.Effected{}, err
		}
		out.Payload = bound
	}
	detail, err := json.Marshal(map[string]any{"reason": c.Reason, "delta": c.After - c.Before, "kind": c.Kind,
		"era": c.Era, "id": c.ID})
	if err != nil {
		return stationlog.Effected{}, fmt.Errorf("marshal crossing detail bin=%d: %w", c.Cart, err)
	}
	if err := crossZero(tx, c.Cart, c.Station, part, c.Before, c.After, detail); err != nil {
		return stationlog.Effected{}, err
	}
	if c.Reason == protocol.ReasonCaptureReduction && c.After <= 0 && s.binManifest != nil {
		if err := s.clearCaptured(tx, c.Cart, &audit.LogAnchor{Station: c.Station, Era: c.Era, ID: c.ID}); err != nil {
			return stationlog.Effected{}, err
		}
		out.Payload, out.Cleared = "", true
	}
	return out, nil
}

// carried writes the one ledger row of a cutover row's carry onto a cart
// (cutover_carry): the count before and after it, the cart's payload and node,
// the station, and the cutover row's key in detail (its body holds the
// scope). Two statements.
func carried(tx *sql.Tx, c stationlog.Change) error {
	var node sql.NullInt64
	if err := tx.QueryRow(`SELECT node_id FROM bins WHERE id = $1`, c.Cart).Scan(&node); err != nil {
		return fmt.Errorf("read the node of carried bin=%d: %w", c.Cart, err)
	}
	detail, err := json.Marshal(map[string]int64{"era": c.Era, "id": c.ID})
	if err != nil {
		return fmt.Errorf("marshal carry detail bin=%d: %w", c.Cart, err)
	}
	ctx := audit.BinUOPContext{StationUID: c.Station, Detail: detail}
	if node.Valid {
		ctx.NodeID = &node.Int64
	}
	before := c.Before
	return audit.AppendBinUOP(tx, c.Cart, &before, c.After, audit.OpCutoverCarry, "store/stationlog/cutover.go:carry", nil,
		c.Payload, "", ctx)
}

// ApplyLinesideBucketLevel sets Core's mirror of one lineside pile row
// (core_node_name, payload_code, state) to the Edge's level, deleting it at 0;
// the Edge is a pile's only writer, so a lost level is replaced by the next.
// The dedup row is per station (SequenceID is the Edge's counter); the pile row
// is not, and station rides along as the last reporter. A level at or below
// the row's high-water seq is skipped (ErrInventoryDeltaSkipped, wrapped)
// unless its window ends later than any applied: a restored Edge, whose level
// applies and re-anchors the seq. Drained on an active row writes one
// lineside_drain_ledger row. A core node name Core does not know is refused.
// PIN: TestBucketLevel_OneNodeOneRowAcrossStations, TestBucketLevel_RestoredEdgeAppliesAndReanchors,
// TestBucketLevel_DrainedWritesOneLedgerRow, TestBucketLevel_RefusesWhatItCannotPlace
func (s *InventoryDeltaService) ApplyLinesideBucketLevel(station string, l *protocol.LinesideBucketLevel) error {
	nodeID, err := s.validateBucketLevel(station, l)
	if err != nil {
		return err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	scopeKey := bucketLevelScopeKey(l.CoreNodeName, l.PayloadCode, l.State)
	applied, cur, err := claimBucketSequence(tx, station, scopeKey, l.SequenceID, l.WindowEnd)
	if err != nil {
		return err
	}
	if !applied {
		if !cur.wentBackward(l.SequenceID, l.WindowEnd) {
			return fmt.Errorf("%w: seq %d at or below last_seq %d: a duplicate or a late level",
				ErrInventoryDeltaSkipped, l.SequenceID, cur.lastSeq)
		}
		if err := reanchorBucketSequence(tx, station, scopeKey, l.SequenceID, l.WindowEnd); err != nil {
			return err
		}
		log.Printf("LinesideBucketLevel EDGE RESTORED station=%s node=%s payload=%s state=%s seq=%d last_seq=%d "+
			"window_end=%s applied_window_end=%s — the station's counter went backward; level applied, seq re-anchored",
			station, l.CoreNodeName, l.PayloadCode, l.State, l.SequenceID, cur.lastSeq,
			l.WindowEnd.Format(time.RFC3339Nano), cur.appliedWindowEnd.Time.Format(time.RFC3339Nano))
	}

	if err := setBucketLevel(tx, station, l); err != nil {
		return err
	}

	if l.Drained > 0 && l.State == protocol.LinesideBucketActive {
		if _, err := tx.Exec(`INSERT INTO lineside_drain_ledger (node_id, payload_code, before_qty, after_qty)
			VALUES ($1, $2, $3, $4)`,
			nodeID, l.PayloadCode, l.Qty+l.Drained, l.Qty); err != nil {
			return fmt.Errorf("audit lineside drain core_node_name=%q payload=%q: %w",
				l.CoreNodeName, l.PayloadCode, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit LinesideBucketLevel core_node_name=%q payload=%q state=%s: %w",
			l.CoreNodeName, l.PayloadCode, l.State, err)
	}
	return nil
}

// validateBucketLevel checks a level's fields and resolves its core node name
// to the node id the drain ledger records.
func (s *InventoryDeltaService) validateBucketLevel(station string, l *protocol.LinesideBucketLevel) (int64, error) {
	switch {
	case l == nil:
		return 0, fmt.Errorf("nil LinesideBucketLevel")
	case station == "":
		return 0, fmt.Errorf("LinesideBucketLevel missing station")
	case l.CoreNodeName == "":
		return 0, fmt.Errorf("LinesideBucketLevel missing core_node_name (station=%s payload=%q)", station, l.PayloadCode)
	case l.PayloadCode == "":
		return 0, fmt.Errorf("LinesideBucketLevel missing payload_code (station=%s core_node_name=%s)", station, l.CoreNodeName)
	case l.State != protocol.LinesideBucketActive && l.State != protocol.LinesideBucketStranded:
		return 0, fmt.Errorf("LinesideBucketLevel state %q is neither %q nor %q (station=%s core_node_name=%s payload=%q)",
			l.State, protocol.LinesideBucketActive, protocol.LinesideBucketStranded, station, l.CoreNodeName, l.PayloadCode)
	case l.Qty < 0 || l.Drained < 0:
		return 0, fmt.Errorf("LinesideBucketLevel qty %d / drained %d below zero (station=%s core_node_name=%s payload=%q)",
			l.Qty, l.Drained, station, l.CoreNodeName, l.PayloadCode)
	}
	node, err := s.db.GetNodeByName(l.CoreNodeName)
	if err != nil {
		return 0, fmt.Errorf("LinesideBucketLevel core_node_name=%q does not resolve to a Core node (station=%s payload=%q): %w",
			l.CoreNodeName, station, l.PayloadCode, err)
	}
	return node.ID, nil
}

// setBucketLevel writes one level in one statement: a positive Qty upserts the
// row to it, 0 deletes the row. The conflict target is the physical pile, never
// the station, which rides along as the last reporter.
func setBucketLevel(tx *sql.Tx, station string, l *protocol.LinesideBucketLevel) error {
	var err error
	if l.Qty > 0 {
		_, err = tx.Exec(`INSERT INTO lineside_buckets (station_uid, core_node_name, payload_code, state, qty)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (core_node_name, payload_code, state)
			DO UPDATE SET qty = EXCLUDED.qty, station_uid = EXCLUDED.station_uid, updated_at = NOW()`,
			station, l.CoreNodeName, l.PayloadCode, string(l.State), l.Qty)
	} else {
		_, err = tx.Exec(`DELETE FROM lineside_buckets
			WHERE core_node_name=$1 AND payload_code=$2 AND state=$3`,
			l.CoreNodeName, l.PayloadCode, string(l.State))
	}
	if err != nil {
		return fmt.Errorf("set lineside bucket level core_node_name=%q payload=%q state=%s qty=%d: %w",
			l.CoreNodeName, l.PayloadCode, l.State, l.Qty, err)
	}
	return nil
}

// scopeCursor is Core's position in one pile level's scope before the level
// in hand: whether a dedup row exists, the highest seq applied, and the latest
// Edge-time window end applied.
type scopeCursor struct {
	found            bool
	lastSeq          int64
	appliedWindowEnd sql.NullTime
}

// wentBackward reports the rollback shape: a level at or below the scope's
// last applied seq whose window ends after every window applied. A duplicate
// carries the same window and a late or reordered level an earlier one; new
// levels under old seqs come from a station whose seq table went backward (a
// restore or a reinstall). PIN: TestBucketLevel_RestoredEdgeAppliesAndReanchors
//
// The wire time is truncated to Postgres's microsecond before comparing, or a
// duplicate's nanoseconds would read as later than the stored copy of itself.
// A Pi clock stepped back by more than the backup's age hides a rollback (a
// miss, never a false alarm).
func (c scopeCursor) wentBackward(seq int64, windowEnd time.Time) bool {
	return c.found && seq <= c.lastSeq && c.appliedWindowEnd.Valid &&
		windowEnd.Truncate(time.Microsecond).After(c.appliedWindowEnd.Time)
}

// nullWindowEnd is the window end as the dedup row stores it: NULL for a
// message that carried none.
func nullWindowEnd(t time.Time) sql.NullTime {
	return sql.NullTime{Time: t, Valid: !t.IsZero()}
}

// claimBucketSequence advances a pile level's dedup row (epoch 0) past seq and
// returns the cursor as it stood before, read in a CTE beside the UPSERT in the
// same statement. Seq only: a level replaces the row, so it carries no net.
// No row lock precedes it, because a pile may have no row to lock. Core reads the orders topic on one reader, so two applies for one
// scope should not overlap (TestCoreReadsTheOrdersTopicOnOneReader); if they
// did, an UPSERT that updated a row the snapshot lacked is refused rather than
// applied with a wrong cursor, and the row's next level carries the pile.
func claimBucketSequence(tx *sql.Tx, station, scopeKey string, seq int64, windowEnd time.Time) (bool, scopeCursor, error) {
	var (
		cur      scopeCursor
		inserted sql.NullBool
		lastSeq  sql.NullInt64
	)
	err := tx.QueryRow(`
		WITH prior AS (
			SELECT last_seq, applied_window_end FROM inventory_delta_dedup
			WHERE station_uid=$1 AND scope_kind=$2 AND scope_key=$3 AND epoch=0
		), up AS (
			INSERT INTO inventory_delta_dedup (station_uid, scope_kind, scope_key, epoch, last_seq, applied_window_end, updated_at)
			VALUES ($1, $2, $3, 0, $4, $5, NOW())
			ON CONFLICT (station_uid, scope_kind, scope_key, epoch)
			DO UPDATE SET last_seq = EXCLUDED.last_seq,
				applied_window_end = GREATEST(EXCLUDED.applied_window_end, inventory_delta_dedup.applied_window_end),
				updated_at = NOW()
			WHERE inventory_delta_dedup.last_seq < EXCLUDED.last_seq
			RETURNING (xmax = 0) AS inserted
		)
		SELECT (SELECT inserted FROM up), (SELECT last_seq FROM prior), (SELECT applied_window_end FROM prior)`,
		station, invDeltaScopeBucketLevel, scopeKey, seq, nullWindowEnd(windowEnd)).
		Scan(&inserted, &lastSeq, &cur.appliedWindowEnd)
	if err != nil {
		return false, cur, fmt.Errorf("dedup upsert station=%s scope=%s/%s seq=%d: %w",
			station, invDeltaScopeBucketLevel, scopeKey, seq, err)
	}
	cur.found, cur.lastSeq = lastSeq.Valid, lastSeq.Int64
	if inserted.Valid && !inserted.Bool && !cur.found {
		return false, cur, fmt.Errorf("dedup upsert station=%s scope=%s/%s seq=%d: the row appeared under a concurrent apply; "+
			"not applied, the row's next level carries the pile", station, invDeltaScopeBucketLevel, scopeKey, seq)
	}
	return inserted.Valid, cur, nil
}

// reanchorBucketSequence moves a level scope's dedup row DOWN to a restored
// Edge's seq and window, so that Edge's next levels, numbered from where its
// restored counter stands, apply. Only for the wentBackward shape: a lower seq
// with a later window.
func reanchorBucketSequence(tx *sql.Tx, station, scopeKey string, seq int64, windowEnd time.Time) error {
	if _, err := tx.Exec(`UPDATE inventory_delta_dedup
		SET last_seq = $4, applied_window_end = $5, updated_at = NOW()
		WHERE station_uid=$1 AND scope_kind=$2 AND scope_key=$3 AND epoch=0`,
		station, invDeltaScopeBucketLevel, scopeKey, seq, nullWindowEnd(windowEnd)); err != nil {
		return fmt.Errorf("re-anchor dedup station=%s scope=%s/%s seq=%d: %w",
			station, invDeltaScopeBucketLevel, scopeKey, seq, err)
	}
	return nil
}

// bucketLevelScopeKey builds the dedup scope_key for a LinesideBucketLevel:
// "<CoreNodeName>|<PayloadCode>|<State>", the key the Edge allocates the seq
// under (protocol.InvDeltaScopeBucketLevel). Stable: a rename on one side
// alone silently stops ordering the levels.
func bucketLevelScopeKey(coreNodeName, payloadCode string, state protocol.LinesideBucketState) string {
	return coreNodeName + "|" + payloadCode + "|" + string(state)
}
