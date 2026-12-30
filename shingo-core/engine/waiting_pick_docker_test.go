//go:build docker

package engine

import (
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/telemetry"
)

// waiting_pick_docker_test.go: a refill from a group that picked its bin and
// then had to wait. Its bin can leave the spot before a robot is sent.

// pickRig is a refill of a line from a group: its bin is the group's oldest, in
// a lane's middle slot with nothing in front of it, and a younger bin of the
// part stands beside the lane. The lane's back slot holds another part.
type pickRig struct {
	t *testing.T
	*testdb.CompoundScenario
	eng     *Engine
	fleet   *testdb.MockTrackingBackend
	picked  *bins.Bin
	younger *bins.Bin
	order   *orders.Order
	// at is where the picked bin stands: a slot of the lane, or beside it, where
	// no wait of Core's goes into the plan.
	at string
}

// newPickRig is the rig with the refill waiting: the fleet took no order.
func newPickRig(t *testing.T, prefix string, beside bool) *pickRig {
	t.Helper()
	db := testdb.Open(t)
	sc := testdb.SetupCompound(t, db, testdb.CompoundConfig{Prefix: prefix, NumSlots: 3, TargetSlot: 2, NumShuffles: 3})
	r := &pickRig{t: t, CompoundScenario: sc, picked: sc.TargetBin, younger: sc.Blockers[0], at: sc.Slots[1].Name}
	r.fleet = testdb.NewTrackingBackend()
	r.fleet.SetFail(true)
	r.eng = newTestEngine(t, db, r.fleet)
	_, err := r.eng.BinService().Move(r.younger, sc.ShuffleSlots[0].ID)
	testutil.MustNoErr(t, err, "the younger bin beside the lane")
	if beside {
		_, err = r.eng.BinService().Move(r.picked, sc.ShuffleSlots[1].ID)
		testutil.MustNoErr(t, err, "the oldest bin beside the lane")
		r.at = sc.ShuffleSlots[1].Name
	}
	other := &payloads.Payload{Code: "OTHER-" + prefix, Description: "another part"}
	testutil.MustNoErr(t, db.CreatePayload(other), "another part")
	_, err = db.Exec(`UPDATE bins SET payload_code=$1 WHERE id=$2`, other.Code, sc.Blockers[1].ID)
	testutil.MustNoErr(t, err, "another part at the back")

	r.order = testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID = "refill-"+prefix, "edge.pick"
		o.OrderType, o.SourceIntent = dispatch.OrderTypeRetrieve, dispatch.SourceIntentForType(dispatch.OrderTypeRetrieve)
		o.PayloadCode, o.SourceNode, o.DeliveryNode = sc.Payload.Code, sc.Grp.Name, sc.LineNode.Name
	})
	r.eng.RunFulfillmentScan()
	if o := r.read(); o.Status != protocol.StatusQueued || testdb.OnlyCart(t, o) == nil || *testdb.OnlyCart(t, o) != r.picked.ID {
		t.Fatalf("fixture: the refill is %s (%s), want it waiting with bin %d", o.Status, o.QueueReason, r.picked.ID)
	}
	return r
}

func (r *pickRig) read() *orders.Order {
	r.t.Helper()
	o, err := r.eng.db.GetOrder(r.order.ID)
	testutil.MustNoErr(r.t, err, "the refill")
	return o
}

// TestWaitingPick_ReadersSeeWhereItsBinStands pins what every reader of an
// order's source is told of a refill that holds a bin and waits: the spot the
// bin stands on, while it waits, while the fleet is asked, and on the row it
// leaves when it is cancelled. The spot is not the refill's own source yet
// (TestWaitingPick_ItKeepsTheSourceItAskedFor).
func TestWaitingPick_ReadersSeeWhereItsBinStands(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, prefix string
		beside       bool
	}{{"in a lane", "PKL", false}, {"beside the lanes", "PKB", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newPickRig(t, tc.prefix, tc.beside)
			db, id := r.eng.db, r.order.ID
			has := func(list []*orders.Order, err error) string {
				t.Helper()
				testutil.MustNoErr(t, err, "read the orders")
				for _, o := range list {
					if o.ID == id {
						return o.SourceNode
					}
				}
				return "not listed"
			}
			sees := func(when, reader, got string) {
				t.Helper()
				if got != r.at {
					t.Errorf("%s: %s sees %q, want %q", when, reader, got, r.at)
				}
			}
			o := r.read()
			sees("waiting", "an order's reader", o.SourceNode)
			sees("waiting", "its station", dispatch.ProjectionFor(o).SourceNode)
			sees("waiting", "the route strip", domain.RouteStops(o)[0].Node)
			board, err := r.eng.GetActiveOrderWithRobotLocation(id)
			testutil.MustNoErr(t, err, "the board's row")
			sees("waiting", "the board", board.SourceNode)
			sees("waiting", "the page's search", has(db.ListOrdersFiltered(orders.Filter{Search: r.at})))
			sees("waiting", "the orders that name the spot", has(db.ListLiveOrdersNaming(r.at)))
			sees("waiting", "the orders that take from the spot", has(db.ListActiveOrdersBySourceRef([]string{r.at})))
			missions, _, err := db.ListMissions(telemetry.Filter{})
			testutil.MustNoErr(t, err, "the missions")
			for _, m := range missions {
				if m.Mission.OrderID == id {
					sees("waiting", "the missions list", m.Mission.SourceNode)
				}
			}
			src, _, err := r.eng.dispatcher.Lifecycle().PrepareRedirect(r.read(), r.LineNode.Name)
			testutil.MustNoErr(t, err, "a redirect")
			sees("waiting", "a redirect", src.Name)

			// An empty pull that holds its bin is not asked to take a cleared one; one
			// that holds none is.
			_, err = db.Exec(`UPDATE orders SET order_type='retrieve_empty' WHERE id=$1`, id)
			testutil.MustNoErr(t, err, "an empty pull")
			home := r.ShuffleSlots[2]
			free := testdb.CreateOrder(t, db, func(o *orders.Order) {
				o.EdgeUUID, o.OrderType, o.SourceNode, o.DeliveryNode = "free-"+tc.prefix, "retrieve_empty", r.Grp.Name, r.LineNode.Name
			})
			pulls, err := db.ClearPullCandidates(home.ID, home.Name, nil)
			testutil.MustNoErr(t, err, "the clear's pulls")
			if !slices.Equal(pulls, []int64{free.ID}) {
				t.Errorf("a clear of %s would ask orders %v, want only %d, which holds no bin", home.Name, pulls, free.ID)
			}
			_, err = db.Exec(`UPDATE orders SET order_type='retrieve' WHERE id=$1`, id)
			testutil.MustNoErr(t, err, "a refill again")
			testutil.MustNoErr(t, r.eng.CancelOrder(free.ID, "test"), "cancel the free pull")

			r.fleet.SetFail(false)
			r.fleet.SetOnCreate(func() {
				o := r.read()
				if !o.AskOpen() {
					t.Error("fixture: the fleet is not being asked")
				}
				sees("being asked for", "an order's reader", o.SourceNode)
			})
			r.eng.RunFulfillmentScan()
			r.fleet.SetOnCreate(nil)
			sees("sent", "an order's reader", r.read().SourceNode)

			gone := newPickRig(t, tc.prefix+"X", tc.beside)
			r = gone
			testutil.MustNoErr(t, r.eng.CancelOrder(r.order.ID, "test"), "cancel it")
			sees("cancelled", "an order's reader", r.read().SourceNode)
			lanes, _ := r.eng.dispatcher.GateKeysForOrder(r.order.ID)
			if !tc.beside && !slices.ContainsFunc(lanes, func(k dispatch.GateKey) bool { return k.Lane == r.Lane.ID }) {
				t.Errorf("cancelled: the lanes asked again are %+v, want the lane its bin stands in (%d)", lanes, r.Lane.ID)
			}
		})
	}
}

// TestWaitingPick_ItKeepsTheSourceItAskedFor: the picked spot goes on the
// refill's row when its robot is sent, and until then the row names the group it
// asked for, so what would delete or change that group finds the refill.
func TestWaitingPick_ItKeepsTheSourceItAskedFor(t *testing.T) {
	t.Parallel()
	r := newPickRig(t, "PKK", false)
	row := func() string {
		t.Helper()
		var source string
		testutil.MustNoErr(t, r.eng.db.QueryRow(`SELECT source_node FROM orders WHERE id=$1`, r.order.ID).Scan(&source), "the row")
		return source
	}
	if got := row(); got != r.Grp.Name {
		t.Errorf("waiting: its row names %s, want the group it asked for, %s", got, r.Grp.Name)
	}
	from, err := r.eng.db.ListActiveOrdersBySourceRef([]string{r.Grp.Name})
	testutil.MustNoErr(t, err, "the orders waiting on the group")
	if len(from) != 1 || from[0].ID != r.order.ID {
		t.Errorf("%d orders wait on %s, want the refill", len(from), r.Grp.Name)
	}
	r.fleet.SetFail(false)
	r.eng.RunFulfillmentScan()
	if got := row(); got != r.at {
		t.Errorf("sent: its row names %s, want the spot its robot lifts at, %s", got, r.at)
	}
}

// TestWaitingPick_ALostBinIsPickedAgainFromTheGroup: every way a waiting
// refill's bin can leave its spot. Each row loses the bin while the refill
// waits, then the fleet takes orders again. The refill goes, with the bin the
// finder picks from the group it asked, and is sent to where that bin stands.
func TestWaitingPick_ALostBinIsPickedAgainFromTheGroup(t *testing.T) {
	t.Parallel()
	const younger, same = "the younger bin", "the bin it had"
	for _, tc := range []struct {
		name string
		lose func(r *pickRig)
		want string
	}{
		{"a person has a robot move it", func(r *pickRig) {
			away := &nodes.Node{Name: r.Grp.Name + "-AWAY", Enabled: true}
			testutil.MustNoErr(r.t, r.eng.db.CreateNode(away), "somewhere else")
			_, err := r.eng.CreateBinMove(BinMoveRequest{Selection: BinSelectionByLabel, BinLabel: r.picked.Label,
				DestNodeName: away.Name, StationID: "edge.person"})
			testutil.MustNoErr(r.t, err, "the move")
		}, younger},
		{"a dig takes it out of the way", func(r *pickRig) {
			behind, err := r.eng.db.GetBin(r.Blockers[1].ID)
			testutil.MustNoErr(r.t, err, "the bin behind")
			testdb.CreateOrder(r.t, r.eng.db, func(o *orders.Order) {
				o.EdgeUUID, o.Priority = "digs-"+r.Grp.Name, 9
				o.OrderType, o.SourceIntent = dispatch.OrderTypeRetrieve, dispatch.SourceIntentForType(dispatch.OrderTypeRetrieve)
				o.PayloadCode, o.SourceNode = behind.PayloadCode, r.Grp.Name
				line := &nodes.Node{Name: r.Grp.Name + "-LINE2", Enabled: true}
				testutil.MustNoErr(r.t, r.eng.db.CreateNode(line), "another line")
				o.DeliveryNode = line.Name
			})
			r.eng.RunFulfillmentScan()
		}, younger},
		{"a person drives it to another spot", func(r *pickRig) {
			r.setsDown(r.ShuffleSlots[2].ID)
		}, same},
		{"a person drives it off and leaves it nowhere", func(r *pickRig) {
			r.setsDown(0)
		}, younger},
		{"another bin is delivered onto its spot", func(r *pickRig) {
			from := &nodes.Node{Name: r.Grp.Name + "-FROM", Enabled: true}
			testutil.MustNoErr(r.t, r.eng.db.CreateNode(from), "another store")
			b := testdb.CreateBinAtNode(r.t, r.eng.db, r.Blockers[1].PayloadCode, from.ID, "LANDS-"+r.Grp.Name)
			by := testdb.CreateOrder(r.t, r.eng.db, func(o *orders.Order) {
				o.EdgeUUID, o.Status, o.DeliveryNode = "lands-"+r.Grp.Name, protocol.StatusInTransit, r.at
			})
			testdb.ClaimBinForTest(r.t, r.eng.db, b.ID, by.ID)
			_, err := r.eng.BinService().ApplyMultiBinArrival(by.ID, []orders.BinArrivalInstruction{{BinID: b.ID, ToNodeID: r.Slots[1].ID}})
			testutil.MustNoErr(r.t, err, "the delivery")
		}, younger},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newPickRig(t, "LOST", false)
			tc.lose(r)
			r.fleet.SetFail(false)
			for range 5 {
				r.eng.RunFulfillmentScan()
			}
			want := r.younger
			if tc.want == same {
				want = r.picked
			}
			r.goesFor(want)
		})
	}
}

// TestWaitingPick_WithNothingElseToPickItReadsFromTheGroup: a refill that lost
// its bin and finds no other waits on the group it asked for, and reads so. The
// route laid for the lost bin is gone. It goes when a bin can be had.
func TestWaitingPick_WithNothingElseToPickItReadsFromTheGroup(t *testing.T) {
	t.Parallel()
	r := newPickRig(t, "PKN", false)
	testutil.MustNoErr(t, r.eng.db.LockBin(r.younger.ID, "test"), "the younger bin is locked")
	r.setsDown(0)
	r.fleet.SetFail(false)
	for range 3 {
		r.eng.RunFulfillmentScan()
	}
	o := r.read()
	if has := heldBinOf(t, o); o.Status != protocol.StatusQueued || has != 0 {
		t.Fatalf("the refill is %s with bin %d, want it waiting with none", o.Status, has)
	}
	if at := domain.RouteStops(o)[0].Node; o.SourceNode != r.Grp.Name || at != r.Grp.Name {
		t.Errorf("the refill reads from %s, by its route from %s, want %s", o.SourceNode, at, r.Grp.Name)
	}
	testutil.MustNoErr(t, r.eng.db.UnlockBin(r.younger.ID), "the younger bin is free")
	r.eng.RunFulfillmentScan()
	r.goesFor(r.younger)
}

// TestWaitingPick_AHeldBinIsFollowed: a refill whose bin moved under its hold is
// sent to where the bin stands. A move on Core's page refuses a bin an order
// holds, so this is one whose check came just before the refill's pick.
func TestWaitingPick_AHeldBinIsFollowed(t *testing.T) {
	t.Parallel()
	r := newPickRig(t, "PKF", false)
	testutil.MustNoErr(t, r.eng.db.MoveBinByHandAnnounced(r.picked.ID, r.ShuffleSlots[2].ID, false, false, store.PlacedByMove, nil), "move the held bin")
	r.fleet.SetFail(false)
	r.eng.RunFulfillmentScan()
	r.goesFor(r.picked)
}

// TestWaitingPick_AMoveIsOfTheNodeItWasAskedOf: a move of what stands on a node,
// which names no bin (an older station's), stays with that node. Its bin leaves
// while it waits; no robot is sent, to the empty node or after the bin, and the
// next bin to stand there is the one it takes.
func TestWaitingPick_AMoveIsOfTheNodeItWasAskedOf(t *testing.T) {
	t.Parallel()
	const elsewhere, delivery, nowhere = 2, 1, -1
	for _, tc := range []struct {
		name string
		to   int
		// under is a move on Core's page whose check came before the pick.
		under bool
	}{
		{"a person sets it down on another spot", elsewhere, false},
		{"it is moved under the hold to another spot", elsewhere, true},
		{"a person sets it down at the move's delivery", delivery, false},
		{"it is moved under the hold to the move's delivery", delivery, true},
		{"a person drives it off and leaves it nowhere", nowhere, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			sc := testdb.SetupCompound(t, db, testdb.CompoundConfig{Prefix: "PKM", NumSlots: 1, TargetSlot: 1, NumShuffles: 4})
			fl := testdb.NewTrackingBackend()
			fl.SetFail(true)
			eng := newTestEngine(t, db, fl)
			spots := sc.ShuffleSlots
			from, to := spots[0], spots[1]
			bin := createTestBinAtNode(t, db, sc.Payload.Code, from.ID, "PKM-FIRST")
			order := testdb.CreateOrder(t, db, func(o *orders.Order) {
				o.EdgeUUID, o.StationUID = "move-pkm", "edge.pick"
				o.OrderType, o.SourceIntent = dispatch.OrderTypeMove, dispatch.SourceIntentForType(dispatch.OrderTypeMove)
				o.SourceNode, o.DeliveryNode = from.Name, to.Name
			})
			read := func() *orders.Order {
				t.Helper()
				o, err := db.GetOrder(order.ID)
				testutil.MustNoErr(t, err, "the move")
				return o
			}
			eng.RunFulfillmentScan()
			if has := heldBinOf(t, read()); has != bin.ID {
				t.Fatalf("fixture: the move holds bin %d, want %d", has, bin.ID)
			}
			if tc.under {
				testutil.MustNoErr(t, db.MoveBinByHandAnnounced(bin.ID, spots[tc.to].ID, false, false, store.PlacedByMove, nil), "move the held bin")
			} else {
				down := service.HandSetDown{BinID: bin.ID, From: from.ID, Moved: "moved", Lost: "lost", Note: "left"}
				if tc.to != nowhere {
					down.To = spots[tc.to].ID
				}
				_, err := eng.BinService().SetDownByHand(down)
				testutil.MustNoErr(t, err, "the set-down")
			}
			fl.SetFail(false)
			waits := func(when string) {
				t.Helper()
				for range 3 {
					eng.RunFulfillmentScan()
				}
				o := read()
				if n := len(fl.CreateRequests()); n != 0 || o.Status != protocol.StatusQueued || o.SourceNode != from.Name {
					t.Errorf("%s: the move is %s from %s, %d robots sent, want it waiting on %s and none", when, o.Status, o.SourceNode, n, from.Name)
				}
			}
			waits("its bin gone")
			if tc.to == delivery {
				testutil.MustNoErr(t, db.MoveBinByHandAnnounced(bin.ID, spots[3].ID, false, false, store.PlacedByMove, nil), "empty the delivery")
				waits("its delivery empty again")
			}
			next := createTestBinAtNode(t, db, sc.Payload.Code, from.ID, "PKM-NEXT")
			eng.RunFulfillmentScan()
			o := read()
			if has := heldBinOf(t, o); o.Status != protocol.StatusDispatched || has != next.ID || o.SourceNode != from.Name {
				t.Errorf("the next bin on %s: the move is %s with bin %d from %s (%q), want it sent for bin %d",
					from.Name, o.Status, has, o.SourceNode, o.QueueReason, next.ID)
			}
		})
	}
}

// TestWaitingPick_ABinPickedElsewhereIsFetchedWhereItStands: the finder may pick
// a bin on another spot than the node an order names: a loader's home stands for
// the loader's whole pool, a group for its slots. The order waits, and its robot
// goes to the bin. Until then a refill, and a move out of a group, read from
// where the bin stands; a move that names one node reads from that node.
func TestWaitingPick_ABinPickedElsewhereIsFetchedWhereItStands(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		typ     protocol.OrderType
		group   bool
		follows bool
	}{
		{"a refill that names a loader's home", dispatch.OrderTypeRetrieve, false, true},
		{"a move of a part that names a loader's home", dispatch.OrderTypeMove, false, false},
		{"a move out of a group", dispatch.OrderTypeMove, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			sc := testdb.SetupCompound(t, db, testdb.CompoundConfig{Prefix: "PKE", NumSlots: 1, TargetSlot: 1, NumShuffles: 1})
			home, at := &nodes.Node{Name: "PKE-HOME", Enabled: true}, &nodes.Node{Name: "PKE-BUFFER", Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(home), "the loader's home")
			testutil.MustNoErr(t, db.CreateNode(at), "the loader's buffer")
			loader, err := db.CreateLoader(loaders.Loader{Name: "PKE", Role: "produce",
				Layout: protocol.LoaderLayoutDedicatedPositions, Replenishment: "operator"})
			testutil.MustNoErr(t, err, "the loader")
			testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: loader, PositionNodeID: home.ID,
				PayloadCode: sc.Payload.Code, Kind: loaders.HomeKindHome}), "its home")
			testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: loader, PositionNodeID: at.ID,
				Kind: loaders.HomeKindBuffer, SortOrder: 1}), "its buffer")
			asked, bin := home.Name, sc.TargetBin
			if tc.group {
				asked, at = sc.Grp.Name, sc.Slots[0]
			} else {
				bin = createTestBinAtNode(t, db, sc.Payload.Code, at.ID, "PKE-BIN")
			}
			fl := testdb.NewTrackingBackend()
			fl.SetFail(true)
			r := &pickRig{t: t, CompoundScenario: sc, eng: newTestEngine(t, db, fl), fleet: fl, picked: bin}
			r.order = testdb.CreateOrder(t, db, func(o *orders.Order) {
				o.EdgeUUID, o.StationUID, o.PayloadCode = "elsewhere", "edge.pick", sc.Payload.Code
				o.OrderType, o.SourceIntent = tc.typ, dispatch.SourceIntentForType(tc.typ)
				o.SourceNode, o.DeliveryNode = asked, sc.LineNode.Name
			})
			r.eng.RunFulfillmentScan()
			if o := r.read(); o.Status != protocol.StatusQueued || heldBinOf(t, o) == 0 {
				t.Fatalf("fixture: the order is %s with no bin (%q), want it waiting with one", o.Status, o.QueueReason)
			}
			reads := asked
			if tc.follows {
				reads = at.Name
			}
			if o := r.read(); o.SourceNode != reads {
				t.Errorf("waiting: the order reads from %s, want %s", o.SourceNode, reads)
			}
			fl.SetFail(false)
			r.at = at.Name
			for i := 0; i < 2 && r.read().Status == protocol.StatusQueued; i++ {
				r.eng.RunFulfillmentScan()
			}
			r.goesFor(bin)
		})
	}
}

// setsDown is a person's set-down of the picked bin with a robot, at a node or
// (0) at none Core knows.
func (r *pickRig) setsDown(to int64) {
	r.t.Helper()
	_, err := r.eng.BinService().SetDownByHand(service.HandSetDown{BinID: r.picked.ID, From: r.Slots[1].ID, To: to,
		Moved: "moved", Lost: "lost", Note: "left"})
	testutil.MustNoErr(r.t, err, "the set-down")
}

// heldBinOf is the bin an order holds, 0 for none.
func heldBinOf(t *testing.T, o *orders.Order) int64 {
	t.Helper()
	if c := testdb.OnlyCart(t, o); c != nil {
		return *c
	}
	return 0
}

// goesFor fails unless the order was sent once, for the bin, to where the bin
// stands, and its row says so.
func (r *pickRig) goesFor(want *bins.Bin) {
	r.t.Helper()
	b, err := r.eng.db.GetBin(want.ID)
	testutil.MustNoErr(r.t, err, "the bin")
	o := r.read()
	has := heldBinOf(r.t, o)
	if o.VendorOrderID == "" || has != want.ID {
		r.t.Fatalf("the order is %s with bin %d from %s (%q), want it sent with bin %d from %s",
			o.Status, has, o.SourceNode, o.QueueReason, want.ID, b.NodeName)
	}
	if o.SourceNode != b.NodeName || domain.RouteStops(o)[0].Node != b.NodeName {
		r.t.Errorf("the order reads from %s, by its route from %s, want %s", o.SourceNode, domain.RouteStops(o)[0].Node, b.NodeName)
	}
	if dispatch.IsGateStaged(o) {
		r.t.Errorf("the order reads as waiting at a lane's mouth with plan %s: its robot was sent with all its work", o.StepsJSON)
	}
	var lifts []string
	for _, c := range r.fleet.CreateRequests() {
		if c.ExternalID == o.EdgeUUID {
			for _, bl := range c.Blocks {
				lifts = append(lifts, bl.Location)
			}
		}
	}
	for _, c := range r.fleet.ReleaseCalls() {
		if c.VendorOrderID == o.VendorOrderID {
			for _, bl := range c.Blocks {
				lifts = append(lifts, bl.Location)
			}
		}
	}
	if !slices.Contains(lifts, b.NodeName) || slices.Contains(lifts, r.at) && b.NodeName != r.at {
		r.t.Errorf("its robot was sent to %s, want it to lift at %s", strings.Join(lifts, ", "), b.NodeName)
	}
}
