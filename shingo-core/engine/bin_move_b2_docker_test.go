//go:build docker

package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch/plan"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// The bin move through planner, builder and acquiring: where it is born, the
// rungs its history takes, and which station hears of it.

// historyStatuses is an order's history as its statuses, oldest first.
func historyStatuses(t *testing.T, db *store.DB, orderID int64) []protocol.Status {
	t.Helper()
	rows, err := db.ListOrderHistory(orderID)
	testutil.MustNoErr(t, err, "list history")
	out := make([]protocol.Status, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Status)
	}
	return out
}

// outboxTo counts the messages queued for a station.
func outboxTo(t *testing.T, db *store.DB, station string) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COUNT(*) FROM outbox WHERE dst_station=$1`, station).Scan(&n),
		"count outbox rows")
	return n
}

// TestBinMove_ToAGroupWithRoomDispatches pins that a move to a node group is
// born at the child the planner chose and dispatched there, not at the group's
// synthetic node.
func TestBinMove_ToAGroupWithRoomDispatches(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "NGRP type")
	grp := &nodes.Node{Name: "B2P-GRP", NodeTypeID: &grpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")
	slot := &nodes.Node{Name: "B2P-SLOT-1", ParentID: &grp.ID, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(slot), "create slot")

	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.LineNode.ID, "B2P-BIN")
	res, err := eng.CreateBinMove(BinMoveRequest{
		Selection: BinSelectionByLabel, BinLabel: bin.Label, DestNodeName: grp.Name, StationID: "test",
	})
	testutil.MustNoErr(t, err, "move a bin to a group with room")
	if res.Queued || res.VendorOrderID == "" || res.ToNode != slot.Name {
		t.Fatalf("result %+v, want dispatched to %s", res, slot.Name)
	}
	o, err := db.GetOrder(res.OrderID)
	testutil.MustNoErr(t, err, "reload the move")
	if o.DeliveryNode != slot.Name || o.Status != protocol.StatusDispatched {
		t.Errorf("move is %s to %s, want dispatched to %s", o.Status, o.DeliveryNode, slot.Name)
	}
}

// TestGroupNotInUse_OrdersToItsSlotsStillRun: a group switched off still
// takes the orders aimed at its slots, as it does switched on. A store (a
// move from the line) naming a slot, a retrieve naming a slot as its source,
// and a person's Request Move to a slot are each dispatched there: the slot's
// own switch is read, never its group's.
func TestGroupNotInUse_OrdersToItsSlotsStillRun(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		inUse bool
	}{{"in use", true}, {"not in use", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			sd := testdb.SetupStandardData(t, db)
			eng := newTestEngine(t, db, testdb.NewTrackingBackend())
			grpType, err := db.GetNodeTypeByCode("NGRP")
			testutil.MustNoErr(t, err, "NGRP type")
			grp := &nodes.Node{Name: "OFF-GRP", NodeTypeID: &grpType.ID, Enabled: c.inUse, IsSynthetic: true}
			testutil.MustNoErr(t, db.CreateNode(grp), "create group")
			node := func(name string, parent *int64) *nodes.Node {
				n := &nodes.Node{Name: name, ParentID: parent, Enabled: true}
				testutil.MustNoErr(t, db.CreateNode(n), "create "+name)
				return n
			}
			into, from, asked := node("OFF-S1", &grp.ID), node("OFF-S2", &grp.ID), node("OFF-S3", &grp.ID)
			line2, away := node("OFF-LINE2", nil), node("OFF-AWAY", nil)
			testdb.CreateBinAtNode(t, db, sd.Payload.Code, from.ID, "OFF-STOCK")
			testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.LineNode.ID, "OFF-STORED")
			moved := testdb.CreateBinAtNode(t, db, sd.Payload.Code, away.ID, "OFF-MOVED")

			eng.Dispatcher().HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: "off-store",
				OrderType: protocol.OrderTypeMove, PayloadCode: sd.Payload.Code, Quantity: 1,
				SourceNode: sd.LineNode.Name, DeliveryNode: into.Name})
			if o := testdb.RequireOrderStatus(t, db, "off-store", protocol.StatusDispatched); o.DeliveryNode != into.Name {
				t.Errorf("the store went to %s, want %s", o.DeliveryNode, into.Name)
			}
			eng.Dispatcher().HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: "off-retrieve",
				OrderType: protocol.OrderTypeRetrieve, PayloadCode: sd.Payload.Code, Quantity: 1,
				SourceNode: from.Name, DeliveryNode: line2.Name})
			if o := testdb.RequireOrderStatus(t, db, "off-retrieve", protocol.StatusDispatched); o.SourceNode != from.Name {
				t.Errorf("the retrieve came from %s, want %s", o.SourceNode, from.Name)
			}
			res, err := eng.CreateBinMove(BinMoveRequest{Selection: BinSelectionByLabel, BinLabel: moved.Label,
				DestNodeName: asked.Name, StationID: "test"})
			testutil.MustNoErr(t, err, "Request Move to a slot")
			if res.Queued || res.VendorOrderID == "" || res.ToNode != asked.Name {
				t.Errorf("Request Move: %+v, want dispatched to %s", res, asked.Name)
			}
		})
	}
}

// TestBinMove_AGroupNotInUseIsRefusedInItsScreensWords: Request Move naming a
// group switched off is refused in the words of its switch, In use; a node
// that is no group keeps the word of the node form's switch, Enabled.
func TestBinMove_AGroupNotInUseIsRefusedInItsScreensWords(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "NGRP type")
	grp := &nodes.Node{Name: "OFF-WORDS-GRP", NodeTypeID: &grpType.ID, Enabled: false, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")
	testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: "OFF-WORDS-SLOT", ParentID: &grp.ID, Enabled: true}), "a slot")
	plain := &nodes.Node{Name: "OFF-WORDS-NODE", Enabled: false}
	testutil.MustNoErr(t, db.CreateNode(plain), "a node switched off")
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.LineNode.ID, "OFF-WORDS-BIN")

	for dest, says := range map[string]string{
		grp.Name:   "OFF-WORDS-GRP is not in use, so nothing can be moved there",
		plain.Name: "OFF-WORDS-NODE is disabled, so nothing can be moved there",
	} {
		_, err := eng.CreateBinMove(BinMoveRequest{Selection: BinSelectionByLabel, BinLabel: bin.Label,
			DestNodeName: dest, StationID: "test"})
		if err == nil || err.Error() != says {
			t.Errorf("move to %s: %v, want %q", dest, err, says)
		}
	}
}

// TestBinMove_GoesFromPendingStraightToDispatched: a move no station knows goes
// pending -> dispatched, so its history says it was born and dispatched, and
// never that it waited.
func TestBinMove_GoesFromPendingStraightToDispatched(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, lineNode, _ := testdb.SetupTestData(t, db)
	createTestBinAtNode(t, db, "PART-A", storageNode.ID, "B2-EDGE")
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	res, err := eng.CreateBinMove(BinMoveRequest{Selection: BinSelectionAuto,
		SourceNodeID: storageNode.ID, DestNodeID: lineNode.ID, StationID: "b2-edge"})
	testutil.MustNoErr(t, err, "move")
	got := historyStatuses(t, db, res.OrderID)
	want := []protocol.Status{protocol.StatusPending, protocol.StatusDispatched}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("history %v, want %v: a move that did not wait has no queued or sourcing row", got, want)
	}
}

// TestBinMove_ACoreBornMoveSendsItsStationNothing: a person's bin move projects
// to nobody and its station did not send it, so its station has no row for it
// and is sent nothing about the order: no ack or waybill at dispatch, no notice
// when it is cancelled. Its pickup and
// delivery are TestBinMove_ProjectionDecidesWhoHearsTheDelivery's.
func TestBinMove_ACoreBornMoveSendsItsStationNothing(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, lineNode, _ := testdb.SetupTestData(t, db)
	createTestBinAtNode(t, db, "PART-A", storageNode.ID, "B2-QUIET")
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	res, err := eng.CreateBinMove(BinMoveRequest{Selection: BinSelectionAuto,
		SourceNodeID: storageNode.ID, DestNodeID: lineNode.ID, StationID: "b2-quiet"})
	testutil.MustNoErr(t, err, "move")
	o, err := db.GetOrder(res.OrderID)
	testutil.MustNoErr(t, err, "reload")
	if !o.StationUnaware || o.ProjectsToStationUID != "" {
		t.Fatalf("the bin move was born unaware=%t projecting to %q; Build writes every Core-born row unaware, and a person's move projects to nobody",
			o.StationUnaware, o.ProjectsToStationUID)
	}
	testutil.MustNoErr(t, eng.CancelOrder(res.OrderID, "test"), "cancel the move")
	if n := outboxTo(t, db, "b2-quiet"); n != 0 {
		t.Errorf("%d message(s) queued for the move's station, want 0: it has no row to apply them to", n)
	}
}

// moveThroughDelivery births a bin move, dispatches it, and drives the fleet's
// pickup block and its delivery through the engine's own handlers. It returns
// the order as delivered.
func moveThroughDelivery(t *testing.T, eng *Engine, db *store.DB, from, to *nodes.Node, station, projects string) *orders.Order {
	t.Helper()
	res, err := eng.CreateBinMove(BinMoveRequest{Selection: BinSelectionAuto,
		SourceNodeID: from.ID, DestNodeID: to.ID, StationID: station, Projects: projects})
	testutil.MustNoErr(t, err, "move")
	if res.Queued {
		t.Fatalf("the move parked (%s); this test needs it dispatched", res.QueueReason)
	}
	eng.handlePickupBlockCompleted(BlockCompletedEvent{OrderID: res.OrderID, BlockID: "b1",
		Location: from.Name, BinTask: "load"})
	// The fleet's FINISHED as the vendor-status arm takes it: the bins land
	// first, then the lifecycle marks the order delivered.
	o, err := db.GetOrder(res.OrderID)
	testutil.MustNoErr(t, err, "reload")
	eng.handleOrderDelivered(o)
	testutil.MustNoErr(t, eng.dispatcher.Lifecycle().MarkDelivered(o, "fleet", protocol.OrderUpdate{}), "mark delivered")
	bin, err := db.GetBin(*testdb.OnlyCart(t, o))
	testutil.MustNoErr(t, err, "reload the bin")
	if bin.NodeID == nil || *bin.NodeID != to.ID {
		t.Fatalf("the bin is not at %s after delivery; the handlers did not run the move", to.Name)
	}
	return o
}

// messagesAbout lists, as "station msg_type", every outbox row whose payload
// names the order's reference number.
func messagesAbout(t *testing.T, db *store.DB, o *orders.Order) []string {
	t.Helper()
	rows, err := db.DB.Query(`SELECT dst_station, msg_type FROM outbox
		WHERE position(convert_to($1, 'UTF8') in payload) > 0 ORDER BY id`, o.EdgeUUID)
	testutil.MustNoErr(t, err, "list messages")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var st, mt string
		testutil.MustNoErr(t, rows.Scan(&st, &mt), "scan message")
		out = append(out, st+" "+mt)
	}
	testutil.MustNoErr(t, rows.Err(), "messages")
	return out
}

// TestBinMove_ProjectionDecidesWhoHearsTheDelivery pins who hears a move's
// delivery, in both shapes. A move that projects to a station
// (a stage-2 pull, whose window's Edge binds the cart on arrival) sends that
// station its bin_picked_up and its order.delivered and nothing else; a Core-born
// move that projects to nobody sends no station anything, through dispatch,
// pickup and delivery.
func TestBinMove_ProjectionDecidesWhoHearsTheDelivery(t *testing.T) {
	t.Parallel()
	pickedUp := "data." + protocol.SubjectBinPickedUp

	t.Run("projects to its window's Edge", func(t *testing.T) {
		t.Parallel()
		db := testDB(t)
		storageNode, lineNode, _ := testdb.SetupTestData(t, db)
		createTestBinAtNode(t, db, "PART-A", storageNode.ID, "B2-WINDOW")
		eng := newTestEngine(t, db, testdb.NewTrackingBackend())

		o := moveThroughDelivery(t, eng, db, storageNode, lineNode, "b2-window", "b2-window")
		got := messagesAbout(t, db, o)
		want := []string{"b2-window " + pickedUp, "b2-window data." + protocol.SubjectBinLanded, "b2-window " + protocol.TypeOrderDelivered}
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
			t.Errorf("messages about the move %v, want exactly %v: no ack, no waybill, no status", got, want)
		}
	})

	t.Run("projects to nobody", func(t *testing.T) {
		t.Parallel()
		db := testDB(t)
		storageNode, lineNode, _ := testdb.SetupTestData(t, db)
		createTestBinAtNode(t, db, "PART-A", storageNode.ID, "B2-NOBODY")
		eng := newTestEngine(t, db, testdb.NewTrackingBackend())

		o := moveThroughDelivery(t, eng, db, storageNode, lineNode, "core-operator", "")
		if got := messagesAbout(t, db, o); len(got) != 0 {
			t.Errorf("messages about the move %v, want none: it projects to nobody", got)
		}
	})
}

// TestAcquire_AStationKnownOrderKeepsItsAckAndWalksPendingToDispatched: an
// order its station knows (every door but Build's so far) is acked and
// waybilled at dispatch, and walks pending -> dispatched with no sourcing step
// between (C1: the Edge mirror accepts the edge).
func TestAcquire_AStationKnownOrderKeepsItsAckAndWalksPendingToDispatched(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, lineNode, _ := testdb.SetupTestData(t, db)
	bin := createTestBinAtNode(t, db, "PART-A", storageNode.ID, "B2-KNOWN")
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	// Born and acquired under the scan lock, as a door does it (Scanner.Door). A
	// row inserted outside it is the started engine's to find, and its pass can
	// dispatch the order before AcquireOne reaches it: the test then fails on a
	// history it never made (C2a's source report, finding 5).
	var known *orders.Order
	var dispatched bool
	eng.fulfillment.Door(func() {
		known = testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.StationUID = "b2-known"
			o.OrderType = protocol.OrderTypeMove
			o.Status = protocol.StatusPending
			o.SourceNode = storageNode.Name
			o.DeliveryNode = lineNode.Name
			o.SourceIntent = "local"
			o.HoldFromBirth(bin.ID)
		})
		testdb.ReserveBin(t, db, known.ID, bin.ID)
		dispatched = eng.fulfillment.AcquireLocked(known.ID, nil)
	})

	if !dispatched {
		t.Fatalf("the known order did not dispatch; history %v", historyStatuses(t, db, known.ID))
	}
	got := historyStatuses(t, db, known.ID)
	if want := []protocol.Status{protocol.StatusPending, protocol.StatusDispatched}; !slices.Equal(got, want) {
		t.Errorf("history %v, want %v: a station-known order takes pending -> dispatched", got, want)
	}
	var acks int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COUNT(*) FROM outbox WHERE dst_station='b2-known'
		AND msg_type IN ('order.ack','order.waybill')`).Scan(&acks), "count acks")
	if acks != 2 {
		t.Errorf("%d ack/waybill message(s) for the known order's station, want 2", acks)
	}
}

// TestAcquireOne_TriesOneOrderAndNotTheWaitingSet: a door's acquire is one act
// on its own order. A waiting order a pass would
// re-ask is left exactly as it was.
func TestAcquireOne_TriesOneOrderAndNotTheWaitingSet(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, lineNode, _ := testdb.SetupTestData(t, db)
	createTestBinAtNode(t, db, "PART-A", storageNode.ID, "B2-ONE")
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())

	created := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.StationUID = "b2-waiting"
		o.PayloadCode = "NO-SUCH-PART"
		o.DeliveryNode = lineNode.Name
		o.SourceIntent = "full"
	})
	waiting, err := db.GetOrder(created.ID)
	testutil.MustNoErr(t, err, "read the waiting order as stored")
	res, err := eng.CreateBinMove(BinMoveRequest{Selection: BinSelectionAuto,
		SourceNodeID: storageNode.ID, DestNodeID: lineNode.ID, StationID: "b2-one"})
	testutil.MustNoErr(t, err, "move")
	if res.Queued {
		t.Fatalf("the move parked (%s); this test needs it dispatched", res.QueueReason)
	}
	after, err := db.GetOrder(waiting.ID)
	testutil.MustNoErr(t, err, "reload the waiting order")
	if after.QueueCause != "" || !after.UpdatedAt.Equal(waiting.UpdatedAt) {
		t.Errorf("the waiting order was re-asked (cause %q, updated %v -> %v): the move's acquire walked the waiting set",
			after.QueueCause, waiting.UpdatedAt, after.UpdatedAt)
	}
}

// TestBinMove_WaitsWhileCoreCatchesUp: a person's move asked for while Core still
// reads what waited for it sends no robot, and is answered as waiting; the pass
// that ends the wait sends it.
func TestBinMove_WaitsWhileCoreCatchesUp(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, lineNode, _ := testdb.SetupTestData(t, db)
	createTestBinAtNode(t, db, "PART-A", storageNode.ID, "B2-CATCH")
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())
	var catchingUp atomic.Bool
	catchingUp.Store(true)
	eng.fulfillment.Door(func() { eng.fulfillment.HoldWhile(catchingUp.Load) })

	res, err := eng.CreateBinMove(BinMoveRequest{Selection: BinSelectionAuto,
		SourceNodeID: storageNode.ID, DestNodeID: lineNode.ID, StationID: "b2-catch"})
	testutil.MustNoErr(t, err, "move")
	if !res.Queued || res.VendorOrderID != "" {
		t.Errorf("while Core catches up the move is answered queued=%t with robot order %q, want it waiting with none", res.Queued, res.VendorOrderID)
	}
	catchingUp.Store(false)
	eng.RunFulfillmentScan()
	o, err := db.GetOrder(res.OrderID)
	testutil.MustNoErr(t, err, "the move")
	if o.VendorOrderID == "" {
		t.Errorf("once Core had caught up the move is %s (%s) with no robot", o.Status, o.QueueCause)
	}
}

// TestBinMoveAsItStands_ConfirmedIsCarriedOut: the door re-reads the move after
// acquiring, and under load a fast robot has already delivered and confirmed it
// by then. That move was carried out and is answered as dispatched, with its
// job, not refused as a fault with an empty detail (the direct door's 500 on
// orders that confirmed). A move that ended any other way is still refused.
func TestBinMoveAsItStands_ConfirmedIsCarriedOut(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	eng := newUnstartedEngine(t, db, testdb.NewTrackingBackend())
	p := plan.Plan{
		Bin:  &bins.Bin{Label: "AIS-BIN"},
		Node: &nodes.Node{Name: "AIS-FROM"},
		Dest: &nodes.Node{Name: "AIS-TO"},
	}

	done := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = protocol.StatusConfirmed })
	_, err := db.DB.Exec(`UPDATE orders SET vendor_order_id='AIS-JOB' WHERE id=$1`, done.ID)
	testutil.MustNoErr(t, err, "name the confirmed move's job")
	res, err := eng.binMoveAsItStands(done, p)
	testutil.MustNoErr(t, err, "confirmed move refused")
	if res.OrderID != done.ID || res.VendorOrderID != "AIS-JOB" || res.Queued {
		t.Errorf("confirmed move = %+v, want carried out with job AIS-JOB", res)
	}

	failed := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = protocol.StatusFailed })
	_, err = db.DB.Exec(`UPDATE orders SET error_detail='no robot' WHERE id=$1`, failed.ID)
	testutil.MustNoErr(t, err, "give the failed move its detail")
	_, err = eng.binMoveAsItStands(failed, p)
	var refused *BinMoveError
	if !errors.As(err, &refused) || refused.Kind != BinMoveFault || refused.Sentence != "the move could not be carried out: no robot" {
		t.Errorf("failed move = %v, want the fault refusal with its detail", err)
	}
}

// TestBinMove_IssuedWhileALayoutSaveChecksIsNotSeenByItsBoundCheck
// characterises the window a door that issues outside the scanner's lock leaves
// the layout save's bound-order check: a move born between that read and the
// commit is not seen, and runs under the new layout once it has the scanner's
// lock. The save reads the bound orders again after its commit and names the move
// (LayoutSaved.Issued, IssuedWhileSaving). It is paused after its bound read by a
// lock on what its kanban's source declares, which its rules read next: taken
// once the save is past its first read of it and waits for the group's row.
func TestBinMove_IssuedWhileALayoutSaveChecksIsNotSeenByItsBoundCheck(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, testdb.NewTrackingBackend())
	grp, err := db.CreateNodeGroup("WIN-GRP")
	testutil.MustNoErr(t, err, "the group")
	x := &nodes.Node{Name: "WIN-X", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(x), "the node the save takes in")
	away := &nodes.Node{Name: "WIN-AWAY", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(away), "where the cart stands")
	cart := testdb.CreateBinAtNode(t, db, sd.Payload.Code, away.ID, "WIN-CART")
	source, err := db.CreateNodeGroup("WIN-SOURCE")
	testutil.MustNoErr(t, err, "the kanban's source")
	testdb.KanbanSources(t, db, grp, source)
	testutil.MustNoErr(t, db.SetKanbanLevel(store.KanbanLevel{GroupNodeID: grp, BinTypeID: cart.BinTypeID, BinTypeCode: cart.BinTypeCode, Want: 1}),
		"a level, so the rules read what the source declares")
	was, err := db.GroupLayoutVersion(grp)
	testutil.MustNoErr(t, err, "the version")
	within := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("waited 20 s for %s", what)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	hold := func(q string, args ...any) *sql.Tx {
		t.Helper()
		tx, err := db.Begin()
		testutil.MustNoErr(t, err, "begin a hold")
		t.Cleanup(func() { tx.Rollback() }) // released below; this covers a failed test
		_, err = tx.Exec(q, args...)
		testutil.MustNoErr(t, err, q)
		return tx
	}
	atTheGroup := hold(`SELECT 1 FROM nodes WHERE id = $1 FOR UPDATE`, grp)

	saved := make(chan error, 1)
	var answer *service.LayoutSaved
	go func() {
		var err error
		answer, err = eng.WriteGroupLayout(service.GroupLayoutWrite{GroupID: grp, Was: was, Direct: []int64{x.ID}}, false)
		saved <- err
	}()
	within("the save to wait for the group's row", func() bool {
		var waiting int
		err := db.QueryRow(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query LIKE '%FOR NO KEY UPDATE%'`).Scan(&waiting)
		return err == nil && waiting > 0
	})
	pause := hold(`LOCK TABLE kanban_levels IN ACCESS EXCLUSIVE MODE`)
	testutil.MustNoErr(t, atTheGroup.Rollback(), "let the save write")
	// At its kanban check: past its writes (it holds the row of the node it
	// takes in) and a read of the paused table waits. Both, because the
	// started engine's own loops may wait on that table too.
	within("the save to wait at its kanban check, past its writes", func() bool {
		var waiting int
		if db.QueryRow(`SELECT COUNT(*) FROM pg_locks l JOIN pg_class c ON c.oid = l.relation
			WHERE c.relname = 'kanban_levels' AND NOT l.granted`).Scan(&waiting) != nil || waiting == 0 {
			return false
		}
		probe, err := db.Begin()
		if err != nil {
			return false
		}
		defer probe.Rollback() //nolint:errcheck // a read-only probe
		_, err = probe.Exec(`SELECT 1 FROM nodes WHERE id = $1 FOR UPDATE NOWAIT`, x.ID)
		return err != nil
	})

	moved := make(chan error, 1)
	go func() {
		_, err := eng.CreateBinMove(BinMoveRequest{Selection: BinSelectionByLabel, BinLabel: cart.Label,
			DestNodeName: x.Name, StationID: "test"})
		moved <- err
	}()
	var orderID int64
	within("the move's row", func() bool {
		return db.QueryRow(`SELECT id FROM orders WHERE delivery_node = $1`, x.Name).Scan(&orderID) == nil
	})
	if n, err := db.GetNode(x.ID); err != nil || n.ParentID != nil {
		t.Fatalf("the save committed before the move's row was born (err %v)", err)
	}

	testutil.MustNoErr(t, pause.Rollback(), "release the pause")
	select {
	case err := <-saved:
		if err != nil {
			// A save paused past the pool's lock_timeout (3 s) gives up: the
			// move's issue waited on a lock the save holds (the window is
			// closed), or this run was slow.
			t.Fatalf("the save was refused: %v; the window is closed, or the move took longer than lock_timeout to be born", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the save did not finish")
	}
	select {
	case err := <-moved:
		if err != nil {
			t.Errorf("the move: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the move did not finish")
	}
	n, err := db.GetNode(x.ID)
	testutil.MustNoErr(t, err, "the node")
	o, err := db.GetOrder(orderID)
	testutil.MustNoErr(t, err, "the move")
	if n.ParentID == nil || *n.ParentID != grp || o.DeliveryNode != x.Name {
		t.Errorf("node under %v, move to %s: want the node in WIN-GRP and the move bound to it, saved past the check",
			n.ParentID, o.DeliveryNode)
	}
	if answer.Unchecked != nil || len(answer.Issued) != 1 || answer.Issued[0] != (service.BoundOrder{ID: o.ID, Slot: x.Name}) {
		t.Errorf("the save's read after its commit = %+v (err %v), want the move %d at %s", answer.Issued, answer.Unchecked, o.ID, x.Name)
	}
	if got, want := answer.IssuedWhileSaving(), fmt.Sprintf("Saved. Order %d was issued to a changed slot while this saved.", o.ID); got != want {
		t.Errorf("the save's line = %q, want %q", got, want)
	}
	t.Logf("the move %d to %s is %s after the save that moved %s", o.ID, o.DeliveryNode, o.Status, x.Name)
}
