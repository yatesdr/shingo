package plc

import (
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/internal/testdb"
	"shingoedge/store"
	"shingoedge/store/counters"
)

// tickRig drives the real poll path — pollCounters over a production counter
// stored in SQLite, with the PLC value served from the WarLink cache — so the
// poll's pins exercise the counted read and the counter's write the way a plant
// does, not a helper called beside them.
type tickRig struct {
	t    *testing.T
	db   *store.DB
	mgr  *Manager
	proc int64
	sty  int64

	// cfg is the rig's own config, kept for the values the manager took by
	// value at construction (the station id, the poll cadence). The manager
	// holds no pointer to it.
	cfg *config.Config
}

const (
	rigPLC = "logix"
	rigTag = "Cell_A_Count"
)

func newTickRig(t *testing.T) *tickRig {
	t.Helper()
	return newTickRigEmitting(t, &mockEmitter{})
}

// newTickRigEmitting is newTickRig with the manager's event sink supplied, for
// the pins that read what the poll emits as well as what it ships.
func newTickRigEmitting(t *testing.T, em EventEmitter) *tickRig {
	t.Helper()
	return newTickRigAt(t, em, 0)
}

// newTickRigAt is newTickRigEmitting with the counter loop's cadence chosen
// before the manager is built: the manager takes it by value, so a test that
// wants a faster loop must say so here, not write through a config afterwards.
//
// The counter has been read once, at 0: a pin about how it moves starts from
// one that is counting, not from first wiring, whose read seeds and charges
// nothing (TestCounterSeed_*, newUnreadTickRig).
func newTickRigAt(t *testing.T, em EventEmitter, pollRate time.Duration) *tickRig {
	t.Helper()
	r := newUnreadTickRig(t, em, pollRate)
	r.pass(0)
	return r
}

// newUnreadTickRig is the rig with its production counter as first wiring
// leaves it: created, never read (last_poll_at NULL, last_count 0).
func newUnreadTickRig(t *testing.T, em EventEmitter, pollRate time.Duration) *tickRig {
	t.Helper()
	db := testdb.Open(t)
	cfg := config.Defaults()
	cfg.StationUID = "stn-test"
	// A small threshold so a jump is cheap to produce.
	cfg.Counter.JumpThreshold = 100
	if pollRate > 0 {
		cfg.PollRate = pollRate
	}
	mgr := newTestManager(db, cfg, em, nil)

	proc, err := db.CreateProcess("PROC-A", "", rigPLC, rigTag, true)
	testutil.MustNoErr(t, err, "create process")
	sty, err := db.CreateStyle("STYLE-A", "", proc)
	testutil.MustNoErr(t, err, "create style")
	testutil.MustNoErr(t, db.SetActiveStyle(proc, &sty), "the running style")
	mgr.plcs[rigPLC] = &ManagedPLC{Name: rigPLC, Status: "Connected", Values: map[string]TagValue{}}
	return &tickRig{t: t, db: db, mgr: mgr, proc: proc, sty: sty, cfg: cfg}
}

// setCount puts a counter value into the WarLink cache.
func (r *tickRig) setCount(v int64) {
	mp := r.mgr.plcs[rigPLC]
	mp.mu.Lock()
	mp.Values[rigTag] = TagValue{Name: rigTag, TypeStr: "DINT", Value: v}
	mp.mu.Unlock()
}

// pass runs one poll pass with the counter at v.
func (r *tickRig) pass(v int64) {
	r.setCount(v)
	r.mgr.pollCounters()
}

// made returns the process's production counter as the poll pass reads it.
func (r *tickRig) made() counters.LineCounter {
	r.t.Helper()
	list, err := r.db.ListPolledLineCounters()
	testutil.MustNoErr(r.t, err, "list the counters")
	for _, c := range list {
		if c.ProcessID == r.proc && c.Point != 0 {
			return c
		}
	}
	r.t.Fatalf("process %d's production counter is not polled", r.proc)
	return counters.LineCounter{}
}
