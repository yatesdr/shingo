package windoworder

import (
	"sort"
	"testing"
)

// TestOperatorArrangementWins: the ordinal decides before the name.
//
// Scar: the Edge once sorted a loader's windows by name, with no ordinal on
// the wire or in its cache, so an operator's dragged arrangement was accepted,
// stored, sent and thrown away.
func TestOperatorArrangementWins(t *testing.T) {
	got := sorted([]Window{
		{Ordinal: 2, Name: "W-A"},
		{Ordinal: 0, Name: "W-Z"},
		{Ordinal: 1, Name: "W-M"},
	})
	want := []string{"W-Z", "W-M", "W-A"}
	assertOrder(t, got, want,
		"the operator dragged these into this order and the system accepted, stored, "+
			"and transmitted the arrangement; sorting by name here is what threw it away")
}

func TestFallsBackToNameWhenNothingWasArranged(t *testing.T) {
	// Every ordinal zero is what a Core that predates the field sends, and it
	// is also a loader nobody has ever dragged. Both mean "no arrangement".
	got := sorted([]Window{
		{Name: "W-Z"}, {Name: "W-A"}, {Name: "W-M"},
	})
	assertOrder(t, got, []string{"W-A", "W-M", "W-Z"},
		"with no arrangement to honour the order has to come from somewhere stable")
}

func TestTenWindowsDoNotReorderThemselves(t *testing.T) {
	// Plain text order matches W1, W2, W3 until the loader reaches ten, then
	// puts W10 before W2 and moves the funnel target with nobody touching it.
	got := sorted([]Window{
		{Name: "W10"}, {Name: "W2"}, {Name: "W1"}, {Name: "W20"}, {Name: "W3"},
	})
	assertOrder(t, got, []string{"W1", "W2", "W3", "W10", "W20"},
		"a digit run inside a name has to compare as a number")
}

func TestZeroPaddedPlantNamesSortNaturally(t *testing.T) {
	// Zero-padded names, SMN_001 or PLN_01.
	got := sorted([]Window{
		{Name: "SMN_004"}, {Name: "SMN_001"}, {Name: "SMN_010"}, {Name: "SMN_002"},
	})
	assertOrder(t, got, []string{"SMN_001", "SMN_002", "SMN_004", "SMN_010"},
		"leading zeros must not change a number's value")
}

// TestOrderIsAStrictWeakOrdering asserts what the comparator guarantees and
// sort.SliceStable needs: nothing sorts before itself, and no two things sort
// before each other.
//
// Scar: this check was once called TestOrderIsTotal, green on SMN_03/SMN_3,
// the pair that breaks totality: a comparator does that by returning false
// both ways, exactly where `ab && ba` is false.
func TestOrderIsAStrictWeakOrdering(t *testing.T) {
	pairs := [][2]Window{
		{{Name: "SMN_03"}, {Name: "SMN_3"}},
		{{Ordinal: 1, Name: "A"}, {Ordinal: 1, Name: "A"}},
		{{Name: "W1"}, {Name: "W1X"}},
		{{Name: "W2"}, {Name: "W10"}},
		{{Name: ""}, {Name: "W1"}},
	}
	for _, p := range pairs {
		ab, ba := Less(p[0], p[1]), Less(p[1], p[0])
		if ab && ba {
			t.Errorf("%q and %q each sort before the other — sort.SliceStable's contract is "+
				"broken and the arrangement is undefined", p[0].Name, p[1].Name)
		}
		if p[0] == p[1] && (ab || ba) {
			t.Errorf("%q sorts before itself", p[0].Name)
		}
	}
}

// TestLeadingZeroNamesCompareEqual pins the gap the package doc describes:
// these distinct names compare equal, so a stable sort keeps their input
// order, which Core and the Edge build differently. A plain-text tiebreak is
// the fix that turns it red; it moves delivery at any plant holding such a
// pair, so it should ship as a behaviour change, with this test asserting the
// new order.
func TestLeadingZeroNamesCompareEqual(t *testing.T) {
	pairs := [][2]string{
		{"SMN_03", "SMN_3"},
		{"W02", "W2"},
		{"W007", "W7"},
	}
	for _, p := range pairs {
		ab, ba := LessName(p[0], p[1]), LessName(p[1], p[0])
		if ab || ba {
			t.Errorf("LessName(%q,%q)=%v and LessName(%q,%q)=%v — these used to compare equal; "+
				"if that was fixed deliberately, see this test's doc comment before trusting it",
				p[0], p[1], ab, p[1], p[0], ba)
		}
	}
}

func sorted(ws []Window) []Window {
	out := append([]Window(nil), ws...)
	sort.SliceStable(out, func(i, j int) bool { return Less(out[i], out[j]) })
	return out
}

func assertOrder(t *testing.T, got []Window, want []string, why string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d windows, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Name != want[i] {
			names := make([]string, len(got))
			for k, w := range got {
				names[k] = w.Name
			}
			t.Fatalf("order = %v, want %v — %s", names, want, why)
		}
	}
}
