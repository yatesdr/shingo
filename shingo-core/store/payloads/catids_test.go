//go:build docker

package payloads_test

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/payloads"
)

// TestPayloadCATIDs pins the catalog's part-identity feed (PayloadCATIDs): a
// single-part payload yields its one cat id, a kit every part's, and a payload
// with no manifest is left out. The shared payload is why the DISTINCT stays
// although a payload's lines are unique by part: two different parts can carry
// one controls identity, a data error worth seeing rather than a schema
// violation, and the guard's set counts it once.
func TestPayloadCATIDs(t *testing.T) {
	t.Parallel()
	sdb := testdb.Open(t)
	db := sdb.DB

	single := &payloads.Payload{Code: "CID-SINGLE", UOPCapacity: 1}
	testutil.MustNoErr(t, payloads.Create(db, single), "create single")
	multi := &payloads.Payload{Code: "CID-MULTI", UOPCapacity: 1}
	testutil.MustNoErr(t, payloads.Create(db, multi), "create multi")
	shared := &payloads.Payload{Code: "CID-SHARED", UOPCapacity: 1}
	testutil.MustNoErr(t, payloads.Create(db, shared), "create shared")
	none := &payloads.Payload{Code: "CID-NONE", UOPCapacity: 1}
	testutil.MustNoErr(t, payloads.Create(db, none), "create none")

	// A line names a part; the part carries the cat id.
	line := func(pid int64, partNumber, catid string) {
		t.Helper()
		testutil.MustNoErr(t, payloads.CreateItem(db, &payloads.ManifestItem{
			PayloadID: pid, PartNumber: partNumber, PartsPerCycle: 1,
		}, catid), "create manifest item "+partNumber)
	}
	line(single.ID, "CID-P-A", "70000001")
	line(multi.ID, "CID-P-B", "70000001")
	line(multi.ID, "CID-P-C", "50029999")
	// Two DIFFERENT parts carrying one cat id — allowed by the schema (a
	// unique index there would turn a data error into a migration that will
	// not run) and collapsed by the DISTINCT.
	line(shared.ID, "CID-P-D", "70000011")
	line(shared.ID, "CID-P-E", "70000011")
	// none: no manifest rows at all

	catids, err := payloads.PayloadCATIDs(db)
	testutil.MustNoErr(t, err, "PayloadCATIDs")

	if catids[single.ID] != "70000001" {
		t.Errorf("single-part payload CATID = %q, want 70000001", catids[single.ID])
	}
	if got, want := catids[multi.ID], "50029999,70000001"; got != want {
		t.Errorf("kit CATIDs = %q, want %q — every part it holds, so the guard accepts any "+
			"of them", got, want)
	}
	if got, want := catids[shared.ID], "70000011"; got != want {
		t.Errorf("two parts sharing a cat id = %q, want %q once", got, want)
	}
	if v, ok := catids[none.ID]; ok {
		t.Errorf("no-manifest payload must be omitted, got %q", v)
	}
}

// TestPayloadCATIDs_ReadsAnUnrepointedLine: a manifest line with no part linked
// (a kit line nobody has typed its components for) carries its cat id in
// part_number, and the feed reads it there. Read from parts.catid alone, such a
// cell's derived set would be empty, and an empty set leaves the wrong-part
// guard inert with nothing in any log.
func TestPayloadCATIDs_ReadsAnUnrepointedLine(t *testing.T) {
	t.Parallel()
	sdb := testdb.Open(t)
	db := sdb.DB

	p := &payloads.Payload{Code: "CID-WINDOW", UOPCapacity: 1}
	testutil.MustNoErr(t, payloads.Create(db, p), "create payload")
	// A line holding a cat id, pointing at no part.
	if _, err := db.Exec(
		`INSERT INTO payload_manifest (payload_id, part_number, parts_per_cycle) VALUES ($1, '33142', 1)`,
		p.ID); err != nil {
		t.Fatalf("seed an un-re-pointed line: %v", err)
	}

	catids, err := payloads.PayloadCATIDs(db)
	testutil.MustNoErr(t, err, "PayloadCATIDs")
	if catids[p.ID] != "33142" {
		t.Errorf("derived cat id = %q, want 33142. A line with no part behind it still "+
			"carries the value the guard has always derived from; losing it disarms the "+
			"cell that runs this payload, silently.", catids[p.ID])
	}
}

// TestPayloadCATIDs_LinkedPartWithNoCATIDContributesNothing: a line whose part
// is linked but carries no cat id is "not configured", not "the part number":
// it is left out, and a payload with nothing else is omitted.
//
// Scar: at Springfield (SNF3) such a line was read as its part number. The
// Edge armed the wrong-part guard with a value the process could never report,
// refused every request on it, and flagged every changeover as a mismatch.
func TestPayloadCATIDs_LinkedPartWithNoCATIDContributesNothing(t *testing.T) {
	t.Parallel()
	sdb := testdb.Open(t)
	db := sdb.DB

	blank := &payloads.Payload{Code: "CID-BLANK", UOPCapacity: 1}
	testutil.MustNoErr(t, payloads.Create(db, blank), "create blank")
	mixed := &payloads.Payload{Code: "CID-MIXED", UOPCapacity: 1}
	testutil.MustNoErr(t, payloads.Create(db, mixed), "create mixed")
	line := func(pid int64, partNumber, catid string) {
		t.Helper()
		testutil.MustNoErr(t, payloads.CreateItem(db, &payloads.ManifestItem{
			PayloadID: pid, PartNumber: partNumber, PartsPerCycle: 1,
		}, catid), "create manifest item "+partNumber)
	}
	line(blank.ID, "SYN-PART95A.95", "")
	line(mixed.ID, "CID-P-F", "70000021")
	line(mixed.ID, "CID-P-G", "")

	catids, err := payloads.PayloadCATIDs(db)
	testutil.MustNoErr(t, err, "PayloadCATIDs")
	if v, ok := catids[blank.ID]; ok {
		t.Errorf("a payload whose only part has no cat id derived %q; want it omitted — its part "+
			"number is not a cat id, and as one it arms the guard against a value the process "+
			"can never report", v)
	}
	if got := catids[mixed.ID]; got != "70000021" {
		t.Errorf("kit with one configured part = %q, want 70000021 — the blank part adds nothing", got)
	}
}
