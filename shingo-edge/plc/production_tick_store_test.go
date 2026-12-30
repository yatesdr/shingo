package plc

import (
	"path/filepath"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/store"
)

// TestProductionTick_NoOutboxRow: the heartbeat feed no longer rides the
// outbox: a tick writes no production.ticks outbox row. Spelled as the wire
// string: protocol declares the subject no longer.
func TestProductionTick_NoOutboxRow(t *testing.T) {
	t.Parallel()
	r := newTickRig(t)
	r.pass(1)
	r.pass(2)
	msgs, err := r.db.ListPendingOutbox(100)
	testutil.MustNoErr(t, err, "list outbox")
	for _, m := range msgs {
		if m.MsgType == "production.ticks" {
			t.Errorf("outbox row %d carries %s — the tick feed must not write the outbox", m.ID, m.MsgType)
		}
	}
}

// TestProductionTick_PollPassStatementBudget pins the Pi cost of a poll pass,
// counted at the driver seam: the counters' one list, of both kinds, and the
// UPDATE of the counter that ticked. The poll writes no row per tick of its own
// (the mock emitter's count writes no reading row).
func TestProductionTick_PollPassStatementBudget(t *testing.T) {
	t.Parallel()
	db, qc, err := store.OpenCounting(filepath.Join(t.TempDir(), "count.db"))
	testutil.MustNoErr(t, err, "open counting")
	t.Cleanup(func() { db.Close() })
	cfg := config.Defaults()
	cfg.StationUID = "stn-test"
	mgr := newTestManager(db, cfg, &mockEmitter{}, nil)
	proc, err := db.CreateProcess("PROC-A", "", rigPLC, rigTag, true)
	testutil.MustNoErr(t, err, "")
	sty, err := db.CreateStyle("STYLE-A", "", proc)
	testutil.MustNoErr(t, err, "")
	testutil.MustNoErr(t, db.SetActiveStyle(proc, &sty), "")
	mgr.plcs[rigPLC] = &ManagedPLC{Name: rigPLC, Status: "Connected", Values: map[string]TagValue{}}
	r := &tickRig{t: t, db: db, mgr: mgr}

	r.pass(1)
	qc.Reset()
	r.pass(2)
	if got := qc.Count(); got != 2 {
		t.Errorf("poll pass with one tick = %d statements, want 2 (the list and the counter's UPDATE)", got)
	}
	qc.Reset()
	r.pass(2)
	if got := qc.Count(); got != 1 {
		t.Errorf("poll pass with no change = %d statements, want 1 (the list)", got)
	}
}
