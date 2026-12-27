//go:build docker

package acts

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"

	"shingocore/asks"
	"shingocore/internal/testdb"
	"shingocore/messaging"
	"shingocore/store"
	"shingocore/store/stationlog"
)

// station is one station's log at a Core with doors of the test's own: it
// presses, each press a row, a page and that page's list, as an Edge does.
type station struct {
	t     *testing.T
	db    *store.DB
	r     *Runner
	uid   string
	row   int64
	waits []protocol.LogActWait
}

// newRunner is a runner over db that answers on its outbox, as cmd/shingocore
// makes it, with doors.
func newRunner(t *testing.T, db *store.DB, doors map[string]Door) *Runner {
	t.Helper()
	to := messaging.NewCoreHandler(db, nil, "core", "shingo.dispatch", nil)
	r := NewRunner(db, to.ReplyAct, func(names []string) ([]protocol.NodeBinsRow, error) {
		var rows []protocol.NodeBinsRow
		for _, n := range names {
			rows = append(rows, protocol.NodeBinsRow{Node: n})
		}
		return rows, nil
	})
	r.Register(doors)
	t.Cleanup(r.Stop)
	return r
}

func newStation(t *testing.T, uid string, doors map[string]Door) *station {
	t.Helper()
	db := testdb.OpenShared(t, testdb.FileKey(t))
	s := &station{t: t, db: db, uid: uid, r: newRunner(t, db, doors)}
	_, err := db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 0)`, uid)
	testutil.MustNoErr(t, err, "the station at era 1")
	return s
}

// press writes act, of kind, behind another ("" for none), and brings it to Core
// on a page of its own; Core takes no list yet.
func (s *station) press(act, kind, behind string) {
	s.t.Helper()
	s.row++
	body, err := json.Marshal(protocol.LogAct{Act: act, Kind: kind, Node: "N-1", Seat: 11, Behind: behind, Ask: json.RawMessage(`{}`)})
	testutil.MustNoErr(s.t, err, "the act")
	row, err := json.Marshal(protocol.LogRow{ID: s.row, Kind: protocol.LogKindAct, Body: body})
	testutil.MustNoErr(s.t, err, "its row")
	res, err := s.db.ApplyLogPage(stationlog.DecodePage(s.uid, protocol.LogPage{Era: 1, First: s.row, Rows: []json.RawMessage{row}}), nil)
	if err != nil || res.Outcome != stationlog.Stored || len(res.Aside) != 0 {
		s.t.Fatalf("the page of %s: %+v, %v", act, res, err)
	}
	s.waits = append(s.waits, protocol.LogActWait{Act: act, Kind: kind, Era: 1, Row: s.row})
}

// take has Core take the station's list as it stands, a heartbeat's (beat) or a
// page's.
func (s *station) take(beat bool) {
	s.r.Take(s.uid, &protocol.LogActs{Era: 1, Row: s.row, Acts: s.waits}, beat)
}

// list is a heartbeat's take, and waits for the runner to be done with it.
func (s *station) list() {
	s.t.Helper()
	s.take(true)
	s.r.running.Wait()
}

// aMinuteOn moves the station's last tries and its closed acts a minute back.
func (s *station) aMinuteOn() {
	s.t.Helper()
	_, err := s.db.Exec(`UPDATE station_acts SET tried_at = tried_at - interval '1 minute',
		closed_at = closed_at - interval '1 minute' WHERE station_uid = $1`, s.uid)
	testutil.MustNoErr(s.t, err, "a minute on")
}

// acts is each act of the station: "uuid open, try n" or "uuid status, try n".
func (s *station) acts() string {
	s.t.Helper()
	var out string
	testutil.MustNoErr(s.t, s.db.QueryRow(`SELECT COALESCE(string_agg(act || CASE WHEN closed_at IS NULL THEN ' open' ELSE ' ' ||
		COALESCE(status::text, 'unrun') END || ', try ' || tries, '; ' ORDER BY era, row_id), '')
		FROM station_acts WHERE station_uid = $1`, s.uid).Scan(&out), "the acts")
	return out
}

// answers is each answer on Core's outbox for the station, in order.
func (s *station) answers() []protocol.EdgeAnswer {
	s.t.Helper()
	rows, err := s.db.Query(`SELECT payload FROM outbox WHERE dst_station = $1 AND msg_type = 'data.reply.edge.answer' ORDER BY id`, s.uid)
	testutil.MustNoErr(s.t, err, "the outbox")
	defer rows.Close()
	var out []protocol.EdgeAnswer
	for rows.Next() {
		var (
			raw  []byte
			env  protocol.Envelope
			data protocol.Data
			a    protocol.EdgeAnswer
		)
		testutil.MustNoErr(s.t, rows.Scan(&raw), "an outbox row")
		testutil.MustNoErr(s.t, json.Unmarshal(raw, &env), "its envelope")
		testutil.MustNoErr(s.t, env.DecodePayload(&data), "its data")
		testutil.MustNoErr(s.t, json.Unmarshal(data.Body, &a), "its answer")
		if a.Act == nil || env.CorID != a.Act.Act {
			s.t.Errorf("an answer's correlation id is %q and its act %+v, want the act's uuid for both", env.CorID, a.Act)
		}
		out = append(out, a)
	}
	testutil.MustNoErr(s.t, rows.Err(), "the outbox")
	return out
}

// said is answers as "uuid status: sentence".
func (s *station) said() []string {
	out := []string{}
	for _, a := range s.answers() {
		out = append(out, strings.TrimSuffix(fmt.Sprintf("%s %d: %s", a.Act.Act, a.Status, a.Sentence), ": "))
	}
	return out
}

func (s *station) want(when, acts string, said ...string) {
	s.t.Helper()
	if got := s.acts(); got != acts {
		s.t.Errorf("%s: the acts are %q, want %q", when, got, acts)
	}
	if got := s.said(); len(got)+len(said) > 0 && !reflect.DeepEqual(got, said) {
		s.t.Errorf("%s: Core has said %q, want %q", when, got, said)
	}
}

// takes is a door that takes an act: it closes it with body in a transaction of
// its own, which it commits.
func takes(db func() *store.DB, body any) Door {
	return func(a Act, close Close) asks.Result {
		tx, err := db().Begin()
		if err != nil {
			return asks.CouldNot("begin", err)
		}
		defer tx.Rollback()
		if err := close(tx, Outcome{Body: body, AsOfEra: a.Era, AsOf: a.Row}); err != nil {
			return asks.CouldNot("close the act", err)
		}
		if err := tx.Commit(); err != nil {
			return asks.CouldNot("commit", err)
		}
		return asks.Result{Status: protocol.AnswerOK, Body: body}
	}
}

func answers(res asks.Result) Door { return func(Act, Close) asks.Result { return res } }

// TestRunner_WhatEachAnswerLeavesOfAnAct: a press is pressed, a second waits
// behind it, and the station lists both once a minute. A taken press and a
// refused one are closed and answered at the first list, and the second runs at
// once. One Core could not do, one its door panics on, and one its door says it
// took and did not close, are tried three times, the second press waiting, then
// answered as could not. A try the connection failed counts as none.
func TestRunner_WhatEachAnswerLeavesOfAnAct(t *testing.T) {
	t.Parallel()
	refused := asks.Result{Status: protocol.AnswerRefused, Sentence: "another bin stands there", Rows: []protocol.NodeBinsRow{{Node: "N-9"}}}
	const waits, second = "a-1 open, try %d; a-2 open, try 0", "a-2 200"
	for name, c := range map[string]struct {
		first Door
		// acts and said are what is so after each list, a minute apart.
		acts [4]string
		said [4][]string
	}{
		"taken": {nil, [4]string{"a-1 200, try 1; a-2 200, try 1"}, [4][]string{{"a-1 200", second}}},
		"refused": {answers(refused), [4]string{"a-1 409, try 1; a-2 200, try 1"},
			[4][]string{{"a-1 409: another bin stands there", second}}},
		"could not": {answers(asks.CouldNot("load the bin", errors.New("a column is missing"))),
			[4]string{fmt.Sprintf(waits, 1), fmt.Sprintf(waits, 2), "a-1 500, try 3; a-2 200, try 1"},
			[4][]string{{}, {}, {"a-1 500: Core could not load the bin. Press again.", second}}},
		"panics": {func(Act, Close) asks.Result { panic("no bin") },
			[4]string{fmt.Sprintf(waits, 1), fmt.Sprintf(waits, 2), "a-1 500, try 3; a-2 200, try 1"},
			[4][]string{{}, {}, {"a-1 500: Core could not finish this. Press again.", second}}},
		"says taken and closes nothing": {answers(asks.Result{Status: protocol.AnswerOK}),
			[4]string{fmt.Sprintf(waits, 1), fmt.Sprintf(waits, 2), "a-1 500, try 3; a-2 200, try 1"},
			[4][]string{{}, {}, {"a-1 500: Core could not do this. Press again.", second}}},
		"the connection lost": {answers(asks.CouldNot("load the bin", fmt.Errorf("begin: %w", sql.ErrConnDone))),
			[4]string{fmt.Sprintf(waits, 0), fmt.Sprintf(waits, 0), fmt.Sprintf(waits, 0), fmt.Sprintf(waits, 0)}, [4][]string{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var s *station
			ok := takes(func() *store.DB { return s.db }, nil)
			if c.first == nil {
				c.first = ok
			}
			s = newStation(t, "edge-run-"+strings.ReplaceAll(name, " ", "-"), map[string]Door{protocol.AskBinLoad: c.first, protocol.AskBinPush: ok})
			s.press("a-1", protocol.AskBinLoad, "")
			s.press("a-2", protocol.AskBinPush, "a-1")
			s.want("before a list", "a-1 open, try 0; a-2 open, try 0")
			for i, acts := range c.acts {
				if acts == "" {
					break
				}
				s.list()
				s.want(fmt.Sprintf("list %d", i+1), acts, c.said[i]...)
				if acts == fmt.Sprintf(waits, 1) {
					s.list()
					s.want("a list a moment later", acts, c.said[i]...)
				}
				s.aMinuteOn()
			}
			if name == "refused" {
				if got := s.answers()[0].Rows; !reflect.DeepEqual(got, refused.Rows) {
					t.Errorf("the refusal carries rows %+v, want the door's, %+v", got, refused.Rows)
				}
			}
		})
	}
}

// TestRunner_AnActOfAKindNoDoorTakes: it is refused at once and by name, as an
// ask of that kind is.
func TestRunner_AnActOfAKindNoDoorTakes(t *testing.T) {
	t.Parallel()
	s := newStation(t, "edge-run-unknown", nil)
	s.press("a-1", "bin.paint", "")
	s.list()
	s.want("the list", "a-1 501, try 1", `a-1 501: Core does not answer "bin.paint" — nothing was done`)
}

// TestRunner_ALaterActIsHandedTheOneItWasPressedBehind: its door reads whether
// that act was taken and the load it left its bin on, or why it was not taken,
// or that Core does not know it. One not taken is looked past where it was a
// COUNT, or of the later act's own kind: the door is handed the act before that
// one, down to one that is not looked past, or none. A row of the table is
// presses, each behind the one before it; + is one Core took and - one it
// refused, and the last door's hand is read.
func TestRunner_ALaterActIsHandedTheOneItWasPressedBehind(t *testing.T) {
	t.Parallel()
	var s *station
	handed := map[string]string{}
	door := func(a Act, close Close) asks.Result {
		handed[a.Act] = "none"
		if b := a.Before; b != nil {
			_, name, _ := strings.Cut(b.Act, " ")
			handed[a.Act] = fmt.Sprintf("%s: taken %t, load %d, why %q", name, b.Taken, b.Epoch, b.Why)
		}
		if strings.HasSuffix(a.Act, "-") {
			return asks.Result{Status: protocol.AnswerRefused, Sentence: "no"}
		}
		return takes(func() *store.DB { return s.db }, protocol.BinClearResponse{Status: "ok", DeltaEpoch: 9})(a, close)
	}
	kinds := map[string]string{"LOAD": protocol.AskBinLoad, "CLEAR": protocol.AskBinClear, "PUSH": protocol.AskBinPush, "COUNT": protocol.AskBinCount}
	doors := map[string]Door{}
	for _, kind := range kinds {
		doors[kind] = door
	}
	s = newStation(t, "edge-run-behind", doors)
	const taken, refused, unknown = ": taken true, load 9, why \"\"", ": taken false, load 0, why \"no\"", ": taken false, load 0, why \"\""
	presses := []struct{ names, want string }{
		{"LOAD", "none"},
		{"CLEAR+ LOAD", "1.CLEAR+" + taken},
		{"PUSH- LOAD", "1.PUSH-" + refused},
		{"? LOAD", "1.?" + unknown},
		{"COUNT- CLEAR", "none"},
		{"COUNT- PUSH", "none"},
		{"CLEAR- CLEAR", "none"},
		{"LOAD- LOAD", "none"},
		{"CLEAR- LOAD", "1.CLEAR-" + refused},
		{"LOAD- COUNT- PUSH", "1.LOAD-" + refused},
		{"LOAD+ COUNT- PUSH", "1.LOAD+" + taken},
		{"LOAD- COUNT- LOAD", "none"},
		{"LOAD+ LOAD- LOAD", "1.LOAD+" + taken},
		{"LOAD- LOAD- PUSH", "2.LOAD-" + refused},
		{"? COUNT- PUSH", "1.?" + unknown},
	}
	last := make([]string, len(presses))
	for i, p := range presses {
		for j, name := range strings.Fields(p.names) {
			act := fmt.Sprintf("%d %d.%s", i, j+1, name)
			if name != "?" {
				s.press(act, kinds[strings.TrimRight(name, "+-")], last[i])
			}
			last[i] = act
		}
	}
	s.press("n later", protocol.AskBinPush, "n COUNT-")
	s.press("n COUNT-", protocol.AskBinCount, "")
	s.list()
	for i, p := range presses {
		if got := handed[last[i]]; got != p.want {
			t.Errorf("%s: the last door was handed %q, want %q", p.names, got, p.want)
		}
	}
	if got := handed["n later"]; got != "COUNT-"+unknown {
		t.Errorf("behind a COUNT that Core has yet to do, the door was handed %q, want it as not taken", got)
	}

	// What a COUNT was pressed behind is in its row of the log alone.
	_, err := s.db.Exec(`DELETE FROM station_log l USING station_acts a WHERE a.act = 'n COUNT-' AND l.station_uid = a.station_uid AND l.era = a.era AND l.id = a.row_id`)
	testutil.MustNoErr(t, err, "a COUNT whose row Core does not hold")
	s.press("n after", protocol.AskBinPush, "n COUNT-")
	s.list()
	if got := handed["n after"]; got != "COUNT-"+refused {
		t.Errorf("behind a refused COUNT whose row Core does not hold, the door was handed %q, want it as refused", got)
	}
}

// show is v as JSON, its keys sorted: the database keeps an answer's body in an
// order of its own.
func show(v any) string {
	var sorted any
	b, err := json.Marshal(v)
	if err == nil {
		err = json.Unmarshal(b, &sorted)
	}
	if err == nil {
		b, err = json.Marshal(sorted)
	}
	if err != nil {
		return err.Error()
	}
	return string(b)
}

// TestRunner_AClosedActIsAnsweredAgain: the station names each act until it has
// its answer. Three come one by one, and each list names the ones before too,
// their answers still on the way: each is answered once. A minute later a
// heartbeat still names them, and each is answered again as it was, the refusal
// with the bins' rows as they are now, and no door runs again. A page then names
// one whose row Core could not read, which is told so at once, and one Core
// closed because the station no longer named it, which the heartbeat after the
// page tells that it was not done.
func TestRunner_AClosedActIsAnsweredAgain(t *testing.T) {
	t.Parallel()
	var (
		s    *station
		runs int
	)
	ok := takes(func() *store.DB { return s.db }, protocol.BinLoadResponse{Status: "ok", DeltaEpoch: 4})
	s = newStation(t, "edge-run-again", map[string]Door{
		protocol.AskBinLoad: func(a Act, close Close) asks.Result { runs++; return ok(a, close) },
		protocol.AskBinPush: answers(asks.Result{Status: protocol.AnswerRefused, Sentence: "the bin has no part"}),
	})
	for i, kind := range []string{protocol.AskBinLoad, protocol.AskBinPush, protocol.AskBinLoad} {
		s.press(fmt.Sprintf("a-%d", i+1), kind, "")
		s.list()
	}
	first := s.answers()
	if want := []string{"a-1 200", "a-2 409: the bin has no part", "a-3 200"}; !reflect.DeepEqual(s.said(), want) || runs != 2 {
		t.Fatalf("three presses: Core has said %q, and the LOADs ran %d time(s); want %q and two runs", s.said(), runs, want)
	}
	s.aMinuteOn()
	s.list()
	again := s.answers()
	first[1].Rows = []protocol.NodeBinsRow{{Node: "N-1"}}
	if got, want := show(again[3:]), show(first); got != want || runs != 2 {
		t.Errorf("a minute on the answers again are %s, and the LOADs ran %d time(s); want %s and two runs", got, runs, want)
	}

	s.press("a-4", protocol.AskBinLoad, "")
	named := s.waits
	s.waits = nil
	s.list()
	s.waits = append(named[3:], protocol.LogActWait{Act: "a-5", Kind: protocol.AskBinLoad, Era: 1, Row: 1})
	told := []string{"a-5 500: Core could not read this press. Press again.", "a-4 500: Core did not do this. Press again."}
	s.take(false)
	s.r.running.Wait()
	if got, want := s.said()[6:], told[:1]; !reflect.DeepEqual(got, want) {
		t.Errorf("a page names an act closed unrun and one Core could not read: Core says %q, want %q", got, want)
	}
	s.list()
	if got := s.said()[6:]; !reflect.DeepEqual(got, told) || runs != 2 {
		t.Errorf("the heartbeat after it: Core has said %q, and the LOADs ran %d time(s); want %q and two runs", got, runs, told)
	}
}

// TestRunner_AStopBetweenTheDoorsCommitAndTheAnswer: Core stops in the middle of
// an act. Where its door had committed, the answer is on the outbox by that same
// commit, and the Core that starts again runs no door for it. Where it had not,
// nothing of it is left but the try, and the act is run again when the station
// next names it.
func TestRunner_AStopBetweenTheDoorsCommitAndTheAnswer(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		committed bool
		stopped   string
		said      []string
		after     string
	}{
		"after the commit":  {true, "a-1 200, try 1", []string{"a-1 200"}, "a-1 200, try 1"},
		"before the commit": {false, "a-1 open, try 1", nil, "a-1 200, try 2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var s *station
			cut := make(chan struct{})
			reached := make(chan struct{})
			s = newStation(t, "edge-stop-"+strings.ReplaceAll(name, " ", "-"), map[string]Door{
				protocol.AskBinLoad: func(a Act, close Close) asks.Result {
					tx, err := s.db.Begin()
					testutil.MustNoErr(t, err, "the door's transaction")
					testutil.MustNoErr(t, close(tx, Outcome{}), "the close")
					if c.committed {
						testutil.MustNoErr(t, tx.Commit(), "the door's commit")
					} else {
						testutil.MustNoErr(t, tx.Rollback(), "the connection ends with Core")
					}
					reached <- struct{}{}
					<-cut // Core is gone: the runner hears no more of this door
					return asks.CouldNot("load the bin", sql.ErrConnDone)
				}})
			t.Cleanup(func() { close(cut) }) // before the runner's own stop
			s.press("a-1", protocol.AskBinLoad, "")
			s.take(false)
			<-reached
			s.want("Core stopped", c.stopped, c.said...)

			s.r = newRunner(t, s.db, map[string]Door{protocol.AskBinLoad: takes(func() *store.DB { return s.db }, nil)})
			s.want("Core started, and no list yet", c.stopped, c.said...)
			s.aMinuteOn()
			s.list()
			s.want("the station's next list", c.after, append(c.said, "a-1 200")...)
		})
	}
}

// TestRunner_AnActThatStopsCoreIsTriedThreeTimes: a press whose door stopped
// Core in each of its three tries is still open when Core starts again. It is
// answered as could not, its door not run, and the press behind it is done.
func TestRunner_AnActThatStopsCoreIsTriedThreeTimes(t *testing.T) {
	t.Parallel()
	var s *station
	s = newStation(t, "edge-stops-core", map[string]Door{protocol.AskBinPush: takes(func() *store.DB { return s.db }, nil),
		protocol.AskBinLoad: func(Act, Close) asks.Result { t.Error("the door ran a fourth time"); return asks.Result{} }})
	s.press("a-1", protocol.AskBinLoad, "")
	s.press("a-2", protocol.AskBinPush, "")
	_, err := s.db.Exec(`UPDATE station_acts SET tries = 3, tried_at = now() - interval '1 minute' WHERE station_uid = $1 AND act = 'a-1'`, s.uid)
	testutil.MustNoErr(t, err, "three tries that stopped Core")
	s.list()
	s.want("Core is back", "a-1 500, try 4; a-2 200, try 1", "a-1 500: Core could not do this. Press again.", "a-2 200")
}

// TestRunner_ADoorThatHangsHoldsItsStationsActsAlone: one station's door hangs.
// Its later press waits, and so does nobody else: another station's press is
// done and answered, and both stations' lists are taken meanwhile.
func TestRunner_ADoorThatHangsHoldsItsStationsActsAlone(t *testing.T) {
	t.Parallel()
	var a *station
	ok := takes(func() *store.DB { return a.db }, nil)
	in, out := make(chan struct{}), make(chan struct{})
	a = newStation(t, "edge-hang-a", map[string]Door{protocol.AskBinPush: ok,
		protocol.AskBinLoad: func(act Act, close Close) asks.Result {
			if act.Act == "a-1" {
				in <- struct{}{}
				<-out
			}
			return ok(act, close)
		}})
	b := newStation(t, "edge-hang-b", nil)
	b.r = a.r
	a.press("a-1", protocol.AskBinLoad, "")
	a.take(false)
	<-in
	a.press("a-2", protocol.AskBinPush, "")
	a.take(false)
	b.press("b-1", protocol.AskBinLoad, "")
	b.take(false)
	testutil.Eventually(t, 10*time.Second, func() bool { return b.acts() == "b-1 200, try 1" })
	b.want("while the other station's door hangs", "b-1 200, try 1", "b-1 200")
	a.want("its own door hangs", "a-1 open, try 1; a-2 open, try 0")
	close(out)
	a.r.running.Wait()
	a.want("the door came back", "a-1 200, try 1; a-2 200, try 1", "a-1 200", "a-2 200")
}

// TestRunner_StopWaitsForTheActInHandAndStartsNoMore: Core stops while a door
// runs. The act in hand is done to its end; the one behind it is left for the
// Core that starts next, and so is a list that still comes.
func TestRunner_StopWaitsForTheActInHandAndStartsNoMore(t *testing.T) {
	t.Parallel()
	var s *station
	ok := takes(func() *store.DB { return s.db }, nil)
	in, out := make(chan struct{}), make(chan struct{})
	s = newStation(t, "edge-stopping", map[string]Door{protocol.AskBinPush: ok,
		protocol.AskBinLoad: func(a Act, close Close) asks.Result { in <- struct{}{}; <-out; return ok(a, close) }})
	s.press("a-1", protocol.AskBinLoad, "")
	s.press("a-2", protocol.AskBinPush, "")
	s.take(false)
	<-in
	stopped := make(chan struct{})
	go func() { s.r.Stop(); close(stopped) }()
	testutil.Eventually(t, 5*time.Second, func() bool { s.r.mu.Lock(); defer s.r.mu.Unlock(); return s.r.stopping })
	select {
	case <-stopped:
		t.Error("the stop did not wait for the act in hand")
	default:
	}
	close(out)
	<-stopped
	s.want("stopped", "a-1 200, try 1; a-2 open, try 0", "a-1 200")
	s.list()
	s.want("a list after the stop", "a-1 200, try 1; a-2 open, try 0", "a-1 200")
}

// TestRunner_WaitsWhileCoreCatchesUp: a press comes while Core still reads what
// waited for it. It is not run; the end of the wait runs it, with no list more.
// A wait that ends with no word (its limit) is over at the station's next list.
func TestRunner_WaitsWhileCoreCatchesUp(t *testing.T) {
	t.Parallel()
	for _, told := range []bool{true, false} {
		t.Run(fmt.Sprintf("told %v", told), func(t *testing.T) {
			t.Parallel()
			var s *station
			s = newStation(t, fmt.Sprintf("edge-catch-up-%v", told), map[string]Door{
				protocol.AskBinLoad: takes(func() *store.DB { return s.db }, nil)})
			catching := true
			s.r.HoldWhile(func() bool { return catching })
			s.press("a-1", protocol.AskBinLoad, "")
			s.list()
			s.want("while Core catches up", "a-1 open, try 0")
			catching = false
			if told {
				s.r.CaughtUp()
				s.r.running.Wait()
			} else {
				s.list()
			}
			s.want("once it has", "a-1 200, try 1", "a-1 200")
		})
	}
}
