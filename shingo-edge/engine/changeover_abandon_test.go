package engine

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store"
)

// changeover_abandon_test.go — the awaiting_material park made visible (entry
// via the queue-reason push), and the outbox helpers other tests share.

func drainAbandonOutbox(t *testing.T, db *store.DB) {
	t.Helper()
	pending, _ := db.ListPendingOutbox(100)
	for _, m := range pending {
		_ = db.AckOutbox(m.ID)
	}
}

// decodeCancel unwraps an outbox OrderCancel envelope.
func decodeCancel(t *testing.T, db *store.DB) []protocol.OrderCancel {
	t.Helper()
	var out []protocol.OrderCancel
	for _, msg := range findOutboxByType(t, db, protocol.TypeOrderCancel) {
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(msg.Payload, &env), "unmarshal envelope")
		var oc protocol.OrderCancel
		testutil.MustNoErr(t, env.DecodePayload(&oc), "decode OrderCancel")
		out = append(out, oc)
	}
	return out
}

// TestAwaitingMaterial_EntryFromQueueReasonPush — V1a: Core's
// waiting_for_material push on a changeover SUPPLY order stamps the owning
// task awaiting_material. Any other code, or the same code on the EVAC leg,
// or a terminal task/changeover, must not.
func TestAwaitingMaterial_EntryFromQueueReasonPush(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	processID, _, _, toStyleID := seedPhase3SwapScenarioMode(t, db, protocol.SwapModeTwoRobot)
	eng.wireEventHandlers()
	_, task := startChangeover(t, eng, db, processID, toStyleID)
	if task.NextMaterialOrderID == nil || task.OldMaterialReleaseOrderID == nil {
		t.Fatal("scenario needs both legs")
	}
	supply, err := db.GetOrder(*task.NextMaterialOrderID)
	testutil.MustNoErr(t, err, "get supply")
	evac, err := db.GetOrder(*task.OldMaterialReleaseOrderID)
	testutil.MustNoErr(t, err, "get evac")

	// A non-material code does not stamp.
	testutil.MustNoErr(t, eng.orderMgr.SetOrderQueueReason(supply.UUID, "capacity", "waiting_for_capacity"), "other code")
	tk, err := db.GetChangeoverNodeTaskByNode(task.ProcessChangeoverID, task.ProcessNodeID)
	testutil.MustNoErr(t, err, "re-read task")
	if tk.State == domain.NodeTaskAwaitingMaterial {
		t.Fatal("a non-material queue code stamped awaiting_material")
	}

	// The evac leg never stamps (an evac doesn't park for material).
	testutil.MustNoErr(t, eng.orderMgr.SetOrderQueueReason(evac.UUID, "waiting", string(protocol.QueueWaitingForMaterial)), "evac push")
	tk, _ = db.GetChangeoverNodeTaskByNode(task.ProcessChangeoverID, task.ProcessNodeID)
	if tk.State == domain.NodeTaskAwaitingMaterial {
		t.Fatal("a waiting_for_material push on the EVAC leg stamped the task")
	}

	// The supply leg stamps.
	testutil.MustNoErr(t, eng.orderMgr.SetOrderQueueReason(supply.UUID, "Waiting for material", string(protocol.QueueWaitingForMaterial)), "supply push")
	tk, _ = db.GetChangeoverNodeTaskByNode(task.ProcessChangeoverID, task.ProcessNodeID)
	if tk.State != domain.NodeTaskAwaitingMaterial {
		t.Fatalf("task state = %q, want awaiting_material after the supply park push", tk.State)
	}

	// A terminal task never regresses to awaiting.
	testutil.MustNoErr(t, db.UpdateChangeoverNodeTaskState(tk.ID, domain.NodeTaskSwitched), "terminal task")
	testutil.MustNoErr(t, eng.orderMgr.SetOrderQueueReason(supply.UUID, "Waiting for material", string(protocol.QueueWaitingForMaterial)), "re-push")
	tk, _ = db.GetChangeoverNodeTaskByNode(task.ProcessChangeoverID, task.ProcessNodeID)
	if tk.State != domain.NodeTaskSwitched {
		t.Fatalf("terminal task regressed to %q on a late park push", tk.State)
	}
}
