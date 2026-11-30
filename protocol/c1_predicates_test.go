package protocol

import "testing"

// TestIsWaitingIsQueued pins the acquiring set (who is asked again: pending
// and queued) and the waiting set (whose cause describes a present wait:
// queued), with their SQL lists.
func TestIsWaitingIsQueued(t *testing.T) {
	for _, s := range AllStatuses() {
		if got, want := IsWaiting(s), s == StatusQueued; got != want {
			t.Errorf("IsWaiting(%s) = %v, want %v", s, got, want)
		}
		if got, want := IsAcquiring(s), s == StatusPending || s == StatusQueued; got != want {
			t.Errorf("IsAcquiring(%s) = %v, want %v", s, got, want)
		}
		if got, want := IsPreDispatch(s), s == StatusPending || s == StatusQueued; got != want {
			t.Errorf("IsPreDispatch(%s) = %v, want %v", s, got, want)
		}
	}
	if WaitingStatusSQLList() != "'queued'" || AcquiringStatusSQLList() != "'pending','queued'" {
		t.Errorf("SQL twins: waiting %s, acquiring %s", WaitingStatusSQLList(), AcquiringStatusSQLList())
	}
}
