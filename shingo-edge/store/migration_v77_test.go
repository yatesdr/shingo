package store

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store/schema"
)

// v77Fixture is a v76 file holding three orders of five, the fifth deleted so
// the sequence stands above the highest id, an order's history, a sibling
// link and a position's runtime naming an order.
func v77Fixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v77.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	for v := latestVersion(); v > 76; v-- { // v77 and the versions above it, newest first
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down to v76")
	}
	execAll(t, rawDB(t, path),
		`INSERT INTO processes (id, name) VALUES (1, 'SYN-LINE')`,
		`INSERT INTO process_nodes (id, process_id, core_node_name, code, name) VALUES (1, 1, 'SYN-N1', 'n1', 'SYN-N1')`,
		`INSERT INTO orders (id, uuid, order_type, status, process_node_id, delivery_node, steps_json, payload_code, queue_reason)
			VALUES (1, 'edge-o1', 'retrieve', 'confirmed', 1, 'SYN-N1', '', 'SYN-P1', ''),
			       (2, 'edge-o2', 'complex', 'in_transit', 1, 'SYN-N1', '[{"action":"dropoff","node":"SYN-N1"}]', 'SYN-P2', 'SYN reason'),
			       (3, 'edge-o3', 'move', 'cancelled', NULL, 'SYN-SMN-1', '', '', ''),
			       (4, 'edge-o4', 'complex', 'pending', 1, '', '[]', 'SYN-P2', ''),
			       (5, 'edge-o5', 'move', 'cancelled', NULL, 'SYN-SMN-2', '', '', '')`,
		`UPDATE orders SET sibling_order_id = 2 WHERE id = 4`,
		`DELETE FROM orders WHERE id IN (3, 5)`,
		`INSERT INTO order_history (order_id, old_status, new_status) VALUES (1, 'pending', 'confirmed'), (2, 'pending', 'in_transit')`,
		`INSERT INTO process_node_runtime_states (process_node_id, active_order_id) VALUES (1, 2)`)
	return path
}

// v77Orders is every order in the file, every column by name, by id.
func v77Orders(t *testing.T, db *sql.DB) []string {
	t.Helper()
	var each string
	testutil.MustNoErr(t, db.QueryRow(`SELECT group_concat(quote(name) || ' || ''='' || quote(' || name || ')', ' || '' '' || ')
		FROM (SELECT name FROM pragma_table_info('orders') ORDER BY name)`).Scan(&each), "orders' columns")
	return queryLines(t, db, `SELECT `+each+` FROM orders ORDER BY id`)
}

// v77Rest is every stored statement but orders' own, by name: the indexes on
// orders and every other table's REFERENCES clauses among them.
func v77Rest(t *testing.T, db *sql.DB) []string {
	t.Helper()
	return queryLines(t, db, `SELECT name || ': ' || sql FROM sqlite_master
		WHERE sql IS NOT NULL AND name <> 'orders' ORDER BY name`)
}

// v77Text is orders' stored CREATE text.
func v77Text(t *testing.T, db *sql.DB) string {
	t.Helper()
	text, err := v77OrdersText(db)
	testutil.MustNoErr(t, err, "orders' stored text")
	return text
}

// TestV77_TheCommentIsReplacedAndEveryOrderStays pins v77 on a v76 file:
// orders' stored text is the old text with delivery_node's comment replaced
// and nothing else, every order and column stays, every index on orders and
// every other table's text is as it was (no REFERENCES clause followed the
// rebuild), the sequence is carried so a deleted order's id is not handed out
// again, the links between orders still hold, and a second run changes
// nothing.
func TestV77_TheCommentIsReplacedAndEveryOrderStays(t *testing.T) {
	t.Parallel()
	path := v77Fixture(t)
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open")
	text, orders, rest := v77Text(t, raw), v77Orders(t, raw), v77Rest(t, raw)
	raw.Close()
	if !strings.Contains(text, v77OldComment) || len(orders) != 3 {
		t.Fatalf("the fixture's orders: %d rows, old comment carried %v; want 3 and true",
			len(orders), strings.Contains(text, v77OldComment))
	}

	db, err := openAt(path, 77)
	testutil.MustNoErr(t, err, "v77 on the v76 file")
	defer db.Close()
	if got, want := v77Text(t, db.DB), strings.Replace(text, v77OldComment, v77NewComment, 1); got != want {
		t.Errorf("orders' stored text after v77:\n%s\nwant\n%s", got, want)
	}
	if got := v77Orders(t, db.DB); !slices.Equal(got, orders) {
		t.Errorf("the orders after v77:\n%q\nwant as before it:\n%q", got, orders)
	}
	if got := v77Rest(t, db.DB); !slices.Equal(got, rest) {
		t.Errorf("the other stored statements after v77:\n%q\nwant as before it:\n%q", got, rest)
	}
	// In the order a born database makes them: the planner breaks a tie
	// between two indexes by it (TestKeptSpotRows_ReadsNoHistory).
	madeIn := `SELECT name FROM sqlite_master WHERE tbl_name = 'orders' AND type = 'index' ORDER BY rowid`
	if got, want := queryLines(t, db.DB, madeIn), queryLines(t, rawDB(t, bornDB(t)), madeIn); !slices.Equal(got, want) {
		t.Errorf("orders' indexes after v77, in the order made:\n%q\nwant a born database's:\n%q", got, want)
	}
	if got := queryLines(t, db.DB, `PRAGMA foreign_key_check`); len(got) != 0 {
		t.Errorf("foreign_key_check after v77: %q", got)
	}
	if got := queryLines(t, db.DB, `SELECT o.uuid || ' ' || s.uuid FROM orders o JOIN orders s ON s.id = o.sibling_order_id
		UNION ALL SELECT 'history ' || o.uuid FROM order_history h JOIN orders o ON o.id = h.order_id
		UNION ALL SELECT 'runtime ' || o.uuid FROM process_node_runtime_states r JOIN orders o ON o.id = r.active_order_id`); !slices.Equal(got,
		[]string{"edge-o4 edge-o2", "history edge-o1", "history edge-o2", "runtime edge-o2"}) {
		t.Errorf("the links to orders after v77: %q", got)
	}
	_, err = db.Exec(`INSERT INTO orders (uuid, order_type) VALUES ('edge-o6', 'retrieve')`)
	testutil.MustNoErr(t, err, "a new order")
	if got := queryLines(t, db.DB, `SELECT id FROM orders WHERE uuid = 'edge-o6'`); !slices.Equal(got, []string{"6"}) {
		t.Errorf("the next order took id %q, want 6: the sequence did not carry and order 5's id came back", got)
	}

	after, ordersAfter := v77Text(t, db.DB), v77Orders(t, db.DB)
	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin")
	testutil.MustNoErr(t, v77Up(tx), "a second run")
	testutil.MustNoErr(t, tx.Commit(), "commit")
	if v77Text(t, db.DB) != after || !slices.Equal(v77Orders(t, db.DB), ordersAfter) {
		t.Error("a second run changed orders")
	}
	if !v77Verify(db) {
		t.Error("v77Verify is false after v77")
	}
}

// TestV77_TheDownStepPutsTheOldCommentBack pins v77's down step: orders'
// stored text is v76's again, every order stays, and this build's start on it
// reaches a born database's shape with v77's text.
func TestV77_TheDownStepPutsTheOldCommentBack(t *testing.T) {
	t.Parallel()
	path := v77Fixture(t)
	raw, err := sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open")
	text, orders := v77Text(t, raw), v77Orders(t, raw)
	raw.Close()
	db, err := openAt(path, 77)
	testutil.MustNoErr(t, err, "v77 on the v76 file")
	db.Close()

	testutil.MustNoErr(t, MigrateDown(path, 77), "migrate down 77")
	raw, err = sql.Open("sqlite", path)
	testutil.MustNoErr(t, err, "open after down 77")
	if got := v77Text(t, raw); got != text {
		t.Errorf("orders' stored text after down 77:\n%s\nwant v76's:\n%s", got, text)
	}
	if got := v77Orders(t, raw); !slices.Equal(got, orders) {
		t.Errorf("the orders after down 77:\n%q\nwant\n%q", got, orders)
	}
	raw.Close()

	up, err := Open(path)
	testutil.MustNoErr(t, err, "this build after down 77")
	defer up.Close()
	if got := v77Text(t, up.DB); !strings.Contains(got, v77NewComment) {
		t.Errorf("orders' stored text after down and up lacks v77's comment:\n%s", got)
	}
	if missing, differs := schema.Compare(schema.ParseShape(schema.Baseline), v73Shape(t, path)); len(missing)+len(differs) > 0 {
		t.Errorf("down and up again is not a born database's shape: missing %q, differs %q", missing, differs)
	}
}

// TestV77_AFileWithoutTheCommentIsLeftAsItIs: an orders table whose stored
// text never carried the comment (a file older than the baseline) is not
// rebuilt, and v77Verify holds on it.
func TestV77_AFileWithoutTheCommentIsLeftAsItIs(t *testing.T) {
	t.Parallel()
	path := v77Fixture(t)
	raw := rawDB(t, path)
	bare := strings.Replace(v77Text(t, raw), v77OldComment, "", 1)
	tx, err := raw.Begin()
	testutil.MustNoErr(t, err, "begin")
	testutil.MustNoErr(t, rebuildTable(tx, "orders", bare), "orders without the comment")
	testutil.MustNoErr(t, tx.Commit(), "commit")
	text, rest := v77Text(t, raw), v77Rest(t, raw)

	tx, err = raw.Begin()
	testutil.MustNoErr(t, err, "begin")
	testutil.MustNoErr(t, v77Up(tx), "v77")
	testutil.MustNoErr(t, tx.Commit(), "commit")
	if v77Text(t, raw) != text || !slices.Equal(v77Rest(t, raw), rest) {
		t.Error("v77 changed a file whose orders text never carried the comment")
	}
	if !v77Verify(raw) {
		t.Error("v77Verify is false on a file without the comment")
	}
}
