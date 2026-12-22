// The station log from a real Edge to a real Core: the Edge's shipper
// (shingoedge/logship) sends its log rows as log.page, Core's tables apply
// them (shingocore/store/stationlog) and answer the heartbeat with the row
// they applied.
//
//go:build docker

package scenarios

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"shingo/integration/harness"
	"shingo/protocol"

	coreharness "shingocore/testharness"

	coreservice "shingocore/service"
	corestore "shingocore/store"
	coreplantclaims "shingocore/store/plantclaims"
	"shingoedge/config"
	edgeengine "shingoedge/engine"
	"shingoedge/logship"
	edgestore "shingoedge/store"
	"shingoedge/store/stationlog"
	edgeharness "shingoedge/testharness"
)

// logRig is a real Edge (its engine, store and log shipper) and a real Core
// (its tables, routing the heartbeat and the log's pages) on a bus. The
// shipper's pages go through the Edge's outbox, as the harness heartbeat
// does, so the bus carries both in order; production publishes pages direct.
// Nothing runs on its own: a test beats, ships and pumps.
type logRig struct {
	t       *testing.T
	station string
	coreDB  *corestore.DB
	core    *coreharness.Tables
	edgeDB  *edgestore.DB
	edge    *edgeharness.Edge
	ship    *logship.Shipper
	bus     *harness.Bus
	n       atomic.Int64 // rows the rig wrote, for their bodies
}

func newLogRig(t *testing.T, station string) *logRig {
	t.Helper()
	r := &logRig{t: t, station: station, coreDB: coreharness.OpenDB(t)}
	r.startCore()
	r.startEdge(edgeharness.OpenDB(t))
	return r
}

// startCore stands Core's tables up on the rig's database, as a Core started
// again on the same database is.
func (r *logRig) startCore() {
	r.core = coreharness.NewTables(r.t, r.coreDB, nil,
		coreharness.RoutesOnly(protocol.SubjectEdgeHeartbeat, protocol.SubjectLogPage))
	if r.edge != nil {
		r.wireBus()
	}
}

// startEdge starts an Edge engine and its shipper on db, as a restarted Edge
// starts on its file: the engine writes its start row, and the shipper's
// first pass walks the start rows so the heartbeat names the log.
func (r *logRig) startEdge(db *edgestore.DB) {
	r.t.Helper()
	if r.edge != nil {
		r.edge.Engine.Stop()
	}
	r.edgeDB = db
	eng := edgeengine.New(edgeengine.Config{AppConfig: &config.Config{StationUID: r.station}, DB: db,
		LogFunc: func(string, ...any) {}})
	eng.Start()
	r.t.Cleanup(eng.Stop)
	r.edge = edgeharness.WireEdge(r.t, eng, db, r.station)
	r.ship = shipLog(r.t, eng, db, r.station)
	r.wireBus()
}

// shipLog hands eng a shipper of its station log over db, as main.go does,
// and runs the shipper's first pass: the walk of the start rows, so the next
// heartbeat names the log (before it, Core's answer moves nothing). Its pages
// go through the Edge's outbox, as the harness heartbeat does, so a bus
// carries both in order and no page passes the heartbeat whose head is below
// it (logship.Shipper.Beat); production publishes pages direct. It sends
// nothing on its own: the cell calls ShipPending and pumps. A restarted Edge
// takes a new one, as a new run does.
func shipLog(t *testing.T, eng *edgeengine.Engine, db *edgestore.DB, station string) *logship.Shipper {
	t.Helper()
	ship := logship.New(db.DB, func(data []byte) error {
		_, err := db.EnqueueOutbox(data, protocol.SubjectLogPage)
		return err
	}, station)
	eng.SetStationLogShipper(ship)
	mustNil(t, ship.ShipPending(), "the shipper's walk")
	return ship
}

func (r *logRig) wireBus() {
	r.bus = harness.NewBus(r.t,
		harness.EdgeSide{EdgeStore: r.edgeDB, EdgeIngestor: r.edge.Ingestor},
		harness.CoreSide{CoreStore: r.coreDB, CoreIngestor: r.core.Ingestor})
}

// beat sends the Edge's heartbeat and lets Core's ack land.
func (r *logRig) beat() {
	r.t.Helper()
	mustNil(r.t, r.edge.Heartbeat(), "the heartbeat")
	r.bus.PumpAll()
}

// shipAll runs one pass of the shipper and lets its pages land.
func (r *logRig) shipAll() {
	r.t.Helper()
	mustNil(r.t, r.ship.ShipPending(), "a pass")
	r.bus.PumpAll()
}

// write appends n rows, of the kinds a seat and the link write.
func (r *logRig) write(n int) {
	r.t.Helper()
	for range n {
		i := r.n.Add(1)
		var err error
		if i%3 == 0 {
			_, err = stationlog.AppendSeat(r.edgeDB.DB, stationlog.KindStop, i, stationlog.Change{Seat: i, Reason: "rig"})
		} else {
			_, err = stationlog.Append(r.edgeDB.DB, stationlog.KindReading,
				stationlog.Reading{Process: 1, Style: 1, Value: i, Delta: 1, At: stationlog.Stamp(time.Now())})
		}
		mustNil(r.t, err, "a row")
	}
}

// logRow is a row as both sides are compared: its key, kind and decoded body.
type logRow struct {
	Era, ID int64
	Kind    string
	Body    any
}

func (l logRow) String() string { return fmt.Sprintf("%d/%d:%s", l.Era, l.ID, l.Kind) }

func scanLogRows(t *testing.T, rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close() error
}, err error) []logRow {
	t.Helper()
	mustNil(t, err, "read a log")
	defer rows.Close()
	var out []logRow
	for rows.Next() {
		var r logRow
		var body string
		mustNil(t, rows.Scan(&r.Era, &r.ID, &r.Kind, &body), "scan a log row")
		mustNil(t, json.Unmarshal([]byte(body), &r.Body), "decode a body")
		out = append(out, r)
	}
	mustNil(t, rows.Err(), "a log")
	return out
}

// edgeRows and coreRows are each side's log, in key order.
func (r *logRig) edgeRows() []logRow {
	r.t.Helper()
	rows, err := r.edgeDB.Query(`SELECT era, id, kind, body FROM station_log ORDER BY era, id`)
	return scanLogRows(r.t, rows, err)
}

func (r *logRig) coreRows() []logRow {
	r.t.Helper()
	rows, err := r.coreDB.Query(`SELECT era, id, kind, body::text FROM station_log WHERE station_uid = $1 ORDER BY era, id`, r.station)
	return scanLogRows(r.t, rows, err)
}

// assertCoreHoldsTheLog fails unless Core's copy is the Edge's log, row for
// row, and Core set nothing aside but want.
func (r *logRig) assertCoreHoldsTheLog(what string, wantAside int) {
	r.t.Helper()
	edge, core := r.edgeRows(), r.coreRows()
	if len(core) != len(edge) || !reflect.DeepEqual(core, edge) {
		r.t.Fatalf("%s: Core holds %d rows %v, the Edge %d %v", what, len(core), core, len(edge), edge)
	}
	var aside int
	mustNil(r.t, r.coreDB.QueryRow(`SELECT COUNT(*) FROM station_log_exceptions WHERE station_uid = $1`, r.station).Scan(&aside),
		"count the rows set aside")
	if aside != wantAside {
		r.t.Errorf("%s: Core set %d rows aside, want %d", what, aside, wantAside)
	}
}

// claimSeatWithCart has the rig's station claim node at Core as a consume seat
// of PART-A (as Core takes the station's plant.claims) and stands a new cart
// of PART-A, labelled label, there; it returns the cart's id.
func (r *logRig) claimSeatWithCart(node, label string) int64 {
	r.t.Helper()
	var nodeID int64
	mustNil(r.t, r.coreDB.QueryRow(`INSERT INTO nodes (name) VALUES ($1) RETURNING id`, node).Scan(&nodeID), "the seat's node")
	process, style := node+"-PROC", node+"-STYLE"
	_, err := r.coreDB.ReplacePlantClaimsFromStation(process, r.station,
		[]coreplantclaims.StyleRow{{ProcessID: process, StyleID: style, IsActive: true}},
		[]coreplantclaims.ClaimRow{{ProcessID: process, StyleID: style, CoreNodeName: node, Role: protocol.ClaimRoleConsume,
			SwapMode: protocol.SwapModeSequential, PayloadCode: "PART-A", UOPCapacity: 100}}, nil, 0)
	mustNil(r.t, err, "the station claims the seat")
	return coreharness.CreateBinAtNode(r.t, r.coreDB, "PART-A", nodeID, label).ID
}

// applied is Core's applied row for the rig's station, 0 for none.
func (r *logRig) applied() (n int64) {
	r.t.Helper()
	mustNil(r.t, r.coreDB.QueryRow(`SELECT COALESCE((SELECT applied_id FROM station_log_applied WHERE station_uid = $1), 0)`,
		r.station).Scan(&n), "Core's applied row")
	return n
}

// countRefused counts, from the call until Core restarts (startCore), each
// live log page Core takes off the bus that ends above its applied row and
// does not leave the applied row at its last: a page Core refused, or one
// that failed. Read it after a pump.
func (r *logRig) countRefused() *int {
	refused := new(int)
	inner := r.core.Ingestor.Dispatch
	r.core.Ingestor.Dispatch = func(env *protocol.Envelope) {
		var d protocol.Data
		var p protocol.LogPage
		page := env.DecodePayload(&d) == nil && d.Subject == protocol.SubjectLogPage && json.Unmarshal(d.Body, &p) == nil &&
			p.Era > 0
		before := r.applied()
		inner(env)
		if last := p.First + int64(len(p.Rows)) - 1; page && last > before && r.applied() != last {
			*refused++
		}
	}
	return refused
}

// liftStamp lifts cart off its node at Core (BinService.Lift, as a pickup
// does) and returns the era and the applied row the lift's placement records
// for the station whose seat the cart left.
func (r *logRig) liftStamp(cart int64) (era, at int64) {
	r.t.Helper()
	l, err := coreservice.NewBinService(r.coreDB, nil).Lift(cart, coreservice.PickupNotice{})
	mustNil(r.t, err, "the lift")
	if !l.Moved {
		r.t.Fatalf("the lift of cart %d moved nothing: no placement to read", cart)
	}
	mustNil(r.t, r.coreDB.QueryRow(`SELECT from_era, from_applied FROM bin_placements WHERE bin_id = $1 AND source = 'lift'`,
		cart).Scan(&era, &at), "the lift's placement")
	return era, at
}

// TestScenario_StationLog_EveryRowReachesCoreOnceInOrderAcrossACoreRestart: a
// real Edge's log reaches a real Core's copy through the wire, every row once
// and in order, in pages of the shipper's size, and goes on reaching it across
// a Core restart: the pages sent while Core was down wait on the wire and are
// applied when it is back, and a page Core failed (its fault seam rolls the
// page back) is sent again from the first ack after it, and applied once.
func TestScenario_StationLog_EveryRowReachesCoreOnceInOrderAcrossACoreRestart(t *testing.T) {
	t.Parallel()
	r := newLogRig(t, "edge.logship")
	r.write(logship.PageRows + 30) // two pages
	r.shipAll()
	if got := len(r.coreRows()); got != 0 {
		t.Fatalf("Core holds %d rows before any ack: the shipper sent before Core named the log", got)
	}
	r.beat()
	r.shipAll()
	r.assertCoreHoldsTheLog("after the first ack", 0)

	// Core goes down: rows are written and shipped into the wire, and wait.
	r.write(40)
	mustNil(t, r.ship.ShipPending(), "a pass while Core is down")
	r.startCore()
	r.bus.PumpAll()
	r.beat()
	r.assertCoreHoldsTheLog("after the Core restart", 0)

	// Core fails the next page: it rolls back, and the page after it is
	// refused (not at the applied row plus one).
	failed := 0
	r.core.Data.SetLogPageFault(func(string, int64, int64) error {
		if failed++; failed == 1 {
			return errors.New("the page rig's fault")
		}
		return nil
	})
	before := len(r.coreRows())
	r.write(5)
	r.shipAll()
	r.write(5)
	r.shipAll()
	if got := len(r.coreRows()); got != before {
		t.Fatalf("Core holds %d rows after a failed page and the one after it, want %d", got, before)
	}
	r.beat() // the first ack after them: Core is behind the rows sent before it
	r.shipAll()
	r.assertCoreHoldsTheLog("after the failed page was sent again", 0)
	if failed != 2 {
		t.Errorf("Core's fault seam saw %d pages reach the commit, want 2 (the failed one, then it again)", failed)
	}
}

// TestScenario_StationLog_ABadRowIsSetAsideAndTheRestGoOn: a row whose body
// Postgres refuses (a NUL in a string) is set aside at Core with the rows
// around it applied, and the rows after it go on arriving.
func TestScenario_StationLog_ABadRowIsSetAsideAndTheRestGoOn(t *testing.T) {
	t.Parallel()
	r := newLogRig(t, "edge.logbad")
	r.beat()
	r.write(3)
	_, err := stationlog.Append(r.edgeDB.DB, stationlog.KindCoreHeard, stationlog.Link{At: "bad\x00row"})
	mustNil(t, err, "the bad row")
	r.write(3)
	r.shipAll()
	r.write(2)
	r.shipAll()
	edge, core := r.edgeRows(), r.coreRows()
	if len(core) != len(edge)-1 || !reflect.DeepEqual(core[len(core)-1], edge[len(edge)-1]) {
		t.Fatalf("Core holds %v, want the Edge's %v less the bad row", core, edge)
	}
	var kind string
	mustNil(t, r.coreDB.QueryRow(`SELECT kind FROM station_log_exceptions WHERE station_uid = $1`, r.station).Scan(&kind),
		"the row set aside")
	if kind != string(stationlog.KindCoreHeard) {
		t.Errorf("Core set aside a %q row, want the core_heard row", kind)
	}
}

// TestScenario_StationLog_ARestoredEdgeRekeysAndShips: an Edge restored from a
// backup, with Core reachable, starts on a file behind Core's copy. Core
// closes the era at the restored file's own start row and names the next era;
// the Edge moves its rows from there into it and ships them, so Core's new era
// is the restored file's rows and its old era keeps what it held.
func TestScenario_StationLog_ARestoredEdgeRekeysAndShips(t *testing.T) {
	t.Parallel()
	r := newLogRig(t, "edge.logrestore")
	r.beat()
	r.write(10)
	r.shipAll()
	backup := filepath.Join(t.TempDir(), "backup.db")
	_, err := r.edgeDB.Exec(`VACUUM INTO ?`, backup)
	mustNil(t, err, "the backup")
	r.write(20)
	r.shipAll()
	r.assertCoreHoldsTheLog("before the restore", 0)
	era1 := r.coreRows()

	restored, err := edgestore.Open(backup)
	mustNil(t, err, "open the restored file")
	t.Cleanup(func() { restored.Close() })
	r.startEdge(restored)
	r.beat() // Core sees the file went back and names era 2
	r.shipAll()
	r.write(4)
	r.shipAll()
	r.beat()

	edge := r.edgeRows()
	var edgeEra2, coreEra1, coreEra2 []logRow
	for _, x := range edge {
		if x.Era == 2 {
			edgeEra2 = append(edgeEra2, x)
		}
	}
	for _, x := range r.coreRows() {
		if x.Era == 1 {
			coreEra1 = append(coreEra1, x)
		} else {
			coreEra2 = append(coreEra2, x)
		}
	}
	if len(edgeEra2) == 0 || edgeEra2[0].ID != 1 || edgeEra2[0].Kind != protocol.LogKindStart {
		t.Fatalf("the restored Edge's era 2 is %v, want its own start row first, at 1", edgeEra2)
	}
	if !reflect.DeepEqual(coreEra2, edgeEra2) {
		t.Errorf("Core's era 2 is %v, want the restored Edge's %v", coreEra2, edgeEra2)
	}
	if !reflect.DeepEqual(coreEra1, era1) {
		t.Errorf("Core's era 1 changed across the restore: %d rows, had %d", len(coreEra1), len(era1))
	}
	if st := r.ship.Status(); st.State != logship.StateShipping || st.Era != 2 || st.Behind != 0 {
		t.Errorf("after the re-key the status is %+v", st)
	}
}

// TestScenario_StationLog_ACoreRestoredToBeforeACloseGetsTheClosedErasRowsAgain:
// Core closes era 1 when the Edge, restored from a backup, starts on a file
// behind Core's copy, and the Edge moves its rows from there into era 2. Core
// is then restored to a backup of its station log taken before the close (era
// 1 at an earlier row, no era 2): it takes era 2 at row 0 and holds era 1 open
// at its restored row, and the Edge sends era 1's rows above it again, then
// era 2's, so Core's copy is the Edge's log row for row, with no hole.
func TestScenario_StationLog_ACoreRestoredToBeforeACloseGetsTheClosedErasRowsAgain(t *testing.T) {
	t.Parallel()
	r := newLogRig(t, "edge.logcorerestore")
	tables := []string{"station_log", "station_log_applied", "station_log_eras", "station_log_exceptions"}
	r.beat()
	r.write(10)
	r.shipAll()
	r.assertCoreHoldsTheLog("before Core's backup", 0)
	for _, tb := range tables { // Core's backup, of the station's log
		_, err := r.coreDB.Exec(fmt.Sprintf(`CREATE TABLE backup_%s AS SELECT * FROM %s WITH NO DATA`, tb, tb))
		mustNil(t, err, "back up "+tb)
		_, err = r.coreDB.Exec(fmt.Sprintf(`INSERT INTO backup_%s SELECT * FROM %s WHERE station_uid = $1`, tb, tb), r.station)
		mustNil(t, err, "back up "+tb)
	}
	r.write(10)
	r.shipAll()
	backup := filepath.Join(t.TempDir(), "backup.db")
	_, err := r.edgeDB.Exec(`VACUUM INTO ?`, backup)
	mustNil(t, err, "the Edge's backup")
	r.write(10)
	r.shipAll()
	r.assertCoreHoldsTheLog("before the Edge's restore", 0)

	restored, err := edgestore.Open(backup)
	mustNil(t, err, "open the Edge's restored file")
	t.Cleanup(func() { restored.Close() })
	r.startEdge(restored)
	r.beat() // Core sees the file went back, closes era 1 and names era 2
	r.shipAll()
	r.write(4)
	r.shipAll()
	r.beat()
	if st := r.ship.Status(); st.State != logship.StateShipping || st.Era != 2 || st.Behind != 0 {
		t.Fatalf("after the Edge's re-key the status is %+v, want shipping in era 2", st)
	}

	for _, tb := range tables { // Core restored from its backup
		_, err := r.coreDB.Exec(fmt.Sprintf(`DELETE FROM %s WHERE station_uid = $1`, tb), r.station)
		mustNil(t, err, "restore "+tb)
		_, err = r.coreDB.Exec(fmt.Sprintf(`INSERT INTO %s SELECT * FROM backup_%s`, tb, tb))
		mustNil(t, err, "restore "+tb)
	}
	r.startCore()
	r.beat() // Core takes era 2 at row 0 and names era 1 open at its restored row
	r.shipAll()
	r.beat() // the second answer at era 2's row 0: the Edge sends era 2 again
	r.shipAll()
	r.beat()
	r.assertCoreHoldsTheLog("after Core was restored to before the close", 0)
	if st := r.ship.Status(); st.State != logship.StateShipping || st.Era != 2 || st.Behind != 0 {
		t.Errorf("after Core's restore the status is %+v, want shipping in era 2, none behind", st)
	}
}

// TestScenario_StationLog_AnEdgeRestartedTwiceWhileCoreIsAwayShipsEveryRowOnce:
// with Core unreachable the Edge starts twice more on the same file, each start
// writing its start row, and sends nothing; when Core is back every row the
// three runs wrote reaches Core once, in order, in the one era.
func TestScenario_StationLog_AnEdgeRestartedTwiceWhileCoreIsAwayShipsEveryRowOnce(t *testing.T) {
	t.Parallel()
	r := newLogRig(t, "edge.logaway")
	r.beat()
	r.write(5)
	r.shipAll()
	r.assertCoreHoldsTheLog("before Core went away", 0)
	for range 2 { // Core away: nothing is pumped
		r.write(7)
		mustNil(t, r.edge.Heartbeat(), "a heartbeat into the wire")
		mustNil(t, r.ship.ShipPending(), "a pass with no answer")
		r.startEdge(r.edgeDB)
	}
	r.write(3)
	r.bus.PumpAll() // Core is back: the heartbeats waiting are answered
	r.beat()
	r.shipAll()
	r.assertCoreHoldsTheLog("after Core came back", 0)
	starts := 0
	for _, x := range r.coreRows() {
		if x.Kind == protocol.LogKindStart {
			starts++
		}
		if x.Era != 1 {
			t.Fatalf("Core holds row %v outside era 1: the restarts re-keyed", x)
		}
	}
	if starts != 3 {
		t.Errorf("Core holds %d start rows, want the three runs'", starts)
	}
}

// historyEdge is an Edge file upgraded from the release before the readings
// history: n snapshots of one point spread over the last hour, each moving
// the count by one; the old tick shipper's cursor at ticked. It
// returns the upgraded store and each snapshot's time as v71 writes it.
func historyEdge(t *testing.T, n, ticked int64) (*edgestore.DB, map[int64]string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "edge.db")
	born, err := edgestore.Open(path)
	mustNil(t, err, "a born Edge file")
	v := born.AppliedSchemaVersion()
	mustNil(t, born.Close(), "close the born file")
	for ; v >= 71; v-- { // to the release before the readings history
		mustNil(t, edgestore.MigrateDown(path, v), "migrate down")
	}
	raw, err := sql.Open("sqlite", path)
	mustNil(t, err, "open the old file")
	now := time.Now().UTC().Truncate(time.Millisecond)
	read := map[int64]string{}
	for _, q := range []string{
		`INSERT INTO processes (id, name) VALUES (1, 'PROC-HIST')`,
		`INSERT INTO styles (id, process_id, name) VALUES (1, 1, 'STYLE-HIST')`,
		`INSERT INTO reporting_points (id, style_id, plc_name, tag_name) VALUES (11, 1, 'PLC-HIST', 'Count')`,
		fmt.Sprintf(`INSERT INTO production_tick_cursor (id, last_id) VALUES (1, %d)`, ticked),
	} {
		_, err := raw.Exec(q)
		mustNil(t, err, q)
	}
	for id := int64(1); id <= n; id++ {
		at := now.Add(-time.Duration(n+1-id) * time.Hour / time.Duration(n+1)).Truncate(time.Millisecond)
		read[id] = stationlog.Stamp(at)
		_, err := raw.Exec(`INSERT INTO counter_snapshots (id, reporting_point_id, count_value, delta, operator_confirmed,
			recorded_at, recorded_ms, process_id, style_id, catid) VALUES (?, 11, ?, 1, 1, ?, ?, 1, 1, '')`,
			id, 100+id, at.Format("2006-01-02 15:04:05"), at.UnixMilli())
		mustNil(t, err, "a snapshot")
	}
	mustNil(t, raw.Close(), "close the old file")
	db, err := edgestore.Open(path) // the upgrade: v71 copies the snapshots
	mustNil(t, err, "the upgrade")
	t.Cleanup(func() { db.Close() })
	return db, read
}

// consumeTicks is Core's readings history of the old Edge's production ticks
// for ids, as its deleted tick handler stored them for a station still on the
// old stream: each at its snapshot id, a body with no point, which tells it
// from the Edge's.
func consumeTicks(t *testing.T, r *logRig, ids []int64, read map[int64]string) {
	t.Helper()
	for _, id := range ids {
		at, err := time.Parse(stationlog.TimeLayout, read[id])
		mustNil(t, err, "a snapshot's time")
		_, err = r.coreDB.Exec(`INSERT INTO station_log (station_uid, era, id, kind, body, applied_at)
			VALUES ($1, $2, $3, $4, jsonb_build_object('process', 1, 'style', 1, 'value', $5::bigint, 'delta', 1,
			'at', $6::text), $7)`, r.station, protocol.LogEraReadingsHistory, id, protocol.LogKindReading, 100+id,
			read[id], at)
		mustNil(t, err, "Core's copy of a tick")
	}
}

// coreHistory is Core's readings history for the rig's station: each row as
// id:held (Core's own copy of a tick it consumed, no point) or id:read (the
// Edge's row, with the time it was read), in id order.
func coreHistory(t *testing.T, r *logRig, read map[int64]string) []string {
	t.Helper()
	var got []string
	for _, x := range r.coreRows() {
		if x.Era != protocol.LogEraReadingsHistory {
			continue
		}
		body, _ := x.Body.(map[string]any)
		_, point := body["point"]
		switch {
		case !point:
			got = append(got, fmt.Sprintf("%d:held", x.ID))
		case body["at"] == read[x.ID]:
			got = append(got, fmt.Sprintf("%d:read", x.ID))
		default:
			got = append(got, fmt.Sprintf("%d:%v", x.ID, x.Body))
		}
	}
	return got
}

// TestScenario_StationLog_TheWholeKeptHistoryReachesCoreOnce pins R2 (STOPS
// CS9): an Edge upgraded from the old stream keeps 12 snapshots; its tick
// shipper's cursor says it published 1-8, but Core consumed only 1-5 (a drain
// is not a consume) and holds them in its readings history (era -1, keyed by
// snapshot id). After the upgrade every kept snapshot reaches Core's era -1
// once: 6-8, published and never consumed, and 9-12, never published, arrive
// with the time each was read (decision D16); 1-5 stay as Core holds them, not
// doubled and not overwritten.
func TestScenario_StationLog_TheWholeKeptHistoryReachesCoreOnce(t *testing.T) {
	t.Parallel()
	db, read := historyEdge(t, 12, 8)
	r := &logRig{t: t, station: "edge.loghistory", coreDB: coreharness.OpenDB(t)}
	r.startCore()
	consumeTicks(t, r, []int64{1, 2, 3, 4, 5}, read)
	r.startEdge(db)
	r.beat()
	for range 5 {
		r.shipAll()
	}
	want := "1:held 2:held 3:held 4:held 5:held 6:read 7:read 8:read 9:read 10:read 11:read 12:read"
	if got := strings.Join(coreHistory(t, r, read), " "); got != want {
		t.Errorf("Core's readings history is\n%s\nwant\n%s\n(each kept snapshot once: those Core held as it held them, "+
			"the rest with the time each was read)", got, want)
	}
}

// TestScenario_StationLog_TheNewestHistoryReachesCoreFirst pins the history's
// order (decision D24): the rows Core can lack are the newest, the ticks the
// old Edge published just before the upgrade and Core never consumed. With the
// history three pages long and Core holding all but its newest 10 rows, the
// first history ring brings those 10 to Core, and no older row; the rest of
// the history then goes once, and Core keeps the rows it held.
func TestScenario_StationLog_TheNewestHistoryReachesCoreFirst(t *testing.T) {
	t.Parallel()
	n := int64(3 * logship.PageRows)
	db, read := historyEdge(t, n, n)
	r := &logRig{t: t, station: "edge.lognewest", coreDB: coreharness.OpenDB(t)}
	r.startCore()
	consumed := make([]int64, 0, n-10)
	for id := int64(1); id <= n-10; id++ {
		consumed = append(consumed, id)
	}
	consumeTicks(t, r, consumed, read)
	r.startEdge(db)
	r.beat()
	r.shipAll() // the first history ring
	reads := func() (ids []string) {
		for _, x := range coreHistory(t, r, read) {
			if !strings.HasSuffix(x, ":held") {
				ids = append(ids, x)
			}
		}
		return ids
	}
	var want []string
	for id := n - 9; id <= n; id++ {
		want = append(want, fmt.Sprintf("%d:read", id))
	}
	if got := strings.Join(reads(), " "); got != strings.Join(want, " ") {
		t.Errorf("after the first history ring Core holds from the Edge %q, want its newest 10 rows %q: the rows Core "+
			"lacks are the newest, and an idle Edge rings once a heartbeat", got, strings.Join(want, " "))
	}
	for range 5 {
		r.shipAll()
	}
	h := coreHistory(t, r, read)
	if int64(len(h)) != n || strings.Join(reads(), " ") != strings.Join(want, " ") {
		t.Errorf("once the history is done Core holds %d of its %d rows, from the Edge %d (want the newest 10)",
			len(h), n, len(reads()))
	}
}

// TestScenario_StationLog_ALiveReadingReachesCoreWhileTheHistoryShips pins
// R2's yield (STOPS CS9): with the readings history three pages long, a
// reading the poll writes after the history has started to go reaches Core's
// copy on the next pass, while Core still lacks the history's last rows; and
// the history then finishes.
func TestScenario_StationLog_ALiveReadingReachesCoreWhileTheHistoryShips(t *testing.T) {
	t.Parallel()
	n := int64(3 * logship.PageRows)
	db, _ := historyEdge(t, n, n)
	r := &logRig{t: t, station: "edge.logyield", coreDB: coreharness.OpenDB(t)}
	r.startCore()
	r.startEdge(db)
	r.beat()
	r.shipAll()
	history := func() int {
		var k int
		mustNil(t, r.coreDB.QueryRow(`SELECT COUNT(*) FROM station_log WHERE station_uid = $1 AND era = $2`,
			r.station, protocol.LogEraReadingsHistory).Scan(&k), "count Core's history")
		return k
	}
	if k := history(); k == 0 {
		t.Fatalf("Core holds no history row after the first pass: the history has not started")
	}
	r.write(1) // a reading, mid-history
	r.shipAll()
	var live int
	mustNil(t, r.coreDB.QueryRow(`SELECT COUNT(*) FROM station_log WHERE station_uid = $1 AND era > 0
		AND kind = 'reading' AND (body->>'value')::bigint = 1`, r.station).Scan(&live), "find the live reading")
	if k := history(); live != 1 || k >= int(n) {
		t.Errorf("after the next pass Core holds the live reading %d times and %d of the history's %d rows: "+
			"want the reading once while the history is still going (a live count waits behind one history page "+
			"at most, never the whole history)", live, k, n)
	}
	for range 4 {
		r.shipAll()
	}
	if k := history(); k != int(n) {
		t.Errorf("Core holds %d of the history's %d rows once it is done", k, n)
	}
}

// TestScenario_StationLog_ACoreThatDoesNotNameTheLogGetsNothing: Core's ack
// with the log taken out stands in for an older Core: the Edge counts and
// keeps its log, sends none of it, and its status says counts are not
// reaching Core.
func TestScenario_StationLog_ACoreThatDoesNotNameTheLogGetsNothing(t *testing.T) {
	t.Parallel()
	r := newLogRig(t, "edge.logold")
	r.bus.RewriteCoreToEdge(withoutAckLog(t))
	r.beat()
	r.write(5)
	r.shipAll()
	r.beat()
	if got := len(r.coreRows()); got != 0 {
		t.Errorf("Core holds %d rows from an Edge whose Core did not name the log", got)
	}
	if got := len(r.edgeRows()); got < 5 {
		t.Errorf("the Edge's log holds %d rows, want the 5 written and more", got)
	}
	if st := r.ship.Status(); st.State != logship.StateNotNamed {
		t.Errorf("the status is %+v, want %s", st, logship.StateNotNamed)
	}
}

// TestScenario_StationLog_ACleanStopUpgradeCountsEveryStrokeOnce: an Edge on
// the old stream stops cleanly. Cart X's generation 3 has a net of -40, of
// which Core applied -30 (the last 10 are the final flush, unsent); cart Y's
// -45 Core applied whole. The upgrade's migration (store migration v72)
// carries both nets in its cutover row, and Core adds what it lacks once: X
// counts each of its 40 strokes once (70 to 60), Y gets nothing (55). A second
// start on the file writes no second cutover row and moves no count. Not
// covered: a killed Edge loses its accumulator's unflushed window, which never
// reached the net. Strokes after the cutover count from the log's draws
// (TestCount_EachDrawAboveTheCutoverCountsOnce).
func TestScenario_StationLog_ACleanStopUpgradeCountsEveryStrokeOnce(t *testing.T) {
	t.Parallel()
	r := &logRig{t: t, station: "edge.logupgrade", coreDB: coreharness.OpenDB(t)}
	r.startCore()
	var binType int64
	mustNil(t, r.coreDB.QueryRow(`INSERT INTO bin_types (code, description) VALUES ('UPGRADE', 'the upgrade pin')
		RETURNING id`).Scan(&binType), "a bin type")
	cart := func(count, epoch, applied int64) int64 {
		var id int64
		mustNil(t, r.coreDB.QueryRow(`INSERT INTO bins (bin_type_id, payload_code, uop_remaining, delta_epoch)
			VALUES ($1, 'PART-A', $2, $3) RETURNING id`, binType, count, epoch).Scan(&id), "a cart")
		_, err := r.coreDB.Exec(`INSERT INTO inventory_delta_dedup (station_uid, scope_kind, scope_key, epoch, last_seq, applied_net)
			VALUES ($1, 'bin', $2, $3, 6, $4)`, r.station, fmt.Sprint(id), epoch, applied)
		mustNil(t, err, "its old-stream scope at Core")
		return id
	}
	x, y := cart(70, 3, -30), cart(55, 1, -45)
	path := v71Edge(t, [3]int64{x, 3, -40}, [3]int64{y, 1, -45})
	count := func(id int64) (n int64) {
		mustNil(t, r.coreDB.QueryRow(`SELECT uop_remaining FROM bins WHERE id = $1`, id).Scan(&n), "a count")
		return n
	}
	for start := 1; start <= 2; start++ {
		db, err := edgestore.Open(path)
		mustNil(t, err, "the upgraded Edge's start")
		t.Cleanup(func() { db.Close() })
		r.startEdge(db)
		r.beat()
		r.shipAll()
		r.beat()
		r.assertCoreHoldsTheLog(fmt.Sprintf("after start %d", start), 0)
		cutovers := 0
		for _, row := range r.coreRows() {
			if row.Kind == string(stationlog.KindCutover) {
				cutovers++
			}
		}
		if cutovers != 1 || count(x) != 60 || count(y) != 55 {
			t.Errorf("after start %d: %d cutover rows at Core, X %d, Y %d; want 1, 60, 55", start, cutovers, count(x), count(y))
		}
	}
}

// v71Edge is an Edge file at store migration v71, the release before the
// cutover, holding the old stream's bin scopes ({cart, epoch, net} each).
func v71Edge(t *testing.T, scopes ...[3]int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "edge.db")
	db, err := edgestore.Open(path)
	mustNil(t, err, "a new Edge file")
	var top int
	mustNil(t, db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&top), "its version")
	db.Close()
	for v := top; v > 71; v-- {
		mustNil(t, edgestore.MigrateDown(path, v), fmt.Sprintf("migrate down %d", v))
	}
	raw, err := sql.Open("sqlite", path)
	mustNil(t, err, "open the v71 file")
	defer raw.Close()
	for _, s := range scopes {
		_, err := raw.Exec(`INSERT INTO inventory_delta_seq (scope_kind, scope_key, epoch, next_seq, net, updated_at)
			VALUES ('bin', ?, ?, 6, ?, datetime('now'))`, fmt.Sprint(s[0]), s[1], s[2])
		mustNil(t, err, "an old-stream scope")
	}
	return path
}

// withoutAckLog takes the log out of every heartbeat ack, as a Core before the
// log sends it, still naming the heartbeat it answers (every Core's ack does,
// and the Edge takes no other).
func withoutAckLog(t *testing.T) func([]byte) []byte {
	return func(raw []byte) []byte {
		var env protocol.Envelope
		if json.Unmarshal(raw, &env) != nil {
			return raw
		}
		var d protocol.Data
		if env.DecodePayload(&d) != nil || d.Subject != protocol.SubjectEdgeHeartbeatAck {
			return raw
		}
		var ack protocol.EdgeHeartbeatAck
		mustNil(t, json.Unmarshal(d.Body, &ack), "decode the ack")
		ack.Log = nil
		out, err := protocol.NewDataReply(d.Subject, env.Src, env.Dst, env.CorID, &ack)
		mustNil(t, err, "rebuild the ack")
		data, err := out.Encode()
		mustNil(t, err, "encode the ack")
		return data
	}
}

// TestScenario_StationLog_StaleAnswersAfterAnInboundStallRefuseAtMostOnePage:
// the Edge's inbound reader stalls while its outbound runs: Core's answers to
// two heartbeats, both at the row Core had applied then, wait unread while
// Core applies the rows shipped since. Released late, each answer rings a pass
// with a row written before it; the second, at the same row below the cursor,
// sends the log again from that stale row, over Core's applied row. Core takes
// that page from its new rows: at the end of the release Core holds the Edge's
// log, a lift at the station's seat is stamped at the Edge's head, and at most
// one page is refused (rows above Core's applied row that leave it below the
// page's last) across the release and the passes and heartbeats after it.
func TestScenario_StationLog_StaleAnswersAfterAnInboundStallRefuseAtMostOnePage(t *testing.T) {
	t.Parallel()
	r := newLogRig(t, "edge.logstall")
	cart := r.claimSeatWithCart("STALL-SEAT", "STALL-CART")
	refused := r.countRefused()
	r.beat()
	r.write(10)
	r.shipAll()
	r.beat()
	r.assertCoreHoldsTheLog("before the stall", 0)

	var held [][]byte
	r.bus.RewriteCoreToEdge(func(raw []byte) []byte {
		var env protocol.Envelope
		var d protocol.Data
		if json.Unmarshal(raw, &env) == nil && env.DecodePayload(&d) == nil && d.Subject == protocol.SubjectEdgeHeartbeatAck {
			held = append(held, raw)
			return []byte("held") // a header the Edge's reader cannot read: dropped
		}
		return raw
	})
	r.beat()
	r.beat()
	r.write(5)
	r.shipAll()
	if len(held) != 2 {
		t.Fatalf("the stall held %d answers, want the two heartbeats'", len(held))
	}
	r.bus.RewriteCoreToEdge(nil)
	for _, raw := range held {
		r.edge.Ingestor.HandleRaw(raw)
		r.write(1)
		r.shipAll()
	}
	edge := r.edgeRows()
	head := edge[len(edge)-1].ID
	if got := len(r.coreRows()); got != len(edge) || r.applied() != head {
		t.Errorf("at the end of the release Core holds %d rows applied to row %d, the Edge %d to row %d: the page sent "+
			"again from the stale row did not apply from its new rows", got, r.applied(), len(edge), head)
	}
	if era, at := r.liftStamp(cart); era != 1 || at != head {
		t.Errorf("the lift at the end of the release is stamped at era %d row %d, want the Edge's head, era 1 row %d", era, at,
			head)
	}
	for range 3 {
		r.write(1)
		r.shipAll()
		r.beat()
	}
	if *refused > 1 {
		t.Errorf("Core refused %d pages across the release and the passes after it, want at most one", *refused)
	}
	r.assertCoreHoldsTheLog("after the passes and heartbeats", 0)
}

// TestScenario_StationLog_AFailedPageIsSentAgainOnTheFirstAnswerAfterIt: Core
// fails a page (its fault seam rolls it back) and refuses the page the Edge
// sends behind it (a gap). The first heartbeat after them is answered at
// Core's row before the failed page, below the rows the Edge had sent when it
// beat, so the Edge sends the log again from that row: after that one answer
// and one pass Core holds the Edge's log to its head, a lift at the station's
// seat is stamped at the head, and across it and the passes and heartbeats
// after, Core refuses no page but the failed one and the one behind it.
func TestScenario_StationLog_AFailedPageIsSentAgainOnTheFirstAnswerAfterIt(t *testing.T) {
	t.Parallel()
	r := newLogRig(t, "edge.logfault")
	cart := r.claimSeatWithCart("FAULT-SEAT", "FAULT-CART")
	r.beat()
	r.write(10)
	r.shipAll()
	r.beat()
	r.assertCoreHoldsTheLog("before the failed page", 0)

	before, refused, faults := r.applied(), r.countRefused(), 0
	r.core.Data.SetLogPageFault(func(string, int64, int64) error {
		if faults++; faults == 1 {
			return errors.New("the page rig's fault")
		}
		return nil
	})
	r.write(5)
	r.shipAll()
	if faults != 1 || r.applied() != before {
		t.Fatalf("the fault seam saw %d pages and Core holds the log to row %d, want one page failed at row %d", faults,
			r.applied(), before)
	}
	r.write(5)
	r.shipAll() // behind the failed page: a gap
	r.beat()    // the first answer after them
	r.shipAll() // one pass
	edge := r.edgeRows()
	head := edge[len(edge)-1].ID
	if got := len(r.coreRows()); got != len(edge) || r.applied() != head {
		t.Errorf("one answer and one pass after the failed page Core holds %d rows applied to row %d, the Edge %d to "+
			"row %d: the first answer after the failure did not send the log again from Core's row", got, r.applied(),
			len(edge), head)
	}
	if era, at := r.liftStamp(cart); era != 1 || at != head {
		t.Errorf("the lift after the failed page is stamped at era %d row %d, want the Edge's head, era 1 row %d", era, at,
			head)
	}
	for range 3 {
		r.write(1)
		r.shipAll()
		r.beat()
	}
	if *refused > 2 {
		t.Errorf("Core refused %d pages across the failure and the passes and heartbeats after it, want at most two: "+
			"the failed page and the one sent behind it", *refused)
	}
	r.assertCoreHoldsTheLog("after the passes and heartbeats", 0)
}
