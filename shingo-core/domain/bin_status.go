package domain

import (
	"database/sql/driver"

	"shingo/protocol"
)

// BinStatus is the typed canonical bin status. Wraps string so it serializes
// natively over JSON / SQL while gaining compile-time distinction from raw
// strings and other enum-shaped string types (order Status, etc.).
//
// It has protocol.Status's Scanner/Valuer shape (protocol/status.go). There is
// no transition table: a status changes through its doors (BinService's
// ChangeStatus, Stage, Release and Retire).
type BinStatus string

// The canonical bin statuses, the only values the domain recognises. The
// column has no CHECK and BinService.ChangeStatus validates nothing, so an
// operator can set an off-spec state during incident recovery.
const (
	BinStatusAvailable   BinStatus = "available"
	BinStatusStaged      BinStatus = "staged"
	BinStatusFlagged     BinStatus = "flagged"
	BinStatusMaintenance BinStatus = "maintenance"
	BinStatusRetired     BinStatus = "retired"
)

// Sourceable reports whether a bin in this status may be taken for a pickup:
// available or staged. Staged is in because every arrival off a storage slot
// is staged (Engine.resolveNodeStaging) and loader and lineside slots source
// as concrete pickups. It is an allow-list: with no CHECK on the column, a
// value outside the enum is refused rather than sourceable by default. It is
// the one membership test under the sourcing predicates; a stricter reader
// composes on it (SourceableStatusSQL AND status <> 'staged'), and
// bins.SourceableStatusSQL is its SQL twin (PIN: TestSourceableStatus_GoSQLAgree).
func (s BinStatus) Sourceable() bool {
	switch s {
	case BinStatusAvailable, BinStatusStaged:
		return true
	}
	return false
}

// BlocksPickup is Sourceable's inverse, kept for the call sites that read better
// in the negative (binsource.RejectReason, binresolver.BinUnavailableReason).
func (s BinStatus) BlocksPickup() bool { return !s.Sourceable() }

// String satisfies fmt.Stringer.
func (s BinStatus) String() string { return string(s) }

// Scan implements sql.Scanner. Accepts string or []byte; NULL becomes the
// empty BinStatus. Does not validate against AllBinStatuses() — historical
// rows from retired statuses must still load.
func (s *BinStatus) Scan(v any) error {
	return protocol.ScanEnumNamed(s, v, "domain.BinStatus.Scan")
}

// Value implements driver.Valuer.
func (s BinStatus) Value() (driver.Value, error) {
	return protocol.ValueEnum(s)
}

// AllBinStatuses returns every canonical bin status defined in this
// module, used by table-driven tests that cover the enum exhaustively.
func AllBinStatuses() []BinStatus {
	return []BinStatus{
		BinStatusAvailable,
		BinStatusStaged,
		BinStatusFlagged,
		BinStatusMaintenance,
		BinStatusRetired,
	}
}
