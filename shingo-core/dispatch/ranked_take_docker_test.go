//go:build docker

package dispatch

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
	"shingocore/store/reservations"
)

// promiseHolder is an order holding a bin the way a demand holds one before a
// robot is committed: a pending reservation and the pointer, no claimed_by.
// It is the holder the ranked take contests and the claim CAS cannot see (it
// refuses claimed bins, and a promise-holder has none).
func promiseHolder(t *testing.T, db *store.DB, uuid string, priority int, binID int64) *orders.Order {
	t.Helper()
	o := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = uuid
		o.OrderType = OrderTypeRetrieve
		o.Status = StatusPending
		o.Priority = priority
	})
	testutil.MustNoErr(t, reservations.Acquire(db.DB, o.ID, o.ID, binID, "test-promise"), "the holder's promise")
	testdb.HoldCart(t, db, o.ID, binID)
	got, err := db.GetOrder(o.ID)
	testutil.MustNoErr(t, err, "re-read the holder")
	return got
}

// holdShapeOf is what an order holds right now: pointer, reservations, claims.
type holdShapeOf struct {
	binID    int64
	res      int
	binClaim int
}

func holdsOf(t *testing.T, db *store.DB, orderID int64) holdShapeOf {
	t.Helper()
	var h holdShapeOf
	o, err := db.GetOrder(orderID)
	testutil.MustNoErr(t, err, "read the order")
	if testdb.OnlyCart(t, o) != nil {
		h.binID = *testdb.OnlyCart(t, o)
	}
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT COUNT(*) FROM reservations WHERE order_id=$1 AND resource_kind='bin'`, orderID).Scan(&h.res),
		"count the order's bin reservations")
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT COUNT(*) FROM bins WHERE claimed_by=$1`, orderID).Scan(&h.binClaim), "count the order's claims")
	return h
}

// digAgainstBlocker builds the one shape every test below needs: a bin standing
// in a lane, a compound parent whose dig must move it, and one child leg that
// names it. Returns the parent and the children slice ready for
// testdb.CreateCompoundChildren.
func digAgainstBlocker(t *testing.T, db *store.DB, prefix string, parentPriority int, blocker *bins.Bin) (*orders.Order, []store.CompoundChild) {
	t.Helper()
	parent := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = prefix + "-parent"
		o.OrderType = OrderTypeRetrieve
		o.Status = StatusReshuffling
		o.Priority = parentPriority
	})
	leg := &orders.Order{
		EdgeUUID:      prefix + "-leg",
		StationUID:    "line-1",
		OrderType:     OrderTypeMove,
		Status:        StatusPending,
		Quantity:      1,
		ParentOrderID: &parent.ID,
		Sequence:      1,
	}
	leg.HoldFromBirth(blocker.ID)
	return parent, []store.CompoundChild{{Order: leg}}
}

// blockerBin makes a bin at a fresh node for a dig to be blocked by.
func blockerBin(t *testing.T, db *store.DB, prefix string) *bins.Bin {
	t.Helper()
	sd := testdb.SetupStandardData(t, db)
	node := &nodes.Node{Name: prefix + "-SLOT", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(node), "create the blocker's node")
	return testdb.CreateBinAtNode(t, db, sd.Payload.Code, node.ID, prefix+"-BLOCKER")
}

// TestRankedTake_AnOutrankedDigBacksOutWhole: a dig is not a privileged move: a
// blocker is positional, which says which bin, not whose turn, so the take goes
// by the demand ranking and a dig that loses backs out whole.
func TestRankedTake_AnOutrankedDigBacksOutWhole(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	blocker := blockerBin(t, db, "RANKOUT")
	holder := promiseHolder(t, db, "rankout-holder", 5, blocker.ID)
	parent, children := digAgainstBlocker(t, db, "rankout", 0, blocker)

	before := holdsOf(t, db, holder.ID)

	_, err := testdb.CreateCompoundChildren(t, db, children, nil)
	if err == nil {
		t.Fatal("the dig's parent is outranked by the bin's holder; the steal must refuse")
	}
	var refused *store.BlockerClaimedError
	if !errors.As(err, &refused) {
		t.Fatalf("refusal error = %T (%v), want a *store.BlockerClaimedError — the caller's park "+
			"disposition keys on the type, so an untyped refusal fails the dig instead of parking it", err, err)
	}
	if refused.HolderID != holder.ID {
		t.Errorf("the refusal names holder %d, want %d — the park's operator sentence is built from "+
			"this, and a wait that cannot say whose bin it is waiting on is a wait nobody can chase",
			refused.HolderID, holder.ID)
	}

	// The refusal aborts the transaction: declining to un-point one holder
	// would fall through the claim CAS (which refuses only claimed bins), and
	// supersedeBinLedger would wipe the winner's ledger for the bin, leaving
	// the winner pointing at a bin it no longer holds.
	after := holdsOf(t, db, holder.ID)
	if after != before {
		t.Errorf("the holder's holds changed across a REFUSED steal: before %+v, after %+v.\n"+
			"It won the contest. A refusal that lets the transaction continue wipes its ledger row "+
			"and leaves its pointer — the pointer wedge, built for the order that won.", before, after)
	}
	if after.binID != blocker.ID || after.res != 1 {
		t.Errorf("the winner holds %+v, want its pointer at bin %d and one reservation", after, blocker.ID)
	}

	// And nothing of the dig's survives: no children, no claims, no ledger rows.
	var kids int
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT COUNT(*) FROM orders WHERE parent_order_id=$1`, parent.ID).Scan(&kids), "count children")
	if kids != 0 {
		t.Errorf("the aborted dig left %d child order(s) behind — the whole hand unwinds or the "+
			"plan is half-written", kids)
	}
	dig := holdsOf(t, db, parent.ID)
	if dig.res != 0 || dig.binClaim != 0 {
		t.Errorf("the aborted dig's parent still holds %+v, want nothing. A WAITING DIG HOLDS "+
			"NOTHING: it leaves so the holder can actually get in, or the wait is a deadlock with "+
			"extra steps.", dig)
	}
}

// TestRankedTake_TheWinningPathIsUnchanged: an outranking dig steals
// set-valued, pointer cleared, ledger superseded, asserted from the gate's side
// so a tightening of the comparator cannot stop digs plant-wide.
func TestRankedTake_TheWinningPathIsUnchanged(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	blocker := blockerBin(t, db, "RANKWIN")
	holder := promiseHolder(t, db, "rankwin-holder", 0, blocker.ID)
	parent, children := digAgainstBlocker(t, db, "rankwin", 5, blocker)

	_, err := testdb.CreateCompoundChildren(t, db, children, nil)
	testutil.MustNoErr(t, err, "the dig outranks the holder; the steal must proceed")

	after := holdsOf(t, db, holder.ID)
	if after.binID != 0 {
		t.Errorf("the beaten holder still points at bin %d. The un-point is what sends it back "+
			"through the finder to re-resolve; left pointed it re-enters through dispatchHeldBin, "+
			"which never re-acquires.", after.binID)
	}
	// The leg claims the blocker at its handover, not at birth.
	var claimedBy *int64
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT claimed_by FROM bins WHERE id=$1`, blocker.ID).Scan(&claimedBy), "read the blocker's claim")
	if claimedBy != nil {
		t.Errorf("the blocker is claimed by %d at the dig's birth — a leg waiting its turn holds nothing", *claimedBy)
	}
	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "begin the leg's handover")
	testutil.MustNoErr(t, store.ClaimCompoundLegBinTx(tx, blocker.ID, children[0].Order.ID, parent.ID),
		"the leg's handover claims the blocker")
	testutil.MustNoErr(t, tx.Commit(), "commit the handover")
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT claimed_by FROM bins WHERE id=$1`, blocker.ID).Scan(&claimedBy), "read the blocker's claim")
	if claimedBy == nil || *claimedBy != children[0].Order.ID {
		t.Errorf("the winning dig's leg did not claim the blocker at its handover (claimed_by %v)", claimedBy)
	}
}

// TestRankedTake_ALegRanksOnItsParent: the same leg wins or loses by whose
// demand it presents. On its own row a leg is priority 0 and the youngest
// timestamp in the plant, so it would lose to any promise-holder.
func TestRankedTake_ALegRanksOnItsParent(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	blocker := blockerBin(t, db, "RANKLEG")
	holder := promiseHolder(t, db, "rankleg-holder", 3, blocker.ID)
	// The PARENT carries the priority; the leg's own row has none, and its
	// created_at is later than the holder's. On its own row it loses both ways.
	_, children := digAgainstBlocker(t, db, "rankleg", 5, blocker)

	_, err := testdb.CreateCompoundChildren(t, db, children, nil)
	testutil.MustNoErr(t, err, "a leg of a priority-5 parent must beat a priority-3 promise-holder")

	if after := holdsOf(t, db, holder.ID); after.binID != 0 {
		t.Errorf("the priority-3 holder kept its pointer, so the leg was ranked on its OWN row " +
			"(priority 0, youngest in the plant) rather than on its parent's. Every dig in the " +
			"plant loses forever that way.")
	}
}

// TestRankedTake_EqualRankGoesToTheOlder pins the tie-break, which is what makes
// progress a guarantee: created_at is stamped once by the INSERT and no writer
// restamps it, so a demand that keeps losing ages toward the front of its class
// instead of two demands trading one bin forever.
func TestRankedTake_EqualRankGoesToTheOlder(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	blocker := blockerBin(t, db, "RANKTIE")
	holder := promiseHolder(t, db, "ranktie-holder", 0, blocker.ID)
	parent, children := digAgainstBlocker(t, db, "ranktie", 0, blocker)
	// The dig's demand is OLDER than the holder's, at equal priority.
	_, err := db.DB.Exec(`UPDATE orders SET created_at = NOW() - INTERVAL '2 hours' WHERE id=$1`, parent.ID)
	testutil.MustNoErr(t, err, "age the dig's parent")

	if _, err := testdb.CreateCompoundChildren(t, db, children, nil); err != nil {
		t.Fatalf("an older demand at equal priority must win the bin: %v", err)
	}
	if after := holdsOf(t, db, holder.ID); after.binID != 0 {
		t.Error("the younger holder kept the bin against an older demand at the same priority")
	}
}

// TestRankedTake_AnEqualAndYoungerDigYields is the tie's other side: at equal
// priority the newer dig yields. A tie going to the challenger would let two
// demands take the bin from each other on alternate passes.
func TestRankedTake_AnEqualAndYoungerDigYields(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	blocker := blockerBin(t, db, "RANKYOUNG")
	holder := promiseHolder(t, db, "rankyoung-holder", 0, blocker.ID)
	_, err := db.DB.Exec(`UPDATE orders SET created_at = NOW() - INTERVAL '2 hours' WHERE id=$1`, holder.ID)
	testutil.MustNoErr(t, err, "age the holder's demand")
	_, children := digAgainstBlocker(t, db, "rankyoung", 0, blocker)

	if _, err := testdb.CreateCompoundChildren(t, db, children, nil); err == nil {
		t.Fatal("a younger dig at equal priority must yield to the incumbent")
	}
	if after := holdsOf(t, db, holder.ID); after.binID != blocker.ID || after.res != 1 {
		t.Errorf("the older incumbent lost something to a refused steal: %+v", after)
	}
}

// TestRankedTake_TheParkNamesItsOwnCause pins the outranked disposition end to
// end, through the real planner.
//
// The cause must not be dig-blocker-claimed: that releaser is a robot finishing
// its drive, and a promise-holder has none. A wait naming the wrong releaser is
// worse than one naming none.
func TestRankedTake_TheParkNamesItsOwnCause(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	blocker := createTestBinAtNode(t, db, bp.Code, slots[0].ID, "RANKPARK-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "RANKPARK-TGT")
	holder := promiseHolder(t, db, "rankpark-holder", 9, blocker.ID)

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "rankpark-demand"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.Status = StatusQueued
	})
	d.planner.planBuriedReshuffle(demand, &BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID})

	got, err := db.GetOrder(demand.ID)
	testutil.MustNoErr(t, err, "re-read the demand")
	if got.QueueCause != string(CauseDigBlockerPromised) {
		t.Errorf("the outranked dig parked under %q, want %q.\n"+
			"dig-blocker-claimed's releaser is a robot's drive time; a promise-holder has no robot, "+
			"so reusing it tells an operator to wait for something that is not coming.",
			got.QueueCause, CauseDigBlockerPromised)
	}
	if got.QueueCode != string(protocol.QueueStorageRearranging) {
		t.Errorf("queue_code = %q, want %q", got.QueueCode, protocol.QueueStorageRearranging)
	}

	// A waiting dig holds nothing, so the holder can get in. The lane lock is a
	// mouth row in dig mode (reservations.AcquireLanesFor), so one count
	// answers both halves.
	var mouths int
	testutil.MustNoErr(t, db.DB.QueryRow(
		`SELECT COUNT(*) FROM reservations WHERE resource_kind='mouth' AND node_id=$1`,
		lane.ID).Scan(&mouths), "count mouth rows on the contested lane")
	if mouths != 0 {
		t.Errorf("the contested lane still carries %d mouth row(s) after the dig was outranked, "+
			"want none. A dig that waits while squatting on the corridor is a deadlock with extra "+
			"steps: the holder cannot get in to remove the very bin the dig is waiting on.", mouths)
	}
	// And it says who is ahead: nothing is moving, so the holder's id is what an
	// operator can act on. No dig is planned, so it waits for the carts in front.
	if want := FormatQueueSentence(protocol.QueueStorageRearranging,
		QueueParams{Lane: lane.Name, Payload: bp.Code, HolderOrderID: holder.ID, CartsInFront: true}); got.QueueReason != want {
		t.Errorf("the planner's park reads %q, want %q — the holder is the one fact this wait has "+
			"that the claimed one does not.", got.QueueReason, want)
	}
}

// TestRankedTake_ThePromisedCauseSurvivesTheWaitError: the same park through
// the door the scanner uses: Dispatcher.PlanBuriedReshuffle returns a
// ReshuffleWaitError and the scanner parks from it (Scanner.fulfill),
// re-deriving the cause over what the planner wrote. Both refusals carry codeBlockerClaimed
// (a persisted code that cannot split), so the promise/claim distinction
// travels on the error; without it the operator is told to wait for a robot's
// drive that is not coming.
func TestRankedTake_ThePromisedCauseSurvivesTheWaitError(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	blocker := createTestBinAtNode(t, db, bp.Code, slots[0].ID, "RANKWAIT-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "RANKWAIT-TGT")
	promiseHolder(t, db, "rankwait-holder", 9, blocker.ID)

	demand := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "rankwait-demand"
		o.OrderType = OrderTypeRetrieve
		o.PayloadCode = bp.Code
		o.Status = StatusQueued
	})

	err := d.PlanBuriedReshuffle(demand, &BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID})
	if err == nil {
		t.Fatal("an outranked dig must come back as a wait, not a success")
	}
	if !errors.Is(err, ErrReshuffleWait) {
		t.Fatalf("the refusal came back as %v, want a transient reshuffle wait — a park that reads "+
			"as structural fails the demand instead of queueing it", err)
	}
	if got := ReshuffleWaitCause(err); got != CauseDigBlockerPromised {
		t.Errorf("the wait error carries cause %q, want %q.\n"+
			"This is the value fulfillment/scanner.go parks from, and it lands on top of the cause "+
			"the planner wrote. dig-blocker-claimed's releaser is a robot finishing its drive; the "+
			"holder here has a promise and no robot, so the operator is pointed at a wait that will "+
			"never end that way.", got, CauseDigBlockerPromised)
	}
}

// TestSummonOwnDigs_AGateStagedDigYieldsWithoutCallingAHuman: a robot at a
// lane's mark digging its own corridor, whose blocker is promised to a demand
// that outranks it, goes through the one compound-creation door
// (CreateCompoundOrder, writeCompoundChildren, store.HoldLegTx) and yields.
// Its wait names its own releaser (dig-blocker-promised, not -claimed, whose
// sentence promises a robot carrying the wall out); no human is called
// (claimantStopped means nothing for a holder with no robot); and the corridor
// its robot stands in is kept.
func TestSummonOwnDigs_AGateStagedDigYieldsWithoutCallingAHuman(t *testing.T) {
	t.Parallel()
	db := testDBShared(t)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())

	lane, _, w, _, bp := clearLaneFixture(t, db, "GSYIELD")
	wall := testdb.CreateBinAtNode(t, db, bp.Code, w[0].ID, "GSYIELD-WALL")

	// The blocker is promised, not claimed: claimed_by is NULL, so the plan-time
	// pre-check passes it and the refusal comes from the ranked gate inside the
	// transaction. Priority 9 against the dweller's 0: the holder wins.
	holder := promiseHolder(t, db, "gsyield-holder", 9, wall.ID)

	steps := []resolvedStep{
		{Action: protocol.ActionWait, Node: "GSYIELD-WALL-WAIT", WaitKind: WaitKindLane, WaitLane: lane.ID},
		{Action: protocol.ActionPickup, Node: w[1].Name},
	}
	dweller := testdb.CreateOrder(t, db, func(o *orders.Order) {
		o.EdgeUUID = "gsyield-dweller"
		o.OrderType = OrderTypeComplex
		o.Coordinated = true
		o.Status = StatusStaged
		o.SourceNode = w[1].Name
	})
	dweller = setSteps(t, db, dweller, steps)
	// wait_index and vendor_order_id are not in orders.Create's column list, so a
	// fixture that only set them on the struct reloads as NOT gate-staged and the
	// shape under test quietly is not the shape under test.
	_, err := db.DB.Exec(`UPDATE orders SET wait_index=0, vendor_order_id=$2 WHERE id=$1`,
		dweller.ID, "gsyield-vendor")
	testutil.MustNoErr(t, err, "stage the dweller at its mark")
	dweller = reloadOrder(t, db, dweller.ID)
	if !IsGateStaged(dweller) {
		t.Fatal("fixture: the dweller is not gate-staged, so this is not the acceptance arm's shape")
	}

	// It took the corridor at resolve, in its own hand, and its robot stands in
	// it: the source hold its hand took, dig mode, tagged as the gate's, written
	// the way the hand writes it.
	testutil.MustNoErr(t, reservations.AcquireLanesFor(db.DB, dweller.ID, reservations.ModeDig,
		digAskerFor(dweller), nil, laneGateReservedBy, lane.ID), "fixture: the dweller's own source hold")

	d.summonOwnDigs(lane, acceptanceRequest{order: dweller, entry: w[1]})

	after := reloadOrder(t, db, dweller.ID)
	if after.QueueCause != string(CauseDigBlockerPromised) {
		t.Errorf("the wait is %q, want %q. Bin %d is promised to order %d, which outranks this dig "+
			"and has no robot — dig-blocker-claimed's releaser is a drive that has not started and "+
			"is not going to.", after.QueueCause, CauseDigBlockerPromised, wall.ID, holder.ID)
	}
	if filed := stoppedBlockerAlarms(t, db, holder.ID); len(filed) != 0 {
		t.Errorf("%d stopped-blocker alarm(s) filed against order %d, which is not stopped and has "+
			"no robot to have stopped — it is a demand ahead in the queue. RESOLVE-BY-HAND is for a "+
			"machine that should be moving.", len(filed), holder.ID)
	}
	// The yield keeps what the dweller's hand took and adds nothing: the dig's
	// lane is taken in the transaction that writes its legs, which the ranked
	// refusal rolled back, and the dweller keeps its own hand's row.
	rows, err := reservations.ActiveMouthRows(db.DB, lane.ID)
	testutil.MustNoErr(t, err, "read the lane's mouth rows")
	if len(rows) != 1 || rows[0].OrderID != dweller.ID || rows[0].ReservedBy != laneGateReservedBy {
		t.Errorf("lane %s holds %+v after the yield, want the dweller %d's own %q row and nothing else — "+
			"its robot is standing in that corridor's mouth, and a refused dig neither keeps an "+
			"excavation nor drops the hand's hold", lane.Name, rows, dweller.ID, laneGateReservedBy)
	}
}

// TestRankedTake_TheHoldersPickupWakesTheParkedDig is the releaser half, the
// twin of TestDig_BlockerLeavesTheLane_ThenDigs: the dig-blocker-promised row
// promises two machine arms (the holder takes its bin, or ends), and both are
// driven: the planner is called, the state the releaser event announces is
// written, and the planner is called again with no reset. The subscriptions
// are TestDeclaredReleaserEventsAreSubscribed's.
func TestRankedTake_TheHoldersPickupWakesTheParkedDig(t *testing.T) {
	t.Parallel()

	// parkedOnAPromise builds the yield: a promise-holder that outranks the dig,
	// a first attempt that refuses, and the cause on the row to prove WHICH
	// refusal it was. Returns the pieces the releaser arms need.
	parkedOnAPromise := func(t *testing.T, tag string) (
		d *Dispatcher, db *store.DB, dig, holder *orders.Order,
		blocker *bins.Bin, buried *BuriedError, shuffle []*nodes.Node) {
		t.Helper()
		db = testDB(t)
		_, lane, slots, shuffle, bp := setupNodeGroupWithShuffle(t, db)
		blocker = createTestBinAtNode(t, db, bp.Code, slots[0].ID, tag+"-BLK")
		target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, tag+"-TGT")
		holder = promiseHolder(t, db, tag+"-holder", 9, blocker.ID)
		d, _ = newTestDispatcher(t, db, testdb.NewSuccessBackend())
		dig = mkDigOrder(t, db, tag+"-dig", bp.Code, "LINE-"+tag)
		buried = &BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID}

		if _, pe := d.planner.planBuriedReshuffle(dig, buried); pe == nil || pe.Code != codeBlockerClaimed {
			t.Fatalf("fixture: the first attempt must yield to the ranked holder, got %v", pe)
		}
		if got := reloadOrder(t, db, dig.ID).QueueCause; got != string(CauseDigBlockerPromised) {
			t.Fatalf("fixture: parked under %q, want %q — this test is about the promised wait, and "+
				"if the park is the claimed one it is proving somebody else's releaser",
				got, CauseDigBlockerPromised)
		}
		return d, db, dig, holder, blocker, buried, shuffle
	}

	// digsClean re-asks the SAME question with no state reset: only the holder
	// changed. A plan with legs is the wait having ended.
	digsClean := func(t *testing.T, d *Dispatcher, db *store.DB, dig *orders.Order, buried *BuriedError) {
		t.Helper()
		if _, pe := d.planner.planBuriedReshuffle(dig, buried); pe != nil {
			t.Fatalf("the dig still will not plan after its releaser fired: %s: %s.\n"+
				"dig-blocker-promised names the holder taking its bin or ending as what ends this "+
				"wait. If neither does, the cause is pointing at a releaser that does not release "+
				"and the dig waits on the 60s floor forever.", pe.Code, pe.Detail)
		}
		kids, err := db.ListChildOrders(dig.ID)
		testutil.MustNoErr(t, err, "list the dig's legs")
		if len(kids) == 0 {
			t.Fatal("the dig reported success and created no legs")
		}
		testdb.AssertNoOrphanedHolds(t, db)
	}

	t.Run("the holder takes its bin", func(t *testing.T) {
		t.Parallel()
		d, db, dig, holder, blocker, buried, shuffle := parkedOnAPromise(t, "WAKEPICK")

		// The pickup: the bin leaves the lane. The holder is not terminalized (it
		// is mid-job, holding its paper), so the wait ends on the bin moving alone.
		testutil.MustNoErr(t, db.MoveBinClearingStaging(blocker.ID, shuffle[3].ID, false),
			"the holder picks its bin out of the lane")
		if after := reloadOrder(t, db, holder.ID); protocol.IsTerminal(after.Status) {
			t.Fatalf("fixture: the holder went terminal (%s); this arm is about the pickup alone",
				after.Status)
		}

		digsClean(t, d, db, dig, buried)
	})

	t.Run("the holder ends", func(t *testing.T) {
		t.Parallel()
		d, db, dig, holder, _, buried, _ := parkedOnAPromise(t, "WAKEEND")

		// The other arm: the bin does not move, and the promise goes
		// (TerminalizeOrder releases the holder's reservations), isolating the rank
		// contest as what refused the dig.
		_, err := db.TerminalizeOrder(holder.ID, protocol.StatusConfirmed, "delivered")
		testutil.MustNoErr(t, err, "the holder's demand ends")

		digsClean(t, d, db, dig, buried)
	})
}

// TestRankedTake_ThePromisedSentenceIsTheSameFromEveryDoor: dig-blocker-promised
// is written by four sites (the planner's park, the scanner's park from the
// wait error, the acceptance arm when a gate-staged dweller yields, and the
// complex reshuffle arm), each building its params, and all four render the
// same sentence with the holder in it, the one fact this wait has that the
// claimed one does not.
func TestRankedTake_ThePromisedSentenceIsTheSameFromEveryDoor(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, lane, slots, _, bp := setupNodeGroupWithShuffle(t, db)

	blocker := createTestBinAtNode(t, db, bp.Code, slots[0].ID, "SAMEDOOR-BLK")
	target := createTestBinAtNode(t, db, bp.Code, slots[1].ID, "SAMEDOOR-TGT")
	holder := promiseHolder(t, db, "samedoor-holder", 9, blocker.ID)
	d, _ := newTestDispatcher(t, db, testdb.NewSuccessBackend())
	dig := mkDigOrder(t, db, "samedoor-dig", bp.Code, "LINE-SAMEDOOR")
	buried := &BuriedError{Bin: target, Slot: slots[1], LaneID: lane.ID}

	// Door 1: the planner parks directly.
	if _, pe := d.planner.planBuriedReshuffle(dig, buried); pe == nil {
		t.Fatal("fixture: the dig must yield to the ranked holder")
	}
	fromPlanner := reloadOrder(t, db, dig.ID).QueueReason

	// Door 2: the scanner parks from the wait error, on top of what door 1 wrote.
	// This is the plain path a buried retrieve actually takes.
	err := d.PlanBuriedReshuffle(reloadOrder(t, db, dig.ID), buried)
	if err == nil {
		t.Fatal("fixture: the door must come back as a wait")
	}
	fromWaitError := FormatQueueSentence(protocol.QueueStorageRearranging,
		ReshuffleWaitParams(err, bp.Code))

	if fromPlanner != fromWaitError {
		t.Errorf("the planner renders %q and the wait error renders %q.\n"+
			"The scanner's park lands ON TOP of the planner's, so the operator sees the second one — "+
			"and the two describing one wait differently is the defect, whichever is right.",
			fromPlanner, fromWaitError)
	}
	if !strings.Contains(fromWaitError, fmt.Sprintf("order %d", holder.ID)) {
		t.Errorf("the wait reads %q and never names order %d, which is the demand ahead of it. "+
			"Without the id this is indistinguishable from any other lane wait.",
			fromWaitError, holder.ID)
	}
}
