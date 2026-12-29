//go:build docker

package messaging

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
)

// sentCorrections is every log.correction on Core's outbox, in the order
// written, "station|kind|seat|node|cart|seat cart|count|era|as of" (a nil
// count is "-").
func sentCorrections(t *testing.T, db *store.DB) []string {
	t.Helper()
	rows, err := db.DB.Query(`SELECT payload FROM outbox WHERE msg_type = $1 ORDER BY id`,
		"data."+protocol.SubjectLogCorrection)
	testutil.MustNoErr(t, err, "read the outbox")
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var raw []byte
		testutil.MustNoErr(t, rows.Scan(&raw), "scan")
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(raw, &env), "decode the envelope")
		var data protocol.Data
		testutil.MustNoErr(t, env.DecodePayload(&data), "decode the data")
		var c protocol.LogCorrection
		testutil.MustNoErr(t, json.Unmarshal(data.Body, &c), "decode the correction")
		count := "-"
		if c.Count != nil {
			count = fmt.Sprint(*c.Count)
		}
		out = append(out, fmt.Sprintf("%s|%s|%d|%s|%d|%d|%s|%d|%d", env.Dst.Station, c.Kind, c.Seat, c.Node, c.Cart,
			c.SeatCart, count, c.AsOfEra, c.AsOf))
	}
	testutil.MustNoErr(t, rows.Err(), "read the outbox")
	return out
}

// TestLogCorrectionSender_SendsEachDueCorrectionOnce: of a station's
// corrections, the sender sends the held ones not yet sent whose row counts,
// each once, as log.correction to the station with what Core holds, a seat
// correction's seat cart among it. Core closed era 1 before row 4, so the one
// as of row 3 goes and those as of rows 4 and 5 do not; a listed one, one
// already sent and another station's do not. Sent again, it sends none. A
// sender with no topic sends none and says so.
func TestLogCorrectionSender_SendsEachDueCorrectionOnce(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const station, other = "edge-sender.line", "edge-sender-other.line"
	for _, q := range []string{
		`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 2, 1)`,
		`INSERT INTO station_log_eras (station_uid, era, closed_before, applied_id) VALUES ($1, 1, 4, 6)`,
		`INSERT INTO station_log_corrections (station_uid, seat, node, kind, cart, seat_cart, count, as_of_era, as_of,
			cause, state, sent_at) VALUES
			($1, 11, 'SYN-SEND', 'seat', 1, 9, NULL, 1, 3, 'below the close', 'held', NULL),
			($1, 11, 'SYN-SEND', 'seat', 2, 9, NULL, 1, 4, 'at the close', 'held', NULL),
			($1, NULL, 'SYN-SEND', 'count', 3, 0, 9, 1, 5, 'above the close', 'held', NULL),
			($1, 11, 'SYN-SEND', 'seat', 4, 9, NULL, 2, 1, 'listed', 'listed', NULL),
			($1, NULL, 'SYN-SEND', 'count', 5, 0, 9, 2, 1, 'sent', 'held', now()),
			($1, NULL, 'SYN-SEND', 'count', 6, 0, 8, 2, 1, 'due', 'held', NULL),
			('` + other + `', NULL, 'SYN-SEND', 'count', 7, 0, 8, 2, 1, 'another station''s', 'held', NULL)`,
	} {
		_, err := db.Exec(q, station)
		testutil.MustNoErr(t, err, q)
	}
	unwired := NewLogCorrectionSender(db, service.EpochAnnounce{})
	if n, err := unwired.Send(station); err == nil || n != 0 {
		t.Errorf("a sender with no topic sent %d (%v), want none and an error", n, err)
	}
	sender := NewLogCorrectionSender(db, service.EpochAnnounce{Topic: "shingo.dispatch", CoreStation: "core.test"})
	n, err := sender.Send(station)
	testutil.MustNoErr(t, err, "the send")
	want := []string{station + "|seat|11|SYN-SEND|1|9|-|1|3", station + "|count|0|SYN-SEND|6|0|8|2|1"}
	if got := sentCorrections(t, db); n != 2 || !reflect.DeepEqual(got, want) {
		t.Fatalf("the send sent %d: %q, want %q: held, not sent, and below its era's close", n, got, want)
	}
	n, err = sender.Send(station)
	testutil.MustNoErr(t, err, "the second send")
	if got := sentCorrections(t, db); n != 0 || !reflect.DeepEqual(got, want) {
		t.Errorf("sent again: %d more, the outbox holds %q; want none more", n, got)
	}
}

// correctionWorld is a seat node holding cart A, which Core lifted off it
// (stamps seq and seq+1), at station uid, which Core holds at era 1 by its
// heartbeat; and a page whose draw on A at the seat makes Core keep a seat
// correction to no cart (stationlog's judging).
func correctionWorld(t *testing.T, db *store.DB, uid, node string, seq int64) (*logStation, protocol.LogPage, int64) {
	t.Helper()
	bt := testdb.SetupStandardData(t, db).BinType.ID
	var nodeID, a int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name) VALUES ($1) RETURNING id`, node).Scan(&nodeID), "the seat")
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bins (bin_type_id, payload_code) VALUES ($1, 'PART-A') RETURNING id`,
		bt).Scan(&a), "cart A")
	_, err := db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
		VALUES ($1, $2, 'arrival', $3, $4, 1, 0)`, seq, a, nodeID, uid)
	testutil.MustNoErr(t, err, "A's arrival")
	_, err = db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, from_node_id, from_station_uid, from_era, from_applied)
		VALUES ($1, $2, 'lift', $3, $4, 1, 0)`, seq+1, a, nodeID, uid)
	testutil.MustNoErr(t, err, "A's lift")
	s := newLogStation(t, db, uid)
	s.beat(`{"log":{"era":1,"head":2,"starts":[{"id":1,"mark":"m-a"}]}}`)
	in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
		Parts: 1, CartPresent: true, CartPart: "PART-A", CartPartRecorded: true, Count: 10}
	draw, err := json.Marshal(map[string]any{"seat": 11, "node": node, "rule": protocol.CountRuleVersion, "in": in,
		"out": protocol.Stroke(in), "cart": a, "told": seq + 1})
	testutil.MustNoErr(t, err, "a draw")
	return s, protocol.LogPage{Era: 1, First: 1, Rows: []json.RawMessage{
		json.RawMessage(`{"id":1,"kind":"start","body":{"mark":"m-a"}}`),
		json.RawMessage(fmt.Sprintf(`{"id":2,"kind":"draw","body":%s}`, draw))}}, a
}

// TestLogCorrections_AStoredPageAndAHeartbeatSendWhatIsDue: a page whose
// draw makes Core keep a seat correction is sent it once its apply commits,
// with a sender wired (SetLogCorrectionSender); the same page again and the
// station's next heartbeat send nothing more. A station whose page came in
// with no sender keeps its correction due, and its next heartbeat that names
// its log sends it: the sweep. Two stations, so the outbox read holds both.
func TestLogCorrections_AStoredPageAndAHeartbeatSendWhatIsDue(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sender := NewLogCorrectionSender(db, service.EpochAnnounce{Topic: "shingo.dispatch", CoreStation: "core.test"})
	const beat = `{"log":{"era":1,"head":2,"starts":[{"id":1,"mark":"m-a"}]}}`

	paged, page, a := correctionWorld(t, db, "stn-corr-page", "CORR-PAGE-SEAT", 1101)
	paged.svc.SetLogCorrectionSender(sender)
	paged.svc.HandleLogPage(ticksEnv(paged.uid), &page)
	want := []string{fmt.Sprintf("stn-corr-page|seat|11|CORR-PAGE-SEAT|0|%d|-|1|2", a)}
	if got := sentCorrections(t, db); !reflect.DeepEqual(got, want) {
		t.Fatalf("after the stored page the outbox holds %q, want %q: its correction, sent after the commit", got, want)
	}
	paged.svc.HandleLogPage(ticksEnv(paged.uid), &page)
	paged.beat(beat)
	if got := sentCorrections(t, db); !reflect.DeepEqual(got, want) {
		t.Errorf("after the page again and a heartbeat the outbox holds %q, want %q: nothing more", got, want)
	}

	swept, page, b := correctionWorld(t, db, "stn-corr-beat", "CORR-BEAT-SEAT", 1201)
	swept.svc.HandleLogPage(ticksEnv(swept.uid), &page)
	if got := sentCorrections(t, db); !reflect.DeepEqual(got, want) {
		t.Fatalf("a page with no sender wired: the outbox holds %q, want %q", got, want)
	}
	swept.svc.SetLogCorrectionSender(sender)
	swept.beat(beat)
	want = append(want, fmt.Sprintf("stn-corr-beat|seat|11|CORR-BEAT-SEAT|0|%d|-|1|2", b))
	if got := sentCorrections(t, db); !reflect.DeepEqual(got, want) {
		t.Errorf("after the heartbeat the outbox holds %q, want %q: the correction the page left due", got, want)
	}
}
