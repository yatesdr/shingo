package engine

import (
	"testing"

	"shingo/protocol"

	"shingocore/store/orders"
)

// TestOrderIsTerminal_FailsClosed pins orderIsTerminal's fail-closed arm: a nil
// order and an unset status are not terminal, though protocol.IsTerminal("")
// is true. reapplyRefused skips its re-apply on a terminal order, so an order
// row that did not load must not read as finished.
func TestOrderIsTerminal_FailsClosed(t *testing.T) {
	// The premise, asserted rather than assumed: if this ever stops being true the
	// predicate below is redundant and this test says so instead of quietly passing.
	if !protocol.IsTerminal("") {
		t.Fatal("protocol.IsTerminal(\"\") is no longer true — the fail-closed arm's whole reason is " +
			"that an unset status reads as terminal; re-check both call sites before removing it")
	}

	cases := []struct {
		name  string
		order *orders.Order
		want  bool
	}{
		{"confirmed", &orders.Order{ID: 1, Status: protocol.StatusConfirmed}, true},
		{"failed", &orders.Order{ID: 1, Status: protocol.StatusFailed}, true},
		{"cancelled", &orders.Order{ID: 1, Status: protocol.StatusCancelled}, true},
		// `delivered` has an outgoing edge to confirmed. It is NOT terminal, and the
		// completion handler's first firing depends on that.
		{"delivered is not terminal", &orders.Order{ID: 1, Status: protocol.StatusDelivered}, false},
		{"in_transit", &orders.Order{ID: 1, Status: protocol.StatusInTransit}, false},
		{"UNSET status", &orders.Order{ID: 1}, false},
		{"nil order", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := orderIsTerminal(tc.order); got != tc.want {
				t.Errorf("orderIsTerminal = %v, want %v", got, tc.want)
			}
		})
	}
}
