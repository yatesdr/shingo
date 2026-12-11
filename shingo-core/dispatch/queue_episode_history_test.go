//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// historyPairs returns an order's history as (status, code) pairs, oldest first.
func historyPairs(t *testing.T, db *store.DB, orderID int64) [][2]string {
	t.Helper()
	rows, err := db.ListOrderHistory(orderID)
	testutil.MustNoErr(t, err, "list order history")
	out := make([][2]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, [2]string{string(r.Status), r.Code})
	}
	return out
}

// TestComplexPark_TheWaitLandsOnItsOwnEpisode: a complex order's park lands on
// a `queued` history row of its own, the wait it describes, and the birth row
// is untouched. The source bin is present but taken by another order
// (sourceable once that order finishes), so the reserve holds: the
// reserve-holding park.
//
// Scar: a complex order born `queued` by INSERT had no queued history row, and
// the stamp named 'queued', so its UPDATE matched nothing: no swap or
// changeover leg's wait history was ever recorded.
func TestComplexPark_TheWaitLandsOnItsOwnEpisode(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	nodeA := &nodes.Node{Name: "QEH-A", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(nodeA), "node A")
	binA := testdb.CreateBinAtNode(t, db, bp.Code, nodeA.ID, "QEH-BIN-A")
	other := &orders.Order{EdgeUUID: "qeh-other", StationUID: "s", OrderType: OrderTypeRetrieve,
		Status: StatusPending, Quantity: 1}
	testutil.MustNoErr(t, db.CreateOrder(other), "create the holding order")
	testdb.SeedDispatched(t, db, other.ID, "sg-qeh-other") // the fleet has it, holding its bin
	testdb.ClaimBinForTest(t, db, binA.ID, other.ID)

	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: nodeA.Name},
		{Action: protocol.ActionDropoff, Node: lineNode.Name},
	}
	order := mkComplexOrder(t, db, "qeh-partial", nodeA.Name, nodeA.Name, lineNode.Name, bp.Code, steps)
	// Born `queued` by the INSERT (complex intake now births `pending`): the
	// state of an order already parked, asked again.
	_, err := db.DB.Exec(`UPDATE orders SET status=$1 WHERE id=$2`, string(StatusQueued), order.ID)
	testutil.MustNoErr(t, err, "born queued")
	_, err = db.DB.Exec(`UPDATE order_history SET status=$1 WHERE order_id=$2`, string(StatusQueued), order.ID)
	testutil.MustNoErr(t, err, "birth row born queued")
	order.Status = StatusQueued

	_ = d.DispatchPreparedComplex(order)

	got, gerr := db.GetOrder(order.ID)
	testutil.MustNoErr(t, gerr, "re-read order")
	if got.QueueCode != string(protocol.QueueWaitingForMaterial) {
		t.Fatalf("live queue_code = %q, want %q — this test is on the reserve-holding arm or it is testing nothing",
			got.QueueCode, protocol.QueueWaitingForMaterial)
	}

	pairs := historyPairs(t, db, order.ID)
	if len(pairs) == 0 {
		t.Fatal("the order has no history at all")
	}
	last := pairs[len(pairs)-1]
	if last[0] != string(StatusQueued) || last[1] != string(protocol.QueueWaitingForMaterial) {
		t.Errorf("the wait's own row = %v, want [queued %s].\n"+
			"A complex order waits in queued, and its cause opens a row of its own. Full history: %v",
			last, protocol.QueueWaitingForMaterial, pairs)
	}
	if len(pairs) < 2 {
		t.Fatalf("the wait wrote no row of its own. Full history: %v", pairs)
	}
	if pairs[0][0] != string(StatusQueued) {
		t.Fatalf("history[0] = %v, want the queued birth row. Full history: %v", pairs[0], pairs)
	}
	if pairs[0][1] != "" {
		t.Errorf("the birth row carries code %q. It is a PREVIOUS episode: nothing was waiting when the "+
			"order was created, and a cause written for the later wait must not be attributed to it. Full history: %v",
			pairs[0][1], pairs)
	}
}

// TestOrders_ASecondWaitDoesNotRewriteTheFirst: a changed cause on the same
// `queued` rest opens its own row rather than rewriting the last one, so the
// time series never carries a new reason at an old moment.
func TestOrders_ASecondWaitDoesNotRewriteTheFirst(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	testdb.SetupTestData(t, db)

	o := &orders.Order{
		EdgeUUID: "qeh-two-waits", StationUID: "line-1", OrderType: protocol.OrderTypeRetrieve,
		Status: StatusQueued, Quantity: 1, DeliveryNode: "LINE1-IN",
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create order")

	testutil.MustNoErr(t, db.SetOrderQueueDetail(o.ID,
		"Storage is being rearranged", protocol.QueueStorageRearranging, string(CauseLaneHeldTraffic)), "first wait")

	testutil.MustNoErr(t, db.SetOrderQueueDetail(o.ID,
		"Waiting for material: PART-A", protocol.QueueWaitingForMaterial, string(CauseReserveHolding)), "second wait")

	// Each park is a row of its own beside the status row, dated when its cause
	// was written.
	want := [][2]string{
		{string(StatusQueued), ""},
		{string(StatusQueued), string(protocol.QueueStorageRearranging)},
		{string(StatusQueued), string(protocol.QueueWaitingForMaterial)},
	}
	got := historyPairs(t, db, o.ID)
	if len(got) != len(want) {
		t.Fatalf("history = %v, want each status row and each cause's own row %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("history[%d] = %v, want %v — each wait keeps its own reason at its own moment. Full history: %v",
				i, got[i], want[i], got)
		}
	}
}

// TestPark_ASameCauseWrittenAgainAddsNoRow: a park writes a history row on a
// change of cause, never once per scanner pass. WriteQueueDetail, the one door
// every park goes through, returns before the store when the order already
// carries the cause. Two passes under the same cause, then a changed cause:
// two park rows.
func TestPark_ASameCauseWrittenAgainAddsNoRow(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	testdb.SetupTestData(t, db)

	o := &orders.Order{
		EdgeUUID: "park-no-chatter", StationUID: "line-1", OrderType: protocol.OrderTypeRetrieve,
		Status: StatusQueued, Quantity: 1, DeliveryNode: "LINE1-IN",
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create order")
	logf := func(string, ...any) {}
	params := QueueParams{Payload: "PART-A"}
	WriteQueueDetail(db, logf, "test", o, protocol.QueueWaitingForMaterial, CauseReserveHolding, params)
	WriteQueueDetail(db, logf, "test", o, protocol.QueueWaitingForMaterial, CauseReserveHolding, params)
	WriteQueueDetail(db, logf, "test", o, protocol.QueueStorageRearranging, CauseLaneHeldTraffic, QueueParams{Lane: "L1"})

	want := [][2]string{
		{string(StatusQueued), ""},
		{string(StatusQueued), string(protocol.QueueWaitingForMaterial)},
		{string(StatusQueued), string(protocol.QueueStorageRearranging)},
	}
	got := historyPairs(t, db, o.ID)
	if len(got) != len(want) {
		t.Fatalf("history = %v, want %v: one row per cause change, none per repeat", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("history[%d] = %v, want %v (full %v)", i, got[i], want[i], got)
		}
	}
}
