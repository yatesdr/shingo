package engine

import (
	"encoding/json"
	"errors"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
)

// A CANCELLED SINGLE-ROBOT CHANGEOVER AND THE BINS IT LEFT ON STAGING.
//
// The single-robot changeover leg lifts the line's bin, parks it on the
// outgoing claim's outbound staging, collects the incoming bin, delivers it,
// and only then takes the parked bin on to the outbound destination. Onto a
// claim that keeps no spare it first parks the incoming bin on inbound staging
// and collects it from there. Cancelled in between, the leg is aborted and a
// parked bin stands on staging, set down short of its last drop. Core takes
// such a bin home (its set-down return), so the cancel makes no move for it.

// parkMoves is every live plain move off a node.
func parkMoves(t *testing.T, fx *coFixture, from string) []domain.Order {
	t.Helper()
	live, err := fx.db.ListActiveOrders()
	testutil.MustNoErr(t, err, "orders")
	var out []domain.Order
	for _, o := range live {
		if o.OrderType == orders.TypeMove && o.SourceNode == from {
			out = append(out, o)
		}
	}
	return out
}

// moveNames is each move as source->delivery, for a failure message.
func moveNames(moves []domain.Order) []string {
	out := make([]string, 0, len(moves))
	for _, m := range moves {
		out = append(out, m.SourceNode+"->"+m.DeliveryNode)
	}
	return out
}

// TestSingleRobotCancel_LeavesTheParkedBinToCore: the line's bin parked on
// outbound staging gets no move from the cancel.
func TestSingleRobotCancel_LeavesTheParkedBinToCore(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name       string
		role       protocol.ClaimRole
		keepStaged bool
	}{
		{"consume", protocol.ClaimRoleConsume, false},
		{"produce", protocol.ClaimRoleProduce, false},
		{"consume keep-staged", protocol.ClaimRoleConsume, true},
		{"produce keep-staged", protocol.ClaimRoleProduce, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			const out = "KSCO-OUT-L1"
			spare := protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OLD"}
			if c.role == protocol.ClaimRoleProduce {
				spare = protocol.NodeBinInfo{Occupied: true}
			}
			rows := map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"}, "SPOT": spare}
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", c.role, protocol.SwapModeSingleRobot, c.keepStaged, false}},
				[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", c.role, protocol.SwapModeSingleRobot, c.keepStaged, false}},
				rows)
			startKSChangeover(t, fx)
			// The leg lifted the line's bin and parked it on outbound staging.
			rows["L1"] = protocol.NodeBinInfo{}
			rows[out] = protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OLD"}
			bridgeCore(t, fx.eng, ksNodeBinsStub(t, rows).URL)
			fx.holdRows(t, rows)

			testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")

			if moves := parkMoves(t, fx, out); len(moves) != 0 {
				t.Errorf("the cancel moved %v: the Edge makes no move for a bin a cancelled leg left on staging, "+
					"Core takes it home", moveNames(moves))
			}
		})
	}
}

// TestSingleRobotCancel_LeavesTheStagedBinToCore: the incoming bin parked on
// inbound staging, with the robot at the line's wait or past it, gets no move
// from the cancel.
func TestSingleRobotCancel_LeavesTheStagedBinToCore(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		role   protocol.ClaimRole
		status protocol.Status
	}{
		{"consume, at the line's wait", protocol.ClaimRoleConsume, protocol.StatusStaged},
		{"consume, past the wait", protocol.ClaimRoleConsume, protocol.StatusInTransit},
		{"produce, at the line's wait", protocol.ClaimRoleProduce, protocol.StatusStaged},
		{"produce, past the wait", protocol.ClaimRoleProduce, protocol.StatusInTransit},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			incoming := protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-NEW"}
			if c.role == protocol.ClaimRoleProduce {
				incoming = protocol.NodeBinInfo{Occupied: true}
			}
			rows := map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"}, "SPOT": incoming}
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", c.role, protocol.SwapModeSingleRobot, false, false}},
				[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", c.role, protocol.SwapModeSingleRobot, false, false}},
				rows)
			coID := startKSChangeover(t, fx)
			leg := singleRobotLegOf(t, fx, coID)
			testutil.MustNoErr(t, fx.db.UpdateOrderStatus(leg, string(c.status)), "the robot is past the park")

			testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")

			if moves := parkMoves(t, fx, "SPOT"); len(moves) != 0 {
				t.Errorf("the cancel moved %v: the Edge makes no move for a bin a cancelled leg left on staging, "+
					"Core takes it home", moveNames(moves))
			}
		})
	}
}

// THE CANCEL MEETING A DELIVERED LEG. A changeover leg is minted
// auto-confirmed, so the Edge confirms it as Core's delivered lands; it reads
// delivered longer only when Core's delivered facts land late or an Edge
// restart drops them (orders coreDelivered), until Core's sweep confirms it. A
// cancel then leaves the leg as it is (the abort refuses a delivered order,
// orders.ErrDelivered) and moves no bin on outbound staging for it. The leg is
// the changeover's own and works the cell until confirmed, so the cancel waits
// for its confirm: then the changeover is cancelled, the style stays the
// outgoing one, the line points at its claim before the cancel, and nothing new
// is ordered.
func TestSingleRobotCancel_ADeliveredLeg(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		onPark bool // Core reports a bin on outbound staging
	}{
		{"the leg's trip finished", false},
		{"a bin stands on outbound staging", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			const out = "KSCO-OUT-L1"
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleConsume, protocol.SwapModeSingleRobot, false, false}},
				[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleConsume, protocol.SwapModeSingleRobot, false, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"}})
			coID := startKSChangeover(t, fx)
			leg := singleRobotLegOf(t, fx, coID)
			testutil.MustNoErr(t, fx.db.UpdateOrderStatus(leg, string(protocol.StatusDelivered)), "the leg delivered")
			// What Core reports once the leg has delivered: the incoming bin on
			// the line, the line's old bin at the outbound destination, staging
			// empty but for the case's bin.
			rows := map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-NEW"},
				"KSCO-DEST": {Occupied: true, PayloadCode: "PART-OLD"}}
			if c.onPark {
				rows[out] = protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OTHER"}
			}
			bridgeCore(t, fx.eng, ksNodeBinsStub(t, rows).URL)
			fx.holdRows(t, rows)
			before := orderHistory(t, fx.db, leg)

			rt, err := fx.db.GetProcessNodeRuntime(fx.nodeIDs["L1"])
			testutil.MustNoErr(t, err, "read the line's runtime")
			if err := fx.eng.CancelProcessChangeover(fx.processID); !errors.Is(err, ErrCancelAwaitsCore) {
				t.Fatalf("cancel with its leg delivered = %v, want ErrCancelAwaitsCore", err)
			}

			// What it sends: nothing for the delivered leg.
			msgs, err := fx.db.ListUnsentOutboxByType([]string{protocol.TypeOrderCancel})
			testutil.MustNoErr(t, err, "read the outbox")
			var sent []string
			for _, m := range msgs {
				var env protocol.Envelope
				testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "decode an outbox envelope")
				var cancel protocol.OrderCancel
				testutil.MustNoErr(t, env.DecodePayload(&cancel), "decode an order.cancel")
				sent = append(sent, cancel.OrderUUID+" "+cancel.Reason)
			}
			expectRows(t, "the order.cancel rows queued", sent, nil)

			// What the operator sees: the leg still delivered, so the Orders page
			// offers its Confirm, and the changeover cancelled.
			if o := orderRow(t, fx.db, leg); o.Status != protocol.StatusDelivered {
				t.Errorf("the delivered leg reads %s after the cancel, want delivered: its abort is refused", o.Status)
			}
			expectRows(t, "the leg's history", orderHistory(t, fx.db, leg), before)
			co, err := fx.db.GetProcessChangeoverByID(coID)
			testutil.MustNoErr(t, err, "read the changeover")
			if co.State != domain.ChangeoverCancelling {
				t.Errorf("the changeover reads %s with its leg delivered, want cancelling", co.State)
			}

			// Where the bin on outbound staging ends: nothing is moved for it.
			if moves := parkMoves(t, fx, out); len(moves) != 0 {
				t.Errorf("moves off %s = %+v, want none", out, moves)
			}

			// The leg's confirm, as its auto-confirm makes it once Core's
			// delivered facts land, finishes the cancel: its end reaches the
			// engine as at the plant (withCascade).
			withCascade(fx)
			proc, err := fx.db.GetProcess(fx.processID)
			testutil.MustNoErr(t, err, "read the process")
			live, err := fx.db.ListActiveOrders()
			testutil.MustNoErr(t, err, "read the live orders")
			testutil.MustNoErr(t, fx.eng.OrderManager().ConfirmDelivery(leg, 1), "the leg's confirm")
			if o := orderRow(t, fx.db, leg); o.Status != protocol.StatusConfirmed {
				t.Errorf("the leg reads %s after its confirm, want confirmed", o.Status)
			}
			if co, err := fx.db.GetProcessChangeoverByID(coID); err != nil || co.State != domain.ChangeoverCancelled {
				t.Errorf("after the leg's confirm the changeover reads %+v (%v), want cancelled", co, err)
			}
			after, err := fx.db.GetProcess(fx.processID)
			testutil.MustNoErr(t, err, "read the process")
			if styleOf(after.ActiveStyleID) != styleOf(proc.ActiveStyleID) || after.TargetStyleID != nil {
				t.Errorf("after the leg's confirm the process runs style %s, target %s; want %s, none",
					styleOf(after.ActiveStyleID), styleOf(after.TargetStyleID), styleOf(proc.ActiveStyleID))
			}
			rtAfter, err := fx.db.GetProcessNodeRuntime(fx.nodeIDs["L1"])
			testutil.MustNoErr(t, err, "read the line's runtime")
			if styleOf(rtAfter.ActiveClaimID) != styleOf(rt.ActiveClaimID) {
				t.Errorf("after the leg's confirm the line points at claim %s, want %s as before the cancel",
					styleOf(rtAfter.ActiveClaimID), styleOf(rt.ActiveClaimID))
			}
			liveAfter, err := fx.db.ListActiveOrders()
			testutil.MustNoErr(t, err, "read the live orders")
			had := map[int64]bool{}
			for _, o := range live {
				had[o.ID] = true
			}
			for _, o := range liveAfter {
				if !had[o.ID] {
					t.Errorf("the leg's confirm made order %d (%s %s->%s), want nothing new", o.ID, o.OrderType,
						o.SourceNode, o.DeliveryNode)
				}
			}
		})
	}
}

// singleRobotLegOf is the single-robot changeover's one order: its one task's
// swap, which parks the incoming bin on inbound staging (SPOT) itself.
func singleRobotLegOf(t *testing.T, fx *coFixture, coID int64) int64 {
	t.Helper()
	tasks, err := fx.db.ListChangeoverNodeTasks(coID)
	testutil.MustNoErr(t, err, "tasks")
	for _, task := range tasks {
		if task.NextMaterialOrderID != nil {
			t.Fatalf("task %d links a stage order %d: the single robot's changeover is one order", task.ID, *task.NextMaterialOrderID)
		}
		if task.OldMaterialReleaseOrderID != nil {
			return *task.OldMaterialReleaseOrderID
		}
	}
	t.Fatalf("no order on the changeover's tasks")
	return 0
}
