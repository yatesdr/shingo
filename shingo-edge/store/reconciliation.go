package store

// reconciliation.go: the *DB doors onto store/reconciliation.

import "shingoedge/store/reconciliation"

// ListReconciliationAnomalies returns anomalies for stuck active orders and
// for delivered-but-unconfirmed orders (reconciliation.ListAnomalies).
func (db *DB) ListReconciliationAnomalies() ([]*reconciliation.Anomaly, error) {
	return reconciliation.ListAnomalies(db.DB)
}

// GetReconciliationSummary returns a Summary with anomaly + outbox
// counts and a derived overall status.
func (db *DB) GetReconciliationSummary() (*reconciliation.Summary, error) {
	return reconciliation.GetSummary(db.DB)
}
