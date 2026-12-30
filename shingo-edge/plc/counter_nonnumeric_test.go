package plc

import (
	"bytes"
	"log"
	"strings"
	"sync"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/internal/testdb"
)

// readErrRecorder records the read errors the poll raises.
type readErrRecorder struct {
	deltaRecorder
	emu  sync.Mutex
	errs []string
}

func (r *readErrRecorder) EmitCounterReadError(_ int64, _, _, msg string) {
	r.emu.Lock()
	r.errs = append(r.errs, msg)
	r.emu.Unlock()
}

func (r *readErrRecorder) readErrors() []string {
	r.emu.Lock()
	defer r.emu.Unlock()
	return append([]string(nil), r.errs...)
}

// TestPoll_NonNumericReadIsRaisedNotCounted: a counter read that is not a
// number counts nothing and is raised as a read error, naming the value; a
// numeric read after it counts again.
//
// Scar: such a read once returned in silence.
func TestPoll_NonNumericReadIsRaisedNotCounted(t *testing.T) {
	t.Parallel()
	em := &readErrRecorder{}
	r := newUnreadTickRig(t, em, 0)
	r.pass(100)

	mp := r.mgr.plcs[rigPLC]
	mp.mu.Lock()
	mp.Values[rigTag] = TagValue{Name: rigTag, TypeStr: "STRING", Value: "n/a"}
	mp.mu.Unlock()
	r.mgr.pollCounters()
	r.mgr.pollCounters()

	errs := em.readErrors()
	if len(errs) != 2 || !strings.Contains(errs[0], "not a number") || !strings.Contains(errs[0], "n/a") {
		t.Fatalf("read errors = %q, want two naming the value", errs)
	}
	if got := em.emitted(); len(got) != 0 {
		t.Errorf("emitted deltas = %+v, want none", got)
	}
	r.pass(103)
	if got := em.emitted(); len(got) != 1 || got[0].delta != 3 {
		t.Errorf("after a numeric read: %+v, want one delta of 3", got)
	}
	if n := len(em.readErrors()); n != 2 {
		t.Errorf("read errors after a numeric read = %d, want still 2", n)
	}
}

// TestCounterPoll_AFailedReadIsSaidOnceAStreak: a tag that cannot be read is
// raised as a read error every pass, for the strip, and said in the journal
// once until it reads a number again, whichever counter it is and whatever the
// reason: no such tag, no number, no PLC.
// serial: log.SetOutput is the process's
func TestCounterPoll_AFailedReadIsSaidOnceAStreak(t *testing.T) {
	em := &readErrRecorder{}
	r := newLineRigEmitting(t, true, em)
	r.pass(10, 500)
	var journal bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&journal)
	t.Cleanup(func() { log.SetOutput(prev) })
	said := func() int { return strings.Count(journal.String(), "nothing is counted until it reads a number") }

	mp := r.mgr.plcs[rigPLC]
	set := func(status string, values map[string]TagValue) {
		mp.mu.Lock()
		mp.Status, mp.Values = status, values
		mp.mu.Unlock()
	}
	raised := 0
	for _, step := range []struct {
		name   string
		status string
		values map[string]TagValue
	}{
		{"no such tag", "Connected", map[string]TagValue{}},
		{"no number", "Connected", map[string]TagValue{
			rigTag:        {Name: rigTag, TypeStr: "STRING", Value: "n/a"},
			rigStationTag: {Name: rigStationTag, TypeStr: "STRING", Value: "n/a"}}},
		{"no PLC", "Disconnected", map[string]TagValue{}},
	} {
		before := said()
		set(step.status, step.values)
		r.mgr.pollCounters()
		r.mgr.pollCounters()
		raised += 4 // two passes of two counters
		if n := len(em.readErrors()); n != raised {
			t.Errorf("%s: %d read errors raised, want %d", step.name, n, raised)
		}
		if n := said() - before; n != 2 {
			t.Errorf("%s: said %d times in two passes of two counters, want once each:\n%s", step.name, n, journal.String())
		}
		set("Connected", map[string]TagValue{})
		r.pass(10, 500)
	}
}

// TestPoll_UnknownPLCRaisesAReadError: a production counter on a PLC WarLink
// does not have (or is not connected to) raises a read error naming it, as a
// station counter's does, so the strip names the dead counter.
//
// Scar: such a counter once returned in silence, and its process counted
// nothing with no sign.
func TestPoll_UnknownPLCRaisesAReadError(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	em := &readErrRecorder{}
	mgr := newTestManager(db, nil, em, nil)
	pid, err := db.CreateProcess("PROC-G", "", "GHOST-PLC", "Ghost_Counter", true)
	testutil.MustNoErr(t, err, "process")
	sty, err := db.CreateStyle("STYLE-G", "", pid)
	testutil.MustNoErr(t, err, "style")
	testutil.MustNoErr(t, db.SetActiveStyle(pid, &sty), "active")
	mgr.pollCounters()
	errs := em.readErrors()
	if len(errs) != 1 || !strings.Contains(errs[0], "GHOST-PLC") {
		t.Fatalf("read errors = %q, want one naming GHOST-PLC", errs)
	}
}
