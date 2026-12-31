package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
)

// side_cycle_pins_test.go: pins for the loader and unloader side cycle. The
// Core-owned-loader cases use the shape every loader has after the first
// node-list sync: a Core loader in the cache and no stored style_node_claim,
// so the operator doors run on domain.Loader.SynthClaim (loadActiveNode) and
// the completion chain resolves the claim through claimAtNode.

// ── fixture: a Core stand-in with one mutable window per node ──────────────

// scWindow is what the fake Core reports at one node.
type scWindow struct {
	occupied bool
	payload  string
	uop      int // what node-bins reports as UOPRemaining
	capacity int // the part's capacity; 0 is unknown, so never a partial
}

// scCore serves node-bins, bin-load and bin-clear from a per-node map the test
// mutates as the physical world changes (empty arrives, bin leaves).
type scCore struct {
	mu       sync.Mutex
	windows  map[string]*scWindow
	srv      *httptest.Server
	binReads int
	// loadBinIDs is the bin_id of every bin-load request, in order.
	loadBinIDs []int64
	// loads is every bin-load request, in order.
	loads []BinLoadRequest
	// clears counts the bin-clear requests Core accepted; clearAsks and pushes
	// are the bin-clear and bin-push requests as they came.
	clears    int
	clearAsks []protocol.BinClearRequest
	pushes    []protocol.BinPushRequest
	// refuseLoad, when set, is the refusal Core answers every bin-load with
	// (409, {"error": refuseLoad}), as its carrier rule answers a LOAD onto a
	// carrier the part may not ride.
	refuseLoad string
	// trips is the live trip out of each window, by node: the order this Core
	// made for the bin on it and projected to eng (tripLocked).
	trips map[string]string
	made  int
	// eng, once bound (bind), is the Edge this Core pushes its bins table to
	// after every change to a window, as Core's bins push does: the sites that
	// decide from the table read what node-bins would have answered. t is the
	// test that bound it.
	eng *Engine
	t   *testing.T
}

// bind makes c push its bins table to eng now and after every change.
func (c *scCore) bind(t *testing.T, eng *Engine) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.eng, c.t = eng, t
	testutil.MustNoErr(t, c.pushLocked(), "scCore: push the bins table")
}

// oracleNodesLocked is the windows as Core's node list answers them (GET
// /api/nodes), id by name order.
func (c *scCore) oracleNodesLocked() []map[string]any {
	names := make([]string, 0, len(c.windows))
	for n := range c.windows {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]map[string]any, len(names))
	for i, n := range names {
		out[i] = map[string]any{"id": i + 1, "name": n}
	}
	return out
}

// pushLocked holds the windows as eng's bins table, each as node-bins answers
// it (bin 77, epoch 5); nothing before bind.
func (c *scCore) pushLocked() error {
	if c.eng == nil {
		return nil
	}
	rows := map[string]protocol.NodeBinInfo{}
	for n, win := range c.windows {
		rows[n] = protocol.NodeBinInfo{NodeName: n, Occupied: win.occupied, PayloadCode: win.payload, BinID: 77,
			UOPRemaining: win.uop, UOPCapacity: win.capacity, DeltaEpoch: 5}
	}
	return pushBins(c.eng, binsRowsOf(rows)...)
}

// nodeBinReads is how many node-bins requests Core has served so far.
func (c *scCore) nodeBinReads() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.binReads
}

func newSCCore(t *testing.T) *scCore {
	t.Helper()
	c := &scCore{windows: map[string]*scWindow{}, trips: map[string]string{}}
	c.srv = httptest.NewServer(http.HandlerFunc(c.serve))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *scCore) set(node string, occupied bool, payload string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.windows[node] = &scWindow{occupied: occupied, payload: payload}
	delete(c.trips, node)
	_ = c.pushLocked()
}

// setCount is set with the carrier's count as well.
func (c *scCore) setCount(node string, occupied bool, payload string, uop int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.windows[node] = &scWindow{occupied: occupied, payload: payload, uop: uop}
	_ = c.pushLocked()
}

// setPartial stands a carrier of payload holding uop of capacity at node.
func (c *scCore) setPartial(node, payload string, uop, capacity int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.windows[node] = &scWindow{occupied: true, payload: payload, uop: uop, capacity: capacity}
	_ = c.pushLocked()
}

// clearCount is how many bin-clear requests Core has accepted so far.
func (c *scCore) clearCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.clears
}

func (c *scCore) serve(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch r.URL.Path {
	case "/api/telemetry/node-bins":
		c.binReads++
		var out []protocol.NodeBinInfo
		for n := range strings.SplitSeq(r.URL.Query().Get("nodes"), ",") {
			win := c.windows[n]
			if win == nil {
				out = append(out, protocol.NodeBinInfo{NodeName: n})
				continue
			}
			out = append(out, protocol.NodeBinInfo{NodeName: n, Occupied: win.occupied, PayloadCode: win.payload, BinID: 77, UOPRemaining: win.uop, DeltaEpoch: 5})
		}
		_ = json.NewEncoder(w).Encode(out)
	case "/api/nodes":
		// The sim operator's oracle (sim_core_oracle.go): the windows as Core's
		// nodes, each its own id in name order.
		_ = json.NewEncoder(w).Encode(c.oracleNodesLocked())
	case "/api/bins/by-node":
		// And the carrier at one, as Core's bin read answers it.
		out := []map[string]any{}
		for _, n := range c.oracleNodesLocked() {
			if fmt.Sprint(n["id"]) == r.URL.Query().Get("id") {
				if win := c.windows[n["name"].(string)]; win != nil && win.occupied {
					out = append(out, map[string]any{"id": 77, "payload_code": win.payload, "uop_remaining": win.uop})
				}
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case "/api/telemetry/bin-load":
		var req BinLoadRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		c.loadBinIDs = append(c.loadBinIDs, req.BinID)
		c.loads = append(c.loads, req)
		if c.refuseLoad != "" {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": c.refuseLoad})
			return
		}
		if win := c.windows[req.NodeName]; win != nil {
			win.payload = req.PayloadCode
			win.uop = 40
		}
		_ = c.pushLocked()
		sent, none := c.tripLocked(req.NodeName, true)
		_ = json.NewEncoder(w).Encode(BinLoadResponse{
			Status: "ok", BinID: 77, PayloadCode: req.PayloadCode, UOPRemaining: 40, DeltaEpoch: 3,
			SentOrder: sent, NoTrip: none,
		})
	case "/api/telemetry/bin-clear":
		var req protocol.BinClearRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		c.clearAsks = append(c.clearAsks, req)
		win := c.windows[req.NodeName]
		if win == nil || !win.occupied {
			// Core refuses to clear a node that holds no bin.
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "no bin at node"})
			return
		}
		cleared := win.payload
		win.payload = ""
		win.uop = 0
		c.clears++
		_ = c.pushLocked()
		sent, none := c.tripLocked(req.NodeName, true)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "bin_id": 77, "delta_epoch": 4, "cleared_payload_code": cleared,
			"sent_order": sent, "no_trip": none})
	case "/api/telemetry/bin-push":
		var req protocol.BinPushRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		c.pushes = append(c.pushes, req)
		sent, none := c.tripLocked(req.NodeName, false)
		_ = json.NewEncoder(w).Encode(protocol.BinPushResponse{Status: "ok", SentOrder: sent, NoTrip: none})
	default:
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}
}

// tripLocked is the trip out Core answers a tap at node with, as dispatch's
// TapWindow does by the same rule (protocol.LoaderWindow.TripOut) over the
// station's copy of the loader: a tap that changed the bin replaces the trip, a
// PUSH keeps it. A trip is projected to eng, which hears of it before the
// answer. With no eng bound it names one eng has not heard of.
func (c *scCore) tripLocked(node string, replaces bool) (string, protocol.NoTrip) {
	c.made++
	uuid := fmt.Sprintf("core-out-%s-%d", node, c.made)
	win := c.windows[node]
	if c.eng == nil || win == nil {
		return uuid, ""
	}
	l, err := c.eng.loaders().LoaderForNode(domain.NodeID(node))
	if err != nil {
		return "", protocol.NoTripNoLoader
	}
	to, none := l.Window(domain.NodeID(node)).TripOut(protocol.WindowCart{Loaded: win.payload != ""})
	trip := func(uuid string, status protocol.Status) {
		if _, err := c.eng.ApplyOrderProjection(protocol.OrderProjection{OrderUUID: uuid, OrderType: protocol.OrderTypeMove,
			Status: string(status), Quantity: 1, SourceNode: node, DeliveryNode: to, PayloadCode: win.payload}); err != nil {
			c.t.Errorf("scCore: project the trip %s out of %s as %s: %v", uuid, node, status, err)
		}
	}
	if was := c.trips[node]; was != "" {
		if !replaces {
			return was, ""
		}
		trip(was, protocol.StatusSkipped)
		delete(c.trips, node)
	}
	if none != "" {
		return "", none
	}
	trip(uuid, protocol.StatusQueued)
	c.trips[node] = uuid
	return uuid, ""
}

// sendOut is the trip out of node with no tap at the station behind it, as
// Core's own page or another station has Core make it.
func (c *scCore) sendOut(node string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tripLocked(node, false)
}

// clearsAsked is every bin-clear request Core has been sent, in order.
func (c *scCore) clearsAsked() []protocol.BinClearRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.clearAsks)
}

// scLog records logFn lines so a pin can read the loader_budget decision record.
type scLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *scLog) fn(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *scLog) matching(sub string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, s := range l.lines {
		if strings.Contains(s, sub) {
			out = append(out, s)
		}
	}
	return out
}

// scLoaderEngine stands up a Core-owned OPERATOR-staged produce loader with one
// window and no stored claim, wired to the live completion chain.
func scLoaderEngine(t *testing.T, window string) (*Engine, *store.DB, *scCore, *scLog, int64) {
	t.Helper()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	answerLoaderAsks(t, eng)
	eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
	eng.wireEventHandlers()
	core := newSCCore(t)
	bridgeCore(t, eng, core.srv.URL)
	core.bind(t, eng)
	logs := &scLog{}
	eng.logFn = logs.fn

	procID, err := db.CreateProcess(window+"-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: procID, CoreNodeName: window, Code: "W1", Name: window, Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	_, err = db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")
	seedCoreLoader(t, eng, sharedLoaderInfo(window, "produce", "operator", "PART-SC", 0, 0))

	if _, _, claim, err := eng.loadActiveNode(nodeID); err != nil || claim == nil || claim.ID != 0 {
		t.Fatalf("fixture: want a synthesized claim (ID 0) at %s, got %+v", window, claim)
	}
	return eng, db, core, logs, nodeID
}

// scDeliver drives an order to delivered through the Edge's own delivery
// handler, from dispatched (the status the echo or the test stamped).
func scDeliver(t *testing.T, eng *Engine, db *store.DB, o *storeorders.Order) {
	t.Helper()
	testutil.MustNoErr(t, db.UpdateOrderStatus(o.ID, string(protocol.StatusDispatched)), "stamp dispatched")
	bin := int64(77)
	testutil.MustNoErr(t, eng.orderMgr.HandleDeliveredNotice(&protocol.OrderDelivered{OrderUUID: o.UUID, BinID: &bin, DeliveryNode: o.DeliveryNode}),
		"deliver order "+o.UUID)
}

// scMovesFrom returns the non-terminal move orders leaving coreNode.
func scMovesFrom(t *testing.T, db *store.DB, coreNode string) []storeorders.Order {
	t.Helper()
	all, err := db.ListOrders()
	testutil.MustNoErr(t, err, "list orders")
	var out []storeorders.Order
	for _, o := range all {
		if o.OrderType == orders.TypeMove && o.SourceNode == coreNode && !o.Status.IsTerminal() {
			out = append(out, o)
		}
	}
	return out
}

// scActiveEmptiesTo counts the non-terminal retrieve_empty orders delivering to
// coreNode, whichever spelling of the type the row carries.
func scActiveEmptiesTo(t *testing.T, db *store.DB, coreNode string) int {
	t.Helper()
	all, err := db.ListActiveOrdersByDeliveryNodeSet([]string{coreNode})
	testutil.MustNoErr(t, err, "list active by delivery node")
	n := 0
	for _, o := range all {
		if o.RetrieveEmpty {
			n++
		}
	}
	return n
}

// scEcho applies the projection Core sends back for an Edge-authored L1:
// ProjectionFor spells a promoted empty-in `retrieve_empty` (Core's
// lifecycle_service promotes retrieve+flag), and UpsertProjection overwrites the
// stored order_type with it.
func scEcho(t *testing.T, eng *Engine, o *storeorders.Order) {
	t.Helper()
	_, err := eng.ApplyOrderProjection(protocol.OrderProjection{
		OrderUUID:     o.UUID,
		OrderType:     protocol.OrderTypeRetrieveEmpty,
		Status:        string(protocol.StatusDispatched),
		Quantity:      1,
		SourceNode:    o.SourceNode,
		DeliveryNode:  o.DeliveryNode,
		RetrieveEmpty: true,
	})
	testutil.MustNoErr(t, err, "apply echo")
}

// scLand drives a move through delivery and its confirm, which runs the
// completion chain: a station's auto-confirming move confirms on the delivery,
// and Core confirms a trip of its own and says so.
func scLand(t *testing.T, eng *Engine, db *store.DB, move storeorders.Order) {
	t.Helper()
	scDeliver(t, eng, db, &move)
	if move.AuthoredBy == "core" {
		testutil.MustNoErr(t, eng.orderMgr.HandleCoreStatusPush(move.UUID, protocol.StatusConfirmed, ""), "Core's confirm")
	}
	after, err := db.GetOrder(move.ID)
	testutil.MustNoErr(t, err, "reload move")
	if after.Status != orders.StatusConfirmed {
		t.Fatalf("fixture: move %d status %q after delivery, want confirmed (auto-confirm)", move.ID, after.Status)
	}
}

var scManifest = []protocol.IngestManifestItem{{PartNumber: "PN-SC", Quantity: 40, Description: "synthetic"}}

// ── D3a: LOAD after the echo ─────────────────────────────────────────────

// TestPinD3a_LoadAfterEcho_ConfirmsTheL1AndFilesOneL2: the Edge creates the
// L1, Core's projection echoes it back as retrieve_empty, it is delivered, and
// the operator LOADs at a Core-owned window. LOAD confirms the L1; the
// completion chain files one L2 carrying the part LOAD held (from the runtime
// row, no Core re-read); when the L2 lands the runtime pointer clears and the
// loader is re-pushed an empty.
//
// Scar: the lookup filtered order_type='retrieve', so the echoed L1 was
// invisible: LOAD took the fallback, the L1 stayed delivered for good, and the
// next push computed to_fire=0, counting the stranded L1 in flight.
func TestPinD3a_LoadAfterEcho_ConfirmsTheL1AndFilesOneL2(t *testing.T) {
	t.Parallel()
	const window = "SC-D3A-W1"
	eng, db, core, logs, nodeID := scLoaderEngine(t, window)
	core.set(window, false, "")

	l1, err := eng.RequestEmptyBin(nodeID, "", nil)
	testutil.MustNoErr(t, err, "RequestEmptyBin")
	if l1.OrderType != orders.TypeRetrieve || !l1.RetrieveEmpty {
		t.Fatalf("fixture: Edge L1 = %s retrieve_empty=%v, want retrieve + flag", l1.OrderType, l1.RetrieveEmpty)
	}
	scEcho(t, eng, l1)
	echoed, err := db.GetOrder(l1.ID)
	testutil.MustNoErr(t, err, "reload L1")
	if echoed.OrderType != protocol.OrderTypeRetrieveEmpty {
		t.Fatalf("fixture: echo did not rewrite the type (got %q) — the pin would test a path the plants never run", echoed.OrderType)
	}

	core.set(window, true, "") // the empty lands
	scDeliver(t, eng, db, l1)
	readsBefore := core.nodeBinReads()
	testutil.MustNoErr(t, eng.LoadBin(nodeID, drawn(eng, nodeID), "", nil, scManifest), "LoadBin")
	if n := core.nodeBinReads() - readsBefore; n != 0 {
		t.Errorf("node-bins reads during LOAD = %d, want 0 (the occupancy check reads the bins table) — the L2's part "+
			"comes from LOAD's hand, not a second read", n)
	}

	after, err := db.GetOrder(l1.ID)
	testutil.MustNoErr(t, err, "reload L1 after LOAD")
	if after.Status != orders.StatusConfirmed {
		t.Fatalf("L1 status after LOAD = %q, want confirmed (the echoed type is found)", after.Status)
	}
	moves := scMovesFrom(t, db, window)
	if len(moves) != 1 {
		t.Fatalf("L2s leaving %s = %d, want exactly 1 (LOAD files it after confirming the L1)", window, len(moves))
	}
	if moves[0].DeliveryNode != "FG-MARKET" || moves[0].PayloadCode != "PART-SC" {
		t.Errorf("L2 = to %q payload %q, want FG-MARKET / PART-SC (the part LOAD held)",
			moves[0].DeliveryNode, moves[0].PayloadCode)
	}

	core.set(window, false, "") // the bin leaves
	scLand(t, eng, db, moves[0])
	awaitAsks(t, eng)
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read runtime")
	if rt.ActiveOrderID != nil {
		t.Errorf("runtime active order after the L2 landed = %d, want cleared (applyManualSwap)", *rt.ActiveOrderID)
	}
	active, err := db.ListActiveOrdersByDeliveryNodeSet([]string{window})
	testutil.MustNoErr(t, err, "list active")
	fresh := 0
	for _, o := range active {
		if o.RetrieveEmpty && o.ID != l1.ID {
			fresh++
		}
	}
	if fresh != 1 {
		t.Errorf("new empties staged by the L2 landing = %d, want 1 (the produce re-push)", fresh)
	}
	decisions := logs.matching("loader_push: loader=loader:" + window)
	if len(decisions) == 0 || !strings.Contains(decisions[len(decisions)-1], "created=1") {
		t.Errorf("landing push decisions = %q, want the last to fire 1 — nothing stranded holds the window", decisions)
	}
}

// ── D3b: the confirmed branch at a Core-owned loader ─────────────────────

// TestPinD3b_ConfirmedL1AtACoreOwnedLoader_FilesOneL2: LOAD's confirmed branch
// at a loader with no stored claim. The completion ctx resolves the claim
// through claimAtNode (stored, else SynthClaim), and LOAD files exactly one L2
// with the loaded part; read from stored claims alone, IsLoaderNode() on nil
// is false and no L2 is filed.
func TestPinD3b_ConfirmedL1AtACoreOwnedLoader_FilesOneL2(t *testing.T) {
	t.Parallel()
	const window = "SC-D3B-W1"
	eng, db, core, _, nodeID := scLoaderEngine(t, window)
	core.set(window, false, "")

	l1, err := eng.RequestEmptyBin(nodeID, "", nil)
	testutil.MustNoErr(t, err, "RequestEmptyBin")
	core.set(window, true, "")
	scDeliver(t, eng, db, l1)
	testutil.MustNoErr(t, eng.LoadBin(nodeID, drawn(eng, nodeID), "", nil, scManifest), "LoadBin")

	after, err := db.GetOrder(l1.ID)
	testutil.MustNoErr(t, err, "reload L1")
	if after.Status != orders.StatusConfirmed {
		t.Fatalf("L1 status = %q, want confirmed", after.Status)
	}
	moves := scMovesFrom(t, db, window)
	if len(moves) != 1 || moves[0].PayloadCode != "PART-SC" {
		t.Errorf("L2s leaving %s = %+v, want exactly one carrying PART-SC", window, moves)
	}
}

// ── an L2 landing ────────────────────────────────────────────────────────

// TestPinCoreOwnedLoader_L2LandingClearsAndRePushes: an L2 landing at a
// Core-owned loader runs applyManualSwap: the runtime order pointer is cleared
// and the loader is re-pushed one empty. The control push afterwards finds
// that empty in flight and fires nothing.
func TestPinCoreOwnedLoader_L2LandingClearsAndRePushes(t *testing.T) {
	t.Parallel()
	const window = "SC-L2-W1"
	eng, db, core, _, nodeID := scLoaderEngine(t, window)
	core.set(window, true, "") // an empty placed by hand — no L1 behind it

	testutil.MustNoErr(t, eng.LoadBin(nodeID, drawn(eng, nodeID), "", nil, scManifest), "LoadBin")
	moves := scMovesFrom(t, db, window)
	if len(moves) != 1 {
		t.Fatalf("moves leaving %s = %d, want 1 (LOAD's L2)", window, len(moves))
	}
	rt, err := db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read runtime")
	if rt.ActiveOrderID == nil || *rt.ActiveOrderID != moves[0].ID {
		t.Fatalf("fixture: runtime active order = %v, want the L2 %d", rt.ActiveOrderID, moves[0].ID)
	}

	core.set(window, false, "") // the bin leaves
	scLand(t, eng, db, moves[0])
	awaitAsks(t, eng)

	rt, err = db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read runtime after landing")
	if rt.ActiveOrderID != nil {
		t.Errorf("runtime active order after the L2 landed = %d, want cleared", *rt.ActiveOrderID)
	}
	if n := scActiveEmptiesTo(t, db, window); n != 1 {
		t.Errorf("empties staged by the landing = %d, want 1 (the produce re-push)", n)
	}

	eng.SweepPushLoaders()
	awaitAsks(t, eng)
	if n := scActiveEmptiesTo(t, db, window); n != 1 {
		t.Errorf("control: a push sweep after the re-push left %d empties, want still 1", n)
	}
}

// TestLanding_RePushesOnlyItsOwnLoader: an L2 landing re-pushes the loader
// that owns the node and no other (rePushOwnLoader), at a cost of one empties
// ask to Core.
func TestLanding_RePushesOnlyItsOwnLoader(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	asks := answerLoaderAsks(t, eng)
	eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
	eng.wireEventHandlers()
	core := newSCCore(t)
	bridgeCore(t, eng, core.srv.URL)
	core.bind(t, eng)

	prefix := "RP"
	own := prefix + "-MSWAP-NODE"
	other := prefix + "-OTHER"
	seedCoreLoader(t, eng,
		sharedLoaderInfo(own, "produce", "operator", "PART-RP", 0, 0),
		sharedLoaderInfo(other, "produce", "operator", "PART-RP", 0, 0))
	procID, err := db.CreateProcess(prefix+"-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	nodeID, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: procID, CoreNodeName: own, Code: "RP", Name: own, Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create node")
	_, err = db.EnsureProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "ensure runtime")
	// The other loader's window: a process node here, free, nothing in
	// flight — a push that walked every loader would stage an empty there.
	otherProc, err := db.CreateProcess(prefix+"-OTHER-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create other process")
	_, err = db.CreateProcessNode(processes.NodeInput{
		ProcessID: otherProc, CoreNodeName: other, Code: "RO", Name: other, Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(t, err, "create other node")
	if _, _, claim, err := eng.loadActiveNode(nodeID); err != nil || claim == nil || claim.ID != 0 {
		t.Fatalf("fixture: claim at %s = %+v, want the loader's", own, claim)
	}
	core.set(own, true, "")
	core.set(other, false, "")

	testutil.MustNoErr(t, eng.LoadBin(nodeID, drawn(eng, nodeID), "PART-RP", nil, scManifest), "LoadBin")
	moves := scMovesFrom(t, db, own)
	if len(moves) != 1 {
		t.Fatalf("L2s leaving %s = %d, want 1", own, len(moves))
	}
	core.set(own, false, "")
	asksBefore := asks.asks.Load()
	scLand(t, eng, db, moves[0])
	awaitAsks(t, eng)

	if n := scActiveEmptiesTo(t, db, own); n != 1 {
		t.Errorf("empties staged at the landing loader = %d, want 1 (its own landing re-pushes it)", n)
	}
	if n := scActiveEmptiesTo(t, db, other); n != 0 {
		t.Errorf("empties staged at the OTHER loader = %d, want 0 (a landing frees only its own window)", n)
	}
	if n := asks.asks.Load() - asksBefore; n != 1 {
		t.Errorf("empties asks on the landing = %d, want 1", n)
	}
}

// ── A3.2: the confirm-delivered pair ─────────────────────────────────────

// scDeliveredRetrieve seeds a delivered retrieve at deliveryNode, tracked at
// processNodeID, with the given stored type spelling.
func scDeliveredRetrieve(t *testing.T, db *store.DB, uuid string, typ protocol.OrderType, processNodeID int64, retrieveEmpty bool, deliveryNode string) int64 {
	t.Helper()
	id, err := db.CreateOrder(uuid, typ, &processNodeID, retrieveEmpty, 1, deliveryNode, "", "", protocol.Height{}, false, "", "", "")
	testutil.MustNoErr(t, err, "create "+uuid)
	testutil.MustNoErr(t, db.UpdateOrderStatus(id, string(orders.StatusDelivered)), "deliver "+uuid)
	return id
}

// TestPinConfirmL1_OldestDeliveredAtTheCoreNode: the loader
// side of the pair confirms the OLDEST delivered empty-in at the core node, finds
// it through a sibling process_node row, and skips a delivered U1 at the same
// node. The receipt says 0: the count is the LOAD's, which Core has not answered.
//
// Scar: the lookup was scoped to the process node the operator tapped at. On a
// loader shared across cells the order was tracked against another row, the tap
// fell through, and the order stayed at delivered while its bin shipped. One
// core node is one slot, so the lookup is by core node.
func TestPinConfirmL1_OldestDeliveredAtTheCoreNode(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	nodeID, _ := seedManualSwapClaim(t, db, "CL1-PAIR", "produce", "PART-CL", "FG-MARKET")
	sibling, _ := seedManualSwapClaim(t, db, "CL1-SIB", "produce", "PART-CL", "FG-MARKET")
	const core = "CL1-PAIR-MSWAP-NODE"

	u1 := scDeliveredRetrieve(t, db, "cl1-u1", orders.TypeRetrieve, nodeID, false, core)
	oldest := scDeliveredRetrieve(t, db, "cl1-old", orders.TypeRetrieve, sibling, true, core)
	newer := scDeliveredRetrieve(t, db, "cl1-new", orders.TypeRetrieve, nodeID, true, core)

	eng := testEngine(t, db)
	got, ok := eng.confirmDeliveredAt(core, true)
	if !ok || got != oldest {
		t.Fatalf("confirmDeliveredAt(L1) = (%d, %v), want (%d, true): the oldest delivered empty-in "+
			"at the core node, even though a sibling process_node tracks it", got, ok, oldest)
	}
	o, err := db.GetOrder(oldest)
	testutil.MustNoErr(t, err, "get order")
	if o.Status != orders.StatusConfirmed || o.FinalCount == nil || *o.FinalCount != 0 {
		t.Errorf("confirmed L1 = status %q final %v, want confirmed with 0", o.Status, o.FinalCount)
	}
	for _, id := range []int64{u1, newer} {
		if o, err := db.GetOrder(id); err != nil {
			t.Fatalf("get order %d: %v", id, err)
		} else if o.Status != orders.StatusDelivered {
			t.Errorf("order %d status = %q, want delivered (one confirm per tap, never the U1)", id, o.Status)
		}
	}
}

// TestPinConfirmL1_FindsTheEchoedTypeSpelling is D3a at the store query: a
// delivered empty-in whose stored type is `retrieve_empty` (what the echo writes)
// is found and confirmed. Before D3a the lookup filtered order_type='retrieve'
// and missed it.
func TestPinConfirmL1_FindsTheEchoedTypeSpelling(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	nodeID, _ := seedManualSwapClaim(t, db, "CL1-ECHO", "produce", "PART-CE", "FG-MARKET")
	const core = "CL1-ECHO-MSWAP-NODE"
	id := scDeliveredRetrieve(t, db, "cl1-echo", protocol.OrderTypeRetrieveEmpty, nodeID, true, core)

	eng := testEngine(t, db)
	if got, ok := eng.confirmDeliveredAt(core, true); !ok || got != id {
		t.Errorf("confirmDeliveredAt(L1) = (%d, %v), want (%d, true) — the echo spelled the type "+
			"retrieve_empty and the flag says empty-in", got, ok, id)
	}
	if o, err := db.GetOrder(id); err != nil {
		t.Fatalf("get order %d: %v", id, err)
	} else if o.Status != orders.StatusConfirmed {
		t.Errorf("echoed L1 status = %q, want confirmed", o.Status)
	}
}

// TestPinConfirmU1_RecordsAZeroFinalCount: the unloader side of the pair records
// 0 — the carrier is empty once the operator has processed it.
func TestPinConfirmU1_RecordsAZeroFinalCount(t *testing.T) {
	t.Parallel()
	db := testEngineDB(t)
	nodeID, _ := seedManualSwapClaim(t, db, "CU1-ZERO", "consume", "PART-CZ", "EMPTY-TOTES")
	const core = "CU1-ZERO-MSWAP-NODE"
	id := scDeliveredRetrieve(t, db, "cu1-zero", orders.TypeRetrieve, nodeID, false, core)

	eng := testEngine(t, db)
	if got, ok := eng.confirmDeliveredAt(core, false); !ok || got != id {
		t.Fatalf("confirmDeliveredAt(U1) = (%d, %v), want (%d, true)", got, ok, id)
	}
	o, err := db.GetOrder(id)
	testutil.MustNoErr(t, err, "get order")
	if o.FinalCount == nil || *o.FinalCount != 0 {
		t.Errorf("U1 final count = %v, want 0", o.FinalCount)
	}
}
