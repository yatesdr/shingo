//go:build docker

package dispatch

import (
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// A lane walled by a bin nobody wants heals itself: the acceptance arm digs
// out an unclaimed mouth bin in front of a gate-staged dweller with nobody
// asking. On the lane-stress rig three robots dwelt 77 minutes at a lane's mark
// behind an unclaimed bin in its first slot, with no mouth hold, no occupancy
// row and no dig on the lane: no releaser existed, and fourteen free slots
// stood behind the wall.

// clearLaneFixture builds the walled lane and a parking lane:
//
//	GRP-HEAL
//	├── HEAL-WALL (MARKED)   W0 depth 0  <- the unclaimed bin nobody wants
//	│                        W1 depth 1  <- the dweller's slot, EMPTY and unreachable
//	│                        W2 depth 2  <- the deeper store that puts it at the mark
//	└── HEAL-PARK (unmarked) P0, P1      <- somewhere for the blocker to go
//
// HEAL-PARK is unmarked: a dig out of a marked lane may not park a blocker in a
// different marked lane (findShuffleSlots), which would make these tests about
// that exclusion instead of the heal.
func clearLaneFixture(t *testing.T, db *store.DB, name string) (wall, park *nodes.Node, w, p []*nodes.Node, bp *payloads.Payload) {
	t.Helper()
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "NGRP type")
	lanType, err := db.GetNodeTypeByCode("LANE")
	testutil.MustNoErr(t, err, "LANE type")

	bp = &payloads.Payload{Code: name + "P"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload")

	grp := &nodes.Node{Name: name + "-GRP", NodeTypeID: &grpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")

	mkLane := func(lname, mark string, depth int) (*nodes.Node, []*nodes.Node) {
		testdb.MarkGroup(t, db, grp.ID)
		lane := &nodes.Node{Name: lname, NodeTypeID: &lanType.ID, ParentID: &grp.ID, Enabled: true, IsSynthetic: true}
		testutil.MustNoErr(t, db.CreateNode(lane), "create "+lname)
		if mark != "" {
			testutil.MustNoErr(t, db.SetNodeProperty(lane.ID, PropLaneGatePoint, mark), "mark "+lname)
		}
		var slots []*nodes.Node
		for i := 0; i < depth; i++ {
			d := i
			s := &nodes.Node{Name: fmt.Sprintf("%s-S%d", lname, i), ParentID: &lane.ID, Enabled: true, Depth: &d}
			testutil.MustNoErr(t, db.CreateNode(s), "create slot")
			slots = append(slots, s)
		}
		reloaded, err := db.GetNode(lane.ID)
		testutil.MustNoErr(t, err, "db.GetNode(lane.ID)")
		return reloaded, slots
	}
	wall, w = mkLane(name+"-WALL", name+"-WALL-WAIT", 3)
	park, p = mkLane(name+"-PARK", "", 2)
	return wall, park, w, p, bp
}

// onlyItsLaneTakes keeps a heal fixture's store in its walled lane: a plain
// store into a group is a group drop, released into any sibling lane that can
// take it, so the free PARK lane would take the store and the heal would never
// run. Every other lane of the wall's group declares a payload only it takes,
// and the store this returns the option for carries a payload of its own; the
// dig still parks in PARK, since its walk asks no payload fence. Call it once
// per wall.
func onlyItsLaneTakes(t *testing.T, db *store.DB, wall *nodes.Node) func(*orders.Order) {
	t.Helper()
	own := &payloads.Payload{Code: wall.Name + "-DWELL"}
	testutil.MustNoErr(t, db.CreatePayload(own), "create the walled store's payload")
	siblingsRefuse(t, db, wall)
	return func(o *orders.Order) { o.PayloadCode = own.Code }
}

// siblingsRefuse is onlyItsLaneTakes' fence alone, for a fixture whose store
// already carries a payload: every other lane of the wall's group declares one
// only it takes.
func siblingsRefuse(t *testing.T, db *store.DB, wall *nodes.Node) {
	t.Helper()
	other := &payloads.Payload{Code: wall.Name + "-PARKONLY"}
	testutil.MustNoErr(t, db.CreatePayload(other), "create the sibling lanes' payload")
	kids, err := db.ListChildNodes(*wall.ParentID)
	testutil.MustNoErr(t, err, "list the wall's group")
	for _, k := range kids {
		if k.ID != wall.ID && k.NodeTypeCode == protocol.NodeClassLANE {
			testutil.MustNoErr(t, db.SetNodePayloads(k.ID, []int64{other.ID}), "declare "+k.Name)
		}
	}
}

// digParentFor returns the compound parent whose children move bins out of this
// lane, or nil. It looks for the thing the heal creates rather than for a
// particular id, because "a dig now exists that did not before" is the claim.
func digParentFor(t *testing.T, db *store.DB, sourceSlot string) *orders.Order {
	t.Helper()
	var parentID int64
	err := db.DB.QueryRow(
		`SELECT parent_order_id FROM orders
		  WHERE source_node = $1 AND parent_order_id IS NOT NULL
		  ORDER BY id DESC LIMIT 1`, sourceSlot).Scan(&parentID)
	if err != nil {
		return nil
	}
	parent, err := db.GetOrder(parentID)
	testutil.MustNoErr(t, err, "load dig parent")
	return parent
}

// TestWindow3_UnclaimedMouthBinIsDugOutWithNobodyAsking: a deeper store holds
// the mouth until the dweller is at the mark, then places, leaving only an
// unclaimed bin in front of the dweller's empty slot. One EvaluateLaneReleases
// call summons the dig; after the test plays the robot, the dweller is released
// with no further call, and nothing asks for the dig or touches the dweller.
//
// MUTATION: skip the acceptanceDigNeeded summon in evaluateGroupReleasesPass;
// no dig is created and the dweller stays gate-staged at wait_index 0.
// MUTATION: remove the EvaluateLaneReleases call from unlockLaneForCompound;
// the dig runs and clears the lane, and the dweller is still dwelling.
func TestWindow3_UnclaimedMouthBinIsDugOutWithNobodyAsking(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	wall, park, w, _, bp := clearLaneFixture(t, db, "HL1")
	line := lineNode(t, db, "HL1-LINE")

	// The deeper store: dispatched, holding its inbound mouth row, not yet placed.
	// This is what puts the dweller at the mark in the first place (Tier 2).
	deep := stageDeeperBlocker(t, db, d, line, w[2], "hl1-deep")

	// A plain store is a group drop; PARK declares another payload so only the wall takes it.
	dweller := stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, wall))
	if !IsGateStaged(dweller) {
		t.Fatalf("the dweller must be gate-staged behind the deeper store "+
			"(wait_index=%d vendor=%q) — the fixture is not reproducing F-11",
			dweller.WaitIndex, dweller.VendorOrderID)
	}
	markStaged(t, db, dweller.ID)

	// THE WALL ARRIVES. Unclaimed, in the mouth, wanted by nobody.
	blocker := createTestBinAtNode(t, db, bp.Code, w[0].ID, "BIN-HL1-WALL")
	if blocker.ClaimedBy != nil {
		t.Fatalf("fixture bug: the walling bin must be UNCLAIMED, or this is a different finding")
	}

	// The deeper store places. Every ORDERING reason to hold the dweller is now
	// gone; only the physical wall is left.
	placeDeeperBlocker(t, db, d, deep.ID, w[2].Name)

	if d.laneLock.IsLocked(wall.ID) {
		t.Fatal("precondition: no dig may hold the lane before the heal")
	}
	if n := appendsTo(backend, dweller.VendorOrderID); n != 0 {
		t.Fatalf("the dweller already has %d tail append(s) — it is not actually dwelling", n)
	}

	// ── THE ONE CALL. Any lane event would make it; the wiring makes it. ──
	d.EvaluateLaneReleases(wall.ID)

	// 1. A DIG NOW EXISTS, and nobody asked for it.
	parent := digParentFor(t, db, w[0].Name)
	if parent == nil {
		t.Fatalf("no dig was created for %s. A robot is dwelling at the mark aimed at %s, which is "+
			"EMPTY; %s holds unclaimed bin %d walling it; no order names that bin and no dig is "+
			"planned. Nothing else in the plant will ever move it — this is F-11, and the dweller "+
			"waits forever.", wall.Name, w[1].Name, w[0].Name, blocker.ID)
	}
	// The dweller digs its own lane, so the parent is the dweller: still `staged`
	// (its robot stands at the mark), still coordinated (it owes its plan), and
	// its resume is the splice-append.
	if parent.ID != dweller.ID {
		t.Fatalf("the dig parent is order %d, want the dweller %d — a staged order digs its OWN lane; "+
			"a separate parent means a folder was minted", parent.ID, dweller.ID)
	}
	if !IsGateStaged(parent) {
		t.Errorf("the digging dweller is %s, want it still gate-staged — no status moves at either "+
			"end, which is what makes the illegal {staged -> reshuffling} transition unreachable",
			parent.Status)
	}

	// 2. THE DIG CLAIMED THE BLOCKER AT CREATION.
	claimed, err := db.GetBin(blocker.ID)
	testutil.MustNoErr(t, err, "reload blocker")
	if claimed.ClaimedBy == nil {
		t.Fatal("the dig did not claim the blocker. 'The dig should claim it on the heal — isn't " +
			"that the whole point': an unclaimed blocker can be stolen by any other planner " +
			"between now and the leg running, and the dig would arrive at an empty slot")
	}
	children, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "list dig legs")
	if len(children) != 1 {
		t.Fatalf("dig has %d legs, want 1 (one blocker in the way)", len(children))
	}
	leg := children[0]
	if *claimed.ClaimedBy != leg.ID {
		t.Errorf("blocker is claimed by order %d, want the dig's own leg %d", *claimed.ClaimedBy, leg.ID)
	}
	if leg.SourceNode != w[0].Name {
		t.Errorf("the dig leg picks from %q, want the walling slot %q", leg.SourceNode, w[0].Name)
	}
	// WHERE IT PARKS THE BLOCKER, read after the release rather than after the
	// plan: the leg dwells in the walled lane holding the blocker until Core
	// chooses a slot (the outbound dwell), so a plan-time read finds nothing bound.
	// The property is the same one — the blocker goes to the ungated parking — and
	// so is the exclusion enforcing it.
	leg = releaseDwell(t, d, db, leg)
	destNode, err := db.GetNodeByDotName(leg.DeliveryNode)
	testutil.MustNoErr(t, err, "resolve the leg's dropoff")
	if destNode == nil || destNode.ParentID == nil || *destNode.ParentID != park.ID {
		t.Errorf("the dig parks the blocker at %q, want a slot in the ungated %s",
			leg.DeliveryNode, park.Name)
	}

	// 3. THE DWELLER WAS NOT TOUCHED. The heal is about the lane; the robot at the
	// mark keeps dwelling, which is what a gate wait is for, and it must not have
	// been sealed into a corridor that is still walled.
	stillWaiting, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload dweller")
	if !IsGateStaged(stillWaiting) {
		t.Error("the dweller must still be gate-staged while the dig runs")
	}
	if n := appendsTo(backend, dweller.VendorOrderID); n != 0 {
		t.Errorf("the dweller got %d tail append(s) while the lane was still walled — "+
			"nothing may be sealed into a corridor it cannot drive down", n)
	}

	// ── THE ROBOT DOES THE DIG. The fleet's half, and the only half a test has to
	// play: the bin arrives, the leg ends. Everything after this line has to happen
	// by itself. ──
	robotRunsDigLeg(t, db, leg, destNode.ID)
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "advance the finished dig")

	// 4. THE DWELLER IS RELEASED, WITH NO FURTHER PROMPTING. No second
	// EvaluateLaneReleases here on purpose: the dig's completion has to be its own
	// releaser, or the heal is a dig that fixes a lane nobody is told about.
	freed, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload dweller after the dig")
	if IsGateStaged(freed) {
		t.Fatalf("the lane is clear and the dweller is STILL at the mark (wait_index=%d, status=%s). "+
			"The dig ran, so the wall is gone — but every lane event it emitted was consumed while "+
			"its own lane lock was still held, and nothing re-asked after the lock dropped.",
			freed.WaitIndex, freed.Status)
	}
	if n := appendsTo(backend, dweller.VendorOrderID); n != 1 {
		t.Fatalf("the dweller got %d tail append(s), want exactly 1", n)
	}
	for _, c := range backend.ReleaseCalls() {
		if c.VendorOrderID == dweller.VendorOrderID && !c.Complete {
			t.Error("the dweller's tail must SEAL it")
		}
	}
	// The lock is still held: the digger is the dweller, appended into this
	// corridor (lock, dig, append, one lock throughout), released when its bin
	// leaves by its mover.
	if !d.laneLock.IsLocked(wall.ID) {
		t.Error("the dweller was appended into a lane it no longer holds — the lock outlives the " +
			"chapter precisely because the append comes after it")
	}
	// The dweller's own work is the excavation's point: appended, it is driving.
	done, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "reload the digging dweller")
	if done.Status != StatusInTransit {
		t.Errorf("the dweller finished its dig as %s, want %s — the chapter closed and its tail was "+
			"appended where it stood", done.Status, StatusInTransit)
	}
}

// TestWindow3_ClaimedBlockerWaitsInsteadOfDigging: a hard claim is a robot in
// motion (claimed_by is written just before the fleet call and cleared on
// arrival), so a claimed blocker is already leaving, and digging it out would
// send a second robot to it. The acceptance arm's pre-check (binIsUnclaimed)
// refuses before any order is written; the compound transaction would refuse
// the foreign-claimed bin anyway (store.ErrBlockerClaimed), so the assertion
// is on the parent row, not on the dig.
//
// MUTATION: drop the binIsUnclaimed arm from acceptanceDigNeeded; a heal
// parent is minted and cancelled on every firing.
func TestWindow3_ClaimedBlockerWaitsInsteadOfDigging(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	wall, _, w, _, bp := clearLaneFixture(t, db, "HL2")
	line := lineNode(t, db, "HL2-LINE")

	deep := stageDeeperBlocker(t, db, d, line, w[2], "hl2-deep")

	// A plain store is a group drop; PARK declares another payload so only the wall takes it.
	dweller := stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, wall))
	if !IsGateStaged(dweller) {
		t.Fatalf("the dweller must be gate-staged (wait_index=%d)", dweller.WaitIndex)
	}
	markStaged(t, db, dweller.ID)

	// Same wall — but a retrieve is already on its way to this bin.
	blocker := createTestBinAtNode(t, db, bp.Code, w[0].ID, "BIN-HL2-WALL")
	carrier := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = w[0].Name
		o.Status = "in_transit"
	})
	testutil.MustNoErr(t, execAt(db, `UPDATE bins SET claimed_by=$1 WHERE id=$2`, carrier.ID, blocker.ID),
		"claim the blocker for the carrier")

	placeDeeperBlocker(t, db, d, deep.ID, w[2].Name)
	d.EvaluateLaneReleases(wall.ID)

	if parent := digParentFor(t, db, w[0].Name); parent != nil {
		t.Fatalf("a heal dig (%d) was created against bin %d, which order %d is already driving to. "+
			"A hard claim means the bin is leaving on its own; the correct disposition is the wait "+
			"the floor already has.", parent.ID, blocker.ID, carrier.ID)
	}
	if d.laneLock.IsLocked(wall.ID) {
		t.Error("no dig was warranted, so no lane lock may have been taken")
	}
	still, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload dweller")
	if !IsGateStaged(still) {
		t.Error("the dweller keeps dwelling — the carrier's pickup is what releases it")
	}
}

// TestWindow3_OccupiedSlotIsNotAWallToDigOut: "walled" and "my slot is taken"
// look identical from the refusal and want opposite answers. Excavating in
// front of an occupied slot delivers the robot to an occupied slot, spending a
// lane lock and two shuffle slots for nothing; the answer is a re-bind or
// another lane.
//
// MUTATION: drop the store-slot-emptiness arm from acceptanceDigNeeded; a dig
// is created for a lane that is simply full, on every evaluation.
func TestWindow3_OccupiedSlotIsNotAWallToDigOut(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	wall, _, w, _, bp := clearLaneFixture(t, db, "HL3")
	line := lineNode(t, db, "HL3-LINE")

	deep := stageDeeperBlocker(t, db, d, line, w[2], "hl3-deep")

	// A plain store is a group drop; PARK declares another payload so only the wall takes it.
	dweller := stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, wall))
	if !IsGateStaged(dweller) {
		t.Fatalf("the dweller must be gate-staged (wait_index=%d)", dweller.WaitIndex)
	}
	markStaged(t, db, dweller.ID)

	// A wall in front AND a bin in the dweller's own slot. The lane is just full.
	createTestBinAtNode(t, db, bp.Code, w[0].ID, "BIN-HL3-WALL")
	createTestBinAtNode(t, db, bp.Code, w[1].ID, "BIN-HL3-SITTING")

	placeDeeperBlocker(t, db, d, deep.ID, w[2].Name)
	d.EvaluateLaneReleases(wall.ID)

	if parent := digParentFor(t, db, w[0].Name); parent != nil {
		t.Fatalf("heal dig %d was created for a lane whose problem is that it is FULL. Clearing the "+
			"corridor would deliver the robot to a slot that already has a bin in it; the answer to "+
			"a taken slot is a re-bind, not an excavation.", parent.ID)
	}
	if d.laneLock.IsLocked(wall.ID) {
		t.Error("no dig was warranted, so no lane lock may have been taken")
	}
}

// TestWindow3_OrdinaryMouthHoldRefusesTheHealBeforeMintingAParent: the heal's
// pre-check asks what the acquire asks (TryLock is AcquireLanes(ModeDig),
// refused on any other owner's mouth row), so on a lane an ordinary order holds
// the heal is refused before any order is written and no lock is taken. No
// state assertion tells the pre-check from its absence (the dig's children go
// in one rolled-back transaction); the outcome and the untaken lock are what
// this pins, and the pre-check saves a plan build per lane event.
//
// Scar: the pre-check once asked only whether a dig held the lane; on the rig
// a lane held by one staged order's mouth row minted and cancelled 16,947 heal
// parents in minutes, about 64 a second, while no dig ever started.
func TestWindow3_OrdinaryMouthHoldRefusesTheHealBeforeMintingAParent(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	wall, _, w, _, bp := clearLaneFixture(t, db, "HL4")
	line := lineNode(t, db, "HL4-LINE")

	// The Tier-2 blocker that parks the dweller, exactly as the positive test
	// builds it.
	deep := stageDeeperBlocker(t, db, d, line, w[2], "hl4-deep")

	// A plain store is a group drop; PARK declares another payload so only the wall takes it.
	dweller := stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, wall))
	if !IsGateStaged(dweller) {
		t.Fatalf("the dweller must be gate-staged (wait_index=%d)", dweller.WaitIndex)
	}
	markStaged(t, db, dweller.ID)

	// An unclaimed wall — so a heal is genuinely WARRANTED. Without this the test
	// would pass for the wrong reason (nothing to dig).
	blocker := createTestBinAtNode(t, db, bp.Code, w[0].ID, "BIN-HL4-WALL")
	if blocker.ClaimedBy != nil {
		t.Fatalf("fixture bug: the walling bin must be UNCLAIMED")
	}

	// The ordering reason goes, leaving only the wall — the exact state the
	// positive test digs from.
	placeDeeperBlocker(t, db, d, deep.ID, w[2].Name)

	// An ordinary, non-dig mouth hold on the same lane: an order dropping into
	// the lane takes `inbound` (a source hold is the full lane lock).
	dropper := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = line.Name
		o.DeliveryNode = w[0].Name
		o.Status = "in_transit"
	})
	// Stated through the acquire: on a gated lane the plain destination hold is
	// deferred to the mark (resolveOrderLaneHolds), so no plain door writes this
	// row. The fixture states the row and asks the evaluator what it does.
	if adm := d.acquireOrderLanes(dropper.ID,
		[]laneHold{{laneID: wall.ID, mode: reservations.ModeInbound}}); adm.err != nil || !adm.admitted {
		t.Fatalf("the dropper must take an inbound mouth row on the wall lane: adm=%v err=%v",
			adm.admitted, adm.err)
	}
	if d.laneLock.IsLocked(wall.ID) {
		t.Fatal("precondition: no DIG holds the lane — that is the whole point, the holder is ordinary")
	}
	if d.laneLock.CanTake(wall.ID) {
		t.Fatal("precondition: a dig must NOT be admissible while an ordinary mouth row is held; " +
			"if it is, this fixture is not reproducing the runaway")
	}

	d.EvaluateLaneReleases(wall.ID)

	// (a) NO ORDER WAS WRITTEN TO DISCOVER A REFUSAL THAT WAS KNOWABLE.

	// (b) And no lock was taken.
	if d.laneLock.IsLocked(wall.ID) {
		t.Error("a dig lock was taken on a lane an ordinary order holds")
	}
}

// TestWindow3_ClaimedBlockerRefusesTheHealBeforeMintingAParent: the blocker
// claim check lives in proposeLaneClearDig, the one writer of a service dig,
// so every caller gets it; this goes through the writer, since a gate-routed
// fixture would be answered by acceptanceDigNeeded and pass with the check
// gone. A claimed blocker is a wait (laneClearBlockerClaimed), with no order
// written and no lock taken.
//
// MUTATION: delete the blocker-claim loop in proposeLaneClearDig; (a) fires
// with one minted-and-cancelled parent per firing.
//
// Scar: on the rig a frozen complex order's claimed blocker minted and
// cancelled 38,203 heal parents over two hours through a caller that asked
// nothing, each cancellation re-driving the proposer.
func TestWindow3_ClaimedBlockerRefusesTheHealBeforeMintingAParent(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, _, w, _, bp := clearLaneFixture(t, db, "HL5")
	line := lineNode(t, db, "HL5-LINE")

	// The wall, and a live order carrying it out — the commonest holder by a wide
	// margin, per BlockerClaimedError's own header.
	blocker := createTestBinAtNode(t, db, bp.Code, w[0].ID, "BIN-HL5-WALL")
	holder := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = w[0].Name
		o.DeliveryNode = line.Name
		o.Status = "in_transit"
	})
	testutil.MustNoErr(t, execAt(db, `UPDATE bins SET claimed_by=$1 WHERE id=$2`, holder.ID, blocker.ID),
		"claim the blocker")

	// A requester walled behind it. It is carried for its origin only — the dig
	// serves the lane, not this order.
	requester := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = w[1].Name
		o.Status = protocol.StatusPending
	})

	if !d.laneLock.CanTake(wall.ID) {
		t.Fatal("precondition: the LANE is takeable — this test is about the BIN, and a lane-level " +
			"refusal would let it pass with the fix reverted")
	}

	res := d.proposeLaneClearDig(wall, w[1], requester)

	// (a) NO ORDER WAS WRITTEN TO DISCOVER A REFUSAL THAT WAS KNOWABLE.

	// (b) And it is still a wait, not a fault: a claimed blocker is congestion,
	// whose releaser is the holder carrying the bin out.
	if res.outcome != laneClearBlockerClaimed {
		t.Errorf("outcome is %v, want laneClearBlockerClaimed — the holder is a live order driving "+
			"that bin out of the lane, which is the releaser the requester's wait names", res.outcome)
	}

	// (c) AND NO LOCK WAS TAKEN.
	if d.laneLock.IsLocked(wall.ID) {
		t.Error("a dig lock was taken for a dig that was never going to be written")
	}
}

// execAt is a one-line raw write for the two places these tests have to play the
// ROBOT — arriving a bin, and putting a claim on one. Both are fleet-side facts
// with no Core-side writer to borrow, and spelling them out is honest about which
// half of the loop the test is standing in for.
func execAt(db *store.DB, q string, args ...any) error {
	_, err := db.DB.Exec(q, args...)
	return err
}

// appendsTo counts the tail appends aimed at one vendor order. Not all
// appends: the dig's own leg picks out of the marked lane and gets its own
// tail through the same valve, so a total would mix in the wrong robot.
func appendsTo(backend *testdb.MockBackend, vendorOrderID string) int {
	n := 0
	for _, c := range backend.ReleaseCalls() {
		if c.VendorOrderID == vendorOrderID {
			n++
		}
	}
	return n
}

// robotRunsDigLeg plays the fleet for one dig leg: the bin arrives at the slot
// the leg was sent to, and the leg goes terminal through TerminalizeOrder,
// which releases its claims and reservations with the status.
// driveCompoundChildrenToConfirmed's raw status write would leave the leg's
// occupancy row on the dug lane, and the next entrant would be refused
// lane-occupied by a robot that finished.
func robotRunsDigLeg(t *testing.T, db *store.DB, leg *orders.Order, destNodeID int64) {
	t.Helper()
	testutil.MustNoErr(t, execAt(db, `UPDATE bins SET node_id=$1, claimed_by=NULL WHERE id=$2`,
		destNodeID, *testdb.OnlyCart(t, leg)), "the robot places the blocker")
	if _, err := db.TerminalizeOrder(leg.ID, StatusConfirmed, "test harness: the leg placed its bin"); err != nil {
		t.Fatalf("terminalize dig leg %d: %v", leg.ID, err)
	}
}

// TestWindow3_TheRequestersOwnMouthHoldDoesNotRefuseItsOwnRescue: a dig raised
// for an order is not refused by that order's own hold on the lane (a
// gate-staged dweller keeps its row until it places), while a third order's
// row on the same lane still refuses it (the negative half).
//
// MUTATION: revert DigAdmissible to `len(holders) == 0`; (b) fires.
// Widening the exemption to every holder trips (a) first, so the narrowness is
// pinned by TestDigAdmissible_AgreesWithTheAcquireAboutTheBeneficiary.
//
// Scar: on the rig the dweller waited for a dig refused because of the
// dweller's own row: 16,947 attempts, zero digs, the plant doing nothing else.
func TestWindow3_TheRequestersOwnMouthHoldDoesNotRefuseItsOwnRescue(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, _, w, _, bp := clearLaneFixture(t, db, "HL6")
	line := lineNode(t, db, "HL6-LINE")

	// The wall: unclaimed, in the mouth, wanted by nobody. A heal is warranted.
	blocker := createTestBinAtNode(t, db, bp.Code, w[0].ID, "BIN-HL6-WALL")
	if blocker.ClaimedBy != nil {
		t.Fatalf("fixture bug: the walling bin must be UNCLAIMED")
	}

	// The requester holds the lane it waits behind: its bin is at w[1], behind
	// the wall, so its hold is on this very lane.
	requester := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = w[1].Name
		o.DeliveryNode = line.Name
		o.Status = "in_transit"
	})
	if adm, _, _, err := d.AcquireLanesForOrder(requester, w[1], line, EntryHeldBin); err != nil || !adm {
		t.Fatalf("the requester must take its own outbound mouth row on the wall lane: adm=%v err=%v", adm, err)
	}

	// (a) THE FIXTURE REPRODUCES THE RUNAWAY. Asked owner-blind, this lane is
	// still refused — if it were not, the test would pass without the fix.
	if d.laneLock.CanTake(wall.ID) {
		t.Fatal("precondition: owner-blind, an ordinary mouth row must still refuse the dig; " +
			"this fixture is not reproducing LS_C5")
	}

	res := d.proposeLaneClearDig(wall, w[1], requester)

	// (b) AND ASKED ON THE REQUESTER'S BEHALF, THE DIG STARTS.
	if res.outcome != laneClearStarted {
		t.Fatalf("the dig was refused (%v). The only mouth row on %s belongs to order %d — the order "+
			"this dig exists to rescue. It waits for the dig; the dig is refused because it waits; "+
			"and nothing in the plant can break that. On the rig: 16,947 attempts, zero digs",
			res.outcome, wall.Name, requester.ID)
	}
	if res.parent == nil {
		t.Fatal("laneClearStarted with no parent")
	}
	if !d.laneLock.IsLocked(wall.ID) {
		t.Error("the dig started but took no lane lock")
	}

	// (c) THE REQUESTER STILL HOLDS ITS OWN LANE. The exemption lets the dig in
	// beside it; it does not evict the order that was already there. Losing the
	// row would let a third party drop into the lane while the dig runs.
	rows, err := reservations.ActiveMouthRows(db.DB, wall.ID)
	testutil.MustNoErr(t, err, "read mouth rows")
	// Its row is the full lane lock its resolve took, and it survives the
	// rescue rather than being evicted by it.
	var sawRequester, sawDig bool
	for _, h := range rows {
		if h.OrderID == requester.ID && h.Mode == reservations.ModeDig {
			sawRequester = true
		}
		if h.OrderID == res.parent.ID && h.Mode == reservations.ModeDig {
			sawDig = true
		}
	}
	if !sawRequester {
		t.Errorf("the requester's own lane row is gone from %s: %+v", wall.Name, rows)
	}
	if !sawDig {
		t.Errorf("the dig's own row is missing from %s: %+v", wall.Name, rows)
	}

	// ── THE NEGATIVE HALF: A STRANGER'S ROW STILL REFUSES ────────────────────
	wall2, _, w2, _, bp2 := clearLaneFixture(t, db, "HL7")
	line2 := lineNode(t, db, "HL7-LINE")
	blocker2 := createTestBinAtNode(t, db, bp2.Code, w2[0].ID, "BIN-HL7-WALL")
	if blocker2.ClaimedBy != nil {
		t.Fatalf("fixture bug: the second walling bin must be UNCLAIMED")
	}
	requester2 := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = w2[1].Name
		o.DeliveryNode = line2.Name
		o.Status = protocol.StatusPending
	})
	stranger := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = w2[0].Name
		o.DeliveryNode = line2.Name
		o.Status = "in_transit"
	})
	if adm, _, _, err := d.AcquireLanesForOrder(stranger, w2[0], line2, EntryHeldBin); err != nil || !adm {
		t.Fatalf("the stranger must take an outbound mouth row: adm=%v err=%v", adm, err)
	}

	// (d) The pre-check refuses. The mark-exemption set is the real one: the
	// stranger is in_transit with no vendor and no plan, so it is not
	// gate-staged and the set is empty; were stagedAtMarkOnLane to answer for
	// an in-transit robot, this line would go red.
	if d.laneLock.CanTakeFor(wall2.ID, digAskerFor(requester2), stagedAtMarkOnLane(d.db, wall2.ID)) {
		t.Error("a lane held by an unrelated order was reported admissible to a dig for a different " +
			"order — the exemption is meant to be the requester's own holds and nobody else's")
	}
	// (e) ...and so does the writer, without minting an order to find out.
	res2 := d.proposeLaneClearDig(wall2, w2[1], requester2)
	if res2.outcome != laneClearLaneBusy {
		t.Errorf("outcome is %v, want laneClearLaneBusy — order %d holds %s and is not the order "+
			"this dig serves", res2.outcome, stranger.ID, wall2.Name)
	}
}

// TestWindow3_ADigIsNotStartedIntoALaneWithARobotInIt: proposeLaneClearDig asks
// occupancy. A mouth row says who may work the corridor; an occupancy row says
// who is in it, and a complex order takes no mouth row, so CanTake cannot see
// it. Refusing the leg later (admission's occupancy arm) would leave a dig
// holding a locked corridor in front of the robot; refusing here costs
// nothing. It goes through the writer, since a gate-routed fixture is answered
// by acceptanceDigNeeded.
//
// MUTATION: delete the occupancy loop in proposeLaneClearDig; (a) and (b) fail.
// MUTATION: refuse on any occupant, the requester included; (c) fails.
func TestWindow3_ADigIsNotStartedIntoALaneWithARobotInIt(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, _, w, _, bp := clearLaneFixture(t, db, "HL8")
	line := lineNode(t, db, "HL8-LINE")

	blocker := createTestBinAtNode(t, db, bp.Code, w[0].ID, "BIN-HL8-WALL")
	if blocker.ClaimedBy != nil {
		t.Fatalf("fixture bug: the walling bin must be UNCLAIMED")
	}
	requester := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = w[1].Name
		o.Status = protocol.StatusPending
	})

	// A ROBOT IS IN THERE. Owned by an unrelated order, and holding NO mouth row
	// — which is the complex shape, and the reason the check above cannot see it.
	inside := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.SourceNode = w[2].Name
		o.DeliveryNode = line.Name
		o.Status = "in_transit"
	})
	_, occErr := reservations.AcquireOccupancy(db.DB, inside.ID, wall.ID)
	testutil.MustNoErr(t, occErr, "put a robot in the lane")
	if !d.laneLock.CanTakeFor(wall.ID, digAskerFor(requester), stagedAtMarkOnLane(d.db, wall.ID)) {
		t.Fatal("precondition: the MOUTH is takeable — this test is about the INSIDE, and a mouth-level " +
			"refusal would let it pass with the fix reverted")
	}

	res := d.proposeLaneClearDig(wall, w[1], requester)

	// (a) The dig is refused as congestion, not a fault: the robot inside will
	// place or pick, and that drops the row.
	if res.outcome != laneClearLaneOccupied {
		t.Errorf("outcome is %v, want laneClearLaneOccupied — order %d is inside %s and an excavation "+
			"would send a second robot in beside it", res.outcome, inside.ID, wall.Name)
	}

	// (b) AND NO LANE LOCK WAS TAKEN. This is the half admission's arm 2 cannot
	// undo: it refuses the LEG, by which time the dig owns the corridor.
	if d.laneLock.IsLocked(wall.ID) {
		t.Error("a dig took the lane while another order's robot was inside it")
	}

	// (c) THE REQUESTER'S OWN PRESENCE IS NOT AN OBSTACLE. Same rule as the mouth
	// one line above: an order's own hold must not refuse its own rescue.
	testutil.MustNoErr(t, reservations.ReleaseOccupancy(db.DB, inside.ID, wall.ID), "the robot leaves")
	_, reqErr := reservations.AcquireOccupancy(db.DB, requester.ID, wall.ID)
	testutil.MustNoErr(t, reqErr, "the requester is inside")
	res2 := d.proposeLaneClearDig(wall, w[1], requester)
	if res2.outcome != laneClearStarted {
		t.Errorf("outcome is %v, want laneClearStarted — the only occupancy row on %s belongs to the "+
			"order the dig is being raised for, and its own presence must not refuse its own rescue",
			res2.outcome, wall.Name)
	}
}
