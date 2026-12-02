package protocol

import "testing"

// The order ladder: pending → (acquiring) → dispatched, queued the one resting
// place short of the fleet, and `sourcing` not a status an order can be in.

// TestTransitions_NothingEntersSourcing pins that no edge enters `sourcing`,
// that it is not terminal, and that its way out is queued's, so a row that
// still says it (an older Edge's before its boot snapshot, a history row) can
// move on.
func TestTransitions_NothingEntersSourcing(t *testing.T) {
	for _, from := range AllStatuses() {
		if IsValidTransition(from, StatusSourcing) {
			t.Errorf("%s → sourcing is an edge; nothing may enter sourcing", from)
		}
	}
	if IsTerminal(StatusSourcing) {
		t.Fatal("sourcing became terminal: a row still saying it would freeze (DESIGN-C1 §7 F4)")
	}
	for _, to := range AllStatuses() {
		if IsValidTransition(StatusSourcing, to) != IsValidTransition(StatusQueued, to) {
			t.Errorf("sourcing → %s is %v and queued → %s is %v; sourcing's way out is queued's",
				to, IsValidTransition(StatusSourcing, to), to, IsValidTransition(StatusQueued, to))
		}
	}
}

// TestTransitions_TheLadderEdges pins the ladder's edges by name: dispatched is
// the fleet's yes, so a refusal leaves an order where it rests and dispatched →
// queued is no edge; a resumed compound parent goes back to pending.
func TestTransitions_TheLadderEdges(t *testing.T) {
	for _, c := range []struct {
		from, to Status
		want     bool
		why      string
	}{
		{StatusPending, StatusDispatched, true, "every order's first hand (C1.1.2)"},
		{StatusPending, StatusQueued, true, "the park"},
		{StatusQueued, StatusDispatched, true, "a parked order's hand"},
		{StatusDispatched, StatusQueued, false, "dispatched is the fleet's yes; a refusal leaves the order where it rests"},
		{StatusReshuffling, StatusPending, true, "a resumed or dissolved parent goes back to the start (F2)"},
		{StatusReshuffling, StatusQueued, false, "a resumed parent is not waiting on anything (F2)"},
		{StatusPending, StatusSkipped, true, "the skip door: a move whose named bin has gone"},
		{StatusQueued, StatusSkipped, true, "the skip door"},
	} {
		if got := IsValidTransition(c.from, c.to); got != c.want {
			t.Errorf("%s → %s is %v, want %v: %s", c.from, c.to, got, c.want, c.why)
		}
	}
}
