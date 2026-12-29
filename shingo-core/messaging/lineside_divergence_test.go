//go:build docker

package messaging

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
)

// The lineside report is a per-carrier checksum, compared on ingest. Each row
// names the carrier the Edge has bound at a seat (bin id, epoch), its count,
// and the highest delta seq the Edge had handed its outbox for that carrier
// generation. Core records a disagreement with its replica as a
// report_divergence episode in bin_uop_exception, recovered when a later report
// agrees. A count gap is a divergence only when Core has applied exactly as far
// as the row's flushed_seq (short of it is a delta in flight), or, on a row with
// a log head (log_era, log_id), when Core's applied log row is that head. The
// reports are JSON on purpose: it is what crosses the wire, and an Edge that
// predates the carrier keys sends the same shape without them.

// divergenceRig is one station, one consume seat Core knows about through the
// plant-claims mirror, and the handler under test.
type divergenceRig struct {
	t       *testing.T
	db      *store.DB
	svc     *CoreDataService
	station string
	seat    *nodes.Node
	at      time.Time
}

func newDivergenceRig(t *testing.T, tag string) *divergenceRig {
	t.Helper()
	db := testdb.Open(t)
	svc := newLinesideService(t, db)
	seat := &nodes.Node{Name: "ALN_DV_" + tag, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(seat), "create seat")
	// The plant-claims mirror says this seat is a consume seat of an active style.
	_, err := db.Exec(`INSERT INTO process_styles (process_id, style_id, config_gen, is_active)
		VALUES ($1, 'S1', 1, true)`, "PROC-DV-"+tag)
	testutil.MustNoErr(t, err, "seed active style")
	_, err = db.Exec(`INSERT INTO style_claims (process_id, style_id, core_node_name, role, swap_mode, payload_code)
		VALUES ($1, 'S1', $2, 'consume', 'manual_swap', 'PART-A')`, "PROC-DV-"+tag, seat.Name)
	testutil.MustNoErr(t, err, "seed consume claim")
	return &divergenceRig{
		t: t, db: db, svc: svc, station: "stn-dv-" + tag, seat: seat,
		at: time.Now().UTC().Truncate(time.Millisecond),
	}
}

// carrier puts a Core bin of payload at node with uop and returns its id and epoch.
func (r *divergenceRig) carrier(nodeID int64, label, payload string, uop int) (int64, int64) {
	r.t.Helper()
	b := testdb.CreateBinAtNode(r.t, r.db, payload, nodeID, label)
	_, err := r.db.Exec(`UPDATE bins SET uop_remaining=$1, status='staged' WHERE id=$2`, uop, b.ID)
	testutil.MustNoErr(r.t, err, "set carrier uop")
	var epoch int64
	testutil.MustNoErr(r.t, r.db.QueryRow(`SELECT delta_epoch FROM bins WHERE id=$1`, b.ID).Scan(&epoch), "read epoch")
	return b.ID, epoch
}

// lastSeq plants Core's dedup high-water mark for (station, bin, epoch).
func (r *divergenceRig) lastSeq(binID, epoch, seq int64) {
	r.t.Helper()
	_, err := r.db.Exec(`INSERT INTO inventory_delta_dedup (station_uid, scope_kind, scope_key, epoch, last_seq)
		VALUES ($1, 'bin', $2, $3, $4)
		ON CONFLICT (station_uid, scope_kind, scope_key, epoch) DO UPDATE SET last_seq = EXCLUDED.last_seq`,
		r.station, fmt.Sprint(binID), epoch, seq)
	testutil.MustNoErr(r.t, err, "plant dedup row")
}

// report delivers one report whose entries are given as JSON objects, stamped
// one minute after the previous report.
func (r *divergenceRig) report(entries ...string) {
	r.t.Helper()
	r.at = r.at.Add(time.Minute)
	body := fmt.Sprintf(`{"station":%q,"reported_at":%q,"entries":[`, r.station, r.at.Format(time.RFC3339Nano))
	for i, e := range entries {
		if i > 0 {
			body += ","
		}
		body += e
	}
	body += "]}"
	var rep protocol.LinesideLevelReport
	testutil.MustNoErr(r.t, json.Unmarshal([]byte(body), &rep), "decode report")
	r.svc.HandleLinesideLevelReport(linesideEnvelope(r.station), &rep)
}

// redeliver hands the handler the last report again, unchanged.
func (r *divergenceRig) redeliver(entries ...string) {
	r.t.Helper()
	r.at = r.at.Add(-time.Minute)
	r.report(entries...)
}

type openDivergence struct {
	class     string
	binID     sql.NullInt64
	node      string
	payload   string
	edgeCount sql.NullInt64
	coreCount sql.NullInt64
}

// open lists this station's open report_divergence episodes.
func (r *divergenceRig) open() []openDivergence {
	r.t.Helper()
	rows, err := r.db.Query(`SELECT op, bin_id, COALESCE(detail->>'node', ''), payload_code,
		       (detail->>'edge_count')::bigint, (detail->>'core_count')::bigint
		FROM bin_uop_exception
		WHERE kind = 'report_divergence' AND station_uid = $1 AND recovered_at IS NULL
		ORDER BY id`, r.station)
	testutil.MustNoErr(r.t, err, "list open divergences")
	defer rows.Close()
	var out []openDivergence
	for rows.Next() {
		var d openDivergence
		testutil.MustNoErr(r.t, rows.Scan(&d.class, &d.binID, &d.node, &d.payload, &d.edgeCount, &d.coreCount), "scan")
		out = append(out, d)
	}
	testutil.MustNoErr(r.t, rows.Err(), "rows")
	return out
}

// closed counts this station's recovered report_divergence episodes.
func (r *divergenceRig) closed() int {
	r.t.Helper()
	var n int
	testutil.MustNoErr(r.t, r.db.QueryRow(`SELECT count(*) FROM bin_uop_exception
		WHERE kind = 'report_divergence' AND station_uid = $1 AND recovered_at IS NOT NULL`, r.station).Scan(&n), "count closed")
	return n
}

func (r *divergenceRig) wantOne(class string, binID int64, edge, core int64) openDivergence {
	r.t.Helper()
	open := r.open()
	if len(open) != 1 {
		r.t.Fatalf("%d open report_divergence episode(s), want 1 (%s): %+v", len(open), class, open)
	}
	d := open[0]
	if d.class != class {
		r.t.Errorf("class = %q, want %q", d.class, class)
	}
	if binID != 0 && (!d.binID.Valid || d.binID.Int64 != binID) {
		r.t.Errorf("bin_id = %v, want %d", d.binID, binID)
	}
	if edge >= 0 && (!d.edgeCount.Valid || d.edgeCount.Int64 != edge) {
		r.t.Errorf("edge_count = %v, want %d", d.edgeCount, edge)
	}
	if core >= 0 && (!d.coreCount.Valid || d.coreCount.Int64 != core) {
		r.t.Errorf("core_count = %v, want %d", d.coreCount, core)
	}
	return d
}

func row(node, payload string, binID, epoch, flushed int64, binUOP, bucket int) string {
	return fmt.Sprintf(`{"core_node_name":%q,"payload_code":%q,"bin_count":1,"bin_uop":%d,"bucket_qty":%d,"bin_id":%d,"bin_epoch":%d,"flushed_seq":%d}`,
		node, payload, binUOP, bucket, binID, epoch, flushed)
}

// TestLinesideDivergence_SettledCountGapOpensOneEpisode pins that a settled
// count gap opens one episode, and it stays one across reports. Core holds
// 150; the Edge's bound carrier reads 10 with nothing flushed that Core has
// not applied.
func TestLinesideDivergence_SettledCountGapOpensOneEpisode(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "COUNT")
	bin, epoch := r.carrier(r.seat.ID, "BIN-DV-COUNT", "PART-A", 150)
	r.lastSeq(bin, epoch, 4)

	r.report(row(r.seat.Name, "PART-A", bin, epoch, 4, 10, 0))
	r.wantOne("count", bin, 10, 150)

	r.report(row(r.seat.Name, "PART-A", bin, epoch, 4, 9, 0))
	r.wantOne("count", bin, 10, 150)
}

// TestLinesideDivergence_InFlightGapOpensNothing pins that a gap with deltas
// still in flight is not a divergence: the Edge has flushed through seq 6 and
// Core has applied through 5, so the difference is the delta on the way. It is
// the rule that keeps the alarm quiet on a running line.
func TestLinesideDivergence_InFlightGapOpensNothing(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "INFLIGHT")
	bin, epoch := r.carrier(r.seat.ID, "BIN-DV-INFLIGHT", "PART-A", 150)
	r.lastSeq(bin, epoch, 5)

	r.report(row(r.seat.Name, "PART-A", bin, epoch, 6, 140, 0))
	if open := r.open(); len(open) != 0 {
		t.Errorf("opened %+v while the Edge's seq 6 had not reached Core (last_seq 5)", open)
	}
}

// TestLinesideDivergence_AgreementClosesTheEpisode pins that a later agreeing
// report closes the episode as recovered.
func TestLinesideDivergence_AgreementClosesTheEpisode(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "CLOSE")
	bin, epoch := r.carrier(r.seat.ID, "BIN-DV-CLOSE", "PART-A", 150)

	r.report(row(r.seat.Name, "PART-A", bin, epoch, 0, 10, 0))
	r.wantOne("count", bin, 10, 150)

	r.report(row(r.seat.Name, "PART-A", bin, epoch, 0, 150, 0))
	if open := r.open(); len(open) != 0 {
		t.Errorf("still open after an agreeing report: %+v", open)
	}
	if got := r.closed(); got != 1 {
		t.Errorf("%d recovered episode(s), want 1", got)
	}
}

// TestLinesideDivergence_EpochDiffers pins that an Edge counting under a
// retired generation is a divergence whatever the counts say: Core drops every
// delta it sends as stale.
func TestLinesideDivergence_EpochDiffers(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "EPOCH")
	bin, epoch := r.carrier(r.seat.ID, "BIN-DV-EPOCH", "PART-A", 150)
	_, err := r.db.Exec(`UPDATE bins SET delta_epoch = $1 WHERE id = $2`, epoch+1, bin)
	testutil.MustNoErr(t, err, "bump core epoch")

	r.report(row(r.seat.Name, "PART-A", bin, epoch, 0, 150, 0))
	r.wantOne("epoch", bin, 150, 150)
}

// TestLinesideDivergence_CarrierNotAtThatSeat pins a divergence where the
// Edge's bound carrier is one Core places elsewhere.
func TestLinesideDivergence_CarrierNotAtThatSeat(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "ELSEWHERE")
	other := &nodes.Node{Name: "STORE_DV_ELSEWHERE", Enabled: true}
	testutil.MustNoErr(t, r.db.CreateNode(other), "create other node")
	bin, epoch := r.carrier(other.ID, "BIN-DV-ELSEWHERE", "PART-A", 150)

	r.report(row(r.seat.Name, "PART-A", bin, epoch, 0, 150, 0))
	r.wantOne("not_at_seat", bin, 150, 150)
}

// TestLinesideDivergence_CoreCarrierTheEdgeHasNotBound pins a second Core
// carrier at a seat where the Edge has bound another: Core places two counted
// carriers at the station's seat, the Edge's row binds one of them and the
// counts agree, and the other is unbound_carrier. A Core carrier at a seat the
// Edge reports with nothing bound is empty_seat (closeout_test.go).
func TestLinesideDivergence_CoreCarrierTheEdgeHasNotBound(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "UNBOUND")
	boundBin, boundEpoch := r.carrier(r.seat.ID, "BIN-DV-BOUND", "PART-A", 90)
	bin, _ := r.carrier(r.seat.ID, "BIN-DV-UNBOUND", "PART-A", 150)

	r.report(row(r.seat.Name, "PART-A", boundBin, boundEpoch, 0, 90, 0))
	d := r.wantOne("unbound_carrier", bin, -1, 150)
	if d.edgeCount.Valid {
		t.Errorf("edge_count = %d, want none — the Edge has no row for this carrier", d.edgeCount.Int64)
	}
}

// TestLinesideDivergence_BucketDiffersFromItsMirror pins a divergence where the
// Edge's bucket disagrees with Core's mirror: lineside_buckets holds nothing
// for the seat's part and the Edge reports 40. The episode has no bin, which
// bin_uop_exception must be able to hold.
func TestLinesideDivergence_BucketDiffersFromItsMirror(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "BUCKET")

	r.report(fmt.Sprintf(`{"core_node_name":%q,"payload_code":"PART-A","bin_count":0,"bin_uop":0,"bucket_qty":40}`, r.seat.Name))
	d := r.wantOne("bucket", 0, 40, 0)
	if d.binID.Valid {
		t.Errorf("bin_id = %d on a bucket episode, want NULL", d.binID.Int64)
	}
	if d.node != r.seat.Name || d.payload != "PART-A" {
		t.Errorf("episode names %s/%s, want %s/PART-A", d.node, d.payload, r.seat.Name)
	}
}

// TestLinesideDivergence_OldEdgeRowComparesNoCarrier pins the mixed-version
// rule: an Edge that predates the carrier keys opens nothing about its
// carrier, as its bound row says a bin is there and cannot say which.
func TestLinesideDivergence_OldEdgeRowComparesNoCarrier(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "OLDEDGE")
	r.carrier(r.seat.ID, "BIN-DV-OLDEDGE", "PART-A", 150)

	r.report(fmt.Sprintf(`{"core_node_name":%q,"payload_code":"PART-A","bin_count":1,"bin_uop":10,"bucket_qty":0}`, r.seat.Name))
	if open := r.open(); len(open) != 0 {
		t.Errorf("an old Edge's unidentified carrier opened %+v", open)
	}
}

// TestLinesideDivergence_OlderReportChangesNothing pins that a redelivered or
// older report changes no episode: the upsert's latest-wins condition moves no
// row for it, and the check runs only for a report that moved one, so an
// hour-old report replayed after recovery does not reopen what a current one
// closed.
func TestLinesideDivergence_OlderReportChangesNothing(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "OLDER")
	bin, epoch := r.carrier(r.seat.ID, "BIN-DV-OLDER", "PART-A", 150)

	r.report(row(r.seat.Name, "PART-A", bin, epoch, 0, 10, 0))
	r.wantOne("count", bin, 10, 150)
	r.report(row(r.seat.Name, "PART-A", bin, epoch, 0, 150, 0))
	if got := r.closed(); got != 1 {
		t.Fatalf("%d recovered, want 1", got)
	}

	r.redeliver(row(r.seat.Name, "PART-A", bin, epoch, 0, 150, 0))
	r.at = r.at.Add(-2 * time.Minute)
	r.report(row(r.seat.Name, "PART-A", bin, epoch, 0, 10, 0))
	if open := r.open(); len(open) != 0 {
		t.Errorf("a replayed older report reopened %+v", open)
	}
}

func (r *divergenceRig) coreCount(binID int64) int {
	r.t.Helper()
	var n int
	testutil.MustNoErr(r.t, r.db.QueryRow(`SELECT uop_remaining FROM bins WHERE id=$1`, binID).Scan(&n), "read count")
	return n
}

// TestLinesideDivergence_PinEpisodeIsItsStations pins the episode readers as
// the next report and the Inventory page read them: OpenReportDivergenceKeys
// (the station's open episodes, which decide whether a report opens a new one)
// and ListOpenReportDivergences (each episode under its station). Two Edges
// report the same count gap on the same carrier: each opens its own episode, a
// re-report from the first keeps its one episode under the same id, and
// neither station's keys hold the other's. Red when the keys miss a station's
// episode (each report then opens a duplicate), find another station's, or the
// page lists an episode under anything but the station that reported it.
func TestLinesideDivergence_PinEpisodeIsItsStations(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "PINSTN")
	first, second := r.station, "stn-bbbb2222"
	bin, epoch := r.carrier(r.seat.ID, "BIN-DV-PINSTN", "PART-A", 150)

	report := func(station string, count int) {
		t.Helper()
		r.station = station
		r.lastSeq(bin, epoch, 4)
		r.report(row(r.seat.Name, "PART-A", bin, epoch, 4, count, 0))
	}
	keys := func(station string) map[string]int64 {
		t.Helper()
		k, err := r.db.OpenReportDivergenceKeys(station)
		testutil.MustNoErr(t, err, "open keys "+station)
		return k
	}

	report(first, 10)
	opened := keys(first)
	if len(opened) != 1 {
		t.Fatalf("%s's open episodes after its report = %v, want one", first, opened)
	}
	report(second, 10)
	report(first, 9)
	if got := keys(first); !reflect.DeepEqual(got, opened) {
		t.Errorf("%s's open episodes after a re-report = %v, want the same one, %v", first, got, opened)
	}
	theirs := keys(second)
	if len(theirs) != 1 {
		t.Fatalf("%s's open episodes = %v, want its own one", second, theirs)
	}
	for k, id := range theirs {
		if opened[k] == id {
			t.Errorf("%s's episode is %s's (id %d)", second, first, id)
		}
	}
	if got := keys("stn-nobody"); len(got) != 0 {
		t.Errorf("a station that never reported has open episodes %v", got)
	}

	list, err := r.db.ListOpenReportDivergences()
	testutil.MustNoErr(t, err, "list open divergences")
	byStation := map[string]int{}
	for _, d := range list {
		byStation[d.Station]++
	}
	if want := map[string]int{first: 1, second: 1}; !reflect.DeepEqual(byStation, want) {
		t.Errorf("the Inventory page lists episodes by station %v, want %v", byStation, want)
	}
}

// applied plants Core's applied row of the station's log (station_log_applied).
func (r *divergenceRig) applied(era, id int64) {
	r.t.Helper()
	_, err := r.db.Exec(`INSERT INTO station_log_applied (station_uid, era, applied_id) VALUES ($1, $2, $3)
		ON CONFLICT (station_uid) DO UPDATE SET era = EXCLUDED.era, applied_id = EXCLUDED.applied_id`,
		r.station, era, id)
	testutil.MustNoErr(r.t, err, "plant the applied row")
}

// headRow is row stating its count at the Edge's log head (era, id).
func headRow(node, payload string, binID, epoch, flushed int64, binUOP int, era, id int64) string {
	r := row(node, payload, binID, epoch, flushed, binUOP, 0)
	return r[:len(r)-1] + fmt.Sprintf(`,"log_era":%d,"log_id":%d}`, era, id)
}

// TestLinesideDivergence_ACountAtTheLogHeadIsJudgedAtCoresAppliedRow pins the
// count class for a row stating its count at the Edge's log head: with Core's
// applied row behind the head nothing opens, though last_seq equals the row's
// flushed_seq; once Core has applied that row the gap opens one episode; a
// later report Core has applied past agrees and is still not judged, so the
// episode stays open; one at Core's row that agrees closes it.
func TestLinesideDivergence_ACountAtTheLogHeadIsJudgedAtCoresAppliedRow(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "HEAD")
	bin, epoch := r.carrier(r.seat.ID, "BIN-DV-HEAD", "PART-A", 150)
	r.lastSeq(bin, epoch, 4)

	r.applied(1, 39)
	r.report(headRow(r.seat.Name, "PART-A", bin, epoch, 4, 10, 1, 40))
	if open := r.open(); len(open) != 0 {
		t.Fatalf("Core behind the head (applied 39, head 40): open %+v, want none", open)
	}

	r.applied(1, 40)
	r.report(headRow(r.seat.Name, "PART-A", bin, epoch, 4, 10, 1, 40))
	r.wantOne("count", bin, 10, 150)

	r.applied(1, 41)
	r.report(headRow(r.seat.Name, "PART-A", bin, epoch, 4, 150, 1, 40))
	r.wantOne("count", bin, 10, 150)
	if n := r.closed(); n != 0 {
		t.Errorf("an agreeing count at a head Core has passed closed %d episode(s), want none", n)
	}

	r.report(headRow(r.seat.Name, "PART-A", bin, epoch, 4, 150, 1, 41))
	if open, n := r.open(), r.closed(); len(open) != 0 || n != 1 {
		t.Errorf("an agreeing count at Core's row: open %+v, closed %d, want none open and one closed", open, n)
	}
}

// TestLinesideDivergence_ARowWithNoHeadIsJudgedAtItsFlushedSeq pins that an
// Edge stating its count at flushed_seq is judged as before whatever row Core
// has applied of the station's log: in flight opens nothing, settled opens one.
func TestLinesideDivergence_ARowWithNoHeadIsJudgedAtItsFlushedSeq(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "NOHEAD")
	bin, epoch := r.carrier(r.seat.ID, "BIN-DV-NOHEAD", "PART-A", 150)
	r.lastSeq(bin, epoch, 4)
	r.applied(1, 40)

	r.report(row(r.seat.Name, "PART-A", bin, epoch, 5, 10, 0))
	if open := r.open(); len(open) != 0 {
		t.Fatalf("in flight (flushed 5, last_seq 4): open %+v, want none", open)
	}
	r.report(row(r.seat.Name, "PART-A", bin, epoch, 4, 10, 0))
	r.wantOne("count", bin, 10, 150)
}
