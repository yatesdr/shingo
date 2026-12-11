//go:build docker

package dispatch

import (
	"errors"
	"strings"
	"testing"
)

// The resolver's mouth consultation as a filter on the parking pool. The pool
// drops lanes a foreign dig holds in SQL (ListChildNodesUnlocked reads
// `mode = 'dig'`), which is half of admitMouth's rule: a dig excludes everyone
// and is excluded by everyone, so a lane carrying an ordinary inbound hold is
// no parking for a dig either. Offered, it would be refused at admission and
// the resolver would walk to the next candidate, a shallower slot of the same
// lane, leaving an unreachable hole.

// TestMouthConsultation_CannotSeeIsNotFull: a mouth read that fails ("unseen")
// and a full group are different errors with different dispositions, and
// neither collapses into the other. No seam fails only the mouth read, so the
// runtime reachability of the unseen bucket rests on reading the code; closing
// the database fails ListChildNodesUnlocked before the walk and asserts nothing
// about the consultation.
func TestMouthConsultation_CannotSeeIsNotFull(t *testing.T) {
	t.Parallel()
	unseen := &MouthUnreadableError{Lanes: []string{"LS_C4", "LS_C5"}, Short: 2}

	// Not a full group: every caller that reports congestion tests
	// ErrNoShuffleSlot, and collapsing into it would send an operator to make
	// room that is already there behind a failed read.
	if errors.Is(unseen, ErrNoShuffleSlot) {
		t.Fatal("an unreadable mouth unwraps to ErrNoShuffleSlot — 'I could not count the pool' and " +
			"'the pool is full' are different findings with different fixes")
	}
	if !errors.Is(unseen, ErrMouthUnreadable) {
		t.Fatal("the typed error does not unwrap to its own sentinel, so no caller can branch on it")
	}
	// It names what it could not see: a shortfall that cannot say which lanes
	// went uncounted is a wait with nothing to look at.
	if !strings.Contains(unseen.Error(), "LS_C4") || !strings.Contains(unseen.Error(), "LS_C5") {
		t.Errorf("the message does not name the unread lanes: %q", unseen.Error())
	}
	if !strings.Contains(unseen.Error(), "NOT a full group") {
		t.Errorf("the message does not say what it is not: %q", unseen.Error())
	}

	// And the mouth-held sibling is not a full group either, with a different
	// releaser: that order finishes with the lane.
	held := &LaneMouthHeldParkingError{Lane: "LS_C4", Short: 1}
	if errors.Is(held, ErrNoShuffleSlot) {
		t.Fatal("a mouth-held lane unwraps to ErrNoShuffleSlot, losing the lane it named")
	}
	if !errors.Is(held, ErrLaneMouthHeld) {
		t.Fatal("the typed error does not unwrap to its own sentinel")
	}
	if errors.Is(held, ErrMouthUnreadable) || errors.Is(unseen, ErrLaneMouthHeld) {
		t.Fatal("the two mouth refusals unwrap to each other — 'somebody owns it' and 'nobody could " +
			"read it' are the distinction this whole item is about")
	}
}

// TestMouthConsultation_BothRefusalsAreTransient: neither mouth refusal is
// classified as a fault; both are congestion that waits and retries, and a
// database read never becomes a statement about the plant's geometry, the one
// thing here that kills an order.
func TestMouthConsultation_BothRefusalsAreTransient(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want laneClearOutcome
	}{
		{"mouth held", &LaneMouthHeldParkingError{Lane: "L", Short: 1}, laneClearLaneBusy},
		{"cannot see", &MouthUnreadableError{Lanes: []string{"L"}, Short: 1}, laneClearReadFailed},
	} {
		if got := classifyPlanError(tc.err); got != tc.want {
			t.Errorf("%s classified as %v, want %v — an unplannable verdict is the terminal one, and "+
				"neither of these is a fact about geometry", tc.name, got, tc.want)
		}
	}
}
