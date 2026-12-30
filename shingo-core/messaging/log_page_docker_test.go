//go:build docker

package messaging

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/acts"
	"shingocore/asks"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/stationlog"
)

// heldRows is the "station|era|id" of every row Core holds, in key order.
func heldRows(t *testing.T, db *store.DB) []string {
	t.Helper()
	rows, err := db.DB.Query(`SELECT station_uid || '|' || era || '|' || id FROM station_log ORDER BY 1`)
	testutil.MustNoErr(t, err, "read the rows")
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		testutil.MustNoErr(t, rows.Scan(&s), "scan")
		out = append(out, s)
	}
	testutil.MustNoErr(t, rows.Err(), "read the rows")
	return out
}

// TestHandleLogPage_TheStationIsTheEnvelopes: a page from station A whose
// rows name station B is A's rows; and a page the fault fails (SetLogPageFault,
// told the station, era and first id) writes nothing, so the same page sent
// again applies.
func TestHandleLogPage_TheStationIsTheEnvelopes(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	svc := NewCoreDataService(db, &captureResponder{}, service.EpochAnnounce{})
	var p protocol.LogPage
	testutil.MustNoErr(t, json.Unmarshal([]byte(`{"era":0,"first":1,"station":"stn-b","rows":[
		{"id":1,"kind":"reading","body":{"station":"stn-b"}},{"id":2,"kind":"reading","body":{}}]}`), &p), "the page")
	var told []any
	svc.SetLogPageFault(func(station string, era, first int64) error {
		told = []any{station, era, first}
		return errors.New("the database went away")
	})
	svc.HandleLogPage(ticksEnv("stn-a"), &p)
	if got := heldRows(t, db); len(got) != 0 {
		t.Fatalf("a failed page wrote %q", got)
	}
	if want := []any{"stn-a", int64(0), int64(1)}; !reflect.DeepEqual(told, want) {
		t.Errorf("the fault was told %v, want %v", told, want)
	}
	svc.SetLogPageFault(nil)
	svc.HandleLogPage(ticksEnv("stn-a"), &p)
	if got, want := heldRows(t, db), []string{"stn-a|0|1", "stn-a|0|2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Core holds %q, want %q", got, want)
	}
}

// logStation is a station introduced to the registry, with its heartbeats'
// acks captured.
type logStation struct {
	t    *testing.T
	db   *store.DB
	svc  *CoreDataService
	resp *captureResponder
	uid  string
}

func newLogStation(t *testing.T, db *store.DB, uid string) *logStation {
	t.Helper()
	_, err := db.IntroduceEdge(uid, "host-"+uid, "v-test")
	testutil.MustNoErr(t, err, "introduce "+uid)
	resp := &captureResponder{}
	return &logStation{t: t, db: db, svc: NewCoreDataService(db, resp, service.EpochAnnounce{}), resp: resp, uid: uid}
}

// beat sends a heartbeat decoded from body, as the router decodes one, and
// returns the ack's log answer as JSON ("null" for none).
func (s *logStation) beat(body string) string {
	s.t.Helper()
	var hb protocol.EdgeHeartbeat
	testutil.MustNoErr(s.t, json.Unmarshal([]byte(body), &hb), "the heartbeat")
	s.svc.HandleEdgeHeartbeat(ticksEnv(s.uid), &hb)
	ack, ok := s.resp.replies[len(s.resp.replies)-1].payload.(*protocol.EdgeHeartbeatAck)
	if !ok {
		s.t.Fatalf("the last reply is %T, not the ack", s.resp.replies[len(s.resp.replies)-1].payload)
	}
	b, err := json.Marshal(ack.Log)
	testutil.MustNoErr(s.t, err, "the ack's log")
	return string(b)
}

// page sends rows first.. of era as one page: start rows where marks names
// a mark, readings elsewhere, an unreadable row at each id in bad.
func (s *logStation) page(era, first, last int64, marks map[int64]string, bad ...int64) {
	s.t.Helper()
	p := protocol.LogPage{Era: era, First: first}
	for id := first; id <= last; id++ {
		row := fmt.Sprintf(`{"id":%d,"kind":"reading","body":{"delta":1}}`, id)
		if m, ok := marks[id]; ok {
			row = fmt.Sprintf(`{"id":%d,"kind":"start","body":{"mark":%q}}`, id, m)
		}
		if slices.Contains(bad, id) {
			row = fmt.Sprintf(`{"id":%d,"kind":"start","body":"no object"}`, id)
		}
		p.Rows = append(p.Rows, json.RawMessage(row))
	}
	s.svc.HandleLogPage(ticksEnv(s.uid), &p)
}

// applied is the station's "era|applied" at Core, "none" without a row.
func (s *logStation) applied() string {
	s.t.Helper()
	var era, id int64
	err := s.db.DB.QueryRow(`SELECT era, applied_id FROM station_log_applied WHERE station_uid = $1`, s.uid).Scan(&era, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return "none"
	}
	testutil.MustNoErr(s.t, err, "the applied row")
	return fmt.Sprintf("%d|%d", era, id)
}

// registry is the station's log columns, "era|head|core era|applied|stood",
// "-" for NULL.
func (s *logStation) registry() string {
	s.t.Helper()
	var got string
	testutil.MustNoErr(s.t, s.db.DB.QueryRow(`SELECT COALESCE(log_era::text, '-') || '|' || COALESCE(log_head::text, '-') ||
		'|' || COALESCE(log_core_era::text, '-') || '|' || COALESCE(log_applied::text, '-') || '|' || log_stood_acks
		FROM edge_registry WHERE station_uid = $1`, s.uid).Scan(&got), "the registry's log columns")
	return got
}

// held is the "era:count" of the station's rows at Core, by era.
func (s *logStation) held() string {
	s.t.Helper()
	rows, err := s.db.DB.Query(`SELECT era || ':' || count(*) FROM station_log WHERE station_uid = $1 GROUP BY era ORDER BY era`, s.uid)
	testutil.MustNoErr(s.t, err, "the rows held")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var e string
		testutil.MustNoErr(s.t, rows.Scan(&e), "scan")
		out = append(out, e)
	}
	testutil.MustNoErr(s.t, rows.Err(), "the rows held")
	return strings.Join(out, " ")
}

// closes is the station's closed eras, "era|closed before" each; an era Core
// holds open is not one.
func (s *logStation) closes() string {
	s.t.Helper()
	rows, err := s.db.DB.Query(`SELECT era || '|' || closed_before FROM station_log_eras
		WHERE station_uid = $1 AND closed_before IS NOT NULL ORDER BY era`, s.uid)
	testutil.MustNoErr(s.t, err, "the closed eras")
	defer rows.Close()
	var out []string
	for rows.Next() {
		var e string
		testutil.MustNoErr(s.t, rows.Scan(&e), "scan")
		out = append(out, e)
	}
	testutil.MustNoErr(s.t, rows.Err(), "the closed eras")
	return strings.Join(out, " ")
}

// TestLogHeartbeat_AnOlderEdgeIsOnTheOldStream: a heartbeat with no log (an
// Edge at v0.21.1 or v0.22.0 sends none: their EdgeHeartbeat has no "log" key)
// is acked with no log answer and leaves the station's applied row as it was
// (era 1, row 10), and makes none for a station without one. A station that
// shipped the log and goes back to the old stream has its log columns NULL
// and its stood count 0: never listed as rows not arriving.
func TestLogHeartbeat_AnOlderEdgeIsOnTheOldStream(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	old := newLogStation(t, db, "stn-old")
	_, err := db.DB.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 10)`, old.uid)
	testutil.MustNoErr(t, err, "the station at era 1 row 10")
	const oldBody = `{"timezone":"America/Chicago","feeds":{},"owned":{},"placed_seq_high":0}`
	if got := old.beat(oldBody); got != "null" {
		t.Errorf("an old Edge's ack carries the log answer %s, want none", got)
	}
	if got := old.applied(); got != "1|10" {
		t.Errorf("an old Edge's heartbeat moved its applied row to %s, want 1|10", got)
	}
	if got := old.registry(); got != "-|-|-|-|0" {
		t.Errorf("an old Edge's registry log columns are %s, want -|-|-|-|0", got)
	}
	fresh := newLogStation(t, db, "stn-old-fresh")
	fresh.beat(oldBody)
	if got := fresh.applied(); got != "none" {
		t.Errorf("an old Edge's heartbeat made its station an applied row %s, want none", got)
	}
	fresh.beat(`{"log":{"era":1,"head":4,"starts":[{"id":1,"mark":"m-a"}]}}`)
	if got := fresh.registry(); got != "1|4|1|0|1" {
		t.Fatalf("a shipping Edge's registry log columns are %s, want 1|4|1|0|1", got)
	}
	fresh.beat(oldBody)
	if got := fresh.registry(); got != "-|-|-|-|0" {
		t.Errorf("back on the old stream, its registry log columns are %s, want -|-|-|-|0", got)
	}
}

// TestLogHeartbeat_AFileThatWentBackClosesTheEra: a station adopted at era
// 1, rows 1-80 applied (start rows 1 and 41, row 30 set aside). A heartbeat
// naming those starts, a start at 30 (Core holds no readable row there: no
// evidence) and one above the applied row closes nothing. One naming a start
// at 71, where Core holds a reading, closes era 1 before 71: the ack names
// era 2 at row 0 and the re-key point, Core's rows of era 1 stay, and a page
// of era 1 is refused. A second heartbeat in era 1 is told the same and
// closes nothing more; the re-keyed Edge ships era 2 from row 1. A second
// station whose head (60) is below its applied row (80), with every start
// held, closes before 61.
func TestLogHeartbeat_AFileThatWentBackClosesTheEra(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	s := newLogStation(t, db, "stn-back")
	starts := map[int64]string{1: "m-a", 41: "m-b"}
	if got, want := s.beat(`{"log":{"era":1,"head":80,"starts":[{"id":1,"mark":"m-a"},{"id":41,"mark":"m-b"}]}}`),
		`{"capability":"station-log/1","era":1,"applied":0}`; got != want {
		t.Fatalf("the first heartbeat's answer = %s, want %s", got, want)
	}
	s.page(1, 1, 80, starts, 30)
	if got, want := s.beat(`{"log":{"era":1,"head":85,"starts":[{"id":1,"mark":"m-a"},{"id":30,"mark":"m-x"},
		{"id":41,"mark":"m-b"},{"id":81,"mark":"m-c"}]}}`), `{"capability":"station-log/1","era":1,"applied":80}`; got != want {
		t.Fatalf("a heartbeat whose file did not go back: answer %s, want %s", got, want)
	}
	if got := s.closes(); got != "" {
		t.Fatalf("a file that did not go back closed %q", got)
	}
	backBody := `{"log":{"era":1,"head":75,"starts":[{"id":1,"mark":"m-a"},{"id":41,"mark":"m-b"},{"id":71,"mark":"m-d"}]}}`
	want := `{"capability":"station-log/1","era":2,"applied":0,"rekey":{"era":1,"from":71}}`
	if got := s.beat(backBody); got != want {
		t.Errorf("the file went back at 71: answer %s, want %s", got, want)
	}
	if got, closes, applied := s.held(), s.closes(), s.applied(); got != "1:79" || closes != "1|71" || applied != "2|0" {
		t.Errorf("after the close: rows held %q, closed eras %q, applied %s; want 1:79, 1|71, 2|0", got, closes, applied)
	}
	if got := s.registry(); got != "1|75|2|0|1" {
		t.Errorf("after the close the registry's log columns are %s, want 1|75|2|0|1", got)
	}
	s.page(1, 81, 82, nil)
	if got := s.beat(backBody); got != want {
		t.Errorf("the Edge still in era 1: answer %s, want %s", got, want)
	}
	if got, closes := s.held(), s.closes(); got != "1:79" || closes != "1|71" {
		t.Errorf("a page and a heartbeat in the closed era: rows held %q, closed eras %q; want 1:79 and 1|71", got, closes)
	}
	if got, want := s.beat(`{"log":{"era":2,"head":5,"starts":[{"id":1,"mark":"m-d"}]}}`),
		`{"capability":"station-log/1","era":2,"applied":0}`; got != want {
		t.Errorf("the re-keyed Edge: answer %s, want %s", got, want)
	}
	s.page(2, 1, 5, map[int64]string{1: "m-d"})
	if got, applied := s.held(), s.applied(); got != "1:79 2:5" || applied != "2|5" {
		t.Errorf("era 2 shipped: rows held %q, applied %s; want 1:79 2:5 and 2|5", got, applied)
	}

	low := newLogStation(t, db, "stn-back-low")
	low.beat(`{"log":{"era":1,"head":80,"starts":[{"id":1,"mark":"m-a"}]}}`)
	low.page(1, 1, 80, map[int64]string{1: "m-a"})
	if got, want := low.beat(`{"log":{"era":1,"head":60,"starts":[{"id":1,"mark":"m-a"}]}}`),
		`{"capability":"station-log/1","era":2,"applied":0,"rekey":{"era":1,"from":61}}`; got != want {
		t.Errorf("a head below the applied row: answer %s, want %s", got, want)
	}
	if got := low.closes(); got != "1|61" {
		t.Errorf("a head below the applied row closed %q, want 1|61", got)
	}
}

// TestLogHeartbeat_ARestoredCoreTakesTheResentRows: a Core restored to row 10
// of the station's 15 (and to placement stamp 10) answers the heartbeat that
// names head 15 and told stamp 50 with row 10 and no new era; its next stamp
// is 51, and rows 11-15 sent again from there apply. A Core restored to era 1
// at row 30 whose Edge is in era 2 takes era 2 at row 0 and holds era 1 open
// at row 30, naming it on the ack: the Edge's era 1 rows 31-40 apply there,
// and its era 2 in era 2.
func TestLogHeartbeat_ARestoredCoreTakesTheResentRows(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	s := newLogStation(t, db, "stn-restored")
	s.beat(`{"log":{"era":1,"head":15,"starts":[{"id":1,"mark":"m-a"}]}}`)
	s.page(1, 1, 15, map[int64]string{1: "m-a"})
	_, err := db.DB.Exec(`DELETE FROM station_log WHERE station_uid = $1 AND id > 10`, s.uid)
	testutil.MustNoErr(t, err, "the restored copy")
	_, err = db.DB.Exec(`UPDATE station_log_applied SET applied_id = 10 WHERE station_uid = $1`, s.uid)
	testutil.MustNoErr(t, err, "the restored applied row")
	_, err = db.DB.Exec(`SELECT setval('bin_placement_seq', 10)`)
	testutil.MustNoErr(t, err, "the restored stamp sequence")
	if got, want := s.beat(`{"placed_seq_high":50,"log":{"era":1,"head":15,"starts":[{"id":1,"mark":"m-a"}]}}`),
		`{"capability":"station-log/1","era":1,"applied":10}`; got != want {
		t.Errorf("the restored Core's answer = %s, want %s", got, want)
	}
	if next := nextPlacementStamp(t, db); next != 51 {
		t.Errorf("after the heartbeat the next stamp is %d, want 51, above the told stamp 50", next)
	}
	s.page(1, 11, 15, nil)
	if got, applied, closes := s.held(), s.applied(), s.closes(); got != "1:15" || applied != "1|15" || closes != "" {
		t.Errorf("the resent rows: held %q, applied %s, closed eras %q; want 1:15, 1|15 and none", got, applied, closes)
	}

	ahead := newLogStation(t, db, "stn-restored-ahead")
	_, err = db.DB.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 30)`, ahead.uid)
	testutil.MustNoErr(t, err, "a Core restored to era 1")
	const era2 = `{"log":{"era":2,"head":7,"starts":[{"id":1,"mark":"m-b"}]}}`
	if got, want := ahead.beat(era2),
		`{"capability":"station-log/1","era":2,"applied":0,"eras":[{"era":1,"applied":30}]}`; got != want {
		t.Errorf("an Edge an era ahead of the restored Core: answer %s, want %s", got, want)
	}
	ahead.page(2, 1, 7, map[int64]string{1: "m-b"})
	ahead.page(1, 31, 40, nil)
	if got, held := ahead.applied(), ahead.held(); got != "2|7" || held != "1:10 2:7" {
		t.Errorf("the Edge's eras 1 and 2: applied %s, held %q; want 2|7 and 1:10 2:7", got, held)
	}
	if got, want := ahead.beat(era2),
		`{"capability":"station-log/1","era":2,"applied":7,"eras":[{"era":1,"applied":40}]}`; got != want {
		t.Errorf("after both eras' rows: answer %s, want %s", got, want)
	}
}

// TestLogHeartbeat_AnEdgeBelowCoresEraShipsThere: a Core at era 2 holding no
// record of era 1 (it took a wrong era before it kept the eras it left)
// answers an Edge still writing in era 1 with era 1 open at the highest row it
// holds there, 10; the Edge's rows 11-14 apply in era 1 and the station stays
// at era 2. The registry records era 1 and the row Core applied there, so its
// stood count is 0 once Core holds every row. A file that goes back in era 1
// (a start at 12, where Core holds a reading) closes era 1 before 12: Core
// holds era 2 open and names era 3 for the re-key, the registry records era 3,
// and a page of the closed era is refused.
func TestLogHeartbeat_AnEdgeBelowCoresEraShipsThere(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	s := newLogStation(t, db, "stn-below")
	s.beat(`{"log":{"era":1,"head":10,"starts":[{"id":1,"mark":"m-a"}]}}`)
	s.page(1, 1, 10, map[int64]string{1: "m-a"})
	_, err := db.DB.Exec(`UPDATE station_log_applied SET era = 2, applied_id = 0 WHERE station_uid = $1`, s.uid)
	testutil.MustNoErr(t, err, "a Core in a wrong era")
	const head14 = `{"log":{"era":1,"head":14,"starts":[{"id":1,"mark":"m-a"}]}}`
	if got, want := s.beat(head14), `{"capability":"station-log/1","era":2,"applied":0,"eras":[{"era":1,"applied":10}]}`; got != want {
		t.Errorf("an Edge in era 1 below Core's 2: answer %s, want %s", got, want)
	}
	var registry []string
	registry = append(registry, s.registry())
	s.page(1, 11, 14, nil)
	if got, applied := s.held(), s.applied(); got != "1:14" || applied != "2|0" {
		t.Errorf("the Edge's rows 11-14: held %q, applied %s; want 1:14 and 2|0", got, applied)
	}
	if got, want := s.beat(head14), `{"capability":"station-log/1","era":2,"applied":0,"eras":[{"era":1,"applied":14}]}`; got != want {
		t.Errorf("after the Edge's rows 11-14: answer %s, want %s", got, want)
	}
	registry = append(registry, s.registry())
	if got, want := s.beat(`{"log":{"era":1,"head":13,"starts":[{"id":1,"mark":"m-a"},{"id":12,"mark":"m-b"}]}}`),
		`{"capability":"station-log/1","era":3,"applied":0,"rekey":{"era":1,"from":12},"eras":[{"era":2,"applied":0}]}`; got != want {
		t.Errorf("a file that went back in era 1: answer %s, want %s", got, want)
	}
	registry = append(registry, s.registry())
	if want := []string{"1|14|1|10|1", "1|14|1|14|0", "1|13|3|0|1"}; !reflect.DeepEqual(registry, want) {
		t.Errorf("the registry's log columns (era|head|core era|applied|stood) with rows 11-14 unsent, sent, "+
			"then era 1 closed =\n%q\nwant\n%q: era 1 and the row Core applied there while Core holds it open, "+
			"its stood count 0 once Core holds every row", registry, want)
	}
	s.page(1, 15, 16, nil)
	if got, closes, applied := s.held(), s.closes(), s.applied(); got != "1:14" || closes != "1|12" || applied != "3|0" {
		t.Errorf("after the close: held %q, closed %q, applied %s; want 1:14, 1|12 and 3|0", got, closes, applied)
	}
}

// TestLogHeartbeat_HistoryErasAreNoEvidenceAndNoEra: a station adopted at era
// 1 with rows 1-10 applied (a start at 1, row 5 set aside, so Core holds no
// readable live row there) holds readings-history rows 1-12 and draws-history
// rows 1-3, so a history reading stands at 5 and above the head. A heartbeat
// in era 1 naming starts at 1 and 5, and one naming a start at 11, close
// nothing: Core judges the file by its live era alone, where 5 is no evidence.
// Heartbeats naming either history era are answered with the live era and its
// applied row: no era adopted, closed or re-keyed, the applied row unmoved.
func TestLogHeartbeat_HistoryErasAreNoEvidenceAndNoEra(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	s := newLogStation(t, db, "stn-history")
	s.beat(`{"log":{"era":1,"head":10,"starts":[{"id":1,"mark":"m-a"}]}}`)
	s.page(1, 1, 10, map[int64]string{1: "m-a"}, 5)
	s.page(protocol.LogEraReadingsHistory, 1, 12, nil)
	s.page(protocol.LogEraDrawsHistory, 1, 3, nil)
	if got := s.held(); got != "-2:3 -1:12 1:9" {
		t.Fatalf("the rows held = %q, want -2:3 -1:12 1:9", got)
	}
	const live = `{"capability":"station-log/1","era":1,"applied":10}`
	for _, body := range []string{
		`{"log":{"era":1,"head":10,"starts":[{"id":1,"mark":"m-a"},{"id":5,"mark":"m-c"}]}}`,
		`{"log":{"era":1,"head":12,"starts":[{"id":1,"mark":"m-a"},{"id":11,"mark":"m-b"}]}}`,
		fmt.Sprintf(`{"log":{"era":%d,"head":12,"starts":[{"id":1,"mark":"m-x"}]}}`, protocol.LogEraReadingsHistory),
		fmt.Sprintf(`{"log":{"era":%d,"head":3,"starts":[]}}`, protocol.LogEraDrawsHistory),
	} {
		if got := s.beat(body); got != live {
			t.Errorf("heartbeat %s: answer %s, want %s", body, got, live)
		}
	}
	if got, closes, applied := s.held(), s.closes(), s.applied(); got != "-2:3 -1:12 1:9" || closes != "" || applied != "1|10" {
		t.Errorf("after the heartbeats: rows held %q, closed eras %q, applied %s; want -2:3 -1:12 1:9, none, 1|10",
			got, closes, applied)
	}
}

// TestLogHeartbeat_RowsNotArrivingCountsTheAcksTheOldestRowStood: the stood
// count is 1, 2, 3 over three acks at which rows 1-5 stood unapplied, back
// to 1 when Core applied to row 3 (the oldest unapplied row moved), 0 when
// Core holds every row, 1 when the head moves past it again, and 0 on the
// old stream.
func TestLogHeartbeat_RowsNotArrivingCountsTheAcksTheOldestRowStood(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	s := newLogStation(t, db, "stn-stood")
	beat := `{"log":{"era":1,"head":5,"starts":[{"id":1,"mark":"m-a"}]}}`
	var got []string
	for range 3 {
		s.beat(beat)
		got = append(got, s.registry())
	}
	s.page(1, 1, 3, map[int64]string{1: "m-a"})
	s.beat(beat)
	got = append(got, s.registry())
	s.page(1, 4, 5, nil)
	s.beat(beat)
	got = append(got, s.registry())
	s.beat(`{"log":{"era":1,"head":6,"starts":[{"id":1,"mark":"m-a"}]}}`)
	got = append(got, s.registry())
	s.beat(`{}`)
	got = append(got, s.registry())
	want := []string{"1|5|1|0|1", "1|5|1|0|2", "1|5|1|0|3", "1|5|1|3|1", "1|5|1|5|0", "1|6|1|5|1", "-|-|-|-|0"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the registry's log columns over the acks =\n%q\nwant\n%q", got, want)
	}
}

// ticksEnv is an envelope from station, an Edge.
func ticksEnv(station string) *protocol.Envelope {
	return &protocol.Envelope{Src: protocol.Address{Role: protocol.RoleEdge, Station: station}}
}

// tickEmit is one call of the cell-tick emitter (the SSE cell-heartbeat feed).
type tickEmit struct {
	station    string
	processID  int64
	styleID    int64
	recordedAt time.Time
}

// TestHandleLogPage_AStoredTickPulsesTheCells: a reading Core stores from a
// log page that counts and is a tick (stationlog.CountsSQL,
// helpers.StationLogTickSQL) pulses the cells pages once
// (SetCellTickEmitter): era 1's point read that moved a count, and a
// readings-history row from before the log start; not a counter's read, a
// read that moved nothing or one under no style, a history row from the log
// start on, a page the fault failed, or a page or history row sent again.
func TestHandleLogPage_AStoredTickPulsesTheCells(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	s := newLogStation(t, db, "stn-pulse")
	var emits []tickEmit
	s.svc.SetCellTickEmitter(func(station string, processID, styleID int64, recordedAt time.Time) {
		emits = append(emits, tickEmit{station, processID, styleID, recordedAt.UTC()})
	})
	t0 := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return t0.Add(d).Format(protocol.LogTimeLayout) }
	send := func(era, first int64, rows ...string) {
		p := protocol.LogPage{Era: era, First: first}
		for i, r := range rows {
			p.Rows = append(p.Rows, json.RawMessage(fmt.Sprintf(`{"id":%d,%s}`, first+int64(i), r)))
		}
		s.svc.HandleLogPage(ticksEnv(s.uid), &p)
	}
	reading := func(d time.Duration, shape string) string {
		return `"kind":"reading","body":{"process":4,"style":9,"value":20,"delta":2,"at":"` + at(d) + `"` + shape + `}`
	}
	s.beat(`{"log":{"era":1,"head":5,"starts":[{"id":1,"mark":"m-a"}]}}`)
	page := []string{`"kind":"start","body":{"mark":"m-a","at":"` + at(0) + `"}`,
		reading(time.Second, `,"point":7`), reading(2*time.Second, `,"counter":3`),
		reading(3*time.Second, `,"point":7,"delta":0`), reading(4*time.Second, `,"point":7,"style":0`)}
	send(1, 1, page...)
	send(1, 1, page...)
	s.svc.SetLogPageFault(func(string, int64, int64) error { return errors.New("the database went away") })
	send(1, 6, reading(5*time.Second, `,"point":7`))
	s.svc.SetLogPageFault(nil)
	send(1, 6, reading(6*time.Second, `,"point":7`))
	for range 2 {
		send(protocol.LogEraReadingsHistory, 101, reading(-5*time.Second, ""), reading(2*time.Second, ""))
	}
	want := []tickEmit{{s.uid, 4, 9, t0.Add(time.Second)}, {s.uid, 4, 9, t0.Add(6 * time.Second)},
		{s.uid, 4, 9, t0.Add(-5 * time.Second)}}
	if !reflect.DeepEqual(emits, want) {
		t.Errorf("the cells were pulsed %+v, want %+v: each stored tick that counts once", emits, want)
	}
}

// TestLogHeartbeat_ABootBeatWithNoLogLeavesTheStationOnTheLog: a station is on
// the old stream only while Core has never held a live era for it (D15). An
// Edge Core holds era 1 for sends a heartbeat with no log while it boots
// (edge_registry.log_era goes NULL): the station stays on the log
// (stationlog.HeldEras).
func TestLogHeartbeat_ABootBeatWithNoLogLeavesTheStationOnTheLog(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "BOOTBEAT")
	s := newLogStation(t, r.db, r.station)
	t0 := r.at.Add(-time.Hour)
	at := func(d time.Duration) string { return t0.Add(d).Format(protocol.LogTimeLayout) }
	s.beat(`{"log":{"era":1,"head":2,"starts":[{"id":1,"mark":"m-a"}]}}`)
	p := protocol.LogPage{Era: 1, First: 1, Rows: []json.RawMessage{
		json.RawMessage(`{"id":1,"kind":"start","body":{"mark":"m-a","at":"` + at(0) + `"}}`),
		json.RawMessage(`{"id":2,"kind":"reading","body":{"process":4,"point":7,"style":9,"value":10,"delta":1,"at":"` +
			at(time.Minute) + `"}}`)}}
	s.svc.HandleLogPage(ticksEnv(s.uid), &p)
	if got := s.beat(`{}`); got != "null" || !strings.HasPrefix(s.registry(), "-|") {
		t.Fatalf("the boot beat: answer %s, registry %s; want none and no log era (an input this pin needs)", got, s.registry())
	}
	held, err := stationlog.HeldEras(r.db.DB)
	testutil.MustNoErr(t, err, "the stations on the log")
	if _, on := held[r.station]; !on {
		t.Error("the boot beat put the station back on the old stream; Core held era 1 for it")
	}
}

// countMonitor is a ThresholdMonitor that records each count it is told of,
// "payload:parts"; the page apply calls nothing else of it.
type countMonitor struct {
	ThresholdMonitor
	told []string
}

func (m *countMonitor) OnBinUOPDelta(payloadCode string, delta int) {
	m.told = append(m.told, fmt.Sprintf("%s:%+d", payloadCode, delta))
}

// countedSeat makes a consume seat with a cart of 40 PART-A that arrived there on
// station's log, and returns the cart with the body of a draw of one part of it.
func countedSeat(t *testing.T, db *store.DB, binType int64, station, seat string) (cart int64, draw []byte) {
	t.Helper()
	var nodeID, stamp int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name) VALUES ($1) RETURNING id`, seat).Scan(&nodeID), "the node")
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bins (bin_type_id, payload_code, uop_remaining) VALUES ($1, 'PART-A', 40)
		RETURNING id`, binType).Scan(&cart), "its cart")
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
		VALUES (5000 + $1, $1, 'arrival', $2, $3, 1, 0) RETURNING seq`, cart, nodeID, station).Scan(&stamp), "its arrival")
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: 1, CartPresent: true, CartPart: "PART-A", CartPartRecorded: true, Count: 10}
	draw, err := json.Marshal(map[string]any{"seat": 11, "node": seat, "rule": protocol.CountRuleVersion,
		"in": in, "out": protocol.Stroke(in), "cart": cart, "told": stamp})
	testutil.MustNoErr(t, err, "a draw")
	return cart, draw
}

// TestHandleLogPage_ACountedDrawFiresTheThresholdAndTheBinCountOnce: a page
// of a born station whose cutover row carries 5 onto cart B, then a reading
// that is a tick and two draws on cart A, tells the threshold monitor and the
// bins pages once per change to a count (B's 5, then A's two strokes) and
// pulses the cells once for the tick, after the commit. The page again fires
// nothing.
func TestHandleLogPage_ACountedDrawFiresTheThresholdAndTheBinCountOnce(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	bt := testdb.SetupStandardData(t, db).BinType.ID
	a, draw := countedSeat(t, db, bt, "stn-counted", "COUNTED-SEAT")
	var b int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bins (bin_type_id, payload_code, uop_remaining) VALUES ($1, 'PART-B', 10)
		RETURNING id`, bt).Scan(&b), "cart B")
	at := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC).Format(protocol.LogTimeLayout)
	page := protocol.LogPage{Era: 1, First: 1, Rows: []json.RawMessage{
		json.RawMessage(`{"id":1,"kind":"start","body":{"mark":"m-c","at":"` + at + `"}}`),
		json.RawMessage(fmt.Sprintf(`{"id":2,"kind":"cutover","body":{"carried":[{"bin":%d,"epoch":1,"seq":3,"net":5}]}}`, b)),
		json.RawMessage(`{"id":3,"kind":"reading","body":{"process":4,"style":9,"point":7,"value":20,"delta":2,"at":"` + at + `"}}`),
		json.RawMessage(fmt.Sprintf(`{"id":4,"kind":"draw","body":%s}`, draw)),
		json.RawMessage(fmt.Sprintf(`{"id":5,"kind":"draw","body":%s}`, draw))}}
	var bins []string
	cells := 0
	s := newLogStation(t, db, "stn-counted")
	m := &countMonitor{}
	s.svc.SetThresholdMonitor(m)
	s.svc.SetBinCountEmitter(func(id int64) { bins = append(bins, fmt.Sprint(id)) })
	s.svc.SetCellTickEmitter(func(string, int64, int64, time.Time) { cells++ })
	s.beat(`{"log":{"era":1,"head":5,"starts":[{"id":1,"mark":"m-c"}]}}`)
	p := page
	s.svc.HandleLogPage(ticksEnv(s.uid), &p)
	s.svc.HandleLogPage(ticksEnv(s.uid), &p)
	if want := []string{"PART-B:+5", "PART-A:-1", "PART-A:-1"}; !reflect.DeepEqual(m.told, want) {
		t.Errorf("the threshold monitor was told %q, want %q", m.told, want)
	}
	if want := []string{fmt.Sprint(b), fmt.Sprint(a), fmt.Sprint(a)}; !reflect.DeepEqual(bins, want) {
		t.Errorf("the bins pages were told %q, want %q", bins, want)
	}
	if cells != 1 {
		t.Errorf("the cells were pulsed %d times, want once", cells)
	}
}

// TestHandleLogPage_AClearedCartPushesTheBinsFeed: a capture counted from a
// born station's log takes its cart, at 4 at the seat, to 0 and clears it
// (stationlog.Counted.Cleared), which starts the cart's next generation. The
// Edge watching the seat is pushed its snapshot once after the commit, through
// the hook NewCoreDataService gives its manifest service (BinsChanged). The
// push delay is an hour, so the one push is the one the flush runs.
func TestHandleLogPage_AClearedCartPushesTheBinsFeed(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	bt := testdb.SetupStandardData(t, db).BinType.ID
	const station, seat, stamp = "stn-cleared", "CLEARED-SEAT", int64(700)
	var nodeID, cart int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name) VALUES ($1) RETURNING id`, seat).Scan(&nodeID), "the seat")
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bins (bin_type_id, label, node_id, payload_code, uop_remaining,
		manifest_confirmed) VALUES ($1, 'BIN-CLEARED', $2, 'PART-A', 4, true) RETURNING id`, bt, nodeID).Scan(&cart), "the cart")
	_, err := db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 0)`, station)
	testutil.MustNoErr(t, err, "the station at era 1")
	_, err = db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
		VALUES ($1, $2, 'arrival', $3, $4, 1, 0)`, stamp, cart, nodeID, station)
	testutil.MustNoErr(t, err, "the cart's landing")
	resp := &syncSends{sends: map[string]int{}}
	svc := NewCoreDataService(db, resp, service.EpochAnnounce{})
	svc.bins.delay = time.Hour
	svc.HandleBinWatch(ticksEnv(station), binsWatchList(t, seat))
	if n := resp.count(station); n != 1 {
		t.Fatalf("on the list: %d snapshots sent, want 1", n)
	}
	capture, err := json.Marshal(map[string]any{"seat": 11, "part": "PART-A", "parts": 4,
		"after": map[string]any{"cart": cart, "told": stamp}})
	testutil.MustNoErr(t, err, "the capture")
	svc.HandleLogPage(ticksEnv(station), &protocol.LogPage{Era: 1, First: 1, Rows: []json.RawMessage{
		json.RawMessage(fmt.Sprintf(`{"id":1,"kind":"capture","body":%s}`, capture))}})
	var payload string
	var count int
	testutil.MustNoErr(t, db.QueryRow(`SELECT COALESCE(payload_code, ''), uop_remaining FROM bins WHERE id = $1`, cart).
		Scan(&payload, &count), "the cart after the page")
	if payload != "" || count != 0 {
		t.Fatalf("the capture left the cart at %d of %q, want it cleared (an input this pin needs)", count, payload)
	}
	if n := svc.FlushPushes(); n != 1 || resp.count(station) != 2 {
		t.Errorf("after the page the flush ran %d pushes and the station holds %d snapshots, want 1 and 2: "+
			"the cleared cart's push", n, resp.count(station))
	}
}

// TestHandleLogPage_APersonsCountIsDeclaredAtItsRowAndFiresOnce: a page of a
// station born on the log carrying a stroke on cart A (40), the Edge's count
// row of A at 30 by the operator (the Material page's typed count) and a
// stroke, declares A once, at the count's row, and writes it at 29; the
// threshold monitor and the bins pages are told of each change once: the two
// strokes, counted first, then the count folded from its row. The page again
// tells nothing and declares nothing new.
func TestHandleLogPage_APersonsCountIsDeclaredAtItsRowAndFiresOnce(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	bt := testdb.SetupStandardData(t, db).BinType.ID
	var nodeID int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name) VALUES ('PERSONS-SEAT') RETURNING id`).Scan(&nodeID), "the node")
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: 1, CartPresent: true, CartPart: "PART-A", CartPartRecorded: true, Count: 10}
	run := func(uid string) (cart int64, told, bins, declared []string) {
		t.Helper()
		testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bins (bin_type_id, payload_code, uop_remaining) VALUES ($1, 'PART-A', 40)
			RETURNING id`, bt).Scan(&cart), "cart A")
		_, err := db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
			VALUES ((SELECT COALESCE(max(seq), 6000) + 1 FROM bin_placements), $1, 'arrival', $2, $3, 1, 0)`, cart, nodeID, uid)
		testutil.MustNoErr(t, err, "A's arrival")
		var placed int64
		testutil.MustNoErr(t, db.QueryRow(`SELECT max(seq) FROM bin_placements WHERE bin_id = $1`, cart).Scan(&placed), "A's stamp")
		draw, err := json.Marshal(map[string]any{"seat": 11, "node": "PERSONS-SEAT", "rule": protocol.CountRuleVersion,
			"in": in, "out": protocol.Stroke(in), "cart": cart, "told": placed})
		testutil.MustNoErr(t, err, "a draw")
		at := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC).Format(protocol.LogTimeLayout)
		page := protocol.LogPage{Era: 1, First: 1, Rows: []json.RawMessage{
			json.RawMessage(`{"id":1,"kind":"start","body":{"mark":"m-p","at":"` + at + `"}}`),
			json.RawMessage(fmt.Sprintf(`{"id":2,"kind":"draw","body":%s}`, draw)),
			json.RawMessage(fmt.Sprintf(`{"id":3,"kind":"count","body":{"seat":11,"cart":%d,"gen":1,"count":30,`+
				`"reason":"material_page","by":"operator","after":{"cart":%d,"count":30}}}`, cart, cart)),
			json.RawMessage(fmt.Sprintf(`{"id":4,"kind":"draw","body":%s}`, draw))}}
		s := newLogStation(t, db, uid)
		m := &countMonitor{}
		s.svc.SetThresholdMonitor(m)
		s.svc.SetBinCountEmitter(func(id int64) { bins = append(bins, fmt.Sprint(id)) })
		s.beat(`{"log":{"era":1,"head":4,"starts":[{"id":1,"mark":"m-p"}]}}`)
		p := page
		s.svc.HandleLogPage(ticksEnv(s.uid), &p)
		s.svc.HandleLogPage(ticksEnv(s.uid), &p)
		rows, err := db.Query(`SELECT op || ' ' || count || ' at ' || anchor FROM bin_declarations WHERE bin_id = $1 ORDER BY id`, cart)
		testutil.MustNoErr(t, err, "A's declarations")
		defer rows.Close()
		for rows.Next() {
			var d string
			testutil.MustNoErr(t, rows.Scan(&d), "a declaration")
			declared = append(declared, d)
		}
		testutil.MustNoErr(t, rows.Err(), "A's declarations")
		return cart, m.told, bins, declared
	}
	a, told, bins, declared := run("stn-persons")
	var uop int
	testutil.MustNoErr(t, db.QueryRow(`SELECT uop_remaining FROM bins WHERE id = $1`, a).Scan(&uop), "A's count")
	if want := []string{"cycle_count 30 at 3"}; !reflect.DeepEqual(declared, want) || uop != 29 {
		t.Errorf("A is declared %q and counts %d, want %q and 29", declared, uop, want)
	}
	if want := []string{"PART-A:-1", "PART-A:-1", "PART-A:-9"}; !reflect.DeepEqual(told, want) {
		t.Errorf("the threshold monitor was told %q, want %q", told, want)
	}
	if want := []string{fmt.Sprint(a), fmt.Sprint(a), fmt.Sprint(a)}; !reflect.DeepEqual(bins, want) {
		t.Errorf("the bins pages were told %q, want %q", bins, want)
	}
}

// actsRun gives the station's Core a runner of acts whose doors, one for each of
// kinds, close each act they are handed, and returns the acts run, in order.
func (s *logStation) actsRun(kinds ...string) (*acts.Runner, func() []string) {
	s.t.Helper()
	var (
		mu  sync.Mutex
		ran []string
	)
	r := acts.NewRunner(s.db, NewCoreHandler(s.db, nil, "core", "shingo.dispatch", nil).ReplyAct, nil)
	s.t.Cleanup(r.Stop)
	doors := map[string]acts.Door{}
	for _, k := range kinds {
		doors[k] = func(a acts.Act, close acts.Close) asks.Result {
			mu.Lock()
			ran = append(ran, a.Act)
			mu.Unlock()
			tx, err := s.db.Begin()
			if err != nil {
				return asks.CouldNot("begin", err)
			}
			defer tx.Rollback()
			if err := close(tx, acts.Outcome{}); err != nil {
				return asks.CouldNot("close the act", err)
			}
			if err := tx.Commit(); err != nil {
				return asks.CouldNot("commit", err)
			}
			return asks.Result{Status: protocol.AnswerOK}
		}
	}
	r.Register(doors)
	return r, func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(ran) }
}

// actPage is a page of era from row first: a press nobody can read, then act, a
// LOAD, at first+1, with the page's list of it.
func actPage(t *testing.T, era, first int64, act string) *protocol.LogPage {
	t.Helper()
	var p protocol.LogPage
	testutil.MustNoErr(t, json.Unmarshal([]byte(fmt.Sprintf(`{"era":%[1]d,"first":%[2]d,"rows":[{"id":%[2]d,"kind":"act","body":{"act":5}},
		{"id":%[3]d,"kind":"act","body":{"act":"%[4]s","kind":"bin.load","node":"N-1","seat":11,"ask":{}}}],
		"acts":{"era":%[1]d,"row":%[3]d,"acts":[{"act":"%[4]s","kind":"bin.load","era":%[1]d,"row":%[3]d}]}}`,
		era, first, first+1, act)), &p), "the page")
	return &p
}

// answered waits for n answers on Core's outbox for the station's acts.
func (s *logStation) answered(n int) {
	s.t.Helper()
	testutil.Eventually(s.t, 10*time.Second, func() bool {
		var got int
		testutil.MustNoErr(s.t, s.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE dst_station = $1`, s.uid).Scan(&got), "count answers")
		return got >= n
	})
}

// TestActs_APagesListIsTakenOnceItsRowsAreIn: a page brings a press beside one
// nobody can read, and the list of it. The press is run, once, and answered. The
// page again, two minutes on, runs nothing and sends nothing, and a heartbeat
// that still names the press has it answered again; where Core stopped after the
// page's commit and before its list, the page again is what runs it. A page that
// fails, and one Core refuses, are no list.
func TestActs_APagesListIsTakenOnceItsRowsAreIn(t *testing.T) {
	t.Parallel()
	s := newLogStation(t, testdb.Open(t), "stn-acts")
	runner, ran := s.actsRun(protocol.AskBinLoad)
	handle := func(p *protocol.LogPage) { s.svc.HandleLogPage(ticksEnv(s.uid), p) }
	s.beat(`{"log":{"era":1,"head":2}}`)
	handle(actPage(t, 1, 1, "a-1"))
	s.svc.SetActs(runner)
	if got := ran(); len(got) != 0 {
		t.Fatalf("with no runner Core ran %q", got)
	}
	handle(actPage(t, 1, 1, "a-1"))
	s.answered(1)
	handle(actPage(t, 1, 3, "a-2"))
	s.answered(2)
	_, err := s.db.Exec(`UPDATE station_acts SET closed_at = closed_at - interval '2 minutes'`)
	testutil.MustNoErr(t, err, "two minutes on")
	handle(actPage(t, 1, 3, "a-2"))
	<-runner.Idle()
	var sent int
	testutil.MustNoErr(t, s.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE dst_station = $1`, s.uid).Scan(&sent), "count answers")
	if sent != 2 {
		t.Errorf("a page names a press closed two minutes ago: Core has sent %d answers, want the 2 it had", sent)
	}
	s.beat(`{"log":{"era":1,"head":4,"acts":{"era":1,"row":4,"acts":[{"act":"a-2","kind":"bin.load","era":1,"row":4}]}}}`)
	s.answered(sent + 1)

	s.svc.SetLogPageFault(func(string, int64, int64) error { return errors.New("the database went away") })
	handle(actPage(t, 1, 5, "a-3"))
	s.svc.SetLogPageFault(nil)
	handle(actPage(t, 1, 9, "a-4"))
	var known string
	testutil.MustNoErr(t, s.db.QueryRow(`SELECT string_agg(act, ' ' ORDER BY act) FROM station_acts`).Scan(&known), "the acts")
	if want := []string{"a-1", "a-2"}; !slices.Equal(ran(), want) || known != "a-1 a-2" {
		t.Errorf("Core ran %q and holds acts %q, want %q for both", ran(), known, want)
	}
}

// TestActs_AHeartbeatNamesTheKindsAndTakesTheList: the ack names the kinds of
// act Core takes, and none while it has no runner. A list on a heartbeat whose
// log Core answers has the press run whose page's list was lost.
func TestActs_AHeartbeatNamesTheKindsAndTakesTheList(t *testing.T) {
	t.Parallel()
	s := newLogStation(t, testdb.Open(t), "stn-acts")
	named := func() []string {
		return s.resp.replies[len(s.resp.replies)-1].payload.(*protocol.EdgeHeartbeatAck).Acts
	}
	const list = `{"log":{"era":1,"head":2,"acts":{"era":1,"row":2,"acts":[{"act":"a-1","kind":"bin.load","era":1,"row":2}]}}}`
	s.beat(`{"log":{"era":1,"head":2}}`)
	s.svc.HandleLogPage(ticksEnv(s.uid), actPage(t, 1, 1, "a-1"))
	s.beat(list)
	if got := named(); got != nil {
		t.Errorf("with no runner the ack names %q, want none", got)
	}
	kinds := []string{protocol.AskBinClear, protocol.AskBinCount, protocol.AskBinLoad, protocol.AskBinPush}
	runner, ran := s.actsRun(kinds...)
	s.svc.SetActs(runner)
	s.beat(list)
	if got := named(); !slices.Equal(got, kinds) {
		t.Errorf("the ack names %q, want %q", got, kinds)
	}
	s.answered(1)
	if got := ran(); !slices.Equal(got, []string{"a-1"}) {
		t.Errorf("Core ran %q, want a-1 once", got)
	}
}

// TestActs_ADoorThatHangsHoldsNoCount: the door of one station's press takes its
// station's applied row, as a door that declares a count does, and hangs with its
// transaction open. Another station's draw is counted at once. Its own station's
// pages fail for no longer than the session's idle limit and one wait for a lock:
// the draw is counted then, and the next ack says how far Core has the log. The
// door finds its transaction gone, and its try is given back.
// cost: 13 s of the real limits: a door that hangs is ended by Postgres alone.
func TestActs_ADoorThatHangsHoldsNoCount(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	bt := testdb.SetupStandardData(t, db).BinType.ID
	a, b := newLogStation(t, db, "stn-hangs"), newLogStation(t, db, "stn-other")
	runner := acts.NewRunner(db, NewCoreHandler(db, nil, "core", "shingo.dispatch", nil).ReplyAct, nil)
	in, out := make(chan struct{}), make(chan struct{})
	runner.Register(map[string]acts.Door{protocol.AskBinLoad: func(act acts.Act, done acts.Close) asks.Result {
		tx, err := db.Begin()
		if err != nil {
			return asks.CouldNot("begin", err)
		}
		defer tx.Rollback()
		if _, err := tx.Exec(`SELECT 1 FROM station_log_applied WHERE station_uid = $1 FOR SHARE`, act.Station); err != nil {
			return asks.CouldNot("lock the station", err)
		}
		close(in)
		<-out
		return asks.CouldNot("close the act", done(tx, acts.Outcome{}))
	}})
	t.Cleanup(runner.Stop)
	for _, s := range []*logStation{a, b} {
		s.svc.SetActs(runner)
		s.beat(`{"log":{"era":1,"head":1}}`)
	}
	draws := func(s *logStation, seat string, first int64) (counted func() bool) {
		cart, draw := countedSeat(t, db, bt, s.uid, seat)
		return func() bool {
			s.svc.HandleLogPage(ticksEnv(s.uid), &protocol.LogPage{Era: 1, First: first, Rows: []json.RawMessage{
				json.RawMessage(fmt.Sprintf(`{"id":%d,"kind":"cutover","body":{}}`, first)),
				json.RawMessage(fmt.Sprintf(`{"id":%d,"kind":"draw","body":%s}`, first+1, draw))}})
			var left int
			testutil.MustNoErr(t, db.QueryRow(`SELECT uop_remaining FROM bins WHERE id = $1`, cart).Scan(&left), "the cart")
			return left == 39
		}
	}
	its, other := draws(a, "HANG-SEAT", 3), draws(b, "OTHER-SEAT", 1)
	a.svc.HandleLogPage(ticksEnv(a.uid), actPage(t, 1, 1, "a-1"))
	<-in
	began := time.Now()
	if !other() || time.Since(began) > 2*time.Second {
		t.Errorf("another station's draw is not counted at once: %s", time.Since(began))
	}
	const limits = 13 * time.Second // the idle limit, and one wait for a lock
	for !its() && time.Since(began) < 2*limits {
	}
	if took := time.Since(began); took > limits+5*time.Second {
		t.Errorf("its own station's draw is counted %s after its door hung, want within %s", took, limits)
	}
	if ack := a.beat(`{"log":{"era":1,"head":4}}`); !strings.Contains(ack, `"applied":4`) {
		t.Errorf("the next ack answers the log with %s, want it applied to row 4", ack)
	}
	close(out)
	<-runner.Idle()
	var act string
	testutil.MustNoErr(t, db.QueryRow(`SELECT COALESCE(status::text, 'open') || ', given back ' || given_back FROM station_acts WHERE act = 'a-1'`).Scan(&act), "the act")
	if act != "open, given back 1" {
		t.Errorf("the press whose door hung is %s, want it open and its try given back", act)
	}
}
