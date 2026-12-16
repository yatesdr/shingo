//go:build docker

package messaging

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/store/audit"
)

// Cycle time's attribution of a stroke, through the divergence rig, the
// strokes counted from each station's log through the real door
// (HandleLogPage).

// TestCycleTime_PinACycleIsTheSendingStations pins the station the cycle-time
// page attributes each stroke to (audit.ListCycleEvents, the read
// AuditService makes, keyed by domain.BuildCycleSeries): the station of the
// log page's envelope, taken through the real door (HandleLogPage); the rows
// name no station. Two Edges tick two carriers at one seat. Red when a stroke
// is attributed to anything but its envelope's station (the read taking a
// column the station has left), or when a station's strokes are lost.
func TestCycleTime_PinACycleIsTheSendingStations(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "CYCLE")
	since := time.Now().Add(-time.Hour)
	first, second := r.station, "stn-bbbb2222"
	binA, _ := r.carrier(r.seat.ID, "BIN-DV-CYCLE-A", "PART-A", 150)
	binB, _ := r.carrier(r.seat.ID, "BIN-DV-CYCLE-B", "PART-A", 150)
	landed := map[int64]int64{binA: 700, binB: 701}
	// land puts bin at the seat for station: a later landing at the seat is
	// the cart the seat's strokes count on, so each station's strokes follow
	// its own carrier's landing.
	land := func(station string, bin int64) {
		t.Helper()
		_, err := r.db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, 1, 0)`, station)
		testutil.MustNoErr(t, err, "the station at era 1")
		_, err = r.db.Exec(`INSERT INTO bin_placements (seq, bin_id, source, to_node_id, to_station_uid, to_era, to_applied)
			VALUES ($1, $2, 'arrival', $3, $4, 1, 0)`, landed[bin], bin, r.seat.ID, station)
		testutil.MustNoErr(t, err, "the carrier's landing")
	}
	tick := func(station string, bin, id int64) {
		t.Helper()
		in := protocol.StrokeInput{CountSettings: protocol.CountSettings{Role: protocol.ClaimRoleConsume}, Part: "PART-A",
			Parts: 1, CartPresent: true, CartPart: "PART-A", CartPartRecorded: true}
		body, err := json.Marshal(map[string]any{"seat": 1, "node": r.seat.Name, "rule": protocol.CountRuleVersion,
			"in": in, "out": protocol.Stroke(in), "cart": bin, "told": landed[bin]})
		testutil.MustNoErr(t, err, "a row body")
		row, err := json.Marshal(protocol.LogRow{ID: id, Kind: "draw", Body: body})
		testutil.MustNoErr(t, err, "a row")
		r.svc.HandleLogPage(linesideEnvelope(station), &protocol.LogPage{Era: 1, First: id, Rows: []json.RawMessage{row}})
	}
	land(first, binA)
	for id := int64(1); id <= 3; id++ {
		tick(first, binA, id)
	}
	land(second, binB)
	for id := int64(1); id <= 2; id++ {
		tick(second, binB, id)
	}
	if got := r.coreCount(binA) + r.coreCount(binB); got != 295 {
		t.Fatalf("fixture: Core reads %d on the two carriers, want 295 (every stroke counted)", got)
	}
	events, _, err := audit.ListCycleEvents(r.db.DB, since, 500)
	testutil.MustNoErr(t, err, "list cycle events")
	got := map[string]int{}
	for _, e := range events {
		got[e.Station]++
	}
	if want := map[string]int{first: 3, second: 2}; !reflect.DeepEqual(got, want) {
		t.Errorf("cycle ticks by station = %v, want %v", got, want)
	}
	series, unattributable := domain.BuildCycleSeries(events)
	gaps := map[string]int{}
	for _, s := range series {
		gaps[s.Key.Station] = len(s.Gaps)
	}
	if want := map[string]int{first: 2, second: 1}; !reflect.DeepEqual(gaps, want) || unattributable != 0 {
		t.Errorf("cycle series gaps by station = %v (unattributable %d), want %v and none", gaps, unattributable, want)
	}
}
