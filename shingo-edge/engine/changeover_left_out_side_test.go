package engine

import (
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/orders"
	"shingoedge/store/processes"
)

// changeover_left_out_side_test.go: the cutover's look at a side a changeover
// left out, on a produce Sequential pair whose back held an empty at START. The
// line can put the leaving style's parts into that empty before the cutover,
// and the bin would leave with both parts in it, counted as the entering one.

// backHoldsOldParts is the reason the cutover gives for the back.
const backHoldsOldParts = "bin SYN-B2 at " + fxPressB + " holds parts of the style leaving"

// leftOutPair is h's pair with a changeover open that ordered the front and left
// the back out, on its empty. backPulls has the line on the back already, moved
// there by a RELEASE at the front before START.
func leftOutPair(t *testing.T, backPulls bool) (*relHarness, *processes.Changeover) {
	t.Helper()
	h := newRelHarness(t)
	h.sequentialAB(protocol.ClaimRoleProduce, true)
	h.emptyOnBack()
	h.coreStagesAt("removal", 0)
	if backPulls {
		testutil.MustNoErr(t, h.eng.ReleaseOrderWithLineside(h.leg("removal"), ReleaseDisposition{CalledBy: "test"}), "RELEASE at the front")
		h.pickedUp("removal")
		h.coreConfirms("removal")
	}
	coreFor(t, h.eng).orders = pickNothing
	co := h.startPairOver()
	live, err := h.db.ListActiveOrders()
	testutil.MustNoErr(t, err, "the live orders")
	for i := range live {
		if live[i].PayloadCode != fxPartNext {
			h.addLeg(live[i].UUID, live[i].ID)
			h.coreEnds(live[i].UUID)
		}
	}
	if back, front := h.taskAt(co, h.partnerID), h.positionTask(co); back.State != domain.NodeTaskUnchanged ||
		back.NextMaterialOrderID != nil || front.NextMaterialOrderID == nil {
		t.Fatalf("fixture: the front reads %s, the back %s; want the front ordered, the back left out", taskReads(front), taskReads(back))
	}
	return h, co
}

func (h *relHarness) taskAt(co *processes.Changeover, nodeID int64) *processes.NodeTask {
	h.t.Helper()
	tk, err := h.db.GetChangeoverNodeTaskByNode(co.ID, nodeID)
	testutil.MustNoErr(h.t, err, "the side's task")
	return tk
}

// binComes has the order made for nodeID's side in co set its new bin down.
func (h *relHarness) binComes(co *processes.Changeover, nodeID int64) {
	h.t.Helper()
	tk := h.taskAt(co, nodeID)
	if tk.NextMaterialOrderID == nil {
		h.t.Fatalf("the side reads %s; it has no order to bring it a bin", taskReads(tk))
	}
	driveTo(h.t, h.eng, *tk.NextMaterialOrderID, nodeID, orders.StatusDelivered)
	testutil.MustNoErr(h.t, h.eng.orderMgr.TransitionOrder(*tk.NextMaterialOrderID, protocol.StatusConfirmed, "test"), "confirm it")
}

// runs is the style the line runs, against co's entering one.
func (h *relHarness) runs(co *processes.Changeover) string {
	h.t.Helper()
	p, err := h.db.GetProcess(h.processID)
	testutil.MustNoErr(h.t, err, "the process")
	if p.ActiveStyleID != nil && *p.ActiveStyleID == co.ToStyleID {
		return "entering"
	}
	return "leaving"
}

// TestCutover_ASideLeftOutThatHoldsPartsIsSwappedFirst: a side left out on its
// empty and filled by the line since holds the cutover back, by its bin's name,
// and its swap is ordered the usual way; the cutover goes once its new bin is
// there. One still on its empty holds nothing back.
func TestCutover_ASideLeftOutThatHoldsPartsIsSwappedFirst(t *testing.T) {
	t.Parallel()
	h, co := leftOutPair(t, false)
	h.binComes(co, h.nodeID)
	h.countAt(h.partnerID, 5)

	err := h.eng.CompleteProcessProductionCutover(h.processID)
	if want := "cannot cutover: " + backHoldsOldParts; err == nil || err.Error() != want {
		t.Errorf("CUTOVER with 5 parts put in the back since START = %v, want %q", err, want)
	}
	if got := h.runs(co); got != "leaving" {
		t.Errorf("the line runs the %s style; want the cutover refused", got)
	}
	back := h.taskAt(co, h.partnerID)
	if back.NextMaterialOrderID == nil {
		t.Fatalf("the back reads %s; want its swap ordered", taskReads(back))
	}
	h.binComes(co, h.partnerID)
	h.countAt(h.partnerID, 0)
	testutil.MustNoErr(t, h.eng.CompleteProcessProductionCutover(h.processID), "CUTOVER with the back swapped")
	if got := h.runs(co); got != "entering" {
		t.Errorf("the line runs the %s style after the cutover", got)
	}

	still, co := leftOutPair(t, false)
	still.binComes(co, still.nodeID)
	testutil.MustNoErr(t, still.eng.CompleteProcessProductionCutover(still.processID), "CUTOVER with the back still on its empty")
	if got := still.runs(co); got != "entering" {
		t.Errorf("the line runs the %s style after the cutover with nothing to swap", got)
	}
}

// TestCutover_ForcedPastASideLeftOutThatHoldsPartsSaysSo: a forced cutover goes
// past the side, leaving its task as it stands, and the row says what it went
// past.
func TestCutover_ForcedPastASideLeftOutThatHoldsPartsSaysSo(t *testing.T) {
	t.Parallel()
	h, co := leftOutPair(t, false)
	h.binComes(co, h.nodeID)
	h.countAt(h.partnerID, 5)

	past, err := h.eng.completeCutover(h.processID, co.ID, triggeredAutoCATID, CutoverForced)
	testutil.MustNoErr(t, err, "the forced cutover")
	if len(past) != 1 || past[0].Reason != backHoldsOldParts || past[0].NodeName != fxPressB || !past[0].Hard {
		t.Errorf("the forced cutover went past %+v, want the back's bin alone", past)
	}
	done, err := h.db.GetProcessChangeoverByID(co.ID)
	testutil.MustNoErr(t, err, "the changeover")
	if done.State != domain.ChangeoverCompleted || done.TriggeredBy != triggeredAutoCATID+triggeredForced ||
		!strings.Contains(done.Notes, "forced past: "+backHoldsOldParts) {
		t.Errorf("the row reads %s, by %q, notes %q; want it completed, forced past the back's bin", done.State, done.TriggeredBy, done.Notes)
	}
	if back := h.taskAt(co, h.partnerID); back.State != domain.NodeTaskUnchanged || back.NextMaterialOrderID != nil {
		t.Errorf("the back reads %s; a forced cutover orders nothing", taskReads(back))
	}
}

// TestCutover_ASideLeftOutThatThePairStillRunsOnWaitsForItsPartner: asked while
// the front's new bin is still to come and the line fills the back, the cutover
// names both, and the back's order waits for the front's as at START: made
// before it, the back's could hold the bin the front needs.
func TestCutover_ASideLeftOutThatThePairStillRunsOnWaitsForItsPartner(t *testing.T) {
	t.Parallel()
	h, co := leftOutPair(t, true)
	h.countAt(h.partnerID, 5)

	err := h.eng.CompleteProcessProductionCutover(h.processID)
	if err == nil || !strings.Contains(err.Error(), backHoldsOldParts) || !strings.Contains(err.Error(), "; ") {
		t.Errorf("CUTOVER = %v, want it to name the front's order and the back's bin", err)
	}
	if back := h.taskAt(co, h.partnerID); back.State != domain.NodeTaskSwapRequired || back.NextMaterialOrderID != nil {
		t.Errorf("the back reads %s; want it still to be ordered, waiting for the front's bin", taskReads(back))
	}
	h.binComes(co, h.nodeID)
	if back := h.taskAt(co, h.partnerID); back.NextMaterialOrderID == nil {
		t.Errorf("the front's new bin is there and the back reads %s; want it ordered", taskReads(back))
	}
}

// TestCutover_ASideLeftOutWaitsForAnOldRobotToo: with a robot of the leaving
// style still to work the back, the side waits, saying why, and is ordered at
// that robot's end.
func TestCutover_ASideLeftOutWaitsForAnOldRobotToo(t *testing.T) {
	t.Parallel()
	h, co := leftOutPair(t, false)
	h.binComes(co, h.nodeID)
	h.countAt(h.partnerID, 5)
	h.addLeg("back's own", seedLiftOnlyAt(t, h.db, h.partnerID, fxPressB, "uuid-old-at-the-back", orders.StatusQueued))

	if err := h.eng.CompleteProcessProductionCutover(h.processID); err == nil {
		t.Error("CUTOVER with parts in the back went through")
	}
	if back := h.taskAt(co, h.partnerID); back.State != domain.NodeTaskWaiting || back.SkipNote != backHoldsOldParts {
		t.Errorf("the back reads %s, why %q; want it waiting for the old robot, with its bin named", taskReads(back), back.SkipNote)
	}
	h.coreEnds("back's own")
	if back := h.taskAt(co, h.partnerID); back.NextMaterialOrderID == nil {
		t.Errorf("the old robot is ended and the back reads %s; want it ordered", taskReads(back))
	}
}

// TestCutover_AFlipLeftUnfinishedIsNotHeldByPartsMadeSince: an Edge that stops
// between the cutover's flip and its last write finishes it at boot. The line
// runs the entering style by then, so parts in the side left out are its own.
func TestCutover_AFlipLeftUnfinishedIsNotHeldByPartsMadeSince(t *testing.T) {
	t.Parallel()
	h, co := leftOutPair(t, false)
	h.binComes(co, h.nodeID)
	testutil.MustNoErr(t, h.db.SetActiveStyle(h.processID, &co.ToStyleID), "the flip, its last write lost")
	h.countAt(h.partnerID, 5)
	h.eng.restoreChangeoverState()
	done, err := h.db.GetProcessChangeoverByID(co.ID)
	testutil.MustNoErr(t, err, "the changeover")
	if back := h.taskAt(co, h.partnerID); done.State != domain.ChangeoverCompleted || back.NextMaterialOrderID != nil {
		t.Errorf("after boot the changeover is %s and the back reads %s; want it completed, nothing ordered", done.State, taskReads(back))
	}
}
