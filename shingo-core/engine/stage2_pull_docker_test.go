//go:build docker

package engine

import (
	"fmt"
	"shingocore/internal/testdb"
	"sync"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/dispatch"
	"shingocore/dispatch/binresolver"
	"shingocore/fleet/simulator"
	"shingocore/service"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/plantclaims"
	"shingocore/store/reservations"
)

// stage2_pull_docker_test.go — Core moves the named bare cart from the wait
// group into a free stage-2 window (dispatch.PullStage2, triggered from
// engine/window_pulls.go). The Edge does nothing new: the move names its bin,
// so it goes straight to dispatch and never reaches an empty finder, and it
// lands the way any Core-authored move lands
// (TestStage2Pull_LandedMoveConfirmsAndFreesItsClaim).

type s2Pair struct {
	stage1, stage2 int64
	windows        []*nodes.Node
}

type s2Fixture struct {
	db      *store.DB
	loaders *service.LoaderService
	group   *nodes.Node
	slots   []*nodes.Node
	carrier *bins.BinType
	marker  *bins.BinType
	seq     int
}

// newS2Fixture builds a wait group of `slots` plain slots and one cart type
// with its marker. No engine: callers pick a started or unstarted one.
func newS2Fixture(t *testing.T, db *store.DB, prefix string, slots int) *s2Fixture {
	t.Helper()
	f := &s2Fixture{db: db, loaders: service.NewLoaderService(db, nil)}
	grpID, err := db.CreateNodeGroup(prefix + "-WAIT")
	testutil.MustNoErr(t, err, "wait group")
	testdb.MarkGroup(t, db, grpID)
	f.group, err = db.GetNode(grpID)
	testutil.MustNoErr(t, err, "read wait group")
	for i := 1; i <= slots; i++ {
		s := &nodes.Node{Name: fmt.Sprintf("%s-WAIT-%d", prefix, i), Enabled: true, ParentID: &grpID}
		testutil.MustNoErr(t, db.CreateNode(s), "slot")
		f.slots = append(f.slots, s)
	}
	f.carrier, f.marker = s2CartType(t, db, prefix+"-CART")
	return f
}

// s2CartType creates a cart type and its bare marker.
func s2CartType(t *testing.T, db *store.DB, code string) (*bins.BinType, *bins.BinType) {
	t.Helper()
	carrier := &bins.BinType{Code: code}
	testutil.MustNoErr(t, db.CreateBinType(carrier), "cart type")
	id, err := db.EnsureBareMarker(carrier.ID)
	testutil.MustNoErr(t, err, "marker")
	marker, err := db.GetBinType(id)
	testutil.MustNoErr(t, err, "read marker")
	return carrier, marker
}

// pair creates a two-stage pair whose stage 2 pulls from the fixture's wait
// group, with n stage-2 windows.
func (f *s2Fixture) pair(t *testing.T, name string, n int) s2Pair {
	t.Helper()
	s1, s2, err := f.loaders.CreateTwoStage(service.TwoStageCreate{Name: name})
	testutil.MustNoErr(t, err, "create pair")
	p := s2Pair{stage1: s1, stage2: s2}
	for i := 1; i <= n; i++ {
		w := &nodes.Node{Name: fmt.Sprintf("%s-S2-W%d", name, i), Enabled: true}
		testutil.MustNoErr(t, f.db.CreateNode(w), "window")
		testutil.MustNoErr(t, f.loaders.SetHome(s2, w.ID, "", "", 0), "stage-2 window")
		p.windows = append(p.windows, w)
	}
	two, err := f.loaders.Get(s2)
	testutil.MustNoErr(t, err, "read stage 2")
	testutil.MustNoErr(t, f.loaders.Update(service.LoaderUpdate{
		ID: s2, Name: two.Name, InboundSource: f.group.Name,
	}), "stage 2 pulls from the wait group")
	return p
}

// cart stands a cart of the given type on a node, arriving `age` ago.
func (f *s2Fixture) cart(t *testing.T, nodeID int64, bt *bins.BinType, age time.Duration) *bins.Bin {
	t.Helper()
	f.seq++
	b := createTestBinAtNode(t, f.db, "", nodeID, fmt.Sprintf("BIN-S2-%s-%d", bt.Code, f.seq))
	_, err := f.db.Exec(`UPDATE bins SET bin_type_id=$1, updated_at=NOW() - $2::interval WHERE id=$3`,
		bt.ID, fmt.Sprintf("%d seconds", int(age.Seconds())), b.ID)
	testutil.MustNoErr(t, err, "retype cart")
	return b
}

// s2Moves returns the core-s2- orders, oldest first.
func s2Moves(t *testing.T, db *store.DB) []*orders.Order {
	t.Helper()
	rows, err := db.Query(`SELECT id FROM orders WHERE edge_uuid LIKE $1 ORDER BY id`, dispatch.Stage2EdgeUUIDPrefix+"%")
	testutil.MustNoErr(t, err, "list core-s2 orders")
	defer rows.Close()
	var out []*orders.Order
	for rows.Next() {
		var id int64
		testutil.MustNoErr(t, rows.Scan(&id), "scan")
		o, err := db.GetOrder(id)
		testutil.MustNoErr(t, err, "order")
		out = append(out, o)
	}
	testutil.MustNoErr(t, rows.Err(), "rows")
	return out
}

// awaitMoves polls for n core-s2- orders — the triggers pull on a goroutine.
func awaitMoves(t *testing.T, db *store.DB, n int) []*orders.Order {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := s2Moves(t, db)
		if len(got) >= n || time.Now().After(deadline) {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func binOf(o *orders.Order) int64 {
	if b, err := o.OnlyBin(); err == nil && b != nil {
		return *b
	}
	return 0
}

func TestStage2Pull_MovesOldestOwnCartIntoFreeWindow(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	f := newS2Fixture(t, db, "S2O", 3)
	p := f.pair(t, "S2O", 1)
	newer := f.cart(t, f.slots[0].ID, f.marker, time.Minute)
	older := f.cart(t, f.slots[1].ID, f.marker, time.Hour)
	f.cart(t, f.slots[2].ID, f.carrier, 2*time.Hour) // not bare: an ordinary empty, never pulled
	eng := newUnstartedEngine(t, db, simulator.New())
	eng.Start()
	t.Cleanup(eng.Stop)

	awaitMoves(t, db, 1)
	if n, err := eng.dispatcher.PullStage2(p.stage1); err != nil || n != 0 {
		t.Errorf("second pull made %d moves (err %v), want none: the one window is spoken for", n, err)
	}
	moves := s2Moves(t, db)
	if len(moves) != 1 {
		t.Fatalf("core-s2 moves = %d, want 1 (one free window)", len(moves))
	}
	m := moves[0]
	if binOf(m) != older.ID {
		t.Errorf("moved bin %d, want the oldest bare cart %d (newer %d)", binOf(m), older.ID, newer.ID)
	}
	if m.DeliveryNode != p.windows[0].Name {
		t.Errorf("delivers to %s, want the free window %s", m.DeliveryNode, p.windows[0].Name)
	}
}

// TestStage2Pull_TheMoveBelongsToTheStationTheLandingAddresses (brief M eighth
// answers, N7): a window pull's move, so its delivered notice, belongs to the
// station that publishes the window, the one the window's landing is
// addressed to (plantclaims.ClaimingStationsSQL, read by
// ResolveLandingAddress), whatever the window's node assignment says. Two
// Edges are registered, so the plant's-one-Edge arm cannot answer: the
// assignment names the other Edge, or nobody.
func TestStage2Pull_TheMoveBelongsToTheStationTheLandingAddresses(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, prefix string
		assigned     bool
	}{
		{"the window's assignment names the other Edge", "S2N", true},
		{"the window has no assignment", "S2U", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			publisher, other := "edge-"+c.prefix+"-a.line", "edge-"+c.prefix+"-b.line"
			for _, uid := range []string{publisher, other} {
				_, err := db.EnrollEdge(uid, uid)
				testutil.MustNoErr(t, err, "enroll "+uid)
			}
			f := newS2Fixture(t, db, c.prefix, 1)
			p := f.pair(t, c.prefix, 1)
			w := p.windows[0]
			_, err := db.ReplacePlantClaimsFromStation(c.prefix+"-UNLOADER", publisher,
				[]plantclaims.StyleRow{{ProcessID: c.prefix + "-UNLOADER", StyleID: "RUN", IsActive: true}},
				nil, []string{w.Name}, 0)
			testutil.MustNoErr(t, err, "mirror: the publisher publishes the window as a position")
			if c.assigned {
				testutil.MustNoErr(t, db.AssignNodeToStation(w.ID, other), "the window's node assignment")
			}
			landing, err := db.StationsClaimingNode(w.Name)
			testutil.MustNoErr(t, err, "the landing's claimants")
			if len(landing) != 1 || landing[0] != publisher {
				t.Fatalf("setup: the window's landing is addressed to %q, want %q", landing, publisher)
			}
			f.cart(t, f.slots[0].ID, f.marker, time.Hour)
			newTestEngine(t, db, simulator.New()) // its start-up pull is the door (engine/window_pulls.go)

			moves := awaitMoves(t, db, 1)
			if len(moves) != 1 {
				t.Fatalf("the engine's pull made %d moves, want 1", len(moves))
			}
			if m := moves[0]; m.StationUID != publisher || m.ProjectsToStationUID != publisher {
				t.Errorf("the pull's move belongs to %q and projects to %q, want %q for both: the station the "+
					"window's landing is addressed to", m.StationUID, m.ProjectsToStationUID, publisher)
			}
		})
	}
}

func TestStage2Pull_IgnoresOtherGroups(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	f := newS2Fixture(t, db, "S2G", 1)
	p := f.pair(t, "S2G", 1)
	otherID, err := db.CreateNodeGroup("S2G-OTHER")
	testutil.MustNoErr(t, err, "other group")
	testdb.MarkGroup(t, db, otherID)
	slot := &nodes.Node{Name: "S2G-OTHER-1", Enabled: true, ParentID: &otherID}
	testutil.MustNoErr(t, db.CreateNode(slot), "other slot")
	loose := &nodes.Node{Name: "S2G-LOOSE", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(loose), "loose node")
	f.cart(t, slot.ID, f.marker, time.Hour)
	f.cart(t, loose.ID, f.marker, time.Hour)
	eng := newTestEngine(t, db, simulator.New())

	n, err := eng.dispatcher.PullStage2(p.stage1)
	testutil.MustNoErr(t, err, "pull")
	if n != 0 || len(s2Moves(t, db)) != 0 {
		t.Errorf("pull made %d moves from carts outside the wait group, want none", n)
	}
}

func TestStage2Pull_WindowWithInboundOrBinIsNotFree(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	f := newS2Fixture(t, db, "S2F", 2)
	p := f.pair(t, "S2F", 2)
	f.cart(t, f.slots[0].ID, f.marker, time.Hour)
	f.cart(t, f.slots[1].ID, f.marker, time.Minute)
	createTestBinAtNode(t, db, "", p.windows[0].ID, "BIN-S2F-SITTING")
	// An order already on its way to window 2, before the engine starts, so
	// the startup sweep meets the same two windows the pull below does. (C1:
	// dispatched, not pending; a pending order is the scanner's, and this one,
	// with no payload, fails on the first pass and frees the window.)
	testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID, o.OrderType = "s2f-inbound", "test-station", dispatch.OrderTypeMove
		o.Quantity, o.DeliveryNode = 1, p.windows[1].Name
	}, testdb.FleetHas("sg-s2f-inbound"))
	eng := newTestEngine(t, db, simulator.New())

	n, err := eng.dispatcher.PullStage2(p.stage1)
	testutil.MustNoErr(t, err, "pull")
	if got := s2Moves(t, db); n != 0 || len(got) != 0 {
		t.Errorf("pull made %d moves (%d in all), want none: window 1 holds a bin and window 2 has an order on its way", n, len(got))
	}
}

func TestStage2Pull_FiresOnPickupOnArrivalAndAtStartup(t *testing.T) {
	t.Parallel()

	t.Run("startup", func(t *testing.T) {
		t.Parallel()
		db := testDB(t)
		f := newS2Fixture(t, db, "S2T1", 1)
		f.pair(t, "S2T1", 1)
		f.cart(t, f.slots[0].ID, f.marker, time.Hour)
		newTestEngine(t, db, simulator.New())
		if got := awaitMoves(t, db, 1); len(got) != 1 {
			t.Errorf("startup sweep made %d moves, want 1", len(got))
		}
	})

	t.Run("pickup frees a window", func(t *testing.T) {
		t.Parallel()
		db := testDB(t)
		storage, _, _ := testdb.SetupTestData(t, db)
		f := newS2Fixture(t, db, "S2T2", 1)
		p := f.pair(t, "S2T2", 1)
		sitting := createTestBinAtNode(t, db, "", p.windows[0].ID, "BIN-S2T2-SITTING")
		f.cart(t, f.slots[0].ID, f.marker, time.Hour)
		eng := newTestEngine(t, db, simulator.New())
		time.Sleep(300 * time.Millisecond) // the startup sweep finds no free window
		if got := s2Moves(t, db); len(got) != 0 {
			t.Fatalf("moves before the pickup = %d, want 0", len(got))
		}
		_, err := db.Exec(`UPDATE bins SET node_id=$1 WHERE id=$2`, storage.ID, sitting.ID)
		testutil.MustNoErr(t, err, "the U2 lifts the cart off")
		eng.Events.Emit(Event{Type: EventBinEnteredTransit, Payload: BinEnteredTransitEvent{
			BinID: sitting.ID, FromNodeID: p.windows[0].ID,
		}})
		if got := awaitMoves(t, db, 1); len(got) != 1 {
			t.Errorf("pickup from a stage-2 window made %d moves, want 1", len(got))
		}
	})

	t.Run("cart arrives in the wait group", func(t *testing.T) {
		t.Parallel()
		db := testDB(t)
		f := newS2Fixture(t, db, "S2T3", 1)
		f.pair(t, "S2T3", 1)
		eng := newTestEngine(t, db, simulator.New())
		time.Sleep(300 * time.Millisecond) // the startup sweep finds no cart
		f.cart(t, f.slots[0].ID, f.marker, 0)
		arrived := &orders.Order{
			EdgeUUID: "s2t3-u2", StationUID: "test-station", OrderType: dispatch.OrderTypeMove,
			Status: dispatch.StatusConfirmed, Quantity: 1, DeliveryNode: f.slots[0].Name,
		}
		testutil.MustNoErr(t, db.CreateOrder(arrived), "stage 1's U2")
		eng.Events.Emit(Event{Type: EventOrderCompleted, Payload: OrderCompletedEvent{
			OrderID: arrived.ID, EdgeUUID: arrived.EdgeUUID, StationID: arrived.StationUID,
		}})
		if got := awaitMoves(t, db, 1); len(got) != 1 {
			t.Errorf("a cart arriving in the wait group made %d moves, want 1", len(got))
		}
	})
}

func TestStage2Pull_ConcurrentTriggersMakeOneMove(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	f := newS2Fixture(t, db, "S2C", 2)
	p := f.pair(t, "S2C", 1)
	f.cart(t, f.slots[0].ID, f.marker, time.Hour)
	f.cart(t, f.slots[1].ID, f.marker, time.Minute)
	eng := newTestEngine(t, db, simulator.New()) // its startup sweep is a ninth trigger

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := eng.dispatcher.PullStage2(p.stage1); err != nil {
				t.Errorf("pull: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := s2Moves(t, db); len(got) != 1 {
		t.Errorf("eight concurrent pulls made %d moves for one free window, want 1", len(got))
	}
}

// Two pairs name one wait group, the way several loaders share a supermarket.
// Each window admits only its own cart type; the pull takes the cart the window
// admits, not the oldest cart in the group.
func TestStage2Pull_SharedWaitGroupTakesOnlyCartsTheWindowAdmits(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	f := newS2Fixture(t, db, "S2S", 2)
	cartB, markerB := s2CartType(t, db, "S2S-CART-B")
	pa := f.pair(t, "S2S-A", 1)
	pb := f.pair(t, "S2S-B", 1)
	testutil.MustNoErr(t, db.SetNodeBinTypes(pa.windows[0].ID, []int64{f.carrier.ID}), "window A takes cart A")
	testutil.MustNoErr(t, db.SetNodeBinTypes(pb.windows[0].ID, []int64{cartB.ID}), "window B takes cart B")
	a := f.cart(t, f.slots[0].ID, f.marker, 2*time.Hour) // older: the naive pick
	b := f.cart(t, f.slots[1].ID, markerB, time.Hour)
	eng := newTestEngine(t, db, simulator.New())

	// Pair B first, so the older cart A is the one a type-blind pull would take.
	_, err := eng.dispatcher.PullStage2(pb.stage1)
	testutil.MustNoErr(t, err, "pull B")
	_, err = eng.dispatcher.PullStage2(pa.stage1)
	testutil.MustNoErr(t, err, "pull A")
	moves := awaitMoves(t, db, 2)
	got := map[string]int64{}
	for _, m := range moves {
		got[m.DeliveryNode] = binOf(m)
	}
	if len(moves) != 2 || got[pb.windows[0].Name] != b.ID || got[pa.windows[0].Name] != a.ID {
		t.Errorf("moves by window = %v, want %s <- cart B %d and %s <- cart A %d: each window takes only the cart it admits",
			got, pb.windows[0].Name, b.ID, pa.windows[0].Name, a.ID)
	}
}

// TestStage2Pull_CycleTwoWindowsThreeCarts is the U0 cycle, Core's half: three
// carts wait, two windows fill, a window's cart gets its type back (SEND ON)
// and leaves (the Edge's U2), and the third cart is pulled into the freed
// window.
func TestStage2Pull_CycleTwoWindowsThreeCarts(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	f := newS2Fixture(t, db, "S2Y", 3)
	empties := &nodes.Node{Name: "S2Y-EMPTIES", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(empties), "where stage 2 sends a cart")
	f.pair(t, "S2Y", 2)
	c1 := f.cart(t, f.slots[0].ID, f.marker, 3*time.Hour)
	c2 := f.cart(t, f.slots[1].ID, f.marker, 2*time.Hour)
	c3 := f.cart(t, f.slots[2].ID, f.marker, time.Hour)
	sim := simulator.New()
	eng := newTestEngine(t, db, sim)

	moves := awaitMoves(t, db, 2)
	if len(moves) != 2 || binOf(moves[0]) == c3.ID || binOf(moves[1]) == c3.ID {
		t.Fatalf("first pulls = %v, want the two oldest carts %d and %d into the two windows", moves, c1.ID, c2.ID)
	}
	for _, m := range moves {
		// The row can be read before the pull has handed it to the fleet.
		for deadline := time.Now().Add(5 * time.Second); m.VendorOrderID == "" && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
			o, err := db.GetOrder(m.ID)
			testutil.MustNoErr(t, err, "move")
			m = o
		}
		sim.DriveSimpleLifecycle(m.VendorOrderID)
		if o := awaitOrderStatus(t, db, m.ID, dispatch.StatusConfirmed); o.Status != dispatch.StatusConfirmed {
			t.Fatalf("move %d is %s after landing, want confirmed", o.ID, o.Status)
		}
	}

	// SEND ON at window 1: the cart gets its type back, and the Edge's U2
	// carries it out.
	landed, err := db.GetBin(binOf(moves[0]))
	testutil.MustNoErr(t, err, "landed cart")
	win := landed.NodeID
	_, err = eng.ClearForReuseStampAndBookDeparture(landed.ID, *win, nil, bins.StampCarrier, nil)
	testutil.MustNoErr(t, err, "SEND ON")
	back, err := db.GetBin(landed.ID)
	testutil.MustNoErr(t, err, "cart after SEND ON")
	if back.BinTypeID != f.carrier.ID {
		t.Fatalf("SEND ON stamped %s, want the carrier %s", back.BinTypeCode, f.carrier.Code)
	}
	out, err := eng.CreateBinMove(BinMoveRequest{
		Selection: BinSelectionByLabel, BinLabel: back.Label, DestNodeID: empties.ID, StationID: "test-station",
	})
	testutil.MustNoErr(t, err, "stage 2's U2")
	u2, err := db.GetOrder(out.OrderID)
	testutil.MustNoErr(t, err, "U2 order")
	sim.DriveSimpleLifecycle(u2.VendorOrderID)
	eng.Events.Emit(Event{Type: EventBinEnteredTransit, Payload: BinEnteredTransitEvent{
		BinID: back.ID, OrderID: u2.ID, FromNodeID: *win,
	}})

	moves = awaitMoves(t, db, 3)
	if len(moves) != 3 || binOf(moves[2]) != c3.ID {
		t.Fatalf("after the window freed, moves = %d, want the third cart %d pulled", len(moves), c3.ID)
	}
	w, err := db.GetNode(*win)
	testutil.MustNoErr(t, err, "window")
	if moves[2].DeliveryNode != w.Name {
		t.Errorf("third cart delivers to %s, want the freed window %s", moves[2].DeliveryNode, w.Name)
	}
}

// TestStage2Pull_PulledDirectlyRefillsWhenALineTakesTheCart: with stage 2
// pulled directly, a line's robot takes the finished cart off the window
// (the window now stands in the group Core made for the line to name), and
// that lift frees the window like any other: the pull brings the next cart in.
func TestStage2Pull_PulledDirectlyRefillsWhenALineTakesTheCart(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	storage, _, _ := testdb.SetupTestData(t, db)
	f := newS2Fixture(t, db, "S2PD", 1)
	p := f.pair(t, "S2PD", 1)
	two, err := f.loaders.Get(p.stage2)
	testutil.MustNoErr(t, err, "read stage 2")
	testutil.MustNoErr(t, f.loaders.Update(service.LoaderUpdate{
		ID: p.stage2, Name: two.Name, InboundSource: f.group.Name, PulledDirectly: true,
	}), "pulled directly")
	if w, err := db.GetNode(p.windows[0].ID); err != nil || w.ParentID == nil {
		t.Fatalf("the window stands in no group with the option on (err %v)", err)
	}
	finished := f.cart(t, p.windows[0].ID, f.carrier, time.Hour)
	f.cart(t, f.slots[0].ID, f.marker, time.Hour)
	eng := newTestEngine(t, db, simulator.New())
	time.Sleep(300 * time.Millisecond) // the startup sweep finds no free window
	if got := s2Moves(t, db); len(got) != 0 {
		t.Fatalf("moves before the line's pickup = %d, want 0", len(got))
	}
	_, err = db.Exec(`UPDATE bins SET node_id=$1 WHERE id=$2`, storage.ID, finished.ID)
	testutil.MustNoErr(t, err, "the line's robot lifts the finished cart")
	eng.Events.Emit(Event{Type: EventBinEnteredTransit, Payload: BinEnteredTransitEvent{
		BinID: finished.ID, FromNodeID: p.windows[0].ID,
	}})
	if got := awaitMoves(t, db, 1); len(got) != 1 {
		t.Errorf("a line taking the finished cart made %d pulls, want 1: the window refills", len(got))
	}
}

// TestStage2_PulledDirectlyDirectPairRefillsThroughStage1: in a direct pair
// pulled directly, stage 1 sends its cart to the group Core made for stage 2's
// windows, and a delivery to that group lands on the window a line emptied —
// the store resolve every move into a group takes.
func TestStage2_PulledDirectlyDirectPairRefillsThroughStage1(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	ls := service.NewLoaderService(db, nil)
	carrier, _ := s2CartType(t, db, "S2PDD-CART")
	s1, s2, err := ls.CreateTwoStage(service.TwoStageCreate{Name: "S2PDD"})
	testutil.MustNoErr(t, err, "create pair")
	var windows []*nodes.Node
	for i := 1; i <= 2; i++ {
		w := &nodes.Node{Name: fmt.Sprintf("S2PDD-S2-W%d", i), Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(w), "window")
		testutil.MustNoErr(t, ls.SetHome(s2, w.ID, "", "", 0), "stage-2 window")
		windows = append(windows, w)
	}
	two, err := ls.Get(s2)
	testutil.MustNoErr(t, err, "read stage 2")
	testutil.MustNoErr(t, ls.Update(service.LoaderUpdate{ID: s2, Name: two.Name, PulledDirectly: true}), "pulled directly")

	one, err := ls.Get(s1)
	testutil.MustNoErr(t, err, "read stage 1")
	grp, err := db.GetNodeByDotName(one.OutboundDest)
	if err != nil || grp == nil || !grp.IsSynthetic {
		t.Fatalf("stage 1 sends to %q, want the group Core made for stage 2's windows (err %v)", one.OutboundDest, err)
	}
	// Window 1 holds a finished cart; a line has taken window 2's.
	b := createTestBinAtNode(t, db, "", windows[0].ID, "BIN-S2PDD-FINISHED")
	_, err = db.Exec(`UPDATE bins SET bin_type_id=$1 WHERE id=$2`, carrier.ID, b.ID)
	testutil.MustNoErr(t, err, "retype")

	got, err := (&dispatch.GroupResolver{DB: db}).ResolveStore(grp, "",
		binresolver.UnknownBinType("test: stage 1's empty-out names no carrier"), reservations.Anyone)
	if err != nil || got == nil || got.Node == nil || got.Node.ID != windows[1].ID {
		t.Errorf("stage 1's cart into %s resolves to %+v (err %v), want the emptied window %s",
			grp.Name, got, err, windows[1].Name)
	}
}

// TestStage2Pull_NeverTakesAStrangersHold: stage 2's pull is Core's own errand,
// so a stranger's pending hold on the cart refuses its issue. Its read of carts
// passes over a held cart, so the stranger is planted in the race after that
// read: a trigger gives it the hold as the move's row is inserted, inside the
// issue's transaction. Nothing is issued and the stranger keeps the cart.
func TestStage2Pull_NeverTakesAStrangersHold(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	f := newS2Fixture(t, db, "S2T", 1)
	p := f.pair(t, "S2T", 1)
	cart := f.cart(t, f.slots[0].ID, f.marker, time.Hour)
	stranger := testdb.Holding(&orders.Order{EdgeUUID: "s2t-stranger", StationUID: "test", OrderType: "retrieve",
		Status: "queued", Quantity: 1}, cart.ID)
	testutil.MustNoErr(t, db.CreateOrder(stranger), "the stranger")
	_, err := db.Exec(fmt.Sprintf(`
		CREATE FUNCTION s2t_stranger_holds() RETURNS trigger AS $$
		BEGIN
			IF EXISTS (SELECT 1 FROM orders o WHERE o.id = NEW.order_id AND o.edge_uuid LIKE 'core-s2-%%') THEN
				INSERT INTO reservations (order_id, resource_kind, bin_id, state, reserved_by, created_at)
				VALUES (%d, 'bin', NEW.bin_id, 'pending', 'test', now());
			END IF;
			RETURN NEW;
		END $$ LANGUAGE plpgsql;
		CREATE TRIGGER s2t_stranger_holds AFTER INSERT ON order_bins FOR EACH ROW
			EXECUTE FUNCTION s2t_stranger_holds();`, stranger.ID))
	testutil.MustNoErr(t, err, "plant the stranger in the race")
	eng := newTestEngine(t, db, simulator.New())

	n, err := eng.dispatcher.PullStage2(p.stage1)
	testutil.MustNoErr(t, err, "pull")
	if moves := s2Moves(t, db); n != 0 || len(moves) != 0 {
		t.Fatalf("stage 2 made %d move(s) %v over a stranger's pending hold, want none: its pull takes nothing", n, moves)
	}
	got, err := db.GetOrder(stranger.ID)
	testutil.MustNoErr(t, err, "the stranger")
	if testdb.OnlyCart(t, got) == nil || *testdb.OnlyCart(t, got) != cart.ID {
		t.Errorf("the stranger points at %v, want still the cart %d", testdb.OnlyCart(t, got), cart.ID)
	}
	// The stranger was planted for the race and ends with the test: its hold
	// went with the refused issue, so its row alone would read as a wedge.
	_, err = db.Exec(`UPDATE orders SET status = 'cancelled' WHERE id = $1`, stranger.ID)
	testutil.MustNoErr(t, err, "end the stranger")
}
