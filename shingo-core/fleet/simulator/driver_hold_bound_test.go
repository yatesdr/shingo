//go:build sim

package simulator

import (
	"testing"
	"time"
)

// TestUnresolvableHoldAfter_CannotFireOnAGenuineQueue: a hold behind a bin
// another order owns is a queue that clears when that order moves its bin, so
// the bound must out-wait the longest genuine queue, bounded by transit (15-20
// simulated seconds in shingocore.dev.yaml).
func TestUnresolvableHoldAfter_CannotFireOnAGenuineQueue(t *testing.T) {
	const longestObservedGenuineHold = time.Minute
	if unresolvableHoldAfter <= longestObservedGenuineHold {
		t.Fatalf("unresolvableHoldAfter = %s, which a real queue (<= %s) could trip; "+
			"the diagnostic would then cry deadlock on ordinary waiting",
			unresolvableHoldAfter, longestObservedGenuineHold)
	}
}

// TestUnresolvableHoldAfter_IsASimulatedDuration holds the bound's value, five
// simulated minutes. That the driver reads it on its injected clock, not wall
// time, is held by TestNotAQueueKeepsTheBoundWhenAnOrderOwnsTheBlocker, which
// runs on a manual clock: a wall-time bound would fire five times sooner at 5x
// than at 1x.
func TestUnresolvableHoldAfter_IsASimulatedDuration(t *testing.T) {
	// A change of value re-derives it against transit and updates the
	// constant's doc.
	if unresolvableHoldAfter != 5*time.Minute {
		t.Fatalf("unresolvableHoldAfter = %s, want 5m — if this changed on purpose, "+
			"re-derive it against transit (15-20 sim-s) and update the comment", unresolvableHoldAfter)
	}
}
