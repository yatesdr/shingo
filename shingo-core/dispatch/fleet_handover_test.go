//go:build docker

package dispatch

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// TestHandover_CASLoserNeverCallsTheFleet pins that of two callers resolving to
// one order, the one that loses the ask CAS never calls the fleet: exactly one
// create, ever. The assertion is on the fleet backend, not the order row, since
// "one of them returned an error" would also pass if both created and the loser
// cancelled its own vendor order, a robot spent and then chased.
//
// MUTATION: drop the ask CAS's guard (orders.TakeAskTx matching on its id
// alone, without its status and no-ask-open conditions) and the loser takes the
// ask again and creates: this fails with two creates.
func TestHandover_CASLoserNeverCallsTheFleet(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	o := &orders.Order{
		EdgeUUID: "HANDOVER-race", StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: StatusQueued, Quantity: 1,
		SourceNode: sd.StorageNode.Name, DeliveryNode: sd.LineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create order")

	// TWO CALLERS, ONE ORDER — modelled the way two racing callers actually
	// differ: each holds its OWN snapshot of the row, both reading `queued`.
	// This is exactly what GetOrder gives two goroutines that loaded before
	// either wrote, without depending on them interleaving.
	first, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "load snapshot one")
	second, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "load snapshot two")

	src, err := db.GetNodeByDotName(sd.StorageNode.Name)
	testutil.MustNoErr(t, err, "resolve source")
	dst, err := db.GetNodeByDotName(sd.LineNode.Name)
	testutil.MustNoErr(t, err, "resolve dest")

	if _, err := d.dispatchToFleetCore(first, src, dst, Hand{}); err != nil {
		t.Fatalf("first caller should have won: %v", err)
	}
	if _, err := d.dispatchToFleetCore(second, src, dst, Hand{}); err == nil {
		t.Fatal("second caller was not refused — both callers claimed one order")
	}

	if n := len(backend.CreateRequests()); n != 1 {
		t.Fatalf("fleet saw %d creates for one order, want exactly 1. The losing caller reached the "+
			"fleet before discovering it lost — that is a robot committed and then chased", n)
	}
	// And it did not have to be cancelled, because it was never created.
	if n := len(backend.CancelRequests()); n != 0 {
		t.Errorf("fleet saw %d cancels, want 0 — the loser should never have created anything to cancel", n)
	}
}

// TestHandover_UnclaimableOrderNeverReachesTheFleet pins the abort semantics: the
// claim can fail by a lost race, an illegal transition or a database error, and
// for all three the rule is no claim, no fleet order. This covers the illegal
// transition, an order whose status does not lead to `dispatched`; tolerating a
// failed claim and carrying on would create a robot job for an order never claimed.
func TestHandover_UnclaimableOrderNeverReachesTheFleet(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	// `delivered` does not transition to `dispatched`: an illegal edge, not a
	// concurrent one.
	o := &orders.Order{
		EdgeUUID: "HANDOVER-unclaimable", StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: protocol.StatusDelivered, Quantity: 1,
		SourceNode: sd.StorageNode.Name, DeliveryNode: sd.LineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create order")

	src, err := db.GetNodeByDotName(sd.StorageNode.Name)
	testutil.MustNoErr(t, err, "resolve source")
	dst, err := db.GetNodeByDotName(sd.LineNode.Name)
	testutil.MustNoErr(t, err, "resolve dest")

	if _, err := d.dispatchToFleetCore(o, src, dst, Hand{}); err == nil {
		t.Fatal("an order that cannot be claimed must not report a successful dispatch")
	}
	if n := len(backend.CreateRequests()); n != 0 {
		t.Fatalf("fleet saw %d creates for an order that was never claimed, want 0 — a claim that "+
			"does not land must not commit a robot", n)
	}
}

// TestHandover_CreateFailureClosesTheAskAndLeavesTheOrderWhereItRests pins that
// when the ask's CAS wins and the fleet refuses, the order stays in the status it
// rests in (`dispatched` is the fleet's yes, and there was none): the handover
// closes the ask and demotes the hand in one transaction and returns the refusal
// as AskClosed, and the caller disposes of the order. Nothing names a fleet job.
func TestHandover_CreateFailureClosesTheAskAndLeavesTheOrderWhereItRests(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	backend := testdb.NewFailingBackend()
	d, _ := newTestDispatcher(t, db, backend)

	o := &orders.Order{
		EdgeUUID: "HANDOVER-createfail", StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: StatusQueued, Quantity: 1,
		SourceNode: sd.StorageNode.Name, DeliveryNode: sd.LineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create order")

	src, err := db.GetNodeByDotName(sd.StorageNode.Name)
	testutil.MustNoErr(t, err, "resolve source")
	dst, err := db.GetNodeByDotName(sd.LineNode.Name)
	testutil.MustNoErr(t, err, "resolve dest")

	_, err = d.dispatchToFleetCore(o, src, dst, Hand{})
	if err == nil {
		t.Fatal("a refusing fleet must surface an error")
	}
	if !askClosed(err) {
		t.Errorf("err = %v (%T), want AskClosed: the handover closes the ask and demotes the hand itself", err, err)
	}

	after, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload order")
	if after.Status != StatusQueued || after.AskedVendorOrderID != "" || o.AskedVendorOrderID != "" {
		t.Errorf("status %s, ask %q (in hand %q); want queued, as it rested, with the ask closed",
			after.Status, after.AskedVendorOrderID, o.AskedVendorOrderID)
	}
	if after.VendorOrderID != "" {
		t.Errorf("vendor_order_id = %q, want empty — nothing was created, so nothing may claim the "+
			"row names a fleet job (an id here would make the order look tracked and gate-staged)",
			after.VendorOrderID)
	}
}

// TestHandover_IDWriteFailureCancelsTheFleetOrder pins the orphan guard: the
// fleet accepted the job and the yes write (`dispatched` with the vendor id)
// failed, so nothing can track it (loadActiveOrders selects on a non-empty
// vendor_order_id), re-track it after a restart or cancel it later; it is
// cancelled here while the id is in hand. The failure is injected by renaming the
// column the yes write targets, so the create genuinely succeeds.
//
// Scar: the end-of-test sweep probe once named three orders columns while the
// armor sweep read two more, so this test's rename of vendor_order_id passed
// the probe and failed inside the sweep on "column does not exist", a finding
// about the test's own breakage; the probe reads vendor_order_id for it.
func TestHandover_IDWriteFailureCancelsTheFleetOrder(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	o := &orders.Order{
		EdgeUUID: "HANDOVER-idfail", StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: StatusQueued, Quantity: 1,
		SourceNode: sd.StorageNode.Name, DeliveryNode: sd.LineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create order")

	src, err := db.GetNodeByDotName(sd.StorageNode.Name)
	testutil.MustNoErr(t, err, "resolve source")
	dst, err := db.GetNodeByDotName(sd.LineNode.Name)
	testutil.MustNoErr(t, err, "resolve dest")

	// Break ONLY the yes write. The ask's CAS before it and the create both
	// still succeed, which is what makes this the right window.
	backend.SetOnCreate(func() {
		if _, err := db.DB.Exec(`ALTER TABLE orders RENAME COLUMN vendor_order_id TO vendor_order_id_x`); err != nil {
			t.Errorf("break vendor id write: %v", err)
		}
	})

	if _, err := d.dispatchToFleetCore(o, src, dst, Hand{}); err == nil {
		t.Fatal("a failed vendor-id write must surface an error")
	}

	if len(backend.CreateRequests()) != 1 {
		t.Fatalf("expected exactly one create, got %d (fixture broken)", len(backend.CreateRequests()))
	}
	cancels := backend.CancelRequests()
	if len(cancels) != 1 {
		t.Fatalf("fleet saw %d cancels, want 1 — a job Core cannot name must be cancelled while its "+
			"id is still in hand; after this returns, nothing can find it again", len(cancels))
	}
	if cancels[0] != backend.CreateRequests()[0].OrderID {
		t.Errorf("cancelled %q, want the order just created (%q)", cancels[0], backend.CreateRequests()[0].OrderID)
	}
}

// TestHandover_ACancelReadBeforeTheYesStopsTheFleetJob pins that an order that
// ends naming a fleet job has had a stop sent for it. The cancel door and a
// dispatcher each read the order while it rests `queued` with no job; the hand
// commits, the fleet creates and the yes writes the vendor id; then the cancel
// goes on from its copy through CancelOrderWithCascade, the door HandleOrderCancel
// and engine.CancelOrder share. No lock stands between a door's read and that
// call, so the ending must read the row's job back (LifecycleService.transition).
//
// Scar: the integration scenario TestScenario_KeepStagedRecovery_AfterCancelledChangeover
// failed in 3 of 8 CI runs with leg 1's vendor order CREATED, want STOPPED: the
// cancel decided the stop from its copy, which named no job, and its CAS on
// "still live" passed a `dispatched` row.
func TestHandover_ACancelReadBeforeTheYesStopsTheFleetJob(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	o := &orders.Order{
		EdgeUUID: "HANDOVER-cancel-before-yes", StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: StatusQueued, Quantity: 1,
		SourceNode: sd.StorageNode.Name, DeliveryNode: sd.LineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create order")

	// The cancel door's read (HandleOrderCancel's first statement), then the
	// dispatcher's: each sees `queued` and no fleet job.
	env := &protocol.Envelope{Src: protocol.Address{Role: protocol.RoleEdge, Station: "line-1"}}
	cancelCopy, ok := d.getOwnedOrder(env, o.EdgeUUID)
	if !ok {
		t.Fatal("the cancel door could not read the order (fixture broken)")
	}
	hand, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "load the dispatcher's copy")

	src, err := db.GetNodeByDotName(sd.StorageNode.Name)
	testutil.MustNoErr(t, err, "resolve source")
	dst, err := db.GetNodeByDotName(sd.LineNode.Name)
	testutil.MustNoErr(t, err, "resolve dest")

	// The hand, the create and the yes.
	if _, err := d.dispatchToFleetCore(hand, src, dst, Hand{}); err != nil {
		t.Fatalf("the dispatcher should have handed the order to the fleet: %v", err)
	}
	if len(backend.CreateRequests()) != 1 {
		t.Fatalf("expected exactly one create, got %d (fixture broken)", len(backend.CreateRequests()))
	}
	job := backend.CreateRequests()[0].OrderID

	// The rest of HandleOrderCancel, from the copy it read before the yes.
	d.CancelOrderWithCascade(cancelCopy, "line-1", "aborted by operator",
		CancelCause{Code: protocol.TermOperatorCancelled})

	after, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload order")
	if after.Status != StatusCancelled || after.VendorOrderID != job {
		t.Fatalf("the row reads %s naming fleet job %q, want cancelled naming %q: this pin is about an "+
			"ending that lands on a row the yes has named (fixture broken)", after.Status, after.VendorOrderID, job)
	}
	for _, stopped := range backend.CancelRequests() {
		if stopped == job {
			return
		}
	}
	t.Errorf("order %d ended cancelled naming fleet job %s, and no stop was sent to the fleet for it "+
		"(stops sent: %v). The job is live at the fleet under an order Core has ended: the cancel must "+
		"stop the job its ending finds on the row, not only the one its caller's copy named",
		o.ID, job, backend.CancelRequests())
}

// TestHandover_ACancelQueuedBehindTheYesStopsTheFleetJob pins the rule above with
// both doors live: HandleOrderCancel does its own read, a dispatcher its own
// handover. A transaction of the test's takes the order's row inside the create,
// so the yes and then the cancel's ending queue behind it; the door's read does
// not wait and sees `queued`, no job. A fix that reads the order once more before
// deciding stays red here, since every read before the ending predates the yes:
// only the ending itself, or a read after it, can learn of the job.
func TestHandover_ACancelQueuedBehindTheYesStopsTheFleetJob(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	o := &orders.Order{
		EdgeUUID: "HANDOVER-cancel-behind-yes", StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: StatusQueued, Quantity: 1,
		SourceNode: sd.StorageNode.Name, DeliveryNode: sd.LineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create order")
	hand, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "load the dispatcher's copy")
	src, err := db.GetNodeByDotName(sd.StorageNode.Name)
	testutil.MustNoErr(t, err, "resolve source")
	dst, err := db.GetNodeByDotName(sd.LineNode.Name)
	testutil.MustNoErr(t, err, "resolve dest")

	env := &protocol.Envelope{Src: protocol.Address{Role: protocol.RoleEdge, Station: "line-1"}}
	queued := make(chan error, 1)
	cancelDone := make(chan struct{})
	backend.SetOnCreate(func() {
		// Inside the create: the hand has committed and the yes is next.
		hold, err := db.DB.Begin()
		if err == nil {
			_, err = hold.Exec(`SELECT 1 FROM orders WHERE id=$1 FOR UPDATE`, o.ID)
		}
		if err != nil {
			queued <- fmt.Errorf("take the order's row: %w", err)
			return
		}
		go func() {
			err := lockWaiters(db, 1) // the yes waits for the row
			if err == nil {
				go func() {
					d.HandleOrderCancel(env, &protocol.OrderCancel{OrderUUID: o.EdgeUUID, Reason: "aborted by operator"})
					close(cancelDone)
				}()
				err = lockWaiters(db, 2) // the cancel has read the order, and its ending waits behind the yes
			}
			if cerr := hold.Commit(); err == nil {
				err = cerr
			}
			queued <- err
		}()
	})

	if _, err := d.dispatchToFleetCore(hand, src, dst, Hand{}); err != nil {
		t.Fatalf("the dispatcher should have handed the order to the fleet: %v", err)
	}
	testutil.MustNoErr(t, <-queued, "queue the yes and the cancel's ending behind the held row")
	select {
	case <-cancelDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the cancel door never returned (fixture broken)")
	}
	if len(backend.CreateRequests()) != 1 {
		t.Fatalf("expected exactly one create, got %d (fixture broken)", len(backend.CreateRequests()))
	}
	job := backend.CreateRequests()[0].OrderID

	after, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload order")
	if after.Status != StatusCancelled || after.VendorOrderID != job {
		t.Fatalf("the row reads %s naming fleet job %q, want cancelled naming %q: the yes did not land "+
			"ahead of the ending (fixture broken)", after.Status, after.VendorOrderID, job)
	}
	for _, stopped := range backend.CancelRequests() {
		if stopped == job {
			return
		}
	}
	t.Errorf("order %d ended cancelled naming fleet job %s, and no stop was sent to the fleet for it "+
		"(stops sent: %v). HandleOrderCancel read the order before the yes and ended it after: the "+
		"cancel must stop the job its ending finds on the row", o.ID, job, backend.CancelRequests())
}

// lockWaiters returns once n of db's sessions wait on a lock, the fact each
// step of the held-row pins here waits for, or an error after 10 s.
func lockWaiters(db *store.DB, n int) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		var got int
		if err := db.DB.QueryRow(`SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&got); err != nil {
			return err
		}
		if got == n {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d session(s) wait on a lock, want %d", got, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestHandover_ACancelEndingBeforeTheYesStopsTheFleetJob pins the mirror order:
// the cancel door reads and ends the order while the fleet is creating the job,
// so its ending lands before the yes. The yes finds no row, and handoverToFleet's
// arm for an order that ended during its create (3b) stops the job and closes the
// ask; the ending's row names no job, so the stop is that arm's.
func TestHandover_ACancelEndingBeforeTheYesStopsTheFleetJob(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	o := &orders.Order{
		EdgeUUID: "HANDOVER-cancel-ends-before-yes", StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: StatusQueued, Quantity: 1,
		SourceNode: sd.StorageNode.Name, DeliveryNode: sd.LineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create order")
	hand, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "load the dispatcher's copy")
	src, err := db.GetNodeByDotName(sd.StorageNode.Name)
	testutil.MustNoErr(t, err, "resolve source")
	dst, err := db.GetNodeByDotName(sd.LineNode.Name)
	testutil.MustNoErr(t, err, "resolve dest")

	// Inside the create: the hand has committed, the fleet holds the job and the
	// yes is next. The whole cancel door runs here: its read (`queued`, the ask
	// open, no fleet job) and its ending.
	env := &protocol.Envelope{Src: protocol.Address{Role: protocol.RoleEdge, Station: "line-1"}}
	backend.SetOnCreate(func() {
		d.HandleOrderCancel(env, &protocol.OrderCancel{OrderUUID: o.EdgeUUID, Reason: "aborted by operator"})
	})

	if _, err := d.dispatchToFleetCore(hand, src, dst, Hand{}); err == nil {
		t.Fatal("the handover answered a yes for an order the cancel ended during its create")
	}
	if len(backend.CreateRequests()) != 1 {
		t.Fatalf("expected exactly one create, got %d (fixture broken)", len(backend.CreateRequests()))
	}
	job := backend.CreateRequests()[0].OrderID

	after, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload order")
	if after.Status != StatusCancelled {
		t.Fatalf("the row reads %s, want cancelled: the cancel's ending did not land during the create "+
			"(fixture broken)", after.Status)
	}
	if !slices.Contains(backend.CancelRequests(), job) {
		t.Errorf("order %d ended cancelled while the fleet created job %s, and no stop was sent for it "+
			"(stops sent: %v): the job is live at the fleet under an order Core has ended",
			o.ID, job, backend.CancelRequests())
	}
	if after.VendorOrderID != "" || after.AskedVendorOrderID != "" {
		t.Errorf("the ended row names job %q and ask %q, want neither: the yes must not land on an ended "+
			"order, and the ask closes once the fleet has taken the stop", after.VendorOrderID, after.AskedVendorOrderID)
	}
}

// TestHandover_AParentCancelListedBeforeTheYesStopsTheLegsJob pins the same rule
// for the parent-cancel cascade (cancelCompoundChildren), which lists a compound's
// legs once and ends them one by one: a leg whose yes lands after the list was
// read has its job stopped too. Inside the leg's create a transaction of the
// test's takes its row; the parent's cancel, through CancelOrderWithCascade, ends
// the parent, lists the legs (this one `queued`, ask open, no job) and its ending
// of the leg waits behind the yes, then lands on a `dispatched` row.
func TestHandover_AParentCancelListedBeforeTheYesStopsTheLegsJob(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	parent := &orders.Order{
		EdgeUUID: "HANDOVER-cascade-parent", StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: StatusReshuffling, Quantity: 1,
		PayloadCode: sd.Payload.Code, DeliveryNode: sd.LineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create the compound parent")
	leg := &orders.Order{
		EdgeUUID: "HANDOVER-cascade-leg", StationUID: "line-1",
		OrderType: OrderTypeMove, Status: StatusQueued, Quantity: 1,
		ParentOrderID: &parent.ID, Sequence: 1,
		SourceNode: sd.StorageNode.Name, DeliveryNode: sd.LineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(leg), "create the leg")
	hand, err := db.GetOrder(leg.ID)
	testutil.MustNoErr(t, err, "load the dispatcher's copy of the leg")
	src, err := db.GetNodeByDotName(sd.StorageNode.Name)
	testutil.MustNoErr(t, err, "resolve source")
	dst, err := db.GetNodeByDotName(sd.LineNode.Name)
	testutil.MustNoErr(t, err, "resolve dest")

	queued := make(chan error, 1)
	cascaded := make(chan error, 1)
	backend.SetOnCreate(func() {
		// Inside the leg's create: the hand has committed and the yes is next.
		hold, err := db.DB.Begin()
		if err != nil {
			queued <- fmt.Errorf("begin the hold: %w", err)
			return
		}
		if _, err := hold.Exec(`SELECT 1 FROM orders WHERE id=$1 FOR UPDATE`, leg.ID); err != nil {
			queued <- errors.Join(fmt.Errorf("take the leg's row: %w", err), hold.Rollback())
			return
		}
		go func() {
			err := lockWaiters(db, 1) // the yes waits for the leg's row
			if err == nil {
				go func() {
					p, perr := db.GetOrder(parent.ID) // the door's read of the parent
					if perr == nil {
						d.CancelOrderWithCascade(p, "line-1", "aborted by operator",
							CancelCause{Code: protocol.TermOperatorCancelled})
					}
					cascaded <- perr
				}()
				err = lockWaiters(db, 2) // the cascade has listed the legs, and its ending of this one waits behind the yes
			}
			if cerr := hold.Commit(); err == nil {
				err = cerr
			}
			queued <- err
		}()
	})

	if _, err := d.dispatchToFleetCore(hand, src, dst, Hand{}); err != nil {
		t.Fatalf("the dispatcher should have handed the leg to the fleet: %v", err)
	}
	testutil.MustNoErr(t, <-queued, "queue the yes and the cascade's ending of the leg behind the held row")
	select {
	case err := <-cascaded:
		testutil.MustNoErr(t, err, "the cancel door's read of the parent")
	case <-time.After(10 * time.Second):
		t.Fatal("the parent's cancel never returned (fixture broken)")
	}
	if len(backend.CreateRequests()) != 1 {
		t.Fatalf("expected exactly one create, got %d (fixture broken)", len(backend.CreateRequests()))
	}
	job := backend.CreateRequests()[0].OrderID

	gotParent, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "reload the parent")
	after, err := db.GetOrder(leg.ID)
	testutil.MustNoErr(t, err, "reload the leg")
	if gotParent.Status != StatusCancelled || after.Status != StatusCancelled || after.VendorOrderID != job {
		t.Fatalf("the parent reads %s and the leg %s naming fleet job %q, want both cancelled and the leg "+
			"naming %q: the yes did not land ahead of the cascade's ending of the leg (fixture broken)",
			gotParent.Status, after.Status, after.VendorOrderID, job)
	}
	if slices.Contains(backend.CancelRequests(), job) {
		return
	}
	t.Errorf("leg %d ended cancelled naming fleet job %s, and no stop was sent to the fleet for it "+
		"(stops sent: %v). The parent's cancel listed its legs before the yes and ended this one after: "+
		"the cascade must stop the job its ending finds on the row", leg.ID, job, backend.CancelRequests())
}

// TestHandover_RequestShapesUnchanged pins that the shared handover leaves the
// requests distinct: a sealed two-block transport, a Complete:false plan split at
// a wait, and a Complete:false unsealed waybill ending at a gate point are
// different jobs. It asserts the plain path still ships its shape for a plan that
// enters no lane (one that does is spliced and gated, since every lane carries a
// mark).
func TestHandover_RequestShapesUnchanged(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	o := &orders.Order{
		EdgeUUID: "HANDOVER-shape", StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: StatusQueued, Quantity: 1,
		SourceNode: sd.StorageNode.Name, DeliveryNode: sd.LineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create order")

	src, err := db.GetNodeByDotName(sd.StorageNode.Name)
	testutil.MustNoErr(t, err, "resolve source")
	dst, err := db.GetNodeByDotName(sd.LineNode.Name)
	testutil.MustNoErr(t, err, "resolve dest")

	if _, err := d.dispatchToFleetCore(o, src, dst, Hand{}); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	reqs := backend.CreateRequests()
	if len(reqs) != 1 {
		t.Fatalf("got %d creates, want 1", len(reqs))
	}
	req := reqs[0]
	if !req.Complete {
		t.Error("plain transport must ship SEALED (Complete:true) — the unsealed shape belongs to the " +
			"gated valves and to complex staging, not here")
	}
	if len(req.Blocks) != 2 {
		t.Errorf("plain transport blocks = %d, want 2 (pickup, dropoff)", len(req.Blocks))
	}
	if req.ExternalID != o.EdgeUUID {
		t.Errorf("ExternalID = %q, want the edge uuid %q", req.ExternalID, o.EdgeUUID)
	}
	if req.OrderID == "" {
		t.Error("OrderID must be the Core-minted vendor id")
	}
}
