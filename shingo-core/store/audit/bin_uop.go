package audit

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"shingo/protocol/clock"

	"shingocore/store/stationlog"
)

// Standard op tags for bin_uop_ledger.op. Stable strings — historical
// rows reference these, so a rename should come with a migration.
const (
	OpSetForProduction        = "set_for_production"
	OpClearForReuse           = "clear_for_reuse"
	OpClearAndClaim           = "clear_and_claim"
	OpSyncUOPAndClaim         = "sync_uop_and_claim"
	OpSyncUOP                 = "sync_uop"
	OpReleasedEmpty           = "released_empty"
	OpReleasedPartial         = "released_partial"
	OpReleasedEmptyFallback   = "released_empty_fallback"
	OpReleasedPartialFallback = "released_partial_fallback"

	// OpManifestConfirmed tags the operator/automated confirm step that sets
	// bins.manifest_confirmed + loaded_at, so the confirm leaves a row. detail
	// JSONB carries {"loaded_at": …}; after_uop = the bin's uop at confirm time
	// (no count change — it records the lifecycle event, not a UOP write).
	OpManifestConfirmed = "manifest_confirmed"

	// OpManifestUnconfirmed tags Unconfirm, confirm's inverse: the bin leaves
	// the confirmed (drain-eligible) population. Same shape as
	// OpManifestConfirmed — after_uop is the bin's unchanged count.
	OpManifestUnconfirmed = "manifest_unconfirmed"

	// OpReleasedCaptureEmpty tags the manifest-clear that fires
	// when a capture counted from a station's log drives uop_remaining
	// to zero (uop's clearCaptured) — the PULL PARTS LINESIDE path. Distinct
	// from OpReleasedEmpty (the explicit RELEASE EMPTY button) so
	// audit consumers can tell apart "operator confirmed empty
	// outright" from "operator pulled parts and the bin was empty
	// after the math."
	OpReleasedCaptureEmpty = "released_capture_empty"

	// OpCycleCount tags an operator-driven cycle count from the Bins
	// admin page. before_uop / suggested_uop carries the system's
	// expected count (what bins.uop_remaining read just before the
	// operator's number); after_uop carries the value the operator
	// submitted. Discrepancy = operator override of the system count;
	// agreement = system was right and the count just confirms it.
	OpCycleCount = "cycle_count"

	// OpCycleCountOverCapacity tags a cycle count whose value exceeded the
	// payload's UOP capacity. The count is still accepted (a bin can be
	// physically overpacked, or the capacity template is mis-set), but this
	// distinct row flags it: suggested_uop carries the payload's capacity,
	// after_uop the operator's count, and metadata {count, capacity} makes a
	// persistent over-capacity pattern — the mis-set-config signal — trendable.
	OpCycleCountOverCapacity = "cycle_count_over_capacity"

	// OpReleasedUnderpack tags a release where the operator declared
	// the bin physically empty before the tracked count reached zero
	// (bin labeled 1200 actually held 1190; cell starves at runtime=10).
	// Wire shape mirrors RELEASE EMPTY (RemainingUOP = &0; manifest
	// cleared) but the audit op is distinct so forensics can trend
	// missing-inventory patterns separately from the
	// system-and-operator-agreed-empty case. before_uop carries the
	// system's expected count at click time; after_uop = 0; the gap
	// (before_uop - after_uop) is the missing-inventory delta.
	OpReleasedUnderpack = "released_underpack"

	// OpReleasedOverpack tags a release of a cart the line drew past its
	// count (an overpack, or parts came off after it read 0):
	// one that declared a count below 0 (the Edge declares what the seat
	// reads), or one released empty while Core read the bin below 0. Core
	// writes 0, as for any count at or below 0; the op is the note, nothing
	// else differs. The row: before_uop the bin's count, after_uop 0, detail
	// {"declared": D, "overpack": N}. The bins page's timeline reads
	// "released at 0 (overpack N)". A release declaration like
	// released_empty: it fences the stream and bumps only unfenced.
	OpReleasedOverpack = "released_overpack"

	// Operator override observations at release time. These
	// are not bin writes; they record that the operator submitted a
	// value different from what the system would have suggested at
	// modal-open. before_uop holds the system-suggested value (the
	// runtime / manifest snapshot) and after_uop holds the operator's
	// submitted value. The metadata column carries the disposition kind
	// for cross-row context. One row per overridden part for pull_parts
	// (payload_code = part_number); one row total for release_partial
	// (payload_code = bin's payload code).
	OpOperatorOverridePullParts      = "operator_override_pull_parts"
	OpOperatorOverrideReleasePartial = "operator_override_release_partial"

	// OpStaleEpochDropped tags a BinUOPDelta the applier dropped because its
	// wire epoch was below the bin's current delta_epoch — i.e. the bin was
	// reset (load/clear/release) after Edge cached that epoch, so the delta
	// belongs to a retired delta-stream generation. An observation row (no
	// paired bin write, before_uop == after_uop): the count is unchanged, but
	// the dropped quantity is recorded so it surfaces in the discrepancy view
	// instead of vanishing silently. metadata carries
	// {wire_epoch, bin_epoch, sequence_id, delta}. Written only by the deleted
	// delta applier; historical rows carry it.
	OpStaleEpochDropped = "stale_epoch_dropped"

	// OpIngestStaleEpochRefused tags a produce ingest Core refused because its
	// bin_epoch no longer matched the bin's delta_epoch: the bin was emptied or
	// re-bound after the Edge counted it, so the count belongs to a retired
	// life of the bin. An observation row (before_uop == after_uop); metadata
	// carries {wire_epoch, bin_epoch, quantity}.
	OpIngestStaleEpochRefused = "ingest_stale_epoch_refused"

	// OpCatchUpAbsorbed tags what a catch-up's split took as used from the
	// bin at its seat when the stop began (stationlog.Absorption): an
	// observation row paired with no bin write (before_uop == after_uop, the
	// bin's count), metadata {station, era, row, node, release_row, parts,
	// charged_to, rest}: the parts, the row of the bin's end whose count the
	// split read (its RELEASE or a person's count: stationlog's endOf), and
	// where the rest of the lump went. ListBinUOPDiscrepancies takes the parts
	// off the missing parts of the release declared at that row.
	OpCatchUpAbsorbed = "catch_up_absorbed"

	// OpCreated tags the count a bin starts from, declared at its creation:
	// 0 by the creates on Core's pages (store.DB.CreateBinsAt); before_uop
	// NULL. A declaration (DeclarationOps), so a cart's fold starts from a
	// count Core knows; no binding boundary.
	OpCreated = "created"

	// OpPayloadBoundFirstDelta tags the routine first-delta identity bind: a
	// produce bin at exactly zero count took its payload_code from the first
	// produce_tick that landed on it (the designed blank fresh carrier, or a
	// stale label on an empty carrier). An observation row
	// (before_uop == after_uop; the paired count change is the normal
	// bin_uop_delta row committed in the same tx, or the stroke's row in its
	// station's log); metadata carries {old_payload}. payload_code holds the
	// newly bound payload.
	OpPayloadBoundFirstDelta = "payload_bound_first_delta"

	// OpPayloadReboundWithInventory tags a produce_tick rebind on a bin that
	// still held units under another label: the label flips to what the
	// press is physically producing, counting CONTINUES (the tote's unit
	// total stays correct), and the bin is anomaly-flagged for a later cycle
	// count of the mixed contents. metadata carries
	// {old_payload, inventory_at_rebind, delta}; payload_code holds the new
	// label. Surfaces in the discrepancy ledger.
	OpPayloadReboundWithInventory = "payload_rebound_with_inventory"

	// OpCutoverCarry tags a cutover row's carry onto a cart: the parts the
	// station's old stream held that Core had not applied, added in one row
	// as the station's count moves to its log (stationlog's carry, written by
	// the page's effects). before_uop and after_uop are the count around it;
	// detail names the cutover row ({era, id}), whose body holds the scope.
	// Not a declaration: the cutover declares each cart after it.
	OpCutoverCarry = "cutover_carry"

	// OpPayloadMismatchDropped tags a non-produce BinUOPDelta the applier
	// REJECTED on payload mismatch (wire vs bin label, both non-blank): a
	// consume/capture delta should not land on inventory it does not describe.
	// One observation row per dropped delta — before_uop ==
	// after_uop, the dropped quantity in metadata {wire_payload, bin_payload,
	// sequence_id, delta} — so the discrepancy ledger can reconstruct the
	// total lost while the condition persisted. Mirrors OpStaleEpochDropped's
	// shape. The bin is also anomaly-flagged (once) so the drop is visible on
	// the bins page, not only in the core_handler log. Written only by the
	// deleted delta applier; historical rows carry it.
	OpPayloadMismatchDropped = "payload_mismatch_dropped"

	// OpEdgeRollback tagged the epoch bump Core made when a station's count
	// stream went BACKWARD: a message at or below the scope's last applied seq
	// whose window ended after the last applied window (a restore or reinstall
	// rolled the station's seq table back). before_uop == after_uop. The delta
	// applier that wrote it, with its edge_rollback exception
	// (ExcEdgeRollback), is deleted; the op stays a boundary for the rows on
	// disk.
	OpEdgeRollback = "edge_rollback"

	// OpLifted tags a lift off a seat: the robot took the carrier, and its
	// binding ends HERE, not at the release. Written by
	// service.BinService.Lift in the transaction whose UPDATE moved the bin to
	// _TRANSIT, which ends no generation. before_uop == after_uop: a lift
	// changes no count. It is a binding boundary (EpochBumpOps). Rows from
	// before a lift stopped bumping include lifts that bumped a streamed bin.
	// PIN: TestLift_ASeatLiftWritesLiftedBumpedOrNot
	OpLifted = "lifted"

	// OpAfterLift tags a BinUOPDelta the applier refused because its window
	// started at or after the lift that ended its generation: those ticks were
	// counted after the carrier left, and the Edge moves them to the pile or
	// the hold when it hears of the lift. One observation row (before_uop ==
	// after_uop), metadata
	// {wire_epoch, bin_epoch, sequence_id, delta, window_start, lifted_at}. No
	// exception row, no anomaly_at, no refresh: it is the rule working, not a
	// station behind. Written only by the deleted delta applier; historical
	// rows carry it.
	OpAfterLift = "after_lift"

	// OpReleaseDeclaredFull tags a station's RELEASE of a strict produce bin
	// counted short of its pack within the claim's miscount tolerance (the
	// Edge's declaredFull): Core books the counted number (OpSetForProduction),
	// then this row, before_uop the count and after_uop the pack of the part
	// Core books the bin under, in one transaction
	// (service.BinManifestService.recordProduced). With no pack the row has
	// before_uop == after_uop, reason no_pack, and the bin keeps its count.
	// detail: {counted, pack, declared_qty, declared_part, reason, node,
	// order_uuid, order_unresolved}. Neither a boundary nor an unload.
	// PIN: TestReleaseDeclaredFullIsNeitherBumpNorUnload
	OpReleaseDeclaredFull = "release_declared_full"

	// OpBinRetyped tags the admin bin edit that changed a carrier's type
	// (store.UpdateBin). before_uop == after_uop: a re-type changes no count
	// and is no binding boundary. detail carries {dunnage_from, dunnage_to},
	// the codes the CLEAR records when it re-stamps a type.
	OpBinRetyped = "bin_retyped"

	// OpTotesDeclared tags a height a person declared with the CLEAR
	// (service.BinManifestService.DeclareTotesTx): bins.totes_on_cart written
	// as layers × the carrier's totes per layer, in the clear's transaction,
	// after the clear. before_uop == after_uop: it changes no count and is no
	// binding boundary. detail carries {layers, totes_per_layer,
	// totes_on_cart}.
	OpTotesDeclared = "totes_declared"

	// OpTotesEdited tags the admin bin edit that changed a cart's count of
	// totes without changing its type (store.UpdateBin). before_uop ==
	// after_uop; no binding boundary. detail carries {totes_from, totes_to},
	// null for unknown. A re-type blanks the count and records it on its own
	// OpBinRetyped row instead.
	OpTotesEdited = "totes_edited"
)

// ReleaseFamilyOps is the set of ops that retire a bin's manifest: every
// "unload" in footprint and velocity terms (emptied, reset or released).
// Consumers read this set rather than hardcode ops (a hardcoded three-op filter
// once missed released_capture_empty and released_underpack and flat-lined the
// velocity chart); a new release variant is appended here. It excludes
// clear_and_claim, a clear that re-assigns the bin at once: a re-purpose, not
// an unload.
var ReleaseFamilyOps = []string{
	OpClearForReuse,
	OpReleasedEmpty,
	OpReleasedPartial,
	OpReleasedEmptyFallback,
	OpReleasedPartialFallback,
	OpReleasedCaptureEmpty,
	OpReleasedUnderpack,
	OpReleasedOverpack,
}

// EpochBumpOps is the set of binding boundaries: each op retires one binding
// and starts the next, a binding being the span in which Core believes one
// carrier holds one payload (store/bins.CarrierBindings reads it off
// bin_uop_ledger). Each is written with a delta_epoch bump but lifted, which
// every seat lift writes and which bumps nothing (OpLifted), and a claim at a
// station's log row, whose clear_and_claim or sync_uop_and_claim bumps
// nothing; the readers read the op. It answers "did the count start over", which
// ReleaseFamilyOps does not. A release declares a count inside the binding,
// which ends at the lift. What is out, and the residuals, is
// docs/uop-architecture.md, "Binding boundaries".
// PIN: TestEpochBumpOpsCoversEveryBumpSite, TestLift_ASeatLiftWritesLiftedBumpedOrNot
var EpochBumpOps = []string{
	OpSetForProduction,
	OpClearAndClaim,
	OpSyncUOPAndClaim,
	OpClearForReuse,
	OpReleasedCaptureEmpty,
	OpEdgeRollback,
	OpLifted,
}

// ReleaseDeclarationOps are the release ops that declare a count without ending
// the generation: the release-family ops not in EpochBumpOps. Named so the
// census test holds the difference between the two sets deliberate.
var ReleaseDeclarationOps = []string{
	OpReleasedEmpty,
	OpReleasedPartial,
	OpReleasedEmptyFallback,
	OpReleasedPartialFallback,
	OpReleasedUnderpack,
	OpReleasedOverpack,
}

// BinUOPExecer is the minimal interface satisfied by *sql.Tx and *sql.DB.
// AppendBinUOP takes it so the audit insert participates in the caller's
// transaction when one exists, falling back to the connection pool when
// the caller has no tx (degraded log path — atomicity lost but the row
// still lands). QueryRow numbers a boundary row's epoch_seq inside the same
// tx (NextBinUOPEpochSeq).
type BinUOPExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// BinUOPContext carries the enrichment fields for a bin_uop_ledger row: the node
// the bin was at, the loader that owns that node (resolved at event time so loads
// and unloads group per loader), the station, and a freeform JSON detail blob.
// Grouped into a struct (rather than more positional params on an already-wide
// signature) so callers that don't populate them pass the zero value,
// audit.BinUOPContext{}. LoaderID is a PLAIN value (no FK, v37) so it survives a
// loader archive or delete.
type BinUOPContext struct {
	NodeID     *int64
	LoaderID   *int64
	StationUID string
	Detail     json.RawMessage
	// Boundary: the write ends a binding though its op is not an EpochBumpOps
	// op, so its boundary row is written as a bump op's is. One writer: a
	// pull-parts clear of a bin below zero, labelled released_overpack.
	Boundary bool
	// Log is where an Edge's count stands in its station's log, for a
	// declaration op's anchor (appendDeclaration); nil for a count made at
	// Core.
	Log *LogAnchor
}

// AppendBinUOP records a single write to bins.uop_remaining, inside the
// transaction of the bin update; the caller orders read-old, update, audit,
// commit so before and after match what committed. beforeUOP is nil when the
// bin has no prior count (a set_for_production on a fresh row), rather than a
// misleading 0; orderID is nil for paths with no order (cycle count, operator
// clear, manual load). payloadCode and actor are verbatim; an empty string is
// fine (the columns default to it). ctx carries the enrichment fields
// (node_id, station, detail); pass BinUOPContext{} when none apply. A
// declaration op also records the count it declares, anchored
// (appendDeclaration).
func AppendBinUOP(execer BinUOPExecer, binID int64, beforeUOP *int, afterUOP int, op, source string, orderID *int64, payloadCode, actor string, ctx BinUOPContext) error {
	_, err := appendBinUOP(execer, binID, beforeUOP, afterUOP, op, source, orderID, payloadCode, actor, ctx)
	return err
}

// AppendBinUOPDeclared is AppendBinUOP answering the row of a station's log
// its count was declared at (appendDeclaration's anchor), nil for none: the
// row a door's announcement of the count names where the wire carries it
// (service's countStand.at: not era 0, row 0), read from the declaration
// itself rather than a second read that could disagree with it.
// PIN: TestAnnouncement_EveryCountMadeAtCoreNamesItsDeclarationsRow
func AppendBinUOPDeclared(execer BinUOPExecer, binID int64, beforeUOP *int, afterUOP int, op, source string, orderID *int64, payloadCode, actor string, ctx BinUOPContext) (*LogAnchor, error) {
	return appendBinUOP(execer, binID, beforeUOP, afterUOP, op, source, orderID, payloadCode, actor, ctx)
}

// appendBinUOP is AppendBinUOP's and AppendBinUOPDeclared's statements.
func appendBinUOP(execer BinUOPExecer, binID int64, beforeUOP *int, afterUOP int, op, source string, orderID *int64, payloadCode, actor string, ctx BinUOPContext) (*LogAnchor, error) {
	var before any
	if beforeUOP != nil {
		before = *beforeUOP
	}
	var ord any
	if orderID != nil {
		ord = *orderID
	}
	var node any
	if ctx.NodeID != nil {
		node = *ctx.NodeID
	}
	var loader any
	if ctx.LoaderID != nil {
		loader = *ctx.LoaderID
	}
	var detail any
	if len(ctx.Detail) > 0 {
		detail = []byte(ctx.Detail)
	}
	if _, err := execer.Exec(`INSERT INTO bin_uop_ledger
		(bin_id, before_uop, after_uop, op, source, order_id, payload_code, actor, node_id, station_uid, loader_id, detail)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		binID, before, afterUOP, op, source, ord, payloadCode, actor, node, ctx.StationUID, loader, detail); err != nil {
		return nil, fmt.Errorf("append bin_uop_ledger bin=%d op=%q: %w", binID, op, err)
	}
	declared, err := appendDeclaration(execer, binID, afterUOP, op, ctx.Log)
	if err != nil {
		return nil, err
	}
	// A boundary op also writes its boundary row on the exceptions ledger, same
	// tx, same before/after: every bump site routes through here
	// (TestEpochBumpOpsCoversEveryBumpSite). The row names a station only on
	// an edge_rollback; no reader reads one on any other.
	// PIN: TestAppendBinUOP_ABoundaryRowCarriesAStationOnlyOnAnEdgeRollback
	boundaryStation := ""
	if op == OpEdgeRollback {
		boundaryStation = ctx.StationUID
	}
	for _, bump := range EpochBumpOps {
		if bump == op || ctx.Boundary {
			seq, err := NextBinUOPEpochSeq(execer, binID)
			if err != nil {
				return nil, err
			}
			var det []byte
			if len(ctx.Detail) > 0 {
				det = ctx.Detail
			}
			if err := AppendBinUOPException(execer, ExcBoundary, binID, payloadCode, actor, boundaryStation,
				&seq, clock.Now().UTC(), beforeUOP, &afterUOP, nil, nil, op, det); err != nil {
				return nil, err
			}
			break
		}
	}
	return declared, nil
}

// BinUOPRow is one row of a cart's history, for the audit UI's timelines: a
// row of bin_uop_ledger, or on the per-bin timeline a stroke read from a
// station's log (Source stationlog.LogSource; ID its id in its era).
// Nullable columns surface as pointers; AfterUOP is nil only on a log stroke
// whose count is not known (stationlog.CartRowsSQL). Metadata stays a raw
// JSON string (the UI parses it): the row's metadata column, or its detail
// where the row was written with the enrichment fields (AppendBinUOP: the
// tote declares and derives, the count declares); a row carries one or the
// other.
type BinUOPRow struct {
	ID          int64   `json:"id"`
	BinID       int64   `json:"bin_id"`
	BeforeUOP   *int    `json:"before_uop,omitempty"`
	AfterUOP    *int    `json:"after_uop"`
	Op          string  `json:"op"`
	Source      string  `json:"source"`
	OrderID     *int64  `json:"order_id,omitempty"`
	PayloadCode string  `json:"payload_code"`
	Actor       string  `json:"actor"`
	NodeID      *int64  `json:"node_id,omitempty"`
	StationUID  string  `json:"station"`
	LoaderID    *int64  `json:"loader_id,omitempty"`
	Metadata    *string `json:"metadata,omitempty"`
	AppliedAt   string  `json:"applied_at"`
}

func scanBinUOPRows(rows *sql.Rows) ([]BinUOPRow, error) {
	defer rows.Close()
	var out []BinUOPRow
	for rows.Next() {
		var r BinUOPRow
		var before, after sql.NullInt64
		var orderID sql.NullInt64
		var nodeID sql.NullInt64
		var station sql.NullString
		var loaderID sql.NullInt64
		var meta sql.NullString
		if err := rows.Scan(&r.ID, &r.BinID, &before, &after, &r.Op, &r.Source,
			&orderID, &r.PayloadCode, &r.Actor, &nodeID, &station, &loaderID, &meta, &r.AppliedAt); err != nil {
			return nil, err
		}
		if before.Valid {
			v := int(before.Int64)
			r.BeforeUOP = &v
		}
		if after.Valid {
			v := int(after.Int64)
			r.AfterUOP = &v
		}
		if orderID.Valid {
			v := orderID.Int64
			r.OrderID = &v
		}
		if nodeID.Valid {
			v := nodeID.Int64
			r.NodeID = &v
		}
		if station.Valid {
			r.StationUID = station.String
		}
		if loaderID.Valid {
			v := loaderID.Int64
			r.LoaderID = &v
		}
		if meta.Valid {
			s := meta.String
			r.Metadata = &s
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListBinUOPByBin returns the audit timeline for one bin, newest first, a
// page at a time: a limit outside 1..500 reads 100, and offset is the
// caller's pagination cursor (a negative one reads 0). Its rows are the cart's
// rows (stationlog.CartRowsSQL), each stroke once, newest first, read a page
// at a time (stationlog.CartPageSQL).
// PIN: TestCartRows_TheSameRowsBeforeAndAfterTheFlip (cmd/soakstat)
// PIN: TestCartRows_ATimelinePageIsASliceOfTheWholeTimeline (store/stationlog)
func ListBinUOPByBin(db *sql.DB, binID int64, limit, offset int) ([]BinUOPRow, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := db.Query(stationlog.CartPageSQL(`id, bin_id, before_uop, after_uop, op, source, order_id,
		payload_code, actor, node_id, station_uid, loader_id, metadata, applied_at`), binID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list bin_uop_ledger by bin %d: %w", binID, err)
	}
	return scanBinUOPRows(rows)
}

// ListBinUOPByOperator and ListBinUOPOverridesByStation were removed: actor has no index.

// ListBinUOPDiscrepancies returns the discrepancy ledger, newest first.
// It is a view over bin_uop_ledger UNION bin_uop_exception, surfacing rows
// where the tracked count diverged from physical reality:
//   - stale_epoch_dropped / payload_mismatch_dropped: a delta the deleted
//     delta applier dropped (lost production/consumption signal), historical
//     rows only;
//   - payload_rebound_with_inventory: a produce bin's label flipped while it
//     held units under the old label — mixed contents, cycle count needed;
//   - negative_crossing rows from bin_uop_exception (v93): a bin taken below
//     zero. Repointed off the raw stream's after_uop < 0 arm — the permanent
//     ledger outlives the raw delta rows (90-day retention), so this view
//     stays complete after the purge. The exception row carries the crossing
//     itself; continuations are folded into deepest_uop, which lands in
//     metadata so the row shape is unchanged;
//   - released_empty / released_underpack (incl. the no-owner fallback) where
//     the bin still carried counted parts at release (before_uop > after_uop) —
//     parts that left without being counted down, less those a catch-up's
//     split took as used: its OpCatchUpAbsorbed rows naming the release's row
//     (the declaration written with the release, by its anchor). before_uop
//     is the ledger's less those parts, so before − after is what is missing,
//     and metadata carries them as catch_up_used; a release they cover is
//     not listed.
//
// Clean empties (before == after) are excluded so the ledger stays signal, and
// payload_code is captured at release time (see SyncOrClearForReleased) so the
// part is named. Served by idx_bin_uop_ledger_op / idx_bin_uop_ledger_op_time
// and idx_bin_uop_exception_bin; a release row's split rows by
// idx_bin_declarations_bin and idx_bin_uop_ledger_bin_time_id.
// PIN: TestApiAuditDiscrepancies_ThePartsASplitTookAsUsedAreNotMissing
func ListBinUOPDiscrepancies(db *sql.DB, limit, offset int) ([]BinUOPRow, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := db.Query(`SELECT * FROM (
		SELECT l.id, l.bin_id, CASE WHEN k.used IS NULL THEN l.before_uop ELSE COALESCE(l.before_uop, 0) - k.used END,
		       l.after_uop, l.op, l.source, l.order_id, l.payload_code, l.actor, l.node_id, l.station_uid, l.loader_id,
		       CASE WHEN k.used IS NULL THEN COALESCE(l.metadata, l.detail)
		            ELSE COALESCE(l.metadata, l.detail, '{}'::jsonb) || jsonb_build_object('catch_up_used', k.used) END,
		       l.applied_at
		FROM bin_uop_ledger l
		LEFT JOIN LATERAL (
			SELECT sum(CASE WHEN jsonb_typeof(o.metadata->'parts') = 'number'
			                THEN (o.metadata->>'parts')::numeric END)::int AS used
			  FROM bin_declarations d
			  JOIN bin_uop_ledger o ON o.bin_id = d.bin_id AND o.op = $10 AND o.metadata->>'station' = d.station_uid
			   AND o.metadata->'era' = to_jsonb(d.era) AND o.metadata->'release_row' = to_jsonb(d.anchor)
			 WHERE l.op IN ($4, $5, $6) AND d.bin_id = l.bin_id AND d.op = l.op AND d.declared_at = l.applied_at
		) k ON true
		WHERE l.op IN ($1, $2, $3)
		   OR (l.op IN ($4, $5, $6) AND COALESCE(l.before_uop, 0) - COALESCE(k.used, 0) > l.after_uop)
		UNION ALL
		SELECT e.id, e.bin_id, e.before_uop, e.after_uop, e.op, 'bin_uop_exception' AS source,
		       NULL::bigint AS order_id, e.payload_code, e.actor, NULL::bigint AS node_id,
		       e.station_uid, NULL::bigint AS loader_id,
		       jsonb_build_object('deepest_uop', e.deepest_uop, 'recovered_at', e.recovered_at) AS metadata,
		       e.occurred_at AS applied_at
		FROM bin_uop_exception e
		WHERE e.kind = $7
	) u
	ORDER BY u.applied_at DESC, u.id DESC
	LIMIT $8 OFFSET $9`,
		OpStaleEpochDropped, OpPayloadMismatchDropped, OpPayloadReboundWithInventory,
		OpReleasedEmpty, OpReleasedEmptyFallback, OpReleasedUnderpack,
		ExcNegativeCrossing,
		limit, offset, OpCatchUpAbsorbed)
	if err != nil {
		return nil, fmt.Errorf("list bin_uop_ledger discrepancies: %w", err)
	}
	return scanBinUOPRows(rows)
}

// AppendBinUOPOverride records an operator-override observation at release
// time, paired with no bin write: before_uop holds the suggested value,
// after_uop the submitted one, so management can review override patterns
// (mislabelled bins, upstream overfill, miscount drift) without re-running the
// keypad session. The operator has full authority to override. metadata is a
// JSON blob with the disposition kind and any context the caller keeps.
func AppendBinUOPOverride(execer BinUOPExecer, binID int64, suggestedUOP, operatorUOP int, op, source string, orderID *int64, payloadCode, actor, stationUID string, metadata []byte) error {
	var ord any
	if orderID != nil {
		ord = *orderID
	}
	var meta any
	if len(metadata) > 0 {
		meta = metadata
	}
	// node_id stays NULL: the callers are split (the deleted delta applier's
	// observation rows had the node, the release paths do not), no reader grains override
	// observations by node, and a read would return where the bin is now, not
	// where this happened.
	if _, err := execer.Exec(`INSERT INTO bin_uop_ledger
		(bin_id, before_uop, after_uop, op, source, order_id, payload_code, actor, station_uid, metadata)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		binID, suggestedUOP, operatorUOP, op, source, ord, payloadCode, actor, stationUID, meta); err != nil {
		return fmt.Errorf("append bin_uop_ledger override bin=%d op=%q: %w", binID, op, err)
	}
	return nil
}
