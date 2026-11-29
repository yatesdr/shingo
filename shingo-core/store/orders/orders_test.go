//go:build docker

// NOTE: this file uses `package orders_test` (external test package) rather
// than `package orders`. The task rubric said `package orders`, but that
// doesn't compile: `shingocore/store` imports `shingocore/store/orders`,
// and `shingocore/internal/testdb` imports `shingocore/store`. A test file
// with `package orders` importing testdb would create a cycle
// orders -> testdb -> store -> orders. `package orders_test` is the
// standard black-box workaround and lives in the same directory.
package orders_test

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// newPendingOrder returns a minimal but valid *domain.Order. Tests tweak
// fields as needed after calling this.
func newPendingOrder(uuid string) *domain.Order {
	return &domain.Order{
		EdgeUUID:     uuid,
		StationUID:   "line-1",
		OrderType:    "retrieve",
		Status:       "pending",
		Quantity:     1,
		DeliveryNode: "LINE1-IN",
		SourceNode:   "STORAGE-A1",
	}
}

// createAt inserts o at its status. The INSERT binds no vendor id, and a
// `dispatched` row names the fleet's job (orders_dispatched_names_its_job), so
// an order the fleet has is born pending and written `dispatched` naming job
// in one statement.
func createAt(t *testing.T, d *store.DB, o *domain.Order, job string) {
	t.Helper()
	status := o.Status
	if status == protocol.StatusDispatched {
		o.Status = protocol.StatusPending
	}
	testutil.MustNoErr(t, orders.Create(d.DB, o), "create "+o.EdgeUUID)
	if status == protocol.StatusDispatched {
		testdb.SeedDispatched(t, d, o.ID, job)
		o.Status, o.VendorOrderID = status, job
	}
}

// fleetYes writes `dispatched` the one way production does: the hand's ask on
// the row's resting status (orders.TakeAskTx), then the fleet's yes naming
// job, which writes the status, the job and its history row in one
// transaction (orders.FleetYesTx).
func fleetYes(t *testing.T, db *sql.DB, id int64, from protocol.Status, job, detail string) {
	t.Helper()
	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin the fleet's yes")
	defer tx.Rollback() //nolint:errcheck // committed below; rollback is the error close
	took, err := orders.TakeAskTx(tx, id, from, job)
	testutil.MustNoErr(t, err, "open the ask")
	if !took {
		t.Fatalf("order %d: the ask found it moved from %s or already asking", id, from)
	}
	_, yes, err := orders.FleetYesTx(tx, id, from, job, "", nil, detail, "", "", nil)
	testutil.MustNoErr(t, err, "the fleet's yes")
	if !yes {
		t.Fatalf("order %d: the fleet's yes found no ask %s in %s", id, job, from)
	}
	testutil.MustNoErr(t, tx.Commit(), "commit the fleet's yes")
}

// TestLinkSiblingsByEdgeUUID pins the two-robot swap pairing write: a single
// idempotent UPDATE sets sibling_order_uuid on both legs (each pointing at
// the other), keyed on edge_uuid so it is independent of which leg's
// ComplexOrderRequest landed first and of Core's own ids. Task 0 of the
// ALN_003 swap-starvation fix. Asserts the column via raw SQL because the
// write side ships ahead of the read (no domain field yet).
func TestLinkSiblingsByEdgeUUID(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	supply := newPendingOrder("uuid-supply")
	evac := newPendingOrder("uuid-evac")
	other := newPendingOrder("uuid-other")
	testutil.MustNoErr(t, orders.Create(db, supply), "create supply")
	testutil.MustNoErr(t, orders.Create(db, evac), "create evac")
	testutil.MustNoErr(t, orders.Create(db, other), "create other")

	sib := func(edgeUUID string) string {
		var s string
		testutil.MustNoErr(t, db.QueryRow(
			`SELECT sibling_order_uuid FROM orders WHERE edge_uuid=$1`, edgeUUID).Scan(&s),
			"select sibling for "+edgeUUID)
		return s
	}

	n, err := orders.LinkSiblingsByEdgeUUID(db, "uuid-supply", "uuid-evac")
	testutil.MustNoErr(t, err, "link")
	if n != 2 {
		t.Fatalf("rows updated = %d, want 2", n)
	}
	if got := sib("uuid-supply"); got != "uuid-evac" {
		t.Errorf("supply.sibling_order_uuid = %q, want uuid-evac", got)
	}
	if got := sib("uuid-evac"); got != "uuid-supply" {
		t.Errorf("evac.sibling_order_uuid = %q, want uuid-supply", got)
	}
	if got := sib("uuid-other"); got != "" {
		t.Errorf("unrelated order touched: sibling_order_uuid = %q, want empty", got)
	}

	// Idempotent: re-linking yields the same result.
	n2, err := orders.LinkSiblingsByEdgeUUID(db, "uuid-supply", "uuid-evac")
	testutil.MustNoErr(t, err, "relink")
	if n2 != 2 || sib("uuid-supply") != "uuid-evac" {
		t.Errorf("relink not idempotent: n=%d supply=%q", n2, sib("uuid-supply"))
	}
}

// -------- Order CRUD lifecycle ---------------------------------------------

func TestOrderCRUD(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	o := newPendingOrder("uuid-crud")
	o.PayloadDesc = "steel tote"
	o.PayloadCode = "PART-A"
	o.Priority = 5

	testutil.MustNoErr(t, orders.Create(db, o), "Create")
	if o.ID == 0 {
		t.Fatal("Create must assign o.ID")
	}

	got, err := orders.Get(db, o.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.EdgeUUID != "uuid-crud" {
		t.Errorf("EdgeUUID = %q, want %q", got.EdgeUUID, "uuid-crud")
	}
	if got.Status != "pending" {
		t.Errorf("Status = %q, want pending", got.Status)
	}
	if got.PayloadDesc != "steel tote" {
		t.Errorf("PayloadDesc = %q, want steel tote", got.PayloadDesc)
	}
	if got.PayloadCode != "PART-A" {
		t.Errorf("PayloadCode = %q, want PART-A", got.PayloadCode)
	}
	if got.Priority != 5 {
		t.Errorf("Priority = %d, want 5", got.Priority)
	}
	if got.DeliveryNode != "LINE1-IN" {
		t.Errorf("DeliveryNode = %q, want LINE1-IN", got.DeliveryNode)
	}

	// GetByUUID
	gotUUID, err := orders.GetByUUID(db, "uuid-crud")
	if err != nil {
		t.Fatalf("GetByUUID: %v", err)
	}
	if gotUUID.ID != o.ID {
		t.Errorf("GetByUUID.ID = %d, want %d", gotUUID.ID, o.ID)
	}

	// -> dispatched by the fleet's yes naming rds-123 (also writes history).
	// A status write sets the status alone, and a `dispatched` row names its job
	// (orders_dispatched_names_its_job).
	fleetYes(t, db, o.ID, protocol.StatusPending, "rds-123", "sent to RDS")
	got2, err := orders.Get(db, o.ID)
	if err != nil {
		t.Fatalf("Get after the fleet's yes: %v", err)
	}
	if got2.Status != "dispatched" {
		t.Errorf("Status = %q, want dispatched", got2.Status)
	}
	// Non-terminal transition clears error_detail.
	if got2.ErrorDetail != "" {
		t.Errorf("ErrorDetail = %q, want empty on non-terminal transition", got2.ErrorDetail)
	}

	// UpdateVendor
	testutil.MustNoErr(t, orders.UpdateVendor(db, o.ID, "rds-123", "RUNNING", "AMB-01"), "UpdateVendor")
	got3, _ := orders.Get(db, o.ID)
	if got3.VendorOrderID != "rds-123" {
		t.Errorf("VendorOrderID = %q, want rds-123", got3.VendorOrderID)
	}
	if got3.VendorState != "RUNNING" {
		t.Errorf("VendorState = %q, want RUNNING", got3.VendorState)
	}
	if got3.RobotID != "AMB-01" {
		t.Errorf("RobotID = %q, want AMB-01", got3.RobotID)
	}

	// GetByVendorID
	byVendor, err := orders.GetByVendorID(db, "rds-123")
	if err != nil {
		t.Fatalf("GetByVendorID: %v", err)
	}
	if byVendor.ID != o.ID {
		t.Errorf("GetByVendorID.ID = %d, want %d", byVendor.ID, o.ID)
	}

	// UpdateRobotID (narrow, only touches robot_id)
	testutil.MustNoErr(t, orders.UpdateRobotID(db, o.ID, "AMB-99"), "UpdateRobotID")
	got4, _ := orders.Get(db, o.ID)
	if got4.RobotID != "AMB-99" {
		t.Errorf("RobotID = %q, want AMB-99", got4.RobotID)
	}
	if got4.VendorOrderID != "rds-123" {
		t.Errorf("UpdateRobotID should leave VendorOrderID intact, got %q", got4.VendorOrderID)
	}
	if got4.VendorState != "RUNNING" {
		t.Errorf("UpdateRobotID should leave VendorState intact, got %q", got4.VendorState)
	}

	// Complete sets completed_at (status handled separately).
	testutil.MustNoErr(t, orders.Complete(db, o.ID), "Complete")
	got5, _ := orders.Get(db, o.ID)
	if got5.CompletedAt == nil {
		t.Error("CompletedAt should be set after Complete")
	}
}

// -------- UpdateStatusFrom refuses terminal writes (the guard) -------------

// TestUpdateStatusFrom_RefusesTerminal pins the guard: a raw status write to
// any terminal status is refused, because terminal transitions must go through
// TerminalizeOrder (which ALSO releases claims + reservations atomically). A raw
// terminal write here would leave them behind and brick the bin — the leak the
// guard closes. The write's from is the row's own status, so only the guard
// can refuse it. (Was TestUpdateStatus_PreservesErrorDetailOnTerminal, which
// pinned the leak-enabling behavior; error_detail on terminals is now covered by
// TerminalizeOrder. Then it was TestUpdateStatus_RefusesTerminal, on the
// id-only writer D27 deleted with its last caller; the CAS writer has the
// guard.)
func TestUpdateStatusFrom_RefusesTerminal(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	o := newPendingOrder("uuid-term-guard")
	testutil.MustNoErr(t, orders.Create(db, o), "Create")

	for _, term := range []string{"failed", "cancelled", "skipped", "confirmed"} {
		if _, err := orders.UpdateStatusFrom(db, o.ID, "pending", term, "should be refused"); err == nil {
			t.Errorf("UpdateStatusFrom(%q): want error (terminals must go through TerminalizeOrder), got nil", term)
		}
		got, _ := orders.Get(db, o.ID)
		if got.Status != "pending" {
			t.Errorf("after refused UpdateStatusFrom(%q), status = %q, want pending (the write must not apply)", term, got.Status)
		}
	}
}

// TestOrders_ADispatchedRowNamesItsJob: orders_dispatched_names_its_job holds
// every write of `dispatched` to naming the fleet's job. A vendorless
// `dispatched` write is refused by the rule, whichever writer sends it, and one
// naming its job lands. It is the runtime half of store's
// deleted TestOrderMigration_V183_TheRuleRefusesANewBreakAndKeepsTheOldRows; the rows
// already breaking the rule when v183 added it NOT VALID stay at the plants,
// and TestListTrackedVendorOrderIDs below holds one by dropping the rule.
func TestOrders_ADispatchedRowNamesItsJob(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	o := newPendingOrder("uuid-dispatched-names-its-job")
	testutil.MustNoErr(t, orders.Create(db, o), "Create")

	_, err := db.Exec(`UPDATE orders SET status='dispatched', vendor_order_id='' WHERE id=$1`, o.ID)
	if err == nil || !strings.Contains(err.Error(), "orders_dispatched_names_its_job") {
		t.Errorf("a vendorless `dispatched` write = %v, want the rule's refusal", err)
	}
	_, err = db.Exec(`UPDATE orders SET status='dispatched', vendor_order_id='sg-v183' WHERE id=$1`, o.ID)
	testutil.MustNoErr(t, err, "a `dispatched` write naming its job")
	got, err := orders.Get(db, o.ID)
	testutil.MustNoErr(t, err, "read the order")
	if got.Status != protocol.StatusDispatched || got.VendorOrderID != "sg-v183" {
		t.Errorf("the order reads %s naming %q, want dispatched naming sg-v183", got.Status, got.VendorOrderID)
	}
}

// -------- History: append via the status writes, list oldest-first --------

func TestHistory_AppendAndList(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	o := newPendingOrder("uuid-history")
	testutil.MustNoErr(t, orders.Create(db, o), "Create")

	// The first entry is the BIRTH row, written by the INSERT itself
	// (orders.Create) so an order created directly at a status still has a start
	// to its timeline. The three that follow are the transitions.
	events := []struct {
		status string
		detail string
	}{
		{"pending", "order created"},
		{"dispatched", "sent to RDS"},
		{"in_transit", "robot moving"},
		{"delivered", "arrived at line"}, // non-terminal; the status writes refuse terminals
	}
	for i, e := range events[1:] {
		if e.status == "dispatched" {
			// The fleet's yes writes `dispatched` with its job and its history row;
			// a status write sets the status alone, which the rule refuses
			// (orders_dispatched_names_its_job).
			fleetYes(t, db, o.ID, protocol.StatusPending, "sg-uuid-history", e.detail)
			continue
		}
		// events[i] is the status before e: each write is the CAS from it.
		if moved, err := orders.UpdateStatusFrom(db, o.ID, events[i].status, e.status, e.detail); err != nil || !moved {
			t.Fatalf("UpdateStatusFrom %s: moved=%v err=%v", e.status, moved, err)
		}
	}

	hist, err := orders.ListHistory(db, o.ID)
	if err != nil {
		t.Fatalf("ListHistory: %v", err)
	}
	if len(hist) != len(events) {
		t.Fatalf("history len = %d, want %d", len(hist), len(events))
	}
	// Assert full ordering (ListHistory returns oldest-first / ascending id)
	// and set-equality of (status, detail) pairs.
	for i, got := range hist {
		if string(got.Status) != events[i].status {
			t.Errorf("history[%d].Status = %q, want %q", i, got.Status, events[i].status)
		}
		if got.Detail != events[i].detail {
			t.Errorf("history[%d].Detail = %q, want %q", i, got.Detail, events[i].detail)
		}
		if got.OrderID != o.ID {
			t.Errorf("history[%d].OrderID = %d, want %d", i, got.OrderID, o.ID)
		}
		if i > 0 && hist[i].ID <= hist[i-1].ID {
			t.Errorf("history[%d].ID = %d not strictly after history[%d].ID = %d",
				i, hist[i].ID, i-1, hist[i-1].ID)
		}
	}
}

// -------- List + status filter --------------------------------------------

func TestList_FilterByStatus(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	mk := func(uuid, status string) {
		o := newPendingOrder(uuid)
		o.Status = protocol.Status(status)
		if err := orders.Create(db, o); err != nil {
			t.Fatalf("Create %s: %v", uuid, err)
		}
	}
	mk("p1", "pending")
	mk("p2", "pending")
	mk("p3", "pending")
	mk("c1", "confirmed")
	mk("c2", "confirmed")
	mk("f1", "failed")

	all, err := orders.List(db, "", 100)
	if err != nil {
		t.Fatalf("List all: %v", err)
	}
	if len(all) != 6 {
		t.Errorf("List all len = %d, want 6", len(all))
	}

	pending, err := orders.List(db, "pending", 100)
	if err != nil {
		t.Fatalf("List pending: %v", err)
	}
	if len(pending) != 3 {
		t.Errorf("pending len = %d, want 3", len(pending))
	}
	for _, o := range pending {
		if o.Status != "pending" {
			t.Errorf("found non-pending order %q in pending filter", o.Status)
		}
	}

	confirmed, _ := orders.List(db, "confirmed", 100)
	if len(confirmed) != 2 {
		t.Errorf("confirmed len = %d, want 2", len(confirmed))
	}

	// Limit is honored.
	limited, _ := orders.List(db, "", 2)
	if len(limited) != 2 {
		t.Errorf("limit=2 returned %d rows", len(limited))
	}

	// ListActive: 6 total - 2 confirmed - 1 failed = 3.
	active, err := orders.ListActive(db)
	if err != nil {
		t.Fatalf("ListActive: %v", err)
	}
	if len(active) != 3 {
		t.Errorf("active len = %d, want 3", len(active))
	}
	for _, o := range active {
		if o.Status == "confirmed" || o.Status == "failed" || o.Status == "cancelled" || o.Status == "skipped" {
			t.Errorf("ListActive returned terminal status %q", o.Status)
		}
	}
}

// Plant 2026-05-12: order 796 (ALN_002 evac) was terminated via SkipOrderAtomic
// on the dispatcher's no_source_bin path. Core's dashboard kept showing it as
// active because ListActive's NOT IN list predated the addition of
// StatusSkipped to the protocol state machine. Pin the regression.
func TestListActive_ExcludesSkipped(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	mk := func(uuid, status string) {
		o := newPendingOrder(uuid)
		o.Status = protocol.Status(status)
		if err := orders.Create(db, o); err != nil {
			t.Fatalf("Create %s: %v", uuid, err)
		}
	}
	mk("p", "pending")
	mk("s", "skipped")

	active, err := orders.ListActive(db)
	if err != nil {
		t.Fatalf("ListActive: %v", err)
	}
	for _, o := range active {
		if o.Status == "skipped" {
			t.Errorf("ListActive returned skipped order %s — skipped is terminal", o.EdgeUUID)
		}
	}
}

// -------- ListFiltered: statuses, station, since, limit, offset -----------

func TestListFiltered(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	mk := func(uuid, status, station string) int64 {
		o := newPendingOrder(uuid)
		o.Status = protocol.Status(status)
		o.StationUID = station
		createAt(t, d, o, "sg-"+uuid)
		return o.ID
	}
	mk("u1", "pending", "line-1")
	mk("u2", "confirmed", "line-1")
	mk("u3", "pending", "line-2")
	mk("u4", "dispatched", "line-1")
	mk("u5", "failed", "line-2")

	// Statuses IN (...)
	got, err := orders.ListFiltered(db, orders.Filter{Statuses: []string{"pending", "dispatched"}})
	if err != nil {
		t.Fatalf("ListFiltered statuses: %v", err)
	}
	if len(got) != 3 {
		t.Errorf("statuses filter len = %d, want 3", len(got))
	}
	for _, o := range got {
		if o.Status != "pending" && o.Status != "dispatched" {
			t.Errorf("unexpected status %q in statuses filter", o.Status)
		}
	}

	// StationID.
	st1, err := orders.ListFiltered(db, orders.Filter{StationID: "line-1"})
	if err != nil {
		t.Fatalf("ListFiltered station: %v", err)
	}
	if len(st1) != 3 {
		t.Errorf("station=line-1 len = %d, want 3", len(st1))
	}
	for _, o := range st1 {
		if o.StationUID != "line-1" {
			t.Errorf("StationID = %q, want line-1", o.StationUID)
		}
	}

	// Combined.
	combo, _ := orders.ListFiltered(db, orders.Filter{Statuses: []string{"pending"}, StationID: "line-2"})
	if len(combo) != 1 {
		t.Errorf("combined filter len = %d, want 1", len(combo))
	}

	// Pagination: limit + offset, sorted id DESC, no overlap.
	page1, _ := orders.ListFiltered(db, orders.Filter{Limit: 2, Offset: 0})
	if len(page1) != 2 {
		t.Errorf("page1 len = %d, want 2", len(page1))
	}
	page2, _ := orders.ListFiltered(db, orders.Filter{Limit: 2, Offset: 2})
	if len(page2) != 2 {
		t.Errorf("page2 len = %d, want 2", len(page2))
	}
	if len(page1) == 2 && page1[0].ID <= page1[1].ID {
		t.Errorf("page1 not sorted id DESC: %d then %d", page1[0].ID, page1[1].ID)
	}
	for _, a := range page1 {
		for _, b := range page2 {
			if a.ID == b.ID {
				t.Errorf("page1 and page2 overlap on id %d", a.ID)
			}
		}
	}

	// Since in the future: 0 rows.
	future := time.Now().Add(1 * time.Hour)
	none, _ := orders.ListFiltered(db, orders.Filter{Since: &future})
	if len(none) != 0 {
		t.Errorf("future-since len = %d, want 0", len(none))
	}

	// Since in the past: all rows.
	past := time.Now().Add(-24 * time.Hour)
	recent, _ := orders.ListFiltered(db, orders.Filter{Since: &past})
	if len(recent) != 5 {
		t.Errorf("past-since len = %d, want 5", len(recent))
	}
}

// -------- Compound orders: children + GetNextChild ------------------------

func TestChildOrders(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	parent := newPendingOrder("parent")
	parent.OrderType = "compound"
	testutil.MustNoErr(t, orders.Create(db, parent), "Create parent")

	children := []*domain.Order{
		{EdgeUUID: "c1", StationUID: "line-1", OrderType: "retrieve", Status: "pending", Quantity: 1, ParentOrderID: &parent.ID, Sequence: 1},
		{EdgeUUID: "c2", StationUID: "line-1", OrderType: "store", Status: "pending", Quantity: 1, ParentOrderID: &parent.ID, Sequence: 2},
		{EdgeUUID: "c3", StationUID: "line-1", OrderType: "move", Status: "pending", Quantity: 1, ParentOrderID: &parent.ID, Sequence: 3},
	}
	for _, c := range children {
		if err := orders.Create(db, c); err != nil {
			t.Fatalf("Create child %s: %v", c.EdgeUUID, err)
		}
	}

	kids, err := orders.ListChildren(db, parent.ID)
	if err != nil {
		t.Fatalf("ListChildren: %v", err)
	}
	if len(kids) != 3 {
		t.Fatalf("children len = %d, want 3", len(kids))
	}
	for i, k := range kids {
		if k.Sequence != i+1 {
			t.Errorf("kids[%d].Sequence = %d, want %d", i, k.Sequence, i+1)
		}
		if k.ParentOrderID == nil || *k.ParentOrderID != parent.ID {
			t.Errorf("kids[%d] parent mismatch", i)
		}
	}

	// GetNextChild: first pending.
	next, err := orders.GetNextChild(db, parent.ID)
	if err != nil {
		t.Fatalf("GetNextChild: %v", err)
	}
	if next.ID != children[0].ID {
		t.Errorf("GetNextChild = %d, want %d", next.ID, children[0].ID)
	}

	// Advance: mark c1 confirmed (seed the terminal state directly — the status
	// writes refuse terminals), next pending is c2.
	testdb.SeedOrderStatus(t, d, children[0].ID, "confirmed", "done")
	next2, _ := orders.GetNextChild(db, parent.ID)
	if next2.ID != children[1].ID {
		t.Errorf("GetNextChild after c1 done = %d, want %d", next2.ID, children[1].ID)
	}
}

// -------- Narrow field updates --------------------------------------------

func TestNarrowUpdates(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	o := newPendingOrder("narrow")
	testutil.MustNoErr(t, orders.Create(db, o), "Create")

	testutil.MustNoErr(t, orders.UpdateSourceNode(db, o.ID, "STORAGE-B2"), "UpdateSourceNode")
	testutil.MustNoErr(t, orders.UpdateDeliveryNode(db, o.ID, "LINE2-IN"), "UpdateDeliveryNode")
	testutil.MustNoErr(t, orders.UpdatePriority(db, o.ID, 42), "UpdatePriority")
	testutil.MustNoErr(t, orders.UpdatePayloadCode(db, o.ID, "PART-B"), "UpdatePayloadCode")
	testutil.MustNoErr(t, orders.UpdateWaitIndex(db, o.ID, 3), "UpdateWaitIndex")

	got, _ := orders.Get(db, o.ID)
	if got.SourceNode != "STORAGE-B2" {
		t.Errorf("SourceNode = %q, want STORAGE-B2", got.SourceNode)
	}
	if got.DeliveryNode != "LINE2-IN" {
		t.Errorf("DeliveryNode = %q, want LINE2-IN", got.DeliveryNode)
	}
	if got.Priority != 42 {
		t.Errorf("Priority = %d, want 42", got.Priority)
	}
	if got.PayloadCode != "PART-B" {
		t.Errorf("PayloadCode = %q, want PART-B", got.PayloadCode)
	}
	if got.WaitIndex != 3 {
		t.Errorf("WaitIndex = %d, want 3", got.WaitIndex)
	}
}

// -------- ListByStation ---------------------------------------------------

func TestListByStation(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	mk := func(uuid, station string) {
		o := newPendingOrder(uuid)
		o.StationUID = station
		if err := orders.Create(db, o); err != nil {
			t.Fatalf("Create %s: %v", uuid, err)
		}
	}
	mk("a", "line-1")
	mk("b", "line-1")
	mk("c", "line-2")

	got, err := orders.ListByStation(db, "line-1", 100)
	if err != nil {
		t.Fatalf("ListByStation: %v", err)
	}
	if len(got) != 2 {
		t.Errorf("station=line-1 len = %d, want 2", len(got))
	}
	for _, o := range got {
		if o.StationUID != "line-1" {
			t.Errorf("StationID = %q, want line-1", o.StationUID)
		}
	}

	// Limit honored.
	limited, _ := orders.ListByStation(db, "line-1", 1)
	if len(limited) != 1 {
		t.Errorf("limit=1 len = %d, want 1", len(limited))
	}
}

// -------- CountActiveByDeliveryNode / CountInFlightByDeliveryNode ---------

// claimABinFor gives the order with this uuid a claimed bin, the way dispatch
// does when it commits an order to carry one.
func claimABinFor(t *testing.T, db *sql.DB, uuid string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO bin_types (code, description) VALUES ('DEFAULT', 'Default test bin type')
		ON CONFLICT (code) DO NOTHING`); err != nil {
		t.Fatalf("ensure bin type: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO bins (bin_type_id, label, status, claimed_by)
		SELECT (SELECT id FROM bin_types WHERE code='DEFAULT'), 'CARRIED-' || $1, 'available', id
		FROM orders WHERE edge_uuid = $1`, uuid); err != nil {
		t.Fatalf("claim a bin for order %s: %v", uuid, err)
	}
}

func TestCountByDeliveryNode(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	mk := func(uuid, status, dest string) int64 {
		o := newPendingOrder(uuid)
		o.Status = protocol.Status(status)
		o.DeliveryNode = dest
		createAt(t, d, o, "sg-"+uuid)
		return o.ID
	}
	mk("q", "queued", "LINE1-IN")
	mk("d", "dispatched", "LINE1-IN")
	mk("t", "in_transit", "LINE1-IN")
	mk("ok", "confirmed", "LINE1-IN")
	mk("x", "cancelled", "LINE1-IN")
	mk("other", "dispatched", "LINE2-IN")

	// Active excludes confirmed/failed/cancelled: queued + dispatched + in_transit = 3.
	active, err := orders.CountActiveByDeliveryNode(db, "LINE1-IN")
	if err != nil {
		t.Fatalf("CountActiveByDeliveryNode: %v", err)
	}
	if active != 3 {
		t.Errorf("CountActiveByDeliveryNode(LINE1-IN) = %d, want 3", active)
	}

	// InFlight counts the orders bringing a bin — the ones holding a claimed bin —
	// and reads no status: dispatched + in_transit each carry one = 2, and the
	// queued and terminal rows hold nothing.
	for _, uuid := range []string{"d", "t"} {
		claimABinFor(t, db, uuid)
	}
	inFlight, err := orders.CountInFlightByDeliveryNode(db, "LINE1-IN")
	if err != nil {
		t.Fatalf("CountInFlightByDeliveryNode: %v", err)
	}
	if inFlight != 2 {
		t.Errorf("CountInFlightByDeliveryNode(LINE1-IN) = %d, want 2", inFlight)
	}

	// Live is the same status lens as Active (non-terminal), so it agrees at 3
	// — but the load-bearing distinction is that Live SEES the queued row
	// InFlight is blind to. That blindness is the whole of Springfield
	// 2026-08-03: the only guard against re-asking for a carrier was InFlight,
	// which could not see the orders it had just created because they were still
	// `queued`, so each evaluation looked like the first and 241 duplicates
	// piled up. Live includes that queued row. If this ever drifts back to
	// excluding queued, the dedup in ReplenishLoader stops deduping.
	live, err := orders.CountLiveByDeliveryNode(db, "LINE1-IN")
	if err != nil {
		t.Fatalf("CountLiveByDeliveryNode: %v", err)
	}
	if live != 3 {
		t.Errorf("CountLiveByDeliveryNode(LINE1-IN) = %d, want 3 (includes the queued row InFlight cannot see)", live)
	}
	if live != active {
		t.Errorf("CountLiveByDeliveryNode = %d but CountActiveByDeliveryNode = %d; they share a status lens and must agree", live, active)
	}
	if live == inFlight {
		t.Errorf("Live = InFlight = %d; Live must include queued where InFlight excludes it — this is the dedup contract", live)
	}

	// Unknown node returns 0, no error.
	zero, err := orders.CountActiveByDeliveryNode(db, "DOES-NOT-EXIST")
	if err != nil {
		t.Fatalf("CountActiveByDeliveryNode unknown: %v", err)
	}
	if zero != 0 {
		t.Errorf("unknown node count = %d, want 0", zero)
	}
}

// TestListInFlightByDeliveryNodes_IsTheGatesSet pins the bins row's inbound
// list to the dropoff gate's count: for every delivery name, the rows listed
// are exactly as many as CountInFlightByDeliveryNodeExcluding(name, 0) counts,
// in order id order, each with the order's Edge UUID, source, payload and the
// bin type of the carrier it sets down there (its row whose drop step is the
// delivery node, else named_bin_id, else none).
func TestListInFlightByDeliveryNodes_IsTheGatesSet(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	mk := func(uuid, status, dest string) int64 {
		o := newPendingOrder(uuid)
		o.Status = protocol.Status(status)
		o.DeliveryNode = dest
		o.PayloadCode = "PART-" + uuid
		createAt(t, d, o, "sg-"+uuid)
		return o.ID
	}
	ids := map[string]int64{}
	for _, o := range []struct{ uuid, status, dest string }{
		{"q", "queued", "LINE1-IN"}, {"d", "dispatched", "LINE1-IN"}, {"t", "in_transit", "LINE1-IN"},
		{"x", "cancelled", "LINE1-IN"}, {"n", "dispatched", "GRP.LINE1-IN"}, {"other", "dispatched", "LINE2-IN"},
	} {
		ids[o.uuid] = mk(o.uuid, o.status, o.dest)
	}
	for _, uuid := range []string{"d", "t", "n", "other"} {
		claimABinFor(t, db, uuid)
	}
	var kd int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bin_types (code, description) VALUES ('KD', 'synthetic') RETURNING id`).Scan(&kd), "kd type")
	var named int64
	testutil.MustNoErr(t, db.QueryRow(`INSERT INTO bins (bin_type_id, label, status) VALUES ($1, 'NAMED-1', 'available') RETURNING id`,
		kd).Scan(&named), "named bin")
	_, err := db.Exec(`UPDATE orders SET named_bin_id = $1 WHERE id = $2`, named, ids["t"])
	testutil.MustNoErr(t, err, "name a carrier")
	var sourced int64
	testutil.MustNoErr(t, db.QueryRow(`SELECT id FROM bins WHERE claimed_by = $1`, ids["d"]).Scan(&sourced), "the claimed carrier")
	testdb.SeedCartRow(t, d, ids["d"], sourced, 0, 1) // source a carrier: its row sets it down at LINE1-IN

	names := []string{"LINE1-IN", "GRP.LINE1-IN", "LINE2-IN", "NOWHERE"}
	got, err := orders.ListInFlightByDeliveryNodes(db, names)
	testutil.MustNoErr(t, err, "list")
	byNode := map[string]int{}
	for i, in := range got {
		byNode[in.DeliveryNode]++
		if i > 0 && got[i-1].OrderID >= in.OrderID {
			t.Errorf("rows not in order id order: %d after %d", in.OrderID, got[i-1].OrderID)
		}
	}
	for _, name := range names {
		n, err := orders.CountInFlightByDeliveryNodeExcluding(db, name, 0)
		testutil.MustNoErr(t, err, "count "+name)
		if byNode[name] != n {
			t.Errorf("%s: %d rows listed, the gate counts %d", name, byNode[name], n)
		}
	}
	want := []orders.DropoffInbound{
		{OrderID: ids["d"], EdgeUUID: "d", DeliveryNode: "LINE1-IN", SourceNode: "STORAGE-A1", PayloadCode: "PART-d", BinTypeCode: "DEFAULT"},
		{OrderID: ids["t"], EdgeUUID: "t", DeliveryNode: "LINE1-IN", SourceNode: "STORAGE-A1", PayloadCode: "PART-t", BinTypeCode: "KD"},
		{OrderID: ids["n"], EdgeUUID: "n", DeliveryNode: "GRP.LINE1-IN", SourceNode: "STORAGE-A1", PayloadCode: "PART-n"},
		{OrderID: ids["other"], EdgeUUID: "other", DeliveryNode: "LINE2-IN", SourceNode: "STORAGE-A1", PayloadCode: "PART-other"},
	}
	if len(got) != len(want) {
		t.Fatalf("listed %+v\nwant %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if none, err := orders.ListInFlightByDeliveryNodes(db, nil); err != nil || none != nil {
		t.Errorf("no names: %v, %v; want nothing and no statement", none, err)
	}
}

// A dig leg on its way is named by the order its station made: the dig's
// parent. The leg holds the claim and carries the bin, but its UUID is one Core
// minted (dispatch legNeed) and no Edge has a row for it; the station's order is
// the parent, which holds nothing while its legs work. The Edge counts a
// keep-staged refill that has ended as still coming while the bins row lists it
// inbound (shingo-edge engine spotComing). Named by the leg, a refill met by a
// dig ended ("reshuffle complete") while the Edge's copy still predated the
// leg's landing, and the keeper ordered a second refill behind it, which waited
// on the occupied spot (the M8 sim, 2026-11-28, a 1-Robot Swap's spare). The
// leg is built as Core issues one, station-unaware and projecting to the
// station; a station-known child (a home clear's leg) names itself
// (TestSpeaksAs_OneAnswerForEveryAsker, engine).
func TestListInFlightByDeliveryNodes_ADigLegIsNamedByItsStationsOrder(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB
	refill := newPendingOrder("refill")
	refill.DeliveryNode = "SPOT-1"
	testutil.MustNoErr(t, orders.Create(db, refill), "the station's refill")
	leg := &domain.Order{EdgeUUID: "minted-leg", StationUID: "line-1", OrderType: "move", Status: "dispatched",
		Quantity: 1, SourceNode: "LANE-1.SLOT-2", DeliveryNode: "SPOT-1", ParentOrderID: &refill.ID, Sequence: 2,
		StationUnaware: true, ProjectsToStationUID: "line-1"}
	createAt(t, d, leg, "sg-minted-leg")
	claimABinFor(t, db, "minted-leg")
	plain := newPendingOrder("plain")
	plain.Status, plain.DeliveryNode = "dispatched", "SPOT-2"
	createAt(t, d, plain, "sg-plain")
	claimABinFor(t, db, "plain")

	got, err := orders.ListInFlightByDeliveryNodes(db, []string{"SPOT-1", "SPOT-2"})
	testutil.MustNoErr(t, err, "list")
	named := map[string]string{}
	for _, in := range got {
		named[in.DeliveryNode] = in.EdgeUUID
	}
	if named["SPOT-1"] != "refill" {
		t.Errorf("the dig leg bringing a bin to SPOT-1 is named %q, want its station's order %q: "+
			"the Edge has no row for a leg's minted UUID", named["SPOT-1"], "refill")
	}
	if named["SPOT-2"] != "plain" {
		t.Errorf("an order with no parent is named %q, want its own %q", named["SPOT-2"], "plain")
	}
}

// TestCountLiveByOrigin pins the sizing half of the replenishment bound: a
// demand episode's OWN live orders, counted by origin. It shares the
// queued-inclusion contract with CountLiveByDeliveryNode and adds the origin
// scoping — and the fact that a blank origin matches nothing, which is what
// keeps an unattributed request from being bounded by someone else's episode.
func TestCountLiveByOrigin(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	const episode = "6f1d3a9c-0b52-4c8e-9a71-2d5f8e0c4b31"

	mk := func(uuid, status, origin string) int64 {
		o := newPendingOrder(uuid)
		o.Status = protocol.Status(status)
		o.DeliveryNode = "LINE1-IN"
		o.OriginID = origin
		createAt(t, d, o, "sg-"+uuid)
		return o.ID
	}
	mk("ep-q", "queued", episode)     // this episode, queued — counts
	mk("ep-d", "dispatched", episode) // this episode, in flight — counts
	mk("ep-x", "cancelled", episode)  // this episode, terminal — excluded
	// A different episode and an unattributed order must not count for this one.
	mk("other", "dispatched", "deadbeef-0000-0000-0000-000000000000") // different episode
	mk("none", "dispatched", "")                                      // unattributed

	got, err := orders.CountLiveByOrigin(db, episode)
	if err != nil {
		t.Fatalf("CountLiveByOrigin: %v", err)
	}
	if got != 2 {
		t.Errorf("CountLiveByOrigin(%s) = %d, want 2 (queued + dispatched, terminal and other-episode excluded)", episode, got)
	}

	// The queued row MUST count — same contract as the per-node live count, and
	// the reason the sizing bound can see an outstanding order that has not yet
	// sourced. Pin it directly so a future "cleanup" cannot reintroduce the
	// queued exclusion that broke the bound.
	o := newPendingOrder("ep-q2")
	o.Status = protocol.StatusQueued
	o.DeliveryNode = "LINE1-IN"
	o.OriginID = episode
	if err := orders.Create(db, o); err != nil {
		t.Fatalf("Create ep-q2: %v", err)
	}
	if got, err := orders.CountLiveByOrigin(db, episode); err != nil {
		t.Fatalf("CountLiveByOrigin after queued insert: %v", err)
	} else if got != 3 {
		t.Errorf("after adding a queued order, CountLiveByOrigin = %d, want 3 — queued must count or the dedup bound is blind to its own orders", got)
	}

	// An unknown (but well-formed) origin matches nothing: 0, no error. The
	// empty-string case is deliberately NOT tested here — origin_id is a UUID
	// column and rejects "" with an ERROR, which is exactly why the caller
	// (episodeOutstanding) guards the blank case before calling. Pinning the
	// error at this layer would duplicate that guard; pinning the clean-empty
	// result on a valid-but-unknown UUID is the contract this function owns.
	if got, err := orders.CountLiveByOrigin(db, "00000000-0000-0000-0000-000000000000"); err != nil {
		t.Fatalf("CountLiveByOrigin(unknown): %v", err)
	} else if got != 0 {
		t.Errorf("CountLiveByOrigin(unknown UUID) = %d, want 0", got)
	}
}

// -------- ListDispatchedVendorOrderIDs ------------------------------------

// TestListTrackedVendorOrderIDs pins what Core keeps watching across a restart.
//
// The faulted case is the reason this test's name changed. This query is what
// re-registers orders with the fleet poller at boot, and it selected the
// vendor-ACTIVE set, which excludes faulted. A faulted order is one the fleet
// failed while it was holding a bin; it ends when its grace period expires, and
// that period only runs while the poller is watching. So a faulted order that
// lived through a restart was never polled again, never expired, and — because
// faulted is deliberately outside both the stuck sweep and the stale-order
// anomaly — nothing else noticed either, while it went on blocking changeovers
// at its node.
func TestListTrackedVendorOrderIDs(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB
	// The no-vendor row stands for a `dispatched` row written before v183, which
	// the rule (NOT VALID) leaves at a plant; this database drops it to hold one.
	_, err := db.Exec(`ALTER TABLE orders DROP CONSTRAINT IF EXISTS orders_dispatched_names_its_job`)
	testutil.MustNoErr(t, err, "drop the rule to hold a row from before v183")

	mk := func(uuid, status, vendorID string) int64 {
		o := newPendingOrder(uuid)
		o.Status = protocol.Status(status)
		if vendorID == "" {
			testutil.MustNoErr(t, orders.Create(db, o), "create "+uuid)
			return o.ID
		}
		createAt(t, d, o, vendorID)
		if err := orders.UpdateVendor(db, o.ID, vendorID, "RUNNING", ""); err != nil {
			t.Fatalf("UpdateVendor %s: %v", uuid, err)
		}
		return o.ID
	}
	mk("d1", "dispatched", "rds-1")
	mk("d2", "in_transit", "rds-2")
	mk("d3", "staged", "rds-3")
	// The fleet still has this one and its grace period has to keep running.
	mk("d4", "faulted", "rds-4")
	mk("done", "confirmed", "rds-done")  // excluded: terminal
	mk("pending", "pending", "rds-pend") // excluded: not handed to the fleet
	mk("no-vendor", "dispatched", "")    // excluded: empty vendor_order_id

	ids, err := orders.ListTrackedVendorOrderIDs(db)
	if err != nil {
		t.Fatalf("ListTrackedVendorOrderIDs: %v", err)
	}
	if len(ids) != 4 {
		t.Fatalf("len = %d, want 4; got %v.\nA faulted order missing here is one the poller never watches again after a restart, so its grace period never expires and the block it holds never clears.", len(ids), ids)
	}
	want := map[string]bool{"rds-1": false, "rds-2": false, "rds-3": false, "rds-4": false}
	for _, id := range ids {
		if _, ok := want[id]; !ok {
			t.Errorf("unexpected vendor id %q", id)
			continue
		}
		want[id] = true
	}
	for id, seen := range want {
		if !seen {
			t.Errorf("missing vendor id %q", id)
		}
	}
}

// -------- ListActiveBySourceRef -------------------------------------------

func TestListActiveBySourceRef(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	mk := func(uuid, status, src string) int64 {
		o := newPendingOrder(uuid)
		o.Status = protocol.Status(status)
		o.SourceNode = src
		createAt(t, d, o, "sg-"+uuid)
		return o.ID
	}
	mk("p", "pending", "STORAGE-A1")
	mk("s", "sourcing", "STORAGE-A1") // excluded: not pre-dispatch since C1 (history only)
	mk("q", "queued", "STORAGE-A1")
	mk("d", "dispatched", "STORAGE-A1") // excluded: past pre-dispatch
	mk("p2", "pending", "STORAGE-B2")
	mk("p3", "pending", "STORAGE-C3") // excluded: source not in filter

	got, err := orders.ListActiveBySourceRef(db, []string{"STORAGE-A1", "STORAGE-B2"})
	if err != nil {
		t.Fatalf("ListActiveBySourceRef: %v", err)
	}
	if len(got) != 3 {
		t.Errorf("len = %d, want 3", len(got))
	}
	for _, o := range got {
		if o.Status != "pending" && o.Status != "queued" {
			t.Errorf("unexpected status %q", o.Status)
		}
		if o.SourceNode != "STORAGE-A1" && o.SourceNode != "STORAGE-B2" {
			t.Errorf("unexpected source %q", o.SourceNode)
		}
	}

	// Empty names short-circuits to nil, nil.
	none, err := orders.ListActiveBySourceRef(db, nil)
	if err != nil {
		t.Fatalf("ListActiveBySourceRef nil: %v", err)
	}
	if none != nil {
		t.Errorf("expected nil slice for empty names, got %d rows", len(none))
	}
}

// -------- ListAcquiring (pending + queued, top-level, FIFO within priority) --------

func TestListAcquiring(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	mk := func(uuid, status string) int64 {
		o := newPendingOrder(uuid)
		o.Status = protocol.Status(status)
		if err := orders.Create(db, o); err != nil {
			t.Fatalf("Create %s: %v", uuid, err)
		}
		return o.ID
	}
	id1 := mk("q1", "queued")
	// KEEP: timestamp separation — distinct created_at for FIFO ordering.
	time.Sleep(10 * time.Millisecond)
	id2 := mk("q2", "queued")
	time.Sleep(10 * time.Millisecond)
	mk("s1", "sourcing")      // not acquiring: not a status since C1 (history only)
	id3 := mk("p", "pending") // acquiring since C1: every order is born here
	mk("c", "confirmed")      // not acquiring

	got, err := orders.ListAcquiring(db)
	if err != nil {
		t.Fatalf("ListAcquiring: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3 (2 queued + 1 pending; sourcing/confirmed excluded)", len(got))
	}
	if got[0].ID != id1 || got[1].ID != id2 || got[2].ID != id3 {
		t.Errorf("FIFO order wrong: got [%d, %d, %d], want [%d, %d, %d]",
			got[0].ID, got[1].ID, got[2].ID, id1, id2, id3)
	}
}

// -------- ListByBinID: a cart's orders, through its rows ------------------

func TestListByBinID_ACartsOrdersByItsRows(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	fx := testdb.SetupStandardData(t, d)
	db := d.DB

	bin := testdb.CreateBinAtNode(t, d, "PART-A", fx.StorageNode.ID, "BIN-X")

	o := newPendingOrder("bin-owner")
	testutil.MustNoErr(t, orders.Create(db, o), "Create order")

	// (C1: a top-level pending order pointing at a bin holds its reservation, or
	// the teardown reads a pointer wedge; the pointer is incidental here.)
	testdb.ReserveBin(t, d, o.ID, bin.ID)
	testdb.HoldCart(t, d, o.ID, bin.ID)
	got, _ := orders.Get(db, o.ID)
	if cart := testdb.OnlyCart(t, got); cart == nil || *cart != bin.ID {
		t.Errorf("the order's cart = %v, want %d", cart, bin.ID)
	}

	list, err := orders.ListByBinID(db, bin.ID, 10)
	if err != nil {
		t.Fatalf("ListByBinID: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("len = %d, want 1", len(list))
	}
	if list[0].ID != o.ID {
		t.Errorf("ListByBinID[0].ID = %d, want %d", list[0].ID, o.ID)
	}

	// An unknown cart returns empty.
	empty, err := orders.ListByBinID(db, 999999, 10)
	if err != nil {
		t.Fatalf("ListByBinID unknown: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("unknown bin len = %d, want 0", len(empty))
	}
}

// -------- An order's carts: ReplaceOrderBins, ListOrderBins, Order.Carts

// TestOrderBins_ReRecordingALiftUpdatesInPlace pins the grain: one row per
// lift, upserted on its pick step.
//
// Measured on the lane-stress rig 2026-08-13, during a window in which five
// demands were stuck in a re-drive loop: 2,472 junction rows for a handful of
// orders, 450 of them identical for one (order, step, bin), because the insert
// was bare and every re-run of an allocation added the same row again. Nothing
// read a wrong answer, so the cost was writes, unbounded growth for as long as
// an order stayed stuck, and a table nobody could read during the incident.
//
// A DIFFERENT PICK STEP IS A DIFFERENT LIFT, not the same claim moved: a
// relayed cart is lifted twice, and has two rows.
func TestOrderBins_ReRecordingALiftUpdatesInPlace(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	fx := testdb.SetupStandardData(t, d)
	db := d.DB

	bin := testdb.CreateBinAtNode(t, d, "PART-A", fx.StorageNode.ID, "BIN-DUP")
	o := newPendingOrder("junction-dup")
	o.OrderType = "compound"
	o.StepsJSON = `[{"action":"wait","node":"LINE1-IN"},{"action":"pickup","node":"STORAGE-A1"},{"action":"dropoff","node":"STAGE"},` +
		`{"action":"wait","node":"LINE1-IN"},{"action":"pickup","node":"STAGE"},{"action":"dropoff","node":"LINE1-IN"}]`
	testutil.MustNoErr(t, orders.Create(db, o), "Create order")

	lift := orders.OrderBinRow{BinID: bin.ID, PickStep: 1, DropStep: 2}
	for i := 0; i < 3; i++ {
		testutil.MustNoErr(t, orders.ReplaceOrderBins(db, o.ID, []orders.OrderBinRow{lift}),
			"re-record the same lift")
	}
	list, err := orders.ListOrderBins(db, o.ID)
	testutil.MustNoErr(t, err, "ListOrderBins")
	if len(list) != 1 {
		t.Fatalf("len = %d after recording one lift three times, want 1. A retried allocation must "+
			"not grow the rows: on the rig this reached 450 identical rows for a single bin while "+
			"its order sat stuck", len(list))
	}

	relay := orders.OrderBinRow{BinID: bin.ID, PickStep: 4, DropStep: 5}
	testutil.MustNoErr(t, orders.ReplaceOrderBins(db, o.ID, []orders.OrderBinRow{lift, relay}),
		"record a second lift of the cart")
	list, err = orders.ListOrderBins(db, o.ID)
	testutil.MustNoErr(t, err, "ListOrderBins after the second lift")
	if len(list) != 2 || list[0].PickStep != 1 || list[1].PickStep != 4 || list[1].DropStep != 5 {
		t.Fatalf("rows = %+v, want the lift (1, 2) and the lift (4, 5)", list)
	}
}

// TestOrderBins_ReadInPlanOrder pins the order an order's rows are read in, by
// both readers: ListOrderBins and the order's own carts (SelectCols), by pick
// step whatever order they were written in.
func TestOrderBins_ReadInPlanOrder(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	fx := testdb.SetupStandardData(t, d)
	db := d.DB

	bin1 := testdb.CreateBinAtNode(t, d, "PART-A", fx.StorageNode.ID, "BIN-1")
	bin2 := testdb.CreateBinAtNode(t, d, "PART-A", fx.StorageNode.ID, "BIN-2")

	o := newPendingOrder("junction")
	o.OrderType = "compound"
	o.StepsJSON = `[{"action":"pickup","node":"STORAGE-A1"},{"action":"dropoff","node":"LINE1-IN"},` +
		`{"action":"pickup","node":"STORAGE-A1"},{"action":"dropoff","node":"LINE1-IN"}]`
	testutil.MustNoErr(t, orders.Create(db, o), "Create order")

	testutil.MustNoErr(t, orders.ReplaceOrderBins(db, o.ID, []orders.OrderBinRow{
		{BinID: bin2.ID, PickStep: 2, DropStep: 3},
		{BinID: bin1.ID, PickStep: 0, DropStep: 1},
	}), "rows written out of plan order")

	list, err := orders.ListOrderBins(db, o.ID)
	testutil.MustNoErr(t, err, "ListOrderBins")
	if len(list) != 2 || list[0].BinID != bin1.ID || list[0].PickStep != 0 || list[1].BinID != bin2.ID || list[1].PickStep != 2 {
		t.Fatalf("rows = %+v, want bin %d at 0 then bin %d at 2", list, bin1.ID, bin2.ID)
	}
	for _, ob := range list {
		if ob.OrderID != o.ID || ob.CreatedAt.IsZero() {
			t.Errorf("row %+v: want order %d and a created_at", ob, o.ID)
		}
	}
	got, err := orders.Get(db, o.ID)
	testutil.MustNoErr(t, err, "the order with its carts")
	if len(got.Carts) != 2 || got.Carts[0].BinID != bin1.ID || got.Carts[1].BinID != bin2.ID {
		t.Errorf("carts = %+v, want bin %d then bin %d", got.Carts, bin1.ID, bin2.ID)
	}

	none, err := orders.ListOrderBins(db, 999999)
	testutil.MustNoErr(t, err, "ListOrderBins unknown")
	if len(none) != 0 {
		t.Errorf("unknown-order len = %d, want 0", len(none))
	}
}

// -------- ScanOrder / ScanOrders: raw-row consumption --------------------

func TestScanOrders_DirectSQL(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB

	for i := 1; i <= 3; i++ {
		o := newPendingOrder("scan-" + string(rune('0'+i)))
		testutil.MustNoErr(t, orders.Create(db, o), "Create")
	}

	// Exercise ScanOrder via a single-row QueryRow.
	row := db.QueryRow(`SELECT ` + orders.SelectCols + ` FROM orders ORDER BY id DESC LIMIT 1`)
	o, err := orders.ScanOrder(row)
	if err != nil {
		t.Fatalf("ScanOrder single: %v", err)
	}
	if o.EdgeUUID == "" {
		t.Error("ScanOrder: EdgeUUID should not be empty")
	}

	// Exercise ScanOrders via a multi-row Query.
	rows, err := db.Query(`SELECT ` + orders.SelectCols + ` FROM orders ORDER BY id`)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer rows.Close()
	all, err := orders.ScanOrders(rows)
	if err != nil {
		t.Fatalf("ScanOrders: %v", err)
	}
	if len(all) != 3 {
		t.Errorf("ScanOrders len = %d, want 3", len(all))
	}
}

// TestRobotsByUUID_OrdersTheFleetHoldsOnARobot pins the live robot feed's one
// read: the station and robot of each named order the fleet holds on a robot
// (in transit, dispatched, faulted), and nothing for one back in queued with
// the robot of its cancelled leg still on the row, a confirmed one (its robot
// has driven off), one with no robot yet, or one not named.
func TestRobotsByUUID_OrdersTheFleetHoldsOnARobot(t *testing.T) {
	t.Parallel()
	d := testdb.Open(t)
	db := d.DB
	mk := func(uuid, station string, status protocol.Status, robot string) {
		t.Helper()
		o := newPendingOrder(uuid)
		o.StationUID, o.Status = station, status
		// A `dispatched` order names its job in the write that makes it so: the
		// one the vendor write below names, or its own when it has no robot.
		job := "sg-" + uuid
		if robot != "" {
			job = "v-" + uuid
		}
		createAt(t, d, o, job)
		if robot != "" {
			testutil.MustNoErr(t, orders.UpdateVendor(db, o.ID, "v-"+uuid, "RUNNING", robot), "robot on "+uuid)
		}
	}
	mk("u-live", "edge.a", protocol.StatusInTransit, "AMR-01")
	mk("u-other", "edge.b", protocol.StatusDispatched, "AMR-02")
	mk("u-fault", "edge.a", protocol.StatusFaulted, "AMR-05")
	mk("u-parked", "edge.a", protocol.StatusQueued, "AMR-06")
	mk("u-done", "edge.a", protocol.StatusConfirmed, "AMR-03")
	mk("u-norobot", "edge.a", protocol.StatusDispatched, "")
	mk("u-unnamed", "edge.a", protocol.StatusInTransit, "AMR-04")

	got, err := orders.RobotsByUUID(db, []string{"u-live", "u-other", "u-fault", "u-parked", "u-done", "u-norobot", "u-missing"})
	testutil.MustNoErr(t, err, "read")
	byUUID := map[string]orders.OrderRobot{}
	for _, r := range got {
		byUUID[r.UUID] = r
	}
	want := map[string]orders.OrderRobot{
		"u-live":  {UUID: "u-live", StationUID: "edge.a", RobotID: "AMR-01"},
		"u-other": {UUID: "u-other", StationUID: "edge.b", RobotID: "AMR-02"},
		"u-fault": {UUID: "u-fault", StationUID: "edge.a", RobotID: "AMR-05"},
	}
	if len(byUUID) != len(want) {
		t.Errorf("read %+v, want exactly %v", got, want)
	}
	for u, w := range want {
		if byUUID[u] != w {
			t.Errorf("%s read as %+v, want %+v", u, byUUID[u], w)
		}
	}
	if got, err := orders.RobotsByUUID(db, nil); err != nil || got != nil {
		t.Errorf("no uuids = %v, %v; want nothing and no error", got, err)
	}
}
