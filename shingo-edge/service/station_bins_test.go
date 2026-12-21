package service

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// station_bins_test.go pins the board's bin list (BinNodes: what it holds,
// and that it is read when the plant moves and not per build) and the stamp
// (StampBins: the buffer strip, a home's buffer partial, the empties).

// loaderSet resolves a node to whichever of its loaders contains it.
type loaderSet []*domain.Loader

func (s loaderSet) LoaderForNode(n domain.NodeID) (*domain.Loader, error) {
	for _, l := range s {
		if l.Contains(n) {
			return l, nil
		}
	}
	return nil, nil
}

func mustLoader(t *testing.T) func(*domain.Loader, error) *domain.Loader {
	return func(l *domain.Loader, err error) *domain.Loader {
		t.Helper()
		testutil.MustNoErr(t, err, "build loader")
		return l
	}
}

// binsPlant is a dedicated loader (homes H1, H2 on station A; buffer spots
// F1, F2 on no station), an unloader (window U1 on station B, outbound group
// GRP of M1 and M2), a stage-1 unloader (window S1 on station B, outbound
// group GRP2 of X1) and a stationless position P2 of station B's process.
func binsPlant(t *testing.T, db *store.DB) (*StationService, int64, int64) {
	t.Helper()
	homes := mustLoader(t)(domain.NewDedicatedPositionsLoader("homes", domain.RoleProduce, domain.ReplenishmentOperator,
		[]domain.Position{
			{Node: "H1", Payload: "PART-A", HomeKind: domain.HomeKindHome},
			{Node: "H2", Payload: "PART-B", HomeKind: domain.HomeKindHome},
			{Node: "F1", HomeKind: domain.HomeKindBuffer},
			{Node: "F2", HomeKind: domain.HomeKindBuffer},
		}))
	unl := mustLoader(t)(domain.NewSharedWindowLoader("unl", domain.RoleConsume, domain.ReplenishmentOperator,
		[]domain.Window{{Node: "U1"}}, nil, domain.WithOutboundDest("GRP")))
	stage1 := mustLoader(t)(domain.NewSharedWindowLoader("stage1", domain.RoleConsume, domain.ReplenishmentOperator,
		[]domain.Window{{Node: "S1"}}, nil, domain.WithOutboundDest("GRP2"), domain.WithLeavesBare(true)))
	svc := NewStationService(db)
	// The uid production always carries (engine wires cfg.StationID()): the
	// loader-window read is scoped to it, and an Edge without one reads no
	// loader windows at all - the watch-everything bug the filter exists to
	// prevent.
	svc.SetEdgeStationUID("test-edge")
	svc.SetLoaderResolver(loaderSet{homes, unl, stage1})
	svc.SetCoreNodeGroupResolver(func() map[string][]string {
		return map[string][]string{"GRP": {"M1", "M2", "M3"}, "GRP2": {"X1"}}
	})
	stationWith := func(code string, nodes ...string) (int64, int64) {
		pid, err := db.CreateProcess(code+"-PROC", "", "", "", false)
		testutil.MustNoErr(t, err, "create process")
		sid, err := db.CreateOperatorStation(stations.Input{ProcessID: pid, Code: code, Name: code, Sequence: 1, Enabled: true})
		testutil.MustNoErr(t, err, "create station")
		for i, n := range nodes {
			if _, err := db.CreateProcessNode(processes.NodeInput{ProcessID: pid, OperatorStationID: &sid,
				CoreNodeName: n, Code: n, Name: n, Sequence: i + 1, Enabled: true}); err != nil {
				t.Fatalf("create node %s: %v", n, err)
			}
		}
		return pid, sid
	}
	_, a := stationWith("A", "H1", "H2")
	bProc, b := stationWith("B", "U1", "S1")
	if _, err := db.CreateProcessNode(processes.NodeInput{ProcessID: bProc, CoreNodeName: "P2", Code: "P2", Name: "P2",
		Sequence: 9, Enabled: true}); err != nil {
		t.Fatalf("create stationless node: %v", err)
	}
	return svc, a, b
}

// TestBinNodes_TheBoardsWholeList: a board's list is its tiles, the
// stationless positions of its process, its dedicated loaders' buffer spots
// and its consume loaders' outbound-group members, sorted, each once. A
// stage-1 unloader's group (stage 2's windows) is not listed.
func TestBinNodes_TheBoardsWholeList(t *testing.T) {
	db, _ := countingDB(t)
	svc, a, b := binsPlant(t, db)
	if got, want := svc.BinNodes(a), []string{"F1", "F2", "H1", "H2"}; !slices.Equal(got, want) {
		t.Errorf("station A list = %v, want %v", got, want)
	}
	if got, want := svc.BinNodes(b), []string{"M1", "M2", "M3", "P2", "S1", "U1"}; !slices.Equal(got, want) {
		t.Errorf("station B list = %v, want %v", got, want)
	}
}

// TestBinNodes_ReadWhenThePlantMovesNotPerBuild: the list costs three
// statements the first time (the process nodes, the produce claims' outbound
// destinations the watch list carries, and this Edge's loader windows) and
// none after, until process_nodes is written, the node list replaces the
// groups, or the loaders are replaced.
func TestBinNodes_ReadWhenThePlantMovesNotPerBuild(t *testing.T) {
	db, counter := countingDB(t)
	svc, a, _ := binsPlant(t, db)
	var plant, loaders uint64
	svc.SetPlantGenerationResolver(func() uint64 { return plant })
	svc.SetLoaderGenerationResolver(func() uint64 { return loaders })
	cost := func() int64 {
		counter.Reset()
		svc.BinNodes(a)
		return counter.Count()
	}
	if n := cost(); n != 3 {
		t.Errorf("first read = %d statements, want 3", n)
	}
	if n := cost(); n != 0 {
		t.Errorf("steady read = %d statements, want 0", n)
	}
	plant++
	if n := cost(); n != 3 {
		t.Errorf("after the node list moved = %d statements, want 3", n)
	}
	loaders++
	if n := cost(); n != 3 {
		t.Errorf("after the loaders moved = %d statements, want 3", n)
	}
	processes.BumpNodeGeneration()
	if n := cost(); n != 3 {
		t.Errorf("after process_nodes moved = %d statements, want 3", n)
	}
}

func stampJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	testutil.MustNoErr(t, err, "marshal")
	return string(b)
}

// homesView is station A's view as BuildView leaves it: two dedicated tiles.
func homesView(orders ...domain.Order) *domain.OperatorStationView {
	tile := func(node string) domain.StationNodeView {
		return domain.StationNodeView{Node: domain.Node{CoreNodeName: node},
			Loader: &domain.TileLoader{Role: "produce", Layout: "dedicated_positions"}, Orders: []domain.Order{}}
	}
	v := &domain.OperatorStationView{Nodes: []domain.StationNodeView{tile("H1"), tile("H2")}}
	v.Nodes[0].Orders = append(v.Nodes[0].Orders, orders...)
	return v
}

// TestStampBins_BufferStrip: each spot's state from its row, in the plant's
// order, on every tile of the loader; a bin at or over its part's capacity is
// a full, not a partial, and no home names it; a home's clear in flight makes
// its spot an empty; a bins read that failed leaves every spot unknown and
// stamps no bin and no partial.
func TestStampBins_BufferStrip(t *testing.T) {
	db, _ := countingDB(t)
	svc, _, _ := binsPlant(t, db)
	home := protocol.NodeBinInfo{NodeName: "H1", Occupied: true, PayloadCode: "PART-A", UOPRemaining: 30}
	cases := []struct {
		name       string
		f1, f2     *protocol.NodeBinInfo
		orders     []domain.Order
		read       bool
		wantStrip  string
		wantPartly string
	}{
		{name: "a partial of the home's part and an open spot",
			f1:        &protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-A", UOPRemaining: 4, UOPCapacity: 10},
			read:      true,
			wantStrip: `[{"node":"F1","state":"partial"},{"node":"F2","state":"open"}]`, wantPartly: `{"node":"F1"}`},
		{name: "an emptied bin, and a part at a count of 0",
			f1:        &protocol.NodeBinInfo{Occupied: true},
			f2:        &protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-A"},
			read:      true,
			wantStrip: `[{"node":"F1","state":"empty"},{"node":"F2","state":"unknown"}]`, wantPartly: `null`},
		{name: "a count with no part, and a partial of another part",
			f1:        &protocol.NodeBinInfo{Occupied: true, UOPRemaining: 3},
			f2:        &protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-B", UOPRemaining: 3, UOPCapacity: 10},
			read:      true,
			wantStrip: `[{"node":"F1","state":"unknown"},{"node":"F2","state":"partial"}]`, wantPartly: `null`},
		{name: "a full of the home's part at its capacity, and one over it",
			f1:        &protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-A", UOPRemaining: 10, UOPCapacity: 10},
			f2:        &protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-A", UOPRemaining: 16, UOPCapacity: 10},
			read:      true,
			wantStrip: `[{"node":"F1","state":"full"},{"node":"F2","state":"full"}]`, wantPartly: `null`},
		{name: "the home's clear in flight to F2",
			f2:   &protocol.NodeBinInfo{Occupied: true, PayloadCode: "PART-A", UOPRemaining: 4, UOPCapacity: 10},
			read: true,
			orders: []domain.Order{{ID: 1, OrderType: protocol.OrderTypeMove, Status: protocol.StatusQueued,
				SourceNode: "H1", DeliveryNode: "F2"}},
			wantStrip: `[{"node":"F1","state":"open"},{"node":"F2","state":"empty"}]`, wantPartly: `{"node":"F2"}`},
		{name: "the bins were not read",
			read:      false,
			wantStrip: `[{"node":"F1","state":"unknown"},{"node":"F2","state":"unknown"}]`, wantPartly: `null`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := map[string]protocol.NodeBinInfo{"H1": home, "H2": {NodeName: "H2"}}
			for name, r := range map[string]*protocol.NodeBinInfo{"F1": tc.f1, "F2": tc.f2} {
				row := protocol.NodeBinInfo{NodeName: name}
				if r != nil {
					row = *r
					row.NodeName = name
				}
				rows[name] = row
			}
			if !tc.read {
				rows = nil
			}
			v := homesView(tc.orders...)
			svc.StampBins(v, httpBins(rows), tc.read, nil)
			if got := stampJSON(t, v.Nodes[0].Loader.Buffer); got != tc.wantStrip {
				t.Errorf("H1 strip = %s, want %s", got, tc.wantStrip)
			}
			if got := stampJSON(t, v.Nodes[0].BufferPartial); got != tc.wantPartly {
				t.Errorf("H1 buffer_partial = %s, want %s", got, tc.wantPartly)
			}
			if v.Nodes[1].BufferPartial != nil {
				t.Errorf("H2 (no bin) buffer_partial = %+v", v.Nodes[1].BufferPartial)
			}
			if !tc.read && v.Nodes[0].BinState != nil {
				t.Errorf("not read, yet H1 has a bin: %+v", v.Nodes[0].BinState)
			}
		})
	}
}

// TestStampBins_ClearPartialsOff: with the loader's Clear partials off, a home
// holding a full of its part beside a buffer partial of the same part names no
// buffer partial, so the board has no card to draw and the home's clear is not
// offered; the same bins with the clear on name the spot. A home holding a
// partial of its part names the spot too: Bring partials home is offered on
// every home with parts (its node modal offers REPLACE PARTIAL beside it).
func TestStampBins_ClearPartialsOff(t *testing.T) {
	db, _ := countingDB(t)
	svc, _, _ := binsPlant(t, db)
	rows := httpBins(map[string]protocol.NodeBinInfo{
		"H1": {NodeName: "H1", Occupied: true, PayloadCode: "PART-A", UOPRemaining: 30},
		"H2": {NodeName: "H2"},
		"F1": {NodeName: "F1", Occupied: true, PayloadCode: "PART-A", UOPRemaining: 4, UOPCapacity: 100},
		"F2": {NodeName: "F2"},
	})
	homes := func(opts ...domain.LoaderOption) *domain.Loader {
		return mustLoader(t)(domain.NewDedicatedPositionsLoader("homes", domain.RoleProduce, domain.ReplenishmentOperator,
			[]domain.Position{
				{Node: "H1", Payload: "PART-A", HomeKind: domain.HomeKindHome},
				{Node: "H2", Payload: "PART-B", HomeKind: domain.HomeKindHome},
				{Node: "F1", HomeKind: domain.HomeKindBuffer},
				{Node: "F2", HomeKind: domain.HomeKindBuffer},
			}, opts...))
	}
	for _, tc := range []struct {
		name string
		l    *domain.Loader
		want string
	}{
		{"on", homes(), `{"node":"F1"}`},
		{"off", homes(domain.WithNoClearPartials(true)), `null`},
	} {
		svc.SetLoaderResolver(loaderSet{tc.l})
		v := homesView()
		svc.StampBins(v, rows, true, nil)
		if got := stampJSON(t, v.Nodes[0].BufferPartial); got != tc.want {
			t.Errorf("Clear partials %s: H1 buffer_partial = %s, want %s", tc.name, got, tc.want)
		}
	}
	svc.SetLoaderResolver(loaderSet{homes()})
	partial := httpBins(map[string]protocol.NodeBinInfo{
		"H1": {NodeName: "H1", Occupied: true, PayloadCode: "PART-A", UOPRemaining: 30, UOPCapacity: 100},
		"H2": {NodeName: "H2"},
		"F1": {NodeName: "F1", Occupied: true, PayloadCode: "PART-A", UOPRemaining: 4, UOPCapacity: 100},
		"F2": {NodeName: "F2"},
	})
	v := homesView()
	svc.StampBins(v, partial, true, nil)
	if got := stampJSON(t, v.Nodes[0].BufferPartial); got != `{"node":"F1"}` {
		t.Errorf("a partial at the home: H1 buffer_partial = %s, want {\"node\":\"F1\"}", got)
	}
}

// TestStampBins_OneTileOfALoaderCarriesItsStrip: a dedicated loader's buffer
// strip rides once, on its first home in the plant's order that is a tile of
// the board, and on no other tile; with that home off the board, the next.
func TestStampBins_OneTileOfALoaderCarriesItsStrip(t *testing.T) {
	db, _ := countingDB(t)
	svc, _, _ := binsPlant(t, db)
	carriers := func(v *domain.OperatorStationView) []string {
		var out []string
		for _, tile := range v.Nodes {
			if tile.Loader.Buffer != nil {
				out = append(out, tile.Node.CoreNodeName)
			}
		}
		return out
	}
	v := homesView()
	svc.StampBins(v, nil, false, nil)
	if got := carriers(v); !slices.Equal(got, []string{"H1"}) {
		t.Errorf("tiles carrying the strip = %v, want only H1", got)
	}
	v = homesView()
	v.Nodes = v.Nodes[1:]
	svc.StampBins(v, nil, false, nil)
	if got := carriers(v); !slices.Equal(got, []string{"H2"}) {
		t.Errorf("with H1 off the board, tiles carrying the strip = %v, want only H2", got)
	}
}

// TestStampBins_Empties: the unloader board's empties are counted from its
// outbound group's members: an occupied bin with no part and no count is an
// empty of its type; a bare cart and a full are not; an unoccupied member is
// an open spot. A bin type a served press fills gets its line with none.
func TestStampBins_Empties(t *testing.T) {
	db, _ := countingDB(t)
	svc, _, _ := binsPlant(t, db)
	rows := map[string]protocol.NodeBinInfo{
		"U1": {NodeName: "U1", Occupied: true, PayloadCode: "PART-C", UOPRemaining: 40, BinTypeCode: "TOTE-1"},
		"M1": {NodeName: "M1", Occupied: true, BinTypeCode: "TOTE-1"},
		"M2": {NodeName: "M2"},
	}
	view := func() *domain.OperatorStationView {
		return &domain.OperatorStationView{
			Nodes: []domain.StationNodeView{{Node: domain.Node{CoreNodeName: "U1"},
				Loader: &domain.TileLoader{Role: "consume", Layout: "shared_window", OutboundDest: "GRP"}}},
			Serves: []domain.ServedRow{{Cell: "PRESS-1", Part: "PART-C", Role: "produce", Carriers: []string{"KD-1"}}},
		}
	}
	v := view()
	svc.StampBins(v, httpBins(rows), true, nil)
	want := `{"group":"GRP","rows":[{"bin_type":"KD-1","have":0,"spots":1},{"bin_type":"TOTE-1","have":1,"spots":1}]}`
	if got := stampJSON(t, v.Empties); got != want {
		t.Errorf("empties = %s, want %s", got, want)
	}

	rows["M1"] = protocol.NodeBinInfo{NodeName: "M1", Occupied: true, BinTypeCode: "TOTE-1", Bare: true}
	rows["M2"] = protocol.NodeBinInfo{NodeName: "M2", Occupied: true, BinTypeCode: "TOTE-1", PayloadCode: "PART-C", UOPRemaining: 5}
	v = view()
	svc.StampBins(v, httpBins(rows), true, nil)
	want = `{"group":"GRP","rows":[{"bin_type":"KD-1","have":0,"spots":0}]}`
	if got := stampJSON(t, v.Empties); got != want {
		t.Errorf("a bare cart and a full = %s, want %s", got, want)
	}

	v = view()
	svc.StampBins(v, nil, false, nil)
	if v.Empties != nil {
		t.Errorf("not read, yet empties = %s", stampJSON(t, v.Empties))
	}
}

// httpBins is a table written as node-bins answers, as the board reads it
// from the Edge's copy: what each row of the bins feed carries for it —
// Stocked the count above zero, Partial above zero and below its capacity, a
// held partial's declared count, and no count otherwise.
func httpBins(rows map[string]protocol.NodeBinInfo) map[string]BoardBin {
	out := make(map[string]protocol.NodeBinsRow, len(rows))
	for name, b := range rows {
		if b.NodeName == "" {
			b.NodeName = name
		}
		r := protocol.NodeBinsRow{Node: b.NodeName, State: protocol.BinsStateEmpty, Occupied: b.Occupied,
			BinID: b.BinID, BinLabel: b.BinLabel, BinTypeCode: b.BinTypeCode, Bare: b.Bare, PayloadCode: b.PayloadCode,
			Manifest: b.Manifest, ManifestConfirmed: b.ManifestConfirmed, Stocked: b.UOPRemaining > 0,
			Partial: b.UOPRemaining > 0 && b.UOPRemaining < b.UOPCapacity, TotesOnCart: b.TotesOnCart,
			TotesPerLayer: b.TotesPerLayer, UOPCapacity: b.UOPCapacity, HeldSince: b.HeldSince, HeldFor: b.HeldFor}
		if b.Occupied {
			r.State = protocol.BinsStateOccupied
		}
		if b.HeldSince != "" {
			r.HeldUOP = b.UOPRemaining
		}
		out[b.NodeName] = r
	}
	return BoardBinsFromCopy(out)
}

// TestStampBins_EmptiesWantsAndHeights: with the group's line from the Edge's
// copy, the empties carry the group's wants, a row per wanted height counting
// the empties standing at exactly that height (a remainder counts toward the
// type and no height), each window its assignment, and each cart its tote
// numbers on the station's bin. With no line nothing of it is stamped.
func TestStampBins_EmptiesWantsAndHeights(t *testing.T) {
	db, _ := countingDB(t)
	svc, _, _ := binsPlant(t, db)
	n := func(v int) *int { return &v }
	rows := map[string]protocol.NodeBinInfo{
		"U1": {NodeName: "U1", Occupied: true, PayloadCode: "PART-C", UOPRemaining: 40, BinTypeCode: "TOTE-1",
			TotesOnCart: n(16), TotesPerLayer: n(8)},
		"M1": {NodeName: "M1", Occupied: true, BinTypeCode: "TOTE-1", TotesOnCart: n(24), TotesPerLayer: n(8)},
		"M2": {NodeName: "M2", Occupied: true, BinTypeCode: "TOTE-1", TotesOnCart: n(19), TotesPerLayer: n(8)},
		// Tops & bottoms: under the row at 0 only, never in TOTE-1's have.
		"M3": {NodeName: "M3", Occupied: true, BinTypeCode: "TOTE-1", TotesOnCart: n(0), TotesPerLayer: n(8)},
	}
	groups := []protocol.NodeBinsGroup{{Group: "GRP",
		Wants: []protocol.NodeBinsWant{{BinType: "TOTE-1", Want: 4}, {BinType: "TOTE-1", Layers: n(3), Want: 2},
			{BinType: "TOTE-1", Layers: n(0), Want: 1}},
		Assignments: []protocol.NodeBinsAssignment{{Node: "U1", BinType: "TOTE-1", Layers: n(3)}},
	}}
	view := func() *domain.OperatorStationView {
		return &domain.OperatorStationView{
			Nodes: []domain.StationNodeView{{Node: domain.Node{CoreNodeName: "U1"},
				Loader: &domain.TileLoader{Role: "consume", Layout: "shared_window", OutboundDest: "GRP"}}},
			Serves: []domain.ServedRow{{Cell: "PRESS-1", Part: "PART-C", Role: "produce", Carriers: []string{"KD-1"}}},
		}
	}
	v := view()
	svc.StampBins(v, httpBins(rows), true, groups)
	want := `{"group":"GRP","rows":[{"bin_type":"KD-1","have":0,"spots":0},` +
		`{"bin_type":"TOTE-1","have":2,"want":4,"spots":0},` +
		`{"bin_type":"TOTE-1","layers":0,"have":1,"want":1,"spots":0},` +
		`{"bin_type":"TOTE-1","layers":3,"have":1,"want":2,"spots":0}]}`
	if got := stampJSON(t, v.Empties); got != want {
		t.Errorf("empties = %s\nwant %s", got, want)
	}
	tile := stampJSON(t, v.Nodes[0])
	for _, frag := range []string{`"assignment":{"bin_type":"TOTE-1","layers":3}`, `"totes_on_cart":16`, `"totes_per_layer":8`} {
		if !strings.Contains(tile, frag) {
			t.Errorf("the window's tile lacks %s: %s", frag, tile)
		}
	}

	// No line (HTTP, or a Core that sends none): no want, no height, no
	// assignment; the tote numbers still ride the bin.
	v = view()
	svc.StampBins(v, httpBins(rows), true, nil)
	want = `{"group":"GRP","rows":[{"bin_type":"KD-1","have":0,"spots":0},{"bin_type":"TOTE-1","have":2,"spots":0}]}`
	if got := stampJSON(t, v.Empties); got != want {
		t.Errorf("no line: empties = %s\nwant %s", got, want)
	}
	if v.Nodes[0].Assignment != nil {
		t.Errorf("no line, yet an assignment %+v", v.Nodes[0].Assignment)
	}
}

// TestStampBins_RidesAsksTheCarrierRule: a served row's rides are Core's
// carrier rule (protocol.MayRide) asked, with the bins, of its part's carriers
// and every bin type the board shows (its tiles' bins, its empties' rows): a
// part listing two carriers rides both and no other; a part listing none rides
// every type shown. Nothing rides before Core's catalog has arrived, or while
// the bins are not read.
func TestStampBins_RidesAsksTheCarrierRule(t *testing.T) {
	db, _ := countingDB(t)
	svc, _, _ := binsPlant(t, db)
	held := false
	catalog := map[string][]string{"PART-TWO": {"KD-1", "TOTE-1"}}
	svc.SetPartCarriers(func(part string) ([]string, bool) { return catalog[part], held })
	rows := map[string]protocol.NodeBinInfo{
		"U1": {NodeName: "U1", Occupied: true, PayloadCode: "PART-TWO", UOPRemaining: 40, BinTypeCode: "RACK-1"},
		"M1": {NodeName: "M1", Occupied: true, BinTypeCode: "TOTE-1"},
	}
	view := func() *domain.OperatorStationView {
		return &domain.OperatorStationView{
			Nodes: []domain.StationNodeView{{Node: domain.Node{CoreNodeName: "U1"},
				Loader: &domain.TileLoader{Role: "consume", Layout: "shared_window", OutboundDest: "GRP"}}},
			Serves: []domain.ServedRow{
				{Cell: "PRESS-1", Part: "PART-TWO", Role: "produce", Carriers: []string{"KD-1", "TOTE-1"}},
				{Cell: "PRESS-2", Part: "PART-NONE", Role: "produce"},
			},
		}
	}
	rides := func(v *domain.OperatorStationView) [2][]string {
		return [2][]string{v.Serves[0].Rides, v.Serves[1].Rides}
	}

	v := view()
	svc.StampBins(v, httpBins(rows), true, nil)
	if got := rides(v); got[0] != nil || got[1] != nil {
		t.Errorf("no catalog yet: rides = %v, want none", got)
	}

	held = true
	v = view()
	svc.StampBins(v, httpBins(rows), true, nil)
	if got := rides(v); !slices.Equal(got[0], []string{"KD-1", "TOTE-1"}) || !slices.Equal(got[1], []string{"KD-1", "RACK-1", "TOTE-1"}) {
		t.Errorf("rides = %v, want [KD-1 TOTE-1] for the part listing two and [KD-1 RACK-1 TOTE-1], every type shown, for the part listing none", got)
	}

	v = view()
	svc.StampBins(v, nil, false, nil)
	if got := rides(v); got[0] != nil || got[1] != nil {
		t.Errorf("bins not read: rides = %v, want none", got)
	}
}

// TestStampBins_TheCountForDisplay: a row's count for display (DisplayUOP)
// rides the tile's bin as display_uop, 0 included; a row that carried none (an
// older Core) gives none, never a 0.
func TestStampBins_TheCountForDisplay(t *testing.T) {
	db, _ := countingDB(t)
	svc, _, _ := binsPlant(t, db)
	n := func(v int) *int { return &v }
	rows := BoardBinsFromCopy(map[string]protocol.NodeBinsRow{
		"U1": {Node: "U1", Occupied: true, PayloadCode: "PART-C", Stocked: true, DisplayUOP: n(1027)},
		"U2": {Node: "U2", Occupied: true, PayloadCode: "PART-C", DisplayUOP: n(0)},
		"U3": {Node: "U3", Occupied: true, PayloadCode: "PART-C", Stocked: true},
	})
	v := &domain.OperatorStationView{}
	for _, name := range []string{"U1", "U2", "U3"} {
		v.Nodes = append(v.Nodes, domain.StationNodeView{Node: domain.Node{CoreNodeName: name},
			Loader: &domain.TileLoader{Role: "consume", Layout: "shared_window"}})
	}
	svc.StampBins(v, rows, true, nil)
	for i, want := range []string{`"display_uop":1027`, `"display_uop":0`, ""} {
		tile := stampJSON(t, v.Nodes[i])
		if want == "" && strings.Contains(tile, "display_uop") || want != "" && !strings.Contains(tile, want) {
			t.Errorf("%s: tile %s, want display_uop %q", v.Nodes[i].Node.CoreNodeName, tile, want)
		}
	}
}

// TestNodeBinState_HeldPartialFromEitherSource: a held partial reaches the
// tile's bin the same from both sources: the part's capacity, its line, its
// arrival and its count. Over HTTP the count is the row's own; the copy carries
// no count but a held partial's (held_uop), which does not tick. A carrier that
// is not held keeps no count from the copy.
func TestNodeBinState_HeldPartialFromEitherSource(t *testing.T) {
	t.Parallel()
	const since = "2026-10-18T10:00:00Z"
	viaHTTP := httpBins(map[string]protocol.NodeBinInfo{"HOME-1": {NodeName: "HOME-1", Occupied: true, BinID: 7,
		PayloadCode: "PART-H", UOPRemaining: 40, UOPCapacity: 100, HeldSince: since, HeldFor: "LINE-1"}})["HOME-1"]
	viaCopy := BoardBinsFromCopy(map[string]protocol.NodeBinsRow{"HOME-1": {Node: "HOME-1", Occupied: true, BinID: 7,
		PayloadCode: "PART-H", Stocked: true, UOPCapacity: 100, HeldSince: since, HeldFor: "LINE-1", HeldUOP: 40}})["HOME-1"]
	for name, row := range map[string]BoardBin{"http": viaHTTP, "copy": viaCopy} {
		got := nodeBinState(row)
		if got.UOPCapacity != 100 || got.HeldSince != since || got.HeldFor != "LINE-1" || got.UOPRemaining != 40 {
			t.Errorf("%s: bin = capacity %d, held since %q for %q, count %d; want 100, %q, LINE-1, 40",
				name, got.UOPCapacity, got.HeldSince, got.HeldFor, got.UOPRemaining, since)
		}
	}
	notHeld := nodeBinState(BoardBinsFromCopy(map[string]protocol.NodeBinsRow{"L-1": {Node: "L-1", Occupied: true,
		PayloadCode: "PART-H", Stocked: true, UOPCapacity: 100, Partial: true}})["L-1"])
	if notHeld.UOPRemaining != 0 || notHeld.HeldSince != "" || notHeld.UOPCapacity != 100 || !notHeld.Partial {
		t.Errorf("not held, from the copy: count %d, held since %q, capacity %d, partial %v; want 0, none, 100, the row's true",
			notHeld.UOPRemaining, notHeld.HeldSince, notHeld.UOPCapacity, notHeld.Partial)
	}
}

// TestBinNodes_TheWatchCarriesTheProduceMarkets: the watch list carries the
// outbound destination of every live produce claim of a process on it, across
// every style (not only the running one), so Core answers the market as a
// group row; no station's own list carries it, and an invalidation rebuilds
// the lists so a claim edit is picked up.
func TestBinNodes_TheWatchCarriesTheProduceMarkets(t *testing.T) {
	db, _ := countingDB(t)
	svc, a, _ := binsPlant(t, db)
	all, err := db.ListProcessNodes()
	testutil.MustNoErr(t, err, "list nodes")
	var node *processes.Node
	for i := range all {
		if all[i].CoreNodeName == "H1" {
			node = &all[i]
		}
	}
	if node == nil {
		t.Fatal("no H1")
	}
	for i, market := range []string{"MKT-RUN", "MKT-OTHER"} {
		styleID, err := db.CreateStyle("STYLE-"+market, "", node.ProcessID)
		testutil.MustNoErr(t, err, "create style")
		if i == 0 {
			testutil.MustNoErr(t, db.SetActiveStyle(node.ProcessID, &styleID), "set active style")
		}
		if _, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
			StyleID: styleID, CoreNodeName: "H1", Role: protocol.ClaimRoleProduce,
			SwapMode: protocol.SwapModeTwoRobotPressIndex, PayloadCode: "PART-A", UOPCapacity: 10,
			PairedCoreNode: "H2", InboundSource: "SMN_IN", OutboundDestination: market,
		}); err != nil {
			t.Fatalf("claim: %v", err)
		}
	}
	svc.InvalidateBinNodes()
	watched := svc.WatchedBinNodes()
	for _, m := range []string{"MKT-RUN", "MKT-OTHER"} {
		if !slices.Contains(watched, m) {
			t.Errorf("watch list %v lacks the produce market %s", watched, m)
		}
	}
	if got := svc.BinNodes(a); slices.Contains(got, "MKT-RUN") {
		t.Errorf("station A's own list %v carries the market; only the watch list should", got)
	}
}

// TestBinNodes_TheWatchCarriesTheSpotsAndTheStaging: the watch list carries the
// keep-staged spot, the inbound and outbound staging and the paired positions
// of every live claim of a process on it, across every style (a static superset), for the engine's
// decisions there (ListClaimWatchPlaces names each reader); no station's own
// list carries them.
func TestBinNodes_TheWatchCarriesTheSpotsAndTheStaging(t *testing.T) {
	db, _ := countingDB(t)
	svc, a, _ := binsPlant(t, db)
	all, err := db.ListProcessNodes()
	testutil.MustNoErr(t, err, "list nodes")
	var node *processes.Node
	for i := range all {
		if all[i].CoreNodeName == "H1" {
			node = &all[i]
		}
	}
	if node == nil {
		t.Fatal("no H1")
	}
	styleID, err := db.CreateStyle("STYLE-SPOT", "", node.ProcessID) // not the running style
	testutil.MustNoErr(t, err, "create style")
	id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "H1", Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PART-A", UOPCapacity: 10,
		InboundSource: "SMN_IN", InboundStaging: "SPOT-1", OutboundDestination: "SMN_OUT",
	})
	testutil.MustNoErr(t, err, "claim")
	if _, err := db.DB.Exec(`UPDATE style_node_claims SET keep_staged_node='SPOT-1' WHERE id=?`, id); err != nil {
		t.Fatalf("keep the spot: %v", err)
	}
	// And a second claim's staging, written straight to the row: the cancel's
	// park and a cancelled order's carrier are read there.
	id2, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: "H2", Role: protocol.ClaimRoleConsume,
		SwapMode: protocol.SwapModeTwoRobot, PayloadCode: "PART-B", UOPCapacity: 10,
		InboundSource: "SMN_IN", InboundStaging: "IN-STG", OutboundDestination: "SMN_OUT",
	})
	testutil.MustNoErr(t, err, "claim H2")
	if _, err := db.DB.Exec(`UPDATE style_node_claims SET outbound_staging='OUT-STG', paired_core_node='PAIR-1' WHERE id=?`, id2); err != nil {
		t.Fatalf("outbound staging: %v", err)
	}
	svc.InvalidateBinNodes()
	watched := svc.WatchedBinNodes()
	for _, n := range []string{"SPOT-1", "IN-STG", "OUT-STG", "PAIR-1"} {
		if !slices.Contains(watched, n) {
			t.Errorf("watch list %v lacks %s", watched, n)
		}
	}
	if got := svc.BinNodes(a); slices.Contains(got, "SPOT-1") || slices.Contains(got, "OUT-STG") {
		t.Errorf("station A's own list %v carries a claim's place; only the watch list should", got)
	}
}

// TestBinNodes_TheWatchCarriesEveryProcessNode: a process with no operator
// station is still requested (the API, the level keeper) and decided from the
// bins table, so its nodes are on the watch list; no station's list carries
// them.
func TestBinNodes_TheWatchCarriesEveryProcessNode(t *testing.T) {
	db, _ := countingDB(t)
	svc, a, b := binsPlant(t, db)
	pid, err := db.CreateProcess("LONE-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	if _, err := db.CreateProcessNode(processes.NodeInput{ProcessID: pid, CoreNodeName: "LONE-1", Code: "L1",
		Name: "LONE-1", Sequence: 1, Enabled: true}); err != nil {
		t.Fatalf("create node: %v", err)
	}
	svc.InvalidateBinNodes()
	if watched := svc.WatchedBinNodes(); !slices.Contains(watched, "LONE-1") {
		t.Errorf("watch list %v lacks the stationless process's node LONE-1", watched)
	}
	if slices.Contains(svc.BinNodes(a), "LONE-1") || slices.Contains(svc.BinNodes(b), "LONE-1") {
		t.Error("a station's own list carries another process's node")
	}
}

// TestAssignmentAt_CarriesCoresWords: the group a choice is for and "nothing is short"
// reach the tile as Core said them, under the keys the panel and the rig's driver read.
func TestAssignmentAt_CarriesCoresWords(t *testing.T) {
	t.Parallel()
	groups := []protocol.NodeBinsGroup{{Group: "K", Assignments: []protocol.NodeBinsAssignment{
		{Node: "U1", BinType: "SMALL", Group: "ZONE"},
		{Node: "U2", NoneShort: true},
		{Node: "U3", BinType: "SMALL"},
	}}}
	for node, want := range map[string]string{
		"U1": `{"bin_type":"SMALL","group":"ZONE"}`,
		"U2": `{"bin_type":"","none_short":true}`,
		"U3": `{"bin_type":"SMALL"}`,
	} {
		got, err := json.Marshal(AssignmentAt(groups, node))
		testutil.MustNoErr(t, err, "")
		if string(got) != want {
			t.Errorf("%s: tile assignment %s, want %s", node, got, want)
		}
	}
}
