package service

import (
	"fmt"
	"path/filepath"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/store"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// The tests in this file count one SetNodes save's statements by how many
// names it adds (store.OpenCounting): every statement is one the boards' next
// poll waits behind on the Edge's one connection. The cross-process check
// reads every live process node once per save, and only when the save adds a
// name. The numbers are the measurement; a change that moves one moves it in
// the same commit, with the formula beside it.

// countingSetNodesFixture is crossProcessFixture on a counting store: two
// processes, a live position FGN_001 on the second, one station on the first.
func countingSetNodesFixture(t *testing.T) (*StationService, int64, *store.QueryCounter) {
	t.Helper()
	db, counter, err := store.OpenCounting(filepath.Join(t.TempDir(), "setnodes-count.db"))
	testutil.MustNoErr(t, err, "open counting store")
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close db: %v", err)
		}
	})
	pidA, err := db.CreateProcess("Press A", "", "", "", false)
	testutil.MustNoErr(t, err, "CreateProcess A")
	pidB, err := db.CreateProcess("Press B", "", "", "", false)
	testutil.MustNoErr(t, err, "CreateProcess B")
	if _, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: pidB, CoreNodeName: "FGN_001", Code: "B-POS", Name: "FGN_001",
		Sequence: 1, Enabled: true,
	}); err != nil {
		t.Fatalf("CreateProcessNode on B: %v", err)
	}
	id, err := db.CreateOperatorStation(stations.Input{ProcessID: pidA, Name: "Loader 1"})
	testutil.MustNoErr(t, err, "CreateOperatorStation")
	return NewStationService(db), id, counter
}

// numberedNodeNames returns n distinct names, PREFIX_001 onward.
func numberedNodeNames(prefix string, n int) []string {
	out := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		out = append(out, fmt.Sprintf("%s_%03d", prefix, i))
	}
	return out
}

// setNodesBudget is one save size and the statements it costs.
type setNodesBudget struct {
	names, total, reads int64
}

// TestSetNodes_StatementsPerSaveAddingNames pins a save that adds N names no
// process holds.
//
// total = 5 + 6N, reads = 4 + 4N (each new seat's seat-created row is one
// statement, an INSERT read as a read). The flat 4 reads include the one read of
// every live process node for the cross-process check; the flat write is the
// routing-row DELETE for the names new to the process, one whatever N is.
func TestSetNodes_StatementsPerSaveAddingNames(t *testing.T) {
	t.Parallel()
	for _, size := range []setNodesBudget{
		{names: 1, total: 11, reads: 8},
		{names: 3, total: 23, reads: 16},
		{names: 5, total: 35, reads: 24},
	} {
		svc, id, counter := countingSetNodesFixture(t)
		counter.Reset()
		if err := setNodesErr(svc, id, numberedNodeNames("NEW", int(size.names))); err != nil {
			t.Fatalf("%d new names: SetNodes: %v", size.names, err)
		}
		if got := counter.Count(); got != size.total {
			t.Errorf("%d new names: %d statements, pinned at %d (5 + 6N)", size.names, got, size.total)
		}
		if got := counter.Reads(); got != size.reads {
			t.Errorf("%d new names: %d reads, pinned at %d (4 + 4N)", size.names, got, size.reads)
		}
	}
}

// TestSetNodes_StatementsPerResaveAddingNoNames pins a re-save of the
// station's own list: no new name, so the cross-process check reads nothing.
//
// total = 3 + 2N, reads = 3 + N — the same as before the check existed.
func TestSetNodes_StatementsPerResaveAddingNoNames(t *testing.T) {
	t.Parallel()
	for _, size := range []setNodesBudget{
		{names: 1, total: 5, reads: 4},
		{names: 3, total: 9, reads: 6},
		{names: 5, total: 13, reads: 8},
	} {
		svc, id, counter := countingSetNodesFixture(t)
		list := numberedNodeNames("OWN", int(size.names))
		if err := setNodesErr(svc, id, list); err != nil {
			t.Fatalf("seed %d names: %v", size.names, err)
		}
		counter.Reset()
		if err := setNodesErr(svc, id, list); err != nil {
			t.Fatalf("re-save of %d: SetNodes: %v", size.names, err)
		}
		if got := counter.Count(); got != size.total {
			t.Errorf("re-save of %d: %d statements, pinned at %d (3 + 2N)", size.names, got, size.total)
		}
		if got := counter.Reads(); got != size.reads {
			t.Errorf("re-save of %d: %d reads, pinned at %d (3 + N)", size.names, got, size.reads)
		}
	}
}
