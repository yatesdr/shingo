//go:build docker

package engine

import (
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
)

// TestPlanWrite_AFailureIsNotAFleetRefusal: the plan a robot would be sent on is
// written before the fleet is asked: one the floor changed, or one with a lane's
// wait in it. The database refuses that write, so no robot is asked for. The
// order waits under read-failed, not under "Robot system not responding", and
// goes once the database takes the plan.
func TestPlanWrite_AFailureIsNotAFleetRefusal(t *testing.T) {
	t.Parallel()
	fetch := func(spot string) func(*dispatch.Dispatcher, *testdb.CompoundScenario) {
		return func(d *dispatch.Dispatcher, sc *testdb.CompoundScenario) {
			d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{OrderUUID: "pw", PayloadCode: sc.Payload.Code,
				Quantity: 1, ProcessNode: sc.LineNode.Name, Steps: []protocol.ComplexOrderStep{
					{Action: protocol.ActionPickup, Node: sc.Grp.Name, SpareNode: spot},
					{Action: protocol.ActionDropoff, Node: sc.LineNode.Name}}})
		}
	}
	const laneWait = `%"wait_kind":"lane"%`
	for _, tc := range []struct {
		name, plan string // the plan the database refuses
		send       func(*dispatch.Dispatcher, *testdb.CompoundScenario)
	}{
		{"a swap's fetch from its kept spot", `%"sent":%`, fetch("PW-SPOT")},
		{"a complex order out of a lane", laneWait, fetch("")},
		{"a retrieve out of a lane", laneWait, func(d *dispatch.Dispatcher, sc *testdb.CompoundScenario) {
			d.HandleOrderRequest(testEnvelope(), buriedRequest("pw", sc))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			sc := testdb.SetupCompound(t, db, testdb.CompoundConfig{Prefix: "PW", NumSlots: 1, TargetSlot: 1})
			spot := &nodes.Node{Name: "PW-SPOT", Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(spot), "the kept spot")
			testdb.CreateBinAtNode(t, db, sc.Payload.Code, spot.ID, "PW-SPARE")
			eng := newTestEngine(t, db, simulator.New())
			mustExec(t, db, `CREATE FUNCTION refuse_plan() RETURNS trigger LANGUAGE plpgsql AS
				$$ BEGIN RAISE EXCEPTION 'the plan is refused'; END $$`)
			mustExec(t, db, fmt.Sprintf(`CREATE TRIGGER refuse_plan BEFORE UPDATE ON orders FOR EACH ROW
				WHEN (NEW.steps_json LIKE '%s') EXECUTE FUNCTION refuse_plan()`, tc.plan))

			tc.send(eng.Dispatcher(), sc)
			o := testdb.RequireOrder(t, db, "pw")
			if o.Status != dispatch.StatusQueued || o.QueueCause != string(dispatch.CauseReadFailed) {
				t.Errorf("its plan refused, the order is %s under %s, and its station reads %q; want queued under %s",
					o.Status, o.QueueCause, o.QueueReason, dispatch.CauseReadFailed)
			}
			mustExec(t, db, `DROP TRIGGER refuse_plan ON orders`)
			eng.RunFulfillmentScan()
			if o := testdb.RequireOrder(t, db, "pw"); o.VendorOrderID == "" {
				t.Errorf("the database takes the plan, and the order is %s (%s): want its robot sent", o.Status, o.QueueReason)
			}
		})
	}
}
