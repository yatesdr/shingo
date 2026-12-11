//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// lane_gate_coordinated_docker_test.go — a redirect of a coordinated order is
// refused at Core (HandleOrderRedirect). The redirect path (PrepareRedirect:
// cancel the vendor order, rewrite delivery_node, back to the acquiring ladder,
// then dispatchToFleet) builds a two-block transport from the order's columns, so
// a coordinated order sent through it loses its Edge-authored step plan whether
// or not a lane is involved, and a gated destination adds the steps_json
// overwrite on top. Refusing keeps the plan and tells the operator no. It is
// refused at Core because whether a destination is a gated lane is Core's
// configuration.

// TestRedirect_CoordinatedOrderIsRefused pins the refusal on the plan, the thing
// destroyed (a status check would pass for unrelated reasons), and that a refused
// redirect does not half-apply delivery_node. A plain order dispatched into the
// gated destination proves it genuinely gated, so the test cannot pass because
// the redirect never reached dispatch.
//
// MUTATION: remove the `order.Coordinated` refusal from HandleOrderRedirect: the
// "plan survived" assertion should fire with [pickup, wait@GCREDIR-WAIT, dropoff@GCREDIR-S1].
func TestRedirect_CoordinatedOrderIsRefused(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	storageNode, lineNode, bp := testdb.SetupTestData(t, db)
	createTestBinAtNode(t, db, bp.Code, storageNode.ID, "REDIR-BIN")
	_, _, s1 := gateChoreoLane(t, db, "GCREDIR", "GCREDIR-WAIT")

	env := testEnvelope()
	o := submitComplexAndDispatch(t, d, db, env, &protocol.ComplexOrderRequest{
		OrderUUID:   "redirect-coordinated",
		PayloadCode: bp.Code,
		Quantity:    1,
		Steps: []protocol.ComplexOrderStep{
			{Action: "pickup", Node: storageNode.Name},
			{Action: "wait"},
			{Action: "dropoff", Node: lineNode.Name},
		},
	})
	if o.VendorOrderID == "" {
		t.Fatalf("complex order was not dispatched (status %s)", o.Status)
	}
	if !o.Coordinated {
		t.Fatal("fixture is not coordinated — this test is about the coordinated branch")
	}
	planBefore := o.StepsJSON
	if planBefore == "" {
		t.Fatal("fixture has no step plan, so there is nothing for the redirect to destroy")
	}

	// Redirect it into a slot of a gated lane.
	d.HandleOrderRedirect(env, &protocol.OrderRedirect{
		OrderUUID:       o.EdgeUUID,
		NewDeliveryNode: s1.Name,
	})

	after, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload")
	if after.StepsJSON != planBefore {
		t.Fatalf("the redirect overwrote a coordinated order's plan.\n before: %s\n  after: %s\n"+
			"dispatchGated rewrites steps_json with [pickup, wait@gate, dropoff]; the Edge-authored "+
			"choreography — and every wait in it — is gone", planBefore, after.StepsJSON)
	}
	if after.DeliveryNode == s1.Name {
		t.Errorf("delivery_node was rewritten to %s; a refused redirect must not half-apply", s1.Name)
	}

	// Non-vacuity: the lane really is gated, so the arm above was reachable. A plain
	// order into the same slot must take the valve and ship UNSEALED.
	plain := testdb.CreateOrder(t, db, func(po *orders.Order) {
		po.DeliveryNode = s1.Name
		po.Status = "pending"
	})
	before := len(backend.CreateRequests())
	if _, err := d.DispatchDirect(plain, lineNode, s1); err != nil {
		t.Fatalf("plain dispatch into the gated lane: %v", err)
	}
	creates := backend.CreateRequests()
	if len(creates) != before+1 {
		t.Fatalf("plain dispatch made %d creates, want 1", len(creates)-before)
	}
	if creates[len(creates)-1].Complete {
		t.Error("the control order was created SEALED — the lane is not actually gated, so the " +
			"coordinated assertion above proves nothing")
	}
}
