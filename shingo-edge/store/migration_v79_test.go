package store

import (
	"path/filepath"
	"slices"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/domain"
)

// TestV79_AnAwaitingTaskMovesToStagingRequested pins v79 on a v78 file: the
// task in awaiting_material moves to staging_requested, every other task and
// column stays, a second run changes nothing, and the down step changes
// nothing. staging_requested is a state this build has, not terminal for the
// task's situation, so the cutover gate still waits for it.
func TestV79_AnAwaitingTaskMovesToStagingRequested(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v79.db")
	db, err := Open(path)
	testutil.MustNoErr(t, err, "born")
	db.Close()
	for v := latestVersion(); v > 78; v-- { // v79 and the versions above it, newest first
		testutil.MustNoErr(t, MigrateDown(path, v), "migrate down to v78")
	}
	execAll(t, rawDB(t, path),
		`INSERT INTO processes (id, name) VALUES (1, 'SYN-LINE')`,
		`INSERT INTO styles (id, process_id, name) VALUES (1, 1, 'SYN-STYLE')`,
		`INSERT INTO process_nodes (id, process_id, core_node_name, code, name) VALUES
			(1, 1, 'SYN-N1', 'n1', 'SYN-N1'), (2, 1, 'SYN-N2', 'n2', 'SYN-N2'), (3, 1, 'SYN-N3', 'n3', 'SYN-N3')`,
		`INSERT INTO process_changeovers (id, process_id, to_style_id, state) VALUES (1, 1, 1, 'active')`,
		`INSERT INTO changeover_node_tasks (id, process_changeover_id, process_node_id, situation, state, skip_note, updated_at) VALUES
			(1, 1, 1, 'swap', 'awaiting_material', 'SYN note', '2026-01-01 00:00:00'),
			(2, 1, 2, 'swap', 'staging_requested', '', '2026-01-01 00:00:00'),
			(3, 1, 3, 'unchanged', 'switched', '', '2026-01-01 00:00:00')`)
	tasks := func() []string {
		return queryLines(t, rawDB(t, path), `SELECT id, process_node_id, situation, state, skip_note,
			updated_at = '2026-01-01 00:00:00' FROM changeover_node_tasks ORDER BY id`)
	}

	up, err := openAt(path, 79)
	testutil.MustNoErr(t, err, "v79 on the v78 file")
	want := []string{"1 1 swap staging_requested SYN note 0", "2 2 swap staging_requested  1", "3 3 unchanged switched  1"}
	if got := tasks(); !slices.Equal(got, want) {
		t.Errorf("the tasks after v79:\n%q\nwant the awaiting one moved, alone:\n%q", got, want)
	}
	if domain.NodeTaskStagingRequested.IsTerminal("swap") {
		t.Error("staging_requested is terminal for a swap: the moved task would no longer hold the cutover")
	}
	tx, err := up.Begin()
	testutil.MustNoErr(t, err, "begin")
	testutil.MustNoErr(t, v79Up(tx), "a second run")
	testutil.MustNoErr(t, tx.Commit(), "commit")
	if !v79Verify(up) {
		t.Error("v79Verify is false after v79")
	}
	up.Close()
	if got := tasks(); !slices.Equal(got, want) {
		t.Errorf("a second run changed the tasks:\n%q", got)
	}

	testutil.MustNoErr(t, MigrateDown(path, 79), "migrate down 79")
	if got := tasks(); !slices.Equal(got, want) {
		t.Errorf("down 79 changed the tasks:\n%q\nwant them as v79 left them", got)
	}
}
