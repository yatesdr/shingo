//go:build docker

package dispatch

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// A robot at the mark is not in the corridor. A robot waiting at a lane's mark
// may hold that lane's inbound mouth row, which the release pass reads as "still
// coming" so a shallower store cannot wall the dweller in; admitMouth lets a
// dig-mode acquire past it while it stands at a mark, and an in-corridor holder
// still refuses. The tests below are the exemption's claims; the in-transit one
// keeps it from widening past a robot at a mark.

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

	// And the other requester kind: the exemption covers every ModeDig acquire,
	// so a source lock is refused by an in-corridor holder as an excavation is.
	srcBin := createTestBinAtNode(t, db, bp.Code, w[2].ID, "BIN-DME2-DEEP")
	sourceLock := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = protocol.OrderTypeRetrieve
		o.SourceNode = w[2].Name
		o.DeliveryNode = line.Name
		o.Status = protocol.StatusPending
		o.HoldFromBirth(srcBin.ID)
	})
	// It holds the bin it points at (EntryHeldBin): a pending order pointing at a
	// bin it holds nothing on is a pointer wedge.
	testdb.ReserveBin(t, db, sourceLock.ID, srcBin.ID)
	admitted, cause, _, err := d.AcquireLanesForOrder(sourceLock, w[2], line, EntryHeldBin)
	if err != nil {
		t.Fatalf("source-lock acquire errored: %v", err)
	}
	if admitted {
		t.Fatalf("a §R.101 source lock was admitted into %s while order %d is INSIDE the corridor. "+
			"The widening is about which requesters the exemption serves, not about letting one "+
			"past a robot that is actually in the lane (cause would have been %s).",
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
	// it; the exemption stays pinned in case a door produces the shape again.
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

// TestDigMarkExemption_SourceLockRetrieveIsAdmittedPastAMarkHolder: a retrieve
// whose source is one slot deeper than a mark holder's destination takes the
// lane in ModeDig (its source lock) and is admitted past the holder.
//
// MUTATION: pass a nil asker from acquireOrderLanes; the acquire returns
// admitted=false with CauseLaneHeldTraffic.
//
// Scar: the exemption first covered excavations only. In the gated sim a
// retrieve's source lock was refused by a dweller at the mark, and the
// dweller's re-bind was refused because the retrieve was coming for that bin:
// each was the other's only releaser, and the plant stopped.
func TestDigMarkExemption_SourceLockRetrieveIsAdmittedPastAMarkHolder(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, _, w, _, bp := clearLaneFixture(t, db, "DME6")
	line := lineNode(t, db, "DME6-LINE")

	// A dweller at the mark, holding the lane's inbound row.
	dweller := stagedDwellerHoldingItsRow(t, db, d, "DME6", wall, line, w)

	// A retrieve coming for the bin one slot deeper than the dweller's
	// destination: its source is in the lane, so it takes the lane in ModeDig.
	deeper := createTestBinAtNode(t, db, bp.Code, w[2].ID, "BIN-DME6-DEEP")
	retrieve := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = protocol.OrderTypeRetrieve
		o.SourceNode = w[2].Name
		o.DeliveryNode = line.Name
		o.Status, o.AskedVendorOrderID = protocol.StatusPending, "sg-dme6-retrieve"
		o.HoldFromBirth(deeper.ID)
	})
	// It holds the bin it points at (EntryHeldBin); the lane hold below is taken
	// in its hand, so the order rests `pending` with its ask open, its bin
	// claimed.
	testdb.ClaimBinForTest(t, db, deeper.ID, retrieve.ID)

	admitted, cause, laneName, err := d.AcquireLanesForOrder(retrieve, w[2], line, EntryHeldBin)
	if err != nil {
		t.Fatalf("acquire errored: %v", err)
	}
	if !admitted {
		t.Fatalf("the retrieve was refused (%s on %s) by order %d, which is standing at %s's mark "+
			"and is not in the corridor. This is the 12c wedge: the retrieve is the only thing that "+
			"would free the dweller, and the dweller is the only thing refusing the retrieve.",
			cause, laneName, dweller.ID, wall.Name)
	}
}

// TestDigMarkExemption_TheCycleBreaksEndToEnd is the one that proves the wedge
// is gone rather than that its first refusal was removed.
//
// Three links, in order: while the retrieve holds the lane in ModeDig the
// dweller must NOT be let in (the dig-excludes-everyone direction, unchanged);
// the retrieve then lifts the deeper bin and releases; and the dweller's re-bind,
// which was refused because somebody was coming for that bin, now succeeds.
func TestDigMarkExemption_TheCycleBreaksEndToEnd(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	wall, _, w, _, bp := clearLaneFixture(t, db, "DME7")
	line := lineNode(t, db, "DME7-LINE")
	dweller := stagedDwellerHoldingItsRow(t, db, d, "DME7", wall, line, w)

	deeper := createTestBinAtNode(t, db, bp.Code, w[2].ID, "BIN-DME7-DEEP")
	retrieve := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.OrderType = protocol.OrderTypeRetrieve
		o.SourceNode = w[2].Name
		o.DeliveryNode = line.Name
		o.Status = protocol.StatusPending
		o.HoldFromBirth(deeper.ID)
	})
	if adm, cause, ln, err := d.AcquireLanesForOrder(retrieve, w[2], line, EntryHeldBin); err != nil || !adm {
		t.Fatalf("link 1: the retrieve must be admitted (%v %s %s)", err, cause, ln)
	}

	// LINK 2: the dweller stays out while the retrieve owns the corridor.
	d.EvaluateLaneReleases(wall.ID)
	mid, err := db.GetOrder(dweller.ID)
	testutil.MustNoErr(t, err, "reload the dweller")
	if !IsGateStaged(mid) {
		t.Fatalf("the dweller was released into %s while a ModeDig holder owned it (status=%s) — "+
			"exempting the retrieve from the dweller's row must not exempt the dweller from the "+
			"retrieve's", wall.Name, mid.Status)
	}

	// LINK 3: the retrieve takes its bin out and lets the lane go.
	testutil.MustNoErr(t, execOne(db, `UPDATE bins SET node_id=NULL WHERE id=$1`, deeper.ID),
		"the retrieve lifts the deeper bin")
	testutil.MustNoErr(t, execOne(db, `UPDATE orders SET status='confirmed' WHERE id=$1`, retrieve.ID),
		"the retrieve completes")
	_, rlErr := reservations.ReleaseLanesByOwner(db.DB, retrieve.ID)
	testutil.MustNoErr(t, rlErr, "release its lanes")

	// The sealing guard that refused the dweller — "somebody is coming for that
	// bin" — no longer holds, so the re-bind resolves.
	if _, rErr := db.FindStoreSlotInLaneExcluding(wall.ID, dweller.ID); rErr != nil {
		t.Fatalf("the dweller's re-bind is STILL refused after the retrieve took its bin out and "+
			"released the lane: %v. The cycle is not broken — only its first refusal was.", rErr)
	}
}
