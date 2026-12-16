// Package reconciliation detects drift across aggregates for shingo-core:
// stuck orders, completion drift, expired staged bins, stale edges, stacked
// bins at seats, manifests without an active order, and claims inside a lane
// another order's dig holds. It also holds the two claim sweeps,
// ReleaseOrphanedClaims and ReleaseAcquiringOrphanClaims. store keeps one-line
// delegates on *store.DB.
//
// It is its own package, not under orders, bins or edges, because the drift it
// looks for lies between them: most detectors and both sweeps read more than
// one.
package reconciliation

import (
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingocore/store/internal/helpers"
	"shingocore/store/messaging"
	"shingocore/store/plantclaims"
	"shingocore/store/reservations"
)

const criticalOutboxAge = 5 * time.Minute
const stuckOrderAge = 30 * time.Minute

// materialWaitAge is the longer staleness bound, for an order waiting on
// material: its cause is in materialWaitCauseLiterals, or it is a resolver cause
// (materialWaitResolverCauseLiterals) written under waiting_for_material. A
// shortage can last a shift, since nobody has the part; every other wait, the
// slot family and the lane and fleet causes included, alarms at stuckOrderAge.
// The bound keys on the cause, not the status: a material wait rests in pending
// or queued alike, and a queued claim-failed has no releaser. Two hours is an
// operator's judgement, not a calibration (measure a board before tightening
// it): ordinary churn clears, and a wedge shows in a shift.
// PIN: TestListAnomalies_MaterialWaitGetsTheLongerBound
const materialWaitAge = 2 * time.Hour

// materialWaitCauseLiterals are the causes that end when material arrives: the
// finder's four scope tiers, its no-full-carrier, and complex's half-held
// reserve. They copy dispatch's values, since store cannot import dispatch (a
// cycle). TestMaterialWaitCauseLiteralsMatchDispatch holds the copies to fixed
// strings; no test holds dispatch's six, as a set, to them. The queue code
// cannot be the key: read-failed, claim-failed, held-bin-missing and lock-race
// are written under waiting_for_material too. Kept out, so they alarm at
// stuckOrderAge: the undetermined family (an outage is not a shortage), a
// broken hold, and the causes a person ends (a fence, a missing source, a
// refused carrier, a group holding empties only).
var materialWaitCauseLiterals = []string{
	"finder-node-empty",
	"finder-group-empty",
	"finder-pool-empty",
	"finder-plant-empty",
	"finder-no-full-carrier",
	"reserve-holding",
}

// materialWaitResolverCauseLiterals are the node-group resolver's causes, which
// name the site that parked the order, not what it is short of. Each is written
// under the code its capacity shape picks (dispatch's queueCodeForCapacity):
// waiting_for_material when the group holds no bin the order can take, a
// shortage that takes materialWaitAge; waiting_for_slot when it holds no free
// position, a throughput wait that keeps stuckOrderAge. The other writers of
// ngrp-resolve write it under waiting_for_slot only. These two are the only
// causes the bound reads the code for.
// PIN: TestListAnomalies_AMaterialWaitParkedByTheResolverKeepsTheLongerBound
var materialWaitResolverCauseLiterals = []string{
	"intake-resolve",
	"ngrp-resolve",
}

// CompletionAnomalyWindow is how far back a completion anomaly counts toward
// the health verdict (Summary.CompletionAnomalies). The list itself stays
// all-time: a completed order with no bin is an inconsistency whenever it
// happened. Unbounded, the oldest mistake would latch the verdict red.
// PIN: TestCountRecent_ExcludesAnomaliesOlderThanTheWindow
const CompletionAnomalyWindow = 24 * time.Hour

// CompletionAnomaly describes drift between terminal orders and bin
// claim state.
type CompletionAnomaly struct {
	OrderID     int64  `json:"order_id"`
	BinID       *int64 `json:"bin_id,omitempty"`
	OrderStatus string `json:"order_status"`
	BinStatus   string `json:"bin_status,omitempty"`
	Issue       string `json:"issue"`
	// ObservedAt is when the order reached the state complained about:
	// completed_at, else updated_at (a confirmed order has no completed_at).
	// countRecent reads it; listAnomaliesWith does not carry it onto the Anomaly.
	ObservedAt *time.Time `json:"observed_at,omitempty"`
}

// Anomaly describes one reconciliation finding.
type Anomaly struct {
	Category          string     `json:"category"`
	Severity          string     `json:"severity"`
	Issue             string     `json:"issue"`
	RecommendedAction string     `json:"recommended_action,omitempty"`
	OrderID           *int64     `json:"order_id,omitempty"`
	BinID             *int64     `json:"bin_id,omitempty"`
	StationUID        string     `json:"station_uid,omitempty"`
	OrderStatus       string     `json:"order_status,omitempty"`
	BinStatus         string     `json:"bin_status,omitempty"`
	Detail            string     `json:"detail,omitempty"`
	ObservedAt        *time.Time `json:"observed_at,omitempty"`
}

// Summary aggregates reconciliation counts for the health endpoint.
type Summary struct {
	// CompletionAnomalies counts only those inside CompletionAnomalyWindow
	// (countRecent). This is the one the verdict reads.
	// PIN: TestCountRecent_ExcludesAnomaliesOlderThanTheWindow
	CompletionAnomalies int `json:"completion_anomalies"`
	// CompletionAnomaliesTotal is every one on record. Reported so a windowed
	// zero cannot be mistaken for "there are none" — the old rows are still
	// real, still worth fixing, and still one query away.
	CompletionAnomaliesTotal int `json:"completion_anomalies_total"`
	// CompletionAnomalyWindowHours is CompletionAnomalyWindow, reported rather
	// than restated: the strip labels its tile from this, so the label cannot
	// drift from the constant the verdict actually uses.
	CompletionAnomalyWindowHours int        `json:"completion_anomaly_window_hours"`
	StuckOrders                  int        `json:"stuck_orders"`
	ExpiredStagedBins            int        `json:"expired_staged_bins"`
	StaleEdges                   int        `json:"stale_edges"`
	TotalAnomalies               int        `json:"total_anomalies"`
	OutboxPending                int        `json:"outbox_pending"`
	OldestOutboxAt               *time.Time `json:"oldest_outbox_at,omitempty"`
	DeadLetters                  int        `json:"dead_letters"`
	Status                       string     `json:"status"`
}

// ListOrderCompletionAnomalies surfaces high-risk drift between
// terminal orders and bin claim state.
func ListOrderCompletionAnomalies(db *sql.DB) ([]*CompletionAnomaly, error) {
	rows, err := db.Query(fmt.Sprintf(`
		SELECT o.id AS order_id, b.id AS bin_id, o.status AS order_status, b.status AS bin_status, 'terminal_order_still_claims_bin' AS issue, COALESCE(o.completed_at, o.updated_at) AS observed_at
		FROM orders o
		JOIN bins b ON b.claimed_by = o.id
		WHERE o.completed_at IS NOT NULL OR o.status IN (%s)
		UNION ALL
		SELECT o.id AS order_id, NULL::bigint AS bin_id, o.status AS order_status, '' AS bin_status, 'completed_order_missing_bin' AS issue, COALESCE(o.completed_at, o.updated_at) AS observed_at
		FROM orders o
		WHERE o.completed_at IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM order_bins ob WHERE ob.order_id = o.id)
		  -- A COMPOUND PARENT CARRIES NO BIN, so asking it for one is asking the
		  -- wrong row. Its legs hold the bins: a service dig's parent is a
		  -- container with no cargo and no robot, and a plain buried retrieve
		  -- re-parents the demand so its own fetch becomes a leg.
		  --
		  -- The anomaly was written for a different shape — a SINGLE-BIN order
		  -- whose UpdateOrderBinID never persisted, which reaches FINISHED with
		  -- its bin still sitting at source (see wiring_completion.go's diagnostic
		  -- for the same failure caught one layer up). Every compound parent
		  -- matched it too, and matched it forever, because the condition is
		  -- permanent for that shape.
		  --
		  -- Measured on the lane-stress rig 2026-08-13: TWELVE anomalies, ten
		  -- service digs and two buried retrieves, every one of them a compound
		  -- parent whose legs had delivered correctly. Zero completed orders with
		  -- no bin AND no legs — the predicate had no true positives at all, and
		  -- the strip read "Core degraded" for the whole run because of it.
		  --
		  -- THE EXEMPTION IS THE CHILD ROWS, not the order type or a flag. Whether
		  -- an order owns legs is the fact that decides whose bin it is, it is
		  -- true of both compound shapes, and it cannot drift from a label.
		  --
		  -- THE PREDICATE IS NOW SHARED. This clause was spelled inline here and
		  -- nowhere else, while seven other sites asked the same question as
		  -- order.BinID == nil -- which is true of a coordinator AND true of a
		  -- defect. This site was right and alone. helpers.OwnsNoCargoSQL is that
		  -- spelling, lifted so the other seven can reach it.
		  AND NOT `+helpers.OwnsNoCargoSQL("o")+`
		UNION ALL
		SELECT o.id AS order_id, first.bin_id AS bin_id, o.status AS order_status, COALESCE(b.status, '') AS bin_status, 'confirmed_without_completed_at' AS issue, COALESCE(o.completed_at, o.updated_at) AS observed_at
		FROM orders o
		LEFT JOIN LATERAL (SELECT ob.bin_id FROM order_bins ob WHERE ob.order_id = o.id
		                    ORDER BY ob.pick_step NULLS FIRST, ob.id LIMIT 1) first ON true
		LEFT JOIN bins b ON b.id = first.bin_id
		WHERE o.status = 'confirmed' AND o.completed_at IS NULL
		ORDER BY order_id, issue`, protocol.FailureTerminalStatusSQLList()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var anomalies []*CompletionAnomaly
	for rows.Next() {
		var a CompletionAnomaly
		var binID *int64
		var observedAt *time.Time
		if err := rows.Scan(&a.OrderID, &binID, &a.OrderStatus, &a.BinStatus, &a.Issue, &observedAt); err != nil {
			return nil, err
		}
		a.BinID = binID
		a.ObservedAt = observedAt
		anomalies = append(anomalies, &a)
	}
	return anomalies, rows.Err()
}

// countRecent returns how many of the anomalies fall inside the window.
//
// A row with no timestamp counts as recent. The alternative — silently
// dropping it — makes a NULL look like health, which is the failure family
// this whole panel exists to catch.
func countRecent(anomalies []*CompletionAnomaly, now time.Time, window time.Duration) int {
	cutoff := now.Add(-window)
	n := 0
	for _, a := range anomalies {
		if a.ObservedAt == nil || a.ObservedAt.After(cutoff) {
			n++
		}
	}
	return n
}

// ListAnomalies returns all reconciliation findings across categories.
func ListAnomalies(db *sql.DB) ([]*Anomaly, error) {
	completion, err := ListOrderCompletionAnomalies(db)
	if err != nil {
		return nil, err
	}
	return listAnomaliesWith(db, completion)
}

// stuckOrderQuery builds the runtime-stuck detector's SELECT and its args. An
// order is stuck when its last status transition (its newest order_history row,
// else its created_at) is older than its bound, measured against now, the
// injected clock those rows are stamped from. updated_at is not the clock: a
// refused retry can touch it without moving the order. The args: $1 and $2 are
// the two bounds, typed by the CASE's ::int casts (the driver sends them
// untyped, and untyped the query fails at run time); then one per material-wait
// cause, the material code, one per resolver cause, and now.
// PIN: TestListAnomalies_ARetryingOrderCannotRefreshItsOwnStalenessTimer
// PIN: TestListAnomalies_AnOrderThatJustTransitionedIsNotStuck
// PIN: TestListAnomalies_MaterialWaitGetsTheLongerBound
func stuckOrderQuery(now time.Time) (string, []any) {
	args := []any{int(stuckOrderAge.Seconds()), int(materialWaitAge.Seconds())}
	placeholders := func(values []string) string {
		out := make([]string, len(values))
		for i, v := range values {
			args = append(args, v)
			out[i] = fmt.Sprintf("$%d", len(args))
		}
		return strings.Join(out, ", ")
	}
	causes := placeholders(materialWaitCauseLiterals)
	args = append(args, string(protocol.QueueWaitingForMaterial))
	materialCode := len(args)
	resolverCauses := placeholders(materialWaitResolverCauseLiterals)
	args = append(args, now)
	return fmt.Sprintf(`
		SELECT o.id, o.status, COALESCE(h.last_progress, o.created_at) AS progressed_at,
		       COALESCE(o.queue_cause, '') AS queue_cause
		FROM orders o
		LEFT JOIN LATERAL (
		        SELECT MAX(created_at) AS last_progress
		        FROM order_history WHERE order_id = o.id
		) h ON TRUE
		WHERE o.status IN (%s)
		  AND COALESCE(h.last_progress, o.created_at) < $%d::timestamptz - (
		        CASE WHEN COALESCE(o.queue_cause, '') IN (%s)
		               OR (COALESCE(o.queue_code, '') = $%d AND COALESCE(o.queue_cause, '') IN (%s))
		             THEN $2::int ELSE $1::int END
		        * INTERVAL '1 second')
		ORDER BY progressed_at ASC`,
		protocol.RuntimeStuckCandidateStatusSQLList(), len(args),
		causes, materialCode, resolverCauses), args
}

// listAnomaliesWith is ListAnomalies over completion rows the caller already
// holds, so GetSummary, which needs those rows for countRecent, runs the
// completion query once.
func listAnomaliesWith(db *sql.DB, completion []*CompletionAnomaly) ([]*Anomaly, error) {
	var anomalies []*Anomaly
	for _, a := range completion {
		issue := a.Issue
		action := ""
		switch issue {
		case "confirmed_without_completed_at":
			action = "reapply_completion"
		case "terminal_order_still_claims_bin":
			action = "release_terminal_claim"
		}
		orderID := a.OrderID
		anomalies = append(anomalies, &Anomaly{
			Category:          "order_completion",
			Severity:          "critical",
			Issue:             issue,
			RecommendedAction: action,
			OrderID:           &orderID,
			BinID:             a.BinID,
			OrderStatus:       a.OrderStatus,
			BinStatus:         a.BinStatus,
		})
	}

	// The stuck orders, each against its own bound (stuckOrderQuery), in one
	// query so the oldest comes first whichever bound produced it.
	now := clock.Now().UTC()
	q, args := stuckOrderQuery(now)
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var orderID int64
		var status string
		var progressedAt time.Time
		var queueCause string
		if err := rows.Scan(&orderID, &status, &progressedAt, &queueCause); err != nil {
			return nil, err
		}
		// A station dwell takes this row's place rather than adding a second one
		// for the same order: its sentence says the station owns the wait and no
		// fault is behind it (stationDwellRow).
		if issue, action, detail, ok := stationDwellRow(status, queueCause); ok {
			anomalies = append(anomalies, &Anomaly{
				Category:          "order_runtime",
				Severity:          "degraded",
				Issue:             issue,
				RecommendedAction: action,
				OrderID:           &orderID,
				OrderStatus:       status,
				ObservedAt:        &progressedAt,
				Detail:            detail,
			})
			continue
		}
		// The board makes the recommendation the row's one button, and
		// cancelling a stuck order clears the row and leaves the plant as it was,
		// so it recommends looking; the repair endpoint still takes a cancel.
		// PIN: TestReconciliationService_ListAnomalies_StuckOrder
		anomalies = append(anomalies, &Anomaly{
			Category:          "order_runtime",
			Severity:          "degraded",
			Issue:             "active_order_stuck",
			RecommendedAction: "investigate_stuck_order",
			OrderID:           &orderID,
			OrderStatus:       status,
			ObservedAt:        &progressedAt,
			Detail: "the order has not CHANGED STATUS within the allowed age threshold — the time " +
				"shown is its last real transition, not the last time a writer touched the row. " +
				"Find what its robot is doing before anything else — cancelling clears the row and " +
				"leaves the plant as it was",
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// staged_expires_at is compared against the injected clock it is written
	// from. Staging does not expire (engine resolveNodeStaging stamps no
	// expiry), so this lists only bins still carrying an old stamp; it reports
	// them and releases nothing.
	rows, err = db.Query(`
		SELECT id, status, staged_expires_at
		FROM bins
		WHERE status='staged'
		  AND staged_expires_at IS NOT NULL
		  AND staged_expires_at < $1::timestamptz
		ORDER BY staged_expires_at ASC`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var binID int64
		var status string
		var observedAt time.Time
		if err := rows.Scan(&binID, &status, &observedAt); err != nil {
			return nil, err
		}
		anomalies = append(anomalies, &Anomaly{
			Category:          "bin_staging",
			Severity:          "degraded",
			Issue:             "staged_bin_expired",
			RecommendedAction: "release_staged_bin",
			BinID:             &binID,
			BinStatus:         status,
			ObservedAt:        &observedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	staleEdgeAnomalies, err := listStaleEdgeAnomalies(db)
	if err != nil {
		return nil, err
	}
	anomalies = append(anomalies, staleEdgeAnomalies...)

	stackedBinAnomalies, err := listStackedBinAnomalies(db)
	if err != nil {
		return nil, err
	}
	anomalies = append(anomalies, stackedBinAnomalies...)

	orphanManifestAnomalies, err := listOrphanManifestAnomalies(db)
	if err != nil {
		return nil, err
	}
	anomalies = append(anomalies, orphanManifestAnomalies...)

	dugLaneClaims, err := listClaimsInsideForeignDugLanes(db)
	if err != nil {
		return nil, err
	}
	anomalies = append(anomalies, dugLaneClaims...)

	return anomalies, nil
}

// listStaleEdgeAnomalies reports Edge stations the registry has marked stale.
func listStaleEdgeAnomalies(db *sql.DB) ([]*Anomaly, error) {
	var anomalies []*Anomaly
	rows, err := db.Query(`
		SELECT station_uid, last_heartbeat
		FROM edge_registry
		WHERE status='stale'
		ORDER BY station_uid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var stationID string
		var observedAt *time.Time
		if err := rows.Scan(&stationID, &observedAt); err != nil {
			return nil, err
		}
		anomalies = append(anomalies, &Anomaly{
			Category:          "edge_connectivity",
			Severity:          "degraded",
			Issue:             "edge_marked_stale",
			RecommendedAction: "request_reregistration",
			StationUID:        stationID,
			ObservedAt:        observedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return anomalies, nil
}

// listStackedBinAnomalies reports a seat holding more than one bin, most often
// an earlier cycle's evac that never finished its handoff while later cycles
// kept delivering. A seat is a root-level node, or an NGRP's direct child that
// a station claims by name (plantclaims.ClaimingStationsSQL); lane slots and
// unclaimed group children are storage and unwatched, so a clean board says
// nothing of them. A retired bin is bookkeeping, not a stack, and is not
// counted. Untyped nodes are checked, synthetic ones are not, and three types
// are excluded because more than one bin is normal there:
//
//	NGRP  synthetic parent for lanes and direct nodes
//	LANE  depth-ordered slot group (its children are the slots)
//	STOR  one supermarket position holding many bins (dispatch/store_slot.go)
//
// PIN: TestReconciliationService_ListAnomalies_AStackAtASeatInAGroup
func listStackedBinAnomalies(db *sql.DB) ([]*Anomaly, error) {
	var anomalies []*Anomaly
	rows, err := db.Query(`
		SELECT n.id, n.name, COUNT(b.id) AS bin_count
		FROM bins b
		JOIN nodes n ON n.id = b.node_id
		LEFT JOIN node_types nt ON nt.id = n.node_type_id
		LEFT JOIN nodes p ON p.id = n.parent_id
		LEFT JOIN node_types pt ON pt.id = p.node_type_id
		WHERE n.is_synthetic = false
		  AND b.status <> 'retired'
		  AND COALESCE(nt.code, '') NOT IN ('NGRP', 'LANE', 'STOR')
		  AND (n.parent_id IS NULL
		       OR (pt.code = 'NGRP' AND EXISTS (` + plantclaims.ClaimingStationsSQL("n.name") + `)))
		GROUP BY n.id, n.name
		HAVING COUNT(b.id) > 1
		ORDER BY n.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var nodeID int64
		var nodeName string
		var binCount int
		if err := rows.Scan(&nodeID, &nodeName, &binCount); err != nil {
			return nil, err
		}
		anomalies = append(anomalies, &Anomaly{
			Category:          "node_inventory",
			Severity:          "critical",
			Issue:             "multi_bin_at_non_storage_node",
			RecommendedAction: "clear_stacked_bins",
			Detail: fmt.Sprintf("node %s has %d bins stacked — likely prior evac handoff failed; clear via admin bin-move",
				nodeName, binCount),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return anomalies, nil
}

// listOrphanManifestAnomalies reports, as info, a bin with a manifest and no
// claiming order, or one claimed by a terminal order. The manifest is physical
// reality and is not cleared; the row is for review.
func listOrphanManifestAnomalies(db *sql.DB) ([]*Anomaly, error) {
	var anomalies []*Anomaly
	rows, err := db.Query(fmt.Sprintf(`
		SELECT b.id, b.label, b.status, b.claimed_by,
		       COALESCE(o.status, 'no_order') AS order_status
		FROM bins b
		LEFT JOIN orders o ON o.id = b.claimed_by
		WHERE b.manifest IS NOT NULL
		  AND (b.claimed_by IS NULL
		       OR o.status IN (%s))
		ORDER BY b.id`, protocol.TerminalStatusSQLList()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var binID int64
		var label, binStatus string
		var claimedBy *int64
		var orderStatus string
		if err := rows.Scan(&binID, &label, &binStatus, &claimedBy, &orderStatus); err != nil {
			return nil, err
		}
		anomalies = append(anomalies, &Anomaly{
			Category:          "bin_manifest",
			Severity:          "info",
			Issue:             "manifest_without_active_order",
			RecommendedAction: "review_manifest",
			BinID:             &binID,
			BinStatus:         binStatus,
			OrderID:           claimedBy,
			OrderStatus:       orderStatus,
			Detail:            fmt.Sprintf("bin %s has manifest but no active claiming order (claimed_by=%v, order_status=%s)", label, claimedBy, orderStatus),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return anomalies, nil
}

// GetSummary rolls ListAnomalies plus outbox counts into a single
// status payload for the health endpoint.
func GetSummary(db *sql.DB) (*Summary, error) {
	completion, err := ListOrderCompletionAnomalies(db)
	if err != nil {
		return nil, err
	}
	anomalies, err := listAnomaliesWith(db, completion)
	if err != nil {
		return nil, err
	}

	summary := &Summary{
		CompletionAnomalies:          countRecent(completion, time.Now().UTC(), CompletionAnomalyWindow),
		CompletionAnomaliesTotal:     len(completion),
		CompletionAnomalyWindowHours: int(CompletionAnomalyWindow / time.Hour),
		TotalAnomalies:               len(anomalies),
	}

	row := db.QueryRow(`SELECT COUNT(*), MIN(created_at) FROM outbox WHERE sent_at IS NULL AND retries < $1`, messaging.MaxOutboxRetries)
	if err := row.Scan(&summary.OutboxPending, &summary.OldestOutboxAt); err != nil {
		return nil, err
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE sent_at IS NULL AND retries >= $1`, messaging.MaxOutboxRetries).Scan(&summary.DeadLetters); err != nil {
		return nil, err
	}

	for _, a := range anomalies {
		switch a.Issue {
		case "active_order_stuck":
			summary.StuckOrders++
		case "staged_bin_expired":
			summary.ExpiredStagedBins++
		case "edge_marked_stale":
			summary.StaleEdges++
		}
	}
	summary.Status = "ok"
	if summary.OutboxPending > 0 || summary.StuckOrders > 0 || summary.ExpiredStagedBins > 0 || summary.StaleEdges > 0 {
		summary.Status = "degraded"
	}
	if summary.CompletionAnomalies > 0 || summary.DeadLetters > 0 {
		summary.Status = "critical"
	} else if summary.OldestOutboxAt != nil && time.Since(summary.OldestOutboxAt.UTC()) >= criticalOutboxAge {
		summary.Status = "critical"
	}

	return summary, nil
}

// ReleaseOrphanedClaims clears the bin and slot claims (bins.claimed_by,
// nodes.claimed_by) still held by terminal orders: a backstop for any that leak
// past the terminal transition (store.TerminalizeOrder). Returns the number
// cleared, both kinds summed.
// PIN: TestReleaseOrphanedClaims_ReleasesSlotClaims
func ReleaseOrphanedClaims(db *sql.DB) (int, error) {
	result, err := db.Exec(fmt.Sprintf(`
		UPDATE bins
		SET claimed_by = NULL, updated_at = NOW()
		WHERE claimed_by IS NOT NULL
		  AND claimed_by IN (
		    SELECT id FROM orders
		    WHERE status IN (%s)
		  )`, protocol.TerminalStatusSQLList()))
	if err != nil {
		return 0, err
	}
	n, _ := result.RowsAffected()

	// The slot dual: nodes.claimed_by held by a terminal order.
	slotRes, err := db.Exec(fmt.Sprintf(`
		UPDATE nodes
		SET claimed_by = NULL, updated_at = NOW()
		WHERE claimed_by IS NOT NULL
		  AND claimed_by IN (
		    SELECT id FROM orders
		    WHERE status IN (%s)
		  )`, protocol.TerminalStatusSQLList()))
	if err != nil {
		return int(n), err
	}
	sn, _ := slotRes.RowsAffected()
	return int(n + sn), nil
}

// ReleaseAcquiringOrphanClaims clears a bin or slot claim held by a live,
// top-level acquiring order with no live reservation on the resource, and logs
// each clear loudly, since a sweep that fires often means the two books of
// ownership (claimed_by, the reservations row, coupled by convention) keep
// coming apart. Such a claim hides the resource from every owner-blind
// availability predicate, its own order's demand included, and
// ReleaseOrphanedClaims sweeps terminal orders only. A live reservation on the
// resource by anyone leaves the claim alone (who holds it is a different
// defect), the order's rows are not touched, and a compound child, driven by
// its parent's dig, is not in the population. It rides the reconciliation pass.
// PIN: TestAcquiringOrphanClaims_OneSweepFreesTheBinAndTheDemandEscapes, TestAcquiringOrphanClaims_AHealthyClaimSurvives
// PIN: TestAcquiringOrphanClaims_ADisagreementAboutWHOIsNotSwept, TestAcquiringOrphanClaims_IsLoud
// PIN: TestAcquiringOrphanClaims_SweepsTheSlotDual
func ReleaseAcquiringOrphanClaims(db *sql.DB) (int, error) {
	// The owner is read in a CTE, not in RETURNING: RETURNING sees the new row,
	// whose claimed_by is already NULL, so the log line could not name the
	// holding order. The victims are selected first and joined back to what the
	// UPDATE changed, so the two cannot disagree about which rows were swept.
	binRows, err := db.Query(fmt.Sprintf(`
		WITH victims AS (
		  SELECT b.id, b.claimed_by AS owner FROM bins b
		  WHERE b.claimed_by IS NOT NULL
		    AND EXISTS (
		      SELECT 1 FROM orders o
		      WHERE o.id = b.claimed_by AND %s AND o.parent_order_id IS NULL
		    )
		    AND NOT `+reservations.OnTheBooksSQL(reservations.KindBin, "b.id")+`
		), swept AS (
		  UPDATE bins SET claimed_by = NULL, updated_at = NOW()
		  WHERE id IN (SELECT id FROM victims)
		  RETURNING id
		)
		SELECT v.id, v.owner FROM victims v JOIN swept s ON s.id = v.id`,
		helpers.AcquiringSQL("o")))
	if err != nil {
		return 0, fmt.Errorf("reconciliation acquiring-orphan-bin-claims: %w", err)
	}
	n := 0
	for binRows.Next() {
		var binID, orderID int64
		if err := binRows.Scan(&binID, &orderID); err != nil {
			binRows.Close()
			return n, fmt.Errorf("reconciliation acquiring-orphan-bin-claims scan: %w", err)
		}
		n++
		log.Printf("RECONCILIATION: cleared an ORPHANED CLAIM — bin %d was claimed by order %d, which "+
			"is still acquiring and holds no reservation on it. Ownership is written in two books and "+
			"they have come apart: the claim made the bin invisible to every demand INCLUDING its own "+
			"owner's. This is drift being swept, not normal operation — if it recurs, the ownership "+
			"conversion is overdue", binID, orderID)
	}
	if err := binRows.Err(); err != nil {
		binRows.Close()
		return n, fmt.Errorf("reconciliation acquiring-orphan-bin-claims rows: %w", err)
	}
	binRows.Close()

	// The node dual — a destination slot held the same way, by the same orders,
	// with the same consequence: the slot is unavailable to everybody, so no
	// demand can resolve onto it and the holder cannot progress toward it.
	slotRows, err := db.Query(fmt.Sprintf(`
		WITH victims AS (
		  SELECT nd.id, nd.claimed_by AS owner FROM nodes nd
		  WHERE nd.claimed_by IS NOT NULL
		    AND EXISTS (
		      SELECT 1 FROM orders o
		      WHERE o.id = nd.claimed_by AND %s AND o.parent_order_id IS NULL
		    )
		    AND NOT `+reservations.OnTheBooksSQL(reservations.KindSlot, "nd.id")+`
		), swept AS (
		  UPDATE nodes SET claimed_by = NULL, updated_at = NOW()
		  WHERE id IN (SELECT id FROM victims)
		  RETURNING id
		)
		SELECT v.id, v.owner FROM victims v JOIN swept s ON s.id = v.id`,
		helpers.AcquiringSQL("o")))
	if err != nil {
		return n, fmt.Errorf("reconciliation acquiring-orphan-slot-claims: %w", err)
	}
	defer slotRows.Close()
	for slotRows.Next() {
		var nodeID, orderID int64
		if err := slotRows.Scan(&nodeID, &orderID); err != nil {
			return n, fmt.Errorf("reconciliation acquiring-orphan-slot-claims scan: %w", err)
		}
		n++
		log.Printf("RECONCILIATION: cleared an ORPHANED CLAIM — slot node %d was claimed by order %d, "+
			"which is still acquiring and holds no slot reservation on it. Same two-books drift as the "+
			"bin arm, on the destination side: the slot was unavailable to every demand including the "+
			"holder's own. Not normal operation", nodeID, orderID)
	}
	return n, slotRows.Err()
}

// Queue causes this package must recognise by VALUE, because it cannot import
// the package that declares them: dispatch imports store, so store importing
// dispatch is a cycle. Both sides are held to the same strings.
// PIN: TestStationDwellCauseLiteralsMatchDispatch, TestQueueCause_ValuesAreUnchanged
const (
	causeStationWaitLiteral         = "station-wait"
	causeSwapPartnerFinishedLiteral = "swap-partner-finished"
)

// stationDwellRow decides whether a stuck-order row is a STATION DWELL and
// returns the sentence that says so; ok=false means the caller writes its
// ordinary active_order_stuck row. Staged only: the causes are written when an
// order stages at a wait the station owns, and the same string on another
// status is stale metadata from an earlier leg that would mislabel a stuck
// robot as somebody's missing click. Under station-wait the choreography may
// still be mid-flight, so it asks whether somebody knows it is their turn;
// under swap-partner-finished the other half already confirmed, so nothing is
// coming and the wait cannot end on its own.
// PIN: TestStationDwellRow_OnlyAStagedStationWaitIsADwell
func stationDwellRow(status, queueCause string) (issue, action, detail string, ok bool) {
	if protocol.Status(status) != protocol.StatusStaged {
		return "", "", "", false
	}
	switch queueCause {
	case causeStationWaitLiteral:
		return "station_wait_dwelling", "tell_the_station",
			"a robot is parked at a wait the STATION owns and Core is deliberately not advancing it — " +
				"the precondition is a fact only the station can observe (the line has cleared, the " +
				"tooling is done, somebody is ready). Nothing here is faulted and no sweep will move " +
				"it. The usual cause is that nobody knows it is their turn: find the station and ask", true
	case causeSwapPartnerFinishedLiteral:
		return "swap_survivor_dwelling", "tell_the_station",
			"a robot is parked at a station wait and its SWAP PARTNER HAS ALREADY COMPLETED — so no " +
				"second robot is coming, no line is going to clear, and this wait cannot end on its " +
				"own. The Edge sends it on by itself only when the operator's pair RELEASE was pressed " +
				"before the robot got here (kept as its release intent); a row still standing here " +
				"most likely had no such press, or its Edge is not running. Release it from the " +
				"station, or cancel it: Core's engineer release refuses a station wait", true
	}
	return "", "", "", false
}

// listClaimsInsideForeignDugLanes reports a bin or slot claimed by one order
// inside a lane another order's dig holds: a circular wait, the dig waiting for
// the holder to move its resource while the dig's lock refuses the holder
// entry. reservations.acquire refuses to create it, so a row means a dig lock
// and a foreign claim in overlapping transactions missed each other's
// uncommitted rows. It is an instrument, not a guard: the repair, a shared
// serialization point on the lane (pg_advisory_xact_lock), should be built on
// the first confirmed row, not before. Severity is warning and the action a
// human's: two healthy orders refuse each other, and releasing the dig's lane
// frees both (dispatch's dig-blocker-waits-on-this-dig wait says so too).
// PIN: TestClaimInsideForeignDugLane_NamesTheNodeInItsDetailNotAsAStation
func listClaimsInsideForeignDugLanes(db *sql.DB) ([]*Anomaly, error) {
	var anomalies []*Anomaly
	rows, err := db.Query(`
		SELECT r.order_id, r.resource_kind, r.bin_id, n.name, lane.name, dig_hold.order_id
		  FROM reservations r
		  JOIN nodes n
		    ON n.id = COALESCE((SELECT b.node_id FROM bins b WHERE b.id = r.bin_id), r.node_id)
		  JOIN nodes lane ON lane.id = n.parent_id
		  JOIN reservations dig_hold
		    ON dig_hold.resource_kind = 'mouth'
		   AND dig_hold.node_id = lane.id
		   AND dig_hold.mode = 'dig'
		   AND ` + reservations.ActiveStateSQL("dig_hold.") + `
		 WHERE r.resource_kind IN ('bin','slot')
		   AND ` + reservations.ActiveStateSQL("r.") + `
		   AND dig_hold.order_id <> r.order_id
		   AND dig_hold.order_id <> COALESCE(
		         (SELECT o.parent_order_id FROM orders o WHERE o.id = r.order_id), r.order_id)
		 ORDER BY r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var holderID, diggerID int64
		var kind, nodeName, laneName string
		var binID *int64
		if err := rows.Scan(&holderID, &kind, &binID, &nodeName, &laneName, &diggerID); err != nil {
			return nil, err
		}
		holder := holderID
		anomalies = append(anomalies, &Anomaly{
			Category:          "lane_coordination",
			Severity:          "warning",
			Issue:             "claim_inside_foreign_dug_lane",
			RecommendedAction: "release_the_dig_lane",
			OrderID:           &holder,
			BinID:             binID,
			// No StationUID: the node is not a station. The detail names it
			// (TestClaimInsideForeignDugLane_NamesTheNodeInItsDetailNotAsAStation).
			Detail: fmt.Sprintf("order %d holds a %s at %s, inside lane %s which order %d's dig holds. "+
				"Neither can proceed: the dig waits for this %s to move, and the dig's own lock is "+
				"what refuses order %d entry. Release order %d's lane. NOTE: reservations.acquire "+
				"refuses to create this, so reaching it means two overlapping transactions missed "+
				"each other — the first confirmed occurrence is the trigger to serialize the lane "+
				"(pg_advisory_xact_lock), which is deliberately not built until one is seen",
				holderID, kind, nodeName, laneName, diggerID, kind, holderID, diggerID),
		})
	}
	return anomalies, rows.Err()
}
