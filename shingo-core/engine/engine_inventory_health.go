package engine

import "shingocore/domain"

// ── Ledger-integrity reads ───────────────────────────────────
//
// Read-side only: every value comes from bins and bin_uop_ledger, which are
// already on disk. See store/bins/ledger_integrity.go for what each answers
// and why the negatives are deliberately not clamped away.

// CarrierBindings lists every carrier, the payload ShinGo believes it holds and
// when that belief last started. The read behind 5.11's stale-binding candidates
// (/material-flags), and it selects nothing — the candidate rule is a pure
// function in www so it can be tested at its boundary and can include the rows
// whose binding age is unknowable.
func (e *Engine) CarrierBindings() ([]domain.CarrierBinding, error) {
	return e.db.CarrierBindings()
}
