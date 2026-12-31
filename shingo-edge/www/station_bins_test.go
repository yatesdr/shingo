package www

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"shingo/protocol"
	"shingo/protocol/debuglog"
	"shingo/protocol/testutil"
	"shingoedge/config"
	"shingoedge/corecopy"
	"shingoedge/domain"
	"shingoedge/engine"
	"shingoedge/internal/testdb"
	"shingoedge/store"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// station_bins_test.go — the station view's bins: the Edge's copy of the bins
// feed for the board's whole list (its tiles, its dedicated loaders' buffer
// spots, its consume loaders' outbound-group members), stamped onto the
// tiles' bin_state, a home's buffer_partial, a dedicated loader's buffer strip
// and the board's empties; and the asks a build makes of Core (none), counted
// in the outbox (asksSent).

// coreStub answers the Core calls the station tests make and counts
// every request it sees, by path.
type coreStub struct {
	mu   sync.Mutex
	hits map[string]int
	// rows are the node-bins rows by node name; an asked name with no row is
	// answered unoccupied, as Core answers a node it does not know.
	rows map[string]protocol.NodeBinInfo
	// cleared is every node a bin-clear named, in order. A clear answers with
	// the node's row's bin and clearEpoch as the carrier's new stamp.
	cleared []string
	// homeClear answers Core's clear-home door when set (404 when nil), and
	// homeClears is every request it saw.
	homeClear  func(protocol.ClearHomeRequest) (int, protocol.ClearHomeResponse)
	homeClears []protocol.ClearHomeRequest
}

// clearEpoch is the stamp the stub's bin-clear hands back.
const clearEpoch = int64(4)

func newCoreStub(t *testing.T, rows map[string]protocol.NodeBinInfo) (*coreStub, *httptest.Server) {
	t.Helper()
	s := &coreStub{hits: map[string]int{}, rows: rows}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		key := r.URL.Path
		if strings.HasSuffix(key, "/children") {
			key = "children"
		}
		s.hits[key]++
		s.mu.Unlock()
		switch {
		case r.URL.Path == "/api/telemetry/node-bins":
			var out []protocol.NodeBinInfo
			for n := range strings.SplitSeq(r.URL.Query().Get("nodes"), ",") {
				row, ok := s.rows[n]
				if !ok {
					row = protocol.NodeBinInfo{NodeName: n}
				}
				out = append(out, row)
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.URL.Path == "/api/telemetry/bin-clear":
			var req protocol.BinClearRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			s.mu.Lock()
			s.cleared = append(s.cleared, req.NodeName)
			row := s.rows[req.NodeName]
			s.mu.Unlock()
			_ = json.NewEncoder(w).Encode(protocol.BinClearResponse{Status: "ok", BinID: row.BinID,
				ClearedPayloadCode: row.PayloadCode, DeltaEpoch: clearEpoch})
		case r.URL.Path == "/api/telemetry/clear-home" && s.homeClear != nil:
			var req protocol.ClearHomeRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			s.mu.Lock()
			s.homeClears = append(s.homeClears, req)
			answer := s.homeClear
			s.mu.Unlock()
			status, body := answer(req)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(body)
		case r.URL.Path == "/api/containment":
			_ = json.NewEncoder(w).Encode(map[string]any{"containment": []any{}, "held_bins": []any{}})
		case key == "children":
			_ = json.NewEncoder(w).Encode([]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return s, srv
}

// take returns the hits since the last take and zeroes them.
func (s *coreStub) take() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.hits
	s.hits = map[string]int{}
	return out
}

// binsRig is a real engine over a counting store, its Core API pointed at a
// stub, and the router the Edge serves.
type binsRig struct {
	eng     *engine.Engine
	db      *store.DB
	counter *store.QueryCounter
	core    *coreStub
	router  *chi.Mux
	// stations by code.
	stations map[string]int64
}

// The plant: a dedicated loader (two homes on its station, two buffer spots
// that are not) and a consume shared-window loader (two windows on its
// station) whose outbound group EMPTY-GRP has three members.
var binsRigRows = map[string]protocol.NodeBinInfo{
	"SMN_H1": {NodeName: "SMN_H1", BinID: 1, BinLabel: "BIN-1", BinTypeCode: "KD-1", PayloadCode: "PART-A", UOPRemaining: 12, Occupied: true},
	"SMN_H2": {NodeName: "SMN_H2", BinID: 2, BinLabel: "BIN-2", BinTypeCode: "KD-1", Occupied: true},
	"SMN_F1": {NodeName: "SMN_F1", BinID: 3, BinLabel: "BIN-3", BinTypeCode: "KD-1", PayloadCode: "PART-A", UOPRemaining: 5, UOPCapacity: 10, Occupied: true},
	"ULN_1":  {NodeName: "ULN_1", BinID: 4, BinLabel: "CART-4", BinTypeCode: "TOTE-1", PayloadCode: "PART-C", UOPRemaining: 40, Occupied: true},
	"E1":     {NodeName: "E1", BinID: 5, BinLabel: "CART-5", BinTypeCode: "TOTE-1", Occupied: true},
	"E2":     {NodeName: "E2", BinID: 6, BinLabel: "CART-6", BinTypeCode: "TOTE-1", Occupied: true},
}

func newBinsRig(t *testing.T) *binsRig {
	t.Helper()
	db, counter := testdb.OpenCounting(t)
	core, srv := newCoreStub(t, binsRigRows)
	cfg := config.Defaults()
	eng := engine.New(engine.Config{AppConfig: cfg, DB: db, LogFunc: t.Logf})
	dbg, err := debuglog.New(64, nil)
	testutil.MustNoErr(t, err, "debuglog")
	_, router, stop := NewRouter(eng, dbg, nil)
	t.Cleanup(stop)
	mux, ok := router.(*chi.Mux)
	if !ok {
		t.Fatalf("NewRouter returned %T, not a *chi.Mux", router)
	}
	rig := &binsRig{eng: eng, db: db, counter: counter, core: core, router: mux, stations: map[string]int64{}}
	bridgeAsks(t, eng, srv.URL)
	rig.station(t, "LDR", "SMN_H1", "SMN_H2")
	rig.station(t, "UNL", "ULN_1", "ULN_2")
	eng.ApplyNodeList(binsRigNodeList())
	return rig
}

// binsRigNodeList is the rig's node list as Core sends it: the nodes, the
// dedicated loader loader:1 (homes SMN_H1 and SMN_H2, buffer spots SMN_F1 and
// SMN_F2) and the unloader loader:2.
func binsRigNodeList() *protocol.NodeListResponse {
	nodes := []protocol.NodeInfo{}
	for _, n := range []string{"SMN_H1", "SMN_H2", "SMN_F1", "SMN_F2", "ULN_1", "ULN_2",
		"EMPTY-GRP.E1", "EMPTY-GRP.E2", "EMPTY-GRP.E3"} {
		nodes = append(nodes, protocol.NodeInfo{Name: n})
	}
	return &protocol.NodeListResponse{
		Nodes: nodes,
		Loaders: []protocol.LoaderInfo{
			{
				Name: "Homes", LoaderKey: "loader:1", Role: "produce", Layout: "dedicated_positions",
				Replenishment: "operator", OutboundDest: "FG-MARKET", InboundSource: "EMPTY-SUPER",
				Positions: []protocol.LoaderPosition{
					{CoreNodeName: "SMN_H1", PayloadCode: "PART-A", HomeKind: protocol.LoaderHomeKindHome, Ordinal: 1},
					{CoreNodeName: "SMN_H2", PayloadCode: "PART-B", HomeKind: protocol.LoaderHomeKindHome, Ordinal: 2},
					{CoreNodeName: "SMN_F1", HomeKind: protocol.LoaderHomeKindBuffer, Ordinal: 3},
					{CoreNodeName: "SMN_F2", HomeKind: protocol.LoaderHomeKindBuffer, Ordinal: 4},
				},
			},
			{
				Name: "Unloader", LoaderKey: "loader:2", Role: "consume", Layout: "shared_window",
				Replenishment: "operator", OutboundDest: "EMPTY-GRP", InboundSource: "FG-MARKET",
				Positions: []protocol.LoaderPosition{{CoreNodeName: "ULN_1", Ordinal: 1}, {CoreNodeName: "ULN_2", Ordinal: 2}},
				Payloads:  []protocol.LoaderPayloadInfo{{PayloadCode: "PART-C"}},
			},
		},
	}
}

// holdStubBins applies, as the Edge's copy of the bins feed, what the stub's
// rows say for every name on the Edge's watch list (a name with no row is an
// empty node), as Core's snapshot answering the list would.
func (r *binsRig) holdStubBins(t *testing.T) {
	t.Helper()
	r.core.mu.Lock()
	snap := protocol.NodeBinsSnapshot{Groups: []protocol.NodeBinsGroup{}}
	for _, n := range r.eng.StationService().WatchedBinNodes() {
		b := r.core.rows[n]
		row := protocol.NodeBinsRow{Node: n, State: protocol.BinsStateEmpty, Occupied: b.Occupied, BinID: b.BinID,
			BinLabel: b.BinLabel, BinTypeCode: b.BinTypeCode, Bare: b.Bare, PayloadCode: b.PayloadCode,
			Manifest: b.Manifest, ManifestConfirmed: b.ManifestConfirmed, Stocked: b.UOPRemaining > 0,
			Partial: b.UOPRemaining > 0 && b.UOPRemaining < b.UOPCapacity, TotesOnCart: b.TotesOnCart,
			TotesPerLayer: b.TotesPerLayer, UOPCapacity: b.UOPCapacity}
		if b.Occupied {
			row.State = protocol.BinsStateOccupied
		}
		snap.Rows = append(snap.Rows, row)
	}
	r.core.mu.Unlock()
	d, err := protocol.NodeBinsDigest(snap)
	testutil.MustNoErr(t, err, "digest")
	snap.Digest = d
	testutil.MustNoErr(t, r.eng.ApplyNodeBinsSnapshot(snap), "apply the bins copy")
}

// station seeds a process with one station holding the named nodes.
func (r *binsRig) station(t *testing.T, code string, nodes ...string) {
	t.Helper()
	pid, err := r.db.CreateProcess(code+"-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	sid, err := r.db.CreateOperatorStation(stations.Input{ProcessID: pid, Code: code, Name: code, Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "create station")
	for i, n := range nodes {
		if _, err := r.db.CreateProcessNode(processes.NodeInput{
			ProcessID: pid, OperatorStationID: &sid, CoreNodeName: n, Code: n, Name: n, Sequence: i + 1, Enabled: true,
		}); err != nil {
			t.Fatalf("create node %s: %v", n, err)
		}
	}
	r.stations[code] = sid
}

// view GETs a station's view and returns its body decoded.
func (r *binsRig) view(t *testing.T, code string) map[string]any {
	t.Helper()
	resp := doRequest(t, r.router, "GET", "/api/operator-stations/"+itoa(r.stations[code])+"/view", nil, nil)
	assertStatus(t, resp, http.StatusOK)
	var out map[string]any
	decodeJSON(t, resp, &out)
	return out
}

// tileByNode is the view's tile at a core node.
func tileByNode(t *testing.T, view map[string]any, coreNode string) map[string]any {
	t.Helper()
	nodes, _ := view["nodes"].([]any)
	for _, n := range nodes {
		tile, _ := n.(map[string]any)
		if node, _ := tile["node"].(map[string]any); node != nil && node["core_node_name"] == coreNode {
			return tile
		}
	}
	t.Fatalf("no tile at %s", coreNode)
	return nil
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	testutil.MustNoErr(t, err, "marshal")
	return string(b)
}

// asksSent counts the asks this Edge has ever written to its outbox, of any
// kind: the one way it reaches Core. Rows stay after the send is acked, so a
// difference across a call is the asks that call made, answered or not.
func asksSent(t *testing.T, eng *engine.Engine) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, eng.DB().QueryRow(`SELECT COUNT(*) FROM outbox WHERE msg_type = ?`,
		protocol.SubjectEdgeAsk).Scan(&n), "count asks")
	return n
}

// TestStationView_NoCoreReadPerBuild: a station view build asks Core nothing,
// whatever Core speaks: its bins are the copy's and its containment the
// containment copy's. Counted as the asks the build writes, of any kind, with
// Core answering every kind, so an ask a build made could not be refused
// unseen; a Core that does not serve the bins feed gets no node-bins call
// either.
func TestStationView_NoCoreReadPerBuild(t *testing.T) {
	t.Parallel()
	rig := newBinsRig(t)
	for _, ack := range []*protocol.EdgeHeartbeatAck{{Asks: protocol.AskKinds()},
		{Feeds: map[string]string{}, Asks: protocol.AskKinds()}} {
		rig.eng.OnCoreAck(ack)
		for _, code := range []string{"LDR", "UNL"} {
			before := asksSent(t, rig.eng)
			rig.view(t, code)
			if got := asksSent(t, rig.eng) - before; got != 0 {
				t.Errorf("%s (feeds %v): asks per build = %d, want none", code, ack.Feeds != nil, got)
			}
		}
	}
	// The control: an act that does ask Core moves the count by one.
	before := asksSent(t, rig.eng)
	_, _ = rig.eng.HeldPartials("PART-A")
	if got := asksSent(t, rig.eng) - before; got != 1 {
		t.Errorf("a held-partials read counted %d asks, want 1: the count does not see an ask", got)
	}
}

// TestStationView_BinsStampedFromTheCopy: what the copy stamps. The
// home holding a stocked PART-A bin names the buffer spot holding a stocked
// PART-A partial; the dedicated loader's first home carries its buffer strip,
// in the plant's order, and no other tile does; the unloader's board carries
// its outbound group's empties.
func TestStationView_BinsStampedFromTheCopy(t *testing.T) {
	t.Parallel()
	rig := newBinsRig(t)
	rig.holdStubBins(t)

	ldr := rig.view(t, "LDR")
	h1, h2 := tileByNode(t, ldr, "SMN_H1"), tileByNode(t, ldr, "SMN_H2")
	if got := jsonOf(t, h1["buffer_partial"]); got != `{"node":"SMN_F1"}` {
		t.Errorf("SMN_H1 buffer_partial = %s, want the spot holding its part", got)
	}
	if _, ok := h2["buffer_partial"]; ok {
		t.Errorf("SMN_H2 (an empty home) carries buffer_partial %s", jsonOf(t, h2["buffer_partial"]))
	}
	if _, ok := h1["has_buffer_partial"]; ok {
		t.Error("the tile still carries has_buffer_partial")
	}
	wantStrip := `[{"node":"SMN_F1","state":"partial"},{"node":"SMN_F2","state":"open"}]`
	if got := jsonOf(t, h1["loader"].(map[string]any)["buffer"]); got != wantStrip {
		t.Errorf("SMN_H1 loader.buffer = %s, want %s", got, wantStrip)
	}
	if b, ok := h2["loader"].(map[string]any)["buffer"]; ok {
		t.Errorf("SMN_H2 carries the strip too: %s (once per loader, on its first home)", jsonOf(t, b))
	}
	if bs, _ := h1["bin_state"].(map[string]any); bs == nil || bs["payload_code"] != "PART-A" || bs["stocked"] != true {
		t.Errorf("SMN_H1 bin_state = %s", jsonOf(t, h1["bin_state"]))
	}
	if _, ok := ldr["empties"]; ok {
		t.Errorf("a loader board carries empties %s", jsonOf(t, ldr["empties"]))
	}

	unl := rig.view(t, "UNL")
	want := `{"group":"EMPTY-GRP","rows":[{"bin_type":"TOTE-1","have":2,"spots":1}]}`
	if got := jsonOf(t, unl["empties"]); got != want {
		t.Errorf("UNL empties = %s, want %s", got, want)
	}
	if bs, _ := tileByNode(t, unl, "ULN_1")["bin_state"].(map[string]any); bs == nil || bs["payload_code"] != "PART-C" {
		t.Errorf("ULN_1 bin_state = %v", bs)
	}
}

// TestStationView_ClearPartialsOffFromTheWire: Core's loader with
// "no_clear_partials": true on the node list reaches the board as the tile's
// loader.no_clear_partials, and its home holding a full beside a buffer
// partial of its part names none, so the board draws no clear. The node list
// without the key, as an older Core sends it, keeps the clear: the key is
// absent on the tile and the home names its spot.
func TestStationView_ClearPartialsOffFromTheWire(t *testing.T) {
	t.Parallel()
	rig := newBinsRig(t)
	rig.holdStubBins(t)
	h1 := tileByNode(t, rig.view(t, "LDR"), "SMN_H1")
	if v, ok := h1["loader"].(map[string]any)["no_clear_partials"]; ok {
		t.Errorf("an older Core's loader: the tile carries no_clear_partials %v, want it absent (the clear)", v)
	}
	if got := jsonOf(t, h1["buffer_partial"]); got != `{"node":"SMN_F1"}` {
		t.Errorf("an older Core's loader: SMN_H1 buffer_partial = %s, want the spot holding its part", got)
	}

	resp := binsRigNodeList()
	testutil.MustNoErr(t, json.Unmarshal([]byte(`{"no_clear_partials": true}`), &resp.Loaders[0]), "decode the key onto loader:1")
	rig.eng.ApplyNodeList(resp)
	h1 = tileByNode(t, rig.view(t, "LDR"), "SMN_H1")
	if v := h1["loader"].(map[string]any)["no_clear_partials"]; v != true {
		t.Errorf("Clear partials off: the tile's loader.no_clear_partials = %v, want true", v)
	}
	if bp, ok := h1["buffer_partial"]; ok {
		t.Errorf("Clear partials off: SMN_H1 still names a buffer partial %s", jsonOf(t, bp))
	}
}

// containmentRig adds a hold group HOLD-GRP with one child H1, a tile on the
// QA station, and a producing claim whose contained PART-S bins go there and
// are released to ULN-X. The bin at H1 holds PART-S.
func containmentRig(t *testing.T) *binsRig {
	t.Helper()
	rig := newBinsRig(t)
	rig.core.rows["H1"] = protocol.NodeBinInfo{NodeName: "H1", BinID: 20, BinLabel: "BIN-20", PayloadCode: "PART-S", UOPRemaining: 9, Occupied: true}
	rig.station(t, "QA", "H1")
	pid, err := rig.db.CreateProcess("PRESS-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	styleID, err := rig.db.CreateStyle("PRESS-RUN", "", pid)
	testutil.MustNoErr(t, err, "create style")
	if _, err := rig.db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "PLN-1", Role: "produce",
		SwapMode: "two_robot_press_index", PayloadCode: "PART-S", UOPCapacity: 20,
		PairedCoreNode: "PLN-1B", OutboundDestination: "ULN-X", ContainmentDestination: "HOLD-GRP",
		InboundSource: "SRC-GROUP",
	}); err != nil {
		t.Fatalf("upsert claim: %v", err)
	}
	// The bins copy: the containment stamp reads the tile's bin's part.
	rig.holdStubBins(t)
	return rig
}

// TestContainmentStamp_ReadsTheHeldCopyOnly: the station view and the
// Production page stamp the release target and the CONTAINED chip from the
// Edge's copy of the containment feed, a group destination's children
// included, and make no containment or children read. With nothing held there
// is no fallback read: the chip is not drawn and a tile under a group
// destination has no target. Against a Core with nil Feeds, which never
// sends a copy, there is no containment read either, and that Core's flags
// are not drawn. A read is counted as the asks a stamp writes, of any kind
// (asksSent), with Core answering every kind.
// serial: containmentRig writes binsRigRows, which every bins rig's Core stub reads
func TestContainmentStamp_ReadsTheHeldCopyOnly(t *testing.T) {
	rig := containmentRig(t)
	rig.eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Asks: protocol.AskKinds()})
	stamp := func() (string, bool, int) {
		before := asksSent(t, rig.eng)
		tile := tileByNode(t, rig.view(t, "QA"), "H1")
		target, _ := tile["containment_release_target"].(string)
		flagged, _ := tile["containment_flagged"].(bool)
		return target, flagged, asksSent(t, rig.eng) - before
	}

	// A Core with nil Feeds: no containment read, nothing drawn.
	target, flagged, asked := stamp()
	if target != "" || flagged {
		t.Errorf("a Core without feeds: target %q flagged %v, want neither", target, flagged)
	}
	if asked != 0 {
		t.Errorf("asks against a Core without feeds = %d, want none", asked)
	}

	// Feeds, nothing held: no read, no chip, no group target.
	rig.eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Asks: protocol.AskKinds()})
	target, flagged, asked = stamp()
	if target != "" || flagged {
		t.Errorf("nothing held: target %q flagged %v, want neither", target, flagged)
	}
	if asked != 0 {
		t.Errorf("asks with nothing held = %d, want none", asked)
	}

	// Feeds, the copy held: the group's child is matched and the flag drawn.
	testutil.MustNoErr(t, rig.eng.ApplyContainmentSnapshot(protocol.ContainmentSnapshot{Digest: "c1",
		Flags:    []protocol.PayloadContainmentRow{{PayloadCode: "PART-S", Active: true}},
		HeldBins: []protocol.HeldBinRow{},
		Destinations: []protocol.ContainmentDestination{{Node: "HOLD-GRP", Children: []string{"HOLD-GRP.H1"},
			Bins: []protocol.ContainmentBin{}}},
	}), "apply containment")
	target, flagged, asked = stamp()
	if target != "ULN-X" || !flagged {
		t.Errorf("copy held: target %q flagged %v, want ULN-X and flagged", target, flagged)
	}
	if asked != 0 {
		t.Errorf("asks with the copy held = %d, want none", asked)
	}

	// The Production page's enrichment reads the same copy.
	views := []domain.OperatorStationView{{Nodes: []domain.StationNodeView{
		{Node: domain.Node{CoreNodeName: "H1"}, BinState: &domain.NodeBinState{Occupied: true, PayloadCode: "PART-S"}},
	}}}
	before := asksSent(t, rig.eng)
	enrichViewContainmentTargets(rig.eng, views)
	if n := views[0].Nodes[0]; n.ContainmentReleaseTarget != "ULN-X" || !n.ContainmentFlagged {
		t.Errorf("Production stamp = %q flagged %v, want ULN-X and flagged", n.ContainmentReleaseTarget, n.ContainmentFlagged)
	}
	if asked := asksSent(t, rig.eng) - before; asked != 0 {
		t.Errorf("Production stamp asked Core %d times", asked)
	}
}

// TestContainmentStamp_ATileSaysItsButtonWaits: a tile whose VERIFY GOOD Core has
// not taken says since when it waits, in the presses' words, until Core has it.
// serial: containmentRig writes binsRigRows, which every bins rig's Core stub reads
func TestContainmentStamp_ATileSaysItsButtonWaits(t *testing.T) {
	rig := containmentRig(t)
	testutil.MustNoErr(t, rig.eng.ApplyContainmentSnapshot(protocol.ContainmentSnapshot{Digest: "c1",
		Flags: []protocol.PayloadContainmentRow{}, HeldBins: []protocol.HeldBinRow{},
		Destinations: []protocol.ContainmentDestination{{Node: "HOLD-GRP", Children: []string{"HOLD-GRP.H1"},
			Bins: []protocol.ContainmentBin{}}}}), "apply containment")
	node, err := rig.db.GetProcessNodeByCoreNodeName("H1")
	testutil.MustNoErr(t, err, "the tile's node")
	id, err := rig.db.CreateOrder("vg", protocol.OrderTypeMove, &node.ID, false, 1, "ULN-X", "", "H1", protocol.Height{}, false, "PART-S", "", "")
	testutil.MustNoErr(t, err, "the order")
	o, err := rig.db.GetOrder(id)
	testutil.MustNoErr(t, err, "read back")
	says := func() string {
		press, _ := tileByNode(t, rig.view(t, "QA"), "H1")["press"].(map[string]any)
		text, _ := press["text"].(string)
		return text
	}
	if got, want := says(), domain.PressWaits("VERIFY GOOD", o.CreatedAt); got != want {
		t.Errorf("the tile says %q, want %q", got, want)
	}
	_, err = rig.db.DB.Exec(`UPDATE orders SET core_version = 1 WHERE id = ?`, id)
	testutil.MustNoErr(t, err, "Core has it")
	if got := says(); got != "" {
		t.Errorf("Core has it, and the tile still says %q", got)
	}
}

// The engine's node-bins event reaches the station as the SSE `bins` event,
// naming the nodes and groups that changed, on the durable queue.
func TestSSE_NodeBinsEventIsSentAsBins(t *testing.T) {
	t.Parallel()
	if lossySSETopics["bins"] {
		t.Error("bins is classified lossy")
	}
	hub := NewEventHub()
	eng := &engine.Engine{Events: engine.NewEventBus()}
	hub.SetupEngineListeners(eng)
	eng.Events.Emit(engine.Event{Type: engine.EventNodeBinsUpdated,
		Payload: engine.NodeBinsUpdatedEvent{Nodes: []string{"SMN_F1"}, Groups: []string{"GRP"}}})
	select {
	case evt := <-hub.broadcast:
		if got := jsonOf(t, evt.Data); evt.Type != "bins" || got != `{"nodes":["SMN_F1"],"groups":["GRP"]}` {
			t.Errorf("broadcast %q %s, want bins naming SMN_F1 and GRP", evt.Type, got)
		}
	default:
		t.Error("no SSE event for EventNodeBinsUpdated")
	}
}

// saysBins is a station whose bins list reads as said.
type saysBins struct {
	ServiceAccess
	said engine.NodeBinsState
}

func (s saysBins) LocalNodeBins() engine.NodeBinsState { return s.said }

// TestStationView_ABinWhoseLoadWaitsOwesNoTrip: a window whose bin has no trip out says so
// and offers PUSH, also while a PUSH there waits. While a LOAD there waits it does not:
// Core sends the bin on as it answers that.
func TestStationView_ABinWhoseLoadWaitsOwesNoTrip(t *testing.T) {
	t.Parallel()
	rig := newBinsRig(t)
	for _, loading := range []bool{false, true} {
		view, err := rig.eng.StationService().BuildView(t.Context(), rig.stations["UNL"])
		testutil.MustNoErr(t, err, "the station's view")

		stampStationBins(saysBins{rig.eng, engine.NodeBinsState{Held: true, Loading: map[string]bool{"ULN_1": loading},
			Presses: map[string]*domain.TilePress{"ULN_1": {Text: "sent, waiting for Core"}},
			Rows:    map[string]protocol.NodeBinsRow{"ULN_1": {Node: "ULN_1", State: protocol.BinsStateOccupied, Occupied: true, BinID: 7, BinTypeCode: "KD-1"}}}}, view)

		for _, tile := range view.Nodes {
			if tile.Node.CoreNodeName == "ULN_1" && tile.Loader.TripOwed == loading {
				t.Errorf("a LOAD waits: %t; the window's bin owes a trip: %t, want %t", loading, tile.Loader.TripOwed, !loading)
			}
		}
	}
}

// TestStationView_BinsFromTheCopyOnly walks one Edge through the mixed
// versions of the node-bins feed. The bins are the copy's and nothing else's,
// so no build calls Core:
//
//   - a Core with no feeds, or feeds and no bins.watch answer: nothing
//     published, the bins not known;
//   - a Core serving the feed: the first ack publishes the watch list, and
//     until the snapshot arrives the bins are not known; once applied (one
//     round trip after the first ack) the view is stamped from the copy;
//   - Core rolled back under the running Edge: the next ack lacks the family,
//     and the copy held is drawn still.
func TestStationView_BinsFromTheCopyOnly(t *testing.T) {
	t.Parallel()
	rig := newBinsRig(t)
	var published []*protocol.Envelope
	rig.eng.SetSendFunc(func(env *protocol.Envelope) error {
		published = append(published, env)
		return nil
	})
	build := func() (map[string]any, map[string]int) {
		rig.core.take()
		v := rig.view(t, "LDR")
		return v, rig.core.take()
	}

	rig.eng.OnCoreAck(&protocol.EdgeHeartbeatAck{})
	v, calls := build()
	if len(calls) != 0 || jsonOf(t, v["bins"]) != `{"known":false}` || len(published) != 0 {
		t.Errorf("no feeds: calls %s bins %s published %d", jsonOf(t, calls), jsonOf(t, v["bins"]), len(published))
	}

	rig.eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}})
	v, calls = build()
	if len(calls) != 0 || jsonOf(t, v["bins"]) != `{"known":false}` || len(published) != 0 {
		t.Errorf("feeds, no bins.watch answer: calls %s bins %s published %d", jsonOf(t, calls), jsonOf(t, v["bins"]), len(published))
	}

	rig.eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Owned: map[string]protocol.OwnedAnswer{
		protocol.OwnedBinWatch: {Digest: "core-holds-no-list"}}})
	if len(published) != 1 {
		t.Fatalf("the first ack answering bins.watch published %d envelopes, want the watch list", len(published))
	}
	v, calls = build()
	h1 := tileByNode(t, v, "SMN_H1")
	if len(calls) != 0 || jsonOf(t, v["bins"]) != `{"known":false}` || h1["bin_state"] != nil {
		t.Errorf("nothing held: calls %s bins %s SMN_H1 bin %s", jsonOf(t, calls), jsonOf(t, v["bins"]), jsonOf(t, h1["bin_state"]))
	}
	if got := jsonOf(t, h1["loader"].(map[string]any)["buffer"]); got != `[{"node":"SMN_F1","state":"unknown"},{"node":"SMN_F2","state":"unknown"}]` {
		t.Errorf("nothing held: strip %s, want every spot unknown", got)
	}

	snap := protocol.NodeBinsSnapshot{Rows: []protocol.NodeBinsRow{
		{Node: "SMN_F1", Occupied: true, BinID: 3, BinLabel: "BIN-3", BinTypeCode: "KD-1", PayloadCode: "PART-A", Stocked: true, Partial: true, UOPCapacity: 10},
		{Node: "SMN_F2"},
		{Node: "SMN_H1", Occupied: true, BinID: 1, BinLabel: "BIN-1", BinTypeCode: "KD-1", PayloadCode: "PART-A", Stocked: true},
		{Node: "SMN_H2", Occupied: true, BinID: 2, BinLabel: "BIN-2", BinTypeCode: "KD-1"},
	}, Groups: []protocol.NodeBinsGroup{}}
	d, err := protocol.NodeBinsDigest(snap)
	testutil.MustNoErr(t, err, "digest")
	snap.Digest = d
	testutil.MustNoErr(t, rig.eng.ApplyNodeBinsSnapshot(snap), "apply")
	v, calls = build()
	h1 = tileByNode(t, v, "SMN_H1")
	// The snapshot answers no watch list, so the doors refuse on it
	// (NotActableOtherList) and the sign waits on Core; the copy is drawn.
	if len(calls) != 0 || jsonOf(t, v["bins"]) != `{"known":true,"waiting":true}` {
		t.Errorf("copy held: calls %s bins %s", jsonOf(t, calls), jsonOf(t, v["bins"]))
	}
	if got := jsonOf(t, h1["bin_state"]); got != `{"bin_id":1,"bin_label":"BIN-1","bin_type_code":"KD-1","manifest_confirmed":false,"occupied":true,"payload_code":"PART-A","stocked":true}` {
		t.Errorf("copy held: SMN_H1 bin_state %s", got)
	}
	if got := jsonOf(t, h1["buffer_partial"]); got != `{"node":"SMN_F1"}` {
		t.Errorf("copy held: buffer_partial %s", got)
	}
	if got := jsonOf(t, h1["loader"].(map[string]any)["buffer"]); got != `[{"node":"SMN_F1","state":"partial"},{"node":"SMN_F2","state":"open"}]` {
		t.Errorf("copy held: strip %s", got)
	}

	rig.eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{protocol.FeedBins: d}})
	v, calls = build()
	if len(calls) != 0 || jsonOf(t, v["bins"]) != `{"known":true,"waiting":true}` || tileByNode(t, v, "SMN_H1")["bin_state"] == nil {
		t.Errorf("Core rolled back: calls %s bins %s, want the held copy drawn, no call", jsonOf(t, calls), jsonOf(t, v["bins"]))
	}
	if len(published) != 1 {
		t.Errorf("published %d envelopes in all, want the one watch list", len(published))
	}
}

// TestStationView_TheBinsSignBeforeThisEdgesFirstAck: the sign reads the
// doors' rule (binsKnownOf over engine.NodeBinsState): known once a copy is
// held, waiting on Core while the doors refuse on it, as they do before this
// process's first ack, and live when they may decide. Through the view: Core's
// snapshot for the watch list lands after the rig's ack (bridgeAsks), so the
// doors may decide and the sign is live.
func TestStationView_TheBinsSignBeforeThisEdgesFirstAck(t *testing.T) {
	t.Parallel()
	rig := newBinsRig(t)
	own, err := protocol.BinWatchDigest(rig.eng.StationService().WatchedBinNodes())
	testutil.MustNoErr(t, err, "watch list digest")
	snap := protocol.NodeBinsSnapshot{ListDigest: own, Groups: []protocol.NodeBinsGroup{}, Rows: []protocol.NodeBinsRow{
		{Node: "SMN_H1", Occupied: true, BinID: 1, State: protocol.BinsStateOccupied}}}
	snap.Digest, err = protocol.NodeBinsDigest(snap)
	testutil.MustNoErr(t, err, "digest")
	testutil.MustNoErr(t, rig.eng.ApplyNodeBinsSnapshot(snap), "apply")
	if ok, why := rig.eng.BinsActable(); !ok {
		t.Fatalf("fixture: the snapshot after the rig's ack is not actable (%s)", why)
	}
	if got := jsonOf(t, rig.view(t, "LDR")["bins"]); got != `{"known":true}` {
		t.Errorf("the doors may decide: bins %s, want known and live", got)
	}
	now := time.Now()
	for _, c := range []struct {
		name string
		st   engine.NodeBinsState
		want string
	}{
		{"held, no ack this process", engine.NodeBinsState{Held: true, ReceivedAt: now, Why: corecopy.NotActableNoAck}, `{"known":true,"waiting":true}`},
		{"held, list moved, no ack", engine.NodeBinsState{Held: true, ReceivedAt: now, Why: corecopy.NotActableOtherList}, `{"known":true,"waiting":true}`},
		{"the ack 100 s old", engine.NodeBinsState{Held: true, ReceivedAt: now, Why: corecopy.NotActableAckOld}, `{"known":true,"waiting":true}`},
		{"not confirmed", engine.NodeBinsState{Held: true, ReceivedAt: now, Why: corecopy.NotActableNotConfirmed}, `{"known":true,"waiting":true}`},
		{"the doors may decide", engine.NodeBinsState{Held: true, ReceivedAt: now}, `{"known":true}`},
		{"nothing held", engine.NodeBinsState{Why: corecopy.NotActableNothingHeld}, `{"known":false}`},
	} {
		if got := jsonOf(t, binsKnownOf(c.st, now)); got != c.want {
			t.Errorf("%s: bins %s, want %s", c.name, got, c.want)
		}
	}
}

// TestBinsAsOf: a held copy is drawn whatever its age; as_of is set only when
// it has not been current (arrived or confirmed) for longer than
// corecopy.FeedAsOfAfter.
func TestBinsAsOf(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	old := now.Add(-corecopy.FeedAsOfAfter - time.Second)
	fresh := now.Add(-corecopy.FeedAsOfAfter + time.Second)
	cases := []struct {
		name string
		st   engine.NodeBinsState
		want string
	}{
		{"nothing held", engine.NodeBinsState{}, "null"},
		{"confirmed recently", engine.NodeBinsState{Held: true, ReceivedAt: old, ConfirmedAt: fresh}, "null"},
		{"arrived recently, never confirmed", engine.NodeBinsState{Held: true, ReceivedAt: fresh}, "null"},
		{"not current for longer", engine.NodeBinsState{Held: true, ReceivedAt: old, ConfirmedAt: old}, jsonOf(t, old)},
	}
	for _, tc := range cases {
		if got := jsonOf(t, binsAsOf(tc.st, now)); got != tc.want {
			t.Errorf("%s: as_of %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestStationView_SaysWhenContainmentIsNotKnown: with nothing held the view
// says containment is not known (view.containment.known false), so the
// station's sign can say so; with the copy held the key is absent. Against a
// Core with no feeds, which never sends a copy, it is not known either.
// serial: containmentRig writes binsRigRows, which every bins rig's Core stub reads
func TestStationView_SaysWhenContainmentIsNotKnown(t *testing.T) {
	rig := containmentRig(t)
	if got := jsonOf(t, rig.view(t, "QA")["containment"]); got != `{"known":false}` {
		t.Errorf("a Core with no feeds: containment = %s, want {\"known\":false}", got)
	}
	rig.eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}})
	if got := jsonOf(t, rig.view(t, "QA")["containment"]); got != `{"known":false}` {
		t.Errorf("feeds, nothing held: containment = %s, want {\"known\":false}", got)
	}
	testutil.MustNoErr(t, rig.eng.ApplyContainmentSnapshot(protocol.ContainmentSnapshot{Digest: "c1",
		Flags: []protocol.PayloadContainmentRow{}, HeldBins: []protocol.HeldBinRow{},
		Destinations: []protocol.ContainmentDestination{}}), "apply containment")
	if _, ok := rig.view(t, "QA")["containment"]; ok {
		t.Error("feeds, copy held: the view carries containment; want it absent")
	}
}

// The refusal table and sourcing events reach the stations as supply-refusal
// and sourcing, naming what changed, on the durable queue.
func TestSSE_RefusalAndSourcingEventsAreSent(t *testing.T) {
	t.Parallel()
	for _, topic := range []string{"supply-refusal", "sourcing"} {
		if lossySSETopics[topic] {
			t.Errorf("%s is classified lossy", topic)
		}
	}
	hub := NewEventHub()
	eng := &engine.Engine{Events: engine.NewEventBus()}
	hub.SetupEngineListeners(eng)
	for _, tc := range []struct {
		evt  engine.Event
		typ  string
		data string
	}{
		{engine.Event{Type: engine.EventSupplyRefusalChanged,
			Payload: engine.SupplyRefusalChangedEvent{LoaderNode: "SMN_A1", PayloadCode: "PART-A"}},
			"supply-refusal", `{"loader_node":"SMN_A1","payload_code":"PART-A"}`},
		{engine.Event{Type: engine.EventSourcingStateChanged,
			Payload: engine.SourcingStateChangedEvent{Processes: []string{"PRESS-1"}}},
			"sourcing", `{"processes":["PRESS-1"]}`},
	} {
		eng.Events.Emit(tc.evt)
		select {
		case evt := <-hub.broadcast:
			if got := jsonOf(t, evt.Data); evt.Type != tc.typ || got != tc.data {
				t.Errorf("broadcast %q %s, want %s %s", evt.Type, got, tc.typ, tc.data)
			}
		default:
			t.Errorf("no SSE event for %s", tc.typ)
		}
	}
}

// TestStationView_AssignmentsAndHeightsFromTheCopy: from the Edge's copy of a
// Core that serves the feed, an unloader's view carries each window's
// assignment, each cart's tote numbers on its bin, and the empties' wants per
// type and per wanted height; with no copy held, none of it.
func TestStationView_AssignmentsAndHeightsFromTheCopy(t *testing.T) {
	t.Parallel()
	rig := newBinsRig(t)
	rig.eng.SetSendFunc(func(*protocol.Envelope) error { return nil })
	n := func(v int) *int { return &v }

	v := rig.view(t, "UNL")
	if bs, ok := tileByNode(t, v, "ULN_1")["bin_state"]; ok {
		t.Errorf("no copy: ULN_1 bin_state %s", jsonOf(t, bs))
	}
	if a, ok := tileByNode(t, v, "ULN_1")["assignment"]; ok {
		t.Errorf("no copy: an assignment %s", jsonOf(t, a))
	}

	rig.eng.OnCoreAck(&protocol.EdgeHeartbeatAck{Feeds: map[string]string{}, Owned: map[string]protocol.OwnedAnswer{
		protocol.OwnedBinWatch: {Digest: "core-holds-no-list"}}})
	snap := protocol.NodeBinsSnapshot{Rows: []protocol.NodeBinsRow{
		{Node: "E1", Occupied: true, BinID: 5, BinTypeCode: "TOTE-1", TotesOnCart: n(24), TotesPerLayer: n(8)},
		{Node: "E2"},
		{Node: "E3"},
		{Node: "ULN_1", Occupied: true, BinID: 4, BinLabel: "CART-4", BinTypeCode: "TOTE-1", PayloadCode: "PART-C",
			Stocked: true, TotesOnCart: n(16), TotesPerLayer: n(8)},
		{Node: "ULN_2"},
	}, Groups: []protocol.NodeBinsGroup{{Group: "EMPTY-GRP",
		Wants:       []protocol.NodeBinsWant{{BinType: "TOTE-1", Want: 2}, {BinType: "TOTE-1", Layers: n(3), Want: 1}},
		Assignments: []protocol.NodeBinsAssignment{{Node: "ULN_1", BinType: "TOTE-1", Layers: n(3)}},
	}}}
	d, err := protocol.NodeBinsDigest(snap)
	testutil.MustNoErr(t, err, "digest")
	snap.Digest = d
	testutil.MustNoErr(t, rig.eng.ApplyNodeBinsSnapshot(snap), "apply")
	v = rig.view(t, "UNL")
	u1 := tileByNode(t, v, "ULN_1")
	if got := jsonOf(t, u1["assignment"]); got != `{"bin_type":"TOTE-1","layers":3}` {
		t.Errorf("copy: ULN_1 assignment %s", got)
	}
	if got := jsonOf(t, u1["bin_state"].(map[string]any)["totes_per_layer"]); got != "8" {
		t.Errorf("copy: ULN_1 totes_per_layer %s, want 8", got)
	}
	want := `{"group":"EMPTY-GRP","rows":[{"bin_type":"TOTE-1","have":1,"spots":2,"want":2},` +
		`{"bin_type":"TOTE-1","have":1,"layers":3,"spots":2,"want":1}]}`
	if got := jsonOf(t, v["empties"]); got != want {
		t.Errorf("copy: empties %s\nwant %s", got, want)
	}
}
