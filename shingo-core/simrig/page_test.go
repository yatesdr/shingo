//go:build sim

package simrig

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// pageLog captures a rig's lines.
type pageLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *pageLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *pageLog) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func newPageRig() (*PageRig, *pageLog) {
	l := &pageLog{}
	r := NewPageRig(l.logf)
	r.now = func() time.Time { return time.Unix(0, 0) }
	return r, l
}

// pages runs the fault for station's pages starting at each first id, era 1,
// and returns which of them it failed.
func pages(r *PageRig, station string, firsts ...int64) []int64 {
	var failed []int64
	for _, f := range firsts {
		if r.Fault(station, 1, f) != nil {
			failed = append(failed, f)
		}
	}
	return failed
}

// TestPageRig_UnarmedFailsNoPage: with no rig armed, or every rig on another
// station, every page commits and the rig logs nothing.
func TestPageRig_UnarmedFailsNoPage(t *testing.T) {
	r, l := newPageRig()
	if got := pages(r, "stn-a", 1, 11, 21); got != nil {
		t.Fatalf("unarmed, the rig failed pages %v", got)
	}
	if _, err := r.Arm(PageSpec{Station: "stn-b"}); err != nil {
		t.Fatal(err)
	}
	if got := pages(r, "stn-a", 31, 41); got != nil {
		t.Fatalf("a rig on stn-b failed stn-a's pages %v", got)
	}
	if strings.Contains(l.all(), "fired") {
		t.Errorf("logged a firing: %s", l.all())
	}
}

// TestPageRig_FailsTheNthPageOnceAndLogsIt: nth=2 lets the station's first
// page commit, fails its second, logs the firing with the station, era and
// first id, and lets the page sent again commit.
func TestPageRig_FailsTheNthPageOnceAndLogsIt(t *testing.T) {
	r, l := newPageRig()
	if _, err := r.Arm(PageSpec{Station: "stn-a", Nth: 2}); err != nil {
		t.Fatal(err)
	}
	if got := pages(r, "stn-a", 1, 11); len(got) != 1 || got[0] != 11 {
		t.Fatalf("failed %v; want the second page (first 11)", got)
	}
	if got := pages(r, "stn-a", 11, 21); got != nil {
		t.Fatalf("failed %v after the one it was armed for; want the resend and the next to commit", got)
	}
	want := "sim rig: page fault #1 fired (1 of 1): station=stn-a era=1 first=11; the page rolls back"
	if !strings.Contains(l.all(), want) {
		t.Errorf("log %q; want %q", l.all(), want)
	}
	if st := r.Status(); len(st) != 1 || !st[0].Done || st[0].Fired != 1 {
		t.Errorf("status %+v; want one rig, done, fired once", st)
	}
}

// TestPageRig_FailsThePageAtAFirstIdCountTimes: first=21 count=2 fails the
// page at row 21 and its resend, and no page at another first id.
func TestPageRig_FailsThePageAtAFirstIdCountTimes(t *testing.T) {
	r, _ := newPageRig()
	if _, err := r.Arm(PageSpec{Station: "stn-a", First: 21, Count: 2}); err != nil {
		t.Fatal(err)
	}
	got := pages(r, "stn-a", 1, 11, 21, 21, 21)
	if fmt.Sprint(got) != "[21 21]" {
		t.Fatalf("failed %v; want the page at 21 and its first resend", got)
	}
}

// TestPageRig_DisarmNamesARigThatNeverFired: a rig whose page never came is
// logged at disarm with what it fired, and the rigs are gone after.
func TestPageRig_DisarmNamesARigThatNeverFired(t *testing.T) {
	r, l := newPageRig()
	if _, err := r.Arm(PageSpec{Station: "stn-a", First: 99}); err != nil {
		t.Fatal(err)
	}
	pages(r, "stn-a", 1)
	out := r.Disarm()
	if len(out) != 1 || out[0].Done || out[0].Seen != 1 {
		t.Fatalf("disarm returned %+v; want the one rig, seen 1, not done", out)
	}
	want := "sim rig: disarmed page fault #1 station=stn-a first=99 count=1 having fired 0 of 1: it did not meet the pages it was armed for"
	if !strings.Contains(l.all(), want) {
		t.Errorf("log %q; want %q", l.all(), want)
	}
	if st := r.Status(); len(st) != 0 {
		t.Errorf("after disarm the rig holds %+v", st)
	}
}

// TestPageRig_ArmRefusesWhatCannotFailAsNamed: no station, a negative field,
// or a page named both ways is refused.
func TestPageRig_ArmRefusesWhatCannotFailAsNamed(t *testing.T) {
	r, _ := newPageRig()
	for _, s := range []PageSpec{
		{},
		{Station: "stn-a", Nth: -1},
		{Station: "stn-a", Count: -1},
		{Station: "stn-a", Nth: 2, First: 11},
	} {
		if _, err := r.Arm(s); err == nil {
			t.Errorf("armed %+v; want refused", s)
		}
	}
	if st := r.Status(); len(st) != 0 {
		t.Errorf("refused specs armed %+v", st)
	}
}
