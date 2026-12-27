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

// TestCoreHealth_TheStripCountsThePressesGivenUp: a press Core tried three times
// and could not do is counted for 24 hours, beside its station's rows set aside
// and toward the same three. One it refused, one whose row it could not read,
// one the station no longer named, one done at the third try and one still being
// tried are not.
func TestCoreHealth_TheStripCountsThePressesGivenUp(t *testing.T) {
	t.Parallel()
	h, db := testHandlersForRendering(t)
	for _, uid := range []string{"stn-both", "stn-presses", "stn-fine"} {
		testutil.MustNoErr(t, enrollAndRegister(db, uid, "host-"+uid, sql.NullInt64{}), "seed "+uid)
	}
	acts := func(rows string) {
		t.Helper()
		_, err := db.Exec(`INSERT INTO station_acts (station_uid, act, kind, era, row_id, stored_at, tries, status, closed_at)
			SELECT x.uid, x.act, 'bin.load', 1, 1, now(), x.tries, x.status, now() - x.age::interval
			  FROM (VALUES ` + rows + `) x(uid, act, tries, status, age)`)
		testutil.MustNoErr(t, err, "acts")
	}
	acts(`('stn-both', 'b-1', 3, 500, '1 hour'), ('stn-both', 'b-2', 3, 500, '25 hours'), ('stn-presses', 'p-1', 3, 500, '1 minute'),
		('stn-presses', 'p-2', 3, 500, '1 minute'), ('stn-fine', 'f-1', 1, 409, '1 minute'), ('stn-fine', 'f-2', 0, 500, '1 minute'),
		('stn-fine', 'f-3', 3, NULL, '1 minute'), ('stn-fine', 'f-4', 3, 200, '1 minute'), ('stn-fine', 'f-5', 3, NULL, NULL)`)
	_, err := db.Exec(`INSERT INTO station_log_exceptions (station_uid, era, id, kind, raw, reason) VALUES
		('stn-both', 1, 7, 'draw', '\x00', 'Core could not read the row')`)
	testutil.MustNoErr(t, err, "a row set aside")
	const both = "stn-both: 1 row of its log set aside and 1 press Core could not do in the last 24 hours"
	want := []string{both + ", what it counted is on no bin", "stn-presses: 2 presses Core could not do in the last 24 hours"}
	if s, lines := readStripLogs(t, h); !slices.Equal(lines, want) || s.Verdict != verdictOK {
		t.Errorf("the strip is %q and names %q, want ok and %q", s.Verdict, lines, want)
	}
	acts(`('stn-both', 'b-3', 3, 500, '1 minute')`)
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
