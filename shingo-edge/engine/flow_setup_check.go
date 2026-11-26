// flow_setup_check.go — the setup check (brief J, J4): a line whose old cart
// can never be set down without a person, said while the line is set up, as a
// note on the composer bar (flowWarnings' kind: a warning, never a refusal).

package engine

import (
	"fmt"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
)

// noSpotFindings is the setup check over a preview's steady state: steady is
// steadyCells' answer, one cell per draft cell in the draft's order, and empty
// when the request did not ask for steps. Of each cell's legs it asks one
// question, reading the steps and never the mode or a robot count: is the old
// cart set down on the spot that still holds the next cart, with nothing
// lifted there first, at a dedicated loader that has no other spot for it?
//
//   - The spot that holds the next cart is the one the builders fetch it from
//     (refillPickup: the keep-staged spot, else the inbound source). It is the
//     one loader member the steady world stands a cart on: every other member
//     is taken as bare, and a buffer as free. What stands there besides is
//     stock, which Core's wait sentence names at run time.
//   - A set-down there is cleared by an earlier lift there in the same leg, or
//     by a lift there anywhere in the other leg of the pair (legs A and B, the
//     dispatch's two step lists, which the Edge sends as siblings). A
//     follow-on is made after a lift of the pair and is no one's sibling: it
//     clears nothing, and only its own earlier lift clears it.
//   - Not cleared, the loader still takes the cart when it has a buffer (or a
//     position with no kind and no part, which is how a Core that predates
//     home_kind sends one: protocol.LoaderPosition.HomeKind) or another home
//     of the claim's part.
//
// Neither: one warning on the cell, in the brief's draft words less the last
// full stop (the composer bar joins its notes with "; ", and the no-partner
// warning beside it ends in none). Silent when the spot is no dedicated
// loader's member, when the Edge holds no loader facts (absent data is never a
// finding), and when the claim names no part. Pure: the loader store is the
// in-memory snapshot, so the check reads nothing
// (TestPreviewFlow_ReadsOncePerRequest). Pinned by
// TestPreviewFlow_TheSetupCheck, and against Core's park by
// TestScenario_SequentialLine_SwapsThroughItsOwnHome (integration).
func noSpotFindings(d flowDraft, steady []SteadyCell, loaders LoaderStore) []domain.NodeFinding {
	var out []domain.NodeFinding
	for i := range steady {
		claim := &d.cells[i].claim
		spot, part := refillPickup(nil, claim).Node, claim.PayloadCode
		if spot == "" || part == "" || !setDownBeforeLift(steady[i].Legs, spot) {
			continue
		}
		l, err := loaders.LoaderForNode(domain.NodeID(spot))
		if err != nil || l == nil || !l.IsDedicated() {
			continue
		}
		elsewhere := false
		for _, p := range l.Positions() {
			spare := p.IsBuffer() || (p.HomeKind == "" && p.Payload == "")
			elsewhere = elsewhere || spare || (string(p.Node) != spot && string(p.Payload) == part)
		}
		if elsewhere {
			continue
		}
		field := flowspec.OutboundDestination
		if claim.OutboundDestination != spot && claim.OutboundStaging == spot {
			field = flowspec.OutboundStaging
		}
		out = append(out, domain.NodeFinding{CoreNodeName: claim.CoreNodeName, Side: flowspec.SideTo, Field: field,
			Severity: domain.SeverityWarning, Check: domain.FindingSetupCheck,
			Message: fmt.Sprintf("%s's old bin goes back to %s, which still holds "+
				"the next bin, and that loader has no buffer and no second home for %s. Each swap waits until "+
				"someone frees a spot", claim.CoreNodeName, spot, part)})
	}
	return out
}

// setDownBeforeLift reports whether any leg sets a cart down on spot with
// nothing lifted there first: no earlier lift there in the same leg and, for a
// leg of the pair, no lift there in the other (noSpotFindings). A follow-on
// retrieve is its lift at its source and its set-down at its delivery.
func setDownBeforeLift(legs []SteadyLeg, spot string) bool {
	pairLifts := map[string]bool{}
	for _, l := range legs {
		for _, s := range l.Steps {
			pairLifts[l.Leg] = pairLifts[l.Leg] || (s.Action == protocol.ActionPickup && s.Node == spot)
		}
	}
	for _, l := range legs {
		lifted := (l.Leg == SteadyLegA && pairLifts[SteadyLegB]) || (l.Leg == SteadyLegB && pairLifts[SteadyLegA])
		steps := l.Steps
		if r := l.Retrieve; r != nil {
			steps = []protocol.ComplexOrderStep{{Action: protocol.ActionPickup, Node: r.Source},
				{Action: protocol.ActionDropoff, Node: r.Delivery}}
		}
		for _, s := range steps {
			if s.Node != spot {
				continue
			}
			if s.Action == protocol.ActionDropoff && !lifted {
				return true
			}
			lifted = lifted || s.Action == protocol.ActionPickup
		}
	}
	return false
}
