//go:build docker

package www

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
)

// Characterization tests for handlers_inventory.go —
//   - handleInventory: renders /inventory (HTML)
//   - apiInventoryExport: GET /api/inventory/export streams an XLSX workbook

// --- handleInventory --------------------------------------------------------

// TestHandleInventory_RendersHTML pins the page-render path: the handler
// returns 200 with an HTML body containing the "Inventory" heading from
// inventory.html.
func TestHandleInventory_RendersHTML(t *testing.T) {
	t.Parallel()
	h, _ := testHandlersForPages(t)

	req := httptest.NewRequest(http.MethodGet, "/inventory", nil)
	rec := httptest.NewRecorder()
	h.handleInventory(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "<!DOCTYPE html>") {
		t.Errorf("expected HTML output, got prefix %q", body[:min(120, len(body))])
	}
	if !strings.Contains(body, "Inventory") {
		t.Errorf("expected 'Inventory' heading in body, not found; len=%d", len(body))
	}
}

// --- apiInventoryExport -----------------------------------------------------

// TestApiInventoryExport_ContentType pins the download headers: the handler
// should set Content-Type to the XLSX MIME and Content-Disposition to an
// attachment with filename "inventory.xlsx".
func TestApiInventoryExport_ContentType(t *testing.T) {
	t.Parallel()
	h, _ := testHandlers(t)

	rec := getPlain(t, h.apiInventoryExport, "/api/inventory/export")
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body size=%d", rec.Code, rec.Body.Len())
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.Contains(ct, "spreadsheetml.sheet") {
		t.Errorf("Content-Type: got %q, want .../spreadsheetml.sheet", ct)
	}
	cd := rec.Header().Get("Content-Disposition")
	if !strings.Contains(cd, "attachment") || !strings.Contains(cd, "inventory.xlsx") {
		t.Errorf("Content-Disposition: got %q", cd)
	}
}

// TestApiInventoryExport_BodyIsValidXLSX pins the body shape: it is a ZIP-like
// XLSX that excelize can re-open, with the expected Inventory sheet name and
// the expected header row.
func TestApiInventoryExport_BodyIsValidXLSX(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.StorageNode.ID, "BIN-EXPORT-1")

	rec := getPlain(t, h.apiInventoryExport, "/api/inventory/export")
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200", rec.Code)
	}

	// Re-open the workbook with excelize to pin the sheet shape.
	f, err := excelize.OpenReader(bytes.NewReader(rec.Body.Bytes()))
	testutil.MustNoErr(t, err, "open xlsx")
	defer f.Close()

	rows, err := f.GetRows("Inventory")
	testutil.MustNoErr(t, err, "get rows")
	if len(rows) < 1 {
		t.Fatalf("expected at least a header row, got %d", len(rows))
	}
	// Header row pinning: first column is "Group", bin-label is column E.
	want := []string{"Group", "Lane", "Node", "Zone", "Bin Label", "Bin Type", "Status"}
	for i, w := range want {
		if rows[0][i] != w {
			t.Errorf("header[%d]: got %q, want %q", i, rows[0][i], w)
		}
	}
	// The bin we seeded should appear in some data row under "Bin Label" (col E).
	foundBin := false
	for _, r := range rows[1:] {
		if len(r) >= 5 && r[4] == bin.Label {
			foundBin = true
		}
	}
	if !foundBin {
		t.Errorf("expected bin %q in exported rows, got %d rows", bin.Label, len(rows)-1)
	}
}

// --- cell helper ------------------------------------------------------------

// TestCellHelper pins the "A1"-style label generator used by the export path.
// This is a pure function but exported for the export code, so we lock it in.
func TestCellHelper(t *testing.T) {
	t.Parallel()
	cases := []struct {
		col  string
		row  int
		want string
	}{
		{"A", 1, "A1"},
		{"B", 2, "B2"},
		{"Z", 100, "Z100"},
	}
	for _, tc := range cases {
		if got := cell(tc.col, tc.row); got != tc.want {
			t.Errorf("cell(%q,%d): got %q, want %q", tc.col, tc.row, got, tc.want)
		}
	}
}

// The export's SECOND sheet had no assertion anywhere, which meant the whole
// lineside-bucket block could be moved, reordered or dropped without a test
// noticing. It ships in the same workbook operators open, so it gets the same
// header pinning the first sheet has.
func TestApiInventoryExport_LinesideBucketSheet(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)
	seedBucket(t, db, "STATION-EXP", sd.StorageNode.ID, "stranded", "PAY-EXP", 6)

	rec := getPlain(t, h.apiInventoryExport, "/api/inventory/export")
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200", rec.Code)
	}
	f, err := excelize.OpenReader(bytes.NewReader(rec.Body.Bytes()))
	testutil.MustNoErr(t, err, "open xlsx")
	defer f.Close()

	rows, err := f.GetRows("Lineside Buckets")
	testutil.MustNoErr(t, err, "the workbook has no \"Lineside Buckets\" sheet")
	if len(rows) < 1 {
		t.Fatal("lineside sheet has no header row")
	}
	want := []string{"Cell", "Process", "Station", "Node", "Zone", "Payload Code", "State", "Qty"}
	if len(rows[0]) != len(want) {
		t.Fatalf("lineside header has %d columns, want %d: %v", len(rows[0]), len(want), rows[0])
	}
	for i, w := range want {
		if rows[0][i] != w {
			t.Errorf("lineside header[%d]: got %q, want %q", i, rows[0][i], w)
		}
	}
	// A stranded row is labelled as the count anomaly it is.
	if len(rows) != 2 || len(rows[1]) < 7 || rows[1][6] != "count anomaly at cutover" {
		t.Errorf("lineside rows = %v, want one row whose State reads \"count anomaly at cutover\"", rows[1:])
	}
}

// --- the open report divergences -------------------------------------------

// TestOpenReportDivergences_ListsOnlyTheOpenEpisodes pins the read the
// dashboard's count anomalies take (InventoryService.OpenReportDivergences): an
// open report_divergence episode is listed by bin with its class, epoch, the
// two counts, its station, node and part and when it opened; a recovered one is
// not listed.
func TestOpenReportDivergences_ListsOnlyTheOpenEpisodes(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.LineNode.ID, "BIN-DIVERGE")
	for _, recovered := range []string{"NULL", "now()"} {
		_, err := db.Exec(`INSERT INTO bin_uop_exception
			(kind, bin_id, payload_code, actor, station_uid, occurred_at, op, recovered_at, detail)
			VALUES ('report_divergence', $1, $2, '', 'stn-page', now(), 'count', `+recovered+`,
			        jsonb_build_object('node', $3::text, 'edge_epoch', 4, 'core_epoch', 4,
			                           'edge_count', 10, 'core_count', 150))`,
			bin.ID, sd.Payload.Code, sd.LineNode.Name)
		testutil.MustNoErr(t, err, "seed divergence episode")
	}

	open, err := h.engine.InventoryService().OpenReportDivergences()
	testutil.MustNoErr(t, err, "open report divergences")
	raw, err := json.Marshal(open)
	testutil.MustNoErr(t, err, "encode")
	var list []map[string]any
	testutil.MustNoErr(t, json.Unmarshal(raw, &list), "decode")
	if len(list) != 1 {
		t.Fatalf("%d divergences listed, want 1 (the open one): %+v", len(list), list)
	}
	d := list[0]
	for key, want := range map[string]any{
		"class": "count", "bin_id": float64(bin.ID), "edge_epoch": float64(4),
		"edge_count": float64(10), "core_count": float64(150), "station": "stn-page",
		"node": sd.LineNode.Name, "payload_code": sd.Payload.Code,
	} {
		if d[key] != want {
			t.Errorf("%s = %v, want %v", key, d[key], want)
		}
	}
	if d["opened_at"] == nil || d["opened_at"] == "" {
		t.Error("opened_at is missing")
	}
}

// TestHandleInventory_PageShape pins the server-rendered parts of /inventory:
// its tab strip carries the one tab, active, and no Count history tab or link;
// two tables (supermarket positions, lines) with the doubt line above them, and
// none of what left the page, the Bins link included. The keeper's levels are
// on the Nodes page.
func TestHandleInventory_PageShape(t *testing.T) {
	t.Parallel()
	h, _ := testHandlersForPages(t)
	rec := httptest.NewRecorder()
	h.handleInventory(rec, httptest.NewRequest(http.MethodGet, "/inventory", nil))
	body := rec.Body.String()
	for _, want := range []string{`id="loop-doubt"`, `id="pos-body"`, `id="line-body"`, `id="loop-calc"`,
		`<a class="tab active" href="/inventory" aria-current="page">Inventory</a>`} {
		if !strings.Contains(body, want) {
			t.Errorf("/inventory has no %s", want)
		}
	}
	// Not on /inventory: the Count history tab, the KPI strip, the ledger
	// panels, the keeper's levels, the piles, the tick feed, the Cell column
	// and the consumption drill.
	for _, gone := range []string{
		"/inventory/count-history", "Count history",
		`id="inv-kpi"`, `class="ledger-row"`, `id="mg"`, "Lineside Buckets", `id="tick-feed"`,
		"<th>Cell</th>", `data-action="drillRange:14"`, "Consumption &amp; cover",
		"In-loop UoP against the UoP threshold", `id="loop-body"`, `href="/bins"`, `class="inv-title"`, "tab-btn",
	} {
		if strings.Contains(body, gone) {
			t.Errorf("%q is still on the inventory page", gone)
		}
	}
	rec = httptest.NewRecorder()
	h.handleNodes(rec, httptest.NewRequest(http.MethodGet, "/nodes", nil))
	if !strings.Contains(rec.Body.String(), `id="keeper-levels"`) {
		t.Error("the keeper's levels block is not on the Nodes page")
	}
}
