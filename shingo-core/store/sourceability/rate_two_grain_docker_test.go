//go:build docker

package sourceability_test

import (
	"database/sql"
	"reflect"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/plantclaims"
	"shingocore/store/sourceability"
)

// The rate SQL itself (rate_grain_test.go holds the Compute half): these seed
// raw bin_uop_ledger rows of the shape the applier writes and prove the
// two-grain fold: which rows count, at which grain, and what lands in
// tte_samples.
//
// Every fixture uses a 30-minute window (1800s), the configured default, and
// seeds the ledger directly; what matters here is what the rate makes of the
// rows.

// seedRateDelta writes one bin_uop_delta ledger row, as the deleted delta
// applier wrote it, with its copy in the draws history
// (testdb.CopyDrawToHistory): reason on the
// column and in metadata, node_id nullable (a carrier standing nowhere writes
// NULL).
func seedRateDelta(t *testing.T, db *sql.DB, binID int64, nodeID any, payload, reason string, before, after int) {
	t.Helper()
	var id int64
	err := db.QueryRow(`INSERT INTO bin_uop_ledger
		(bin_id, before_uop, after_uop, op, source, payload_code, actor, station_uid, metadata, node_id, reason, applied_at)
		VALUES ($1, $2, $3, 'bin_uop_delta', 'test', $4, 'test', 'RATE-STN',
			jsonb_build_object('reason', $5::text, 'delta', $6::int, 'sequence_id', 1),
			$7, $5, NOW() - make_interval(secs => 60)) RETURNING id`,
		binID, before, after, payload, reason, after-before, nodeID).Scan(&id)
	testutil.MustNoErr(t, err, "seed delta row")
	testdb.CopyDrawToHistory(t, db, id)
}

// rateWorld is one test's plant: standard data, a second line node, one bin
// staged at each line, and SNF2/A claiming both lines for BIN-A. Seeded bins
// start with uop_remaining set by the caller (lineUOP reads bins at the node).
type rateWorld struct {
	db     *sql.DB
	sdb    *store.DB
	std    *testdb.StandardData
	line2  *int64
	bin1ID int64
	bin2ID int64
}

func setupRateWorld(t *testing.T, uop1, uop2 int) *rateWorld {
	t.Helper()
	sdb := testdb.Open(t)
	db := sdb.DB
	std := testdb.SetupStandardData(t, sdb)

	// A second line node so two cells can share a payload.
	var line2ID int64
	err := db.QueryRow(`INSERT INTO nodes (name, enabled, is_synthetic)
		VALUES ('RATE-LINE2', true, false) RETURNING id`).Scan(&line2ID)
	testutil.MustNoErr(t, err, "create line2")

	// A bin staged at each line (staged = claimed by nothing, standing at the
	// node; lineUOPByNode sums uop_remaining of bins at enabled nodes).
	bin1 := testdb.CreateBinAtNode(t, sdb, "BIN-A", std.StorageNode.ID, "rate-bin-1")
	if _, err := db.Exec(`UPDATE bins SET node_id=$2, uop_remaining=$3, payload_code='BIN-A', manifest_confirmed=true WHERE id=$1`,
		bin1.ID, std.LineNode.ID, uop1); err != nil {
		t.Fatalf("stage bin1: %v", err)
	}
	bin2 := testdb.CreateBinAtNode(t, sdb, "BIN-A", std.StorageNode.ID, "rate-bin-2")
	if _, err := db.Exec(`UPDATE bins SET node_id=$2, uop_remaining=$3, payload_code='BIN-A', manifest_confirmed=true WHERE id=$1`,
		bin2.ID, line2ID, uop2); err != nil {
		t.Fatalf("stage bin2: %v", err)
	}

	// Mirror: SNF2 style A claims BIN-A at both lines. IsActive is what makes
	// the pass a sampler: only the running style's lines get TTE samples.
	styles := []plantclaims.StyleRow{{ProcessID: "SNF2", StyleID: "A", IsActive: true}}
	claims := []plantclaims.ClaimRow{
		{ProcessID: "SNF2", StyleID: "A", CoreNodeName: std.LineNode.Name, PayloadCode: "BIN-A", Seq: 0},
		{ProcessID: "SNF2", StyleID: "A", CoreNodeName: "RATE-LINE2", PayloadCode: "BIN-A", Seq: 1},
	}
	testutil.MustNoErr(t, plantclaims.ReplaceProcess(db, "SNF2", styles, claims, 0), "seed mirror")

	return &rateWorld{db: db, sdb: sdb, std: std, line2: &line2ID, bin1ID: bin1.ID, bin2ID: bin2.ID}
}

// buildAndCompute runs the monitor's own path: BuildInputs over the 30-minute
// window, the running-style read beside it, then ComputeWithSamples for both
// the verdict and the recorded samples.
//
// The ActiveStyles read is separate, as in production (BuildInputs' doc says
// why): a caller that wants samples supplies the running style, as
// recomputeAll does, or pendingSamples returns nothing.
func buildAndCompute(t *testing.T, w *rateWorld) ([]sourceability.StyleState, []sourceability.TTESample) {
	t.Helper()
	in, err := sourceability.BuildInputs(w.db, 30*time.Minute)
	testutil.MustNoErr(t, err, "build inputs")
	in.ActiveStyles, err = sourceability.ActiveStyles(w.db)
	testutil.MustNoErr(t, err, "active styles")
	return sourceability.ComputeWithSamples(in, sourceability.Config{}, time.Now())
}

func sampleFor(t *testing.T, samples []sourceability.TTESample, node string) sourceability.TTESample {
	t.Helper()
	for _, s := range samples {
		if s.Line.NodeName == node {
			return s
		}
	}
	t.Fatalf("no sample for node %s in %+v", node, samples)
	return sourceability.TTESample{}
}

const w1800 = 1800.0 // window seconds; rates below are consumed/1800

// TestRate_CorrectionsAndCapturesLeaveTheRate pins the reason filter through
// the whole path: 12 consume ticks count, and a −200 operator correction and a
// −50 capture beside them do not, so the rate is 12/1800, not 262/1800.
func TestRate_CorrectionsAndCapturesLeaveTheRate(t *testing.T) {
	w := setupRateWorld(t, 120, 0)
	seedRateDelta(t, w.db, w.bin1ID, w.std.LineNode.ID, "BIN-A", "consume_tick", 112, 100) // 12 units in one row
	seedRateDelta(t, w.db, w.bin1ID, w.std.LineNode.ID, "BIN-A", "operator_correction", 200, 0)
	seedRateDelta(t, w.db, w.bin1ID, w.std.LineNode.ID, "BIN-A", "capture_reduction", 150, 100)

	_, samples := buildAndCompute(t, w)
	s := sampleFor(t, samples, w.std.LineNode.Name)
	if got := s.Line.RatePerSec; got < 12/w1800-1e-9 || got > 12/w1800+1e-9 {
		t.Errorf("rate = %v, want 12/1800 = %v (correction and capture must not count)", got, 12/w1800)
	}
	if wantSecs := 120 / (12 / w1800); s.Line.TimeToEmpty.Seconds() < wantSecs-0.5 || s.Line.TimeToEmpty.Seconds() > wantSecs+0.5 {
		t.Errorf("TTE = %v, want ~%vs", s.Line.TimeToEmpty, wantSecs)
	}
	if !s.Line.Known || s.Line.RateGrain != "node" {
		t.Errorf("line = %+v, want known at node grain", s.Line)
	}
}

// TestRate_TwoCellsTwoRatesPlusNullNodeRow pins the fold: LINE1 60 units,
// LINE2 180 units, one NULL-node row 30 units. The payload sum keeps all 270
// (a carrier standing nowhere is still consumption); each node's rate is its
// own 60 or 180; the NULL row joins no node.
func TestRate_TwoCellsTwoRatesPlusNullNodeRow(t *testing.T) {
	w := setupRateWorld(t, 120, 90)
	seedRateDelta(t, w.db, w.bin1ID, w.std.LineNode.ID, "BIN-A", "consume_tick", 60, 0)
	seedRateDelta(t, w.db, w.bin2ID, *w.line2, "BIN-A", "consume_tick", 180, 0)
	seedRateDelta(t, w.db, w.bin1ID, nil, "BIN-A", "consume_tick", 30, 0)

	_, samples := buildAndCompute(t, w)
	s1 := sampleFor(t, samples, w.std.LineNode.Name)
	s2 := sampleFor(t, samples, "RATE-LINE2")

	if got := s1.Line.RatePerSec; got < 60/w1800-1e-9 || got > 60/w1800+1e-9 {
		t.Errorf("LINE1 rate = %v, want 60/1800 (its own consumption only)", got)
	}
	if got := s2.Line.RatePerSec; got < 180/w1800-1e-9 || got > 180/w1800+1e-9 {
		t.Errorf("LINE2 rate = %v, want 180/1800 (its own consumption only)", got)
	}
	if s1.Line.RateGrain != "node" || s2.Line.RateGrain != "node" {
		t.Errorf("grains = %q/%q, want node/node", s1.Line.RateGrain, s2.Line.RateGrain)
	}
	// 120/0.03333 = 3600s; 90/0.1 = 900s.
	if s1.Line.TimeToEmpty != 3600*time.Second {
		t.Errorf("LINE1 TTE = %v, want 3600s", s1.Line.TimeToEmpty)
	}
	if s2.Line.TimeToEmpty != 900*time.Second {
		t.Errorf("LINE2 TTE = %v, want 900s", s2.Line.TimeToEmpty)
	}
}

// TestRate_ABFallthroughCountsPlantWideOnly pins the A/B rule: fallthrough rows
// are stamped on the inactive node (node_id from the bins row at apply time),
// so they count in the payload grain and in no node grain, since an
// under-count on the active node beats a wrong node.
func TestRate_ABFallthroughCountsPlantWideOnly(t *testing.T) {
	w := setupRateWorld(t, 120, 60)
	seedRateDelta(t, w.db, w.bin1ID, w.std.LineNode.ID, "BIN-A", "consume_tick", 60, 0)
	seedRateDelta(t, w.db, w.bin1ID, w.std.LineNode.ID, "BIN-A", "ab_fallthrough", 24, 0)

	_, samples := buildAndCompute(t, w)
	s := sampleFor(t, samples, w.std.LineNode.Name)

	// The node rate is the 60 consume_tick units ONLY: if the 24 fallthrough
	// units leaked into byNode, LINE1 would read 84/1800.
	if got := s.Line.RatePerSec; got < 60/w1800-1e-9 || got > 60/w1800+1e-9 {
		t.Errorf("LINE1 node rate = %v, want 60/1800 (fallthrough excluded from the node grain)", got)
	}
	// The payload grain keeps the 24: assert through the monitor's own fallback
	// — LINE2 has no rows, so its projection reads the plant-wide rate, which
	// must carry 84/1800, not 60/1800. That covers both grains in one Compute.
	s2 := sampleFor(t, samples, "RATE-LINE2")
	if got := s2.Line.RatePerSec; got < 84/w1800-1e-9 || got > 84/w1800+1e-9 {
		t.Errorf("LINE2 fallback rate = %v, want 84/1800 (fallthrough counted in the payload grain)", got)
	}
	if s2.Line.RateGrain != "payload" {
		t.Errorf("LINE2 grain = %q, want payload (no own rows)", s2.Line.RateGrain)
	}
}

// TestRate_FallbackGrainRecordedOnSample pins the sample's grain stamp through
// the writer: a node with no rows in the window gets the plant-wide rate and
// the row says "payload"; a node with its own rows says "node". The row is the
// forecast's evidence — scored wrong grain, wrong scrutiny.
func TestRate_FallbackGrainRecordedOnSample(t *testing.T) {
	w := setupRateWorld(t, 60, 60)
	// LINE1 has consume rows; LINE2 has none (changeover case).
	seedRateDelta(t, w.db, w.bin1ID, w.std.LineNode.ID, "BIN-A", "consume_tick", 60, 0)

	_, samples := buildAndCompute(t, w)
	testutil.MustNoErr(t, sourceability.RecordTTESamples(w.db, samples, sourceability.TTERetention), "record samples")

	rows, err := w.db.Query(`SELECT core_node_name, rate_per_sec, rate_grain, tte_seconds
		FROM tte_samples ORDER BY core_node_name`)
	testutil.MustNoErr(t, err, "read samples")
	defer rows.Close()
	got := map[string][3]float64{}
	grain := map[string]string{}
	for rows.Next() {
		var node string
		var r, tte float64
		var g string
		testutil.MustNoErr(t, rows.Scan(&node, &r, &g, &tte), "scan")
		got[node] = [3]float64{r, tte, 0}
		grain[node] = g
	}
	if g := grain[w.std.LineNode.Name]; g != "node" {
		t.Errorf("%s grain = %q, want node (own rows in window)", w.std.LineNode.Name, g)
	}
	if g := grain["RATE-LINE2"]; g != "payload" {
		t.Errorf("RATE-LINE2 grain = %q, want payload (no rows, plant-wide fallback)", g)
	}
	// LINE2's rate must be the plant-wide 60/1800, not zero.
	s2 := got["RATE-LINE2"]
	if s2[0] < 60/w1800-1e-9 || s2[0] > 60/w1800+1e-9 {
		t.Errorf("RATE-LINE2 rate = %v, want 60/1800 via fallback", s2[0])
	}
}

// TestRate_HonestCaseStable: a ledger of consume_tick rows alone computes each
// node's rate exactly, the grain column naming what it used. Two nodes, two
// payloads, no exotic rows.
func TestRate_HonestCaseStable(t *testing.T) {
	w := setupRateWorld(t, 120, 90)
	seedRateDelta(t, w.db, w.bin1ID, w.std.LineNode.ID, "BIN-A", "consume_tick", 60, 0)
	seedRateDelta(t, w.db, w.bin2ID, *w.line2, "BIN-A", "consume_tick", 180, 0)

	_, samples := buildAndCompute(t, w)
	s1 := sampleFor(t, samples, w.std.LineNode.Name)
	s2 := sampleFor(t, samples, "RATE-LINE2")
	// The fixture has two nodes on one payload (plant-wide 240/1800), so the
	// per-payload view exists; each node reads its own, exactly.
	if s1.Line.RatePerSec != 60/w1800 || s2.Line.RatePerSec != 180/w1800 {
		t.Errorf("rates = %v/%v, want 60/1800 and 180/1800", s1.Line.RatePerSec, s2.Line.RatePerSec)
	}
	if s1.Line.TimeToEmpty != 3600*time.Second || s2.Line.TimeToEmpty != 900*time.Second {
		t.Errorf("TTEs = %v/%v, want 3600s/900s", s1.Line.TimeToEmpty, s2.Line.TimeToEmpty)
	}
}

// TestRates_ProduceTicksAreTheirOwnRate: produce ticks are a rate of their own,
// read in the same statement; they fill the produce maps at both grains and
// move no consumption rate.
func TestRates_ProduceTicksAreTheirOwnRate(t *testing.T) {
	t.Parallel()
	w := setupRateWorld(t, 4, 0)
	seedRateDelta(t, w.db, w.bin1ID, w.std.LineNode.ID, "BIN-A", "produce_tick", 0, 360)
	seedRateDelta(t, w.db, w.bin2ID, *w.line2, "BIN-A", "consume_tick", 900, 0)
	in, err := sourceability.BuildInputs(w.db, 30*time.Minute)
	testutil.MustNoErr(t, err, "build inputs")
	line := plantclaims.ClaimRow{CoreNodeName: w.std.LineNode.Name, PayloadCode: "BIN-A"}
	if got := sourceability.ProduceLineRate(line, in); got != 0.2 {
		t.Errorf("produce rate at the line = %v, want 0.2 (360 over 1800 s)", got)
	}
	if got := in.ProduceRatePerSec["BIN-A"]; got != 0.2 {
		t.Errorf("produce rate for the payload = %v, want 0.2", got)
	}
	if got := in.RatePerSec["BIN-A"]; got != 0.5 {
		t.Errorf("consumption rate = %v, want 0.5 (the consume row alone)", got)
	}
	if got := sourceability.LineRate(line, in); got != 0.5 {
		t.Errorf("consumption at the producing line = %v, want the payload's 0.5 (no consumption rows at the node)", got)
	}
}

// ledgerRatesBefore is the rates' statement as it read the ledger before
// v202 (bin_uop_ledger's bin_uop_delta rows by their reason column), folded
// as consumptionRates folds: the agreement pin's old answer, keyed
// "consume|payload", "consume|node|payload", "produce|payload" and
// "produce|node|payload".
func ledgerRatesBefore(t *testing.T, db *sql.DB, window time.Duration) map[string]float64 {
	t.Helper()
	secs := window.Seconds()
	rows, err := db.Query(`
		SELECT l.payload_code, COALESCE(n.name, ''), l.reason, COALESCE(SUM(l.before_uop - l.after_uop), 0)
		FROM bin_uop_ledger l LEFT JOIN nodes n ON n.id = l.node_id
		WHERE l.op = 'bin_uop_delta' AND l.reason IN ('consume_tick','ab_fallthrough') AND l.after_uop < l.before_uop
		  AND l.payload_code <> '' AND l.applied_at >= NOW() - make_interval(secs => $1)
		GROUP BY l.payload_code, n.name, l.reason
		UNION ALL
		SELECT l.payload_code, COALESCE(n.name, ''), l.reason, COALESCE(SUM(l.after_uop - l.before_uop), 0)
		FROM bin_uop_ledger l LEFT JOIN nodes n ON n.id = l.node_id
		WHERE l.op = 'bin_uop_delta' AND l.reason = 'produce_tick' AND l.after_uop > l.before_uop
		  AND l.payload_code <> '' AND l.applied_at >= NOW() - make_interval(secs => $1)
		GROUP BY l.payload_code, n.name, l.reason`, secs)
	testutil.MustNoErr(t, err, "the old rates statement")
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var payload, node, reason string
		var units int64
		testutil.MustNoErr(t, rows.Scan(&payload, &node, &reason, &units), "scan")
		if units <= 0 {
			continue
		}
		kind := "consume"
		if reason == "produce_tick" {
			kind = "produce"
		}
		out[kind+"|"+payload] += float64(units) / secs
		if node != "" && reason != "ab_fallthrough" {
			out[kind+"|"+node+"|"+payload] += float64(units) / secs
		}
	}
	testutil.MustNoErr(t, rows.Err(), "rows")
	return out
}

// sourcingRates is the four rate maps sourcing reads (BuildInputs), keyed as
// ledgerRatesBefore keys them.
func sourcingRates(t *testing.T, db *sql.DB, window time.Duration) map[string]float64 {
	t.Helper()
	in, err := sourceability.BuildInputs(db, window)
	testutil.MustNoErr(t, err, "build inputs")
	out := map[string]float64{}
	for p, r := range in.RatePerSec {
		out["consume|"+p] = r
	}
	for k, r := range in.RatePerNode {
		out["consume|"+k.Node+"|"+k.Payload] = r
	}
	for p, r := range in.ProduceRatePerSec {
		out["produce|"+p] = r
	}
	for k, r := range in.ProduceRatePerNode {
		out["produce|"+k.Node+"|"+k.Payload] = r
	}
	return out
}

// TestRate_TheDayAfterAnInPlaceUpgradeAnswersAsTheDayBefore: the rates
// sourcing reads answer from the draws history as the old statement answered
// from the ledger: the day before the upgrade (v201), after v202 copies it,
// and after a day more through the delta applier's dual write, which this
// release deletes (testdb.CopyDrawToHistory). The day the station's Edge starts shipping its
// log, each copy is marked before_log false, a stroke the log holds and is
// read from (stationlog.DrawsSQL; the log's side is
// TestDraws_TheReadersReadTheSameBeforeAndAfterTheFlip), so the rates stand.
// Each day has rows at 1, 5, 10, 25 and 50% of the window inside it and
// outside it, every reason, a node and none, and a row with no part.
func TestRate_TheDayAfterAnInPlaceUpgradeAnswersAsTheDayBefore(t *testing.T) {
	t.Parallel()
	sdb, cfg := testdb.OpenWithConfig(t)
	db := sdb.DB
	testutil.MustNoErr(t, testdb.MigrateDownThrough(cfg, 202), "the day before: v201")
	line := map[string]int64{}
	for _, name := range []string{"UPG-A", "UPG-B"} {
		var id int64
		testutil.MustNoErr(t, db.QueryRow(`INSERT INTO nodes (name, enabled, is_synthetic) VALUES ($1, true, false)
			RETURNING id`, name).Scan(&id), "a line node")
		line[name] = id
	}
	const window = 30 * time.Minute
	seed := func(ago time.Duration, node any, payload, reason string, before, after int, dual bool) {
		var id int64
		testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_uop_ledger (bin_id, before_uop, after_uop, op, source,
			payload_code, station_uid, metadata, node_id, reason, applied_at)
			VALUES (7, $1, $2, 'bin_uop_delta', 'test', $3, 'UPG-STN', jsonb_build_object('reason', $4::text), $5, $4,
			NOW() - make_interval(secs => $6)) RETURNING id`, before, after, payload, reason, node, ago.Seconds()).
			Scan(&id), "a delta")
		if dual {
			testdb.CopyDrawToHistory(t, db, id)
		}
	}
	day := func(scale int, dual bool) {
		for i, pct := range []int{1, 5, 10, 25, 50} {
			in, out := window*time.Duration(100-pct)/100, window*time.Duration(100+pct)/100
			n := (i + 1) * scale
			seed(in, line["UPG-A"], "UPG-P1", "consume_tick", 100, 100-n, dual)
			seed(out, line["UPG-A"], "UPG-P1", "consume_tick", 100, 50, dual)
			seed(in, line["UPG-B"], "UPG-P1", "ab_fallthrough", 50, 50-n, dual)
			seed(in, line["UPG-B"], "UPG-P2", "produce_tick", 0, n, dual)
			seed(out, line["UPG-B"], "UPG-P2", "produce_tick", 0, 40, dual)
			seed(in, nil, "UPG-P2", "consume_tick", 90, 90-n, dual)
			seed(in, line["UPG-A"], "UPG-P1", "operator_correction", 100, 90, dual)
			seed(in, line["UPG-A"], "", "consume_tick", 10, 5, dual)
		}
	}
	day(1, false)
	before := ledgerRatesBefore(t, db, window)
	if len(before) != 5 {
		t.Fatalf("the day before the old statement reads %d rates, want 5 (an input this pin needs): %v", len(before), before)
	}
	up, err := store.Open(cfg)
	testutil.MustNoErr(t, err, "the upgrade: v202")
	t.Cleanup(func() { up.Close() })
	for _, d := range []string{"after the upgrade", "a day after it", "the day its Edge starts shipping"} {
		want := ledgerRatesBefore(t, db, window)
		switch d {
		case "a day after it":
			day(2, true)
			want = ledgerRatesBefore(t, db, window)
		case "the day its Edge starts shipping":
			_, err := db.Exec(`INSERT INTO station_log_applied (station_uid, era) VALUES ('UPG-STN', 1)`)
			testutil.MustNoErr(t, err, "Core holds a live era for the station")
			day(3, true)
			if reflect.DeepEqual(ledgerRatesBefore(t, db, window), want) {
				t.Fatalf("the ledger's rates did not move with the day's deltas (an input this pin needs)")
			}
		}
		got := sourcingRates(t, db, window)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s sourcing reads the rates\n  %v\nwhere the old statement reads, over the deltas Core "+
				"applied on the old stream,\n  %v", d, got, want)
		}
	}
}
