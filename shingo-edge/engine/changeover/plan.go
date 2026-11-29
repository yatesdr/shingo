// Package changeover holds the pure data shapes for the changeover order
// plan. The engine package builds a Plan from a set of node diffs and then
// applies it (creating orders, linking node tasks). Keeping the shapes in
// their own package lets the planner be exercised in tests without spinning
// up an Engine.
package changeover

import (
	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/release"
)

// ComplexOrderSpec describes a single complex order to be created.
//
// ProcessNode is the line node the order belongs to (the node whose claim
// drove the plan). Distinct from DeliveryNode for swap orders that drop at
// a supermarket but conceptually "live" at the line. Threaded through to
// ComplexOrderRequest.ProcessNode so Core can pick the line bin for
// order.BinID and target the right bin at release-time fallback.
type ComplexOrderSpec struct {
	DeliveryNode string
	ProcessNode  string
	Steps        []protocol.ComplexOrderStep
	AutoConfirm  bool
	PayloadCode  string // when non-empty, overrides lookupPayloadMeta
	// CurtainWaits: put a station wait in front of each pickup at a curtained
	// node at creation, with the Edge's own intent (S7).
	CurtainWaits bool
}

// RetrieveOrderSpec describes a fallback retrieve order.
type RetrieveOrderSpec struct {
	RetrieveEmpty bool
	DeliveryNode  string
	// SourceNode names the supermarket node group Core should pull from.
	// Empty falls back to Core's global FIFO scan (legacy behaviour).
	// Changeover specs populate this from diff.ToClaim.InboundSource so
	// fallback retrieves honour the configured supermarket — same fix as
	// the bin_loader retrieve plumbing in orders/manager.go.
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
// the post-creation node-task state. If Err is non-nil the applier records
// the failure (and sets the node task to "error") without creating orders.
//
// SupplyOrder and EvacOrder are positional, not robot identities. A drop
// fills only EvacOrder (single robot, evac steps with a staged-wait gate).
// A swap fills both (resupply + removal). The names describe what the
// order does, not which "side" of a two-robot pair it belongs to.
type NodeAction struct {
	NodeID   int64
	NodeName string
	// CoreNodeName is the node's CORE name — the identity every routing
	// decision is keyed by. NodeName is the Edge's display name and the two
	// are free to differ, so a pass that edits legs by node (the tooling
	// decorator) has to read this one.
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

// OrderCount is how many ORDER ROWS applying this plan will create — the
// changeover episode's expected_orders.
//
// The design calls this "the sourcing plan's bin count", and this IS that
// count: one order per bin the plan intends to move. Taking it from the plan
// rather than from the node or action count is the same principle as the cell
// kind's — the system's own stated intent, captured once, in the unit the ratio
// is measured in. A node can contribute zero orders (unchanged), one (a drop or
// an add), or two (a swap), so counting nodes would be wrong on every
// changeover that mixes them.
//
// Actions with a planning-time error contribute nothing: the applier creates no
// orders for them, so counting them would make a changeover that failed
// pre-flight look as if it had under-delivered.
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
// changeover preview and the flow composer's preview both return. It mirrors
// NodeAction but turns the error into a string and flattens the OrderSpec
// union so a UI can render it without a discriminator dance.
//
// NodeName is the Edge display name (process_nodes.name, free text);
// CoreNodeName is the identity every routing decision and the composer's
// picture are keyed by. Both travel.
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
	// From / To are the order's REAL first pickup and last drop-off — where a
	// bin is fetched and where it ends up (U10 P1).
	//
	// ADDED FOR THE ORDERS SENTENCE, and it could not be built without them.
	// Both S9s read `Robot · from → to · what`, and DeliveryNode alone answers
	// half of that: a supply order's delivery node is where the bin GOES, and
	// the sentence also has to say where it came from. A complex order's ends
	// live inside Steps, which the wire carried only as a COUNT
	// (`step_count: 3`), so the UI had the shape of the order and neither end
	// of it — which is why S9 said "brings the new bin to PLN_02" and could
	// not say from where.
	//
	// Read off the plan rather than guessed from the claim: a complex order's
	// steps are what the robot is actually told to do, and the claim's
	// inbound_source is what an engineer asked for. When a decorator rewrites
	// a leg, these follow and the claim does not.
	//
	// Additive on an EDGE DTO. Nothing under protocol/ moves for a sentence.
	From        string `json:"from,omitempty"`
	To          string `json:"to,omitempty"`
	StepCount   int    `json:"step_count,omitempty"`
	PayloadCode string `json:"payload_code,omitempty"`
	AutoConfirm bool   `json:"auto_confirm"`
	// Hold is where a tool change holds this order's bin until Tooling done,
	// read off the order's own steps (holdOf), never worked out a second time
	// from the claims; nil for an order nothing holds for Tooling done. Edge
	// only, like From and To: the Go screen's sentences read it
	// (composer-model.js orderSentences), to say where each held bin waits
	// and where its new bin comes from (owner, sixth answers, 2026-11-28,
	// item 7). TestToPreviewSpec_TheHoldIsReadOffTheSteps.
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
		from, to := stepEnds(spec.Complex.Steps)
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
			Hold:         holdOf(spec.Complex.Steps),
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

// stepEnds is a complex order's first pickup and last dropoff.
//
// FIRST AND LAST, not first and second: a quarter-child-cart sequence picks up
// once and drops off two or three times, and the sentence is about where the
// bin ends up rather than about every stop on the way. A `wait` step is not an
// end of anything.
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
// set-down, or, where the order set it down at that pickup's node itself (the
// same bin out to a staging and back), at the pickup that brought it there.
// Every builder that holds for Tooling done writes one of these shapes
// (buildToolingEvacSteps in engine/material_orders.go; holdInbound,
// holdComplexInbound, setCarryoverRoundTrip and carryOutFirst in
// engine/changeover_tooling.go; pinned over the real legs by
// TestToolChange_ThePreviewSaysWhereEachNewBinWaits), and this reads them as
// written rather than asking the claims again.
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
		lift = pickupBefore(steps, prev)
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
