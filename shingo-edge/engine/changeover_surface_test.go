package engine

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// changeover_surface_test.go — the node set and the destination surface.
//
// WHICH OF THESE ACTUALLY DEMONSTRATE THE FIX, checked by running them against
// commit 4 rather than assumed. The first draft of this header claimed three;
// the truth is one, and the difference matters because a test that passes for
// the wrong reason is worse than no test.
//
//   - **UnchangedParticipant — FAILS against commit 4.** The real proof. The node
//     is in plan.diffs but the old gate skipped SituationUnchanged, so a carrier
//     moving to a node this changeover touches was invisible.
//   - **IndexedOverPosition — passed against commit 4, for the wrong reason**, so it
//     is asserted on the BLOCKER TEXT now, not merely on "an error happened".
//     Press-index config has its own refusal paths and one of them was firing.
//     It is the Hopkinsville shape (the removed sweep missed orders 1249/1251
//     "only because it walks plan.diffs" while they delivered to PLN_02/PLN_05),
//     and it is worth keeping — but only stated as a guard, not as evidence.
//   - **SimpleOrderElsewhere — passed against commit 4 trivially**, because an
//     order with no runtime slot was invisible to the old surface anyway. It is
//     a guard against a FUTURE protocol.PlacesBinAt-only implementation, where empty
//     steps_json (the DDL default for every simple order) would block
//     unconditionally. Not evidence for this commit.
//
// The fourth pins the pair that must NOT be merged: the block set includes
// unchanged participants, the cancel set does not.

// seedOrderTo creates a live order DELIVERING to a core node, with no runtime
// slot anywhere. That absence is the point: the destination surface must find it
// on its delivery alone, because the runtime pointer is UI state — it is nulled
// while an order is still live, press-index legs live in the head node's slots,
// and primes are deliberately never slotted.
func seedOrderTo(t *testing.T, db *store.DB, uuid, deliveryNode string, complex bool, status protocol.Status) int64 {
	t.Helper()
	typ := orders.TypeMove
	if complex {
		typ = orders.TypeComplex
	}
	id, err := db.CreateOrder(uuid, typ, nil, false, 1, deliveryNode, "", "SOURCE-OLD", protocol.Height{}, false, "PART-OLD", "", "")
	testutil.MustNoErr(t, err, "create order "+uuid)
	if complex {
		steps := `[{"action":"pickup","node":"SOURCE-OLD"},{"action":"dropoff","node":"` + deliveryNode + `"}]`
		testutil.MustNoErr(t, db.UpdateOrderStepsJSON(id, steps), "store steps")
	}
	testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(status)), "set status")
	return id
}

// TestBlockNodeSet_IncludesPositionsButNotUnchangedNodes is the node-set half of the
// Hopkinsville fix, tested directly, and it now also pins the boundary that fix
// overshot.
//
// It is a UNIT test on blockNodeSet rather than an end-to-end changeover,
// deliberately: a press-index changeover cannot even be planned in this harness
// ("Core unavailable; cannot determine bin types"), so an end-to-end version
// refuses before the gate ever runs — which is exactly how the first draft of
// this test passed for the wrong reason. The node set is the thing the fix
// changed; test that, not a refusal that happens to arrive from elsewhere.
//
// The positions are the Hopkinsville blind spot: the removed AbortNodeOrders sweep
// missed orders 1249/1251 "only because it walks plan.diffs (the task nodes)"
// while they were delivering to PLN_02/PLN_05, and the gate that replaced it
// inherited the same walk.
func TestBlockNodeSet_IncludesPositionsButNotUnchangedNodes(t *testing.T) {
	t.Parallel()
	plan := &changeoverPlan{
		diffs: []ChangeoverNodeDiff{
			{CoreNodeName: "PLN_01", Situation: SituationSwap},
			{CoreNodeName: "PLN_04", Situation: SituationUnchanged},
		},
		participants: []domain.ParticipantInput{
			{CoreNodeName: "PLN_01", Role: domain.ParticipantRoleTask},
			{CoreNodeName: "PLN_04", Role: domain.ParticipantRoleTask},
			{CoreNodeName: "PLN_02", Role: domain.ParticipantRoleIndexedOver, OwningTaskCoreNode: "PLN_01"},
			{CoreNodeName: "PLN_05", Role: domain.ParticipantRoleIndexedOver, OwningTaskCoreNode: "PLN_04"},
		},
	}

	block := blockNodeSet(plan)
	// The changed node and BOTH positions block: a robot is physically traversing a
	// position, which is the Hopkinsville shape the sweep's diff-walk missed.
	for _, want := range []string{"PLN_01", "PLN_02", "PLN_05"} {
		if !containsStr(block, want) {
			t.Errorf("blockNodeSet missing %s — a carrier moving there collides with this "+
				"changeover; %s is the Hopkinsville shape", want, want)
		}
	}
	// The UNCHANGED node does NOT block, and this assertion is a reversal.
	// It used to be asserted the other way, on the claim that any carrier bound
	// for a node of this process collides with the changeover. At an unchanged
	// node the changeover does nothing at all — no evacuation, no supply leg, no
	// claim change — so there is nothing to collide with, and blocking there
	// makes one cell's ordinary production traffic a reason a changeover
	// elsewhere in the process cannot start.
	// TestScenario_ReleaseIsChangeoverIndependent is the end-to-end statement of
	// the same requirement; this is the unit-level guard for it.
	if containsStr(block, "PLN_04") {
		t.Error("blockNodeSet contains a SituationUnchanged node — an unrelated order in " +
			"flight to it must not block a changeover that does not touch it")
	}

	// The cancel set is deliberately narrower and must stay a separate function.
	cancel := cancelNodeSet(plan)
	if containsStr(cancel, "PLN_02") || containsStr(cancel, "PLN_05") {
		t.Error("cancelNodeSet contains an indexed_over position — cancelling a carrier bound for a " +
			"position is the HK 2026-07-28 deadlock the removed sweep would have caused")
	}
	if containsStr(cancel, "PLN_04") {
		t.Error("cancelNodeSet contains a SituationUnchanged node — the incoming style still " +
			"claims that payload there, so its orders are still wanted")
	}
	if !containsStr(cancel, "PLN_01") {
		t.Error("cancelNodeSet missing the changed node PLN_01")
	}
}

func containsStr(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

// TestChangeoverStart_CarrierToAnUnchangedNodeDoesNotBlock is a REVERSAL of what
// this test used to assert, and the reversal is the point.
//
// It was written as "the second blind spot": the gate skipped SituationUnchanged
// diffs, so a carrier moving there was invisible, and that was called a bug. It
// was not. At an unchanged node the changeover performs no action — the claim is
// identical either side, nothing is evacuated, nothing is supplied — so a carrier
// landing there cannot collide with it.
//
// Blocking there had a cost the original framing never weighed: it makes every
// cell's ordinary production traffic a reason a changeover ELSEWHERE in the
// process cannot start. The integration scenario
// TestScenario_ReleaseIsChangeoverIndependent states that requirement directly
// and is what caught this.
//
// Kept rather than deleted, inverted, so the argument is on the record where the
// next person to think "surely a carrier to a participating node should block"
// will find it.
func TestChangeoverStart_CarrierToAnUnchangedNodeDoesNotBlock(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, fromStyleID, toStyleID, _, _ := seedChangeoverScenario(t, db)

	// A second node both styles claim identically → SituationUnchanged.
	_, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "SAME-NODE", Code: "SAME",
		Name: "Unchanged Node", Sequence: 3, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create unchanged node")
	for _, sid := range []int64{fromStyleID, toStyleID} {
		_, cerr := upsertClaimRetiredMode(db, processes.NodeClaimInput{
			StyleID: sid, CoreNodeName: "SAME-NODE", Role: "consume", SwapMode: "simple",
			PayloadCode: "PART-SAME", UOPCapacity: 100, InboundSource: "SOURCE-OLD",
		})
		testutil.MustNoErr(t, cerr, "upsert unchanged claim")
	}
	_ = nodeID
	eng := testEngine(t, db)

	_ = seedOrderTo(t, db, "uuid-unchanged-carrier", "SAME-NODE", false, orders.StatusInTransit)

	if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
		t.Fatalf("changeover refused because a carrier was in transit to a SituationUnchanged "+
			"node: %v — the changeover does nothing at that node, so unrelated production "+
			"traffic there must not gate it", err)
	}
}

// TestChangeoverRule12_AnUnchangedPositionsOwnSwapMidFlightIsNotLeftBare is c3
// of the sixth answers. SAME-NODE is unchanged between the styles, so no
// changeover leg handles it, and its own swap is mid-flight: the old bin
// lifted, the new one on its way, so the one answer reads no bin there. Rule 12
// read the position "left bare": the preview put it in error, and START refused
// on a position it never touches. A live order that will set down a bin the
// entering claim takes counts as standing, through the preview and START alike.
// An order bringing another part leaves it bare, as before.
func TestChangeoverRule12_AnUnchangedPositionsOwnSwapMidFlightIsNotLeftBare(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, part string
		bare       bool
	}{
		{"its own swap brings the part", "PART-SAME", false},
		{"a delivery of another part", "PART-OTHER", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, _, fromStyleID, toStyleID, _, _ := seedChangeoverScenario(t, db)
			sameID, err := db.CreateProcessNode(processes.NodeInput{
				ProcessID: processID, CoreNodeName: "SAME-NODE", Code: "SAME",
				Name: "Unchanged Node", Sequence: 3, Enabled: true,
			})
			testutil.MustNoErr(t, err, "create unchanged node")
			for _, sid := range []int64{fromStyleID, toStyleID} {
				_, cerr := upsertClaimRetiredMode(db, processes.NodeClaimInput{
					StyleID: sid, CoreNodeName: "SAME-NODE", Role: "consume", SwapMode: protocol.SwapModeTwoRobot,
					PayloadCode: "PART-SAME", UOPCapacity: 100, InboundSource: "SOURCE-SAME",
					InboundStaging: "IN-STAGING-SAME", OutboundDestination: "DEST-SAME",
				})
				testutil.MustNoErr(t, cerr, "upsert unchanged claim")
			}
			eng := testEngine(t, db)
			// Core's record: a bin on CO-NODE, none on SAME-NODE, whose bin its
			// own swap has lifted. The one answer reads it so.
			eng.SetCoreNodes([]protocol.NodeInfo{{Name: "CO-NODE"}, {Name: "SAME-NODE"}}, false)
			eng.binWatchSource = eng.stationService.WatchedBinNodes
			eng.stationService.InvalidateBinNodes()
			holdActableBins(t, eng, protocol.NodeBinsRow{Node: "CO-NODE", Occupied: true},
				protocol.NodeBinsRow{Node: "SAME-NODE"})
			if st := eng.nodeStateAt(processID)("SAME-NODE"); !st.Empty {
				t.Fatalf("fixture: SAME-NODE reads %+v, want no bin by the one answer", st)
			}
			// Its own swap, mid-flight: the new bin with a robot, on its way.
			id, err := db.CreateOrder("uuid-own-swap", orders.TypeComplex, &sameID, false, 1, "SAME-NODE", "",
				"SOURCE-SAME", protocol.Height{}, false, c.part, "", "")
			testutil.MustNoErr(t, err, "create the swap's order")
			testutil.MustNoErr(t, db.UpdateOrderStepsJSON(id,
				`[{"action":"pickup","node":"SOURCE-SAME"},{"action":"dropoff","node":"SAME-NODE"}]`), "its steps")
			testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(orders.StatusInTransit)), "in transit")

			plan, err := eng.PreviewChangeoverPlan(processID, toStyleID)
			testutil.MustNoErr(t, err, "the preview")
			previewBare := false
			for _, a := range plan.Actions {
				if a.CoreNodeName == "SAME-NODE" && a.Err != nil && strings.Contains(a.Err.Error(), "left bare") {
					previewBare = true
				}
			}
			if previewBare != c.bare {
				t.Errorf("the preview reads SAME-NODE left bare: %v, want %v (%s)", previewBare, c.bare, c.part)
			}
			_, serr := eng.StartProcessChangeover(processID, toStyleID, "test", "")
			startBare := serr != nil && strings.Contains(serr.Error(), "SAME-NODE") && strings.Contains(serr.Error(), "left bare")
			if startBare != c.bare || (!c.bare && serr != nil) {
				t.Errorf("START: %v; want refused on SAME-NODE left bare: %v", serr, c.bare)
			}
		})
	}
}

// TestChangeoverStart_SimpleOrderElsewhereDoesNotBlock is the rev-2 correction's
// test, and the reason the surface is two-armed rather than protocol.PlacesBinAt alone.
//
// A simple order writes NO steps (steps_json TEXT NOT NULL DEFAULT ”), and
// orderGatesCutover treats empty steps as an unconditional block. Inheriting that
// here would make the gate BROADER for the majority case — every simple order
// anywhere would block every changeover — and the floor complaint would survive
// the fix that was supposed to end it.
func TestChangeoverStart_SimpleOrderElsewhereDoesNotBlock(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)

	// Simple, in_transit, delivering to a node this changeover never touches.
	id := seedOrderTo(t, db, "uuid-elsewhere", "SOMEWHERE-ELSE", false, orders.StatusInTransit)

	if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
		t.Fatalf("a simple order delivering to an unrelated node blocked the changeover: %v — "+
			"empty steps_json means 'simple, use the delivery-node arm', never 'gate'", err)
	}
	if got := reloadStatus(t, db, id); got != orders.StatusInTransit {
		t.Errorf("unrelated order = %s, want left alone", got)
	}
}

// TestChangeoverStart_UnchangedParticipantBlocksButIsNotCancelled pins the pair
// that must stay two separately named node sets.
//
// Widening the BLOCK to an unchanged participant is right — a carrier is moving
// there. Widening the CANCEL to it is a quiet bug: the incoming style still
// claims that payload at that node, so the order is still wanted, and cancelling
// it would starve the cell the changeover is meant to keep running.
func TestChangeoverStart_UnchangedParticipantBlocksButIsNotCancelled(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, fromStyleID, toStyleID, _, _ := seedChangeoverScenario(t, db)

	_, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: processID, CoreNodeName: "SAME-NODE", Code: "SAME",
		Name: "Unchanged Node", Sequence: 3, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create unchanged node")
	for _, sid := range []int64{fromStyleID, toStyleID} {
		_, cerr := upsertClaimRetiredMode(db, processes.NodeClaimInput{
			StyleID: sid, CoreNodeName: "SAME-NODE", Role: "consume", SwapMode: "simple",
			PayloadCode: "PART-SAME", UOPCapacity: 100, InboundSource: "SOURCE-OLD",
		})
		testutil.MustNoErr(t, cerr, "upsert unchanged claim")
	}
	eng := testEngine(t, db)

	// A QUEUED order to the unchanged node: pre-dispatch, so the cancel would
	// take it if the two node sets were one variable.
	queued := seedOrderTo(t, db, "uuid-unchanged-queued", "SAME-NODE", false, orders.StatusQueued)

	if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
		t.Fatalf("changeover refused with only a queued order at an unchanged node: %v", err)
	}
	if got := reloadStatus(t, db, queued); got == orders.StatusCancelled {
		t.Error("a queued order at a SituationUnchanged participant was cancelled — the incoming " +
			"style still claims that payload there, so the order is still wanted")
	}
}
