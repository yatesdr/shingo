//go:build docker

package dispatch

import (
	"strings"
	"testing"
	"time"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

// A swap's supply picks its bin knowing where the returning carrier lands
// (returnLiftFrom, plan.Need.LiftFrom): at a dedicated loader with a pinned
// home per part and buffers, it lifts the incoming part's cart that frees a
// spot the returning cart can take.
//
// At Hopkinsville a changeover lifted the incoming part's oldest cart from its
// pinned home, which will not take the outgoing part, with the outgoing home
// and both buffers full, and the pair waited until cancelled while the
// incoming part's other cart stood in a buffer.

// stbLoader is a dedicated consume loader with two pinned homes, one per part,
// and two buffers.
type stbLoader struct {
	homeIn, homeOut, buf1, buf2 *nodes.Node
	group                       string // the group its positions stand in; "" when the routing names a spot
}

// named is how the line's routing names the loader for a cart of home's part:
// the home itself, or the loader's group.
func (l stbLoader) named(home *nodes.Node) string {
	if l.group != "" {
		return l.group
	}
	return home.Name
}

// stbEachNaming runs a case twice, each in its own database: the routing names
// one of the loader's homes, and it names the loader's group. The rule is the
// loader's, so both must come out the same.
func stbEachNaming(t *testing.T, run func(t *testing.T, db *store.DB, l stbLoader)) {
	t.Helper()
	for _, grouped := range []bool{false, true} {
		name := "names a spot"
		if grouped {
			name = "names the group"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := testDB(t)
			l := stbFixture(t, db)
			if grouped {
				gid, err := db.CreateNodeGroup("STB-LOADER")
				testutil.MustNoErr(t, err, "the loader's group")
				for _, n := range []*nodes.Node{l.homeIn, l.homeOut, l.buf1, l.buf2} {
					testutil.MustNoErr(t, db.ReparentNode(n.ID, &gid, 0), "put "+n.Name+" in the loader's group")
				}
				l.group = "STB-LOADER"
			}
			run(t, db, l)
		})
	}
}

func stbFixture(t *testing.T, db *store.DB) stbLoader {
	t.Helper()
	testdb.SetupTestData(t, db)
	for _, code := range []string{"PART-IN", "PART-OUT", "PART-Z"} {
		testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: code, Description: code, UOPCapacity: 100}), "payload "+code)
	}
	l := stbLoader{
		homeIn: prNode(t, db, "STB-HOME-IN"), homeOut: prNode(t, db, "STB-HOME-OUT"),
		buf1: prNode(t, db, "STB-BUF-1"), buf2: prNode(t, db, "STB-BUF-2"),
	}
	loaderID, err := db.CreateLoader(store.Loader{Name: "STB", Role: "consume", Layout: "dedicated_positions", Replenishment: "operator"})
	testutil.MustNoErr(t, err, "create loader")
	for _, h := range []store.LoaderHome{
		{LoaderID: loaderID, PositionNodeID: l.homeIn.ID, PayloadCode: "PART-IN", Kind: loaders.HomeKindHome},
		{LoaderID: loaderID, PositionNodeID: l.homeOut.ID, PayloadCode: "PART-OUT", Kind: loaders.HomeKindHome},
		{LoaderID: loaderID, PositionNodeID: l.buf1.ID, Kind: loaders.HomeKindBuffer},
		{LoaderID: loaderID, PositionNodeID: l.buf2.ID, Kind: loaders.HomeKindBuffer},
	} {
		testutil.MustNoErr(t, db.UpsertLoaderHome(h), "loader member")
	}
	return l
}

// stbSubmit sends a changeover-shaped pair through the real intake: the supply
// fetches incoming from its home (the anchor), stages, waits, delivers to the
// line; the return lifts the line's carrier and takes it to returnTo.
func stbSubmit(d *Dispatcher, prefix, incoming, outgoing, line, stage, supplySrc, returnTo string) {
	prSubmitLeg(d, prefix+"-supply", prefix+"-return", incoming, line,
		prPick(supplySrc), prDropExcl(stage), prWait(stage), prPick(stage), prDrop(line))
	prSubmitLeg(d, prefix+"-return", prefix+"-supply", outgoing, line,
		prWait(line), prPick(line), prDrop(returnTo))
}

// stbRecorded counts the swap_through_buffer records written for an order.
func stbRecorded(t *testing.T, db *store.DB, orderID int64) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(`SELECT COUNT(*) FROM recovery_actions
		WHERE action='swap_through_buffer' AND target_type='order' AND target_id=$1`, orderID).Scan(&n), "count records")
	return n
}

// The incident: the incoming part's cart in a buffer is taken over its older
// cart in the pinned home, and the returning carrier lands on that buffer.
func TestSwapThroughBuffer_ChangeoverTakesTheBufferCart(t *testing.T) {
	t.Parallel()
	stbEachNaming(t, func(t *testing.T, db *store.DB, l stbLoader) {
		d, _ := newTestDispatcherWithResolver(t, db)
		line, stage := prNode(t, db, "STB1-LINE"), prNode(t, db, "STB1-STAGE")
		now := time.Now().UTC()
		homeCart := makeLoaderBin(t, db, "PART-IN", l.homeIn.ID, "stb1-in-home", 80, now.Add(-72*time.Hour))
		bufCart := makeLoaderBin(t, db, "PART-IN", l.buf1.ID, "stb1-in-buffer", 32, now.Add(-48*time.Hour))
		makeLoaderBin(t, db, "PART-OUT", l.homeOut.ID, "stb1-out-spare", 90, now.Add(-24*time.Hour))
		makeLoaderBin(t, db, "PART-Z", l.buf2.ID, "stb1-other-partial", 40, now.Add(-24*time.Hour))
		bt, err := db.GetBinTypeByCode("DEFAULT")
		testutil.MustNoErr(t, err, "bin type")
		prResident(t, db, line, bt.ID, "PART-OUT", "stb1-outgoing")

		stbSubmit(d, "stb1", "PART-IN", "PART-OUT", line.Name, stage.Name, l.named(l.homeIn), l.named(l.homeOut))
		prScanPass(t, d, db, "stb1-return", "stb1-supply")

		supply, ret := prReloadUUID(t, db, "stb1-supply"), prReloadUUID(t, db, "stb1-return")
		if supply.VendorOrderID == "" || ret.VendorOrderID == "" {
			t.Fatalf("the pair did not go: supply %s cause=%q reason=%q, return %s cause=%q reason=%q",
				supply.Status, supply.QueueCause, supply.QueueReason, ret.Status, ret.QueueCause, ret.QueueReason)
		}
		if supply.SourceNode != l.buf1.Name {
			t.Errorf("supply lifts %s, want the buffer cart at %s", supply.SourceNode, l.buf1.Name)
		}
		if ret.DeliveryNode != l.buf1.Name {
			t.Errorf("return lands %s, want the buffer %s its supply empties", ret.DeliveryNode, l.buf1.Name)
		}
		if fd := vsFinalDrop(t, ret); fd.Vacate == nil || fd.Vacate.Bin != bufCart.ID || fd.Vacate.Partner != supply.ID {
			t.Errorf("return's drop stamp = %+v, want bin %d lifted first by partner %d", fd.Vacate, bufCart.ID, supply.ID)
		}
		vsBinAt(t, db, homeCart.ID, l.homeIn.ID, nil, "the older home cart is passed over")
		if n := stbRecorded(t, db, supply.ID); n != 1 {
			t.Errorf("swap_through_buffer records for the supply = %d, want 1", n)
		}
	})
}

// A return with room keeps plain FIFO: a free buffer takes the returning
// carrier, and the supply lifts the incoming part's oldest cart from its home.
func TestSwapThroughBuffer_FIFOWhenTheReturnHasRoom(t *testing.T) {
	t.Parallel()
	stbEachNaming(t, func(t *testing.T, db *store.DB, l stbLoader) {
		d, _ := newTestDispatcherWithResolver(t, db)
		line, stage := prNode(t, db, "STB2-LINE"), prNode(t, db, "STB2-STAGE")
		now := time.Now().UTC()
		makeLoaderBin(t, db, "PART-IN", l.homeIn.ID, "stb2-in-home", 80, now.Add(-72*time.Hour))
		makeLoaderBin(t, db, "PART-IN", l.buf1.ID, "stb2-in-buffer", 32, now.Add(-48*time.Hour))
		makeLoaderBin(t, db, "PART-OUT", l.homeOut.ID, "stb2-out-spare", 90, now.Add(-24*time.Hour))
		bt, err := db.GetBinTypeByCode("DEFAULT")
		testutil.MustNoErr(t, err, "bin type")
		prResident(t, db, line, bt.ID, "PART-OUT", "stb2-outgoing")

		stbSubmit(d, "stb2", "PART-IN", "PART-OUT", line.Name, stage.Name, l.named(l.homeIn), l.named(l.homeOut))
		prScanPass(t, d, db, "stb2-return", "stb2-supply")

		supply, ret := prReloadUUID(t, db, "stb2-supply"), prReloadUUID(t, db, "stb2-return")
		if supply.VendorOrderID == "" || ret.VendorOrderID == "" {
			t.Fatalf("the pair did not go: supply cause=%q, return cause=%q", supply.QueueCause, ret.QueueCause)
		}
		if supply.SourceNode != l.homeIn.Name {
			t.Errorf("supply lifts %s, want FIFO's oldest cart at %s", supply.SourceNode, l.homeIn.Name)
		}
		if ret.DeliveryNode != l.buf2.Name {
			t.Errorf("return lands %s, want the free buffer %s", ret.DeliveryNode, l.buf2.Name)
		}
		if n := stbRecorded(t, db, supply.ID); n != 0 {
			t.Errorf("swap_through_buffer records = %d, want none: FIFO's pick stood", n)
		}
	})
}

// A steady-state swap is unchanged: the returning carrier is the same part, so
// its own home is a spot that takes it, and FIFO's pick there stands.
func TestSwapThroughBuffer_SteadyStateSwapUnchanged(t *testing.T) {
	t.Parallel()
	stbEachNaming(t, func(t *testing.T, db *store.DB, l stbLoader) {
		d, _ := newTestDispatcherWithResolver(t, db)
		line, stage := prNode(t, db, "STB3-LINE"), prNode(t, db, "STB3-STAGE")
		now := time.Now().UTC()
		makeLoaderBin(t, db, "PART-IN", l.homeIn.ID, "stb3-in-home", 80, now.Add(-72*time.Hour))
		makeLoaderBin(t, db, "PART-IN", l.buf1.ID, "stb3-in-buffer", 32, now.Add(-48*time.Hour))
		makeLoaderBin(t, db, "PART-Z", l.buf2.ID, "stb3-other-partial", 40, now.Add(-24*time.Hour))
		bt, err := db.GetBinTypeByCode("DEFAULT")
		testutil.MustNoErr(t, err, "bin type")
		prResident(t, db, line, bt.ID, "PART-IN", "stb3-spent")

		stbSubmit(d, "stb3", "PART-IN", "PART-IN", line.Name, stage.Name, l.named(l.homeIn), l.named(l.homeIn))
		prScanPass(t, d, db, "stb3-return", "stb3-supply")

		supply, ret := prReloadUUID(t, db, "stb3-supply"), prReloadUUID(t, db, "stb3-return")
		if supply.VendorOrderID == "" || ret.VendorOrderID == "" {
			t.Fatalf("the pair did not go: supply cause=%q, return cause=%q", supply.QueueCause, ret.QueueCause)
		}
		if supply.SourceNode != l.homeIn.Name || ret.DeliveryNode != l.homeIn.Name {
			t.Errorf("supply lifts %s and return lands %s, want both at its home %s (unchanged)",
				supply.SourceNode, ret.DeliveryNode, l.homeIn.Name)
		}
		if n := stbRecorded(t, db, supply.ID); n != 0 {
			t.Errorf("swap_through_buffer records = %d, want none", n)
		}
	})
}

// No cart of the incoming part on a spot that takes the returning carrier:
// the return waits, as before, and its sentence names the spots to empty.
func TestSwapThroughBuffer_NoBufferCartWaitsAndSaysWhatToEmpty(t *testing.T) {
	t.Parallel()
	stbEachNaming(t, func(t *testing.T, db *store.DB, l stbLoader) {
		d, _ := newTestDispatcherWithResolver(t, db)
		line, stage := prNode(t, db, "STB4-LINE"), prNode(t, db, "STB4-STAGE")
		now := time.Now().UTC()
		makeLoaderBin(t, db, "PART-IN", l.homeIn.ID, "stb4-in-home", 80, now.Add(-72*time.Hour))
		makeLoaderBin(t, db, "PART-OUT", l.homeOut.ID, "stb4-out-spare", 90, now.Add(-24*time.Hour))
		makeLoaderBin(t, db, "PART-Z", l.buf1.ID, "stb4-z-1", 40, now.Add(-24*time.Hour))
		makeLoaderBin(t, db, "PART-Z", l.buf2.ID, "stb4-z-2", 40, now.Add(-24*time.Hour))
		bt, err := db.GetBinTypeByCode("DEFAULT")
		testutil.MustNoErr(t, err, "bin type")
		prResident(t, db, line, bt.ID, "PART-OUT", "stb4-outgoing")

		stbSubmit(d, "stb4", "PART-IN", "PART-OUT", line.Name, stage.Name, l.named(l.homeIn), l.named(l.homeOut))
		prScanPass(t, d, db, "stb4-return", "stb4-supply")

		supply, ret := prReloadUUID(t, db, "stb4-supply"), prReloadUUID(t, db, "stb4-return")
		if supply.VendorOrderID != "" || ret.VendorOrderID != "" {
			t.Fatalf("the pair went with nowhere for the return to land: supply %q, return %q",
				supply.VendorOrderID, ret.VendorOrderID)
		}
		if ret.QueueCause != string(CauseLoaderParkNoSlot) {
			t.Errorf("return waits on %q, want %q", ret.QueueCause, CauseLoaderParkNoSlot)
		}
		for _, want := range []string{"empty one of ", l.homeOut.Name, l.buf1.Name, l.buf2.Name, " and it goes"} {
			if !strings.Contains(ret.QueueReason, want) {
				t.Errorf("return's sentence = %q, want it to say %q", ret.QueueReason, want)
			}
		}
		if strings.Contains(ret.QueueReason, l.homeIn.Name) {
			t.Errorf("return's sentence = %q names %s, which does not take the returning cart", ret.QueueReason, l.homeIn.Name)
		}
		if n := stbRecorded(t, db, supply.ID); n != 0 {
			t.Errorf("swap_through_buffer records = %d, want none: nothing was swapped", n)
		}
	})
}

// A waiting pair picks its cart again every pass: another order had the buffer's
// cart of the incoming part, so the return found nowhere to land; that order
// lets it go, and the pair already queued on the home cart lifts the buffer's.
func TestSwapThroughBuffer_AWaitingPairPicksAgain(t *testing.T) {
	t.Parallel()
	stbEachNaming(t, func(t *testing.T, db *store.DB, l stbLoader) {
		d, _ := newTestDispatcherWithResolver(t, db)
		line, stage := prNode(t, db, "STB5-LINE"), prNode(t, db, "STB5-STAGE")
		now := time.Now().UTC()
		makeLoaderBin(t, db, "PART-IN", l.homeIn.ID, "stb5-in-home", 80, now.Add(-72*time.Hour))
		makeLoaderBin(t, db, "PART-OUT", l.homeOut.ID, "stb5-out-spare", 90, now.Add(-24*time.Hour))
		bufCart := makeLoaderBin(t, db, "PART-IN", l.buf1.ID, "stb5-in-buffer", 32, now.Add(-48*time.Hour))
		makeLoaderBin(t, db, "PART-Z", l.buf2.ID, "stb5-z", 40, now.Add(-24*time.Hour))
		holder := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "stb5-holder" })
		testdb.ReserveBin(t, db, holder.ID, bufCart.ID)
		bt, err := db.GetBinTypeByCode("DEFAULT")
		testutil.MustNoErr(t, err, "bin type")
		prResident(t, db, line, bt.ID, "PART-OUT", "stb5-outgoing")

		stbSubmit(d, "stb5", "PART-IN", "PART-OUT", line.Name, stage.Name, l.named(l.homeIn), l.named(l.homeOut))
		prScanPass(t, d, db, "stb5-return", "stb5-supply")
		prScanPass(t, d, db, "stb5-return", "stb5-supply")
		if o := prReloadUUID(t, db, "stb5-supply"); o.VendorOrderID != "" || o.SourceNode != l.homeIn.Name {
			t.Fatalf("while another order has the buffer cart: supply lifts %s, vendor order %q; want it waiting on the home cart at %s",
				o.SourceNode, o.VendorOrderID, l.homeIn.Name)
		}

		testutil.MustNoErr(t, db.ReleaseReservation(holder.ID, bufCart.ID), "the other order lets the buffer cart go")
		prScanPass(t, d, db, "stb5-return", "stb5-supply")

		supply, ret := prReloadUUID(t, db, "stb5-supply"), prReloadUUID(t, db, "stb5-return")
		if supply.VendorOrderID == "" || ret.VendorOrderID == "" {
			t.Fatalf("the waiting pair did not go: supply lifts %s cause=%q, return cause=%q reason=%q",
				supply.SourceNode, supply.QueueCause, ret.QueueCause, ret.QueueReason)
		}
		if supply.SourceNode != l.buf1.Name || ret.DeliveryNode != l.buf1.Name {
			t.Errorf("supply lifts %s and return lands %s, want both at the buffer %s",
				supply.SourceNode, ret.DeliveryNode, l.buf1.Name)
		}
		if n := stbRecorded(t, db, supply.ID); n != 1 {
			t.Errorf("swap_through_buffer records for the supply = %d, want 1", n)
		}
	})
}

// Two positions change over together, each with a cart of the incoming part in
// a buffer: each pair swaps through a buffer of its own.
func TestSwapThroughBuffer_TwoPairsTakeABufferEach(t *testing.T) {
	t.Parallel()
	stbEachNaming(t, func(t *testing.T, db *store.DB, l stbLoader) {
		d, _ := newTestDispatcherWithResolver(t, db)
		now := time.Now().UTC()
		makeLoaderBin(t, db, "PART-IN", l.homeIn.ID, "stb6-in-home", 80, now.Add(-72*time.Hour))
		makeLoaderBin(t, db, "PART-OUT", l.homeOut.ID, "stb6-out-spare", 90, now.Add(-24*time.Hour))
		makeLoaderBin(t, db, "PART-IN", l.buf1.ID, "stb6-in-buffer-1", 32, now.Add(-48*time.Hour))
		makeLoaderBin(t, db, "PART-IN", l.buf2.ID, "stb6-in-buffer-2", 40, now.Add(-47*time.Hour))
		bt, err := db.GetBinTypeByCode("DEFAULT")
		testutil.MustNoErr(t, err, "bin type")
		pairs := []string{"stb6a", "stb6b"}
		for _, p := range pairs {
			line, stage := prNode(t, db, p+"-LINE"), prNode(t, db, p+"-STAGE")
			prResident(t, db, line, bt.ID, "PART-OUT", p+"-outgoing")
			stbSubmit(d, p, "PART-IN", "PART-OUT", line.Name, stage.Name, l.named(l.homeIn), l.named(l.homeOut))
		}
		landed := map[string]bool{}
		for _, p := range pairs {
			prScanPass(t, d, db, p+"-return", p+"-supply")
			supply, ret := prReloadUUID(t, db, p+"-supply"), prReloadUUID(t, db, p+"-return")
			if supply.VendorOrderID == "" || ret.VendorOrderID == "" {
				t.Fatalf("%s did not go: supply lifts %s cause=%q, return cause=%q reason=%q",
					p, supply.SourceNode, supply.QueueCause, ret.QueueCause, ret.QueueReason)
			}
			if supply.SourceNode != ret.DeliveryNode {
				t.Errorf("%s: supply lifts %s, return lands %s; want the return on the spot its supply empties",
					p, supply.SourceNode, ret.DeliveryNode)
			}
			landed[ret.DeliveryNode] = true
		}
		if !landed[l.buf1.Name] || !landed[l.buf2.Name] {
			t.Errorf("the returns landed at %v, want one on each buffer", landed)
		}
	})
}
