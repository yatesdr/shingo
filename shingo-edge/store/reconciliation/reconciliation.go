// Package reconciliation holds the Edge's health queries: anomalies (stuck
// orders, unconfirmed deliveries) and a summary of outbox and anomaly counts.
// The root store keeps one-line delegate methods on *store.DB. It imports
// shingoedge/store/messaging for MaxRetries (pending against dead-letter):
// store-sub-pkg-isolation in .golangci.yml leaves messaging off its deny list
// for this import.
package reconciliation

import (
	"database/sql"
	"fmt"
	"time"

	"shingo/protocol"
	"shingoedge/store/internal/helpers"
	"shingoedge/store/messaging"
)

// criticalOutboxAge is the age at which an unsent outbox message
// promotes the overall status from "degraded" to "critical".
const criticalOutboxAge = 5 * time.Minute

// Anomaly is one observed reconciliation issue.
type Anomaly struct {
	Severity          string     `json:"severity"`
	Issue             string     `json:"issue"`
	RecommendedAction string     `json:"recommended_action,omitempty"`
	OrderID           *int64     `json:"order_id,omitempty"`
	OrderUUID         string     `json:"order_uuid,omitempty"`
	Status            string     `json:"status,omitempty"`
	ObservedAt        *time.Time `json:"observed_at,omitempty"`
	Detail            string     `json:"detail,omitempty"`
}

// Summary aggregates anomaly + outbox counts and a derived overall
// status.
type Summary struct {
	TotalAnomalies       int        `json:"total_anomalies"`
	StuckOrders          int        `json:"stuck_orders"`
	DeliveredUnconfirmed int        `json:"delivered_unconfirmed"`
	OutboxPending        int        `json:"outbox_pending"`
	OldestOutboxAt       *time.Time `json:"oldest_outbox_at,omitempty"`
	DeadLetters          int        `json:"dead_letters"`
	Status               string     `json:"status"`
}

// ListAnomalies returns anomalies for stuck active orders and for
// orders that have been "delivered" but never confirmed within the
// edge thresholds.
func ListAnomalies(db *sql.DB) ([]*Anomaly, error) {
	var anomalies []*Anomaly

	// Edge mirrors Core's full status vocabulary (dispatched and faulted are on
	// the Edge row), so the shared predicate splices as is. The bound is picked
	// per row by queue_code: docs/sweeps-and-monitors.md, "Edge — the anomaly
	// board's staleness bounds".
	// PIN: TestListAnomalies_MaterialWaitGetsTheLongerBound
	rows, err := db.Query(fmt.Sprintf(`SELECT id, uuid, status, updated_at
		FROM orders
		WHERE status IN (%s)
		  AND updated_at < datetime('now',
		        CASE WHEN queue_code = ? THEN ? ELSE ? END)
		ORDER BY updated_at ASC`, protocol.RuntimeStuckCandidateStatusSQLList()),
		string(protocol.QueueWaitingForMaterial), "-2 hours", "-30 minutes")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var orderID int64
		var orderUUID, status, updatedAt string
		if err := rows.Scan(&orderID, &orderUUID, &status, &updatedAt); err != nil {
			return nil, err
		}
		observed := helpers.ScanTime(updatedAt)
		anomalies = append(anomalies, &Anomaly{
			Severity:          "degraded",
			Issue:             "active_order_stuck",
			RecommendedAction: "sync_order_status",
			OrderID:           &orderID,
			OrderUUID:         orderUUID,
			Status:            status,
			ObservedAt:        &observed,
			Detail:            "order has not advanced within the local threshold",
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = db.Query(`SELECT id, uuid, status, updated_at
		FROM orders
		WHERE status = 'delivered'
		  AND updated_at < datetime('now', ?)
		ORDER BY updated_at ASC`, "-10 minutes")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var orderID int64
		var orderUUID, status, updatedAt string
		if err := rows.Scan(&orderID, &orderUUID, &status, &updatedAt); err != nil {
			return nil, err
		}
		observed := helpers.ScanTime(updatedAt)
		anomalies = append(anomalies, &Anomaly{
			Severity:          "degraded",
			Issue:             "delivered_order_unconfirmed",
			RecommendedAction: "sync_order_status",
			OrderID:           &orderID,
			OrderUUID:         orderUUID,
			Status:            status,
			ObservedAt:        &observed,
			Detail:            "delivery was recorded locally but has remained unconfirmed",
		})
	}
	return anomalies, rows.Err()
}

// GetSummary returns a Summary with anomaly + outbox counts and a
// derived overall status.
func GetSummary(db *sql.DB) (*Summary, error) {
	anomalies, err := ListAnomalies(db)
	if err != nil {
		return nil, err
	}
	summary := &Summary{TotalAnomalies: len(anomalies)}

	// MIN(created_at) returns NULL when no rows match, so scan into NullString.
	row := db.QueryRow(`SELECT COUNT(*), MIN(created_at) FROM outbox WHERE sent_at IS NULL AND retries < ?`, messaging.MaxRetries)
	var oldest sql.NullString
	if err := row.Scan(&summary.OutboxPending, &oldest); err != nil {
		return nil, err
	}
	if oldest.Valid && oldest.String != "" {
		t := helpers.ScanTime(oldest.String)
		summary.OldestOutboxAt = &t
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE sent_at IS NULL AND retries >= ?`, messaging.MaxRetries).Scan(&summary.DeadLetters); err != nil {
		return nil, err
	}
	for _, a := range anomalies {
		switch a.Issue {
		case "active_order_stuck":
			summary.StuckOrders++
		case "delivered_order_unconfirmed":
			summary.DeliveredUnconfirmed++
		}
	}
	summary.Status = "ok"
	if summary.TotalAnomalies > 0 || summary.OutboxPending > 0 {
		summary.Status = "degraded"
	}
	if summary.DeadLetters > 0 {
		summary.Status = "critical"
	} else if summary.OldestOutboxAt != nil && time.Since(summary.OldestOutboxAt.UTC()) >= criticalOutboxAge {
		summary.Status = "critical"
	}
	return summary, nil
}
