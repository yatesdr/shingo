package engine

import (
	"cmp"
	"errors"
	"fmt"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	"shingoedge/release"
	"shingoedge/store/processes"
)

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

// TestSpareIsRight: a bin is the spare by what it carries, full or empty, and by
// its carrier: the claim's part may ride it by the catalog Core sent (any carrier,
// for a part the catalog does not list), Core's own rule at the pickup.
// TestProducePartialsPin_KeeperReadsAPartialOnTheSpot has a produce line's partials.
func TestSpareIsRight(t *testing.T) {
	t.Parallel()
	consume, produce := protocol.ClaimRoleConsume, protocol.ClaimRoleProduce
	rides := ksCatalog(map[string]string{ksPart: ksTypeA})
	for _, c := range []struct {
		name    string
		role    protocol.ClaimRole
		row     protocol.NodeBinsRow
		catalog []protocol.PayloadBinTypeInfo
		want    bool
	}{
		{"bare", consume, protocol.NodeBinsRow{}, rides, false},
		{"consume: a full of the part", consume, protocol.NodeBinsRow{Occupied: true, PayloadCode: ksPart, BinTypeCode: ksTypeA}, rides, true},
		{"consume: a partial of the part", consume, protocol.NodeBinsRow{Occupied: true, PayloadCode: ksPart, BinTypeCode: ksTypeA, Partial: true}, rides, true},
		{"consume: the part on a carrier it does not ride", consume, protocol.NodeBinsRow{Occupied: true, PayloadCode: ksPart, BinTypeCode: ksTypeB}, rides, false},
		{"consume: another part", consume, protocol.NodeBinsRow{Occupied: true, PayloadCode: "PART-OTHER", BinTypeCode: ksTypeA}, rides, false},
		{"consume: an empty", consume, protocol.NodeBinsRow{Occupied: true, BinTypeCode: ksTypeA}, rides, false},
		{"produce: an empty", produce, protocol.NodeBinsRow{Occupied: true, BinTypeCode: ksTypeA}, rides, true},
		{"produce: an empty of a carrier the part does not ride", produce, protocol.NodeBinsRow{Occupied: true, BinTypeCode: ksTypeB}, rides, false},
		{"produce: any carrier for a part the catalog does not list", produce, protocol.NodeBinsRow{Occupied: true, BinTypeCode: ksTypeB}, nil, true},
		{"produce: a full of the part", produce, protocol.NodeBinsRow{Occupied: true, PayloadCode: ksPart, BinTypeCode: ksTypeA}, rides, false},
	} {
		if got := spareIsRight(&processes.NodeClaim{Role: c.role, PayloadCode: ksPart}, c.row, c.catalog); got != c.want {
			t.Errorf("%s: spareIsRight = %v, want %v", c.name, got, c.want)
		}
	}
}

// A TOOL CHANGE'S LEG CLEARS THE SPOT IT HOLDS ON, WHATEVER START KNOWS OF IT:
// it lifts what is in the way there first, and Core says what that is. A person's
// stop of keep-staged leaves the bin where it stands.
func TestToolChange_ItsLegClearsTheSpotItHoldsOn(t *testing.T) {
	t.Parallel()
	for name, spot := range map[string]protocol.NodeBinInfo{"a wrong bin": {Occupied: true, BinTypeCode: ksTypeB},
		"the right one": {Occupied: true, BinTypeCode: ksTypeA}, "bare": {}} {
		for _, stopped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, stopped %v", name, stopped), func(t *testing.T) {
				t.Parallel()
				fx := seedKeepStagedChangeover(t,
					[]coClaim{{"L1", "SPOT", "SRC", "PART-A", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot, true, true}},
					[]coClaim{{"L1", "SPOT", "SRC", "PART-A", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot, true, false}},
					map[string]protocol.NodeBinInfo{"L1": {Occupied: true}, "SPOT": spot})
				fx.eng.SetPayloadBinTypes(ksCatalog(map[string]string{"PART-A": ksTypeA}))
				if stopped {
					holdAt(t, fx.eng, fx.nodeIDs["L1"], domain.KeeperKeepStaged, domain.HoldPerson, time.Now(), "Pat")
				}
				startKSChangeover(t, fx)
				if got := legClearsSpot(t, fx, "L1", "SPOT", "SRC"); got == stopped {
					t.Fatalf("L1's leg lifts what is in the way off SPOT before it holds there: %v, want %v", got, !stopped)
				}
			})
		}
	}
}

// TestToolChange_ALeavingRowWithNoSourceStillHasItsSpotCleared: the leaving
// style kept a spare on the spot and names no inbound source, and the entering
// one keeps none there. The leg that holds at the spot still takes the spare off
// first, to where its own bin comes from.
func TestToolChange_ALeavingRowWithNoSourceStillHasItsSpotCleared(t *testing.T) {
	t.Parallel()
	for name, source := range map[string]string{"a source": "SRC-OLD", "none": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-A", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot, true, true}},
				[]coClaim{{"L1", "SPOT", "SRC", "PART-A", protocol.ClaimRoleProduce, protocol.SwapModeTwoRobot, false, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true}, "SPOT": {Occupied: true, BinTypeCode: ksTypeA}})
			_, err := fx.db.DB.Exec(`UPDATE style_node_claims SET inbound_source = ? WHERE style_id <> ?`, source, fx.toStyleID)
			testutil.MustNoErr(t, err, "the leaving row as it was saved")
			startKSChangeover(t, fx)
			if home := cmp.Or(source, "SRC"); !legClearsSpot(t, fx, "L1", "SPOT", home) {
				t.Errorf("L1's leg holds at SPOT and does not take the spare off it to %s first", home)
			}
		})
	}
}

// TestToolChange_ALegNotOrderedClearsNoSpot: a position in error orders nothing,
// so the lift that clears the spot stays with the next leg that holds there.
func TestToolChange_ALegNotOrderedClearsNoSpot(t *testing.T) {
	t.Parallel()
	tooling := toolingChangeover{stageAt: map[string]string{"L1": "SPOT", "L2": "SPOT"}, carryOut: map[string]string{"SPOT": "SRC"}}
	carried, clears := map[string]bool{}, map[string]bool{}
	for _, line := range []string{"L1", "L2"} {
		a := changeover.NodeAction{CoreNodeName: line, SupplyOrder: complexSpecWithPayload(line, line, []protocol.ComplexOrderStep{
			{Action: protocol.ActionPickup, Node: "SRC", Takes: protocol.TakesNew}, stationWait("SPOT", release.PurposeToolingDone),
			{Action: protocol.ActionDropoff, Node: line}}, true, "PART-A")}
		if line == "L1" {
			a.Err = errors.New("no order is made")
		}
		tooling.carryOutFirst(&a, carried)
		clears[line] = a.SupplyOrder.Complex.Steps[0].Takes == protocol.TakesClear
	}
	if clears["L1"] || !clears["L2"] {
		t.Errorf("the spot is cleared by %v, want by L2's leg alone", clears)
	}
}

// A PART CHANGE BETWEEN PARTS THAT RIDE THE SAME CARRIER KEEPS THE EMPTY. The
// empty standing on the spot serves the incoming part: nothing is asked for the
// spot, and the changeover's own leg names it for Core to lift it there.
func TestKeepStagedCarrier_ASameCarrierPartChangeKeepsTheEmpty(t *testing.T) {
	t.Parallel()
	for _, mode := range everyKeptMode {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			fx := seedKeepStagedChangeover(t,
				[]coClaim{{"L1", "SPOT", "SRC-OLD", "PART-OLD", protocol.ClaimRoleProduce, mode, true, false}},
				[]coClaim{{"L1", "SPOT", "SRC-NEW", "PART-NEW", protocol.ClaimRoleProduce, mode, true, false}},
				map[string]protocol.NodeBinInfo{"L1": {Occupied: true}, "SPOT": {Occupied: true, BinTypeCode: ksTypeA}})
			fx.eng.SetPayloadBinTypes(ksCatalog(map[string]string{"PART-OLD": ksTypeA, "PART-NEW": ksTypeA}))
			startKSChangeover(t, fx)
			fx.eng.sweepCellLevels()
			wantSpotAsks(t, fx.eng, "after START and a sweep", "SPOT")
			spareLifter(t, fx)
		})
	}
}

func mustActive(t *testing.T, fx *coFixture) []domain.Order {
	t.Helper()
	live, err := fx.db.ListActiveOrders()
	testutil.MustNoErr(t, err, "orders")
	return live
}

// legClearsSpot reports whether a live leg of line lifts what is in the way off
// spot (TakesClear), sets it down at dest, and later holds on spot (carryOutFirst).
func legClearsSpot(t *testing.T, fx *coFixture, line, spot, dest string) bool {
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
			case s.Takes == protocol.TakesClear && s.Node == spot && !lifted:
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
