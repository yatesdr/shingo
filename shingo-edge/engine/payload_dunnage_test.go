package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/shared/carriervectors"
)

// Core's carrier rule, asked over the catalog: a part's listed carriers only;
// any carrier for a part with none listed; no judgement without a catalog or
// without the bin's carrier.
func TestPartPermitsCarrier(t *testing.T) {
	t.Parallel()
	catalog := []protocol.PayloadBinTypeInfo{
		{PayloadCode: "P-ONE", BinTypeCode: "TYPE-A"},
		{PayloadCode: "P-TWO", BinTypeCode: "TYPE-A"},
		{PayloadCode: "P-TWO", BinTypeCode: "TYPE-B"},
	}
	for _, c := range []struct {
		name          string
		catalog       []protocol.PayloadBinTypeInfo
		part, carrier string
		want          bool
	}{
		{"a part's own carrier", catalog, "P-ONE", "TYPE-A", true},
		{"a carrier the part does not ride", catalog, "P-ONE", "TYPE-B", false},
		{"a part with two carriers, the second", catalog, "P-TWO", "TYPE-B", true},
		{"a part with none listed rides anything", catalog, "P-NONE", "TYPE-B", true},
		{"no catalog yet: no judgement", nil, "P-ONE", "TYPE-B", true},
		{"a bin whose carrier was not named: no judgement", catalog, "P-ONE", "", true},
	} {
		if got := partPermitsCarrier(c.catalog, c.part, c.carrier); got != c.want {
			t.Errorf("%s: partPermitsCarrier(%s, %s) = %v, want %v", c.name, c.part, c.carrier, got, c.want)
		}
	}
}

// TestCarrierVectors_TheEdgesRuleAgrees runs the carrier rule's shared cases
// (shared/carriervectors, which Core's fence runs too) through the Edge's rule
// as the planner and the keeper ask it: the part's carriers as catalog rows,
// beside another part's rows it must not read. The catalog cannot list a part
// as carryable by nothing (it has no row, and reads as a part with none), so
// such a case is counted out.
func TestCarrierVectors_TheEdgesRuleAgrees(t *testing.T) {
	t.Parallel()
	cases, err := carriervectors.Cases()
	if err != nil {
		t.Fatal(err)
	}
	ran := 0
	for _, c := range cases {
		if c.Carriers != nil && len(c.Carriers) == 0 {
			continue
		}
		catalog := []protocol.PayloadBinTypeInfo{{PayloadCode: "P-OTHER", BinTypeCode: c.Carrier}}
		for _, code := range c.Carriers {
			catalog = append(catalog, protocol.PayloadBinTypeInfo{PayloadCode: "P-CASE", BinTypeCode: code})
		}
		if got := partPermitsCarrier(catalog, "P-CASE", c.Carrier); got != c.Rides {
			t.Errorf("%s: carriers %v, a bin of %s: partPermitsCarrier = %v, want %v (%s)", c.Name, c.Carriers, c.Carrier, got, c.Rides, c.Why)
		}
		ran++
	}
	if ran == 0 {
		t.Fatalf("none of %d cases ran: every one was counted out", len(cases))
	}
}
