//go:build docker

package engine

import (
	"shingo/protocol"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// settleFixture builds the shape the whole-order settle actually runs on: ONE
// complex order with two junction rows — a leg whose bin is already sitting at
// its destination, and a leg still in flight at _TRANSIT.
//
// That pairing is the swap, and it is not contrived. A swap's intermediate
// dropoff is recorded early, at the block report, by ApplyIntermediateStore —
// which deliberately KEEPS the claim because the order is coming back for the
// bin. The final leg is deferred to whole-order FINISHED. So by the time this
// settle runs, one of the order's bins is genuinely placed and claimed, and the
// other genuinely is not.
func settleFixture(t *testing.T, db *store.DB, tag string) (order *orders.Order, landed, inFlight *bins.Bin, destA, destB *nodes.Node) {
	t.Helper()
	bt := &bins.BinType{Code: tag + "-BT", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "lookup _TRANSIT (migration v15)")

	src := &nodes.Node{Name: tag + "-SRC", Enabled: true}
	destA = &nodes.Node{Name: tag + "-DEST-A", Enabled: true}
	destB = &nodes.Node{Name: tag + "-DEST-B", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(src), "create src")
	testutil.MustNoErr(t, db.CreateNode(destA), "create destA")
	testutil.MustNoErr(t, db.CreateNode(destB), "create destB")

	landed = &bins.Bin{BinTypeID: bt.ID, Label: tag + "-LANDED", NodeID: &destA.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(landed), "create landed bin")
	inFlight = &bins.Bin{BinTypeID: bt.ID, Label: tag + "-INFLIGHT", NodeID: &transit.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(inFlight), "create in-flight bin")

	order = testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = "complex"
		o.SourceNode = src.Name
		o.DeliveryNode = destB.Name
		o.Status = "delivered"
		o.StepsJSON = twoDropPlan(src.Name, destA.Name, destB.Name)
	})
	testdb.ClaimBinForTest(t, db, landed.ID, order.ID)
	testdb.ClaimBinForTest(t, db, inFlight.ID, order.ID)
	testdb.SeedCartRow(t, db, order.ID, landed.ID, 0, 1)   // the already-placed leg
	testdb.SeedCartRow(t, db, order.ID, inFlight.ID, 2, 3) // the in-flight leg
	return reloadOrder(t, db, order.ID), landed, inFlight, destA, destB
}

// twoDropPlan is a two-cart plan: a cart lifted at src set down at first (steps
// 0 and 1), another lifted at src set down at second (steps 2 and 3).
func twoDropPlan(src, first, second string) string {
	return `[{"action":"pickup","node":"` + src + `"},{"action":"dropoff","node":"` + first + `"},` +
		`{"action":"pickup","node":"` + src + `"},{"action":"dropoff","node":"` + second + `"}]`
}

// reloadOrder is the order as a reader loads it: its row and its carts.
func reloadOrder(t *testing.T, db *store.DB, id int64) *orders.Order {
	t.Helper()
	o, err := db.GetOrder(id)
	testutil.MustNoErr(t, err, "reload the order")
	return o
}

// TestMultiBinSettle_RefusalWritesNothing pins that a settlement which finds
// one leg's bin no longer the order's commits nothing: a dig works lanes and
// never reclaims a leg of another process's in-flight order, so a foreign bin
// in a settlement is an integrity failure, asserted before the commit. The
// good bin staying put is the whole assertion: it is the one a partial
// settlement would have written.
//
// Scar: settleCarts placed the bins that passed and then returned the
// refusals, so a swap lost half a delivery into the ledger and the Edge was
// never told of the bin that landed.
//
// MUTATION: delete the `if len(refusals) > 0 { return refusals }` guard and the
// good bin lands — a partial settlement, exactly as before.
func TestMultiBinSettle_RefusalWritesNothing(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewSuccessBackend())

	bt := &bins.BinType{Code: "PARTIAL-BT", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "lookup _TRANSIT")
	src := &nodes.Node{Name: "PARTIAL-SRC", Enabled: true}
	destA := &nodes.Node{Name: "PARTIAL-DEST-A", Enabled: true}
	destB := &nodes.Node{Name: "PARTIAL-DEST-B", Enabled: true}
	for _, n := range []*nodes.Node{src, destA, destB} {
		testutil.MustNoErr(t, db.CreateNode(n), "create "+n.Name)
	}

	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = "complex"
		o.SourceNode = src.Name
		o.DeliveryNode = destB.Name
		o.Status = "delivered"
		o.StepsJSON = twoDropPlan(src.Name, destA.Name, destB.Name)
	})

	// Leg one: genuinely this order's bin, in flight, ready to settle.
	good := &bins.Bin{BinTypeID: bt.ID, Label: "PARTIAL-GOOD", NodeID: &transit.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(good), "create good bin")
	testdb.ClaimBinForTest(t, db, good.ID, order.ID)

	// Leg two: the corruption. A bin this order's junction row still names, held by
	// somebody else and sitting nowhere near the destination.
	foreign := &bins.Bin{BinTypeID: bt.ID, Label: "PARTIAL-FOREIGN", NodeID: &src.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(foreign), "create foreign bin")
	// The rightful owner must be live and invisible to the scanner: a `queued`
	// order with no payload code is acquired by the running scanner, failed
	// structurally, and its claims released, which would read as the carrier
	// stealing it. `in_transit` is the real shape (a robot en route) and is
	// outside IsAcquiring, so nothing sweeps it.
	thief := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	if protocol.IsAcquiring(thief.Status) {
		t.Fatalf("fixture: the rightful owner is %q, which is in the acquiring set — the fulfillment "+
			"scanner will structurally fail it and release the very claim this test asserts on. That "+
			"is a RACE, so it will pass locally and flake in CI; keep this order out of {queued, "+
			"sourcing}", thief.Status)
	}
	testdb.ClaimBinForTest(t, db, foreign.ID, thief.ID)

	testdb.SeedCartRow(t, db, order.ID, good.ID, 0, 1)
	testdb.SeedCartRow(t, db, order.ID, foreign.ID, 2, 3)
	order = reloadOrder(t, db, order.ID)

	refusals := eng.settleCarts(order, order.FinalDrops())
	if len(refusals) != 1 {
		t.Fatalf("refusals = %d, want 1 — the foreign leg must be refused", len(refusals))
	}

	gotGood, err := db.GetBin(good.ID)
	testutil.MustNoErr(t, err, "reload the good bin")
	if gotGood.NodeID == nil || *gotGood.NodeID != transit.ID {
		t.Errorf("the good bin moved to %v — a settlement with a refused leg must write NOTHING, or "+
			"the order fails having already recorded half a delivery nobody was told about (D4)",
			gotGood.NodeID)
	}
	if gotGood.ClaimedBy == nil || *gotGood.ClaimedBy != order.ID {
		t.Errorf("the good bin's claim = %v, want order %d — nothing committed means the claim is "+
			"untouched too", gotGood.ClaimedBy, order.ID)
	}

	// And the foreign bin is not stolen on the way out.
	gotForeign, err := db.GetBin(foreign.ID)
	testutil.MustNoErr(t, err, "reload the foreign bin")
	if gotForeign.ClaimedBy == nil || *gotForeign.ClaimedBy != thief.ID {
		t.Errorf("the foreign bin's claim = %v, want its real owner order %d",
			gotForeign.ClaimedBy, thief.ID)
	}

	// THE REGRESSION GUARD, in the same shape minus the corruption: two in-flight
	// legs of one order settle exactly as before.
	healthy := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = "complex"
		o.SourceNode = src.Name
		o.DeliveryNode = destB.Name
		o.Status = "delivered"
		o.StepsJSON = twoDropPlan(src.Name, destA.Name, destB.Name)
	})
	one := &bins.Bin{BinTypeID: bt.ID, Label: "PARTIAL-OK1", NodeID: &transit.ID, Status: "available"}
	two := &bins.Bin{BinTypeID: bt.ID, Label: "PARTIAL-OK2", NodeID: &transit.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(one), "create ok1")
	testutil.MustNoErr(t, db.CreateBin(two), "create ok2")
	testdb.ClaimBinForTest(t, db, one.ID, healthy.ID)
	testdb.ClaimBinForTest(t, db, two.ID, healthy.ID)
	testdb.SeedCartRow(t, db, healthy.ID, one.ID, 0, 1)
	testdb.SeedCartRow(t, db, healthy.ID, two.ID, 2, 3)
	healthy = reloadOrder(t, db, healthy.ID)
	if rs := eng.settleCarts(healthy, healthy.FinalDrops()); len(rs) != 0 {
		t.Fatalf("healthy settlement refused %d legs, want 0", len(rs))
	}
	for _, want := range []struct {
		bin  *bins.Bin
		node *nodes.Node
	}{{one, destA}, {two, destB}} {
		got, err := db.GetBin(want.bin.ID)
		testutil.MustNoErr(t, err, "reload settled bin")
		if got.NodeID == nil || *got.NodeID != want.node.ID {
			t.Errorf("bin %s is at %v, want %s — the healthy settlement must land both legs exactly "+
				"as before", want.bin.Label, got.NodeID, want.node.Name)
		}
	}
}

// TestMultiBinSettle_TheCompletionNetDeletesNoRow pins that the completion net
// deletes no row, whatever the order's status reads: unset
// (protocol.IsTerminal("") is true) or genuinely terminal. An order's carts are
// its record for its whole life and after.
//
// Scar: an order whose status did not load was treated as finished and its
// rows deleted, the evidence two specimens later needed to be reconstructed.
//
// MUTATION: put a DeleteOrderBins back into the net and either arm fires.
func TestMultiBinSettle_TheCompletionNetDeletesNoRow(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewSuccessBackend())

	for _, status := range []string{"", "confirmed"} {
		order, _, _, _, _ := settleFixture(t, db, "D3-"+status)
		if _, err := db.Exec(`UPDATE orders SET status=$2 WHERE id=$1`, order.ID, status); err != nil {
			t.Fatalf("set status %q: %v", status, err)
		}
		order.Status = protocol.Status(status)

		eng.completionNet(order, order.FinalDrops())

		if rows := testdb.CartRowBins(t, db, order.ID); len(rows) != 2 {
			t.Errorf("status %q: rows after the completion net = %v, want both carts' rows kept", status, rows)
		}
	}
}

// TestMultiBinSettle_LandedBinGetsNoInstruction pins the arrived check at the
// delivery-time settle: a bin already at its drop gets no instruction, so the
// settle cannot write over a position the fleet reported, and a repeated
// `delivered` (the at-least-once shape, claim already released) is not logged
// as a refusal. Skipping strands no claim: TerminalizeOrderWithReason clears
// claimed_by for every bin the order holds and stamps anomaly_at only on bins
// still at _TRANSIT.
//
// MUTATION: delete the binAlreadyAt skip and the landed bin's claim assertion
// fires — the settle re-places it and unclaims it.
func TestMultiBinSettle_LandedBinGetsNoInstruction(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewSuccessBackend())

	order, landed, inFlight, destA, destB := settleFixture(t, db, "SETTLE1")

	if len(order.Carts) != 2 {
		t.Fatalf("the order's carts = %d, want 2", len(order.Carts))
	}

	refusals := eng.settleCarts(order, order.FinalDrops())
	if len(refusals) != 0 {
		t.Fatalf("refusals = %d, want 0 — both legs are this order's own bins", len(refusals))
	}
	// The RETURNED slice is what this test may assert on. ArrivalRefusalTally is a
	// process-global instrument that every parallel sibling writes to, so a test
	// that reads it is asserting on the rest of the suite — which is how this file
	// first went red.

	// THE LANDED LEG — no instruction was built for it, so the settle neither
	// re-placed it nor released its claim. The retained claim is the observable:
	// ApplyMultiBinArrival unclaims every bin it touches, so a claim that survives
	// proves the bin was never in the batch.
	gotLanded, err := db.GetBin(landed.ID)
	testutil.MustNoErr(t, err, "reload the landed bin")
	if gotLanded.NodeID == nil || *gotLanded.NodeID != destA.ID {
		t.Errorf("landed bin is at %v, want destA (%d) — it must not be moved by a settle that "+
			"had nothing to place", gotLanded.NodeID, destA.ID)
	}
	if gotLanded.ClaimedBy == nil || *gotLanded.ClaimedBy != order.ID {
		t.Errorf("landed bin claim = %v, want order %d still holding it — the settle skipped this bin "+
			"entirely, and TerminalizeOrderWithReason is what releases it", gotLanded.ClaimedBy, order.ID)
	}

	// THE REGRESSION GUARD. The leg that has NOT landed settles exactly as before:
	// placed at its destination, claim released, in the same call.
	gotFlight, err := db.GetBin(inFlight.ID)
	testutil.MustNoErr(t, err, "reload the in-flight bin")
	if gotFlight.NodeID == nil || *gotFlight.NodeID != destB.ID {
		t.Errorf("in-flight bin is at %v, want destB (%d) — the healthy leg must still settle",
			gotFlight.NodeID, destB.ID)
	}
	if gotFlight.ClaimedBy != nil {
		t.Errorf("in-flight bin still claimed by %d — a settled bin releases its claim in the arrival tx",
			*gotFlight.ClaimedBy)
	}
}

// TestMultiBinSettle_CompoundChildScopesItsUnclaim pins that
// ApplyMultiBinArrival's unclaim is live, by running its caller: refuseArrival
// exempts a compound child, so a dig leg reaches the writer with whatever
// claim is on the bin. A stranger's claim must survive; a same-compound
// sibling's must be released, or re-reservation stalls.
//
// Scar: on the lane-stress rig a dig leg setting a bin down wiped another
// order's claim on it, through the single-bin door first.
//
// MUTATION (verified): make the claimed_by predicate in ApplyMultiBinArrival
// always true — i.e. restore the unconditional unclaim — and the STRANGER arm
// fires with the rig's own failure, "claimed by nobody, not by this order".
// Delete the EXISTS clause instead and the SIBLING arm fires.
func TestMultiBinSettle_CompoundChildScopesItsUnclaim(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	eng := newTestEngine(t, db, testdb.NewSuccessBackend())

	bt := &bins.BinType{Code: "SCOPE-BT", Description: "tote"}
	testutil.MustNoErr(t, db.CreateBinType(bt), "create bin type")
	transit, err := db.GetNodeByName(domain.TransitNodeName)
	testutil.MustNoErr(t, err, "lookup _TRANSIT")
	src := &nodes.Node{Name: "SCOPE-SRC", Enabled: true}
	destF := &nodes.Node{Name: "SCOPE-DEST-F", Enabled: true}
	destS := &nodes.Node{Name: "SCOPE-DEST-S", Enabled: true}
	for _, n := range []*nodes.Node{src, destF, destS} {
		testutil.MustNoErr(t, db.CreateNode(n), "create "+n.Name)
	}

	// The compound: a parent and the child leg doing the placing.
	parent := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = "complex"
		o.Status = "in_transit"
	})
	child := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = "complex"
		o.ParentOrderID = &parent.ID
		o.SourceNode = src.Name
		o.DeliveryNode = destS.Name
		o.Status = "delivered"
		o.StepsJSON = twoDropPlan(src.Name, destF.Name, destS.Name)
	})

	// Both claim holders stay OUT of the acquiring set, for the reason spelled
	// out in TestMultiBinSettle_RefusalWritesNothing: a `queued` order with no
	// payload code is structurally failed by the running fulfillment scanner,
	// and failing it releases the very claim these arms assert on. That is a
	// race that passes locally and flakes in CI.
	sibling := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.ParentOrderID = &parent.ID
		o.Status = "in_transit"
	})
	stranger := testdb.CreateOrder(t, db, func(o *orders.Order) { o.Status = "in_transit" })
	for _, o := range []*orders.Order{sibling, stranger} {
		if protocol.IsAcquiring(o.Status) {
			t.Fatalf("fixture: claim holder is %q, which is in the acquiring set — the scanner will "+
				"fail it and release the claim under test; keep it out of {queued, sourcing}", o.Status)
		}
	}

	// ARM 1 — a STRANGER's claim. Not a sibling, not the placer. This is the
	// blocker bin an ordinary demand had already claimed.
	foreign := &bins.Bin{BinTypeID: bt.ID, Label: "SCOPE-FOREIGN", NodeID: &transit.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(foreign), "create foreign bin")
	testdb.ClaimBinForTest(t, db, foreign.ID, stranger.ID)
	testdb.SeedCartRow(t, db, child.ID, foreign.ID, 0, 1) // the stranger-claimed leg

	// ARM 2 — a SIBLING's claim, which the compound exemption must still clear.
	shared := &bins.Bin{BinTypeID: bt.ID, Label: "SCOPE-SIBLING", NodeID: &transit.ID, Status: "available"}
	testutil.MustNoErr(t, db.CreateBin(shared), "create sibling-claimed bin")
	testdb.ClaimBinForTest(t, db, shared.ID, sibling.ID)
	testdb.SeedCartRow(t, db, child.ID, shared.ID, 2, 3) // the sibling-claimed leg

	child = reloadOrder(t, db, child.ID)
	if len(child.Carts) != 2 {
		t.Fatalf("the child's carts = %d, want 2", len(child.Carts))
	}

	refusals := eng.settleCarts(child, child.FinalDrops())

	// Zero refusals on a batch where both bins are claimed by someone other
	// than the placer is the caller precondition being absent: the writer's
	// unclaim is the only guard. If this reads non-zero the guard has been
	// tightened and the writer's scoping is belt-and-braces.
	if len(refusals) != 0 {
		t.Fatalf("refusals = %d, want 0 — refuseArrival exempts compound children "+
			"(order.ParentOrderID != nil) from the ownership question entirely, so this batch "+
			"must reach the writer unguarded. A refusal here means the caller now guards this "+
			"path and the dispute has moved.", len(refusals))
	}

	// ARM 1: placed, and the stranger still owns it. Attribution never blocks
	// transport — the bin lands either way — but the order coming for it keeps
	// its claim.
	gotForeign, err := db.GetBin(foreign.ID)
	testutil.MustNoErr(t, err, "reload the stranger-claimed bin")
	if gotForeign.NodeID == nil || *gotForeign.NodeID != destF.ID {
		t.Errorf("stranger-claimed bin is at %v, want destF (%d) — the placement itself is never "+
			"refused; only the claim is spared", gotForeign.NodeID, destF.ID)
	}
	if gotForeign.ClaimedBy == nil {
		t.Errorf("stranger-claimed bin: claim cleared by a compound child that does not own it. " +
			"This is the 445f79eb defect reached through the multi-bin door — the stranger next " +
			"picks up its OWN bin with no claim on it, its intermediate set-down finds 0 bins in " +
			"transit under this claim, and final delivery refuses a robot carrying a bin nobody owns.")
	} else if *gotForeign.ClaimedBy != stranger.ID {
		t.Errorf("stranger-claimed bin claim = %d, want stranger %d", *gotForeign.ClaimedBy, stranger.ID)
	}

	// ARM 2: placed, and the sibling's claim IS cleared. Same compound is the
	// same owner; leaving it would strand the bin claimed until the compound
	// terminalized and stall re-reservation of bins the dig has finished with.
	gotShared, err := db.GetBin(shared.ID)
	testutil.MustNoErr(t, err, "reload the sibling-claimed bin")
	if gotShared.NodeID == nil || *gotShared.NodeID != destS.ID {
		t.Errorf("sibling-claimed bin is at %v, want destS (%d)", gotShared.NodeID, destS.ID)
	}
	if gotShared.ClaimedBy != nil {
		t.Errorf("sibling-claimed bin still claimed by %d — each leg claims its bin at its hand, for "+
			"every step in one transaction and the last write wins, so a leg routinely finds a "+
			"SIBLING's id on the bin it is putting down. Same compound is the same owner: scoping "+
			"strictly to the placer stalls re-reservation of bins the dig has finished with.",
			*gotShared.ClaimedBy)
	}
}
