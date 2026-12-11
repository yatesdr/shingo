//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// acceptance_dig_docker_test.go — the ordering lock → dig chapter (if needed) →
// append. An append that precedes its lock is a defect, and summon-before-lock
// would readmit mid-excavation traffic; the middle term needs its own guard:
// nothing appends a tail to a robot whose own diggers still work the lane it is
// about to drive into.

// stageDwellerBehindAWall builds a walled dweller: a deeper store holds the mouth
// so a shallower one dwells at the mark (Tier 2), an unclaimed wall arrives, and
// the deeper store places, so the only reason left to hold the dweller is the
// physical wall. Copied from the window-3 fixture, the one arrangement known to
// produce a genuinely walled dweller.
func stageDwellerBehindAWall(t *testing.T, db *store.DB, d *Dispatcher, tag string) (
	wall *nodes.Node, dweller *orders.Order, blocker *bins.Bin) {
	t.Helper()
	wallLane, _, w, _, bp := clearLaneFixture(t, db, tag)
	line := lineNode(t, db, tag+"-LINE")

	deep := stageDeeperBlocker(t, db, d, line, w[2], tag+"-deep")

	// A plain store is a group drop; PARK declares another payload so only
	// the wall takes it (onlyItsLaneTakes).
	dweller = stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, wallLane))
	if !IsGateStaged(dweller) {
		t.Fatalf("the dweller must be gate-staged (wait_index=%d)", dweller.WaitIndex)
	}
	markStaged(t, db, dweller.ID)

	blocker = createTestBinAtNode(t, db, bp.Code, w[0].ID, "BIN-"+tag+"-WALL")
	if blocker.ClaimedBy != nil {
		t.Fatal("fixture bug: the walling bin must be UNCLAIMED")
	}
	placeDeeperBlocker(t, db, d, deep.ID, w[2].Name)
	return wallLane, dweller, blocker
}

// TestAcceptance_NoAppendWhileItsOwnChapterIsOpen pins the middle term. The wall a
// dweller waits on can disappear for a reason unrelated to its dig (another order
// carries the bin out, an operator moves it), and the evaluator's next pass then
// finds the classifier saying clear; appending sends the robot into a corridor its
// own dig legs still work, nose to tail.
//
// MUTATION: drop the hasOpenDigChapter skip at the top of the candidate loop: the
// dweller is appended while its own leg is still pending.
func TestAcceptance_NoAppendWhileItsOwnChapterIsOpen(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	wall, dweller, blocker := stageDwellerBehindAWall(t, db, d, "ACC-ORDER")

	// The oracle asks, answers BURIED, and the dweller summons its own dig.
	d.EvaluateLaneReleases(wall.ID)
	if !d.hasOpenDigChapter(dweller.ID) {
		t.Fatal("the dweller did not summon a dig — this test is about what happens while one runs")
	}
	if n := appendsTo(backend, dweller.VendorOrderID); n != 0 {
		t.Fatalf("the dweller got %d tail append(s) before its dig even started", n)
	}

	// ── AND NOW THE WALL GOES AWAY BY ITSELF, mid-excavation. Somebody else
	// carried it out; an operator moved it. The classifier will now say CLEAR
	// about a lane this dweller's own legs are still working.
	testutil.MustNoErr(t, db.MoveBinToTransit(blocker.ID, transitNode(t, db, "ACC-ORDER-TRANSIT").ID),
		"somebody else takes the wall out")

	d.EvaluateLaneReleases(wall.ID)

	if n := appendsTo(backend, dweller.VendorOrderID); n != 0 {
		t.Fatalf("the dweller got %d tail append(s) while its OWN dig legs were still in the lane. "+
			"lock -> dig chapter -> append: the middle term is not optional because the wall "+
			"happened to clear early, and a robot sent in now drives up behind its own diggers", n)
	}
	fresh, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload the dweller")
	if !IsGateStaged(fresh) {
		t.Fatalf("the dweller left the mark as %s while its chapter was open", fresh.Status)
	}
}

// And the same guard read from the other side: a dweller with an open chapter is
// not a candidate for ANYTHING the pass does — including proposing a second
// excavation of the lane it is already excavating. That is the audit's item 10,
// and it is what keeps the acceptance arm from stacking digs on one lane.
func TestAcceptance_ADiggingDwellerProposesNoSecondDig(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, dweller, _ := stageDwellerBehindAWall(t, db, d, "ACC-ONCE")

	d.EvaluateLaneReleases(wall.ID)
	before := childCount(t, db, dweller.ID)
	if before == 0 {
		t.Fatal("the dweller did not summon a dig")
	}

	// Every later pass re-asks. None of them may raise a second chapter.
	for i := 0; i < 3; i++ {
		d.EvaluateLaneReleases(wall.ID)
	}
	if after := childCount(t, db, dweller.ID); after != before {
		t.Fatalf("the dweller's chapter grew from %d to %d legs across re-asks — one excavation per "+
			"lane per dweller, and a digging dweller is not a candidate for another", before, after)
	}
}

// TestAcceptance_TwoPassesInTheSummonWindowRaiseOneDig pins the decision: a pass
// decides a summon under the lane's gate lock and summons after releasing it, so a
// second pass can decide the same summon before the first has written a child.
// Run one after the other here, a second summon would be refused only because the
// first chapter's leg already makes the lane read occupied, so the pin is where
// the fixture can stop time.
//
// Scar: a sim order summoned its own dig twice in one second; both legs carried
// the same bin to different slots, and the later landing left one slot recorded
// empty with a bin on it.
//
// MUTATION: drop the in-flight summon claim in evaluateGroupReleasesPass: the second pass decides the same summon.
func TestAcceptance_TwoPassesInTheSummonWindowRaiseOneDig(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, dweller, _ := stageDwellerBehindAWall(t, db, d, "ACC-WINDOW")

	// The pass is the group's; the heal it decides is the same.
	passA := d.evaluateGroupReleasesPass(*wall.ParentID)
	passB := d.evaluateGroupReleasesPass(*wall.ParentID) // inside A's window
	accA, wantA := passA.acceptance, passA.digWanted
	accB, wantB := passB.acceptance, passB.digWanted
	if !wantA {
		t.Fatal("fixture: the first pass did not want a dig")
	}
	d.summonOwnDigs(wall, accA)
	if wantB {
		d.summonOwnDigs(wall, accB)
	}
	one := childCount(t, db, dweller.ID)

	// And the claim is given back: a later pass is governed by the open chapter.
	d.EvaluateLaneReleases(wall.ID)
	if after := childCount(t, db, dweller.ID); after != one {
		t.Errorf("a later pass grew the chapter from %d to %d legs", one, after)
	}
	if wantB {
		t.Fatalf("a second pass decided the dweller's summon while the first was still between "+
			"deciding and writing it: %d legs for one wall", one)
	}
}

func childCount(t *testing.T, db *store.DB, parentID int64) int {
	t.Helper()
	kids, err := db.ListChildOrders(parentID)
	testutil.MustNoErr(t, err, "list children")
	return len(kids)
}
