// ledger_integrity.go — row shapes for the bins UOP ledger forensics.
//
// The queries live in store/bins/ledger_integrity.go, which explains what each
// answers and why negatives are deliberately not clamped away. The types are
// here so www handlers can name them without importing the store.

package domain

import "time"

// DeltaIntegrity is one payload's delta-drop total over a window, beside its
// current plant-wide ledger total: a payload reading -443 in-loop beside about
// 443 UOP of dropped credits shows the mechanism behind the negative on sight.
// UOPLost counts only the two drop ops; MixedContents counts rebinds and
// carries no UOP, because a rebind applies its delta
// (audit.OpPayloadReboundWithInventory), and summing it into the loss would
// corrupt the one comparison the panel makes.
type DeltaIntegrity struct {
	PayloadCode string `json:"payload_code"`

	// UOPLost is the NET effect of dropped deltas on the ledger: how much the
	// count reads BELOW reality because of them. Positive means dropped credits
	// dominate, which is the shape that produces a negative in-loop total.
	//
	// Net, not magnitude, because the sign is what makes it comparable to the
	// ledger total sitting next to it. The two directions are broken out below
	// for anyone who needs to see how it was arrived at.
	UOPLost int `json:"uop_lost"`
	// UOPRecovered is the part of the payload-mismatch drops that later landed
	// anyway: the running net carries a refused delta's units into the scope's
	// next accepted message, whose ledger row records them as healed. Signed
	// like UOPLost, and already subtracted from it — a refused delta that
	// landed is recovered, not lost. A stale-epoch drop never heals (its
	// generation's later deltas are dropped too), so only mismatches count.
	UOPRecovered int `json:"uop_recovered"`
	// CreditsDropped is the units of INBOUND count that never landed — the
	// ledger reads low by this much.
	CreditsDropped int `json:"credits_dropped"`
	// ConsumesDropped is the units of consumption that never landed — the
	// ledger reads high by this much.
	ConsumesDropped int `json:"consumes_dropped"`
	// DropRows is how many deltas were dropped, across both ops.
	DropRows int `json:"drop_rows"`
	// StaleEpochRows / PayloadMismatchRows split DropRows by cause. Two
	// different bugs; a panel that says only "42 drops" cannot tell you which.
	StaleEpochRows      int `json:"stale_epoch_rows"`
	PayloadMismatchRows int `json:"payload_mismatch_rows"`

	// MixedContents is how many bins had their payload rebound while holding
	// units under the old label. A COUNT ONLY — no UOP total, deliberately.
	// Each needs a cycle count; none is a loss.
	MixedContents int `json:"mixed_contents"`

	// LedgerTotal is the payload's current plant-wide in-loop total, negative
	// when the ledger is broken. The number UOPLost is meant to be read
	// against.
	LedgerTotal int `json:"ledger_total"`
	// Bins is how many distinct bins are involved in the drops.
	Bins int `json:"bins"`
	// FirstAt / LastAt bracket the drops in the window.
	FirstAt *time.Time `json:"first_at,omitempty"`
	LastAt  *time.Time `json:"last_at,omitempty"`
}

// NegativeExcursion is one bin's run below zero UOP in the ledger, from the
// delta that crossed to the next reading at or above zero
// (bins.NegativeExcursions).
type NegativeExcursion struct {
	BinID       int64  `json:"bin_id"`
	PayloadCode string `json:"payload_code"`
	Label       string `json:"label"`
	NodeName    string `json:"node_name"`
	// CrossedAt is the instant of the delta that took the bin below zero.
	CrossedAt time.Time `json:"crossed_at"`
	// BeforeUOP / AfterUOP bracket that delta. before >= 0 > after is what
	// makes it a crossing rather than a continuation.
	BeforeUOP int `json:"before_uop"`
	AfterUOP  int `json:"after_uop"`
	// Deepest is the most negative value reached before recovery.
	Deepest int `json:"deepest"`
	// RecoveredAt is when the bin next read >= 0. Zero means STILL NEGATIVE —
	// the exception-list case.
	RecoveredAt *time.Time `json:"recovered_at,omitempty"`
	// Op / Source / Actor / Metadata describe the delta that crossed. Metadata
	// carries the reason and sequence_id the applier writes.
	Op       string `json:"op"`
	Source   string `json:"source"`
	Actor    string `json:"actor"`
	Metadata string `json:"metadata"`
	// PrecededByRelease is the hypothesis flag. See NegativeExcursions.
	PrecededByRelease bool `json:"preceded_by_release"`
}

// OpenNegativeBin is a bin whose UOP stands below zero now
// (bins.OpenNegativeBins).
type OpenNegativeBin struct {
	BinID        int64  `json:"bin_id"`
	Label        string `json:"label"`
	PayloadCode  string `json:"payload_code"`
	NodeName     string `json:"node_name"`
	UOPRemaining int    `json:"uop_remaining"`
	// NegativeSince is when it last crossed zero, from the permanent
	// exceptions ledger (bin_uop_exception's negative_crossing rows). Nil when
	// the crossing predates that ledger.
	NegativeSince *time.Time `json:"negative_since,omitempty"`
	LastCountedAt *time.Time `json:"last_counted_at,omitempty"`
}

// CarrierBinding is one carrier and the binding Core believes about it: which
// payload, since when, and what the ledger reads against it. A binding starts
// when an epoch-bumping op (audit.EpochBumpOps) retires the previous one and
// runs to the next; its age is how long that belief has stood unrefreshed, a
// claim about Core's knowledge, not the shelf. An unknown is a nil pointer,
// not a zero: a bind older than the audit trail (BoundAt), no recorded
// capacity (UOPCapacity) and never counted (LastCountedAt) mean different
// things, and a carrier with no payload (PayloadCode "") has no binding.
type CarrierBinding struct {
	BinID int64  `json:"bin_id"`
	Label string `json:"label"`

	// PayloadCode is "" when the carrier holds no payload. That is NOT a missing
	// reading: an empty carrier has no binding, so it has no binding age, and it
	// is not a stale-binding candidate however long it has sat there.
	PayloadCode string `json:"payload_code"`
	NodeName    string `json:"node_name"`

	// UOPRemaining is the live ledger. Always a real measured number INCLUDING
	// ZERO and including negatives, which are deliberately never clamped — see
	// store/bins/ledger_integrity.go.
	UOPRemaining int `json:"uop_remaining"`

	// UOPCapacity is the bound payload's nominal units per carrier, nil when the
	// payload has none recorded (payloads.uop_capacity <= 0, which
	// BinService.RecordCount already guards against as un-countable). Without it
	// a negative cannot be sized in binloads at all, and the surface says so
	// rather than dividing by zero or by one.
	UOPCapacity *int `json:"uop_capacity,omitempty"`

	// BoundAt is when the current binding started — the newest EpochBumpOps row
	// for this carrier. Nil means the audit trail holds no boundary for it: the
	// bind predates retention, or the carrier has never been through one. NOT
	// "just now", and NOT "forever ago"; unknown.
	BoundAt *time.Time `json:"bound_at,omitempty"`

	// LastCountedAt is the last physical cycle count. Nil means never counted,
	// which is a measured fact about the carrier and not a read failure.
	LastCountedAt *time.Time `json:"last_counted_at,omitempty"`

	// AnomalyAt is the applier's visibility flag: this carrier has had deltas
	// refused or a payload rebound over inventory. Nil means no anomaly recorded.
	// It gates nothing (see uop/applier.go) and it is shown here as corroboration
	// only.
	AnomalyAt *time.Time `json:"anomaly_at,omitempty"`

	// BinTypeCode is the carrier's own type. Always present — bins.bin_type_id
	// is NOT NULL and references bin_types — so an empty string here is a read
	// fault, not an absence.
	BinTypeCode string `json:"bin_type_code"`

	// UndeclaredCarrierAt is the carrier rule's finding: this carrier holds a
	// payload payload_bin_types does not declare it may carry. Nil is the
	// ordinary state and a MEASURED one — the flag is recomputed at every
	// payload write on the bin and at every edit to the payload's rule, so nil
	// means "checked and fine", never "not checked".
	//
	// UNLIKE AnomalyAt, THIS ONE IS LOAD-BEARING: every sourcing reader refuses
	// the bin through helpers.BinSourceableSQL. It does not gate anything
	// ITSELF — the rule does — but a flagged carrier is stock that counts and
	// can never be fetched, which is why it has a surface at all.
	UndeclaredCarrierAt *time.Time `json:"undeclared_carrier_at,omitempty"`

	// DeclaredBinTypes names the carriers the bound payload IS declared for,
	// comma-separated, and is populated ONLY for a flagged carrier — it is the
	// content of the fix ("put it in one of these"), and reading it for every
	// unflagged carrier would be an aggregate per row for a column nothing
	// renders.
	DeclaredBinTypes string `json:"declared_bin_types,omitempty"`
}

// BindingAge returns how long the current binding has stood, and whether that is
// knowable at all.
//
// The bool is the whole point of the signature: a (0, false) that a caller can
// ignore would let "we have no boundary row for this carrier" render as a
// freshly-bound carrier, which is the reassuring reading and the wrong one.
func (b CarrierBinding) BindingAge(now time.Time) (time.Duration, bool) {
	if b.PayloadCode == "" || b.BoundAt == nil {
		return 0, false
	}
	d := now.Sub(*b.BoundAt)
	if d < 0 {
		// Clock skew between the audit writer and the reader. Clamp for
		// arithmetic; the caller says so in the title rather than the number
		// lying about the direction.
		d = 0
	}
	return d, true
}

// RecordAccuracy is the cycle-count record across the bins: how many were
// counted, how stale the counts are, and the corrections over a window
// (DB.InventoryRecordAccuracy).
type RecordAccuracy struct {
	// BinsWithCount / BinsNeverCounted split the population.
	BinsWithCount    int `json:"bins_with_count"`
	BinsNeverCounted int `json:"bins_never_counted"`
	// StaleBins is how many carry a count older than the caller's threshold.
	StaleBins int `json:"stale_bins"`
	// OldestCountDays is the age of the oldest count still in service.
	OldestCountDays int `json:"oldest_count_days"`
	// Corrections over the window, and the absolute size of the average one.
	// A large mean correction means the ledger and the shelf disagree by a lot
	// whenever anyone checks — which is the accuracy number, not the count.
	Corrections       int     `json:"corrections"`
	MeanAbsCorrection float64 `json:"mean_abs_correction"`
	LargestCorrection int     `json:"largest_correction"`
}

// Duration returns how long the bin stayed under zero, or the time since
// crossing when it never recovered.
func (e NegativeExcursion) Duration(now time.Time) time.Duration {
	if e.RecoveredAt != nil {
		return e.RecoveredAt.Sub(e.CrossedAt)
	}
	return now.Sub(e.CrossedAt)
}
