package bins_test

import (
	"strings"
	"testing"
)

// fifoOrder returns the normalised ORDER BY of a finder's query body.
func fifoOrder(t *testing.T, file, fn string) string {
	t.Helper()
	body := readBody(t, file, fn)
	_, order, found := strings.Cut(body, "ORDER BY")
	if !found {
		t.Fatalf("%s has no ORDER BY; re-derive this test", fn)
	}
	order, _, _ = strings.Cut(order, "LIMIT")
	if i := strings.Index(order, "--"); i >= 0 {
		order = order[:i]
	}
	return strings.Join(strings.Fields(order), " ")
}

// TestB1_FIFOTieBreaksByID pins the plant-wide FIFO finder's order: load time,
// then bin id, so two bins loaded in the same instant (the seeder stamps
// loaded_at to the second, as a burst of arrivals does) are not chosen in
// whatever order Postgres returns them. It reads the query, not a run: with two
// SHIM bins at one loaded_at and the chosen row rewritten to move its heap
// position, the lower id won five runs in five with or without the tie-break.
//
// Scar: LIMIT 1 over that tie was no decision, and the planner golden flaked on
// exactly this.
func TestB1_FIFOTieBreaksByID(t *testing.T) {
	if got, want := fifoOrder(t, "bin_manifest.go", "func FindSourceFIFO("),
		"COALESCE(b.loaded_at, b.created_at) ASC, b.id ASC"; got != want {
		t.Fatalf("FindSourceFIFO orders by %q, want %q: a load-time tie must be broken by a unique key", got, want)
	}
}

// TestB1_BuriedFIFOTieBreaksByID is the same rule for the dig reader the picker
// reaches through the group resolver (binresolver.checkOldestBuried, then
// store.DB.FindOldestBuriedBin): which buried bin a strict-FIFO retrieve digs for.
func TestB1_BuriedFIFOTieBreaksByID(t *testing.T) {
	if got, want := fifoOrder(t, "../lane_queries.go", "func (db *DB) FindOldestBuriedBin("),
		"COALESCE(b.loaded_at, b.created_at) ASC, b.id ASC"; got != want {
		t.Fatalf("FindOldestBuriedBin orders by %q, want %q: a load-time tie must be broken by a unique key", got, want)
	}
}
