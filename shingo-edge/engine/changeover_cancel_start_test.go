package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// changeover_cancel_start_test.go: cancelling pre-dispatch orders at changeover
// initiation, asserted through StartProcessChangeover, never the mechanism. A
// pre-dispatch order has no carrier assigned, so left alive it survives the
// cutover, keeps its claim on the old style's payload and delivers to a cell
// that stopped running that style. The cancel is scoped by status to
// protocol.IsPreDispatch, so it cannot touch a carrier: an in-flight leg on a
// press-index swap often carries the empties the changeover's own index legs
// pick up, and cancelling it mid-delivery deadlocks the changeover
// (TestChangeoverStart_LeavesBlockingOrdersAlone).

// seedSecondProcess creates an independent process + node, for asserting the
// cancel does not reach across process boundaries.
func seedSecondProcess(t *testing.T, db *store.DB) (processID, nodeID int64) {
	t.Helper()
	processID, err := db.CreateProcess("OTHER-PROC", "unrelated process", "", "", false)
	testutil.MustNoErr(t, err, "create other process")
	nodeID, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "OTHER-NODE",
		Code:         "OTH1",
		Name:         "Other Node",
		Sequence:     1,
		Enabled:      true,
	})
	testutil.MustNoErr(t, err, "create other node")
	db.EnsureProcessNodeRuntime(nodeID)
	return processID, nodeID
}

// seedOrderAt creates an order attached to a node, drives it to the given
// status, and parks it in the node's active runtime slot.
//
// delivery_node is set to the node's CORE name as well as the process_node_id
// being attached, so the order is discoverable both by the runtime-slot surface
// and by the destination-keyed one. These tests specify what happens to the
// order, not how it was found.
func seedOrderAt(t *testing.T, db *store.DB, nodeID int64, coreNode, uuid, payload string, status protocol.Status) int64 {
	t.Helper()
	id, err := db.CreateOrder(uuid, orders.TypeMove, &nodeID, false, 1,
		coreNode, "", "SOURCE-OLD", protocol.Height{}, false, payload, "", "")
	testutil.MustNoErr(t, err, "create order "+uuid)
	testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(status)), "set status "+string(status))
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, &id, nil), "attach order to runtime")
	return id
}

func reloadStatus(t *testing.T, db *store.DB, orderID int64) protocol.Status {
	t.Helper()
	o, err := db.GetOrder(orderID)
	testutil.MustNoErr(t, err, "reload order")
	return o.Status
}

// TestChangeoverStart_CancelsPreDispatchAtParticipant is the floor complaint,
// stated as a test. Every status in protocol.IsPreDispatch gets its own subtest:
// `queued` is the one operators hit, but pending is the same fact
// one step earlier and a cancel that missed it would leave the same stale
// order behind for a narrower reason.
//
// The order is a SIMPLE move on purpose. BuildConsumePlan downgrades a swap to a
// simple move when the head node is empty, and an empty head IS the starvation
// condition this project exists for — so a type filter would systematically miss
// the case the work was called for.
func TestChangeoverStart_CancelsPreDispatchAtParticipant(t *testing.T) {
	t.Parallel()
	for _, status := range []protocol.Status{
		orders.StatusQueued,
		orders.StatusPending,
	} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
			eng := testEngine(t, db)

			orderID := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-cancel-"+string(status), "PART-OLD", status)

			if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
				t.Fatalf("changeover refused with only a %s order at the node: %v", status, err)
			}

			if got := reloadStatus(t, db, orderID); got != orders.StatusCancelled {
				t.Errorf("order status = %s, want cancelled — a pre-dispatch order has no "+
					"carrier and the operator has said the line is going elsewhere", got)
			}
		})
	}
}

// TestChangeoverStart_CancelsBothSwapSiblings pins the sibling rule. A complex
// consume request is created as a LINKED PAIR, and cancelling one leg leaves the
// survivor parked on QueueWaitingForPartner waiting for a partner that will
// never claim a bin — a strictly worse state than the one the cancel set out to
// clear.
func TestChangeoverStart_CancelsBothSwapSiblings(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)

	supplyID := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-swap-supply", "PART-OLD", orders.StatusQueued)
	evacID, err := db.CreateOrder("uuid-swap-evac", orders.TypeComplex, &nodeID, false, 1,
		"CO-NODE", "", "SOURCE-OLD", protocol.Height{}, false, "PART-OLD", "", "")
	testutil.MustNoErr(t, err, "create evac leg")
	testutil.MustNoErr(t, db.UpdateOrderStatus(evacID, string(orders.StatusQueued)), "queue evac leg")
	testutil.MustNoErr(t, db.LinkOrderSiblings(supplyID, evacID), "link siblings")
	// Both legs of a swap occupy the head node's two runtime slots.
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, &supplyID, &evacID), "attach both legs")

	if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
		t.Fatalf("changeover refused with two queued legs at the node: %v", err)
	}

	if got := reloadStatus(t, db, supplyID); got != orders.StatusCancelled {
		t.Errorf("supply leg = %s, want cancelled", got)
	}
	if got := reloadStatus(t, db, evacID); got != orders.StatusCancelled {
		t.Errorf("evac leg = %s, want cancelled — cancelling one leg of a linked pair "+
			"strands the other on waiting_for_partner forever", got)
	}
}

// TestChangeoverStart_LeavesAnotherProcessAlone scopes the cancel. A changeover
// on one process must not reach into another's orders, however similar they
// look — the node set is the changeover's own participants and nothing else.
func TestChangeoverStart_LeavesAnotherProcessAlone(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	_, otherNodeID := seedSecondProcess(t, db)
	eng := testEngine(t, db)

	mine := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-mine", "PART-OLD", orders.StatusQueued)
	theirs := seedOrderAt(t, db, otherNodeID, "OTHER-NODE", "uuid-theirs", "PART-OLD", orders.StatusQueued)

	if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
		t.Fatalf("changeover refused: %v", err)
	}

	if got := reloadStatus(t, db, mine); got != orders.StatusCancelled {
		t.Errorf("own-process order = %s, want cancelled", got)
	}
	if got := reloadStatus(t, db, theirs); got == orders.StatusCancelled {
		t.Error("an order at another process's node was cancelled — the cancel must be " +
			"scoped to this changeover's participants")
	}
}

// TestChangeoverStart_LeavesBlockingOrdersAlone: a carrier in motion is
// refused, not cancelled.
//
// Scar: a node-keyed AbortNodeOrders sweep cancelled orders mid-delivery on a
// press-index swap at Hopkinsville; two escaped it by accident, which is why
// the swap recovered.
func TestChangeoverStart_LeavesBlockingOrdersAlone(t *testing.T) {
	t.Parallel()
	for _, status := range []protocol.Status{
		orders.StatusInTransit,
		orders.StatusStaged,
		orders.StatusFaulted,
	} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
			eng := testEngine(t, db)

			orderID := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-block-"+string(status), "PART-OLD", status)

			if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err == nil {
				t.Fatalf("changeover started with a %s order at the node — live choreography must block", status)
			}
			if got := reloadStatus(t, db, orderID); got != status {
				t.Errorf("order moved to %s — a blocking order must be left EXACTLY as it was; "+
					"cancelling a carrier mid-delivery is the HK 2026-07-28 deadlock", got)
			}
		})
	}
}

// TestChangeoverStart_CancelReportsWhatItCancelled pins the return contract the
// abandon path depends on. Cancelling at initiation destroys a request the
// process may still need if the changeover is later abandoned, and it self-heals
// only where the claim has auto-reorder. The minimum owed to the operator is
// that the system can say what it took away, which requires the cancel to return
// the list rather than discard it.
func TestChangeoverStart_CancelReportsWhatItCancelled(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)

	orderID := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-reported", "PART-OLD", orders.StatusQueued)

	plan, err := eng.planChangeover(processID, toStyleID, false)
	testutil.MustNoErr(t, err, "plan changeover")
	live, err := db.ListActiveOrders()
	testutil.MustNoErr(t, err, "the live orders START reads")
	cancelled := eng.cancelPreDispatchAtParticipants(plan, live, nil)
	if len(cancelled) != 1 || cancelled[0] != orderID {
		t.Errorf("cancelled = %v, want exactly [%d] — the abandon path needs the ID list "+
			"to tell the operator what was taken away", cancelled, orderID)
	}
}

// TestChangeoverStart_ClearsTheRuntimeSlotItCancelled: after the cancel the
// slot names no dead work. A pointer left at a cancelled order is the
// phantom-badge family: the board reads the slot, finds a terminal order and
// renders state for work that no longer exists. The invariant is not "the slot
// is empty": the applier repoints the slots at the legs it creates
// (changeover_applier.go), so the fresh supply leg sits where the cancelled
// order was.
func TestChangeoverStart_ClearsTheRuntimeSlotItCancelled(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, nodeID, _, toStyleID, _, _ := seedChangeoverScenario(t, db)
	eng := testEngine(t, db)

	cancelledID := seedOrderAt(t, db, nodeID, "CO-NODE", "uuid-slotclear", "PART-OLD", orders.StatusQueued)

	if _, err := eng.StartProcessChangeover(processID, toStyleID, "test", ""); err != nil {
		t.Fatalf("changeover refused: %v", err)
	}

	runtime, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "reload runtime")
	if runtime == nil {
		return
	}
	for _, slot := range []struct {
		name string
		id   *int64
	}{
		{"active", runtime.ActiveOrderID},
		{"staged", runtime.StagedOrderID},
	} {
		if slot.id == nil {
			continue
		}
		if *slot.id == cancelledID {
			t.Errorf("%s slot still points at order %d after it was cancelled", slot.name, cancelledID)
			continue
		}
		// Whatever replaced it must be live work, or the phantom badge is
		// back wearing a different order ID.
		o, gerr := db.GetOrder(*slot.id)
		if gerr != nil || o == nil {
			t.Errorf("%s slot points at order %d which does not load: %v", slot.name, *slot.id, gerr)
			continue
		}
		if orders.IsTerminal(protocol.Status(o.Status)) {
			t.Errorf("%s slot points at order %d in terminal status %s", slot.name, o.ID, o.Status)
		}
	}
}

// TestChangeoverPlan_ParticipantsNeverContainALoaderNode: a changeover's node
// set is built from style claims, and a loader (domain.Loader) carries no
// style, no active_style_id and no swap mode, so a manual_swap loader window
// cannot enter it. That is why the cancel carries no swap-mode carve-out for
// loaders; a change that puts a loader node in the set fails here first.
func TestChangeoverPlan_ParticipantsNeverContainALoaderNode(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	processID, _, _, toStyleID, _, _ := seedChangeoverScenario(t, db)

	// A manual_swap loader window on the same process, claimed by the ACTIVE
	// style — the shape the deleted carve-out was written to defend against.
	loaderNodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID:    processID,
		CoreNodeName: "SMN-LOADER",
		Code:         "SMN1",
		Name:         "Loader Window",
		Sequence:     2,
		Enabled:      true,
	})
	testutil.MustNoErr(t, err, "create loader node")
	db.EnsureProcessNodeRuntime(loaderNodeID)

	eng := testEngine(t, db)
	plan, err := eng.planChangeover(processID, toStyleID, false)
	testutil.MustNoErr(t, err, "plan changeover")

	for _, p := range plan.participants {
		if p.CoreNodeName == "SMN-LOADER" {
			t.Fatalf("a loader window entered plan.participants (role %q) — loaders do not "+
				"change over, and the cancel relies on that instead of a swap-mode clause. "+
				"If this is now legitimate, the carve-out discussion reopens", p.Role)
		}
	}
	for _, d := range plan.diffs {
		if d.CoreNodeName == "SMN-LOADER" {
			t.Fatal("a loader window entered plan.diffs — same invariant, one level down")
		}
	}
}
