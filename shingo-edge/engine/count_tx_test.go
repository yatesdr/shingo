package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/plc"
	"shingoedge/store"
	"shingoedge/store/catalog"
	"shingoedge/store/counters"
	"shingoedge/store/lineside"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
	"shingoedge/uop"
)

// killRig is an engine, not started, on a produce seat whose process the PLC
// tag plc/COUNTER counts, its point read once at 100; with cart, cart 7001 at
// 0 is at the seat, else none. Its database counts statements, so a test can
// fail or panic any one of them (QueryCounter.SetFault); a PLC manager of its
// own, not started, runs the passes on the test's goroutine
// (PollPassForTest), so every statement is the pass's.
type killRig struct {
	eng     *Engine
	mgr     *plc.Manager
	db      *store.DB
	counter *store.QueryCounter
	sink    *fakeDeltaSink
	nodeID  int64
}

func newKillRig(t *testing.T, cart bool) *killRig {
	t.Helper()
	return newKillRigAt(t, func(t *testing.T, db *store.DB) (processID, nodeID int64) {
		processID, nodeID, _, claimID := seedProduceNode(t, db, protocol.SwapModeTwoRobot)
		var bin *int64
		if cart {
			bin = new(int64(7001))
		}
		testutil.MustNoErr(t, seatBind(db, nodeID, &claimID, bin, 0), "the seat")
		return processID, nodeID
	})
}

// newKillRigAt is newKillRig at the process and seat that seat makes.
func newKillRigAt(t *testing.T, seat func(t *testing.T, db *store.DB) (processID, nodeID int64)) *killRig {
	t.Helper()
	db, counter := testEngineDBCounting(t)
	processID, nodeID := seat(t, db)
	testutil.MustNoErr(t, db.SetProcessCounter(processID, "plc", "COUNTER", true, "", true), "the counter")
	cfg := &config.Config{StationUID: "edge.a"}
	eng := New(Config{AppConfig: cfg, DB: db})
	sink := &fakeDeltaSink{}
	eng.SetInventoryDeltaSink(sink)
	eng.hourlyTracker = NewHourlyTracker(db) // as Start sets it
	mgr := plc.NewManager(db, cfg.WarLink, 0, 100, &plcEmitter{bus: eng.Events, eng: eng}, nil)
	r := &killRig{eng: eng, mgr: mgr, db: db, counter: counter, sink: sink, nodeID: nodeID}
	r.pass(t, 100)
	return r
}

// pass reads v off the PLC in one poll pass. A panic the pass did not
// recover itself (a statement before any counter's recover) is the pass's end,
// as a kill would be.
func (r *killRig) pass(t *testing.T, v float64) {
	t.Helper()
	r.mgr.SetTagValueForTest("plc", "COUNTER", v)
	func() {
		defer func() { _ = recover() }()
		r.mgr.PollPassForTest()
	}()
}

// durable is everything a counted poll writes that outlives the process, and
// the memory a flush makes durable (the accumulator's records): the counter's
// last count, the log's rows, the hourly rows, the seat, the piles.
func (r *killRig) durable(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT group_concat(last_count) FROM line_counters`,
		`SELECT group_concat(kind) FROM (SELECT kind FROM station_log ORDER BY era, id)`,
		`SELECT COALESCE(SUM(delta), 0) FROM hourly_counts`,
		fmt.Sprintf(`SELECT remaining_uop_cached || ' held ' || pending_uop_delta || ' cart ' ||
			COALESCE(active_bin_id, 0) || ' stopped ' || hold_stopped
			FROM process_node_runtime_states WHERE process_node_id = %d`, r.nodeID),
		`SELECT COALESCE(SUM(qty), 0) FROM node_lineside_bucket`,
	} {
		var s *string
		testutil.MustNoErr(t, r.db.QueryRow(q).Scan(&s), q)
		if s != nil {
			b.WriteString(*s)
		}
		b.WriteString(" | ")
	}
	r.sink.mu.Lock()
	fmt.Fprintf(&b, "accumulator %v", r.sink.binCalls)
	r.sink.mu.Unlock()
	return b.String()
}

// errKilled is the fault a kill answers every statement and commit with.
var errKilled = errors.New("killed")

// TestCountedPoll_AKillBetweenAnyTwoStatementsLosesNothing: the process dies
// before statement k of a pass that reads 3 strokes (k from the pass's first
// statement to past its last): statement k, every one after it and the commit
// fail. The durable state is then the state before the pass, or the counted
// pass's, never a part of it; the next pass counts the strokes exactly once:
// the state a pass with no kill leaves. For a seat with a cart (charged) and
// without (held).
func TestCountedPoll_AKillBetweenAnyTwoStatementsLosesNothing(t *testing.T) {
	t.Parallel()
	for _, cart := range []bool{true, false} {
		t.Run(fmt.Sprintf("cart=%t", cart), func(t *testing.T) {
			t.Parallel()
			clean := newKillRig(t, cart)
			before := clean.durable(t)
			clean.counter.Reset()
			clean.pass(t, 103)
			statements := clean.counter.Count()
			counted := clean.durable(t)
			t.Logf("a counted pass: %d statements, leaving %s", statements, counted)
			if counted == before {
				t.Fatalf("a pass with no kill wrote nothing: %s", counted)
			}
			for k := int64(1); k <= statements+1; k++ {
				r := newKillRig(t, cart)
				var sent atomic.Int64
				var dead atomic.Bool
				r.counter.SetFault(func(query string) error {
					if query != "COMMIT" && sent.Add(1) == k {
						dead.Store(true)
					}
					if dead.Load() {
						return errKilled
					}
					return nil
				})
				r.pass(t, 103)
				r.counter.SetFault(nil)
				if got := r.durable(t); got != before && got != counted {
					t.Errorf("killed before statement %d of %d: %s\nwant the state before the pass: %s\nor the counted pass's: %s",
						k, statements, got, before, counted)
				}
				r.pass(t, 103)
				if got := r.durable(t); got != counted {
					t.Errorf("the pass after a kill before statement %d of %d left %s\nwant the counted pass's: %s",
						k, statements, got, counted)
				}
			}
		})
	}
}

// otherPartSeat is a consume seat claimed for SYN-S8 (8 a cycle) that takes
// SYN-S2 (2 a cycle) too, with a cart of SYN-S2 at 400: its stroke reads the
// part's ratio in the catalog.
func otherPartSeat(t *testing.T, db *store.DB) (processID, nodeID int64) {
	t.Helper()
	cart := int64(81)
	f := seedWalkerProcess(t, db, "SEAT", []walkerNode{{Suffix: "CELL", Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeSingleRobot, PayloadCode: "SYN-S8", Capacity: 800, Remaining: 400, BoundBin: &cart, ActivePull: true}})
	piecesPerCycle(t, db, "SYN-S8", 8)
	testutil.MustNoErr(t, db.UpsertPayloadCatalog(&catalog.CatalogEntry{ID: 9082, Name: "SYN-S2", Code: "SYN-S2", UOPCapacity: 400,
		Manifest: []protocol.ManifestItem{{PartNumber: "SYN-S2", PartsPerCycle: 2}}}), "catalog SYN-S2")
	_, err := db.Exec(`UPDATE style_node_claims SET allowed_payload_codes='["SYN-S8","SYN-S2"]' WHERE id=?`, f.ClaimIDs["CELL"])
	testutil.MustNoErr(t, err, "the claim takes SYN-S2 too")
	node := f.node(t, "CELL")
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeLinesidePayload(node, "SYN-S2", true, "operator"), "the cart's part")
	return f.ProcessID, node
}

// TestCountedPoll_AStatementThatFailsOnceLosesNothing: one statement k of a
// pass that reads 3 strokes fails, alone (a read of the process, its claims,
// its seats or the catalog as much as a write), and all after it run. The pass
// has then counted whole, or not at all with the counter's number unmoved, and
// the next pass leaves the strokes counted once.
func TestCountedPoll_AStatementThatFailsOnceLosesNothing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		rig   func(t *testing.T) *killRig
		reads []string // what the walk must have failed, or it showed nothing
	}{
		{"a cart", func(t *testing.T) *killRig { return newKillRig(t, true) },
			[]string{"FROM processes", "FROM style_node_claims", "FROM process_nodes", "FROM process_node_runtime_states"}},
		{"no cart", func(t *testing.T) *killRig { return newKillRig(t, false) }, []string{"FROM process_node_runtime_states"}},
		{"a cart of another part", func(t *testing.T) *killRig { return newKillRigAt(t, otherPartSeat) }, []string{"FROM payload_catalog"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			clean := c.rig(t)
			before := clean.durable(t)
			clean.counter.Reset()
			clean.pass(t, 103)
			statements, counted := clean.counter.Count(), clean.durable(t)
			if counted == before {
				t.Fatalf("a pass with no fault wrote nothing: %s", counted)
			}
			var failed strings.Builder
			for k := int64(1); k <= statements; k++ {
				r := c.rig(t)
				var sent atomic.Int64
				var text string
				r.counter.SetFault(func(query string) error {
					if query == "COMMIT" || sent.Add(1) != k {
						return nil
					}
					text = strings.Join(strings.Fields(query), " ")
					return errKilled
				})
				r.pass(t, 103)
				r.counter.SetFault(nil)
				fmt.Fprintln(&failed, text)
				if got := r.durable(t); got != before && got != counted {
					t.Errorf("statement %d of %d failed (%.90s) and the pass left %s\nwant the state before it: %s\nor the counted pass's: %s", k, statements, text, got, before, counted)
				}
				r.pass(t, 103)
				if got := r.durable(t); got != counted {
					t.Errorf("the pass after statement %d of %d failed (%.90s) left %s\nwant the counted pass's: %s", k, statements, text, got, counted)
				}
			}
			for _, read := range c.reads {
				if !strings.Contains(failed.String(), read) {
					t.Errorf("no statement of the pass reads %q: nothing was shown of it\n%s", read, failed.String())
				}
			}
		})
	}
}

// TestCount_ASeatThatCannotBeReadAgainFailsTheCount: a stroke's write refused
// by a seat that changed since the walk read it, and the seat's second read
// fails: the stroke is neither charged nor dropped, the count fails. For the
// consume and the produce arm.
func TestCount_ASeatThatCannotBeReadAgainFailsTheCount(t *testing.T) {
	t.Parallel()
	for _, arm := range []struct {
		name   string
		stroke func(eng *Engine, node *processes.Node, stale *processes.RuntimeState)
	}{
		{"consume", func(eng *Engine, node *processes.Node, stale *processes.RuntimeState) {
			eng.chargeOrLog(node, stale, &processes.NodeClaim{PayloadCode: "WIDGET-A"}, tickScope{}, 2)
		}},
		{"produce", func(eng *Engine, node *processes.Node, stale *processes.RuntimeState) {
			eng.applyHoldAndReplay(node, stale, 2, +1, func(*processes.RuntimeState) tickParts { return tickParts{part: "WIDGET-A"} })
		}},
	} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			r := newKillRig(t, true)
			node, err := r.db.GetProcessNode(r.nodeID)
			testutil.MustNoErr(t, err, "the node")
			stale := runtimeOf(t, r.eng, r.nodeID)
			testutil.MustNoErr(t, seatBind(r.db, r.nodeID, stale.ActiveClaimID, new(int64(7002)), 40), "another cart lands")
			r.counter.SetFault(func(query string) error {
				if strings.HasPrefix(strings.TrimSpace(query), "SELECT") && strings.Contains(query, "FROM process_node_runtime_states") {
					return errKilled
				}
				return nil
			})
			err = r.eng.inCountTx(func() error { arm.stroke(r.eng, node, stale); return nil })
			r.counter.SetFault(nil)
			if !errors.Is(err, errKilled) {
				t.Errorf("the count = %v, want it failed by the read: its 2 strokes went nowhere", err)
			}
		})
	}
}

// TestRecount_ASeatThatCannotBeReadWritesNothing: a person's count of a cart
// with 40 set aside beside it, and the read that finds them fails. Nothing is
// written: written without them, the 40 would join the count at the next
// stroke. Core's next word of it drops them.
func TestRecount_ASeatThatCannotBeReadWritesNothing(t *testing.T) {
	t.Parallel()
	const held = 40
	db, counter := testEngineDBCounting(t)
	eng, _, _, nodeID, _, claimID := strictSeatOn(t, db, betweenBinsPack, betweenBinsPack, held, "WIDGET-A", true)
	bin := int64(7301)
	testutil.MustNoErr(t, db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, &claimID, &bin, 3, betweenBinsPack), "generation 3")
	eng.SetInventoryDeltaSink(&fakeDeltaSink{db: db})
	count := protocol.UOPAdjustment{BinID: bin, CoreNodeName: "PRODUCE-NODE", NewRemaining: 67, Epoch: 3, Actor: "ui"}
	failed := 0
	counter.SetFault(func(query string) error {
		if eng.countMu.TryLock() {
			eng.countMu.Unlock()
			return nil // the door's own reads, before the count
		}
		if strings.HasPrefix(strings.TrimSpace(query), "SELECT") && strings.Contains(query, "FROM process_node_runtime_states") {
			failed++
			return errKilled
		}
		return nil
	})
	eng.HandleUOPAdjustment(count)
	counter.SetFault(nil)
	if failed == 0 {
		t.Fatal("the count read no seat: nothing was shown")
	}
	assertSeat(t, eng, nodeID, betweenBinsPack, held, "WIDGET-A")
	eng.HandleUOPAdjustment(count)
	assertSeat(t, eng, nodeID, 67, 0, "")
}

// TestCountedPoll_ACountThatAlwaysFailsIsShown: a count that fails at every
// pass, by a read that errors or by a panic, is said once in the journal,
// stands on the strip while the tag itself reads, and moves nothing. The first
// pass that can counts what the counter did meanwhile, once, as the stop's
// catch-up, and the strip clears.
// serial: log.SetOutput is the process's
func TestCountedPoll_ACountThatAlwaysFailsIsShown(t *testing.T) {
	for _, c := range []struct {
		name, at string
		fail     func() error
	}{
		{"a read that errors", "FROM style_node_claims", func() error { return errKilled }},
		{"a write that panics", "UPDATE process_node_runtime_states", func() error { panic(errKilled) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newKillRig(t, true)
			processID, before := onlyProcess(t, r.db), r.durable(t)
			var journal bytes.Buffer
			prev := log.Writer()
			log.SetOutput(&journal)
			t.Cleanup(func() { log.SetOutput(prev) })
			r.counter.SetFault(func(query string) error {
				if !r.eng.countMu.TryLock() {
					if strings.Contains(query, c.at) {
						return c.fail()
					}
					return nil
				}
				r.eng.countMu.Unlock()
				return nil
			})
			for v := 103.0; v <= 106; v++ {
				r.pass(t, v)
			}
			r.counter.SetFault(nil)
			if got := r.durable(t); got != before {
				t.Errorf("after 4 failed counts: %s\nwant nothing moved: %s", got, before)
			}
			if n := strings.Count(journal.String(), errKilled.Error()); n != 1 {
				t.Errorf("said %d times in 4 passes, want once:\n%s", n, journal.String())
			}
			it, shown := healthKinds(t, r.eng, processID)[counterKindUnreadable]
			if !shown || !strings.Contains(it.Headline, "not counted") || !strings.Contains(it.Detail, errKilled.Error()) {
				t.Errorf("the strip = %+v, want the counter's strokes not counted, and why", it)
			}
			r.eng.stationHealth.onRead("plc", "COUNTER", "") // as wireEventHandlers hears a good read
			if r.eng.stationHealth.readSinceBoot("plc", "COUNTER") {
				t.Error("a counter whose strokes are not counted may judge its line stopped")
			}
			r.pass(t, 107)
			if got := runtimeOf(t, r.eng, r.nodeID).RemainingUOPCached; got != 7 {
				t.Errorf("the cart after the first pass that could = %d, want 7: every stroke since 100, once", got)
			}
			var rd stationlog.Reading
			lastOf(t, r.db, stationlog.KindReading, &rd)
			if rd.CatchUp != stationlog.CatchUpFailed || rd.Delta != 7 {
				t.Errorf("its reading = %+v, want 7 strokes as the stop's catch-up", rd)
			}
			if it, shown := healthKinds(t, r.eng, processID)[counterKindUnreadable]; shown {
				t.Errorf("the strip after a count: %+v, want it clear", it)
			}
		})
	}
}

// TestCountedPoll_ARepointedCounterIsNotShown: a counter pointed at another
// tag as it was read counts nothing that pass, and nothing is wrong: the strip
// stays clear.
func TestCountedPoll_ARepointedCounterIsNotShown(t *testing.T) {
	t.Parallel()
	r := newKillRig(t, true)
	processID := onlyProcess(t, r.db)
	if r.eng.countRead(plc.CountedRead{PointID: 1, ProcessID: processID, PLCName: "plc", At: time.Now(),
		Tags:  []plc.TagRead{{Name: "COUNTER", Value: 103, Delta: 3}},
		Write: func(counters.DBTX, stationlog.Ref) (bool, error) { return false, nil }}) {
		t.Fatal("a count whose counter's row was not written committed")
	}
	if it, shown := healthKinds(t, r.eng, processID)[counterKindUnreadable]; shown {
		t.Errorf("the strip = %+v, want it clear", it)
	}
}

// onlyProcess is the one process of db.
func onlyProcess(t *testing.T, db *store.DB) int64 {
	t.Helper()
	var id int64
	testutil.MustNoErr(t, db.QueryRow(`SELECT id FROM processes`).Scan(&id), "the process")
	return id
}

// TestCountLock_APanicUnderItGivesItBack: a door panics in a part it runs under
// the count lock, as the page's router or the message's reader recovers it: the
// lock and the store's one connection are free, and the next stroke counts. Each
// door panics at each write it sends under the lock, in turn (database/sql gives
// a connection back from a panic in an Exec, not from one in a query).
func TestCountLock_APanicUnderItGivesItBack(t *testing.T) {
	t.Parallel()
	type door struct {
		eng                *Engine
		counter            *store.QueryCounter
		processID, styleID int64
		press              func()
	}
	release := func(spec pairSpec, disp ReleaseDisposition) func(t *testing.T) door {
		return func(t *testing.T) door {
			h := newRelHarness(t)
			pairAt(spec, "evac", protocol.StatusStaged, "supply", protocol.StatusStaged)(h)
			return door{h.eng, h.counter, h.processID, activeStyleOf(t, h.eng, h.processID), func() { _ = h.eng.ReleaseStagedOrders(h.nodeID, disp) }}
		}
	}
	seat := func(seated bool, pile int, press func(t *testing.T, r *cartWordRig) func()) func(t *testing.T) door {
		return func(t *testing.T) door {
			r := cartWordOn(t, consumeWordSeat(seated, pile))
			p, err := r.db.GetProcess(onlyProcess(t, r.db))
			testutil.MustNoErr(t, err, "the process")
			return door{r.eng, r.counter, p.ID, *p.ActiveStyleID, press(t, r)}
		}
	}
	for _, c := range []struct {
		name string
		door func(t *testing.T) door
	}{
		{"a produce RELEASE", release(pairSpec{mode: protocol.SwapModeTwoRobot}, dispNone)},
		{"a consume RELEASE that pulls parts", release(pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}, dispPull(5))},
		{"a sequential RELEASE", func(t *testing.T) door {
			db, counter := testEngineDBCounting(t)
			eng, processID, _, _, order := seedSteadyStateSequentialPair(t, db)
			eng.SetInventoryDeltaSink(uop.New(db, "test.station", db, db))
			return door{eng, counter, processID, activeStyleOf(t, eng, processID),
				func() { _ = eng.ReleaseOrderWithLineside(order, ReleaseDisposition{CalledBy: "op"}) }}
		}},
		{"a landing", seat(false, 0, func(_ *testing.T, r *cartWordRig) func() {
			return func() { r.eng.HandleBinLanded(landing(wordNode, 7101, 1, 40, "PART-WTX", 10)) }
		})},
		{"a Released", seat(true, 0, func(_ *testing.T, r *cartWordRig) func() {
			return func() { releasedAt(r.eng, wordNode, 7101, 11) }
		})},
		{"Core's count", seat(true, 0, func(_ *testing.T, r *cartWordRig) func() {
			return func() {
				r.eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: 7101, CoreNodeName: wordNode, NewRemaining: 30, Epoch: 1, Actor: "ui"})
			}
		})},
		{"a correction", seat(true, 0, func(t *testing.T, r *cartWordRig) func() {
			at := ownDraw(t, r.eng, r.nodeID, wordNode, 1)
			return func() { r.eng.HandleLogCorrection(wire, countAsOf(1, wordNode, 7101, 7, at)) }
		})},
		{"an act's answer", seat(true, 0, func(t *testing.T, r *cartWordRig) func() {
			actAt(t, r.db, r.nodeID, "counted", protocol.AskBinCount, 7101,
				protocol.BinCountRequest{NodeName: wordNode, BinID: 7101, Epoch: 1, ActualUOP: 30, Actor: "pat"}, 1)
			adoptActs(r.eng)
			act, counted := actsIn(t, r.eng)[0], 30
			return func() {
				actAnswered(t, r.eng, act, protocol.AnswerOK, map[string]any{"status": "ok", "bin_id": 7101, "uop_remaining": counted}, "", &counted, act.Ref)
			}
		})},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			// under runs the door's press with a panic at its nth write under the
			// lock (0: at none), and says how many it sent and which panicked.
			under := func(d door, nth int) (writes int, at string) {
				d.counter.SetFault(func(query string) error {
					if d.eng.countMu.TryLock() {
						d.eng.countMu.Unlock()
						return nil
					}
					if !bytes.Contains(debug.Stack(), []byte(".ExecContext(")) {
						return nil
					}
					if writes++; writes == nth {
						at = strings.Join(strings.Fields(query), " ")
						panic("a panic under the count lock")
					}
					return nil
				})
				defer d.counter.SetFault(nil)
				defer func() { _ = recover() }()
				d.press()
				return writes, at
			}
			writes, _ := under(c.door(t), 0)
			if writes == 0 {
				t.Fatal("the door wrote nothing under the count lock: nothing was shown")
			}
			for k := 1; k <= writes; k++ {
				d := c.door(t)
				_, at := under(d, k)
				if at == "" {
					t.Fatalf("write %d of %d under the lock did not panic", k, writes)
				}
				strokeCounts(t, d.eng, d.processID, d.styleID, fmt.Sprintf("write %d of %d (%.70s)", k, writes, at))
			}
		})
	}
	t.Run("a pile cleared", func(t *testing.T) {
		t.Parallel()
		r := cartWordOn(t, consumeWordSeat(true, 6))
		processID := onlyProcess(t, r.db)
		var pile int64
		testutil.MustNoErr(t, r.db.QueryRow(`SELECT id FROM node_lineside_bucket`).Scan(&pile), "the pile")
		counts := r.eng.deltaSink()
		r.eng.SetInventoryDeltaSink(panickingSink{counts})
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("the clear told no sink of the pile: nothing was shown")
				}
			}()
			_ = r.eng.AdminClearLinesideBucket(pile)
		}()
		if r.eng.countMu.TryLock() {
			r.eng.countMu.Unlock()
			r.eng.SetInventoryDeltaSink(counts)
		}
		strokeCounts(t, r.eng, processID, activeStyleOf(t, r.eng, processID), "the sink's word of the pile")
	})
}

// panickingSink is a sink that panics when it is told of a pile.
type panickingSink struct{ InventoryDeltaSink }

func (panickingSink) PilesChanged(...lineside.Key) { panic("a panic under the count lock") }

// strokeCounts reads one stroke after a panic at the place at names, which has
// left the count lock and the store's connection free.
func strokeCounts(t *testing.T, eng *Engine, processID, styleID int64, at string) {
	t.Helper()
	if !eng.countMu.TryLock() {
		t.Errorf("after a panic at %s the count lock is still held: no stroke counts again", at)
	}
	eng.countMu.Unlock() // the guard's book has it on this goroutine, whoever took it
	counted := make(chan struct{})
	go func() {
		countStrokes(eng, CounterDeltaEvent{ProcessID: processID, StyleID: styleID, Delta: 1})
		close(counted)
	}()
	select {
	case <-counted:
	case <-time.After(10 * time.Second):
		t.Fatalf("after a panic at %s a stroke is not counted in 10 s: the store's connection is held", at)
	}
	if n := len(kindRows(t, eng.db, stationlog.KindReading)); n != 1 {
		t.Errorf("after a panic at %s the stroke left %d readings, want 1", at, n)
	}
}

// TestCountedPoll_APanicInTheCountRollsThePollBack: a panic in the count's
// walk, at the seat's write (what was a bus subscriber's panic before the
// count was one transaction: the point's rows were kept and the strokes
// lost), rolls the whole pass back with the point's last count, and the next
// pass counts the strokes once. A bus subscriber's panic after the commit
// (the bus recovers it) undoes and repeats nothing.
func TestCountedPoll_APanicInTheCountRollsThePollBack(t *testing.T) {
	t.Parallel()
	clean := newKillRig(t, true)
	before := clean.durable(t)
	clean.pass(t, 103)
	counted := clean.durable(t)

	r := newKillRig(t, true)
	var panicked atomic.Bool
	r.counter.SetFault(func(query string) error {
		if strings.Contains(query, "UPDATE process_node_runtime_states") && panicked.CompareAndSwap(false, true) {
			panic("a panic in the walk")
		}
		return nil
	})
	r.pass(t, 103)
	r.counter.SetFault(nil)
	if !panicked.Load() {
		t.Fatal("the pass wrote no seat: the panic never ran")
	}
	if got := r.durable(t); got != before {
		t.Errorf("after the panic: %s\nwant the state before the pass: %s", got, before)
	}
	r.pass(t, 103)
	if got := r.durable(t); got != counted {
		t.Errorf("the pass after the panic left %s\nwant the counted pass's: %s", got, counted)
	}

	s := newKillRig(t, true)
	s.eng.Events.Subscribe(func(ev Event) {
		if ev.Type == EventCounterDelta {
			panic("a subscriber's panic")
		}
	})
	s.pass(t, 103)
	if got := s.durable(t); got != counted {
		t.Errorf("after a subscriber's panic: %s\nwant the counted pass's: %s", got, counted)
	}
	s.pass(t, 103)
	if got := s.durable(t); got != counted {
		t.Errorf("the pass after a subscriber's panic left %s\nwant the counted pass's, unrepeated: %s", got, counted)
	}
}

// cartWordRig is an engine on one seat whose database counts statements, so
// a test can kill a cart word before any one of them (QueryCounter.SetFault).
// Its sink writes through the database.
type cartWordRig struct {
	eng     *Engine
	db      *store.DB
	counter *store.QueryCounter
	sink    *fakeDeltaSink
	nodeID  int64
}

const wordNode = "WTX-NODE"

// cartWordOn is the rig on a counting database: seat builds the seat on the
// engine and returns its id.
func cartWordOn(t *testing.T, seat func(t *testing.T, eng *Engine) int64) *cartWordRig {
	t.Helper()
	db, counter := testEngineDBCounting(t)
	eng := testEngine(t, db)
	eng.setAskKinds([]string{protocol.AskSeatRepair})
	sink := &fakeDeltaSink{db: db}
	eng.SetInventoryDeltaSink(sink)
	return &cartWordRig{eng: eng, db: db, counter: counter, sink: sink, nodeID: seat(t, eng)}
}

// consumeWordSeat is a consume seat of PART-WTX at WTX-NODE with a pile of
// pile; with seated, cart 7101 at 40 landed there at stamp 10.
func consumeWordSeat(seated bool, pile int) func(t *testing.T, eng *Engine) int64 {
	return func(t *testing.T, eng *Engine) int64 {
		_, nodeID, _, _ := emptySeat(t, eng, "WTX", "PART-WTX", 100)
		if pile > 0 {
			_, err := lineside.Capture(eng.db.DB, nodeID, 0, "PART-WTX", pile)
			testutil.MustNoErr(t, err, "the pile")
		}
		if seated {
			eng.HandleBinLanded(landing(wordNode, 7101, 1, 40, "PART-WTX", 10))
		}
		return nodeID
	}
}

// durable is what a cart word writes that outlives the process, and the
// memory its commit changes: the seat's cart, count, closed cart, told and
// placed stamps, identity, hold and stop, the log's rows, the piles, and the
// accumulator's records.
func (r *cartWordRig) durable(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		fmt.Sprintf(`SELECT COALESCE(active_bin_id, 0) || ' count ' || remaining_uop_cached || ' closed ' ||
			COALESCE(closed_cart, 0) || ' told ' || COALESCE(told_seq, -1) || ' placed ' ||
			COALESCE(placed_seq, -1) || ' part ' || COALESCE(lineside_payload_code, '') || ' from ' ||
			COALESCE(lineside_source, '') || ' held ' || pending_uop_delta || ' stopped ' || hold_stopped
			FROM process_node_runtime_states WHERE process_node_id = %d`, r.nodeID),
		`SELECT group_concat(kind || ' ' || COALESCE(json_extract(body, '$.after.closed'), '')) FROM (SELECT kind, body FROM station_log ORDER BY era, id)`,
		`SELECT COALESCE(SUM(qty), 0) FROM node_lineside_bucket`,
	} {
		var s *string
		testutil.MustNoErr(t, r.db.QueryRow(q).Scan(&s), q)
		if s != nil {
			b.WriteString(*s)
		}
		b.WriteString(" | ")
	}
	r.sink.mu.Lock()
	fmt.Fprintf(&b, "accumulator %v %v", r.sink.binCalls, len(r.sink.bucketCalls))
	r.sink.mu.Unlock()
	return b.String()
}

// liftOf is Core's pickup of cart 7101 at node, stamped 11, for an order this
// Edge does not hold, a generation after the landing's.
func liftOf(node string) func(t *testing.T, r *cartWordRig) {
	return func(t *testing.T, r *cartWordRig) {
		r.eng.HandleBinPickedUpMessage(protocol.BinPickedUp{OrderUUID: "uuid-not-held", BinID: 7101,
			Location: node, PickedUpAt: time.Now(), Epoch: 2, PlacedSeq: 11})
	}
}

// closedWordSeat is consumeWordSeat with cart 7101 landed and then closed, as a
// produce RELEASE leaves it.
func closedWordSeat(t *testing.T, eng *Engine) int64 {
	nodeID := consumeWordSeat(true, 0)(t, eng)
	closeWordCart(t, eng, nodeID)
	return nodeID
}

// closeWordCart closes cart 7101 at the seat: the seat's write and row of a
// produce RELEASE.
func closeWordCart(t *testing.T, eng *Engine, nodeID int64) {
	t.Helper()
	cart := int64(7101)
	if _, err := processes.LeaveSeat(eng.db.DB, nodeID, processes.Leave{BinID: &cart, Close: true, By: byRelease}); err != nil && !errors.Is(err, errKilled) {
		t.Errorf("close the cart: %v", err)
	}
}

// cartWords are the words that move a seat's cart, each on its rig: the four
// that tell a stamp, and a produce RELEASE with the words that end the cart it
// closed.
var cartWords = []struct {
	name string
	rig  func(t *testing.T) *cartWordRig
	word func(t *testing.T, r *cartWordRig)
}{
	{"landing", func(t *testing.T) *cartWordRig { return cartWordOn(t, consumeWordSeat(false, 0)) },
		func(t *testing.T, r *cartWordRig) {
			r.eng.HandleBinLanded(landing(wordNode, 7101, 1, 40, "PART-WTX", 10))
		}},
	{"pickup", func(t *testing.T) *cartWordRig { return cartWordOn(t, consumeWordSeat(true, 0)) }, liftOf(wordNode)},
	{"Released", func(t *testing.T) *cartWordRig { return cartWordOn(t, consumeWordSeat(true, 0)) },
		func(t *testing.T, r *cartWordRig) { releasedAt(r.eng, wordNode, 7101, 11) }},
	{"repair leave", func(t *testing.T) *cartWordRig { return cartWordOn(t, consumeWordSeat(true, 0)) },
		func(t *testing.T, r *cartWordRig) {
			saw := protocol.SeatSaw{BinID: 7101}
			seq := int64(10)
			saw.PlacedSeq = &seq
			body, err := json.Marshal(protocol.SeatRepairAnswer{Node: wordNode, Saw: saw, PlacedSeq: 11})
			testutil.MustNoErr(t, err, "encode the answer")
			applySeatRepair(r.eng, &protocol.EdgeAnswer{Kind: protocol.AskSeatRepair, Status: protocol.AnswerOK, Body: body},
				&seatAsk{nodeID: r.nodeID, node: wordNode, saw: saw}, nil)
		}},
	{"RELEASE that closes", func(t *testing.T) *cartWordRig { return cartWordOn(t, consumeWordSeat(true, 0)) },
		func(t *testing.T, r *cartWordRig) { closeWordCart(t, r.eng, r.nodeID) }},
	{"landing after a RELEASE", func(t *testing.T) *cartWordRig { return cartWordOn(t, closedWordSeat) },
		func(t *testing.T, r *cartWordRig) {
			r.eng.HandleBinLanded(landing(wordNode, 7102, 1, 40, "PART-WTX", 11))
		}},
	{"pickup of the closed cart", func(t *testing.T) *cartWordRig { return cartWordOn(t, closedWordSeat) }, liftOf(wordNode)},
	{"count of the closed cart", func(t *testing.T) *cartWordRig { return cartWordOn(t, closedWordSeat) },
		func(t *testing.T, r *cartWordRig) {
			// An answer is applied once: none for a cart the seat no longer holds.
			if rt, err := r.eng.db.GetProcessNodeRuntime(r.nodeID); err != nil || !holdsClosed(rt, 7101) {
				return
			}
			if _, _, err := r.eng.countAtRow(atSeat(r.eng, r.nodeID, answered(7101, 1, 40))); err != nil && !errors.Is(err, errKilled) {
				t.Errorf("the count: %v", err)
			}
		}},
}

// TestCartWord_AKillBetweenAnyTwoStatementsLosesNothing: the process dies
// before statement k of a cart word (k from its first statement to past its
// last): statement k, every one after it and the commit fail. The word's
// writes are one transaction (inWord): the told stamp and its row, the bind
// or leave, and the identity. So the durable
// state is the state before the word or the word's, never a part of it, and
// the word delivered again leaves the word's: nothing lost, nothing doubled.
func TestCartWord_AKillBetweenAnyTwoStatementsLosesNothing(t *testing.T) {
	t.Parallel()
	for _, w := range cartWords {
		t.Run(w.name, func(t *testing.T) {
			t.Parallel()
			clean := w.rig(t)
			before := clean.durable(t)
			clean.counter.Reset()
			w.word(t, clean)
			statements := clean.counter.Count()
			after := clean.durable(t)
			t.Logf("%s: %d statements, leaving %s", w.name, statements, after)
			if after == before {
				t.Fatalf("%s, with no kill, wrote nothing: %s", w.name, after)
			}
			for k := int64(1); k <= statements+1; k++ {
				r := w.rig(t)
				var sent atomic.Int64
				var dead atomic.Bool
				r.counter.SetFault(func(query string) error {
					if query != "COMMIT" && sent.Add(1) == k {
						dead.Store(true)
					}
					if dead.Load() {
						return errKilled
					}
					return nil
				})
				w.word(t, r)
				r.counter.SetFault(nil)
				if got := r.durable(t); got != before && got != after {
					t.Errorf("killed before statement %d of %d: %s\nwant the state before the word: %s\nor the word's: %s",
						k, statements, got, before, after)
				}
				w.word(t, r)
				if got := r.durable(t); got != after {
					t.Errorf("the word again after a kill before statement %d of %d left %s\nwant the word's: %s",
						k, statements, got, after)
				}
			}
		})
	}
}
