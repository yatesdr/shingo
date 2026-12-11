//go:build docker

package engine

import (
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// TestHandleStoreBlockCompleted_RecordsIntermediateStore covers the
// Hopkinsville #130/#132 divergence: a complex swap stores its line bin at a
// supermarket slot mid-order, then retrieves an empty and continues. Before
// the fix the store dropoff was a no-op, so the stored bin stayed recorded at
// _TRANSIT (its slot read empty) until whole-order FINISHED — and a mid-flight
// cancel stranded it while a downstream order could double-store the occupied
// slot. handleStoreBlockCompleted now lands the stored bin at its slot the
// moment the store block finishes.
//
// Scar: once intermediate stores recorded at all, the one placement primitive
// unclaimed unconditionally, so every stored bin came back unclaimed; the
// delivery path's teleport guard then refused it, stranding it at _TRANSIT
// while its cell read empty (13 stranded bins against 1 on the lane-stress
// rig). A set-down keeps the claim (BinService.ApplyIntermediateStore).
func TestHandleStoreBlockCompleted_RecordsIntermediateStore(t *testing.T) {
	t.Parallel()

	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())

	storeNode := sd.StorageNode // intermediate store destination
	lineNode := sd.LineNode     // final delivery (and line pickup)

	// Two-pickup complex swap: pick line bin → store at storeNode → retrieve
	// empty → deliver empty to lineNode.
	ord := &orders.Order{
		EdgeUUID:     "store-block-1",
		StationUID:   "line-1",
		OrderType:    dispatch.OrderTypeComplex,
		Status:       dispatch.StatusInTransit,
		SourceNode:   lineNode.Name,
		DeliveryNode: lineNode.Name,
		ProcessNode:  lineNode.Name,
		PayloadDesc:  "swap",
		StepsJSON:    `[{"action":"pickup","node":"` + lineNode.Name + `"},{"action":"dropoff","node":"` + storeNode.Name + `"},{"action":"pickup","node":"EMPTY-SRC"},{"action":"dropoff","node":"` + lineNode.Name + `"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(ord), "create complex order")

	// The full line bin being stored and the empty being retrieved, both
	// claimed by the order, each row naming its lift and set-down. The stored
	// bin is seeded at _TRANSIT, where a bin about to be dropped is (the
	// pickup handler puts it there); the retrieve bin stays at the line node,
	// not yet picked, which the last two assertions read.
	var transitID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM nodes WHERE name='_TRANSIT'`).Scan(&transitID),
		"lookup _TRANSIT")
	binStore := testdb.CreateBinAtNode(t, db, sd.Payload.Code, transitID, "CARRIER-STORE")
	binRetr := testdb.CreateBinAtNode(t, db, sd.Payload.Code, lineNode.ID, "CARRIER-RETR")
	testdb.ClaimBinForTest(t, db, binStore.ID, ord.ID)
	testdb.ClaimBinForTest(t, db, binRetr.ID, ord.ID)
	testdb.SeedCartRow(t, db, ord.ID, binStore.ID, 0, 1) // the store leg
	testdb.SeedCartRow(t, db, ord.ID, binRetr.ID, 2, 3)  // the retrieve leg

	// Store dropoff block finishes at the supermarket slot.
	eng.handleStoreBlockCompleted(BlockCompletedEvent{
		OrderID:  ord.ID,
		BlockID:  "store-block-1-b3",
		Location: storeNode.Name,
		BinTask:  "JackUnload",
	})

	// The stored bin is now recorded at its slot, not stranded at _TRANSIT —
	// and STILL CLAIMED. This assertion read RequireBinUnclaimed until the
	// round-trip regression below showed what the unclaim cost at the far end:
	// a set-down mid-plan is not a handoff, and the order is coming back.
	testdb.RequireBinAtNode(t, db, binStore.ID, storeNode.ID)
	testdb.RequireBinClaimedBy(t, db, binStore.ID, ord.ID)

	// The in-flight empty is untouched — still claimed, still at its node.
	testdb.RequireBinAtNode(t, db, binRetr.ID, lineNode.ID)
	testdb.RequireBinClaimedBy(t, db, binRetr.ID, ord.ID)

	// Idempotent: a replayed store block is a no-op, the claim kept or not,
	// because resolveDropoffBin wants the bin in hand and a set-down bin is
	// not. Asserted on updated_at, the only DB-visible difference (the end
	// state is the same either way), standing in for the duplicate UOP
	// adjustment a re-applied store would send, which has no seam here.
	var beforeReplay time.Time
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT updated_at FROM bins WHERE id=$1`, binStore.ID).Scan(&beforeReplay),
		"read updated_at before replay")

	eng.handleStoreBlockCompleted(BlockCompletedEvent{
		OrderID:  ord.ID,
		BlockID:  "store-block-1-b3",
		Location: storeNode.Name,
		BinTask:  "JackUnload",
	})
	testdb.RequireBinAtNode(t, db, binStore.ID, storeNode.ID)
	testdb.RequireBinClaimedBy(t, db, binStore.ID, ord.ID)

	var afterReplay time.Time
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT updated_at FROM bins WHERE id=$1`, binStore.ID).Scan(&afterReplay),
		"read updated_at after replay")
	if !afterReplay.Equal(beforeReplay) {
		t.Fatalf("replayed store block re-applied the arrival: updated_at moved %v -> %v", beforeReplay, afterReplay)
	}
}

// TestHandleStoreBlockCompleted_StagingDropResolvesThroughItsRow pins that a
// set-down at an intermediate staging node resolves through its row's drop
// step: a two_robot swap drops its bin at the cell's inbound staging node on
// the way and picks it up again from there.
//
// Scar: the resolver matched on the junction's dest_node, which is never the
// staging node, so the bin was never recorded at staging, the order's own next
// pickup had nothing to pick, and on the lane-stress rig orders sat at their
// wait holding an AMR from the first minute of the run to the end.
//
// MUTATION (fires): resolve by matching a junction row whose dest_node equals
// the location, and the bin is never recorded at staging.
func TestHandleStoreBlockCompleted_StagingDropResolvesThroughItsRow(t *testing.T) {
	t.Parallel()

	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())

	staging := sd.StorageNode // stands in for the cell's inbound staging slot
	lineNode := sd.LineNode

	ord := &orders.Order{
		EdgeUUID: "staging-drop-1", StationUID: "line-1",
		OrderType: dispatch.OrderTypeComplex, Status: dispatch.StatusInTransit,
		SourceNode: lineNode.Name, DeliveryNode: lineNode.Name, ProcessNode: lineNode.Name,
		PayloadDesc: "swap",
		StepsJSON:   `[{"action":"pickup","node":"` + lineNode.Name + `"},{"action":"dropoff","node":"` + staging.Name + `"},{"action":"pickup","node":"` + staging.Name + `"},{"action":"dropoff","node":"` + lineNode.Name + `"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(ord), "create complex order")

	var transitID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM nodes WHERE name='_TRANSIT'`).Scan(&transitID),
		"lookup _TRANSIT")
	carried := testdb.CreateBinAtNode(t, db, sd.Payload.Code, transitID, "CARRIER-STAGED")
	testdb.ClaimBinForTest(t, db, carried.ID, ord.ID)

	// The rows as the walk writes them: the cart set down at staging (step 1),
	// and re-lifted there for the line (steps 2 and 3).
	testdb.SeedCartRow(t, db, ord.ID, carried.ID, 0, 1)
	testdb.SeedCartRow(t, db, ord.ID, carried.ID, 2, 3)

	eng.handleStoreBlockCompleted(BlockCompletedEvent{
		OrderID: ord.ID, BlockID: "staging-drop-1-b3",
		Location: staging.Name, BinTask: "JackUnload",
	})

	testdb.RequireBinAtNode(t, db, carried.ID, staging.ID)
}

// TestHandleStoreBlockCompleted_ASingleCartSetsDownThroughItsRow is the same
// wedge reached from the other side.
//
// The allocator wrote junction rows only for MULTI-bin orders, so a single-bin
// complex order had none, and the dropoff half exited at len(rows)==0 and the
// store was never recorded. Every order that carries a cart has its row now.
//
// Measured: order 1 on the same run — bin 5, claimed by order 1, zero junction
// rows, staged holding an AMR for the whole soak.
func TestHandleStoreBlockCompleted_ASingleCartSetsDownThroughItsRow(t *testing.T) {
	t.Parallel()

	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())

	staging := sd.StorageNode
	lineNode := sd.LineNode

	ord := &orders.Order{
		EdgeUUID: "single-bin-1", StationUID: "line-1",
		OrderType: dispatch.OrderTypeComplex, Status: dispatch.StatusInTransit,
		SourceNode: lineNode.Name, DeliveryNode: lineNode.Name, ProcessNode: lineNode.Name,
		StepsJSON: `[{"action":"pickup","node":"` + lineNode.Name + `"},{"action":"dropoff","node":"` + staging.Name + `"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(ord), "create complex order")

	var transitID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM nodes WHERE name='_TRANSIT'`).Scan(&transitID),
		"lookup _TRANSIT")
	only := testdb.CreateBinAtNode(t, db, sd.Payload.Code, transitID, "CARRIER-ONLY")
	testdb.ClaimBinForTest(t, db, only.ID, ord.ID)
	testdb.SeedCartRow(t, db, ord.ID, only.ID, 0, 1) // its one cart's row

	eng.handleStoreBlockCompleted(BlockCompletedEvent{
		OrderID: ord.ID, BlockID: "single-bin-1-b3",
		Location: staging.Name, BinTask: "JackUnload",
	})

	testdb.RequireBinAtNode(t, db, only.ID, staging.ID)
}

// TestHandleStoreBlockCompleted_SkipsFinalDelivery verifies the final delivery
// dropoff is NOT recorded early here — it stays on the whole-order FINISHED
// path (handleOrderDelivered), which also ships the Edge OrderDelivered notice.
func TestHandleStoreBlockCompleted_SkipsFinalDelivery(t *testing.T) {
	t.Parallel()

	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())

	lineNode := sd.LineNode

	ord := &orders.Order{
		EdgeUUID:     "store-block-2",
		StationUID:   "line-1",
		OrderType:    dispatch.OrderTypeComplex,
		Status:       dispatch.StatusInTransit,
		SourceNode:   lineNode.Name,
		DeliveryNode: lineNode.Name,
		ProcessNode:  lineNode.Name,
		PayloadDesc:  "swap",
		StepsJSON:    `[{"action":"wait","node":"` + lineNode.Name + `"},{"action":"pickup","node":"` + lineNode.Name + `"},{"action":"dropoff","node":"STORE-X"},{"action":"pickup","node":"EMPTY-SRC"},{"action":"dropoff","node":"` + lineNode.Name + `"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(ord), "create complex order")

	binRetr := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "CARRIER-RETR2")
	testdb.ClaimBinForTest(t, db, binRetr.ID, ord.ID)
	testdb.SeedCartRow(t, db, ord.ID, binRetr.ID, 3, 4) // the retrieve leg

	// Dropoff at the FINAL delivery node — must be skipped here.
	eng.handleStoreBlockCompleted(BlockCompletedEvent{
		OrderID:  ord.ID,
		BlockID:  "store-block-2-b5",
		Location: lineNode.Name,
		BinTask:  "JackUnload",
	})

	// Untouched: still claimed, still at its source node (no early arrival).
	testdb.RequireBinAtNode(t, db, binRetr.ID, sd.StorageNode.ID)
	testdb.RequireBinClaimedBy(t, db, binRetr.ID, ord.ID)
}

// TestBinRoundTrip_IntermediateStoreThenFinalDelivery pins the whole journey a
// swap's carrier makes: picked, set down at staging, picked up again,
// delivered to the line. A store is not a handoff: the order is still
// responsible for the carrier and coming back for it, so it must not lose the
// bin by setting it down mid-plan.
//
// Scar: recording the intermediate store correctly broke the second half:
// ApplyArrival unclaimed the bin and the delivery's teleport guard refused it,
// so bins stopped stranding at staging and stranded at _TRANSIT instead.
func TestBinRoundTrip_IntermediateStoreThenFinalDelivery(t *testing.T) {
	t.Parallel()

	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())

	staging := sd.StorageNode // the cell's inbound staging slot
	lineNode := sd.LineNode

	ord := &orders.Order{
		EdgeUUID: "round-trip-1", StationUID: "line-1",
		OrderType: dispatch.OrderTypeComplex, Status: dispatch.StatusInTransit,
		SourceNode: lineNode.Name, DeliveryNode: lineNode.Name, ProcessNode: lineNode.Name,
		PayloadDesc: "swap",
		StepsJSON:   `[{"action":"pickup","node":"` + lineNode.Name + `"},{"action":"dropoff","node":"` + staging.Name + `"},{"action":"pickup","node":"` + staging.Name + `"},{"action":"dropoff","node":"` + lineNode.Name + `"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(ord), "create complex order")

	var transitID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM nodes WHERE name='_TRANSIT'`).Scan(&transitID),
		"lookup _TRANSIT")
	carried := testdb.CreateBinAtNode(t, db, sd.Payload.Code, transitID, "CARRIER-ROUNDTRIP")
	testdb.ClaimBinForTest(t, db, carried.ID, ord.ID)
	testdb.SeedCartRow(t, db, ord.ID, carried.ID, 0, 1) // set down at staging
	testdb.SeedCartRow(t, db, ord.ID, carried.ID, 2, 3) // re-lifted there for the line

	// Leg 1: the robot sets the bin down at staging, mid-plan.
	eng.handleStoreBlockCompleted(BlockCompletedEvent{
		OrderID: ord.ID, BlockID: "round-trip-1-b3",
		Location: staging.Name, BinTask: "JackUnload",
	})
	testdb.RequireBinAtNode(t, db, carried.ID, staging.ID)

	// The claim survives the set-down. Without this the delivery below is
	// refused as a teleport and the bin strands.
	testdb.RequireBinClaimedBy(t, db, carried.ID, ord.ID)

	// Leg 2: picked back up at staging (its second row) and delivered to the line.
	eng.handlePickupBlockCompleted(BlockCompletedEvent{
		OrderID: ord.ID, BlockID: "round-trip-1-b5",
		Location: staging.Name, BinTask: "JackLoad",
	})
	testdb.RequireBinAtNode(t, db, carried.ID, transitID)
	delivered, err := db.GetOrder(ord.ID)
	testutil.MustNoErr(t, err, "reload the order with its carts")
	eng.applyBinArrivalForOrder(delivered)

	// The bin reaches the line. It does not sit at _TRANSIT holding a carrier
	// out of circulation while the cell reads empty.
	testdb.RequireBinAtNode(t, db, carried.ID, lineNode.ID)
}

// TestResolvePickupBin_IntermediateRePickupTakesTheBinThatIsThere pins that a
// re-pickup names the cart standing there: a single_robot swap parks the fresh
// carrier at inbound staging (step 2) and collects it at step 6, and parks the
// spent one at outbound staging (step 5) and collects it at step 8; each
// re-lift has its own row (domain.Lifts). The step-6 pickup must move the
// fresh carrier to _TRANSIT and leave the spent one where it is.
//
// Scar: with no row for a re-lift, the fallback named order.BinID wherever it
// was, so the spent carrier went onto the line with its own count, the line
// read empty from step 8, and both single_robot cells of the demo plant wedged
// within three minutes of every seeded run.
func TestResolvePickupBin_IntermediateRePickupTakesTheBinThatIsThere(t *testing.T) {
	t.Parallel()

	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())

	inbound := &nodes.Node{Name: "REPICK-IN-STAGING", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(inbound), "create inbound staging")
	outbound := &nodes.Node{Name: "REPICK-OUT-STAGING", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(outbound), "create outbound staging")

	ord := &orders.Order{
		EdgeUUID: "repickup-1",
		// StationID deliberately blank: this case is about bin resolution, and a
		// station would pull the Edge BinPickedUp notify into it.
		OrderType: dispatch.OrderTypeComplex, Status: dispatch.StatusInTransit,
		SourceNode: sd.StorageNode.Name, DeliveryNode: sd.StorageNode.Name,
		ProcessNode: sd.LineNode.Name, PayloadDesc: "single_robot swap",
		StepsJSON: `[{"action":"pickup","node":"` + sd.StorageNode.Name + `"},{"action":"dropoff","node":"` + inbound.Name + `"},` +
			`{"action":"wait","node":"` + sd.LineNode.Name + `"},{"action":"pickup","node":"` + sd.LineNode.Name + `"},` +
			`{"action":"dropoff","node":"` + outbound.Name + `"},{"action":"pickup","node":"` + inbound.Name + `"},` +
			`{"action":"dropoff","node":"` + sd.LineNode.Name + `"},{"action":"pickup","node":"` + outbound.Name + `"},` +
			`{"action":"dropoff","node":"` + sd.StorageNode.Name + `"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(ord), "create swap order")

	// The state at step 6: both carriers parked, both still claimed by the leg.
	fresh := testdb.CreateBinAtNode(t, db, sd.Payload.Code, inbound.ID, "CARRIER-FRESH")
	spent := testdb.CreateBinAtNode(t, db, sd.Payload.Code, outbound.ID, "CARRIER-SPENT")
	testdb.ClaimBinForTest(t, db, fresh.ID, ord.ID)
	testdb.ClaimBinForTest(t, db, spent.ID, ord.ID)

	// The rows as the walk writes them: each carrier's first lift and its
	// re-lift at the staging node it was parked on.
	testdb.SeedCartRow(t, db, ord.ID, fresh.ID, 0, 1)
	testdb.SeedCartRow(t, db, ord.ID, spent.ID, 3, 4)
	testdb.SeedCartRow(t, db, ord.ID, fresh.ID, 5, 6)
	testdb.SeedCartRow(t, db, ord.ID, spent.ID, 7, 8)

	// Step 6: collect the fresh carrier from inbound staging.
	eng.handlePickupBlockCompleted(BlockCompletedEvent{
		OrderID: ord.ID, BlockID: "repickup-1-b7",
		Location: inbound.Name, BinTask: "JackLoad",
	})

	var transitID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM nodes WHERE name='_TRANSIT'`).Scan(&transitID),
		"lookup _TRANSIT")

	testdb.RequireBinAtNode(t, db, fresh.ID, transitID)
	testdb.RequireBinAtNode(t, db, spent.ID, outbound.ID)
}

// TestResolvePickupBin_ASingleCartLiftsThroughItsRow pins the lift of a
// single-cart order with no claim registered: its row names the cart, and the
// cart standing at the pickup is lifted — the shape
// TestHandleStoreBlockCompleted_ASingleCartSetsDownThroughItsRow describes from
// the dropoff side. (The orders.bin_id fallback that answered this is gone.)
func TestResolvePickupBin_ASingleCartLiftsThroughItsRow(t *testing.T) {
	t.Parallel()

	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())

	ord := &orders.Order{
		EdgeUUID:  "repickup-fallback-1",
		OrderType: dispatch.OrderTypeComplex, Status: dispatch.StatusInTransit,
		SourceNode: sd.StorageNode.Name, DeliveryNode: sd.LineNode.Name,
		ProcessNode: sd.LineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(ord), "create order")

	only := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "CARRIER-FALLBACK")
	testdb.SeedCartRow(t, db, ord.ID, only.ID, 0, 1)
	// Deliberately NOT claimed: nothing but its row names it.

	eng.handlePickupBlockCompleted(BlockCompletedEvent{
		OrderID: ord.ID, BlockID: "repickup-fallback-1-b2",
		Location: sd.StorageNode.Name, BinTask: "JackLoad",
	})

	var transitID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM nodes WHERE name='_TRANSIT'`).Scan(&transitID),
		"lookup _TRANSIT")
	testdb.RequireBinAtNode(t, db, only.ID, transitID)
}

// TestHandleStoreBlockCompleted_IntermediateDropoffCarriesRealFromNode pins
// the From side of the intermediate-dropoff BinUpdatedEvent: the bin leaves
// _TRANSIT, a real node, and the event says so; 0 would be a sentinel a reader
// cannot tell from "emitter did not know". The lane gate, the one live reader
// of FromNodeID, resolves _TRANSIT to no lane, so the value changes no
// behaviour today, which is why it needs a pin.
//
// MUTATION: restore `FromNodeID: 0` at the emit site and this fails.
func TestHandleStoreBlockCompleted_IntermediateDropoffCarriesRealFromNode(t *testing.T) {
	t.Parallel()

	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())

	storeNode := sd.StorageNode
	lineNode := sd.LineNode

	ord := &orders.Order{
		EdgeUUID:     "store-from-1",
		StationUID:   "line-1",
		OrderType:    dispatch.OrderTypeComplex,
		Status:       dispatch.StatusInTransit,
		SourceNode:   lineNode.Name,
		DeliveryNode: lineNode.Name,
		ProcessNode:  lineNode.Name,
		PayloadDesc:  "swap",
		StepsJSON:    `[{"action":"pickup","node":"` + lineNode.Name + `"},{"action":"dropoff","node":"` + storeNode.Name + `"},{"action":"pickup","node":"EMPTY-SRC"},{"action":"dropoff","node":"` + lineNode.Name + `"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(ord), "create complex order")

	var transitID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM nodes WHERE name='_TRANSIT'`).Scan(&transitID),
		"lookup _TRANSIT")
	binStore := testdb.CreateBinAtNode(t, db, sd.Payload.Code, transitID, "CARRIER-FROM")
	testdb.ClaimBinForTest(t, db, binStore.ID, ord.ID)
	testdb.SeedCartRow(t, db, ord.ID, binStore.ID, 0, 1) // the store leg

	captured := make(chan BinUpdatedEvent, 4)
	eng.Events.SubscribeTypes(func(evt Event) {
		if p, ok := evt.Payload.(BinUpdatedEvent); ok {
			captured <- p
		}
	}, EventBinUpdated)

	eng.handleStoreBlockCompleted(BlockCompletedEvent{
		OrderID:  ord.ID,
		BlockID:  "store-from-1-b3",
		Location: storeNode.Name,
		BinTask:  "JackUnload",
	})

	select {
	case ev := <-captured:
		if ev.Action != BinActionMoved {
			t.Fatalf("action = %q, want moved", ev.Action)
		}
		if ev.FromNodeID != transitID {
			t.Fatalf("FromNodeID = %d, want the real _TRANSIT node id %d — the bin "+
				"physically leaves _TRANSIT and 0 means nothing; see the emit site's header",
				ev.FromNodeID, transitID)
		}
		if ev.ToNodeID != storeNode.ID || ev.NodeID != storeNode.ID {
			t.Fatalf("To/Node = %d/%d, want %d — the dropoff lands at the store node",
				ev.ToNodeID, ev.NodeID, storeNode.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no BinUpdatedEvent fired for the intermediate dropoff")
	}
}

// TestHandleStoreBlockCompleted_AContainedPartAtAnInteriorDropIsHeld: an index
// press's Robot 1 takes the full to containment and goes on to fill the back,
// so the contained part lands at an interior drop, stored on its block and
// skipped by the finished path as already there. It is held where it lands,
// or the sourcing engine hands it straight back into production.
func TestHandleStoreBlockCompleted_AContainedPartAtAnInteriorDropIsHeld(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	eng := newTestEngine(t, db, simulator.New())
	hold, line := sd.StorageNode, sd.LineNode
	_, err := db.DB.Exec(`INSERT INTO style_claims (process_id, style_id, core_node_name, role, swap_mode, payload_code,
		outbound_destination, containment_destination) VALUES ('P-CH', 'S-CH', $1, 'produce', 'two_robot_press_index', $2, 'FG-CH', $3)`,
		line.Name, sd.Payload.Code, hold.Name)
	testutil.MustNoErr(t, err, "the press's claim routes containment")
	testutil.MustNoErr(t, db.SetPayloadContainment(sd.Payload.Code, "alert", "tester", true), "contain the part")

	ord := &orders.Order{
		EdgeUUID: "contained-interior", StationUID: "line-1", OrderType: dispatch.OrderTypeComplex,
		Status: dispatch.StatusInTransit, SourceNode: line.Name, DeliveryNode: "BACK-CH", ProcessNode: line.Name,
		PayloadCode: sd.Payload.Code,
		StepsJSON: `[{"action":"pickup","node":"` + line.Name + `"},{"action":"dropoff","node":"` + hold.Name +
			`"},{"action":"pickup","node":"EMPTY-SRC"},{"action":"dropoff","node":"BACK-CH"}]`,
	}
	testutil.MustNoErr(t, db.CreateOrder(ord), "Robot 1's leg")
	var transitID int64
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT id FROM nodes WHERE name='_TRANSIT'`).Scan(&transitID), "_TRANSIT")
	full := testdb.CreateBinAtNode(t, db, sd.Payload.Code, transitID, "CARRIER-CONTAINED")
	testdb.ClaimBinForTest(t, db, full.ID, ord.ID)
	testdb.SeedCartRow(t, db, ord.ID, full.ID, 0, 1)

	eng.handleStoreBlockCompleted(BlockCompletedEvent{OrderID: ord.ID, BlockID: "contained-interior-b2",
		Location: hold.Name, BinTask: "JackUnload"})

	testdb.RequireBinAtNode(t, db, full.ID, hold.ID)
	got, err := db.GetBin(full.ID)
	testutil.MustNoErr(t, err, "read the full back")
	if !got.QualityHold {
		t.Errorf("the contained part stands at containment %s with no hold: the sourcing engine can take it", hold.Name)
	}
}
