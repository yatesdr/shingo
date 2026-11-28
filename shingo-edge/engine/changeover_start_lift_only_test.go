package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/release"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// changeover_start_lift_only_test.go — an order that only LIFTS the bin of a
// changing node, at changeover START.
//
// The start gate asked one question of a live order: does it place a bin at a
// changing node. An order that only takes the node's bin away (a sequential
// pair's removal: wait(N) pickup(N) dropoff(OUT)) answered no at every status,
// so START passed it; the changeover then planned its own pickup of the same
// bin, and whichever of the two lifted second waited for good (edge2 run
// post-edge2c-c8a8cc21, PRS_010B).
//
// What START does with it is read from its steps and where it stands in them:
// with its lift still ahead and not yet released towards it, it is cancelled,
// whatever its status; released and not yet lifted, the bin is leaving and
// START is refused for that moment; once lifted, it is left alone.

// seedLiftOnlyAt creates a lift-only order at coreNode, the sequential
// removal's shape, and drives it to status.
func seedLiftOnlyAt(t *testing.T, db *store.DB, nodeID int64, coreNode, uuid string, status protocol.Status) int64 {
	t.Helper()
	id, err := db.CreateOrder(uuid, orders.TypeComplex, &nodeID, false, 1,
		"DEST-OLD", "", coreNode, protocol.Height{}, false, "PART-OLD", "", "")
	testutil.MustNoErr(t, err, "create lift-only order "+uuid)
	steps := []protocol.ComplexOrderStep{
		stationWait(coreNode, release.PurposeReady),
		buildStep("pickup", coreNode),
		buildStep("dropoff", "DEST-OLD"),
	}
	raw, err := json.Marshal(steps)
	testutil.MustNoErr(t, err, "encode steps")
	facts, err := release.FactsFromSteps(steps, coreNode).Encode()
	testutil.MustNoErr(t, err, "encode facts")
	testutil.MustNoErr(t, db.UpdateOrderStepsAndFacts(id, string(raw), facts), "store steps")
	testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(status)), "set status "+string(status))
	return id
}

// stageAtItsWait is Core reporting the order staged at its first station wait.
func stageAtItsWait(t *testing.T, db *store.DB, orderID int64) {
	t.Helper()
	o, err := db.GetOrder(orderID)
	testutil.MustNoErr(t, err, "get order")
	first := 0
	testutil.MustNoErr(t, db.UpdateOrderStatus(orderID, string(orders.StatusStaged)), "staged")
	testutil.MustNoErr(t, db.SetOrderWaitPoint(o.UUID, &first, orders.WaitKindStation), "wait point")
}

// releaseFromItsWait is the operator's release of the first wait gone out and
// Core moving the robot on: in transit, released past the wait.
func releaseFromItsWait(t *testing.T, db *store.DB, orderID int64) {
	t.Helper()
	stageAtItsWait(t, db, orderID)
	intent, err := release.Intent{StationWait: 0, Origin: release.OriginStationOrder, SentAt: "2026-10-12T21:00:00Z"}.Encode()
	testutil.MustNoErr(t, err, "encode intent")
	testutil.MustNoErr(t, db.SetOrderReleaseIntent(orderID, intent), "intent sent")
	testutil.MustNoErr(t, db.UpdateOrderStatus(orderID, string(orders.StatusInTransit)), "in_transit")
}

// TestChangeoverStart_CancelsALiftOnlyOrderBeforeItsRelease: up to its release,
// the lift-only order is cancelled at START, at every status, and the
// changeover starts. The bin stays on the node for the changeover's own swap.
func TestChangeoverStart_CancelsALiftOnlyOrderBeforeItsRelease(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		drive func(t *testing.T, db *store.DB, id int64)
	}{
		{"pending", func(t *testing.T, db *store.DB, id int64) {}},
		{"submitted", func(t *testing.T, db *store.DB, id int64) {
			testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(orders.StatusSubmitted)), "submitted")
		}},
		{"acknowledged", func(t *testing.T, db *store.DB, id int64) {
			testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(orders.StatusAcknowledged)), "acknowledged")
		}},
		{"queued", func(t *testing.T, db *store.DB, id int64) {
			testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(orders.StatusQueued)), "queued")
		}},
		{"dispatched", func(t *testing.T, db *store.DB, id int64) {
			testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(orders.StatusDispatched)), "dispatched")
		}},
		{"in transit to its wait", func(t *testing.T, db *store.DB, id int64) {
			testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(orders.StatusInTransit)), "in_transit")
		}},
		{"staged at its wait", stageAtItsWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
			eng := testEngine(t, db)

			id := seedLiftOnlyAt(t, db, nodeID, "CO-NODE", "uuid-lift-"+tc.name, orders.StatusPending)
			tc.drive(t, db, id)

			if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
				t.Fatalf("START refused with a lift-only order %s at CO-NODE: %v — its lift is still ahead "+
					"and not released, so it is cancelled, not waited for", tc.name, err)
			}
			if got := reloadStatus(t, db, id); got != orders.StatusCancelled {
				t.Errorf("lift-only order %s = %s after START, want cancelled — left alive, it and the "+
					"changeover's own swap both lift CO-NODE's bin and the second waits for good", tc.name, got)
			}
		})
	}
}

// TestChangeoverStart_RefusesWhileAReleasedLiftIsOnItsWay: released and not
// yet lifted, the bin is leaving. START is refused with the carrier sentence,
// and the order is left exactly as it was. Whether the bin is still there is
// the one answer (binOnNode, Core's record), never the seat: a produce RELEASE
// records the carrier departed before the robot lifts it, and with Core still
// reading the bin there START is refused as when the seat holds it.
//
// RED at c8b55e09 for "the seat departed at the release": the gate read the
// seat, saw the lift behind the order, and START planned its own pickup of the
// bin the released order was on its way to lift.
func TestChangeoverStart_RefusesWhileAReleasedLiftIsOnItsWay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		seat func(t *testing.T, eng *Engine, db *store.DB, nodeID int64)
	}{
		{"the seat holds the bin", func(t *testing.T, eng *Engine, db *store.DB, nodeID int64) {
			bin := int64(41)
			testutil.MustNoErr(t, db.SetProcessNodeActiveBinID(nodeID, &bin), "CO-NODE's seat holds its bin")
		}},
		{"the seat departed at the release, Core still reads the bin", func(t *testing.T, eng *Engine, db *store.DB, nodeID int64) {
			testutil.MustNoErr(t, db.SetProcessNodeActiveBinID(nodeID, nil), "the seat's pointer cleared")
			eng.recordLinesideCarrier(nodeID, "CO-NODE", domain.UnknownCarrier(), domain.CarrierDeparted)
			coreReadsCoNode(t, eng, true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			refusesWhileAReleasedLiftIsOnItsWay(t, tc.seat)
		})
	}
}

// coreReadsCoNode makes Core's bins record of CO-NODE current: a bin there, or
// none.
func coreReadsCoNode(t *testing.T, eng *Engine, occupied bool) {
	t.Helper()
	eng.binWatchSource = eng.stationService.WatchedBinNodes
	testutil.MustNoErr(t, pushBins(eng, protocol.NodeBinsRow{Node: "CO-NODE", Occupied: occupied}), "Core's record of CO-NODE")
}

func refusesWhileAReleasedLiftIsOnItsWay(t *testing.T, seat func(t *testing.T, eng *Engine, db *store.DB, nodeID int64)) {
	t.Helper()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)

	id := seedLiftOnlyAt(t, db, nodeID, "CO-NODE", "uuid-lift-released", orders.StatusPending)
	releaseFromItsWait(t, db, id)
	seat(t, eng, db, nodeID)

	_, err := eng.StartProcessChangeover(processID, toStyleID, "test", "")
	if err == nil {
		t.Fatal("START accepted while a released order is on its way to lift CO-NODE's bin — the " +
			"changeover would plan its own pickup of a bin that is leaving")
	}
	if !strings.Contains(err.Error(), "a carrier is on its way") {
		t.Errorf("refusal = %q, want the existing \"a carrier is on its way\" sentence", err.Error())
	}
	if got := reloadStatus(t, db, id); got != orders.StatusInTransit {
		t.Errorf("released order = %s after the refusal, want in_transit, untouched", got)
	}
	co, err := db.GetActiveProcessChangeover(processID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("active changeover: %v", err)
	}
	if co != nil {
		t.Errorf("a refused START left changeover %d active", co.ID)
	}
}

// TestChangeoverStart_LeavesALiftOnlyOrderAloneAfterItsLift: the bin has left
// the node (Core's record reads it empty), so the order neither blocks nor is
// cancelled.
func TestChangeoverStart_LeavesALiftOnlyOrderAloneAfterItsLift(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)

	id := seedLiftOnlyAt(t, db, nodeID, "CO-NODE", "uuid-lift-lifted", orders.StatusPending)
	releaseFromItsWait(t, db, id)
	// The lift: Core's record reads CO-NODE empty (the one answer, binOnNode),
	// and the seat records it too: the pointer cleared and the carrier recorded
	// as gone (carrierLeft).
	testutil.MustNoErr(t, db.SetProcessNodeActiveBinID(nodeID, nil), "the seat's pointer cleared")
	eng.recordLinesideCarrier(nodeID, "CO-NODE", domain.UnknownCarrier(), domain.CarrierDeparted)
	coreReadsCoNode(t, eng, false)

	if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
		t.Fatalf("START refused after the order lifted CO-NODE's bin: %v — the bin has left", err)
	}
	if got := reloadStatus(t, db, id); got != orders.StatusInTransit {
		t.Errorf("lifted order = %s after START, want in_transit, left alone", got)
	}
}

// TestApplyNodeState_EmptyIsAdd_ThreeAnswers: at an empty node (the one answer,
// NodeState.Empty: Core's record and no landing just now, never the seat alone)
// a Swap is planned as a refill only, and so is one position's tooling Evacuate
// (a split press's position, or a marked position of a one-position claim on
// any line); a Drop orders nothing and stays a changing node (NothingToTake). A
// node holding a bin, or one the answer is unsure of, keeps the lift. A whole
// press's Evacuate is not touched.
func TestApplyNodeState_EmptyIsAdd_ThreeAnswers(t *testing.T) {
	t.Parallel()
	from := &processes.NodeClaim{CoreNodeName: "N", PayloadCode: "OLD"}
	to := &processes.NodeClaim{CoreNodeName: "N", PayloadCode: "NEW"}
	position := &processes.NodeClaim{CoreNodeName: "N", PayloadCode: "NEW", SwapMode: pressPositionSwapMode}
	press := &processes.NodeClaim{CoreNodeName: "N", PairedCoreNode: "N_B", PayloadCode: "NEW",
		SwapMode: protocol.SwapModeTwoRobotPressIndex}
	empty := NodeState{Seat: SeatEmpty, Empty: true}
	for _, tc := range []struct {
		name      string
		situation ChangeoverSituation
		from, to  *processes.NodeClaim
		st        NodeState
		want      ChangeoverSituation
		nothing   bool // NothingToTake: planned Unchanged, still a changing node
	}{
		{"swap, empty", SituationSwap, from, to, empty, SituationAdd, false},
		{"swap, a bin", SituationSwap, from, to, NodeState{Seat: SeatBin}, SituationSwap, false},
		{"swap, unsure", SituationSwap, from, to, NodeState{}, SituationSwap, false},
		// The one answer, not the seat (brief M, M6.2): a seat that reads empty
		// while Core's record or a landing just now says otherwise keeps the
		// lift; a seat still bound while Core reads the node empty (and no
		// landing just now) is empty.
		{"swap, the seat empty, the answer not", SituationSwap, from, to, NodeState{Seat: SeatEmpty}, SituationSwap, false},
		{"swap, the seat bound, the answer empty", SituationSwap, from, to, NodeState{Seat: SeatBin, Empty: true}, SituationAdd, false},
		{"a position's evacuate, empty", SituationEvacuate, from, position, empty, SituationAdd, false},
		{"a position's evacuate, a bin", SituationEvacuate, from, position, NodeState{Seat: SeatBin}, SituationEvacuate, false},
		{"a position's evacuate, unsure", SituationEvacuate, from, position, NodeState{}, SituationEvacuate, false},
		// Moved by brief M, M6.2: a marked position of a one-position claim on
		// any line (a weld cell's own node) and a Drop skip the lift when the
		// node is empty. Were: Evacuate, Drop.
		{"a claim's evacuate, empty", SituationEvacuate, from, to, empty, SituationAdd, false},
		{"a claim's evacuate, unsure", SituationEvacuate, from, to, NodeState{}, SituationEvacuate, false},
		{"a whole press's evacuate, empty", SituationEvacuate, from, press, empty, SituationEvacuate, false},
		{"drop, empty", SituationDrop, from, nil, empty, SituationUnchanged, true},
		{"drop, a bin", SituationDrop, from, nil, NodeState{Seat: SeatBin}, SituationDrop, false},
		{"drop, unsure", SituationDrop, from, nil, NodeState{Seat: SeatEmpty}, SituationDrop, false},
	} {
		diffs := []ChangeoverNodeDiff{{CoreNodeName: "N", Situation: tc.situation, FromClaim: tc.from, ToClaim: tc.to}}
		got := ApplyNodeState(diffs, func(string) NodeState { return tc.st })[0]
		if got.Situation != tc.want || got.NothingToTake != tc.nothing {
			t.Errorf("%s: situation %s, nothing to take %v; want %s, %v", tc.name, got.Situation, got.NothingToTake,
				tc.want, tc.nothing)
		}
		if got.NothingToTake && !changesNode(got) {
			t.Errorf("%s: a drop with nothing to take is no longer a changing node: START would leave the leaving "+
				"style's orders there alone", tc.name)
		}
	}
}

// TestChangeoverStart_LeavesALiftOnlyOrderAtAnUnchangedNodeAlone: at a node
// the changeover does nothing to, a lift-only order is ordinary production
// traffic, at any status.
func TestChangeoverStart_LeavesALiftOnlyOrderAtAnUnchangedNodeAlone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		drive func(t *testing.T, db *store.DB, id int64)
	}{
		{"queued", func(t *testing.T, db *store.DB, id int64) {
			testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(orders.StatusQueued)), "queued")
		}},
		{"staged at its wait", stageAtItsWait},
		{"released", releaseFromItsWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, nodes, _, toStyleID := seedMultiNodeScenario(t, db)
			eng := testEngine(t, db)

			id := seedLiftOnlyAt(t, db, nodes["NODE-UNCHANGED"], "NODE-UNCHANGED", "uuid-unch-"+tc.name, orders.StatusPending)
			tc.drive(t, db, id)
			before := reloadStatus(t, db, id)

			if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
				t.Fatalf("START refused over a lift-only order at an unchanged node: %v", err)
			}
			if got := reloadStatus(t, db, id); got != before {
				t.Errorf("lift-only order at NODE-UNCHANGED = %s after START, want %s — the changeover "+
					"does nothing there", got, before)
			}
		})
	}
}
