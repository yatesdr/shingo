// count_rule_input.go: what the seat step hands the count rule
// (protocol.Stroke, protocol.Release). Every input the rule decides a stroke
// or a release on is read from the seat, the claim or the tick here; the seat
// step's other functions read the input, not the seat, so what a draw was
// decided on is one value. The pile, the A/B split and the produce shares run
// before the rule (walkTick); what they leave is the stroke's Parts.
// PIN: TestCountRule_TheSeatStepDecidesOnlyThroughTheRule

package engine

import (
	"shingo/protocol"
	"shingoedge/plc"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// seatInput is the seat's part of a stroke's input, the seat as rt read it:
// the bound cart (present, the part the seat records for it, its count), the hold and its part, the stop, and whether the last cart
// departed (carrierGone). A cart whose part the seat does not record has
// CartPart "". A nil seat is an empty one.
func seatInput(rt *processes.RuntimeState) protocol.StrokeInput {
	if rt == nil {
		return protocol.StrokeInput{}
	}
	in := protocol.StrokeInput{
		CartPresent:      rt.ActiveBinID != nil,
		CartPartRecorded: rt.PartRecorded(),
		Count:            rt.RemainingUOPCached,
		Held:             int(rt.PendingUOPDelta),
		HeldPart:         rt.PendingUOPPayload,
		Stopped:          rt.HoldStopped,
		Departed:         carrierGone(rt),
	}
	if in.CartPartRecorded {
		in.CartPart = string(rt.LinesidePayloadCode)
	}
	return in
}

// claimStroke is a stroke of parts at a seat of claim, as rt read it: the
// claim's settings and parts (its primary, and the alternates a cart may be),
// and the seat. A nil claim has no settings and no part.
func claimStroke(claim *processes.NodeClaim, rt *processes.RuntimeState, parts int) protocol.StrokeInput {
	in := seatInput(rt)
	in.CountSettings, in.Parts = claim.CountSettings(), parts
	if claim != nil {
		in.Part, in.AllowedParts = claim.PayloadCode, claim.AllowedPayloads()
	}
	return in
}

// produceTickParts is a produce tick's parts at a seat of claim as rt read it
// (tickParts): the part it fills a cart with (producedPayload), the claim's
// counting settings, and whether the seat's cart is an empty of another part
// (RuntimeState.EmptyOfAnotherPart), which a charge records as that part.
func produceTickParts(claim *processes.NodeClaim, rt *processes.RuntimeState) tickParts {
	return tickParts{part: producedPayload(claim), settings: claim.CountSettings(), renames: rt.EmptyOfAnotherPart(claim)}
}

// plcPartOf is what a walk's tick says of the PLC's part (tickScope.kind): a
// fresh read of a part no one style makes (plc.TickHeld) is unplaced; one
// other style's (plc.TickOffPlan) is another part (walkStroke narrows it at a
// seat whose part is the same under the running style); anything else is
// the plan's.
func plcPartOf(kind plc.TickKind) protocol.PLCPart {
	switch kind {
	case plc.TickHeld:
		return protocol.PLCPartUnplaced
	case plc.TickOffPlan:
		return protocol.PLCPartOther
	}
	return protocol.PLCPartPlanned
}

// walkStroke is the walk's input for one share at a seat: claimStroke, with
// the PLC's part. An off-plan share at a seat whose claim names the same parts
// under the running style (sameCodes, as the order guard reads a common
// position) is a stroke of its cart's part: that part is drawn there whichever
// style the PLC runs, so charging its cart is no guess. For a stroke of its
// cart's part, a cart whose part the seat does not record is taken as the
// running style's claim's part at the node, as the Edge assumes it (not the
// tick's claim's, which would always match): no statement, the walk's claims
// already read. PIN: TestWrongPart_ACommonPositionsCartIsCharged
func walkStroke(plcPart protocol.PLCPart, parts int, process *processes.Process, node *processes.Node,
	rt *processes.RuntimeState, claim *processes.NodeClaim, claims *store.NodeClaimSet) protocol.StrokeInput {
	in := claimStroke(claim, rt, parts)
	var active *processes.NodeClaim
	if process != nil && process.ActiveStyleID != nil {
		active = claims.Resolve(process, node, store.ExactStyle(*process.ActiveStyleID))
	}
	if plcPart == protocol.PLCPartOther && active != nil && claim != nil &&
		sameCodes(active.AllowedPayloads(), claim.AllowedPayloads()) {
		plcPart = protocol.PLCPartItsCart
	}
	in.PLCPart = plcPart
	if plcPart == protocol.PLCPartItsCart && in.CartPresent && !in.CartPartRecorded && active != nil {
		in.CartPart = active.PayloadCode
	}
	return in
}
