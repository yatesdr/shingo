package store

import (
	"slices"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/schema"
)

// TestV84_IndexesTheActsAndMovesNoRow pins v84 on a v0.24.2 file (v74) whose
// log holds rows of both kinds beside a seat's: every row stays as it was, the
// lookup of an act's rows by its uuid is one search of the index, and
// station_log has a born database's shape. The down step takes the index off
// and leaves the rows, and this build's start puts it back.
func TestV84_IndexesTheActsAndMovesNoRow(t *testing.T) {
	t.Parallel()
	const held = `SELECT era, id, kind, body FROM station_log ORDER BY era, id`
	const lookup = `EXPLAIN QUERY PLAN SELECT id FROM station_log
		WHERE kind IN ('act', 'answer') AND kind = 'answer' AND json_extract(body, '$.act') = 'a1'`
	path := v75Fixture(t)
	raw := rawDB(t, path)
	execAll(t, raw, `DELETE FROM station_log`, `INSERT INTO station_log (era, id, kind, body) VALUES
		(2, 1, 'start', '{"at":"2026-01-02T10:00:00.000000000Z","mark":"m"}'),
		(2, 2, 'count', '{"seat":1,"count":40}'),
		(2, 3, 'act', '{"act":"a1","kind":"bin.count","seat":1}'),
		(2, 4, 'answer', '{"act":"a1","status":200}')`)
	want := queryLines(t, raw, held)
	raw.Close()
	stays := func(when string, indexed bool) {
		t.Helper()
		db := rawDB(t, path)
		defer db.Close()
		if got := queryLines(t, db, held); !slices.Equal(got, want) {
			t.Errorf("%s: the log is %q, want %q", when, got, want)
		}
		plan := strings.Join(queryLines(t, db, lookup), "\n")
		if got := strings.Contains(plan, "idx_station_log_act"); got != indexed {
			t.Errorf("%s: an act's rows are read by %q, by the acts' index %v, want %v", when, plan, got, indexed)
		}
	}
	at := func(v int) {
		t.Helper()
		db, err := openAt(path, v)
		testutil.MustNoErr(t, err, "migrate")
		testutil.MustNoErr(t, db.Close(), "close")
	}
	at(84)
	stays("after v84", true)
	if missing, differs := schema.Compare(v73Cut(schema.ParseShape(schema.Baseline), "station_log"),
		v73Shape(t, path, "station_log")); len(missing)+len(differs) > 0 {
		t.Errorf("v84 does not reach a born database's station_log: missing %q, differs %q", missing, differs)
	}
	testutil.MustNoErr(t, MigrateDown(path, 84), "migrate down 84")
	stays("after down 84", false)
	at(84)
	stays("back on this build", true)
}
