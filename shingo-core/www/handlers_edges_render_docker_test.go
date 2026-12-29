//go:build docker

package www

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/messaging"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/stationlog"
)

// TestEdgesPage_RowsLineUpWithHostAndSchema renders /edges through the real
// handler and pins the table's shape (a header/cell count per row), the Host
// column, and the station schema column: each station's hostname and its
// reported schema version (vN, or "unknown" when no register carried one).
//
// Scar: the Schema column once REPLACED the Host cell instead of joining it:
// eight headers over seven cells, every column from Host rightward under the
// wrong heading, and the station's hostname gone from the page.
func TestEdgesPage_RowsLineUpWithHostAndSchema(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)

	// One station that registered with a schema version, one that never did.
	testutil.MustNoErr(t, enrollAndRegister(db, "stn-with-schema", "edge-host-alpha", sql.NullInt64{Int64: 1, Valid: true}),
		"seed station with a schema version")
	testutil.MustNoErr(t, enrollAndRegister(db, "stn-no-schema", "edge-host-beta", sql.NullInt64{}),
		"seed station without a schema version")

	body := renderEdgesPage(t, h)

	table := regexp.MustCompile(`(?s)<table class="table" id="edges-table">.*?</table>`).FindString(body)
	if table == "" {
		t.Fatalf("no edges table on the page:\n%s", body)
	}
	heads := len(regexp.MustCompile(`<th[ >]`).FindAllString(table, -1))
	rows := regexp.MustCompile(`(?s)<tr data-uid="[^"]*".*?</tr>`).FindAllString(table, -1)
	if len(rows) != 2 {
		t.Fatalf("edge rows = %d, want 2", len(rows))
	}
	for _, row := range rows {
		if cells := len(regexp.MustCompile(`<td[ >]`).FindAllString(row, -1)); cells != heads {
			t.Errorf("row has %d cells under %d headers — columns are shifted:\n%s", cells, heads, row)
		}
	}

	for _, want := range []string{"edge-host-alpha", "edge-host-beta"} {
		if !strings.Contains(table, want) {
			t.Errorf("hostname %q is not in the table (Host column missing)", want)
		}
	}
	if !strings.Contains(table, ">Host</th>") || !strings.Contains(table, ">Schema</th>") {
		t.Errorf("table is missing its Host or Schema header:\n%s", table)
	}
	if !strings.Contains(table, ">v1</td>") {
		t.Error("the reporting station's schema version v1 is not rendered")
	}
	if !strings.Contains(table, ">unknown</span>") {
		t.Error("the station with no reported schema version does not read \"unknown\"")
	}
	coreWant := fmt.Sprintf("Core schema v%d", store.LatestMigrationVersion())
	if !strings.Contains(body, coreWant) {
		t.Errorf("Core's own schema version (%q) is not on the page", coreWant)
	}
}

// TestEdgesPage_TheLogLineShowsEraAppliedAndBehind: the Log era, Applied and
// Behind cells of five stations, as their last heartbeat left the registry: on
// the old stream (no log: said so, the other two empty, never 0), shipping 3
// rows behind, caught up (a measured 0), still writing in an era Core closed
// (Core's era with the station's beneath it, Behind no data), and a log Core
// could not answer (no data in all three).
func TestEdgesPage_TheLogLineShowsEraAppliedAndBehind(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	logs := map[string]string{
		"stn-log-old":     "",
		"stn-log-behind":  "log_era = 1, log_head = 12, log_core_era = 1, log_applied = 9",
		"stn-log-caught":  "log_era = 1, log_head = 9, log_core_era = 1, log_applied = 9",
		"stn-log-closed":  "log_era = 1, log_head = 75, log_core_era = 2, log_applied = 0",
		"stn-log-unknown": "log_era = 1, log_head = 4",
	}
	for uid, set := range logs {
		testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{}), "seed "+uid)
		if set != "" {
			_, err := db.DB.Exec(`UPDATE edge_registry SET `+set+` WHERE station_uid = $1`, uid)
			testutil.MustNoErr(t, err, "the log of "+uid)
		}
	}
	body := renderEdgesPage(t, h)
	want := map[string][]string{
		"stn-log-old":     {"old stream", "", ""},
		"stn-log-behind":  {"1", "9", "3"},
		"stn-log-caught":  {"1", "9", "0"},
		"stn-log-closed":  {"2 station in era 1", "0", "—"},
		"stn-log-unknown": {"—", "—", "—"},
	}
	for uid, w := range want {
		if got := edgesLogCells(t, body, uid); !reflect.DeepEqual(got, w) {
			t.Errorf("%s's Log era, Applied and Behind = %q, want %q", uid, got, w)
		}
	}
	for _, th := range []string{">Log era</th>", ">Applied</th>", ">Behind</th>"} {
		if !strings.Contains(body, th) {
			t.Errorf("the table has no %s header", th)
		}
	}
}

// TestEdgesPage_AStationInAnEraCoreHoldsOpenShowsItsRowsArriving: a station
// whose Edge writes in era 1 below Core's era 2, which Core holds open at row
// 10 (case 3), through the real heartbeat and page handlers. Its Log era,
// Applied and Behind read era 1, the row Core applied there and the rows
// behind: 1, 10, 4 with rows 11-14 unsent, then 1, 14, 0 once they apply.
// Once its file goes back in era 1, Core closes era 1 and names era 3: the
// station then reads as writing in an era Core closed, as it is, and the
// close is named under its era (TestEdgesPage_TheLogLineNamesEachEraClose).
func TestEdgesPage_AStationInAnEraCoreHoldsOpenShowsItsRowsArriving(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	const uid = "stn-log-held"
	testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{}), "seed "+uid)
	d := newEdgesLogDriver(t, db, uid)
	d.beat(`{"log":{"era":1,"head":10,"starts":[{"id":1,"mark":"m-a"}]}}`)
	d.page(1, 1, 10)
	_, err := db.DB.Exec(`UPDATE station_log_applied SET era = 2, applied_id = 0 WHERE station_uid = $1`, uid)
	testutil.MustNoErr(t, err, "a Core in an era above the Edge's")

	const head14 = `{"log":{"era":1,"head":14,"starts":[{"id":1,"mark":"m-a"}]}}`
	var got [][]string
	d.beat(head14)
	got = append(got, edgesLogCells(t, renderEdgesPage(t, h), uid))
	d.page(1, 11, 14)
	d.beat(head14)
	got = append(got, edgesLogCells(t, renderEdgesPage(t, h), uid))
	d.beat(`{"log":{"era":1,"head":13,"starts":[{"id":1,"mark":"m-a"},{"id":12,"mark":"m-b"}]}}`)
	got = append(got, edgesLogCells(t, renderEdgesPage(t, h), uid))
	var closedAt time.Time
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT closed_at FROM station_log_eras WHERE station_uid = $1 AND era = 1`,
		uid).Scan(&closedAt), "era 1's close")
	closed := "3 station in era 1 era 1 closed before row 12, " + closedAt.In(plantLocation).Format("Jan 02 15:04")
	want := [][]string{{"1", "10", "4"}, {"1", "14", "0"}, {closed, "0", "—"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the station's Log era, Applied and Behind, rows 11-14 unsent, sent, then the file gone back =\n%q\nwant\n%q",
			got, want)
	}
}

// TestEdgesPage_BehindNamesAnOlderEraCoreHoldsOpen: a station whose Core was
// restored to era 1 at row 30 while its Edge writes in era 2 (case 2), through
// the real heartbeat and page handlers. Core takes era 2 at row 0 and holds
// era 1 open at row 30; the heartbeat names era 2's head alone, so Core cannot
// count era 1's rows still to come. Behind reads era 2's rows behind and names
// era 1 beneath them with no count, never a bare count: with era 2's rows 1-7
// unsent, sent, and once era 1's rows 31-40 apply too (Core cannot tell that
// era 1 is done).
func TestEdgesPage_BehindNamesAnOlderEraCoreHoldsOpen(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	const uid = "stn-log-restored"
	testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{}), "seed "+uid)
	_, err := db.DB.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 30)`, uid)
	testutil.MustNoErr(t, err, "a Core restored to era 1 at row 30")
	d := newEdgesLogDriver(t, db, uid)
	const head7 = `{"log":{"era":2,"head":7,"starts":[{"id":1,"mark":"m-a"}]}}`
	var got [][]string
	d.beat(head7)
	got = append(got, edgesLogCells(t, renderEdgesPage(t, h), uid))
	d.page(2, 1, 7)
	d.beat(head7)
	got = append(got, edgesLogCells(t, renderEdgesPage(t, h), uid))
	d.page(1, 31, 40)
	d.beat(head7)
	got = append(got, edgesLogCells(t, renderEdgesPage(t, h), uid))
	const older = " + era 1"
	want := [][]string{{"2", "0", "7" + older}, {"2", "7", "0" + older}, {"2", "7", "0" + older}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the station's Log era, Applied and Behind, era 2's rows unsent, sent, then era 1's sent too =\n%q\nwant\n%q",
			got, want)
	}
}

// TestEdgesPage_ABeatWithNoLogIsTheOldStreamOnlyBeforeALiveEra: two stations'
// heartbeats with no log, through the real heartbeat handler. One Core holds
// era 1 for (its Edge named its log and sent rows 1-3), whose next heartbeat
// names none, as a log Edge's does while it starts: its Log era says the log
// was not in its last heartbeat and Applied and Behind show no data, where it
// read "old stream". One whose Edge never named a log is on the old stream
// (helpers.OldStreamSQL). The booting station's next beat with its log reads
// the log line again.
func TestEdgesPage_ABeatWithNoLogIsTheOldStreamOnlyBeforeALiveEra(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	const booting, old = "stn-log-booting", "stn-log-old"
	for _, uid := range []string{booting, old} {
		testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{}), "seed "+uid)
	}
	b, o := newEdgesLogDriver(t, db, booting), newEdgesLogDriver(t, db, old)
	const head3 = `{"log":{"era":1,"head":3,"starts":[{"id":1,"mark":"m-a"}]}}`
	b.beat(head3)
	b.page(1, 1, 3)
	b.beat(`{}`)
	o.beat(`{}`)
	body := renderEdgesPage(t, h)
	got := [][]string{edgesLogCells(t, body, booting), edgesLogCells(t, body, old)}
	b.beat(head3)
	got = append(got, edgesLogCells(t, renderEdgesPage(t, h), booting))
	want := [][]string{{"not in last heartbeat", "—", "—"}, {"old stream", "", ""}, {"1", "3", "0"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Log era, Applied and Behind of the booting station's log-less beat, the old Edge's, "+
			"then the booting station's beat with its log =\n%q\nwant\n%q", got, want)
	}
}

// edgesLogDriver sends one station's heartbeats and log pages through Core's
// real heartbeat and page handlers.
type edgesLogDriver struct {
	t   *testing.T
	svc *messaging.CoreDataService
	env *protocol.Envelope
}

func newEdgesLogDriver(t *testing.T, db *store.DB, uid string) *edgesLogDriver {
	return &edgesLogDriver{t: t, env: &protocol.Envelope{Src: protocol.Address{Role: protocol.RoleEdge, Station: uid}},
		svc: messaging.NewCoreDataService(db, messaging.NewCoreHandler(db, nil, "core", "shingo.dispatch", nil),
			service.EpochAnnounce{})}
}

// beat sends the heartbeat body decodes to.
func (d *edgesLogDriver) beat(body string) {
	d.t.Helper()
	var hb protocol.EdgeHeartbeat
	testutil.MustNoErr(d.t, json.Unmarshal([]byte(body), &hb), "the heartbeat")
	d.svc.HandleEdgeHeartbeat(d.env, &hb)
}

// page sends rows first..last of era as one page: row 1 a start row, the
// rest readings.
func (d *edgesLogDriver) page(era, first, last int64) {
	p := protocol.LogPage{Era: era, First: first}
	for id := first; id <= last; id++ {
		row := fmt.Sprintf(`{"id":%d,"kind":"reading","body":{"delta":1}}`, id)
		if id == 1 {
			row = `{"id":1,"kind":"start","body":{"mark":"m-a"}}`
		}
		p.Rows = append(p.Rows, json.RawMessage(row))
	}
	d.svc.HandleLogPage(d.env, &p)
}

// TestEdgesPage_AFailedReadOfTheHeldErasIsSaid: with Core's read of the eras
// it holds of the stations' logs failing (station_log_applied gone from this
// test's database, which only it and the read of who hears Core take, whose
// alert follows its), the page says so first above the table, and what the
// log line then shows: a station's row still draws its log line, and one
// whose last heartbeat named no log reads that, never "old stream", which the
// read would have to tell.
func TestEdgesPage_AFailedReadOfTheHeldErasIsSaid(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	const uid, none = "stn-log-behind", "stn-log-none"
	for _, u := range []string{uid, none} {
		testutil.MustNoErr(t, enrollAndRegister(db, u, "host-"+u, sql.NullInt64{}), "seed "+u)
	}
	_, err := db.DB.Exec(`UPDATE edge_registry SET log_era = 1, log_head = 12, log_core_era = 1, log_applied = 9
		WHERE station_uid = $1`, uid)
	testutil.MustNoErr(t, err, "the log of "+uid)
	_, err = db.DB.Exec(`ALTER TABLE station_log_applied RENAME TO station_log_applied_gone`)
	testutil.MustNoErr(t, err, "the held eras' read fails")
	body := renderEdgesPage(t, h)
	alert := regexp.MustCompile(`(?s)<div class="alert alert-error mb-2">(.*?)</div>`).FindStringSubmatch(body)
	const want, then = "Could not read the log eras Core holds: ", ". Behind counts each station's own era only, " +
		"and a station whose last heartbeat named no log is not told apart from one on the old stream."
	if len(alert) < 2 || !strings.HasPrefix(alert[1], want) || !strings.HasSuffix(alert[1], then) {
		t.Errorf("the page's alert = %q, want %q, the error, then %q", alert, want, then)
	}
	got := [][]string{edgesLogCells(t, body, uid), edgesLogCells(t, body, none)}
	if want := [][]string{{"1", "9", "3"}, {"not in last heartbeat", "—", "—"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("Log era, Applied and Behind of %s and %s = %q, want %q", uid, none, got, want)
	}
}

// edgesLogCells is the Log era, Applied and Behind cells of uid's row on the
// rendered Edges page, as their text reads.
func edgesLogCells(t *testing.T, body, uid string) []string {
	t.Helper()
	tags, space := regexp.MustCompile(`(?s)<[^>]*>`), regexp.MustCompile(`\s+`)
	row := regexp.MustCompile(`(?s)<tr data-uid="` + uid + `".*?</tr>`).FindString(body)
	var cells []string
	for _, m := range regexp.MustCompile(`(?s)<td[^>]*>(.*?)</td>`).FindAllStringSubmatch(row, -1) {
		cells = append(cells, strings.TrimSpace(space.ReplaceAllString(tags.ReplaceAllString(m[1], " "), " ")))
	}
	if len(cells) < 11 {
		t.Fatalf("the row of %s has %d cells, want 13:\n%s", uid, len(cells), row)
	}
	return cells[8:11]
}

// TestEdgesPage_TheLogLineCountsTheEdgesWordAndTheRule: under a station's
// Applied row, the draws Core placed on the station's word (row 1) and those
// where the count rule run again at Core disagreed, each said only when there
// is one: a station with two of the first and one of the second, one with a
// disagreement only, and one with neither, whose cell is its applied row
// alone. A row of an era Core closed, at or above where it closed, is counted
// as Core counted it; a first count since the close (marked) is not.
func TestEdgesPage_TheLogLineCountsTheEdgesWordAndTheRule(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	verdicts := map[string][]string{
		"stn-word-both":  {"1, 1, 1, NULL", "1, 2, 1, NULL", "1, 3, 5, false", "1, 4, 3, true"},
		"stn-word-rule":  {"1, 1, 8, false", "1, 2, 2, NULL"},
		"stn-word-none":  {"1, 1, 3, NULL"},
		"stn-word-close": {"1, 1, 1, NULL", "1, 5, 1, NULL", "1, 6, 5, false", "2, 1, 9, false"},
	}
	for uid, vs := range verdicts {
		testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{}), "seed "+uid)
		_, err := db.DB.Exec(`UPDATE edge_registry SET log_era = 1, log_head = 9, log_core_era = 1, log_applied = 9
			WHERE station_uid = $1`, uid)
		testutil.MustNoErr(t, err, "the log of "+uid)
		for _, v := range vs {
			_, err := db.DB.Exec(`INSERT INTO station_log_verdicts (station_uid, era, id, m6_row, rule_agrees, kind, verdict)
				VALUES ($1, `+v+`, 'draw', 'stands')`, uid)
			testutil.MustNoErr(t, err, "a verdict of "+uid)
		}
	}
	_, err := db.DB.Exec(`INSERT INTO station_log_eras (station_uid, era, closed_before) VALUES ('stn-word-close', 1, 5)`)
	testutil.MustNoErr(t, err, "close stn-word-close's era 1 before row 5")
	_, err = db.DB.Exec(`INSERT INTO station_log_first_since_close (station_uid, era, id) VALUES ('stn-word-close', 2, 1)`)
	testutil.MustNoErr(t, err, "mark stn-word-close's era 2 row 1 a first count since the close")
	body := renderEdgesPage(t, h)
	applied := func(uid string) string { return edgesLogCells(t, body, uid)[1] }
	want := map[string]string{
		"stn-word-both":  "9 2 on the station's word 1 the rule disagreed",
		"stn-word-rule":  "9 1 the rule disagreed",
		"stn-word-none":  "9",
		"stn-word-close": "9 2 on the station's word 1 the rule disagreed",
	}
	for uid, w := range want {
		if got := applied(uid); got != w {
			t.Errorf("%s's Applied cell = %q, want %q", uid, got, w)
		}
	}
}

// TestEdgesPage_TheStatusSaysAStationNotHearingCore: a station's status says
// "not hearing Core since" the last answer its latest Core link row names,
// read from Core's copy of its log, where the Edge writes "Core not heard" and
// "Core heard" once per change. Five stations: not heard last; heard again
// after it; a log with neither; not heard in era 1, heard in era 2; and a
// not-heard row at or past where Core closed its era, which does not count,
// so its heard row before it is the latest. Only the first says it.
func TestEdgesPage_TheStatusSaysAStationNotHearingCore(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	const (
		heard    = `'core_heard', '{"at":"2026-12-08T13:00:00.000000000Z"}'`
		notHeard = `'core_not_heard', '{"at":"2026-12-08T14:05:00.000000000Z","last_ack":"2026-12-08T14:02:07.000000000Z"}'`
		reading  = `'reading', '{"delta":1}'`
	)
	logs := map[string][]string{
		"stn-link-lost":   {"1, 1, " + heard, "1, 2, " + notHeard, "1, 3, " + reading},
		"stn-link-back":   {"1, 1, " + heard, "1, 2, " + notHeard, "1, 3, " + heard},
		"stn-link-none":   {"1, 1, " + reading},
		"stn-link-era":    {"1, 4, " + notHeard, "2, 1, " + heard},
		"stn-link-closed": {"1, 2, " + heard, "1, 6, " + notHeard},
	}
	for uid, rows := range logs {
		testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{}), "seed "+uid)
		_, err := db.DB.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 2, 0)`, uid)
		testutil.MustNoErr(t, err, "the applied row of "+uid)
		for _, r := range rows {
			_, err := db.DB.Exec(`INSERT INTO station_log (station_uid, era, id, kind, body) VALUES ($1, `+r+`)`, uid)
			testutil.MustNoErr(t, err, "a log row of "+uid)
		}
	}
	_, err := db.DB.Exec(`INSERT INTO station_log_eras (station_uid, era, closed_before) VALUES ('stn-link-closed', 1, 5)`)
	testutil.MustNoErr(t, err, "close stn-link-closed's era 1 before row 5")
	body := renderEdgesPage(t, h)
	since := time.Date(2026, 12, 8, 14, 2, 7, 0, time.UTC).In(plantLocation).Format("Jan 02 15:04")
	tags, space := regexp.MustCompile(`(?s)<[^>]*>`), regexp.MustCompile(`\s+`)
	cell := regexp.MustCompile(`(?s)<td[^>]*>(.*?)</td>`)
	for uid := range logs {
		row := regexp.MustCompile(`(?s)<tr data-uid="` + uid + `".*?</tr>`).FindString(body)
		cells := cell.FindAllStringSubmatch(row, -1)
		if len(cells) < 6 {
			t.Fatalf("the row of %s has %d cells, want 13", uid, len(cells))
		}
		got := strings.TrimSpace(space.ReplaceAllString(tags.ReplaceAllString(cells[5][1], " "), " "))
		want := "active"
		if uid == "stn-link-lost" {
			want = "active not hearing Core since " + since
		}
		if got != want || strings.Contains(row, "edge-core-not-heard") != (uid == "stn-link-lost") {
			t.Errorf("%s's status says %q, want %q", uid, got, want)
		}
	}
}

// TestEdgesPage_TheStatusSaysWhichPressesHoldNoRobot: a station Core has not
// heard for four minutes left a CLEAR, a PUSH and a LOAD: its status says that
// two presses hold their bins' robots no more, for a LOAD does. A station heard
// a minute ago says nothing of its presses; nor does the page of a Core that
// started a minute ago of any. A read that fails is said above the table.
// serial: it sets when this Core started, which every page reads.
func TestEdgesPage_TheStatusSaysWhichPressesHoldNoRobot(t *testing.T) {
	version, commit, was := runningBuild()
	t.Cleanup(func() { SetBuildInfo(version, commit, was) })
	h, db := testHandlersForRendering(t)
	for uid, heard := range map[string]string{"stn-quiet": "4 minutes", "stn-heard": "1 minute"} {
		testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{}), "seed "+uid)
		_, err := db.DB.Exec(`UPDATE edge_registry SET last_heartbeat = now() - $2::interval WHERE station_uid = $1`, uid, heard)
		testutil.MustNoErr(t, err, "its last heartbeat")
		_, err = db.DB.Exec(`INSERT INTO station_acts (station_uid, act, kind, era, row_id, bin_id, stored_at) VALUES
			($1, 'a-1', 'bin.clear', 1, 1, 7, now()), ($1, 'a-2', 'bin.push', 1, 2, 8, now()), ($1, 'a-3', 'bin.load', 1, 3, 9, now())`, uid)
		testutil.MustNoErr(t, err, "its presses")
	}
	const says = "2 waiting presses no longer hold their bins' robots"
	for up, want := range map[time.Duration]int{time.Hour: 1, time.Minute: 0} {
		SetBuildInfo(version, commit, time.Now().Add(-up))
		body := html.UnescapeString(renderEdgesPage(t, h))
		quiet := regexp.MustCompile(`(?s)<tr data-uid="stn-quiet".*?</tr>`).FindString(body)
		if strings.Count(body, "edge-silent-presses") != want || strings.Contains(quiet, says) != (want == 1) {
			t.Errorf("Core up for %s: the page says it of %d stations, want %d, and stn-quiet's row is\n%s",
				up, strings.Count(body, "edge-silent-presses"), want, quiet)
		}
	}
	_, err := db.DB.Exec(`ALTER TABLE station_acts RENAME TO station_acts_gone`)
	testutil.MustNoErr(t, err, "the read of the presses fails")
	SetBuildInfo(version, commit, time.Now().Add(-time.Hour))
	if body := renderEdgesPage(t, h); !strings.Contains(body, `<div class="alert alert-error mb-2">Could not read the presses that silent stations left: `) {
		t.Errorf("with the read failing the page does not say so:\n%s", body)
	}
}

// TestEdgesPage_AFailedReadOfWhoHearsCoreIsSaid: with Core's read of which
// stations hear Core failing (station_log gone from this test's database), the
// page says so above the table, never a table of stations that all seem to.
func TestEdgesPage_AFailedReadOfWhoHearsCoreIsSaid(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	testutil.MustNoErr(t, enrollAndRegister(db, "stn-link-unread", "host-unread", sql.NullInt64{}), "seed the station")
	_, err := db.DB.Exec(`ALTER TABLE station_log RENAME TO station_log_gone`)
	testutil.MustNoErr(t, err, "the read of who hears Core fails")
	body := renderEdgesPage(t, h)
	const want = `<div class="alert alert-error mb-2">Could not read which stations hear Core: `
	if !strings.Contains(body, want) || !strings.Contains(body, `<tr data-uid="stn-link-unread"`) {
		t.Errorf("the page does not say %q above the station's row", want)
	}
}

func enrollAndRegister(db *store.DB, uid, hostname string, schemaVersion sql.NullInt64) error {
	if _, err := db.EnrollEdge(uid, ""); err != nil {
		return fmt.Errorf("enroll %s: %w", uid, err)
	}
	if _, err := db.RegisterEdge(uid, hostname, "inst-"+uid, "test", "", schemaVersion); err != nil {
		return fmt.Errorf("register %s: %w", uid, err)
	}
	return nil
}

// renderEdgesPage runs the real handler with the template set loaded as
// router.go loads it (same shape as renderOrdersPage).
func renderEdgesPage(t *testing.T, h *Handlers) string {
	t.Helper()
	if len(h.tmpls) == 0 {
		base := template.New("").Funcs(templateFuncs(h.engine.NodeService()))
		base = template.Must(base.ParseFS(templateFS, "templates/layout.html", "templates/partials/*.html"))
		pages, err := fs.Glob(templateFS, "templates/*.html")
		testutil.MustNoErr(t, err, "glob templates")
		for _, p := range pages {
			name := p[len("templates/"):]
			if name == "layout.html" {
				continue
			}
			clone := template.Must(base.Clone())
			h.tmpls[name] = template.Must(clone.ParseFS(templateFS, p))
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/edges", nil)
	rec := httptest.NewRecorder()
	h.handleEdgesAdmin(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("edges page status = %d, want 200", rec.Code)
	}
	return rec.Body.String()
}

// TestEdgesPage_MarksAReleaseBelowTheFloor: each station's row shows the
// release its last register carried; one older than protocol.FloorEdge is
// marked below the floor, v0.23.1 among them (a release, cut on main, whose
// Edge writes no station log and so counts nothing here), and the floor's own
// release and a version that names no release (a dev build) are shown as they
// are, unmarked. Core Health names each active station below the floor by its
// uid and release (edgesBelowFloor), and no other.
func TestEdgesPage_MarksAReleaseBelowTheFloor(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	for uid, version := range map[string]string{"stn-old": "v0.16.0", "stn-main": "v0.23.1", "stn-at-floor": protocol.FloorEdge, "stn-dev": "dev"} {
		_, err := db.EnrollEdge(uid, "")
		testutil.MustNoErr(t, err, "enroll "+uid)
		_, err = db.RegisterEdge(uid, "host-"+uid, "inst-"+uid, version, "", sql.NullInt64{})
		testutil.MustNoErr(t, err, "register "+uid)
	}

	body := renderEdgesPage(t, h)
	row := func(uid string) string {
		r := regexp.MustCompile(`(?s)<tr data-uid="` + uid + `".*?</tr>`).FindString(body)
		if r == "" {
			t.Fatalf("no row for %s", uid)
		}
		return r
	}
	if r := row("stn-old"); !strings.Contains(r, "<code>v0.16.0</code>") || !strings.Contains(r, "edge-below-floor") {
		t.Errorf("a station on v0.16.0 is not shown below the floor (%s):\n%s", protocol.FloorEdge, r)
	}
	if r := row("stn-main"); !strings.Contains(r, "<code>v0.23.1</code>") || !strings.Contains(r, "edge-below-floor") {
		t.Errorf("a station on v0.23.1 is not shown below the floor (%s):\n%s", protocol.FloorEdge, r)
	}
	if r := row("stn-at-floor"); !strings.Contains(r, "<code>"+protocol.FloorEdge+"</code>") || strings.Contains(r, "edge-below-floor") {
		t.Errorf("a station on the floor's own release is not shown, or is marked below it:\n%s", r)
	}
	if r := row("stn-dev"); !strings.Contains(r, "<code>dev</code>") || strings.Contains(r, "edge-below-floor") {
		t.Errorf("a dev build is not shown as it is, or is marked below the floor:\n%s", r)
	}
	if !strings.Contains(body, ">Version</th>") {
		t.Error("the table has no Version column")
	}

	want := []string{
		"station stn-main runs v0.23.1, older than " + protocol.FloorEdge + ", the oldest Edge this Core supports",
		"station stn-old runs v0.16.0, older than " + protocol.FloorEdge + ", the oldest Edge this Core supports",
	}
	if got := h.coreHealth(true, nil).EdgesBelowFloor; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("health's below-floor sentences = %q, want %q", got, want)
	}
}

// TestEdgesPage_WhatAStaleStationsRowOffers: the actions of the row of a stale
// station and of an active one: Remove station is offered on the stale one
// alone.
func TestEdgesPage_WhatAStaleStationsRowOffers(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	for _, uid := range []string{"stn-live", "stn-gone"} {
		testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{Int64: 1, Valid: true}), "seed "+uid)
	}
	_, err := db.Exec(`UPDATE edge_registry SET status = $1 WHERE station_uid = $2`, "stale", "stn-gone")
	testutil.MustNoErr(t, err, "one goes stale")

	body := renderEdgesPage(t, h)
	button := regexp.MustCompile(`<button[^>]*>([^<]*)</button>`)
	for uid, want := range map[string]string{"stn-live": "Rename", "stn-gone": "Rename, Remove station"} {
		row := regexp.MustCompile(`(?s)<tr data-uid="` + uid + `".*?</tr>`).FindString(body)
		var got []string
		for _, m := range button.FindAllStringSubmatch(row, -1) {
			got = append(got, strings.TrimSpace(m[1]))
		}
		if strings.Join(got, ", ") != want {
			t.Errorf("%s offers %q, want %q", uid, got, want)
		}
	}
}

// TestEdgesRemoveDoor: the removal door. With no session the router refuses it
// before the handler. The server, not the page, holds "stale only": an active
// station is refused and keeps its row and its claims. A stale one loses its
// claims mirror, the report rows of the processes that cleared, its derived
// demand registry rows and its row; the removal is audited, and what else
// names the station stays. A process another station reported last is that
// station's and stays.
func TestEdgesRemoveDoor(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	const live, gone = "stn-live", "stn-gone"
	for _, uid := range []string{live, gone} {
		testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{Int64: 1, Valid: true}), "seed "+uid)
	}
	for _, q := range []string{
		`UPDATE edge_registry SET status = 'stale' WHERE station_uid = 'stn-gone'`,
		`INSERT INTO process_styles (process_id, style_id, station_uid) VALUES ('P-GONE', 'S', 'stn-gone'), ('P-LIVE', 'S', 'stn-live')`,
		`INSERT INTO style_claims (process_id, style_id, core_node_name, role, swap_mode)
			VALUES ('P-GONE', 'S', 'N1', 'consume', 'sequential'), ('P-LIVE', 'S', 'N1', 'consume', 'sequential')`,
		`INSERT INTO process_positions (process_id, core_node_name) VALUES ('P-GONE', 'W1'), ('P-LIVE', 'W2')`,
		`INSERT INTO plant_claims_reports (process_id, station_uid, digest, received_at) VALUES
			('P-GONE', 'stn-gone', 'g', now()), ('P-GONE', 'stn-live', 'l', now()),
			('P-LIVE', 'stn-gone', 'g', now()), ('P-LIVE', 'stn-live', 'l', now())`,
		`INSERT INTO demand_registry (station_uid, core_node_name, role, payload_code) VALUES ('stn-gone', 'W1', 'produce', 'PART')`,
	} {
		_, err := db.Exec(q)
		testutil.MustNoErr(t, err, "seed: "+q)
	}

	rec := httptest.NewRecorder()
	realRouterFor(t, h).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/edges/remove?uid="+gone, nil))
	if rec.Code == http.StatusOK || rec.Code == http.StatusNotFound {
		t.Fatalf("a removal with no session = %d, want the auth refusal", rec.Code)
	}

	remove := func(uid string) int {
		rec := httptest.NewRecorder()
		h.apiEdgeRemove(rec, httptest.NewRequest(http.MethodPost, "/api/edges/remove?uid="+uid, nil))
		return rec.Code
	}
	count := func(q string) int {
		var n int
		testutil.MustNoErr(t, db.QueryRow(q).Scan(&n), q)
		return n
	}
	if code := remove(live); code != http.StatusConflict {
		t.Fatalf("removing an active station = %d, want 409", code)
	}
	if n := count(`SELECT count(*) FROM style_claims`) + count(`SELECT count(*) FROM edge_registry`); n != 4 {
		t.Fatalf("a refused removal left %d claims and stations, want all 4", n)
	}

	if code := remove(gone); code != http.StatusOK {
		t.Fatalf("removing a stale station = %d, want 200", code)
	}
	for what, c := range map[string]struct {
		q    string
		want int
	}{
		"its row":                         {`SELECT count(*) FROM edge_registry WHERE station_uid = 'stn-gone'`, 0},
		"the row of the other station":    {`SELECT count(*) FROM edge_registry WHERE station_uid = 'stn-live'`, 1},
		"its styles":                      {`SELECT count(*) FROM process_styles WHERE process_id = 'P-GONE'`, 0},
		"its claims":                      {`SELECT count(*) FROM style_claims WHERE process_id = 'P-GONE'`, 0},
		"its positions":                   {`SELECT count(*) FROM process_positions WHERE process_id = 'P-GONE'`, 0},
		"its reports":                     {`SELECT count(*) FROM plant_claims_reports WHERE station_uid = 'stn-gone'`, 0},
		"a report of a cleared process":   {`SELECT count(*) FROM plant_claims_reports WHERE process_id = 'P-GONE'`, 0},
		"a report of a process that kept": {`SELECT count(*) FROM plant_claims_reports WHERE process_id = 'P-LIVE'`, 1},
		"the claims of the other":         {`SELECT count(*) FROM style_claims WHERE process_id = 'P-LIVE'`, 1},
		"the positions of the other":      {`SELECT count(*) FROM process_positions WHERE process_id = 'P-LIVE'`, 1},
		"its demand registry row":         {`SELECT count(*) FROM demand_registry WHERE station_uid = 'stn-gone'`, 0},
		"the audit row":                   {`SELECT count(*) FROM audit_log WHERE entity_type = 'edge' AND action = 'removed'`, 1},
	} {
		if got := count(c.q); got != c.want {
			t.Errorf("after the removal %s: %d rows, want %d", what, got, c.want)
		}
	}
	if code := remove(gone); code != http.StatusConflict {
		t.Errorf("removing it again = %d, want 409", code)
	}
}

// TestEdgesPage_TheLogLineNamesEachEraClose: under a station's Era, each era
// of its log Core closed, oldest first, with the row it closed before and
// when: a station with two closes, and one with an era Core holds open (not
// closed), whose cell is its era alone.
func TestEdgesPage_TheLogLineNamesEachEraClose(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	first := time.Date(2026, 12, 8, 14, 5, 0, 0, time.UTC)
	second := first.Add(26 * time.Hour)
	for _, uid := range []string{"stn-close-two", "stn-close-held"} {
		testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{}), "seed "+uid)
		_, err := db.DB.Exec(`UPDATE edge_registry SET log_era = 3, log_head = 9, log_core_era = 3, log_applied = 9
			WHERE station_uid = $1`, uid)
		testutil.MustNoErr(t, err, "the log of "+uid)
	}
	_, err := db.DB.Exec(`INSERT INTO station_log_eras (station_uid, era, closed_before, closed_at, next_era) VALUES
		('stn-close-two', 2, 3, $2, 3), ('stn-close-two', 1, 5, $1, 2), ('stn-close-held', 2, NULL, $1, NULL)`,
		first, second)
	testutil.MustNoErr(t, err, "the closes")
	body := renderEdgesPage(t, h)
	day := func(at time.Time) string { return at.In(plantLocation).Format("Jan 02 15:04") }
	want := map[string]string{
		"stn-close-two":  "3 era 1 closed before row 5, " + day(first) + " era 2 closed before row 3, " + day(second),
		"stn-close-held": "3",
	}
	for uid, w := range want {
		if got := edgesLogCells(t, body, uid)[0]; got != w {
			t.Errorf("%s's Era cell = %q, want %q", uid, got, w)
		}
	}
}

// TestEdgesPage_TheLogLineCountsTheRowsSetAside: under a station's Applied
// row, the rows of its log Core set aside (station_log_exceptions) in every
// live era Core holds, its own and one Core closed, said only when there is
// one, linking to them in the Rows set aside list below the table (station,
// era, row, kind, reason), the station's rows in log order. A run of rows that
// never came is one line of the list, and each of its rows is counted. A history era's
// row is not counted: it recorded a count that reached Core before the log.
// Past stationlog.SetAsideListed the line says "more than" and the list holds
// the newest. With no row set aside anywhere, no line and no list.
func TestEdgesPage_TheLogLineCountsTheRowsSetAside(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	stations := []string{"stn-aside-some", "stn-aside-one", "stn-aside-history", "stn-aside-many", "stn-aside-lost"}
	for _, uid := range stations {
		testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{}), "seed "+uid)
		_, err := db.DB.Exec(`UPDATE edge_registry SET log_era = 2, log_head = 9, log_core_era = 2, log_applied = 9
			WHERE station_uid = $1`, uid)
		testutil.MustNoErr(t, err, "the log of "+uid)
	}
	applied := func(body string) map[string]string {
		out := map[string]string{}
		for _, uid := range stations {
			out[uid] = edgesLogCells(t, body, uid)[1]
		}
		return out
	}
	before := renderEdgesPage(t, h)
	if got := applied(before); !reflect.DeepEqual(got, map[string]string{"stn-aside-some": "9", "stn-aside-one": "9",
		"stn-aside-history": "9", "stn-aside-many": "9", "stn-aside-lost": "9"}) || strings.Contains(before, "edges-set-aside") {
		t.Errorf("with no row set aside, the Applied cells = %q and the list drawn = %v, want each its row alone and none",
			got, strings.Contains(before, "edges-set-aside"))
	}

	for _, q := range []string{
		`INSERT INTO station_log_exceptions (station_uid, era, id, kind, raw, reason) VALUES
			('stn-aside-some', 2, 7, 'draw', '\x00', 'Postgres refused the body: unsupported Unicode escape sequence'),
			('stn-aside-some', 1, 30, '', '\x00', 'the row is not a log row: unexpected end of JSON input'),
			('stn-aside-some', 2, 4, 'count', '\x00', 'the body is not a JSON object'),
			('stn-aside-some', -1, 5, 'reading', '\x00', 'the body is not a JSON object'),
			('stn-aside-one', 2, 3, 'draw', '\x00', 'the body is not a JSON object'),
			('stn-aside-history', -2, 8, 'draw', '\x00', 'the body is not a JSON object')`,
		`INSERT INTO station_log_exceptions (station_uid, era, id, kind, raw, reason)
			SELECT 'stn-aside-many', 2, g, 'draw', '\x00', 'the body is not a JSON object' FROM generate_series(1, 51) g`,
		`INSERT INTO station_log_exceptions (station_uid, era, id, kind, raw, reason, rows)
			VALUES ('stn-aside-lost', 2, 3, 'never_came', '', 'never came: gone', 5)`,
	} {
		_, err := db.DB.Exec(q)
		testutil.MustNoErr(t, err, "set rows aside")
	}
	body := renderEdgesPage(t, h)
	want := map[string]string{
		"stn-aside-some":    "9 3 rows set aside",
		"stn-aside-one":     "9 1 row set aside",
		"stn-aside-history": "9",
		"stn-aside-many":    fmt.Sprintf("9 more than %d rows set aside", stationlog.SetAsideListed),
		"stn-aside-lost":    "9 5 rows set aside",
	}
	if got := applied(body); !reflect.DeepEqual(got, want) {
		t.Errorf("the Applied cells = %q, want %q", got, want)
	}
	for _, uid := range []string{"stn-aside-some", "stn-aside-one", "stn-aside-many"} {
		row := regexp.MustCompile(`(?s)<tr data-uid="` + uid + `".*?</tr>`).FindString(body)
		if !strings.Contains(row, `href="#set-aside-`+uid+`"`) {
			t.Errorf("%s's line does not link to its rows:\n%s", uid, row)
		}
	}

	list := regexp.MustCompile(`(?s)<details[^>]*id="edges-set-aside".*?</details>`).FindString(body)
	if list == "" {
		t.Fatalf("no Rows set aside list on the page:\n%s", body)
	}
	tags, space := regexp.MustCompile(`(?s)<[^>]*>`), regexp.MustCompile(`\s+`)
	text := func(s string) string {
		return strings.TrimSpace(space.ReplaceAllString(tags.ReplaceAllString(s, " "), " "))
	}
	var heads []string
	for _, m := range regexp.MustCompile(`(?s)<th[^>]*>(.*?)</th>`).FindAllStringSubmatch(list, -1) {
		heads = append(heads, text(m[1]))
	}
	if w := []string{"Station", "Log era", "Row", "Kind", "Reason"}; !reflect.DeepEqual(heads, w) {
		t.Errorf("the list's headers = %q, want %q", heads, w)
	}
	rows := func(uid string) [][]string {
		group := regexp.MustCompile(`(?s)<tbody id="set-aside-` + uid + `">(.*?)</tbody>`).FindStringSubmatch(list)
		if group == nil {
			return nil
		}
		var out [][]string
		for _, tr := range regexp.MustCompile(`(?s)<tr>(.*?)</tr>`).FindAllStringSubmatch(group[1], -1) {
			var cells []string
			for _, td := range regexp.MustCompile(`(?s)<td[^>]*>(.*?)</td>`).FindAllStringSubmatch(tr[1], -1) {
				cells = append(cells, text(td[1]))
			}
			out = append(out, cells)
		}
		return out
	}
	if got, w := rows("stn-aside-some"), [][]string{
		{"stn-aside-some", "1", "30", "—", "the row is not a log row: unexpected end of JSON input"},
		{"stn-aside-some", "2", "4", "count", "the body is not a JSON object"},
		{"stn-aside-some", "2", "7", "draw", "Postgres refused the body: unsupported Unicode escape sequence"},
	}; !reflect.DeepEqual(got, w) {
		t.Errorf("stn-aside-some's rows set aside =\n%q\nwant\n%q", got, w)
	}
	if got, w := rows("stn-aside-lost"), [][]string{{"stn-aside-lost", "2", "3 to 7", "—", "never came: gone"}}; !reflect.DeepEqual(got, w) {
		t.Errorf("stn-aside-lost's rows =\n%q\nwant\n%q", got, w)
	}
	if got := rows("stn-aside-history"); got != nil {
		t.Errorf("stn-aside-history lists %q, want no rows: a history era's row is not counted", got)
	}
	many := rows("stn-aside-many")
	if n := stationlog.SetAsideListed; len(many) != n || many[0][2] != "2" || many[n-1][2] != "51" {
		t.Errorf("stn-aside-many lists %d rows, want its newest %d, rows 2 to 51: %q", len(many), n, many)
	}
}

// TestEdgesPage_AFailedReadOfTheRowsSetAsideIsSaid: with Core's read of the
// rows it set aside failing (station_log_exceptions gone from this test's
// database, which only that read takes), the page says so above the table,
// never a table of stations that all seem to have none.
func TestEdgesPage_AFailedReadOfTheRowsSetAsideIsSaid(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	testutil.MustNoErr(t, enrollAndRegister(db, "stn-aside-unread", "host-unread", sql.NullInt64{}), "seed the station")
	_, err := db.DB.Exec(`ALTER TABLE station_log_exceptions RENAME TO station_log_exceptions_gone`)
	testutil.MustNoErr(t, err, "the read of the rows set aside fails")
	body := renderEdgesPage(t, h)
	const want = `<div class="alert alert-error mb-2">Could not read the rows Core set aside: `
	if !strings.Contains(body, want) || !strings.Contains(body, `<tr data-uid="stn-aside-unread"`) {
		t.Errorf("the page does not say %q above the station's row", want)
	}
}
