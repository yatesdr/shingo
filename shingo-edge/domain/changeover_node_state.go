package domain

import (
	"database/sql/driver"

	"shingo/protocol"
)

// NodeTaskState is the typed state for a changeover_node_task row. Wraps
// string so it serializes natively over JSON and SQL while gaining
// compile-time distinction from raw strings and other enum-shaped state
// types (Changeover.State, StationTask.State, protocol.Status).
type NodeTaskState string

// Canonical node-task state constants. Names mirror the underlying
// string literals so a grep for the literal still finds the constant.
const (
	// Planner-emitted initial states.
	NodeTaskSwapRequired     NodeTaskState = "swap_required"
	NodeTaskStagingRequested NodeTaskState = "staging_requested"
	NodeTaskEmptyRequested   NodeTaskState = "empty_requested"
	NodeTaskReleaseRequested NodeTaskState = "release_requested"

	// Intermediate / terminal-by-situation states.
	NodeTaskStaged      NodeTaskState = "staged"
	NodeTaskLineCleared NodeTaskState = "line_cleared" // terminal for drop, intermediate for swap/evacuate

	// Clean terminal states.
	NodeTaskReleased  NodeTaskState = "released"
	NodeTaskSwitched  NodeTaskState = "switched"
	NodeTaskUnchanged NodeTaskState = "unchanged"

	// Terminal state no Go code writes; the IsTerminal predicate, the
	// station's render and the node-actions template read it, and it stays
	// so a stored row with it still loads.
	NodeTaskVerified NodeTaskState = "verified"

	// Failure-disposition states.
	NodeTaskCancelled NodeTaskState = "cancelled"
	NodeTaskError     NodeTaskState = "error"

	// NodeTaskAwaitingMaterial marks a swap/evacuate task whose SUPPLY order
	// is parked on Core with queue code waiting_for_material — the material
	// pool at the order's own node (its anchor) is dry, so Core queued the
	// order instead of failing it terminal. Written by
	// the orders manager when the queue-reason push lands; exits through the
	// normal staged-delivery writer when material arrives, or through operator
	// abandon (AbandonChangeoverSupply). NON-terminal with NO carve-out: an
	// awaiting task blocks changeover completion until one of those happens.
	NodeTaskAwaitingMaterial NodeTaskState = "awaiting_material"

	// NodeTaskAbandoned marks a task whose supply half the operator gave up
	// on — plain abandon (both halves cancelled) or accepted half-swap (evac
	// kept, supply cancelled; Core sees cancel reason accept_half_swap and
	// leaves the partner alone). TERMINAL: the changeover completes without
	// this node's new material, same semantic family as a Core-skipped supply
	// leg advancing to released. skip_note carries the operator-facing story.
	NodeTaskAbandoned NodeTaskState = "abandoned"

	// NodeTaskCapacityBlocked marks a drop task whose source-side fleet
	// dispatch failed because the destination (storage) is full —
	// distinct from NodeTaskLineCleared (no bin to remove, evac done)
	// and NodeTaskError (needs operator intervention). Renders amber on
	// the HMI: the system is waiting for space to open up, not broken.
	// The fulfillment scanner replays these when capacity opens via
	// CheckDropoffCapacity on the corresponding Core-side queued order.
	NodeTaskCapacityBlocked NodeTaskState = "capacity_blocked"
)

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
// only by cancelProcessChangeoverInternal, which cancels the changeover row,
// so the completion gate never meets one). NodeTaskLineCleared and
// NodeTaskCapacityBlocked are terminal for a drop only: a swap or evacuate
// still waits on its partner leg. The one answer for the completion gate,
// the auto-completion path, the operator-entry guard, the per-station rollup
// and the dashboard's "all nodes complete".
func (s NodeTaskState) IsTerminal(situation string) bool {
	switch s {
	case NodeTaskSwitched, NodeTaskVerified, NodeTaskUnchanged, NodeTaskReleased, NodeTaskAbandoned:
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
