package engine

import (
	"errors"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
)

// A REFILL THAT LANDS ON A SPOT NOBODY KEEPS IT FOR GOES HOME.
//
// A refill already with the fleet cannot be cancelled. A changeover cancelled
// while the incoming style's refill flies leaves that bin landing on a spot the
// staying style keeps, after the cancel has decided the spot (sim F3). The
// landing and the bins copy showing the bin are the keeper's decision points,
// for the claim the spot is kept for at that moment: a bin that is not its
// spare is taken home, judged by what it is.

// withCascade gives the fixture the production order emitter, so a status
// change runs the completion cascade (and its kick) as it does in the plant.
func withCascade(fx *coFixture) {
	fx.eng.orderMgr = orders.NewManager(fx.db, &orderEmitter{bus: fx.eng.Events}, "test.station")
}

// land confirms an order as Core's confirm does.
func land(t *testing.T, fx *coFixture, id int64) {
	t.Helper()
	o, err := fx.db.GetOrder(id)
	testutil.MustNoErr(t, err, "order")
	testutil.MustNoErr(t, fx.eng.orderMgr.ApplyCoreStatus(o, protocol.StatusConfirmed, "landed"), "confirm")
}

// liveSpot is the live (non-terminal) refills to and returns from a spot.
func liveSpot(t *testing.T, fx *coFixture, spot string) (refills, returns []domain.Order) {
	t.Helper()
	rows, err := fx.db.ListActiveOrders()
	testutil.MustNoErr(t, err, "orders")
	for _, o := range rows {
		if protocol.IsTerminal(o.Status) {
			continue
		}
		switch {
		case isRetrieve(o.OrderType) && o.DeliveryNode == spot:
			refills = append(refills, o)
		case o.OrderType == protocol.OrderTypeMove && o.SourceNode == spot && o.DeliveryNode != "L1":
			returns = append(returns, o)
		}
	}
	return refills, returns
}

func seedLanding(t *testing.T, role protocol.ClaimRole, rows map[string]protocol.NodeBinInfo) *coFixture {
	t.Helper()
	fx := seedKeepStagedChangeover(t,
		[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", role, protocol.SwapModeTwoRobot, true, false}},
		[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", role, protocol.SwapModeTwoRobot, true, false}},
		rows)
	withCascade(fx)
	return fx
}

func lineRows(role protocol.ClaimRole) map[string]protocol.NodeBinInfo {
	line := protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-OLD"}
	if role == protocol.ClaimRoleProduce {
		line = protocol.NodeBinInfo{Occupied: true}
	}
	return map[string]protocol.NodeBinInfo{"L1": line, "SPOT": {}}
}

var bothRoles = []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce}

// keeperRefillsBehindTheLegs finishes the changeover's legs and runs the keeper,
// which refills the spot for the claim it is kept for (keptFor): the incoming
// style's, until cutover. The changeover itself orders no refill.
func keeperRefillsBehindTheLegs(t *testing.T, fx *coFixture) {
	t.Helper()
	for _, o := range mustActive(t, fx) {
		if o.OrderType == orders.TypeComplex {
			testutil.MustNoErr(t, fx.db.UpdateOrderStatus(o.ID, string(protocol.StatusConfirmed)), "the leg is done")
		}
	}
	node, err := fx.db.GetProcessNode(fx.nodeIDs["L1"])
	testutil.MustNoErr(t, err, "node")
	fx.eng.keepSpot(node, fx.eng.spotClaimAt(node), keeperSweep)
}

// (a) A changeover is armed and the incoming style's refill lands before
// cutover: it is what the spot is being kept for, and it stays.
func TestKeepStagedLanding_IncomingRefillBeforeCutoverStays(t *testing.T) {
	t.Parallel()
	for _, role := range bothRoles {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			fx := seedLanding(t, role, lineRows(role))
			startKSChangeover(t, fx)
			keeperRefillsBehindTheLegs(t, fx)
			refills, _ := liveSpot(t, fx, "SPOT")
			if len(refills) != 1 || refills[0].PayloadCode != "PART-NEW" {
				t.Fatalf("fixture: the keeper's refills for the incoming style = %+v, want one of PART-NEW", refills)
			}
			land(t, fx, refills[0].ID)
			if _, returns := liveSpot(t, fx, "SPOT"); len(returns) != 0 {
				t.Fatalf("the incoming style's refill landing before cutover was sent back: %+v", returns)
			}
		})
	}
}

// (b) The changeover is cancelled with the incoming style's refill already
// flying. One the keeper made behind the changeover's live leg carries the
// changeover's episode (liftingOrigin): Core's act, naming the spot, ends it
// (its recovery takes the bin home), and the Edge orders no return for it. One
// of no episode is not the changeover's, and the act takes the changeover's
// own alone: it lands after the cancel decided the spot, and once the bins
// copy shows it the keeper takes it home, naming it, carrying its part, an
// empty untagged; a produce empty here rides a carrier the staying part does
// not.
func TestKeepStagedLanding_FlownIncomingRefillAtCancel(t *testing.T) {
	t.Parallel()
	incoming := func(t *testing.T, fx *coFixture) *domain.Order {
		t.Helper()
		refills, _ := liveSpot(t, fx, "SPOT")
		for i := range refills {
			if refills[i].PayloadCode == "PART-NEW" {
				return &refills[i]
			}
		}
		return nil
	}
	for _, role := range bothRoles {
		t.Run(string(role)+"/of the changeover's episode, Core's act ends it", func(t *testing.T) {
			t.Parallel()
			fx := seedLanding(t, role, lineRows(role))
			startKSChangeover(t, fx)
			keeperRefillsBehindTheLegs(t, fx)
			markSpotOrdersFlown(t, fx, "SPOT", 1)
			flown := incoming(t, fx)
			if flown == nil {
				t.Fatal("fixture: no incoming-style refill flying at the cancel")
			}
			co, err := fx.db.GetActiveProcessChangeover(fx.processID)
			testutil.MustNoErr(t, err, "the changeover")
			_, err = fx.db.Exec(`UPDATE orders SET origin_id = ? WHERE id = ?`, fx.eng.changeoverOrigin(co.ID).ID, flown.ID)
			testutil.MustNoErr(t, err, "made behind the changeover's live leg, on its episode")

			testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")

			if o, err := fx.db.GetOrder(flown.ID); err != nil || o.Status != orders.StatusCancelled {
				t.Errorf("the flown refill reads %+v (%v) after the cancel, want ended by Core's act", o, err)
			}
			if _, returns := liveSpot(t, fx, "SPOT"); len(returns) != 0 {
				t.Errorf("returns after the cancel = %+v, want none: the recovery takes the bin home", returns)
			}
		})
		t.Run(string(role)+"/of no episode, it lands and goes home", func(t *testing.T) {
			t.Parallel()
			rows := lineRows(role)
			fx := seedLanding(t, role, rows)
			landed := protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-NEW"}
			if role == protocol.ClaimRoleProduce {
				fx.eng.SetPayloadBinTypes(ksCatalog(map[string]string{"PART-OLD": "TYPE-A", "PART-NEW": "TYPE-B"}))
				landed = protocol.NodeBinInfo{Occupied: true, BinTypeCode: "TYPE-B"}
			}
			startKSChangeover(t, fx)
			keeperRefillsBehindTheLegs(t, fx)
			markSpotOrdersFlown(t, fx, "SPOT", 1)
			testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")
			coreFor(t, fx.eng).answer(t, fx.eng) // Core's answer to the CANCEL's act
			flown := incoming(t, fx)
			if flown == nil {
				t.Fatal("fixture: no incoming-style refill survived the cancel in flight")
			}

			land(t, fx, flown.ID)
			rows["SPOT"] = landed
			fx.holdRows(t, rows)

			_, returns := liveSpot(t, fx, "SPOT")
			if len(returns) != 1 || !takenHome(returns[0]) {
				t.Fatalf("returns after the landing = %+v, want one take-home naming the landed bin", returns)
			}
			want := "PART-NEW"
			if role == protocol.ClaimRoleProduce {
				want = ""
			}
			if returns[0].PayloadCode != want {
				t.Errorf("the return carries %q, want %q", returns[0].PayloadCode, want)
			}
		})
	}
}

// One return per bin: the landing sends it back, and a keeper pass in the next
// moment, which Core answers with the same wrong bin still on the spot, counts
// that return as the spare leaving instead of sending it back again. And the
// return's own completion, which is a decision point like any order's end, finds
// the spot bare with a refill already coming and orders nothing. The refill set
// down before Core's act reached it, so the act names nothing.
func TestKeepStagedLanding_OneReturnPerBin_AndAReturnOrdersNothing(t *testing.T) {
	t.Parallel()
	rows := lineRows(protocol.ClaimRoleConsume)
	fx := seedLanding(t, protocol.ClaimRoleConsume, rows)
	coreFor(t, fx.eng).orders = pickNothing
	startKSChangeover(t, fx)
	keeperRefillsBehindTheLegs(t, fx)
	markSpotOrdersFlown(t, fx, "SPOT", 1)
	testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")
	coreFor(t, fx.eng).answer(t, fx.eng) // Core's answer to the CANCEL's act
	refills, _ := liveSpot(t, fx, "SPOT")
	for _, r := range refills {
		if r.PayloadCode == "PART-NEW" {
			land(t, fx, r.ID)
		}
	}
	rows["SPOT"] = protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-NEW"}
	bridgeCore(t, fx.eng, ksNodeBinsStub(t, rows).URL)
	fx.holdRows(t, rows)

	fx.eng.sweepCellLevels()
	_, returns := liveSpot(t, fx, "SPOT")
	if len(returns) != 1 {
		t.Fatalf("returns = %d after the landing and the keeper's pass, want 1", len(returns))
	}

	before, err := fx.db.ListActiveOrdersByProcessNode(fx.nodeIDs["L1"])
	testutil.MustNoErr(t, err, "rows")
	rows["SPOT"] = protocol.NodeBinInfo{} // the return lifted the bin
	bridgeCore(t, fx.eng, ksNodeBinsStub(t, rows).URL)
	fx.holdRows(t, rows)
	land(t, fx, returns[0].ID)
	after, err := fx.db.ListActiveOrdersByProcessNode(fx.nodeIDs["L1"])
	testutil.MustNoErr(t, err, "rows")
	if len(after) != len(before)-1 {
		t.Fatalf("live orders %d -> %d when the return completed, want one fewer and nothing new", len(before), len(after))
	}
}

// F5: a cancel with the staying style's spare already leaving on START's flown
// return waits for it: the return is the changeover's own and works the cell
// until it lands (a plain order's departure is not stamped before terminal).
// Core's act ends the legs; meanwhile the keeper at the changing spot orders
// nothing. The return's landing finishes the cancel, whose writes are the
// keeper's decision point for the staying claim (keepCancelledSpots): one
// refill of the staying part onto the bare spot, and the keeper's sweep
// orders no second.
func TestKeepStagedChangeover_CancelWaitsForItsReturnAlreadyFlying(t *testing.T) {
	t.Parallel()
	rows := map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"},
		"SPOT": {Occupied: true, PayloadCode: "PART-OLD"}}
	fx := seedLanding(t, protocol.ClaimRoleConsume, rows)
	coID := startKSChangeover(t, fx)
	_, returns := liveSpot(t, fx, "SPOT")
	if len(returns) != 1 {
		t.Fatalf("fixture: the start made %d returns, want 1", len(returns))
	}
	testutil.MustNoErr(t, fx.db.UpdateOrderStatus(returns[0].ID, string(protocol.StatusInTransit)), "the return flies")

	if err := fx.eng.CancelProcessChangeover(fx.processID); !errors.Is(err, ErrCancelAwaitsCore) {
		t.Fatalf("cancel with its return flying = %v, want ErrCancelAwaitsCore", err)
	}

	if legs := changeoverLegs(t, fx); len(legs) != 0 {
		t.Fatalf("fixture: %d legs live after the cancel, want Core's act to have ended them", len(legs))
	}
	oldRefills := func() int {
		refills, _ := liveSpot(t, fx, "SPOT")
		n := 0
		for _, r := range refills {
			if r.PayloadCode == "PART-OLD" {
				n++
			}
		}
		return n
	}
	if refills, returns := liveSpot(t, fx, "SPOT"); len(returns) != 1 || len(refills) != 0 {
		t.Errorf("while the cancel waits: %d returns and %d refills live, want the one flying and none", len(returns),
			len(refills))
	}
	rows["SPOT"] = protocol.NodeBinInfo{}
	fx.holdRows(t, rows)
	land(t, fx, returns[0].ID)
	if co, err := fx.db.GetProcessChangeoverByID(coID); err != nil || co.State != domain.ChangeoverCancelled {
		t.Fatalf("the changeover reads %+v (%v) once its return landed, want cancelled", co, err)
	}
	if _, returns := liveSpot(t, fx, "SPOT"); len(returns) != 0 {
		t.Errorf("returns after the cancel = %d, want none: the cancel orders no second", len(returns))
	}
	if n := oldRefills(); n != 1 {
		t.Fatalf("PART-OLD refills at the return's landing = %d, want 1", n)
	}
	fx.eng.sweepCellLevels()
	if n := oldRefills(); n != 1 {
		t.Fatalf("PART-OLD refills after the keeper's sweep = %d, want the one still", n)
	}
}

// A CANCEL whose act ends the spare's return before its robot lifted it, after
// the changeover's legs: the spare stays on the spot, the staying part's. The
// keeper decides at Core's answer, not at the legs' ends, when the return
// still read live and the spare as leaving.
func TestKeepStagedChangeover_ACancelsActEndingTheReturnLeavesTheSpare(t *testing.T) {
	t.Parallel()
	rows := map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"},
		"SPOT": {Occupied: true, PayloadCode: "PART-OLD"}}
	fx := seedLanding(t, protocol.ClaimRoleConsume, rows)
	startKSChangeover(t, fx)
	_, returns := liveSpot(t, fx, "SPOT")
	if len(returns) != 1 {
		t.Fatalf("fixture: the start made %d returns, want 1", len(returns))
	}
	ret := returns[0]
	testutil.MustNoErr(t, fx.db.UpdateOrderStatus(ret.ID, string(protocol.StatusInTransit)), "a robot takes the return")
	core := coreFor(t, fx.eng)
	core.mu.Lock()
	core.orders = func(kind string, ask protocol.ChangeoverAsk) []protocol.ChangeoverOrder {
		picks := coreLikePicks(fx.eng, ask, nil)
		if kind == protocol.AskChangeoverAct {
			picks = append(picks, protocol.ChangeoverOrder{OrderUUID: ret.UUID, Node: "SPOT",
				Verdict: protocol.ChangeoverCancel, Why: "its robot has lifted nothing"})
		}
		return picks
	}
	core.mu.Unlock()

	testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")

	if legs := changeoverLegs(t, fx); len(legs) != 0 {
		t.Fatalf("fixture: %d legs live after the cancel, want Core's act to have ended them", len(legs))
	}
	refills, returns := liveSpot(t, fx, "SPOT")
	if len(returns) != 0 {
		t.Fatalf("returns after the cancel = %d, want the one Core ended gone", len(returns))
	}
	if len(refills) != 0 {
		t.Fatalf("the keeper ordered %d refill(s) behind a spare Core's act left on the spot: %+v", len(refills), refills)
	}
	fx.eng.sweepCellLevels()
	if refills, _ := liveSpot(t, fx, "SPOT"); len(refills) != 0 {
		t.Fatalf("refills after the keeper's sweep = %d, want none", len(refills))
	}
}

// A produce changeover between parts on different carriers, cancelled before
// the outgoing empty left the spot: the empty standing there is of the staying
// part's carrier. The start sends it back; the cancel keeps it.
func TestKeepStagedChangeover_CancelKeepsTheStayingStylesEmpty(t *testing.T) {
	t.Parallel()
	fx := seedLanding(t, protocol.ClaimRoleProduce,
		map[string]protocol.NodeBinInfo{"L1": {Occupied: true}, "SPOT": {Occupied: true, BinTypeCode: "TYPE-A"}})
	fx.eng.SetPayloadBinTypes(ksCatalog(map[string]string{"PART-OLD": "TYPE-A", "PART-NEW": "TYPE-B"}))
	startKSChangeover(t, fx)
	if _, returns := liveSpot(t, fx, "SPOT"); len(returns) != 1 {
		t.Fatalf("fixture: the start made %d returns of the outgoing empty, want 1", len(returns))
	}

	testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")

	refills, returns := liveSpot(t, fx, "SPOT")
	if len(returns) != 0 {
		t.Fatalf("the cancel sent the staying style's own empty back: %+v", returns)
	}
	if len(refills) != 0 {
		t.Fatalf("the cancel ordered %d refill(s) with the staying style's empty still standing", len(refills))
	}
}
