package www

import (
	"strings"
	"testing"
)

// TestApiRobotMoveTo_DoesNotConsultDropoffCapacity pins, on the source, that
// apiRobotMoveTo calls neither rejectIfOccupied nor PreviewDropoffCapacity: a
// move is not a dropoff. Source, not a live dispatcher, because the defect was
// a call that should not exist (the story: TestRobotMove_AnOccupiedDestinationIsNotAnObstacle).
func TestApiRobotMoveTo_DoesNotConsultDropoffCapacity(t *testing.T) {
	t.Parallel()
	src := readSourceFile(t, "handlers_robots.go")
	body := funcBody(t, src, "func (h *Handlers) apiRobotMoveTo(")

	for _, banned := range []string{"rejectIfOccupied", "PreviewDropoffCapacity"} {
		if strings.Contains(body, banned) {
			t.Errorf("apiRobotMoveTo calls %s — a move places no bin, so a bin-slot "+
				"gate can only refuse a command that would have worked", banned)
		}
	}
}

// TestRejectIfOccupied_IsGone pins that the move gate's helper stays deleted:
// a guard kept alive with no caller is one somebody re-applies by pattern-match.
func TestRejectIfOccupied_IsGone(t *testing.T) {
	t.Parallel()
	if strings.Contains(readSourceFile(t, "helpers.go"), "func (h *Handlers) rejectIfOccupied") {
		t.Error("rejectIfOccupied still defined; it has no callers, and the real " +
			"order doors use PreviewDropoffCapacity directly")
	}
}
