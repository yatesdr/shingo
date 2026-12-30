package service

import (
	"testing"

	"shingo/protocol"
	"shingoedge/store"
)

// TestBinReturnLine: each notice's one line. A held line names no place: a
// held bin may be on a robot or set down at a node, and only Core's reason
// says which.
func TestBinReturnLine(t *testing.T) {
	t.Parallel()
	cases := []struct {
		r    store.BinReturn
		want string
	}{
		{store.BinReturn{BinLabel: "B1", State: protocol.BinReturnReturning, Destination: "SMN_001"}, "Bin B1 returning to SMN_001"},
		{store.BinReturn{BinLabel: "B1", State: protocol.BinReturnReturned, Destination: "SMN_001"}, "Bin B1 returned to SMN_001"},
		{store.BinReturn{BinLabel: "B1", State: protocol.BinReturnHeld, Reason: "on robot AMR-1; no empty slot"},
			"Bin B1 held: on robot AMR-1; no empty slot"},
		{store.BinReturn{BinLabel: "B1", State: protocol.BinReturnHeld, Reason: "set down at SYN-STG; no empty slot"},
			"Bin B1 held: set down at SYN-STG; no empty slot"},
		{store.BinReturn{BinLabel: "B1", State: protocol.BinReturnHeld}, "Bin B1 held"},
		{store.BinReturn{State: protocol.BinReturnReturned}, "Bin returned to storage"},
		{store.BinReturn{BinLabel: "B1", State: "bogus"}, ""},
	}
	for _, c := range cases {
		if got := BinReturnLine(c.r); got != c.want {
			t.Errorf("BinReturnLine(%+v) = %q, want %q", c.r, got, c.want)
		}
	}
}
