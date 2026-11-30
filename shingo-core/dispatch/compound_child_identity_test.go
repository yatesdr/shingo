//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// TestCompoundChild_IdentityIsMintedNotDerived pins that a compound child mints a
// real edge_uuid like every other order, so re-planning a parent's steps cannot
// mint the same string twice: edge_uuid is UNIQUE (GetByUUID would otherwise
// resolve an ambiguity by id and the ownership check behind cancel and release
// would act on an order nobody named). Children are found by parent_order_id and
// ordered by sequence (ListChildOrders, GetNextChildOrder); the restore-parent's
// Sscanf keeps its exemption. testdb migrates fully, so the unique index applies.
//
// Scar: a child's edge_uuid was built as "<parent-uuid>-step-<sequence>", and the
// dev sim had one value on five rows.
func TestCompoundChild_IdentityIsMintedNotDerived(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	grp, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// Two compounds under ONE parent uuid. This is the re-plan: the restore path
	// and the scanner both re-enter compound creation for a parent that already
	// has children, and the derived name collided every time.
	parent := &orders.Order{
		EdgeUUID:   "uuid-child-identity-parent",
		StationUID: "line-1",
		OrderType:  OrderTypeReshuffleRestore,
		Status:     StatusPending,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create parent")

	createTestBinAtNode(t, db, bp.Code, slots[0].ID, "BIN-CID-BLK")
	_ = createTestBinAtNode(t, db, bp.Code, slots[1].ID, "BIN-CID-TGT")
	plan, _ := PlanLaneMouthClear(db, slots[1], lane, grp.ID, reservations.Anyone)

	// Both plans go through the one creation door, from a live status each
	// time: a dissolve returns the parent to the acquiring set and the scanner
	// plans again.
	testutil.MustNoErr(t, d.CreateCompoundOrder(parent, plan), "first plan")
	// A dissolve resumes the parent `reshuffling → pending` and ends the first
	// plan's legs and their parking pencils, so the re-plan, reusing the plan,
	// pencils the same slot.
	first, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "list the first plan's legs")
	for _, c := range first {
		d.lifecycle.CancelOrder(c, "core", "dissolved; re-planning", CancelCause{})
	}
	testutil.MustNoErr(t, d.lifecycle.Restart(parent, "dissolved; re-planning"), "resume for the re-plan")
	parent, _ = db.GetOrder(parent.ID)
	if err := d.CreateCompoundOrder(parent, plan); err != nil {
		t.Fatalf("re-planning the same parent failed: %v\n"+
			"A compound that re-plans must not collide with its own earlier children. "+
			"On a database carrying v71's unique index this is where reshuffling stops.", err)
	}

	children, err := db.ListChildOrders(parent.ID)
	if err != nil {
		t.Fatalf("list children: %v", err)
	}
	if len(children) < 2 {
		t.Fatalf("expected children from both plans, got %d", len(children))
	}

	seen := make(map[string]int, len(children))
	for _, c := range children {
		if c.EdgeUUID == "" {
			t.Errorf("child %d has no edge_uuid at all", c.ID)
			continue
		}
		seen[c.EdgeUUID]++
	}
	for uuid, n := range seen {
		if n > 1 {
			t.Errorf("edge_uuid %q is on %d children — this is the value that cannot be unique", uuid, n)
		}
	}

	// The name is gone, not merely made unique-ish by appending something. A
	// derived name that still looks derived invites the next reader to parse it.
	for _, c := range children {
		if len(c.EdgeUUID) != 36 {
			t.Errorf("child %d has edge_uuid %q — children mint a real UUID like every other order, "+
				"so nothing is tempted to read structure out of it", c.ID, c.EdgeUUID)
		}
	}

	// What actually locates a child, unchanged: the parent link and the order.
	for i, c := range children {
		if c.ParentOrderID == nil || *c.ParentOrderID != parent.ID {
			t.Errorf("child %d lost its parent link", c.ID)
		}
		if i > 0 && children[i-1].Sequence > c.Sequence {
			t.Errorf("children came back out of sequence order: %d before %d", children[i-1].Sequence, c.Sequence)
		}
	}
}
