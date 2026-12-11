//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// The demand grain's Core half. Every assertion names a specific id: a
// presence check ("the child has one") stays green when the child mints its
// own, inherits from the wrong parent, or takes a default from the DDL.

const (
	// A fixed, valid UUID rather than uuid.NewString(): the failure message has
	// to be able to say "got X, want Y" about a value the reader can find in the
	// source, and the id being stable is what makes a mismatch diagnosable.
	testOriginID    = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
	testOriginIDAlt = "6ba7b811-9dad-11d1-80b4-00c04fd430c8"
)

func wantOrigin(t *testing.T, o *orders.Order, what, wantID, wantClass string) {
	t.Helper()
	if o.OriginID != wantID {
		t.Errorf("%s: origin_id = %q, want %q", what, o.OriginID, wantID)
	}
	if o.OriginClass != wantClass {
		t.Errorf("%s: origin_class = %q, want %q", what, o.OriginClass, wantClass)
	}
}

// TestOriginStamp_SurvivesTheRoundTrip: the origin columns are in the orders
// INSERT column lists and in SelectCols. Both writers, the plain one and
// writeCompoundChildren, are exercised, here and in the compound tests below.
func TestOriginStamp_SurvivesTheRoundTrip(t *testing.T) {
	t.Parallel()
	db := testDB(t)

	attached := &orders.Order{
		EdgeUUID: "uuid-origin-rt-attached", StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: StatusPending,
		OriginID: testOriginID, OriginClass: protocol.OriginClassAttached,
	}
	testutil.MustNoErr(t, db.CreateOrder(attached), "create attached")
	got, err := db.GetOrder(attached.ID)
	testutil.MustNoErr(t, err, "read back attached")
	wantOrigin(t, got, "attached round-trip", testOriginID, protocol.OriginClassAttached)

	// no_demand carries NO id, and it must come back as SQL NULL rather than
	// "" — origin_id is a UUID column that rejects the empty string outright,
	// and the partial index idx_orders_origin_id keys on IS NOT NULL.
	noDemand := &orders.Order{
		EdgeUUID: "uuid-origin-rt-nodemand", StationUID: "line-1",
		OrderType: OrderTypeMove, Status: StatusPending,
		OriginClass: protocol.OriginClassNoDemand,
	}
	testutil.MustNoErr(t, db.CreateOrder(noDemand), "create no_demand")
	got, err = db.GetOrder(noDemand.ID)
	testutil.MustNoErr(t, err, "read back no_demand")
	wantOrigin(t, got, "no_demand round-trip", "", protocol.OriginClassNoDemand)

	var isNull bool
	testutil.MustNoErr(t, db.QueryRow(
		`SELECT origin_id IS NULL FROM orders WHERE id=$1`, noDemand.ID).Scan(&isNull), "probe NULL")
	if !isNull {
		t.Error("origin_id stored as '' rather than NULL — the partial index will not cover it")
	}
}

// TestOriginIntake_SimpleOrderStampsFromTheEnvelope covers intake site 1 of 3
// (CreateInboundOrder) across all three classes in one pass.
func TestOriginIntake_SimpleOrderStampsFromTheEnvelope(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	cases := []struct {
		name      string
		uuid      string
		id, class string
		wantID    string
		wantClass string
	}{
		{"attached", "uuid-in-attached", testOriginID, protocol.OriginClassAttached, testOriginID, protocol.OriginClassAttached},
		{"no_demand", "uuid-in-nodemand", "", protocol.OriginClassNoDemand, "", protocol.OriginClassNoDemand},
		// The skew case: an Edge that predates origins says nothing at all.
		{"orphan", "uuid-in-orphan", "", "", "", protocol.OriginClassOrphan},
	}
	for _, c := range cases {
		d.HandleOrderRequest(testEnvelope(), &protocol.OrderRequest{
			OrderUUID:    c.uuid,
			OrderType:    OrderTypeRetrieve,
			PayloadCode:  bp.Code,
			Quantity:     1,
			DeliveryNode: lineNode.Name,
			OriginID:     c.id,
			OriginClass:  c.class,
		})
		got, err := db.GetOrderByUUID(c.uuid)
		testutil.MustNoErr(t, err, "read back "+c.name)
		wantOrigin(t, got, "simple intake ("+c.name+")", c.wantID, c.wantClass)
	}
}

// TestOriginIntake_ComplexOrderStampsFromTheEnvelope covers intake site 2 of 3
// (HandleComplexOrderRequest), and with it BOTH LEGS OF A SWAP: Edge sends the
// supply and the evac with the same id because one fire of applyConsumePlan is
// one demand, and Core must store the id twice rather than treat the second
// arrival as a second demand.
func TestOriginIntake_ComplexOrderStampsFromTheEnvelope(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storageNode, lineNode, bp := testdb.SetupTestData(t, db)
	createTestBinAtNode(t, db, bp.Code, storageNode.ID, "BIN-ORIGIN-CPX")
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	for _, uuid := range []string{"uuid-cpx-supply", "uuid-cpx-evac"} {
		d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
			OrderUUID:   uuid,
			PayloadCode: bp.Code,
			Quantity:    1,
			Steps: []protocol.ComplexOrderStep{
				{Action: "pickup", Node: storageNode.Name},
				{Action: "dropoff", Node: lineNode.Name},
			},
			OriginID:    testOriginID,
			OriginClass: protocol.OriginClassAttached,
		})
		got, err := db.GetOrderByUUID(uuid)
		testutil.MustNoErr(t, err, "read back "+uuid)
		wantOrigin(t, got, "complex intake ("+uuid+")", testOriginID, protocol.OriginClassAttached)
	}
}

// TestOriginPropagation_ReshuffleChildrenInheritFromTheBuriedParent: the
// unbury moves exist only because this demand needed a buried bin, so they are
// part of what it cost and carry its origin. The parent is seeded directly, as
// complex intake writes it; that a buried complex order is stamped at the
// front door is TestComplex_BuriedSourceTriggersReshuffle's.
func TestOriginPropagation_ReshuffleChildrenInheritFromTheBuriedParent(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-ORIGIN-BURIED-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-ORIGIN-BURIED-TGT")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	parent := &orders.Order{
		EdgeUUID:    "uuid-buried-origin",
		StationUID:  "line-1",
		OrderType:   OrderTypeComplex,
		Status:      StatusQueued,
		Quantity:    1,
		PayloadCode: bp.Code,
		Coordinated: true,
		OriginID:    testOriginID,
		OriginClass: protocol.OriginClassAttached,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "seed buried complex parent")
	d.planBuriedReshuffleAtIntake(parent, bp.Code, "line-1",
		&BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID})

	parent, err := db.GetOrderByUUID("uuid-buried-origin")
	testutil.MustNoErr(t, err, "read back buried complex parent")
	wantOrigin(t, parent, "buried complex parent", testOriginID, protocol.OriginClassAttached)

	// The reshuffle compound it scheduled is derivative; its legs hang off the
	// lane-clear dig the demand is a customer of.
	children := laneClearChildren(t, db, parent)
	for _, c := range children {
		wantOrigin(t, c, "reshuffle child of the buried parent", testOriginID, protocol.OriginClassAttached)
	}
}

// TestOriginPropagation_CompoundChildrenCarryTHEPARENTSOriginID covers the
// derivative site through its ordinary caller, asserting the specific id: the
// parent carries testOriginID and an unrelated order testOriginIDAlt, so a
// child that inherited from the wrong row, or minted its own, fails on the
// value.
func TestOriginPropagation_CompoundChildrenCarryTHEPARENTSOriginID(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	// A decoy sharing the station and payload, holding a DIFFERENT origin.
	decoy := &orders.Order{
		EdgeUUID: "uuid-compound-decoy", StationUID: "line-1",
		OrderType: OrderTypeComplex, Status: StatusQueued,
		OriginID: testOriginIDAlt, OriginClass: protocol.OriginClassAttached,
	}
	testutil.MustNoErr(t, db.CreateOrder(decoy), "create decoy")

	parent := &orders.Order{
		EdgeUUID: "uuid-compound-origin", StationUID: "line-1",
		OrderType: OrderTypeComplex, Status: StatusQueued,
		OriginID: testOriginID, OriginClass: protocol.OriginClassAttached,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create parent")

	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-ORIGIN-CMP-BLK")
	_ = createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-ORIGIN-CMP-TGT")
	plan, err := PlanLaneMouthClear(db, slots[1], lane, grp.ID, reservations.Anyone)
	testutil.MustNoErr(t, err, "plan unbury")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	testutil.MustNoErr(t, d.CreateCompoundOrder(parent, plan), "CreateCompoundOrder")

	children, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "list children")
	if len(children) == 0 {
		t.Fatal("no compound children created — this test asserted nothing")
	}
	for _, c := range children {
		if c.OriginID == testOriginIDAlt {
			t.Errorf("child %d inherited the DECOY's origin %q — the stamp is reading the wrong row",
				c.ID, c.OriginID)
			continue
		}
		wantOrigin(t, c, "compound child", testOriginID, protocol.OriginClassAttached)
	}
}

// TestOriginPropagation_CompoundChildrenInheritNoDemandToo is the half a
// presence-shaped test cannot express at all: the CLASS travels with the id.
//
// A no_demand parent has no origin to copy, so a child that only inherits the id
// gets an empty pair — and an empty class is not a class. It would sit in
// "origin_id IS NULL and the class is empty", the unanswerable state the enum was
// added to abolish, indistinguishable from an old-Edge order on any surface.
func TestOriginPropagation_CompoundChildrenInheritNoDemandToo(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	parent := &orders.Order{
		EdgeUUID: "uuid-compound-nodemand", StationUID: "line-1",
		OrderType: OrderTypeComplex, Status: StatusQueued,
		OriginClass: protocol.OriginClassNoDemand,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create no_demand parent")

	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-ORIGIN-ND-BLK")
	_ = createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-ORIGIN-ND-TGT")
	plan, err := PlanLaneMouthClear(db, slots[1], lane, grp.ID, reservations.Anyone)
	testutil.MustNoErr(t, err, "plan unbury")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	testutil.MustNoErr(t, d.CreateCompoundOrder(parent, plan), "CreateCompoundOrder")

	children, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "list children")
	if len(children) == 0 {
		t.Fatal("no compound children created — this test asserted nothing")
	}
	for _, c := range children {
		if c.OriginClass == protocol.OriginClassOrphan {
			t.Errorf("child %d of a no_demand parent landed ORPHAN — a housekeeping move is now a finding", c.ID)
			continue
		}
		wantOrigin(t, c, "compound child of a no_demand parent", "", protocol.OriginClassNoDemand)
	}
}

// TestOriginPropagation_DigChildrenStampAtTheSeamNotTheCaller pins the stamp on
// writeCompoundChildren itself, the single INSERT every derivative order is
// born from, rather than on CreateCompoundOrder, which calls it:
// TestOriginPropagation_CompoundChildrenCarryTHEPARENTSOriginID enters through
// CreateCompoundOrder and would stay green if the stamp moved up into it while
// the seam stopped stamping. The decoy carries a different origin, so a child
// inheriting from the wrong row fails on the value.
func TestOriginPropagation_DigChildrenStampAtTheSeamNotTheCaller(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	decoy := &orders.Order{
		EdgeUUID: "uuid-dig-seam-decoy", StationUID: "line-1",
		OrderType: OrderTypeComplex, Status: StatusQueued,
		OriginID: testOriginIDAlt, OriginClass: protocol.OriginClassAttached,
	}
	testutil.MustNoErr(t, db.CreateOrder(decoy), "create decoy")

	// Written directly at Reshuffling. writeCompoundChildren touches the parent's
	// status not at all — that is its caller's job — so the seam can be entered
	// against a parent in any state, which is what makes it the seam.
	parent := &orders.Order{
		EdgeUUID: "uuid-dig-seam-origin", StationUID: "line-1",
		OrderType: OrderTypeComplex, Status: StatusReshuffling,
		OriginID: testOriginID, OriginClass: protocol.OriginClassAttached,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create already-reshuffling parent")

	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-ORIGIN-DIG-BLK")
	_ = createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-ORIGIN-DIG-TGT")
	plan, err := PlanLaneMouthClear(db, slots[1], lane, grp.ID, reservations.Anyone)
	testutil.MustNoErr(t, err, "plan unbury")

	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	testutil.MustNoErr(t, d.writeCompoundChildren(parent, plan, nil), "writeCompoundChildren")

	children, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "list dig children")
	if len(children) == 0 {
		t.Fatal("no dig children created — this test asserted nothing")
	}
	for _, c := range children {
		if c.OriginID == testOriginIDAlt {
			t.Errorf("dig child %d inherited the DECOY's origin %q — the stamp is reading the wrong row",
				c.ID, c.OriginID)
			continue
		}
		wantOrigin(t, c, "dig child via the children-only seam", testOriginID, protocol.OriginClassAttached)
	}
}
