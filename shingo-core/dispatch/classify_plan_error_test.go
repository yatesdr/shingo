package dispatch

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
)

// TestClassifyPlanError pins situation 3 and the totality of the classifier over
// the four planner error paths. Three (the blockers read, the bins-in-a-slot read,
// the shuffle-pool read) go through the same store against the same tables, so the
// mechanism that breaks one breaks whichever comes first, and situation 3 has no
// honest end-to-end fixture; the dispositions for 1, 2 and 4 are in
// dig_unplannable_disposition_docker_test.go. The order of the arms rots silently:
// readFailed() is true for any non-nil error but sql.ErrNoRows, so above the
// sentinels a configuration fault would park forever.
func TestClassifyPlanError(t *testing.T) {
	t.Parallel()

	// A transport-shaped error, the way the store actually returns one: wrapped,
	// several layers deep, never sql.ErrNoRows.
	transport := fmt.Errorf("find shuffle slots: %w",
		fmt.Errorf("list child nodes of group 4: %w", errors.New("read tcp 127.0.0.1:5432: connection reset by peer")))

	cases := []struct {
		name string
		err  error
		want laneClearOutcome
	}{
		{"no error", nil, laneClearStarted},

		// The two that already waited.
		{"no free shuffle slot", fmt.Errorf("%w: need 2 but 0 available", ErrNoShuffleSlot), laneClearNoShuffleSlot},
		{"nothing in the way", fmt.Errorf("%w: slot S3", ErrNothingInTheWay), laneClearNothingInTheWay},

		// SITUATION 4 — the configuration fault. Asked BEFORE readFailed, or it
		// would be swallowed as a stutter.
		{"slot in no lane", fmt.Errorf("%w: GRP-L1-S2", ErrSlotNotInLane), laneClearSlotNotInLane},
		{"slot with no name", fmt.Errorf("plan dig: %w", &NamelessSlotError{SlotID: 7}), laneClearNamelessSlot},

		// SITUATIONS 1-3 — every planner read failure, whatever its depth.
		{"situation 3: shuffle-pool read failed", transport, laneClearReadFailed},
		{"situation 1: blockers read failed",
			fmt.Errorf("blockers in front of slot 7: %w", errors.New("driver: bad connection")), laneClearReadFailed},
		{"situation 2: bins-at-slot read failed",
			fmt.Errorf("list bins at blocker slot S1: %w", errors.New("driver: bad connection")), laneClearReadFailed},

		// ABSENCE IS NOT A FAILED READ, which is the whole distinction the
		// disposition rests on. sql.ErrNoRows means "there is nothing there" — a
		// fact, not a hiccup — so it must NOT be treated as a stutter to wait out.
		{"genuine absence is not a stutter", fmt.Errorf("lookup: %w", sql.ErrNoRows), laneClearUnplannable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyPlanError(tc.err); got != tc.want {
				t.Errorf("classifyPlanError(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}
}

// TestClassifyPlanError_SentinelsBeatReadFailed pins the ordering hazard as its own
// assertion: every sentinel is a non-nil error other than sql.ErrNoRows, so
// readFailed() is true for all of them, and the classifier is correct only because
// it asks the named questions first; a `switch` reads as alternatives, not as a
// priority list.
//
// MUTATION: move the readFailed arm above the sentinels: every case here fails.
func TestClassifyPlanError_SentinelsBeatReadFailed(t *testing.T) {
	t.Parallel()

	for _, e := range []error{
		fmt.Errorf("%w: x", ErrNoShuffleSlot),
		fmt.Errorf("%w: x", ErrNothingInTheWay),
		fmt.Errorf("%w: x", ErrSlotNotInLane),
	} {
		if !readFailed(e) {
			t.Fatalf("premise changed: readFailed(%v) is now false, so the ordering hazard this test "+
				"guards no longer exists — re-read classifyPlanError before deleting anything", e)
		}
		if got := classifyPlanError(e); got == laneClearReadFailed {
			t.Errorf("%v classified as a read failure — the sentinels must be asked before "+
				"readFailed(), or a configuration fault parks forever under a cause nothing clears", e)
		}
	}
}
