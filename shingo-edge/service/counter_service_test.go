package service

import (
	"time"

	"testing"

	"shingo/protocol/testutil"
	"shingoedge/internal/testdb"
	"shingoedge/store"
	"shingoedge/store/counters"
)

func seedCounterFixture(t *testing.T, db *store.DB) (procID, styleID, rpID int64) {
	t.Helper()
	procID, styleID = testdb.SeedProcessStyle(t, db, "PressLine", "StyleA")
	rpID, err := db.CreateReportingPoint("PLC1", "P42_SNF3", styleID)
	testutil.MustNoErr(t, err, "create reporting point")
	return procID, styleID, rpID
}

// bucketAt turns an RFC3339 UTC instant into the hour bucket it belongs to.
func bucketAt(t *testing.T, rfc3339 string) int64 {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		t.Fatalf("parse %q: %v", rfc3339, err)
	}
	return counters.HourBucket(ts)
}

// TestHourlyTotals_ReportsPlantLocalHours pins the read half of the UTC move:
// counts are STORED in UTC buckets and the plant zone is applied on the way
// out, so the operator's chart is keyed by the hour on the plant's wall clock.
//
// 12:00Z is 07:00 in Chicago, and an hour that lands just before local midnight
// belongs to the previous local day — the boundary Hopkinsville was getting
// wrong for three months, in the opposite direction.
func TestHourlyTotals_ReportsPlantLocalHours(t *testing.T) {
	t.Parallel()
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skipf("no tzdata for America/Chicago: %v", err)
	}
	db := testdb.Open(t)
	procID, styleID, _ := seedCounterFixture(t, db)
	svc := NewCounterService(db, loc)

	// 07:00 and 08:00 plant-local on the asked day.
	mustUpsert(t, db, procID, styleID, bucketAt(t, "2026-05-04T12:00:00Z"), 10)
	mustUpsert(t, db, procID, styleID, bucketAt(t, "2026-05-04T13:00:00Z"), 4)
	// 23:00 plant-local on the day before, which must not appear.
	mustUpsert(t, db, procID, styleID, bucketAt(t, "2026-05-04T04:00:00Z"), 99)

	totals, err := svc.HourlyTotals(procID, "2026-05-04")
	testutil.MustNoErr(t, err, "hourly totals")
	if totals[7] != 10 {
		t.Errorf("local hour 7 = %d, want 10 — buckets are not being mapped to plant hours", totals[7])
	}
	if totals[8] != 4 {
		t.Errorf("local hour 8 = %d, want 4", totals[8])
	}
	if totals[23] != 0 {
		t.Errorf("local hour 23 = %d, want 0 — the previous plant day leaked into this one", totals[23])
	}
}

// TestHourlyTotals_DSTFallBackSumsTheRepeatedHour: on the fixture's fall-back
// day Chicago passes 01:00 twice (06:00Z as CDT, 07:00Z as CST), two hours of
// production under one label on the operator's clock, so the chart adds them;
// storage keeps them apart as UTC buckets.
func TestHourlyTotals_DSTFallBackSumsTheRepeatedHour(t *testing.T) {
	t.Parallel()
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skipf("no tzdata for America/Chicago: %v", err)
	}
	db := testdb.Open(t)
	procID, styleID, _ := seedCounterFixture(t, db)
	svc := NewCounterService(db, loc)

	mustUpsert(t, db, procID, styleID, bucketAt(t, "2026-11-01T06:00:00Z"), 40) // 01:00 CDT
	mustUpsert(t, db, procID, styleID, bucketAt(t, "2026-11-01T07:00:00Z"), 2)  // 01:00 CST

	totals, err := svc.HourlyTotals(procID, "2026-11-01")
	testutil.MustNoErr(t, err, "hourly totals")
	if totals[1] != 42 {
		t.Errorf("local hour 1 = %d, want 42 — both passes through the repeated hour "+
			"must be reported", totals[1])
	}
}

func mustUpsert(t *testing.T, db *store.DB, procID, styleID, bucket, delta int64) {
	t.Helper()
	if err := db.UpsertHourlyCount(procID, styleID, bucket, delta); err != nil {
		t.Fatalf("upsert bucket %d: %v", bucket, err)
	}
}
