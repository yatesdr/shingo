//go:build docker

package www

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch/binresolver"
	"shingocore/engine"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/plantclaims"
)

// Characterization tests for handlers_nodegroup.go over the HTTP surface only
// (postJSON, rec.Code, and DB and event observables).

// --- fixture helpers ---

// nodeGroupFixture is a minimal NGRP → LANE → slots layout for tests.
type nodeGroupFixture struct {
	Grp   *nodes.Node
	Lane  *nodes.Node
	Slots []*nodes.Node
}

// setupNodeGroupFixture builds one NGRP with one LANE under it and slotCount
// physical slots under the lane. prefix disambiguates names across tests run
// in the same database.
func setupNodeGroupFixture(t *testing.T, db *store.DB, prefix string, slotCount int) *nodeGroupFixture {
	t.Helper()

	grpID, err := db.CreateNodeGroup("GRP-" + prefix)
	testutil.MustNoErr(t, err, "create node group")
	testdb.MarkGroup(t, db, grpID)
	laneID, err := db.AddLane(grpID, "GRP-"+prefix+"-L1")
	testutil.MustNoErr(t, err, "add lane")

	slots := make([]*nodes.Node, slotCount)
	for i := 0; i < slotCount; i++ {
		depth := i + 1
		slot := &nodes.Node{
			Name:     fmt.Sprintf("GRP-%s-L1-S%d", prefix, depth),
			ParentID: &laneID,
			Enabled:  true,
			Depth:    &depth,
		}
		if err := db.CreateNode(slot); err != nil {
			t.Fatalf("create slot %d: %v", depth, err)
		}
		slots[i] = slot
	}

	grp, err := db.GetNode(grpID)
	testutil.MustNoErr(t, err, "get group after create")
	lane, err := db.GetNode(laneID)
	testutil.MustNoErr(t, err, "get lane after create")
	return &nodeGroupFixture{Grp: grp, Lane: lane, Slots: slots}
}

// createActiveOrderRefSource inserts a pending order whose source_node matches
// the given group name, so the group delete's guard (ListActiveBySourceRef)
// returns it; the layout save does not count it as bound to a slot of the group.
func createActiveOrderRefSource(t *testing.T, db *store.DB, uuid, station, sourceName string) *orders.Order {
	t.Helper()
	o := &orders.Order{
		EdgeUUID:     uuid,
		StationUID:   station,
		OrderType:    "retrieve",
		Status:       "pending",
		PayloadCode:  "SYN-ASK", // the engine's pass fails a retrieve that names no part
		SourceNode:   sourceName,
		DeliveryNode: "LINE-TGT",
	}
	testutil.MustNoErr(t, db.CreateOrder(o), "create order")
	return o
}

// postJSON drives an HTTP handler with a JSON body and returns the recorder.
func postJSON(t *testing.T, handler http.HandlerFunc, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	buf := &bytes.Buffer{}
	testutil.MustNoErr(t, json.NewEncoder(buf).Encode(body), "encode body")
	req := httptest.NewRequest(http.MethodPost, path, buf)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

// captureOrderFailed subscribes to EventOrderFailed on the bus and returns a
// snapshot closure that returns all captured events. Subscribers run
// synchronously on Emit (eventbus.Bus) so no cross-goroutine sleeps are
// needed in callers.
func captureOrderFailed(t *testing.T, bus *engine.EventBus) func() []engine.OrderFailedEvent {
	t.Helper()
	var (
		mu   sync.Mutex
		evts []engine.OrderFailedEvent
	)
	bus.SubscribeTypes(func(e engine.Event) {
		mu.Lock()
		defer mu.Unlock()
		if p, ok := e.Payload.(engine.OrderFailedEvent); ok {
			evts = append(evts, p)
		}
	}, engine.EventOrderFailed)
	return func() []engine.OrderFailedEvent {
		mu.Lock()
		defer mu.Unlock()
		out := make([]engine.OrderFailedEvent, len(evts))
		copy(out, evts)
		return out
	}
}

// waitForScannerPass runs one fulfillment pass of the test's own. The pass
// takes the scanner's lock, so it returns only after a pass already running
// has finished, with everything that pass announced.
func waitForScannerPass(t *testing.T, h *Handlers) {
	t.Helper()
	eng, ok := h.engine.(*engine.Engine)
	if !ok {
		t.Fatal("precondition: the handlers' engine is not *engine.Engine")
	}
	eng.RunFulfillmentScan()
}

// captureNodeUpdated mirrors captureOrderFailed for EventNodeUpdated.
func captureNodeUpdated(t *testing.T, bus *engine.EventBus) func() []engine.NodeUpdatedEvent {
	t.Helper()
	var (
		mu   sync.Mutex
		evts []engine.NodeUpdatedEvent
	)
	bus.SubscribeTypes(func(e engine.Event) {
		mu.Lock()
		defer mu.Unlock()
		if p, ok := e.Payload.(engine.NodeUpdatedEvent); ok {
			evts = append(evts, p)
		}
	}, engine.EventNodeUpdated)
	return func() []engine.NodeUpdatedEvent {
		mu.Lock()
		defer mu.Unlock()
		out := make([]engine.NodeUpdatedEvent, len(evts))
		copy(out, evts)
		return out
	}
}

// requireOutboxSubject asserts the outbox contains at least one pending entry
// with msg_type "data.<subject>" — the format SendDataToEdge uses when
// enqueuing handler-side notifications via EnqueueOutbox.
func requireOutboxSubject(t *testing.T, db *store.DB, subject string) {
	t.Helper()
	target := "data." + subject
	msgs, err := db.ListPendingOutbox(50)
	testutil.MustNoErr(t, err, "list outbox")
	for _, m := range msgs {
		if m.MsgType == target {
			return
		}
	}
	types := make([]string, len(msgs))
	for i, m := range msgs {
		types[i] = m.MsgType
	}
	t.Errorf("no outbox entry with msg_type=%q; got [%s]", target, strings.Join(types, ","))
}

// --- apiCreateNodeGroup -----------------------------------------------------

func TestApiCreateNodeGroup_HappyPath(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	snap := captureNodeUpdated(t, h.engine.EventBus())

	rec := postJSON(t, h.apiCreateNodeGroup, "/api/node-group/create",
		map[string]any{"name": "GRP-CREATE-OK"})

	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	testutil.MustNoErr(t, json.NewDecoder(rec.Body).Decode(&resp), "decode response")
	if resp.ID == 0 || resp.Name != "GRP-CREATE-OK" {
		t.Errorf("response: got %+v", resp)
	}

	got, err := db.GetNode(resp.ID)
	testutil.MustNoErr(t, err, "get node")
	if got.NodeTypeCode != "NGRP" {
		t.Errorf("node_type_code: got %q, want NGRP", got.NodeTypeCode)
	}

	var matched bool
	for _, e := range snap() {
		if e.NodeID == resp.ID && e.Action == "created" && e.NodeName == "GRP-CREATE-OK" {
			matched = true
			break
		}
	}
	if !matched {
		t.Errorf("expected NodeUpdated(created) for node %d, got %+v", resp.ID, snap())
	}
}

func TestApiCreateNodeGroup_MissingName(t *testing.T) {
	t.Parallel()
	h, _ := testHandlers(t)
	rec := postJSON(t, h.apiCreateNodeGroup, "/api/node-group/create",
		map[string]any{"name": ""})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status: got %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

// TestNodeGroupDoors_ANameOfSpaces: the group door and the layout door refuse
// a name that is only spaces as they refuse "" (400), by the one rule the store
// holds (nodes.NameIsBlank), and save nothing.
func TestNodeGroupDoors_ANameOfSpaces(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	before, err := db.ListNodes()
	testutil.MustNoErr(t, err, "list nodes")

	rec := postJSON(t, h.apiCreateNodeGroup, "/api/node-group/create",
		map[string]any{"name": "   "})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("a group named with spaces: %d, want 400; body=%s", rec.Code, rec.Body.String())
	}

	grpID, err := db.CreateNodeGroup("GRP-SPACES")
	testutil.MustNoErr(t, err, "create the lane's group")
	testdb.MarkGroup(t, db, grpID)
	was, err := db.GroupLayoutVersion(grpID)
	testutil.MustNoErr(t, err, "the group's version")
	rec = postJSON(t, h.apiWriteGroupLayout, "/api/nodegroup/layout", map[string]any{"group_id": grpID, "was": was,
		"lanes":       []map[string]any{{"id": 0, "name": "  ", "slots": []int64{}}},
		"wait_points": nodes.ParseWaitPoints(db.GetNodeProperty(grpID, nodes.PropGroupWaitPoints))})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("a lane named with spaces: %d, want 400; body=%s", rec.Code, rec.Body.String())
	}

	after, err := db.ListNodes()
	testutil.MustNoErr(t, err, "list nodes")
	if len(after) != len(before)+1 {
		t.Errorf("%d node(s) after, want %d: the group made here and nothing the refused requests sent",
			len(after), len(before)+1)
	}
}

// TestLaneWriteRefused_TheStoresLaneRefusalsInWords: two slots of a lane at one
// depth, as a node save receives it wrapped, answers 409 in the database's
// words, not 500 with the error chain; with no words, a sentence of its own.
// Any other error is not a lane refusal.
func TestLaneWriteRefused_TheStoresLaneRefusalsInWords(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		err    error
		says   string
		status int
	}{
		{fmt.Errorf("update node 9: %w", &nodes.LaneDepthTakenError{Detail: "lane L1: two slots at one depth (S1 and S2 at depth 1)"}),
			"Lane L1: two slots at one depth (S1 and S2 at depth 1).", http.StatusConflict},
		{fmt.Errorf("update node 9: %w", &nodes.LaneDepthTakenError{}), "Two slots of the lane would stand at one depth.", http.StatusConflict},
		{fmt.Errorf("update node 9: %w", nodes.ErrNameBlank), "", 0},
	} {
		says, status := laneWriteRefused(c.err)
		if says != c.says || status != c.status {
			t.Errorf("%v: %d %q, want %d %q", c.err, status, says, c.status, c.says)
		}
	}
}

// TestApiWriteGroupLayout_TheSaveAndItsRefusals (the layout door): one save
// reorders a lane, takes a slot from another group's lane (renumbered) and makes
// a lane; it answers the version written and the lane made, and tells the audit
// and the Edges. Each refusal writes nothing and names its cause (the subtests):
// 409 for what stands in the plant, 400 for a body that cannot be written, and
// 409 needs_force for a lane a kanban names as a source, which the same body with
// force removes, that source with it. The pool holds one connection: what a save
// compares the new layout with is read before its transaction opens, for inside
// it the read would wait for the save itself.
func TestApiWriteGroupLayout_TheSaveAndItsRefusals(t *testing.T) {
	t.Parallel()
	type answer struct {
		OK        bool     `json:"ok"`
		Version   string   `json:"version"`
		LanesMade []int64  `json:"lanes_made"`
		Error     string   `json:"error"`
		Changed   bool     `json:"changed"`
		OrderIDs  []int64  `json:"order_ids"`
		Needs     bool     `json:"needs_force"`
		Kanbans   []string `json:"kanbans"`
	}
	type world struct {
		h     *Handlers
		db    *store.DB
		grp   *nodes.Node
		lane  *nodes.Node
		slots []int64
		other *nodeGroupFixture
		big   int64
	}
	setup := func(t *testing.T) world {
		t.Helper()
		h, db := testHandlers(t)
		grp, lane, slots := rowGroup(t, db, "SYN-LAY")
		testutil.MustNoErr(t, db.SetNodeProperty(grp.ID, nodes.PropGroupWaitPoints, "LM20"), "waiting spot")
		big, small := settingsBinTypes(t, db, "LAY")
		testutil.MustNoErr(t, h.engine.NodeService().ApplyBinTypes(grp.ID, "specific", []int64{small}), "one bin type")
		w := world{h: h, db: db, grp: grp, lane: lane, other: setupNodeGroupFixture(t, db, "LAYH", 2), big: big}
		for _, s := range slots {
			w.slots = append(w.slots, s.ID)
		}
		w.db.SetMaxOpenConns(1)
		return w
	}
	save := func(t *testing.T, w world, body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- postJSON(t, w.h.apiWriteGroupLayout, "/api/nodegroup/layout", body) }()
		select {
		case rec := <-done:
			return rec
		case <-time.After(10 * time.Second):
			t.Fatal("the save has not answered in 10 s: a read inside its transaction waits for a second connection")
			return nil
		}
	}
	version := func(t *testing.T, w world) string {
		t.Helper()
		v, err := w.db.GroupLayoutVersion(w.grp.ID)
		testutil.MustNoErr(t, err, "GroupLayoutVersion")
		return v
	}
	post := func(t *testing.T, w world, was string, lanes []map[string]any, direct []int64, spots ...string) (int, answer) {
		t.Helper()
		if len(spots) == 0 {
			spots = []string{"LM20"}
		}
		rec := save(t, w, map[string]any{
			"group_id": w.grp.ID, "was": was, "direct": direct, "lanes": lanes, "wait_points": spots})
		var a answer
		testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &a), "decode "+rec.Body.String())
		return rec.Code, a
	}
	lane := func(w world, name string, slots ...int64) []map[string]any {
		return []map[string]any{{"id": w.lane.ID, "name": name, "slots": slots}}
	}
	refused := func(t *testing.T, w world, code, wantCode int, a answer, says string) {
		t.Helper()
		if code != wantCode || !strings.Contains(a.Error, says) || a.OK {
			t.Errorf("%d %+v, want %d saying %q", code, a, wantCode, says)
		}
	}

	t.Run("saves", func(t *testing.T) {
		t.Parallel()
		w := setup(t)
		seen := captureNodeUpdated(t, w.h.engine.EventBus())
		x, y := w.other.Slots[0], w.other.Slots[1]
		lanes := append(lane(w, w.lane.Name, w.slots[3], w.slots[2], w.slots[1], w.slots[0], x.ID),
			map[string]any{"id": 0, "name": "SYN-LAY-L2", "slots": []int64{}})
		code, a := post(t, w, version(t, w), lanes, nil)
		made, err := w.db.GetNodeByName("SYN-LAY-L2")
		testutil.MustNoErr(t, err, "the made lane")
		if code != http.StatusOK || !a.OK || a.Version != version(t, w) || len(a.LanesMade) != 1 || a.LanesMade[0] != made.ID {
			t.Fatalf("%d %+v, want 200 with the version written and lane %d made", code, a, made.ID)
		}
		for _, c := range []struct {
			id    int64
			depth int
		}{{x.ID, 5}, {w.slots[3], 1}, {w.slots[0], 4}, {y.ID, 1}} {
			if got := depthOfNode(t, w.db, c.id); got != c.depth {
				t.Errorf("node %d at depth %d, want %d", c.id, got, c.depth)
			}
		}
		actions := map[int64]string{}
		for _, e := range seen() {
			actions[e.NodeID] = e.Action
		}
		if actions[w.grp.ID] != "layout saved" || actions[x.ID] != "reparented" || actions[w.slots[3]] != "reordered" ||
			actions[made.ID] != "created" {
			t.Errorf("node events %v, want the group saved, %d reparented, %d reordered, %d created",
				actions, x.ID, w.slots[3], made.ID)
		}
		requireOutboxSubject(t, w.db, protocol.SubjectNodeStructureChanged)
	})

	t.Run("refuses", func(t *testing.T) {
		t.Parallel()
		w := setup(t)
		was := version(t, w)
		x := w.other.Slots[0]
		all := lane(w, w.lane.Name, w.slots...)

		code, a := post(t, w, "stale", all, nil)
		refused(t, w, code, http.StatusConflict, a, "Changed since you opened it.")
		if !a.Changed {
			t.Errorf("a stale was is not marked changed: %+v", a)
		}

		o := createActiveOrderRefSource(t, w.db, "lay-old-spelling", "LAY-STATION", w.other.Lane.Name+"."+x.Name)
		code, a = post(t, w, was, lane(w, w.lane.Name, append(w.slots, x.ID)...), nil)
		refused(t, w, code, http.StatusConflict, a, x.Name)
		if len(a.OrderIDs) != 1 || a.OrderIDs[0] != o.ID {
			t.Errorf("order ids %v, want [%d]", a.OrderIDs, o.ID)
		}
		_, err := w.db.TerminalizeOrder(o.ID, protocol.StatusCancelled, "test")
		testutil.MustNoErr(t, err, "end the order")

		renamed := createActiveOrderRefSource(t, w.db, "lay-renamed", "LAY-STATION", w.lane.Name+".ROW_2")
		code, a = post(t, w, was, lane(w, "SYN-LAY-ROW", w.slots...), nil)
		refused(t, w, code, http.StatusConflict, a, w.lane.Name+".ROW_2")
		if len(a.OrderIDs) != 1 || a.OrderIDs[0] != renamed.ID {
			t.Errorf("order ids %v, want [%d]", a.OrderIDs, renamed.ID)
		}

		for _, c := range []struct {
			spots []string
			says  string
		}{
			{[]string{"LM10"}, "LM10 is the lane's way in."},
			{[]string{"AP12"}, "AP12 is on the lane's path."},
			{[]string{"LM999"}, "LM999 is not a point on the map."},
			{[]string{"LM20", "LM30"}, "LM20 and LM30 close every way out of " + w.lane.Name + "."},
		} {
			code, a = post(t, w, was, all, nil, c.spots...)
			refused(t, w, code, http.StatusBadRequest, a, c.says)
		}
		code, a = post(t, w, was, lane(w, "", w.slots...), nil)
		refused(t, w, code, http.StatusBadRequest, a, "A lane needs a name.")
		testutil.MustNoErr(t, w.db.SetNodeProperty(w.other.Grp.ID, nodes.PropGroupWaitPoints, "LM50"), "the other group's spot")
		code, a = post(t, w, was, all, nil, "LM50")
		refused(t, w, code, http.StatusBadRequest, a, `"LM50" already belongs to group `+w.other.Grp.Name)
		rec := save(t, w, map[string]any{
			"group_id": w.grp.ID, "was": was, "lanes": all, "wait_points": []string{}})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "A group with lanes needs a waiting spot") {
			t.Errorf("no waiting spot: %d %s, want 400 saying a group with lanes needs one", rec.Code, rec.Body.String())
		}

		if got := version(t, w); got != was || depthOfNode(t, w.db, x.ID) != 1 {
			t.Errorf("a refused save wrote: version %s (was %s), %s at depth %d", got, was, x.Name, depthOfNode(t, w.db, x.ID))
		}
	})

	t.Run("bound", func(t *testing.T) {
		t.Parallel()
		w := setup(t)
		was := version(t, w)
		x := w.other.Slots[0]
		all := lane(w, w.lane.Name, w.slots...)
		end := func(o *orders.Order) {
			t.Helper()
			_, err := w.db.TerminalizeOrder(o.ID, protocol.StatusCancelled, "test")
			testutil.MustNoErr(t, err, "end the order")
		}
		boundTo := func(o *orders.Order) {
			t.Helper()
			code, a := post(t, w, was, all, []int64{x.ID})
			refused(t, w, code, http.StatusConflict, a, fmt.Sprintf("Order %d at %s", o.ID, x.Name))
			if len(a.OrderIDs) != 1 || a.OrderIDs[0] != o.ID {
				t.Errorf("order ids %v, want [%d]", a.OrderIDs, o.ID)
			}
		}

		bare := createActiveOrderRefSource(t, w.db, "lay-bare", "LAY-STATION", x.Name)
		boundTo(bare)
		end(bare)

		holder := createActiveOrderRefSource(t, w.db, "lay-holder", "LAY-STATION", w.other.Grp.Name)
		cart := testdb.CreateBinAtNode(t, w.db, "LAY-P", x.ID, "LAY-CART")
		testdb.ClaimBinForTest(t, w.db, cart.ID, holder.ID)
		boundTo(holder)
		if n, err := w.db.GetNode(x.ID); err != nil || n.ParentID == nil || *n.ParentID != w.other.Lane.ID {
			t.Errorf("a refused save moved %s (err %v)", x.Name, err)
		}
		end(holder)

		y := w.other.Slots[1]
		rest := createActiveOrderRefSource(t, w.db, "lay-rest", "LAY-STATION", w.other.Grp.Name)
		code, a := post(t, w, was, all, []int64{y.ID})
		if code != http.StatusOK || !a.OK {
			t.Fatalf("%d %+v, want 200: an order naming only the slot's group is bound to no slot", code, a)
		}
		if n, err := w.db.GetNode(y.ID); err != nil || n.ParentID == nil || *n.ParentID != w.grp.ID {
			t.Errorf("%s not moved into %s (err %v)", y.Name, w.grp.Name, err)
		}
		if got := testdb.RequireOrder(t, w.db, rest.EdgeUUID); got.Status != rest.Status {
			t.Errorf("the save ended order %d: status %q, want %q", rest.ID, got.Status, rest.Status)
		}
	})

	t.Run("kanban", func(t *testing.T) {
		t.Parallel()
		w := setup(t)
		depth := 1
		d := &nodes.Node{Name: "SYN-LAY-D", ParentID: &w.grp.ID, Enabled: true, Depth: &depth}
		testutil.MustNoErr(t, w.db.CreateNode(d), "a direct node")
		testutil.MustNoErr(t, w.db.SetNodeProperty(w.slots[3], "bin_type_mode", "all"), "the back slot takes any type")
		testutil.MustNoErr(t, w.db.SetKanbanLevel(store.KanbanLevel{GroupNodeID: w.grp.ID, BinTypeID: w.big,
			BinTypeCode: "LAY-BIG", Want: 1}), "a level of the big type")
		code, a := post(t, w, version(t, w), lane(w, w.lane.Name, w.slots[:3]...), []int64{d.ID})
		refused(t, w, code, http.StatusConflict, a, "LAY-BIG")
		if depthOfNode(t, w.db, w.slots[3]) != 4 {
			t.Errorf("the refused save moved the back slot")
		}
	})

	t.Run("sourced", func(t *testing.T) {
		t.Parallel()
		w := setup(t)
		testdb.KanbanSources(t, w.db, w.other.Grp.ID, w.lane.ID)
		sources := func() int {
			t.Helper()
			srcs, err := w.db.ListKanbanSources(w.other.Grp.ID)
			testutil.MustNoErr(t, err, "the kanban's sources")
			return len(srcs)
		}
		was := version(t, w)
		code, a := post(t, w, was, []map[string]any{}, w.slots)
		says := "Lane " + w.lane.Name + " is a source of kanban " + w.other.Grp.Name + ": removing it drops that source."
		if code != http.StatusConflict || !a.Needs || a.Error != says || len(a.Kanbans) != 1 ||
			a.Kanbans[0] != w.other.Grp.Name || a.OK {
			t.Errorf("%d %+v, want 409 needs_force saying %q, kanbans [%s]", code, a, says, w.other.Grp.Name)
		}
		slot, err := w.db.GetNode(w.slots[0])
		testutil.MustNoErr(t, err, "the front slot")
		if got := version(t, w); got != was || sources() != 1 || slot.ParentID == nil || *slot.ParentID != w.lane.ID {
			t.Errorf("the held save wrote: version %s (was %s), %d sources, front slot under %s", got, was, sources(),
				idOf(slot.ParentID))
		}

		rec := save(t, w, map[string]any{
			"group_id": w.grp.ID, "was": was, "direct": w.slots, "lanes": []map[string]any{},
			"wait_points": []string{"LM20"}, "force": true})
		if rec.Code != http.StatusOK || sources() != 0 {
			t.Errorf("forced: %d %s, %d sources; want 200, the lane removed and its source with it",
				rec.Code, rec.Body.String(), sources())
		}
		if n, err := w.db.GetNode(w.lane.ID); err == nil && n != nil {
			t.Errorf("forced: lane %s still stands", n.Name)
		}
	})

	t.Run("one lane, two bin types", func(t *testing.T) {
		t.Parallel()
		w := setup(t)
		var small int64
		testutil.MustNoErr(t, w.db.QueryRow(`SELECT id FROM bin_types WHERE code = 'LAY-SMALL'`).Scan(&small), "the small type")
		testutil.MustNoErr(t, w.h.engine.NodeService().ApplyBinTypes(w.grp.ID, "specific", []int64{w.big, small}),
			"two bin types")
		was := version(t, w)
		code, a := post(t, w, was, lane(w, w.lane.Name, w.slots...), nil)
		says := "Lane " + w.lane.Name + " takes LAY-BIG, LAY-SMALL: a group that is one lane holds one bin type; " +
			"set the group to one bin type first."
		if code != http.StatusConflict || a.Error != says || a.OK {
			t.Errorf("%d %+v, want 409 saying %q: the refusal names its fix", code, a, says)
		}
	})
}

// depthOfNode reads a node's depth, 0 when it has none.
func depthOfNode(t *testing.T, db *store.DB, id int64) int {
	t.Helper()
	n, err := db.GetNode(id)
	testutil.MustNoErr(t, err, "get node")
	if n.Depth == nil {
		return 0
	}
	return *n.Depth
}

// --- apiDeleteNodeGroup -----------------------------------------------------

// TestGroupDeleteDoors_ALaneAKanbanNamesAsASource: a delete that would remove
// a lane a kanban names as a source writes nothing and names the kanban. The
// group door holds it (409 needs_force, kanbans) and deletes with force, the
// source going with the lane; the node form, with no confirm, keeps a lane
// and a group holding one (409).
func TestGroupDeleteDoors_ALaneAKanbanNamesAsASource(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	kanban := func(t *testing.T, name string, laneID int64) int64 {
		t.Helper()
		id, err := db.CreateNodeGroup(name)
		testutil.MustNoErr(t, err, "the kanban")
		testdb.KanbanSources(t, db, id, laneID)
		return id
	}
	sources := func(t *testing.T, k int64) int {
		t.Helper()
		srcs, err := db.ListKanbanSources(k)
		testutil.MustNoErr(t, err, "the kanban's sources")
		return len(srcs)
	}
	gone := func(id int64) bool {
		n, err := db.GetNode(id)
		return err != nil || n == nil
	}
	formDelete := func(id int64) *httptest.ResponseRecorder {
		form := url.Values{}
		form.Set("id", strconv.FormatInt(id, 10))
		return postForm(t, h.handleNodeDelete, "/nodes/delete", form)
	}
	says := func(lane, k string) string {
		return "Lane " + lane + " is a source of kanban " + k + ": removing it drops that source."
	}

	t.Run("group door", func(t *testing.T) {
		fx := setupNodeGroupFixture(t, db, "SRCDEL-G", 1)
		k := kanban(t, "SYN-K-SRCDEL-G", fx.Lane.ID)
		rec := postJSON(t, h.apiDeleteNodeGroup, "/api/nodegroup/delete", map[string]any{"id": fx.Grp.ID})
		var held struct {
			Error   string   `json:"error"`
			Needs   bool     `json:"needs_force"`
			Kanbans []string `json:"kanbans"`
		}
		testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &held), "decode "+rec.Body.String())
		if rec.Code != http.StatusConflict || !held.Needs || held.Error != says(fx.Lane.Name, "SYN-K-SRCDEL-G") ||
			len(held.Kanbans) != 1 || held.Kanbans[0] != "SYN-K-SRCDEL-G" {
			t.Errorf("%d %s, want 409 needs_force naming the kanban", rec.Code, rec.Body.String())
		}
		if gone(fx.Grp.ID) || gone(fx.Lane.ID) || sources(t, k) != 1 {
			t.Errorf("the held delete wrote: group gone %v, lane gone %v, %d sources", gone(fx.Grp.ID), gone(fx.Lane.ID), sources(t, k))
		}
		rec = postJSON(t, h.apiDeleteNodeGroup, "/api/nodegroup/delete", map[string]any{"id": fx.Grp.ID, "force": true})
		if rec.Code != http.StatusOK || !gone(fx.Lane.ID) || sources(t, k) != 0 {
			t.Errorf("forced: %d %s, lane gone %v, %d sources; want 200, the lane gone and its source dropped",
				rec.Code, rec.Body.String(), gone(fx.Lane.ID), sources(t, k))
		}
	})

	t.Run("node form, a lane", func(t *testing.T) {
		fx := setupNodeGroupFixture(t, db, "SRCDEL-L", 0)
		k := kanban(t, "SYN-K-SRCDEL-L", fx.Lane.ID)
		rec := formDelete(fx.Lane.ID)
		if rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != says(fx.Lane.Name, "SYN-K-SRCDEL-L") ||
			gone(fx.Lane.ID) || sources(t, k) != 1 {
			t.Errorf("%d %q, lane gone %v, %d sources; want 409 naming the kanban, the lane and its source kept",
				rec.Code, rec.Body.String(), gone(fx.Lane.ID), sources(t, k))
		}
	})

	t.Run("node form, a group", func(t *testing.T) {
		fx := setupNodeGroupFixture(t, db, "SRCDEL-F", 1)
		k := kanban(t, "SYN-K-SRCDEL-F", fx.Lane.ID)
		rec := formDelete(fx.Grp.ID)
		if rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != says(fx.Lane.Name, "SYN-K-SRCDEL-F") ||
			gone(fx.Grp.ID) || sources(t, k) != 1 {
			t.Errorf("%d %q, group gone %v, %d sources; want 409 naming the kanban, the group and the source kept",
				rec.Code, rec.Body.String(), gone(fx.Grp.ID), sources(t, k))
		}
	})
}

func TestApiDeleteNodeGroup_NonForceBlocked(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	src := setupNodeGroupFixture(t, db, "DEL-BLOCK", 0)

	blockingOrder := createActiveOrderRefSource(t, db, "del-block-1", "line-1", src.Grp.Name)

	rec := postJSON(t, h.apiDeleteNodeGroup, "/api/node-group/delete",
		map[string]any{"id": src.Grp.ID, "force": false})
	if rec.Code != http.StatusConflict {
		t.Fatalf("status: got %d, want 409; body=%s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Error    string  `json:"error"`
		OrderIDs []int64 `json:"order_ids"`
	}
	testutil.MustNoErr(t, json.NewDecoder(rec.Body).Decode(&resp), "decode")
	if len(resp.OrderIDs) != 1 || resp.OrderIDs[0] != blockingOrder.ID {
		t.Errorf("order_ids: got %v, want [%d]", resp.OrderIDs, blockingOrder.ID)
	}

	// Zero writes: group still exists, order still pending.
	if _, err := db.GetNode(src.Grp.ID); err != nil {
		t.Errorf("group was deleted despite 409: %v", err)
	}
	order := testdb.RequireOrder(t, db, blockingOrder.EdgeUUID)
	if order.Status != "pending" {
		t.Errorf("order status after 409: got %q, want pending", order.Status)
	}
}

// TestApiDeleteNodeGroup_ForceFailsBlockedOrdersThenDeletes asserts the
// sequence: FailOrderAtomic runs for every blocked order (each with a
// populated EventOrderFailed) BEFORE DeleteNodeGroup executes, and the NGRP
// deletion emits a SubjectNodeStructureChanged outbox message.
func TestApiDeleteNodeGroup_ForceFailsBlockedOrdersThenDeletes(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	src := setupNodeGroupFixture(t, db, "DEL-FORCE", 0)

	ord1 := createActiveOrderRefSource(t, db, "del-force-1", "line-a", src.Grp.Name)
	ord2 := createActiveOrderRefSource(t, db, "del-force-2", "line-b", src.Grp.Name)

	failedSnap := captureOrderFailed(t, h.engine.EventBus())

	rec := postJSON(t, h.apiDeleteNodeGroup, "/api/node-group/delete",
		map[string]any{"id": src.Grp.ID, "force": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	// Both orders failed.
	if got := testdb.RequireOrder(t, db, ord1.EdgeUUID); got.Status != "failed" {
		t.Errorf("order1 status: got %q, want failed", got.Status)
	}
	if got := testdb.RequireOrder(t, db, ord2.EdgeUUID); got.Status != "failed" {
		t.Errorf("order2 status: got %q, want failed", got.Status)
	}

	// Group deleted.
	if _, err := db.GetNode(src.Grp.ID); err == nil {
		t.Errorf("group %d still exists after force delete", src.Grp.ID)
	}

	// One EventOrderFailed(group_deleted) per blocked order, EdgeUUID and
	// StationID populated, announced by the door that ended it: the count waits
	// for a scanner pass.
	waitForScannerPass(t, h)
	seen := map[int64][]engine.OrderFailedEvent{}
	for _, e := range failedSnap() {
		seen[e.OrderID] = append(seen[e.OrderID], e)
	}
	for _, o := range []*orders.Order{ord1, ord2} {
		if len(seen[o.ID]) != 1 {
			t.Errorf("order %d announced failed %d time(s), want once: %+v", o.ID, len(seen[o.ID]), seen[o.ID])
			continue
		}
		e := seen[o.ID][0]
		if e.ErrorCode != "group_deleted" {
			continue // another door ended it first, and announced it
		}
		if e.EdgeUUID != o.EdgeUUID {
			t.Errorf("order %d: EdgeUUID = %q, want %q", o.ID, e.EdgeUUID, o.EdgeUUID)
		}
		if e.StationID != o.StationUID {
			t.Errorf("order %d: StationID = %q, want %q", o.ID, e.StationID, o.StationUID)
		}
	}

	// NGRP-only path: structure-changed notification enqueued for Edge.
	requireOutboxSubject(t, db, protocol.SubjectNodeStructureChanged)
}

// TestApiDeleteNodeGroup_OneConfirmNamesWhatForceDoes: without force, the
// group delete asks once, before it writes or fails anything, naming every
// thing a forced delete does: the kanban sources its lanes drop and the waiting
// orders taking from it that it fails. One 409 {error, needs_force, kanbans,
// order_ids}, each list only when it names any; the forced re-post does both.
// A group a loader names is kept first, force or not, and nothing is failed.
func TestApiDeleteNodeGroup_OneConfirmNamesWhatForceDoes(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	type group struct {
		fx     *nodeGroupFixture
		kanban string
		orders []*orders.Order
	}
	// newGroup is a group of one lane, which a kanban names as a source when
	// sourced, and from which ordered waiting orders take.
	newGroup := func(prefix string, sourced bool, ordered int) group {
		g := group{fx: setupNodeGroupFixture(t, db, prefix, 1)}
		if sourced {
			g.kanban = "SYN-K-" + prefix
			id, err := db.CreateNodeGroup(g.kanban)
			testutil.MustNoErr(t, err, "the kanban")
			testdb.KanbanSources(t, db, id, g.fx.Lane.ID)
		}
		for i := range ordered {
			g.orders = append(g.orders, createActiveOrderRefSource(t, db, fmt.Sprintf("ask-%s-%d", prefix, i), "line-1", g.fx.Grp.Name))
		}
		return g
	}
	sources := func(g group) int {
		if g.kanban == "" {
			return 0
		}
		k, err := db.GetNodeByName(g.kanban)
		testutil.MustNoErr(t, err, "the kanban")
		srcs, err := db.ListKanbanSources(k.ID)
		testutil.MustNoErr(t, err, "the kanban's sources")
		return len(srcs)
	}
	// statuses is the group's orders' statuses, one word if they agree.
	statuses := func(g group) string {
		seen := map[string]bool{}
		for _, o := range g.orders {
			seen[string(testdb.RequireOrder(t, db, o.EdgeUUID).Status)] = true
		}
		return strings.Join(slices.Sorted(maps.Keys(seen)), ",")
	}
	kept := func(t *testing.T, g group) {
		t.Helper()
		if n, err := db.GetNode(g.fx.Grp.ID); err != nil || n == nil {
			t.Errorf("the asked delete removed the group (err %v)", err)
		}
		if n, err := db.GetNode(g.fx.Lane.ID); err != nil || n == nil {
			t.Errorf("the asked delete removed the lane (err %v)", err)
		}
		if g.kanban != "" && sources(g) != 1 {
			t.Errorf("the asked delete dropped the source: %d left", sources(g))
		}
		// The engine's pass may have queued it meanwhile; it fails none for want of a bin.
		if strings.Contains(statuses(g), "failed") {
			t.Errorf("the asked delete failed an order: %s", statuses(g))
		}
	}
	del := func(g group, force bool) (int, map[string]json.RawMessage) {
		rec := postJSON(t, h.apiDeleteNodeGroup, "/api/nodegroup/delete", map[string]any{"id": g.fx.Grp.ID, "force": force})
		var ans map[string]json.RawMessage
		if rec.Code != http.StatusOK {
			testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &ans), "decode "+rec.Body.String())
		}
		return rec.Code, ans
	}
	lane := func(g group) string {
		return "Lane " + g.fx.Lane.Name + " is a source of kanban " + g.kanban + ": removing it drops that source."
	}
	ordersLine := func(g group) string {
		if len(g.orders) == 1 {
			return "1 order waiting to take from " + g.fx.Grp.Name + ": deleting the group fails it."
		}
		return fmt.Sprintf("%d orders waiting to take from %s: deleting the group fails them.", len(g.orders), g.fx.Grp.Name)
	}

	src, ord, both := newGroup("ASK-S", true, 0), newGroup("ASK-O", false, 1), newGroup("ASK-B", true, 2)
	// answer is a 409's body, each field as its JSON; a list is left out
	// when it names nothing.
	answer := func(says string, needs bool, g group, orderIDs bool) map[string]string {
		a := map[string]string{"error": strconv.Quote(says)}
		if needs {
			a["needs_force"] = "true"
		}
		if g.kanban != "" {
			a["kanbans"] = `["` + g.kanban + `"]`
		}
		if orderIDs {
			ids := make([]string, len(g.orders))
			for i, o := range g.orders {
				ids[i] = strconv.FormatInt(o.ID, 10)
			}
			a["order_ids"] = "[" + strings.Join(ids, ",") + "]"
		}
		return a
	}
	for _, c := range []struct {
		name string
		g    group
		want map[string]string
	}{
		{"sources only", src, answer(lane(src), true, src, false)},
		{"orders only", ord, answer(ordersLine(ord), true, ord, true)},
		{"both", both, answer(lane(both)+" "+ordersLine(both), true, both, true)},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, ans := del(c.g, false)
			got := map[string]string{}
			for k, v := range ans {
				got[k] = string(v)
			}
			if code != http.StatusConflict || fmt.Sprint(got) != fmt.Sprint(c.want) {
				t.Errorf("%d %v\nwant 409 %v", code, got, c.want)
			}
			kept(t, c.g)
		})
	}

	t.Run("the forced re-post", func(t *testing.T) {
		if code, ans := del(both, true); code != http.StatusOK {
			t.Fatalf("%d %v, want 200", code, ans)
		}
		if n, err := db.GetNode(both.fx.Lane.ID); err == nil && n != nil {
			t.Error("the forced delete kept the lane")
		}
		if sources(both) != 0 || statuses(both) != "failed" {
			t.Errorf("forced: %d sources, orders %s; want the source dropped and the orders failed", sources(both), statuses(both))
		}
	})

	t.Run("a group a loader names is kept first", func(t *testing.T) {
		g := newGroup("ASK-N", true, 1)
		_, err := db.CreateLoader(loaders.Loader{Name: "SYN-ASK-LOADER", Role: loaders.RoleConsume,
			Layout: loaders.LayoutSharedWindow, Replenishment: loaders.ReplenishmentOperator, InboundSource: g.fx.Grp.Name})
		testutil.MustNoErr(t, err, "a loader sources from the group")
		for _, force := range []bool{false, true} {
			code, ans := del(g, force)
			if _, named := ans["named_by"]; code != http.StatusConflict || !named || ans["needs_force"] != nil {
				t.Errorf("force %v: %d %v, want 409 named_by and no needs_force", force, code, ans)
			}
			kept(t, g)
		}
	})
}

// TestDeleteNodeGroup_AGroupAClaimOrALoaderNamesIsKept: neither group delete
// door (/nodes/delete, handleNodeDelete; /api/nodegroup/delete, force or not)
// deletes a group a station's claim or a live loader's leg names, and each
// names who to change first. The names come from store.DB.ReferencesToNodeName
// (the rename warning's read); an archived loader's leg names nothing anyone
// runs, so a group only it names still deletes. The groups are empty, because
// the page's door deletes only a group with no children.
//
// Scar: the doors once checked only active orders naming the group as a
// source, so a claim or a loader was left naming a node that was gone.
func TestDeleteNodeGroup_AGroupAClaimOrALoaderNamesIsKept(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	group := func(name string) *nodes.Node {
		id, err := db.CreateNodeGroup(name)
		testutil.MustNoErr(t, err, "group "+name)
		g, err := db.GetNode(id)
		testutil.MustNoErr(t, err, "read group "+name)
		return g
	}
	doors := []struct {
		name string
		del  func(g *nodes.Node) *httptest.ResponseRecorder
		ok   int
	}{
		{"the Nodes page", func(g *nodes.Node) *httptest.ResponseRecorder {
			form := url.Values{}
			form.Set("id", strconv.FormatInt(g.ID, 10))
			return postForm(t, h.handleNodeDelete, "/nodes/delete", form)
		}, http.StatusSeeOther},
		{"the group API", func(g *nodes.Node) *httptest.ResponseRecorder {
			return postJSON(t, h.apiDeleteNodeGroup, "/api/nodegroup/delete", map[string]any{"id": g.ID})
		}, http.StatusOK},
		{"the group API, forced", func(g *nodes.Node) *httptest.ResponseRecorder {
			return postJSON(t, h.apiDeleteNodeGroup, "/api/nodegroup/delete", map[string]any{"id": g.ID, "force": true})
		}, http.StatusOK},
	}
	// One group per (who names it, door), so each door's answer stands alone.
	var claims []plantclaims.ClaimRow
	type want struct {
		why, door, named string
		grp              *nodes.Node
		kept             bool
		ok               int
		del              func(g *nodes.Node) *httptest.ResponseRecorder
	}
	var cases []want
	for d, door := range doors {
		in, part := group(fmt.Sprintf("SYN-DEL-IN-%d", d)), group(fmt.Sprintf("SYN-DEL-PART-%d", d))
		leg, gone := group(fmt.Sprintf("SYN-DEL-LEG-%d", d)), group(fmt.Sprintf("SYN-DEL-GONE-%d", d))
		claims = append(claims,
			plantclaims.ClaimRow{ProcessID: "SYN-DEL-LINE", StyleID: "RUN", CoreNodeName: fmt.Sprintf("SYN-DEL-SEAT-%d-1", d),
				Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSimple, PayloadCode: "PART-A", InboundSource: in.Name},
			plantclaims.ClaimRow{ProcessID: "SYN-DEL-LINE", StyleID: "RUN", CoreNodeName: fmt.Sprintf("SYN-DEL-SEAT-%d-2", d),
				Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeSimple, PayloadCode: "PART-A", PartialDestination: part.Name})
		_, err := db.CreateLoader(loaders.Loader{Name: "SYN-DEL-LOADER-" + leg.Name, Role: loaders.RoleConsume,
			Layout: loaders.LayoutSharedWindow, Replenishment: loaders.ReplenishmentOperator, InboundSource: leg.Name})
		testutil.MustNoErr(t, err, "a loader sources from "+leg.Name)
		archived, err := db.CreateLoader(loaders.Loader{Name: "SYN-DEL-LOADER-" + gone.Name, Role: loaders.RoleConsume,
			Layout: loaders.LayoutSharedWindow, Replenishment: loaders.ReplenishmentOperator, OutboundDest: gone.Name})
		testutil.MustNoErr(t, err, "a loader sends to "+gone.Name)
		testutil.MustNoErr(t, db.DeleteLoader(archived), "that loader is archived")
		cases = append(cases,
			want{"a claim's inbound source", door.name, "claim of SYN-DEL-LINE / RUN", in, true, door.ok, door.del},
			want{"a claim's partial destination", door.name, "claim of SYN-DEL-LINE / RUN", part, true, door.ok, door.del},
			want{"a live loader's inbound source", door.name, "loader SYN-DEL-LOADER-" + leg.Name, leg, true, door.ok, door.del},
			want{"only an archived loader's outbound", door.name, "", gone, false, door.ok, door.del})
	}
	_, err := db.ReplacePlantClaimsFromStation("SYN-DEL-LINE", "edge-del.line",
		[]plantclaims.StyleRow{{ProcessID: "SYN-DEL-LINE", StyleID: "RUN", IsActive: true}}, claims, nil, 0)
	testutil.MustNoErr(t, err, "mirror: the claims")

	for _, c := range cases {
		rec := c.del(c.grp)
		_, gerr := db.GetNode(c.grp.ID)
		switch {
		case c.kept && (rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), c.named) || gerr != nil):
			t.Errorf("%s, %s: status %d body %q, group kept %v; want 409 naming %q and the group kept",
				c.why, c.door, rec.Code, strings.TrimSpace(rec.Body.String()), gerr == nil, c.named)
		case !c.kept && (rec.Code != c.ok || gerr == nil):
			t.Errorf("%s, %s: status %d body %q, group kept %v; want %d and the group deleted",
				c.why, c.door, rec.Code, strings.TrimSpace(rec.Body.String()), gerr == nil, c.ok)
		}
	}
}

// TestDeleteNodeGroup_ChildrenAndHistoryAreAnsweredNotA500: the Nodes page's
// delete of a group with a child gives the child back to the grid and drops the
// group, as the group door does, where it answered a raw 500 on the parent key.
// A group the bin ledger names (cms_transactions) is refused at both doors with
// 409 saying why, and nothing is written; a slot the ledger names is refused the
// same way at the Nodes page.
//
// Scar: at Springfield, deleting a loader node its bin ledger rows still named
// answered a raw 500 at both group doors and the Nodes page.
func TestDeleteNodeGroup_ChildrenAndHistoryAreAnsweredNotA500(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	group := func(name string, children ...string) (*nodes.Node, []*nodes.Node) {
		t.Helper()
		id, err := db.CreateNodeGroup(name)
		testutil.MustNoErr(t, err, "group "+name)
		testdb.MarkGroup(t, db, id)
		g, err := db.GetNode(id)
		testutil.MustNoErr(t, err, "read "+name)
		var kids []*nodes.Node
		for _, c := range children {
			n := &nodes.Node{Name: c, Enabled: true, ParentID: &id}
			testutil.MustNoErr(t, db.CreateNode(n), c)
			kids = append(kids, n)
		}
		return g, kids
	}
	ledger := func(n *nodes.Node) {
		t.Helper()
		_, err := db.Exec(`INSERT INTO cms_transactions (node_id, node_name, cat_id, source_type) VALUES ($1, $2, 'SYN-CAT', 'correction')`,
			n.ID, n.Name)
		testutil.MustNoErr(t, err, "a ledger row naming "+n.Name)
	}
	pageDelete := func(n *nodes.Node) *httptest.ResponseRecorder {
		form := url.Values{}
		form.Set("id", strconv.FormatInt(n.ID, 10))
		return postForm(t, h.handleNodeDelete, "/nodes/delete", form)
	}
	still := func(g *nodes.Node, kid *nodes.Node) {
		t.Helper()
		if got, err := db.GetNode(g.ID); err != nil || got == nil {
			t.Errorf("the refused delete removed %s (err %v)", g.Name, err)
		}
		if got, err := db.GetNode(kid.ID); err != nil || got.ParentID == nil || *got.ParentID != g.ID {
			t.Errorf("the refused delete moved %s out of %s (err %v)", kid.Name, g.Name, err)
		}
	}

	plain, kids := group("SYN-F80-PLAIN", "SYN-F80-SLOT")
	if rr := pageDelete(plain); rr.Code != http.StatusSeeOther {
		t.Errorf("the Nodes page's delete of a group with a child: %d %s, want it deleted", rr.Code, strings.TrimSpace(rr.Body.String()))
	}
	if got, err := db.GetNode(kids[0].ID); err != nil || got.ParentID != nil {
		t.Errorf("the child still stands in a group after its group's delete (err %v)", err)
	}
	if got, err := db.GetNode(plain.ID); err == nil && got != nil {
		t.Errorf("the group %s survived its delete", got.Name)
	}

	for d, door := range []struct {
		name string
		del  func(g *nodes.Node) *httptest.ResponseRecorder
	}{
		{"the Nodes page", pageDelete},
		{"the group API", func(g *nodes.Node) *httptest.ResponseRecorder {
			return postJSON(t, h.apiDeleteNodeGroup, "/api/nodegroup/delete", map[string]any{"id": g.ID})
		}},
	} {
		kept, kids := group(fmt.Sprintf("SYN-F80-LEDGER-%d", d), fmt.Sprintf("SYN-F80-LEDGER-SLOT-%d", d))
		ledger(kept)
		rr := door.del(kept)
		if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "the bin ledger names it in 1 row ") {
			t.Errorf("%s: a group the ledger names: %d %s, want 409 saying the bin ledger names it", door.name, rr.Code,
				strings.TrimSpace(rr.Body.String()))
		}
		still(kept, kids[0])
	}

	slot := &nodes.Node{Name: "SYN-F80-LONE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(slot), "a slot")
	ledger(slot)
	if rr := pageDelete(slot); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "bin ledger") {
		t.Errorf("the Nodes page's delete of a slot the ledger names: %d %s, want 409 saying why", rr.Code, strings.TrimSpace(rr.Body.String()))
	}
}

// settingsAuditCount counts a node's audit rows of one action.
func settingsAuditCount(t *testing.T, db *store.DB, nodeID int64, action string) int {
	t.Helper()
	entries, err := db.ListEntityAudit("node", nodeID)
	testutil.MustNoErr(t, err, "read the audit")
	n := 0
	for _, a := range entries {
		if a.Action == action {
			n++
		}
	}
	return n
}

// settingsBinTypes is two synthetic bin types for the settings door's tests.
func settingsBinTypes(t *testing.T, db *store.DB, prefix string) (big, small int64) {
	t.Helper()
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code) VALUES ($1) RETURNING id`,
		prefix+"-BIG").Scan(&big), "big type")
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code) VALUES ($1) RETURNING id`,
		prefix+"-SMALL").Scan(&small), "small type")
	return big, small
}

// TestApiNodeGroupSettings_WritesOnlyWhatWasSent: the settings door writes the
// fields sent and nothing else, so a save that changes the storage order leaves
// the bin types, the stations and the retrieval order as they were and audits
// only what moved; an unchanged display name leaves no second row; a list sent
// without its mode keeps the stored mode.
func TestApiNodeGroupSettings_WritesOnlyWhatWasSent(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	fx := setupNodeGroupFixture(t, db, "SETONLY", 2)
	big, small := settingsBinTypes(t, db, "SETONLY")
	ns := h.engine.NodeService()
	testutil.MustNoErr(t, ns.ApplyBinTypes(fx.Grp.ID, "specific", []int64{big}), "stored bin types")
	testutil.MustNoErr(t, db.SetNodeProperty(fx.Grp.ID, "retrieve_algorithm", "COST"), "stored retrieval")
	post := func(body map[string]any) {
		t.Helper()
		body["group_id"] = fx.Grp.ID
		rec := postJSON(t, h.apiNodeGroupSettings, "/api/nodegroup/settings", body)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
			t.Fatalf("settings %v: %d %s, want 200 {ok:true}", body, rec.Code, rec.Body.String())
		}
	}

	post(map[string]any{"store_algorithm": "DPTH", "display_name": "Front row"})
	post(map[string]any{"display_name": "Front row"})
	g, err := db.GetNode(fx.Grp.ID)
	testutil.MustNoErr(t, err, "read the group")
	if g.DisplayName != "Front row" || !g.Enabled ||
		db.GetNodeProperty(g.ID, "store_algorithm") != "DPTH" || db.GetNodeProperty(g.ID, "retrieve_algorithm") != "COST" {
		t.Errorf("after the save: display %q enabled %v store %q retrieve %q", g.DisplayName, g.Enabled,
			db.GetNodeProperty(g.ID, "store_algorithm"), db.GetNodeProperty(g.ID, "retrieve_algorithm"))
	}
	for action, want := range map[string]int{"display_name_set": 1, "property:store_algorithm": 1,
		"property:retrieve_algorithm": 0, "bin_types": 0, "bin_type_mode": 0, "station_mode": 0} {
		if got := settingsAuditCount(t, db, g.ID, action); got != want {
			t.Errorf("%s audit rows = %d, want %d", action, got, want)
		}
	}
	types, err := ns.ListBinTypesForNode(g.ID)
	testutil.MustNoErr(t, err, "read the bin types")
	if len(types) != 1 || types[0].ID != big {
		t.Errorf("bin types = %v, want the stored one kept", types)
	}

	post(map[string]any{"bin_type_ids": []int64{small}, "enabled": false})
	g, err = db.GetNode(fx.Grp.ID)
	testutil.MustNoErr(t, err, "read the group")
	types, err = ns.ListBinTypesForNode(g.ID)
	testutil.MustNoErr(t, err, "read the bin types")
	if g.Enabled || db.GetNodeProperty(g.ID, "bin_type_mode") != "specific" || len(types) != 1 || types[0].ID != small {
		t.Errorf("list without its mode: enabled %v mode %q types %v, want off, specific, the small type",
			g.Enabled, db.GetNodeProperty(g.ID, "bin_type_mode"), types)
	}
}

// TestApiNodeGroupSettings_RefusesBeforeWriting: a word a setting's reader
// does not take, a node that is not a group, and a narrowing of bin types that
// strands a cart standing in the group each write nothing; the last is the
// holds-bins confirm, answered by a re-post with force.
func TestApiNodeGroupSettings_RefusesBeforeWriting(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	fx := setupNodeGroupFixture(t, db, "SETREF", 1)
	_, small := settingsBinTypes(t, db, "SETREF")
	direct := &nodes.Node{Name: "GRP-SETREF-D1", ParentID: &fx.Grp.ID, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(direct), "a direct slot")
	testdb.CreateBinAtNode(t, db, "SETREF-P", direct.ID, "SETREF-CART")

	for _, c := range []struct {
		body map[string]any
		code int
		says string
	}{
		{map[string]any{"group_id": fx.Grp.ID, "retrieve_algorithm": "SYN-NONE", "store_algorithm": "DPTH"},
			http.StatusBadRequest, `"SYN-NONE" is not a retrieve_algorithm: use FIFO, COST or FAVL.`},
		{map[string]any{"group_id": fx.Grp.ID, "station_mode": "SYN-MODE", "store_algorithm": "DPTH"},
			http.StatusBadRequest, `"SYN-MODE" is not a station_mode`},
		{map[string]any{"group_id": fx.Lane.ID, "store_algorithm": "DPTH"},
			http.StatusBadRequest, "is not a node group"},
		{map[string]any{"group_id": fx.Grp.ID, "bin_type_mode": "specific", "bin_type_ids": []int64{small}, "store_algorithm": "DPTH"},
			http.StatusConflict, "SETREF-CART"},
	} {
		rec := postJSON(t, h.apiNodeGroupSettings, "/api/nodegroup/settings", c.body)
		var ans struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &ans)
		if rec.Code != c.code || !strings.Contains(ans.Error, c.says) {
			t.Errorf("%v: %d %s, want %d saying %q", c.body, rec.Code, rec.Body.String(), c.code, c.says)
		}
		if c.code == http.StatusConflict && !strings.Contains(rec.Body.String(), `"needs_force":true`) {
			t.Errorf("the holds-bins refusal carries no needs_force: %s", rec.Body.String())
		}
	}
	if got := db.GetNodeProperty(fx.Grp.ID, "store_algorithm"); got != "" {
		t.Errorf("a refused save wrote store_algorithm %q", got)
	}
	if got := db.GetNodeProperty(fx.Grp.ID, "bin_type_mode"); got != "" {
		t.Errorf("a refused save wrote bin_type_mode %q", got)
	}

	rec := postJSON(t, h.apiNodeGroupSettings, "/api/nodegroup/settings", map[string]any{
		"group_id": fx.Grp.ID, "bin_type_mode": "specific", "bin_type_ids": []int64{small}, "force": true})
	types, err := h.engine.NodeService().ListBinTypesForNode(fx.Grp.ID)
	testutil.MustNoErr(t, err, "read the bin types")
	if rec.Code != http.StatusOK || len(types) != 1 || types[0].ID != small {
		t.Errorf("forced: %d %s types %v, want 200 and the small type", rec.Code, rec.Body.String(), types)
	}
}

// TestApiNodeGroupSettings_AOneLaneGroupKeepsOneBinType: a group that is one
// lane is refused a bin-type save that leaves it two types or any type, 409 in
// the rule's words and with no force offered, and writes nothing; one type is
// saved.
func TestApiNodeGroupSettings_AOneLaneGroupKeepsOneBinType(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	fx := setupNodeGroupFixture(t, db, "SETONE", 2)
	big, small := settingsBinTypes(t, db, "SETONE")
	for _, c := range []struct {
		body map[string]any
		says string
	}{
		{map[string]any{"bin_type_mode": "specific", "bin_type_ids": []int64{big, small}},
			"Lane GRP-SETONE-L1 takes SETONE-BIG, SETONE-SMALL: a group that is one lane holds one bin type."},
		{map[string]any{"bin_type_mode": "all"},
			"Lane GRP-SETONE-L1 takes any bin type: a group that is one lane holds one bin type."},
	} {
		c.body["group_id"] = fx.Grp.ID
		rec := postJSON(t, h.apiNodeGroupSettings, "/api/nodegroup/settings", c.body)
		var ans struct {
			Error      string `json:"error"`
			NeedsForce bool   `json:"needs_force"`
		}
		testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &ans), "decode "+rec.Body.String())
		if rec.Code != http.StatusConflict || ans.Error != c.says || ans.NeedsForce {
			t.Errorf("%v: %d %s, want 409 saying %q", c.body, rec.Code, rec.Body.String(), c.says)
		}
	}
	types, err := h.engine.NodeService().ListBinTypesForNode(fx.Grp.ID)
	testutil.MustNoErr(t, err, "read the bin types")
	if len(types) != 0 || db.GetNodeProperty(fx.Grp.ID, "bin_type_mode") != "" {
		t.Errorf("refused saves wrote mode %q types %v", db.GetNodeProperty(fx.Grp.ID, "bin_type_mode"), types)
	}

	rec := postJSON(t, h.apiNodeGroupSettings, "/api/nodegroup/settings", map[string]any{
		"group_id": fx.Grp.ID, "bin_type_mode": "specific", "bin_type_ids": []int64{big}})
	types, err = h.engine.NodeService().ListBinTypesForNode(fx.Grp.ID)
	testutil.MustNoErr(t, err, "read the bin types")
	if rec.Code != http.StatusOK || len(types) != 1 || types[0].ID != big {
		t.Errorf("one type: %d %s types %v, want 200 and the big type", rec.Code, rec.Body.String(), types)
	}
}

// TestApiNodeGroupSettings_OverflowIsAPlainGroupsOnly: a plain group's
// overflow is another group by name, written and audited through the kanban
// save; "" clears it; itself, a name that is no group, and any overflow on a
// kanban are refused.
func TestApiNodeGroupSettings_OverflowIsAPlainGroupsOnly(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	plain := testdb.MarkedGroup(t, db, "GRP-OVF-PLAIN")
	testdb.MarkedGroup(t, db, "GRP-OVF-SPILL")
	kanbanID := testdb.MarkedGroup(t, db, "GRP-OVF-KANBAN")
	testdb.KanbanStrict(t, db, *kanbanID, false)
	post := func(id int64, overflow string) *httptest.ResponseRecorder {
		return postJSON(t, h.apiNodeGroupSettings, "/api/nodegroup/settings",
			map[string]any{"group_id": id, "overflow": overflow})
	}

	if rec := post(*plain, "GRP-OVF-SPILL"); rec.Code != http.StatusOK {
		t.Fatalf("overflow to a plain group: %d %s", rec.Code, rec.Body.String())
	}
	if got := db.GetNodeProperty(*plain, nodes.PropOverflowDestination); got != "GRP-OVF-SPILL" {
		t.Errorf("overflow property = %q, want GRP-OVF-SPILL", got)
	}
	if n := settingsAuditCount(t, db, *plain, "property:"+nodes.PropOverflowDestination); n != 1 {
		t.Errorf("%d overflow audit rows, want 1", n)
	}
	for _, c := range []struct {
		id         int64
		name, says string
	}{
		{*plain, "GRP-OVF-PLAIN", "A group cannot overflow into itself."},
		{*plain, "SYN-NO-SUCH-GROUP", "SYN-NO-SUCH-GROUP is not a node group."},
		{*kanbanID, "GRP-OVF-SPILL", "A kanban has no overflow."},
	} {
		rec := post(c.id, c.name)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.says) {
			t.Errorf("overflow %q on %d: %d %s, want 400 %q", c.name, c.id, rec.Code, rec.Body.String(), c.says)
		}
	}
	if got := db.GetNodeProperty(*plain, nodes.PropOverflowDestination); got != "GRP-OVF-SPILL" {
		t.Errorf("a refused overflow changed the property to %q", got)
	}
	if rec := post(*plain, ""); rec.Code != http.StatusOK || db.GetNodeProperty(*plain, nodes.PropOverflowDestination) != "" {
		t.Errorf("clearing the overflow: %d %s, property %q", rec.Code, rec.Body.String(),
			db.GetNodeProperty(*plain, nodes.PropOverflowDestination))
	}
}

// settingsState is everything the settings door can write for a group, as
// one string: display name, switch, stations, bin types, the settings it
// writes as properties, the overflow and the audit rows.
func settingsState(t *testing.T, h *Handlers, db *store.DB, id int64) string {
	t.Helper()
	ns := h.engine.NodeService()
	n, err := db.GetNode(id)
	testutil.MustNoErr(t, err, "read the group")
	stations, err := ns.ListStationsForNode(id)
	testutil.MustNoErr(t, err, "read the stations")
	types, err := ns.ListBinTypesForNode(id)
	testutil.MustNoErr(t, err, "read the bin types")
	var typeIDs []int64
	for _, bt := range types {
		typeIDs = append(typeIDs, bt.ID)
	}
	props := map[string]string{}
	for _, k := range []string{"station_mode", "bin_type_mode", binresolver.PropRetrieveAlgorithm,
		binresolver.PropStoreAlgorithm, binresolver.PropResolveAround, nodes.PropOverflowDestination} {
		props[k] = db.GetNodeProperty(id, k)
	}
	audit, err := db.ListEntityAudit("node", id)
	testutil.MustNoErr(t, err, "read the audit")
	return fmt.Sprintf("name %q enabled %v stations %v types %v props %v audit rows %d",
		n.DisplayName, n.Enabled, stations, typeIDs, props, len(audit))
}

// TestApiNodeGroupSettings_ARefusalWritesNothing: a save that sends every
// field the door writes and meets one refusal leaves every one of them as
// stored, for each kind: a setting's words (400), the overflow (400), the
// one-lane rule (409) and the holds-bins confirm (409 needs_force).
func TestApiNodeGroupSettings_ARefusalWritesNothing(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	_, small := settingsBinTypes(t, db, "SETNIL")
	testdb.MarkedGroup(t, db, "GRP-SETNIL-SPILL")
	every := func(g *nodes.Node) map[string]any {
		return map[string]any{"group_id": g.ID, "display_name": "SYN Renamed", "enabled": false,
			"station_mode": "specific", "stations": []string{"SYN-SETNIL-ST"},
			"bin_type_mode": "specific", "bin_type_ids": []int64{small},
			"retrieve_algorithm": "COST", "store_algorithm": "DPTH", "resolve_around": "on",
			"overflow": "GRP-SETNIL-SPILL"}
	}
	// withCart is a group of a lane and a direct slot holding a cart of
	// another type than small: narrowing its bin types to small strands it.
	withCart := func(prefix string) *nodes.Node {
		fx := setupNodeGroupFixture(t, db, prefix, 1)
		direct := &nodes.Node{Name: "GRP-" + prefix + "-D1", ParentID: &fx.Grp.ID, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(direct), "a direct slot")
		testdb.CreateBinAtNode(t, db, prefix+"-P", direct.ID, prefix+"-CART")
		return fx.Grp
	}
	for _, c := range []struct {
		kind   string
		group  *nodes.Node
		change map[string]any
		code   int
		says   string
		force  bool
	}{
		{"a setting's words", setupNodeGroupFixture(t, db, "SETNIL-W", 1).Grp, map[string]any{"retrieve_algorithm": "SYN-NONE"},
			http.StatusBadRequest, `"SYN-NONE" is not a retrieve_algorithm`, false},
		{"the overflow", setupNodeGroupFixture(t, db, "SETNIL-O", 1).Grp, map[string]any{"overflow": "GRP-SETNIL-O"},
			http.StatusBadRequest, "A group cannot overflow into itself.", false},
		{"the one-lane rule", setupNodeGroupFixture(t, db, "SETNIL-L", 1).Grp,
			map[string]any{"bin_type_mode": "all", "bin_type_ids": nil},
			http.StatusConflict, "a group that is one lane holds one bin type", false},
		{"the holds-bins confirm", withCart("SETNIL-F"), map[string]any{},
			http.StatusConflict, "SETNIL-F-CART", true},
	} {
		t.Run(c.kind, func(t *testing.T) {
			body := every(c.group)
			for k, v := range c.change {
				if v == nil {
					delete(body, k)
					continue
				}
				body[k] = v
			}
			before := settingsState(t, h, db, c.group.ID)
			rec := postJSON(t, h.apiNodeGroupSettings, "/api/nodegroup/settings", body)
			var ans struct {
				Error string `json:"error"`
				Needs bool   `json:"needs_force"`
			}
			testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &ans), "decode "+rec.Body.String())
			if rec.Code != c.code || !strings.Contains(ans.Error, c.says) || ans.Needs != c.force {
				t.Errorf("%d %s, want %d saying %q, needs_force %v", rec.Code, rec.Body.String(), c.code, c.says, c.force)
			}
			if after := settingsState(t, h, db, c.group.ID); after != before {
				t.Errorf("the refused save wrote:\n before %s\n after  %s", before, after)
			}
		})
	}
}

// TestApiNodeGroupSettings_AWriteThatFailsPartWay: a save some of whose parts
// fail to write answers 500 naming only the parts not saved, one clause each
// in write order, by the pop-up's word for each and a cause in plain words
// (the database's own text goes to the log), and writes every other part it
// was sent; the page shows the door's words alone and reads the group again.
// A station named twice breaks the stations' key after the station mode is
// written, and a bin type named twice the bin types' key after their mode;
// the retrieve setting is written after both.
func TestApiNodeGroupSettings_AWriteThatFailsPartWay(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	ns := h.engine.NodeService()
	_, small := settingsBinTypes(t, db, "SETPART")
	const failed = " not saved: the write to the database failed (Core's log says why)"
	for _, c := range []struct {
		name, prefix string
		types        []int64
		says         []string // each clause, in order
	}{
		{"one part", "SETPART-1", nil, []string{"Stations of GRP-SETPART-1 were" + failed}},
		{"two parts", "SETPART-2", []int64{small, small}, []string{"Stations of GRP-SETPART-2 were" + failed,
			"bin types of GRP-SETPART-2 were" + failed}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := setupNodeGroupFixture(t, db, c.prefix, 1)
			body := map[string]any{"group_id": fx.Grp.ID, "display_name": "SYN Part", "station_mode": "specific",
				"stations": []string{"SYN-ST", "SYN-ST"}, "retrieve_algorithm": "COST"}
			if c.types != nil {
				body["bin_type_mode"], body["bin_type_ids"] = "specific", c.types
			}
			rec := postJSON(t, h.apiNodeGroupSettings, "/api/nodegroup/settings", body)
			var ans struct {
				Error string `json:"error"`
			}
			testutil.MustNoErr(t, json.Unmarshal(rec.Body.Bytes(), &ans), "decode "+rec.Body.String())
			clauses := strings.Split(ans.Error, "; ")
			named := rec.Code == http.StatusInternalServerError && len(clauses) == len(c.says)
			for i := 0; named && i < len(clauses); i++ {
				named = clauses[i] == c.says[i]
			}
			if !named {
				t.Errorf("%d %s, want 500 naming only %q", rec.Code, rec.Body.String(), c.says)
			}
			stations, err := ns.ListStationsForNode(fx.Grp.ID)
			testutil.MustNoErr(t, err, "read the stations")
			types, err := ns.ListBinTypesForNode(fx.Grp.ID)
			testutil.MustNoErr(t, err, "read the bin types")
			g, err := db.GetNode(fx.Grp.ID)
			testutil.MustNoErr(t, err, "read the group")
			mode, retrieve := db.GetNodeProperty(fx.Grp.ID, "station_mode"), db.GetNodeProperty(fx.Grp.ID, binresolver.PropRetrieveAlgorithm)
			if g.DisplayName != "SYN Part" || mode != "specific" || len(stations) != 0 || len(types) != 0 || retrieve != "COST" {
				t.Errorf("name %q, station_mode %q, stations %v, %d bin types, retrieve %q; want the name, the mode and the retrieve written, no stations, no bin types",
					g.DisplayName, mode, stations, len(types), retrieve)
			}
		})
	}
}
