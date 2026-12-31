package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/engine/changeover"
	"shingoedge/orders"
	"shingoedge/store/processes"
)

// THE CHANGEOVER'S LEGS AT A KEPT SPOT: what START plans, what its previews show,
// and which leg advances the claim.

// changeoverLegs is the live complex legs of the line.
func changeoverLegs(t *testing.T, fx *coFixture) []domain.Order {
	t.Helper()
	var out []domain.Order
	for _, o := range mustActive(t, fx) {
		if o.OrderType == orders.TypeComplex {
			out = append(out, o)
		}
	}
	return out
}

// spareLifter is the changeover's leg that Core sends to the right spare on the
// spot, its plan as Core sends it back (coreTakesTheSpare).
func spareLifter(t *testing.T, fx *coFixture) *domain.Order {
	t.Helper()
	for _, o := range changeoverLegs(t, fx) {
		steps, err := fx.eng.storedStepsOf(o.ID)
		testutil.MustNoErr(t, err, "steps")
		if slices.ContainsFunc(steps, func(s protocol.ComplexOrderStep) bool { return s.SpareNode == pinSpot }) {
			coreTakesTheSpare(t, fx.eng, o.ID, pinSpot)
			return &o
		}
	}
	t.Fatal("no leg's fetch names the spot the right spare stands on")
	return nil
}

// TestStart_AnUnreadSpotRefusesNothing: with no answer for the kept spot, START
// and its preview plan the whole swap, its fetch naming the spot, so Core takes
// the spare there or fetches past it. What stands on the spot is Core's to read:
// it is asked for the entering part.
func TestStart_AnUnreadSpotRefusesNothing(t *testing.T) {
	t.Parallel()
	c := pinCase{role: protocol.ClaimRoleProduce, mode: protocol.SwapModeTwoRobot, read: readUnknown, staging: true}
	fx := c.seed(t)
	if _, err := fx.eng.PreviewChangeoverPlan(fx.processID, fx.toStyleID); err != nil {
		t.Errorf("Preview with the spot unread = %v, want the plan", err)
	}
	startKSChangeover(t, fx)
	spareLifter(t, fx)
	wantSpotAsks(t, fx.eng, "after START", pinSpot, "keep PART-NEW for L1")
}

// PREVIEW SHOWS THE LEGS START BUILDS. For the same read, every mode, both roles
// and the spot as staging or not, the complex legs Preview plans and the ones
// Start creates have the same steps.
func TestKeepStagedOneOwner_PreviewIsStart(t *testing.T) {
	t.Parallel()
	for _, c := range pinCases() {
		if c.add {
			continue
		}
		t.Run(c.name(), func(t *testing.T) {
			t.Parallel()
			pv := c.seed(t)
			plan, err := pv.eng.PreviewChangeoverPlan(pv.processID, pv.toStyleID)
			testutil.MustNoErr(t, err, "preview")
			var want []string
			for _, a := range plan.Actions {
				for _, spec := range []*changeover.OrderSpec{a.SupplyOrder, a.EvacOrder} {
					if steps := specSteps(spec); steps != nil {
						want = append(want, fmt.Sprintf("%+v", steps))
					}
				}
			}
			fx := c.seed(t)
			startKSChangeover(t, fx)
			var got []string
			for _, o := range changeoverLegs(t, fx) {
				steps, err := fx.eng.storedStepsOf(o.ID)
				testutil.MustNoErr(t, err, "steps")
				got = append(got, fmt.Sprintf("%+v", steps))
			}
			sort.Strings(want)
			sort.Strings(got)
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("Start built\n  %s\nPreview showed\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
			}
		})
	}
}

// THE FLOW PREVIEW SHOWS THE LEGS START BUILDS TOO. Go and the desktop plan a
// changeover through PreviewFlow, not PreviewChangeoverPlan; for the same read
// its actions must be PreviewChangeoverPlan's, which
// TestKeepStagedOneOwner_PreviewIsStart holds to the legs START creates: the
// kept spare taken where START takes it.
//
// Scar: on a keep-staged line Go named the source while START took the kept
// spare.
func TestKeepStagedOneOwner_FlowPreviewIsStart(t *testing.T) {
	t.Parallel()
	for _, c := range pinCases() {
		if c.add {
			continue
		}
		t.Run(c.name(), func(t *testing.T) {
			t.Parallel()
			fx := c.seed(t)
			plan, err := fx.eng.PreviewChangeoverPlan(fx.processID, fx.toStyleID)
			testutil.MustNoErr(t, err, "preview")
			var want []string
			for _, a := range plan.Actions {
				want = append(want, previewActionWords(changeover.ToPreviewAction(a)))
			}
			flow, err := fx.eng.PreviewFlow(context.Background(), fx.processID,
				FlowPreviewRequest{ToStyleID: fx.toStyleID, Cells: cellsOf(t, fx.db, fx.toStyleID)})
			if none, ok := errors.AsType[*FlowNoOrdersError](err); ok {
				flow, err = none.Preview, nil
			}
			testutil.MustNoErr(t, err, "flow preview")
			var got []string
			for _, a := range flow.Actions {
				got = append(got, previewActionWords(a))
			}
			sort.Strings(want)
			sort.Strings(got)
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("START (PreviewChangeoverPlan) plans\n  %s\nthe flow preview showed\n  %s",
					strings.Join(want, "\n  "), strings.Join(got, "\n  "))
			}
		})
	}
}

// previewActionWords is a preview action's position and its orders' ends.
func previewActionWords(a changeover.PreviewAction) string {
	spec := func(s *changeover.PreviewSpec) string {
		if s == nil {
			return "-"
		}
		return fmt.Sprintf("%s %s→%s (%d steps)", s.Kind, s.From, s.To, s.StepCount)
	}
	return a.CoreNodeName + " " + a.Situation + ": supply " + spec(a.SupplyOrder) + ", evac " + spec(a.EvacOrder) +
		func() string {
			if a.Error != "" {
				return ", refused: " + a.Error
			}
			return ""
		}()
}

// WHICH SHAPES ADVANCE THE CLAIM AT THE SWAP ORDER'S END. applyOrderBComplex
// re-points the line's claim when the task has no next-material order and the
// order sets a carrier down on the line. That is the single-robot changeover,
// Swap and Evacuate, both roles, with or without a right spare on the spot:
// one order that brings the incoming carrier itself. Every other mode links a
// next-material order (whose completion advances the claim), and a Drop sets
// nothing down on the line. A builder that adds a shape to this set has to say
// what the pointer does for it.
func TestClaimAdvance_OnlyTheSingleRobotOrderReachesTheSwapArm(t *testing.T) {
	t.Parallel()
	node := processes.Node{ID: 1, Name: "LINE", CoreNodeName: "LINE"}
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		for _, mode := range protocol.ConfigurableSwapModes() {
			noHop := mode == protocol.SwapModeSequential || mode == protocol.SwapModeTwoRobotPressIndex
			for _, v := range goldenVariants(mode) {
				for _, spare := range []bool{false, true} {
					for _, sit := range []ChangeoverSituation{SituationSwap, SituationEvacuate, SituationDrop, SituationAdd} {
						from := goldenClaim(role, mode, "P-FROM", v.flip)
						to := goldenClaim(role, mode, "P-TO", v.flip)
						if noHop {
							from.InboundStaging, from.OutboundStaging, to.InboundStaging, to.OutboundStaging = "", "", "", ""
						}
						if spare {
							to.KeepStagedNode = "KS-SPOT"
							if !noHop {
								to.KeepStagedNode = to.InboundStaging
							}
						}
						d := ChangeoverNodeDiff{CoreNodeName: "LINE", Situation: sit, FromClaim: from, ToClaim: to}
						switch sit {
						case SituationDrop:
							d.ToClaim = nil
						case SituationAdd:
							d.FromClaim = nil
						}
						plan := BuildChangeoverPlan([]ChangeoverNodeDiff{d}, []processes.Node{node}, false, nil, toolingChangeover{}, changeoverPlaces{})
						for _, a := range plan.Actions {
							reaches := a.SupplyOrder == nil && a.EvacOrder != nil && protocol.PlacesBinAt(specSteps(a.EvacOrder), "LINE")
							want := mode == protocol.SwapModeSingleRobot && (sit == SituationSwap || sit == SituationEvacuate)
							if reaches != want {
								t.Errorf("%s/%s/%s spare=%v %s: reaches the swap order's claim advance = %v, want %v",
									role, mode, v.name, spare, sit, reaches, want)
							}
						}
					}
				}
			}
		}
	}
}

// TestClaimAdvance_SingleRobotRightSpare: the single-robot changeover with a
// right spare standing: the one order lifts the spare off the spot and sets it
// on the line, and its end points the line's claim at the incoming claim.
//
// Scar: with no next-material order linked and nothing else advancing it, the
// node stayed on the outgoing claim (the ALN_007 stale pointer).
func TestClaimAdvance_SingleRobotRightSpare(t *testing.T) {
	t.Parallel()
	c := pinCase{role: protocol.ClaimRoleConsume, mode: protocol.SwapModeSingleRobot, read: readRight, staging: true}
	fx := c.seed(t)
	withCascade(fx)
	startKSChangeover(t, fx)
	legs := changeoverLegs(t, fx)
	if len(legs) != 1 {
		t.Fatalf("legs = %d, want the one order", len(legs))
	}
	testutil.MustNoErr(t, fx.eng.orderMgr.ApplyCoreStatus(&legs[0], protocol.StatusConfirmed, "landed"), "confirm")
	rt, err := fx.db.GetProcessNodeRuntime(fx.nodeIDs["L1"])
	testutil.MustNoErr(t, err, "runtime")
	to, err := fx.db.GetStyleNodeClaimByNode(fx.toStyleID, "L1")
	testutil.MustNoErr(t, err, "incoming claim")
	if rt.ActiveClaimID == nil || *rt.ActiveClaimID != to.ID {
		t.Fatalf("the line's claim is %v after the order ended, want the incoming claim %d", rt.ActiveClaimID, to.ID)
	}
}
