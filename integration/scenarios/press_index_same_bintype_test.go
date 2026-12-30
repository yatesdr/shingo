// A same-bin-type press-index changeover, end to end. When the from- and
// to-style share a bin type the per-position diff pass skips the paired
// position, so it owns no task and no order; the index motion still places a
// bin on it, which unrelated dispatch could also fill. The changeover makes the
// position an indexed_over participant of the press's task instead.
//
//go:build docker

package scenarios

import (
	"context"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/service"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
	edgeharness "shingoedge/testharness"

	edgeorders "shingoedge/orders"
)

// TestScenario_V2_SameBinTypePressIndex_EndToEnd: indexed_over participant
// rows exist for the paired position; intake is refused there for the whole
// changeover window; an unrelated node on the same process still accepts
// orders; the position renders as a child tile (child_of_node set), by which
// the board suppresses its release button; and the cutover completes and the
// position's gate reopens after it.
//
// Scar: with no participant row the position appeared nowhere and was gated by
// nothing, and two bins landed on one node: at Hopkinsville operators moved
// positions by fork truck.
func TestScenario_V2_SameBinTypePressIndex_EndToEnd(t *testing.T) {
	t.Parallel()
	const stationID = "edge.test"
	edge := edgeharness.NewEdge(t, stationID)
	// SAME type for both payloads, which is what makes this the same-bin-type
	// scenario.
	edge.Engine.SetPayloadBinTypes([]protocol.PayloadBinTypeInfo{
		{PayloadCode: "V2-OLD-PART", BinTypeCode: "TOTE-STD"},
		{PayloadCode: "V2-NEW-PART", BinTypeCode: "TOTE-STD"},
	})

	// ── Seed: press (stationed) + paired position (row, NO station) + bystander ──
	processID, err := edge.DB.CreateProcess("V2-PROC", "same-bin-type press-index", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	opStationID, err := edge.DB.CreateOperatorStation(stations.Input{
		ProcessID: processID, Code: "V2-ST", Name: "V2 Station", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create station")
	pressID, err := edge.DB.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, OperatorStationID: &opStationID,
		CoreNodeName: "PLN-V2-A", Code: "V2A", Name: "V2 Press", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create press node")
	// The paired position: a process_nodes row with NO station of its own.
	positionID, err := edge.DB.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "PLN-V2-B", Code: "V2B", Name: "V2 Press Position", Sequence: 2, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create position node")
	// The bystander: same process, not in the changeover (a loader at
	// Springfield is the case).
	bystanderID, err := edge.DB.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, OperatorStationID: &opStationID,
		CoreNodeName: "SMN-V2-L", Code: "V2L", Name: "V2 Loader", Sequence: 3, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create bystander node")

	fromStyleID, err := edge.DB.CreateStyle("V2-From", "from", processID)
	testutil.MustNoErr(t, err, "create from style")
	toStyleID, err := edge.DB.CreateStyle("V2-To", "to", processID)
	testutil.MustNoErr(t, err, "create to style")
	testutil.MustNoErr(t, edge.DB.SetActiveStyle(processID, &fromStyleID), "set active style")

	// Press-index claims on the press, both styles, DIFFERENT payloads the stub
	// Core reports as the SAME bin type: the no-fan-out case. Produce, as a
	// produce press shifts empties, right for either part; a consume press
	// changing part is planned position by position
	// (TestChangeoverRules_9_AConsumePressChangingPartDoesNotShift).
	for _, c := range []processes.NodeClaimInput{
		{
			StyleID: fromStyleID, CoreNodeName: "PLN-V2-A",
			Role: "produce", SwapMode: "two_robot_press_index",
			PayloadCode: "V2-OLD-PART", UOPCapacity: 100,
			PairedCoreNode:      "PLN-V2-B",
			InboundSource:       "V2-SRC",
			OutboundDestination: "V2-DST",
		},
		{
			StyleID: toStyleID, CoreNodeName: "PLN-V2-A",
			Role: "produce", SwapMode: "two_robot_press_index",
			PayloadCode: "V2-NEW-PART", UOPCapacity: 100,
			PairedCoreNode:      "PLN-V2-B",
			InboundSource:       "V2-SRC",
			OutboundDestination: "V2-DST",
		},
	} {
		if _, err := edge.DB.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, c); err != nil {
			t.Fatalf("upsert claim style=%d: %v", c.StyleID, err)
		}
	}
	for _, id := range []int64{pressID, positionID, bystanderID} {
		if _, err := edge.DB.EnsureProcessNodeRuntime(id); err != nil {
			t.Fatalf("ensure runtime %d: %v", id, err)
		}
	}

	// ── Start ──
	changeover, err := startedThroughCore(answeringCore(t, edge), edge, processID, toStyleID, "V2 scenario")
	testutil.MustNoErr(t, err, "start press-index changeover")

	// (1) indexed_over rows exist, position owned by the press's task.
	parts, err := edge.DB.ListChangeoverParticipants(changeover.ID)
	testutil.MustNoErr(t, err, "list participants")
	var positionPart *domain.Participant
	for i := range parts {
		if parts[i].CoreNodeName == "PLN-V2-B" {
			positionPart = &parts[i]
		}
	}
	if positionPart == nil {
		t.Fatalf("paired position has no participant row; participants = %+v", parts)
	}
	if positionPart.Role != domain.ParticipantRoleIndexedOver {
		t.Errorf("position role = %q, want indexed_over (same-bin-type never fans out, so it must not be task-role)", positionPart.Role)
	}
	if positionPart.OwningTaskID == nil {
		t.Error("position participant has no owning task — the child-tile render and station resolution both hang off it")
	}

	// (2) intake refused at the position, with the indexed-over reason.
	if ok, reason := edge.Engine.CanAcceptOrders(positionID); ok {
		t.Error("paired position accepts orders mid-changeover — the two-bins-on-one-node window is open")
	} else if reason == "" {
		t.Error("position refusal carries no reason")
	}

	// (3) Springfield non-regression: the bystander keeps working.
	if ok, reason := edge.Engine.CanAcceptOrders(bystanderID); !ok {
		t.Errorf("unrelated node refused intake (%q) during a changeover it is not part of", reason)
	}

	// (4) the position renders as a CHILD tile on the press's station.
	view, err := service.NewStationService(edge.DB).BuildView(context.Background(), opStationID)
	testutil.MustNoErr(t, err, "BuildView")
	var positionView *domain.StationNodeView
	for i := range view.Nodes {
		if view.Nodes[i].Node.ID == positionID {
			positionView = &view.Nodes[i]
		}
	}
	if positionView == nil {
		t.Fatal("position absent from the press's station view — the pre-fix invisibility")
	} else {
		if positionView.ChildOfNode == "" {
			t.Error("position is not marked child_of_node; the board cannot suppress its release button")
		}
		if positionView.ChangeoverTask != nil {
			t.Error("position owns a task in the same-bin-type case; it must not")
		}
	}

	// ── Drive the press's work terminal, then cut over ──
	tasks, err := edge.DB.ListChangeoverNodeTasks(changeover.ID)
	testutil.MustNoErr(t, err, "list tasks")
	if len(tasks) == 0 {
		t.Fatal("no tasks created")
	}
	for _, task := range tasks {
		for _, oid := range []*int64{task.NextMaterialOrderID, task.OldMaterialReleaseOrderID} {
			if oid == nil {
				continue
			}
			if err := edge.DB.UpdateOrderStatus(*oid, string(edgeorders.StatusConfirmed)); err != nil {
				t.Fatalf("confirm order %d: %v", *oid, err)
			}
		}
		if err := edge.DB.UpdateChangeoverNodeTaskState(task.ID, domain.NodeTaskSwitched); err != nil {
			t.Fatalf("switch task %d: %v", task.ID, err)
		}
	}

	// (5) cutover completes…
	testutil.MustNoErr(t, edge.Engine.CompleteProcessProductionCutover(processID), "cutover blocked")
	// GetActiveProcessChangeover excludes completed/cancelled rows, so the
	// completed cutover reads back as "no active changeover".
	if still, _ := edge.DB.GetActiveProcessChangeover(processID); still != nil {
		t.Errorf("changeover %d still active after cutover (state %q)", still.ID, still.State)
	}

	// …and the position's gate REOPENS — the block is the changeover window, not a
	// permanent property of the node.
	if ok, reason := edge.Engine.CanAcceptOrders(positionID); !ok {
		t.Errorf("position still refuses intake after cutover (%q); the gate must release with the window", reason)
	}
}
