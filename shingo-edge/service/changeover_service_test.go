package service

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/internal/testdb"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// TestChangeover_CreateAtomic exercises ChangeoverService.Create in
// the full-fixture path: existing process node reused, new node auto-
// created, station tasks inserted, runtime rows ensured, target
// style + production state flipped on the process.

func TestChangeover_CreateAtomic(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := NewChangeoverService(db)

	pid, fromStyle := testdb.SeedProcessStyle(t, db, "P", "S-FROM")
	toStyle, _ := db.CreateStyle("S-TO", "", pid)
	sid, _ := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "S"})
	// Seed an existing process node (the atomic create should reuse it
	// instead of auto-creating a duplicate).
	existNode, _ := db.CreateProcessNode(processes.NodeInput{
		ProcessID: pid, OperatorStationID: &sid, CoreNodeName: "N-EXIST",
		Code: "NE", Name: "NE", Sequence: 1, Enabled: true,
	})
	existingNodes, _ := db.ListProcessNodesByProcess(pid)

	cid, err := svc.Create(
		pid, &fromStyle, toStyle, "alice", "swap A",
		[]int64{sid},
		[]processes.NodeTaskInput{
			{ProcessID: pid, CoreNodeName: "N-EXIST", Situation: "refill", State: "waiting"},
			{ProcessID: pid, CoreNodeName: "N-NEW", Situation: "introduce", State: "waiting"},
		},
		[]domain.ParticipantInput{
			{CoreNodeName: "N-EXIST", Role: domain.ParticipantRoleTask},
			{CoreNodeName: "N-NEW", Role: domain.ParticipantRoleTask},
			{CoreNodeName: "N-INDEXED", Role: domain.ParticipantRoleIndexedOver, OwningTaskCoreNode: "N-EXIST"},
		},
		existingNodes,
	)
	testutil.MustNoErr(t, err, "create changeover")
	if cid == 0 {
		t.Fatal("expected nonzero id")
	}

	// Process target style updated — the changeover word the screens show
	// derives from this pointer; there is no stored production_state
	// (migration v16 dropped it).
	proc, _ := db.GetProcess(pid)
	if proc.TargetStyleID == nil || *proc.TargetStyleID != toStyle {
		t.Errorf("target style = %v, want %d", proc.TargetStyleID, toStyle)
	}

	// Station tasks created.
	stTasks, _ := db.ListChangeoverStationTasks(cid)
	if len(stTasks) != 1 || stTasks[0].OperatorStationID != sid || stTasks[0].State != domain.StationTaskWaiting {
		t.Errorf("station tasks: %+v", stTasks)
	}

	// Node tasks: one reuses existing, one auto-creates.
	nodeTasks, _ := db.ListChangeoverNodeTasks(cid)
	if len(nodeTasks) != 2 {
		t.Fatalf("node tasks len = %d", len(nodeTasks))
	}
	var reusedExisting bool
	for _, nt := range nodeTasks {
		if nt.ProcessNodeID == existNode {
			reusedExisting = true
		}
	}
	if !reusedExisting {
		t.Error("expected the existing process node to be reused")
	}

	// Runtime rows created for every node task.
	for _, nt := range nodeTasks {
		if _, err := db.GetProcessNodeRuntime(nt.ProcessNodeID); err != nil {
			t.Errorf("runtime missing for node %d: %v", nt.ProcessNodeID, err)
		}
	}

	// Active changeover lookup.
	active, err := db.GetActiveProcessChangeover(pid)
	if err != nil || active.ID != cid {
		t.Errorf("active: %v %+v", err, active)
	}
	if active.FromStyleName != "S-FROM" || active.ToStyleName != "S-TO" {
		t.Errorf("joined style names: %+v", active)
	}
}

// TestChangeover_ListingExclusionByCompletedState: ListProcessChangeovers
// returns every row whatever its state, GetActiveProcessChangeover filters the
// terminal ones out in SQL, and a completed row carries completed_at.
func TestChangeover_ListingExclusionByCompletedState(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := NewChangeoverService(db)

	pid, fromStyle := testdb.SeedProcessStyle(t, db, "P", "F")
	toStyle, _ := db.CreateStyle("T", "", pid)

	cid, err := svc.Create(pid, &fromStyle, toStyle, "x", "", nil, nil, nil, nil)
	testutil.MustNoErr(t, err, "create")

	// Second changeover to test listing and exclusion-by-state.
	cid2, _ := svc.Create(pid, &fromStyle, toStyle, "y", "", nil, nil, nil, nil)
	_ = cid2

	list, _ := db.ListProcessChangeovers(pid)
	if len(list) != 2 {
		t.Errorf("list len = %d", len(list))
	}

	// Mark first as completed → GetActive returns the remaining one only.
	testutil.MustNoErr(t, db.UpdateProcessChangeoverState(cid, domain.ChangeoverCompleted), "complete")
	active, err := db.GetActiveProcessChangeover(pid)
	testutil.MustNoErr(t, err, "get active after complete")
	if active.ID == cid {
		t.Error("active still points at completed changeover")
	}

	// Completed changeover has completed_at populated.
	histList, _ := db.ListProcessChangeovers(pid)
	var completed *processes.Changeover
	for i := range histList {
		if histList[i].ID == cid {
			completed = &histList[i]
		}
	}
	if completed == nil || completed.CompletedAt == nil {
		t.Errorf("expected completed_at to be populated: %+v", completed)
	}
}

// TestChangeover_ListingExclusionByCancelledState mirrors the Completed
// sibling for the other terminal state. Cancelled is the second terminal
// in the ChangeoverState enum; GetActiveProcessChangeover excludes it at
// the SQL layer via the same NOT IN clause, and completed_at populates
// on the same transition path.
func TestChangeover_ListingExclusionByCancelledState(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := NewChangeoverService(db)

	pid, fromStyle := testdb.SeedProcessStyle(t, db, "PC", "FC")
	toStyle, _ := db.CreateStyle("TC", "", pid)

	cid, err := svc.Create(pid, &fromStyle, toStyle, "x", "", nil, nil, nil, nil)
	testutil.MustNoErr(t, err, "create")
	cid2, _ := svc.Create(pid, &fromStyle, toStyle, "y", "", nil, nil, nil, nil)
	_ = cid2

	// Mark first as cancelled — GetActive returns the remaining one only.
	testutil.MustNoErr(t, db.UpdateProcessChangeoverState(cid, domain.ChangeoverCancelled), "cancel")
	active, err := db.GetActiveProcessChangeover(pid)
	testutil.MustNoErr(t, err, "get active after cancel")
	if active.ID == cid {
		t.Error("active still points at cancelled changeover")
	}

	// Cancelled changeover has completed_at populated (the column doubles
	// as a finalized-at marker for both terminal states; see
	// UpdateChangeoverStateWithTrigger's IsTerminal branch).
	histList, _ := db.ListProcessChangeovers(pid)
	var cancelled *processes.Changeover
	for i := range histList {
		if histList[i].ID == cid {
			cancelled = &histList[i]
		}
	}
	if cancelled == nil || cancelled.CompletedAt == nil {
		t.Errorf("expected completed_at to be populated on cancelled row: %+v", cancelled)
	}
}

func TestChangeover_NodeAndStationTaskMutations(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := NewChangeoverService(db)

	pid, fromStyle := testdb.SeedProcessStyle(t, db, "P", "F")
	toStyle, _ := db.CreateStyle("T", "", pid)
	sid, _ := db.CreateOperatorStation(stations.Input{ProcessID: pid, Name: "S"})

	// We also want node tasks filtered by station.
	nid, _ := db.CreateProcessNode(processes.NodeInput{
		ProcessID: pid, OperatorStationID: &sid, CoreNodeName: "N",
		Code: "N", Name: "N", Sequence: 1, Enabled: true,
	})
	existingNodes, _ := db.ListProcessNodesByProcess(pid)

	cid, err := svc.Create(pid, &fromStyle, toStyle, "x", "",
		[]int64{sid},
		[]processes.NodeTaskInput{{ProcessID: pid, CoreNodeName: "N", Situation: "refill", State: "waiting"}},
		nil,
		existingNodes)
	testutil.MustNoErr(t, err, "create")

	// Station task lookup + update.
	st, err := db.GetChangeoverStationTaskByStation(cid, sid)
	testutil.MustNoErr(t, err, "get station task")
	testutil.MustNoErr(t, db.UpdateChangeoverStationTaskState(st.ID, domain.StationTaskInProgress), "update station task")
	st2, _ := db.GetChangeoverStationTaskByStation(cid, sid)
	if st2.State != domain.StationTaskInProgress {
		t.Errorf("station task state = %q", st2.State)
	}

	// Node task lookup + update + link orders.
	nt, err := db.GetChangeoverNodeTaskByNode(cid, nid)
	testutil.MustNoErr(t, err, "get node task")
	// Note: pre-NodeTaskState-typing this used "in_progress" as a CRUD
	// fixture state, but no Go producer writes that value. Using a real
	// NodeTaskState constant here makes the round-trip exercise representative
	// of the actual lifecycle.
	testutil.MustNoErr(t, db.UpdateChangeoverNodeTaskState(nt.ID, domain.NodeTaskStagingRequested), "update node task")

	// Link material orders.
	orderA, _ := db.CreateOrder("next", "retrieve", &nid, false, 1, "", "", "", protocol.Height{}, false, "", "", "")
	orderB, _ := db.CreateOrder("old", "retrieve", &nid, false, 1, "", "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, db.LinkChangeoverNodeOrders(nt.ID, &orderA, &orderB), "link orders")
	nt2, _ := db.GetChangeoverNodeTaskByNode(cid, nid)
	if nt2.State != domain.NodeTaskStagingRequested {
		t.Errorf("node task state = %q", nt2.State)
	}
	if nt2.NextMaterialOrderID == nil || *nt2.NextMaterialOrderID != orderA {
		t.Errorf("next material = %v", nt2.NextMaterialOrderID)
	}
	if nt2.OldMaterialReleaseOrderID == nil || *nt2.OldMaterialReleaseOrderID != orderB {
		t.Errorf("old material = %v", nt2.OldMaterialReleaseOrderID)
	}

	// Partial link (only old) — COALESCE keeps previous next.
	orderC, _ := db.CreateOrder("old2", "retrieve", &nid, false, 1, "", "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, db.LinkChangeoverNodeOrders(nt.ID, nil, &orderC), "partial link")
	nt3, _ := db.GetChangeoverNodeTaskByNode(cid, nid)
	if nt3.NextMaterialOrderID == nil || *nt3.NextMaterialOrderID != orderA {
		t.Errorf("partial link: next should be preserved: %v", nt3.NextMaterialOrderID)
	}
	if nt3.OldMaterialReleaseOrderID == nil || *nt3.OldMaterialReleaseOrderID != orderC {
		t.Errorf("partial link: old should be updated: %v", nt3.OldMaterialReleaseOrderID)
	}

	// ListChangeoverNodeTasksByStation — only node tasks for nodes attached to sid.
	byStation, err := db.ListChangeoverNodeTasksByStation(cid, sid)
	testutil.MustNoErr(t, err, "list by station")
	if len(byStation) != 1 {
		t.Errorf("by station = %d, want 1", len(byStation))
	}
}

// TestChangeover_CreateMintsOnASwitchedOffLine: Create given a node task at a
// node the process has no row for, on a line a person switched auto-reorder
// off for. The row it mints takes the line's switch, as every new runtime
// row does (processes.EnsureRuntimeRow), and is written as the seat door
// writes a mint's row (processes.InsertSeat): a position on no screen, its
// code the node's name.
//
// Scar: Create's own insert started the minted row's runtime with no hold, so
// a switched-off line's new position asked for material.
func TestChangeover_CreateMintsOnASwitchedOffLine(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := NewChangeoverService(db)
	pid, fromStyle := testdb.SeedProcessStyle(t, db, "SYN-P", "SYN-FROM")
	toStyle, err := db.CreateStyle("SYN-TO", "", pid)
	testutil.MustNoErr(t, err, "to style")
	_, err = processes.FlipAutoReorder(db.DB, pid, false, "SYN-LEAD", "test", time.Now())
	testutil.MustNoErr(t, err, "the line switched off")

	_, err = svc.Create(pid, &fromStyle, toStyle, "x", "", nil,
		[]processes.NodeTaskInput{{ProcessID: pid, CoreNodeName: "SYN-MINTED", Situation: "add", State: "waiting"}},
		nil, nil)
	testutil.MustNoErr(t, err, "create changeover")
	n, err := db.GetProcessNodeByCoreNodeName("SYN-MINTED")
	testutil.MustNoErr(t, err, "the minted row")
	if n.Code != "SYN-MINTED" || n.Derived || n.OperatorStationID != nil || !n.Enabled {
		t.Errorf("minted row: code %q derived %v on screen %v enabled %v; want a position on no screen named "+
			"for its node", n.Code, n.Derived, n.OperatorStationID != nil, n.Enabled)
	}
	rt, err := db.GetProcessNodeRuntime(n.ID)
	testutil.MustNoErr(t, err, "the minted row's runtime")
	if rt.ReorderHold != domain.ReorderHoldPersonOff || rt.ReorderHoldNote != "SYN-LEAD" {
		t.Errorf("the minted row on a switched-off line holds %q by %q, want the line's off by SYN-LEAD",
			rt.ReorderHold, rt.ReorderHoldNote)
	}
}
