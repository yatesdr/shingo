package tripvectors

import (
	"strings"
	"testing"

	"shingo/protocol"
)

// TestTripOut_EveryWindow: the rule answers every row, a trip or a reason and
// never both, and every reason has words a person can read.
func TestTripOut_EveryWindow(t *testing.T) {
	t.Parallel()
	for _, r := range Rows {
		if to, none := r.Window.TripOut(r.Cart); to != r.To || none != r.None {
			t.Errorf("%s: to %q, none %q; want to %q, none %q", r.Name, to, none, r.To, r.None)
		}
		if (r.To == "") == (r.None == "") {
			t.Errorf("%s: a row says a trip or a reason, not both or neither", r.Name)
		}
	}
	for _, n := range []protocol.NoTrip{protocol.NoTripPulled, protocol.NoTripHome, protocol.NoTripEmpty,
		protocol.NoTripFull, protocol.NoTripBare, protocol.NoTripNoOutbound, protocol.NoTripNoPlace,
		protocol.NoTripItself, protocol.NoTripNoLoader, protocol.NoTripRobot} {
		if said := n.Say(Window); said == "" || strings.HasSuffix(said, "("+string(n)+")") {
			t.Errorf("%q has no words of its own: %q", n, said)
		}
	}
}
