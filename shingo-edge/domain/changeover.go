package domain

import "time"

// Changeover is one in-flight (or completed) style change for a
// Process. Tracks who called it, the from/to styles, and the
// transition state machine. StationTask + NodeTask rows hang off
// this row via ProcessChangeoverID.
type Changeover struct {
	ID          int64           `json:"id"`
	ProcessID   int64           `json:"process_id"`
	FromStyleID *int64          `json:"from_style_id,omitempty"`
	ToStyleID   int64           `json:"to_style_id"`
	State       ChangeoverState `json:"state"`
	CalledBy    string          `json:"called_by"`
	Notes       string          `json:"notes"`
	StartedAt   time.Time       `json:"started_at"`
	CompletedAt *time.Time      `json:"completed_at,omitempty"`
	// TriggeredBy records what drove the row to completed. Empty while in
	// progress and on a cancel. "manual" is the operator's CUTOVER,
	// "auto-catid" the CATID monitor's declaration (and its counted-part
	// force), "admin-switch" the admin's "Mark as running" (including the
	// record row of a switch with no changeover), "restore" the boot restore of a row
	// flipped before a stop; a completion past a red gate (the force and Mark
	// as running) appends "-forced" and writes the overridden blockers to
	// Notes. Rows written before 2026-11 carry "operator-hmi" or
	// "auto-task-terminal"; "manual-forced" is the withdrawn prompt-mode
	// one-tap's, "auto-catid-flip" the withdrawn automatic switch's. The
	// history panel labels each (www triggeredByLabel).
	TriggeredBy string `json:"triggered_by,omitempty"`
	// VerifyLiveCATID is the live PLC part id observed disagreeing with this
	// changeover's new active style within the short window after it completed
	// (post-cutover verification). Non-empty flags the changeover for operator
	// confirmation on the station; empty means verified, not yet checked, or the
	// new style has no expected_catid (silent).
	VerifyLiveCATID string `json:"verify_live_catid,omitempty"`
	// StartCATID and EndCATID are the PLC's confirmed CATID when the
	// changeover started and when its post-cutover watch closed ("" when the
	// monitor had none): the evidence a CATID pin is suggested from.
	StartCATID string    `json:"start_catid,omitempty"`
	EndCATID   string    `json:"end_catid,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
	// Joined fields
	ProcessName   string `json:"process_name"`
	FromStyleName string `json:"from_style_name"`
	ToStyleName   string `json:"to_style_name"`

	// UnresolvedParticipants is a transient, non-persisted advisory set only
	// on the StartProcessChangeover response: participant nodes whose
	// core_node_name resolves to NO process_nodes row.
	//
	// These are almost always press-index extension positions — physically
	// traversed by the index motion, owning no task and no order, and (before
	// participants existed) invisible to every consumer. A node with no row
	// cannot be gated, rendered, or released, so naming it here is the point:
	// it is a config gap the engineer fixes on the process-nodes page.
	//
	// ADVISORY ONLY. The changeover still starts. A hard refusal on day one
	// could block every same-bin-type press-index changeover at a plant that
	// has never had rows for those positions -- and the 2026-06-03 Springfield
	// softening is the standing evidence that a guard the floor cannot work
	// around gets disabled rather than fixed. Hardening waits on the V.4 audit
	// returning clean at both plants AND the affordance widening shipping.
	UnresolvedParticipants []string `json:"unresolved_participants,omitempty"`
}

// StationTask is the per-operator-station leg of a Changeover. The
// station's state advances independently of other stations as the
// operator works through their part of the changeover.
type StationTask struct {
	ID                  int64            `json:"id"`
	ProcessChangeoverID int64            `json:"process_changeover_id"`
	OperatorStationID   int64            `json:"operator_station_id"`
	State               StationTaskState `json:"state"`
	UpdatedAt           time.Time        `json:"updated_at"`
	// Joined fields
	StationName string `json:"station_name"`
}

// NodeTask is the per-process-node leg of a Changeover. Each node
// drives a from-claim → to-claim transition; the orchestration
// layer creates material orders against this task as needed.
type NodeTask struct {
	ID                        int64         `json:"id"`
	ProcessChangeoverID       int64         `json:"process_changeover_id"`
	ProcessNodeID             int64         `json:"process_node_id"`
	FromClaimID               *int64        `json:"from_claim_id,omitempty"`
	ToClaimID                 *int64        `json:"to_claim_id,omitempty"`
	Situation                 string        `json:"situation"`
	State                     NodeTaskState `json:"state"`
	NextMaterialOrderID       *int64        `json:"next_material_order_id,omitempty"`
	OldMaterialReleaseOrderID *int64        `json:"old_material_release_order_id,omitempty"`
	// SkipNote is the task's one operator-facing sentence: why a linked
	// order was skipped or cancelled, why the node was abandoned or its drop
	// cleared or held for capacity (the station card shows it as its
	// "Auto-skipped" chip), and on a task in error why: the reason START gave
	// (failNodeTask), which the desktop Changeover row shows, or a
	// straggler's. Empty when none was recorded. Retry clears it
	// (ReplanChangeoverNode); nothing else should.
	SkipNote  string    `json:"skip_note,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	// Joined fields
	NodeName string `json:"node_name"`
}

// IsNodeTaskStateTerminal is the function form of NodeTaskState.IsTerminal,
// retained so callers holding a NodeTaskState (formerly: a raw string)
// can use either form. See NodeTaskState.IsTerminal for the full predicate
// rationale.
func IsNodeTaskStateTerminal(state NodeTaskState, situation string) bool {
	return state.IsTerminal(situation)
}

// Blocker is one reason a changeover cannot cut over yet, in a shape the HMI
// can render as a live panel instead of a one-shot toast string.
//
// Reason is the FULL human sentence and is the only field the operator reads;
// NodeName and OrderID are the same fact in structured form so the panel can
// link a blocker to the tile or order it names. Exactly one of them is set,
// matching which conjunct produced the blocker.
//
// Hard is DISPLAY-ONLY. The operator's CUTOVER has no bypass. The door's
// force mode (engine.CutoverForced) completes past every blocker, hard or not,
// writes them to the row's notes, and leaves the tasks and orders they name
// running. Its three callers — the admin's "Mark as running" to the open
// changeover's target and to a third style, and the counted-part force in
// auto — are counted by engine TestForceDoor_ThreeCallers. The flag exists so
// the panel can distinguish "this will clear itself" from "this needs you"
// once the gate grows a soft conjunct; today every blocker is hard. Do not
// grow a second code path off it.
type Blocker struct {
	Reason   string `json:"reason"`
	NodeName string `json:"node_name,omitempty"`
	OrderID  int64  `json:"order_id,omitempty"`
	Hard     bool   `json:"hard"`
}

// BlockersToReasons projects blockers back to the flat sentence list the
// click-time error path has always produced.
//
// This exists to keep the 400 toast BYTE-IDENTICAL across the structured-
// blocker change: Blocker.Reason holds the same string the old []string
// carried, so joining these reproduces the previous message exactly. The
// structured fields are additive metadata for the panel, never a re-render of
// the sentence — if a caller ever needs different wording it composes its own
// rather than editing Reason, or the toast and the panel drift.
func BlockersToReasons(blockers []Blocker) []string {
	if len(blockers) == 0 {
		return nil
	}
	reasons := make([]string, 0, len(blockers))
	for _, b := range blockers {
		reasons = append(reasons, b.Reason)
	}
	return reasons
}

// Situation is what a changeover does at one node, decided from the outgoing
// and the incoming claim on it (ChangeoverSituation).
type Situation string

const (
	SituationUnchanged Situation = "unchanged" // nothing moves
	SituationEvacuate  Situation = "evacuate"  // a tool change: marked positions are cleared before anything is set down
	SituationSwap      Situation = "swap"      // a different part: old out, new in
	SituationDrop      Situation = "drop"      // the outgoing style uses the node, the incoming does not
	SituationAdd       Situation = "add"       // the incoming style uses the node, the outgoing did not
)

// emptyPayload is how a flow says a node is deliberately clear.
const emptyPayload = "__empty__"

// ChangeoverSituation is THE decision of what a changeover does at a node, for
// every reader: the planner (engine.DiffStyleClaims) asks it, and the save
// preview's pair check asks the planner (engine planFindings), so the two
// cannot disagree on which nodes build orders. from is the outgoing style's claim on the node,
// to the incoming one's; nil is a style that does not use the node.
//
// A tool change is not a payload question: marked positions select Evacuate
// whatever the parts do (ToolingClearanceApplies), unless every marked
// position keeps its part lineside, which is what the same-part arm answers.
func ChangeoverSituation(from, to *NodeClaim) Situation {
	switch {
	case from == nil && to == nil:
		return SituationUnchanged
	case from == nil:
		if to.PayloadCode == emptyPayload {
			return SituationUnchanged // node was empty, stays empty
		}
		return SituationAdd
	case to == nil:
		return SituationDrop
	case to.PayloadCode == emptyPayload:
		if from.PayloadCode == emptyPayload {
			return SituationUnchanged // both empty: nothing to do
		}
		return SituationDrop // explicitly clear the node
	case from.PayloadCode == emptyPayload:
		return SituationAdd // node was empty, now needs material
	case ToolingClearanceApplies(from, to):
		return SituationEvacuate
	case from.PayloadCode == to.PayloadCode && from.Role == to.Role:
		return SituationUnchanged // the same part: nothing moves
	default:
		return SituationSwap
	}
}
