//go:build docker

package engine

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
)

// The multi-cart delivered notice. A two-robot consume swap delivers with TWO
// carts: a SUPPLY bin dropped AT the consuming (process) node, and an EVAC bin
// picked up FROM it and driven out. order.delivered must carry the supply bin,
// the cart the plan sets down at the process node (deliveredCart), or the Edge
// never binds it: consume ticks pile in pending_uop_delta and the tile drains
// while Core holds the delivered value.

// findDeliveredEnvelope drains the outbox and returns the single OrderDelivered
// message Core enqueued for the order under test.
func findDeliveredEnvelope(t *testing.T, db *store.DB) *protocol.OrderDelivered {
	t.Helper()
	rows, err := db.ListPendingOutbox(50)
	testutil.MustNoErr(t, err, "list outbox")
	var found *protocol.OrderDelivered
	for _, row := range rows {
		if row.MsgType != protocol.TypeOrderDelivered {
			continue
		}
		env := &protocol.Envelope{}
		testutil.MustNoErr(t, json.Unmarshal(row.Payload, env), "decode outbox envelope")
		var d protocol.OrderDelivered
		testutil.MustNoErr(t, env.DecodePayload(&d), "decode OrderDelivered payload")
		if found != nil {
			t.Fatalf("more than one OrderDelivered enqueued; test expects exactly one")
		}
		cp := d
		found = &cp
	}
	if found == nil {
		t.Fatalf("no OrderDelivered message enqueued to the outbox")
	}
	return found
}

// dispatchMultiToteSwap builds the consume-swap fixture used by the F1b tests:
// a supply bin at storage (final dest = lineNode) and an evac bin at lineNode
// (final dest = outboundDest). ProcessNode is the lineNode; each cart is the
// order's by its row.
// Returns the delivered order plus both bin ids.
func dispatchMultiToteSwap(t *testing.T, db *store.DB, eng *Engine, sim *simulator.SimulatorBackend) (supplyBinID, evacBinID int64, lineNodeName string) {
	t.Helper()
	storageNode, lineNode, inboundStaging, _, outboundDest, bp := setupProductionNodes(t, db)

	supplyBin := createTestBinAtNode(t, db, bp.Code, storageNode.ID, "BIN-F1B-SUPPLY")
	evacBin := createTestBinAtNode(t, db, bp.Code, lineNode.ID, "BIN-F1B-EVAC")

	d := eng.Dispatcher()
	env := testEnvelope()

	// Evac leaves the line early (to inbound staging), supply lands at the line,
	// then evac is driven out to the supermarket last. Result:
	//   supply → lineNode        (the consumed bin — dest == ProcessNode)
	//   evac   → outboundDest     (final dropoff — NOT the process node)
	d.HandleComplexOrderRequest(env, &protocol.ComplexOrderRequest{
		OrderUUID:   "f1b-multitote-1",
		PayloadCode: bp.Code,
		Quantity:    1,
		ProcessNode: lineNode.Name, // the consuming node
		Steps: []protocol.ComplexOrderStep{
			{Action: "pickup", Node: lineNode.Name},        // grab evac off the line
			{Action: "dropoff", Node: inboundStaging.Name}, // park it
			{Action: "pickup", Node: storageNode.Name},     // grab supply
			{Action: "dropoff", Node: lineNode.Name},       // supply lands at the line
			{Action: "wait"},
			{Action: "pickup", Node: inboundStaging.Name}, // re-grab evac
			{Action: "dropoff", Node: outboundDest.Name},  // evac out to supermarket
		},
	})

	order := testdb.RequireOrder(t, db, "f1b-multitote-1")

	// Sanity: this is genuinely the multi-tote shape.
	orderBins, err := db.ListOrderBins(order.ID)
	testutil.MustNoErr(t, err, "list order bins")
	if len(orderBins) < 2 {
		t.Fatalf("expected >= 2 order_bins (multi-tote), got %d", len(orderBins))
	}

	// The supply bin is reachable only via its row, whose drop step is at the
	// ProcessNode, and is NOT order.BinID (that names the evac bin claimed at the
	// line).
	var supplyDestFound bool
	for _, l := range testdb.CartLifts(t, db, order.ID) {
		if l.BinID == supplyBin.ID && l.To == lineNode.Name {
			supplyDestFound = true
		}
	}
	if !supplyDestFound {
		t.Fatalf("supply bin %d has no order_bins row destined for the process node %q", supplyBin.ID, lineNode.Name)
	}
	if !testdb.HasCartRow(t, db, order.ID, evacBin.ID) {
		t.Fatalf("the evac bin %d (claimed at the process node) has no row of the order's", evacBin.ID)
	}

	// Drive to delivered — handleOrderDelivered fires and enqueues OrderDelivered.
	sim.DriveState(order.VendorOrderID, "RUNNING")
	sim.DriveState(order.VendorOrderID, "FINISHED")
	testdb.RequireOrderStatus(t, db, "f1b-multitote-1", "delivered")

	return supplyBin.ID, evacBin.ID, lineNode.Name
}

// TestF1b_MultiToteDelivered_ShipsConsumingBin proves F1b-2 (Core side): a
// multi-tote delivery selects the order_bin destined for the consuming process
// node and ships THAT bin's id + its dest node on the existing delivered
// envelope — not order.BinID (the evac bin), not nil. Edge binds it in F1b-3.
func TestF1b_MultiToteDelivered_ShipsConsumingBin(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sim := simulator.New()
	eng := newTestEngine(t, db, sim)

	supplyBinID, evacBinID, lineNodeName := dispatchMultiToteSwap(t, db, eng, sim)

	delivered := findDeliveredEnvelope(t, db)

	if delivered.BinID == nil {
		t.Fatalf("F1b expects the consuming bin shipped, got BinID nil (multi-tote stranding not fixed)")
	}
	if *delivered.BinID != supplyBinID {
		t.Errorf("delivered.BinID = %d, want supply bin %d (the bin destined for the process node)", *delivered.BinID, supplyBinID)
	}
	if *delivered.BinID == evacBinID {
		t.Errorf("delivered.BinID = %d is the evac bin — must be the supply bin destined for the process node", evacBinID)
	}
	if delivered.BinDestNode != lineNodeName {
		t.Errorf("delivered.BinDestNode = %q, want the consuming node %q", delivered.BinDestNode, lineNodeName)
	}
}

// TestF1b_OneCartDelivered_SaysWhereItRests: an order of one cart ships it
// with where it rests (deliveredCart). An evac's cart rests at the outbound,
// not the line, and the notice says so: the station does not read it as the
// carrier left at the line.
func TestF1b_OneCartDelivered_SaysWhereItRests(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sim := simulator.New()
	eng := newTestEngine(t, db, sim)
	_, lineNode, _, _, outboundDest, bp := setupProductionNodes(t, db)
	evac := createTestBinAtNode(t, db, bp.Code, lineNode.ID, "BIN-F1B-ONE")
	eng.Dispatcher().HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
		OrderUUID: "f1b-one-cart", PayloadCode: bp.Code, Quantity: 1, ProcessNode: lineNode.Name,
		Steps: []protocol.ComplexOrderStep{{Action: "pickup", Node: lineNode.Name},
			{Action: "dropoff", Node: outboundDest.Name}},
	})
	order := testdb.RequireOrder(t, db, "f1b-one-cart")
	sim.DriveState(order.VendorOrderID, "RUNNING")
	sim.DriveState(order.VendorOrderID, "FINISHED")
	testdb.RequireOrderStatus(t, db, "f1b-one-cart", "delivered")

	delivered := findDeliveredEnvelope(t, db)
	if delivered.BinID == nil || *delivered.BinID != evac.ID {
		t.Fatalf("delivered.BinID = %v, want the evac's bin %d", delivered.BinID, evac.ID)
	}
	if delivered.BinDestNode != outboundDest.Name {
		t.Errorf("delivered.BinDestNode = %q, want %q, where the bin rests (not the line %q)",
			delivered.BinDestNode, outboundDest.Name, lineNode.Name)
	}
}
