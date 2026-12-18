package engine

// run_twice_test.go: every inbound handler run a second time on one envelope,
// as Kafka redelivers what the Edge handled and did not commit. Each row puts
// the Edge where its message does work, delivers it, runs what may happen in
// between (twiceWorld.between), and delivers it again: on the same engine and
// on a fresh one over the same database (what a crash leaves). The Edge after
// the copy must be the Edge before it (every table row, every direct send, the
// bins copy) but for what is let through by name: twiceTouched and
// twiceRow.restamps, twiceRow.asks, twiceRow.knownRed. The rows are keyed by
// buildInboundRouter's keys (protocol.AllTypes, protocol.EdgeInboundSubjects),
// and a key with no row fails (TestRunTwice_EveryInboundKey).

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/messaging"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/stationlog"
	"shingoedge/uop"
)

// intoNextSecond waits until the wall clock has entered the next second, so a
// timestamp the copy writes again (SQLite's datetime('now') has one-second
// resolution) differs from the first and shows.
func intoNextSecond() {
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 20*time.Millisecond)))
}

// spawnWatch is the goGroup.seen testEngine sets: it counts the goroutines the
// group spawned that have not returned, by where each was spawned. A spawn is
// counted when it is made, before its goroutine starts, and one spawned by
// another is counted before that one returns, so a wait begun after a call
// sees all it handed off. One a stopped group refuses is counted and does not
// end: wait on an engine not stopped.
type spawnWatch struct {
	mu      sync.Mutex
	running map[string]int // spawn site -> its goroutines not returned
	total   int
	quiet   chan struct{} // closed while total is 0
}

func newSpawnWatch() *spawnWatch {
	quiet := make(chan struct{})
	close(quiet)
	return &spawnWatch{running: map[string]int{}, quiet: quiet}
}

func (s *spawnWatch) wrap(fn func()) func() {
	site := spawnSite()
	s.mu.Lock()
	if s.total == 0 {
		s.quiet = make(chan struct{})
	}
	s.total++
	s.running[site]++
	s.mu.Unlock()
	return func() {
		defer s.done(site)
		fn()
	}
}

func (s *spawnWatch) done(site string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[site]--; s.running[site] == 0 {
		delete(s.running, site)
	}
	if s.total--; s.total == 0 {
		close(s.quiet)
	}
}

// wait returns nil once no goroutine the group spawned is running, or, at
// limit, how many still run from each spawn site.
func (s *spawnWatch) wait(limit time.Duration) []string {
	s.mu.Lock()
	quiet := s.quiet
	s.mu.Unlock()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-quiet:
		return nil
	case <-timer.C:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var left []string
	for site, n := range s.running {
		left = append(left, fmt.Sprintf("%d spawned at %s", n, site))
	}
	sort.Strings(left)
	return left
}

// spawnSite is the caller of goGroup.spawn, as its function at file:line.
func spawnSite() string {
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
	for spawn := false; ; {
		f, more := frames.Next()
		if spawn {
			return fmt.Sprintf("%s at %s:%d", strings.TrimPrefix(f.Function, "shingoedge/engine."), filepath.Base(f.File), f.Line)
		}
		spawn = strings.Contains(f.Function, "goGroup") && strings.HasSuffix(f.Function, ".spawn")
		if !more {
			return "(a spawn this watch cannot place)"
		}
	}
}

// twiceSettleLimit bounds settle's wait: work a delivery handed off that is
// still running after it is wedged.
const twiceSettleLimit = 30 * time.Second

// settle waits until every goroutine the world's engine spawned has returned
// (spawnWatch), so the work a delivery handed off (a carrier sent back) is in
// the Edge before the Edge is read, whatever the machine's load. At
// twiceSettleLimit it fails the row, naming each spawn still running.
func (w *twiceWorld) settle() {
	w.t.Helper()
	watch, ok := w.eng.loops.seen.(*spawnWatch)
	if !ok {
		w.t.Fatal("the world's engine has no spawnWatch on its group (testEngine sets one): the row cannot wait for what its delivery hands off")
	}
	if left := watch.wait(twiceSettleLimit); len(left) > 0 {
		w.t.Fatalf("after %s the engine's handed-off work was still running: %s", twiceSettleLimit, strings.Join(left, "; "))
	}
}

// twiceWorld is one Edge under a run-twice row: its database, the engine and
// the order-channel handler the inbound table calls, and how a crash replaces
// them.
type twiceWorld struct {
	t       *testing.T
	db      *store.DB
	eng     *Engine
	handler *messaging.EdgeHandler
	// restart replaces eng and handler with fresh ones over db.
	restart func(w *twiceWorld)
	// between is what happens after the first delivery; nil for nothing. A
	// person's act or a stroke happens once. A message Core sent after the
	// first (betweenArrives) is redelivered after the copy: Core makes its
	// topics with one partition (messaging.Client.ensureTopics in shingo-core)
	// and a commit covers every offset below it, so Kafka replays from the
	// last offset committed, in order.
	between        func(w *twiceWorld)
	betweenArrives bool
	// afterRestart puts back on a fresh engine what Core's feeds would hand it
	// again at boot (a loader list); nil for nothing.
	afterRestart func(w *twiceWorld)

	mu   sync.Mutex
	sent []string
}

// worldOf is a run-twice world over a release harness; its restart is the
// harness's.
func worldOf(h *relHarness) *twiceWorld {
	w := &twiceWorld{t: h.t, db: h.db}
	w.restart = func(w *twiceWorld) {
		h.restart()
		w.eng, w.handler = h.eng, h.handler
	}
	w.eng, w.handler = h.eng, h.handler
	return w
}

// worldOver is a run-twice world over an engine a fixture built
// (testEngine), wired as engine.Start wires the inbound path: the order
// manager emits onto the bus with the message hooks set, and the uop mutator
// is the delta sink.
func worldOver(t *testing.T, eng *Engine) *twiceWorld {
	t.Helper()
	w := &twiceWorld{t: t, db: eng.db}
	w.restart = func(w *twiceWorld) {
		fresh := testEngine(t, w.db)
		fresh.orderMgr = orders.NewManager(w.db, &orderEmitter{bus: fresh.Events}, "test.station")
		fresh.wireEventHandlers()
		fresh.SetInventoryDeltaSink(uop.New(w.db, "test.station", w.db, w.db))
		w.eng, w.handler = fresh, newEdgeHandlerFor(fresh)
	}
	w.eng, w.handler = eng, newEdgeHandlerFor(eng)
	return w
}

// wire records what the engine sends direct (Engine.SetSendFunc), hands an
// order.error's rows to the bins copy as the composition root does, and gives
// the engine the order reconcile engine.New builds (testEngine leaves it out).
func (w *twiceWorld) wire() {
	if w.eng.coreSync == nil {
		w.eng.coreSync = newCoreSyncService(w.eng)
	}
	w.eng.SetSendFunc(func(env *protocol.Envelope) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.sent = append(w.sent, twiceSentLine(env))
		return nil
	})
	w.handler.ApplyRows = w.eng.ApplyNodeBinsRows
}

func (w *twiceWorld) sends() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.sent...)
}

// twiceSentLine is a direct send as the diff prints it: its type, and the subject
// and body of a Data envelope.
func twiceSentLine(env *protocol.Envelope) string {
	if env.Type != protocol.TypeData {
		return env.Type + " " + string(env.Payload)
	}
	var d protocol.Data
	if err := env.DecodePayload(&d); err != nil {
		return "data (undecodable)"
	}
	return "data:" + d.Subject + " " + string(d.Body)
}

// twiceRow is one inbound key driven in one state.
type twiceRow struct {
	key  string // an envelope type, or "data:" + a Data subject
	name string // the state the message meets
	// prep builds the world and returns the delivery: what the inbound table
	// calls for the key, on the world's current engine and handler.
	prep func(t *testing.T) (*twiceWorld, func(w *twiceWorld))
	// inert, when set, says why the first delivery changes nothing here (a
	// no-op, or a message whose whole effect is memory the row cannot read);
	// otherwise a first delivery that changed nothing fails the row, which
	// then tested nothing.
	inert string
	// restamps are the further table.column clocks this row's copy may stamp
	// again, each with its reason at the row.
	restamps []string
	// logs are the station log's row kinds this row's copy may write again,
	// each with its reason at the row: a copy whose writes land again leaves
	// the seat as it was and says so in the log.
	logs []string
	// knownRed, when set, names what turns the row green: it is skipped
	// unless SHINGO_KNOWN_RED=1 (scripts/gate-skips.txt).
	knownRed string
	// asks are the direct sends a copy may make again (by their twiceSentLine
	// prefix), each a request for Core's state or a re-announce of the Edge's
	// own, which Core answers or upserts the same way twice; the row's name
	// says which.
	asks []string
}

// twiceTouched is the columns a second delivery may stamp again, by table
// ("" for every table): when a row was last written or a copy last heard. A
// copy is a second hearing of the message, and these clocks mean touched, not
// progressed (store/orders.LatestHistoryTimesForStatus says so for
// orders.updated_at). The one decision that reads one, the anomaly board's
// staleness bounds (store/reconciliation.ListAnomalies: 30 minutes, two hours
// waiting for material, 10 for a delivered order), moves by the copy's lag,
// once.
var twiceTouched = map[string][]string{
	"":               {"updated_at"},
	"feed_copy":      {"received_at", "confirmed_at"},
	"sourcing_state": {"synced_at"},
}

// twiceTouchedColumn reports whether table's column is a clock a copy may stamp again.
func twiceTouchedColumn(table, column string) bool {
	for _, c := range append(append([]string(nil), twiceTouched[""]...), twiceTouched[table]...) {
		if c == column {
			return true
		}
	}
	return false
}

// twiceState is everything a second delivery must leave as the first did.
type twiceState struct {
	tables map[string][]string
	sent   int
	bins   string
}

func readTwiceState(t *testing.T, w *twiceWorld, restamps []string) twiceState {
	t.Helper()
	st := twiceState{tables: dumpEdgeTables(t, w.db, restamps), sent: len(w.sends())}
	if c := w.eng.nodeBins.Load(); c != nil {
		b, err := json.Marshal(c.snap)
		testutil.MustNoErr(t, err, "marshal the bins copy")
		st.bins = string(b)
	}
	return st
}

// twiceSep joins a dumped row's cells.
const twiceSep = "\x1f"

// dumpEdgeTables is every row of every table, each row its columns in order,
// each table's rows sorted. sqlite_sequence is left out: it counts the
// AUTOINCREMENT ids handed out, and an insert that its conflict clause drops
// still takes one, so it moves with no row written.
func dumpEdgeTables(t *testing.T, db *store.DB, restamps []string) map[string][]string {
	t.Helper()
	var tables []string
	rows, err := db.DB.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name <> 'sqlite_sequence' ORDER BY name`)
	testutil.MustNoErr(t, err, "list tables")
	for rows.Next() {
		var name string
		testutil.MustNoErr(t, rows.Scan(&name), "scan a table name")
		tables = append(tables, name)
	}
	testutil.MustNoErr(t, rows.Err(), "list tables")
	rows.Close()
	out := make(map[string][]string, len(tables))
	for _, table := range tables {
		out[table] = dumpEdgeTable(t, db.DB, table, restamps)
	}
	return out
}

func dumpEdgeTable(t *testing.T, db *sql.DB, table string, restamps []string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT * FROM "` + strings.ReplaceAll(table, `"`, `""`) + `"`)
	testutil.MustNoErr(t, err, "read "+table)
	defer rows.Close()
	cols, err := rows.Columns()
	testutil.MustNoErr(t, err, "columns of "+table)
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		testutil.MustNoErr(t, rows.Scan(ptrs...), "scan "+table)
		cells := make([]string, len(cols))
		for i, v := range vals {
			if twiceTouchedColumn(table, cols[i]) || slices.Contains(restamps, table+"."+cols[i]) {
				v = "(touched)"
			}
			cells[i] = cols[i] + "=" + twiceValue(v)
		}
		out = append(out, strings.Join(cells, twiceSep))
	}
	testutil.MustNoErr(t, rows.Err(), "read "+table)
	sort.Strings(out)
	return out
}

func twiceValue(v any) string {
	switch v := v.(type) {
	case nil:
		return "NULL"
	case string:
		if v == "(touched)" {
			return v
		}
		return strconv.Quote(v)
	case []byte:
		return strconv.Quote(string(v))
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano)
	default:
		return fmt.Sprint(v)
	}
}

// twiceDiff names what changed from one state to the next: each row a table
// lost or gained (a row whose first cell, its key, is in both, as the columns
// that changed), each message sent direct but the asks a copy may repeat, and
// the bins copy unless it reads as heard (a copy that holds again what the
// first delivery held is the same Edge, after a restart emptied it).
func twiceDiff(one, two twiceState, sends, asks []string, heard string) []string {
	var out []string
	var names []string
	for name := range two.tables {
		names = append(names, name)
	}
	for name := range one.tables {
		if _, ok := two.tables[name]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		gone := twiceRowsOnlyIn(one.tables[name], two.tables[name])
		came := twiceRowsOnlyIn(two.tables[name], one.tables[name])
		for _, g := range gone {
			gc := strings.Split(g, twiceSep)
			if i := twiceRowKeyed(came, gc[0]); i >= 0 {
				cc := strings.Split(came[i], twiceSep)
				came = append(came[:i], came[i+1:]...)
				var changed []string
				for j := range gc {
					if j < len(cc) && gc[j] != cc[j] {
						changed = append(changed, gc[j]+" -> "+strings.SplitN(cc[j], "=", 2)[1])
					}
				}
				out = append(out, "  "+name+" "+gc[0]+": "+strings.Join(changed, "; "))
				continue
			}
			out = append(out, "  "+name+" - "+strings.ReplaceAll(g, twiceSep, " "))
		}
		for _, c := range came {
			if name == "outbox" && twiceIsAsk(c, asks) {
				continue
			}
			out = append(out, "  "+name+" + "+strings.ReplaceAll(c, twiceSep, " "))
		}
	}
	for _, s := range sends[one.sent:two.sent] {
		if !slices.ContainsFunc(asks, func(a string) bool { return strings.HasPrefix(s, a) }) {
			out = append(out, "  sent "+s)
		}
	}
	if one.bins != two.bins && two.bins != heard {
		out = append(out, "  bins copy "+one.bins+" -> "+two.bins)
	}
	return out
}

// twiceIsAsk reports whether an outbox row is one of the asks a copy may repeat.
func twiceIsAsk(row string, asks []string) bool {
	return slices.ContainsFunc(asks, func(a string) bool {
		return strings.Contains(row, twiceSep+`msg_type="`+strings.TrimPrefix(a, "data:")+`"`)
	})
}

// twiceRowKeyed is the index of the first row whose first cell is key, or -1.
func twiceRowKeyed(rows []string, key string) int {
	for i, r := range rows {
		if strings.SplitN(r, twiceSep, 2)[0] == key {
			return i
		}
	}
	return -1
}

// twiceRowsOnlyIn is the rows of a that b does not have, counted as a multiset.
func twiceRowsOnlyIn(a, b []string) []string {
	have := map[string]int{}
	for _, r := range b {
		have[r]++
	}
	var out []string
	for _, r := range a {
		if have[r] > 0 {
			have[r]--
			continue
		}
		out = append(out, r)
	}
	return out
}

// twiceKeys is every key the inbound table registers: each envelope type but
// Data, and each Data subject the Edge receives.
func twiceKeys() []string {
	var keys []string
	for _, typ := range protocol.AllTypes() {
		if typ != protocol.TypeData {
			keys = append(keys, typ)
		}
	}
	for _, s := range protocol.EdgeInboundSubjects() {
		keys = append(keys, "data:"+s)
	}
	return keys
}

// TestRunTwice_EveryInboundKey drives every row in both modes and fails each
// whose second delivery changed the Edge, naming what changed. The rows are
// the census of the Edge's inbound handlers: a key with no row fails, and so
// does a row whose key the Edge does not receive.
func TestRunTwice_EveryInboundKey(t *testing.T) {
	t.Parallel()
	rows := twiceRows()
	has := map[string]bool{}
	for _, r := range rows {
		has[r.key] = true
	}
	keys := map[string]bool{}
	for _, k := range twiceKeys() {
		keys[k] = true
		if !has[k] {
			t.Errorf("inbound %s has no run-twice row: add one to twiceRows (run_twice_test.go)", k)
		}
	}
	for k := range has {
		if !keys[k] {
			t.Errorf("run-twice row %s names nothing the Edge receives: delete it or fix its key", k)
		}
	}
	// A row mostly waits (into the next second, and for the work its
	// deliveries hand off), so the rows run on twiceWorkers goroutines of
	// their own rather than holding the package's -parallel slots while they
	// wait (testing.T.Run may be called from several goroutines at once).
	type job struct {
		r       twiceRow
		restart bool
	}
	jobs := make(chan job)
	var wg sync.WaitGroup
	for range twiceWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				mode := "again"
				if j.restart {
					mode = "after a restart"
				}
				t.Run(j.r.key+"/"+j.r.name+"/"+mode, func(t *testing.T) { runTwice(t, j.r, j.restart) })
			}
		}()
	}
	for _, r := range rows {
		for _, restart := range []bool{false, true} {
			jobs <- job{r, restart}
		}
	}
	close(jobs)
	wg.Wait()
}

// twiceWorkers is how many rows run at once.
const twiceWorkers = 16

func runTwice(t *testing.T, r twiceRow, restart bool) {
	if r.knownRed != "" && os.Getenv("SHINGO_KNOWN_RED") == "" {
		t.Skipf("run-twice red pin, red until %s; run with SHINGO_KNOWN_RED=1", r.knownRed)
	}
	w, deliver := r.prep(t)
	w.wire()
	w.settle()
	zero := readTwiceState(t, w, r.restamps)
	deliver(w)
	if w.between != nil {
		w.between(w)
	}
	w.settle()
	one := readTwiceState(t, w, r.restamps)
	if first := twiceDiff(zero, one, w.sends(), nil, zero.bins); len(first) == 0 && r.inert == "" {
		t.Fatalf("the first delivery changed nothing: the row puts the Edge nowhere its message does work")
	} else if len(first) > 0 && r.inert != "" {
		t.Errorf("the row says the first delivery is inert (%s), and it changed:\n%s", r.inert, strings.Join(first, "\n"))
	}
	intoNextSecond()
	heard, before := one.bins, one
	if restart {
		// The crash: what the first delivery left in memory is gone, so the
		// second is measured against the Edge the restart leaves.
		w.restart(w)
		if w.afterRestart != nil {
			w.afterRestart(w)
		}
		w.wire()
		w.settle()
		before = readTwiceState(t, w, r.restamps)
	}
	deliver(w)
	if w.betweenArrives {
		w.between(w)
	}
	w.settle()
	two := readTwiceState(t, w, r.restamps)
	diff := twiceDiff(before, two, w.sends(), r.asks, heard)
	diff = slices.DeleteFunc(diff, func(line string) bool {
		return strings.HasPrefix(line, "  station_log + ") && slices.ContainsFunc(r.logs, func(kind string) bool {
			return strings.Contains(line, `kind="`+kind+`"`)
		})
	})
	if len(diff) > 0 {
		t.Errorf("the second delivery changed the Edge:\n%s", strings.Join(diff, "\n"))
	}
}

// ── The rows ─────────────────────────────────────────────────────────────

// twiceOrder is an order on the harness's front node, delivering fxPart to
// fxPress, at status and Core's version (0: an older Core's order).
func twiceOrder(h *relHarness, uuid string, status protocol.Status, version int64) int64 {
	h.t.Helper()
	id, err := h.db.CreateOrder(uuid, orders.TypeRetrieve, &h.nodeID, false, 1, fxPress, "", fxInSrc,
		protocol.Height{}, false, fxPart, "", "")
	testutil.MustNoErr(h.t, err, "create "+uuid)
	_, err = h.db.DB.Exec(`UPDATE orders SET status=?, core_version=? WHERE id=?`, string(status), version, id)
	testutil.MustNoErr(h.t, err, "set "+uuid+"'s status and version")
	return id
}

// seatWorld is a release harness over a two-robot produce seat holding fxBin
// at fxCount (seedNode).
func seatWorld(t *testing.T) (*relHarness, *twiceWorld) {
	t.Helper()
	h := newRelHarness(t)
	h.seedNode(pairSpec{mode: protocol.SwapModeTwoRobot})
	return h, worldOf(h)
}

func twiceData(subject string) string { return "data:" + subject }

func twiceRows() []twiceRow {
	noop := func(typ string) twiceRow {
		return twiceRow{key: typ, name: "sent by the Edge, registered as a no-op", inert: "the table's handler is a no-op",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				_, w := seatWorld(t)
				return w, func(*twiceWorld) {}
			}}
	}
	rows := []twiceRow{
		noop(protocol.TypeOrderRequest), noop(protocol.TypeOrderCancel), noop(protocol.TypeOrderReceipt),
		noop(protocol.TypeOrderRedirect), noop(protocol.TypeComplexOrderRequest), noop(protocol.TypeOrderRelease),
		noop(protocol.TypeOrderIngest),
	}
	rows = append(rows, orderChannelRows()...)
	rows = append(rows, seatSubjectRows()...)
	rows = append(rows, feedSubjectRows()...)
	return rows
}

// orderChannelRows are the EdgeHandler's types.
func orderChannelRows() []twiceRow {
	return []twiceRow{
		{key: protocol.TypeOrderAck, name: "an order Core has not versioned",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := seatWorld(t)
				twiceOrder(h, "twice-ack", protocol.StatusSubmitted, 0)
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderAck(wire, &protocol.OrderAck{OrderUUID: "twice-ack", ShingoOrderID: 7, SourceNode: fxInSrc})
				}
			}},
		{key: protocol.TypeOrderWaybill, name: "a versioned order",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := seatWorld(t)
				twiceOrder(h, "twice-waybill", protocol.StatusInTransit, 3)
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderWaybill(wire, &protocol.OrderWaybill{OrderUUID: "twice-waybill", WaybillID: "WB-7",
						RobotID: "AMR-1", ETA: "2026-12-08T10:00:00Z"})
				}
			}},
		{key: protocol.TypeOrderWaybill, name: "an order Core has not versioned",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := seatWorld(t)
				twiceOrder(h, "twice-waybill0", protocol.StatusAcknowledged, 0)
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderWaybill(wire, &protocol.OrderWaybill{OrderUUID: "twice-waybill0", WaybillID: "WB-8",
						RobotID: "AMR-1", ETA: "2026-12-08T10:00:00Z"})
				}
			}},
		{key: protocol.TypeOrderUpdate, name: "a newer word of Core's",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := seatWorld(t)
				twiceOrder(h, "twice-update", protocol.StatusQueued, 2)
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderUpdate(wire, &protocol.OrderUpdate{OrderUUID: "twice-update",
						Status: string(protocol.StatusInTransit), Version: 3, RobotID: "AMR-1", ETA: "2026-12-08T10:00:00Z"})
				}
			}},
		{key: protocol.TypeOrderUpdate, name: "an older Core's push",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := seatWorld(t)
				twiceOrder(h, "twice-update0", protocol.StatusAcknowledged, 0)
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderUpdate(wire, &protocol.OrderUpdate{OrderUUID: "twice-update0",
						Status: string(protocol.StatusInTransit), RobotID: "AMR-1", ETA: "2026-12-08T10:00:00Z"})
				}
			}},
		{key: protocol.TypeOrderDelivered, name: "a versioned order before Core's delivered",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := seatWorld(t)
				twiceOrder(h, "twice-delivered", protocol.StatusInTransit, 3)
				bin := fxBin + 40
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderDelivered(wire, &protocol.OrderDelivered{OrderUUID: "twice-delivered",
						DeliveredAt: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), BinID: &bin, DeliveryNode: fxPress})
				}
			}},
		{key: protocol.TypeOrderDelivered, name: "a versioned order after Core's delivered",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := seatWorld(t)
				twiceOrder(h, "twice-delivered2", protocol.StatusInTransit, 3)
				coreWord(h.handler, "twice-delivered2", protocol.StatusDelivered, 4)
				bin := fxBin + 41
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderDelivered(wire, &protocol.OrderDelivered{OrderUUID: "twice-delivered2",
						DeliveredAt: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), BinID: &bin, DeliveryNode: fxPress})
				}
			}},
		{key: protocol.TypeOrderDelivered, name: "an older Core's order",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := seatWorld(t)
				twiceOrder(h, "twice-delivered0", protocol.StatusInTransit, 0)
				bin := fxBin + 42
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderDelivered(wire, &protocol.OrderDelivered{OrderUUID: "twice-delivered0",
						DeliveredAt: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), BinID: &bin, DeliveryNode: fxPress})
				}
			}},
		{key: protocol.TypeOrderDelivered, name: "a sequential partner's: the held leg is made",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				db := testEngineDB(t)
				eng, _, _, partnerNodeID, co := seedSequentialScenarioRaw(t, db, false)
				rewireOrdersOntoTheBus(eng)
				w := worldOver(t, eng)
				partnerID, _ := seqTaskOf(t, db, co.ID, partnerNodeID)
				if partnerID == nil {
					t.Fatal("fixture: the partner has no leg")
				}
				partner := orderRow(t, db, *partnerID)
				coreWord(w.handler, partner.UUID, protocol.StatusInTransit, 2)
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderDelivered(wire, &protocol.OrderDelivered{OrderUUID: partner.UUID,
						DeliveredAt: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)})
				}
			}},
		{key: protocol.TypeOrderError, name: "invalid_state to the release out, then a second press",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h := versionedPairAtItsWaits(t)
				h.mark()
				testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispPull(20)), "the tap")
				env := releaseEnvOf(t, h, "evac")
				uuid := h.order("evac").UUID
				w := worldOf(h)
				w.between = pressAgain(h.leg("evac"))
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderError(&protocol.Envelope{CorID: env}, &protocol.OrderError{OrderUUID: uuid,
						ErrorCode: "invalid_state", Detail: "stub: refused"})
				}
			}},
		{key: protocol.TypeOrderError, name: "manifest_sync_failed to the release out, then a second press",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h := versionedPairAtItsWaits(t)
				h.mark()
				testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispPull(20)), "the tap")
				env := releaseEnvOf(t, h, "evac")
				uuid := h.order("evac").UUID
				w := worldOf(h)
				w.between = pressAgain(h.leg("evac"))
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderError(&protocol.Envelope{CorID: env}, &protocol.OrderError{OrderUUID: uuid,
						ErrorCode: "manifest_sync_failed", Detail: "stub: claim mismatch"})
				}
			}},
		{key: protocol.TypeOrderError, name: "manifest_sync_failed to the release out",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h := versionedPairAtItsWaits(t)
				h.mark()
				testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispPull(20)), "the tap")
				env := releaseEnvOf(t, h, "evac")
				uuid := h.order("evac").UUID
				return worldOf(h), func(w *twiceWorld) {
					w.handler.HandleOrderError(&protocol.Envelope{CorID: env}, &protocol.OrderError{OrderUUID: uuid,
						ErrorCode: "manifest_sync_failed", Detail: "stub: claim mismatch"})
				}
			}},
		{key: protocol.TypeOrderError, name: "an older Core's no_source with rows",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := seatWorld(t)
				twiceOrder(h, "twice-error0", protocol.StatusSubmitted, 0)
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderError(wire, &protocol.OrderError{OrderUUID: "twice-error0", ErrorCode: "no_source",
						Detail: "nothing to fetch"})
				}
			}},
		{key: protocol.TypeOrderCancelled, name: "a versioned leg cancelled at its staging wait",
			inert: "a versioned order's notice does nothing: Core's tell ended the row, and the carrier on staging is Core's to take home",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				db := testEngineDB(t)
				_, nodeID, _, _, _, _ := seedChangeoverScenario(t, db)
				eng := testEngine(t, db)
				eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
				eng.wireEventHandlers()
				w := worldOver(t, eng)
				seedVersionedSupplyAtItsStagingWait(t, eng, w.handler, nodeID, "twice-cancelled", 3)
				coreWord(w.handler, "twice-cancelled", protocol.StatusCancelled, 4)
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderCancelled(wire, &protocol.OrderCancelled{OrderUUID: "twice-cancelled",
						Reason: "terminated at Core", PreviousStatus: string(protocol.StatusStaged)})
				}
			}},
		{key: protocol.TypeOrderCancelled, name: "an older Core's live order",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := seatWorld(t)
				twiceOrder(h, "twice-cancelled0", protocol.StatusQueued, 0)
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderCancelled(wire, &protocol.OrderCancelled{OrderUUID: "twice-cancelled0", Reason: "admin"})
				}
			}},
		{key: protocol.TypeOrderStaged, name: "at the station wait, then the operator's press",
			knownRed: "the Edge can tell a copy of Core's staged notice from Core's second one (a ruling: no guard exists that does not record the notices taken)",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h := versionedPairAtItsWaits(t)
				uuid := h.order("evac").UUID
				w := worldOf(h)
				w.between = pressAgain(h.leg("evac"))
				return w, func(w *twiceWorld) {
					first := 0
					w.handler.HandleOrderStaged(wire, &protocol.OrderStaged{OrderUUID: uuid, Detail: "parked",
						StationWait: &first, WaitKind: protocol.WaitKindStation})
				}
			}},
		{key: protocol.TypeOrderStaged, name: "Core holding the release out (settle)",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h := versionedPairAtItsWaits(t)
				h.mark()
				testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, dispPull(20)), "the tap")
				env := releaseEnvOf(t, h, "evac")
				uuid := h.order("evac").UUID
				return worldOf(h), func(w *twiceWorld) {
					first := 0
					w.handler.HandleOrderStaged(&protocol.Envelope{CorID: env}, &protocol.OrderStaged{OrderUUID: uuid,
						Detail: "settling", StationWait: &first, WaitKind: protocol.WaitKindSettle})
				}
			}},
		{key: protocol.TypeOrderStaged, name: "an older Core's leg in transit",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := seatWorld(t)
				twiceOrder(h, "twice-staged0", protocol.StatusInTransit, 0)
				return w, func(w *twiceWorld) {
					w.handler.HandleOrderStaged(wire, &protocol.OrderStaged{OrderUUID: "twice-staged0", Detail: "parked"})
				}
			}},
		{key: protocol.TypeOrderSkipped, name: "a changeover's supply leg",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h := newRelHarness(t)
				h.changeover(coSpec{mode: protocol.SwapModeTwoRobot})
				uuid := h.order("supply").UUID
				return worldOf(h), func(w *twiceWorld) {
					w.handler.HandleOrderSkipped(wire, &protocol.OrderSkipped{OrderUUID: uuid, ErrorCode: "no_source_bin",
						Detail: "source emptied"})
				}
			}},
	}
}

// pressAgain is the operator's RELEASE on a leg after the first delivery.
func pressAgain(id int64) func(w *twiceWorld) {
	return func(w *twiceWorld) {
		w.t.Helper()
		testutil.MustNoErr(w.t, w.eng.ReleaseOrderWithLineside(id, dispPull(20)), "the operator's press")
	}
}

// seatSubjectRows are the subjects that write a seat, an order or a notice.
func seatSubjectRows() []twiceRow {
	return []twiceRow{
		{key: twiceData(protocol.SubjectBinLanded), name: "an empty seat",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h := newRelHarness(t)
				h.seedNode(pairSpec{mode: protocol.SwapModeTwoRobot, unstamped: true})
				w := worldOf(h)
				w.between = func(w *twiceWorld) { twiceStrokes(w, 3) }
				return w, func(w *twiceWorld) {
					w.eng.HandleBinLanded(protocol.BinLanded{BinID: fxBin, CoreNodeName: fxPress, Count: 40, Epoch: 2,
						PayloadCode: fxPart, PayloadKnown: true, PlacedSeq: 500})
				}
			}},
		{key: twiceData(protocol.SubjectBinLanded), name: "a seat repair's landing over the cart its ask saw",
			// The copy meets the repaired cart where the ask saw fxBin: refused.
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				_, w := landedSeat(t)
				twiceSeatRepair(w)
				seq := int64(500)
				return w, func(w *twiceWorld) {
					w.eng.HandleBinLanded(protocol.BinLanded{BinID: fxBin + 1, CoreNodeName: fxPress, Count: 35, Epoch: 3,
						PayloadCode: fxPart, PayloadKnown: true, Repair: &protocol.SeatSaw{BinID: fxBin, PlacedSeq: &seq}})
				}
			}},
		{key: twiceData(protocol.SubjectBinPickedUp), name: "the order's station, its seat holding the cart",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h := newRelHarness(t)
				h.seedNode(pairSpec{mode: protocol.SwapModeTwoRobot, unstamped: true})
				h.eng.HandleBinLanded(protocol.BinLanded{BinID: fxBin, CoreNodeName: fxPress, Count: 40, Epoch: 2,
					PayloadCode: fxPart, PayloadKnown: true, PlacedSeq: 500})
				twiceOrder(h, "twice-pickup", protocol.StatusInTransit, 3)
				return worldOf(h), func(w *twiceWorld) {
					w.eng.HandleBinPickedUpMessage(protocol.BinPickedUp{OrderUUID: "twice-pickup", BinID: fxBin, Location: fxPress,
						PickedUpAt: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), Epoch: 3, PlacedSeq: 501})
				}
			}},
		{key: twiceData(protocol.SubjectBinPickedUp), name: "a claimant without the order",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h := newRelHarness(t)
				h.seedNode(pairSpec{mode: protocol.SwapModeTwoRobot, unstamped: true})
				h.eng.HandleBinLanded(protocol.BinLanded{BinID: fxBin, CoreNodeName: fxPress, Count: 40, Epoch: 2,
					PayloadCode: fxPart, PayloadKnown: true, PlacedSeq: 500})
				return worldOf(h), func(w *twiceWorld) {
					w.eng.HandleBinPickedUpMessage(protocol.BinPickedUp{OrderUUID: "another-station", BinID: fxBin, Location: fxPress,
						PickedUpAt: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), Epoch: 3, PlacedSeq: 501})
				}
			}},
		{key: twiceData(protocol.SubjectBinReturn), name: "a cancelled order's bin",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				_, w := seatWorld(t)
				return w, func(w *twiceWorld) {
					w.eng.HandleBinReturn(protocol.BinReturn{OrderUUID: "twice-return", BinLabel: "BIN-9", State: "returning",
						Destination: fxInSrc, At: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)})
				}
			}},
		{key: twiceData(protocol.SubjectUOPAdjustment), name: "a count at its declaration's row, then strokes",
			// Core names the row of this station's log it declared the count
			// at (UOPAdjustment.LogID; the owner's CS41: "the Edge applies it
			// with countAtRow"). The first lands at the row and writes its
			// count row after it, which supersedes the copy (countAtRow):
			// nothing is written again, over the strokes since or otherwise.
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h := newRelHarness(t)
				h.seedNode(pairSpec{mode: protocol.SwapModeTwoRobot, unstamped: true})
				h.eng.HandleBinLanded(protocol.BinLanded{BinID: fxBin, CoreNodeName: fxPress, Count: 40, Epoch: 2,
					PayloadCode: fxPart, PayloadKnown: true, PlacedSeq: 500})
				at, err := stationlog.Head(h.db.DB)
				testutil.MustNoErr(t, err, "the row the count is declared at")
				w := worldOf(h)
				// The strokes, flushed as the accumulator's interval flushes
				// them: a crash loses an unflushed stroke whether or not a copy
				// follows, and that loss is the crash's.
				w.between = func(w *twiceWorld) {
					twiceStrokes(w, 3)
					w.eng.deltaSink().Flush()
				}
				return w, func(w *twiceWorld) {
					w.eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: fxBin, CoreNodeName: fxPress, NewRemaining: 30,
						Actor: "person:twice", Epoch: 2, LogEra: at.Era, LogID: at.ID})
				}
			}},
		{key: twiceData(protocol.SubjectUOPAdjustment), name: "a Released for the cart seated",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h := newRelHarness(t)
				h.seedNode(pairSpec{mode: protocol.SwapModeTwoRobot, unstamped: true})
				h.eng.HandleBinLanded(protocol.BinLanded{BinID: fxBin, CoreNodeName: fxPress, Count: 40, Epoch: 2,
					PayloadCode: fxPart, PayloadKnown: true, PlacedSeq: 500})
				return worldOf(h), func(w *twiceWorld) {
					w.eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: fxBin, CoreNodeName: fxPress, Actor: "ui",
						Released: true, PlacedSeq: 501, Epoch: 2})
				}
			}},
		{key: twiceData(protocol.SubjectBinEpochRefresh), name: "the cart seated",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h := newRelHarness(t)
				h.seedNode(pairSpec{mode: protocol.SwapModeTwoRobot, unstamped: true})
				h.eng.HandleBinLanded(protocol.BinLanded{BinID: fxBin, CoreNodeName: fxPress, Count: 40, Epoch: 2,
					PayloadCode: fxPart, PayloadKnown: true, PlacedSeq: 500})
				return worldOf(h), func(w *twiceWorld) {
					w.eng.HandleBinEpochRefresh(protocol.BinEpochRefresh{BinID: fxBin, CoreNodeName: fxPress, Epoch: 5})
				}
			}},
		{key: twiceData(protocol.SubjectOrderProjected), name: "an order this Edge does not hold",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				_, w := seatWorld(t)
				return w, func(w *twiceWorld) {
					if _, err := w.eng.ApplyOrderProjection(protocol.OrderProjection{OrderUUID: "twice-projected",
						OrderType: protocol.OrderTypeMove, Status: string(protocol.StatusQueued), Quantity: 1,
						SourceNode: fxInSrc, DeliveryNode: fxPress, PayloadCode: fxPart, Version: 2}); err != nil {
						w.t.Logf("projection: %v", err)
					}
				}
			}},
		{key: twiceData(protocol.SubjectOrderStatusResponse), name: "a newer word for a live order, and one unlisted",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := seatWorld(t)
				twiceOrder(h, "twice-snapshot", protocol.StatusQueued, 2)
				return w, func(w *twiceWorld) {
					w.eng.HandleOrderStatusSnapshots([]protocol.OrderStatusSnapshot{{OrderUUID: "twice-snapshot", Found: true,
						Status: string(protocol.StatusInTransit), Version: 3}})
					w.eng.HandleUnlistedOrders([]protocol.OrderProjection{{OrderUUID: "twice-unlisted",
						OrderType: protocol.OrderTypeMove, Status: string(protocol.StatusQueued), Quantity: 1,
						SourceNode: fxInSrc, DeliveryNode: fxPress, PayloadCode: fxPart, Version: 2}})
				}
			}},
		{key: twiceData(protocol.SubjectEdgeAnswer), name: "a refused count carrying the cart's stamp",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h := newRelHarness(t)
				h.seedNode(pairSpec{mode: protocol.SwapModeTwoRobot, unstamped: true})
				h.eng.HandleBinLanded(protocol.BinLanded{BinID: fxBin, CoreNodeName: fxPress, Count: 40, Epoch: 2,
					PayloadCode: fxPart, PayloadKnown: true, PlacedSeq: 500})
				body, err := json.Marshal(map[string]any{"epoch_refresh": protocol.BinEpochRefresh{BinID: fxBin,
					CoreNodeName: fxPress, Epoch: 6}})
				testutil.MustNoErr(t, err, "the answer's body")
				return worldOf(h), func(w *twiceWorld) {
					w.eng.HandleEdgeAnswer(&protocol.Envelope{CorID: "twice-ask"}, &protocol.EdgeAnswer{Kind: protocol.AskBinCount,
						Status: protocol.AnswerRefused, Sentence: "an ended generation", Body: body})
				}
			}},
		{key: twiceData(protocol.SubjectBinPickedUp), name: "the order's station, then the cart lands again",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := landedSeat(t)
				twiceOrder(h, "twice-pickup-back", protocol.StatusInTransit, 3)
				w.between, w.betweenArrives = landAgain(fxBin, 502), true
				return w, func(w *twiceWorld) {
					w.eng.HandleBinPickedUpMessage(protocol.BinPickedUp{OrderUUID: "twice-pickup-back", BinID: fxBin,
						Location: fxPress, PickedUpAt: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), Epoch: 2, PlacedSeq: 501})
				}
			}},
		{key: twiceData(protocol.SubjectUOPAdjustment), name: "a person's count at an empty seat, then the cart leaves",
			// The copy does not bind the cart Core said left (the pickup, at
			// the count's generation), so the pickup's copy finds nothing to
			// take off: no row, no stamp.
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h := newRelHarness(t)
				h.seedNode(pairSpec{mode: protocol.SwapModeTwoRobot, unstamped: true})
				twiceOrder(h, "twice-count-leaves", protocol.StatusInTransit, 3)
				w := worldOf(h)
				w.between = func(w *twiceWorld) {
					w.eng.HandleBinPickedUpMessage(protocol.BinPickedUp{OrderUUID: "twice-count-leaves", BinID: fxBin,
						Location: fxPress, PickedUpAt: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), Epoch: 2, PlacedSeq: 501})
				}
				w.betweenArrives = true
				net, seq := int64(0), int64(0)
				return w, func(w *twiceWorld) {
					w.eng.HandleUOPAdjustment(protocol.UOPAdjustment{BinID: fxBin, CoreNodeName: fxPress, NewRemaining: 25,
						Actor: "person:twice", Epoch: 2, AsOfNet: &net, AsOfSeq: &seq, AsOfStation: w.eng.cfg.StationID()})
				}
			}},
		{key: twiceData(protocol.SubjectEdgeAnswer), name: "a reseat finding no carrier, then a cart lands",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				_, w := landedSeat(t)
				w.between, w.betweenArrives = landAgain(fxBin+1, 502), true
				body, err := json.Marshal(protocol.ReseatAnswer{Node: fxPress})
				testutil.MustNoErr(t, err, "the answer's body")
				return w, func(w *twiceWorld) {
					w.eng.HandleEdgeAnswer(&protocol.Envelope{CorID: "twice-reseat"}, &protocol.EdgeAnswer{Kind: protocol.AskReseat,
						Status: protocol.AnswerOK, Body: body})
				}
			}},
		{key: twiceData(protocol.SubjectEdgeAnswer), name: "a seat repair finding no carrier, then a cart lands",
			// The cancel's ask is on the outbox before the first delivery; the
			// copy finds it taken and changes no seat.
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				_, w := landedSeat(t)
				cor := twiceSeatRepair(w)
				w.between, w.betweenArrives = landAgain(fxBin+1, 502), true
				seq := int64(500)
				body, err := json.Marshal(protocol.SeatRepairAnswer{Node: fxPress, Saw: protocol.SeatSaw{BinID: fxBin, PlacedSeq: &seq}})
				testutil.MustNoErr(t, err, "the answer's body")
				return w, func(w *twiceWorld) {
					w.eng.HandleEdgeAnswer(&protocol.Envelope{CorID: cor}, &protocol.EdgeAnswer{Kind: protocol.AskSeatRepair,
						Status: protocol.AnswerOK, Body: body})
				}
			}},
		{key: twiceData(protocol.SubjectEdgeAnswer), name: "a reseat finding the carrier landed",
			inert: "a landed answer applies nothing: the landing ahead of it bound the carrier (applyReseat)",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				_, w := landedSeat(t)
				body, err := json.Marshal(protocol.ReseatAnswer{Node: fxPress, Landed: true})
				testutil.MustNoErr(t, err, "the answer's body")
				return w, func(w *twiceWorld) {
					w.eng.HandleEdgeAnswer(&protocol.Envelope{CorID: "twice-reseat"}, &protocol.EdgeAnswer{Kind: protocol.AskReseat,
						Status: protocol.AnswerOK, Body: body})
				}
			}},
		{key: twiceData(protocol.SubjectEdgeAnswer), name: "a new part made",
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := seatWorld(t)
				body, err := json.Marshal(protocol.PartCreateResponse{ProcessID: h.processID,
					Payload: protocol.CatalogPayloadInfo{ID: 9101, Name: "Twice part", Code: "PART-TWICE", UOPCapacity: 12}})
				testutil.MustNoErr(t, err, "the answer's body")
				return w, func(w *twiceWorld) {
					w.eng.HandleEdgeAnswer(&protocol.Envelope{CorID: "twice-part"}, &protocol.EdgeAnswer{Kind: protocol.AskPartCreate,
						Status: protocol.AnswerOK, Body: body})
				}
			}},
		{key: twiceData(protocol.SubjectLogCorrection), name: "a count for the cart seated, then strokes",
			// The copy is one the log holds taken (its correction row): it
			// writes nothing, and the strokes' count stands.
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				h, w := landedSeat(t)
				head, err := stationlog.Head(h.eng.db.DB)
				testutil.MustNoErr(t, err, "the log's head")
				w.between = func(w *twiceWorld) { twiceStrokes(w, 3) }
				n := 30
				return w, func(w *twiceWorld) {
					w.eng.HandleLogCorrection(wire, &protocol.LogCorrection{ID: 1, Kind: protocol.LogCorrectionCount,
						Node: fxPress, Cart: fxBin, Count: &n, AsOfEra: head.Era, AsOf: head.ID})
				}
			}},
	}
}

// landedSeat is a release harness over a two-robot produce seat that fxBin
// landed at, at placement stamp 500, epoch 2, count 40.
func landedSeat(t *testing.T) (*relHarness, *twiceWorld) {
	t.Helper()
	h := newRelHarness(t)
	h.seedNode(pairSpec{mode: protocol.SwapModeTwoRobot, unstamped: true})
	h.eng.HandleBinLanded(protocol.BinLanded{BinID: fxBin, CoreNodeName: fxPress, Count: 40, Epoch: 2,
		PayloadCode: fxPart, PayloadKnown: true, PlacedSeq: 500})
	return h, worldOf(h)
}

// twiceSeatRepair has the harness's Edge ask the seat repair about its seat
// (the changeover cancel's ask) of a Core that answers it, and returns the
// ask's envelope ID, which Core's answer carries.
func twiceSeatRepair(w *twiceWorld) string {
	w.t.Helper()
	var nodeID int64
	testutil.MustNoErr(w.t, w.db.DB.QueryRow(`SELECT id FROM process_nodes WHERE core_node_name = ?`, fxPress).Scan(&nodeID),
		"the seat's node")
	w.eng.setAskKinds([]string{protocol.AskSeatRepair})
	w.eng.reconcileActiveBinAfterCancel(nodeID)
	msgs, err := w.db.ListPendingOutbox(100)
	testutil.MustNoErr(w.t, err, "list outbox")
	for _, m := range msgs {
		if m.MsgType == protocol.SubjectEdgeAsk {
			var env protocol.Envelope
			testutil.MustNoErr(w.t, json.Unmarshal(m.Payload, &env), "decode ask envelope")
			return env.ID
		}
	}
	w.t.Fatal("the cancel asked no seat repair")
	return ""
}

// landAgain is a landing at the harness's seat after the first delivery: bin at
// placement stamp seq.
func landAgain(bin, seq int64) func(w *twiceWorld) {
	return func(w *twiceWorld) {
		w.eng.HandleBinLanded(protocol.BinLanded{BinID: bin, CoreNodeName: fxPress, Count: 35, Epoch: 3,
			PayloadCode: fxPart, PayloadKnown: true, PlacedSeq: seq})
	}
}

// twiceStrokes is n consume strokes at the harness's process, on its active
// style.
func twiceStrokes(w *twiceWorld, n int) {
	w.t.Helper()
	var processID, styleID int64
	testutil.MustNoErr(w.t, w.db.DB.QueryRow(`SELECT id, active_style_id FROM processes ORDER BY id LIMIT 1`).
		Scan(&processID, &styleID), "the process")
	for i := 0; i < n; i++ {
		tickConsume(w.eng, processID, styleID, 1)
	}
}

// withAsks is r with the asks a copy may send again.
func withAsks(r twiceRow, asks ...string) twiceRow {
	r.asks = asks
	return r
}

// feedSubjectRows are the subjects whose message is a copy of Core's state, a
// prompt to ask, or a notice.
func feedSubjectRows() []twiceRow {
	simple := func(subject, name, inert string, deliver func(w *twiceWorld)) twiceRow {
		return twiceRow{key: twiceData(subject), name: name, inert: inert,
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				_, w := seatWorld(t)
				return w, deliver
			}}
	}
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	return []twiceRow{
		{key: twiceData(protocol.SubjectEdgeRegistered), name: "an operator-staged loader: its sweep asks again",
			// The copy's sweep asks Core again for the loader's empty; Core
			// answers one order per free window (coreRetrieve's model of
			// Core's door), and the window has its empty coming.
			asks: []string{"data:" + protocol.SubjectEdgeAsk},
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				db := testEngineDB(t)
				eng := testEngine(t, db)
				eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
				eng.wireEventHandlers()
				seedLoaderNode(t, db, "TWICE-PROC", "TWICE-LOADER")
				loaders := func(e *Engine) {
					answerLoaderAsks(t, e)
					seedCoreLoader(t, e, sharedLoaderInfo("TWICE-LOADER", "produce", "operator", "PART-A", 0, 0))
				}
				loaders(eng)
				w := worldOver(t, eng)
				w.afterRestart = func(w *twiceWorld) { loaders(w.eng) }
				// The router's closure, its two sweeps run in line here
				// (goSafe there); plant.claims' PublishAll and the
				// heartbeater's asks are outside the engine.
				return w, func(w *twiceWorld) {
					w.eng.OfferEphemeralTopic("")
					w.eng.SweepPushUnloaders()
					w.eng.SweepPushLoaders()
				}
			}},
		// Its other effects are memory: the ack clock, Core's digests and ask
		// kinds, the live robot feed's topic, the station's name.
		withAsks(twiceRow{key: twiceData(protocol.SubjectEdgeHeartbeatAck),
			name: "an ack holding none of the claims: the report is sent again after a restart",
			// A restarted Edge's first ack is its run's first word on the
			// Core link: Core heard (Engine.logLink).
			logs: []string{"core_heard"},
			prep: func(t *testing.T) (*twiceWorld, func(*twiceWorld)) {
				db := testEngineDB(t)
				seedStyledProcess(t, db, "TWICE-PROC", 1)
				boot := func(w *twiceWorld) {
					e, _ := claimsEngine(t, db)
					e.loops.seen = newSpawnWatch() // as testEngine sets it
					e.OwnedDigests()
					w.eng, w.handler = e, newEdgeHandlerFor(e)
				}
				w := &twiceWorld{t: t, db: db, restart: boot}
				boot(w)
				return w, func(w *twiceWorld) {
					w.eng.OnCoreAck(&protocol.EdgeHeartbeatAck{ServerTS: at, Feeds: map[string]string{},
						Owned: map[string]protocol.OwnedAnswer{protocol.OwnedClaims: {Digest: "core-holds-none"}}})
				}
			}}, "data:"+protocol.SubjectPlantClaims),
		simple(protocol.SubjectNodeListResponse, "a node list", "",
			func(w *twiceWorld) {
				w.eng.ApplyNodeList(&protocol.NodeListResponse{Nodes: []protocol.NodeInfo{{Name: fxPress}, {Name: fxInSrc}},
					Digest: "nodes-1"})
			}),
		simple(protocol.SubjectCatalogPayloadsResponse, "a catalog", "",
			func(w *twiceWorld) {
				w.eng.ApplyCatalog(&protocol.CatalogPayloadsResponse{Payloads: []protocol.CatalogPayloadInfo{{ID: 9001,
					Name: "Twice part", Code: fxPart, UOPCapacity: 40}}, Digest: "cat-1"})
			}),
		withAsks(simple(protocol.SubjectEdgeRegisterRequest, "Core asks it to register: the order reconcile asks again", "",
			func(w *twiceWorld) {
				if err := w.eng.StartupReconcile(); err != nil {
					w.t.Logf("reconcile: %v", err)
				}
			}), "data:"+protocol.SubjectOrderStatusRequest),
		withAsks(simple(protocol.SubjectEdgeStale, "Core marked it stale: the order reconcile asks again", "",
			func(w *twiceWorld) {
				if err := w.eng.StartupReconcile(); err != nil {
					w.t.Logf("reconcile: %v", err)
				}
			}), "data:"+protocol.SubjectOrderStatusRequest),
		simple(protocol.SubjectNodeStructureChanged, "a node moved",
			"its handler asks the heartbeater for a node list and touches no engine state",
			func(*twiceWorld) {}),
		simple(protocol.SubjectSourcingState, "a verdict", "",
			func(w *twiceWorld) {
				w.eng.HandleSourcingState(protocol.SourcingStateReport{States: []protocol.SourcingState{{
					ProcessID: "SYN-PROC", StyleID: "1", Status: "red", Reason: "short", ComputedAt: at}}})
			}),
		simple(protocol.SubjectSupplyRefusalState, "a refusal opened", "",
			func(w *twiceWorld) {
				w.eng.HandleSupplyRefusalState(protocol.SupplyRefusalState{Action: protocol.SupplyRefusalOpened,
					LoaderNode: fxInSrc, PayloadCode: fxPart, RefusedAt: at, RefusedBy: "Another Edge"})
			}),
		simple(protocol.SubjectSupplyRefusalSnapshot, "Core's open refusals", "",
			func(w *twiceWorld) {
				if err := w.eng.ApplySupplyRefusalSnapshot(protocol.SupplyRefusalSnapshot{Open: []protocol.SupplyRefusalState{{
					Action: protocol.SupplyRefusalOpened, LoaderNode: fxInSrc, PayloadCode: fxPart, RefusedAt: at,
					RefusedBy: "Another Edge"}}}); err != nil {
					w.t.Logf("refusals: %v", err)
				}
			}),
		simple(protocol.SubjectContainmentSnapshot, "a part held", "",
			func(w *twiceWorld) {
				if err := w.eng.ApplyContainmentSnapshot(protocol.ContainmentSnapshot{Digest: "cont-1",
					Flags: []protocol.PayloadContainmentRow{{PayloadCode: fxPart, Active: true, Reason: "twice", ActivatedAt: &at}}}); err != nil {
					w.t.Logf("containment: %v", err)
				}
			}),
		simple(protocol.SubjectBinsSnapshot, "the bins at the watched nodes", "",
			func(w *twiceWorld) {
				if err := w.eng.ApplyNodeBinsSnapshot(protocol.NodeBinsSnapshot{Digest: "bins-1",
					Rows: []protocol.NodeBinsRow{{Node: fxPress, Occupied: true, BinID: fxBin, BinLabel: "BIN-1",
						PayloadCode: fxPart, Stocked: true}}}); err != nil {
					w.t.Logf("bins: %v", err)
				}
			}),
	}
}
