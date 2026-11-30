// catid_pin_test.go: the manual expected_catid pin survives a catalog sync.
package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// TestExpectedCATIDPin_SurvivesACatalogSync: a pin is permanent human intent.
// When a style carries one it is the set, it wins over the value derived from
// the style's produce payloads, and a person, not a sync, removes it: a sync
// leaves even a pin identical to the derived value.
//
// Scar: a sweep after every catalog sync deleted any pin that agreed with the
// derived value (ClearRedundantExpectedCATIDs), so when the derived value
// changed or emptied the style had no pin either: a person's answer emptied
// itself on a timer, and the answers moved to the BOM.
func TestExpectedCATIDPin_SurvivesACatalogSync(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, styleA, _ := seedProduceNode(t, db, "two_robot") // produce claim WIDGET-A
	eng := testEngine(t, db)

	putCatalog(t, db, 1, "WIDGET-A", "70000001")
	putCatalog(t, db, 2, "PIA15", "70000011")

	// A pin identical to the derived value.
	testutil.MustNoErr(t, db.SetStyleExpectedCATID(styleA, "70000001"), "pin, matching the derived value")

	// And one that never was: a pin that disagrees.
	styleDiff, err := db.CreateStyle("DIFF", "", processID)
	testutil.MustNoErr(t, err, "create diff style")
	seedProduceClaim(t, db, styleDiff, "N-DIFF", "PIA15") // derives 70000011
	testutil.MustNoErr(t, db.SetStyleExpectedCATID(styleDiff, "99999999"), "pin, disagreeing")

	eng.HandlePayloadCatalog([]protocol.CatalogPayloadInfo{
		{ID: 1, Name: "WIDGET-A", Code: "WIDGET-A", CATID: "70000001"},
		{ID: 2, Name: "PIA15", Code: "PIA15", CATID: "70000011"},
	})

	if got := styleExpected(t, db, styleA); got != "70000001" {
		t.Errorf("a pin equal to the derived value was cleared by a catalog sync (got %q). "+
			"Redundant today is not redundant after the payload's manifest changes, and "+
			"the style would then have neither a pin nor a derivable value", got)
	}
	if got := styleExpected(t, db, styleDiff); got != "99999999" {
		t.Errorf("a disagreeing pin = %q, want 99999999 — it is the override, and the "+
			"override is the whole reason the column exists", got)
	}
}

// TestHandlePayloadCatalog_StoresCATID: Core's payload-catalog sync carries
// each payload's CATID onto the local catalog row, for a payload new to this
// Edge and for one whose CATID Core changed. The derived CATID set
// (derivedCATIDSet) reads it from there.
func TestHandlePayloadCatalog_StoresCATID(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	putCatalog(t, db, 7, "PL-7", "40000000") // the CATID Core sent last time

	testutil.MustNoErr(t, eng.HandlePayloadCatalog([]protocol.CatalogPayloadInfo{
		{ID: 7, Name: "PL-7", Code: "PL-7", CATID: "40012345"},
		{ID: 8, Name: "PL-8", Code: "PL-8", CATID: "40054321"},
	}), "sync the payload catalog")

	for code, want := range map[string]string{"PL-7": "40012345", "PL-8": "40054321"} {
		ce, err := db.GetPayloadCatalogByCode(code)
		testutil.MustNoErr(t, err, "get catalog "+code)
		if ce.CATID != want {
			t.Errorf("catalog %s CATID = %q after the sync, want %q (Core's)", code, ce.CATID, want)
		}
	}
}
