package domain

import (
	"testing"

	"shingo/shared/carriervectors"
)

// TestBinTypeRule_PermitsATote: whether a tote carrier may hold the part. The
// zero rule (no rows) permits every type, tote carriers among them; a rule with
// rows permits one only where a type it names is a tote carrier; a part
// described as carryable by nothing permits none.
func TestBinTypeRule_PermitsATote(t *testing.T) {
	t.Parallel()
	const tote, knockdown = 1, 2
	for _, c := range []struct {
		name string
		rule BinTypeRule
		want bool
	}{
		{"no rows", NewBinTypeRule(nil, nil), true},
		{"names a tote carrier", NewBinTypeRule([]int64{knockdown, tote}, []int64{tote}), true},
		{"names no tote carrier", NewBinTypeRule([]int64{knockdown}, nil), false},
		{"a tote id the rule does not name", NewBinTypeRule([]int64{knockdown}, []int64{tote}), false},
		{"carryable by nothing", NewBinTypeRule([]int64{}, nil), false},
	} {
		if got := c.rule.PermitsATote(); got != c.want {
			t.Errorf("%s: PermitsATote = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestCarrierVectors_CoresFenceAgrees runs the carrier rule's shared cases
// (shared/carriervectors, which the Edge's rule runs too) through Core's fence
// as a door builds it: each code a bin-type id, the part's list through
// NewBinTypeRule, the bin's type through Permits.
func TestCarrierVectors_CoresFenceAgrees(t *testing.T) {
	t.Parallel()
	cases, err := carriervectors.Cases()
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	idOf := func(code string) int64 {
		if _, ok := ids[code]; !ok {
			ids[code] = int64(len(ids) + 1)
		}
		return ids[code]
	}
	for _, c := range cases {
		var allowed []int64
		if c.Carriers != nil {
			allowed = []int64{}
		}
		for _, code := range c.Carriers {
			allowed = append(allowed, idOf(code))
		}
		if got := NewBinTypeRule(allowed, nil).Permits(idOf(c.Carrier)); got != c.Rides {
			t.Errorf("%s: carriers %v, a bin of %s: Permits = %v, want %v (%s)", c.Name, c.Carriers, c.Carrier, got, c.Rides, c.Why)
		}
	}
}
