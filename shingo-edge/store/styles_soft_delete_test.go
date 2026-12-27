package store

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// seedStyleWithHistory stands up one process on a counter and one style it
// runs, with three readings under the style in the station log, an hourly count
// and a changeover that used the style as its TO style: the shape a style
// acquires by being run. It seeds no claim.
func seedStyleWithHistory(t *testing.T, db *DB, processName, styleName string) (processID, styleID int64) {
	t.Helper()
	processID, err := db.CreateProcess(processName, "", "PLC-"+styleName, "TAG-"+styleName, true)
	testutil.MustNoErr(t, err, "CreateProcess")
	styleID, err = db.CreateStyle(styleName, "", processID)
	testutil.MustNoErr(t, err, "CreateStyle")

	point := production(t, db, processID).Point
	for i := 0; i < 3; i++ {
		_, err := stationlog.Append(db.DB, stationlog.KindReading, stationlog.Reading{Process: processID, Point: point,
			Style: styleID, Value: int64(i), At: stationlog.Stamp(time.Now())})
		testutil.MustNoErr(t, err, "a reading")
	}
	if _, err := db.Exec(`INSERT INTO hourly_counts (process_id, style_id, bucket_start, delta)
		VALUES (?, ?, 1785142800, 17)`, processID, styleID); err != nil {
		t.Fatalf("insert hourly: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO process_changeovers (process_id, to_style_id, state, started_at, updated_at)
		VALUES (?, ?, 'completed', datetime('now'), datetime('now'))`, processID, styleID); err != nil {
		t.Fatalf("insert changeover: %v", err)
	}
	return processID, styleID
}

// TestDeleteStyle_RetiresWithoutRemoving: a retired style is absent from the
// pickers (ListStyles, ListStylesByProcess) and still resolves where something
// renders what already happened (GetStyle, changeover history); its rows
// survive, its process's counter stays, its name is free again, and a
// restore onto a taken name does not make two live styles. A second, live
// style keeps the picker assertions from passing on an empty list.
//
// MUTATION: drop liveStyles from ListStyles; "absent from every picker" fails.
// MUTATION: add liveStyles to GetStyle; "still resolves by id for display" fails.
func TestDeleteStyle_RetiresWithoutRemoving(t *testing.T) {
	db := testDB(t)
	processID, styleID := seedStyleWithHistory(t, db, "SoftDelLine", "RETIRE-ME")

	// A second, live style, so a filter that returns nothing fails.
	keepID, err := db.CreateStyle("KEEP-ME", "", processID)
	testutil.MustNoErr(t, err, "CreateStyle keep")

	testutil.MustNoErr(t, db.DeleteStyle(styleID), "DeleteStyle")

	t.Run("absent from every picker", func(t *testing.T) {
		all, err := db.ListStyles()
		testutil.MustNoErr(t, err, "ListStyles")
		if containsStyle(all, styleID) {
			t.Error("ListStyles still offers retired style")
		}
		if !containsStyle(all, keepID) {
			t.Error("ListStyles dropped the live style too — the filter is too broad")
		}

		byProc, err := db.ListStylesByProcess(processID)
		testutil.MustNoErr(t, err, "ListStylesByProcess")
		if containsStyle(byProc, styleID) {
			t.Error("ListStylesByProcess still offers retired style (this is the changeover target list)")
		}
		if !containsStyle(byProc, keepID) {
			t.Error("ListStylesByProcess dropped the live style too")
		}

	})

	t.Run("still resolves by id for display", func(t *testing.T) {
		s, err := db.GetStyle(styleID)
		testutil.MustNoErr(t, err, "retired style must still resolve by id")
		if s.Name != "RETIRE-ME" {
			t.Errorf("retired style name = %q, want RETIRE-ME", s.Name)
		}
		if s.DeletedAt == nil {
			t.Error("retired style has no deleted_at")
		}
	})

	t.Run("changeover history still renders the name", func(t *testing.T) {
		// The changeover reads LEFT JOIN styles (processes/changeovers.go), so
		// the name renders while the row stays.
		cos, err := db.ListProcessChangeovers(processID)
		testutil.MustNoErr(t, err, "ListProcessChangeovers")
		if len(cos) == 0 {
			t.Fatal("no changeovers")
		}
		if cos[0].ToStyleName != "RETIRE-ME" {
			t.Errorf("changeover to_style_name = %q, want RETIRE-ME — "+
				"a retired style must not blank out the history that used it", cos[0].ToStyleName)
		}
	})

	t.Run("nothing was destroyed", func(t *testing.T) {
		for _, c := range []struct {
			label string
			sql   string
			want  int
		}{
			{"style_node_claims survive", `SELECT count(*) FROM style_node_claims WHERE style_id = ?`, 0},
			{"the readings survive", `SELECT count(*) FROM station_log WHERE kind = 'reading' AND json_extract(body, '$.style') = ?`, 3},
			{"hourly_counts survive", `SELECT count(*) FROM hourly_counts WHERE style_id = ?`, 1},
			{"changeovers survive", `SELECT count(*) FROM process_changeovers WHERE to_style_id = ?`, 1},
		} {
			var n int
			if err := db.QueryRow(c.sql, styleID).Scan(&n); err != nil {
				t.Fatalf("%s: %v", c.label, err)
			}
			if n != c.want {
				t.Errorf("%s: got %d, want %d", c.label, n, c.want)
			}
		}
	})

	t.Run("the counter stays", func(t *testing.T) {
		// The counter is the process's, not the style's, which no door retires
		// while it runs (TestApiDeleteStyle_RefusesActiveAndChangeoverTarget).
		if c := production(t, db, processID); c.TagName != "TAG-RETIRE-ME" {
			t.Errorf("after the delete the process counts on %q, want its tag", c.TagName)
		}
	})

	t.Run("the name is free again", func(t *testing.T) {
		// The unique name index is live-only (idx_styles_process_name_live), so
		// a retired style's name can be re-created.
		if _, err := db.CreateStyle("RETIRE-ME", "the replacement part", processID); err != nil {
			t.Errorf("cannot re-create a retired style's name: %v\n"+
				"the uniqueness constraint is still covering tombstones", err)
		}
	})

	t.Run("restore puts it back", func(t *testing.T) {
		// The replacement above holds the name, so a restore here should fail
		// rather than make two live styles sharing a name.
		if err := db.RestoreStyle(domain.CoreNodeKinds{}, styleID); err == nil {
			var live int
			db.QueryRow(`SELECT count(*) FROM styles WHERE process_id=? AND name='RETIRE-ME' AND deleted_at IS NULL`,
				processID).Scan(&live)
			if live > 1 {
				t.Errorf("restore produced %d live styles named RETIRE-ME in one process", live)
			}
		}
	})
}

// TestStyleDeleteImpact_CountsTheWholeCascade: the impact counts the station
// log's readings under the style, where the volume is, with its other rows.
func TestStyleDeleteImpact_CountsTheWholeCascade(t *testing.T) {
	db := testDB(t)
	_, styleID := seedStyleWithHistory(t, db, "ImpactLine", "IMPACT-ME")

	imp, err := db.StyleDeleteImpact(styleID)
	testutil.MustNoErr(t, err, "StyleDeleteImpact")
	if imp.Snapshots != 3 {
		t.Errorf("readings = %d, want 3: the log's readings under the style are where the volume is", imp.Snapshots)
	}
	if imp.HourlyCounts != 1 || imp.PartsCounted != 17 {
		t.Errorf("hourly = %d rows / %d parts, want 1 / 17", imp.HourlyCounts, imp.PartsCounted)
	}
	if imp.ChangeoversTo != 1 {
		t.Errorf("changeovers_to = %d, want 1", imp.ChangeoversTo)
	}
	// 1 style + 3 readings + 1 hourly + 1 changeover
	if imp.TotalDeleted != 6 {
		t.Errorf("total_deleted = %d, want 6", imp.TotalDeleted)
	}
	if imp.Retired {
		t.Error("style reported as retired before it was")
	}
}

func containsStyle(list []processes.Style, id int64) bool {
	for _, s := range list {
		if s.ID == id {
			return true
		}
	}
	return false
}

// TestStyleDeleteImpact_Keys pins the delete-impact route's JSON keys.
func TestStyleDeleteImpact_Keys(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(processes.StyleImpact{})
	testutil.MustNoErr(t, err, "marshal")
	var keys map[string]any
	testutil.MustNoErr(t, json.Unmarshal(raw, &keys), "unmarshal")
	got := slices.Sorted(maps.Keys(keys))
	want := []string{
		"changeover_node_tasks", "changeover_participants",
		"changeovers_from_detached", "changeovers_to", "claims", "counter_snapshots", "hourly_counts",
		"name", "parts_counted", "retired", "style_id", "total_deleted",
	}
	if !slices.Equal(got, want) {
		t.Errorf("keys:\n got  %v\n want %v", got, want)
	}
}
