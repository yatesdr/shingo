//go:build docker

package service_test

import (
	"fmt"
	"testing"

	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/registry"
)

// Station display names — the database half.
//
// The rendering half (a rename changes what a historical order shows, while the
// order's own field does not move) is database-free and lives in
// www/station_name_render_test.go so it runs in the default gate. What needs a
// real database is the other half of the same invariant: that the rename wrote
// ONE COLUMN OF ONE TABLE and that every station-keyed column in the schema is
// still holding the opaque key.

func enroll(t *testing.T, db *store.DB, uid, displayName string) {
	t.Helper()
	if _, err := registry.Enroll(db.DB, uid, displayName); err != nil {
		t.Fatalf("Enroll %s: %v", uid, err)
	}
}

// stationColumns discovers every column whose name holds "station" from the
// catalog rather than a hand-written list, so a column added later is covered
// the day it exists and the set cannot leave one out.
func stationColumns(t *testing.T, db *store.DB) [][2]string {
	t.Helper()
	rows, err := db.DB.Query(`
		SELECT table_name, column_name
		  FROM information_schema.columns
		 WHERE table_schema = 'public' AND column_name LIKE '%station%'
		 ORDER BY table_name, column_name`)
	if err != nil {
		t.Fatalf("census query: %v", err)
	}
	defer rows.Close()

	var out [][2]string
	for rows.Next() {
		var tbl, col string
		if err := rows.Scan(&tbl, &col); err != nil {
			t.Fatalf("census scan: %v", err)
		}
		// edge_registry.display_name, the label's one home, is not in this
		// set; edge_registry.station_uid is, and must not hold the label.
		out = append(out, [2]string{tbl, col})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("census rows: %v", err)
	}
	if len(out) == 0 {
		t.Fatal("census found no station columns at all — the assertion below would " +
			"pass vacuously, which is worse than failing")
	}
	return out
}

// TestStationRename_WritesNoStationKeyedColumn pins that a rename writes the
// label to edge_registry.display_name and to no station-keyed column: it
// renames a station, then asks every column stationColumns finds whether the
// new label reached it, and that the uid still resolves the row.
//
// Scar: the label and the identity were once one column, so renaming a
// station rewrote the key under orders, mission_telemetry, outbox,
// node_stations, cell_targets and the Edge's backup manifest: a plant stop
// caused by typing in a text box. A display_name copied onto a data table
// would bring the same defect back as a cache.
func TestStationRename_WritesNoStationKeyedColumn(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	ns := service.NewNodeService(db)

	const uid = "plant-a.line-1"
	const renamed = "SPRINGFIELD-WELD-CELL-RENAMED"
	enroll(t, db, uid, "SPRINGFIELD / LINE 1")

	cols := stationColumns(t, db)

	ok, err := ns.RenameEdge(uid, renamed)
	if err != nil {
		t.Fatalf("RenameEdge: %v", err)
	}
	if !ok {
		t.Fatal("RenameEdge reported no matching station")
	}

	for _, tc := range cols {
		tbl, col := tc[0], tc[1]
		var n int
		q := fmt.Sprintf(`SELECT count(*) FROM %q WHERE %q::text = $1`, tbl, col)
		if err := db.DB.QueryRow(q, renamed).Scan(&n); err != nil {
			t.Fatalf("%s.%s: %v", tbl, col, err)
		}
		if n != 0 {
			t.Errorf("the display name reached %s.%s in %d row(s) — renaming must write "+
				"edge_registry.display_name and nothing else; a label on a station-keyed "+
				"column is the v66 regression this split exists to prevent", tbl, col, n)
		}
	}

	// And the identity itself is untouched: the row still answers to the uid.
	e, err := ns.GetEdge(uid)
	if err != nil {
		t.Fatalf("GetEdge(%q) after rename: %v — the uid must still resolve the row", uid, err)
	}
	if e.StationUID != uid {
		t.Fatalf("StationUID = %q after a rename, want %q", e.StationUID, uid)
	}
	if e.DisplayName != renamed {
		t.Fatalf("DisplayName = %q, want %q", e.DisplayName, renamed)
	}
}

// TestStationName_RenameIsVisibleWithoutRestart pins that a rename drops the
// resolver's cache: without it every screen shows the old name until Core
// restarts, which reads as "the rename didn't save". It resolves first so a
// stale read is possible.
func TestStationName_RenameIsVisibleWithoutRestart(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	ns := service.NewNodeService(db)

	const uid = "stn-a1b2c3d4e5f6a7b8"
	enroll(t, db, uid, "BEFORE")

	// Resolve first, so the cache is populated and a stale read is possible.
	if got := ns.StationName(uid); got != "BEFORE" {
		t.Fatalf("StationName = %q, want %q", got, "BEFORE")
	}
	if _, err := ns.RenameEdge(uid, "AFTER"); err != nil {
		t.Fatalf("RenameEdge: %v", err)
	}
	if got := ns.StationName(uid); got != "AFTER" {
		t.Fatalf("StationName = %q after rename, want %q — the cache was not invalidated, "+
			"so the new name needs a Core restart to appear", got, "AFTER")
	}
}

// TestStationName_UnknownStationsFallBackToThemselves covers the values that
// are real in production and have no registry row: Core's own synthetic order
// sources, which read as their labels, and the broadcast address and an
// unenrolled station, which read as themselves.
func TestStationName_UnknownStationsFallBackToThemselves(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	ns := service.NewNodeService(db)
	enroll(t, db, "plant-a.line-1", "SPRINGFIELD / LINE 1")

	for station, want := range service.CoreSourceLabels {
		if got := ns.StationName(station); got != want {
			t.Errorf("StationName(%q) = %q, want %q", station, got, want)
		}
	}
	for _, station := range []string{"*", "stn-nope"} {
		if got := ns.StationName(station); got != station {
			t.Errorf("StationName(%q) = %q, want the identity back — an unenrolled "+
				"station must degrade to today's behaviour, not to blank", station, got)
		}
	}
	if got := ns.StationName(""); got != "" {
		t.Errorf("StationName(\"\") = %q, want \"\"", got)
	}
}

// TestStationName_IsUidFormatAgnostic pins that resolution is a whole-string
// lookup: a backfilled 'plant-a.line-1' and two minted shapes resolve alike,
// and StationNames returns a copy that a caller can change without changing
// the cache.
func TestStationName_IsUidFormatAgnostic(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	ns := service.NewNodeService(db)

	want := map[string]string{
		"plant-a.line-1":        "LEGACY BACKFILLED",
		"stn-a1b2c3d4e5f6a7b8":  "MINTED OPAQUE",
		"edge-a1b2c3d4e5f6a7b8": "MINTED ALTERNATE",
	}
	for uid, name := range want {
		enroll(t, db, uid, name)
	}
	for uid, name := range want {
		if got := ns.StationName(uid); got != name {
			t.Errorf("StationName(%q) = %q, want %q", uid, got, name)
		}
	}

	all := ns.StationNames()
	for uid, name := range want {
		if all[uid] != name {
			t.Errorf("StationNames()[%q] = %q, want %q", uid, all[uid], name)
		}
	}

	// The returned map is a copy: mutating it must not corrupt the cache every
	// other in-flight request is reading.
	all["plant-a.line-1"] = "MUTATED"
	if got := ns.StationName("plant-a.line-1"); got != "LEGACY BACKFILLED" {
		t.Fatalf("mutating the StationNames() result changed the resolver: got %q", got)
	}
}
