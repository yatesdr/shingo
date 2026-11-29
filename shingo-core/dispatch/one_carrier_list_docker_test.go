//go:build docker

package dispatch

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch/binresolver"
	"shingocore/dispatch/plan"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// one_carrier_list_docker_test.go — a loader window's carrier list, as every
// reader of it answers (owner, sixth answers item 5, 2026-11-28: "one list").
//
// A window had two lists: its node's Allowed Bin Types (the nodes page) and the
// window's own list (the loader page, bin_loader_home_bin_types). The group
// pick read only the first (GroupResolver.binTypeAllowed); the window pulls
// read both (windowAdmits); a clear's spot and trade, and the loader's carrier
// mix, read only the second. This table holds what each answers about one
// window, for each list the window can be given and each carrier: written with
// the two lists equal, the answers the one list keeps.

// carrierListFixture is one window W of a dedicated loader: a buffer slot, the
// only child of group G, beside the loader's home H, which holds one cart of A.
// The loader wants two of A and one of B. Carriers A, B and C, and A's bare
// marker, each stand as a cart at a node of no loader.
type carrierListFixture struct {
	db       *store.DB
	d        *Dispatcher
	group    *nodes.Node
	window   *nodes.Node
	home     *nodes.Node
	loader   int64
	types    map[string]*bins.BinType
	carts    map[string]*bins.Bin
	finderAt SourceNeed
}

// carrierListCarriers are the carts asked about, in the table's order.
var carrierListCarriers = []string{"A", "B", "C", "A-BARE"}

func newCarrierListFixture(t *testing.T, db *store.DB, prefix string) *carrierListFixture {
	t.Helper()
	testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, nil)
	f := &carrierListFixture{db: db, d: d, types: map[string]*bins.BinType{}, carts: map[string]*bins.Bin{}}
	for _, code := range []string{"A", "B", "C"} {
		bt := &bins.BinType{Code: prefix + "-" + code}
		testutil.MustNoErr(t, db.CreateBinType(bt), "carrier type "+code)
		f.types[code] = bt
	}
	marker, err := db.EnsureBareMarker(f.types["A"].ID)
	testutil.MustNoErr(t, err, "A's bare marker")
	f.types["A-BARE"], err = db.GetBinType(marker)
	testutil.MustNoErr(t, err, "read the marker")

	grp, err := db.CreateNodeGroup(prefix + "-G")
	testutil.MustNoErr(t, err, "the group")
	testdb.MarkGroup(t, db, grp)
	f.group, err = db.GetNode(grp)
	testutil.MustNoErr(t, err, "read the group")
	f.window = &nodes.Node{Name: prefix + "-W", Enabled: true, ParentID: &grp}
	testutil.MustNoErr(t, db.CreateNode(f.window), "the window")
	f.home = &nodes.Node{Name: prefix + "-H", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(f.home), "the home")
	stand := &nodes.Node{Name: prefix + "-STAND", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(stand), "where the carts stand")

	f.loader, err = db.CreateLoader(loaders.Loader{Name: prefix + "-L", Role: loaders.RoleProduce,
		Layout: protocol.LoaderLayoutDedicatedPositions, Replenishment: loaders.ReplenishmentOperator})
	testutil.MustNoErr(t, err, "the loader")
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: f.loader, PositionNodeID: f.home.ID,
		PayloadCode: "", Kind: loaders.HomeKindHome, SortOrder: 1}), "the home")
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: f.loader, PositionNodeID: f.window.ID,
		Kind: loaders.HomeKindBuffer, SortOrder: 2}), "the window")
	testutil.MustNoErr(t, db.UpsertLoaderQuota(loaders.Quota{LoaderID: f.loader, BinTypeID: f.types["A"].ID, Want: 2}), "two of A")
	testutil.MustNoErr(t, db.UpsertLoaderQuota(loaders.Quota{LoaderID: f.loader, BinTypeID: f.types["B"].ID, Want: 1}), "one of B")
	f.cartAt(t, prefix+"-HELD", f.home.ID, f.types["A"])
	for _, code := range carrierListCarriers {
		f.carts[code] = f.cartAt(t, prefix+"-"+code, stand.ID, f.types[code])
	}
	f.finderAt = SourceNeed{Intent: IntentEmpty, DeliveryNode: f.window.Name}
	return f
}

// cartAt stands an empty cart of type bt on node.
func (f *carrierListFixture) cartAt(t *testing.T, label string, nodeID int64, bt *bins.BinType) *bins.Bin {
	t.Helper()
	b := createTestBinAtNode(t, f.db, "", nodeID, label)
	_, err := f.db.Exec(`UPDATE bins SET bin_type_id=$1 WHERE id=$2`, bt.ID, b.ID)
	testutil.MustNoErr(t, err, "the cart's type")
	b, err = f.db.GetBin(b.ID)
	testutil.MustNoErr(t, err, "read the cart")
	return b
}

// setLists gives the window the carrier list codes: its node's Allowed Bin
// Types, the window's one list. Until the loader page's list went (the store's
// SetLoaderHomeBinTypes, gone with its last reader), this wrote both, equal.
func (f *carrierListFixture) setLists(t *testing.T, codes []string) {
	t.Helper()
	ids := make([]int64, 0, len(codes))
	for _, c := range codes {
		ids = append(ids, f.types[c].ID)
	}
	testutil.MustNoErr(t, f.db.SetNodeBinTypes(f.window.ID, ids), "the node's Allowed Bin Types")
}

// pullAdmits is the window pulls' answer for cart c at the window: pullInto's
// windowAdmits, with the reads one pull makes.
func (f *carrierListFixture) pullAdmits(t *testing.T, c *bins.Bin) bool {
	t.Helper()
	ok, err := windowAdmits(f.window, c, &binresolver.FenceReads{DB: f.db})
	testutil.MustNoErr(t, err, "windowAdmits")
	return ok
}

// groupPicks is the group pick's answer: the slot G's store resolve gives cart
// c, "" when it refuses.
func (f *carrierListFixture) groupPicks(c *bins.Bin) string {
	gr := &GroupResolver{DB: f.db}
	res, err := gr.ResolveStore(f.group, "", binresolver.KnownCarrier(c), reservations.Anyone)
	if err != nil || res == nil || res.Node == nil {
		return ""
	}
	return res.Node.Name
}

// clearSpot is the clear's spot arm: the buffer it would set empty c on, "" for none.
func (f *carrierListFixture) clearSpot(t *testing.T, c *bins.Bin) string {
	t.Helper()
	n, err := f.d.ClearSpot(f.loader, c, "")
	testutil.MustNoErr(t, err, "ClearSpot")
	if n == nil {
		return ""
	}
	return n.Name
}

// clearTrades is the clear's trade arm with c as the empty going to the window:
// whether the trade can be born.
func (f *carrierListFixture) clearTrades(t *testing.T, c *bins.Bin) bool {
	t.Helper()
	refusal, err := f.d.ClearTradeRefusal(f.home, f.window, c, f.carts["C"])
	testutil.MustNoErr(t, err, "ClearTradeRefusal")
	return refusal == ""
}

// TestOneCarrierList_TheWindowsListAsEveryReaderAnswers is the table: for each
// list the window is given (both lists, equal, while there were two), each
// reader's answer about each carrier. Every reader asks one function
// (binresolver.CarrierAllowedAt), so a carrier's bare marker fits where the
// carrier fits for each of them (TestCapacity_MarkerFitsWhereCarrierFits).
// Before the one function the clear's spot and trade refused the marker,
// matching the window's own list by code: those two rows moved. The loader's
// mix asks for the type it is shortest of that the window takes (two of A
// wanted, one held at H; one of B wanted, none held).
func TestOneCarrierList_TheWindowsListAsEveryReaderAnswers(t *testing.T) {
	t.Parallel()
	type answer struct {
		pull, pick, spot, trade bool
	}
	all := answer{true, true, true, true}
	none := answer{}
	for i, c := range []struct {
		list []string
		want map[string]answer // by carrier
		mix  string            // the type the loader's mix asks this window for
	}{
		{nil, map[string]answer{"A": all, "B": all, "C": all, "A-BARE": all}, "B"},
		{[]string{"A"}, map[string]answer{"A": all, "B": none, "C": none, "A-BARE": all}, "A"},
		{[]string{"A", "B"}, map[string]answer{"A": all, "B": all, "C": none, "A-BARE": all}, "B"},
	} {
		name := "takes anything"
		if len(c.list) > 0 {
			name = "takes " + strings.Join(c.list, " and ")
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCarrierListFixture(t, testDB(t), fmt.Sprintf("OCL%d", i))
			f.setLists(t, c.list)
			for _, code := range carrierListCarriers {
				cart := f.carts[code]
				got := answer{
					pull:  f.pullAdmits(t, cart),
					pick:  f.groupPicks(cart) == f.window.Name,
					spot:  f.clearSpot(t, cart) == f.window.Name,
					trade: f.clearTrades(t, cart),
				}
				if want := c.want[code]; got != want {
					t.Errorf("a window that %s, cart %s: pull admits %v, group pick %v, clear spot %v, "+
						"clear trade %v; want %v, %v, %v, %v", name, code, got.pull, got.pick, got.spot, got.trade,
						want.pull, want.pick, want.spot, want.trade)
				}
			}
			got := f.d.finder.picker.WantedBinType(f.finderAt)
			if want := f.types[c.mix].Code; got != want {
				t.Errorf("a window that %s: the loader's mix asks for %q, want %q", name, got, want)
			}
		})
	}
}

// TestSetDownPick_AfterTheLiftStatesTheOrdersOwnCart: a complex order's drop
// into a group, re-resolved on the dispatch pass's replay walk
// (plan.Planner.ReComplexSteps, the order's id in the asker), is picked by the
// cart the robot carries (sixth answers item 5: the owner's "no exception"
// rests on Core narrowing a group's pick by carrier). Before the lift the cart
// stands at the pickup and the walk reads it there (BinTypeBeforeStep). After
// the lift the pickup holds nothing, so the walk states no carrier, and the
// group pick takes it from the order's own cart
// (GroupResolver.settleBinType: store.DB.BinTypeForOrder, the order row with
// its carts, then the cart). The group G has two free children, C1 admitting
// another type only and C2 the cart's: a pick that knows the carrier takes C2,
// an untyped one C1, the first free. Seen red by mutation: with
// BinTypeForOrder answering nothing, the drop after the lift goes to C1.
func TestSetDownPick_AfterTheLiftStatesTheOrdersOwnCart(t *testing.T) {
	t.Parallel()
	for _, lifted := range []bool{false, true} {
		name := "before the lift"
		if lifted {
			name = "after the lift"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			testdb.SetupTestData(t, db)
			d, _ := newTestDispatcherWithResolver(t, db)
			prefix := "SDA0"
			if lifted {
				prefix = "SDA1"
			}
			other := &bins.BinType{Code: prefix + "-OTHER"}
			testutil.MustNoErr(t, db.CreateBinType(other), "another type")
			cartType := &bins.BinType{Code: prefix + "-CART"}
			testutil.MustNoErr(t, db.CreateBinType(cartType), "the cart's type")
			grp, err := db.CreateNodeGroup(prefix + "-G")
			testutil.MustNoErr(t, err, "the group")
			testdb.MarkGroup(t, db, grp)
			c1 := &nodes.Node{Name: prefix + "-C1", Enabled: true, ParentID: &grp}
			testutil.MustNoErr(t, db.CreateNode(c1), "C1")
			c2 := &nodes.Node{Name: prefix + "-C2", Enabled: true, ParentID: &grp}
			testutil.MustNoErr(t, db.CreateNode(c2), "C2")
			testutil.MustNoErr(t, db.SetNodeBinTypes(c1.ID, []int64{other.ID}), "C1 takes the other type")
			testutil.MustNoErr(t, db.SetNodeBinTypes(c2.ID, []int64{cartType.ID}), "C2 takes the cart's")
			pick := &nodes.Node{Name: prefix + "-P", Enabled: true}
			testutil.MustNoErr(t, db.CreateNode(pick), "the pickup")
			cart := createTestBinAtNode(t, db, "", pick.ID, prefix+"-BIN")
			_, err = db.Exec(`UPDATE bins SET bin_type_id=$1 WHERE id=$2`, cartType.ID, cart.ID)
			testutil.MustNoErr(t, err, "the cart's type")

			steps := []resolvedStep{{Action: protocol.ActionPickup, Node: pick.Name},
				{Action: protocol.ActionDropoff, Node: prefix + "-G"}}
			stepsJSON, err := json.Marshal(steps)
			testutil.MustNoErr(t, err, "the plan")
			o := &orders.Order{EdgeUUID: prefix + "-O", StationUID: "edge.sda", OrderType: protocol.OrderTypeComplex,
				Status: protocol.StatusInTransit, Quantity: 1, SourceNode: pick.Name, DeliveryNode: prefix + "-G",
				StepsJSON: string(stepsJSON)}
			testutil.MustNoErr(t, db.CreateOrder(o), "the order")
			testdb.SeedCarts(t, db, o.ID, map[int]int64{0: cart.ID})
			if lifted {
				_, err = db.Exec(`UPDATE bins SET node_id=NULL WHERE id=$1`, cart.ID)
				testutil.MustNoErr(t, err, "the robot lifts the cart off the pickup")
			}

			got, _, err := d.pure.ReComplexSteps(steps, plan.Need{Asker: reservations.AskerFor(o.ID, o.ID), Order: o.ID})
			testutil.MustNoErr(t, err, "re-resolve")
			if got[1].Node != c2.Name {
				t.Errorf("%s the drop into %s resolves to %s, want %s: the pick did not state the cart's type",
					name, prefix+"-G", got[1].Node, c2.Name)
			}
		})
	}
}
