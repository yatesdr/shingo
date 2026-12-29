package service

import (
	"database/sql"

	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// StyleService owns the style aggregate's CRUD — styles themselves
// (recipes a process can run) and style_node_claims (which core
// nodes a style needs material from, plus the per-claim swap mode
// configuration). These two concepts are tightly coupled: a style
// declares its claims, claims belong to exactly one style.
type StyleService struct {
	db *store.DB

	// spotsCleared hears every keep-staged spot a claim write moved or cleared,
	// once the write has committed. The engine installs it
	// (OnKeepStagedSpotsCleared): a spare left standing on a spot nothing keeps
	// any more goes back to where it came from. Nil in a service built without
	// an engine.
	spotsCleared func([]processes.KeptSpot)

	// deriveSeats makes a process's seats whole after a claim write, the
	// seats it makes waiting for the process's claims report (engine
	// deriveSeats), installed by the engine (SetSeatDeriver). Nil in a service
	// built without an engine.
	deriveSeats func(processID int64)
}

// SetSeatDeriver installs what a committed claim write calls with the style's
// process. Installed once, at engine construction, before any write.
func (s *StyleService) SetSeatDeriver(fn func(processID int64)) { s.deriveSeats = fn }

// seatsOf derives the seats of styleID's process, a retired style's included.
func (s *StyleService) seatsOf(styleID int64) {
	if s.deriveSeats == nil {
		return
	}
	if st, err := s.db.GetStyle(styleID); err == nil && st != nil {
		s.deriveSeats(st.ProcessID)
	}
}

// OnKeepStagedSpotsCleared installs the listener for spots a claim write moved
// or cleared. Installed once, at engine construction, before any write.
func (s *StyleService) OnKeepStagedSpotsCleared(fn func([]processes.KeptSpot)) {
	s.spotsCleared = fn
}

func (s *StyleService) keepStagedSpotsCleared(moved []processes.KeptSpot) {
	if len(moved) > 0 && s.spotsCleared != nil {
		s.spotsCleared(moved)
	}
}

// NewStyleService constructs a StyleService wrapping the shared
// *store.DB.
func NewStyleService(db *store.DB) *StyleService {
	return &StyleService{db: db}
}

// ── Styles ────────────────────────────────────────────────────────

// List returns all styles ordered by name.
func (s *StyleService) List() ([]processes.Style, error) {
	return s.db.ListStyles()
}

// ListByProcess returns styles for a single process_id.
func (s *StyleService) ListByProcess(processID int64) ([]processes.Style, error) {
	return s.db.ListStylesByProcess(processID)
}

// Get returns one style by id.
func (s *StyleService) Get(id int64) (*processes.Style, error) {
	return s.db.GetStyle(id)
}

// Create inserts a new style and returns the new row id.
func (s *StyleService) Create(name, description string, processID int64) (int64, error) {
	return s.db.CreateStyle(name, description, processID)
}

// Update modifies an existing style.
func (s *StyleService) Update(id int64, name, description string, processID int64) error {
	return s.db.UpdateStyle(id, name, description, processID)
}

// SetExpectedCATID sets (or clears, when empty) the style's expected PLC
// part-identity value (WarLink CATID_01). Written by the style editor
// alongside a create/update; drives the A5 CATID guard.
func (s *StyleService) SetExpectedCATID(id int64, expectedCATID string) error {
	return s.db.SetStyleExpectedCATID(id, expectedCATID)
}

// Delete RETIRES a style by id. Nothing is destroyed; see store DeleteStyle.
func (s *StyleService) Delete(id int64) error {
	if err := s.db.DeleteStyle(id); err != nil {
		return err
	}
	s.seatsOf(id)
	return nil
}

// Restore un-retires a style by id. kinds is Core's node list: a claim of the
// style naming a node another station claims refuses it (store.RestoreStyle).
func (s *StyleService) Restore(kinds domain.CoreNodeKinds, id int64) error {
	if err := s.db.RestoreStyle(kinds, id); err != nil {
		return err
	}
	s.seatsOf(id)
	return nil
}

// DeleteImpact reports what the style is carrying, for the confirmation the
// operator sees before retiring it.
func (s *StyleService) DeleteImpact(id int64) (*processes.StyleImpact, error) {
	return s.db.StyleDeleteImpact(id)
}

// Clone duplicates an existing style (same process) along with every
// style_node_claim row. The new style starts inactive; the caller sets it
// active separately. Operators use this to scaffold a per-payload variant of
// a style that shares robot choreography.
//
// calledBy is stamped on every copied claim (source='cloned'). kinds is
// Core's lane set: a copied claim naming a lane refuses the clone.
func (s *StyleService) Clone(kinds domain.CoreNodeKinds, srcID int64, name, description, calledBy string) (int64, error) {
	id, err := s.db.CloneStyle(kinds, srcID, name, description, calledBy)
	if err == nil {
		s.seatsOf(id)
	}
	return id, err
}

// ── Style/node claims ─────────────────────────────────────────────

// ListClaims returns every claim for a style, exactly as stored, enriched
// with nothing: a loader's replenishment and layout are the Core loader's.
func (s *StyleService) ListClaims(styleID int64) ([]processes.NodeClaim, error) {
	claims, err := s.db.ListStyleNodeClaims(styleID)
	if err != nil {
		return nil, err
	}
	return claims, nil
}

// ListContainmentClaims returns every live claim that declares a containment
// destination. The containment screen groups its nodes from this: each
// distinct containment destination is a section, each claim its outbound
// release target.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
func (s *StyleService) ListContainmentClaims() ([]processes.NodeClaim, error) {
	return s.db.ListAllContainmentClaims()
}

// GetClaim returns one claim by id.
func (s *StyleService) GetClaim(id int64) (*processes.NodeClaim, error) {
	return s.db.GetStyleNodeClaim(id)
}

// UpsertClaim inserts or updates a claim and returns the row id.
// Validates manual_swap invariants (auto_confirm and outbound
// destination) and refuses a lane on any leg (kinds, Core's lane set) inside
// the underlying sub-package.
func (s *StyleService) UpsertClaim(kinds domain.CoreNodeKinds, in processes.NodeClaimInput) (int64, error) {
	var id int64
	var moved []processes.KeptSpot
	err := s.db.Transaction(func(tx *sql.Tx) error {
		var err error
		id, moved, err = processes.UpsertClaimChecked(tx, kinds, in)
		return err
	})
	if err == nil {
		s.keepStagedSpotsCleared(moved)
		s.seatsOf(in.StyleID)
	}
	return id, err
}

// DeleteClaim removes a claim row by id.
func (s *StyleService) DeleteClaim(id int64) error {
	// The claim's style, read before the write, for the seats after it.
	var styleID int64
	if c, err := s.db.GetStyleNodeClaim(id); err == nil && c != nil {
		styleID = c.StyleID
	}
	var moved []processes.KeptSpot
	err := s.db.Transaction(func(tx *sql.Tx) error {
		var err error
		moved, err = processes.DeleteClaimChecked(tx, id)
		return err
	})
	if err == nil {
		s.keepStagedSpotsCleared(moved)
		s.seatsOf(styleID)
	}
	return err
}
