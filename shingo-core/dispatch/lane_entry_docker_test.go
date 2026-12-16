//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/dispatch/plan"
	"shingocore/internal/testdb"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// TestLaneEntryTiers_ParksDeeperPending: a shallow store parks behind a deeper
// active cross-origin store in the same lane, against real rows. It runs with a
// bare delivery_node and with a dot-qualified one ("LANE.SLOT"), because a
// dotted row invisible to the active-set query would let the gate admit
// silently. Both park.
func TestLaneEntryTiers_ParksDeeperPending(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	check := func(prefix string, deliveryFor func(lane, slot string) string) {
		_, laneID, s0 := gatedLane(t, db, prefix, prefix+"-WAIT") // S0 depth0, S1 depth1, gated by its mark
		laneNode, err := db.GetNode(laneID)
		if err != nil {
			t.Fatalf("[%s] get lane: %v", prefix, err)
		}
		slots, err := db.ListLaneSlots(laneID)
		if err != nil {
			t.Fatalf("[%s] list slots: %v", prefix, err)
		}
		var s1 *nodes.Node
		for _, s := range slots {
			dptRaw, err := db.GetSlotDepth(s.ID)
			if dpt := testutil.Must(t, dptRaw, err, "db.GetSlotDepth(s.ID)"); dpt == 1 {
				s1 = s
			}
		}
		if s1 == nil {
			t.Fatalf("[%s] fixture should have a depth-1 slot", prefix)
		}

		// A shallow store queued for S0, and a deeper store active in S1 (its
		// delivery_node written in the format under test). Different origins: both
		// resolve to no style claim → cross-origin (Tier 2).
		shallow := testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.DeliveryNode = s0.Name
			o.Status = "queued"
		})
		deep := testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.DeliveryNode = deliveryFor(laneNode.Name, s1.Name)
			o.Status = "in_transit"
		})
		// Never sent to the fleet (no vendor order), so it walls the lane only
		// through the slot it holds: a plan alone is not a presence.
		testutil.MustNoErr(t, db.ReserveSlot(s1.ID, deep.ID), "the deeper store holds its slot")

		v, err := d.laneEntryCause(laneNode, shallow, s0)
		if err != nil || v.Admitted() || v.Cause() != CauseLaneDeeperPending {
			t.Fatalf("[%s] deep active: admitted=%v cause=%q err=%v, want refused with %q", prefix, v.Admitted(), v.Cause(), err, CauseLaneDeeperPending)
		}
	}

	check("TEBARE", func(lane, slot string) string { return slot })             // bare delivery_node
	check("TEDOT", func(lane, slot string) string { return lane + "." + slot }) // dot-qualified
}

// TestLaneEntry_DwellingCandidateStillBlocks: a gate-staged order standing at a
// mark with its bin on the deck has not placed, and still walls a shallower
// entrant: stillComingToLane counts it (IsGateStaged and its wait names this
// lane), though it is dispatched, holds no inbound mouth row and is not in the
// corridor. The dweller is real (dispatched through the valve, refused entry,
// parked at its mark with a lane wait in its own plan), since a hand-built row
// could assert a shape the plant cannot produce.
//
// MUTATION: delete the `IsGateStaged(o) && gateWaitLane(o) == laneID` case from
// stillComingToLane; the shallow store is admitted with no cause.
func TestLaneEntry_DwellingCandidateStillBlocks(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, _, w, _, _ := clearLaneFixture(t, db, "DWBLK")
	line := lineNode(t, db, "DWBLK-LINE")

	// A REAL DWELLER at the deep slot: parked behind a deeper-still blocker, then
	// left standing at the mark when that blocker places. Its bin is on the deck
	// and its lane wait is un-appended.
	deeper := stageDeeperBlocker(t, db, d, line, w[2], "dwblk-deeper")
	// A plain store is a group drop; the sibling lane declares another payload so only this lane takes it.
	dweller := stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, wall))
	if !IsGateStaged(dweller) {
		t.Fatalf("fixture: the dweller must be gate-staged (wait_index=%d vendor=%q)",
			dweller.WaitIndex, dweller.VendorOrderID)
	}
	markStaged(t, db, dweller.ID)
	placeDeeperBlocker(t, db, d, deeper.ID, w[2].Name)

	// It is dispatched, holds no inbound mouth row, and is not in the corridor:
	// the three facts a placed order also shows.
	reloaded, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload dweller")
	if reloaded.VendorOrderID == "" {
		t.Fatal("fixture: the dweller must be dispatched, or the not-dispatched arm carries this " +
			"test and it proves nothing about dwelling")
	}
	rows, err := reservations.ActiveMouthRows(db.DB, wall.ID)
	testutil.MustNoErr(t, err, "read mouth rows")
	for _, r := range rows {
		if r.OrderID == dweller.ID && r.Mode == reservations.ModeInbound {
			t.Fatal("fixture: the dweller must hold NO inbound mouth row — if it does, the row arm " +
				"carries this test and the gate-staged arm is untested")
		}
	}
	occupants, err := reservations.OccupantsOf(db.DB, wall.ID)
	testutil.MustNoErr(t, err, "read occupancy")
	for _, id := range occupants {
		if id == dweller.ID {
			t.Fatal("fixture: the dweller must NOT hold lane occupancy — it is outside the corridor, " +
				"which is what dwelling means")
		}
	}

	// THE CLAIM: a SHALLOWER store is refused, deepest-first, because the dweller
	// is still coming.
	shallow := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = w[0].Name
		o.Status = "queued"
	})
	laneNode, err := db.GetNode(wall.ID)
	testutil.MustNoErr(t, err, "reload lane")

	v, err := d.laneEntryCause(laneNode, shallow, w[0])
	testutil.MustNoErr(t, err, "classify the shallow entrant")
	if v.Admitted() {
		t.Fatalf("the shallow store was ADMITTED while a robot dwells at the mark holding a bin for "+
			"%s — it would drive in ahead of the dweller and seal its slot in. That is the latent "+
			"defect the release pass header named", w[1].Name)
	}
	if v.Cause() != CauseLaneDeeperPending {
		t.Errorf("cause = %q, want %q — a dweller is a deeper store that has not placed, and the "+
			"row an engineer reads has to say so", v.Cause(), CauseLaneDeeperPending)
	}
}

// TestOwnDig_TheDiggerIsNotHeldBehindAStoreItsRowExcludes: a store whose own
// dig row holds the lane is not asked the ordering tiers there. A deeper store
// still coming to the lane would hold it (deepest first), and that store is
// refused the lane by the digger's row: asked both, each waits on the other for
// good, and the dug lane is never used.
func TestOwnDig_TheDiggerIsNotHeldBehindAStoreItsRowExcludes(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	wall, _, w, _, _ := clearLaneFixture(t, db, "DIGTR")
	line := lineNode(t, db, "DIGTR-LINE")
	// The deeper store parks at the mark behind a deeper-still one, which then
	// places: it is gate-staged, outside the corridor, still coming.
	blocker := stageDeeperBlocker(t, db, d, line, w[2], "digtr-blocker")
	deeper := stageGatedStore(t, db, d, line, w[1], onlyItsLaneTakes(t, db, wall))
	markStaged(t, db, deeper.ID)
	placeDeeperBlocker(t, db, d, blocker.ID, w[2].Name)
	digger := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "digtr-digger"
		o.DeliveryNode = w[0].Name
		o.Status = protocol.StatusStaged
	})
	if !d.laneLock.TryLock(wall.ID, digger.ID) {
		t.Fatal("fixture: the digger's dig row on the lane was not taken")
	}
	lane, err := db.GetNode(wall.ID)
	testutil.MustNoErr(t, err, "reload the lane")
	deeper, err = db.GetOrder(deeper.ID)
	testutil.MustNoErr(t, err, "reload the deeper store")

	if v, vErr := d.gateEntryVerdict(lane, deeper, w[1], false); vErr != nil || v.Admitted() || v.Cause() != CauseLaneDigActive {
		t.Fatalf("fixture: the deeper store must be refused the lane by the digger's row; admitted=%v cause=%q err=%v",
			v.Admitted(), v.Cause(), vErr)
	}
	v, err := d.gateEntryVerdict(lane, digger, w[0], false)
	testutil.MustNoErr(t, err, "the digger's verdict")
	if !v.Admitted() {
		t.Fatalf("the digger was refused its own dug lane (%s, behind order %d), which that order cannot "+
			"enter while the digger's row stands", v.Cause(), deeper.ID)
	}
}

// TestOwnDig_TheHoldersOwnStoresGoDeeperFirst: the stores a dig row lets into
// its lane are the holder's own, and they are still ordered among themselves.
// The holder stores to the mouth slot; a child of its own, still coming,
// stores deeper. The holder waits behind the child; the child goes first.
//
// MUTATION: return Admitted from gateEntryVerdict when the lane's dig row does
// not exclude the order (the skip this replaced); the holder is admitted in
// front of its own child's deeper slot.
func TestOwnDig_TheHoldersOwnStoresGoDeeperFirst(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	wall, _, w, _, _ := clearLaneFixture(t, db, "DIGOWN")
	holder := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "digown-holder"
		o.DeliveryNode = w[0].Name
		o.Status = protocol.StatusStaged
	})
	child := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "digown-child"
		o.ParentOrderID = &holder.ID
		o.DeliveryNode = w[1].Name
		o.Status = "queued"
	})
	// Never sent to the fleet: it is still coming through the slot it holds.
	testutil.MustNoErr(t, db.ReserveSlot(w[1].ID, child.ID), "the child holds its deeper slot")
	if !d.laneLock.TryLock(wall.ID, holder.ID) {
		t.Fatal("fixture: the holder's dig row on the lane was not taken")
	}
	lane, err := db.GetNode(wall.ID)
	testutil.MustNoErr(t, err, "reload the lane")

	v, err := d.gateEntryVerdict(lane, holder, w[0], false)
	testutil.MustNoErr(t, err, "the holder's verdict")
	if v.Admitted() || v.Cause() != CauseLaneDeeperPending || v.Blocker() != child.ID {
		t.Fatalf("the holder at %s: admitted=%v cause=%q behind order %d; want it held with %q behind its "+
			"own child %d, still coming to the deeper %s", w[0].Name, v.Admitted(), v.Cause(), v.Blocker(),
			CauseLaneDeeperPending, child.ID, w[1].Name)
	}
	v, err = d.gateEntryVerdict(lane, child, w[1], false)
	testutil.MustNoErr(t, err, "the child's verdict")
	if !v.Admitted() {
		t.Fatalf("the child at the deeper %s was refused (%s, behind order %d); want it let in first",
			w[1].Name, v.Cause(), v.Blocker())
	}
}

// TestOwnDig_ThePassReleasesTheDiggerIntoTheChoosersSlot: the narrowing through
// the group's pass. A gate-staged store walled at its mark digs its own lane, so
// the lane's dig row is an excavation in its name. A foreign store pencilled
// deeper waits at the mark under that row. At the chapter's close the pass asks
// the chooser and the lane: the foreign store is still coming, deeper, and the
// digger goes into the slot the chooser picked rather than wait on a store its
// own row keeps out, each waiting on the other for good.
//
// MUTATION: skip the ExcludedBy drop in stillComingToLane; the digger stays at
// its mark under lane-deeper-pending, behind the foreign store.
func TestOwnDig_ThePassReleasesTheDiggerIntoTheChoosersSlot(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)
	wall, _, _, _, bp := clearLaneFixture(t, db, "DIGPASS")
	deepenLane(t, db, wall.ID, wall.Name, 4)
	w := laneSlotsByDepth(t, db, wall.ID)
	line := lineNode(t, db, "DIGPASS-LINE")
	only := onlyItsLaneTakes(t, db, wall)

	// The digger's own dig, as TestWindow3_UnclaimedMouthBinIsDugOutWithNobodyAsking
	// raises it: at its mark for S1 behind a store bound for S3, walled by an
	// unclaimed bin at S0, one pass summons it. S2 is the foreign store's.
	deep := stageDeeperBlocker(t, db, d, line, w[3], "digpass-deep")
	digger := stageGatedStore(t, db, d, line, w[1], only)
	markStaged(t, db, digger.ID)
	createTestBinAtNode(t, db, bp.Code, w[0].ID, "BIN-DIGPASS-WALL")
	placeDeeperBlocker(t, db, d, deep.ID, w[3].Name)
	d.EvaluateLaneReleases(wall.ID)
	if dug := digParentFor(t, db, w[0].Name); dug == nil || dug.ID != digger.ID {
		t.Fatalf("fixture: the digger (order %d) must have summoned its own dig at %s; parent=%v",
			digger.ID, w[0].Name, dug)
	}
	if owner, err := d.laneLock.ExcavationOwner(wall.ID); err != nil || owner != digger.ID {
		t.Fatalf("fixture: %s's dig row must be the digger's excavation (a dig's row, not a source "+
			"hold); owner=%d err=%v", wall.Name, owner, err)
	}

	foreign := stageGatedStore(t, db, d, line, w[2], only)
	if !IsGateStaged(foreign) || gateWaitLane(foreign) != wall.ID ||
		foreign.QueueCause != string(CauseLaneDigActive) {
		t.Fatalf("fixture: the foreign store must wait at %s's mark under %q; staged=%v cause=%q",
			wall.Name, CauseLaneDigActive, IsGateStaged(foreign), foreign.QueueCause)
	}
	markStaged(t, db, foreign.ID)

	legs, err := db.ListChildOrders(digger.ID)
	testutil.MustNoErr(t, err, "list the dig's legs")
	if len(legs) != 1 {
		t.Fatalf("fixture: the dig has %d legs, want 1", len(legs))
	}
	leg := releaseDwell(t, d, db, legs[0])
	parked, err := db.GetNodeByDotName(leg.DeliveryNode)
	testutil.MustNoErr(t, err, "resolve the leg's parking")
	robotRunsDigLeg(t, db, leg, parked.ID)

	// The chooser's pick, asked as releaseStoreCandidate asks it, on the rows the
	// close's pass reads.
	group, err := db.GetNode(*wall.ParentID)
	testutil.MustNoErr(t, err, "read the group")
	cands, _, err := d.gateStagedForGroup(group.ID)
	testutil.MustNoErr(t, err, "read the group's waiters")
	var pick plan.DropChoice
	for _, c := range cands {
		if c.order.ID != digger.ID {
			continue
		}
		steps, ok := decodeSteps(c.order.StepsJSON)
		if !ok {
			t.Fatal("fixture: the digger's plan does not decode")
		}
		need := d.dropNeedFor(c.order, steps, c)
		need.Ranked = need.Lane == nil
		pick, err = d.pure.ChooseDrop(group, need)
		testutil.MustNoErr(t, err, "the chooser's answer for the digger")
	}
	if pick.Slot == nil || pick.LaneID != wall.ID {
		t.Fatalf("fixture: the chooser must pick a slot of %s, where the foreign store waits; got %+v",
			wall.Name, pick)
	}
	if depth, dErr := db.GetSlotDepth(pick.Slot.ID); dErr != nil || depth >= 2 {
		t.Fatalf("fixture: the chooser's %s must be shallower than the foreign store's %s; depth=%d err=%v",
			pick.Slot.Name, w[2].Name, depth, dErr)
	}

	testutil.MustNoErr(t, d.AdvanceCompoundOrder(digger.ID), "close the digger's chapter")

	after, err := db.GetOrder(digger.ID)
	testutil.MustNoErr(t, err, "reload the digger")
	if IsGateStaged(after) {
		t.Fatalf("the digger is still at its mark under %q (%q), its own dig row on %s: the tiers counted "+
			"order %d at the deeper %s, which that row keeps out. stillComingToLane must not count a "+
			"store the lane's dig row excludes", after.QueueCause, after.QueueReason, wall.Name,
			foreign.ID, w[2].Name)
	}
	bound, err := db.GetNodeByDotName(after.DeliveryNode)
	testutil.MustNoErr(t, err, "resolve the digger's drop")
	if bound == nil || bound.ID != pick.Slot.ID {
		t.Errorf("the digger went in at %q, want the chooser's %s", after.DeliveryNode, pick.Slot.Name)
	}
	if n := appendsTo(backend, digger.VendorOrderID); n != 1 {
		t.Errorf("the digger got %d tail append(s), want 1", n)
	}
}
