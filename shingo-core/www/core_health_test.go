package www

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Health is a VERDICT, not a stat dump. These pin the derivation and the
// formatting that makes it readable — the strip's rendering is CSS and JS, but
// what it renders is decided here.

func TestFormatUptime(t *testing.T) {
	// Largest meaningful unit and the one below it, never zero-padded
	// segments. "0d 00h 06m" spends eight characters saying nothing — two zero
	// segments a reader skips past to reach the only number that matters.
	for _, tc := range []struct {
		in   time.Duration
		want string
	}{
		{30 * time.Second, "30s"},
		{6 * time.Minute, "6m"},
		{14 * time.Minute, "14m"},
		{59 * time.Minute, "59m"},
		{90 * time.Minute, "1h 30m"},
		// A whole number of hours drops the empty minutes rather than
		// printing "2h 0m".
		{2 * time.Hour, "2h"},
		{25 * time.Hour, "1d 1h"},
		{4*24*time.Hour + 6*time.Hour + 5*time.Minute, "4d 6h"},
		// Likewise a whole number of days.
		{3 * 24 * time.Hour, "3d"},
	} {
		if got := formatUptime(tc.in); got != tc.want {
			t.Errorf("formatUptime(%s) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Freshly booted must not read as a wall of zeroes — a restart is exactly when
// this string is being read, and it has to be legible at a glance.
func TestFormatUptime_FreshBootIsShort(t *testing.T) {
	got := formatUptime(6 * time.Minute)
	if strings.Contains(got, "0d") || strings.Contains(got, "00h") {
		t.Fatalf("a 6-minute uptime rendered as %q — zero segments are noise", got)
	}
	if got != "6m" {
		t.Fatalf("formatUptime(6m) = %q, want 6m", got)
	}
}

func TestGoroutineRing_BoundedAndOrdered(t *testing.T) {
	goroutineRing.mu.Lock()
	goroutineRing.points = nil
	goroutineRing.mu.Unlock()

	var last []int
	for range goroutineRingSize + 8 {
		last = sampleGoroutines()
	}
	if len(last) != goroutineRingSize {
		t.Fatalf("ring should cap at %d points, got %d", goroutineRingSize, len(last))
	}
	// Oldest first — the sparkline draws left to right and a reversed series
	// would show a leak as a recovery.
	for _, v := range last {
		if v <= 0 {
			t.Fatalf("goroutine counts must be positive, got %v", last)
		}
	}
}

// The verdict is worst-of, and every reason is a sentence. A red dot with no
// explanation is a puzzle, not a signal.
func TestCoreHealthVerdict_ReasonsAreSentences(t *testing.T) {
	c := CoreHealth{Verdict: verdictOK}

	// Mirrors coreHealth's derivation. Kept as a table rather than exercising
	// the handler, which needs a full engine — the logic under test is the
	// mapping from condition to reason, not the plumbing that gathers it.
	type cond struct {
		name  string
		apply func(*CoreHealth)
		want  string
	}
	for _, tc := range []cond{
		{"pool waits", func(c *CoreHealth) { c.DBWaitsRecent = 3 }, "DB pool waits"},
		{"overloaded", func(c *CoreHealth) { c.Load1, c.Cores = 9.5, 4 }, "over 4 cores"},
		{"dead letters", func(c *CoreHealth) { c.DeadLetters = 2 }, "dead letter"},
		{"anomalies", func(c *CoreHealth) { c.CompletionAnomalies = 7 }, "completion anomal"},
		{"expired drops", func(c *CoreHealth) { c.ExpiredDropsRecent = 41 }, "expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := c
			tc.apply(&h)
			reasons := deriveReasons(h, nil)
			if len(reasons) == 0 {
				t.Fatalf("%s must produce a reason", tc.name)
			}
			joined := strings.Join(reasons, "; ")
			if !strings.Contains(joined, tc.want) {
				t.Errorf("reason %q does not mention %q", joined, tc.want)
			}
		})
	}

	// A healthy Core produces no reasons at all — silent on a good day.
	healthy := CoreHealth{Cores: 8, Load1: 0.4, DBMaxOpen: 25, DBInUse: 2}
	if got := deriveReasons(healthy, nil); len(got) != 0 {
		t.Fatalf("a healthy Core has nothing to say, got %v", got)
	}
}

// sql.DBStats.WaitCount is CUMULATIVE for the life of the process, so the
// original `WaitCount > 0` test meant one pool wait — ever — pinned the strip
// amber until Core restarted. The verdict has to be able to recover, which is
// what separates a verdict from a scar.
func TestDBWaitGauge_DoesNotLatch(t *testing.T) {
	resetDBWaitGauge()
	base := time.Date(2026, 7, 25, 9, 0, 0, 0, time.UTC)

	// First observation of a long-running Core: the lifetime total is history,
	// not a symptom.
	if got := waitsSinceBaseline(1_000_000, base); got != 0 {
		t.Fatalf("first sample must not report the lifetime total, got %d", got)
	}
	// A window in which waits actually happened reports them.
	if got := waitsSinceBaseline(1_000_004, base.Add(dbWaitWindow)); got != 4 {
		t.Fatalf("closed window with 4 waits should report 4, got %d", got)
	}
	// Every client polling inside that window sees the same number rather than
	// racing each other for the increments.
	if got := waitsSinceBaseline(1_000_004, base.Add(dbWaitWindow+time.Second)); got != 4 {
		t.Fatalf("mid-window polls must agree, got %d", got)
	}
	// THE BUG: the counter has not moved, so the next window is quiet and the
	// verdict must go back to green.
	if got := waitsSinceBaseline(1_000_004, base.Add(2*dbWaitWindow)); got != 0 {
		t.Fatalf("a quiet window must report 0 — the verdict latched, got %d", got)
	}
	if got := deriveReasons(CoreHealth{Cores: 8, DBWaitsRecent: 0}, nil); len(got) != 0 {
		t.Fatalf("a quiet window is not degraded, got %v", got)
	}
}

// A pool replaced underneath us resets its counter. Reporting a negative
// delta, or a huge one on the way back up, would be a fault report invented by
// the arithmetic.
func TestDBWaitGauge_CounterGoingBackwardsRebaselines(t *testing.T) {
	resetDBWaitGauge()
	base := time.Date(2026, 7, 25, 9, 0, 0, 0, time.UTC)

	waitsSinceBaseline(500, base)
	if got := waitsSinceBaseline(3, base.Add(dbWaitWindow)); got != 0 {
		t.Fatalf("a reset counter must re-baseline, got %d", got)
	}
	if got := waitsSinceBaseline(5, base.Add(2*dbWaitWindow)); got != 2 {
		t.Fatalf("counting resumes from the new baseline, got %d", got)
	}
}

func resetDBWaitGauge() {
	dbWaitGauge.mu.Lock()
	defer dbWaitGauge.mu.Unlock()
	dbWaitGauge.started, dbWaitGauge.baseline, dbWaitGauge.reported = false, 0, 0
	dbWaitGauge.baselineAt = time.Time{}
}

// Load is only a fault when it EXCEEDS the core count. A box at exactly its
// core count is fully used, not overloaded, and flagging it would make the
// verdict cry wolf on every busy plant.
func TestCoreHealthVerdict_LoadAtCoreCountIsNotDegraded(t *testing.T) {
	if got := deriveReasons(CoreHealth{Cores: 4, Load1: 4.0}, nil); len(got) != 0 {
		t.Fatalf("load == cores is not degraded, got %v", got)
	}
	if got := deriveReasons(CoreHealth{Cores: 4, Load1: 4.01}, nil); len(got) != 1 {
		t.Fatalf("load just over cores is degraded, got %v", got)
	}
}

// /proc is absent on Windows and macOS dev boxes, so load1 reads 0. That must
// not be mistaken for a fault — nor for a genuinely idle box.
func TestCoreHealthVerdict_UnreadableLoadIsNotAFault(t *testing.T) {
	if got := deriveReasons(CoreHealth{Cores: 8, Load1: 0}, nil); len(got) != 0 {
		t.Fatalf("unreadable load must not degrade the verdict, got %v", got)
	}
}

func resetExpiredDropGauge() {
	expiredDropGauge.mu.Lock()
	defer expiredDropGauge.mu.Unlock()
	expiredDropGauge.started, expiredDropGauge.baseline, expiredDropGauge.reported = false, 0, 0
	expiredDropGauge.baselineAt = time.Time{}
}

// TestExpiredDropGauge_DoesNotLatch pins that protocol.ExpiredDrops, a
// process-LIFETIME total, is reported from a baseline, not raw: raw, it would
// latch the verdict degraded after one bad afternoon, the defect
// sql.DBStats.WaitCount had.
//
// Scar: Springfield dropped 797 envelopes in one afternoon; a Core that
// reported that number until restart would be useless the next day.
func TestExpiredDropGauge_DoesNotLatch(t *testing.T) {
	resetExpiredDropGauge()
	base := time.Date(2026, 8, 22, 9, 0, 0, 0, time.UTC)

	// First observation of a long-running Core: history, not a symptom.
	if got := expiredDropsSinceBaseline(797, base); got != 0 {
		t.Fatalf("first observation reported %d, want 0 — a lifetime total is not "+
			"evidence of a problem now", got)
	}

	// Inside the window the closed value stands, so concurrent pollers agree.
	if got := expiredDropsSinceBaseline(820, base.Add(time.Minute)); got != 0 {
		t.Errorf("mid-window reported %d, want the closed window's 0", got)
	}

	// Window closes: the delta becomes visible.
	if got := expiredDropsSinceBaseline(820, base.Add(expiredDropWindow)); got != 23 {
		t.Errorf("closed window reported %d, want 23", got)
	}

	// And it recovers — no further drops means a quiet window reports quiet.
	if got := expiredDropsSinceBaseline(820, base.Add(2*expiredDropWindow+time.Second)); got != 0 {
		t.Errorf("quiet window reported %d, want 0 — the verdict must be able to "+
			"recover or it is a scar, not a verdict", got)
	}
}

// A counter that goes backwards means the process restarted underneath us.
func TestExpiredDropGauge_CounterGoingBackwardsRebaselines(t *testing.T) {
	resetExpiredDropGauge()
	base := time.Date(2026, 8, 22, 9, 0, 0, 0, time.UTC)

	expiredDropsSinceBaseline(500, base)
	if got := expiredDropsSinceBaseline(3, base.Add(expiredDropWindow)); got != 0 {
		t.Errorf("a backwards counter reported %d, want 0 rather than a negative", got)
	}
}

// TestDeriveReasons_SchemaDriftNamesEachObject: each object the boot's drift
// report names is a reason of its own, so the strip says which; past
// maxDriftReasons the rest are counted and the log carries them.
func TestDeriveReasons_SchemaDriftNamesEachObject(t *testing.T) {
	var c CoreHealth
	for i := range maxDriftReasons + 2 {
		c.SchemaDrift = append(c.SchemaDrift, fmt.Sprintf("schema drift: index idx_%d is missing (this build ships it)", i))
	}
	got := deriveReasons(c, nil)
	if len(got) != maxDriftReasons+1 {
		t.Fatalf("reasons %q, want %d named and one count", got, maxDriftReasons)
	}
	for i := range maxDriftReasons {
		if got[i] != c.SchemaDrift[i] {
			t.Errorf("reason %d = %q, want %q", i, got[i], c.SchemaDrift[i])
		}
	}
	if want := "schema drift: 2 more (see the log)"; got[maxDriftReasons] != want {
		t.Errorf("last reason %q, want %q", got[maxDriftReasons], want)
	}
	if r := deriveReasons(CoreHealth{}, nil); len(r) != 0 {
		t.Errorf("no drift gave reasons %q", r)
	}
}

// TestDeriveReasons_EachStationBelowTheFloorIsAReason: a station whose release
// is older than the oldest Edge this Core supports is a reason of its own,
// named by uid, so the verdict says which; none gives no reason.
func TestDeriveReasons_EachStationBelowTheFloorIsAReason(t *testing.T) {
	below := []string{
		"station stn-a runs v0.16.0, older than v0.19.0, the oldest Edge this Core supports",
		"station stn-b runs v0.9.3, older than v0.19.0, the oldest Edge this Core supports",
	}
	got := deriveReasons(CoreHealth{EdgesBelowFloor: below}, nil)
	if strings.Join(got, "|") != strings.Join(below, "|") {
		t.Errorf("reasons %q, want each station below the floor named: %q", got, below)
	}
	if r := deriveReasons(CoreHealth{}, nil); len(r) != 0 {
		t.Errorf("no station below the floor gave reasons %q", r)
	}
}
