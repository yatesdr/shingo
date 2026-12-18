//go:build docker

package store_test

// plan_change_docker_test.go pins the plan-change door's write
// (store.DB.ChangePlan, orders.ChangePlanTx): one transaction, compare-and-set
// on the order as its writer read it, and the station told the plan it sees
// when that changed.

import (
	"encoding/json"
	"errors"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// planChangeOrder is a live order of station "line-1" carrying plan, with a
// cart row lifting bin at step 0 and setting it down at step 2, and the
// station tells named, so the door's tell is queued.
func planChangeOrder(t *testing.T, uuid, plan string) (*store.DB, *orders.Order) {
	t.Helper()
	db := testdb.Open(t)
	db.SetStationTells("shingo.dispatch", "core")
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, "DEFAULT", sd.StorageNode.ID, uuid+"-BIN")
	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID, o.Status, o.StepsJSON = uuid, "line-1", protocol.StatusStaged, plan
		o.DeliveryNode = "PC-LINE"
	})
	testdb.SeedCartRow(t, db, o.ID, bin.ID, 0, 2)
	got, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload")
	return db, got
}

// planTells is the order.update payloads queued for uuid, oldest first.
func planTells(t *testing.T, db *store.DB, uuid string) []protocol.OrderUpdate {
	t.Helper()
	msgs, err := db.ListPendingOutbox(500)
	testutil.MustNoErr(t, err, "list outbox")
	var out []protocol.OrderUpdate
	for _, m := range msgs {
		var env protocol.Envelope
		var u protocol.OrderUpdate
		if m.MsgType == protocol.TypeOrderUpdate && json.Unmarshal(m.Payload, &env) == nil &&
			json.Unmarshal(env.Payload, &u) == nil && u.OrderUUID == uuid {
			out = append(out, u)
		}
	}
	return out
}

const pcPlan = `[{"action":"pickup","node":"PC-SRC"},{"action":"wait","node":"PC-LINE","wait_kind":"station"},` +
	`{"action":"dropoff","node":"PC-LINE"}]`

const pcHome = `[{"action":"pickup","node":"PC-SRC"},{"action":"wait","node":"PC-LINE","wait_kind":"station"},` +
	`{"action":"dropoff","node":"PC-HOME"}]`

// TestChangePlan_RefusedOnAMovedWaitAChangedPlanOrAnEndedOrder: the write is
// made only on the order its writer read. A wait index moved, a plan changed
// or an order ended since the read refuses it, and nothing is written: not the
// plan, the columns, the version, the bin rows, nor a tell.
func TestChangePlan_RefusedOnAMovedWaitAChangedPlanOrAnEndedOrder(t *testing.T) {
	t.Parallel()
	home := "PC-HOME"
	for _, tc := range []struct {
		name  string
		stale func(db *store.DB, o *orders.Order) orders.PlanChange
	}{
		{"the wait moved", func(_ *store.DB, o *orders.Order) orders.PlanChange {
			return orders.PlanChange{ID: o.ID, WaitIndex: o.WaitIndex + 1, StepsWas: o.StepsJSON}
		}},
		{"the plan changed", func(db *store.DB, o *orders.Order) orders.PlanChange {
			testutil.MustNoErr(t, testdb.SeedPlan(db, o.ID, pcPlan+" "), "a newer plan")
			return orders.PlanChange{ID: o.ID, WaitIndex: o.WaitIndex, StepsWas: o.StepsJSON}
		}},
		{"the order ended", func(db *store.DB, o *orders.Order) orders.PlanChange {
			_, err := db.DB.Exec(`UPDATE orders SET status=$2 WHERE id=$1`, o.ID, protocol.StatusCancelled)
			testutil.MustNoErr(t, err, "end the order")
			return orders.PlanChange{ID: o.ID, WaitIndex: o.WaitIndex, StepsWas: o.StepsJSON}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, o := planChangeOrder(t, "pc-refused-"+tc.name, pcPlan)
			c := tc.stale(db, o)
			before, err := db.GetOrder(o.ID)
			testutil.MustNoErr(t, err, "read the row the refusal must leave")
			c.StepsNow, c.DeliveryNode, c.Bins = pcHome, &home, orders.BinRows{Shift: map[int]int{2: 3}}

			err = db.ChangePlan(c)

			if !errors.Is(err, orders.ErrPlanChangeRefused) {
				t.Fatalf("ChangePlan = %v, want ErrPlanChangeRefused", err)
			}
			after, err := db.GetOrder(o.ID)
			testutil.MustNoErr(t, err, "reload")
			rows, err := db.ListOrderBins(o.ID)
			testutil.MustNoErr(t, err, "the bin rows")
			if after.StepsJSON != before.StepsJSON || after.DeliveryNode != before.DeliveryNode ||
				after.Version != before.Version || len(rows) != 1 || rows[0].DropStep != 2 {
				t.Errorf("a refused change wrote: plan %q → %q, delivery %q → %q, version %d → %d, rows %+v",
					before.StepsJSON, after.StepsJSON, before.DeliveryNode, after.DeliveryNode, before.Version,
					after.Version, rows)
			}
			if tells := planTells(t, db, o.EdgeUUID); len(tells) != 0 {
				t.Errorf("a refused change told the station %d time(s): %+v", len(tells), tells)
			}
		})
	}

	// The control: the same change on the order as read is written.
	db, o := planChangeOrder(t, "pc-written", pcPlan)
	testutil.MustNoErr(t, db.ChangePlan(orders.PlanChange{ID: o.ID, WaitIndex: o.WaitIndex, StepsWas: o.StepsJSON,
		StepsNow: pcHome, DeliveryNode: &home}), "the change on the order as read")
	after, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload")
	if after.StepsJSON != pcHome || after.DeliveryNode != home {
		t.Errorf("the change on the order as read left plan %q, delivery %q", after.StepsJSON, after.DeliveryNode)
	}
}

// TestChangePlan_AFailureAfterThePlanLeavesNothing: the plan, the columns, the
// version bump and the tell are written before the bin rows; a bin row that
// cannot be written (no such bin) rolls all of it back.
func TestChangePlan_AFailureAfterThePlanLeavesNothing(t *testing.T) {
	t.Parallel()
	db, o := planChangeOrder(t, "pc-half", pcPlan)
	home := "PC-HOME"

	err := db.ChangePlan(orders.PlanChange{ID: o.ID, WaitIndex: o.WaitIndex, StepsWas: o.StepsJSON, StepsNow: pcHome,
		DeliveryNode: &home, Bins: orders.BinRows{Replace: true, Rows: []orders.OrderBinRow{{BinID: -7, PickStep: 0, DropStep: 2}}}})

	if err == nil || errors.Is(err, orders.ErrPlanChangeRefused) {
		t.Fatalf("ChangePlan = %v, want the bin row's failure", err)
	}
	after, rErr := db.GetOrder(o.ID)
	testutil.MustNoErr(t, rErr, "reload")
	if after.StepsJSON != o.StepsJSON || after.DeliveryNode != o.DeliveryNode || after.Version != o.Version {
		t.Errorf("a change whose bin rows failed left plan %q, delivery %q, version %d → %d",
			after.StepsJSON, after.DeliveryNode, o.Version, after.Version)
	}
	if tells := planTells(t, db, o.EdgeUUID); len(tells) != 0 {
		t.Errorf("a change whose bin rows failed told the station: %+v", tells)
	}
}

// TestChangePlan_TellsTheStationOnceWhenItsStepsChange: a change the station
// sees (a drop moved) bumps the version and queues one order.update carrying
// the plan as the station sees it and its done count; a change of Core's own
// waits and slot choices alone bumps nothing and tells nothing.
func TestChangePlan_TellsTheStationOnceWhenItsStepsChange(t *testing.T) {
	t.Parallel()
	const grouped = `[{"action":"pickup","node":"PC-G-1","group":"PC-G"},` +
		`{"action":"wait","node":"PC-LINE","wait_kind":"station"},{"action":"dropoff","node":"PC-LINE"}]`
	const regrouped = `[{"action":"pickup","node":"PC-G-2","group":"PC-G"},` +
		`{"action":"wait","node":"PC-LINE","wait_kind":"station"},` +
		`{"action":"wait","node":"PC-W","wait_kind":"lane","wait_lane":4},{"action":"dropoff","node":"PC-LINE"}]`
	const sentHome = `[{"action":"pickup","node":"PC-G-2","group":"PC-G"},` +
		`{"action":"wait","node":"PC-LINE","wait_kind":"station"},` +
		`{"action":"wait","node":"PC-W","wait_kind":"lane","wait_lane":4},{"action":"dropoff","node":"PC-HOME"}]`
	db, o := planChangeOrder(t, "pc-tell", grouped)
	testutil.MustNoErr(t, db.AdvanceOrderStepsDone(o.ID, 1), "the lift is done")

	testutil.MustNoErr(t, db.ChangePlan(orders.PlanChange{ID: o.ID, WaitIndex: o.WaitIndex, StepsWas: grouped,
		StepsNow: regrouped}), "Core's own re-plan: another slot of the group, a lane wait")
	mid, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload")
	if tells := planTells(t, db, o.EdgeUUID); len(tells) != 0 || mid.Version != o.Version {
		t.Errorf("a re-plan of Core's own waits and slot told the station %+v, version %d → %d",
			tells, o.Version, mid.Version)
	}

	home := "PC-HOME"
	testutil.MustNoErr(t, db.ChangePlan(orders.PlanChange{ID: o.ID, WaitIndex: o.WaitIndex, StepsWas: regrouped,
		StepsNow: sentHome, DeliveryNode: &home}), "the drop moved home")
	after, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload")
	tells := planTells(t, db, o.EdgeUUID)
	if len(tells) != 1 || tells[0].Steps == nil {
		t.Fatalf("the drop moved home told the station %+v, want one order.update carrying the steps", tells)
	}
	u := tells[0]
	want := protocol.OrderSteps{Done: 1, Steps: []protocol.ComplexOrderStep{
		{Action: protocol.ActionPickup, Node: "PC-G"},
		{Action: protocol.ActionWait, Node: "PC-LINE", WaitKind: protocol.WaitKindStation},
		{Action: protocol.ActionDropoff, Node: "PC-HOME"},
	}}
	if got, want := mustMarshal(t, u.Steps), mustMarshal(t, want); string(got) != string(want) {
		t.Errorf("the tell carries steps %s, want %s", got, want)
	}
	if after.Version != o.Version+1 || u.Version != after.Version || u.Status != string(protocol.StatusStaged) {
		t.Errorf("version %d → %d, the tell carries version %d and status %q; want one bump, told, status kept",
			o.Version, after.Version, u.Version, u.Status)
	}
}

// TestChangePlan_AnOrdersFirstPlanTellsNothing: an order stored with no plan
// (its station sent none: a plain order the lane valve plans) is known to its
// station by its columns, so the first plan Core writes for it bumps nothing
// and tells nothing. The planner goldens' replies pin the same on the doors.
func TestChangePlan_AnOrdersFirstPlanTellsNothing(t *testing.T) {
	t.Parallel()
	db, o := planChangeOrder(t, "pc-first", "")

	testutil.MustNoErr(t, db.ChangePlan(orders.PlanChange{ID: o.ID, WaitIndex: o.WaitIndex, StepsNow: pcPlan}),
		"the order's first plan")

	after, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload")
	if tells := planTells(t, db, o.EdgeUUID); after.StepsJSON != pcPlan || len(tells) != 0 || after.Version != o.Version {
		t.Errorf("an order's first plan: stored %q, told %+v, version %d → %d; want it stored, nothing told, no bump",
			after.StepsJSON, tells, o.Version, after.Version)
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	testutil.MustNoErr(t, err, "marshal")
	return b
}
