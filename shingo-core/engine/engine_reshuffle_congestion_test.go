//go:build docker

package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/payloads"
)

// TestBuriedRetrieve_NoShuffleSlot_WaitsThenReshuffles: a buried retrieve with
// nowhere to park its blockers waits for a shuffle slot, and does not fail. A
// lane with no free shuffle slot now is crowded, not broken: a slot frees the
// moment any other order releases one, and the scanner re-plans on its next
// pass. Failing the order would drop demand that only needed to wait.
//
// Scar: a sim run's buried retrieve failed terminally with "cannot plan
// reshuffle: need 1 slot, 0 available".
func TestBuriedRetrieve_NoShuffleSlot_WaitsThenReshuffles(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	// Lane of exactly 2 slots, both occupied (blocker at the mouth, target behind
	// it), and exactly 1 shuffle slot. No empty lane slot anywhere, so the shuffle
	// slot is the ONLY place a blocker could go.
	sc := testdb.SetupCompound(t, db, testdb.CompoundConfig{
		Prefix:      "NOSHUF",
		NumSlots:    2,
		NumShuffles: 1,
		TargetSlot:  2,
		TargetAge:   2 * time.Hour,
	})

	// Occupy the only shuffle slot → the reshuffle has nowhere to dig to.
	squatter := &bins.Bin{BinTypeID: sc.BinType.ID, Label: "NOSHUF-SQUAT", NodeID: &sc.ShuffleSlots[0].ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(squatter), "occupy the shuffle slot")

	eng := newTestEngine(t, db, simulator.New())
	eng.Dispatcher().HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{
		OrderUUID:    "buried-no-shuffle-slot",
		OrderType:    dispatch.OrderTypeRetrieve,
		PayloadCode:  sc.Payload.Code,
		SourceNode:   sc.Grp.Name,
		DeliveryNode: sc.LineNode.Name,
		Quantity:     1,
	})

	order := testdb.RequireOrder(t, db, "buried-no-shuffle-slot")
	if protocol.IsTerminal(order.Status) {
		t.Fatalf("order was TERMINALIZED (%q, %q) because no shuffle slot was free.\n"+
			"That is congestion, not a broken lane — a slot frees as soon as any other order "+
			"releases one. It must WAIT (D18-Q4 wait-not-fail; D79 rider, sim order 21).",
			order.Status, order.ErrorDetail)
	}
	if order.Status != dispatch.StatusQueued {
		t.Fatalf("status = %q, want %q (waiting for a shuffle slot)", order.Status, dispatch.StatusQueued)
	}

	// A shuffle slot frees — some other order cleared it.
	mustExec(t, db, `DELETE FROM bins WHERE id=$1`, squatter.ID)

	// The scanner replays. NOW the reshuffle is plannable, and the order that waited
	// gets its dig. This is the half that could not exist before the scanner could
	// plan on replay: waiting is only useful if someone tries again.
	for i := 0; i < 3; i++ {
		eng.RunFulfillmentScan()
	}

	order = testdb.RequireOrder(t, db, "buried-no-shuffle-slot")
	children, err := db.ListChildOrders(order.ID)
	testutil.MustNoErr(t, err, "list child orders")

	if order.Status != dispatch.StatusReshuffling || len(children) == 0 {
		t.Fatalf("after a shuffle slot freed: status = %q (%d children), want %q with compound children.\n"+
			"queue_reason = %q\nThe order waited correctly but never got re-planned.",
			order.Status, len(children), dispatch.StatusReshuffling, order.QueueReason)
	}
}

// TestOneLaneGroup_ABuriedPullWaitsForTheCartsInFront: a pull whose cart stands
// behind another cart in lane L1 of a group of two-slot lanes, every other slot
// full, through intake and the scanner. In a group whose only storage is that
// lane no dig can park its blockers, and the wait says what ends it: the carts
// in front leaving. A group with a second lane, or a direct slot, keeps
// "Rearranging". The cause and the park are the same in every row. A full
// pull's cart is the part's, behind another part's; an empty pull's is a
// 40-tote empty, five layers of the type's 8, behind a 26, and its wait names
// an empty bin, not the part.
func TestOneLaneGroup_ABuriedPullWaitsForTheCartsInFront(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, prefix string
		lanes        int
		direct       bool   // a direct slot beside the lanes, full
		pull         string // "full", "complex" or "empty"
		oneLane      bool   // the sentence a one-lane group's wait says
	}{
		{"one lane, a full pull", "OLW1", 1, false, "full", true},
		{"two lanes, a full pull", "OLW2", 2, false, "full", false},
		{"one lane and a direct slot, a full pull", "OLWD", 1, true, "full", false},
		{"one lane, a complex pull", "OLWC", 1, false, "complex", true},
		{"one lane, an empty asked by height", "OLWE", 1, false, "empty", true},
		{"two lanes, an empty asked by height", "OLWF", 2, false, "empty", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			group, lane, line, part, other := tc.prefix+"-GRP", tc.prefix+"-L1", tc.prefix+"-LINE",
				tc.prefix+"-P", tc.prefix+"-OTHER"
			for _, code := range []string{part, other} {
				testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: code}), "payload "+code)
			}
			testutil.MustNoErr(t, nodes.Create(db.DB, &nodes.Node{Name: line, Enabled: true}), "line")
			grpID, err := nodes.CreateGroup(db.DB, group)
			testutil.MustNoErr(t, err, "group")
			testdb.MarkGroup(t, db, grpID)
			var front, deep *nodes.Node
			for l := 1; l <= tc.lanes; l++ {
				laneID, err := nodes.AddLane(db.DB, grpID, fmt.Sprintf("%s-L%d", tc.prefix, l))
				testutil.MustNoErr(t, err, "lane")
				for depth := 1; depth <= 2; depth++ {
					depth := depth
					s := &nodes.Node{Name: fmt.Sprintf("%s-L%d-S%d", tc.prefix, l, depth), Enabled: true,
						ParentID: &laneID, Depth: &depth}
					testutil.MustNoErr(t, db.CreateNode(s), "slot")
					switch {
					case l > 1:
						createTestBinAtNode(t, db, other, s.ID, s.Name+"-CART")
					case depth == 1:
						front = s
					default:
						deep = s
					}
				}
			}
			if tc.direct {
				one := 1
				d := &nodes.Node{Name: tc.prefix + "-D1", Enabled: true, ParentID: &grpID, Depth: &one}
				testutil.MustNoErr(t, db.CreateNode(d), "direct slot")
				createTestBinAtNode(t, db, other, d.ID, d.Name+"-CART")
			}
			if tc.pull == "empty" {
				mustExec(t, db, `UPDATE payloads SET tote_layers = 5, uop_per_tote = 10 WHERE code = $1`, part)
				var btID int64
				testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code, totes_per_layer) VALUES ($1, 8)
					RETURNING id`, tc.prefix+"-TOTE").Scan(&btID), "tote type")
				mustExec(t, db, `INSERT INTO bins (bin_type_id, label, node_id, status, totes_on_cart)
					VALUES ($1, $2, $3, 'available', 40), ($1, $4, $5, 'available', 26)`,
					btID, deep.Name+"-EMPTY", deep.ID, front.Name+"-EMPTY", front.ID)
			} else {
				createTestBinAtNode(t, db, part, deep.ID, deep.Name+"-CART")
				mustExec(t, db, `UPDATE bins SET loaded_at = $1 WHERE node_id = $2`, time.Now().Add(-2*time.Hour), deep.ID)
				createTestBinAtNode(t, db, other, front.ID, front.Name+"-CART")
			}

			eng := newTestEngine(t, db, simulator.New())
			uuid := strings.ToLower(tc.prefix) + "-pull"
			switch tc.pull {
			case "complex":
				eng.Dispatcher().HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
					OrderUUID: uuid, PayloadCode: part, Quantity: 1,
					Steps: []protocol.ComplexOrderStep{
						{Action: protocol.ActionPickup, Node: group},
						{Action: protocol.ActionDropoff, Node: line},
					},
				})
			default:
				req := &protocol.OrderRequest{OrderUUID: uuid, OrderType: dispatch.OrderTypeRetrieve,
					PayloadCode: part, SourceNode: group, DeliveryNode: line, Quantity: 1}
				if tc.pull == "empty" {
					req.OrderType, req.Want = protocol.OrderTypeRetrieveEmpty, protocol.Layers(5)
				}
				eng.Dispatcher().HandleOrderRequest(testEnvelope(), req)
			}
			eng.RunFulfillmentScan()

			o := testdb.RequireOrder(t, db, uuid)
			wanted := part
			if tc.pull == "empty" {
				wanted = "an empty bin" // the part names what the empty is for, not what it waits for
			}
			want := fmt.Sprintf("Rearranging lane %s to reach %s", lane, wanted)
			if tc.oneLane {
				want = fmt.Sprintf("Waiting for the carts in front of %s in lane %s to leave", wanted, lane)
			}
			if o.QueueReason != want {
				t.Errorf("the pull's wait reads %q, want %q: in a group whose only storage is one lane no dig "+
					"can park, so the wait is for the carts in front to leave; any other group digs",
					o.QueueReason, want)
			}
			if o.Status != dispatch.StatusQueued || o.QueueCode != string(protocol.QueueStorageRearranging) ||
				o.QueueCause != string(dispatch.CauseNoShuffleSlot) {
				t.Errorf("the pull is %s under %s / %q, want %s under %s / %q: the words change, the wait does not",
					o.Status, o.QueueCode, o.QueueCause, dispatch.StatusQueued,
					protocol.QueueStorageRearranging, dispatch.CauseNoShuffleSlot)
			}
		})
	}
}
