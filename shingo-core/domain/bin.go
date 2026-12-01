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
	// DeltaEpoch labels the current load-lifecycle for this bin.
	// Increments in Core's bin_manifest service on every load boundary
	// (SetForProduction, ClearForReuseTx). Carried on the wire in
	// BinUOPDelta so Core's dedup table can scope replay-protection per
	// load instead of per bin identity — see the v22 migration.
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
	AnomalyNote string    `json:"anomaly_note,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	// HoldPushAt is the stage-2 hold's deadline: when a loaded cart becomes
	// sourceable if nobody pushes it first. NULL is not held.
	HoldPushAt *time.Time `json:"hold_push_at,omitempty"`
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
	// HasPendingReservation is populated by BinJoinQuery from the reservations
	// table. True when ANY order holds a pending (pre-claim) reservation on this
	// bin — owner-blind, so it may be this order's own hold (the reserve reconcile
	// loads its own holds separately, before consulting this). BinUnavailableReason
	// checks this field so the dispatch loop never offers a reserved bin as a claim
	// candidate. Pending-ONLY is sufficient because a confirmed reservation coincides
	// with a hard claimed_by (structural, since the one-tx claim+confirm moves them
	// together), which the separate claimed_by check already covers.
	HasPendingReservation bool `json:"has_pending_reservation,omitempty"`
	// PendingReservedBy is the order holding that pending reservation, nil when
	// none does (at most one can: uq_reservations_bin_active). It is what makes
	// the pick-up question owner-aware (B1, Rule 4): the holder may re-find its
	// own bin, and nobody else may take it by accident. Not on the wire.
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

// ManifestEntry is a single line in a bin's manifest — one part number,
// optionally tagged with a lot code and free-form notes. Marshalled into the
// bins.manifest JSON column.
//
// IT CARRIES NO QUANTITY, AND THAT IS DELIBERATE. The manifest says WHICH
// parts are in the carrier; how many is derived from bins.uop_remaining and
// the payload template wherever it is needed, by protocol.ManifestItem's count
// rule. It used to
// carry a `qty`, and it was never a usable count: resolveTemplateManifest
// copied the TEMPLATE's per-cycle ratio into it regardless of how full the
// bin actually was, while SyncUOPAndClaim wrote the remaining cycle count.
// Two different quantities under one name, and a reader got whichever writer
// ran last. Nothing rewrote the manifest as UOP drained during production
// either, so whichever number was there went stale on the first consumed
// part.
//
// Do not helpfully add a quantity back. If a workflow ever needs the count
// as it was at LOAD time rather than as it is now, that is template
// versioning, not a field here — a stored copy would go stale the same way.
//
// Historical bins in production still carry a `qty` key. It is ignored on
// read; nothing migrates it, because nothing reads it.
//
// ── THE KEY IS `part_number`, AND `catid` IS STILL READ ─────────────────────
//
// It was written as `catid` for as long as this column has existed, matching
// payload_manifest's own column — which was itself named part_number and filled
// with cat ids. Both spellings named the same intent and neither described what
// was in the box. The line names a PART; the key says so now.
//
// Reads accept either, because every bin standing on a plant floor today
// carries the old key and no migration rewrites a jsonb column under a running
// plant. UnmarshalJSON takes `part_number` when present and falls back to
// `catid`; writes emit `part_number` only. A bin loaded before the upgrade and
// consumed after it reads correctly the whole way through, which is the only
// property that matters here.
type ManifestEntry struct {
	PartNumber string `json:"part_number"`
	LotCode    string `json:"lot_code,omitempty"`
	Notes      string `json:"notes,omitempty"`
}

// UnmarshalJSON reads a manifest line under either key. See the type comment:
// `part_number` is what this writes, `catid` is what every bin already on the
// floor carries, and a plant runs both at once for as long as those bins take
// to drain.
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

// ParseManifest decodes the bin's manifest JSON into a Manifest. A
// nil or empty manifest pointer returns an empty, non-nil Manifest so
// callers can append to m.Items unconditionally.
//
// This method lives on domain.Bin because it reads only the Bin's own
// Manifest field and uses no external state — decoding is pure data,
// not persistence.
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
