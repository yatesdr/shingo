package messaging

import (
	"testing"

	"shingo/protocol"
)

// TestIsProductionReason pins which bin_uop_delta reasons HandleBinUOPDelta's
// debug line counts as production: produce_tick (a part is made) and
// consume_tick and ab_fallthrough (a sub drawn down as it goes into a
// downstream assembly). Corrections and operator releases are not.
func TestIsProductionReason(t *testing.T) {
	cases := []struct {
		reason protocol.BinUOPDeltaReason
		want   bool
	}{
		{protocol.ReasonProduceTick, true},
		{protocol.ReasonConsumeTick, true},
		{protocol.ReasonABFallthrough, true},
		{protocol.ReasonCaptureReduction, false}, // operator pull-to-lineside on release
		{protocol.ReasonOperatorCorrection, false},
		{protocol.BinUOPDeltaReason("unknown_future_reason"), false},
		{protocol.BinUOPDeltaReason(""), false},
	}
	for _, c := range cases {
		if got := isProductionReason(c.reason); got != c.want {
			t.Errorf("isProductionReason(%q) = %v, want %v", c.reason, got, c.want)
		}
	}
}
