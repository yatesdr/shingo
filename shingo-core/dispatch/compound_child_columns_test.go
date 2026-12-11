//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// TestCompoundChild_PersistsEveryFieldSetOnIt: every field set on a compound
// child comes back when it is read, the five a shorter column list once dropped
// included (payload_code, skip_auto_confirm, sibling_order_uuid,
// source_intent, coordinated). The child is a persistence fixture, not a valid
// dispatch shape: a plain Move marked coordinated would trip
// AssertSimpleNotCoordinated at the scanner, so do not copy it into a test that
// dispatches.
//
// Scar: compound children were written by a second INSERT with a shorter column
// list, and those five fields were dropped with no error.
func TestCompoundChild_PersistsEveryFieldSetOnIt(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	src := &nodes.Node{Name: "CCC-SRC", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(src), "create src")
	childBin := testdb.CreateBinAtNode(t, db, bp.Code, src.ID, "CCC-BIN")

	parent := &orders.Order{
		EdgeUUID: "ccc-parent", StationUID: "edge.ccc", OrderType: OrderTypeComplex,
		Status: StatusReshuffling, Quantity: 1, PayloadCode: bp.Code,
		SourceNode: src.Name, DeliveryNode: lineNode.Name, Coordinated: true,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create parent")

	child := &orders.Order{
		EdgeUUID: "ccc-child", StationUID: "edge.ccc", OrderType: OrderTypeMove,
		Status: StatusPending, Quantity: 1,
		SourceNode: src.Name, DeliveryNode: lineNode.Name,
		ParentOrderID: &parent.ID, Sequence: 1,

		// The five the short INSERT dropped, each set to a value distinguishable
		// from the column default, so a dropped write reads back as the zero value.
		PayloadCode:      bp.Code,
		SkipAutoConfirm:  true,
		SiblingOrderUUID: "ccc-sibling-uuid",
		SourceIntent:     SourceIntentLocal,
		Coordinated:      true,
	}
	child.HoldFromBirth(childBin.ID)
	_, ccErr := testdb.CreateCompoundChildren(t, db, []store.CompoundChild{{Order: child}}, nil)
	testutil.MustNoErr(t, ccErr, "create child")

	kids, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "list children")
	if len(kids) != 1 {
		t.Fatalf("expected exactly 1 child, got %d", len(kids))
	}
	got := kids[0]

	for _, c := range []struct {
		column string
		want   any
		got    any
	}{
		{"payload_code", bp.Code, got.PayloadCode},
		{"skip_auto_confirm", true, got.SkipAutoConfirm},
		{"sibling_order_uuid", "ccc-sibling-uuid", got.SiblingOrderUUID},
		{"source_intent", SourceIntentLocal, got.SourceIntent},
		{"coordinated", true, got.Coordinated},
	} {
		if c.got != c.want {
			t.Errorf("child column %s = %v, want %v — the value was set on the struct and did not survive the write",
				c.column, c.got, c.want)
		}
	}
}
