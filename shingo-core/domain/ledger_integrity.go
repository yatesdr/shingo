// ledger_integrity.go — row shapes for the bins UOP ledger forensics.
//
// The queries live in store/bins/ledger_integrity.go, which explains what each
// answers and why negatives are deliberately not clamped away. The types are
// here so www handlers can name them without importing the store.

package domain

import "time"

// CarrierBinding is one carrier and the binding Core believes about it: which
// payload, since when, and what the ledger reads against it. A binding starts
// when a boundary op (audit.EpochBumpOps: a write that bumps the generation, a
// lift off a seat, which bumps none, or a claim at a log row) retires the
// previous one and runs to the next; its age is how long that belief has stood unrefreshed, a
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

	// AnomalyAt is a visibility flag: this carrier had deltas refused (the
	// deleted delta applier), a payload rebound over inventory, or a stranded
	// lift. Nil means no anomaly recorded. It gates nothing and it is shown here
	// as corroboration only.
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
