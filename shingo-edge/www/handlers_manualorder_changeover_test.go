package www

import (
	"html/template"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/corecopy"
	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/service"
	"shingoedge/store/processes"
)

// buildChangeoverViewData carries nearly all of handleChangeover's and
// handleChangeoverPartial's reads, so these tests drive it across its states:
// no process, no active changeover, an active changeover with pending,
// switched and stationless node tasks. handleManualOrder's admin gate is
// TestAdminPages_AdminGate_Redirects's.

// TestManualOrder_SaysWhatBecameOfItsRequests: a request made from the form that
// waits for Core, or that Core refused, is under it wherever it stands; one
// pressed again while it waits is a notice with what it waits on, not a fault.
func TestManualOrder_SaysWhatBecameOfItsRequests(t *testing.T) {
	t.Parallel()
	h, router := newApiOrdersRouter(t)
	stub := h.engine.(*stubEngine)
	h.tmpl = template.Must(template.New("").Funcs(templateFuncs()).
		ParseFS(templatesFS, "templates/*.html", "templates/partials/*.html"))
	stub.nodeBins.ManualRequests = []domain.TilePress{{Text: "W-1: REQUEST EMPTY sent, waiting for Core since 10:42"},
		{Text: "W-2: REQUEST FULL refused: no window is free", Refused: true}}
	const want = `<div id="mo-requests"><p class="text-muted-sm">W-1: REQUEST EMPTY sent, waiting for Core since 10:42</p>` +
		`<p class="chip-warn">W-2: REQUEST FULL refused: no window is free</p></div>`
	for path, page := range map[string]http.HandlerFunc{"/manual-order": h.handleManualOrder, "/production": h.handleProduction} {
		if got := renderEdgePage(t, page, path); !strings.Contains(got, want) {
			t.Errorf("%s does not say what became of the form's requests: want %s", path, want)
		}
	}

	h.orchestration.(*stubEngine).apiRetrieveErr = &engine.PressOut{Says: "REQUEST EMPTY sent, waiting for Core since 10:42"}
	resp := doRequest(t, router, "POST", "/api/orders/retrieve", map[string]any{"retrieve_empty": true, "quantity": 1, "delivery_node": "W-1"}, nil)
	assertStatus(t, resp, http.StatusBadRequest)
	var got map[string]any
	decodeJSON(t, resp, &got)
	if got["kept"] != true || got["notice"] != true || got["error"] != "REQUEST EMPTY sent, waiting for Core since 10:42" {
		t.Errorf("the same request again answered %v, want a kept notice", got)
	}
}

func TestBuildChangeoverViewData_NilProcess(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandlers(t)

	d := h.buildChangeoverViewData(nil)
	if !d.AllNodesComplete {
		t.Errorf("AllNodesComplete: got false, want true (nil process short-circuits)")
	}
	if d.ActiveChangeover != nil {
		t.Errorf("ActiveChangeover: got %+v, want nil", d.ActiveChangeover)
	}
	if d.NodeTaskMap == nil {
		t.Error("NodeTaskMap: got nil, want initialised empty map")
	}
}

func TestBuildChangeoverViewData_ProcessWithoutActiveChangeover(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandlers(t)
	db := dbOf(h)

	pid := seedProcess(t, db, "ChangeoverNoActive")
	_ = seedStyle(t, db, "S-A", pid)
	_ = seedStyle(t, db, "S-B", pid)
	process := &processes.Process{ID: pid}

	d := h.buildChangeoverViewData(process)
	// Both styles loaded.
	if len(d.Styles) != 2 {
		t.Errorf("Styles: got %d, want 2", len(d.Styles))
	}
	if d.ActiveChangeover != nil {
		t.Errorf("ActiveChangeover: got %+v, want nil (none seeded)", d.ActiveChangeover)
	}
	// No tasks → AllNodesComplete defaults to true.
	if !d.AllNodesComplete {
		t.Error("AllNodesComplete: got false, want true (no tasks pending)")
	}
}

func TestBuildChangeoverViewData_ActiveChangeoverWithPendingNodeTasks(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandlers(t)
	db := dbOf(h)

	pid := seedProcess(t, db, "ChangeoverActive")
	fromStyleID := seedStyle(t, db, "From-Style", pid)
	toStyleID := seedStyle(t, db, "To-Style", pid)

	// Set the active style on the process so CurrentStyleName populates.
	activeStyle := fromStyleID
	testutil.MustNoErr(t, db.SetActiveStyle(pid, &activeStyle), "SetActiveStyle")

	// Seed a station + process node so the node task can attach to a station.
	stationID := seedOperatorStation(t, db, pid, "CO-CODE-1", "ChangeoverStation")
	_ = seedProcessNode(t, db, pid, stationID, "CO-NODE-A")

	// Create the changeover with one pending node task referencing the same
	// core node that we just seeded as a process node — CreateChangeover
	// matches by core_node_name and reuses the existing process_node row.
	existing, err := db.ListProcessNodesByProcess(pid)
	testutil.MustNoErr(t, err, "ListProcessNodesByProcess")
	from := fromStyleID
	_, err = service.NewChangeoverService(db).Create(
		pid,
		&from,
		toStyleID,
		"test",
		"test changeover",
		[]processes.NodeTaskInput{{
			ProcessID:    pid,
			CoreNodeName: "CO-NODE-A",
			Situation:    "switch",
			State:        "pending",
		}},
		nil,
		existing,
	)
	testutil.MustNoErr(t, err, "CreateChangeover")

	process := &processes.Process{ID: pid, ActiveStyleID: &fromStyleID}
	d := h.buildChangeoverViewData(process)

	if d.ActiveChangeover == nil {
		t.Fatal("ActiveChangeover: got nil, want loaded changeover")
	}
	if d.ActiveChangeover.State != domain.ChangeoverActive {
		t.Errorf("ActiveChangeover.State: got %q, want active", d.ActiveChangeover.State)
	}
	if d.CurrentStyleName != "From-Style" {
		t.Errorf("CurrentStyleName: got %q, want From-Style", d.CurrentStyleName)
	}
	if len(d.Stations) != 1 || d.Stations[0].OperatorStationID != stationID || d.Stations[0].Badge != "0 of 1 position done" {
		t.Errorf("Stations: got %+v, want the one station, 0 of 1 position done (its one task pending)", d.Stations)
	}
	if len(d.NodeTaskMap[stationID]) != 1 {
		t.Errorf("NodeTaskMap[stationID]: got %d, want 1", len(d.NodeTaskMap[stationID]))
	}
	// Pending node task → AllNodesComplete must be false.
	if d.AllNodesComplete {
		t.Error("AllNodesComplete: got true, want false (pending task present)")
	}
}

func TestBuildChangeoverViewData_AllSwitchedTasksMarkComplete(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandlers(t)
	db := dbOf(h)

	pid := seedProcess(t, db, "ChangeoverAllSwitched")
	from := seedStyle(t, db, "From2", pid)
	to := seedStyle(t, db, "To2", pid)
	activeStyle := from
	testutil.MustNoErr(t, db.SetActiveStyle(pid, &activeStyle), "SetActiveStyle")
	stationID := seedOperatorStation(t, db, pid, "CO-CODE-2", "Station2")
	_ = seedProcessNode(t, db, pid, stationID, "CO-NODE-B")

	existing, _ := db.ListProcessNodesByProcess(pid)
	fromCopy := from
	cid, err := service.NewChangeoverService(db).Create(
		pid, &fromCopy, to, "tester", "",
		[]processes.NodeTaskInput{{
			ProcessID:    pid,
			CoreNodeName: "CO-NODE-B",
			Situation:    "switch",
			State:        "switched", // already considered complete by the helper
		}},
		nil,
		existing,
	)
	testutil.MustNoErr(t, err, "CreateChangeover")
	_ = cid

	process := &processes.Process{ID: pid, ActiveStyleID: &from}
	d := h.buildChangeoverViewData(process)
	if !d.AllNodesComplete {
		t.Error("AllNodesComplete: got false, want true (only switched tasks)")
	}
}

// ═══════════════════════════════════════════════════════════════════════
// Central node tasks bucket — when a node task's process node has no
// operator station, it lands in CentralNodeTasks instead of NodeTaskMap.
// ═══════════════════════════════════════════════════════════════════════

func TestBuildChangeoverViewData_CentralNodeTasksWhenNoStation(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandlers(t)
	db := dbOf(h)

	pid := seedProcess(t, db, "ChangeoverCentral")
	from := seedStyle(t, db, "FromC", pid)
	to := seedStyle(t, db, "ToC", pid)
	activeStyle := from
	testutil.MustNoErr(t, db.SetActiveStyle(pid, &activeStyle), "SetActiveStyle")
	// Process node with stationID=0 → OperatorStationID nil.
	_ = seedProcessNode(t, db, pid, 0, "CO-CENTRAL-A")

	existing, _ := db.ListProcessNodesByProcess(pid)
	fromCopy := from
	if _, err := service.NewChangeoverService(db).Create(
		pid, &fromCopy, to, "tester", "", // no station tasks
		[]processes.NodeTaskInput{{
			ProcessID:    pid,
			CoreNodeName: "CO-CENTRAL-A",
			Situation:    "switch",
			State:        "pending",
		}},
		nil,
		existing,
	); err != nil {
		t.Fatalf("CreateChangeover: %v", err)
	}

	process := &processes.Process{ID: pid, ActiveStyleID: &from}
	d := h.buildChangeoverViewData(process)

	if len(d.CentralNodeTasks) != 1 {
		t.Errorf("CentralNodeTasks: got %d, want 1 (unstationed node task)",
			len(d.CentralNodeTasks))
	}
	if d.AllNodesComplete {
		t.Error("AllNodesComplete: got true, want false (pending central task)")
	}
}

// TestStationBadge: a station card's badge is how many of its positions are
// done by the cutover gate's rule, with nothing stored, in floor words: never
// "waiting" (a node task's state beside it) or a code word. An unchanged
// position is done from the start.
func TestStationBadge(t *testing.T) {
	t.Parallel()
	task := func(state domain.NodeTaskState, situation string) changeoverNodeView {
		return changeoverNodeView{NodeTask: domain.NodeTask{State: state}, Situation: situation}
	}
	swap := task(domain.NodeTaskSwapRequired, "swap")
	switched := task(domain.NodeTaskSwitched, "swap")
	unchanged := task(domain.NodeTaskUnchanged, "unchanged")
	for _, c := range []struct {
		name  string
		tasks []changeoverNodeView
		want  string
	}{
		{"none done", []changeoverNodeView{swap, swap}, "0 of 2 positions done"},
		{"one switched", []changeoverNodeView{swap, switched}, "1 of 2 positions done"},
		{"an unchanged position beside one to swap", []changeoverNodeView{unchanged, swap}, "1 of 2 positions done"},
		{"all done", []changeoverNodeView{switched, unchanged}, "2 of 2 positions done"},
		{"one position, not done", []changeoverNodeView{swap}, "0 of 1 position done"},
		{"no positions", nil, "no positions"},
	} {
		if got := stationBadge(c.tasks); got != c.want {
			t.Errorf("%s: badge %q, want %q", c.name, got, c.want)
		}
	}
}

// TestChangeoverPage_StartIsGreyUntilTheBinsAreKnown: the page's Start
// Changeover is not pressable while this station has had no bins from Core, on
// the page and on the partial that redraws it. With the bins a restart kept it
// is: the START asks Core, and says so when Core is away.
func TestChangeoverPage_StartIsGreyUntilTheBinsAreKnown(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandlers(t)
	h.tmpl = template.Must(template.New("").Funcs(templateFuncs()).
		ParseFS(templatesFS, "templates/*.html", "templates/partials/*.html"))
	pid := seedProcess(t, dbOf(h), "SYN-PROCESS")
	stub := h.engine.(*stubEngine)
	const start = `data-action="startProcessChangeover"`
	for _, tc := range []struct {
		name string
		bins engine.NodeBinsState
		want string
	}{
		{"nothing from Core yet", engine.NodeBinsState{}, start + ` disabled title="Core has not answered">Start Changeover</button>`},
		{"the bins a restart kept", engine.NodeBinsState{Held: true, Why: corecopy.NotActableNoAck}, start + `>Start Changeover</button>`},
		{"Core heard", engine.NodeBinsState{Held: true}, start + `>Start Changeover</button>`},
	} {
		stub.nodeBins = tc.bins
		for path, fn := range map[string]http.HandlerFunc{
			"/changeover": h.handleChangeover, "/changeover/partial": h.handleChangeoverPartial,
		} {
			rec := httptest.NewRecorder()
			fn(rec, httptest.NewRequest(http.MethodGet, path+"?process="+strconv.FormatInt(pid, 10), nil))
			if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, tc.want) {
				t.Errorf("%s, %s: status %d, want %s in\n%s", path, tc.name, rec.Code, tc.want, body)
			}
		}
	}
}
