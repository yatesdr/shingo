package domain

import (
	"slices"
	"testing"
	"time"
)

// changeover_node_state_test.go — the abandoned state against the
// completion-gate predicate (it opens the gate for every situation a task can
// carry), the transition table, and what a START Core refused says.

func TestNodeTaskState_AbandonedIsAlwaysTerminal(t *testing.T) {
	t.Parallel()
	for _, situation := range []string{"swap", "evacuate", "drop", "add"} {
		if !NodeTaskAbandoned.IsTerminal(situation) {
			t.Errorf("abandoned NOT terminal for %q — an operator-settled task must let the changeover complete", situation)
		}
	}
}

// TestNodeTaskMoves_TheTable pins the transition table's invariants: nothing
// leaves cancelled; only unchanged moves into waiting, and only waiting into
// unchanged or back into swap_required; every state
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
			case NodeTaskWaiting:
				if from.CanMoveTo(to) != (from == NodeTaskUnchanged) {
					t.Errorf("%s may move to %s: %v; past the insert, only a side left out goes back there", from, to, from.CanMoveTo(to))
				}
			case NodeTaskSwapRequired, NodeTaskUnchanged:
				if from.CanMoveTo(to) != (from == NodeTaskWaiting) {
					t.Errorf("%s may move to %s: %v; only a waiting task's claim writes it", from, to, from.CanMoveTo(to))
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

// TestStartRefused_IsSaidForTenMinutes: a changeover cancelled because Core
// refused its START says so, in the sentence START answers with and without
// what the START's own note was, for ten minutes; any other changeover, and
// none, says nothing.
func TestStartRefused_IsSaidForTenMinutes(t *testing.T) {
	t.Parallel()
	ended := time.Date(2026, 1, 5, 8, 0, 0, 0, time.UTC)
	said := StartRefusedSentence("Core is busy")
	if want := "cannot start changeover — Core refused it (Core is busy); nothing was changed"; said != want {
		t.Fatalf("the sentence is %q, want %q", said, want)
	}
	refused := Changeover{State: ChangeoverCancelled, TriggeredBy: TriggeredStartRefused, Notes: said, CompletedAt: &ended}
	for _, c := range []struct {
		name   string
		change func(*Changeover)
		after  time.Duration
		want   string
	}{
		{"just refused", func(*Changeover) {}, 0, said},
		{"nine minutes on", func(*Changeover) {}, 9*time.Minute + 59*time.Second, said},
		{"ten minutes on", func(*Changeover) {}, 10 * time.Minute, ""},
		{"started with a note", func(c *Changeover) { c.Notes = "second shift; " + said }, time.Minute, said},
		{"being taken back", func(c *Changeover) { c.State, c.CompletedAt = ChangeoverCancelling, nil }, 0, ""},
		{"a person's cancel", func(c *Changeover) { c.TriggeredBy = "" }, time.Minute, ""},
	} {
		co := refused
		c.change(&co)
		if got := co.StartRefused(ended.Add(c.after)); got != c.want {
			t.Errorf("%s: says %q, want %q", c.name, got, c.want)
		}
	}
	if got := (*Changeover)(nil).StartRefused(ended); got != "" {
		t.Errorf("no changeover says %q, want nothing", got)
	}
}
