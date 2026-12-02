package dispatch

import "testing"

// TestPlanningError_Transient pins which planning failures are transient contention
// (the dispatcher queues and retries them rather than failing the order):
// lane_locked, which multi-window loaders meet when three windows pulling empties
// in parallel contend on a buried lane's reshuffle lock; and blocker_claimed, a bin
// the dig must move held by a dispatched order whose robot is carrying it out of the
// lane.
func TestPlanningError_Transient(t *testing.T) {
	t.Parallel()

	transient := []string{"claim_failed", "lane_locked", "no_shuffle_slot", "blocker_claimed", "read_failed"}
	for _, code := range transient {
		if !(&planningError{Code: code}).Transient() {
			t.Errorf("code %q should be transient (queue + retry), got terminal", code)
		}
	}
	terminal := []string{"no_source_bin", "no_bin", "reshuffle_error", "invalid_node", ""}
	for _, code := range terminal {
		if (&planningError{Code: code}).Transient() {
			t.Errorf("code %q should be terminal (fail), got transient", code)
		}
	}
	if (*planningError)(nil).Transient() {
		t.Error("nil planningError must not be transient")
	}
}
