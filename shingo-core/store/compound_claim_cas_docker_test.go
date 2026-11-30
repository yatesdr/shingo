//go:build docker

package store_test

import (
	"testing"

	"shingo/protocol"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// compound_claim_cas_docker_test.go pins the compound-scoped compare-and-set on
// a dig leg's bin claim (store.ClaimCompoundLegBinTx). It is not bins.Claim's
// predicate: a multi-step plan overlaps its own claims on purpose, so what it
// refuses is a claim held from outside the compound. A compound's claim write
// once overwrote bins.claimed_by unconditionally and took a bin from an order
// already carrying it, reporting success.

// claimFor hard-claims a bin for an order through the production reserve →
// claim → confirm sequence, so the row under test is a real claim rather than a
// value written straight into the column.
func claimFor(t *testing.T, db *store.DB, binID, orderID int64) {
	t.Helper()
	testdb.ClaimBinForTest(t, db, binID, orderID)
	got, err := db.GetBin(binID)
	if err != nil {
		t.Fatalf("reload bin %d after claim: %v", binID, err)
	}
	if got.ClaimedBy == nil || *got.ClaimedBy != orderID {
		t.Fatalf("fixture: bin %d is not claimed by order %d (claimed_by=%v) — the case under test "+
			"needs the claim to actually exist when the child claim runs", binID, orderID, got.ClaimedBy)
	}
}

// compoundParent is a dig's parent — the order whose demand the excavation
// serves, and therefore the demand its legs present at a rank comparison.
//
// It carries a priority because the steal goes by the demand ranking: "the dig
// wins this blocker" is a precondition here, not a property of digs, and these
// fixtures seed the holder first (the older demand), so the priority keeps the
// precondition independent of seeding order. The losing path sets its own ranks
// (the ranked-take suite).
func compoundParent(t *testing.T, db *store.DB, uuid string) *orders.Order {
	t.Helper()
	return testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = uuid
		o.StationUID = "line-1"
		o.Status = protocol.StatusReshuffling
		o.Priority = 1
	})
}

func childFor(parent *orders.Order, binID int64, seq int) store.CompoundChild {
	pid := parent.ID
	return store.CompoundChild{
		Order: testdb.Holding(&orders.Order{
			EdgeUUID: parent.EdgeUUID + "-child" + string(rune('0'+seq)),
			// The station a leg inherits from its parent (compound.go).
			StationUID:    parent.StationUID,
			OrderType:     protocol.OrderTypeMove,
			Status:        protocol.StatusPending,
			Quantity:      1,
			ParentOrderID: &pid,
			Sequence:      seq,
		}, binID),
	}
}

// handOver runs each leg's handover claim in order, as the leg's hand does at its
// dispatch (dispatch.acquireHand). A leg is born holding nothing, so a
// test about the claim or its ledger row births the compound and then hands the
// legs over. Returns the first refusal.
func handOver(t *testing.T, db *store.DB, parentID int64, kids ...store.CompoundChild) error {
	t.Helper()
	for _, k := range kids {
		tx, err := db.Begin()
		if err != nil {
			t.Fatalf("begin handover: %v", err)
		}
		if err := store.ClaimCompoundLegBinTx(tx, *testdb.OnlyCart(t, k.Order), k.Order.ID, parentID); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit handover: %v", err)
		}
	}
	return nil
}

// TestCompoundClaim_RefusesABinHeldOutsideTheCompound pins the refusal of a bin
// a stranger holds. The stranger is a real order whose claim is read back
// before the compound is written (claimFor), so the CAS is the first thing that
// can reject the write: a claim for a missing order would let the FK reject it
// instead and pass without the predicate.
//
// MUTATION (verified): restore the unconditional
// `UPDATE bins SET claimed_by=$1 WHERE id=$2`. The compound is created, the
// stranger's bin is taken, and this test's own "still claimed by the stranger"
// assertion fires.
func TestCompoundClaim_RefusesABinHeldOutsideTheCompound(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)
	bin := testdb.CreateBinAtNode(t, db, "DEFAULT", sd.StorageNode.ID, "CAS-STRANGER")

	// (C1.5: the stranger is carrying the bin, so the fleet has it.)
	stranger := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "cas-stranger"
	}, testdb.FleetHas("sg-cas-stranger"))
	claimFor(t, db, bin.ID, stranger.ID)

	parent := compoundParent(t, db, "cas-parent")
	_, err := testdb.CreateCompoundChildren(t, db, []store.CompoundChild{childFor(parent, bin.ID, 1)}, nil)
	if err == nil {
		t.Fatal("the dig's issue succeeded against a bin held by an unrelated order — the " +
			"reshuffle would drive to a bin another order is already carrying")
	}

	after, gErr := db.GetBin(bin.ID)
	if gErr != nil {
		t.Fatalf("reload bin: %v", gErr)
	}
	if after.ClaimedBy == nil || *after.ClaimedBy != stranger.ID {
		t.Fatalf("bin %d is now claimed by %v, want the unrelated order %d — the claim was taken",
			bin.ID, after.ClaimedBy, stranger.ID)
	}

	// The whole transaction rolls back, so no half-built compound is left behind.
	kids, lErr := db.ListChildOrders(parent.ID)
	if lErr != nil {
		t.Fatalf("list children: %v", lErr)
	}
	if len(kids) != 0 {
		t.Errorf("compound left %d child order(s) behind after a refused claim; a compound missing "+
			"one leg's bin strands mid-dig", len(kids))
	}
}

// TestCompoundClaim_AllowsTheOverlapsItsOwnPlanCreates pins the claim states the
// CAS must admit, so it cannot tighten to bins.Claim's predicate and look right:
//   - unclaimed, the ordinary case;
//   - held by a sibling: one bin in several steps, last write wins;
//   - held by the parent: a planner's `retrieve` step carries the buried target,
//     and a re-plan can run after the parent resumed and was dispatched.
//
// MUTATION (verified): narrow the predicate to `claimed_by IS NULL OR claimed_by
// = $1` (bins.Claim's). The parent and sibling arms fire; `unclaimed` still
// passes. A mutation that fails before the assertion (a malformed WHERE fails
// all three on argument encoding) proves nothing.
func TestCompoundClaim_AllowsTheOverlapsItsOwnPlanCreates(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	sd := testdb.SetupStandardData(t, db)

	t.Run("unclaimed", func(t *testing.T) {
		bin := testdb.CreateBinAtNode(t, db, "DEFAULT", sd.StorageNode.ID, "CAS-FREE")
		parent := compoundParent(t, db, "cas-free-parent")
		kid := childFor(parent, bin.ID, 1)
		if _, err := testdb.CreateCompoundChildren(t, db, []store.CompoundChild{kid}, nil); err != nil {
			t.Fatalf("birthing over an unclaimed bin must succeed: %v", err)
		}
		if err := handOver(t, db, parent.ID, kid); err != nil {
			t.Fatalf("claiming an unclaimed bin must succeed: %v", err)
		}
		assertClaimedByAChildOf(t, db, bin.ID, parent.ID)
	})

	t.Run("held by the parent", func(t *testing.T) {
		bin := testdb.CreateBinAtNode(t, db, "DEFAULT", sd.StorageNode.ID, "CAS-PARENT")
		parent := compoundParent(t, db, "cas-parent-holds")
		claimFor(t, db, bin.ID, parent.ID)

		kid := childFor(parent, bin.ID, 1)
		if _, err := testdb.CreateCompoundChildren(t, db, []store.CompoundChild{kid}, nil); err != nil {
			t.Fatalf("a dig must be born over a bin its own PARENT holds: %v", err)
		}
		if err := handOver(t, db, parent.ID, kid); err != nil {
			t.Fatalf("a child must be able to take a bin its own PARENT holds: %v.\nThe planners emit "+
				"a retrieve step carrying the buried target — the very bin the parent retrieve exists "+
				"to fetch — so excluding the parent fails a claim that works today", err)
		}
		assertClaimedByAChildOf(t, db, bin.ID, parent.ID)
	})

	t.Run("held by a sibling, last write wins", func(t *testing.T) {
		bin := testdb.CreateBinAtNode(t, db, "DEFAULT", sd.StorageNode.ID, "CAS-SIBLING")
		parent := compoundParent(t, db, "cas-sibling")

		// Two steps over ONE bin — the unbury-then-retrieve shape.
		kids := []store.CompoundChild{childFor(parent, bin.ID, 1), childFor(parent, bin.ID, 2)}
		if _, err := testdb.CreateCompoundChildren(t, db, kids, nil); err != nil {
			t.Fatalf("a plan that touches one bin twice must be creatable: %v", err)
		}
		if err := handOver(t, db, parent.ID, kids...); err != nil {
			t.Fatalf("each leg over one bin must claim it in turn: %v", err)
		}
		after, err := db.GetBin(bin.ID)
		if err != nil {
			t.Fatalf("reload bin: %v", err)
		}
		if after.ClaimedBy == nil || *after.ClaimedBy != kids[1].Order.ID {
			t.Errorf("claimed_by = %v, want the LAST step's child %d — last-write-wins is what "+
				"wiring_completion.go's teleport-guard skip is written against",
				after.ClaimedBy, kids[1].Order.ID)
		}
	})
}

func assertClaimedByAChildOf(t *testing.T, db *store.DB, binID, parentID int64) {
	t.Helper()
	after, err := db.GetBin(binID)
	if err != nil {
		t.Fatalf("reload bin %d: %v", binID, err)
	}
	if after.ClaimedBy == nil {
		t.Fatalf("bin %d ended unclaimed", binID)
	}
	owner, err := db.GetOrder(*after.ClaimedBy)
	if err != nil {
		t.Fatalf("get claiming order %d: %v", *after.ClaimedBy, err)
	}
	if owner.ParentOrderID == nil || *owner.ParentOrderID != parentID {
		t.Errorf("bin %d is claimed by order %d, which is not a child of compound %d",
			binID, owner.ID, parentID)
	}
}
