package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingocore/dispatch/plan"
)

// TestStepPayload_StepOverridesTheOrder: a leg may name the payload its bin
// selection resolves against. A changeover swap lifts the outgoing style's bin
// off the line (so the order carries the from-style payload) and fetches the
// incoming style's carrier on the same trip. `Empty` drops the full-bin content
// match, not bin-type compatibility, which resolves against the payload that
// reaches PayloadBinTypeRuleArm; so the refill leg names the incoming payload.
//
// Scar: the refill once fetched a carrier of the type the press was leaving,
// and in the other direction waited for a type the plant had none of, parking
// two supply legs on the sim until an operator abandoned them.
func TestStepPayload_StepOverridesTheOrder(t *testing.T) {
	t.Parallel()
	step := protocol.ComplexOrderStep{
		Action:      protocol.ActionPickup,
		Node:        "EMPTIES",
		Empty:       true,
		PayloadCode: "PANEL-C",
	}
	if got := plan.StepPayload(step, "PANEL-A"); got != "PANEL-C" {
		t.Errorf("plan.StepPayload = %q, want the STEP's PANEL-C.\n"+
			"The order carries the outgoing style's payload by necessity; the refill leg has to "+
			"be able to say it is for the incoming one, or the press gets the carrier type it is "+
			"leaving.", got)
	}
}

// TestStepPayload_SilentStepUsesTheOrder: every leg that names no payload
// uses the order's.
func TestStepPayload_SilentStepUsesTheOrder(t *testing.T) {
	t.Parallel()
	step := protocol.ComplexOrderStep{Action: protocol.ActionPickup, Node: "MARKET"}
	if got := plan.StepPayload(step, "PANEL-A"); got != "PANEL-A" {
		t.Errorf("plan.StepPayload = %q, want the order's PANEL-A — a step that names no payload "+
			"must resolve exactly as it did before this field existed", got)
	}
	if got := plan.StepPayload(step, ""); got != "" {
		t.Errorf("plan.StepPayload = %q, want empty — an order with no payload and a step with none "+
			"has nothing to resolve against, and inventing one here would be a guess", got)
	}
}

// TestResolvedStep_CarriesPayloadThroughReplay: a leg's payload survives the
// replay. resolvedStep carries what a replay needs, Empty and PayloadCode both,
// and the round trip resolvedStep to wire step keeps it.
//
// Scar: the first resolution honoured the incoming carrier type and parked
// correctly; the retry rebuilt the step from resolvedStep, which mirrored Empty
// but not PayloadCode, resolved against the order's outgoing payload, and
// delivered a carrier of the type the press was leaving.
func TestResolvedStep_CarriesPayloadThroughReplay(t *testing.T) {
	t.Parallel()
	wire := []protocol.ComplexOrderStep{{
		Action:      protocol.ActionPickup,
		Node:        "EMPTIES",
		Empty:       true,
		PayloadCode: "PANEL-C",
	}}

	got := stepsAsResolved(wire)
	if len(got) != 1 {
		t.Fatalf("stepsAsResolved returned %d steps", len(got))
	}
	if got[0].PayloadCode != "PANEL-C" {
		t.Errorf("stepsAsResolved dropped the leg's payload (%q).\n"+
			"These are the steps a replay re-resolves from; a payload lost here means the retry "+
			"silently resolves against the ORDER's payload, which on a changeover is the style "+
			"being left.", got[0].PayloadCode)
	}
	if !got[0].Empty {
		t.Error("stepsAsResolved dropped Empty — the distinction it was threaded through to keep")
	}

	// And the round trip a replay actually performs: resolvedStep -> wire step.
	replayed := protocol.ComplexOrderStep{
		Action: got[0].Action, Node: got[0].Node, Empty: got[0].Empty,
		PayloadCode: got[0].PayloadCode, ExclusiveSlot: got[0].ExclusiveSlot,
	}
	if plan.StepPayload(replayed, "PANEL-A") != "PANEL-C" {
		t.Errorf("after a replay the leg resolves against the order's payload again — "+
			"got %q, want the leg's PANEL-C", plan.StepPayload(replayed, "PANEL-A"))
	}
}

// TestResolvedStepPayload_TheStepWinsOverTheOrder pins the half of the rule
// bin selection uses: the step's payload wins over the order's. Node resolution
// (plan.StepNode) asks plan.StepPayload, and reserveComplexPlan's bin choice
// asks the same rule, so a changeover's refill leg looks in the slot holding
// the incoming material for the incoming part. The order's payload is the from
// style on such a swap, right for its opening pickup and wrong for the refill.
//
// Scar: bin selection once used order.PayloadCode: it found the incoming bin,
// called it unavailable, and the changeover waited with its material in front
// of it.
func TestResolvedStepPayload_TheStepWinsOverTheOrder(t *testing.T) {
	t.Parallel()

	withOwn := resolvedStep{Node: "MARKET", PayloadCode: "INCOMING"}
	if got := resolvedStepPayload(withOwn, "OUTGOING"); got != "INCOMING" {
		t.Errorf("payload = %q, want INCOMING — a leg that names its own payload is answering a "+
			"different question from the order it rides on, and on a changeover the order's "+
			"answer is the style being left", got)
	}

	blank := resolvedStep{Node: "MARKET"}
	if got := resolvedStepPayload(blank, "OUTGOING"); got != "OUTGOING" {
		t.Errorf("payload = %q, want OUTGOING — a leg with no payload of its own still rides "+
			"the order's, which is what every non-changeover leg relies on", got)
	}

	// The two spellings of this rule must not drift: the wire form and the
	// resolved form are the same decision on either side of a replay.
	wire := protocol.ComplexOrderStep{Node: "MARKET", PayloadCode: "INCOMING"}
	if plan.StepPayload(wire, "OUTGOING") != resolvedStepPayload(withOwn, "OUTGOING") {
		t.Error("plan.StepPayload and resolvedStepPayload disagree — they are one rule written twice, " +
			"and a replay crosses between them")
	}
}
