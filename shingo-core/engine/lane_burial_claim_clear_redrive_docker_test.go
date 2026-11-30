//go:build docker

package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/fleet/simulator"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// The burial guard's named releaser. The guard refuses a store slot in front
// of a hard-claimed bin, a pure function of bins.claimed_by
// (TestBurialGuard_ClearedClaimReopensTheLane), and when every lane refuses the
// group parks the order (TestBurialDivert_AllLanesClosedParksUnderTheExistingShape).
// What un-parks it must be the claim-clear event, as for lane occupancy
// (lane_unification_redrive_docker_test.go): a store arriving while a claim is
// out would otherwise sit up to the periodic sweep's minute after the lane
// reopened, on the busiest path in the system.

// closedGroup builds an NGRP with n LANEs of two depth-ordered slots each and
// hard-claims a bin in every lane's deep slot (the state between
// ConfirmForDispatch and arrival), so each lane's only free slot is in front of
// a bin a robot is en route to and every lane closes. Two lanes, because the
// rule is "all candidate lanes carry hard claims". Returns the group, the
// lanes, and the claim-holding order per lane.
func closedGroup(t *testing.T, db *store.DB, prefix, payloadCode string, n int) (grp *nodes.Node, lanes []*nodes.Node, holders []*orders.Order) {
	t.Helper()
	grpType, err := db.GetNodeTypeByCode(protocol.NodeClassNGRP)
	testutil.MustNoErr(t, err, "get NGRP type")
	laneType, err := db.GetNodeTypeByCode(protocol.NodeClassLANE)
	testutil.MustNoErr(t, err, "get LANE type")

	grp = &nodes.Node{Name: prefix + "-GRP", NodeTypeID: &grpType.ID, Enabled: true, IsSynthetic: true}
	testutil.MustNoErr(t, db.CreateNode(grp), "create group")

	for i := 1; i <= n; i++ {
		testdb.MarkGroup(t, db, grp.ID)
		lane := &nodes.Node{
			Name: fmt.Sprintf("%s-L%d", prefix, i), NodeTypeID: &laneType.ID,
			ParentID: &grp.ID, Enabled: true, IsSynthetic: true,
		}
		testutil.MustNoErr(t, db.CreateNode(lane), "create lane")
		var deep *nodes.Node
		for d := 1; d <= 2; d++ {
			depth := d
			s := &nodes.Node{Name: fmt.Sprintf("%s-L%d-S%d", prefix, i, d), ParentID: &lane.ID, Enabled: true, Depth: &depth}
			testutil.MustNoErr(t, db.CreateNode(s), "create slot")
			deep = s
		}
		bin := testdb.CreateBinAtNode(t, db, payloadCode, deep.ID, fmt.Sprintf("%s-DEEP-%d", prefix, i))
		holder := testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.Status = "in_transit"
			o.EdgeUUID = fmt.Sprintf("%s-holder-%d", strings.ToLower(prefix), i)
		})
		testdb.ClaimBinForTest(t, db, bin.ID, holder.ID)

		lanes = append(lanes, lane)
		holders = append(holders, holder)
	}
	return grp, lanes, holders
}

// requireLaneClosedByClaim asserts the guard is what is refusing this lane —
// not a full lane, not an unreachable deep slot. Both of those refuse too, and
// a fixture that drifted into one of them would park the order for a reason
// that has nothing to do with claims, leaving the release below proving nothing.
func requireLaneClosedByClaim(t *testing.T, db *store.DB, lane *nodes.Node) {
	t.Helper()
	got, err := db.FindStoreSlotInLane(lane.ID)
	if err == nil {
		t.Fatalf("lane %s offered slot %s — the guard is not refusing it and this test is vacuous",
			lane.Name, got.Name)
	}
	if !errors.Is(err, nodes.ErrLaneClosedByClaim) {
		t.Fatalf("lane %s refused with %v, want ErrLaneClosedByClaim — a full lane or a stranded "+
			"deep slot refuses as well, and neither of those reopens when a claim clears", lane.Name, err)
	}
}

// TestBurialGuard_ClaimClearEventRedrivesAParkedStore pins that the claim-clear
// event releases a store the burial guard parked (every lane closed by a hard
// claim, the park asserted): cancelling one holder clears its claim in the
// status write's transaction and re-drives the scanner, and the dropoff names
// that lane, the other still closed.
//
// MUTATION A (verified): drop EventOrderCancelled from triggerFulfillment's
// subscriptions in wiring.go: the order stays queued and this times out.
// MUTATION B (verified): delete TerminalizeOrder's claim clear: the fixture
// check fires ("still refusing after its claim cleared"), not the wait.
func TestBurialGuard_ClaimClearEventRedrivesAParkedStore(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	sd := testdb.SetupStandardData(t, db)
	grp, lanes, holders := closedGroup(t, db, "BGRD", sd.Payload.Code, 2)
	for _, l := range lanes {
		requireLaneClosedByClaim(t, db, l)
	}

	// The bin the store carries, at the line it is being pushed out of.
	testdb.CreateBinAtNode(t, db, sd.Payload.Code, sd.LineNode.ID, "BGRD-STORED")

	eng := newTestEngine(t, db, simulator.New())
	// Intake parks its own wait decision (intake-resolve) without an acquire; the
	// scan that follows offers the order the group and re-parks it under the
	// resolver's cause (C1: that scan is the next pass, not one inside the door).
	eng.Dispatcher().HandleComplexOrderRequest(testEnvelope(), &protocol.ComplexOrderRequest{
		OrderUUID:   "bgrd-store",
		PayloadCode: sd.Payload.Code,
		Quantity:    1,
		Steps: []protocol.ComplexOrderStep{
			{Action: "pickup", Node: sd.LineNode.Name},
			{Action: "dropoff", Node: grp.Name},
		},
	})
	eng.RunFulfillmentScan()

	parked, err := db.GetOrderByUUID("bgrd-store")
	if err != nil || parked == nil {
		t.Fatalf("reload parked order: %v", err)
	}
	if !protocol.IsAcquiring(parked.Status) {
		t.Fatalf("status = %q, want it parked and waiting — the store found room in a group whose "+
			"every lane is closed by a claim, so the guard is not reaching this path and the rest "+
			"of this test is vacuous", parked.Status)
	}
	if parked.QueueCause != "ngrp-resolve" {
		t.Errorf("queue_cause = %q, want ngrp-resolve", parked.QueueCause)
	}
	if !strings.Contains(parked.QueueReason, grp.Name) {
		t.Errorf("queue_reason = %q, want the group's name in it — the operator sentence is built "+
			"from the resolver's message and the classifier reads the group out of it by substring",
			parked.QueueReason)
	}

	// ── One claim clears ──────────────────────────────────────────────────
	// Cancelling releases the holder's claim in the same transaction as the
	// status write; the event is what tells the scanner to look again.
	if _, err := db.TerminalizeOrder(holders[0].ID, protocol.StatusCancelled, "test: claim holder cancelled"); err != nil {
		t.Fatalf("terminalize claim holder: %v", err)
	}
	if _, err := db.FindStoreSlotInLane(lanes[0].ID); err != nil {
		t.Fatalf("fixture: lane %s is still refusing after its claim cleared (%v) — TerminalizeOrder "+
			"should have released claimed_by in its own transaction", lanes[0].Name, err)
	}
	// The sibling stays shut, so there is exactly one place this order can go.
	requireLaneClosedByClaim(t, db, lanes[1])

	eng.Events.Emit(Event{Type: EventOrderCancelled, Payload: OrderCancelledEvent{
		OrderID:  holders[0].ID,
		EdgeUUID: holders[0].EdgeUUID,
	}})

	// Seconds, against a 60s sweep: this is the event's doing.
	// Sent, not exactly dispatched: on a free marked lane the gate opens at once
	// and appends, so the order is already in_transit.
	released := waitUntilSent(t, db, "bgrd-store", 10*time.Second)

	if !strings.HasPrefix(released.DeliveryNode, lanes[0].Name+"-") {
		t.Errorf("dropoff = %q, want a slot in %s — the reopened lane is the only one the guard "+
			"stopped refusing, so a bin landing anywhere else means the order was re-driven by "+
			"something other than the claim clearing", released.DeliveryNode, lanes[0].Name)
	}
	// The park sentence must go, polled rather than read once: the queue-reason
	// clear lands after the status write inside the fleet handover, so a reader
	// on `dispatched` can see a row mid-dispatch. A sentence that survives (a
	// live job showing a stale wait) fails, and the message says which.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if o, rErr := db.GetOrderByUUID("bgrd-store"); rErr == nil && o != nil && o.QueueReason == "" {
			released = o
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if released.QueueReason != "" {
		t.Errorf("queue_reason = %q, still set 5s after dispatch — a dispatched order carrying its "+
			"park sentence shows the operator a stale wait on a live job", released.QueueReason)
	}

	// END-OF-SCENARIO LEDGER SWEEP. The cancelled holder must be left holding
	// nothing — not the bin claim this test watched, and not the confirmed
	// reservation underneath it, which is the half that would keep the bin
	// unfindable while the lane read open. See testdb.AssertNoOrphanedHolds.
	testdb.AssertNoOrphanedHolds(t, db)
}
