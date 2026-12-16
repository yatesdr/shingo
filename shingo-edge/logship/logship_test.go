package logship_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/internal/testdb"
	"shingoedge/logship"
	"shingoedge/store"
	"shingoedge/store/stationlog"
)

// wire is a broker that keeps every log.page published, decoded, and fails
// the next fail publishes; onPage, when set, sees each page kept, after it.
type wire struct {
	mu     sync.Mutex
	pages  []protocol.LogPage
	fail   int
	onPage func(protocol.LogPage)
}

func (w *wire) publish(data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fail > 0 {
		w.fail--
		return errors.New("broker down")
	}
	var env protocol.Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return err
	}
	var d protocol.Data
	if err := env.DecodePayload(&d); err != nil {
		return err
	}
	if d.Subject != protocol.SubjectLogPage || env.Src.Station != "edge.a" {
		return fmt.Errorf("published %s from %q, want log.page from edge.a", d.Subject, env.Src.Station)
	}
	var p protocol.LogPage
	if err := json.Unmarshal(d.Body, &p); err != nil {
		return err
	}
	w.pages = append(w.pages, p)
	if w.onPage != nil {
		w.mu.Unlock()
		w.onPage(p)
		w.mu.Lock()
	}
	return nil
}

// sent is every row published since the last call, as era/id:kind, in order,
// each checked to sit at its place in its page.
func (w *wire) sent(t *testing.T) []string {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, p := range w.pages {
		for i, raw := range p.Rows {
			var r protocol.LogRow
			testutil.MustNoErr(t, json.Unmarshal(raw, &r), "decode a row")
			if r.ID != p.First+int64(i) {
				t.Errorf("page era %d first %d: row %d carries id %d", p.Era, p.First, i, r.ID)
			}
			out = append(out, fmt.Sprintf("%d/%d:%s", p.Era, r.ID, r.Kind))
		}
	}
	w.pages = nil
	return out
}

// rows is the rows the log holds, as sent prints them, ids from..to of era.
func rows(t *testing.T, db *store.DB, era, from, to int64) []string {
	t.Helper()
	var out []string
	got, err := stationlog.RowsAfter(db.DB, era, from-1, int(to-from+1))
	testutil.MustNoErr(t, err, "read the log")
	for _, r := range got {
		out = append(out, fmt.Sprintf("%d/%d:%s", era, r.ID, r.Kind))
	}
	return out
}

// appendN appends n rows (a start row first when start), alternating link
// and seat rows, and returns the last row's key.
func appendN(t *testing.T, db *store.DB, n int, start bool) stationlog.Ref {
	t.Helper()
	var last stationlog.Ref
	var err error
	if start {
		last, err = stationlog.Append(db.DB, protocol.LogKindStart, protocol.LogStartBody{Mark: fmt.Sprintf("m%d", time.Now().UnixNano()), At: "x"})
		testutil.MustNoErr(t, err, "a start row")
		n--
	}
	for i := 0; i < n; i++ {
		if i%2 == 0 {
			last, err = stationlog.Append(db.DB, stationlog.KindCoreHeard, stationlog.Link{At: "x"})
		} else {
			last, err = stationlog.AppendSeat(db.DB, stationlog.KindStop, 1, stationlog.Change{Seat: 1})
		}
		testutil.MustNoErr(t, err, "a row")
	}
	return last
}

// answer is Core's log answer naming the capability.
func answer(era, applied int64) *protocol.LogAnswer {
	return &protocol.LogAnswer{Capability: protocol.LogCapability, Era: era, Applied: applied}
}

func newShipper(db *store.DB, w *wire) *logship.Shipper {
	return logship.New(db.DB, w.publish, "edge.a")
}

func ship(t *testing.T, s *logship.Shipper) {
	t.Helper()
	testutil.MustNoErr(t, s.ShipPending(), "a pass")
}

// TestLogShip_NothingGoesBeforeAnAnswerThenEveryRowInOrder: before Core's
// first answer this run the shipper sends nothing and the heartbeat names no
// log until the boot's walk is done; an answer naming the log at row 0 then
// sends every row of every kind once, in order, in pages of PageRows.
func TestLogShip_NothingGoesBeforeAnAnswerThenEveryRowInOrder(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := &wire{}
	appendN(t, db, logship.PageRows+7, true)
	s := newShipper(db, w)
	if h := s.Head(); h != nil {
		t.Errorf("the heartbeat named %+v before the walk", h)
	}
	ship(t, s)
	if got := w.sent(t); len(got) != 0 {
		t.Fatalf("sent %d rows before any answer", len(got))
	}
	s.TakeAnswer(nil)
	ship(t, s)
	if got := w.sent(t); len(got) != 0 {
		t.Fatalf("sent %d rows on an answer without the log", len(got))
	}
	s.TakeAnswer(&protocol.LogAnswer{Capability: "station-log/0", Era: 1})
	ship(t, s)
	if got := w.sent(t); len(got) != 0 {
		t.Fatalf("sent %d rows on an answer naming another capability", len(got))
	}
	s.TakeAnswer(answer(1, 0))
	ship(t, s)
	want := rows(t, db, 1, 1, logship.PageRows+7)
	if got := w.sent(t); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("sent %d rows %v...; want the log's %d rows in order", len(got), head(got), len(want))
	}
	ship(t, s)
	if got := w.sent(t); len(got) != 0 {
		t.Errorf("a pass with nothing new sent %v", got)
	}
}

func head(s []string) []string { return s[:min(len(s), 4)] }

// beat is a heartbeat that names the log and gets out (Shipper.Beat).
func beat(t *testing.T, s *logship.Shipper) {
	t.Helper()
	testutil.MustNoErr(t, s.Beat(func(*protocol.LogHead) error { return nil }), "a beat")
}

// TestLogShip_AnAnswerBelowTheRowsSentBeforeItsBeatSendsAgainFromTheAppliedRow
// pins the cursor rules (Shipper.TakeAnswer, aim): the first answer below the
// rows sent before the last heartbeat sends again from its applied row, those
// rows once, and the same answer again sends nothing; answers below the
// cursor but at or above the rows sent before the last heartbeat send
// nothing, however many come (the rows sent since may be in flight); a failed
// publish is sent again on the next pass; a restarted shipper sends from the
// applied row its first answer names.
func TestLogShip_AnAnswerBelowTheRowsSentBeforeItsBeatSendsAgainFromTheAppliedRow(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := &wire{}
	appendN(t, db, 4, true)
	s := newShipper(db, w)
	ship(t, s)
	s.TakeAnswer(answer(1, 0))
	ship(t, s)
	appendN(t, db, 6, false)
	ship(t, s)
	first := w.sent(t)
	beat(t, s)

	s.TakeAnswer(answer(1, 4)) // Core refused or never got rows 5-10, sent before the beat
	ship(t, s)
	if got, want := strings.Join(w.sent(t), " "), strings.Join(first[4:], " "); got != want {
		t.Fatalf("the first answer at row 4 to a beat after rows 5-10 sent %q, want rows 5-10 again: %q", got, want)
	}
	s.TakeAnswer(answer(1, 4)) // the same answer again, late
	ship(t, s)
	if got := w.sent(t); len(got) != 0 {
		t.Fatalf("the same answer again sent %v, want nothing: rows 5-10 went again already", got)
	}

	appendN(t, db, 3, false)
	ship(t, s) // rows 11-13, after the last beat
	if got := w.sent(t); strings.Join(got, " ") != strings.Join(rows(t, db, 1, 11, 13), " ") {
		t.Fatalf("a pass after rows 11-13 sent %v, want them", got)
	}
	for range 2 {
		s.TakeAnswer(answer(1, 10))
		ship(t, s)
		if got := w.sent(t); len(got) != 0 {
			t.Fatalf("an answer at row 10 to a beat before rows 11-13 sent %v, want nothing: they may be in flight", got)
		}
	}
	beat(t, s)
	s.TakeAnswer(answer(1, 10))
	ship(t, s)
	if got := w.sent(t); strings.Join(got, " ") != strings.Join(rows(t, db, 1, 11, 13), " ") {
		t.Fatalf("an answer at row 10 to a beat after rows 11-13 sent %v, want rows 11-13 again", got)
	}

	s.TakeAnswer(answer(1, 13))
	appendN(t, db, 3, false)
	w.fail = 1
	if err := s.ShipPending(); err == nil {
		t.Fatal("a pass whose publish failed returned no error")
	}
	ship(t, s)
	if got := w.sent(t); strings.Join(got, " ") != strings.Join(rows(t, db, 1, 14, 16), " ") {
		t.Errorf("after a failed publish the next pass sent %v, want rows 14-16", got)
	}

	again := newShipper(db, w) // the next run, on the same file
	ship(t, again)
	again.TakeAnswer(answer(1, 6))
	ship(t, again)
	if got := w.sent(t); strings.Join(got, " ") != strings.Join(rows(t, db, 1, 7, 16), " ") {
		t.Errorf("a restarted shipper answered at row 6 sent %v, want rows 7-16", got)
	}
}

// TestLogShip_TheHeartbeatNamesEveryStartRowHeld: the boot's walk reads the
// start rows of the whole era, more than one statement's span, and each beat
// adds the start rows written since; a purge drops those it took.
func TestLogShip_TheHeartbeatNamesEveryStartRowHeld(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 9000)
		INSERT INTO station_log (era, id, kind, body) SELECT 1, i,
		CASE WHEN i IN (1, 4500, 8999) THEN 'start' ELSE 'core_heard' END,
		CASE WHEN i IN (1, 4500, 8999) THEN '{"mark":"m' || i || '","at":"x"}' ELSE '{"at":"x"}' END FROM n`)
	testutil.MustNoErr(t, err, "seed 9000 rows")
	s := newShipper(db, &wire{})
	ship(t, s)
	h := s.Head()
	if h == nil || h.Era != 1 || h.Head != 9000 || fmt.Sprint(h.Starts) != "[{1 m1} {4500 m4500} {8999 m8999}]" {
		t.Fatalf("the heartbeat named %+v", h)
	}
	_, err = stationlog.Append(db.DB, protocol.LogKindStart, protocol.LogStartBody{Mark: "late", At: "x"})
	testutil.MustNoErr(t, err, "a later start row")
	if h = s.Head(); h == nil || h.Head != 9001 || len(h.Starts) != 4 || h.Starts[3] != (protocol.LogStart{ID: 9001, Mark: "late"}) {
		t.Errorf("after a start row the heartbeat named %+v", h)
	}
}

// TestLogShip_ARekeyMovesTheRowsAndShipsThemInCoresEra: Core closed era 1
// before row 4 (the Edge's file went back): the next pass moves rows 4-6 into
// era 2 as 1-3, ships them there from Core's applied row 0, and the heartbeat
// names era 2 with the start row moved; an answer whose re-key names another
// era moves nothing.
func TestLogShip_ARekeyMovesTheRowsAndShipsThemInCoresEra(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := &wire{}
	appendN(t, db, 3, true)
	appendN(t, db, 3, true) // the restored file's own start at 4
	s := newShipper(db, w)
	ship(t, s)
	s.TakeAnswer(&protocol.LogAnswer{Capability: protocol.LogCapability, Era: 2, Rekey: &protocol.LogRekey{Era: 7, From: 4}})
	ship(t, s)
	if got := len(rows(t, db, 2, 1, 3)); got != 0 || len(w.sent(t)) != 0 {
		t.Fatalf("a re-key of another era moved %d rows or sent", got)
	}
	s.TakeAnswer(&protocol.LogAnswer{Capability: protocol.LogCapability, Era: 2, Rekey: &protocol.LogRekey{Era: 1, From: 4}})
	ship(t, s)
	if got := strings.Join(w.sent(t), " "); got != "2/1:start 2/2:core_heard 2/3:stop" {
		t.Errorf("after the re-key the shipper sent %q, want era 2's rows 1-3", got)
	}
	if h := s.Head(); h == nil || h.Era != 2 || h.Head != 3 || len(h.Starts) != 1 || h.Starts[0].ID != 1 {
		t.Errorf("after the re-key the heartbeat named %+v, want era 2 head 3 with its start at 1", h)
	}
	appendN(t, db, 1, false)
	s.TakeAnswer(answer(2, 3))
	ship(t, s)
	if got := strings.Join(w.sent(t), " "); got != "2/4:core_heard" {
		t.Errorf("the next row went as %q, want era 2's row 4", got)
	}
}

// TestLogShip_TheWholeKeptHistoryShipsOnce pins the readings history's stream
// (Shipper.shipHistory, R2): before an answer naming the log no history goes;
// then every history row below the stream's start (above the newest, as v71
// writes it) that the old tick shipper would have sent goes once, in the
// history era, newest run of consecutive ids first (decision D24), a page a
// pass after the live rows, each with the time it was read (decision D16);
// none it would not have sent (no delta, no style).
// A publish that fails is sent again; a restarted shipper sends none again.
// Its purge takes the history read more than Keep ago, never before an answer
// this run.
func TestLogShip_TheWholeKeptHistoryShipsOnce(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := &wire{}
	old := stationlog.Stamp(time.Now().Add(-logship.Keep - time.Hour))
	for id, body := range map[int64]string{
		1: `{"process":1,"point":1,"style":1,"value":1,"delta":1,"at":"` + old + `"}`,
		4: `{"process":1,"point":1,"style":1,"value":2,"delta":1,"at":"` + old + `"}`,
		5: `{"process":1,"point":1,"style":1,"value":3,"delta":1,"at":"` + old + `"}`,
		6: `{"process":1,"point":1,"style":1,"value":4,"delta":1,"at":"` + old + `"}`,
		7: `{"process":1,"point":1,"style":0,"value":5,"delta":1,"at":"` + old + `"}`,
		8: `{"process":1,"point":1,"style":1,"value":0,"delta":0,"anomaly":"reset","at":"` + old + `"}`,
		9: `{"process":1,"point":1,"style":1,"value":3,"delta":3,"anomaly":"jump","at":"` + old + `"}`,
	} {
		_, err := db.Exec(`INSERT INTO station_log (era, id, kind, body) VALUES (?, ?, 'reading', ?)`,
			protocol.LogEraReadingsHistory, id, body)
		testutil.MustNoErr(t, err, "a history row")
	}
	_, err := db.Exec(`INSERT INTO station_log_history_sent (id, through) VALUES (1, 10)`)
	testutil.MustNoErr(t, err, "the stream's start, as v71 writes it")
	appendN(t, db, 3, true)
	s := newShipper(db, w)
	ship(t, s)
	s.TakeAnswer(nil)
	ship(t, s)
	if got := w.sent(t); len(got) != 0 {
		t.Fatalf("sent %v before an answer naming the log", got)
	}
	s.TakeAnswer(answer(1, 0))
	w.fail = 1
	if err := s.ShipPending(); err == nil {
		t.Fatal("a pass whose publish failed returned no error")
	}
	for range 3 { // a pass a history page: runs 9, 4-6 and 1
		ship(t, s)
	}
	w.mu.Lock() // decision D16: a history row goes with the time it was read, never a ship time
	for _, p := range w.pages {
		for _, raw := range p.Rows {
			var r protocol.LogRow
			testutil.MustNoErr(t, json.Unmarshal(raw, &r), "decode a row")
			var b stationlog.Reading
			testutil.MustNoErr(t, json.Unmarshal(r.Body, &b), "decode a body")
			if p.Era == protocol.LogEraReadingsHistory && b.At != old {
				t.Errorf("history row %d went with at %q, want the time it was read, %q", r.ID, b.At, old)
			}
		}
	}
	w.mu.Unlock()
	if got := strings.Join(w.sent(t), " "); got != "1/1:start 1/2:core_heard 1/3:stop -1/9:reading -1/4:reading -1/5:reading -1/6:reading -1/1:reading" {
		t.Errorf("sent %q; want the live rows, then the history's 9, 4-6 and 1 once, newest first", got)
	}
	ship(t, s)
	again := newShipper(db, w) // the next run, on the same file
	ship(t, again)
	again.TakeAnswer(answer(1, 3))
	ship(t, again)
	if got := w.sent(t); len(got) != 0 {
		t.Errorf("sent %v again: the history goes once", got)
	}

	if n, err := newShipper(db, w).Purge(time.Now()); err != nil || n != 0 {
		t.Errorf("purged %d (%v) before any answer this run, want none", n, err)
	}
	if n, err := again.Purge(time.Now()); err != nil || n != 7 {
		t.Errorf("purged %d (%v), want the 7 history rows read more than Keep ago", n, err)
	}
	if n, err := stationlog.Oldest(db.DB, protocol.LogEraReadingsHistory, 0); err != nil || n != 0 {
		t.Errorf("the history's oldest row is %d (%v) after the purge, want none", n, err)
	}
}

// TestLogShip_ALiveRowIsNeverHeldBehindTheHistory pins R2's yield (STOPS
// CS9): with the readings history three pages long (a plant's runs to about
// 414,000 rows), a reading the poll appends while its first page is going out
// reaches Core before the history's last page does, and every row of both
// goes once. The passes stand in for the loop's rings.
func TestLogShip_ALiveRowIsNeverHeldBehindTheHistory(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := &wire{}
	n := 3 * logship.PageRows
	_, err := db.Exec(`WITH RECURSIVE ids(id) AS (SELECT 1 UNION ALL SELECT id + 1 FROM ids WHERE id < ?)
		INSERT INTO station_log (era, id, kind, body) SELECT ?, id, 'reading',
			json_object('process', 1, 'point', 1, 'style', 1, 'value', id, 'delta', 1, 'at', 'x') FROM ids`,
		n, protocol.LogEraReadingsHistory)
	testutil.MustNoErr(t, err, "the readings history")
	_, err = db.Exec(`INSERT INTO station_log_history_sent (id, through) VALUES (1, ?)`, n+1)
	testutil.MustNoErr(t, err, "the stream's start, above the newest row as v71 writes it")
	appendN(t, db, 2, true)
	s := newShipper(db, w)
	ship(t, s)
	s.TakeAnswer(answer(1, 0))
	var live stationlog.Ref
	w.onPage = func(p protocol.LogPage) {
		if p.Era == protocol.LogEraReadingsHistory && live.ID == 0 {
			var err error // the poll, while the history's first page goes out
			live, err = stationlog.Append(db.DB, stationlog.KindReading, stationlog.Reading{Process: 1, Point: 1,
				Style: 1, Value: 1, Delta: 1, At: stationlog.Stamp(time.Now())})
			testutil.MustNoErr(t, err, "a live reading")
		}
	}
	for range 8 {
		ship(t, s)
	}
	got := w.sent(t)
	at := map[string]int{}
	for i, r := range got {
		if _, twice := at[r]; twice {
			t.Errorf("row %s went twice", r)
		}
		at[r] = i
	}
	var last string // the history's last row sent
	for _, r := range got {
		if strings.HasPrefix(r, fmt.Sprintf("%d/", protocol.LogEraReadingsHistory)) {
			last = r
		}
	}
	row := fmt.Sprintf("%d/%d:reading", live.Era, live.ID)
	if len(got) != n+3 {
		t.Errorf("sent %d rows, want the history's %d and the 3 live rows", len(got), n)
	}
	if i, ok := at[row]; !ok || i > at[last] {
		t.Errorf("the reading appended while the history went out (%s) was row %d of %d sent, after the history's "+
			"last (%s, row %d): a live count waited behind the whole history", row, i, len(got), last, at[last])
	}
}

// TestLogShip_AHistoryPageCutByBytesKeepsItsNewestRows pins shipHistory's cut:
// a run of history rows too big for one page (PageBytes) goes as its newest
// rows first, and the stream's start moves down only past what went, so every
// row goes once.
func TestLogShip_AHistoryPageCutByBytesKeepsItsNewestRows(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	n := 300
	_, err := db.Exec(`WITH RECURSIVE ids(id) AS (SELECT 1 UNION ALL SELECT id + 1 FROM ids WHERE id < ?)
		INSERT INTO station_log (era, id, kind, body) SELECT ?, id, 'reading', json_object('process', 1, 'point', 1,
			'style', 1, 'catid', printf('%.2000c', 'x'), 'value', id, 'delta', 1, 'at', 'x') FROM ids`,
		n, protocol.LogEraReadingsHistory)
	testutil.MustNoErr(t, err, "the readings history")
	_, err = db.Exec(`INSERT INTO station_log_history_sent (id, through) VALUES (1, ?)`, n+1)
	testutil.MustNoErr(t, err, "the stream's start")
	appendN(t, db, 1, true)
	w := &wire{}
	s := newShipper(db, w)
	ship(t, s)
	s.TakeAnswer(answer(1, 0))
	for range 6 {
		ship(t, s)
	}
	var first *protocol.LogPage
	seen := map[int64]int{}
	for i, p := range w.pages {
		if p.Era != protocol.LogEraReadingsHistory {
			continue
		}
		if first == nil {
			first = &w.pages[i]
		}
		for j := range p.Rows {
			seen[p.First+int64(j)]++
		}
	}
	if first == nil {
		t.Fatal("no history page went")
	}
	if len(first.Rows) >= n || first.First+int64(len(first.Rows))-1 != int64(n) {
		t.Errorf("the first history page holds rows %d-%d, want fewer than %d (cut by bytes) ending at the newest, %d",
			first.First, first.First+int64(len(first.Rows))-1, n, n)
	}
	for id := int64(1); id <= int64(n); id++ {
		if seen[id] != 1 {
			t.Errorf("history row %d went %d times, want once: a cut page must move the start only past what went", id, seen[id])
			break
		}
	}
}

// TestLogShip_TheHistoryGoesAPageARingNeverInABurst pins the history's pace
// (Shipper.shipHistory, R2): the running shipper sends one history page for
// each ring (a row written, an answer) and rings itself for none, so Core,
// which reads the topic the pages go on with one reader, never has a burst of
// them ahead of an order or a heartbeat; each row written takes one more.
// serial: stationlog.OnAppend's bells are the process's, so another test's
// append would ring this shipper.
func TestLogShip_TheHistoryGoesAPageARingNeverInABurst(t *testing.T) {
	db := testdb.Open(t)
	n := 10 * logship.PageRows
	_, err := db.Exec(`WITH RECURSIVE ids(id) AS (SELECT 1 UNION ALL SELECT id + 1 FROM ids WHERE id < ?)
		INSERT INTO station_log (era, id, kind, body) SELECT ?, id, 'reading',
			json_object('process', 1, 'point', 1, 'style', 1, 'value', id, 'delta', 1, 'at', 'x') FROM ids`,
		n, protocol.LogEraReadingsHistory)
	testutil.MustNoErr(t, err, "the readings history")
	_, err = db.Exec(`INSERT INTO station_log_history_sent (id, through) VALUES (1, ?)`, n+1)
	testutil.MustNoErr(t, err, "the stream's start, above the newest row as v71 writes it")
	appendN(t, db, 1, true)
	w := &wire{}
	s := newShipper(db, w)
	ship(t, s) // the walk, so the answer below names the log
	s.Start()
	t.Cleanup(s.Stop)
	pages := func() int {
		w.mu.Lock()
		defer w.mu.Unlock()
		k := 0
		for _, p := range w.pages {
			if p.Era == protocol.LogEraReadingsHistory {
				k++
			}
		}
		return k
	}
	until := func(what string, want int) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); pages() < want; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: %d history pages went in 5s, want %d", what, pages(), want)
			}
		}
	}
	s.TakeAnswer(answer(1, 0))
	until("on the answer", 1)
	time.Sleep(300 * time.Millisecond)
	k := pages()
	if k > 2 {
		t.Errorf("with no row written, %d of the history's 10 pages went on two rings (the start and the answer): "+
			"a pass sent more than one history page or rang for another, a burst Core's one reader takes ahead of "+
			"every other Edge message; send one page a pass and leave the next to the next ring", k)
	}
	for i := 1; i <= 3; i++ {
		_, err := stationlog.Append(db.DB, stationlog.KindCoreHeard, stationlog.Link{At: "x"})
		testutil.MustNoErr(t, err, "a row")
		until(fmt.Sprintf("row %d written", i), k+i)
	}
}

// TestLogShip_AnEraCoreHoldsNoneOfStartsAgainAtTheOldestRowHeld pins the
// Edge upgraded before its Core (STOPS CS4): under a Core that does not take
// the log it purges by age, then the upgraded Core takes its era at row 0
// and wants row 1, which is gone. The era starts again at the oldest row
// held: those rows move into the next era as 1, 2, ..., the heartbeat names
// it, Core takes it at row 0, and every row held goes once, none twice and
// none below it. A Core holding rows of the era (applied above 0) still
// reads as a gap (TestLogShip_ACoreThatDoesNotNameTheLogGetsNothingAndStatusSaysSo).
func TestLogShip_AnEraCoreHoldsNoneOfStartsAgainAtTheOldestRowHeld(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := &wire{}
	old := stationlog.Stamp(time.Now().Add(-logship.Keep - time.Hour))
	_, err := stationlog.Append(db.DB, protocol.LogKindStart, protocol.LogStartBody{Mark: "m1", At: old})
	testutil.MustNoErr(t, err, "the first run's start")
	for i := 0; i < 9; i++ {
		_, err := stationlog.Append(db.DB, stationlog.KindCoreHeard, stationlog.Link{At: old})
		testutil.MustNoErr(t, err, "an old row")
	}
	s := newShipper(db, w)
	ship(t, s)
	s.Head()
	s.TakeAnswer(nil) // the older Core
	if n, err := s.Purge(time.Now()); err != nil || n != 9 {
		t.Fatalf("purged %d (%v) under the older Core, want 9 (all but the head)", n, err)
	}
	appendN(t, db, 3, true) // the next run: its start at 11

	again := newShipper(db, w) // the run that meets the upgraded Core
	ship(t, again)
	if h := again.Head(); h == nil || h.Era != 1 || h.Head != 13 {
		t.Fatalf("the heartbeat named %+v, want era 1 head 13", h)
	}
	again.TakeAnswer(answer(1, 0)) // Core takes era 1 at row 0: it wants row 1
	ship(t, again)
	if got := w.sent(t); len(got) != 0 {
		t.Fatalf("sent %v into an era Core cannot apply", got)
	}
	h := again.Head()
	if h == nil || h.Era != 2 || h.Head != 4 || fmt.Sprint(h.Starts) != fmt.Sprint([]protocol.LogStart{{ID: 2, Mark: h.Starts[0].Mark}}) {
		t.Fatalf("after the era started again the heartbeat named %+v, want era 2 head 4, its start at 2", h)
	}
	want := strings.Join(rows(t, db, 2, 1, 4), " ")
	again.TakeAnswer(answer(2, 0)) // Core takes the higher era at row 0
	ship(t, again)
	if got := strings.Join(w.sent(t), " "); got != want || want != "2/1:core_heard 2/2:start 2/3:core_heard 2/4:stop" {
		t.Errorf("sent %q; want the 4 rows held, once each, in era 2: %q", got, want)
	}
	if n, err := stationlog.Oldest(db.DB, 1, 0); err != nil || n != 0 {
		t.Errorf("era 1 still holds row %d (%v)", n, err)
	}
	if st := again.Status(); st.State != logship.StateShipping {
		t.Errorf("the status is %+v, want shipping", st)
	}
	appendN(t, db, 1, false)
	again.TakeAnswer(answer(2, 4))
	ship(t, again)
	if got := strings.Join(w.sent(t), " "); got != "2/5:core_heard" {
		t.Errorf("the next row went as %q, want era 2's row 5", got)
	}
}

// TestLogShip_PurgeNeverGoesAboveTheAppliedRow: before any answer this run the
// purge deletes nothing; under a Core naming the log it deletes rows older
// than Keep up to Core's applied row and no further; under a Core that does
// not name the log, by age alone, keeping the head.
func TestLogShip_PurgeNeverGoesAboveTheAppliedRow(t *testing.T) {
	t.Parallel()
	old := stationlog.Stamp(time.Now().Add(-logship.Keep - time.Hour))
	seed := func(t *testing.T) *store.DB {
		db := testdb.Open(t)
		for i := 0; i < 10; i++ {
			_, err := stationlog.Append(db.DB, stationlog.KindCoreHeard, stationlog.Link{At: old})
			testutil.MustNoErr(t, err, "an old row")
		}
		return db
	}
	count := func(t *testing.T, db *store.DB) (n int) {
		testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM station_log`).Scan(&n), "count")
		return n
	}
	t.Run("no answer", func(t *testing.T) {
		db := seed(t)
		s := newShipper(db, &wire{})
		ship(t, s)
		s.Head()
		if n, err := s.Purge(time.Now()); err != nil || n != 0 || count(t, db) != 10 {
			t.Errorf("purged %d (%v) with no answer, want 0", n, err)
		}
	})
	t.Run("naming", func(t *testing.T) {
		db := seed(t)
		s := newShipper(db, &wire{})
		ship(t, s)
		s.Head()
		s.TakeAnswer(answer(1, 6))
		if n, err := s.Purge(time.Now()); err != nil || n != 6 || count(t, db) != 4 {
			t.Errorf("purged %d (%v) at applied row 6, want 6, 4 left (%d)", n, err, count(t, db))
		}
	})
	t.Run("not naming", func(t *testing.T) {
		db := seed(t)
		s := newShipper(db, &wire{})
		ship(t, s)
		s.Head()
		s.TakeAnswer(nil)
		if n, err := s.Purge(time.Now()); err != nil || n != 9 || count(t, db) != 1 {
			t.Errorf("purged %d (%v) with no applied row, want 9 (all old, but the head)", n, err)
		}
	})
}

// TestLogShip_ACoreThatDoesNotNameTheLogGetsNothingAndStatusSaysSo: a Core
// that answers a heartbeat naming the log without naming it back gets no row,
// and the status says counts are not reaching Core; an answer naming it moves
// the status to shipping, and the next answer without it stops the shipping;
// a purged row Core still wants shows as a gap.
func TestLogShip_ACoreThatDoesNotNameTheLogGetsNothingAndStatusSaysSo(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := &wire{}
	appendN(t, db, 5, true)
	s := newShipper(db, w)
	if st := s.Status(); st.State != logship.StateStarting {
		t.Errorf("before any answer the status is %+v", st)
	}
	ship(t, s)
	s.Head()
	s.TakeAnswer(nil)
	ship(t, s)
	st := s.Status()
	if len(w.sent(t)) != 0 || st.State != logship.StateNotNamed || !strings.HasPrefix(st.Says, "counts are not reaching Core") {
		t.Errorf("a Core not naming the log: status %+v", st)
	}
	s.TakeAnswer(answer(1, 2))
	ship(t, s)
	if st = s.Status(); st.State != logship.StateShipping || st.Applied != 2 || st.Head != 5 || st.Behind != 3 {
		t.Errorf("naming the log at row 2: status %+v", st)
	}
	if got := len(w.sent(t)); got != 3 {
		t.Errorf("naming the log at row 2 sent %d rows, want 3", got)
	}
	s.TakeAnswer(nil) // Core went back to a version that does not name it
	appendN(t, db, 1, false)
	ship(t, s)
	if got := w.sent(t); len(got) != 0 {
		t.Errorf("after an answer without the log the shipper sent %v", got)
	}
	_, err := db.Exec(`DELETE FROM station_log WHERE id <= 3`)
	testutil.MustNoErr(t, err, "purge rows 1-3")
	again := newShipper(db, w)
	ship(t, again)
	again.TakeAnswer(answer(1, 1))
	ship(t, again)
	want := "counts are not reaching Core: Core wants row 2, and the oldest row above Core's this Edge still holds is 4"
	if st = again.Status(); st.State != logship.StateGap || st.Says != want {
		t.Errorf("Core wanting purged row 2: status %s %q, want gap %q", st.State, st.Says, want)
	}
}

// TestLogShip_ARowThePurgeKeepsHidesNoGap: the purge keeps a closed seat's
// cart row however old (stationlog.Purge), so a row can stand below a hole the
// purge made; a Core wanting a row in that hole still reads as a gap. The
// fixture: a start row, seat 1's RELEASE closing cart 7001 at row 2 and two
// link rows, purged by age with a Core that does not name the log, all but the
// RELEASE row and the head; then a Core that applied row 1, sent row 2.
func TestLogShip_ARowThePurgeKeepsHidesNoGap(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	_, err := db.Exec(`INSERT INTO process_node_runtime_states (process_node_id) VALUES (1)`)
	testutil.MustNoErr(t, err, "seat 1, no cart open")
	old := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	_, err = stationlog.Append(db.DB, protocol.LogKindStart, protocol.LogStartBody{Mark: "m1", At: stationlog.Stamp(old)})
	testutil.MustNoErr(t, err, "row 1, a start")
	_, err = stationlog.AppendSeat(db.DB, stationlog.KindRelease, 1, stationlog.Release{Seat: 1, Cart: 7001, Close: true})
	testutil.MustNoErr(t, err, "row 2, the RELEASE")
	for i, at := range []time.Time{old.Add(time.Hour), old.AddDate(0, 1, 0)} {
		_, err = stationlog.Append(db.DB, stationlog.KindCoreHeard, stationlog.Link{At: stationlog.Stamp(at)})
		testutil.MustNoErr(t, err, fmt.Sprintf("row %d", i+3))
	}
	w := &wire{}
	s := newShipper(db, w)
	ship(t, s)
	s.Head()
	s.TakeAnswer(nil)
	ship(t, s)
	n, err := s.Purge(old.AddDate(0, 1, 0))
	testutil.MustNoErr(t, err, "the purge")
	if n != 2 {
		t.Fatalf("the purge took %d rows, want 2 (the start and row 3)", n)
	}
	again := newShipper(db, w)
	ship(t, again)
	again.TakeAnswer(answer(1, 1))
	ship(t, again) // sends row 2, a short page, and ends the pass
	ship(t, again)
	if st := again.Status(); st.State != logship.StateGap {
		t.Errorf("Core wanting purged row 3, with row 2 kept below it: status %+v, want a gap: the shipper "+
			"read the kept row as the oldest it holds and called the log whole", st)
	}
}

// TestLogShip_EveryRowAppendedRingsTheShipper: a started shipper sends a row
// appended at an idle line, with no other ring, at once.
func TestLogShip_EveryRowAppendedRingsTheShipper(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := &wire{}
	appendN(t, db, 1, true)
	s := newShipper(db, w)
	s.Start()
	t.Cleanup(s.Stop)
	for deadline := time.Now().Add(5 * time.Second); s.Head() == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the heartbeat named no log 5 s after the start")
		}
	}
	waitSent(t, w, func() { s.TakeAnswer(answer(1, 0)) }, "1/1:start")
	waitSent(t, w, func() { appendN(t, db, 1, false) }, "1/2:core_heard")
}

// TestLogShip_NoPageGoesBetweenTheHeadAndItsBeat: a page sent between the
// heartbeat's read of the head and its send reaches Core first, with rows
// above the head the heartbeat then names, and Core reads that as a log that
// went back and closes the era. So no page goes while a beat holds the log:
// rows appended inside it go after it, at once.
func TestLogShip_NoPageGoesBetweenTheHeadAndItsBeat(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := &wire{}
	appendN(t, db, 1, true)
	s := newShipper(db, w)
	s.Start()
	t.Cleanup(s.Stop)
	for deadline := time.Now().Add(5 * time.Second); s.Head() == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the heartbeat named no log 5 s after the start")
		}
	}
	waitSent(t, w, func() { s.TakeAnswer(answer(1, 0)) }, "1/1:start")
	err := s.Beat(func(h *protocol.LogHead) error {
		appendN(t, db, 2, false)
		time.Sleep(300 * time.Millisecond) // the rings' pass has time to run
		if got := w.sent(t); len(got) != 0 {
			t.Errorf("inside the beat naming head %d the shipper sent %v: Core reads them before the beat", h.Head, got)
		}
		return nil
	})
	testutil.MustNoErr(t, err, "the beat")
	waitSent(t, w, func() {}, "1/2:core_heard 1/3:stop")
}

// waitSent runs act and waits up to 5 s for the rows want to be sent.
func waitSent(t *testing.T, w *wire, act func(), want string) {
	t.Helper()
	act()
	var all []string
	for deadline := time.Now().Add(5 * time.Second); strings.Join(all, " ") != want; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("sent %v in 5 s, want %s", all, want)
		}
		all = append(all, w.sent(t)...)
	}
}

// seedEras writes, as a rekey leaves them, ids 1..n[i] of eras 1, 2, ...,
// each a timed row at at (a Link's "at"), so the head is the last era's.
func seedEras(t *testing.T, db *store.DB, at string, n ...int) {
	t.Helper()
	for i, rows := range n {
		for id := 1; id <= rows; id++ {
			_, err := db.Exec(`INSERT INTO station_log (era, id, kind, body) VALUES (?, ?, ?, ?)`,
				i+1, id, stationlog.KindCoreHeard, fmt.Sprintf(`{"at":%q}`, at))
			testutil.MustNoErr(t, err, "a row")
		}
	}
}

// eras is Core's answer naming era at applied, and each era below it it holds
// open with its applied row, as era, applied pairs.
func eras(era, applied int64, open ...int64) *protocol.LogAnswer {
	a := answer(era, applied)
	for i := 0; i+1 < len(open); i += 2 {
		a.Eras = append(a.Eras, protocol.LogEraApplied{Era: open[i], Applied: open[i+1]})
	}
	return a
}

// TestLogShip_ErasCoreHoldsOpenShipFirstOldestFirst: an Edge in era 3 holding
// eras 1 (rows 1-4) and 2 (rows 1-3), answered by a Core restored to before
// it closed them (era 3 at row 0, era 1 open at row 2 and era 2 at row 0),
// sends era 1's rows 3-4, then era 2's, then its own, each once. An era named
// that the Edge holds nothing above (era 1 at row 4) sends nothing; an answer
// naming an older era's row below what was sent before the last heartbeat
// sends it again from there, and one whose heartbeat went before those rows
// does not.
func TestLogShip_ErasCoreHoldsOpenShipFirstOldestFirst(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := &wire{}
	seedEras(t, db, "x", 4, 3, 2)
	s := newShipper(db, w)
	ship(t, s)
	s.TakeAnswer(eras(3, 0, 1, 2, 2, 0))
	ship(t, s)
	if got := strings.Join(w.sent(t), " "); got != "1/3:core_heard 1/4:core_heard 2/1:core_heard 2/2:core_heard 2/3:core_heard 3/1:core_heard 3/2:core_heard" {
		t.Fatalf("a Core holding eras 1 and 2 open: sent %q, want era 1's rows 3-4, era 2's 1-3, then era 3's 1-2", got)
	}
	s.TakeAnswer(eras(3, 0, 1, 2, 2, 0))
	ship(t, s)
	if got := w.sent(t); len(got) != 0 {
		t.Errorf("the same answer again sent %v, want nothing: no heartbeat went since, so the rows may be in flight", got)
	}
	s.TakeAnswer(eras(3, 2, 1, 4, 2, 3))
	ship(t, s)
	if got := w.sent(t); len(got) != 0 {
		t.Errorf("an answer holding every row sent %v", got)
	}
	s.TakeAnswer(eras(3, 2, 1, 4, 2, 1))
	ship(t, s)
	if got := w.sent(t); len(got) != 0 {
		t.Errorf("an answer naming era 2 at row 1 with no heartbeat since its rows 2-3 sent %v, want nothing yet", got)
	}
	beat(t, s)
	s.TakeAnswer(eras(3, 2, 1, 4, 2, 1))
	ship(t, s)
	if got := strings.Join(w.sent(t), " "); got != "2/2:core_heard 2/3:core_heard" {
		t.Errorf("an answer naming era 2 at row 1 to a heartbeat after its rows 2-3 sent %q, want them again", got)
	}
}

// TestLogShip_AGapInAnOlderEraCoreHoldsOpenShowsOnStatus (decision D14): an
// Edge in era 2 whose era 1 holds rows 1 and 4-6 only (2-3 purged, 1 kept as
// the purge keeps a closed seat's cart row), answered by a Core that holds
// era 1 open at row 1, cannot send era 1's row 2: /status reads gap, in the
// own era's words, naming era 1, where it read shipping; the kept row below
// does not hide it. Once Core holds era 1 through row 3, era 1's rows 4-6 go
// and the status is shipping again.
func TestLogShip_AGapInAnOlderEraCoreHoldsOpenShowsOnStatus(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := &wire{}
	seedEras(t, db, "x", 6, 2)
	_, err := db.Exec(`DELETE FROM station_log WHERE era = 1 AND id BETWEEN 2 AND 3`)
	testutil.MustNoErr(t, err, "era 1's rows 2-3 purged")
	s := newShipper(db, w)
	ship(t, s)
	s.TakeAnswer(eras(2, 2, 1, 1))
	ship(t, s)
	if got := w.sent(t); len(got) != 0 {
		t.Errorf("sent %v, want nothing: era 1's row 2 is gone", got)
	}
	st := s.Status()
	if want := "counts are not reaching Core: Core wants row 2 in era 1, and the oldest row above Core's this Edge still holds there is 4"; st.State != logship.StateGap || st.Says != want {
		t.Errorf("status %s %q, want gap %q", st.State, st.Says, want)
	}
	s.TakeAnswer(eras(2, 2, 1, 3))
	ship(t, s)
	if got := strings.Join(w.sent(t), " "); got != "1/4:core_heard 1/5:core_heard 1/6:core_heard" {
		t.Errorf("sent %q once Core holds era 1 through row 3, want era 1's rows 4-6", got)
	}
	if st := s.Status(); st.State != logship.StateShipping {
		t.Errorf("status %s %q once era 1's rows went, want shipping", st.State, st.Says)
	}
}

// TestLogShip_AnEdgeBelowCoresEraShipsWhereCoreHoldsItOpen: an Edge writing
// in era 1 under a Core in era 2 that names no row in era 1 sends nothing and
// says counts are not reaching Core; a Core that holds era 1 open at row 2
// (LogAnswer.Eras) gets rows 3-5 there, and the status is shipping at Core's
// row in era 1.
func TestLogShip_AnEdgeBelowCoresEraShipsWhereCoreHoldsItOpen(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := &wire{}
	appendN(t, db, 5, true)
	s := newShipper(db, w)
	ship(t, s)
	s.Head()
	s.TakeAnswer(answer(2, 0))
	ship(t, s)
	if st := s.Status(); len(w.sent(t)) != 0 || st.State != logship.StateEra {
		t.Errorf("a Core in era 2 naming no row in era 1: status %+v", st)
	}
	s.TakeAnswer(eras(2, 0, 1, 2))
	ship(t, s)
	if got := strings.Join(w.sent(t), " "); got != "1/3:stop 1/4:core_heard 1/5:stop" {
		t.Errorf("a Core holding era 1 open at row 2: sent %q, want era 1's rows 3-5", got)
	}
	if st := s.Status(); st.State != logship.StateShipping || st.Era != 1 || st.CoreEra != 2 || st.Applied != 2 || st.Behind != 3 {
		t.Errorf("a Core holding era 1 open at row 2: status %+v, want shipping at row 2, 3 behind", st)
	}
}

// TestLogShip_PurgeKeepsAnOlderErasRowsCoreHasNotApplied: an Edge in era 2
// whose old rows of era 1 (1-6) Core holds open at row 3 purges era 1's rows
// 1-3 and no further, though Core has applied all of era 2; once a pass has
// sent era 1's rows 4-6 and Core holds them, the purge goes on to era 2's
// floor, keeping the head.
func TestLogShip_PurgeKeepsAnOlderErasRowsCoreHasNotApplied(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	w := &wire{}
	seedEras(t, db, stationlog.Stamp(time.Now().Add(-logship.Keep-time.Hour)), 6, 4)
	count := func() (n int) {
		testutil.MustNoErr(t, db.QueryRow(`SELECT COUNT(*) FROM station_log`).Scan(&n), "count")
		return n
	}
	s := newShipper(db, w)
	ship(t, s)
	s.Head()
	s.TakeAnswer(eras(2, 4, 1, 3))
	if n, err := s.Purge(time.Now()); err != nil || n != 3 || count() != 7 {
		t.Errorf("purged %d (%v) under era 1 open at row 3, want 3, 7 left (%d)", n, err, count())
	}
	ship(t, s)
	if got := strings.Join(w.sent(t), " "); got != "1/4:core_heard 1/5:core_heard 1/6:core_heard" {
		t.Fatalf("sent %q, want era 1's rows 4-6", got)
	}
	s.TakeAnswer(eras(2, 4, 1, 6))
	ship(t, s)
	if n, err := s.Purge(time.Now()); err != nil || n != 6 || count() != 1 {
		t.Errorf("purged %d (%v) once Core holds era 1, want 6 (era 1's 4-6, era 2's 1-3), 1 left (%d)", n, err, count())
	}
}

// TestLogShip_TheLagIsTheLiveReadsNotSent checks the heartbeat's pending
// fields (Shipper.Lag): the point readings of the Edge's era above the send
// cursor that the old tick shipper would have sent (a delta above zero and a
// style), with the oldest one's age, before a send, once all are sent and for
// reads after. The readings history is not counted, sent or not (decision
// D24). Named: before Core's first answer this run the answer is
// ErrNoAnswerYet, and under a Core that does not take the log every reading
// held is pending.
func TestLogShip_TheLagIsTheLiveReadsNotSent(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	proc, err := db.CreateProcess("PROC-LAG", "", "", "", false)
	testutil.MustNoErr(t, err, "a process")
	sty, err := db.CreateStyle("STYLE-LAG", "", proc)
	testutil.MustNoErr(t, err, "a style")
	rp, err := db.CreateReportingPoint("PLC-LAG", "Count", sty)
	testutil.MustNoErr(t, err, "its point")
	start := time.Now().Add(-3 * time.Hour).UTC()
	type read struct {
		style, delta int64
		at           time.Duration
	}
	reading := func(r read) stationlog.Reading {
		return stationlog.Reading{Process: proc, Point: rp, Style: r.style, Value: 1, Delta: r.delta,
			At: stationlog.Stamp(start.Add(r.at))}
	}
	// A readings history of three the old shipper would have sent, none of
	// them sent to Core yet.
	for i, r := range []read{{sty, 1, time.Minute}, {sty, 1, 2 * time.Minute}, {sty, 2, 3 * time.Minute}} {
		b, err := json.Marshal(reading(r))
		testutil.MustNoErr(t, err, "a history reading")
		_, err = db.Exec(`INSERT INTO station_log (era, id, kind, body) VALUES (?, ?, ?, ?)`,
			protocol.LogEraReadingsHistory, i+1, string(stationlog.KindReading), string(b))
		testutil.MustNoErr(t, err, "a history reading")
	}
	_, err = db.Exec(`INSERT INTO station_log_history_sent (id, through) VALUES (1, 4)`)
	testutil.MustNoErr(t, err, "the history's stream")
	write := func(reads ...read) {
		for _, r := range reads {
			_, err := stationlog.Append(db.DB, stationlog.KindReading, reading(r))
			testutil.MustNoErr(t, err, "a reading")
		}
	}
	appendN(t, db, 1, true)
	write(read{sty, 1, time.Hour + 999999}, read{sty, 0, time.Hour + time.Minute}, read{0, 3, time.Hour + 2*time.Minute})

	w := &wire{}
	s := newShipper(db, w)
	lag := func(when string, s *logship.Shipper, wantPending int64, oldest time.Duration) {
		t.Helper()
		t0 := time.Now()
		n, age, err := s.Lag()
		testutil.MustNoErr(t, err, when+": the log's lag")
		var wantAge, between int64
		if wantPending > 0 {
			wantAge = t0.UTC().UnixMilli() - start.Add(oldest).UnixMilli()
			between = time.Since(t0).Milliseconds() + 1
		}
		if n != wantPending || age < wantAge || age > wantAge+between {
			t.Errorf("%s: the log's lag %d pending, oldest %d ms; want %d pending, oldest %d ms (within %d)",
				when, n, age, wantPending, wantAge, between)
		}
	}

	if _, _, err := s.Lag(); !errors.Is(err, logship.ErrNoAnswerYet) {
		t.Errorf("the log's lag before an answer: %v, want ErrNoAnswerYet (the heartbeat leaves the fields off)", err)
	}
	ship(t, s)
	s.TakeAnswer(answer(1, 0))
	lag("before a send", s, 1, time.Hour+999999) // the hour's first read; not the history's three
	for range 2 {
		ship(t, s)
	}
	lag("all sent", s, 0, 0)
	write(read{sty, 2, 2 * time.Hour}, read{sty, 1, 2*time.Hour + 1500*time.Microsecond})
	lag("read after", s, 2, 2*time.Hour)

	next := newShipper(db, w) // the next run, under a Core that does not take the log
	ship(t, next)
	next.TakeAnswer(nil)
	if n, _, err := next.Lag(); err != nil || n != 3 {
		t.Errorf("the log's lag under a Core that does not take it: %d (%v), want 3: every live reading held it would send", n, err)
	}
}
