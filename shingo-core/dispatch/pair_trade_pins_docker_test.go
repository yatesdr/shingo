//go:build docker

package dispatch

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// pair_trade_pins_docker_test.go — what the Edge's coordinated pairs and the
// compound advance do today, pinned before a home clear's two-robot trade is
// built beside them. The trade's legs are compound children: the scanner skips
// a child before its coordinated branch, so none of them reaches pair
// admission (complex_pair.go) or the vacated-slot rule (vacated_slot.go).
// These pins say those stay as they are.

// TestPairPin_MutualTradeAtALoaderRePlacesTheBufferLeg: two Edge complex legs
// of one dedicated loader, each lifting before its first wait and each
// dropping where the other lifts, with every buffer full. Since brief J J3 the
// loader park asks each set-down whether its spot is clear at its step,
// crediting the live sibling's plan (plan.Planner.ClearAtStep): each leg's
// spot holds one cart the other lifts, so each keeps the drop it was authored
// with, and both go in the one pass. Since the owner's ruling Q1 (2026-11-29)
// a credited lift sent at dispatch is stamped where the sibling holds its bin:
// the leg prepared second (mt-b) is handed its partner's claimed lift and is
// stamped with it; the leg prepared first reads its sibling from the store
// before the sibling holds the home's cart, and is credited unstamped. Both
// lifts come before both waits, so neither hold waits on a release
// (plan/vacated.go, "mutual stamps do not wedge"). Before J3 the leg lifting
// the buffer was re-pointed back onto the buffer its own pickup vacates (an
// own-lift stamp, Partner 0), and both legs named that one buffer.
//
// RECORDED, NOT ENDORSED: a trade, and nothing but the station's two releases
// orders each set-down after the other's lift (the class of g-line's A2, which
// the owner ruled the fleet manager sequences, R177). No Edge door authors
// this shape today. The pin exists so that any change to pair admission or the
// loader park shows up here; the home clear's trade does not come this way.
func TestPairPin_MutualTradeAtALoaderRePlacesTheBufferLeg(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	home, buffer, _, _ := parkFixture(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewTrackingBackend())
	stageA, stageB := prNode(t, db, "MT-STAGE-A"), prNode(t, db, "MT-STAGE-B")
	now := time.Now().UTC()
	makeLoaderBin(t, db, "PART-X", home.ID, "mt-home-full", 10, now)
	bufferBin := makeLoaderBin(t, db, "PART-X", buffer.ID, "mt-buffer-full", 10, now.Add(-time.Hour))

	prSubmitLeg(d, "mt-a", "mt-b", "PART-X", home.Name,
		prPick(buffer.Name), prWait(stageA.Name), prDrop(home.Name))
	prSubmitLeg(d, "mt-b", "mt-a", "PART-X", home.Name,
		prPick(home.Name), prWait(stageB.Name), prDrop(buffer.Name))
	prScanPass(t, d, db, "mt-b", "mt-a")

	a, b := prReloadUUID(t, db, "mt-a"), prReloadUUID(t, db, "mt-b")
	if a.VendorOrderID == "" || b.VendorOrderID == "" {
		t.Fatalf("the pair did not go in one pass: a %s vendor=%q cause=%q, b %s vendor=%q cause=%q",
			a.Status, a.VendorOrderID, a.QueueCause, b.Status, b.VendorOrderID, b.QueueCause)
	}
	if fd := vsFinalDrop(t, a); a.DeliveryNode != home.Name || fd.Node != home.Name || fd.Vacate != nil || fd.Anchor != "" {
		t.Errorf("the leg lifting the buffer drops on %s (stamp %+v, anchor %q), want %s, whose cart its partner "+
			"lifts, unstamped and unanchored", fd.Node, fd.Vacate, fd.Anchor, home.Name)
	}
	if fd := vsFinalDrop(t, b); b.DeliveryNode != buffer.Name || fd.Node != buffer.Name || fd.Vacate == nil ||
		fd.Vacate.Partner != a.ID || fd.Vacate.Bin != bufferBin.ID {
		t.Errorf("the leg lifting the home drops on %s (stamp %+v), want %s, whose cart (bin %d) its partner "+
			"lifts, stamped with that lift", fd.Node, fd.Vacate, buffer.Name, bufferBin.ID)
	}
}

// TestCompoundPin_AdvanceSendsOneLegPerCall: two plain-move children, both
// admissible, none carrying a stored vacate wait. One advance sends exactly
// the first by sequence and returns; the next advance sends the second. The
// trade's continuation must not change this for any other child.
func TestCompoundPin_AdvanceSendsOneLegPerCall(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	src2 := prNode(t, db, "ONE-SRC-2")
	parent := &orders.Order{EdgeUUID: "one-per-call-parent", StationUID: "line-1",
		OrderType: OrderTypeRetrieve, Status: protocol.StatusReshuffling, Quantity: 1}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create parent")
	var kids []*orders.Order
	for i, src := range []string{sd.StorageNode.Name, src2.Name} {
		c := &orders.Order{EdgeUUID: "one-per-call-child" + string(rune('1'+i)), StationUID: "line-1",
			OrderType: OrderTypeMove, Status: StatusPending, Quantity: 1,
			ParentOrderID: &parent.ID, Sequence: i + 1, SourceNode: src, DeliveryNode: sd.LineNode.Name}
		testutil.MustNoErr(t, db.CreateOrder(c), "create child")
		kids = append(kids, c)
	}
	backend := testdb.NewTrackingBackend()
	d, _ := newTestDispatcher(t, db, backend)

	sent := func() (n int, first bool) {
		for i, k := range kids {
			if prReload(t, db, k.ID).VendorOrderID != "" {
				n++
				first = first || i == 0
			}
		}
		return n, first
	}
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "first advance")
	if n, first := sent(); n != 1 || !first {
		t.Fatalf("after one advance %d legs are with the fleet (first by sequence: %v), want exactly the first", n, first)
	}
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "second advance")
	if n, _ := sent(); n != 2 {
		t.Fatalf("after two advances %d legs are with the fleet, want 2", n)
	}
}
