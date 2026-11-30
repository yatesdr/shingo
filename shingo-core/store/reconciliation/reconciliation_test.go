//go:build docker

package reconciliation_test

import (
	"testing"
	"time"

	"shingocore/internal/testdb"
	"shingocore/store/bins"
	"shingocore/store/messaging"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reconciliation"
)

func TestCoverage_ListOrderCompletionAnomalies(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	node := &nodes.Node{Name: "LINE-1", Enabled: true}
	if err := nodes.Create(db.DB, node); err != nil {
		t.Fatalf("create node: %v", err)
	}
	binType := &bins.BinType{Code: "TOTE", Description: "Tote"}
	if err := bins.CreateType(db.DB, binType); err != nil {
		t.Fatalf("create bin type: %v", err)
	}
	bin := &bins.Bin{BinTypeID: binType.ID, Label: "BIN-1", Description: "Test bin", NodeID: &node.ID, Status: "available"}
	if err := bins.Create(db.DB, bin); err != nil {
		t.Fatalf("create bin: %v", err)
	}

	claimed := &orders.Order{EdgeUUID: "claimed-terminal", StationUID: "edge.1", OrderType: "retrieve", Status: "pending", Quantity: 1, DeliveryNode: node.Name}
	claimed.HoldFromBirth(bin.ID)
	if err := orders.Create(db.DB, claimed); err != nil {
		t.Fatalf("create claimed order: %v", err)
	}
	testdb.ClaimBinForTest(t, db, bin.ID, claimed.ID)
	testdb.SeedOrderStatus(t, db, claimed.ID, "failed", "test failure")

	missingBin := &orders.Order{EdgeUUID: "missing-bin", StationUID: "edge.1", OrderType: "retrieve", Status: "pending", Quantity: 1, DeliveryNode: node.Name}
	if err := orders.Create(db.DB, missingBin); err != nil {
		t.Fatalf("create missing-bin order: %v", err)
	}
	if err := orders.Complete(db.DB, missingBin.ID); err != nil {
		t.Fatalf("complete order: %v", err)
	}

	confirmedNoComplete := &orders.Order{EdgeUUID: "confirmed-no-complete", StationUID: "edge.1", OrderType: "retrieve", Status: "pending", Quantity: 1, DeliveryNode: node.Name}
	confirmedNoComplete.HoldFromBirth(bin.ID)
	if err := orders.Create(db.DB, confirmedNoComplete); err != nil {
		t.Fatalf("create confirmed-no-complete order: %v", err)
	}
	testdb.SeedOrderStatus(t, db, confirmedNoComplete.ID, "confirmed", "receipt accepted")

	anomalies, err := reconciliation.ListOrderCompletionAnomalies(db.DB)
	if err != nil {
		t.Fatalf("list anomalies: %v", err)
	}
	if len(anomalies) != 3 {
		t.Fatalf("expected 3 anomalies, got %d", len(anomalies))
	}
	issues := map[string]bool{}
	for _, a := range anomalies {
		issues[a.Issue] = true
	}
	if !issues["terminal_order_still_claims_bin"] {
		t.Fatalf("expected terminal_order_still_claims_bin anomaly")
	}
	if !issues["completed_order_missing_bin"] {
		t.Fatalf("expected completed_order_missing_bin anomaly")
	}
	if !issues["confirmed_without_completed_at"] {
		t.Fatalf("expected confirmed_without_completed_at anomaly")
	}
}

func TestCoverage_GetReconciliationSummary(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	order := &orders.Order{EdgeUUID: "summary-order", StationUID: "edge.1", OrderType: "retrieve", Status: "pending", Quantity: 1, PayloadDesc: "payload"}
	if err := orders.Create(db.DB, order); err != nil {
		t.Fatalf("create order: %v", err)
	}
	testdb.SeedOrderStatus(t, db, order.ID, "confirmed", "partial completion")
	if err := messaging.EnqueueOutbox(db.DB, "dispatch", []byte(`{}`), "order.update", "edge.1"); err != nil {
		t.Fatalf("enqueue outbox: %v", err)
	}

	summary, err := reconciliation.GetSummary(db.DB)
	if err != nil {
		t.Fatalf("get summary: %v", err)
	}
	if summary.CompletionAnomalies != 1 {
		t.Fatalf("expected 1 completion anomaly, got %d", summary.CompletionAnomalies)
	}
	if summary.OutboxPending != 1 {
		t.Fatalf("expected 1 pending outbox message, got %d", summary.OutboxPending)
	}
	if summary.DeadLetters != 0 {
		t.Fatalf("expected 0 dead letters, got %d", summary.DeadLetters)
	}
	if summary.OldestOutboxAt == nil {
		t.Fatalf("expected oldest outbox timestamp")
	}
	if summary.Status != "critical" {
		t.Fatalf("expected critical status, got %q", summary.Status)
	}
}

// TestListAnomalies_MaterialWaitGetsTheLongerBound runs the stuck-order query
// through the driver against real Postgres, each order against the bound its
// cause picks: a material-wait cause gets materialWaitAge whatever the status,
// and every other resting order stuckOrderAge. Running it is the point: the
// driver sends the CASE's bounds untyped, so without the ::int casts Postgres
// infers `text` and the query fails at run time ("operator does not exist:
// text * interval"), while it builds, vets and passes a typed psql PREPARE.
//
// Scar: the missing cast once shipped a live 500 on the health endpoint.
func TestListAnomalies_MaterialWaitGetsTheLongerBound(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	node := &nodes.Node{Name: "STUCK-LINE", Enabled: true}
	if err := nodes.Create(db.DB, node); err != nil {
		t.Fatalf("create node: %v", err)
	}

	mk := func(uuid, status, cause string, ageSeconds int) int64 {
		o := &orders.Order{EdgeUUID: uuid, StationUID: "edge.1", OrderType: "retrieve_empty",
			Status: "pending", Quantity: 1, DeliveryNode: node.Name}
		if err := orders.Create(db.DB, o); err != nil {
			t.Fatalf("create %s: %v", uuid, err)
		}
		// Age is since the last transition (order_history), so the fixture
		// backdates the history rows, the birth row orders.Create writes
		// included, as well as created_at. A `dispatched` row names the fleet's
		// job in the same write (orders_dispatched_names_its_job).
		job := ""
		if status == "dispatched" {
			job = "sg-" + uuid
		}
		if _, err := db.DB.Exec(`UPDATE orders
			SET status=$1,
			    queue_cause=$4,
			    vendor_order_id=$5,
			    updated_at = NOW() - ($2 * INTERVAL '1 second'),
			    created_at = NOW() - ($2 * INTERVAL '1 second')
			WHERE id=$3`, status, ageSeconds, o.ID, cause, job); err != nil {
			t.Fatalf("backdate %s: %v", uuid, err)
		}
		if _, err := db.DB.Exec(
			`UPDATE order_history SET created_at = NOW() - ($1 * INTERVAL '1 second') WHERE order_id=$2`,
			ageSeconds, o.ID); err != nil {
			t.Fatalf("backdate %s birth row: %v", uuid, err)
		}
		return o.ID
	}

	// THE BOUND KEYS ON THE CAUSE, NOT THE RUNG. An empty pool is a shortage and
	// may last a shift; everything else is answered in half an hour.
	youngMaterial := mk("m-young", "queued", "finder-pool-empty", 3600) // 1h — under the 2h bound
	oldMaterial := mk("m-old", "queued", "finder-pool-empty", 10800)    // 3h — over it
	staleDispatched := mk("d-old", "dispatched", "", 3600)              // 1h — 30m bound applies
	// The two the rung-keyed version got wrong, one in each direction.
	restingClaimFailed := mk("q-claim", "queued", "claim-failed", 3600)  // 1h queued — used to be silent
	pendingShortage := mk("s-mat", "pending", "finder-pool-empty", 3600) // 1h pending — a rung, not the cause (it was `sourcing`, which used to alarm)

	anomalies, err := reconciliation.ListAnomalies(db.DB)
	if err != nil {
		// The cast regression lands exactly here.
		t.Fatalf("ListAnomalies through the driver: %v", err)
	}
	flagged := map[int64]bool{}
	for _, a := range anomalies {
		if a.Issue == "active_order_stuck" && a.OrderID != nil {
			flagged[*a.OrderID] = true
		}
	}

	if flagged[youngMaterial] {
		t.Error("an order waiting 1h on an empty pool was flagged; a shortage is what the longer " +
			"bound is FOR, and a board that fires on ordinary material churn gets ignored")
	}
	if !flagged[oldMaterial] {
		t.Error("an order wedged 3h on an empty pool raised nothing — no sweep covers a waiting " +
			"order, so this anomaly is the only thing that reports it")
	}
	if !flagged[staleDispatched] {
		t.Error("a dispatched order stale for 1h was not flagged; the longer bound must apply to " +
			"material waits ONLY, not widen to every row")
	}

	// ── THE TWO THE RUNG-KEYED BOUND GOT WRONG ───────────────────────────
	if !flagged[restingClaimFailed] {
		t.Error("a QUEUED order resting an hour under claim-failed was not flagged. Keyed on the " +
			"rung it got two hours of silence, and claim-failed has no releaser that arrives on " +
			"its own — the record names a resting claim-failed as the anomaly, not the wait.")
	}
	if flagged[pendingShortage] {
		t.Error("a PENDING order waiting an hour on an empty pool was flagged. Keyed on the rung " +
			"it would get the 30-minute alarm (as `sourcing` once did); the bound keys on the cause.")
	}
}

// TestCompletionAnomalies_ACompoundParentIsNotAMissingBin pins
// completed_order_missing_bin's exemption: a compound parent carries no bin by
// construction (a dig's parent has no cargo; a buried retrieve's fetch is a
// leg), so a parent with legs is not reported; a childless one still is.
//
// Scar: on the lane-stress rig the strip read "Core degraded" for a whole run
// on twelve such rows, ten service digs and two buried retrieves whose legs had
// all delivered; the predicate had no true positive.
//
// MUTATION: drop the child-rows clause; the parent is reported again (2, not 1).
func TestCompletionAnomalies_ACompoundParentIsNotAMissingBin(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	node := &nodes.Node{Name: "CP-DEST", Enabled: true}
	if err := db.CreateNode(node); err != nil {
		t.Fatalf("create node: %v", err)
	}

	// A COMPOUND PARENT: no bin of its own, one leg that carries the bin.
	parent := &orders.Order{EdgeUUID: "cp-parent", StationUID: "edge.1", OrderType: "move",
		Status: "pending", Quantity: 1, DeliveryNode: node.Name}
	if err := orders.Create(db.DB, parent); err != nil {
		t.Fatalf("create the compound parent: %v", err)
	}
	bin := testdb.CreateBinAtNode(t, db, "PART-A", node.ID, "CP-BIN")
	leg := testdb.Holding(&orders.Order{EdgeUUID: "cp-leg", StationUID: "edge.1", OrderType: "move",
		Status: "pending", Quantity: 1, DeliveryNode: node.Name,
		ParentOrderID: &parent.ID}, bin.ID)
	if err := orders.Create(db.DB, leg); err != nil {
		t.Fatalf("create the leg: %v", err)
	}
	if err := orders.Complete(db.DB, parent.ID); err != nil {
		t.Fatalf("complete the parent: %v", err)
	}

	anomalies, err := reconciliation.ListOrderCompletionAnomalies(db.DB)
	if err != nil {
		t.Fatalf("list anomalies: %v", err)
	}
	for _, a := range anomalies {
		if a.OrderID == parent.ID {
			t.Fatalf("compound parent %d was reported as %q. It carries no bin because its LEGS do — "+
				"the condition is permanent for this shape, so every dig the plant runs would add one "+
				"more anomaly that can never be cleared", parent.ID, a.Issue)
		}
	}

	// ── THE TRUE POSITIVE IS UNTOUCHED ───────────────────────────────────────
	childless := &orders.Order{EdgeUUID: "cp-childless", StationUID: "edge.1", OrderType: "retrieve",
		Status: "pending", Quantity: 1, DeliveryNode: node.Name}
	if err := orders.Create(db.DB, childless); err != nil {
		t.Fatalf("create the childless order: %v", err)
	}
	if err := orders.Complete(db.DB, childless.ID); err != nil {
		t.Fatalf("complete the childless order: %v", err)
	}

	anomalies, err = reconciliation.ListOrderCompletionAnomalies(db.DB)
	if err != nil {
		t.Fatalf("re-list anomalies: %v", err)
	}
	var found bool
	for _, a := range anomalies {
		if a.OrderID == childless.ID && a.Issue == "completed_order_missing_bin" {
			found = true
		}
	}
	if !found {
		t.Errorf("order %d completed with no bin and no legs and was NOT reported. That is the defect "+
			"this anomaly exists for — an order that reached FINISHED with its bin still at source",
			childless.ID)
	}
}

// TestListAnomalies_ARetryingOrderCannotRefreshItsOwnStalenessTimer pins the
// progress signal: orders.updated_at means touched, not progressed, and an
// order the retry loop refuses and re-parks every tick keeps moving it. The
// fixture is that order, resting in `queued` under a lane hold's code: a fresh
// updated_at over a last transition an hour old. Under an updated_at clock it
// raises nothing, and the board reads "no stuck orders".
//
// Scar: on a sim wedge order 143 sat behind a leaked lane hold for over two
// hours of sim time; its last real transition was 19:00:55 while its
// updated_at read 19:16:55 and kept climbing, against a bound it never reached.
func TestListAnomalies_ARetryingOrderCannotRefreshItsOwnStalenessTimer(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	node := &nodes.Node{Name: "RETRY-LINE", Enabled: true}
	if err := nodes.Create(db.DB, node); err != nil {
		t.Fatalf("create node: %v", err)
	}

	o := &orders.Order{EdgeUUID: "retry-wedged", StationUID: "edge.1", OrderType: "retrieve_empty",
		Status: "pending", Quantity: 1, DeliveryNode: node.Name}
	if err := orders.Create(db.DB, o); err != nil {
		t.Fatalf("create order: %v", err)
	}
	// Born an hour and a bit ago. The INSERT writes a birth history row
	// (orders.Create), and leaving it at NOW would make the plant's newest
	// transition this order's own creation — which is not the order under test.
	if _, err := db.DB.Exec(
		`UPDATE order_history SET created_at = NOW() - INTERVAL '65 minutes' WHERE order_id=$1`,
		o.ID); err != nil {
		t.Fatalf("backdate the birth row: %v", err)
	}
	// Parked in `queued` an hour ago — that is the last thing that HAPPENED.
	if _, err := db.DB.Exec(
		`INSERT INTO order_history (order_id, status, detail, code, created_at)
		 VALUES ($1, 'queued', 'Storage is being rearranged', 'storage_rearranging', NOW() - INTERVAL '1 hour')`, o.ID); err != nil {
		t.Fatalf("seed the last real transition: %v", err)
	}
	// ...and touched one second ago by the retry loop, over and over since.
	if _, err := db.DB.Exec(
		`UPDATE orders SET status='queued',
		        created_at = NOW() - INTERVAL '1 hour',
		        updated_at = NOW() - INTERVAL '1 second'
		 WHERE id=$1`, o.ID); err != nil {
		t.Fatalf("touch without progressing: %v", err)
	}

	anomalies, err := reconciliation.ListAnomalies(db.DB)
	if err != nil {
		t.Fatalf("ListAnomalies: %v", err)
	}
	for _, a := range anomalies {
		if a.Issue == "active_order_stuck" && a.OrderID != nil && *a.OrderID == o.ID {
			if a.ObservedAt == nil || time.Since(*a.ObservedAt) < 30*time.Minute {
				t.Fatalf("order %d was flagged, but ObservedAt is %v — the row must report the LAST "+
					"TRANSITION, not the last touch, or the operator reads a fresh timestamp beside a "+
					"stuck-order alarm and disbelieves the alarm.", o.ID, a.ObservedAt)
			}
			return // flagged, and dated honestly
		}
	}
	t.Fatalf("order %d has not changed status in an hour and was NOT flagged. Its updated_at is one "+
		"second old because the retry loop keeps touching it — which is precisely the order that "+
		"needs reporting, and precisely the one an updated_at clock cannot see.", o.ID)
}

// TestListAnomalies_AnOrderThatJustTransitionedIsNotStuck makes the LATERAL
// load-bearing: an old order that has just moved (born two hours past the
// bound, last transition a second ago) raises nothing. Every other fixture
// here backdates both clocks, so with the LATERAL deleted and o.created_at
// compared directly they all stay green. The mutation is not contrived: inside
// the lateral, created_at and order_id are unqualified and resolve to
// order_history; "tidying" them to `o.` turns the aggregate into a correlated
// constant, and every long-lived order reads as stuck from its creation.
func TestListAnomalies_AnOrderThatJustTransitionedIsNotStuck(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	node := &nodes.Node{Name: "MOVING-LINE", Enabled: true}
	if err := nodes.Create(db.DB, node); err != nil {
		t.Fatalf("create node: %v", err)
	}

	o := &orders.Order{EdgeUUID: "moving-along", StationUID: "edge.1", OrderType: "retrieve_empty",
		Status: "pending", Quantity: 1, DeliveryNode: node.Name}
	if err := orders.Create(db.DB, o); err != nil {
		t.Fatalf("create order: %v", err)
	}
	// Born two hours ago — well past both bounds on the fallback clock.
	if _, err := db.DB.Exec(
		`UPDATE orders SET status='in_transit', created_at = NOW() - INTERVAL '2 hours'
		 WHERE id=$1`, o.ID); err != nil {
		t.Fatalf("age the order: %v", err)
	}
	// ...and progressing normally the whole time, most recently a second ago.
	for _, h := range []struct {
		status string
		ago    string
	}{
		{"sourcing", "119 minutes"},
		{"dispatched", "90 minutes"},
		{"in_transit", "1 second"},
	} {
		if _, err := db.DB.Exec(
			`INSERT INTO order_history (order_id, status, detail, created_at)
			 VALUES ($1, $2, 'progressing', NOW() - $3::interval)`, o.ID, h.status, h.ago); err != nil {
			t.Fatalf("seed transition %s: %v", h.status, err)
		}
	}

	anomalies, err := reconciliation.ListAnomalies(db.DB)
	if err != nil {
		t.Fatalf("ListAnomalies: %v", err)
	}
	for _, a := range anomalies {
		if a.Issue == "active_order_stuck" && a.OrderID != nil && *a.OrderID == o.ID {
			t.Fatalf("order %d changed status ONE SECOND ago and was flagged as stuck (observed_at "+
				"%v). Only its created_at is old. Reporting a moving order teaches operators to "+
				"ignore the board, and it means the detector is reading the order's birth rather "+
				"than the order_history row the LATERAL exists to find.", o.ID, a.ObservedAt)
		}
	}
}
