//go:build docker

// Black-box (package orders_test) per the cycle note in orders_test.go.
package orders_test

import (
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// TestDemandRank_PriorityFirstThenAge pins Outranks: priority first, strictly,
// then the older created_at, and a rank does not outrank itself (a tie leaves a
// contested bin with its incumbent).
func TestDemandRank_PriorityFirstThenAge(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	old := orders.DemandRank{Priority: 0, CreatedAt: base}
	young := orders.DemandRank{Priority: 0, CreatedAt: base.Add(time.Hour)}
	urgent := orders.DemandRank{Priority: 5, CreatedAt: base.Add(24 * time.Hour)}

	if !old.Outranks(young) {
		t.Error("within one priority class the older order must win — that is what makes a repeated " +
			"loser age toward the front instead of losing forever")
	}
	if young.Outranks(old) {
		t.Error("the younger order won its own class")
	}
	if !urgent.Outranks(old) {
		t.Error("priority comes first: a day-younger order at priority 5 must beat a priority-0 one")
	}
	if old.Outranks(urgent) {
		t.Error("age beat priority — the classes are strict, and the instrument is meant to SHOW " +
			"starvation rather than prevent it by softening the order")
	}
	if old.Outranks(old) {
		t.Error("a rank outranks itself; a tie must be a tie, or the steal gate takes on equality")
	}
}

// TestDemandRank_ALegPresentsItsParentsDemand pins LoadDemandRank resolving a
// leg to its parent's priority and created_at, and a parentless order to its
// own. The parent is backdated so the leg's own created_at (now) cannot pass
// for the parent's.
func TestDemandRank_ALegPresentsItsParentsDemand(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	parent := newPendingOrder("rank-parent")
	parent.Priority = 5
	testutil.MustNoErr(t, orders.Create(db, parent), "create parent")
	// Backdated so the leg's own created_at cannot be mistaken for the parent's.
	_, err := db.Exec(`UPDATE orders SET created_at = NOW() - INTERVAL '2 hours' WHERE id=$1`, parent.ID)
	testutil.MustNoErr(t, err, "age the parent")

	leg := newPendingOrder("rank-leg")
	leg.ParentOrderID = &parent.ID
	testutil.MustNoErr(t, orders.Create(db, leg), "create leg")

	got, err := orders.LoadDemandRank(db, leg.ID)
	testutil.MustNoErr(t, err, "load the leg's demand rank")
	if got.Priority != 5 {
		t.Errorf("the leg's demand priority = %d, want 5 (its PARENT's).\n"+
			"A leg's own row is priority 0 and the plant's youngest timestamp. Ranked on itself it "+
			"loses every contest forever, and every non-zero priority in the plant today belongs to "+
			"the hand-placed class — which would then hold a permanent veto over every excavation.",
			got.Priority)
	}
	own, err := orders.LoadDemandRank(db, parent.ID)
	testutil.MustNoErr(t, err, "load the parent's own rank")
	if !got.CreatedAt.Equal(own.CreatedAt) {
		t.Errorf("the leg's demand age = %v, want the parent's %v — the child exists only as the "+
			"cost of the parent's demand, so it presents the parent's whole rank, not half of it",
			got.CreatedAt, own.CreatedAt)
	}

	// A plain order is its own demand.
	plain := newPendingOrder("rank-plain")
	plain.Priority = 2
	testutil.MustNoErr(t, orders.Create(db, plain), "create plain")
	plainRank, err := orders.LoadDemandRank(db, plain.ID)
	testutil.MustNoErr(t, err, "load the plain order's rank")
	if plainRank.Priority != 2 {
		t.Errorf("a parentless order's demand priority = %d, want its own 2", plainRank.Priority)
	}
}

// TestDemandRank_TheScanOrderIsTheComparator pins the scan's ORDER BY
// (ListAcquiring, DemandRankOrderBySQL) to the comparator: three orders created
// out of rank order come back ranked, and Precedes agrees with the scan
// pairwise, so a change to one spelling and not the other fails here.
func TestDemandRank_TheScanOrderIsTheComparator(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	base := time.Now().UTC().Add(-24 * time.Hour)
	mk := func(uuid string, priority int, age time.Duration) *orders.Order {
		o := newPendingOrder(uuid)
		o.Priority = priority
		o.Status = protocol.StatusQueued
		testutil.MustNoErr(t, orders.Create(db, o), "create "+uuid)
		_, err := db.Exec(`UPDATE orders SET created_at=$2 WHERE id=$1`, o.ID, base.Add(age))
		testutil.MustNoErr(t, err, "age "+uuid)
		return o
	}
	// Deliberately created in an order that is NOT the ranked order.
	youngPlain := mk("scan-young-plain", 0, 3*time.Hour)
	urgent := mk("scan-urgent", 5, 4*time.Hour)
	oldPlain := mk("scan-old-plain", 0, 1*time.Hour)

	scanned, err := orders.ListAcquiring(db)
	testutil.MustNoErr(t, err, "ListAcquiring")

	var ranked []int64
	for _, o := range scanned {
		ranked = append(ranked, o.ID)
	}
	want := []int64{urgent.ID, oldPlain.ID, youngPlain.ID}
	if len(ranked) != len(want) {
		t.Fatalf("scan returned %v, want the three seeded orders %v", ranked, want)
	}
	for i := range want {
		if ranked[i] != want[i] {
			t.Fatalf("the line's order = %v, want %v — the scan's ORDER BY and the comparator are "+
				"the same ranking said twice, and they disagree", ranked, want)
		}
	}

	// The comparator agrees with the SQL's order, pairwise. Precedes, not
	// Outranks: the SQL order is total, and Outranks answers false both ways on
	// a tie, which this loop would report as a disagreement.
	for i := 0; i+1 < len(scanned); i++ {
		a := rankOf(scanned[i])
		b := rankOf(scanned[i+1])
		if !a.Precedes(b) {
			t.Errorf("the scan put order %d ahead of %d, and the comparator disagrees. One ranking, "+
				"two spellings — the day this becomes time-to-empty it changes in one and not the other",
				scanned[i].ID, scanned[i+1].ID)
		}
	}
}

// rankOf reads a scanned row's rank the way the twin check compares it.
func rankOf(o *orders.Order) orders.DemandRank {
	return orders.DemandRank{Priority: o.Priority, CreatedAt: o.CreatedAt, ID: o.ID}
}

// TestDemandRank_ATieIsBrokenTheSameWayInBothSpellings drives the tiebreak
// through the database: two orders at one priority and the same created_at
// come back in id order, Precedes agrees, and Outranks separates neither. The
// tie is real: orders born in one sim tick share an instant, and an ORDER BY
// that stopped at (priority, created_at) would return them in any order.
func TestDemandRank_ATieIsBrokenTheSameWayInBothSpellings(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	same := time.Now().UTC().Add(-90 * time.Minute)
	mk := func(uuid string) *orders.Order {
		o := newPendingOrder(uuid)
		o.Status = protocol.StatusQueued
		testutil.MustNoErr(t, orders.Create(db, o), "create "+uuid)
		_, err := db.Exec(`UPDATE orders SET created_at=$2 WHERE id=$1`, o.ID, same)
		testutil.MustNoErr(t, err, "age "+uuid)
		return o
	}
	first := mk("tie-first")
	second := mk("tie-second")

	scanned, err := orders.ListAcquiring(db)
	testutil.MustNoErr(t, err, "ListAcquiring")
	if len(scanned) != 2 {
		t.Fatalf("the scan returned %d orders, want the two seeded", len(scanned))
	}
	if scanned[0].ID != first.ID || scanned[1].ID != second.ID {
		t.Fatalf("the line's order is [%d %d], want [%d %d] — two demands the plant cannot separate "+
			"still have to come back in ONE order, or the scan is not a fact about the plant",
			scanned[0].ID, scanned[1].ID, first.ID, second.ID)
	}

	a, b := rankOf(scanned[0]), rankOf(scanned[1])
	if !a.Precedes(b) {
		t.Errorf("the scan put order %d ahead of %d and Precedes disagrees — the SQL broke the tie "+
			"and its Go twin did not", scanned[0].ID, scanned[1].ID)
	}
	if a.Outranks(b) || b.Outranks(a) {
		t.Errorf("Outranks separated two demands with equal priority and equal created_at. The steal " +
			"reads it, and a tie must leave the bin with the incumbent rather than handing it to " +
			"whichever row id happens to be lower.")
	}
}
