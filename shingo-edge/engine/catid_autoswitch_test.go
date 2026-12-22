// catid_autoswitch_test.go — no switch without a changeover: with none open,
// a part only one other style runs, by a person's pin, held a minute and
// counted, moves nothing, and the wrong-part item offers the changeover to
// that style; a part several styles run asks the operator instead.
package engine

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/plc"
	"shingoedge/store"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// switchRig is healthRig (A runs 1001, B 1002, each with a pin) with the monitor
// published for the poll, the process in mode and the handlers wired.
func switchRig(t *testing.T, mode string) (eng *Engine, db *store.DB, pid, a, b int64, cm *catidMonitor) {
	t.Helper()
	eng, db, pid, a, b, cm = healthRig(t, "1001")
	eng.tickMonitor.Store(cm)
	testutil.MustNoErr(t, db.SetChangeoverAutoArm(pid, mode), "mode")
	eng.wireEventHandlers()
	return eng, db, pid, a, b, cm
}

func runningStyle(t *testing.T, db *store.DB, pid int64) int64 {
	t.Helper()
	p := mustProcess(t, db, pid)
	if p.ActiveStyleID == nil {
		return 0
	}
	return *p.ActiveStyleID
}

// mirrorNode adds a consume position whose part differs between the styles:
// A claims partA there, B partB, and a cart of partA (known) holds 40.
func mirrorNode(t *testing.T, eng *Engine, pid, a, b int64, name, partA, partB string, bin int64) int64 {
	t.Helper()
	node := cartNode(t, eng, pid, a, name, partA, partA, bin)
	_, err := upsertClaimRetiredMode(eng.db, processes.NodeClaimInput{StyleID: b, CoreNodeName: name, Role: "consume",
		SwapMode: "simple", PayloadCode: partB, UOPCapacity: 100, InboundSource: "SRC"})
	testutil.MustNoErr(t, err, "B's claim at "+name)
	return node
}

// TestAutoSwitch_NeverSwitchesWithoutAChangeover: the press runs B's pinned
// part with no changeover open, held past the window and counted, in every
// mode: the process stays on A, no changeover row is written and none opens,
// no order is made, the stroke's share at the position whose part differs is
// held there, the wrong-part item offers the changeover to B, and the monitor
// says so once however often it decides again. Before, auto switched the
// process to B and wrote an auto-catid-flip row.
//
// Scar: at Hopkinsville the monitor started a changeover on a stable CATID with
// none open, and four robots went to the floor for a style with zero stock.
// With no changeover open the monitor moves nothing.
func TestAutoSwitch_NeverSwitchesWithoutAChangeover(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"auto", "prompt", "off"} {
		eng, db, pid, a, b, cm := switchRig(t, mode)
		var mu sync.Mutex
		said := 0
		eng.logFn = func(format string, args ...any) {
			if strings.Contains(fmt.Sprintf(format, args...), "nothing moves") {
				mu.Lock()
				said++
				mu.Unlock()
			}
		}
		node := mirrorNode(t, eng, pid, a, b, "N-MIRROR", "PART-A1", "PART-B1", 9731)
		st := changedTo(cm, pid, "1002", time.Now().Add(-5*time.Minute))
		if id := countedStroke(eng, pid, a); id.Kind != plc.TickOffPlan || id.StyleID != b {
			t.Fatalf("%s: stroke = %+v, want off-plan on B", mode, id)
		}
		settle(cm, pid, st, "1002", time.Now())
		tickAutoCutover(cm, pid, st, "1002", true, time.Now().Add(2*time.Minute))
		if got := runningStyle(t, db, pid); got != a {
			t.Errorf("%s: active style = %d, want A (%d): nothing switches without a changeover", mode, got, a)
		}
		rows, err := db.ListRecentProcessChangeovers(pid, 0)
		testutil.MustNoErr(t, err, "changeover rows")
		if len(rows) != 0 {
			t.Errorf("%s: changeover rows %+v, want none", mode, rows)
		}
		orders, err := db.ListActiveOrders()
		testutil.MustNoErr(t, err, "orders")
		if len(orders) != 0 {
			t.Errorf("%s: %d orders, want none: the part change orders nothing", mode, len(orders))
		}
		if got := runtimeOf(t, eng, node).RemainingUOPCached; got != 40 {
			t.Errorf("%s: the PART-A1 cart = %d, want 40: B's stroke is held there, not drawn", mode, got)
		}
		want := []ledgerLine{{"N-MIRROR", protocol.StrokeWrongPart, 1, "PART-B1", protocol.PLCPartOther}}
		if got := ledgerLines(t, db); !slices.Equal(got, want) {
			t.Errorf("%s: draws no cart took = %+v, want B's share at N-MIRROR", mode, got)
		}
		it := healthKinds(t, eng, pid)[catidKindWrongPart]
		if it.Action == nil || it.Action.Kind != catidActionStartChangeover || it.Action.ToStyleID != b {
			t.Errorf("%s: the wrong-part item %+v (action %+v), want the changeover to B", mode, it, it.Action)
		}
		mu.Lock()
		if said != 1 {
			t.Errorf("%s: the monitor said %d times that nothing moves, want once", mode, said)
		}
		mu.Unlock()
	}
}

// TestWrongPart_TheConfirmIsTheOnlyWayOutOfTheGuard: the PLC runs B's part with
// A running and no changeover open, in auto mode, a stroke counted and the
// monitor deciding every poll. After 1, 5, 10, 25 and 50 polls the process is
// still on A with no changeover row, a request at the position whose part
// differs is refused, and the wrong-part item offers the changeover to B. A
// person's changeover, the item's offer, is the way out: once it lands, the
// request there passes the guard.
func TestWrongPart_TheConfirmIsTheOnlyWayOutOfTheGuard(t *testing.T) {
	t.Parallel()
	eng, pid, a, b, nodes, cm := commonCellRig(t)
	testutil.MustNoErr(t, eng.db.SetChangeoverAutoArm(pid, "auto"), "auto")
	eng.tickMonitor.Store(cm)
	eng.cutoverPokes = make(chan int64, 64)
	eng.wireEventHandlers()
	mirror := nodes["N-MIRROR"].ID
	start := time.Now().Add(-5 * time.Minute)
	st := changedTo(cm, pid, "1002", start)
	polls := 0
	for _, n := range []int{1, 5, 10, 25, 50} {
		for ; polls < n; polls++ {
			if got := runningStyle(t, eng.db, pid); got != a {
				t.Fatalf("poll %d: active style = %d, want A (%d): nothing switches by itself", polls+1, got, a)
			}
			// Each poll's good read of B's part, fresh for its stroke and the
			// guard (the snapshot and the monitor's last good read).
			cm.snapshots.Store(pid, &catidSnapshot{value: "1002", lastOK: time.Now(), observed: set("1001", "1002")})
			cm.mu.Lock()
			st.lastOKAt = time.Now()
			cm.mu.Unlock()
			if id := countedStroke(eng, pid, a); id.Kind != plc.TickOffPlan || id.StyleID != b {
				t.Fatalf("poll %d: stroke = %+v, want off-plan on B", polls+1, id)
			}
			drainPokes(eng, cm)
			tickAutoCutover(cm, pid, st, "1002", true, start.Add(time.Duration(polls)*30*time.Second))
		}
		if got := runningStyle(t, eng.db, pid); got != a {
			t.Fatalf("after %d polls: active style = %d, want A (%d): nothing switches by itself", n, got, a)
		}
		rows, err := eng.db.ListRecentProcessChangeovers(pid, 0)
		testutil.MustNoErr(t, err, "changeover rows")
		if len(rows) != 0 {
			t.Fatalf("after %d polls: changeover rows %+v, want none", n, rows)
		}
		if _, err := eng.RequestNodeMaterial(mirror, 1); err == nil || !strings.Contains(err.Error(), "the wrong part is on the process") {
			t.Errorf("after %d polls: a request under A at N-MIRROR: %v, want the wrong-part refusal", n, err)
		}
		it := healthKinds(t, eng, pid)[catidKindWrongPart]
		if it.Action == nil || it.Action.Kind != catidActionStartChangeover || it.Action.ToStyleID != b {
			t.Errorf("after %d polls: the wrong-part item %+v (action %+v), want the changeover to B", n, it, it.Action)
		}
	}
	landOn(t, eng, pid, a, b)
	if got := runningStyle(t, eng.db, pid); got != b {
		t.Fatalf("after the confirm: active style = %d, want B (%d)", got, b)
	}
	if _, err := eng.RequestNodeMaterial(mirror, 1); err != nil && strings.Contains(err.Error(), "wrong part") {
		t.Errorf("after the confirm: a request under B at N-MIRROR: %v, want it past the guard", err)
	}
}

// monitorReads runs the monitor's read of the identity tag as its tick does
// (evaluateProcess), once per poll interval from at: each value a good read of
// it, nil a read that fails. Returns the time after the last read.
func monitorReads(eng *Engine, cm *catidMonitor, pid int64, at time.Time, values ...any) time.Time {
	for _, v := range values {
		if v == nil {
			eng.plcMgr.SetTagValueForTest("plc", "MES_Cell.CATID_01", true)
		} else {
			eng.plcMgr.SetTagValueForTest("plc", "MES_Cell.CATID_01", v)
		}
		cm.mu.Lock()
		cm.evaluateProcess(pid, cm.states[pid], at)
		cm.mu.Unlock()
		at = at.Add(plcPollInterval)
	}
	return at
}

// repeat is n copies of v.
func repeat(v any, n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = v
	}
	return out
}

// TestWrongPartItem_StandsUntilThePartReturnsOrTheConfirm: the PLC changes to
// B's part with A running and a stroke is counted on it. The wrong-part item,
// with its since and its offer of the changeover to B, stands across polls of
// reads that fail past tickIdentityFresh, the good read of B's part after them,
// and reads of no part ("0"); it clears when the PLC reads A's part again, or,
// in a second run, when the person's changeover to B lands. Before, a blind
// stretch or a read of no part took the item away, and B's part read after it
// came back as a baseline with no offer.
func TestWrongPartItem_StandsUntilThePartReturnsOrTheConfirm(t *testing.T) {
	t.Parallel()
	for _, clear := range []string{"the part returns", "the confirm"} {
		eng, _, pid, a, b, cm := switchRig(t, "off")
		cm.snapshots.Store(pid, &catidSnapshot{value: "1001", lastOK: time.Now(), observed: set("1001", "1002")})
		mirrorNode(t, eng, pid, a, b, "N-MIRROR", "PART-A1", "PART-B1", 9741)
		monitorReads(eng, cm, pid, time.Now().Add(-30*time.Second), repeat("1002", 6)...)
		at := monitorReads(eng, cm, pid, time.Now(), "1002")
		if id := countedStroke(eng, pid, a); id.Kind != plc.TickOffPlan || id.StyleID != b {
			t.Fatalf("%s: stroke = %+v, want off-plan on B", clear, id)
		}
		first := healthKinds(t, eng, pid)[catidKindWrongPart]
		if first.Since == nil || first.Action == nil || first.Action.ToStyleID != b {
			t.Fatalf("%s: the wrong-part item %+v (action %+v), want it with its since and the offer to B", clear, first, first.Action)
		}
		stands := func(when string) {
			t.Helper()
			it, ok := healthKinds(t, eng, pid)[catidKindWrongPart]
			switch {
			case !ok:
				t.Errorf("%s, %s: no wrong-part item, want it standing", clear, when)
			case it.Since == nil || !it.Since.Equal(*first.Since):
				t.Errorf("%s, %s: the item's since %v, want %v", clear, when, it.Since, first.Since)
			case it.Action == nil || it.Action.ToStyleID != b:
				t.Errorf("%s, %s: the item's action %+v, want the offer to B", clear, when, it.Action)
			case it.Data["catid"] != "1002":
				t.Errorf("%s, %s: the item's part %v, want 1002", clear, when, it.Data["catid"])
			}
		}
		at = monitorReads(eng, cm, pid, at, repeat(nil, 4)...)
		stands("reads failing inside tickIdentityFresh")
		at = monitorReads(eng, cm, pid, at.Add(tickIdentityFresh), repeat(nil, 4)...)
		stands("reads failing past tickIdentityFresh")
		at = monitorReads(eng, cm, pid, at, repeat("1002", 3)...)
		stands("B's part read again after the blind stretch")
		at = monitorReads(eng, cm, pid, at, repeat("0", 8)...)
		stands("reads of no part")
		at = monitorReads(eng, cm, pid, at, repeat("1002", 8)...)
		stands("B's part again")
		switch clear {
		case "the part returns":
			at = monitorReads(eng, cm, pid, at, repeat("1001", 8)...)
		case "the confirm":
			landOn(t, eng, pid, a, b)
		}
		monitorReads(eng, cm, pid, at.Add(tickIdentityFresh), repeat(nil, 4)...)
		if it, ok := healthKinds(t, eng, pid)[catidKindWrongPart]; ok {
			t.Errorf("%s: the wrong-part item %+v stands, want it cleared", clear, it)
		}
	}
}

// TestWrongPartItem_RelightsAfterARestart: A's part is counted, the PLC changes
// to B's part with A running, two counted reads draw the wrong part, and the
// Edge restarts with the part tag unread. The item is up on B's part with its
// since and every part from the log, through failed reads past
// tickIdentityFresh and reads of no part, and clears on A's part read or the
// changeover to B landing. With no change of part in the log it has no since,
// and its words say where its parts are counted from. A restart after A's part
// came back and counted, after the changeover landed, or on A's part run out
// after it (counted as A's) lights none. Before, a restart took the item away.
func TestWrongPartItem_RelightsAfterARestart(t *testing.T) {
	t.Parallel()
	const counter = "MES_Cell.Prod_Counter_01"
	// run is the first Edge, counted by its own poll at its point, up to the
	// second read of the wrong part; at is the monitor's next read time.
	run := func(wrong string) (eng *Engine, db *store.DB, pid, a, b int64, cm *catidMonitor, count func(float64), at time.Time) {
		eng, db, pid, a, b, cm = switchRig(t, "off")
		_, err := db.CreateReportingPoint("plc", counter, a)
		testutil.MustNoErr(t, err, "the point")
		for _, v := range []string{"1001", "1002"} {
			testutil.MustNoErr(t, db.RecordPLCCATIDObservation(pid, "plc", v), "seen "+v)
		}
		cm.snapshots.Store(pid, &catidSnapshot{value: "1001", lastOK: time.Now(), observed: set("1001", "1002")})
		if wrong != "B's part before the position" {
			mirrorNode(t, eng, pid, a, b, "N-MIRROR", "PART-A1", "PART-B1", 9741)
		}
		eng.hourlyTracker = NewHourlyTracker(db)
		mgr := plc.NewManager(db, eng.cfg.WarLink, 0, 100, &plcEmitter{bus: eng.Events, eng: eng}, nil)
		eng.plcMgr = mgr
		count = func(v float64) {
			mgr.SetTagValueForTest("plc", counter, v)
			mgr.PollPassForTest()
		}
		count(100)
		if wrong != "B's part from the first count" {
			count(101)
		}
		switch wrong {
		case "B's part", "B's part from the first count", "B's part before the position":
			monitorReads(eng, cm, pid, time.Now().Add(-30*time.Second), repeat("1002", 6)...)
			at = monitorReads(eng, cm, pid, time.Now(), "1002")
		case "A's part run out on B":
			landOn(t, eng, pid, a, b)
			at = monitorReads(eng, cm, pid, time.Now(), "1001")
		}
		if wrong == "B's part before the position" {
			count(102) // no position's part differs yet: no wrong-part draw
			mirrorNode(t, eng, pid, a, b, "N-MIRROR", "PART-A1", "PART-B1", 9741)
		}
		count(103)
		count(105)
		return eng, db, pid, a, b, cm, count, at
	}
	// restart is a second Edge on the database, its monitor primed as Start
	// primes it, its part tag unread.
	restart := func(db *store.DB) (*Engine, *catidMonitor) {
		eng := testEngine(t, db)
		eng.plcMgr = seedRigManager()
		cm := &catidMonitor{eng: eng, states: map[int64]*catidState{}}
		cm.prime()
		eng.catidMon = cm
		eng.tickMonitor.Store(cm)
		return eng, cm
	}
	for _, clear := range []string{"the part returns", "the confirm"} {
		first, db, pid, a, b, _, _, _ := run("B's part")
		before := healthKinds(t, first, pid)[catidKindWrongPart]
		if before.Since == nil || before.Data["catid"] != "1002" || before.Data["parts"] != int64(4) {
			t.Fatalf("%s, before the restart: the wrong-part item %+v, want it on 1002 with its since and 4 parts", clear, before)
		}
		eng, cm := restart(db)
		stands := func(when string) {
			t.Helper()
			it, ok := healthKinds(t, eng, pid)[catidKindWrongPart]
			switch {
			case !ok:
				t.Errorf("%s, after the restart, %s: no wrong-part item, want it up", clear, when)
			case it.Data["catid"] != "1002" || it.Data["parts"] != before.Data["parts"]:
				t.Errorf("%s, after the restart, %s: the item's part %v and parts %v, want 1002 and %v",
					clear, when, it.Data["catid"], it.Data["parts"], before.Data["parts"])
			case it.Since == nil:
				t.Errorf("%s, after the restart, %s: the item has no since, want the run's first stroke", clear, when)
			}
		}
		at := monitorReads(eng, cm, pid, time.Now(), repeat(nil, 4)...)
		stands("reads failing")
		at = monitorReads(eng, cm, pid, at.Add(tickIdentityFresh), repeat(nil, 4)...)
		stands("reads failing past tickIdentityFresh")
		at = monitorReads(eng, cm, pid, at, repeat("0", 8)...)
		stands("reads of no part")
		switch clear {
		case "the part returns":
			at = monitorReads(eng, cm, pid, at, repeat("1001", 8)...)
		case "the confirm":
			landOn(t, eng, pid, a, b)
		}
		monitorReads(eng, cm, pid, at.Add(tickIdentityFresh), repeat(nil, 4)...)
		if it, ok := healthKinds(t, eng, pid)[catidKindWrongPart]; ok {
			t.Errorf("%s, after the restart: the wrong-part item %+v stands, want it cleared", clear, it)
		}
	}
	for _, before := range []string{"A's part came back and was counted", "the changeover to B landed", "A's part run out on B"} {
		wrong := "B's part"
		if before == "A's part run out on B" {
			wrong = before
		}
		first, db, pid, a, b, cm, count, at := run(wrong)
		switch before {
		case "A's part came back and was counted":
			monitorReads(first, cm, pid, at, repeat("1001", 8)...)
			count(106)
		case "the changeover to B landed":
			landOn(t, first, pid, a, b)
		}
		eng, cm := restart(db)
		monitorReads(eng, cm, pid, time.Now(), repeat(nil, 4)...)
		if it, ok := healthKinds(t, eng, pid)[catidKindWrongPart]; ok {
			t.Errorf("restarted after %s: the wrong-part item %+v, want none", before, it)
		}
	}
	// readAt is when the read of value was read, as the item words a time.
	readAt := func(db *store.DB, value int64) string {
		var at string
		testutil.MustNoErr(t, db.QueryRow(`SELECT json_extract(body, '$.at') FROM station_log
			WHERE kind = 'reading' AND json_extract(body, '$.value') = ?`, value).Scan(&at), "the read's time")
		read, err := time.Parse(stationlog.TimeLayout, at)
		testutil.MustNoErr(t, err, "the read's time")
		return time.UnixMilli(read.UnixMilli()).Format("2006-01-02 15:04")
	}
	for _, row := range []struct {
		wrong string
		from  func(db *store.DB) string
		parts int64
	}{
		{"B's part from the first count", func(*store.DB) string { return "since the log's first count" }, 5},
		{"B's part before the position", func(db *store.DB) string { return "since " + readAt(db, 103) }, 3},
	} {
		_, db, pid, _, _, _, _, _ := run(row.wrong)
		eng, cm := restart(db)
		monitorReads(eng, cm, pid, time.Now(), repeat(nil, 4)...)
		want := fmt.Sprintf("%s, %d parts", row.from(db), row.parts)
		it, ok := healthKinds(t, eng, pid)[catidKindWrongPart]
		if !ok || it.Data["catid"] != "1002" || it.Data["parts"] != row.parts || it.Since != nil || !strings.HasPrefix(it.Detail, want) {
			t.Errorf("restarted on %s: the wrong-part item %+v (%v), want it on 1002 with no since, its detail from %q", row.wrong, it, ok, want)
		}
	}
}

// TestWrongPartItem_OffersTheChangeover: the wrong-part item offers the
// changeover to the one style whose pin holds the PLC's part, with the
// sentence that says what to do; every other wrong part keeps the item as it
// was, with no action.
func TestWrongPartItem_OffersTheChangeover(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name  string
		v     string
		setup func(t *testing.T, eng *Engine, db *store.DB, pid, a, b int64, st *catidState)
		count bool
		offer bool
		// headline is the item's headline when it offers nothing, "" not checked.
		headline string
	}{
		{name: "one pinned target", v: "1002", count: true, offer: true},
		{name: "two styles run it", v: "1002", count: true, setup: func(t *testing.T, eng *Engine, _ *store.DB, pid, _, _ int64, _ *catidState) {
			pinnedStyle(t, eng, pid, "STYLE-C", "1002")
		}},
		{name: "no style runs it", v: "1007", count: true},
		{name: "a set the catalog derived", v: "1002", count: true, setup: func(t *testing.T, _ *Engine, db *store.DB, _, _, b int64, _ *catidState) {
			testutil.MustNoErr(t, db.SetStyleExpectedCATID(b, ""), "unpin B")
			seedProduceClaim(t, db, b, "N-B", "PART-B2")
			putCatalog(t, db, 91, "PART-B2", "1002")
		}, headline: "The PLC is on 1002; the style that runs it, STYLE-B, is not pinned — pin it to offer the changeover."},
		{name: "a baseline", v: "1002", count: true, setup: func(_ *testing.T, _ *Engine, _ *store.DB, _, _, _ int64, st *catidState) {
			st.confirmedBaseline = true
		}},
		{name: "nothing counted on it", v: "1002"},
		{name: "confirmed before the latest landing", v: "1002", count: true, setup: func(_ *testing.T, eng *Engine, _ *store.DB, pid, a, _ int64, _ *catidState) {
			eng.noteLanding(pid, &a)
		}},
		{name: "a changeover open", v: "1002", count: true, setup: func(t *testing.T, eng *Engine, _ *store.DB, pid, a, _ int64, _ *catidState) {
			c := pinnedStyle(t, eng, pid, "STYLE-C", "1003")
			_, err := eng.changeoverService.Create(pid, &a, c, "test", "", nil, nil, nil)
			testutil.MustNoErr(t, err, "open A -> C")
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			eng, db, pid, a, b, cm := switchRig(t, "auto")
			mirrorNode(t, eng, pid, a, b, "N-MIRROR", "PART-A1", "PART-B1", 9741)
			st := changedTo(cm, pid, row.v, time.Now().Add(-5*time.Minute))
			if row.setup != nil {
				row.setup(t, eng, db, pid, a, b, st)
			}
			if row.count {
				countedStroke(eng, pid, a)
				countedStroke(eng, pid, a)
			}
			it, ok := healthKinds(t, eng, pid)[catidKindWrongPart]
			if !ok {
				t.Fatal("no wrong-part item")
			}
			if !row.offer {
				if it.Action != nil || strings.Contains(it.Headline, "Start a changeover") {
					t.Errorf("the item offers %+v (%q), want no action", it.Action, it.Headline)
				}
				if row.headline != "" && it.Headline != row.headline {
					t.Errorf("headline %q, want %q", it.Headline, row.headline)
				}
				return
			}
			want := "The PLC is on 1002 (STYLE-B); PROD-STYLE is active. Start a changeover to STYLE-B."
			if it.Headline != want {
				t.Errorf("headline %q, want %q", it.Headline, want)
			}
			// Waits: this rig's Core has not been heard.
			if it.Action == nil || *it.Action != (CatidHealthAction{Kind: catidActionStartChangeover, ToStyleID: b, ToStyleName: "STYLE-B", Waits: true}) {
				t.Errorf("action %+v, want the changeover to STYLE-B", it.Action)
			}
		})
	}
}

// TestAutoSwitch_AmbiguousPrompts: a part two styles run is held, not switched
// to either; in auto the change prompt asks, naming both. Before, auto asked
// nothing.
func TestAutoSwitch_AmbiguousPrompts(t *testing.T) {
	t.Parallel()
	eng, db, pid, a, _, cm := switchRig(t, "auto")
	pinnedStyle(t, eng, pid, "STYLE-C", "1002")
	var prompts []CATIDChangePromptEvent
	eng.Events.SubscribeTypes(func(evt Event) {
		if p, ok := evt.Payload.(CATIDChangePromptEvent); ok {
			prompts = append(prompts, p)
		}
	}, EventCATIDChangePrompt)
	st := changedTo(cm, pid, "1002", time.Now().Add(-5*time.Minute))
	if id := countedStroke(eng, pid, a); id.Kind != plc.TickHeld {
		t.Fatalf("stroke = %+v, want held: two styles run 1002", id)
	}
	settle(cm, pid, st, "1002", time.Now())
	if got := runningStyle(t, db, pid); got != a {
		t.Fatalf("active style = %d, want A: an ambiguous part switches nothing", got)
	}
	if len(prompts) != 1 || len(prompts[0].Candidates) != 2 || prompts[0].HasTarget {
		t.Fatalf("prompts = %+v, want one naming both candidates", prompts)
	}
}

// sixStrokes counts six strokes the way the poll and the monitor take them,
// each stroke's pokes handed over and a tick after it, then one more poke (a
// landing or a terminal transition elsewhere on the process) and its tick.
func sixStrokes(eng *Engine, cm *catidMonitor, pid, pointStyle int64, st *catidState, v string, start time.Time) {
	for i := 0; i < 6; i++ {
		countedStroke(eng, pid, pointStyle)
		drainPokes(eng, cm)
		tickAutoCutover(cm, pid, st, v, true, start.Add(time.Duration(61+i)*time.Second))
	}
	cm.notePoke(pid)
	tickAutoCutover(cm, pid, st, v, true, start.Add(70*time.Second))
}

// TestAutoSwitch_SixHeldStrokesRaiseOnePrompt: a part two styles run, counted
// six times, raises the change prompt once, and another poke on the same
// value raises nothing more. Before, every held stroke poked the monitor and
// every decision raised the prompt again.
func TestAutoSwitch_SixHeldStrokesRaiseOnePrompt(t *testing.T) {
	t.Parallel()
	eng, _, pid, a, _, cm := switchRig(t, "auto")
	eng.cutoverPokes = make(chan int64, 64)
	pinnedStyle(t, eng, pid, "STYLE-C", "1002")
	prompts := 0
	eng.Events.SubscribeTypes(func(evt Event) {
		if _, ok := evt.Payload.(CATIDChangePromptEvent); ok {
			prompts++
		}
	}, EventCATIDChangePrompt)
	st := changedTo(cm, pid, "1002", time.Now().Add(-5*time.Minute))
	start := time.Now()
	settle(cm, pid, st, "1002", start)
	sixStrokes(eng, cm, pid, a, st, "1002", start)
	if prompts != 1 {
		t.Errorf("prompts after six held strokes and another poke = %d, want 1", prompts)
	}
}
