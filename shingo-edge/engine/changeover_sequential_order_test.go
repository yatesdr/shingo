package engine

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/processes"
	"shingoedge/uop"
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
	// Retry on the held side is refused, naming its partner, and its row says
	// so in place of offering it.
	partner, err := db.GetProcessNode(parkedNodeID)
	testutil.MustNoErr(t, err, "the partner")
	heldFor := func(nodeID int64) string {
		task, err := db.GetChangeoverNodeTaskByNode(co.ID, nodeID)
		testutil.MustNoErr(t, err, "the side's task")
		return eng.HeldForPartner(co, task)
	}
	if err := eng.ReplanChangeoverNode(processID, activeNodeID); err == nil || !strings.Contains(err.Error(), partner.Name) {
		t.Errorf("Retry on the held side = %v, want a refusal naming its partner %s", err, partner.Name)
	}
	if got := heldFor(activeNodeID); got != partner.Name {
		t.Errorf("the held side's row waits for %q, want %q, whom Retry's refusal names", got, partner.Name)
	}
	if got := heldFor(parkedNodeID); got != "" {
		t.Errorf("the partner's row waits for %q, want its Retry offered", got)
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

// TestRetry_AndTheHeldLegsMakerMakeOneLegBetweenThem: the partner's leg
// delivers while a Retry is making the pulling side's leg, and a Retry is
// tapped while that delivery makes it. The second waits for the line and reads
// the task again, so the position gets one leg, the one its task names. The
// second runs from inside the first's create, before the task names the order.
func TestRetry_AndTheHeldLegsMakerMakeOneLegBetweenThem(t *testing.T) {
	t.Parallel()
	for _, retryFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "Retry first", false: "the delivery first"}[retryFirst], func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			eng, processID, pullingNodeID, parkedNodeID, co := seedSequentialScenarioRaw(t, db, false)
			partner, _ := seqTaskOf(t, db, co.ID, parkedNodeID)
			testutil.MustNoErr(t, db.UpdateOrderStatus(*partner, string(orders.StatusDelivered)), "the partner's leg delivered")
			retry := func() error { return eng.ReplanChangeoverNode(processID, pullingNodeID) }
			first, second := retry, func() error {
				eng.heldLegAfterDelivery(*partner, &parkedNodeID, "delivered")
				return nil
			}
			if !retryFirst {
				first, second = second, first
			}
			eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
			var met atomic.Bool
			done := make(chan error, 1)
			eng.Events.SubscribeTypes(func(Event) {
				if !met.CompareAndSwap(false, true) {
					return
				}
				gid := make(chan string, 1)
				go func() {
					gid <- goroutineID()
					done <- second()
				}()
				for id := <-gid; len(done) == 0 && !parkedOnCellLock(id, "lockCells"); {
					runtime.Gosched()
				}
			}, EventOrderCreated)

			testutil.MustNoErr(t, first(), "the first")
			if !met.Load() {
				t.Fatal("fixture: the first made no order")
			}
			if err := <-done; !retryFirst && (err == nil || !strings.Contains(err.Error(), "live")) {
				t.Errorf("the Retry behind the delivery = %v, want a refusal naming the live leg", err)
			}
			next, _ := seqTaskOf(t, db, co.ID, pullingNodeID)
			if got := ordersDroppingAt(t, db, "SEQ-A"); next == nil || len(got) != 1 || got[0] != *next {
				t.Errorf("orders bringing SEQ-A a carrier = %v, want one, the leg its task names (%v)", got, next)
			}
		})
	}
}

// TestRetry_ASideInErrorWaitsForItsPartner: the pulling side could not be
// planned at START and its reason is put right while its partner's leg is out.
// Its row and Retry's refusal both name the partner, and nothing is written;
// once the partner has its new bin the row offers Retry, which orders it.
func TestRetry_ASideInErrorWaitsForItsPartner(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng, processID, pullingNodeID, parkedNodeID, co := seedSequentialScenarioRaw(t, db, false)
	read := func() *processes.NodeTask {
		t.Helper()
		task, err := db.GetChangeoverNodeTaskByNode(co.ID, pullingNodeID)
		testutil.MustNoErr(t, err, "the pulling side's task")
		return task
	}
	eng.failNodeTask(read(), changeover.NodeAction{NodeName: "SEQ-A", Situation: string(SituationSwap)}, "the entering style's Inbound source")
	partner, err := db.GetProcessNode(parkedNodeID)
	testutil.MustNoErr(t, err, "the partner")

	if got := eng.HeldForPartner(co, read()); got != partner.Name {
		t.Errorf("the row in error waits for %q, want %q", got, partner.Name)
	}
	if err := eng.ReplanChangeoverNode(processID, pullingNodeID); err == nil || !strings.Contains(err.Error(), "until "+partner.Name+" has its new bin") {
		t.Errorf("Retry = %v, want a refusal until %s has its new bin", err, partner.Name)
	}
	if task := read(); task.State != domain.NodeTaskError || task.NextMaterialOrderID != nil {
		t.Errorf("after the refused Retry the row reads %s, want it as it was", taskReads(task))
	}

	leg, _ := seqTaskOf(t, db, co.ID, parkedNodeID)
	driveTo(t, eng, *leg, parkedNodeID, orders.StatusDelivered)
	if got := eng.HeldForPartner(co, read()); got != "" {
		t.Errorf("with the partner's new bin there the row still waits for %q", got)
	}
	testutil.MustNoErr(t, eng.ReplanChangeoverNode(processID, pullingNodeID), "Retry once the partner has its new bin")
	if task := read(); task.NextMaterialOrderID == nil {
		t.Errorf("Retry left the row %s, want its leg made", taskReads(task))
	}
}

// duringSetClaim is a delta sink that runs during inside the first SetClaim,
// Skip's write of the entering claim, before the task is marked.
type duringSetClaim struct {
	InventoryDeltaSink
	during func()
}

func (s duringSetClaim) SetClaim(nodeID int64, claimID *int64) error {
	s.during()
	return s.InventoryDeltaSink.SetClaim(nodeID, claimID)
}

// TestSkip_AndARetryLeaveNoOrderAtASkippedPosition: a Skip and a Retry of one
// position in the same instant. The second waits for the line and reads the
// position again: a Retry behind a Skip orders nothing, and a Skip behind a
// Retry skips nothing, naming the order made meanwhile. The second runs from
// inside the first, between its reads and its write of the task.
func TestSkip_AndARetryLeaveNoOrderAtASkippedPosition(t *testing.T) {
	t.Parallel()
	for _, retryFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "Retry first", false: "Skip first"}[retryFirst], func(t *testing.T) {
			t.Parallel()
			db := testEngineDB(t)
			eng, processID, pullingNodeID, parkedNodeID, co := seedSequentialScenarioRaw(t, db, false)
			partner, _ := seqTaskOf(t, db, co.ID, parkedNodeID)
			testutil.MustNoErr(t, db.UpdateOrderStatus(*partner, string(orders.StatusDelivered)), "the partner's leg delivered")
			retry := func() error { return eng.ReplanChangeoverNode(processID, pullingNodeID) }
			skip := func() error { return eng.SwitchNodeToTarget(processID, pullingNodeID) }
			first, second := retry, skip
			if !retryFirst {
				first, second = skip, retry
			}
			var met atomic.Bool
			done := make(chan error, 1)
			meanwhile := func() {
				if !met.CompareAndSwap(false, true) {
					return
				}
				gid := make(chan string, 1)
				go func() {
					gid <- goroutineID()
					done <- second()
				}()
				for id := <-gid; len(done) == 0 && !parkedOnCellLock(id, "lockCells"); {
					runtime.Gosched()
				}
			}
			mut := uop.New(db, "test.station", db, db)
			if retryFirst {
				eng.SetInventoryDeltaSink(mut)
				eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
				eng.Events.SubscribeTypes(func(Event) { meanwhile() }, EventOrderCreated)
			} else {
				eng.SetInventoryDeltaSink(duringSetClaim{InventoryDeltaSink: mut, during: meanwhile})
			}

			testutil.MustNoErr(t, first(), "the first")
			if !met.Load() {
				t.Fatal("fixture: the second was not tapped inside the first")
			}
			want := map[bool]string{true: "nothing was skipped", false: "already complete"}[retryFirst]
			if err := <-done; err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("the second = %v, want a refusal saying %q", err, want)
			}
			task, err := db.GetChangeoverNodeTaskByNode(co.ID, pullingNodeID)
			testutil.MustNoErr(t, err, "the task")
			got := ordersDroppingAt(t, db, "SEQ-A")
			if skipped := task.State == domain.NodeTaskSwitched; skipped == retryFirst || skipped == (len(got) != 0) {
				t.Errorf("the position reads %s with orders %v bringing it a carrier; a skipped one has none", taskReads(task), got)
			}
		})
	}
}

// TestRetry_AndTheHeldLegsMakerReadTheTaskAgainUnderTheLine: what a START, a
// CANCEL or a person did at the position while either waited for the line is
// what it decides from: no leg is made.
func TestRetry_AndTheHeldLegsMakerReadTheTaskAgainUnderTheLine(t *testing.T) {
	t.Parallel()
	for _, retried := range []bool{true, false} {
		for _, c := range []struct{ name, refusal string }{
			{"the changeover is being cancelled", "being cancelled"},
			{"another changeover is open", "another changeover"},
			{"the position was skipped", "already complete"},
		} {
			t.Run(fmt.Sprintf("%s, by Retry %v", c.name, retried), func(t *testing.T) {
				t.Parallel()
				db := testEngineDB(t)
				eng, processID, pullingNodeID, parkedNodeID, co := seedSequentialScenarioRaw(t, db, false)
				partner, _ := seqTaskOf(t, db, co.ID, parkedNodeID)
				testutil.MustNoErr(t, db.UpdateOrderStatus(*partner, string(orders.StatusDelivered)), "the partner's leg delivered")
				held, err := db.GetChangeoverNodeTaskByNode(co.ID, pullingNodeID)
				testutil.MustNoErr(t, err, "the held task")

				mu := eng.cellLockFor(&processes.NodeClaim{CoreNodeName: "SEQ-A"})
				mu.Lock()
				gid, done := make(chan string, 1), make(chan error, 1)
				go func() {
					gid <- goroutineID()
					if retried {
						done <- eng.ReplanChangeoverNode(processID, pullingNodeID)
						return
					}
					eng.heldLegAfterDelivery(*partner, &parkedNodeID, "delivered")
					done <- nil
				}()
				for id := <-gid; len(done) == 0 && !parkedOnCellLock(id, "lockCells"); {
					runtime.Gosched()
				}
				switch c.refusal {
				case "being cancelled":
					_, err = db.Exec(`UPDATE process_changeovers SET state='cancelling' WHERE id=?`, co.ID)
				case "another changeover":
					_, err = db.Exec(`UPDATE process_changeovers SET state='cancelled', completed_at=updated_at WHERE id=?`, co.ID)
					testutil.MustNoErr(t, err, "the changeover ends")
					nodes, nodesErr := db.ListProcessNodesByProcess(processID)
					testutil.MustNoErr(t, nodesErr, "the nodes")
					_, err = eng.changeoverService.Create(processID, co.FromStyleID, co.ToStyleID, "test", "",
						[]processes.NodeTaskInput{{ProcessID: processID, CoreNodeName: "SEQ-A", FromClaimID: held.FromClaimID,
							ToClaimID: held.ToClaimID, Situation: "swap", State: "swap_required"}}, nil, nodes)
				default:
					err = db.UpdateChangeoverNodeTaskState(held.ID, domain.NodeTaskSwitched)
				}
				mu.Unlock()
				testutil.MustNoErr(t, err, c.name)

				if err := <-done; retried && (err == nil || !strings.Contains(err.Error(), c.refusal)) {
					t.Errorf("Retry = %v, want a refusal: %q", err, c.refusal)
				}
				if got := ordersDroppingAt(t, db, "SEQ-A"); len(got) != 0 {
					t.Errorf("orders bringing SEQ-A a carrier = %v, want none", got)
				}
			})
		}
	}
}

// TestRetry_ALegItsTaskDoesNotNameIsSeen: the Edge stopped between making a
// position's leg and naming it on the task, which reads "Not ordered yet" with
// the leg out. Retry there is refused, naming the leg, until it is over.
func TestRetry_ALegItsTaskDoesNotNameIsSeen(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng, processID, _, parkedNodeID, co := seedSequentialScenarioRaw(t, db, false)
	leg, _ := seqTaskOf(t, db, co.ID, parkedNodeID)
	_, err := db.Exec(`UPDATE changeover_node_tasks SET next_material_order_id=NULL, state='swap_required'
		WHERE process_changeover_id=? AND process_node_id=?`, co.ID, parkedNodeID)
	testutil.MustNoErr(t, err, "the stop, before the task named its leg")
	o, err := db.GetOrder(*leg)
	testutil.MustNoErr(t, err, "the leg")
	if err := eng.ReplanChangeoverNode(processID, parkedNodeID); err == nil || !strings.Contains(err.Error(), o.UUID) {
		t.Errorf("Retry with leg %s out = %v, want a refusal naming it", o.UUID, err)
	}
	if got := ordersDroppingAt(t, db, "SEQ-B"); len(got) != 1 {
		t.Errorf("orders bringing SEQ-B a carrier = %v, want the one leg", got)
	}
	testutil.MustNoErr(t, db.UpdateOrderStatus(*leg, string(orders.StatusCancelled)), "the leg is over")
	testutil.MustNoErr(t, eng.ReplanChangeoverNode(processID, parkedNodeID), "Retry once it is over")
}

// TestSequentialChangeover_AHeldLegThatCannotBePlannedSaysWhy: the entering
// claim lost its outbound while its leg was held. The partner's delivery makes
// no leg and the row says why; mended, Retry makes it and the row says it no
// more.
func TestSequentialChangeover_AHeldLegThatCannotBePlannedSaysWhy(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng, processID, pullingNodeID, parkedNodeID, co := seedSequentialScenarioRaw(t, db, false)
	partner, _ := seqTaskOf(t, db, co.ID, parkedNodeID)
	outbound := func(to string) {
		_, err := db.Exec(`UPDATE style_node_claims SET outbound_destination=? WHERE core_node_name='SEQ-A'`, to)
		testutil.MustNoErr(t, err, "the outbound")
	}
	outbound("")
	driveTo(t, eng, *partner, parkedNodeID, orders.StatusDelivered)
	task, err := db.GetChangeoverNodeTaskByNode(co.ID, pullingNodeID)
	testutil.MustNoErr(t, err, "the held task")
	if task.State != domain.NodeTaskSwapRequired || task.NextMaterialOrderID != nil || !strings.Contains(task.SkipNote, "utbound") {
		t.Fatalf("with no outbound the held side reads %s, note %q; want it not ordered, saying why", taskReads(task), task.SkipNote)
	}
	outbound("DEST")
	testutil.MustNoErr(t, eng.ReplanChangeoverNode(processID, pullingNodeID), "Retry with the outbound mended")
	task, err = db.GetChangeoverNodeTaskByNode(co.ID, pullingNodeID)
	testutil.MustNoErr(t, err, "the held task")
	if task.NextMaterialOrderID == nil || task.SkipNote != "" {
		t.Errorf("after Retry the side reads %s, note %q; want it ordered and no note", taskReads(task), task.SkipNote)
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

// emptyOnBack makes h's produce Sequential pair one whose back holds an empty
// Core's record shows too, its counter wired and its catalog letting every part
// ride one carrier; the front keeps its bin and its parts.
func (h *relHarness) emptyOnBack() {
	h.t.Helper()
	_, err := h.db.DB.Exec(`UPDATE processes SET counter_plc_name='SYN-PLC', counter_tag_name='SYN-CNT', counter_enabled=1 WHERE id=?`,
		h.processID)
	testutil.MustNoErr(h.t, err, "wire the counter")
	h.countAt(h.partnerID, 0)
	h.eng.SetPayloadBinTypes([]protocol.PayloadBinTypeInfo{{PayloadCode: fxPart, BinTypeCode: "SYN-BIN"},
		{PayloadCode: fxPartNext, BinTypeCode: "SYN-BIN"}})
	holdActableBins(h.t, h.eng,
		protocol.NodeBinsRow{Node: fxPress, Occupied: true, BinID: fxBin, BinTypeCode: "SYN-BIN", PayloadCode: fxPart, Stocked: true},
		protocol.NodeBinsRow{Node: fxPressB, Occupied: true, BinID: fxBin + 1, BinLabel: "SYN-B2", BinTypeCode: "SYN-BIN"})
}

// countAt sets the station's count of the bin at node.
func (h *relHarness) countAt(nodeID int64, parts int) {
	h.t.Helper()
	_, err := h.db.DB.Exec(`UPDATE process_node_runtime_states SET remaining_uop_cached=? WHERE process_node_id=?`, parts, nodeID)
	testutil.MustNoErr(h.t, err, "the station's count")
}

// startPairOver starts a changeover, confirmed, of h's Sequential pair onto the
// next part, both sides claimed.
func (h *relHarness) startPairOver() *processes.Changeover {
	h.t.Helper()
	co, err := h.pairOver()
	testutil.MustNoErr(h.t, err, "START, confirmed")
	return co
}

// pairOver is startPairOver with START's own answer.
func (h *relHarness) pairOver() (*processes.Changeover, error) {
	h.t.Helper()
	toID, err := h.db.CreateStyle("SYN-NEXT", "", h.processID)
	testutil.MustNoErr(h.t, err, "the next style")
	for own, partner := range map[string]string{fxPress: fxPressB, fxPressB: fxPress} {
		in := pairSpec{mode: protocol.SwapModeSequential, role: protocol.ClaimRoleProduce}.claimInput(toID, fxPartNext)
		in.CoreNodeName, in.PairedCoreNode = own, partner
		_, err = h.db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
		testutil.MustNoErr(h.t, err, "its claim at "+own)
	}
	return h.eng.StartChangeover(h.processID, toID, "test", "", true)
}

// TestSequentialChangeover_ASideIsLeftOutOnlyHoldingAnEmpty: START on a
// produce Sequential pair, whatever a RELEASE and its robot did there first.
// What stands at a side is read when the orders are made: a side holding an
// empty the new part may ride gets no order and is finished, and one holding
// parts, or no bin, gets its order whichever side the line pulls from. Once the
// ordered sides have their bins the cutover's gate opens, nothing skipped.
//
// Scar: in a simulation a RELEASE of the old robot moved the line to the other
// side, and the side it left, still holding the old style's bin, was read as the
// parked one: nobody ordered for it, and the page offered Skip alone.
func TestSequentialChangeover_ASideIsLeftOutOnlyHoldingAnEmpty(t *testing.T) {
	t.Parallel()
	releases := func(h *relHarness) {
		testutil.MustNoErr(h.t, h.eng.ReleaseOrderWithLineside(h.leg("removal"), ReleaseDisposition{CalledBy: "test"}), "RELEASE at the front")
	}
	lifts := func(h *relHarness) { h.pickedUp("removal"); h.coreConfirms("removal") }
	// backfillEnds is Core ending the steady state's backfill to the front, which
	// the RELEASE before START made.
	backfillEnds := func(h *relHarness) {
		live, err := h.db.ListActiveOrders()
		testutil.MustNoErr(h.t, err, "the live orders")
		for i := range live {
			if live[i].DeliveryNode == fxPress && live[i].PayloadCode != fxPartNext {
				h.addLeg("backfill", live[i].ID)
				h.coreEnds("backfill")
				return
			}
		}
		h.t.Fatal("fixture: the RELEASE made no backfill")
	}
	for _, c := range []struct {
		name          string
		before, after func(h *relHarness) // before START, and between START and its orders
		backOrdered   bool
	}{
		{"the old robot is ended", nil, func(h *relHarness) { h.coreEnds("removal") }, false},
		{"RELEASE, then START", func(h *relHarness) { releases(h); lifts(h) }, backfillEnds, false},
		{"RELEASE, then START, parts made into the back since",
			func(h *relHarness) { releases(h); lifts(h) },
			func(h *relHarness) { h.countAt(h.partnerID, 5); backfillEnds(h) }, true},
		{"a RELEASE whose robot failed, then START", func(h *relHarness) {
			releases(h)
			o := h.order("removal")
			testutil.MustNoErr(h.t, h.eng.orderMgr.TransitionOrder(o.ID, protocol.StatusFailed, "no robot could take it"), "fail it")
		}, backfillEnds, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			h.sequentialAB(protocol.ClaimRoleProduce, true)
			h.emptyOnBack()
			h.coreStagesAt("removal", 0)
			if c.before != nil {
				c.before(h)
			}
			coreFor(t, h.eng).orders = pickNothing
			co := h.startPairOver()
			c.after(h)
			back, err := h.db.GetChangeoverNodeTaskByNode(co.ID, h.partnerID)
			testutil.MustNoErr(t, err, "the back's task")
			front := h.positionTask(co)
			switch {
			case c.backOrdered && back.NextMaterialOrderID == nil && front.NextMaterialOrderID == nil,
				!c.backOrdered && (back.State != domain.NodeTaskUnchanged || back.NextMaterialOrderID != nil):
				t.Errorf("the back reads %s; want it ordered: %v", taskReads(back), c.backOrdered)
			case !c.backOrdered && front.NextMaterialOrderID == nil:
				t.Errorf("the front reads %s; want it ordered", taskReads(front))
			}
			// Each side's order is delivered in turn: a pulling side's is made
			// at its partner's delivery.
			for range 2 {
				for _, id := range []int64{h.nodeID, h.partnerID} {
					tk, err := h.db.GetChangeoverNodeTaskByNode(co.ID, id)
					testutil.MustNoErr(t, err, "the side's task")
					if tk.NextMaterialOrderID == nil {
						continue
					}
					if o, err := h.db.GetOrder(*tk.NextMaterialOrderID); err == nil && !orders.IsTerminal(o.Status) {
						driveTo(t, h.eng, o.ID, id, orders.StatusDelivered)
						testutil.MustNoErr(t, h.eng.orderMgr.TransitionOrder(o.ID, protocol.StatusConfirmed, "test"), "confirm it")
					}
				}
			}
			if ok, blockers, err := h.eng.canCompleteChangeover(co.ID); err != nil || !ok {
				t.Errorf("both sides holding what the new style wants, the cutover waits on %v (%v)", blockers, err)
			}
		})
	}
}
