package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingo/shared/tripvectors"
	"shingoedge/domain"
	"shingoedge/service"
	"shingoedge/store"
	"shingoedge/store/orders"
)

// window_tap_test.go: LOAD, CLEAR and PUSH at a loader's window, whose trip out
// Core makes: what the station asks, what it says of the answer, and what its
// tile reads from the rows it holds.

// tapDoors is every tap that can send the bin off a window, with the part on it
// when tapped.
var tapDoors = []struct {
	name, part string
	tap        func(eng *Engine, nodeID int64) error
}{
	{"CLEAR", "PART-W", func(e *Engine, id int64) error { return e.ClearBin(id, drawn(e, id), "", false, nil) }},
	{"PUSH AS one type", "", func(e *Engine, id int64) error { return e.ClearBin(id, drawn(e, id), "TYPE-A", false, nil) }},
	{"PUSH AS a height", "", func(e *Engine, id int64) error {
		layers := 3
		return e.ClearBin(id, drawn(e, id), "TYPE-B", false, &layers)
	}},
	{"PUSH EMPTY", "", func(e *Engine, id int64) error { return e.PushBin(id, drawn(e, id)) }},
	{"LOAD", "", func(e *Engine, id int64) error {
		return e.LoadBin(id, drawn(e, id), "PART-W", declaredUOP(5), scManifest)
	}},
}

// tapWindow is a stage 2's window, where every tap sends the bin on, at a Core
// that makes the trips (scCore).
func tapWindow(t *testing.T, window string) (*Engine, *scCore, int64) {
	t.Helper()
	return sayingWindow(t, window, func(l *protocol.LoaderInfo) {
		l.TakesBare, l.Payloads = true, []protocol.LoaderPayloadInfo{{PayloadCode: "PART-W"}}
	})
}

// TestTap_TheStationAsksAndFilesNoMove: at every door the station asks Core for
// the trip out, naming its window (LOAD, CLEAR: CoreSends; PUSH: the window and
// the bin), and files no move of its own. The window shows the one Core made.
func TestTap_TheStationAsksAndFilesNoMove(t *testing.T) {
	t.Parallel()
	for i, d := range tapDoors {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			window := "TAP-ASK-" + string(rune('A'+i))
			eng, core, nodeID := tapWindow(t, window)
			core.set(window, true, d.part)

			testutil.MustNoErr(t, d.tap(eng, nodeID), d.name)

			asked := 0
			for _, l := range loadsSent(core) {
				asked++
				if !l.CoreSends || l.NodeName != window {
					t.Errorf("the LOAD asks for %s with core_sends %v, want %s and true", l.NodeName, l.CoreSends, window)
				}
			}
			for _, c := range core.clearsAsked() {
				asked++
				if !c.CoreSends || c.NodeName != window {
					t.Errorf("the CLEAR asks for %s with core_sends %v, want %s and true", c.NodeName, c.CoreSends, window)
				}
			}
			for _, p := range core.pushes {
				asked++
				if p.NodeName != window || p.BinID != 77 {
					t.Errorf("the PUSH names bin %d at %q, want 77 at %s", p.BinID, p.NodeName, window)
				}
			}
			if asked != 1 {
				t.Errorf("asks to Core = %d, want the tap's one", asked)
			}
			if own := findOutboxByType(t, eng.db, protocol.TypeOrderRequest); len(own) != 0 {
				t.Errorf("orders the station sent = %d, want 0: Core makes the trip", len(own))
			}
			trips := scMovesFrom(t, eng.db, window)
			if len(trips) != 1 {
				t.Fatalf("trips out of %s = %d, want Core's one", window, len(trips))
			}
			rt, err := eng.db.GetProcessNodeRuntime(nodeID)
			testutil.MustNoErr(t, err, "read runtime")
			if rt.ActiveOrderID == nil || *rt.ActiveOrderID != trips[0].ID {
				t.Errorf("the window's order = %v, want the trip %d", rt.ActiveOrderID, trips[0].ID)
			}
		})
	}
}

// TestTap_ACoreThatAnswersNoTripAndNoReasonIsOlder: an answer with neither a
// trip nor a reason is an older Core's, which left the move to the station. The
// tap stood, and the person reads that nothing takes the bin away.
func TestTap_ACoreThatAnswersNoTripAndNoReasonIsOlder(t *testing.T) {
	t.Parallel()
	const older = "Core is older than this station and sends no bins from TAP-OLD: it stays there until it is moved by hand"
	want := map[string]string{"LOAD": "bin loaded, but " + older, "PUSH EMPTY": older}
	for _, d := range tapDoors {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			eng, _, nodeID := tapWindow(t, "TAP-OLD")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "bin_id": 77, "payload_code": "PART-W",
					"uop_remaining": 5, "sent_order": "", "no_trip": ""})
			}))
			t.Cleanup(srv.Close)
			bridgeCore(t, eng, srv.URL)
			holdActableBins(t, eng, protocol.NodeBinsRow{Node: "TAP-OLD", Occupied: true, BinID: 77, PayloadCode: d.part})

			err := d.tap(eng, nodeID)

			w := want[d.name]
			if w == "" {
				w = "bin cleared, but " + older
			}
			var said *TripError
			if !errors.As(err, &said) || said.Error() != w || !said.Warn {
				t.Errorf("%s = %v, want a warning %q", d.name, err, w)
			}
		})
	}
}

// TestPush_AfterARestartMakesTheTrip: a bin whose trip was never made, seen by a
// station that has just started and remembers no tap. The tile says it has none,
// from the rows, and PUSH makes it; the tile then says nothing, and a second
// PUSH is answered with the same trip.
func TestPush_AfterARestartMakesTheTrip(t *testing.T) {
	t.Parallel()
	const window = "SC-RST-W1"
	_, db, core, _, nodeID := scLoaderEngine(t, window)
	core.setCount(window, true, "PART-SC", 40) // loaded, and no trip came of it

	eng := testEngine(t, db)
	bridgeCore(t, eng, core.srv.URL)
	core.bind(t, eng)

	if !tileOwesTrip(t, eng, db, window) {
		t.Fatal("the tile of a full with no trip out says nothing")
	}
	for _, tap := range []string{"PUSH", "a second PUSH"} {
		testutil.MustNoErr(t, eng.PushBin(nodeID, drawn(eng, nodeID)), tap)
		if trips := scMovesFrom(t, db, window); len(trips) != 1 || trips[0].DeliveryNode != "FG-MARKET" {
			t.Fatalf("after %s: trips out of %s = %+v, want one to FG-MARKET", tap, window, trips)
		}
		if tileOwesTrip(t, eng, db, window) {
			t.Errorf("after %s the tile still says the bin has no trip out", tap)
		}
	}
}

// tileOwesTrip is trip_owed of window's tile as the board's view is stamped,
// with every live order the station holds on it.
func tileOwesTrip(t *testing.T, eng *Engine, db *store.DB, window string) bool {
	t.Helper()
	live, err := db.ListActiveOrders()
	testutil.MustNoErr(t, err, "live orders")
	return stampedTile(eng, window, eng.LocalNodeBins().Rows[window], live).TripOwed
}

// stampedTile is the loader's part of window's tile, stamped from row and live.
func stampedTile(eng *Engine, window string, row protocol.NodeBinsRow, live []orders.Order) *domain.TileLoader {
	eng.stationService.SetLoaderResolver(stationLoaderResolver{eng})
	view := &domain.OperatorStationView{Nodes: []domain.StationNodeView{{Orders: live, Loader: &domain.TileLoader{}}}}
	view.Nodes[0].Node.CoreNodeName = window
	eng.stationService.StampBins(view, service.BoardBinsFromCopy(map[string]protocol.NodeBinsRow{window: row}), true, nil)
	return view.Nodes[0].Loader
}

// vectorLoader is a row's window as Core's loader list says it.
func vectorLoader(w protocol.LoaderWindow) protocol.LoaderInfo {
	l := sharedLoaderInfo(w.Name, string(w.Role), "operator", "PART-V", 0, 0)
	l.InboundSource, l.OutboundDest = "", w.Outbound
	l.TakesBare, l.PulledDirectly = w.TakesBare, w.PulledDirectly
	if w.Home {
		l.Layout = string(domain.LayoutDedicatedPositions)
		l.Positions = []protocol.LoaderPosition{{CoreNodeName: w.Name, PayloadCode: "PART-V"}}
	}
	return l
}

// TestLoaderWindow_IsCoresReading: the station reads a window's setup off Core's
// loader list as Core reads it off its rows, so the one rule answers both alike.
func TestLoaderWindow_IsCoresReading(t *testing.T) {
	t.Parallel()
	for _, r := range tripvectors.Rows {
		eng := testEngine(t, testEngineDB(t))
		seedCoreLoader(t, eng, vectorLoader(r.Window))
		l, err := eng.loaders().LoaderForNode(tripvectors.Window)
		if err != nil || l == nil {
			t.Errorf("%s: no loader at the window: %v", r.Name, err)
			continue
		}
		if got := l.Window(tripvectors.Window); got != r.Window {
			t.Errorf("%s: read as %+v, want %+v", r.Name, got, r.Window)
		}
	}
}

// TestTile_ACartWithNoTripIsReadFromTheRows: a tile says its bin has no trip out
// exactly where the rule says it owes one and no live order is taking it, and it
// knows from the rows alone.
func TestTile_ACartWithNoTripIsReadFromTheRows(t *testing.T) {
	t.Parallel()
	const window = tripvectors.Window
	other := int64(9)
	mine := int64(77)
	trip := func(set func(*orders.Order)) orders.Order {
		o := orders.Order{OrderType: protocol.OrderTypeMove, Status: protocol.StatusQueued, SourceNode: window, DeliveryNode: tripvectors.Market}
		set(&o)
		return o
	}
	live := []struct {
		name  string
		order orders.Order
		takes bool // the order takes this bin, so nothing is owed
	}{
		{"its trip, queued", trip(func(o *orders.Order) {}), true},
		{"its trip, naming it", trip(func(o *orders.Order) { o.BinID = &mine }), true},
		{"its trip, a robot on the way", trip(func(o *orders.Order) { o.Status = protocol.StatusInTransit }), true},
		{"the last bin's trip, naming it", trip(func(o *orders.Order) { o.BinID = &other }), false},
		{"the last bin's trip, at a lane gate", trip(func(o *orders.Order) { o.Status, o.LaneHeld = protocol.StatusStaged, true }), false},
		{"a trip that has left the window", trip(func(o *orders.Order) { o.Departed = true }), false},
		{"its last trip, delivered and not confirmed", trip(func(o *orders.Order) { o.BinID, o.Status = &mine, protocol.StatusDelivered }), false},
		{"an ended trip", trip(func(o *orders.Order) { o.Status = protocol.StatusSkipped }), false},
		{"an order coming in", trip(func(o *orders.Order) { o.SourceNode, o.DeliveryNode = "SOMEWHERE", window }), false},
	}
	for _, r := range tripvectors.Rows {
		eng := testEngine(t, testEngineDB(t))
		seedCoreLoader(t, eng, vectorLoader(r.Window))
		row := protocol.NodeBinsRow{Node: window, State: protocol.BinsStateOccupied, Occupied: true, BinID: mine, Bare: r.Cart.Bare}
		if r.Cart.Loaded {
			row.PayloadCode = "PART-V"
		}
		if got, want := stampedTile(eng, window, row, nil).TripOwed, r.To != ""; got != want {
			t.Errorf("%s, no order: trip_owed %v, want %v", r.Name, got, want)
		}
		if r.To == "" {
			continue
		}
		for _, l := range live {
			if got := stampedTile(eng, window, row, []orders.Order{l.order}).TripOwed; got == l.takes {
				t.Errorf("%s, %s: trip_owed %v, want %v", r.Name, l.name, got, !l.takes)
			}
		}
		if stampedTile(eng, window, protocol.NodeBinsRow{Node: window, State: protocol.BinsStateEmpty}, nil).TripOwed {
			t.Errorf("%s: an empty window owes a trip", r.Name)
		}
	}
}

// TestTile_TheLastBinsTripIsNotTheNextOnes: a trip Core made names no bin when
// the station hears of it. Once a robot has lifted the bin off the window, the
// next bin there is told from it: the tile says that one has no trip, and
// offers PUSH, while the first is still on its way. A lift elsewhere, and a
// move that names its own bin, are left as they are.
func TestTile_TheLastBinsTripIsNotTheNextOnes(t *testing.T) {
	t.Parallel()
	const window = tripvectors.Window
	eng := testEngine(t, testEngineDB(t))
	seedCoreLoader(t, eng, vectorLoader(protocol.LoaderWindow{Name: window, Role: protocol.ClaimRoleProduce, Outbound: tripvectors.Market}))
	_, err := orders.UpsertProjection(eng.db.DB, orders.ProjectionRow{UUID: "TRIP-9", OrderType: protocol.OrderTypeMove,
		Status: string(protocol.StatusInTransit), SourceNode: window, DeliveryNode: tripvectors.Market, Quantity: 1})
	testutil.MustNoErr(t, err, "the trip Core made for bin 9")
	next := protocol.NodeBinsRow{Node: window, State: protocol.BinsStateOccupied, Occupied: true, BinID: 77, PayloadCode: "PART-V"}
	offers := func() bool {
		live, err := eng.db.ListOrders()
		testutil.MustNoErr(t, err, "the window's orders")
		return stampedTile(eng, window, next, live).TripOwed
	}

	eng.HandleBinPickedUp("TRIP-9", 9, "SOMEWHERE")
	if offers() {
		t.Errorf("no bin was lifted off %s, and its tile offers PUSH beside a live trip", window)
	}
	eng.HandleBinPickedUp("TRIP-9", 9, window)
	if !offers() {
		t.Errorf("bin 9 is lifted and bin 77 stands at %s with no trip: the tile offers no PUSH", window)
	}
	eng.HandleBinPickedUp("TRIP-9", 77, window)
	if !offers() {
		t.Errorf("the trip names bin 9 from its lift: a second word moved it to bin 77")
	}
}

// TestPush_SaysWhyThereIsNothingToSend: a PUSH of a bin that owes no trip is not
// refused and makes none: the person reads why. The board warns only where the
// setup is what stops the bin.
func TestPush_SaysWhyThereIsNothingToSend(t *testing.T) {
	t.Parallel()
	for i, r := range tripvectors.Rows {
		if r.None == "" || r.Cart.Bare {
			continue // scCore's bins are not bare
		}
		eng := testEngine(t, testEngineDB(t))
		core := newSCCore(t)
		bridgeCore(t, eng, core.srv.URL)
		core.bind(t, eng)
		nodeID := coreUnloaderWindow(t, eng, tripvectors.Window, vectorLoader(r.Window))
		part := ""
		if r.Cart.Loaded {
			part = "PART-V"
		}
		core.set(tripvectors.Window, true, part)

		err := eng.PushBin(nodeID, drawn(eng, nodeID))

		var said *TripError
		if !errors.As(err, &said) || said.Error() != r.None.Say(tripvectors.Window) || said.Warn != r.None.Told() {
			t.Errorf("row %d, %s: PUSH = %v, want %q (a warning: %v)", i, r.Name, err, r.None.Say(tripvectors.Window), r.None.Told())
		}
		if trips := scMovesFrom(t, eng.db, tripvectors.Window); len(trips) != 0 {
			t.Errorf("%s: PUSH made %d trips, want none", r.Name, len(trips))
		}
	}
}

// TestTap_ItsAnswerDoesTheSameWheneverItComes: what the station does with Core's
// yes to a LOAD, a CLEAR or a PUSH (the seat, the bin's identity, the refusal a
// LOAD ends, the window's trip, the next pull) is the same when it comes inside
// the tap's wait, after it, and to a station started since, which reads the
// press back off its log. A Core that takes no press from the log gets one that
// expires, and its answer does the same after the wait.
func TestTap_ItsAnswerDoesTheSameWheneverItComes(t *testing.T) {
	t.Parallel()
	stageTwo := func(t *testing.T, window, part string) (*Engine, *scCore, int64) {
		eng, core, id := tapWindow(t, window)
		core.set(window, true, part)
		return eng, core, id
	}
	pulling := func(t *testing.T, window, part string) (*Engine, *scCore, int64) {
		f := newUGFixture(t, window)
		f.asks.hold.Store(true) // its pulls stay on the outbox, to be counted
		f.core.set(f.nCore, true, part)
		return f.eng, f.core, f.n
	}
	for i, d := range []struct {
		name, part string
		world      func(t *testing.T, window, part string) (*Engine, *scCore, int64)
		tap        func(e *Engine, id int64) error
		want       string
	}{
		{"LOAD", "", stageTwo, tapDoors[4].tap,
			"bin 77 epoch 3 count 40, holds PART-W known, refused false, trip true, pulls 0"},
		{"CLEAR", "PART-W", stageTwo, tapDoors[0].tap,
			"bin 77 epoch 4 count 0, holds \"\" known, refused true, trip true, pulls 0"},
		{"PUSH EMPTY", "", stageTwo, tapDoors[3].tap,
			"bin 77 epoch 2 count 12, holds PART-OLD known, refused true, trip true, pulls 0"},
		{"CLEAR where Core brings the next", "PART-UG", pulling, tapDoors[0].tap,
			"bin 77 epoch 4 count 0, holds \"\" known, refused true, trip true, pulls 1"},
		{"PUSH EMPTY where Core brings the next", "", pulling, tapDoors[3].tap,
			"bin 77 epoch 2 count 12, holds PART-OLD known, refused true, trip true, pulls 1"},
	} {
		for when, late := range map[string]bool{"inside the wait": false, "after it": true, "after a restart": true,
			"after it, from an older Core": true} {
			t.Run(d.name+", "+when, func(t *testing.T) {
				t.Parallel()
				eng, core, nodeID := d.world(t, fmt.Sprintf("TAP-WHEN-%d", i), d.part)
				node, err := eng.db.GetProcessNode(nodeID)
				testutil.MustNoErr(t, err, "the window's node")
				bin := int64(77)
				testutil.MustNoErr(t, eng.db.SetProcessNodeRuntimeWithBinAndEpoch(nodeID, nil, &bin, 2, 12), "the seat's bin")
				eng.recordLinesideCarrier(nodeID, node.CoreNodeName, domain.KnownCarrier("PART-OLD"), domain.CarrierFromLanding)
				testutil.MustNoErr(t, eng.db.OpenSupplyRefusal(node.CoreNodeName, "PART-W", "op"), "the part refused")
				coreTakesPresses(eng, when != "after it, from an older Core")

				if late {
					// The wait runs out with no answer in.
					eng.asks.mu.Lock()
					eng.asks.waitClock = waitRunOut{clock.Real()}
					eng.asks.mu.Unlock()
				}
				err = d.tap(eng, nodeID)
				if late != errors.Is(err, ErrAskPending) || (!late && err != nil) {
					t.Fatalf("the tap = %v, pending wanted %v", err, late)
				}
				if when == "after a restart" {
					eng = testEngine(t, eng.db)
					bridgeCore(t, eng, core.srv.URL)
					coreAnswersToo(eng, protocol.AskLoaderRetrieve)
					coreTakesPresses(eng, true)
					core.bind(t, eng)
				}
				if late {
					bridgeAsks(t, eng, core.srv.Client(), core.srv.URL)
				}
				if got := windowSays(t, eng, nodeID, node.CoreNodeName); got != d.want {
					t.Errorf("the station holds\n %s\nwant\n %s", got, d.want)
				}
			})
		}
	}
}

// windowSays is what a tap's answer leaves at the station for the window: its
// seat, the bin's identity, whether a part is refused, whether its order is Core's
// trip out, and the pulls asked for.
func windowSays(t *testing.T, eng *Engine, nodeID int64, window string) string {
	t.Helper()
	rt, err := eng.db.GetProcessNodeRuntime(nodeID)
	testutil.MustNoErr(t, err, "read the seat")
	refusals, err := eng.db.ListOpenSupplyRefusals()
	testutil.MustNoErr(t, err, "read the refusals")
	bin, trip := int64(0), false
	if rt.ActiveBinID != nil {
		bin = *rt.ActiveBinID
	}
	for _, o := range scMovesFrom(t, eng.db, window) {
		trip = trip || (rt.ActiveOrderID != nil && *rt.ActiveOrderID == o.ID)
	}
	holds, known := rt.LinesidePayloadCode, "assumed"
	if rt.LinesidePayloadKnown {
		known = "known"
	}
	if holds == "" {
		holds = `""`
	}
	return fmt.Sprintf("bin %d epoch %d count %d, holds %s %s, refused %v, trip %v, pulls %d", bin, rt.ActiveBinEpoch,
		rt.RemainingUOPCached, holds, known, len(refusals) > 0, trip,
		len(asksOnOutbox[protocol.LoaderRetrieveRequest](t, eng, protocol.AskLoaderRetrieve)))
}
