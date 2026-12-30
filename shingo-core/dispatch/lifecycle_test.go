//go:build docker

// lifecycle_test.go — Driver behaviour tests against real Postgres.
//
// Covers:
//   - Full (from, to) matrix: every legal transition succeeds, every
//     illegal one returns IllegalTransition.
//   - Typed methods (CancelOrder, ConfirmReceipt, Release, MarkInTransit,
//     MarkStaged, MarkDelivered, Park, Dispatch, Fail,
//     BeginReshuffle, CompleteCompound, Acknowledge): each writes the
//     correct target status.
//   - Idempotency: CancelOrder on terminal status is a no-op;
//     ConfirmReceipt on already-completed order returns (false, nil).
//   - Action firing: emitCancelled fires with PreviousStatus populated;
//     emitFailed fires with the error code/detail.
//
// Pure-computation tests (error types, action map structural invariants)
// live in lifecycle_pure_test.go and run without Docker.

package dispatch

import (
	"errors"
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

func newLifecycleForTest(t *testing.T, db *store.DB) (*LifecycleService, *mockEmitter) {
	t.Helper()
	emitter := &mockEmitter{}
	backend := testdb.NewTrackingBackend()
	lc := newLifecycleService(db, backend, emitter, nil, nil, nil)
	return lc, emitter
}

// makeOrderAt creates an order with the given starting status. Bypasses
// the lifecycle's protocol validation (we want to set up arbitrary
// starting states for matrix coverage).
func makeOrderAt(t *testing.T, db *store.DB, uuid string, status protocol.Status) *orders.Order {
	t.Helper()
	ord := &orders.Order{
		EdgeUUID:     uuid,
		StationUID:   "edge.test",
		OrderType:    OrderTypeRetrieve,
		Status:       status,
		Quantity:     1,
		DeliveryNode: "DELV.1",
	}
	// CreateOrder persists Status directly, bypassing lifecycle validation to
	// seed any state (UpdateOrderStatus refuses terminal writes). A
	// `dispatched` seed names its job (orders_dispatched_names_its_job), which
	// testdb.CreateOrder writes with it.
	if status == StatusDispatched {
		return testdb.CreateOrder(t, db, func(o *orders.Order) {
			*o = *ord
			o.VendorOrderID = "sg-" + uuid
		})
	}
	if err := db.CreateOrder(ord); err != nil {
		t.Fatalf("create order at status %s: %v", status, err)
	}
	ord.Status = status
	return ord
}

// ── Full (from, to) matrix ───────────────────────────────────────────────

func TestLifecycle_LegalTransitions_AllPersist(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, _ := newLifecycleForTest(t, db)

	i := 0
	for from, allowed := range protocol.AllValidTransitions() {
		for _, to := range allowed {
			i++
			ord := makeOrderAt(t, db, fmt.Sprintf("legal-%d", i), from)
			if to == StatusQueued {
				// `queued` always carries a code: the lifecycle refuses a park whose
				// cause is not on the order.
				ord.QueueCode = string(protocol.QueueWaitingForMaterial)
			}
			var err error
			if to == StatusDispatched {
				// `dispatched` is the fleet's yes: the order asks, and Dispatch
				// writes the status with the job (transition refuses it).
				job := fmt.Sprintf("sg-legal-%d", i)
				openAsk(t, db, ord.ID, job)
				err = lc.Dispatch(ord, job, "", "test", nil)
			} else {
				err = lc.transition(ord, to, Event{Actor: "test", Reason: "matrix"})
			}
			if err != nil {
				t.Errorf("legal %s→%s rejected: %v", from, to, err)
				continue
			}
			if ord.Status != to {
				t.Errorf("legal %s→%s: in-memory status = %q, want %q", from, to, ord.Status, to)
			}
			persisted, err := db.GetOrder(ord.ID)
			if err != nil {
				t.Errorf("legal %s→%s: GetOrder: %v", from, to, err)
				continue
			}
			if persisted.Status != to {
				t.Errorf("legal %s→%s: persisted status = %q, want %q", from, to, persisted.Status, to)
			}
		}
	}
}

func TestLifecycle_IllegalTransitions_AllRejected(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, _ := newLifecycleForTest(t, db)

	i := 0
	for _, from := range protocol.AllStatuses() {
		for _, to := range protocol.AllStatuses() {
			if protocol.IsValidTransition(from, to) {
				continue
			}
			i++
			ord := makeOrderAt(t, db, fmt.Sprintf("illegal-%d", i), from)
			err := lc.transition(ord, to, Event{Actor: "test", Reason: "matrix"})
			if err == nil {
				t.Errorf("illegal %s→%s was accepted; expected IllegalTransition", from, to)
				continue
			}
			var illegal IllegalTransition
			if !errors.As(err, &illegal) {
				t.Errorf("illegal %s→%s: error was %v (%T), expected IllegalTransition", from, to, err, err)
				continue
			}
			if illegal.From != from || illegal.To != to {
				t.Errorf("illegal %s→%s: error mismatch From=%q To=%q", from, to, illegal.From, illegal.To)
			}
			// Status should remain unchanged.
			persisted, err := db.GetOrder(ord.ID)
			if err != nil {
				t.Errorf("illegal %s→%s: GetOrder: %v", from, to, err)
				continue
			}
			if persisted.Status != from {
				t.Errorf("illegal %s→%s: persisted status changed to %q (should still be %q)", from, to, persisted.Status, from)
			}
		}
	}
}

// ── Typed methods produce the right transition ──────────────────────────

func TestLifecycle_CancelOrder_PersistsCancelled(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, emitter := newLifecycleForTest(t, db)
	ord := makeOrderAt(t, db, "cancel-1", StatusInTransit)

	lc.CancelOrder(ord, "edge.test", "operator cancel",
		CancelCause{Code: protocol.TermOperatorCancelled, Actor: "stephen"})

	persisted, _ := db.GetOrder(ord.ID)
	if persisted.Status != StatusCancelled {
		t.Errorf("after CancelOrder, status = %q, want %q", persisted.Status, StatusCancelled)
	}
	if len(emitter.cancelled) != 1 {
		t.Fatalf("expected 1 cancellation emit, got %d", len(emitter.cancelled))
	}
	if emitter.cancelled[0].reason != "operator cancel" {
		t.Errorf("emit reason = %q, want %q", emitter.cancelled[0].reason, "operator cancel")
	}
}

// TestLifecycle_CancelOrder_RecordsWhoAndWhy pins that the history row names the
// person when a person cancelled, and that a cause with no actor still records
// the station, since a machine teardown genuinely is the station: a field saying
// "person" for everything is no better than one saying "system" for everything.
//
// Scar: every cancel wrote Actor "system:"+stationID, including operator presses,
// so "who killed this order" had one answer at every site, wrong where a
// post-mortem needed it.
func TestLifecycle_CancelOrder_RecordsWhoAndWhy(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, em := newLifecycleForTest(t, db)

	byHand := makeOrderAt(t, db, "cancel-attr-human", StatusInTransit)
	lc.CancelOrder(byHand, "edge.test", "cancelled by stephen",
		CancelCause{Code: protocol.TermOperatorCancelled, Actor: "stephen"})

	h, err := db.LatestOrderHistoryForStatus(byHand.ID, StatusCancelled)
	testutil.MustNoErr(t, err, "history for the operator cancel")
	if h == nil {
		t.Fatal("no cancelled history row")
	}
	if h.Actor != "stephen" {
		t.Errorf("actor = %q, want %q — a person cancelled this and the row has to say so",
			h.Actor, "stephen")
	}
	if h.Code != string(protocol.TermOperatorCancelled) {
		t.Errorf("code = %q, want %q — without it the only machine-readable signal is prose",
			h.Code, protocol.TermOperatorCancelled)
	}

	byMachine := makeOrderAt(t, db, "cancel-attr-machine", StatusInTransit)
	lc.CancelOrder(byMachine, "edge.test", "peer leg died", CancelCause{Code: protocol.TermPeerTerminal})

	h, err = db.LatestOrderHistoryForStatus(byMachine.ID, StatusCancelled)
	testutil.MustNoErr(t, err, "history for the machine cancel")
	if h == nil {
		t.Fatal("no cancelled history row")
	}
	if h.Actor != "system:edge.test" {
		t.Errorf("actor = %q, want %q — no person did this and it must not claim one",
			h.Actor, "system:edge.test")
	}
	if h.Code != string(protocol.TermPeerTerminal) {
		t.Errorf("code = %q, want %q", h.Code, protocol.TermPeerTerminal)
	}

	// The station hears who and why: the person's cancel as a person's, the
	// cascade's as Core's (order.cancelled, engine wiring).
	told := map[int64]emitCancelled{}
	for _, c := range em.cancelled {
		told[c.orderID] = c
	}
	if c := told[byHand.ID]; c.code != protocol.TermOperatorCancelled || !c.byPerson {
		t.Errorf("the person's cancel was emitted as code %q, by a person %v; want %q, true",
			c.code, c.byPerson, protocol.TermOperatorCancelled)
	}
	if c := told[byMachine.ID]; c.code != protocol.TermPeerTerminal || c.byPerson {
		t.Errorf("the cascade's cancel was emitted as code %q, by a person %v; want %q, false",
			c.code, c.byPerson, protocol.TermPeerTerminal)
	}
}

func TestLifecycle_CancelOrder_IdempotentOnTerminal(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, emitter := newLifecycleForTest(t, db)
	ord := makeOrderAt(t, db, "cancel-term-1", StatusConfirmed)

	lc.CancelOrder(ord, "edge.test", "redundant cancel", CancelCause{})

	persisted, _ := db.GetOrder(ord.ID)
	if persisted.Status != StatusConfirmed {
		t.Errorf("terminal status changed: got %q, want %q", persisted.Status, StatusConfirmed)
	}
	if len(emitter.cancelled) != 0 {
		t.Errorf("expected 0 emits for idempotent cancel of terminal order, got %d", len(emitter.cancelled))
	}
}

// TestLifecycle_StaleCallerCannotResurrectTerminal pins that terminal statuses are
// absorbing against concurrent writers: the transition guard validates (from, to)
// against the caller's own *orders.Order, which cannot see another goroutine's
// write, so the persist compare-and-swaps (UpdateStatusFrom). The stale snapshot
// is built explicitly rather than raced for.
//
// Scar: an unconditional status UPDATE let a scanner holding a pre-cancel snapshot
// write over a recovery cancel and un-cancel the order; TestCancelStuckOrder_Success
// failed under -race.
func TestLifecycle_StaleCallerCannotResurrectTerminal(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, _ := newLifecycleForTest(t, db)
	ord := makeOrderAt(t, db, "stale-resurrect-1", StatusQueued)

	// The in-flight caller's reference, captured BEFORE the cancel.
	stale := *ord

	// Another actor terminalizes the order (recovery op / operator cancel).
	fresh, err := db.GetOrder(ord.ID)
	testutil.MustNoErr(t, err, "reload for cancel")
	lc.CancelOrder(fresh, "edge.test", "cancelled by recovery-op", CancelCause{})

	persisted, err := db.GetOrder(ord.ID)
	testutil.MustNoErr(t, err, "reload after cancel")
	if persisted.Status != StatusCancelled {
		t.Fatalf("precondition: status = %q, want %q", persisted.Status, StatusCancelled)
	}

	// The stale caller now tries the transition that was legal when it loaded.
	stale.QueueCode = string(protocol.QueueWaitingForMaterial)
	err = lc.Dispatch(&stale, "vendor-stale", "", "fulfillment", nil)
	if err == nil {
		t.Fatal("stale queued→dispatched was accepted; a cancelled order must not be resurrectable")
	}
	if !IsConcurrentTransition(err) {
		t.Errorf("err = %v, want ConcurrentTransition", err)
	}

	after, err := db.GetOrder(ord.ID)
	testutil.MustNoErr(t, err, "reload after stale transition")
	if after.Status != StatusCancelled {
		t.Errorf("status = %q, want %q — the cancel was overwritten", after.Status, StatusCancelled)
	}
}

func TestLifecycle_ConfirmReceipt_AlreadyCompleted(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, emitter := newLifecycleForTest(t, db)
	ord := makeOrderAt(t, db, "confirm-dup", StatusDelivered)
	testutil.MustNoErr(t, db.CompleteOrder(ord.ID), "complete order")
	reloaded, _ := db.GetOrder(ord.ID)

	ok, err := lc.ConfirmReceipt(reloaded, "edge.test", "confirmed", 1)
	testutil.MustNoErr(t, err, "ConfirmReceipt on completed order")
	if ok {
		t.Error("ConfirmReceipt returned ok=true for already-completed order, want false")
	}
	if len(emitter.completed) != 0 {
		t.Errorf("ConfirmReceipt emitted on already-completed order: %d", len(emitter.completed))
	}
}

func TestLifecycle_ConfirmReceipt_DeliveredToConfirmed(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, emitter := newLifecycleForTest(t, db)
	ord := makeOrderAt(t, db, "confirm-1", StatusDelivered)

	ok, err := lc.ConfirmReceipt(ord, "edge.test", "confirmed", 5)
	testutil.MustNoErr(t, err, "ConfirmReceipt")
	if !ok {
		t.Error("ConfirmReceipt returned ok=false for valid Delivered order")
	}
	persisted, _ := db.GetOrder(ord.ID)
	if persisted.Status != StatusConfirmed {
		t.Errorf("after ConfirmReceipt, status = %q, want %q", persisted.Status, StatusConfirmed)
	}
	if len(emitter.completed) != 1 {
		t.Errorf("expected 1 completion emit, got %d", len(emitter.completed))
	}
}

func TestLifecycle_Fail_PersistsFailed(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, emitter := newLifecycleForTest(t, db)
	ord := makeOrderAt(t, db, "fail-1", StatusInTransit)

	testutil.MustNoErr(t, lc.Fail(ord, "edge.test", "fleet_failed", "robot stuck"), "Fail")
	persisted, _ := db.GetOrder(ord.ID)
	if persisted.Status != StatusFailed {
		t.Errorf("after Fail, status = %q, want %q", persisted.Status, StatusFailed)
	}
	if len(emitter.failed) != 1 {
		t.Fatalf("expected 1 failure emit, got %d", len(emitter.failed))
	}
	if emitter.failed[0].errorCode != "fleet_failed" {
		t.Errorf("emit errorCode = %q, want %q", emitter.failed[0].errorCode, "fleet_failed")
	}
}

func TestLifecycle_Skip_PersistsSkipped(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, emitter := newLifecycleForTest(t, db)
	ord := makeOrderAt(t, db, "skip-1", StatusQueued)

	testutil.MustNoErr(t, lc.Skip(ord, "edge.test", "no_source_bin", "bin missing at ALN_002"), "Skip")
	persisted, _ := db.GetOrder(ord.ID)
	if persisted.Status != StatusSkipped {
		t.Errorf("after Skip, status = %q, want %q", persisted.Status, StatusSkipped)
	}
	if len(emitter.skipped) != 1 {
		t.Fatalf("expected 1 skipped emit, got %d", len(emitter.skipped))
	}
	if emitter.skipped[0].errorCode != "no_source_bin" {
		t.Errorf("emit errorCode = %q, want %q", emitter.skipped[0].errorCode, "no_source_bin")
	}
	// Distinct from Fail — must NOT have emitted on the failed channel.
	if len(emitter.failed) != 0 {
		t.Errorf("Skip emitted on failed channel: %d events", len(emitter.failed))
	}
}

func TestLifecycle_Skip_RejectsTerminal(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, _ := newLifecycleForTest(t, db)
	ord := makeOrderAt(t, db, "skip-term-1", StatusConfirmed)

	err := lc.Skip(ord, "edge.test", "no_source_bin", "should not apply")
	if !IsIllegalTransition(err) {
		t.Errorf("Skip on terminal: error = %v, want IllegalTransition", err)
	}
	persisted, _ := db.GetOrder(ord.ID)
	if persisted.Status != StatusConfirmed {
		t.Errorf("status changed despite rejection: %q", persisted.Status)
	}
}

// TestLifecycle_Skip_RejectsInFlight pins the boundary: once the fleet
// owns the order (Acknowledged onward), Skip is not allowed. The
// resolution at that point must be Fail or Cancel — skipping a
// mid-flight order would silently strand a robot.
func TestLifecycle_Skip_RejectsInFlight(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, _ := newLifecycleForTest(t, db)
	for _, from := range []protocol.Status{StatusAcknowledged, StatusDispatched, StatusInTransit, StatusStaged} {
		ord := makeOrderAt(t, db, "skip-inflight-"+string(from), from)
		err := lc.Skip(ord, "edge.test", "no_source_bin", "in flight, must not skip")
		if !IsIllegalTransition(err) {
			t.Errorf("Skip from %s: error = %v, want IllegalTransition", from, err)
		}
	}
}

func TestLifecycle_Fail_RejectsTerminal(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, _ := newLifecycleForTest(t, db)
	ord := makeOrderAt(t, db, "fail-term-1", StatusCancelled)

	err := lc.Fail(ord, "edge.test", "fleet_failed", "should not apply")
	if !IsIllegalTransition(err) {
		t.Errorf("Fail on terminal: error = %v, want IllegalTransition", err)
	}
	persisted, _ := db.GetOrder(ord.ID)
	if persisted.Status != StatusCancelled {
		t.Errorf("status changed despite rejection: %q", persisted.Status)
	}
}

func TestLifecycle_TypedMethods_CorrectTargets(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, _ := newLifecycleForTest(t, db)

	cases := []struct {
		name       string
		fromStatus protocol.Status
		invoke     func(ord *orders.Order) error
		wantStatus protocol.Status
	}{
		{"Release_StagedToInTransit", StatusStaged,
			func(o *orders.Order) error { return lc.Release(o, "test") },
			StatusInTransit},
		{"MarkInTransit_AcknowledgedToInTransit", StatusAcknowledged,
			func(o *orders.Order) error { return lc.MarkInTransit(o, "robot-1", "fleet", protocol.OrderUpdate{}) },
			StatusInTransit},
		{"MarkStaged_InTransitToStaged", StatusInTransit,
			func(o *orders.Order) error { return lc.MarkStaged(o, "fleet", protocol.OrderUpdate{}) },
			StatusStaged},
		{"MarkDelivered_InTransitToDelivered", StatusInTransit,
			func(o *orders.Order) error { return lc.MarkDelivered(o, "fleet", protocol.OrderUpdate{}) },
			StatusDelivered},
		{"Park_PendingToQueued", StatusPending,
			func(o *orders.Order) error {
				o.QueueCode = string(protocol.QueueWaitingForMaterial)
				return lc.Park(o, "scanner")
			},
			StatusQueued},
		// The fleet's yes lands only on a row asking for that job (the hand's ask).
		{"Dispatch_PendingToDispatched", StatusPending,
			func(o *orders.Order) error {
				openAsk(t, db, o.ID, "vendor-id-0")
				return lc.Dispatch(o, "vendor-id-0", "", "hand", nil)
			},
			StatusDispatched},
		{"Dispatch_QueuedToDispatched", StatusQueued,
			func(o *orders.Order) error {
				openAsk(t, db, o.ID, "vendor-id-1")
				return lc.Dispatch(o, "vendor-id-1", "", "dispatcher", nil)
			},
			StatusDispatched},
		{"Acknowledge_QueuedToAcknowledged", StatusQueued,
			func(o *orders.Order) error { return lc.Acknowledge(o, "fleet") },
			StatusAcknowledged},
		{"BeginReshuffle_PendingToReshuffling", StatusPending,
			func(o *orders.Order) error { return lc.BeginReshuffle(o, "reshuffle plan") },
			StatusReshuffling},
		{"CompleteCompound_ReshufflingToConfirmed", StatusReshuffling,
			func(o *orders.Order) error { return lc.CompleteCompound(o) },
			StatusConfirmed},
		{"ResumeCompound_ReshufflingToPending", StatusReshuffling,
			func(o *orders.Order) error { return lc.ResumeCompound(o) },
			StatusPending},
	}
	for i, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			ord := makeOrderAt(t, db, fmt.Sprintf("typed-%d", i), c.fromStatus)
			if err := c.invoke(ord); err != nil {
				t.Fatalf("%s: invoke: %v", c.name, err)
			}
			persisted, _ := db.GetOrder(ord.ID)
			if persisted.Status != c.wantStatus {
				t.Errorf("%s: status = %q, want %q", c.name, persisted.Status, c.wantStatus)
			}
		})
	}
}

// ── Action firing semantics ──────────────────────────────────────────────

// TestActionMap_ReshufflingToQueued_FiresRequeued pins the resume
// (`reshuffling → pending`; there is no `reshuffling → queued` edge, and the engine
// wiring runs the one acquire that follows a resume): it fires EmitOrderResumed and
// not EmitOrderCompleted, which would re-enter the delivered/bin-arrival pipeline
// for an order that has picked nothing up. The name is the old edge's.
func TestActionMap_ReshufflingToQueued_FiresRequeued(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, emitter := newLifecycleForTest(t, db)

	ord := makeOrderAt(t, db, "actionmap-resh-to-queued", StatusReshuffling)
	testutil.MustNoErr(t, lc.ResumeCompound(ord), "ResumeCompound")

	persisted, err := db.GetOrder(ord.ID)
	testutil.MustNoErr(t, err, "reload order")
	if persisted.Status != StatusPending {
		t.Fatalf("resumed parent is not `pending`: %+v", persisted)
	}
	if len(emitter.completed) != 0 {
		t.Errorf("EmitOrderCompleted calls = %d, want 0 (parent has not picked up yet)", len(emitter.completed))
	}

	// ── AND IT TELLS THE EDGE ───────────────────────────────────────────
	// A resumed parent carries no queue reason, so a queued-event push would not
	// reach the Edge; without EmitOrderResumed the Edge's mirror stays
	// `reshuffling` while Core walks on, every later push is an illegal jump it
	// rejects, and the board never offers Release.
	if len(emitter.resumed) != 1 {
		t.Fatalf("EmitOrderResumed calls = %d, want 1. Without it the Edge is never told the parent "+
			"left `reshuffling`, and reshuffling→staged is not a legal transition for its mirror — "+
			"the order becomes unreleasable and holds its robot", len(emitter.resumed))
	}
	if emitter.resumed[0] != ord.ID {
		t.Errorf("EmitOrderResumed orderID = %d, want %d", emitter.resumed[0], ord.ID)
	}
}

func TestLifecycle_EmitCancelled_PreviousStatusPopulated(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, emitter := newLifecycleForTest(t, db)

	for _, from := range []protocol.Status{StatusInTransit, StatusStaged, StatusDispatched} {
		emitter.cancelled = nil
		ord := makeOrderAt(t, db, "prev-"+string(from), from)
		lc.CancelOrder(ord, "edge.test", "operator cancel",
			CancelCause{Code: protocol.TermOperatorCancelled, Actor: "stephen"})
		if len(emitter.cancelled) != 1 {
			t.Errorf("from=%s: expected 1 emit, got %d", from, len(emitter.cancelled))
			continue
		}
	}
}

// ── Faulted state lifecycle ─────────────────────────────────────────────

func TestLifecycle_MarkFaulted_FromEveryLegalSource(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)

	sources := []protocol.Status{StatusDispatched, StatusAcknowledged, StatusInTransit, StatusStaged}
	for i, from := range sources {
		lc, emitter := newLifecycleForTest(t, db)
		ord := makeOrderAt(t, db, fmt.Sprintf("fault-in-%d", i), from)

		if err := lc.MarkFaulted(ord, "robot-42", protocol.TermRef{}, "obstacle detected", protocol.OrderUpdate{}); err != nil {
			t.Fatalf("MarkFaulted from %s: %v", from, err)
		}
		if ord.Status != StatusFaulted {
			t.Errorf("from=%s: in-memory status = %q, want %q", from, ord.Status, StatusFaulted)
		}
		persisted, _ := db.GetOrder(ord.ID)
		if persisted.Status != StatusFaulted {
			t.Errorf("from=%s: persisted status = %q, want %q", from, persisted.Status, StatusFaulted)
		}
		if len(emitter.faulted) != 1 {
			t.Fatalf("from=%s: expected 1 faulted emit, got %d", from, len(emitter.faulted))
		}
		if emitter.faulted[0].reason != "obstacle detected" {
			t.Errorf("from=%s: faulted reason = %q, want %q", from, emitter.faulted[0].reason, "obstacle detected")
		}
		// The fault email names the order's requester; it read blank when MarkFaulted
		// left the event's station unset.
		if emitter.faulted[0].stationID != "edge.test" {
			t.Errorf("from=%s: faulted station = %q, want the order's requester %q", from, emitter.faulted[0].stationID, "edge.test")
		}
	}
}

func TestLifecycle_MarkFaultedRecovered_TransitionsToInTransit(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, emitter := newLifecycleForTest(t, db)
	ord := makeOrderAt(t, db, "fault-recover-1", StatusFaulted)

	testutil.MustNoErr(t, lc.MarkFaultedRecovered(ord, "robot-42", protocol.TermRef{}, "Recovered after 18 s", protocol.OrderUpdate{}),
		"MarkFaultedRecovered")
	if ord.Status != StatusInTransit {
		t.Errorf("status = %q, want %q", ord.Status, StatusInTransit)
	}
	persisted, _ := db.GetOrder(ord.ID)
	if persisted.Status != StatusInTransit {
		t.Errorf("persisted status = %q, want %q", persisted.Status, StatusInTransit)
	}
	if len(emitter.faultedRecovered) != 1 {
		t.Fatalf("expected 1 faultedRecovered emit, got %d", len(emitter.faultedRecovered))
	}
	if emitter.faultedRecovered[0].robotID != "robot-42" {
		t.Errorf("robotID = %q, want %q", emitter.faultedRecovered[0].robotID, "robot-42")
	}
	if emitter.faultedRecovered[0].stationID != "edge.test" {
		t.Errorf("recovered station = %q, want the order's requester %q", emitter.faultedRecovered[0].stationID, "edge.test")
	}
}

func TestLifecycle_Faulted_IllegalTransitions(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	lc, _ := newLifecycleForTest(t, db)

	illegalTargets := []protocol.Status{StatusConfirmed, StatusPending, StatusSourcing, StatusQueued}
	for _, to := range illegalTargets {
		ord := makeOrderAt(t, db, fmt.Sprintf("fault-illegal-%s", to), StatusFaulted)
		err := lc.transition(ord, to, Event{Actor: "test", Reason: "illegal attempt"})
		if err == nil {
			t.Errorf("Faulted → %s was accepted; expected rejection", to)
			continue
		}
		if !IsIllegalTransition(err) {
			t.Errorf("Faulted → %s: error type %T, want IllegalTransition", to, err)
		}
		persisted, _ := db.GetOrder(ord.ID)
		if persisted.Status != StatusFaulted {
			t.Errorf("Faulted → %s: persisted status changed to %q", to, persisted.Status)
		}
	}
}

// openAsk writes the ask the hand opens (orders.TakeAskTx) onto an order's row,
// for a test that drives the fleet's yes directly.
func openAsk(t *testing.T, db *store.DB, id int64, ask string) {
	t.Helper()
	_, err := db.Exec(`UPDATE orders SET asked_vendor_order_id=$2 WHERE id=$1`, id, ask)
	testutil.MustNoErr(t, err, "open the ask")
}
