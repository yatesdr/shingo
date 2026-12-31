// catid_attribute_test.go — a counted tick is attributed to the style that
// runs the part the PLC reported, read from the monitor's snapshot.
package engine

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/plc"
	"shingoedge/store"
	"shingoedge/store/counters"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// attributeRig is healthRig with the monitor published for the poll, its
// snapshot on live with a fresh good read, and observed values.
func attributeRig(t *testing.T, live string, observed ...string) (eng *Engine, pid, a, b int64, cm *catidMonitor) {
	t.Helper()
	eng, _, pid, a, b, cm = healthRig(t, live)
	obs := map[string]struct{}{}
	for _, v := range observed {
		obs[v] = struct{}{}
	}
	cm.snapshots.Store(pid, &catidSnapshot{value: live, lastOK: time.Now(), observed: obs})
	goodForTheTest(cm, pid)
	eng.tickMonitor.Store(cm)
	return eng, pid, a, b, cm
}

// goodForTheTest keeps the monitor's last good read of the part good however
// slow the machine is: a read is fresh for 5 s of the wall's clock
// (tickIdentityFresh), and no loop runs in a rig to read it again. Both of the
// monitor's records say when it was: the state (liveCATID) and the snapshot.
func goodForTheTest(cm *catidMonitor, pid int64) {
	later := time.Now().Add(time.Hour)
	cm.mu.Lock()
	if st := cm.states[pid]; st != nil && !st.lastOKAt.IsZero() {
		st.lastOKAt = later
	}
	cm.mu.Unlock()
	if s, ok := cm.snapshot(pid); ok && !s.lastOK.IsZero() {
		good := *s
		good.lastOK = later
		cm.snapshots.Store(pid, &good)
	}
}

// onPart puts the monitor on v, confirmed as a change at confirmedAt, and
// publishes it through the monitor's own read, with observed already seen.
func onPart(cm *catidMonitor, pid int64, v string, confirmedAt time.Time, observed ...string) *catidState {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	st := cm.states[pid]
	st.seenValue, st.lastConfirmed, st.confirmedAt, st.confirmedBaseline = true, v, confirmedAt, false
	cm.snapshots.Store(pid, &catidSnapshot{observed: set(observed...)})
	cm.publishRead(pid, st, time.Now(), true)
	return st
}

// TestTick_RunOutAfterAnEarlyCutoverIsTheOutgoingPart: A → B is completed by
// "Mark as running" while the PLC still reports A's part. A run-out stroke is
// today's under A on both sides of the landing: B's cart, of
// another part, takes none of it and lands at its full count, and the strokes
// are logged at the position; the process stays on B. Before, the stroke
// after the landing was today's under B and prepaid B's cart.
func TestTick_RunOutAfterAnEarlyCutoverIsTheOutgoingPart(t *testing.T) {
	t.Parallel()
	eng, db, pid, nodeID, from, to := runOutRig(t)
	testutil.MustNoErr(t, db.SetStyleExpectedCATID(from, "1001"), "pin A")
	testutil.MustNoErr(t, db.SetStyleExpectedCATID(to, "1002"), "pin B")
	cm := &catidMonitor{eng: eng, states: map[int64]*catidState{
		pid: {processName: "CO-PROC", plcName: "plc", tagName: "MES_Cell.CATID_01"},
	}}
	eng.catidMon = cm
	eng.tickMonitor.Store(cm)
	onPart(cm, pid, "1001", time.Now().Add(-5*time.Minute), "1001", "1002")
	testutil.MustNoErr(t, eng.carrierLeft(nodeID, runOutNode), "A's cart lifted")
	landCart(t, eng, nodeID, 9102, "PART-NEW", 40)

	if id := strokeAt(eng, pid, from, 2); id.Kind != plc.TickToday || id.StyleID != from {
		t.Fatalf("before the cutover: attribution %+v, want today under A", id)
	}
	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != 40 {
		t.Fatalf("B's cart before the cutover = %d, want 40: a stroke of A's part does not draw it", got)
	}
	testutil.MustNoErr(t, eng.SetProcessActiveStyle(pid, &to), "mark B as running")
	id := strokeAt(eng, pid, to, 2)
	if id.Kind != plc.TickToday || id.StyleID != from {
		t.Errorf("after the landing: attribution %+v, want today under A, the style running out", id)
	}
	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != 40 {
		t.Errorf("B's cart after a run-out stroke past the landing = %d, want 40 (never pre-paid)", got)
	}
	n := 0
	for _, d := range drawsAt(t, eng.db, nodeID) {
		if d.Out.Kind == protocol.StrokeNoCart {
			n += d.Out.Logged
		}
	}
	if n != 4 {
		t.Errorf("logged at the position = %d, want 4: no cart of A's part stands there", n)
	}
	if p := mustProcess(t, db, pid); p.ActiveStyleID == nil || *p.ActiveStyleID != to {
		t.Errorf("active style = %v, want B (%d)", p.ActiveStyleID, to)
	}
}

// startedRig is a process counted by its own poll at plc/MES_Cell.Prod_Counter_01,
// its part read from CATID_01, on style A (1001) beside B (1002), both parts
// seen before: one position whose part differs, A's cart at 40 on it. on is
// the PLC's part; start starts a station on the database as cmd does, stopping
// the one before it.
type startedRig struct {
	t               *testing.T
	db              *store.DB
	eng             *Engine
	poll            *clock.Manual
	pid, node, a, b int64
	on              string
	counter         float64
}

func newStartedRig(t *testing.T) *startedRig {
	t.Helper()
	db := testEngineDB(t)
	pid, node, a, b, claimA, _ := seedChangeoverScenario(t, db)
	testutil.MustNoErr(t, db.SetProcessCounter(pid, "plc", "MES_Cell.Prod_Counter_01", true, "", false), "the counter")
	testutil.MustNoErr(t, seatBind(db, node, &claimA, new(int64(9101)), 40), "A's cart")
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(node, "PART-OLD", true, "test"), "the cart is A's part")
	testutil.MustNoErr(t, db.SetStyleExpectedCATID(a, "1001"), "pin A")
	testutil.MustNoErr(t, db.SetStyleExpectedCATID(b, "1002"), "pin B")
	for _, v := range []string{"1002", "1001"} {
		_, err := db.Exec(`INSERT INTO plc_catid_observations (process_id, plc_name, catid, first_seen, last_seen)
			VALUES (?, 'plc', ?, datetime('now', '-9 days'), datetime('now', '-8 days'))`, pid, v)
		testutil.MustNoErr(t, err, "seen "+v)
	}
	r := &startedRig{t: t, db: db, pid: pid, node: node, a: a, b: b, on: "1001", counter: 100}
	r.start()
	r.pass(func() bool { return production(t, db, pid).LastPollAt != nil })
	return r
}

// start stops the station running, if any, and starts one, up to its monitor's
// first read of the PLC's part.
func (r *startedRig) start() {
	r.t.Helper()
	if r.eng != nil {
		r.eng.Stop()
	}
	r.poll = clock.NewManual(time.Now())
	r.eng = New(Config{AppConfig: &config.Config{StationUID: "edge.a", Counter: config.CounterConfig{JumpThreshold: 1000}},
		DB: r.db, PollClock: r.poll})
	r.eng.Start()
	r.t.Cleanup(r.eng.Stop)
	r.eng.plcMgr.SetTagValueForTest("plc", "MES_Cell.Prod_Counter_01", r.counter)
	r.reads(r.on)
}

// reads puts the PLC on v and waits for the monitor to confirm it.
func (r *startedRig) reads(v string) {
	r.t.Helper()
	r.on = v
	r.eng.plcMgr.SetTagValueForTest("plc", "MES_Cell.CATID_01", v)
	r.until("the monitor on "+v, func() bool {
		s, ok := r.eng.catidMon.snapshot(r.pid)
		return ok && !s.lastOK.IsZero() && s.value == v
	})
}

// until waits up to 10 s of the wall clock for done: a change of part is
// confirmed after plcEdgeDebounce.
func (r *startedRig) until(what string, done func() bool) {
	r.t.Helper()
	for end := time.Now().Add(10 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatalf("%s: not in 10 s", what)
		}
	}
}

// pass steps the counter poll until done.
func (r *startedRig) pass(done func() bool) {
	r.t.Helper()
	r.until("the counter poll", func() bool {
		if done() {
			return true
		}
		r.poll.Advance(config.DefaultPollRate)
		return done()
	})
}

// stroke counts n parts and is the position's draw of them.
func (r *startedRig) stroke(n int) stationlog.Draw {
	r.t.Helper()
	before := len(drawsAt(r.t, r.db, r.node))
	r.counter += float64(n)
	r.eng.plcMgr.SetTagValueForTest("plc", "MES_Cell.Prod_Counter_01", r.counter)
	r.pass(func() bool { return len(drawsAt(r.t, r.db, r.node)) > before })
	return drawsAt(r.t, r.db, r.node)[before]
}

// TestTick_ARunOutOutlastsARestart: A -> B is cut over while the PLC still
// reports A's part, and the station stops in the run-out and starts again. A
// stroke of A's part is A's as it was before the stop, and draws A's cart
// where one still stands, after one start or several.
func TestTick_ARunOutOutlastsARestart(t *testing.T) {
	t.Parallel()
	for name, land := range map[string]func(r *startedRig){
		"a changeover cut over":   func(r *startedRig) { landOn(r.t, r.eng, r.pid, r.a, r.b) },
		"a switch, no changeover": func(r *startedRig) { testutil.MustNoErr(r.t, r.eng.SetProcessActiveStyle(r.pid, &r.b), "switch") },
		"the station twice down":  func(r *startedRig) { landOn(r.t, r.eng, r.pid, r.a, r.b); r.start() },
		"a START after it cancelled": func(r *startedRig) {
			landOn(r.t, r.eng, r.pid, r.a, r.b)
			id, err := r.eng.changeoverService.Create(r.pid, &r.b, r.a, "test", "", nil, nil, nil)
			testutil.MustNoErr(r.t, err, "a START back to A")
			testutil.MustNoErr(r.t, r.db.UpdateProcessChangeoverState(id, domain.ChangeoverCancelled), "cancelled")
			testutil.MustNoErr(r.t, r.db.SetTargetStyle(r.pid, nil), "no target")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newStartedRig(t)
			land(r)
			charged := func(when string, n, left int) {
				t.Helper()
				d := r.stroke(n)
				if got := runtimeOf(t, r.eng, r.node).RemainingUOPCached; got != left || d.Out.Kind != protocol.StrokeCharged || d.Cart != 9101 {
					t.Errorf("%s: %d strokes of the part running out are %s (the PLC's part read as %s) and A's cart 9101 holds %d, want charged and %d",
						when, n, d.Out.Kind, d.In.PLCPart, got, left)
				}
			}
			charged("before the restart", 2, 38)
			r.start()
			charged("after the restart", 3, 35)
		})
	}
}

// TestTick_ARestartMakesNoRunOut: a stroke of A's part with B running is the
// wrong part, before a restart and after it, when the PLC has been on B's part
// since the landing or at it, when it changed while the station was down, and
// when A -> B never landed. A stroke of B's part is B's.
// cost: 6 leaves, each its own Edge and database, stopped and started, and each change of part waits out the
// monitor's debounce: what the monitor reads back at a start is only in a real start.
func TestTick_ARestartMakesNoRunOut(t *testing.T) {
	t.Parallel()
	wrong := func(r *startedRig) {
		r.t.Helper()
		if d := r.stroke(2); d.Out.Kind != protocol.StrokeWrongPart {
			r.t.Errorf("before the restart 2 strokes are %s, want %s", d.Out.Kind, protocol.StrokeWrongPart)
		}
	}
	for name, c := range map[string]struct {
		before func(r *startedRig)
		part   string
		want   protocol.StrokeKind
	}{
		"the PLC went to B's part and back": {func(r *startedRig) {
			landOn(r.t, r.eng, r.pid, r.a, r.b)
			r.reads("1002")
			r.reads("1001")
			wrong(r)
		}, "PART-OLD", protocol.StrokeWrongPart},
		"the check closed on A's part, then B's and back": {func(r *startedRig) {
			co := landOn(r.t, r.eng, r.pid, r.a, r.b)
			r.reads("1002")
			r.reads("1001")
			testutil.MustNoErr(r.t, r.db.SetChangeoverEndCATID(co, "1001"), "the check's own record")
			wrong(r)
		}, "PART-OLD", protocol.StrokeWrongPart},
		"the PLC on B's part at the landing": {func(r *startedRig) {
			r.reads("1002")
			landOn(r.t, r.eng, r.pid, r.a, r.b)
			r.reads("1001")
			wrong(r)
		}, "PART-OLD", protocol.StrokeWrongPart},
		"the part changed while the station was down": {func(r *startedRig) {
			r.reads("1002")
			landOn(r.t, r.eng, r.pid, r.a, r.b)
			r.eng.Stop()
			r.on = "1001"
		}, "PART-OLD", protocol.StrokeWrongPart},
		"nothing landed": {func(r *startedRig) {
			testutil.MustNoErr(r.t, r.db.SetActiveStyle(r.pid, &r.b), "B running, by no row")
		}, "PART-OLD", protocol.StrokeWrongPart},
		"the PLC on B's part": {func(r *startedRig) {
			landOn(r.t, r.eng, r.pid, r.a, r.b)
			r.reads("1002")
		}, "PART-NEW", protocol.StrokeNoCart},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newStartedRig(t)
			c.before(r)
			r.start()
			if d := r.stroke(3); d.Out.Kind != c.want || d.In.Part != c.part {
				t.Errorf("after the restart 3 strokes are %s of %s, want %s of %s", d.Out.Kind, d.In.Part, c.want, c.part)
			}
			if got := runtimeOf(t, r.eng, r.node).RemainingUOPCached; got != 40 {
				t.Errorf("A's cart after them = %d, want 40", got)
			}
		})
	}
}

// TestTick_ARunOutOutlastsATrackerStartedOver: in the run-out after a landing
// the monitor's tracker starts over, on a part tag unread past
// tickIdentityFresh or on an edit of the process's counter. The part it reads
// first is the one that stood at the landing, so it is still running out.
func TestTick_ARunOutOutlastsATrackerStartedOver(t *testing.T) {
	t.Parallel()
	for name, over := range map[string]func(eng *Engine, cm *catidMonitor, pid int64, at time.Time){
		"the part tag unread": func(eng *Engine, cm *catidMonitor, pid int64, at time.Time) {
			monitorReads(eng, cm, pid, at.Add(tickIdentityFresh+time.Second), nil)
		},
		"the counter edited": func(_ *Engine, cm *catidMonitor, pid int64, _ time.Time) { cm.reprime(pid) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eng, _, pid, a, b, cm := switchRig(t, "off")
			cm.snapshots.Store(pid, &catidSnapshot{observed: set("1001", "1002")})
			monitorReads(eng, cm, pid, time.Now(), "1001")
			landOn(t, eng, pid, a, b)
			at := time.Now()
			over(eng, cm, pid, at)
			monitorReads(eng, cm, pid, at.Add(tickIdentityFresh+2*time.Second), "1001")
			if id := strokeAt(eng, pid, b, 1); id.Kind != plc.TickToday || id.StyleID != a {
				t.Errorf("a stroke of the part running out: %+v, want today under A (%d)", id, a)
			}
		})
	}
}

// TestTick_FirstStrokeAfterAnOutageIsThePartReadNow: the identity tag goes
// unreadable while the PLC is on A's part, the process is marked running on B
// during the outage, and the tag comes back on B's part. The first stroke after
// it is B's: the tracker forgot A's part once the outage passed
// tickIdentityFresh, so the read that ends it is a fresh baseline, not a change
// debounced against A (TestApplyCatidEdge_OutageForgetsAndRebaselines). Scar:
// HOP P400, that stroke carried the PLC counter's whole reset delta and was
// booked as today's under A, the style running out.
func TestTick_FirstStrokeAfterAnOutageIsThePartReadNow(t *testing.T) {
	t.Parallel()
	eng, db, pid, _, from, to := runOutRig(t)
	testutil.MustNoErr(t, db.SetStyleExpectedCATID(from, "1001"), "pin A")
	testutil.MustNoErr(t, db.SetStyleExpectedCATID(to, "1002"), "pin B")
	cm := &catidMonitor{eng: eng, states: map[int64]*catidState{
		pid: {processName: "CO-PROC", plcName: "plc", tagName: "MES_Cell.CATID_01"},
	}}
	eng.catidMon = cm
	eng.tickMonitor.Store(cm)
	st := onPart(cm, pid, "1001", time.Now().Add(-21*time.Hour), "1001", "1002")
	// read runs one monitor read as the tick does (evaluateProcess): the edge,
	// then the snapshot on a good read.
	read := func(v string, ok bool, at time.Time) {
		cm.mu.Lock()
		defer cm.mu.Unlock()
		confirmed, _ := applyCatidEdge(st, v, ok, at)
		if ok {
			cm.publishRead(pid, st, at, confirmed)
		}
	}
	now := time.Now()
	cm.mu.Lock()
	st.lastOKAt = now.Add(-20 * time.Hour) // the last good read, before the outage
	cm.mu.Unlock()
	read("", false, now.Add(-time.Second))
	testutil.MustNoErr(t, eng.SetProcessActiveStyle(pid, &to), "mark B as running during the outage")
	read("1002", true, now)

	if id := strokeAt(eng, pid, to, 2583); id.StyleID != to {
		t.Errorf("first stroke after the outage: attribution %+v, want style B (%d), the part read now", id, to)
	}
}

// TestTick_NoIdentityAttributesAsToday: with no monitor, or a process it does
// not hold, every tick is its point's style, as before the part was read.
func TestTick_NoIdentityAttributesAsToday(t *testing.T) {
	t.Parallel()
	eng, pid, a, _, cm := attributeRig(t, "1002")
	want := plc.TickIdentity{StyleID: a, Kind: plc.TickToday}
	eng.tickMonitor.Store(nil)
	if got := eng.attributeTick(pid, a); got != want {
		t.Errorf("no monitor: %+v, want %+v", got, want)
	}
	eng.tickMonitor.Store(cm)
	cm.forget(pid)
	if got := eng.attributeTick(pid, a); got != want {
		t.Errorf("a process the monitor does not hold: %+v, want %+v", got, want)
	}
}

// TestTick_IdentityNoneAttributesAsToday: identity "none" primes no state, so
// the tick is the point's style.
func TestTick_IdentityNoneAttributesAsToday(t *testing.T) {
	t.Parallel()
	eng, pid, a, _, cm := attributeRig(t, "1002")
	testutil.MustNoErr(t, eng.db.SetProcessCounter(pid, "plc", "MES_Cell.Prod_Counter_01", true, "", true), "identity none")
	cm.reprime(pid)
	if got := eng.attributeTick(pid, a); got.StyleID != a || got.Kind != plc.TickToday || got.CATID != "" {
		t.Errorf("identity none: %+v, want the point's style, today, no part", got)
	}
}

// TestTick_StaleIdentityFallsBackToToday: a last good read older than 5 s says
// nothing about this stroke.
func TestTick_StaleIdentityFallsBackToToday(t *testing.T) {
	t.Parallel()
	eng, pid, a, _, cm := attributeRig(t, "1002")
	cm.snapshots.Store(pid, &catidSnapshot{value: "1002", lastOK: time.Now().Add(-6 * time.Second)})
	if got := eng.attributeTick(pid, a); got != (plc.TickIdentity{StyleID: a, Kind: plc.TickToday}) {
		t.Errorf("stale read: %+v, want today with no part", got)
	}
}

// TestAttributeCATID_TheRule walks the rule's rows on the pure function.
func TestAttributeCATID_TheRule(t *testing.T) {
	t.Parallel()
	const point, a, tg, s1, s2 = 9, 1, 2, 3, 4
	sets := []styleCATIDEntry{
		{ID: a, Set: set("1001", "1009"), Active: true},
		{ID: tg, Set: set("1002", "1009"), Target: true},
		{ID: s1, Set: set("1003", "1005")},
		{ID: s2, Set: set("1005")},
	}
	proven := set("1001")
	for _, c := range []struct {
		name       string
		v          string
		observed   map[string]struct{}
		sets       []styleCATIDEntry
		runningOut int64
		want       plc.TickIdentity
	}{
		{"active's part", "1001", proven, sets, 0, plc.TickIdentity{StyleID: a, CATID: "1001", Kind: plc.TickToday}},
		{"shared with the target is the active's", "1009", proven, sets, 0, plc.TickIdentity{StyleID: a, CATID: "1009", Kind: plc.TickToday}},
		{"the target's", "1002", proven, sets, 0, plc.TickIdentity{StyleID: tg, CATID: "1002", Kind: plc.TickTarget}},
		{"one other style's, proven", "1003", proven, sets, 0, plc.TickIdentity{StyleID: s1, CATID: "1003", Kind: plc.TickOffPlan}},
		{"several styles', proven", "1005", proven, sets, 0, plc.TickIdentity{StyleID: point, CATID: "1005", Kind: plc.TickHeld}},
		{"no style's, proven", "1007", proven, sets, 0, plc.TickIdentity{StyleID: point, CATID: "1007", Kind: plc.TickHeld}},
		{"one other style's, unproven", "1003", set("-1"), sets, 0, plc.TickIdentity{StyleID: point, CATID: "1003", Kind: plc.TickToday}},
		{"the active's set empty", "1003", proven, []styleCATIDEntry{{ID: a, Active: true}, sets[2]}, 0,
			plc.TickIdentity{StyleID: point, CATID: "1003", Kind: plc.TickToday}},
		{"the running-out style's part", "1003", proven, sets, s1, plc.TickIdentity{StyleID: s1, CATID: "1003", Kind: plc.TickToday}},
		{"shared by the running-out style", "1005", proven, sets, s2, plc.TickIdentity{StyleID: s2, CATID: "1005", Kind: plc.TickToday}},
		{"another style's, a style running out", "1003", proven, sets, s2, plc.TickIdentity{StyleID: s1, CATID: "1003", Kind: plc.TickOffPlan}},
	} {
		if got := attributeCATID(c.v, point, c.sets, c.observed, c.runningOut); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// TestTick_TargetCATIDChargesAnIncomingOnlyNode: mid-changeover, a stroke the
// PLC made on the target's part is the target's: a position only the target
// claims is charged. Before, the poll stamped the point's style and the walk
// did not charge it.
func TestTick_TargetCATIDChargesAnIncomingOnlyNode(t *testing.T) {
	t.Parallel()
	eng, pid, a, b, _ := attributeRig(t, "1002", "1001")
	eng.wireEventHandlers()
	nodeID, err := eng.db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: "TO-ONLY", Code: "TO-ONLY", Name: "TO-ONLY", Enabled: true})
	testutil.MustNoErr(t, err, "node")
	claimID, err := upsertClaimRetiredMode(eng.db, processes.NodeClaimInput{StyleID: b, CoreNodeName: "TO-ONLY", Role: "consume",
		SwapMode: "simple", PayloadCode: "PART-NEW", UOPCapacity: 100, InboundSource: "SRC"})
	testutil.MustNoErr(t, err, "claim")
	_, err = eng.db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "runtime")
	testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBin(nodeID, &claimID, new(int64(9401)), 40), "a cart")
	_, err = eng.changeoverService.Create(pid, &a, b, "test", "", nil, nil, nil)
	testutil.MustNoErr(t, err, "open a changeover to B")

	em := &plcEmitter{bus: eng.Events, eng: eng}
	id := em.AttributeTick(pid, a)
	if id.Kind != plc.TickTarget || id.StyleID != b {
		t.Fatalf("attribution = %+v, want target B", id)
	}
	countStrokes(eng, CounterDeltaEvent{ProcessID: pid, StyleID: id.StyleID, CATID: id.CATID, Kind: id.Kind, Delta: 1})
	if got := runtimeOf(t, eng, nodeID).RemainingUOPCached; got != 39 {
		t.Errorf("incoming-only cart = %d, want 39", got)
	}
}

// TestWalk_TargetTickBeforeTheLiftIsLogged — read with
// TestRegression_TickDuringChangeoverRunout and
// TestRegression_ChangeoverDoesNotCarryUOPAcrossStyles: at a node both styles
// claim, a stroke attributed to the target before the outgoing cart's lift
// draws the target's part, which that cart is not: it is logged at the
// position, and the outgoing cart and Core's record of it are
// untouched. Before, it was charged to the outgoing cart, stamped with its
// resident part, and Core accepted it.
func TestWalk_TargetTickBeforeTheLiftIsLogged(t *testing.T) {
	t.Parallel()
	eng, _, pid, nodeID, _, to := runOutRig(t)
	sink := eng.deltaSink().(*fakeDeltaSink)
	mark := len(sink.binCalls)
	tickConsume(eng, pid, to, 1)
	if s := seatDrawn(t, eng, nodeID); s.cart != 17 || s.hold != 0 || s.logged != 1 {
		t.Errorf("outgoing cart after a target stroke = %d, hold %d, logged %d; want 17, none, 1 logged",
			s.cart, s.hold, s.logged)
	}
	if len(sink.binCalls) != mark {
		t.Errorf("deltas = %+v, want none: the outgoing cart is not drawn", sink.binCalls[mark:])
	}
}

// TestHourly_CountsUnderTheAttributedStyle: hourly counts the stroke under the
// style the part attributed it to.
func TestHourly_CountsUnderTheAttributedStyle(t *testing.T) {
	t.Parallel()
	eng, pid, a, b, _ := attributeRig(t, "1002", "1001")
	eng.wireEventHandlers()
	_, err := eng.changeoverService.Create(pid, &a, b, "test", "", nil, nil, nil)
	testutil.MustNoErr(t, err, "open a changeover to B")
	em := &plcEmitter{bus: eng.Events, eng: eng}
	id := em.AttributeTick(pid, a)
	countStrokes(eng, CounterDeltaEvent{ProcessID: pid, StyleID: id.StyleID, CATID: id.CATID, Kind: id.Kind, Delta: 3})
	bucket := counters.HourBucket(time.Now())
	rows, err := eng.db.ListHourlyCounts(pid, b, bucket-3600, bucket+3600)
	testutil.MustNoErr(t, err, "hourly")
	n := int64(0)
	for _, r := range rows {
		n += r.Delta
	}
	if n != 3 {
		t.Errorf("hourly under B = %d (%+v), want 3", n, rows)
	}
}

// TestTickIdentity_NeverTakesTheMonitorLock: the poll attributes while the
// monitor holds its lock (a slow tick, a stalled DB read): it must not wait.
func TestTickIdentity_NeverTakesTheMonitorLock(t *testing.T) {
	t.Parallel()
	eng, pid, a, _, cm := attributeRig(t, "1001")
	cm.mu.Lock()
	defer cm.mu.Unlock()
	done := make(chan plc.TickIdentity, 1)
	go func() { done <- eng.attributeTick(pid, a) }()
	select {
	case got := <-done:
		if got.StyleID != a {
			t.Errorf("attribution under the held lock = %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the poll's attribution waited on the monitor's lock")
	}
}
