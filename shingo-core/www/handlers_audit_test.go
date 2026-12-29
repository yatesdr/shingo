//go:build docker

package www

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store/audit"
	"shingocore/store/stationlog"
)

// Audit endpoint tests. Each endpoint round-trips a real
// bin_uop_ledger row through the JSON shape so a future column rename
// surfaces here, not at a dashboard.

// TestApiAuditBinTimeline pins the per-bin endpoint: every audit row
// for a given bin id, newest first.
func TestApiAuditBinTimeline(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-AUDIT-1")

	router := chi.NewRouter()
	router.Get("/api/audit/bin/{id}", h.apiAuditBinTimeline)

	for i := 0; i < 2; i++ {
		v := i * 5
		if err := audit.AppendBinUOP(db.DB, bin.ID, &v, v+1,
			audit.OpReleasedPartial, "test", nil, sd.Payload.Code, "OPERATOR-AB", audit.BinUOPContext{}); err != nil {
			t.Fatalf("seed audit %d: %v", i, err)
		}
	}

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/audit/bin/%d", bin.ID), nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var rows []audit.BinUOPRow
	testutil.MustNoErr(t, json.NewDecoder(rec.Body).Decode(&rows), "decode")
	if len(rows) < 2 {
		t.Errorf("rows = %d, want >= 2", len(rows))
	}
	for _, r := range rows {
		if r.BinID != bin.ID {
			t.Errorf("row BinID = %d, want %d", r.BinID, bin.ID)
		}
	}
}

// TestApiAuditBinTimeline_BadID pins the parse-error branch.
func TestApiAuditBinTimeline_BadID(t *testing.T) {
	t.Parallel()
	h, _ := testHandlers(t)
	router := chi.NewRouter()
	router.Get("/api/audit/bin/{id}", h.apiAuditBinTimeline)

	req := httptest.NewRequest(http.MethodGet, "/api/audit/bin/abc", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad-id status = %d, want 400", rec.Code)
	}
}

// TestApiAuditEnrichmentColumns pins the keystone step-2 analytics columns
// (node_id / station / loader_id) round-tripping through INSERT + SELECT + scan +
// JSON. loader_id is a PLAIN value (no FK) stamped at event time, so an arbitrary id
// is legitimate — that is exactly the property that lets it survive a loader archive.
func TestApiAuditEnrichmentColumns(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-ENRICH-1")

	router := chi.NewRouter()
	router.Get("/api/audit/bin/{id}", h.apiAuditBinTimeline)

	nodeID := sd.StorageNode.ID
	loaderID := int64(4242)
	v := 12
	testutil.MustNoErr(t, audit.AppendBinUOP(db.DB, bin.ID, &v, 6,
		audit.OpSetForProduction, "test", nil, sd.Payload.Code, "OP-ENRICH",
		audit.BinUOPContext{NodeID: &nodeID, LoaderID: &loaderID, StationUID: "ST-ENRICH"}), "seed enriched audit")

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/audit/bin/%d", bin.ID), nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var rows []audit.BinUOPRow
	testutil.MustNoErr(t, json.NewDecoder(rec.Body).Decode(&rows), "decode")
	if len(rows) == 0 {
		t.Fatal("no audit rows")
	}
	r := rows[0]
	if r.NodeID == nil || *r.NodeID != nodeID {
		t.Errorf("NodeID = %v, want %d", r.NodeID, nodeID)
	}
	if r.LoaderID == nil || *r.LoaderID != loaderID {
		t.Errorf("LoaderID = %v, want %d", r.LoaderID, loaderID)
	}
	if r.StationUID != "ST-ENRICH" {
		t.Errorf("Station = %q, want ST-ENRICH", r.StationUID)
	}
}

// TestApiAuditDiscrepancies_ThePartsASplitTookAsUsedAreNotMissing: three
// bins released under their count at 400 (released_underpack, 400 to 0), each
// at a RELEASE row of a station's log. A catch-up's split took 300 of the
// first's as used and all 400 of the second's (service.RecordCatchUpAbsorbedTx,
// naming the release's row); the third had no split. The discrepancy list
// shows the first at 100 missing (100 to 0, catch_up_used 300), not the
// second, and the third at its 400. The final-fixes brief's step 7: each
// showed 400 missing. The record says where they went: the first's timeline
// leads with the split's row, at its count, naming the release's row, and
// the FIFO date's carrier rows read past it to the release.
func TestApiAuditDiscrepancies_ThePartsASplitTookAsUsedAreNotMissing(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)
	router := chi.NewRouter()
	router.Get("/api/audit/discrepancies", h.apiAuditDiscrepancies)
	const station = "edge-split-missing.line"
	var released []int64
	for i, used := range []int{300, 400, 0} {
		bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, fmt.Sprintf("BIN-SPLIT-%d", i))
		released = append(released, bin.ID)
		before, row := 400, int64(2+10*i)
		tx, err := db.Begin()
		testutil.MustNoErr(t, err, "begin")
		testutil.MustNoErr(t, audit.AppendBinUOP(tx, bin.ID, &before, 0, audit.OpReleasedUnderpack, "test", nil,
			sd.Payload.Code, "operator", audit.BinUOPContext{Log: &audit.LogAnchor{Station: station, Era: 1, ID: row}}),
			"the release under its count, in one transaction as the release writes it")
		testutil.MustNoErr(t, tx.Commit(), "commit")
		if used == 0 {
			continue
		}
		tx, err = db.Begin()
		testutil.MustNoErr(t, err, "begin")
		testutil.MustNoErr(t, service.RecordCatchUpAbsorbedTx(tx, stationlog.Absorption{Station: station, Era: 1,
			ID: row + 1, Node: "SPLIT-SEAT", Bin: bin.ID, Parts: used, Release: row, Rest: 0}), "the split's record")
		testutil.MustNoErr(t, tx.Commit(), "commit")
	}

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/audit/discrepancies", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var rows []audit.BinUOPRow
	testutil.MustNoErr(t, json.NewDecoder(rec.Body).Decode(&rows), "decode")
	got := map[int64]string{}
	for _, r := range rows {
		used := ""
		if r.Metadata != nil {
			var m struct {
				Used *int `json:"catch_up_used"`
			}
			if json.Unmarshal([]byte(*r.Metadata), &m) == nil && m.Used != nil {
				used = fmt.Sprintf(" used %d", *m.Used)
			}
		}
		got[r.BinID] = fmt.Sprintf("%s %d->%d%s", r.Op, *r.BeforeUOP, *r.AfterUOP, used)
	}
	for i, want := range []string{"released_underpack 100->0 used 300", "", "released_underpack 400->0"} {
		if got[released[i]] != want {
			t.Errorf("bin %d (split took %v): the discrepancy list shows %q, want %q", i, []int{300, 400, 0}[i],
				got[released[i]], want)
		}
	}

	timeline, err := audit.ListBinUOPByBin(db.DB, released[0], 1, 0)
	testutil.MustNoErr(t, err, "the first bin's timeline")
	if len(timeline) != 1 || timeline[0].Op != audit.OpCatchUpAbsorbed || timeline[0].Metadata == nil ||
		*timeline[0].BeforeUOP != *timeline[0].AfterUOP || timeline[0].StationUID != station {
		t.Fatalf("the first bin's timeline leads with %+v, want the split's row at the bin's count", timeline)
	}
	var meta map[string]any
	testutil.MustNoErr(t, json.Unmarshal([]byte(*timeline[0].Metadata), &meta), "the split's metadata")
	if meta["release_row"] != float64(2) || meta["parts"] != float64(300) || meta["row"] != float64(3) {
		t.Errorf("the split's row says %v, want release_row 2, parts 300, row 3", meta)
	}
	carrier, err := audit.RecentCarrierRows(db.DB, released[0], 1)
	testutil.MustNoErr(t, err, "the FIFO date's carrier rows")
	if len(carrier) != 1 || carrier[0].Op != audit.OpReleasedUnderpack {
		t.Errorf("the FIFO date's newest carrier row is %+v, want the release, read past the split's row", carrier)
	}
}
