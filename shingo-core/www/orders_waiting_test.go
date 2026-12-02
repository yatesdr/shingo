package www

import (
	"testing"

	"shingo/protocol"
	"shingocore/domain"
)

// These tests pin which orders the orders page calls waiting: orderIsWaiting,
// which both waitSinceFor (the wait clock) and countQueueCodes (the summary
// chips) ask.

func waitingOrder(status protocol.Status, cause string) *domain.Order {
	return &domain.Order{Status: status, QueueCause: cause, QueueCode: "waiting_for_slot"}
}

// TestOrderIsWaiting_IncludesStagedAndReshuffling pins that a staged or
// reshuffling order under a cause reads as waiting, beside a queued one.
// PopGateStaged and PopStationWait are `staged` and PopCompoundParent is
// `reshuffling`, all outside protocol.IsWaiting.
//
// Scar: under the protocol's waiting set alone, every order parked at a lane's
// mark rendered with no duration and was missing from the summary chips: the
// most expensive wait in the system was the one the page said least about.
func TestOrderIsWaiting_IncludesStagedAndReshuffling(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status protocol.Status
		why    string
	}{
		{protocol.StatusStaged, "a robot physically parked at a lane's mark, holding an unsealed " +
			"waybill only Core can append to. The most expensive wait in the system"},
		{protocol.StatusReshuffling, "a compound parent whose chapter has stopped with a leg still " +
			"open — a real order on a real board, and it rendered blank"},
	} {
		if !orderIsWaiting(waitingOrder(tc.status, "gate-pickup-elsewhere")) {
			t.Errorf("a %s order carrying a queue cause did not read as waiting: %s", tc.status, tc.why)
		}
	}
	if !orderIsWaiting(waitingOrder(protocol.StatusQueued, "ngrp-full")) {
		t.Error("a queued order carrying a cause stopped reading as waiting — the widening must " +
			"ADD populations, never trade one for another")
	}
}

// TestOrderIsWaiting_ExcludesADispatchedOrderCarryingAStaleCause pins that a
// cause alone does not make a wait: a moving order whose row still carries the
// cause it parked under must not get a wait clock beside a driving robot. The
// store clears the columns on a move out of a waiting status (waitEndsSQL);
// this holds for a row whose cause outlived its wait anyway.
func TestOrderIsWaiting_ExcludesADispatchedOrderCarryingAStaleCause(t *testing.T) {
	t.Parallel()
	for _, s := range []protocol.Status{
		protocol.StatusDispatched, protocol.StatusInTransit, protocol.StatusDelivered,
		protocol.StatusConfirmed,
	} {
		if orderIsWaiting(waitingOrder(s, "ngrp-full")) {
			t.Errorf("a %s order read as WAITING because it still carries the cause it parked "+
				"under earlier. The columns are not cleared when a park ends successfully, so "+
				"the status has to be part of the question", s)
		}
	}
}

// TestOrderIsWaiting_ExcludesAnOrderWithNoCause pins that a status alone does
// not make a wait: a staged order with no cause is a robot doing its job at a
// mark.
func TestOrderIsWaiting_ExcludesAnOrderWithNoCause(t *testing.T) {
	t.Parallel()
	for _, s := range []protocol.Status{
		protocol.StatusQueued,
		protocol.StatusStaged, protocol.StatusReshuffling,
	} {
		if orderIsWaiting(waitingOrder(s, "")) {
			t.Errorf("a %s order with NO queue cause read as waiting. There is nothing to show a "+
				"duration for and nothing to put in a chip", s)
		}
	}
}

// TestCountQueueCodes_SelectsOnCauseCountsByCode pins that the summary chips
// select on the cause and count by the code: the cause says a wait is live, the
// code is what queueCodeLabels renders.
func TestCountQueueCodes_SelectsOnCauseCountsByCode(t *testing.T) {
	t.Parallel()
	staged := waitingOrder(protocol.StatusStaged, "gate-append-failed")
	queued := waitingOrder(protocol.StatusQueued, "ngrp-full")
	drivingWithStaleCause := waitingOrder(protocol.StatusInTransit, "ngrp-full")
	stagedNoCause := waitingOrder(protocol.StatusStaged, "")

	got := countQueueCodes([]*domain.Order{staged, queued, drivingWithStaleCause, stagedNoCause})
	if got["waiting_for_slot"] != 2 {
		t.Errorf("waiting_for_slot chip = %d, want 2 (the staged order and the queued one). "+
			"The in_transit row carries a stale cause and must not be counted; the staged row "+
			"with no cause is not a wait", got["waiting_for_slot"])
	}
}

// TestOrderIsWaiting_IncludesAPendingLegHoldingUnderACause pins that a pending
// order under a cause reads as waiting: a dig leg parks with a cause and keeps
// `pending`, because being unsent is what the compound re-drive selects.
//
// Scar: the page showed no wait at all for a resting dig leg while
// reconciliation's anomaly board flagged the same row as stuck: one row, two
// instruments, and the one an operator reads was the silent one.
func TestOrderIsWaiting_IncludesAPendingLegHoldingUnderACause(t *testing.T) {
	t.Parallel()
	if !orderIsWaiting(waitingOrder(protocol.StatusPending, "lane-occupied")) {
		t.Error("a pending order carrying a queue cause did not read as waiting. A dig leg holds " +
			"at pending under a named cause for as long as its corridor is busy; the page showed " +
			"nothing while the anomaly board called the same row stuck.")
	}
}

// TestOrderIsWaiting_ExcludesAPendingOrderWithNoCause pins that `pending` is
// admitted on the cause, not the status word: every order is born pending, and
// a pending row with no cause must stay invisible or every new order grows a
// wait clock.
func TestOrderIsWaiting_ExcludesAPendingOrderWithNoCause(t *testing.T) {
	t.Parallel()
	if orderIsWaiting(waitingOrder(protocol.StatusPending, "")) {
		t.Error("a freshly created pending order read as waiting. Birth is not a wait, and the " +
			"cause is the only thing separating a resting leg from an order that was created a " +
			"moment ago.")
	}
}

// TestCountQueueCodes_CountsAPendingLeg pins that the summary chips count a
// resting pending leg too: they key on the same predicate.
func TestCountQueueCodes_CountsAPendingLeg(t *testing.T) {
	t.Parallel()
	counts := countQueueCodes([]*domain.Order{
		waitingOrder(protocol.StatusPending, "lane-occupied"),
		waitingOrder(protocol.StatusPending, ""), // birth, not a wait
		waitingOrder(protocol.StatusQueued, "ngrp-full"),
	})
	if counts["waiting_for_slot"] != 2 {
		t.Errorf("waiting_for_slot chip = %d, want 2 (the resting leg and the queued order; the "+
			"causeless pending row is not a wait). Full counts: %v", counts["waiting_for_slot"], counts)
	}
}

// TestQueueCodeLabels_EveryQueueCodeHasAChip walks queueCodeLabels against
// protocol.AllQueueCodes both ways: every code has a label, and no label is for
// a code that is not one. The template falls back to the bare code, so a
// missing label shows an operator "waiting_for_outside: 2".
func TestQueueCodeLabels_EveryQueueCodeHasAChip(t *testing.T) {
	t.Parallel()
	labels := queueCodeLabels()
	codes := map[string]bool{}
	for _, c := range protocol.AllQueueCodes() {
		codes[string(c)] = true
		if labels[string(c)] == "" {
			t.Errorf("queue code %q has no chip label: the orders board shows the bare code", c)
		}
	}
	for code := range labels {
		if !codes[code] {
			t.Errorf("a chip label for %q, which is not a queue code (protocol.AllQueueCodes)", code)
		}
	}
}
