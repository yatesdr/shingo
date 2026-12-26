package store

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/schema"
)

// v80Fixture is a v79 file with v77Fixture's three orders, the second holding
// an armed intent. inPlace has orders declare pending_intent where the
// baseline did to v79, comment and all; otherwise the column is the last one,
// as an ALTER leaves it.
func v80Fixture(t *testing.T, inPlace bool) string {
	t.Helper()
	path := v77Fixture(t)
	db, err := openAt(path, 79)
	testutil.MustNoErr(t, err, "v79 on the v76 file")
	db.Close()
	raw := rawDB(t, path)
	if inPlace {
		const after = "    cell_left_at    TEXT,\n"
		tx, err := raw.Begin()
		testutil.MustNoErr(t, err, "begin")
		_, err = tx.Exec(`ALTER TABLE orders DROP COLUMN pending_intent`)
		testutil.MustNoErr(t, err, "drop the appended column")
		text, err := v77OrdersText(tx)
		testutil.MustNoErr(t, err, "orders' text")
		if strings.Count(text, after) != 1 {
			t.Fatalf("orders declares cell_left_at %d times, want once:\n%s", strings.Count(text, after), text)
		}
		testutil.MustNoErr(t, rebuildTable(tx, "orders", strings.Replace(text, after, after+v80Column, 1)), "orders as v79 had it")
		testutil.MustNoErr(t, tx.Commit(), "commit")
	}
	execAll(t, raw, `UPDATE orders SET pending_intent = '{"kind":"pullback","node_id":1}' WHERE id = 2`)
	return path
}

// v80Kept is every order over the columns v80 keeps, by id.
func v80Kept(t *testing.T, path string) []string {
	t.Helper()
	raw := rawDB(t, path)
	var each string
	testutil.MustNoErr(t, raw.QueryRow(`SELECT group_concat(quote(name) || ' || ''='' || quote(' || name || ')', ' || '' '' || ')
		FROM (SELECT name FROM pragma_table_info('orders') WHERE name <> 'pending_intent' ORDER BY name)`).Scan(&each), "the columns")
	return queryLines(t, raw, `SELECT `+each+` FROM orders ORDER BY id`)
}

// TestV80_TheColumnGoesAndEveryOrderStays pins v80 on both files that reach
// it: orders loses pending_intent and nothing else. Every order stays with
// every other column's value, the indexes and the links to orders are as they
// were, the sequence is carried, no word of the column is left in the stored
// text and the column after it keeps its comment, and a second run changes
// nothing.
func TestV80_TheColumnGoesAndEveryOrderStays(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		inPlace bool
	}{{"declared where the baseline had it", true}, {"added at the end by an ALTER", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			path := v80Fixture(t, c.inPlace)
			orders, rest := v80Kept(t, path), v77Rest(t, rawDB(t, path))
			if len(orders) != 3 {
				t.Fatalf("the fixture holds %d orders, want 3", len(orders))
			}

			db, err := openAt(path, 80)
			testutil.MustNoErr(t, err, "v80 on the v79 file")
			defer db.Close()
			text := v77Text(t, db.DB)
			if strings.Contains(text, "pending_intent") || strings.Contains(text, "pull-from-market") {
				t.Errorf("orders' stored text still says pending_intent:\n%s", text)
			}
			if !strings.Contains(text, "    -- station_wait / wait_kind (Edge v7): where Core last staged this order") {
				t.Errorf("station_wait lost its comment:\n%s", text)
			}
			if got := v80Kept(t, path); !slices.Equal(got, orders) {
				t.Errorf("the orders after v80:\n%q\nwant as before it:\n%q", got, orders)
			}
			if got := v77Rest(t, db.DB); !slices.Equal(got, rest) {
				t.Errorf("the other stored statements after v80:\n%q\nwant as before it:\n%q", got, rest)
			}
			if got := queryLines(t, db.DB, `PRAGMA foreign_key_check`); len(got) != 0 {
				t.Errorf("foreign_key_check after v80: %q", got)
			}
			if missing, differs := schema.Compare(v73Cut(schema.ParseShape(schema.Baseline), "orders"),
				v73Shape(t, path, "orders")); len(missing)+len(differs) > 0 {
				t.Errorf("v80 does not reach a born database's orders: missing %q, differs %q", missing, differs)
			}

			tx, err := db.Begin()
			testutil.MustNoErr(t, err, "begin")
			testutil.MustNoErr(t, v80Up(tx), "a second run")
			testutil.MustNoErr(t, tx.Commit(), "commit")
			if v77Text(t, db.DB) != text || !slices.Equal(v80Kept(t, path), orders) {
				t.Error("a second run changed orders")
			}
			_, err = db.Exec(`INSERT INTO orders (uuid, order_type) VALUES ('edge-o6', 'retrieve')`)
			testutil.MustNoErr(t, err, "a new order")
			if got := queryLines(t, db.DB, `SELECT id FROM orders WHERE uuid = 'edge-o6'`); !slices.Equal(got, []string{"6"}) {
				t.Errorf("the next order took id %q, want 6: the sequence did not carry", got)
			}
		})
	}
}

// TestV80_TheDownStepPutsTheColumnBack pins v80's down step: pending_intent is
// back at its default on every order, which is what the release before writes
// and reads, each order's other columns as they were; and this build's start
// on it drops the column again.
func TestV80_TheDownStepPutsTheColumnBack(t *testing.T) {
	t.Parallel()
	path := v80Fixture(t, true)
	orders := v80Kept(t, path)
	db, err := openAt(path, 80)
	testutil.MustNoErr(t, err, "v80 on the v79 file")
	db.Close()

	testutil.MustNoErr(t, MigrateDown(path, 80), "migrate down 80")
	raw := rawDB(t, path)
	if got := queryLines(t, raw, `SELECT quote(pending_intent) || ' ' || COUNT(*) FROM orders GROUP BY pending_intent`); !slices.Equal(got, []string{"'' 3"}) {
		t.Errorf("pending_intent after down 80: %q, want '' on all three", got)
	}
	if got := queryLines(t, raw, `SELECT type || ' ' || "notnull" || ' ' || dflt_value FROM pragma_table_info('orders')
		WHERE name = 'pending_intent'`); !slices.Equal(got, []string{"TEXT 1 ''"}) {
		t.Errorf("the column came back as %q, want TEXT NOT NULL DEFAULT ''", got)
	}
	if got := v80Kept(t, path); !slices.Equal(got, orders) {
		t.Errorf("the orders after down 80:\n%q\nwant\n%q", got, orders)
	}
	raw.Close()

	up, err := Open(path)
	testutil.MustNoErr(t, err, "this build after down 80")
	defer up.Close()
	if !v80Verify(up) {
		t.Error("pending_intent is still there after down and up")
	}
	if got := v80Kept(t, path); !slices.Equal(got, orders) {
		t.Errorf("the orders after down and up:\n%q\nwant\n%q", got, orders)
	}
}

// TestV80_ARunAfterTheColumnCameBackDropsItAgain: a release before this one
// that starts on a v80 file may make the column again; the next start runs v80
// again (v80Verify), records it once and keeps every order.
func TestV80_ARunAfterTheColumnCameBackDropsItAgain(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v80.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	execAll(t, rawDB(t, path),
		`INSERT INTO orders (id, uuid, order_type) VALUES (1, 'edge-o1', 'move')`,
		`ALTER TABLE orders ADD COLUMN pending_intent TEXT NOT NULL DEFAULT ''`)
	orders := v80Kept(t, path)

	db, err = Open(path)
	testutil.MustNoErr(t, err, "the next start")
	defer db.Close()
	if !v80Verify(db) {
		t.Error("pending_intent is still there after the start")
	}
	if got := v80Kept(t, path); !slices.Equal(got, orders) {
		t.Errorf("the orders after v80 ran again:\n%q\nwant\n%q", got, orders)
	}
	if got := queryLines(t, db.DB, `SELECT COUNT(*) FROM schema_migrations WHERE version = 80`); !slices.Equal(got, []string{"1"}) {
		t.Errorf("v80 is recorded %s times, want once", got)
	}
}
