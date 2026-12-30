package plc

// line_counters_test.go — the poll's station-counter arm: a first read seeds,
// a counted read emits its strokes, and a station on a process whose counter is
// off is not read. A counter with two tags emits their sum, each tag seeding and
// resetting on its own.

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/internal/testdb"
	"shingoedge/store"
)

const rigStationTag = "Cell_A_Station_01"

type lineDelta struct {
	counter, process, delta int64
	id                      TickIdentity
}

// lineRecorder is mockEmitter plus a record of every committed station read
// with strokes (lines), and of every committed station read (reads).
type lineRecorder struct {
	mockEmitter
	lmu   sync.Mutex
	lines []lineDelta
	reads []CountedRead
}

func (r *lineRecorder) CountRead(c CountedRead) bool {
	if !r.mockEmitter.CountRead(c) {
		return false
	}
	if c.CounterID == 0 {
		return true
	}
	r.lmu.Lock()
	defer r.lmu.Unlock()
	r.reads = append(r.reads, c)
	if c.Delta > 0 {
		r.lines = append(r.lines, lineDelta{c.CounterID, c.ProcessID, c.Delta, c.ID})
	}
	return true
}

func (r *lineRecorder) emitted() []lineDelta {
	r.lmu.Lock()
	defer r.lmu.Unlock()
	return append([]lineDelta(nil), r.lines...)
}

type lineRig struct {
	t   *testing.T
	db  *store.DB
	mgr *Manager
	em  *lineRecorder
	pid int64
	lc  int64
	// stationDown: the station tag is not in the PLC's values (pass leaves it).
	stationDown bool
}

// newLineRig is a process with its production counter wired (enabled or not),
// an active style, and one station counter.
func newLineRig(t *testing.T, counterEnabled bool) *lineRig {
	t.Helper()
	em := &lineRecorder{}
	r := newLineRigEmitting(t, counterEnabled, em)
	r.em = em
	return r
}

// newLineRigEmitting is newLineRig with the manager's event sink supplied.
func newLineRigEmitting(t *testing.T, counterEnabled bool, em EventEmitter) *lineRig {
	t.Helper()
	db := testdb.Open(t)
	cfg := config.Defaults()
	cfg.StationUID = "stn-test"
	mgr := newTestManager(db, cfg, em, nil)
	pid, err := db.CreateProcess("PROC-L", "", rigPLC, rigTag, counterEnabled)
	testutil.MustNoErr(t, err, "process")
	sty, err := db.CreateStyle("STYLE-L", "", pid)
	testutil.MustNoErr(t, err, "style")
	testutil.MustNoErr(t, db.SetActiveStyle(pid, &sty), "active")
	lc, err := db.CreateLineCounter(pid, "load station", rigPLC, rigStationTag, "")
	testutil.MustNoErr(t, err, "station counter")
	mgr.plcs[rigPLC] = &ManagedPLC{Name: rigPLC, Status: "Connected", Values: map[string]TagValue{}}
	return &lineRig{t: t, db: db, mgr: mgr, pid: pid, lc: lc}
}

// pass runs one poll pass with the production counter at count and the
// station counter at station.
func (r *lineRig) pass(count, station int64) {
	mp := r.mgr.plcs[rigPLC]
	mp.mu.Lock()
	mp.Values[rigTag] = TagValue{Name: rigTag, TypeStr: "DINT", Value: count}
	if !r.stationDown {
		mp.Values[rigStationTag] = TagValue{Name: rigStationTag, TypeStr: "DINT", Value: station}
	}
	mp.mu.Unlock()
	r.mgr.pollCounters()
}

// age sets the station counter as last polled at the SQLite offset ago ("-30
// minutes"); ageAll sets the production counter so too.
func (r *lineRig) age(ago string) {
	r.t.Helper()
	_, err := r.db.Exec(`UPDATE line_counters SET last_poll_at = datetime('now', ?) WHERE id = ?`, ago, r.lc)
	testutil.MustNoErr(r.t, err, "age the station counter")
}

func (r *lineRig) ageAll(ago string) {
	r.t.Helper()
	_, err := r.db.Exec(`UPDATE line_counters SET last_poll_at = datetime('now', ?)`, ago)
	testutil.MustNoErr(r.t, err, "age the counters")
}

// reboot is the Edge starting again on the same database: a new manager, the
// PLC as it was.
func (r *lineRig) reboot() {
	plcs := r.mgr.plcs
	r.mgr = newTestManager(r.db, nil, r.em, nil)
	r.mgr.plcs = plcs
}

// stationOut makes the station tag unreadable until stationBack.
func (r *lineRig) stationOut() {
	mp := r.mgr.plcs[rigPLC]
	mp.mu.Lock()
	delete(mp.Values, rigStationTag)
	mp.mu.Unlock()
	r.stationDown = true
}

func (r *lineRig) stationBack() { r.stationDown = false }

func (r *lineRig) counter() (last int64, polled *time.Time) {
	r.t.Helper()
	c, err := r.db.GetLineCounter(r.lc)
	testutil.MustNoErr(r.t, err, "station counter")
	return c.LastCount, c.LastPollAt
}

// TestLinePoll_FirstReadSeedsThenCounts: the first read is where counting
// starts; the next emits the difference, attributed against the active style.
func TestLinePoll_FirstReadSeedsThenCounts(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, true)
	r.pass(10, 500)
	if got := r.em.emitted(); len(got) != 0 {
		t.Fatalf("first read emitted %+v, want nothing", got)
	}
	if last, polled := r.counter(); last != 500 || polled == nil {
		t.Fatalf("after the first read: last %d polled %v, want 500 and a time", last, polled)
	}
	r.pass(11, 503)
	got := r.em.emitted()
	if len(got) != 1 || got[0].counter != r.lc || got[0].process != r.pid || got[0].delta != 3 {
		t.Fatalf("emitted %+v, want one of 3 for station counter %d", got, r.lc)
	}
}

// TestLinePoll_AStopEndsAtTheFirstReadAfterIt: a station counter's stop ends
// at the first read after it, moved or not, as a production counter's does. A read that
// failed, then an unchanged read, then one click: the unchanged read is
// counted, 0 clicks, as the stop's catch-up, and the click's read is none.
func TestLinePoll_AStopEndsAtTheFirstReadAfterIt(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, true)
	r.pass(10, 500)
	r.pass(11, 503)
	r.stationOut()
	r.pass(12, 0)
	r.stationBack()
	r.pass(13, 503)
	r.pass(14, 504)
	r.em.lmu.Lock()
	reads := append([]CountedRead(nil), r.em.reads...)
	r.em.lmu.Unlock()
	var got []string
	for _, c := range reads {
		got = append(got, fmt.Sprintf("%d %q", c.Delta, c.CatchUp))
	}
	want := []string{`3 ""`, `0 "read_failed"`, `1 ""`}
	if strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Errorf("committed station reads (clicks, catch-up): %s, want %s", strings.Join(got, ", "), strings.Join(want, ", "))
	}
}

// TestStation_CounterOffChargesNothing: a station counter is read only while
// its process's production counter is wired and enabled.
func TestStation_CounterOffChargesNothing(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, false)
	r.pass(10, 500)
	r.pass(11, 505)
	if got := r.em.emitted(); len(got) != 0 {
		t.Errorf("emitted %+v with the process's counter off, want nothing", got)
	}
	if _, polled := r.counter(); polled != nil {
		t.Errorf("last_poll_at = %v, want never read", polled)
	}
}

// TestLinePoll_AGapWithinARunIsCounted: the station tag unreadable for half an
// hour while the line runs is not a rollback: the build that reads stations
// was running, nothing charged the bound positions, and the first good read
// counts the outage's clicks. Before, a station read trailing its production
// counter by over 15 minutes re-seeded, and the carts read high by the outage.
func TestLinePoll_AGapWithinARunIsCounted(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, true)
	r.pass(10, 500)
	r.stationOut()
	r.pass(20, 0)
	r.age("-30 minutes")
	r.stationBack()
	r.pass(900, 520)
	if got := r.em.emitted(); len(got) != 1 || got[0].delta != 20 {
		t.Fatalf("emitted %+v, want the outage's 20 clicks", got)
	}
}

// TestLinePoll_ADowntimeIsCountedNotReseeded: the Edge down for half an hour
// (no build polled anything) counts the station's clicks at its first read,
// as the production counter counts its own. Before, that one's first read of
// the boot left the station trailing by the downtime, and it re-seeded.
func TestLinePoll_ADowntimeIsCountedNotReseeded(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, true)
	r.pass(10, 500)
	r.ageAll("-30 minutes")
	r.reboot()
	r.pass(900, 560)
	if got := r.em.emitted(); len(got) != 1 || got[0].delta != 60 {
		t.Fatalf("emitted %+v after a downtime, want the 60 clicks counted", got)
	}
}

// TestLinePoll_AnOutageBeforeARestartIsCounted: the station tag unreadable
// while the line runs, then a restart: the failed reads kept the row's poll
// time with the production counter's, so the next boot's first read counts the outage.
func TestLinePoll_AnOutageBeforeARestartIsCounted(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, true)
	r.pass(10, 500)
	r.age("-30 minutes")
	r.stationOut()
	r.pass(20, 0) // the production counter counts; the station's read fails
	r.reboot()
	r.stationBack()
	r.pass(30, 530)
	if got := r.em.emitted(); len(got) != 1 || got[0].delta != 30 {
		t.Fatalf("emitted %+v, want the outage's 30 clicks", got)
	}
}

const rigStationTag2 = "Cell_A_Station_02"

// withSecondTag gives the rig's station counter its second tag, unread.
func (r *lineRig) withSecondTag() {
	r.t.Helper()
	c, err := r.db.GetLineCounter(r.lc)
	testutil.MustNoErr(r.t, err, "station counter")
	testutil.MustNoErr(r.t, r.db.RepointLineCounter(r.lc, c.Label, c.PLCName, c.TagName, rigStationTag2, false, false), "second tag")
}

// passBoth runs one poll pass with the production counter at count and the
// station counter's two tags at s1 and s2; a negative reading leaves that tag
// unreadable (not in the PLC's values).
func (r *lineRig) passBoth(count, s1, s2 int64) {
	mp := r.mgr.plcs[rigPLC]
	mp.mu.Lock()
	mp.Values[rigTag] = TagValue{Name: rigTag, TypeStr: "DINT", Value: count}
	for tag, v := range map[string]int64{rigStationTag: s1, rigStationTag2: s2} {
		if v < 0 {
			delete(mp.Values, tag)
			continue
		}
		mp.Values[tag] = TagValue{Name: tag, TypeStr: "DINT", Value: v}
	}
	mp.mu.Unlock()
	r.mgr.pollCounters()
}

func (r *lineRig) second() (last int64, polled *time.Time) {
	r.t.Helper()
	c, err := r.db.GetLineCounter(r.lc)
	testutil.MustNoErr(r.t, err, "station counter")
	return c.LastCount2, c.LastPollAt2
}

// TestLinePoll_TwoTagsCountTheirSum: a counter with two tags (one fixture per
// hand) emits the sum of what each counted, once a pass: both hands in a
// changeover's overlap, then one hand alone.
func TestLinePoll_TwoTagsCountTheirSum(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, true)
	r.withSecondTag()
	r.passBoth(10, 500, 70)
	if got := r.em.emitted(); len(got) != 0 {
		t.Fatalf("the first read emitted %+v, want both tags seeded", got)
	}
	if last, polled := r.second(); last != 70 || polled == nil {
		t.Fatalf("the second tag after its first read: last %d polled %v, want 70 and a time", last, polled)
	}
	r.passBoth(12, 502, 73)
	r.passBoth(13, 502, 74)
	got := r.em.emitted()
	if len(got) != 2 || got[0].delta != 5 || got[1].delta != 1 || got[0].counter != r.lc {
		t.Fatalf("emitted %+v, want 2+3 = 5 for station counter %d, then the second hand's 1", got, r.lc)
	}
}

// TestLinePoll_EachTagSeedsOnItsOwnFirstRead: a second tag unreadable at the
// first pass seeds at its own first good read; the first tag counts in the
// meantime, and the second's seed charges nothing.
func TestLinePoll_EachTagSeedsOnItsOwnFirstRead(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, true)
	r.withSecondTag()
	r.passBoth(10, 500, -1)
	if _, polled := r.second(); polled != nil {
		t.Fatalf("the unreadable second tag was written: %v", polled)
	}
	r.passBoth(11, 502, 900)
	if got := r.em.emitted(); len(got) != 1 || got[0].delta != 2 {
		t.Fatalf("emitted %+v, want the first tag's 2 and the second's seed charging nothing", got)
	}
	r.passBoth(12, 503, 904)
	if got := r.em.emitted(); len(got) != 2 || got[1].delta != 5 {
		t.Errorf("emitted %+v, want 1+4 = 5 once both are seeded", got)
	}
}

// TestLinePoll_AResetOnOneTagChargesNothing: a tag that drops to zero (the
// station's counter resets at a program change) charges nothing for the drop
// and counts on from its new reading; the other tag's clicks in the same pass
// are counted. One tag's reset re-seeds neither.
func TestLinePoll_AResetOnOneTagChargesNothing(t *testing.T) {
	t.Parallel()
	r := newLineRig(t, true)
	r.withSecondTag()
	r.passBoth(10, 500, 70)
	r.passBoth(11, 502, 0)
	if got := r.em.emitted(); len(got) != 1 || got[0].delta != 2 {
		t.Fatalf("emitted %+v, want the first tag's 2 and nothing for the second's reset", got)
	}
	if last, _ := r.second(); last != 0 {
		t.Errorf("the reset tag's last count = %d, want 0", last)
	}
	r.passBoth(12, 502, 1)
	if got := r.em.emitted(); len(got) != 2 || got[1].delta != 1 {
		t.Errorf("emitted %+v, want the reset tag's next click counted", got)
	}
}
