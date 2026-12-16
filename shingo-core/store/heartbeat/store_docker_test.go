//go:build docker

package heartbeat_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/heartbeat"
	"shingocore/store/stationlog"
)

// ticksIn is the ticks of station among evs with their time in [since,
// until], ascending: what ListEvents' old statement over the tick projection
// answered before the cells pages moved to Core's copy of the log, the
// agreement pin's old answer.
func ticksIn(evs []heartbeat.PartEvent, station string, since, until time.Time) []heartbeat.PartEvent {
	var out []heartbeat.PartEvent
	for _, e := range evs {
		if e.StationUID == station && !e.RecordedAt.Before(since) && !e.RecordedAt.After(until) {
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].RecordedAt.Before(out[j].RecordedAt) })
	return out
}

// TestListEvents_ReadsTheCopyAsTheTicks: ListEvents answers from Core's copy
// of each station's log as its old statement answered from the tick
// projection (ticksIn): the same events in the same order, the id aside, over a
// window with ticks at 1, 5, 10, 25 and 50% of it inside and outside each
// bound and on both bounds, an anomaly, two processes and another station. A
// station on the log is read from its own readings, and a closed era's rows
// from its close not at all, so the readings the Edge sent again in its next
// era count once.
func TestListEvents_ReadsTheCopyAsTheTicks(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	until := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
	since := until.Add(-8 * time.Hour)
	window := until.Sub(since)
	var evs []heartbeat.PartEvent
	add := func(station string, at time.Time, process int64, anomaly string) {
		n := int64(len(evs) + 1)
		evs = append(evs, heartbeat.PartEvent{StationUID: station, RecordedAt: at, EdgeSnapshotID: n, CountValue: 3 * n,
			Delta: 2, Anomaly: anomaly, ProcessID: process, StyleID: 9})
	}
	for _, pct := range []int{1, 5, 10, 25, 50} {
		m := window * time.Duration(pct) / 100
		add("cells.a", since.Add(m), 1, "")
		add("cells.a", until.Add(-m), 2, "")
		add("cells.a", since.Add(-m), 1, "")
		add("cells.a", until.Add(m), 1, "")
	}
	add("cells.a", since, 1, "reset")
	add("cells.a", until, 1, "jump")
	add("cells.b", since.Add(time.Hour), 1, "")
	testdb.SeedReadingsHistory(t, db.DB, evs)
	unkeyed := func(es []heartbeat.PartEvent) []heartbeat.PartEvent {
		for i := range es {
			es[i].ID, es[i].RecordedAt = 0, es[i].RecordedAt.UTC()
		}
		return es
	}
	want := unkeyed(ticksIn(evs, "cells.a", since, until))
	if len(want) != 12 {
		t.Fatalf("the window holds %d ticks, want 12 (an input this pin needs)", len(want))
	}
	got, err := heartbeat.ListEvents(db.DB, "cells.a", since, until)
	testutil.MustNoErr(t, err, "ListEvents")
	if got = unkeyed(got); !reflect.DeepEqual(got, want) {
		t.Errorf("ListEvents reads\n  %+v\nwhere the old statement reads\n  %+v", got, want)
	}

	// A live era's reading is the Edge's stationlog.Reading: a reporting
	// point's (point) or a station counter's (counter), written on every
	// counted read. Only a point's read that moved the count under a style is
	// a tick, as the old stream shipped (the Edge's
	// stationlog.HistoryShippable).
	row := func(era, id, value int64, shape string) {
		at := since.Add(time.Duration(value) * time.Minute).Format(protocol.LogTimeLayout)
		_, err := db.Exec(`INSERT INTO station_log (station_uid, era, id, kind, body) VALUES ('cells.logged', $1, $2,
			'reading', jsonb_build_object('process', 1, 'style', 9, 'value', $3::bigint, 'delta', 1, 'at', $4::text) || $5::jsonb)`,
			era, id, value, at, shape)
		testutil.MustNoErr(t, err, "a live reading")
	}
	const point = `{"point": 7}`
	for id := int64(1); id <= 10; id++ {
		row(1, id, id, point)
	}
	_, err = db.Exec(`INSERT INTO station_log_eras (station_uid, era, closed_before) VALUES ('cells.logged', 1, 6)`)
	testutil.MustNoErr(t, err, "close era 1 before row 6")
	for id := int64(1); id <= 5; id++ {
		row(2, id, id+5, point)
	}
	row(2, 6, 11, `{"counter": 3}`)
	row(2, 7, 12, `{"point": 7, "delta": 0}`)
	row(2, 8, 13, `{"point": 7, "style": 0}`)
	logged, err := heartbeat.ListEvents(db.DB, "cells.logged", since, until)
	testutil.MustNoErr(t, err, "ListEvents on the log")
	var values []int64
	for _, e := range logged {
		values = append(values, e.CountValue)
	}
	if !reflect.DeepEqual(values, []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}) {
		t.Errorf("a station on the log reads the values %v, want 1 to 10 once each: era 1 below its close, then era 2's "+
			"point reads that moved a count", values)
	}
}

// TestListEvents_AnEdgeThatStartsShippingCountsEachTickOnce: the two windows
// of an Edge starting to ship its log (D16). A tick it recorded after its log
// started (T0), shipped on the old stream before Core saw a log heartbeat, is
// in the readings history and in the live era, and counts once, from the live
// era. A tick the old binary recorded before T0 and shipped after that
// heartbeat arrives in the readings history by its snapshot id, twice, and
// counts once. Until Core holds the start row every history row counts.
func TestListEvents_AnEdgeThatStartsShippingCountsEachTickOnce(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	const station = "cells.ships"
	t0 := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Hour)
	since, until := t0.Add(-time.Hour), t0.Add(time.Hour)
	tick := func(snapshot int64, at time.Time) heartbeat.PartEvent {
		return heartbeat.PartEvent{StationUID: station, RecordedAt: at, EdgeSnapshotID: snapshot,
			CountValue: 10 * snapshot, Delta: 1, ProcessID: 1, StyleID: 9}
	}
	// held is the readings history Core holds of the station's old stream.
	held := func(evs ...heartbeat.PartEvent) { testdb.SeedReadingsHistory(t, db.DB, evs) }
	values := func() []int64 {
		evs, err := heartbeat.ListEvents(db.DB, station, since, until)
		testutil.MustNoErr(t, err, "ListEvents")
		var out []int64
		for _, e := range evs {
			out = append(out, e.CountValue)
		}
		return out
	}
	stamp := func(at time.Time) string { return at.Format(protocol.LogTimeLayout) }
	page := func(era, first int64, rows ...protocol.LogRow) {
		p := protocol.LogPage{Era: era, First: first}
		for _, r := range rows {
			b, err := json.Marshal(r)
			testutil.MustNoErr(t, err, "a row")
			p.Rows = append(p.Rows, b)
		}
		res, err := db.ApplyLogPage(stationlog.DecodePage(station, p), nil)
		testutil.MustNoErr(t, err, "apply the page")
		if len(res.Aside) != 0 {
			t.Fatalf("era %d page from %d: rows set aside %+v", era, first, res.Aside)
		}
	}
	reading := func(id, value int64, at time.Time) protocol.LogRow {
		return protocol.LogRow{ID: id, Kind: protocol.LogKindReading, Body: json.RawMessage(`{"process":1,"point":7,` +
			`"style":9,"value":` + fmt.Sprint(value) + `,"delta":1,"at":"` + stamp(at) + `"}`)}
	}

	held(tick(1, t0.Add(-30*time.Second)), tick(2, t0.Add(-20*time.Second)), tick(3, t0.Add(5*time.Second)))
	for _, q := range []string{`INSERT INTO edge_registry (station_uid, log_era) VALUES ($1, 1)`,
		`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 0)`} {
		_, err := db.Exec(q, station)
		testutil.MustNoErr(t, err, "the station's first log heartbeat")
	}
	if got := values(); !reflect.DeepEqual(got, []int64{10, 20, 30}) {
		t.Errorf("before Core holds the start row the cells read %v, want every history tick: 10 20 30", got)
	}
	page(1, 1, protocol.LogRow{ID: 1, Kind: protocol.LogKindStart, Body: json.RawMessage(`{"mark":"m1","at":"` + stamp(t0) + `"}`)},
		reading(2, 30, t0.Add(5*time.Second)), reading(3, 50, t0.Add(40*time.Second)))
	late := tick(4, t0.Add(-10*time.Second))
	for range 2 {
		page(protocol.LogEraReadingsHistory, 4, reading(4, late.CountValue, late.RecordedAt))
	}
	if got := values(); !reflect.DeepEqual(got, []int64{10, 20, 40, 30, 50}) {
		t.Errorf("an Edge that started shipping reads %v on the cells, want 10 20 40 30 50: each tick once, "+
			"the history's before the log start (T0-10s the late one) and the live era's from it", got)
	}
}
