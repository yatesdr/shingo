package store

import (
	"database/sql"
	"errors"
	"testing"

	"shingoedge/store/processes"
)

// twoProcessesOneSlot builds the shared-window shape: two processes, each with a
// process_node naming the same Core slot. A Core node name is unique on Core
// but not in process_nodes, where a shared loader window has a row per process.
func twoProcessesOneSlot(t *testing.T, db *DB, coreNodeName string) (firstID, secondID int64) {
	t.Helper()
	mk := func(procName, nodeName string) int64 {
		pid, err := db.CreateProcess(procName, "", "", "", false)
		if err != nil {
			t.Fatalf("create process %s: %v", procName, err)
		}
		id, err := db.CreateProcessNode(processes.NodeInput{
			ProcessID: pid, CoreNodeName: coreNodeName, Code: nodeName, Name: nodeName,
			Sequence: 1, Enabled: true,
		})
		if err != nil {
			t.Fatalf("create node for %s: %v", procName, err)
		}
		return id
	}
	return mk("SHARED-A", "A-WINDOW"), mk("SHARED-B", "B-WINDOW")
}

// TestGetProcessNodeByCoreNodeName_IsStableWhenTheNameIsAmbiguous: the two
// rows tie on every rule of processes.GetNodeByCoreNodeName but the last (no
// order names either process, neither is on a screen), so the test asserts no
// "right" process, just that the answer does not move and is the lowest id.
// MUTATION: ORDER BY n.id DESC fails it. Removing the ORDER BY does not: SQLite
// returns these rows in rowid order anyway, so this pins the tie-break's
// direction, and the clause is what guarantees an order no index change or
// VACUUM can move.
//
// Scar: the lookup was once a bare QueryRow with no ORDER BY, unstable across
// restarts while its callers, the UOP adjustment among them, believed they had
// the node: a count could land on another process's slot.
func TestGetProcessNodeByCoreNodeName_IsStableWhenTheNameIsAmbiguous(t *testing.T) {
	db := testDB(t)
	firstID, secondID := twoProcessesOneSlot(t, db, "SHARED_SLOT")
	if firstID == secondID {
		t.Fatalf("fixture: both nodes have id %d", firstID)
	}

	var got int64
	for i := 0; i < 5; i++ {
		n, err := db.GetProcessNodeByCoreNodeName("SHARED_SLOT")
		if err != nil {
			t.Fatalf("lookup %d: %v", i, err)
		}
		if n == nil {
			t.Fatalf("lookup %d returned no node for a name two rows carry", i)
		}
		if i == 0 {
			got = n.ID
			continue
		}
		if n.ID != got {
			t.Fatalf("lookup %d resolved to node %d, lookup 0 resolved to %d. The answer MOVED — "+
				"six callers turn a Core-originated name into an Edge row on the strength of this, "+
				"and an unstable answer means a UOP adjustment can land on one process today and "+
				"another after a restart", i, n.ID, got)
		}
	}
	if got != firstID {
		t.Errorf("resolved to node %d, want the lowest id %d — lowest-id-wins is the documented "+
			"tie-break, and a different one here means the ORDER BY changed without the doc", got, firstID)
	}
}

// TestGetProcessNodeByCoreNodeName_MissStaysErrNoRows: a name no row carries
// is sql.ErrNoRows. resolveProjectionNode reads that as the ordinary "not ours"
// (most deliveries land at a node that is no Edge process node) and logs any
// other error as a read failure, so a miss reported another way would log
// every such delivery as a fault.
func TestGetProcessNodeByCoreNodeName_MissStaysErrNoRows(t *testing.T) {
	db := testDB(t)
	twoProcessesOneSlot(t, db, "SHARED_SLOT")

	_, err := db.GetProcessNodeByCoreNodeName("A_SLOT_THIS_EDGE_DOES_NOT_OWN")
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("miss returned %v, want sql.ErrNoRows — the projection and the delivered fallback "+
			"both branch on it and both treat it as the ordinary 'not ours' answer", err)
	}
}

// TestGetProcessNodeByCoreNodeName_PrefersTheLiveRow: a position removed and
// re-added under the same Core name leaves tombstones and a live row with the
// highest id, and the lookup answers the live row. Lowest id still decides
// within the live rows (the stability test above).
//
// Scar: the lookup once applied lowest id across live and retired rows
// together and answered the tombstone, so an adjustment landed on a slot
// nobody can see while the live row's tile read a count that did not move.
func TestGetProcessNodeByCoreNodeName_PrefersTheLiveRow(t *testing.T) {
	db := testDB(t)
	firstID, _ := twoProcessesOneSlot(t, db, "SHARED_SLOT")

	// Retire BOTH rows carrying the name, then re-add one in the first
	// process: the tombstones stay (soft delete is a foreign-key decision —
	// see processes.DeleteNode), and the new live row has the HIGHEST id of
	// the three. The old answer, lowest id over all rows, is the tombstone.
	if err := db.DeleteProcessNode(firstID); err != nil {
		t.Fatalf("retire first: %v", err)
	}
	rows, err := db.Query(`SELECT id FROM process_nodes WHERE core_node_name='SHARED_SLOT' AND deleted_at IS NULL`)
	if err != nil {
		t.Fatalf("list live: %v", err)
	}
	var live []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		live = append(live, id)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close rows: %v", err)
	}
	for _, id := range live {
		if err := db.DeleteProcessNode(id); err != nil {
			t.Fatalf("retire %d: %v", id, err)
		}
	}

	var processID int64
	if err := db.QueryRow(`SELECT process_id FROM process_nodes WHERE id=?`, firstID).Scan(&processID); err != nil {
		t.Fatalf("read process id: %v", err)
	}
	_, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "SHARED_SLOT", Name: "SHARED_SLOT", Sequence: 9, Enabled: true,
	})
	if err != nil {
		t.Fatalf("re-add under the same name: %v", err)
	}

	n, err := db.GetProcessNodeByCoreNodeName("SHARED_SLOT")
	if err != nil || n == nil {
		t.Fatalf("lookup after re-add: node=%v err=%v", n, err)
	}
	if n.DeletedAt != nil {
		t.Fatalf("lookup answered the retired row (id %d, deleted_at set) — the position was removed and "+
			"re-added under the same Core name, and the resolution must follow the live row, not the tombstone", n.ID)
	}
}
