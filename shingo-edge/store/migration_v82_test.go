package store

import (
	"slices"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/schema"
)

// TestV82_EveryStationCounterStays pins v82 on a v0.24.2 file (v74): every
// station counter keeps its tags, readings and publishing, none has a run-out
// yet, and line_counters has a born database's shape. The down step takes the
// column off and leaves the rest, and this build's start puts it back.
func TestV82_EveryStationCounterStays(t *testing.T) {
	t.Parallel()
	const held = `SELECT id, process_id, label, plc_name, tag_name, last_count, last_poll_at, warlink_managed,
		tag_name_2, last_count_2, last_poll_at_2, warlink_managed_2 FROM line_counters ORDER BY id`
	path := v75Fixture(t)
	raw := rawDB(t, path)
	execAll(t, raw, `INSERT INTO line_counters (id, process_id, label, plc_name, tag_name, last_count, last_poll_at, warlink_managed,
			tag_name_2, last_count_2, last_poll_at_2, warlink_managed_2) VALUES
		(3, 1, 'load', 'SYN-PLC', 'Sta010.CNT', 412, '2026-01-02 10:00:00', 1, '', 0, NULL, 0),
		(5, 2, '', 'SYN-PLC', 'Sta020.L', 7, NULL, 0, 'Sta020.R', 9, '2026-01-02 10:01:00', 1)`)
	want := queryLines(t, raw, held)
	raw.Close()
	stays := func(when string, runOuts ...string) {
		t.Helper()
		db := rawDB(t, path)
		defer db.Close()
		if got := queryLines(t, db, held); !slices.Equal(got, want) {
			t.Errorf("%s: the station counters are %q, want %q", when, got, want)
		}
		if runOuts != nil {
			if got := queryLines(t, db, `SELECT deepest_run_out FROM line_counters ORDER BY id`); !slices.Equal(got, runOuts) {
				t.Errorf("%s: their deepest run-outs are %q, want %q", when, got, runOuts)
			}
		}
	}
	at := func(v int) {
		t.Helper()
		db, err := openAt(path, v)
		testutil.MustNoErr(t, err, "migrate")
		testutil.MustNoErr(t, db.Close(), "close")
	}
	at(82)
	stays("after v82", "0", "0")
	if missing, differs := schema.Compare(v73Cut(schema.ParseShape(schema.Baseline), "line_counters"),
		v73Shape(t, path, "line_counters")); len(missing)+len(differs) > 0 {
		t.Errorf("v82 does not reach a born database's line_counters: missing %q, differs %q", missing, differs)
	}
	db := rawDB(t, path)
	execAll(t, db, `UPDATE line_counters SET deepest_run_out = 31 WHERE id = 3`)
	db.Close()
	at(82)
	stays("a second start", "31", "0")
	testutil.MustNoErr(t, MigrateDown(path, 82), "migrate down 82")
	stays("after down 82")
	db = rawDB(t, path)
	if n := queryLines(t, db, v82HasColumn); !slices.Equal(n, []string{"0"}) {
		t.Errorf("deepest_run_out is still there after down 82 (%q)", n)
	}
	db.Close()
	at(82)
	stays("back on this build", "0", "0")
}
