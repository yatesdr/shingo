// A two-robot changeover's release end to end through the Edge's wire
// encoding, decoding and dispatch: the release goes to both legs at the click,
// the evac carrying the operator's disposition and the supply none, and the
// evac's pickup sends nothing more. Core answers START's act and nothing else
// (answeringCore): the BinPickedUp Core's lift would send is built inline and
// fed to the Edge's ingestor; partial_release_test.go holds the OrderRelease's
// shape at Core.
//
//go:build docker

package scenarios

import (
	"encoding/json"
	"testing"
	"time"

	"shingo/integration/harness"
	"shingo/protocol"
	"shingo/protocol/testutil"

	coreharness "shingocore/testharness"

	"shingoedge/orders"
	"shingoedge/store/processes"
	edgeharness "shingoedge/testharness"

	edgeengine "shingoedge/engine"
)

// TestScenario_TwoRobotChangeoverRelease_BothLegsOnTheWire is the
// wire-level regression for a changeover node's release.
//
//	Step 1: operator clicks Release Wait. Edge enqueues one OrderRelease
//	        envelope per leg: the evac's with the auto-detected disposition
//	        (release_partial / release_empty), the supply's with none.
//
//	Step 2: Core's RDS poller observes the evac robot finish its
//	        pickup block. Core sends a BinPickedUp envelope to Edge. We
//	        synthesize that envelope inline and feed it to Edge's
//	        ingestor — same path as production.
//
//	Step 3: the pickup sends nothing more. The evac reads departed after
//	        it, so the envelope reached the handler.
//
// Failure modes this catches that unit tests miss:
//   - JSON round-trip on BinPickedUp (a type-shape change on the
//     envelope would break decoding here even when handler logic is
//     fine).
//   - Subject dispatch: the harness routes SubjectBinPickedUp to
//     HandleBinPickedUpMessage as cmd/shingoedge/main.go's
//     buildInboundRouter does; an envelope that reaches no handler leaves
//     the evac undeparted.
//   - End-to-end manifest contract on the supply leg through the wire,
//     not just at the engine boundary.
func TestScenario_TwoRobotChangeoverRelease_BothLegsOnTheWire(t *testing.T) {
	t.Parallel()
	const stationID = "edge.test"
	edge := edgeharness.NewEdge(t, stationID)

	// ── Seed: process + styles + node + claims for a two-robot swap ──
	processID, err := edge.DB.CreateProcess("P3-PROC", "phase3 swap test", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := edge.DB.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "P3-NODE",
		Code:         "P3N1",
		Name:         "Phase3 Swap Node",
		Sequence:     1,
		Enabled:      true,
	})
	testutil.MustNoErr(t, err, "create process node")
	fromStyleID, err := edge.DB.CreateStyle("Style-P3-FROM", "from style", processID)
	testutil.MustNoErr(t, err, "create from style")
	toStyleID, err := edge.DB.CreateStyle("Style-P3-TO", "to style", processID)
	testutil.MustNoErr(t, err, "create to style")
	testutil.MustNoErr(t, edge.DB.SetActiveStyle(processID, &fromStyleID), "set active style")
	fromClaimID, err := upsertClaimLegacySimple(edge.DB, processes.NodeClaimInput{
		StyleID:             fromStyleID,
		CoreNodeName:        "P3-NODE",
		Role:                "consume",
		SwapMode:            protocol.SwapModeTwoRobot,
		PayloadCode:         "PART-OLD",
		UOPCapacity:         100,
		InboundSource:       "SOURCE-OLD",
		InboundStaging:      "IN-STAGING",
		OutboundDestination: "DEST-OLD",
	})
	testutil.MustNoErr(t, err, "upsert from claim")
	if _, err := upsertClaimLegacySimple(edge.DB, processes.NodeClaimInput{
		StyleID:             toStyleID,
		CoreNodeName:        "P3-NODE",
		Role:                "consume",
		SwapMode:            protocol.SwapModeTwoRobot,
		PayloadCode:         "PART-NEW",
		UOPCapacity:         200,
		InboundSource:       "SOURCE-NEW",
		InboundStaging:      "IN-STAGING",
		OutboundDestination: "DEST-NEW",
	}); err != nil {
		t.Fatalf("upsert to claim: %v", err)
	}
	if _, err := edge.DB.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	testutil.MustNoErr(t, edge.DB.SetProcessNodeRuntime(nodeID, &fromClaimID, 50), "set runtime")

	// ── Start changeover; Core finds nothing coming, and START creates the evac and supply orders ──
	changeover, err := startedThroughCore(answeringCore(t, edge), edge, processID, toStyleID, "scenario two-robot release")
	testutil.MustNoErr(t, err, "start changeover")
	task, err := edge.DB.GetChangeoverNodeTaskByNode(changeover.ID, nodeID)
	testutil.MustNoErr(t, err, "get node task")
	if task.OldMaterialReleaseOrderID == nil || task.NextMaterialOrderID == nil {
		t.Fatal("expected both evac+supply order legs created by Phase-3 swap")
	}
	evacOrder, _ := edge.DB.GetOrder(*task.OldMaterialReleaseOrderID)
	supplyOrder, _ := edge.DB.GetOrder(*task.NextMaterialOrderID)

	// Force both to staged. Production gets here via the fleet tracker
	// observing each robot dwelling at its wait point; the integration
	// scenario has no fleet wiring, so we set it directly. Both must be
	// past pre-dispatch (StatusPending / StatusSubmitted) so the
	// Manager.ReleaseOrder pre-dispatch guard doesn't silently skip.
	testutil.MustNoErr(t, edge.DB.UpdateOrderStatus(evacOrder.ID, string(orders.StatusStaged)), "force evac staged")
	testutil.MustNoErr(t, edge.DB.UpdateOrderStatus(supplyOrder.ID, string(orders.StatusInTransit)), "force supply in transit")

	// Drain outbox so we count exactly what Step 1 emits.
	drainOutbox(t, edge)

	// ── Step 1: operator clicks Release Wait. Evac fires; supply deferred. ──
	const partial = 47
	disp := edgeengine.ReleaseDisposition{
		Mode:         edgeengine.DispositionSendPartialBack,
		PartialCount: ptr(partial),
		CalledBy:     "scenario-operator",
	}
	result, err := edge.Engine.ReleaseChangeoverWait(processID, disp)
	testutil.MustNoErr(t, err, "ReleaseChangeoverWait")
	if result.Released != 2 || result.Deferred != 0 || result.Pending != 0 {
		t.Errorf("step 1 result Released=%d Deferred=%d Pending=%d, want 2, 0 and 0: one click releases both legs",
			result.Released, result.Deferred, result.Pending)
	}

	var evacRel, supplyRel *protocol.OrderRelease
	for _, rel := range pendingReleases(t, edge) {
		switch rel.OrderUUID {
		case evacOrder.UUID:
			evacRel = &rel
		case supplyOrder.UUID:
			supplyRel = &rel
		}
	}
	if evacRel == nil || supplyRel == nil {
		t.Fatalf("step 1: OrderRelease envelopes evac=%v supply=%v, want one each", evacRel != nil, supplyRel != nil)
	}
	// The supply's release advances its wait and touches nothing at Core: no
	// disposition, no count, through the wire.
	if supplyRel.Disposition != nil || supplyRel.RemainingUOP != nil {
		t.Errorf("step 1 supply OrderRelease carries disposition %+v / remaining %v, want neither",
			supplyRel.Disposition, supplyRel.RemainingUOP)
	}
	// Evac carries the operator's partial count; this end-to-end through
	// the wire (envelope encode → outbox row → decode) must preserve it.
	if evacRel.Disposition == nil {
		t.Fatal("step 1 evac OrderRelease.Disposition = nil; want release_partial")
	}
	if evacRel.Disposition.Kind != protocol.DispositionReleasePartial {
		t.Errorf("step 1 evac disposition kind = %q, want %q",
			evacRel.Disposition.Kind, protocol.DispositionReleasePartial)
	}
	if evacRel.Disposition.Count != partial {
		t.Errorf("step 1 evac disposition count = %d, want %d",
			evacRel.Disposition.Count, partial)
	}

	// Drain Step-1 envelopes so Step 2's count is unambiguous.
	drainOutbox(t, edge)

	// ── Step 2: evac robot picks up old bin and goes in transit. ──
	// Production: Core's lift (service BinService.Lift) queues a BinPickedUp
	// to the Edge station in its transaction. Scenario: synthesize the
	// envelope inline and feed it directly to Edge's ingestor — same wire
	// path the Kafka subscription would dispatch into.
	bpEnv, err := protocol.NewDataEnvelope(
		protocol.SubjectBinPickedUp,
		protocol.Address{Role: protocol.RoleCore},
		protocol.Address{Role: protocol.RoleEdge, Station: stationID},
		&protocol.BinPickedUp{
			OrderUUID:  evacOrder.UUID,
			BinID:      9999,
			Location:   "P3-NODE",
			PickedUpAt: time.Now().UTC(),
		},
	)
	testutil.MustNoErr(t, err, "build BinPickedUp envelope")
	encoded, err := bpEnv.Encode()
	testutil.MustNoErr(t, err, "encode BinPickedUp envelope")
	if got, err := edge.DB.GetOrder(evacOrder.ID); err != nil || got.Departed {
		t.Fatalf("step 2: before its BinPickedUp the evac reads departed (err %v), want not yet", err)
	}
	edge.Ingestor.HandleRaw(encoded)
	// The envelope reached the handler, for the evac it names: the lift at the
	// line is the evac's departure from the cell (stampDepartureIfLeftCell).
	// Without it the absence below would also hold for an envelope that was
	// never decoded or routed.
	if got, err := edge.DB.GetOrder(evacOrder.ID); err != nil || !got.Departed {
		t.Fatalf("step 2: after its BinPickedUp the evac reads departed=%v (err %v), want departed: "+
			"the pickup never reached the handler", got != nil && got.Departed, err)
	}

	// ── Step 3: the pickup sends nothing more. ──
	if releases := pendingReleases(t, edge); len(releases) != 0 {
		t.Fatalf("step 3: OrderRelease envelopes after BinPickedUp = %d, want 0: both legs went at the click",
			len(releases))
	}
}

// pendingReleases drains the OrderRelease envelopes off Edge's outbox and
// returns them decoded. ACKs each row so subsequent calls observe only
// new envelopes.
func pendingReleases(t *testing.T, edge *edgeharness.Edge) []protocol.OrderRelease {
	t.Helper()
	msgs, err := edge.DB.ListPendingOutbox(100)
	testutil.MustNoErr(t, err, "list outbox")
	var out []protocol.OrderRelease
	for _, m := range msgs {
		if m.MsgType != protocol.TypeOrderRelease {
			continue
		}
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "unmarshal envelope")
		var rel protocol.OrderRelease
		testutil.MustNoErr(t, env.DecodePayload(&rel), "decode OrderRelease")
		out = append(out, rel)
		testutil.MustNoErr(t, edge.DB.AckOutbox(m.ID), "ack outbox")
	}
	return out
}

// drainOutbox ACKs every pending row regardless of type so the next
// pendingReleases call observes only post-drain envelopes.
func drainOutbox(t *testing.T, edge *edgeharness.Edge) {
	t.Helper()
	msgs, err := edge.DB.ListPendingOutbox(1000)
	testutil.MustNoErr(t, err, "list outbox for drain")
	for _, m := range msgs {
		testutil.MustNoErr(t, edge.DB.AckOutbox(m.ID), "ack outbox during drain")
	}
}

// answeringCore is a Core for an Edge whose scenario drives no Core: its real
// engine and ask server behind the Bus, routing only the heartbeat and the
// asks, so the Edge hears Core's ack name the kinds (harness.HearCore) and a
// changeover's START is answered (startedThroughCore). Core holds none of the
// Edge's orders, so its act finds nothing coming to the changeover's nodes.
func answeringCore(t *testing.T, edge *edgeharness.Edge) *harness.Bus {
	t.Helper()
	core := startKeepStagedCore(t)
	side := coreharness.NewCore(t, core.eng,
		coreharness.RoutesOnly(protocol.SubjectEdgeHeartbeat, protocol.SubjectEdgeAsk),
		coreharness.HooksOnly(coreharness.HookAskKinds))
	bus := harness.NewBus(t,
		harness.EdgeSide{EdgeStore: edge.DB, EdgeIngestor: edge.Ingestor},
		harness.CoreSide{CoreStore: core.eng.DB(), CoreIngestor: side.Ingestor},
	)
	harness.HearCore(t, bus, edge)
	return bus
}

// startedThroughCore is the operator's START, confirmed, while the Bus carries
// its act to Core and Core's answer back (Bus.Asking), as a plant's outbox
// drainers do while START waits on the answer.
func startedThroughCore(bus *harness.Bus, edge *edgeharness.Edge, processID, toStyleID int64,
	notes string) (*processes.Changeover, error) {
	var co *processes.Changeover
	err := bus.Asking(func() error {
		var err error
		co, err = edge.Engine.StartProcessChangeover(processID, toStyleID, "test", notes)
		return err
	})
	return co, err
}

func ptr[T any](v T) *T { return &v }
