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
	// order's. Threaded through resolution, claim and steps_json as Empty is,
	// so a replay resolves against the step's payload, not the order's.
	// PIN: TestResolvedStep_CarriesPayloadThroughReplay (dispatch)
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
	// SpareNode mirrors protocol.ComplexOrderStep.SpareNode: the kept spot this
	// fetch's bin may already stand on. Fit reads it.
	SpareNode string `json:"spare_node,omitempty"`
	// ElseFrom mirrors protocol.ComplexOrderStep.ElseFrom: where this pickup's
	// bin is fetched from when none is at Node. The reserve reads it.
	ElseFrom string `json:"else_from,omitempty"`
	// IfThere mirrors protocol.ComplexOrderStep.IfThere: this lift clears the
	// node for the robot to hold at, if a bin is in its way. Fit reads it.
	IfThere bool `json:"if_there,omitempty"`
	// Purpose mirrors protocol.ComplexOrderStep.Purpose: the station decision a
	// station wait belongs to. Fit leaves a swap's out when nothing is swapped.
	Purpose string `json:"purpose,omitempty"`
	// KeepWait is set on a wait whose request was already old when Core first
	// read it: a person may have fed the line by hand since, so Fit keeps it.
	KeepWait bool `json:"keep_wait,omitempty"`
	// Sent is, on a fitted plan's first step, the plan as sent, and From is each
	// step's place in it, counted from 1; 0 is a step Fit made. AsSent reads
	// them: the next pass fits the plan as sent to the floor again.
	Sent []Step `json:"sent,omitempty"`
	From int    `json:"from,omitempty"`
	// Credit is the credit a gate gave this set-down THIS PASS when its node
	// stands occupied and the swap sibling's lift will clear it with the sibling
	// waiting standing there (ClearAtStep, CreditStanding). It is not stamped:
	// it rides the step in memory to the hand, whose slot claim credits the
	// sibling's bin (dispatch handFromComplexPlan), and it is not persisted, so
	// a re-read plan carries none and every pass asks again.
	Credit *Credit `json:"-"`

	// WaitKind says who releases this wait, on an ActionWait step only. One plan
	// can hold an operator wait and a lane wait at once, and wait_index names a
	// position, not a kind, so the kind lives on the step. The zero value is the
	// operator wait every older plan carries; WaitKindLane is stamped by the one
	// thing that creates a lane wait.
	WaitKind string `json:"wait_kind,omitempty"`
	// WaitLane is the lane whose evaluator owns this wait, 0 unless WaitKind is
	// WaitKindLane. It is a node id, the one field here that is not a name: Node
	// and Group are resolved against the node graph and re-resolved as the
	// plant changes, while this is an identity pin written once and read only by
	// Core's lane routing, keyed on lane id (EvaluateLaneReleases,
	// LaneIDsForGateEvent). A name would cost a lookup per candidate and would
	// not survive a lane rename.
	WaitLane int64 `json:"wait_lane,omitempty"`
	// WaitGroup is the node group whose gate owns this wait, the key the gate is
	// evaluated under: a waiter is keyed by its group. WaitLane still names the
	// lane the entry after the wait is in; for a group drop it is written at
	// release, to the lane the chooser picked (rebindWaitLane). A plan written
	// before the field carries only WaitLane, so readers take WaitGroup when
	// set, else WaitLane's parent (dispatch.groupOfLane).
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
	// Settle is set on a STATION wait when the station's release of it went to
	// the fleet and the fleet did not answer whether it took the segment
	// (dispatch/settle_hold.go): Core holds the release and asks the fleet
	// again. From then the wait is Core's (dispatch.coreOwnsWait), reported as
	// WaitKindSettle, and it keeps its own kind, as a turn-held wait does.
	Settle *SettleHold `json:"settle,omitempty"`
	// Redirect is set on the STATION wait a robot stood at when Core replaced
	// the rest of its route with one that takes its bins home
	// (dispatch/redirect_home.go), and Core holds the send of that rest. While the
	// row is at the wait it is Core's (dispatch.coreOwnsWait), reported as
	// WaitKindSettle; it stays once passed, so the order is not redirected
	// again and confirms itself at delivered.
	Redirect *RedirectHold `json:"redirect,omitempty"`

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
	// the slot its partner happened to vacate last time. The vacated arm writes
	// it; every other placement leaves it empty.
	Anchor string `json:"anchor,omitempty"`
}

// WaitKindLane marks a wait the lane evaluator advances: its precondition is a
// lane fact (a dig, a robot inside, a slot reachable) nothing outside Core can
// observe. Without it a wait is the operator's: a station reports something
// Core cannot see, and HandleOrderRelease advances it.
const WaitKindLane = protocol.WaitKindLane

// WaitKindStation marks a wait the station advances: the swap choreography's
// own gates ("hold at staging until the line clears", "tooling done", "ready",
// the changeover cutover), whose precondition a person or a station observes
// and Core cannot, the mirror of WaitKindLane. Whoever authors the wait
// declares it, because absence cannot cross the wire: an Edge holding a plan
// with no kind cannot tell "the station owns it" from "nobody said". The zero
// value remains on older plans still in flight.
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

// WaitKindSettle is the kind Core reports for a station wait whose release it
// holds while it settles (protocol.WaitKindSettle, Step.Settle). Never stored.
const WaitKindSettle = protocol.WaitKindSettle

// SettleHold is the mark of a station release Core holds while it settles
// (Step.Settle).
type SettleHold struct {
	// PressedAt is when Core took the station's release.
	PressedAt time.Time `json:"pressed_at"`
	// AskedAt is when the last fleet call for the segment failed: Core sends
	// it again only once that call is old enough that the fleet cannot still be
	// applying it.
	AskedAt time.Time `json:"asked_at"`
	// Station and Env are the press's station and envelope id.
	Station string `json:"station"`
	Env     string `json:"env,omitempty"`
}

// RedirectHold is the mark of a redirect (Step.Redirect).
type RedirectHold struct {
	// At is when Core took the wait: five minutes on, with the fleet not
	// holding the new rest, the order is cancelled.
	At time.Time `json:"redirected_at"`
	// AskedAt is when the last fleet call for the new rest failed, as on
	// SettleHold.
	AskedAt time.Time `json:"redirect_asked_at"`
	// Written is set once the new rest is in the plan. Until then Core waits
	// for the fleet to answer whether it took the rest the wait was gating.
	Written bool `json:"rest_written,omitempty"`
	// Supersedes is the station's release Core held at the wait when the
	// redirect took it, kept while the new rest is not written; the write hands
	// it back (dispatch.supersededPress). For a turn or vacate hold Core kept
	// the station but no envelope.
	Supersedes *SettleHold `json:"supersedes,omitempty"`
	// ToLine is a changeover CANCEL's: a bin set aside off the line goes back
	// onto it (dispatch.homeRest), also when the rest is written on a later ask.
	ToLine bool `json:"to_line,omitempty"`
}

// TransportLegs expresses a single-bin transport (retrieve, retrieve_empty or
// move) as the canonical two-step plan: pick the already-resolved source bin
// up, drop it at the already-resolved delivery node. stepsToBlocks yields
// [pickup@source, dropoff@dest] → [JackLoad@source, JackUnload@dest].
//
// emptyPickup marks the pickup as an empty-carrier fetch, so the intent rides
// as step data (Step.Empty) rather than as the order's type. It does not change
// the fleet block shape.
func TransportLegs(sourceNode, deliveryNode string, emptyPickup bool) []Step {
	return []Step{
		{Action: protocol.ActionPickup, Node: sourceNode, Empty: emptyPickup},
		{Action: protocol.ActionDropoff, Node: deliveryNode},
	}
}

// UnloadOnlyLegs is the carried-bin recovery plan: put down what the robot is
// already carrying, here. There is no pickup: the bin's source is the
// synthetic carrier node, a bookkeeping row and not a map point, and a pickup
// at the destination would lift the bin about to be set down. Its one block is
// a JackUnload at deliveryNode; the order completes when the deck reports
// empty there, which is how Core learns where the bin ended, through the
// ordinary arrival path.
func UnloadOnlyLegs(deliveryNode string) []Step {
	return []Step{
		{Action: protocol.ActionDropoff, Node: deliveryNode},
	}
}
