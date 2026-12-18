package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// TestUpdateChangeoverState_AnEndedRowStaysEnded pins the completed_at guard
// of processes.UpdateChangeoverStateWithTrigger for a non-terminal write: a
// write of active to a changeover that has ended writes nothing, so nothing
// holding its id revives it. A demand episode is keyed by the changeover's id,
// and a revived changeover would reopen a demand that already ended.
func TestUpdateChangeoverState_AnEndedRowStaysEnded(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, err := db.CreateProcess("CO-ENDED", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	sid, err := db.CreateStyle("CO-ENDED-S", "", pid)
	testutil.MustNoErr(t, err, "create style")
	id, err := db.InsertCompletedChangeover(pid, nil, sid, "test", "", "")
	testutil.MustNoErr(t, err, "insert completed changeover")

	testutil.MustNoErr(t, db.UpdateProcessChangeoverState(id, domain.ChangeoverActive), "write active")

	co, err := db.GetProcessChangeoverByID(id)
	if err != nil || co == nil {
		t.Fatalf("read changeover: %v %v", co, err)
	}
	if co.State != domain.ChangeoverCompleted || co.CompletedAt == nil {
		t.Errorf("state = %q, completed_at = %v; want completed with its completed_at: a write to an ended "+
			"changeover must write nothing, or the demand episode it keys reopens", co.State, co.CompletedAt)
	}
}

// TestUpdateChangeoverNodeTaskState_RefusesAMoveTheTableDoesNotHold: the node
// task write is guarded by the transition table in its own condition. A
// cancelled task stays cancelled when a late completion writes released, and
// the refusal names the state it is in; a live task takes the planner's next
// state; writing a task's own state again is not a refusal.
func TestUpdateChangeoverNodeTaskState_RefusesAMoveTheTableDoesNotHold(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, err := db.CreateProcess("CO-MOVES", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	sid, err := db.CreateStyle("CO-MOVES-S", "", pid)
	testutil.MustNoErr(t, err, "create style")
	res, err := db.Exec(`INSERT INTO process_changeovers (process_id, to_style_id, state) VALUES (?, ?, 'active')`, pid, sid)
	testutil.MustNoErr(t, err, "insert changeover")
	coID, err := res.LastInsertId()
	testutil.MustNoErr(t, err, "changeover id")
	task := func(node string, state domain.NodeTaskState) int64 {
		nodeID, err := db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: node, Name: node})
		testutil.MustNoErr(t, err, "create node")
		res, err := db.Exec(`INSERT INTO changeover_node_tasks (process_changeover_id, process_node_id, situation, state)
			VALUES (?, ?, 'swap', ?)`, coID, nodeID, state)
		testutil.MustNoErr(t, err, "insert node task")
		id, err := res.LastInsertId()
		testutil.MustNoErr(t, err, "node task id")
		return id
	}
	stateOf := func(id int64) domain.NodeTaskState {
		var s domain.NodeTaskState
		testutil.MustNoErr(t, db.QueryRow(`SELECT state FROM changeover_node_tasks WHERE id=?`, id).Scan(&s), "read state")
		return s
	}

	cancelled := task("PLN_01", domain.NodeTaskCancelled)
	err = db.UpdateChangeoverNodeTaskState(cancelled, domain.NodeTaskReleased)
	if !errors.Is(err, processes.ErrNodeTaskMove) || !strings.Contains(err.Error(), "is cancelled") {
		t.Errorf("released over a cancelled task: err = %v, want ErrNodeTaskMove naming cancelled", err)
	}
	if got := stateOf(cancelled); got != domain.NodeTaskCancelled {
		t.Errorf("a cancelled task reads %s after a late released, want cancelled", got)
	}

	live := task("PLN_02", domain.NodeTaskSwapRequired)
	testutil.MustNoErr(t, db.UpdateChangeoverNodeTaskState(live, domain.NodeTaskStagingRequested), "plan the task")
	testutil.MustNoErr(t, db.UpdateChangeoverNodeTaskState(live, domain.NodeTaskStagingRequested), "write it again")
	if got := stateOf(live); got != domain.NodeTaskStagingRequested {
		t.Errorf("a planned task reads %s, want staging_requested", got)
	}
	if err := db.UpdateChangeoverNodeTaskState(live, domain.NodeTaskUnchanged); !errors.Is(err, processes.ErrNodeTaskMove) {
		t.Errorf("unchanged written over a live task: err = %v, want ErrNodeTaskMove (unchanged is only inserted)", err)
	}

	// The RELEASE put-back moves released only to a state the table releases
	// from (CanPutBackTo); any other was is refused and writes nothing.
	released := task("PLN_03", domain.NodeTaskReleased)
	if err := db.PutBackReleasedNodeTask(released, 0, domain.NodeTaskSwitched); !errors.Is(err, processes.ErrNodeTaskMove) {
		t.Errorf("put back to switched: err = %v, want ErrNodeTaskMove", err)
	}
	if got := stateOf(released); got != domain.NodeTaskReleased {
		t.Errorf("a refused put-back left the task %s, want released", got)
	}
	testutil.MustNoErr(t, db.PutBackReleasedNodeTask(released, 0, domain.NodeTaskStagingRequested), "put back")
	if got := stateOf(released); got != domain.NodeTaskStagingRequested {
		t.Errorf("a put-back to staging_requested reads %s", got)
	}
}

// TestNodeTaskState_OneWriterAfterTheInsert: every statement in the Edge's
// non-test code that writes a node task's state after its insert is in
// store/processes/changeovers.go and guards on the state it moves from: the
// guarded write (processes.UpdateChangeoverNodeTaskState), and the RELEASE
// put-back, guarded on released (domain.NodeTaskState.CanPutBackTo). No
// writer goes around the transition table.
func TestNodeTaskState_OneWriterAfterTheInsert(t *testing.T) {
	t.Parallel()
	root := moduleRoot(t)
	var writers []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, q := range rawStringLiterals(string(src)) {
			flat := oneLine(q.text)
			if strings.Contains(flat, "UPDATE changeover_node_tasks") && strings.Contains(flat, " state=") {
				rel, err := filepath.Rel(root, path)
				testutil.MustNoErr(t, err, "the writer's path")
				writers = append(writers, filepath.ToSlash(rel)+":"+lineOf(string(src), q.start)+"  "+flat)
			}
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk the module")
	if len(writers) == 0 {
		t.Fatal("no statement writes a node task's state: the census found nothing to check")
	}
	for _, w := range writers {
		if !strings.HasPrefix(w, "store/processes/changeovers.go:") || !strings.Contains(w, "AND state") {
			t.Errorf("%s writes a node task's state unguarded or outside store/processes/changeovers.go: "+
				"route it through UpdateChangeoverNodeTaskState", w)
		}
	}
}
