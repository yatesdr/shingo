package nodes_test

import (
	"strings"
	"testing"

	"shingocore/store/nodes"
)

// TestErrLaneClosedByClaim_NamesEveryArm pins that the burial guard's sentinel
// names each way an order is coming for a bin (helpers.ComingForBinSQL's
// arms), so the text sends a reader to the right table.
//
// Scar: the sentence once read "a claimed bin sits deeper" while the guard also
// refused in front of an unclaimed bin an order was aiming at, and a wedge
// diagnosis went to the bins table for a claim that was never there.
func TestErrLaneClosedByClaim_NamesEveryArm(t *testing.T) {
	t.Parallel()
	msg := nodes.ErrLaneClosedByClaim.Error()
	for _, arm := range []string{"claimed", "aimed at", "soft-held"} {
		if !strings.Contains(msg, arm) {
			t.Errorf("ErrLaneClosedByClaim = %q, which does not name the %q arm", msg, arm)
		}
	}
}
