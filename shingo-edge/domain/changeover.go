package domain

import (
	"strings"
	"time"
)

// Changeover is one in-flight (or completed) style change for a
// Process. Tracks who called it, the from/to styles, and the
// transition state machine. NodeTask rows hang off this row via
// ProcessChangeoverID.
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
	// TriggeredBy records what drove the row to its end; empty while in
	// progress and on a person's cancel. "manual" is the operator's CUTOVER,
	// "auto-catid" the CATID monitor's declaration (and its counted-part
	// force), "admin-switch" the admin's "Mark as running" (including the
	// record row of a switch with no changeover), "restore" the boot restore of
	// a row flipped before a stop, TriggeredStartRefused a START Core refused; a
	// completion past a red gate appends "-forced", the overridden blockers in
	// Notes. Older rows may carry "operator-hmi", "auto-task-terminal",
	// "manual-forced" or "auto-catid-flip", from withdrawn paths. The history
	// panel labels each (www triggeredByLabel).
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

	// UnresolvedParticipants is a transient advisory set only on the
	// StartProcessChangeover response: participant nodes whose core_node_name
	// resolves to no process_nodes row, almost always press-index extension
	// positions. A node with no row cannot be gated, rendered or released, so
	// naming it is the point: a config gap the engineer fixes on the
	// process-nodes page. Advisory only, the changeover still starts: a guard
	// the floor cannot work around tends to be disabled rather than fixed.
	UnresolvedParticipants []string `json:"unresolved_participants,omitempty"`
}

// CancellingAt reports whether c is being cancelled and changes the position
// task is its task at (any situation but unchanged): the one reading of "no
// RELEASE here until the cancel ends" for the release doors and the tile
// (release.ActFacts.Cancelling). False with no changeover, or no task.
// PIN: TestChangeoverCancel_NoReleaseAtAPositionItChanges
func (c *Changeover) CancellingAt(task *NodeTask) bool {
	return c != nil && c.State == ChangeoverCancelling && task != nil &&
		task.Situation != string(SituationUnchanged)
}

// TriggeredStartRefused is the TriggeredBy of a START taken back because Core
// refused its act (store MarkStartRefused): nothing had been changed.
const TriggeredStartRefused = "start-refused"

// startRefusedFor is how long the stations show that a START was taken back.
const startRefusedFor = 10 * time.Minute

// startRefusedOpens opens the sentence a taken-back START keeps in its Notes
// (StartRefusedSentence), after anything the START was given.
const startRefusedOpens = "cannot start changeover — Core refused it ("

// StartRefusedSentence is what a START Core refused says, on the tap and in
// the row's Notes: sentence is Core's.
func StartRefusedSentence(sentence string) string {
	return startRefusedOpens + sentence + "); nothing was changed"
}

// StartRefused is the sentence c's stations show, in the notice line of the
// positions c would have changed, while it is news: c is a START taken back on
// Core's refusal less than startRefusedFor ago. "" for any other changeover,
// and for none.
// PIN: TestStartRefused_IsSaidForTenMinutes
func (c *Changeover) StartRefused(now time.Time) string {
	if c == nil || c.State != ChangeoverCancelled || c.TriggeredBy != TriggeredStartRefused || c.CompletedAt == nil ||
		now.Sub(*c.CompletedAt) >= startRefusedFor {
		return ""
	}
	if i := strings.LastIndex(c.Notes, startRefusedOpens); i >= 0 {
		return c.Notes[i:]
	}
	return ""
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
	// SkipNote is the task's one operator-facing sentence. On a finished leg:
	// why a linked order was skipped or cancelled, or the node abandoned or its
	// drop cleared (the tile's "Step skipped" row). On a task in error, held
	// for capacity or waiting: why, which the desktop Changeover row shows.
	// Empty when none was recorded. Planning the position clears it, a claim
	// (ClaimWaitingNodeTask) or a Retry (ReplanChangeoverNode).
	// PIN: TestChangeoverStart_APlannedPositionDropsWhyItWaited
	SkipNote  string    `json:"skip_note,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	// Joined fields
	NodeName string `json:"node_name"`
}

// IsNodeTaskStateTerminal is the function form of NodeTaskState.IsTerminal.
func IsNodeTaskStateTerminal(state NodeTaskState, situation string) bool {
	return state.IsTerminal(situation)
}

// Blocker is one reason a changeover cannot cut over yet, in a shape the HMI
// renders as a live panel. Reason is the full sentence the operator reads;
// NodeName and OrderID are the same fact in structured form, exactly one
// set, so the panel can link a blocker to its tile or order. Hard is
// display-only: the operator's CUTOVER has no bypass, and the door's force
// mode (engine CutoverForced, whose three callers are the admin's "Mark as
// running" to the open changeover's target or a third style, and auto's
// counted-part force) completes past every blocker, writing them to the
// row's notes. Every blocker is hard; no second code path should grow off it.
// PIN: TestForceDoor_ThreeCallers.
type Blocker struct {
	Reason   string `json:"reason"`
	NodeName string `json:"node_name,omitempty"`
	OrderID  int64  `json:"order_id,omitempty"`
	Hard     bool   `json:"hard"`
}

// BlockersToReasons projects blockers to the flat sentence list the
// click-time error path shows. Blocker.Reason is that sentence, so joining
// these is the toast; the structured fields are metadata for the panel, and
// a caller that needs other words composes its own rather than editing
// Reason, or the toast and the panel drift.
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
// cannot disagree on which nodes build orders. from is the outgoing style's
// claim on the node, to the incoming one's; nil is a style that does not use
// the node.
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
