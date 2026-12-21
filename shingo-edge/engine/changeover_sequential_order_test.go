package engine

import (
	"errors"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
)

// changeover_sequential_order_test.go — on a sequential pair the pulling
// side's changeover leg is created when its partner's leg delivers, and only
// then. Before that it holds no order, so it hard-claims no bin at Core for a
// pickup it cannot reach (the A/B strand).

// seqTaskOf is the order links of the node task of nodeID in the changeover.
func seqTaskOf(t *testing.T, db *store.DB, coID, nodeID int64) (next, old *int64) {
	t.Helper()
	task, err := db.GetChangeoverNodeTaskByNode(coID, nodeID)
	testutil.MustNoErr(t, err, "node task")
	return task.NextMaterialOrderID, task.OldMaterialReleaseOrderID
}

// driveTo moves an order to status and raises the status change on the bus.
func driveTo(t *testing.T, eng *Engine, orderID, nodeID int64, status protocol.Status) {
	t.Helper()
	o, err := eng.db.GetOrder(orderID)
	testutil.MustNoErr(t, err, "get order")
	old := string(o.Status)
	testutil.MustNoErr(t, eng.db.UpdateOrderStatus(orderID, string(status)), "set status")
	eng.Events.Emit(Event{Type: EventOrderStatusChanged, Payload: OrderStatusChangedEvent{
		OrderID: orderID, OrderUUID: o.UUID, OrderType: o.OrderType,
		OldStatus: old, NewStatus: string(status), ProcessNodeID: &nodeID,
	}})
}

// TestSequentialChangeover_ThePullingLegWaitsForThePartnersDelivery — at the
// start only the parked side has a leg; the pulling side has none. When the
// parked side's leg delivers, the pulling side's leg is created, one order
// bringing its carrier.
//
// Scar: the pulling side's leg was created at START beside its partner's.
// Parked at its station wait, it hard-claimed the incoming part's mouth bin for
// a pickup it could not reach until the partner delivered; the partner's own
// bin of that part sat behind that mouth bin, so the partner queued on a dig
// Core would not plan, and neither moved.
func TestSequentialChangeover_ThePullingLegWaitsForThePartnersDelivery(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng, _, activeNodeID, parkedNodeID, co := seedSequentialScenarioRaw(t, db, false)

	if next, old := seqTaskOf(t, db, co.ID, activeNodeID); next != nil || old != nil {
		t.Fatalf("pulling side at start: next %v old %v, want no leg until its partner delivers", next, old)
	}
	parked, _ := seqTaskOf(t, db, co.ID, parkedNodeID)
	if parked == nil {
		t.Fatal("parked side at start has no leg")
	}
	if got := ordersDroppingAt(t, db, "SEQ-A"); len(got) != 0 {
		t.Fatalf("orders bringing SEQ-A a carrier at start = %v, want none", got)
	}

	driveTo(t, eng, *parked, parkedNodeID, orders.StatusInTransit)
	if next, _ := seqTaskOf(t, db, co.ID, activeNodeID); next != nil {
		t.Fatalf("pulling side has leg %d while its partner is only in transit", *next)
	}
	driveTo(t, eng, *parked, parkedNodeID, orders.StatusDelivered)

	next, _ := seqTaskOf(t, db, co.ID, activeNodeID)
	if next == nil {
		t.Fatal("pulling side has no leg after its partner delivered")
	}
	if got := ordersDroppingAt(t, db, "SEQ-A"); len(got) != 1 || got[0] != *next {
		t.Errorf("orders bringing SEQ-A a carrier = %v, want exactly its leg %d", got, *next)
	}
}

// TestSequentialChangeover_AFailedPartnerHoldsThePullingLegUntilItsRetryDelivers
// — the partner's leg fails: no pulling leg. A pulling leg created now would
// claim its bins ahead of the partner's retry and could form the same cycle.
// The operator's Retry on the partner (ReplanChangeoverNode) makes a new
// next-material leg on its task; that leg delivers, and the pulling leg is
// created then.
func TestSequentialChangeover_AFailedPartnerHoldsThePullingLegUntilItsRetryDelivers(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng, processID, activeNodeID, parkedNodeID, co := seedSequentialScenarioRaw(t, db, false)
	parked, _ := seqTaskOf(t, db, co.ID, parkedNodeID)

	driveTo(t, eng, *parked, parkedNodeID, orders.StatusFailed)
	if next, _ := seqTaskOf(t, db, co.ID, activeNodeID); next != nil {
		t.Fatalf("pulling side has leg %d after its partner's leg failed, want none until a partner leg delivers", *next)
	}
	// Retry on the held side is refused, naming its partner.
	partner, err := db.GetProcessNode(parkedNodeID)
	testutil.MustNoErr(t, err, "the partner")
	if err := eng.ReplanChangeoverNode(processID, activeNodeID); err == nil || !strings.Contains(err.Error(), partner.Name) {
		t.Errorf("Retry on the held side = %v, want a refusal naming its partner %s", err, partner.Name)
	}
	if next, _ := seqTaskOf(t, db, co.ID, activeNodeID); next != nil {
		t.Fatalf("pulling side has leg %d after a Retry while it is held", *next)
	}

	// The partner's failure, as Core tells it, puts the partner in error; the
	// operator's Retry there makes its leg again (START's plan for the node).
	failed, err := db.GetOrder(*parked)
	testutil.MustNoErr(t, err, "the partner's failed leg")
	emitOrderFailed(eng, failed.ID, failed.UUID, failed.OrderType, "no robot could take it")
	testutil.MustNoErr(t, eng.ReplanChangeoverNode(processID, parkedNodeID), "the operator retries the partner")
	retry, _ := seqTaskOf(t, db, co.ID, parkedNodeID)
	if retry == nil || *retry == *parked {
		t.Fatalf("partner task's leg = %v after Retry, want a new leg in place of %d", retry, *parked)
	}
	if next, _ := seqTaskOf(t, db, co.ID, activeNodeID); next != nil {
		t.Fatalf("pulling side has leg %d while the partner's retry is out", *next)
	}
	driveTo(t, eng, *retry, parkedNodeID, orders.StatusDelivered)
	if next, _ := seqTaskOf(t, db, co.ID, activeNodeID); next == nil {
		t.Fatal("pulling side has no leg after the partner's retry delivered")
	}
}

// TestSequentialChangeover_APartnerDeliveredWhileItsChangeoverIsCancellingMakesNoLeg
// — the changeover is cancelling, Core not yet answered its act, when the
// partner's leg delivers: the pulling side's leg is not made (its row reads
// cancelling), so nothing new is ordered for a changeover being cancelled.
// Core's answer applies nothing, the delivered leg still the changeover's own
// at the cell; its confirm finishes the cancel, the pulling side still with no
// leg.
func TestSequentialChangeover_APartnerDeliveredWhileItsChangeoverIsCancellingMakesNoLeg(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng, processID, activeNodeID, parkedNodeID, co := seedSequentialScenarioRaw(t, db, false)
	parked, _ := seqTaskOf(t, db, co.ID, parkedNodeID)
	if parked == nil {
		t.Fatal("parked side at start has no leg")
	}
	core := coreFor(t, eng)
	core.holdActs(true)
	if err := eng.CancelChangeover(processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
		t.Fatalf("CANCEL with Core's answer still to come = %v, want ErrCancelAwaitsCore", err)
	}

	driveTo(t, eng, *parked, parkedNodeID, orders.StatusDelivered)
	if next, _ := seqTaskOf(t, db, co.ID, activeNodeID); next != nil {
		t.Errorf("pulling side has leg %d after its partner delivered while cancelling, want none", *next)
	}
	if got := ordersDroppingAt(t, db, "SEQ-A"); len(got) != 0 {
		t.Errorf("orders bringing SEQ-A a carrier while cancelling = %v, want none", got)
	}

	core.holdActs(false)
	core.answer(t, eng)
	if now, err := db.GetProcessChangeoverByID(co.ID); err != nil || now.State != domain.ChangeoverCancelling {
		t.Errorf("the changeover after Core's answer, its delivered leg not confirmed = %+v (%v), want cancelling",
			now, err)
	}
	driveTo(t, eng, *parked, parkedNodeID, orders.StatusConfirmed)
	o, err := db.GetOrder(*parked)
	testutil.MustNoErr(t, err, "the partner's leg")
	eng.Events.Emit(Event{Type: EventOrderCompleted, Payload: OrderCompletedEvent{OrderID: o.ID, OrderUUID: o.UUID,
		OrderType: o.OrderType, ProcessNodeID: o.ProcessNodeID}})
	if now, err := db.GetProcessChangeoverByID(co.ID); err != nil || now.State != domain.ChangeoverCancelled {
		t.Errorf("the changeover after its delivered leg's confirm = %+v (%v), want cancelled", now, err)
	}
	if next, _ := seqTaskOf(t, db, co.ID, activeNodeID); next != nil {
		t.Errorf("pulling side has leg %d after its partner's confirm while cancelling, want none", *next)
	}
	if got := ordersDroppingAt(t, db, "SEQ-A"); len(got) != 0 {
		t.Errorf("orders bringing SEQ-A a carrier after the cancel = %v, want none", got)
	}
}

// TestSequentialChangeover_APartnerDeliveredAfterARestartWithItsCancelOutMakesNoLeg
// — the changeover is being cancelled, the partner's leg still working the
// cell and Core not answering its act, and the Edge restarts before that leg
// delivers: the pulling side's leg is not made, the cancel read off the
// changeover's row.
func TestSequentialChangeover_APartnerDeliveredAfterARestartWithItsCancelOutMakesNoLeg(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng, processID, activeNodeID, parkedNodeID, co := seedSequentialScenarioRaw(t, db, false)
	parked, _ := seqTaskOf(t, db, co.ID, parkedNodeID)
	if parked == nil {
		t.Fatal("parked side at start has no leg")
	}
	coreFor(t, eng).holdActs(true)
	if err := eng.CancelChangeover(processID, true); !errors.Is(err, ErrCancelAwaitsCore) {
		t.Fatalf("CANCEL with Core's answer still to come = %v, want ErrCancelAwaitsCore", err)
	}

	restarted := testEngine(t, db)
	restarted.wireEventHandlers()
	coreFor(t, restarted).holdActs(true)
	driveTo(t, restarted, *parked, parkedNodeID, orders.StatusDelivered)
	if next, _ := seqTaskOf(t, db, co.ID, activeNodeID); next != nil {
		t.Errorf("pulling side has leg %d after its partner delivered across a restart while cancelling, "+
			"want none", *next)
	}
	if got := ordersDroppingAt(t, db, "SEQ-A"); len(got) != 0 {
		t.Errorf("orders bringing SEQ-A a carrier across a restart while cancelling = %v, want none", got)
	}
}

// TestSequentialChangeover_AnEvacuateIsNotHeld — a tooling evacuate clears the
// pull from both positions (applyNodeAction), so there is no pulling side and
// nothing is held: both legs exist at the start.
func TestSequentialChangeover_AnEvacuateIsNotHeld(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, _, activeNodeID, parkedNodeID, co := seedSequentialScenarioRaw(t, db, true)
	for _, n := range []int64{activeNodeID, parkedNodeID} {
		if next, old := seqTaskOf(t, db, co.ID, n); next == nil && old == nil {
			t.Errorf("node %d has no leg at the start of an evacuate", n)
		}
	}
}
