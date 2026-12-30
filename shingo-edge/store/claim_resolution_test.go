package store

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// TestResolveNodeClaim_Precedence pins both orderings on a node both styles
// claim (mid-changeover): ActiveStyleFirst answers the active style's claim,
// TargetStyleFirst the target's, so an edit cannot flip either.
func TestResolveNodeClaim_Precedence(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)

	processID, err := db.CreateProcess("PREC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "PREC-NODE", Code: "P1",
		Name: "Prec Node", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "read node")

	activeStyle, err := db.CreateStyle("PREC-ACTIVE", "outgoing", processID)
	testutil.MustNoErr(t, err, "create active style")
	targetStyle, err := db.CreateStyle("PREC-TARGET", "incoming", processID)
	testutil.MustNoErr(t, err, "create target style")
	mkClaim := func(styleID int64, payload string) {
		if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
			StyleID: styleID, CoreNodeName: "PREC-NODE", Role: "consume",
			SwapMode: protocol.SwapModeSingleRobot, PayloadCode: payload, UOPCapacity: 100,
			// The mode's staging and destination are required at save
			// (domain/claim_validation.go); this test is about which claim
			// resolves, so the seed satisfies the mode.
			InboundStaging: "PREC-IN", OutboundStaging: "PREC-OUT", OutboundDestination: "PREC-DEST",
			InboundSource: "SRC-GROUP",
		}); err != nil {
			t.Fatalf("upsert claim %s: %v", payload, err)
		}
	}
	mkClaim(activeStyle, "PART-RESIDENT")
	mkClaim(targetStyle, "PART-REQUESTED")

	// Mid-changeover: both styles claim the node.
	proc := &processes.Process{ID: processID, ActiveStyleID: &activeStyle, TargetStyleID: &targetStyle}

	if got := db.ResolveNodeClaim(proc, node, ActiveStyleFirst); got == nil || got.PayloadCode != "PART-RESIDENT" {
		t.Errorf("ActiveStyleFirst = %v, want the ACTIVE style's claim. This is the question asked "+
			"about material already standing on the node.", got)
	}
	if got := db.ResolveNodeClaim(proc, node, TargetStyleFirst); got == nil || got.PayloadCode != "PART-REQUESTED" {
		t.Errorf("TargetStyleFirst = %v, want the TARGET style's claim. This is the question asked "+
			"about an order that does not exist yet.", got)
	}
}

// TestResolveNodeClaim_FallbackOnlyWhenTheFirstChoiceIsSilent: the target style
// alone claims the node (a freshly added node), so ActiveStyleFirst falls back
// to the target's claim. That the fallback does not preempt an active claim is
// TestResolveNodeClaim_Precedence's.
func TestResolveNodeClaim_FallbackOnlyWhenTheFirstChoiceIsSilent(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)

	processID, err := db.CreateProcess("PREC2", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "PREC2-NODE", Code: "P2",
		Name: "Prec Node 2", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	node, _ := db.GetProcessNode(nodeID)

	activeStyle, _ := db.CreateStyle("PREC2-ACTIVE", "outgoing", processID)
	targetStyle, _ := db.CreateStyle("PREC2-TARGET", "incoming", processID)
	// The target style alone claims this node: the freshly added node.
	if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: targetStyle, CoreNodeName: "PREC2-NODE", Role: "consume",
		SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "PART-ONLY-TARGET", UOPCapacity: 100,
		InboundStaging: "PREC2-IN", OutboundStaging: "PREC2-OUT", OutboundDestination: "PREC2-DEST",
		InboundSource: "SRC-GROUP",
	}); err != nil {
		t.Fatalf("upsert target claim: %v", err)
	}
	proc := &processes.Process{ID: processID, ActiveStyleID: &activeStyle, TargetStyleID: &targetStyle}

	if got := db.ResolveNodeClaim(proc, node, ActiveStyleFirst); got == nil || got.PayloadCode != "PART-ONLY-TARGET" {
		t.Errorf("ActiveStyleFirst = %v, want the target claim as a FALLBACK — the active style does "+
			"not claim this node, so there is nothing to preempt.", got)
	}
}

// TestResolveNodeClaim_NilInputs: a nil process or node, and a process with no
// styles, resolve to nil ("no opinion").
func TestResolveNodeClaim_NilInputs(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	if got := db.ResolveNodeClaim(nil, nil, ActiveStyleFirst); got != nil {
		t.Errorf("nil process/node = %v, want nil", got)
	}
	if got := db.ResolveNodeClaim(&processes.Process{}, &processes.Node{}, TargetStyleFirst); got != nil {
		t.Errorf("process with no styles = %v, want nil", got)
	}
}
