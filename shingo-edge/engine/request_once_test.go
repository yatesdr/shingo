package engine

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
)

// AN INDEX LINE WITH A BIN AT ITS HEAD AND NONE AT ITS PAIRED POSITION, asked by
// every button of both roles: one press sends the whole swap and nothing for the
// bare position, which Core fetches for as it sends the robots, and a second
// press meets the swap in flight. The census has what one press makes on every
// other line.

type pairedDoor struct {
	name string
	role protocol.ClaimRole
	door string
	uop  int
}

var pairedDoors = []pairedDoor{
	{"material request", protocol.ClaimRoleConsume, doorMaterial, 30},
	{"produce request", protocol.ClaimRoleProduce, doorProduce, 30},
	{"empty-bin request", protocol.ClaimRoleProduce, doorEmptyBin, 0},
}

func pressDoor(eng *Engine, nodeID int64, door string) error {
	var err error
	switch door {
	case doorMaterial:
		_, err = eng.RequestNodeMaterial(nodeID, 1)
	case doorProduce:
		_, err = eng.RequestProduceSwap(nodeID, 0)
	case doorEmptyBin:
		_, err = eng.RequestEmptyBin(nodeID, ksPart, nil)
	}
	return err
}

func TestRequestOnce_TheSecondPressMeetsTheSwap(t *testing.T) {
	t.Parallel()
	for _, d := range pairedDoors {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID := seedCensusCell(t, d.role, protocol.SwapModeTwoRobotPressIndex, d.uop)
			holdPlaces(t, eng, occupiedAt(ksLine))

			testutil.MustNoErr(t, pressDoor(eng, nodeID, d.door), "first press")
			first, err := db.ListActiveOrdersByProcessNode(nodeID)
			testutil.MustNoErr(t, err, "rows")
			if len(first) != 2 || first[0].OrderType != orders.TypeComplex || first[1].OrderType != orders.TypeComplex {
				t.Fatalf("first press made %+v, want the two legs and nothing else", first)
			}
			if err := pressDoor(eng, nodeID, d.door); err == nil {
				t.Fatal("second press while the swap is in flight: want a refusal")
			}
			again, err := db.ListActiveOrdersByProcessNode(nodeID)
			testutil.MustNoErr(t, err, "rows")
			if len(again) != 2 {
				t.Errorf("the line holds %d orders after the second press, want 2", len(again))
			}
		})
	}
}

// TestRequestOnce_NothingCountedFinalizesNothing: a line with a bin at its seat
// and no parts counted. The produce request finalizes a filled bin, so it
// refuses, whatever stands at the paired position; the empty-bin request, which
// is what the station offers at a count of 0, sends the swap.
func TestRequestOnce_NothingCountedFinalizesNothing(t *testing.T) {
	t.Parallel()
	for _, deck := range []bool{true, false} {
		eng, db, nodeID := seedCensusCell(t, protocol.ClaimRoleProduce, protocol.SwapModeTwoRobotPressIndex, 0)
		testutil.MustNoErr(t, seatCart(db, nodeID, domain.Ptr(int64(77))), "a bin at the seat, nothing counted")
		places := []string{ksLine}
		if deck {
			places = append(places, censusDeck)
		}
		holdPlaces(t, eng, occupiedAt(places...))
		if err := pressDoor(eng, nodeID, doorProduce); err == nil || !strings.Contains(err.Error(), "has no parts to finalize") {
			t.Errorf("paired position held %v: the produce request says %v, want no parts to finalize", deck, err)
		}
		if n := countOrdersByType(t, db, string(protocol.OrderTypeComplex)); n != 0 {
			t.Errorf("paired position held %v: %d legs after the refusal, want none", deck, n)
		}
		testutil.MustNoErr(t, pressDoor(eng, nodeID, doorEmptyBin), "the empty-bin request")
		if n := countOrdersByType(t, db, string(protocol.OrderTypeComplex)); n != 2 {
			t.Errorf("paired position held %v: the empty-bin request made %d legs, want 2", deck, n)
		}
	}
}

func countOrdersByType(t *testing.T, db *store.DB, orderType string) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT count(*) FROM orders WHERE order_type = ?`, orderType).Scan(&n), "count orders")
	return n
}

func TestRequestOnce_NothingWhileASwapWorksTheCell(t *testing.T) {
	t.Parallel()
	for _, d := range pairedDoors {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID := seedCensusCell(t, d.role, protocol.SwapModeTwoRobotPressIndex, d.uop)
			holdPlaces(t, eng, occupiedAt(ksLine))
			// A swap leg still working the cell, in the line's runtime slot: the
			// bin it lifted from the paired position is what made it bare.
			leg, err := eng.orderMgr.CreateMoveOrder(&nodeID, 1, ksMarket, ksDest, false, orders.Origin{})
			testutil.MustNoErr(t, err, "the working leg")
			testutil.MustNoErr(t, db.UpdateOrderStatus(leg.ID, string(protocol.StatusInTransit)), "its robot moving")
			testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, &leg.ID, nil), "runtime slot")

			err = pressDoor(eng, nodeID, d.door)
			if err == nil || !(strings.Contains(err.Error(), "a swap is already in progress") ||
				strings.Contains(err.Error(), "active order in progress")) {
				t.Errorf("press while a swap works the cell: %v, want it refused", err)
			}
			rows, err := db.ListActiveOrdersByProcessNode(nodeID)
			testutil.MustNoErr(t, err, "rows")
			for _, o := range rows {
				if o.ID != leg.ID {
					t.Errorf("made %d %s %s->%s while a swap works the cell", o.ID, o.OrderType, o.SourceNode, o.DeliveryNode)
				}
			}
		})
	}
}
