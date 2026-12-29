//go:build docker

package www

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/store"
	"shingocore/store/stationlog"
)

// stripLogs is what the health strip's payload says of the stations' logs:
// each line, and the reasons under the verdict.
type stripLogs struct {
	Verdict string   `json:"verdict"`
	Reasons []string `json:"reasons"`
	Logs    []struct {
		Text string `json:"text"`
	} `json:"station_logs"`
}

// readStripLogs is the strip as /api/core/health answers it with every
// dependency up, judged again (deriveReasons) with the figures of the machine
// and the process at rest: a busy host degrades it too, and is no input here.
func readStripLogs(t *testing.T, h *Handlers) (s stripLogs, lines []string) {
	t.Helper()
	c := h.coreHealth(true, nil)
	served := c.Reasons
	if (c.Verdict == verdictDegraded) != (len(served) > 0) {
		t.Errorf("the strip is %q for %q", c.Verdict, served)
	}
	c.Load1, c.DBWaitsRecent, c.ExpiredDropsRecent, c.Frozen = 0, 0, 0, nil
	c.Verdict, c.Reasons = verdictOK, deriveReasons(c, nil)
	for _, r := range c.Reasons {
		c.Verdict = verdictDegraded
		if !slices.Contains(served, r) {
			t.Errorf("the strip is served for %q, without %q", served, r)
		}
	}
	b, err := json.Marshal(c)
	testutil.MustNoErr(t, err, "the strip's JSON")
	testutil.MustNoErr(t, json.Unmarshal(b, &s), "read the strip's JSON")
	for _, l := range s.Logs {
		lines = append(lines, l.Text)
	}
	return s, lines
}

// TestCoreHealth_TheStripCountsTheRowsSetAside: each station's rows set aside
// in the last 24 hours, whatever their era, read on the strip; an older row is
// not counted, and a station with none is not named. At three the verdict is
// degraded with that station as its reason; at two it is not. A read that
// fails says so, and is no zero.
func TestCoreHealth_TheStripCountsTheRowsSetAside(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	for _, uid := range []string{"stn-three", "stn-two", "stn-none"} {
		testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{}), "seed "+uid)
	}
	aside := func(rows string) {
		t.Helper()
		_, err := db.Exec(`INSERT INTO station_log_exceptions (station_uid, era, id, kind, raw, reason, set_aside_at)
			SELECT x.uid, x.era, x.id, 'draw', '\x00', 'Core could not read the row', now() - x.age::interval
			  FROM (VALUES ` + rows + `) x(uid, era, id, age)`)
		testutil.MustNoErr(t, err, "set rows aside")
	}
	aside(`('stn-three', 2, 7, '1 hour'), ('stn-three', -2, 5, '23 hours'), ('stn-three', 2, 6, '25 hours'),
		('stn-two', 1, 1, '1 minute'), ('stn-two', 1, 2, '1 minute'), ('stn-none', 1, 1, '2 days')`)
	reason := func(uid string, n int) string {
		return fmt.Sprintf("%s: %d rows of its log set aside in the last 24 hours", uid, n)
	}
	line := func(uid string, n int) string { return reason(uid, n) + ", what they counted is on no bin" }
	if s, lines := readStripLogs(t, h); !slices.Equal(lines, []string{line("stn-three", 2), line("stn-two", 2)}) ||
		s.Verdict != verdictOK {
		t.Errorf("with two rows each the strip is %q and names %q, want ok and both stations at 2", s.Verdict, lines)
	}
	aside(`('stn-three', 0, 9, '2 hours')`)
	if s, lines := readStripLogs(t, h); !slices.Equal(lines, []string{line("stn-three", 3), line("stn-two", 2)}) ||
		s.Verdict != verdictDegraded || !slices.Equal(s.Reasons, []string{reason("stn-three", 3)}) {
		t.Errorf("at three rows the strip is %q for %q and names %q, want degraded for %q", s.Verdict, s.Reasons, lines,
			line("stn-three", 3))
	}

	_, err := db.Exec(`ALTER TABLE station_log_exceptions RENAME TO station_log_exceptions_gone`)
	testutil.MustNoErr(t, err, "take the table away")
	if s, lines := readStripLogs(t, h); len(lines) != 1 || !strings.HasPrefix(lines[0], "could not read the rows set aside: ") ||
		s.Verdict != verdictOK {
		t.Errorf("with the read failing the strip is %q and names %q, want it to say it could not read", s.Verdict, lines)
	}
}

// TestCoreHealth_RowsThatNeverCameDegradeByThemselves: rows of a station's log that
// were gone before Core had them degrade the verdict at one, by the line that says
// which they are, an era each, and what to do about them. They are not among the
// station's rows set aside, and a run of them older than 24 hours is not said.
func TestCoreHealth_RowsThatNeverCameDegradeByThemselves(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	for _, uid := range []string{"stn-lost", "stn-one", "stn-holes", "stn-old"} {
		testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{}), "seed "+uid)
	}
	lose := func(uid string, applied, first int64) {
		t.Helper()
		_, err := db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, $2)
			ON CONFLICT (station_uid) DO NOTHING`, uid, applied)
		testutil.MustNoErr(t, err, "Core's row of "+uid)
		res, err := db.ApplyLogPage(stationlog.DecodePage(uid, protocol.LogPage{Era: 1, First: first, Gone: first - applied - 1,
			Rows: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"id":%d,"kind":"core_heard","body":{}}`, first)),
				json.RawMessage(fmt.Sprintf(`{"id":%d,"kind":"","body":{}}`, first+1))}}), nil)
		if err != nil || res.Outcome != stationlog.Stored {
			t.Fatalf("%s's page from row %d: %+v (%v)", uid, first, res, err)
		}
	}
	lose("stn-lost", 14287, 14421)
	lose("stn-one", 6, 8)
	lose("stn-holes", 10, 1201)
	lose("stn-holes", 1202, 1301)
	lose("stn-old", 0, 5)
	_, err := db.Exec(`UPDATE station_log_exceptions SET set_aside_at = now() - interval '25 hours' WHERE station_uid = 'stn-old'`)
	testutil.MustNoErr(t, err, "a day ago")
	lost := []string{
		"stn-holes: 1,288 rows of its log between 11 and 1,300 never came. Count this line's bins.",
		"stn-lost: rows 14,288 to 14,420 of its log never came (133). Count this line's bins.",
		"stn-one: row 7 of its log never came. Count this line's bins.",
	}
	aside := func(uid, n string) string {
		return uid + ": " + n + " of its log set aside in the last 24 hours, what " +
			map[bool]string{true: "it", false: "they"}[n == "1 row"] + " counted is on no bin"
	}
	want := []string{lost[0], aside("stn-holes", "2 rows"), lost[1], aside("stn-lost", "1 row"), lost[2], aside("stn-one", "1 row")}
	if s, lines := readStripLogs(t, h); s.Verdict != verdictDegraded || !slices.Equal(lines, want) || !slices.Equal(s.Reasons, lost) {
		t.Errorf("the strip is %q for\n%q\nand names\n%q\nwant degraded for\n%q\nand\n%q", s.Verdict, s.Reasons, lines, lost, want)
	}
}

// TestCoreHealth_TheStripCountsThePressesGivenUp: a press Core gave up, tried
// three times or its try given back fifteen, is counted for 24 hours, beside its
// station's rows set aside and toward the same three. One it refused, one whose
// row it could not read, one the station no longer named, one done at the third
// try or after the fifteenth give-back, and one still being tried are not.
func TestCoreHealth_TheStripCountsThePressesGivenUp(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	for _, uid := range []string{"stn-both", "stn-presses", "stn-fine"} {
		testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{}), "seed "+uid)
	}
	acts := func(rows string) {
		t.Helper()
		_, err := db.Exec(`INSERT INTO station_acts (station_uid, act, kind, era, row_id, stored_at, tries, given_back, status, closed_at)
			SELECT x.uid, x.act, 'bin.load', 1, 1, now(), x.tries, x.back, x.status, now() - x.age::interval
			  FROM (VALUES ` + rows + `) x(uid, act, tries, back, status, age)`)
		testutil.MustNoErr(t, err, "acts")
	}
	acts(`('stn-both', 'b-1', 3, 0, 500, '1 hour'), ('stn-both', 'b-2', 3, 0, 500, '25 hours'), ('stn-presses', 'p-1', 3, 2, 500, '1 minute'),
		('stn-presses', 'p-2', 0, 15, 500, '1 minute'), ('stn-fine', 'f-1', 1, 0, 409, '1 minute'), ('stn-fine', 'f-2', 0, 14, 500, '1 minute'),
		('stn-fine', 'f-3', 3, 0, NULL, '1 minute'), ('stn-fine', 'f-4', 3, 0, 200, '1 minute'), ('stn-fine', 'f-5', 3, 0, NULL, NULL),
		('stn-fine', 'f-6', 1, 15, 200, '1 minute')`)
	_, err := db.Exec(`INSERT INTO station_log_exceptions (station_uid, era, id, kind, raw, reason) VALUES
		('stn-both', 1, 7, 'draw', '\x00', 'Core could not read the row')`)
	testutil.MustNoErr(t, err, "a row set aside")
	const both = "stn-both: 1 row of its log set aside and 1 press Core could not do in the last 24 hours"
	want := []string{both + ", what it counted is on no bin", "stn-presses: 2 presses Core could not do in the last 24 hours"}
	if s, lines := readStripLogs(t, h); !slices.Equal(lines, want) || s.Verdict != verdictOK {
		t.Errorf("the strip is %q and names %q, want ok and %q", s.Verdict, lines, want)
	}
	acts(`('stn-both', 'b-3', 3, 0, 500, '1 minute')`)
	three := strings.Replace(both, "1 press ", "2 presses ", 1)
	if s, _ := readStripLogs(t, h); s.Verdict != verdictDegraded || !slices.Equal(s.Reasons, []string{three}) {
		t.Errorf("at three together the strip is %q for %q, want degraded for %q", s.Verdict, s.Reasons, three)
	}

	_, err = db.Exec(`ALTER TABLE station_acts RENAME TO station_acts_gone`)
	testutil.MustNoErr(t, err, "take the table away")
	if _, lines := readStripLogs(t, h); len(lines) != 2 || !strings.HasPrefix(lines[0], "could not read the presses given up: ") {
		t.Errorf("with the read failing the strip names %q, want it to say so and to count the row", lines)
	}
}

// TestCoreHealth_TheStripNamesAStationWhoseLogWaits: a station whose page Core
// cannot apply is named once its rows have stood three heartbeats (log_stood_acks),
// with the row, since when and the reason, and the verdict is degraded; one
// whose page never came is named with the heartbeats it has stood. Two
// heartbeats name neither. The page applied, and the row arrived, neither is
// named.
func TestCoreHealth_TheStripNamesAStationWhoseLogWaits(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	beat := func(uid string, applied int64) {
		t.Helper()
		_, _, err := db.UpdateHeartbeat(uid, "", nil, 0, &store.LogBeat{Era: 1, Head: 2, Answered: true, CoreEra: 1, Applied: applied})
		testutil.MustNoErr(t, err, "heartbeat "+uid)
	}
	for _, uid := range []string{"stn-fails", "stn-silent"} {
		testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{}), "seed "+uid)
		_, err := db.Exec(`INSERT INTO station_log_applied (station_uid, era) VALUES ($1, 1)
			ON CONFLICT (station_uid) DO UPDATE SET era = 1, applied_id = 0`, uid)
		testutil.MustNoErr(t, err, "the era of "+uid)
	}
	page := func(cutover string) error {
		row := func(id int, kind, body string) json.RawMessage {
			b, err := json.Marshal(map[string]any{"id": id, "kind": kind, "body": json.RawMessage(body)})
			testutil.MustNoErr(t, err, "a row")
			return b
		}
		_, err := db.ApplyLogPage(stationlog.DecodePage("stn-fails", protocol.LogPage{Era: 1, First: 1,
			Rows: []json.RawMessage{row(1, "reading", `{"delta":1}`), row(2, "cutover", cutover)}}), nil)
		return err
	}
	if page(`[]`) == nil {
		t.Fatal("the page with an unreadable cutover row applied")
	}
	for range 2 {
		beat("stn-fails", 0)
		beat("stn-silent", 0)
	}
	if s, lines := readStripLogs(t, h); len(lines) != 0 || s.Verdict != verdictOK {
		t.Errorf("after two heartbeats the strip is %q and names %q, want ok and none", s.Verdict, lines)
	}
	if page(`[]`) == nil {
		t.Fatal("the page sent again applied")
	}
	beat("stn-fails", 0)
	beat("stn-silent", 0)
	s, lines := readStripLogs(t, h)
	reasons := []string{"stn-fails: its counts wait at row 1 of its log (era 1)", "stn-silent: its counts wait at row 1 of its log (era 1)"}
	want := []string{
		`^` + regexp.QuoteMeta(reasons[0]) + ` since \w{3} \d\d \d\d:\d\d: .*row 1/2.*the body is not a JSON object$`,
		`^` + regexp.QuoteMeta(reasons[1]) + `, and no page has applied in 3 heartbeats$`,
	}
	if len(lines) != 2 || !regexp.MustCompile(want[0]).MatchString(lines[0]) || !regexp.MustCompile(want[1]).MatchString(lines[1]) ||
		s.Verdict != verdictDegraded || !slices.Equal(s.Reasons, reasons) {
		t.Errorf("after three heartbeats the strip is %q for %q and names %q, want degraded for %q", s.Verdict, s.Reasons, lines, want)
	}
	testutil.MustNoErr(t, page(`{}`), "the page with its cutover row mended")
	beat("stn-fails", 2)
	beat("stn-silent", 2)
	if s, lines := readStripLogs(t, h); len(lines) != 0 || s.Verdict != verdictOK {
		t.Errorf("with every row applied the strip is %q and names %q, want ok and none", s.Verdict, lines)
	}
}
