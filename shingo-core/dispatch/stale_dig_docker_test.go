//go:build docker

package dispatch

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingocore/dispatch/plan"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// A dig's plan is written once, and the lane does not hold still: dig A packs a
// blocker into lane B while B's own dig is mid-flight, and B's remaining leg
// meets a bin its plan does not hold, which nothing in B's compound will move.
// Reachability is the one refusal whose cause is a fact about the plan, not the
// moment (occupancy and a foreign dig clear when somebody leaves), so a walled
// leg dissolves the dig and the demand re-plans. The fixtures run leg 1 to
// completion first: while it is in flight its occupancy row refuses leg 2
// before reachability is asked, and that refusal self-clears.

// staleDigLane builds an ungated 4-deep lane in a group with parking beside it,
// and returns the lane plus its slots shallowest-first.
func staleDigLane(t *testing.T, db *store.DB, prefix string) (grp *nodes.Node, lane *nodes.Node, slots []*nodes.Node, bp *payloads.Payload) {
	t.Helper()
	grpType, err := db.GetNodeTypeByCode("NGRP")
	testutil.MustNoErr(t, err, "db.GetNodeTypeByCode(\"NGRP\")")
	lanType, err := db.GetNodeTypeByCode("LANE")
	testutil.MustNoErr(t, err, "db.GetNodeTypeByCode(\"LANE\")")

	bp = &payloads.Payload{Code: prefix + "-P"}
	testutil.MustNoErr(t, db.CreatePayload(bp), "create payload")

	grp = &nodes.Node{Name: prefix + "-GRP", NodeTypeID: &grpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")

	testdb.MarkGroup(t, db, grp.ID)
	lane = &nodes.Node{Name: prefix + "-LANE", NodeTypeID: &lanType.ID, ParentID: &grp.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(lane), "create lane")
	for d := 1; d <= 4; d++ {
		depth := d
		s := &nodes.Node{Name: fmt.Sprintf("%s-LANE-S%d", prefix, d), ParentID: &lane.ID, Enabled: true, Depth: &depth}
		testutil.MustNoErr(t, db.CreateNode(s), "create slot")
		slots = append(slots, s)
	}
	// Parking, well clear of the lane, so a dig is never refused for want of a
	// shuffle slot — the only refusal these tests want is reachability.
	for i := 1; i <= 4; i++ {
		p := &nodes.Node{Name: fmt.Sprintf("%s-PARK-%d", prefix, i), ParentID: &grp.ID, Enabled: true}
		testutil.MustNoErr(t, db.CreateNode(p), "create parking")
	}
	grpRaw, err := db.GetNode(grp.ID)
	grp = testutil.Must(t, grpRaw, err, "db.GetNode(grp.ID)")
	laneRaw, err := db.GetNode(lane.ID)
	lane = testutil.Must(t, laneRaw, err, "db.GetNode(lane.ID)")
	return grp, lane, slots, bp
}

// planStaleDigFixture sets a lane up as [empty, blocker, target], plans the dig
// against it, and then RUNS LEG 1 TO COMPLETION — the blocker lands in parking,
// the leg terminalizes, and its occupancy row goes with it.
//
// That is the state the stale case needs: the dig is live, holds its lane, and
// its next leg is one admission away from entering a corridor that is, for this
// instant, clear.
func planStaleDigFixture(t *testing.T, db *store.DB, d *Dispatcher, prefix string) (parent *orders.Order, lane *nodes.Node, slots []*nodes.Node, bp *payloads.Payload) {
	t.Helper()
	_, lane, slots, bp = staleDigLane(t, db, prefix)

	blocker := testdb.CreateBinAtNode(t, db, bp.Code, slots[1].ID, prefix+"-BLK")
	target := testdb.CreateBinAtNode(t, db, bp.Code, slots[2].ID, prefix+"-TGT")

	lineNode(t, db, prefix+"-LINE")
	parent = testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = prefix + "-parent"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.DeliveryNode = prefix + "-LINE"
		o.Status = protocol.StatusPending
	})

	if _, pe := d.planner.planBuriedReshuffle(parent, &BuriedError{Bin: target, Slot: slots[2], LaneID: lane.ID}); pe != nil {
		t.Fatalf("fixture: the dig must plan cleanly, got %s: %s", pe.Code, pe.Detail)
	}
	if !d.laneLock.IsLocked(lane.ID) {
		t.Fatal("fixture: the dig must hold its lane")
	}

	// Leg 1 does its job: the blocker leaves the lane for parking and the leg
	// terminalizes, which releases its occupancy (TerminalizeOrder,
	// reservations.ReleaseByOrder is kind-agnostic).
	legs, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "fixture: list legs")
	if len(legs) < 2 {
		t.Fatalf("fixture: the dig planned %d leg(s), want at least an unbury and a retrieve", len(legs))
	}
	first := legs[0]
	if first.VendorOrderID == "" {
		t.Fatalf("fixture: leg %d was never dispatched (queue_cause %q) — the lane was supposed to be "+
			"clear at plan time", first.ID, first.QueueCause)
	}
	testutil.MustNoErr(t, db.MoveBinClearingStaging(blocker.ID, parkingNodeID(t, db, prefix+"-PARK-1"), false),
		"fixture: leg 1 parks its blocker")
	_, err = db.TerminalizeOrder(first.ID, protocol.StatusConfirmed, "delivered")
	testutil.MustNoErr(t, err, "fixture: leg 1 completes")

	return parent, lane, slots, bp
}

// parkingNodeID resolves one of the group's parking nodes by name.
func parkingNodeID(t *testing.T, db *store.DB, name string) int64 {
	t.Helper()
	n, err := db.GetNodeByDotName(name)
	if err != nil || n == nil {
		t.Fatalf("resolve parking node %s: %v", name, err)
	}
	return n.ID
}

// TestStaleDig_UnclaimedObstruction_DissolvesAndReplans: the demand survives
// with no human: the walled dig dissolves (legs cancelled, lane released), the
// parent goes back to the acquiring set, and the re-plan includes the wall.
//
// MUTATION: make handleStaleDigLeg fall through to the ordinary setQueueReason
// hold instead of dissolving; the "back in the acquiring set" assertion fires.
func TestStaleDig_UnclaimedObstruction_DissolvesAndReplans(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	parent, lane, slots, bp := planStaleDigFixture(t, db, d, "SD-DISS")

	// Dig A packs into the mouth; nothing in this compound will move it, since
	// the blocker list was written before it existed.
	testdb.CreateBinAtNode(t, db, bp.Code, slots[0].ID, "SD-DISS-WALL")

	// Redrive one, as the lane-clearing event fires it: the leg is walled and
	// nobody is coming for the wall, so the dig dissolves (legs cancelled, lane
	// released). The parent is not transitioned here; see below.
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "redrive the walled compound")

	legs, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "list legs after dissolve")
	sawDissolveMarker := false
	for _, l := range legs {
		if !protocol.IsTerminal(l.Status) {
			t.Errorf("leg %d is %q — a dissolve cancels the whole remaining set, or the re-plan races "+
				"a robot still executing the old plan", l.ID, l.Status)
		}
		if l.Status == protocol.StatusCancelled {
			if l.ErrorDetail != reshuffleDissolveDetail {
				t.Errorf("leg %d cancelled with %q, want the dissolve marker — without it the terminal "+
					"arm reads this as a leg going wrong and fails the parent", l.ID, l.ErrorDetail)
			}
			sawDissolveMarker = true
		}
	}
	if !sawDissolveMarker {
		t.Fatal("no leg was cancelled — the dig was not dissolved, so the walled leg is still waiting " +
			"on a bin nothing will ever move")
	}

	// The lane is free: IsLocked is owner-blind, so a lock held past the dissolve
	// would park the re-plan on lane_locked with nothing alive to release it.
	if d.laneLock.IsLocked(lane.ID) {
		t.Fatal("the lane is still locked after the dissolve — planBuriedReshuffle refuses a locked " +
			"lane whoever holds it, including the parent about to re-plan, so this is the wedge rebuilt")
	}

	// Redrive two: what the engine's cancel wiring does on its own goroutine
	// (wiring.go, EventOrderCancelled → AdvanceCompoundOrder). It is a separate
	// call rather than part of the dissolve BECAUSE the parent transition fires
	// the synchronous scanner, and the dissolve is reachable from inside it.
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "the cancel wiring's re-drive")

	after, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "reload parent")
	if protocol.IsTerminal(after.Status) {
		t.Fatalf("parent is %q — the demand was terminated because its dig's plan went stale. "+
			"Nothing is wrong with the demand; the lane changed", after.Status)
	}
	if !protocol.IsAcquiring(after.Status) {
		t.Fatalf("parent is %q, want an acquiring status — `reshuffling` is outside IsAcquiring, so a "+
			"parent left there is one the scanner never looks at again", after.Status)
	}

	// And the re-plan plans against the lane as it now stands, so the new plan
	// contains the bin that made the old one stale.
	target, err := db.GetBinByLabel("SD-DISS-TGT")
	testutil.MustNoErr(t, err, "reload target")
	if _, pe := d.planner.planBuriedReshuffle(after, &BuriedError{Bin: target, Slot: slots[2], LaneID: lane.ID}); pe != nil {
		t.Fatalf("the re-plan was refused (%s: %s) — the demand survived the dissolve and then could "+
			"not be served, which is the wedge one step further along", pe.Code, pe.Detail)
	}
	replanned, err := db.ListChildOrders(after.ID)
	testutil.MustNoErr(t, err, "list re-planned legs")
	live := 0
	for _, l := range replanned {
		if !protocol.IsTerminal(l.Status) {
			live++
		}
	}
	// The wall at depth 1 plus the retrieve of the target at depth 3. Depth 2 was
	// emptied by the first dig's leg 1 and stays empty — blockers lie where they
	// fall, and the re-plan simply sees fewer of them than the first plan did.
	if live < 2 {
		t.Errorf("the re-plan has %d live leg(s); it must cover the bin dig A landed AND the retrieve. "+
			"A plan that still misses the new bin goes stale again immediately", live)
	}
}

// TestStaleDig_HardClaimedObstruction_Waits: a bin with a hard claim has a
// robot on its way to it; the lane frees itself and the lane-clearing redrive
// re-admits the leg, so the dig waits. Dissolving is triggered only by the
// absence of anyone coming.
//
// MUTATION: drop the `if claimed` arm from handleStaleDigLeg; the "legs
// survive" assertion fires.
func TestStaleDig_HardClaimedObstruction_Waits(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	parent, lane, slots, bp := planStaleDigFixture(t, db, d, "SD-WAIT")

	// The wall lands — but a robot is already coming for it.
	wall := testdb.CreateBinAtNode(t, db, bp.Code, slots[0].ID, "SD-WAIT-WALL")
	hauler := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "sd-wait-hauler"
		o.Status, o.VendorOrderID = protocol.StatusDispatched, "sg-sd-wait-hauler"
	})
	// The dug-lane collision is this test's subject, and reservations.Acquire
	// refuses to create it (ClaimBinInDugLaneForTest).
	testdb.ClaimBinInDugLaneForTest(t, db, wall.ID, hauler.ID)

	before, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "list legs before")

	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "redrive the walled compound")

	// The dig survives.
	after, err := db.GetOrder(parent.ID)
	testutil.MustNoErr(t, err, "reload parent")
	if after.Status != protocol.StatusReshuffling {
		t.Fatalf("parent is %q, want %q — the obstruction is leaving under its own power, so the dig "+
			"waits for it rather than re-planning around it", after.Status, protocol.StatusReshuffling)
	}
	legs, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "list legs after")
	if len(legs) != len(before) {
		t.Fatalf("leg count changed %d → %d", len(before), len(legs))
	}
	for _, l := range legs {
		if l.Status == protocol.StatusCancelled {
			t.Errorf("leg %d was cancelled — the dig was torn down over a bin a robot is already "+
				"carrying out", l.ID)
		}
	}
	if !d.laneLock.IsLocked(lane.ID) {
		t.Error("the lane was released while the dig is still live — another flow can now pack into it")
	}

	// And then it proceeds: the obstruction leaves the lane as the robot would
	// take it out, and the next redrive admits the held leg; without this half
	// the wait is indistinguishable from a stall.
	testutil.MustNoErr(t, db.MoveBinClearingStaging(wall.ID, parkingNodeID(t, db, "SD-WAIT-PARK-2"), false),
		"the hauler takes the wall out")
	_, err = db.TerminalizeOrder(hauler.ID, protocol.StatusConfirmed, "delivered")
	testutil.MustNoErr(t, err, "hauler completes")

	testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "redrive after the lane cleared")

	resumed, err := db.ListChildOrders(parent.ID)
	testutil.MustNoErr(t, err, "list legs after the clear")
	held := 0
	for _, l := range resumed {
		if l.Status == protocol.StatusPending {
			held++
		}
	}
	if held != 0 {
		t.Errorf("%d leg(s) still pending after the obstruction left — the wait had no releaser, "+
			"which makes it a stall wearing a queue reason", held)
	}
}

// TestStaleDig_DissolveMarkerIsWhatSeparatesItFromAFailure: the discriminator
// on its own, since the two outcomes are one string apart and the wrong one
// terminates demand.
func TestStaleDig_DissolveMarkerIsWhatSeparatesItFromAFailure(t *testing.T) {
	t.Parallel()
	cancelled := func(detail string) *orders.Order {
		return &orders.Order{Status: protocol.StatusCancelled, ErrorDetail: detail}
	}

	if !digWasDissolved([]*orders.Order{cancelled(reshuffleDissolveDetail)}) {
		t.Error("a set cancelled by the dissolve must read as dissolved")
	}
	if digWasDissolved([]*orders.Order{cancelled("operator terminated it")}) {
		t.Error("an operator cancel must NOT read as a dissolve — the compound really did stop, and " +
			"returning its parent to the acquiring set would resurrect work a human cancelled")
	}
	// A leg that died and a plan that went stale are the same fact about the
	// demand (the dig did not get through), so both close the chapter and
	// re-plan; chapterEndedInFailure picks different words.
	if !digWasDissolved([]*orders.Order{
		cancelled(reshuffleDissolveDetail),
		{Status: protocol.StatusFailed},
	}) {
		t.Error("a chapter with a FAILED leg in it has still ENDED. Vetoing the reading here is what " +
			"used to route it to the failure cascade, which took the demand out of the plant because " +
			"a robot broke down")
	}

	// A config-failed leg still vetoes the dissolve: no re-plan invents a node
	// nobody configured, so the demand says so and stops.
	if digWasDissolved([]*orders.Order{
		{Status: protocol.StatusFailed, ErrorDetail: plan.ConfigFailure("source node", "NOT-A-NODE")},
	}) {
		t.Error("a leg that could not be BUILT must not read as a chapter that can be re-planned — " +
			"the demand would loop forever against configuration nobody has fixed")
	}
	if digWasDissolved([]*orders.Order{{Status: protocol.StatusConfirmed}}) {
		t.Error("a cleanly finished set is not a dissolve")
	}
}

// TestStaleDig_DeadClaimantObstruction_Dissolves: a hard claim is a releaser
// only while its claimant moves (claimantIsMoving). `claimed_by != nil` reads
// the same for a robot driving the bin out and for an order stopped an hour
// ago, and the cause's declared releaser (queue_releasers: "whoever claimed it
// carrying it out") cannot exist for a dead claimant. Two ways to be dead, one
// arm each: a claimant that reached a terminal status, and one nominally live
// that has not advanced inside the stall window.
//
// MUTATION: replace the claimantIsMoving call with `ClaimedBy != nil`; both
// sub-tests park the dig on a wait and the "dissolved" assertion fires.
func TestStaleDig_DeadClaimantObstruction_Dissolves(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		tag  string
		kill func(t *testing.T, db *store.DB, claimantID int64)
	}{
		{
			// The status is written directly: TerminalizeOrder releases the claim in
			// the same transaction, so the ordinary path cannot produce this row, but
			// claims do outlive terminal owners (ReleaseOrphanedClaims exists for it).
			name: "claimant is terminal and its claim outlived it",
			tag:  "SD-DEAD1",
			kill: func(t *testing.T, db *store.DB, claimantID int64) {
				_, err := db.DB.Exec(`UPDATE orders SET status='failed' WHERE id=$1`, claimantID)
				testutil.MustNoErr(t, err, "kill the claimant")
			},
		},
		{
			name: "claimant is non-terminal and has stopped advancing",
			tag:  "SD-DEAD2",
			kill: func(t *testing.T, db *store.DB, claimantID int64) {
				stale := clock.Now().UTC().Add(-2 * claimantStallWindow)
				_, err := db.DB.Exec(`UPDATE orders SET updated_at=$2 WHERE id=$1`, claimantID, stale)
				testutil.MustNoErr(t, err, "stall the claimant")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testDBShared(t)
			d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
			parent, lane, slots, bp := planStaleDigFixture(t, db, d, tc.tag)

			// The wall lands and something claims it, so the lane looks like the
			// self-clearing case above.
			wall := testdb.CreateBinAtNode(t, db, bp.Code, slots[0].ID, tc.tag+"-WALL")
			hauler := testdb.CreateOrder(t, db, func(o *orders.Order) {
				o.EdgeUUID = tc.tag + "-hauler"
				o.Status, o.VendorOrderID = protocol.StatusDispatched, "sg-"+tc.tag+"-hauler"
			})
			// The dug-lane collision is this test's subject, and reservations.Acquire
			// refuses to create it (ClaimBinInDugLaneForTest).
			testdb.ClaimBinInDugLaneForTest(t, db, wall.ID, hauler.ID)

			// Precondition: while the claimant is alive this waits, so the dissolve
			// that follows is the claimant dying's doing.
			testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "redrive while the claimant is alive")
			alive, err := db.ListChildOrders(parent.ID)
			testutil.MustNoErr(t, err, "list legs while the claimant is alive")
			for _, l := range alive {
				if l.Status == protocol.StatusCancelled {
					t.Fatalf("leg %d was cancelled while a live robot was carrying the wall out", l.ID)
				}
			}

			tc.kill(t, db, hauler.ID)

			// The claim row is untouched: nothing swept or released it; the bin still
			// reads `claimed_by = hauler`.
			held, err := db.GetBin(wall.ID)
			testutil.MustNoErr(t, err, "reload the wall")
			if held.ClaimedBy == nil || *held.ClaimedBy != hauler.ID {
				t.Fatalf("the wall's claim went away on its own (claimed_by=%v) — then this test is "+
					"about a released claim, not a dead one", held.ClaimedBy)
			}

			testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "redrive against the dead claimant")

			legs, err := db.ListChildOrders(parent.ID)
			testutil.MustNoErr(t, err, "list legs after")
			dissolved := false
			for _, l := range legs {
				if l.Status == protocol.StatusCancelled && l.ErrorDetail == reshuffleDissolveDetail {
					dissolved = true
				}
			}
			if !dissolved {
				t.Fatal("the dig held its wait against a claim nobody is carrying out — a named wait " +
					"whose releaser cannot exist is the bar's own violation, and it is what 63 " +
					"refusals and 0 dissolves looked like")
			}
			if d.laneLock.IsLocked(lane.ID) {
				t.Error("the lane is still locked after the dissolve — the re-plan refuses a locked lane")
			}

			testutil.MustNoErr(t, d.AdvanceCompoundOrder(parent.ID), "the cancel wiring's re-drive")
			after, err := db.GetOrder(parent.ID)
			testutil.MustNoErr(t, err, "reload parent")
			if protocol.IsTerminal(after.Status) {
				t.Fatalf("parent is %q — nothing here terminates a demand. The dig re-plans; the "+
					"demand keeps its need", after.Status)
			}
			if !protocol.IsAcquiring(after.Status) {
				t.Fatalf("parent is %q, want an acquiring status — the oracle only adapts if the "+
					"scanner looks at it again", after.Status)
			}
		})
	}
}

// TestStaleDig_GateOwnDig_DissolvesResummonsAndCompletes: a held bin buried
// after its hold was taken is found by the gate at the mark (the group's pass
// the valve runs at create), and the order summons its own dig there, keeping
// `staged` and its lane lock. The dig goes
// stale and dissolves; the order keeps its mark and bin and the next pass
// summons a dig that includes the wall; that dig completes, the tail is
// appended where the robot stands, the demand confirms, and no lock is left.
//
// MUTATION: make handleStaleDigLeg hold the walled leg instead of dissolving;
// the dissolve-marker assertion fires.
func TestStaleDig_GateOwnDig_DissolvesResummonsAndCompletes(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	_, lane, slots, bp := staleDigLane(t, db, "SD-GW")

	// [empty, blocker, blocker, HELD]: two blockers, so the dig's second leg is
	// still pending when the wall lands.
	testdb.CreateBinAtNode(t, db, bp.Code, slots[1].ID, "SD-GW-BLK1")
	testdb.CreateBinAtNode(t, db, bp.Code, slots[2].ID, "SD-GW-BLK2")
	held := testdb.CreateBinAtNode(t, db, bp.Code, slots[3].ID, "SD-GW-HELD")
	line := lineNode(t, db, "SD-GW-LINE")
	order := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "sd-gw-demand"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.SourceNode = slots[3].Name
		o.DeliveryNode = line.Name
		o.Status = protocol.StatusPending
	})
	testdb.ReserveBin(t, db, order.ID, held.ID)
	testdb.HoldCart(t, db, order.ID, held.ID)
	order, err := db.GetOrder(order.ID)
	testutil.MustNoErr(t, err, "reload the held-bin order")
	reload := func(what string) *orders.Order {
		o, err := db.GetOrder(order.ID)
		testutil.MustNoErr(t, err, "reload the demand: "+what)
		return o
	}

	// ── to the mark, where the gate finds it buried and summons its dig ───────
	_, err = d.DispatchHand(order, held.ID, slots[3], line)
	testutil.MustNoErr(t, err, "dispatch the held-bin order")
	if o := reload("at the mark"); !IsGateStaged(o) || o.QueueCause != string(CauseStagedOwnDig) {
		t.Fatalf("the order is %s (staged=%v, cause %q), want it held at the mark digging its own lane — "+
			"the rest of this test is about the dig the gate summons for it", o.Status, IsGateStaged(o),
			o.QueueCause)
	}
	legs := legsOf(t, db, order.ID)
	if len(legs) != 2 || legs[0].VendorOrderID == "" || legs[1].Status != protocol.StatusPending {
		t.Fatalf("the own dig is %+v, want two legs with the first sent and the second pending", legs)
	}
	if owner := d.laneLock.LockedBy(lane.ID); owner != order.ID {
		t.Fatalf("lane lock is held by %d, want the order digging its own lane (%d)", owner, order.ID)
	}

	// ── and then it goes stale ─────────────────────────────────────────────────
	// A wall lands at the mouth, in front of the pending leg's blocker; this
	// dig's legs were written before it existed.
	testdb.CreateBinAtNode(t, db, bp.Code, slots[0].ID, "SD-GW-WALL")
	landLeg(t, d, db, legs[0])
	sawDissolveMarker := false
	for _, l := range legsOf(t, db, order.ID) {
		if l.Status == protocol.StatusCancelled && l.ErrorDetail == reshuffleDissolveDetail {
			sawDissolveMarker = true
		}
	}
	if !sawDissolveMarker {
		t.Fatal("no leg carries the dissolve marker — the walled leg is waiting on a bin nothing will move")
	}
	if o := reload("after the dissolve"); protocol.IsTerminal(o.Status) || !IsGateStaged(o) ||
		testdb.OnlyCart(t, o) == nil || *testdb.OnlyCart(t, o) != held.ID {
		t.Fatalf("after the dissolve the demand is %s (staged=%v, bin %v), want it still at its mark holding "+
			"bin %d: nothing is wrong with the demand, the lane changed", o.Status, IsGateStaged(o), testdb.OnlyCart(t, o), held.ID)
	}

	// ── the next pass summons a fresh dig, and it completes ─────────────────────
	d.EvaluateLaneReleases(lane.ID)
	for pass := 0; pass < 4 && IsGateStaged(reload("digging")); pass++ {
		for _, l := range legsOf(t, db, order.ID) {
			if !protocol.IsTerminal(l.Status) && l.VendorOrderID != "" {
				landLeg(t, d, db, l)
			}
		}
		testutil.MustNoErr(t, d.AdvanceCompoundOrder(order.ID), "close the dig's chapter")
		d.EvaluateLaneReleases(lane.ID)
	}
	released := reload("released")
	if IsGateStaged(released) || released.Status != protocol.StatusInTransit {
		t.Fatalf("the demand is %s (staged=%v, cause %q) after the second dig, want its tail appended and "+
			"the robot sent in for its bin", released.Status, IsGateStaged(released), released.QueueCause)
	}

	// ── and the demand closes ──────────────────────────────────────────────────
	testutil.MustNoErr(t, db.MoveBinClearingStaging(held.ID, line.ID, false), "the bin reaches the line")
	_, err = db.TerminalizeOrder(order.ID, protocol.StatusConfirmed, "delivered")
	testutil.MustNoErr(t, err, "the demand completes")
	if done := reload("closed"); done.Status != protocol.StatusConfirmed {
		t.Fatalf("the demand is %q at the end, want %q", done.Status, protocol.StatusConfirmed)
	}
	if d.laneLock.IsLocked(lane.ID) {
		t.Error("the lane is still locked after the demand completed")
	}
	occRaw, err := reservations.OccupantsOf(db.DB, lane.ID)
	if occ := testutil.Must(t, occRaw, err, "reservations.OccupantsOf(db.DB, lane.ID)"); len(occ) != 0 {
		t.Errorf("lane %s still has occupants %v", lane.Name, occ)
	}
}

// TestStaleDig_TheOwnDigResumeReAsksTheDropBeforeItAppends: a store waiting at
// its mark named its slot before another order claimed the bin behind it; the
// gate found the slot walled and the store summoned its own dig. When the
// dig's chapter closes, the group's pass releases it (releaseStoreCandidate):
// the drop is re-asked against the lane as it stands, with the burial guard,
// before the tail is sent, so the bin is not put in front of the claimed one.
func TestStaleDig_TheOwnDigResumeReAsksTheDropBeforeItAppends(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcherWithResolver(t, db)
	_, lane, slots, bp := staleDigLane(t, db, "SD-RS")
	// The fixture's parking is four flat children of the group, which the
	// release offers; they declare another payload, so the store's chooser
	// refuses them and the dig still parks there (its walk asks no payload
	// fence): the group has no candidate, as the resume under test needs.
	parkOnly := &payloads.Payload{Code: "SD-RS-PARKONLY"}
	testutil.MustNoErr(t, db.CreatePayload(parkOnly), "create the parking payload")
	for i := 1; i <= 4; i++ {
		p, pErr := db.GetNodeByDotName(fmt.Sprintf("SD-RS-PARK-%d", i))
		testutil.MustNoErr(t, pErr, "read a parking child")
		testutil.MustNoErr(t, db.AssignPayloadToNode(p.ID, parkOnly.ID), "the parking child declares it")
	}
	testdb.CreateBinAtNode(t, db, bp.Code, slots[0].ID, "SD-RS-BLK")
	claimed := testdb.CreateBinAtNode(t, db, bp.Code, slots[2].ID, "SD-RS-CLAIMED")
	press := lineNode(t, db, "SD-RS-PRESS")

	plan := []resolvedStep{
		{Action: protocol.ActionPickup, Node: press.Name},
		{Action: protocol.ActionWait, Node: "SD-RS-GRP-WAIT", WaitKind: WaitKindLane, WaitLane: lane.ID},
		{Action: protocol.ActionDropoff, Node: slots[1].Name, Group: "SD-RS-GRP"},
	}
	planJSON, err := json.Marshal(plan)
	testutil.MustNoErr(t, err, "marshal the store's plan")
	store := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "sd-rs-store"
		o.OrderType = OrderTypeComplex
		o.Coordinated = true
		o.PayloadCode = bp.Code
		o.SourceNode = press.Name
		o.DeliveryNode = slots[1].Name
		o.Status = protocol.StatusStaged
	})
	testutil.MustNoErr(t, db.UpdateOrderStepsJSON(store.ID, string(planJSON)), "persist the plan")
	testutil.MustNoErr(t, db.UpdateOrderVendor(store.ID, "SD-RS-V1", "WAITING", "AMR-1"), "set the vendor order")

	// Another order claims the bin behind the store's slot while it waits.
	collector := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "sd-rs-collector"
		o.Status, o.VendorOrderID = protocol.StatusDispatched, "sg-sd-rs-collector"
		o.SourceNode = slots[2].Name
	})
	testdb.ClaimBinForTest(t, db, claimed.ID, collector.ID)

	// The gate finds the slot walled and the store digs its own lane open.
	d.EvaluateLaneReleases(lane.ID)
	legs := legsOf(t, db, store.ID)
	if len(legs) == 0 {
		t.Fatal("fixture: the store summoned no dig — the resume under test never runs")
	}
	for _, l := range legs {
		if l.VendorOrderID != "" && !protocol.IsTerminal(l.Status) {
			landLeg(t, d, db, l)
		}
	}
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(store.ID), "close the dig's chapter")

	after, err := db.GetOrder(store.ID)
	testutil.MustNoErr(t, err, "reload the store")
	var steps []resolvedStep
	testutil.MustNoErr(t, json.Unmarshal([]byte(after.StepsJSON), &steps), "read the plan")
	drop := steps[len(steps)-1]
	if !IsGateStaged(after) && (drop.Node == slots[0].Name || drop.Node == slots[1].Name) {
		t.Fatalf("the resume sent the store to %s, in front of bin %d at %s, which order %d claimed while "+
			"the store waited: the tail it appended was chosen before the claim and never re-asked",
			drop.Node, claimed.ID, slots[2].Name, collector.ID)
	}
}

// TestDigBlocker_ASwapForABinTheDigIsMovingQueuesUntilItIsParked: today's
// answer to the owner's example. Lane X holds four bins; an order wants the
// deepest, and its dig parks the first blocker; then a coordinated swap asks
// for the third bin at a cell. The dig holds the lane, so the swap finds no bin
// it may take and queues holding nothing, under "Waiting for material". The
// dig's own leg holds the third bin and parks it in the group; the swap's next
// try takes it from there to the cell, and the dig's order goes on to its bin.
// MUTATION: drop the dig-row test from ListChildNodesUnlocked; the swap no
// longer waits under ngrp-resolve.
func TestDigBlocker_ASwapForABinTheDigIsMovingQueuesUntilItIsParked(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcherWithResolver(t, db)
	grp, lane, slots, bp := staleDigLane(t, db, "OWNX")
	for _, code := range []string{"OWNX-A", "OWNX-C"} {
		testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: code, UOPCapacity: 100}), "payload")
	}
	testdb.CreateBinAtNode(t, db, bp.Code, slots[0].ID, "OWNX-B1")
	testdb.CreateBinAtNode(t, db, bp.Code, slots[1].ID, "OWNX-B2")
	third := testdb.CreateBinAtNode(t, db, "OWNX-C", slots[2].ID, "OWNX-B3")
	deepest := testdb.CreateBinAtNode(t, db, "OWNX-A", slots[3].ID, "OWNX-B4")
	lineNode(t, db, "OWNX-LINE")
	cell := lineNode(t, db, "OWNX-CELL")

	dig := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.OrderType, o.PayloadCode = "ownx-dig", OrderTypeRetrieve, "OWNX-A"
		o.DeliveryNode, o.Status = "OWNX-LINE", protocol.StatusPending
	})
	if _, pe := d.planner.planBuriedReshuffle(dig, &BuriedError{Bin: deepest, Slot: slots[3], LaneID: lane.ID}); pe != nil {
		t.Fatalf("fixture: the dig must plan, got %s: %s", pe.Code, pe.Detail)
	}
	legs := legsOf(t, db, dig.ID)
	if len(legs) != 4 {
		t.Fatalf("fixture: the dig planned %d legs, want three blockers and the retrieve", len(legs))
	}
	legFor := func(bin int64) *orders.Order {
		for _, l := range legsOf(t, db, dig.ID) {
			if c := testdb.OnlyCart(t, l); c != nil && *c == bin {
				return l
			}
		}
		t.Fatalf("no leg of the dig carries bin %d", bin)
		return nil
	}
	landLeg(t, d, db, legs[0])
	testutil.MustNoErr(t, d.AdvanceCompoundOrder(dig.ID), "the dig's next leg goes")

	// The swap asks for the third bin, at a cell.
	d.HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
		OrderUUID: "ownx-swap", PayloadCode: "OWNX-C", Quantity: 1,
		Steps: []protocol.ComplexOrderStep{{Action: "pickup", Node: grp.Name}, {Action: "dropoff", Node: cell.Name}},
	})
	swap := testdb.RequireOrder(t, db, "ownx-swap")
	tryTheSwap := func() *orders.Order {
		t.Helper()
		if protocol.IsAcquiring(swap.Status) {
			_ = d.DispatchPreparedComplex(swap) // the scanner's tick; a wait comes back as an error
		}
		swap = testdb.RequireOrder(t, db, "ownx-swap")
		return swap
	}
	const waits = "Step 0: Waiting for material: OWNX-C in OWNX-GRP"
	for _, phase := range []string{"while the dig moves the second blocker", "while the dig's robot has the third bin"} {
		swap = tryTheSwap()
		if !protocol.IsAcquiring(swap.Status) || swap.QueueCause != string(CauseNGRPResolve) ||
			swap.QueueReason != waits || testdb.OnlyCart(t, swap) != nil {
			t.Fatalf("%s the swap is %s under %q, %q, holding %s; want it queued under %q, %q, holding nothing",
				phase, swap.Status, swap.QueueCause, swap.QueueReason, ptrText(testdb.OnlyCart(t, swap)),
				CauseNGRPResolve, waits)
		}
		if leg := legFor(third.ID); protocol.IsTerminal(leg.Status) {
			t.Fatalf("%s the dig's leg for the third bin is %s, want it still holding the bin", phase, leg.Status)
		}
		next := legsOf(t, db, dig.ID)[1]
		if phase == "while the dig's robot has the third bin" {
			next = legFor(third.ID)
		}
		landLeg(t, d, db, next)
		testutil.MustNoErr(t, d.AdvanceCompoundOrder(dig.ID), "the dig's next leg goes")
	}

	// The third bin is parked in the group, out of the lane; the swap takes it.
	parked, err := db.GetBin(third.ID)
	testutil.MustNoErr(t, err, "read the third bin")
	if parked.NodeID == nil || !strings.HasPrefix(parked.NodeName, "OWNX-PARK-") {
		t.Fatalf("the dig parked the third bin at %s, want one of the group's parking slots", parked.NodeName)
	}
	swap = tryTheSwap()
	if c := testdb.OnlyCart(t, swap); swap.VendorOrderID == "" || c == nil || *c != third.ID ||
		swap.SourceNode != parked.NodeName || swap.DeliveryNode != cell.Name {
		t.Fatalf("after the dig parked it the swap is %s (vendor %q) carrying %s from %s to %s, want it sent for "+
			"bin %d from %s to %s", swap.Status, swap.VendorOrderID, ptrText(c), swap.SourceNode,
			swap.DeliveryNode, third.ID, parked.NodeName, cell.Name)
	}
	if last := legFor(deepest.ID); last.VendorOrderID == "" {
		t.Errorf("the dig's order did not go on to its own bin (leg %d %s, cause %q)", last.ID, last.Status,
			last.QueueCause)
	}
}
