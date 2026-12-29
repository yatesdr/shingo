//go:build docker

package dispatch

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// These tests hold the acceptance arm's blocker question (acceptanceDigNeeded
// asks blockersSpokenFor) and the wait parkOnClaimedBlocker writes for a
// gate-staged dweller behind a claimed blocker. A stopped claimant is a
// person's job: the dig is still refused (binIsUnclaimed refuses any claim at
// plan time, the claim CAS refuses foreign claims, ReleaseOrphanedClaims frees
// only terminal claimants' claims), and the wait names the stopped order.

// stallClaimant walks an order's updated_at back past the stall window without
// touching its status or its claim: "stopped but not terminated", a state the
// ordinary lifecycle does not produce.
func stallClaimant(t *testing.T, db *store.DB, claimantID int64) {
	t.Helper()
	stale := clock.Now().UTC().Add(-2 * claimantStallWindow)
	_, err := db.DB.Exec(`UPDATE orders SET updated_at=$2 WHERE id=$1`, claimantID, stale)
	testutil.MustNoErr(t, err, "stall the claimant")
}

// terminalizeClaimantLeavingItsClaim writes a terminal status directly and leaves
// the claim standing. TerminalizeOrder releases the claim in the same transaction,
// so the ordinary path cannot produce this row — but the state is real, which is
// why ReleaseOrphanedClaims exists at all, and between the two the gate is looking
// at a claim whose owner has ended.
func terminalizeClaimantLeavingItsClaim(t *testing.T, db *store.DB, claimantID int64) {
	t.Helper()
	_, err := db.DB.Exec(`UPDATE orders SET status='failed' WHERE id=$1`, claimantID)
	testutil.MustNoErr(t, err, "terminalize the claimant")
}

// claimedWallFixture builds the shape both tests need: a diggable lane in a group
// with somewhere to park blockers, one bin walling the entry, and an order holding
// that bin. Returns the lane, the entry slot behind the wall, the wall bin and the
// claimant.
func claimedWallFixture(t *testing.T, db *store.DB, tag string) (
	lane, entry *nodes.Node, wallBin int64, claimant *orders.Order) {
	t.Helper()
	laneNode, _, w, _, bp := clearLaneFixture(t, db, tag)
	bin := testdb.CreateBinAtNode(t, db, bp.Code, w[0].ID, tag+"-WALL")
	claimant = testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = tag + "-claimant"
		o.SourceNode = w[0].Name
		o.Status, o.VendorOrderID = protocol.StatusDispatched, "sg-"+tag+"-claimant"
	})
	testdb.ClaimBinForTest(t, db, bin.ID, claimant.ID)
	return laneNode, w[1], bin.ID, claimant
}

// stoppedBlockerAlarms lists the recovery-action rows filed against one accused
// order. A list, not a boolean: the alarm fires once, not once per pass.
func stoppedBlockerAlarms(t *testing.T, db *store.DB, accused int64) []string {
	t.Helper()
	actions, err := db.ListRecoveryActions(200)
	testutil.MustNoErr(t, err, "read recovery actions")
	var filed []string
	for _, a := range actions {
		if a.Action == StoppedBlockerAction && a.TargetID == accused {
			filed = append(filed, a.Detail)
		}
	}
	return filed
}

// TestAcceptanceDig_TellsASlowClaimantFromAStoppedOne holds that the acceptance
// arm asks blockersSpokenFor, not a bare ClaimedBy read: it summons a dig when
// the claimant has stopped and not while it moves. Only the positive direction
// tells the two reads apart, since both say "no dig" for a live claim.
//
// MUTATION: in acceptanceDigNeeded, refuse any claimed blocker (binIsUnclaimed)
// in place of blockersSpokenFor; the stopped case returns false.
//
// Scar: the arm once read `ClaimedBy == nil`, which reads the same for a robot
// driving the bin out and for an order stopped an hour ago. A stale claim held
// the dig off forever, and no timer ends a gate-staged dweller's wait.
func TestAcceptanceDig_TellsASlowClaimantFromAStoppedOne(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		tag     string
		stop    func(t *testing.T, db *store.DB, id int64)
		wantDig bool
		because string
	}{
		{
			name:    "the claimant is moving, so somebody IS coming",
			tag:     "AL-LIVE",
			stop:    func(*testing.T, *store.DB, int64) {},
			wantDig: false,
			because: "a hard claim on a moving order means a robot is carrying that bin out. The " +
				"lane clears itself and an excavation would be racing a robot for a bin it is " +
				"already holding.",
		},
		{
			name:    "the claimant has stopped without terminating",
			tag:     "AL-STOP",
			stop:    stallClaimant,
			wantDig: true,
			because: "the claim's holder has not advanced inside the stall window, so it is not a " +
				"releaser. Reading it as one is what suppressed the dig forever (§R.98 stage C, " +
				"ruled on the dissolve path and left unapplied here until 2e).",
		},
		{
			name:    "the claimant has ended and left its claim behind",
			tag:     "AL-TERM",
			stop:    terminalizeClaimantLeavingItsClaim,
			wantDig: true,
			because: "a terminal order carries nothing out. Its claim is a leftover the orphan sweep " +
				"will clear, and until it does nobody is coming for that bin.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testDBShared(t)
			d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

			lane, entry, _, claimant := claimedWallFixture(t, db, tc.tag)
			dweller := testdb.CreateOrder(t, db, func(o *orders.Order) {
				o.EdgeUUID = tc.tag + "-dweller"
				o.Status = protocol.StatusStaged
			})
			tc.stop(t, db, claimant.ID)

			_, got := d.acceptanceDigNeeded(lane, gateCandidate{
				order: dweller, node: entry, retrieve: true,
			})
			if got != tc.wantDig {
				t.Fatalf("acceptanceDigNeeded = %v for a wall whose claimant %d is %q, want %v.\n%s",
					got, claimant.ID, tc.name, tc.wantDig, tc.because)
			}
		})
	}
}

// TestAcceptanceDig_AStagedClaimantPastTheStallWindowIsComing: a cart
// hard-claimed by a plain retrieve staged at the lane's waiting spot for longer
// than claimantStallWindow, as a robot waiting its turn stands. The burial guard
// (FindStoreSlotInLane) and the dig proposal (blockersSpokenFor) both count it
// as coming: no dig is proposed for a dweller behind it, and the claimant is not
// reported stopped: a healthy waiting order is not reported stalled.
// MUTATION (verified): drop the IsGateStaged arm from claimantWaitsItsTurn: the
// dig assertion fails. Pass guard=false to findStoreSlot from
// FindStoreSlotInLaneExcluding: the burial-guard assertion fails.
func TestAcceptanceDig_AStagedClaimantPastTheStallWindowIsComing(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	lane, _, w, _, bp := clearLaneFixture(t, db, "AL-STAGED")
	cart := testdb.CreateBinAtNode(t, db, bp.Code, w[1].ID, "AL-STAGED-CART")
	claimant := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "al-staged-claimant"
		o.SourceNode = w[1].Name
		o.Status, o.VendorOrderID = protocol.StatusDispatched, "sg-al-staged-claimant"
	})
	testdb.ClaimBinForTest(t, db, cart.ID, claimant.ID)
	claimant = setSteps(t, db, claimant, []resolvedStep{
		{Action: protocol.ActionWait, Node: "AL-STAGED-GRP-WAIT", WaitKind: WaitKindLane, WaitLane: lane.ID},
		{Action: protocol.ActionPickup, Node: w[1].Name},
	})
	markStaged(t, db, claimant.ID)
	stallClaimant(t, db, claimant.ID)
	if c := reloadOrder(t, db, claimant.ID); !IsGateStaged(c) || c.Status != protocol.StatusStaged {
		t.Fatalf("fixture: the claimant is %s and gate-staged=%v, want a robot staged at the mark",
			c.Status, IsGateStaged(c))
	}
	dweller := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "al-staged-dweller"
		o.Status = protocol.StatusStaged
	})

	// The burial guard: somebody is coming for the cart, so the free slot in
	// front of it is closed to stores.
	if got, err := db.FindStoreSlotInLane(lane.ID); !errors.Is(err, nodes.ErrLaneClosedByClaim) {
		t.Fatalf("the store slot read gave %v, %v; want ErrLaneClosedByClaim: the burial guard counts "+
			"the staged claimant's claim as coming", got, err)
	}

	// The dig proposal: the staged claimant is coming, so no dig.
	if _, dig := d.acceptanceDigNeeded(lane, gateCandidate{order: dweller, node: w[2], retrieve: true}); dig {
		t.Fatalf("acceptanceDigNeeded = true: the dig proposal read the claimant %d, a robot staged at "+
			"the lane's waiting spot for its turn, as nobody coming, and proposed digging out the cart "+
			"it is waiting to collect", claimant.ID)
	}
	d.summonOwnDigs(lane, acceptanceRequest{order: dweller, entry: w[2]})
	after := reloadOrder(t, db, dweller.ID)
	if after.QueueCause != string(CauseDigBlockerClaimed) {
		t.Errorf("the dweller waits under %q, want %q: the staged claimant is coming for its cart",
			after.QueueCause, CauseDigBlockerClaimed)
	}
	if filed := stoppedBlockerAlarms(t, db, claimant.ID); len(filed) != 0 {
		t.Errorf("%d stopped-blocker alarms name the staged claimant %d, want 0: a person is called "+
			"for a robot that is waiting its turn", len(filed), claimant.ID)
	}
}

// TestSummonOwnDigs_StoppedBlockerNamesTheOrderAndCallsAHuman holds the wait
// parkOnClaimedBlocker writes. The dig is refused either way (the plan-time
// pre-check takes no hard claim). A live holder is congestion and stays quiet;
// a stopped holder has no machine releaser, so the wait carries
// CauseDigBlockerStopped, names the order, and files one StoppedBlockerAction
// row, not one per pass.
//
// MUTATION: make parkOnClaimedBlocker write CauseDigBlockerClaimed whatever
// claimantStopped says; the stopped case fails on the cause, the order id in the
// sentence, and the missing alarm row.
func TestSummonOwnDigs_StoppedBlockerNamesTheOrderAndCallsAHuman(t *testing.T) {
	t.Parallel()

	t.Run("a moving claimant is ordinary congestion and stays quiet", func(t *testing.T) {
		t.Parallel()
		db := testDBShared(t)
		d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

		lane, entry, _, claimant := claimedWallFixture(t, db, "SB-LIVE")
		dweller := testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.EdgeUUID = "sb-live-dweller"
			o.Status = protocol.StatusStaged
		})

		d.summonOwnDigs(lane, acceptanceRequest{order: dweller, entry: entry})

		after := reloadOrder(t, db, dweller.ID)
		if after.QueueCause != string(CauseDigBlockerClaimed) {
			t.Errorf("the wait is %q, want %q — a robot is carrying that bin out and the wait ends "+
				"when it does", after.QueueCause, CauseDigBlockerClaimed)
		}
		if n := stoppedBlockerAlarms(t, db, claimant.ID); len(n) != 0 {
			t.Errorf("%d stopped-blocker alarm(s) filed against order %d, which is MOVING. Calling "+
				"an engineer out for ordinary congestion is how an alarm stops being read at all "+
				"— and §R.115a's watch item is exactly this rate.", len(n), claimant.ID)
		}
	})

	t.Run("an ended claimant is the sweep's job, not a person's", func(t *testing.T) {
		t.Parallel()
		db := testDBShared(t)
		d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

		lane, entry, _, claimant := claimedWallFixture(t, db, "SB-TERM")
		dweller := testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.EdgeUUID = "sb-term-dweller"
			o.Status = protocol.StatusStaged
		})
		terminalizeClaimantLeavingItsClaim(t, db, claimant.ID)

		d.summonOwnDigs(lane, acceptanceRequest{order: dweller, entry: entry})

		after := reloadOrder(t, db, dweller.ID)
		if after.QueueCause != string(CauseDigBlockerClaimed) {
			t.Errorf("the wait is %q, want %q — a claim left behind by a TERMINAL order has a "+
				"machine releaser (ReleaseOrphanedClaims), so it is not a person's job",
				after.QueueCause, CauseDigBlockerClaimed)
		}
		if n := stoppedBlockerAlarms(t, db, claimant.ID); len(n) != 0 {
			t.Errorf("%d stopped-blocker alarm(s) filed against order %d, which has ENDED. The "+
				"orphan sweep clears its claim on the next pass; calling a human out to watch a "+
				"sweep run is the false-alarm class §R.115a says to keep countable.",
				len(n), claimant.ID)
		}
	})

	t.Run("a stopped claimant names the order and calls a human, once", func(t *testing.T) {
		t.Parallel()
		db := testDBShared(t)
		d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

		lane, entry, wallBin, claimant := claimedWallFixture(t, db, "SB-STOP")
		dweller := testdb.CreateOrder(t, db, func(o *orders.Order) {
			o.EdgeUUID = "sb-stop-dweller"
			o.Status = protocol.StatusStaged
		})
		stallClaimant(t, db, claimant.ID)

		d.summonOwnDigs(lane, acceptanceRequest{order: dweller, entry: entry})

		after := reloadOrder(t, db, dweller.ID)
		// (a) The congestion cause promises the holder finishes carrying the blocker
		// out, a releaser that cannot fire for a stopped holder.
		if after.QueueCause != string(CauseDigBlockerStopped) {
			t.Fatalf("the wait is %q, want %q. Order %d holds bin %d and has not moved for longer "+
				"than the stall window: no robot is coming, the claim CAS will not take it, and "+
				"the orphan sweep only reaches TERMINAL holders.",
				after.QueueCause, CauseDigBlockerStopped, claimant.ID, wallBin)
		}
		// (b) The order id is in the sentence, so nobody has to go looking.
		if want := fmt.Sprintf("order %d", claimant.ID); !strings.Contains(after.QueueReason, want) {
			t.Errorf("the operator sentence is %q and does not contain %q. A wait whose releaser "+
				"is a person has to say WHICH row that person opens.", after.QueueReason, want)
		}
		// (c) One alarm row, carrying the accused order and its last-movement age,
		// so a false alarm is one row to check.
		filed := stoppedBlockerAlarms(t, db, claimant.ID)
		if len(filed) != 1 {
			t.Fatalf("%d stopped-blocker alarm(s) filed against order %d, want exactly 1. A wait "+
				"whose releaser is a person is worth nothing if the person cannot see it.",
				len(filed), claimant.ID)
		}
		if !strings.Contains(filed[0], fmt.Sprintf("%d", claimant.ID)) {
			t.Errorf("the alarm does not name the accused order %d:\n  %s", claimant.ID, filed[0])
		}
		if !strings.Contains(filed[0], "has not moved for") {
			t.Errorf("the alarm does not carry how long the accused order has been standing "+
				"still:\n  %s\nThat number is what makes a false alarm cheap to dismiss, and "+
				"§R.115a accepted the false-alarm risk on exactly that basis.", filed[0])
		}

		// (d) The arm re-runs on every lane event; the alarm must not file again
		// while the operator's wait already says the same thing.
		d.summonOwnDigs(lane, acceptanceRequest{order: reloadOrder(t, db, dweller.ID), entry: entry})
		if again := stoppedBlockerAlarms(t, db, claimant.ID); len(again) != 1 {
			t.Errorf("%d alarm(s) after a second identical pass, want still 1 — the alarm rides the "+
				"EDGE of the wait (setQueueReason's unchanged short-circuit), not the pass",
				len(again))
		}
	})
}

// reloadOrder re-reads an order, because every assertion here is about what was
// PERSISTED rather than about the in-memory copy the arm mutated.
func reloadOrder(t *testing.T, db *store.DB, id int64) *orders.Order {
	t.Helper()
	o, err := db.GetOrder(id)
	testutil.MustNoErr(t, err, "reload order")
	if o == nil {
		t.Fatalf("order %d vanished", id)
	}
	return o
}
