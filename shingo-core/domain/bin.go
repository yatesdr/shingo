package domain

import (
	"encoding/json"
	"fmt"
	"time"

	"shingo/protocol"
)

// Bin is a physical container that holds a payload at a node. Its
// fields mirror the bins table plus the joined columns (BinTypeCode,
// NodeName) that every read-path SELECT in store/bins pulls through a
// JOIN — they ride along with the struct so callers don't have to look
// them up separately.
type Bin struct {
	ID              int64      `json:"id"`
	BinTypeID       int64      `json:"bin_type_id"`
	Label           string     `json:"label"`
	Description     string     `json:"description"`
	NodeID          *int64     `json:"node_id,omitempty"`
	Status          BinStatus  `json:"status"`
	ClaimedBy       *int64     `json:"claimed_by,omitempty"`
	StagedAt        *time.Time `json:"staged_at,omitempty"`
	StagedExpiresAt *time.Time `json:"staged_expires_at,omitempty"`
	PayloadCode     string     `json:"payload_code"`
	Manifest        *string    `json:"manifest,omitempty"`
	UOPRemaining    int        `json:"uop_remaining"`
	// DeltaEpoch is the bin's count generation. Core bumps it at every count
	// reset (service.BinManifestService's bumpEpoch), and tells the station
	// holding the bin of the new one (protocol.BinEpochRefresh). A lift does not
	// change it (bins.LiftToTransitTx).
	DeltaEpoch        int64      `json:"delta_epoch"`
	ManifestConfirmed bool       `json:"manifest_confirmed"`
	Locked            bool       `json:"locked"`
	LockedBy          string     `json:"locked_by"`
	LockedAt          *time.Time `json:"locked_at,omitempty"`
	LastCountedAt     *time.Time `json:"last_counted_at,omitempty"`
	LastCountedBy     string     `json:"last_counted_by"`
	LoadedAt          *time.Time `json:"loaded_at,omitempty"`
	AnomalyAt         *time.Time `json:"anomaly_at,omitempty"`
	// AnomalyNote is where the robot carrying this bin last was, recorded when
	// the bin was stranded. Free text for a human: most of finding a stranded
	// bin is the walking, and this turns the search into a map pin. Empty when
	// nothing could be inferred, and on every bin stranded before v96.
	AnomalyNote string `json:"anomaly_note,omitempty"`
	// LostByHand: a person driving a robot set it down where Core cannot book it,
	// so it is on no robot, and no order's finish says where it is
	// (helpers.LostByHandSQL).
	LostByHand bool      `json:"lost_by_hand,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	// Joined fields
	BinTypeCode string `json:"bin_type_code"`
	// BinFamilyID is its bin type's carrier family: what a CLEAR may not change.
	BinFamilyID int64  `json:"-"`
	NodeName    string `json:"node_name"`
	UOPCapacity int    `json:"uop_capacity,omitempty"` // JOIN from payloads.uop_capacity
	// The robot-group facts, joined so the dispatch capability decision is a
	// pure function over one scanned row rather than three follow-up reads.
	// Both source columns are named robot_group in their own tables and they
	// mean DIFFERENT things, so they are named apart here on purpose:
	// CarrierRequiredRobotGroup is bin_types.required_robot_group, a refusal;
	// PayloadRobotGroup is payloads.robot_group, the group for a loaded bin.
	// See dispatch/robot_group.go for how they combine.
	CarrierRequiredRobotGroup string `json:"carrier_required_robot_group,omitempty"` // JOIN from bin_types.required_robot_group
	PayloadRobotGroup         string `json:"payload_robot_group,omitempty"`          // JOIN from payloads.robot_group
	PayloadNearEmptyEnabled   bool   `json:"payload_near_empty_enabled,omitempty"`   // JOIN from payloads.near_empty_enabled
	PayloadNearEmptyGroup     string `json:"payload_near_empty_group,omitempty"`     // JOIN from payloads.near_empty_robot_group
	PayloadNearEmptyPct       int    `json:"payload_near_empty_pct,omitempty"`       // JOIN from payloads.near_empty_threshold_pct
	// BinTypeBare is bin_types.bare: the carrier holds no container and is never
	// an empty anybody can be given (bins.EmptyCarrierWhere). Joined so the
	// node-bins row can say so without a read of its own.
	BinTypeBare bool `json:"bin_type_bare,omitempty"`
	// HasPendingReservation is true when any order holds a pending (pre-claim)
	// reservation on the bin, joined by BinJoinQuery from the reservations
	// table; it is owner-blind, and PendingReservedBy says whose. Pending alone
	// is enough: a confirmed reservation moves with a hard claimed_by in one
	// transaction, which the claimed_by check covers.
	HasPendingReservation bool `json:"has_pending_reservation,omitempty"`
	// PendingReservedBy is the order holding that pending reservation, nil when
	// none does (at most one can: uq_reservations_bin_active). It makes the
	// pick-up question owner-aware (binresolver.BinUnavailableReasonFor): the
	// holder may re-find its own bin, and nobody else may take it. Not on the
	// wire.
	PendingReservedBy *int64 `json:"-"`
	// AtSyntheticNode is the bin's node's is_synthetic, joined by BinJoinQuery: a
	// bin on _TRANSIT or a robot's deck is not at any place anybody can pick it
	// up from. Not on the wire.
	AtSyntheticNode bool `json:"-"`
	// AtDisabledNode is the bin's node switched off (NOT nodes.enabled), joined
	// by BinJoinQuery: a disabled node is dead to automation, so a reader that
	// judges bins read off several nodes (a dedicated loader's pool) passes over
	// it there, as the SQL's NodeEnabledSQL does. False for a bin at no node.
	// Not on the wire.
	AtDisabledNode bool `json:"-"`
	// QualityHold is the per-bin containment marker (v118): an operator's
	// "Send to Quality Hold" set it, and the bin must not be SOURCED back into
	// the ordinary flow while it waits for (or sits in) containment. The
	// source finder skips held candidates; occupancy and inventory reads see
	// it normally — the bin physically occupies its spot either way.
	QualityHold bool `json:"quality_hold,omitempty"`
	// TotesOnCart is bins.totes_on_cart: the totes standing on the cart,
	// filled or empty. nil is unknown; 0 is tops & bottoms (a tote cart with no
	// totes on it; protocol.CarrierTopsAndBottoms). Every statement that
	// empties a carrier writes nil (service/bin_manifest.go emptiedCarrierSET);
	// a person declares it with the CLEAR or the admin bin edit.
	TotesOnCart *int `json:"totes_on_cart,omitempty"`
	// TotesPerLayer is the carrier type's bin_types.totes_per_layer, joined by
	// BinJoinQuery so the node-bins row can carry it without a read of its own.
	// nil for a carrier that says none.
	TotesPerLayer *int `json:"totes_per_layer,omitempty"`
	// HeldSince is bins.held_since: when an unfinished carrier entered a
	// partial home of its own part, nil anywhere else. Read with the bin so the
	// node-bins answer asks for a held partial's line only where one stands.
	HeldSince *time.Time `json:"held_since,omitempty"`
}

// ManifestEntry is one line of a bin's manifest, marshalled into the
// bins.manifest JSON column: a part number, optionally a lot code and notes.
// It carries no quantity: how many is derived from bins.uop_remaining and the
// payload template where it is needed (protocol.LinePieces), and a stored
// count goes stale on the first consumed part (PIN:
// TestManifestEntry_MarshalsNoQuantity). An old line's qty key is ignored on
// read (PIN: TestBin_ParseManifest_IgnoresHistoricalQty).
//
// Writes emit the key part_number; reads also take catid, which bins loaded
// before the rename still carry, and part_number wins on a line with both (PIN:
// TestManifestEntry_ReadsEitherKey, TestManifestEntry_MarshalsPartNumberOnly).
type ManifestEntry struct {
	PartNumber string `json:"part_number"`
	LotCode    string `json:"lot_code,omitempty"`
	Notes      string `json:"notes,omitempty"`
}

// UnmarshalJSON reads a manifest line under either key: part_number, else the
// older catid (see ManifestEntry).
func (e *ManifestEntry) UnmarshalJSON(b []byte) error {
	// Alias defeats the recursion; the extra field catches the legacy spelling.
	type entry ManifestEntry
	var raw struct {
		entry
		LegacyCatID string `json:"catid"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*e = ManifestEntry(raw.entry)
	if e.PartNumber == "" {
		e.PartNumber = raw.LegacyCatID
	}
	return nil
}

// Manifest is the parsed form of a Bin.Manifest JSON field — a flat
// list of ManifestEntry. Stored as a single JSON string column; the
// split into items is a domain concern, not a DB-layer one.
type Manifest struct {
	Items []ManifestEntry `json:"items"`
}

// OnHold is whether the bin hold locks the bin: its marker, which a person's
// lock never carries (bins.LockForHold).
// PIN: TestBinHold_TheHoldTakesOnlyAFreeCart
func (b *Bin) OnHold() bool { return b.LockedBy == "hold" }

// LoadEnded reports whether b has been loaded or cleared since the generation
// epoch a press names, which says the load it was made on; 0 names none.
// PIN: TestWindowPressDoors_ACopyThatLandsAnHourLate, TestLateButtons_CoreRefusesWhatChangedSinceThePress
func (b *Bin) LoadEnded(epoch int64) bool { return epoch != 0 && b.DeltaEpoch != epoch }

// ChangedSentence is the refusal of a press on a bin that is no longer what the
// person saw: what is there now, as its bins row shows it, the label and the
// part or that it is bare. No count: the row carries none.
func (b *Bin) ChangedSentence() string {
	holds := "bare"
	if b.PayloadCode != "" {
		holds = b.PayloadCode
	}
	return "the bin changed since you looked — it now holds " + b.Label + " (" + holds + ")"
}

// HeldAgainSentence is the refusal of a press that would take off a quality hold
// put on since the person looked.
func (b *Bin) HeldAgainSentence() string {
	return b.Label + " was put on hold again since you looked — it stays held"
}

// ParseManifest decodes the bin's manifest JSON into a Manifest. A
// nil or empty manifest pointer returns an empty, non-nil Manifest so
// callers can append to m.Items unconditionally.
func (b *Bin) ParseManifest() (*Manifest, error) {
	if b.Manifest == nil || *b.Manifest == "" {
		return &Manifest{}, nil
	}
	var m Manifest
	if err := json.Unmarshal([]byte(*b.Manifest), &m); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	return &m, nil
}

// Layers is the cart's height in layers (protocol.ToteLayers): its totes on the
// cart as a whole number of its type's totes per layer.
func (b *Bin) Layers() (int, bool) { return protocol.ToteLayers(b.TotesOnCart, b.TotesPerLayer) }

// Stocked is whether the carrier holds stock: its count above 0. A carrier
// counted to nothing holds none whatever its part says, and neither does an
// overpack (a count below 0). The one Go spelling of the fact
// (TestRule7_CountedToNothingHasOneSpelling): helpers.StockSQL is its SQL
// twin, and the bins feed's Stocked, the Edge's one reading of it, is this.
func (b *Bin) Stocked() bool { return b.UOPRemaining > 0 }

// Partial is whether the carrier is a partial of its part: it has a part, is
// stocked, and is below the part's capacity (UOPCapacity, off the payloads
// join). At or over the capacity it is a full; with no part or no capacity it
// is never a partial. The bins feed's Partial is this.
func (b *Bin) Partial() bool {
	return b.PayloadCode != "" && b.Stocked() && b.UOPRemaining < b.UOPCapacity
}

// CarrierState is what stands on the cart (protocol.CarrierStateOf): loaded,
// bare, tops & bottoms, leftover, unverified or empty.
func (b *Bin) CarrierState() protocol.CarrierState {
	return protocol.CarrierStateOf(b.PayloadCode, b.BinTypeBare, b.TotesOnCart, b.TotesPerLayer)
}

// TotesEdit is the admin bin edit's count of totes on the cart
// (bins.totes_on_cart). A nil *TotesEdit leaves the column alone; To nil
// writes unknown; 0 is tops & bottoms.
type TotesEdit struct{ To *int }
