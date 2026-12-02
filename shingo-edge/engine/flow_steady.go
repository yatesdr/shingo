// flow_steady.go: a preview's steady state, the orders each cell of a draft
// makes when its position asks for a swap (FlowPreviewRequest.Steps). There is
// no step logic here: every leg is the output of the function the runtime calls
// for it (BuildSwapDispatch for the pair at REQUEST, BuildSequentialBackfillSteps
// for a sequential line's Order B at A's release, carrierSpec for Robot 3's
// carrier to an index press's back at Robot 2's lift). This file decides which
// of those a cell's legs owe, read from the legs' own steps (followOnPositions)
// as the runtime does, and whether a cell is complete enough to draw
// (notComplete).

package engine

import (
	"fmt"
	"strings"

	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/domain/flowspec"
	"shingoedge/store/processes"
)

// SteadyCell is one draft cell's steady-state orders.
type SteadyCell struct {
	CoreNodeName string `json:"core_node_name"`
	Role         string `json:"role"`
	SwapMode     string `json:"swap_mode"`
	// Error is why the cell has no legs: BuildSwapDispatch's refusal of the
	// cell as drafted (a field its mode needs is blank), or notComplete's.
	Error string `json:"error,omitempty"`
	// FollowOns is the pair's count of orders made after a lift
	// (SwapDispatch.FollowOns), the count the plan expects.
	FollowOns int `json:"follow_ons"`
	// Legs is never nil: a cell whose mode makes no complex swap has none.
	Legs []SteadyLeg `json:"legs"`
}

// SteadyLeg is one order of a cell's steady state.
type SteadyLeg struct {
	// Leg is SteadyLegA, SteadyLegB or SteadyLegFollowOn.
	Leg string `json:"leg"`
	// Position is the position a follow-on is owed to.
	Position string `json:"position,omitempty"`
	// Kind is SteadyKindComplex (Steps) or SteadyKindRetrieve (Retrieve).
	Kind     string                      `json:"kind"`
	Steps    []protocol.ComplexOrderStep `json:"steps,omitempty"`
	Retrieve *SteadyRetrieve             `json:"retrieve,omitempty"`
}

// SteadyRetrieve is a plain retrieve's fields as carrierSpec builds them.
type SteadyRetrieve struct {
	Source      string `json:"source"`
	Delivery    string `json:"delivery"`
	PayloadCode string `json:"payload_code"`
	Empty       bool   `json:"empty"`
}

const (
	SteadyLegA        = "A"
	SteadyLegB        = "B"
	SteadyLegFollowOn = "follow_on"

	SteadyKindComplex  = "complex"
	SteadyKindRetrieve = "retrieve"
)

// steadyCells is the draft's steady state, one entry per cell of the request,
// in the request's order. Pure: no read and no write.
func steadyCells(d flowDraft) []SteadyCell {
	out := make([]SteadyCell, 0, len(d.cells))
	for i := range d.cells {
		out = append(out, steadyCell(&d.cells[i].claim))
	}
	return out
}

// steadyCell is one claim's steady state.
//
// The node handed to BuildSwapDispatch is named for the claim's core node: it
// is read only for a refusal's wording, and a draft cell may have no process
// node yet.
func steadyCell(claim *processes.NodeClaim) SteadyCell {
	out := SteadyCell{CoreNodeName: claim.CoreNodeName, Role: string(claim.Role), SwapMode: string(claim.SwapMode),
		Legs: []SteadyLeg{}}
	disp, err := BuildSwapDispatch(&processes.Node{Name: claim.CoreNodeName}, claim)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	if disp == nil {
		return out
	}
	out.FollowOns = disp.FollowOns
	for i, o := range disp.Orders {
		out.Legs = append(out.Legs, SteadyLeg{Leg: []string{SteadyLegA, SteadyLegB}[i], Kind: SteadyKindComplex,
			Steps: o.Steps})
	}
	// A sequential line's follow-on is its Order B: the line its removal lifts
	// and nothing sets down on.
	if claim.SwapMode == protocol.SwapModeSequential &&
		len(followOnPositions([]string{claim.CoreNodeName}, disp.steps(0), disp.steps(1))) > 0 {
		out.Legs = append(out.Legs, SteadyLeg{Leg: SteadyLegFollowOn, Position: claim.CoreNodeName,
			Kind: SteadyKindComplex, Steps: BuildSequentialBackfillSteps(claim)})
	}
	// An index press's follow-ons are Robot 3's: each position behind the front
	// the pair lifts from and sets nothing down on, as followOnOnPickup finds it
	// over the pair's steps. Quantity 1 is what followOnOnPickup asks for.
	for _, pos := range followOnPositions(claim.DependentPositions(), disp.steps(0), disp.steps(1)) {
		spec := carrierSpec(claim, pos, 1)
		out.Legs = append(out.Legs, SteadyLeg{Leg: SteadyLegFollowOn, Position: pos, Kind: SteadyKindRetrieve,
			Retrieve: &SteadyRetrieve{Source: spec.Source, Delivery: spec.Delivery, PayloadCode: spec.Payload, Empty: spec.Empty}})
	}
	if why := notComplete(claim, out.Legs); why != "" {
		return SteadyCell{CoreNodeName: out.CoreNodeName, Role: out.Role, SwapMode: out.SwapMode, Error: why, Legs: []SteadyLeg{}}
	}
	return out
}

// notComplete is why a cell's legs are not drawn though the builders made
// them: a step names no node, and each routing field flowspec requires that the
// claim leaves blank is named. "" when every step names its node or nothing
// required is blank (a source flowspec does not require: Core picks the bin).
// The builders make one such step: Sequential A/B's Order B at a blank inbound
// source, which the save refuses (flowspec Required) but the preview builds; a
// blank outbound destination is the builders' own refusal (requireOutboundDestination).
// PIN: TestPreviewFlow_SteadyIsTheRequestBuilders (sequential/no_source;
// the */no_destination rows are the builders' refusal; two_robot/no_source is
// the blank Core picks, drawn as built).
func notComplete(claim *processes.NodeClaim, legs []SteadyLeg) string {
	nodeless := false
	for _, l := range legs {
		for _, s := range l.Steps {
			nodeless = nodeless || (s.Node == "" && (s.Action == protocol.ActionPickup || s.Action == protocol.ActionDropoff))
		}
		nodeless = nodeless || (l.Retrieve != nil && (l.Retrieve.Source == "" || l.Retrieve.Delivery == ""))
	}
	if !nodeless {
		return ""
	}
	need := flowspec.Steady(claim.Role, claim.SwapMode)
	var blank []string
	for _, f := range flowspec.RoutingFields() {
		if need[f] == flowspec.Required && !domain.ClaimHas(claim, f) {
			blank = append(blank, string(f))
		}
	}
	if len(blank) == 0 {
		return ""
	}
	return fmt.Sprintf("node %s: a step names no node (blank: %s)", claim.CoreNodeName, strings.Join(blank, ", "))
}
