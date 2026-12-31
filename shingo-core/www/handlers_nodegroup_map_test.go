//go:build docker

package www

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/scenerow/scenerowtest"
	"shingocore/store"
	"shingocore/store/nodes"
)

// The group doors against a synced map: the synthetic scene of scenerowtest is
// stored, and a group's slots carry its bin locations' names.

// rowGroup stores the synthetic scene and makes a group with one lane holding
// ROW_1..ROW_4 front to back (the map's row, entered from LM10), marked with a
// spot the scene does not hold.
func rowGroup(t *testing.T, db *store.DB, name string) (grp, lane *nodes.Node, slots []*nodes.Node) {
	t.Helper()
	testutil.MustNoErr(t, db.ReplaceAreaScene(scenerowtest.Area, scenerowtest.Points(), scenerowtest.Edges()),
		"store the synthetic scene")
	grpID, err := db.CreateNodeGroup(name)
	testutil.MustNoErr(t, err, "create the group")
	testdb.MarkGroup(t, db, grpID)
	laneID, err := db.AddLane(grpID, name+"-L1")
	testutil.MustNoErr(t, err, "add the lane")
	for i, slot := range []string{"ROW_1", "ROW_2", "ROW_3", "ROW_4"} {
		depth := i + 1
		n := &nodes.Node{Name: slot, ParentID: &laneID, Enabled: true, Depth: &depth}
		testutil.MustNoErr(t, db.CreateNode(n), "create "+slot)
		slots = append(slots, n)
	}
	grp, err = db.GetNode(grpID)
	testutil.MustNoErr(t, err, "read the group")
	lane, err = db.GetNode(laneID)
	testutil.MustNoErr(t, err, "read the lane")
	return grp, lane, slots
}

// TestApiNodeGroupWaitSpots_GreysTheWayInThePathAndTheLastWayOut: the picker's
// answer for the stored lane (the pop-up's list) and for a proposed one (the
// lane form's), each row with its reason and its kind (AP45, which no route
// leaves for LM10, no-route and not greyed), and with no scene synced.
func TestApiNodeGroupWaitSpots_GreysTheWayInThePathAndTheLastWayOut(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	grp, _, slots := rowGroup(t, db, "SYN-WS")
	type row struct {
		Name   string `json:"name"`
		Reason string `json:"reason"`
		Kind   string `json:"kind"`
	}
	type answer struct {
		Synced bool   `json:"synced"`
		WayIn  string `json:"way_in"`
		Rows   []row  `json:"rows"`
	}
	ask := func(body map[string]any) (answer, map[string]row) {
		t.Helper()
		rec := postJSON(t, h.apiNodeGroupWaitSpots, "/api/nodegroup/wait-spots", body)
		if rec.Code != http.StatusOK {
			t.Fatalf("wait-spots %v: %d %s", body, rec.Code, rec.Body.String())
		}
		var a answer
		testutil.MustNoErr(t, json.NewDecoder(rec.Body).Decode(&a), "decode the answer")
		rows := map[string]row{}
		for _, r := range a.Rows {
			rows[r.Name] = r
		}
		return a, rows
	}
	a, rows := ask(map[string]any{"group_id": grp.ID, "picked": []string{"LM20"}})
	if !a.Synced || a.WayIn != "LM10" {
		t.Errorf("stored lane: synced %v way in %q, want true LM10", a.Synced, a.WayIn)
	}
	for name, want := range map[string]row{
		"LM10": {Reason: "The lane's way in", Kind: "way-in"},
		"AP12": {Reason: "On the lane's path", Kind: "on-path"},
		"LM30": {Reason: "With LM20, closes both ways out", Kind: "closes-exits"},
		"LM20": {Kind: "pickable"},
		"LM50": {Kind: "pickable"},
		"AP45": {Kind: "no-route"},
	} {
		if got, ok := rows[name]; !ok || got.Reason != want.Reason || got.Kind != want.Kind {
			t.Errorf("stored lane: %s = %q %q (listed %v), want %q %q", name, got.Reason, got.Kind, ok, want.Reason, want.Kind)
		}
	}

	// A proposed lane of the back two slots, as the lane form asks before a Save.
	_, rows = ask(map[string]any{"group_id": grp.ID, "picked": []string{},
		"lanes": []map[string]any{{"id": 0, "name": "NEW", "slots": []int64{slots[2].ID, slots[3].ID}}}})
	if r := rows["AP12"]; r.Reason != "On the lane's path" || r.Kind != "on-path" {
		t.Errorf("proposed lane: AP12 %q %q, want the path, on-path", r.Reason, r.Kind)
	}
	if r := rows["LM10"]; r.Reason != "The lane's way in" || r.Kind != "way-in" {
		t.Errorf("proposed lane: LM10 %q %q, want the way in, way-in", r.Reason, r.Kind)
	}
	if r := rows["LM50"]; r.Reason != "" || r.Kind != "pickable" {
		t.Errorf("proposed lane: LM50 %q %q, want no reason, pickable", r.Reason, r.Kind)
	}

	_, err := db.Exec(`DELETE FROM scene_edges; DELETE FROM scene_points`)
	testutil.MustNoErr(t, err, "unsync the scene")
	if a, _ := ask(map[string]any{"group_id": grp.ID}); a.Synced || len(a.Rows) != 0 || a.WayIn != "" {
		t.Errorf("no scene: %+v, want unsynced with no rows", a)
	}
}

// TestApiGetGroupLayout_TheGroupAsThePopUpDrawsIt: the GET answers the group's
// settings, its lane front to back, its waiting spots, the map's reading, the
// kanban's state and the layout's version (the store's, which moves with it);
// a flat group the map shows as a row is suggested front to back; a waiting
// spot with no route to the way in (SYN-SIDE's LM50) is marked; and the Nodes
// page marks each card with the word the GET answers.
func TestApiGetGroupLayout_TheGroupAsThePopUpDrawsIt(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	grp, lane, slots := rowGroup(t, db, "SYN-GET")
	testutil.MustNoErr(t, db.SetNodeProperty(grp.ID, nodes.PropGroupWaitPoints, "LM20,GONE"), "waiting spots")
	testutil.MustNoErr(t, db.SetNodeProperty(grp.ID, "retrieve_algorithm", "COST"), "an algorithm")

	type answer struct {
		Version string `json:"version"`
		Group   struct {
			ID                int64  `json:"id"`
			Name              string `json:"name"`
			RetrieveAlgorithm string `json:"retrieve_algorithm"`
			Enabled           bool   `json:"enabled"`
		} `json:"group"`
		Direct []struct {
			ID int64 `json:"id"`
		} `json:"direct"`
		Lanes []struct {
			ID    int64 `json:"id"`
			Slots []struct {
				ID    int64 `json:"id"`
				Depth int   `json:"depth"`
			} `json:"slots"`
		} `json:"lanes"`
		WaitPoints []string `json:"wait_points"`
		Map        struct {
			Synced  bool   `json:"synced"`
			Line    string `json:"line"`
			Suggest *struct {
				WayIn string  `json:"way_in"`
				Slots []int64 `json:"slots"`
			} `json:"suggest"`
			Lanes []struct {
				LaneID  int64    `json:"lane_id"`
				WayIn   string   `json:"way_in"`
				Path    []string `json:"path"`
				Differs bool     `json:"differs"`
			} `json:"lanes"`
			SpotsMissing []string `json:"spots_missing"`
			SpotsNoRoute []string `json:"spots_no_route"`
			Mark         string   `json:"mark"`
		} `json:"map"`
		Kanban struct {
			State string `json:"state"`
		} `json:"kanban"`
	}
	get := func(id int64) answer {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/nodegroup/layout?id="+strconv.FormatInt(id, 10), nil)
		rec := httptest.NewRecorder()
		h.apiGetGroupLayout(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %d: %d %s", id, rec.Code, rec.Body.String())
		}
		var a answer
		testutil.MustNoErr(t, json.NewDecoder(rec.Body).Decode(&a), "decode")
		return a
	}

	a := get(grp.ID)
	if a.Group.ID != grp.ID || a.Group.Name != grp.Name || a.Group.RetrieveAlgorithm != "COST" || !a.Group.Enabled {
		t.Errorf("group = %+v", a.Group)
	}
	if len(a.Lanes) != 1 || a.Lanes[0].ID != lane.ID || len(a.Lanes[0].Slots) != 4 ||
		a.Lanes[0].Slots[0].ID != slots[0].ID || a.Lanes[0].Slots[3].Depth != 4 || len(a.Direct) != 0 {
		t.Errorf("layout = direct %v lanes %+v, want one lane ROW_1..ROW_4", a.Direct, a.Lanes)
	}
	if strings.Join(a.WaitPoints, ",") != "LM20,GONE" || a.Kanban.State != "off" {
		t.Errorf("wait points %v kanban %q", a.WaitPoints, a.Kanban.State)
	}
	if v, err := db.GroupLayoutVersion(grp.ID); err != nil || a.Version == "" || a.Version != v {
		t.Errorf("version %q, want the store's %q (%v)", a.Version, v, err)
	}
	if !a.Map.Synced || len(a.Map.Lanes) != 1 || a.Map.Lanes[0].WayIn != "LM10" || a.Map.Lanes[0].Differs ||
		strings.Join(a.Map.SpotsMissing, ",") != "GONE" || a.Map.SpotsNoRoute == nil || len(a.Map.SpotsNoRoute) != 0 ||
		a.Map.Line != "Entered from LM10." || a.Map.Suggest != nil ||
		a.Map.Mark != "spot-missing" {
		t.Errorf("map = %+v", a.Map)
	}

	// The same slots as separate spots of a group with no lane: a suggestion.
	flatID, err := db.CreateNodeGroup("SYN-GET-FLAT")
	testutil.MustNoErr(t, err, "a flat group")
	for _, slot := range slices.Backward(slots) {
		testutil.MustNoErr(t, db.ReparentNode(slot.ID, &flatID, 0), "move a slot into the flat group")
	}
	f := get(flatID)
	if get(grp.ID).Version == a.Version {
		t.Error("the version stayed when the lane's slots left")
	}
	if f.Map.Suggest == nil || f.Map.Suggest.WayIn != "LM10" || len(f.Map.Suggest.Slots) != 4 ||
		f.Map.Suggest.Slots[0] != slots[0].ID || f.Map.Line != "One row of 4, entered from LM10." || f.Map.Mark != "row" {
		t.Errorf("flat group: map = %+v suggest %+v", f.Map, f.Map.Suggest)
	}

	// SYN-SIDE as it stands: SIDE_B then SIDE_A behind LM41, LM50 its waiting
	// spot, which no route joins to LM41: marked, on the GET and the card.
	sideID, err := db.CreateNodeGroup("SYN-GET-SIDE")
	testutil.MustNoErr(t, err, "the side group")
	testdb.MarkGroup(t, db, sideID)
	sideLane, err := db.AddLane(sideID, "SYN-GET-SIDE-L1")
	testutil.MustNoErr(t, err, "the side lane")
	for i, slot := range []string{"SIDE_B", "SIDE_A"} {
		depth := i + 1
		testutil.MustNoErr(t, db.CreateNode(&nodes.Node{Name: slot, ParentID: &sideLane, Enabled: true, Depth: &depth}), "create "+slot)
	}
	testutil.MustNoErr(t, db.SetNodeProperty(sideID, nodes.PropGroupWaitPoints, "LM50"), "the side waiting spot")
	if sd := get(sideID); strings.Join(sd.Map.SpotsNoRoute, ",") != "LM50" || sd.Map.Mark != "spot-no-route" {
		t.Errorf("SYN-SIDE: map = %+v, want LM50 with no route, marked spot-no-route", sd.Map)
	}

	pd, err := getNodesPageData(&nodesPageDataAdapter{ns: h.engine.NodeService(), bs: h.engine.BinService()})
	testutil.MustNoErr(t, err, "page data")
	if pd.MapMarks[flatID] != "row" || pd.MapMarks[grp.ID] != "spot-missing" || pd.MapMarks[sideID] != "spot-no-route" {
		t.Errorf("card marks = %v, want %d row, %d spot-missing and %d spot-no-route", pd.MapMarks, flatID, grp.ID, sideID)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/nodegroup/layout?id="+strconv.FormatInt(lane.ID, 10), nil)
	rec := httptest.NewRecorder()
	h.apiGetGroupLayout(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("GET of a lane: %d, want 400", rec.Code)
	}
}
