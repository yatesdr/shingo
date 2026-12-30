package engine

// release_pins_test.go: the named pins, the multi-step choreographies a single
// door click cannot show. Same runner and outcome as the matrix
// (release_matrix_test.go); these cells differ only in driving more than one
// event.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/release"
	storeorders "shingoedge/store/orders"
	"shingoedge/store/processes"
	"shingoedge/uop"
)

// restart replaces the engine with a fresh one over the same database — what an
// Edge restart does to everything held in memory. Intents are on the order
// row and survive it. The fake Core and the curtain script carry over.
func (h *relHarness) restart() {
	h.t.Helper()
	eng := testEngine(h.t, h.db)
	eng.orderMgr = orders.NewManager(h.db, &orderEmitter{bus: eng.Events}, "test.station")
	eng.wireEventHandlers()
	boardReads(eng)
	mut := uop.New(h.db, "test.station", h.db, h.db)
	eng.SetInventoryDeltaSink(mut)
	bridgeCore(h.t, eng, h.core.srv.URL)
	eng.cfg.SimCoreAPI = h.core.srv.URL
	eng.points = h.core // the fake Core carries over (fakeCore.ReleasePoints)
	eng.plcMgr = h.eng.plcMgr
	h.eng, h.mutator = eng, mut
	h.handler = newEdgeHandlerFor(eng)
}

// pickedUp delivers Core's BinPickedUp for a leg lifting the front node's bin.
func (h *relHarness) pickedUp(leg string) {
	h.t.Helper()
	h.lifted[fxPress] = true
	h.eng.HandleBinPickedUp(h.order(leg).UUID, fxBin, fxPress)
}

// seq runs acts in order and returns the last error (earlier errors are fatal:
// a pin's setup acts are not what it is about).
func seq(acts ...func(h *relHarness) error) func(h *relHarness) error {
	return func(h *relHarness) error {
		var err error
		for i, a := range acts {
			err = a(h)
			if err != nil && i < len(acts)-1 {
				h.t.Fatalf("setup act %d: %v", i, err)
			}
		}
		return err
	}
}

func refuse(leg, code string) func(h *relHarness) error {
	return func(h *relHarness) error { h.coreRefuses(leg, code); return nil }
}

func stages(leg string) func(h *relHarness) error {
	return func(h *relHarness) error { h.coreStages(leg); return nil }
}

// stagesAt delivers Core's OrderStaged for a leg parked at its station wait
// with this ordinal (the number Core reports, S3).
func stagesAt(leg string, ordinal int) func(h *relHarness) error {
	return func(h *relHarness) error { h.coreStagesAt(leg, ordinal); return nil }
}

func confirms(leg string) func(h *relHarness) error {
	return func(h *relHarness) error { h.coreConfirms(leg); return nil }
}

func picks(leg string) func(h *relHarness) error {
	return func(h *relHarness) error { h.pickedUp(leg); return nil }
}

// lands delivers Core's landing of the cart leg brings at the front node:
// bin fxBin+100 of the incoming part, with count as Core's record holds it.
func lands(leg string, count int) func(h *relHarness) error {
	return func(h *relHarness) error {
		h.eng.HandleBinLanded(protocol.BinLanded{BinID: fxBin + 100, CoreNodeName: fxPress, Count: count, Epoch: 1,
			PayloadCode: fxPartNext, PayloadKnown: true, OrderUUID: h.order(leg).UUID, PlacedSeq: testPlacedSeq.Add(1)})
		return nil
	}
}

func restarts() func(h *relHarness) error {
	return func(h *relHarness) error { h.restart(); return nil }
}

func pPile(h *relHarness) []string { return []string{fmt.Sprintf("pile=%d", h.pile(fxPart))} }
func pPull(h *relHarness) []string { return []string{h.activePull()} }

// boundarySpy passes every call through to the real sink and counts the
// attribution boundaries marked, per node.
type boundarySpy struct {
	InventoryDeltaSink
	marked map[int64]int
}

func (s *boundarySpy) MarkAttributionBoundary(nodeID int64) error {
	s.marked[nodeID]++
	return s.InventoryDeltaSink.MarkAttributionBoundary(nodeID)
}

// pBoundary reports how many attribution boundaries the act marked on the
// partner position.
func pBoundary(h *relHarness) []string {
	spy := h.eng.deltaSink().(*boundarySpy)
	return []string{fmt.Sprintf("boundary=%d", spy.marked[h.partnerID])}
}

// seqWithCurtain builds a sequential produce pair with a staged removal, the
// front position curtained at the given reading, and the attribution
// boundaries counted.
func seqWithCurtain(reading bool) func(h *relHarness) {
	return func(h *relHarness) {
		h.sequentialAB(protocol.ClaimRoleProduce, true)
		statuses(h, "removal", protocol.StatusStaged)
		h.armCurtain(reading)
		h.eng.SetInventoryDeltaSink(&boundarySpy{InventoryDeltaSink: h.mutator, marked: map[int64]int{}})
	}
}

// pBin is the front node's bound bin.
func pBin(h *relHarness) []string {
	rt, err := h.db.GetProcessNodeRuntime(h.nodeID)
	testutil.MustNoErr(h.t, err, "runtime")
	if rt.ActiveBinID == nil {
		return []string{"bin=nil"}
	}
	return []string{fmt.Sprintf("bin=%d", *rt.ActiveBinID)}
}

// pMoves counts the live move orders at the front node — what the Material
// page's RELEASE creates.
func pMoves(h *relHarness) []string {
	os, err := h.db.ListActiveOrdersByProcessNodeAndType(h.nodeID, orders.TypeMove)
	testutil.MustNoErr(h.t, err, "list moves")
	return []string{fmt.Sprintf("moves=%d", len(os))}
}

// materialTap is the Material page's RELEASE with the count the operator typed.
func materialTap(remaining int) func(h *relHarness) error {
	return func(h *relHarness) error {
		_, err := h.eng.ReleaseNodeWithRemainingUOP(h.nodeID, 1, remaining, "operator")
		return err
	}
}

// deliverBack puts the back position's changeover order in delivered — the
// state flipTargetReady reads as "this side can feed the line".
func deliverBack(h *relHarness) {
	h.t.Helper()
	tasks, err := h.db.ListChangeoverNodeTasks(h.coID)
	testutil.MustNoErr(h.t, err, "tasks")
	for _, tk := range tasks {
		if tk.ProcessNodeID == h.partnerID && tk.NextMaterialOrderID != nil {
			testutil.MustNoErr(h.t, h.db.UpdateOrderStatus(*tk.NextMaterialOrderID, string(protocol.StatusDelivered)), "deliver back")
			return
		}
	}
	h.t.Fatal("fixture: no back-position changeover order")
}

func TestReleasePins(t *testing.T) {
	t.Parallel()
	runRelCells(t, releasePinCells())
}

// TestReleaseOffers_TheViewOffersWhatTheDoorDecides: a leg's own RELEASE
// offers on the station's tile (service.ReleaseOffers, through BuildView),
// through NodeReleaseOffers and on the Orders page (OrderReleaseOffers) what
// the door decides from the rows its loader reads (doorLoad); the claim the
// release resets against is the one that offer reads (service.OfferClaim);
// and the Orders page's Release asks a count only where the station shows the
// keypad, else posts the one button (ordersPageRelease). The cells: the offer
// golden's shapes (release/testdata/offer.golden) in both roles at a count and
// at 0, a changeover lift at 0, a first cycle, a Switch off the node, no claim,
// RELEASE SHORT, a loader's window, a fanned-out position, a pre-Releases row.
func TestReleaseOffers_TheViewOffersWhatTheDoorDecides(t *testing.T) {
	t.Parallel()
	S := protocol.StatusStaged
	type cell struct {
		name  string
		build func(h *relHarness)
		legs  []string
		// door says what the cell's door offer must be, so a fixture that built
		// something else cannot pass by agreeing with itself.
		door func(o release.Offer) bool
	}
	var cells []cell
	for _, role := range []protocol.ClaimRole{protocol.ClaimRoleConsume, protocol.ClaimRoleProduce} {
		heldOne := coSpec{mode: protocol.SwapModeSingleRobot, role: role, heldPart: true}
		heldTwo := coSpec{mode: protocol.SwapModeTwoRobot, role: role, heldPart: true}
		for _, sh := range []cell{
			{name: "steady swap", build: func(h *relHarness) { h.singleRobot(role); statuses(h, "swap", S) }, legs: []string{"swap"}},
			{name: "steady two_robot", build: pairAt(pairSpec{mode: protocol.SwapModeTwoRobot, role: role}, "evac", S, "supply", S),
				legs: []string{"evac", "supply"}},
			{name: "part change one_robot", build: coAt(coSpec{mode: protocol.SwapModeSingleRobot, role: role}, "evac", S), legs: []string{"evac"}},
			{name: "part change two_robot", build: coAt(coSpec{mode: protocol.SwapModeTwoRobot, role: role}, "evac", S, "supply", S),
				legs: []string{"evac", "supply"}},
			{name: "carry-over", build: coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, role: role, carryover: true}, "supply", S),
				legs: []string{"supply"}},
			{name: "tool change", build: func(h *relHarness) {
				coAt(coSpec{mode: protocol.SwapModeSingleRobot, role: role, tooling: true}, "supply", S)(h)
				h.coreStagesAt("supply", 0)
			}, legs: []string{"supply"}},
			{name: "held one_robot at READY", build: coAt(heldOne, "evac", S), legs: []string{"evac"}},
			{name: "held one_robot at TOOLING DONE", build: heldAtToolingDone(heldOne, "evac"), legs: []string{"evac"}},
			{name: "held two_robot at READY", build: coAt(heldTwo, "evac", S, "supply", S), legs: []string{"evac", "supply"}},
			{name: "held two_robot at TOOLING DONE", build: heldAtToolingDone(heldTwo, "supply"), legs: []string{"supply"}},
			{name: "drop", build: coAt(coSpec{mode: protocol.SwapModeTwoRobot, role: role, drop: true}, "evac", S), legs: []string{"evac"}},
		} {
			for _, n := range []int{fxCount, 0} {
				cells = append(cells, cell{name: fmt.Sprintf("%s, %s, count %d", sh.name, role, n), build: atCount(n, sh.build), legs: sh.legs})
			}
		}
	}
	const storedBefore = "held one_robot at TOOLING DONE, facts stored before Releases"
	consume := protocol.ClaimRoleConsume
	cells = append(cells,
		cell{name: "a changeover lift, consume, count 0", build: atCount(0, coAt(coSpec{mode: protocol.SwapModeSingleRobot, role: consume}, "evac", S)),
			legs: []string{"evac"}, door: func(o release.Offer) bool {
				return o.Header == release.HeaderReturns && !o.Asks && slices.Equal(o.Buttons, []release.Button{release.ButtonReleaseEmpty})
			}},
		cell{name: "steady two_robot, consume, first cycle", build: firstCycle(pairAt(pairSpec{mode: protocol.SwapModeTwoRobot, role: consume}, "evac", S, "supply", S)),
			legs: []string{"evac", "supply"}},
		cell{name: "steady two_robot, produce, first cycle", build: firstCycle(pairAt(pairSpec{mode: protocol.SwapModeTwoRobot}, "evac", S, "supply", S)),
			legs: []string{"evac", "supply"}},
		cell{name: "steady swap, Switch to a style not claiming the node", build: switchedOff(consumeSwap),
			legs: []string{"swap"}, door: func(o release.Offer) bool { return o.Count && slices.Equal(o.Parts, []string{fxPart}) }},
		cell{name: "steady swap, no claim, count 42", build: func(h *relHarness) {
			switchedOff(consumeSwap)(h)
			testutil.MustNoErr(h.t, h.db.SetProcessNodeRuntime(h.nodeID, nil, fxCount), "no pointer either")
		}, legs: []string{"swap"}, door: func(o release.Offer) bool { return o.Count && len(o.Parts) == 0 }},
		// PULL PARTS names the part on the cart: the seat's record, else the bins
		// copy's row for that cart, else what the claim allows.
		cell{name: "steady swap, the seat's cart is another part", build: func(h *relHarness) {
			consumeSwap(h)
			seatPart(h, fxPartNext, true)
		}, legs: []string{"swap"}, door: pullsParts(fxPartNext)},
		cell{name: "steady swap, only the bins copy knows the cart's part", build: func(h *relHarness) {
			consumeSwap(h)
			seatPart(h, "", false)
			holdActableBins(h.t, h.eng, protocol.NodeBinsRow{Node: fxPress, BinID: fxBin, PayloadCode: fxPartNext, Occupied: true})
		}, legs: []string{"swap"}, door: pullsParts(fxPartNext)},
		cell{name: "steady swap, the bins copy shows another cart", build: func(h *relHarness) {
			consumeSwap(h)
			seatPart(h, "", false)
			holdActableBins(h.t, h.eng, protocol.NodeBinsRow{Node: fxPress, BinID: fxBin + 1, PayloadCode: fxPartNext, Occupied: true})
		}, legs: []string{"swap"}, door: pullsParts(fxPart)},
		// It asks first over a tenth of a full cart of that part (the seat counts
		// fxCount), and never where a full cart is not known.
		cell{name: "steady swap, the count at a tenth of a full cart", build: func(h *relHarness) {
			consumeSwap(h)
			fullCart(h, fxPart, fxCount*10)
		}, legs: []string{"swap"}, door: pullAsks(false)},
		cell{name: "steady swap, the count over a tenth of a full cart", build: func(h *relHarness) {
			consumeSwap(h)
			fullCart(h, fxPart, fxCount*10-1)
		}, legs: []string{"swap"}, door: pullAsks(true)},
		cell{name: "steady swap, a full cart is the cart's part's, not the claim's", build: func(h *relHarness) {
			consumeSwap(h)
			fullCart(h, fxPart, fxCount*10)
			fullCart(h, fxPartNext, fxCount)
			seatPart(h, fxPartNext, true)
		}, legs: []string{"swap"}, door: pullAsks(true)},
		cell{name: "steady swap, the cart may hold one of several", build: func(h *relHarness) {
			consumeSwap(h)
			fullCart(h, fxPart, fxCount)
			fullCart(h, fxPartNext, fxCount)
			seatPart(h, "", false)
			_, err := h.db.Exec(`UPDATE style_node_claims SET allowed_payload_codes = ? WHERE core_node_name = ? AND retired_at IS NULL`,
				`["`+fxPart+`","`+fxPartNext+`"]`, fxPress)
			testutil.MustNoErr(h.t, err, "the claim allows two parts")
		}, legs: []string{"swap"}, door: func(o release.Offer) bool { return !o.PullAsks && pullsParts(fxPart, fxPartNext)(o) }},
		cell{name: "steady swap, produce, count 20, RELEASE SHORT",
			build: strictPackAt(100, true, atCount(20, func(h *relHarness) { h.singleRobot(protocol.ClaimRoleProduce); statuses(h, "swap", S) })),
			legs:  []string{"swap"}, door: func(o release.Offer) bool { return o.Asks && !o.Count }},
		cell{name: "steady swap, produce, count 20, counted full since and Core has not heard",
			build: func(h *relHarness) {
				strictPackAt(100, true, atCount(20, func(h *relHarness) { h.singleRobot(protocol.ClaimRoleProduce); statuses(h, "swap", S) }))(h)
				takesPresses(h)
				testutil.MustNoErr(h.t, presses(100)(h), "COUNT")
			}, legs: []string{"swap"}, door: func(o release.Offer) bool { return !o.Asks }},
		cell{name: storedBefore, build: func(h *relHarness) {
			heldAtToolingDone(coSpec{mode: protocol.SwapModeSingleRobot, role: consume, heldPart: true}, "evac")(h)
			factsStoredBeforeReleases(h, "evac")
			if w := h.order("evac").StationWait; w == nil || *w != 1 {
				h.t.Fatalf("fixture: the leg stands at station wait %v, want ordinal 1", w)
			}
		}, legs: []string{"evac"}, door: func(o release.Offer) bool { return o.Header == release.HeaderSetsDown }},
		cell{name: "a Core loader's window", build: atLoaderWindow, legs: []string{"call"}},
		cell{name: "a fanned-out press position", build: func(h *relHarness) {
			coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, perPosition: true})(h)
			atPressPosition(h, fxPressB)
		}, legs: []string{"position"}},
	)
	for _, c := range cells {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			c.build(h)
			view, err := h.eng.stationService.BuildView(context.Background(), h.stationID)
			testutil.MustNoErr(t, err, "BuildView")
			var tile map[string]release.Offer
			for i := range view.Nodes {
				if view.Nodes[i].Node.ID == h.nodeID {
					tile = view.Nodes[i].ReleaseOffers
				}
			}
			_, node, err := h.eng.stationService.NodeReleaseOffers(h.nodeID)
			testutil.MustNoErr(t, err, "NodeReleaseOffers")
			var rows []storeorders.Order
			for _, leg := range c.legs {
				rows = append(rows, *h.order(leg))
			}
			page, _ := h.eng.stationService.OrderReleaseOffers(rows)
			onPage := ordersPageRelease(t, rows, page)
			for _, leg := range c.legs {
				ll := doorLoad(t, h, h.leg(leg))
				door := release.OfferFor(ll.snap.Offer)
				var role protocol.ClaimRole
				if ll.toClaim != nil {
					role = ll.toClaim.Role
				}
				// A drop resets against no claim (release.ArmDrop), so only its offer
				// is compared.
				if !ll.snap.Drop && role != ll.snap.Offer.Role {
					t.Errorf("%s: the release resets against a %q claim, its offer is decided against a %q claim",
						leg, role, ll.snap.Offer.Role)
				}
				if c.door != nil && !c.door(door) {
					t.Errorf("%s: the door decides %+v, not the offer this cell builds", leg, door)
				}
				if a := onPage[h.leg(leg)]; (a["keypad"] != "no") != door.Count || (!door.Count && a["button"] != string(door.Buttons[0])) {
					t.Errorf("%s: the Orders page's Release carries %v; the station's keypad is %v, its buttons %v", leg, a, door.Count, door.Buttons)
				}
				key := strconv.FormatInt(h.leg(leg), 10)
				var pageOffer release.Offer
				if o := page[h.leg(leg)]; o != nil {
					pageOffer = *o
				}
				for src, got := range map[string]release.Offer{"the tile": tile[key], "NodeReleaseOffers": node[key], "the Orders page": pageOffer} {
					if !reflect.DeepEqual(got, door) {
						t.Errorf("%s: %s offers %+v, the door decides %+v", leg, src, got, door)
					}
				}
			}
		})
	}
}

// TestReleaseFull_TheButtonAndTheCountReadOneClaim: at a position the
// changeover leaves alone, whose two styles pack by different rules, the tile's
// word, what its RELEASE offers and the count each answer books are all the
// rule the bin there is counted under: the leaving style's until the cutover,
// the entering style's after it. The styles differ in strict_pack, then in
// pack_tolerance_pct at a count inside one tolerance and outside the other, each
// both ways round, so neither style's rule can stand for the other's.
func TestReleaseFull_TheButtonAndTheCountReadOneClaim(t *testing.T) {
	t.Parallel()
	type rule struct {
		strict bool
		pct    int
	}
	// books is what each answer the tile offers books: RELEASE (RELEASE
	// PARTIAL on RELEASE SHORT's screen) and, where it is offered, RELEASE FULL.
	type books struct{ release, full string }
	declared := func(n int) string { return fmt.Sprintf("stamp:q=%d declared=100 by=operator order=nevac", n) }
	alone := func(n int) string { return fmt.Sprintf("stamp:q=%d", n) }
	short := func(n int) books { return books{alone(n), declared(n)} }
	for _, c := range []struct {
		name              string
		leaving, entering rule
		count             int
		before, after     books
	}{
		{"only the leaving style is strict", rule{true, 0}, rule{false, 0}, 42, short(42), books{release: alone(42)}},
		{"only the entering style is strict", rule{false, 0}, rule{true, 0}, 42, books{release: alone(42)}, short(42)},
		{"92 of 100, 5% leaving and 10% entering", rule{true, 5}, rule{true, 10}, 92, short(92), books{release: declared(92)}},
		{"92 of 100, 10% leaving and 5% entering", rule{true, 10}, rule{true, 5}, 92, books{release: declared(92)}, short(92)},
	} {
		build := func(t *testing.T, cut bool) *relHarness {
			h := newRelHarness(t)
			strictPackAt(100, true, atCount(c.count, atTheUnchanged))(h)
			_, err := h.db.Exec(`UPDATE process_nodes SET operator_station_id = ? WHERE id = ?`, h.stationID, h.nodeID)
			testutil.MustNoErr(t, err, "the position is on the station's board")
			co, err := h.db.GetActiveProcessChangeover(h.processID)
			testutil.MustNoErr(t, err, "the changeover")
			for style, r := range map[int64]rule{*co.FromStyleID: c.leaving, co.ToStyleID: c.entering} {
				_, err := h.db.Exec(`UPDATE style_node_claims SET strict_pack = ?, pack_tolerance_pct = ?
					WHERE style_id = ? AND core_node_name = 'SYN-NEIGHBOUR' AND retired_at IS NULL`, r.strict, r.pct, style)
				testutil.MustNoErr(t, err, "the style's pack rule")
			}
			if cut {
				front := *h.order("evac").ProcessNodeID
				driveTo(t, h.eng, h.leg("evac"), front, protocol.StatusConfirmed)
				h.binComes(co, front)
				testutil.MustNoErr(t, h.eng.CompleteProcessProductionCutover(h.processID), "CUTOVER")
			}
			return h
		}
		for when, want := range map[string]books{"before the cutover": c.before, "after it": c.after} {
			t.Run(c.name+", "+when, func(t *testing.T) {
				t.Parallel()
				cut := when == "after it"
				h := build(t, cut)
				view, err := h.eng.stationService.BuildView(context.Background(), h.stationID)
				testutil.MustNoErr(t, err, "BuildView")
				at := slices.IndexFunc(view.Nodes, func(n domain.StationNodeView) bool { return n.Node.ID == h.nodeID })
				if at < 0 {
					t.Fatal("fixture: the position has no tile")
				}
				if word, isShort := view.Nodes[at].ReleaseShort, want.full != ""; word != isShort {
					t.Errorf("the tile reads RELEASE SHORT: %v, want %v", word, isShort)
				}
				buttons := release.OfferFor(doorLoad(t, h, h.leg("nevac")).snap.Offer).Buttons
				_, node, err := h.eng.stationService.NodeReleaseOffers(h.nodeID)
				testutil.MustNoErr(t, err, "NodeReleaseOffers")
				leg := fmt.Sprint(h.leg("nevac"))
				for _, tile := range [][]release.Button{view.Nodes[at].ReleaseOffers[leg].Buttons, node[leg].Buttons} {
					if !slices.Equal(tile, buttons) {
						t.Errorf("the tile offers %v, the door %v", tile, buttons)
					}
				}
				if offersFull := slices.Contains(buttons, release.ButtonReleaseFull); offersFull != (want.full != "") {
					t.Errorf("RELEASE offers %v; want RELEASE FULL among them: %v", buttons, want.full != "")
				}
				press := func(name string, d ReleaseDisposition, want string) {
					h := build(t, cut)
					h.mark()
					testutil.MustNoErr(t, h.eng.ReleaseStagedOrders(h.nodeID, d), name)
					if got := strings.Join(pStamp(h), "; "); got != want {
						t.Errorf("%s books %s, want %s", name, got, want)
					}
				}
				press("RELEASE", dispNone, want.release)
				if slices.Contains(buttons, release.ButtonReleaseFull) {
					press("RELEASE FULL", dispFull, want.full)
				}
			})
		}
	}
}

// TestNodeSwapReady_AnswersAsTheTile: a reader with no board (the sim
// operator) reads a node's swap_ready through StationService.NodeSwapReady,
// and it answers what BuildView's tile shows, from the same claim, runtime and
// task. Each cell names its answer, so a fixture that built something else
// cannot pass by agreeing with itself.
func TestNodeSwapReady_AnswersAsTheTile(t *testing.T) {
	t.Parallel()
	S, T := protocol.StatusStaged, protocol.StatusInTransit
	two := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	index := pairSpec{mode: protocol.SwapModeTwoRobotPressIndex, role: protocol.ClaimRoleConsume}
	for _, c := range []struct {
		name  string
		build func(h *relHarness)
		want  bool
	}{
		{"steady two_robot, both legs parked", pairAt(two, "evac", S, "supply", S), true},
		{"steady two_robot, only the supply parked", pairAt(two, "evac", T, "supply", S), false},
		{"steady two_robot, only the evac parked", pairAt(two, "evac", S, "supply", T), true},
		{"steady press-index, only the supply parked", pairAt(index, "evac", T, "supply", S), true},
		{"steady swap, one robot", consumeSwap, false},
		{"part change two_robot, both legs parked", coAt(coSpec{mode: protocol.SwapModeTwoRobot}, "evac", S, "supply", S), true},
		{"part change two_robot, both legs parked, being cancelled",
			cancelledCoreAway(coAt(coSpec{mode: protocol.SwapModeTwoRobot}, "evac", S, "supply", S)), false},
		{"a Core loader's window", atLoaderWindow, false},
		// The loader's claim wins over the stored two_robot one (tileClaim).
		{"a parked two_robot pair at a node a Core loader names", func(h *relHarness) {
			pairAt(two, "evac", S, "supply", S)(h)
			seedCoreLoader(h.t, h.eng, sharedLoaderInfo(fxPress, "consume", "operator", fxPart, 0, 0))
		}, false},
		{"a fanned-out press position", func(h *relHarness) {
			coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, perPosition: true})(h)
			atPressPosition(h, fxPressB)
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newRelHarness(t)
			c.build(h)
			view, err := h.eng.stationService.BuildView(context.Background(), h.stationID)
			testutil.MustNoErr(t, err, "BuildView")
			tile, found := false, false
			for i := range view.Nodes {
				if view.Nodes[i].Node.ID == h.nodeID {
					tile, found = view.Nodes[i].SwapReady, true
				}
			}
			if !found {
				t.Fatalf("fixture: node %d has no tile on station %d", h.nodeID, h.stationID)
			}
			got, err := h.eng.stationService.NodeSwapReady(h.nodeID)
			testutil.MustNoErr(t, err, "NodeSwapReady")
			if tile != c.want {
				t.Errorf("fixture: the tile shows swap_ready %v, want %v", tile, c.want)
			}
			if got != tile {
				t.Errorf("NodeSwapReady answers %v, the tile shows %v: the sim operator would press a pair the screen does not offer, or miss one it does",
					got, tile)
			}
		})
	}
}

// atLoaderWindow is a produce loader's window on a board of its own: Core's
// loader names the node, which has no stored claim, and an empty Core sent
// there ("call") stands at it.
func atLoaderWindow(h *relHarness) {
	h.t.Helper()
	const window = "SYN-LDR"
	sid, ids := loaderStation(h.t, h.db, "SYN-LDR-PROC", window)
	h.stationID, h.nodeID = sid, ids[window]
	seedCoreLoader(h.t, h.eng, sharedLoaderInfo(window, "produce", "operator", fxPart, 0, 0))
	_, err := h.db.EnsureProcessNodeRuntime(h.nodeID)
	testutil.MustNoErr(h.t, err, "the window's runtime")
	h.addLeg("call", loaderOrder(h.t, h.db, "syn-ldr-call", protocol.OrderTypeRetrieve, h.nodeID,
		window, "EMPTY-SUPER", "", string(protocol.StatusStaged)))
}

// atPressPosition points the cell at a press position the changeover fanned
// out, which has no claim row of its own: its node, and its task's leg
// ("position"), staged at its wait.
func atPressPosition(h *relHarness, coreNode string) {
	h.t.Helper()
	node, err := h.db.GetProcessNodeByCoreNodeName(coreNode)
	testutil.MustNoErr(h.t, err, "the position's node")
	co, err := h.db.GetActiveProcessChangeover(h.processID)
	testutil.MustNoErr(h.t, err, "the changeover")
	task, err := h.db.GetChangeoverNodeTaskByNode(co.ID, node.ID)
	testutil.MustNoErr(h.t, err, "the position's task")
	leg := task.NextMaterialOrderID
	if leg == nil {
		leg = task.OldMaterialReleaseOrderID
	}
	if leg == nil {
		h.t.Fatalf("fixture: the position %s's task carries no order", coreNode)
	}
	h.nodeID = node.ID
	h.addLeg("position", *leg)
	statuses(h, "position", protocol.StatusStaged)
}

// firstCycle runs b, then clears the front node's claim pointer, as on a
// node's first cycle (runtime.active_claim_id never written).
func firstCycle(b func(h *relHarness)) func(h *relHarness) {
	return func(h *relHarness) {
		b(h)
		testutil.MustNoErr(h.t, h.db.SetProcessNodeRuntime(h.nodeID, nil, fxCount), "unstamp")
	}
}

// ordersBody is the Orders page's rows template, its two helpers stubbed:
// neither touches the Release button.
var ordersBody = sync.OnceValues(func() (*template.Template, error) {
	return template.New("").Funcs(template.FuncMap{
		"formatTime": func(time.Time) template.HTML { return "" },
		"faultLine":  func(domain.Order) template.HTML { return "" },
	}).ParseFiles(filepath.Join("..", "www", "templates", "partials", "orders-body.html"))
})

var (
	releaseButtonTag = regexp.MustCompile(`data-action="releaseOrder:(\d+)"[^>]*>`)
	releaseAttr      = regexp.MustCompile(`data-release-(keypad|button)="([^"]*)"`)
)

// ordersPageRelease is what each row's Release on the Orders page carries of
// its offer (orders-body.html), by order id: "keypad" and "button", the
// attributes orders.js reads. No "keypad": the page asks the count.
func ordersPageRelease(t *testing.T, rows []storeorders.Order, offers map[int64]*release.Offer) map[int64]map[string]string {
	t.Helper()
	tmpl, err := ordersBody()
	testutil.MustNoErr(t, err, "parse orders-body.html")
	var buf bytes.Buffer
	testutil.MustNoErr(t, tmpl.ExecuteTemplate(&buf, "orders-body", map[string]any{
		"ActiveOrders": rows, "WaitSince": map[int64]string{}, "ReleaseOffers": offers,
	}), "render orders-body")
	out := map[int64]map[string]string{}
	for _, m := range releaseButtonTag.FindAllStringSubmatch(buf.String(), -1) {
		id, err := strconv.ParseInt(m[1], 10, 64)
		testutil.MustNoErr(t, err, "the Orders row's order id "+m[1])
		out[id] = map[string]string{}
		for _, a := range releaseAttr.FindAllStringSubmatch(m[0], -1) {
			out[id][a[1]] = a[2]
		}
	}
	return out
}

// doorLoad is what the door reads of a leg's own release: its loader's steps
// up to the offer (loadLeg: the row, node, runtime, kind, then offerFacts).
func doorLoad(t *testing.T, h *relHarness, orderID int64) *legLoad {
	t.Helper()
	ll := newLegLoad(orderID, "", "", ReleaseDisposition{})
	for _, need := range []release.Need{release.NeedOrder, release.NeedNode, release.NeedRuntime, release.NeedKind, release.NeedOffer} {
		h.eng.loadLeg(nil, ll, need)
	}
	s := ll.snap
	if err := errors.Join(s.ReadErr, s.NodeErr, s.RuntimeErr, s.OfferErr); err != nil {
		t.Fatalf("the door's load of order %d: %v", orderID, err)
	}
	return ll
}

// seatPart records what the front node's bound cart holds, or that it is not
// known.
func seatPart(h *relHarness, part string, known bool) {
	h.t.Helper()
	testutil.MustNoErr(h.t, h.db.SetProcessNodeRuntimeLinesidePayload(h.nodeID, part, known, "test"), "the seat's part")
}

// pullsParts is an offer whose PULL PARTS chips are exactly parts.
func pullsParts(parts ...string) func(o release.Offer) bool {
	return func(o release.Offer) bool { return o.Pull && slices.Equal(o.Parts, parts) }
}

// fullCart is a full cart's count of part in this Edge's catalog.
func fullCart(h *relHarness, part string, count int) {
	h.t.Helper()
	testutil.MustNoErr(h.t, seedClaimCapacity(h.db, processes.NodeClaimInput{PayloadCode: part, UOPCapacity: count}), "a full cart")
}

// pullAsks is an offer whose PULL PARTS asks first, or does not.
func pullAsks(want bool) func(o release.Offer) bool {
	return func(o release.Offer) bool { return o.Pull && o.PullAsks == want }
}

func releasePinCells() []relCell {
	twoRobot := pairSpec{mode: protocol.SwapModeTwoRobot}
	twoRobotConsume := pairSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}
	coPI := coSpec{mode: protocol.SwapModeTwoRobotPressIndex}
	coSR := coSpec{mode: protocol.SwapModeSingleRobot}
	coTwoRobot := coSpec{mode: protocol.SwapModeTwoRobot}
	S, D, T := protocol.StatusStaged, protocol.StatusDispatched, protocol.StatusInTransit
	withBinAt := func(b func(h *relHarness)) func(h *relHarness) {
		return func(h *relHarness) {
			b(h)
			h.binAtPress(fxCount)
		}
	}

	return []relCell{
		// ── N-a: a second release on a multi-wait leg ────────────────────
		// A tool change's leg carries one wait, and a second only at a curtained
		// position: a curtain wait in front of the lift at START, with the
		// creation's standing intent on it. The curtain reading safe, the intent
		// lifts with no press; at Tooling done it is consumed, so that wait holds.
		{name: "N-a/a curtained tool change: the intent lifts at START, Tooling done holds",
			want:  "ok | supply=staged | rel=supply | ingest=0 capred=0",
			build: coAt(coSpec{mode: protocol.SwapModeSingleRobot, tooling: true, curtained: true}, "supply", S),
			act:   seq(stagesAt("supply", 0), stagesAt("supply", 1))},

		// ── 6.4: the station button on a single_robot changeover node ────────
		// Its task carries one order. The adapters route a changeover node's
		// click to the changeover act unless its work is a two-robot swap, which
		// releases the evac and defers the supply. A changeover produce evac
		// ships its bin's count at RELEASE.
		{name: "6.4/station RELEASE on a single_robot changeover node",
			want:  "ok | evac=in_transit | rel=evac | ingest=1 capred=0",
			build: coAt(coSR, "evac", S),
			act:   pairClick(dispNone)},

		// ── The pickup chain releases a supply the pair click released ──────
		// A marked press keeps no index pair: each marked position is one
		// clearing leg (the matrix's "co pi marked" rows).
		{name: "keep/two_robot changeover supply released at the evac's pickup",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0 | sweep released=2 pending=0 deferred=0 flip=[]",
			build: coAt(coTwoRobot, "evac", S, "supply", S),
			act:   seq(sweepClick(dispNone), picks("evac"))},

		// ── L1: no release goes for a wait nobody pressed ──────────────────
		{name: "L1/press-index tool change: the neighbour's supply confirms, the leg at tooling done holds", gate: release.G2,
			want:  "ok | nevac=submitted nsupply=confirmed supply=staged | rel=- | ingest=0 capred=0",
			build: coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, tooling: true, neighbour: true}, "supply", S, "nsupply", T),
			act:   confirms("nsupply")},

		// ── The press-index pair (keep) ──────────────────────────────────────
		{name: "keep/pi changeover pair, both staged",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0",
			build: coAt(coPI, "evac", S, "supply", S),
			act:   pairClick(dispNone)},

		// ── Door 8: the intent worker ────────────────────────────────────────
		{name: "d8/two_robot supply stages after the click",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=1 capred=0",
			build: pairAt(twoRobot, "evac", S, "supply", D),
			act:   seq(pairClick(dispEmpty), stages("supply")), probe: probes(pDeferred)},
		{name: "d8/two_robot re-fire into a live curtain",
			want:  "ok | evac=in_transit supply=staged | rel=evac | ingest=1 capred=0 | deferred=supply | chip:supply=Release the light curtain at SYN-PRESS",
			build: withCurtain(curtainSafe, pairAt(twoRobot, "evac", S, "supply", D)),
			act: seq(pairClick(dispEmpty), func(h *relHarness) error { h.wl.set(curtainLive); return nil },
				stages("supply")),
			probe: probes(pDeferred, pChip("supply"))},
		{name: "G11/a second press on a held release declares nothing", gate: release.G11,
			want:  "hold:pressed | evac=staged supply=staged | rel=- | ingest=0 capred=0 | click=held:G3",
			build: pairAt(twoRobot, "evac", S, "supply", S),
			act:   seq(coreDown, held(pairClick(dispEmpty)), remarks, pairClick(dispEmpty))},
		{name: "L2/P-E1 refused, clicked again with the same qty",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply,evac | ingest=0 capred=-5 | pile=5 | chip:evac=-",
			build: withBinAt(pairAt(twoRobotConsume, "evac", S, "supply", S)),
			act:   seq(pairClick(dispPull(5)), refuse("evac", "invalid_state"), pairClick(dispPull(5))),
			probe: probes(pPile, pChip("evac"))},
		{name: "L2/P-E2 refused, clicked again with a larger qty",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply,evac | ingest=0 capred=-8 | pile=8",
			build: withBinAt(pairAt(twoRobotConsume, "evac", S, "supply", S)),
			act:   seq(pairClick(dispPull(5)), refuse("evac", "invalid_state"), pairClick(dispPull(8))),
			probe: probes(pPile)},
		{name: "L2/P-E3 refused, Edge restarts, clicked again",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply,evac | ingest=0 capred=-5 | pile=5",
			build: withBinAt(pairAt(twoRobotConsume, "evac", S, "supply", S)),
			act:   seq(pairClick(dispPull(5)), refuse("evac", "invalid_state"), restarts(), pairClick(dispPull(5))),
			probe: probes(pPile)},
		{name: "L2/P-E4 refused on a gate wait, clicked again",
			want:  "ok | evac=in_transit supply=in_transit | rel=evac,supply,evac | ingest=0 capred=-5 | pile=5",
			build: withBinAt(pairAt(twoRobotConsume, "evac", S, "supply", S)),
			act:   seq(pairClick(dispPull(5)), refuse("evac", "invalid_state"), pairClick(dispPull(5))),
			probe: probes(pPile)},
		// A second release of a leg past its station wait declares nothing: the
		// click is refused and no second envelope goes. The capture is not
		// repeated either way.
		{name: "L2/repeat with no refusal: per-order click on an in_transit evac",
			want: "refuse:released | evac=in_transit supply=dispatched | rel=- | ingest=0 capred=0 | pile=5",
			build: func(h *relHarness) {
				withBinAt(pairAt(twoRobotConsume, "evac", S, "supply", D))(h)
				testutil.MustNoErr(h.t, orderClick("evac", dispPull(5))(h), "the first release")
			},
			act:   orderClick("evac", dispPull(5)),
			probe: probes(pPile)},
		{name: "L2/P-E5 refused Z with a deferred Y: one extra Y round trip, then nothing",
			want:  "ok | evac=staged supply=staged | rel=evac | ingest=0 capred=-5",
			build: withBinAt(pairAt(twoRobotConsume, "evac", S, "supply", D)),
			act: seq(pairClick(dispPull(5)), refuse("evac", "invalid_state"), stages("supply"),
				refuse("supply", "invalid_state"))},
		{name: "L2/P-E6 accepted capture",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=0 capred=-5 | pile=5 | env:evac uop=nil kind=pull_parts | env:supply uop=nil kind=-", build: withBinAt(pairAt(twoRobotConsume, "evac", S, "supply", S)),
			act: pairClick(dispPull(5)), probe: probes(pPile, pEnv)},
		{name: "L2/P-E6 accepted release empty",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=0 capred=0 | uop=0 | env:evac uop=0 kind=release_empty | env:supply uop=nil kind=-", build: pairAt(twoRobotConsume, "evac", S, "supply", S),
			act: pairClick(dispEmpty), probe: probes(pUOP, pEnv)},
		{name: "L2/P-E6 accepted send partial",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=0 capred=0 | uop=5 | env:evac uop=5 kind=release_partial/5 | env:supply uop=nil kind=-", build: pairAt(twoRobotConsume, "evac", S, "supply", S),
			act: pairClick(dispPartial(5)), probe: probes(pUOP, pEnv)},

		// ── N3 (Edge half): what the Edge does with each release-path code ──
		{name: "N3/invalid_state",
			want: "ok | evac=staged supply=dispatched | rel=evac | ingest=1 capred=0 | chip:evac=RELEASE refused", build: pairAt(twoRobot, "evac", S, "supply", D),
			act: seq(orderClick("evac", dispEmpty), refuse("evac", "invalid_state")), probe: probes(pChip("evac"))},
		{name: "N3/manifest_sync_failed",
			want: "ok | evac=staged supply=dispatched | rel=evac | ingest=1 capred=0 | chip:evac=RELEASE refused", build: pairAt(twoRobot, "evac", S, "supply", D),
			act: seq(orderClick("evac", dispEmpty), refuse("evac", "manifest_sync_failed")), probe: probes(pChip("evac"))},
		{name: "N3/fleet_failed",
			want: "ok | evac=failed supply=dispatched | rel=evac | ingest=1 capred=0 | chip:evac=-", build: pairAt(twoRobot, "evac", S, "supply", D),
			act: seq(orderClick("evac", dispEmpty), refuse("evac", "fleet_failed")), probe: probes(pChip("evac"))},
		{name: "N3/internal_error",
			want: "ok | evac=failed supply=dispatched | rel=evac | ingest=1 capred=0 | chip:evac=-", build: pairAt(twoRobot, "evac", S, "supply", D),
			act: seq(orderClick("evac", dispEmpty), refuse("evac", "internal_error")), probe: probes(pChip("evac"))},

		// ── N4: a refused produce evac ───────────────────────────────────────
		// The produce count splits at the operator's RELEASE: the departing bin
		// keeps the 42 it shipped with, and ticks after the click belong to the
		// next bin, so a Core refusal of the evac changes neither.
		{name: "N4/produce pair click refused by Core",
			want:  "ok | evac=staged supply=staged | rel=evac,supply | ingest=1 capred=0 | uop=0 | bin=nil",
			build: pairAt(twoRobot, "evac", S, "supply", S),
			act:   seq(pairClick(dispEmpty), refuse("evac", "invalid_state"), refuse("supply", "invalid_state")),
			probe: probes(pUOP, pBin)},

		// ── L5 / L4: the produce paperwork ───────────────────────────────────
		{name: "L5/unchanged neighbour's pair during another node's changeover",
			want: "ok | nevac=in_transit nsupply=in_transit evac=submitted supply=submitted | rel=nevac,nsupply | ingest=1 capred=0",
			build: func(h *relHarness) {
				h.changeover(coSpec{mode: protocol.SwapModeTwoRobot, neighbour: true})
				statuses(h, "nevac", S, "nsupply", S)
			},
			act: func(h *relHarness) error { return h.eng.ReleaseStagedOrders(h.partnerID, dispEmpty) }},

		// ── G10: a changeover being cancelled ────────────────────────────────
		// Core never answering CANCEL's act, no act is out: every door refuses
		// at a position the changeover changes, and the neighbour it leaves
		// unchanged releases.
		{name: "G10/the pair's door at a changing position, Core away",
			want:  "refuse:cancelling | evac=staged supply=staged | rel=- | ingest=0 capred=0",
			build: cancelledCoreAway(coAt(coTwoRobot, "evac", S, "supply", S)),
			act:   pairClick(dispEmpty)},
		{name: "G10/the order's door at a changing position, Core away",
			want:  "refuse:cancelling | evac=staged supply=staged | rel=- | ingest=0 capred=0",
			build: cancelledCoreAway(coAt(coTwoRobot, "evac", S, "supply", S)),
			act:   orderClick("evac", dispEmpty)},
		{name: "G10/the node's changeover door, Core away",
			want:  "refuse:cancelling | evac=staged supply=staged | rel=- | ingest=0 capred=0 | node released=0 pending=0 deferred=0 flip=[]",
			build: cancelledCoreAway(coAt(coTwoRobot, "evac", S, "supply", S)),
			act:   nodeCOClick(dispNone)},
		{name: "G10/a pair held under the curtain, re-planned once it clears, Core away",
			want: "ok | evac=staged supply=staged | rel=- | ingest=0 capred=0 | intent:evac=held@0 | intent:supply=held@0 | chip:supply=waiting for the changeover's cancel to end",
			build: cancelledCoreAway(func(h *relHarness) {
				withCurtain(curtainLive, coAt(coTwoRobot, "evac", S, "supply", S))(h)
				var held *release.HeldError
				if err := pairClick(dispEmpty)(h); !errors.As(err, &held) {
					h.t.Fatalf("fixture: the pair's RELEASE under a live curtain = %v, want held", err)
				}
			}),
			act: func(h *relHarness) error {
				h.wl.set(curtainSafe)
				h.eng.fireIntents(h.nodeID, "floor")
				return nil
			},
			probe: probes(pIntents, pChip("supply"))},
		{name: "G10/the unchanged neighbour's pair, Core away",
			want:  "ok | nevac=in_transit nsupply=in_transit evac=staged supply=staged | rel=nevac,nsupply | ingest=1 capred=0",
			build: cancelledCoreAway(coAt(coSpec{mode: protocol.SwapModeTwoRobot, neighbour: true}, "nevac", S, "nsupply", S, "evac", S, "supply", S)),
			act:   func(h *relHarness) error { return h.eng.ReleaseStagedOrders(h.partnerID, dispEmpty) }},
		{name: "L4/per-order release of a departing produce leg",
			want:  "ok | evac=in_transit supply=dispatched | rel=evac | ingest=1 capred=0 | uop=0 | bin=nil",
			build: pairAt(twoRobot, "evac", S, "supply", D),
			act:   orderClick("evac", dispEmpty), probe: probes(pUOP, pBin)},
		{name: "L4/per-order release of the placing produce leg ships nothing",
			want:  "hold:lift | evac=in_transit supply=staged | rel=- | ingest=0 capred=0 | uop=42 | bin=9001",
			build: pairAt(twoRobot, "evac", T, "supply", S),
			act:   orderClick("supply", dispNone), probe: probes(pUOP, pBin)},

		// ── Door 3: the Material page ────────────────────────────────────────
		// The count typed (0) is a person's count: the seat takes it at the
		// RELEASE, as the count door's (materialCount).
		{name: "d3/material release",
			want:  "ok |  | rel=- | ingest=0 capred=0 | moves=1 | uop=0",
			build: func(h *relHarness) { h.seedNode(twoRobot) },
			act:   materialTap(0), probe: probes(pMoves, pUOP)},
		{name: "d3/material release tapped twice",
			want:  "refuse:in-flight |  | rel=- | ingest=0 capred=0 | moves=1",
			build: func(h *relHarness) { h.seedNode(twoRobot) },
			act:   seq(materialTap(0), materialTap(0)), probe: probes(pMoves)},
		{name: "d3/material release, curtain live",
			want:  "refuse:curtain |  | rel=- | ingest=0 capred=0 | moves=0",
			build: func(h *relHarness) { h.seedNode(twoRobot); h.armCurtain(curtainLive) },
			act:   materialTap(0), probe: probes(pMoves)},

		// ── 15: a refused sequential release moves nothing ─────────────────
		// The flip is the first side effect and every refusal is above it: a
		// curtain refusal leaves the pull on the front and marks no boundary on
		// the partner. With the curtain held, the release remembers the press and
		// still declares it: the line moves to the partner and the count splits.
		{name: "§15/curtain holds a sequential release: the press flips the line and splits the count",
			want:  "hold:curtain | removal=staged | rel=- | ingest=1 capred=0 | pull=SYN-PRESS-B | boundary=1",
			build: seqWithCurtain(curtainLive),
			act:   orderClick("removal", dispEmpty), probe: probes(pPull, pBoundary)},
		{name: "§15/control: the same release with the curtain clear flips and marks the boundary",
			want:  "ok | removal=in_transit | rel=removal | ingest=1 capred=0 | pull=SYN-PRESS-B | boundary=1",
			build: seqWithCurtain(curtainSafe),
			act:   orderClick("removal", dispEmpty), probe: probes(pPull, pBoundary)},

		// ── L3: one press on a sequential A/B press ──────────────────────────
		// The line goes to the partner: a ready partner takes it.
		{name: "L3/per-order release at the pulled side, partner ready",
			want:  "ok | removal=in_transit | rel=removal | ingest=0 capred=0 | pull=SYN-PRESS-B",
			build: func(h *relHarness) { h.sequentialAB(protocol.ClaimRoleConsume, true); statuses(h, "removal", S) },
			act:   orderClick("removal", dispEmpty), probe: probes(pPull)},
		// A partner with no bin takes the line and its count waits for its bin.
		{name: "L3/per-order release at the pulled side, partner has no bin",
			want:  "ok | removal=in_transit | rel=removal | ingest=0 capred=0 | pull=SYN-PRESS-B",
			build: func(h *relHarness) { h.sequentialAB(protocol.ClaimRoleConsume, false); statuses(h, "removal", S) },
			act:   orderClick("removal", dispEmpty), probe: probes(pPull)},
		{name: "L3/changeover node click at the pulled side, partner ready",
			want: "ok | supply=in_transit | rel=supply | ingest=1 capred=0 | node released=1 pending=0 deferred=0 flip=[] | pull=SYN-PRESS-B",
			build: func(h *relHarness) {
				h.coID = h.changeover(coSpec{mode: protocol.SwapModeSequential})
				statuses(h, "supply", S)
				deliverBack(h)
			},
			act: nodeCOClick(dispNone), probe: probes(pPull)},
		// The partner is not ready and its outgoing carrier is still bound. The
		// tick path charges whatever bin is bound, so hold-and-replay cannot keep
		// the count off the outgoing one: refused.
		{name: "L3/changeover node click at the pulled side, partner holds its outgoing carrier",
			bug:   "L3-co",
			today: "refuse:outgoing-carrier | supply=staged | rel=- | ingest=0 capred=0 | node released=0 pending=0 deferred=0 flip=[] | pull=SYN-PRESS",
			want:  "ok | supply=in_transit | rel=supply | ingest=1 capred=0 | node released=1 pending=0 deferred=0 flip=[] | pull=SYN-PRESS-B",
			build: func(h *relHarness) {
				h.coID = h.changeover(coSpec{mode: protocol.SwapModeSequential})
				statuses(h, "supply", S)
			},
			act: nodeCOClick(dispNone), probe: probes(pPull)},
		{name: "L3/sweep declines the pulled side",
			want: "ok | supply=staged | rel=- | ingest=0 capred=0 | sweep released=0 pending=2 deferred=0 flip=[SYN-PRESS] | pull=SYN-PRESS",
			build: func(h *relHarness) {
				h.coID = h.changeover(coSpec{mode: protocol.SwapModeSequential})
				statuses(h, "supply", S)
				deliverBack(h)
			},
			act: sweepClick(dispNone), probe: probes(pPull)},

		// ── G: one release rule ───────────────────────────────────────────
		// On a consume release that ships a count, the leg whose release lifts the
		// line's cart carries the count (evacDispositionForTask's), under whichever
		// task pointer it was recorded. Sequential's one order is the task's supply:
		// counted to 0, its release once said nothing and the cart left still marked.
		{name: "G/co sequential consume at 0: the lifting leg's release clears the cart",
			want:  "ok | supply=in_transit | rel=supply | ingest=0 capred=0 | node released=1 pending=0 deferred=0 flip=[] | uop=0 | env:supply uop=0 kind=release_empty",
			build: func(h *relHarness) { seqCO(protocol.ClaimRoleConsume)(h); countedOut(h) },
			act:   nodeCOClick(dispNone), probe: probes(pUOP, pEnv)},
		{name: "G/co sequential consume at its count: the lifting leg's release carries it",
			want:  "ok | supply=in_transit | rel=supply | ingest=0 capred=0 | node released=1 pending=0 deferred=0 flip=[] | uop=42 | env:supply uop=42 kind=release_partial/42",
			build: seqCO(protocol.ClaimRoleConsume),
			act:   nodeCOClick(dispNone), probe: probes(pUOP, pEnv)},
		{name: "G/co per-position consume at 0: the position's one leg clears the cart",
			want: "ok | supply=in_transit | rel=supply | ingest=0 capred=0 | node released=1 pending=0 deferred=0 flip=[] | uop=0 | env:supply uop=0 kind=release_empty",
			build: func(h *relHarness) {
				coAt(coSpec{mode: protocol.SwapModeTwoRobotPressIndex, role: protocol.ClaimRoleConsume, perPosition: true}, "supply", S)(h)
				countedOut(h)
			},
			act: nodeCOClick(dispNone), probe: probes(pUOP, pEnv)},
		// Controls, the same before and after: the evac pointer's lifter carries
		// the count, the supply that only places carries none.
		{name: "G/co two_robot consume at 0: the evac clears the cart, the supply carries nothing",
			want: "ok | evac=in_transit supply=in_transit | rel=evac,supply | ingest=0 capred=0 | sweep released=2 pending=0 deferred=0 flip=[] | uop=0 | env:evac uop=0 kind=release_empty | env:supply uop=nil kind=-",
			build: func(h *relHarness) {
				coAt(coSpec{mode: protocol.SwapModeTwoRobot, role: protocol.ClaimRoleConsume}, "evac", S, "supply", S)(h)
				countedOut(h)
			},
			act: sweepClick(dispNone), probe: probes(pUOP, pEnv)},
		{name: "G/co single_robot consume at 0: its one leg clears the cart",
			want: "ok | evac=in_transit | rel=evac | ingest=0 capred=0 | node released=1 pending=0 deferred=0 flip=[] | uop=0 | env:evac uop=0 kind=release_empty",
			build: func(h *relHarness) {
				coAt(coSpec{mode: protocol.SwapModeSingleRobot, role: protocol.ClaimRoleConsume}, "evac", S)(h)
				countedOut(h)
			},
			act: nodeCOClick(dispNone), probe: probes(pUOP, pEnv)},

		// ── The held part change's TOOLING DONE, to the landing ──────────
		// One robot: the leg's READY shipped the line's count and Core lifted
		// the cart; the leg then stands at Tooling done with no carrier bound
		// at the seat. What the TOOLING DONE release writes on the seat, and
		// the count the cart it brings is bound with when Core lands it.
		{name: "co held one_robot TOOLING DONE with a count, then the new cart lands",
			want:  "ok | evac=in_transit | rel=evac | ingest=0 capred=0 | tile tooling_done released=1 pending=0 deferred=0 flip=[] | uop=77 | env:evac uop=nil kind=- | seat bound=9101 | notes:evac=1",
			build: heldAtToolingDone(coSpec{mode: protocol.SwapModeSingleRobot, role: protocol.ClaimRoleConsume, heldPart: true}, "evac"),
			act:   seq(tileClick(release.PurposeToolingDone, dispPartial(30)), lands("evac", 77)),
			probe: probes(pUOP, pEnv, pSeat, pNotes)},
		{name: "co held one_robot TOOLING DONE with no count, then the new cart lands",
			want:  "ok | evac=in_transit | rel=evac | ingest=0 capred=0 | tile tooling_done released=1 pending=0 deferred=0 flip=[] | uop=77 | env:evac uop=nil kind=- | seat bound=9101 | notes=-",
			build: heldAtToolingDone(coSpec{mode: protocol.SwapModeSingleRobot, role: protocol.ClaimRoleConsume, heldPart: true}, "evac"),
			act:   seq(tileClick(release.PurposeToolingDone, dispNone), lands("evac", 77)),
			probe: probes(pUOP, pEnv, pSeat, pNotes)},
	}
}

// seqCO is a sequential press of the role changing over with the line on its
// back position, the front position's leg staged at its wait: a click at the
// front releases it without moving the line.
func seqCO(role protocol.ClaimRole) func(h *relHarness) {
	return func(h *relHarness) {
		h.coID = h.changeover(coSpec{mode: protocol.SwapModeSequential, role: role})
		testutil.MustNoErr(h.t, h.eng.writePullSide(h.partnerID, h.nodeID), "the line pulls from the back")
		statuses(h, "supply", protocol.StatusStaged)
	}
}

// seqParkedProduceCO is a sequential produce press changing over with the
// line on its front: the back position, parked, holds an on-deck empty at 0,
// and its leg (named "parked") is staged at its wait.
func seqParkedProduceCO(h *relHarness) {
	h.coID = h.changeover(coSpec{mode: protocol.SwapModeSequential})
	task, err := h.db.GetChangeoverNodeTaskByNode(h.coID, h.partnerID)
	testutil.MustNoErr(h.t, err, "the back position's task")
	if task.NextMaterialOrderID == nil {
		h.t.Fatal("fixture: the back position's changeover built no order")
	}
	h.addLeg("parked", *task.NextMaterialOrderID)
	statuses(h, "parked", protocol.StatusStaged)
	testutil.MustNoErr(h.t, h.db.UpdateProcessNodeUOP(h.partnerID, 0), "the on-deck empty at 0")
}

// parkedCOClick is the changeover's per-node click at the back position.
func parkedCOClick(d ReleaseDisposition) func(h *relHarness) error {
	return func(h *relHarness) error {
		res, err := h.eng.ReleaseChangeoverWaitForNode(h.processID, h.partnerID, d)
		h.extra = append(h.extra, fmt.Sprintf("node released=%d pending=%d deferred=%d flip=%v", res.Released, res.Pending, res.Deferred, res.NeedsFlip))
		return err
	}
}

// countedOut draws the front position's seat down to nothing.
func countedOut(h *relHarness) {
	testutil.MustNoErr(h.t, seatCount(h.db, h.nodeID, 0), "the line's cart counted to 0")
}
