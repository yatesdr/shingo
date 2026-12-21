package service

import (
	"context"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/internal/testdb"
	"shingoedge/store"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// The tests in this file hold a press-index extension position (made with no
// operator_station_id) on the board of the changeover that works it
// (adoptChangeoverParticipants).

// positionScenario builds a process with one stationed press node and one
// STATIONLESS position node, an active changeover with a task on the press, and an
// indexed_over participant for the position owned by that task. That is exactly the
// same-bin-type press-index shape: the position owns no task and no station.
func positionScenario(t *testing.T) (db *store.DB, stationID, pressNodeID, positionNodeID, changeoverID int64) {
	t.Helper()
	db = testdb.Open(t)

	processID, err := db.CreateProcess("POSITION-PROC", "child tile", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	stationID, err = db.CreateOperatorStation(stations.Input{
		ProcessID: processID, Code: "POSITION-ST", Name: "Position Station", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create station")
	pressNodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, OperatorStationID: &stationID,
		CoreNodeName: "PLN_A1", Code: "PLNA1", Name: "Press A1", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create press node")
	// The position: NO operator_station_id — exactly how changeover_service.go
	// auto-creates an extension position.
	positionNodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "PLN_A2", Code: "PLNA2", Name: "Press A2 Position", Sequence: 2, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create position node")

	res, err := db.Exec(`INSERT INTO process_changeovers (process_id, to_style_id, state, called_by)
		VALUES (?, 1, 'active', 'test')`, processID)
	testutil.MustNoErr(t, err, "insert changeover")
	changeoverID, _ = res.LastInsertId()

	tres, err := db.Exec(`INSERT INTO changeover_node_tasks
		(process_changeover_id, process_node_id, situation, state)
		VALUES (?, ?, 'swap', 'swap_required')`, changeoverID, pressNodeID)
	testutil.MustNoErr(t, err, "insert task")
	taskID, _ := tres.LastInsertId()

	for _, p := range []struct {
		name  string
		node  int64
		role  string
		owner *int64
	}{
		{"PLN_A1", pressNodeID, domain.ParticipantRoleTask, &taskID},
		{"PLN_A2", positionNodeID, domain.ParticipantRoleIndexedOver, &taskID},
	} {
		if _, err := db.Exec(`INSERT INTO changeover_participants
			(process_changeover_id, core_node_name, process_node_id, role, owning_task_id)
			VALUES (?, ?, ?, ?, ?)`, changeoverID, p.name, p.node, p.role, p.owner); err != nil {
			t.Fatalf("insert participant %s: %v", p.name, err)
		}
	}
	// No station-level task: a station's task map comes from its nodes' tasks
	// alone.
	return db, stationID, pressNodeID, positionNodeID, changeoverID
}

// TestListParticipantsWithStation_ResolvesPositionViaOwner pins the shared
// resolver: a stationless position resolves to its owning task's node's station,
// and reports WHICH rule answered.
func TestListParticipantsWithStation_ResolvesPositionViaOwner(t *testing.T) {
	db, stationID, _, positionNodeID, changeoverID := positionScenario(t)

	parts, err := db.ListParticipantsWithStation(changeoverID)
	testutil.MustNoErr(t, err, "resolve")
	byName := map[string]processes.ParticipantWithStation{}
	for _, p := range parts {
		byName[p.CoreNodeName] = p
	}

	press := byName["PLN_A1"]
	if press.StationID == nil || *press.StationID != stationID || press.StationSource != "own" {
		t.Errorf("press resolved to %v/%q, want %d/own", press.StationID, press.StationSource, stationID)
	}

	position := byName["PLN_A2"]
	if position.StationID == nil {
		t.Fatal("stationless position resolved to NO station — it would render nowhere, which is the bug")
	}
	if *position.StationID != stationID {
		t.Errorf("position station = %d, want %d (its owning task's node's station)", *position.StationID, stationID)
	}
	if position.StationSource != "owner" {
		t.Errorf("position StationSource = %q, want owner", position.StationSource)
	}
	if position.ProcessNodeID == nil || *position.ProcessNodeID != positionNodeID {
		t.Errorf("position process_node_id = %v, want %d", position.ProcessNodeID, positionNodeID)
	}
}

// TestBuildView_StationlessPositionRendersAsChildTile is the affordance itself: the
// position must appear on the press's station, marked as a child so the board can
// suppress a release button it has no work for.
func TestBuildView_StationlessPositionRendersAsChildTile(t *testing.T) {
	db, stationID, _, positionNodeID, _ := positionScenario(t)
	svc := NewStationService(db)

	view, err := svc.BuildView(context.Background(), stationID)
	testutil.MustNoErr(t, err, "BuildView")

	var position *domain.StationNodeView
	for i := range view.Nodes {
		if view.Nodes[i].Node.ID == positionNodeID {
			position = &view.Nodes[i]
			break
		}
	}
	if position == nil {
		t.Fatal("stationless position is absent from its press's station view — " +
			"this is the invisibility that made operators fork-truck those positions")
	}
	if position.ChildOfNode == "" {
		t.Error("position tile is not marked as a child; the board cannot suppress its release button")
	}
	if position.ChildOfNode != "Press A1" {
		t.Errorf("ChildOfNode = %q, want the owning node's display name %q", position.ChildOfNode, "Press A1")
	}
	// A child tile owns no task — that is precisely why it needs the marker
	// rather than a task-derived render.
	if position.ChangeoverTask != nil {
		t.Errorf("position unexpectedly owns a task (%+v); indexed_over positions mint none", position.ChangeoverTask)
	}
}

// TestBuildView_TaskAttachesWithoutAStationTaskRow: a station's view gets its
// nodes' tasks with no station-level task (none is kept since Edge v78).
func TestBuildView_TaskAttachesWithoutAStationTaskRow(t *testing.T) {
	db, stationID, pressNodeID, _, _ := positionScenario(t)
	svc := NewStationService(db)

	view, err := svc.BuildView(context.Background(), stationID)
	testutil.MustNoErr(t, err, "BuildView")

	for i := range view.Nodes {
		if view.Nodes[i].Node.ID != pressNodeID {
			continue
		}
		if view.Nodes[i].ChangeoverTask == nil {
			t.Fatal("press node has no ChangeoverTask despite one existing — " +
				"the station-task guard must not gate the node-task map")
		}
		return
	}
	t.Fatal("press node missing from its own station view")
}

// TestBuildView_ChangeoverDoneIsTheGatesAnswer: a tile's changeover_done is
// the task's IsTerminal for its situation, what the cutover gate reads, so the
// station footer's count and the gate agree: released is done, a swap's
// line_cleared is not (its new bin is still to come), swap_required is not.
func TestBuildView_ChangeoverDoneIsTheGatesAnswer(t *testing.T) {
	db, stationID, pressNodeID, _, changeoverID := positionScenario(t)
	svc := NewStationService(db)
	for _, c := range []struct {
		state domain.NodeTaskState
		done  bool
	}{{domain.NodeTaskSwapRequired, false}, {domain.NodeTaskLineCleared, false}, {domain.NodeTaskReleased, true}} {
		_, err := db.Exec(`UPDATE changeover_node_tasks SET state=? WHERE process_changeover_id=? AND process_node_id=?`,
			c.state, changeoverID, pressNodeID)
		testutil.MustNoErr(t, err, "set the task's state")
		view, err := svc.BuildView(context.Background(), stationID)
		testutil.MustNoErr(t, err, "BuildView")
		found := false
		for _, n := range view.Nodes {
			if n.Node.ID == pressNodeID {
				found = true
				if n.ChangeoverDone != c.done {
					t.Errorf("%s: changeover_done = %v, want %v", c.state, n.ChangeoverDone, c.done)
				}
			}
		}
		if !found {
			t.Fatalf("%s: the press node is not on its own station's view", c.state)
		}
	}
}

// fanOutScenario is the position scenario's sibling: the stationless position
// gets its own task, as a changeover that fans out does (a tote-to-bin change
// drops every press position independently). Station resolution walks own,
// then the owning task's node; for a self-owning task both are the same
// stationless row, so the position resolves to no station.
func fanOutScenario(t *testing.T) (db *store.DB, stationID, pressNodeID, positionNodeID int64) {
	t.Helper()
	db = testdb.Open(t)

	processID, err := db.CreateProcess("FANOUT-PROC", "fan out", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	stationID, err = db.CreateOperatorStation(stations.Input{
		ProcessID: processID, Code: "FAN-ST", Name: "Fan Station", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create station")
	pressNodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, OperatorStationID: &stationID,
		CoreNodeName: "PLN_B1", Code: "PLNB1", Name: "Press B1", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create press node")
	positionNodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "PLN_B2", Code: "PLNB2", Name: "Press B2 Position", Sequence: 2, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create position node")

	// The press-index claim the fan-out derives FROM. Only the FRONT position
	// carries a style_node_claims row; the position exists solely as this claim's
	// paired_core_node. That asymmetry is the whole reason a fanned-out position has
	// no claim of its own to render from.
	styleID, err := db.CreateStyle("FANOUT-STYLE", "", processID)
	testutil.MustNoErr(t, err, "create style")
	testutil.MustNoErr(t, db.SetActiveStyle(processID, &styleID), "set active style")
	claimID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "PLN_B1", Role: protocol.ClaimRoleProduce,
		SwapMode: protocol.SwapModeTwoRobotPressIndex, PayloadCode: "TOTE-A",
		UOPCapacity: 120, PairedCoreNode: "PLN_B2",
		InboundSource: "SMN_IN", OutboundDestination: "SMN_OUT",
	})
	testutil.MustNoErr(t, err, "upsert press-index claim")

	res, err := db.Exec(`INSERT INTO process_changeovers (process_id, to_style_id, state, called_by)
		VALUES (?, 1, 'active', 'test')`, processID)
	testutil.MustNoErr(t, err, "insert changeover")
	changeoverID, _ := res.LastInsertId()

	// The fan-out: BOTH positions get their own drop task. Each records the
	// press-index claim it was planned from — a synthesized per-position claim
	// carries its PARENT's ID, so both tasks point at the one front-position row.
	mkTask := func(nodeID int64) int64 {
		tres, terr := db.Exec(`INSERT INTO changeover_node_tasks
			(process_changeover_id, process_node_id, from_claim_id, situation, state)
			VALUES (?, ?, ?, 'drop', 'staging_requested')`, changeoverID, nodeID, claimID)
		if terr != nil {
			t.Fatalf("insert task for node %d: %v", nodeID, terr)
		}
		id, _ := tres.LastInsertId()
		return id
	}
	pressTaskID := mkTask(pressNodeID)
	positionTaskID := mkTask(positionNodeID)

	// Both participants are role=task owning their OWN task — the position's owner
	// is itself, which is what collapses station resolution to nil.
	for _, p := range []struct {
		name  string
		node  int64
		owner int64
	}{
		{"PLN_B1", pressNodeID, pressTaskID},
		{"PLN_B2", positionNodeID, positionTaskID},
	} {
		if _, err := db.Exec(`INSERT INTO changeover_participants
			(process_changeover_id, core_node_name, process_node_id, role, owning_task_id)
			VALUES (?, ?, ?, ?, ?)`, changeoverID, p.name, p.node, domain.ParticipantRoleTask, p.owner); err != nil {
			t.Fatalf("insert participant %s: %v", p.name, err)
		}
	}
	return db, stationID, pressNodeID, positionNodeID
}

// TestBuildView_FannedOutPositionStillRenders: a stationless position that
// owns its own task appears on the board running the changeover, or the robot
// parked there can never be released.
//
// Scar: at Hopkinsville a tote-to-bin changeover fanned out, two press
// positions vanished from the board, and the two robots parked at them could
// not be released: there was no tile to press.
func TestBuildView_FannedOutPositionStillRenders(t *testing.T) {
	db, stationID, _, positionNodeID := fanOutScenario(t)
	svc := NewStationService(db)

	view, err := svc.BuildView(context.Background(), stationID)
	testutil.MustNoErr(t, err, "BuildView")

	var position *domain.StationNodeView
	for i := range view.Nodes {
		if view.Nodes[i].Node.ID == positionNodeID {
			position = &view.Nodes[i]
			break
		}
	}
	if position == nil {
		t.Fatal("fanned-out stationless position is absent from the board running its changeover — " +
			"its parked robot would have no tile to release from (HK 2026-07-28)")
	}
	// It owns real work, so it must carry its task: isReleaseReady reads
	// changeover_task and bails without it, so no task means no blue
	// release-ready glow no matter how the tile renders.
	if position.ChangeoverTask == nil {
		t.Fatal("fanned-out position has no ChangeoverTask — the release-ready glow keys on it")
	}
	// Owning its own task, it is nobody's child; naming itself its own parent
	// would be meaningless.
	if position.ChildOfNode != "" {
		t.Errorf("ChildOfNode = %q, want empty — a self-owning position is its own tile", position.ChildOfNode)
	}
}

// TestBuildView_StationlessPositionStaysOffUnrelatedBoards guards the blast radius
// of the orphan fallback: adopting "any stationless participant" must not leak
// a position onto a station that owns none of the changeover's work. A permanent
// tile on a paired on-deck position is actively harmful — LoadBin refuses to
// stamp a part there because doing so hung a press-index swap once already.
func TestBuildView_StationlessPositionStaysOffUnrelatedBoards(t *testing.T) {
	db, _, _, positionNodeID := fanOutScenario(t)

	// A second station on the same process that owns NO changeover task.
	var processID int64
	testutil.MustNoErr(t, db.QueryRow(`SELECT process_id FROM process_nodes WHERE id=?`, positionNodeID).Scan(&processID), "read process id")
	otherID, err := db.CreateOperatorStation(stations.Input{
		ProcessID: processID, Code: "OTHER-ST", Name: "Other Station", Sequence: 2, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create other station")
	if _, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, OperatorStationID: &otherID,
		CoreNodeName: "PLN_Z9", Code: "PLNZ9", Name: "Unrelated", Sequence: 1, Enabled: true,
	}); err != nil {
		t.Fatalf("create unrelated node: %v", err)
	}

	view, err := NewStationService(db).BuildView(context.Background(), otherID)
	testutil.MustNoErr(t, err, "BuildView")
	for i := range view.Nodes {
		if view.Nodes[i].Node.ID == positionNodeID {
			t.Fatal("stationless position leaked onto a board that owns none of the changeover's work")
		}
	}
}

// positionView finds one node's view on a station board, failing the test if the
// tile is absent (an absent tile is its own regression, pinned above).
func positionView(t *testing.T, db *store.DB, stationID, nodeID int64) *domain.StationNodeView {
	t.Helper()
	view, err := NewStationService(db).BuildView(context.Background(), stationID)
	testutil.MustNoErr(t, err, "BuildView")
	for i := range view.Nodes {
		if view.Nodes[i].Node.ID == nodeID {
			return &view.Nodes[i]
		}
	}
	t.Fatalf("node %d missing from station %d view", nodeID, stationID)
	return nil
}

// TestBuildView_FannedOutPositionGetsSynthesizedClaim: a fanned-out position's
// tile carries the per-position claim the planner built, since the operator
// modal keys its whole action region off the claim.
//
// Scar: at Hopkinsville such a position rendered claimless: the tile glowed
// release-ready off its task while the modal offered no buttons, and two
// robots sat at a staged wait until the operator cancelled their orders and
// drove the bins out by hand.
func TestBuildView_FannedOutPositionGetsSynthesizedClaim(t *testing.T) {
	db, stationID, pressNodeID, positionNodeID := fanOutScenario(t)

	position := positionView(t, db, stationID, positionNodeID)
	if position.ActiveClaim == nil {
		t.Fatal("fanned-out position has no ActiveClaim — every claim-keyed gate fails closed " +
			"and its modal renders no release button (HK 2026-08-05)")
	}
	if position.ActiveClaim.CoreNodeName != "PLN_B2" {
		t.Errorf("synthesized claim CoreNodeName = %q, want the POSITION's own name PLN_B2 — "+
			"handing it the parent's identity would make the tile act on the parent's work",
			position.ActiveClaim.CoreNodeName)
	}
	if position.ActiveClaim.SwapMode != domain.SwapModePressPosition {
		t.Errorf("synthesized claim SwapMode = %q, want %q",
			position.ActiveClaim.SwapMode, domain.SwapModePressPosition)
	}
	// Inherited from the parent — the payload physically on the position.
	if position.ActiveClaim.PayloadCode != "TOTE-A" {
		t.Errorf("synthesized claim PayloadCode = %q, want TOTE-A inherited from the parent claim",
			position.ActiveClaim.PayloadCode)
	}
	// Geometry fields must be cleared, or the position reads as its own parent and
	// the planner/view could fan it out again.
	if position.ActiveClaim.PairedCoreNode != "" {
		t.Errorf("synthesized claim kept press-index geometry (paired=%q), want it cleared",
			position.ActiveClaim.PairedCoreNode)
	}

	// The front position must keep its REAL persisted claim, untouched.
	press := positionView(t, db, stationID, pressNodeID)
	if press.ActiveClaim == nil || press.ActiveClaim.SwapMode != protocol.SwapModeTwoRobotPressIndex {
		t.Errorf("front position claim = %+v, want the persisted two_robot_press_index row", press.ActiveClaim)
	}
	// And it declares its pair released as one — the property the modal's
	// pair-wait arm reads instead of the mode name.
	if !press.ReleasesAsPair {
		t.Error("front press-index position reports releases_as_pair=false — its held pair would fall " +
			"to a single leg's button instead of reading as one wait")
	}
}

// TestBuildView_FannedOutPositionRoutesToPlainRelease pins the modal path the
// synthesized claim must land on. operator-modal.js picks its action region in
// order: manual_swap loader UI, then swap_ready (consolidated two-robot
// release), then the pair "WAITING FOR OTHER ROBOT" hold (releases_as_pair and
// two linked legs), then the plain `staged` single-order RELEASE.
//
// A fanned-out position is a standalone evac with no sibling leg, so it falls
// through to the last branch, as the front position does; either two-robot
// branch would give a disabled WAITING button, so the misses are asserted too.
func TestBuildView_FannedOutPositionRoutesToPlainRelease(t *testing.T) {
	db, stationID, _, positionNodeID := fanOutScenario(t)

	position := positionView(t, db, stationID, positionNodeID)
	if position.ActiveClaim == nil {
		t.Fatal("no ActiveClaim; covered by TestBuildView_FannedOutPositionGetsSynthesizedClaim")
	}
	if position.ActiveClaim.SwapMode == protocol.SwapModeManualSwap {
		t.Error("position claims manual_swap — the modal would render the loader demand queue, " +
			"and LoadBin must never stamp a part on an on-deck press position")
	}
	if position.ActiveClaim.SwapMode.IsTwoRobot() {
		t.Errorf("SwapMode %q reports IsTwoRobot — ComputeSwapReady would gate the position on a "+
			"sibling leg it does not have, disabling its release", position.ActiveClaim.SwapMode)
	}
	if position.SwapReady {
		t.Error("position reports swap_ready — the modal would offer the consolidated two-robot " +
			"release for a standalone evac with no sibling")
	}
	if position.ReleasesAsPair {
		t.Error("position reports releases_as_pair — the modal's pair-wait arm is keyed on it, and a " +
			"standalone evac released on its own must not be read as half of a pair")
	}
}

// TestBuildView_IndexedOverPositionStaysClaimless is the blast-radius guard on the
// fallback: it must fire ONLY for a position that owns its own task. A same-bin-type
// press-index position rides along on the front position's task, owns no work, and
// renders as a child tile that deliberately offers nothing. Giving it a claim
// would make it look actionable and re-open the LoadBin hazard the child-tile
// branch exists to prevent.
func TestBuildView_IndexedOverPositionStaysClaimless(t *testing.T) {
	db, stationID, _, positionNodeID, _ := positionScenario(t)

	position := positionView(t, db, stationID, positionNodeID)
	if position.ChangeoverTask != nil {
		t.Fatal("scenario invariant broken: an indexed_over position mints no task")
	}
	if position.ActiveClaim != nil {
		t.Errorf("indexed_over position was given a claim (%+v) — it owns no work, and a claim "+
			"makes an on-deck position look actionable", position.ActiveClaim)
	}
}
