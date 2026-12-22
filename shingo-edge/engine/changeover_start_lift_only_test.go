package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/release"
	"shingoedge/store"
)

// changeover_start_lift_only_test.go: an order that only lifts the bin of a
// changing node (a sequential pair's removal, wait(N) pickup(N) dropoff(OUT)),
// at changeover START. Core's act decides it by its steps
// (dispatch.ChangeoverOrders): with its lift still ahead it is the process's
// and is cancelled, released or not, and START goes on; once lifted it has
// departed and is left alone. (A gate asking only whether an order places a
// bin let it pass, and whichever of the two lifted second waited for good.)
// These run with testEngine's Core (coreLikePicks).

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
// the lift-only order is cancelled by Core's act at START, at every status,
// and the changeover starts. The bin stays on the node for the changeover's
// own swap.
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

// TestChangeoverStart_CancelsAReleasedLiftNotYetLifted: released and not yet
// lifted, the order is still the process's (SHAPE answer 49: an evac that has
// not lifted is cancelled): Core's act ends it, START goes on, and the bin
// stays for the changeover's own swap, whether the seat holds it or a produce
// RELEASE recorded it departed while Core still reads it there. It inverts
// TestChangeoverStart_RefusesWhileAReleasedLiftIsOnItsWay (START refused).
func TestChangeoverStart_CancelsAReleasedLiftNotYetLifted(t *testing.T) {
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
			cancelsAReleasedLiftNotYetLifted(t, tc.seat)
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

func cancelsAReleasedLiftNotYetLifted(t *testing.T, seat func(t *testing.T, eng *Engine, db *store.DB, nodeID int64)) {
	t.Helper()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)

	id := seedLiftOnlyAt(t, db, nodeID, "CO-NODE", "uuid-lift-released", orders.StatusPending)
	releaseFromItsWait(t, db, id)
	seat(t, eng, db, nodeID)

	if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
		t.Fatalf("START refused while a released order is on its way to lift CO-NODE's bin: %v", err)
	}
	if got := reloadStatus(t, db, id); got != orders.StatusCancelled {
		t.Errorf("released order not yet lifted = %s after START, want cancelled by Core's act", got)
	}
	co, err := db.GetActiveProcessChangeover(processID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("active changeover: %v", err)
	}
	if co == nil {
		t.Error("no changeover open after START")
	}
}

// TestChangeoverStart_LeavesALiftOnlyOrderAloneAfterItsLift: the bin has left
// the node (Core's record reads it empty), so the order neither blocks nor is
// cancelled by the Edge; Core leaves a lifted order to finish
// (TestChangeoverOrders_EachOrderByWhatItsRobotHasDone), so here it picks
// nothing.
func TestChangeoverStart_LeavesALiftOnlyOrderAloneAfterItsLift(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)
	coreFor(t, eng).orders = pickNothing

	id := seedLiftOnlyAt(t, db, nodeID, "CO-NODE", "uuid-lift-lifted", orders.StatusPending)
	releaseFromItsWait(t, db, id)
	// The lift: Core's record reads CO-NODE empty,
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
