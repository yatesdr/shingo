//go:build docker

package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
)

// demand_by_hand_docker_test.go — the two doors where a PERSON is the caller.
//
// A bin move and a carried-bin recovery both create an order that no episode
// asked for, and both had a field missing at the constructor. Neither gap shows
// up on the happy path, which is why they survived: the order dispatches, the
// robot drives, the bin lands. They show up the moment something takes the bin
// away and the order has to be read by a downstream guard that was built to
// exempt exactly this class and cannot recognise it.

// TestCreateBinMove_StampsItsSourceIntent: the bin-move door's order carries
// SourceIntent local. A move stamps its bin and no PayloadCode, as it relocates
// a physical bin, and the scanner's empty-payload guard exempts a move by its
// SourceIntent (fulfillment's scanner). The guard is reached only once a dig
// takes the bin and clears the pointer; without the stamp it then fails a
// person's move as "order has empty payload_code". Every door stamps it through
// dispatch.SourceIntentForType.
func TestCreateBinMove_StampsItsSourceIntent(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, lineNode, _ := testdb.SetupTestData(t, db)
	createTestBinAtNode(t, db, "PART-A", storageNode.ID, "BIN-INTENT")
	eng := newTestEngine(t, db, simulator.New())

	res, err := eng.CreateBinMove(BinMoveRequest{
		Selection:    BinSelectionAuto,
		SourceNodeID: storageNode.ID,
		DestNodeID:   lineNode.ID,
		StationID:    "test-station",
		Desc:         "manual move",
	})
	testutil.MustNoErr(t, err, "create bin move")

	got, err := db.GetOrder(res.OrderID)
	testutil.MustNoErr(t, err, "get order")

	if got.SourceIntent != dispatch.SourceIntentLocal {
		t.Fatalf("SourceIntent = %q, want %q — a move sources the bin AT its source node, and "+
			"every guard downstream reads that from the data field, not from the order type. "+
			"Unstamped, the scanner's own move exemption cannot see this order and fails it "+
			"structural the moment it loses its bin_id",
			got.SourceIntent, dispatch.SourceIntentLocal)
	}
}

// TestRecoverCarriedBin_StampsItsOriginClass: a recovery order is born
// no_demand. A blank origin_class, the column's default, is invisible both to
// the no_demand bucket and to the orphan surface, the one place a lost demand
// link should show. A recovery is Core tidying physics, so no_demand is the
// true answer, and stamping it at birth is the only way it is true: nothing
// downstream reconstructs whether a call happened.
func TestRecoverCarriedBin_StampsItsOriginClass(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewTrackingBackend()
	eng := newTestEngine(t, db, backend)

	bin, _ := seedCarriedHome(t, db, "AMR-OC1")
	cacheRobot(eng, dispatchableRobot("AMR-OC1"))

	order, _, err := eng.RecoverCarriedBin(bin.ID, "operator:test")
	testutil.MustNoErr(t, err, "recover carried bin")

	got, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "get order")

	if got.OriginClass != protocol.OriginClassNoDemand {
		t.Fatalf("OriginClass = %q, want %q — a recovery is Core reconciling its own books with "+
			"the floor, so it is originless BY CONSTRUCTION and says so at the literal. Blank "+
			"is the vacuum: neither counted as no_demand nor surfaced as orphan",
			got.OriginClass, protocol.OriginClassNoDemand)
	}
}
