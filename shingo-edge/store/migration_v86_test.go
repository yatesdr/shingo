package store

import (
	"slices"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// v86File is a file at v85, whose seats' closed carts are the log's: seat 1 closed on
// 8601 with strokes since, seat 2 open on 8602 after the cart closed there left, seat 3
// with none, and seat 4 closed on 8604 whose latest cart row is a count of another cart.
func v86File(t *testing.T) string {
	t.Helper()
	path := bornAt(t, 85)
	raw := rawDB(t, path)
	defer raw.Close()
	execAll(t, raw,
		`INSERT INTO processes (id, name) VALUES (1, 'PROC-V86')`,
		`INSERT INTO process_nodes (id, process_id, core_node_name, code, name) VALUES
			(1, 1, 'V86-A', 'V86-A', 'V86-A'), (2, 1, 'V86-B', 'V86-B', 'V86-B'), (3, 1, 'V86-C', 'V86-C', 'V86-C'),
			(4, 1, 'V86-D', 'V86-D', 'V86-D')`,
		`INSERT INTO process_node_runtime_states (process_node_id, active_bin_id) VALUES (1, NULL), (2, 8602), (3, NULL), (4, NULL)`,
		`INSERT INTO station_log (era, id, kind, body) VALUES
			(1, 1, 'release', '{"seat":1,"cart":8601,"close":true,"after":{"cart":8601,"closed":true}}'),
			(1, 2, 'draw', '{"seat":1,"cart":8601,"closed":true,"after":{"cart":8601,"closed":true}}'),
			(1, 3, 'release', '{"seat":2,"cart":8699,"close":true,"after":{"cart":8699,"closed":true}}'),
			(1, 4, 'bind', '{"seat":2,"cart":8602,"after":{"cart":8602,"closed":false}}'),
			(1, 5, 'release', '{"seat":4,"cart":8604,"close":true,"after":{"cart":8604,"closed":true}}'),
			(1, 6, 'count', '{"seat":4,"cart":8700,"count":5,"after":{"cart":8604,"closed":true}}')`)
	return path
}

// TestV86_UpDownUpKeepsEverySeatsClosedCart: up puts the cart the log shows each seat
// holding closed on the seat's row, none for a seat with a cart open, and writes no row.
// Down puts each back in the log for the release before to read: a RELEASE row for a seat
// whose rows a purge took since, none for one the log still shows closed, and no column.
// Up again gives every seat the same cart.
func TestV86_UpDownUpKeepsEverySeatsClosedCart(t *testing.T) {
	t.Parallel()
	path := v86File(t)
	read := func(q string) []string {
		t.Helper()
		raw := rawDB(t, path)
		defer raw.Close()
		return queryLines(t, raw, q)
	}
	const (
		seats  = `SELECT process_node_id, COALESCE(closed_cart, 0) FROM process_node_runtime_states ORDER BY 1`
		inLog  = `SELECT s.process_node_id, COALESCE(` + v70LogClosed + `, 0) FROM process_node_runtime_states s ORDER BY 1`
		logged = `SELECT era, id, kind FROM station_log ORDER BY era, id`
	)
	before, log := read(inLog), read(logged)
	v85At(t, path, 86)
	up := read(seats)
	if !slices.Equal(up, before) || len(up) != 4 || !strings.Contains(up[0], "8601") || !strings.Contains(up[3], "8604") {
		t.Errorf("after up the seats hold %q, want what the log showed: %q", up, before)
	}
	if got := read(logged); !slices.Equal(got, log) {
		t.Errorf("after up the log is %q, want it as it was: %q", got, log)
	}

	raw := rawDB(t, path)
	execAll(t, raw, `DELETE FROM station_log WHERE json_extract(body, '$.seat') = 1`)
	raw.Close()
	left := read(logged)
	testutil.MustNoErr(t, MigrateDown(path, 86), "migrate down 86")
	if got := read(inLog); !slices.Equal(got, before) {
		t.Errorf("after down the log shows %q closed, want %q", got, before)
	}
	if got := read(logged); len(got) != len(left)+1 || !strings.Contains(got[len(got)-1], "release") {
		t.Errorf("after down the log is %q, want one RELEASE row after %q: seat 1's", got, left)
	}
	if n := read(`SELECT COUNT(*) FROM pragma_table_info('process_node_runtime_states') WHERE name = 'closed_cart'`); n[0] != "0" {
		t.Error("closed_cart is still there after down")
	}
	v85At(t, path, 86)
	if got := read(seats); !slices.Equal(got, up) {
		t.Errorf("up again the seats hold %q, want %q", got, up)
	}
}

// TestV86_ARebuildOfTheSeatsKeepsTheClosedCart: a release before this one that started on
// the file may have put the old stream's columns back, and v73 then builds the seats' table
// again on the next start. It carries closed_cart, which the log need not show any more.
func TestV86_ARebuildOfTheSeatsKeepsTheClosedCart(t *testing.T) {
	t.Parallel()
	path := v86File(t)
	v85At(t, path, 86)
	const seats = `SELECT process_node_id, COALESCE(closed_cart, 0) FROM process_node_runtime_states ORDER BY 1`
	raw := rawDB(t, path)
	want := queryLines(t, raw, seats)
	execAll(t, raw, `DELETE FROM station_log WHERE kind <> 'bind'`,
		`ALTER TABLE process_node_runtime_states ADD COLUMN released_count INTEGER NOT NULL DEFAULT 0`)
	raw.Close()
	v85At(t, path, 86)
	raw = rawDB(t, path)
	defer raw.Close()
	if !v73Verify(raw) {
		t.Error("v73's state is not there after the start")
	}
	if got := queryLines(t, raw, seats); !slices.Equal(got, want) {
		t.Errorf("after the rebuild the seats hold %q, want %q", got, want)
	}
}
