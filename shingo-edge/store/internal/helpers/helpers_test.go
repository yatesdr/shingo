package helpers

import (
	"database/sql"
	"testing"
	"time"
)

// TestScanTimeAcceptsBothLayouts pins that ScanTime reads both TimeLayout and
// RFC3339Nano, the layout several columns are written in on purpose
// (demand_origins_open.opened_at, supply_refusals,
// style_node_claims.below_reorder_since).
//
// Scar: below_reorder_since is read by scanNodeClaim, a generic helper; the
// parse failed, the zero time came back, and every claim reported its falling
// edge unset. evaluateCellLevel re-stamped it on every tick, and the rising
// edge did not clear a flag it could not see, so cell episodes could not close.
func TestScanTimeAcceptsBothLayouts(t *testing.T) {
	want := time.Date(2026, 9, 1, 13, 44, 21, 0, time.UTC)

	if got := ScanTime("2026-09-01 13:44:21"); !got.Equal(want) {
		t.Errorf("canonical layout: got %v, want %v", got, want)
	}
	if got := ScanTime("2026-09-01T13:44:21Z"); !got.Equal(want) {
		t.Errorf("RFC3339: got %v, want %v — this is the layout below_reorder_since is written in", got, want)
	}

	// Sub-second precision survives; the falling edge is written with it.
	nano := time.Date(2026, 9, 1, 13, 44, 21, 793864200, time.UTC)
	if got := ScanTime(nano.Format(time.RFC3339Nano)); !got.Equal(nano) {
		t.Errorf("RFC3339Nano: got %v, want %v", got, nano)
	}

	// Unparseable still yields the zero time rather than an error — the
	// documented contract every existing caller is written against.
	if got := ScanTime("not a time"); !got.IsZero() {
		t.Errorf("garbage: got %v, want the zero time", got)
	}
}

func TestScanTimePtrAcceptsBothLayouts(t *testing.T) {
	want := time.Date(2026, 9, 1, 13, 44, 21, 0, time.UTC)

	for _, s := range []string{"2026-09-01 13:44:21", "2026-09-01T13:44:21Z"} {
		got := ScanTimePtr(sql.NullString{String: s, Valid: true})
		if got == nil || !got.Equal(want) {
			t.Errorf("ScanTimePtr(%q) = %v, want %v", s, got, want)
		}
	}
	if got := ScanTimePtr(sql.NullString{}); got != nil {
		t.Errorf("NULL: got %v, want nil", got)
	}
	if got := ScanTimePtr(sql.NullString{String: "not a time", Valid: true}); got != nil {
		t.Errorf("garbage: got %v, want nil", got)
	}
}
