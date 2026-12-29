package protocol

import "testing"

// TestCompareToFloor_EveryShapeAStampCanTake: every version shape the
// installers and the dev builds stamp, against a floor of v0.19.0 and against
// both floors. A release compares by number, not by text (v0.9.3 is below
// v0.19.0, which a string compare gets wrong); a build past a tag stands at
// that tag; -dirty changes nothing; what names no release is unknown, never
// below and never at or above. The v0.21.1 to v0.23.1 Edges, which write no
// station log, read below FloorEdge, and the release that raised it at or
// above.
func TestCompareToFloor_EveryShapeAStampCanTake(t *testing.T) {
	t.Parallel()
	for _, floor := range []string{FloorCore, FloorEdge} {
		if _, ok := parseRelease(floor); !ok {
			t.Fatalf("the floor %q names no release: every compare against it would read unknown", floor)
		}
	}
	const floor = "v0.19.0"
	for _, tc := range []struct {
		version, floor string
		want           FloorStanding
	}{
		{"v0.19.0", floor, FloorAtOrAbove},
		{"v0.18.0", floor, FloorBelow},
		{"v0.17.2", floor, FloorBelow},
		{"v0.19.1", floor, FloorAtOrAbove},
		{"v0.20.0", floor, FloorAtOrAbove},
		{"v0.9.3", floor, FloorBelow},
		{"v0.18.10", floor, FloorBelow},
		{"v1.0.0", floor, FloorAtOrAbove},
		{"v0.19.0-dirty", floor, FloorAtOrAbove},
		{"v0.18.0-dirty", floor, FloorBelow},
		{"v0.19.0-3-gabc1234", floor, FloorAtOrAbove},
		{"v0.18.0-941-g7c21ef3f", floor, FloorBelow},
		{"v0.19.0-3-gabc1234-dirty", floor, FloorAtOrAbove},
		{"v0.19.0", FloorCore, FloorAtOrAbove},
		{"v0.18.0", FloorCore, FloorBelow},
		{"v0.21.1", FloorEdge, FloorBelow},
		{"v0.22.0", FloorEdge, FloorBelow},
		{"v0.22.0-12-gabc1234", FloorEdge, FloorBelow},
		{"v0.23.0", FloorEdge, FloorBelow},
		{"v0.23.1", FloorEdge, FloorBelow},
		{"v0.23.1-14-gabc1234", FloorEdge, FloorBelow},
		{"v0.24.0", FloorEdge, FloorAtOrAbove},
		{"v0.24.0-1-gabc1234-dirty", FloorEdge, FloorAtOrAbove},
		{"dev", FloorEdge, FloorUnknown},
		{"", FloorEdge, FloorUnknown},
		{"unknown", FloorCore, FloorUnknown},
		{"7c21ef3f", FloorEdge, FloorUnknown},
		{"7c21ef3f-dirty", FloorEdge, FloorUnknown},
		{"0.19.0", FloorEdge, FloorUnknown},
		{"v0.19", FloorEdge, FloorUnknown},
		{"v0.19.0-rc1", FloorEdge, FloorUnknown},
		{"v00.19.0", FloorEdge, FloorUnknown},
		{"v0.19.0", "dev", FloorUnknown},
	} {
		if got := CompareToFloor(tc.version, tc.floor); got != tc.want {
			t.Errorf("CompareToFloor(%q, %q) = %d, want %d", tc.version, tc.floor, got, tc.want)
		}
	}
}
