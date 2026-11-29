// Staged tooling changeover, end to end.
//
// A press-index cell whose OUTGOING claim marks which NODES hold bins that block
// the tooling change. Marked nodes are evacuated to the
// outgoing claim's ordinary destination; the incoming style's bins travel to the staging node
// and WAIT there; tooling-done is an ordinary production release that moves
// them into the line positions.
//
// Pass conditions:
//  1. every MARKED position gets its own task and order — one robot per position,
//     because six orders cannot live on one NodeAction;
//  2. an UNMARKED position gets nothing — the stated default is that it stays put;
//  3. each position's steps evacuate to the outgoing claim's
//     OutboundDestination: a tool change has no destination of its own;
//  4. the incoming bin waits AT the staging node, not on the press apron;
//  5. tooling-done releases them exactly like a production release;
//  6. with no staging picked, START plans and the incoming bin waits at its
//     source until tooling-done, where the robot waits under the bin it lifts on
//     the release (the owner's fifth answers, 2026-11-28, rules 1 and 2; engine
//     toolChangeHoldAt). It was refused before af1ca3dd.
//
//go:build docker

package scenarios

import (
	"encoding/json"
	"strings"
	"testing"

	"shingo/protocol"
	"shingoedge/domain"
	edgeengine "shingoedge/engine"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
	edgeharness "shingoedge/testharness"
)

// stagedSeed builds a 2-node press-index cell on both styles. markedNodes is the
// OUTGOING claim's marked selection, by CORE NODE NAME; toStaging is the incoming
// claim's staging node (blank exercises the arm refusal).
type stagedSeed struct {
	processID, fromStyleID, toStyleID int64
	nodeIDs                           map[string]int64
	edge                              *edgeharness.Edge
}

func seedStagedPress(t *testing.T, markedNodes []string, toStaging string) stagedSeed {
	t.Helper()
	edge := edgeharness.NewEdge(t, "edge.test")
	// One bin type for both styles' parts, from the catalog Core sends with
	// the node list (the planner does not ask Core over HTTP).
	edge.Engine.SetPayloadBinTypes([]protocol.PayloadBinTypeInfo{
		{PayloadCode: "ST-OLD", BinTypeCode: "TOTE-STD"},
		{PayloadCode: "ST-NEW", BinTypeCode: "TOTE-STD"},
	})

	processID, err := edge.DB.CreateProcess("ST-PROC", "staged tooling", "", "", false)
	if err != nil {
		t.Fatalf("create process: %v", err)
	}
	opStationID, err := edge.DB.CreateOperatorStation(stations.Input{
		ProcessID: processID, Code: "ST-ST", Name: "ST Station", Sequence: 1, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create station: %v", err)
	}
	nodeIDs := map[string]int64{}
	for i, name := range []string{"PLN-ST-A", "PLN-ST-B"} {
		id, err := edge.DB.CreateProcessNode(processes.NodeInput{
			ProcessID: processID, OperatorStationID: &opStationID,
			CoreNodeName: name, Code: name, Name: name, Sequence: i + 1, Enabled: true,
		})
		if err != nil {
			t.Fatalf("create node %s: %v", name, err)
		}
		nodeIDs[name] = id
		if _, err := edge.DB.EnsureProcessNodeRuntime(id); err != nil {
			t.Fatalf("ensure runtime %s: %v", name, err)
		}
	}
	fromStyleID, err := edge.DB.CreateStyle("ST-From", "from", processID)
	if err != nil {
		t.Fatalf("create from style: %v", err)
	}
	toStyleID, err := edge.DB.CreateStyle("ST-To", "to", processID)
	if err != nil {
		t.Fatalf("create to style: %v", err)
	}
	if err := edge.DB.SetActiveStyle(processID, &fromStyleID); err != nil {
		t.Fatalf("set active style: %v", err)
	}

	// The OUTGOING claim carries the position selection — the outgoing setup put
	// the blocking bins there — and its ordinary outbound is where they clear to.
	from := processes.NodeClaimInput{
		StyleID: fromStyleID, CoreNodeName: "PLN-ST-A",
		Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeTwoRobotPressIndex,
		PayloadCode: "ST-OLD", UOPCapacity: 100,
		PairedCoreNode: "PLN-ST-B",
		InboundSource:  "ST-SRC", OutboundDestination: "ST-MARKET",
		ChangeoverEvacNodes: domain.Ptr(markedNodes),
	}
	to := processes.NodeClaimInput{
		StyleID: toStyleID, CoreNodeName: "PLN-ST-A",
		Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeTwoRobotPressIndex,
		PayloadCode: "ST-NEW", UOPCapacity: 100,
		PairedCoreNode: "PLN-ST-B",
		InboundSource:  "ST-SRC", OutboundDestination: "ST-MARKET",
		InboundStaging: toStaging,
	}
	for _, c := range []processes.NodeClaimInput{from, to} {
		if _, err := edge.DB.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, c); err != nil {
			t.Fatalf("upsert claim style=%d: %v", c.StyleID, err)
		}
	}
	return stagedSeed{processID: processID, fromStyleID: fromStyleID, toStyleID: toStyleID,
		nodeIDs: nodeIDs, edge: edge}
}

func TestScenario_StagedToolingChangeover_EndToEnd(t *testing.T) {
	t.Parallel()
	// The front marked; the BACK position deliberately unmarked.
	s := seedStagedPress(t, []string{"PLN-ST-A"}, "ST-STAGE")

	changeover, err := s.edge.Engine.StartProcessChangeover(s.processID, s.toStyleID, "test", "staged scenario")
	if err != nil {
		t.Fatalf("start staged changeover: %v", err)
	}

	tasks, err := s.edge.DB.ListChangeoverNodeTasks(changeover.ID)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	byNode := map[string]processes.NodeTask{}
	for _, task := range tasks {
		byNode[task.NodeName] = task
	}

	// (1) one task per MARKED position, (2) nothing for the unmarked one.
	for _, marked := range []string{"PLN-ST-A"} {
		task, ok := byNode[marked]
		if !ok {
			t.Fatalf("marked position %s has no task; tasks = %+v", marked, byNode)
		}
		if task.Situation != "evacuate" {
			t.Errorf("%s: situation = %q, want evacuate", marked, task.Situation)
		}
		if task.NextMaterialOrderID == nil {
			t.Fatalf("%s: no order created for a marked position", marked)
		}
	}
	if task, ok := byNode["PLN-ST-B"]; ok && task.Situation == "evacuate" {
		t.Errorf("UNMARKED position PLN-ST-B got an evacuation; its bins do not block the tool")
	}

	// (3) + (4): the choreography. Evac to the TOOLING destination, and the
	// incoming bin waits AT staging rather than on the press apron.
	for _, marked := range []string{"PLN-ST-A"} {
		orderID := *byNode[marked].NextMaterialOrderID
		stepsJSON, err := s.edge.DB.GetOrderStepsJSON(orderID)
		if err != nil {
			t.Fatalf("%s: read steps: %v", marked, err)
		}
		var steps []protocol.ComplexOrderStep
		if err := json.Unmarshal([]byte(stepsJSON), &steps); err != nil {
			t.Fatalf("%s: decode steps: %v", marked, err)
		}
		var trace []string
		var sawStagedWait bool
		for _, st := range steps {
			trace = append(trace, string(st.Action)+"@"+st.Node)
			if st.Action == protocol.ActionWait && st.Node == "ST-STAGE" {
				sawStagedWait = true
			}
		}
		joined := strings.Join(trace, " ")
		if !strings.Contains(joined, "dropoff@ST-MARKET") {
			t.Errorf("%s: evacuated to the wrong place — a marked position clears to the outgoing "+
				"claim's OutboundDestination.\n  steps: %s", marked, joined)
		}
		if !sawStagedWait {
			t.Errorf("%s: the incoming bin does not wait at the staging node — a robot parked on "+
				"the press apron for a tooling change blocks the millwrights.\n  steps: %s", marked, joined)
		}
		if !strings.HasPrefix(joined, "pickup@"+marked) {
			t.Errorf("%s: the order must OPEN by lifting the blocking bin.\n  steps: %s", marked, joined)
		}
	}

	// (5) tooling-done is an ordinary production release.
	res, err := s.edge.Engine.ReleaseChangeoverWait(s.processID, edgeengine.ReleaseDisposition{CalledBy: "staged-tooling-test"})
	if err != nil {
		t.Fatalf("tooling-done release: %v", err)
	}
	if res.Released+res.Pending+res.Deferred == 0 {
		t.Errorf("tooling-done released nothing; result = %+v", res)
	}
}

// A tool change with no staging picked for a marked position plans, and the
// incoming bin waits at its source until tooling-done: the robot waits under the
// bin it lifts on the release, never on the line's apron (pass condition 6).
func TestScenario_StagedToolingChangeover_NothingPickedWaitsAtTheSource(t *testing.T) {
	t.Parallel()
	s := seedStagedPress(t, []string{"PLN-ST-A"}, "")

	changeover, err := s.edge.Engine.StartProcessChangeover(s.processID, s.toStyleID, "test", "no staging")
	if err != nil {
		t.Fatalf("start with no staging picked: %v (nothing picked means the source, not a refusal)", err)
	}
	tasks, err := s.edge.DB.ListChangeoverNodeTasks(changeover.ID)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	var orderID *int64
	for _, task := range tasks {
		if task.NodeName == "PLN-ST-A" {
			orderID = task.NextMaterialOrderID
		}
	}
	if orderID == nil {
		t.Fatalf("marked position PLN-ST-A has no order; tasks = %+v", tasks)
	}
	stepsJSON, err := s.edge.DB.GetOrderStepsJSON(*orderID)
	if err != nil {
		t.Fatalf("read steps: %v", err)
	}
	var steps []protocol.ComplexOrderStep
	if err := json.Unmarshal([]byte(stepsJSON), &steps); err != nil {
		t.Fatalf("decode steps: %v", err)
	}
	var trace []string
	for _, st := range steps {
		trace = append(trace, string(st.Action)+"@"+st.Node)
	}
	joined := strings.Join(trace, " ")
	if !strings.Contains(joined, "wait@ST-SRC pickup@ST-SRC") {
		t.Errorf("the incoming bin must wait at its source, the robot under the bin it lifts on "+
			"tooling-done.\n  steps: %s", joined)
	}
	for _, st := range steps {
		if st.Action == protocol.ActionWait && st.Node == "PLN-ST-A" {
			t.Errorf("a robot waits on the line's apron for a tool change.\n  steps: %s", joined)
		}
	}
}
