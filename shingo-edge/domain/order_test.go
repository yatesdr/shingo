package domain

import (
	"testing"

	"shingo/protocol"
)

// TestOrder_AwaitsCore: an order is waiting for Core to take it while no word
// of Core's has reached the row and it reads what the Edge gave it. Every
// status is asked, so a new one is decided here.
func TestOrder_AwaitsCore(t *testing.T) {
	t.Parallel()
	ours := map[protocol.Status]bool{protocol.StatusPending: true, protocol.StatusSubmitted: true}
	for _, s := range protocol.AllStatuses() {
		if got := (&Order{Status: s, AuthoredBy: "edge"}).AwaitsCore(); got != ours[s] {
			t.Errorf("an order this Edge sent, at %s: AwaitsCore = %v, want %v", s, got, ours[s])
		}
		if (&Order{Status: s, AuthoredBy: "edge", CoreVersion: 1}).AwaitsCore() {
			t.Errorf("an order at %s with Core's versioned word on it still waits for Core", s)
		}
		if (&Order{Status: s, AuthoredBy: "core"}).AwaitsCore() {
			t.Errorf("an order Core made, at %s, waits for Core", s)
		}
	}
}
