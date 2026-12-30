package www

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/engine"
)

// handlers_station_counters_test.go — the station-counter routes over the stub
// engine: a refusal is a 400 carrying its sentence.

func stationDo(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	h, r := newTestHandlers(t)
	r.Get("/api/processes/{id}/station-counters", h.apiListStationCounters)
	r.Post("/api/processes/{id}/station-counters", h.apiCreateStationCounter)
	r.Put("/api/station-counters/{id}", h.apiUpdateStationCounter)
	r.Delete("/api/station-counters/{id}", h.apiDeleteStationCounter)
	r.Put("/api/processes/{id}/counted-at", h.apiSetCountedAt)
	r.Get("/api/processes/{id}/countable", h.apiStationCountables)
	r.Get("/api/processes/{id}/counting-slots", h.apiCountingSlots)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec.Code, rec.Body.String()
}

func TestStationCounterRoutes(t *testing.T) {
	t.Parallel()
	code, body := stationDo(t, http.MethodGet, "/api/processes/1/station-counters", "")
	var list []map[string]any
	if code != http.StatusOK || json.Unmarshal([]byte(body), &list) != nil || len(list) != 1 || list[0]["tag_name"] != "STATION_01" {
		t.Errorf("list 1: %d %s", code, body)
	}
	if code, body := stationDo(t, http.MethodGet, "/api/processes/2/station-counters", ""); code != http.StatusOK || body != "[]\n" {
		t.Errorf("list 2: %d %q, want []", code, body)
	}
	if code, _ := stationDo(t, http.MethodPost, "/api/processes/1/station-counters", `{"label":"load station","tag_name":"STATION_02"}`); code != http.StatusOK {
		t.Errorf("create = %d, want 200", code)
	}
	if code, body := stationDo(t, http.MethodPost, "/api/processes/2/station-counters", `{"tag_name":"X"}`); code != http.StatusBadRequest || !strings.Contains(body, "no production counter wired") {
		t.Errorf("create refused = %d %s, want 400 with the sentence", code, body)
	}
	if code, _ := stationDo(t, http.MethodPut, "/api/station-counters/7", `{"label":"load station","tag_name":"STATION_03"}`); code != http.StatusOK {
		t.Errorf("update = %d", code)
	}
	if code, _ := stationDo(t, http.MethodDelete, "/api/station-counters/7", ""); code != http.StatusOK {
		t.Errorf("delete = %d", code)
	}
	if code, _ := stationDo(t, http.MethodPut, "/api/processes/1/counted-at", `{"bindings":[{"node_id":1,"line_counter_id":7}]}`); code != http.StatusOK {
		t.Errorf("bind = %d", code)
	}
	if code, body := stationDo(t, http.MethodPut, "/api/processes/1/counted-at", `{"bindings":[{"node_id":1,"line_counter_id":7},{"node_id":2,"line_counter_id":7}]}`); code != http.StatusBadRequest || !strings.Contains(body, "no live style consumes") {
		t.Errorf("bind refused = %d %s", code, body)
	}
	// The dry run: every position of the process in one read.
	want := `{"1":{"countable":true,"refusal":""},"2":{"countable":false,"refusal":"no live style consumes there"}}` + "\n"
	if code, body := stationDo(t, http.MethodGet, "/api/processes/1/countable", ""); code != http.StatusOK || body != want {
		t.Errorf("dry run = %d %q, want %q", code, body, want)
	}
}

// TestCountingRoutes_CarryTheSlotsAndTheStopLabelled: the Counting block's
// slots read carries the MES slots, each labelled with where its reading came
// from (the watch: discovered), the counted one marked; a process with none
// answers [] rather than null. The
// station counters' read carries each card's strokes since its last click and
// whether that is a stop.
func TestCountingRoutes_CarryTheSlotsAndTheStopLabelled(t *testing.T) {
	t.Parallel()
	code, body := stationDo(t, http.MethodGet, "/api/processes/1/counting-slots", "")
	var eol struct {
		Slots []map[string]any `json:"slots"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &eol) != nil || len(eol.Slots) != 2 {
		t.Fatalf("counting slots 1: %d %s, want two slots", code, body)
	}
	for _, s := range eol.Slots {
		if s["label"] != "discovered" {
			t.Errorf("slot %v is labelled %v, want discovered", s["slot"], s["label"])
		}
	}
	if c := eol.Slots[0]; c["counted"] != true || c["rising"] != true || c["catid"] != "1001" || c["part"] != true || c["count"] != float64(53) {
		t.Errorf("the counted slot = %v, want counted, rising, CATID 1001 (a part), count 53", c)
	}
	if c := eol.Slots[1]; c["counted"] != false || c["part"] != false || c["rising"] != false {
		t.Errorf("slot 2 = %v, want not counted, no part, not rising", c)
	}
	if code, body := stationDo(t, http.MethodGet, "/api/processes/2/counting-slots", ""); code != http.StatusOK || !strings.Contains(body, `"slots":[]`) {
		t.Errorf("counting slots 2: %d %s, want \"slots\":[]", code, body)
	}
	code, body = stationDo(t, http.MethodGet, "/api/processes/1/station-counters", "")
	var cards []map[string]any
	if code != http.StatusOK || json.Unmarshal([]byte(body), &cards) != nil || len(cards) != 1 ||
		cards[0]["strokes_since_click"] != float64(25) || cards[0]["stopped"] != true {
		t.Errorf("station counters 1: %d %s, want the card's 25 strokes since its last click, stopped", code, body)
	}
}

// TestStationCounterRoutes_CarryTheSecondTag: the save's request carries the
// second tag to the engine (a create's tag_name_2 is its second tag; an
// update's "" removes it and one left out keeps it), and the create's answer
// and the list carry tag_name_2.
func TestStationCounterRoutes_CarryTheSecondTag(t *testing.T) {
	t.Parallel()
	h, r := newTestHandlers(t)
	r.Get("/api/processes/{id}/station-counters", h.apiListStationCounters)
	r.Post("/api/processes/{id}/station-counters", h.apiCreateStationCounter)
	r.Put("/api/station-counters/{id}", h.apiUpdateStationCounter)
	stub := h.orchestration.(*stubEngine)
	do := func(method, path, body string) (int, string) {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec.Code, rec.Body.String()
	}
	code, body := do(http.MethodPost, "/api/processes/1/station-counters",
		`{"label":"op 20","tag_name":"Sta020_Fix1_T1.Prod_Tool_1_CNT.ACC","tag_name_2":"Sta020_Fix2_T1.Prod_Tool_1_CNT.ACC"}`)
	var created map[string]any
	if code != http.StatusOK || json.Unmarshal([]byte(body), &created) != nil ||
		created["tag_name_2"] != "Sta020_Fix2_T1.Prod_Tool_1_CNT.ACC" {
		t.Errorf("create = %d %s, want the second tag carried", code, body)
	}
	for _, c := range []struct{ body, want string }{
		{`{"label":"op 20","tag_name":"A","tag_name_2":""}`, `op 20|A|`},
		{`{"label":"op 20","tag_name":"A","tag_name_2":"B"}`, `op 20|A|B`},
		{`{"label":"op 20","tag_name":"A"}`, `op 20|A|<nil>`},
	} {
		if code, body := do(http.MethodPut, "/api/station-counters/7", c.body); code != http.StatusOK {
			t.Errorf("update %s = %d %s", c.body, code, body)
		}
		if got := strings.Join(stub.lastUpdateStationCounter, "|"); got != c.want {
			t.Errorf("update %s reached the engine as %q, want %q", c.body, got, c.want)
		}
	}
	code, body = do(http.MethodGet, "/api/processes/1/station-counters", "")
	var list []map[string]any
	if code != http.StatusOK || json.Unmarshal([]byte(body), &list) != nil || len(list) != 1 {
		t.Fatalf("list = %d %s", code, body)
	}
	if v, ok := list[0]["tag_name_2"]; !ok || v != "" {
		t.Errorf("list row = %v, want tag_name_2 present (\"\" for none)", list[0])
	}
}

// TestStationCounterSave_NamesItsPLC: through the routes and the real engine, a
// station counter reads the PLC its save names, and the production counter's
// where it names none (a page from before the field). A counter keeps its PLC:
// an update that names another is refused, and one that names none or its own
// saves.
func TestStationCounterSave_NamesItsPLC(t *testing.T) {
	t.Parallel()
	h, r := newTestHandlers(t)
	db := dbOf(h)
	h.orchestration = engine.New(engine.Config{AppConfig: config.Defaults(), DB: db, LogFunc: t.Logf})
	r.Get("/api/processes/{id}/station-counters", h.apiListStationCounters)
	r.Post("/api/processes/{id}/station-counters", h.apiCreateStationCounter)
	r.Put("/api/station-counters/{id}", h.apiUpdateStationCounter)
	pid, err := db.CreateProcess("TWO-PLC", "", "PLC-1", "MES_Cell.Prod_Counter_01", true)
	testutil.MustNoErr(t, err, "process")
	do := func(method, path, body string) (int, string) {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec.Code, rec.Body.String()
	}
	list := fmt.Sprintf("/api/processes/%d/station-counters", pid)
	for _, body := range []string{`{"label":"one","tag_name":"Sta010.Count"}`,
		`{"label":"two","plc_name":"PLC-2","tag_name":"Sta010.Count"}`} {
		if code, said := do(http.MethodPost, list, body); code != http.StatusOK {
			t.Errorf("create %s = %d %s", body, code, said)
		}
	}
	rows := func(when, want string) map[string]int64 {
		t.Helper()
		_, body := do(http.MethodGet, list, "")
		var got []struct {
			ID      int64  `json:"id"`
			Label   string `json:"label"`
			PLCName string `json:"plc_name"`
			TagName string `json:"tag_name"`
		}
		testutil.MustNoErr(t, json.Unmarshal([]byte(body), &got), "the list")
		ids, said := map[string]int64{}, ""
		for _, c := range got {
			ids[c.Label] = c.ID
			said += fmt.Sprintf("%s: %s %s; ", c.Label, c.PLCName, c.TagName)
		}
		if said != want {
			t.Errorf("%s the counters are %q, want %q", when, said, want)
		}
		return ids
	}
	two := rows("after the saves", "one: PLC-1 Sta010.Count; two: PLC-2 Sta010.Count; ")["two"]
	for _, c := range []struct {
		body string
		want int
	}{
		{`{"label":"two","plc_name":"PLC-1","tag_name":"Sta020.Count"}`, http.StatusBadRequest},
		{`{"label":"two","plc_name":"PLC-2","tag_name":"Sta020.Count"}`, http.StatusOK},
		{`{"label":"two","tag_name":"Sta030.Count"}`, http.StatusOK},
	} {
		if code, said := do(http.MethodPut, fmt.Sprintf("/api/station-counters/%d", two), c.body); code != c.want {
			t.Errorf("update %s = %d %s, want %d", c.body, code, said, c.want)
		}
	}
	rows("after the updates", "one: PLC-1 Sta010.Count; two: PLC-2 Sta030.Count; ")
}
