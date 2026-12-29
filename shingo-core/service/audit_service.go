package service

import (
	"time"

	"shingocore/domain"
	"shingocore/store"
	"shingocore/store/audit"
)

// AuditService centralizes audit-log writes and reads, so handlers do not
// reach *store.DB. Its methods are thin delegates; non-trivial audit
// composition belongs with the service that owns the entity audited
// (BinService, OrderService and the like).
type AuditService struct {
	db *store.DB
}

func NewAuditService(db *store.DB) *AuditService {
	return &AuditService{db: db}
}

// Append writes a single audit entry. entityType + entityID identify
// the subject; action is a short verb ("status", "moved", "locked",
// etc.); oldValue / newValue encode the transition; actor records the
// source ("ui", username, "system").
func (s *AuditService) Append(entityType string, entityID int64, action, oldValue, newValue, actor string) error {
	return s.db.AppendAudit(entityType, entityID, action, oldValue, newValue, actor)
}

// ListForEntity returns the audit trail for a single entity, most
// recent first.
func (s *AuditService) ListForEntity(entityType string, entityID int64) ([]*audit.Entry, error) {
	return s.db.ListEntityAudit(entityType, entityID)
}

// ListBinUOPByBin exposes the read side of bin_uop_ledger for the audit UI,
// so the handler can render a per-bin timeline without composing SQL. There
// is no per-operator or per-station reader: the ledger's actor column has no
// index, so such a filter should not be added without one.
func (s *AuditService) ListBinUOPByBin(binID int64, limit, offset int) ([]audit.BinUOPRow, error) {
	return audit.ListBinUOPByBin(s.db.DB, binID, limit, offset)
}

// ListBinUOPDiscrepancies exposes the discrepancy ledger — a view over
// bin_uop_ledger UNION bin_uop_exception (dropped stale ticks, negative
// crossings from the exceptions ledger, and release-empties that still
// carried counted parts, less those a catch-up's split took as used). See
// audit.ListBinUOPDiscrepancies for the arms.
func (s *AuditService) ListBinUOPDiscrepancies(limit, offset int) ([]audit.BinUOPRow, error) {
	return audit.ListBinUOPDiscrepancies(s.db.DB, limit, offset)
}

// ListCycleEvents exposes the truth-path delta rows the cycle-time surface
// (5.10) computes its distributions from. Returns the events oldest-first plus
// whether the row cap bit — the page has to be able to say its window was
// narrowed, because a distribution over a silently shortened window misreports
// its own n.
func (s *AuditService) ListCycleEvents(since time.Time, limit int) ([]domain.CycleEvent, bool, error) {
	return audit.ListCycleEvents(s.db.DB, since, limit)
}
