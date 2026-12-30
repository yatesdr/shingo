//go:build docker

package store_test

import (
	"database/sql"
	"errors"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// TestHandoverIDWrite_TheYesRefusesAnEndedRow: the yes write (FleetYes) names
// the fleet's job in the statement that writes `dispatched`, guarded on the
// status the hand found and the ask it opened, so an order cancelled during the
// create is not written and its row names no job; the handover cancels the job
// (TestAsk_ACancelInsideTheCreateKeepsTheJobNamed).
//
// Scar: the handover once named the job in a write of its own, with no status
// in its WHERE, after a re-read not atomic with it, so a cancel between the two
// left a cancelled row naming a live job for the terminate chase 30 s later.
func TestHandoverIDWrite_TheYesRefusesAnEndedRow(t *testing.T) {
	t.Parallel()
	testdb.ExpectAskLeftOpen(t, "an ended row keeps the ask the handover settles; this pin stops before the handover")
	db := testdb.Open(t)
	o := &orders.Order{EdgeUUID: "hiw-ended", StationUID: "edge.1", OrderType: "retrieve",
		Status: protocol.StatusPending, Quantity: 1, DeliveryNode: "LINE"}
	testutil.MustNoErr(t, db.CreateOrder(o), "create")
	if _, err := db.Exec(`UPDATE orders SET asked_vendor_order_id='sg-hiw-1' WHERE id=$1`, o.ID); err != nil {
		t.Fatalf("the hand's ask: %v", err)
	}
	won, err := db.TerminalizeOrder(o.ID, protocol.StatusCancelled, "an operator cancel during the create")
	if err != nil || !won {
		t.Fatalf("the cancel: won=%v err=%v", won, err)
	}

	// The fleet said yes.
	_, moved, err := db.FleetYes(o.ID, protocol.StatusPending, "sg-hiw-1", "", "", nil, "vendor order sg-hiw-1 created",
		store.HistoryReason{}, protocol.OrderUpdate{})
	testutil.MustNoErr(t, err, "the yes write")
	after, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "read")
	if moved || after.Status != protocol.StatusCancelled || after.VendorOrderID != "" {
		t.Fatalf("the yes on a cancelled row: moved %v, it reads %s vendor %q; want no write, cancelled, no job",
			moved, after.Status, after.VendorOrderID)
	}
	if after.AskedVendorOrderID != "sg-hiw-1" {
		t.Errorf("the cancelled row's ask = %q, want sg-hiw-1 kept for the handover to settle", after.AskedVendorOrderID)
	}
}

// TestBlockRecord_TheYesReplacesAndTheAppendMerges reads the two writers of
// orders.block_actions back. The fleet's yes (FleetYes) replaces the record
// with the blocks the create sent; the append's claim (ClaimAppend) merges its
// segment's blocks in, and records nothing when the claim refuses. An order
// sent before the record (NULL) stays NULL through an append, so it is read by
// its block names for its whole life, until a create of a new vendor order
// records every block it sends. Moved whole from store's
// deleted TestBlockRecord_TheCreateReplacesAndTheAppendMerges, which sat in
// migration_v179_block_record_test.go and ran no migration.
func TestBlockRecord_TheYesReplacesAndTheAppendMerges(t *testing.T) {
	db := testdb.Open(t)
	live := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "rec-live"; o.StepsJSON = `[{"action":"wait"}]` })
	old := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "rec-old"; o.StepsJSON = `[{"action":"wait"}]` })
	_, err := db.Exec(`UPDATE orders SET block_actions = NULL WHERE id = $1`, old.ID)
	testutil.MustNoErr(t, err, "the order sent before the record")
	read := func(id int64) map[string]string {
		t.Helper()
		o, err := db.GetOrder(id)
		return testutil.Must(t, o, err, "read the order").BlockActions
	}

	// The create's write is the fleet's yes: Core asks for the job, and the yes
	// names it and records the blocks it sent.
	yes := func(id int64, job string, actions map[string]string, what string) {
		t.Helper()
		testdb.SeedAsk(t, db, id, protocol.StatusQueued, job)
		_, moved, err := db.FleetYes(id, protocol.StatusQueued, job, "", "", actions, "vendor order "+job+" created",
			store.HistoryReason{}, protocol.OrderUpdate{})
		if err != nil || !moved {
			t.Fatalf("%s: moved=%v err=%v", what, moved, err)
		}
	}
	yes(live.ID, "V-live", map[string]string{"V-live-b1": "pickup", "V-live-b2": "wait"}, "the create's write")
	if got := read(live.ID); len(got) != 2 || got["V-live-b1"] != "pickup" || got["V-live-b2"] != "wait" {
		t.Fatalf("after the create the record is %v, want the two blocks it sent", got)
	}
	owed, err := db.ClaimAppend(live.ID, 1, `[{"action":"wait"}]`, map[string]string{"V-live-b3": "dropoff"})
	testutil.MustNoErr(t, err, "a refused claim")
	if owed || len(read(live.ID)) != 2 {
		t.Errorf("a claim at the wrong wait index answered %v and left %v, want refused and the record unchanged", owed, read(live.ID))
	}
	owed, err = db.ClaimAppend(live.ID, 0, `[{"action":"wait"}]`, map[string]string{"V-live-b3": "dropoff", "V-live-b4": ""})
	testutil.MustNoErr(t, err, "the claim")
	if got := read(live.ID); !owed || len(got) != 4 || got["V-live-b3"] != "dropoff" || got["V-live-b4"] != "" || got["V-live-b1"] != "pickup" {
		t.Errorf("after the append (owed %v) the record is %v, want the create's two and the segment's two", owed, got)
	}

	owed, err = db.ClaimAppend(old.ID, 0, `[{"action":"wait"}]`, map[string]string{"V-old-b3": "dropoff"})
	testutil.MustNoErr(t, err, "the old order's claim")
	var raw sql.NullString
	testutil.MustNoErr(t, db.QueryRow(`SELECT block_actions::text FROM orders WHERE id=$1`, old.ID).Scan(&raw), "read the column")
	if !owed || raw.Valid {
		t.Errorf("the old order's claim answered %v and left block_actions %q, want claimed and NULL", owed, raw.String)
	}

	// An order born before the record and sent after it (it queued across the
	// deploy) is recorded by its create: every block of the new vendor order is
	// sent now, so the create's write replaces the NULL.
	yes(old.ID, "V-old2", map[string]string{"V-old2-b1": "pickup"}, "the create of an order born before the record")
	if got := read(old.ID); len(got) != 1 || got["V-old2-b1"] != "pickup" {
		t.Errorf("an order sent after the record reads %v, want the one block its create sent", got)
	}
}

// TestPlanWrite_AStalePlanOrAnEndedOrdersPlanIsRefused: a live order's plan is
// written only through the door (ChangePlan), compare-and-set on the wait and
// the plan the writer read and on the order being live. A plan cut from a read
// older than the stored one is refused and the newer plan stands, so the append
// cut from it is owed; a cancelled order's plan is refused. The destination's
// own writer (UpdateOrderDeliveryNode) still names only the id and writes a
// cancelled order's destination.
//
// MUTATION: drop the terminal guard from ChangePlanTx's WHERE and this fails.
func TestPlanWrite_AStalePlanOrAnEndedOrdersPlanIsRefused(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	// The plans are opaque to the store: three that differ.
	const read = `[{"action":"pickup","node":"PW-A"},{"action":"wait","node":"PW-A"},{"action":"dropoff","node":"PW-B"}]`
	const newer = `[{"action":"pickup","node":"PW-A"},{"action":"wait","node":"PW-A"},{"action":"dropoff","node":"PW-C"}]`
	const stale = `[{"action":"pickup","node":"PW-A"},{"action":"wait","node":"PW-A","wait_kind":"settle"},{"action":"dropoff","node":"PW-B"}]`
	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.OrderType, o.Status, o.StepsJSON, o.DeliveryNode = "pw-1", "complex", protocol.StatusStaged, read, "PW-B"
	})
	plan := func() (string, string) {
		t.Helper()
		got, err := db.GetOrder(o.ID)
		testutil.MustNoErr(t, err, "read the order")
		return got.StepsJSON, got.DeliveryNode
	}

	testutil.MustNoErr(t, db.ChangePlan(orders.PlanChange{ID: o.ID, StepsWas: read, StepsNow: newer}), "the newer plan")
	if err := db.ChangePlan(orders.PlanChange{ID: o.ID, StepsWas: read, StepsNow: stale}); !errors.Is(err, orders.ErrPlanChangeRefused) {
		t.Errorf("a write cut from the plan read before the newer one: %v; want %v", err, orders.ErrPlanChangeRefused)
	}
	if got, _ := plan(); got != newer {
		t.Fatalf("after a newer plan and a write cut from the older read, the plan is %s; want the newer", got)
	}
	if owed, err := db.ClaimAppend(o.ID, 0, newer, nil); err != nil || !owed {
		t.Errorf("an append cut from the newer plan: owed %v (%v); want owed", owed, err)
	}

	won, err := db.TerminalizeOrder(o.ID, protocol.StatusCancelled, "cancelled by an operator")
	if err != nil || !won {
		t.Fatalf("the cancel: won=%v err=%v", won, err)
	}
	const tail = `[{"action":"pickup","node":"PW-A"},{"action":"wait","node":"PW-A"},{"action":"dropoff","node":"PW-D"}]`
	dn := "PW-D"
	if err := db.ChangePlan(orders.PlanChange{ID: o.ID, StepsWas: newer, StepsNow: tail, DeliveryNode: &dn}); !errors.Is(err, orders.ErrPlanChangeRefused) {
		t.Errorf("a plan write on the cancelled order: %v; want %v", err, orders.ErrPlanChangeRefused)
	}
	if got, dn := plan(); got != newer || dn != "PW-B" {
		t.Errorf("a refused plan write on a cancelled order left plan %s to %s; want %s to PW-B", got, dn, newer)
	}
	testutil.MustNoErr(t, db.UpdateOrderDeliveryNode(o.ID, "PW-E"), "a destination write on the cancelled order")
	if _, dn := plan(); dn != "PW-E" {
		t.Errorf("UpdateOrderDeliveryNode on a cancelled order left %s; want it written", dn)
	}
	if owed, err := db.ClaimAppend(o.ID, 0, newer, nil); err != nil || owed {
		t.Errorf("ClaimAppend on the cancelled order: owed %v (%v); want refused", owed, err)
	}
}
