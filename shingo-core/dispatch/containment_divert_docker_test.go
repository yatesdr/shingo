// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.

//go:build docker

package dispatch

import (
	"reflect"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch/binresolver"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

// containmentFixture builds the smallest plant the divert speaks: a producing
// process node whose claim routes PART-QC's containment to a hold node, the
// FG outbound the claim diverts FROM, and the containment flag on.
func containmentFixture(t *testing.T, db *store.DB) (prod, fgn, hold *nodes.Node) {
	t.Helper()
	testdb.SetupTestData(t, db)

	prod = &nodes.Node{Name: "PROD-QC", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(prod), "create process node")
	fgn = &nodes.Node{Name: "FGN-QC", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(fgn), "create FG outbound")
	hold = &nodes.Node{Name: "QC-HOLD", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(hold), "create containment node")

	_, err := db.DB.Exec(`INSERT INTO style_claims
		(process_id, style_id, core_node_name, role, swap_mode, payload_code,
		 containment_destination, outbound_destination)
		VALUES ('P-QC', 'S-QC', 'PROD-QC', 'produce', 'auto', 'PART-QC', 'QC-HOLD', 'FGN-QC')`)
	testutil.MustNoErr(t, err, "seed containment-routed claim")

	testutil.MustNoErr(t, db.SetPayloadContainment("PART-QC", "quality alert", "tester", true),
		"activate containment")
	return prod, fgn, hold
}

// containmentOrder inserts a complex order that brings a cart to the press and
// takes the press's own cart to the FG outbound, with steps persisted so the
// re-point patches them.
func containmentOrder(t *testing.T, db *store.DB, uuid, fgnName, prodName string, binID *int64) *orders.Order {
	t.Helper()
	o := &orders.Order{
		EdgeUUID: uuid, StationUID: "test", OrderType: protocol.OrderTypeRetrieve, Status: "staged",
		Quantity: 1, SourceNode: "SRC-QC", DeliveryNode: fgnName, PayloadCode: "PART-QC",
		ProcessNode: prodName,
		StepsJSON: `[{"action":"pickup","node":"SRC-QC"},{"action":"dropoff","node":"` + prodName + `"},` +
			`{"action":"pickup","node":"` + prodName + `"},{"action":"dropoff","node":"` + fgnName + `"}]`,
	}
	if binID != nil {
		o.HoldFromBirth(*binID)
	}
	if err := db.CreateOrder(o); err != nil {
		t.Fatalf("create order %s: %v", uuid, err)
	}
	return o
}

// containmentSteps is the resolved shape of that plan: an interior dropoff at
// the process node, and the FG-bound leg of the cart lifted there, which the
// divert scopes against.
func containmentSteps(fgnName, prodName string) []resolvedStep {
	return []resolvedStep{
		{Action: protocol.ActionPickup, Node: "SRC-QC"},
		{Action: protocol.ActionDropoff, Node: prodName},
		{Action: protocol.ActionPickup, Node: prodName},
		{Action: protocol.ActionDropoff, Node: fgnName},
	}
}

// TestPlaceForContainment_MultiCartDropFollowsThePlan pins the cart half of the
// divert. A multi-cart order's carts land at their drop steps' nodes, read
// from the plan, so re-pointing the plan's final dropoff re-points the cart
// set down there with it, and the cart bound for the interior consuming node
// stays put. There is no second record to keep in step.
func TestPlaceForContainment_MultiCartDropFollowsThePlan(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, fgn, hold := containmentFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	fgBin := makeLoaderBin(t, db, "PART-QC", fgn.ID, "qc-fg-bin", 4, time.Now().UTC())
	cellBin := makeLoaderBin(t, db, "PART-QC", fgn.ID, "qc-cell-bin", 4, time.Now().UTC())

	o := containmentOrder(t, db, "qc-multi-1", fgn.Name, "PROD-QC", &fgBin.ID)
	testutil.MustNoErr(t, db.ReplaceOrderBins(o.ID, []orders.OrderBinRow{
		{BinID: cellBin.ID, PickStep: 0, DropStep: 1},
		{BinID: fgBin.ID, PickStep: 2, DropStep: 3},
	}), "seed the carts")

	if st := d.placeForContainment(o, containmentSteps(fgn.Name, "PROD-QC")); st != nil {
		t.Fatalf("divert parked instead of re-pointing: %+v", st)
	}

	got, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload order")
	if got.DeliveryNode != hold.Name {
		t.Fatalf("DeliveryNode = %q, want %q", got.DeliveryNode, hold.Name)
	}
	want := map[int64][]string{fgBin.ID: {hold.Name}, cellBin.ID: {"PROD-QC"}}
	if drops := testdb.CartDropNodes(t, db, o.ID); !reflect.DeepEqual(drops, want) {
		t.Errorf("the carts set down at %v, want %v", drops, want)
	}
	if want := `[{"action":"pickup","node":"SRC-QC"},{"action":"dropoff","node":"PROD-QC"},{"action":"pickup","node":"PROD-QC"},{"action":"dropoff","node":"QC-HOLD"}]`; got.StepsJSON != want {
		t.Errorf("StepsJSON = %s\nwant          %s", got.StepsJSON, want)
	}

	// Replay: the order row is already re-pointed and nothing moves.
	if st := d.placeForContainment(got, containmentSteps(fgn.Name, "PROD-QC")); st != nil {
		t.Fatalf("replay parked: %+v", st)
	}
	if drops := testdb.CartDropNodes(t, db, o.ID); !reflect.DeepEqual(drops, want) {
		t.Errorf("after replay the carts set down at %v, want %v", drops, want)
	}
}

// TestPlaceForContainment_SingleBinRepoints pins the plain shape: a single-cart
// FG leg re-points, and its one cart's set-down follows the plan.
func TestPlaceForContainment_SingleBinRepoints(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, fgn, hold := containmentFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	fgBin := makeLoaderBin(t, db, "PART-QC", fgn.ID, "qc-single-bin", 4, time.Now().UTC())
	o := &orders.Order{
		EdgeUUID: "qc-single-1", StationUID: "test", OrderType: protocol.OrderTypeRetrieve, Status: "staged",
		Quantity: 1, SourceNode: "SRC-QC", DeliveryNode: fgn.Name, PayloadCode: "PART-QC",
		ProcessNode: "PROD-QC",
		StepsJSON:   `[{"action":"pickup","node":"PROD-QC"},{"action":"dropoff","node":"` + fgn.Name + `"}]`,
	}
	o.HoldFromBirth(fgBin.ID)
	testutil.MustNoErr(t, db.CreateOrder(o), "the single-cart FG leg")
	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: "PROD-QC"},
		{Action: protocol.ActionDropoff, Node: fgn.Name},
	}

	if st := d.placeForContainment(o, steps); st != nil {
		t.Fatalf("divert parked instead of re-pointing: %+v", st)
	}
	got, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload order")
	if got.DeliveryNode != hold.Name {
		t.Fatalf("DeliveryNode = %q, want %q", got.DeliveryNode, hold.Name)
	}
	if drops := testdb.CartDropNodes(t, db, o.ID); !reflect.DeepEqual(drops, map[int64][]string{fgBin.ID: {hold.Name}}) {
		t.Errorf("the one cart sets down at %v, want %s", drops, hold.Name)
	}
}

// TestPlaceForContainment_ScopeRefusal pins the scope check: a leg whose
// final dropoff is NOT the claim's FG outbound (the interior consuming
// dropoff, a swap return) passes through untouched.
func TestPlaceForContainment_ScopeRefusal(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, fgn, _ := containmentFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	o := containmentOrder(t, db, "qc-scope-1", fgn.Name, "PROD-QC", nil)
	steps := []resolvedStep{
		{Action: protocol.ActionPickup, Node: "SRC-QC"},
		{Action: protocol.ActionDropoff, Node: "PROD-QC"},
	}
	if st := d.placeForContainment(o, steps); st != nil {
		t.Fatalf("a non-FG leg parked: %+v", st)
	}
	got, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload order")
	if got.DeliveryNode != fgn.Name {
		t.Fatalf("DeliveryNode = %q, want untouched %q", got.DeliveryNode, fgn.Name)
	}
}

// TestPlaceForContainment_AGroupOutboundIsDiverted: a claim whose outbound is a
// group. By the divert, the group re-resolve has put one of its slots on the
// drop and stamped the group on it; the drop is the outbound as it was asked
// for, so the press's carrier goes to containment.
func TestPlaceForContainment_AGroupOutboundIsDiverted(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, _, hold := containmentFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	grp, err := db.CreateNodeGroup("FG-QC-GRP")
	testutil.MustNoErr(t, err, "the FG group")
	testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: "FG-QC-GRP-1", Enabled: true, ParentID: &grp}), "its slot")
	_, err = db.DB.Exec(`UPDATE style_claims SET outbound_destination = 'FG-QC-GRP' WHERE core_node_name = 'PROD-QC'`)
	testutil.MustNoErr(t, err, "the claim's outbound is the group")
	steps := []resolvedStep{rlWait("PROD-QC", WaitKindStation), {Action: protocol.ActionPickup, Node: "PROD-QC"},
		{Action: protocol.ActionDropoff, Node: "FG-QC-GRP-1", Group: "FG-QC-GRP"}}
	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID, o.OrderType, o.Status = "qc-group-1", "test", OrderTypeComplex, StatusPending
		o.ProcessNode, o.DeliveryNode, o.PayloadCode = "PROD-QC", "FG-QC-GRP-1", "PART-QC"
		o.StepsJSON = string(mustJSON(t, steps))
	})

	if st := d.placeForContainment(o, steps); st != nil {
		t.Fatalf("the divert parked: %+v", st)
	}
	if steps[2].Node != hold.Name {
		t.Errorf("the press's carrier goes to %q, want containment %s", steps[2].Node, hold.Name)
	}
	if got := prReload(t, db, o.ID); got.DeliveryNode != hold.Name {
		t.Errorf("DeliveryNode = %q, want containment %s", got.DeliveryNode, hold.Name)
	}
}

// TestPlaceForContainment_RobotOneDivertsTheFullNotItsRefill: an index press's
// Robot 1 takes the full to finished goods and brings the back its refill, so
// its plan's last drop is the back position. The full is diverted; the refill
// still goes to the back, and the order still ends there.
func TestPlaceForContainment_RobotOneDivertsTheFullNotItsRefill(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, fgn, hold := containmentFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	steps := []resolvedStep{rlWait("PROD-QC", WaitKindStation), {Action: protocol.ActionPickup, Node: "PROD-QC"},
		{Action: protocol.ActionDropoff, Node: fgn.Name}, {Action: protocol.ActionPickup, Node: "SRC-QC"},
		{Action: protocol.ActionDropoff, Node: "PROD-QC-BACK"}}
	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID, o.OrderType, o.Status = "qc-r1-1", "test", OrderTypeComplex, StatusPending
		o.ProcessNode, o.DeliveryNode, o.PayloadCode = "PROD-QC", "PROD-QC-BACK", "PART-QC"
		o.StepsJSON = string(mustJSON(t, steps))
	})

	if st := d.placeForContainment(o, steps); st != nil {
		t.Fatalf("the divert parked: %+v", st)
	}
	if steps[2].Node != hold.Name || steps[4].Node != "PROD-QC-BACK" {
		t.Errorf("the full goes to %q and the refill to %q, want %s and the back", steps[2].Node, steps[4].Node, hold.Name)
	}
	if got := prReload(t, db, o.ID); got.DeliveryNode != "PROD-QC-BACK" {
		t.Errorf("DeliveryNode = %q, want the back still: an interior drop moves in the plan alone", got.DeliveryNode)
	}
}

// TestPlaceForContainment_FlagOff_NoDivert pins the flag guard: with the
// payload's containment deactivated nothing re-points, not even an order
// whose claim carries a route.
func TestPlaceForContainment_FlagOff_NoDivert(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, fgn, _ := containmentFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	testutil.MustNoErr(t, db.SetPayloadContainment("PART-QC", "alert cleared", "tester", false),
		"deactivate containment")

	o := containmentOrder(t, db, "qc-flagoff-1", fgn.Name, "PROD-QC", nil)
	if st := d.placeForContainment(o, containmentSteps(fgn.Name, "PROD-QC")); st != nil {
		t.Fatalf("a flag-off divert parked: %+v", st)
	}
	got, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload order")
	if got.DeliveryNode != fgn.Name {
		t.Fatalf("DeliveryNode = %q, want untouched %q", got.DeliveryNode, fgn.Name)
	}
}

// TestPlaceForContainment_APlainMoveToFGIsDiverted: the press's plain move of
// its finished carrier to the claim's outbound (the produce release, the
// clear, SEND BACK) is diverted to containment as the multi-step leg is, when
// it names its press: the press's claim is the route. A move naming no press
// (an Edge older than protocol.OrderRequest.ProcessNode) has no claim to read
// the route from and keeps its drop, as it did.
func TestPlaceForContainment_APlainMoveToFGIsDiverted(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	prod, fgn, hold := containmentFixture(t, db)
	testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: "PART-QC", UOPCapacity: 4}), "the part")
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

	move := func(uuid, press string) *orders.Order {
		t.Helper()
		bin := makeLoaderBin(t, db, "PART-QC", prod.ID, uuid+"-bin", 4, time.Now().UTC())
		d.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: uuid, OrderType: OrderTypeMove,
			PayloadCode: "PART-QC", SourceNode: prod.Name, DeliveryNode: fgn.Name, ProcessNode: press,
			BinID: bin.ID, Quantity: 1})
		o := testdb.RequireOrder(t, db, uuid)
		if o.Status == protocol.StatusFailed {
			t.Fatalf("%s failed: %s", uuid, o.ErrorDetail)
		}
		return o
	}
	if o := move("qc-plain-blank", ""); o.DeliveryNode != fgn.Name {
		t.Errorf("naming no press: the move goes to %q, want its authored %s", o.DeliveryNode, fgn.Name)
	}
	if o := move("qc-plain-press", prod.Name); o.DeliveryNode != hold.Name {
		t.Errorf("naming its press: the move goes to %q, want containment %s", o.DeliveryNode, hold.Name)
	}
}

// TestPartialHome_GroupHomeTakesAFreeWindowOrKeepsTheDrop: a group home (a
// synthetic group of two windows, the shape Core makes for a two-stage pair's
// stage 2) gives an unfinished carrier a free window; with both taken the
// carrier keeps its authored drop. A single-node home is named as it is, with
// no room check.
func TestPartialHome_GroupHomeTakesAFreeWindowOrKeepsTheDrop(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupTestData(t, db)
	d, _ := newTestDispatcherWithResolver(t, db)
	testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: "PART-PH", UOPCapacity: 10}), "create the part")
	fgn := &nodes.Node{Name: "FGN-PH", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(fgn), "create the FG drop")
	ngrp, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "NGRP type")
	grp := &nodes.Node{Name: "PH-PAIR", IsSynthetic: true, NodeTypeID: &ngrp.ID, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create the group home")
	var windows []*nodes.Node
	for _, n := range []string{"PH-W1", "PH-W2"} {
		w := &nodes.Node{Name: n, ParentID: &grp.ID, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(w), "create "+n)
		windows = append(windows, w)
	}
	_, err = db.DB.Exec(`INSERT INTO style_claims (process_id, style_id, core_node_name, role, swap_mode, payload_code,
		outbound_destination, partial_destination)
		VALUES ('P-PH', 'S-PH', 'PROD-PH', 'produce', 'auto', 'PART-PH', 'FGN-PH', 'PH-PAIR')`)
	testutil.MustNoErr(t, err, "a claim keeps its partials in the group")

	b := makeLoaderBin(t, db, "PART-PH", fgn.ID, "ph-partial", 4, time.Now().UTC())
	o := containmentOrder(t, db, "ph-partial-1", fgn.Name, "PROD-PH", &b.ID)
	got, err := partialHome(db, d.pure, o, b, 4, "PROD-PH", fgn.Name, binresolver.NoBinType)
	testutil.MustNoErr(t, err, "read the partial's home")
	if got != windows[0].Name && got != windows[1].Name {
		t.Errorf("group home with free windows: the partial goes to %q, want a window of %s", got, grp.Name)
	}
	makeLoaderBin(t, db, "PART-PH", windows[0].ID, "ph-taken-1", 10, time.Now().UTC())
	makeLoaderBin(t, db, "PART-PH", windows[1].ID, "ph-taken-2", 10, time.Now().UTC())
	got, err = partialHome(db, d.pure, o, b, 4, "PROD-PH", fgn.Name, binresolver.NoBinType)
	testutil.MustNoErr(t, err, "read the partial's home")
	if got != "" {
		t.Errorf("group home full: the partial goes to %q, want its authored drop kept", got)
	}
	_, err = db.DB.Exec(`UPDATE style_claims SET partial_destination = 'PH-W1' WHERE core_node_name = 'PROD-PH'`)
	testutil.MustNoErr(t, err, "name one window as the home")
	got, err = partialHome(db, d.pure, o, b, 4, "PROD-PH", fgn.Name, binresolver.NoBinType)
	testutil.MustNoErr(t, err, "read the partial's home")
	if got != windows[0].Name {
		t.Errorf("single-node home holding a cart: the partial goes to %q, want %s (no room check)", got, windows[0].Name)
	}
}

// TestPartialHome_ContainmentGoesFirst: an unfinished carrier of a contained
// part keeps containment's drop, though its line's claim names a partial
// home; the home takes it once containment is lifted.
func TestPartialHome_ContainmentGoesFirst(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, fgn, _ := containmentFixture(t, db)
	testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: "PART-QC", UOPCapacity: 10}), "create the part")
	home := &nodes.Node{Name: "QC-PARTIAL-HOME", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(home), "create the partial home")
	_, err := db.DB.Exec(`UPDATE style_claims SET partial_destination = 'QC-PARTIAL-HOME' WHERE core_node_name = 'PROD-QC'`)
	testutil.MustNoErr(t, err, "name the partial home")

	b := makeLoaderBin(t, db, "PART-QC", fgn.ID, "qc-partial", 4, time.Now().UTC())
	o := containmentOrder(t, db, "qc-partial-1", fgn.Name, "PROD-QC", &b.ID)
	got, err := partialHome(db, nil, o, b, 4, "PROD-QC", fgn.Name, binresolver.NoBinType)
	testutil.MustNoErr(t, err, "read the partial's home")
	if got != "" {
		t.Errorf("contained: the partial goes to %q, want containment's drop kept", got)
	}
	testutil.MustNoErr(t, db.SetPayloadContainment("PART-QC", "", "tester", false), "lift containment")
	got, err = partialHome(db, nil, o, b, 4, "PROD-QC", fgn.Name, binresolver.NoBinType)
	testutil.MustNoErr(t, err, "read the partial's home")
	if got != home.Name {
		t.Errorf("not contained: the partial goes to %q, want its home %s", got, home.Name)
	}
}

// TestContainmentDivert_AMemberOfAGroupParks: a claim's containment
// destination names a slot inside a lane (or another child of a group). The
// group picks the spot, so a carrier sent to the member can land at another
// slot of the lane, outside the arrival hold, and walk on unheld. The divert
// parks instead, on the multi-step leg and the plain move: nothing is sent to
// the member and the contained part does not go on to FG. Correcting the claim
// to the group lets the order go, to the group.
func TestContainmentDivert_AMemberOfAGroupParks(t *testing.T) {
	t.Parallel()
	for _, shape := range []string{"lane slot", "group child"} {
		t.Run(shape, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			prod, fgn, _ := containmentFixture(t, db)
			testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: "PART-QC", UOPCapacity: 4}), "the part")
			grp := *testdb.MarkedGroup(t, db, "QC-AREA")
			parent := grp
			var err error
			if shape == "lane slot" {
				parent, err = db.AddLane(grp, "QC-AREA-L1")
				testutil.MustNoErr(t, err, "its lane")
			}
			depth := 1
			member := &nodes.Node{Name: "QC-AREA-S1", Enabled: true, ParentID: &parent, Depth: &depth}
			testutil.MustNoErr(t, db.CreateNode(member), "the member")
			_, err = db.DB.Exec(`UPDATE style_claims SET containment_destination = 'QC-AREA-S1' WHERE core_node_name = 'PROD-QC'`)
			testutil.MustNoErr(t, err, "the claim names the member")
			d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())

			// The multi-step leg: parked, the plan's drop untouched.
			steps := containmentSteps(fgn.Name, "PROD-QC")
			o := containmentOrder(t, db, "qc-member-leg", fgn.Name, "PROD-QC", nil)
			st := d.placeForContainment(o, steps)
			if st == nil || !st.done {
				t.Fatalf("a member destination did not park the leg: %+v", st)
			}
			if steps[3].Node != fgn.Name {
				t.Errorf("the plan's drop moved to %q while parked, want it untouched", steps[3].Node)
			}
			got := prReload(t, db, o.ID)
			if got.QueueCause != string(CauseContainmentMember) || got.DeliveryNode != fgn.Name {
				t.Errorf("the leg parks on %q delivering to %q, want %s and its drop untouched",
					got.QueueCause, got.DeliveryNode, CauseContainmentMember)
			}

			// The plain move: queued on the same cause, never sent.
			bin := makeLoaderBin(t, db, "PART-QC", prod.ID, "qc-member-bin", 4, time.Now().UTC())
			d.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{OrderUUID: "qc-member-move", OrderType: OrderTypeMove,
				PayloadCode: "PART-QC", SourceNode: prod.Name, DeliveryNode: fgn.Name, ProcessNode: prod.Name,
				BinID: bin.ID, Quantity: 1})
			mv := testdb.RequireOrder(t, db, "qc-member-move")
			if mv.Status != protocol.StatusQueued || mv.QueueCause != string(CauseContainmentMember) {
				t.Fatalf("the move is %s on %q (%s), want queued on %s",
					mv.Status, mv.QueueCause, mv.ErrorDetail, CauseContainmentMember)
			}
			if mv.DeliveryNode == member.Name {
				t.Errorf("the move was sent to the member %s", member.Name)
			}

			// The claim corrected to the group: the leg is diverted to it.
			_, err = db.DB.Exec(`UPDATE style_claims SET containment_destination = 'QC-AREA' WHERE core_node_name = 'PROD-QC'`)
			testutil.MustNoErr(t, err, "the claim names the group")
			steps = containmentSteps(fgn.Name, "PROD-QC")
			if st := d.placeForContainment(got, steps); st == nil || st.err != nil {
				t.Fatalf("with the group named the leg did not re-point to it: %+v", st)
			}
			if steps[3].Node != "QC-AREA" {
				t.Errorf("with the group named the press's carrier goes to %q, want QC-AREA", steps[3].Node)
			}
		})
	}
}
