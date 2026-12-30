//go:build docker

package engine

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/comingvectors"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// Two plain retrieves to one kept spot, back to back, as an older Edge sends
// them (this one asks Core to keep the spot, spare.keep). The spot is a
// parentless staging node, so nothing reserves it for a plain order; what keeps
// the second off the first is the dropoff gate, which counts an order delivering
// there that holds a claimed bin. The first is dispatched; the second waits
// waiting_for_slot until the spot is clear again.
func TestTwoRefillsForOneSpot_TheSecondWaitsForTheFirst(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	spot := &nodes.Node{Name: "KS-SPOT-CORE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(spot), "spot")
	createTestBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "KS-REFILL-1")
	other := &nodes.Node{Name: "KS-MARKET-2", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(other), "second source")
	createTestBinAtNode(t, db, sd.Payload.Code, other.ID, "KS-REFILL-2")

	eng := newTestEngine(t, db, simulator.New())
	for _, uuid := range []string{"ks-refill-a", "ks-refill-b"} {
		eng.Dispatcher().HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{
			OrderUUID: uuid, OrderType: dispatch.OrderTypeRetrieve, PayloadCode: sd.Payload.Code,
			DeliveryNode: spot.Name, Quantity: 1,
		})
	}

	a := testdb.RequireOrder(t, db, "ks-refill-a")
	b := testdb.RequireOrder(t, db, "ks-refill-b")
	if a.VendorOrderID == "" || testdb.OnlyCart(t, a) == nil {
		t.Fatalf("the first refill did not go: status %q (%s)", a.Status, a.QueueCause)
	}
	if b.VendorOrderID != "" || !protocol.IsAcquiring(b.Status) {
		t.Fatalf("the second refill went while the first is bound for the spot: status %q vendor %q", b.Status, b.VendorOrderID)
	}
	if b.QueueCode != string(protocol.QueueWaitingForSlot) {
		t.Errorf("the second waits under %q (%s), want %q", b.QueueCode, b.QueueCause, protocol.QueueWaitingForSlot)
	}
	n, err := orders.CountInFlightByDeliveryNode(db.DB, spot.Name)
	testutil.MustNoErr(t, err, "gate count")
	if n != 1 {
		t.Errorf("%d orders hold a bin bound for the spot, want 1", n)
	}
}

// TestASwapStagingAtTheSpotAndARefillOfIt_OnlyOneIsSent: a swap that sets its
// new bin down at the spot on the way through (a 2-Robot supply, a 1-Robot
// Swap's one order) and a plain refill of the same spot, stock in the market
// for both. Whichever is sent first, the second should wait until the spot is
// clear: a robot sent to a spot another robot is bringing a bin to has nowhere
// to set its own down.
func TestASwapStagingAtTheSpotAndARefillOfIt_OnlyOneIsSent(t *testing.T) {
	t.Parallel()
	const swapUUID, evacUUID, refillUUID = "ks-swap", "ks-evac", "ks-refill"
	for _, mode := range []protocol.SwapMode{protocol.SwapModeTwoRobot, protocol.SwapModeSingleRobot} {
		for _, first := range []string{swapUUID, refillUUID} {
			t.Run(string(mode)+"/"+first+" first", func(t *testing.T) {
				t.Parallel()
				db := testDB(t)
				sd := testdb.SetupStandardData(t, db)
				at := map[string]*nodes.Node{}
				for _, name := range []string{"KS-SPOT", "KS-MKT-1", "KS-MKT-2", "KS-OUTSTG", "KS-DEST"} {
					at[name] = &nodes.Node{Name: name, Enabled: true}
					testutil.MustNoErr(t, db.CreateNode(at[name]), "node "+name)
				}
				line := sd.LineNode
				createTestBinAtNode(t, db, sd.Payload.Code, line.ID, "KS-OLD")
				createTestBinAtNode(t, db, sd.Payload.Code, at["KS-MKT-1"].ID, "KS-NEW-1")
				createTestBinAtNode(t, db, sd.Payload.Code, at["KS-MKT-2"].ID, "KS-NEW-2")
				eng := newTestEngine(t, db, simulator.New())

				stagedAt := func(node string) protocol.ComplexOrderStep {
					return protocol.ComplexOrderStep{Action: protocol.ActionDropoff, Node: node, ExclusiveSlot: true}
				}
				send := map[string]func(){
					refillUUID: func() {
						eng.Dispatcher().HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{
							OrderUUID: refillUUID, OrderType: dispatch.OrderTypeRetrieve, PayloadCode: sd.Payload.Code,
							SourceNode: "KS-MKT-2", DeliveryNode: "KS-SPOT", Quantity: 1,
						})
					},
					// The steps the station's builders make (shingo-edge swap.twoRobot,
					// swap.singleRobot).
					swapUUID: func() {
						if mode == protocol.SwapModeTwoRobot {
							pinSwapLegs(&pinRig{t: t, eng: eng}, sd.Payload.Code, line.Name, swapUUID, evacUUID,
								[]protocol.ComplexOrderStep{pinPick("KS-MKT-1"), stagedAt("KS-SPOT"),
									pinStationWait("KS-SPOT"), pinPick("KS-SPOT"), pinDrop(line.Name)},
								[]protocol.ComplexOrderStep{pinStationWait(line.Name), pinPick(line.Name), pinDrop("KS-DEST")})
							return
						}
						eng.Dispatcher().HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
							OrderUUID: swapUUID, PayloadCode: sd.Payload.Code, Quantity: 1, ProcessNode: line.Name,
							Steps: []protocol.ComplexOrderStep{pinPick("KS-MKT-1"), stagedAt("KS-SPOT"),
								pinStationWait(line.Name), pinPick(line.Name), stagedAt("KS-OUTSTG"),
								pinPick("KS-SPOT"), pinDrop(line.Name), pinPick("KS-OUTSTG"), pinDrop("KS-DEST")},
						})
					},
				}
				second := map[string]string{swapUUID: refillUUID, refillUUID: swapUUID}[first]

				send[first]()
				if o := testdb.RequireOrder(t, db, first); o.VendorOrderID == "" {
					t.Fatalf("fixture: %s did not go: status %q (%s: %s)", first, o.Status, o.QueueCause, o.QueueReason)
				}
				send[second]()
				for range 3 {
					eng.RunFulfillmentScan()
				}

				if n, err := db.CountBinsByNode(at["KS-SPOT"].ID); err != nil || n != 0 {
					t.Fatalf("fixture: %d bin(s) at the spot (%v), want none: the first robot is still on its way", n, err)
				}
				a, b := testdb.RequireOrder(t, db, first), testdb.RequireOrder(t, db, second)
				if b.VendorOrderID != "" {
					t.Fatalf("two robots are bringing a bin to KS-SPOT: %s (status %q, bins %v) was still on its way "+
						"when %s was sent (status %q, bins %v)",
						first, a.Status, testdb.CartRowBins(t, db, a.ID), second, b.Status, testdb.CartRowBins(t, db, b.ID))
				}
				if b.QueueCode != string(protocol.QueueWaitingForSlot) || !protocol.IsAcquiring(b.Status) {
					t.Errorf("%s is %q under %q (%s), want it waiting for the spot", second, b.Status, b.QueueCode, b.QueueCause)
				}
			})
		}
	}
}

// TestASwapsOwnLegsDoNotHoldEachOther: a swap never waits at the dropoff gate on its own leg or its
// own partner. Every swap the Edge builds (the coming vectors: normal and changeover, each swap type,
// the index refill on either robot) goes whole in one pass, whichever leg Core reads first. And a leg
// that has to ask again while the pair is under way (the fleet refused its create) is not refused for
// a bin its partner, or it, is bringing, at any step the partner has reached.
// MUTATION: count the asker in CountInFlightByDeliveryNodeExcluding; every swap's legs are refused by
// their own bins.
// cost: 17 leaves, each its own cloned database: the gate counts orders in SQL, and a stub's count
// would be the test's own answer.
func TestASwapsOwnLegsDoNotHoldEachOther(t *testing.T) {
	t.Parallel()
	cases, err := comingvectors.Cases()
	testutil.MustNoErr(t, err, "the vectors")
	swaps := map[string][][]protocol.ComplexOrderStep{}
	for _, c := range cases {
		// One role: a produce swap's legs stop at the same nodes.
		if protocol.OrderType(c.OrderType) != protocol.OrderTypeComplex || !strings.Contains(c.Name, "/consume/") {
			continue
		}
		var steps []protocol.ComplexOrderStep
		testutil.MustNoErr(t, json.Unmarshal(c.Steps, &steps), c.Name)
		for i := range steps {
			steps[i].PayloadCode = "" // one part here, so a changeover's fetch names the order's
		}
		name := c.Name[:strings.LastIndex(c.Name, "/")]
		swaps[name] = append(swaps[name], steps)
	}
	// Sequential's second order, which the Edge makes at the release of the first.
	seq := "sequential/consume/steady"
	swaps[seq] = append(swaps[seq], []protocol.ComplexOrderStep{pinPick("IN"), pinDrop("LINE")})
	if len(swaps) != 10 {
		t.Fatalf("fixture: %d swaps in the vectors, want 10: five shapes, normal and changeover", len(swaps))
	}

	for name, asSent := range swaps {
		for _, first := range []int{0, 1}[:len(asSent)] {
			legs := slices.Clone(asSent)
			if first == 1 {
				slices.Reverse(legs)
			}
			t.Run(fmt.Sprintf("%s/leg %d first", name, first), func(t *testing.T) {
				t.Parallel()
				db := testDB(t)
				sd := testdb.SetupStandardData(t, db)
				node := func(name string, typeID *int64, bins ...string) {
					n := &nodes.Node{Name: name, Enabled: true, NodeTypeID: typeID}
					testutil.MustNoErr(t, db.CreateNode(n), "node "+name)
					for _, b := range bins {
						createTestBinAtNode(t, db, sd.Payload.Code, n.ID, b)
					}
				}
				node("LINE", nil, "OLD")
				node("B", nil, "ON-DECK")
				node("IN-STG", nil)
				node("OUT-STG", nil)
				node("IN", nil, "NEW-1", "NEW-2")
				node("OUT", sd.StorageNode.NodeTypeID) // a storage spot, so a last drop there asks the gate
				eng := newTestEngine(t, db, simulator.New())
				uuids := []string{"own-a", "own-b"}[:len(legs)]
				for i, steps := range legs {
					sibling := ""
					if len(legs) == 2 && name != seq {
						sibling = uuids[1-i]
					}
					eng.Dispatcher().HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
						OrderUUID: uuids[i], PayloadCode: sd.Payload.Code, Quantity: 1, ProcessNode: "LINE",
						SiblingOrderUUID: sibling, Steps: steps,
					})
				}
				eng.RunFulfillmentScan()
				sent := make([]*orders.Order, len(legs))
				for i, uuid := range uuids {
					if sent[i] = testdb.RequireOrder(t, db, uuid); sent[i].VendorOrderID == "" {
						t.Fatalf("leg %d (%v) did not go with its swap: %q under %q (%s)",
							i, legs[i], sent[i].Status, sent[i].QueueCause, sent[i].QueueReason)
					}
				}

				setsDown := func(steps []protocol.ComplexOrderStep) (at []string) {
					for _, s := range steps {
						if s.Action == protocol.ActionDropoff && !slices.Contains(at, s.Node) {
							at = append(at, s.Node)
						}
					}
					return at
				}
				for i := range legs {
					for _, n := range setsDown(legs[i]) {
						if c, err := orders.CountInFlightByDeliveryNode(db.DB, n); err != nil || c == 0 {
							t.Fatalf("fixture: leg %d is on its way to set a bin down on %s and nobody is counted (%v)", i, n, err)
						}
					}
				}
				for moving := range legs {
					for done := range len(legs[moving]) + 1 {
						testutil.MustNoErr(t, db.AdvanceOrderStepsDone(sent[moving].ID, done), "the robot moves on")
						for asks := range legs {
							for _, n := range setsDown(legs[asks]) {
								if blocked, block := dispatch.CheckDropoffCapacity(db, n, sent[asks].ID); blocked &&
									block.Cause == dispatch.CauseDropoffInflight {
									t.Errorf("leg %d asking for %s is refused (%s) by its own swap, %d steps into leg %d",
										asks, n, block.Cause, done, moving)
								}
							}
						}
					}
				}
			})
		}
	}
}
