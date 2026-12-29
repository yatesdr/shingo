//go:build docker

package engine

import (
	"encoding/json"
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
)

// The order-112 class: every station wait, with a node and bare, produces
// `staged` at Core and sends OrderStaged to the Edge, after every release (a
// plant run's order 112 never got a second `staged` after its first). The fleet
// side is the simulator driven by hand, which emits a status change only when
// the vendor state CHANGES, or on WAITING -> WAITING after a release sent the
// robot on, the rule the RDS poller applies (rds.Poller.ExpectNextWait).

// pinOutcome asserts one characterised outcome. While bug names a known defect,
// the cell holds today's outcome and says what it should be; the fix commit
// deletes the tag, and from then on the cell asserts want.
func pinOutcome(t *testing.T, bug, got, today, want string) {
	t.Helper()
	if bug != "" {
		if got != today {
			t.Fatalf("bug:%s characterisation moved: got %q, today was %q (want after the fix: %q)", bug, got, today, want)
		}
		t.Logf("bug:%s RED as expected: got %q, want %q", bug, got, want)
		return
	}
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// stagedEvidence reads back the two halves of "the order staged": the rows
// Core wrote (order_history entries in `staged`) and the OrderStaged envelopes
// it queued for the Edge.
func stagedEvidence(t *testing.T, db *store.DB, orderID int64, uuid string) (rows, envelopes int) {
	t.Helper()
	hist, err := db.ListOrderHistory(orderID)
	testutil.MustNoErr(t, err, "order history")
	for _, h := range hist {
		if h.Status == dispatch.StatusStaged {
			rows++
		}
	}
	msgs, err := db.ListPendingOutbox(500)
	testutil.MustNoErr(t, err, "outbox")
	for _, m := range msgs {
		if m.MsgType != protocol.TypeOrderStaged {
			continue
		}
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "envelope")
		var p protocol.OrderStaged
		testutil.MustNoErr(t, json.Unmarshal(env.Payload, &p), "order.staged")
		if p.OrderUUID == uuid {
			envelopes++
		}
	}
	return rows, envelopes
}

func TestReleaseLayer_Order112_EveryStationWaitStages(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name      string
		firstNode bool // the first wait carries a node; the second is bare (else the reverse)
		// missedRunning: after the first release the robot finishes its segment
		// between two polls, so the fleet reads WAITING both times.
		missedRunning bool
		bug           string
		today, want   string
	}{
		{name: "wait with a node, then a bare wait", firstNode: true,
			want: "stage1=1/1 stage2=2/2 status=staged blocks=5"},
		{name: "bare wait, then a wait with a node", firstNode: false,
			want: "stage1=1/1 stage2=2/2 status=staged blocks=5"},
		// The RUNNING between the waits is never observed, so the fleet reads
		// WAITING twice. The release armed the backend to report the second
		// WAITING once the robot finished the appended segment, so Core stages
		// the second wait and the Edge gets OrderStaged.
		{name: "RUNNING between the waits not observed", firstNode: true, missedRunning: true,
			want: "stage1=1/1 stage2=2/2 status=staged blocks=5"},
	} {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			_, lineNode, bp := testdb.SetupTestData(t, db)
			// A store holding two bins, so not a STOR slot: a STOR node is one
			// carrier's at a time for a complex step as for a plain order, and a
			// drop there while the second bin stands would wait.
			storageNode := &nodes.Node{Name: "O112-STORE", Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(storageNode), "the store")
			createTestBinAtNode(t, db, bp.Code, storageNode.ID, "BIN-112-S1")
			createTestBinAtNode(t, db, bp.Code, storageNode.ID, "BIN-112-S2")
			createTestBinAtNode(t, db, bp.Code, lineNode.ID, "BIN-112-L1")

			sim := simulator.New()
			eng := newTestEngine(t, db, sim)
			d := eng.Dispatcher()

			first, second := lineNode.Name, ""
			if !c.firstNode {
				first, second = "", storageNode.Name
			}
			uuid := fmt.Sprintf("o112-%v-%v", c.firstNode, c.missedRunning)
			d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
				OrderUUID: uuid, PayloadCode: bp.Code, Quantity: 1,
				Steps: []protocol.ComplexOrderStep{
					{Action: protocol.ActionPickup, Node: storageNode.Name},
					{Action: protocol.ActionDropoff, Node: lineNode.Name},
					{Action: protocol.ActionWait, Node: first, WaitKind: dispatch.WaitKindStation},
					{Action: protocol.ActionPickup, Node: lineNode.Name},
					{Action: protocol.ActionDropoff, Node: storageNode.Name},
					{Action: protocol.ActionWait, Node: second, WaitKind: dispatch.WaitKindStation},
					{Action: protocol.ActionPickup, Node: storageNode.Name},
					{Action: protocol.ActionDropoff, Node: lineNode.Name},
				},
			})
			order, err := db.GetOrderByUUID(uuid)
			testutil.MustNoErr(t, err, "load order")
			if order == nil || order.VendorOrderID == "" {
				t.Fatalf("order %s was not dispatched", uuid)
			}
			vid := order.VendorOrderID

			sim.DriveState(vid, "RUNNING")
			sim.DriveState(vid, "WAITING")
			r1, e1 := stagedEvidence(t, db, order.ID, uuid)

			d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{OrderUUID: uuid})
			if !c.missedRunning {
				sim.DriveState(vid, "RUNNING")
			}
			sim.DriveState(vid, "WAITING")
			r2, e2 := stagedEvidence(t, db, order.ID, uuid)

			fresh, err := db.GetOrder(order.ID)
			testutil.MustNoErr(t, err, "reload")
			got := fmt.Sprintf("stage1=%d/%d stage2=%d/%d status=%s blocks=%d",
				r1, e1, r2, e2, fresh.Status, len(sim.GetOrder(vid).Blocks))
			pinOutcome(t, c.bug, got, c.today, c.want)
		})
	}
}

// lastStagedWait is the station wait the last OrderStaged queued for uuid
// names, -1 for none, -2 when there is no such envelope.
func lastStagedWait(t *testing.T, db *store.DB, uuid string) int {
	t.Helper()
	msgs, err := db.ListPendingOutbox(500)
	testutil.MustNoErr(t, err, "outbox")
	last := -2
	for _, m := range msgs {
		if m.MsgType != protocol.TypeOrderStaged {
			continue
		}
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "envelope")
		var p protocol.OrderStaged
		testutil.MustNoErr(t, json.Unmarshal(env.Payload, &p), "order.staged")
		if p.OrderUUID != uuid {
			continue
		}
		last = -1
		if p.StationWait != nil {
			last = *p.StationWait
		}
	}
	return last
}

// TestSettle_TheEdgeIsToldTheWaitTheRobotIsAt: the fleet took the release and
// Core's write after it was lost, so the row is one wait behind the robot. When
// the robot reports parked at the next wait, the row is settled against the
// fleet first, and the Edge is told the wait the robot is at, not the one it
// left (where a press would re-send a segment the fleet holds).
func TestSettle_TheEdgeIsToldTheWaitTheRobotIsAt(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	storageNode := &nodes.Node{Name: "SETTLE-STORE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(storageNode), "the store")
	createTestBinAtNode(t, db, bp.Code, storageNode.ID, "BIN-SETTLE-S1")
	createTestBinAtNode(t, db, bp.Code, storageNode.ID, "BIN-SETTLE-S2")
	createTestBinAtNode(t, db, bp.Code, lineNode.ID, "BIN-SETTLE-L1")

	sim := simulator.New()
	eng := newTestEngine(t, db, sim)
	d := eng.Dispatcher()
	const uuid = "settle-edge-wait"
	d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
		OrderUUID: uuid, PayloadCode: bp.Code, Quantity: 1,
		Steps: []protocol.ComplexOrderStep{
			{Action: protocol.ActionPickup, Node: storageNode.Name},
			{Action: protocol.ActionDropoff, Node: lineNode.Name},
			{Action: protocol.ActionWait, Node: lineNode.Name, WaitKind: dispatch.WaitKindStation},
			{Action: protocol.ActionPickup, Node: lineNode.Name},
			{Action: protocol.ActionDropoff, Node: storageNode.Name},
			{Action: protocol.ActionWait, Node: storageNode.Name, WaitKind: dispatch.WaitKindStation},
			{Action: protocol.ActionPickup, Node: storageNode.Name},
			{Action: protocol.ActionDropoff, Node: lineNode.Name},
		},
	})
	order, err := db.GetOrderByUUID(uuid)
	testutil.MustNoErr(t, err, "load order")
	if order == nil || order.VendorOrderID == "" {
		t.Fatalf("order %s was not dispatched", uuid)
	}
	vid := order.VendorOrderID
	sim.DriveState(vid, "RUNNING")
	sim.DriveState(vid, "WAITING")
	if w := lastStagedWait(t, db, uuid); w != 0 {
		t.Fatalf("fixture: the Edge was told station wait %d at the first wait, want 0", w)
	}

	d.HandleOrderRelease(testEnvelope(), &protocol.OrderRelease{OrderUUID: uuid})
	// Core's write after the fleet took the segment is lost: the row stays at
	// the first wait, staged.
	_, err = db.Exec(`UPDATE orders SET wait_index=0, status='staged' WHERE id=$1`, order.ID)
	testutil.MustNoErr(t, err, "lose the write")

	sim.DriveState(vid, "RUNNING")
	sim.DriveState(vid, "WAITING")

	fresh, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload")
	if w := lastStagedWait(t, db, uuid); w != 1 || fresh.WaitIndex != 1 {
		t.Fatalf("the robot parked at the second station wait: the Edge was told %d and the row is at wait "+
			"index %d, want 1 and 1", w, fresh.WaitIndex)
	}
}
