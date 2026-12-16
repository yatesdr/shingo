//go:build docker

package www

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
)

// Characterization tests for the node form handlers (handleNodeCreate,
// handleNodeUpdate): the writes, through NodeService.ApplyAssignments, the
// NodeUpdated emit ("created" or "updated"), and the 303 SeeOther to /nodes.

// postForm drives a form-based handler with url-encoded values and returns
// the recorder.
func postForm(t *testing.T, handler http.HandlerFunc, path string, values url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

// --- handleNodeCreate -------------------------------------------------------

// TestHandleNodeCreate_HappyPathSpecificModes exercises the full 5-write chain
// with both station_mode=specific and bin_type_mode=specific. Each side-table
// must be populated and the EventNodeUpdated (created) event emitted.
func TestHandleNodeCreate_HappyPathSpecificModes(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)

	snap := captureNodeUpdated(t, h.engine.EventBus())

	form := url.Values{}
	form.Set("name", "STORAGE-NEW-1")
	form.Set("zone", "A")
	form.Set("enabled", "on")
	form.Set("station_mode", "specific")
	form.Add("stations", "line-1")
	form.Add("stations", "line-2")
	form.Set("bin_type_mode", "specific")
	form.Add("bin_type_ids", strconv.FormatInt(sd.BinType.ID, 10))

	rec := postForm(t, h.handleNodeCreate, "/nodes/create", form)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status: got %d, want 303 SeeOther; body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/nodes" {
		t.Errorf("Location: got %q, want /nodes", loc)
	}

	// CreateNode happened.
	nodeList, err := db.ListNodes()
	testutil.MustNoErr(t, err, "list nodes")
	var created *nodes.Node
	for _, n := range nodeList {
		if n.Name == "STORAGE-NEW-1" {
			created = n
			break
		}
	}
	if created == nil {
		t.Fatalf("node STORAGE-NEW-1 not found in db")
	}
	if created.Zone != "A" || !created.Enabled {
		t.Errorf("node fields: got zone=%q enabled=%v, want A/true", created.Zone, created.Enabled)
	}

	// SetNodeProperty wrote both mode keys.
	if got := db.GetNodeProperty(created.ID, "station_mode"); got != "specific" {
		t.Errorf("station_mode property: got %q, want specific", got)
	}
	if got := db.GetNodeProperty(created.ID, "bin_type_mode"); got != "specific" {
		t.Errorf("bin_type_mode property: got %q, want specific", got)
	}

	// SetNodeStations populated 2 entries.
	stations, err := db.ListStationsForNode(created.ID)
	testutil.MustNoErr(t, err, "list stations")
	if len(stations) != 2 {
		t.Errorf("stations: got %v (len %d), want 2", stations, len(stations))
	}

	// SetNodeBinTypes populated the supplied id.
	binTypes, err := db.ListBinTypesForNode(created.ID)
	testutil.MustNoErr(t, err, "list bin types")
	if len(binTypes) != 1 || binTypes[0].ID != sd.BinType.ID {
		t.Errorf("bin types: got %+v, want [%d]", binTypes, sd.BinType.ID)
	}

	// EventBus(created) emitted with the right node id+name.
	var matched bool
	for _, e := range snap() {
		if e.NodeID == created.ID && e.Action == "created" && e.NodeName == "STORAGE-NEW-1" {
			matched = true
			break
		}
	}
	if !matched {
		t.Errorf("expected NodeUpdated(created) for node %d, got %+v", created.ID, snap())
	}
}

// TestHandleNodeCreate_NonSpecificModesClearAssignments pins the
// "always-clear" branch: when station_mode != "specific" the handler still
// calls SetNodeStations(nil) (and likewise for bin types). A refactor that
// elides the clear when the mode changes would leave stale assignments.
func TestHandleNodeCreate_NonSpecificModesClearAssignments(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)

	form := url.Values{}
	form.Set("name", "STORAGE-NEW-2")
	form.Set("zone", "A")
	form.Set("enabled", "on")
	form.Set("station_mode", "all")
	form.Set("bin_type_mode", "all")

	rec := postForm(t, h.handleNodeCreate, "/nodes/create", form)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status: got %d, want 303; body=%s", rec.Code, rec.Body.String())
	}

	nodeList, err := db.ListNodes()
	testutil.MustNoErr(t, err, "list nodes")
	var created *nodes.Node
	for _, n := range nodeList {
		if n.Name == "STORAGE-NEW-2" {
			created = n
			break
		}
	}
	if created == nil {
		t.Fatalf("node STORAGE-NEW-2 not found in db")
	}

	// Modes recorded.
	if got := db.GetNodeProperty(created.ID, "station_mode"); got != "all" {
		t.Errorf("station_mode property: got %q, want all", got)
	}
	if got := db.GetNodeProperty(created.ID, "bin_type_mode"); got != "all" {
		t.Errorf("bin_type_mode property: got %q, want all", got)
	}

	// Both side-tables are empty (the clear-branch ran).
	stations, err := db.ListStationsForNode(created.ID)
	testutil.MustNoErr(t, err, "list stations")
	if len(stations) != 0 {
		t.Errorf("stations: got %v, want empty", stations)
	}
	binTypes, err := db.ListBinTypesForNode(created.ID)
	testutil.MustNoErr(t, err, "list bin types")
	if len(binTypes) != 0 {
		t.Errorf("bin types: got %d, want empty", len(binTypes))
	}
}

// --- handleNodeUpdate -------------------------------------------------------

// TestHandleNodeUpdate_HappyPathRewritesAssignments pins the lookup +
// UpdateNode + 4-write chain for the update path. Existing station/bin-type
// assignments must be replaced (not appended) by the new values.
func TestHandleNodeUpdate_HappyPathRewritesAssignments(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	sd := testdb.SetupStandardData(t, db)

	// Seed an existing node with one station and one bin type assigned, plus
	// station_mode=specific so the assignments are visible through
	// effective-stations queries too.
	node := &nodes.Node{Name: "STORAGE-UPD-1", Zone: "A", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(node), "create node")
	testutil.MustNoErr(t, db.SetNodeProperty(node.ID, "station_mode", "specific"), "set station_mode")
	testutil.MustNoErr(t, db.SetNodeStations(node.ID, []string{"line-old"}), "seed stations")
	testutil.MustNoErr(t, db.SetNodeProperty(node.ID, "bin_type_mode", "specific"), "set bin_type_mode")
	testutil.MustNoErr(t, db.SetNodeBinTypes(node.ID, []int64{sd.BinType.ID}), "seed bin types")

	snap := captureNodeUpdated(t, h.engine.EventBus())

	form := url.Values{}
	form.Set("id", strconv.FormatInt(node.ID, 10))
	form.Set("name", "STORAGE-UPD-1-RENAMED")
	form.Set("zone", "B")
	form.Set("enabled", "on")
	form.Set("station_mode", "specific")
	form.Add("stations", "line-new-a")
	form.Add("stations", "line-new-b")
	form.Set("bin_type_mode", "specific")
	form.Add("bin_type_ids", strconv.FormatInt(sd.BinType.ID, 10))

	rec := postForm(t, h.handleNodeUpdate, "/nodes/update", form)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status: got %d, want 303; body=%s", rec.Code, rec.Body.String())
	}

	got, err := db.GetNode(node.ID)
	testutil.MustNoErr(t, err, "get node after update")
	if got.Name != "STORAGE-UPD-1-RENAMED" || got.Zone != "B" {
		t.Errorf("node fields: got name=%q zone=%q, want renamed/B", got.Name, got.Zone)
	}

	// Stations REPLACED, not appended (delete+insert in SetNodeStations).
	stations, err := db.ListStationsForNode(node.ID)
	testutil.MustNoErr(t, err, "list stations")
	if len(stations) != 2 {
		t.Errorf("stations after update: got %v (len %d), want 2 (line-new-*)", stations, len(stations))
	}
	for _, s := range stations {
		if s == "line-old" {
			t.Errorf("stale station %q persisted after update", s)
		}
	}

	// EventNodeUpdated (updated) emitted.
	var matched bool
	for _, e := range snap() {
		if e.NodeID == node.ID && e.Action == "updated" {
			matched = true
			break
		}
	}
	if !matched {
		t.Errorf("expected NodeUpdated(updated) for node %d, got %+v", node.ID, snap())
	}
}

// TestHandleNodeUpdate_MissingIDReturns400 pins the validation branch.
func TestHandleNodeUpdate_MissingIDReturns400(t *testing.T) {
	t.Parallel()
	h, _ := testHandlers(t)

	form := url.Values{}
	form.Set("name", "no-id")

	rec := postForm(t, h.handleNodeUpdate, "/nodes/update", form)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status: got %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

// TestHandleNodeUpdate_NotFoundReturns404 pins the GetNode-miss branch.
func TestHandleNodeUpdate_NotFoundReturns404(t *testing.T) {
	t.Parallel()
	h, _ := testHandlers(t)

	form := url.Values{}
	form.Set("id", "9999999")
	form.Set("name", "ghost")

	rec := postForm(t, h.handleNodeUpdate, "/nodes/update", form)
	if rec.Code != http.StatusNotFound {
		t.Errorf("status: got %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
}

// --- handleNodeDelete -------------------------------------------------------

// TestHandleNodeDelete_HappyPathEmitsEvent pins the delete contract: the
// node disappears, NodeUpdated(deleted) is emitted with the original name
// (captured BEFORE DeleteNode runs), and the response is 303 to /nodes.
func TestHandleNodeDelete_HappyPathEmitsEvent(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)

	node := &nodes.Node{Name: "STORAGE-DEL-1", Zone: "A", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(node), "create node")
	snap := captureNodeUpdated(t, h.engine.EventBus())

	form := url.Values{}
	form.Set("id", strconv.FormatInt(node.ID, 10))

	rec := postForm(t, h.handleNodeDelete, "/nodes/delete", form)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status: got %d, want 303; body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/nodes" {
		t.Errorf("Location: got %q, want /nodes", loc)
	}

	if _, err := db.GetNode(node.ID); err == nil {
		t.Errorf("node %d still exists after delete", node.ID)
	}

	var matched bool
	for _, e := range snap() {
		if e.NodeID == node.ID && e.Action == "deleted" && e.NodeName == "STORAGE-DEL-1" {
			matched = true
			break
		}
	}
	if !matched {
		t.Errorf("expected NodeUpdated(deleted) for node %d %q, got %+v",
			node.ID, "STORAGE-DEL-1", snap())
	}
}

// TestHandleNodeDelete_MissingIDReturns400 pins the validation branch.
func TestHandleNodeDelete_MissingIDReturns400(t *testing.T) {
	t.Parallel()
	h, _ := testHandlers(t)

	form := url.Values{}
	rec := postForm(t, h.handleNodeDelete, "/nodes/delete", form)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status: got %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

// TestHandleNodeDelete_NotFoundReturns404 pins the GetNode-miss branch.
func TestHandleNodeDelete_NotFoundReturns404(t *testing.T) {
	t.Parallel()
	h, _ := testHandlers(t)

	form := url.Values{}
	form.Set("id", "9999999")

	rec := postForm(t, h.handleNodeDelete, "/nodes/delete", form)
	if rec.Code != http.StatusNotFound {
		t.Errorf("status: got %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
}

// --- a node's name, type and parent through the two form doors ---

// pageSaveForm is what the Nodes page's node form posts for n
// (www/templates/nodes.html, #node-form, filled by nodes-detail.js when the box
// opens and submitted whole by handleNodeSave): the id, type and parent in
// hidden inputs, the node's own name in the hidden name input, the display
// name, the enabled box (sent only when ticked) and the two assignment modes.
func pageSaveForm(n *nodes.Node) url.Values {
	form := url.Values{}
	form.Set("id", strconv.FormatInt(n.ID, 10))
	form.Set("node_type_id", "")
	if n.NodeTypeID != nil {
		form.Set("node_type_id", strconv.FormatInt(*n.NodeTypeID, 10))
	}
	form.Set("parent_id", "")
	if n.ParentID != nil {
		form.Set("parent_id", strconv.FormatInt(*n.ParentID, 10))
	}
	form.Set("name", n.Name)
	form.Set("display_name", n.DisplayName)
	if n.Enabled {
		form.Set("enabled", "on")
	}
	form.Set("station_mode", "all")
	form.Set("bin_type_mode", "all")
	return form
}

// idOf prints a nullable id.
func idOf(p *int64) string {
	if p == nil {
		return "none"
	}
	return strconv.FormatInt(*p, 10)
}

// typedLaneSlot is the back slot of a fresh two-slot lane, given a node type:
// a save that drops its parent takes it out of its lane, and one that drops
// its type clears it.
func typedLaneSlot(t *testing.T, db *store.DB, prefix string) *nodes.Node {
	t.Helper()
	fx := setupNodeGroupFixture(t, db, prefix, 2)
	nt := &nodes.NodeType{Code: prefix + "-T", Name: prefix + " type"}
	testutil.MustNoErr(t, db.CreateNodeType(nt), "create a node type")
	slot, err := db.GetNode(fx.Slots[1].ID)
	testutil.MustNoErr(t, err, "read the slot")
	slot.NodeTypeID = &nt.ID
	testutil.MustNoErr(t, db.UpdateNode(slot), "give the slot a type")
	slot, err = db.GetNode(slot.ID)
	testutil.MustNoErr(t, err, "re-read the slot")
	return slot
}

// TestHandleNodeUpdate_ThePagesOwnSaveKeepsNameTypeAndParent: the Nodes page
// posts a lane slot's own name, type and parent back beside its display name;
// the save stores the display name and leaves the rest as they were.
func TestHandleNodeUpdate_ThePagesOwnSaveKeepsNameTypeAndParent(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	slot := typedLaneSlot(t, db, "PAGESAVE")

	form := pageSaveForm(slot)
	form.Set("display_name", "Back slot")
	rec := postForm(t, h.handleNodeUpdate, "/nodes/update", form)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("the page's save: %d, want 303; body=%s", rec.Code, rec.Body.String())
	}
	got, err := db.GetNode(slot.ID)
	testutil.MustNoErr(t, err, "read the slot after the save")
	if got.Name != slot.Name || idOf(got.NodeTypeID) != idOf(slot.NodeTypeID) ||
		idOf(got.ParentID) != idOf(slot.ParentID) || got.Enabled != slot.Enabled {
		t.Errorf("the page's save stored name %q, type %s, parent %s, enabled %v; want %q, %s, %s, %v as they were",
			got.Name, idOf(got.NodeTypeID), idOf(got.ParentID), got.Enabled,
			slot.Name, idOf(slot.NodeTypeID), idOf(slot.ParentID), slot.Enabled)
	}
	if got.DisplayName != "Back slot" {
		t.Errorf("display name %q, want %q", got.DisplayName, "Back slot")
	}
}

// TestNodeForms_ARequestWithNoName: the two form doors sent a request made by
// hand, with a name of spaces or none. A name of spaces is answered 400 and
// nothing is written (the store refuses a node with no name). An update that
// sends no name, no type and no parent keeps all three, as it keeps the zone;
// one that sends the parent empty still clears it.
//
// Scar: each door once saved a node with no name, and an update that left the
// type and parent out cleared them, which took a lane slot out of its lane.
func TestNodeForms_ARequestWithNoName(t *testing.T) {
	t.Parallel()
	refused := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "needs a name") {
			t.Fatalf("%d %q; want 400 saying the node needs a name", rec.Code, rec.Body.String())
		}
	}
	asItWas := func(t *testing.T, db *store.DB, slot *nodes.Node) {
		t.Helper()
		got, err := db.GetNode(slot.ID)
		testutil.MustNoErr(t, err, "read the slot after the refused save")
		if got.Name != slot.Name || idOf(got.NodeTypeID) != idOf(slot.NodeTypeID) || idOf(got.ParentID) != idOf(slot.ParentID) {
			t.Errorf("after the refused save: name %q, type %s, parent %s; want %q, %s, %s as they were",
				got.Name, idOf(got.NodeTypeID), idOf(got.ParentID), slot.Name, idOf(slot.NodeTypeID), idOf(slot.ParentID))
		}
	}

	t.Run("a create whose name is spaces", func(t *testing.T) {
		t.Parallel()
		h, db := testHandlers(t)
		form := url.Values{}
		form.Set("name", "   ")
		form.Set("enabled", "on")
		refused(t, postForm(t, h.handleNodeCreate, "/nodes/create", form))
		if n, err := db.GetNodeByName(""); err == nil {
			t.Errorf("node %d with no name after the refused create", n.ID)
		}
	})

	t.Run("an update whose name is spaces", func(t *testing.T) {
		t.Parallel()
		h, db := testHandlers(t)
		slot := typedLaneSlot(t, db, "SPACESAVE")
		form := pageSaveForm(slot)
		form.Set("name", "   ")
		refused(t, postForm(t, h.handleNodeUpdate, "/nodes/update", form))
		asItWas(t, db, slot)
	})

	t.Run("an update that sends only the id and the enabled box", func(t *testing.T) {
		t.Parallel()
		h, db := testHandlers(t)
		slot := typedLaneSlot(t, db, "BARESAVE")
		form := url.Values{}
		form.Set("id", strconv.FormatInt(slot.ID, 10))
		form.Set("enabled", "on")
		rec := postForm(t, h.handleNodeUpdate, "/nodes/update", form)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("update: %d, want 303; body=%s", rec.Code, rec.Body.String())
		}
		asItWas(t, db, slot)
	})

	t.Run("an update that sends the parent empty", func(t *testing.T) {
		t.Parallel()
		h, db := testHandlers(t)
		slot := typedLaneSlot(t, db, "NOPARENT")
		form := pageSaveForm(slot)
		form.Set("parent_id", "")
		rec := postForm(t, h.handleNodeUpdate, "/nodes/update", form)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("update: %d, want 303; body=%s", rec.Code, rec.Body.String())
		}
		got, err := db.GetNode(slot.ID)
		testutil.MustNoErr(t, err, "read the slot after the save")
		if got.ParentID != nil || got.Name != slot.Name {
			t.Errorf("parent %s, name %q; want no parent (sent empty) and the name kept", idOf(got.ParentID), got.Name)
		}
	})
}

// TestHandleNodeUpdate_AnUnchangedDisplayNameIsNotAuditedAgain: the page's
// save sends the display name every time; the first save writes it and leaves
// an audit row, and a second with the same name writes nothing.
func TestHandleNodeUpdate_AnUnchangedDisplayNameIsNotAuditedAgain(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	slot := typedLaneSlot(t, db, "DNSAVE")
	form := pageSaveForm(slot)
	form.Set("display_name", "Back slot")
	for i := 0; i < 2; i++ {
		if rec := postForm(t, h.handleNodeUpdate, "/nodes/update", form); rec.Code != http.StatusSeeOther {
			t.Fatalf("save %d: %d, want 303; body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
	entries, err := db.ListEntityAudit("node", slot.ID)
	testutil.MustNoErr(t, err, "read the audit")
	var rows int
	for _, a := range entries {
		if a.Action == "display_name_set" {
			rows++
		}
	}
	if rows != 1 {
		t.Errorf("display_name_set rows after a change and an unchanged save = %d, want 1", rows)
	}
}

// TestHandleNodeDelete_ALaneThatHoldsSlotsIsKept: the Nodes page's delete of a
// lane with slots under it is refused before the row delete, saying how many
// slots it holds and what to do, and the slots stay in it.
func TestHandleNodeDelete_ALaneThatHoldsSlotsIsKept(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	fx := setupNodeGroupFixture(t, db, "LANEDEL", 2)
	form := url.Values{}
	form.Set("id", strconv.FormatInt(fx.Lane.ID, 10))
	rec := postForm(t, h.handleNodeDelete, "/nodes/delete", form)
	want := fx.Lane.Name + " holds 2 slot(s): move them out of the lane, then delete it."
	if rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != want {
		t.Errorf("delete of a lane with slots: %d %q, want 409 %q", rec.Code,
			strings.TrimSpace(rec.Body.String()), want)
	}
	for _, s := range fx.Slots {
		got, err := db.GetNode(s.ID)
		testutil.MustNoErr(t, err, "read a slot")
		if got.ParentID == nil || *got.ParentID != fx.Lane.ID {
			t.Errorf("slot %s left its lane: parent %s", got.Name, idOf(got.ParentID))
		}
	}
}

// TestApiNodePropertyDelete_TheLastSpotOfAGroupWithALane: clearing the last
// waiting spot of a group that has a lane is a 400 that says every lane needs
// one (the store's nodes.ErrLaneUnmarked), and the spot is kept.
func TestApiNodePropertyDelete_TheLastSpotOfAGroupWithALane(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	fx := setupNodeGroupFixture(t, db, "DELSPOT", 1)
	before := db.GetNodeProperty(fx.Grp.ID, nodes.PropGroupWaitPoints)
	rec := postJSON(t, h.apiNodePropertyDelete, "/api/nodes/properties/delete",
		map[string]any{"node_id": fx.Grp.ID, "key": nodes.PropGroupWaitPoints})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "every lane needs a waiting spot") {
		t.Errorf("clear the last waiting spot of a group with a lane: %d %s, want 400 saying every lane needs one",
			rec.Code, rec.Body.String())
	}
	if got := db.GetNodeProperty(fx.Grp.ID, nodes.PropGroupWaitPoints); got == "" || got != before {
		t.Errorf("the refused delete left %q; want %q kept", got, before)
	}
}

// TestApiNodePropertySet_AKeyOrValueNothingReadsIsRefused: the property door
// writes a node's own settings only. A group's key is refused naming the door
// that saves it, a key Core does not read is refused, and neither writes
// anything; a node's own key is stored.
func TestApiNodePropertySet_AKeyOrValueNothingReadsIsRefused(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	fx := setupNodeGroupFixture(t, db, "ANYKEY", 1)
	for _, c := range []struct{ key, value, says string }{
		{"syn_no_reader", "x", `"syn_no_reader" is not a node setting Core reads.`},
		{"asrs_enabled", "on", `"asrs_enabled" is not a node setting Core reads.`},
		{"retrieve_algorithm", "COST", `"retrieve_algorithm" is saved by POST /api/nodegroup/settings.`},
		{"station_mode", "all", `"station_mode" is saved by POST /api/nodegroup/settings or the node form.`},
		{nodes.PropGroupWaitPoints, "LM20", `"group_wait_points" is saved by POST /api/nodegroup/layout.`},
	} {
		before := db.GetNodeProperty(fx.Grp.ID, c.key)
		rec := postJSON(t, h.apiNodePropertySet, "/api/nodes/properties/set",
			map[string]any{"node_id": fx.Grp.ID, "key": c.key, "value": c.value})
		var ans struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &ans)
		if got := db.GetNodeProperty(fx.Grp.ID, c.key); rec.Code != http.StatusBadRequest || ans.Error != c.says || got != before {
			t.Errorf("%s=%s: %d %q, stored %q; want 400 %q and %q kept", c.key, c.value, rec.Code, ans.Error, got,
				c.says, before)
		}
	}
	rec := postJSON(t, h.apiNodePropertySet, "/api/nodes/properties/set",
		map[string]any{"node_id": fx.Slots[0].ID, "key": "cms_storeroom", "value": "SYN-ROOM"})
	if rec.Code != http.StatusOK || db.GetNodeProperty(fx.Slots[0].ID, "cms_storeroom") != "SYN-ROOM" {
		t.Errorf("cms_storeroom=SYN-ROOM: %d %s, want 200 and it stored", rec.Code, rec.Body.String())
	}
}
