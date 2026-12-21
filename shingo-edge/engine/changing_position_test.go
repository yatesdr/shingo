package engine

import (
	"errors"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store"
)

// changing_position_test.go: the one answer to "is this position changing in
// an open changeover" (changingTask), and each maker of an order to a
// position that reads it.

// openChangingTask opens a changeover on processID with one task at nodeID in
// situation and state, linking legs when given, as START leaves one.
func openChangingTask(t *testing.T, db *store.DB, processID, nodeID int64, situation string, state domain.NodeTaskState,
	next, release *int64) (coID, taskID int64) {
	t.Helper()
	res, err := db.Exec(`INSERT INTO process_changeovers (process_id, to_style_id, state, called_by)
		VALUES (?, 1, 'active', 'test')`, processID)
	testutil.MustNoErr(t, err, "open a changeover")
	id, err := res.LastInsertId()
	coID = testutil.Must(t, id, err, "the changeover's id")
	res, err = db.Exec(`INSERT INTO changeover_node_tasks (process_changeover_id, process_node_id, situation, state,
		next_material_order_id, old_material_release_order_id) VALUES (?, ?, ?, ?, ?, ?)`,
		coID, nodeID, situation, state, next, release)
	testutil.MustNoErr(t, err, "its task")
	id, err = res.LastInsertId()
	taskID = testutil.Must(t, id, err, "the task's id")
	return coID, taskID
}

// TestChangingTask_AnOpenTaskStillToChange: a position is changing while its
// process's open changeover has a task there still to change it; not once
// that task is done, not for an unchanged position, and not with no
// changeover open.
func TestChangingTask_AnOpenTaskStillToChange(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		situation string
		state     domain.NodeTaskState
		open      bool
		want      bool
	}{
		{"waiting on Core's act", "swap", domain.NodeTaskWaiting, true, true},
		{"its swap under way", "swap", domain.NodeTaskStagingRequested, true, true},
		{"its swap done", "swap", domain.NodeTaskSwitched, true, false},
		{"an unchanged position", "unchanged", domain.NodeTaskUnchanged, true, false},
		{"the changeover ended", "swap", domain.NodeTaskStagingRequested, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, nodeID, _, _, _, _ := seedChangeoverScenario(t, db)
			eng := testEngine(t, db)
			coID, _ := openChangingTask(t, db, processID, nodeID, tc.situation, tc.state, nil, nil)
			if !tc.open {
				_, err := db.Exec(`UPDATE process_changeovers SET state = 'cancelled' WHERE id = ?`, coID)
				testutil.MustNoErr(t, err, "end the changeover")
			}
			node, err := db.GetProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the node")
			if task, co := eng.changingTask(node); (task != nil) != tc.want || (task != nil && co.ID != coID) {
				t.Errorf("changingTask = %+v of %+v, want changing %v", task, co, tc.want)
			}
		})
	}
}

// TestSequentialBackfill_AChangingPositionGetsNone: a steady-state Order A
// released at a sequential position that is changing mints no Order B, which
// would bring the outgoing claim's carrier; the same release with no
// changeover open mints it (TestSequentialSteadyState_RemovalStillMintsTheBackfill).
func TestSequentialBackfill_AChangingPositionGetsNone(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, _ := seedProduceNode(t, db, protocol.SwapModeSequential)
	eng := testEngine(t, db)
	eng.wireEventHandlers()
	if _, err := eng.RequestProduceSwap(nodeID, 0); err != nil {
		t.Fatalf("RequestProduceSwap: %v", err)
	}
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime")
	if rt.ActiveOrderID == nil {
		t.Fatalf("fixture: the swap request left no active order on the node")
	}
	openChangingTask(t, db, processID, nodeID, "swap", domain.NodeTaskStagingRequested, nil, nil)

	releaseAtLine(t, eng, *rt.ActiveOrderID, nodeID)

	if after := ordersDroppingAt(t, db, "PRODUCE-NODE"); len(after) != 0 {
		t.Errorf("after Order A was released at a changing position, %d orders bring PRODUCE-NODE a carrier (%v), "+
			"want none", len(after), after)
	}
}

// TestRobot3_AChangingPositionGetsOnlyTheChangeoversFollowOn: Robot 2's lift
// of the back at a changing press orders the back no carrier unless the pair
// is the changeover's own (its task links it), whose plan counts the
// follow-on, and not even then while the changeover is being cancelled (its
// row reads cancelling).
func TestRobot3_AChangingPositionGetsOnlyTheChangeoversFollowOn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		own, cancelling bool
		want            int
	}{{"another pair", false, false, 0}, {"the changeover's pair", true, false, 1},
		{"the changeover's pair, it being cancelled", true, true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, r1, r2 := robot3Pair(t, protocol.RefillByOwnRobot)
			node, err := db.GetProcessNode(nodeID)
			testutil.MustNoErr(t, err, "the press")
			var next, release *int64
			if tc.own {
				next, release = &r1.ID, &r2.ID
			}
			coID, _ := openChangingTask(t, db, node.ProcessID, nodeID, "swap", domain.NodeTaskStagingRequested, next, release)
			if tc.cancelling {
				_, err := db.Exec(`UPDATE process_changeovers SET state = ? WHERE id = ?`, domain.ChangeoverCancelling, coID)
				testutil.MustNoErr(t, err, "the changeover, being cancelled")
			}

			eng.HandleBinPickedUp(r2.UUID, 501, "INDEX-B")

			if got := followOnsTo(t, db, nodeID, "INDEX-B"); len(got) != tc.want {
				t.Errorf("Robot 2 lifted the back of a changing press: %d orders to the back, want %d", len(got), tc.want)
			}
		})
	}
}

// TestRobot3_ACancellingChangeoversPairGetsNoFollowOnAcrossARestart: the
// changeover is being cancelled, its own pair still working the cell and Core
// not answering its act, and the Edge restarts. Robot 2's lift of the back of
// that pair orders the back no carrier: the cancel is read off the
// changeover's row.
func TestRobot3_ACancellingChangeoversPairGetsNoFollowOnAcrossARestart(t *testing.T) {
	t.Parallel()
	eng, db, nodeID, r1, r2 := robot3Pair(t, protocol.RefillByOwnRobot)
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "the press")
	coID, _ := openChangingTask(t, db, node.ProcessID, nodeID, "swap", domain.NodeTaskStagingRequested, &r1.ID, &r2.ID)
	// The pair carries the changeover's episode, as the legs START makes do, so
	// the CANCEL waits for it (finishCancelIfClear).
	testutil.MustNoErr(t, db.SetChangeoverOriginID(coID, r1.OriginID), "the changeover's episode")
	eng.SetPayloadBinTypes(nil) // Core heard from: an Index Swap's changeover asks
	coreFor(t, eng).holdActs(true)
	if err := eng.CancelChangeover(node.ProcessID, true); !errors.Is(err, ErrCancelAwaitsCore) {
		t.Fatalf("CANCEL with Core's answer still to come = %v, want ErrCancelAwaitsCore", err)
	}

	restarted := testEngine(t, db)
	restarted.HandleBinPickedUp(r2.UUID, 501, "INDEX-B")

	if got := followOnsTo(t, db, nodeID, "INDEX-B"); len(got) != 0 {
		t.Errorf("Robot 2 lifted the back of a changeover being cancelled, after a restart: %d orders to the back, "+
			"want none", len(got))
	}
}

// TestKeepStaged_AChangingPositionWaitingOnCoreOrdersNothing: the keeper's
// pass at a line whose changing position still waits on Core's act orders
// nothing; once the position is under way it refills the bare spot for the
// incoming claim (keptFor).
func TestKeepStaged_AChangingPositionWaitingOnCoreOrdersNothing(t *testing.T) {
	t.Parallel()
	fx := seedLanding(t, protocol.ClaimRoleConsume, lineRows(protocol.ClaimRoleConsume))
	_, taskID := openChangingTask(t, fx.db, fx.processID, fx.nodeIDs["L1"], "swap", domain.NodeTaskWaiting, nil, nil)
	testutil.MustNoErr(t, fx.db.SetTargetStyle(fx.processID, &fx.toStyleID), "the incoming style")
	node, err := fx.db.GetProcessNode(fx.nodeIDs["L1"])
	testutil.MustNoErr(t, err, "the line")

	fx.eng.keepSpot(node, fx.eng.spotClaimAt(node), keeperSweep)
	if refills, _ := liveSpot(t, fx, "SPOT"); len(refills) != 0 {
		t.Fatalf("the keeper at a position waiting on Core's act ordered %+v, want nothing", refills)
	}

	_, err = fx.db.Exec(`UPDATE changeover_node_tasks SET state = ? WHERE id = ?`, domain.NodeTaskStagingRequested, taskID)
	testutil.MustNoErr(t, err, "the position under way")
	fx.eng.keepSpot(node, fx.eng.spotClaimAt(node), keeperSweep)
	if refills, _ := liveSpot(t, fx, "SPOT"); len(refills) != 1 || refills[0].PayloadCode != "PART-NEW" {
		t.Errorf("the keeper once the position is under way ordered %+v, want one refill of PART-NEW", refills)
	}
}
