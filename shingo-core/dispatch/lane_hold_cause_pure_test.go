package dispatch

import (
	"errors"
	"testing"

	"shingocore/store/reservations"
)

// digRow is a foreign excavation's mouth row: dig mode, tagged as an
// excavation, since a demand's source hold is dig mode too and the classifier
// reads reserved_by to tell the two apart. The source-lock half of the table
// is lane_hold_kind_test.go's.
func digRow(orderID int64) reservations.MouthHold {
	return reservations.MouthHold{
		OrderID:    orderID,
		Mode:       reservations.ModeDig,
		ReservedBy: reservations.ByExcavation,
	}
}

func inboundRow(orderID int64) reservations.MouthHold {
	return reservations.MouthHold{OrderID: orderID, Mode: reservations.ModeInbound}
}

// TestClassifyLaneHoldCause_UnreadableLaneIsNotTraffic: a lane whose mouth-row
// read failed is reported unreadable, not lane-held-traffic: a dig stall and a
// traffic stall are investigated differently, and a wrong tag reads as data.
// The classifier takes the reads directly because one lane's SELECT cannot be
// made to fail in a shared test database; the gathering loop is not covered.
//
// MUTATION: skip an unreadable read (`if r.err != nil { continue }`, no
// `unreadable` flag); this test fires with lane-held-traffic.
func TestClassifyLaneHoldCause_UnreadableLaneIsNotTraffic(t *testing.T) {
	t.Parallel()
	const self = 7
	boom := errors.New("mouth rows unreadable")

	got := classifyLaneHoldCause(self, []laneHoldRead{{err: boom}})
	if got != CauseLaneHeldUnreadable {
		t.Errorf("cause = %q, want %q — the lane was never read, so a dig cannot be ruled out, and "+
			"reporting routine traffic contention states a fact nobody established", got, CauseLaneHeldUnreadable)
	}

	// One lane readable and dig-free, another unreadable: still not traffic,
	// since the order is contended on both.
	got = classifyLaneHoldCause(self, []laneHoldRead{
		{rows: []reservations.MouthHold{inboundRow(99)}},
		{err: boom},
	})
	if got != CauseLaneHeldUnreadable {
		t.Errorf("cause = %q with one lane unread, want %q", got, CauseLaneHeldUnreadable)
	}
}

// TestClassifyLaneHoldCause_DefiniteAnswersAreUnchanged: every arm with a
// definite answer keeps it, and a dig seen beats a lane not seen (reporting
// unreadable there would discard an answer in hand).
//
// MUTATION: move the unreadable check above the row scan; the
// dig-plus-unreadable arm fires and the first two stay green.
func TestClassifyLaneHoldCause_DefiniteAnswersAreUnchanged(t *testing.T) {
	t.Parallel()
	const self = 7

	if got := classifyLaneHoldCause(self, []laneHoldRead{
		{rows: []reservations.MouthHold{digRow(42)}},
	}); got != CauseLaneHeldDig {
		t.Errorf("someone else's dig: cause = %q, want %q", got, CauseLaneHeldDig)
	}

	if got := classifyLaneHoldCause(self, []laneHoldRead{
		{rows: []reservations.MouthHold{inboundRow(42)}},
	}); got != CauseLaneHeldTraffic {
		t.Errorf("a different-mode holder: cause = %q, want %q", got, CauseLaneHeldTraffic)
	}

	// The order's OWN dig row is not a conflict with itself.
	if got := classifyLaneHoldCause(self, []laneHoldRead{
		{rows: []reservations.MouthHold{digRow(self)}},
	}); got != CauseLaneHeldTraffic {
		t.Errorf("own dig row: cause = %q, want %q — an order is never held by itself", got, CauseLaneHeldTraffic)
	}

	// Precedence in either order: a version with only the dig-first arm passed
	// a mutation that returned unreadable at the first error, since the loop hit
	// the dig first.
	for _, tc := range []struct {
		name  string
		reads []laneHoldRead
	}{
		{"dig read first", []laneHoldRead{
			{rows: []reservations.MouthHold{digRow(42)}},
			{err: errors.New("unreadable")},
		}},
		{"unreadable first", []laneHoldRead{
			{err: errors.New("unreadable")},
			{rows: []reservations.MouthHold{digRow(42)}},
		}},
	} {
		if got := classifyLaneHoldCause(self, tc.reads); got != CauseLaneHeldDig {
			t.Errorf("%s: cause = %q, want %q — reporting ignorance here would throw away an "+
				"answer we have, and the verdict must not depend on which lane was read first",
				tc.name, got, CauseLaneHeldDig)
		}
	}
}
