//go:build docker

package www

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

// kanban_endpoints_docker_test.go — the one save the kanban card writes
// through (POST /api/nodes/kanban/save), and what its GET reads back. The save
// writes no retired property key, and ignores an overflow sent with it.

func TestKanban_TheKanbanEndpoints(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	grpID, err := db.CreateNodeGroup("GRP-KB")
	testutil.MustNoErr(t, err, "create group")
	testdb.MarkGroup(t, db, grpID)
	for i := 1; i <= 4; i++ {
		testutil.MustNoErr(t, db.CreateNode(&nodes.Node{
			Name: fmt.Sprintf("GRP-KB-P%d", i), ParentID: &grpID, Enabled: true,
		}), "create position")
	}
	z45, err := db.CreateNodeGroup("GRP-KB-Z45")
	testutil.MustNoErr(t, err, "z45")
	testdb.MarkGroup(t, db, z45)
	z32, err := db.CreateNodeGroup("GRP-KB-Z32")
	testutil.MustNoErr(t, err, "z32")
	testdb.MarkGroup(t, db, z32)
	small := mintBinType(t, db, "KB-SMALL").ID

	post := func(body map[string]any, wantCode int) map[string]any {
		t.Helper()
		body["group_node_id"] = grpID
		body["was_supports"] = []int64{}
		rec := postJSON(t, h.apiKanbanSave, "/api/nodes/kanban/save", body)
		if rec.Code != wantCode {
			t.Fatalf("status %d, want %d; body=%s", rec.Code, wantCode, rec.Body.String())
		}
		var out map[string]any
		testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &out), "decode")
		return out
	}

	post(map[string]any{"strict_sourcing": true, "maintenance_station": "edge.1", "overflow_destination": "GRP-KB-Z45",
		"levels":          []map[string]any{{"bin_type_id": small, "want": 1}},
		"source_node_ids": []int64{z32, z45}}, http.StatusOK)

	rec := getPlain(t, h.apiKanban, fmt.Sprintf("/api/nodes/kanban?id=%d", grpID))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: status %d", rec.Code)
	}
	var cfg struct {
		Strict   bool                 `json:"strict_sourcing"`
		Station  string               `json:"maintenance_station"`
		Overflow string               `json:"overflow_destination"`
		Levels   []store.KanbanLevel  `json:"levels"`
		Sources  []store.KanbanSource `json:"sources"`
	}
	testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &cfg), "decode")
	if !cfg.Strict || cfg.Station != "edge.1" || cfg.Overflow != "" {
		t.Errorf("settings = %+v", cfg)
	}
	if len(cfg.Levels) != 1 {
		t.Errorf("levels = %+v", cfg.Levels)
	}
	if len(cfg.Sources) != 2 || cfg.Sources[0].SourceNodeName != "GRP-KB-Z32" || cfg.Sources[1].Rank != 2 {
		t.Errorf("sources = %+v", cfg.Sources)
	}
	for _, key := range []string{"strict_sourcing", "maintenance_station", "overflow_destination"} {
		if got := db.GetNodeProperty(grpID, key); got != "" {
			t.Errorf("property %s = %q on a kanban", key, got)
		}
	}
	rows, err := db.ListEntityAudit("node", grpID)
	testutil.MustNoErr(t, err, "audit")
	if len(rows) != 6 {
		t.Errorf("audit rows = %d, want 6: strict, station, level, its pool, two sources", len(rows))
	}

	// A refusal is a 409 with the rule's sentence, and writes nothing.
	out := post(map[string]any{"source_node_ids": []int64{grpID}}, http.StatusConflict)
	if out["error"] == nil {
		t.Errorf("no sentence: %+v", out)
	}
	if got, err := db.ListKanbanSources(grpID); err != nil {
		t.Fatal(err)
	} else if len(got) != 2 {
		t.Errorf("a refused list was written: %+v", got)
	}

	// A malformed request is the request's fault.
	if rec := postJSON(t, h.apiKanbanSave, "/api/nodes/kanban/save", map[string]any{"group_node_id": grpID,
		"was_supports": []int64{}, "levels": []map[string]any{{"want": 1}}}); rec.Code != http.StatusBadRequest {
		t.Errorf("a level with no bin type: status %d, want 400", rec.Code)
	}
}

// TestKanban_TheOneSaveDoor: the card's one save. Every part it carries is written in one
// save, an absent key leaves its part as stored, and each refusal writes nothing: a save
// over a stale read of the supports, a rule, and the holds-bins question until it is
// answered with force.
func TestKanban_TheOneSaveDoor(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	grpID, err := db.CreateNodeGroup("GRP-SAVE")
	testutil.MustNoErr(t, err, "create group")
	testdb.MarkGroup(t, db, grpID)
	pos := &nodes.Node{Name: "GRP-SAVE-P1", ParentID: &grpID, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(pos), "position")
	press := &nodes.Node{Name: "SAVE-PRESS", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(press), "supported position")
	src, err := db.CreateNodeGroup("GRP-SAVE-SRC")
	testutil.MustNoErr(t, err, "source")
	testdb.MarkGroup(t, db, src)
	small := mintBinType(t, db, "SAVE-SMALL").ID

	save := func(body map[string]any, wantCode int) map[string]any {
		t.Helper()
		body["group_node_id"] = grpID
		rec := postJSON(t, h.apiKanbanSave, "/api/nodes/kanban/save", body)
		if rec.Code != wantCode {
			t.Fatalf("status %d, want %d; body=%s", rec.Code, wantCode, rec.Body.String())
		}
		var out map[string]any
		testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &out), "decode")
		return out
	}
	stored := func(label string, strict bool, want int, supports, sources []int64) {
		t.Helper()
		k, err := h.engine.NodeService().GetKanban(grpID)
		testutil.MustNoErr(t, err, "read back")
		var sups, srcs []int64
		for _, s := range k.Supports {
			sups = append(sups, s.ProcessNodeID)
		}
		for _, s := range k.Sources {
			srcs = append(srcs, s.SourceNodeID)
		}
		if k.StrictSourcing != strict || k.MaintenanceStation != "edge.1" || len(k.Levels) != 1 || k.Levels[0].Want != want ||
			fmt.Sprint(sups) != fmt.Sprint(supports) || fmt.Sprint(srcs) != fmt.Sprint(sources) {
			t.Errorf("%s: strict %v, station %q, levels %+v, supports %v, sources %v; want strict %v, edge.1, one level at %d, supports %v, sources %v",
				label, k.StrictSourcing, k.MaintenanceStation, k.Levels, sups, srcs, strict, want, supports, sources)
		}
	}
	level := func(want int) []map[string]any { return []map[string]any{{"bin_type_id": small, "want": want}} }
	sups := []int64{press.ID}

	out := save(map[string]any{"was_supports": []int64{}, "maintenance_station": "edge.1", "levels": level(1),
		"process_node_ids": sups, "source_node_ids": []int64{src}}, http.StatusOK)
	if out["ok"] != true {
		t.Errorf("answer = %+v, want ok", out)
	}
	stored("every part at once", false, 1, sups, []int64{src})

	out = save(map[string]any{"was_supports": []int64{}, "levels": level(2)}, http.StatusConflict)
	if out["error"] != "Changed since you opened it." || out["needs_force"] != nil {
		t.Errorf("a save over a stale read: %+v", out)
	}
	stored("after the stale save", false, 1, sups, []int64{src})

	out = save(map[string]any{"was_supports": sups, "levels": level(3), "source_node_ids": []int64{grpID}}, http.StatusConflict)
	if out["error"] == nil || out["needs_force"] != nil {
		t.Errorf("a rule's refusal: %+v", out)
	}
	stored("after the refusal", false, 1, sups, []int64{src})

	save(map[string]any{"was_supports": sups, "levels": level(2)}, http.StatusOK)
	stored("a save of the level alone", false, 2, sups, []int64{src})

	b := &bins.Bin{BinTypeID: small, Label: "SAVE-CART", NodeID: &pos.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(b), "a cart in the kanban")
	out = save(map[string]any{"was_supports": sups, "strict_sourcing": true, "process_node_ids": []int64{}}, http.StatusConflict)
	if out["needs_force"] != true || out["error"] == nil {
		t.Errorf("the holds-bins question: %+v", out)
	}
	stored("before the answer", false, 2, sups, []int64{src})
	save(map[string]any{"was_supports": sups, "strict_sourcing": true, "process_node_ids": []int64{}, "force": true}, http.StatusOK)
	stored("answered", true, 2, nil, []int64{src})

	if rec := postJSON(t, h.apiKanbanSave, "/api/nodes/kanban/save",
		map[string]any{"group_node_id": grpID, "levels": level(4)}); rec.Code != http.StatusBadRequest {
		t.Errorf("no was_supports: status %d, want 400", rec.Code)
	}
}
