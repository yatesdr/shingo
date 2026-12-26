package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/plc"
	"shingoedge/store"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// logRow is one row of the station log as a test reads it.
type logRow struct {
	ID         int64
	Kind, Body string
}

// logRows is every row of the Edge's log, in order.
func logRows(t *testing.T, db *store.DB) []logRow {
	t.Helper()
	rows, err := db.Query(`SELECT id, kind, body FROM station_log ORDER BY era, id`)
	testutil.MustNoErr(t, err, "read the log")
	defer rows.Close()
	var out []logRow
	for rows.Next() {
		var r logRow
		testutil.MustNoErr(t, rows.Scan(&r.ID, &r.Kind, &r.Body), "scan")
		out = append(out, r)
	}
	testutil.MustNoErr(t, rows.Err(), "rows")
	return out
}

// TestStationLog_EveryStartWritesAStartRowWithAFreshMark: an engine started
// twice on one database writes a start row each time, each with its own
// mark, and the first row of the log is the first start's.
func TestStationLog_EveryStartWritesAStartRowWithAFreshMark(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	var marks []string
	for range 2 {
		eng := New(Config{AppConfig: &config.Config{}, DB: db, LogFunc: t.Logf})
		eng.Start()
		eng.Stop()
	}
	rows := logRows(t, db)
	for _, r := range rows {
		if r.Kind != protocol.LogKindStart {
			continue
		}
		var s protocol.LogStartBody
		testutil.MustNoErr(t, json.Unmarshal([]byte(r.Body), &s), "decode a start row")
		if s.At == "" {
			t.Errorf("a start row with no time: %s", r.Body)
		}
		marks = append(marks, s.Mark)
	}
	if len(rows) == 0 || rows[0].Kind != protocol.LogKindStart {
		t.Fatalf("the log's first row is not a start: %v", rows)
	}
	if len(marks) != 2 || marks[0] == "" || marks[0] == marks[1] {
		t.Errorf("two starts wrote marks %q, want two, distinct and not empty", marks)
	}
}

// pollWarLink is a WarLink the Edge reaches in poll mode (the sims'
// transport): it lists PLC "plc" connected with every tag set on it, and
// while down each fetch fails, as an unreachable WarLink's does.
type pollWarLink struct {
	curtainStubClient
	mu   sync.Mutex
	tags map[string]float64
	down atomic.Bool
}

func (w *pollWarLink) set(tag string, v float64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tags[tag] = v
}

func (w *pollWarLink) ListPLCs(context.Context) ([]plc.WarlinkPLC, error) {
	if w.down.Load() {
		return nil, errors.New("WarLink unreachable")
	}
	return []plc.WarlinkPLC{{Name: "plc", Status: "Connected"}}, nil
}

func (w *pollWarLink) ListTags(_ context.Context, plcName string) (map[string]plc.WarlinkTag, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make(map[string]plc.WarlinkTag, len(w.tags))
	for name, v := range w.tags {
		out[plcName+"."+name] = plc.WarlinkTag{PLC: plcName, Name: plcName + "." + name, Type: "DINT", Value: v}
	}
	return out, nil
}

// pollRig is an engine started on a produce seat holding cart 7001 at 0, its
// process counted by the PLC tag plc/COUNTER, read once at 100, a jump past
// 10 strokes. pass sets a tag (set) and steps the poll (step) until done.
type pollRig struct {
	eng       *Engine
	db        *store.DB
	processID int64
	nodeID    int64
	set       func(tag string, v float64)
	step      func()
	pass      func(what string, v float64, done func() bool)
}

func newPollRig(t *testing.T) *pollRig { return newPollRigOn(t, nil) }

// newPollRigOn is newPollRig with its PLC served by wl over WarLink's poll
// mode, every 5 ms of the wall clock, in place of values set straight into
// the poll's cache; nil is newPollRig.
func newPollRigOn(t *testing.T, wl *pollWarLink) *pollRig {
	t.Helper()
	db := testEngineDB(t)
	processID, nodeID, _, claimID := seedProduceNode(t, db, protocol.SwapModeTwoRobot)
	bin := int64(7001)
	testutil.MustNoErr(t, seatBind(db, nodeID, &claimID, &bin, 0), "a cart at the seat")
	testutil.MustNoErr(t, db.SetProcessCounter(processID, "plc", "COUNTER", true, "", true), "the counter")
	poll := clock.NewManual(time.Now())
	cfg := &config.Config{StationUID: "edge.a", Counter: config.CounterConfig{JumpThreshold: 10}}
	ec := Config{AppConfig: cfg, DB: db, PollClock: poll}
	if wl != nil {
		cfg.WarLink = config.WarLinkConfig{Enabled: true, Mode: "poll", PollRate: 5 * time.Millisecond}
		ec.Warlink = wl
	}
	eng := New(ec)
	eng.Start()
	t.Cleanup(eng.Stop)
	testutil.MustNoErr(t, eng.syncPrimaryPoint(processID, "", ""), "the counter's point")
	r := &pollRig{eng: eng, db: db, processID: processID, nodeID: nodeID}
	r.set = func(tag string, v float64) { eng.PLCManager().SetTagValueForTest("plc", tag, v) }
	if wl != nil {
		// Each tag is in the poll's cache before a counter pass reads it, so
		// no first pass fails for a WarLink fetch not yet made.
		r.set = func(tag string, v float64) {
			wl.set(tag, v)
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if got, err := eng.PLCManager().ReadTag("plc", tag); err == nil && got == v {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("plc/%s at %v is not in the poll's cache after 10 s", tag, v)
				}
			}
		}
	}
	r.step = func() { poll.Advance(config.DefaultPollRate) }
	r.pass = func(what string, v float64, done func() bool) {
		t.Helper()
		r.set("COUNTER", v)
		for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: the poll's pass did not come in 10 s", what)
			}
			r.step()
		}
	}
	r.pass("the first read", 100, func() bool {
		rp, err := db.GetReportingPointByTag("plc", "COUNTER")
		return err == nil && rp.LastPollAt != nil
	})
	return r
}

// count is the seat's cart's count.
func (r *pollRig) count(t *testing.T) int {
	t.Helper()
	rt, err := r.db.GetProcessNodeRuntime(r.nodeID)
	testutil.MustNoErr(t, err, "the seat")
	return rt.RemainingUOPCached
}

// TestCountedPoll_WritesItsReadingAndItsDraws: a counted read of 3 strokes at
// a produce seat writes one reading row (the read's value and delta) and one
// draw that names it, the seat's share as the rule decided it (charged 3),
// with the cart and the seat after read from the seat's row; the first read,
// which seeds the point, writes no reading.
func TestCountedPoll_WritesItsReadingAndItsDraws(t *testing.T) {
	t.Parallel()
	r := newPollRig(t)
	r.pass("three strokes", 103, func() bool { return r.count(t) == 3 })
	var readings, draws []string
	var readingID int64
	for _, row := range logRows(t, r.db) {
		switch row.Kind {
		case string(stationlog.KindReading):
			readings, readingID = append(readings, row.Body), row.ID
		case string(stationlog.KindDraw):
			draws = append(draws, row.Body)
		}
	}
	if len(readings) != 1 || len(draws) != 1 {
		t.Fatalf("%d readings and %d draws, want 1 and 1: %v %v", len(readings), len(draws), readings, draws)
	}
	var rd stationlog.Reading
	testutil.MustNoErr(t, json.Unmarshal([]byte(readings[0]), &rd), "decode the reading")
	if rd.Value != 103 || rd.Delta != 3 || rd.Point == 0 || rd.Style == 0 {
		t.Errorf("reading = %+v, want value 103, delta 3, its point and style", rd)
	}
	var d stationlog.Draw
	testutil.MustNoErr(t, json.Unmarshal([]byte(draws[0]), &d), "decode the draw")
	if d.Reading != readingID || d.Seat != r.nodeID || d.Rule != protocol.CountRuleVersion ||
		d.Out.Kind != protocol.StrokeCharged || d.Out.Charge != 3 || d.In.Parts != 3 {
		t.Errorf("draw = %+v, want reading %d, seat %d, charged 3 of 3 under rule %d", d, readingID, r.nodeID, protocol.CountRuleVersion)
	}
	if d.Cart != 7001 || d.After == nil || d.After.Cart != 7001 || d.After.Count != 3 {
		t.Errorf("draw's cart %d and seat after %+v, want cart 7001 at 3", d.Cart, d.After)
	}
}

// kindRows is the log's rows of kind, in order.
func kindRows(t *testing.T, db *store.DB, kind stationlog.Kind) []string {
	t.Helper()
	var out []string
	for _, r := range logRows(t, db) {
		if r.Kind == string(kind) {
			out = append(out, r.Body)
		}
	}
	return out
}

// TestCountedPoll_AStationCounterWritesItsReading: a station counter's read
// is a reading row naming the counter, its value and delta, and the draw of
// the position counted at it names that reading. A counter at a process with
// no position counted there writes its reading and no draw.
func TestCountedPoll_AStationCounterWritesItsReading(t *testing.T) {
	t.Parallel()
	r := newPollRig(t)
	bound, err := r.db.CreateLineCounter(r.processID, "station", "plc", "STATION", "")
	testutil.MustNoErr(t, err, "the station counter")
	testutil.MustNoErr(t, r.db.SetNodeLineCounter(r.nodeID, &bound), "the seat counted at it")
	alone, err := r.db.CreateLineCounter(r.processID, "spare", "plc", "SPARE", "")
	testutil.MustNoErr(t, err, "a counter no position is counted at")
	readings := func() int { return len(kindRows(t, r.db, stationlog.KindReading)) }
	before := readings()
	r.set("SPARE", 50)
	r.set("STATION", 0)
	// Both counters' first reads, not the first one's alone: a pass reads
	// them one by one (plc ListPolledLineCounters, by id), so SPARE set below
	// before its own first read would seed at 52 and write no reading.
	r.pass("the stations' first reads", 100, func() bool {
		for _, id := range []int64{bound, alone} {
			if lc, err := r.db.GetLineCounter(id); err != nil || lc.LastPollAt == nil {
				return false
			}
		}
		return true
	})
	if got := readings(); got != before {
		t.Fatalf("a first read wrote %d reading rows, want none: it seeds", got-before)
	}
	r.set("SPARE", 52)
	r.set("STATION", 4)
	r.pass("the stations' strokes", 100, func() bool { return readings() == before+2 })

	var station, spare stationlog.Reading
	var stationID int64
	for _, row := range logRows(t, r.db) {
		if row.Kind != string(stationlog.KindReading) {
			continue
		}
		var rd stationlog.Reading
		testutil.MustNoErr(t, json.Unmarshal([]byte(row.Body), &rd), "decode a reading")
		switch rd.Counter {
		case bound:
			station, stationID = rd, row.ID
		case alone:
			spare = rd
		}
	}
	if station.Value != 4 || station.Delta != 4 || station.Point != 0 {
		t.Errorf("the station's reading = %+v, want value 4, delta 4, no point", station)
	}
	if spare.Value != 52 || spare.Delta != 2 {
		t.Errorf("the spare counter's reading = %+v, want value 52, delta 2", spare)
	}
	var drawn []int64
	for _, body := range kindRows(t, r.db, stationlog.KindDraw) {
		var d stationlog.Draw
		testutil.MustNoErr(t, json.Unmarshal([]byte(body), &d), "decode a draw")
		drawn = append(drawn, d.Reading)
	}
	if len(drawn) != 1 || drawn[0] != stationID {
		t.Errorf("draws name readings %v, want exactly the station's, %d", drawn, stationID)
	}
}

// lastOf decodes the log's last row of kind into v.
func lastOf(t *testing.T, db *store.DB, kind stationlog.Kind, v any) {
	t.Helper()
	rows := kindRows(t, db, kind)
	if len(rows) == 0 {
		t.Fatalf("no %s row", kind)
	}
	testutil.MustNoErr(t, json.Unmarshal([]byte(rows[len(rows)-1]), v), "decode the last "+string(kind))
}

// TestCountedPoll_ACatchUpCarriesTheToldStampBeforeTheStop: the first read
// counted after the counter's reads failed is a catch-up: its reading and its
// draw say so, and the draw carries the seat's told stamp as the reads
// stopped (5) beside its told stamp now (9, a cart word during the stop). A
// read counted with no stop is none, and so is a jump with no stop open: the
// PLC is the truth, so a jump counts like any draw, its reading keeping the
// anomaly.
func TestCountedPoll_ACatchUpCarriesTheToldStampBeforeTheStop(t *testing.T) {
	t.Parallel()
	r := newPollRig(t)
	tell := func(seq int64) {
		_, err := r.db.TellProcessNodeSeats(r.db.DB, "PRODUCE-NODE", seq, stationlog.WordLanding, 0)
		testutil.MustNoErr(t, err, "a cart word's stamp")
	}
	tell(5)
	r.pass("three strokes", 103, func() bool { return r.count(t) == 3 })
	var rd stationlog.Reading
	lastOf(t, r.db, stationlog.KindReading, &rd)
	if rd.CatchUp != "" {
		t.Errorf("a read with no stop is a catch-up: %q", rd.CatchUp)
	}

	stopped := func() bool {
		_, ok := r.eng.stopTold.Load(countStopKey("plc", "COUNTER"))
		return ok
	}
	r.eng.PLCManager().SetTagValueForTest("plc", "COUNTER", "unreadable")
	for deadline := time.Now().Add(10 * time.Second); !stopped(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the failed read opened no stop in 10 s")
		}
		r.step()
	}
	tell(9)
	r.pass("the catch-up", 106, func() bool { return r.count(t) == 6 })
	lastOf(t, r.db, stationlog.KindReading, &rd)
	var d stationlog.Draw
	lastOf(t, r.db, stationlog.KindDraw, &d)
	if rd.CatchUp != stationlog.CatchUpFailed || d.CatchUp != stationlog.CatchUpFailed {
		t.Errorf("the read after the failure: reading %q, draw %q, want %q", rd.CatchUp, d.CatchUp, stationlog.CatchUpFailed)
	}
	if d.ToldBefore == nil || *d.ToldBefore != 5 || d.Told == nil || *d.Told != 9 {
		t.Errorf("the catch-up's draw: told before %v, told %v, want 5 and 9", d.ToldBefore, d.Told)
	}

	r.pass("past the jump", 120, func() bool { return r.count(t) == 20 })
	var jump stationlog.Draw
	var jumped stationlog.Reading
	lastOf(t, r.db, stationlog.KindDraw, &jump)
	lastOf(t, r.db, stationlog.KindReading, &jumped)
	if jump.CatchUp != "" || jump.ToldBefore != nil || jumped.CatchUp != "" {
		t.Errorf("a jump with no stop open: draw's catch-up %q, told before %v, reading's catch-up %q, want none: a jump is not a catch-up",
			jump.CatchUp, jump.ToldBefore, jumped.CatchUp)
	}
	if jumped.Anomaly != "jump" || jumped.Delta != 14 || jump.Out.Charge != 14 {
		t.Errorf("the jump's reading %+v, draw charged %d, want anomaly jump, delta 14, charged 14", jumped, jump.Out.Charge)
	}
}

// unreadable makes plc/tag fail to read and steps the poll until a read of it
// has failed and the engine keeps told stamps for its stop.
func (r *pollRig) unreadable(t *testing.T, tag string) {
	t.Helper()
	failed := make(chan struct{}, 1)
	r.eng.Events.Subscribe(func(ev Event) {
		if e, ok := ev.Payload.(CounterReadErrorEvent); ok && e.TagName == tag {
			select {
			case failed <- struct{}{}:
			default:
			}
		}
	})
	r.eng.PLCManager().SetTagValueForTest("plc", tag, "unreadable")
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, kept := r.eng.stopTold.Load(countStopKey("plc", tag)); kept && len(failed) > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("plc/%s: no failed read with its stop's told stamps kept in 10 s", tag)
		}
		r.step()
	}
}

// readPasses steps the poll until n reads of plc/tag have come in: every pass
// before the last has ended, its count with it.
func (r *pollRig) readPasses(t *testing.T, tag string, n int32) {
	t.Helper()
	var seen atomic.Int32
	r.eng.Events.Subscribe(func(ev Event) {
		if e, ok := ev.Payload.(CounterReadEvent); ok && e.TagName == tag {
			seen.Add(1)
		}
	})
	for deadline := time.Now().Add(10 * time.Second); seen.Load() < n; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("plc/%s: %d of %d reads in 10 s", tag, seen.Load(), n)
		}
		r.step()
	}
}

// tell stamps the rig's seat with a cart word's told stamp seq.
func (r *pollRig) tell(t *testing.T, seq int64) {
	t.Helper()
	_, err := r.db.TellProcessNodeSeats(r.db.DB, "PRODUCE-NODE", seq, stationlog.WordLanding, 0)
	testutil.MustNoErr(t, err, "a cart word's stamp")
}

// TestCountedPoll_AnUnchangedReadEndsTheStop: on an idle line the first read
// after a stop ends it: an unchanged read is counted, 0 strokes, writing its
// reading row with the stop's catch-up and no draw, and drops the stop's told
// stamps; the stroke after it is no catch-up, so a cart word in the idle tail
// (9) is not read as inside the stop.
func TestCountedPoll_AnUnchangedReadEndsTheStop(t *testing.T) {
	t.Parallel()
	r := newPollRig(t)
	r.tell(t, 5)
	r.unreadable(t, "COUNTER")
	draws := len(kindRows(t, r.db, stationlog.KindDraw))
	readings := len(kindRows(t, r.db, stationlog.KindReading))
	r.set("COUNTER", 100)
	r.readPasses(t, "COUNTER", 2)
	if got := len(kindRows(t, r.db, stationlog.KindReading)); got != readings+1 {
		t.Fatalf("the unchanged read after the stop wrote %d reading rows, want 1: the stop ends at it", got-readings)
	}
	var rd stationlog.Reading
	lastOf(t, r.db, stationlog.KindReading, &rd)
	if rd.CatchUp != stationlog.CatchUpFailed || rd.Delta != 0 || rd.Value != 100 {
		t.Errorf("the unchanged read after the stop: %+v, want value 100, delta 0, catch-up %q", rd, stationlog.CatchUpFailed)
	}
	if got := len(kindRows(t, r.db, stationlog.KindDraw)); got != draws {
		t.Errorf("the unchanged read wrote %d draws, want none", got-draws)
	}
	r.tell(t, 9)
	r.pass("a stroke on the idle line", 101, func() bool { return r.count(t) == 1 })
	var stroke stationlog.Reading
	var d stationlog.Draw
	lastOf(t, r.db, stationlog.KindReading, &stroke)
	lastOf(t, r.db, stationlog.KindDraw, &d)
	if stroke.CatchUp != "" || d.CatchUp != "" || d.ToldBefore != nil {
		t.Errorf("the stroke after the stop ended: reading %q, draw %q told before %v, want no catch-up", stroke.CatchUp, d.CatchUp, d.ToldBefore)
	}
}

// TestCountedPoll_ASeedEndsTheStopsToldStamps: a station counter whose reads
// failed before its first good one keeps the seats' told stamps (5) for that
// stop; its seed ends the stop and drops them, so a later stop keeps its own
// (9) and its catch-up's draw carries them.
func TestCountedPoll_ASeedEndsTheStopsToldStamps(t *testing.T) {
	t.Parallel()
	r := newPollRig(t)
	bound, err := r.db.CreateLineCounter(r.processID, "station", "plc", "STATION", "")
	testutil.MustNoErr(t, err, "the station counter")
	testutil.MustNoErr(t, r.db.SetNodeLineCounter(r.nodeID, &bound), "the seat counted at it")
	r.tell(t, 5)
	r.unreadable(t, "STATION")
	r.set("STATION", 0)
	r.pass("the station's seed", 100, func() bool {
		lc, err := r.db.GetLineCounter(bound)
		return err == nil && lc.LastPollAt != nil
	})
	r.tell(t, 9)
	r.unreadable(t, "STATION")
	draws := len(kindRows(t, r.db, stationlog.KindDraw))
	r.set("STATION", 3)
	r.pass("the station's catch-up", 100, func() bool { return len(kindRows(t, r.db, stationlog.KindDraw)) > draws })
	var d stationlog.Draw
	lastOf(t, r.db, stationlog.KindDraw, &d)
	if d.CatchUp != stationlog.CatchUpFailed || d.ToldBefore == nil || *d.ToldBefore != 9 {
		before := "none"
		if d.ToldBefore != nil {
			before = fmt.Sprint(*d.ToldBefore)
		}
		t.Errorf("the second stop's catch-up draw: catch-up %q, told before %s, want %q and 9: its own stop's stamps, not the stop the seed ended",
			d.CatchUp, before, stationlog.CatchUpFailed)
	}
}

// TestCountedPoll_EveryCountedReadDropsItsStopsToldStamps: a counted read
// with no catch-up drops any told stamps the engine kept for its tag, so no
// later stop reuses them (noteCountStop keeps a stop's first). The stamps go
// after the count's commit and before its strokes go on the bus (countRead), so
// the test waits for the strokes: the seat's count shows the commit alone.
func TestCountedPoll_EveryCountedReadDropsItsStopsToldStamps(t *testing.T) {
	t.Parallel()
	r := newPollRig(t)
	r.eng.stopTold.Store(countStopKey("plc", "COUNTER"), processes.SeatStamps{})
	var counted atomic.Int64
	r.eng.Events.SubscribeTypes(func(ev Event) {
		if d, ok := ev.Payload.(CounterDeltaEvent); ok && d.Counted {
			counted.Add(d.Delta)
		}
	}, EventCounterDelta)
	r.pass("three strokes", 103, func() bool { return counted.Load() == 3 })
	var rd stationlog.Reading
	lastOf(t, r.db, stationlog.KindReading, &rd)
	if rd.CatchUp != "" {
		t.Fatalf("the read is a catch-up (%q), want none: the pin is of a read with no stop", rd.CatchUp)
	}
	if _, kept := r.eng.stopTold.Load(countStopKey("plc", "COUNTER")); kept {
		t.Error("a counted read left the tag's stop told stamps kept")
	}
}

// catchUpDrawOf is the log's last catch-up draw of seat, decoded, with its
// body as written.
func catchUpDrawOf(t *testing.T, db *store.DB, seat int64) (stationlog.Draw, string) {
	t.Helper()
	var d stationlog.Draw
	var raw string
	for _, body := range kindRows(t, db, stationlog.KindDraw) {
		var got stationlog.Draw
		testutil.MustNoErr(t, json.Unmarshal([]byte(body), &got), "decode a draw")
		if got.Seat == seat && got.CatchUp != "" {
			d, raw = got, body
		}
	}
	if raw == "" {
		t.Fatalf("no catch-up draw of seat %d", seat)
	}
	return d, raw
}

// TestCountedPoll_ACatchUpCarriesTheSeatsCartAndCountAtTheStop: the catch-up
// draw of a seat there at the stop carries its cart (7001) and count (3) as
// the counter stopped, beside its told stamp (5), though another cart (7002,
// at 10) landed during the stop; a seat made during the stop (another part's,
// so it takes the whole stroke) carries none of the three.
func TestCountedPoll_ACatchUpCarriesTheSeatsCartAndCountAtTheStop(t *testing.T) {
	t.Parallel()
	r := newPollRig(t)
	r.tell(t, 5)
	r.pass("three strokes", 103, func() bool { return r.count(t) == 3 })
	r.unreadable(t, "COUNTER")

	rt, err := r.db.GetProcessNodeRuntime(r.nodeID)
	testutil.MustNoErr(t, err, "the seat")
	landed := int64(7002)
	testutil.MustNoErr(t, seatBind(r.db, r.nodeID, rt.ActiveClaimID, &landed, 10), "a cart landed during the stop")
	style, err := r.db.GetActiveStyleID(r.processID)
	testutil.MustNoErr(t, err, "the active style")
	late, err := r.db.CreateProcessNode(processes.NodeInput{ProcessID: r.processID, CoreNodeName: "PRODUCE-NODE-2",
		Code: "PN2", Name: "Produce Node 2", Sequence: 2, Enabled: true})
	testutil.MustNoErr(t, err, "a seat made during the stop")
	lateClaim, err := upsertClaimRetiredMode(r.db, processes.NodeClaimInput{StyleID: *style, CoreNodeName: "PRODUCE-NODE-2",
		Role: "produce", SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "WIDGET-B", UOPCapacity: 100,
		InboundSource: "EMPTY-STORAGE", InboundStaging: "PRODUCE-IN-STAGING", OutboundStaging: "PRODUCE-OUT-STAGING",
		OutboundDestination: "FILLED-STORAGE"})
	testutil.MustNoErr(t, err, "its claim")
	_, err = r.db.EnsureProcessNodeRuntime(late)
	testutil.MustNoErr(t, err, "its runtime")
	lateCart := int64(7003)
	testutil.MustNoErr(t, seatBind(r.db, late, &lateClaim, &lateCart, 0), "its cart")

	r.pass("the catch-up", 104, func() bool { return r.count(t) == 11 })
	d, raw := catchUpDrawOf(t, r.db, r.nodeID)
	if d.CartBefore != 7001 || d.CountBefore == nil || *d.CountBefore != 3 || d.ToldBefore == nil || *d.ToldBefore != 5 || d.Cart != 7002 {
		t.Errorf("the seat's catch-up draw: %s\nwant cart_before 7001, count_before 3 and told_before 5 (the seat at the stop), cart 7002 (now)", raw)
	}
	d, raw = catchUpDrawOf(t, r.db, late)
	if d.CartBefore != 0 || d.CountBefore != nil || d.ToldBefore != nil {
		t.Errorf("the catch-up draw of the seat made during the stop: %s\nwant no cart_before, count_before or told_before", raw)
	}
}

// TestCountedPoll_ACountOfZeroAtTheStopIsCarried: a seat at 0 when its counter
// stopped carries count_before 0 on its catch-up draw, not no count.
func TestCountedPoll_ACountOfZeroAtTheStopIsCarried(t *testing.T) {
	t.Parallel()
	r := newPollRig(t)
	r.unreadable(t, "COUNTER")
	r.pass("the catch-up", 102, func() bool { return r.count(t) == 2 })
	_, raw := catchUpDrawOf(t, r.db, r.nodeID)
	if !strings.Contains(raw, `"count_before":0,`) || !strings.Contains(raw, `"cart_before":7001,`) {
		t.Errorf("the catch-up draw of a seat at 0 at the stop: %s\nwant \"count_before\":0 and \"cart_before\":7001", raw)
	}
}

// TestCountedPoll_APollModeFetchThatFailsOpensTheStop: in poll mode a WarLink
// fetch that fails is a lost transport, as the stream's stall is in SSE mode:
// each counter's next pass opens its read-failed stop with the seats' told
// stamps (5), and the first read counted after WarLink answers again is a
// catch-up whose draw carries them beside the told stamp now (9, a cart word
// during the stop). The station counter read in the same pass catches up for
// the same reason: every transport loss is a stop, in poll mode as in SSE
// mode.
func TestCountedPoll_APollModeFetchThatFailsOpensTheStop(t *testing.T) {
	t.Parallel()
	wl := &pollWarLink{tags: map[string]float64{}}
	r := newPollRigOn(t, wl)
	station, err := r.db.CreateLineCounter(r.processID, "station", "plc", "STATION", "")
	testutil.MustNoErr(t, err, "a station counter")
	_, err = r.db.TellProcessNodeSeats(r.db.DB, "PRODUCE-NODE", 5, stationlog.WordLanding, 0)
	testutil.MustNoErr(t, err, "a cart word's stamp")
	r.set("STATION", 0)
	r.pass("three strokes and the station's first read", 103, func() bool {
		lc, err := r.db.GetLineCounter(station)
		return err == nil && lc.LastPollAt != nil && r.count(t) == 3
	})

	stopped := func() bool {
		for _, tag := range []string{"COUNTER", "STATION"} {
			if _, ok := r.eng.stopTold.Load(countStopKey("plc", tag)); !ok {
				return false
			}
		}
		return true
	}
	wl.down.Store(true)
	for deadline := time.Now().Add(10 * time.Second); !stopped(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("WarLink's fetches failed for 10 s and no counter's stop opened: the frozen cache was read as live")
		}
		r.step()
	}
	_, err = r.db.TellProcessNodeSeats(r.db.DB, "PRODUCE-NODE", 9, stationlog.WordLanding, 0)
	testutil.MustNoErr(t, err, "a cart word during the stop")
	wl.set("STATION", 4)
	wl.set("COUNTER", 106)
	wl.down.Store(false)
	var stationReading stationlog.Reading
	r.pass("the catch-up", 106, func() bool {
		for _, body := range kindRows(t, r.db, stationlog.KindReading) {
			var rd stationlog.Reading
			if json.Unmarshal([]byte(body), &rd) == nil && rd.Counter == station {
				stationReading = rd
			}
		}
		return r.count(t) == 6 && stationReading.Counter == station
	})
	var point stationlog.Reading
	for _, body := range kindRows(t, r.db, stationlog.KindReading) {
		var rd stationlog.Reading
		testutil.MustNoErr(t, json.Unmarshal([]byte(body), &rd), "decode a reading")
		if rd.Point != 0 {
			point = rd
		}
	}
	var d stationlog.Draw
	lastOf(t, r.db, stationlog.KindDraw, &d)
	if point.CatchUp != stationlog.CatchUpFailed || d.CatchUp != stationlog.CatchUpFailed || point.Delta != 3 {
		t.Errorf("the point's read after the failed fetches: reading %q delta %d, draw %q, want %q, 3",
			point.CatchUp, point.Delta, d.CatchUp, stationlog.CatchUpFailed)
	}
	if d.ToldBefore == nil || *d.ToldBefore != 5 || d.Told == nil || *d.Told != 9 {
		t.Errorf("the catch-up's draw: told before %v, told %v, want 5 and 9", d.ToldBefore, d.Told)
	}
	if stationReading.CatchUp != stationlog.CatchUpFailed || stationReading.Delta != 4 {
		t.Errorf("the station counter's read after the failed fetches: catch-up %q, delta %d, want %q, 4",
			stationReading.CatchUp, stationReading.Delta, stationlog.CatchUpFailed)
	}
}

// TestSeatLog_CartWordsAndCountsWriteTheirRows: a person's count writes its
// count row, a Released its leave and told rows, and a landing its told and
// bind rows, each in the write's transaction with the seat as the write left
// it ("after"). Each names who wrote it: the count its actor, the leave and
// bind the word (the landing with its order), the told row the word and the
// cart it names.
func TestSeatLog_CartWordsAndCountsWriteTheirRows(t *testing.T) {
	t.Parallel()
	eng, _ := newCountingCoverageEngine(t)
	nodeID, binID := boundNodeFixture(t, eng, "LOG-WORDS", 7301, 3)
	type row struct {
		Seat   int64            `json:"seat"`
		Cart   int64            `json:"cart"`
		Stamp  int64            `json:"stamp"`
		Word   string           `json:"word"`
		Reason string           `json:"reason"`
		By     string           `json:"by"`
		After  *stationlog.Seat `json:"after"`
	}
	last := func(kind stationlog.Kind) row {
		t.Helper()
		var r row
		lastOf(t, eng.db, kind, &r)
		return r
	}

	eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: binID, CoreNodeName: "LOG-WORDS", NewRemaining: 50, Epoch: 3, Actor: "op"})
	if r := last(stationlog.KindCount); r.Seat != nodeID || r.Cart != binID || r.After == nil || r.After.Count != 50 || r.By != "op" {
		t.Errorf("the count's row: %+v, want seat %d cart %d leaving the count 50, by op", r, nodeID, binID)
	}

	eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: binID, CoreNodeName: "LOG-WORDS", Released: true, Epoch: 3, Actor: "admin", PlacedSeq: 500})
	if r := last(stationlog.KindLeave); r.Cart != binID || r.After == nil || r.After.Cart != 0 || r.By != stationlog.WordRetire {
		t.Errorf("the Released's row: %+v, want cart %d leaving the seat empty, by %s", r, binID, stationlog.WordRetire)
	}
	if r := last(stationlog.KindTold); r.Word != stationlog.WordRetire || r.Stamp != 500 || r.Cart != binID {
		t.Errorf("the Released's told row: %+v, want %s of cart %d at stamp 500", r, stationlog.WordRetire, binID)
	}

	eng.HandleBinLanded(protocol.BinLanded{BinID: binID + 1, CoreNodeName: "LOG-WORDS", Count: 40, Epoch: 1,
		PayloadCode: "PART-A", PayloadKnown: true, PlacedSeq: 600, OrderUUID: "ORDER-LOG"})
	if r := last(stationlog.KindTold); r.Word != stationlog.WordLanding || r.Stamp != 600 || r.Cart != binID+1 {
		t.Errorf("the landing's told row: %+v, want %s of cart %d at stamp 600", r, stationlog.WordLanding, binID+1)
	}
	if r := last(stationlog.KindBind); r.Cart != binID+1 || r.After == nil || r.After.Cart != binID+1 || r.After.Count != 40 ||
		r.By != "landing ORDER-LOG" {
		t.Errorf("the landing's bind row: %+v, want cart %d leaving it bound at 40, by its order", r, binID+1)
	}
}

// TestMaterialRelease_TheCountIsARowOfTheLogTheMoveNames: the Material page's
// RELEASE writes its move's count as a count row naming the seat's cart and
// generation, in the move's transaction, and the move names the row and the
// cart. A typed count is a person's, as the count door's: the row names them;
// at a seat with the cart it sets the seat's count in that generation, before
// the row, drops the hold and lifts the stop by edge:recount, and the screens
// hear of it. At a seat with no cart it sets nothing and names no one. Untyped
// (ReleaseNodePartial, which no page sends), the count is the seat's at the
// row, setting nothing; a seat at no number writes no row; a refusing outbox
// leaves no order, no row and the seat as it was.
func TestMaterialRelease_TheCountIsARowOfTheLogTheMoveNames(t *testing.T) {
	t.Parallel()
	const (
		bin   = int64(7501)
		actor = "pat"
	)
	type countRow struct {
		stationlog.Change
		After *stationlog.Seat `json:"after"`
		at    stationlog.Ref
	}
	// setup seats the cart at generation 4 (or no cart) at count seat, with a
	// pile of held parts of WIDGET-A and the seat stopped when held is above 0,
	// and answers the log's head after the fixture's rows and the events the
	// screens hear of a seat's count.
	setup := func(t *testing.T, seat int, seated bool, held int) (*Engine, *store.DB, int64, stationlog.Ref, *[]UOPAdjustedEvent) {
		t.Helper()
		db := testEngineDB(t)
		_, nodeID, _, claimID := seedProduceNode(t, db, protocol.SwapModeTwoRobot)
		if seated {
			b := bin
			testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &claimID, &b, 4, seat), "the seat's cart")
		} else {
			_, err := db.EnsureProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "the seat")
			_, err = db.DB.Exec(`UPDATE process_node_runtime_states SET active_claim_id=?, remaining_uop_cached=?
				WHERE process_node_id=?`, claimID, seat, nodeID)
			testutil.MustNoErr(t, err, "the seat's count with no cart")
		}
		if held > 0 {
			testutil.MustNoErr(t, seatHold(db, nodeID, held, "WIDGET-A"), "the seat's pile")
			testutil.MustNoErr(t, processes.StopSeatHold(db.DB, nodeID, ""), "the seat's stop")
		}
		head, err := stationlog.Head(db.DB)
		testutil.MustNoErr(t, err, "the log's head")
		eng := testEngine(t, db)
		heard := &[]UOPAdjustedEvent{}
		eng.Events.SubscribeTypes(func(evt Event) {
			if e, ok := evt.Payload.(UOPAdjustedEvent); ok {
				*heard = append(*heard, e)
			}
		}, EventUOPAdjusted)
		return eng, db, nodeID, head, heard
	}
	// countsAfter is the count rows after head: the RELEASE's.
	countsAfter := func(t *testing.T, db *store.DB, head stationlog.Ref) []countRow {
		t.Helper()
		rows, err := db.DB.Query(`SELECT era, id, body FROM station_log WHERE kind = ? AND (era > ? OR (era = ? AND id > ?))
			ORDER BY era, id`, string(stationlog.KindCount), head.Era, head.Era, head.ID)
		testutil.MustNoErr(t, err, "read the count rows")
		defer rows.Close()
		var out []countRow
		for rows.Next() {
			var r countRow
			var body string
			testutil.MustNoErr(t, rows.Scan(&r.at.Era, &r.at.ID, &body), "scan a count row")
			testutil.MustNoErr(t, json.Unmarshal([]byte(body), &r), "decode a count row")
			out = append(out, r)
		}
		testutil.MustNoErr(t, rows.Err(), "read the count rows")
		return out
	}
	str := func(n *int) string {
		if n == nil {
			return "none"
		}
		return fmt.Sprint(*n)
	}
	for _, c := range []struct {
		name   string
		seat   int  // the seat's count before the release
		seated bool // the seat holds the cart (else none)
		held   int  // the seat's pile, stopped with it, before the release
		typed  *int // the count the person typed; nil for none
		stroke bool // a stroke lands after the page's read, before the create
		want   *int // the count the move carries and its row states; nil for none
	}{
		{"the person's count", 50, true, 0, domain.Ptr(12), false, domain.Ptr(12)},
		{"the person's count drops the hold and lifts the stop", 50, true, 9, domain.Ptr(12), false, domain.Ptr(12)},
		{"the person's count at a seat with no cart", 50, false, 9, domain.Ptr(12), false, domain.Ptr(12)},
		{"the seat's count", 50, true, 0, nil, false, domain.Ptr(50)},
		{"the seat's count keeps the hold and the stop", 50, true, 9, nil, false, domain.Ptr(50)},
		{"the seat's count at the row", 50, true, 0, nil, true, domain.Ptr(51)},
		{"a seat counted at no number", -1, true, 0, nil, false, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID, head, heard := setup(t, c.seat, c.seated, c.held)
			if c.stroke {
				_, err := db.DB.Exec(`CREATE TRIGGER a_stroke BEFORE INSERT ON orders BEGIN
					UPDATE process_node_runtime_states SET remaining_uop_cached = remaining_uop_cached + 1
					 WHERE process_node_id = ` + fmt.Sprint(nodeID) + `; END`)
				testutil.MustNoErr(t, err, "the stroke")
			}
			var err error
			if c.typed != nil {
				_, err = eng.ReleaseNodeWithRemainingUOP(nodeID, 1, *c.typed, actor)
			} else {
				_, err = eng.ReleaseNodePartial(nodeID, 1)
			}
			testutil.MustNoErr(t, err, "the Material page's RELEASE")
			moves := sentMoves(t, db)["PRODUCE-NODE"]
			if len(moves) != 1 {
				t.Fatalf("%d moves from the seat in the outbox, want the RELEASE's one", len(moves))
			}
			m := moves[0]
			// The move names the seat's cart, so Core lifts that one or refuses;
			// a seat with none names none, and Core lifts what stands there.
			wantCart := int64(0)
			if c.seated {
				wantCart = bin
			}
			if m.BinID != wantCart {
				t.Errorf("the move names bin %d (0 is none), want %d", m.BinID, wantCart)
			}
			rows := countsAfter(t, db, head)
			person := c.typed != nil && c.seated
			// The seat after the release: the person's count where it lands,
			// else the seat's own; the hold and the stop end only by it.
			seat, held := c.seat, c.held
			if c.stroke {
				seat++
			}
			if person {
				seat, held = *c.typed, 0
			}
			rt := runtimeOf(t, eng, nodeID)
			if rt.RemainingUOPCached != seat || rt.PendingUOPDelta != int64(held) || rt.HoldStopped != (held > 0) ||
				(rt.ActiveBinID != nil) != c.seated || (c.seated && (*rt.ActiveBinID != bin || rt.ActiveBinEpoch != 4)) {
				t.Errorf("the seat after the release: count %d, held %d, stopped %t, cart %v at gen %d; "+
					"want count %d, held %d, stopped %t, the cart bound %t at gen 4",
					rt.RemainingUOPCached, rt.PendingUOPDelta, rt.HoldStopped, rt.ActiveBinID, rt.ActiveBinEpoch,
					seat, held, held > 0, c.seated)
			}
			if person && c.held > 0 {
				assertDrops(t, db, protocol.HoldDropped{Reason: protocol.HoldDropNoCarrier, Qty: int64(c.held),
					PayloadCode: "WIDGET-A", Node: "PRODUCE-NODE", CalledBy: holdDropByRecount})
			} else {
				assertDrops(t, db)
			}
			wantHeard := []UOPAdjustedEvent{}
			if person {
				wantHeard = append(wantHeard, UOPAdjustedEvent{ProcessNodeID: nodeID, CoreNodeName: "PRODUCE-NODE",
					BinID: bin, NewRemaining: *c.typed, Actor: actor})
			}
			if len(*heard) != len(wantHeard) || (len(wantHeard) == 1 && ((*heard)[0].ProcessNodeID != nodeID ||
				(*heard)[0].BinID != bin || (*heard)[0].NewRemaining != *c.typed || (*heard)[0].Actor != actor)) {
				t.Errorf("the screens heard %+v, want %+v", *heard, wantHeard)
			}
			if c.want == nil {
				if m.RemainingUOP != nil || m.LogEra != 0 || m.LogID != 0 || len(rows) != 0 {
					t.Errorf("the move carries count %s at row %d/%d with %d count rows, want no count and no row",
						str(m.RemainingUOP), m.LogEra, m.LogID, len(rows))
				}
				return
			}
			if m.RemainingUOP == nil || *m.RemainingUOP != *c.want {
				t.Errorf("the move carries count %s, want %d", str(m.RemainingUOP), *c.want)
			}
			if len(rows) != 1 {
				t.Fatalf("%d count rows after the release, want its one", len(rows))
			}
			r := rows[0]
			cart, gen, by := int64(0), int64(0), ""
			if c.seated {
				cart, gen = bin, 4
			}
			if person {
				by = actor
			}
			if r.Seat != nodeID || r.Cart != cart || r.Gen != gen || r.Count == nil || *r.Count != *c.want || r.By != by {
				t.Errorf("the count row: seat %d, cart %d, gen %d, count %s, by %q; want seat %d, cart %d, gen %d, count %d, by %q",
					r.Seat, r.Cart, r.Gen, str(r.Count), r.By, nodeID, cart, gen, *c.want, by)
			}
			// The hold's drop and the stop's lift follow the count's row, as
			// the count door's do (writeCountClearingHold).
			if r.After == nil || r.After.Cart != cart || r.After.Count != seat || r.After.Held != c.held || r.After.Stopped != (c.held > 0) {
				t.Errorf("the seat after the row: %+v, want cart %d at %d holding %d, stopped %t",
					r.After, cart, seat, c.held, c.held > 0)
			}
			cleared, lifted := kindRows(t, db, stationlog.KindHoldCleared), kindRows(t, db, stationlog.KindStopLifted)
			want := 0
			if person && c.held > 0 {
				want = 1
			}
			if len(cleared) != want || len(lifted) != want {
				t.Errorf("%d hold_cleared and %d stop_lifted rows, want %d of each", len(cleared), len(lifted), want)
			} else if want == 1 {
				var hc, sl stationlog.Change
				testutil.MustNoErr(t, json.Unmarshal([]byte(cleared[0]), &hc), "decode the hold_cleared row")
				testutil.MustNoErr(t, json.Unmarshal([]byte(lifted[0]), &sl), "decode the stop_lifted row")
				if hc.Seat != nodeID || hc.Parts != int64(c.held) || hc.By != holdDropByRecount || sl.Seat != nodeID || sl.By != holdDropByRecount {
					t.Errorf("the hold_cleared row %+v and stop_lifted row %+v, want %d parts at seat %d, each by %s",
						hc, sl, c.held, nodeID, holdDropByRecount)
				}
			}
			if m.LogEra != r.at.Era || m.LogID != r.at.ID {
				t.Errorf("the move names row %d/%d, want the count row %d/%d", m.LogEra, m.LogID, r.at.Era, r.at.ID)
			}
		})
	}
	t.Run("the outbox refuses", func(t *testing.T) {
		t.Parallel()
		eng, db, nodeID, head, heard := setup(t, 50, true, 9)
		_, err := db.DB.Exec(`CREATE TRIGGER outbox_refuses BEFORE INSERT ON outbox
			BEGIN SELECT RAISE(ABORT, 'the outbox refuses'); END`)
		testutil.MustNoErr(t, err, "the outbox's refusal")
		if _, err := eng.ReleaseNodeWithRemainingUOP(nodeID, 1, 12, actor); err == nil {
			t.Error("the RELEASE answered no error with its message refused")
		}
		var orders int
		testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COUNT(*) FROM orders`).Scan(&orders), "count the orders")
		if counts := countsAfter(t, db, head); orders != 0 || len(counts) != 0 {
			t.Errorf("%d order(s) and %d count row(s) stand with no message to Core, want none: they commit together", orders, len(counts))
		}
		assertSeat(t, eng, nodeID, 50, 9, "WIDGET-A")
		if rt := runtimeOf(t, eng, nodeID); !rt.HoldStopped || len(*heard) != 0 {
			t.Errorf("the seat stopped %t and the screens heard %+v, want the stop kept and nothing heard", rt.HoldStopped, *heard)
		}
	})
}

// TestSeatLog_TheReleaseRowRecordsReleaseFullAndTheSettingsItsRuleRead: a
// RELEASE's row carries the settings of the claim a tick reads at the seat,
// whether a person pressed RELEASE FULL, the rule's outcome and the pack it
// declared the cart full at: a strict cart of pack 10 released at 7 is short,
// declared at 10 only by RELEASE FULL.
func TestSeatLog_TheReleaseRowRecordsReleaseFullAndTheSettingsItsRuleRead(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	_, nodeID, _, claimID := seedProduceNode(t, db, protocol.SwapModeTwoRobot)
	_, err := db.DB.Exec(`UPDATE payload_catalog SET uop_capacity=10 WHERE code='WIDGET-A'`)
	testutil.MustNoErr(t, err, "pack 10")
	_, err = db.DB.Exec(`UPDATE style_node_claims SET strict_pack=1 WHERE id=?`, claimID)
	testutil.MustNoErr(t, err, "the strict claim")
	bin := int64(7401)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &claimID, &bin, 1, 7), "the cart at 7")
	eng := testEngine(t, db)
	eng.SetInventoryDeltaSink(&fakeDeltaSink{db: db})
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "read the node")
	want := protocol.CountSettings{Role: protocol.ClaimRoleProduce, Pack: 10, Strict: true}
	for _, full := range []bool{false, true} {
		eng.writeReleaseCount(node, runtimeOf(t, eng, nodeID), bin, 7, false, full)
		var r stationlog.Release
		lastOf(t, db, stationlog.KindRelease, &r)
		declared := 0
		if full {
			declared = 10
		}
		if r.Cart != bin || r.Count != 7 || r.Settings != want || r.ReleaseFull != full || r.Rule != protocol.CountRuleVersion ||
			r.Out.Kind != protocol.ReleaseShort || r.Declared != declared {
			t.Errorf("RELEASE FULL %t: the row %+v, want cart %d at 7 under %+v, short, declared at %d", full, r, bin, want, declared)
		}
	}
}
