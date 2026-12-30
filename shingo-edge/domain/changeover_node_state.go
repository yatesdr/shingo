package domain

import (
	"database/sql/driver"
	"slices"

	"shingo/protocol"
)

// NodeTaskState is the typed state for a changeover_node_task row. Wraps
// string so it serializes natively over JSON and SQL while gaining
// compile-time distinction from raw strings and other enum-shaped state
// types (Changeover.State, protocol.Status).
type NodeTaskState string

// Canonical node-task state constants. Names mirror the underlying
// string literals so a grep for the literal still finds the constant.
const (
	// Planner-emitted initial states.
	NodeTaskSwapRequired     NodeTaskState = "swap_required"
	NodeTaskStagingRequested NodeTaskState = "staging_requested"
	NodeTaskEmptyRequested   NodeTaskState = "empty_requested"

	// Intermediate / terminal-by-situation state.
	NodeTaskLineCleared NodeTaskState = "line_cleared" // terminal for drop, intermediate for swap/evacuate

	// Clean terminal states.
	NodeTaskReleased  NodeTaskState = "released"
	NodeTaskSwitched  NodeTaskState = "switched"
	NodeTaskUnchanged NodeTaskState = "unchanged" // nothing moves there: the styles agree, or what the new one wants already stands

	// Failure-disposition states.
	NodeTaskCancelled NodeTaskState = "cancelled"
	NodeTaskError     NodeTaskState = "error"

	// NodeTaskAbandoned marks a task one of whose orders was cancelled outside
	// a changeover CANCEL (Engine.handleOrphanedTaskOrderCompleted). TERMINAL:
	// the changeover completes without this node's new material, same semantic
	// family as a Core-skipped supply leg advancing to released. skip_note
	// carries the cancel's reason.
	NodeTaskAbandoned NodeTaskState = "abandoned"

	// NodeTaskCapacityBlocked marks a drop task whose source-side fleet
	// dispatch failed because the destination (storage) is full —
	// distinct from NodeTaskLineCleared (no bin to remove, evac done)
	// and NodeTaskError (needs operator intervention). Renders amber on
	// the HMI: the system is waiting for space to open up, not broken.
	// The fulfillment scanner replays these when capacity opens via
	// CheckDropoffCapacity on the corresponding Core-side queued order.
	NodeTaskCapacityBlocked NodeTaskState = "capacity_blocked"

	// NodeTaskWaiting marks a position a changeover changes that waits while
	// an order of the style leaving still works its cell: inserted at CONFIRM,
	// or put back here by a cutover that finds parts in a side the changeover
	// left out (Engine.swapFilledSides), and planned by the planner Retry runs
	// once none does (Engine.planClearPositions, from the changeover's one
	// point). NOT terminal, so the cutover waits for it.
	NodeTaskWaiting NodeTaskState = "waiting"
)

// nodeTaskMoves is the transition table: from each state, the states a write
// may move a task to; writing a task's own state again is always allowed.
// Nothing leaves cancelled (a late completion must not revive a CANCEL's task).
// A task is inserted waiting; only unchanged goes back there, a side left out on
// an empty the line has filled since. The one caller that plans a waiting task
// claims it (processes.ClaimWaitingNodeTask), to swap_required or, where the
// plan moves nothing, to unchanged; else it leaves as a planned one would, but
// not to released, with no leg to release. A finished task else leaves only for
// Switch or CANCEL; a released one also for its other leg's end and, by that
// door only, for the RELEASE put-back (UpdateChangeoverNodeTaskState).
// PIN: TestNodeTaskMoves_TheTable, TestUpdateChangeoverNodeTaskState_RefusesAMoveTheTableDoesNotHold
var nodeTaskMoves = func() map[NodeTaskState][]NodeTaskState {
	working := []NodeTaskState{NodeTaskStagingRequested, NodeTaskEmptyRequested, NodeTaskLineCleared,
		NodeTaskReleased, NodeTaskSwitched, NodeTaskError, NodeTaskAbandoned,
		NodeTaskCapacityBlocked, NodeTaskCancelled}
	unplanned := slices.DeleteFunc(slices.Clone(working), func(s NodeTaskState) bool { return s == NodeTaskReleased })
	return map[NodeTaskState][]NodeTaskState{
		NodeTaskSwapRequired:     working,
		NodeTaskWaiting:          append(unplanned, NodeTaskSwapRequired, NodeTaskUnchanged),
		NodeTaskStagingRequested: working,
		NodeTaskEmptyRequested:   working,
		NodeTaskLineCleared:      working,
		NodeTaskError:            working,
		NodeTaskCapacityBlocked:  working,
		NodeTaskReleased:         {NodeTaskSwitched, NodeTaskError, NodeTaskAbandoned, NodeTaskCancelled},
		NodeTaskSwitched:         {NodeTaskCancelled},
		NodeTaskAbandoned:        {NodeTaskSwitched, NodeTaskCancelled},
		NodeTaskUnchanged:        {NodeTaskWaiting, NodeTaskSwitched, NodeTaskCancelled},
		NodeTaskCancelled:        nil,
	}
}()

// CanMoveTo reports whether a task in s may be written next (nodeTaskMoves).
func (s NodeTaskState) CanMoveTo(next NodeTaskState) bool {
	return s == next || slices.Contains(nodeTaskMoves[s], next)
}

// NodeTaskStatesBefore is every state a task may be in for a write of next to
// move it (next itself included): the guarded write's condition.
func NodeTaskStatesBefore(next NodeTaskState) []NodeTaskState {
	out := []NodeTaskState{next}
	for from, to := range nodeTaskMoves {
		if from != next && slices.Contains(to, next) {
			out = append(out, from)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// CanPutBackTo reports whether a released task may be put back to prior: the
// one move out of released the table does not hold, made only by the RELEASE
// put-back (Core refusing or handing back a RELEASE returns the position to
// the state it had before the tap), guarded on the task still released. A
// prior is a state a task can be released from.
// PIN: TestNodeTaskMoves_ThePutBack
func (s NodeTaskState) CanPutBackTo(prior NodeTaskState) bool {
	return s == NodeTaskReleased && prior != NodeTaskReleased && prior.CanMoveTo(NodeTaskReleased)
}

// String satisfies fmt.Stringer.
func (s NodeTaskState) String() string { return string(s) }

// Scan implements sql.Scanner for reading from a database column.
// Accepts string or []byte; NULL becomes the empty NodeTaskState.
// Does NOT validate the value against known constants — historical rows
// from retired states must still load. Same approach as protocol.Status.
func (s *NodeTaskState) Scan(v any) error {
	return protocol.ScanEnumNamed(s, v, "domain.NodeTaskState.Scan")
}

// Value implements driver.Valuer for writing to a database column.
func (s NodeTaskState) Value() (driver.Value, error) {
	return protocol.ValueEnum(s)
}

// IsTerminal reports whether the state is a clean completion: the task
// finished its work, and the changeover can advance once every sibling has.
// It excludes NodeTaskError (an operator retries) and NodeTaskCancelled (set
// only by CANCEL's writes, engine cancelChangeoverWrites, which cancel the
// changeover row, so the completion gate never meets one). NodeTaskLineCleared and
// NodeTaskCapacityBlocked are terminal for a drop only: a swap or evacuate
// still waits on its partner leg. The one answer for the completion gate,
// the auto-completion path, the operator-entry guard, the per-station rollup
// and the dashboard's "all nodes complete".
func (s NodeTaskState) IsTerminal(situation string) bool {
	switch s {
	case NodeTaskSwitched, NodeTaskUnchanged, NodeTaskReleased, NodeTaskAbandoned:
		return true
	case NodeTaskLineCleared:
		return situation == "drop"
	case NodeTaskCapacityBlocked:
		// A drop has done its source-side work; its Core order stays queued
		// until Core's dispatch.CheckDropoffCapacity passes.
		return situation == "drop"
	}
	return false
}
