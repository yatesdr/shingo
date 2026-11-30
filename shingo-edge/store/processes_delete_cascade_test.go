package store

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// seedProcessWithChildren builds a process carrying one of everything the
// cascade has an opinion about.
func seedProcessWithChildren(t *testing.T, db *DB, name string) (processID, styleID, nodeID, stationID int64) {
	t.Helper()
	processID, err := db.CreateProcess(name, "", "", "", false)
	if err != nil {
		t.Fatalf("CreateProcess: %v", err)
	}
	styleID, err = db.CreateStyle("S-"+name, "", processID)
	if err != nil {
		t.Fatalf("CreateStyle: %v", err)
	}
	if _, err := db.CreateReportingPoint("PLC-"+name, "TAG-"+name, styleID); err != nil {
		t.Fatalf("CreateReportingPoint: %v", err)
	}
	stationID, err = db.CreateOperatorStation(stations.Input{ProcessID: processID, Name: "ST-" + name})
	if err != nil {
		t.Fatalf("CreateOperatorStation: %v", err)
	}
	nodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, OperatorStationID: &stationID,
		CoreNodeName: "N-" + name, Name: "N-" + name, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateProcessNode: %v", err)
	}
	if _, err := db.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("EnsureProcessNodeRuntime: %v", err)
	}
	// The permanent production record, and the two name-keyed mirrors.
	if _, err := db.Exec(`INSERT INTO hourly_counts (process_id, style_id, bucket_start, delta)
		VALUES (?, ?, 1787734800, 42)`, processID, styleID); err != nil {
		t.Fatalf("insert hourly: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO sourcing_state (process_id, style_id, status)
		VALUES (?, 'Default', 'green')`, name); err != nil {
		t.Fatalf("insert sourcing_state: %v", err)
	}
	return processID, styleID, nodeID, stationID
}

func count(t *testing.T, db *DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("count (%s): %v", q, err)
	}
	return n
}

// TestDeleteProcess_RetiresItsChildren: a process delete tombstones the
// process (its name freed), retires its node (out of ListNodesByProcess, its
// runtime row gone), retires its style with the reporting point off,
// tombstones its station and deletes its name-keyed sourcing_state row.
//
// Scar: the delete was once one statement leaving the children to ON DELETE
// CASCADE, which does not fire with foreign keys off, so every deleted process
// left its styles, nodes and stations behind. At Springfield an orphaned
// process_node was still adoptable by name onto a live station (SetNodes) an
// hour after its process was deleted.
func TestDeleteProcess_RetiresItsChildren(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	pid, sid, nid, stid := seedProcessWithChildren(t, db, "Bin Unloader")

	if err := db.DeleteProcess(pid); err != nil {
		t.Fatalf("DeleteProcess: %v", err)
	}

	// The process row is a tombstone (Edge v64): history still names it. It
	// is out of the list, and its name is free.
	if n := count(t, db, `SELECT COUNT(*) FROM processes WHERE id=? AND deleted_at IS NOT NULL AND name <> 'Bin Unloader'`, pid); n != 1 {
		t.Errorf("process row not tombstoned with its name freed")
	}
	if procs, err := db.ListProcesses(); err != nil || len(procs) != 0 {
		t.Errorf("the deleted process is still listed: %v %v", procs, err)
	}

	// Retired rather than deleted, because changeover history names it;
	// ListNodesByProcess filters on deleted_at, so the row can no longer be
	// adopted by core_node_name.
	if n := count(t, db, `SELECT COUNT(*) FROM process_nodes WHERE id=? AND deleted_at IS NOT NULL`, nid); n != 1 {
		t.Errorf("process_node not retired")
	}
	live, err := processes.ListNodesByProcess(db.DB, pid)
	if err != nil {
		t.Fatalf("ListNodesByProcess: %v", err)
	}
	if len(live) != 0 {
		t.Errorf("retired node still adoptable: %+v", live)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM process_node_runtime_states WHERE process_node_id=?`, nid); n != 0 {
		t.Errorf("runtime state survived: stale state for an unaddressable node")
	}

	// Styles retire and their reporting points stop polling, exactly as
	// DeleteStyle does it.
	if n := count(t, db, `SELECT COUNT(*) FROM styles WHERE id=? AND deleted_at IS NOT NULL`, sid); n != 1 {
		t.Errorf("style not retired")
	}
	if n := count(t, db, `SELECT COUNT(*) FROM reporting_points WHERE style_id=? AND enabled=1`, sid); n != 0 {
		t.Errorf("reporting point still enabled — it would keep polling a PLC for a dead style")
	}

	// The station is a tombstone too, out of the lists, where it would show
	// with a blank process.
	if n := count(t, db, `SELECT COUNT(*) FROM operator_stations WHERE id=? AND deleted_at IS NOT NULL`, stid); n != 1 {
		t.Errorf("operator_station not tombstoned")
	}
	if sts, err := db.ListOperatorStations(); err != nil || len(sts) != 0 {
		t.Errorf("the deleted process's station is still listed: %v %v", sts, err)
	}
	// Keyed on the process NAME, so a later process reusing the name would
	// inherit the stale row.
	if n := count(t, db, `SELECT COUNT(*) FROM sourcing_state WHERE process_id='Bin Unloader'`); n != 0 {
		t.Errorf("sourcing_state survived")
	}
}

// TestDeleteProcess_LeavesTheProductionRecord: hourly_counts, the production
// record, survives a process delete. A config action should not reach it, and
// it is the record's one copy: the hours are kept, and no daily table caches
// their sum.
func TestDeleteProcess_LeavesTheProductionRecord(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	pid, _, _, _ := seedProcessWithChildren(t, db, "SNF9")

	if err := db.DeleteProcess(pid); err != nil {
		t.Fatalf("DeleteProcess: %v", err)
	}

	if n := count(t, db, `SELECT COUNT(*) FROM hourly_counts WHERE process_id=?`, pid); n != 1 {
		t.Errorf("hourly_counts destroyed by a config action: got %d", n)
	}
}

// TestDeleteProcess_DeletesItsPiles: a process delete takes the process's
// lineside piles with it, active and stranded, in the same transaction, parts
// in them or not. Engine.RetireNode is what tells Core each pile's level.
func TestDeleteProcess_DeletesItsPiles(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	pid, _, nid, _ := seedProcessWithChildren(t, db, "P-Stocked")

	if _, err := db.Exec(`INSERT INTO node_lineside_bucket (node_id, payload_code, qty, state)
		VALUES (?, 'SYN-PART12E.06', 240, 'active'), (?, 'SYN-PART12E.06', 7, 'stranded')`, nid, nid); err != nil {
		t.Fatalf("insert piles: %v", err)
	}

	if err := db.DeleteProcess(pid); err != nil {
		t.Fatalf("DeleteProcess: %v", err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM processes WHERE id=? AND deleted_at IS NULL`, pid); n != 0 {
		t.Errorf("process still live after the delete")
	}
	if n := count(t, db, `SELECT COUNT(*) FROM node_lineside_bucket WHERE node_id=?`, nid); n != 0 {
		t.Errorf("%d pile(s) survived the process delete, want 0", n)
	}
}

// TestDeleteProcess_MissingIsNotAnError: deleting a process that is not there
// is not an error; the handler maps a failure to a 500, and a double-click is
// not a server fault.
func TestDeleteProcess_MissingIsNotAnError(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	if err := db.DeleteProcess(99999); err != nil {
		t.Fatalf("deleting a missing process: %v", err)
	}
}

// ── The demand episodes and the store's process delete ───────────────────
//
// demand_origins_open is the Edge's half of the demand grain: one row per open
// episode, carrying the process name in process_id; Core hears of an episode
// by a demand.origin message on the outbox. The store's delete removes the
// process's open rows and sends Core nothing: Engine.DeleteProcess closes the
// episodes with Core before it calls the delete.

// seedOpenEpisode opens one demand episode for a process NAME, the way the
// engine's mint path does. Returns the episode key.
func seedOpenEpisode(t *testing.T, db *DB, processName, payload string, role protocol.ClaimRole) string {
	t.Helper()
	key := protocol.CellEpisodeKey(processName, payload, role)
	expected := 2
	if err := db.OpenDemandOrigin(&OpenOrigin{
		EpisodeKey: key, OriginID: "origin-" + key, Kind: protocol.EpisodeKindCell,
		Direction: role, TriggerKind: protocol.EpisodeTriggerAutoreorder,
		TriggerRef: "claim:1", ProcessID: processName, CoreNodeName: "SYN_NODE01",
		PayloadCode: payload, ReorderPoint: 50, ExpectedOrders: &expected,
		OpenedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("open demand origin %s: %v", key, err)
	}
	return key
}

// TestDeleteProcess_DropsOpenEpisodesAndTellsCoreNothing: the store's delete
// takes the open rows for this process's name, leaves another process's
// episode alone, and writes nothing to the outbox. A direct call therefore
// leaves Core's episodes open; the close is Engine.DeleteProcess's.
func TestDeleteProcess_DropsOpenEpisodesAndTellsCoreNothing(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	pid, _, _, _ := seedProcessWithChildren(t, db, "EPI-DELETED")
	seedOpenEpisode(t, db, "EPI-DELETED", "SYN-PANEL-B", protocol.ClaimRoleConsume)
	seedOpenEpisode(t, db, "EPI-DELETED", "SYN-PANEL-B", protocol.ClaimRoleProduce)

	// A bystander: same table, different process. The delete is keyed on the
	// NAME, so this row is the evidence that the key is doing the work.
	if _, err := db.CreateProcess("EPI-BYSTANDER", "", "", "", false); err != nil {
		t.Fatalf("create bystander process: %v", err)
	}
	seedOpenEpisode(t, db, "EPI-BYSTANDER", "SYN-PANEL-B", protocol.ClaimRoleConsume)

	if n := count(t, db, `SELECT COUNT(*) FROM demand_origins_open`); n != 3 {
		t.Fatalf("fixture: %d open episodes, want 3", n)
	}

	if err := db.DeleteProcess(pid); err != nil {
		t.Fatalf("DeleteProcess: %v", err)
	}

	if n := count(t, db, `SELECT COUNT(*) FROM demand_origins_open WHERE process_id='EPI-DELETED'`); n != 0 {
		t.Errorf("open episode rows survived the delete: %d", n)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM demand_origins_open WHERE process_id='EPI-BYSTANDER'`); n != 1 {
		t.Errorf("another process's episode was taken with it: %d rows left, want 1", n)
	}

	// The store's delete is silent: no demand.origin close, no message of any
	// kind.
	if n := count(t, db, `SELECT COUNT(*) FROM outbox`); n != 0 {
		t.Errorf("the delete enqueued %d outbox message(s); today it sends Core nothing", n)
	}
}

// TestDeleteProcess_MissingSendsNothing: deleting a process that is not there
// is not an error and writes nothing to the outbox; a double-click is not a
// reason to send Core anything.
func TestDeleteProcess_MissingSendsNothing(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	if err := db.DeleteProcess(99999); err != nil {
		t.Fatalf("deleting a missing process: %v", err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM outbox`); n != 0 {
		t.Errorf("deleting a missing process enqueued %d outbox message(s), want 0", n)
	}
}
