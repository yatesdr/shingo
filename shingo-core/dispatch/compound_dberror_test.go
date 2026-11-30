//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// TestAdvanceCompoundOrder_SurfacesDBError pins that a real DB error from
// GetNextChildOrder (not sql.ErrNoRows) is surfaced, not collapsed into the "no
// more pending children" path, which would complete, fail or resume the parent and
// unlock the lane while child steps are still queued.
func TestAdvanceCompoundOrder_SurfacesDBError(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewFailingBackend())

	parent := &orders.Order{
		EdgeUUID:     "parent-dberr",
		StationUID:   "line-1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusReshuffling,
		PayloadCode:  bp.Code,
		DeliveryNode: lineNode.Name,
		Quantity:     1,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create parent")

	pendingChild := &orders.Order{
		EdgeUUID:      "child-dberr",
		StationUID:    parent.StationUID,
		OrderType:     OrderTypeMove,
		Status:        StatusPending,
		ParentOrderID: &parent.ID,
		Sequence:      1,
		SourceNode:    lineNode.Name,
		DeliveryNode:  lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(pendingChild), "create pending child")

	// Break the next-pending-child query so GetNextChildOrder, the first read in
	// AdvanceCompoundOrder, returns a real DB error rather than sql.ErrNoRows; the
	// chapter-close half is pinned by
	// TestAdvanceCompoundChapterEnd_UnreadableChildListDoesNotComplete.
	_, err := db.DB.Exec(`ALTER TABLE orders RENAME COLUMN status TO status_renamed`)
	testutil.MustNoErr(t, err, "rename status column")

	if err := d.AdvanceCompoundOrder(parent.ID); err == nil {
		t.Fatal("AdvanceCompoundOrder: expected the DB error to be surfaced, got nil (swallowed into the completion path)")
	}
}

// TestAdvanceCompoundChapterEnd_UnreadableChildListDoesNotComplete pins that
// advanceCompoundChapterEnd fails closed when its child-list read errors. Every
// gate downstream reads an unreadable list as empty (digWasDissolved(nil) is
// false, hasFailedOrCancelled stays false, allTerminal keeps its `true`), so
// carrying on reaches the completion fork and releases the parent's lanes with
// legs possibly still flying. It calls advanceCompoundChapterEnd directly: both
// reads share one SelectCols on one table, so a break reaching the second fails
// the first and the parent never enters the chapter-close half.
//
// Scar: three robots ended up in one corridor when a parent was completed and its
// lane released with legs still flying.
func TestAdvanceCompoundChapterEnd_UnreadableChildListDoesNotComplete(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewFailingBackend())

	parent := &orders.Order{
		EdgeUUID:     "parent-chapter-dberr",
		StationUID:   "line-1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusReshuffling,
		PayloadCode:  bp.Code,
		DeliveryNode: lineNode.Name,
		Quantity:     1,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create parent")

	// A child that has NOT reached a terminal status. If the child list were
	// readable, allTerminal would be false and the parent would be left alone
	// for that reason — so a passing test here has to come from the read
	// failure, not from the in-flight guard doing the work.
	child := &orders.Order{
		EdgeUUID:      "child-chapter-dberr",
		StationUID:    parent.StationUID,
		OrderType:     OrderTypeMove,
		Status:        StatusPending,
		ParentOrderID: &parent.ID,
		Sequence:      1,
		SourceNode:    lineNode.Name,
		DeliveryNode:  lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(child), "create child")
	testdb.SeedDispatched(t, db, child.ID, "sg-child-chapter-dberr") // in flight: the fleet has it

	_, err := db.DB.Exec(`ALTER TABLE orders RENAME COLUMN status TO status_renamed`)
	testutil.MustNoErr(t, err, "rename status column")

	chapterErr := d.advanceCompoundChapterEnd(parent.ID)

	// Restore before asserting on stored state, so the reads below work.
	_, rerr := db.DB.Exec(`ALTER TABLE orders RENAME COLUMN status_renamed TO status`)
	testutil.MustNoErr(t, rerr, "restore status column")

	if chapterErr == nil {
		t.Fatal("advanceCompoundChapterEnd: expected the child-list read error to be surfaced, got nil (swallowed into the completion path)")
	}

	got, gerr := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, gerr, "reload parent")
	if got.Status != StatusReshuffling {
		t.Fatalf("parent status = %q, want %q: an unreadable child list decided the compound's fate", got.Status, StatusReshuffling)
	}
}

// The other half of the parent-load contract. advanceCompoundChapterEnd now
// bails on an unreadable parent, and the risk that creates is the opposite
// failure: a parent row that is genuinely GONE must not wedge the compound.
//
// GetOrder passes sql.ErrNoRows straight through (ScanOrder returns the Scan
// error verbatim), so a missing parent and a broken connection arrive as the
// same non-nil error. If both bailed, every later event would re-read the same
// absent row and the lanes that compound held would never be released by
// anyone. ErrNoRows therefore has to keep flowing to the nil-guarded
// dispositions and the lane release, which is what a nil parent means.
func TestAdvanceCompoundChapterEnd_MissingParentDoesNotWedge(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewFailingBackend())

	// No parent row, no children: ListChildOrders succeeds and returns empty,
	// GetOrder returns sql.ErrNoRows. The DB is healthy throughout, so anything
	// non-nil coming back is the ErrNoRows arm being treated as a real fault.
	if err := d.advanceCompoundChapterEnd(999999); err != nil {
		t.Fatalf("advanceCompoundChapterEnd on an absent parent = %v, want nil: a deleted parent must not wedge the compound", err)
	}
}
