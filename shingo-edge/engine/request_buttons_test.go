package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/outbox"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store"
	"shingoedge/store/catalog"
	"shingoedge/store/messaging"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// ONE ANSWER PER LINE STATE. Every request button of both roles asks the same
// questions of a line before it plans anything (guardLineRequest), so for each
// state a line can be in, the material request on a consume line and the
// produce request and the empty-bin request on a produce line give the same
// answer: the same refusal in the same words, or the same orders with the same
// number of Core round trips. Material handling is circular: only what the bin
// carries differs, a full to a consume line and an empty to a produce line.

// buttonWorld is one line, Core answering node-bins from occ, with every call
// to Core counted.
type buttonWorld struct {
	t     *testing.T
	eng   *Engine
	db    *store.DB
	role  protocol.ClaimRole
	mode  protocol.SwapMode
	node  int64
	mu    sync.Mutex
	occ   map[string]bool
	calls atomic.Int32
}

// buttonAnswer is what one press of a button did: refused with a sentence, or
// made orders, and the Core round trips it took.
type buttonAnswer struct {
	refused string
	legs    int // swap legs
	toLine  int // plain orders bound for the line
	toDeck  int // plain orders bound for a press's paired position
	trips   int // Core round trips
}

func (w *buttonWorld) occupied(names ...string) {
	w.mu.Lock()
	for _, n := range names {
		w.occ[n] = true
	}
	w.mu.Unlock()
	w.push()
}

func (w *buttonWorld) bare(names ...string) {
	w.mu.Lock()
	for _, n := range names {
		w.occ[n] = false
	}
	w.mu.Unlock()
	w.push()
}

// push holds occ as the engine's bins table, as Core's bins push would after
// the change: the REQUEST reads it there (site 11 of the reads).
func (w *buttonWorld) push() {
	w.t.Helper()
	if w.eng == nil {
		return
	}
	holdPlaces(w.t, w.eng, func(n string) (protocol.NodeBinInfo, bool) {
		w.mu.Lock()
		defer w.mu.Unlock()
		return censusCarrier(w.role, n, w.occ[n]), true
	})
}

// serveCore points the engine at a Core stub that answers node-bins from occ.
func (w *buttonWorld) serveCore() {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.calls.Add(1)
		out := []protocol.NodeBinInfo{}
		if r.URL.Path == "/api/telemetry/node-bins" {
			w.mu.Lock()
			for _, n := range strings.Split(r.URL.Query().Get("nodes"), ",") {
				if n != "" {
					out = append(out, protocol.NodeBinInfo{NodeName: n, Occupied: w.occ[n]})
				}
			}
			w.mu.Unlock()
		}
		_ = json.NewEncoder(rw).Encode(out)
	}))
	w.t.Cleanup(srv.Close)
	bridgeCore(w.t, w.eng, srv.URL)
	w.push()
}

// newButtonWorld is a census line of the role and mode, its line and a press's
// paired position holding a bin.
func newButtonWorld(t *testing.T, role protocol.ClaimRole, mode protocol.SwapMode) *buttonWorld {
	t.Helper()
	eng, db, nodeID := seedCensusCell(t, role, mode, 30)
	eng.wireEventHandlers()
	w := &buttonWorld{t: t, eng: eng, db: db, role: role, mode: mode, node: nodeID, occ: map[string]bool{}}
	w.occupied(ksLine, censusDeck)
	w.serveCore()
	return w
}

// request is the role's own request button, used to put the line in a state.
func (w *buttonWorld) request() {
	w.t.Helper()
	var err error
	if w.role == protocol.ClaimRoleProduce {
		_, err = w.eng.RequestProduceSwap(w.node, 0)
	} else {
		_, err = w.eng.RequestNodeMaterial(w.node, 1)
	}
	testutil.MustNoErr(w.t, err, "the request that sets the state")
}

// lastOrder is the newest order of any process node.
func (w *buttonWorld) lastOrder() int64 {
	w.t.Helper()
	var id int64
	testutil.MustNoErr(w.t, w.db.DB.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM orders`).Scan(&id), "last order")
	return id
}

func (w *buttonWorld) setStatus(id int64, s protocol.Status) {
	w.t.Helper()
	testutil.MustNoErr(w.t, w.db.UpdateOrderStatus(id, string(s)), "order status")
}

// taken is Core's word on every live order of the line: taken, and waiting for a
// bin or a robot.
func (w *buttonWorld) taken() {
	w.t.Helper()
	for _, o := range w.live() {
		w.setStatus(o.ID, protocol.StatusQueued)
	}
}

// live is the line's live orders, oldest first.
func (w *buttonWorld) live() []domain.Order {
	w.t.Helper()
	rows, err := w.db.ListActiveOrdersByProcessNode(w.node)
	testutil.MustNoErr(w.t, err, "the line's orders")
	return rows
}

// card is the line's tile as its station's view carries it.
func (w *buttonWorld) card() domain.StationNodeView {
	w.t.Helper()
	node, err := w.db.GetProcessNode(w.node)
	testutil.MustNoErr(w.t, err, "the line")
	if node.OperatorStationID == nil {
		sid, err := w.db.CreateOperatorStation(stations.Input{ProcessID: node.ProcessID, Name: "CARD-" + node.Name})
		testutil.MustNoErr(w.t, err, "station")
		_, err = w.db.DB.Exec(`UPDATE process_nodes SET operator_station_id = ? WHERE id = ?`, sid, w.node)
		testutil.MustNoErr(w.t, err, "seat the line")
		processes.BumpNodeGeneration()
		node.OperatorStationID = &sid
	}
	view, err := w.eng.stationService.BuildView(context.Background(), *node.OperatorStationID)
	testutil.MustNoErr(w.t, err, "the station's view")
	for _, n := range view.Nodes {
		if n.Node.ID == w.node {
			return n
		}
	}
	w.t.Fatalf("the station's view carries no tile of node %d", w.node)
	return domain.StationNodeView{}
}

// press presses the door's button once and reads what it did.
func (w *buttonWorld) press(door string) buttonAnswer {
	w.t.Helper()
	before := w.lastOrder()
	w.calls.Store(0)
	var err error
	switch door {
	case doorMaterial:
		_, err = w.eng.RequestNodeMaterial(w.node, 1)
	case doorProduce:
		_, err = w.eng.RequestProduceSwap(w.node, 0)
	case doorEmptyBin:
		_, err = w.eng.RequestEmptyBin(w.node, ksPart, nil)
	}
	got := buttonAnswer{trips: int(w.calls.Load())}
	if err != nil {
		got.refused = err.Error()
	}
	all, lerr := w.db.ListOrders()
	testutil.MustNoErr(w.t, lerr, "orders")
	for _, o := range all {
		switch {
		case o.ID <= before:
		case o.OrderType == orders.TypeComplex:
			got.legs++
		case o.DeliveryNode == censusDeck:
			got.toDeck++
		default:
			got.toLine++
		}
	}
	// No correction for the consume door: its dry-source guard reads Core's
	// feed (D2.5) and makes no trip, so the roles' trips agree as they stand.
	return got
}

// siblingNode is a process node of another process on the line's own core node,
// with the same claim: a second station sharing one physical position.
func (w *buttonWorld) siblingNode() int64 {
	w.t.Helper()
	db := w.db
	proc, err := db.CreateProcess("SIBLING-PROC", "", "", "", false)
	testutil.MustNoErr(w.t, err, "sibling process")
	sib, err := db.CreateProcessNode(processes.NodeInput{
		ProcessID: proc, CoreNodeName: ksLine, Code: "SIB", Name: ksLine + "-2", Sequence: 1, Enabled: true,
	})
	testutil.MustNoErr(w.t, err, "sibling node")
	style, err := db.CreateStyle("SIBLING-STYLE", "", proc)
	testutil.MustNoErr(w.t, err, "sibling style")
	testutil.MustNoErr(w.t, db.SetActiveStyle(proc, &style), "sibling active style")
	in := processes.NodeClaimInput{
		StyleID: style, CoreNodeName: ksLine, Role: w.role, SwapMode: w.mode, PayloadCode: ksPart,
		UOPCapacity: 40, InboundSource: ksMarket, InboundStaging: ksSpot, OutboundDestination: ksDest,
	}
	switch w.mode {
	case protocol.SwapModeSingleRobot:
		in.OutboundStaging = "KS-OUT"
	case protocol.SwapModeTwoRobotPressIndex:
		in.PairedCoreNode = censusDeck
	}
	_, err = db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	testutil.MustNoErr(w.t, err, "sibling claim")
	return sib
}

// siblingSwap is the sibling's own REQUEST at the line, its orders at status.
func (w *buttonWorld) siblingSwap(status protocol.Status) {
	w.t.Helper()
	line := w.node
	w.node = w.siblingNode()
	w.request()
	for _, o := range w.live() {
		w.setStatus(o.ID, status)
	}
	w.node = line
}

// sibling is a bin on its way to the line for the sibling: its order.
func (w *buttonWorld) sibling() int64 {
	w.t.Helper()
	db, sib := w.db, w.siblingNode()
	id, err := db.CreateOrder("uuid-sibling", orders.TypeRetrieve, &sib, w.role == protocol.ClaimRoleProduce, 1,
		ksLine, "", ksMarket, protocol.Height{}, false, ksPart, "", "")
	testutil.MustNoErr(w.t, err, "the sibling's bin")
	w.setStatus(id, protocol.StatusInTransit)
	return id
}

// newChangeoverWorld is a two_robot process mid-changeover, FROM to TO: line X
// is in both styles (its swap is the changeover's), line Y is new in TO (the
// changeover delivers its first bin). The world's line is X; a state moves it.
func newChangeoverWorld(t *testing.T, role protocol.ClaimRole) (w *buttonWorld, x, y, proc, to int64) {
	t.Helper()
	db := testEngineDB(t)
	eng := testEngine(t, db)
	eng.logFn = func(string, ...any) {}
	eng.wireEventHandlers()
	proc, err := db.CreateProcess("EX-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "process")
	x, err = db.CreateProcessNode(processes.NodeInput{ProcessID: proc, CoreNodeName: "EX-X", Code: "X", Name: "EX-X", Sequence: 1, Enabled: true})
	testutil.MustNoErr(t, err, "X")
	y, err = db.CreateProcessNode(processes.NodeInput{ProcessID: proc, CoreNodeName: "EX-Y", Code: "Y", Name: "EX-Y", Sequence: 2, Enabled: true})
	testutil.MustNoErr(t, err, "Y")
	from, err := db.CreateStyle("EX-FROM", "", proc)
	testutil.MustNoErr(t, err, "from")
	to, err = db.CreateStyle("EX-TO", "", proc)
	testutil.MustNoErr(t, err, "to")
	testutil.MustNoErr(t, db.SetActiveStyle(proc, &from), "active style")
	claim := func(style int64, node, part string) int64 {
		id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, processes.NodeClaimInput{
			StyleID: style, CoreNodeName: node, Role: role, SwapMode: protocol.SwapModeTwoRobot,
			PayloadCode: part, UOPCapacity: 40, InboundSource: "EX-MKT", InboundStaging: node + "-STG",
			OutboundDestination: "EX-DEST",
		})
		testutil.MustNoErr(t, err, "claim")
		return id
	}
	fx := claim(from, "EX-X", "P-OLD")
	claim(to, "EX-X", "P-NEW")
	ty := claim(to, "EX-Y", "P-NEW")
	for _, n := range []struct{ id, claim int64 }{{x, fx}, {y, ty}} {
		_, err := db.EnsureProcessNodeRuntime(n.id)
		testutil.MustNoErr(t, err, "runtime")
		testutil.MustNoErr(t, db.SetProcessNodeRuntime(n.id, &n.claim, 30), "runtime claim")
	}
	w = &buttonWorld{t: t, eng: eng, db: db, role: role, mode: protocol.SwapModeTwoRobot, node: x, occ: map[string]bool{}}
	w.occupied("EX-X")
	w.serveCore()
	_, err = eng.StartProcessChangeover(proc, to, "test", "")
	testutil.MustNoErr(t, err, "changeover start")
	return w, x, y, proc, to
}

func (w *buttonWorld) finishOrdersOf(node int64) {
	w.t.Helper()
	_, err := w.db.DB.Exec(`UPDATE orders SET status = 'confirmed' WHERE process_node_id = ?`, node)
	testutil.MustNoErr(w.t, err, "the node's orders done")
}

// lineState is one state a line can be in, made the same way for both roles.
type lineState struct {
	name  string
	modes []protocol.SwapMode
	// world builds the state and returns the line to press at.
	world func(t *testing.T, role protocol.ClaimRole, mode protocol.SwapMode) *buttonWorld
	// want is the answer every button gives; legs -1 means one swap of the mode.
	want buttonAnswer
}

const (
	swapBusy    = "a swap is already in progress — wait for it to finish"
	armed       = "A changeover to EX-TO is armed on this process — cancel it to request EX-FROM material."
	sent        = "request already sent"
	onItsWay    = "order 1 is already bringing a bin to KS-LINE — wait for it to land"
	noClaimText = "has no active claim"
)

func lineStates() []lineState {
	all := protocol.ConfigurableSwapModes()
	tr := []protocol.SwapMode{protocol.SwapModeTwoRobot}
	seq := []protocol.SwapMode{protocol.SwapModeSequential}
	pairs := []protocol.SwapMode{protocol.SwapModeTwoRobot, protocol.SwapModeTwoRobotPressIndex}
	// The modes whose first order brings the line its bin; an index swap's second
	// does, and a sequential removal brings none.
	firstBrings := []protocol.SwapMode{protocol.SwapModeSingleRobot, protocol.SwapModeTwoRobot}
	index := []protocol.SwapMode{protocol.SwapModeTwoRobotPressIndex}
	cell := func(setup func(w *buttonWorld)) func(*testing.T, protocol.ClaimRole, protocol.SwapMode) *buttonWorld {
		return func(t *testing.T, role protocol.ClaimRole, mode protocol.SwapMode) *buttonWorld {
			w := newButtonWorld(t, role, mode)
			setup(w)
			return w
		}
	}
	changeover := func(setup func(w *buttonWorld, x, y, proc, to int64)) func(*testing.T, protocol.ClaimRole, protocol.SwapMode) *buttonWorld {
		return func(t *testing.T, role protocol.ClaimRole, _ protocol.SwapMode) *buttonWorld {
			w, x, y, proc, to := newChangeoverWorld(t, role)
			setup(w, x, y, proc, to)
			return w
		}
	}
	swap := buttonAnswer{legs: -1, trips: requestTrips}
	return []lineState{
		{"the line holds a bin, nothing on its way", all, cell(func(*buttonWorld) {}), swap},
		{"the line is bare, nothing on its way", all, cell(func(w *buttonWorld) { w.bare(ksLine) }), swap},

		// A changeover armed on the process.
		{"changeover armed, the line's own changeover leg in flight", tr,
			changeover(func(*buttonWorld, int64, int64, int64, int64) {}), buttonAnswer{refused: armed}},
		{"changeover armed, the line's own changeover legs done", tr,
			changeover(func(w *buttonWorld, x, _, _, _ int64) { w.finishOrdersOf(x) }), buttonAnswer{refused: armed}},
		{"changeover armed, a line new in the incoming style, its delivery in flight", tr,
			changeover(func(w *buttonWorld, _, y, _, _ int64) {
				w.node = y
				w.taken()
			}), buttonAnswer{refused: "node EX-Y: " + swapBusy}},
		{"changeover armed, a line new in the incoming style, Core has not taken its delivery", tr,
			changeover(func(w *buttonWorld, _, y, _, _ int64) { w.node = y }),
			buttonAnswer{refused: "EX-Y: " + sent}},
		{"changeover armed, a line new in the incoming style, its delivery landed and confirmed", tr,
			changeover(func(w *buttonWorld, _, y, _, _ int64) {
				w.node = y
				w.finishOrdersOf(y)
				w.occupied("EX-Y")
			}), buttonAnswer{legs: 2, trips: requestTrips}},
		{"changeover armed, the style flipped by hand, the line's changeover legs done", tr,
			changeover(func(w *buttonWorld, x, _, proc, to int64) {
				w.finishOrdersOf(x)
				testutil.MustNoErr(w.t, w.db.SetActiveStyle(proc, &to), "style flip")
			}), buttonAnswer{legs: 2, trips: requestTrips}},
		{"a process node with no claim", all, func(t *testing.T, role protocol.ClaimRole, mode protocol.SwapMode) *buttonWorld {
			w := newButtonWorld(t, role, mode)
			procID, err := w.db.CreateProcess("BARE-PROC", "", "", "", false)
			testutil.MustNoErr(t, err, "process")
			w.node, err = w.db.CreateProcessNode(processes.NodeInput{
				ProcessID: procID, CoreNodeName: "NO-CLAIM", Code: "NC", Name: "NO-CLAIM", Sequence: 1, Enabled: true,
			})
			testutil.MustNoErr(t, err, "node")
			return w
		}, buttonAnswer{refused: "node NO-CLAIM " + noClaimText}},

		// The line's own orders.
		{"the line's own swap sent, Core has not taken it", all, cell(func(w *buttonWorld) { w.request() }),
			buttonAnswer{refused: "KS-LINE: " + sent}},
		{"the line's own swap sent, Core has taken one leg of the pair", pairs, cell(func(w *buttonWorld) {
			w.request()
			w.setStatus(w.live()[0].ID, protocol.StatusQueued)
		}), buttonAnswer{refused: "KS-LINE: " + sent}},
		// A cancelled changeover leaves the swap's orders and clears the line's slots.
		{"the line's own swap, its slots cleared, Core has taken the leg that brings a bin", pairs, cell(func(w *buttonWorld) {
			w.request()
			for _, o := range w.live() {
				if w.eng.orderPlacesBinAtAny(&o, []string{ksLine}) {
					w.setStatus(o.ID, protocol.StatusQueued)
				}
			}
			testutil.MustNoErr(w.t, w.db.UpdateProcessNodeRuntimeOrders(w.node, nil, nil), "clear the slots")
		}), buttonAnswer{refused: "KS-LINE: " + sent}},
		{"the line's own swap working it", all, cell(func(w *buttonWorld) {
			w.request()
			w.taken()
		}), buttonAnswer{refused: "node KS-LINE: " + swapBusy}},
		{"the line's own swap sent to the bare line, Core has not taken it", all, cell(func(w *buttonWorld) {
			w.bare(ksLine)
			w.request()
		}), buttonAnswer{refused: "KS-LINE: " + sent}},
		{"the line's own swap on its way to the bare line", all, cell(func(w *buttonWorld) {
			w.bare(ksLine)
			w.request()
			w.taken()
		}), buttonAnswer{refused: "node KS-LINE: " + swapBusy}},
		{"the line's own swap delivered to the bare line, not confirmed", all, cell(func(w *buttonWorld) {
			w.bare(ksLine)
			w.request()
			w.taken()
			w.setStatus(w.lastOrder(), protocol.StatusDelivered)
			w.occupied(ksLine)
		}), buttonAnswer{refused: "node KS-LINE: " + swapBusy}},

		// Another station on the same line.
		{"another station's bin on its way to the bare line", all, cell(func(w *buttonWorld) {
			w.bare(ksLine)
			w.sibling()
		}), buttonAnswer{refused: "node KS-LINE: " + onItsWay}},
		{"another station's bin sent to the bare line, Core has not taken it", all, cell(func(w *buttonWorld) {
			w.bare(ksLine)
			w.setStatus(w.sibling(), protocol.StatusSubmitted)
		}), buttonAnswer{refused: "KS-LINE: " + sent}},
		// Its swap brings one too, whatever node the swap ends at.
		{"another station's swap bringing the line a bin", firstBrings, cell(func(w *buttonWorld) {
			w.siblingSwap(protocol.StatusInTransit)
		}), buttonAnswer{refused: "node KS-LINE: " + onItsWay}},
		{"another station's index swap bringing the line a bin", index, cell(func(w *buttonWorld) {
			w.siblingSwap(protocol.StatusInTransit)
		}), buttonAnswer{refused: "node KS-LINE: " + strings.Replace(onItsWay, "order 1", "order 2", 1)}},
		{"another station's swap sent, Core has not taken it", append(firstBrings, index...), cell(func(w *buttonWorld) {
			w.siblingSwap(protocol.StatusSubmitted)
		}), buttonAnswer{refused: "KS-LINE: " + sent}},
		{"another station's bin delivered, not confirmed", all, cell(func(w *buttonWorld) {
			w.setStatus(w.sibling(), protocol.StatusDelivered)
		}), swap},

		// A sequential line's own swap.
		{"the removal at the line, its backfill on its way", seq, cell(func(w *buttonWorld) {
			w.request()
			removal := w.lastOrder()
			releaseAtLine(w.t, w.eng, removal, w.node)
			if w.lastOrder() == removal {
				w.t.Fatal("the removal on its way made no backfill")
			}
			w.setStatus(w.lastOrder(), protocol.StatusQueued)
		}), buttonAnswer{refused: "node KS-LINE: " + swapBusy}},
		{"the removal at the line, Core has not taken its backfill", seq, cell(func(w *buttonWorld) {
			w.request()
			releaseAtLine(w.t, w.eng, w.lastOrder(), w.node)
		}), buttonAnswer{refused: "KS-LINE: " + sent}},
		{"the removal done, its backfill delivered, not confirmed", seq, cell(func(w *buttonWorld) {
			w.request()
			removal := w.lastOrder()
			releaseAtLine(w.t, w.eng, removal, w.node)
			w.setStatus(removal, protocol.StatusConfirmed)
			w.setStatus(w.lastOrder(), protocol.StatusDelivered)
		}), buttonAnswer{refused: "node KS-LINE: " + swapBusy}},
	}
}

// swapLegs is how many legs a swap of the mode has.
func swapLegs(mode protocol.SwapMode) int {
	if mode == protocol.SwapModeTwoRobot || mode == protocol.SwapModeTwoRobotPressIndex {
		return 2
	}
	return 1
}

func TestRequestButtons_OneAnswerPerLineState(t *testing.T) {
	t.Parallel()
	for _, st := range lineStates() {
		for _, mode := range st.modes {
			name := st.name
			if len(st.modes) > 1 {
				name += "/" + string(mode)
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				want := st.want
				if want.legs == -1 {
					want.legs = swapLegs(mode)
				}
				answers := map[string]buttonAnswer{
					doorMaterial: st.world(t, protocol.ClaimRoleConsume, mode).press(doorMaterial),
					doorProduce:  st.world(t, protocol.ClaimRoleProduce, mode).press(doorProduce),
					doorEmptyBin: st.world(t, protocol.ClaimRoleProduce, mode).press(doorEmptyBin),
				}
				for door, got := range answers {
					refusedOK := got.refused == want.refused ||
						want.refused != "" && strings.HasSuffix(got.refused, want.refused)
					g, w := got, want
					g.refused, w.refused = "", ""
					if !refusedOK || g != w {
						t.Errorf("%s: got %+v refused %q, want %+v refused %q", door, g, got.refused, w, want.refused)
					}
				}
				if a, b, c := answers[doorMaterial], answers[doorProduce], answers[doorEmptyBin]; a != b || b != c {
					t.Errorf("the buttons disagree:\n  material  %+v\n  produce   %+v\n  empty-bin %+v", a, b, c)
				}
			})
		}
	}
}

// The level keeper asks through the same door, so it is refused the same way:
// with another station's bin on its way to the line, a breached level asks for
// nothing, where it made a second delivery.
func TestLevelSweep_AnotherStationsBinOnItsWayAsksForNothing(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			w := newButtonWorld(t, role, protocol.SwapModeTwoRobot)
			w.bare(ksLine)
			level := 5 // at the consume claim's level of 10 or below
			if role == protocol.ClaimRoleProduce {
				level = 40 // the produce claim's capacity
			}
			_, err := w.db.DB.Exec(`UPDATE style_node_claims SET auto_reorder = 1, reorder_point = 10 WHERE core_node_name = ?`, ksLine)
			testutil.MustNoErr(t, err, "arm the level keeper")
			testutil.MustNoErr(t, w.db.UpsertPayloadCatalog(&catalog.CatalogEntry{ID: 1, Name: ksPart, Code: ksPart, UOPCapacity: 40}),
				"the part's capacity")
			rt, err := w.db.GetProcessNodeRuntime(w.node)
			testutil.MustNoErr(t, err, "runtime")
			testutil.MustNoErr(t, w.db.SetProcessNodeRuntime(w.node, rt.ActiveClaimID, level), "count at the level")
			w.sibling()
			before := w.lastOrder()

			w.eng.sweepCellLevels()
			if after := w.lastOrder(); after != before {
				rows, err := w.db.ListOrders()
				testutil.MustNoErr(t, err, "orders the sweep made")
				for _, o := range rows {
					t.Logf("order %d %s %s->%s %s", o.ID, o.OrderType, o.SourceNode, o.DeliveryNode, o.Status)
				}
				t.Fatalf("the level keeper made %d orders with another station's bin on its way, want none", after-before)
			}
		})
	}
}

// TestRequestButtons_AlreadySentIsANotice: the answer to a second press while
// Core has not taken the first is advisory, which the station shows as a notice
// and not an error (www writeMaterialRequestError).
func TestRequestButtons_AlreadySentIsANotice(t *testing.T) {
	t.Parallel()
	w := newButtonWorld(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot)
	w.request()
	_, err := w.eng.RequestNodeMaterial(w.node, 1)
	var a interface{ Advisory() bool }
	if !errors.As(err, &a) || !a.Advisory() {
		t.Errorf("a second press while the first waits for Core: %v, want an advisory refusal", err)
	}
}

// coreWaitState is one state of a line with an order Core has not taken, and
// what its card says: want nil is a card that says nothing of Core.
type coreWaitState struct {
	name  string
	modes []protocol.SwapMode
	setup func(w *buttonWorld)
	want  *domain.CoreWait
}

func coreWaitStates() []coreWaitState {
	all := protocol.ConfigurableSwapModes()
	pairs := []protocol.SwapMode{protocol.SwapModeTwoRobot, protocol.SwapModeTwoRobotPressIndex}
	seq := []protocol.SwapMode{protocol.SwapModeSequential}
	call := &domain.CoreWait{CanCancel: true}
	return []coreWaitState{
		{"nothing sent", all, func(*buttonWorld) {}, nil},
		{"a swap sent", all, (*buttonWorld).request, call},
		{"a delivery sent to the bare line", all, func(w *buttonWorld) {
			w.bare(ksLine)
			w.request()
		}, call},
		{"Core has taken it", all, func(w *buttonWorld) {
			w.request()
			w.taken()
		}, nil},
		{"Core has taken one leg of the pair", pairs, func(w *buttonWorld) {
			w.request()
			w.setStatus(w.live()[0].ID, protocol.StatusQueued)
		}, call},
		{"a robot is moving for the leg Core has told us of", pairs, func(w *buttonWorld) {
			w.request()
			w.setStatus(w.live()[0].ID, protocol.StatusInTransit)
		}, &domain.CoreWait{Why: waitRobotMoving}},
		{"the removal is moving, its backfill not taken", seq, func(w *buttonWorld) {
			w.request()
			releaseAtLine(w.t, w.eng, w.lastOrder(), w.node)
		}, &domain.CoreWait{Why: waitRobotMoving}},
	}
}

// TestCoreWait_WhatTheCardSays: the tile's core_wait, for both roles in every
// swap mode, through the station's own view: set while an order working the
// line has been sent and Core has not taken it, with CANCEL until a robot has
// moved for it. A pair of which Core took one leg reads as the pair does.
// cost: 42 leaves, each its own Edge and database: the card's word is read through the station's view, for
// every state, swap mode and role.
func TestCoreWait_WhatTheCardSays(t *testing.T) {
	t.Parallel()
	for _, st := range coreWaitStates() {
		for _, mode := range st.modes {
			for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
				t.Run(st.name+"/"+string(mode)+"/"+string(role), func(t *testing.T) {
					t.Parallel()
					w := newButtonWorld(t, role, mode)
					st.setup(w)
					got := w.card().CoreWait
					if (got == nil) != (st.want == nil) || got != nil && *got != *st.want {
						t.Errorf("the card reads %+v, want %+v", got, st.want)
					}
				})
			}
		}
	}
}

// TestCoreWait_AChangeoversOrderIsNotCalledOffHere: a changeover's own swap
// Core has not taken reads as sent, with no CANCEL on the card and the reason,
// and the door refuses in the same words, the orders left alone.
func TestCoreWait_AChangeoversOrderIsNotCalledOffHere(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			w, x, _, _, _ := newChangeoverWorld(t, role)
			w.node = x
			legs := len(w.live())
			if legs == 0 {
				t.Fatal("fixture: the changeover made no order at X")
			}
			if got := w.card().CoreWait; got == nil || *got != (domain.CoreWait{Why: waitIsChangeovers}) {
				t.Errorf("the card reads %+v, want no CANCEL and %q", got, waitIsChangeovers)
			}
			if n, err := w.eng.CancelRequest(w.node); err == nil || !strings.Contains(err.Error(), waitIsChangeovers) || n != 0 {
				t.Errorf("CANCEL = %d, %v, want refused: %q", n, err, waitIsChangeovers)
			}
			if got := len(w.live()); got != legs {
				t.Errorf("%d orders live after the refused CANCEL, want %d", got, legs)
			}
		})
	}
}

// TestCancelRequest_CallsOffWhatCoreHasNotTaken: the card's CANCEL, for both
// roles in every swap mode: every order of the request ends at the tap, its
// message is taken back off the outbox unsent, Core is told of each cancel, and
// the line takes the next REQUEST at once. After it, a repeat finds nothing
// waiting and says so as a notice.
// cost: 32 leaves, each its own Edge and database: the orders, the outbox and the keeper are ended in one
// transaction, for every swap mode, role and bare position.
func TestCancelRequest_CallsOffWhatCoreHasNotTaken(t *testing.T) {
	t.Parallel()
	for _, mode := range protocol.ConfigurableSwapModes() {
		for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
			// An index line's paired position bare too, whose bin Core sees to.
			for _, bare := range [][]string{nil, {ksLine}, {censusDeck}, {ksLine, censusDeck}} {
				t.Run(fmt.Sprintf("%s/%s/bare=%v", mode, role, bare), func(t *testing.T) {
					t.Parallel()
					w := newButtonWorld(t, role, mode)
					w.bare(bare...)
					w.request()
					sent := len(w.live())
					if n := len(w.unsentRequests()); n != sent {
						t.Fatalf("fixture: %d requests on the outbox for %d orders", n, sent)
					}

					n, err := w.eng.CancelRequest(w.node)
					testutil.MustNoErr(t, err, "CANCEL")
					if n != sent || len(w.live()) != 0 {
						t.Errorf("CANCEL called off %d with %d still live, want the %d of the request", n, len(w.live()), sent)
					}
					if left := w.unsentRequests(); len(left) != 0 {
						t.Errorf("%d of the called-off request's messages are still to be sent to Core, want none", len(left))
					}
					msgs, err := w.db.ListUnsentOutboxByType([]string{protocol.TypeOrderCancel})
					testutil.MustNoErr(t, err, "outbox")
					if len(msgs) != sent {
						t.Errorf("Core is sent %d cancels, want one for each of the %d orders", len(msgs), sent)
					}
					_, err = w.eng.CancelRequest(w.node)
					var taken *requestTakenError
					if !errors.As(err, &taken) {
						t.Errorf("a second CANCEL = %v, want the notice that nothing waits", err)
					}
					w.request()
				})
			}
		}
	}
}

// unsentRequests is every request message the broker has not taken.
func (w *buttonWorld) unsentRequests() []messaging.Message {
	w.t.Helper()
	msgs, err := w.db.ListUnsentOutboxByType([]string{protocol.TypeOrderRequest, protocol.TypeComplexOrderRequest})
	testutil.MustNoErr(w.t, err, "the requests on the outbox")
	return msgs
}

// TestCancelRequest_TakesBackTheRequestAlone: CANCEL takes back its own
// orders' requests and nothing else on the outbox: not a count, a release or a
// confirm of the same orders, not the demand they were made for, and not
// another order's request. The request goes even once the outbox has given up
// on it.
func TestCancelRequest_TakesBackTheRequestAlone(t *testing.T) {
	t.Parallel()
	w := newButtonWorld(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot)
	w.request()
	legs := w.live()
	testutil.MustNoErr(t, w.db.MarkOutboxExhausted(w.unsentRequests()[0].ID, "given up"), "the outbox gives up on a request")
	put := func(msgType, uuid string) {
		t.Helper()
		env, err := protocol.NewEnvelope(msgType, protocol.Address{Role: protocol.RoleEdge, Station: "test.station"},
			protocol.Address{Role: protocol.RoleCore}, map[string]any{"order_uuid": uuid})
		testutil.MustNoErr(t, err, msgType)
		raw, err := json.Marshal(env)
		testutil.MustNoErr(t, err, msgType)
		_, err = w.db.EnqueueOutbox(raw, msgType)
		testutil.MustNoErr(t, err, "queue "+msgType)
	}
	for _, o := range legs {
		for _, m := range []string{protocol.TypeOrderIngest, protocol.TypeOrderRelease, protocol.TypeOrderReceipt} {
			put(m, o.UUID)
		}
	}
	put(protocol.TypeOrderRequest, "another-lines-order")
	put(protocol.TypeComplexOrderRequest, "another-lines-swap")
	others := func() (keep []string) {
		t.Helper()
		rows, err := w.db.DB.Query(`SELECT id, msg_type, CAST(payload AS TEXT) FROM outbox WHERE sent_at IS NULL ORDER BY id`)
		testutil.MustNoErr(t, err, "the outbox")
		defer rows.Close()
		for rows.Next() {
			var id int64
			var msgType, payload string
			testutil.MustNoErr(t, rows.Scan(&id, &msgType, &payload), "an outbox row")
			mine := strings.Contains(payload, legs[0].UUID) || strings.Contains(payload, legs[1].UUID)
			if !mine || msgType != protocol.TypeOrderRequest && msgType != protocol.TypeComplexOrderRequest {
				keep = append(keep, fmt.Sprintf("%d %s", id, msgType))
			}
		}
		testutil.MustNoErr(t, rows.Err(), "the outbox")
		return keep
	}
	want := others()
	if !slices.ContainsFunc(want, func(s string) bool { return strings.HasSuffix(s, protocol.SubjectDemandOrigin) }) {
		t.Fatalf("fixture: the outbox holds %v, want the request's demand on it", want)
	}

	_, err := w.eng.CancelRequest(w.node)
	testutil.MustNoErr(t, err, "CANCEL")
	left := others()
	if len(left) < len(want) || !slices.Equal(left[:len(want)], want) {
		t.Errorf("after CANCEL the outbox holds %v, want everything it held but the request: %v", left, want)
	}
	if reqs := w.unsentRequests(); len(reqs) != 2 {
		t.Errorf("%d requests are still to be sent, want the other line's two alone", len(reqs))
	}
}

// drainedOutbox is the drainer's store over the Edge's database, as the Edge's
// own adapter builds it.
type drainedOutbox struct{ *store.DB }

func (s drainedOutbox) ListPendingOutbox(limit int) ([]outbox.Message, error) {
	rows, err := s.DB.ListPendingOutbox(limit)
	out := make([]outbox.Message, len(rows))
	for i, m := range rows {
		out[i] = outbox.Message{ID: m.ID, Payload: m.Payload, MsgType: m.MsgType, Retries: m.Retries}
	}
	return out, err
}

func (s drainedOutbox) PurgeOldOutbox(delivered, deadLetter time.Duration) (int, error) {
	n, err := s.DB.PurgeOldOutbox(delivered, deadLetter)
	return int(n), err
}

// slowBroker hands the drainer's first request to inHand, and does with it what
// inHand says; it takes every other message. read is what Core reads, in order.
type slowBroker struct {
	mu     sync.Mutex
	inHand func() (taken bool, err error)
	read   []string
}

func (b *slowBroker) IsConnected() bool { return true }

func (b *slowBroker) Publish(_ string, payload []byte) error {
	var env protocol.Envelope
	var p struct {
		OrderUUID string `json:"order_uuid"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		return err
	}
	if err := env.DecodePayload(&p); err != nil {
		return err
	}
	taken, err := true, error(nil)
	if b.inHand != nil && (env.Type == protocol.TypeOrderRequest || env.Type == protocol.TypeComplexOrderRequest) {
		hold := b.inHand
		b.inHand = nil
		taken, err = hold()
	}
	if taken {
		b.mu.Lock()
		b.read = append(b.read, env.Type+" "+p.OrderUUID)
		b.mu.Unlock()
	}
	return err
}

// TestCancelRequest_WithTheRequestInTheDrainersHand: CANCEL lands while the
// drainer is handing the broker the request's first message. Whatever the
// broker makes of it (takes it, refuses it, or takes it and does not say so),
// Core reads every order's cancel after whatever it reads of its request, and
// the outbox is left with neither. A request refused is not offered again.
func TestCancelRequest_WithTheRequestInTheDrainersHand(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		taken bool
		err   error
		reads int // requests Core reads
	}{
		{"the broker takes it", true, nil, 2}, // the drainer read the pair's other message in the same pass
		{"the broker refuses it", false, errors.New("broker unreachable"), 0},
		{"the broker takes it and the answer is lost", true, errors.New("timed out"), 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newButtonWorld(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot)
			w.request()
			legs := w.live()
			b := &slowBroker{inHand: func() (bool, error) {
				if n, err := w.eng.CancelRequest(w.node); err != nil || n != len(legs) {
					t.Errorf("CANCEL with the request in the drainer's hand called off %d (%v), want the %d legs", n, err, len(legs))
				}
				return c.taken, c.err
			}}
			d := outbox.NewDrainer(drainedOutbox{w.db}, b, "orders", time.Millisecond, 50)
			d.Start()
			cancels := func() int {
				b.mu.Lock()
				defer b.mu.Unlock()
				n := 0
				for _, r := range b.read {
					if strings.HasPrefix(r, protocol.TypeOrderCancel) {
						n++
					}
				}
				return n
			}
			for deadline := time.Now().Add(30 * time.Second); cancels() < len(legs) && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
			d.Stop()

			reads := 0
			for _, o := range legs {
				request := slices.IndexFunc(b.read, func(r string) bool {
					return strings.HasSuffix(r, " "+o.UUID) && !strings.HasPrefix(r, protocol.TypeOrderCancel)
				})
				cancel := slices.Index(b.read, protocol.TypeOrderCancel+" "+o.UUID)
				if cancel < 0 || cancel < request {
					t.Errorf("order %d: Core reads its request at %d and its cancel at %d of %v, want the cancel last",
						o.ID, request, cancel, b.read)
				}
				if request >= 0 {
					reads++
				}
			}
			if reads != c.reads {
				t.Errorf("Core reads %d of the request's messages (%v), want %d", reads, b.read, c.reads)
			}
			left, err := w.db.ListUnsentOutboxByType([]string{protocol.TypeOrderRequest, protocol.TypeComplexOrderRequest,
				protocol.TypeOrderCancel})
			testutil.MustNoErr(t, err, "the outbox")
			if len(left) != 0 {
				t.Errorf("%d messages of the request and its cancel are left on the outbox, want none", len(left))
			}
		})
	}
}

// TestCancelRequest_CoreNeverHadIt: Core answers the cancel of an order whose
// request was taken back: it holds no such order. The row the tap ended is
// ended already, so nothing is written and nothing is said.
func TestCancelRequest_CoreNeverHadIt(t *testing.T) {
	t.Parallel()
	w := newButtonWorld(t, protocol.ClaimRoleConsume, protocol.SwapModeTwoRobot)
	w.request()
	legs := w.live()
	_, err := w.eng.CancelRequest(w.node)
	testutil.MustNoErr(t, err, "CANCEL")
	msgs, err := w.db.ListUnsentOutboxByType([]string{protocol.TypeOrderCancel})
	testutil.MustNoErr(t, err, "the cancels")
	names := map[int64]string{}
	for i, o := range legs {
		names[o.ID] = fmt.Sprintf("leg %d", i+1)
	}
	trail := trailOf(w.eng, names)
	h := newEdgeHandlerFor(w.eng)
	for i, m := range msgs {
		var env protocol.Envelope
		testutil.MustNoErr(t, json.Unmarshal(m.Payload, &env), "a cancel")
		before, history := orderRow(t, w.db, legs[i].ID), orderHistory(t, w.db, legs[i].ID)
		h.HandleOrderError(&protocol.Envelope{CorID: env.ID}, &protocol.OrderError{OrderUUID: legs[i].UUID,
			ErrorCode: "not_found", Detail: "order not found or access denied"})
		if after := orderRow(t, w.db, legs[i].ID); after.Status != protocol.StatusCancelled || !reflect.DeepEqual(after, before) {
			t.Errorf("Core's answer moved the row from %+v to %+v", before, after)
		}
		expectRows(t, "history", orderHistory(t, w.db, legs[i].ID), history)
	}
	trail.expect(t, "Core's answers")
}

// TestCancelRequest_AHalfTakenPair: Core took one leg and not the other. CANCEL
// calls off both: the one Core has not taken ends at the tap, and the taken one
// keeps Core's status, its cancel asked, until Core's word ends it. A repeat
// sends nothing more.
func TestCancelRequest_AHalfTakenPair(t *testing.T) {
	t.Parallel()
	for _, mode := range []protocol.SwapMode{protocol.SwapModeTwoRobot, protocol.SwapModeTwoRobotPressIndex} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			w := newButtonWorld(t, protocol.ClaimRoleConsume, mode)
			w.request()
			legs := w.live()
			if len(legs) != 2 {
				t.Fatalf("fixture: the swap made %d orders, want the pair", len(legs))
			}
			w.setStatus(legs[0].ID, protocol.StatusQueued)
			testutil.MustNoErr(t, w.db.NoteCoreVersion(legs[0].ID, 3), "Core's word on the taken leg")

			n, err := w.eng.CancelRequest(w.node)
			testutil.MustNoErr(t, err, "CANCEL")
			taken, err := w.db.GetOrder(legs[0].ID)
			testutil.MustNoErr(t, err, "the taken leg")
			other, err := w.db.GetOrder(legs[1].ID)
			testutil.MustNoErr(t, err, "the other leg")
			if n != 2 || taken.Status != protocol.StatusQueued || !taken.CancelSent || other.Status != protocol.StatusCancelled {
				t.Errorf("CANCEL called off %d; the taken leg reads %s cancel_sent=%v and the other %s, want 2, queued with its cancel sent, cancelled",
					n, taken.Status, taken.CancelSent, other.Status)
			}
			if got := w.card().CoreWait; got != nil {
				t.Errorf("the card still reads %+v after CANCEL, want nothing of Core taking it", got)
			}
		})
	}
}

// TestCancelRequest_AtAKeepStagedLine: Core's order for the kept spot, a refill
// or a take-home, is no part of the line's request: the card keeps the line's
// own button by it, and CANCEL of the line's swap leaves it. The engine is wired
// as at a plant, so each leg's end runs the keeper while CANCEL holds the cell's
// lock.
func TestCancelRequest_AtAKeepStagedLine(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, from, to string }{{"refill", ksMarket, ksSpot}, {"take-home", ksSpot, "SOME-LANE"}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			eng, db, nodeID := keeperCell(t)
			eng.orderMgr = orders.NewManager(db, &orderEmitter{bus: eng.Events}, "test.station")
			eng.wireEventHandlers()
			spots := spotOrder(t, eng, "core-spot", protocol.OrderProjection{OrderType: protocol.OrderTypeMove, SourceNode: c.from, DeliveryNode: c.to})
			w := &buttonWorld{t: t, eng: eng, db: db, role: protocol.ClaimRoleConsume, node: nodeID}
			if card := w.card(); card.CoreWait != nil || len(card.Orders) != 1 || !card.Orders[0].Elsewhere {
				t.Errorf("the line's card reads %+v by %+v, want the spot's order listed as elsewhere and no wait", card.CoreWait, card.Orders)
			}
			w.request()
			card := w.card()
			if card.CoreWait == nil || !card.CoreWait.CanCancel {
				t.Errorf("the line's card reads %+v with its swap sent, want CANCEL", card.CoreWait)
			}
			for _, o := range card.Orders {
				if o.Elsewhere != (o.ID == spots.ID) {
					t.Errorf("order %d (%s to %s) reads elsewhere = %v", o.ID, o.SourceNode, o.DeliveryNode, o.Elsewhere)
				}
			}
			n, err := eng.CancelRequest(nodeID)
			testutil.MustNoErr(t, err, "CANCEL")
			if n != 2 {
				t.Errorf("CANCEL called off %d, want the swap's two legs", n)
			}
			if left := w.live(); len(left) != 1 || left[0].ID != spots.ID {
				t.Errorf("after CANCEL the line has %+v, want the spot's order alone", left)
			}
		})
	}
}

// TestCancelRequest_LeavesTheBackItsBin: the bin Robot 3's lift ordered for an
// index line's back belongs to the swap before. Core not having taken it either,
// CANCEL of the next REQUEST calls off that request's two robots and leaves it.
func TestCancelRequest_LeavesTheBackItsBin(t *testing.T) {
	t.Parallel()
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			w := newButtonWorld(t, role, protocol.SwapModeTwoRobotPressIndex)
			node, _, claim, err := w.eng.loadActiveNode(w.node)
			testutil.MustNoErr(t, err, "the line's claim")
			backs, err := w.eng.carrierToPosition(node, claim, censusDeck, 1, orders.Origin{})
			testutil.MustNoErr(t, err, "Robot 3's bin")
			w.request()
			n, err := w.eng.CancelRequest(w.node)
			testutil.MustNoErr(t, err, "CANCEL")
			if left := w.live(); n != 2 || len(left) != 1 || left[0].ID != backs.ID {
				t.Errorf("CANCEL called off %d and left %+v, want the pair called off and order %d left", n, left, backs.ID)
			}
		})
	}
}
