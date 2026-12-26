//go:build docker

package stationlog_test

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/audit"
	"shingocore/store/stationlog"
)

// wholeCut is a page larger than any log here.
const wholeCut = 500

// unheardRun is a station's log (edgeRun, a stroke a minute) at a seat it
// claims, holding cart A at 60, and a person counting A at Core beside it.
type unheardRun struct {
	*edgeRun
	a int64
	// off is what Core has for the station's clock against its own.
	off time.Duration
	// shipped is the last row Core has applied.
	shipped int64
	// strokes is how many strokes the line has made.
	strokes int
}

func newUnheardRun(t *testing.T, db *store.DB, name string, stamp int64, off time.Duration) *unheardRun {
	t.Helper()
	w := newJudgedWorld(t, db, "edge-"+strings.ToLower(name)+".line", name)
	w.claim()
	_, err := db.Exec(`INSERT INTO edge_registry (station_uid, clock_offset_ms) VALUES ($1, $2)
		ON CONFLICT (station_uid) DO UPDATE SET clock_offset_ms = excluded.clock_offset_ms`, w.station, off.Milliseconds())
	testutil.MustNoErr(t, err, "the station and its clock")
	a := w.cart("PART-A")
	w.arrive(stamp, a, 0)
	w.standAt(a, w.nodeID)
	w.declare(a, 60, audit.OpSetForProduction, 0)
	w.setCount(a, 60)
	u := &unheardRun{edgeRun: newEdgeRun(w, a, stamp), a: a, off: off}
	u.start("m-1")
	u.link(stationlog.KindCoreHeard, time.Time{})
	return u
}

// use is n strokes of the line, a minute apart, the first a minute from now.
func (u *unheardRun) use(n int) {
	for i := 0; i < n; i++ {
		u.at = u.at.Add(time.Minute - time.Second)
		u.stroke(1)
		u.strokes++
	}
}

// link is the station's word on its link, now; the zero ack is none heard.
func (u *unheardRun) link(kind string, ack time.Time) {
	body := map[string]any{"at": u.stamp()}
	if !ack.IsZero() {
		body["last_ack"] = ack.UTC().Format(protocol.LogTimeLayout)
	}
	u.add(kind, body)
}

// count is a person's count of A at Core, made at at, a time on the station's
// clock.
func (u *unheardRun) count(op string, n int, at time.Time) {
	u.w.t.Helper()
	u.w.declare(u.a, n, op, 0)
	u.w.setCount(u.a, n)
	_, err := u.w.db.Exec(`UPDATE bin_declarations SET declared_at = $2 WHERE id = (SELECT max(id) FROM bin_declarations
		WHERE bin_id = $1)`, u.a, at.Add(-u.off))
	testutil.MustNoErr(u.w.t, err, "when the count was made")
}

// send ships the rows Core has not applied, size a page.
func (u *unheardRun) send(db *store.DB, size int) {
	u.w.t.Helper()
	for int(u.shipped) < len(u.file) {
		p := u.ship(u.shipped + 1)
		p.Rows = p.Rows[:min(size, len(p.Rows))]
		if res := apply(u.w.t, db, u.w.station, p); res.Outcome != stationlog.Stored {
			u.w.t.Fatalf("the page from row %d: %+v, want stored", p.First, res)
		}
		u.shipped += int64(len(p.Rows))
	}
}

// want fails unless Core holds A at n and its fold agrees.
func (u *unheardRun) want(when string, n int) {
	u.w.t.Helper()
	if got, f := u.w.count(u.a), u.w.fold(u.a); got != n || f.Count != n {
		u.w.t.Errorf("%s: Core holds A at %d and folds it to %d, want both %d", when, got, f.Count, n)
	}
}

// TestUnheard_ACountAtCoreStandsWhereItsTimePutsIt: the station stops hearing
// Core, uses 5, a person counts 30 at Core, and the line uses 4 more: A is 26,
// in whatever pages the rows come and however the station's clock reads. The
// stretch is one the station logged, one a restart broke, or one that began
// with a restart that has heard nothing yet. A bin loaded at Core after the
// count keeps the load's: a load made at Core is not placed.
func TestUnheard_ACountAtCoreStandsWhereItsTimePutsIt(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	stamp := int64(9000)
	for _, tc := range []struct {
		name string
		run  func(u *unheardRun)
		want int
	}{
		{"logged", func(u *unheardRun) {
			ack := u.at
			u.use(3)
			u.link(stationlog.KindCoreNotHeard, ack)
			u.use(2)
			u.count(audit.OpCycleCount, 30, u.at.Add(30*time.Second))
			u.use(4)
			u.link(stationlog.KindCoreHeard, ack)
		}, 26},
		{"broken by a restart", func(u *unheardRun) {
			ack := u.at
			u.use(3)
			u.link(stationlog.KindCoreNotHeard, ack)
			u.use(1)
			u.start("m-2")
			u.use(1)
			u.count(audit.OpCycleCount, 30, u.at.Add(30*time.Second))
			u.use(4)
			u.link(stationlog.KindCoreHeard, time.Time{})
		}, 26},
		{"begun by a restart", func(u *unheardRun) {
			u.start("m-2")
			u.use(5)
			u.count(audit.OpCycleCount, 30, u.at.Add(30*time.Second))
			u.use(4)
			u.link(stationlog.KindCoreHeard, time.Time{})
		}, 26},
		{"counted twice", func(u *unheardRun) {
			ack := u.at
			u.use(3)
			u.count(audit.OpCycleCount, 50, u.at.Add(30*time.Second))
			u.link(stationlog.KindCoreNotHeard, ack)
			u.use(2)
			u.count(audit.OpCycleCount, 30, u.at.Add(30*time.Second))
			u.use(4)
			u.link(stationlog.KindCoreHeard, ack)
		}, 26},
		{"loaded since", func(u *unheardRun) {
			ack := u.at
			u.use(3)
			u.link(stationlog.KindCoreNotHeard, ack)
			u.count(audit.OpCycleCount, 30, u.at.Add(30*time.Second))
			u.use(2)
			u.count(audit.OpSetForProduction, 100, u.at.Add(30*time.Second))
			u.use(4)
			u.link(stationlog.KindCoreHeard, ack)
		}, 91},
	} {
		for i, size := range []int{1, 4, wholeCut} {
			for j, off := range []time.Duration{0, -time.Hour, time.Minute} {
				if i != 2 && j != 0 {
					continue
				}
				stamp++
				name := fmt.Sprintf("UNHEARD-%d", stamp)
				u := newUnheardRun(t, db, name, stamp, off)
				u.send(db, wholeCut)
				tc.run(u)
				u.send(db, size)
				u.want(fmt.Sprintf("%s, pages of %d, the station's clock %v off", tc.name, size, off), tc.want)
			}
		}
	}
}

// TestUnheard_TheSeatIsToldThePlacedCount: the count Core keeps for the seat
// after a count is placed is the bin's as of the page's last row, so the seat
// adds only its strokes after that row.
func TestUnheard_TheSeatIsToldThePlacedCount(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	u := newUnheardRun(t, db, "UNHEARD-SEAT", 9200, 0)
	u.send(db, wholeCut)
	ack := u.at
	u.use(5)
	u.link(stationlog.KindCoreNotHeard, ack)
	u.count(audit.OpCycleCount, 30, u.at)
	u.use(4)
	u.send(db, wholeCut)
	if got, want := u.w.corrections(), []string{fmt.Sprintf("count|-|%d|26|1|%d|held", u.a, len(u.file))}; !reflect.DeepEqual(got, want) {
		t.Errorf("Core keeps %q for the seat, want %q", got, want)
	}
}

// TestUnheard_WithTheLinkUpNoClockMovesACount: a count of 30 made at Core with
// 2 strokes still on their way, and 4 after it, stands at the row Core had
// applied, 24, whatever Core has for the station's clock; so does one made in
// a cut too short for the station to log. An ordinary page asks nothing about
// the link.
func TestUnheard_WithTheLinkUpNoClockMovesACount(t *testing.T) {
	t.Parallel()
	db, cfg := testdb.OpenWithConfig(t)
	cdb, counter, err := store.OpenCounting(cfg)
	testutil.MustNoErr(t, err, "a counting database")
	t.Cleanup(func() { cdb.Close() })
	for i, off := range []time.Duration{0, -time.Second, time.Second, -time.Minute, time.Minute, -time.Hour, time.Hour} {
		u := newUnheardRun(t, db, fmt.Sprintf("HEARD-%d", i), int64(9300+i), off)
		u.at = time.Now().UTC().Add(-10 * time.Second)
		u.send(db, wholeCut)
		u.stroke(1)
		u.stroke(1)
		u.count(audit.OpCycleCount, 30, u.at)
		for range 4 {
			u.stroke(1)
		}
		counter.Reset()
		u.send(cdb, wholeCut)
		u.want(fmt.Sprintf("Core's clock for the station %v off", off), 24)
		if n := slices.IndexFunc(counter.Statements(), func(s string) bool {
			return strings.Contains(s, "last_ack") || strings.Contains(s, "clock_offset_ms")
		}); n >= 0 {
			t.Errorf("an ordinary page asked when the station last heard Core, or its clock: %s", counter.Statements()[n])
		}
	}
}

// TestUnheard_AClockOffByMoreThanTheStrokesApartMisplacesThem: a count made
// midway between two strokes a minute apart stands between them while what Core
// has for the station's clock is wrong by less than 30 s, and one stroke out
// for each minute past it: a clock read slow takes strokes made before the
// count off it, a clock read fast leaves strokes made after it in.
func TestUnheard_AClockOffByMoreThanTheStrokesApartMisplacesThem(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, tc := range []struct {
		wrong time.Duration
		want  int
	}{
		{0, 26}, {-time.Second, 26}, {time.Second, 26}, {-10 * time.Second, 26}, {10 * time.Second, 26},
		{-28 * time.Second, 26}, {28 * time.Second, 26}, {-32 * time.Second, 25}, {32 * time.Second, 27},
		{-92 * time.Second, 24}, {92 * time.Second, 28},
	} {
		u := newUnheardRun(t, db, fmt.Sprintf("WRONG-%d", i), int64(9400+i), 0)
		u.send(db, wholeCut)
		ack := u.at.Add(-10 * time.Minute)
		u.use(5)
		u.link(stationlog.KindCoreNotHeard, ack)
		u.at = u.at.Add(-time.Second)
		u.count(audit.OpCycleCount, 30, u.at.Add(30*time.Second+tc.wrong))
		u.use(4)
		u.link(stationlog.KindCoreHeard, ack)
		u.send(db, wholeCut)
		u.want(fmt.Sprintf("the clock Core has wrong by %v", tc.wrong), tc.want)
	}
}
