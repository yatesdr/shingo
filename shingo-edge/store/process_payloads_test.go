package store_test

import (
	"slices"
	"testing"

	"shingo/shared/scenefixtures"
	"shingoedge/internal/testdb"
	"shingoedge/store/processes"
)

// TestProcessPayloads_ReplaceIsASetTo: ReplaceProcessPayloads sets the stored
// half of the part set to the list given, so a name taken out stops being a
// stored row.
func TestProcessPayloads_ReplaceIsASetTo(t *testing.T) {
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, scenefixtures.A(), "Press A1")

	if err := db.ReplaceProcessPayloads(seeded.ProcessID, []string{"PART-A", "PART-B"}); err != nil {
		t.Fatalf("ReplaceProcessPayloads: %v", err)
	}
	got, err := db.ListProcessPayloads(seeded.ProcessID)
	if err != nil {
		t.Fatalf("ListProcessPayloads: %v", err)
	}
	if len(got) != 2 || got[0] != "PART-A" || got[1] != "PART-B" {
		t.Fatalf("stored rows = %v, want [PART-A PART-B] in code order", got)
	}

	// A name taken out of the list stops being a stored row. This is the half
	// an engineer controls; the claimed half below is not theirs to remove.
	if err := db.ReplaceProcessPayloads(seeded.ProcessID, []string{"PART-B", "PART-C"}); err != nil {
		t.Fatalf("second ReplaceProcessPayloads: %v", err)
	}
	got, err = db.ListProcessPayloads(seeded.ProcessID)
	if err != nil {
		t.Fatalf("ListProcessPayloads: %v", err)
	}
	if len(got) != 2 || got[0] != "PART-B" || got[1] != "PART-C" {
		t.Fatalf("after replace rows = %v, want [PART-B PART-C]", got)
	}
}

// TestProcessPayloads_ReplaceDropsBlanksAndDuplicates: blanks and duplicates
// are not rows. The list arrives from a picker, and an empty chip would
// otherwise write a payload code of "" that every screen offers as a nameless
// part.
func TestProcessPayloads_ReplaceDropsBlanksAndDuplicates(t *testing.T) {
	db := testdb.Open(t)
	seeded := testdb.SeedPlant(t, db, scenefixtures.A(), "Press A1")

	if err := db.ReplaceProcessPayloads(seeded.ProcessID,
		[]string{" PART-A ", "", "PART-A", "PART-B", "   "}); err != nil {
		t.Fatalf("ReplaceProcessPayloads: %v", err)
	}
	got, err := db.ListProcessPayloads(seeded.ProcessID)
	if err != nil {
		t.Fatalf("ListProcessPayloads: %v", err)
	}
	if len(got) != 2 || got[0] != "PART-A" || got[1] != "PART-B" {
		t.Fatalf("rows = %v, want the two trimmed distinct names", got)
	}
}

// TestProcessPalette_UnionsStoredRowsWithClaimedPayloads: the palette is the
// stored rows unioned with what the process's live claims name, so a part
// nobody typed into the part set is still offered when a live claim runs it.
// A union, not a backfill: the stored half alone is writable, and a backfill
// would land rows an engineer has to adopt one at a time.
func TestProcessPalette_UnionsStoredRowsWithClaimedPayloads(t *testing.T) {
	db := testdb.Open(t)
	fx := scenefixtures.A()
	seeded := testdb.SeedPlant(t, db, fx, "Press A1")

	claims, err := processes.ListLiveClaimsByProcess(db.DB, seeded.ProcessID)
	if err != nil {
		t.Fatalf("ListLiveClaimsByProcess: %v", err)
	}
	claimed := ""
	for _, c := range claims {
		if c.PayloadCode != "" {
			claimed = c.PayloadCode
			break
		}
	}
	if claimed == "" {
		t.Fatal("the fixture seeded no claim with a payload; this test has nothing to union")
	}

	if err := db.ReplaceProcessPayloads(seeded.ProcessID, []string{"TYPED-ONLY"}); err != nil {
		t.Fatalf("ReplaceProcessPayloads: %v", err)
	}
	palette, err := db.ProcessPalette(seeded.ProcessID)
	if err != nil {
		t.Fatalf("ProcessPalette: %v", err)
	}
	has := func(code string) bool { return slices.Contains(palette, code) }
	if !has("TYPED-ONLY") {
		t.Errorf("palette %v does not carry the typed row", palette)
	}
	if !has(claimed) {
		t.Errorf("palette %v does not carry %q, which a live claim of this process runs — "+
			"a part the cell already makes has to stay offerable without anyone retyping it",
			palette, claimed)
	}
	// One entry per code, however many claims name it.
	seen := map[string]int{}
	for _, p := range palette {
		seen[p]++
	}
	for code, n := range seen {
		if n > 1 {
			t.Errorf("palette carries %q %d times; a union is a set", code, n)
		}
	}
}

// TestProcessPalette_ATypedRowIsOfferedWithNoClaimsAtAll: a new cell has no
// claims, so a palette derived from claims alone offers nothing for its first
// position; a typed row is offered. This is why the table exists.
func TestProcessPalette_ATypedRowIsOfferedWithNoClaimsAtAll(t *testing.T) {
	db := testdb.Open(t)
	processID, err := db.CreateProcess("NEW-CELL", "new", "", "", false)
	if err != nil {
		t.Fatalf("CreateProcess: %v", err)
	}
	if err := db.ReplaceProcessPayloads(processID, []string{"PART-NEW"}); err != nil {
		t.Fatalf("ReplaceProcessPayloads: %v", err)
	}
	palette, err := db.ProcessPalette(processID)
	if err != nil {
		t.Fatalf("ProcessPalette: %v", err)
	}
	if len(palette) != 1 || palette[0] != "PART-NEW" {
		t.Fatalf("palette = %v, want [PART-NEW] — a cell with no claims still has a part set", palette)
	}
}
