// counter_record_test.go: one line's counters driven through the poll, and
// what each pass wrote (CounterRecord). Its reader is TestCounterRecord
// (counter_record_page_test.go), outside the package: it hears the page's
// events through www, which imports this one.
package engine

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/plc"
	"shingoedge/store"
	"shingoedge/store/processes"
	"shingoedge/store/stationlog"
)

// counterRecord is a line of two PLCs: a production counter that names its
// part (MES_Cell, slot 01), station 1 with a tag a hand, station 2 on the
// second PLC. Styles A, B and C run parts 1001, 1002 and 1003. The poll and
// the part monitor run only when a step says so.
type counterRecord struct {
	t       *testing.T
	db      *store.DB
	eng     *Engine
	cm      *catidMonitor
	pid     int64
	a, b    int64 // styles A and B
	listen  func(*Engine) (page func() []string)
	page    func() []string
	logged  int64
	was     map[string]string
	hears   string
	written strings.Builder
}

const (
	recordHand1 = "Sta010.Hand_1.ACC"
	recordHand2 = "Sta010.Hand_2.ACC"
	recordFar   = "Sta020.Clicks.ACC"
)

// CounterRecord drives the line through every kind of read a counter has and
// returns, step by step, what the pass wrote: the log's readings and draws, and
// the rows that moved among the seats, the hours and the counters, with every
// time left out ("set" for one that is there), what the changeover heard, and
// what listen says a page got since it was last asked.
func CounterRecord(t *testing.T, listen func(*Engine) (page func() []string)) string {
	t.Helper()
	r := &counterRecord{t: t, db: testEngineDB(t), listen: listen, was: map[string]string{}}
	r.build()
	r.start()
	r.set("plc", "MES_Cell.Prod_Counter_01", 100)
	r.set("plc", recordHand1, 10)
	r.set("plc", recordHand2, 20)
	r.set("plc-2", recordFar, 30)
	r.part(1001)
	r.pass("first reads")
	r.pass("nothing moved")
	r.set("plc", "MES_Cell.Prod_Counter_01", 103)
	r.set("plc", recordHand1, 12)
	r.set("plc-2", recordFar, 31)
	r.pass("3 made, 2 on hand 1, 1 at station 2")
	r.set("plc", recordHand1, 13)
	r.set("plc", recordHand2, 21)
	r.pass("a click on each hand")
	r.set("plc", recordHand2, 24)
	r.pass("3 on hand 2 alone")
	r.set("plc", "MES_Cell.Prod_Counter_01", 2)
	r.set("plc", recordHand1, 1)
	r.set("plc-2", recordFar, 0)
	r.pass("every counter starts over: 2 made, 1 on hand 1, none at station 2")
	r.set("plc", "MES_Cell.Prod_Counter_01", 42)
	r.set("plc", recordHand1, 31)
	r.set("plc-2", recordFar, 25)
	r.pass("every counter jumps")
	r.set("plc", "MES_Cell.Prod_Counter_01", "unread")
	r.set("plc", recordHand2, "unread")
	r.set("plc-2", recordFar, "unread")
	r.pass("the production counter, hand 2 and station 2 read no number")
	r.set("plc", "MES_Cell.Prod_Counter_01", 47)
	r.set("plc", recordHand2, 26)
	r.set("plc-2", recordFar, 25)
	r.pass("they read again: 5 made, 2 on hand 2, station 2 where it stood")

	r.start()
	r.set("plc", "MES_Cell.Prod_Counter_01", 50)
	r.set("plc", recordHand1, 33)
	r.part(1001)
	r.pass("a restart: 3 made and 2 on hand 1 meanwhile, hand 2 not there, the second PLC not connected")
	r.set("plc", recordHand2, 27)
	r.set("plc-2", recordFar, 29)
	r.pass("hand 2 and the second PLC are back, 1 and 4 on")

	r.part(1003)
	r.strokes("a stroke each on C's part, off the plan")
	r.part(1009)
	r.strokes("a stroke each on a part no style runs: held")
	r.part(1001)
	co, err := r.eng.changeoverService.Create(r.pid, &r.a, r.b, "test", "", nil, nil, nil)
	testutil.MustNoErr(t, err, "open a changeover to B")
	r.strokes("a changeover to B is open, a stroke each on A's part")
	r.part(1002)
	r.up("plc", recordHand1, 1)
	r.pass("B's part is at station 1 and not yet at the end of the line")
	r.strokes("a stroke each on B's part, B not yet running")
	_, err = r.eng.completeCutover(r.pid, co, triggeredManual, CutoverForced)
	testutil.MustNoErr(t, err, "B runs")
	r.strokes("B runs, a stroke each")
	r.part(1001)
	testutil.MustNoErr(t, r.eng.flipActiveStyle(r.pid, &r.a), "a person sets A running")
	r.strokes("A runs again, a stroke each")
	r.repoint()
	return r.written.String()
}

// build makes the line: a consume position the production counter counts, a
// produce one, and one at each station, every one with a bin.
func (r *counterRecord) build() {
	r.t.Helper()
	var err error
	r.pid, err = r.db.CreateProcess("LINE", "", "", "", false)
	testutil.MustNoErr(r.t, err, "the process")
	testutil.MustNoErr(r.t, r.db.SetProcessCounter(r.pid, "plc", "MES_Cell.Prod_Counter_01", true, "", false), "its counter")
	styles := map[string]int64{}
	for _, s := range [][2]string{{"A", "1001"}, {"B", "1002"}, {"C", "1003"}} {
		id, err := r.db.CreateStyle(s[0], "", r.pid)
		testutil.MustNoErr(r.t, err, "style "+s[0])
		testutil.MustNoErr(r.t, r.db.SetStyleExpectedCATID(id, s[1]), "its part")
		styles[s[0]] = id
	}
	r.a, r.b = styles["A"], styles["B"]
	testutil.MustNoErr(r.t, r.db.SetActiveStyle(r.pid, &r.a), "A runs")
	_, err = r.db.Exec(`INSERT INTO plc_catid_observations (process_id, plc_name, catid, first_seen, last_seen)
		VALUES (?, 'plc', '1001', datetime('now', '-9 days'), datetime('now', '-8 days'))`, r.pid)
	testutil.MustNoErr(r.t, err, "the PLC has named A's part")
	seats := map[string]int64{}
	for i, name := range []string{"LINE-IN", "LINE-OUT", "STATION-1", "STATION-2"} {
		node, err := r.db.CreateProcessNode(processes.NodeInput{ProcessID: r.pid, CoreNodeName: name, Code: name, Name: name,
			Sequence: i + 1, Enabled: true})
		testutil.MustNoErr(r.t, err, name)
		_, err = r.db.EnsureProcessNodeRuntime(node)
		testutil.MustNoErr(r.t, err, name+"'s seat")
		role, count := protocol.ClaimRoleConsume, 500
		if name == "LINE-OUT" {
			role, count = protocol.ClaimRoleProduce, 0
		}
		var first int64
		for _, s := range []string{"A", "B", "C"} {
			claim, err := upsertClaimRetiredMode(r.db, processes.NodeClaimInput{StyleID: styles[s], CoreNodeName: name, Role: role,
				SwapMode: protocol.SwapModeSimple, PayloadCode: "PART-" + s, UOPCapacity: 1000, InboundSource: "SRC",
				OutboundDestination: "DST"})
			testutil.MustNoErr(r.t, err, name+" under "+s)
			if s == "A" {
				first = claim
			}
		}
		bin := int64(7001 + i)
		testutil.MustNoErr(r.t, seatBind(r.db, node, &first, &bin, count), name+"'s bin")
		seats[name] = node
	}
	for _, c := range [][5]string{{"STATION-1", "station 1", "plc", recordHand1, recordHand2}, {"STATION-2", "station 2", "plc-2", recordFar, ""}} {
		id, err := r.db.CreateLineCounter(r.pid, c[1], c[2], c[3], c[4])
		testutil.MustNoErr(r.t, err, c[1])
		testutil.MustNoErr(r.t, r.db.SetNodeLineCounter(seats[c[0]], &id), c[0]+" counted there")
	}
}

// start is a start of the Edge over the line's database, up to its first pass:
// no tag is in the poll's cache.
func (r *counterRecord) start() {
	r.t.Helper()
	eng := testEngine(r.t, r.db)
	eng.cfg.StationUID, eng.catidStableWindow = "edge.a", time.Hour
	eng.writeStartRow()
	eng.plcMgr = plc.NewManager(r.db, config.WarLinkConfig{}, 0, 10, &plcEmitter{bus: eng.Events, eng: eng}, &recordingWarlink{
		tags: []plc.WarlinkTagInfo{{Name: "MES_Cell.Prod_Counter_01", Type: "DINT"}, {Name: "MES_Cell.Prod_Counter_02", Type: "DINT"}}})
	eng.plcMgr.SetPointHold(eng.catchUpHeld)
	eng.wireEventHandlers()
	r.cm = &catidMonitor{eng: eng, states: map[int64]*catidState{}}
	r.cm.prime()
	eng.catidMon = r.cm
	eng.tickMonitor.Store(r.cm)
	r.eng, r.hears = eng, ""
	r.page = r.listen(eng)
	eng.publishCounter(r.pid) // as the process's first style does
}

func (r *counterRecord) set(plcName, tag string, v any) {
	if n, ok := v.(int); ok {
		v = float64(n)
	}
	r.eng.plcMgr.SetTagValueForTest(plcName, tag, v)
}

// up moves a tag n on.
func (r *counterRecord) up(plcName, tag string, n float64) {
	r.t.Helper()
	v, err := r.eng.plcMgr.ReadTag(plcName, tag)
	testutil.MustNoErr(r.t, err, tag)
	r.eng.plcMgr.SetTagValueForTest(plcName, tag, v.(float64)+n)
}

// part puts the PLC on a part, and the monitor reads it until it is confirmed.
func (r *counterRecord) part(catid int) {
	r.t.Helper()
	r.set("plc", "MES_Cell.CATID_01", catid)
	r.cm.tick(time.Now().Add(-plcEdgeDebounce - time.Millisecond))
	r.cm.tick(time.Now())
	if s, ok := r.cm.snapshot(r.pid); !ok || s.value != fmt.Sprint(catid) {
		r.t.Fatalf("the monitor reads %+v, want part %d", s, catid)
	}
}

// strokes is a pass that finds one stroke at every counter.
func (r *counterRecord) strokes(what string) {
	r.t.Helper()
	r.up("plc", "MES_Cell.Prod_Counter_01", 1)
	r.up("plc", recordHand1, 1)
	r.up("plc-2", recordFar, 1)
	r.pass(what)
}

// repoint moves the PLC's count to slot 02 while the setup still reads 01, and
// takes the page's one click: the strokes since wait for slot 02's part.
func (r *counterRecord) repoint() {
	r.t.Helper()
	at := time.Now().Add(-3 * time.Minute)
	r.set("plc", "MES_Cell.CATID_02", 1001)
	r.set("plc", "MES_Cell.Prod_Counter_02", 10)
	r.cm.watchSlots(at)
	r.up("plc", "MES_Cell.Prod_Counter_01", 2)
	r.pass("2 made, the last on slot 01")
	r.cm.watchSlots(at.Add(time.Minute))
	r.set("plc", "MES_Cell.Prod_Counter_02", 14)
	r.cm.watchSlots(at.Add(2 * time.Minute))
	r.set("plc", "MES_Cell.Prod_Counter_02", 17)
	testutil.MustNoErr(r.t, r.eng.EditProcessCounter(r.pid, domain.ProcessCounterEdit{PLCName: "plc",
		TagName: "MES_Cell.Prod_Counter_02", Enabled: true}), "the click")
	r.poll("re-pointed to slot 02, whose part is not read yet: held")
	r.pass("slot 02's part is read: the 7 since the PLC moved")
	r.up("plc", "MES_Cell.Prod_Counter_02", 1)
	r.pass("1 more on slot 02")
}

// pass is a poll pass after the monitor's read, so the part it holds is fresh
// however slow the machine.
func (r *counterRecord) pass(what string) {
	r.t.Helper()
	r.cm.tick(time.Now())
	goodForTheTest(r.cm, r.pid)
	r.poll(what)
}

// poll is one poll pass and what it left.
func (r *counterRecord) poll(what string) {
	r.t.Helper()
	r.eng.plcMgr.PollPassForTest()
	fmt.Fprintf(&r.written, "== %s\n", what)
	rows, err := r.db.Query(`SELECT id, kind, body FROM station_log WHERE id > ? AND kind IN (?, ?) ORDER BY id`, r.logged,
		string(stationlog.KindReading), string(stationlog.KindDraw))
	testutil.MustNoErr(r.t, err, "the log")
	for rows.Next() {
		var kind, body string
		testutil.MustNoErr(r.t, rows.Scan(&r.logged, &kind, &body), "a row")
		var b map[string]any
		testutil.MustNoErr(r.t, json.Unmarshal([]byte(body), &b), "a row's body")
		delete(b, "at")
		out, err := json.Marshal(b)
		testutil.MustNoErr(r.t, err, "a row's body")
		fmt.Fprintf(&r.written, "log     %d %s %s\n", r.logged, kind, out)
	}
	testutil.MustNoErr(r.t, rows.Err(), "the log's rows")
	rows.Close()
	r.moved("seat", `SELECT * FROM process_node_runtime_states ORDER BY id`)
	r.moved("hour", `SELECT style_id AS id, SUM(delta) AS made FROM hourly_counts GROUP BY style_id ORDER BY style_id`)
	r.moved("line", `SELECT c.point AS id, COALESCE(p.active_style_id, 0) AS style_id, c.plc_name, c.tag_name, c.last_count, c.last_poll_at,
		c.last_part_at, p.counter_enabled AS enabled, c.warlink_managed, c.last_counted_era, c.last_counted_id
		FROM line_counters c JOIN processes p ON p.id = c.process_id WHERE c.point IS NOT NULL ORDER BY c.point`)
	r.moved("station", `SELECT id, process_id, label, plc_name, tag_name, last_count, last_poll_at, warlink_managed,
		tag_name_2, last_count_2, last_poll_at_2, warlink_managed_2, deepest_run_out
		FROM line_counters WHERE point IS NULL ORDER BY id`)
	if last := r.cm.lastCountedTick(r.pid); last.kind != "" {
		if hears := fmt.Sprintf("%s %s", last.kind, last.catid); hears != r.hears {
			r.hears = hears
			fmt.Fprintf(&r.written, "cutover hears %s\n", hears)
		}
	}
	for _, e := range r.page() {
		fmt.Fprintf(&r.written, "page    %s\n", e)
	}
}

// moved writes the rows of query that differ from what the last pass left,
// each its columns that hold anything, a time as "set".
func (r *counterRecord) moved(what, query string) {
	r.t.Helper()
	rows, err := r.db.Query(query)
	testutil.MustNoErr(r.t, err, what)
	defer rows.Close()
	cols, err := rows.Columns()
	testutil.MustNoErr(r.t, err, what)
	for rows.Next() {
		vals, dest := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			dest[i] = &vals[i]
		}
		testutil.MustNoErr(r.t, rows.Scan(dest...), what)
		var line []string
		for i, c := range cols {
			v := fmt.Sprint(vals[i])
			if vals[i] == nil || v == "" || v == "0" {
				continue
			}
			if strings.HasSuffix(c, "_at") || c == "last_poll_at_2" || c == "last_counted_era" {
				v = "set"
			}
			line = append(line, c+"="+v)
		}
		key, now := what+fmt.Sprint(vals[0]), strings.Join(line, " ")
		if r.was[key] != now {
			r.was[key] = now
			fmt.Fprintf(&r.written, "%-7s %s\n", what, now)
		}
	}
	testutil.MustNoErr(r.t, rows.Err(), what)
}
