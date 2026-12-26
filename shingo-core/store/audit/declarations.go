package audit

import (
	"database/sql"
	"fmt"
	"slices"
	"time"

	"shingocore/store/internal/helpers"
)

// LogAnchor is where an Edge's count stands in its station's log: the row it
// names (a RELEASE's row, a count's head as it was asked). Station "" is none.
// Pressed is when a person pressed it, on the station's clock; zero for a
// count that does not say. Again is a count asked before, which Core may have
// (protocol.BinCountRequest.Again). Floor is a count made at Core for a press
// made at the row (protocol.PressRow): it stands there or later.
type LogAnchor struct {
	Station string
	Era     int64
	ID      int64
	Pressed time.Time
	Again   bool
	Floor   bool
}

// DeclarationOps are the ops whose write declares a bin's count, the count
// the fold of whose parts (stationlog.Fold) starts from: after_uop is the
// count declared, not a count moved by parts.
// PIN: TestFold_ACountAtCoreMidStayKeepsTheStrokesAfterIt
// PIN: TestFold_AReleaseBehindOrAheadOfItsLogCountsEachStrokeOnce
var DeclarationOps = []string{
	OpSetForProduction,
	OpClearForReuse,
	OpClearAndClaim,
	OpSyncUOPAndClaim,
	OpSyncUOP,
	OpReleasedEmpty,
	OpReleasedPartial,
	OpReleasedEmptyFallback,
	OpReleasedPartialFallback,
	OpReleasedCaptureEmpty,
	OpReleasedUnderpack,
	OpReleasedOverpack,
	OpManifestConfirmed,
	OpManifestUnconfirmed,
	OpCycleCount,
	OpCycleCountOverCapacity,
	OpReleaseDeclaredFull,
	OpEdgeRollback,
	OpCreated,
}

// appendDeclaration records a declaration op's count in bin_declarations, at the
// Edge's row when the write carries one. Any other is made at Core, at the
// applied row of the one station claiming the bin's node (era 0, row 0: before
// any row of its log), share-locked so a page applying beside it lands at or
// below it, or at a later one: that of a count of the bin's stay, which this one
// follows, or of the station's press it is made for (LogAnchor.Floor); at none
// for no such station. It is stamped with the bin's latest placement, its stay,
// and is its seat's count correction as of its row (helpers.WriteCorrectionTx).
// One statement, three with the correction; its caller locks that station's
// row first (LockAnchorsTx). It answers the row, nil for none.
// PIN: TestDeclaration_ACountAtCoreWaitsForAPageApplyingBesideIt
// PIN: TestDeclaration_ACountAtCoreAndACountedPageNeverDeadlock
// PIN: TestAnnouncement_EveryCountMadeAtCoreNamesItsDeclarationsRow
// PIN: TestDeclaration_ACountAtCoreBeforeAStationsFirstPageCountsItsDraws
// PIN: TestScenario_LastCount_CoresCountIsLaterThanTheLinesItHolds (integration/scenarios)
// PIN: TestDeclaration_APressStandsNoEarlierThanItsRow
func appendDeclaration(execer BinUOPExecer, binID int64, count int, op string, anchor *LogAnchor) (*LogAnchor, error) {
	if !slices.Contains(DeclarationOps, op) {
		return nil, nil
	}
	if anchor != nil && anchor.Station != "" && !anchor.Floor {
		if _, err := execer.Exec(`INSERT INTO bin_declarations (bin_id, count, op, station_uid, era, anchor, edge, stamp)
			VALUES ($1, $2, $3, $4, $5, $6, true, COALESCE((SELECT max(seq) FROM bin_placements WHERE bin_id = $1), 0))`,
			binID, count, op, anchor.Station, anchor.Era, anchor.ID); err != nil {
			return nil, fmt.Errorf("declare bin %d's count (%s): %w", binID, op, err)
		}
		at := *anchor
		return &at, nil
	}
	if anchor == nil {
		anchor = &LogAnchor{} // no press: no station's row
	}
	var (
		station   sql.NullString
		era, made sql.NullInt64
	)
	if err := execer.QueryRow(`WITH st AS (
			SELECT min(c.station_uid) AS station_uid
			  FROM bins b JOIN nodes n ON n.id = b.node_id
			 CROSS JOIN LATERAL (`+helpers.ClaimingStationsSQL("n.name")+`) c(station_uid)
			 WHERE b.id = $1
			HAVING count(DISTINCT c.station_uid) = 1),
		applied AS (
			SELECT a.station_uid, a.era, a.applied_id FROM station_log_applied a
			  JOIN st ON a.station_uid = st.station_uid FOR SHARE OF a),
		anchor AS (
			SELECT DISTINCT ON (r.station_uid) r.station_uid, r.era, r.id AS applied_id FROM (
			SELECT st.station_uid, COALESCE(a.era, 0) AS era, COALESCE(a.applied_id, 0) AS id
			  FROM st LEFT JOIN applied a ON a.station_uid = st.station_uid
			UNION ALL
			SELECT st.station_uid, d.era, d.anchor FROM st JOIN bin_declarations d ON d.station_uid = st.station_uid
			 WHERE d.bin_id = $1
			   AND d.stamp = COALESCE((SELECT max(seq) FROM bin_placements WHERE bin_id = $1), 0)
			UNION ALL
			SELECT st.station_uid, $5::bigint, $6::bigint FROM st WHERE st.station_uid = $4) r
			 ORDER BY r.station_uid, r.era DESC, r.id DESC)
		INSERT INTO bin_declarations (bin_id, count, op, station_uid, era, anchor, edge, stamp)
		SELECT $1, $2, $3, a.station_uid, a.era, a.applied_id, false,
		       COALESCE((SELECT max(seq) FROM bin_placements WHERE bin_id = $1), 0)
		  FROM (SELECT 1) one LEFT JOIN anchor a ON true
		RETURNING station_uid, era, anchor`,
		binID, count, op, anchor.Station, anchor.Era, anchor.ID).Scan(&station, &era, &made); err != nil {
		return nil, fmt.Errorf("declare bin %d's count (%s): %w", binID, op, err)
	}
	if !station.Valid {
		return nil, nil
	}
	var node, state string
	if err := execer.QueryRow(`SELECT n.name, `+helpers.CorrectionStateSQL("$2", "n.name", "$3", "$4")+`
		  FROM bins b JOIN nodes n ON n.id = b.node_id WHERE b.id = $1`,
		binID, station.String, helpers.CorrectionListed, helpers.CorrectionHeld).Scan(&node, &state); err != nil {
		return nil, fmt.Errorf("the node of bin %d's count: %w", binID, err)
	}
	n := count
	if err := helpers.WriteCorrectionTx(execer, helpers.Correction{Station: station.String, Node: node,
		Kind: helpers.CorrectionCount, Cart: binID, Count: &n, AsOfEra: era.Int64, AsOf: made.Int64,
		Cause: "a count made at Core: " + op, State: state}); err != nil {
		return nil, err
	}
	return &LogAnchor{Station: station.String, Era: era.Int64, ID: made.Int64}, nil
}

// LockAnchorsTx is a count's half of the house lock order, before the first
// bins row lock of a transaction that will declare a count of each of binIDs
// (DeclarationOps): the applied rows of the stations claiming each bin's node,
// FOR SHARE in station order, as a move takes them (helpers.LockMovesTx, which
// gives a station with no row one). appendDeclaration's share lock is then one
// the transaction holds, so it and a counted page on the bin wait in one
// order. A bin moved to another station's node before the count's bins write
// anchors there after the bin's lock still. Two statements, one where no
// station claims a bin's node, none for no bins; an Edge-anchored count, which
// reads no station's row, takes them too.
// PIN: TestDeclaration_EveryDoorAtCoreWaitsForTheStationBeforeItHoldsTheCart
// PIN: TestDeclaration_ACountAtCoreAndACountedPageNeverDeadlock
func LockAnchorsTx(tx *sql.Tx, binIDs ...int64) error {
	if len(binIDs) == 0 {
		return nil
	}
	intents := make([]helpers.MoveIntent, len(binIDs))
	for i, id := range binIDs {
		intents[i] = helpers.MoveIntent{BinID: id}
	}
	if _, err := helpers.LockMovesTx(tx, intents...); err != nil {
		return fmt.Errorf("lock the stations anchoring a count of bins %v: %w", binIDs, err)
	}
	return nil
}

// PurgeOldDeclarations deletes the counts declared for a cart before keepDays
// ago, but every one of the cart's latest stay (its highest stamp), however
// old: a cart's fold starts from one of those (stationlog.Fold orders by stamp
// first), so the purge never moves where it starts. One statement.
// PIN: TestPurgeOldDeclarations_KeepsEachCartsLatestStay
func PurgeOldDeclarations(db *sql.DB, keepDays int, now time.Time) (int64, error) {
	res, err := db.Exec(`DELETE FROM bin_declarations d WHERE d.declared_at < $1
		AND d.stamp < (SELECT max(o.stamp) FROM bin_declarations o WHERE o.bin_id = d.bin_id)`,
		now.UTC().AddDate(0, 0, -keepDays))
	if err != nil {
		return 0, fmt.Errorf("purge old declarations: %w", err)
	}
	return res.RowsAffected()
}
