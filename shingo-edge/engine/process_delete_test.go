package engine

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/store"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// process_delete_test.go — deleting a process closes its demands.
//
// The store-level pins (store/processes_delete_cascade_test.go) say what the
// delete itself does: it drops the open rows and sends nothing. These say what
// the engine door above it does, which is the half Core can see.

// openEpisodesFor seeds n open episodes on one process NAME, the way a cell's
// mint path leaves them, and returns their origin ids in key order. Seeded
// directly rather than through openCellEpisode because what is under test is the
// CLOSE of whatever is open, not how it came to be open — and a direct seed
// leaves the outbox empty, so every message on it afterwards is the delete's.
func openEpisodesFor(t *testing.T, db *store.DB, processName string, n int) map[string]string {
	t.Helper()
	byKey := map[string]string{}
	for i := 0; i < n; i++ {
		payload := "SYN-PANEL-" + string(rune('A'+i))
		key := protocol.CellEpisodeKey(processName, payload, protocol.ClaimRoleConsume)
		expected := 2
		row := &store.OpenOrigin{
			EpisodeKey: key, OriginID: "origin-" + key, Kind: protocol.EpisodeKindCell,
			Direction: protocol.ClaimRoleConsume, TriggerKind: protocol.EpisodeTriggerAutoreorder,
			TriggerRef: "claim:1", ProcessID: processName, CoreNodeName: "SYN_NODE01",
			PayloadCode: payload, ReorderPoint: 50, ExpectedOrders: &expected,
			OpenedAt: time.Now().UTC(),
		}
		if err := db.OpenDemandOrigin(row); err != nil {
			t.Fatalf("open demand origin %s: %v", key, err)
		}
		byKey[key] = row.OriginID
	}
	return byKey
}

func newProcess(t *testing.T, db *store.DB, name string) int64 {
	t.Helper()
	id, err := db.CreateProcess(name, "", "", "", false)
	if err != nil {
		t.Fatalf("create process %q: %v", name, err)
	}
	return id
}

// TestDeleteProcess_ClosesEveryOpenEpisode: a deleted process's episodes reach
// Core as closed, reason claim_removed (the need did not recover; it stopped
// being asked) and closed_by notification (the operator's delete told us,
// unlike the reconciler finding the same fact by sweeping). Dropped without a
// close, Core would hold them open until its childless pass aged them out as
// unattributed, a reason that says nothing about a deleted process.
//
// Scar: the process delete once dropped these rows inside its own transaction
// and told Core nothing, so Core's copy of each episode stayed open with the
// only row that could close it already gone.
func TestDeleteProcess_ClosesEveryOpenEpisode(t *testing.T) {
	db := testEngineDB(t)
	eng := testEngine(t, db)

	pid := newProcess(t, db, "DEL-PROC")
	seeded := openEpisodesFor(t, db, "DEL-PROC", 3)

	// Same table, different process. The close is keyed on the name, and this is
	// the row that proves it.
	newProcess(t, db, "DEL-BYSTANDER")
	bystander := openEpisodesFor(t, db, "DEL-BYSTANDER", 1)

	testutil.MustNoErr(t, eng.DeleteProcess(pid), "DeleteProcess")

	if _, err := db.GetLiveProcess(pid); err == nil { // a tombstone stays (Edge v64); no door acts on it
		t.Error("the process row survived its own delete")
	}
	left, err := db.ListOpenDemandOriginsForProcess("DEL-PROC")
	testutil.MustNoErr(t, err, "list open episodes")
	if len(left) != 0 {
		t.Errorf("%d episode(s) still open for a process that is gone", len(left))
	}
	others, err := db.ListOpenDemandOriginsForProcess("DEL-BYSTANDER")
	testutil.MustNoErr(t, err, "list bystander episodes")
	if len(others) != 1 {
		t.Errorf("another process's episodes went with it: %d left, want 1", len(others))
	}

	states := decodeOriginStates(t, db)
	if len(states) != len(seeded) {
		t.Fatalf("%d demand.origin message(s) on the outbox, want %d — one close per open episode",
			len(states), len(seeded))
	}
	closed := map[string]protocol.DemandOriginState{}
	for _, st := range states {
		if st.ClosedAt == nil {
			t.Errorf("origin %s reached Core without a closed_at — its presence IS the close", st.OriginID)
		}
		if st.CloseReason != protocol.CloseReasonClaimRemoved {
			t.Errorf("origin %s close_reason = %q, want %q", st.OriginID, st.CloseReason, protocol.CloseReasonClaimRemoved)
		}
		if st.ClosedBy != protocol.ClosedByNotification {
			t.Errorf("origin %s closed_by = %q, want %q — an event told us, a sweep did not find it",
				st.OriginID, st.ClosedBy, protocol.ClosedByNotification)
		}
		closed[st.EpisodeKey] = st
	}
	for key, origin := range seeded {
		st, ok := closed[key]
		if !ok {
			t.Errorf("episode %s was deleted without a close reaching Core", key)
			continue
		}
		if st.OriginID != origin {
			t.Errorf("episode %s closed under origin %s, want %s", key, st.OriginID, origin)
		}
		if st.Revision < 2 {
			t.Errorf("episode %s closed at revision %d — the close must outrank the open at Core",
				key, st.Revision)
		}
	}
	for key := range bystander {
		if _, ok := closed[key]; ok {
			t.Errorf("the bystander's episode %s was closed by another process's delete", key)
		}
	}
}

// TestDeleteProcess_DeletesItsPilesAndClosesItsEpisodes: a pile does not block
// the delete. The process's episodes close, the process goes, and its lineside
// pile goes with it.
func TestDeleteProcess_DeletesItsPilesAndClosesItsEpisodes(t *testing.T) {
	db := testEngineDB(t)
	eng := testEngine(t, db)

	pid := newProcess(t, db, "DEL-STOCKED")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: pid, CoreNodeName: "SYN_NODE01", Code: "N1", Name: "N1", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	if _, err := db.CaptureLinesideBucket(nodeID, "SYN-PANEL-A", 240); err != nil {
		t.Fatalf("capture pile: %v", err)
	}
	openEpisodesFor(t, db, "DEL-STOCKED", 2)

	if err := eng.DeleteProcess(pid); err != nil {
		t.Fatalf("DeleteProcess = %v, want nil: a pile is deleted with its process", err)
	}
	if _, err := db.GetLiveProcess(pid); err == nil { // a tombstone stays (Edge v64); no door acts on it
		t.Error("the process survived its delete")
	}
	open, err := db.ListOpenDemandOriginsForProcess("DEL-STOCKED")
	testutil.MustNoErr(t, err, "list open episodes")
	if len(open) != 0 {
		t.Errorf("%d episode(s) still open after the delete, want 0", len(open))
	}
	rows, err := db.ListLinesideBuckets(nodeID)
	testutil.MustNoErr(t, err, "list piles")
	if len(rows) != 0 {
		t.Errorf("piles after the delete = %+v, want none", rows)
	}
}

// TestDeleteProcess_RefusesWhenTheCloseCannotBeEnqueued: closeEpisode keeps the
// open row when the enqueue fails, so the sweep can close it later; deleting
// the process anyway would destroy that row and the claims the close is
// re-derived from. So the delete refuses, leaving a state the plant
// understands: the episode open, the process alive, the operator's retry able
// to finish. Dropping the outbox table is a real enqueue failure that needs no
// injection seam.
func TestDeleteProcess_RefusesWhenTheCloseCannotBeEnqueued(t *testing.T) {
	db := testEngineDB(t)
	eng := testEngine(t, db)

	pid := newProcess(t, db, "DEL-ENQFAIL")
	openEpisodesFor(t, db, "DEL-ENQFAIL", 1)
	if _, err := db.Exec(`DROP TABLE outbox`); err != nil {
		t.Fatalf("drop outbox: %v", err)
	}

	if err := eng.DeleteProcess(pid); err == nil {
		t.Fatal("DeleteProcess succeeded with no way to tell Core the episode ended")
	}
	if _, err := db.GetProcess(pid); err != nil {
		t.Errorf("the process was deleted anyway: %v", err)
	}
	open, err := db.ListOpenDemandOriginsForProcess("DEL-ENQFAIL")
	testutil.MustNoErr(t, err, "list open episodes")
	if len(open) != 1 {
		t.Fatalf("%d episode(s) open, want the one whose close never got enqueued", len(open))
	}
	if open[0].Revision < 2 {
		t.Errorf("revision = %d, want >= 2 so the eventual re-send wins at Core", open[0].Revision)
	}
}

// Deleting an already-deleted process is not an error, and stays silent. A
// double-click is not a reason to tell Core anything.
func TestDeleteProcess_MissingIsSilent(t *testing.T) {
	db := testEngineDB(t)
	eng := testEngine(t, db)

	testutil.MustNoErr(t, eng.DeleteProcess(99999), "deleting a missing process")
	if states := decodeOriginStates(t, db); len(states) != 0 {
		t.Errorf("deleting a missing process put %d message(s) on the outbox, want 0", len(states))
	}
}

// TestDeleteProcess_StatementCount: the Edge store is pinned to one connection
// (store.Open sets MaxOpenConns(1)), so a path's statements are what an
// operator feels as a hang. This is a delete-time cost only: one list for the
// process, then four statements per open episode (the revision bump, the row
// read, the outbox INSERT, the open-row DELETE), and nothing on any tick.
// Before them the name (episodes are keyed on it), then the node and station
// counter lists the retires walk. The numbers are pinned, not bounded, so a
// per-episode read appearing anywhere on this path fails.
func TestDeleteProcess_StatementCount(t *testing.T) {
	baseline := 18 // 14 in the store's delete (its claims retire with its styles; its routing and payload rows go; its seats are read for their seat-deleted rows) + the name, the node list, the station counter list, the open-episode list
	perEpisode := 4

	for _, episodes := range []int{0, 1, 5} {
		t.Run(map[int]string{0: "none", 1: "one", 5: "five"}[episodes], func(t *testing.T) {
			db, counter := testEngineDBCounting(t)
			eng := testEngine(t, db)
			name := "DEL-COUNT"
			pid := newProcess(t, db, name)
			openEpisodesFor(t, db, name, episodes)

			counter.Reset()
			testutil.MustNoErr(t, eng.DeleteProcess(pid), "DeleteProcess")

			want := int64(baseline + perEpisode*episodes)
			if got := counter.Count(); got != want {
				t.Errorf("%d open episode(s): %d statements, want %d", episodes, got, want)
			}
		})
	}
}

// fkRowsByClass is PRAGMA foreign_key_check counted by "child -> parent".
func fkRowsByClass(t *testing.T, db *store.DB) map[string]int {
	t.Helper()
	rows, err := db.Query(`SELECT "table", parent, count(*) FROM pragma_foreign_key_check GROUP BY 1, 2`)
	testutil.MustNoErr(t, err, "foreign_key_check")
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var child, parent string
		var n int
		testutil.MustNoErr(t, rows.Scan(&child, &parent, &n), "")
		out[child+" -> "+parent] = n
	}
	testutil.MustNoErr(t, rows.Err(), "")
	return out
}

// TestDeleteProcess_ThroughTheEngineLeavesNoOrphan: deleting a process through
// the one door a person uses (Engine.DeleteProcess) leaves no row naming a
// parent that is gone. Its routing and payload rows go, its nodes lose their
// station pointers, and the process and its stations are tombstoned rather
// than deleted, so the history the delete keeps on purpose (its changeovers,
// their station tasks, its counts) and its own retired styles and nodes still
// name rows that exist. The process leaves the list, and its name is free.
func TestDeleteProcess_ThroughTheEngineLeavesNoOrphan(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	pid := newProcess(t, db, "SYN-DEL-HIST")
	sid, err := db.CreateStyle("SYN-DEL-STYLE", "", pid)
	testutil.MustNoErr(t, err, "style")
	st, err := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "SYN-DEL-SCREEN", Enabled: true})
	testutil.MustNoErr(t, err, "station")
	nid, err := db.CreateProcessNode(processes.NodeInput{ProcessID: pid, OperatorStationID: &st,
		CoreNodeName: "SYN-DEL-NODE", Name: "SYN-DEL-NODE", Enabled: true})
	testutil.MustNoErr(t, err, "node")
	for _, s := range []struct {
		q    string
		args []any
	}{
		{`INSERT INTO process_routing_nodes (process_id, core_node_name, role) VALUES (?, 'SYN-DEL-SRC', 'source')`, []any{pid}},
		{`INSERT INTO process_payloads (process_id, payload_code) VALUES (?, 'SYN-DEL-PART')`, []any{pid}},
		{`INSERT INTO process_changeovers (id, process_id, to_style_id, state) VALUES (9001, ?, ?, 'completed')`, []any{pid, sid}},
		{`INSERT INTO changeover_node_tasks (process_changeover_id, process_node_id) VALUES (9001, ?)`, []any{nid}},
		{`INSERT INTO changeover_station_tasks (process_changeover_id, operator_station_id) VALUES (9001, ?)`, []any{st}},
		{`INSERT INTO hourly_counts (process_id, style_id, bucket_start, delta) VALUES (?, ?, 1787734800, 7)`, []any{pid, sid}},
	} {
		if _, err := db.Exec(s.q, s.args...); err != nil {
			t.Fatalf("%s: %v", s.q, err)
		}
	}

	testutil.MustNoErr(t, eng.DeleteProcess(pid), "the delete")

	for class, n := range fkRowsByClass(t, db) {
		t.Errorf("%d %s row(s) name a parent that is gone after the delete", n, class)
	}
	live, err := db.ListProcesses()
	testutil.MustNoErr(t, err, "the process list")
	for _, p := range live {
		if p.ID == pid {
			t.Errorf("the deleted process is still listed: %+v", p)
		}
	}
	_, err = db.CreateProcess("SYN-DEL-HIST", "", "", "", false)
	testutil.MustNoErr(t, err, "a new process under the deleted one's name")
}
