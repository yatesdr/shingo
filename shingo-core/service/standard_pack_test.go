package service

import (
	"errors"
	"strings"
	"testing"

	"shingocore/store/payloads"
)

// TestStandardPackUOP pins the standard-pack rule every template load reads,
// with no Postgres: no declaration is the pack; a declared 0 is an empty bin;
// a declared count above the pack is kept; a declared negative is refused.
//
// Scar: an int-zero sentinel once meant "the pack", so a declared 0 could not
// be said, and hand-labelled empties at Hopkinsville carried phantom
// full-capacity counts that had to be chased down with cycle counts.
func TestStandardPackUOP(t *testing.T) {
	t.Parallel()
	n := func(v int) *int { return &v }
	for _, c := range []struct {
		name     string
		declared *int
		want     int
	}{
		{"undeclared is the pack", nil, 800},
		{"0 is empty", n(0), 0},
		{"a partial is kept", n(404), 404},
		{"above the pack is kept", n(803), 803},
	} {
		got, err := standardPackUOP(800, c.declared)
		if err != nil || got != c.want {
			t.Errorf("%s: standardPackUOP(800) = %d, %v; want %d", c.name, got, err, c.want)
		}
	}
	if got, err := standardPackUOP(800, n(-5)); !errors.Is(err, ErrNegativeCount) {
		t.Errorf("a declared -5 = %d, %v; want ErrNegativeCount", got, err)
	}
}

// TestValidateManifestLines pins that a manifest line with no part number, or
// a per-cycle ratio below 1, is refused with every offender named, and that a
// line with both passes. Pure (no Postgres).
//
// Scar: four manifest lines reached Springfield with a ratio of 0, each a
// field left blank (an omitted JSON key, an empty box, an empty cell), and
// were corrected by hand at the plant.
func TestValidateManifestLines(t *testing.T) {
	t.Parallel()
	err := ValidateManifestLines([]payloads.Line{
		{PartNumber: "P-OK", PartsPerCycle: 1},
		{PartNumber: "P-ZERO", PartsPerCycle: 0},
		{PartNumber: " ", PartsPerCycle: 2},
	})
	if !errors.Is(err, ErrManifestLine) || err == nil ||
		!strings.Contains(err.Error(), "P-ZERO (0)") || !strings.Contains(err.Error(), "line 3 names no part") {
		t.Fatalf("ValidateManifestLines = %v; want ErrManifestLine naming P-ZERO (0) and line 3", err)
	}
	if err := ValidateManifestLines([]payloads.Line{{PartNumber: "P-OK", PartsPerCycle: 3}}); err != nil {
		t.Errorf("a line with a part and a ratio of 3 = %v; want nil", err)
	}
}

// Pure: the payloads above a ratio of 1, by code. A part alone at 8 is 8; a
// part at 1, a kit (several lines, its ratio 1) and a payload with no line are
// absent, so pages at ratio 1 carry an empty map.
func TestUOPRatiosOf(t *testing.T) {
	t.Parallel()
	ps := []*payloads.Payload{{ID: 1, Code: "P-8"}, {ID: 2, Code: "P-1"}, {ID: 3, Code: "KIT"}, {ID: 4, Code: "BARE"}}
	lines := map[int64][]*payloads.ManifestItem{
		1: {{PartNumber: "P-8", PartsPerCycle: 8}},
		2: {{PartNumber: "P-1", PartsPerCycle: 1}},
		3: {{PartNumber: "K-A", PartsPerCycle: 1}, {PartNumber: "K-C", PartsPerCycle: 2}},
	}
	got := uopRatiosOf(ps, lines)
	if len(got) != 1 || got["P-8"] != 8 {
		t.Errorf("uopRatiosOf = %v, want only P-8 at 8", got)
	}
}
