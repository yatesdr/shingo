package engine

import (
	"testing"

	"shingo/protocol"
	"shingoedge/engine/changeover"
	"shingoedge/store/processes"
)

// ── THE REFILL-EMPTY INVARIANT, PINNED ACROSS EVERY MODE ────────────────────
//
// A produce node's changeover refill leg fetches a fresh EMPTY carrier. Leave
// the step unflagged and it becomes a payload-matched FULL retrieve of the
// INCOMING part number, aimed at the empty-carrier supermarket — a question no
// inventory can answer. The order does not fail; the group resolver classifies
// it transient and requeues forever, so two presses sit until a person cancels.
// That is Hopkinsville PLN_03/PLN_06 on 2026-08-26 and 2026-08-27.
//
// The invariant had been enforced one builder at a time, by a call placed after
// each builder's step literal. git log -S markInboundEmpty: ten commits, most of
// them fixes re-adding the same call to one more builder after it stalled a
// floor. Six of the eight changeover builders were missing it when this test was
// written; buildTwoRobotChangeoverSwap had never carried it since e02a526b
// (2026-05-03) and had never produced a working order.
//
// ── WHY THIS ITERATES ConfigurableSwapModes ─────────────────────────────────
//
// A hand-kept list of modes is the same failure one level up: mode seven gets
// added, nobody extends the list, the test passes and the floor stalls.
// ConfigurableSwapModes is the set a mode MUST join to be storable on a style
// node claim at all — the claim-upsert allowlist, the editor's dropdown, and its
// drift test all key on it. So a new mode either joins that set and lands here
// automatically, or it is not selectable anywhere. There is no third door.
//
// This is the shape TestEveryStagingDropoffIsDeclared uses for ExclusiveSlot and
// the AllQueueCodes walk uses for queue sentences. Same problem, same remedy.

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

func TestEveryChangeoverRefillFetchesAnEmpty(t *testing.T) {
	t.Parallel()
	// pressPositionSwapMode is deliberately NOT in ConfigurableSwapModes — it is
	// the in-memory marker the press-index different-bin-type fan-out synthesizes
	// — so it is appended by hand. It is the ONE mode this test names directly,
	// and it is named because it cannot be reached through the registry.
	modes := withManualSwap(append(protocol.ConfigurableSwapModes(), pressPositionSwapMode))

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
					// Empty drops the content match but NOT bin-type
					// compatibility, which resolves against the order's
					// payload — the OUTGOING style's. A refill that names the
					// from-style fetches the carrier type the cell is
					// leaving (N1-c, sim 2026-08-24).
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
//
// assignDispatch states the rule already — "single-order shapes stamp the
// from-style payload only when they open by lifting an OLD bin off the line" —
// and then leaves each builder to declare it via CarriesFromPayloadA /
// changeoverLeg.carriesFromPayload. Same enforcement shape as the Empty flag,
// same failure when a builder forgets: the order is stamped blank,
// lookupPayloadMeta backfills it to the TARGET style mid-changeover, and the
// opening pickup filters for a part the press does not have. No bin claimed —
// the ALN_001 shape, 2026-06-01.
//
// buildSequentialChangeoverSwap and buildSequentialChangeoverEvacuate both open
// by lifting an old line bin and neither declared it. Found by walking this rule
// after the Empty one; sequential is why this test exists.
//
// The two flags are coupled and only correct together. Naming the from-style on
// an order that ALSO fetches a fresh carrier used to send that carrier leg
// hunting the OUTGOING style's bin type, because Empty drops content matching
// but not bin-type compatibility (N1-c). refillPickup stamping the incoming
// style on the refill step is what makes this side safe to assert.
func TestEveryChangeoverLegThatLiftsAnOldBinCarriesTheFromPayload(t *testing.T) {
	t.Parallel()
	modes := withManualSwap(append(protocol.ConfigurableSwapModes(), pressPositionSwapMode))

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
				for _, n := range []string{from.CoreNodeName, from.PairedCoreNode, from.SecondPairedCoreNode} {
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
					// ── THE CARVE-OUT: AN EMPTY-FLAGGED OPENING ASKS NO PAYLOAD
					//    QUESTION ──
					//
					// The rule this test enforces is really "a leg opening at a press
					// position must not go hunting the WRONG payload", and there are
					// two honest ways to satisfy it. Name the outgoing style, which is
					// what a leg lifting a real full off the line does. Or flag the
					// pickup Empty, which drops Core's payload filter entirely — and
					// that is the only correct answer where the position holds an
					// ON-DECK EMPTY carrier rather than an outgoing bin.
					//
					// Sequential's PARKED position on a PRODUCE press is exactly that
					// (plants/master.yaml [demo]: BIN-ACT-P2B, parked, no payload). Demanding
					// the from-payload there is what produced `finder-node-empty` —
					// "Waiting for material: PANEL-B in PLN_004" — a full retrieve
					// against a carrier with nothing stamped on it.
					//
					// So the assertion widens by exactly one alternative rather than
					// dropping the mode: EITHER the outgoing payload OR an Empty
					// opening, never neither. The dual below (produce-only) is what
					// stops "flag everything Empty" from passing this.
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
	for _, mode := range withManualSwap(protocol.ConfigurableSwapModes()) {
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

// TestNoChangeoverLegBringsItsCartToInboundStaging — START's new-cart leg (the
// supply a task links as its next material) ends at the line, in every mode,
// for a swap, a tool change and an add, either role: it never delivers to the
// to-claim's inbound staging. The staged_delivery row of the completion chain
// matches exactly that order (a next-material order whose delivery node is the
// to-claim's inbound staging), so with the hand-walked stage door and the
// planner's fallback gone this is what says nothing else reaches it (brief J
// J2). A supply that waits at staging does so at a wait step inside its own
// order, which ends at the line.
func TestNoChangeoverLegBringsItsCartToInboundStaging(t *testing.T) {
	t.Parallel()
	modes := withManualSwap(append(protocol.ConfigurableSwapModes(), pressPositionSwapMode))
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
