//go:build measure

package engine

// What the Edge writes to its SQLite file per counted poll, per swap, per
// heartbeat and per day, read from the file. Run from shingo-edge:
//
//	go test -tags measure -run '^TestMeasure_EdgeWriteCost$' -count=1 -v ./engine/
//
// The table prints; no number passes or fails it. It fails when the meter
// disagrees with itself (the WAL's frames against its size, a case that did
// not do what it names) or when a second run prints a different table.

import (
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/outbox"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/engine/releasefake"
	"shingoedge/internal/testdb"
	"shingoedge/logship"
	"shingoedge/messaging"
	"shingoedge/store"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
	"shingoedge/uop"
)

// TestMeasure_EdgeWriteCost prints the Edge's write cost per case, then a day
// at a stated rate and mix. Each case is its own Edge on a fresh copy of the
// migrated template, so a case's numbers do not depend on the cases before it;
// the whole table is rendered twice and must come out the same.
// cost: about a dozen Edges started and stopped, each case twice; it is a
// measurement run by hand; the build tag keeps it out of the gate.
func TestMeasure_EdgeWriteCost(t *testing.T) {
	first := runWriteCost(t)
	if t.Failed() {
		t.FailNow()
	}
	second := runWriteCost(t)
	if a, b := first.render(false, false), second.render(false, false); a != b {
		t.Fatalf("two runs printed different tables: the rig is not deterministic (a run across the top of an "+
			"hour opens a new hourly row: run it again)\n--- first\n%s\n--- second\n%s", a, b)
	}
	t.Logf("\n%s", first.render(true, true))
}

// ── the meter ───────────────────────────────────────────────────────────────

// hookedConn is what the meter asks of the modernc driver's connection.
type hookedConn interface {
	RegisterCommitHook(sqlite.CommitHookFn)
	RegisterRollbackHook(sqlite.RollbackHookFn)
	RegisterPreUpdateHook(sqlite.PreUpdateHookFn)
}

// driverConnOf unwraps the counting store's driver connection to the modernc
// connection beneath it: store.OpenCounting's wrapper embeds it as the field
// Conn. ok is false when no layer within four answers the hooks.
func driverConnOf(c any) (hookedConn, bool) {
	for range 4 {
		if h, ok := c.(hookedConn); ok {
			return h, true
		}
		v := reflect.ValueOf(c)
		for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
			v = v.Elem()
		}
		if v.Kind() != reflect.Struct {
			return nil, false
		}
		f := v.FieldByName("Conn")
		if !f.IsValid() || !f.CanInterface() {
			return nil, false
		}
		c = f.Interface()
	}
	return nil, false
}

// writeMeter reads one SQLite connection's work between two points: the
// statements the store sent (store.QueryCounter, at the database/sql driver),
// the write transactions SQLite committed and the rows it changed (its commit,
// rollback and pre-update hooks on that connection), and the pages it wrote
// (the WAL's frames; auto-checkpoint is off and each window starts from an
// empty WAL). The store holds one connection, so the hooks see every write.
type writeMeter struct {
	t        *testing.T
	db       *store.DB
	qc       *store.QueryCounter
	wal      string
	pageSize int
	sync     string

	commits, rollbacks atomic.Int64
	mu                 sync.Mutex
	rows               map[string]int // "table op" to rows changed
	commitAt           []int64        // qc.Count() at each commit
}

func newWriteMeter(t *testing.T) *writeMeter {
	t.Helper()
	path := testdb.Path(t)
	db, qc, err := store.OpenCounting(path)
	testutil.MustNoErr(t, err, "open the counting store")
	t.Cleanup(func() { _ = db.Close() })
	m := &writeMeter{t: t, db: db, qc: qc, wal: path + "-wal", rows: map[string]int{}}

	conn, err := db.Conn(context.Background())
	testutil.MustNoErr(t, err, "the store's connection")
	err = conn.Raw(func(dc any) error {
		h, ok := driverConnOf(dc)
		if !ok {
			return fmt.Errorf("the driver connection %T answers no commit hook: the meter cannot count commits", dc)
		}
		h.RegisterCommitHook(func() int32 {
			m.commits.Add(1)
			m.mu.Lock()
			m.commitAt = append(m.commitAt, m.qc.Count())
			m.mu.Unlock()
			return 0
		})
		h.RegisterRollbackHook(func() { m.rollbacks.Add(1) })
		h.RegisterPreUpdateHook(func(d sqlite.SQLitePreUpdateData) {
			op := map[int32]string{sqlite3.SQLITE_INSERT: "insert", sqlite3.SQLITE_UPDATE: "update",
				sqlite3.SQLITE_DELETE: "delete"}[d.Op]
			m.mu.Lock()
			m.rows[d.TableName+" "+op]++
			m.mu.Unlock()
		})
		return nil
	})
	testutil.MustNoErr(t, err, "hook the connection")
	testutil.MustNoErr(t, conn.Close(), "return the connection")

	var mode string
	testutil.MustNoErr(t, db.QueryRow(`PRAGMA journal_mode`).Scan(&mode), "journal mode")
	if mode != "wal" {
		t.Fatalf("journal_mode %q: the meter counts WAL frames and needs the store's WAL", mode)
	}
	_, err = db.Exec(`PRAGMA wal_autocheckpoint=0`)
	testutil.MustNoErr(t, err, "auto-checkpoint off")
	testutil.MustNoErr(t, db.QueryRow(`PRAGMA page_size`).Scan(&m.pageSize), "page size")
	var syncMode int
	testutil.MustNoErr(t, db.QueryRow(`PRAGMA synchronous`).Scan(&syncMode), "synchronous")
	m.sync = map[int]string{0: "OFF", 1: "NORMAL", 2: "FULL", 3: "EXTRA"}[syncMode]
	return m
}

// tally is one window's work.
type tally struct {
	stmts                int64 // statements sent
	commits, rollbacks   int64 // write transactions committed (autocommit included)
	rows                 map[string]int
	frames, commitFrames int // WAL frames written; frames that end a commit
	pages                int // distinct pages among the frames
	walBytes             int64
	msgs                 []string // outbox rows enqueued, by msg_type
	msgBytes             int
	sql                  []string
	commitAt             []int64
	// log is the station log's rows the window wrote, by kind: how many, and
	// their kind and body bytes.
	log map[string][2]int64
	// readsVary marks a window whose reads move run to run: an order's
	// events wake the intent worker, and a wake merges with one already
	// queued for its node or queues another pass, by timing (wakeIntents).
	readsVary bool
}

func (a tally) rowsChanged() int {
	n := 0
	for _, v := range a.rows {
		n += v
	}
	return n
}

// touchesOutbox reports whether the window wrote or deleted an outbox row.
func (a tally) touchesOutbox() bool {
	for k, v := range a.rows {
		if v > 0 && strings.HasPrefix(k, "outbox ") {
			return true
		}
	}
	return false
}

// add sums b into a, for a case measured in several windows.
func (a tally) add(b tally) tally {
	a.stmts += b.stmts
	a.commits += b.commits
	a.rollbacks += b.rollbacks
	r := map[string]int{}
	for k, v := range a.rows {
		r[k] += v
	}
	for k, v := range b.rows {
		r[k] += v
	}
	a.rows = r
	a.frames += b.frames
	a.commitFrames += b.commitFrames
	a.pages += b.pages
	a.walBytes += b.walBytes
	a.msgs = append(append([]string(nil), a.msgs...), b.msgs...)
	a.msgBytes += b.msgBytes
	a.sql = append(append([]string(nil), a.sql...), b.sql...)
	a.readsVary = a.readsVary || b.readsVary
	return a
}

// measure runs fn as one window: the WAL checkpointed to nothing, the counters
// zeroed, fn, then a settle until the store has been quiet for 100 ms (a
// write fn sets going on another goroutine is fn's), then the readings.
func (m *writeMeter) measure(fn func()) tally {
	m.t.Helper()
	m.checkpoint()
	outboxBefore := m.int64Of(`SELECT COALESCE(MAX(id), 0) FROM outbox`)
	logBefore := m.int64Of(`SELECT COALESCE(MAX(id), 0) FROM station_log`)
	m.qc.Reset()
	m.commits.Store(0)
	m.rollbacks.Store(0)
	m.mu.Lock()
	m.rows, m.commitAt = map[string]int{}, nil
	m.mu.Unlock()

	fn()
	m.settle()

	var tl tally
	tl.stmts, tl.sql = m.qc.Count(), m.qc.Statements()
	tl.commits, tl.rollbacks = m.commits.Load(), m.rollbacks.Load()
	m.mu.Lock()
	// A copy: the hooks write into m.rows until the next window begins, and
	// a write between windows is neither's.
	tl.rows, tl.commitAt = maps.Clone(m.rows), append([]int64(nil), m.commitAt...)
	m.mu.Unlock()
	tl.frames, tl.commitFrames, tl.pages, tl.walBytes = m.readWAL()
	rows, err := m.db.Query(`SELECT msg_type, length(payload) FROM outbox WHERE id > ? ORDER BY id`, outboxBefore)
	testutil.MustNoErr(m.t, err, "the window's outbox rows")
	for rows.Next() {
		var typ string
		var n int
		testutil.MustNoErr(m.t, rows.Scan(&typ, &n), "scan an outbox row")
		tl.msgs = append(tl.msgs, typ)
		tl.msgBytes += n
	}
	testutil.MustNoErr(m.t, rows.Err(), "outbox rows")
	_ = rows.Close()
	tl.log = m.logRowsAfter(logBefore)
	return tl
}

// logRowsAfter is the station log's rows past id head, by kind: how many, and
// their kind and body bytes.
func (m *writeMeter) logRowsAfter(head int64) map[string][2]int64 {
	m.t.Helper()
	out := map[string][2]int64{}
	rows, err := m.db.Query(`SELECT kind, COUNT(*), SUM(length(kind) + length(body)) FROM station_log WHERE id > ? GROUP BY kind`, head)
	testutil.MustNoErr(m.t, err, "the window's log rows")
	for rows.Next() {
		var kind string
		var n, bytes int64
		testutil.MustNoErr(m.t, rows.Scan(&kind, &n, &bytes), "scan a kind")
		out[kind] = [2]int64{n, bytes}
	}
	testutil.MustNoErr(m.t, rows.Err(), "the window's log rows")
	_ = rows.Close()
	return out
}

// settle waits until no statement has been sent for 100 ms, up to 5 s.
func (m *writeMeter) settle() {
	last, quietSince := m.qc.Count(), time.Now()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if n := m.qc.Count(); n != last {
			last, quietSince = n, time.Now()
			continue
		}
		if time.Since(quietSince) >= 100*time.Millisecond {
			return
		}
	}
	m.t.Errorf("the store never went quiet for 100 ms in 5 s: something writes on a timer inside the window")
}

// checkpoint moves the WAL into the database and truncates it to zero bytes.
func (m *writeMeter) checkpoint() {
	m.t.Helper()
	var busy, logFrames, done int
	testutil.MustNoErr(m.t, m.db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &done), "checkpoint")
	if busy != 0 {
		m.t.Fatalf("the checkpoint was blocked (busy=%d): a reader held the WAL", busy)
	}
	if fi, err := os.Stat(m.wal); err == nil && fi.Size() != 0 {
		m.t.Fatalf("the WAL holds %d bytes after a truncating checkpoint", fi.Size())
	}
}

// stored is the payload bytes each table and index holds (SQLite's dbstat).
func (m *writeMeter) stored() map[string]int64 {
	m.t.Helper()
	rows, err := m.db.Query(`SELECT name, SUM(payload) FROM dbstat GROUP BY name`)
	testutil.MustNoErr(m.t, err, "dbstat")
	defer func() { _ = rows.Close() }()
	out := map[string]int64{}
	for rows.Next() {
		var name string
		var n int64
		testutil.MustNoErr(m.t, rows.Scan(&name, &n), "scan dbstat")
		out[name] = n
	}
	testutil.MustNoErr(m.t, rows.Err(), "dbstat rows")
	return out
}

func (m *writeMeter) int64Of(q string) int64 {
	m.t.Helper()
	var n int64
	testutil.MustNoErr(m.t, m.db.QueryRow(q).Scan(&n), q)
	return n
}

// readWAL reads the WAL file: its frames (a 24-byte header and a page each,
// after the file's 32-byte header), those that end a commit (a nonzero
// database size), the distinct pages they carry and the file's size. The
// file must be exactly the header and its frames, or the meter has misread.
func (m *writeMeter) readWAL() (frames, commitFrames, pages int, size int64) {
	m.t.Helper()
	data, err := os.ReadFile(m.wal)
	if os.IsNotExist(err) {
		return 0, 0, 0, 0
	}
	testutil.MustNoErr(m.t, err, "read the WAL")
	if len(data) == 0 {
		return 0, 0, 0, 0
	}
	be := binary.BigEndian
	if len(data) < 32 || be.Uint32(data[8:12]) != uint32(m.pageSize) {
		m.t.Fatalf("the WAL's header is not this database's (%d bytes)", len(data))
	}
	salt1, salt2 := be.Uint32(data[16:20]), be.Uint32(data[20:24])
	frameSize := 24 + m.pageSize
	seen := map[uint32]bool{}
	for off := 32; off+frameSize <= len(data); off += frameSize {
		h := data[off : off+24]
		if be.Uint32(h[8:12]) != salt1 || be.Uint32(h[12:16]) != salt2 {
			break
		}
		frames++
		if be.Uint32(h[4:8]) != 0 {
			commitFrames++
		}
		seen[be.Uint32(h[0:4])] = true
	}
	if want := 32 + frames*frameSize; want != len(data) {
		m.t.Errorf("the WAL holds %d bytes, not its header and %d frames of %d (%d): the meter misread it",
			len(data), frames, frameSize, want)
	}
	return frames, commitFrames, len(seen), int64(len(data))
}

// ── the Edge under the meter ────────────────────────────────────────────────

// loopClock is one engine loop's clock: the real clock but for the loop's
// ticker, which the rig fires (passTicker). Given as Config.PollClock and the
// other loops' clocks, so a loop the rig does not fire stays still.
type loopClock struct {
	mu sync.Mutex
	tk *passTicker
}

func (k *loopClock) Now() time.Time                         { return time.Now() }
func (k *loopClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

func (k *loopClock) NewTicker(time.Duration) clock.Ticker {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.tk == nil {
		k.tk = &passTicker{}
	}
	return k.tk
}

func (k *loopClock) ticker() *passTicker {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.tk
}

// passTicker hands its loop a new channel each time the loop waits on it, so
// a turn is over when the loop asks again (gen moves).
type passTicker struct {
	mu  sync.Mutex
	cur chan time.Time
	gen int
}

func (p *passTicker) C() <-chan time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cur = make(chan time.Time)
	p.gen++
	return p.cur
}

func (p *passTicker) Stop()               {}
func (p *passTicker) Reset(time.Duration) {}

// waiting reports whether the loop has entered its select at least once.
func (p *passTicker) waiting() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gen > 0
}

// pass fires the loop once and returns when that turn is over.
func (p *passTicker) pass(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var ch chan time.Time
	var gen int
	for {
		p.mu.Lock()
		ch, gen = p.cur, p.gen
		p.mu.Unlock()
		if ch != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the poll never waited on its ticker")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case ch <- time.Now():
	case <-time.After(20 * time.Second):
		t.Fatal("the poll did not take the tick")
	}
	for {
		p.mu.Lock()
		done := p.gen != gen
		p.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the poll's pass did not end")
		}
		time.Sleep(time.Millisecond)
	}
}

const (
	rigStation = "measure.edge"
	rigPLC     = "plc"
)

// costRig is one Edge: its meter, its engine (started, the poll's ticker in
// the rig's hand), the production inventory sink (not started: the rig
// flushes it).
type costRig struct {
	t    *testing.T
	m    *writeMeter
	db   *store.DB
	eng  *Engine
	sink *uop.Mutator
	// logShip is the station log's shipper, not started: a window runs its
	// pass. logSent is the bytes of each page it published.
	logShip *logship.Shipper
	logSent []int

	poll, sweep, stranded, watch loopClock
	reading                      map[string]int64 // each PLC tag's value
	bin, seq                     int64
	feedsNow                     func() time.Time // the feed book's clock, when set
}

func newCostRig(t *testing.T) *costRig {
	t.Helper()
	m := newWriteMeter(t)
	return &costRig{t: t, m: m, db: m.db, reading: map[string]int64{}, bin: 7000}
}

// start builds and starts the engine as the composition root does, over the
// cells already seeded, and waits for every loop it holds the clock of to
// enter its first wait, so their start passes are done.
func (r *costRig) start() {
	r.t.Helper()
	cfg := config.Defaults()
	cfg.StationUID = rigStation
	cfg.WarLink.Enabled = false
	r.eng = New(Config{AppConfig: cfg, DB: r.db, LogFunc: func(string, ...any) {},
		PollClock: &r.poll, DemandReconcileClock: &r.sweep, StrandedClock: &r.stranded, SlotWatchClock: &r.watch})
	if r.feedsNow != nil {
		r.eng.feeds.now = r.feedsNow
	}
	r.sink = uop.New(r.db, rigStation, r.db, r.db)
	r.eng.SetInventoryDeltaSink(r.sink)
	r.eng.Start()
	r.t.Cleanup(r.eng.Stop)
	r.logShip = logship.New(r.db.DB, func(b []byte) error { r.logSent = append(r.logSent, len(b)); return nil }, rigStation)
	r.eng.SetStationLogShipper(r.logShip)
	r.eng.SetProductionTickLagFunc(r.logShip.Lag)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		ready := true
		for _, k := range []*loopClock{&r.poll, &r.sweep, &r.stranded, &r.watch} {
			if tk := k.ticker(); tk == nil || !tk.waiting() {
				ready = false
			}
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			r.t.Fatal("a loop never took its ticker")
		}
	}
	// The shipper's walk, and Core's answer that it holds every row so far.
	testutil.MustNoErr(r.t, r.logShip.ShipPending(), "the log shipper's walk")
	h := r.logShip.Head()
	r.logShip.TakeAnswer(&protocol.LogAnswer{Capability: protocol.LogCapability, Era: h.Era, Applied: h.Head})
	r.m.settle()
}

// shipLog runs the log shipper's pass, failing the test on an error.
func (r *costRig) shipLog(what string) {
	r.t.Helper()
	testutil.MustNoErr(r.t, r.logShip.ShipPending(), what)
}

// logWindow measures the log shipper's pass and returns it with the pages
// it published and their bytes.
func (r *costRig) logWindow(what string) (tally, int, int) {
	r.t.Helper()
	sent := len(r.logSent)
	x := r.m.measure(func() {
		if err := r.logShip.ShipPending(); err != nil {
			r.t.Errorf("%s: %v", what, err)
		}
	})
	bytes := 0
	for _, n := range r.logSent[sent:] {
		bytes += n
	}
	return x, len(r.logSent) - sent, bytes
}

// seat is one position of a cell: its claim under the cell's style and
// whether a cart lands there.
type seat struct {
	name, part, paired string
	role               protocol.ClaimRole
	mode               protocol.SwapMode
	strict             bool
	cart               bool
	dark               bool // a parked A/B side
	station            bool // counted at the cell's station counter
}

// cell is one seeded process.
type cell struct {
	pid, style, station int64
	tag, stationTag     string
	nodes               map[string]int64
}

// cell seeds a process counting on its own tag, its style active, a node per
// seat (claimed, unless the seat has no role) and unclaimed nodes beside
// them, and its reporting point. Names are synthetic.
func (r *costRig) cell(prefix string, unclaimed int, seats ...seat) *cell {
	r.t.Helper()
	c := &cell{tag: prefix + "_COUNT", nodes: map[string]int64{}}
	var err error
	c.pid, err = r.db.CreateProcess(prefix+"-PROC", "", rigPLC, c.tag, true)
	testutil.MustNoErr(r.t, err, "process "+prefix)
	testutil.MustNoErr(r.t, r.db.SetProcessCounter(c.pid, rigPLC, c.tag, true, "", true), "counter "+prefix)
	c.style, err = r.db.CreateStyle(prefix+"-STYLE", "", c.pid)
	testutil.MustNoErr(r.t, err, "style "+prefix)
	testutil.MustNoErr(r.t, r.db.SetActiveStyle(c.pid, &c.style), "active "+prefix)
	_, err = r.db.CreateReportingPoint(rigPLC, c.tag, c.style)
	testutil.MustNoErr(r.t, err, "reporting point "+prefix)
	for _, s := range seats {
		if s.station && c.station == 0 {
			c.stationTag = prefix + "_STATION"
			c.station, err = r.db.CreateLineCounter(c.pid, "station", rigPLC, c.stationTag, "")
			testutil.MustNoErr(r.t, err, "station counter "+prefix)
		}
	}
	add := func(name string, seq int) int64 {
		id, err := r.db.CreateProcessNode(processes.NodeInput{ProcessID: c.pid, CoreNodeName: name, Code: name,
			Name: name, Sequence: seq, Enabled: true})
		testutil.MustNoErr(r.t, err, "node "+name)
		_, err = r.db.EnsureProcessNodeRuntime(id)
		testutil.MustNoErr(r.t, err, "runtime "+name)
		c.nodes[name] = id
		return id
	}
	for i, s := range seats {
		id := add(s.name, i+1)
		in := processes.NodeClaimInput{StyleID: c.style, CoreNodeName: s.name, Role: s.role, SwapMode: s.mode,
			PayloadCode: s.part, UOPCapacity: 100, StrictPack: s.strict, PairedCoreNode: s.paired,
			InboundSource: "SYN_MKT_IN", OutboundDestination: "SYN_MKT_OUT",
			InboundStaging: s.name + "_IN", OutboundStaging: s.name + "_OUT"}
		_, err := upsertClaimRetiredMode(r.db, in)
		testutil.MustNoErr(r.t, err, "claim "+s.name)
		if s.station {
			testutil.MustNoErr(r.t, r.db.SetNodeLineCounter(id, &c.station), "count "+s.name+" at the station")
		}
	}
	for i := range unclaimed {
		add(fmt.Sprintf("%s_SPARE%d", prefix, i+1), len(seats)+i+1)
	}
	return c
}

// land is Core's landing of a new cart at a node: a full one at a consume
// seat, an empty at a produce seat.
func (r *costRig) land(node, part string, produce bool, order string) {
	r.t.Helper()
	r.bin++
	r.seq++
	count, payload := 100, part
	if produce {
		count, payload = 0, ""
	}
	r.eng.HandleBinLanded(protocol.BinLanded{BinID: r.bin, CoreNodeName: node, Count: count, Epoch: 1,
		PayloadCode: payload, PayloadKnown: true, OrderUUID: order, PlacedSeq: r.seq})
}

// carts lands each seat's cart, then parks the dark sides.
func (r *costRig) carts(c *cell, seats ...seat) {
	r.t.Helper()
	for _, s := range seats {
		if s.cart {
			r.land(s.name, s.part, s.role == protocol.ClaimRoleProduce, "")
		}
	}
	for _, s := range seats {
		if s.role != "" {
			testutil.MustNoErr(r.t, r.db.SetActivePull(c.nodes[s.name], !s.dark), "pull "+s.name)
		}
	}
}

// read sets a PLC tag's value, as WarLink's cache holds it.
func (r *costRig) read(tag string, v int64) {
	r.reading[tag] = v
	r.eng.PLCManager().SetTagValueForTest(rigPLC, tag, v)
}

// pass runs one poll pass of the PLC manager.
func (r *costRig) pass() { r.poll.ticker().pass(r.t) }

// stroke moves tag by one and runs a pass.
func (r *costRig) stroke(tag string) {
	r.read(tag, r.reading[tag]+1)
	r.pass()
}

// prime seeds each tag (its first read counts nothing) and runs one counted
// poll on each, so the hour's rows exist and the measured poll is a steady
// one.
func (r *costRig) prime(tags ...string) {
	r.t.Helper()
	for _, tag := range tags {
		r.read(tag, 1000)
	}
	r.pass()
	for _, tag := range tags {
		r.stroke(tag)
	}
	r.flush()
	r.m.settle()
}

func (r *costRig) flush() { r.sink.Flush() }

// seatCount is a seat's count and the seat's held parts.
func (r *costRig) seatCount(nodeID int64) (count, hold int) {
	r.t.Helper()
	rt, err := r.db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(r.t, err, "seat")
	return rt.RemainingUOPCached, int(rt.PendingUOPDelta)
}

// ── the cases ───────────────────────────────────────────────────────────────

// pollCase is one counted-poll shape: its cell, and what the measured stroke
// must have done, checked after it (a case that did not do what it names
// measures nothing).
type pollCase struct {
	key, label string
	unclaimed  int
	seats      []seat
	station    bool // the stroke is the station counter's, not the cell's
}

// pollCost is one case's readings: the pass, then apart what the pass left
// for the 5 s flush and the log shipper's page (logPages pages of logBytes
// bytes).
type pollCost struct {
	pollCase
	pass, flush, logPage tally
	logPages, logBytes   int
}

func pollCases() []pollCase {
	cons := func(name string) seat {
		return seat{name: name, part: "SYN-MEAS-" + name, role: protocol.ClaimRoleConsume,
			mode: protocol.SwapModeTwoRobot, cart: true}
	}
	prod := func(name string) seat {
		return seat{name: name, part: "SYN-MEAS-" + name, role: protocol.ClaimRoleProduce,
			mode: protocol.SwapModeTwoRobot, cart: true}
	}
	front := func(name string) seat {
		s := prod(name)
		s.mode, s.paired = protocol.SwapModeTwoRobotPressIndex, name+"_BACK"
		return s
	}
	noCart := func(s seat) seat { s.cart = false; return s }
	strict := func(s seat) seat { s.strict = true; return s }
	ab := func(name, other string, dark bool) seat {
		return seat{name: name, part: "SYN-MEAS-AB", paired: other, role: protocol.ClaimRoleConsume,
			mode: protocol.SwapModeSequential, cart: true, dark: dark}
	}
	atStation := func(s seat) seat { s.station = true; return s }
	return []pollCase{
		{key: "a", label: "(a) consume, cart of the part", seats: []seat{cons("MA_1")}},
		{key: "b", label: "(b) produce, cart", seats: []seat{prod("MB_1")}},
		{key: "b-strict", label: "(b) produce, cart, strict pack", seats: []seat{strict(prod("MBS_1"))}},
		{key: "c-consume", label: "(c) consume, no cart", seats: []seat{noCart(cons("MCC_1"))}},
		{key: "c-produce", label: "(c) produce, no cart, none coming", seats: []seat{noCart(prod("MCP_1"))}},
		{key: "ab", label: "(d) A/B consume pair, one side lit",
			seats: []seat{ab("MAB_A", "MAB_B", false), ab("MAB_B", "MAB_A", true)}},
		{key: "no-seat", label: "no seat: 4 nodes, none claimed", unclaimed: 4},
		{key: "no-node", label: "no seat: no node"},
		{key: "station", label: "station counter, 2 consume seats", station: true,
			seats: []seat{atStation(cons("MST_1")), atStation(cons("MST_2"))}},
		{key: "2p-front", label: "2 produce fronts, carts", seats: []seat{front("M2P_1"), front("M2P_2")}},
		{key: "2c1p", label: "2 consume + 1 strict produce, carts",
			seats: []seat{cons("M21_1"), cons("M21_2"), strict(prod("M21_3"))}},
		{key: "1c1p", label: "1 consume + 1 strict produce, carts",
			seats: []seat{cons("M11_1"), strict(prod("M11_2"))}},
		{key: "2c", label: "2 consume, carts", seats: []seat{cons("M2C_1"), cons("M2C_2")}},
		{key: "3c", label: "3 consume, carts", seats: []seat{cons("M3C_1"), cons("M3C_2"), cons("M3C_3")}},
	}
}

// measurePoll seeds the case's cell on a fresh Edge, lands its carts, primes
// its counter and measures one counted poll, the flush it leaves and the log
// shipper's page.
func measurePoll(t *testing.T, pc pollCase) pollCost {
	t.Helper()
	r := newCostRig(t)
	c := r.cell("M"+strings.ToUpper(strings.ReplaceAll(pc.key, "-", "")), pc.unclaimed, pc.seats...)
	r.start()
	r.carts(c, pc.seats...)
	tag := c.tag
	tags := []string{c.tag}
	if pc.station {
		tag = c.stationTag
		tags = append(tags, c.stationTag)
	}
	r.prime(tags...)
	r.shipLog(pc.key + ": ship the priming rows' log")
	before := map[string][2]int{}
	for _, s := range pc.seats {
		n, h := r.seatCount(c.nodes[s.name])
		before[s.name] = [2]int{n, h}
	}

	out := pollCost{pollCase: pc}
	out.pass = r.m.measure(func() { r.stroke(tag) })
	out.flush = r.m.measure(r.flush)
	out.logPage, out.logPages, out.logBytes = r.logWindow(pc.key + ": the log page")
	if out.logPages == 0 {
		t.Errorf("%s: the shipper sent no log page after the stroke: its reading row never shipped", pc.key)
	}

	for _, s := range pc.seats {
		n, h := r.seatCount(c.nodes[s.name])
		moved := [2]int{n, h} != before[s.name]
		if want := !s.dark; s.cart && moved != want {
			t.Errorf("%s: seat %s moved=%v (count %v -> %d, hold -> %d), want moved=%v",
				pc.key, s.name, moved, before[s.name], n, h, want)
		}
	}
	return out
}

// ── the swap ────────────────────────────────────────────────────────────────

// namedTally is one labelled window.
type namedTally struct {
	label string
	tally
}

// swapCost is one swap's windows, in the order the floor sees them; then
// apart the log shipper's page after each window that wrote log rows, and the
// drainer sending what the swap queued (sent messages) and the outbox purge
// deleting it (purged rows).
type swapCost struct {
	label        string
	steps        []namedTally
	pages        []logPage
	drain, purge tally
	sent, purged int64
}

// logPage is the log shipper's pass after a window: its pages and their
// bytes.
type logPage struct {
	after string // the window whose rows it shipped
	tally
	pages, bytes int
}

// legOf names a swap's legs: A brings the next cart, B takes the seated one.
type legOf struct{ a, b *storeorders.Order }

// measureSwap runs one two_robot swap at a seat with a cart through the doors
// production uses: the request, Core's words for each leg through the
// production handler (messaging.EdgeHandler), the release, the lift and the
// landing (the cart words), Core's delivered words, the confirmation, and the
// flush they leave. A status reaches a versioned order on Core's
// versioned update (orders.Manager.HandleDispatchReply); the words here are
// the fewest that carry both legs to staged and to delivered. Core tells
// every status it passes through, each an update like the ones measured.
// The outbox is drained and purged before the request, so the drain and the
// purge after the flush are the swap's own messages.
func measureSwap(t *testing.T, produce bool) swapCost {
	t.Helper()
	r := newCostRig(t)
	name, label, role := "MSWC_1", "consume seat, two_robot", protocol.ClaimRoleConsume
	if produce {
		name, label, role = "MSWP_1", "produce seat, two_robot", protocol.ClaimRoleProduce
	}
	s := seat{name: name, part: "SYN-MEAS-" + name, role: role, mode: protocol.SwapModeTwoRobot, cart: true}
	c := r.cell(strings.TrimSuffix(name, "_1"), 0, s)
	r.start()
	r.carts(c, s)
	r.prime(c.tag)
	r.shipLog(label + ": ship the priming rows' log")
	r.drain(r.pendingOutbox())
	r.purgeOutbox(label + ": purge the start's messages")
	node := c.nodes[name]
	h := messaging.NewEdgeHandler(r.eng.OrderManager())
	env := &protocol.Envelope{}
	out := swapCost{label: label}
	step := func(what string, fn func()) {
		x := r.m.measure(fn)
		x.readsVary = true
		out.steps = append(out.steps, namedTally{what, x})
		if len(x.log) > 0 {
			p := logPage{after: what}
			p.tally, p.pages, p.bytes = r.logWindow(label + ": the log page after " + what)
			out.pages = append(out.pages, p)
		}
	}
	// Each of Core's words is let settle before the next, as words a network
	// apart do: a word wakes the intent worker, whose passes otherwise merge
	// or not by timing.
	word := func(fn func()) {
		fn()
		r.m.settle()
	}
	update := func(o *storeorders.Order, status protocol.Status, version int64) {
		word(func() {
			h.HandleOrderUpdate(env, &protocol.OrderUpdate{OrderUUID: o.UUID, Status: string(status),
				RobotID: "AMR-1", Version: version})
		})
	}

	var legs legOf
	step("request: both legs", func() {
		var res *NodeOrderResult
		var err error
		if produce {
			res, err = r.eng.RequestProduceSwap(node, 0)
		} else {
			res, err = r.eng.RequestNodeMaterial(node, 1)
		}
		testutil.MustNoErr(t, err, label+": request")
		legs = legOf{res.OrderA, res.OrderB}
	})
	if legs.a == nil || legs.b == nil {
		t.Fatalf("%s: the request made legs %v: not a two-leg swap", label, legs)
	}
	step("Core: ack, waybill, in_transit, staged", func() {
		for i, o := range []*storeorders.Order{legs.a, legs.b} {
			word(func() { h.HandleOrderAck(env, &protocol.OrderAck{OrderUUID: o.UUID, ShingoOrderID: int64(900 + i)}) })
			word(func() {
				h.HandleOrderWaybill(env, &protocol.OrderWaybill{OrderUUID: o.UUID, WaybillID: fmt.Sprintf("WB-%d", i),
					RobotID: "AMR-1"})
			})
			update(o, protocol.StatusInTransit, 10)
			update(o, protocol.StatusStaged, 11)
			word(func() {
				h.HandleOrderStaged(env, &protocol.OrderStaged{OrderUUID: o.UUID, Detail: "robot dwelling at staging node"})
			})
		}
	})
	r.wantStatus(label+" after Core's words", legs, protocol.StatusStaged)
	answer, err := releasefake.DB{DB: r.db}.ReleasePoints(rigStation, []string{legs.a.UUID, legs.b.UUID})
	testutil.MustNoErr(t, err, label+": the release points")
	r.eng.SetReleasePointSource(askedPoints{e: r.eng, answer: answer})
	rt, err := r.db.GetProcessNodeRuntime(node)
	testutil.MustNoErr(t, err, label+": the seat")
	if rt.ActiveBinID == nil {
		t.Fatalf("%s: no cart on the seat to lift", label)
	}
	lifted := *rt.ActiveBinID // a produce release unbinds it
	step("release", func() {
		disp := ReleaseDisposition{CalledBy: "measure"}
		if !produce {
			disp.Mode = DispositionCaptureLineside
		}
		testutil.MustNoErr(t, r.eng.ReleaseStagedOrders(node, disp), label+": release")
	})
	step("Core: in_transit", func() {
		update(legs.a, protocol.StatusInTransit, 12)
		update(legs.b, protocol.StatusInTransit, 12)
	})
	step("cart word: bin_picked_up", func() {
		r.seq++ // Core stamps every lift (TestLift_ThePickupCarriesTheLiftsOwnStamp)
		r.eng.HandleBinPickedUpMessage(protocol.BinPickedUp{OrderUUID: legs.b.UUID, BinID: lifted, Location: name,
			Epoch: 1, PickedUpAt: time.Now().UTC(), PlacedSeq: r.seq})
	})
	step("cart word: bin_landed", func() { r.land(name, s.part, produce, legs.a.UUID) })
	rt, err = r.db.GetProcessNodeRuntime(node)
	testutil.MustNoErr(t, err, label+": the seat")
	if rt.ActiveBinID == nil || *rt.ActiveBinID != r.bin {
		t.Errorf("%s: after the landing the seat holds %v, want bin %d", label, rt.ActiveBinID, r.bin)
	}
	landed := r.bin
	step("Core: delivered", func() {
		for _, leg := range []struct {
			o   *storeorders.Order
			bin int64
		}{{legs.b, lifted}, {legs.a, landed}} {
			update(leg.o, protocol.StatusDelivered, 13)
			word(func() {
				h.HandleOrderDelivered(env, &protocol.OrderDelivered{OrderUUID: leg.o.UUID,
					DeliveredAt: time.Now().UTC(), BinID: &leg.bin, DeliveryNode: leg.o.DeliveryNode})
			})
		}
	})
	var confirm []*storeorders.Order
	for _, o := range []*storeorders.Order{legs.b, legs.a} {
		cur, err := r.db.GetOrder(o.ID)
		testutil.MustNoErr(t, err, label+": order")
		if cur.Status == protocol.StatusDelivered {
			confirm = append(confirm, cur)
		}
	}
	step(fmt.Sprintf("confirm delivery: %d leg(s)", len(confirm)), func() {
		for _, o := range confirm {
			testutil.MustNoErr(t, r.eng.OrderManager().ConfirmDelivery(o.ID, o.Quantity), label+": confirm")
		}
	})
	step("its flush", r.flush)
	for _, o := range []*storeorders.Order{legs.a, legs.b} {
		cur, err := r.db.GetOrder(o.ID)
		testutil.MustNoErr(t, err, label+": order")
		if !protocol.IsTerminal(cur.Status) {
			t.Errorf("%s: order %s ended the swap %s, not closed", label, o.UUID, cur.Status)
		}
	}
	queued := 0
	for _, st := range out.steps {
		queued += len(st.msgs)
	}
	pending := r.pendingOutbox()
	out.drain = r.m.measure(func() { out.sent = r.drain(pending) })
	if out.sent == 0 || out.sent != int64(queued) {
		t.Errorf("%s: the drainer sent %d messages, want the %d the swap's windows queued (none is a swap that "+
			"measured no outbox)", label, out.sent, queued)
	}
	out.purged = r.m.int64Of(`SELECT COUNT(*) FROM outbox WHERE sent_at IS NOT NULL`)
	out.purge = r.m.measure(func() { r.purgeOutbox(label + ": purge the swap's messages") })
	if out.purged == 0 || out.purge.rowsChanged() != int(out.purged) {
		t.Errorf("%s: the outbox purge deleted %d rows, want the %d sent", label, out.purge.rowsChanged(), out.purged)
	}
	return out
}

// askedPoints is the release's point source as production reads it, the
// release points ask (releasePointsAsker), with Core's answer read before the
// window from the Edge's own copy of the legs (releasefake, the integration
// harness's stand-in): the ask's outbox row is written as production writes
// it, and the answer, which production holds in memory, is handed back.
type askedPoints struct {
	e      *Engine
	answer []protocol.ReleasePoint
}

func (p askedPoints) ReleasePoints(_ string, uuids []string) ([]protocol.ReleasePoint, error) {
	_, _ = p.e.Ask(protocol.AskReleasePoints, protocol.ReleasePointsRequest{OrderUUIDs: uuids}, time.Millisecond)
	return p.answer, nil
}

// wantStatus fails the case when a leg is not at the status its step names:
// a swap that did not move measures nothing.
func (r *costRig) wantStatus(what string, legs legOf, want protocol.Status) {
	r.t.Helper()
	for _, o := range []*storeorders.Order{legs.a, legs.b} {
		cur, err := r.db.GetOrder(o.ID)
		testutil.MustNoErr(r.t, err, what)
		if cur.Status != want {
			r.t.Fatalf("%s: order %s is %s, want %s", what, o.UUID, cur.Status, want)
		}
	}
}

// ── the timers ──────────────────────────────────────────────────────────────

// timerCost is what the Edge writes on its minute timers and when idle, and
// the log shipper's passes apart from a poll: a full page (fullBytes), and a
// pass a ring sends with nothing new to read.
type timerCost struct {
	beats              []namedTally
	report             tally
	idle               tally
	reportSeats, feeds int
	fullPage, empty    tally
	fullRows           int
	fullBytes          int
}

// measureTimers measures, on an Edge with one cell of three seats: five
// heartbeats a minute apart (the body the beat carries and Core's ack, which
// agrees with every digest), the lineside report and a second with nothing
// to do. The feeds clock (feedBook.now) runs
// a minute ahead per beat, so the fifth beat reaches the five-minute marks
// (feedConfirmPersistEvery, ownedFloor). Core's feeds are held as digests
// with no body, so a containment row is shorter here than at a plant.
func measureTimers(t *testing.T) timerCost {
	t.Helper()
	r := newCostRig(t)
	var minute atomic.Int64
	r.feedsNow = func() time.Time { return time.Now().Add(time.Duration(minute.Load()) * time.Minute) }
	seats := mixCase("2c1p").seats
	c := r.cell("MHB", 0, seats...)
	r.start()
	r.carts(c, seats...)
	r.prime(c.tag)
	feeds := []string{protocol.FeedContainment, protocol.FeedNodes, protocol.FeedCatalog, protocol.FeedBins}
	for _, key := range feeds {
		r.eng.holdFeed(key, "measure-"+key, "")
	}
	hb := messaging.NewHeartbeater(nil, rigStation, "measure", "measure-1", "orders")
	hb.TimezoneFn = func() string {
		cfg := r.eng.AppConfig()
		cfg.RLock()
		defer cfg.RUnlock()
		return cfg.Timezone
	}
	hb.FeedsFn, hb.OwnedFn, hb.PlacedSeqHighFn = r.eng.FeedDigests, r.eng.OwnedDigests, r.eng.PlacedSeqHigh
	hb.LogFn = r.eng.StationLogBeat
	ack := func(b *protocol.EdgeHeartbeat) *protocol.EdgeHeartbeatAck {
		a := &protocol.EdgeHeartbeatAck{ServerTS: time.Now().UTC(), Feeds: b.Feeds,
			Owned: map[string]protocol.OwnedAnswer{}}
		for k, d := range b.Owned {
			a.Owned[k] = protocol.OwnedAnswer{Digest: d}
		}
		if b.Log != nil { // Core holds the log through the head the beat named
			a.Log = &protocol.LogAnswer{Capability: protocol.LogCapability, Era: b.Log.Era, Applied: b.Log.Head}
		}
		return a
	}
	// The boot's first beat and ack, unmeasured: a family's first answer may
	// send it whole.
	r.eng.OnCoreAck(ack(hb.HeartbeatBody()))
	r.m.settle()

	out := timerCost{reportSeats: len(seats), feeds: len(feeds)}
	for k := int64(1); k <= 5; k++ {
		minute.Store(k)
		var body *protocol.EdgeHeartbeat
		hb.LogFn = nil
		bare := r.m.measure(func() { body = hb.HeartbeatBody() })
		hb.LogFn = r.eng.StationLogBeat
		out.beats = append(out.beats,
			namedTally{fmt.Sprintf("minute %d: the body, without the log", k), bare},
			namedTally{fmt.Sprintf("minute %d: the beat's body", k), r.m.measure(func() { body = hb.HeartbeatBody() })},
			namedTally{fmt.Sprintf("minute %d: Core's ack", k), r.m.measure(func() { r.eng.OnCoreAck(ack(body)) })})
		x, _, _ := r.logWindow("the log pass the ack rings")
		out.beats = append(out.beats, namedTally{fmt.Sprintf("minute %d: the log pass the ack rings", k), x})
	}
	out.report = r.m.measure(r.eng.reportLinesideLevels)
	out.idle = r.m.measure(func() { time.Sleep(time.Second) })

	// The log shipper apart from a poll: a backlog of a full page, then a
	// pass a ring sends when the page before it read the rows already.
	r.shipLog("the log before the passes")
	for i := 0; i < logship.PageRows; i++ {
		_, err := stationlog.Append(r.db.DB, stationlog.KindReading, stationlog.Reading{Process: 1, Style: 1,
			Value: int64(i), Delta: 1, At: stationlog.Stamp(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))})
		testutil.MustNoErr(t, err, "a backlog row")
	}
	r.m.settle()
	var pages int
	out.fullPage, pages, out.fullBytes = r.logWindow("a full page")
	if out.fullRows = logship.PageRows; pages != 1 {
		t.Errorf("a backlog of %d rows went in %d pages, want 1", logship.PageRows, pages)
	}
	out.empty, _, _ = r.logWindow("a pass with nothing new")
	return out
}

// ── a run of polls, drained and purged ──────────────────────────────────────

// mixShare is one counting point's shape at Springfield: its share of the
// Edge's counted polls and its flush windows per counted poll (polls landing
// in one 5 s window share a flush). Read from Springfield's Edge, its
// counter_snapshots with delta > 0 over two days: 75,322 counted polls on
// seven points, the windows as distinct (point, recorded_ms / 5000).
type mixShare struct {
	key                   string
	share, windowsPerPoll float64
}

func springfieldMix() []mixShare {
	return []mixShare{
		{"no-seat", 0.5075, 0.382},
		{"2p-front", 0.2764, 0.422},
		{"2c1p", 0.0962, 1},
		{"2c", 0.0515, 1},
		{"1c1p", 0.0267, 1},
		{"no-node", 0.0210, 1},
		{"3c", 0.0207, 1},
	}
}

func mixCase(key string) pollCase {
	for _, pc := range pollCases() {
		if pc.key == key {
			return pc
		}
	}
	panic("no poll case " + key)
}

// mixSchedule spreads n strokes over the mix's shapes in proportion, each
// stroke going to the shape furthest behind its share.
func mixSchedule(n int) []string {
	mix := springfieldMix()
	done := make([]float64, len(mix))
	out := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		best, gap := 0, -1.0
		for j, m := range mix {
			if g := m.share*float64(i) - done[j]; g > gap {
				best, gap = j, g
			}
		}
		done[best]++
		out = append(out, mix[best].key)
	}
	return out
}

// batchCost is a run of counted polls on one Edge holding every mix shape,
// then the log's purge. A counted poll's count goes by the log, so the run's
// outbox rows are the 5 s flushes' pile levels, if any; the drain and the
// outbox purge are measured on a swap's messages (swapCost).
type batchCost struct {
	polls  int
	run    tally
	shapes map[string]int
	stored map[string]int64 // payload bytes each table and index grew by in the run
	// logPages is the station log's pages the run added, in bytes (dbstat
	// pgsize: the file's bytes for the table, slack included); logKinds is
	// the rows the run wrote by kind: how many, and their kind and body
	// bytes.
	logPages int64
	logKinds map[string][2]int64
	// logPurge is the log's purge with Core holding every row; logRows the
	// rows it held.
	logPurge tally
	logRows  int64
}

const batchPolls = 100

// measureBatch strokes the mix's shapes batchPolls times with a flush every
// second stroke (Springfield's polls average 0.43 a second, so about two to a
// 5 s window), then runs the log's purge with Core holding every row.
func measureBatch(t *testing.T) batchCost {
	t.Helper()
	r := newCostRig(t)
	cells := map[string]*cell{}
	var tags []string
	for _, m := range springfieldMix() {
		pc := mixCase(m.key)
		cells[m.key] = r.cell("MBT"+strings.ToUpper(strings.ReplaceAll(m.key, "-", "")), pc.unclaimed, pc.seats...)
		tags = append(tags, cells[m.key].tag)
	}
	r.start()
	for _, m := range springfieldMix() {
		r.carts(cells[m.key], mixCase(m.key).seats...)
	}
	r.prime(tags...)
	r.drain(r.pendingOutbox())

	out := batchCost{polls: batchPolls, shapes: map[string]int{}, stored: map[string]int64{}}
	before := r.m.stored()
	logPagesBefore := r.m.int64Of(`SELECT COALESCE(SUM(pgsize), 0) FROM dbstat WHERE name = 'station_log'`)
	out.run = r.m.measure(func() {
		for i, key := range mixSchedule(batchPolls) {
			out.shapes[key]++
			r.stroke(cells[key].tag)
			if i%2 == 1 {
				r.flush()
			}
		}
	})
	for name, n := range r.m.stored() {
		if d := n - before[name]; d != 0 {
			out.stored[name] = d
		}
	}
	out.logPages = r.m.int64Of(`SELECT COALESCE(SUM(pgsize), 0) FROM dbstat WHERE name = 'station_log'`) - logPagesBefore
	out.logKinds = out.run.log
	if len(out.logKinds) == 0 {
		t.Errorf("the run's %d polls wrote no log row: it measured no count", batchPolls)
	}
	// The log's purge, Core holding every row: the rows through the last
	// timed row below the head go (stationlog.Purge).
	head := r.logShip.Head()
	r.logShip.TakeAnswer(&protocol.LogAnswer{Capability: protocol.LogCapability, Era: head.Era, Applied: head.Head})
	out.logRows = r.m.int64Of(`SELECT COUNT(*) FROM station_log WHERE id <= (SELECT MAX(id) FROM station_log
		WHERE kind IN ('reading', 'start', 'core_heard', 'core_not_heard') AND id < ` + fmt.Sprint(head.Head) + `)`)
	out.logPurge = r.m.measure(func() {
		_, err := r.logShip.Purge(time.Now().Add(logship.Keep + time.Minute))
		testutil.MustNoErr(t, err, "purge the station log")
	})
	if out.logRows == 0 || out.logPurge.rowsChanged() != int(out.logRows) {
		t.Errorf("the log purge deleted %d rows, want the %d through the last timed row", out.logPurge.rowsChanged(), out.logRows)
	}
	return out
}

func (r *costRig) pendingOutbox() int64 {
	return r.m.int64Of(`SELECT COUNT(*) FROM outbox WHERE sent_at IS NULL`)
}

// purgeOutbox runs the outbox purge with a cutoff a minute ahead, so every
// sent row is past it.
func (r *costRig) purgeOutbox(what string) {
	r.t.Helper()
	_, err := r.db.PurgeOldOutbox(-time.Minute, outbox.DeadLetterRetentionPeriod)
	testutil.MustNoErr(r.t, err, what)
}

// rigOutbox is the drainer's store over the rig's database, as the Edge's own
// adapter (messaging's edgeOutboxStore) builds it.
type rigOutbox struct{ db *store.DB }

func (s rigOutbox) ListPendingOutbox(limit int) ([]outbox.Message, error) {
	msgs, err := s.db.ListPendingOutbox(limit)
	if err != nil {
		return nil, err
	}
	out := make([]outbox.Message, len(msgs))
	for i, m := range msgs {
		out[i] = outbox.Message{ID: m.ID, Payload: m.Payload, MsgType: m.MsgType, Retries: m.Retries}
	}
	return out, nil
}

func (s rigOutbox) AckOutbox(id int64) error              { return s.db.AckOutbox(id) }
func (s rigOutbox) IncrementOutboxRetries(id int64) error { return s.db.IncrementOutboxRetries(id) }
func (s rigOutbox) MarkOutboxExhausted(id int64, reason string) error {
	return s.db.MarkOutboxExhausted(id, reason)
}

func (s rigOutbox) PurgeOldOutbox(delivered, deadLetter time.Duration) (int, error) {
	n, err := s.db.PurgeOldOutbox(delivered, deadLetter)
	return int(n), err
}

// rigBroker takes every publish.
type rigBroker struct{ n atomic.Int64 }

func (b *rigBroker) Publish(string, []byte) error { b.n.Add(1); return nil }
func (b *rigBroker) IsConnected() bool            { return true }

// drain sends want pending messages through the production drainer, woken
// once per batch of messaging.DrainBatchSize, and returns how many it sent.
func (r *costRig) drain(want int64) int64 {
	r.t.Helper()
	b := &rigBroker{}
	d := outbox.NewDrainer(rigOutbox{r.db}, b, "orders", time.Hour, messaging.DrainBatchSize)
	d.Start()
	defer d.Stop()
	for sent := int64(0); sent < want; {
		next := min(want, sent+messaging.DrainBatchSize)
		d.Notify()
		for deadline := time.Now().Add(10 * time.Second); b.n.Load() < next; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				r.t.Fatalf("the drainer sent %d of %d", b.n.Load(), want)
			}
		}
		sent = b.n.Load()
	}
	r.m.settle()
	return b.n.Load()
}

// ── the run ─────────────────────────────────────────────────────────────────

// costReport is one run's readings.
type costReport struct {
	pageSize int
	sync     string
	polls    []pollCost
	swaps    []swapCost
	timers   timerCost
	batch    batchCost
}

func runWriteCost(t *testing.T) costReport {
	t.Helper()
	var rep costReport
	for _, pc := range pollCases() {
		rep.polls = append(rep.polls, measurePoll(t, pc))
	}
	rep.swaps = []swapCost{measureSwap(t, false), measureSwap(t, true)}
	rep.timers = measureTimers(t)
	rep.batch = measureBatch(t)
	m := newWriteMeter(t)
	rep.pageSize, rep.sync = m.pageSize, m.sync
	return rep
}

// ── rendering ───────────────────────────────────────────────────────────────

// render prints the report. The two runs are compared without two things
// that move between runs while every count holds: the outbox payload bytes
// (each payload carries its envelope's send time, protocol.Envelope's
// Timestamp, whose RFC 3339 text drops trailing zeros), with the pages of a
// window that writes or deletes outbox rows, since how many rows fill a page
// moves with those bytes; and the statements' order, where a second
// goroutine (the intent worker) reads beside the call. exact false is that
// comparison's rendering, "~" for what it leaves out.
func (rep costReport) render(exact, withStatements bool) string {
	var b strings.Builder
	frame := rep.pageSize + 24
	fmt.Fprintf(&b, "EDGE WRITE COST. SQLite page %d B; a WAL frame %d B; synchronous=%s; journal WAL.\n",
		rep.pageSize, frame, rep.sync)
	fmt.Fprintf(&b, "stmts = statements sent (r reads, w writes, by verb); commits = write transactions SQLite\n")
	fmt.Fprintf(&b, "committed, autocommit included; rows = rows inserted, updated or deleted; frames = WAL frames,\n")
	fmt.Fprintf(&b, "one a page written; cf = frames ending a commit; pages = distinct pages; bytes = WAL bytes;\n")
	fmt.Fprintf(&b, "msgs = outbox rows enqueued; msgB = their payload bytes.\n\n")
	header := fmt.Sprintf("%-44s %5s %4s %4s %7s %4s %6s %4s %5s %8s %4s %6s",
		"window", "stmts", "r", "w", "commits", "rows", "frames", "cf", "pages", "bytes", "msgs", "msgB")
	line := func(label string, x tally) string {
		r, w := x.split()
		stmts, reads := fmt.Sprint(x.stmts), fmt.Sprint(r)
		frames, cf, pages, bytes, msgB := fmt.Sprint(x.frames), fmt.Sprint(x.commitFrames), fmt.Sprint(x.pages),
			fmt.Sprint(x.walBytes), fmt.Sprint(x.msgBytes)
		if !exact {
			msgB = "~"
			if x.touchesOutbox() {
				frames, cf, pages, bytes = "~", "~", "~", "~"
			}
			if x.readsVary {
				stmts, reads = "~", "~"
			}
		}
		return fmt.Sprintf("%-44s %5s %4s %4d %7d %4d %6s %4s %5s %8s %4d %6s",
			label, stmts, reads, w, x.commits, x.rowsChanged(), frames, cf, pages, bytes, len(x.msgs), msgB)
	}

	fmt.Fprintf(&b, "PER COUNTED POLL: one pass of the PLC manager, one point moved by 1, then apart the 5 s\n")
	fmt.Fprintf(&b, "flush it leaves and the log shipper's page (published direct, not an outbox row; its\n")
	fmt.Fprintf(&b, "pages and bytes in the label).\n%s\n", header)
	for _, p := range rep.polls {
		fmt.Fprintln(&b, line(p.label, p.pass))
		fmt.Fprintln(&b, line("   + its 5 s flush", p.flush))
		label := fmt.Sprintf("   + its log page (%d)", p.logPages)
		if exact {
			label = fmt.Sprintf("   + its log page (%d, %d B)", p.logPages, p.logBytes)
		}
		fmt.Fprintln(&b, line(label, p.logPage))
	}

	fmt.Fprintf(&b, "\nPER SWAP: each window in order. The cart words are the bin_picked_up and bin_landed rows.\n")
	fmt.Fprintf(&b, "Apart, \"+ its log page\": the log shipper's pass after a window that wrote log rows (its\n")
	fmt.Fprintf(&b, "pages and bytes in the label); then the drainer sending the swap's messages and the outbox\n")
	fmt.Fprintf(&b, "purge deleting them.\n")
	pageLabel := func(prefix string, pages, bytes int) string {
		if exact {
			return fmt.Sprintf("%s (%d, %d B)", prefix, pages, bytes)
		}
		return fmt.Sprintf("%s (%d)", prefix, pages)
	}
	for _, s := range rep.swaps {
		fmt.Fprintf(&b, "%s\n%s\n", s.label, header)
		var sum, logSum tally
		var pages, bytes int
		for _, st := range s.steps {
			fmt.Fprintln(&b, line("  "+st.label, st.tally))
			sum = sum.add(st.tally)
			for _, p := range s.pages {
				if p.after == st.label {
					fmt.Fprintln(&b, line(pageLabel("     + its log page", p.pages, p.bytes), p.tally))
					logSum = logSum.add(p.tally)
					pages, bytes = pages+p.pages, bytes+p.bytes
				}
			}
		}
		fmt.Fprintln(&b, line("  the swap, every window", sum))
		fmt.Fprintln(&b, line(pageLabel("  its log pages", pages, bytes), logSum))
		fmt.Fprintln(&b, line(fmt.Sprintf("  drain: %d messages sent and acked", s.sent), s.drain))
		fmt.Fprintln(&b, line(fmt.Sprintf("  outbox purge: %d sent rows", s.purged), s.purge))
	}

	tm := rep.timers
	fmt.Fprintf(&b, "\nPER HEARTBEAT: five beats a minute apart; Core's ack agrees with every digest. %d Core feeds\n", tm.feeds)
	fmt.Fprintf(&b, "held (digest only); one cell of %d seats.\n%s\n", tm.reportSeats, header)
	for _, bt := range tm.beats {
		fmt.Fprintln(&b, line(bt.label, bt.tally))
	}
	fmt.Fprintf(&b, "\nOTHER TIMERS\n%s\n", header)
	fmt.Fprintln(&b, line(fmt.Sprintf("lineside report (%d seats), every 60 s", tm.reportSeats), tm.report))
	fmt.Fprintln(&b, line("idle: one second, nothing moving", tm.idle))
	fmt.Fprintln(&b, line("log: a pass with nothing new to read", tm.empty))
	full := fmt.Sprintf("log: a backlog page of %d rows", tm.fullRows)
	if exact {
		full = fmt.Sprintf("log: a page of %d rows, %d B", tm.fullRows, tm.fullBytes)
	}
	fmt.Fprintln(&b, line(full, tm.fullPage))

	bt := rep.batch
	fmt.Fprintf(&b, "\nA RUN: %d counted polls on one Edge holding every mix shape %v,\n", bt.polls, shapeCounts(bt.shapes))
	fmt.Fprintf(&b, "a flush every second poll; then the log's purge.\n%s\n", header)
	fmt.Fprintln(&b, line(fmt.Sprintf("%d polls and %d flushes", bt.polls, bt.polls/2), bt.run))
	fmt.Fprintln(&b, line(fmt.Sprintf("log purge: %d rows", bt.logRows), bt.logPurge))
	var want int64
	for _, p := range rep.polls {
		want += int64(bt.shapes[p.key]) * p.pass.stmts
	}
	fmt.Fprintf(&b, "Against the cases: their passes for these strokes send %d statements, and each flushed\n", want)
	fmt.Fprintf(&b, "message 2 more (%d): %d, where the run sent %d.\n", len(bt.run.msgs),
		want+2*int64(len(bt.run.msgs)), bt.run.stmts)
	if exact {
		fmt.Fprintf(&b, "The run wrote %d frames on %d distinct pages: the hourly checkpoint copies each distinct\n",
			bt.run.frames, bt.run.pages)
		fmt.Fprintf(&b, "page once into the database file, so the file's own writes are pages, not frames.\n")
	}
	fmt.Fprintf(&b, "Stored over the run (dbstat payload bytes; an index is its own line), and at %d counted\n", dayPolls)
	fmt.Fprintf(&b, "polls a day:\n")
	var names []string
	for name := range bt.stored {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		n := bt.stored[name]
		if !exact && name == "outbox" {
			fmt.Fprintf(&b, "  %-44s ~\n", name)
			continue
		}
		fmt.Fprintf(&b, "  %-44s %+8d B %8.1f B a poll %7.2f MB a day\n", name, n, float64(n)/float64(bt.polls),
			float64(n)/float64(bt.polls)*dayPolls/1e6)
	}

	b.WriteString(rep.logProjection())
	b.WriteString(rep.projection(exact))
	if !withStatements {
		return b.String()
	}

	fmt.Fprintf(&b, "\nSTATEMENTS AND TRANSACTIONS: each statement in order, cN the commit it ended in,\n")
	fmt.Fprintf(&b, "- a statement no commit followed (a read). Then the rows changed, by table.\n")
	for _, p := range rep.polls {
		fmt.Fprintf(&b, "\n%s\n%s", p.label, breakdown(p.pass))
		fmt.Fprintf(&b, "  its flush:\n%s", breakdown(p.flush))
	}
	for _, s := range rep.swaps {
		for _, st := range s.steps {
			fmt.Fprintf(&b, "\n%s: %s\n%s", s.label, st.label, breakdown(st.tally))
		}
	}
	for _, bt := range tm.beats {
		fmt.Fprintf(&b, "\nheartbeat %s\n%s", bt.label, breakdown(bt.tally))
	}
	fmt.Fprintf(&b, "\nlineside report\n%s", breakdown(tm.report))
	return b.String()
}

func shapeCounts(m map[string]int) string {
	var parts []string
	for _, ms := range springfieldMix() {
		parts = append(parts, fmt.Sprintf("%s %d", ms.key, m[ms.key]))
	}
	return strings.Join(parts, ", ")
}

// split counts a window's statements by verb: w writes, r the rest. The
// counter's own split is by how a statement was sent (an INSERT ... RETURNING
// goes as a query), which is not the question here.
func (a tally) split() (reads, writes int64) {
	for _, s := range a.sql {
		if isWrite(s) {
			writes++
		}
	}
	return int64(len(a.sql)) - writes, writes
}

// ── the day ─────────────────────────────────────────────────────────────────

// The station log's gate: its bytes over its 14 days of keeping at
// Springfield's day of counted polls and draws, under logGateMB.
const (
	dayDraws    = 39000
	logKeepDays = 14
	logGateMB   = 650
)

// logProjection is the station log's share of the run, and its 14 days at
// dayPolls readings and dayDraws draws with the swaps' rows: the run's page
// bytes shared out over its rows by their bytes (kind and body; the key's two
// integers and the record header are a few bytes a row and go with the
// share), a reading and a draw at their own rates. The rows each swap window
// wrote cost the same pages a byte: a cart word's per landing and per lift,
// the swap's other windows per swap, each the mean of the two swaps.
func (rep costReport) logProjection() string {
	bt := rep.batch
	var b strings.Builder
	var rows, bytes int64
	for _, v := range bt.logKinds {
		rows += v[0]
		bytes += v[1]
	}
	fmt.Fprintf(&b, "\nTHE STATION LOG over the run: %d rows, %d bytes of kind and body, %d bytes of pages (dbstat pgsize).\n",
		rows, bytes, bt.logPages)
	if rows == 0 || bytes == 0 {
		b.WriteString("  no rows: the log is not written on this tree.\n")
		return b.String()
	}
	perByte := float64(bt.logPages) / float64(bytes)
	rowCost := func(kind string) float64 {
		v := bt.logKinds[kind]
		if v[0] == 0 {
			return 0
		}
		return float64(v[1]) / float64(v[0]) * perByte
	}
	for _, k := range sortedKinds(bt.logKinds) {
		v := bt.logKinds[k]
		fmt.Fprintf(&b, "  %-12s %5d rows (%.2f a poll), %6.1f B a row of kind and body, %6.1f B of pages a row\n",
			k, v[0], float64(v[0])/float64(bt.polls), float64(v[1])/float64(v[0]), rowCost(k))
	}
	day := float64(dayPolls)*rowCost("reading") + float64(dayDraws)*rowCost("draw")

	fmt.Fprintf(&b, "The swaps' rows, by window (pages at the run's %.3f B a byte of kind and body):\n", perByte)
	var landing, lift, other [2]float64 // rows and page bytes a day
	for _, s := range rep.swaps {
		for _, st := range s.steps {
			if len(st.log) == 0 {
				continue
			}
			var n, sz int64
			var parts []string
			for _, k := range sortedKinds(st.log) {
				n += st.log[k][0]
				sz += st.log[k][1]
				parts = append(parts, fmt.Sprintf("%s %d", k, st.log[k][0]))
			}
			fmt.Fprintf(&b, "  %-24s %-30s %-28s %5d B, %5.0f B of pages\n",
				s.label, st.label, strings.Join(parts, ", "), sz, float64(sz)*perByte)
			sum, times := &other, daySwaps/2.0
			switch st.label {
			case "cart word: bin_landed":
				sum, times = &landing, dayLandings/2.0
			case "cart word: bin_picked_up":
				sum, times = &lift, dayLifts/2.0
			}
			sum[0] += times * float64(n)
			sum[1] += times * float64(sz) * perByte
		}
	}
	fmt.Fprintf(&b, "  a day: %d landings %.0f rows %.3f MB; %d lifts %.0f rows %.3f MB; %d swaps' other windows %.0f rows %.3f MB.\n",
		dayLandings, landing[0], landing[1]/1e6, dayLifts, lift[0], lift[1]/1e6, daySwaps, other[0], other[1]/1e6)
	day += landing[1] + lift[1] + other[1]

	keep := day * logKeepDays
	verdict := "under"
	if keep/1e6 >= logGateMB {
		verdict = "OVER"
	}
	fmt.Fprintf(&b, "A day at %d readings, %d draws and %d swaps (%d landings, %d lifts): %.2f MB; %d days kept: %.1f MB, %s the %d MB gate.\n",
		dayPolls, dayDraws, daySwaps, dayLandings, dayLifts, day/1e6, logKeepDays, keep/1e6, verdict, logGateMB)
	return b.String()
}

// sortedKinds is a window's log kinds in order.
func sortedKinds(m map[string][2]int64) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// dayRow is one line of the projection, in units a day.
type dayRow struct {
	label                                      string
	per                                        float64
	stmts, writes, commits, rows, frames, msgs float64
	readsVary                                  bool
}

func (d dayRow) plus(x tally, n float64) dayRow {
	_, w := x.split()
	d.readsVary = d.readsVary || x.readsVary
	d.stmts += n * float64(x.stmts)
	d.writes += n * float64(w)
	d.commits += n * float64(x.commits)
	d.rows += n * float64(x.rowsChanged())
	d.frames += n * float64(x.frames)
	d.msgs += n * float64(len(x.msgs))
	return d
}

// Springfield's day, as the plant's Edge counted it: counted polls, swaps (the
// landings and lifts Core sent) and heartbeats.
const (
	dayPolls    = 37000
	daySwaps    = 135 // the middle of 110-160
	dayLandings = 109
	dayLifts    = 148
	dayBeats    = 1440
	dayReports  = 1440
)

// projection scales the measured windows to Springfield's day. Polls follow
// springfieldMix; a counted poll's flush is charged windowsPerPoll times; a
// swap is the mean of the consume and produce swaps without their cart words,
// which are charged per landing and per lift, each window's log page with it;
// beats repeat the five measured minutes; the drain and the outbox purge are
// charged per message and per row at the swaps' rate, one sent row purged for
// each written (the steady state; the purge's statements are an upper bound,
// a purge of a swap's rows against one of hours of them). exact as for
// render: false prints "~" for the frames, which carry the outbox windows'
// page jitter.
func (rep costReport) projection(exact bool) string {
	polls := map[string]pollCost{}
	for _, p := range rep.polls {
		polls[p.key] = p
	}
	var rows []dayRow
	var poll, flush, page dayRow
	poll.label, flush.label = "counted polls (the mix)", "  their 5 s flushes"
	page.label = "  their log pages"
	var pageBytes float64
	for _, m := range springfieldMix() {
		n := dayPolls * m.share
		p := polls[m.key]
		poll.per += n
		poll = poll.plus(p.pass, n)
		flush.per += n * m.windowsPerPoll
		flush = flush.plus(p.flush, n*m.windowsPerPoll)
		page.per += n
		page = page.plus(p.logPage, n)
		pageBytes += n * float64(p.logBytes)
	}
	// A poll's rows ring the shipper once a row, and it holds one ring: the
	// page's read, then at most one read with nothing new (the upper bound).
	empty := dayRow{label: "  their empty log reads (at most)", per: dayPolls}.plus(rep.timers.empty, dayPolls)
	rows = append(rows, poll, flush, page, empty)

	var order, landing, lift, swapPages dayRow
	order.label, landing.label, lift.label = "swaps: orders, release, flush", "  cart word: bin_landed", "  cart word: bin_picked_up"
	order.per, landing.per, lift.per = daySwaps, dayLandings, dayLifts
	swapPages.label = "  their log pages"
	var swapPageBytes float64
	timesADay := func(label string) float64 {
		switch label {
		case "cart word: bin_landed":
			return dayLandings / 2.0
		case "cart word: bin_picked_up":
			return dayLifts / 2.0
		}
		return daySwaps / 2.0
	}
	for _, s := range rep.swaps {
		for _, st := range s.steps {
			switch st.label {
			case "cart word: bin_landed":
				landing = landing.plus(st.tally, timesADay(st.label))
			case "cart word: bin_picked_up":
				lift = lift.plus(st.tally, timesADay(st.label))
			default:
				order = order.plus(st.tally, timesADay(st.label))
			}
		}
		for _, p := range s.pages {
			n := timesADay(p.after)
			swapPages.per += n * float64(p.pages)
			swapPages = swapPages.plus(p.tally, n)
			swapPageBytes += n * float64(p.bytes)
		}
	}
	rows = append(rows, order, landing, lift, swapPages)

	beat := dayRow{label: "heartbeats: body and ack", per: dayBeats}
	for _, bt := range rep.timers.beats {
		if !strings.Contains(bt.label, "without the log") { // the before, beside the body sent
			beat = beat.plus(bt.tally, dayBeats/5.0)
		}
	}
	report := dayRow{label: "lineside reports", per: dayReports}.plus(rep.timers.report, dayReports)
	rows = append(rows, beat, report)

	var msgs float64
	for _, r := range rows {
		msgs += r.msgs
	}
	var drained, purged tally
	var sent, purgedRows int64
	for _, s := range rep.swaps {
		drained, purged = drained.add(s.drain), purged.add(s.purge)
		sent, purgedRows = sent+s.sent, purgedRows+s.purged
	}
	drain := dayRow{label: "drain: send and ack each message", per: msgs}.plus(drained, msgs/float64(sent))
	purge := dayRow{label: "outbox purge (rows)", per: msgs}.plus(purged, msgs/float64(purgedRows))
	bt := rep.batch
	var written int64 // the rows the run wrote, a day of which the purge deletes
	for _, k := range bt.logKinds {
		written += k[0]
	}
	logRows := float64(written) / float64(bt.polls) * dayPolls
	logPurge := dayRow{label: "log purge (rows)", per: logRows}.plus(bt.logPurge, logRows/float64(bt.logRows))
	rows = append(rows, drain, purge, logPurge)

	var b strings.Builder
	frame := float64(rep.pageSize + 24)
	fmt.Fprintf(&b, "\nPER DAY at Springfield's rate: %d counted polls, %d swaps (%d landings, %d lifts), %d beats.\n",
		dayPolls, daySwaps, dayLandings, dayLifts, dayBeats)
	fmt.Fprintf(&b, "Mix, share of counted polls and flush windows per poll:")
	for _, m := range springfieldMix() {
		fmt.Fprintf(&b, " %s %.2f%% x%.3f;", m.key, 100*m.share, m.windowsPerPoll)
	}
	fmt.Fprintf(&b, "\n%-36s %8s %9s %9s %9s %9s %9s %9s %8s\n",
		"item", "per day", "stmts", "writes", "commits", "rows", "frames", "WAL MB", "msgs")
	wal := func(frames float64) (string, string) {
		if !exact {
			return "~", "~"
		}
		return fmt.Sprintf("%.0f", frames), fmt.Sprintf("%.1f", frames*frame/1e6)
	}
	stmts := func(r dayRow) string {
		if !exact && r.readsVary {
			return "~"
		}
		return fmt.Sprintf("%.0f", r.stmts)
	}
	var total dayRow
	for _, r := range rows {
		f, mb := wal(r.frames)
		fmt.Fprintf(&b, "%-36s %8.0f %9s %9.0f %9.0f %9.0f %9s %9s %8.0f\n",
			r.label, r.per, stmts(r), r.writes, r.commits, r.rows, f, mb, r.msgs)
		total.stmts += r.stmts
		total.writes += r.writes
		total.commits += r.commits
		total.rows += r.rows
		total.frames += r.frames
		total.msgs += r.msgs
		total.readsVary = total.readsVary || r.readsVary
	}
	f, mb := wal(total.frames)
	fmt.Fprintf(&b, "%-36s %8s %9s %9.0f %9.0f %9.0f %9s %9s %8.0f\n",
		"the day", "", stmts(total), total.writes, total.commits, total.rows, f, mb, total.msgs)
	if exact {
		fmt.Fprintf(&b, "log.page messages, published direct (not in msgs): %.0f a day from the counted polls, %.1f MB;\n",
			page.per, pageBytes/1e6)
		fmt.Fprintf(&b, "%.0f from the swaps' windows, %.2f MB.\n", swapPages.per, swapPageBytes/1e6)
	}
	return b.String()
}

var spaces = regexp.MustCompile(`\s+`)

// breakdown lists a window's statements in order, each write with the commit
// it ended in ("c3", the window's third), and the rows changed by table.
func breakdown(x tally) string {
	var b strings.Builder
	ci := 0
	for i, s := range x.sql {
		for ci < len(x.commitAt) && x.commitAt[ci] < int64(i+1) {
			ci++
		}
		mark := "-"
		if ci < len(x.commitAt) && isWrite(s) {
			mark = fmt.Sprintf("c%d", ci+1)
		}
		q := strings.TrimSpace(spaces.ReplaceAllString(s, " "))
		if len(q) > 110 {
			q = q[:110] + "..."
		}
		fmt.Fprintf(&b, "  %3d %-4s %s\n", i+1, mark, q)
	}
	var keys []string
	for k := range x.rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %d", k, x.rows[k]))
	}
	fmt.Fprintf(&b, "      rows: %s; commits %d, rollbacks %d, outbox %v\n", strings.Join(parts, ", "), x.commits,
		x.rollbacks, x.msgs)
	return b.String()
}

// isWrite reports whether a statement's verb writes.
func isWrite(q string) bool {
	q = strings.ToUpper(strings.TrimSpace(q))
	for _, v := range []string{"INSERT", "UPDATE", "DELETE", "REPLACE"} {
		if strings.HasPrefix(q, v) {
			return true
		}
	}
	return strings.HasPrefix(q, "WITH") && (strings.Contains(q, "INSERT") || strings.Contains(q, "UPDATE") ||
		strings.Contains(q, "DELETE"))
}
