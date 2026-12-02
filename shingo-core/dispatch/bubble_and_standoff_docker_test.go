//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/orders"
)

// bubble_and_standoff_docker_test.go — two ways a healthy-looking plant loses
// capacity it never gets back, both seen on the lane-stress rig.

// TestFindShuffleSlots_WillNotSealAnEmptySlotSomebodyIsDrivingTo pins the bubble:
// the shuffle walk does not offer a slot in front of an empty slot a live order
// is driving to. A sealed bin is recoverable (it is in somebody's way, so a dig
// gets raised); a sealed empty slot is in nobody's way, and no demand, claim or
// excavation ever names it again.
//
// Scar: on the lane-stress rig a dig parked its blocker one slot in front of a
// slot an order was driving to, lawful under every guard then, all of which
// removed only the deeper slot from the pool. The deeper slot stayed unreachable.
//
// MUTATION: drop the `entombing[slot.ID]` skip from shuffleSlotsFrom: the dig is offered the slot in front again.
func TestFindShuffleSlots_WillNotSealAnEmptySlotSomebodyIsDrivingTo(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	newTestDispatcher(t, db, testdb.NewSuccessBackend())
	grp, dug, park, _, dugSlots, parkSlots, bp := setupDwellGroup(t, db, "BUBBLE", 4, false)

	// Something to dig.
	createTestBinAtNode(t, db, bp.Code, dugSlots[0].ID, "BUBBLE-BLK")
	createTestBinAtNode(t, db, bp.Code, dugSlots[1].ID, "BUBBLE-TGT")

	// The spoken-for slot: a middle slot of the parking lane, empty, with a
	// live order driving to fill it (its delivery_node). Middle on purpose:
	// slots behind it cannot seal it and stay legal parking, so a whole-lane
	// refusal would pass a deepest-slot fixture and starve the plant.
	target := parkSlots[len(parkSlots)-2]
	inbound := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "bubble-inbound"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.Status = protocol.StatusInTransit
		o.DeliveryNode = target.Name
	})
	// Driving there WITH the carrier it is bringing: the dropoff count reads
	// holders, not statuses, and an order on its way to fill a slot holds its bin.
	carried := createTestBinAtNode(t, db, bp.Code, prNode(t, db, "BUBBLE-INBOUND-SRC").ID, "BUBBLE-INBOUND-BIN")
	testdb.ClaimBinForTest(t, db, carried.ID, inbound.ID)

	slots, err := findShuffleSlots(db, dug.ID, grp.ID, 1, digAskerFor(inbound), noClaimantYet, nil)
	testutil.MustNoErr(t, err, "ask for parking with a deeper slot spoken for")
	if len(slots) == 0 {
		t.Fatal("no parking offered at all — the lane has slots deeper than the spoken-for one and " +
			"those are still legal; refusing the whole lane starves the dig instead of protecting a slot")
	}
	for _, s := range slots {
		if s.ParentID == nil || *s.ParentID != park.ID {
			continue
		}
		if s.Depth == nil || target.Depth == nil {
			t.Fatalf("slot %s or %s has no depth — the fixture is not a lane", s.Name, target.Name)
		}
		if *s.Depth < *target.Depth {
			t.Fatalf("the pool offered %s (depth %d), which is in front of %s (depth %d) — an EMPTY "+
				"slot order %d is driving to fill. Parking here seals it, and a sealed empty slot is "+
				"in nobody's way: no demand names it, no claim protects it, and no dig will ever be "+
				"raised against it. That is capacity gone for the life of the plant",
				s.Name, *s.Depth, target.Name, *target.Depth, inbound.ID)
		}
	}

	// ── AND IT IS THE ORDER'S PROTECTION, NOT THE SLOT'S ────────────────────
	// Asked with everything behind the target excluded, so the only candidates
	// left in this lane are in front of it: "is a shallower slot offered" is the
	// whole answer, not something the deepest-first walk satisfies unasked.
	behind := map[int64]bool{}
	for _, s := range parkSlots {
		if s.Depth != nil && target.Depth != nil && *s.Depth > *target.Depth {
			behind[s.ID] = true
		}
	}
	if _, err := findShuffleSlots(db, dug.ID, grp.ID, 1, digAskerFor(inbound), noClaimantYet, behind); err == nil {
		t.Fatal("with everything behind the target excluded, the only slots left in that lane are in " +
			"front of it — and they are refused while order is driving there. Offering one is the bubble")
	}

	testutil.MustNoErr(t, db.FailOrderAtomic(inbound.ID, "the inbound order went away"),
		"terminalize the inbound order")

	after, err := findShuffleSlots(db, dug.ID, grp.ID, 1, digAskerFor(inbound), noClaimantYet, behind)
	testutil.MustNoErr(t, err, "ask again once nothing is coming for that slot")
	if len(after) == 0 {
		t.Fatal("still nothing offered after the only order driving to that slot reached a terminal " +
			"status. The protection belongs to the order, not to the slot: nothing is coming for it " +
			"now, so the slots in front of it are ordinary parking again")
	}
}

// TestServiceDig_UngatedProposalIsCounted pins that a dig proposal for a
// requester carrying no episode is counted (UngatedDigTally), not that it is
// refused. The one-dig-per-episode gate keys on the origin, since one dig serves
// every demand behind its lane, so an originless requester cannot be gated; it
// gets no limit, by design, and the count makes that population's size knowable.
// Not parallel: the tally is process-global, and Go pauses parallel tests while a
// sequential one runs, so the delta is this test's own.
//
// MUTATION: drop the `case !asked:` arm from proposeLaneClearDig: the delta reads 0.
func TestServiceDig_UngatedProposalIsCounted(t *testing.T) {
	// Deliberately NOT t.Parallel: UngatedDigTally is package-level, and any
	// concurrently running dig proposal increments it between this test's
	// ResetUngatedDigTally and its assert. Same class as the engine's
	// arrival-refusal/drift tallies.
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, first, second, _, firstSlots, secondSlots, bp := setupDwellGroup(t, db, "UNGATED", 2, true)

	createTestBinAtNode(t, db, bp.Code, firstSlots[0].ID, "UNGATED-BLK-1")
	createTestBinAtNode(t, db, bp.Code, firstSlots[1].ID, "UNGATED-TGT-1")
	createTestBinAtNode(t, db, bp.Code, secondSlots[0].ID, "UNGATED-BLK-2")
	createTestBinAtNode(t, db, bp.Code, secondSlots[1].ID, "UNGATED-TGT-2")

	// The same demand as the standoff test, minus the one thing the gate needs.
	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "ungated-demand"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.Status = protocol.StatusQueued
		o.OriginID = ""
		o.OriginClass = "orphan"
	})

	ResetUngatedDigTally()
	if res := d.proposeLaneClearDig(first, firstSlots[1], demand); res.outcome != laneClearStarted {
		t.Fatalf("the first dig did not start (outcome %v, err %v)", res.outcome, res.err)
	}
	res := d.proposeLaneClearDig(second, secondSlots[1], demand)

	// THE GATE IS OFF. Whatever else the second proposal runs into — parking,
	// geometry — it must not be the episode limit, because there is no episode.
	if res.outcome == laneClearEpisodeAlreadyDigging {
		t.Fatalf("the second proposal was refused as laneClearEpisodeAlreadyDigging for a demand with "+
			"no origin. The gate cannot be keyed without one; a refusal here means it is guessing, "+
			"which serialises every unattributed dig in the plant against every other (err %v)", res.err)
	}

	// AND BOTH SKIPS WERE RECORDED. Two proposals, two ungated decisions.
	if n := UngatedDigTally(); n != 2 {
		t.Errorf("UngatedDigTally() = %d, want 2 — both proposals reached the planner without the "+
			"one-dig-per-episode gate being able to run, and an admission gate that is switched off "+
			"and says nothing is how a dispatch-shaping change later gets attributed to the wrong "+
			"cause. This count is the population that closing the origin leak will switch it on for.", n)
	}
}

// TestServiceDig_OneEpisodeGetsOneExcavationAtATime pins that a second service
// dig for the same episode is not raised (LiveServiceDigInEpisode, asked before
// the plan and the parent). A buried demand re-resolves onto what it can reach,
// finds that bin buried too, and asks for a second dig for the one bin it needs.
// Right of way is a plan-time rule and both digs plan before either takes its lane.
//
// Scar: two digs raised for one order on the lane-stress rig closed a mutual hold,
// each holding a lane and needing parking only the other's lane could give; every
// wait was lawful and the tripwire filed it.
//
// MUTATION: delete the LiveServiceDigInEpisode guard from proposeLaneClearDig: the two digs hold each other's parking.
func TestServiceDig_OneEpisodeGetsOneExcavationAtATime(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, first, second, _, firstSlots, secondSlots, bp := setupDwellGroup(t, db, "ONEDIG", 2, true)

	// Two lanes, each with a bin buried behind a blocker — two legitimate
	// excavations, and one demand that could ask for both.
	createTestBinAtNode(t, db, bp.Code, firstSlots[0].ID, "ONEDIG-BLK-1")
	createTestBinAtNode(t, db, bp.Code, firstSlots[1].ID, "ONEDIG-TGT-1")
	createTestBinAtNode(t, db, bp.Code, secondSlots[0].ID, "ONEDIG-BLK-2")
	createTestBinAtNode(t, db, bp.Code, secondSlots[1].ID, "ONEDIG-TGT-2")

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "onedig-demand"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.Status = protocol.StatusQueued
		o.OriginID = "77777777-7777-7777-7777-777777777777"
		o.OriginClass = "demand"
	})

	if res := d.proposeLaneClearDig(first, firstSlots[1], demand); res.outcome != laneClearStarted {
		t.Fatalf("the FIRST dig did not start (outcome %v, err %v) — this test is about the second one",
			res.outcome, res.err)
	}

	// THE SECOND ASK, for a different lane and a different bin, on behalf of the
	// same demand. It is refused, and the refusal names itself.
	before := countOrdersForEpisode(t, db, demand.OriginID)
	// A SCOPED COUNT CAN GO VACUOUS IN A WAY A GLOBAL ONE CANNOT: if a dig ever
	// stopped inheriting its demand's origin, this would silently become 0 → 0
	// and pass on any behaviour at all. The demand and its first dig are both
	// this episode's, so the window must already hold them.
	if before < 2 {
		t.Fatalf("episode %s has %d order row(s) before the second ask, want at least 2 (the demand "+
			"and its first dig) — the scope is not capturing this episode, so the assertion below "+
			"would be vacuous", demand.OriginID, before)
	}
	res := d.proposeLaneClearDig(second, secondSlots[1], demand)
	if res.outcome != laneClearEpisodeAlreadyDigging {
		t.Fatalf("the second dig's outcome is %v, want laneClearEpisodeAlreadyDigging. This demand "+
			"needs ONE bin and already has an excavation running for it; a second one competes with "+
			"the first for the same parking, which is how digs 2 and 8 ended up holding each other's "+
			"lanes with neither able to finish", res.outcome)
	}

	// And nothing was committed: the guard is asked before the plan and the
	// parent, so a refusal costs a read, not an order row created and cancelled.
	if d.laneLock.IsLocked(second.ID) {
		t.Errorf("lane %s was taken by a dig that was refused — the guard must run before the acquire",
			second.Name)
	}
	// And nothing was written for this episode. The count is scoped to
	// origin_id: the tests in this file share one database in parallel, and a
	// dig inherits its demand's OriginID, so "no order appeared for this
	// origin" is exactly the one-dig-per-episode claim.
	after := countOrdersForEpisode(t, db, demand.OriginID)
	if after != before {
		t.Errorf("%d order row(s) appeared for this episode across a refused dig (%d → %d). The guard "+
			"is asked before the plan and before the parent precisely so a refusal costs a read",
			after-before, before, after)
	}
}

// countOrdersForEpisode counts the orders carrying originID, for the before/after around a refusal.
func countOrdersForEpisode(t *testing.T, db *store.DB, originID string) int {
	t.Helper()
	var n int
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT count(*) FROM orders WHERE origin_id = $1`, originID).Scan(&n), "count orders for episode")
	return n
}
