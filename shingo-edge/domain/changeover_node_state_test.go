package domain

import (
	"slices"
	"testing"
)

// changeover_node_state_test.go — the abandoned state against the
// completion-gate predicate (it opens the gate for every situation a task can
// carry), and the transition table.

func TestNodeTaskState_AbandonedIsAlwaysTerminal(t *testing.T) {
	t.Parallel()
	for _, situation := range []string{"swap", "evacuate", "drop", "add"} {
		if !NodeTaskAbandoned.IsTerminal(situation) {
			t.Errorf("abandoned NOT terminal for %q — an operator-settled task must let the changeover complete", situation)
		}
	}
}

// TestNodeTaskMoves_TheTable pins the transition table's invariants: nothing
// leaves cancelled; nothing moves into unchanged or waiting, and only waiting
// back into swap_required; every state
// can be cancelled (a changeover's CANCEL ends every task); and
// NodeTaskStatesBefore answers exactly the states CanMoveTo admits.
func TestNodeTaskMoves_TheTable(t *testing.T) {
	t.Parallel()
	all := make([]NodeTaskState, 0, len(nodeTaskMoves))
	for s := range nodeTaskMoves {
		all = append(all, s)
	}
	for _, from := range all {
		for _, to := range all {
			if from == to {
				continue
			}
			if from == NodeTaskCancelled && from.CanMoveTo(to) {
				t.Errorf("cancelled may move to %s: a late completion would revive a cancelled task", to)
			}
			switch to {
			case NodeTaskUnchanged, NodeTaskWaiting:
				if from.CanMoveTo(to) {
					t.Errorf("%s may move to %s, which only an insert writes", from, to)
				}
			case NodeTaskSwapRequired:
				if from != NodeTaskWaiting && from.CanMoveTo(to) {
					t.Errorf("%s may move back to swap_required, which only a waiting task does", from)
				}
			case NodeTaskReleased:
				if from == NodeTaskWaiting && from.CanMoveTo(to) {
					t.Errorf("%s may move to released: it has no leg, and the cutover would go without the position", from)
				}
			}
		}
		if !from.CanMoveTo(NodeTaskCancelled) {
			t.Errorf("%s may not be cancelled: a changeover's CANCEL would leave it live", from)
		}
	}
	for _, to := range all {
		before := NodeTaskStatesBefore(to)
		for _, from := range all {
			if from.CanMoveTo(to) != slices.Contains(before, from) {
				t.Errorf("NodeTaskStatesBefore(%s) = %v disagrees with %s.CanMoveTo", to, before, from)
			}
		}
	}
}

// TestNodeTaskMoves_ThePutBack: a released task is put back only to a state it
// could have been released from, never to released itself or a finished
// state; and the table's own writes still never leave released for one.
func TestNodeTaskMoves_ThePutBack(t *testing.T) {
	t.Parallel()
	for _, prior := range []NodeTaskState{NodeTaskLineCleared, NodeTaskStagingRequested} {
		if !NodeTaskReleased.CanPutBackTo(prior) {
			t.Errorf("a released task may not be put back to %s", prior)
		}
		if NodeTaskReleased.CanMoveTo(prior) {
			t.Errorf("the table moves released to %s: the put-back is that door's alone", prior)
		}
	}
	for _, prior := range []NodeTaskState{NodeTaskReleased, NodeTaskSwitched, NodeTaskCancelled, NodeTaskUnchanged,
		NodeTaskAbandoned, NodeTaskWaiting} {
		if NodeTaskReleased.CanPutBackTo(prior) {
			t.Errorf("a released task may be put back to %s", prior)
		}
	}
	if NodeTaskStagingRequested.CanPutBackTo(NodeTaskLineCleared) {
		t.Error("a task not released may be put back")
	}
}
