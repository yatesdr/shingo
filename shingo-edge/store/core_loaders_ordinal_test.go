package store

import (
	"testing"

	"shingo/protocol"
)

// TestCachedWindowsComeBackInTheOperatorArrangement pins the last two hops of
// the operator's window arrangement (admin screen, wire, cache column, read):
// the cache stores each window's ordinal and the read returns that order.
//
// Scar: the wire once had no ordinal field and the cache no column, so the read
// sorted by name and an arrangement was accepted, stored, sent and thrown away.
func TestCachedWindowsComeBackInTheOperatorArrangement(t *testing.T) {
	db := testDB(t)

	if err := db.ReplaceCoreLoaders([]protocol.LoaderInfo{{
		LoaderKey: "loader:1", Role: "produce", Name: "L1",
		Layout: "shared_window", Replenishment: "threshold",
		Positions: []protocol.LoaderPosition{
			{CoreNodeName: "W-A", Ordinal: 3},
			{CoreNodeName: "W-Z", Ordinal: 1},
			{CoreNodeName: "W-M", Ordinal: 2},
		},
	}}); err != nil {
		t.Fatalf("write the cache: %v", err)
	}

	l, err := db.GetCoreLoader("loader:1")
	if err != nil || l == nil {
		t.Fatalf("read the cache: %v", err)
	}
	assertWindows(t, l.Positions, []string{"W-Z", "W-M", "W-A"},
		"the operator dragged the windows into this order and every layer above here "+
			"treats the first one as the funnel target and fills the rest in sequence")
}

// TestCachedWindowsFallBackToNaturalNameOrder pins the number-aware name order
// (W2 before W10) when no window carries an ordinal.
func TestCachedWindowsFallBackToNaturalNameOrder(t *testing.T) {
	db := testDB(t)

	// No ordinals: nothing was ever dragged, and it is also exactly what a Core
	// that predates the field sends. The two cases are indistinguishable here and
	// must behave identically — this is the mixed-version story.
	if err := db.ReplaceCoreLoaders([]protocol.LoaderInfo{{
		LoaderKey: "loader:2", Role: "produce", Name: "L2",
		Layout: "shared_window", Replenishment: "threshold",
		Positions: []protocol.LoaderPosition{
			{CoreNodeName: "W10"},
			{CoreNodeName: "W2"},
			{CoreNodeName: "W1"},
		},
	}}); err != nil {
		t.Fatalf("write the cache: %v", err)
	}

	l, err := db.GetCoreLoader("loader:2")
	if err != nil || l == nil {
		t.Fatalf("read the cache: %v", err)
	}
	assertWindows(t, l.Positions, []string{"W1", "W2", "W10"},
		"with nothing arranged the order comes from the names, and it has to be "+
			"number-aware — a plant naming windows W1..W9 sees nothing wrong until it "+
			"adds a tenth, at which point plain text puts W10 second and the funnel "+
			"target moves with nobody having touched anything")
}

func assertWindows(t *testing.T, got []CoreLoaderPosition, want []string, why string) {
	t.Helper()
	names := make([]string, len(got))
	for i, p := range got {
		names[i] = p.PositionNode
	}
	if len(names) != len(want) {
		t.Fatalf("windows = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("windows = %v, want %v — %s", names, want, why)
		}
	}
}

// TestTheSyncCachesNoFactTheEdgeDoesNotRead writes a loader through the sync and
// reads back its two windows and one payload. The loader wire (protocol.LoaderInfo)
// carries no config generation, position kind or carrier mix, and the cache has
// no column for them (TestBaselineIsCurrent holds the schema).
func TestTheSyncCachesNoFactTheEdgeDoesNotRead(t *testing.T) {
	db := testDB(t)

	if err := db.ReplaceCoreLoaders([]protocol.LoaderInfo{{
		LoaderKey: "loader:9", Role: "produce", Name: "MIX",
		Layout: "shared_window", Replenishment: "operator",
		Positions: []protocol.LoaderPosition{
			{CoreNodeName: "W1", Ordinal: 0},
			{CoreNodeName: "W2", Ordinal: 1},
		},
		Payloads: []protocol.LoaderPayloadInfo{{PayloadCode: "PART-A"}},
	}}); err != nil {
		t.Fatalf("write the cache: %v", err)
	}

	l, err := db.GetCoreLoader("loader:9")
	if err != nil || l == nil || len(l.Positions) != 2 || len(l.Payloads) != 1 {
		t.Fatalf("read the cache = %+v, %v; want the loader with its two windows and one payload", l, err)
	}
}
