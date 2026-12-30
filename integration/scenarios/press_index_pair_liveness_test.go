// Press-index scenarios: pair liveness and the release path, where the Edge's
// unit tests cannot reach: the envelope's encode, its outbox row, its decode,
// and a pair created by one path still being a pair when Core reads it. Each
// rule here holds end to end only if the wire agrees:
//
//	both legs mint their uuids before either is created, so neither goes out
//	with an empty sibling pointer;
//	the RELEASE refuses to send the placing leg while its sibling has not
//	cleared the press;
//	the full disposition goes to the leg that takes the bin off, which for
//	press-index is leg A, not the positionally labelled one.
//
//go:build docker

package scenarios

import (
	"encoding/json"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"

	"shingoedge/domain"
	edgeengine "shingoedge/engine"
	"shingoedge/orders"
	"shingoedge/store/processes"
	edgeharness "shingoedge/testharness"
)

// pressIndexCell is one press-index node with its claim, wired for a swap.
type pressIndexCell struct {
	processID int64
	nodeID    int64
	styleID   int64
	claimID   int64
}

// refillFor is the refill setting a scenario's flip names: Robot 2 (the index
// robot) when flipped, Robot 1 otherwise.
func refillFor(flipped bool) protocol.RefillBy {
	if flipped {
		return protocol.RefillByIndexRobot
	}
	return protocol.RefillByClearingRobot
}

// seedPressIndexCell builds a press-index cell. flipped sets refill_by Robot 2,
// the index robot fetching the replacement, so one scenario runs both shapes;
// role decides whether the press fills bins or empties them, which decides
// whether the release disposition shows on the wire.
func seedPressIndexCell(t *testing.T, edge *edgeharness.Edge, prefix string, role protocol.ClaimRole, flipped bool) pressIndexCell {
	t.Helper()
	processID, err := edge.DB.CreateProcess(prefix+"-PROC", "press index scenario", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := edge.DB.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: prefix + "-PRESS", Code: prefix[:3],
		Name: prefix + " Press", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create process node")
	styleID, err := edge.DB.CreateStyle(prefix+"-STYLE", "style", processID)
	testutil.MustNoErr(t, err, "create style")
	testutil.MustNoErr(t, edge.DB.SetActiveStyle(processID, &styleID), "set active style")
	claimID, err := edge.DB.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID:             styleID,
		CoreNodeName:        prefix + "-PRESS",
		Role:                role,
		SwapMode:            protocol.SwapModeTwoRobotPressIndex,
		PayloadCode:         "WIDGET",
		UOPCapacity:         100,
		InboundSource:       prefix + "-MARKET-EMPTIES",
		OutboundDestination: prefix + "-MARKET",
		PairedCoreNode:      prefix + "-INDEX-B",
		RefillBy:            domain.Ptr(refillFor(flipped)),
	})
	testutil.MustNoErr(t, err, "upsert claim")
	if _, err := edge.DB.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("ensure runtime: %v", err)
	}
	testutil.MustNoErr(t, edge.DB.SetProcessNodeRuntime(nodeID, &claimID, 100), "set runtime")
	return pressIndexCell{processID: processID, nodeID: nodeID, styleID: styleID, claimID: claimID}
}

// pendingComplexRequests decodes and ACKs every pending complex-order envelope.
func pendingComplexRequests(t *testing.T, edge *edgeharness.Edge) []protocol.ComplexOrderRequest {
	t.Helper()
	msgs, err := edge.DB.ListPendingOutbox(100)
	testutil.MustNoErr(t, err, "list outbox")
	var out []protocol.ComplexOrderRequest
	for _, m := range msgs {
		if m.MsgType != protocol.TypeComplexOrderRequest {
			continue
		}
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "unmarshal envelope")
		var req protocol.ComplexOrderRequest
		testutil.MustNoErr(t, env.DecodePayload(&req), "decode ComplexOrderRequest")
		out = append(out, req)
		testutil.MustNoErr(t, edge.DB.AckOutbox(m.ID), "ack outbox")
	}
	return out
}

// TestScenario_PressIndexSwap_BothLegsGoOutMutuallyPaired: a swap is a pair at
// Core by the sibling link both envelopes carry, and Core reads it to send the
// legs to the fleet together and to take a leg's sibling when it goes terminal
// (dispatch complex_pair.go, swap_peer.go). Both shapes of the flip run, as the
// flip changes which robot fetches the replacement, and a pairing that hung on
// leg order would show here.
//
// Scar: the first-created leg went out with the field empty, because a leg
// could not name a sibling that did not exist yet.
func TestScenario_PressIndexSwap_BothLegsGoOutMutuallyPaired(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		prefix  string
		flipped bool
	}{
		{name: "unflipped", prefix: "PLU", flipped: false},
		{name: "flipped", prefix: "PLF", flipped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			edge := edgeharness.NewEdge(t, "edge.test")
			cell := seedPressIndexCell(t, edge, tc.prefix, protocol.ClaimRoleProduce, tc.flipped)
			drainOutbox(t, edge)

			if _, err := edge.Engine.RequestProduceSwap(cell.nodeID, 0); err != nil {
				t.Fatalf("request produce swap: %v", err)
			}

			reqs := pendingComplexRequests(t, edge)
			if len(reqs) != 2 {
				t.Fatalf("complex envelopes on the wire = %d, want 2 (both legs)", len(reqs))
			}
			a, b := reqs[0], reqs[1]
			for i, r := range reqs {
				if r.SiblingOrderUUID == "" {
					t.Errorf("leg %d (%s) went out with no sibling — Core reads a one-way link as no "+
						"link, so the starvation hold and the peer-death handler both switch "+
						"themselves off silently", i, r.OrderUUID)
				}
			}
			if a.SiblingOrderUUID != b.OrderUUID || b.SiblingOrderUUID != a.OrderUUID {
				t.Errorf("the legs are not mutually paired on the wire: A(uuid=%s sib=%s) B(uuid=%s sib=%s)",
					a.OrderUUID, a.SiblingOrderUUID, b.OrderUUID, b.SiblingOrderUUID)
			}
			if a.OrderUUID == b.OrderUUID {
				t.Errorf("both legs share uuid %s", a.OrderUUID)
			}

			// AND THE PAIR IS DURABLE LOCALLY TOO. The wire pointer is what
			// Core reads; sibling_order_id is what Edge's own release path and
			// supply-bin guard read. A scenario that checked only one of them
			// would pass with the other broken.
			ords, err := edge.DB.ListActiveOrders()
			testutil.MustNoErr(t, err, "list active orders")
			linked := 0
			for _, o := range ords {
				if o.SiblingOrderID != nil {
					linked++
				}
			}
			if linked != 2 {
				t.Errorf("locally sibling-linked orders = %d, want 2 — the row-id link is what "+
					"ComputeSwapReady and the supply-bin guard read", linked)
			}
		})
	}
}

// TestScenario_PressIndexRelease_HoldsThenReleasesBothLegs: the release path,
// through the engine surface the HTTP handler calls. With the supply leg staged
// and the evac still on its way, a release would drop a bin onto a press the
// other robot has not cleared, so the press is held, advisorily, and it stands:
// Core's word that the evac is parked sends both legs with no second one. They go
// with no disposition: a produce press pushes a full bin out, and
// ReleaseOrderWithLineside discards remaining_uop for the role. The routing of the
// operator's answer is asserted on the consume node, the one role where it shows.
func TestScenario_PressIndexRelease_HoldsThenReleasesBothLegs(t *testing.T) {
	t.Parallel()
	edge := edgeharness.NewEdge(t, "edge.test")
	cell := seedPressIndexCell(t, edge, "PRL", protocol.ClaimRoleProduce, false)
	drainOutbox(t, edge)

	res, err := edge.Engine.RequestProduceSwap(cell.nodeID, 0)
	testutil.MustNoErr(t, err, "request produce swap")
	if res.OrderA == nil || res.OrderB == nil {
		t.Fatalf("expected a two-legged swap, got A=%v B=%v", res.OrderA, res.OrderB)
	}
	legA, legB := res.OrderA, res.OrderB
	drainOutbox(t, edge)

	// ── Half one: only the PLACING leg is ready. ── Leg B (R2) puts a bin on
	// the press. Stage it and leave leg A, the evac, queued: the state a slow
	// evac robot produces, which ComputeSwapReady still shows a button for (it
	// accepts EITHER staged leg for press-index).
	testutil.MustNoErr(t, edge.DB.UpdateOrderStatus(legB.ID, string(orders.StatusStaged)), "stage leg B")
	disp := edgeengine.ReleaseDisposition{
		Mode: edgeengine.DispositionCaptureLineside, CalledBy: "scenario-operator",
	}
	err = edge.Engine.ReleaseStagedOrders(cell.nodeID, disp)
	if err == nil {
		t.Fatal("release must be refused: the placing leg would drop onto a press the sibling has not cleared")
	}
	var advisory interface{ Advisory() bool }
	if !asAdvisory(err, &advisory) || !advisory.Advisory() {
		t.Errorf("the hold must report itself ADVISORY (%T) — rendered red it reads as a fault to "+
			"escalate, when the robots go by themselves once the other one arrives", err)
	}
	if got := pendingReleases(t, edge); len(got) != 0 {
		t.Errorf("a held release emitted %d OrderRelease envelope(s); want none", len(got))
	}

	// ── Half two: Core says the evac is parked too, and the press goes. ──
	env, err := protocol.NewEnvelope(protocol.TypeOrderStaged, protocol.Address{Role: protocol.RoleCore},
		protocol.Address{Role: protocol.RoleEdge, Station: "edge.test"},
		&protocol.OrderStaged{OrderUUID: legA.UUID, Detail: "parked", StationWait: new(int)})
	testutil.MustNoErr(t, err, "Core's word that leg A is parked")
	raw, err := env.Encode()
	testutil.MustNoErr(t, err, "encode it")
	edge.Ingestor.HandleRaw(raw)

	// The station's release worker is a goroutine of its own. Ten seconds is less
	// than its floor (engine.intentFloor), so it is Core's word that woke it.
	var releases []protocol.OrderRelease
	for until := time.Now().Add(10 * time.Second); len(releases) < 2 && time.Now().Before(until); {
		time.Sleep(20 * time.Millisecond)
		releases = append(releases, pendingReleases(t, edge)...)
	}
	if len(releases) != 2 {
		t.Fatalf("OrderRelease envelopes = %d, want 2 (both legs), with no second press", len(releases))
	}
	byUUID := map[string]protocol.OrderRelease{}
	for _, r := range releases {
		byUUID[r.OrderUUID] = r
	}
	for name, uuid := range map[string]string{"leg A": legA.UUID, "leg B": legB.UUID} {
		rel, ok := byUUID[uuid]
		if !ok {
			t.Fatalf("no release envelope for %s (%s)", name, uuid)
		}
		if rel.Disposition != nil {
			t.Errorf("%s carried disposition %+v — a produce release must reach Core with none; "+
				"the bin is being pushed OUT full and the lineside questions are consume framing",
				name, rel.Disposition)
		}
		if rel.RemainingUOP != nil {
			t.Errorf("%s carried remaining_uop=%d — a produce release must leave the manifest alone",
				name, *rel.RemainingUOP)
		}
	}
}

// TestScenario_PressIndexConsumeRelease_DispositionRidesTheEvacLeg: on a
// consume press-index node the operator's disposition decides remaining_uop,
// which decides which bin's manifest Core clears. Positionally the pair is
// labelled staged→evac / active→supply, which for press-index is backwards:
// leg A (R1) lifts the spent bin off, so the answer rides leg A, and leg B,
// putting a fresh carrier on the press, carries nothing. The pair is built by
// the real planner (RequestNodeMaterial, the station's consume request), not
// by a fixture restating its author's belief.
func TestScenario_PressIndexConsumeRelease_DispositionRidesTheEvacLeg(t *testing.T) {
	t.Parallel()
	edge := edgeharness.NewEdge(t, "edge.test")
	cell := seedPressIndexCell(t, edge, "PRC", protocol.ClaimRoleConsume, false)
	drainOutbox(t, edge)

	res, err := edge.Engine.RequestNodeMaterial(cell.nodeID, 1)
	testutil.MustNoErr(t, err, "request node material")
	if res.OrderA == nil || res.OrderB == nil {
		t.Fatalf("expected a two-legged swap, got A=%v B=%v", res.OrderA, res.OrderB)
	}
	legA, legB := res.OrderA, res.OrderB
	for _, id := range []int64{legA.ID, legB.ID} {
		if err := edge.DB.UpdateOrderStatus(id, string(orders.StatusStaged)); err != nil {
			t.Fatalf("stage leg %d: %v", id, err)
		}
	}
	drainOutbox(t, edge)

	testutil.MustNoErr(t, edge.Engine.ReleaseStagedOrders(cell.nodeID, edgeengine.ReleaseDisposition{
		Mode: edgeengine.DispositionCaptureLineside, CalledBy: "scenario-operator",
	}), "release staged orders")

	byUUID := map[string]protocol.OrderRelease{}
	for _, r := range pendingReleases(t, edge) {
		byUUID[r.OrderUUID] = r
	}
	evac, ok := byUUID[legA.UUID]
	if !ok {
		t.Fatalf("no release envelope for leg A (%s)", legA.UUID)
	}
	supply, ok := byUUID[legB.UUID]
	if !ok {
		t.Fatalf("no release envelope for leg B (%s)", legB.UUID)
	}
	if evac.RemainingUOP == nil || *evac.RemainingUOP != 0 {
		t.Errorf("leg A (the EVAC — it takes the bin off the press) sent remaining_uop=%v, want &0. "+
			"The operator answered about the bin that is LEAVING; if that answer does not ride this "+
			"leg, Core never clears the manifest of the bin going back to the supermarket.",
			evac.RemainingUOP)
	}
	if supply.RemainingUOP != nil {
		t.Errorf("leg B (the SUPPLY — it puts a bin on the press) sent remaining_uop=%d; it must send "+
			"nothing, or Core wipes the manifest of the bin the line is about to need",
			*supply.RemainingUOP)
	}
}

// asAdvisory is errors.As without importing errors into a file that otherwise
// needs none — kept as a named helper so the assertion above reads as the
// question it is asking.
func asAdvisory(err error, target *interface{ Advisory() bool }) bool {
	for err != nil {
		if a, ok := err.(interface{ Advisory() bool }); ok {
			*target = a
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
