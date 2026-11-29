package plan

import (
	"time"

	"shingo/protocol"
)

// legs.go — the leg shapes: the step a plan's legs are made of, and the shape of
// a single-bin transport.

// Step is one leg step with concrete node names after resolution (dispatch
// calls it resolvedStep, and persists a list of them as steps_json).
type Step struct {
	Action string `json:"action"`
	Node   string `json:"node,omitempty"`
	// Group is the originating NGRP name when Node was resolved from a node
	// group. Retained so a store drop-off that loses the dispatch-time slot
	// claim can revert Node->Group and be re-resolved to a free slot on the
	// next scanner tick. Empty (the field) for concrete (non-group) nodes.
	Group string `json:"group,omitempty"`
	// Empty mirrors protocol.ComplexOrderStep.Empty: a pickup leg that must
	// fetch an EMPTY carrier (produce "bring an empty to fill") rather than a
	// payload-matching full. Threaded through resolution + claim so the
	// distinction survives steps_json persistence and scanner replay.
	Empty bool `json:"empty,omitempty"`
	// PayloadCode mirrors protocol.ComplexOrderStep.PayloadCode: the payload
	// THIS leg's bin selection resolves against, when it must differ from the
	// order's. Threaded through resolution + claim + steps_json for exactly the
	// reason Empty is, and the sim proved the reason on 2026-08-25: without it
	// the FIRST resolution honoured the incoming style's carrier type and parked
	// correctly when none was free, and the REPLAY rebuilt the step without the
	// payload, fell back to the order's — the outgoing style's — and delivered
	// the carrier the press was leaving. Right until it retried.
	PayloadCode string `json:"payload_code,omitempty"`
	// BinID mirrors protocol.ComplexOrderStep.BinID: the one bin this pickup
	// takes (an operator's pick of a held partial). Threaded through for the
	// same reason as PayloadCode: a replay that dropped it would source the leg
	// afresh and give the operator a carrier they did not choose.
	BinID int64 `json:"bin_id,omitempty"`
	// ExclusiveSlot mirrors protocol.ComplexOrderStep.ExclusiveSlot: this dropoff
	// lands on a node holding one bin at a time (a staging node), which Core's
	// role test cannot recognise on its own. Threaded through resolution for the
	// same reason as Empty — slotNeedsOver reads it off the PERSISTED steps on every
	// scanner replay, not just on the intake pass, so losing it at any hop would
	// silently un-reserve the node on the first retry.
	ExclusiveSlot bool `json:"exclusive_slot,omitempty"`
	// Credit is the credit a gate gave this set-down THIS PASS when its node
	// stands occupied and the swap sibling's lift will clear it with the sibling
	// waiting standing there (ClearAtStep, CreditStanding): never stamped, so it
	// rides the step in memory to the hand, whose slot claim credits the
	// sibling's bin (dispatch handFromComplexPlan). Never persisted: a re-read
	// plan carries none, and every pass asks again.
	Credit *Credit `json:"-"`

	// ── WHO RELEASES THIS WAIT ────────────────────────────────────────────
	//
	// Meaningful only on an ActionWait step. One plan can hold an operator wait
	// and a lane wait at the same time, and no column on the order row can say
	// which one the order is parked at — wait_index names a POSITION, and the
	// kind is a property of the step in that position. So it lives here.
	//
	// This is the final form of core_staged/edge_staged: the distinction is
	// real, and it is on the STEP rather than on the status.
	//
	// ZERO VALUE IS THE OPERATOR WAIT, which is what every plan ever written
	// carries, so nothing needs migrating and an unstamped step keeps exactly
	// the meaning it had. WaitKindLane is stamped by the one thing that creates
	// a lane wait.
	WaitKind string `json:"wait_kind,omitempty"`
	// WaitLane is the lane whose evaluator owns this wait — 0 unless WaitKind
	// is WaitKindLane.
	//
	// A NODE ID, not a name, and it is the one field here that is not a name.
	// Node and Group are names because they are RESOLVED against the node graph
	// and re-resolved as the plant changes (an NGRP becomes a concrete child).
	// This is not resolved against anything: it is an identity pin, written once
	// when the wait is created and read only by Core's own routing, whose entire
	// API is already keyed on lane id (EvaluateLaneReleases, laneGates.lock,
	// LaneIDsForGateEvent, ListHeldLegParentsInLane). A name would need a lookup
	// per candidate on the release path and would not survive a lane rename —
	// and unlike Node, nothing downstream re-derives it from the plant.
	WaitLane int64 `json:"wait_lane,omitempty"`
	// WaitGroup is the node group whose gate owns this wait — the key the gate
	// is evaluated under (C2c ruling 4: a waiter is keyed by its group). WaitLane
	// still names the lane the entry after the wait is in, and for a group drop
	// it is written at release, to the lane the chooser picked (rebindWaitLane).
	//
	// ADDITIVE, no migration (DESIGN-C2c §7.8): steps_json is TEXT, and a plan
	// written before the field carries only WaitLane. The one reader rule, used
	// everywhere (dispatch.groupOfLane at the readers): WaitGroup when set, otherwise the parent
	// of WaitLane.
	WaitGroup int64 `json:"wait_group,omitempty"`
	// TurnHeldAt is set on a STATION wait when the station released it before
	// the robot's jack table was turned at the node (dispatch/table_turn.go):
	// Core took the release and holds the lift until the table reads the
	// node's angle. From then the wait is Core's (dispatch.coreOwnsWait),
	// reported as WaitKindTurn, and the wait keeps its own kind: the Edge
	// numbers station waits, and a changed kind would re-number its plan and
	// re-send a release.
	//
	// NOT "held_at": the vacate hold's population query matches that string
	// (orders.VacateWaitCandidates), and a turn-held order is not a vacate hold.
	TurnHeldAt *time.Time `json:"turn_held_at,omitempty"`

	// Vacate is set on a DROPOFF the vacated-slot rule admitted: a drop that
	// would otherwise have waited, onto a node whose only bin a committed lift
	// takes first (vacated.go). It names the node it was granted for, and
	// every reader honours it only while the step still drops there
	// (StampHonoured), so a stamp left behind by a writer that re-pointed the
	// step stops counting on its own. Only Core reads Core's steps_json.
	Vacate *Vacate `json:"vacate,omitempty"`
	// Anchor is the Edge-authored home a dedicated-loader return was pointed at
	// before the vacated arm re-pointed it (placeForLoader). Placement
	// re-derives from it on a later pass, so a parked pair does not re-anchor on
	// the slot its partner happened to vacate last time. Written only by the
	// vacated arm; every other placement leaves it empty and behaves as before.
	Anchor string `json:"anchor,omitempty"`
}

// WaitKindLane marks a wait ONLY the lane evaluator may advance: its
// precondition is a lane fact (a dig, a robot inside, a slot reachable) that
// nothing outside Core can observe.
//
// The absence of this value means an OPERATOR wait — a station reports
// something Core genuinely cannot see, and HandleOrderRelease advances it. That
// asymmetry is deliberate: the older, larger population is the one that needs
// no marker.
const WaitKindLane = protocol.WaitKindLane

// WaitKindStation marks a wait the STATION advances — the swap choreography's
// own gates ("hold at staging until the line clears", "tooling done", "ready",
// the changeover cutover). Its precondition is something a person or a station
// observes and Core cannot, which is the mirror image of WaitKindLane.
//
// ── IT EXISTS BECAUSE ABSENCE COULD NOT CROSS THE WIRE ────────────────────
//
// The rule used to be "zero value means operator wait", and inside Core that
// was enough: the splice stamps the lane waits, everything else is the station's
// by elimination. It stops being enough at the boundary. The Edge holds the plan
// it authored and receives no stamp at all, so it cannot distinguish "no kind
// because the station owns it" from "no kind because nobody said" — and neither
// can the HMI it draws. Absence is not a claim; it is the lack of one.
//
// So ownership is now DECLARED by whoever authors the wait, on both sides, and
// the zero value is reserved for pre-ruling plans still in flight.
const WaitKindStation = protocol.WaitKindStation

// WaitKindVacate marks a wait Core releases once a named bin has left a named
// node (protocol.WaitKindVacate). Stored only on a plan Core authors; a station
// wait becomes Core's the same way when its next drop carries a held vacate
// stamp (dispatch.coreOwnsWait).
const WaitKindVacate = protocol.WaitKindVacate

// WaitKindTurn marks a wait Core releases once the robot's jack table reads the
// node's turn angle (protocol.WaitKindTurn, dispatch/table_turn.go). Inserted
// only by Core, in front of a lift or a set-down at a turn node.
const WaitKindTurn = protocol.WaitKindTurn

// TransportLegs expresses a single-bin transport — retrieve, retrieve_empty, or
// move — as the canonical two-step plan: pick the (already-resolved) source bin
// up, drop it at the (already-resolved) delivery node. stepsToBlocks yields
// [pickup@source, dropoff@dest] → [JackLoad@source, JackUnload@dest], the
// TransportOrderRequest the transport tail has always built.
//
// emptyPickup marks the pickup as an empty-carrier fetch (retrieve_empty) so the
// intent survives as STEP DATA (Step.Empty) — the property that replaced the
// OrderType==RetrieveEmpty scanner fork — rather than as the order's type. It
// does not change the fleet block shape.
func TransportLegs(sourceNode, deliveryNode string, emptyPickup bool) []Step {
	return []Step{
		{Action: protocol.ActionPickup, Node: sourceNode, Empty: emptyPickup},
		{Action: protocol.ActionDropoff, Node: deliveryNode},
	}
}

// UnloadOnlyLegs is the carried-bin recovery plan: put down what you are
// already carrying, here.
//
// NO PICKUP, and that is not an optimisation. The bin is on the robot's deck;
// its source node is the synthetic carrier node, which is a bookkeeping row and
// not a map point. A pickup step would send the robot to a place that does not
// exist, and a pickup at the DESTINATION would tell it to lift the bin it is
// about to set down.
//
// One block out of this, a JackUnload at deliveryNode, and the order completes
// the moment the deck reports empty there — which is also how Core learns where
// the bin ended up, through the ordinary arrival path rather than an inference.
func UnloadOnlyLegs(deliveryNode string) []Step {
	return []Step{
		{Action: protocol.ActionDropoff, Node: deliveryNode},
	}
}
