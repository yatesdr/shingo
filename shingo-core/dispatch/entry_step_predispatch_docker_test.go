//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// TestWantedBin_PreDispatchSwapWantsItsFirstStepNotThePostWaitPickup pins that
// a pre-dispatch order's lane entry is its first step: wait_index 0 is the
// column's zero value before any wait is reached, not "parked at wait 0"
// (entryStepIndex's IsPreDispatch arm). Both steps' junction rows are seeded, as
// different bins in different places, so the test cannot pass by binForStep
// finding no row for the wrong step.
//
// Scar: on the lane-stress rig a two-robot swap whose first step fetched from
// storage was asked about the bin at the machine (its post-wait pickup), refused
// with ErrPickupNotInLane from the lane holding the bin it came for; five demands
// stuck this way for a 17-minute window under a cause with no releaser.
//
// MUTATION: replace entryStepIndex's IsPreDispatch arm with the plain
// laneEntryAfterWait call: the assertion fires with the station bin.
func TestWantedBin_PreDispatchSwapWantsItsFirstStepNotThePostWaitPickup(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, lane, _, _, slots, _, bp := setupDwellGroup(t, db, "ENTRYSTEP", 2, false)

	// The two ends of the swap: a bin in storage, and a bin at the machine.
	fresh := createTestBinAtNode(t, db, bp.Code, slots[0].ID, "ENTRYSTEP-FRESH")

	station := &nodes.Node{Name: "ENTRYSTEP-ALN", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(station), "create the line station")
	spent := createTestBinAtNode(t, db, bp.Code, station.ID, "ENTRYSTEP-SPENT")

	// A SWAP THAT HAS NOT BEEN DISPATCHED. The machine-side cart is the one
	// claimed at the process node — what orders.bin_id carried for a complex
	// order — and is exactly the wrong thing to check a storage pickup against.
	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "entrystep-swap"
		o.OrderType = OrderTypeComplex
		o.PayloadCode = bp.Code
		o.Status = protocol.StatusQueued // waiting pre-dispatch
		o.SourceNode = slots[0].Name
		o.WaitIndex = 0
		o.StepsJSON = `[{"action":"pickup","node":"` + slots[0].Name + `"},` +
			`{"action":"dropoff","node":"` + station.Name + `-STG"},` +
			`{"action":"wait","node":"` + station.Name + `"},` +
			`{"action":"pickup","node":"` + station.Name + `"},` +
			`{"action":"dropoff","node":"` + slots[1].Name + `"}]`
	})
	testdb.SeedCartRow(t, db, order.ID, fresh.ID, 0, 1)
	testdb.SeedCartRow(t, db, order.ID, spent.ID, 3, 4)
	order, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload the order with its carts")

	got := wantedBin(order)
	if !got.known {
		t.Fatal("wantedBin does not know which bin this order's lane entry is for, with a row " +
			"for every lift in the plan")
	}
	if got.binID != fresh.ID {
		t.Fatalf("wantedBin says bin %d, want %d — the bin at %s, which is step 0 of this order's own "+
			"plan. Bin %d is the SPENT bin at the machine, which is where it belongs and where it will "+
			"stay until this order gets there. Checking a storage pickup against it asks whether a "+
			"station is inside a lane, which is never true, so the order is refused entry to the lane "+
			"holding the bin it is coming for and nothing in the world can release it",
			got.binID, fresh.ID, slots[0].Name, spent.ID)
	}

	// AND THE GATE AGREES, which is the assertion that actually matters — wantedBin
	// is only interesting because pickupSlotNow acts on it.
	slot, _, err := d.pickupSlotNow(order, lane)
	testutil.MustNoErr(t, err, "pickupSlotNow for the un-dispatched swap")
	if slot == nil || slot.ID != slots[0].ID {
		t.Fatalf("the gate located this order's pickup at %v, want %s. This is the refusal five "+
			"demands sat under for a whole window", slot, slots[0].Name)
	}

	// ── AND A DISPATCHED ORDER STILL READS ITS WAIT ──────────────────────────
	// An order standing at a mark has reached a wait, and its next entry is
	// the work past it (laneEntryAfterWait). The status is seeded: staged is
	// reached from queued only through a fleet's yes, and there is no fleet.
	testdb.SeedOrderStatus(t, db, order.ID, string(protocol.StatusStaged), "")
	staged, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload the staged order")
	after := wantedBin(staged)
	if after.binID != spent.ID {
		t.Fatalf("a STAGED order's lane entry resolved to bin %d, want the machine-side bin %d. It is "+
			"standing at its wait, so its next entry is the pickup after that wait — reading step 0 "+
			"there would send it back for a bin it is already carrying", after.binID, spent.ID)
	}
}
