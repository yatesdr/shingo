package engine

import (
	"testing"

	"shingo/protocol"
	"shingoedge/engine/changeover"
	"shingoedge/store/processes"
)

// ── THE REFILL-EMPTY INVARIANT, ACROSS EVERY MODE ───────────────────────────

// refillClaims builds a from/to claim pair carrying every field any mode's
// preflight asks for, so each mode reaches its BUILDER rather than falling out
// at validation — a test that silently planned nothing would pass vacuously.
func refillClaims(mode protocol.SwapMode, role protocol.ClaimRole) (from, to processes.NodeClaim) {
	from = fullSwapClaim("N1", "PART-FROM", role)
	to = fullSwapClaim("N1", "PART-TO", role)
	for _, c := range []*processes.NodeClaim{&from, &to} {
		c.SwapMode = mode
		c.PairedCoreNode = "PAIR_N1" // press-index + sequential geometry
	}
	return from, to
}

// refillPickupsIn returns every pickup step in the action that targets the
// to-claim's inbound source — the refill legs, whichever builder produced them.
func refillPickupsIn(action changeover.NodeAction, inboundSource string) []protocol.ComplexOrderStep {
	var out []protocol.ComplexOrderStep
	for _, spec := range []*changeover.OrderSpec{action.SupplyOrder, action.EvacOrder} {
		if spec == nil || spec.Complex == nil {
			continue
		}
		for _, s := range spec.Complex.Steps {
			if s.Action == protocol.ActionPickup && s.Node == inboundSource {
				out = append(out, s)
			}
		}
	}
	return out
}

// TestEveryChangeoverRefillFetchesAnEmpty: on a produce node, every changeover
// refill leg's pickup at the inbound source is flagged Empty and does not name
// the leaving style, in every mode. Unflagged, it is a payload-matched full
// retrieve of the incoming part aimed at the empty-carrier market, which the
// group resolver requeues for ever. The modes are protocol.ConfigurableSwapModes,
// the set a mode must join to be storable on a claim, so a new mode lands here
// unasked (as TestEveryStagingDropoffIsDeclared walks ExclusiveSlot).
//
// Scar: at Hopkinsville two presses sat until a person cancelled. The flag was
// added one builder at a time (markInboundEmpty), and six of the eight
// changeover builders lacked it.
func TestEveryChangeoverRefillFetchesAnEmpty(t *testing.T) {
	t.Parallel()
	// pressPositionSwapMode is deliberately NOT in ConfigurableSwapModes — it is
	// the in-memory marker the press-index different-bin-type fan-out synthesizes
	// — so it is appended by hand. It is the ONE mode this test names directly,
	// and it is named because it cannot be reached through the registry.
	modes := changeoverSwapModes()

	// keep_staged is not a dimension here: a keep-staged to-claim's changeover
	// fetches nothing from the inbound source (its spare is already staged), and
	// its refills are plain retrieve-empty orders, not steps in these legs
	// (TestKeepStagedSwap_LiftsTheSpareOnceAfterTheWait).
	for _, mode := range modes {
		for _, situation := range []ChangeoverSituation{SituationSwap, SituationEvacuate} {
			t.Run(string(mode)+"/"+string(situation), func(t *testing.T) {
				from, to := refillClaims(mode, protocol.ClaimRoleProduce)
				diff := ChangeoverNodeDiff{
					CoreNodeName: "N1",
					Situation:    situation,
					FromClaim:    &from,
					ToClaim:      &to,
				}
				action := planNodeAction(diff, &processes.Node{ID: 1, Name: "N1"}, false, nil)
				if action.Err != nil {
					t.Fatalf("planning failed, so this mode was never exercised: %v", action.Err)
				}

				refills := refillPickupsIn(action, to.InboundSource)
				if len(refills) == 0 {
					// Not pedantry: a builder that stops fetching a carrier
					// would otherwise make this test pass by doing nothing.
					t.Fatalf("no pickup at inbound source %q — the refill leg vanished", to.InboundSource)
				}
				for i, s := range refills {
					if !s.Empty {
						t.Errorf("refill pickup %d at %q is not Empty: it will hunt a FULL bin of %q in the empty-carrier pool and park on \"no bin of requested payload\"",
							i, s.Node, to.PayloadCode)
					}
					// Empty drops the content match but not bin-type compatibility, which
					// resolves against the order's payload: a refill naming the from-style
					// fetches the carrier type the cell is leaving.
					if s.PayloadCode == from.PayloadCode {
						t.Errorf("refill pickup %d names the OUTGOING style %q; it must name the incoming style or stay silent",
							i, s.PayloadCode)
					}
				}
			})
		}
	}
}

// ── THE MIRROR INVARIANT: A LEG THAT LIFTS AN OLD BIN SAYS SO ───────────────

// TestEveryChangeoverLegThatLiftsAnOldBinCarriesTheFromPayload: a leg that opens
// by lifting an old line bin names the leaving style's part (assignSwap states
// the rule; each arm declares it with swapLeg.carriesLeaving), or flags that
// pickup Empty. A blank leg is backfilled to the target style by
// lookupPayloadMeta mid-changeover, and its opening pickup filters for a part the
// press does not have. The two flags hold together: refillPickup stamps the
// incoming style on the refill step, so naming the leaving style on the order is
// safe.
//
// Scar: the ALN_001 changeover claimed no bin; the sequential changeover legs
// opened on an old line bin and declared none.
func TestEveryChangeoverLegThatLiftsAnOldBinCarriesTheFromPayload(t *testing.T) {
	t.Parallel()
	modes := changeoverSwapModes()

	for _, mode := range modes {
		for _, situation := range []ChangeoverSituation{SituationSwap, SituationEvacuate} {
			t.Run(string(mode)+"/"+string(situation), func(t *testing.T) {
				from, to := refillClaims(mode, protocol.ClaimRoleProduce)
				diff := ChangeoverNodeDiff{
					CoreNodeName: "N1",
					Situation:    situation,
					FromClaim:    &from,
					ToClaim:      &to,
				}
				action := planNodeAction(diff, &processes.Node{ID: 1, Name: "N1"}, false, nil)
				if action.Err != nil {
					t.Fatalf("planning failed, so this mode was never exercised: %v", action.Err)
				}

				// The press's own positions. A pickup here lifts a bin that was
				// already on the line, which is the from-style's.
				linePosition := map[string]bool{}
				for _, n := range []string{from.CoreNodeName, from.PairedCoreNode} {
					if n != "" {
						linePosition[n] = true
					}
				}

				for label, spec := range map[string]*changeover.OrderSpec{
					"SupplyOrder": action.SupplyOrder, "EvacOrder": action.EvacOrder,
				} {
					if spec == nil || spec.Complex == nil {
						continue
					}
					first, ok := firstPickup(spec.Complex.Steps)
					if !ok || !linePosition[first.Node] {
						continue // opens at the market/staging — not an old-bin leg
					}
					// The carve-out: a leg opening at a press position must not hunt the
					// wrong payload, so it names the outgoing style or flags the pickup
					// Empty, the one right answer where the position holds an on-deck empty
					// (Sequential's parked side on a produce press). The produce-only dual
					// below stops "flag everything Empty" from passing this.
					if first.Empty {
						if role := from.Role; role != protocol.ClaimRoleProduce {
							t.Errorf("%s opens at press position %q on an EMPTY-flagged pickup, but this is a %s node. Only a PRODUCE position parks an on-deck empty; a consume position parks a FULL standby and must keep the payload-matched retrieve",
								label, first.Node, role)
						}
						continue
					}
					if spec.Complex.PayloadCode != from.PayloadCode {
						t.Errorf("%s opens by lifting the old bin at %q but carries payload %q; it must carry the OUTGOING style %q (or open on an Empty-flagged pickup, which only a produce press's parked position does) or lookupPayloadMeta backfills it to the incoming one and the pickup matches nothing",
							label, first.Node, spec.Complex.PayloadCode, from.PayloadCode)
					}
				}
			})
		}
	}
}

// firstPickup returns the first pickup step, which is the one that decides
// whether a leg opens on the line or at the market.
func firstPickup(steps []protocol.ComplexOrderStep) (protocol.ComplexOrderStep, bool) {
	for _, s := range steps {
		if s.Action == protocol.ActionPickup {
			return s, true
		}
	}
	return protocol.ComplexOrderStep{}, false
}

// TestChangeoverRefillStaysFullForConsume pins the dual. Empty is not
// unconditional: a CONSUME node's inbound leg pulls a payload-matched FULL bin
// off the market, and flagging it would send the line an empty carrier. The
// produce-only gate is the whole reason the flag is a decision rather than a
// constant, so it needs a test of its own — otherwise "always set Empty" passes
// everything above.
func TestChangeoverRefillStaysFullForConsume(t *testing.T) {
	t.Parallel()
	for _, mode := range protocol.ConfigurableSwapModes() {
		t.Run(string(mode), func(t *testing.T) {
			from, to := refillClaims(mode, protocol.ClaimRoleConsume)
			diff := ChangeoverNodeDiff{
				CoreNodeName: "N1",
				Situation:    SituationSwap,
				FromClaim:    &from,
				ToClaim:      &to,
			}
			action := planNodeAction(diff, &processes.Node{ID: 1, Name: "N1"}, false, nil)
			if action.Err != nil {
				t.Fatalf("planning failed: %v", action.Err)
			}
			for i, s := range refillPickupsIn(action, to.InboundSource) {
				if s.Empty {
					t.Errorf("consume refill pickup %d at %q is flagged Empty — it must fetch a FULL payload-matched bin",
						i, s.Node)
				}
			}
		})
	}
}

// TestNoChangeoverLegBringsItsCartToInboundStaging: START's new-cart leg (the
// supply a task links as its next material) ends at the line, in every mode,
// for a swap, a tool change and an add, either role: it does not deliver to the
// to-claim's inbound staging. The completion chain's staged_delivery row
// matches exactly that order, so this is what says nothing reaches it. A supply
// that waits at staging does so at a wait step inside its own order, which ends
// at the line.
func TestNoChangeoverLegBringsItsCartToInboundStaging(t *testing.T) {
	t.Parallel()
	modes := changeoverSwapModes()
	supplies := 0
	for _, mode := range modes {
		for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
			for _, situation := range []ChangeoverSituation{SituationSwap, SituationEvacuate, SituationAdd} {
				from, to := refillClaims(mode, role)
				if situation == SituationEvacuate {
					from.ChangeoverEvacNodes = []string{"N1"}
				}
				diff := ChangeoverNodeDiff{CoreNodeName: "N1", Situation: situation, FromClaim: &from, ToClaim: &to}
				if situation == SituationAdd {
					diff.FromClaim = nil
				}
				plan := BuildChangeoverPlan([]ChangeoverNodeDiff{diff}, []processes.Node{{ID: 1, Name: "N1", CoreNodeName: "N1"}},
					false, nil, planToolingChangeover([]processes.NodeClaim{from}, []processes.NodeClaim{to}), changeoverPlaces{})
				for _, a := range plan.Actions {
					if a.Err != nil {
						t.Fatalf("%s/%s/%s: planning failed, so the mode was never exercised: %v", mode, role, situation, a.Err)
					}
					var delivery string
					switch {
					case a.SupplyOrder == nil:
						continue
					case a.SupplyOrder.Complex != nil:
						delivery = a.SupplyOrder.Complex.DeliveryNode
					case a.SupplyOrder.Retrieve != nil:
						delivery = a.SupplyOrder.Retrieve.DeliveryNode
					}
					supplies++
					if delivery == to.InboundStaging {
						t.Errorf("%s/%s/%s: START's new-cart leg delivers to inbound staging %q; the staged_delivery "+
							"row would read it as staged, a state only the hand-walked ladder moved on from",
							mode, role, situation, delivery)
					}
				}
			}
		}
	}
	if supplies == 0 {
		t.Fatal("no mode planned a new-cart leg: the test asked nothing")
	}
}
