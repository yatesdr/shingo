package store

import (
	"database/sql"
	"fmt"

	"shingo/protocol"
)

// LinesideLevel is one consume seat's lineside on-hand, read from the Edge's
// own counters for the lineside reporter: a per-carrier checksum Core compares
// against its replica (protocol.LinesideLevelEntry). BinCount is 0 or 1, the
// bound carrier; Core may place more than one at the seat, and BinID says
// which one the Edge has bound.
//
// PayloadCode is the carrier's (lineside_payload_code), not the claim's: a
// changeover moves the claim whether or not a carrier moves with it.
// PIN: TestListLinesideLevels_ReportsTheCarrierNotTheClaim
type LinesideLevel struct {
	// NodeID is the Edge's process_nodes.id; the reporter keys a pile's sent
	// level by CoreNodeName.
	NodeID       int64
	CoreNodeName string
	PayloadCode  string
	// PayloadKnown is whether the carrier's identity was established. An
	// unknown carrier is not an empty one: the reporter withholds a row with
	// a carrier or a pile whose identity is unknown rather than guess.
	PayloadKnown bool
	BinCount     int // 1 if a bin is bound at the node, else 0
	BinUOP       int // remaining_uop_cached for the bound bin; 0 when none is bound
	BucketQty    int // active lineside pile parts at the node for PayloadCode (a stranded pile is not summed)
	// BinID and BinEpoch are the bound carrier and its generation
	// (active_bin_id, active_bin_epoch); BinID is nil when none is bound.
	BinID    *int64
	BinEpoch int64
	// FlushedSeq is inventory_delta_seq.next_seq for the bound carrier's
	// (bin, epoch) scope: the last seq allocated, not the next (the first
	// allocation returns 1); 0 when none was allocated for the generation or
	// no carrier is bound. See protocol.LinesideLevelEntry.FlushedSeq.
	FlushedSeq int64
	// LogEra and LogID are the station log's head (stationlog.Head) as the
	// counts were read, the same on every row; 0, 0 for a log with no live
	// row. See protocol.LinesideLevelEntry.LogEra.
	LogEra, LogID int64
}

// ListLinesideLevels returns one LinesideLevel per consume seat (a live node
// the running style's live consume claim names), in one statement: the flushed
// seq is a LEFT JOIN on inventory_delta_seq's key, with the bin id as text, and
// the log head is stationlog.Head's read joined onto every row.
//
// Whether a seat reports is configuration and what it holds is the carrier
// (lineside_payload_code); neither reads active_claim_id. An empty seat is a
// row, so Core can see a carrier it places where the Edge has nothing bound.
// No fallback to the claim's part: it would mint a row under a part nobody
// established. The pile term sums the active piles of the carrier's part.
// PIN: TestListLinesideLevels_OneStatementForEverySeat
// PIN: TestListLinesideLevels_ExistenceFollowsConfigNotThePointer
// PIN: TestListLinesideLevels_EmptySlotIsListedEmpty
// PIN: TestListLinesideLevels_UnknownIdentityIsFlagged
// PIN: TestListLinesideLevels_BucketOfAnotherPartIsNotSummedIn
// PIN: TestListLinesideLevels_StrandedPileIsNotSummedIn
// PIN: TestClaimReads_CarryTheLivePredicate (a retired claim is not live)
// PIN: TestListLinesideLevels_StatesTheLogHead
func (db *DB) ListLinesideLevels() ([]LinesideLevel, error) {
	rows, err := db.Query(`
		SELECT pn.id, pn.core_node_name,
		       COALESCE(r.lineside_payload_code, ''),
		       COALESCE(r.lineside_payload_known, 0),
		       CASE WHEN r.active_bin_id IS NOT NULL THEN 1 ELSE 0 END AS bin_count,
		       CASE WHEN r.active_bin_id IS NOT NULL THEN r.remaining_uop_cached ELSE 0 END AS bin_uop,
		       COALESCE(bk.qty, 0) AS bucket_qty,
		       r.active_bin_id,
		       COALESCE(r.active_bin_epoch, 0),
		       COALESCE(sq.next_seq, 0) AS flushed_seq,
		       COALESCE(hd.era, 0), COALESCE(hd.id, 0)
		FROM process_nodes pn
		JOIN processes p ON p.id = pn.process_id
		JOIN style_node_claims c
		  ON c.style_id = p.active_style_id AND c.core_node_name = pn.core_node_name
		 AND c.retired_at IS NULL
		LEFT JOIN process_node_runtime_states r ON r.process_node_id = pn.id
		LEFT JOIN (
			SELECT node_id, payload_code, SUM(qty) AS qty
			FROM node_lineside_bucket
			WHERE state = 'active'
			GROUP BY node_id, payload_code
		) bk ON bk.node_id = pn.id AND bk.payload_code = r.lineside_payload_code
		LEFT JOIN inventory_delta_seq sq
		  ON sq.scope_kind = ? AND sq.scope_key = CAST(r.active_bin_id AS TEXT)
		 AND sq.epoch = r.active_bin_epoch
		LEFT JOIN (
			SELECT era, id FROM station_log WHERE era > 0 ORDER BY era DESC, id DESC LIMIT 1
		) hd ON 1 = 1
		WHERE c.role = 'consume'
		  AND pn.deleted_at IS NULL
		  AND pn.core_node_name != ''`, protocol.InvDeltaScopeBin)
	if err != nil {
		return nil, fmt.Errorf("list lineside levels: %w", err)
	}
	defer rows.Close()
	var out []LinesideLevel
	for rows.Next() {
		var l LinesideLevel
		var binID sql.NullInt64
		if err := rows.Scan(&l.NodeID, &l.CoreNodeName, &l.PayloadCode, &l.PayloadKnown, &l.BinCount, &l.BinUOP, &l.BucketQty,
			&binID, &l.BinEpoch, &l.FlushedSeq, &l.LogEra, &l.LogID); err != nil {
			return nil, fmt.Errorf("scan lineside level: %w", err)
		}
		if binID.Valid {
			id := binID.Int64
			l.BinID = &id
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
