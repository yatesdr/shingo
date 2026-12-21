package engine

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
)

// A SPARE ON A KEEP-STAGED SPOT IS JUDGED BY ITS CARRIER, FULL OR EMPTY.
//
// The node-bins read every decision point makes says what stands on the spot,
// carrier type included. A spare is right when the claim's part may ride that
// carrier, by the catalog Core sends with the node list: the part's carriers,
// or any carrier when the part has none listed — Core's own rule at the
// pickup. These drive each decision point end to end against a Core stub.

const (
	ksTypeA = "TYPE-A"
	ksTypeB = "TYPE-B"
)

// ksCatalog is a catalog in which each part rides one carrier.
func ksCatalog(rides map[string]string) []protocol.PayloadBinTypeInfo {
	var out []protocol.PayloadBinTypeInfo
	for part, carrier := range rides {
		out = append(out, protocol.PayloadBinTypeInfo{PayloadCode: part, BinTypeCode: carrier})
	}
	return out
}

// An empty of a carrier the part does not ride is wrong at every decision point.
// A changeover's start and cancel, which change what the spot is kept for, send
// it back; the keeper refills the spot behind it. On a running line the keeper
// takes it home and orders the spare at its lift, and a request builds its
// market swap, which Core holds while the wrong empty occupies the staging spot.
func TestKeepStagedCarrier_AWrongCarrierAtEveryDecision(t *testing.T) {
	t.Parallel()
	wrong := protocol.NodeBinInfo{Occupied: true, BinTypeCode: ksTypeB}

	t.Run("request", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot,
			map[string]protocol.NodeBinInfo{ksLine: {Occupied: true}, ksSpot: wrong})
		eng.SetPayloadBinTypes(ksCatalog(map[string]string{ksPart: ksTypeA}))
		_, err := eng.RequestProduceSwap(nodeID, 0)
		testutil.MustNoErr(t, err, "request")
		if got := swapFetchesFrom(t, eng, db, nodeID); got != "market" {
			t.Errorf("the swap fetches from %q, want the market: the wrong empty is not a spare", got)
		}
		if got := readSpotOrders(t, db, nodeID); got.returns != 0 || got.refills != 0 {
			t.Fatalf("returns=%d refills=%d from a request, want none: the keeper decides the spot",
				got.returns, got.refills)
		}
	})

	t.Run("level sweep", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot,
			map[string]protocol.NodeBinInfo{ksLine: {Occupied: true}, ksSpot: wrong})
		eng.SetPayloadBinTypes(ksCatalog(map[string]string{ksPart: ksTypeA}))
		holdingSwap(t, db, nodeID)
		eng.sweepCellLevels()
		if got := readSpotOrders(t, db, nodeID); got.returns != 1 || got.refills != 0 {
			t.Fatalf("returns=%d refills=%d, want the wrong empty taken home and nothing ahead of its lift",
				got.returns, got.refills)
		}
	})

	t.Run("changeover start", func(t *testing.T) {
		t.Parallel()
		// The line changes over and its part does not: the empty standing there
		// was always wrong for it.
		fx := seedKeepStagedChangeover(t,
			[]coClaim{{"L1", "SPOT", "SRC", "PART-A", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot, true, true}},
			[]coClaim{{"L1", "SPOT", "SRC", "PART-A", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot, true, false}},
			map[string]protocol.NodeBinInfo{"L1": {Occupied: true}, "SPOT": wrong})
		fx.eng.SetPayloadBinTypes(ksCatalog(map[string]string{"PART-A": ksTypeA}))
		startKSChangeover(t, fx)
		got := readSpotTraffic(t, fx, "SPOT")
		// The leaving claim marks its line, so this start is a tool change whose
		// leg holds the new carrier on the spot: the leg itself takes the wrong
		// empty back to SRC first, in front of its own fetch, and the start orders
		// no return of its own (a spare of the leaving style is moved out first, so
		// no return can arrive after the hold).
		if len(got.returns) != 0 || len(got.refills) != 0 {
			t.Fatalf("returns=%+v refills=%v, want none from the start: the tool change's leg carries the spare",
				got.returns, got.refills)
		}
		if !legCarriesSpotTo(t, fx, "L1", "SPOT", "SRC") {
			t.Fatal("no leg of L1 lifts the wrong empty off SPOT and sets it down at SRC before holding on SPOT")
		}
	})

	t.Run("changeover cancel", func(t *testing.T) {
		t.Parallel()
		rows := map[string]protocol.NodeBinInfo{"L1": {Occupied: true}, "SPOT": {Occupied: true, BinTypeCode: ksTypeA}}
		fx := seedKeepStagedChangeover(t,
			[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot, true, false}},
			[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot, true, false}},
			rows)
		fx.eng.SetPayloadBinTypes(ksCatalog(map[string]string{"PART-OLD": ksTypeA, "PART-NEW": ksTypeA}))
		startKSChangeover(t, fx)
		// An empty of a carrier neither part rides reached the spot by hand.
		rows["SPOT"] = wrong
		bridgeCore(t, fx.eng, ksNodeBinsStub(t, rows).URL)
		fx.holdRows(t, rows)
		testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")
		// It is taken home, where Core chooses.
		got := readSpotTraffic(t, fx, "SPOT")
		if len(got.returns) != 1 || !takenHome(got.returns[0]) || len(got.refills) != 0 {
			t.Fatalf("returns=%+v refills=%v, want the wrong empty taken home and no refill from the cancel",
				got.returns, got.refills)
		}
	})
}

// A full or a partial of the part on a carrier the part does not ride is wrong
// too: Core's pickup refuses it (BinUnavailableReasonFor asks the carrier of
// every bin), so the Edge does not count it a spare. A request builds the
// market swap, the keeper takes the full home, and a changeover to that part
// sends it back rather than lifting it.
func TestKeepStagedCarrier_AFullOrPartialOnAWrongCarrierIsNotASpare(t *testing.T) {
	t.Parallel()
	wrong := protocol.NodeBinInfo{Occupied: true, PayloadCode: ksPart, BinTypeCode: ksTypeB}
	rows := map[string]protocol.NodeBinInfo{ksLine: {Occupied: true, PayloadCode: ksPart},
		ksPair: onDeckCarrier(protocol.ClaimRoleConsume), ksSpot: wrong}

	t.Run("produce request, a partial", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot,
			map[string]protocol.NodeBinInfo{ksLine: {Occupied: true}, ksSpot: {Occupied: true, PayloadCode: ksPart,
				BinTypeCode: ksTypeB, UOPRemaining: 17, UOPCapacity: 40}})
		eng.SetPayloadBinTypes(ksCatalog(map[string]string{ksPart: ksTypeA}))
		_, err := eng.RequestProduceSwap(nodeID, 0)
		testutil.MustNoErr(t, err, "request")
		if got := swapFetchesFrom(t, eng, db, nodeID); got != "market" {
			t.Errorf("the swap fetches from %q, want the market: Core's pickup refuses the partial's carrier", got)
		}
	})

	t.Run("request", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, rows)
		eng.SetPayloadBinTypes(ksCatalog(map[string]string{ksPart: ksTypeA}))
		_, err := eng.RequestNodeMaterial(nodeID, 1)
		testutil.MustNoErr(t, err, "request")
		if got := swapFetchesFrom(t, eng, db, nodeID); got != "market" {
			t.Errorf("the swap fetches from %q, want the market: Core's pickup refuses the full's carrier", got)
		}
	})

	t.Run("level sweep", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID, _ := keepStagedCell(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, rows)
		eng.SetPayloadBinTypes(ksCatalog(map[string]string{ksPart: ksTypeA}))
		eng.sweepCellLevels()
		if got := readSpotOrders(t, db, nodeID); got.refills != 0 || got.returns != 1 {
			t.Fatalf("refills=%d returns=%d with the full on a wrong carrier, want it taken home and nothing coming",
				got.refills, got.returns)
		}
	})

	t.Run("changeover start", func(t *testing.T) {
		t.Parallel()
		fx := seedKeepStagedChangeover(t,
			[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
			[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot, true, false}},
			map[string]protocol.NodeBinInfo{"L1": {Occupied: true, PayloadCode: "PART-OLD"},
				"SPOT": {Occupied: true, PayloadCode: "PART-NEW", BinTypeCode: ksTypeB}})
		fx.eng.SetPayloadBinTypes(ksCatalog(map[string]string{"PART-OLD": ksTypeA, "PART-NEW": ksTypeA}))
		startKSChangeover(t, fx)
		if got := readSpotTraffic(t, fx, "SPOT"); len(got.returns) != 1 {
			t.Fatalf("returns = %+v, want the PART-NEW full on a wrong carrier sent back", got.returns)
		}
		if legsTakeTheSpare(t, fx) {
			t.Error("a leg of the changeover takes the full off SPOT as its spare: Core's pickup refuses its carrier")
		}
	})
}

// A CANCEL DECIDES THE SPOT THE SAME WHATEVER THE CLOCKS SAY. The changeover's
// start is stamped by the engine clock and an order row by the database's;
// in the sped-up sim they disagree. Here the incoming style's empty, of a
// carrier the staying part does not ride, has landed on the spot, and the
// start is stamped behind it, then ahead of it.
func TestKeepStagedCarrier_ACancelDecidesTheSameAtAnyClock(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		start time.Duration // the start's stamp relative to the landed refill's row
	}{
		{"engine clock behind wall time", -time.Minute},
		{"engine clock ahead of wall time", time.Hour},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rows := map[string]protocol.NodeBinInfo{"L1": {Occupied: true}, "SPOT": {Occupied: true, BinTypeCode: ksTypeA}}
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot, true, false}},
				[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot, true, false}},
				rows)
			fx.eng.SetPayloadBinTypes(ksCatalog(map[string]string{"PART-OLD": ksTypeA, "PART-NEW": ksTypeB}))
			coID := startKSChangeover(t, fx)
			if got := readSpotTraffic(t, fx, "SPOT"); len(got.returns) != 1 || len(got.refills) != 0 {
				t.Fatalf("fixture: start made returns=%d refills=%v, want 1 and none", len(got.returns), got.refills)
			}
			// The keeper refills behind the leaving empty, for the incoming style.
			keeperRefillsBehindTheLegs(t, fx)
			// The return went, and that PART-NEW refill landed: an empty of TYPE-B.
			landed := int64(0)
			live, err := fx.db.ListActiveOrders()
			testutil.MustNoErr(t, err, "orders")
			for _, o := range live {
				if o.OrderType == orders.TypeRetrieve && o.DeliveryNode == "SPOT" && landed == 0 {
					landed = o.ID
				}
			}
			stamp := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
			_, err = fx.db.DB.Exec(`UPDATE orders SET status=?, created_at=? WHERE id=?`,
				string(protocol.StatusConfirmed), stamp.Format(time.RFC3339), landed)
			testutil.MustNoErr(t, err, "the refill landed")
			_, err = fx.db.DB.Exec(`UPDATE process_changeovers SET started_at=? WHERE id=?`,
				stamp.Add(c.start).Format(time.RFC3339), coID)
			testutil.MustNoErr(t, err, "the start's stamp")
			rows["SPOT"] = protocol.NodeBinInfo{Occupied: true, BinTypeCode: ksTypeB}
			bridgeCore(t, fx.eng, ksNodeBinsStub(t, rows).URL)
			fx.holdRows(t, rows)

			testutil.MustNoErr(t, fx.eng.CancelProcessChangeover(fx.processID), "cancel")

			got := readSpotTraffic(t, fx, "SPOT")
			if len(got.returns) != 1 || !takenHome(got.returns[0]) {
				t.Fatalf("returns = %+v, want the incoming style's empty taken home", got.returns)
			}
			// The cancel orders nothing for the staying style; the keeper does, at
			// the empty's lift.
			oldRefills := func() int {
				n := 0
				for _, o := range mustActive(t, fx) {
					if o.OrderType == orders.TypeRetrieve && o.DeliveryNode == "SPOT" && o.PayloadCode == "PART-OLD" {
						n++
					}
				}
				return n
			}
			fx.eng.sweepCellLevels()
			if n := oldRefills(); n != 0 {
				t.Fatalf("PART-OLD refills with the incoming empty still standing = %d, want none ahead of its lift", n)
			}
			rows["SPOT"] = protocol.NodeBinInfo{}
			fx.holdRows(t, rows)
			fx.eng.sweepCellLevels()
			if n := oldRefills(); n != 1 {
				t.Fatalf("PART-OLD refills once the spot reads bare = %d, want 1", n)
			}
		})
	}
}

// A PART CHANGE BETWEEN PARTS THAT RIDE THE SAME CARRIER KEEPS THE EMPTY. The
// empty standing on the spot serves the incoming part: nothing goes back, the
// changeover's own leg lifts it, and the start orders no refill (the keeper's,
// at the lift).
func TestKeepStagedCarrier_ASameCarrierPartChangeKeepsTheEmpty(t *testing.T) {
	t.Parallel()
	for _, mode := range []protocol.SwapMode{protocol.SwapModeTwoRobot, protocol.SwapModeSingleRobot,
		protocol.SwapModeSequential, protocol.SwapModeTwoRobotPressIndex} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleProduce, mode, true, false}},
				[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleProduce, mode, true, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true}, "SPOT": {Occupied: true, BinTypeCode: ksTypeA}})
			fx.eng.SetPayloadBinTypes(ksCatalog(map[string]string{"PART-OLD": ksTypeA, "PART-NEW": ksTypeA}))
			startKSChangeover(t, fx)
			got := readSpotTraffic(t, fx, "SPOT")
			if len(got.returns) != 0 || len(got.refills) != 0 {
				t.Fatalf("returns=%d refills=%v, want none back and no refill from the start",
					len(got.returns), got.refills)
			}
			if !planLiftsSpotFor(t, fx) {
				t.Errorf("no leg takes the empty standing on the spot, which suits the incoming part")
			}
		})
	}
}

// planLiftsSpotFor reports whether the started changeover's own legs pick up
// at the spot: a live complex order of the line with a pickup there.
func planLiftsSpotFor(t *testing.T, fx *coFixture) bool {
	t.Helper()
	for _, o := range mustActive(t, fx) {
		if o.OrderType != orders.TypeComplex {
			continue
		}
		raw, err := fx.db.GetOrderStepsJSON(o.ID)
		testutil.MustNoErr(t, err, "steps")
		steps, err := decodeSteps(raw)
		testutil.MustNoErr(t, err, "decode steps")
		for _, s := range steps {
			if s.Action == protocol.ActionPickup && s.Node == "SPOT" {
				return true
			}
		}
	}
	return false
}

func mustActive(t *testing.T, fx *coFixture) []domain.Order {
	t.Helper()
	live, err := fx.db.ListActiveOrders()
	testutil.MustNoErr(t, err, "orders")
	return live
}

// legCarriesSpotTo reports whether a live leg of line lifts the bin off spot,
// sets it down at dest, and later holds on spot: the tool change's leg moving
// a leaving style's spare out before its own hold (carryOutFirst).
func legCarriesSpotTo(t *testing.T, fx *coFixture, line, spot, dest string) bool {
	t.Helper()
	live, err := fx.db.ListActiveOrders()
	testutil.MustNoErr(t, err, "orders")
	for _, o := range live {
		if o.ProcessNodeID == nil || *o.ProcessNodeID != fx.nodeIDs[line] {
			continue
		}
		steps, err := fx.eng.storedStepsOf(o.ID)
		if err != nil {
			continue
		}
		lifted, setDown := false, false
		for _, s := range steps {
			switch {
			case s.Action == protocol.ActionPickup && s.Node == spot && !lifted:
				lifted = true
			case lifted && !setDown && s.Action == protocol.ActionDropoff && s.Node == dest:
				setDown = true
			case setDown && s.Action == protocol.ActionWait && s.Node == spot:
				return true
			}
		}
	}
	return false
}
