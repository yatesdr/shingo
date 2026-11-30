//go:build docker

package www

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/engine"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/plantclaims"
)

// Characterization tests for handlers_nodegroup.go — pinned before the Stage 1
// refactor that replaces h.engine.DB() with named query methods. These tests
// exercise the HTTP surface only (postJSON + rec.Code + DB/event observables),
// so they remain green after the refactor without modification.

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
	if err != nil {
		t.Fatalf("create node group: %v", err)
	}
	testdb.MarkGroup(t, db, grpID)
	laneID, err := db.AddLane(grpID, "GRP-"+prefix+"-L1")
	if err != nil {
		t.Fatalf("add lane: %v", err)
	}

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
	if err != nil {
		t.Fatalf("get group after create: %v", err)
	}
	lane, err := db.GetNode(laneID)
	if err != nil {
		t.Fatalf("get lane after create: %v", err)
	}
	return &nodeGroupFixture{Grp: grp, Lane: lane, Slots: slots}
}

// reparentFixture is the layout required by apiReparentNode's block-check
// path: a physical (non-synthetic) node sitting directly under a source NGRP,
// plus a destination NGRP to move it into. Synthetic nodes (NGRP, LANE) are
// rejected by the handler's synthetic guard (apiReparentNode, handlers_nodegroup.go) —
// only physical direct-children-of-NGRP (the "shuffle slot" shape used in
// testdb/compound.go) exercise the order-block guard.
type reparentFixture struct {
	SrcGrp      *nodes.Node
	DstGrpID    int64
	DirectChild *nodes.Node
}

// setupReparentFixture builds a src NGRP + dst NGRP + a non-synthetic node
// whose parent is the src NGRP. prefix disambiguates names across tests.
func setupReparentFixture(t *testing.T, db *store.DB, prefix string) *reparentFixture {
	t.Helper()
	srcID, err := db.CreateNodeGroup("GRP-" + prefix + "-SRC")
	if err != nil {
		t.Fatalf("create src group: %v", err)
	}
	testdb.MarkGroup(t, db, srcID)
	dstID, err := db.CreateNodeGroup("GRP-" + prefix + "-DST")
	if err != nil {
		t.Fatalf("create dst group: %v", err)
	}
	testdb.MarkGroup(t, db, dstID)
	child := &nodes.Node{
		Name:     "NODE-" + prefix + "-CHILD",
		ParentID: &srcID,
		Enabled:  true,
	}
	testutil.MustNoErr(t, db.CreateNode(child), "create direct child")
	srcGrp, err := db.GetNode(srcID)
	if err != nil {
		t.Fatalf("get src group: %v", err)
	}
	child, err = db.GetNode(child.ID)
	if err != nil {
		t.Fatalf("get direct child: %v", err)
	}
	return &reparentFixture{SrcGrp: srcGrp, DstGrpID: dstID, DirectChild: child}
}

// createActiveOrderRefSource inserts a pending order whose source_node matches
// the given group name, so the reparent/delete guards' call to
// ListActiveOrdersBySourceRef returns it.
func createActiveOrderRefSource(t *testing.T, db *store.DB, uuid, station, sourceName string) *orders.Order {
	t.Helper()
	o := &orders.Order{
		EdgeUUID:     uuid,
		StationUID:   station,
		OrderType:    "retrieve",
		Status:       "pending",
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
	if err != nil {
		t.Fatalf("list outbox: %v", err)
	}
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
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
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

// TestNodeGroupDoors_ANameOfSpaces (docket B19): the group and lane doors
// refuse a name that is only spaces as they refuse "" (400), by the one rule
// the store holds (nodes.NameIsBlank), and save nothing. Before it both were
// saved.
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
	rec = postJSON(t, h.apiAddLane, "/api/node-group/add-lane",
		map[string]any{"group_id": grpID, "name": "  "})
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

// --- apiAddLane -------------------------------------------------------------

// A lane needs a waiting spot: adding one to a group without any is a 400 that
// tells the person what to do, and so is clearing the last spot of a group that
// has lanes. Both are the store's refusal (nodes.ErrLaneUnmarked) answered at
// the door.
func TestApiAddLane_AGroupWithoutWaitingSpotsIsTold(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)

	grpID, err := db.CreateNodeGroup("GRP-NOSPOTS")
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	rec := postJSON(t, h.apiAddLane, "/api/node-group/add-lane",
		map[string]any{"group_id": grpID, "name": "GRP-NOSPOTS-L1"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "waiting spot") {
		t.Fatalf("add lane to a group without waiting spots: %d %s, want 400 naming the waiting spots",
			rec.Code, rec.Body.String())
	}

	testdb.MarkGroup(t, db, grpID)
	rec = postJSON(t, h.apiAddLane, "/api/node-group/add-lane",
		map[string]any{"group_id": grpID, "name": "GRP-NOSPOTS-L1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("add lane once the group has a waiting spot: %d %s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, h.apiNodePropertyDelete, "/api/nodes/properties/delete",
		map[string]any{"node_id": grpID, "key": "group_wait_points"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "waiting spot") {
		t.Fatalf("clear the last waiting spot of a group with a lane: %d %s, want 400", rec.Code, rec.Body.String())
	}
}

func TestApiAddLane_HappyPath(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	snap := captureNodeUpdated(t, h.engine.EventBus())

	grpID, err := db.CreateNodeGroup("GRP-ADDLANE")
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	testdb.MarkGroup(t, db, grpID)

	rec := postJSON(t, h.apiAddLane, "/api/node-group/add-lane",
		map[string]any{"group_id": grpID, "name": "GRP-ADDLANE-L1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	testutil.MustNoErr(t, json.NewDecoder(rec.Body).Decode(&resp), "decode response")
	if resp.ID == 0 {
		t.Fatalf("lane ID missing in response: %+v", resp)
	}

	lane, err := db.GetNode(resp.ID)
	if err != nil {
		t.Fatalf("get lane: %v", err)
	}
	if lane.NodeTypeCode != "LANE" {
		t.Errorf("lane type: got %q, want LANE", lane.NodeTypeCode)
	}
	if lane.ParentID == nil || *lane.ParentID != grpID {
		t.Errorf("lane parent: got %v, want %d", lane.ParentID, grpID)
	}

	var matched bool
	for _, e := range snap() {
		if e.NodeID == resp.ID && e.Action == "created" {
			matched = true
			break
		}
	}
	if !matched {
		t.Errorf("expected NodeUpdated(created) for lane %d, got %+v", resp.ID, snap())
	}
}

func TestApiAddLane_MissingFields(t *testing.T) {
	t.Parallel()
	h, _ := testHandlers(t)
	rec := postJSON(t, h.apiAddLane, "/api/node-group/add-lane",
		map[string]any{"group_id": 0, "name": ""})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status: got %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

// --- apiReorderLaneSlots ----------------------------------------------------

func TestApiReorderLaneSlots_HappyPath(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	fx := setupNodeGroupFixture(t, db, "REORDER", 3)
	snap := captureNodeUpdated(t, h.engine.EventBus())

	reversed := []int64{fx.Slots[2].ID, fx.Slots[1].ID, fx.Slots[0].ID}
	rec := postJSON(t, h.apiReorderLaneSlots, "/api/node-group/reorder-lane-slots",
		map[string]any{"lane_id": fx.Lane.ID, "ordered_ids": reversed})
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	slots, err := db.ListLaneSlots(fx.Lane.ID)
	if err != nil {
		t.Fatalf("list lane slots: %v", err)
	}
	if len(slots) != 3 {
		t.Fatalf("slot count: got %d, want 3", len(slots))
	}
	for i, s := range slots {
		if s.ID != reversed[i] {
			t.Errorf("slot[%d]: got node %d, want %d", i, s.ID, reversed[i])
		}
	}

	var matched bool
	for _, e := range snap() {
		if e.NodeID == fx.Lane.ID && e.Action == "reordered" {
			matched = true
			break
		}
	}
	if !matched {
		t.Errorf("expected NodeUpdated(reordered) for lane %d, got %+v", fx.Lane.ID, snap())
	}
}

func TestApiReorderLaneSlots_NotALane(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	fx := setupNodeGroupFixture(t, db, "NOLANE", 1)

	// Pass the NGRP ID (not a LANE) — handler must reject.
	rec := postJSON(t, h.apiReorderLaneSlots, "/api/node-group/reorder-lane-slots",
		map[string]any{"lane_id": fx.Grp.ID, "ordered_ids": []int64{fx.Slots[0].ID}})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status: got %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

// --- apiReparentNode --------------------------------------------------------

// TestApiReparentNode_NonForceBlocked asserts the reparent guard returns 409
// with blocked order IDs and performs zero writes when force=false. Uses a
// physical direct-child-of-NGRP; synthetic nodes (LANE, NGRP) are rejected
// earlier by the synthetic guard and never reach the block check.
func TestApiReparentNode_NonForceBlocked(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	fx := setupReparentFixture(t, db, "RP-BLOCK")

	blockingOrder := createActiveOrderRefSource(t, db, "rp-block-1", "line-1", fx.SrcGrp.Name)

	rec := postJSON(t, h.apiReparentNode, "/api/node-group/reparent-node",
		map[string]any{
			"node_id":   fx.DirectChild.ID,
			"parent_id": fx.DstGrpID,
			"force":     false,
		})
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

	// Zero writes: child parent unchanged, order still pending.
	child, err := db.GetNode(fx.DirectChild.ID)
	if err != nil {
		t.Fatalf("get direct child: %v", err)
	}
	if child.ParentID == nil || *child.ParentID != fx.SrcGrp.ID {
		t.Errorf("child parent after 409: got %v, want unchanged %d", child.ParentID, fx.SrcGrp.ID)
	}
	order := testdb.RequireOrder(t, db, blockingOrder.EdgeUUID)
	if order.Status != "pending" {
		t.Errorf("order status after 409: got %q, want pending", order.Status)
	}
}

// TestApiReparentNode_ForceFailsBlockedOrdersEmitsEvents pins the force-mode
// contract: each blocked order is moved to "failed" (FailOrderAtomic) AND an
// EventOrderFailed is emitted with EdgeUUID/StationID populated — the fields
// the engine's notification gate requires to route the failure to Edge. The
// reparent then succeeds.
func TestApiReparentNode_ForceFailsBlockedOrdersEmitsEvents(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	fx := setupReparentFixture(t, db, "RP-FORCE")

	ord1 := createActiveOrderRefSource(t, db, "rp-force-1", "line-a", fx.SrcGrp.Name)
	ord2 := createActiveOrderRefSource(t, db, "rp-force-2", "line-b", fx.SrcGrp.Name)

	failedSnap := captureOrderFailed(t, h.engine.EventBus())

	rec := postJSON(t, h.apiReparentNode, "/api/node-group/reparent-node",
		map[string]any{
			"node_id":   fx.DirectChild.ID,
			"parent_id": fx.DstGrpID,
			"force":     true,
		})
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	// Orders moved to "failed".
	if got := testdb.RequireOrder(t, db, ord1.EdgeUUID); got.Status != "failed" {
		t.Errorf("order1 status: got %q, want failed", got.Status)
	}
	if got := testdb.RequireOrder(t, db, ord2.EdgeUUID); got.Status != "failed" {
		t.Errorf("order2 status: got %q, want failed", got.Status)
	}

	// Child moved to new parent.
	child, err := db.GetNode(fx.DirectChild.ID)
	if err != nil {
		t.Fatalf("get direct child: %v", err)
	}
	if child.ParentID == nil || *child.ParentID != fx.DstGrpID {
		t.Errorf("child parent: got %v, want %d", child.ParentID, fx.DstGrpID)
	}

	// EventOrderFailed emitted per blocked order, with EdgeUUID/StationID
	// populated. Missing fields here silently skip the Edge notification —
	// this is the TC-38/TC-39-adjacent hardening contract the refactor must
	// preserve.
	//
	// ONE ANNOUNCEMENT PER ENDING, by the door that ended the order. The
	// force-fail announces only an order its own write ended: one another door
	// ended first (the scanner, woken by the first order's failure, can end
	// the fixture's payload-less second order as structural) was announced by
	// that door, and announcing it again told the station a second failure.
	//
	// THE COUNT WAITS FOR THAT DOOR. The scanner announces inside its pass,
	// after its write, so the handler can find the order already failed, skip
	// it and answer before the announcement is out. A pass of the test's own
	// waits on the scanner's lock behind that pass, so every ending has been
	// announced when the count is read.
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
		if e.ErrorCode != "group_restructured" {
			continue // another door ended it first, and announced it
		}
		if e.EdgeUUID != o.EdgeUUID {
			t.Errorf("order %d: EdgeUUID = %q, want %q", o.ID, e.EdgeUUID, o.EdgeUUID)
		}
		if e.StationID != o.StationUID {
			t.Errorf("order %d: StationID = %q, want %q", o.ID, e.StationID, o.StationUID)
		}
	}
}

// TestApiReparentNode_HappyPathEmitsStructureChanged covers the non-blocked
// path: no orders reference the source group, reparent proceeds, and because
// the old parent is an NGRP the handler enqueues a protocol.SubjectNodeStructureChanged
// message via SendDataToEdge → EnqueueOutbox.
func TestApiReparentNode_HappyPathEmitsStructureChanged(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	fx := setupReparentFixture(t, db, "RP-HAPPY")

	rec := postJSON(t, h.apiReparentNode, "/api/node-group/reparent-node",
		map[string]any{
			"node_id":   fx.DirectChild.ID,
			"parent_id": fx.DstGrpID,
			"force":     false,
		})
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	child, err := db.GetNode(fx.DirectChild.ID)
	if err != nil {
		t.Fatalf("get direct child: %v", err)
	}
	if child.ParentID == nil || *child.ParentID != fx.DstGrpID {
		t.Errorf("child parent: got %v, want %d", child.ParentID, fx.DstGrpID)
	}

	requireOutboxSubject(t, db, protocol.SubjectNodeStructureChanged)
}

// --- apiDeleteNodeGroup -----------------------------------------------------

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

	// One EventOrderFailed(group_deleted) per blocked order with
	// EdgeUUID+StationID populated.
	//
	// ONE ANNOUNCEMENT PER ENDING, by the door that ended the order. The
	// force-fail announces only an order its own write ended: one another door
	// ended first (the scanner, woken by the first order's failure, can end
	// the fixture's payload-less second order as structural) was announced by
	// that door, and announcing it again told the station a second failure.
	//
	// THE COUNT WAITS FOR THAT DOOR. The scanner announces inside its pass,
	// after its write, so the handler can find the order already failed, skip
	// it and answer before the announcement is out. A pass of the test's own
	// waits on the scanner's lock behind that pass, so every ending has been
	// announced when the count is read.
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

// TestDeleteNodeGroup_AGroupAClaimOrALoaderNamesIsKept (brief M eighth answers,
// orphans; census F-24): neither group delete door deletes a group that a
// station's claim or a live loader's leg names, and each names who to change
// first: the Nodes page's delete (/nodes/delete, handleNodeDelete) and the
// group API's (/api/nodegroup/delete), force or not. They used to check only
// the active orders naming the group as a source (the API's force failed
// those and deleted), so the claim or the loader was left naming a node that
// is gone. The names read is store.DB.ReferencesToNodeName, the rename
// warning's: a claim's position, paired position, inbound source, outbound,
// containment or partial destination, and a live loader's inbound or
// outbound. An archived loader's leg names nothing anyone runs; a group only
// it names still deletes, through both doors. The groups are empty, as SPR's
// SNF2 Loader is: the page's door deletes only a group with no children.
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

// TestDeleteNodeGroup_ChildrenAndHistoryAreAnsweredNotA500 (census F-80 and
// the deploy rig's wider class, 2026-11-29): the Nodes page's delete of a
// group with a child gives the child back to the grid and drops the group, as
// the group door does, where it answered a raw 500 on the parent key. A group
// the bin ledger names (cms_transactions, as SPR's SNF2 Loader and AMR
// Supermarket are) is refused at both doors with 409 saying why, and nothing
// is written: the group stands with its child. A slot the ledger names is
// refused the same way at the Nodes page.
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
