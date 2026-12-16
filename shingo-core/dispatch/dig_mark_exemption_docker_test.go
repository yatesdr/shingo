//go:build docker

package dispatch

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/payloads"
	"shingocore/store/reservations"
)

// A robot at the mark is not in the corridor. A robot waiting at a lane's mark
// may hold a mouth row on that lane, which the release pass reads as "still
// coming" so a shallower store cannot wall the dweller in; admitMouth lets an
// excavation past it while it stands at a mark, and an in-corridor holder
// still refuses. An in-lane move asks no exemption: it takes the shared hold a
// pull takes. The tests below are the exemption's claims; the in-transit one
// keeps it from widening past a robot at a mark, and the in-lane move's keep it
// to excavations.

// TestDigMarkExemption_StagedDwellerDoesNotRefuseAForeignDig: a dweller at the
// mark holding its inbound row does not refuse a dig raised for another order.
//
// Scar: admitMouth once refused an excavation on any other owner's row, so a
// dweller turned away the digs that would clear its own lane; in the gated sim
// three digs waited on a mouth held by an order waiting on them, and the plant
// went from 7 machines to 3.
func TestDigMarkExemption_StagedDwellerDoesNotRefuseAForeignDig(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, _, w, _, _ := clearLaneFixture(t, db, "DME1")
	line := lineNode(t, db, "DME1-LINE")

	dweller := stagedDwellerHoldingItsRow(t, db, d, "DME1", wall, line, w)

	// It really is holding the row; otherwise this test would pass for the
	// wrong reason.
	rows, err := reservations.ActiveMouthRows(db.DB, wall.ID)
	testutil.MustNoErr(t, err, "read mouth rows")
	held := false
	for _, r := range rows {
		if r.OrderID == dweller.ID && r.Mode == reservations.ModeInbound {
			held = true
		}
	}
	if !held {
		t.Fatalf("fixture: the dweller must HOLD an inbound mouth row on %s — the whole point is that "+
			"the row stays and stops excluding digs, not that it goes away. rows=%+v", wall.Name, rows)
	}

	// And it is seen as standing at the mark.
	atMark := stagedAtMarkOnLane(db, wall.ID)
	if !atMark.Has(dweller.ID) {
		t.Fatalf("stagedAtMarkOnLane(%s) does not contain the dweller %d — got %v",
			wall.Name, dweller.ID, atMark)
	}

	// A dig for SOMEBODY ELSE. Not the dweller's own rescue, so the beneficiary
	// exemption cannot be what admits it.
	stranger := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = line.Name
		o.Status = protocol.StatusPending
	})
	digFor := digAskerFor(stranger)
	if digFor.Owns(dweller.ID) {
		t.Fatal("fixture: the dig must NOT be raised for the dweller, or the beneficiary arm admits it")
	}

	if !d.laneLock.CanTakeFor(wall.ID, digFor, atMark) {
		t.Error("the PRE-CHECK refused a dig on a lane whose only holder is standing at the mark. " +
			"That robot is outside the corridor; it cannot obstruct an excavation. This is order 22.")
	}
	if !d.laneLock.TryLockFor(wall.ID, stranger.ID, digFor, stagedAtMarkOnLane(db, wall.ID)) {
		t.Fatal("the ACQUIRE refused a dig on a lane whose only holder is standing at the mark — " +
			"the order-22 deadlock: three digs waiting on a mouth held by an order waiting on them")
	}
}

// TestDigMarkExemption_InTransitHolderStillRefusesTheDig keeps the exemption
// from widening: an `in_transit` holder is a robot working the corridor and
// refuses, as TestWindow3_OrdinaryMouthHoldRefusesTheHealBeforeMintingAParent
// expects. It is asserted here so a change loosening the predicate fails next
// to the thing it loosened.
func TestDigMarkExemption_InTransitHolderStillRefusesTheDig(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, _, w, _, bp := clearLaneFixture(t, db, "DME2")
	line := lineNode(t, db, "DME2-LINE")

	// The holder is a dweller already let in: gate-staged at this mark, its
	// tail appended, driven in. Vendor id and plan are still on the row, but its
	// wait index has moved past its wait, so IsGateStaged is false. (A holder
	// with neither is no ActiveGateCandidate and could never be exempt.)
	inLane := stagedDwellerHoldingItsRow(t, db, d, "DME2", wall, line, w)
	testutil.MustNoErr(t, execOne(db, `UPDATE orders SET status='in_transit', wait_index=99 WHERE id=$1`,
		inLane.ID), "release it into the lane")
	reloaded, err := db.GetOrder(inLane.ID)
	testutil.MustNoErr(t, err, "reload")
	if IsGateStaged(reloaded) {
		t.Fatalf("fixture: order %d must read as RELEASED (in the corridor), not staged", reloaded.ID)
	}
	if reloaded.VendorOrderID == "" || reloaded.StepsJSON == "" {
		t.Fatalf("fixture: it must still be an ActiveGateCandidate (vendor=%q steps=%d bytes) — "+
			"otherwise the exempt set could never contain it and this test has no teeth",
			reloaded.VendorOrderID, len(reloaded.StepsJSON))
	}

	atMark := stagedAtMarkOnLane(db, wall.ID)
	if atMark.Has(inLane.ID) {
		t.Fatalf("order %d was let into %s and is driving in it, but stagedAtMarkOnLane still reports "+
			"it as standing at the mark. The exemption has widened past the fact it keys on, and a "+
			"dig would now be sent into a corridor with a robot in it. atMark=%v",
			inLane.ID, wall.Name, atMark)
	}

	stranger := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = line.Name
		o.Status = protocol.StatusPending
	})
	digFor := digAskerFor(stranger)

	if d.laneLock.CanTakeFor(wall.ID, digFor, atMark) {
		t.Error("the pre-check admitted a dig on a lane held by a robot that is INSIDE it. The " +
			"exemption is for robots parked at the mark and nobody else.")
	}
	if d.laneLock.TryLockFor(wall.ID, stranger.ID, digFor, atMark) {
		t.Fatal("the acquire admitted a dig on a lane held by a robot that is INSIDE it — two " +
			"robots in one single-file corridor is what the mouth exists to prevent")
	}

	// And an in-lane move, which takes the shared hold a pull takes and asks no
	// exemption (AnInLaneMoveSharesAMarkHoldersRow), is refused by an
	// in-corridor holder as an excavation is.
	srcBin := createTestBinAtNode(t, db, bp.Code, w[2].ID, "BIN-DME2-DEEP")
	move := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = protocol.OrderTypeMove
		o.SourceNode = w[2].Name
		o.DeliveryNode = w[0].Name
		o.Status = protocol.StatusPending
		o.HoldFromBirth(srcBin.ID)
	})
	// It holds the bin it points at (EntryHeldBin): a pending order pointing at a
	// bin it holds nothing on is a pointer wedge.
	testdb.ReserveBin(t, db, move.ID, srcBin.ID)
	admitted, cause, _, err := d.AcquireLanesForOrder(move, w[2], w[0], EntryHeldBin)
	testutil.MustNoErr(t, err, "in-lane move acquire errored")
	if admitted {
		t.Fatalf("an in-lane move was admitted into %s while order %d is INSIDE the corridor. "+
			"The exemption is about which requesters it serves, not about letting one past a "+
			"robot that is actually in the lane (cause would have been %s).",
			wall.Name, inLane.ID, cause)
	}
}

// TestDigMarkExemption_DwellerIsNotReleasedWhileTheDigHoldsTheLane: letting the
// dig past the dweller's row does not let the dweller into the lane while the
// dig works. A foreign dig-mode row refuses lane entry in admitLane (`digOwner != 0 &&
// !d.ownsDig(...)` → CauseLaneDigActive), asked on every pass through
// gateEntryVerdict; the exemption is in admitMouth and DigAdmissible, not in
// DigOwner, which that arm reads. When the dig finishes, unlockLaneForCompound
// calls EvaluateLaneReleases and EvaluateDwellersSharingGroupWith on each lane.
func TestDigMarkExemption_DwellerIsNotReleasedWhileTheDigHoldsTheLane(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, _, w, _, _ := clearLaneFixture(t, db, "DME3")
	line := lineNode(t, db, "DME3-LINE")

	dweller := stagedDwellerHoldingItsRow(t, db, d, "DME3", wall, line, w)

	// A foreign dig takes the lane, admitted past the dweller's row.
	stranger := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode = line.Name
		o.Status = protocol.StatusPending
	})
	if !d.laneLock.TryLockFor(wall.ID, stranger.ID, digAskerFor(stranger), stagedAtMarkOnLane(db, wall.ID)) {
		t.Fatal("fixture: the dig must be admitted — that is the other test's subject")
	}

	// Now the dweller must NOT be let in.
	d.EvaluateLaneReleases(wall.ID)

	after, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload the dweller")
	if !IsGateStaged(after) {
		t.Fatalf("the dweller was released into %s while a dig held it — status=%s. The dig takes "+
			"the lane EXCLUSIVELY; exempting its row from the dig's admission must not exempt the "+
			"dig from the dweller's.", wall.Name, after.Status)
	}
	if after.Status != "staged" {
		t.Errorf("the dweller's status is %q, want it still staged at the mark", after.Status)
	}
}

// stagedDwellerHoldingItsRow builds the state the exemption is about: an order
// gate-staged at lane `wall`'s mark, holding its own inbound mouth row, the
// only holder on that lane. A deeper store takes the lane first, since a gated
// order released with nothing in its way is appended at once and stops being
// gate-staged; the dweller's own mouth row is written; then the deeper store
// places and its row goes, so a dig is refused by the dweller and not by it.
func stagedDwellerHoldingItsRow(t *testing.T, db *store.DB, d *Dispatcher, name string,
	wall, line *nodes.Node, w []*nodes.Node) *orders.Order {
	t.Helper()

	deep := stageDeeperBlocker(t, db, d, line, w[2], name+"-deep")

	// A plain store is a group drop; PARK declares another payload so the wall
	// lane is the only one its group offers the dweller.
	keep := onlyItsLaneTakes(t, db, wall)
	o := testdb.CreateOrder(t, db, func(ord *orders.Order) {
		ord.DeliveryNode = w[1].Name
		ord.Status = "pending"
		keep(ord)
	})
	// Stated, not produced: a gated lane defers its destination hold to the
	// mark (resolveOrderLaneHolds), so no plain door writes this row. The
	// fixture asserts the row as a fact and asks admitMouth what it does with
	// it; the exemption keeps its test in case a door produces the shape again.
	if adm := d.acquireOrderLanes(o.ID,
		[]laneHold{{laneID: wall.ID, mode: reservations.ModeInbound}}); adm.err != nil || !adm.admitted {
		t.Fatalf("fixture: the dweller must take its own inbound mouth row: adm=%v err=%v",
			adm.admitted, adm.err)
	}
	if _, err := d.DispatchDirect(o, line, w[1]); err != nil {
		t.Fatalf("fixture: DispatchDirect for %s: %v", w[1].Name, err)
	}
	dweller, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "reload the dweller")
	if !IsGateStaged(dweller) {
		t.Fatalf("fixture: the dweller must be gate-staged behind the deeper store "+
			"(wait_index=%d vendor=%q)", dweller.WaitIndex, dweller.VendorOrderID)
	}
	markStaged(t, db, dweller.ID)

	testutil.MustNoErr(t, reservations.ReleaseLane(db.DB, deep.ID, wall.ID), "the deeper store places")
	return dweller
}

// execOne runs a single statement against the test DB.
func execOne(db *store.DB, q string, args ...any) error {
	_, err := db.Exec(q, args...)
	return err
}

// TestDigMarkExemption_AMarkStagesForTheWholeGroup: a wait point is staging
// for the node group, not a doorway onto the lane whose name it carries, so a
// robot standing on it obstructs an excavation in none of the group's lanes:
// stagedAtMarkOnLane answers for the whole group, and not across groups. A
// lane-match (w.WaitLane == laneID) would report the dweller staged at WALL's
// mark as not exempt on PARK, its sibling. No production path puts a
// gate-staged order's inbound mouth row on a lane its wait does not name, so
// this is asserted at the predicate, where the model lives.
func TestDigMarkExemption_AMarkStagesForTheWholeGroup(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, park, w, _, _ := clearLaneFixture(t, db, "DME4")
	line := lineNode(t, db, "DME4-LINE")
	dweller := stagedDwellerHoldingItsRow(t, db, d, "DME4", wall, line, w)

	// Its own lane, which a lane-match also gets right.
	if !stagedAtMarkOnLane(db, wall.ID).Has(dweller.ID) {
		t.Fatalf("the dweller %d is not reported at %s's own mark", dweller.ID, wall.Name)
	}

	// The sibling: same group, different lane, the robot standing in the
	// staging area in front of both.
	if !stagedAtMarkOnLane(db, park.ID).Has(dweller.ID) {
		t.Errorf("order %d is standing at %s's wait point, which is staging for the whole group, "+
			"and it is NOT reported as outside sibling lane %s. A robot in the staging area "+
			"obstructs no corridor in the group; scoping this to the lane the mark is named after "+
			"reads the paint on the floor instead of the geometry.", dweller.ID, wall.Name, park.Name)
	}

	// And not across groups: an order standing in another group's staging area
	// is not outside these corridors.
	otherWall, _, _, _, _ := clearLaneFixture(t, db, "DME5")
	if stagedAtMarkOnLane(db, otherWall.ID).Has(dweller.ID) {
		t.Errorf("order %d is staged in %s's group but was reported as outside %s, which is in a "+
			"different group entirely — the exemption has leaked across a group boundary",
			dweller.ID, wall.Name, otherWall.Name)
	}
}

// TestDigMarkExemption_AnInLaneMoveSharesAMarkHoldersRow: an in-lane move takes
// the shared hold a pull takes, so a pull waiting at the spot for the cart in
// front of the move's shares its row with the move rather than refusing it; the
// gate decides who goes in. Only an excavation passes a holder at the mark
// (digLaneTake). The acquire is a redirect's (AcquireLanesForOrder); the hand's
// is TheInLaneMoveCycleBreaksEndToEnd's.
//
// MUTATION: resolveOrderLaneHolds returning ModeDig, the whole-lane hold; the
// pull at the spot holds the lane whole and the move cannot hold its cart.
func TestDigMarkExemption_AnInLaneMoveSharesAMarkHoldersRow(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	w := pullWaitingAtTheSpot(t, d, "DME6")
	// The robot inside has left and no pass has run since: the pull still
	// stands at the spot, and nothing but its row is in the move's way.
	testutil.MustNoErr(t, reservations.ReleaseAllOccupancy(db.DB, w.inside.ID), "the robot inside leaves")
	move := moveBehindThePull(t, d, w.behind, w.s[1], w.s[2], "dme6-move")

	admitted, cause, _, err := d.AcquireLanesForOrder(move, w.s[1], w.s[2], EntryHeldBin)
	testutil.MustNoErr(t, err, "acquire errored")
	if !admitted {
		t.Fatalf("the in-lane move was refused (%s) while pull %d waits at the spot for the cart in front "+
			"of the move's: the two hold the lane the same way and share its row", cause, w.pull.ID)
	}
	rows, err := reservations.ActiveMouthRows(db.DB, w.laneID)
	testutil.MustNoErr(t, err, "read the lane's rows")
	shared := 0
	for _, r := range rows {
		if (r.OrderID == move.ID || r.OrderID == w.pull.ID) && r.Mode == reservations.ModeOutbound {
			shared++
		}
	}
	if shared != 2 {
		t.Errorf("the lane's rows are %+v, want the pull's and the move's shared outbound rows", rows)
	}
	// A redirect sends the order on with its rows; this one stops at the acquire.
	testutil.MustNoErr(t, d.ReleaseLanesForOrder(move.ID), "the redirect's rollback")
}

// pullWaitingAtTheSpot builds a gated lane of four slots: a pull waits at the
// spot for the front cart (s[0]), holding its source row, because a robot
// (inside, an occupancy row) is in the lane; a second cart (behind) stands in
// s[1]; s[2] and s[3] are free. The pull and the robot inside are what a
// waiting pull is in production: its hand took the row (DispatchHand), its
// gate refused the occupied lane.
func pullWaitingAtTheSpot(t *testing.T, d *Dispatcher, name string) waitingPull {
	t.Helper()
	db := d.db
	groupID, laneID, _ := gatedLane(t, db, name, "")
	deepenLane(t, db, laneID, name, 4)
	s := laneSlotsByDepth(t, db, laneID)
	testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: name + "-P", UOPCapacity: 100}), "payload")
	front := createTestBinAtNode(t, db, name+"-P", s[0].ID, name+"-FRONT")
	behind := createTestBinAtNode(t, db, name+"-P", s[1].ID, name+"-BEHIND")
	inside := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.DeliveryNode, o.Status = s[3].Name, protocol.StatusInTransit
	})
	testutil.MustNoErr(t, d.TakeLaneOccupancy(inside.ID, s[3]), "the robot inside the lane")
	pull := sendPullFor(t, d, front, s[0], strings.ToLower(name)+"-pull")
	if !IsGateStaged(pull) {
		t.Fatalf("fixture: the pull is not waiting at the spot (status %s, wait_index %d)",
			pull.Status, pull.WaitIndex)
	}
	return waitingPull{groupID: groupID, laneID: laneID, s: s, pull: pull, inside: inside, front: front,
		behind: behind}
}

// waitingPull is pullWaitingAtTheSpot's lane: its group and id, its slots
// shallow to deep, the pull, the robot inside, the pull's cart in front and the
// cart behind it.
type waitingPull struct {
	groupID, laneID int64
	s               []*nodes.Node
	pull, inside    *orders.Order
	front, behind   *bins.Bin
}

// moveBehindThePull makes the move a person asks for the cart behind the
// pull's, from one slot of the lane to another, holding its cart as the
// scanner's hand does (soft hold, cart row): both ends in the lane, so it
// takes the lane in ModeDig.
func moveBehindThePull(t *testing.T, d *Dispatcher, cart *bins.Bin, from, to *nodes.Node, uuid string) *orders.Order {
	t.Helper()
	db := d.db
	move := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.OrderType, o.PayloadCode = uuid, OrderTypeMove, cart.PayloadCode
		o.SourceNode, o.DeliveryNode, o.Status = from.Name, to.Name, StatusPending
		o.HoldFromBirth(cart.ID)
	})
	testutil.MustNoErr(t, d.binManifest.ReserveForDispatch(cart.ID, move.ID), "the move's soft hold")
	holds, err := d.resolveOrderLaneHolds(from)
	testutil.MustNoErr(t, err, "the move's lane holds")
	if len(holds) != 1 || holds[0].mode != reservations.ModeOutbound {
		t.Fatalf("fixture: the in-lane move must take the shared hold a pull takes, got %+v", holds)
	}
	move, err = db.GetOrder(move.ID)
	testutil.MustNoErr(t, err, "reload the move")
	return move
}

// TestDigMarkExemption_TheInLaneMoveCycleBreaksEndToEnd: an in-lane move asked
// from behind the cart a pull waits at the spot for is sent and waits there
// too; the pull goes in and lifts, and the move goes after. Scar: the move once
// took the lane whole past the pull at the mark and was sent for a cart behind
// the pull's, and the pull was refused on the move's dig: each waited on the
// other.
//
// MUTATION: resolveOrderLaneHolds returning ModeDig, the whole-lane hold; the
// pull at the spot holds the lane whole and the move cannot hold its cart.
func TestDigMarkExemption_TheInLaneMoveCycleBreaksEndToEnd(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)

	w := pullWaitingAtTheSpot(t, d, "DME7")
	move := moveBehindThePull(t, d, w.behind, w.s[1], w.s[2], "dme7-move")

	// LINK 1: the move is sent and waits at the spot with the pull.
	if _, err := d.DispatchHand(move, w.behind.ID, w.s[1], w.s[2]); err != nil {
		t.Fatalf("the move's hand: %v, want taken: it shares the pull's hold and waits at the spot", err)
	}
	move = reloadOrder(t, db, move.ID)
	if !IsGateStaged(move) {
		t.Fatalf("the move is %s (gate-staged=%v), want waiting at the spot: a robot is inside the lane",
			move.Status, IsGateStaged(move))
	}

	// LINK 2: the robot inside leaves; the pass lets the pull in, the move waits.
	d.ReleaseLaneOccupancy(w.inside.ID)
	d.EvaluateGroupReleases(w.groupID)
	pull := reloadOrder(t, db, w.pull.ID)
	if IsGateStaged(pull) {
		t.Fatalf("the pull still waits at the spot with nobody in the lane (cause %q): the move must "+
			"not hold it out", pull.QueueCause)
	}
	if move = reloadOrder(t, db, move.ID); !IsGateStaged(move) {
		t.Fatalf("the move went in with the pull's robot in the lane and the pull's cart in front of its own")
	}

	// LINK 3: the pull lifts and drives out; the move goes in.
	liftInLane(t, d, pull, w.front, w.s[0])
	move = reloadOrder(t, db, move.ID)
	if IsGateStaged(move) || appendsTo(backend, move.VendorOrderID) == 0 {
		t.Fatalf("the move did not go in after the pull lifted (cause %q, reason %q)", move.QueueCause,
			move.QueueReason)
	}
}

// ── An in-lane move is sent like any pull ────────────────────────────────────
// A person's move of a cart from one slot of a lane to another takes the shared
// hold a pull takes (resolveOrderLaneHolds), waits at the spot and goes in
// through the gate's pass, and its robot counts as inside the lane from its
// lift to its set-down (HandleTransitForLaneGate). The pins below: the wedge in
// both shapes of group, its coordinated mirror, the robot inside, the two ends
// that are not a set-down, and the turn.

// inLaneLane is the in-lane move's lane: three slots, a cart m at s[1] that a
// person moves to s[0], and a cart b at s[2] behind it that a pull is sent for.
// twoLanes gives the group a second lane of two slots, where a dig can park.
type inLaneLane struct {
	groupID, laneID int64
	s               []*nodes.Node
	m, b            *bins.Bin
}

func inLaneMoveLane(t *testing.T, d *Dispatcher, name string, twoLanes bool) inLaneLane {
	t.Helper()
	db := d.db
	groupID, laneID, _ := gatedLane(t, db, name, "")
	deepenLane(t, db, laneID, name, 3)
	if twoLanes {
		lane2, err := nodes.AddLane(db.DB, groupID, name+"-LANE2")
		testutil.MustNoErr(t, err, "the group's second lane")
		deepenLane(t, db, lane2, name+"2", 2)
	}
	s := laneSlotsByDepth(t, db, laneID)
	testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: name + "-P", UOPCapacity: 100}), "payload")
	m := createTestBinAtNode(t, db, name+"-P", s[1].ID, name+"-M")
	b := createTestBinAtNode(t, db, name+"-P", s[2].ID, name+"-B")
	return inLaneLane{groupID: groupID, laneID: laneID, s: s, m: m, b: b}
}

// liftInLane plays the fleet's lift for order at from, as the engine runs
// EventBinEnteredTransit: the cart goes on the robot (vhLift, the store's lift),
// the exit handler runs, then the lane-gate subscriber's pass (c2cPickout).
func liftInLane(t *testing.T, d *Dispatcher, order *orders.Order, cart *bins.Bin, from *nodes.Node) {
	t.Helper()
	vhLift(t, d.db, cart.ID)
	d.HandleTransitForLaneGate(order.ID, from.ID)
	c2cPickout(d, from.ID)
}

// setDownAndEnd plays the fleet's last set-down for order at slot and the
// order's end: the cart lands, the store block's two releases run as
// handleStoreBlockCompleted runs them, the order completes, and the group's
// pass runs, as the block-completed and terminal subscribers run it.
func setDownAndEnd(t *testing.T, d *Dispatcher, groupID int64, order *orders.Order, cart *bins.Bin, at *nodes.Node) {
	t.Helper()
	_, err := d.db.ApplyMultiBinArrival(order.ID, []orders.BinArrivalInstruction{{BinID: cart.ID,
		ToNodeID: at.ID}}, nil)
	testutil.MustNoErr(t, err, "the cart lands at "+at.Name)
	d.ReleaseInboundLaneForOrder(order.ID, at.Name)
	d.ReleaseLaneOccupancy(order.ID)
	_, err = d.db.TerminalizeOrder(order.ID, protocol.StatusConfirmed, "delivered")
	testutil.MustNoErr(t, err, "order "+order.EdgeUUID+" completes")
	d.EvaluateGroupReleases(groupID)
}

// laneRowsOf is what order holds on laneID: whether it is an occupant, and its
// mouth rows there.
func laneRowsOf(t *testing.T, db *store.DB, orderID, laneID int64) (inside bool, mouth []reservations.MouthHold) {
	t.Helper()
	occ, err := reservations.OccupantsOf(db.DB, laneID)
	testutil.MustNoErr(t, err, "read the lane's occupants")
	inside = slices.Contains(occ, orderID)
	rows, err := reservations.ActiveMouthRows(db.DB, laneID)
	testutil.MustNoErr(t, err, "read the lane's mouth rows")
	for _, r := range rows {
		if r.OrderID == orderID {
			mouth = append(mouth, r)
		}
	}
	return inside, mouth
}

// sendTheMoveIn sends the move and runs the group's pass: it is the older
// order and its cart is the front one, so it goes in.
func sendTheMoveIn(t *testing.T, d *Dispatcher, backend *testdb.MockBackend, l inLaneLane, move *orders.Order) *orders.Order {
	t.Helper()
	if _, err := d.DispatchHand(move, l.m.ID, l.s[1], l.s[0]); err != nil {
		t.Fatalf("the move's hand: %v, want taken. An in-lane move takes the shared hold a pull takes, "+
			"and the pull's row at the spot shares it", err)
	}
	d.EvaluateGroupReleases(l.groupID)
	move = reloadOrder(t, d.db, move.ID)
	if IsGateStaged(move) || appendsTo(backend, move.VendorOrderID) == 0 {
		t.Fatalf("the move did not go in (status %s, gate-staged=%v, cause %q, reason %q): it is the "+
			"older call and its cart is the front one, and the lane is empty", move.Status,
			IsGateStaged(move), move.QueueCause, move.QueueReason)
	}
	return move
}

// TestInLaneMove_TheWedgeInATwoLaneGroupFinishesBoth: a person moves the cart
// in front of the cart a pull waits at the spot for, in a group of two lanes.
// The move is the older call and its cart is the front one, so it goes in,
// lifts and sets down; then the pull digs the moved cart out of its way and
// collects its own. Both finish.
//
// Scar: with the move's hold the whole lane, the move was refused at its hand by
// the pull's row, and the pull's dig yielded the move's cart to the move; each
// waited on the other for ever.
func TestInLaneMove_TheWedgeInATwoLaneGroupFinishesBoth(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)
	l := inLaneMoveLane(t, d, "ILMW", true)
	move := moveBehindThePull(t, d, l.m, l.s[1], l.s[0], "ilmw-move")
	pull := sendPullFor(t, d, l.b, l.s[2], "ilmw-pull")
	// The cart in front is the move's, and no dig is planned for the pull.
	want := fmt.Sprintf("Waiting for the carts in front of ILMW-P in lane ILMW-LANE to leave — order %d is "+
		"ahead of it on that bin", move.ID)
	if pull.QueueReason != want {
		t.Errorf("before the move is sent the pull reads %q, want %q", pull.QueueReason, want)
	}

	move = sendTheMoveIn(t, d, backend, l, move)
	liftInLane(t, d, move, l.m, l.s[1])
	setDownAndEnd(t, d, l.groupID, move, l.m, l.s[0])
	if m, err := db.GetBin(l.m.ID); err != nil || m.NodeID == nil || *m.NodeID != l.s[0].ID {
		t.Fatalf("the moved cart is not at %s after the move ended: %+v (err %v)", l.s[0].Name, m, err)
	}
	// Now nobody collects the cart in front, and the pull digs it out of its way.
	if pull = reloadOrder(t, db, pull.ID); !strings.HasPrefix(pull.QueueReason, "Rearranging ") {
		t.Errorf("with its own dig working the lane the pull reads %q, want a Rearranging sentence",
			pull.QueueReason)
	}

	// The pull's dig parks the moved cart in the other lane; then it goes in.
	for pass := 0; pass < 6 && IsGateStaged(reloadOrder(t, db, pull.ID)); pass++ {
		for _, leg := range legsOf(t, db, pull.ID) {
			if !protocol.IsTerminal(leg.Status) && leg.VendorOrderID != "" {
				landLeg(t, d, db, leg)
			}
		}
		testutil.MustNoErr(t, d.AdvanceCompoundOrder(pull.ID), "close the pull's dig chapter")
		d.EvaluateGroupReleases(l.groupID)
	}
	pull = reloadOrder(t, db, pull.ID)
	if IsGateStaged(pull) || appendsTo(backend, pull.VendorOrderID) == 0 {
		t.Fatalf("the pull never went in after the move ended (status %s, cause %q, reason %q)",
			pull.Status, pull.QueueCause, pull.QueueReason)
	}
	cart := testdb.OnlyCart(t, pull)
	if cart == nil || *cart != l.b.ID {
		t.Fatalf("the pull carries cart %s, want its own cart %d", ptrText(cart), l.b.ID)
	}
	liftInLane(t, d, pull, l.b, l.s[2])
	_, err := db.TerminalizeOrder(pull.ID, protocol.StatusConfirmed, "delivered")
	testutil.MustNoErr(t, err, "the pull completes")
	if inside, mouth := laneRowsOf(t, db, pull.ID, l.laneID); inside || len(mouth) != 0 {
		t.Errorf("after both finished the pull still holds the lane: inside=%v mouth=%+v", inside, mouth)
	}
}

// TestInLaneMove_TheWedgeInAOneLaneGroupLetsTheMoveIn: the same pair in a group
// whose only storage is the one lane, where no dig can park. The pull waits for
// the cart in front to leave, in the one-lane words; the move goes in, and the
// pull waits behind its robot until it has set down. Then the front cart is the
// moved one, nobody's, and the pull takes it (the one-lane rule: the front cart).
func TestInLaneMove_TheWedgeInAOneLaneGroupLetsTheMoveIn(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)
	l := inLaneMoveLane(t, d, "ILM1", false)
	move := moveBehindThePull(t, d, l.m, l.s[1], l.s[0], "ilm1-move")
	pull := sendPullFor(t, d, l.b, l.s[2], "ilm1-pull")
	if want := "Waiting for the carts in front of ILM1-P in lane ILM1-LANE to leave"; pull.QueueReason != want {
		t.Errorf("before the move is sent the pull reads %q, want %q: the cart in front is the move's, "+
			"and no dig can park in a group of one lane", pull.QueueReason, want)
	}

	move = sendTheMoveIn(t, d, backend, l, move)
	liftInLane(t, d, move, l.m, l.s[1])
	pull = reloadOrder(t, db, pull.ID)
	if !IsGateStaged(pull) || appendsTo(backend, pull.VendorOrderID) != 0 ||
		pull.QueueCause != string(CauseLaneOccupied) {
		t.Fatalf("while the move's robot carries its cart inside the lane the pull is %s (gate-staged=%v, "+
			"cause %q), want waiting at the spot behind it, lane-occupied", pull.Status, IsGateStaged(pull),
			pull.QueueCause)
	}

	setDownAndEnd(t, d, l.groupID, move, l.m, l.s[0])
	pull = reloadOrder(t, db, pull.ID)
	if cart := testdb.OnlyCart(t, pull); IsGateStaged(pull) || appendsTo(backend, pull.VendorOrderID) == 0 ||
		cart == nil || *cart != l.m.ID {
		t.Fatalf("after the move ended the pull is %s (gate-staged=%v, cause %q) carrying %s, want it gone "+
			"in for the front cart %d, the moved one", pull.Status, IsGateStaged(pull), pull.QueueCause,
			ptrText(cart), l.m.ID)
	}
}

// TestInLaneMove_BehindACoordinatedOrderAtTheSpotGoesAfterIt: the coordinated
// mirror. A coordinated order waits at the spot for the front cart (a robot is
// inside); a person moves the cart behind it within the lane. When the robot
// leaves, the coordinated order goes in and lifts, and then the move goes.
//
// Scar: with the move's hold the whole lane, the move took the lane past the
// coordinated order, which holds no mouth row; the coordinated order was refused
// on the move's row and the move's cart stood behind the coordinated order's,
// each waiting on the other.
func TestInLaneMove_BehindACoordinatedOrderAtTheSpotGoesAfterIt(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)
	groupID, laneID, _ := gatedLane(t, db, "ILMC", "")
	deepenLane(t, db, laneID, "ILMC", 3)
	s := laneSlotsByDepth(t, db, laneID)
	lane, err := db.GetNode(laneID)
	testutil.MustNoErr(t, err, "read the lane")
	testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: "ILMC-P", UOPCapacity: 100}), "payload")
	front := createTestBinAtNode(t, db, "ILMC-P", s[0].ID, "ILMC-FRONT")
	behind := createTestBinAtNode(t, db, "ILMC-P", s[1].ID, "ILMC-BEHIND")
	line := lineNode(t, db, "ILMC-LINE")
	inside := c2cOccupy(t, db, "ilmc-in", lane, lineNode(t, db, "ILMC-AWAY"))

	coord := submitComplexAndDispatch(t, d, db, testEnvelope(), &protocol.ComplexOrderRequest{
		OrderUUID:   "ilmc-coord",
		PayloadCode: "ILMC-P",
		Quantity:    1,
		Steps: []protocol.ComplexOrderStep{
			{Action: "pickup", Node: s[0].Name},
			{Action: "dropoff", Node: line.Name},
		},
	})
	if !coord.Coordinated || !IsGateStaged(coord) {
		t.Fatalf("fixture: the coordinated order must wait at the spot behind the robot inside "+
			"(coordinated=%v gate-staged=%v status %s cause %q)", coord.Coordinated, IsGateStaged(coord),
			coord.Status, coord.QueueCause)
	}
	if fc, err := db.GetBin(front.ID); err != nil || fc.ClaimedBy == nil || *fc.ClaimedBy != coord.ID {
		t.Fatalf("fixture: the coordinated order must hold the front cart: %+v (err %v)", fc, err)
	}

	move := moveBehindThePull(t, d, behind, s[1], s[2], "ilmc-move")
	if _, err := d.DispatchHand(move, behind.ID, s[1], s[2]); err != nil {
		t.Fatalf("the move's hand: %v, want taken: it waits at the spot like any pull", err)
	}

	// The robot inside leaves: the coordinated order, the older call with the
	// front cart, goes in; the move waits.
	testutil.MustNoErr(t, reservations.ReleaseAllOccupancy(db.DB, inside.ID), "the robot inside leaves")
	d.EvaluateGroupReleases(groupID)
	coord, move = reloadOrder(t, db, coord.ID), reloadOrder(t, db, move.ID)
	if IsGateStaged(coord) || appendsTo(backend, coord.VendorOrderID) == 0 {
		t.Fatalf("the coordinated order did not go in when the lane emptied (cause %q, reason %q); the "+
			"move is %s (gate-staged=%v, cause %q)", coord.QueueCause, coord.QueueReason, move.Status,
			IsGateStaged(move), move.QueueCause)
	}
	if appendsTo(backend, move.VendorOrderID) != 0 {
		t.Fatalf("the move went in beside the coordinated order's robot")
	}

	// It lifts the front cart and drives out; the move goes.
	liftInLane(t, d, coord, front, s[0])
	move = reloadOrder(t, db, move.ID)
	if IsGateStaged(move) || appendsTo(backend, move.VendorOrderID) == 0 {
		t.Fatalf("the move did not go in after the coordinated order lifted the cart in front of its "+
			"own (status %s, cause %q, reason %q)", move.Status, move.QueueCause, move.QueueReason)
	}
}

// TestInLaneMove_TheRobotIsInsideFromItsLiftToItsSetDown: after an in-lane
// move lifts, nothing else is admitted into the lane and no dig takes it until
// it sets down. The pull at the spot is the sharp case: with the move's cart on
// the robot, the pull's own cart is in reach.
//
// MUTATION: make HandleTransitForLaneGate release on every lift; the move
// is not inside after its lift, the dig takes the lane, and the pull goes in.
func TestInLaneMove_TheRobotIsInsideFromItsLiftToItsSetDown(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)
	l := inLaneMoveLane(t, d, "ILMS", true)
	move := moveBehindThePull(t, d, l.m, l.s[1], l.s[0], "ilms-move")
	pull := sendPullFor(t, d, l.b, l.s[2], "ilms-pull")
	move = sendTheMoveIn(t, d, backend, l, move)

	// The lift, its exit handler, and the questions before the pass after it.
	vhLift(t, db, l.m.ID)
	d.HandleTransitForLaneGate(move.ID, l.s[1].ID)
	if inside, mouth := laneRowsOf(t, db, move.ID, l.laneID); !inside || len(mouth) != 1 ||
		mouth[0].Mode != reservations.ModeOutbound {
		t.Errorf("after its lift the move holds inside=%v mouth=%+v, want inside and its shared source "+
			"row: its robot is carrying its cart within the lane to %s", inside, mouth, l.s[0].Name)
	}
	digger := testdb.CreateOrder(t, db, func(o *orders.Order) { o.EdgeUUID = "ilms-dig" })
	if d.laneLock.TryLockFor(l.laneID, digger.ID, reservations.AskerFor(digger.ID, digger.ID),
		stagedAtMarkOnLane(db, l.laneID)) {
		t.Errorf("a dig took the lane while the move's robot carries its cart inside it")
		d.laneLock.Unlock(l.laneID, digger.ID)
	}
	c2cPickout(d, l.s[1].ID)
	pull = reloadOrder(t, db, pull.ID)
	if !IsGateStaged(pull) || appendsTo(backend, pull.VendorOrderID) != 0 {
		t.Errorf("the pull went in while the move's robot carries its cart inside the lane (status %s): "+
			"two robots in one corridor", pull.Status)
	}

	setDownAndEnd(t, d, l.groupID, move, l.m, l.s[0])
	if inside, mouth := laneRowsOf(t, db, move.ID, l.laneID); inside || len(mouth) != 0 {
		t.Errorf("after its set-down and end the move still holds inside=%v mouth=%+v", inside, mouth)
	}
}

// TestInLaneMove_ACancelOrAFailureInsideTheLaneLetsItGo: an in-lane move that
// ends between its lift and its set-down, its cart on the robot, leaves no row
// on the lane: the status write releases every row it holds
// (TerminalizeOrder, store/orders.go releaseOrderHoldingsTx).
func TestInLaneMove_ACancelOrAFailureInsideTheLaneLetsItGo(t *testing.T) {
	t.Parallel()
	for _, end := range []struct {
		name string
		end  func(d *Dispatcher, o *orders.Order) error
	}{
		{"cancel", func(d *Dispatcher, o *orders.Order) error {
			d.lifecycle.CancelOrder(o, "core", "test: a person cancels the move", CancelCause{})
			return nil
		}},
		{"failure", func(d *Dispatcher, o *orders.Order) error {
			return d.lifecycle.Fail(o, "core", "fleet_failed", "test: the fleet failed the move")
		}},
	} {
		t.Run(end.name, func(t *testing.T) {
			t.Parallel()
			db := testdb.Open(t)
			backend := testdb.NewSuccessBackend()
			d, _ := newTestDispatcher(t, db, backend)
			name := "ILME" + strings.ToUpper(end.name[:2])
			l := inLaneMoveLane(t, d, name, true)
			move := moveBehindThePull(t, d, l.m, l.s[1], l.s[0], strings.ToLower(name)+"-move")
			move = sendTheMoveIn(t, d, backend, l, move)
			liftInLane(t, d, move, l.m, l.s[1])
			if inside, _ := laneRowsOf(t, db, move.ID, l.laneID); !inside {
				t.Fatalf("fixture: the move must be inside the lane after its lift")
			}

			testutil.MustNoErr(t, end.end(d, reloadOrder(t, db, move.ID)), "end the move: "+end.name)
			after := reloadOrder(t, db, move.ID)
			if !protocol.IsTerminal(after.Status) {
				t.Fatalf("the move is %s after its %s, want terminal", after.Status, end.name)
			}
			if inside, mouth := laneRowsOf(t, db, move.ID, l.laneID); inside || len(mouth) != 0 {
				t.Errorf("after a %s with its cart on the robot the move still holds inside=%v mouth=%+v: "+
					"the lane reads occupied by an order that has ended", end.name, inside, mouth)
			}
		})
	}
}

// TestInLaneMove_TheOlderCallGoesFirst: the turn is priority, then the oldest
// call, among robots that can reach their bin. Two pulls wait at one group's
// spot, each for the front cart of its own lane, behind a robot inside each;
// the younger call reached the spot first. When the lanes free in one pass, the
// older call is sent in first. Within one lane only one waiter's cart can be in
// reach at a time (cart order), so the two waiters stand at two lanes of one
// group.
func TestInLaneMove_TheOlderCallGoesFirst(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	backend := testdb.NewSuccessBackend()
	d, _ := newTestDispatcher(t, db, backend)
	g := c2cTwoLaneGroup(t, db, "ILMT", 2, 2)
	testutil.MustNoErr(t, db.CreatePayload(&payloads.Payload{Code: "ILMT-P", UOPCapacity: 100}), "payload")
	cartA := createTestBinAtNode(t, db, "ILMT-P", g.a[0].ID, "ILMT-A")
	cartB := createTestBinAtNode(t, db, "ILMT-P", g.b[0].ID, "ILMT-B")
	inA := c2cOccupy(t, db, "ilmt-in-a", g.laneA, lineNode(t, db, "ILMT-AWAY-A"))
	inB := c2cOccupy(t, db, "ilmt-in-b", g.laneB, lineNode(t, db, "ILMT-AWAY-B"))

	// The older call is made first and sent second.
	line := lineNode(t, db, "ILMT-LINE")
	older := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID, o.StationUID = "ilmt-older", "line-1"
		o.OrderType, o.SourceIntent, o.PayloadCode = OrderTypeRetrieve, SourceIntentFull, "ILMT-P"
		o.SourceNode, o.DeliveryNode, o.Status = g.b[0].Name, line.Name, StatusPending
	})
	testutil.MustNoErr(t, d.binManifest.ReserveForDispatch(cartB.ID, older.ID), "the older pull's soft hold")
	testdb.HoldCart(t, db, older.ID, cartB.ID)
	younger := sendPullFor(t, d, cartA, g.a[0], "ilmt-younger")
	if _, err := d.DispatchHand(reloadOrder(t, db, older.ID), cartB.ID, g.b[0], line); err != nil {
		t.Fatalf("the older pull was not sent: %v", err)
	}
	older = reloadOrder(t, db, older.ID)
	if !IsGateStaged(younger) || !IsGateStaged(older) {
		t.Fatalf("fixture: both pulls must wait at the spot (younger %v, older %v)", IsGateStaged(younger),
			IsGateStaged(older))
	}

	testutil.MustNoErr(t, reservations.ReleaseAllOccupancy(db.DB, inA.ID), "the robot in lane A leaves")
	testutil.MustNoErr(t, reservations.ReleaseAllOccupancy(db.DB, inB.ID), "the robot in lane B leaves")
	d.EvaluateGroupReleases(g.grp.ID)
	var order []string
	for _, c := range backend.ReleaseCalls() {
		switch c.VendorOrderID {
		case older.VendorOrderID:
			order = append(order, "older")
		case younger.VendorOrderID:
			order = append(order, "younger")
		}
	}
	if len(order) != 2 || order[0] != "older" {
		t.Fatalf("the pass sent %v, want the older call first and then the younger: the turn is "+
			"priority, then the oldest call, not who reached the spot first", order)
	}
}
