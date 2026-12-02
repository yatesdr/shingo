//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	dplan "shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/internal/testdb"
	"shingocore/store/orders"
)

// TestAdvanceCompoundOrder_CancelledChildRequeuesParent pins that a plain
// compound whose children are all terminal with one cancelled re-queues the
// parent (reshuffling → pending) rather than failing it. Resume would re-run the
// pickup against a lane still walled, and complete would claim a retrieve that
// never ran; re-queued, the scanner re-plans against the lane as it stands and
// the new plan digs out the still-buried bin. A dig failing is congestion; only
// the demand's own work failing fails the demand.
//
// MUTATION: put a Fail arm back in AdvanceCompoundOrder for a cancelled child: the parent reports failed.
func TestAdvanceCompoundOrder_CancelledChildRequeuesParent(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	parent := &orders.Order{
		EdgeUUID:     "parent-cancel-leg",
		StationUID:   "line-1",
		OrderType:    OrderTypeRetrieve, // plain-retrieve compound
		Status:       StatusReshuffling,
		PayloadCode:  bp.Code,
		DeliveryNode: lineNode.Name,
		Quantity:     1,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create parent")

	// One completed child + one cancelled child — all terminal, one cancelled.
	doneChild := &orders.Order{
		EdgeUUID: "child-done", StationUID: parent.StationUID, OrderType: OrderTypeMove,
		Status: StatusConfirmed, ParentOrderID: &parent.ID, Sequence: 1,
		SourceNode: lineNode.Name, DeliveryNode: lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(doneChild), "create done child")
	cancelledChild := &orders.Order{
		EdgeUUID: "child-cancelled", StationUID: parent.StationUID, OrderType: OrderTypeMove,
		Status: StatusCancelled, ParentOrderID: &parent.ID, Sequence: 2,
		SourceNode: lineNode.Name, DeliveryNode: lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(cancelledChild), "create cancelled child")

	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "AdvanceCompoundOrder")

	got, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "reload parent")
	// The dissolved parent resumes `reshuffling → pending`.
	if got.Status != StatusPending {
		t.Fatalf("parent status = %q, want %q. A leg stopping is congestion, not the demand's own work "+
			"failing: the chapter closes and the demand goes back to be re-planned against the lane as "+
			"it now stands. %q would take a live demand out of the plant because a robot broke down",
			got.Status, StatusPending, StatusFailed)
	}
}

// TestAdvanceCompoundOrder_AllChildrenConfirmed_Completes is the positive twin: a
// plain-retrieve compound whose children all confirmed completes the parent
// (Reshuffling → Confirmed), so the cancelled-child re-queue does not over-fire
// on a clean compound.
func TestAdvanceCompoundOrder_AllChildrenConfirmed_Completes(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	parent := &orders.Order{
		EdgeUUID:     "parent-clean",
		StationUID:   "line-1",
		OrderType:    OrderTypeRetrieve,
		Status:       StatusReshuffling,
		PayloadCode:  bp.Code,
		DeliveryNode: lineNode.Name,
		Quantity:     1,
	}
	testutil.MustNoErr(t, db.CreateOrder(parent), "create parent")
	child := &orders.Order{
		EdgeUUID: "child-clean", StationUID: parent.StationUID, OrderType: OrderTypeMove,
		Status: StatusConfirmed, ParentOrderID: &parent.ID, Sequence: 1,
		SourceNode: lineNode.Name, DeliveryNode: lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(child), "create child")

	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "AdvanceCompoundOrder")

	got, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "reload parent")
	if got.Status != StatusConfirmed {
		t.Fatalf("parent status = %q, want %q (a clean all-confirmed plain compound completes)", got.Status, StatusConfirmed)
	}
}

// TestGate1_TheDemandSurvivesItsDigsFailure pins that a failed dig leg (a robot
// that stopped responding, a fleet fault, the abandon sweep) re-queues the demand
// it serves instead of failing it: on the plain path planBuriedReshuffle
// re-parents the retrieve onto its own excavation, so the parent is the demand.
// Assertion (c) guards that nothing in this path reaches across to the demand's
// two-robot swap partner; the unwind itself runs through HandleSwapPeerTerminal,
// engine wiring a dispatch unit test does not have, so the cascade is not
// reproduced here.
//
// MUTATION: put the failure veto back into digWasDissolved, make endsItsChapter marker-only and restore a Fail arm: (a) fires.
func TestGate1_TheDemandSurvivesItsDigsFailure(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	_, lineNode, bp := testdb.SetupTestData(t, db)
	d, emitter := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	// THE DEMAND, wearing `reshuffling` because it re-parented onto its own dig.
	demand := &orders.Order{
		EdgeUUID: "g1-demand", StationUID: "line-1", OrderType: OrderTypeRetrieve,
		Status: StatusReshuffling, PayloadCode: bp.Code, DeliveryNode: lineNode.Name, Quantity: 1,
	}
	testutil.MustNoErr(t, db.CreateOrder(demand), "create the demand")

	// ITS PARTNER: a two-robot swap peer, pointed at the demand and untouched by
	// anything this test does directly.
	partner := &orders.Order{
		EdgeUUID: "g1-partner", StationUID: "line-1", OrderType: OrderTypeRetrieve,
		Status: StatusQueued, PayloadCode: bp.Code, DeliveryNode: lineNode.Name, Quantity: 1,
		SiblingOrderUUID: demand.EdgeUUID,
	}
	testutil.MustNoErr(t, db.CreateOrder(partner), "create the partner")

	// A leg that died of something a re-plan can fix.
	brokeDown := &orders.Order{
		EdgeUUID: "g1-leg-dead", StationUID: demand.StationUID, OrderType: OrderTypeMove,
		Status: StatusFailed, ParentOrderID: &demand.ID, Sequence: 1,
		SourceNode: lineNode.Name, DeliveryNode: lineNode.Name,
	}
	testutil.MustNoErr(t, db.CreateOrder(brokeDown), "create the dead leg")

	d.HandleChildOrderFailure(demand.ID, brokeDown.ID)
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(demand.ID), "dispose of the closed chapter")

	// (a) THE DEMAND IS BACK IN THE ACQUIRING SET, not dead.
	got, err := db.GetOrder(demand.ID)
	// The dissolved parent resumes `reshuffling → pending`.
	testutil.MustNoErr(t, err, "reload the demand")
	if got.Status != StatusPending {
		t.Fatalf("the demand is %q after its dig lost a leg, want %q. A dig failing is the plant "+
			"being congested; only the demand's OWN work failing fails the demand", got.Status, StatusPending)
	}

	// (b) AND IT IS TOLD WHY, in words that match what happened. Telling a demand
	// its plan "went stale" when a robot broke down puts the wrong sentence in
	// front of the operator reading the board.
	if got.ErrorDetail == ReshuffleDissolveDetail {
		t.Errorf("the demand carries the STALE-PLAN wording after a leg failure: %q", got.ErrorDetail)
	}

	// (c) THE PARTNER IS UNTOUCHED. It unwinds when its sibling goes terminal, and
	// the whole point is that its sibling did not.
	partnerGot, err := db.GetOrder(partner.ID)
	testutil.MustNoErr(t, err, "reload the partner")
	if partnerGot.Status != StatusQueued {
		t.Errorf("the partner is %q, want %q — one robot breaking down in a corridor must not take "+
			"the other robot's order with it", partnerGot.Status, StatusQueued)
	}

	// (d) NOTHING ANNOUNCED A FAILURE.
	for _, f := range emitter.failed {
		if f.orderID == demand.ID || f.orderID == partner.ID {
			t.Errorf("order %d announced a failure it did not have", f.orderID)
		}
	}
}

// TestGate1_AChapterWhoseLastLegFailedDoesNotHauntTheNextOne pins that a failed
// leg ends its chapter. A chapter closes and the parent re-plans, so
// ListChildOrders returns two generations; compoundGenerations treats terminal
// children at or below the newest chapter-ending child as closed. A chapter whose
// last leg failed leaves nothing for the dissolve to cancel, so without its own
// boundary the dead leg is counted in every later generation and the parent is
// dissolved again on a failure two digs old.
//
// MUTATION: drop the StatusFailed arm from endsItsChapter: the second chapter's
// clean completion reads as another chapter ending and the demand goes round again.
func TestGate1_AChapterWhoseLastLegFailedDoesNotHauntTheNextOne(t *testing.T) {
	t.Parallel()

	// Chapter 1: one leg, and it died. Nothing was left to cancel behind it.
	dead := &orders.Order{ID: 10, Status: StatusFailed, ErrorDetail: "the robot stopped responding"}
	// Chapter 2: planned after the re-queue, and it finished cleanly.
	fresh := &orders.Order{ID: 11, Status: StatusConfirmed}

	open, superseded := compoundGenerations([]*orders.Order{dead, fresh})
	if !superseded {
		t.Fatal("a chapter that ended in a failed leg left no boundary, so nothing is ever closed. " +
			"The dead leg is now part of every generation that follows and the demand cannot finish")
	}
	if len(open) != 1 || open[0].ID != fresh.ID {
		t.Fatalf("open chapter = %v, want just the second chapter's leg %d — the first chapter's "+
			"dead leg is a closed book and must not be counted against the dig now running",
			idsOf(open), fresh.ID)
	}
	if digWasDissolved([]*orders.Order{dead, fresh}) {
		t.Error("the second chapter finished cleanly and still read as a chapter that stopped short. " +
			"That is the loop: re-queue, re-plan, dissolve, forever")
	}
}

// TestCompoundGenerations_ALaterLegOfTheSamePlanReadsAsTheNextChapter pins the
// first of two readings of the chapter split: it knows a chapter by its newest
// ended leg only, so a leg of the same plan behind a failed one reads as the
// chapter after it (one confirmed leg, nothing failed, a chapter that finished).
// That is why no leg should be handed to the fleet once a leg of its chapter has
// failed: the split cannot tell the two apart afterwards.
func TestCompoundGenerations_ALaterLegOfTheSamePlanReadsAsTheNextChapter(t *testing.T) {
	t.Parallel()

	// One plan, three legs. The middle one was failed with no pickup and the
	// advance went on to the third, which ran.
	first := &orders.Order{ID: 20, Sequence: 1, Status: StatusConfirmed}
	failed := &orders.Order{ID: 21, Sequence: 2, Status: StatusFailed, ErrorDetail: "missing source node"}
	behind := &orders.Order{ID: 22, Sequence: 3, Status: StatusConfirmed}
	legs := []*orders.Order{first, failed, behind}

	open, superseded := compoundGenerations(legs)
	if !superseded || len(open) != 1 || open[0].ID != behind.ID {
		t.Fatalf("open chapter = %v (superseded=%v), want just leg %d: the failed leg is the boundary "+
			"and the leg behind it stands alone above it", idsOf(open), superseded, behind.ID)
	}
	if digWasDissolved(legs) {
		t.Error("the plan reads as a chapter that stopped short; today it reads as one that finished")
	}
	if configFailedLeg(open) != nil {
		t.Error("\"missing source node\" read as a config failure; today it is not spelled as one")
	}
}

// TestCompoundGenerations_ALaterMarkerHidesAConfigFailedLeg pins the second
// reading: a config-failed leg does not end its chapter, but a sibling cancelled
// behind it under a chapter-end marker closes everything at or below its own id,
// the config-failed leg with it, and the split reads the chapter as dissolved. So
// the config carve-out reads the chapter that closed (closingChapter), not the
// open set, or the demand re-plans for a dig no re-plan can build.
func TestCompoundGenerations_ALaterMarkerHidesAConfigFailedLeg(t *testing.T) {
	t.Parallel()

	unbuildable := &orders.Order{ID: 30, Sequence: 1, Status: StatusFailed,
		ErrorDetail: dplan.ConfigFailure("source node", "SLOT-NOBODY-CONFIGURED")}
	behind := &orders.Order{ID: 31, Sequence: 2, Status: StatusCancelled, ErrorDetail: ReshuffleDissolveDetail}
	chapter := []*orders.Order{unbuildable, behind}

	open, superseded := compoundGenerations(chapter)
	if !superseded || len(open) != 0 {
		t.Fatalf("open chapter = %v (superseded=%v), want none: the marker on leg %d closes leg %d too",
			idsOf(open), superseded, behind.ID, unbuildable.ID)
	}
	if !digWasDissolved(chapter) {
		t.Error("the chapter does not read as dissolved; the split closes it under the marker")
	}
	if got := configFailedLeg(open); got != nil {
		t.Errorf("the open set holds leg %d; the marker closes it in the split", got.ID)
	}
	switch got := configFailedLeg(closingChapter(chapter, open)); {
	case got == nil:
		t.Errorf("the carve-out finds no config-failed leg in the chapter that closed, want leg %d: "+
			"the demand must fail on it, not re-plan", unbuildable.ID)
	case got.ID != unbuildable.ID:
		t.Errorf("the carve-out finds leg %d in the chapter that closed, want leg %d", got.ID, unbuildable.ID)
	}
}

// idsOf renders an order slice as its ids, for a failure message that has to say
// WHICH children were in the open set.
func idsOf(os []*orders.Order) []int64 {
	out := make([]int64, 0, len(os))
	for _, o := range os {
		out = append(out, o.ID)
	}
	return out
}

// TestReshuffleCancelDetailsClassifyAsShingo guards the Overview cancel-origin
// split against a reworded constant: every detail a reshuffle teardown cancels
// a leg with must classify as a shingo cancel, not unclassified. The classifier
// keys on prefixes (domain.ClassifyCancelOrigin), so this is where a new
// spelling is caught — in the package that owns the strings.
func TestReshuffleCancelDetailsClassifyAsShingo(t *testing.T) {
	for _, detail := range []string{ReshuffleDissolveDetail, ReshuffleLegFailedDetail, reshuffleWithdrawnDetail} {
		if got := domain.ClassifyCancelOrigin("", detail); got != domain.CancelOriginShingo {
			t.Errorf("ClassifyCancelOrigin(%q) = %q, want %q", detail, got, domain.CancelOriginShingo)
		}
	}
}
