package www

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/engine/changeover"
	"shingoedge/store"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// ═══════════════════════════════════════════════════════════════════════
// Test router — mirrors the routes from router.go for the operator-
// station family of handlers (station CRUD, process-node CRUD, operator
// actions, bin ops, changeover actions, station claims). Routes
// unrelated to that family are omitted.
// ═══════════════════════════════════════════════════════════════════════

func newOperatorStationsRouter(t *testing.T) (*Handlers, *chi.Mux) {
	t.Helper()
	h, r := newTestHandlers(t)

	// Public page handler (shop floor HMI). Template rendering would panic on
	// a nil tmpl field, so tests only exercise its early-return error paths.
	r.Get("/operator/station/{id}", h.handleOperatorStationDisplay)

	r.Route("/api", func(r chi.Router) {
		// ── Public API (shop floor) ────────────────────────
		r.Get("/operator-stations/{id}/view", h.apiGetOperatorStationView)
		r.Get("/operator-stations/{id}/cell", h.apiStationCellPicture)
		r.Get("/operator-stations/{id}/composer", h.apiStationComposer)
		r.Get("/operator-stations/{id}/scene", h.apiStationScene)

		r.Post("/process-nodes/{id}/request", h.apiRequestNodeMaterial)
		r.Post("/process-nodes/{id}/request/cancel", h.apiCancelRequest)
		r.Post("/process-nodes/{id}/release-empty", h.apiReleaseNodeEmpty)
		r.Post("/process-nodes/{id}/release-staged", h.apiReleaseNodeStagedOrders)
		r.Post("/process-nodes/{id}/finalize", h.apiRequestProduceSwap)
		r.Post("/process-nodes/{id}/load-bin", h.apiLoadBin)
		r.Post("/process-nodes/{id}/clear-bin", h.apiClearBin)
		r.Post("/process-nodes/{id}/push-bin", h.apiPushBin)
		r.Post("/process-nodes/{id}/request-empty", h.apiRequestEmptyBin)
		r.Post("/process-nodes/{id}/request-full", h.apiRequestFullBin)
		r.Post("/process-nodes/{id}/clear-orders", h.apiClearNodeOrders)

		r.Get("/processes/{id}/changeover/gate-status", h.apiChangeoverGateStatus)
		r.Post("/processes/{id}/changeover/preview", h.apiPreviewProcessChangeover)
		r.Post("/processes/{id}/changeover/start", h.apiStartProcessChangeover)
		r.Post("/processes/{id}/flow/preview", h.apiPreviewFlow)
		r.Post("/processes/{id}/flow/save", h.apiSaveFlow)
		r.Post("/processes/{id}/changeover/cutover", h.apiCompleteProcessProductionCutover)
		r.Post("/processes/{id}/changeover/cancel", h.apiCancelProcessChangeover)
		r.Post("/processes/{id}/changeover/switch-station/{stationID}", h.apiSwitchOperatorStationToTarget)
		r.Post("/processes/{id}/changeover/switch-node/{nodeID}", h.apiSwitchNodeToTarget)

		r.Get("/orders/active", h.apiGetActiveOrders)

		// ── Admin API ──────────────────────────────────────
		r.Group(func(r chi.Router) {
			r.Use(h.adminMiddleware)

			r.Get("/operator-stations", h.apiListOperatorStations)
			r.Post("/operator-stations", h.apiCreateOperatorStation)
			r.Put("/operator-stations/{id}", h.apiUpdateOperatorStation)
			r.Post("/operator-stations/{id}/move", h.apiMoveOperatorStation)
			r.Delete("/operator-stations/{id}", h.apiDeleteOperatorStation)
			r.Get("/operator-stations/{id}/claimed-nodes", h.apiGetStationClaimedNodes)
			r.Put("/operator-stations/{id}/claimed-nodes", h.apiSetStationClaimedNodes)
			r.Post("/operator-stations/{id}/claimed-nodes/impact", h.apiStationRemovalImpact)
			r.Put("/processes/{id}/positions", h.apiSetProcessPositions)
			r.Post("/processes/{id}/positions/impact", h.apiProcessPositionsImpact)

			r.Get("/process-nodes", h.apiListConfiguredProcessNodes)
			r.Get("/process-nodes/station/{stationID}", h.apiListConfiguredProcessNodesByStation)
			r.Post("/process-nodes", h.apiCreateProcessNode)
			r.Put("/process-nodes/{id}", h.apiUpdateProcessNode)
		})
	})

	return h, r
}

// ═══════════════════════════════════════════════════════════════════════
// Operator Stations — List, Create, Update, Delete, Move
// ═══════════════════════════════════════════════════════════════════════

func TestOperatorStations_ListStations_Success(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "ListStationsLine")
	seedOperatorStation(t, db, pid, "OS-LS-1", "ListStation-Alpha")
	seedOperatorStation(t, db, pid, "OS-LS-2", "ListStation-Bravo")

	resp := doRequest(t, router, "GET", "/api/operator-stations", nil, cookie)
	assertStatus(t, resp, http.StatusOK)

	var stations []stations.Station
	decodeJSON(t, resp, &stations)

	codes := make(map[string]bool)
	for _, s := range stations {
		codes[s.Code] = true
	}
	if !codes["OS-LS-1"] || !codes["OS-LS-2"] {
		t.Errorf("expected OS-LS-1 and OS-LS-2 in list, got codes=%v", codes)
	}
}

func TestOperatorStations_CreateStation_Success(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "CreateStationLine")
	body := stations.Input{
		ProcessID: pid,
		Code:      "OS-CREATE-1",
		Name:      "CreatedStation",
		AreaLabel: "Zone A",
		Sequence:  1,
		Enabled:   true,
	}
	resp := doRequest(t, router, "POST", "/api/operator-stations", body, cookie)
	assertStatus(t, resp, http.StatusOK)

	var out map[string]int64
	decodeJSON(t, resp, &out)
	stationID := out["id"]
	if stationID == 0 {
		t.Fatal("expected non-zero station id")
	}

	// Verify DB state
	station, err := db.GetOperatorStation(stationID)
	testutil.MustNoErr(t, err, "GetOperatorStation")
	if station.Code != "OS-CREATE-1" {
		t.Errorf("station code: got %q, want %q", station.Code, "OS-CREATE-1")
	}
	if station.Name != "CreatedStation" {
		t.Errorf("station name: got %q, want %q", station.Name, "CreatedStation")
	}
	if station.ProcessID != pid {
		t.Errorf("station process_id: got %d, want %d", station.ProcessID, pid)
	}
}

func TestOperatorStations_CreateStation_InvalidJSON(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	cookie := authCookie(t, h)

	// Syntactically valid JSON, but process_id is the wrong type so it
	// fails to decode into OperatorStationInput{ProcessID int64}.
	body := map[string]any{"process_id": "not-a-number"}
	resp := doRequest(t, router, "POST", "/api/operator-stations", body, cookie)
	assertStatus(t, resp, http.StatusBadRequest)
}

func TestOperatorStations_UpdateStation_Success(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "UpdateStationLine")
	sid := seedOperatorStation(t, db, pid, "OS-UPD-1", "OriginalName")

	body := stations.Input{
		ProcessID: pid,
		Code:      "OS-UPD-1",
		Name:      "UpdatedName",
		AreaLabel: "Zone-B",
		Sequence:  2,
		Enabled:   true,
	}
	resp := doRequest(t, router, "PUT", "/api/operator-stations/"+itoa(sid), body, cookie)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")

	// Verify DB state
	station, err := db.GetOperatorStation(sid)
	testutil.MustNoErr(t, err, "GetOperatorStation")
	if station.Name != "UpdatedName" {
		t.Errorf("station name after update: got %q, want %q", station.Name, "UpdatedName")
	}
	if station.AreaLabel != "Zone-B" {
		t.Errorf("station area_label: got %q, want %q", station.AreaLabel, "Zone-B")
	}
}

func TestOperatorStations_UpdateStation_InvalidID(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	cookie := authCookie(t, h)

	body := stations.Input{Name: "x"}
	resp := doRequest(t, router, "PUT", "/api/operator-stations/notanumber", body, cookie)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "invalid id")
}

func TestOperatorStations_DeleteStation_Success(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "DeleteStationLine")
	sid := seedOperatorStation(t, db, pid, "OS-DEL-1", "DoomedStation")

	resp := doRequest(t, router, "DELETE", "/api/operator-stations/"+itoa(sid), nil, cookie)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")

	// Verify DB state: a tombstone stays (Edge v64), and no screen door reads it.
	if _, err := db.GetLiveOperatorStation(sid); err == nil {
		t.Error("expected error getting deleted station")
	}
	// The screen's board is gone, as it was when the row went.
	assertStatus(t, doRequest(t, router, "GET", "/api/operator-stations/"+itoa(sid)+"/view", nil, nil), http.StatusNotFound)
	if sts, err := db.ListOperatorStationsByProcess(pid); err != nil || len(sts) != 0 {
		t.Errorf("the deleted screen is still listed: %v %v", sts, err)
	}
}

// Deleting a screen leaves its positions as the process's positions on no
// screen: the delete clears their pointer to it, as the column's declared SET
// NULL would.
func TestOperatorStations_DeleteStation_LeavesItsPositionsOnNoScreen(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "SYN-DEL-SCREEN-LINE")
	sid := seedOperatorStation(t, db, pid, "OS-DEL-2", "SYN-DOOMED-SCREEN")
	nid := seedProcessNode(t, db, pid, sid, "SYN-DEL-SCREEN-POS")

	assertStatus(t, doRequest(t, router, "DELETE", "/api/operator-stations/"+itoa(sid), nil, cookie), http.StatusOK)

	n, err := db.GetProcessNode(nid)
	testutil.MustNoErr(t, err, "read the position")
	if n.OperatorStationID != nil || n.DeletedAt != nil {
		t.Errorf("the position reads station %v, retired %v: want live and on no screen", n.OperatorStationID, n.DeletedAt)
	}
}

func TestOperatorStations_MoveStation_Up(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "MoveStationLine")
	first := seedOperatorStation(t, db, pid, "OS-MV-1", "First")   // sequence=1
	second := seedOperatorStation(t, db, pid, "OS-MV-2", "Second") // sequence=2

	body := map[string]string{"direction": "up"}
	resp := doRequest(t, router, "POST", "/api/operator-stations/"+itoa(second)+"/move", body, cookie)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")

	// Verify DB state: sequences swapped
	firstStation, err := db.GetOperatorStation(first)
	testutil.MustNoErr(t, err, "GetOperatorStation(first)")
	secondStation, err := db.GetOperatorStation(second)
	testutil.MustNoErr(t, err, "GetOperatorStation(second)")
	if secondStation.Sequence >= firstStation.Sequence {
		t.Errorf("after move-up: second.sequence=%d, first.sequence=%d (expected second<first)",
			secondStation.Sequence, firstStation.Sequence)
	}
}

func TestOperatorStations_MoveStation_InvalidDirection(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "MoveBadDirLine")
	sid := seedOperatorStation(t, db, pid, "OS-MVD-1", "Single")

	body := map[string]string{"direction": "sideways"}
	resp := doRequest(t, router, "POST", "/api/operator-stations/"+itoa(sid)+"/move", body, cookie)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "direction must be up or down")
}

func TestOperatorStations_MoveStation_InvalidID(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	cookie := authCookie(t, h)

	resp := doRequest(t, router, "POST", "/api/operator-stations/bad/move", map[string]string{"direction": "up"}, cookie)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "invalid id")
}

// ═══════════════════════════════════════════════════════════════════════
// Operator Station View — GET /api/operator-stations/{id}/view
// ═══════════════════════════════════════════════════════════════════════

func TestOperatorStations_GetOperatorStationView_Success(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)

	pid := seedProcess(t, db, "ViewLine")
	sid := seedOperatorStation(t, db, pid, "OS-VIEW-1", "ViewStation")

	resp := doRequest(t, router, "GET", "/api/operator-stations/"+itoa(sid)+"/view", nil, nil)
	assertStatus(t, resp, http.StatusOK)

	var view store.OperatorStationView
	decodeJSON(t, resp, &view)
	if view.Station.ID != sid {
		t.Errorf("view station id: got %d, want %d", view.Station.ID, sid)
	}
	if view.Station.Code != "OS-VIEW-1" {
		t.Errorf("view station code: got %q, want %q", view.Station.Code, "OS-VIEW-1")
	}
	if view.Process.ID != pid {
		t.Errorf("view process id: got %d, want %d", view.Process.ID, pid)
	}

	// A view request writes nothing: the screen's "online" is its stream's
	// (EventHub touches on connect and heartbeat), since an idle board makes
	// no view request.
	station, err := db.GetOperatorStation(sid)
	testutil.MustNoErr(t, err, "GetOperatorStation after view")
	if station.LastSeenAt != nil {
		t.Errorf("last_seen_at set by a view request (%v): the stream touches, not the view", station.LastSeenAt)
	}
}

// TestOperatorStations_TheViewSaysTheLastPressAtEachTile: each tile carries
// what the station says of the last press at its node, and beside it of the last
// request made there; a tile with neither out nor refused carries nothing.
func TestOperatorStations_TheViewSaysTheLastPressAtEachTile(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	pid := seedProcess(t, db, "PressLine")
	sid := seedOperatorStation(t, db, pid, "OS-PRESS-1", "PressStation")
	for i, n := range []string{"PRESS-W1", "PRESS-W2", "PRESS-W3"} {
		_, err := db.CreateProcessNode(processes.NodeInput{ProcessID: pid, OperatorStationID: &sid, CoreNodeName: n,
			Code: n, Name: n, Sequence: i + 1, Enabled: true})
		testutil.MustNoErr(t, err, "seed the window")
	}
	waits := &domain.TilePress{Text: "LOAD sent, waiting for Core since 10:42"}
	refused := &domain.TilePress{Text: "CLEAR refused: the bin changed", Refused: true}
	h.engine.(*stubEngine).nodeBins.Presses = map[string]*domain.TilePress{"PRESS-W1": waits, "PRESS-W2": refused, "requests at PRESS-W2": waits}

	resp := doRequest(t, router, "GET", "/api/operator-stations/"+itoa(sid)+"/view", nil, nil)
	assertStatus(t, resp, http.StatusOK)
	var view store.OperatorStationView
	decodeJSON(t, resp, &view)

	want := map[string]*domain.TilePress{"PRESS-W1": waits, "PRESS-W2": refused, "PRESS-W3": nil}
	if len(view.Nodes) != len(want) {
		t.Fatalf("the view has %d tiles, want %d", len(view.Nodes), len(want))
	}
	for _, n := range view.Nodes {
		if got := n.Press; !reflect.DeepEqual(got, want[n.Node.CoreNodeName]) {
			t.Errorf("%s says %+v, want %+v", n.Node.CoreNodeName, got, want[n.Node.CoreNodeName])
		}
		if got := n.RequestPress; (n.Node.CoreNodeName == "PRESS-W2") != reflect.DeepEqual(got, waits) {
			t.Errorf("%s says of a request %+v, want it at PRESS-W2 alone", n.Node.CoreNodeName, got)
		}
	}
}

func TestOperatorStations_GetOperatorStationView_InvalidID(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "GET", "/api/operator-stations/bad/view", nil, nil)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "invalid station id")
}

func TestOperatorStations_GetOperatorStationView_NotFound(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "GET", "/api/operator-stations/999999/view", nil, nil)
	assertStatus(t, resp, http.StatusNotFound)
	assertJSONPath(t, resp, "error", "station not found")
}

// ═══════════════════════════════════════════════════════════════════════
// Cell picture — GET /api/operator-stations/{id}/cell
// ═══════════════════════════════════════════════════════════════════════

// TestOperatorStations_CellPicture_NoSuchStationIs404: a station that is not
// there is 404, as on /view and /scene beside it, not 500:
// CellPictureForStation answers no picture for it rather than the store's
// sql.ErrNoRows, so the door reaches its "no such station" branch. A real
// station still gets its picture, and an id that is not one is 400.
func TestOperatorStations_CellPicture_NoSuchStationIs404(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	sid := seedOperatorStation(t, db, seedProcess(t, db, "CellLine"), "OS-CELL-1", "CellStation")

	resp := doRequest(t, router, "GET", "/api/operator-stations/999999/cell", nil, nil)
	assertStatus(t, resp, http.StatusNotFound)
	assertJSONPath(t, resp, "error", "no such station")

	ok := doRequest(t, router, "GET", "/api/operator-stations/"+itoa(sid)+"/cell", nil, nil)
	assertStatus(t, ok, http.StatusOK)
	var pic map[string]json.RawMessage
	decodeJSON(t, ok, &pic)
	if _, has := pic["positions"]; !has {
		t.Errorf("a real station's picture has no positions field: %v", pic)
	}

	bad := doRequest(t, router, "GET", "/api/operator-stations/bad/cell", nil, nil)
	assertStatus(t, bad, http.StatusBadRequest)
}

// ═══════════════════════════════════════════════════════════════════════
// Station composer — GET /api/operator-stations/{id}/composer
// ═══════════════════════════════════════════════════════════════════════

// TestOperatorStations_Composer_NoSuchStationIs404: a station that is not
// there is 404, as on /view, /cell and /scene beside it, not 500:
// ComposerForStation answers no composer for it rather than the store's
// sql.ErrNoRows. A station whose process row is gone (the Edge runs SQLite
// with foreign_keys OFF, so deleting a process leaves its stations behind) is
// 404 the same way. A real station still gets its composer, and an id that is
// not one is 400.
func TestOperatorStations_Composer_NoSuchStationIs404(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	pid := seedProcess(t, db, "ComposerLine")
	sid := seedOperatorStation(t, db, pid, "OS-COMP-1", "ComposerStation")

	ok := doRequest(t, router, "GET", "/api/operator-stations/"+itoa(sid)+"/composer", nil, nil)
	assertStatus(t, ok, http.StatusOK)

	resp := doRequest(t, router, "GET", "/api/operator-stations/999999/composer", nil, nil)
	assertStatus(t, resp, http.StatusNotFound)
	assertJSONPath(t, resp, "error", "no such station")

	bad := doRequest(t, router, "GET", "/api/operator-stations/bad/composer", nil, nil)
	assertStatus(t, bad, http.StatusBadRequest)

	orphanPID := seedProcess(t, db, "GoneLine")
	orphan := seedOperatorStation(t, db, orphanPID, "OS-COMP-2", "OrphanStation")
	testutil.MustNoErr(t, db.DeleteProcess(orphanPID), "delete the orphan station's process")
	gone := doRequest(t, router, "GET", "/api/operator-stations/"+itoa(orphan)+"/composer", nil, nil)
	assertStatus(t, gone, http.StatusNotFound)
	assertJSONPath(t, gone, "error", "no such station")
}

// ═══════════════════════════════════════════════════════════════════════
// Operator Display page — GET /operator/station/{id}
// Only error paths are covered (success path renders a template, which
// is not wired in the test harness).
// ═══════════════════════════════════════════════════════════════════════

func TestOperatorStations_Display_InvalidID(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "GET", "/operator/station/bad", nil, nil)
	assertStatus(t, resp, http.StatusBadRequest)
}

func TestOperatorStations_Display_NotFound(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "GET", "/operator/station/999999", nil, nil)
	assertStatus(t, resp, http.StatusNotFound)
}

// ═══════════════════════════════════════════════════════════════════════
// Active Orders — GET /api/orders/active
// ═══════════════════════════════════════════════════════════════════════

func TestOperatorStations_ListActiveOrders_Success(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "GET", "/api/orders/active", nil, nil)
	assertStatus(t, resp, http.StatusOK)

	// Body must decode as a JSON array (possibly empty/null).
	var orders []orders.Order
	decodeJSON(t, resp, &orders)
}

// ═══════════════════════════════════════════════════════════════════════
// Station claimed nodes — Get, Set
// ═══════════════════════════════════════════════════════════════════════

func TestOperatorStations_GetStationClaimedNodes_Success(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "ClaimedNodesLine")
	sid := seedOperatorStation(t, db, pid, "OS-CN-1", "ClaimedNodesStation")
	seedProcessNode(t, db, pid, sid, "core-node-alpha")
	seedProcessNode(t, db, pid, sid, "core-node-bravo")

	resp := doRequest(t, router, "GET", "/api/operator-stations/"+itoa(sid)+"/claimed-nodes", nil, cookie)
	assertStatus(t, resp, http.StatusOK)

	var names []string
	decodeJSON(t, resp, &names)
	if len(names) != 2 {
		t.Fatalf("expected 2 node names, got %d (%v)", len(names), names)
	}
	found := map[string]bool{}
	for _, n := range names {
		found[n] = true
	}
	if !found["core-node-alpha"] || !found["core-node-bravo"] {
		t.Errorf("expected core-node-alpha and core-node-bravo in %v", names)
	}
}

func TestOperatorStations_SetStationClaimedNodes_Success(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "SetClaimedNodesLine")
	sid := seedOperatorStation(t, db, pid, "OS-SCN-1", "SetClaimedStation")

	body := map[string]any{
		"nodes": []string{"set-node-a", "set-node-b", "set-node-c"},
	}
	resp := doRequest(t, router, "PUT", "/api/operator-stations/"+itoa(sid)+"/claimed-nodes", body, cookie)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")

	// Verify DB state: three process nodes created
	names, err := db.GetStationNodeNames(sid)
	testutil.MustNoErr(t, err, "GetStationNodeNames")
	if len(names) != 3 {
		t.Errorf("expected 3 nodes after set, got %d (%v)", len(names), names)
	}
}

// TestOperatorStations_APositionsSaveRequestsItsProcesssReport: a position is
// a claim at Core (the report's Positions), so a screen's positions save and
// the process's loose positions save each ask for that process's claims
// report once, and a seat the save made asks Core's seat repair behind it
// (engine awaitClaimsReport); a refused save asks for none.
func TestOperatorStations_APositionsSaveRequestsItsProcesssReport(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)
	rec := recordSpecChangePublishes(t, h)
	other := seedProcess(t, db, "SYN-PUB-OTHER")
	seedProcessNode(t, db, other, 0, "SYN-PUB-HELD")
	pid := seedProcess(t, db, "SYN-PUB-LINE")
	sid := seedOperatorStation(t, db, pid, "OS-PUB-1", "SYN-PUB-SCREEN")
	screen := "/api/operator-stations/" + itoa(sid) + "/claimed-nodes"

	resp := doRequest(t, router, "PUT", screen, map[string]any{"nodes": []string{"SYN-PUB-HELD"}}, cookie)
	assertStatus(t, resp, http.StatusBadRequest)
	if got := rec.calls(); len(got) != 0 {
		t.Fatalf("a refused positions save asked for %v, want no report: it wrote nothing", got)
	}
	resp = doRequest(t, router, "PUT", screen, map[string]any{"nodes": []string{"SYN-PUB-A"}}, cookie)
	assertStatus(t, resp, http.StatusOK)
	rec.waitFor(t, []int64{pid})
	resp = doRequest(t, router, "PUT", "/api/processes/"+itoa(pid)+"/positions",
		map[string]any{"nodes": []string{"SYN-PUB-B"}}, cookie)
	assertStatus(t, resp, http.StatusOK)
	rec.waitFor(t, []int64{pid, pid})
}

// The impact read writes nothing and answers in one field: a list that takes
// off a position nothing names gets an empty warning, and the position stays
// until the save itself.
func TestOperatorStations_StationRemovalImpact_WritesNothing(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "RemovalImpactLine")
	sid := seedOperatorStation(t, db, pid, "OS-RI-1", "RemovalImpactStation")
	set := map[string]any{"nodes": []string{"impact-node-a", "impact-node-b"}}
	assertStatus(t, doRequest(t, router, "PUT", "/api/operator-stations/"+itoa(sid)+"/claimed-nodes", set, cookie), http.StatusOK)

	body := map[string]any{"nodes": []string{"impact-node-a"}}
	resp := doRequest(t, router, "POST", "/api/operator-stations/"+itoa(sid)+"/claimed-nodes/impact", body, cookie)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "warning", "")

	names, err := db.GetStationNodeNames(sid)
	testutil.MustNoErr(t, err, "GetStationNodeNames")
	if len(names) != 2 {
		t.Errorf("the impact read changed the station's positions: %v", names)
	}
}

// A removed position with an active order is only disabled, so the reply
// names it: the page has to say it stayed rather than report a clean save.
func TestOperatorStations_SetStationClaimedNodes_NamesPositionsKeptByAnActiveOrder(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "KeptPositionsLine")
	sid := seedOperatorStation(t, db, pid, "OS-KEPT-1", "KeptPositionsStation")
	busyID := seedProcessNode(t, db, pid, sid, "kept-node-busy")
	seedProcessNode(t, db, pid, sid, "kept-node-idle")
	if _, err := db.CreateOrder("kept-node-busy-order", "retrieve", &busyID, false, 1, "", "", "", protocol.Height{}, false, "", "", ""); err != nil {
		t.Fatalf("create order: %v", err)
	}

	body := map[string]any{"nodes": []string{}}
	resp := doRequest(t, router, "PUT", "/api/operator-stations/"+itoa(sid)+"/claimed-nodes", body, cookie)
	assertStatus(t, resp, http.StatusOK)
	var reply struct {
		Status string   `json:"status"`
		Kept   []string `json:"kept"`
	}
	decodeJSON(t, resp, &reply)
	if reply.Status != "ok" {
		t.Errorf("status = %q, want ok", reply.Status)
	}
	if len(reply.Kept) != 1 || reply.Kept[0] != "kept-node-busy" {
		t.Errorf("kept = %v, want [kept-node-busy]", reply.Kept)
	}
}

// positionsReply is the claimed-nodes PUT's reply. The loose PUT's is its
// status and kept only (looseReply).
type positionsReply struct {
	Status string   `json:"status"`
	Kept   []string `json:"kept"`
	Nodes  []string `json:"nodes"`
}

// The save answers with the list it leaves, so the page takes its read-back
// from the reply instead of a second GET — and that list is the GET's, the
// server's reading of what was sent and not an echo of it: a group the
// server expanded comes back as its nodes, and a position the save could
// only disable comes back because it is still on the screen.
func TestOperatorStations_SetStationClaimedNodes_RepliesWithTheListItLeaves(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)
	h.engine.(*stubEngine).groups = map[string][]string{"GRP-REPLY": {"reply-node-b", "reply-node-a"}}

	pid := seedProcess(t, db, "ReplyListLine")
	sid := seedOperatorStation(t, db, pid, "OS-REPLY-1", "ReplyListStation")
	busyID := seedProcessNode(t, db, pid, sid, "reply-node-busy")
	if _, err := db.CreateOrder("reply-node-busy-order", "retrieve", &busyID, false, 1, "", "", "", protocol.Height{}, false, "", "", ""); err != nil {
		t.Fatalf("create order: %v", err)
	}

	body := map[string]any{"nodes": []string{"GRP-REPLY", "reply-node-c"}}
	resp := doRequest(t, router, "PUT", "/api/operator-stations/"+itoa(sid)+"/claimed-nodes", body, cookie)
	assertStatus(t, resp, http.StatusOK)
	var reply positionsReply
	decodeJSON(t, resp, &reply)
	if reply.Status != "ok" || len(reply.Kept) != 1 || reply.Kept[0] != "reply-node-busy" {
		t.Errorf("status %q kept %v, want ok and [reply-node-busy]", reply.Status, reply.Kept)
	}

	resp = doRequest(t, router, "GET", "/api/operator-stations/"+itoa(sid)+"/claimed-nodes", nil, cookie)
	assertStatus(t, resp, http.StatusOK)
	var after []string
	decodeJSON(t, resp, &after)
	if strings.Join(reply.Nodes, ",") != strings.Join(after, ",") {
		t.Errorf("the reply's nodes %v are not the list the GET reads after %v", reply.Nodes, after)
	}
	// The kept row keeps the sequence it had, so where it sorts is the GET's
	// business; what it holds is not.
	held := map[string]bool{}
	for _, n := range after {
		held[n] = true
	}
	if len(after) != 4 || !held["reply-node-a"] || !held["reply-node-b"] || !held["reply-node-c"] || !held["reply-node-busy"] {
		t.Errorf("the screen holds %v, want the group's two nodes, reply-node-c and the kept reply-node-busy", after)
	}
}

// A name that is already a live position of another process is bad input,
// like a name Core does not have: 400, naming the other process.
func TestOperatorStations_SetStationClaimedNodes_OtherProcessPositionIsBadRequest(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pidOther := seedProcess(t, db, "CrossProcessOwnerLine")
	seedProcessNode(t, db, pidOther, 0, "cross-process-slot")
	pid := seedProcess(t, db, "CrossProcessClaimantLine")
	sid := seedOperatorStation(t, db, pid, "OS-XPROC-1", "CrossProcessStation")

	body := map[string]any{"nodes": []string{"cross-process-slot"}}
	resp := doRequest(t, router, "PUT", "/api/operator-stations/"+itoa(sid)+"/claimed-nodes", body, cookie)
	assertStatus(t, resp, http.StatusBadRequest)
	var reply struct {
		Error string `json:"error"`
	}
	decodeJSON(t, resp, &reply)
	if !strings.Contains(reply.Error, "CrossProcessOwnerLine") {
		t.Errorf("error does not name the other process: %q", reply.Error)
	}
}

// A live node of a process whose row is gone (a process deleted before the
// delete retired its nodes) is retired, not another process's position:
// saving its name as a position of a live process is accepted, not refused
// naming a blank process nobody can open.
func TestOperatorStations_SetStationClaimedNodes_ANodeOfAGoneProcessDoesNotRefuse(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	gone := seedProcess(t, db, "SYN-GONE-LINE")
	goneStation := seedOperatorStation(t, db, gone, "OS-GONE-1", "SYN-GONE-SCREEN")
	seedProcessNode(t, db, gone, goneStation, "SYN-SLN-01")
	if _, err := db.Exec(`DELETE FROM processes WHERE id = ?`, gone); err != nil {
		t.Fatalf("the old door's hard delete: %v", err)
	}
	pid := seedProcess(t, db, "SYN-LIVE-LINE")
	sid := seedOperatorStation(t, db, pid, "OS-LIVE-1", "SYN-LIVE-SCREEN")

	body := map[string]any{"nodes": []string{"SYN-SLN-01"}}
	resp := doRequest(t, router, "PUT", "/api/operator-stations/"+itoa(sid)+"/claimed-nodes", body, cookie)
	assertStatus(t, resp, http.StatusOK)
	var reply positionsReply
	decodeJSON(t, resp, &reply)
	if len(reply.Nodes) != 1 || reply.Nodes[0] != "SYN-SLN-01" {
		t.Errorf("the live screen's positions after the save are %v, want [SYN-SLN-01]", reply.Nodes)
	}
}

// ═══════════════════════════════════════════════════════════════════════
// Process positions on no screen — Set, Impact
// The same replace as a screen's claimed-nodes, over the process's rows
// whose operator_station_id IS NULL (StationService.SetLoosePositions).
// ═══════════════════════════════════════════════════════════════════════

// loosePositionsRead is the following GET the page could make: the
// process's rows on no screen from /api/process-nodes, in its order
// (sequence, then name).
func loosePositionsRead(t *testing.T, router *chi.Mux, cookie *http.Cookie, processID int64) []processes.Node {
	t.Helper()
	resp := doRequest(t, router, "GET", "/api/process-nodes", nil, cookie)
	assertStatus(t, resp, http.StatusOK)
	var all []processes.Node
	decodeJSON(t, resp, &all)
	out := []processes.Node{}
	for _, n := range all {
		if n.ProcessID == processID && n.OperatorStationID == nil {
			out = append(out, n)
		}
	}
	return out
}

func nodeNamesOf(nodes []processes.Node) string {
	names := make([]string, 0, len(nodes))
	for _, n := range nodes {
		names = append(names, n.CoreNodeName)
	}
	return strings.Join(names, ",")
}

// looseReply decodes the loose PUT's reply, and fails it unless it carries
// exactly status and kept. The page reads no list back from this write (it
// draws the positions on no screen from its own draft), so the reply has no
// nodes, and the server makes none of the read that would have filled it.
func looseReply(t *testing.T, resp *http.Response) positionsReply {
	t.Helper()
	var raw map[string]json.RawMessage
	decodeJSON(t, resp, &raw)
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "kept,status" {
		t.Errorf("the loose PUT's reply carries %v, want exactly kept and status", keys)
	}
	var reply positionsReply
	testutil.MustNoErr(t, json.Unmarshal(raw["status"], &reply.Status), "decode status")
	testutil.MustNoErr(t, json.Unmarshal(raw["kept"], &reply.Kept), "decode kept")
	return reply
}

// A process with no screen gets its positions in one write: the rows exist
// on no screen and a group sent is its nodes. The reply is status and kept,
// no list. Removing one with an order still running at it keeps it,
// disabled, named in kept and still on the process.
func TestOperatorStations_SetProcessPositions_OnNoScreen(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)
	h.engine.(*stubEngine).groups = map[string][]string{"GRP-LOOSE": {"loose-node-b", "loose-node-a"}}
	pid := seedProcess(t, db, "LoosePositionsLine")

	body := map[string]any{"nodes": []string{"GRP-LOOSE", "loose-node-c"}}
	resp := doRequest(t, router, "PUT", "/api/processes/"+itoa(pid)+"/positions", body, cookie)
	assertStatus(t, resp, http.StatusOK)
	reply := looseReply(t, resp)
	if reply.Status != "ok" || reply.Kept == nil || len(reply.Kept) != 0 {
		t.Errorf("status %q kept %v, want ok and an empty (not absent) kept", reply.Status, reply.Kept)
	}
	rows := loosePositionsRead(t, router, cookie, pid)
	if got := nodeNamesOf(rows); got != "loose-node-b,loose-node-a,loose-node-c" {
		t.Errorf("positions on no screen = %s, want the group's nodes in its place, then loose-node-c", got)
	}

	busyID := rows[0].ID
	if _, err := db.CreateOrder("loose-node-b-order", "retrieve", &busyID, false, 1, "", "", "", protocol.Height{}, false, "", "", ""); err != nil {
		t.Fatalf("create order: %v", err)
	}
	resp = doRequest(t, router, "PUT", "/api/processes/"+itoa(pid)+"/positions", map[string]any{"nodes": []string{"loose-node-c"}}, cookie)
	assertStatus(t, resp, http.StatusOK)
	reply = looseReply(t, resp)
	if len(reply.Kept) != 1 || reply.Kept[0] != "loose-node-b" {
		t.Errorf("kept = %v, want [loose-node-b]: an order is still running at it", reply.Kept)
	}
	rows = loosePositionsRead(t, router, cookie, pid)
	// The kept row keeps its sequence (1, as loose-node-c's now is), so the two
	// sort by name; what matters is that both are there and loose-node-a is not.
	if got := nodeNamesOf(rows); got != "loose-node-b,loose-node-c" {
		t.Errorf("positions on no screen = %s, want the kept loose-node-b and loose-node-c", got)
	}
	if rows[0].Enabled {
		t.Error("the kept loose-node-b is enabled; a position the save could only keep is disabled")
	}
}

// A position on one of the process's screens is not the loose list's to
// take: 400, naming the position and the screen, and nothing written.
func TestOperatorStations_SetProcessPositions_APositionOnAScreenIsBadRequest(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)
	pid := seedProcess(t, db, "LooseOnScreenLine")
	sid := seedOperatorStation(t, db, pid, "OS-LOOSE-1", "Loose Front Screen")
	seedProcessNode(t, db, pid, sid, "on-screen-node")

	body := map[string]any{"nodes": []string{"loose-new-node", "on-screen-node"}}
	resp := doRequest(t, router, "PUT", "/api/processes/"+itoa(pid)+"/positions", body, cookie)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "on-screen-node is on Loose Front Screen; take it off there first")
	if rows := loosePositionsRead(t, router, cookie, pid); len(rows) != 0 {
		t.Errorf("a refused save wrote %s", nodeNamesOf(rows))
	}
	names, err := db.GetStationNodeNames(sid)
	testutil.MustNoErr(t, err, "GetStationNodeNames")
	if strings.Join(names, ",") != "on-screen-node" {
		t.Errorf("the screen holds %v after a refused save, want [on-screen-node]", names)
	}
}

// The loose write's other answers: a slot another process models is 400 by
// name, as on a screen; a process that does not exist is 404; a bad id is
// 400. The impact read writes nothing and answers {"warning": ...}.
func TestOperatorStations_SetProcessPositions_RefusalsAndImpact(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)
	pidOther := seedProcess(t, db, "LooseOwnerLine")
	seedProcessNode(t, db, pidOther, 0, "loose-owned-slot")
	pid := seedProcess(t, db, "LooseClaimantLine")

	resp := doRequest(t, router, "PUT", "/api/processes/"+itoa(pid)+"/positions",
		map[string]any{"nodes": []string{"loose-owned-slot"}}, cookie)
	assertStatus(t, resp, http.StatusBadRequest)
	var refusal struct {
		Error string `json:"error"`
	}
	decodeJSON(t, resp, &refusal)
	if !strings.Contains(refusal.Error, "LooseOwnerLine") {
		t.Errorf("error does not name the other process: %q", refusal.Error)
	}

	resp = doRequest(t, router, "PUT", "/api/processes/999999/positions", map[string]any{"nodes": []string{"x"}}, cookie)
	assertStatus(t, resp, http.StatusNotFound)
	resp = doRequest(t, router, "PUT", "/api/processes/bad/positions", map[string]any{"nodes": []string{"x"}}, cookie)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "invalid process id")

	set := map[string]any{"nodes": []string{"loose-impact-a", "loose-impact-b"}}
	assertStatus(t, doRequest(t, router, "PUT", "/api/processes/"+itoa(pid)+"/positions", set, cookie), http.StatusOK)
	resp = doRequest(t, router, "POST", "/api/processes/"+itoa(pid)+"/positions/impact",
		map[string]any{"nodes": []string{"loose-impact-a"}}, cookie)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "warning", "")
	if got := nodeNamesOf(loosePositionsRead(t, router, cookie, pid)); got != "loose-impact-a,loose-impact-b" {
		t.Errorf("the impact read changed the positions: %s", got)
	}
}

func TestOperatorStations_SetStationClaimedNodes_InvalidID(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	cookie := authCookie(t, h)

	body := map[string]any{"nodes": []string{"x"}}
	resp := doRequest(t, router, "PUT", "/api/operator-stations/bad/claimed-nodes", body, cookie)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "invalid station id")
}

// ═══════════════════════════════════════════════════════════════════════
// Process Nodes — List, Create, Update, Delete, Clear Orders
// ═══════════════════════════════════════════════════════════════════════

func TestOperatorStations_ListProcessNodes_Success(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "ListPNLine")
	sid := seedOperatorStation(t, db, pid, "OS-LPN-1", "ListPNStation")
	nodeID := seedProcessNode(t, db, pid, sid, "pn-list-alpha")

	resp := doRequest(t, router, "GET", "/api/process-nodes", nil, cookie)
	assertStatus(t, resp, http.StatusOK)

	var nodes []processes.Node
	decodeJSON(t, resp, &nodes)
	found := false
	for _, n := range nodes {
		if n.ID == nodeID && n.CoreNodeName == "pn-list-alpha" {
			found = true
		}
	}
	if !found {
		t.Errorf("seeded process node (id=%d, core-name=pn-list-alpha) not found in list", nodeID)
	}
}

func TestOperatorStations_ListProcessNodesByStation_Success(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "ListPNByStationLine")
	sid := seedOperatorStation(t, db, pid, "OS-LPNB-1", "ListPNByStation")
	seedProcessNode(t, db, pid, sid, "pn-bystation-alpha")
	seedProcessNode(t, db, pid, sid, "pn-bystation-bravo")

	resp := doRequest(t, router, "GET", "/api/process-nodes/station/"+itoa(sid), nil, cookie)
	assertStatus(t, resp, http.StatusOK)

	var nodes []processes.Node
	decodeJSON(t, resp, &nodes)
	if len(nodes) != 2 {
		t.Fatalf("expected 2 nodes for station %d, got %d", sid, len(nodes))
	}
}

func TestOperatorStations_ListProcessNodesByStation_InvalidID(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	cookie := authCookie(t, h)

	resp := doRequest(t, router, "GET", "/api/process-nodes/station/bad", nil, cookie)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "invalid station id")
}

func TestOperatorStations_CreateProcessNode_Success(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "CreatePNLine")
	sid := seedOperatorStation(t, db, pid, "OS-CPN-1", "CreatePNStation")

	body := processes.NodeInput{
		ProcessID:         pid,
		OperatorStationID: &sid,
		CoreNodeName:      "pn-create-alpha",
		Name:              "CreatedNode",
		Enabled:           true,
	}
	resp := doRequest(t, router, "POST", "/api/process-nodes", body, cookie)
	assertStatus(t, resp, http.StatusOK)

	var out map[string]int64
	decodeJSON(t, resp, &out)
	nodeID := out["id"]
	if nodeID == 0 {
		t.Fatal("expected non-zero process node id")
	}

	// Verify DB state: node exists
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "GetProcessNode")
	if node.CoreNodeName != "pn-create-alpha" {
		t.Errorf("core_node_name: got %q, want %q", node.CoreNodeName, "pn-create-alpha")
	}

	// Verify DB state: runtime row was ensured
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "GetProcessNodeRuntime after create")
	if rt.ProcessNodeID != nodeID {
		t.Errorf("runtime process_node_id: got %d, want %d", rt.ProcessNodeID, nodeID)
	}
}

func TestOperatorStations_CreateProcessNode_InvalidJSON(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	cookie := authCookie(t, h)

	// process_id must be an integer; sending a string triggers a decode error.
	body := map[string]any{"process_id": "nope"}
	resp := doRequest(t, router, "POST", "/api/process-nodes", body, cookie)
	assertStatus(t, resp, http.StatusBadRequest)
}

// TestProcessNodeWrite_ACoreNodeMappedTwiceIsAConflict pins writeNodeWriteError's
// 409: a Core node is one process node per process (the unique index
// idx_process_nodes_process_core_name), so a second mapping is the caller's
// mistake, answered with a sentence an admin can act on, not a 500 with raw
// SQLite.
//
// Scar: at Hopkinsville one Core node collected three process_nodes rows on
// one process, and every press stroke was counted three times.
func TestProcessNodeWrite_ACoreNodeMappedTwiceIsAConflict(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	cookie := authCookie(t, h)
	pid := seedProcess(t, dbOf(h), "DUP-NODE-PROC")
	body := func(code string) map[string]any {
		return map[string]any{"process_id": pid, "core_node_name": "DUP-NODE", "code": code, "name": code, "enabled": true}
	}

	assertStatus(t, doRequest(t, router, "POST", "/api/process-nodes", body("dup-a"), cookie), http.StatusOK)

	resp := doRequest(t, router, "POST", "/api/process-nodes", body("dup-b"), cookie)
	assertStatus(t, resp, http.StatusConflict)
	if msg, _ := decodeBody(t, resp)["error"].(string); !strings.Contains(msg, "already mapped") {
		t.Errorf("the second mapping's refusal reads %q; want the sentence naming the node as already mapped", msg)
	}
}

func TestOperatorStations_UpdateProcessNode_Success(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	cookie := authCookie(t, h)

	pid := seedProcess(t, db, "UpdatePNLine")
	sid := seedOperatorStation(t, db, pid, "OS-UPN-1", "UpdatePNStation")
	nodeID := seedProcessNode(t, db, pid, sid, "pn-upd-orig")

	body := processes.NodeInput{
		ProcessID:         pid,
		OperatorStationID: &sid,
		CoreNodeName:      "pn-upd-new",
		Name:              "RenamedNode",
		Enabled:           false,
	}
	resp := doRequest(t, router, "PUT", "/api/process-nodes/"+itoa(nodeID), body, cookie)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")

	// Verify DB state
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "GetProcessNode")
	if node.CoreNodeName != "pn-upd-new" {
		t.Errorf("core_node_name after update: got %q, want %q", node.CoreNodeName, "pn-upd-new")
	}
	if node.Name != "RenamedNode" {
		t.Errorf("name after update: got %q, want %q", node.Name, "RenamedNode")
	}
	if node.Enabled {
		t.Error("expected enabled=false after update")
	}
}

func TestOperatorStations_UpdateProcessNode_InvalidID(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	cookie := authCookie(t, h)

	resp := doRequest(t, router, "PUT", "/api/process-nodes/bad",
		processes.NodeInput{Name: "x"}, cookie)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "invalid id")
}

func TestOperatorStations_ClearNodeOrders_Success(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)

	pid := seedProcess(t, db, "ClearOrdersLine")
	sid := seedOperatorStation(t, db, pid, "OS-CO-1", "ClearOrdersStation")
	nodeID := seedProcessNode(t, db, pid, sid, "pn-clear-orders")

	// Seed a runtime row with a stub active order id, then clear it.
	if _, err := db.EnsureProcessNodeRuntime(nodeID); err != nil {
		t.Fatalf("EnsureProcessNodeRuntime: %v", err)
	}
	stubOrder := int64(42)
	testutil.MustNoErr(t, db.UpdateProcessNodeRuntimeOrders(nodeID, &stubOrder, nil), "seed active order")

	resp := doRequest(t, router, "POST", "/api/process-nodes/"+itoa(nodeID)+"/clear-orders", nil, nil)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")

	// Verify DB state: active_order_id is cleared
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "GetProcessNodeRuntime")
	if rt.ActiveOrderID != nil {
		t.Errorf("expected active_order_id=nil after clear, got %v", *rt.ActiveOrderID)
	}
}

func TestOperatorStations_ClearNodeOrders_InvalidID(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "POST", "/api/process-nodes/bad/clear-orders", nil, nil)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "invalid node id")
}

// ═══════════════════════════════════════════════════════════════════════
// Engine passthrough — process node operations
// These handlers delegate to the engine (stubbed to return nil/no error).
// We cover the happy path (parseID → engine call → writeJSON) and the
// parseID error path.
// ═══════════════════════════════════════════════════════════════════════

func TestOperatorStations_RequestNodeMaterial_Success(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "POST", "/api/process-nodes/1/request", nil, nil)
	assertStatus(t, resp, http.StatusOK)
}

func TestOperatorStations_RequestNodeMaterial_InvalidID(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "POST", "/api/process-nodes/bad/request", nil, nil)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "invalid node id")
}

// TestOperatorStations_RequestProduceSwap_ArmedChangeoverOffersExit: the
// handler turns an armed-changeover refusal into an actionable response: the
// body carries the operator sentence plus an inline cancel_changeover exit
// with the process's cancel URL and a label naming the target style, so the
// station can offer recovery instead of a dead-end toast.
func TestOperatorStations_RequestProduceSwap_ArmedChangeoverOffersExit(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	h.orchestration.(*stubEngine).requestProduceSwapErr = &engine.ChangeoverArmedError{
		ProcessID: 7, ToStyleName: "KK21", OutgoingStyle: "LK41",
	}

	resp := doRequest(t, router, "POST", "/api/process-nodes/1/finalize", nil, nil)
	assertStatus(t, resp, http.StatusBadRequest)

	defer resp.Body.Close()
	var body struct {
		Error string `json:"error"`
		Exit  struct {
			Kind  string `json:"kind"`
			URL   string `json:"url"`
			Label string `json:"label"`
		} `json:"exit"`
	}
	testutil.MustNoErr(t, json.NewDecoder(resp.Body).Decode(&body), "decode exit response")

	if !strings.Contains(body.Error, "cancel it") || !strings.Contains(body.Error, "KK21") {
		t.Errorf("error = %q, want the armed-changeover message naming the target", body.Error)
	}
	if body.Exit.Kind != "cancel_changeover" {
		t.Errorf("exit.kind = %q, want cancel_changeover", body.Exit.Kind)
	}
	if body.Exit.URL != "/api/processes/7/changeover/cancel" {
		t.Errorf("exit.url = %q, want the process cancel URL", body.Exit.URL)
	}
	if !strings.Contains(body.Exit.Label, "KK21") {
		t.Errorf("exit.label = %q, want it to name the target style", body.Exit.Label)
	}
}

// TestOperatorStations_ReleaseNodeEmpty_APostWithNoCountIsRefused: a release
// declares its count, so the route refuses a body with no partial_count (none
// at all, empty, or an actor alone) and releases nothing.
func TestOperatorStations_ReleaseNodeEmpty_APostWithNoCountIsRefused(t *testing.T) {
	t.Parallel()
	for _, body := range []any{nil, map[string]any{}, map[string]any{"actor": "pat"}} {
		h, router := newOperatorStationsRouter(t)
		resp := doRequest(t, router, "POST", "/api/process-nodes/1/release-empty", body, nil)
		assertStatus(t, resp, http.StatusBadRequest)
		if got := h.engine.(*stubEngine).lastReleaseNodeWithRemainingUOPActor; got != "" {
			t.Errorf("body %v: released with a count by %q, want nothing released", body, got)
		}
	}
}

// TestOperatorStations_ReleaseNodeEmpty_ACountNamesItsActor: the Material
// page's RELEASE with a count is a person's count by the body's actor, and by
// "operator" when the body names none (the page sends none), as the count
// door's (apiRecordCount).
func TestOperatorStations_ReleaseNodeEmpty_ACountNamesItsActor(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		body map[string]any
		want string
	}{
		{map[string]any{"partial_count": 3}, "operator"},
		{map[string]any{"partial_count": 3, "actor": "pat"}, "pat"},
	} {
		h, router := newOperatorStationsRouter(t)
		resp := doRequest(t, router, "POST", "/api/process-nodes/1/release-empty", c.body, nil)
		assertStatus(t, resp, http.StatusOK)
		if got := h.engine.(*stubEngine).lastReleaseNodeWithRemainingUOPActor; got != c.want {
			t.Errorf("body %v: the count's actor %q, want %q", c.body, got, c.want)
		}
	}
}

func TestOperatorStations_ReleaseStagedOrders_Success(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	body := map[string]any{"called_by": "test-station"}
	resp := doRequest(t, router, "POST", "/api/process-nodes/1/release-staged", body, nil)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")
}

func TestOperatorStations_ReleaseStagedOrders_InvalidID(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	body := map[string]any{"called_by": "test-station"}
	resp := doRequest(t, router, "POST", "/api/process-nodes/bad/release-staged", body, nil)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "invalid node id")
}

// The release-staged endpoint accepts qty_by_part in the body, so the
// two-robot release forwards lineside captures as the single-order path
// does. A well-formed body decodes and succeeds.
func TestOperatorStations_ReleaseStagedOrders_AcceptsQtyByPart(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	body := map[string]any{
		"qty_by_part": map[string]int{"PART-A": 5, "PART-B": 2},
		"called_by":   "test-station",
	}
	resp := doRequest(t, router, "POST", "/api/process-nodes/1/release-staged", body, nil)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")
}

// The pair door carries RELEASE FULL's declare_full to the engine, with no
// manifest action.
func TestOperatorStations_ReleaseStagedOrders_DeclareFullFlows(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	resp := doRequest(t, router, "POST", "/api/process-nodes/1/release-staged",
		map[string]any{"called_by": "SNF3", "declare_full": true}, nil)
	assertStatus(t, resp, http.StatusOK)
	got := h.engine.(*stubEngine).lastReleaseStagedOrdersDisposition
	if got == nil {
		t.Fatal("expected ReleaseStagedOrders to have been called")
	}
	if !got.DeclareFull || got.Mode != "" || got.CalledBy != "SNF3" {
		t.Errorf("disposition = {Mode:%q DeclareFull:%v CalledBy:%q}, want {Mode:\"\" DeclareFull:true CalledBy:\"SNF3\"}",
			got.Mode, got.DeclareFull, got.CalledBy)
	}
}

// A malformed body is rejected with a 400 — the handler defends against bad
// JSON rather than silently falling through to a no-op release.
func TestOperatorStations_ReleaseStagedOrders_BadBody(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	// qty_by_part must be a map; sending an int triggers a decode error.
	body := map[string]any{"qty_by_part": 123, "called_by": "test-station"}
	resp := doRequest(t, router, "POST", "/api/process-nodes/1/release-staged", body, nil)
	assertStatus(t, resp, http.StatusBadRequest)
}

// A release-staged POST with no body is rejected (parseReleaseRequest:
// ContentLength == 0); an empty called_by in a body is defaulted to
// "operator_station", not rejected.
func TestOperatorStations_ReleaseStagedOrders_RejectsBareBody(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "POST", "/api/process-nodes/1/release-staged", nil, nil)
	assertStatus(t, resp, http.StatusBadRequest)
}

func TestOperatorStations_FinalizeProduceNode_Success(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "POST", "/api/process-nodes/1/finalize", nil, nil)
	assertStatus(t, resp, http.StatusOK)
}

func TestOperatorStations_LoadBin_Success(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	body := map[string]any{
		"payload_code": "BIN-X",
		"uop_count":    10,
		"bin_id":       42,
		"epoch":        3,
	}
	resp := doRequest(t, router, "POST", "/api/process-nodes/1/load-bin", body, nil)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")
}

func TestOperatorStations_LoadBin_InvalidJSON(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	// uop_count must be int64; sending a string triggers a decode error.
	body := map[string]any{"uop_count": "nope"}
	resp := doRequest(t, router, "POST", "/api/process-nodes/1/load-bin", body, nil)
	assertStatus(t, resp, http.StatusBadRequest)
}

func TestOperatorStations_RequestEmptyBin_Success(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	body := map[string]any{"payload_code": "BIN-E", "seen": []any{}}
	resp := doRequest(t, router, "POST", "/api/process-nodes/1/request-empty", body, nil)
	assertStatus(t, resp, http.StatusOK)
}

func TestOperatorStations_RequestFullBin_Success(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	body := map[string]any{"payload_code": "BIN-F", "seen": []any{}}
	resp := doRequest(t, router, "POST", "/api/process-nodes/1/request-full", body, nil)
	assertStatus(t, resp, http.StatusOK)
}

func TestOperatorStations_ClearBin_Success(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "POST", "/api/process-nodes/1/clear-bin", map[string]any{"bin_id": 42, "epoch": 3}, nil)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")
}

// ═══════════════════════════════════════════════════════════════════════
// Engine passthrough — changeover lifecycle
// ═══════════════════════════════════════════════════════════════════════

func TestOperatorStations_PreviewChangeover_Success(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	body := map[string]any{"to_style_id": 1}
	resp := doRequest(t, router, "POST", "/api/processes/1/changeover/preview", body, nil)
	assertStatus(t, resp, http.StatusOK)
}

func TestOperatorStations_PreviewChangeover_InvalidID(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "POST", "/api/processes/bad/changeover/preview", nil, nil)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "invalid process id")
}

func TestOperatorStations_StartChangeover_Success(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	body := map[string]any{
		"to_style_id": 1,
		"called_by":   "tester",
		"notes":       "unit-test",
	}
	resp := doRequest(t, router, "POST", "/api/processes/1/changeover/start", body, nil)
	assertStatus(t, resp, http.StatusOK)
}

func TestOperatorStations_StartChangeover_InvalidID(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "POST", "/api/processes/bad/changeover/start", nil, nil)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "invalid process id")
}

func TestOperatorStations_CancelChangeover_Success(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "POST", "/api/processes/1/changeover/cancel", nil, nil)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")
}

// The CUTOVER door's three answers, on the real engine behind the HTTP door:
// the engine's CUTOVER is a logged no-op with nothing to cut over
// (engine/changeover_door_test.go), so only the door can say so to the caller.

// TestOperatorStations_CompleteProductionCutover_NothingOpenIsRefused: a
// CUTOVER on a process with no changeover open answers 400 with the sentence,
// and broadcasts no cutover-complete.
func TestOperatorStations_CompleteProductionCutover_NothingOpenIsRefused(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	h.orchestration = engine.New(engine.Config{AppConfig: config.Defaults(), DB: db, LogFunc: t.Logf})
	pid := seedProcess(t, db, "CutoverNothingOpen")

	resp := doRequest(t, router, "POST", "/api/processes/"+itoa(pid)+"/changeover/cutover", nil, nil)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "no changeover is open on this process: nothing to cut over")
	if n := len(h.eventHub.broadcast); n != 0 {
		t.Errorf("broadcasts = %d, want none: nothing was cut over", n)
	}
}

// TestOperatorStations_CompleteProductionCutover_OpenChangeoverCutsOver: with
// a changeover open and its gate green, CUTOVER answers 200 "ok", the row is
// completed by the operator's CUTOVER, the style flipped, and the stations are
// told.
func TestOperatorStations_CompleteProductionCutover_OpenChangeoverCutsOver(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	eng := engine.New(engine.Config{AppConfig: config.Defaults(), DB: db, LogFunc: t.Logf})
	h.orchestration = eng
	pid := seedProcess(t, db, "CutoverOpen")
	from := seedStyle(t, db, "CutoverOpen-From", pid)
	to := seedStyle(t, db, "CutoverOpen-To", pid)
	testutil.MustNoErr(t, db.SetActiveStyle(pid, &from), "SetActiveStyle")
	coID, err := eng.ChangeoverService().Create(pid, &from, to, "test", "", nil, nil, nil)
	testutil.MustNoErr(t, err, "create changeover")

	resp := doRequest(t, router, "POST", "/api/processes/"+itoa(pid)+"/changeover/cutover", nil, nil)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")
	co, err := db.GetProcessChangeoverByID(coID)
	testutil.MustNoErr(t, err, "read changeover")
	if co == nil || co.State != domain.ChangeoverCompleted || co.TriggeredBy != "manual" {
		t.Fatalf("changeover after CUTOVER = %+v, want completed by manual", co)
	}
	p, err := db.GetProcess(pid)
	testutil.MustNoErr(t, err, "read process")
	if p.ActiveStyleID == nil || *p.ActiveStyleID != to {
		t.Errorf("active style = %v, want %d", p.ActiveStyleID, to)
	}
	select {
	case evt := <-h.eventHub.broadcast:
		data, ok := evt.Data.(map[string]any)
		if !ok || evt.Type != "changeover-update" || data["action"] != "cutover-complete" {
			t.Errorf("broadcast %q %v, want changeover-update cutover-complete", evt.Type, evt.Data)
		}
	default:
		t.Error("no cutover-complete broadcast")
	}
}

// cutoverRaceEngine is the real engine with the open changeover ended by
// another writer (end) after the door's read and before the engine's CUTOVER,
// which finds nothing open and returns nil.
type cutoverRaceEngine struct {
	*engine.Engine
	end func(processID int64) error
}

func (e cutoverRaceEngine) CompleteProcessProductionCutover(processID int64) error {
	if err := e.end(processID); err != nil {
		return err
	}
	return e.Engine.CompleteProcessProductionCutover(processID)
}

// cancelWithNothingOfItsOwn is CANCEL with none of the changeover's own orders
// working the cell: the changeover is cancelled at once, Core's answer to its
// act not waited for.
func cancelWithNothingOfItsOwn(eng *engine.Engine, processID, _, _ int64) error {
	if err := eng.CancelProcessChangeover(processID); err != nil {
		return fmt.Errorf("CANCEL with nothing of its own working the cell = %v, want nil", err)
	}
	return nil
}

// TestOperatorStations_CompleteProductionCutover_EndedBeforeTheDoorIsRefused:
// the changeover the door read ends before the engine reaches it, cancelled or
// completed by another door. The engine returns nil having cut nothing over;
// the door answers 400 naming how the changeover ended, and broadcasts no
// cutover-complete.
func TestOperatorStations_CompleteProductionCutover_EndedBeforeTheDoorIsRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		end   func(eng *engine.Engine, processID, toStyleID, coID int64) error
		ended string
	}{
		{"cancelled", cancelWithNothingOfItsOwn, "was cancelled before this CUTOVER reached it: nothing to cut over"},
		{"marked as running", func(eng *engine.Engine, pid, to, _ int64) error { return eng.SetProcessActiveStyle(pid, &to) },
			"was completed (Mark as running) before this CUTOVER reached it: nothing to cut over"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, router := newOperatorStationsRouter(t)
			db := dbOf(h)
			eng := engine.New(engine.Config{AppConfig: config.Defaults(), DB: db, LogFunc: t.Logf})
			// A Core that answers every ask kind: CANCEL goes through Core's act
			// (cancelWithNothingOfItsOwn).
			eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Asks: protocol.AskKinds()})
			pid := seedProcess(t, db, "CutoverEnded")
			from := seedStyle(t, db, "CutoverEnded-From", pid)
			to := seedStyle(t, db, "CutoverEnded-To", pid)
			testutil.MustNoErr(t, db.SetActiveStyle(pid, &from), "SetActiveStyle")
			coID, err := eng.ChangeoverService().Create(pid, &from, to, "test", "", nil, nil, nil)
			testutil.MustNoErr(t, err, "create changeover")
			h.orchestration = cutoverRaceEngine{eng, func(pid int64) error { return tc.end(eng, pid, to, coID) }}

			resp := doRequest(t, router, "POST", "/api/processes/"+itoa(pid)+"/changeover/cutover", nil, nil)
			assertStatus(t, resp, http.StatusBadRequest)
			assertJSONPath(t, resp, "error", "changeover "+itoa(coID)+" "+tc.ended)
			if n := len(h.eventHub.broadcast); n != 0 {
				t.Errorf("broadcasts = %d, want none: this CUTOVER cut nothing over", n)
			}
		})
	}
}

// TestOperatorStations_CancelChangeover_TheFinishTellsTheStations: a CANCEL
// whose changeover's own order still works the cell at a position it changes
// is 202 pending, the stations told it is cancelling; that order's end
// finishes the cancel, and the stations are told as the door tells them of a
// cancel finished in the tap: one changeover-update each, "cancelling" and
// then "cancelled", for the process.
func TestOperatorStations_CancelChangeover_TheFinishTellsTheStations(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	db := dbOf(h)
	eng := engine.New(engine.Config{AppConfig: config.Defaults(), DB: db, LogFunc: t.Logf})
	// Started, so an order's end reaches the engine as at the plant.
	eng.Start()
	t.Cleanup(eng.Stop)
	eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Asks: protocol.AskKinds()})
	h.orchestration = eng
	h.eventHub.SetupEngineListeners(eng)
	pid := seedProcess(t, db, "CancelFinish")
	from := seedStyle(t, db, "CancelFinish-From", pid)
	to := seedStyle(t, db, "CancelFinish-To", pid)
	testutil.MustNoErr(t, db.SetActiveStyle(pid, &from), "SetActiveStyle")
	nodeID := seedProcessNode(t, db, pid, 0, "CANCEL-FINISH-L1")
	node, err := db.GetProcessNode(nodeID)
	testutil.MustNoErr(t, err, "read the node")
	coID, err := eng.ChangeoverService().Create(pid, &from, to, "test", "", []processes.NodeTaskInput{{
		ProcessID: pid, CoreNodeName: node.CoreNodeName, Situation: "swap", State: "staging_requested"}},
		nil, []processes.Node{*node})
	testutil.MustNoErr(t, err, "create changeover")
	testutil.MustNoErr(t, db.SetChangeoverOriginID(coID, "co-finish-episode"), "its episode")
	legID, err := db.CreateOrder("co-finish-leg", protocol.OrderTypeComplex, &nodeID, false, 1, node.CoreNodeName,
		"", "", protocol.Height{}, true, "", "co-finish-episode", "")
	testutil.MustNoErr(t, err, "its leg")
	testutil.MustNoErr(t, db.UpdateOrderStatus(legID, string(protocol.StatusSubmitted)), "its leg submitted")

	resp := doRequest(t, router, "POST", "/api/processes/"+itoa(pid)+"/changeover/cancel", map[string]any{"confirm": true}, nil)
	assertStatus(t, resp, http.StatusAccepted)
	testutil.MustNoErr(t, eng.OrderManager().HandleCancelledNotice(&protocol.OrderCancelled{OrderUUID: "co-finish-leg",
		Reason: "changeover: no robot has it yet", Code: protocol.TermNotNeeded}), "Core's end of its leg")

	if co, err := db.GetProcessChangeoverByID(coID); err != nil || co.State != domain.ChangeoverCancelled {
		t.Fatalf("the changeover after its leg ended = %+v (%v), want cancelled", co, err)
	}
	var updates []map[string]any
	for len(h.eventHub.broadcast) > 0 {
		if evt := <-h.eventHub.broadcast; evt.Type == "changeover-update" {
			data, err := json.Marshal(evt.Data)
			testutil.MustNoErr(t, err, "the update's data")
			var m map[string]any
			testutil.MustNoErr(t, json.Unmarshal(data, &m), "the update's data, read back")
			updates = append(updates, m)
		}
	}
	if len(updates) != 2 || updates[0]["action"] != "cancelling" || updates[1]["action"] != "cancelled" ||
		updates[0]["process_id"] != float64(pid) || updates[1]["process_id"] != float64(pid) {
		t.Errorf("changeover-updates = %v, want cancelling at the CANCEL and cancelled at its leg's end, for "+
			"process %d", updates, pid)
	}
}

func TestOperatorStations_SwitchNodeToTarget_Success(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "POST", "/api/processes/1/changeover/switch-node/2", nil, nil)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")
}

func TestOperatorStations_SwitchOperatorStationToTarget_Success(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "POST", "/api/processes/1/changeover/switch-station/2", nil, nil)
	assertStatus(t, resp, http.StatusOK)
	assertJSONPath(t, resp, "status", "ok")
}

// TestOperatorStations_SwitchOperatorStationToTarget_ARefusalIsTheAnswer: the
// engine's refusal of Complete Station (a changeover being cancelled,
// TestChangeoverCancel_NoReleaseAtAPositionItChanges) is what the page reads,
// not "ok".
func TestOperatorStations_SwitchOperatorStationToTarget_ARefusalIsTheAnswer(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	refusal := "the changeover is being cancelled, so the line stays on the running style"
	h.orchestration.(*stubEngine).switchStationErr = errors.New(refusal)

	resp := doRequest(t, router, "POST", "/api/processes/1/changeover/switch-station/2", nil, nil)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", refusal)
}

func TestOperatorStations_SwitchOperatorStationToTarget_InvalidStationID(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	resp := doRequest(t, router, "POST", "/api/processes/1/changeover/switch-station/bad", nil, nil)
	assertStatus(t, resp, http.StatusBadRequest)
	assertJSONPath(t, resp, "error", "invalid station id")
}

// ═══════════════════════════════════════════════════════════════════════
// Auth gating — admin-protected endpoints reject unauthenticated requests
// ═══════════════════════════════════════════════════════════════════════

func TestOperatorStations_AdminAuth_RequiresLogin(t *testing.T) {
	t.Parallel()
	_, router := newOperatorStationsRouter(t)

	endpoints := []struct {
		method string
		path   string
	}{
		{"GET", "/api/operator-stations"},
		{"POST", "/api/operator-stations"},
		{"PUT", "/api/operator-stations/1"},
		{"DELETE", "/api/operator-stations/1"},
		{"POST", "/api/operator-stations/1/move"},
		{"GET", "/api/operator-stations/1/claimed-nodes"},
		{"PUT", "/api/operator-stations/1/claimed-nodes"},
		{"POST", "/api/operator-stations/1/claimed-nodes/impact"},
		{"PUT", "/api/processes/1/positions"},
		{"POST", "/api/processes/1/positions/impact"},
		{"GET", "/api/process-nodes"},
		{"GET", "/api/process-nodes/station/1"},
		{"POST", "/api/process-nodes"},
		{"PUT", "/api/process-nodes/1"},
	}

	for _, ep := range endpoints {
		t.Run(ep.method+"_"+ep.path, func(t *testing.T) {
			resp := doRequest(t, router, ep.method, ep.path, nil, nil)
			// adminMiddleware returns 303 (browser redirect) or 401 (HTMX).
			if resp.StatusCode != http.StatusSeeOther && resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("unauthenticated %s %s: got %d, want 303 or 401",
					ep.method, ep.path, resp.StatusCode)
			}
		})
	}
}

// TestOperatorStations_PreviewChangeover_ActionsCarryCoreNodeName: the preview
// DTO names the node by its CORE name beside the free-text display name. The
// display name is process_nodes.name, editable and free; the core name is the
// identity every routing decision and the composer's picture are keyed by.
func TestOperatorStations_PreviewChangeover_ActionsCarryCoreNodeName(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	stub := h.orchestration.(*stubEngine)
	stub.previewPlan = changeover.Plan{Actions: []changeover.NodeAction{{
		NodeID: 3, NodeName: "Press front", CoreNodeName: "PLN_01", Situation: "swap", LogTag: "swap",
		SupplyOrder: &changeover.OrderSpec{Retrieve: &changeover.RetrieveOrderSpec{DeliveryNode: "PLN_01", PayloadCode: "P"}},
	}}}

	resp := doRequest(t, router, "POST", "/api/processes/1/changeover/preview", map[string]any{"to_style_id": 1}, nil)
	assertStatus(t, resp, http.StatusOK)
	var body struct {
		Actions []map[string]any `json:"actions"`
	}
	testutil.MustNoErr(t, json.NewDecoder(resp.Body).Decode(&body), "decode")
	if len(body.Actions) != 1 {
		t.Fatalf("actions = %v, want one", body.Actions)
	}
	if got := body.Actions[0]["core_node_name"]; got != "PLN_01" {
		t.Errorf("core_node_name = %v, want PLN_01", got)
	}
	if got := body.Actions[0]["node_name"]; got != "Press front" {
		t.Errorf("node_name = %v, want the display name kept", got)
	}
}

// TestClearBin_PassesTheDeclaredLayers: the clear-bin door hands the engine
// the height the panel's button posted, and none when the body carries none, and
// whether it is a held partial's UNLOAD.
func TestClearBin_PassesTheDeclaredLayers(t *testing.T) {
	t.Parallel()
	h, router := newTestHandlers(t)
	router.Post("/api/process-nodes/{id}/clear-bin", h.apiClearBin)
	stub := h.orchestration.(*stubEngine)
	for _, tc := range []struct {
		body   map[string]any
		want   string
		unload bool
	}{
		{map[string]any{"bin_type_code": "TOTE-1", "layers": 3}, "3", false},
		{map[string]any{"bin_type_code": "TOTE-1", "layers": 0}, "0", false},
		{map[string]any{"bin_type_code": "TOTE-1"}, "none", false},
		{map[string]any{"unload": true}, "none", true},
		{map[string]any{}, "none", false},
	} {
		stub.lastClearBinLayers = nil
		tc.body["bin_id"], tc.body["epoch"] = 42, 3
		resp := doRequest(t, router, "POST", "/api/process-nodes/1/clear-bin", tc.body, nil)
		assertStatus(t, resp, http.StatusOK)
		got := "none"
		if stub.lastClearBinLayers != nil {
			got = itoa(int64(*stub.lastClearBinLayers))
		}
		if got != tc.want {
			t.Errorf("body %v: the engine got layers %s, want %s", tc.body, got, tc.want)
		}
		if stub.lastClearBinUnload != tc.unload {
			t.Errorf("body %v: the engine got unload %t, want %t", tc.body, stub.lastClearBinUnload, tc.unload)
		}
	}
}

// notRefused is an engine refusal that asks nothing of anyone: the thing asked
// for is already under way (engine alreadySentError).
type notRefused struct{ error }

func (notRefused) Advisory() bool { return true }

// A second press while Core has not taken the first answers as a notice, from
// every request button and from its CANCEL: the first press is not lost, so
// the station must not show an error.
func TestOperatorStations_AlreadySentIsANoticeFromEveryButton(t *testing.T) {
	t.Parallel()
	sent := notRefused{errors.New("KS-LINE: request already sent")}
	for path, set := range map[string]func(*stubEngine){
		"/api/process-nodes/1/request":        func(s *stubEngine) { s.requestNodeMaterialErr = sent },
		"/api/process-nodes/1/finalize":       func(s *stubEngine) { s.requestProduceSwapErr = sent },
		"/api/process-nodes/1/request-empty":  func(s *stubEngine) { s.requestEmptyBinErr = sent },
		"/api/process-nodes/1/request-full":   func(s *stubEngine) { s.requestFullBinErr = sent },
		"/api/process-nodes/1/request/cancel": func(s *stubEngine) { s.cancelRequestErr = sent },
	} {
		h, router := newOperatorStationsRouter(t)
		set(h.orchestration.(*stubEngine))
		resp := doRequest(t, router, "POST", path, map[string]any{"seen": []any{}}, nil)
		assertStatus(t, resp, http.StatusBadRequest)
		var body struct {
			Error  string `json:"error"`
			Notice bool   `json:"notice"`
		}
		testutil.MustNoErr(t, json.NewDecoder(resp.Body).Decode(&body), "decode "+path)
		resp.Body.Close()
		if !body.Notice || body.Error != sent.Error() {
			t.Errorf("%s answered notice %v %q, want a notice and %q", path, body.Notice, body.Error, sent.Error())
		}
	}
}

// TestWriteTap: a LOAD, a CLEAR or a PUSH Core did answers 200, and one whose bin
// has no trip out carries the sentence, a warning where a person has something
// to do about it. A refusal is a refusal.
func TestWriteTap(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		code int
		want map[string]any
	}{
		{"done, and Core sends it", nil, http.StatusOK, map[string]any{"status": "ok"}},
		{"done, and it stays there", &engine.TripError{Done: "bin cleared", Why: "it stays at W-1"}, http.StatusOK,
			map[string]any{"status": "ok", "message": "bin cleared, but it stays at W-1", "warn": false}},
		{"done, and a person must move it", fmt.Errorf("clear bin: %w", &engine.TripError{Done: "bin cleared", Why: "Core is older", Warn: true}),
			http.StatusOK, map[string]any{"status": "ok", "message": "bin cleared, but Core is older", "warn": true}},
		{"refused", errors.New("a robot is coming for it"), http.StatusBadRequest, map[string]any{"error": "a robot is coming for it"}},
		{"sent, and Core has not answered an ask", fmt.Errorf("push bin: %w", engine.ErrAskPending), http.StatusAccepted,
			map[string]any{"status": "pending", "pending": true, "notice": askPendingNotice}},
		{"sent, and kept until Core answers", &engine.PressOut{Says: "PUSH sent, waiting for Core since 10:42", Sent: true},
			http.StatusAccepted, map[string]any{"status": "pending", "pending": true, "kept": true,
				"notice": "PUSH sent, waiting for Core since 10:42"}},
		{"not sent: the one before it is with Core", &engine.PressOut{Says: "LOAD sent, waiting for Core since 10:42"},
			http.StatusBadRequest, map[string]any{"error": "LOAD sent, waiting for Core since 10:42", "notice": true, "kept": true}},
	} {
		h, router := newOperatorStationsRouter(t)
		h.orchestration.(*stubEngine).pushBinErr = tc.err
		resp := doRequest(t, router, "POST", "/api/process-nodes/1/push-bin", map[string]any{"bin_id": 42, "epoch": 3}, nil)
		var got map[string]any
		testutil.MustNoErr(t, json.NewDecoder(resp.Body).Decode(&got), "decode")
		resp.Body.Close()
		if resp.StatusCode != tc.code || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %d %v, want %d %v", tc.name, resp.StatusCode, got, tc.code, tc.want)
		}
	}
}

// A PUSH whose ask Core has not answered within the tap's wait answers as
// every other ask's door does (writeAskPending): 202 pending with the sent
// notice, which the station holds for its ask's life, not a refusal it may
// send again at once.
func TestOperatorStations_APendingPushBinIsHeldAsAnAsk(t *testing.T) {
	t.Parallel()
	h, router := newOperatorStationsRouter(t)
	h.orchestration.(*stubEngine).pushBinErr = fmt.Errorf("push bin: %w", engine.ErrAskPending)
	resp := doRequest(t, router, "POST", "/api/process-nodes/1/push-bin", map[string]any{"bin_id": 42, "epoch": 3}, nil)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusAccepted)
	var body struct {
		Pending bool   `json:"pending"`
		Held    bool   `json:"held"`
		Notice  string `json:"notice"`
	}
	testutil.MustNoErr(t, json.NewDecoder(resp.Body).Decode(&body), "decode")
	if !body.Pending || body.Held || body.Notice != askPendingNotice {
		t.Errorf("a pending PUSH answered pending %v held %v notice %q, want pending, not held, and %q",
			body.Pending, body.Held, body.Notice, askPendingNotice)
	}
}
