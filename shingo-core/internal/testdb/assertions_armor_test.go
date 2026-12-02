//go:build docker

package testdb_test

import (
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// spy is a testing.TB stand-in that records what an assertion reported instead
// of failing the test that is exercising it. Every clause below is proved by
// MANUFACTURING the violating state and checking the assertion catches it — an
// assertion nobody has watched fail is a query, not a guard.
type spy struct {
	testing.TB
	errs []string
}

func (s *spy) Errorf(format string, args ...any) {
	s.errs = append(s.errs, fmt.Sprintf(format, args...))
}
func (s *spy) Fatalf(format string, args ...any) {
	s.errs = append(s.errs, fmt.Sprintf(format, args...))
}
func (s *spy) Helper() {}

// caught reports whether any recorded message contains want.
func (s *spy) caught(want string) bool {
	for _, e := range s.errs {
		if strings.Contains(e, want) {
			return true
		}
	}
	return false
}

// armorFixture builds a bin, a node and an order in one line, for the clauses
// below to break in one specific way each. A `dispatched` order names the
// fleet's job, job, in the write that makes it so
// (orders_dispatched_names_its_job); a resting one passes "".
func armorFixture(t *testing.T, db *store.DB, label string, status protocol.Status, job string) (*orders.Order, int64) {
	t.Helper()
	sd := testdb.SetupStandardData(t, db)
	node := &nodes.Node{Name: "ARMOR-" + label, Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(node), "create node")
	bin := testdb.CreateBinAtNode(t, db, sd.Payload.Code, node.ID, "ARMOR-BIN-"+label)
	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "armor-" + label
		o.Status = status
		o.VendorOrderID = job
	})
	return o, bin.ID
}

// holdRowFromBeforeV181 drops the rule from this test's own database so it can
// hold a `dispatched` row with no job: the rule is NOT VALID, so a row written
// before v183 stays at a plant, and the crash-sliver clause is about those.
func holdRowFromBeforeV181(t *testing.T, db *store.DB) {
	t.Helper()
	_, err := db.DB.Exec(`ALTER TABLE orders DROP CONSTRAINT IF EXISTS orders_dispatched_names_its_job`)
	testutil.MustNoErr(t, err, "drop the rule to hold a row from before v183")
}

// TestArmorAssertion_CatchesAnUnarmoredDispatch is clause 1's proof: an order
// the fleet is carrying, pointing at a bin it holds in neither book.
func TestArmorAssertion_CatchesAnUnarmoredDispatch(t *testing.T) {
	t.Parallel()
	// Before Open: DisableWedgeSweep says why.
	testdb.DisableWedgeSweep(t, "this test MANUFACTURES the violating states so the assertions have something to catch")
	db := testdb.Open(t)

	o, binID := armorFixture(t, db, "unarmored", protocol.StatusDispatched, "RDS-1") // the fleet said yes
	testdb.HoldCart(t, db, o.ID, binID)

	s := &spy{TB: t}
	testdb.AssertArmorMatchesStatus(s, db)
	if !s.caught("UNARMORED DISPATCH") {
		t.Errorf("a dispatched order holding neither book was not reported; the assertion said %v", s.errs)
	}
}

// TestArmorAssertion_ACompoundSiblingsClaimIsArmor pins clause 1's family
// rule: a dispatched leg whose bin its sibling holds is armored, since each leg
// claims in its hand and the last to claim holds (store.ClaimCompoundLegBinTx).
// The fixture is a parent and two legs: leg A dispatched toward the bin, leg B
// claiming it after.
//
// Scar: the clause, first written to ask each leg for its own claim, reported
// the design as a defect on four real tests, every one a legal re-claim inside
// one compound.
func TestArmorAssertion_ACompoundSiblingsClaimIsArmor(t *testing.T) {
	t.Parallel()
	// Before Open: DisableWedgeSweep says why.
	testdb.DisableWedgeSweep(t, "this test MANUFACTURES the violating states so the assertions have something to catch")
	db := testdb.Open(t)

	parent := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "armor-parent" })
	legA, binID := armorFixture(t, db, "sibling-a", protocol.StatusDispatched, "RDS-2")
	_, err := db.DB.Exec(`UPDATE orders SET parent_order_id=$1 WHERE id=$2`, parent.ID, legA.ID)
	testutil.MustNoErr(t, err, "make leg A a child")
	legB := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "armor-sibling-b"
		o.ParentOrderID = &parent.ID
	})
	testdb.HoldCart(t, db, legA.ID, binID)
	// The later step's claim stands — that is the documented behaviour.
	testdb.ClaimBinForTest(t, db, binID, legB.ID)

	s := &spy{TB: t}
	testdb.AssertArmorMatchesStatus(s, db)
	if s.caught("UNARMORED DISPATCH") {
		t.Errorf("a dig leg whose bin its own sibling holds was reported as unarmored. A compound "+
			"overlaps claims on purpose; asking each leg to hold its own would report every "+
			"excavation in the plant. Assertion said: %v", s.errs)
	}
}

// TestArmorAssertion_CatchesTheOldCrashSliver is clause 2's proof: dispatched,
// no vendor id, and older than one handover attempt.
func TestArmorAssertion_CatchesTheOldCrashSliver(t *testing.T) {
	t.Parallel()
	// Before Open: DisableWedgeSweep says why.
	testdb.DisableWedgeSweep(t, "this test MANUFACTURES the violating states so the assertions have something to catch")
	db := testdb.Open(t)

	holdRowFromBeforeV181(t, db)
	o, binID := armorFixture(t, db, "sliver", protocol.StatusPending, "")
	testdb.ClaimBinForTest(t, db, binID, o.ID) // armored — clause 1 has nothing to say
	// The old hand's status write, with no job, aged past one handover attempt.
	_, err := db.DB.Exec(
		`UPDATE orders SET status='dispatched', updated_at = NOW() - INTERVAL '30 minutes' WHERE id=$1`, o.ID)
	testutil.MustNoErr(t, err, "age the sliver")

	s := &spy{TB: t}
	testdb.AssertArmorMatchesStatus(s, db)
	if !s.caught("CRASH SLIVER") {
		t.Errorf("an order dispatched half an hour ago with no vendor order was not reported; "+
			"the assertion said %v", s.errs)
	}
}

// TestArmorAssertion_AFreshSliverIsARaceNotAFinding is clause 2's selectivity:
// the age bound. A fresh vendorless `dispatched` row is not reported.
// orders_dispatched_names_its_job refuses a new one, so the fixture drops the
// rule (holdRowFromBeforeV181) to stand for a row written before it; the bound
// keeps a row inside one handover attempt from reading as a wedge.
func TestArmorAssertion_AFreshSliverIsARaceNotAFinding(t *testing.T) {
	t.Parallel()
	// Before Open: DisableWedgeSweep says why.
	testdb.DisableWedgeSweep(t, "this test MANUFACTURES the violating states so the assertions have something to catch")
	db := testdb.Open(t)

	holdRowFromBeforeV181(t, db)
	o, binID := armorFixture(t, db, "fresh", protocol.StatusPending, "")
	testdb.ClaimBinForTest(t, db, binID, o.ID)
	// The old hand's status write, with no job, a moment ago.
	_, err := db.DB.Exec(`UPDATE orders SET status='dispatched', updated_at = NOW() WHERE id=$1`, o.ID)
	testutil.MustNoErr(t, err, "the fresh sliver")

	s := &spy{TB: t}
	testdb.AssertArmorMatchesStatus(s, db)
	if s.caught("CRASH SLIVER") {
		t.Errorf("an order dispatched a moment ago was reported as a crash sliver: %v", s.errs)
	}
}

// TestArmorAssertion_CatchesAHoldAtRest pins the converse clause: a waiting
// order holding a hard claim is reported whether its own reservation has gone
// from under the claim (paper-gone) or still stands behind it (papered).
//
// Scar: the clause before this one asked only that an acquiring order's bin
// claim carry its own reservation, so a papered claim, a slot claim or a
// confirmed row held by a waiting order went unreported.
func TestArmorAssertion_CatchesAHoldAtRest(t *testing.T) {
	t.Parallel()
	for _, papered := range []bool{false, true} {
		t.Run(map[bool]string{false: "paper-gone", true: "papered"}[papered], func(t *testing.T) {
			t.Parallel()
			// Before Open: DisableWedgeSweep says why.
			testdb.DisableWedgeSweep(t, "this test MANUFACTURES the violating states so the assertions have something to catch")
			db := testdb.Open(t)

			o, binID := armorFixture(t, db, map[bool]string{false: "halfpark", true: "papered"}[papered], protocol.StatusQueued, "")
			testdb.ClaimBinForTest(t, db, binID, o.ID)
			if !papered {
				// The reservation goes; the claim stands.
				testutil.MustNoErr(t, reservations.Release(db.DB, o.ID, binID), "drop the paper under the claim")
			}

			s := &spy{TB: t}
			testdb.AssertArmorMatchesStatus(s, db)
			if !s.caught("HOLD AT REST") {
				t.Errorf("a hard claim held by a waiting order was not reported; the assertion said %v", s.errs)
			}
		})
	}
}

// TestArmorAssertion_ASoftHoldIsFine is the converse's selectivity: a waiting
// order keeps its own pending reservation — the soft hold it is supposed to keep.
func TestArmorAssertion_ASoftHoldIsFine(t *testing.T) {
	t.Parallel()
	// BEFORE Open, as above.
	testdb.DisableWedgeSweep(t, "this test MANUFACTURES the violating states so the assertions have something to catch")
	db := testdb.Open(t)

	o, binID := armorFixture(t, db, "soft", protocol.StatusQueued, "")
	testdb.ReserveBin(t, db, o.ID, binID)

	s := &spy{TB: t}
	testdb.AssertArmorMatchesStatus(s, db)
	if s.caught("HOLD AT REST") {
		t.Errorf("a waiting order holding only its soft reservation was reported: %v", s.errs)
	}
}

// TestArmorAssertion_CatchesAWindowLeftOnAnOldDrop is clause 4's proof: a re-aim
// that moved an order's delivery and kept its row on the drop it left. An order
// holding the row on its drop, named by a dot name's last element, is fine.
func TestArmorAssertion_CatchesAWindowLeftOnAnOldDrop(t *testing.T) {
	t.Parallel()
	// BEFORE Open, as above.
	testdb.DisableWedgeSweep(t, "this test MANUFACTURES the violating states so the assertions have something to catch")
	db := testdb.Open(t)

	old := &nodes.Node{Name: "ARMOR-OLD-DROP", Enabled: true}
	slot := &nodes.Node{Name: "ARMOR-SLOT", Enabled: true}
	for _, n := range []*nodes.Node{old, slot} {
		testutil.MustNoErr(t, db.CreateNode(n), "create "+n.Name)
	}
	reaimed := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.Status, o.DeliveryNode = "armor-reaimed", protocol.StatusQueued, "ARMOR-NEW-DROP"
	})
	testutil.MustNoErr(t, db.ReserveSlot(old.ID, reaimed.ID), "the row the re-aim kept")
	dotted := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.Status, o.DeliveryNode = "armor-dotted", protocol.StatusQueued, "ARMOR-LANE.ARMOR-SLOT"
	})
	testutil.MustNoErr(t, db.ReserveSlot(slot.ID, dotted.ID), "a row on its dot-named drop")

	s := &spy{TB: t}
	testdb.AssertArmorMatchesStatus(s, db)
	if !s.caught(fmt.Sprintf("WINDOW OFF ITS DROP: order %d", reaimed.ID)) {
		t.Errorf("a slot row left on the drop a re-aim moved off was not reported; the assertion said %v", s.errs)
	}
	if s.caught(fmt.Sprintf("WINDOW OFF ITS DROP: order %d", dotted.ID)) {
		t.Errorf("a row on the order's dot-named drop was reported: %v", s.errs)
	}
}
