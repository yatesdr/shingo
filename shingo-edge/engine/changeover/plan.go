// Package changeover holds the changeover order plan's data shapes and the
// preview's wire shape for them. The engine builds a Plan from a set of node
// diffs (BuildChangeoverPlanReporting) and applies it, creating orders and
// linking node tasks.
package changeover

import (
	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/release"
)

// ComplexOrderSpec describes a single complex order to be created.
//
// ProcessNode is the line node the order is for (the node whose claim drove
// the plan), which differs from DeliveryNode for an order that drops at a
// supermarket. It travels as ComplexOrderRequest.ProcessNode, the press Core
// keys its per-press readings on.
type ComplexOrderSpec struct {
	DeliveryNode string
	ProcessNode  string
	Steps        []protocol.ComplexOrderStep
	AutoConfirm  bool
	PayloadCode  string // when non-empty, overrides lookupPayloadMeta
	// CurtainWaits: put a station wait in front of each pickup at a curtained
	// node at creation, with the Edge's own intent (release.OriginCreation).
	CurtainWaits bool
}

// RetrieveOrderSpec describes a fallback retrieve order.
type RetrieveOrderSpec struct {
	RetrieveEmpty bool
	DeliveryNode  string
	// SourceNode names the supermarket node group Core should pull from; empty
	// is Core's global FIFO search. A changeover's add sets it from the
	// entering claim's InboundSource (planAddAction).
	SourceNode  string
	StagingNode string
	PayloadCode string
	AutoConfirm bool
}

// OrderSpec is one of Complex / Retrieve. Exactly one field is set.
type OrderSpec struct {
	Complex  *ComplexOrderSpec
	Retrieve *RetrieveOrderSpec
}

// NodeAction is the per-node plan: zero, one, or two orders to create plus
// the post-creation node-task state. If Err is non-nil the applier puts the
// node task in error with the reason (failNodeTask) and creates no orders.
//
// SupplyOrder and EvacOrder are named for what each order does, not for a
// robot or a side of a two-robot pair. A drop fills only EvacOrder; an add
// only SupplyOrder; a two-leg swap both, and a one-robot trip or a tool
// change's clearing leg SupplyOrder alone (assignSwap).
type NodeAction struct {
	NodeID   int64
	NodeName string
	// CoreNodeName is the node's CORE name — the identity every routing
	// decision is keyed by. NodeName is the Edge's display name and the two
	// are free to differ, so what edits an action's legs by node
	// (carryOutFirst, holdInbound) has to read this one.
	CoreNodeName string
	Situation    string
	SupplyOrder  *OrderSpec           // "next material" — staging / delivery order. nil for drops.
	EvacOrder    *OrderSpec           // "old material release" — swap/evac/release order. nil for adds.
	NextState    domain.NodeTaskState // node-task state to set on success
	LogTag       string               // short tag used in success log line
	Err          error                // pre-flight validation failure (planning-time)
	// ClearsAtStart: the action's leg that lifts the node's carrier has no
	// release in front of it and goes at START: the supply order of a tool
	// change's clearing leg, the evac order of a marked drop. START is then
	// the operator's press: the applier locks the departing produce count
	// there, as a Ready press's release does elsewhere.
	ClearsAtStart bool
	// FollowOns is how many orders the action's legs leave to be made after a
	// lift: one per position of the incoming claim they lift from and set
	// nothing down on, FollowOnPositions. Counted by OrderCount.
	FollowOns int `json:",omitempty"`
	// FollowOnPositions are those positions, which the whole-plan check counts
	// as set down on (rule 12: the follow-on brings their bin).
	FollowOnPositions []string `json:"-"`
	// Warning is a planned action that runs slower than its styles' swaps
	// would, said before START: rule 8's direct trip, when there is no place
	// to hold the new bin. It refuses nothing (rule 13). Read by the preview
	// (PreviewAction.Warning) and the save preview's findings.
	Warning string `json:",omitempty"`
}

// Plan is the full set of per-node actions for a changeover.
type Plan struct {
	Actions []NodeAction
}

// OrderCount is how many order rows applying this plan creates, one per bin
// the plan moves: what the flow preview shows, and the plan's part of a
// changeover episode's expected_orders (START adds its returns). It is taken
// from the plan, not from the nodes or actions, because a node makes zero,
// one or two orders and its follow-ons. An action with a planning-time error
// adds nothing: the applier creates no orders for it, so counting it would
// make a changeover that failed pre-flight look as if it had under-delivered.
func (p Plan) OrderCount() int {
	n := 0
	for _, a := range p.Actions {
		if a.Err != nil {
			continue
		}
		if a.SupplyOrder != nil {
			n++
		}
		if a.EvacOrder != nil {
			n++
		}
		n += a.FollowOns
	}
	return n
}

// PreviewAction is the wire shape of one NodeAction: what the desktop's
// changeover preview and the flow composer's preview both return. It turns
// the error into a string and flattens the OrderSpec union. NodeName is the
// Edge display name (process_nodes.name, free text); CoreNodeName is the
// identity every routing decision and the composer's picture are keyed by.
type PreviewAction struct {
	NodeID       int64        `json:"node_id"`
	NodeName     string       `json:"node_name"`
	CoreNodeName string       `json:"core_node_name"`
	Situation    string       `json:"situation"`
	SupplyOrder  *PreviewSpec `json:"supply_order,omitempty"`
	EvacOrder    *PreviewSpec `json:"evac_order,omitempty"`
	NextState    string       `json:"next_state,omitempty"`
	LogTag       string       `json:"log_tag,omitempty"`
	Error        string       `json:"error,omitempty"`
	// Warning is NodeAction.Warning: the action plans, and the line stands
	// bare longer for it.
	Warning string `json:"warning,omitempty"`
}

// PreviewSpec is one order of a PreviewAction, flattened.
type PreviewSpec struct {
	Kind         string `json:"kind"` // "complex" or "retrieve"
	DeliveryNode string `json:"delivery_node,omitempty"`
	StagingNode  string `json:"staging_node,omitempty"`
	// From and To are the order's first pickup and last drop-off (stepEnds),
	// where a bin is fetched and where it ends up, for the orders sentence
	// (`Robot · from → to · what`): the wire carries a complex order's steps
	// only as StepCount. They are read off the plan's steps, what the robot is
	// told to do, not the claim's inbound_source, so they follow the leg as
	// built, a tool change's trip or hold included. An Edge DTO only; nothing
	// under protocol/ carries them.
	From        string `json:"from,omitempty"`
	To          string `json:"to,omitempty"`
	StepCount   int    `json:"step_count,omitempty"`
	PayloadCode string `json:"payload_code,omitempty"`
	AutoConfirm bool   `json:"auto_confirm"`
	// Hold is where a tool change holds this order's bin until Tooling done,
	// read off the order's own steps (holdOf), not worked out again from the
	// claims; nil for an order nothing holds for Tooling done. Edge only, like
	// From and To: the Go screen's sentences read it (composer-model.js
	// orderSentences) to say where each held bin waits and where its new bin
	// comes from.
	// PIN: TestToPreviewSpec_TheHoldIsReadOffTheSteps
	Hold *PreviewHold `json:"hold,omitempty"`
}

// PreviewHold is a tool change's hold on one order, read off its steps.
type PreviewHold struct {
	// At is the node of the order's first Tooling done wait: where the robot
	// waits with the bin, or under it.
	At string `json:"at"`
	// AtSource: the robot waits under the bin where it is lifted (the
	// No-staging shape: the wait, then the pickup at the same node), so the
	// bin waits at its source.
	AtSource bool `json:"at_source,omitempty"`
	// From is where the bin the order sets down last was first lifted: the
	// new bin's source, or the position itself when the same bin steps out
	// and comes back (the carry-over's Out and back).
	From string `json:"from"`
	// ClearedTo is where the order sets down the bin it lifts before that
	// one: a tool change's clearing leg takes the old bin off the position to
	// its outbound before it fetches the new one. "" when the held bin is the
	// order's first lift.
	ClearedTo string `json:"cleared_to,omitempty"`
}

// ToPreviewAction flattens one planned action for the wire.
func ToPreviewAction(a NodeAction) PreviewAction {
	out := PreviewAction{
		NodeID:       a.NodeID,
		NodeName:     a.NodeName,
		CoreNodeName: a.CoreNodeName,
		Situation:    a.Situation,
		SupplyOrder:  ToPreviewSpec(a.SupplyOrder),
		EvacOrder:    ToPreviewSpec(a.EvacOrder),
		NextState:    string(a.NextState),
		LogTag:       a.LogTag,
		Warning:      a.Warning,
	}
	if a.Err != nil {
		out.Error = a.Err.Error()
	}
	return out
}

// ToPreviewSpec flattens one OrderSpec; nil stays nil.
func ToPreviewSpec(spec *OrderSpec) *PreviewSpec {
	if spec == nil {
		return nil
	}
	if spec.Complex != nil {
		steps := withoutClearing(spec.Complex.Steps)
		from, to := stepEnds(steps)
		if to == "" {
			// A complex order with no dropoff step still ends somewhere, and
			// the delivery node is where.
			to = spec.Complex.DeliveryNode
		}
		return &PreviewSpec{
			Kind:         "complex",
			DeliveryNode: spec.Complex.DeliveryNode,
			StepCount:    len(spec.Complex.Steps),
			AutoConfirm:  spec.Complex.AutoConfirm,
			From:         from,
			To:           to,
			Hold:         holdOf(steps),
		}
	}
	if spec.Retrieve != nil {
		// A retrieve fetches from SourceNode — the supermarket group the claim
		// named — and lands at the staging node when there is one, because
		// that is where the robot actually stops. The delivery node is where
		// the bin is FOR, and on a two-robot swap the two are different nodes.
		to := spec.Retrieve.StagingNode
		if to == "" {
			to = spec.Retrieve.DeliveryNode
		}
		return &PreviewSpec{
			Kind:         "retrieve",
			DeliveryNode: spec.Retrieve.DeliveryNode,
			StagingNode:  spec.Retrieve.StagingNode,
			PayloadCode:  spec.Retrieve.PayloadCode,
			AutoConfirm:  spec.Retrieve.AutoConfirm,
			From:         spec.Retrieve.SourceNode,
			To:           to,
		}
	}
	return nil
}

// withoutClearing is steps without each lift that clears a node for the robot to
// hold at (IfThere) and its set-down: the bin it takes, if one stands there, is
// neither the one the leg brings nor the one it takes away.
// PIN: TestToolChange_ThePreviewSaysWhereTheNewBinComesFrom
func withoutClearing(steps []protocol.ComplexOrderStep) []protocol.ComplexOrderStep {
	var out []protocol.ComplexOrderStep
	clears := false
	for _, st := range steps {
		if st.IfThere || (clears && st.Action == protocol.ActionDropoff) {
			clears = st.IfThere
			continue
		}
		out = append(out, st)
	}
	return out
}

// stepEnds is a complex order's first pickup and last dropoff, not its first
// two stops: a sequence can pick up once and drop off two or three times, and
// the sentence is about where the bin ends up. A wait step is not an end.
func stepEnds(steps []protocol.ComplexOrderStep) (from, to string) {
	for _, st := range steps {
		switch st.Action {
		case "pickup":
			if from == "" {
				from = st.Node
			}
		case "dropoff":
			if st.Node != "" {
				to = st.Node
			}
		}
	}
	return from, to
}

// holdOf is a complex order's Tooling done hold, nil when it has none: the
// node of its first Tooling done wait, and the bin it holds there, the one the
// order sets down last. That bin was lifted at the last pickup before that
// set-down, or, where the order set it down at that pickup's node itself, at the
// pickup that brought it there. The position's own bin set down there is another
// one, unless that pickup brings it back (ElseFrom).
// Every builder that holds for Tooling done writes one of these shapes
// (toolChangeTrip.bringAndHold in engine/material_orders.go; holdInbound,
// holdComplexInbound and setCarryoverRoundTrip in engine/changeover_tooling.go),
// and this reads them as written rather than asking the claims again.
// PIN: TestToolChange_ThePreviewSaysWhereEachNewBinWaits
func holdOf(steps []protocol.ComplexOrderStep) *PreviewHold {
	wait, last := -1, -1
	for i, st := range steps {
		switch {
		case wait < 0 && st.Action == protocol.ActionWait && st.Purpose == string(release.PurposeToolingDone):
			wait = i
		case st.Action == protocol.ActionDropoff && st.Node != "":
			last = i
		}
	}
	if wait < 0 || last < 0 {
		return nil
	}
	lift := pickupBefore(steps, last)
	for lift > 0 {
		prev := lift - 1
		for prev >= 0 && steps[prev].Action == protocol.ActionWait {
			prev--
		}
		if prev < 0 || steps[prev].Action != protocol.ActionDropoff || steps[prev].Node != steps[lift].Node {
			break
		}
		brought := pickupBefore(steps, prev)
		if brought >= 0 && steps[brought].Node == steps[last].Node && steps[lift].ElseFrom == "" {
			break // the old bin went where the new one is fetched
		}
		lift = brought
	}
	if lift < 0 {
		return nil
	}
	h := &PreviewHold{At: steps[wait].Node, From: steps[lift].Node}
	h.AtSource = wait < lift && h.At == h.From
	for i := 0; i < lift; i++ {
		if steps[i].Action == protocol.ActionPickup {
			h.ClearedTo = firstDropoffAfter(steps, i)
			break
		}
	}
	return h
}

// pickupBefore is the index of the last pickup before step i, -1 for none.
func pickupBefore(steps []protocol.ComplexOrderStep, i int) int {
	for j := i - 1; j >= 0; j-- {
		if steps[j].Action == protocol.ActionPickup {
			return j
		}
	}
	return -1
}

// firstDropoffAfter is the node of the first dropoff after step i, "" for none.
func firstDropoffAfter(steps []protocol.ComplexOrderStep, i int) string {
	for _, st := range steps[i+1:] {
		if st.Action == protocol.ActionDropoff {
			return st.Node
		}
	}
	return ""
}
