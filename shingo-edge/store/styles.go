package store

import (
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// ListStyles returns every live style ordered by name, retired ones skipped
// (processes.ListStyles).
func (db *DB) ListStyles() ([]processes.Style, error) {
	return processes.ListStyles(db.DB)
}

// ListStylesByProcess returns one process's live styles ordered by name
// (processes.ListStylesByProcess).
func (db *DB) ListStylesByProcess(processID int64) ([]processes.Style, error) {
	return processes.ListStylesByProcess(db.DB, processID)
}

// GetStyle looks up a single style by id, retired or not (processes.GetStyle).
func (db *DB) GetStyle(id int64) (*processes.Style, error) {
	return processes.GetStyle(db.DB, id)
}

// CreateStyle inserts a new style and returns the new row id.
func (db *DB) CreateStyle(name, description string, processID int64) (int64, error) {
	return processes.CreateStyle(db.DB, name, description, processID)
}

// UpdateStyle modifies a live style; on a retired one it changes nothing.
func (db *DB) UpdateStyle(id int64, name, description string, processID int64) error {
	return processes.UpdateStyle(db.DB, id, name, description, processID)
}

// SetStyleExpectedCATID sets (or clears, when empty) a live style's expected
// PLC part-identity value (WarLink CATID_01), which the engine's CATID checks
// read (engine/catid_set.go).
func (db *DB) SetStyleExpectedCATID(id int64, expectedCATID string) error {
	return processes.SetStyleExpectedCATID(db.DB, id, expectedCATID)
}

// DeleteStyle retires a style by id rather than removing it
// (processes.DeleteStyle).
func (db *DB) DeleteStyle(id int64) error {
	return processes.DeleteStyle(db.DB, id)
}

// RestoreStyle un-retires a style by id, refused when a claim of it names a
// node another station claims (processes.RestoreStyle).
func (db *DB) RestoreStyle(kinds domain.CoreNodeKinds, id int64) error {
	return processes.RestoreStyle(db.DB, kinds, id)
}

// StyleDeleteImpact counts every row a HARD delete of this style would destroy,
// so the operator confirmation can name the number instead of implying it.
func (db *DB) StyleDeleteImpact(id int64) (*processes.StyleImpact, error) {
	return processes.StyleDeleteImpact(db.DB, id)
}

// CloneStyle creates a new style in src's process, copying src's live claims
// less what the write gate refuses (processes.CloneStyle). Returns the new
// style id.
func (db *DB) CloneStyle(kinds domain.CoreNodeKinds, srcID int64, name, description, calledBy string) (int64, error) {
	return processes.CloneStyle(db.DB, kinds, srcID, name, description, calledBy)
}

// ListClaimsByContainmentDest returns every live claim whose containment
// destination is dest (the containment release path's claim lookup).
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (db *DB) ListClaimsByContainmentDest(dest string) ([]processes.NodeClaim, error) {
	return processes.ListClaimsByContainmentDest(db.DB, dest)
}

// ListContainmentClaimsForPayload returns every live claim bound to a payload
// that declares a containment destination (the recall path's work list).
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (db *DB) ListContainmentClaimsForPayload(payloadCode string) ([]processes.NodeClaim, error) {
	return processes.ListContainmentClaimsForPayload(db.DB, payloadCode)
}

// ListAllContainmentClaims returns every live claim that declares a
// containment destination (the containment screen's node grouping).
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (db *DB) ListAllContainmentClaims() ([]processes.NodeClaim, error) {
	return processes.ListAllContainmentClaims(db.DB)
}

// ListProduceContainmentDestinations returns, per process id, the first
// containment destination its live styles' produce claims declare (the
// settings toggle's derived read).
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (db *DB) ListProduceContainmentDestinations() (map[int64]string, error) {
	return processes.ListProduceContainmentDestinations(db.DB)
}

// ListClaimWatchPlaces returns, per process id, the places its live claims
// name across every live style that an Edge decision reads from the bins table
// (processes.ListClaimWatchPlaces).
func (db *DB) ListClaimWatchPlaces() (map[int64][]string, error) {
	return processes.ListClaimWatchPlaces(db.DB)
}
