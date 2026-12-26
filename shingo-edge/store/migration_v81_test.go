package store

import (
	"slices"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/schema"
)

// v81Owed is every keeper row's left spots, one line a row in v75Keepers'
// order.
const v81Owed = `SELECT left_spots FROM keeper_states ORDER BY process_node_id, keeper`

// TestV81_EveryHoldStaysAndNoSpotIsOwed pins v81 at the end of the chain a
// v0.24.2 file (v74) runs: every hold v75 moved stays as v75 wrote it, no row
// owes a spot, and keeper_states has a born database's shape. A second run
// changes nothing.
func TestV81_EveryHoldStaysAndNoSpotIsOwed(t *testing.T) {
	t.Parallel()
	path := v75Fixture(t)
	db, err := openAt(path, 81)
	testutil.MustNoErr(t, err, "v81 on the v74 file")
	defer db.Close()
	none := slices.Repeat([]string{"[]"}, 9)
	if got := v75Keepers(t, db.DB); got != v75Moved {
		t.Errorf("the keeper rows after v81:\n%s\nwant as v75 wrote them:\n%s", got, v75Moved)
	}
	if got := queryLines(t, db.DB, v81Owed); !slices.Equal(got, none) {
		t.Errorf("the rows owe %q, want %q", got, none)
	}
	if missing, differs := schema.Compare(v73Cut(schema.ParseShape(schema.Baseline), "keeper_states"),
		v73Shape(t, path, "keeper_states")); len(missing)+len(differs) > 0 {
		t.Errorf("v81 does not reach a born database's keeper_states: missing %q, differs %q", missing, differs)
	}
	execAll(t, db.DB, `UPDATE keeper_states SET left_spots = '["SYN-SPOT9"]' WHERE process_node_id = 7`)
	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin")
	testutil.MustNoErr(t, v81Up(tx), "a second run")
	testutil.MustNoErr(t, tx.Commit(), "commit")
	if got := queryLines(t, db.DB, v81Owed); got[8] != `["SYN-SPOT9"]` {
		t.Errorf("a second run changed what is owed: %q", got)
	}
}

// TestV81_TheDownStepDropsTheColumn pins v81's way back: every hold stays,
// keeper_states has v80's text, and this build's start puts the column back
// with nothing owed.
func TestV81_TheDownStepDropsTheColumn(t *testing.T) {
	t.Parallel()
	const text = `SELECT sql FROM sqlite_master WHERE name = 'keeper_states'`
	path := v75Fixture(t)
	db, err := openAt(path, 80)
	testutil.MustNoErr(t, err, "v80 on the v74 file")
	v80 := queryLines(t, db.DB, text)
	db.Close()
	db, err = openAt(path, 81)
	testutil.MustNoErr(t, err, "v81")
	db.Close()
	testutil.MustNoErr(t, MigrateDown(path, 81), "migrate down 81")
	raw := rawDB(t, path)
	if got := queryLines(t, raw, text); !slices.Equal(got, v80) {
		t.Errorf("keeper_states after down 81:\n%q\nwant v80's:\n%q", got, v80)
	}
	if got := v75Keepers(t, raw); got != v75Moved {
		t.Errorf("the keeper rows after down 81:\n%s\nwant:\n%s", got, v75Moved)
	}
	raw.Close()
	testutil.MustNoErr(t, startEdge(t, path), "this build after down 81")
	if got := queryLines(t, rawDB(t, path), v81Owed); !slices.Equal(got, slices.Repeat([]string{"[]"}, 9)) {
		t.Errorf("the rows owe %q after coming back, want nothing", got)
	}
}
