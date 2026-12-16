package stationlog_test

import (
	"encoding/json"
	"testing"

	"shingoedge/internal/testdb"
	"shingoedge/store/stationlog"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// TestStationLog_AppendNumbersRowsDenselyWithinTheEra pins Append: an empty
// log starts at era 1, id 1; each row takes the id after the era's highest;
// a row of a newer era starts that era at 1 and the next row follows it there;
// a row reads back as the (kind, body) pair it was written as.
func TestStationLog_AppendNumbersRowsDenselyWithinTheEra(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for i, want := range []stationlog.Ref{{Era: 1, ID: 1}, {Era: 1, ID: 2}, {Era: 1, ID: 3}} {
		got, err := stationlog.Append(db.DB, protocol.LogKindStart, protocol.LogStartBody{Mark: "m", At: "t"})
		testutil.MustNoErr(t, err, "append")
		if got != want {
			t.Errorf("row %d at %+v, want %+v", i, got, want)
		}
	}
	_, err := db.Exec(`INSERT INTO station_log (era, id, kind, body) VALUES (2, 1, 'start', '{}')`)
	testutil.MustNoErr(t, err, "a row of era 2")
	got, err := stationlog.Append(db.DB, stationlog.KindCoreHeard, stationlog.Link{At: "t2"})
	testutil.MustNoErr(t, err, "append in era 2")
	if got != (stationlog.Ref{Era: 2, ID: 2}) {
		t.Errorf("the row after era 2's first is %+v, want era 2 id 2", got)
	}
	var kind, body string
	testutil.MustNoErr(t, db.QueryRow(`SELECT kind, body FROM station_log WHERE era = 1 AND id = 2`).Scan(&kind, &body), "read row 1/2")
	var start protocol.LogStartBody
	testutil.MustNoErr(t, json.Unmarshal([]byte(body), &start), "decode the body")
	if kind != protocol.LogKindStart || start != (protocol.LogStartBody{Mark: "m", At: "t"}) {
		t.Errorf("row 1/2 read back as %q %+v", kind, start)
	}
}

// TestStationLog_ABodyIsAJSONObject: Core sets aside a row whose body is not
// a JSON object, and a start row with no mark. Append refuses a body that
// does not encode as an object; a start row's body, protocol.LogStartBody,
// carries its mark under "mark".
func TestStationLog_ABodyIsAJSONObject(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	for _, body := range []any{nil, "a string", 3, []int{1}} {
		if _, err := stationlog.Append(db.DB, stationlog.KindCoreHeard, body); err == nil {
			t.Errorf("a body of %#v was written", body)
		}
	}
	_, err := stationlog.Append(db.DB, protocol.LogKindStart, protocol.LogStartBody{Mark: "m1", At: "t"})
	testutil.MustNoErr(t, err, "a start row")
	var kind, body string
	testutil.MustNoErr(t, db.QueryRow(`SELECT kind, body FROM station_log`).Scan(&kind, &body), "the one row")
	var start struct {
		Mark string `json:"mark"`
	}
	testutil.MustNoErr(t, json.Unmarshal([]byte(body), &start), "decode as a start body")
	if kind != "start" || start.Mark != "m1" {
		t.Errorf("the start row is %q %s, want kind start with mark m1", kind, body)
	}
}

// TestStationLog_AHistoryEraIsNeverTheEraAppendWritesIn: the readings history
// era (protocol.LogEraReadingsHistory, below zero) holds the readings from
// before the log. Append, AppendSeat, AppendDraw and Head read the live eras
// only (an era of 1 or more), so an upgraded Edge's first live row is era 1,
// id 1, however many history rows it holds, and the head is a live row.
func TestStationLog_AHistoryEraIsNeverTheEraAppendWritesIn(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	put(t, db, protocol.LogEraReadingsHistory, 5, protocol.LogKindReading, `{"at":"x"}`)
	put(t, db, protocol.LogEraReadingsHistory, 9, protocol.LogKindReading, `{"at":"x"}`)
	head, err := stationlog.Head(db.DB)
	testutil.MustNoErr(t, err, "the head of a log holding history only")
	if head != (stationlog.Ref{}) {
		t.Errorf("the head of a log holding history only is %+v, want none", head)
	}
	got := []stationlog.Ref{}
	ref, err := stationlog.Append(db.DB, protocol.LogKindStart, protocol.LogStartBody{Mark: "m", At: "t"})
	testutil.MustNoErr(t, err, "append")
	got = append(got, ref)
	ref, err = stationlog.AppendSeat(db.DB, stationlog.KindStop, 1, stationlog.Change{Seat: 1})
	testutil.MustNoErr(t, err, "append a seat row")
	got = append(got, ref)
	ref, err = stationlog.AppendDraw(db.DB, stationlog.Draw{Seat: 1})
	testutil.MustNoErr(t, err, "append a draw")
	got = append(got, ref)
	want := []stationlog.Ref{{Era: 1, ID: 1}, {Era: 1, ID: 2}, {Era: 1, ID: 3}}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("live row %d written at %+v, want %+v", i, got[i], want[i])
		}
	}
	head, err = stationlog.Head(db.DB)
	testutil.MustNoErr(t, err, "the head")
	if head != (stationlog.Ref{Era: 1, ID: 3}) {
		t.Errorf("the head is %+v, want era 1 id 3", head)
	}
}
