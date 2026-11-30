//go:build sim

package engine

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	edgeorders "shingoedge/orders"
)

// TestSimOperator_LegServesNode_ReadsStepsNotDeliveryNode pins the confirm
// scope. The sim is the operator: a leg that is not auto-confirmed sits
// delivered until something signs for it, and CanAcceptOrders meanwhile blocks
// the next relief until the cell overfills. legServesNode asks "does this leg
// touch this node?" (legTouchesNode), not its delivery_node: press-index R1
// serves the press by clearing it and names the index node it stages at;
// single-robot A ends at the outbound destination. Which leg needs a signature
// is a separate predicate (protocol.PlacesBinAt): a leg auto-confirms when it
// leaves no bin on claim.CoreNodeName, so unflipped R1, the pure evac, closes
// itself.
func TestSimOperator_LegServesNode_ReadsStepsNotDeliveryNode(t *testing.T) {
	db := testEngineDB(t)
	eng := testEngine(t, db)
	op := &simOperator{e: eng}

	nodeID, node, claim := seedSwapClaim(t, db, protocol.SwapModeTwoRobotPressIndex)
	press := node.CoreNodeName

	disp, err := BuildSwapDispatch(node, claim)
	testutil.MustNoErr(t, err, "build press-index dispatch")

	// R1: its delivery_node is the INDEX node — the very value the old guard
	// compared against the press and rejected.
	r1 := mkSwapLeg(t, db, nodeID, "sim-r1", disp.steps(0), disp.Orders[0].DeliveryNode)
	if r1.DeliveryNode == press {
		t.Fatal("fixture is not exercising the bug: R1's delivery_node must NOT be the press")
	}
	if protocol.PlacesBinAt(disp.steps(0), press) || !disp.Orders[0].AutoConfirm {
		t.Fatal("fixture drift: unflipped press-index R1 is the pure evac — it leaves no bin on the " +
			"press, so the derived confirm policy auto-confirms it. If that changed, the receipt " +
			"question moved and this case's subject (SCOPE, not receipt) needs re-stating")
	}
	if !op.legServesNode(r1, press) {
		t.Error("press-index R1 is not in the press operator's scope — it works the press by clearing it, " +
			"and a scope read off delivery_node would hand it to the index node instead")
	}

	// R2 places the fresh carrier on the press, so it is the leg the operator
	// signs for; legServesNode recognises it because the bin it left is on the
	// press.
	r2 := mkSwapLeg(t, db, nodeID, "sim-r2", disp.steps(1), "")
	if !op.legServesNode(r2, press) {
		t.Error("press-index R2 places the bin ON the press — it plainly serves it")
	}

	// A leg for a different node is not this operator's to sign.
	other := mkSwapLeg(t, db, nodeID, "sim-other", []protocol.ComplexOrderStep{
		{Action: protocol.ActionPickup, Node: "SOMEWHERE"},
		{Action: protocol.ActionDropoff, Node: "ELSEWHERE"},
	}, press) // delivery_node LIES and names the press; the steps never go near it
	if op.legServesNode(other, press) {
		t.Error("a leg that never touches the press was claimed by the press's operator — on the strength of delivery_node alone")
	}
}

// A simple (non-complex) order carries no steps; its delivery_node is exactly
// where its one bin goes, and that stays the test for it — the same split the
// delivered gate makes in wiring_delivered.go.
func TestSimOperator_LegServesNode_SimpleOrderUsesDeliveryNode(t *testing.T) {
	db := testEngineDB(t)
	eng := testEngine(t, db)
	op := &simOperator{e: eng}

	nodeID, node, _ := seedSwapClaim(t, db, protocol.SwapModeTwoRobot)
	press := node.CoreNodeName

	id, err := db.CreateOrder("sim-simple", edgeorders.TypeRetrieve, &nodeID, false, 1, press, "", "", protocol.Height{}, false, "WIDGET-A", "", "")
	testutil.MustNoErr(t, err, "create retrieve order")
	simple, err := db.GetOrder(id)
	testutil.MustNoErr(t, err, "get retrieve order")

	if !op.legServesNode(simple, press) {
		t.Error("a simple retrieve delivering to this node must still be signed for")
	}
	if op.legServesNode(simple, "OTHER-NODE") {
		t.Error("a simple retrieve delivering elsewhere is not this node's to sign")
	}
}
