package store

import (
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/domain"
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
