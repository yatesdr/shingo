//go:build docker

package maintenance_test

import (
	"reflect"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/maintenance"
)

// TestSetup_RoundTrip pins the one-row setup: absent until saved, every field
// back as written (points in order, the battery floor), and a second save
// replacing the first.
func TestSetup_RoundTrip(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	if _, ok, err := maintenance.GetSetup(db.DB); err != nil || ok {
		t.Fatalf("fresh GetSetup: ok=%v err=%v, want no row", ok, err)
	}
	in := maintenance.Setup{
		Points: []string{"AP102", "AP115"}, MinBattery: 25,
	}
	if err := maintenance.SaveSetup(db.DB, in); err != nil {
		t.Fatalf("SaveSetup: %v", err)
	}
	got, ok, err := maintenance.GetSetup(db.DB)
	if err != nil || !ok {
		t.Fatalf("GetSetup: ok=%v err=%v", ok, err)
	}
	if !reflect.DeepEqual(got.Points, in.Points) || got.MinBattery != in.MinBattery {
		t.Errorf("GetSetup = %+v, want %+v", got, in)
	}
	if got.UpdatedAt.IsZero() {
		t.Error("updated_at not stamped")
	}

	// Empty points is a saved setup with nothing callable, not an absent row.
	if err := maintenance.SaveSetup(db.DB, maintenance.Setup{MinBattery: 30}); err != nil {
		t.Fatalf("SaveSetup empty: %v", err)
	}
	got, ok, err = maintenance.GetSetup(db.DB)
	if err != nil || !ok || len(got.Points) != 0 || got.Points == nil || got.MinBattery != 30 {
		t.Errorf("after empty save: ok=%v err=%v %+v, want saved with no points", ok, err, got)
	}
}

// TestKioskKey_RoundTrip pins the wall's write credential: absent until set
// (an empty key is no key), a set surviving a setup save (the setup save
// never clobbers it), and a rotation replacing it — including on a plant
// that never saved a setup, where the upsert mints the row.
func TestKioskKey_RoundTrip(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	// No setup row at all: SetKioskKey mints one.
	if err := maintenance.SetKioskKey(db.DB, "k1"); err != nil {
		t.Fatalf("SetKioskKey fresh: %v", err)
	}
	s, ok, err := maintenance.GetSetup(db.DB)
	testutil.MustNoErr(t, err, "GetSetup")
	if !ok || s.KioskKey != "k1" || len(s.Points) != 0 {
		t.Fatalf("after fresh SetKioskKey: ok=%v setup=%+v, want minted row with the key", ok, s)
	}

	// A setup save keeps the key.
	if err := maintenance.SaveSetup(db.DB, maintenance.Setup{Points: []string{"AP102"}, MinBattery: 30}); err != nil {
		t.Fatalf("SaveSetup: %v", err)
	}
	if s, _, err := maintenance.GetSetup(db.DB); err != nil || s.KioskKey != "k1" {
		t.Errorf("after SaveSetup: key=%q err=%v, want k1 kept", s.KioskKey, err)
	}

	// Rotation replaces it.
	if err := maintenance.SetKioskKey(db.DB, "k2"); err != nil {
		t.Fatalf("SetKioskKey rotate: %v", err)
	}
	if s, _, err := maintenance.GetSetup(db.DB); err != nil || s.KioskKey != "k2" || len(s.Points) != 1 {
		t.Errorf("after rotation: key=%q points=%d err=%v, want k2 and the points kept", s.KioskKey, len(s.Points), err)
	}
}

// TestCalls_Lifecycle pins a call: recorded open with who called and where,
// in-maintenance until released, released once with who released, and a second
// release changing nothing.
func TestCalls_Lifecycle(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	t0 := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)

	id, recorded, err := maintenance.RecordCall(db.DB, "AMR-01", "AP115", "sg-maint-x", "ryan", t0)
	testutil.MustNoErr(t, err, "RecordCall")
	if !recorded || id == 0 {
		t.Fatalf("RecordCall: recorded=%v id=%d, want recorded", recorded, id)
	}

	open, err := maintenance.InMaintenance(db.DB, "AMR-01")
	testutil.MustNoErr(t, err, "InMaintenance")
	if !open {
		t.Error("after a call the robot is not in maintenance")
	}

	// One open call per robot: a second call is refused, not a second row.
	if _, recorded, err := maintenance.RecordCall(db.DB, "AMR-01", "AP102", "sg-maint-y", "stephen", t0); err != nil || recorded {
		t.Errorf("second call: recorded=%v err=%v, want refused with no error", recorded, err)
	}

	openList, err := maintenance.OpenCalls(db.DB)
	testutil.MustNoErr(t, err, "OpenCalls")
	if len(openList) != 1 || openList[0].Point != "AP115" || openList[0].CalledBy != "ryan" {
		t.Fatalf("open = %+v, want one call to AP115 by ryan", openList)
	}

	// Not in maintenance: a release changes nothing.
	if closed, err := maintenance.Release(db.DB, "AMR-02", "stephen", t0); err != nil || closed {
		t.Errorf("release of a robot never called: closed=%v err=%v, want false, nil", closed, err)
	}

	if closed, err := maintenance.Release(db.DB, "AMR-01", "stephen", t0.Add(time.Hour)); err != nil || !closed {
		t.Fatalf("release: closed=%v err=%v, want closed", closed, err)
	}
	if open, err := maintenance.InMaintenance(db.DB, "AMR-01"); err != nil || open {
		t.Errorf("after release: open=%v err=%v, want false", open, err)
	}
	// A second release changes nothing.
	if closed, err := maintenance.Release(db.DB, "AMR-01", "stephen", t0.Add(2*time.Hour)); err != nil || closed {
		t.Errorf("second release: closed=%v err=%v, want false, nil", closed, err)
	}

	list, err := maintenance.ListCalls(db.DB, t0.Add(-time.Minute), 10)
	testutil.MustNoErr(t, err, "ListCalls")
	if len(list) != 1 {
		t.Fatalf("calls = %d, want 1", len(list))
	}
	c := list[0]
	if c.ReleasedBy != "stephen" || c.ReleasedAt == nil || !c.ReleasedAt.Equal(t0.Add(time.Hour)) ||
		c.Point != "AP115" || c.VendorOrderID != "sg-maint-x" {
		t.Errorf("call = %+v, want released by stephen an hour later at AP115", c)
	}
}

// TestCalls_Prune pins the retention: old rows go, only when the oldest is a
// day past the cutoff, and an OPEN call is spared - the record's read is the
// one truth about a robot in maintenance, so a released row is what a prune
// may take.
func TestCalls_Prune(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	old := now.Add(-91 * 24 * time.Hour)

	if _, _, err := maintenance.RecordCall(db.DB, "AMR-01", "AP102", "sg-maint-old", "ryan", old); err != nil {
		t.Fatalf("RecordCall old: %v", err)
	}
	if _, _, err := maintenance.RecordCall(db.DB, "AMR-02", "AP115", "sg-maint-new", "ryan", now); err != nil {
		t.Fatalf("RecordCall new: %v", err)
	}
	// The once-a-day condition: nothing prunes while the oldest row is young.
	if n, err := maintenance.PruneCalls(db.DB, now); err != nil || n != 0 {
		t.Errorf("prune with a young row: n=%d err=%v, want 0, nil", n, err)
	}
	// A day past the cutoff the old row goes - released, so it may - and the
	// new row is open, so it is spared.
	if _, err := maintenance.Release(db.DB, "AMR-01", "stephen", old.Add(time.Hour)); err != nil {
		t.Fatalf("Release old: %v", err)
	}
	if n, err := maintenance.PruneCalls(db.DB, now.Add(25*time.Hour)); err != nil || n != 1 {
		t.Errorf("prune: n=%d err=%v, want 1, nil", n, err)
	}
	list, err := maintenance.ListCalls(db.DB, old, 10)
	testutil.MustNoErr(t, err, "ListCalls")
	if len(list) != 1 || list[0].VehicleID != "AMR-02" {
		t.Fatalf("after prune: %+v, want only the open new call", list)
	}
}
