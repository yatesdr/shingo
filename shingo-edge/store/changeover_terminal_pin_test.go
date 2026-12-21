package store

import (
	"database/sql"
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

// TestClaimWaitingNodeTask_OnceAndOnlyWhileItsChangeoverIsActive: the claim
// of a waiting position moves it to swap_required once, for one caller: a
// second claim writes nothing, nor does a claim of a task that is not waiting,
// or of a waiting task whose changeover is no longer active (a CANCEL marked
// it first).
func TestClaimWaitingNodeTask_OnceAndOnlyWhileItsChangeoverIsActive(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, err := db.CreateProcess("CO-CLAIM", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	sid, err := db.CreateStyle("CO-CLAIM-S", "", pid)
	testutil.MustNoErr(t, err, "create style")
	task := func(node, coState string, state domain.NodeTaskState) int64 {
		res, err := db.Exec(`INSERT INTO process_changeovers (process_id, to_style_id, state) VALUES (?, ?, ?)`,
			pid, sid, coState)
		testutil.MustNoErr(t, err, "insert changeover")
		coID, err := res.LastInsertId()
		testutil.MustNoErr(t, err, "changeover id")
		nodeID, err := db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: node, Name: node})
		testutil.MustNoErr(t, err, "create node")
		res, err = db.Exec(`INSERT INTO changeover_node_tasks (process_changeover_id, process_node_id, situation, state)
			VALUES (?, ?, 'swap', ?)`, coID, nodeID, state)
		testutil.MustNoErr(t, err, "insert node task")
		id, err := res.LastInsertId()
		testutil.MustNoErr(t, err, "node task id")
		return id
	}
	claim := func(id int64) bool {
		t.Helper()
		ok, err := db.ClaimWaitingNodeTask(id)
		testutil.MustNoErr(t, err, "claim")
		return ok
	}
	stateOf := func(id int64) domain.NodeTaskState {
		var s domain.NodeTaskState
		testutil.MustNoErr(t, db.QueryRow(`SELECT state FROM changeover_node_tasks WHERE id=?`, id).Scan(&s), "read state")
		return s
	}

	waiting := task("CLM_01", "active", domain.NodeTaskWaiting)
	if !claim(waiting) || stateOf(waiting) != domain.NodeTaskSwapRequired {
		t.Errorf("the first claim of a waiting task left it %s, want claimed to swap_required", stateOf(waiting))
	}
	if claim(waiting) {
		t.Error("a second claim of the same task wrote it again, want one claimer")
	}
	if planned := task("CLM_02", "active", domain.NodeTaskStagingRequested); claim(planned) ||
		stateOf(planned) != domain.NodeTaskStagingRequested {
		t.Errorf("a claim of a planned task moved it to %s, want it left staging_requested", stateOf(planned))
	}
	if cancelling := task("CLM_03", "cancelling", domain.NodeTaskWaiting); claim(cancelling) ||
		stateOf(cancelling) != domain.NodeTaskWaiting {
		t.Errorf("a claim under a changeover being cancelled moved its task to %s, want it left waiting",
			stateOf(cancelling))
	}
}

// TestChangeoverCancelling_MarkedFromActiveAndReopenedFromCancellingOnly pins
// the two guarded writes of a CANCEL's state: the mark moves an active
// changeover to cancelling once, and the reopen a cancelling one back to
// active once; neither writes a changeover in another state, so a refusal
// never reopens a cancel already finished. A cancelling changeover is still
// the process's open one.
func TestChangeoverCancelling_MarkedFromActiveAndReopenedFromCancellingOnly(t *testing.T) {
	t.Parallel()
	db := coverageDB(t)
	pid, err := db.CreateProcess("CO-CANCELLING", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	sid, err := db.CreateStyle("CO-CANCELLING-S", "", pid)
	testutil.MustNoErr(t, err, "create style")
	open := func(state string) int64 {
		res, err := db.Exec(`INSERT INTO process_changeovers (process_id, to_style_id, state) VALUES (?, ?, ?)`,
			pid, sid, state)
		testutil.MustNoErr(t, err, "insert changeover")
		id, err := res.LastInsertId()
		testutil.MustNoErr(t, err, "changeover id")
		return id
	}
	mark := func(id int64) bool {
		t.Helper()
		var marked bool
		testutil.MustNoErr(t, db.InTx(func(tx *sql.Tx) error {
			var err error
			marked, err = MarkChangeoverCancellingIn(tx, id)
			return err
		}), "mark")
		return marked
	}
	reopen := func(id int64) bool {
		t.Helper()
		ok, err := db.ReopenCancellingChangeover(id)
		testutil.MustNoErr(t, err, "reopen")
		return ok
	}
	stateOf := func(id int64) domain.ChangeoverState {
		var s domain.ChangeoverState
		testutil.MustNoErr(t, db.QueryRow(`SELECT state FROM process_changeovers WHERE id=?`, id).Scan(&s), "read state")
		return s
	}

	co := open("active")
	if !mark(co) || stateOf(co) != domain.ChangeoverCancelling {
		t.Errorf("the mark of an active changeover left it %s, want cancelling", stateOf(co))
	}
	if mark(co) {
		t.Error("a second mark wrote the changeover again, want one")
	}
	if got, err := db.GetActiveProcessChangeover(pid); err != nil || got.ID != co {
		t.Errorf("the process's open changeover is %+v (%v), want the cancelling one, %d", got, err, co)
	}
	if !reopen(co) || stateOf(co) != domain.ChangeoverActive {
		t.Errorf("the reopen of a cancelling changeover left it %s, want active", stateOf(co))
	}
	if reopen(co) {
		t.Error("a reopen of an active changeover wrote it, want nothing")
	}
	_, err = db.Exec(`UPDATE process_changeovers SET state='cancelled', completed_at=CURRENT_TIMESTAMP WHERE id=?`, co)
	testutil.MustNoErr(t, err, "end the changeover")
	if mark(co) || reopen(co) || stateOf(co) != domain.ChangeoverCancelled {
		t.Errorf("a cancelled changeover reads %s after a mark and a reopen, want cancelled still", stateOf(co))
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
