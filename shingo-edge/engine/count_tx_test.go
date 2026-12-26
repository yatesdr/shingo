package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/plc"
	"shingoedge/store"
	"shingoedge/store/lineside"
	"shingoedge/store/stationlog"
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
	db, counter := testEngineDBCounting(t)
	processID, nodeID, styleID, claimID := seedProduceNode(t, db, protocol.SwapModeTwoRobot)
	var bin *int64
	if cart {
		bin = binPtr(7001)
	}
	testutil.MustNoErr(t, seatBind(db, nodeID, &claimID, bin, 0), "the seat")
	testutil.MustNoErr(t, db.SetProcessCounter(processID, "plc", "COUNTER", true, "", true), "the counter")
	_, err := db.CreateReportingPoint("plc", "COUNTER", styleID)
	testutil.MustNoErr(t, err, "the counter's point")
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
// recover itself (a statement before any point's recover) is the pass's end,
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
// the memory a flush makes durable (the accumulator's records): the point's
// last count, the log's rows, the hourly rows, the seat, the piles.
func (r *killRig) durable(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT group_concat(last_count) FROM reporting_points`,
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
			COALESCE(`+stationlog.ClosedCartSQL("process_node_runtime_states")+`, 0) || ' told ' || COALESCE(told_seq, -1) || ' placed ' ||
			COALESCE(placed_seq, -1) || ' part ' || COALESCE(lineside_payload_code, '') || ' from ' ||
			COALESCE(lineside_source, '') || ' held ' || pending_uop_delta || ' stopped ' || hold_stopped
			FROM process_node_runtime_states WHERE process_node_id = %d`, r.nodeID),
		`SELECT group_concat(kind) FROM (SELECT kind FROM station_log ORDER BY era, id)`,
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

// cartWords are the words that move a seat's cart, each on its rig: the four
// that tell a stamp.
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
