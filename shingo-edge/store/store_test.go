package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingo/shared/fedshape"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/store/catalog"
	"shingoedge/store/counters"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// coverageTplOnce builds coverageDB's template once per test binary.
var (
	coverageTplOnce sync.Once
	coverageTplPath string
	coverageTplErr  error
)

// coverageDB hands out a fresh migrated DB copied from a once-per-binary
// template, as shingo-edge/internal/testdb.Open does; this package's tests
// cannot import internal/testdb, which imports store. testDB (outbox_test.go)
// is this pool too. The migration tests call Open directly: they are about
// the chain.
func coverageDB(t *testing.T) *DB {
	t.Helper()
	db, err := OpenMigrated(coveragePath(t))
	testutil.MustNoErr(t, err, "open cov db")
	t.Cleanup(func() { db.Close() })
	return db
}

// coveragePath writes a fresh copy of coverageDB's template into t.TempDir()
// and returns its path, unopened.
func coveragePath(t *testing.T) string {
	t.Helper()
	coverageTplOnce.Do(func() {
		dir, err := os.MkdirTemp("", "shingo-edge-store-tpl-*")
		if err != nil {
			coverageTplErr = err
			return
		}
		db, err := Open(filepath.Join(dir, "template.db"))
		if err != nil {
			os.RemoveAll(dir)
			coverageTplErr = err
			return
		}
		if err := db.Close(); err != nil {
			os.RemoveAll(dir)
			coverageTplErr = err
			return
		}
		coverageTplPath = filepath.Join(dir, "template.db")
	})
	testutil.MustNoErr(t, coverageTplErr, "build coverage template")
	dst := filepath.Join(t.TempDir(), "cov.db")
	src, err := os.ReadFile(coverageTplPath)
	testutil.MustNoErr(t, err, "read coverage template")
	testutil.MustNoErr(t, os.WriteFile(dst, src, 0o600), "copy coverage template")
	return dst
}

// seedProcessStyle inserts a process + style and returns their ids, where a
// minimal parent hierarchy is needed. A copy of testdb.SeedProcessStyle, for
// the same import-cycle reason as coverageDB.
func seedProcessStyle(t *testing.T, db *DB, procName, styleName string) (int64, int64) {
	t.Helper()
	pid, err := db.CreateProcess(procName, "desc", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	sid, err := db.CreateStyle(styleName, "style desc", pid)
	testutil.MustNoErr(t, err, "create style")
	return pid, sid
}

// ============================================================================
// admin_users.go
// ============================================================================

func TestAdminUsers_CreateGetUpdateExists(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)

	exists, err := db.AdminUserExists()
	testutil.MustNoErr(t, err, "exists")
	if exists {
		t.Fatal("expected no admin users in fresh DB")
	}

	id, err := db.CreateAdminUser("alice", "hash-v1")
	testutil.MustNoErr(t, err, "create")
	if id == 0 {
		t.Fatal("expected nonzero id")
	}

	exists, err = db.AdminUserExists()
	if err != nil || !exists {
		t.Fatalf("exists after create: %v exists=%v", err, exists)
	}

	got, err := db.GetAdminUser("alice")
	testutil.MustNoErr(t, err, "get")
	if got.Username != "alice" || got.PasswordHash != "hash-v1" {
		t.Errorf("got %+v", got)
	}
	if got.CreatedAt.IsZero() {
		t.Error("expected non-zero created_at")
	}

	testutil.MustNoErr(t, db.UpdateAdminPassword("alice", "hash-v2"), "update")
	got2, err := db.GetAdminUser("alice")
	testutil.MustNoErr(t, err, "get after update")
	if got2.PasswordHash != "hash-v2" {
		t.Errorf("password hash = %q, want hash-v2", got2.PasswordHash)
	}
}

func TestAdminUsers_GetMissingReturnsError(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	if _, err := db.GetAdminUser("ghost"); err == nil {
		t.Fatal("expected error for missing user")
	}
}

// ============================================================================
// processes.go
// ============================================================================

func TestProcesses_CreateListGetUpdateDelete(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)

	id, err := db.CreateProcess("LINE-A", "main line", "PLC1", "TAG1", true)
	testutil.MustNoErr(t, err, "create")

	list, err := db.ListProcesses()
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v len=%d", err, len(list))
	}
	if list[0].Name != "LINE-A" || !list[0].CounterEnabled {
		t.Errorf("got %+v", list[0])
	}

	got, err := db.GetProcess(id)
	testutil.MustNoErr(t, err, "get")
	if got.CounterPLCName != "PLC1" || got.CounterTagName != "TAG1" {
		t.Errorf("counter fields wrong: %+v", got)
	}

	testutil.MustNoErr(t, db.UpdateProcess(id, "LINE-A-v2", "updated"), "update")
	testutil.MustNoErr(t, db.SetProcessCounter(id, "PLC2", "TAG2", false, "", false), "update counter")
	got2, _ := db.GetProcess(id)
	if got2.Name != "LINE-A-v2" {
		t.Errorf("name after update = %q", got2.Name)
	}
	if got2.CounterEnabled {
		t.Error("expected counter_enabled=false after update")
	}

	testutil.MustNoErr(t, db.DeleteProcess(id), "delete")
	rest, _ := db.ListProcesses()
	if len(rest) != 0 {
		t.Errorf("list after delete = %d, want 0", len(rest))
	}
}

// TestProcesses_CreateStoresNoStateWord pins that a created process has
// neither style pointer set: the state word the screens show derives from
// them, and reads "No part running" until a style goes active.
func TestProcesses_CreateStoresNoStateWord(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	id, err := db.CreateProcess("DEF", "", "", "", false)
	testutil.MustNoErr(t, err, "create")
	got, _ := db.GetProcess(id)
	if got.ActiveStyleID != nil || got.TargetStyleID != nil {
		t.Errorf("fresh process pointers = active %v target %v, want both nil", got.ActiveStyleID, got.TargetStyleID)
	}
}

func TestProcesses_ActiveAndTargetStyle(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, sid := seedProcessStyle(t, db, "P", "S1")

	// No active style initially.
	active, err := db.GetActiveStyleID(pid)
	testutil.MustNoErr(t, err, "get active")
	if active != nil {
		t.Errorf("active style = %v, want nil", active)
	}

	testutil.MustNoErr(t, db.SetActiveStyle(pid, &sid), "set active")
	active, _ = db.GetActiveStyleID(pid)
	if active == nil || *active != sid {
		t.Errorf("active style = %v, want %d", active, sid)
	}

	// Set target style.
	sid2, _ := db.CreateStyle("S2", "", pid)
	testutil.MustNoErr(t, db.SetTargetStyle(pid, &sid2), "set target")
	got, _ := db.GetProcess(pid)
	if got.TargetStyleID == nil || *got.TargetStyleID != sid2 {
		t.Errorf("target style = %v, want %d", got.TargetStyleID, sid2)
	}

	// Clear active by nil.
	testutil.MustNoErr(t, db.SetActiveStyle(pid, nil), "clear active")
	active, _ = db.GetActiveStyleID(pid)
	if active != nil {
		t.Errorf("active after nil = %v", active)
	}
}

// ============================================================================
// styles.go
// ============================================================================

func TestStyles_CRUDAndListing(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, err := db.CreateProcess("P", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")

	s1, err := db.CreateStyle("WIDGET-A", "first", pid)
	testutil.MustNoErr(t, err, "create s1")
	s2, err := db.CreateStyle("WIDGET-B", "second", pid)
	testutil.MustNoErr(t, err, "create s2")

	all, err := db.ListStyles()
	if err != nil || len(all) != 2 {
		t.Fatalf("list all: %v len=%d", err, len(all))
	}

	byProc, err := db.ListStylesByProcess(pid)
	if err != nil || len(byProc) != 2 {
		t.Fatalf("list by process: %v len=%d", err, len(byProc))
	}

	got, err := db.GetStyle(s1)
	if err != nil || got.Name != "WIDGET-A" {
		t.Errorf("get by id: %v name=%q", err, got.Name)
	}

	testutil.MustNoErr(t, db.UpdateStyle(s1, "WIDGET-A-v2", "renamed", pid), "update")
	got2, _ := db.GetStyle(s1)
	if got2.Name != "WIDGET-A-v2" {
		t.Errorf("name after update = %q", got2.Name)
	}

	testutil.MustNoErr(t, db.DeleteStyle(s2), "delete")
	after, _ := db.ListStyles()
	if len(after) != 1 {
		t.Errorf("list after delete = %d, want 1", len(after))
	}
}

// TestStyles_ExpectedCATIDRoundTrip pins a style's expected_catid: empty by
// default (the guard is inert), kept by a Set and by a plain Update, read back
// through GetStyle and ListStylesByProcess, and cleared by an empty Set. It
// holds the scan order of processes' styleSelectColumns.
func TestStyles_ExpectedCATIDRoundTrip(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, err := db.CreateProcess("P-CATID", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")

	sid, err := db.CreateStyle("CATID-STYLE", "", pid)
	testutil.MustNoErr(t, err, "create style")

	// Default is empty (unconfigured → inert guard).
	got, err := db.GetStyle(sid)
	testutil.MustNoErr(t, err, "get fresh")
	if got.ExpectedCATID != "" {
		t.Fatalf("fresh expected_catid = %q, want empty", got.ExpectedCATID)
	}

	// Set it, then read it back through GetStyle and ListStylesByProcess.
	testutil.MustNoErr(t, db.SetStyleExpectedCATID(sid, "70000001"), "set catid")
	got, _ = db.GetStyle(sid)
	if got.ExpectedCATID != "70000001" {
		t.Errorf("GetStyle expected_catid = %q, want 70000001", got.ExpectedCATID)
	}
	list, _ := db.ListStylesByProcess(pid)
	if len(list) != 1 || list[0].ExpectedCATID != "70000001" {
		t.Errorf("ListStylesByProcess expected_catid = %+v, want [70000001]", list)
	}

	// A plain name/description Update must NOT disturb expected_catid.
	testutil.MustNoErr(t, db.UpdateStyle(sid, "CATID-STYLE-v2", "renamed", pid), "update")
	got, _ = db.GetStyle(sid)
	if got.ExpectedCATID != "70000001" {
		t.Errorf("expected_catid after name update = %q, want preserved 70000001", got.ExpectedCATID)
	}

	// Clearing it returns the guard to inert.
	testutil.MustNoErr(t, db.SetStyleExpectedCATID(sid, ""), "clear catid")
	got, _ = db.GetStyle(sid)
	if got.ExpectedCATID != "" {
		t.Errorf("expected_catid after clear = %q, want empty", got.ExpectedCATID)
	}
}

func TestStyles_GetMissingReturnsError(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	if _, err := db.GetStyle(9999); err == nil {
		t.Fatal("expected error for missing id")
	}
}

// ============================================================================
// shifts.go
// ============================================================================

func TestShifts_UpsertListDelete(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)

	testutil.MustNoErr(t, db.UpsertShift(1, "Day", "06:00", "14:00"), "upsert 1")
	testutil.MustNoErr(t, db.UpsertShift(2, "Swing", "14:00", "22:00"), "upsert 2")

	list, err := db.ListShifts()
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %v len=%d", err, len(list))
	}
	if list[0].ShiftNumber != 1 || list[0].Name != "Day" {
		t.Errorf("got[0] = %+v", list[0])
	}

	// Upsert conflict -> updates name/start/end, keeps id
	testutil.MustNoErr(t, db.UpsertShift(1, "Day Updated", "07:00", "15:00"), "upsert update")
	list2, _ := db.ListShifts()
	if list2[0].Name != "Day Updated" || list2[0].StartTime != "07:00" {
		t.Errorf("after upsert-update: %+v", list2[0])
	}

	testutil.MustNoErr(t, db.DeleteShift(1), "delete")
	list3, _ := db.ListShifts()
	if len(list3) != 1 || list3[0].ShiftNumber != 2 {
		t.Errorf("after delete: %+v", list3)
	}
}

// ============================================================================
// payload_catalog.go
// ============================================================================

func TestPayloadCatalog_UpsertListGet(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)

	entry := &catalog.CatalogEntry{
		ID:          10,
		Name:        "Widget Tote",
		Code:        "WT-10",
		Description: "10-unit tote",
		UOPCapacity: 10,
	}
	testutil.MustNoErr(t, db.UpsertPayloadCatalog(entry), "upsert")

	list, err := db.ListPayloadCatalog()
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v len=%d", err, len(list))
	}
	if list[0].Code != "WT-10" {
		t.Errorf("code = %q", list[0].Code)
	}

	byCode, err := db.GetPayloadCatalogByCode("WT-10")
	if err != nil || byCode.ID != 10 || byCode.UOPCapacity != 10 {
		t.Errorf("get: %v %+v", err, byCode)
	}
	if byCode.UpdatedAt.IsZero() {
		t.Error("updated_at should be populated")
	}

	// Upsert conflict — same ID updates the fields in place.
	entry.Description = "10-unit tote (v2)"
	entry.UOPCapacity = 12
	testutil.MustNoErr(t, db.UpsertPayloadCatalog(entry), "upsert-update")
	byCode2, _ := db.GetPayloadCatalogByCode("WT-10")
	if byCode2.UOPCapacity != 12 || !strings.Contains(byCode2.Description, "v2") {
		t.Errorf("after upsert-update: %+v", byCode2)
	}
}

func TestPayloadCatalog_DeleteStale(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	for _, id := range []int64{1, 2, 3} {
		e := &catalog.CatalogEntry{ID: id, Name: "E", Code: "C"}
		testutil.MustNoErr(t, db.UpsertPayloadCatalog(e), "upsert")
	}

	// Empty activeIDs is a no-op (safety).
	testutil.MustNoErr(t, db.DeleteStalePayloadCatalogEntries(nil), "delete stale (nil)")
	list, _ := db.ListPayloadCatalog()
	if len(list) != 3 {
		t.Fatalf("len after no-op delete = %d, want 3", len(list))
	}

	// Keep only id=2.
	testutil.MustNoErr(t, db.DeleteStalePayloadCatalogEntries([]int64{2}), "delete stale")
	list2, _ := db.ListPayloadCatalog()
	if len(list2) != 1 || list2[0].ID != 2 {
		t.Errorf("after delete stale: %+v", list2)
	}
}

func TestPayloadCatalog_GetMissingReturnsError(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	if _, err := db.GetPayloadCatalogByCode("none"); err == nil {
		t.Fatal("expected error for missing code")
	}
}

// ============================================================================
// reporting_points.go
// ============================================================================

func TestReportingPoints_CreateReadUpdate(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "P", "S1")

	id, err := db.CreateReportingPoint("PLC1", "COUNTER_A", sid)
	testutil.MustNoErr(t, err, "create")

	list, err := db.ListReportingPoints()
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v len=%d", err, len(list))
	}
	if list[0].PLCName != "PLC1" || list[0].TagName != "COUNTER_A" {
		t.Errorf("got %+v", list[0])
	}
	// A new point's last_count is 0.
	if list[0].LastCount != 0 {
		t.Errorf("default last_count = %d", list[0].LastCount)
	}

	got, err := db.GetReportingPoint(id)
	if err != nil || got.ID != id {
		t.Errorf("get: %v %+v", err, got)
	}

	// Enable, rename and move to another style.
	_, sid2 := seedProcessStyle(t, db, "P2", "S2")
	testutil.MustNoErr(t, db.UpdateReportingPoint(id, "PLC2", "COUNTER_B", sid2, true), "update")
	got2, _ := db.GetReportingPoint(id)
	if !got2.Enabled || got2.PLCName != "PLC2" || got2.TagName != "COUNTER_B" || got2.StyleID != sid2 {
		t.Errorf("after update: %+v", got2)
	}

}

func TestReportingPoints_UpdateCounter(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "P", "S")

	id, _ := db.CreateReportingPoint("PLC", "TAG", sid)
	wrote, err := db.UpdateReportingPointCounter(id, "PLC", "TAG", 42)
	testutil.MustNoErr(t, err, "update counter")
	if !wrote {
		t.Fatal("the counter write wrote nothing")
	}
	got, _ := db.GetReportingPoint(id)
	if got.LastCount != 42 {
		t.Errorf("last_count = %d, want 42", got.LastCount)
	}
	if got.LastPollAt == nil {
		t.Error("last_poll_at should be populated after counter update")
	}
}

func TestReportingPoints_SetManaged(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "P", "S")
	id, _ := db.CreateReportingPoint("PLC", "TAG", sid)

	testutil.MustNoErr(t, db.SetReportingPointManaged(id, true), "set managed")
	got, _ := db.GetReportingPoint(id)
	if !got.WarlinkManaged {
		t.Error("expected warlink_managed=true")
	}

	testutil.MustNoErr(t, db.SetReportingPointManaged(id, false), "set managed false")
	got2, _ := db.GetReportingPoint(id)
	if got2.WarlinkManaged {
		t.Error("expected warlink_managed=false")
	}
}

func TestReportingPoints_ListPolledAndLookups(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, sid := seedProcessStyle(t, db, "P", "S")
	testutil.MustNoErr(t, db.SetProcessCounter(pid, "PLC1", "T1", true, "", false), "the process counts on PLC1/T1")

	id1, _ := db.CreateReportingPoint("PLC1", "T1", sid)
	id2, _ := db.CreateReportingPoint("PLC2", "T2", sid)
	id3, err := db.CreateReportingPoint("PLC3", "T3", sid)
	testutil.MustNoErr(t, err, "create the point on a tag its process does not count on")

	// Schema default for `enabled` is 1, so the rows start enabled. Disable
	// id2: the poll reads neither a disabled point nor id3, enabled on a tag
	// its process does not count on.
	testutil.MustNoErr(t, db.UpdateReportingPoint(id2, "PLC2", "T2", sid, false), "disable id2")

	polled, err := db.ListPolledReportingPoints()
	testutil.MustNoErr(t, err, "list polled")
	if len(polled) != 1 || polled[0].ID != id1 || polled[0].ProcessID != pid {
		t.Errorf("polled = %+v, want only id1=%d on process %d", polled, id1, pid)
	}
	stray, err := db.ListStrayReportingPoints()
	testutil.MustNoErr(t, err, "list stray")
	if len(stray) != 1 || stray[0].ID != id3 {
		t.Errorf("stray = %+v, want only id3=%d", stray, id3)
	}

	byTag, err := db.GetReportingPointByTag("PLC2", "T2")
	if err != nil || byTag.ID != id2 {
		t.Errorf("by tag: %v %+v", err, byTag)
	}

}

func TestReportingPoints_LookupMissingReturnsError(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	if _, err := db.GetReportingPoint(9999); err == nil {
		t.Fatal("expected error")
	}
	if _, err := db.GetReportingPointByTag("x", "y"); err == nil {
		t.Fatal("expected error")
	}
}

// ============================================================================
// hourly_counts.go
// ============================================================================

func TestHourlyCounts_UpsertAccumulates(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, sid := seedProcessStyle(t, db, "P", "S")
	h8 := mustBucket(t, "2026-04-19T08:00:00Z")
	h9 := mustBucket(t, "2026-04-19T09:00:00Z")

	testutil.MustNoErr(t, db.UpsertHourlyCount(pid, sid, h8, 5), "upsert")
	testutil.MustNoErr(t, db.UpsertHourlyCount(pid, sid, h8, 3), "upsert second")
	testutil.MustNoErr(t, db.UpsertHourlyCount(pid, sid, h9, 7), "upsert hour 9")

	from, to, err := counters.DayBounds("2026-04-19", time.UTC)
	testutil.MustNoErr(t, err, "day bounds")
	list, err := db.ListHourlyCounts(pid, sid, from, to)
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %v len=%d", err, len(list))
	}
	// Ordered by bucket.
	if list[0].BucketStart != h8 || list[0].Delta != 8 {
		t.Errorf("hour 8 = %+v, want delta=8 (5+3)", list[0])
	}
	if list[1].BucketStart != h9 || list[1].Delta != 7 {
		t.Errorf("hour 9 = %+v", list[1])
	}
}

func TestHourlyCounts_Totals(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, sid1 := seedProcessStyle(t, db, "P", "S1")
	sid2, _ := db.CreateStyle("S2", "", pid)

	h8 := mustBucket(t, "2026-04-19T08:00:00Z")
	h9 := mustBucket(t, "2026-04-19T09:00:00Z")

	db.UpsertHourlyCount(pid, sid1, h8, 10)
	db.UpsertHourlyCount(pid, sid2, h8, 5)
	db.UpsertHourlyCount(pid, sid1, h9, 3)

	from, to, err := counters.DayBounds("2026-04-19", time.UTC)
	testutil.MustNoErr(t, err, "day bounds")
	totals, err := db.HourlyCountTotals(pid, from, to)
	testutil.MustNoErr(t, err, "totals")
	if totals[h8] != 15 {
		t.Errorf("bucket 8 total = %d, want 15", totals[h8])
	}
	if totals[h9] != 3 {
		t.Errorf("bucket 9 total = %d, want 3", totals[h9])
	}
}

// ============================================================================
// reconciliation.go
// ============================================================================

func TestReconciliationSummary_OkOnEmptyDB(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	s, err := db.GetReconciliationSummary()
	testutil.MustNoErr(t, err, "summary")
	if s.Status != "ok" {
		t.Errorf("status = %q, want ok (empty DB)", s.Status)
	}
	if s.TotalAnomalies != 0 || s.OutboxPending != 0 || s.DeadLetters != 0 {
		t.Errorf("counts on empty DB: %+v", s)
	}
}

func TestReconciliationSummary_DegradedOnPendingOutbox(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)

	// Enqueue 1 message — pending, not yet stale enough for critical.
	if _, err := db.EnqueueOutbox([]byte(`{}`), "test"); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	s, err := db.GetReconciliationSummary()
	testutil.MustNoErr(t, err, "summary")
	if s.OutboxPending != 1 {
		t.Errorf("pending = %d, want 1", s.OutboxPending)
	}
	if s.Status != "degraded" {
		t.Errorf("status = %q, want degraded (pending but not critical yet)", s.Status)
	}
}

func TestReconciliationSummary_CriticalOnDeadLetter(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)

	id, _ := db.EnqueueOutbox([]byte(`{}`), "test")
	for i := 0; i < MaxOutboxRetries; i++ {
		db.IncrementOutboxRetries(id)
	}

	s, err := db.GetReconciliationSummary()
	testutil.MustNoErr(t, err, "summary")
	if s.DeadLetters != 1 {
		t.Errorf("dead letters = %d, want 1", s.DeadLetters)
	}
	if s.Status != "critical" {
		t.Errorf("status = %q, want critical", s.Status)
	}
}

func TestReconciliationAnomalies_DetectsStuckAndDelivered(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)

	// Two orders — backdate updated_at to push past the thresholds.
	stuckID, _ := db.CreateOrder("stuck", "retrieve", nil, false, 1, "", "", "", protocol.Height{}, false, "CODE", "", "")
	deliveredID, _ := db.CreateOrder("delivered", "retrieve", nil, false, 1, "", "", "", protocol.Height{}, false, "CODE", "", "")

	db.UpdateOrderStatus(stuckID, "submitted")
	db.UpdateOrderStatus(deliveredID, "delivered")

	// Force updated_at 1 hour in the past so both cross their thresholds
	// (30 min for active_order_stuck, 10 min for delivered_unconfirmed).
	old := time.Now().UTC().Add(-1 * time.Hour).Format("2006-01-02 15:04:05")
	if _, err := db.Exec(`UPDATE orders SET updated_at=?`, old); err != nil {
		t.Fatalf("backdate: %v", err)
	}

	anomalies, err := db.ListReconciliationAnomalies()
	testutil.MustNoErr(t, err, "list")
	if len(anomalies) != 2 {
		t.Fatalf("anomalies = %d, want 2", len(anomalies))
	}

	var stuck, delivered bool
	for _, a := range anomalies {
		switch a.Issue {
		case "active_order_stuck":
			stuck = true
			if a.RecommendedAction != "sync_order_status" {
				t.Errorf("stuck action = %q", a.RecommendedAction)
			}
		case "delivered_order_unconfirmed":
			delivered = true
		}
	}
	if !stuck || !delivered {
		t.Errorf("expected both issues set: stuck=%v delivered=%v", stuck, delivered)
	}

	s, _ := db.GetReconciliationSummary()
	if s.StuckOrders != 1 || s.DeliveredUnconfirmed != 1 {
		t.Errorf("summary counts: %+v", s)
	}
	if s.Status != "degraded" {
		t.Errorf("status = %q, want degraded", s.Status)
	}
}

// ============================================================================
// orders.go — coverage not already provided by orders-package tests
// ============================================================================

func TestOrders_CreateGetListByUUID(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)

	id, err := db.CreateOrder("uuid-1", "retrieve", nil, false, 5,
		"DELIVERY", "STAGING", "SOURCE", protocol.Height{}, true, "PL-A", "", "")
	testutil.MustNoErr(t, err, "create")

	got, err := db.GetOrder(id)
	testutil.MustNoErr(t, err, "get")
	if got.UUID != "uuid-1" || got.DeliveryNode != "DELIVERY" || got.StagingNode != "STAGING" ||
		got.SourceNode != "SOURCE" || !got.AutoConfirm ||
		got.PayloadCode != "PL-A" || got.Quantity != 5 {
		t.Errorf("got %+v", got)
	}

	byUUID, err := db.GetOrderByUUID("uuid-1")
	if err != nil || byUUID.ID != id {
		t.Errorf("by uuid: %v %+v", err, byUUID)
	}

	all, err := db.ListOrders()
	if err != nil || len(all) != 1 {
		t.Fatalf("list: %v len=%d", err, len(all))
	}
}

func TestOrders_ActiveListFilters(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)

	_, _ = db.CreateOrder("a", "retrieve", nil, false, 1, "", "", "", protocol.Height{}, false, "", "", "")
	b, _ := db.CreateOrder("b", "retrieve", nil, false, 1, "", "", "", protocol.Height{}, false, "", "", "")
	c, _ := db.CreateOrder("c", "retrieve", nil, false, 1, "", "", "", protocol.Height{}, false, "", "", "")

	// a stays pending, b confirmed, c cancelled.
	db.UpdateOrderStatus(b, "confirmed")
	db.UpdateOrderStatus(c, "cancelled")

	// ListActiveOrders: pending + confirmed (7-day window) are shown; cancelled is not.
	active, err := db.ListActiveOrders()
	if err != nil || len(active) != 2 {
		t.Fatalf("active: %v len=%d", err, len(active))
	}

	n := db.CountActiveOrders()
	if n != 1 {
		t.Errorf("count = %d, want 1", n)
	}

	// Mark c failed — confirmed/failed/faulted all show within 7 days; cancelled excluded.
	db.UpdateOrderStatus(c, "failed")
	active2, err2 := db.ListActiveOrders()
	if err2 != nil || len(active2) != 3 {
		t.Fatalf("active after failing c: %v len=%d", err2, len(active2))
	}
	if got := db.CountActiveOrders(); got != 1 {
		t.Errorf("count after failing c = %d, want 1", got)
	}
}

func TestOrders_ByProcessAndNodeFilters(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, _ := db.CreateProcess("P1", "", "", "", false)
	nid, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: pid, CoreNodeName: "N1", Code: "N1", Name: "N1", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")

	oid, _ := db.CreateOrder("u-r", "retrieve", &nid, false, 1, "", "", "", protocol.Height{}, false, "", "", "")
	oid2, _ := db.CreateOrder("u-m", "move", &nid, false, 1, "", "", "", protocol.Height{}, false, "", "", "")

	// By process
	byProc, err := db.ListActiveOrdersByProcess(pid)
	if err != nil || len(byProc) != 2 {
		t.Fatalf("by process: %v len=%d", err, len(byProc))
	}

	// By process+node
	byNode, err := db.ListActiveOrdersByProcessNode(nid)
	if err != nil || len(byNode) != 2 {
		t.Fatalf("by node: %v len=%d", err, len(byNode))
	}

	// By type
	retrieveOnly, err := db.ListActiveOrdersByProcessNodeAndType(nid, "retrieve")
	if err != nil || len(retrieveOnly) != 1 || retrieveOnly[0].ID != oid {
		t.Fatalf("by type retrieve: %v %+v", err, retrieveOnly)
	}

	// Staged filter — mark oid2 staged, ListStagedOrdersByProcessNode returns it.
	db.UpdateOrderStatus(oid2, "staged")
	staged, err := db.ListStagedOrdersByProcessNode(nid)
	if err != nil || len(staged) != 1 || staged[0].ID != oid2 {
		t.Errorf("staged by node: %v %+v", err, staged)
	}
}

func TestOrders_UpdateMutations(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	id, _ := db.CreateOrder("u", "retrieve", nil, false, 1, "", "", "", protocol.Height{}, false, "", "", "")

	// ProcessNode assignment
	pid, _ := db.CreateProcess("P", "", "", "", false)
	nid, _ := db.CreateProcessNode(processes.NodeInput{
		ProcessID: pid, CoreNodeName: "N", Code: "N", Name: "N", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, db.UpdateOrderProcessNode(id, &nid), "update node")

	// Waybill + ETA
	testutil.MustNoErr(t, db.UpdateOrderWaybill(id, "WB-1", "", "2026-04-19T10:00:00Z"), "waybill")

	// ETA-only update
	testutil.MustNoErr(t, db.UpdateOrderETA(id, "2026-04-19T12:00:00Z"), "eta")

	// Final count
	testutil.MustNoErr(t, db.UpdateOrderFinalCount(id, 42, true), "final count")

	// Delivery node
	testutil.MustNoErr(t, db.UpdateOrderDeliveryNode(id, "DEST"), "delivery")

	// Steps JSON
	testutil.MustNoErr(t, db.UpdateOrderStepsJSON(id, `{"step":1}`), "steps")

	// Staged expire: nothing writes it; an old row's value is still read.
	_, err := db.Exec(`UPDATE orders SET staged_expire_at = '2026-04-19 12:10:00' WHERE id = ?`, id)
	testutil.MustNoErr(t, err, "an old row's expire")

	got, err := db.GetOrder(id)
	testutil.MustNoErr(t, err, "get")
	if got.ProcessNodeID == nil || *got.ProcessNodeID != nid {
		t.Errorf("node = %v, want %d", got.ProcessNodeID, nid)
	}
	if got.WaybillID == nil || *got.WaybillID != "WB-1" {
		t.Errorf("waybill = %v", got.WaybillID)
	}
	if got.ETA == nil || *got.ETA != "2026-04-19T12:00:00Z" {
		t.Errorf("eta = %v", got.ETA)
	}
	if got.FinalCount == nil || *got.FinalCount != 42 || !got.CountConfirmed {
		t.Errorf("final count fields: %+v", got)
	}
	if got.DeliveryNode != "DEST" {
		t.Errorf("delivery = %q", got.DeliveryNode)
	}
	if got.StagedExpireAt == nil {
		t.Error("staged_expire_at should be populated")
	}
}

func TestOrders_HistoryInsertAndList(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	id, _ := db.CreateOrder("u", "retrieve", nil, false, 1, "", "", "", protocol.Height{}, false, "", "", "")

	testutil.MustNoErr(t, db.InsertOrderHistory(id, "pending", "submitted", "auto-submit"), "insert history")
	testutil.MustNoErr(t, db.InsertOrderHistory(id, "submitted", "acknowledged", "core ack"), "insert history 2")

	list, err := db.ListOrderHistory(id)
	testutil.MustNoErr(t, err, "list")
	if len(list) != 2 {
		t.Fatalf("history len = %d, want 2", len(list))
	}
	// Check as a set — the two rows share the same created_at to the second,
	// so SQLite's ORDER BY does not guarantee which comes first.
	seen := map[string]orders.History{}
	for _, h := range list {
		seen[string(h.NewStatus)] = h
		if h.OrderID != id {
			t.Errorf("wrong order_id: %+v", h)
		}
	}
	if h, ok := seen["submitted"]; !ok || h.OldStatus != "pending" || h.Detail != "auto-submit" {
		t.Errorf("submitted row: %+v ok=%v", h, ok)
	}
	if h, ok := seen["acknowledged"]; !ok || h.OldStatus != "submitted" || h.Detail != "core ack" {
		t.Errorf("acknowledged row: %+v ok=%v", h, ok)
	}
}

func TestOrders_GetMissingReturnsError(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	if _, err := db.GetOrder(9999); err == nil {
		t.Fatal("expected error for missing id")
	}
	if _, err := db.GetOrderByUUID("none"); err == nil {
		t.Fatal("expected error for missing uuid")
	}
}

// ============================================================================
// operator_stations.go
// ============================================================================

func TestOperatorStations_CRUD(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)

	// Empty Code + Sequence trigger auto-generation paths.
	id, err := db.CreateOperatorStation(stations.Input{
		ProcessID: pid, Name: "Main Station", Enabled: true,
	})
	testutil.MustNoErr(t, err, "create (auto)")
	got, err := db.GetOperatorStation(id)
	testutil.MustNoErr(t, err, "get")
	if got.Code == "" {
		t.Error("expected auto-generated code")
	}
	if got.Sequence != 1 {
		t.Errorf("sequence = %d, want 1", got.Sequence)
	}
	if got.ProcessName != "P" {
		t.Errorf("joined process_name = %q", got.ProcessName)
	}

	// Second create keeps incrementing sequence.
	id2, err := db.CreateOperatorStation(stations.Input{
		ProcessID: pid, Code: "S-CUSTOM", Name: "Second", Enabled: true,
	})
	testutil.MustNoErr(t, err, "create 2")
	got2, _ := db.GetOperatorStation(id2)
	if got2.Code != "S-CUSTOM" || got2.Sequence != 2 {
		t.Errorf("got2 = %+v", got2)
	}

	// List / ByProcess
	list, err := db.ListOperatorStations()
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %v len=%d", err, len(list))
	}
	byProc, _ := db.ListOperatorStationsByProcess(pid)
	if len(byProc) != 2 {
		t.Errorf("by process = %d, want 2", len(byProc))
	}

	// Update — empty Code + Sequence triggers preservation paths.
	testutil.MustNoErr(t, db.UpdateOperatorStation(id, stations.Input{
		ProcessID: pid, Name: "Main Renamed", AreaLabel: "A1",
	}), "update")
	gotU, _ := db.GetOperatorStation(id)
	if gotU.Name != "Main Renamed" || gotU.AreaLabel != "A1" {
		t.Errorf("after update: %+v", gotU)
	}
	if gotU.Code != got.Code {
		t.Errorf("code changed during update: %q -> %q", got.Code, gotU.Code)
	}

	testutil.MustNoErr(t, db.DeleteOperatorStation(id2), "delete")
	after, _ := db.ListOperatorStations()
	if len(after) != 1 {
		t.Errorf("after delete: %d", len(after))
	}
}

func TestOperatorStations_TouchUpdatesHealthAndLastSeen(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)
	id, _ := db.CreateOperatorStation(stations.Input{
		ProcessID: pid, Name: "S", Enabled: true,
	})

	testutil.MustNoErr(t, db.TouchOperatorStation(id, "ok"), "touch")
	got, _ := db.GetOperatorStation(id)
	if got.HealthStatus != "ok" {
		t.Errorf("health = %q", got.HealthStatus)
	}
	if got.LastSeenAt == nil {
		t.Error("last_seen_at should be populated")
	}
}

func TestOperatorStations_MoveUpDown(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)
	a, _ := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "A"})
	b, _ := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "B"})
	c, _ := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "C"})

	// Initial sequences: A=1, B=2, C=3.

	// Move B up → swap with A (seq 2 <-> 1).
	testutil.MustNoErr(t, db.MoveOperatorStation(b, "up"), "move up")
	sa, _ := db.GetOperatorStation(a)
	sb, _ := db.GetOperatorStation(b)
	if sa.Sequence != 2 || sb.Sequence != 1 {
		t.Errorf("after up: a=%d b=%d, want 2,1", sa.Sequence, sb.Sequence)
	}

	// Move C up → swap with A (now at seq 2).
	testutil.MustNoErr(t, db.MoveOperatorStation(c, "up"), "move up 2")
	sa2, _ := db.GetOperatorStation(a)
	sc, _ := db.GetOperatorStation(c)
	if sa2.Sequence != 3 || sc.Sequence != 2 {
		t.Errorf("after 2nd up: a=%d c=%d", sa2.Sequence, sc.Sequence)
	}

	// Move at the edge is a no-op (no error).
	testutil.MustNoErr(t, db.MoveOperatorStation(b, "up"), "no-op up")
	testutil.MustNoErr(t, db.MoveOperatorStation(a, "down"), "no-op down")

	// down works too
	testutil.MustNoErr(t, db.MoveOperatorStation(b, "down"), "move down")
}

// ============================================================================
// process_nodes.go
// ============================================================================

func TestProcessNodes_CRUDAndListing(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)
	sid, _ := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "S"})

	// Auto-code, auto-sequence, auto-name-from-core.
	id, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:         pid,
		OperatorStationID: &sid,
		CoreNodeName:      "NODE-A",
		Enabled:           true,
	})
	testutil.MustNoErr(t, err, "create")
	got, err := db.GetProcessNode(id)
	testutil.MustNoErr(t, err, "get")
	if got.Code == "" || got.Name != "NODE-A" || got.Sequence != 1 {
		t.Errorf("auto paths: %+v", got)
	}
	if got.StationName != "S" || got.ProcessName != "P" {
		t.Errorf("joined names: %+v", got)
	}

	// Second node increments sequence.
	id2, _ := db.CreateProcessNode(processes.NodeInput{
		ProcessID: pid, CoreNodeName: "NODE-B", Code: "N-B-explicit", Sequence: 5, Enabled: true,
	})
	got2, _ := db.GetProcessNode(id2)
	if got2.Sequence != 5 {
		t.Errorf("explicit sequence = %d", got2.Sequence)
	}

	// List at multiple scopes.
	all, _ := db.ListProcessNodes()
	if len(all) != 2 {
		t.Errorf("list all = %d", len(all))
	}
	byProc, _ := db.ListProcessNodesByProcess(pid)
	if len(byProc) != 2 {
		t.Errorf("by process = %d", len(byProc))
	}
	byStation, _ := db.ListProcessNodesByStation(sid)
	if len(byStation) != 1 {
		t.Errorf("by station = %d", len(byStation))
	}

	// Update with empty Code/Sequence preserves existing values.
	testutil.MustNoErr(t, db.UpdateProcessNode(id, processes.NodeInput{
		ProcessID: pid, CoreNodeName: "NODE-A", Name: "Renamed", Enabled: true,
	}), "update")
	gotU, _ := db.GetProcessNode(id)
	if gotU.Name != "Renamed" || gotU.Code != got.Code || gotU.Sequence != got.Sequence {
		t.Errorf("preservation after update: %+v (was %+v)", gotU, got)
	}

	testutil.MustNoErr(t, db.DeleteProcessNode(id2), "delete")
	after, _ := db.ListProcessNodes()
	if len(after) != 1 {
		t.Errorf("after delete = %d", len(after))
	}
}

func TestProcessNodes_InvalidStationIDCoercedToNil(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)

	// Pass OperatorStationID pointer to 0 — create should coerce to nil.
	zero := int64(0)
	id, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:         pid,
		OperatorStationID: &zero,
		CoreNodeName:      "N",
		Enabled:           true,
	})
	testutil.MustNoErr(t, err, "create")
	got, _ := db.GetProcessNode(id)
	if got.OperatorStationID != nil {
		t.Errorf("station id = %v, want nil", got.OperatorStationID)
	}
}

// ============================================================================
// process_node_runtime.go
// ============================================================================

func TestProcessNodeRuntime_EnsureGetSet(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)
	nid, _ := db.CreateProcessNode(processes.NodeInput{
		ProcessID: pid, CoreNodeName: "N", Code: "N", Name: "N", Sequence: 1, Enabled: true,
	})

	// First Ensure creates; second returns existing.
	rt1, err := db.EnsureProcessNodeRuntime(nid)
	testutil.MustNoErr(t, err, "ensure first")
	rt2, err := db.EnsureProcessNodeRuntime(nid)
	testutil.MustNoErr(t, err, "ensure second")
	if rt1.ID != rt2.ID {
		t.Errorf("ensure idempotency: id %d vs %d", rt1.ID, rt2.ID)
	}

	// SetProcessNodeRuntime updates claim + uop.
	cid := int64(42)
	testutil.MustNoErr(t, db.SetProcessNodeRuntime(nid, &cid, 75), "set")
	rt, _ := db.GetProcessNodeRuntime(nid)
	if rt.ActiveClaimID == nil || *rt.ActiveClaimID != 42 || rt.RemainingUOPCached != 75 {
		t.Errorf("after set: %+v", rt)
	}

	// UpdateProcessNodeRuntimeOrders.
	a, b := int64(100), int64(200)
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nid, &a, &b), "update orders")
	rt2b, _ := db.GetProcessNodeRuntime(nid)
	if rt2b.ActiveOrderID == nil || *rt2b.ActiveOrderID != 100 ||
		rt2b.StagedOrderID == nil || *rt2b.StagedOrderID != 200 {
		t.Errorf("orders: %+v", rt2b)
	}

	// UpdateProcessNodeUOP
	testutil.MustNoErr(t, db.UpdateProcessNodeUOP(nid, 30), "update uop")
	rt3, _ := db.GetProcessNodeRuntime(nid)
	if rt3.RemainingUOPCached != 30 {
		t.Errorf("uop = %d, want 30", rt3.RemainingUOPCached)
	}

	// SetActivePull
	testutil.MustNoErr(t, db.SetActivePull(nid, true), "set active pull")
	rt4, _ := db.GetProcessNodeRuntime(nid)
	if !rt4.ActivePull {
		t.Error("active_pull should be true")
	}
	db.SetActivePull(nid, false)
	rt5, _ := db.GetProcessNodeRuntime(nid)
	if rt5.ActivePull {
		t.Error("active_pull should be false")
	}
}

// TestProcessNodeRuntime_ClearOrderRefs pins that a dead order clears only its
// own slot. The fixture is a two-robot swap's two legs on one node: with one
// leg dead and the other running, nulling both pointers would strand the live
// leg.
func TestProcessNodeRuntime_ClearOrderRefs(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)
	mk := func(name string) int64 {
		id, _ := db.CreateProcessNode(processes.NodeInput{
			ProcessID: pid, CoreNodeName: name, Code: name, Name: name, Sequence: 1, Enabled: true,
		})
		// The order-pointer writes are bare UPDATEs — the runtime row has
		// to exist first or they silently affect nothing.
		testutil.MustNoErr(t, func() error { _, err := db.EnsureProcessNodeRuntime(id); return err }(), "ensure runtime")
		return id
	}
	nodeA, nodeB := mk("A"), mk("B")

	active, staged, other := int64(2413), int64(2414), int64(9999)
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeA, &active, &staged), "seed A")
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeB, &other, nil), "seed B")

	// Clearing the active leg leaves the staged sibling in place.
	testutil.MustNoErr(t, db.ClearProcessNodeRuntimeOrderRefs(active), "clear active")
	rt, _ := db.GetProcessNodeRuntime(nodeA)
	if rt.ActiveOrderID != nil {
		t.Errorf("active_order_id = %v, want nil (order %d is dead)", *rt.ActiveOrderID, active)
	}
	if rt.StagedOrderID == nil || *rt.StagedOrderID != staged {
		t.Fatalf("staged_order_id = %v, want %d — the surviving swap leg must not be dropped", rt.StagedOrderID, staged)
	}

	// An unrelated node keeps its pointer.
	if rtB, _ := db.GetProcessNodeRuntime(nodeB); rtB.ActiveOrderID == nil || *rtB.ActiveOrderID != other {
		t.Errorf("node B active_order_id = %v, want %d (untouched)", rtB.ActiveOrderID, other)
	}

	// Clearing the staged leg empties the slot.
	testutil.MustNoErr(t, db.ClearProcessNodeRuntimeOrderRefs(staged), "clear staged")
	if rt, _ = db.GetProcessNodeRuntime(nodeA); rt.StagedOrderID != nil {
		t.Errorf("staged_order_id = %v, want nil", *rt.StagedOrderID)
	}

	// Unreferenced id is a no-op, not an error.
	testutil.MustNoErr(t, db.ClearProcessNodeRuntimeOrderRefs(12345), "clear unreferenced")
}

// ============================================================================
// style_node_claims.go
// ============================================================================

func TestStyleNodeClaims_InsertUpdateGetList(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "P", "S")

	// swap_mode is required: a blank is refused, not defaulted.
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: sid, CoreNodeName: "N1", PayloadCode: "PL-1",
	}); !errors.Is(err, protocol.ErrInvalidSwapMode) {
		t.Fatalf("blank swap_mode: want ErrInvalidSwapMode, got %v", err)
	}

	// Insert with an explicit configurable mode (role blank → "consume").
	id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: sid, CoreNodeName: "N1", SwapMode: "single_robot", PayloadCode: "PL-1", InboundStaging: "STG-IN", OutboundStaging: "STG-OUT", OutboundDestination: "STG-DEST",
		InboundSource: "SRC-GROUP",
	})
	testutil.MustNoErr(t, err, "upsert insert")
	got, _ := db.GetStyleNodeClaim(id)
	if got.Role != "consume" || got.SwapMode != "single_robot" {
		t.Errorf("defaults: role=%q swap_mode=%q", got.Role, got.SwapMode)
	}
	if got.Sequence != 1 {
		t.Errorf("auto sequence = %d, want 1", got.Sequence)
	}

	// Second insert on a different node — sequence auto-increments.
	id2, _ := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: sid, CoreNodeName: "N2", Role: "produce", SwapMode: "single_robot", PayloadCode: "PL-2", InboundStaging: "STG-IN", OutboundStaging: "STG-OUT", OutboundDestination: "STG-DEST",
		InboundSource: "SRC-GROUP",
	})
	got2, _ := db.GetStyleNodeClaim(id2)
	if got2.Sequence != 2 {
		t.Errorf("second sequence = %d", got2.Sequence)
	}

	// Upsert on existing (styleID + coreNodeName match) — returns same id, updates fields.
	id3, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: sid, CoreNodeName: "N1", Role: "produce", SwapMode: "single_robot", PayloadCode: "PL-1-v2", InboundStaging: "STG-IN", OutboundStaging: "STG-OUT", OutboundDestination: "STG-DEST",
		AllowedPayloadCodes: []string{"PL-1-v2", "PL-FALLBACK"},
		InboundSource:       "SRC-GROUP",
	})
	testutil.MustNoErr(t, err, "upsert existing")
	if id3 != id {
		t.Errorf("upsert reinsert id %d != original %d", id3, id)
	}
	got3, _ := db.GetStyleNodeClaim(id)
	if got3.Role != "produce" || got3.PayloadCode != "PL-1-v2" {
		t.Errorf("after upsert-update: %+v", got3)
	}
	if len(got3.AllowedPayloadCodes) != 2 {
		t.Errorf("allowed codes = %v", got3.AllowedPayloadCodes)
	}

	// GetByNode
	byNode, err := db.GetStyleNodeClaimByNode(sid, "N1")
	if err != nil || byNode.ID != id {
		t.Errorf("by node: %v %+v", err, byNode)
	}

	// List
	list, _ := db.ListStyleNodeClaims(sid)
	if len(list) != 2 {
		t.Errorf("list = %d", len(list))
	}
}

// TestUpsertClaim_RejectsPressPositionSwapMode pins that UpsertClaim refuses
// press_position (domain.SwapModePressPosition), the in-memory marker of a
// claim synthesized per position: stored, it would read as a configured claim.
func TestUpsertClaim_RejectsPressPositionSwapMode(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "P", "S")

	_, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: sid, CoreNodeName: "N", SwapMode: "press_position", PayloadCode: "PL",
	})
	if err == nil {
		t.Fatal("expected error for swap_mode=press_position; got nil")
	}
	if !strings.Contains(err.Error(), "press_position") {
		t.Errorf("err = %q, want it to name the rejected swap_mode", err)
	}
}

// TestUpsertClaim_RejectsUnknownSwapMode pins that a swap_mode outside the
// allowlist (a typo, a stale import) is refused at save, so the planner does
// not meet it.
func TestUpsertClaim_RejectsUnknownSwapMode(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "PU", "SU")

	_, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: sid, CoreNodeName: "N", SwapMode: "does_not_exist", PayloadCode: "PL",
	})
	if err == nil {
		t.Fatal("expected error for unknown swap_mode")
	}
}

// TestStyleNodeClaims_ManualSwapCannotBePersisted pins that UpsertClaim
// refuses a manual_swap claim, with an outbound destination and without, with
// ErrInvalidSwapMode (the HTTP layer's 400), and stores no row. Core owns
// loader configuration (Loader.SynthClaim), so a stored loader claim would be
// a second authority. The allowlist refuses both shapes before UpsertClaim's
// loader arm, which no input reaches.
func TestStyleNodeClaims_ManualSwapCannotBePersisted(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "P", "S")

	for _, tc := range []struct {
		name string
		in   processes.NodeClaimInput
	}{
		{"without outbound_destination", processes.NodeClaimInput{
			StyleID: sid, CoreNodeName: "N", SwapMode: "manual_swap", PayloadCode: "PL",
		}},
		{"with outbound_destination", processes.NodeClaimInput{
			StyleID: sid, CoreNodeName: "N", SwapMode: "manual_swap", PayloadCode: "PL",
			OutboundDestination: "DEST", AutoConfirm: false,
		}},
	} {
		_, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, tc.in)
		if err == nil {
			t.Fatalf("%s: manual_swap must not persist — a stored loader claim is a second "+
				"authority for config Core owns", tc.name)
		}
		if !errors.Is(err, protocol.ErrInvalidSwapMode) {
			t.Errorf("%s: want ErrInvalidSwapMode (the 400 path), got %v", tc.name, err)
		}
	}

	var stored int
	testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM style_node_claims WHERE swap_mode='manual_swap'`).Scan(&stored), "count")
	if stored != 0 {
		t.Errorf("a refused upsert left %d manual_swap row(s) behind", stored)
	}
}

func TestStyleNodeClaims_AllowedPayloads(t *testing.T) {
	t.Parallel()
	claim := &processes.NodeClaim{}
	if got := claim.AllowedPayloads(); got != nil {
		t.Errorf("empty claim: %v, want nil", got)
	}

	claim.PayloadCode = "PL-PRIMARY"
	got := claim.AllowedPayloads()
	if len(got) != 1 || got[0] != "PL-PRIMARY" {
		t.Errorf("primary-only: %v", got)
	}

	claim.AllowedPayloadCodes = []string{"A", "B"}
	got = claim.AllowedPayloads()
	if len(got) != 2 || got[0] != "A" || got[1] != "B" {
		t.Errorf("explicit list: %v", got)
	}
}

// TestStyleNodeClaims_LinesideSoftThreshold_Roundtrip pins that
// lineside_soft_threshold round-trips through insert, update, get and
// get-by-node: 0 ("off") by default, an explicit value kept on both writes.
func TestStyleNodeClaims_LinesideSoftThreshold_Roundtrip(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "P", "S")

	// Default (unset) persists as 0.
	id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: sid, CoreNodeName: "N1", SwapMode: "single_robot", PayloadCode: "PL", InboundStaging: "STG-IN", OutboundStaging: "STG-OUT", OutboundDestination: "STG-DEST",
		InboundSource: "SRC-GROUP",
	})
	testutil.MustNoErr(t, err, "insert default")
	got, _ := db.GetStyleNodeClaim(id)
	if got.LinesideSoftThreshold != 0 {
		t.Errorf("default LinesideSoftThreshold = %d, want 0", got.LinesideSoftThreshold)
	}

	// Explicit value on update survives.
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: sid, CoreNodeName: "N1", SwapMode: "single_robot", PayloadCode: "PL", InboundStaging: "STG-IN", OutboundStaging: "STG-OUT", OutboundDestination: "STG-DEST",
		LinesideSoftThreshold: 12,
		InboundSource:         "SRC-GROUP",
	}); err != nil {
		t.Fatalf("update with threshold: %v", err)
	}
	got, _ = db.GetStyleNodeClaim(id)
	if got.LinesideSoftThreshold != 12 {
		t.Errorf("after update: LinesideSoftThreshold = %d, want 12", got.LinesideSoftThreshold)
	}

	// Verified via GetByNode too (same scanner, but covers the second read path).
	byNode, _ := db.GetStyleNodeClaimByNode(sid, "N1")
	if byNode.LinesideSoftThreshold != 12 {
		t.Errorf("GetByNode: LinesideSoftThreshold = %d, want 12", byNode.LinesideSoftThreshold)
	}

	// Explicit value on fresh insert (different node) also survives.
	id2, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: sid, CoreNodeName: "N2", SwapMode: "single_robot", PayloadCode: "PL2", InboundStaging: "STG-IN", OutboundStaging: "STG-OUT", OutboundDestination: "STG-DEST",
		LinesideSoftThreshold: 5,
		InboundSource:         "SRC-GROUP",
	})
	testutil.MustNoErr(t, err, "insert with threshold")
	got2, _ := db.GetStyleNodeClaim(id2)
	if got2.LinesideSoftThreshold != 5 {
		t.Errorf("fresh insert: LinesideSoftThreshold = %d, want 5", got2.LinesideSoftThreshold)
	}
}

func TestStyleNodeClaims_Delete(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "P", "S")
	id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: sid, CoreNodeName: "N", SwapMode: "single_robot", PayloadCode: "PL", InboundStaging: "STG-IN", OutboundStaging: "STG-OUT", InboundSource: "STG-SRC", OutboundDestination: "STG-DEST",
	})
	testutil.MustNoErr(t, err, "seed")
	testutil.MustNoErr(t, db.DeleteStyleNodeClaim(id), "delete")
	if _, err := db.GetStyleNodeClaim(id); err == nil {
		t.Fatal("expected error after delete")
	}
}

// TestUpsertClaim_EnforcesFlowspec pins the store's per-mode arms
// (modeArmViolation): every swap type is held to its row's required routing
// (domain.RefuseBlankRouting), and a single_robot claim to its whole
// flowspec.Steady row through domain.SteadyViolations, as the API's
// ValidateNodeClaim holds them, so an import cannot store a claim the planner
// refuses. Each refusal names its field; the accepted rows are the positive
// controls.
func TestUpsertClaim_EnforcesFlowspec(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "D4", "D4")
	indexRobot := protocol.RefillByIndexRobot
	refused := []struct {
		name  string
		in    processes.NodeClaimInput
		field flowspec.Field
	}{
		{
			// Both stagings or neither: one set is refused on the blank one.
			name: "single_robot_one_staging",
			in: processes.NodeClaimInput{StyleID: sid, CoreNodeName: "SR-ONE", SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PL",
				OutboundStaging: "OUT", OutboundDestination: "OD", InboundSource: "SRC"},
			field: flowspec.InboundStaging,
		},
		{
			name: "single_robot_no_staging_kept_spot",
			in: processes.NodeClaimInput{StyleID: sid, CoreNodeName: "SR-KEPT", SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PL",
				OutboundDestination: "OD", InboundSource: "SRC", KeepStagedNode: domain.Ptr("SPOT")},
			field: flowspec.InboundStaging,
		},
		{
			name: "single_robot_blank_outbound_destination",
			in: processes.NodeClaimInput{StyleID: sid, CoreNodeName: "SR-NO-OD", SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PL",
				InboundStaging: "IN", OutboundStaging: "OUT", InboundSource: "SRC-GROUP"},
			field: flowspec.OutboundDestination,
		},
		{
			name: "single_robot_index_robot_flip",
			in: processes.NodeClaimInput{StyleID: sid, CoreNodeName: "SR-FLIP", SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PL",
				InboundStaging: "IN", OutboundStaging: "OUT", OutboundDestination: "OD", RefillBy: &indexRobot, InboundSource: "SRC-GROUP"},
			field: flowspec.RefillBy,
		},
		{
			name: "single_robot_paired_node",
			in: processes.NodeClaimInput{StyleID: sid, CoreNodeName: "SR-PAIR", SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PL",
				InboundStaging: "IN", OutboundStaging: "OUT", OutboundDestination: "OD", PairedCoreNode: "B", InboundSource: "SRC-GROUP"},
			field: flowspec.PairedCoreNode,
		},
		{
			// Equal stagings: the new bin and the parked old one on one node.
			name: "single_robot_equal_stagings",
			in: processes.NodeClaimInput{StyleID: sid, CoreNodeName: "SR-EQ", SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PL",
				InboundStaging: "STG", OutboundStaging: "STG", OutboundDestination: "OD", InboundSource: "SRC-GROUP"},
			field: flowspec.OutboundStaging,
		},
		{
			name: "two_robot_blank_outbound_destination",
			in: processes.NodeClaimInput{StyleID: sid, CoreNodeName: "TR-NO-OD", SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PL",
				InboundStaging: "IN", InboundSource: "SRC-GROUP"},
			field: flowspec.OutboundDestination,
		},
		{
			name: "sequential_blank_outbound_destination",
			in: processes.NodeClaimInput{StyleID: sid, CoreNodeName: "SQ-NO-OD", SwapMode: protocol.SwapModeSequential, PayloadCode: "PL",
				InboundSource: "SRC"},
			field: flowspec.OutboundDestination,
		},
		{
			name: "single_robot_blank_inbound_source",
			in: processes.NodeClaimInput{StyleID: sid, CoreNodeName: "SR-NO-SRC", SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PL",
				InboundStaging: "IN", OutboundStaging: "OUT", OutboundDestination: "OD"},
			field: flowspec.InboundSource,
		},
		{
			name: "two_robot_blank_inbound_source",
			in: processes.NodeClaimInput{StyleID: sid, CoreNodeName: "TR-NO-SRC", SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PL",
				InboundStaging: "IN", OutboundDestination: "OD"},
			field: flowspec.InboundSource,
		},
		{
			name: "press_index_blank_inbound_source",
			in: processes.NodeClaimInput{StyleID: sid, CoreNodeName: "PI-NO-SRC", SwapMode: protocol.SwapModeTwoRobotPressIndex, PayloadCode: "PL",
				PairedCoreNode: "PI-B", OutboundDestination: "OD"},
			field: flowspec.InboundSource,
		},
		{
			name: "sequential_blank_inbound_source",
			in: processes.NodeClaimInput{StyleID: sid, CoreNodeName: "SQ-NO-SRC", SwapMode: protocol.SwapModeSequential, PayloadCode: "PL",
				OutboundDestination: "OD"},
			field: flowspec.InboundSource,
		},
		// keep_staged_node is Used by every configurable swap mode, so no row
		// here: the store's refusal by the table answers only for the modes it
		// refuses before asking (simple, manual_swap).
	}
	for _, tc := range refused {
		t.Run("refuses_"+tc.name, func(t *testing.T) {
			_, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, tc.in)
			if err == nil {
				t.Fatalf("stored a %s claim the table refuses on %s", tc.in.SwapMode, tc.field)
			}
			if !strings.Contains(err.Error(), string(tc.field)) {
				t.Errorf("refusal does not name %s: %v", tc.field, err)
			}
		})
	}
	// The positive controls: a complete claim of each stores.
	accepted := []processes.NodeClaimInput{
		{StyleID: sid, CoreNodeName: "SR-OK", SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PL",
			InboundStaging: "IN", OutboundStaging: "OUT", InboundSource: "SRC", OutboundDestination: "OD"},
		// No staging: the direct trip, from its source.
		{StyleID: sid, CoreNodeName: "SR-NOSTG", SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PL",
			OutboundDestination: "OD", InboundSource: "SRC"},
		{StyleID: sid, CoreNodeName: "TR-OK", SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PL",
			InboundStaging: "IN", InboundSource: "SRC", OutboundDestination: "OD"},
	}
	for _, in := range accepted {
		if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in); err != nil {
			t.Errorf("complete %s claim refused: %v", in.SwapMode, err)
		}
	}
}

// TestUpsertClaim_StoresNoPairOnAModeThatNamesNone: the save stores a claim's
// paired position only on a mode whose flowspec row names it
// (two_robot_press_index: its back position; sequential: its partner). A
// two_robot claim sent one stores none, on its insert and on the next save of
// a row stored before the rule; the model of the write (domain.MaterializeClaim)
// says the same. The two modes that pair keep what they were sent. A
// single_robot claim sent one is refused before the rule is asked
// (TestUpsertClaim_EnforcesFlowspec).
func TestUpsertClaim_StoresNoPairOnAModeThatNamesNone(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "PAIRS", "PAIRS")
	for _, tc := range []struct {
		in     processes.NodeClaimInput
		paired string
	}{
		{processes.NodeClaimInput{StyleID: sid, CoreNodeName: "TR", SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PL",
			InboundStaging: "IN", OutboundDestination: "OD", PairedCoreNode: "TR-B", InboundSource: "SRC-GROUP"}, ""},
		{processes.NodeClaimInput{StyleID: sid, CoreNodeName: "PI", SwapMode: protocol.SwapModeTwoRobotPressIndex, PayloadCode: "PL",
			OutboundDestination: "OD", PairedCoreNode: "PI-B", InboundSource: "SRC-GROUP"}, "PI-B"},
		{processes.NodeClaimInput{StyleID: sid, CoreNodeName: "SQ", SwapMode: protocol.SwapModeSequential, PayloadCode: "PL",
			OutboundDestination: "OD", InboundSource: "SRC", PairedCoreNode: "SQ-B"}, "SQ-B"},
	} {
		id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, tc.in)
		testutil.MustNoErr(t, err, string(tc.in.SwapMode)+" save")
		got, err := db.GetStyleNodeClaim(id)
		testutil.MustNoErr(t, err, string(tc.in.SwapMode)+" read")
		if got.PairedCoreNode != tc.paired {
			t.Errorf("%s sent %q: stored %q, want %q", tc.in.SwapMode, tc.in.PairedCoreNode, got.PairedCoreNode, tc.paired)
		}
		if m := domain.MaterializeClaim(tc.in, nil); m.PairedCoreNode != tc.paired {
			t.Errorf("%s: the model of the write (MaterializeClaim) holds %q, want %q", tc.in.SwapMode,
				m.PairedCoreNode, tc.paired)
		}
	}
	// A row stored before the rule, re-saved whole (every column echoed).
	_, err := db.Exec(`UPDATE style_node_claims SET paired_core_node = 'TR-B'
		WHERE style_id = ? AND core_node_name = 'TR'`, sid)
	testutil.MustNoErr(t, err, "a stale row")
	stale, err := db.GetStyleNodeClaimByNode(sid, "TR")
	testutil.MustNoErr(t, err, "read the stale row")
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, domain.InputFromClaim(*stale))
	testutil.MustNoErr(t, err, "re-save the stale row")
	if again, err := db.GetStyleNodeClaimByNode(sid, "TR"); err != nil || again.PairedCoreNode != "" {
		t.Errorf("a stale two_robot row re-saved holds %+v (%v), want no paired position", again, err)
	}
}

// TestUpsertClaim_AnUpdateCannotLeaveOutAndBackWithNowhereToGo: an update that
// blanks a claim's outbound staging and says nothing about its carry-over
// (absent means untouched, updateClaim) must not leave a stored Out and back
// with no "Out and back to": the plan would fall back to Fresh bin and nobody
// would be told. The store door reads the stored disposition beside the row's
// other prior columns, in one statement, and refuses as it does a blank
// written with Out and back named (the shared save golden's out_and_back_blank
// rows). Naming another carry-over with it saves.
func TestUpsertClaim_AnUpdateCannotLeaveOutAndBackWithNowhereToGo(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "OAB", "OAB")
	marks := []string{"OAB-L"}
	outAndBack := domain.CarryoverOutboundStaging
	_, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{StyleID: sid, CoreNodeName: "OAB-L",
		SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PL", InboundStaging: "IN", OutboundStaging: "OUT",
		OutboundDestination: "OD", ChangeoverEvacNodes: &marks, ChangeoverCarryoverDisposition: &outAndBack, InboundSource: "SRC-GROUP"})
	testutil.MustNoErr(t, err, "a 2-Robot Swap with Out and back to OUT")

	blanked := processes.NodeClaimInput{StyleID: sid, CoreNodeName: "OAB-L", SwapMode: protocol.SwapModeTwoRobot,
		PayloadCode: "PL", InboundStaging: "IN", OutboundDestination: "OD", InboundSource: "SRC-GROUP"}
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, blanked); err == nil ||
		!strings.Contains(err.Error(), "changeover_carryover_disposition") {
		t.Errorf("an update blanking the outbound staging under a stored Out and back = %v, want refused on changeover_carryover_disposition", err)
	}
	if got, err := db.GetStyleNodeClaimByNode(sid, "OAB-L"); err != nil || got.OutboundStaging != "OUT" {
		t.Errorf("after the refused update the claim holds outbound staging %q (%v), want OUT", got.OutboundStaging, err)
	}

	replace := domain.CarryoverReplace
	blanked.ChangeoverCarryoverDisposition = &replace
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, blanked)
	testutil.MustNoErr(t, err, "the same update naming Fresh bin")
}

// TestUpsertClaim_ANodeAnotherStationClaims: one node, one station. A claim
// whose own or paired position Core's list marks as another station's
// (protocol.NodeInfo.ClaimedBy) is refused at the store door, whichever door
// it came through, with the sentence naming the node and the station, and
// nothing is written. A node a live claim of this Edge already names is not
// refused (a double claim made before the rule, or by an admin or a direct
// edit, stays editable, and another style of this Edge may name the node); a
// retired one does not count. A group, a node nobody else claims, and a list
// from a Core that sends no claimed_by refuse nothing.
func TestUpsertClaim_ANodeAnotherStationClaims(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, sid := seedProcessStyle(t, db, "HELD", "HELD")
	list := map[string]protocol.NodeInfo{}
	for _, n := range []protocol.NodeInfo{
		{Name: "HELD-N", ClaimedBy: "Line A"}, {Name: "HELD-P", ClaimedBy: "Line A, Line C"},
		{Name: "HELD-G", NodeType: protocol.NodeClassNGRP, ClaimedBy: "Line A"},
		{Name: "FREE-N"}, {Name: "FREE-P"}, {Name: "SRC"}, {Name: "OD"},
	} {
		list[n.Name] = n
	}
	kinds := domain.CoreNodeKindsOf(list, nil, false)
	claim := func(style int64, node, pair string) processes.NodeClaimInput {
		return processes.NodeClaimInput{StyleID: style, CoreNodeName: node, SwapMode: protocol.SwapModeSequential,
			PayloadCode: "PL", OutboundDestination: "OD", InboundSource: "SRC", PairedCoreNode: pair}
	}
	refused := func(node, holder string) string {
		return node + " is claimed by " + holder + ". A node may be claimed by one station only: " +
			"pick another node, or remove the claim on " + holder + " first."
	}
	written := func(style int64, node string) bool {
		_, err := db.GetStyleNodeClaimByNode(style, node)
		return err == nil
	}

	for _, tc := range []struct{ node, pair, want string }{
		{"HELD-N", "", refused("HELD-N", "Line A")},
		{"FREE-N", "HELD-P", refused("HELD-P", "Line A, Line C")},
	} {
		_, err := db.UpsertStyleNodeClaim(kinds, claim(sid, tc.node, tc.pair))
		if err == nil || err.Error() != tc.want {
			t.Errorf("a claim on %s paired with %q = %v, want refused: %q", tc.node, tc.pair, err, tc.want)
		}
		if written(sid, tc.node) {
			t.Errorf("the refused claim on %s was written", tc.node)
		}
	}
	for _, node := range []string{"FREE-N", "HELD-G"} {
		_, err := db.UpsertStyleNodeClaim(kinds, claim(sid, node, ""))
		testutil.MustNoErr(t, err, "a claim on "+node)
	}
	_, err := db.UpsertStyleNodeClaim(kinds, claim(sid, "FREE-P", "FREE-N"))
	testutil.MustNoErr(t, err, "a claim paired with a node nobody else claims")

	// A double claim made before the rule: re-saved through the door, and
	// another style of this Edge naming the node, both stand.
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, claim(sid, "HELD-N", ""))
	testutil.MustNoErr(t, err, "a claim written as a v0.21.1 Edge writes it")
	_, err = db.UpsertStyleNodeClaim(kinds, claim(sid, "HELD-N", ""))
	testutil.MustNoErr(t, err, "a re-save of a double claim made before the rule")
	other, err := db.CreateStyle("HELD-2", "", pid)
	testutil.MustNoErr(t, err, "another style")
	_, err = db.UpsertStyleNodeClaim(kinds, claim(other, "HELD-N", ""))
	testutil.MustNoErr(t, err, "another style of this Edge on a node this Edge claims")

	// Once this Edge's styles on the node are retired, the node is the other
	// station's alone.
	testutil.MustNoErr(t, db.DeleteStyle(sid), "retire the first style")
	testutil.MustNoErr(t, db.DeleteStyle(other), "retire the second style")
	third, err := db.CreateStyle("HELD-3", "", pid)
	testutil.MustNoErr(t, err, "a third style")
	if _, err := db.UpsertStyleNodeClaim(kinds, claim(third, "HELD-N", "")); err == nil {
		t.Error("a claim on HELD-N once this Edge's claims on it were retired was accepted, want refused")
	}

	// A Core that sends no claimed_by marks nothing: the same claim saves.
	delete(list, "HELD-N")
	list["HELD-N"] = protocol.NodeInfo{Name: "HELD-N"}
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKindsOf(list, nil, false), claim(third, "HELD-N", ""))
	testutil.MustNoErr(t, err, "a claim against a list that marks nobody")
}

// TestFedShapeIsTheDependentPositions_ThroughTheSave: over the shared table
// (shared/fedshape), each case's claims saved through the store under the
// mode the Edge runs it in, the shape Core reads (domain.FedShape, the Go twin
// of bins.FedClaimSQL, both held to the same table) and the Edge chain's
// mode-gated positions (NodeClaim.DependentPositions) give the case's answer.
// The table's row is what the save stores: its stale case is a two_robot claim
// sent a paired position, which the save drops (NodeClaimInput.SavedPair).
//
// ADDING A CASE to the table: name the mode the Edge saves it under in
// edgeMode; a case with none fails here.
func TestFedShapeIsTheDependentPositions_ThroughTheSave(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	edgeMode := map[string]protocol.SwapMode{
		"two-position":                        protocol.SwapModeTwoRobotPressIndex,
		"sequential":                          protocol.SwapModeSequential,
		"consume":                             protocol.SwapModeTwoRobotPressIndex,
		"blank paired":                        protocol.SwapModeTwoRobot,
		"stale paired, as the save stores it": protocol.SwapModeTwoRobot,
	}
	// What the writer sent the stale case's claim, before the save.
	sent := map[string]string{"stale paired, as the save stores it": "OUT"}
	for i, c := range fedshape.MustLoad() {
		mode, ok := edgeMode[c.Name]
		if !ok {
			t.Errorf("%s: no Edge mode for this case; name the mode it is saved under in edgeMode", c.Name)
			continue
		}
		_, sid := seedProcessStyle(t, db, fmt.Sprintf("FSV-%d", i), fmt.Sprintf("FSV-%d", i))
		for _, cl := range c.Claims {
			in := processes.NodeClaimInput{StyleID: sid, CoreNodeName: cl.Node, Role: protocol.ClaimRole(cl.Role),
				SwapMode: mode, PayloadCode: "FSV-PART", InboundSource: "FSV-SRC", OutboundDestination: "FSV-OD",
				PairedCoreNode: cl.Paired}
			if mode == protocol.SwapModeTwoRobot {
				in.InboundStaging = "FSV-IN"
			}
			if p, ok := sent[c.Name]; ok && cl.Node == c.Ask {
				in.PairedCoreNode = p
			}
			_, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
			testutil.MustNoErr(t, err, c.Name+": save "+cl.Node)
		}
		stored, err := db.ListStyleNodeClaims(sid)
		testutil.MustNoErr(t, err, c.Name+": read back")
		byNode := map[string]processes.NodeClaim{}
		for _, s := range stored {
			byNode[s.CoreNodeName] = s
		}
		ask, row := byNode[c.Ask], c.AskClaim()
		if ask.PairedCoreNode != row.Paired {
			t.Errorf("%s: the save stored %q, the table's row is %q", c.Name, ask.PairedCoreNode, row.Paired)
		}
		fed := domain.FedShape(ask.PairedCoreNode, domain.PairedClaimed(&ask, byNode))
		dependent := len(ask.DependentPositions()) > 0
		if fed != c.WantFed || dependent != c.WantFed {
			t.Errorf("%s (%s): FedShape = %v, DependentPositions = %v, want both %v\nwhy this case exists: %s",
				c.Name, mode, fed, ask.DependentPositions(), c.WantFed, c.Why)
		}
	}
}

// ============================================================================
// styles.go — CloneStyle
// ============================================================================

// TestCloneStyle_CopiesClaimsVerbatim pins that a clone copies each claim onto
// the new style with its choreography (paired node, outbound destination), its
// part and its carry-over answer.
//
// Scar: the clone's column list once left out the carry-over answer, so every
// clone of a keep_lineside press came back as replace.
func TestCloneStyle_CopiesClaimsVerbatim(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, baseID := seedProcessStyle(t, db, "PRESS", "BASE")

	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: baseID, CoreNodeName: "IN", Role: "consume", SwapMode: "single_robot", PayloadCode: "RAW-1", UOPCapacity: 100, InboundStaging: "STG-IN", OutboundStaging: "STG-OUT", OutboundDestination: "STG-DEST",
		InboundSource: "SRC-GROUP",
	}); err != nil {
		t.Fatalf("seed consume claim: %v", err)
	}
	// A press-index produce claim, with the choreography and the carry-over.
	keep := domain.CarryoverKeepLineside
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: baseID, CoreNodeName: "OUT_L", Role: "produce", SwapMode: "two_robot_press_index",
		PayloadCode: "FIN-1L", UOPCapacity: 40, PairedCoreNode: "OUT_L_B", OutboundDestination: "SMN",
		ChangeoverCarryoverDisposition: &keep,
		InboundSource:                  "SRC-GROUP",
	}); err != nil {
		t.Fatalf("seed produce claim: %v", err)
	}

	newID, err := db.CloneStyle(domain.CoreNodeKinds{}, baseID, "CLONE", "cloned", "tester")
	testutil.MustNoErr(t, err, "clone")
	if newID == baseID {
		t.Fatal("clone returned the base style id")
	}
	cl, _ := db.GetStyle(newID)
	if cl == nil || cl.ProcessID != pid {
		t.Fatalf("clone process_id mismatch: %+v want %d", cl, pid)
	}

	claims, _ := db.ListStyleNodeClaims(newID)
	if len(claims) != 2 {
		t.Fatalf("clone claim count = %d, want 2", len(claims))
	}
	for _, c := range claims {
		if c.StyleID != newID {
			t.Errorf("copied claim has style_id %d, want new %d", c.StyleID, newID)
		}
	}
	out, err := db.GetStyleNodeClaimByNode(newID, "OUT_L")
	testutil.MustNoErr(t, err, "get cloned OUT_L")
	if out.SwapMode != "two_robot_press_index" || out.PairedCoreNode != "OUT_L_B" || out.OutboundDestination != "SMN" {
		t.Errorf("press-index choreography not copied verbatim: %+v", out)
	}
	// Capacity is not a copied column: it is resolved from the payload
	// catalog, so it follows the payload the clone copies.
	if out.PayloadCode != "FIN-1L" {
		t.Errorf("payload not copied: %+v", out)
	}
	if out.ChangeoverCarryoverDisposition != domain.CarryoverKeepLineside {
		t.Errorf("changeover_carryover_disposition not copied: got %q, want %q (clone reset the cell's carry-over to the column default)",
			out.ChangeoverCarryoverDisposition, domain.CarryoverKeepLineside)
	}
}

// TestCloneStyle_LeavesWithheldConfigurationBehind pins the copy's filter
// (notLoaderClaim): the copy's INSERT never meets UpsertClaim, so a stored
// manual_swap claim, which UpsertClaim refuses and the first loader sync
// quarantines, is left behind rather than reach a new style. The kept spare
// is copied: the clone is in the same process, and the dedicated-spot check
// at the end of the clone's transaction allows a spot across its styles.
func TestCloneStyle_LeavesWithheldConfigurationBehind(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, baseID := seedProcessStyle(t, db, "PRESS", "BASE")

	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: baseID, CoreNodeName: "LINE", Role: "consume", SwapMode: "single_robot", PayloadCode: "RAW-1", UOPCapacity: 100,
		// Required at save: the seed satisfies the mode, so the copy is the
		// only thing under test.
		InboundStaging: "LINE-IN", OutboundStaging: "LINE-OUT", OutboundDestination: "LINE-DEST",
		KeepStagedNode: domain.Ptr("LINE-IN"),
		InboundSource:  "SRC-GROUP",
	}); err != nil {
		t.Fatalf("seed line claim: %v", err)
	}
	// A stored loader claim, as one survives until its Edge's first loader sync.
	if _, err := upsertClaimRetiredMode(t, db, processes.NodeClaimInput{
		StyleID: baseID, CoreNodeName: "LOADER", Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeManualSwap, PayloadCode: "RAW-1", UOPCapacity: 500, OutboundDestination: "OUT",
	}); err != nil {
		t.Fatalf("seed loader claim: %v", err)
	}

	newID, err := db.CloneStyle(domain.CoreNodeKinds{}, baseID, "CLONE", "cloned", "tester")
	testutil.MustNoErr(t, err, "clone")
	claims, err := db.ListStyleNodeClaims(newID)
	testutil.MustNoErr(t, err, "list cloned claims")
	foundLine := false
	for _, c := range claims {
		switch c.CoreNodeName {
		case "LINE":
			foundLine = true
			if c.KeepStagedNode != "LINE-IN" {
				t.Errorf("the clone's LINE claim lost its kept spare: keep_staged_node %q", c.KeepStagedNode)
			}
		case "LOADER":
			t.Errorf("the clone carries the stored loader claim (swap_mode %q) — a second authority for "+
				"loader configuration Core owns, on a style the quarantine has never seen", c.SwapMode)
		}
	}
	if !foundLine {
		t.Fatal("the clone lost its LINE claim — only the loader claim is to be left behind")
	}
}

// TestABlankSource_NoDoorSpreadsIt: a line's row saved before the save asked
// for a source is refused by the two doors that write a style without meeting
// UpsertClaim, whether or not Core's node list is heard: the copy of its style
// and the restore of it, each naming the position and the field. A stored
// loader row, whose source is Core's to say, stops neither. With the source
// filled in both go.
func TestABlankSource_NoDoorSpreadsIt(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	_, baseID := seedProcessStyle(t, db, "LINE-P", "BASE")
	_, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: baseID, CoreNodeName: "LINE", Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "RAW-1",
		InboundStaging: "LINE-IN", InboundSource: "LINE-SRC", OutboundDestination: "LINE-DEST",
	})
	testutil.MustNoErr(t, err, "seed the line's claim")
	_, err = upsertClaimRetiredMode(t, db, processes.NodeClaimInput{
		StyleID: baseID, CoreNodeName: "LOADER", Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeManualSwap, PayloadCode: "RAW-1", OutboundDestination: "OUT",
	})
	testutil.MustNoErr(t, err, "seed a stored loader claim")
	source := func(v string) {
		t.Helper()
		_, err := db.Exec(`UPDATE style_node_claims SET inbound_source = ? WHERE core_node_name = 'LINE' AND style_id = ?`, v, baseID)
		testutil.MustNoErr(t, err, "the line's source")
	}
	doors := []struct {
		name string
		do   func(name string) error
	}{
		{"the copy", func(name string) error {
			_, err := db.CloneStyle(domain.CoreNodeKinds{}, baseID, name, "", "tester")
			return err
		}},
		{"the restore", func(string) error {
			testutil.MustNoErr(t, db.DeleteStyle(baseID), "delete the style")
			return db.RestoreStyle(domain.CoreNodeKinds{}, baseID)
		}},
	}
	for _, d := range doors {
		source("")
		err := d.do("COPY-BLANK")
		if want := `style "BASE", claim at LINE: inbound_source: 2‑Robot Swap requires an inbound source`; err == nil || err.Error() != want {
			t.Errorf("%s of a style with a blank source = %v\n  want %q", d.name, err, want)
		}
		source("LINE-SRC")
		testutil.MustNoErr(t, d.do("COPY-OK"), d.name+" with the source filled in")
	}
}

func TestGetProcessNodeByCoreNodeName(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, _ := db.CreateProcess("P", "", "", "", false)
	sid, _ := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "S"})

	id, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:         pid,
		OperatorStationID: &sid,
		CoreNodeName:      "ALN_001",
		Enabled:           true,
	})
	testutil.MustNoErr(t, err, "create node")

	got, err := db.GetProcessNodeByCoreNodeName("ALN_001")
	testutil.MustNoErr(t, err, "GetProcessNodeByCoreNodeName(ALN_001)")
	if got.ID != id {
		t.Errorf("ID = %d, want %d", got.ID, id)
	}
	if got.CoreNodeName != "ALN_001" {
		t.Errorf("CoreNodeName = %q, want %q", got.CoreNodeName, "ALN_001")
	}

	_, err = db.GetProcessNodeByCoreNodeName("NOEXIST")
	if err == nil {
		t.Fatal("expected error for unknown core_node_name, got nil")
	}
}

// TestReconciliationAnomalies_MaterialWaitGetsTheLongerBound pins the anomaly
// board's two bounds through the store door (docs/sweeps-and-monitors.md,
// "Edge — the anomaly board's staleness bounds"): a material wait is stuck
// after two hours, every other live row after thirty minutes, keyed on
// queue_code; the pending order with the code and the queued one without are
// the cases a bound keyed on the status rung gets wrong.
//
// Scar: at Springfield a waiting order was in neither the sweep set nor the
// anomaly set, so duplicate orders piled up at one window for hours and the
// system reported nothing; that is why a waiting order is on the board.
func TestReconciliationAnomalies_MaterialWaitGetsTheLongerBound(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)

	mk := func(uuid, status, code string, age time.Duration) int64 {
		id, err := db.CreateOrder(uuid, "retrieve", nil, false, 1, "", "", "", protocol.Height{}, false, "CODE", "", "")
		if err != nil {
			t.Fatalf("create %s: %v", uuid, err)
		}
		if err := db.UpdateOrderStatus(id, status); err != nil {
			t.Fatalf("status %s: %v", uuid, err)
		}
		old := time.Now().UTC().Add(-age).Format("2006-01-02 15:04:05")
		if _, err := db.Exec(`UPDATE orders SET updated_at=?, queue_code=? WHERE id=?`, old, code, id); err != nil {
			t.Fatalf("backdate %s: %v", uuid, err)
		}
		return id
	}

	const material = string(protocol.QueueWaitingForMaterial)

	youngMaterial := mk("m-young", "queued", material, 1*time.Hour) // under 2h — must stay quiet
	oldMaterial := mk("m-old", "queued", material, 3*time.Hour)     // over 2h  — must be flagged
	submitted := mk("s-old", "submitted", "", 1*time.Hour)          // 30m bound still applies
	// The two a rung-keyed bound gets wrong, one in each direction.
	pendingMaterial := mk("p-mat", "pending", material, 1*time.Hour)
	queuedNoCode := mk("q-bare", "queued", "", 1*time.Hour)

	anomalies, err := db.ListReconciliationAnomalies()
	testutil.MustNoErr(t, err, "list")
	flagged := map[int64]bool{}
	for _, a := range anomalies {
		if a.Issue == "active_order_stuck" && a.OrderID != nil {
			flagged[*a.OrderID] = true
		}
	}

	if flagged[youngMaterial] {
		t.Error("an order waiting 1h on material was flagged; waiting for a part is what the longer bound is FOR, and a board that fires on ordinary material churn gets ignored")
	}
	if !flagged[oldMaterial] {
		t.Error("an order wedged 3h on material raised nothing — this is the SPR hole: no sweep covers a waiting order, so this anomaly is the only thing that reports it")
	}
	if !flagged[submitted] {
		t.Error("a non-waiting order stale for 1h was not flagged; the longer bound must apply to material waits ONLY, not widen to every row")
	}
	if flagged[pendingMaterial] {
		t.Error("a PENDING order carrying a material code was flagged at an hour. The bound used to " +
			"key on the rung and gave the non-queued rung the 30-minute alarm on the grounds that it " +
			"is transient; the code, not the rung, says it is a material wait")
	}
	if !flagged[queuedNoCode] {
		t.Error("a QUEUED order with no queue_code sat an hour and was not flagged. Keyed on the rung " +
			"it got two hours of silence; an order carrying no wait sentence at all is not a material " +
			"wait, and an hour of no progress on one is worth a person's attention")
	}
}

// TestOrders_LatestHistoryTimesForStatus pins the board's wait clock: an
// instant for each order with a history row into the status, none for an
// order that never reached it, and nil for no ids. The clock reads the
// order's history, not orders.updated_at, which every push about an order
// moves, and takes the latest entry (orders.LatestHistoryTimesForStatus): an
// order that queued, went sourcing and queued again is on its second wait.
func TestOrders_LatestHistoryTimesForStatus(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)

	waiting, _ := db.CreateOrder("lh-waiting", "retrieve", nil, false, 1, "", "", "", protocol.Height{}, false, "", "", "")
	other, _ := db.CreateOrder("lh-other", "retrieve", nil, false, 1, "", "", "", protocol.Height{}, false, "", "", "")
	never, _ := db.CreateOrder("lh-never", "retrieve", nil, false, 1, "", "", "", protocol.Height{}, false, "", "", "")

	// Two waits on one order: the second is the one the clock is about.
	testutil.MustNoErr(t, db.InsertOrderHistory(waiting, "pending", "queued", "first wait"), "hist 1")
	testutil.MustNoErr(t, db.InsertOrderHistory(waiting, "queued", "sourcing", "shopping"), "hist 2")
	testutil.MustNoErr(t, db.InsertOrderHistory(waiting, "sourcing", "queued", "second wait"), "hist 3")
	testutil.MustNoErr(t, db.InsertOrderHistory(other, "pending", "queued", "its only wait"), "hist 4")
	testutil.MustNoErr(t, db.InsertOrderHistory(never, "pending", "dispatched", "straight out"), "hist 5")

	got, err := db.LatestOrderHistoryTimesForStatus([]int64{waiting, other, never}, "queued")
	testutil.MustNoErr(t, err, "LatestOrderHistoryTimesForStatus")

	if _, ok := got[waiting]; !ok {
		t.Errorf("the order resting in `queued` has no instant; got %v", got)
	}
	if _, ok := got[other]; !ok {
		t.Errorf("a second queued order was dropped from the batch; got %v", got)
	}
	if _, ok := got[never]; ok {
		t.Errorf("an order that never reached `queued` was given an instant — a clock on it would "+
			"be counting from nothing; got %v", got)
	}

	// The rows above land inside one clock second, so which of the two queued
	// rows won cannot be asserted by value here; this checks all three rows
	// were written.
	rows, err := db.ListOrderHistory(waiting)
	testutil.MustNoErr(t, err, "list history")
	if len(rows) != 3 {
		t.Fatalf("history len = %d, want 3", len(rows))
	}

	if empty, err := db.LatestOrderHistoryTimesForStatus(nil, "queued"); err != nil || empty != nil {
		t.Errorf("empty id list = %v,%v, want nil,nil — no ids is no query", empty, err)
	}
}

// TestOrders_HistoryIsOnTheEnginesClock: an order_history row is stamped on
// the engine's clock (clock.Now), the clock the ledger's rows, the seat's
// identity and its releases are stamped on, so a delivery's time compares with
// them and the board's wait clock reads it against the server's now
// (shared/clock.js serverNow). On a clock away from the wall, as the sim's
// runs, the row reads that clock's second, not the wall's.
//
// serial: it sets the process clock (clock.SetDefault), which every store write stamping a time reads
func TestOrders_HistoryIsOnTheEnginesClock(t *testing.T) {
	db := coverageDB(t)
	id, err := db.CreateOrder("hc-order", "retrieve", nil, false, 1, "", "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, err, "create order")
	prev := clock.Default()
	t.Cleanup(func() { clock.SetDefault(prev) })
	for i, away := range []time.Duration{15 * time.Minute, -15 * time.Minute} {
		at := time.Now().Add(away).UTC().Truncate(time.Second)
		clock.SetDefault(clock.NewManual(at))
		status := fmt.Sprintf("s%d", i)
		testutil.MustNoErr(t, db.InsertOrderHistory(id, "pending", status, "on a clock away from the wall"), "insert history")
		got, err := db.LatestOrderHistoryTimesForStatus([]int64{id}, status)
		testutil.MustNoErr(t, err, "read the row's time")
		if !got[id].Equal(at) {
			t.Errorf("a history row written on a clock %s from the wall reads %s, want the engine's %s",
				away, got[id], at)
		}
	}
}

// TestOrders_LatestHistoryDetailsForStatus pins the orders page's end reason:
// the detail of each order's NEWEST row into the status (row id order, so the
// within-one-second tie the clock test above cannot settle is settled here).
func TestOrders_LatestHistoryDetailsForStatus(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	ended, err := db.CreateOrder("ld-ended", "complex", nil, false, 1, "", "", "", protocol.Height{}, false, "", "", "")
	ended = testutil.Must(t, ended, err, "create ended")
	live, err := db.CreateOrder("ld-live", "complex", nil, false, 1, "", "", "", protocol.Height{}, false, "", "", "")
	live = testutil.Must(t, live, err, "create live")

	testutil.MustNoErr(t, db.InsertOrderHistory(ended, "in_transit", "cancelled", "an earlier word"), "hist 1")
	testutil.MustNoErr(t, db.InsertOrderHistory(ended, "in_transit", "cancelled", "fleet order stopped — RDS error 60009: x"), "hist 2")
	testutil.MustNoErr(t, db.InsertOrderHistory(live, "pending", "queued", "waiting"), "hist 3")

	got, err := db.LatestOrderHistoryDetailsForStatus([]int64{ended, live}, "cancelled")
	got = testutil.Must(t, got, err, "LatestOrderHistoryDetailsForStatus")
	if got[ended] != "fleet order stopped — RDS error 60009: x" {
		t.Errorf("ended order's reason = %q, want the newest cancelled row's detail", got[ended])
	}
	if _, ok := got[live]; ok {
		t.Errorf("an order that never reached cancelled was given a reason: %v", got)
	}
}
