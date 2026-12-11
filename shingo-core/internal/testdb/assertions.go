package testdb

import (
	"fmt"
	"testing"

	"shingo/protocol"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/orders"
)

// --- Fetch helpers (always fatal on miss) ---

// RequireOrder fetches an order by UUID and fatals if not found.
func RequireOrder(t *testing.T, db *store.DB, uuid string) *orders.Order {
	t.Helper()
	order, err := db.GetOrderByUUID(uuid)
	if err != nil {
		t.Fatalf("get order %s: %v", uuid, err)
	}
	return order
}

// RequireBin fetches a bin by ID and fatals if not found.
func RequireBin(t *testing.T, db *store.DB, binID int64) *bins.Bin {
	t.Helper()
	bin, err := db.GetBin(binID)
	if err != nil {
		t.Fatalf("get bin %d: %v", binID, err)
	}
	return bin
}

// --- Order status helpers ---

// RequireOrderStatus fetches an order and fatals if the status does not match.
// Use for preconditions where subsequent logic depends on the expected status.
func RequireOrderStatus(t *testing.T, db *store.DB, uuid string, wantStatus protocol.Status) *orders.Order {
	t.Helper()
	order := RequireOrder(t, db, uuid)
	if order.Status != wantStatus {
		t.Fatalf("order %s: status = %q, want %q", uuid, order.Status, wantStatus)
	}
	return order
}

// AssertOrderStatus fetches an order and logs an error (non-fatal) if the status
// does not match. Use for end-of-test verification where you want to see all
// failures. Returns the order for further inspection (may be nil on fetch error).
func AssertOrderStatus(t *testing.T, db *store.DB, uuid string, wantStatus protocol.Status) *orders.Order {
	t.Helper()
	order, err := db.GetOrderByUUID(uuid)
	if err != nil {
		t.Errorf("get order %s: %v", uuid, err)
		return nil
	}
	if order.Status != wantStatus {
		t.Errorf("order %s: status = %q, want %q", uuid, order.Status, wantStatus)
	}
	return order
}

// --- Bin location helpers ---

// RequireBinAtNode fetches a bin and fatals if it is not at the expected node.
func RequireBinAtNode(t *testing.T, db *store.DB, binID, wantNodeID int64) {
	t.Helper()
	bin := RequireBin(t, db, binID)
	if bin.NodeID == nil {
		t.Fatalf("bin %d: node is nil, want %d", binID, wantNodeID)
	} else if *bin.NodeID != wantNodeID {
		t.Fatalf("bin %d: node = %d, want %d", binID, *bin.NodeID, wantNodeID)
	}
}

// AssertBinAtNode fetches a bin and logs an error (non-fatal) if it is not at
// the expected node.
func AssertBinAtNode(t *testing.T, db *store.DB, binID, wantNodeID int64) {
	t.Helper()
	bin := RequireBin(t, db, binID)
	if bin.NodeID == nil {
		t.Errorf("bin %d: node is nil, want %d", binID, wantNodeID)
	} else if *bin.NodeID != wantNodeID {
		t.Errorf("bin %d: node = %d, want %d", binID, *bin.NodeID, wantNodeID)
	}
}

// --- Bin claim helpers ---

// AssertBinUnclaimed fetches a bin and logs an error (non-fatal) if it has an
// active claim.
func AssertBinUnclaimed(t *testing.T, db *store.DB, binID int64) {
	t.Helper()
	bin := RequireBin(t, db, binID)
	if bin.ClaimedBy != nil {
		t.Errorf("bin %d: still claimed by order %d, want unclaimed", binID, *bin.ClaimedBy)
	}
}

// RequireBinClaimedBy fetches a bin and fatals if it is not claimed by the
// expected order.
func RequireBinClaimedBy(t *testing.T, db *store.DB, binID, wantOrderID int64) {
	t.Helper()
	bin := RequireBin(t, db, binID)
	if bin.ClaimedBy == nil {
		t.Fatalf("bin %d: not claimed, want claimed by order %d", binID, wantOrderID)
	} else if *bin.ClaimedBy != wantOrderID {
		t.Fatalf("bin %d: claimed by %d, want %d", binID, *bin.ClaimedBy, wantOrderID)
	}
}

// --- Ledger sweep ---

// AssertNoOrphanedHolds sweeps the whole hold ledger for a hold whose owner is
// terminal or gone: every reservation row (bin, slot, mouth, occupancy; a mouth
// row with mode 'dig' is the lane lock) and the two hard-claim columns,
// bins.claimed_by and nodes.claimed_by. A sweep, not a per-resource check,
// because an order holding several resources at once can leave a mouth,
// occupancy or dig row behind a freed bin. Orphaned is reservations.
// ReapOrphaned's predicate: a hold under a live order stands however long it
// waits, and a failure is a release the terminal path (store.TerminalizeOrder)
// missed or a hold written outside it. On a database from Open the sweep sees
// the calling test's rows only.
func AssertNoOrphanedHolds(t *testing.T, db *store.DB) {
	t.Helper()
	dead := "(o.id IS NULL OR o.status IN (" + protocol.TerminalStatusSQLList() + "))"

	rows, err := db.DB.Query(`
		SELECT r.resource_kind, COALESCE(r.mode, ''), r.order_id,
		       COALESCE(r.bin_id, r.node_id, 0), COALESCE(o.status, '(gone)')
		  FROM reservations r
		  LEFT JOIN orders o ON o.id = r.order_id
		 WHERE ` + dead + `
		 ORDER BY r.id`)
	if err != nil {
		t.Fatalf("AssertNoOrphanedHolds: scan reservations: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, mode, status string
		var orderID, resourceID int64
		if err := rows.Scan(&kind, &mode, &orderID, &resourceID, &status); err != nil {
			t.Fatalf("AssertNoOrphanedHolds: scan reservation row: %v", err)
		}
		what := kind
		if mode != "" {
			what += "/" + mode
		}
		t.Errorf("orphaned %s reservation on resource %d, held by order %d (%s) — a hold under a "+
			"dead owner is invisible to every live order and is only ever reclaimed by the "+
			"owner-liveness reaper, which is the backstop and not the mechanism",
			what, resourceID, orderID, status)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("AssertNoOrphanedHolds: reservations: %v", err)
	}

	assertNoOrphanedClaims(t, db, "bins", dead)
	assertNoOrphanedClaims(t, db, "nodes", dead)
}

// assertNoOrphanedClaims is the hard-claim half, over one of the two tables that
// carry a claimed_by column. Both are swept because they leak differently: a
// stranded bins.claimed_by hides a bin from every finder, and a stranded
// nodes.claimed_by makes a slot look taken to every placer.
func assertNoOrphanedClaims(t *testing.T, db *store.DB, table, dead string) {
	t.Helper()
	rows, err := db.DB.Query(`
		SELECT x.id, x.claimed_by, COALESCE(o.status, '(gone)')
		  FROM ` + table + ` x
		  LEFT JOIN orders o ON o.id = x.claimed_by
		 WHERE x.claimed_by IS NOT NULL AND ` + dead + `
		 ORDER BY x.id`)
	if err != nil {
		t.Fatalf("AssertNoOrphanedHolds: scan %s claims: %v", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, owner int64
		var status string
		if err := rows.Scan(&id, &owner, &status); err != nil {
			t.Fatalf("AssertNoOrphanedHolds: scan %s row: %v", table, err)
		}
		t.Errorf("orphaned hard claim: %s %d is still claimed_by order %d (%s)", table, id, owner, status)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("AssertNoOrphanedHolds: %s: %v", table, err)
	}
}

// --- The pointer wedge ---

// AssertNoPointerWedge sweeps for an acquiring order (pending or queued,
// top-level and plain, the scanner's held-bin population) with a row for a
// cart, its pointer, holding neither a reservation on it nor a claim of it:
// the third ownership book disagreeing with the reservation ledger and
// bins.claimed_by, a write that cleared one and not the other. Its hand then
// fails the claim seatbelt until Scanner.dispatchHeldBin finds the hold gone
// and forgets the cart. Either book clears it (a claim can outlive its row: the
// dig's supersede). A named order's own cart is not asked: it re-holds it.
// Dispatched orders, compound children and coordinated orders are out of scope.
// PIN: TestPointerWedge_AssertionCatchesIt
func AssertNoPointerWedge(t testing.TB, db *store.DB) {
	t.Helper()
	rows, err := db.DB.Query(`
		SELECT DISTINCT o.id, ob.bin_id, o.status, COALESCE(o.order_type, ''), COALESCE(b.claimed_by, 0)
		  FROM orders o
		  JOIN order_bins ob ON ob.order_id = o.id
		  LEFT JOIN bins b ON b.id = ob.bin_id
		 WHERE ` + orders.AcquiringSQL("o") + `
		   AND o.parent_order_id IS NULL
		   -- The PLAIN population: its row routes it to dispatchHeldBin. A
		   -- coordinated order re-allocates on every pass (ReplaceOrderBins); a
		   -- compound parent carries nothing of its own.
		   AND NOT o.coordinated AND COALESCE(o.order_type, '') NOT IN ('complex', 'compound')
		   -- A NAMED order keeps its row when its hold is reaped and holds the
		   -- cart again on its next pass (fulfillment reholdNamedCart): it heals.
		   AND ob.bin_id IS DISTINCT FROM o.named_bin_id
		   AND (b.claimed_by IS NULL OR b.claimed_by <> o.id)
		   AND NOT EXISTS (
		       SELECT 1 FROM reservations r
		        WHERE r.order_id = o.id AND r.resource_kind = 'bin' AND r.bin_id = ob.bin_id
		   )
		 ORDER BY o.id`)
	if err != nil {
		t.Fatalf("AssertNoPointerWedge: scan orders: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var orderID, binID, claimedBy int64
		var status, orderType string
		if err := rows.Scan(&orderID, &binID, &status, &orderType, &claimedBy); err != nil {
			t.Fatalf("AssertNoPointerWedge: scan row: %v", err)
		}
		held := "nobody"
		if claimedBy != 0 {
			held = fmt.Sprintf("order %d", claimedBy)
		}
		t.Errorf("POINTER WEDGE: order %d (%s, %s) has a row for cart %d and holds neither a reservation "+
			"nor the claim (bin is claimed by %s).\n"+
			"    This order will never move. Its row routes it to dispatchHeldBin, which never "+
			"re-acquires, and the confirm underneath requires the reservation row that is missing — "+
			"so it parks under claim-failed and retries forever, with a live owner no sweep will "+
			"touch and no age-based reap to end it.\n"+
			"    Find the write that cleared one book and not the other: a hold released without "+
			"its row, or a row written without a hold.",
			orderID, orderType, status, binID, held)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("AssertNoPointerWedge: orders: %v", err)
	}
}
