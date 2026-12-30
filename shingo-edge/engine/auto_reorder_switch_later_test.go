package engine

import (
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// TestFlipAutoReorder_ALineSwitchedOffCoversPositionsAddedLater: the line's
// switch is the line's setting. A position added to a switched-off line, or
// one that had no runtime row when the line was switched off, is held by it
// from its first runtime row, in the flip's who, with nothing written into
// its row; after the line is switched on, a new position starts on.
func TestFlipAutoReorder_ALineSwitchedOffCoversPositionsAddedLater(t *testing.T) {
	t.Parallel()
	l := newIdleLine(t, time.Minute)
	rowless, err := l.db.CreateProcessNode(processes.NodeInput{
		ProcessID: l.processID, CoreNodeName: "ALN_IDLE_R", Code: "IR", Name: "ALN_IDLE_R", Sequence: 2, Enabled: true,
	})
	testutil.MustNoErr(t, err, "a position with no runtime row yet")
	testutil.MustNoErr(t, l.eng.FlipAutoReorder(l.processID, false, "Pat", domain.FlipFromProcesses), "switch off")

	added, err := l.db.CreateProcessNode(processes.NodeInput{
		ProcessID: l.processID, CoreNodeName: "ALN_IDLE_N", Code: "IN", Name: "ALN_IDLE_N", Sequence: 3, Enabled: true,
	})
	testutil.MustNoErr(t, err, "a position added after the switch off")
	armed := &domain.NodeClaim{Role: protocol.ClaimRoleConsume, SwapMode: protocol.SwapModeSingleRobot, AutoReorder: true}
	held := func(rt *domain.RuntimeState) domain.KeeperHeld {
		t.Helper()
		p, err := l.db.GetProcess(l.processID)
		testutil.MustNoErr(t, err, "read the process")
		return domain.AutoReorderHeld(armed, p.AutoReorderOff(), rt, time.Now())
	}
	for name, id := range map[string]int64{"added after": added, "no row at the flip": rowless} {
		rt, err := l.db.EnsureProcessNodeRuntime(id)
		testutil.MustNoErr(t, err, "its first runtime row")
		if h := held(rt); h.Hold != domain.HoldLineOff || !strings.Contains(h.Sentence, "Pat") || rt.AutoReorder.Held != "" {
			t.Errorf("position %s: held %q (%q), its row %q; want the line's switch by Pat, nothing on the row",
				name, h.Hold, h.Sentence, rt.AutoReorder.Held)
		}
	}

	testutil.MustNoErr(t, l.eng.FlipAutoReorder(l.processID, true, "Sam", domain.FlipFromProcesses), "switch on")
	later, err := l.db.CreateProcessNode(processes.NodeInput{
		ProcessID: l.processID, CoreNodeName: "ALN_IDLE_L", Code: "IL", Name: "ALN_IDLE_L", Sequence: 4, Enabled: true,
	})
	testutil.MustNoErr(t, err, "a position added after the switch on")
	rt, err := l.db.EnsureProcessNodeRuntime(later)
	testutil.MustNoErr(t, err, "its first runtime row")
	if h := held(rt); h.Holds() {
		t.Errorf("a position added to a line switched on is held %q, want nothing", h.Hold)
	}
}
