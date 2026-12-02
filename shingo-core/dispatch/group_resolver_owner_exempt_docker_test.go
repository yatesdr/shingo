//go:build docker

package dispatch

import (
	"fmt"
	"shingocore/dispatch/binresolver"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The owner exemption, against a real database: resolveStoreLKND and
// resolveStoreDPTH ask the owner-aware selector (FindStoreSlotInLaneExcluding,
// asker.OrderID). Every unit fixture in binresolver/ passes
// reservations.Anyone (OrderID 0, the blind form), so only a real asker enters
// the owner-aware arm. Blind, an order that holds a slot is invisible to itself
// (FindStoreSlotInLaneExcluding's doc) and a re-resolve returns a shallower slot,
// undoing back-to-front packing one re-resolve at a time.

// ownerExemptFixture builds a group where exactly one slot is the right answer
// and the asking order is the only reason it is available. Lane A is empty and
// the order holds its deepest slot (a pending slot reservation plus
// delivery_node, which covers every caller of these resolvers). Lane B is
// packed solid, so under both storage algorithms the answer comes from lane A
// (LKND ranks the matching-payload lane first and finds it full; DPTH walks it
// full), and the test asserts the slot exemption, not the lanes' ranking.
func ownerExemptFixture(t *testing.T, db *store.DB, algo string) (grp *nodes.Node, laneASlots []*nodes.Node, holder *orders.Order) {
	t.Helper()
	group, _, slots, bp := setupNodeGroup(t, db)
	if algo != "" {
		testutil.MustNoErr(t, db.SetNodeProperty(group.ID, "store_algorithm", algo), "set store_algorithm")
	}

	// Lane B full — every slot physically occupied, so it yields nothing.
	for i, s := range slots[1] {
		createTestBinAtNode(t, db, bp.Code, s.ID, fmt.Sprintf("OWNEX-FULL-%d", i))
	}

	deepest := slots[0][len(slots[0])-1]
	holder = testdbCreateStore(t, db, deepest.Name)
	testutil.MustNoErr(t, db.ReserveSlot(deepest.ID, holder.ID), "reserve the deepest slot for the holder")

	return group, slots[0], holder
}

// testdbCreateStore makes a live, non-terminal store order aimed at deliveryNode
// — the delivery_node string-proxy is one of the three guards the exemption has
// to see through, and it is the only one a simple store sets.
func testdbCreateStore(t *testing.T, db *store.DB, deliveryNode string) *orders.Order {
	t.Helper()
	o := &orders.Order{
		EdgeUUID: "ownex-holder-" + deliveryNode, StationUID: "test",
		OrderType: "move", Status: "in_transit", Quantity: 1,
		DeliveryNode: deliveryNode,
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create holder order")
	return o
}

// TestGroupResolveStore_OwnerGetsItsOwnDeepSlotBack runs both storage
// algorithms, which reach the selector by different routes. Each subtest
// asserts both arms in one run:
//
//	owner-aware (AskerFor(holder))    -> the holder's own deepest slot
//	blind       (reservations.Anyone) -> a shallower slot
//
// The blind arm (OrderID 0, documented by FindStoreSlotInLaneExcluding as the
// blind form) keeps the test from passing for the wrong reason.
func TestGroupResolveStore_OwnerGetsItsOwnDeepSlotBack(t *testing.T) {
	t.Parallel()
	for _, algo := range []string{"LKND", "DPTH"} {
		t.Run(algo, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			grp, laneA, holder := ownerExemptFixture(t, db, algo)
			deepest := laneA[len(laneA)-1]

			gr := &GroupResolver{DB: db}

			// 1. OWNER-AWARE: the holder re-resolves its own group.
			own, err := gr.ResolveStore(grp, "", binresolver.UnknownBinType("test: caller names no carrier"), reservations.AskerFor(holder.ID, 0))
			if err != nil {
				t.Fatalf("ResolveStore(owner-aware): %v — the holder cannot see the slot it is "+
					"already holding, which is the trap the owner-aware form exists to close", err)
			}
			if own.Node == nil {
				t.Fatal("owner-aware resolve returned no node")
			}
			if own.Node.ID != deepest.ID {
				t.Fatalf("owner-aware resolve returned %s, want the holder's OWN deepest slot %s.\n"+
					"Returning anything else walks the order forward out of the slot it holds and "+
					"toward the mouth — back-to-front packing silently undone, one re-resolve at a "+
					"time, while looking like it worked (FindStoreSlotInLaneExcluding, store/nodes/lanes.go).",
					own.Node.Name, deepest.Name)
			}

			// 2. Blind, through the same call path: OrderID 0 still returns the
			//    shallower slot. If it agrees with the arm above, the fixture has
			//    stopped holding the slot and that assertion passes for free.
			blind, err := gr.ResolveStore(grp, "", binresolver.UnknownBinType("test: caller names no carrier"), reservations.Anyone)
			if err != nil {
				t.Fatalf("ResolveStore(blind): %v — expected it to succeed and pick the WRONG slot; "+
					"an error here means lane A offered nothing at all and the fixture is degenerate", err)
			}
			if blind.Node == nil {
				t.Fatal("blind resolve returned no node")
			}
			if blind.Node.ID == deepest.ID {
				t.Fatalf("blind resolve ALSO returned %s. The holder's reservation and delivery_node "+
					"are supposed to make that slot invisible to a blind asker — if they do not, this "+
					"fixture is not exercising the exemption and the owner-aware assertion above "+
					"proves nothing.", deepest.Name)
			}
			if blind.Node.Depth == nil || deepest.Depth == nil {
				t.Fatalf("slot depths unreadable (blind=%v deepest=%v)", blind.Node.Depth, deepest.Depth)
			}
			if *blind.Node.Depth >= *deepest.Depth {
				t.Errorf("blind resolve returned %s at depth %d, want something SHALLOWER than the "+
					"holder's %s at depth %d — the documented failure is a walk toward the mouth",
					blind.Node.Name, *blind.Node.Depth, deepest.Name, *deepest.Depth)
			}
		})
	}
}
