//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/dispatch/binresolver"
	"shingocore/domain"
	"shingocore/internal/testdb"

	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
)

// holdRig is a produce loader with the hold on, one window, and a loaded cart
// standing at the window.
type holdRig struct {
	db      *store.DB
	loader  int64
	window  int64
	bin     *bins.Bin
	binType *bins.BinType
	bp      *payloads.Payload
}

func newHoldRig(t *testing.T) *holdRig {
	t.Helper()
	db := testDB(t)
	r := &holdRig{db: db}

	r.binType = &bins.BinType{Code: "HOLD-TOTE", Description: "hold test tote"}
	testutil.MustNoErr(t, db.CreateBinType(r.binType), "bin type")
	r.bp = &payloads.Payload{Code: "HOLD-PART"}
	testutil.MustNoErr(t, db.CreatePayload(r.bp), "payload")

	var err error
	r.loader, err = db.CreateLoader(loaders.Loader{
		Name: "HOLD-LDR", Role: loaders.RoleProduce, Layout: loaders.LayoutSharedWindow,
		Replenishment: loaders.ReplenishmentOperator,
	})
	testutil.MustNoErr(t, err, "the loader")
	testutil.MustNoErr(t, db.SetHoldLoaded(r.loader, true, 5), "hold on")

	w := &nodes.Node{Name: "HOLD-W1", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(w), "window")
	r.window = w.ID
	testutil.MustNoErr(t, db.UpsertLoaderHome(loaders.Home{LoaderID: r.loader, PositionNodeID: w.ID, SortOrder: 1}), "home")

	r.bin = createTestBinAtNode(t, db, r.bp.Code, w.ID, "HOLD-BIN-1")
	defT, err := db.GetBinTypeByCode("DEFAULT")
	testutil.MustNoErr(t, err, "default type")
	testutil.MustNoErr(t, db.SetPayloadBinTypes(r.bp.ID, []int64{r.binType.ID, defT.ID}), "payload bin types")
	return r
}

// sourceableThroughResolver asks the group resolver's own Go-side check what
// it thinks of the cart: "" when it may take it.
func (r *holdRig) sourceableThroughResolver(t *testing.T) string {
	t.Helper()
	b, err := r.db.GetBin(r.bin.ID)
	testutil.MustNoErr(t, err, "read the bin")
	var ids []int64
	rows, err := r.db.DB.Query(`SELECT bin_type_id FROM payload_bin_types WHERE payload_id = $1`, r.bp.ID)
	testutil.MustNoErr(t, err, "read the rule")
	for rows.Next() {
		var id int64
		testutil.MustNoErr(t, rows.Scan(&id), "scan the rule")
		ids = append(ids, id)
	}
	testutil.MustNoErr(t, rows.Err(), "scan the rule")
	rule := domain.NewBinTypeRule(ids, nil)
	return binresolver.BinUnavailableReasonFor(b, r.bp.Code, rule, domain.Anyone)
}

// TestBinHold_TheLockIsTheHold pins the rebuilt hold: the load's lock refuses
// the cart through the group resolver's Go-side check (the check the team
// review named), PUSH releases it, the timer releases it past the dwell, and
// the toggle-off releases everything the loader holds.
func TestBinHold_TheLockIsTheHold(t *testing.T) {
	t.Parallel()
	r := newHoldRig(t)

	// The load's hold: the cart locks (locked_by 'hold').
	testutil.MustNoErr(t, bins.LockForHold(r.db.DB, r.bin.ID), "the hold")
	if why := r.sourceableThroughResolver(t); why == "" {
		t.Fatal("a held cart is sourceable through the group resolver's Go-side check")
	}

	// PUSH releases: the unlock clears the hold lock, the cart is sourceable.
	if rel, err := bins.UnlockHold(r.db.DB, r.bin.ID); err != nil || rel == nil || rel.BinID != r.bin.ID {
		t.Fatalf("push: released %+v, err %v; want this bin", rel, err)
	}
	if why := r.sourceableThroughResolver(t); why != "" {
		t.Fatalf("after PUSH the cart is still refused: %s", why)
	}

	// The hold again, then the timer: backdate the lock past the dwell, the
	// expired-locks read names it, and the unlock releases it.
	testutil.MustNoErr(t, bins.LockForHold(r.db.DB, r.bin.ID), "the second hold")
	_, err := r.db.DB.Exec(`UPDATE bins SET locked_at = NOW() - INTERVAL '10 minutes' WHERE id = $1`, r.bin.ID)
	testutil.MustNoErr(t, err, "backdate")
	expired, err := bins.ExpiredHoldLocks(r.db.DB)
	testutil.MustNoErr(t, err, "expired read")
	if len(expired) != 1 || expired[0] != r.bin.ID {
		t.Fatalf("expired holds = %v, want this bin", expired)
	}
	if rel, err := bins.UnlockHold(r.db.DB, r.bin.ID); err != nil || rel == nil {
		t.Fatalf("the timer's unlock: released %+v, err %v; want this bin", rel, err)
	}
	if why := r.sourceableThroughResolver(t); why != "" {
		t.Fatalf("after the timer the cart is still refused: %s", why)
	}

	// The toggle-off releases everything the loader holds, and leaves a
	// person's lock alone.
	testutil.MustNoErr(t, bins.LockForHold(r.db.DB, r.bin.ID), "the third hold")
	personBin := createTestBinAtNode(t, r.db, "", r.window, "HOLD-BIN-2")
	testutil.MustNoErr(t, bins.Lock(r.db.DB, personBin.ID, "ryan"), "a person's lock")
	if rel, err := bins.ClearHoldsForLoader(r.db.DB, r.loader); err != nil || len(rel) != 1 || rel[0].BinID != r.bin.ID {
		t.Fatalf("toggle off: released %+v, err %v; want this bin alone, not the person's", rel, err)
	}
	if why := r.sourceableThroughResolver(t); why != "" {
		t.Fatalf("after the toggle-off the cart is still refused: %s", why)
	}
	var locked bool
	var by string
	testutil.MustNoErr(t, r.db.DB.QueryRow(`SELECT locked, COALESCE(locked_by, '') FROM bins WHERE id = $1`, personBin.ID).Scan(&locked, &by), "read the person's bin")
	if !locked || by != "ryan" {
		t.Errorf("the person's lock = %v/%q, want it untouched", locked, by)
	}
}

// TestBinHold_TheHoldTakesOnlyAFreeCart pins LockForHold's one conditional
// write. It runs after the load commits, so an order can claim the cart in
// the gap: that cart stays the order's, claimed and unlocked, not both. A
// person's lock stays theirs; a free cart, or one already held, is held.
func TestBinHold_TheHoldTakesOnlyAFreeCart(t *testing.T) {
	t.Parallel()
	r := newHoldRig(t)
	lockOf := func(b *bins.Bin) string {
		t.Helper()
		var locked bool
		var by string
		testutil.MustNoErr(t, r.db.DB.QueryRow(`SELECT locked, COALESCE(locked_by, '') FROM bins WHERE id = $1`, b.ID).
			Scan(&locked, &by), "read "+b.Label+"'s lock")
		if !locked {
			return "unlocked"
		}
		return "locked by " + by
	}

	claimed := createTestBinAtNode(t, r.db, r.bp.Code, r.window, "HOLD-BIN-CLAIMED")
	order := testdb.CreateOrder(t, r.db, func(o *orders.Order) {
		o.SourceNode = "HOLD-W1"
		o.Status = "in_transit"
	})
	testdb.ReserveBin(t, r.db, order.ID, claimed.ID)
	testutil.MustNoErr(t, r.db.ClaimBin(claimed.ID, order.ID), "an order claims the cart after the load")
	testutil.MustNoErr(t, bins.LockForHold(r.db.DB, claimed.ID), "hold the claimed cart")
	if got := lockOf(claimed); got != "unlocked" {
		t.Errorf("a cart an order claimed is %s, want unlocked: a robot is coming for it", got)
	}

	persons := createTestBinAtNode(t, r.db, r.bp.Code, r.window, "HOLD-BIN-PERSON")
	testutil.MustNoErr(t, bins.Lock(r.db.DB, persons.ID, "ryan"), "a person's lock")
	testutil.MustNoErr(t, bins.LockForHold(r.db.DB, persons.ID), "hold the person's cart")
	if got := lockOf(persons); got != "locked by ryan" {
		t.Errorf("a person's cart is %s, want locked by ryan", got)
	}

	for _, step := range []string{"the hold", "the hold again"} {
		testutil.MustNoErr(t, bins.LockForHold(r.db.DB, r.bin.ID), step)
		if got := lockOf(r.bin); got != "locked by hold" {
			t.Errorf("after %s a free cart is %s, want locked by hold", step, got)
		}
	}
}
